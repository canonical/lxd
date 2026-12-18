test_storage_driver_btrfs() {
  local lxd_backend

  lxd_backend=$(storage_backend "${LXD_DIR}")
  if [ "${lxd_backend}" != "btrfs" ]; then
    export TEST_UNMET_REQUIREMENT="btrfs specific test, not for ${lxd_backend}"
    return
  fi

  local LXD_STORAGE_DIR

  LXD_STORAGE_DIR=$(mktemp -d -p "${TEST_DIR}" XXXXXXXXX)
  spawn_lxd "${LXD_STORAGE_DIR}" false

  (
    set -e
    # shellcheck disable=2030
    LXD_DIR="${LXD_STORAGE_DIR}"

    # shellcheck disable=SC1009
    lxc storage create "lxdtest-$(basename "${LXD_DIR}")-pool1" btrfs size=128MiB
    lxc storage create "lxdtest-$(basename "${LXD_DIR}")-pool2" btrfs size=128MiB

    # Set default storage pool for image import.
    lxc profile device add default root disk path="/" pool="lxdtest-$(basename "${LXD_DIR}")-pool1"

    # Import image into default storage pool.
    ensure_import_testimage

    # Create first container in pool1 with subvolumes.
    lxc launch testimage c1pool1 -s "lxdtest-$(basename "${LXD_DIR}")-pool1"

    # Snapshot without any subvolumes (to test missing subvolume parent origin is handled).
    lxc snapshot c1pool1 snap0

    # Create some subvolumes and populate with test files. Mark the intermedia subvolume as read only.
    OWNER="$(stat -c %u:%g "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs")"
    btrfs subvolume create "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a"
    chown "${OWNER}" "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a"
    btrfs subvolume create "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b"
    chown "${OWNER}" "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b"
    btrfs subvolume create "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b/c"
    chown "${OWNER}" "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b/c"
    lxc exec c1pool1 -- touch /a/a1.txt
    lxc exec c1pool1 -- touch /a/b/b1.txt
    lxc exec c1pool1 -- touch /a/b/c/c1.txt
    btrfs property set "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b" ro true

    # Snapshot again now subvolumes exist.
    lxc snapshot c1pool1 snap1

    # Add some more files to subvolumes
    btrfs property set "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b" ro false
    lxc exec c1pool1 -- touch /a/a2.txt
    lxc exec c1pool1 -- touch /a/b/b2.txt
    lxc exec c1pool1 -- touch /a/b/c/c2.txt
    btrfs property set "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b" ro true
    lxc snapshot c1pool1 snap2

    # Copy container to other BTRFS storage pool (will use migration subsystem).
    lxc copy c1pool1 c1pool2 -s "lxdtest-$(basename "${LXD_DIR}")-pool2"
    lxc start c1pool2
    lxc exec c1pool2 -- stat /a/a2.txt
    lxc exec c1pool2 -- stat /a/b/b2.txt
    lxc exec c1pool2 -- stat /a/b/c/c2.txt

    # Test readonly property has been propagated.
    lxc exec c1pool2 -- touch /a/w.txt
    ! lxc exec c1pool2 -- touch /a/b/w.txt || false
    lxc exec c1pool2 -- touch /a/b/c/w.txt

    # Restore copied snapshot and check it is correct.
    lxc restore c1pool2 snap1
    lxc exec c1pool2 -- stat /a/a1.txt
    lxc exec c1pool2 -- stat /a/b/b1.txt
    lxc exec c1pool2 -- stat /a/b/c/c1.txt
    ! lxc exec c1pool2 -- stat /a/a2.txt || false
    ! lxc exec c1pool2 -- stat /a/b/b2.txt || false
    ! lxc exec c1pool2 -- stat /a/b/c/c2.txt || false

    # Test readonly property has been propagated in snapshot.
    lxc exec c1pool2 -- touch /a/w.txt
    ! lxc exec c1pool2 -- touch /a/b/w.txt || false
    lxc exec c1pool2 -- touch /a/b/c/w.txt
    lxc delete -f c1pool2

    # Copy snapshot to as a new instance on different pool.
    lxc copy c1pool1/snap1 c1pool2 -s "lxdtest-$(basename "${LXD_DIR}")-pool2"
    lxc start c1pool2
    lxc exec c1pool2 -- stat /a/a1.txt
    lxc exec c1pool2 -- stat /a/b/b1.txt
    lxc exec c1pool2 -- stat /a/b/c/c1.txt
    ! lxc exec c1pool2 -- stat /a/a2.txt || false
    ! lxc exec c1pool2 -- stat /a/b/b2.txt || false
    ! lxc exec c1pool2 -- stat /a/b/c/c2.txt || false

    # Test readonly property has been propagated in snapshot.
    lxc exec c1pool2 -- touch /a/w.txt
    ! lxc exec c1pool2 -- touch /a/b/w.txt || false
    lxc exec c1pool2 -- touch /a/b/c/w.txt
    lxc delete -f c1pool2

    sub_test "Refresh a cross-pool copy with nested subvolumes"
    lxc copy c1pool1 c1pool2 -s "lxdtest-$(basename "${LXD_DIR}")-pool2"
    lxc exec c1pool1 -- touch /a/a3.txt /a/b/c/c3.txt
    lxc snapshot c1pool1 snap3
    lxc copy --refresh c1pool1 c1pool2
    lxc query /1.0/instances/c1pool2/snapshots | jq --exit-status 'length == 4'
    lxc start c1pool2
    lxc exec c1pool2 -- stat /a/a2.txt /a/b/b2.txt /a/b/c/c2.txt
    lxc exec c1pool2 -- stat /a/a3.txt /a/b/c/c3.txt

    # Test readonly property has been propagated after refresh.
    lxc exec c1pool2 -- touch /a/w.txt
    if lxc exec c1pool2 -- touch /a/b/w.txt; then
      echo "ERROR: /a/b should be readonly after refresh"
      exit 1
    fi

    lxc exec c1pool2 -- touch /a/b/c/w.txt
    lxc delete -f c1pool2
    lxc exec c1pool1 -- rm /a/a3.txt /a/b/c/c3.txt
    lxc delete c1pool1/snap3

    # Delete /a in c1pool1 and restore snap 1.
    btrfs property set "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b" ro false
    btrfs subvol delete "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b/c"
    btrfs subvol delete "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a/b"
    btrfs subvol delete "${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1/containers/c1pool1/rootfs/a"
    lxc restore c1pool1 snap1
    lxc exec c1pool1 -- stat /a/a1.txt
    lxc exec c1pool1 -- stat /a/b/b1.txt
    lxc exec c1pool1 -- stat /a/b/c/c1.txt
    lxc exec c1pool1 -- touch /a/w.txt
    ! lxc exec c1pool1 -- touch /a/b/w.txt || false
    lxc exec c1pool1 -- touch /a/b/c/w.txt

    # Copy c1pool1 to same pool.
    lxc copy c1pool1 c2pool1
    lxc start c2pool1
    lxc exec c2pool1 -- stat /a/a1.txt
    lxc exec c2pool1 -- stat /a/b/b1.txt
    lxc exec c2pool1 -- stat /a/b/c/c1.txt

    # Test readonly property has been propagated.
    lxc exec c2pool1 -- touch /a/w.txt
    ! lxc exec c2pool1 -- touch /a/b/w.txt || false
    lxc exec c2pool1 -- touch /a/b/c/w.txt
    lxc delete -f c2pool1

    # Copy snap2 of c1pool1 to same pool as separate instance.
    lxc copy c1pool1/snap2 c2pool1
    lxc start c2pool1
    lxc exec c2pool1 -- stat /a/a2.txt
    lxc exec c2pool1 -- stat /a/b/b2.txt
    lxc exec c2pool1 -- stat /a/b/c/c2.txt

    # Test readonly property has been propagated.
    lxc exec c2pool1 -- touch /a/w.txt
    ! lxc exec c2pool1 -- touch /a/b/w.txt || false
    lxc exec c2pool1 -- touch /a/b/c/w.txt
    lxc delete -f c2pool1

    # Backup c1pool1 and test subvolumes can be restored.
    lxc export c1pool1 "${LXD_DIR}/c1pool1.tar.gz" --optimized-storage
    lxc delete -f c1pool1
    lxc import "${LXD_DIR}/c1pool1.tar.gz"
    lxc start c1pool1
    lxc exec c1pool1 -- stat /a/a1.txt
    lxc exec c1pool1 -- stat /a/b/b1.txt
    lxc exec c1pool1 -- stat /a/b/c/c1.txt

    # Test readonly property has been propagated.
    lxc exec c1pool1 -- touch /a/w.txt
    ! lxc exec c1pool1 -- touch /a/b/w.txt || false
    lxc exec c1pool1 -- touch /a/b/c/w.txt

    lxc delete -f c1pool1

    sub_test "Forged subvolume list entries are not followed"
    pool1_path="${LXD_DIR}/storage-pools/lxdtest-$(basename "${LXD_DIR}")-pool1"
    lxc init testimage victim -s "lxdtest-$(basename "${LXD_DIR}")-pool1"
    lxc init testimage attacker -s "lxdtest-$(basename "${LXD_DIR}")-pool1"
    echo secret > "${pool1_path}/containers/victim/rootfs/secret"

    # "btrfs subvolume list" prints paths unescaped, so a subvolume below a directory whose name contains a
    # line break makes it print a forged entry for "containers/attacker/rootfs/link", a symlink to the victim.
    forged_dir="${pool1_path}/containers/attacker/rootfs/$(printf 'a b\nID 1 gen 1 top level 5 path containers')"
    mkdir -p "${forged_dir}/attacker/rootfs"
    btrfs subvolume create "${forged_dir}/attacker/rootfs/link"
    ln -s ../../victim "${pool1_path}/containers/attacker/rootfs/link"
    btrfs subvolume list "${pool1_path}" | grep -xF "ID 1 gen 1 top level 5 path containers/attacker/rootfs/link"

    # Snapshotting must not copy the victim into the snapshot through the symlink.
    lxc snapshot attacker snap0
    [ -L "${pool1_path}/containers-snapshots/attacker/snap0/rootfs/link" ]
    if [ -e "${pool1_path}/containers-snapshots/attacker/snap0/rootfs/link/rootfs/secret" ]; then
      echo "ERROR: Snapshot of attacker contains the victim volume"
      exit 1
    fi

    lxc delete attacker/snap0

    # Deleting the instance must not delete the victim through the symlink. The real nested subvolume is
    # hidden from the listing by the line break, so the deletion fails until it is removed.
    lxc delete attacker || true
    [ "$(stat -c %i "${pool1_path}/containers/victim")" = "256" ]
    [ "$(cat "${pool1_path}/containers/victim/rootfs/secret")" = "secret" ]
    btrfs subvolume delete "${forged_dir}/attacker/rootfs/link"
    lxc delete attacker
    lxc delete victim

    lxc profile device remove default root
    lxc storage delete "lxdtest-$(basename "${LXD_DIR}")-pool1"
    lxc storage delete "lxdtest-$(basename "${LXD_DIR}")-pool2"

    # Test creating storage pool from exiting btrfs subvolume
    configure_loop_device loop_file_1 loop_device_1 128M
    # shellcheck disable=SC2154
    mkfs.btrfs "${loop_device_1}"
    basepath="$(pwd)/mnt"
    mkdir -p "${basepath}"
    mount "${loop_device_1}" "${basepath}"
    btrfs subvolume create "${basepath}/foo"
    btrfs subvolume create "${basepath}/foo/bar"

    # This should fail as the source itself has subvolumes.
    ! lxc storage create "lxdtest-$(basename "${LXD_DIR}")-pool1" btrfs source="${basepath}/foo" size=128MiB || false

    # This should work as the provided subvolume is empty.
    btrfs subvolume delete "${basepath}/foo/bar"
    lxc storage create "lxdtest-$(basename "${LXD_DIR}")-pool1" btrfs source="${basepath}/foo" size=128MiB
    lxc storage delete "lxdtest-$(basename "${LXD_DIR}")-pool1"

    umount "${basepath}"
    rmdir "${basepath}"
    # shellcheck disable=SC2154
    deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
  )

  # shellcheck disable=SC2031
  kill_lxd "${LXD_STORAGE_DIR}"
}
