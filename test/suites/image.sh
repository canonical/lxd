test_image_expiry() {
  # shellcheck disable=2039,3043
  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD2_DIR}"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(cat "${LXD2_DIR}/lxd.addr")

  ensure_import_testimage

  # shellcheck disable=2153
  lxc_remote remote add l1 "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote add l2 "${LXD2_ADDR}" --accept-certificate --password foo

  # Create containers from a remote image in two projects.
  lxc_remote project create l2:p1 -c features.images=true -c features.profiles=false
  lxc_remote init l1:testimage l2:c1 --project default
  lxc_remote project switch l2:p1
  lxc_remote init l1:testimage l2:c2
  lxc_remote project switch l2:default

  fp="$(lxc_remote image info testimage | awk '/^Fingerprint/ {print $2}')"

  # Confirm the image is cached
  [ -n "${fp}" ]
  fpbrief=$(echo "${fp}" | cut -c 1-12)
  lxc_remote image list l2: | grep -q "${fpbrief}"

  # Test modification of image expiry date
  lxc_remote image info "l2:${fp}" | grep -q "Expires.*never"
  lxc_remote image show "l2:${fp}" | sed "s/expires_at.*/expires_at: 3000-01-01T00:00:00-00:00/" | lxc_remote image edit "l2:${fp}"
  lxc_remote image info "l2:${fp}" | grep -q "Expires.*3000"

  # Override the upload date for the image record in the default project.
  LXD_DIR="$LXD2_DIR" lxd sql global "UPDATE images SET last_use_date='$(date --rfc-3339=seconds -u -d "2 days ago")' WHERE fingerprint='${fp}' AND project_id = 1" | grep -q "Rows affected: 1"

  # Trigger the expiry
  lxc_remote config set l2: images.remote_cache_expiry 1

  for _ in $(seq 20); do
    sleep 1
    ! lxc_remote image list l2: | grep -q "${fpbrief}" && break
  done

  ! lxc_remote image list l2: | grep -q "${fpbrief}" || false

  # Check image is still in p1 project and has not been expired.
  lxc_remote image list l2: --project p1 | grep -q "${fpbrief}"

  # Test instance can still be created in p1 project.
  lxc_remote project switch l2:p1
  lxc_remote init l1:testimage l2:c3
  lxc_remote project switch l2:default

  # Override the upload date for the image record in the p1 project.
  LXD_DIR="$LXD2_DIR" lxd sql global "UPDATE images SET last_use_date='$(date --rfc-3339=seconds -u -d "2 days ago")' WHERE fingerprint='${fp}' AND project_id > 1" | grep -q "Rows affected: 1"
  lxc_remote project set l2:p1 images.remote_cache_expiry=1

  # Trigger the expiry in p1 project by changing global images.remote_cache_expiry.
  lxc_remote config unset l2: images.remote_cache_expiry

  for _ in $(seq 20); do
    sleep 1
    ! lxc_remote image list l2: --project p1 | grep -q "${fpbrief}" && break
  done

  ! lxc_remote image list l2: --project p1 | grep -q "${fpbrief}" || false

  # Cleanup and reset
  lxc_remote delete -f l2:c1
  lxc_remote delete -f l2:c2 --project p1
  lxc_remote delete -f l2:c3 --project p1
  lxc_remote project delete l2:p1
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
    # shellcheck disable=2039,2034,2155,3043
    local sum="$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')"
    lxc image alias create zzz "$sum"
    # both aliases are listed if the "aliases" column is included in output
    lxc image list -c L | grep -qwF testimage
    lxc image list -c L | grep -qwF zzz
}

test_image_list_remotes() {
    # list images from the `images:` and `ubuntu-minimal:`  builtin remotes if they are reachable

    lxc remote list -f csv | while IFS=, read -r name url _; do
        if [ "${name}" != "images" ] && [ "${name}" != "ubuntu-minimal" ]; then
            continue
        fi

        # Check if there is connectivity
        curl --head --silent "${url}" > /dev/null || continue

        lxc image list "${name}:" > /dev/null
    done
}

test_image_import_dir() {
    ensure_import_testimage
    lxc image export testimage
    # shellcheck disable=2039,2034,2155,3043
    local image="$(ls -1 -- *.tar.xz)"
    mkdir -p unpacked
    tar -C unpacked -xf "$image"
    # shellcheck disable=2039,2034,2155,3043
    local fingerprint="$(lxc image import unpacked | awk '{print $NF;}')"
    # sqfs2tar needs a named input for unified image metadata.
    mksquashfs unpacked image-import-dir.squashfs -noappend -quiet
    lxc image import image-import-dir.squashfs --alias image-import-dir-squashfs
    lxc image delete image-import-dir-squashfs
    rm -rf "$image" unpacked image-import-dir.squashfs

    lxc image export "$fingerprint"
    # shellcheck disable=2039,2034,2155,3043
    local exported="${fingerprint}.tar.xz"

    tar tvf "$exported" | grep -Fq metadata.yaml
    rm "$exported"
}

test_image_import_existing_alias() {
    ensure_import_testimage
    lxc init testimage c

    sub_test "Verify a request with more aliases than the limit is rejected"
    curl --silent --unix-socket "${LXD_DIR}/unix.socket" -X POST "lxd/1.0/images" \
        -H "Content-Type: application/json" \
        --data "$(jq --null-input --compact-output --exit-status '{source: {type: "instance", name: "c"}, aliases: [range(101) | {name: "alias-limit-\(.)"}]}')" \
        | jq --exit-status '.error_code == 400 and .error == "Too many aliases (101), the limit is 100"'
    lxc publish c --alias newimage --alias image2
    lxc delete c
    lxc image export testimage testimage.file
    lxc image delete testimage
    # XXX: ensure_import_testimage imports a `.tar.xz` image which is why once exported, those extensions are appended
    # the image can be imported with an existing alias
    lxc image import testimage.file.tar.xz --alias newimage
    rm testimage.file.tar.xz
    lxc image delete newimage image2
}

test_image_import_metadata() {
  local tmpDir imgDir imgTar out

  sub_test "Reject metadata.yaml that is a symlink pointing outside the archive"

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

  sub_test "Reject split image whose metadata tarball has a rootfs symlink"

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

test_image_metadata_confined() {
  local ct_name err_msg
  local ct_meta_path

  ct_name="c1"

  # The full error the client receives from any confined os.Root operation on the escaping symlink.
  err_msg="Error: statat metadata.yaml: path escapes from parent"

  ensure_import_testimage

  # Plant an unconfined metadata.yaml file into the container's drive whilst it is mounted.
  lxc init testimage "${ct_name}"
  lxc start "${ct_name}"
  # shellcheck disable=SC2153
  ct_meta_path="$(realpath "${LXD_DIR}/containers/${ct_name}/metadata.yaml")"
  rm -f "${ct_meta_path}"
  ln -s /etc/hostname "${ct_meta_path}"
  lxc stop -f "${ct_name}"

  # instanceMetadataGet (os.Root.Open): GET /1.0/instances/<name>/metadata.
  sub_test "Reject reading metadata.yaml symlink escaping the instance root on show"
  out="$(! lxc config metadata show "${ct_name}" 2>&1 || false)"
  echo "${out}" | grep -F "${err_msg}"

  # instanceMetadataPatch (os.Root.Open): PATCH /1.0/instances/<name>/metadata.
  sub_test "Reject reading metadata.yaml symlink escaping the instance root on patch"
  out="$(! lxc query -X PATCH -d '{"properties": {"os": "test"}}' "/1.0/instances/${ct_name}/metadata" 2>&1 || false)"
  echo "${out}" | grep -F "${err_msg}"

  # doInstanceMetadataUpdate (os.Root.WriteFile): PUT /1.0/instances/<name>/metadata.
  sub_test "Reject writing metadata.yaml symlink escaping the instance root on update"
  out="$(! lxc query -X PUT -d '{}' "/1.0/instances/${ct_name}/metadata" 2>&1 || false)"
  echo "${out}" | grep -F "${err_msg}"

  # lxc.Export (os.Root.Open): publishing the instance as an image reads its metadata.
  sub_test "Reject reading metadata.yaml symlink escaping the container root on publish"
  out="$(! lxc publish "${ct_name}" 2>&1 || false)"
  echo "${out}" | grep -F "${err_msg}"

  # lxc.templateApplyNow (os.Root.Open): starting the instance triggers templating which should be rejected.
  sub_test "Reject starting the instance whose metadata.yaml symlink escapes the instance root"
  if lxc start "${ct_name}"; then
    echo "ERROR: start must have been rejected"
    exit 1
  fi

  lxc delete -f "${ct_name}"
  lxc image delete testimage
}

test_image_metadata_template_target_confined() {
  local ct_name target_dir target_file target_content escaping_path

  ensure_import_testimage

  ct_name="c1"

  # A root-owned file living clearly outside of any instance root. If the
  # confinement is bypassed, template application would overwrite it.
  target_dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  target_file="${target_dir}/ROOT_OWNED_TARGET"
  target_content="legitimate root-owned system file"
  printf '%s\n' "${target_content}" > "${target_file}"
  chown root:root "${target_file}"
  chmod 0600 "${target_file}"

  # The template target path uses a bogus first component followed by enough
  # ".." segments to climb above the instance rootfs and land on the absolute
  # path of the root-owned file. The confined os.Root must reject this before
  # the escaping path can be opened.
  escaping_path="/nonexistent/../../../../../../../../../../../../..${target_file}"

  lxc init testimage "${ct_name}"

  sub_test "Upload a template file to the instance via the metadata templates API"
  printf '#!/bin/sh\n# OVERWRITTEN VIA LXD TEMPLATE ESCAPE\nexit 0\n' \
    | curl --silent --fail --unix-socket "${LXD_DIR}/unix.socket" -X POST \
      -H "Content-Type: application/octet-stream" --data-binary @- \
      "lxd/1.0/instances/${ct_name}/metadata/templates?path=escape.tpl" \
    | jq --exit-status '.status_code == 200'

  sub_test "Register a template whose target path escapes the instance root"
  lxc query -X PUT -d "{\\\"architecture\\\": \\\"$(uname -m)\\\", \\\"creation_date\\\": 1, \\\"properties\\\": {}, \\\"templates\\\": {\\\"${escaping_path}\\\": {\\\"when\\\": [\\\"start\\\"], \\\"create_only\\\": false, \\\"template\\\": \\\"escape.tpl\\\", \\\"properties\\\": {}}}}" "/1.0/instances/${ct_name}/metadata"

  # templateApplyNow (os.Root.OpenFile): starting the instance applies "start"
  # templates. The escaping target must be rejected rather than followed out of
  # the instance root. The container start hook surfaces only a generic failure
  # to the client, so assert that start fails and check the instance start log
  # for the confinement error before confirming the root-owned file was left
  # untouched.
  sub_test "Reject starting the instance whose template target escapes the instance root"
  if lxc start "${ct_name}"; then
    echo "ERROR: start must have been rejected"
    exit 1
  fi

  sub_test "Confirm the root-owned file outside the instance root was not modified"
  [ "$(cat "${target_file}")" = "${target_content}" ]

  lxc delete -f "${ct_name}"
  lxc image delete testimage
  rm -rf "${target_dir}"
}

test_image_backup_confined() {
  local ct_name ct_backup_path err_msg pool_driver pool_name

  ct_name="c1"
  err_msg="statat backup.yaml: path escapes from parent"

  ensure_import_testimage

  # Plant an unconfined backup.yaml file into the container's drive whilst it is mounted.
  lxc init testimage "${ct_name}"
  lxc start "${ct_name}"
  # shellcheck disable=SC2153
  ct_backup_path="$(realpath "${LXD_DIR}/containers/${ct_name}/backup.yaml")"
  mv "${ct_backup_path}" "${ct_backup_path}.backup"
  ln -s /etc/hostname "${ct_backup_path}"
  lxc stop -f "${ct_name}"

  # UpdateInstanceBackupFile (os.Root.WriteFile): starting the instance rewrites backup.yaml just
  # before the instance process starts, so a symlinked backup.yaml must not be followed outside
  # the instance's storage volume.
  sub_test "Reject writing backup.yaml symlink escaping the instance root on start"
  [[ "$(lxc start "${ct_name}" 2>&1 || false)" == *"${err_msg}"* ]]

  # UpdateInstanceBackupFile (os.Root.WriteFile): creating a snapshot also rewrites backup.yaml.
  sub_test "Reject writing backup.yaml symlink escaping the instance root on snapshot create"
  [[ "$(lxc snapshot "${ct_name}" snap0 2>&1 || false)" == *"${err_msg}"* ]]

  # Only test with the dir driver as we can easily cleanup after corrupting the container.
  pool_name="$(lxc profile device get default root pool)"
  pool_driver="$(lxc storage show "${pool_name}" | awk '/^driver:/ {print $2}')"
  if [ "${pool_driver}" = "dir" ]; then
    # Remove the instance and its storage volume DB records so recovery treats the volume as
    # unknown and attempts to parse its (symlinked) backup.yaml.
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM instances WHERE name='c1'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='c1'"

    # detectUnknownInstanceVolume/ParseConfigYamlFile (os.Root.ReadFile): recovery reads
    # backup.yaml from within the volume's mount path. A symlink escaping the volume must be
    # rejected rather than followed, and recovery of this instance must fail rather than
    # silently leaking the symlink target's contents into a recovered instance record.
    if out=$(cat <<EOF | lxd recover 2>&1
no
yes
yes
EOF
    ); then
      echo "ERROR: lxd recover unexpectedly succeeded despite backup.yaml escaping the volume" >&2
      exit 1
    fi

    [[ "${out}" == *"${err_msg}"* ]]

    # At this stage the container is broken.
    # Fix the backup.yaml manually.
    # shellcheck disable=SC2153
    rm -rf "${LXD_DIR}/storage-pools/${pool_name}/containers/${ct_name}/backup.yaml"
    mv "${ct_backup_path}.backup" "${ct_backup_path}"

    # Now recover the container.
    cat <<EOF | lxd recover
no
yes
yes
EOF
  fi

  lxc delete -f "${ct_name}"
  lxc image delete testimage
}

test_image_refresh() {
  # shellcheck disable=2039,3043
  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD2_DIR}"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(cat "${LXD2_DIR}/lxd.addr")

  ensure_import_testimage

  lxc_remote remote add l2 "${LXD2_ADDR}" --accept-certificate --password foo

  poolDriver="$(lxc storage show "$(lxc profile device get default root pool)" | awk '/^driver:/ {print $2}')"

  # Publish image
  lxc image copy testimage l2: --alias testimage --public
  fp="$(lxc image info l2:testimage | awk '/Fingerprint: / {print $2}')"
  lxc image rm testimage

  # Create container from published image
  lxc init l2:testimage c1

  # Create an alias for the received image
  lxc image alias create testimage "${fp}"

  # Change image and publish it
  lxc init l2:testimage l2:c1
  echo test | lxc file push - l2:c1/tmp/testfile
  lxc publish l2:c1 l2: --alias testimage --reuse --public
  new_fp="$(lxc image info l2:testimage | awk '/Fingerprint: / {print $2}')"

  # Ensure the images differ
  [ "${fp}" != "${new_fp}" ]

  # Check original image exists before refresh.
  lxc image info "${fp}"

  if [ "${poolDriver}" != "dir" ]; then
    # Check old storage volume record exists and new one doesn't.
    lxd sql global 'select name from storage_volumes' | grep "${fp}"
    ! lxd sql global 'select name from storage_volumes' | grep "${new_fp}" || false
  fi

  # Refresh image
  lxc image refresh testimage

  # Ensure the old image is gone.
  ! lxc image info "${fp}" || false

  if [ "${poolDriver}" != "dir" ]; then
    # Check old storage volume record has been replaced with new one.
    ! lxd sql global 'select name from storage_volumes' | grep "${fp}" || false
    lxd sql global 'select name from storage_volumes' | grep "${new_fp}"
  fi

  # Cleanup
  lxc rm l2:c1
  lxc rm c1
  lxc remote rm l2
  kill_lxd "${LXD2_DIR}"
}

test_image_with_rootfs_symlink() {
  local imgDir imgTar format out

  for format in gnu ustar pax; do
    sub_test "Reject top-level symlink during rootfs unpack (${format})"

    imgDir=$(create_image_with_rootfs_symlink "${format}")
    imgTar="${imgDir}/image.tar"

    lxc image import "${imgTar}" --alias image-rootfs-symlink

    # Try creating an instance from the image and ensure the injected symlink is not followed.
    if out=$(lxc init image-rootfs-symlink c-symlink 2>&1); then
      echo "ERROR: Creating instance with a top-level rootfs symlink unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -q "Entry \"rootfs\" is not a directory"

    # Cleanup.
    lxc image delete image-rootfs-symlink

    rm -rf "${imgDir}"
  done
}

create_image_with_rootfs_symlink() {
  local tarFormat tmpDir imgDir imgTar
  tarFormat="${1:-gnu}"

  # Setup directory.
  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  imgDir="${tmpDir}/image"
  imgTar="${tmpDir}/image.tar"

  # Build image tarball.
  mkdir -p "${imgDir}/rootfs"
  printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${imgDir}/metadata.yaml"
  tar \
    --format="${tarFormat}" \
    -cf "${imgTar}" \
    -C "${imgDir}" .

  # Append rootfs symlink to image tarball.
  (
    cd "${imgDir}" || exit
    rmdir "rootfs"
    ln -s "${tmpDir}" "rootfs"
    tar -f "${imgTar}" --append "./rootfs"
  )

  rm -rf "${imgDir}"
  echo "${tmpDir}"
}

test_image_with_templates_symlink() {
  local tmpDir imgDir format out tplListOut tplShowOut tplCreateOut tplDeleteOut expectErr ct_templates_path
  expectErr="Entry \"templates\" is not a directory"

  for format in gnu ustar pax; do
    sub_test "Reject top-level symlink for templates directory on image unpack (${format})"

    imgDir=$(create_image_with_templates_symlink "${format}")

    # Import image and ensure instance initialization rejects the templates symlink.
    lxc image import "${imgDir}/image.tar" --alias image-templates-symlink
    if out=$(lxc init image-templates-symlink c-symlink 2>&1); then
      echo "ERROR: Creating instance with a top-level templates symlink unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -qF "disallowed entries"
    ! lxc info c-symlink || false

    lxc image delete image-templates-symlink
    rm -rf "${imgDir}"
  done

  sub_test "Reject pre-existing top-level symlink for templates directory on template API"

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  ensure_import_testimage
  lxc launch testimage c-symlink
  ct_templates_path="$(realpath "${LXD_DIR}/containers/c-symlink")/templates"
  rm -rf "${ct_templates_path}"
  ln -s "${tmpDir}" "${ct_templates_path}"
  lxc stop -f c-symlink

  # Attempt creating and reading template file from the instance with planted top-level symlink.
  if tplListOut=$(lxc config template list c-symlink 2>&1); then
    echo "ERROR: Listing templates with a top-level symlink unexpectedly succeeded" >&2
    exit 1
  fi

  if tplShowOut=$(lxc config template show c-symlink non-existing 2>&1); then
    echo "ERROR: Showing a template with a top-level symlink unexpectedly succeeded" >&2
    exit 1
  fi

  if tplCreateOut=$(lxc config template create c-symlink tpl1 2>&1); then
    echo "ERROR: Creating a template with a top-level symlink unexpectedly succeeded" >&2
    exit 1
  fi

  if tplDeleteOut=$(lxc config template delete c-symlink tpl1 2>&1); then
    echo "ERROR: Deleting a template with a top-level symlink unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${tplListOut}" | grep -F "${expectErr}"
  echo "${tplShowOut}" | grep -F "${expectErr}"
  echo "${tplDeleteOut}" | grep -F "${expectErr}"
  echo "${tplCreateOut}" | grep -F "${expectErr}"

  lxc delete c-symlink
  lxc image delete testimage
  rm -rf "${tmpDir}"
}

create_image_with_templates_symlink() {
  local tarFormat tmpDir imgDir imgTar
  tarFormat="${1:-gnu}"

  # Setup directory.
  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  imgDir="${tmpDir}/image"
  imgTar="${tmpDir}/image.tar"

  mkdir -p "${imgDir}/rootfs"

  # Content.
  ln -s "${tmpDir}" "${imgDir}/templates"
  echo "This is rootfs" > "${imgDir}/rootfs/rootfs.txt"
  printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${imgDir}/metadata.yaml"

  # Build combined image tarball (rootfs + metadata).
  tar \
    --format="${tarFormat}" \
    -cf "${imgTar}" \
    -C "${imgDir}" .

  rm -rf "${imgDir}"
  echo "${tmpDir}"
}

test_image_import_metadata_not_regular_file() {
  local tmpDir imgDir imgTar out

  sub_test "Reject metadata that is overridden with a non-regular file when unpacking into an instance volume"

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

test_image_import_vm_qcow2_external_file() {
  local tmpDir out

  if ! lxc query /1.0 | jq -e '.environment.instance_types | contains(["virtual-machine"])' >/dev/null; then
    echo "==> SKIP: VMs are not supported"
    return
  fi

  check_dependencies qemu-img

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)

  printf '%s\n' "architecture: $(uname -m)" "creation_date: 1" > "${tmpDir}/metadata.yaml"
  tar -cf "${tmpDir}/metadata.tar" -C "${tmpDir}" metadata.yaml

  sub_test "Reject unpacking a VM image whose qcow2 file has a backing file"
  qemu-img create -q -f raw "${tmpDir}/backing.img" 1M
  qemu-img create -q -f qcow2 -b "${tmpDir}/backing.img" -F raw "${tmpDir}/backing.qcow2"
  lxc image import "${tmpDir}/metadata.tar" "${tmpDir}/backing.qcow2" --alias image-qcow2-backing
  if out=$(lxc init image-qcow2-backing v1 --vm 2>&1); then
    echo "ERROR: Initializing a VM from an image with a qcow2 backing file unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}"
  lxc image delete image-qcow2-backing

  sub_test "Reject unpacking a VM image whose qcow2 file has an external data file"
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

# image_token_secret_hidden asserts that the secret of an image token operation is not present in operation queries or operation events.
# Usage: image_token_secret_hidden <op_id> <secret> <monfile>
image_token_secret_hidden() {
  local op_id="${1}"
  local secret="${2}"
  local monfile="${3}"
  local no_secret='(.metadata // {}) | has("secret") | not'
  local output

  # The secret is not returned when querying the operation directly.
  output="$(lxc query "/1.0/operations/${op_id}")"
  echo "${output}" | jq --exit-status ".class == \"token\" and .status == \"Running\" and (${no_secret})"
  ! echo "${output}" | grep -F "${secret}" || false

  # The secret is not returned when listing operations.
  output="$(lxc query "/1.0/operations?recursion=1")"
  echo "${output}" | jq --exit-status --arg id "${op_id}" "[.[][] | select(.id == \$id)] | length == 1 and all(${no_secret})"
  ! echo "${output}" | grep -F "${secret}" || false

  # The secret is not sent in operation events.
  # shellcheck disable=SC2016
  local op_events='map(select(.metadata.id == $id))'
  for _ in $(seq 50); do
    jq --exit-status --slurp --arg id "${op_id}" "${op_events} | length >= 1" "${monfile}" > /dev/null 2>&1 && break
    sleep 0.1
  done

  jq --exit-status --slurp --arg id "${op_id}" "${op_events} | length >= 1 and all(.metadata | ${no_secret})" "${monfile}"
  ! grep -F "${secret}" "${monfile}" || false
}

test_image_secret_handling() {
  ensure_import_testimage

  local fingerprint
  fingerprint="$(lxc query /1.0/images/aliases/testimage | jq --exit-status --raw-output '.target')"

  # Call the lxc binary directly so that the background monitor can be killed and JSON request bodies are passed as-is.
  local lxc_bin
  lxc_bin="$(unset -f lxc; command -v lxc)"

  local monfile="${TEST_DIR}/image-secret-handling.jsonl"
  "${lxc_bin}" monitor --type=operation --format=json > "${monfile}" &
  local mon_pid=$!
  # Give the monitor a moment to connect.
  sleep 1

  sub_test "Image upload token secret is only returned on creation"
  local created upload_op_id upload_secret
  created="$("${lxc_bin}" query -X POST /1.0/images --data "{\"source\":{\"type\":\"image\",\"mode\":\"push\",\"fingerprint\":\"${fingerprint}\"}}")"
  upload_op_id="$(echo "${created}" | jq --exit-status --raw-output '.id')"
  upload_secret="$(echo "${created}" | jq --exit-status --raw-output '.metadata.secret')"
  echo "${created}" | jq --exit-status --arg image "/1.0/images/${fingerprint}" '.class == "token" and .resources.images == [$image]'
  [ -n "${upload_secret}" ]

  image_token_secret_hidden "${upload_op_id}" "${upload_secret}" "${monfile}"

  sub_test "Image download token secret is only returned on creation"
  local download_op_id download_secret
  created="$(lxc query -X POST "/1.0/images/${fingerprint}/secret")"
  download_op_id="$(echo "${created}" | jq --exit-status --raw-output '.id')"
  download_secret="$(echo "${created}" | jq --exit-status --raw-output '.metadata.secret')"
  echo "${created}" | jq --exit-status --arg image "/1.0/images/${fingerprint}" '.class == "token" and .resources.images == [$image]'
  [ -n "${download_secret}" ]

  image_token_secret_hidden "${download_op_id}" "${download_secret}" "${monfile}"

  lxc operation delete "${upload_op_id}"
  lxc operation delete "${download_op_id}"

  # Clean up.
  kill -9 "${mon_pid}" || true
  rm -f "${monfile}"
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
    sub_test "Reject unpacking a ${format} image containing a device node outside /dev"
    import_device_node_image "${format}" "${tmpDir}/src-all" "${tmpDir}/out" image-mknod
    if out=$(lxc init image-mknod c1 2>&1); then
      echo "ERROR: Initializing an instance from a ${format} image with a device node unexpectedly succeeded" >&2
      exit 1
    fi

    if [ "${format}" == "tar" ] || ! { unsquashfs -version 2>&1 || true; } | awk '/^unsquashfs version / { split($3, v, "."); if (v[1] > 4 || (v[1] == 4 && v[2] >= 6)) ok=1 } END { exit !ok }'; then
      echo "${out}" | grep -E 'Cannot mknod: Operation not permitted'
    else
      echo "${out}" | grep 'create_inode: failed to create character device .* because Operation not permitted'
    fi

    lxc image delete image-mknod

    sub_test "Device nodes under /dev are skipped when unpacking a ${format} image"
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

  sub_test "Non-canonical /dev entries, root dir perms, and SELinux xattrs on tar image unpack"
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
  python3 - "$1/etc/selinux-check" << 'EOF'
import errno
import os
import sys

p = sys.argv[1]
assert os.getxattr(p, "user.keep") == b"kept"
assert "security.capability" in os.listxattr(p)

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
  sub_test "Split rootfs images preserve guest metadata and use host SELinux labels"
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
      check_image_labels "${ctDir}/rootfs"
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
