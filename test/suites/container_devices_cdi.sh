_cdi_verify_amd_devices() {
  local ctName="$1"
  local device

  for device in /dev/dri/card1 /dev/dri/renderD128 /dev/kfd; do
    [ "$(lxc exec "${ctName}" -- stat -c '%F %t:%T' "${device}")" = "character special file 1:3" ]
  done
}

_cdi_verify_nvidia_edits() {
  local ctName="$1"
  local fixtureDir="$2"
  local mountinfo

  [ "$(lxc exec "${ctName}" -- readlink /var/run)" = "/run" ]
  [ "$(lxc exec "${ctName}" -- stat -c '%F %t:%T' "${fixtureDir}/test-device")" = "character special file 1:3" ]
  [ "$(lxc exec "${ctName}" -- stat -c '%F %t:%T' "${fixtureDir}/test-device-2")" = "character special file 1:3" ]
  [ "$(lxc exec "${ctName}" -- cat "${fixtureDir}/mount-file")" = "file-mount-from-cdi" ]
  [ "$(lxc exec "${ctName}" -- cat "${fixtureDir}/mount-dir/value")" = "directory-mount-from-cdi" ]
  [ "$(lxc exec "${ctName}" -- readlink "${fixtureDir}/mount-link")" = "mount-target" ]
  [ "$(lxc exec "${ctName}" -- cat "${fixtureDir}/mount-link")" = "symlink-target-from-cdi" ]

  mountinfo="$(lxc exec "${ctName}" -- cat /proc/self/mountinfo)"
  echo "${mountinfo}" | grep -wF "${fixtureDir}/mount-file"
  echo "${mountinfo}" | grep -wF "${fixtureDir}/mount-dir"

  if lxc exec "${ctName}" -- test -e /run/nvidia-container-devices/void; then
    echo "ERROR: NVIDIA runtime void mount was applied"
    exit 1
  fi
}

test_container_devices_cdi_amd() {
  if ! command -v amd-ctk >/dev/null 2>&1; then
    # shellcheck disable=SC2034 # Read by the test harness after this function returns.
    TEST_UNMET_REQUIREMENT="amd-ctk is not available"
    return
  fi

  local cdiCtName cdiFixtureDir cdiSpecDir cdiSpecFile cdiDeviceName device
  cdiCtName="cdi-amd-ct${$}"
  cdiFixtureDir="$(mktemp -d -p "${TEST_DIR}" lxd-cdi-amd-XXX)"
  cdiSpecDir="${cdiFixtureDir}/cdi"
  cdiSpecFile="${cdiSpecDir}/amd.json"
  cdiDeviceName="lxd-test-amd-${$}"

  sub_test "Generate a CPU-only AMD CDI spec"
  mkdir -p "${cdiSpecDir}"
  mknod -m 0666 "${cdiFixtureDir}/card1" c 1 3
  mknod -m 0666 "${cdiFixtureDir}/renderD128" c 1 3
  mknod -m 0666 "${cdiFixtureDir}/kfd" c 1 3
  # shellcheck disable=SC2016 # The output path is expanded by the nested shell.
  unshare --mount bash -c '
    set -eu
    mount -t tmpfs tmpfs /sys
    mkdir -p \
      /sys/module/amdgpu/drivers/pci:amdgpu/0000:01:00.0/drm/card1 \
      /sys/module/amdgpu/drivers/pci:amdgpu/0000:01:00.0/drm/renderD128 \
      /sys/class/kfd/kfd/topology/nodes/1
    printf "unique_id 1234\ndrm_render_minor 128\n" \
      > /sys/class/kfd/kfd/topology/nodes/1/properties
    amd-ctk cdi generate --output="$1"
  ' -- "${cdiSpecFile}"

  jq --exit-status '
    .kind == "amd.com/gpu" and
    (.devices | any(.name == "0" and (.containerEdits.deviceNodes | length) == 3))
  ' "${cdiSpecFile}" >/dev/null

  # amd-ctk v1.3.0 has no synthetic-device or CSV mode. Keep its generated
  # container paths and map them to safe temporary host nodes for the test.
  jq --exit-status \
    --arg name "${cdiDeviceName}" \
    --arg dir "${cdiFixtureDir}" \
    '
    .devices |= [
      .[] |
      select(.name == "0") |
      .name = $name |
      .containerEdits.deviceNodes[] |= (
        (if .path == "/dev/dri/card1" then . + {"hostPath": ($dir + "/card1")}
        elif .path == "/dev/dri/renderD128" then . + {"hostPath": ($dir + "/renderD128")}
        elif .path == "/dev/kfd" then . + {"hostPath": ($dir + "/kfd")}
        else .
        end) | del(.major, .minor)
      )
    ]
  ' "${cdiSpecFile}" > "${cdiSpecFile}.tmp"
  mv "${cdiSpecFile}.tmp" "${cdiSpecFile}"

  shutdown_lxd "${LXD_DIR}"
  LXD_TEST_CDI_SPEC_DIRS="${cdiSpecDir}" respawn_lxd "${LXD_DIR}" true

  sub_test "Boot a container with the generated AMD CDI spec"
  ensure_import_testimage
  lxc init testimage "${cdiCtName}"
  lxc config device add "${cdiCtName}" gpu-cdi gpu gputype=physical id="amd.com/gpu=${cdiDeviceName}"
  lxc start "${cdiCtName}"

  sub_test "Verify AMD CDI devices inside the container"
  _cdi_verify_amd_devices "${cdiCtName}"

  sub_test "Verify AMD CDI device hotplugging on a running container"
  lxc config device remove "${cdiCtName}" gpu-cdi
  for device in /dev/dri/card1 /dev/dri/renderD128 /dev/kfd; do
    if lxc exec "${cdiCtName}" -- test -e "${device}"; then
      echo "ERROR: AMD CDI device ${device} still present after removal"
      exit 1
    fi
  done

  lxc config device add "${cdiCtName}" gpu-cdi gpu gputype=physical id="amd.com/gpu=${cdiDeviceName}"
  _cdi_verify_amd_devices "${cdiCtName}"

  lxc delete -f "${cdiCtName}"

  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true
  rm -rf -- "${cdiFixtureDir}"
}

test_container_devices_cdi_nvidia() {
  if ! command -v nvidia-ctk >/dev/null 2>&1; then
    # shellcheck disable=SC2034 # Read by the test harness after this function returns.
    TEST_UNMET_REQUIREMENT="nvidia-ctk is not available"
    return
  fi

  local cdiCtName cdiFixtureDir cdiSpecDir cdiSpecFile cdiDeviceName
  cdiCtName="cdi-nvidia-ct${$}"
  cdiFixtureDir="$(mktemp -d -p "${TEST_DIR}" lxd-cdi-nvidia-XXX)"
  cdiSpecDir="${cdiFixtureDir}/cdi"
  cdiSpecFile="${cdiSpecDir}/nvidia.json"
  cdiDeviceName="lxd-test-nvidia-${$}"

  sub_test "Generate a CPU-only NVIDIA CDI spec"
  mkdir -p "${cdiSpecDir}" "${cdiFixtureDir}/mount-dir"
  printf 'file-mount-from-cdi\n' > "${cdiFixtureDir}/mount-file"
  printf 'directory-mount-from-cdi\n' > "${cdiFixtureDir}/mount-dir/value"
  printf 'symlink-target-from-cdi\n' > "${cdiFixtureDir}/mount-target"
  ln -s mount-target "${cdiFixtureDir}/mount-link"
  mknod -m 0666 "${cdiFixtureDir}/test-device" c 1 3
  mknod -m 0666 "${cdiFixtureDir}/test-device-2" c 1 3

  cat > "${cdiFixtureDir}/mounts.csv" <<EOF
dev, ${cdiFixtureDir}/test-device
dev, ${cdiFixtureDir}/test-device-2
lib, ${cdiFixtureDir}/mount-file
dir, ${cdiFixtureDir}/mount-dir
sym, ${cdiFixtureDir}/mount-link
EOF

  nvidia-ctk cdi generate \
    --mode=csv \
    --csv.file="${cdiFixtureDir}/mounts.csv" \
    --device-name-strategy=index \
    --class=gpu \
    --format=json \
    --output="${cdiSpecFile}"

  jq --exit-status '
    .kind == "nvidia.com/gpu" and
    (.devices | any(.name == "0" and (.containerEdits.deviceNodes | length) == 2)) and
    (.containerEdits.env | index("NVIDIA_VISIBLE_DEVICES=void") != null) and
    (.containerEdits.mounts | any(.hostPath == "/dev/null" and .containerPath == "/var/run/nvidia-container-devices/void"))
  ' "${cdiSpecFile}" >/dev/null

  jq --exit-status \
    --arg name "${cdiDeviceName}" \
    '.devices |= [.[] | select(.name == "0") | .name = $name]' \
    "${cdiSpecFile}" > "${cdiSpecFile}.tmp"
  mv "${cdiSpecFile}.tmp" "${cdiSpecFile}"

  shutdown_lxd "${LXD_DIR}"
  LXD_TEST_CDI_SPEC_DIRS="${cdiSpecDir}" respawn_lxd "${LXD_DIR}" true

  sub_test "Verify NVIDIA CDI hotplugging on a running container"
  ensure_import_testimage
  lxc launch testimage "${cdiCtName}"

  # Match regular distribution images where /var/run resolves through /run.
  lxc exec "${cdiCtName}" -- sh -c 'mkdir -p /var /run && rm -rf /var/run && ln -s /run /var/run'
  [ "$(lxc exec "${cdiCtName}" -- readlink /var/run)" = "/run" ]

  lxc config device add "${cdiCtName}" gpu-cdi gpu gputype=physical id="nvidia.com/gpu=${cdiDeviceName}"
  _cdi_verify_nvidia_edits "${cdiCtName}" "${cdiFixtureDir}"
  lxc config device remove "${cdiCtName}" gpu-cdi

  sub_test "Boot a container with the generated NVIDIA CDI spec"
  lxc stop -f "${cdiCtName}"
  lxc config device add "${cdiCtName}" gpu-cdi gpu gputype=physical id="nvidia.com/gpu=${cdiDeviceName}"
  lxc start "${cdiCtName}"

  sub_test "Verify CDI edits inside the container"
  _cdi_verify_nvidia_edits "${cdiCtName}" "${cdiFixtureDir}"

  if lxc exec "${cdiCtName}" -- env | grep -wF "NVIDIA_VISIBLE_DEVICES=void"; then
    echo "ERROR: NVIDIA runtime environment marker was applied"
    exit 1
  fi

  lxc delete -f "${cdiCtName}"

  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true
  rm -rf -- "${cdiFixtureDir}"
}
