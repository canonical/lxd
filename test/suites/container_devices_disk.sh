test_container_devices_disk() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc init testimage foo

  test_container_devices_disk_path_validation
  test_container_devices_disk_shift
  test_container_devices_raw_mount_options
  test_container_devices_disk_ceph
  test_container_devices_disk_cephfs
  test_container_devices_disk_socket
  test_container_devices_disk_char

  lxc delete -f foo
}

test_container_root_disk_update_revert() {
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "${lxd_backend}" != "zfs" ] && [ "${lxd_backend}" != "lvm" ]; then
    export TEST_UNMET_REQUIREMENT="Requires a storage driver whose root disk size is visible in df (zfs or lvm)"
    return 0
  fi

  ensure_import_testimage
  lxc launch testimage c1 -d root,size=100MiB

  local pool initialSize rootSize
  pool="$(lxc config device get c1 root pool)"
  initialSize="$(lxc config device get c1 root size)"
  [ -n "${initialSize}" ]
  rootSize="$(lxc exec c1 -- df -k / | awk 'NR == 2 {print $2}')"

  sub_test "A failed update does not resize the root disk"
  # Loading a missing kernel module fails after the devices are updated.
  if lxc query -X PATCH /1.0/instances/c1 --data "{\"config\": {\"linux.kernel_modules\": \"lxd-test-missing-module\"}, \"devices\": {\"root\": {\"type\": \"disk\", \"path\": \"/\", \"pool\": \"${pool}\", \"size\": \"200MiB\"}}}"; then
    echo "ERROR: Update with a missing kernel module succeeded"
    exit 1
  fi

  [ "$(lxc config device get c1 root size)" = "${initialSize}" ]
  [ "$(lxc exec c1 -- df -k / | awk 'NR == 2 {print $2}')" = "${rootSize}" ]

  lxc delete --force c1
}

test_container_devices_disk_path_validation() {
  # shellcheck disable=2039,3043
  local err

  sub_test "Verify a disk or unix device path with a parent directory component is rejected"
  err="$(! lxc config device add foo mnt-escape disk source=/tmp path=/mnt/../../etc 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" != "fail" ]
  echo "${err}" | grep -qF "Must not contain \"..\" path components"

  err="$(! lxc config device add foo unix-escape unix-char major=1 minor=3 path=/dev/../../etc/null 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" != "fail" ]
  echo "${err}" | grep -qF "Must not contain \"..\" path components"

  # The source is used as the path inside the container when path is not set.
  err="$(! lxc config device add foo unix-escape unix-char major=1 minor=3 "source=${TEST_DIR}/dev/../../etc/null" 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" != "fail" ]
  echo "${err}" | grep -qF "Must not contain \"..\" path components"

  sub_test "Verify a disk device path with control characters or quotes is rejected"
  # A path with a newline would otherwise break out of a quoted value in a
  # server-generated host pathname and the generated QEMU configuration file.
  err="$(! lxc config device add foo mnt-inject disk source=/tmp "path=$(printf '/mnt/x\n[mon]')" 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" != "fail" ]
  echo "${err}" | grep -qF "Must not contain quotes or control characters"

  # A path with a double quote is rejected for the same reason.
  err="$(! lxc config device add foo mnt-inject disk source=/tmp 'path=/mnt/x\"foo' 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" != "fail" ]
  echo "${err}" | grep -qF "Must not contain quotes or control characters"

  # A normal path is still accepted.
  lxc config device add foo mnt-ok disk source=/tmp path=/mnt/ok
  lxc config device remove foo mnt-ok

  sub_test "Verify a pool-backed disk on a path that is no longer valid can still be stopped and removed"
  # Attach a custom volume to the running instance, then rewrite its path in the database to a
  # relative path that an older LXD accepted. The device fails validation but must still stop.
  POOL="lxdtest-$(basename "${LXD_DIR}")"
  lxc storage volume create "${POOL}" vol-legacy
  lxc config device add foo mnt-legacy disk pool="${POOL}" source=vol-legacy path=/mnt/legacy
  lxc start foo
  lxd sql global "UPDATE instances_devices_config SET value='mnt/legacy' WHERE key='path' AND value='/mnt/legacy'"
  [ "$(lxc config device get foo mnt-legacy path)" = "mnt/legacy" ]

  # Stopping the instance runs the disk stop hooks for the invalid device.
  lxc stop -f foo
  [ "$(lxc list -f csv -c s foo)" = "STOPPED" ]

  # The instance does not start until the user corrects the path.
  err="$(! lxc start foo 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" != "fail" ]
  echo "${err}" | grep -qF "Must be an absolute path"

  # Removing the invalid device from a running instance runs the same stop hooks.
  lxc config device set foo mnt-legacy path=/mnt/legacy
  lxc start foo
  lxd sql global "UPDATE instances_devices_config SET value='mnt/legacy' WHERE key='path' AND value='/mnt/legacy'"
  lxc config device remove foo mnt-legacy
  lxc stop -f foo
  lxc storage volume delete "${POOL}" vol-legacy
}

test_container_devices_disk_shift() {
  # shellcheck disable=2039,3043
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")

  if [ -n "${LXD_IDMAPPED_MOUNTS_DISABLE:-}" ]; then
    return
  fi

  if [ "${lxd_backend}" = "zfs" ]; then
    # ZFS 2.2 is required for idmapped mounts support.
    zfs_version=$(zfs --version | grep -m 1 '^zfs-' | cut -d '-' -f 2)
    if [ "$(printf '%s\n' "$zfs_version" "2.2" | sort -V | head -n1)" = "$zfs_version" ]; then
      if [ "$zfs_version" != "2.2" ]; then
        echo "ZFS version is less than 2.2. Skipping idmapped mounts tests."
        return
      else
        echo "ZFS version is 2.2. Idmapped mounts are supported with ZFS."
      fi
    else
      echo "ZFS version is greater than 2.2. Idmapped mounts are supported with ZFS."
    fi
  fi

  # Test basic shifting
  mkdir -p "${TEST_DIR}/shift-source"
  touch "${TEST_DIR}/shift-source/a"
  chown 123:456 "${TEST_DIR}/shift-source/a"

  lxc start foo
  lxc config device add foo idmapped_mount disk source="${TEST_DIR}/shift-source" path=/mnt
  [ "$(lxc exec foo -- stat /mnt/a -c '%u:%g')" = "65534:65534" ] || false
  lxc config device remove foo idmapped_mount

  lxc config device add foo idmapped_mount disk source="${TEST_DIR}/shift-source" path=/mnt shift=true
  [ "$(lxc exec foo -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false

  lxc stop foo -f
  lxc start foo
  [ "$(lxc exec foo -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
  lxc config device remove foo idmapped_mount
  lxc stop foo -f

  # Test shifted custom volumes
  POOL=$(lxc profile device get default root pool)

  # Cannot set both security.shifted and security.unmapped.
  ! lxc storage volume create "${POOL}" foo-shift security.shifted=true security.unmapped=true || false

  lxc storage volume create "${POOL}" foo-shift security.shifted=true

  # Cannot set both security.shifted and security.unmapped.
  ! lxc storage volume set "${POOL}" foo-shift security.unmapped=true || false

  lxc start foo
  lxc launch testimage foo-priv -c security.privileged=true
  lxc launch testimage foo-isol1 -c security.idmap.isolated=true
  lxc launch testimage foo-isol2 -c security.idmap.isolated=true

  lxc config device add foo shifted disk pool="${POOL}" source=foo-shift path=/mnt
  lxc config device add foo-priv shifted disk pool="${POOL}" source=foo-shift path=/mnt
  lxc config device add foo-isol1 shifted disk pool="${POOL}" source=foo-shift path=/mnt
  lxc config device add foo-isol2 shifted disk pool="${POOL}" source=foo-shift path=/mnt

  lxc exec foo -- touch /mnt/a
  lxc exec foo -- chown 123:456 /mnt/a

  [ "$(lxc exec foo -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
  [ "$(lxc exec foo-priv -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
  [ "$(lxc exec foo-isol1 -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
  [ "$(lxc exec foo-isol2 -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false

  lxc delete -f foo-priv foo-isol1 foo-isol2
  lxc config device remove foo shifted
  lxc storage volume delete "${POOL}" foo-shift
  lxc stop foo -f
}

test_container_devices_raw_mount_options() {
  configure_loop_device loop_file_1 loop_device_1
  # shellcheck disable=SC2154
  mkfs.vfat "${loop_device_1}"

  lxc launch testimage foo-priv -c security.privileged=true

  lxc config device add foo-priv loop_raw_mount_options disk source="${loop_device_1}" path=/mnt
  [ "$(lxc exec foo-priv -- stat /mnt -c '%u:%g')" = "0:0" ] || false
  lxc exec foo-priv -- touch /mnt/foo
  lxc config device remove foo-priv loop_raw_mount_options

  lxc config device add foo-priv loop_raw_mount_options disk source="${loop_device_1}" path=/mnt raw.mount.options=uid=123,gid=456,ro
  [ "$(lxc exec foo-priv -- stat /mnt -c '%u:%g')" = "123:456" ] || false
  ! lxc exec foo-priv -- touch /mnt/foo || false
  lxc config device remove foo-priv loop_raw_mount_options

  lxc stop foo-priv -f
  lxc config device add foo-priv loop_raw_mount_options disk source="${loop_device_1}" path=/mnt raw.mount.options=uid=123,gid=456,ro
  lxc start foo-priv
  [ "$(lxc exec foo-priv -- stat /mnt -c '%u:%g')" = "123:456" ] || false
  ! lxc exec foo-priv -- touch /mnt/foo || false
  lxc config device remove foo-priv loop_raw_mount_options

  lxc delete -f foo-priv
  # shellcheck disable=SC2154
  deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
}

test_container_devices_disk_ceph() {
  # shellcheck disable=SC2039,3043
  local LXD_BACKEND

  LXD_BACKEND=$(storage_backend "$LXD_DIR")
  if ! [ "${LXD_BACKEND}" = "ceph" ]; then
    return
  fi

  RBD_POOL_NAME=lxdtest-$(basename "${LXD_DIR}")-disk
  ceph osd pool create "${RBD_POOL_NAME}" 1
  rbd create --pool "${RBD_POOL_NAME}" --size 50M my-volume
  RBD_DEVICE=$(rbd map --pool "${RBD_POOL_NAME}" my-volume)
  mkfs.ext4 -m0 "${RBD_DEVICE}"
  rbd unmap "${RBD_DEVICE}"

  lxc launch testimage ceph-disk -c security.privileged=true
  lxc config device add ceph-disk rbd disk source=ceph:"${RBD_POOL_NAME}"/my-volume ceph.user_name=admin ceph.cluster_name=ceph path=/ceph
  lxc exec ceph-disk -- stat /ceph/lost+found
  lxc restart ceph-disk --force
  lxc exec ceph-disk -- stat /ceph/lost+found
  lxc delete -f ceph-disk
  ceph osd pool rm "${RBD_POOL_NAME}" "${RBD_POOL_NAME}" --yes-i-really-really-mean-it
}

test_container_devices_disk_cephfs() {
  # shellcheck disable=SC2039,3043
  local LXD_BACKEND

  LXD_BACKEND=$(storage_backend "$LXD_DIR")
  if [ "${LXD_BACKEND}" != "ceph" ] || [ -z "${LXD_CEPH_CEPHFS:-}" ]; then
    return
  fi

  lxc launch testimage ceph-fs -c security.privileged=true
  lxc config device add ceph-fs fs disk source=cephfs:"${LXD_CEPH_CEPHFS}"/ ceph.user_name=admin ceph.cluster_name=ceph path=/cephfs
  lxc exec ceph-fs -- stat /cephfs
  lxc restart ceph-fs --force
  lxc exec ceph-fs -- stat /cephfs
  lxc delete -f ceph-fs
}

test_container_devices_disk_socket() {
  lxc start foo
  lxc config device add foo unix-socket disk source="${LXD_DIR}/unix.socket" path=/root/lxd.sock
  [ "$(lxc exec foo -- stat /root/lxd.sock -c '%F')" = "socket" ] || false
  lxc restart -f foo
  [ "$(lxc exec foo -- stat /root/lxd.sock -c '%F')" = "socket" ] || false
  lxc config device remove foo unix-socket
  lxc stop foo -f
}

test_container_devices_disk_char() {
  lxc start foo
  lxc config device add foo char disk source=/dev/zero path=/root/zero
  [ "$(lxc exec foo -- stat /root/zero -c '%F')" = "character special file" ] || false
  lxc restart -f foo
  [ "$(lxc exec foo -- stat /root/zero -c '%F')" = "character special file" ] || false
  lxc config device remove foo char
  lxc stop foo -f
}
