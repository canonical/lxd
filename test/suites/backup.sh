test_storage_volume_recover() {
  local poolName poolDriver
  poolName="lxdtest-$(basename "${LXD_DIR}")"
  poolDriver="$(storage_backend "${LXD_DIR}")"

  if [ "${poolDriver}" = "pure" ]; then
    export TEST_UNMET_REQUIREMENT="pure driver does not support recovery"
    return 0
  fi

  # Create custom block volume.
  lxc storage volume create "${poolName}" vol1 --type=block size=1MiB

  # Import ISO.
  truncate -s 8MiB foo.iso
  lxc storage volume import "${poolName}" ./foo.iso vol2 --type=iso

  # Delete database entry of the created custom block volume.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol1'"
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol2'"

  # Ensure the custom block volume is no longer listed.
  ! lxc storage volume show "${poolName}" vol1 || false
  ! lxc storage volume show "${poolName}" vol2 || false

  if [ "$poolDriver" = "zfs" ]; then
    # Create filesystem volume.
    lxc storage volume create "${poolName}" vol3 size=1MiB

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
  lxd recover <<EOF
yes
yes
EOF

  # Ensure custom storage volume has been recovered.
  lxc storage volume show "${poolName}" vol1 | grep -xF 'content_type: block'
  lxc storage volume show "${poolName}" vol2 | grep -xF 'content_type: iso'

  if [ "$poolDriver" = "zfs" ]; then
    # Ensure custom storage volumes have been recovered.
    lxc storage volume show "${poolName}" vol3 | grep -xF 'content_type: filesystem'
    lxc storage volume show "${poolName}" vol4 | grep -xF 'content_type: filesystem'

    # Cleanup
    lxc storage volume delete "${poolName}" vol3
    lxc storage volume delete "${poolName}" vol4
  fi

  # Cleanup
  rm -f foo.iso
  lxc storage volume delete "${poolName}" vol1
  lxc storage volume delete "${poolName}" vol2
}

test_storage_volume_recover_by_container() {
  local poolName poolName2 poolDriver
  poolName="lxdtest-$(basename "${LXD_DIR}")"
  poolDriver="$(storage_backend "${LXD_DIR}")"

  # Create another storage pool.
  poolName2="${poolName}-2"
  if [ "${poolDriver}" = "btrfs" ] || [ "${poolDriver}" = "lvm" ] || [ "${poolDriver}" = "zfs" ]; then
    lxc storage create "${poolName2}" "${poolDriver}" volume.size="${DEFAULT_VOLUME_SIZE}" size=1GiB
  else
    lxc storage create "${poolName2}" "${poolDriver}"
  fi

  # Create container.
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"

  # Snapshot the instance to allow checking also the snapshot recovery.
  lxc snapshot c1

  # Create a custom volume and attach to the instance.
  lxc storage volume create "${poolName}" vol1 size=1MiB
  lxc storage volume snapshot "${poolName}" vol1
  lxc storage volume attach "${poolName}" vol1 c1 /mnt

  # Create a custom volume in a different pool and attach to the instance.
  lxc storage volume create "${poolName2}" vol2 size=1MiB
  lxc storage volume snapshot "${poolName2}" vol2
  lxc storage volume attach "${poolName2}" vol2 c1 /mnt2

  # Get the volume's UUIDs before deleting it's database entries.
  c1_uuid="$(lxc storage volume get "${poolName}" container/c1 volatile.uuid)"
  c1_snap0_uuid="$(lxc storage volume get "${poolName}" container/c1/snap0 volatile.uuid)"
  vol1_uuid="$(lxc storage volume get "${poolName}" vol1 volatile.uuid)"
  vol1_snap0_uuid="$(lxc storage volume get "${poolName}" vol1/snap0 volatile.uuid)"
  vol2_uuid="$(lxc storage volume get "${poolName2}" vol2 volatile.uuid)"
  vol2_snap0_uuid="$(lxc storage volume get "${poolName2}" vol2/snap0 volatile.uuid)"

  # Delete database entries of the created container.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM instances WHERE name='c1'"
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='c1'"

  # Ensure the instance is no longer listed.
  ! lxc info c1 || false

  # Recover the instance.
  lxd recover <<EOF
yes
yes
EOF

  # Ensure the instance has been recovered.
  lxc info c1

  # Ensure the instance still has the same volume UUIDs.
  [ "${c1_uuid}" = "$(lxc storage volume get "${poolName}" container/c1 volatile.uuid)" ]
  [ "${c1_snap0_uuid}" = "$(lxc storage volume get "${poolName}" container/c1/snap0 volatile.uuid)" ]

  # Delete database entries of the created custom volumes.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol1'"
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol2'"

  # Ensure the custom volumes are no longer listed.
  ! lxc storage volume show "${poolName}" vol1 || false
  ! lxc storage volume show "${poolName2}" vol2 || false

  # Recover custom volumes.
  lxd recover <<EOF
yes
yes
EOF

  # Ensure custom storage volumes have been recovered.
  lxc storage volume show "${poolName}" vol1 | grep -xF 'content_type: filesystem'
  lxc storage volume show "${poolName2}" vol2 | grep -xF 'content_type: filesystem'

  # Ensure the custom volumes still have the same UUIDs.
  # This validates that the custom storage volumes were recovered from the instance's backup config.
  [ "${vol1_uuid}" = "$(lxc storage volume get "${poolName}" vol1 volatile.uuid)" ]
  [ "${vol1_snap0_uuid}" = "$(lxc storage volume get "${poolName}" vol1/snap0 volatile.uuid)" ]
  [ "${vol2_uuid}" = "$(lxc storage volume get "${poolName2}" vol2 volatile.uuid)" ]
  [ "${vol2_snap0_uuid}" = "$(lxc storage volume get "${poolName2}" vol2/snap0 volatile.uuid)" ]

  # Detach the custom volumes from the instance.
  lxc storage volume detach "${poolName}" vol1 c1
  lxc storage volume detach "${poolName2}" vol2 c1

  # Delete database entries of the created custom volumes.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol1'"
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='vol2'"

  # Ensure the custom volumes are no longer listed.
  ! lxc storage volume show "${poolName}" vol1 || false
  ! lxc storage volume show "${poolName2}" vol2 || false

  # Recover custom volumes.
  lxd recover <<EOF
yes
yes
EOF

  # Ensure custom storage volumes have been recovered.
  lxc storage volume show "${poolName}" vol1 | grep -xF 'content_type: filesystem'
  lxc storage volume show "${poolName2}" vol2 | grep -xF 'content_type: filesystem'

  # Check the custom volumes got different UUIDs.
  # This validates that the custom storage volumes were recovered by name which looses all of their configuration.
  [ "${vol1_uuid}" != "$(lxc storage volume get "${poolName}" vol1 volatile.uuid)" ]
  [ "${vol2_uuid}" != "$(lxc storage volume get "${poolName2}" vol2 volatile.uuid)" ]

  # Create a third storage pool.
  poolName3="${poolName}-3"
  if [ "${poolDriver}" = "btrfs" ] || [ "${poolDriver}" = "lvm" ] || [ "${poolDriver}" = "zfs" ]; then
    lxc storage create "${poolName3}" "${poolDriver}" volume.size="${DEFAULT_VOLUME_SIZE}" size=1GiB
  else
    lxc storage create "${poolName3}" "${poolDriver}"
  fi

  # Create a custom volume in the new pool and attach to the instance.
  lxc storage volume create "${poolName3}" vol3 size=1MiB
  lxc storage volume snapshot "${poolName3}" vol3
  lxc storage volume attach "${poolName3}" vol3 c1 /mnt3

  # Cache the pool's configuration for later recovery.
  # Join each key/value pair with '=' and each pair using a whitespace.
  pool_config="$(lxc storage show "${poolName3}" | yq -r --exit-status '.config | to_entries | map(.key + "=" + .value) | join(" ")')"

  # Get the volume's UUIDs before deleting the pool's database entry.
  vol3_uuid="$(lxc storage volume get "${poolName3}" vol3 volatile.uuid)"
  vol3_snap0_uuid="$(lxc storage volume get "${poolName3}" vol3/snap0 volatile.uuid)"

  # Drop the new pool from the database.
  # This simulates an unknown pool which is used by a custom volume attached to a known instance.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_pools WHERE name='${poolName3}'"

  # Ensure the custom volume and its pool are no longer listed.
  ! lxc storage volume show "${poolName3}" vol3 || false
  ! lxc storage show "${poolName3}" || false

  in_pipe="${LXD_DIR}/in.pipe"
  out_pipe="${LXD_DIR}/out.pipe"
  mkfifo "${in_pipe}" "${out_pipe}"
  lxd recover < "${in_pipe}" > "${out_pipe}" &
  lxd_recover_pid="$!"

  # Open both pipes for continuous read/write and keep the fd open.
  exec 3> "${in_pipe}"
  exec 4< "${out_pipe}"

  # Confirm scanning all available pools.
  cat <<EOF >&3
yes
EOF

  while read -r line <&4; do
    # Wait until we are notified that the pool is missing.
    if [[ "$line" == "You are currently missing the following:" ]]; then
      # Recover the pool.
      # shellcheck disable=SC2086
      lxc storage create "${poolName3}" "${poolDriver}" source.recover="true" ${pool_config}

      # Hit enter, retry and confirm volume creation.
      cat <<EOF >&3

yes
yes
EOF
    fi

    # Exit if we are about to start the recovery of the missing volume.
    if [[ "$line" == *"Starting recovery..."* ]]; then
      break
    fi
  done

  # Wait for lxd recover to finish.
  wait "${lxd_recover_pid}"

  # Ensure custom storage volume and pool have been recovered.
  lxc storage volume show "${poolName3}" vol3 | grep -xF 'content_type: filesystem'
  lxc storage show "${poolName3}"

  # Ensure the custom volume still has the same UUIDs.
  # This validates that the custom storage volume was recovered from the instance's backup config.
  [ "${vol3_uuid}" = "$(lxc storage volume get "${poolName3}" vol3 volatile.uuid)" ]
  [ "${vol3_snap0_uuid}" = "$(lxc storage volume get "${poolName3}" vol3/snap0 volatile.uuid)" ]

  # Cleanup
  exec 3>&-
  exec 4<&-
  rm -rf "${in_pipe}" "${out_pipe}"
  lxc storage volume detach "${poolName3}" vol3 c1
  lxc storage volume delete "${poolName}" vol1
  lxc storage volume delete "${poolName2}" vol2
  lxc storage volume delete "${poolName3}" vol3
  lxc delete c1
  lxc storage delete "${poolName2}"
  lxc storage delete "${poolName3}"
}

test_container_recover() {
  local LXD_IMPORT_DIR
  LXD_IMPORT_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
  spawn_lxd "${LXD_IMPORT_DIR}" true
  local poolDriver
  poolDriver="$(storage_backend "${LXD_IMPORT_DIR}")"
  (
    # shellcheck disable=SC2030
    LXD_DIR=${LXD_IMPORT_DIR}

    ensure_import_testimage

    poolName="lxdtest-$(basename "${LXD_DIR}")"

    lxc storage set "${poolName}" user.foo=bah
    lxc project create test -c features.images=false -c features.profiles=true -c features.storage.volumes=true

    # Switching project avoids needing to pass `--project test` to every command
    # except for `lxc exec ... -- ...` because the `--` causes the `lxc` wrapper
    # to also inject a `--force-local` argument which causes `lxc` to ignore any
    # configuration file thus assuming the default project. A workaround is to
    # use the `lxc_remote` wrapper that does not forcibly inject
    # `--force-local`.
    lxc project switch test

    lxc profile device add default root disk path=/ pool="${poolName}"
    lxc profile device add default eth0 nic nictype=p2p

    # Basic no-op check.
    lxd recover <<EOF | grep "No unknown storage volumes found. Nothing to do."
yes
EOF

    # Recover container and custom volume that isn't mounted.
    lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
    lxc storage volume create "${poolName}" vol1_test size=1MiB
    lxc storage volume attach "${poolName}" vol1_test c1 /mnt
    lxc start c1
    lxc_remote exec c1 -- grep -wF /mnt /proc/mounts
    echo "hello world" | lxc_remote exec c1 -- tee /mnt/test.txt
    [ "$(lxc_remote exec c1 -- cat /mnt/test.txt)" = "hello world" ]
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

    lxd recover <<EOF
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
    lxc storage volume ls "${poolName}"
    lxc storage volume show "${poolName}" container/c1
    lxc storage volume show "${poolName}" container/c1/snap0
    lxc start c1
    lxc_remote exec c1 -- hostname

    # Check snapshot expiry date has been restored.
    snapshotExpiryDateAfter=$(lxc info c1 | grep -wF "snap0")
    [ "$snapshotExpiryDateBefore" = "$snapshotExpiryDateAfter" ]

    # Check custom volume accessible.
    lxc_remote exec c1 -- grep -wF /mnt /proc/mounts
    [ "$(lxc_remote exec c1 -- cat /mnt/test.txt)" = "hello world" ]

    # Check snashot can be restored.
    lxc restore c1 snap0
    lxc info c1
    lxc_remote exec c1 -- hostname

    # Recover container that is running.
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM instances WHERE name='c1'"
    lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM storage_volumes WHERE name='c1'"

    # Restart LXD so internal mount counters are cleared for deleted (but running) container.
    shutdown_lxd "${LXD_DIR}"
    respawn_lxd "${LXD_DIR}" true

    lxd recover <<EOF
yes
yes
EOF

    lxc_remote exec c1 -- hostname
    lxc restore c1 snap0
    lxc info c1
    lxc_remote exec c1 -- hostname

    # Cleanup.
    lxc delete -f c1
    lxc storage volume delete "${poolName}" vol1_test
    lxc project switch default
    lxc project delete test
  )

  kill_lxd "${LXD_IMPORT_DIR}"

  # Reset LXD_DIR
  LXD_DIR="${LXD_INITIAL_DIR}"
}

test_backup_import() {
  _backup_import_with_project
  _backup_import_with_project fooproject
}

_backup_import_with_project() {
  project="${1:-"default"}"
  pool="lxdtest-$(basename "${LXD_DIR}")"

  if [ "${project}" != "default" ]; then
    # Create 2 projects
    lxc project create "$project"
    lxc project create "$project-b"
    lxc project switch "$project"

    ensure_import_testimage "${project}"
    ensure_import_testimage "${project}-b"

    # Add a root device to the default profile of the project
    lxc profile device add default root disk path="/" pool="${pool}"
    lxc profile device add default root disk path="/" pool="${pool}" --project "$project-b"
  else
    ensure_import_testimage
  fi

  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc init testimage c2 -d "${SMALL_ROOT_DISK}"

  # Check invalid snapshot names
  ! lxc snapshot c2 ".." || false
  ! lxc snapshot c2 "with/slash" || false
  ! lxc snapshot c2 "with space" || false

  # Check valid snapshot name with underscore can be exported + imported
  lxc snapshot c2 snap0-with_underscore

  lxd_backend=$(storage_backend "$LXD_DIR")

  # container only

  # create backup
  if storage_backend_optimized_backup "$lxd_backend"; then
    lxc export c1 "${LXD_DIR}/c1-optimized.tar.gz" --optimized-storage --instance-only
  fi

  lxc export c1 "${LXD_DIR}/c1.tar.gz" --instance-only

  # The server-side backup directory must be cleaned up after export.
  [ ! -d "${LXD_DIR}/backups/instances/c1" ]

  lxc delete c1

  # import backup, and ensure it's valid and runnable
  lxc import "${LXD_DIR}/c1.tar.gz"
  lxc info c1
  lxc start c1
  lxc delete --force c1

  if storage_backend_optimized_backup "$lxd_backend"; then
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
      lxc init testimage cowned -d "${SMALL_ROOT_DISK}"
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

  # A backup's index.yaml carries the instance name. Anyone who can craft a tarball can set it.
  # The import turns the name into the on-disk volume path so a value containing ../ must be
  # rejected before any directory is created or any content is unpacked.
  mkdir "${LXD_DIR}/traversal"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/traversal"

  # Repack the backup with a path-traversal name in the index.yaml.
  sed -i 's|^name: .*|name: ../../../../lxd-traversal-poc|' "${LXD_DIR}/traversal/backup/index.yaml"
  tar -czf "${LXD_DIR}/c1-traversal.tar.gz" -C "${LXD_DIR}/traversal" backup

  # The import must be refused by name validation.
  OUTPUT="$(! lxc import "${LXD_DIR}/c1-traversal.tar.gz" 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "Invalid instance name" ; then
    echo "path-traversal instance name was not rejected on import"
    false
  fi

  rm -rf "${LXD_DIR}/traversal" "${LXD_DIR}/c1-traversal.tar.gz"

  # Special files, symlinks and hard links in the metadata area must be rejected on import.
  mkdir "${LXD_DIR}/special"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/special"
  mkfifo "${LXD_DIR}/special/backup/container/pipe"
  tar -czf "${LXD_DIR}/c1-special.tar.gz" -C "${LXD_DIR}/special" backup

  OUTPUT="$(! timeout 60 lxc import "${LXD_DIR}/c1-special.tar.gz" c1-special 2>&1 || false)"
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

  OUTPUT="$(! timeout 60 lxc import "${LXD_DIR}/c1-symlink.tar.gz" c1-symlink 2>&1 || false)"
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

  OUTPUT="$(! timeout 60 lxc import "${LXD_DIR}/c1-hardlink.tar.gz" c1-hardlink 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "hard link in the instance metadata was not rejected on import"
    false
  fi

  ! lxc info c1-hardlink || false
  rm -rf "${LXD_DIR}/hardlink" "${LXD_DIR}/c1-hardlink.tar.gz"

  # with snapshots

  if storage_backend_optimized_backup "$lxd_backend"; then
    lxc export c2 "${LXD_DIR}/c2-optimized.tar.gz" --optimized-storage
  fi

  old_uuid="$(lxc storage volume get "${pool}" container/c2 volatile.uuid)"
  old_snap0_uuid="$(lxc storage volume get "${pool}" container/c2/snap0-with_underscore volatile.uuid)"
  lxc export c2 "${LXD_DIR}/c2.tar.gz"
  lxc delete c2

  # Disallowed entries hidden inside a snapshot's metadata area must also be rejected on import.
  mkdir "${LXD_DIR}/snap-symlink"
  tar -xzf "${LXD_DIR}/c2.tar.gz" -C "${LXD_DIR}/snap-symlink"
  mkdir -p "${LXD_DIR}/snap-symlink/backup/snapshots/snap0-with_underscore/templates"
  ln -s /etc/shadow "${LXD_DIR}/snap-symlink/backup/snapshots/snap0-with_underscore/templates/shadow.tpl"
  tar -czf "${LXD_DIR}/c2-snap-symlink.tar.gz" -C "${LXD_DIR}/snap-symlink" backup

  OUTPUT="$(! timeout 60 lxc import "${LXD_DIR}/c2-snap-symlink.tar.gz" c2-snap-symlink 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "disallowed entries" ; then
    echo "symlink in snapshot metadata was not rejected on import"
    false
  fi

  ! lxc info c2-snap-symlink || false
  rm -rf "${LXD_DIR}/snap-symlink" "${LXD_DIR}/c2-snap-symlink.tar.gz"

  lxc import "${LXD_DIR}/c2.tar.gz"
  lxc import "${LXD_DIR}/c2.tar.gz" c3
  lxc info c2 | grep snap0-with_underscore
  lxc info c3 | grep snap0-with_underscore

  # Check if the imported instance and its snapshot have a new UUID.
  [ -n "$(lxc storage volume get "${pool}" container/c2 volatile.uuid)" ]
  [ -n "$(lxc storage volume get "${pool}" container/c2/snap0-with_underscore volatile.uuid)" ]
  [ "$(lxc storage volume get "${pool}" container/c2 volatile.uuid)" != "${old_uuid}" ]
  [ "$(lxc storage volume get "${pool}" container/c2/snap0-with_underscore volatile.uuid)" != "${old_snap0_uuid}" ]

  lxc start c2 c3
  lxc stop --force c2 c3

  if [ "$#" -ne 0 ]; then
    # Import into different project (before deleting earlier import).
    lxc import "${LXD_DIR}/c2.tar.gz" --project "$project-b"
    lxc import "${LXD_DIR}/c2.tar.gz" --project "$project-b" c3
    lxc info c2 --project "$project-b" | grep snap0-with_underscore
    lxc info c3 --project "$project-b" | grep snap0-with_underscore
    lxc start c2 c3 --project "$project-b"
    lxc stop --force c2 c3 --project "$project-b"
    lxc restore c2 snap0-with_underscore --project "$project-b"
    lxc restore c3 snap0-with_underscore --project "$project-b"
    lxc delete --force c2 c3 --project "$project-b"
  fi

  lxc restore c2 snap0-with_underscore
  lxc restore c3 snap0-with_underscore
  lxc start c2 c3
  lxc delete --force c2 c3

  if storage_backend_optimized_backup "$lxd_backend"; then
    lxc import "${LXD_DIR}/c2-optimized.tar.gz"
    lxc import "${LXD_DIR}/c2-optimized.tar.gz" c3
    lxc info c2 | grep snap0-with_underscore
    lxc info c3 | grep snap0-with_underscore
    lxc start c2 c3
    lxc stop --force c2 c3
    lxc restore c2 snap0-with_underscore
    lxc restore c3 snap0-with_underscore
    lxc start c2 c3
    lxc delete --force c2 c3
  fi

  # Test exporting container and snapshot names that container hyphens.
  # Also check that the container storage volume config is correctly captured and restored.
  default_pool="lxdtest-$(basename "${LXD_DIR}")"

  lxc init --empty c1-foo -d "${SMALL_ROOT_DISK}"
  lxc storage volume set "${default_pool}" container/c1-foo user.foo=c1-foo-snap0
  lxc snapshot c1-foo c1-foo-snap0
  lxc storage volume set "${default_pool}" container/c1-foo user.foo=c1-foo-snap1
  lxc snapshot c1-foo c1-foo-snap1
  lxc storage volume set "${default_pool}" container/c1-foo user.foo=post-c1-foo-snap1

  lxc export c1-foo "${LXD_DIR}/c1-foo.tar.gz"
  lxc delete c1-foo

  lxc import "${LXD_DIR}/c1-foo.tar.gz"
  lxc storage volume ls "${default_pool}"
  [ "$(lxc storage volume get "${default_pool}" container/c1-foo user.foo)" = "post-c1-foo-snap1" ]
  [ "$(lxc storage volume get "${default_pool}" container/c1-foo/c1-foo-snap0 user.foo)" = "c1-foo-snap0" ]
  [ "$(lxc storage volume get "${default_pool}" container/c1-foo/c1-foo-snap1 user.foo)" = "c1-foo-snap1" ]
  lxc delete --force c1-foo

  # Create new storage pools
  lxc storage create pool_1 dir
  lxc storage create pool_2 dir

  # Export created container
  lxc init --empty c3 -d "${SMALL_ROOT_DISK}" -s pool_1
  lxc export c3 "${LXD_DIR}/c3.tar.gz"

  # Remove container and storage pool
  lxc delete c3
  lxc storage delete pool_1

  # This should succeed as it will fall back on the default pool
  lxc import "${LXD_DIR}/c3.tar.gz"

  lxc delete c3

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
  import_err="$(! lxc import "${LXD_DIR}/c3.tar.gz" -s "${default_pool}" 2>&1 || echo fail)"
  echo "${import_err}"
  [ "$(tail -1 <<< "${import_err}")" = 'Error: Instance "c3" already exists' ]
  [ "$(readlink -e "${LXD_DIR}/containers/${c3_dir}")" = "${LXD_DIR}/storage-pools/pool_2/containers/${c3_dir}" ]
  [ -f "${LXD_DIR}/containers/${c3_dir}/backup.yaml" ]

  lxc delete c3

  # Reset default storage pool
  lxc profile device add default root disk path=/ pool="${default_pool}"

  lxc storage delete pool_2

  # Cleanup exported tarballs
  rm -f "${LXD_DIR}"/c*.tar.gz

  if [ "${project}" != "default" ]; then
    lxc project switch default
    lxc image rm testimage --project "$project"
    lxc image rm testimage --project "$project-b"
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
  if storage_backend_optimized_backup "${lxd_backend}"; then
    modes+=("optimized")
  fi

  # Device nodes are created from within a privileged container, in both its root disk and an attached custom volume.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}" -c security.privileged=true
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
  # Add overlay whiteouts (0:0 character devices), which are allowed, in place of the device nodes.
  lxc snapshot c1 snap0
  lxc storage volume snapshot "${pool}" vol1 snap0
  lxc start c1
  lxc exec c1 -- rm /root/devnode /mnt/devnode
  lxc exec c1 -- mknod /root/whiteout c 0 0
  lxc exec c1 -- mknod /mnt/whiteout c 0 0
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
      if storage_backend_optimized_backup "$lxd_backend" && [ "${mode}" = "optimized" ]; then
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

    sub_test "Import ${mode} backups containing whiteouts but no device nodes"
    lxc import "${tmpDir}/c1-clean-${mode}.tar" c2
    lxc query "/1.0/instances/c2/files?path=/root" | jq --exit-status 'any(. == "whiteout")'
    lxc delete c2
    lxc storage volume import "${pool}" "${tmpDir}/vol1-clean-${mode}.tar" vol2

    # Check the whiteout in the imported custom volume from a temporary instance.
    lxc init testimage c3 -d "${SMALL_ROOT_DISK}"
    lxc storage volume attach "${pool}" vol2 c3 /mnt
    lxc start c3
    [ "$(lxc exec c3 -- stat -c '%F %t:%T' /mnt/whiteout)" = "character special file 0:0" ]
    lxc delete -f c3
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
  _backup_export_with_project
  _backup_export_with_project fooproject
}

_backup_export_with_project() {
  project="${1:-"default"}"

  if [ "${project}" != "default" ]; then
    # Create a project
    project="$1"
    lxc project create "$project"
    lxc project switch "$project"

    # Add a root device to the default profile of the project
    pool="lxdtest-$(basename "${LXD_DIR}")"
    lxc profile device add default root disk path="/" pool="${pool}"
  fi

  ensure_import_testimage

  lxc launch testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1

  mkdir "${LXD_DIR}/optimized" "${LXD_DIR}/non-optimized"
  lxd_backend=$(storage_backend "$LXD_DIR")

  # container only

  if storage_backend_optimized_backup "$lxd_backend"; then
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
  if storage_backend_optimized_backup "$lxd_backend"; then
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
  lxc init --empty c1-foo -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1-foo

  lxc export c1-foo "${LXD_DIR}/c1-foo.tar.gz"

  lxc delete c1-foo

  # Cleanup exported tarballs
  rm -f "${LXD_DIR}"/c*.tar.gz

  if [ "${project}" != "default" ]; then
    lxc project switch default
    lxc image rm testimage --project "$project"
    lxc project delete "$project"
  fi
}

test_backup_rename() {
  OUTPUT="$(! lxc query -X POST /1.0/instances/c1/backups/backupmissing -d '{"name": "backupnewname"}' --wait 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "Error: Instance backup not found" ; then
    echo "invalid rename response for missing container"
    false
  fi

  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"

  OUTPUT="$(! lxc query -X POST /1.0/instances/c1/backups/backupmissing -d '{"name": "backupnewname"}' --wait 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "Error: Instance backup not found" ; then
    echo "invalid rename response for missing backup"
    false
  fi

  # Create backup
  lxc query -X POST --wait -d '{"name":"foo"}' /1.0/instances/c1/backups

  # All backups should be listed
  lxc query /1.0/instances/c1/backups | jq --exit-status '.[] == "/1.0/instances/c1/backups/foo"'

  # The specific backup should exist
  lxc query /1.0/instances/c1/backups/foo

  # Rename the container which should rename the backup(s) as well
  lxc mv c1 c2

  # All backups should be listed
  lxc query /1.0/instances/c2/backups | jq --exit-status '.[] == "/1.0/instances/c2/backups/foo"'

  # The specific backup should exist
  lxc query /1.0/instances/c2/backups/foo

  # The old backup should not exist
  ! lxc query /1.0/instances/c1/backups/foo || false

  lxc delete c2
}

test_backup_volume_export() {
  lxc project create fooproject
  lxc project create fooproject-b

  ensure_import_testimage
  ensure_import_testimage fooproject

  pool="lxdtest-$(basename "${LXD_DIR}")"
  # Add a root device to the default profile of the project.
  lxc profile device add default root disk path="/" pool="${pool}" --project fooproject

  _backup_volume_export_with_project default "${pool}"
  _backup_volume_export_with_project fooproject "${pool}"

  if [ "$lxd_backend" = "ceph" ] && [ -n "${LXD_CEPH_CEPHFS:-}" ]; then
    custom_vol_pool="lxdtest-$(basename "${LXD_DIR}")-cephfs"
    lxc storage create "${custom_vol_pool}" cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")-cephfs" volume.size=1MiB

    _backup_volume_export_with_project default "${custom_vol_pool}"
    _backup_volume_export_with_project fooproject "${custom_vol_pool}"

    lxc storage rm "${custom_vol_pool}"
  fi

  lxc image delete testimage --project fooproject
  lxc project delete fooproject
  lxc project delete fooproject-b
}

_backup_volume_export_with_project() {
  project="$1"
  custom_vol_pool="$2"

  if [ "${project}" != "default" ]; then
    lxc project switch "$project"
  fi

  mkdir "${LXD_DIR}/optimized" "${LXD_DIR}/non-optimized" "${LXD_DIR}/optimized-none" "${LXD_DIR}/optimized-squashfs" "${LXD_DIR}/non-optimized-none" "${LXD_DIR}/non-optimized-squashfs"
  lxd_backend=$(storage_backend "$LXD_DIR")

  # Create test container.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"

  # Create custom storage volume.
  lxc storage volume create "${custom_vol_pool}" testvol size=1MiB

  # Attach storage volume to the test container and start.
  lxc storage volume attach "${custom_vol_pool}" testvol c1 /mnt
  lxc start c1

  # Create file on the custom volume.
  echo foo | lxc file push - c1/mnt/test
  lxc_remote exec c1 -- sync /mnt/test

  # Snapshot the custom volume.
  lxc storage volume set "${custom_vol_pool}" testvol user.foo=test-snap0
  lxc storage volume snapshot "${custom_vol_pool}" testvol test-snap0

  # Change the content (the snapshot will contain the old value).
  echo bar | lxc file push - c1/mnt/test
  lxc_remote exec c1 -- sync /mnt/test
  lxc stop -f c1

  lxc storage volume set "${custom_vol_pool}" testvol user.foo=test-snap1
  lxc storage volume snapshot "${custom_vol_pool}" testvol test-snap1
  lxc storage volume set "${custom_vol_pool}" testvol user.foo=post-test-snap1

  if storage_backend_optimized_backup "$lxd_backend"; then
    # Create optimized backups without snapshots.
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.tar.gz" --volume-only --optimized-storage
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.tar" --volume-only --optimized-storage --compression none
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.squashfs" --volume-only --optimized-storage --compression squashfs

    # Extract backups.
    tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol-optimized.tar.gz" -C "${LXD_DIR}/optimized"
    tar --warning=no-timestamp -xf "${LXD_DIR}/testvol-optimized.tar" -C "${LXD_DIR}/optimized-none"
    unsquashfs -f -d "${LXD_DIR}/optimized-squashfs" "${LXD_DIR}/testvol-optimized.squashfs"

    # Check extracted content.
    for d in optimized optimized-none optimized-squashfs; do
      ls -l "${LXD_DIR}/${d}/backup/"
      [ -f "${LXD_DIR}/${d}/backup/index.yaml" ]
      [ -f "${LXD_DIR}/${d}/backup/volume.bin" ]
      [ ! -d "${LXD_DIR}/${d}/backup/volume-snapshots" ]

      ! grep -F -- '- test-snap0' "${LXD_DIR}/${d}/backup/index.yaml" || false
    done
  fi

  # Create non-optimized backups without snapshots.
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.tar.gz" --volume-only
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.tar" --volume-only --compression none
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.squashfs" --volume-only --compression squashfs

  # Extract non-optimized backups.
  tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol.tar.gz" -C "${LXD_DIR}/non-optimized"
  tar --warning=no-timestamp -xf "${LXD_DIR}/testvol.tar" -C "${LXD_DIR}/non-optimized-none"
  unsquashfs -f -d "${LXD_DIR}/non-optimized-squashfs" "${LXD_DIR}/testvol.squashfs"

  # Check extracted content.
  for d in non-optimized non-optimized-none non-optimized-squashfs; do
    ls -l "${LXD_DIR}/${d}/backup/"
    [ -f "${LXD_DIR}/${d}/backup/index.yaml" ]
    [ -d "${LXD_DIR}/${d}/backup/volume" ]
    [ "$(< "${LXD_DIR}/${d}/backup/volume/test")" = "bar" ]
    [ ! -d "${LXD_DIR}/${d}/backup/volume-snapshots" ]

    ! grep -F -- '- test-snap0' "${LXD_DIR}/${d}/backup/index.yaml" || false
  done

  rm "${LXD_DIR}/testvol.tar.gz" "${LXD_DIR}/testvol.tar" "${LXD_DIR}/testvol.squashfs"

  if storage_backend_optimized_backup "$lxd_backend"; then
    # Create optimized backups with snapshots.
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.tar.gz" --optimized-storage
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.tar" --optimized-storage --compression none
    lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol-optimized.squashfs" --optimized-storage --compression squashfs

    # Extract backups.
    tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol-optimized.tar.gz" -C "${LXD_DIR}/optimized"
    tar --warning=no-timestamp -xf "${LXD_DIR}/testvol-optimized.tar" -C "${LXD_DIR}/optimized-none"
    unsquashfs -f -d "${LXD_DIR}/optimized-squashfs" "${LXD_DIR}/testvol-optimized.squashfs"

    # Check extracted content.
    for d in optimized optimized-none optimized-squashfs; do
      ls -l "${LXD_DIR}/${d}/backup/"
      [ -f "${LXD_DIR}/${d}/backup/index.yaml" ]
      [ -f "${LXD_DIR}/${d}/backup/volume.bin" ]
      [ -f "${LXD_DIR}/${d}/backup/volume-snapshots/test-snap0.bin" ]
    done
  fi

  # Create non-optimized backups with snapshots.
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.tar.gz"
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.tar" --compression none
  lxc storage volume export "${custom_vol_pool}" testvol "${LXD_DIR}/testvol.squashfs" --compression squashfs

  # Extract backups.
  tar --warning=no-timestamp -xzf "${LXD_DIR}/testvol.tar.gz" -C "${LXD_DIR}/non-optimized"
  tar --warning=no-timestamp -xf "${LXD_DIR}/testvol.tar" -C "${LXD_DIR}/non-optimized-none"
  unsquashfs -f -d "${LXD_DIR}/non-optimized-squashfs" "${LXD_DIR}/testvol.squashfs"

  # Check extracted content.
  for d in non-optimized non-optimized-none non-optimized-squashfs; do
    ls -l "${LXD_DIR}/${d}/backup/"
    [ -f "${LXD_DIR}/${d}/backup/index.yaml" ]
    [ -d "${LXD_DIR}/${d}/backup/volume" ]
    [ "$(< "${LXD_DIR}/${d}/backup/volume/test")" = "bar" ]
    [ -d "${LXD_DIR}/${d}/backup/volume-snapshots/test-snap0" ]
    [ "$(< "${LXD_DIR}/${d}/backup/volume-snapshots/test-snap0/test")" = "foo" ]

    grep -F -- '- test-snap0' "${LXD_DIR}/${d}/backup/index.yaml"
  done

  old_uuid="$(lxc storage volume get "${custom_vol_pool}" testvol volatile.uuid)"
  old_snap0_uuid="$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 volatile.uuid)"
  old_snap1_uuid="$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 volatile.uuid)"

  # Test non-optimized import.
  lxc storage volume detach "${custom_vol_pool}" testvol c1
  lxc storage volume delete "${custom_vol_pool}" testvol
  lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol.tar.gz"
  lxc storage volume ls "${custom_vol_pool}"
  [ "$(lxc storage volume get "${custom_vol_pool}" testvol user.foo)" = "post-test-snap1" ]
  lxc storage volume show "${custom_vol_pool}" testvol/test-snap0
  [ "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 user.foo)" = "test-snap0" ]
  [ "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 user.foo)" = "test-snap1" ]

  # Check if the imported volume and its snapshots have a new UUID.
  [ -n "$(lxc storage volume get "${custom_vol_pool}" testvol volatile.uuid)" ]
  [ -n "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 volatile.uuid)" ]
  [ -n "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 volatile.uuid)" ]
  [ "$(lxc storage volume get "${custom_vol_pool}" testvol volatile.uuid)" != "${old_uuid}" ]
  [ "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 volatile.uuid)" != "${old_snap0_uuid}" ]
  [ "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 volatile.uuid)" != "${old_snap1_uuid}" ]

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
  if storage_backend_optimized_backup "$lxd_backend"; then
    lxc storage volume detach "${custom_vol_pool}" testvol c1
    lxc storage volume detach "${custom_vol_pool}" testvol2 c1
    lxc storage volume delete "${custom_vol_pool}" testvol
    lxc storage volume delete "${custom_vol_pool}" testvol2
    lxc storage volume import "${custom_vol_pool}" "${LXD_DIR}/testvol-optimized.tar.gz"
    lxc storage volume ls "${custom_vol_pool}"
    [ "$(lxc storage volume get "${custom_vol_pool}" testvol user.foo)" = "post-test-snap1" ]
    [ "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap0 user.foo)" = "test-snap0" ]
    [ "$(lxc storage volume get "${custom_vol_pool}" testvol/test-snap1 user.foo)" = "test-snap1" ]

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
  rm -rf "${LXD_DIR}/non-optimized/"* "${LXD_DIR}/optimized/"* "${LXD_DIR}/non-optimized-none/"* "${LXD_DIR}/optimized-none/"* "${LXD_DIR}/non-optimized-squashfs/"* "${LXD_DIR}/optimized-squashfs/"*
  lxc storage volume detach "${custom_vol_pool}" testvol c1
  lxc storage volume detach "${custom_vol_pool}" testvol2 c1
  lxc storage volume rm "${custom_vol_pool}" testvol
  lxc storage volume rm "${custom_vol_pool}" testvol2
  lxc delete -f c1
  rmdir "${LXD_DIR}/optimized" "${LXD_DIR}/non-optimized" "${LXD_DIR}/optimized-none" "${LXD_DIR}/non-optimized-none" "${LXD_DIR}/non-optimized-squashfs" "${LXD_DIR}/optimized-squashfs"

  if [ "${project}" != "default" ]; then
    lxc project switch default
  fi
}

test_backup_volume_rename_delete() {
  pool="lxdtest-$(basename "${LXD_DIR}")"

  # Create test volume.
  lxc storage volume create "${pool}" vol1 size=1MiB

  OUTPUT="$(! lxc query -X POST /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/backupmissing -d '{"name": "backupnewname"}' --wait 2>&1 || false)"
  if ! echo "${OUTPUT}" | grep -F "Error: Storage volume backup not found" ; then
    echo "invalid rename response for missing storage volume"
    false
  fi

  # Create backup.
  lxc query -X POST --wait -d '{"name":"foo"}' /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups

  # All backups should be listed.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups | jq --exit-status '.[0] == "/1.0/storage-pools/'"${pool}"'/volumes/custom/vol1/backups/foo"'

  # The specific backup should exist.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo
  stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1/foo

  # Delete backup and check it is removed from DB and disk.
  lxc query -X DELETE --wait /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo
  ! lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1 || false

  # Create backup again to test rename.
  lxc query -X POST --wait -d '{"name":"foo"}' /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups

  # Rename the container which should rename the backup(s) as well.
  lxc storage volume rename "${pool}" vol1 vol2

  # All backups should be listed.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups | jq --exit-status '.[0] == "/1.0/storage-pools/'"${pool}"'/volumes/custom/vol2/backups/foo"'

  # The specific backup should exist.
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups/foo
  stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2/foo

  # The old backup should not exist.
  ! lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol1/backups/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1/foo || false
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol1 || false

  # Rename backup itself and check its renamed in DB and on disk.
  lxc query -X POST --wait -d '{"name":"foo2"}' /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups/foo
  lxc query /1.0/storage-pools/"${pool}"/volumes/custom/vol2/backups | jq --exit-status '.[0] == "/1.0/storage-pools/'"${pool}"'/volumes/custom/vol2/backups/foo2"'
  stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2/foo2
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2/foo || false

  # Remove volume and check the backups are removed too.
  lxc storage volume rm "${pool}" vol2
  ! stat "${LXD_DIR}"/backups/custom/"${pool}"/default_vol2 || false
}

test_backup_instance_uuid() {
  echo "==> Checking instance UUIDs during backup operation"
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  initialUUID=$(lxc config get c1 volatile.uuid)
  initialGenerationID=$(lxc config get c1 volatile.uuid.generation)

  # export and import should preserve the UUID and generation UUID
  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  lxc delete c1
  lxc import "${LXD_DIR}/c1.tar.gz"

  newUUID=$(lxc config get c1 volatile.uuid)
  newGenerationID=$(lxc config get c1 volatile.uuid.generation)

  if [ "${initialGenerationID}" != "${newGenerationID}" ] || [ "${initialUUID}" != "${newUUID}" ]; then
    echo "==> UUID and generation UUID of the instance should remain the same after importing the backup file"
    false
  fi

  lxc delete c1

  # Cleanup exported tarballs
  rm "${LXD_DIR}"/c1.tar.gz
}

test_backup_volume_expiry() {
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  # Create custom volume.
  lxc storage volume create "${poolName}" vol1 size=1MiB

  # Check that a volume backup refuses an unknown compression argument.
  local output
  if output="$(CLIENT_DEBUG="" SHELL_TRACING="" lxc query --request POST --data '{"compression_algorithm":"gzip --keep"}' /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups 2>&1)"; then
    echo "ERROR: Volume backup accepted an unknown compression argument" >&2
    exit 1
  fi

  echo "${output}" | grep -F 'Invalid compression argument "--keep"'

  # Create storage volume backups using the API directly.
  # The first one is created with an expiry date, the second one never expires.
  lxc query -X POST --wait -d '{"expires_at":"2023-07-17T00:00:00Z"}' /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups
  lxc query -X POST --wait -d '{}' /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups

  # Check that both backups are listed.
  lxc query /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups | jq --exit-status 'length == 2'

  # Restart LXD which will trigger the task which removes expired volume backups.
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  # Check that there's only one backup remaining.
  lxc query /1.0/storage-pools/"${poolName}"/volumes/custom/vol1/backups | jq --exit-status 'length == 1'

  # Cleanup.
  lxc storage volume delete "${poolName}" vol1
}

test_backup_export_import_recover() {
  lxd_backend=$(storage_backend "$LXD_DIR")

  if [ "$lxd_backend" = "pure" ]; then
    echo "==> SKIP: Storage driver does not support recovery"
    return
  fi

  (
    local poolName
    poolName="lxdtest-$(basename "${LXD_DIR}")"

    # Create and export an instance.
    lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
    lxc export c1 "${LXD_DIR}/c1.tar.gz"
    lxc delete c1

    # Import instance and remove no longer required tarball.
    lxc import "${LXD_DIR}/c1.tar.gz" c2
    rm "${LXD_DIR}/c1.tar.gz"

    # Remove imported instance enteries from database.
    lxd sql global "DELETE FROM instances WHERE name = 'c2'"
    lxd sql global "DELETE FROM storage_volumes WHERE name = 'c2'"

    # Recover removed instance.
    lxd recover <<EOF
yes
yes
EOF

    # Remove recovered instance.
    lxc delete c2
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
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  # Create an instance with snapshot.
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1

  # Verify the original instance has snapshots.
  lxc query "/1.0/storage-pools/${poolName}/volumes/container/c1/snapshots" | jq --exit-status 'length == 1'

  # Export the instance and remove it.
  lxc export c1 "${LXD_DIR}/c1.tar.gz" --instance-only
  lxc delete c1

  # Import the instance from tarball.
  lxc import "${LXD_DIR}/c1.tar.gz"

  # Verify imported instance has no snapshots.
  lxc query "/1.0/storage-pools/${poolName}/volumes/container/c1/snapshots" | jq --exit-status '. == []'

  rm "${LXD_DIR}/c1.tar.gz"
  lxc delete c1
}

_setup_backup_metadata_volumes() {
  local custom_vol_pool="${1}"
  ensure_import_testimage

  # Create an instance with one snapshot.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1

  # Attach a disk from another pool with one snapshot.
  lxc storage create "${custom_vol_pool}" dir
  lxc storage volume create "${custom_vol_pool}" foo
  lxc storage volume snapshot "${custom_vol_pool}" foo
  lxc storage volume attach "${custom_vol_pool}" foo c1 path=/mnt
  lxc query "/1.0/instances/c1" | jq --exit-status '.expanded_devices | map(select(.type=="disk")) | length == 2'
}

test_backup_metadata_on_disk() {
  local highest_version backup_yaml_path custom_vol_pool
  highest_version="$(lxc query /1.0 | jq --exit-status --raw-output '.environment.backup_metadata_version_range[1]')"
  custom_vol_pool="lxdtest-$(basename "${LXD_DIR}")-dir"
  _setup_backup_metadata_volumes "${custom_vol_pool}"

  lxc start c1
  backup_yaml_path="${LXD_DIR}/containers/c1/backup.yaml"
  cat "${backup_yaml_path}"

  # Test the containers backup config contains the latest format.
  yq --exit-status '.snapshots | length == 1' < "${backup_yaml_path}"
  yq --exit-status '.version == '"${highest_version}"'' < "${backup_yaml_path}"
  yq --exit-status '.volumes | length == 2' < "${backup_yaml_path}"
  yq --exit-status '.volumes.[0].snapshots | length == 1' < "${backup_yaml_path}"
  yq --exit-status '.volumes.[1].snapshots | length == 1' < "${backup_yaml_path}"
  yq --exit-status '.pools | length == 2' < "${backup_yaml_path}"

  # Test attaching the same vol a second time doesn't increase it's appearance in the backup config.
  lxc storage volume attach "${custom_vol_pool}" foo c1 foo2 /mnt2
  lxc query "/1.0/instances/c1" | jq --exit-status '.expanded_devices | map(select(.type=="disk")) | length == 3'
  yq --exit-status '.volumes | length == 2' < "${backup_yaml_path}"
  yq --exit-status '.volumes.[0].snapshots | length == 1' < "${backup_yaml_path}"
  yq --exit-status '.volumes.[1].snapshots | length == 1' < "${backup_yaml_path}"
  yq --exit-status '.pools | length == 2' < "${backup_yaml_path}"
  lxc storage volume detach "${custom_vol_pool}" foo c1 foo2

  # Test custom volume changes are reflected in the config file.
  lxc storage volume set "${custom_vol_pool}" foo user.foo bar # test volume config update
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .config."user.foo" == "bar"' < "${backup_yaml_path}"
  lxc storage volume unset "${custom_vol_pool}" foo user.foo
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .config."user.foo" == null' < "${backup_yaml_path}"
  yq --exit-status '.volumes | length == 2' < "${backup_yaml_path}"
  yq --exit-status '.pools | length == 2' < "${backup_yaml_path}"
  lxc storage volume detach "${custom_vol_pool}" foo c1 # test detaching/attaching vol and its effects on the list of vols and pools
  yq --exit-status '.volumes | length == 1' < "${backup_yaml_path}"
  yq --exit-status '.pools | length == 1' < "${backup_yaml_path}"
  lxc storage volume attach "${custom_vol_pool}" foo c1 path=/mnt
  yq --exit-status '.volumes | length == 2' < "${backup_yaml_path}"
  yq --exit-status '.pools | length == 2' < "${backup_yaml_path}"

  # Test custom volume snapshots changes are reflected in the config file.
  lxc storage volume snapshot "${custom_vol_pool}" foo # test snapshot creation
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots | length == 2' < "${backup_yaml_path}"
  lxc storage volume rm "${custom_vol_pool}" foo/snap1
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots | length == 1' < "${backup_yaml_path}"
  lxc storage volume rename "${custom_vol_pool}" foo/snap0 foo/snap00 # test snapshot rename
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots.[] | select(.name == "snap00") | .name == "snap00"' < "${backup_yaml_path}"
  ! yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots.[] | select(.name == "snap0")' < "${backup_yaml_path}" || false
  lxc storage volume rename "${custom_vol_pool}" foo/snap00 foo/snap0
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots.[] | select(.name == "snap0") | .name == "snap0"' < "${backup_yaml_path}"
  ! yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots.[] | select(.name == "snap00")' < "${backup_yaml_path}" || false
  lxc storage volume set "${custom_vol_pool}" foo/snap0 --property description bar # test snapshot update (only description can be updated on snaps)
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots.[] | select(.name == "snap0") | .description == "bar"' < "${backup_yaml_path}"
  lxc storage volume unset "${custom_vol_pool}" foo/snap0 --property description
  yq --exit-status '.volumes.[] | select(.name == "foo" and .pool == "'"${custom_vol_pool}"'") | .snapshots.[] | select(.name == "snap0") | .description == ""' < "${backup_yaml_path}"

  lxc delete -f c1
  lxc storage volume delete "${custom_vol_pool}" foo
  lxc storage delete "${custom_vol_pool}"
}

test_backup_metadata() {
  local lowest_version highest_version tmpDir custom_vol_pool

  # Fetch the least and most recent supported backup metadata version from the range.
  lowest_version="$(lxc query /1.0 | jq --exit-status --raw-output '.environment.backup_metadata_version_range[0]')"
  highest_version="$(lxc query /1.0 | jq --exit-status --raw-output '.environment.backup_metadata_version_range[1]')"

  [ "$lowest_version" = "1" ]
  [ "$highest_version" = "2" ]

  tmpDir=$(mktemp -d -p "${TEST_DIR}" metadata-XXX)

  custom_vol_pool="lxdtest-$(basename "${LXD_DIR}")-dir"
  _setup_backup_metadata_volumes "${custom_vol_pool}"

  # Export the instance without setting an export version.
  # The server should implicitly pick its latest supported version.
  lxc export c1 "${tmpDir}/c1.tar.gz"
  tar -xzf "${tmpDir}/c1.tar.gz" -C "${tmpDir}" --occurrence=1 backup/index.yaml

  cat "${tmpDir}/backup/index.yaml"
  yq --exit-status '.snapshots | length == 1' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.version == '"${highest_version}"'' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volumes | length == 2' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volumes.[0].snapshots | length == 1' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.pools | length == 2' < "${tmpDir}/backup/index.yaml"

  rm -rf "${tmpDir}/backup" "${tmpDir}/c1.tar.gz"

  # Export the instance using the specified lowest export version.
  # The server should used the provided version instead of its default.
  lxc export c1 "${tmpDir}/c1.tar.gz" --export-version "${lowest_version}"
  tar -xzf "${tmpDir}/c1.tar.gz" -C "${tmpDir}" --occurrence=1 backup/index.yaml

  cat "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.version == null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.container != null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.pool != null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volume != null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.snapshots | length == 1' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volume_snapshots | length == 1' < "${tmpDir}/backup/index.yaml"

  rm -rf "${tmpDir}/backup" "${tmpDir}/c1.tar.gz"
  lxc delete c1

  # Create a custom storage volume with one snapshot.
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"
  lxc storage volume create "${poolName}" vol1 size=1MiB
  lxc storage volume snapshot "${poolName}" vol1

  # Export the custom storage volume without setting an export version.
  # The server should implicitly pick its latest supported version.
  lxc storage volume export "${poolName}" vol1 "${tmpDir}/vol1.tar.gz"
  tar -xzf "${tmpDir}/vol1.tar.gz" -C "${tmpDir}" --occurrence=1 backup/index.yaml

  cat "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.version == '"${highest_version}"'' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.instance == null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volumes | length == 1' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volumes.[0].snapshots | length == 1' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.pools | length == 1' < "${tmpDir}/backup/index.yaml"

  rm -rf "${tmpDir}/backup" "${tmpDir}/vol1.tar.gz"

  # Export the custom storage volume using the specified lowest export version.
  # The server should used the provided version instead of its default.
  lxc storage volume export "${poolName}" vol1 "${tmpDir}/vol1.tar.gz" --export-version "${lowest_version}"
  tar -xzf "${tmpDir}/vol1.tar.gz" -C "${tmpDir}" --occurrence=1 backup/index.yaml

  cat "${tmpDir}/backup/index.yaml"
  yq --exit-status '.snapshots | length == 1' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.version == null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.container == null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volume != null' < "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.volume_snapshots | length == 1' < "${tmpDir}/backup/index.yaml"

  rm -rf "${tmpDir}/backup" "${tmpDir}/vol1.tar.gz"
  lxc storage volume delete "${poolName}" vol1
  lxc storage volume delete "${custom_vol_pool}" foo
  lxc storage delete "${custom_vol_pool}"

  rmdir "${tmpDir}"
}

# _assert_backup_file_has_no_pool_config checks that the given pool is present in the backup metadata file
# but does not contain any configuration. The root argument is the yq path of the backup config within the
# file (empty for backup.yaml, ".config" for index.yaml). Both the current (pools) and old (pool) formats are checked.
_assert_backup_file_has_no_pool_config() {
  local file="${1}"
  local root="${2}"
  local pool="${3}"
  local sentinel="${4}"
  local pool_selector="((${root}.pools // [])[], ${root}.pool) | select(. != null)"
  local key

  cat "${file}"

  # The pool itself must still be listed.
  yq --exit-status "[${pool_selector} | select(.name == \"${pool}\")] | length == 1" < "${file}"
  yq --exit-status "${pool_selector} | select(.name == \"${pool}\") | .driver == \"$(storage_backend "${LXD_DIR}")\"" < "${file}"

  # The pool must not carry any configuration.
  yq --exit-status "${pool_selector} | select(.name == \"${pool}\") | (.config // {}) | length == 0" < "${file}"

  # None of the keys of the actual pool configuration must be present.
  for key in $(lxc query "/1.0/storage-pools/${pool}" | jq --exit-status --raw-output '.config | keys[]'); do
    yq --exit-status "${pool_selector} | select(.name == \"${pool}\") | (.config // {}) | has(\"${key}\") | not" < "${file}"
  done

  # The pool's sentinel configuration value must not appear anywhere in the file.
  if grep -F -- "${sentinel}" "${file}"; then
    echo "ERROR: Backup metadata file ${file} contains storage pool configuration"
    exit 1
  fi
}

test_backup_metadata_pool_config() {
  ensure_import_testimage

  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  # Set a recognizable value in the pool configuration so its presence can be detected anywhere in the backup files.
  local sentinel="backup-pool-config-sentinel-$$"
  lxc storage set "${poolName}" user.backup-test="${sentinel}"
  lxc query "/1.0/storage-pools/${poolName}" | jq --exit-status '.config | length > 1'

  tmpDir=$(mktemp -d -p "${TEST_DIR}" pool-config-XXX)

  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1

  sub_test "Verify the instance's backup.yaml file does not contain pool configuration"
  # The instance's volume must be mounted to access its backup.yaml file.
  lxc start c1
  _assert_backup_file_has_no_pool_config "${LXD_DIR}/containers/c1/backup.yaml" "" "${poolName}" "${sentinel}"
  lxc stop -f c1

  # The backup.yaml file is never included in export tarballs, the backup config is embedded in index.yaml instead.
  sub_test "Verify the backup index.yaml file of the latest format does not contain pool configuration"
  lxc export c1 "${tmpDir}/c1.tar.gz"
  tar --warning=no-timestamp -xzf "${tmpDir}/c1.tar.gz" -C "${tmpDir}" --occurrence=1 backup/index.yaml
  _assert_backup_file_has_no_pool_config "${tmpDir}/backup/index.yaml" ".config" "${poolName}" "${sentinel}"
  rm -rf "${tmpDir}/backup" "${tmpDir}/c1.tar.gz"

  sub_test "Verify the backup index.yaml file of the oldest format does not contain pool configuration"
  lxc export c1 "${tmpDir}/c1.tar.gz" --export-version 1
  tar --warning=no-timestamp -xzf "${tmpDir}/c1.tar.gz" -C "${tmpDir}" --occurrence=1 backup/index.yaml
  yq --exit-status '.config.pool != null' < "${tmpDir}/backup/index.yaml"
  _assert_backup_file_has_no_pool_config "${tmpDir}/backup/index.yaml" ".config" "${poolName}" "${sentinel}"
  rm -rf "${tmpDir}/backup" "${tmpDir}/c1.tar.gz"

  lxc delete c1
  lxc storage unset "${poolName}" user.backup-test
  rmdir "${tmpDir}"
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
  instance:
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
      cloudinit:
        type: disk
        source: cloud-init:config
    profiles:
      - default
    stateful: false
  pools:
    - name: ${poolName}
      driver: dir
  volumes:
    - name: inconsistent-instance
      type: container
      pool: ${poolName}
      content_type: filesystem
      config:
        volatile.uuid: "96c0c029-e0f4-4d36-8a2a-49eaa4b1572f"
      snapshots:
        - name: snap0
          content_type: filesystem
          config: {}
  snapshots:
    - name: snap0
      architecture: x86_64

EOF
  cat > "${tmpDir}/backup/container/backup.yaml" <<EOF
instance:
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
    cloudinit:
      type: disk
      source: cloud-init:config
  profiles:
    - default
  stateful: false
pools:
  - name: ${poolName}
    driver: dir
volumes:
  - name: inconsistent-instance
    type: container
    pool: ${poolName}
    content_type: filesystem
    config:
      volatile.uuid: "96c0c029-e0f4-4d36-8a2a-49eaa4b1572f"
    snapshots:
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
  yq --exit-status '.instance.config = {}' < "${tmpDir}/backup/container/backup.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/container/backup.yaml"
  yq --exit-status '.instance.expanded_config = {}' < "${tmpDir}/backup/container/backup.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/container/backup.yaml"

  # Re-package the fixed archive.
  tar -cf "${tmpDir}/fixed-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/fixed-backup.tar"

  lxc delete inconsistent-instance

  # Now make the index inconsistent.
  yq --exit-status '.config.instance.config += {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.instance.expanded_config += {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the inconsistent archive.
  tar -cf "${tmpDir}/inconsistent-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball fails.
  ! lxc import "${tmpDir}/inconsistent-backup.tar" >/dev/null 2>error || false
  [ "$(tail -1 error)" = 'Error: Failed checking if instance creation allowed: Invalid value "true" for config "security.privileged" on container "inconsistent-instance" of project "restricted": Privileged containers are forbidden' ]

  # Fix the index.
  yq --exit-status '.config.instance.config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.instance.expanded_config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the fixed archive.
  tar -cf "${tmpDir}/fixed-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/fixed-backup.tar"

  lxc delete inconsistent-instance

  # Now make the index snapshot inconsistent.
  yq --exit-status '.config.snapshots[0].config = {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.snapshots[0].expanded_config = {"security.privileged": "true"}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the inconsistent archive.
  tar -cf "${tmpDir}/inconsistent-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball fails.
  ! lxc import "${tmpDir}/inconsistent-backup.tar" >/dev/null 2>error || false
  [ "$(tail -1 error)" = 'Error: Failed checking if instance creation allowed: Invalid value "true" for config "security.privileged" on container "inconsistent-instance/snap0" of project "restricted": Privileged containers are forbidden' ]

  # Fix the index snapshot.
  yq --exit-status '.config.snapshots[0].config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"
  yq --exit-status '.config.snapshots[0].expanded_config = {}' < "${tmpDir}/backup/index.yaml" > temp.yaml && mv temp.yaml "${tmpDir}/backup/index.yaml"

  # Re-package the fixed archive.
  tar -cf "${tmpDir}/fixed-backup.tar" -C "${tmpDir}" "backup/"

  # Importing the instance from tarball succeeds.
  lxc import "${tmpDir}/fixed-backup.tar"

  lxc delete inconsistent-instance

  # Apply device overrides different from the backup config which lead to failure during import.
  ! lxc import "${tmpDir}/fixed-backup.tar" --device "cloudinit,type=unix-block" >/dev/null 2>error || false
  [ "$(tail -1 error)" = 'Error: Failed checking if instance creation allowed: Invalid device "cloudinit" on container "inconsistent-instance" of project "restricted": Unix block devices are forbidden' ]

  lxc project delete restricted
  rm -rf "${tmpDir}/backup"
  rm error

  # Check an exported instance doesn't contain a backup config.
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc export c1 "${tmpDir}/c1.tar.gz"
  tar -xzf "${tmpDir}/c1.tar.gz" -C "${tmpDir}"
  [ ! -f "${tmpDir}/backup/container/backup.yaml" ]

  lxc delete -f c1
  rm -r "${tmpDir}"
}

# _backup_nullable_assert_keys fails if any key under ${path} in ${file}
# is missing from the space-separated allowlist ${expected}. Catches new
# Info / Config fields that have not yet been wired into the per-kind
# matrix below.
_backup_nullable_assert_keys() {
  local file path expected actualKey
  file="${1}"
  path="${2}"
  expected=" ${3} "

  # yq from the LXD test snap quotes scalar string output, strip them
  # before comparing.
  while read -r actualKey; do
    actualKey="${actualKey%\"}"
    actualKey="${actualKey#\"}"
    case "${expected}" in
      *" ${actualKey} "*) ;;
      *)
        echo "FAIL: unexpected key '${actualKey}' at ${path} in ${file}" >&2
        echo "Update the per-kind nullableScalar / nullableList / required path lists in test/suites/backup.sh." >&2
        return 1
        ;;
    esac
  done < <(yq --exit-status "${path} | keys | .[]" "${file}")
}

# _backup_nullable_filter_keys prints the leaf keys directly under the
# given prefix from a space-separated path list. The prefix is the
# leading portion of the path (e.g. empty for top-level, ".config" for
# the config object); paths nested deeper than one level past the prefix
# are skipped. Output is the matching keys joined by spaces.
_backup_nullable_filter_keys() {
  local prefix path key result
  prefix="${1}"
  shift
  result=""
  for path in "$@"; do
    case "${path}" in
      "${prefix}".*)
        key="${path#"${prefix}".}"
        case "${key}" in
          *.*) ;;
          *) result="${result} ${key}" ;;
        esac
        ;;
      *) ;;
    esac
  done
  echo "${result# }"
}

# _backup_nullable_gen_mutations prints one yq mutation per (field,
# pattern) pair for each path in the three category lists. Each line is
# TAB-separated: outcome<TAB>mutation. Outcome is one of pass (import
# must succeed), fail (import must reject), or any (no assertion on rc,
# only panic-safety + cleanup). Categories assign outcomes per the four
# standard patterns (delete, null, empty array, array of one null):
#   nullable_scalar: pass pass fail fail
#   nullable_list:   pass pass pass fail
#   required:        fail fail fail fail
# These categories were derived empirically from a full-matrix run;
_backup_nullable_gen_mutations() {
  local nullableScalar nullableList required path
  nullableScalar="${1}"
  nullableList="${2}"
  required="${3}"

  for path in ${nullableScalar}; do
    printf '%s\t%s\n' \
      "pass" "del(${path})" \
      "pass" "${path} = null" \
      "fail" "${path} = []" \
      "fail" "${path} = [null]"
  done
  for path in ${nullableList}; do
    printf '%s\t%s\n' \
      "pass" "del(${path})" \
      "pass" "${path} = null" \
      "pass" "${path} = []" \
      "fail" "${path} = [null]"
  done
  for path in ${required}; do
    printf '%s\t%s\n' \
      "fail" "del(${path})" \
      "fail" "${path} = null" \
      "fail" "${path} = []" \
      "fail" "${path} = [null]"
  done
}

test_backup_nullable_fields() {
  local tmpDir respawned
  tmpDir=$(mktemp --directory --tmpdir="${TEST_DIR}" backups-nullable-XXX)
  respawned=0

  # net/http recovers panics in HTTP handlers and logs them at INFO
  # level, which only get written when SERVER_DEBUG is set. Avoid the
  # ~30s respawn cost when the suite was already started in verbose
  # mode (LXD_VERBOSE=1 or LXD_DEBUG=1).
  if [ -z "${SERVER_DEBUG:-}" ]; then
    shutdown_lxd "${LXD_DIR}"
    SERVER_DEBUG=--verbose respawn_lxd "${LXD_DIR}" true
    respawned=1
  fi

  sub_test "Instance backup index.yaml mutations are panic-safe"
  _backup_nullable_fields_run instance "${tmpDir}/instance"

  sub_test "VM backup index.yaml mutations are panic-safe"
  _backup_nullable_fields_run vm "${tmpDir}/vm"

  sub_test "Custom volume backup index.yaml mutations are panic-safe"
  _backup_nullable_fields_run volume "${tmpDir}/volume"

  rm --recursive "${tmpDir}"
  if [ "${respawned}" = "1" ]; then
    shutdown_lxd "${LXD_DIR}"
    respawn_lxd "${LXD_DIR}" true
  fi
}

# _backup_nullable_fields_run drives panic-safety fuzzing of the backup
# index.yaml import path for one resource kind. For every (field, pattern)
# pair drawn from the per-kind nullableScalar / nullableList / required
# path lists it rewrites index.yaml in a real exported tarball, attempts
# an import, runs panic_checker, and asserts no leftover resource. The
# import return code is asserted against the per-mutation outcome tag
# (pass / fail / any).
_backup_nullable_fields_run() {
  local kind workDir name pool nullableScalar nullableList required crossPath mutation outcome rc
  local -a initCmd snapshotCmd exportCmd cleanupCmd importCmd deleteCmd listCmd
  kind="${1}"
  workDir="${2}"
  mkdir --parents "${workDir}/extract"

  case "${kind}" in
    instance)
      name=nullable-test
      initCmd=(lxc init --empty "${name}" --device "${SMALL_ROOT_DISK}")
      snapshotCmd=(lxc snapshot "${name}" snap0)
      exportCmd=(lxc export "${name}" "${workDir}/baseline.tar" --compression none)
      cleanupCmd=(lxc delete --force "${name}")
      importCmd=(lxc import "${workDir}/case.tar")
      deleteCmd=(lxc delete --force "${name}")
      listCmd=(lxc list --format csv --columns n)
      # .type is nullable on instance because the import path defaults
      # to "container" when missing, and the tarball really is a
      # container; on vm the same default would unpack with the wrong
      # layout, so .type is required there.
      nullableScalar=".backend .optimized .optimized_header .pool .type .config.version"
      nullableList=".config.pools .config.profiles"
      required=".config .name .snapshots .config.instance .config.snapshots .config.volumes"
      crossPath=1
      ;;
    vm)
      name=nullable-test-vm
      initCmd=(lxc init --empty --vm "${name}" --device "${SMALL_ROOT_DISK}")
      snapshotCmd=(lxc snapshot "${name}" snap0)
      exportCmd=(lxc export "${name}" "${workDir}/baseline.tar" --compression none)
      cleanupCmd=(lxc delete --force "${name}")
      importCmd=(lxc import "${workDir}/case.tar")
      deleteCmd=(lxc delete --force "${name}")
      listCmd=(lxc list --format csv --columns n)
      nullableScalar=".backend .optimized .optimized_header .pool .config.version"
      nullableList=".config.pools .config.profiles"
      required=".config .name .snapshots .type .config.instance .config.snapshots .config.volumes"
      crossPath=1
      ;;
    volume)
      name=nullable-vol-test
      pool=$(lxc profile device get default root pool)
      initCmd=(lxc storage volume create "${pool}" "${name}")
      snapshotCmd=(lxc storage volume snapshot "${pool}" "${name}" snap0)
      exportCmd=(lxc storage volume export "${pool}" "${name}" "${workDir}/baseline.tar" --compression none)
      cleanupCmd=(lxc storage volume delete "${pool}" "${name}")
      importCmd=(lxc storage volume import "${pool}" "${workDir}/case.tar" "${name}")
      deleteCmd=(lxc storage volume delete "${pool}" "${name}")
      listCmd=(lxc storage volume list "${pool}" --format csv --columns n)
      # .name is nullable for a volume because the import command takes
      # the name as a CLI argument. .config.instance / .config.profiles
      # / .config.snapshots do not apply to volumes; volume snapshots
      # live under .config.volumes[0].snapshots instead.
      nullableScalar=".backend .name .optimized .optimized_header .pool .type .config.version"
      nullableList=".config.pools"
      required=".config .snapshots .config.volumes"
      crossPath=0
      ;;
    *)
      echo "Unknown kind: ${kind}" >&2
      return 1
      ;;
  esac

  # Use a real exported tarball as the baseline rather than hand-rolled
  # YAML so any code path that depends on a well-formed export is
  # exercised at least once before tampering.
  "${initCmd[@]}"
  "${snapshotCmd[@]}"
  "${exportCmd[@]}"
  "${cleanupCmd[@]}"

  tar --extract --file "${workDir}/baseline.tar" --directory "${workDir}/extract"
  cp "${workDir}/extract/backup/index.yaml" "${workDir}/baseline-index.yaml"

  # Refuse to run if the real export carries an unknown key. The
  # mutation matrix only covers the fields we have decided how to
  # handle, so a new key has to come with an explicit test update.
  # Expected sets are derived from the union of the three categorised
  # path lists so adding a field in one place updates both the matrix
  # and this guard.
  local allPaths topKeys configKeys
  allPaths="${nullableScalar} ${nullableList} ${required}"
  # shellcheck disable=SC2086 # path lists are deliberate word splits.
  topKeys=$(_backup_nullable_filter_keys "" ${allPaths})
  # shellcheck disable=SC2086
  configKeys=$(_backup_nullable_filter_keys ".config" ${allPaths})
  _backup_nullable_assert_keys "${workDir}/baseline-index.yaml" "." "${topKeys}"
  _backup_nullable_assert_keys "${workDir}/baseline-index.yaml" ".config" "${configKeys}"

  # Sanity-check that the unmutated tarball still imports.
  tar --create --file "${workDir}/case.tar" --directory "${workDir}/extract" backup/
  "${importCmd[@]}"
  "${deleteCmd[@]}"

  # panic_checker scans the full daemon log and lxc list is a daemon
  # round-trip. Both run once per kind after the loop, not per mutation
  # (the previous per-mutation calls cost ~3s across the suite).
  # Panics remain attributable via lxd.log timestamps and request paths;
  # a leak from any mutation still appears in the post-loop list call,
  # and an inter-mutation name collision surfaces as an unexpected rc on
  # the next iteration's import.
  while IFS=$'\t' read -r outcome mutation; do
    yq --exit-status "${mutation}" < "${workDir}/baseline-index.yaml" > "${workDir}/extract/backup/index.yaml"
    tar --create --file "${workDir}/case.tar" --directory "${workDir}/extract" backup/

    rc=0
    "${importCmd[@]}" || rc=$?
    if [ "${rc}" = "0" ]; then
      "${deleteCmd[@]}"
    fi
    echo "NULLABLE_RC kind=${kind} outcome=${outcome} rc=${rc} mutation=${mutation}"

    case "${outcome}" in
      pass)
        if [ "${rc}" != "0" ]; then
          echo "FAIL: expected import success but rc=${rc} for mutation: ${mutation}" >&2
          return 1
        fi
        ;;
      fail)
        if [ "${rc}" = "0" ]; then
          echo "FAIL: expected import rejection but rc=0 for mutation: ${mutation}" >&2
          return 1
        fi
        ;;
      any) ;;
      *)
        echo "FAIL: unknown outcome tag '${outcome}' for mutation: ${mutation}" >&2
        return 1
        ;;
    esac
  done < <(
    _backup_nullable_gen_mutations "${nullableScalar}" "${nullableList}" "${required}"
    if [ "${crossPath}" = "1" ]; then
      # Cross-path: the top-level snapshot list must agree with the inner
      # config, so flip them out of agreement. Both must be rejected.
      printf 'fail\t%s\n' \
        '.snapshots = ["snap0"] | .config.snapshots = []' \
        '.snapshots = ["snap0"] | .config.volumes[0].snapshots = []'
    fi
  )

  panic_checker "${TEST_DIR}"
  if "${listCmd[@]}" | grep --fixed-strings --line-regexp "${name}"; then
    echo "FAIL: leftover ${kind} after mutation loop" >&2
    return 1
  fi
}
