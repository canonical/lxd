test_image_expiry() {
  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD2_DIR}"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(cat "${LXD2_DIR}/lxd.addr")

  ensure_import_testimage

  # shellcheck disable=2153
  lxc_remote remote add l1 "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote add l2 "${LXD2_ADDR}" --accept-certificate --password foo

  # Create a container from a remote image
  lxc_remote init l1:testimage l2:c1
  fp=$(lxc_remote image info testimage | awk -F: '/^Fingerprint/ { print $2 }' | awk '{ print $1 }')

  # Confirm the image is cached
  [ -n "${fp}" ]
  fpbrief=$(echo "${fp}" | cut -c 1-10)
  lxc_remote image list l2: | grep -q "${fpbrief}"

  # Test modification of image expiry date
  lxc_remote image info "l2:${fp}" | grep -q "Expires.*never"
  lxc_remote image show "l2:${fp}" | sed "s/expires_at.*/expires_at: 3000-01-01T00:00:00-00:00/" | lxc_remote image edit "l2:${fp}"
  lxc_remote image info "l2:${fp}" | grep -q "Expires.*3000"

  # Override the upload date
  LXD_DIR="$LXD2_DIR" lxd sql global "UPDATE images SET last_use_date='$(date --rfc-3339=seconds -u -d "2 days ago")' WHERE fingerprint='${fp}'" | grep -q "Rows affected: 1"

  # Trigger the expiry
  lxc_remote config set l2: images.remote_cache_expiry 1

  # shellcheck disable=SC2034
  for i in $(seq 20); do
    sleep 1
    ! lxc_remote image list l2: | grep -q "${fpbrief}" && break
  done

  ! lxc_remote image list l2: | grep -q "${fpbrief}" || false

  # Cleanup and reset
  lxc_remote delete l2:c1
  lxc_remote config set l2: images.remote_cache_expiry 10
  lxc_remote remote remove l1
  lxc_remote remote remove l2
  kill_lxd "$LXD2_DIR"
}

test_image_post_cleanup() {
    # A request without an image source must be rejected without crashing the daemon
    # and without leaving the build directory and request body behind.
    ! lxc query -X POST /1.0/images -d '{}' || false
    ! lxc query -X POST /1.0/images -d '{\"source\": null}' || false

    # The daemon must still be responsive.
    lxc query /1.0 > /dev/null

    # shellcheck disable=SC2153
    [ -z "$(find "${LXD_DIR}/images/" -maxdepth 1 -name 'lxd_build_*' -print -quit || echo fail)" ]

    # A failing image space budget lookup must not leave the build directory behind either.
    # Store an invalid limits.disk directly, as the API rejects it.
    lxc project create image-post-cleanup -c features.images=true -c limits.disk=1GiB
    lxd sql global "UPDATE projects_config SET value='invalid' WHERE key='limits.disk' AND project_id=(SELECT id FROM projects WHERE name='image-post-cleanup')"
    ! lxc query -X POST "/1.0/images?project=image-post-cleanup" -d '{}' || false
    [ -z "$(find "${LXD_DIR}/images/" -maxdepth 1 -name 'lxd_build_*' -print -quit || echo fail)" ]
    lxd sql global "UPDATE projects_config SET value='1GiB' WHERE key='limits.disk' AND project_id=(SELECT id FROM projects WHERE name='image-post-cleanup')"
    lxc project delete image-post-cleanup
}

test_image_list_all_aliases() {
    ensure_import_testimage
    # shellcheck disable=SC2034,SC2155
    local sum="$(lxc image info testimage | grep ^Fingerprint | cut -d' ' -f2)"
    lxc image alias create zzz "$sum"
    lxc image list | grep -vq zzz
    # both aliases are listed if the "aliases" column is included in output
    lxc image list -c L | grep -q testimage
    lxc image list -c L | grep -q zzz

}

test_image_import_dir() {
    ensure_import_testimage
    lxc image export testimage
    # shellcheck disable=SC2034,SC2155
    local image="$(ls -1 -- *.tar.xz)"
    mkdir -p unpacked
    tar -C unpacked -xf "$image"
    # shellcheck disable=SC2034,SC2155
    local fingerprint="$(lxc image import unpacked | awk '{print $NF;}')"
    # sqfs2tar needs a named input for unified image metadata.
    mksquashfs unpacked image-import-dir.squashfs -noappend -quiet
    lxc image import image-import-dir.squashfs --alias image-import-dir-squashfs
    lxc image delete image-import-dir-squashfs
    rm -rf "$image" unpacked image-import-dir.squashfs

    lxc image export "$fingerprint"
    local exported="${fingerprint}.tar.xz"

    tar tvf "$exported" | grep -Fq metadata.yaml
    rm "$exported"
}

test_image_with_rootfs_symlink() {
    local tmpDir imgDir imgTar out

    tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
    imgDir="${tmpDir}/image"
    imgTar="${tmpDir}/image.tar"

    # Build an image tarball with a regular rootfs directory.
    mkdir -p "${imgDir}/rootfs"
    printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${imgDir}/metadata.yaml"
    tar -cf "${imgTar}" -C "${imgDir}" .

    # Replace the rootfs entry with a symlink pointing outside the image, then append it so it
    # overrides the original directory entry on extraction.
    (
        cd "${imgDir}" || exit
        rmdir "rootfs"
        ln -s "${tmpDir}" "rootfs"
        tar -f "${imgTar}" --append "./rootfs"
    )

    lxc image import "${imgTar}" --alias image-rootfs-symlink

    # Creating an instance from the image must reject the symlinked rootfs, not follow it onto the host FS.
    if out=$(lxc init image-rootfs-symlink c-rootfs-symlink 2>&1); then
        echo "ERROR: Creating an instance with a top-level rootfs symlink unexpectedly succeeded" >&2
        exit 1
    fi

    echo "${out}" | grep -q "Entry \"rootfs\" is not a directory"

    lxc image delete image-rootfs-symlink
    rm -rf "${tmpDir}"
}

test_image_with_templates_symlink() {
    local tmpDir imgDir imgTar out ctTemplatesPath

    tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
    imgDir="${tmpDir}/image"
    imgTar="${tmpDir}/image.tar"

    # Build an image tarball with a regular templates directory.
    mkdir -p "${imgDir}/rootfs" "${imgDir}/templates"
    printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${imgDir}/metadata.yaml"
    tar -cf "${imgTar}" -C "${imgDir}" .

    # Replace the templates entry with a symlink pointing outside the image, then append it so it
    # overrides the original directory entry on extraction.
    (
        cd "${imgDir}" || exit
        rmdir "templates"
        ln -s "${tmpDir}" "templates"
        tar -f "${imgTar}" --append "./templates"
    )

    # Import the image and ensure instance creation rejects the templates symlink on image unpack.
    lxc image import "${imgTar}" --alias image-templates-symlink
    if out=$(lxc init image-templates-symlink c-templates-symlink 2>&1); then
        echo "ERROR: Creating an instance with a top-level templates symlink unexpectedly succeeded" >&2
        exit 1
    fi

    echo "${out}" | grep -qF "disallowed entries"
    ! lxc info c-templates-symlink || false

    lxc image delete image-templates-symlink

    echo "==> Reject pre-existing top-level symlink for templates directory on template API"
    ensure_import_testimage
    lxc launch testimage c-templates-symlink
    # shellcheck disable=SC2153
    ctTemplatesPath="$(realpath "${LXD_DIR}/containers/c-templates-symlink")/templates"
    rm -rf "${ctTemplatesPath}"
    ln -s "${tmpDir}" "${ctTemplatesPath}"
    lxc stop -f c-templates-symlink

    # Listing templates must reject the symlinked templates directory, not follow it.
    if out=$(lxc query "/1.0/instances/c-templates-symlink/metadata/templates" 2>&1); then
        echo "ERROR: Listing templates through a symlinked templates directory unexpectedly succeeded" >&2
        exit 1
    fi

    echo "${out}" | grep -qF "Entry \"templates\" is not a directory"

    lxc delete c-templates-symlink
    lxc image delete testimage
    rm -rf "${tmpDir}"
}

test_image_with_template_escape() {
    local tmpDir imgDir imgTar

    tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
    imgDir="${tmpDir}/image"
    imgTar="${tmpDir}/image.tar"

    # Build an image whose metadata references a template file outside of the templates directory.
    mkdir -p "${imgDir}/rootfs"
    mkdir -p "${imgDir}/templates"

    echo "This is rootfs" > "${imgDir}/rootfs/rootfs.txt"
    echo "This is a template" > "${imgDir}/templates/hostname.tpl"
    cat > "${imgDir}/metadata.yaml" <<EOF
architecture: $(uname -m)
creation_date: 1
templates:
  /test:
    when:
    - create
    template: ../../../../../../../../etc/passwd
EOF
    tar -cf "${imgTar}" -C "${imgDir}" .

    lxc image import "${imgTar}" --alias image-template-escape
    lxc init image-template-escape c-template-escape

    # Templates with the "create" trigger are applied on first start, so starting the instance
    # must fail on the template path escape check.
    if lxc start c-template-escape; then
        echo "ERROR: Starting a container whose template path escapes the templates directory unexpectedly succeeded" >&2
        exit 1
    fi

    # The CLI only reports the forkstart exit status, so verify the rejection reason in the daemon log.
    # shellcheck disable=SC2153
    grep -q "Template security check failed for.*path escapes from parent" "${LXD_DIR}/lxd.log"

    # Now replace the instance metadata to test that a malicious template output path
    # (targeting the rootfs escape) is also rejected.
    # The metadata references a valid template file with an escaping output path.
    lxc query -X PUT -d "{\\\"architecture\\\":\\\"$(uname -m)\\\",\\\"creation_date\\\":1,\\\"templates\\\":{\\\"/nonexistent/../../../../../../../../../../../../..${tmpDir}/ROOT_OWNED_TARGET\\\":{\\\"when\\\":[\\\"create\\\"],\\\"template\\\":\\\"hostname.tpl\\\"}}}" \
        "/1.0/instances/c-template-escape/metadata"

    if lxc start c-template-escape; then
        echo "ERROR: Starting a container whose template output path escapes the rootfs unexpectedly succeeded" >&2
        exit 1
    fi

    # shellcheck disable=SC2153
    grep -q "Failed creating template file.*path escapes from parent" "${LXD_DIR}/lxd.log"

    # Ensure nothing was written outside the instance rootfs.
    [ ! -e "${tmpDir}/ROOT_OWNED_TARGET" ]

    lxc delete -f c-template-escape
    lxc image delete image-template-escape
    rm -rf "${tmpDir}"
}

test_image_import_existing_alias() {
    ensure_import_testimage
    lxc init testimage c
    lxc publish c --alias newimage --alias image2
    lxc delete c
    lxc image export testimage testimage.file
    lxc image delete testimage
    # the image can be imported with an existing alias
    lxc image import testimage.file --alias newimage
    lxc image delete newimage image2
}

test_image_import_metadata() {
  local tmpDir imgDir imgTar out

  echo "Reject metadata.yaml that is a symlink pointing outside the archive"

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  imgDir="${tmpDir}/image"
  imgTar="${tmpDir}/image.tar"

  mkdir -p "${imgDir}/rootfs"

  # Create metadata.yaml as a symlink pointing outside the archive.
  ln -s "/etc/hostname" "${imgDir}/metadata.yaml"

  tar -cf "${imgTar}" -C "${imgDir}" .

  out="$(! lxc image import "${imgTar}" --alias image-invalid-metadata 2>&1 || false)"
  echo "${out}" | grep -F 'Error: Cannot read non-regular file "./metadata.yaml"'

  # Check the rejected image was not imported.
  ! lxc image list -f csv -c l | grep -qF "image-invalid-metadata" || false

  rm -rf "${tmpDir}"

  echo "Reject split image whose metadata tarball has a rootfs symlink"

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  mkdir -p "${tmpDir}/meta" "${tmpDir}/rootfs" "${tmpDir}/target"
  cat > "${tmpDir}/meta/metadata.yaml" << EOF
architecture: $(uname -m)
creation_date: 1
EOF
  ln -s "${tmpDir}/target" "${tmpDir}/meta/rootfs"
  touch "${tmpDir}/rootfs/pwned"
  tar -cf "${tmpDir}/meta.tar" -C "${tmpDir}/meta" .
  tar -cf "${tmpDir}/rootfs.tar" -C "${tmpDir}/rootfs" .

  lxc image import "${tmpDir}/meta.tar" "${tmpDir}/rootfs.tar" --alias rootfs-symlink

  if out="$(lxc init rootfs-symlink c-rootfs-symlink 2>&1)"; then
    echo "ERROR: Instance creation from image with symlinked rootfs succeeded"
    exit 1
  fi

  echo "${out}" | grep -F 'Entry "rootfs" is not a directory'

  # Ensure nothing was written outside the instance volume.
  [ ! -e "${tmpDir}/target/pwned" ]

  lxc image delete rootfs-symlink
  rm -rf "${tmpDir}"
}

test_image_import_metadata_not_regular_file() {
  local tmpDir imgDir imgTar out

  echo "Reject metadata that is overridden with a non-regular file when unpacking into an instance volume"

  for m in metadata.yaml backup.yaml; do
    tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
    imgDir="${tmpDir}/image"
    imgTar="${tmpDir}/image.tar"

    # Build an image tarball with a valid metadata.yaml.
    # The metadata.yaml always has to be present.
    mkdir -p "${imgDir}/rootfs"
    printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${imgDir}/metadata.yaml"
    tar -cf "${imgTar}" -C "${imgDir}" .

    # Append the non-regular metadata file to the archive.
    # In case of the metadata.yaml, this will allow importing the image as the first regular metadata.yaml passes the checks.
    # But the second metadata.yaml will persist on the filesystem after unpacking the image which will trigger the error below.
    if [ ! "${m}" = "backup.yaml" ]; then
        # As the metadata.yaml is always present, remove it before creating the symlink with the same name.
        rm "${imgDir}/${m}"
    fi
    ln -s "/etc/hostname" "${imgDir}/${m}"
    tar -f "${imgTar}" --append -C "${imgDir}" "./${m}"

    lxc image import "${imgTar}" --alias image-invalid-metadata

    # Unpacking the image into the instance's storage volume must reject the non-regular metadata file.
    if out=$(lxc init image-invalid-metadata c1 2>&1); then
        echo "ERROR: Initializing an instance from an image with a non-regular metadata file unexpectedly succeeded" >&2
        exit 1
    fi

    echo "${out}" | grep -qF "is not a regular file"

    lxc image delete image-invalid-metadata
    rm -rf "${tmpDir}"
  done
}

test_image_import_device_node() {
  local tmpDir imgTar format out

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)

  ensure_import_testimage

  # Create device nodes from within a privileged container.
  # The /dev node is created in the rootfs by detaching the runtime /dev tmpfs first.
  lxc launch testimage c-mknod -c security.privileged=true
  lxc exec c-mknod -- sh -c 'umount -l /dev && mknod /dev/devnode c 1 3'
  lxc exec c-mknod -- sh -c 'mkdir -p /root && mknod /root/devnode c 1 3'
  lxc stop -f c-mknod

  # Publish uncompressed so the tarball can be unpacked and repacked in different formats.
  lxc publish c-mknod --alias image-mknod --compression none
  lxc delete c-mknod
  lxc image export image-mknod "${tmpDir}/"
  lxc image delete image-mknod
  imgTar="$(echo "${tmpDir}"/*.tar)"
  [ -f "${imgTar}" ]

  # Unpack the image preserving the device nodes (requires root).
  mkdir "${tmpDir}/src-all"
  tar -xpf "${imgTar}" --numeric-owner -C "${tmpDir}/src-all"
  rm "${imgTar}"
  [ -c "${tmpDir}/src-all/rootfs/dev/devnode" ]
  [ -c "${tmpDir}/src-all/rootfs/root/devnode" ]

  # Create a copy of the image that only contains the device node under /dev.
  cp -a "${tmpDir}/src-all" "${tmpDir}/src-devonly"
  rm "${tmpDir}/src-devonly/rootfs/root/devnode"

  for format in tar squashfs-split squashfs-unified; do
    # Building squashfs images requires mksquashfs, and importing unified squashfs images requires sqfs2tar.
    if [ "${format}" != "tar" ] && ! command -v mksquashfs > /dev/null; then
      echo "==> SKIP: mksquashfs is not available, skipping ${format} images"
      continue
    fi

    if [ "${format}" = "squashfs-unified" ] && ! command -v sqfs2tar > /dev/null; then
      echo "==> SKIP: sqfs2tar is not available, skipping ${format} images"
      continue
    fi

    echo "==> Reject unpacking a ${format} image containing a device node outside /dev"
    import_device_node_image "${format}" "${tmpDir}/src-all" "${tmpDir}/out" image-mknod
    if out=$(lxc init image-mknod c1 2>&1); then
      echo "ERROR: Initializing an instance from a ${format} image with a device node unexpectedly succeeded" >&2
      exit 1
    fi

    if [ ! -d /sys/kernel/security/apparmor ]; then
      echo "${out}" | grep -E 'Untrusted file tree contains device node "(rootfs/)?root/devnode"'
    elif [ "${format}" = "tar" ] || ! { unsquashfs -version 2>&1 || true; } | awk '/^unsquashfs version / { split($3, v, "."); if (v[1] > 4 || (v[1] == 4 && v[2] >= 6)) ok=1 } END { exit !ok }'; then
      echo "${out}" | grep -E 'Cannot mknod: Operation not permitted'
    else
      echo "${out}" | grep 'create_inode: failed to create character device .* because Operation not permitted'
    fi
    lxc image delete image-mknod

    echo "==> Device nodes under /dev are skipped when unpacking a ${format} image"
    import_device_node_image "${format}" "${tmpDir}/src-devonly" "${tmpDir}/out" image-mknod
    lxc init image-mknod c2

    # The /dev directory must exist in the unpacked rootfs but the device node must not.
    lxc query "/1.0/instances/c2/files?path=/dev" > /dev/null
    if lxc file pull c2/dev/devnode "${tmpDir}/devnode"; then
      echo "ERROR: Device node under /dev unexpectedly present in the unpacked ${format} image" >&2
      exit 1
    fi

    lxc delete c2
    lxc image delete image-mknod
  done

  echo "Non-canonical /dev entries, root dir perms, and SELinux xattrs on tar image unpack"
  python3 - "${tmpDir}/src-devonly/metadata.yaml" "${tmpDir}/hardened-image.tar" << 'EOF'
import io
import sys
import tarfile

meta_path, out_tar = sys.argv[1], sys.argv[2]
with open(meta_path, "rb") as mf:
    meta_bytes = mf.read()

with tarfile.open(out_tar, "w", format=tarfile.PAX_FORMAT) as tf:
    dot = tarfile.TarInfo("./")
    dot.type = tarfile.DIRTYPE
    dot.mode = 0o777
    dot.uid = 1000
    dot.gid = 1000
    tf.addfile(dot)

    meta = tarfile.TarInfo("metadata.yaml")
    meta.size = len(meta_bytes)
    meta.mode = 0o644
    tf.addfile(meta, io.BytesIO(meta_bytes))

    for d in ("rootfs/", "rootfs/dev/", "rootfs/etc/"):
        di = tarfile.TarInfo(d)
        di.type = tarfile.DIRTYPE
        di.mode = 0o755
        tf.addfile(di)

    sneaky = tarfile.TarInfo("./rootfs/./dev/sneaky")
    sneaky.size = 6
    sneaky.mode = 0o644
    tf.addfile(sneaky, io.BytesIO(b"bypass"))

    sel = tarfile.TarInfo("rootfs/etc/selinux-check")
    sel.size = 4
    sel.mode = 0o644
    sel.pax_headers = {
        "SCHILY.xattr.user.keep": "kept",
        "SCHILY.xattr.security.capability": "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00",
        "SCHILY.xattr.security.selinux": "unconfined_u:object_r:etc_t:s0\x00",
        "RHT.security.selinux": "unconfined_u:object_r:etc_t:s0",
    }
    tf.addfile(sel, io.BytesIO(b"data"))
    tf.addfile(tarfile.TarInfo("rootfs/etc/selinux-control"))
EOF

  lxc image import "${tmpDir}/hardened-image.tar" --alias image-tar-hardening
  lxc init image-tar-hardening c-tar-hardening
  if lxc file pull c-tar-hardening/dev/sneaky "${tmpDir}/sneaky" 2> /dev/null; then
    echo "ERROR: Non-canonical /dev entry unexpectedly survived tar image unpack" >&2
    exit 1
  fi

  lxc file pull c-tar-hardening/etc/selinux-check "${tmpDir}/selinux-check"
  if [ "$(storage_backend "${LXD_DIR}")" = "dir" ]; then
    local ctDir
    ctDir="${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")/containers/c-tar-hardening"
    [ "$(stat -c '%u:%g %a' "${ctDir}")" = "0:0 100" ]
    check_image_labels "${ctDir}/rootfs"
  fi

  lxc delete c-tar-hardening
  lxc image delete image-tar-hardening

  rm -rf "${tmpDir}"
}

check_image_labels() {
  python3 - "$1/etc/selinux-check" "${2:-keep}" << 'EOF'
import errno
import os
import sys

p = sys.argv[1]
if sys.argv[2] == "keep":
    assert os.getxattr(p, "user.keep") == b"kept"
    assert "security.capability" in os.listxattr(p)
else:
    assert "user.keep" not in os.listxattr(p)

def label(path):
    try:
        return os.getxattr(path, "security.selinux")
    except OSError as exc:
        if exc.errno in (errno.ENODATA, errno.ENOTSUP):
            return None
        raise

assert label(p) == label(os.path.join(os.path.dirname(p), "selinux-control"))
EOF
}

test_image_split_root_metadata() {
  local tmpDir ctDir format
  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  echo "Split rootfs images preserve guest metadata and use host SELinux labels"
  cat > "${tmpDir}/metadata.yaml" << EOF
architecture: $(uname -m)
creation_date: 1
EOF
  tar -C "${tmpDir}" -cf "${tmpDir}/split-meta.tar" metadata.yaml
  python3 - "${tmpDir}/split-root.tar" << 'EOF'
import io
import sys
import tarfile

with tarfile.open(sys.argv[1], "w", format=tarfile.PAX_FORMAT) as tf:
    for name in (".", "etc", "dev", "rootfs", "rootfs/dev"):
        entry = tarfile.TarInfo(name)
        entry.type = tarfile.DIRTYPE
        entry.mode = 0o750 if name == "." else 0o755
        tf.addfile(entry)

    # Include file data so older unsquashfs can read the fragment table.
    keep = tarfile.TarInfo("rootfs/dev/keep")
    data = b"keep\n"
    keep.size = len(data)
    tf.addfile(keep, io.BytesIO(data))
    tf.addfile(tarfile.TarInfo("etc/selinux-control"))
    entry = tarfile.TarInfo("etc/selinux-check")
    entry.size = 4
    entry.mode = 0o644
    entry.pax_headers = {
        "SCHILY.xattr.user.keep": "kept",
        "SCHILY.xattr.security.capability": "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00",
        "SCHILY.xattr.security.selinux": "unconfined_u:object_r:etc_t:s0\x00",
    }
    tf.addfile(entry, io.BytesIO(b"data"))
EOF
  tar2sqfs --quiet --no-skip --force "${tmpDir}/split-root.squashfs" < "${tmpDir}/split-root.tar"
  for format in tar squashfs; do
    lxc image import "${tmpDir}/split-meta.tar" "${tmpDir}/split-root.${format}" --alias image-split-root
    lxc init image-split-root c-split-root
    lxc file pull c-split-root/rootfs/dev/keep "${tmpDir}/nested-dev-keep"
    if [ "$(storage_backend "${LXD_DIR}")" = "dir" ]; then
      ctDir="${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")/containers/c-split-root"
      [ "$(stat -c %a "${ctDir}/rootfs")" = 750 ]
      if [ "${format}" = squashfs ] \
        && ! { unsquashfs -version 2>&1 || true; } | awk '/^unsquashfs version / { split($3, v, "."); if (v[1] > 4 || (v[1] == 4 && v[2] >= 6)) ok=1 } END { exit !ok }' \
        && ! { sqfs2tar --version 2>&1 || true; } | awk '/^sqfs2tar / { split($NF, v, "."); if (v[1] > 1 || (v[1] == 1 && (v[2] > 0 || v[3]+0 >= 2))) ok=1 } END { exit !ok }'; then
        check_image_labels "${ctDir}/rootfs" omit
      else
        check_image_labels "${ctDir}/rootfs"
      fi
    fi
    lxc delete c-split-root
    lxc image delete image-split-root
  done

  rm -rf "${tmpDir}"
}

# import_device_node_image packs the unpacked image in srcDir using the given format and imports it with the given alias.
import_device_node_image() {
  local format srcDir outDir alias
  format="${1}"
  srcDir="${2}"
  outDir="${3}"
  alias="${4}"

  rm -rf "${outDir}"
  mkdir "${outDir}"

  case "${format}" in
    tar)
      tar -cf "${outDir}/image.tar" -C "${srcDir}" .
      lxc image import "${outDir}/image.tar" --alias "${alias}"
      ;;
    squashfs-split)
      tar -cf "${outDir}/meta.tar" -C "${srcDir}" --exclude=./rootfs .
      mksquashfs "${srcDir}/rootfs" "${outDir}/rootfs.squashfs" -noappend -quiet
      lxc image import "${outDir}/meta.tar" "${outDir}/rootfs.squashfs" --alias "${alias}"
      ;;
    squashfs-unified)
      mksquashfs "${srcDir}" "${outDir}/image.squashfs" -noappend -quiet
      lxc image import "${outDir}/image.squashfs" --alias "${alias}"
      ;;
    *)
      echo "ERROR: Unknown image format ${format}" >&2
      exit 1
      ;;
  esac

  rm -rf "${outDir}"
}

test_image_import_vm_qcow2_external_file() {
  local tmpDir out

  if ! lxc query /1.0 | jq -e '.environment.driver | contains("qemu")' >/dev/null; then
    echo "==> SKIP: VMs are not supported"
    return
  fi

  check_dependencies qemu-img

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)

  printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${tmpDir}/metadata.yaml"
  tar -cf "${tmpDir}/metadata.tar" -C "${tmpDir}" metadata.yaml

  # Reject unpacking a VM image whose qcow2 file has a backing file.
  qemu-img create -q -f raw "${tmpDir}/backing.img" 1M
  qemu-img create -q -f qcow2 -b "${tmpDir}/backing.img" -F raw "${tmpDir}/backing.qcow2"
  lxc image import "${tmpDir}/metadata.tar" "${tmpDir}/backing.qcow2" --alias image-qcow2-backing
  if out=$(lxc init image-qcow2-backing v1 --vm 2>&1); then
    echo "ERROR: Initializing a VM from an image with a qcow2 backing file unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}"
  lxc image delete image-qcow2-backing

  # Reject unpacking a VM image whose qcow2 file has an external data file.
  qemu-img create -q -f qcow2 -o "data_file=${tmpDir}/data.img" "${tmpDir}/data.qcow2" 1M
  lxc image import "${tmpDir}/metadata.tar" "${tmpDir}/data.qcow2" --alias image-qcow2-data
  if out=$(lxc init image-qcow2-data v1 --vm 2>&1); then
    echo "ERROR: Initializing a VM from an image with a qcow2 data file unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}"
  lxc image delete image-qcow2-data

  rm -rf "${tmpDir}"
}
