test_container_devices_tpm() {
  if ! modprobe tpm_vtpm_proxy; then
    if [[ "$(uname -r)" =~ -azure$ ]]; then
      export TEST_UNMET_REQUIREMENT="Required tpm_vtpm_proxy.ko is missing"
      return 0
    fi

    install_packages "linux-modules-extra-$(uname -r)"
    modprobe tpm_vtpm_proxy
  fi

  ensure_import_testimage
  ctName="ct$$"
  lxc launch testimage "${ctName}"

  # Check adding a device with no path
  ! lxc config device add "${ctName}" test-dev-invalid tpm || false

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

  # Check that swtpm runs under an AppArmor profile of its own
  [[ "$(< "/proc/$(pgrep -f "^swtpm .*dir=${LXD_DIR}/")/attr/current")" == "lxd_swtpm-"*" (enforce)" ]]

  # Remove device
  lxc config device rm "${ctName}" test-dev1
  ! lxc exec "${ctName}" -- stat /dev/tpm0 || false
  ! lxc exec "${ctName}" -- stat /dev/tpmrm0 || false
  [ -z "$(find "${LXD_DIR}/security/apparmor/profiles/" -name 'lxd_swtpm-*' || echo fail)" ]

  # Check that no swtpm process or device files are left behind for this instance.
  if pgrep -a -x swtpm | grep -F -- "${ctName}" >/dev/null; then
    echo "::error:: 'swtpm' process left behind for ${ctName}"
    false
  fi

  check_empty "${LXD_DIR}/devices/${ctName}/"

  # Clean up
  lxc delete -f "${ctName}"
}
