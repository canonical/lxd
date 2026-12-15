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
    poolDriver=$(lxc storage show "${poolName}" | grep 'driver:' | awk '{print $2}')

    lxc storage set "${poolName}" user.foo=bah
    lxc project create test -c features.images=false -c features.profiles=true -c features.storage.volumes=true
    lxc profile device add default root disk path=/ pool="${poolName}" --project test
    lxc profile device add default eth0 nic nictype=p2p --project test
    lxc project switch test

    # Basic no-op check.
    cat <<EOF | lxd recover | grep "No unknown volumes found. Nothing to do."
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
    lxc exec c1 --project test -- cat /mnt/test.txt | grep "hello world"
    lxc stop -f c1
    lxc snapshot c1
    lxc info c1

    lxc storage volume snapshot "${poolName}" vol1_test snap0
    lxc storage volume ls "${poolName}" | grep vol1_test
    lxc storage volume ls "${poolName}" | grep -c vol1_test | grep 2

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

    if [ "$poolDriver" != "dir" ] && [ "$poolDriver" != "btrfs" ] && [ "$poolDriver" != "cephfs" ]; then
      ! ls "${LXD_DIR}/storage-pools/${poolName}/containers/test_c1" || false
      ! ls "${LXD_DIR}/storage-pools/${poolName}/containers-snapshots/test_c1" || false
    fi

    # Check custom volume appears removed.
    ! lxc storage volume ls "${poolName}" | grep vol1_test || false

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
    lxc storage volume ls "${poolName}" | grep vol1_test
    lxc storage volume ls "${poolName}" | grep -c vol1_test | grep 2

    # Check snapshot exists and container can be started.
    lxc info c1 | grep snap0
    lxc start c1
    lxc exec c1 --project test -- hostname

    # Check custom volume accessible.
    lxc exec c1 --project test -- mount | grep /mnt
    lxc exec c1 --project test -- cat /mnt/test.txt | grep "hello world"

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

  # shellcheck disable=SC2031
  LXD_DIR=${LXD_DIR}
  kill_lxd "${LXD_IMPORT_DIR}"
}

test_backup_import() {
  test_backup_import_with_project
  test_backup_import_with_project fooproject
}

test_backup_import_with_project() {
  project="default"

  if [ "$#" -ne 0 ]; then
    # Create a projects
    project="$1"
    lxc project create "$project"
    lxc project create "$project-b"
    lxc project switch "$project"

    deps/import-busybox --project "$project" --alias testimage
    deps/import-busybox --project "$project-b" --alias testimage

    # Add a root device to the default profile of the project
    pool="lxdtest-$(basename "${LXD_DIR}")"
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
  fi

  if [ "$lxd_backend" = "btrfs" ]; then
    # A custom subvolume path in optimized_header.yaml must not be able to traverse out of the
    # volume mount point. Repack the backup unchanged first and require it to import. Afterwards,
    # replace the path and ensure import rejects it.
    mkdir "${LXD_DIR}/backup-tamper"
    tar -xzf "${LXD_DIR}/c1-optimized.tar.gz" -C "${LXD_DIR}/backup-tamper"

    tar -czf "${LXD_DIR}/c1-repacked-optimized.tar.gz" -C "${LXD_DIR}/backup-tamper" backup
    lxc import "${LXD_DIR}/c1-repacked-optimized.tar.gz"
    lxc delete --force c1

    sed -i 's|^- path: /$|- path: ../../../../etc/cron.d|' "${LXD_DIR}/backup-tamper/backup/optimized_header.yaml"
    tar -czf "${LXD_DIR}/c1-traversal-optimized.tar.gz" -C "${LXD_DIR}/backup-tamper" backup

    OUTPUT="$(! lxc import "${LXD_DIR}/c1-traversal-optimized.tar.gz" 2>&1 || false)"
    if ! echo "${OUTPUT}" | grep -qF 'Subvolume path "../../../../etc/cron.d" must be within the volume' ; then
      echo "path-traversal subvolume path was not rejected on import"
      false
    fi

    ! lxc info c1 || false

    # A send stream is a list of filesystem operations chosen by its author. Craft one that creates
    # a subvolume and also a symlink next to it, pointing at another instance. The symlink must not
    # be taken as the received subvolume.
    vol_prefix=""
    if [ "${project}" != "default" ]; then
      vol_prefix="${project}_"
    fi

    pool_name="$(lxc profile device get default root pool)"
    symlink_target="${LXD_DIR}/storage-pools/${pool_name}/containers/${vol_prefix}c2"
    [ -d "${symlink_target}" ]
    sed -i 's|^- path: ../../../../etc/cron.d$|- path: /|' "${LXD_DIR}/backup-tamper/backup/optimized_header.yaml"
    python3 - "${symlink_target}" > "${LXD_DIR}/backup-tamper/backup/container.bin" << 'EOF'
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
    tar -czf "${LXD_DIR}/c1-symlink-optimized.tar.gz" -C "${LXD_DIR}/backup-tamper" backup

    # The receive directory check can reject the stream before the subvolume check does.
    OUTPUT="$(! lxc import "${LXD_DIR}/c1-symlink-optimized.tar.gz" 2>&1 || false)"
    if ! echo "${OUTPUT}" | grep -qE 'Invalid received subvolume|Unpack target path contains 2 files' ; then
      echo "crafted stream leaving a symlink was not rejected on import"
      false
    fi

    ! lxc info c1 || false
    [ ! -L "${LXD_DIR}/storage-pools/${pool_name}/containers/${vol_prefix}c1" ]
    [ ! -e "${LXD_DIR}/storage-pools/${pool_name}/containers/${vol_prefix}c1" ]

    rm -rf "${LXD_DIR}/backup-tamper" "${LXD_DIR}/c1-repacked-optimized.tar.gz" "${LXD_DIR}/c1-traversal-optimized.tar.gz" "${LXD_DIR}/c1-symlink-optimized.tar.gz"

    # The send stream carries the owner and mode of the subvolume root. An imported instance must
    # not keep them, as the instance directory would then be reachable by host users.
    lxc init testimage cowned
    cowned_path="${LXD_DIR}/storage-pools/${pool_name}/containers/${vol_prefix}cowned"
    cowned_snap_path="${LXD_DIR}/storage-pools/${pool_name}/containers-snapshots/${vol_prefix}cowned/snap0"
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

  # A crafted index.yaml name containing ../ must be rejected before it becomes the volume path.
  mkdir "${LXD_DIR}/traversal"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/traversal"
  sed -i 's|^name: .*|name: ../../../../lxd-traversal-poc|' "${LXD_DIR}/traversal/backup/index.yaml"
  tar -czf "${LXD_DIR}/c1-traversal.tar.gz" -C "${LXD_DIR}/traversal" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-traversal.tar.gz" 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -qE "reserved for snapshots|Invalid instance name" ; then
    echo "path-traversal instance name was not rejected on import"
    false
  fi

  rm -rf "${LXD_DIR}/traversal" "${LXD_DIR}/c1-traversal.tar.gz"

  # Special files, symlinks and hard links in the metadata area must be rejected on import.
  mkdir "${LXD_DIR}/special"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/special"
  mkfifo "${LXD_DIR}/special/backup/container/pipe"
  tar -czf "${LXD_DIR}/c1-special.tar.gz" -C "${LXD_DIR}/special" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-special.tar.gz" 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "special file in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1 || false
  rm -rf "${LXD_DIR}/special" "${LXD_DIR}/c1-special.tar.gz"

  mkdir "${LXD_DIR}/symlink"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/symlink"
  mkdir -p "${LXD_DIR}/symlink/backup/container/templates"
  ln -s /etc/shadow "${LXD_DIR}/symlink/backup/container/templates/shadow.tpl"
  tar -czf "${LXD_DIR}/c1-symlink.tar.gz" -C "${LXD_DIR}/symlink" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-symlink.tar.gz" 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "symlink in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1 || false
  rm -rf "${LXD_DIR}/symlink" "${LXD_DIR}/c1-symlink.tar.gz"

  mkdir "${LXD_DIR}/hardlink"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/hardlink"
  mkdir -p "${LXD_DIR}/hardlink/backup/container/templates"
  touch "${LXD_DIR}/hardlink/backup/container/rootfs/guestfile"
  ln "${LXD_DIR}/hardlink/backup/container/rootfs/guestfile" "${LXD_DIR}/hardlink/backup/container/templates/linked.tpl"
  tar -czf "${LXD_DIR}/c1-hardlink.tar.gz" -C "${LXD_DIR}/hardlink" backup

  OUTPUT="$(! lxc import "${LXD_DIR}/c1-hardlink.tar.gz" 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "hard link in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1 || false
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

  OUTPUT="$(! lxc import "${LXD_DIR}/c2-snap-symlink.tar.gz" 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "symlink in snapshot metadata was not rejected on import"
    false
  fi

  ! lxc info c2 || false
  rm -rf "${LXD_DIR}/snap-symlink" "${LXD_DIR}/c2-snap-symlink.tar.gz"

  lxc import "${LXD_DIR}/c2.tar.gz"
  lxc info c2 | grep snap0
  lxc start c2
  lxc stop c2 --force

  if [ "$#" -ne 0 ]; then
    # Import into different project (before deleting earlier import).
    lxc import "${LXD_DIR}/c2.tar.gz" --project "$project-b"
    lxc info c2 --project "$project-b" | grep snap0
    lxc start c2 --project "$project-b"
    lxc stop c2 --project "$project-b" --force
    lxc restore c2 snap0 --project "$project-b"
    lxc delete --force c2 --project "$project-b"
  fi

  lxc restore c2 snap0
  lxc start c2
  lxc delete --force c2

  # XXX: skip btrfs as optimized variant don't work well: `ERROR: cannot find parent subvolume`
  #if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
  if [ "$lxd_backend" = "zfs" ]; then
    lxc import "${LXD_DIR}/c2-optimized.tar.gz"
    lxc info c2 | grep snap0
    lxc start c2
    lxc stop c2 --force

    lxc restore c2 snap0
    lxc start c2
    lxc delete --force c2
  fi

  # Test hyphenated container and snapshot names
  lxc launch testimage c1-foo
  lxc snapshot c1-foo c1-foo-snap0

  lxc export c1-foo "${LXD_DIR}/c1-foo.tar.gz"
  lxc delete --force c1-foo

  lxc import "${LXD_DIR}/c1-foo.tar.gz"
  lxc delete --force c1-foo

  default_pool="$(lxc profile device get default root pool)"

  # Create new storage pools
  lxc storage create pool_1 dir
  lxc storage create pool_2 dir

  # Export created container
  lxc init testimage c3 -s pool_1
  lxc export c3 "${LXD_DIR}/c3.tar.gz"

  # Remove container and storage pool
  lxc rm -f c3
  lxc storage delete pool_1

  # This should succeed as it will fall back on the default pool
  lxc import "${LXD_DIR}/c3.tar.gz"

  lxc rm -f c3

  # Remove root device
  lxc profile device remove default root

  # This should fail as the expected storage is not available, and there is no default
  ! lxc import "${LXD_DIR}/c3.tar.gz" || false

  # Specify pool explicitly; this should fails as the pool doesn't exist
  ! lxc import "${LXD_DIR}/c3.tar.gz" -s pool_1 || false

  # Specify pool explicitly
  lxc import "${LXD_DIR}/c3.tar.gz" -s pool_2

  # Refuse importing a backup onto an existing instance on another pool.
  local c3_dir="c3"
  if [ "${project}" != "default" ]; then
    c3_dir="${project}_c3"
  fi

  [ "$(readlink -e "${LXD_DIR}/containers/${c3_dir}")" = "${LXD_DIR}/storage-pools/pool_2/containers/${c3_dir}" ]
  local import_err
  import_err="$(! lxc import "${LXD_DIR}/c3.tar.gz" -s "${default_pool}" 2>&1 || echo fail)"
  echo "${import_err}"
  # The client prints the error on the line of the last progress message.
  [[ "$(tail -1 <<< "${import_err}")" == *'Error: Instance "c3" already exists' ]]
  [ "$(readlink -e "${LXD_DIR}/containers/${c3_dir}")" = "${LXD_DIR}/storage-pools/pool_2/containers/${c3_dir}" ]
  [ -f "${LXD_DIR}/containers/${c3_dir}/backup.yaml" ]

  lxc rm -f c3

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
  local lxd_backend tmpDir modes mode kind out exportFlags backup_import_err

  lxd_backend="$(storage_backend "${LXD_DIR}")"
  tmpDir="$(mktemp -d -p "${TEST_DIR}" XXX)"

  ensure_import_testimage

  modes="non-optimized"
  if [ "${lxd_backend}" = "btrfs" ] || [ "${lxd_backend}" = "zfs" ]; then
    modes="${modes} optimized"
  fi

  # Device nodes are created from within a privileged container.
  lxc launch testimage c1 -c security.privileged=true
  lxc exec c1 -- sh -c 'mkdir -p /root && mknod /root/devnode c 1 3'
  lxc stop -f c1

  # Export the instance with the device node present in the main volume.
  for mode in ${modes}; do
    exportFlags="--compression none"
    if [ "${mode}" = "optimized" ]; then
      exportFlags="${exportFlags} --optimized-storage"
    fi

    lxc export c1 "${tmpDir}/c1-main-${mode}.tar" --instance-only ${exportFlags}
  done

  # Snapshot the instance then remove the device node so that it is only present in the snapshot.
  lxc snapshot c1 snap0
  lxc start c1
  lxc exec c1 -- rm /root/devnode
  lxc stop -f c1

  for mode in ${modes}; do
    exportFlags="--compression none"
    if [ "${mode}" = "optimized" ]; then
      exportFlags="${exportFlags} --optimized-storage"
    fi

    lxc export c1 "${tmpDir}/c1-snapshot-${mode}.tar" ${exportFlags}
    lxc export c1 "${tmpDir}/c1-clean-${mode}.tar" --instance-only ${exportFlags}
  done

  # Backups are imported using the original instance name.
  lxc delete c1

  for mode in ${modes}; do
    for kind in main snapshot; do
      # XXX: skip btrfs optimized snapshot import as it fails with `ERROR: cannot find parent subvolume`
      if [ "${lxd_backend}" = "btrfs" ] && [ "${mode}" = "optimized" ] && [ "${kind}" = "snapshot" ]; then
        continue
      fi

      echo "==> Reject importing a ${mode} instance backup containing a device node in the ${kind} volume"
      if out="$(lxc import "${tmpDir}/c1-${kind}-${mode}.tar" 2>&1)"; then
        echo "ERROR: Importing a ${mode} instance backup with a device node in the ${kind} volume unexpectedly succeeded" >&2
        exit 1
      fi

      backup_import_err="Cannot mknod: Operation not permitted"
      if [ "${mode}" = "optimized" ] || [ ! -d /sys/kernel/security/apparmor ]; then
        backup_import_err='Untrusted file tree contains device node'
      fi

      echo "${out}" | grep -F "${backup_import_err}"
      if lxc info c1 > /dev/null 2>&1; then
        echo "ERROR: Instance c1 unexpectedly exists after a rejected import" >&2
        exit 1
      fi
    done

    echo "==> Import ${mode} backups without device nodes"
    lxc import "${tmpDir}/c1-clean-${mode}.tar"
    lxc delete c1
  done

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
    tar -xzf "${LXD_DIR}/c1-optimized.tar.gz" -C "${LXD_DIR}/optimized"

    [ -f "${LXD_DIR}/optimized/backup/index.yaml" ]
    [ -f "${LXD_DIR}/optimized/backup/container.bin" ]
    [ ! -d "${LXD_DIR}/optimized/backup/snapshots" ]
  fi

  lxc export c1 "${LXD_DIR}/c1.tar.gz" --instance-only
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/non-optimized"

  # check tarball content
  [ -f "${LXD_DIR}/non-optimized/backup/index.yaml" ]
  [ -d "${LXD_DIR}/non-optimized/backup/container" ]
  [ ! -d "${LXD_DIR}/non-optimized/backup/snapshots" ]

  rm -rf "${LXD_DIR}/non-optimized/"* "${LXD_DIR}/optimized/"*

  # with snapshots

  if [ "$lxd_backend" = "btrfs" ] || [ "$lxd_backend" = "zfs" ]; then
    lxc export c1 "${LXD_DIR}/c1-optimized.tar.gz" --optimized-storage
    tar -xzf "${LXD_DIR}/c1-optimized.tar.gz" -C "${LXD_DIR}/optimized"

    [ -f "${LXD_DIR}/optimized/backup/index.yaml" ]
    [ -f "${LXD_DIR}/optimized/backup/container.bin" ]
    [ -f "${LXD_DIR}/optimized/backup/snapshots/snap0.bin" ]
  fi

  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/non-optimized"

  # check tarball content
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

  if ! lxc query -X POST /1.0/containers/c1/backups/backupmissing -d '{\"name\": \"backupnewname\"}' --wait 2>&1 | grep -q "Error: Not Found" ; then
    echo "invalid rename response for missing container"
    false
  fi

  lxc init testimage c1

  if ! lxc query -X POST /1.0/containers/c1/backups/backupmissing -d '{\"name\": \"backupnewname\"}' --wait 2>&1 | grep -q "Error:.*No such object" ; then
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
