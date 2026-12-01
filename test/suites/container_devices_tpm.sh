test_container_devices_tpm() {
  if ! command -v swtpm >/dev/null 2>&1; then
    echo "==> SKIP: No swtpm binary could be found"
    return
  fi

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"
  ctName="ct$$"
  lxc launch testimage "${ctName}"

  # Check adding a device with no path
  ! lxc config device add "${ctName}" test-dev-invalid tpm

  # Check that a path with a parent directory component is rejected
  ! lxc config device add "${ctName}" test-dev-escape tpm path=/dev/../../etc/tpm0 || false
  ! lxc config device add "${ctName}" test-dev-escape tpm path=/dev/tpm0 pathrm=/dev/../../etc/tpmrm0 || false

  # Add device
  lxc config device add "${ctName}" test-dev1 tpm path=/dev/tpm0 pathrm=/dev/tpmrm0
  lxc exec "${ctName}" -- stat /dev/tpm0
  lxc exec "${ctName}" -- stat /dev/tpmrm0

  # Check that both nodes carry the kernel's device numbers for the same TPM
  tpmSysfsDev="$(grep -lxF "$(stat -c '%Hr:%Lr' "${LXD_DIR}/devices/${ctName}/unix.test--dev1.dev-tpm0")" /sys/class/tpm/tpm*/dev)"
  [ "$(stat -c '%Hr:%Lr' "${LXD_DIR}/devices/${ctName}/unix.test--dev1.dev-tpmrm0")" = "$(< "${tpmSysfsDev//tpm/tpmrm}")" ]

  # Remove device
  lxc config device rm "${ctName}" test-dev1
  ! lxc exec "${ctName}" -- stat /dev/tpm0
  ! lxc exec "${ctName}" -- stat /dev/tpmrm0

  if pgrep -a -x swtpm | grep -F -- "${ctName}" >/dev/null; then
    echo "ERROR: swtpm is still running for ${ctName}"
    false
  fi

  check_empty "${LXD_DIR}/devices/${ctName}/"

  # Clean up
  lxc rm -f "${ctName}"
}
