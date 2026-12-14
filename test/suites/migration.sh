test_migration() {
  # setup a second LXD
  local LXD2_DIR LXD2_ADDR lxd_backend
  # shellcheck disable=2153
  lxd_backend=$(storage_backend "$LXD_DIR")

  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD2_DIR}"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(cat "${LXD2_DIR}/lxd.addr")

  # workaround for kernel/criu
  umount /sys/kernel/debug >/dev/null 2>&1 || true

  # shellcheck disable=2153
  lxc_remote remote add l1 "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote add l2 "${LXD2_ADDR}" --accept-certificate --password foo

  migration "$LXD2_DIR"

  # This should only run on lvm and when the backend is not random. Otherwise
  # we might perform existence checks for files or dirs that won't be available
  # since the logical volume is not mounted when the container is not running.
  # shellcheck disable=2153
  if [ "${LXD_BACKEND}" = "lvm" ]; then
    # Test that non-thinpool lvm backends work fine with migration.

    local storage_pool1 storage_pool2
    # shellcheck disable=2153
    storage_pool1="lxdtest-$(basename "${LXD_DIR}")-non-thinpool-lvm-migration"
    storage_pool2="lxdtest-$(basename "${LXD2_DIR}")-non-thinpool-lvm-migration"
    lxc_remote storage create l1:"$storage_pool1" lvm lvm.use_thinpool=false volume.size=25MB
    lxc_remote profile device set l1:default root pool "$storage_pool1"

    lxc_remote storage create l2:"$storage_pool2" lvm lvm.use_thinpool=false volume.size=25MB
    lxc_remote profile device set l2:default root pool "$storage_pool2"

    migration "$LXD2_DIR"

    lxc_remote profile device set l1:default root pool "lxdtest-$(basename "${LXD_DIR}")"
    lxc_remote profile device set l2:default root pool "lxdtest-$(basename "${LXD2_DIR}")"

    lxc_remote storage delete l1:"$storage_pool1"
    lxc_remote storage delete l2:"$storage_pool2"
  fi

  lxc_remote remote remove l1
  lxc_remote remote remove l2
  kill_lxd "$LXD2_DIR"
}

test_migration_rsync_refresh() {
  local srcRoot dstRoot out
  ensure_import_testimage
  lxc storage create rsync-source dir
  lxc storage create rsync-target dir
  lxc init testimage rsync-source -s rsync-source
  lxc init testimage rsync-target -s rsync-target
  srcRoot="${LXD_DIR}/storage-pools/rsync-source/containers/rsync-source"
  dstRoot="${LXD_DIR}/storage-pools/rsync-target/containers/rsync-target"

  echo before > "${dstRoot}/rootfs/marker"
  echo from-snapshot > "${srcRoot}/rootfs/marker"
  lxc snapshot rsync-source first
  echo after > "${srcRoot}/rootfs/marker"

  # The snapshot transfers successfully before the main volume fails validation.
  mv "${srcRoot}/metadata.yaml" "${TEST_DIR}/rsync-metadata.yaml"
  mkdir "${srcRoot}/metadata.yaml"
  if out="$(lxc copy rsync-source rsync-target --refresh -s rsync-target 2>&1)"; then
    echo "Refresh with invalid image metadata succeeded" >&2
    return 1
  fi

  echo "${out}" | grep -F 'Metadata file "metadata.yaml" is not a regular file'
  [ "$(cat "${dstRoot}/rootfs/marker")" = before ]
  [ -f "${dstRoot}/metadata.yaml" ]
  [ ! -e "${LXD_DIR}/storage-pools/rsync-target/containers-snapshots/rsync-target" ]

  rmdir "${srcRoot}/metadata.yaml"
  mv "${TEST_DIR}/rsync-metadata.yaml" "${srcRoot}/metadata.yaml"

  # Disallowed entries elsewhere in the metadata area must also trigger rollback before the recovery snapshot is removed.
  mkdir -p "${dstRoot}/templates" "${srcRoot}/templates"
  echo before-tpl > "${dstRoot}/templates/keep.tpl"
  ln -s /etc/shadow "${srcRoot}/templates/evil.tpl"
  if out="$(lxc copy rsync-source rsync-target --refresh -s rsync-target 2>&1)"; then
    echo "Refresh with disallowed instance metadata succeeded" >&2
    return 1
  fi

  echo "${out}" | grep -F 'Instance metadata contained disallowed entries'
  [ "$(cat "${dstRoot}/rootfs/marker")" = before ]
  [ "$(cat "${dstRoot}/templates/keep.tpl")" = before-tpl ]
  [ ! -L "${dstRoot}/templates/evil.tpl" ]
  [ ! -e "${LXD_DIR}/storage-pools/rsync-target/containers-snapshots/rsync-target" ]

  rm "${srcRoot}/templates/evil.tpl"
  lxc copy rsync-source rsync-target --refresh -s rsync-target
  [ "$(cat "${dstRoot}/rootfs/marker")" = after ]
  [ "$(cat "${LXD_DIR}/storage-pools/rsync-target/containers-snapshots/rsync-target/first/rootfs/marker")" = from-snapshot ]

  lxc delete rsync-source rsync-target
  lxc storage delete rsync-source
  lxc storage delete rsync-target
}

migration() {
  local lxd2_dir lxd_backend lxd2_backend
  lxd2_dir="$1"
  lxd_backend=$(storage_backend "$LXD_DIR")
  lxd2_backend=$(storage_backend "$lxd2_dir")

  # XXX: optimized migration fails with: `ERROR: cannot find parent subvolume`
  # due to missing https://github.com/canonical/lxd/commit/94180308e133e9637ec6e24a8b760207622dd412
  if [ "${lxd_backend}" = "btrfs" ] && [ "${lxd2_backend}" = "btrfs" ]; then
    return
  fi

  ensure_import_testimage

  lxc_remote init testimage nonlive
  # test moving snapshots
  lxc_remote config set l1:nonlive user.tester foo
  lxc_remote snapshot l1:nonlive
  lxc_remote config unset l1:nonlive user.tester
  lxc_remote move l1:nonlive l2:
  lxc_remote config show l2:nonlive/snap0 | grep user.tester | grep foo

  # This line exists so that the container's storage volume is mounted when we
  # perform existence check for various files.
  lxc_remote start l2:nonlive
  # FIXME: make this backend agnostic
  if [ "$lxd2_backend" != "lvm" ] && [ "$lxd2_backend" != "zfs" ] && [ "$lxd2_backend" != "ceph" ]; then
    [ -d "${lxd2_dir}/containers/nonlive/rootfs" ]
  fi
  lxc_remote stop l2:nonlive --force

  [ ! -d "${LXD_DIR}/containers/nonlive" ]
  # FIXME: make this backend agnostic
  if [ "$lxd2_backend" = "dir" ]; then
    [ -d "${lxd2_dir}/snapshots/nonlive/snap0/rootfs/bin" ]
  fi

  lxc_remote copy l2:nonlive l1:nonlive2 --mode=push
  # This line exists so that the container's storage volume is mounted when we
  # perform existence check for various files.
  lxc_remote start l2:nonlive
  [ -d "${LXD_DIR}/containers/nonlive2" ]
  # FIXME: make this backend agnostic
  if [ "$lxd2_backend" != "lvm" ] && [ "$lxd2_backend" != "zfs" ] && [ "$lxd2_backend" != "ceph" ]; then
    [ -d "${lxd2_dir}/containers/nonlive/rootfs/bin" ]
  fi

  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ -d "${LXD_DIR}/snapshots/nonlive2/snap0/rootfs/bin" ]
  fi

  lxc_remote copy l1:nonlive2/snap0 l2:nonlive3 --mode=relay
  # FIXME: make this backend agnostic
  if [ "$lxd2_backend" != "lvm" ] && [ "$lxd2_backend" != "zfs" ] && [ "$lxd2_backend" != "ceph" ]; then
    [ -d "${lxd2_dir}/containers/nonlive3/rootfs/bin" ]
  fi
  lxc_remote delete l2:nonlive3 --force

  lxc_remote stop l2:nonlive --force
  lxc_remote copy l2:nonlive l2:nonlive2 --mode=push
  # should have the same base image tag
  [ "$(lxc_remote config get l2:nonlive volatile.base_image)" = "$(lxc_remote config get l2:nonlive2 volatile.base_image)" ]
  # check that nonlive2 has a new addr in volatile
  [ "$(lxc_remote config get l2:nonlive volatile.eth0.hwaddr)" != "$(lxc_remote config get l2:nonlive2 volatile.eth0.hwaddr)" ]

  lxc_remote config unset l2:nonlive volatile.base_image
  lxc_remote copy l2:nonlive l1:nobase
  lxc_remote delete l1:nobase

  lxc_remote start l1:nonlive2
  lxc_remote list l1: | grep RUNNING | grep nonlive2
  lxc_remote delete l1:nonlive2 l2:nonlive2 --force

  lxc_remote launch testimage cccp
  lxc_remote copy l1:cccp l2:udssr --stateless
  lxc_remote delete l2:udssr --force
  lxc_remote copy l1:cccp l2:udssr --stateless --mode=push
  lxc_remote delete l2:udssr --force
  lxc_remote copy l1:cccp l2:udssr --stateless --mode=relay
  lxc_remote delete l2:udssr --force

  lxc_remote move l1:cccp l2:udssr --stateless
  lxc_remote delete l2:udssr --force
  lxc_remote launch testimage cccp
  lxc_remote move l1:cccp l2:udssr --stateless --mode=push
  lxc_remote delete l2:udssr --force
  lxc_remote launch testimage cccp
  lxc_remote move l1:cccp l2:udssr --stateless --mode=relay
  lxc_remote delete l2:udssr --force

  lxc_remote start l2:nonlive
  lxc_remote list l2: | grep RUNNING | grep nonlive
  lxc_remote delete l2:nonlive --force

  # Test container only copies
  lxc init testimage cccp
  echo "before" | lxc file push - cccp/blah
  lxc snapshot cccp
  lxc snapshot cccp
  echo "after" | lxc file push - cccp/blah

  # Local container only copy.
  lxc copy cccp udssr --instance-only
  [ "$(lxc info udssr | grep -c snap)" -eq 0 ]
  [ "$(lxc file pull udssr/blah -)" = "after" ]
  lxc delete udssr

  # Local container with snapshots copy.
  lxc copy cccp udssr
  [ "$(lxc info udssr | grep -c snap)" -eq 2 ]
  [ "$(lxc file pull udssr/blah -)" = "after" ]
  lxc delete udssr

  # Remote container only copy.
  lxc_remote copy l1:cccp l2:udssr --instance-only
  [ "$(lxc_remote info l2:udssr | grep -c snap)" -eq 0 ]
  [ "$(lxc_remote file pull l2:udssr/blah -)" = "after" ]
  lxc_remote delete l2:udssr

  # Remote container with snapshots copy.
  lxc_remote copy l1:cccp l2:udssr
  [ "$(lxc_remote info l2:udssr | grep -c snap)" -eq 2 ]
  [ "$(lxc_remote file pull l2:udssr/blah -)" = "after" ]
  lxc_remote delete l2:udssr

  # Remote container only move.
  lxc_remote move l1:cccp l2:udssr --instance-only --mode=relay
  ! lxc_remote info l1:cccp || false
  [ "$(lxc_remote info l2:udssr | grep -c snap)" -eq 0 ]
  lxc_remote delete l2:udssr

  lxc_remote init testimage l1:cccp
  lxc_remote snapshot l1:cccp
  lxc_remote snapshot l1:cccp

  # Remote container with snapshots move.
  lxc_remote move l1:cccp l2:udssr --mode=push
  ! lxc_remote info l1:cccp || false
  [ "$(lxc_remote info l2:udssr | grep -c snap)" -eq 2 ]
  lxc_remote delete l2:udssr

  # Test container only copies
  lxc init testimage cccp
  lxc snapshot cccp
  lxc snapshot cccp

  # Local container with snapshots move.
  lxc move cccp udssr --mode=pull
  ! lxc info cccp || false
  [ "$(lxc info udssr | grep -c snap)" -eq 2 ]
  lxc delete udssr

  if [ "$lxd_backend" = "zfs" ]; then
    # Test container only copies when zfs.clone_copy is set to false.
    lxc storage set "lxdtest-$(basename "${LXD_DIR}")" zfs.clone_copy false
    lxc init testimage cccp
    lxc snapshot cccp
    lxc snapshot cccp

    # Test container only copies when zfs.clone_copy is set to false.
    lxc copy cccp udssr --instance-only
    [ "$(lxc info udssr | grep -c snap)" -eq 0 ]
    lxc delete udssr

    # Test container with snapshots copy when zfs.clone_copy is set to false.
    lxc copy cccp udssr
    [ "$(lxc info udssr | grep -c snap)" -eq 2 ]
    lxc delete cccp
    lxc delete udssr

    lxc storage unset "lxdtest-$(basename "${LXD_DIR}")" zfs.clone_copy
  fi

  lxc_remote init testimage l1:c1
  lxc_remote copy l1:c1 l2:c2
  lxc_remote copy l1:c1 l2:c2 --refresh

  lxc_remote start l1:c1 l2:c2

  # Make sure the testfile doesn't exist
  ! lxc file pull l1:c1 -- /root/testfile1 || false
  ! lxc file pull l2:c2 -- /root/testfile1 || false

  #lxc_remote start l1:c1 l2:c2

  # Containers may not be running when refreshing
  ! lxc_remote copy l1:c1 l2:c2 --refresh || false

  # Create test file in c1
  echo test | lxc_remote file push - l1:c1/root/testfile1

  lxc_remote stop -f l1:c1 l2:c2

  # Refresh the container and validate the contents
  lxc_remote copy l1:c1 l2:c2 --refresh
  lxc_remote start l2:c2
  lxc_remote file pull l2:c2/root/testfile1 .
  rm testfile1
  lxc_remote stop -f l2:c2

  # This will create snapshot c1/snap0 with test device and expiry date.
  lxc_remote config device add l1:c1 testsnapdev none
  lxc_remote config set l1:c1 snapshots.expiry '1d'
  lxc_remote snapshot l1:c1
  lxc_remote config device remove l1:c1 testsnapdev
  lxc_remote config device add l1:c1 testdev none

  # Remove the testfile from c1 and refresh again
  lxc_remote file delete l1:c1/root/testfile1
  lxc_remote copy l1:c1 l2:c2 --refresh --instance-only
  lxc_remote start l2:c2
  ! lxc_remote file pull l2:c2/root/testfile1 . || false
  lxc_remote stop -f l2:c2

  # Check whether snapshot c2/snap0 has been created with its config intact.
  ! lxc_remote config show l2:c2/snap0 || false
  lxc_remote copy l1:c1 l2:c2 --refresh
  lxc_remote ls l2:
  lxc_remote config show l2:c2/snap0
  ! lxc_remote config show l2:c2/snap0 | grep -q 'expires_at: 0001-01-01T00:00:00Z' || false
  lxc_remote config device get l2:c2 testdev type | grep -q 'none'
  lxc_remote restore l2:c2 snap0
  lxc_remote config device get l2:c2 testsnapdev type | grep -q 'none'

  # This will create snapshot c2/snap1
  lxc_remote snapshot l2:c2
  lxc_remote config show l2:c2/snap1

  # This should remove c2/snap1
  lxc_remote copy l1:c1 l2:c2 --refresh
  ! lxc_remote config show l2:c2/snap1 || false

  lxc_remote rm -f l1:c1 l2:c2

  remote_pool1="lxdtest-$(basename "${LXD_DIR}")"
  remote_pool2="lxdtest-$(basename "${lxd2_dir}")"

  lxc_remote storage volume create l1:"$remote_pool1" vol1
  lxc_remote storage volume create l1:"$remote_pool1" vol2
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol2

  # remote storage volume migration in "pull" mode
  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2"
  lxc_remote storage volume move l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol3"
  ! lxc_remote storage volume list l1:"$remote_pool1/vol1" || false
  lxc_remote storage volume copy l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol4" --volume-only
  lxc_remote storage volume copy l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol5"
  lxc_remote storage volume move l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol6"

  lxc_remote storage volume delete l2:"$remote_pool2" vol2
  lxc_remote storage volume delete l2:"$remote_pool2" vol3
  lxc_remote storage volume delete l2:"$remote_pool2" vol4
  lxc_remote storage volume delete l2:"$remote_pool2" vol5
  lxc_remote storage volume delete l2:"$remote_pool2" vol6

  # remote storage volume migration in "push" mode
  lxc_remote storage volume create l1:"$remote_pool1" vol1
  lxc_remote storage volume create l1:"$remote_pool1" vol2
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol2

  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2" --mode=push
  lxc_remote storage volume move l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol3" --mode=push
  ! lxc_remote storage volume list l1:"$remote_pool1/vol1" || false
  lxc_remote storage volume copy l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol4" --volume-only --mode=push
  lxc_remote storage volume copy l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol5" --mode=push
  lxc_remote storage volume move l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol6" --mode=push

  lxc_remote storage volume delete l2:"$remote_pool2" vol2
  lxc_remote storage volume delete l2:"$remote_pool2" vol3
  lxc_remote storage volume delete l2:"$remote_pool2" vol4
  lxc_remote storage volume delete l2:"$remote_pool2" vol5
  lxc_remote storage volume delete l2:"$remote_pool2" vol6

  echo "==> Custom volume migration refuses an invalid snapshot name from the source"

  # The CLI never creates such a name, so the source record is renamed in place to put it on the wire.
  lxc_remote storage volume create l1:"$remote_pool1" badsnap
  lxc_remote storage volume snapshot l1:"$remote_pool1" badsnap
  lxd sql global "UPDATE storage_volumes_snapshots SET name = '..' WHERE storage_volume_id = (SELECT id FROM storage_volumes WHERE name = 'badsnap')" | grep -xF "Rows affected: 1"

  # In pull mode the client waits on the target operation and reports its reason.
  local out
  if out="$(lxc_remote storage volume copy l1:"$remote_pool1/badsnap" l2:"$remote_pool2/badsnap" --mode=pull 2>&1)"; then
    echo "ERROR: pull migration accepted snapshot name '..'"
    exit 1
  fi

  echo "${out}" | grep -F 'Invalid snapshot name "..": Cannot be ".."'

  # The target refused before creating any record.
  if lxc_remote storage volume show l2:"$remote_pool2" badsnap; then
    echo "ERROR: target created volume badsnap after refusing its snapshot name"
    exit 1
  fi

  # Restore the record so the volume deletes normally.
  lxd sql global "UPDATE storage_volumes_snapshots SET name = 'snap0' WHERE storage_volume_id = (SELECT id FROM storage_volumes WHERE name = 'badsnap')" | grep -xF "Rows affected: 1"
  lxc_remote storage volume delete l1:"$remote_pool1" badsnap

  # remote storage volume migration in "relay" mode
  lxc_remote storage volume create l1:"$remote_pool1" vol1
  lxc_remote storage volume create l1:"$remote_pool1" vol2
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol2

  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2" --mode=relay
  lxc_remote storage volume move l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol3" --mode=relay
  ! lxc_remote storage volume list l1:"$remote_pool1/vol1" || false
  lxc_remote storage volume copy l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol4" --volume-only --mode=relay
  lxc_remote storage volume copy l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol5" --mode=relay
  lxc_remote storage volume move l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol6" --mode=relay

  lxc_remote storage volume delete l2:"$remote_pool2" vol2
  lxc_remote storage volume delete l2:"$remote_pool2" vol3
  lxc_remote storage volume delete l2:"$remote_pool2" vol4
  lxc_remote storage volume delete l2:"$remote_pool2" vol5
  lxc_remote storage volume delete l2:"$remote_pool2" vol6

  # Test migration when rsync compression is disabled
  lxc_remote storage set l1:"$remote_pool1" rsync.compression false
  lxc_remote storage volume create l1:"$remote_pool1" foo
  lxc_remote storage volume copy l1:"$remote_pool1"/foo l2:"$remote_pool2"/bar
  lxc_remote storage volume delete l1:"$remote_pool1" foo
  lxc_remote storage volume delete l2:"$remote_pool2" bar

  # Test some migration between projects
  lxc_remote project create l1:proj -c features.images=false -c features.profiles=false
  lxc_remote project switch l1:proj

  lxc_remote init testimage l1:c1
  lxc_remote copy l1:c1 l2:
  lxc_remote start l2:c1
  lxc_remote delete l2:c1 -f

  lxc_remote snapshot l1:c1
  lxc_remote snapshot l1:c1
  lxc_remote snapshot l1:c1
  lxc_remote copy l1:c1 l2:
  lxc_remote start l2:c1
  lxc_remote stop l2:c1 -f
  lxc_remote delete l1:c1

  lxc_remote copy l2:c1 l1:
  lxc_remote start l1:c1
  lxc_remote delete l1:c1 -f

  lxc_remote delete l2:c1/snap0
  lxc_remote delete l2:c1/snap1
  lxc_remote delete l2:c1/snap2
  lxc_remote copy l2:c1 l1:
  lxc_remote start l1:c1
  lxc_remote delete l1:c1 -f
  lxc_remote delete l2:c1

  lxc_remote project switch l1:default
  lxc_remote project delete l1:proj


  # Check migration with invalid snapshot config (disks attached with missing source pool and source path).
  lxc_remote init testimage l1:c1
  lxc_remote storage create l1:dir dir
  lxc_remote storage volume create l1:dir vol1
  lxc_remote storage volume attach l1:dir vol1 c1 /mnt
  mkdir "$LXD_DIR/testvol2"
  lxc_remote config device add l1:c1 vol2 disk source="$LXD_DIR/testvol2" path=/vol2
  lxc_remote snapshot l1:c1 # Take snapshot with disk devices still attached.
  lxc_remote config device remove c1 vol1
  lxc_remote config device remove c1 vol2
  rmdir "$LXD_DIR/testvol2"
  lxc_remote copy l1:c1 l2:
  lxc_remote info l2:c1 | grep snap0
  lxc_remote delete l1:c1 -f
  lxc_remote delete l2:c1 -f
  lxc_remote storage volume delete l1:dir vol1
  lxc_remote storage delete l1:dir

  echo "==> Rsync migration rejects device nodes while allowing whiteouts and FIFOs"
  lxc_remote storage create l1:dir dir
  lxc_remote storage create l2:dir dir
  lxc_remote storage volume create l1:dir vol-dev
  lxc_remote init testimage l1:c-dev -s dir -c security.privileged=true
  lxc_remote storage volume attach l1:dir vol-dev c-dev /mnt
  lxc_remote start l1:c-dev
  lxc_remote exec l1:c-dev -- mknod /root/devnode c 1 3
  lxc_remote exec l1:c-dev -- mknod /mnt/devnode c 1 3
  lxc_remote stop -f l1:c-dev

  if lxc_remote storage volume copy l1:dir/vol-dev l2:dir/vol-dev; then
    echo "ERROR: Rsync custom volume migration with a device node unexpectedly succeeded" >&2
    exit 1
  fi

  if lxc_remote storage volume show l2:dir vol-dev > /dev/null 2>&1; then
    echo "ERROR: Target custom volume vol-dev unexpectedly exists after rejected migration" >&2
    exit 1
  fi

  lxc_remote storage volume detach l1:dir vol-dev c-dev
  if lxc_remote copy l1:c-dev l2:c-dev -s dir; then
    echo "ERROR: Rsync instance migration with a device node unexpectedly succeeded" >&2
    exit 1
  fi

  if lxc_remote info l2:c-dev > /dev/null 2>&1; then
    echo "ERROR: Target instance c-dev unexpectedly exists after rejected migration" >&2
    exit 1
  fi

  lxc_remote storage volume attach l1:dir vol-dev c-dev /mnt
  lxc_remote start l1:c-dev
  lxc_remote exec l1:c-dev -- rm /root/devnode /mnt/devnode
  lxc_remote exec l1:c-dev -- mknod /root/whiteout c 0 0
  lxc_remote exec l1:c-dev -- mkfifo /root/pipe
  lxc_remote exec l1:c-dev -- ln -s /proc/self/mounts /root/abs-sym
  lxc_remote exec l1:c-dev -- mknod /mnt/whiteout c 0 0
  lxc_remote exec l1:c-dev -- mkfifo /mnt/pipe
  lxc_remote exec l1:c-dev -- ln -s /proc/self/mounts /mnt/abs-sym
  lxc_remote stop -f l1:c-dev
  lxc_remote storage volume detach l1:dir vol-dev c-dev

  # Also verify a non-root owner on the source instance volume directory is reset to 0:0 (mode 0100) on receive.
  chown 1000:1000 "${LXD_DIR}/storage-pools/dir/containers/c-dev"

  lxc_remote storage volume copy l1:dir/vol-dev l2:dir/vol-dev
  lxc_remote copy l1:c-dev l2:c-dev -s dir
  [ "$(stat -c '%u:%g %a' "${lxd2_dir}/storage-pools/dir/containers/c-dev")" = "0:0 100" ]

  lxc_remote storage volume attach l2:dir vol-dev c-dev /mnt
  lxc_remote start l2:c-dev
  lxc_remote query "l2:/1.0/instances/c-dev/files?path=/root" | jq --exit-status 'any(. == "whiteout") and any(. == "pipe") and any(. == "abs-sym")'
  [ "$(lxc_remote exec l2:c-dev -- stat -c '%F %t:%T' /mnt/whiteout)" = "character special file 0:0" ]
  [ "$(lxc_remote exec l2:c-dev -- stat -c '%F' /mnt/pipe)" = "fifo" ]
  [ "$(lxc_remote exec l2:c-dev -- readlink /mnt/abs-sym)" = "/proc/self/mounts" ]
  [ "$(lxc_remote exec l2:c-dev -- readlink /root/abs-sym)" = "/proc/self/mounts" ]
  lxc_remote delete -f l1:c-dev l2:c-dev
  lxc_remote storage volume delete l1:dir vol-dev
  lxc_remote storage volume delete l2:dir vol-dev
  lxc_remote storage delete l1:dir
  lxc_remote storage delete l2:dir

  echo "==> Migration refuses an oversized control message"

  (
    cd lxd-client || return
    # Use -buildvcs=false here to prevent git complaining about untrusted directory when tests are run as root.
    go build -v -buildvcs=false ./...
  )

  # The peer sends one control message larger than the migration read limit. The
  # source daemon must refuse it instead of reading it whole, and stay healthy.
  lxc init testimage oversized
  ./lxd-client/lxd-client migrate-oversized oversized | grep -xF "Oversized migration message rejected by the size limit; daemon healthy"

  # The daemon still serves the API after the refusal.
  lxc info oversized >/dev/null
  lxc delete oversized

  if ! command -v criu >/dev/null 2>&1; then
    echo "==> SKIP: live migration with CRIU (missing binary)"
    return
  fi

  echo "==> CRIU: starting testing live-migration"
  lxc_remote launch testimage l1:migratee

  # Wait for the container to be done booting
  sleep 1

  # Test stateful stop
  lxc_remote stop --stateful l1:migratee
  lxc_remote start l1:migratee

  # Test stateful snapshots
  lxc_remote snapshot --stateful l1:migratee
  lxc_remote restore l1:migratee snap0

  # Test live migration of container
  lxc_remote move l1:migratee l2:migratee

  # Test copy of stateful snapshot
  lxc_remote copy l2:migratee/snap0 l1:migratee
  ! lxc_remote copy l2:migratee/snap0 l1:migratee-new-name || false

  # Test stateless copies
  lxc_remote copy --stateless l2:migratee/snap0 l1:migratee-new-name

  # Cleanup
  lxc_remote delete --force l1:migratee
  lxc_remote delete --force l2:migratee
  lxc_remote delete --force l1:migratee-new-name
}

# test_migration_device_node checks that device nodes received through migration are rejected.
test_migration_device_node() {
  local LXD2_DIR LXD2_ADDR pool1 pool2 mode out rejected

  # Optimized transfers (and hosts without AppArmor) reject device nodes in the security scan, but the AppArmor
  # profile of the rsync receiver denies CAP_MKNOD, so rsync fails first when creating them.
  rejected='Untrusted file tree contains device node|mknod ".*devnode" failed: Operation not permitted'

  ensure_import_testimage

  LXD2_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
  chmod +x "${LXD2_DIR}"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR="$(< "${LXD2_DIR}/lxd.addr")"
  LXD_DIR="${LXD2_DIR}" ensure_import_testimage

  lxc_remote remote add l1 "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote add l2 "${LXD2_ADDR}" --accept-certificate --password foo

  pool1="lxdtest-$(basename "${LXD_DIR}")"
  pool2="lxdtest-$(basename "${LXD2_DIR}")"

  # Device nodes are created from within a privileged container, in both its root disk and a custom volume.
  # The custom volume is only attached while writing to it, as the target does not have the source pool.
  lxc_remote init testimage l1:c1 -c security.privileged=true
  lxc_remote storage volume create "l1:${pool1}" vol1

  echo "==> Copy volumes containing whiteouts but no device nodes"
  lxc_remote storage volume attach "l1:${pool1}" vol1 c1 /mnt
  lxc_remote start l1:c1
  lxc_remote exec l1:c1 -- mknod /root/whiteout c 0 0
  lxc_remote exec l1:c1 -- mknod /mnt/whiteout c 0 0
  lxc_remote stop -f l1:c1
  lxc_remote storage volume detach "l1:${pool1}" vol1 c1
  lxc_remote copy l1:c1 l2:c2
  lxc_remote query "l2:/1.0/instances/c2/files?path=/root" | jq --exit-status 'any(. == "whiteout")'
  lxc_remote storage volume copy "l1:${pool1}/vol1" "l2:${pool2}/vol2"
  lxc_remote storage volume delete "l2:${pool2}" vol2
  lxc_remote delete l2:c2

  # Plant the device nodes.
  lxc_remote storage volume attach "l1:${pool1}" vol1 c1 /mnt
  lxc_remote start l1:c1
  lxc_remote exec l1:c1 -- mknod /root/devnode c 1 3
  lxc_remote exec l1:c1 -- mknod /mnt/devnode c 1 3
  lxc_remote stop -f l1:c1
  lxc_remote storage volume detach "l1:${pool1}" vol1 c1

  for mode in pull push relay; do
    echo "==> Reject copying an instance containing a device node in ${mode} mode"
    if out="$(lxc_remote copy l1:c1 l2:c3 --instance-only --mode="${mode}" 2>&1)"; then
      echo "ERROR: Copying an instance with a device node in ${mode} mode unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -E "${rejected}"
    if lxc_remote info l2:c3 > /dev/null 2>&1; then
      echo "ERROR: Instance c3 unexpectedly exists after a rejected copy" >&2
      exit 1
    fi

    echo "==> Reject copying a custom volume containing a device node in ${mode} mode"
    if out="$(lxc_remote storage volume copy "l1:${pool1}/vol1" "l2:${pool2}/vol2" --volume-only --mode="${mode}" 2>&1)"; then
      echo "ERROR: Copying a custom volume with a device node in ${mode} mode unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -E "${rejected}"
    if lxc_remote storage volume show "l2:${pool2}" vol2 > /dev/null 2>&1; then
      echo "ERROR: Custom volume vol2 unexpectedly exists after a rejected copy" >&2
      exit 1
    fi
  done

  echo "==> Reject moving an instance containing a device node"
  if lxc_remote move l1:c1 l2:c3 --instance-only; then
    echo "ERROR: Moving an instance with a device node unexpectedly succeeded" >&2
    exit 1
  fi

  lxc_remote info l1:c1 > /dev/null
  if lxc_remote info l2:c3 > /dev/null 2>&1; then
    echo "ERROR: Instance c3 unexpectedly exists after a rejected move" >&2
    exit 1
  fi

  # Remove the device nodes from the main volumes so that they are only present in the snapshots.
  lxc_remote snapshot l1:c1 snap0
  lxc_remote storage volume snapshot "l1:${pool1}" vol1 snap0
  lxc_remote storage volume attach "l1:${pool1}" vol1 c1 /mnt
  lxc_remote start l1:c1
  lxc_remote exec l1:c1 -- rm /root/devnode /mnt/devnode
  lxc_remote stop -f l1:c1
  lxc_remote storage volume detach "l1:${pool1}" vol1 c1

  echo "==> Reject copying an instance containing a device node in a snapshot"
  if out="$(lxc_remote copy l1:c1 l2:c3 2>&1)"; then
    echo "ERROR: Copying an instance with a device node in a snapshot unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -E "${rejected}"
  if lxc_remote info l2:c3 > /dev/null 2>&1; then
    echo "ERROR: Instance c3 unexpectedly exists after a rejected copy" >&2
    exit 1
  fi

  echo "==> Reject copying a custom volume containing a device node in a snapshot"
  if out="$(lxc_remote storage volume copy "l1:${pool1}/vol1" "l2:${pool2}/vol2" 2>&1)"; then
    echo "ERROR: Copying a custom volume with a device node in a snapshot unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -E "${rejected}"
  if lxc_remote storage volume show "l2:${pool2}" vol2 > /dev/null 2>&1; then
    echo "ERROR: Custom volume vol2 unexpectedly exists after a rejected copy" >&2
    exit 1
  fi

  echo "==> Copy the volumes once the device nodes are removed"
  lxc_remote copy l1:c1 l2:c3 --instance-only
  lxc_remote storage volume copy "l1:${pool1}/vol1" "l2:${pool2}/vol2" --volume-only
  lxc_remote delete l2:c3
  lxc_remote storage volume delete "l2:${pool2}" vol2

  lxc_remote delete l1:c1
  lxc_remote storage volume delete "l1:${pool1}" vol1
  lxc_remote remote remove l1
  lxc_remote remote remove l2
  kill_lxd "${LXD2_DIR}"
}
