test_storage_volume_recover() {
  LXD_IMPORT_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD_IMPORT_DIR}"
  spawn_lxd "${LXD_IMPORT_DIR}" true

  poolName=$(lxc profile device get default root pool)
  poolDriver=$(lxc storage show "${poolName}" | awk '/^driver:/ {print $2}')

  # Create custom block volume.
  lxc storage volume create "${poolName}" vol1 --type=block

  # Delete database entry of the created custom block volume.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol1'"

  # Ensure the custom block volume is no longer listed.
  ! lxc storage volume show "${poolName}" vol1 || false

  if [ "$poolDriver" = "zfs" ]; then
    # Create filesystem volume.
    lxc storage volume create "${poolName}" vol3

    # Create block_mode enabled volume.
    lxc storage volume create "${poolName}" vol4 zfs.block_mode=true size=200MiB

    # Delete database entries of the created custom volumes.
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol3'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol4'"

    # Ensure the custom volumes are no longer listed.
    ! lxc storage volume show "${poolName}" vol3 || false
    ! lxc storage volume show "${poolName}" vol4 || false
  fi

  # Recover custom block volume.
  cat <<EOF | lxd recover
no
yes
yes
EOF

  # Ensure custom storage volume has been recovered.
  lxc storage volume show "${poolName}" vol1 | grep -q 'content_type: block'

  if [ "$poolDriver" = "zfs" ]; then
    # Ensure custom storage volumes have been recovered.
    lxc storage volume show "${poolName}" vol3 | grep -q 'content_type: filesystem'
    lxc storage volume show "${poolName}" vol4 | grep -q 'content_type: filesystem'

    # Cleanup
    lxc storage volume delete "${poolName}" vol3
    lxc storage volume delete "${poolName}" vol4
  fi

  # Cleanup
  lxc storage volume delete "${poolName}" vol1
  shutdown_lxd "${LXD_IMPORT_DIR}"
}

test_container_recover() {
  LXD_IMPORT_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD_IMPORT_DIR}"
  spawn_lxd "${LXD_IMPORT_DIR}" true

  (
    set -e

    # shellcheck disable=SC2030
    LXD_DIR=${LXD_IMPORT_DIR}
    lxd_backend=$(storage_backend "$LXD_DIR")

    ensure_import_testimage

    poolName=$(lxc profile device get default root pool)
    poolDriver=$(lxc storage show "${poolName}" | awk '/^driver:/ {print $2}')

    lxc storage set "${poolName}" user.foo=bah
    lxc project create test -c features.images=false -c features.profiles=true -c features.storage.volumes=true
    lxc profile device add default root disk path=/ pool="${poolName}" --project test
    lxc profile device add default eth0 nic nictype=p2p --project test
    lxc project switch test

    # Basic no-op check.
    cat <<EOF | lxd recover | grep "No unknown storage pools or volumes found. Nothing to do."
no
yes
EOF

    # Recover container and custom volume that isn't mounted.
    lxc init testimage c1
    lxc storage volume create "${poolName}" vol1_test
    lxc storage volume attach "${poolName}" vol1_test c1 /mnt
    lxc start c1
    lxc exec c1 --project test -- mount | grep /mnt
    echo "hello world" | lxc exec c1 --project test -- tee /mnt/test.txt
    lxc exec c1 --project test -- grep -xF "hello world" /mnt/test.txt
    lxc stop -f c1
    lxc config set c1 snapshots.expiry 1d
    lxc snapshot c1
    lxc info c1
    snapshotExpiryDateBefore=$(lxc info c1 | grep -wF "snap0")

    lxc storage volume snapshot "${poolName}" vol1_test snap0
    lxc storage volume show "${poolName}" vol1_test
    lxc storage volume show "${poolName}" vol1_test/snap0

    # Remove container DB records and symlink.
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM instances WHERE name='c1'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='c1'"
    rm "${LXD_DIR}/containers/test_c1"

    # Remove mount directories if block backed storage.
    if [ "$poolDriver" != "dir" ] && [ "$poolDriver" != "btrfs" ] && [ "$poolDriver" != "cephfs" ]; then
      rmdir "${LXD_DIR}/storage-pools/${poolName}/containers/test_c1"
      rmdir "${LXD_DIR}/storage-pools/${poolName}/containers-snapshots/test_c1/snap0"
      rmdir "${LXD_DIR}/storage-pools/${poolName}/containers-snapshots/test_c1"
    fi

    # Remove custom volume DB record.
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol1_test'"

    # Remove mount directories if block backed storage.
    if [ "$poolDriver" != "dir" ] && [ "$poolDriver" != "btrfs" ] && [ "$poolDriver" != "cephfs" ]; then
      rmdir "${LXD_DIR}/storage-pools/${poolName}/custom/test_vol1_test"
      rmdir "${LXD_DIR}/storage-pools/${poolName}/custom-snapshots/test_vol1_test/snap0"
      rmdir "${LXD_DIR}/storage-pools/${poolName}/custom-snapshots/test_vol1_test"
    fi

    # Check container appears removed.
    ! ls "${LXD_DIR}/containers/test_c1" || false
    ! lxc info c1 || false
    ! lxc storage volume show "${poolName}" container/c1 || false
    ! lxc storage volume show "${poolName}" container/c1/snap0 || false

    if [ "$poolDriver" != "dir" ] && [ "$poolDriver" != "btrfs" ] && [ "$poolDriver" != "cephfs" ]; then
      ! ls "${LXD_DIR}/storage-pools/${poolName}/containers/test_c1" || false
      ! ls "${LXD_DIR}/storage-pools/${poolName}/containers-snapshots/test_c1" || false
    fi

    # Check custom volume appears removed.
    ! lxc storage volume show "${poolName}" vol1_test || false
    ! lxc storage volume show "${poolName}" vol1_test/snap0 || false

    # Shutdown LXD so pools are unmounted.
    shutdown_lxd "${LXD_DIR}"

    # Remove empty directory structures for pool drivers that don't have a mounted root.
    # This is so we can test the restoration of the storage pool directory structure.
    if [ "$poolDriver" != "dir" ] && [ "$poolDriver" != "btrfs" ] && [ "$poolDriver" != "cephfs" ]; then
      rm -rvf "${LXD_DIR}/storage-pools/${poolName}"
    fi

    respawn_lxd "${LXD_DIR}" true

    cat <<EOF | lxd recover
no
yes
yes
EOF

    # Check container mount directories have been restored.
    ls "${LXD_DIR}/containers/test_c1"
    ls "${LXD_DIR}/storage-pools/${poolName}/containers/test_c1"
    ls "${LXD_DIR}/storage-pools/${poolName}/containers-snapshots/test_c1/snap0"

    # Check custom volume mount directories have been restored.
    ls "${LXD_DIR}/storage-pools/${poolName}/custom/test_vol1_test"
    ls "${LXD_DIR}/storage-pools/${poolName}/custom-snapshots/test_vol1_test/snap0"

    # Check custom volume record exists with snapshot.
    lxc storage volume show "${poolName}" vol1_test
    lxc storage volume show "${poolName}" vol1_test/snap0

    # Check snapshot exists and container can be started.
    lxc info c1 | grep snap0
    lxc storage volume ls "${poolName}"
    lxc storage volume show "${poolName}" container/c1
    lxc storage volume show "${poolName}" container/c1/snap0
    lxc start c1
    lxc exec c1 --project test -- hostname

    # Check snapshot expiry date has been restored.
    snapshotExpiryDateAfter=$(lxc info c1 | grep -wF "snap0")
    [ "$snapshotExpiryDateBefore" = "$snapshotExpiryDateAfter" ]

    # Check custom volume accessible.
    lxc exec c1 --project test -- mount | grep /mnt
    lxc exec c1 --project test -- grep -xF "hello world" /mnt/test.txt

    # Check snashot can be restored.
    lxc restore c1 snap0
    lxc info c1
    lxc exec c1 --project test -- hostname

    # Recover container that is running.
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM instances WHERE name='c1'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='c1'"

    # Restart LXD so internal mount counters are cleared for deleted (but running) container.
    shutdown_lxd "${LXD_DIR}"
    respawn_lxd "${LXD_DIR}" true

    cat <<EOF | lxd recover
no
yes
yes
EOF

    lxc info c1 | grep snap0
    lxc exec c1 --project test -- hostname
    lxc restore c1 snap0
    lxc info c1
    lxc exec c1 --project test -- hostname

    # Test recover after pool DB config deletion too.
    poolConfigBefore=$(lxd sql global "SELECT key,value FROM storage_pools_config JOIN storage_pools ON storage_pools.id = storage_pools_config.storage_pool_id WHERE storage_pools.name = '${poolName}' ORDER BY key")
    poolSource=$(lxc storage get "${poolName}" source)
    poolExtraConfig=""

    case $poolDriver in
      lvm)
        poolExtraConfig="lvm.vg_name=$(lxc storage get "${poolName}" lvm.vg_name)
"
      ;;
      zfs)
        poolExtraConfig="zfs.pool_name=$(lxc storage get "${poolName}" zfs.pool_name)
"
      ;;
      ceph)
        poolExtraConfig="ceph.cluster_name=$(lxc storage get "${poolName}" ceph.cluster_name)
ceph.osd.pool_name=$(lxc storage get "${poolName}" ceph.osd.pool_name)
ceph.user.name=$(lxc storage get "${poolName}" ceph.user.name)
"
      ;;
    esac

    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM instances WHERE name='c1'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='c1'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_pools WHERE name='${poolName}'"

    cat <<EOF |lxd recover
yes
${poolName}
${poolDriver}
${poolSource}
${poolExtraConfig}
no
yes
yes
EOF

    # Check recovered pool config (from instance backup file) matches what originally was there.
    lxc storage show "${poolName}"
    poolConfigAfter=$(lxd sql global "SELECT key,value FROM storage_pools_config JOIN storage_pools ON storage_pools.id = storage_pools_config.storage_pool_id WHERE storage_pools.name = '${poolName}' ORDER BY key")
    echo "Before:"
    echo "${poolConfigBefore}"

    echo "After:"
    echo "${poolConfigAfter}"

    [ "${poolConfigBefore}" =  "${poolConfigAfter}" ] || false
    lxc storage show "${poolName}"

    lxc info c1 | grep snap0
    lxc exec c1 --project test -- ls
    lxc restore c1 snap0
    lxc info c1
    lxc exec c1 --project test -- ls
    lxc delete -f c1
    lxc storage volume delete "${poolName}" vol1_test
    lxc project switch default
    lxc project delete test
  )

  # shellcheck disable=SC2031,2269
  LXD_DIR=${LXD_DIR}
  kill_lxd "${LXD_IMPORT_DIR}"
}

test_backup_import() {
  test_backup_import_with_project
  test_backup_import_with_project fooproject
}

test_backup_import_with_project() {
  project="default"
  pool="lxdtest-$(basename "${LXD_DIR}")"

  if [ "$#" -ne 0 ]; then
    # Create a projects
    project="$1"
    lxc project create "$project"
    lxc project create "$project-b"
    lxc project switch "$project"

    deps/import-busybox --project "$project" --alias testimage
    deps/import-busybox --project "$project-b" --alias testimage

    # Add a root device to the default profile of the project
    lxc profile device add default root disk path="/" pool="${pool}"
    lxc profile device add default root disk path="/" pool="${pool}" --project "$project-b"
  fi

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc launch testimage c1
  lxc launch testimage c2
  lxc snapshot c2

  lxd_backend=$(storage_backend "$LXD_DIR")

  # container only

  # create backup
  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc export c1 "${LXD_DIR}/c1-optimized.tar.gz" --optimized-storage --instance-only
  fi

  lxc export c1 "${LXD_DIR}/c1.tar.gz" --instance-only
  lxc delete --force c1

  # import backup, and ensure it's valid and runnable
  lxc import "${LXD_DIR}/c1.tar.gz"
  lxc info c1
  lxc start c1
  lxc delete --force c1

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc import "${LXD_DIR}/c1-optimized.tar.gz"
    lxc info c1
    lxc start c1
    lxc delete --force c1

    if [ "$lxd_backend" = "btrfs" ]; then
      sub_test "Reject path traversal in BTRFS optimized backup"

      # A custom subvolume path in optimized_header.yaml must not be able to traverse out of the
      # volume mount point. Repack the backup unchanged first and require it to import. Afterwards,
      # replace the path and ensure import rejects it.
      tamper_dir="${LXD_DIR}/backup-tamper"
      mkdir "${tamper_dir}"
      tar --warning=no-timestamp -xzf "${LXD_DIR}/c1-optimized.tar.gz" -C "${tamper_dir}"

      tar -czf "${LXD_DIR}/c1-repacked-optimized.tar.gz" -C "${tamper_dir}" backup
      lxc import "${LXD_DIR}/c1-repacked-optimized.tar.gz"
      lxc delete --force c1

      sed -i 's|^- path: /$|- path: ../../../../etc/cron.d|' "${tamper_dir}/backup/optimized_header.yaml"
      tar -czf "${LXD_DIR}/c1-traversal-optimized.tar.gz" -C "${tamper_dir}" backup
      import_err="$(! lxc import "${LXD_DIR}/c1-traversal-optimized.tar.gz" custom 2>&1 || false)"
      grep -qF 'Subvolume path "../../../../etc/cron.d" must be within the volume' <<< "${import_err}"
      ! lxc info custom || false

      sub_test "Reject a BTRFS optimized backup whose stream leaves a symlink instead of a subvolume"

      # A send stream is a list of filesystem operations chosen by its author. Craft one that creates
      # a subvolume and also a symlink next to it, pointing at another instance. The symlink sorts
      # first in the receive directory and must not be taken as the received subvolume.
      vol_prefix=""
      if [ "${project}" != "default" ]; then
        vol_prefix="${project}_"
      fi

      symlink_target="${LXD_DIR}/storage-pools/${pool}/containers/${vol_prefix}c2"
      [ -d "${symlink_target}" ]
      sed -i 's|^- path: ../../../../etc/cron.d$|- path: /|' "${tamper_dir}/backup/optimized_header.yaml"
      python3 - "${symlink_target}" > "${tamper_dir}/backup/container.bin" << 'EOF'
import struct
import sys
import uuid


def crc32c(data):
    crc = 0
    for b in data:
        crc ^= b
        for _ in range(8):
            crc = (crc >> 1) ^ (0x82F63B78 if crc & 1 else 0)
    return crc


def tlv(attr, value):
    return struct.pack("<HH", attr, len(value)) + value


def cmd(kind, attrs):
    payload = b"".join(attrs)
    crc = crc32c(struct.pack("<IHI", len(payload), kind, 0) + payload)
    return struct.pack("<IHI", len(payload), kind, crc) + payload


stream = b"btrfs-stream\0" + struct.pack("<I", 1)
# BTRFS_SEND_C_SUBVOL with PATH, UUID and CTRANSID.
stream += cmd(1, [tlv(15, b"subvol"), tlv(1, uuid.uuid4().bytes), tlv(2, struct.pack("<Q", 1))])
# BTRFS_SEND_C_SYMLINK with PATH, INO and PATH_LINK, placed next to the subvolume.
stream += cmd(8, [tlv(15, b"../a"), tlv(3, struct.pack("<Q", 257)), tlv(17, sys.argv[1].encode())])
# BTRFS_SEND_C_END.
stream += cmd(21, [])
sys.stdout.buffer.write(stream)
EOF
      tar -czf "${LXD_DIR}/c1-symlink-optimized.tar.gz" -C "${tamper_dir}" backup
      import_err="$(! lxc import "${LXD_DIR}/c1-symlink-optimized.tar.gz" 2>&1 || false)"
      grep -qF 'Invalid received subvolume' <<< "${import_err}"
      ! lxc info c1 || false
      [ ! -L "${LXD_DIR}/storage-pools/${pool}/containers/${vol_prefix}c1" ]
      [ ! -e "${LXD_DIR}/storage-pools/${pool}/containers/${vol_prefix}c1" ]

      rm -rf "${tamper_dir}" "${LXD_DIR}/c1-repacked-optimized.tar.gz" "${LXD_DIR}/c1-traversal-optimized.tar.gz" "${LXD_DIR}/c1-symlink-optimized.tar.gz"

      sub_test "Reset owner and mode of instance subvolumes received from a BTRFS optimized backup"

      # The send stream carries the owner and mode of the subvolume root. An imported instance must
      # not keep them, as the instance directory would then be reachable by host users.
      lxc init testimage cowned
      cowned_path="${LXD_DIR}/storage-pools/${pool}/containers/${vol_prefix}cowned"
      cowned_snap_path="${LXD_DIR}/storage-pools/${pool}/containers-snapshots/${vol_prefix}cowned/snap0"
      chown 1000:1000 "${cowned_path}"
      chmod 0755 "${cowned_path}"
      lxc snapshot cowned snap0
      [ "$(stat -c %u:%g "${cowned_snap_path}")" = "1000:1000" ]
      lxc export cowned "${LXD_DIR}/cowned-optimized.tar.gz" --optimized-storage
      lxc delete cowned

      lxc import "${LXD_DIR}/cowned-optimized.tar.gz"
      [ "$(stat -c %u:%g:%a "${cowned_path}")" = "0:0:100" ]
      [ "$(stat -c %u:%g:%a "${cowned_snap_path}")" = "0:0:100" ]
      lxc delete cowned
      rm "${LXD_DIR}/cowned-optimized.tar.gz"
    fi
  fi

  # Special files, symlinks and hard links in the metadata area must be rejected on import.
  mkdir "${LXD_DIR}/special"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/special"
  mkfifo "${LXD_DIR}/special/backup/container/pipe"
  tar -czf "${LXD_DIR}/c1-special.tar.gz" -C "${LXD_DIR}/special" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-special.tar.gz" c1-special 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "special file in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1-special || false
  rm -rf "${LXD_DIR}/special" "${LXD_DIR}/c1-special.tar.gz"

  mkdir "${LXD_DIR}/symlink"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/symlink"
  mkdir -p "${LXD_DIR}/symlink/backup/container/templates"
  ln -s /etc/shadow "${LXD_DIR}/symlink/backup/container/templates/shadow.tpl"
  tar -czf "${LXD_DIR}/c1-symlink.tar.gz" -C "${LXD_DIR}/symlink" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-symlink.tar.gz" c1-symlink 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "symlink in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1-symlink || false
  rm -rf "${LXD_DIR}/symlink" "${LXD_DIR}/c1-symlink.tar.gz"

  mkdir "${LXD_DIR}/hardlink"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/hardlink"
  mkdir -p "${LXD_DIR}/hardlink/backup/container/templates"
  touch "${LXD_DIR}/hardlink/backup/container/rootfs/guestfile"
  ln "${LXD_DIR}/hardlink/backup/container/rootfs/guestfile" "${LXD_DIR}/hardlink/backup/container/templates/linked.tpl"
  tar -czf "${LXD_DIR}/c1-hardlink.tar.gz" -C "${LXD_DIR}/hardlink" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-hardlink.tar.gz" c1-hardlink 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "hard link in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1-hardlink || false
  rm -rf "${LXD_DIR}/hardlink" "${LXD_DIR}/c1-hardlink.tar.gz"

  # with snapshots

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc export c2 "${LXD_DIR}/c2-optimized.tar.gz" --optimized-storage
  fi

  lxc export c2 "${LXD_DIR}/c2.tar.gz"
  lxc delete --force c2

  # Disallowed entries hidden inside a snapshot's metadata area must also be rejected on import.
  mkdir "${LXD_DIR}/snap-symlink"
  tar -xzf "${LXD_DIR}/c2.tar.gz" -C "${LXD_DIR}/snap-symlink"
  mkdir -p "${LXD_DIR}/snap-symlink/backup/snapshots/snap0/templates"
  ln -s /etc/shadow "${LXD_DIR}/snap-symlink/backup/snapshots/snap0/templates/shadow.tpl"
  tar -czf "${LXD_DIR}/c2-snap-symlink.tar.gz" -C "${LXD_DIR}/snap-symlink" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c2-snap-symlink.tar.gz" c2-snap-symlink 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "symlink in snapshot metadata was not rejected on import"
    false
  fi

  ! lxc info c2-snap-symlink || false
  rm -rf "${LXD_DIR}/snap-symlink" "${LXD_DIR}/c2-snap-symlink.tar.gz"

  lxc import "${LXD_DIR}/c2.tar.gz"
  lxc import "${LXD_DIR}/c2.tar.gz" c3
  lxc info c2 | grep snap0
  lxc info c3 | grep snap0
  lxc start c2
  lxc start c3
  lxc stop c2 --force
  lxc stop c3 --force

  if [ "$#" -ne 0 ]; then
    # Import into different project (before deleting earlier import).
    lxc import "${LXD_DIR}/c2.tar.gz" --project "$project-b"
    lxc import "${LXD_DIR}/c2.tar.gz" --project "$project-b" c3
    lxc info c2 --project "$project-b" | grep snap0
    lxc info c3 --project "$project-b" | grep snap0
    lxc start c2 --project "$project-b"
    lxc start c3 --project "$project-b"
    lxc stop c2 --project "$project-b" --force
    lxc stop c3 --project "$project-b" --force
    lxc restore c2 snap0 --project "$project-b"
    lxc restore c3 snap0 --project "$project-b"
    lxc delete --force c2 --project "$project-b"
    lxc delete --force c3 --project "$project-b"
  fi

  lxc restore c2 snap0
  lxc restore c3 snap0
  lxc start c2
  lxc start c3
  lxc delete --force c2
  lxc delete --force c3


  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc import "${LXD_DIR}/c2-optimized.tar.gz"
    lxc import "${LXD_DIR}/c2-optimized.tar.gz" c3
    lxc info c2 | grep snap0
    lxc info c3 | grep snap0
    lxc start c2
    lxc start c3
    lxc stop c2 --force
    lxc stop c3 --force
    lxc restore c2 snap0
    lxc restore c3 snap0
    lxc start c2
    lxc start c3
    lxc delete --force c2
    lxc delete --force c3
  fi

  # Test exporting container and snapshot names that container hyphens.
  # Also check that the container storage volume config is correctly captured and restored.
  default_pool="$(lxc profile device get default root pool)"

  lxc launch testimage c1-foo
  lxc storage volume set "${default_pool}" container/c1-foo user.foo=c1-foo-snap0
  lxc snapshot c1-foo c1-foo-snap0
  lxc storage volume set "${default_pool}" container/c1-foo user.foo=c1-foo-snap1
  lxc snapshot c1-foo c1-foo-snap1
  lxc storage volume set "${default_pool}" container/c1-foo user.foo=post-c1-foo-snap1

  lxc export c1-foo "${LXD_DIR}/c1-foo.tar.gz"
  lxc delete --force c1-foo

  lxc import "${LXD_DIR}/c1-foo.tar.gz"
  lxc storage volume ls "${default_pool}"
  lxc storage volume get "${default_pool}" container/c1-foo user.foo | grep -Fx "post-c1-foo-snap1"
  lxc storage volume get "${default_pool}" container/c1-foo/c1-foo-snap0 user.foo | grep -Fx "c1-foo-snap0"
  lxc storage volume get "${default_pool}" container/c1-foo/c1-foo-snap1 user.foo | grep -Fx "c1-foo-snap1"
  lxc delete --force c1-foo

  # Create new storage pools
  lxc storage create pool_1 dir
  lxc storage create pool_2 dir

  # Export created container
  lxc init testimage c3 -s pool_1
  lxc export c3 "${LXD_DIR}/c3.tar.gz"

  # Remove container and storage pool
  lxc delete -f c3
  lxc storage delete pool_1

  # This should succeed as it will fall back on the default pool
  lxc import "${LXD_DIR}/c3.tar.gz"

  lxc delete -f c3

  # Remove root device
  lxc profile device remove default root

  # This should fail as the expected storage is not available, and there is no default
  ! lxc import "${LXD_DIR}/c3.tar.gz" || false

  # Specify pool explicitly; this should fails as the pool doesn't exist
  ! lxc import "${LXD_DIR}/c3.tar.gz" -s pool_1 || false

  # Specify pool explicitly
  lxc import "${LXD_DIR}/c3.tar.gz" -s pool_2

  sub_test "Refuse importing a backup onto an existing instance on another pool"
  local c3_dir="c3"
  if [ "${project}" != "default" ]; then
    c3_dir="${project}_c3"
  fi

  [ "$(readlink -e "${LXD_DIR}/containers/${c3_dir}")" = "${LXD_DIR}/storage-pools/pool_2/containers/${c3_dir}" ]
  local import_err
  import_err="$(! lxc import --quiet "${LXD_DIR}/c3.tar.gz" -s "${default_pool}" 2>&1 || echo fail)"
  echo "${import_err}"
  [ "$(tail -1 <<< "${import_err}")" = 'Error: Instance "c3" already exists' ]
  [ "$(readlink -e "${LXD_DIR}/containers/${c3_dir}")" = "${LXD_DIR}/storage-pools/pool_2/containers/${c3_dir}" ]
  [ -f "${LXD_DIR}/containers/${c3_dir}/backup.yaml" ]

  lxc delete c3

  # Reset default storage pool
  lxc profile device add default root disk path=/ pool="${default_pool}"

  lxc storage delete pool_2

  if [ "$#" -ne 0 ]; then
    lxc image rm testimage
    lxc image rm testimage --project "$project-b"
    lxc project switch default
    lxc project delete "$project"
    lxc project delete "$project-b"
  fi
}

test_backup_import_device_node() {
  local pool lxd_backend tmpDir mode kind out
  local -a modes exportFlags

  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxd_backend="$(storage_backend "${LXD_DIR}")"
  tmpDir="$(mktemp -d -p "${TEST_DIR}" XXX)"

  ensure_import_testimage

  modes=("non-optimized")
  if [ "${lxd_backend}" = "btrfs" ] || [ "${lxd_backend}" = "zfs" ]; then
    modes+=("optimized")
  fi

  # Device nodes are created from within a privileged container, in both its root disk and an attached custom volume.
  lxc init testimage c1 -c security.privileged=true
  lxc storage volume create "${pool}" vol1 size=1MiB
  lxc storage volume attach "${pool}" vol1 c1 /mnt

  lxc start c1
  lxc exec c1 -- mknod /root/devnode c 1 3
  lxc exec c1 -- mknod /mnt/devnode c 1 3
  lxc stop -f c1

  # Export the volumes with the device nodes present in the main volume.
  for mode in "${modes[@]}"; do
    exportFlags=(--compression none)
    if [ "${mode}" = "optimized" ]; then
      exportFlags+=(--optimized-storage)
    fi

    lxc export c1 "${tmpDir}/c1-main-${mode}.tar" --instance-only "${exportFlags[@]}"
    lxc storage volume export "${pool}" vol1 "${tmpDir}/vol1-main-${mode}.tar" --volume-only "${exportFlags[@]}"
  done

  # Snapshot the volumes then remove the device nodes so that they are only present in the snapshots.
  lxc snapshot c1 snap0
  lxc storage volume snapshot "${pool}" vol1 snap0
  lxc start c1
  lxc exec c1 -- rm /root/devnode /mnt/devnode
  lxc stop -f c1

  for mode in "${modes[@]}"; do
    exportFlags=(--compression none)
    if [ "${mode}" = "optimized" ]; then
      exportFlags+=(--optimized-storage)
    fi

    lxc export c1 "${tmpDir}/c1-snapshot-${mode}.tar" "${exportFlags[@]}"
    lxc storage volume export "${pool}" vol1 "${tmpDir}/vol1-snapshot-${mode}.tar" "${exportFlags[@]}"
    lxc export c1 "${tmpDir}/c1-clean-${mode}.tar" --instance-only "${exportFlags[@]}"
    lxc storage volume export "${pool}" vol1 "${tmpDir}/vol1-clean-${mode}.tar" --volume-only "${exportFlags[@]}"
  done

  for mode in "${modes[@]}"; do
    for kind in main snapshot; do
      sub_test "Reject importing a ${mode} instance backup containing a device node in the ${kind} volume"
      if out="$(lxc import "${tmpDir}/c1-${kind}-${mode}.tar" c2 2>&1)"; then
        echo "ERROR: Importing a ${mode} instance backup with a device node in the ${kind} volume unexpectedly succeeded" >&2
        exit 1
      fi

      # When using btrfs or zfs optimized storage, the device node is not caught until the
      # subsequent security scan, so the error message is from the scan, not apparmor.
      backup_import_err="Cannot mknod: Operation not permitted"
      if [ "${mode}" = "optimized" ]; then
        backup_import_err='Untrusted file tree contains device node'
      fi

      echo "${out}" | grep -F "${backup_import_err}"
      if lxc info c2 > /dev/null 2>&1; then
        echo "ERROR: Instance c2 unexpectedly exists after a rejected import" >&2
        exit 1
      fi

      sub_test "Reject importing a ${mode} custom volume backup containing a device node in the ${kind} volume"
      if out="$(lxc storage volume import "${pool}" "${tmpDir}/vol1-${kind}-${mode}.tar" vol2 2>&1)"; then
        echo "ERROR: Importing a ${mode} custom volume backup with a device node in the ${kind} volume unexpectedly succeeded" >&2
        exit 1
      fi

      echo "${out}" | grep -F "${backup_import_err}"
      if lxc storage volume show "${pool}" vol2 > /dev/null 2>&1; then
        echo "ERROR: Custom volume vol2 unexpectedly exists after a rejected import" >&2
        exit 1
      fi
    done

    sub_test "Import ${mode} backups without device nodes"
    lxc import "${tmpDir}/c1-clean-${mode}.tar" c2
    lxc delete c2
    lxc storage volume import "${pool}" "${tmpDir}/vol1-clean-${mode}.tar" vol2
    lxc storage volume delete "${pool}" vol2
  done

  sub_test "Non-optimized custom volume backup transform preserves symlinks and hardlinks across regex snapshot names"
  lxc storage volume create "${pool}" vol-transform size=1MiB
  lxc storage volume attach "${pool}" vol-transform c1 /mnt-transform
  lxc start c1
  lxc exec c1 -- mkdir -p /mnt-transform/sub
  lxc exec c1 -- sh -c 'printf hello > /mnt-transform/file.txt && ln /mnt-transform/file.txt /mnt-transform/sub/hardlink.txt'
  lxc exec c1 -- ln -s "backup/volume-snapshots/v1.0/untouched" /mnt-transform/sym-snap
  lxc exec c1 -- ln -s "backup/volume/untouched" /mnt-transform/sym-main
  lxc stop -f c1

  lxc storage volume snapshot "${pool}" vol-transform "v1.0"
  lxc storage volume export "${pool}" vol-transform "${tmpDir}/vol-transform.tar" --compression none
  lxc storage volume import "${pool}" "${tmpDir}/vol-transform.tar" vol-transform-restored

  lxc storage volume attach "${pool}" vol-transform-restored c1 /mnt-restored
  lxc start c1
  [ "$(lxc exec c1 -- readlink /mnt-restored/sym-snap)" = "backup/volume-snapshots/v1.0/untouched" ]
  [ "$(lxc exec c1 -- readlink /mnt-restored/sym-main)" = "backup/volume/untouched" ]
  [ "$(lxc exec c1 -- stat -c '%i' /mnt-restored/file.txt)" = "$(lxc exec c1 -- stat -c '%i' /mnt-restored/sub/hardlink.txt)" ]
  lxc stop -f c1
  lxc storage volume detach "${pool}" vol-transform c1
  lxc storage volume detach "${pool}" vol-transform-restored c1
  lxc storage volume delete "${pool}" vol-transform
  lxc storage volume delete "${pool}" vol-transform-restored

  lxc delete c1
  lxc storage volume delete "${pool}" vol1
  rm -rf "${tmpDir}"
}

test_backup_export() {
  test_backup_export_with_project
  test_backup_export_with_project fooproject
}

test_backup_export_with_project() {
  project="default"

  if [ "$#" -ne 0 ]; then
    # Create a project
    project="$1"
    lxc project create "$project"
    lxc project switch "$project"

    deps/import-busybox --project "$project" --alias testimage

    # Add a root device to the default profile of the project
    pool="lxdtest-$(basename "${LXD_DIR}")"
    lxc profile device add default root disk path="/" pool="${pool}"
  fi

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc launch testimage c1
  lxc snapshot c1

  mkdir "${LXD_DIR}/optimized" "${LXD_DIR}/non-optimized"
  lxd_backend=$(storage_backend "$LXD_DIR")

  # container only

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc export c1 "${LXD_DIR}/c1-optimized.tar.gz" --optimized-storage --instance-only
    tar --warning=no-timestamp -xzf "${LXD_DIR}/c1-optimized.tar.gz" -C "${LXD_DIR}/optimized"

    ls -l "${LXD_DIR}/optimized/backup/"
    [ -f "${LXD_DIR}/optimized/backup/index.yaml" ]
    [ -f "${LXD_DIR}/optimized/backup/container.bin" ]
    [ ! -d "${LXD_DIR}/optimized/backup/snapshots" ]
  fi

  lxc export c1 "${LXD_DIR}/c1.tar.gz" --instance-only
  tar --warning=no-timestamp -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/non-optimized"

  # check tarball content
  ls -l "${LXD_DIR}/non-optimized/backup/"
  [ -f "${LXD_DIR}/non-optimized/backup/index.yaml" ]
  [ -d "${LXD_DIR}/non-optimized/backup/container" ]
  [ ! -d "${LXD_DIR}/non-optimized/backup/snapshots" ]

  rm -rf "${LXD_DIR}/non-optimized/"* "${LXD_DIR}/optimized/"*

  # with snapshots

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc export c1 "${LXD_DIR}/c1-optimized.tar.gz" --optimized-storage
    tar --warning=no-timestamp -xzf "${LXD_DIR}/c1-optimized.tar.gz" -C "${LXD_DIR}/optimized"

    ls -l "${LXD_DIR}/optimized/backup/"
    [ -f "${LXD_DIR}/optimized/backup/index.yaml" ]
    [ -f "${LXD_DIR}/optimized/backup/container.bin" ]
    [ -f "${LXD_DIR}/optimized/backup/snapshots/snap0.bin" ]
  fi

  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  tar --warning=no-timestamp -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/non-optimized"

  # check tarball content
  ls -l "${LXD_DIR}/non-optimized/backup/"
  [ -f "${LXD_DIR}/non-optimized/backup/index.yaml" ]
  [ -d "${LXD_DIR}/non-optimized/backup/container" ]
  [ -d "${LXD_DIR}/non-optimized/backup/snapshots/snap0" ]

  lxc delete --force c1
  rm -rf "${LXD_DIR}/optimized" "${LXD_DIR}/non-optimized"

  # Check if hyphens cause issues when creating backups
  lxc launch testimage c1-foo
  lxc snapshot c1-foo

  lxc export c1-foo "${LXD_DIR}/c1-foo.tar.gz"

  lxc delete --force c1-foo

  if [ "$#" -ne 0 ]; then
    lxc image rm testimage
    lxc project switch default
    lxc project delete "$project"
  fi
}

test_backup_rename() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  if ! lxc query -X POST /1.0/containers/c1/backups/backupmissing -d '{\"name\": \"backupnewname\"}' --wait 2>&1 | grep -q "Error: Instance backup not found" ; then
    echo "invalid rename response for missing container"
    false
  fi

  lxc init testimage c1

  if ! lxc query -X POST /1.0/containers/c1/backups/backupmissing -d '{\"name\": \"backupnewname\"}' --wait 2>&1 | grep -q "Error: Instance backup not found" ; then
    echo "invalid rename response for missing backup"
    false
  fi

  # Create backup
  lxc query -X POST --wait -d '{\"name\":\"foo\"}' /1.0/instances/c1/backups

  # All backups should be listed
  lxc query /1.0/instances/c1/backups | jq .'[0]' | grep instances/c1/backups/foo

  # The specific backup should exist
  lxc query /1.0/instances/c1/backups/foo

  # Rename the container which should rename the backup(s) as well
  lxc mv c1 c2

  # All backups should be listed
  lxc query /1.0/instances/c2/backups | jq .'[0]' | grep instances/c2/backups/foo

  # The specific backup should exist
  lxc query /1.0/instances/c2/backups/foo

  # The old backup should not exist
  ! lxc query /1.0/instances/c1/backups/foo || false

  lxc delete --force c2
}

test_backup_volume_export() {
  test_backup_volume_export_with_project default "lxdtest-$(basename "${LXD_DIR}")"
  test_backup_volume_export_with_project fooproject "lxdtest-$(basename "${LXD_DIR}")"

  if [ "$lxd_backend" = "ceph" ] && [ -n "${LXD_CEPH_CEPHFS:-}" ]; then
    custom_vol_pool="lxdtest-$(basename "${LXD_DIR}")-cephfs"
    lxc storage create "${custom_vol_pool}" cephfs source="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")-cephfs"

    test_backup_volume_export_with_project default "${custom_vol_pool}"
    test_backup_volume_export_with_project fooproject "${custom_vol_pool}"

    lxc storage rm "${custom_vol_pool}"
  fi
}

test_backup_volume_export_with_project() {
  pool="lxdtest-$(basename "${LXD_DIR}")"
  project="$1"
  custom_vol_pool="$2"

  if [ "${project}" != "default" ]; then
    # Create a project.
    lxc project create "$project"
    lxc project create "$project-b"
    lxc project switch "$project"

    deps/import-busybox --project "$project" --alias testimage
    deps/import-busybox --project "$project-b" --alias testimage

    # Add a root device to the default profile of the project.
    lxc profile device add default root disk path="/" pool="${pool}"
  fi

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  mkdir "${LXD_DIR}/optimized" "${LXD_DIR}/non-optimized"
  lxd_backend=$(storage_backend "$LXD_DIR")

  # Create test container.
  lxc init testimage c1

  # Create custom storage volume.
  lxc storage volume create "${custom_vol_pool}" testvol

  # Attach storage volume to the test container and start.
  lxc storage volume attach "${custom_vol_pool}" testvol c1 /mnt
  lxc start c1

  # Create file on the custom volume.
  echo foo | lxc file push - c1/mnt/test
  LXC_LOCAL='' lxc_remote exec c1 -- sync /mnt/test

  # Snapshot the custom volume.
  lxc storage volume set "${custom_vol_pool}" testvol user.foo=test-snap0
  lxc storage volume snapshot "${custom_vol_pool}" testvol test-snap0

  # Change the content (the snapshot will contain the old value).
  echo bar | lxc file push - c1/mnt/test
  LXC_LOCAL='' lxc_remote exec c1 -- sync /mnt/test

  lxc storage volume set "${custom_vol_pool}" testvol user.foo=test-snap1
  lxc storage volume snapshot "${custom_vol_pool}" testvol test-snap1
  lxc storage volume set "${custom_vol_pool}" testvol user.foo=post-test-snap1

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    # Create optimized backup without snapshots.
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.tar.gz" --volume-only --optimized-storage

    [ -f "${LXD_DIR}/testvol-optimized.tar.gz" ]

    # Extract backup tarball.
    tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol-optimized.tar.gz" -C "${LXD_DIR}/optimized"

    ls -l "${LXD_DIR}/optimized/backup/"
    [ -f "${LXD_DIR}/optimized/backup/index.yaml" ]
    [ -f "${LXD_DIR}/optimized/backup/volume.bin" ]
    [ ! -d "${LXD_DIR}/optimized/backup/volume-snapshots" ]
  fi

  # Create non-optimized backup without snapshots.
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.tar.gz" --volume-only

  [ -f "${LXD_DIR}/testvol.tar.gz" ]

  # Extract non-optimized backup tarball.
  tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol.tar.gz" -C "${LXD_DIR}/non-optimized"

  # Check tarball content.
  ls -l "${LXD_DIR}/non-optimized/backup/"
  [ -f "${LXD_DIR}/non-optimized/backup/index.yaml" ]
  [ -d "${LXD_DIR}/non-optimized/backup/volume" ]
  [ "$(cat "${LXD_DIR}/non-optimized/backup/volume/test")" = "bar" ]
  [ ! -d "${LXD_DIR}/non-optimized/backup/volume-snapshots" ]

  ! grep -q -- '- test-snap0' "${LXD_DIR}/non-optimized/backup/index.yaml" || false

  rm -rf "${LXD_DIR}/non-optimized/"*
  rm "${LXD_DIR}/testvol.tar.gz"

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    # Create optimized backup with snapshots.
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.tar.gz" --optimized-storage

    [ -f "${LXD_DIR}/testvol-optimized.tar.gz" ]

    # Extract backup tarball.
    tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol-optimized.tar.gz" -C "${LXD_DIR}/optimized"

    ls -l "${LXD_DIR}/optimized/backup/"
    [ -f "${LXD_DIR}/optimized/backup/index.yaml" ]
    [ -f "${LXD_DIR}/optimized/backup/volume.bin" ]
    [ -f "${LXD_DIR}/optimized/backup/volume-snapshots/test-snap0.bin" ]
  fi

  # Create non-optimized backup with snapshots.
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.tar.gz"

  [ -f "${LXD_DIR}/testvol.tar.gz" ]

  # Extract backup tarball.
  tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol.tar.gz" -C "${LXD_DIR}/non-optimized"

  # Check tarball content.
  ls -l "${LXD_DIR}/non-optimized/backup/"
  [ -f "${LXD_DIR}/non-optimized/backup/index.yaml" ]
  [ -d "${LXD_DIR}/non-optimized/backup/volume" ]
  [ "$(cat "${LXD_DIR}/non-optimized/backup/volume/test")" = "bar" ]
  [ -d "${LXD_DIR}/non-optimized/backup/volume-snapshots/test-snap0" ]
  [  "$(cat "${LXD_DIR}/non-optimized/backup/volume-snapshots/test-snap0/test")" = "foo" ]

  grep -q -- '- test-snap0' "${LXD_DIR}/non-optimized/backup/index.yaml"

  rm -rf "${LXD_DIR}/non-optimized/"*

  # Test non-optimized import.
  lxc stop -f c1
  lxc storage volume detach "${custom_vol_pool}" testvol c1
  lxc storage volume delete "${custom_vol_pool}" testvol
  lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol.tar.gz"
  lxc storage volume ls "${custom_vol_pool}"
  lxc storage volume get "${custom_vol_pool}" testvol user.foo | grep -Fx "post-test-snap1"
  lxc storage volume show "${custom_vol_pool}" testvol/test-snap0
  lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 user.foo | grep -Fx "test-snap0"
  lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 user.foo | grep -Fx "test-snap1"

  lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol.tar.gz" testvol2
  lxc storage volume attach "${custom_vol_pool}" testvol c1 /mnt
  lxc storage volume attach "${custom_vol_pool}" testvol2 c1 /mnt2
  lxc start c1
  lxc exec c1 --project "$project" -- stat /mnt/test
  lxc exec c1 --project "$project" -- stat /mnt2/test
  lxc stop -f c1

  if [ "${project}" != "default" ]; then
    # Import into different project (before deleting earlier import).
    lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol.tar.gz" --project "$project-b"
    lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol.tar.gz" --project "$project-b" testvol2
    lxc storage volume delete "${custom_vol_pool}" testvol --project "$project-b"
    lxc storage volume delete "${custom_vol_pool}" testvol2 --project "$project-b"
  fi

  # Test optimized import.
  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc storage volume detach "${custom_vol_pool}" testvol c1
    lxc storage volume detach "${custom_vol_pool}" testvol2 c1
    lxc storage volume delete "${custom_vol_pool}" testvol
    lxc storage volume delete "${custom_vol_pool}" testvol2
    lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol-optimized.tar.gz"
    lxc storage volume ls "${custom_vol_pool}"
    lxc storage volume get "${custom_vol_pool}" testvol user.foo | grep -Fx "post-test-snap1"
    lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 user.foo | grep -Fx "test-snap0"
    lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 user.foo | grep -Fx "test-snap1"

    lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol-optimized.tar.gz" testvol2
    lxc storage volume attach "${custom_vol_pool}" testvol c1 /mnt
    lxc storage volume attach "${custom_vol_pool}" testvol2 c1 /mnt2
    lxc start c1
    lxc exec c1 --project "$project" -- stat /mnt/test
    lxc exec c1 --project "$project" -- stat /mnt2/test
    lxc stop -f c1

    if [ "${project}" != "default" ]; then
      # Import into different project (before deleting earlier import).
      lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol-optimized.tar.gz" --project "$project-b"
      lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol-optimized.tar.gz" --project "$project-b" testvol2
      lxc storage volume delete "${custom_vol_pool}" testvol --project "$project-b"
      lxc storage volume delete "${custom_vol_pool}" testvol2 --project "$project-b"
    fi
  fi

  # Clean up.
  rm -rf "${LXD_DIR}/non-optimized/"* "${LXD_DIR}/optimized/"*
  lxc storage volume detach "${custom_vol_pool}" testvol c1
  lxc storage volume detach "${custom_vol_pool}" testvol2 c1
  lxc storage volume rm "${custom_vol_pool}" testvol
  lxc storage volume rm "${custom_vol_pool}" testvol2
  lxc delete -f c1
  rmdir "${LXD_DIR}/optimized"
  rmdir "${LXD_DIR}/non-optimized"

  if [ "${project}" != "default" ]; then
    lxc project switch default
    lxc image rm testimage --project "$project"
    lxc image rm testimage --project "$project-b"
    lxc project delete "$project"
    lxc project delete "$project-b"
  fi
}

test_backup_volume_rename_delete() {
  ensure_has_localhost_remote "${LXD_ADDR}"

  pool="lxdtest-$(basename "${LXD_DIR}")"

  # Create test volume.
  lxc storage volume create "${pool}" vol1

  if ! lxc query -X POST /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/backupmissing -d '{\"name\": \"backupnewname\"}' --wait 2>&1 | grep -q "Error: Storage volume backup not found" ; then
    echo "invalid rename response for missing storage volume"
    false
  fi

  # Create backup.
  lxc query -X POST --wait -d '{\"name\":\"foo\"}' /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups

  # All backups should be listed.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups | jq .'[0]' | grep storage-pools/"${pool}"/volumes/custom/vol1/backups/foo

  # The specific backup should exist.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo
  stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1/foo

  # Delete backup and check it is removed from DB and disk.
  lxc query -X DELETE --wait /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo
  ! lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1 || false

  # Create backup again to test rename.
  lxc query -X POST --wait -d '{\"name\":\"foo\"}' /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups

  # Rename the container which should rename the backup(s) as well.
  lxc storage volume rename "${pool}" vol1 vol2

  # All backups should be listed.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups | jq .'[0]' | grep storage-pools/"${pool}"/volumes/custom/vol2/backups/foo

  # The specific backup should exist.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups/foo
  stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2/foo

  # The old backup should not exist.
  ! lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1 || false

  # Rename backup itself and check its renamed in DB and on disk.
  lxc query -X POST --wait -d '{\"name\":\"foo2\"}' /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups/foo
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups | jq .'[0]' | grep storage-pools/"${pool}"/volumes/custom/vol2/backups/foo2
  stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2/foo2
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2/foo || false

  # Remove volume and check the backups are removed too.
  lxc storage volume rm "${pool}" vol2
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2 || false
}

test_backup_different_instance_uuid() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  echo "==> Checking instances UUID during backup operation"
  lxc launch testimage c1
  initialUUID=$(lxc config get c1 volatile.uuid)
  initialGenerationID=$(lxc config get c1 volatile.uuid.generation)

  # export and import to trigger new UUID generation
  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  lxc delete -f c1
  lxc import "${LXD_DIR}/c1.tar.gz"

  newUUID=$(lxc config get c1 volatile.uuid)
  newGenerationID=$(lxc config get c1 volatile.uuid.generation)

  if [ "${initialGenerationID}" != "${newGenerationID}" ] || [ "${initialUUID}" != "${newUUID}" ]; then
    echo "==> UUID of the instance should remain the same after importing the backup file"
    false
  fi

  lxc delete -f c1
}

test_backup_volume_expiry() {
  poolName=$(lxc profile device get default root pool)

  # Create custom volume.
  lxc storage volume create "${poolName}" vol1

  # Check that a volume backup refuses an unknown compression argument.
  local output
  if output="$(DEBUG="" lxc query --request POST --data '{\"compression_algorithm\":\"gzip --keep\"}' /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups 2>&1)"; then
    echo "ERROR: Volume backup accepted an unknown compression argument" >&2
    exit 1
  fi

  echo "${output}" | grep -F 'Invalid compression argument "--keep"'

  # Create storage volume backups using the API directly.
  # The first one is created with an expiry date, the second one never expires.
  lxc query -X POST --wait -d '{\"expires_at\":\"2023-07-17T00:00:00Z\"}' /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups
  lxc query -X POST --wait -d '{}' /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups

  # Check that both backups are listed.
  [ "$(lxc query /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups | jq '.[]' | wc -l)" -eq 2 ]

  # Restart LXD which will trigger the task which removes expired volume backups.
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  # Check that there's only one backup remaining.
  [ "$(lxc query /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups | jq '.[]' | wc -l)" -eq 1 ]

  # Cleanup.
  lxc storage volume delete "${poolName}" vol1
}

test_backup_export_import_recover() {
  (
    set -e

    poolName=$(lxc profile device get default root pool)

    ensure_import_testimage
    ensure_has_localhost_remote "${LXD_ADDR}"

    # Create and export an instance.
    lxc launch testimage c1
    lxc export c1 "${LXD_DIR}/c1.tar.gz"
    lxc delete -f c1

    # Import instance and remove no longer required tarball.
    lxc import "${LXD_DIR}/c1.tar.gz" c2
    rm "${LXD_DIR}/c1.tar.gz"

    # Remove imported instance enteries from database.
    lxd sql global "delete from instances where name = 'c2'"
    lxd sql global "delete from storage_volumes where name = 'c2'"

    # Recover removed instance.
    cat <<EOF | lxd recover
no
yes
yes
EOF

    # Remove recovered instance.
    lxc delete -f c2
  )
}

test_backup_volume_import_optimized_size() {
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "${lxd_backend}" != "zfs" ] && [ "${lxd_backend}" != "btrfs" ]; then
    export TEST_UNMET_REQUIREMENT="Requires a storage driver with optimized volume backups (zfs or btrfs)"
    return 0
  fi

  local pool tamper_dir
  pool="lxdtest-$(basename "${LXD_DIR}")"
  tamper_dir="${LXD_DIR}/volume-tamper"

  lxc storage volume create "${pool}" vol1 --type=block size=20MiB
  lxc storage volume export "${pool}" vol1 "${LXD_DIR}/vol1.tar.gz" --volume-only --optimized-storage
  lxc storage volume delete "${pool}" vol1

  # Declare a smaller size than the volume in the backup has.
  mkdir "${tamper_dir}"
  tar --warning=no-timestamp -xzf "${LXD_DIR}/vol1.tar.gz" -C "${tamper_dir}"
  sed -i 's/size: 20MiB$/size: 1MiB/' "${tamper_dir}/backup/index.yaml"
  grep -qF 'size: 1MiB' "${tamper_dir}/backup/index.yaml"
  tar -czf "${LXD_DIR}/vol1-tampered.tar.gz" -C "${tamper_dir}" backup

  sub_test "Optimized volume import refuses a volume larger than its declared size"
  if lxc storage volume import "${pool}" "${LXD_DIR}/vol1-tampered.tar.gz" vol1; then
    echo "ERROR: Import of a volume larger than its declared size succeeded"
    exit 1
  fi

  ! lxc storage volume show "${pool}" vol1 || false

  rm -rf "${tamper_dir}" "${LXD_DIR}/vol1.tar.gz" "${LXD_DIR}/vol1-tampered.tar.gz"

  # Also check custom filesystem volumes whose real data exceeds the tampered size.
  ensure_import_testimage
  lxc storage volume create "${pool}" vol-fs --type=filesystem size=20MiB
  lxc launch testimage c-vol-fs
  lxc storage volume attach "${pool}" vol-fs c-vol-fs /mnt
  lxc exec c-vol-fs -- dd if=/dev/urandom of=/mnt/data bs=1M count=10
  lxc storage volume detach "${pool}" vol-fs c-vol-fs
  lxc delete -f c-vol-fs
  lxc storage volume export "${pool}" vol-fs "${LXD_DIR}/vol-fs.tar.gz" --volume-only --optimized-storage
  lxc storage volume delete "${pool}" vol-fs

  mkdir "${tamper_dir}"
  tar --warning=no-timestamp -xzf "${LXD_DIR}/vol-fs.tar.gz" -C "${tamper_dir}"
  sed -i 's/size: 20MiB$/size: 1MiB/' "${tamper_dir}/backup/index.yaml"
  grep -qF 'size: 1MiB' "${tamper_dir}/backup/index.yaml"
  tar -czf "${LXD_DIR}/vol-fs-tampered.tar.gz" -C "${tamper_dir}" backup

  sub_test "Optimized filesystem volume import refuses a volume larger than its declared size"
  if lxc storage volume import "${pool}" "${LXD_DIR}/vol-fs-tampered.tar.gz" vol-fs; then
    echo "ERROR: Import of a filesystem volume larger than its declared size succeeded"
    exit 1
  fi

  ! lxc storage volume show "${pool}" vol-fs || false

  rm -rf "${tamper_dir}" "${LXD_DIR}/vol-fs.tar.gz" "${LXD_DIR}/vol-fs-tampered.tar.gz"
}

test_backup_export_import_instance_only() {
  poolName=$(lxc profile device get default root pool)

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  # Create an instance with snapshot.
  lxc init testimage c1
  lxc snapshot c1

  # Export the instance and remove it.
  lxc export c1 "${LXD_DIR}/c1.tar.gz" --instance-only
  lxc delete -f c1

  # Import the instance from tarball.
  lxc import "${LXD_DIR}/c1.tar.gz"

  # Verify imported instance has no snapshots.
  [ "$(lxc query "/1.0/storage-pools/${poolName}/volumes/container/c1/snapshots" | jq "length == 0")" = "true" ]

  rm "${LXD_DIR}/c1.tar.gz"
  lxc delete -f c1
}

test_backup_inconsistent_config() {
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  # Create a restricted project and switch to it.
  # Allow snapshots so that backup archives containing snapshots can be imported;
  # this test is about config reconciliation, not snapshot restriction enforcement.
  lxc project create restricted \
    -c restricted=true \
    -c restricted.snapshots=allow
  lxc profile device add default root disk path=/ pool="${poolName}" --project restricted

  # Switch to restricted project to test imports.
  lxc project switch restricted

  tmpDir=$(mktemp -d -p "${TEST_DIR}" backups-XXX)

  # Create a new empty instance with a clean index and inconsistent backup config.
  mkdir -p "${tmpDir}/backup/container"
  mkdir -p "${tmpDir}/backup/snapshots/snap0"
  cat > "${tmpDir}/backup/index.yaml" <<EOF
version: 2
name: inconsistent-instance
backend: dir
pool: ${poolName}
type: container
optimized: false
snapshots:
  - snap0
config:
  container:
    name: inconsistent-instance
    architecture: x86_64
    type: container
    config: {}
    devices: {}
    expanded_config: {}
    expanded_devices:
      root:
        path: /
        pool: ${poolName}
        type: disk
    profiles:
      - default
    stateful: false
  pool:
    name: ${poolName}
    driver: dir
  volume:
    name: inconsistent-instance
    type: container
    pool: ${poolName}
    content_type: filesystem
    config:
      volatile.uuid: "96c0c029-e0f4-4d36-8a2a-49eaa4b1572f"
  volume_snapshots:
    - name: snap0
      content_type: filesystem
      config: {}
  snapshots:
    - name: snap0
      architecture: x86_64
EOF
  cat > "${tmpDir}/backup/container/backup.yaml" <<EOF
container:
  name: inconsistent-instance
  architecture: x86_64
  type: container
  config:
    security.privileged: "true"
  devices: {}
  expanded_config:
    security.privileged: "true"
  expanded_devices:
    root:
      path: /
      pool: ${poolName}
      type: disk
  profiles:
    - default
  stateful: false
pool:
  name: ${poolName}
  driver: dir
volume:
  name: inconsistent-instance
  type: container
  pool: ${poolName}
  content_type: filesystem
  config:
    volatile.uuid: "96c0c029-e0f4-4d36-8a2a-49eaa4b1572f"
volume_snapshots:
  - name: snap0
    content_type: filesystem
    config: {}
snapshots:
  - name: snap0
    architecture: x86_64
    config:
      security.privileged: "true"
EOF

  # Re-package the inconsistent archive.
  tar -cf "${tmpDir}/inconsistent-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/inconsistent-backup.tar"

  # Check the inconsistent backup config got overwritten by the index during import
  [ "$(lxc config get inconsistent-instance security.privileged || echo fail)" = "" ]
  [ "$(lxc config get inconsistent-instance/snap0 security.privileged || echo fail)" = "" ]

  lxc delete inconsistent-instance

  # Fix the backup's config by taking the contents from the index.
  # As we are using yq from the snap, it doesn't have permission to read inside ${tmpDir}.
  # Instead we have to juggle a bit to read and overwrite the original file as we cannot use yq -i for inplace updates.
  yq '.container.config = {}' < "${tmpDir}/backup/container/backup.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/container/backup.yaml"
  yq '.container.expanded_config = {}' < "${tmpDir}/backup/container/backup.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/container/backup.yaml"

  # Re-package the fixed archive.
  tar -cf "${tmpDir}/fixed-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/fixed-backup.tar"

  lxc delete inconsistent-instance

  # Now make the index inconsistent.
  yq '.config.container.config += {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq '.config.container.expanded_config += {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the inconsistent archive.
  tar -cf "${tmpDir}/inconsistent-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball fails.
  ! lxc import "${tmpDir}/inconsistent-backup.tar" >/dev/null 2>error || false
  [ "$(tail -1 error)" = 'Error: Failed checking if instance creation allowed: Invalid value "true" for config "security.privileged" on container "inconsistent-instance" of project "restricted": Privileged containers are forbidden' ]

  rm error

  # Fix the index.
  yq '.config.container.config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq '.config.container.expanded_config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the fixed archive.
  tar -cf "${tmpDir}/fixed-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/fixed-backup.tar"

  lxc delete inconsistent-instance

  # Now make the index snapshot inconsistent.
  yq '.config.snapshots[0].config = {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq '.config.snapshots[0].expanded_config = {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the inconsistent archive.
  tar -cf "${tmpDir}/inconsistent-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball fails.
  ! lxc import "${tmpDir}/inconsistent-backup.tar" >/dev/null 2>error || false
  [ "$(tail -1 error)" = 'Error: Failed checking if instance creation allowed: Invalid value "true" for config "security.privileged" on container "inconsistent-instance/snap0" of project "restricted": Privileged containers are forbidden' ]

  # Fix the index snapshot.
  yq '.config.snapshots[0].config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq '.config.snapshots[0].expanded_config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the fixed archive.
  tar -cf "${tmpDir}/fixed-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/fixed-backup.tar"

  lxc delete inconsistent-instance
  lxc project delete restricted
  rm -rf "${tmpDir}/backup"

  # Check an exported instance doesn't contain a backup config.
  lxc init --empty c1
  lxc export c1 "${tmpDir}/c1.tar.gz"
  tar -xzf "${tmpDir}/c1.tar.gz" -C "${tmpDir}"
  [ ! -f "${tmpDir}/backup/container/backup.yaml" ]

  lxc delete -f c1
  rm -r "${tmpDir}"
}
