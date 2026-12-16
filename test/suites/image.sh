test_image_expiry() {
  local LXD2_DIR LXD2_ADDR
  # shellcheck disable=2153
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(< "${LXD2_DIR}/lxd.addr")

  ensure_import_testimage

  # Mark the image as public.
  lxc image show testimage | sed -e "s/^public: false/public: true/" | lxc image edit testimage

  local token
  token="$(LXD_DIR=${LXD2_DIR} lxc config trust add --name foo -q)"
  # shellcheck disable=2153
  lxc_remote remote add l1 "${LXD2_ADDR}" --token "${token}"

  # shellcheck disable=2153
  # Create an image registry on the second LXD backed by a public cluster link to this LXD.
  LXD_DIR=${LXD2_DIR} create_public_cluster_link img-link "${LXD_ADDR}"
  lxc_remote image registry create l1:img cluster=img-link source_project=default

  echo "Create containers from a remote image in three projects."
  lxc_remote project create l1:p1 -c features.images=true -c features.profiles=false
  lxc_remote init img:testimage l1:c1 --project default
  lxc_remote project switch l1:p1
  lxc_remote init img:testimage l1:c2
  lxc_remote project create l1:p2 -c features.images=true -c features.profiles=false
  lxc_remote project switch l1:p2

  local fp
  fp="$(lxc_remote image info testimage | awk '/^Fingerprint/ {print $2}')"

  echo "Create instance from cached image."
  lxc_remote init img:testimage l1:c3
  lxc_remote delete -f l1:c3

  echo "Confirm the image is cached."
  [ -n "${fp}" ]
  local fpbrief
  fpbrief=$(echo "${fp}" | cut -c 1-12)
  lxc_remote image list -f csv -c f l1: | grep -xF "${fpbrief}"

  echo "Project can still be deleted since cached images are pruned."
  lxc_remote project delete l1:p2

  echo "Switch back to default project and confirm image is still cached."
  lxc_remote project switch l1:default
  lxc_remote image list -f csv -c f l1: | grep -xF "${fpbrief}"

  echo "Test modification of image expiry date."
  lxc_remote image info "l1:${fp}" | grep "Expires.*never"
  lxc_remote image show "l1:${fp}" | sed "s/expires_at.*/expires_at: 3000-01-01T00:00:00-00:00/" | lxc_remote image edit "l1:${fp}"
  lxc_remote image info "l1:${fp}" | grep "Expires.*3000"

  echo "Override the upload date for the image record in the default project."
  LXD_DIR="$LXD2_DIR" lxd sql global "UPDATE images SET last_use_date='$(date --rfc-3339=seconds -u -d "2 days ago")' WHERE fingerprint='${fp}' AND project_id = 1" | grep -xF "Rows affected: 1"

  echo "Trigger the expiry."
  lxc_remote config set l1: images.remote_cache_expiry 1

  for _ in $(seq 40); do
    if ! lxc_remote image info l1:"${fpbrief}" 2>/dev/null; then
      break
    fi
    sleep 0.5
  done

  ! lxc_remote image info l1:"${fpbrief}" || false

  echo "Check image is still in p1 project and has not been expired."
  lxc_remote image list -f csv -c f l1: --project p1 | grep -xF "${fpbrief}"

  echo "Test instance can still be created in p1 project."
  lxc_remote project switch l1:p1
  lxc_remote init img:testimage l1:c3
  lxc_remote project switch l1:default

  echo "Override the upload date for the image record in the p1 project."
  LXD_DIR="$LXD2_DIR" lxd sql global "UPDATE images SET last_use_date='$(date --rfc-3339=seconds -u -d "2 days ago")' WHERE fingerprint='${fp}' AND project_id > 1" | grep -xF "Rows affected: 1"
  lxc_remote project set l1:p1 images.remote_cache_expiry=1

  echo "Trigger the expiry in p1 project by changing global images.remote_cache_expiry."
  lxc_remote config unset l1: images.remote_cache_expiry

  for _ in $(seq 40); do
    if ! lxc_remote image info l1:"${fpbrief}" --project p1 2>/dev/null; then
      break
    fi
    sleep 0.5
  done

  ! lxc_remote image info l1:"${fpbrief}" --project p1 || false

  echo "==> Clean up instances."
  lxc_remote delete -f l1:c1
  lxc_remote delete -f l1:c2 --project p1
  lxc_remote delete -f l1:c3 --project p1

  echo "==> Copy remote image to a local store in project p1. It should be marked non-cached."
  lxc_remote image copy img:testimage l1: --target-project p1

  echo "==> Check that the locally saved image in project p1 is marked as non-cached."
  lxc_remote image info l1:"${fp}" --project p1 | grep -xF "Cached: no"

  echo "==> Create a new instance in the default project with a remote image. It should be cached."
  lxc_remote init img:testimage l1:c1

  echo "==> Check that the locally saved image in default project is marked as cached."
  lxc_remote image info l1:"${fp}" | grep -xF "Cached: yes"

  echo "==> Check that the image file exists locally."
  ls -l "${LXD2_DIR}/images/${fp}"

  echo "==> Update last_use_date for both images to Jan 1, 2000."
  LXD_DIR="$LXD2_DIR" lxd sql global "UPDATE images SET last_use_date = '2000-01-01T00:00:00Z'" | grep -xF "Rows affected: 2"

  echo "==> Trigger the expiry. Image in the default project should get pruned, but image in project p1 should remain."
  lxc_remote config set l1: images.remote_cache_expiry 1

  for _ in $(seq 40); do
    if ! lxc_remote image info l1:"${fpbrief}" 2>/dev/null; then
      break
    fi
    sleep 0.5
  done

  echo "==> Check that image in the default project was deleted."
  ! lxc_remote image info l1:"${fpbrief}" || false

  echo "==> Check that image in project p1 still exists."
  lxc_remote image info l1:"${fpbrief}" --project p1

  echo "==> Check that the image file still exists locally because it is used by image in project p1."
  ls -l "${LXD2_DIR}/images/${fp}"

  echo "==> Create an instance in project p1 using locally saved image."
  lxc_remote init l1:"${fpbrief}" l1:c2 --project p1

  echo "==> Cleanup and reset."
  lxc_remote delete -f l1:c1
  lxc_remote delete -f l1:c2 --project p1
  lxc_remote image delete l1:"${fpbrief}" --project p1
  lxc_remote project delete l1:p1
  lxc_remote image registry delete l1:img
  lxc_remote remote remove l1
  kill_lxd "$LXD2_DIR"
}

test_image_post_cleanup() {
    # A request without an image source must be rejected without crashing the daemon
    # and without leaving the build directory and request body behind.
    ! lxc query -X POST /1.0/images -d '{}' || false
    ! lxc query -X POST /1.0/images -d '{"source": null}' || false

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
    local sum
    sum="$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')"
    lxc image alias create zzz "$sum"
    # both aliases are listed if the "aliases" column is included in output
    local expected_output
    expected_output="$(echo -e '"testimage\nzzz"')"
    [ "$(lxc image list -f csv -c L)" = "${expected_output}" ]
    lxc image alias delete zzz
}

test_image_list_all_projects() {
    ensure_import_testimage

    local fingerprint
    fingerprint="$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')"
    local fp_short
    fp_short="$(echo "${fingerprint}" | cut -c1-12)"

    sub_test "Same image in two projects appears twice in --all-projects output"

    # Create a second project and copy the same image into it.
    lxc project create p1 -c features.images=true -c features.profiles=false
    lxc image copy "${fingerprint}" local: --target-project p1

    # Verify both entries appear in the table.
    local count
    count="$(lxc image list --all-projects -f csv -c f | grep -cxF "${fp_short}")"
    [ "${count}" -eq 2 ]

    # Verify the project names are correct.
    lxc image list --all-projects -f csv -c ef | grep -xF "default,${fp_short}"
    lxc image list --all-projects -f csv -c ef | grep -xF "p1,${fp_short}"

    # Clean up.
    lxc image delete "${fingerprint}" --project p1
    lxc project delete p1
}

test_image_list_remotes() {
    # list images from the `images:` and `ubuntu-minimal:` builtin remotes if they are reachable
    lxc remote list -f csv | while IFS=, read -r name url _; do
        if [ "${name}" != "images" ] && [ "${name}" != "ubuntu-minimal" ]; then
            continue
        fi

        # Check if there is connectivity
        curl --head --silent "${url}" > /dev/null || continue

        lxc image list "${name}:" > /dev/null
    done
}

test_image_architectures() {
  local url="https://cloud-images.ubuntu.com/daily/"
  if ! curl --head --silent "${url}" > /dev/null; then
    export TEST_UNMET_REQUIREMENT="No connectivity to ${url}"
    return
  fi

  local arch suffix
  for arch in "" amd64 amd64v3 arm64 armhf ppc64el riscv64 s390x; do
    suffix="/${arch}"
    if [ "${arch}" = "" ]; then
      suffix=""
    fi

    lxc image show "ubuntu-daily:26.04${suffix}"
  done
}

test_image_import_dir() {
    mkdir -p unpacked
    tar -C unpacked -xf "${LXD_TEST_IMAGE}"
    local fingerprint
    fingerprint="$(lxc image import unpacked | awk '{print $NF;}')"
    # Unified SquashFS metadata inspection requires a named input for sqfs2tar.
    mksquashfs unpacked image-import-dir.squashfs -noappend -quiet
    lxc image import image-import-dir.squashfs --alias image-import-dir-squashfs
    lxc image delete image-import-dir-squashfs
    rm -rf unpacked image-import-dir.squashfs

    lxc image export "${fingerprint}"
    lxc image delete "${fingerprint}"

    tar tvf "${fingerprint}.tar"* --occurrence=1 metadata.yaml
    rm "${fingerprint}.tar"*
}

test_image_import_url() {
    sub_test "Verify image import from URL is rejected by the client"

    output="$(! lxc image import https://example.com/image.tar.gz 2>&1 || false)"
    echo "${output}" | grep -F "Image download from client-specified URL is not supported"

    sub_test "Verify image import from URL is rejected by the server"

    # Sending a request with source type "url" directly to the server should return a 400 error.
    # shellcheck disable=2153
    curl --silent --unix-socket "${LXD_DIR}/unix.socket" -X POST "lxd/1.0/images" \
        -H "Content-Type: application/json" \
        --data '{"source": {"type": "url", "url": "https://example.com/image.tar.gz"}}' \
        | jq --exit-status '.error_code == 400 and .error == "Image download from client-specified URL is not supported"'
}

test_image_import_existing_alias() {
    ensure_import_testimage
    lxc init testimage c

    sub_test "Verify a request with more aliases than the limit is rejected"
    curl --silent --unix-socket "${LXD_DIR}/unix.socket" -X POST "lxd/1.0/images" \
        -H "Content-Type: application/json" \
        --data "$(jq --null-input --compact-output --exit-status '{source: {type: "instance", name: "c"}, aliases: [range(101) | {name: "alias-limit-\(.)"}]}')" \
        | jq --exit-status '.error_code == 400 and .error == "Too many aliases (101), the limit is 100"'

    sub_test "Verify copying an image with more aliases than the limit is rejected"
    local fingerprint
    fingerprint="$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')"
    for i in $(seq 100); do
        lxc image alias create "alias-limit-${i}" "${fingerprint}"
    done

    lxc project create alias-limit -c features.images=true
    output="$(! lxc query -X POST --wait "/1.0/images?project=alias-limit" --data "{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"fingerprint\":\"${fingerprint}\",\"project\":\"default\",\"copy_aliases\":true}}" 2>&1 || false)"
    echo "${output}" | grep -F "Too many aliases (101), the limit is 100"
    [ "$(lxc image alias list --project alias-limit --format csv || echo fail)" = "" ]
    lxc image delete --project alias-limit "${fingerprint}"
    lxc project delete alias-limit
    for i in $(seq 100); do
        lxc image alias delete "alias-limit-${i}"
    done

    lxc publish c --alias newimage --alias image2
    lxc delete c
    lxc image export testimage testimage.file
    lxc image delete testimage

    # XXX: ensure_import_testimage imports a `.tar` image which is why once exported, those extensions are appended
    # the image can be imported with an existing alias
    lxc image import testimage.file.tar* --alias newimage

    # Test for proper error message when importing an image to a non-existing project
    output="$(! lxc image import testimage.file.tar* --project nonexistingproject 2>&1 || false)"
    echo "${output}" | grep -F "Project not found"

    rm testimage.file.tar*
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

  out="$(! lxc image import "${imgTar}" 2>&1 || false)"
  echo "${out}" | grep -F 'Error: Cannot read non-regular file "./metadata.yaml"'

  # Check the list of images is empty.
  [ "$(lxc image list -f csv -c f | wc -l)" -eq 0 ]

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
  local ct_name err_msg start_err_msg vm_name
  local ct_meta_path vm_meta_path

  ct_name="c1"

  # The full error the client receives from any confined os.Root operation on the escaping symlink.
  err_msg="Error: statat metadata.yaml: path escapes from parent"
  start_err_msg="Error: Failed applying template: statat metadata.yaml: path escapes from parent"

  ensure_import_testimage

  # Plant an unconfined metadata.yaml file into the container's drive whilst it is mounted.
  lxc init testimage "${ct_name}"
  lxc start "${ct_name}"
  # shellcheck disable=2153
  ct_meta_path="$(realpath "${LXD_DIR}/containers/${ct_name}/metadata.yaml")"
  rm -f "${ct_meta_path}"
  ln -s /etc/hostname "${ct_meta_path}"
  lxc stop -f "${ct_name}"

  # instanceMetadataGet (os.Root.Open): GET /1.0/instances/<name>/metadata.
  sub_test "Reject reading metadata.yaml symlink escaping the instance root on show"
  [ "$(! "${_LXC}" config metadata show "${ct_name}" 2>&1 1>/dev/null || false)" = "${err_msg}" ]

  # instanceMetadataPatch (os.Root.Open): PATCH /1.0/instances/<name>/metadata.
  sub_test "Reject reading metadata.yaml symlink escaping the instance root on patch"
  [ "$(! "${_LXC}" query -X PATCH -d '{"properties": {"os": "test"}}' "/1.0/instances/${ct_name}/metadata" 2>&1 1>/dev/null || false)" = "${err_msg}" ]

  # doInstanceMetadataUpdate (os.Root.WriteFile): PUT /1.0/instances/<name>/metadata.
  sub_test "Reject writing metadata.yaml symlink escaping the instance root on update"
  [ "$(! "${_LXC}" query -X PUT -d '{"architecture": "'"$(uname -m)"'", "creation_date": 1}' "/1.0/instances/${ct_name}/metadata" 2>&1 1>/dev/null || false)" = "${err_msg}" ]

  # lxc.Export (os.Root.Open): publishing the instance as an image reads its metadata.
  sub_test "Reject reading metadata.yaml symlink escaping the container root on publish"
  [ "$(! "${_LXC}" publish "${ct_name}" 2>&1 1>/dev/null || false)" = "${err_msg}" ]

  # lxc.templateApplyNow (os.Root.Open): starting the instance triggers templating which should be rejected.
  sub_test "Reject starting the instance whose metadata.yaml symlink escapes the instance root"
  if lxc start "${ct_name}"; then
    echo "ERROR: start must have been rejected"
    exit 1
  fi

  lxc delete -f "${ct_name}"

  # Also check VMs.
  if [ "${LXD_VM_TESTS}" != "0" ]; then
    vm_name="v1"

    # Plant an unconfined metadata.yaml file into the VM's config drive whilst it is mounted.
    lxc init "${vm_name}" --vm --empty --config limits.memory=384MiB
    lxc start "${vm_name}"
    vm_meta_path="$(realpath "${LXD_DIR}/virtual-machines/${vm_name}/metadata.yaml")"
    rm -f "${vm_meta_path}"
    ln -s /etc/hostname "${vm_meta_path}"
    lxc stop -f "${vm_name}"

    # qemu.Export (os.Root.Open): publishing the stopped VM reads its metadata.
    sub_test "Reject reading metadata.yaml symlink escaping the VM root on publish"
    [ "$(! "${_LXC}" publish "${vm_name}" 2>&1 1>/dev/null || false)" = "${err_msg}" ]

    # qemu.templateApplyNow (os.Root.Open) is only reachable when the VM is started.
    sub_test "Reject starting the VM whose metadata.yaml symlink escapes the instance root"
    [ "$(! "${_LXC}" start "${vm_name}" 2>&1 1>/dev/null || false)" = "${start_err_msg}
Try \`lxc info --show-log ${vm_name}\` for more info" ]

    lxc delete -f "${vm_name}"
  fi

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
  "${_LXC}" query -X PUT -d "{\"architecture\": \"$(uname -m)\", \"creation_date\": 1, \"properties\": {}, \"templates\": {\"${escaping_path}\": {\"when\": [\"start\"], \"create_only\": false, \"template\": \"escape.tpl\", \"properties\": {}}}}" "/1.0/instances/${ct_name}/metadata"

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

  sub_test "Confirm the daemon log reports the template confinement error"
  # The daemon shares one logrus formatter between stderr and the logfile, and it enables colors
  # whenever stderr is a terminal. That embeds ANSI escape codes around the field keys in lxd.log
  # (e.g. instance=/project=), so strip them before matching the confinement error.
  sed 's/\x1b\[[0-9;]*m//g' "${LXD_DIR}/lxd.log" | grep -F "ROOT_OWNED_TARGET: path escapes from parent\" instance=${ct_name} project=default" >/dev/null

  sub_test "Confirm the root-owned file outside the instance root was not modified"
  [ "$(cat "${target_file}")" = "${target_content}" ]

  lxc delete -f "${ct_name}"

  # Also check VMs. The QEMU driver renders each template to "<template>.out"
  # inside the config drive, so the attacker-influenced value is the template
  # source name rather than the map key. A root-owned target file ending in
  # ".out" is planted so that the escaping source name resolves onto it.
  # templateApplyNow (os.Root.OpenFile) is only reached when the VM is started,
  # so gate it with LXD_VM_TESTS.
  if [ "${LXD_VM_TESTS}" != "0" ]; then
    local vm_name vm_target_file vm_target_content vm_escaping_template
    vm_name="v1"
    vm_target_file="${target_dir}/VM_ROOT_OWNED_TARGET.out"
    vm_target_content="legitimate root-owned system file for VM"
    printf '%s\n' "${vm_target_content}" > "${vm_target_file}"
    chown root:root "${vm_target_file}"
    chmod 0600 "${vm_target_file}"

    # The QEMU driver appends ".out" to the template source name, so point the
    # escaping source name at the target file with the ".out" suffix stripped.
    vm_escaping_template="/nonexistent/../../../../../../../../../../../../..${target_dir}/VM_ROOT_OWNED_TARGET"

    lxc init "${vm_name}" --vm --empty --config limits.memory=384MiB

    sub_test "Register a VM template whose source name escapes the instance root"
    "${_LXC}" query -X PUT -d "{\"architecture\": \"$(uname -m)\", \"creation_date\": 1, \"properties\": {}, \"templates\": {\"escape.tpl\": {\"when\": [\"start\"], \"create_only\": false, \"template\": \"${vm_escaping_template}\", \"properties\": {}}}}" "/1.0/instances/${vm_name}/metadata"

    sub_test "Reject starting the VM whose template source escapes the instance root"
    if lxc start "${vm_name}"; then
      echo "ERROR: start must have been rejected"
      exit 1
    fi

    sub_test "Confirm the daemon log reports the VM template confinement error"
    sed 's/\x1b\[[0-9;]*m//g' "${LXD_DIR}/lxd.log" | grep -F "VM_ROOT_OWNED_TARGET.out: path escapes from parent" >/dev/null

    sub_test "Confirm the root-owned file outside the VM root was not modified"
    [ "$(cat "${vm_target_file}")" = "${vm_target_content}" ]

    lxc delete -f "${vm_name}"
  fi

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
    rm -rf "${LXD_DIR}/storage-pools/${pool_name}/containers/${ct_name}/backup.yaml"
    mv "${ct_backup_path}.backup" "${ct_backup_path}"

    # Now recover the container.
    cat <<EOF | lxd recover
yes
yes
EOF
  fi

  lxc delete -f "${ct_name}"
  lxc image delete testimage
}

test_image_refresh() {
  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(< "${LXD2_DIR}/lxd.addr")

  token="$(LXD_DIR=${LXD2_DIR} lxc config trust add --name foo -q)"
  lxc_remote remote add l2 "${LXD2_ADDR}" --token "${token}"

  # Create an image registry backed by a public cluster link to the second LXD.
  create_public_cluster_link img-link "${LXD2_ADDR}"
  lxc_remote image registry create img cluster=img-link source_project=default

  poolDriver="$(storage_backend "${LXD2_DIR}")"

  # Publish image
  LXD_DIR=${LXD2_DIR} deps/import-busybox --alias testimage --public
  fp="$(lxc image info l2:testimage | awk '/Fingerprint: / {print $2}')"

  # Create container from published image
  lxc init img:testimage c1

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
    lxd sql global 'SELECT name FROM storage_volumes' | grep -F "${fp}"
    ! lxd sql global 'SELECT name FROM storage_volumes' | grep -F "${new_fp}" || false
  fi

  # Refresh image
  lxc image refresh testimage

  # Ensure the old image is gone.
  ! lxc image info "${fp}" || false

  if [ "${poolDriver}" != "dir" ]; then
    # Check old storage volume record has been replaced with new one.
    ! lxd sql global 'SELECT name FROM storage_volumes' | grep -F "${fp}" || false
    lxd sql global 'SELECT name FROM storage_volumes' | grep -F "${new_fp}"
  fi

  # Cleanup
  lxc rm l2:c1
  lxc rm c1
  lxc image delete testimage
  lxc image registry rm img
  lxc cluster link delete img-link
  lxc remote rm l2
  kill_lxd "${LXD2_DIR}"
}

test_images_public() {
  echo "==> Check public image handling for untrusted callers"
  run_images_public

  echo "==> Check public image handling for restricted TLS clients with no permissions"
  token="$(lxc config trust add --name tmp --restricted --quiet)"

  # Generate certificates.
  tmpdir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${tmpdir}" gen_cert_and_key client

  # Gain trust.
  LXD_CONF="${tmpdir}" lxc remote add tmp "${token}"

  # Rename certificates, this tells "run_images_public" which assertions to run.
  mv "${tmpdir}/client.crt" "${tmpdir}/restricted.crt"
  mv "${tmpdir}/client.key" "${tmpdir}/restricted.key"

  # Run test.
  CERT_DIR="${tmpdir}" CERT_NAME="restricted" run_images_public

  # Clean up.
  lxc config trust remove "$(cert_fingerprint "${tmpdir}/restricted.crt")"
  rm -rf "${tmpdir}"

  echo "==> Check public image handling for fine-grained TLS clients with no groups"
  token="$(lxc auth identity create tls/tmp --quiet)"

  # Generate certificates.
  tmpdir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${tmpdir}" gen_cert_and_key client

  # Gain trust.
  LXD_CONF="${tmpdir}" lxc remote add tmp "${token}"

  # Rename certificates, this tells "run_images_public" which assertions to run.
  mv "${tmpdir}/client.crt" "${tmpdir}/fine-grained.crt"
  mv "${tmpdir}/client.key" "${tmpdir}/fine-grained.key"

  # Run test.
  CERT_DIR="${tmpdir}" CERT_NAME="fine-grained" run_images_public

  # Clean up.
  lxc auth identity delete tls/tmp
  rm -rf "${tmpdir}"
}

run_images_public() {
  query() {
    # Function to use for querying. (Cant use my_curl for untrusted requests).
    # SC2068 is disabled because we do want arguments to be re-split.
    url="${1}"
    shift
    if [ -n "${CERT_DIR:-}" ]; then
      # shellcheck disable=2153,2068
      curl -s --cacert "${LXD_DIR}/server.crt" --cert "${CERT_DIR}/${CERT_NAME}.crt" --key "${CERT_DIR}/${CERT_NAME}.key" "https://${LXD_ADDR}${url}" ${@}
    else
      # shellcheck disable=2153,2068
      curl -s --cacert "${LXD_DIR}/server.crt" "https://${LXD_ADDR}${url}" ${@}
    fi
  }

  # Add a private image to the default project.
  deps/import-busybox --alias default-img

  # Create a project and import an image.
  lxc project create foo
  deps/import-busybox --project foo --alias foo-img

  # Marking a newly imported image as public is forbidden when the image is in a non-default project.
  if err_msg="$(deps/import-busybox --project foo --alias foo-public --public --template create 2>&1)"; then
    echo "ERROR: Importing a public image into a non-default project unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${err_msg}" | grep -Fq "Images can only be marked public in the default project"

  # All callers see an empty list of images in the default project.
  query /1.0/images | jq --exit-status '(.metadata | length) == 0 and .status_code == 200'
  query /1.0/images?project=default | jq --exit-status '(.metadata | length) == 0 and .status_code == 200'
  query /1.0/images?recursion=1 | jq --exit-status '(.metadata | length) == 0 and .status_code == 200'
  query /1.0/images?recursion=1\&project=default | jq --exit-status '(.metadata | length) == 0 and .status_code == 200'

  if [ -z "${CERT_NAME:-}" ]; then
    # Untrusted callers see a generic 404 for non-default projects, or a 403 if using "all-projects".
    query /1.0/images?project=foo | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?recursion=1\&project=foo | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?project=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?recursion=1\&project=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?all-projects=true | jq --exit-status '.error == "Untrusted callers may only access public images in the default project" and .error_code == 403'
    query /1.0/images?recursion=1\&all-projects=true | jq --exit-status '.error == "Untrusted callers may only access public images in the default project" and .error_code == 403'
  elif [ "${CERT_NAME}" = "restricted" ]; then
    # Restricted TLS clients without access to any projects see a 403 for non-default projects, and a 403 if using all-projects.
    query /1.0/images?project=foo | jq --exit-status '.error == "Certificate is restricted" and .error_code == 403'
    query /1.0/images?recursion=1\&project=foo  | jq --exit-status '.error == "Certificate is restricted" and .error_code == 403'
    query /1.0/images?project=bar | jq --exit-status '.error == "Certificate is restricted" and .error_code == 403'
    query /1.0/images?recursion=1\&project=bar  | jq --exit-status '.error == "Certificate is restricted" and .error_code == 403'
    query /1.0/images?all-projects=true  | jq --exit-status '.error == "Certificate is restricted" and .error_code == 403'
    query /1.0/images?recursion=1\&all-projects=true  | jq --exit-status '.error == "Certificate is restricted" and .error_code == 403'
  elif [ "${CERT_NAME}" = "fine-grained" ]; then
    # Fine-grained identities with no permissions see a generic 404 for non-default projects, and a 200 with an empty list if using "all-projects".
    query /1.0/images?project=foo | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?recursion=1\&project=foo | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?project=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?recursion=1\&project=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
    query /1.0/images?all-projects=true | jq --exit-status '(.metadata | length) == 0 and .status_code == 200'
    query /1.0/images?recursion=1\&all-projects=true | jq --exit-status '(.metadata | length) == 0 and .status_code == 200'
  else
      echo "Unexpected certificate name: ${CERT_NAME}"
      false
  fi

  # All users see a not found error for the aliases.
  query /1.0/images/aliases/default-img | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/aliases/foo-img?project=foo | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/aliases/foo-img?project=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # Get the image fingerprint.
  fingerprint="$(lxc query /1.0/images/aliases/foo-img?project=foo | jq --exit-status --raw-output '.target')"

  # All users see a not found error when getting or exporting the image.
  query "/1.0/images/${fingerprint}?project=foo" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query "/1.0/images/${fingerprint}/export?project=foo" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query "/1.0/images/${fingerprint}?project=bar" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query "/1.0/images/${fingerprint}/export?project=bar" | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # No callers can use an invalid secret.
  query /1.0/images/"${fingerprint}"?project=foo\&secret=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"/export?project=foo\&secret=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"?project=bar\&secret=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"/export?project=bar\&secret=bar | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # Get a secret for "default-img" (in the default project).
  created="$(lxc -X POST query "/1.0/images/${fingerprint}/secret")"
  secret="$(echo "${created}" | jq --exit-status --raw-output '.metadata.secret')"
  op_id="$(echo "${created}" | jq --exit-status --raw-output '.id')"

  # All callers can view the image with a valid secret, and may do so more than once.
  query /1.0/images/"${fingerprint}"?secret="${secret}" | jq --exit-status '.status_code == 200'
  query /1.0/images/"${fingerprint}"?secret="${secret}" | jq --exit-status '.status_code == 200'

  # Viewing the image does not consume the token.
  lxc query "/1.0/operations/${op_id}" | jq --exit-status '.status == "Running"'

  # All callers can export the image with a valid secret.
  [ "$(query /1.0/images/"${fingerprint}"/export?secret="${secret}" -o /dev/null -w '%{http_code}')" = "200" ]

  # Exporting the image consumes the token.
  lxc query "/1.0/operations/${op_id}" | jq --exit-status '.status == "Cancelled"'

  # The secret can no longer be used to export or view the image.
  query /1.0/images/"${fingerprint}"/export?secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"?secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # Get another secret for "default-img" and use it to export the image without viewing it first.
  secret="$(lxc -X POST query "/1.0/images/${fingerprint}/secret" | jq --exit-status --raw-output '.metadata.secret')"
  [ "$(query /1.0/images/"${fingerprint}"/export?secret="${secret}" -o /dev/null -w '%{http_code}')" = "200" ]

  # The secret can only be used once to export the image.
  query /1.0/images/"${fingerprint}"/export?secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"?secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # Get a secret for "foo-img" (in the foo project).
  secret="$(lxc -X POST query "/1.0/images/${fingerprint}/secret?project=foo" | jq --exit-status --raw-output '.metadata.secret')"

  # All callers can view the image with a valid secret, and may do so more than once.
  query /1.0/images/"${fingerprint}"?project=foo\&secret="${secret}" | jq --exit-status '.status_code == 200'
  query /1.0/images/"${fingerprint}"?project=foo\&secret="${secret}" | jq --exit-status '.status_code == 200'

  # All callers can export the image with a valid secret.
  [ "$(query /1.0/images/"${fingerprint}"/export?project=foo\&secret="${secret}" -o /dev/null -w '%{http_code}')" = "200" ]

  # The secret can no longer be used to export or view the image.
  query /1.0/images/"${fingerprint}"/export?project=foo\&secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"?project=foo\&secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # The secrets do not work 5 seconds after being used.
  sleep 5
  query /1.0/images/"${fingerprint}"?secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"/export?secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"?project=foo\&secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'
  query /1.0/images/"${fingerprint}"/export?project=foo\&secret="${secret}" | jq --exit-status '.error == "Not Found" and .error_code == 404'

  # Set the image in the default project to public.
  lxc image show "${fingerprint}" | sed -e "s/public: false/public: true/" | lxc image edit "${fingerprint}"

  # All callers can see the public image when listing.
  query /1.0/images | jq --exit-status '(.metadata | length) == 1 and .status_code == 200'
  query /1.0/images?project=default | jq --exit-status '(.metadata | length) == 1 and .status_code == 200'
  query /1.0/images?recursion=1 | jq --exit-status '(.metadata | length) == 1 and .status_code == 200'
  query /1.0/images?recursion=1\&project=default | jq --exit-status '(.metadata | length) == 1 and .status_code == 200'

  # All callers can view aliases of public images in the default project.
  query /1.0/images/aliases/default-img | jq --exit-status '.status_code == 200'
  query /1.0/images/aliases/default-img?project=default | jq --exit-status '.status_code == 200'

  # All callers can get the image with a prefix of 12 characters or more.
  query "/1.0/images/%25" | jq --exit-status '.error == "Image fingerprint prefix must contain 12 characters or more" and .error_code == 400'
  query "/1.0/images/${fingerprint:0:11}" | jq --exit-status '.error == "Image fingerprint prefix must contain 12 characters or more" and .error_code == 400'
  query "/1.0/images/%25${fingerprint:0:11}" | jq --exit-status '.error == "Failed validating image fingerprint: Hash must contain only lowercase hexadecimal characters" and .error_code == 400'
  query "/1.0/images/${fingerprint}abc" | jq --exit-status '.error == "Image fingerprint cannot be longer than 64 characters" and .error_code == 400'
  query "/1.0/images/${fingerprint:0:12}" | jq --exit-status '.status_code == 200'
  query "/1.0/images/${fingerprint}" | jq --exit-status '.status_code == 200'
  query "/1.0/images/${fingerprint}?project=default" | jq --exit-status '.status_code == 200'

  # Marking an image as public is forbidden when the image is in a non-default project. This is effectively testing the PUT request.
  if err_msg="$(lxc image show "${fingerprint}" --project foo | sed -e "s/public: false/public: true/" | lxc image edit "${fingerprint}" --project foo 2>&1)"; then
    echo "ERROR: Marking a non-default project image as public unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${err_msg}" | grep -Fq "Images can only be marked public in the default project"

  # Ensure that PATCH request also does not allow marking an image as public when the image is in a non-default project.
  if err_msg="$(lxc query -X PATCH "/1.0/images/${fingerprint}?project=foo" -d '{"public": true}' 2>&1)"; then
    echo "ERROR: Marking a non-default project image as public unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${err_msg}" | grep -Fq "Images can only be marked public in the default project"

  # Untrusted callers still cannot access the image in the non-default project.
  if [ -z "${CERT_NAME:-}" ]; then
    query "/1.0/images/aliases/foo-img?project=foo" | jq --exit-status '.error_code == 404'
    query "/1.0/images/${fingerprint}?project=foo" | jq --exit-status '.error_code == 404'
    query "/1.0/images/${fingerprint}/export?project=foo" | jq --exit-status '.error_code == 404'
    # Also assert with an invalid secret to prevent bypasses where any non-empty secret skips non-default restrictions.
    query "/1.0/images/${fingerprint}?project=foo&secret=bar" | jq --exit-status '.error_code == 404'
    query "/1.0/images/${fingerprint}/export?project=foo&secret=bar" | jq --exit-status '.error_code == 404'
  fi

  # All callers can export the public image if using a valid prefix.
  query "/1.0/images/%25/export" | jq --exit-status '.error == "Image fingerprint prefix must contain 12 characters or more" and .error_code == 400'
  query "/1.0/images/${fingerprint:0:11}/export" | jq --exit-status '.error == "Image fingerprint prefix must contain 12 characters or more" and .error_code == 400'
  query "/1.0/images/%25${fingerprint:0:11}/export" | jq --exit-status '.error == "Failed validating image fingerprint: Hash must contain only lowercase hexadecimal characters" and .error_code == 400'
  query "/1.0/images/${fingerprint}abc/export" | jq --exit-status '.error == "Image fingerprint cannot be longer than 64 characters" and .error_code == 400'
  query "/1.0/images/${fingerprint}/export" -o /dev/null
  query "/1.0/images/${fingerprint}/export?project=default" -o /dev/null
  query "/1.0/images/${fingerprint:0:12}/export?project=default" -o /dev/null

  # Clean up.
  lxc image delete "${fingerprint}" --project foo
  lxc project delete foo
  lxc image delete "${fingerprint}"
}

test_image_cached() {
  echo "==> Test that images are being cached consistently between projects."

  if lxc image alias list testimage | grep -wF "testimage"; then
    lxc image delete testimage
  fi

  # Set up a local LXD server as an image registry.
  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(< "${LXD2_DIR}/lxd.addr")

  LXD_DIR="${LXD2_DIR}" deps/import-busybox --alias testimage --public

  # Create an image registry backed by a public cluster link to the second LXD.
  create_public_cluster_link l2-link "${LXD2_ADDR}"
  lxc image registry create l2 cluster=l2-link source_project=default

  echo "==> Verify that image caching works correctly for the default project."

  # 1. Create a new instance in the default project with a remote image that is not stored locally.
  lxc init l2:testimage c1

  local fingerprint
  fingerprint="$(lxc config get c1 volatile.base_image)"

  lxc delete c1

  # 2. Check that the locally saved image is marked as cached.
  lxc image info "${fingerprint}" | grep -xF "Cached: yes"

  # 3. Explicitly copy the same remote image to local storage.
  lxc image copy l2:testimage local:

  # 4. Check that the locally saved image is now marked as non-cached.
  lxc image info "${fingerprint}" | grep -xF "Cached: no"

  lxc image delete "${fingerprint}"

  echo "==> Verify that image caching works correctly for a custom project with features.images=true."

  # 1. Create a new project p1. It has features.images=true by default.
  defaultPoolName="$(lxc profile device get default root pool)"
  lxc project create --storage "${defaultPoolName}" p1

  # 2. Create a new instance in the p1 project with a remote image that is not stored locally.
  lxc init l2:testimage c1 --target-project p1

  lxc delete c1 --project p1

  # 3. Check that the locally saved image is marked as cached.
  lxc image info "${fingerprint}" --project p1 | grep -xF "Cached: yes"

  # 4. Explicitly copy the same remote image to local storage.
  lxc image copy l2:testimage local: --target-project p1

  # 5. Check that the locally saved image is now marked as non-cached.
  lxc image info "${fingerprint}" --project p1 | grep -xF "Cached: no"

  lxc image delete "${fingerprint}" --project p1

  echo "==> Verify that image caching works correctly for a custom project with features.images=false."

  # 1. Set features.images=false for project p1.
  lxc project set p1 features.images=false

  # 2. Create a new instance in the p1 project with a remote image that is not stored locally.
  lxc init l2:testimage c1 --target-project p1

  lxc delete c1 --project p1

  # 3. Check that the locally saved image is marked as cached.
  lxc image info "${fingerprint}" --project p1 | grep -xF "Cached: yes"

  # 4. Explicitly copy the same remote image to local storage.
  lxc image copy l2:testimage local: --target-project p1

  # 5. Check that the locally saved image is now marked as non-cached.
  lxc image info "${fingerprint}" --project p1 | grep -xF "Cached: no"

  lxc image delete "${fingerprint}" --project p1

  echo "==> Verify that image caching works correctly across the projects."

  # 1. Set features.images=true for project p1.
  lxc project set p1 features.images=true

  # 2. Create a new instance in the default project with a remote image that is not stored locally.
  lxc init l2:testimage c1

  lxc delete c1

  # 3. Explicitly copy the same remote image to local storage in project p1.
  lxc image copy l2:testimage local: --target-project p1

  # 4. Check that the locally saved image in the default project is marked as cached.
  lxc image info "${fingerprint}" | grep -xF "Cached: yes"

  # 5. Check that the locally saved image in the p1 project is marked as non-cached.
  lxc image info "${fingerprint}" --project p1 | grep -xF "Cached: no"

  # Clean up.
  lxc image delete "${fingerprint}" --project p1
  lxc image delete "${fingerprint}"
  lxc project delete p1
  lxc image registry delete l2
  lxc cluster link delete l2-link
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

test_image_with_exec_output_symlink() {
  local tmpDir opID out ct_exec_path
  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)

  sub_test "Reject top-level symlink for exec-output directory on image unpack"

  # Export image.
  lxc image export images:alpine/edge "${tmpDir}/image"

  # Unpack image.
  mkdir "${tmpDir}/repack"
  xz -cd "${tmpDir}/image" | tar -f- -vx -C "${tmpDir}/repack"

  # Create symlink for exec-output.
  rm -rf "${tmpDir}/repack/exec-output"
  ln -s "${tmpDir}" "${tmpDir}/repack/exec-output"

  # Repack image.
  tar -cf- -C "${tmpDir}/repack" . | xz -c > "${tmpDir}/image"
  rm -rf "${tmpDir}/repack"

  # Import image and ensure instance initialization rejects the exec-output symlink.
  lxc image import "${tmpDir}"/* --alias image-repack
  if out=$(lxc launch image-repack c-repack 2>&1); then
    echo "ERROR: Launching instance with a top-level exec-output symlink unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -qF "disallowed entries"
  ! lxc info c-repack || false
  lxc image delete image-repack

  sub_test "Reject pre-existing top-level symlink for exec-output directory on recorded exec"

  ensure_import_testimage
  lxc launch testimage c-repack
  ct_exec_path="$(realpath "${LXD_DIR}/containers/c-repack")/exec-output"
  rm -rf "${ct_exec_path}"
  ln -s "${tmpDir}" "${ct_exec_path}"

  # Exec with record-output via REST API and confirm output is not written to symlinked host path.
  opID=$(lxc query -X POST /1.0/instances/c-repack/exec -d '{
    "command":["cat", "/etc/os-release"],
    "record-output":true
  }' | jq --raw-output --exit-status .id)

  op=$(lxc query "/1.0/operations/${opID}")
  echo "${op}" | jq --exit-status '.status == "Failure"'
  echo "${op}" | jq --exit-status '.err | contains("Entry \"exec-output\" is not a directory")'

  lxc delete -f c-repack
  lxc image delete testimage
  rm -rf "${tmpDir}"
}

test_image_import_metadata_not_regular_file() {
  local tmpDir imgDir imgTar out

  sub_test "Reject metadata that is overridden with a non-regular file when unpacking into an instance volume"

  for m in metadata.yaml backup.yaml root.img; do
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
    if [ "${m}" = "metadata.yaml" ]; then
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

  local monfile="${TEST_DIR}/image-secret-handling.jsonl"
  lxc_monitor_start "${monfile}" --type=operation --format=json
  local mon_pid="${LXC_MONITOR_PID}"

  sub_test "Image upload token secret is only returned on creation"
  local created upload_op_id upload_secret
  created="$(lxc query -X POST /1.0/images --data "{\"source\":{\"type\":\"image\",\"mode\":\"push\",\"fingerprint\":\"${fingerprint}\"}}")"
  upload_op_id="$(echo "${created}" | jq --exit-status --raw-output '.id')"
  upload_secret="$(echo "${created}" | jq --exit-status --raw-output '.metadata.secret')"
  echo "${created}" | jq --exit-status --arg fingerprint "${fingerprint}" '.class == "token" and .metadata.fingerprint == $fingerprint'
  [ -n "${upload_secret}" ]

  image_token_secret_hidden "${upload_op_id}" "${upload_secret}" "${monfile}"

  sub_test "Image download token secret is only returned on creation"
  local download_op_id download_secret
  created="$(lxc query -X POST "/1.0/images/${fingerprint}/secret")"
  download_op_id="$(echo "${created}" | jq --exit-status --raw-output '.id')"
  download_secret="$(echo "${created}" | jq --exit-status --raw-output '.metadata.secret')"
  echo "${created}" | jq --exit-status --arg fingerprint "${fingerprint}" '.class == "token" and .metadata.fingerprint == $fingerprint'
  [ -n "${download_secret}" ]

  image_token_secret_hidden "${download_op_id}" "${download_secret}" "${monfile}"

  lxc operation delete "${upload_op_id}"
  lxc operation delete "${download_op_id}"

  # Clean up.
  kill_go_proc "${mon_pid}" || true
  rm -f "${monfile}"
}

# image_upload_token_secret creates an image upload token for the given fingerprint and prints its secret.
# Usage: image_upload_token_secret <fingerprint>
image_upload_token_secret() {
  lxc query -X POST /1.0/images --data "{\"source\":{\"type\":\"image\",\"mode\":\"push\",\"fingerprint\":\"${1}\"}}" | jq --exit-status --raw-output '.metadata.secret'
}

# untrusted_images_post sends an untrusted POST request to /1.0/images using an image upload token.
# Usage: untrusted_images_post <secret> <fingerprint> [curl args...]
untrusted_images_post() {
  curl --insecure --silent -X POST -H "X-LXD-secret: ${1}" -H "X-LXD-fingerprint: ${2}" "${@:3}" "https://${LXD_ADDR}/1.0/images"
}

test_image_upload_token_restrictions() {
  ensure_import_testimage

  local tmpDir imgFile fingerprint testimage_fingerprint secret op_id
  tmpDir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  imgFile="${tmpDir}/image.tar.xz"
  testimage_fingerprint="$(lxc query /1.0/images/aliases/testimage | jq --exit-status --raw-output '.target')"

  # Build a minimal unified image tarball to upload.
  mkdir -p "${tmpDir}/image/rootfs"
  printf '%s\n' "architecture: $(uname -m)" "creation_date: $(date +%s)" > "${tmpDir}/image/metadata.yaml"
  tar -cf- -C "${tmpDir}/image" . | xz -c > "${imgFile}"
  fingerprint="$(sha256sum "${imgFile}" | cut -d' ' -f1)"

  local error_msg="Image upload tokens may only be used to upload image data"

  sub_test "Image upload token cannot be used with a JSON image source"
  secret="$(image_upload_token_secret "${fingerprint}")"
  untrusted_images_post "${secret}" "${fingerprint}" -H "Content-Type: application/json" --data "{\"source\":{\"type\":\"image\",\"fingerprint\":\"${testimage_fingerprint}\"}}" | \
    jq --exit-status --arg msg "${error_msg}" '.error_code == 403 and .error == $msg'

  # The token is single use, so it cannot subsequently be used to upload image data.
  untrusted_images_post "${secret}" "${fingerprint}" -H "Content-Type: application/octet-stream" --data-binary "@${imgFile}" | jq --exit-status '.error_code == 403'
  ! lxc image info "${fingerprint}" || false

  sub_test "Image upload token cannot be used with a JSON image source without a JSON content type"
  secret="$(image_upload_token_secret "${fingerprint}")"
  untrusted_images_post "${secret}" "${fingerprint}" -H "Content-Type: application/octet-stream" --data "{\"source\":{\"type\":\"image\",\"fingerprint\":\"${testimage_fingerprint}\"}}" | \
    jq --exit-status --arg msg "${error_msg}" '.error_code == 403 and .error == $msg'

  sub_test "Image upload token cannot be used to issue another image upload token"
  secret="$(image_upload_token_secret "${fingerprint}")"
  untrusted_images_post "${secret}" "${fingerprint}" -H "Content-Type: application/json" --data "{\"source\":{\"type\":\"image\",\"mode\":\"push\",\"fingerprint\":\"${fingerprint}\"}}" | \
    jq --exit-status --arg msg "${error_msg}" '.error_code == 403 and .error == $msg'

  # No image was created by any of the rejected requests.
  ! lxc image info "${fingerprint}" || false

  sub_test "Image upload token can be used to upload image data"
  secret="$(image_upload_token_secret "${fingerprint}")"
  op_id="$(untrusted_images_post "${secret}" "${fingerprint}" -H "Content-Type: application/octet-stream" --data-binary "@${imgFile}" | jq --exit-status --raw-output '.metadata.id')"
  lxc query "/1.0/operations/${op_id}/wait" | jq --exit-status '.status == "Success"'
  lxc image info "${fingerprint}"

  # Clean up.
  lxc image delete "${fingerprint}"
  rm -rf "${tmpDir}"
}

test_image_import_device_node() {
  local tmpDir imgTar format out

  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)

  ensure_import_testimage

  # Create device nodes from within a privileged container.
  # The /dev node is created in the rootfs by detaching the runtime /dev tmpfs first.
  lxc launch testimage c-mknod -c security.privileged=true
  lxc exec c-mknod -- sh -c 'umount -l /dev && mknod /dev/devnode c 1 3 && mknod /dev/.devnode c 1 3'
  lxc exec c-mknod -- sh -c 'mkdir -p /root && mknod /root/devnode c 1 3'

  # Overlay whiteouts (0:0 character devices) are allowed anywhere.
  lxc exec c-mknod -- mknod /root/whiteout c 0 0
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
  [ -c "${tmpDir}/src-all/rootfs/dev/.devnode" ]
  [ -c "${tmpDir}/src-all/rootfs/root/devnode" ]
  [ -c "${tmpDir}/src-all/rootfs/root/whiteout" ]

  # Create a copy of the image that only contains the device node under /dev and the whiteout.
  cp -a "${tmpDir}/src-all" "${tmpDir}/src-devonly"
  rm "${tmpDir}/src-devonly/rootfs/root/devnode"

  for format in tar squashfs-split squashfs-unified; do
    sub_test "Reject unpacking a ${format} image containing a device node outside /dev"
    import_device_node_image "${format}" "${tmpDir}/src-all" "${tmpDir}/out" image-mknod
    if out=$(lxc init image-mknod c1 2>&1); then
      echo "ERROR: Initializing an instance from a ${format} image with a device node unexpectedly succeeded" >&2
      exit 1
    fi

    if [ "${format}" == "tar" ]; then
      echo "${out}" | grep -E 'Cannot mknod: Operation not permitted'
    else
      echo "${out}" | grep 'create_inode: failed to create character device .* because Operation not permitted'
    fi

    lxc image delete image-mknod

    sub_test "Device nodes under /dev are skipped and whiteouts are kept when unpacking a ${format} image"
    import_device_node_image "${format}" "${tmpDir}/src-devonly" "${tmpDir}/out" image-mknod
    lxc init image-mknod c2
    lxc query "/1.0/instances/c2/files?path=/root" | jq --exit-status 'any(. == "whiteout")'

    # The /dev directory must exist in the unpacked rootfs but the device nodes must not.
    lxc query "/1.0/instances/c2/files?path=/dev" > /dev/null
    if lxc file pull c2/dev/devnode "${tmpDir}/devnode" || lxc file pull c2/dev/.devnode "${tmpDir}/devnode-hidden"; then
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
import sys
import tarfile

with tarfile.open(sys.argv[1], "w", format=tarfile.PAX_FORMAT) as tf:
    for name in (".", "etc", "dev", "rootfs", "rootfs/dev"):
        entry = tarfile.TarInfo(name)
        entry.type = tarfile.DIRTYPE
        entry.mode = 0o750 if name == "." else 0o755
        tf.addfile(entry)

    tf.addfile(tarfile.TarInfo("rootfs/dev/keep"))
    tf.addfile(tarfile.TarInfo("etc/selinux-control"))
    entry = tarfile.TarInfo("etc/selinux-check")
    entry.pax_headers = {
        "SCHILY.xattr.user.keep": "kept",
        "SCHILY.xattr.security.selinux": "unconfined_u:object_r:etc_t:s0\x00",
    }
    tf.addfile(entry)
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

test_image_import_vm_qcow2_external_file() {
  local tmpDir out

  if [ "${LXD_VM_TESTS}" = "0" ]; then
    export TEST_UNMET_REQUIREMENT="VM test currently disabled due to LXD_VM_TESTS=0"
    return 0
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
