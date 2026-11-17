test_image_expiry() {
  # shellcheck disable=SC2039,SC3043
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

test_image_list_all_aliases() {
    ensure_import_testimage
    # shellcheck disable=SC2039,SC3043,SC2034,SC2155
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
    # shellcheck disable=SC2039,SC3043,SC2034,SC2155
    local image="$(ls -1 -- *.tar.xz)"
    mkdir -p unpacked
    tar -C unpacked -xf "$image"
    # shellcheck disable=SC2039,SC3043,SC2034,SC2155
    local fingerprint="$(lxc image import unpacked | awk '{print $NF;}')"
    rm -rf "$image" unpacked

    lxc image export "$fingerprint"
    # shellcheck disable=SC2039,SC3043
    local exported="${fingerprint}.tar.xz"

    tar tvf "$exported" | grep -Fq metadata.yaml
    rm "$exported"
}

test_image_with_rootfs_symlink() {
    # shellcheck disable=SC2039,SC3043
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
    # shellcheck disable=SC2039,SC3043
    local tmpDir imgDir imgTar out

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

    lxc image import "${imgTar}" --alias image-templates-symlink
    lxc init image-templates-symlink c-templates-symlink

    # Listing templates must reject the symlinked templates directory, not follow it.
    if out=$(lxc query "/1.0/instances/c-templates-symlink/metadata/templates" 2>&1); then
        echo "ERROR: Listing templates through a symlinked templates directory unexpectedly succeeded" >&2
        exit 1
    fi

    echo "${out}" | grep -q "Entry \"templates\" is not a directory"

    lxc delete -f c-templates-symlink
    lxc image delete image-templates-symlink
    rm -rf "${tmpDir}"
}

test_image_with_template_escape() {
    # shellcheck disable=SC2039,SC3043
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
  # shellcheck disable=SC2039,SC3043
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
  # shellcheck disable=SC2039,SC3043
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
