test_storage_driver_zfs() {
  local lxd_backend

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "$lxd_backend" != "zfs" ]; then
    export TEST_UNMET_REQUIREMENT="zfs specific test, not for ${lxd_backend}"
    return
  fi

  do_storage_driver_zfs ext4
  do_storage_driver_zfs xfs
  do_storage_driver_zfs btrfs

  do_zfs_cross_pool_copy
  do_zfs_delegate
  do_zfs_rebase
  do_recursive_copy_snapshot_cleanup
  do_zfs_bucket_dataset_cleanup
  do_zfs_image_variants
  do_zfs_image_variant_blocksize
  do_zfs_encrypted_pools
}

do_zfs_delegate() {
  if ! zfs --help | grep -wF "zone" >/dev/null; then
    echo "==> SKIP: Skipping ZFS delegation tests due as installed version doesn't support it"
    return
  fi

  # XXX: Ensure that `/dev/zfs` has mode 0666 so that any user on the system
  #      can interact with it. Setting those permissions is udev's job but the
  #      needed rule ships in the `zfsutils-linux` which might be installed after
  #      the kernel module is loaded and the device node created leaving it
  #      with 0600 permissions. When those permissions are not tweaked by udev,
  #      any interaction with zfs tools in the container will fail with:
  #      > Permission denied the ZFS utilities must be run as root.
  zfsPerm=$(stat -c '%a' /dev/zfs)
  if [ $((zfsPerm & 7)) -eq 0 ]; then
      chmod 0666 /dev/zfs
  fi

  # Import image into default storage pool.
  ensure_import_testimage

  # Test enabling delegation.
  storage_pool="lxdtest-$(basename "${LXD_DIR}")"

  lxc init testimage c1
  lxc storage volume set "${storage_pool}" container/c1 zfs.delegate=true
  lxc start c1

  PID="$(lxc list -f csv -c p c1)"
  nsenter -t "${PID}" -U -- zfs list -H -o name | grep -wF containers/c1

  # Confirm that ZFS dataset is empty when off.
  lxc stop -f c1
  lxc storage volume unset "${storage_pool}" container/c1 zfs.delegate
  lxc start c1

  PID="$(lxc list -f csv -c p c1)"
  if nsenter -t "${PID}" -U -- zfs list -H -o name | grep -wF containers/c1; then
    echo "ZFS dataset is not empty when delegation is off"
    false
  fi

  lxc delete -f c1
}

do_zfs_cross_pool_copy() {
  # Import image into default storage pool.
  ensure_import_testimage

  lxc storage create lxdtest-"$(basename "${LXD_DIR}")"-dir dir

  lxc init testimage c1 -s lxdtest-"$(basename "${LXD_DIR}")"-dir
  lxc copy c1 c2 -s lxdtest-"$(basename "${LXD_DIR}")"

  # Check created zfs volume
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c2")" = "filesystem" ]

  # Turn on block mode
  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode true

  lxc copy c1 c3 -s lxdtest-"$(basename "${LXD_DIR}")"

  # Check created zfs volume
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c3")" = "volume" ]

  # Turn off block mode
  lxc storage unset lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode

  lxc storage create lxdtest-"$(basename "${LXD_DIR}")"-zfs zfs

  lxc init testimage c4 -s lxdtest-"$(basename "${LXD_DIR}")"-zfs
  lxc copy c4 c5 -s lxdtest-"$(basename "${LXD_DIR}")"

  # Check created zfs volume
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c5")" = "filesystem" ]

  # Turn on block mode
  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode true

  # Although block mode is turned on on the target storage pool, c6 will be created as a dataset.
  # That is because of optimized transfer which doesn't change the volume type.
  lxc copy c4 c6 -s lxdtest-"$(basename "${LXD_DIR}")"

  # Check created zfs volume
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c6")" = "filesystem" ]

  # Turn off block mode
  lxc storage unset lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode

  # Clean up
  lxc delete c1 c2 c3 c4 c5 c6
  lxc storage rm lxdtest-"$(basename "${LXD_DIR}")"-dir
  lxc storage rm lxdtest-"$(basename "${LXD_DIR}")"-zfs
}

do_zfs_rebase() {
  # Test ZFS rebase clone_copy mode
  local storage_pool

  storage_pool="lxdtest-$(basename "${LXD_DIR}")"

  # Ensure image is imported
  ensure_import_testimage

  # Create a source instance from the image
  lxc init testimage rebase-src
  src_ds="${storage_pool}/containers/rebase-src"
  src_origin="$(zfs get -H -o value origin "${src_ds}")"

  # Clone copy before any snapshots taken (this should create a clone with origin set to source)
  lxc storage set "${storage_pool}" zfs.clone_copy true
  lxc copy rebase-src clone-dst

  # The destination origin should be an "@copy-..." snapshot of the source.
  zfs get -H -o value origin "${storage_pool}/containers/clone-dst" | grep -F "${storage_pool}/containers/rebase-src@copy-"

  # Enable rebase mode on the pool
  lxc storage set "${storage_pool}" zfs.clone_copy rebase

  # Copy the cloned instance after enabling rebase mode
  lxc copy clone-dst rebase-dst

  # Read origin property
  dst_origin="$(zfs get -H -o value origin "${storage_pool}/containers/rebase-dst")"

  # The destination should have the same origin as the original source
  [ "${dst_origin}" = "${src_origin}" ]

  # Copy the src instance with rebase mode enabled
  lxc delete clone-dst rebase-dst
  lxc copy rebase-src rebase-dst

  # Read origin property
  dst_origin="$(zfs get -H -o value origin "${storage_pool}/containers/rebase-dst")"

  # The destination should have the same origin as the source
  [ "${dst_origin}" = "${src_origin}" ]

  # With snapshot
  lxc delete rebase-dst
  lxc snapshot rebase-src
  lxc copy rebase-src rebase-dst
  dst_origin="$(zfs get -H -o value origin "${storage_pool}/containers/rebase-dst")"

  # The destination should have the same origin as the source
  [ "${dst_origin}" = "${src_origin}" ]

  # Refresh with snapshots
  lxc snapshot rebase-src
  lxc copy rebase-src rebase-dst --refresh
  dst_origin="$(zfs get -H -o value origin "${storage_pool}/containers/rebase-dst")"

  # The destination should have the same origin as the source
  [ "${dst_origin}" = "${src_origin}" ]

  # Source snapshot copy
  lxc delete rebase-dst
  lxc copy rebase-src/snap0 rebase-dst
  dst_origin="$(zfs get -H -o value origin "${storage_pool}/containers/rebase-dst")"

  # The destination should have the same origin as the source
  [ "${dst_origin}" = "${src_origin}" ]

  # Cleanup
  lxc delete rebase-src rebase-dst

  # Unset the pool option
  lxc storage unset "${storage_pool}" zfs.clone_copy
}

do_storage_driver_zfs() {
  local filesystem="${1}"

  # Import image into default storage pool.
  ensure_import_testimage

  fingerprint=$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')

  # Create non-block container
  lxc init testimage c1

  # Check created container and image volumes
  zfs list lxdtest-"$(basename "${LXD_DIR}")/containers/c1"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}@readonly"
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c1")" = "filesystem" ]
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}")" = "filesystem" ]

  # Turn on block mode
  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode true

  # Set block filesystem
  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.block.filesystem "${filesystem}"

  # Create container in block mode and check online grow.
  lxc launch testimage c2
  lxc config device override c2 root size=11GiB

  # Check created zfs volumes
  zfs list lxdtest-"$(basename "${LXD_DIR}")/containers/c2"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}_${filesystem}"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}_${filesystem}@readonly"
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c2")" = "volume" ]

  # Create container in block mode with smaller size override.
  lxc init testimage c3 -d root,size=1GiB
  lxc delete c3

  # Delete image volume
  lxc storage volume rm lxdtest-"$(basename "${LXD_DIR}")" image/"${fingerprint}"

  zfs list lxdtest-"$(basename "${LXD_DIR}")/deleted/images/${fingerprint}_${filesystem}"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/deleted/images/${fingerprint}_${filesystem}@readonly"

  lxc storage unset lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode

  # Create non-block mode instance
  lxc launch testimage c6
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}"
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c6")" = "filesystem" ]

  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode true

  # Create block mode instance
  lxc launch testimage c7

  # Check created zfs volumes
  zfs list lxdtest-"$(basename "${LXD_DIR}")/containers/c7"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}_${filesystem}"
  zfs list lxdtest-"$(basename "${LXD_DIR}")/images/${fingerprint}_${filesystem}@readonly"
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c7")" = "volume" ]

  lxc stop -f c2

  # Try renaming instance
  lxc rename c2 c3

  # Create snapshot
  lxc snapshot c3 snap0
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c3@snapshot-snap0")" = "snapshot" ]

  # This should create c11 as a dataset, and c21 as a zvol
  lxc copy c1 c11
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c11")" = "filesystem" ]

  lxc copy c3 c21
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c21")" = "volume" ]
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c21@snapshot-snap0")" = "snapshot" ]

  # Create storage volumes
  lxc storage volume create lxdtest-"$(basename "${LXD_DIR}")" vol1
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/custom/default_vol1")" = "volume" ]

  lxc storage volume create lxdtest-"$(basename "${LXD_DIR}")" vol2 zfs.block_mode=false
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/custom/default_vol2")" = "filesystem" ]

  lxc storage volume attach lxdtest-"$(basename "${LXD_DIR}")" vol1 c1 /mnt
  lxc storage volume attach lxdtest-"$(basename "${LXD_DIR}")" vol1 c3 /mnt
  lxc storage volume attach lxdtest-"$(basename "${LXD_DIR}")" vol1 c21 /mnt

  lxc start c1 c3 c21

  lxc exec c3 -- touch /mnt/foo
  lxc exec c21 -- ls /mnt/foo
  lxc exec c1 -- ls /mnt/foo

  lxc storage volume detach lxdtest-"$(basename "${LXD_DIR}")" vol1 c1
  lxc storage volume detach lxdtest-"$(basename "${LXD_DIR}")" vol1 c3
  lxc storage volume detach lxdtest-"$(basename "${LXD_DIR}")" vol1 c21

  ! lxc exec c3 -- ls /mnt/foo || false
  ! lxc exec c21 -- ls /mnt/foo || false
  ! lxc exec c1 -- ls /mnt/foo || false

  # Backup and import
  lxc launch testimage c4
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c4")" = "volume" ]
  lxc exec c4 -- touch /root/foo
  lxc stop -f c4
  lxc snapshot c4 snap0
  lxc export c4 "${LXD_DIR}/c4.tar.gz"
  lxc rm -f c4

  lxc import "${LXD_DIR}/c4.tar.gz" c4
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c4")" = "volume" ]
  [ "$(zfs get -H -o value type lxdtest-"$(basename "${LXD_DIR}")/containers/c4@snapshot-snap0")" = "snapshot" ]
  lxc start c4
  lxc exec c4 -- test -f /root/foo

  # Snapshot and restore
  lxc snapshot c4 snap1
  lxc exec c4 -- touch /root/bar
  lxc stop -f c4
  lxc restore c4 snap1
  lxc start c4
  lxc exec c4 -- test -f /root/foo
  ! lxc exec c4 -- test -f /root/bar || false

  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.size=1GiB
  lxc launch testimage c5
  lxc storage unset lxdtest-"$(basename "${LXD_DIR}")" volume.size

  # Test snapshot restore behavior with dependent clones
  # Enable remove_snapshots
  lxc storage set lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.remove_snapshots true

  # Create container with multiple snapshots
  lxc launch testimage c8
  lxc snapshot c8 snap0
  lxc exec c8 -- touch /root/file1
  lxc snapshot c8 snap1
  lxc exec c8 -- touch /root/file2
  lxc snapshot c8 snap2

  # Clone from the middle snapshot (this creates a dependency)
  lxc copy c8/snap1 c9

  # Store snapshot names before restore attempt
  snap_list_before=$(lxc info c8 | awk '/^\s+snap/ {print $2}')

  # Try to restore c8 to snap0 (should fail due to dependent clone c9 on snap1)
  # This tests that snapshots are NOT removed from LXD records on failure
  ! lxc restore c8 snap0 2>&1 | grep "cannot be restored due to snapshot.*having.*dependent clone" || false

  # Verify that snapshots are still visible in LXD after failed restore
  snap_list_after=$(lxc info c8 | awk '/^\s+snap/ {print $2}')
  [ "$snap_list_before" = "$snap_list_after" ]

  # Also verify that the ZFS snapshots still exist
  for snap in snap0 snap1 snap2; do
    zfs list -H -o name "lxdtest-$(basename "${LXD_DIR}")/containers/c8@snapshot-${snap}" 2>&1
  done

  # Delete the dependent clone to allow restoration
  lxc delete c9

  # Now restore should work since dependency is gone
  lxc restore c8 snap0

  # Verify c8 has no files after restore to snap0
  ! lxc exec c8 -- test -f /root/file1 || false
  ! lxc exec c8 -- test -f /root/file2 || false

  # Clean up
  lxc delete -f c8
  lxc storage unset lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.remove_snapshots

  # Clean up
  lxc delete -f c1 c3 c11 c21 c4 c5 c6 c7
  lxc storage volume rm lxdtest-"$(basename "${LXD_DIR}")" vol1
  lxc storage volume rm lxdtest-"$(basename "${LXD_DIR}")" vol2

  # Turn off block mode
  lxc storage unset lxdtest-"$(basename "${LXD_DIR}")" volume.zfs.block_mode

  # Regular (no block mode) storage pool shouldn't be allowed to set block.*.
  ! lxc storage set lxdtest-"$(basename "${LXD_DIR}")" block.filesystem=ext4 || false
  ! lxc storage set lxdtest-"$(basename "${LXD_DIR}")" block.mount_options=rw || false
}

do_recursive_copy_snapshot_cleanup() {
  echo "Test recursive copy snapshot cleanup."
  local storage_pool
  storage_pool="lxdtest-$(basename "${LXD_DIR}")"

  echo "Create the first container."
  lxc init --empty t1

  echo "Make two copies."
  lxc copy t1 t2
  lxc copy t1 t3

  echo "Verify two copy snapshots exist."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/t1" | grep -cF "@copy-")" -eq 2 ]

  echo "Delete t3, should delete one copy snapshot."
  lxc delete t3

  echo "Verify one copy snapshot remains."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/t1" | grep -cF "@copy-")" -eq 1 ]

  echo "Delete t2, should delete the remaining copy snapshot."
  lxc delete t2

  echo "Verify no snapshots remain, should output \"no datasets available\"."
  [ "$(zfs list -t snapshot "${storage_pool}/containers/t1" 2>&1)" = "no datasets available" ]

  echo "Create two new copies."
  lxc copy t1 t4
  lxc copy t1 t5

  echo "Verify two new copy snapshots exist."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/t1" | grep -cF "@copy-")" -eq 2 ]

  echo "Delete the original container t1, should move to deleted pool with snapshots."
  lxc delete t1

  echo "Verify container moved to deleted pool with both copy snapshots."
  [ "$(zfs list -rt snapshot "${storage_pool}/deleted/containers" | grep -cF "@copy-")" -eq 2 ]

  echo "Delete t5, should delete its snapshot from deleted container."
  lxc delete t5

  echo "Verify one snapshot remains in the deleted container."
  [ "$(zfs list -rt snapshot "${storage_pool}/deleted/containers" | grep -cF "@copy-")" -eq 1 ]

  echo "Delete t4, should delete remaining snapshot, leaving no snapshots."
  lxc delete t4

  echo "Verify no snapshots remain."
  [ "$(zfs list -rt snapshot "${storage_pool}/deleted/containers" 2>&1)" = "no datasets available" ]

  echo "Test chain copy snapshot cleanup."

  echo "Create base container."
  lxc init --empty base

  echo "Create chain of copies."
  lxc copy base chain1
  lxc copy chain1 chain2
  lxc copy chain2 chain3

  echo "Verify base container has one copy snapshot."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/base" | grep -cF "@copy-")" -eq 1 ]

  echo "Verify chain1 has one copy snapshot."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/chain1" | grep -cF "@copy-")" -eq 1 ]

  echo "Verify chain2 has one copy snapshot."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/chain2" | grep -cF "@copy-")" -eq 1 ]

  echo "Verify chain3 has no copy snapshots."
  [ "$(zfs list -t snapshot -H -o name "${storage_pool}/containers/chain3" | grep -cF "@copy-")" -eq 0 ]

  echo "Delete base, chain1, and chain2 containers."
  lxc delete base chain1 chain2

  echo "Verify three copy snapshots exist in deleted pool."
  [ "$(zfs list -rt snapshot "${storage_pool}/deleted/containers" | grep -cF "@copy-")" -eq 3 ]

  echo "Delete the remaining chain3 container."
  lxc delete chain3

  echo "Verify no snapshots remain in deleted pool."
  [ "$(zfs list -rt snapshot "${storage_pool}/deleted/containers" 2>&1)" = "no datasets available" ]
}

do_zfs_bucket_dataset_cleanup() {
  local storage_pool
  storage_pool="lxdtest-$(basename "${LXD_DIR}")"

  sub_test "Verify startup patch removes legacy bucket datasets"

  lxc storage create "${storage_pool}-buckets-patch-test" zfs

  local zfs_pool
  zfs_pool="$(lxc storage get "${storage_pool}-buckets-patch-test" zfs.pool_name)"

  # Inject the orphaned datasets again to simulate an existing pool that predates the patch that removes them on startup.
  zfs create "${zfs_pool}/buckets"
  zfs create "${zfs_pool}/deleted/buckets"

  # Restart LXD to trigger the storage_zfs_remove_local_bucket_datasets patch.
  # The patch is idempotent but won't re-run on subsequent starts; the datasets
  # were injected directly bypassing LXD, so clear the patch record from the
  # local DB to force re-execution on the next startup.
  lxd sql local "DELETE FROM patches WHERE name = 'storage_zfs_remove_local_bucket_datasets'"
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  # Both datasets must be gone after LXD applies the startup patch.
  if zfs list -H -o name "${zfs_pool}/buckets" > /dev/null 2>&1; then
    echo "ERROR: ${zfs_pool}/buckets still exists after startup patch, aborting" >&2
    exit 1
  fi

  if zfs list -H -o name "${zfs_pool}/deleted/buckets" > /dev/null 2>&1; then
    echo "ERROR: ${zfs_pool}/deleted/buckets still exists after startup patch, aborting" >&2
    exit 1
  fi

  lxc storage delete "${storage_pool}-buckets-patch-test"
}

do_zfs_image_variants() {
  sub_test "ZFS image variants: test different block modes and filesystems."
  local storage_pool fingerprint

  storage_pool="lxdtest-$(basename "${LXD_DIR}")-variant"

  # Import image and get fingerprint.
  ensure_import_testimage
  fingerprint=$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')

  # Create test storage pool (dataset mode).
  lxc storage create "${storage_pool}" zfs volume.zfs.block_mode=false

  # Create c1 with pool defaults (dataset mode).
  lxc init testimage c1 -s "${storage_pool}"

  # Change pool to block mode with ext4 and create c2.
  lxc storage set "${storage_pool}" volume.zfs.block_mode=true volume.block.filesystem=ext4
  lxc init testimage c2 -s "${storage_pool}"

  # Verify both base and ext4 variant exist.
  [ "$(zfs get -H -o value type "${storage_pool}/images/${fingerprint}")" = "filesystem" ]
  [ "$(zfs get -H -o value type "${storage_pool}/images/${fingerprint}_ext4")" = "volume" ]

  # Create c3 with initial.* override for btrfs.
  lxc init testimage c3 -s "${storage_pool}" -d root,initial.zfs.block_mode=true -d root,initial.block.filesystem=btrfs

  # Verify all three variants exist (base, ext4, btrfs).
  [ "$(zfs get -H -o value type "${storage_pool}/images/${fingerprint}")" = "filesystem" ]
  [ "$(zfs get -H -o value type "${storage_pool}/images/${fingerprint}_ext4")" = "volume" ]
  [ "$(zfs get -H -o value type "${storage_pool}/images/${fingerprint}_btrfs")" = "volume" ]

  # Change pool back to dataset mode and create c4.
  lxc storage set "${storage_pool}" volume.zfs.block_mode=false
  lxc init testimage c4 -s "${storage_pool}"

  # Verify all variants still exist.
  zfs list "${storage_pool}/images/${fingerprint}"
  zfs list "${storage_pool}/images/${fingerprint}_ext4"
  zfs list "${storage_pool}/images/${fingerprint}_btrfs"

  # Delete c4, base image should remain (c1 still using it).
  lxc delete c4

  # Verify all variants remain since c1, c2, c3 are depending on them.
  zfs list "${storage_pool}/images/${fingerprint}"
  zfs list "${storage_pool}/images/${fingerprint}_ext4"
  zfs list "${storage_pool}/images/${fingerprint}_btrfs"

  # Delete c2, ext4 variant should be removed (no clones, doesn't match pool config).
  lxc delete c2

  # Verify ext4 variant is deleted but base and btrfs remain.
  zfs list "${storage_pool}/images/${fingerprint}"
  zfs list "${storage_pool}/images/${fingerprint}_btrfs"
  ! zfs list "${storage_pool}/images/${fingerprint}_ext4" || false

  # Change pool to btrfs block mode and delete c3.
  lxc storage set "${storage_pool}" volume.zfs.block_mode=true volume.block.filesystem=btrfs
  lxc delete c3

  # Verify btrfs variant is kept (matches pool config) and base remains.
  zfs list "${storage_pool}/images/${fingerprint}"
  zfs list "${storage_pool}/images/${fingerprint}_btrfs"

  # Delete c1, dataset variant should be removed (no clones, doesn't match pool config).
  lxc delete c1

  # Verify dataset variant is deleted and btrfs variant remains (matches pool config).
  ! zfs list "${storage_pool}/images/${fingerprint}" || false
  zfs list "${storage_pool}/images/${fingerprint}_btrfs"

  # Change pool config to dataset mode (no longer matches btrfs variant).
  lxc storage set "${storage_pool}" volume.zfs.block_mode=false

  # Verify btrfs variant is deleted (doesn't match pool config, has no clones).
  ! zfs list "${storage_pool}/images/${fingerprint}_btrfs" || false

  # Create c5 with current pool config (dataset mode).
  lxc init testimage c5 -s "${storage_pool}"

  # Delete the image while c5 is using it.
  ! zfs list "${storage_pool}/deleted/images/${fingerprint}" || false
  lxc image delete "${fingerprint}"

  # Verify base moved to deleted path since c5 is using it.
  ! zfs list "${storage_pool}/images/${fingerprint}" || false
  zfs list "${storage_pool}/deleted/images/${fingerprint}"

  # Delete c5 to cleanup deleted image.
  lxc delete c5

  # Verify deleted image is removed.
  ! zfs list "${storage_pool}/deleted/images/${fingerprint}" || false

  # Cleanup test storage pool.
  lxc storage delete "${storage_pool}"
}

do_zfs_image_variant_blocksize() {
  sub_test "ZFS image variants: instance vs pool zfs.blocksize handling."
  local storage_pool fingerprint variant_dataset deleted_dataset

  storage_pool="lxdtest-$(basename "${LXD_DIR}")-blocksize"

  ensure_import_testimage
  fingerprint=$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')

  # Pool with block_mode=true, ext4, blocksize=8K. First instance materialises the variant.
  lxc storage create "${storage_pool}" zfs volume.zfs.block_mode=true volume.block.filesystem=ext4 volume.zfs.blocksize=8KiB

  lxc init testimage c1 -s "${storage_pool}"

  variant_dataset="${storage_pool}/images/${fingerprint}_ext4"
  deleted_dataset="${storage_pool}/deleted/images/${fingerprint}_ext4"

  # Pool variant materialised at 8K.
  [ "$(zfs get -H -o value volblocksize "${variant_dataset}")" = "8K" ]

  # An instance requesting a per-instance blocksize different from the pool's must get
  # its own dataset at that size; the shared variant must not be mutated and no
  # soft-deleted entry should be produced.
  lxc init testimage c2 -s "${storage_pool}" -d root,initial.zfs.blocksize=16KiB

  [ "$(zfs get -H -o value volblocksize "${variant_dataset}")" = "8K" ]
  [ "$(zfs get -H -o value volblocksize "${storage_pool}/containers/c2")" = "16K" ]
  ! zfs list "${deleted_dataset}" || false

  # When the pool blocksize changes and a new instance is created, the old variant
  # has live clones so it cannot be deleted; it is soft-deleted to the deterministic
  # /deleted slot and a fresh variant at the new blocksize takes the active slot.
  lxc storage set "${storage_pool}" volume.zfs.blocksize=16KiB
  lxc init testimage c3 -s "${storage_pool}"

  [ "$(zfs get -H -o value volblocksize "${variant_dataset}")" = "16K" ]
  [ "$(zfs get -H -o value volblocksize "${deleted_dataset}")" = "8K" ]

  # When the pool blocksize reverts, the matching soft-deleted variant is swapped back
  # into the active slot. The currently-active variant is soft-deleted; because the
  # deterministic /deleted slot is already occupied it is placed in a tombstone slot
  # first, then moved to the deterministic slot once that slot is freed by the restore.
  lxc storage set "${storage_pool}" volume.zfs.blocksize=8KiB
  lxc init testimage c4 -s "${storage_pool}"

  [ "$(zfs get -H -o value volblocksize "${variant_dataset}")" = "8K" ]
  [ "$(zfs get -H -o value volblocksize "${deleted_dataset}")" = "16K" ]

  # No tombstones should exist after the swap completes.
  [ "$(zfs_image_variant_tombstone_count "${storage_pool}" "${fingerprint}_ext4")" = "0" ]

  # Cleanup.
  lxc delete c1 c2 c3 c4
  lxc image delete "${fingerprint}"
  lxc storage delete "${storage_pool}"
}

# zfs_image_variant_tombstone_count prints the number of UUID-suffixed tombstones for the
# given variant basename (e.g. <fp>_ext4 or <fp>.block) under <pool>/deleted/images.
# Tombstones are produced by deleteVolume only when the deterministic /deleted slot is
# already occupied at soft-delete time.
zfs_image_variant_tombstone_count() {
  local pool="$1"
  local basename="$2"
  local parent="${pool}/deleted/images"
  local out

  if ! out=$(zfs list -H -o name "${parent}" 2>&1); then
    echo 0
    return
  fi

  out=$(zfs list -H -o name -t volume -d 1 "${parent}")
  echo "${out}" | awk -v stem="${basename}" '$0 ~ "/" stem "-[0-9a-f-]{36}$" { c++ } END { print c+0 }'
}

# zfs_assert_encrypted checks that a dataset is encrypted under the given encryption root and that its key is loaded.
zfs_assert_encrypted() {
  local dataset="${1}"
  local root="${2}"

  [ "$(zfs get -H -o value encryptionroot "${dataset}")" = "${root}" ]
  [ "$(zfs get -H -o value keystatus "${dataset}")" = "available" ]
}

do_zfs_encrypted_pools() {
  if ! zpool upgrade -v | grep -qwF encryption; then
    echo "==> SKIP: Skipping ZFS encryption tests as installed version doesn't support it"
    return
  fi

  ensure_import_testimage

  local plain enc enc2 dir
  plain="lxdtest-$(basename "${LXD_DIR}")"
  enc="${plain}-enc"
  enc2="${plain}-enc2"
  dir="${TEST_DIR}/zfs-encrypted"
  mkdir "${dir}"

  # Create two encrypted pools with different keys, loading each key from stdin, and let LXD adopt them.
  for pool in "${enc}" "${enc2}"; do
    truncate -s 1G "${dir}/${pool}.img"
    head -c 32 /dev/urandom > "${dir}/${pool}.key"
    zpool create -m none -O compression=on -O encryption=aes-256-gcm -O keyformat=raw -O keylocation=prompt "${pool}" "${dir}/${pool}.img" < "${dir}/${pool}.key"
    lxc storage create "${pool}" zfs source="${pool}"
    zfs_assert_encrypted "${pool}/containers" "${pool}"
  done

  sub_test "Verify copies with snapshots within an encrypted pool inherit its encryption"
  lxc init testimage c1 -s "${enc}"
  lxc snapshot c1 snap0
  lxc snapshot c1 snap1
  lxc copy c1 c2 -s "${enc}"
  zfs_assert_encrypted "${enc}/containers/c2" "${enc}"
  [ "$(lxc query /1.0/instances/c2/snapshots | jq length)" = "2" ]
  zfs list -H -o name "${enc}/containers/c2@snapshot-snap0"
  lxc start c2
  lxc stop -f c2

  # Refresh within the pool.
  lxc snapshot c1 snap2
  lxc copy c1 c2 --refresh
  zfs_assert_encrypted "${enc}/containers/c2" "${enc}"
  [ "$(lxc query /1.0/instances/c2/snapshots | jq length)" = "3" ]

  sub_test "Verify copies and refreshes between encrypted pools use the target pool's key"
  lxc copy c1 c3 -s "${enc2}"
  zfs_assert_encrypted "${enc2}/containers/c3" "${enc2}"
  zfs_assert_encrypted "${enc2}/containers/c3@snapshot-snap0" "${enc2}"
  lxc snapshot c1 snap3
  lxc copy c1 c3 -s "${enc2}" --refresh
  zfs_assert_encrypted "${enc2}/containers/c3" "${enc2}"
  [ "$(lxc query /1.0/instances/c3/snapshots | jq length)" = "4" ]
  lxc start c3
  lxc stop -f c3

  sub_test "Verify nested datasets copied into an encrypted pool are encrypted"
  # Use a custom volume, as an instance created from an image is a clone, and a replicated stream of a
  # clone cannot be received into another pool whether or not either pool is encrypted.
  lxc storage volume create "${plain}" vol1
  zfs create "${plain}/custom/default_vol1/nested"
  lxc storage volume copy "${plain}/vol1" "${enc}/vol2"
  zfs_assert_encrypted "${enc}/custom/default_vol2" "${enc}"
  zfs_assert_encrypted "${enc}/custom/default_vol2/nested" "${enc}"

  sub_test "Verify nested datasets cannot be sent from an encrypted pool"
  zfs create "${enc}/containers/c1/nested"
  ! lxc copy c1 c6 -s "${plain}" || false
  zfs destroy "${enc}/containers/c1/nested"

  sub_test "Verify a pool waits for its encryption key on startup"
  shutdown_lxd "${LXD_DIR}"

  # Import the pool again so that its key is unloaded, whether or not LXD exported it.
  zpool export "${enc}" || true
  zpool list "${enc2}" > /dev/null || zpool import -d "${dir}" "${enc2}"
  zpool import -d "${dir}" "${enc}"
  [ "$(zfs get -H -o value keystatus "${enc}")" = "unavailable" ]
  if [ "$(zfs get -H -o value keystatus "${enc2}")" = "unavailable" ]; then
    zfs load-key -L prompt "${enc2}" < "${dir}/${enc2}.key"
  fi

  respawn_lxd "${LXD_DIR}" true
  lxc warning list --format json | jq --exit-status '[.[] | select(.type == "Storage pool unavailable" and .status != "resolved" and (.last_message | contains("Encryption key not loaded")))] | length == 1'
  ! lxc start c2 || false

  zfs load-key -L prompt "${enc}" < "${dir}/${enc}.key"
  for _ in $(seq 90); do
    if lxc start c2; then
      break
    fi

    sleep 1
  done

  [ "$(lxc list -f csv -c s c2)" = "RUNNING" ]
  lxc stop -f c2

  # Clean up.
  lxc delete c1 c2 c3
  zfs destroy "${plain}/custom/default_vol1/nested"
  lxc storage volume delete "${plain}" vol1
  lxc storage volume delete "${enc}" vol2
  lxc storage delete "${enc}"
  lxc storage delete "${enc2}"
  rm -rf "${dir}"
}
