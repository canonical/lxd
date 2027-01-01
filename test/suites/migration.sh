test_migration() {
  # setup a second LXD
  local LXD2_DIR LXD2_ADDR lxd_backend
  # shellcheck disable=2153
  lxd_backend=$(storage_backend "$LXD_DIR")

  ensure_import_testimage

  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(< "${LXD2_DIR}/lxd.addr")
  LXD_DIR=${LXD2_DIR} ensure_import_testimage

  token="$(lxc config trust add --name foo -q)"
  # shellcheck disable=2153
  lxc_remote remote add l1 "${LXD_ADDR}" --token "${token}"

  token="$(LXD_DIR=${LXD2_DIR} lxc config trust add --name foo -q)"
  lxc_remote remote add l2 "${LXD2_ADDR}" --token "${token}"

  migration "$LXD2_DIR"

  # The secrets check does not depend on the storage driver, so run it once.
  if [ "${lxd_backend}" = "dir" ]; then
    migration_secrets
  fi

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
    lxc_remote storage create l1:"$storage_pool1" lvm lvm.use_thinpool=false size=1GiB volume.size="${DEFAULT_VOLUME_SIZE}"
    lxc_remote profile device set l1:default root pool "$storage_pool1"

    lxc_remote storage create l2:"$storage_pool2" lvm lvm.use_thinpool=false size=1GiB volume.size="${DEFAULT_VOLUME_SIZE}"
    lxc_remote profile device set l2:default root pool "$storage_pool2"

    migration "$LXD2_DIR"

    lxc_remote profile device set l1:default root pool "lxdtest-$(basename "${LXD_DIR}")"
    lxc_remote profile device set l2:default root pool "lxdtest-$(basename "${LXD2_DIR}")"

    lxc_remote storage delete l1:"$storage_pool1"
    lxc_remote storage delete l2:"$storage_pool2"
  fi

  if [ "${LXD_BACKEND}" = "zfs" ]; then
    # Test that block mode zfs backends work fine with migration.
    for fs in "ext4" "btrfs" "xfs"; do
      local storage_pool1 storage_pool2
      # shellcheck disable=2153
      storage_pool1="lxdtest-$(basename "${LXD_DIR}")-block-mode-${fs}"
      storage_pool2="lxdtest-$(basename "${LXD2_DIR}")-block-mode-${fs}"
      lxc_remote storage create l1:"$storage_pool1" zfs size=1GiB volume.zfs.block_mode=true volume.block.filesystem="${fs}"
      lxc_remote profile device set l1:default root pool "$storage_pool1"

      lxc_remote storage create l2:"$storage_pool2" zfs size=1GiB volume.zfs.block_mode=true volume.block.filesystem="${fs}"
      lxc_remote profile device set l2:default root pool "$storage_pool2"

      migration "$LXD2_DIR"

      lxc_remote profile device set l1:default root pool "lxdtest-$(basename "${LXD_DIR}")"
      lxc_remote profile device set l2:default root pool "lxdtest-$(basename "${LXD2_DIR}")"

      lxc_remote storage delete l1:"$storage_pool1"
      lxc_remote storage delete l2:"$storage_pool2"
    done
  fi

  # Test config overrides for migration of instance with snapshots
  lxc_remote network create l1:foonet ipv4.address=10.100.10.1/24 ipv6.address=none
  lxc_remote network create l2:foonet2 ipv4.address=10.100.100.1/24 ipv6.address=none
  lxc_remote init --empty l1:u1
  lxc_remote config device add l1:u1 eth1 nic name=eth1 network=foonet ipv4.address=10.100.10.10
  lxc_remote snapshot l1:u1 snap

  lxc_remote copy l1:u1 l2: -d eth1,ipv4.address=10.100.100.10 -d eth1,network=foonet2
  [ "$(lxc_remote config device get l1:u1 eth1 ipv4.address)" = "10.100.10.10" ]
  [ "$(lxc_remote config device get l2:u1 eth1 ipv4.address)" = "10.100.100.10" ]

  lxc_remote delete l1:u1 l2:u1
  lxc_remote network delete l1:foonet
  lxc_remote network delete l2:foonet2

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

  lxc_remote init testimage nonlive
  # test moving snapshots
  lxc_remote config set l1:nonlive user.tester foo
  lxc_remote snapshot l1:nonlive
  lxc_remote config unset l1:nonlive user.tester
  lxc_remote move l1:nonlive l2:
  [ "$(lxc_remote config get l2:nonlive/snap0 user.tester)" = "foo" ]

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
  [ "$(lxc_remote list l1: -f csv -c ns nonlive2)" = "nonlive2,RUNNING" ]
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
  [ "$(lxc_remote list l2: -f csv -c ns nonlive)" = "nonlive,RUNNING" ]
  lxc_remote delete l2:nonlive --force

  # Get container's pool.
  pool="$(lxc profile device get default root pool)"
  remote_pool="$(lxc_remote profile device get l2:default root pool)"

  # Test container only copies
  lxc init testimage cccp

  lxc storage volume set "${pool}" container/cccp user.foo=snap0
  echo "before" | lxc file push - cccp/blah
  lxc snapshot cccp
  lxc storage volume set "${pool}" container/cccp user.foo=snap1
  lxc snapshot cccp
  echo "after" | lxc file push - cccp/blah
  lxc storage volume set "${pool}" container/cccp user.foo=postsnap1

  # Check storage volume creation times are set.
  lxc query /1.0/storage-pools/"${pool}"/volumes/container/cccp | jq --exit-status '.created_at | startswith("2")'
  lxc query /1.0/storage-pools/"${pool}"/volumes/container/cccp/snapshots/snap0 | jq --exit-status '.created_at | startswith("2")'

  # Local container only copy.
  lxc copy cccp udssr --instance-only
  [ "$(lxc list -f csv -c S udssr)" = "0" ]
  [ "$(lxc file pull udssr/blah -)" = "after" ]
  lxc delete udssr

  # Local container with snapshots copy.
  lxc copy cccp udssr
  [ "$(lxc list -f csv -c S udssr)" = "2" ]
  [ "$(lxc file pull udssr/blah -)" = "after" ]
  lxc storage volume show "${pool}" container/udssr
  [ "$(lxc storage volume get "${pool}" container/udssr user.foo)" = "postsnap1" ]
  [ "$(lxc storage volume get "${pool}" container/udssr/snap0 user.foo)" = "snap0" ]
  [ "$(lxc storage volume get "${pool}" container/udssr/snap1 user.foo)" = "snap1" ]

  # Local move with snapshots.
  lxc move udssr moved --mode=pull
  ! lxc info udssr || false
  [ "$(lxc list -f csv -c S moved)" = "2" ]
  lxc delete moved

  # Remote container only copy.
  lxc_remote copy l1:cccp l2:udssr --instance-only
  [ "$(lxc_remote list -f csv -c S l2:udssr)" = "0" ]
  [ "$(lxc_remote file pull l2:udssr/blah -)" = "after" ]
  lxc_remote delete l2:udssr

  # Remote container with snapshots copy.
  lxc_remote copy l1:cccp l2:udssr
  [ "$(lxc_remote list -f csv -c S l2:udssr)" = "2" ]
  [ "$(lxc_remote file pull l2:udssr/blah -)" = "after" ]
  lxc_remote storage volume show l2:"${remote_pool}" container/udssr | grep '^created_at: 2'
  [ "$(lxc_remote storage volume get --property "l1:${pool}" container/cccp/snap0 created_at)" = "$(lxc_remote storage volume get --property "l2:${remote_pool}" container/udssr/snap0 created_at)" ]
  [ "$(lxc_remote storage volume get l2:"${remote_pool}" container/udssr user.foo)" = "postsnap1" ]
  [ "$(lxc_remote storage volume get l2:"${remote_pool}" container/udssr/snap0 user.foo)" = "snap0" ]
  [ "$(lxc_remote storage volume get l2:"${remote_pool}" container/udssr/snap1 user.foo)" = "snap1" ]
  lxc_remote delete l2:udssr

  # Remote container only move.
  lxc_remote move l1:cccp l2:udssr --instance-only --mode=relay
  ! lxc_remote info l1:cccp || false
  [ "$(lxc_remote list -f csv -c S l2:udssr)" = "0" ]
  lxc_remote delete l2:udssr

  lxc_remote init testimage l1:cccp
  lxc_remote snapshot l1:cccp
  lxc_remote snapshot l1:cccp

  # Remote container with snapshots move.
  lxc_remote move l1:cccp l2:udssr --mode=push
  ! lxc_remote info l1:cccp || false
  [ "$(lxc_remote list -f csv -c S l2:udssr)" = "2" ]
  lxc_remote delete l2:udssr

  if [ "$lxd_backend" = "zfs" ]; then
    # Test container only copies when zfs.clone_copy is set to false.
    lxc storage set "lxdtest-$(basename "${LXD_DIR}")" zfs.clone_copy false
    lxc init testimage cccp
    lxc snapshot cccp
    lxc snapshot cccp

    # Test container only copies when zfs.clone_copy is set to false.
    lxc copy cccp udssr --instance-only
    [ "$(lxc list -f csv -c S udssr)" = "0" ]
    lxc delete udssr

    # Test container with snapshots copy when zfs.clone_copy is set to false.
    lxc copy cccp udssr
    [ "$(lxc list -f csv -c S udssr)" = "2" ]
    lxc delete cccp udssr

    lxc storage unset "lxdtest-$(basename "${LXD_DIR}")" zfs.clone_copy
  fi

  lxc_remote init testimage l1:c1
  lxc_remote copy l1:c1 l2:c2
  lxc_remote copy l1:c1 l2:c2 --refresh

  sub_test "Refresh applies config override for migration copy"
  lxc_remote start l1:c1
  lxc_remote config set l1:c1 user.refresh-copy-config source
  c2_idmap_next_before="$(lxc_remote config get l2:c2 volatile.idmap.next)"
  c2_last_state_power_before="$(lxc_remote config get l2:c2 volatile.last_state.power)"
  lxc_remote copy l1:c1 l2:c2 --refresh -c user.refresh-copy-config=override -c user.refresh-copy-new-key=added
  # Verify refresh config override is applied on target.
  [ "$(lxc_remote config get l2:c2 user.refresh-copy-config)" = "override" ]
  # Verify refresh can add a new config key on target.
  [ "$(lxc_remote config get l2:c2 user.refresh-copy-new-key)" = "added" ]
  # Verify root disk pool stays on the destination remote pool.
  lxc_remote query l2:/1.0/instances/c2 | jq --exit-status --arg remote_pool "${remote_pool}" '.expanded_devices | to_entries | any(.value.type == "disk" and .value.path == "/" and .value.pool == $remote_pool)'
  # Verify refresh with config overrides does not clobber volatile keys.
  [ "$(lxc_remote config get l2:c2 volatile.idmap.next)" = "${c2_idmap_next_before}" ]
  [ "$(lxc_remote config get l2:c2 volatile.last_state.power)" = "${c2_last_state_power_before}" ]

  sub_test "Refresh that fails before the transfer starts leaves the target record alone"

  # The target applies the request's config before it connects to the source, so a refresh that fails
  # before any data moves has to restore the record. Nothing listens on the operation URL, so the
  # connection fails before the first write.
  local c2_before source_cert refresh_req refused_err
  c2_before="$(lxc_remote query l2:/1.0/instances/c2 | jq --exit-status --sort-keys '{config, description, devices, profiles}')"
  source_cert="$(lxc_remote query l1:/1.0 | jq --exit-status --raw-output '.environment.certificate')"
  refresh_req="$(lxc_remote query l1:/1.0/instances/c1 | jq --exit-status --compact-output --arg cert "${source_cert}" '{
      name: "c2",
      architecture,
      type,
      profiles,
      devices,
      config: (.config + {"user.refresh-refused": "leaked"}),
      description: "leaked",
      source: {
        type: "migration",
        mode: "pull",
        refresh: true,
        certificate: $cert,
        operation: "https://127.0.0.1:1/1.0/operations/00000000-0000-0000-0000-000000000000",
        secrets: {control: "unused", fs: "unused"}
      }
    }')"
  if refused_err="$(lxc_remote query l2:/1.0/instances --request POST --wait --data "${refresh_req}" 2>&1)"; then
    echo "ERROR: refresh from an unreachable source succeeded"
    exit 1
  fi

  grep -F 'Error transferring instance data' <<< "${refused_err}"
  [ "$(lxc_remote query l2:/1.0/instances/c2 | jq --exit-status --sort-keys '{config, description, devices, profiles}')" = "${c2_before}" ]

  # Create test file in c1 (source)
  echo test | lxc_remote file push - l1:c1/root/testfile1

  # Refresh with running source is allowed (refresh is always stateless).
  # Target must be stopped to receive the refresh.
  lxc_remote copy l1:c1 l2:c2 --refresh
  [ "$(lxc_remote file pull l2:c2/root/testfile1 -)" = "test" ]

  # Change the files modification time by adding one nanosecond.
  # Perform the change on the test runner since the busybox instances `touch` doesn't support setting nanoseconds.
  c1_pid="$(lxc_remote list -f csv -c p l1:c1)"
  mtime_old="$(stat -c %y "/proc/${c1_pid}/root/root/testfile1")"
  mtime_old_ns="$(date -d "$mtime_old" +%N | sed 's/^0*//')"

  # Ensure the final nanoseconds are padded with zeros to create a valid format.
  mtime_new_ns="$(printf "%09d\n" "$((mtime_old_ns+1))")"
  mtime_new="$(date -d "$mtime_old" "+%Y-%m-%d %H:%M:%S.${mtime_new_ns} %z")"
  lxc_remote stop -f l1:c1

  # Before setting the new mtime create a local copy too.
  lxc_remote copy l1:c1 l1:c2

  # Change the modification time.
  lxc_remote start l1:c1
  c1_pid="$(lxc_remote list -f csv -c p l1:c1)"
  touch -m -d "$mtime_new" "/proc/${c1_pid}/root/root/testfile1"
  lxc_remote stop -f l1:c1

  # Starting from rsync 3.1.3 it should discover the change of +1 nanosecond.
  # Check if the file got refreshed to a different remote.
  lxc_remote copy l1:c1 l2:c2 --refresh
  lxc_remote start l1:c1 l2:c2
  c1_pid="$(lxc_remote list -f csv -c p l1:c1)"
  c2_pid="$(lxc_remote list -f csv -c p l2:c2)"
  [ "$(stat "/proc/${c1_pid}/root/root/testfile1" -c %y)" = "$(stat "/proc/${c2_pid}/root/root/testfile1" -c %y)" ]
  lxc_remote stop -f l1:c1 l2:c2

  # Check if the file got refreshed locally.
  lxc_remote copy l1:c1 l1:c2 --refresh
  lxc_remote start l1:c1 l1:c2
  c1_pid="$(lxc_remote list -f csv -c p l1:c1)"
  c2_pid="$(lxc_remote list -f csv -c p l1:c2)"
  [ "$(stat "/proc/${c1_pid}/root/root/testfile1" -c %y)" = "$(stat "/proc/${c2_pid}/root/root/testfile1" -c %y)" ]
  lxc_remote delete -f l1:c2
  lxc_remote stop -f l1:c1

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
  lxc_remote list -c nS l2:
  lxc_remote config show l2:c2/snap0
  lxc_remote config show l2:c2/snap0 | grep -F 'expires_at: 2'
  [ "$(lxc_remote config device get l2:c2 testdev type)" = "none" ]
  lxc_remote restore l2:c2 snap0
  [ "$(lxc_remote config device get l2:c2 testsnapdev type)" = "none" ]

  # This will create snapshot c2/snap1
  lxc_remote snapshot l2:c2
  lxc_remote config show l2:c2/snap1

  # This should remove c2/snap1
  lxc_remote copy l1:c1 l2:c2 --refresh
  ! lxc_remote config show l2:c2/snap1 || false

  lxc_remote delete -f l1:c1 l2:c2

  local remote_pool1 remote_pool2
  remote_pool1="$(lxc_remote profile device get l1:default root pool)"
  remote_pool2="$(lxc_remote profile device get l2:default root pool)"

  local minimal_size
  case "$(lxc_remote storage get "l1:${remote_pool1}" volume.block.filesystem)" in
    btrfs)
      minimal_size="120MiB";;
    xfs)
      minimal_size="300MiB";;
    *)
      minimal_size="1MiB";;
  esac

  lxc_remote storage volume create l1:"$remote_pool1" vol1 size="${minimal_size}"
  lxc_remote storage volume set l1:"$remote_pool1" vol1 user.foo=snap0vol1
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol1
  lxc_remote storage volume set l1:"$remote_pool1" vol1 user.foo=snap1vol1
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol1
  lxc_remote storage volume set l1:"$remote_pool1" vol1 user.foo=postsnap1vol1

  # remote storage volume and snapshots migration in "pull" mode
  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2"
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2 user.foo)" = "postsnap1vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap0 user.foo)" = "snap0vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap1 user.foo)" = "snap1vol1" ]

  # check copied volume and snapshots have different UUIDs
  [ "$(lxc_remote storage volume get l1:"$remote_pool1" vol1 volatile.uuid)" != "$(lxc_remote storage volume get l2:"$remote_pool2" vol2 volatile.uuid)" ]
  [ "$(lxc_remote storage volume get l1:"$remote_pool1" vol1/snap0 volatile.uuid)" != "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap0 volatile.uuid)" ]
  [ "$(lxc_remote storage volume get l1:"$remote_pool1" vol1/snap1 volatile.uuid)" != "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap1 volatile.uuid)" ]

  lxc_remote storage volume delete l2:"$remote_pool2" vol2

  # check moving volume and snapshots.
  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l1:"$remote_pool1/vol2"
  lxc_remote storage volume move l1:"$remote_pool1/vol2" l2:"$remote_pool2/vol3"
  ! lxc_remote storage volume show l1:"$remote_pool1" vol2 || false
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol3 user.foo)" = "postsnap1vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol3/snap0 user.foo)" = "snap0vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol3/snap1 user.foo)" = "snap1vol1" ]
  lxc_remote storage volume delete l2:"$remote_pool2" vol3

  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2" --volume-only
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2 user.foo)" = "postsnap1vol1" ]
  ! lxc_remote storage volume show l2:"$remote_pool2" vol2/snap0 || false
  ! lxc_remote storage volume show l2:"$remote_pool2" vol2/snap1 || false
  lxc_remote storage volume delete l2:"$remote_pool2" vol2

  # remote storage volume and snapshots migration refresh in "pull" mode
  lxc_remote storage volume set l1:"$remote_pool1" vol1 user.foo=snapremovevol1
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol1 snapremove
  lxc_remote storage volume set l1:"$remote_pool1" vol1 user.foo=postsnap1vol1
  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2" --refresh

  # Refreshing the same snapshots should preserve their UUIDs.
  local old_uuid old_snap0_uuid
  old_uuid="$(lxc_remote storage volume get l2:"$remote_pool2" vol2 volatile.uuid)"
  old_snap0_uuid="$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap0 volatile.uuid)"
  lxc_remote storage volume copy l1:"$remote_pool1/vol1" l2:"$remote_pool2/vol2" --refresh
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2 volatile.uuid)" = "${old_uuid}" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap0 volatile.uuid)" = "${old_snap0_uuid}" ]

  lxc_remote storage volume delete l1:"$remote_pool1" vol1

  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2 user.foo)" = "postsnap1vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap0 user.foo)" = "snap0vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap1 user.foo)" = "snap1vol1" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snapremove user.foo)" = "snapremovevol1" ]

  # check remote storage volume refresh from a different volume
  lxc_remote storage volume create l1:"$remote_pool1" vol3 size="${minimal_size}"
  lxc_remote storage volume set l1:"$remote_pool1" vol3 user.foo=snap0vol3
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol3
  lxc_remote storage volume set l1:"$remote_pool1" vol3 user.foo=snap1vol3
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol3
  lxc_remote storage volume set l1:"$remote_pool1" vol3 user.foo=snap2vol3
  lxc_remote storage volume snapshot l1:"$remote_pool1" vol3
  lxc_remote storage volume set l1:"$remote_pool1" vol3 user.foo=postsnap1vol3

  # check snapshot volumes and snapshots are refreshed
  lxc_remote storage volume copy l1:"$remote_pool1/vol3" l2:"$remote_pool2/vol2" --refresh
  lxc_remote storage volume ls l2:"$remote_pool2"
  lxc_remote storage volume delete l1:"$remote_pool1" vol3
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2 user.foo)" = "postsnap1vol1" ] # FIXME Should be postsnap1vol3
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap0 user.foo)" = "snap0vol3" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap1 user.foo)" = "snap1vol3" ]
  [ "$(lxc_remote storage volume get l2:"$remote_pool2" vol2/snap2 user.foo)" = "snap2vol3" ]
  ! lxc_remote storage volume show l2:"$remote_pool2" vol2/snapremove || false

  # check refreshing a filesystem volume from a block volume is rejected
  lxc_remote storage volume create l1:"$remote_pool1" vol3 --type=block size="${minimal_size}"
  local out
  if out="$(lxc_remote storage volume copy l1:"$remote_pool1/vol3" l2:"$remote_pool2/vol2" --refresh 2>&1)"; then
    echo "ERROR: refresh of a filesystem volume from a block volume was accepted"
    exit 1
  fi

  echo "${out}" | grep -F 'Custom volume "vol2" has content type "filesystem" on the target but "block" on the source'
  lxc_remote storage volume show l2:"$remote_pool2" vol2/snap0
  lxc_remote storage volume delete l1:"$remote_pool1" vol3
  lxc_remote storage volume delete l2:"$remote_pool2" vol2

  # remote storage volume migration in "push" mode
  lxc_remote storage volume create l1:"$remote_pool1" vol1 size="${minimal_size}"
  lxc_remote storage volume create l1:"$remote_pool1" vol2 size="${minimal_size}"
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

  sub_test "Custom volume migration refuses an invalid snapshot name from the source"

  # The CLI never creates such a name, so the source record is renamed in place to put it on the wire.
  lxc_remote storage volume create l1:"$remote_pool1" badsnap size="${minimal_size}"
  lxc_remote storage volume snapshot l1:"$remote_pool1" badsnap
  lxd sql global "UPDATE storage_volumes_snapshots SET name = '..' WHERE storage_volume_id = (SELECT id FROM storage_volumes WHERE name = 'badsnap')" | grep -xF "Rows affected: 1"

  # In pull mode the client waits on the target operation and reports its reason.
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
  lxc_remote storage volume create l1:"$remote_pool1" vol1 size="${minimal_size}"
  lxc_remote storage volume create l1:"$remote_pool1" vol2 size="${minimal_size}"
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
  lxc_remote storage volume create l1:"$remote_pool1" foo size="${minimal_size}"
  lxc_remote storage volume copy l1:"$remote_pool1"/foo l2:"$remote_pool2"/bar
  lxc_remote storage volume delete l1:"$remote_pool1" foo
  lxc_remote storage volume delete l2:"$remote_pool2" bar
  lxc_remote storage unset l1:"$remote_pool1" rsync.compression

  echo "==> Test container migration with attached local volumes."

  echo "==> Create a local storage with the same name."
  lxc_remote storage create l1:dir dir
  lxc_remote storage create l2:dir dir

  echo "==> Create a volume to attach to container."
  lxc_remote storage volume create l1:dir vol1 size=1MiB

  echo "==> Create a container to test migration with attached local volume."
  lxc_remote init --empty l1:c1
  lxc_remote storage volume attach l1:dir vol1 c1 /files

  echo "==> Check that copying a container with attached local volume fails, if the destination does not have a volume with the same name."
  ! lxc_remote copy l1:c1 l2: || false

  echo "==> Check that moving a container with attached local volume fails, if the destination does not have a volume with the same name."
  ! lxc_remote move l1:c1 l2: || false

  echo "==> Copy the volume."
  lxc_remote storage volume copy l1:dir/vol1 l2:dir/vol1

  echo "==> Check that copying a container with attached local volume succeeds, if the destination has a volume with the same name."
  lxc_remote copy l1:c1 l2:

  echo "==> Check that moving a container with attached local volume succeeds, if the destination has a volume with the same name."
  lxc_remote move l2:c1 l1:c2

  echo "==> Clean up the containers and local volumes."
  lxc_remote delete -f l1:c1 l1:c2
  lxc_remote storage volume delete l1:dir vol1
  lxc_remote storage volume delete l2:dir vol1

  # Test VM Migration.
  if [ "${LXD_VM_TESTS}" = "0" ]; then
    echo "==> SKIP: VM tests are disabled"
  elif [ "${LXD_TMPFS:-0}" = "1" ] && ! runsMinimumKernel 6.6; then
    echo "==> SKIP: QEMU requires direct-io support which requires a kernel >= 6.6 for tmpfs support (LXD_TMPFS=${LXD_TMPFS})"
  else
    echo "==> Test VM migration with attached local volumes."

    echo "==> Create a volume to attach to VM."
    lxc_remote storage volume create l1:dir vol1 size=1MiB

    echo "==> Create a VM to test migration with attached local volume."
    lxc_remote init --vm --empty l1:v1 -c limits.memory=128MiB -d "${SMALL_ROOT_DISK}"
    lxc_remote storage volume attach l1:dir vol1 v1 /files

    echo "==> Check that copying a VM with attached local volume fails, if the destination does not have a volume with the same name."
    ! lxc_remote copy l1:v1 l2: || false

    echo "==> Check that moving a VM with attached local volume fails, if the destination does not have a volume with the same name."
    ! lxc_remote move l1:v1 l2: || false

    echo "==> Copy the volume."
    lxc_remote storage volume copy l1:dir/vol1 l2:dir/vol1

    echo "==> Check that copying a VM with attached local volume succeeds, if the destination has a volume with the same name."
    lxc_remote copy l1:v1 l2:

    echo "==> Check that moving a VM with attached local volume succeeds, if the destination has a volume with the same name."
    lxc_remote move l2:v1 l1:v2

    echo "==> Clean up the VMs and local volumes."
    lxc_remote delete -f l1:v1 l1:v2
    lxc_remote storage volume delete l1:dir vol1
    lxc_remote storage volume delete l2:dir vol1
  fi

  sub_test "Reject rsync migration of device nodes while allowing whiteouts and FIFOs"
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
  [ "$(stat -c '%u:%g %a' "${LXD2_DIR}/storage-pools/dir/containers/c-dev")" = "0:0 100" ]
  lxc_remote query "l2:/1.0/instances/c-dev/files?path=/root" | jq --exit-status 'any(. == "whiteout") and any(. == "pipe") and any(. == "abs-sym")'

  lxc_remote storage volume attach l2:dir vol-dev c-dev /mnt
  lxc_remote start l2:c-dev
  [ "$(lxc_remote exec l2:c-dev -- stat -c '%F %t:%T' /mnt/whiteout)" = "character special file 0:0" ]
  [ "$(lxc_remote exec l2:c-dev -- stat -c '%F' /mnt/pipe)" = "fifo" ]
  [ "$(lxc_remote exec l2:c-dev -- readlink /mnt/abs-sym)" = "/proc/self/mounts" ]
  [ "$(lxc_remote exec l2:c-dev -- readlink /root/abs-sym)" = "/proc/self/mounts" ]
  lxc_remote delete -f l1:c-dev l2:c-dev
  lxc_remote storage volume delete l1:dir vol-dev
  lxc_remote storage volume delete l2:dir vol-dev

  echo "==> Clean up the storage pool."
  lxc_remote storage delete l1:dir
  lxc_remote storage delete l2:dir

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
  lxc_remote delete l1:c1 l2:c1 -f

  lxc_remote project switch l1:default
  lxc_remote project delete l1:proj

  sub_test "Restricted project prevents pull mode migration"
  # Create a restricted project
  lxc_remote project create l1:restricted -c restricted=true -c restricted.devices.nic=allow
  lxc_remote profile show l1:default --project default | lxc_remote profile edit l1:default --project restricted

  # Create a test instance on l2 to migrate from
  lxc_remote init testimage l2:pull-source

  # Try to copy the instance from l2 to l1 restricted project with pull mode
  # This should fail because restricted projects don't allow pull mode migration
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc_remote copy l2:pull-source l1:pull-target --target-project restricted --mode=pull 2>&1 1>/dev/null || false)" = 'Error: Failed instance creation: Restricted projects are not allowed to use pull mode migration' ]

  # Try to move the instance from l2 to l1 restricted project with pull mode
  # This should also fail
 [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc_remote move l2:pull-source l1:pull-target --target-project restricted --mode=pull 2>&1 1>/dev/null || false)" = 'Error: Failed instance creation: Restricted projects are not allowed to use pull mode migration' ]

  # Verify that push mode and relay mode are allowed (they should work)
  lxc_remote copy l2:pull-source l1:pull-target-push --target-project restricted --mode=push
  lxc_remote delete l1:pull-target-push --project restricted

  lxc_remote copy l2:pull-source l1:pull-target-relay --target-project restricted --mode=relay
  lxc_remote delete l1:pull-target-relay --project restricted

  # Clean up instance
  lxc_remote delete l2:pull-source

  # Wait for running migration operations on a remote to finish after a failed copy or refresh.
  # In push/relay mode, the CLI can return the source error before the target finishes unwinding
  # its server-side operation lock (or vice versa for relay sources).
  wait_for_migration_ops() {
    local remote="$1"
    local description="$2"
    local op_ids op_id

    read -r -a op_ids <<< "$(lxc_remote query "${remote}:/1.0/operations?recursion=1&all-projects=true" | jq --exit-status --raw-output --arg desc "${description}" '[.running[]? | select(.description == $desc) | .id] | join(" ")')"
    for op_id in "${op_ids[@]}"; do
      lxc_remote query "${remote}:/1.0/operations/${op_id}/wait?timeout=30" > /dev/null || true
    done
  }

  # The snapshot check does not depend on the storage driver, so run it once.
  if [ "${lxd_backend}" = "dir" ]; then
    sub_test "Restricted project refuses a received snapshot with forbidden config"
    # A restricted project blocks snapshots by default, which would refuse the copy before its config is checked.
    lxc_remote project set l1:restricted restricted.snapshots=allow

    # Snapshot a privileged instance, then clear the live config so only the snapshot carries it.
    lxc_remote init --empty l2:snap-source
    lxc_remote config set l2:snap-source security.privileged=true
    lxc_remote snapshot l2:snap-source snap0
    lxc_remote config unset l2:snap-source security.privileged

    # The live instance is now unprivileged, but snap0 still carries "security.privileged".
    # Pushing into the restricted project must refuse the snapshot, not record it unchecked.
    ! lxc_remote copy l2:snap-source l1:snap-target --target-project restricted --mode=push || false
    wait_for_migration_ops l1 "Creating instance"
    ! lxc_remote info l1:snap-target --project restricted || false

    # The client shows the error of the source, so read the refusal from the log of the target.
    grep -F 'Snapshot \"snap-target/snap0\" cannot be placed in project \"restricted\": Invalid value \"true\" for config \"security.privileged\" on container \"snap-target/snap0\" of project \"restricted\": Privileged containers are forbidden' "${LXD_DIR}/lxd.log"

    # A snapshot with permitted config does not count against the instance limit of the project.
    lxc_remote delete l2:snap-source/snap0
    lxc_remote snapshot l2:snap-source snap0
    lxc_remote project set l1:restricted limits.containers=1
    lxc_remote copy l2:snap-source l1:snap-target --target-project restricted --mode=push
    lxc_remote info l1:snap-target --project restricted | grep -wF snap0
    lxc_remote delete l1:snap-target --project restricted
    lxc_remote project unset l1:restricted limits.containers
    lxc_remote project unset l1:restricted restricted.snapshots
    lxc_remote delete l2:snap-source
  fi

  sub_test "Restricted project prevents pull mode volume migration"

  # Create a test volume on l2 to migrate from
  lxc_remote storage volume create l2:"$remote_pool2" pull-vol-source size="${minimal_size}"

  # Try to copy the volume from l2 to l1 restricted project with pull mode
  # This should fail because restricted projects don't allow pull mode migration
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc_remote storage volume copy l2:"$remote_pool2"/pull-vol-source l1:"$remote_pool1"/pull-vol-target --target-project restricted --mode=pull 2>&1 1>/dev/null || false)" = 'Error: Failed storage volume creation: Restricted projects are not allowed to use pull mode migration' ]

  # Try to move the volume from l2 to l1 restricted project with pull mode
  # This should also fail
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc_remote storage volume move l2:"$remote_pool2"/pull-vol-source l1:"$remote_pool1"/pull-vol-target --target-project restricted --mode=pull 2>&1 1>/dev/null || false)" = 'Error: Failed storage volume creation: Restricted projects are not allowed to use pull mode migration' ]

  # Verify that push mode and relay mode are allowed (they should work)
  lxc_remote storage volume copy l2:"$remote_pool2"/pull-vol-source l1:"$remote_pool1"/pull-vol-push --target-project restricted --mode=push
  lxc_remote storage volume delete l1:"$remote_pool1" pull-vol-push --project restricted

  lxc_remote storage volume copy l2:"$remote_pool2"/pull-vol-source l1:"$remote_pool1"/pull-vol-relay --target-project restricted --mode=relay
  lxc_remote storage volume delete l1:"$remote_pool1" pull-vol-relay --project restricted

  sub_test "Restricted project prevents push mode migration from the source"

  # Push mode makes the source server connect to a client-chosen target URL, so a restricted
  # project that owns the source instance, snapshot or custom volume must not be allowed to use it.
  lxc_remote project set l1:restricted restricted.snapshots=allow
  lxc_remote init --empty l1:push-src --project restricted
  lxc_remote snapshot l1:push-src --project restricted
  lxc_remote storage volume create l1:"$remote_pool1" push-vol-src size="${minimal_size}" --project restricted
  lxc_remote storage volume snapshot l1:"$remote_pool1" push-vol-src --project restricted

  # The restricted project exists only on l1, so --target-project default keeps the destination on l2 in a
  # project that exists. Otherwise the push fails on l2 before it reaches the source restriction on l1. Each
  # copy uses a distinct destination name, because a rejected push can leave its destination pending until it
  # times out.
  push_err="$(lxc_remote copy l1:push-src l2:push-dst --project restricted --target-project default --mode=push 2>&1 || true)"
  echo "${push_err}" | grep -qF "Restricted projects are not allowed to use push mode migration"
  push_err="$(lxc_remote copy l1:push-src/snap0 l2:push-dst-snap --project restricted --target-project default --mode=push 2>&1 || true)"
  echo "${push_err}" | grep -qF "Restricted projects are not allowed to use push mode migration"
  push_err="$(lxc_remote storage volume copy l1:"$remote_pool1"/push-vol-src l2:"$remote_pool2"/push-vol-dst --project restricted --target-project default --mode=push 2>&1 || true)"
  echo "${push_err}" | grep -qF "Restricted projects are not allowed to use push mode migration"
  push_err="$(lxc_remote storage volume copy l1:"$remote_pool1"/push-vol-src/snap0 l2:"$remote_pool2"/push-vol-dst-snap --project restricted --target-project default --mode=push 2>&1 || true)"
  echo "${push_err}" | grep -qF "Restricted projects are not allowed to use push mode migration"

  # A cluster link to the target allows the push, because the server admin configured the destination.
  link_token="$(LXD_DIR="${lxd2_dir}" lxc cluster link create l1 --quiet)"
  lxc cluster link create l2 --token "${link_token}"
  lxc_remote copy l1:push-src l2:push-dst-link --project restricted --target-project default --mode=push
  lxc_remote delete l2:push-dst-link
  lxc cluster link delete l2
  LXD_DIR="${lxd2_dir}" lxc cluster link delete l1

  # Relay mode keeps the source server from connecting out, because the client moves the data.
  lxc_remote copy l1:push-src l2:push-dst-relay --project restricted --target-project default --mode=relay
  lxc_remote delete l2:push-dst-relay

  lxc_remote delete l1:push-src --project restricted
  lxc_remote storage volume delete l1:"$remote_pool1" push-vol-src --project restricted

  # Clean up volume and restricted project
  lxc_remote storage volume delete l2:"$remote_pool2" pull-vol-source
  lxc_remote project delete l1:restricted

  sub_test "Restricted TLS client cannot push a shared custom volume of the default project"

  # A project without features.storage.volumes shares the custom volumes of the default project with a TLS client
  # that is restricted to that project. The client reaches a shared volume only through its own project, and the
  # restriction of that project applies to the push.
  lxc_remote project create l1:restricted-shared -c features.storage.volumes=false -c restricted=true
  lxc_remote storage volume create l1:"$remote_pool1" push-vol-shared size="${minimal_size}"

  local restricted_conf
  restricted_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  token="$(lxc config trust add --name push-restricted --quiet --restricted --projects restricted-shared)"
  LXD_CONF="${restricted_conf}" lxc_remote remote add l1 "${LXD_ADDR}" --token "${token}"
  token="$(LXD_DIR="${lxd2_dir}" lxc config trust add --name push-restricted --quiet)"
  LXD_CONF="${restricted_conf}" lxc_remote remote add l2 "$(< "${lxd2_dir}/lxd.addr")" --token "${token}"

  # The default project is not in the project list of the client, so a request that names it is refused.
  push_err="$(LXD_CONF="${restricted_conf}" lxc_remote storage volume copy l1:"$remote_pool1"/push-vol-shared l2:"$remote_pool2"/push-vol-shared-dst-default --project default --mode=push 2>&1 || true)"
  echo "${push_err}" | grep -qF "Certificate is restricted"
  push_err="$(LXD_CONF="${restricted_conf}" lxc_remote storage volume copy l1:"$remote_pool1"/push-vol-shared l2:"$remote_pool2"/push-vol-shared-dst-restricted --project restricted-shared --target-project default --mode=push 2>&1 || true)"
  echo "${push_err}" | grep -qF "Restricted projects are not allowed to use push mode migration"

  # When the client project is not restricted, the same client can push the shared volume.
  lxc_remote project set l1:restricted-shared restricted=false
  LXD_CONF="${restricted_conf}" lxc_remote storage volume copy l1:"$remote_pool1"/push-vol-shared l2:"$remote_pool2"/push-vol-shared-dst --project restricted-shared --target-project default --mode=push
  lxc_remote storage volume delete l2:"$remote_pool2" push-vol-shared-dst

  lxc config trust remove "$(cert_fingerprint "${restricted_conf}/client.crt")"
  LXD_DIR="${lxd2_dir}" lxc config trust remove "$(cert_fingerprint "${restricted_conf}/client.crt")"
  rm -rf "${restricted_conf}"
  lxc_remote storage volume delete l1:"$remote_pool1" push-vol-shared
  lxc_remote project delete l1:restricted-shared

  sub_test "Migration request refuses a source instance name"
  # The source instance can be set for a migration only during cluster move.
  local source_err
  source_err="$(! CLIENT_DEBUG="" SHELL_TRACING="" lxc_remote query l1:/1.0/instances -X POST -d '{"name": "named-source", "source": {"type": "migration", "mode": "push", "source": "other"}}' 2>&1 || echo fail)"
  grep -F "Cannot specify a source instance for a migration" <<< "${source_err}"
  ! lxc_remote info l1:named-source || false

  sub_test "Restricted project blocks snapshots arriving through migration"
  # The migration receive paths create a record per received snapshot, so they must enforce
  # restricted.snapshots=block the same way the copy and move paths do.
  # Low level config is allowed so that a refresh keeps the instance's volatile.uuid, which a restricted
  # project otherwise strips from a migration request.
  lxc_remote project create l1:no-snapshots -c restricted=true -c restricted.devices.nic=allow -c restricted.containers.lowlevel=allow -c restricted.snapshots=block
  lxc_remote profile show l1:default --project default | lxc_remote profile edit l1:default --project no-snapshots

  lxc_remote init testimage l2:snap-source
  lxc_remote snapshot l2:snap-source snap0

  for mode in push relay; do
    ! lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode="${mode}" || false
    wait_for_migration_ops l1 "Creating instance"
    ! lxc_remote info l1:snap-target --project no-snapshots || false
  done

  # A relay source can outlive the failed copy, and the next migration of the same instance waits for it
  # and inherits its error, so wait for it to end before copying again.
  wait_for_migration_ops l2 "Migrating instance"

  # Copying the same instance without its snapshots must still be allowed, otherwise the
  # rejections above could be caused by some other restriction.
  lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode=push --instance-only
  lxc_remote delete l1:snap-target --project no-snapshots

  # A refresh deletes the target snapshots the source no longer has before receiving the missing ones,
  # so a rejected refresh must leave the target's existing snapshots in place.
  lxc_remote project set l1:no-snapshots restricted.snapshots=allow
  lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode=push
  lxc_remote project set l1:no-snapshots restricted.snapshots=block
  lxc_remote snapshot l2:snap-source snap1
  lxc_remote delete l2:snap-source/snap0
  # A push can report a closed data connection on the source. Check the target's reason for this refresh.
  local log_lines_before
  log_lines_before=$(wc -l < "${LXD_DIR}/lxd.log")
  if lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode=push --refresh; then
    echo "ERROR: Refresh with a new snapshot succeeded in a project that blocks snapshots"
    exit 1
  fi

  wait_for_migration_ops l1 "Creating instance"
  tail -n "+$((log_lines_before + 1))" "${LXD_DIR}/lxd.log" | grep -F 'Project \"no-snapshots\" does not allow for snapshot creation'
  lxc_remote config show l1:snap-target/snap0 --project no-snapshots > /dev/null
  ! lxc_remote config show l1:snap-target/snap1 --project no-snapshots || false

  # A source snapshot deleted and created again under the same name has a new creation date, so a refresh
  # must delete the target's snapshot of that name before it creates the record of the new one.
  lxc_remote project set l1:no-snapshots restricted.snapshots=allow
  lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode=push --refresh
  lxc_remote delete l2:snap-source/snap1
  sleep 1 # Snapshots are compared by creation date at second granularity.
  lxc_remote snapshot l2:snap-source snap1
  lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode=push --refresh
  [ "$(lxc_remote storage volume get --property "l2:${remote_pool2}" container/snap-source/snap1 created_at)" = "$(lxc_remote storage volume get --property "l1:${remote_pool1}" container/snap-target/snap1 created_at --project no-snapshots)" ]

  # The received snapshots are also checked against the other project restrictions before the target
  # snapshots are deleted, so a refresh refused for a forbidden snapshot must leave them in place too.
  lxc_remote config set l2:snap-source security.privileged=true
  lxc_remote snapshot l2:snap-source snap2
  lxc_remote config unset l2:snap-source security.privileged
  lxc_remote delete l2:snap-source/snap1
  ! lxc_remote copy l2:snap-source l1:snap-target --target-project no-snapshots --mode=push --refresh || false
  wait_for_migration_ops l1 "Creating instance"
  # The client shows the error of the source, so read the refusal from the log of the target.
  grep -F 'Snapshot \"snap-target/snap2\" cannot be placed in project \"no-snapshots\": Invalid value \"true\" for config \"security.privileged\"' "${LXD_DIR}/lxd.log"
  lxc_remote config show l1:snap-target/snap1 --project no-snapshots > /dev/null
  ! lxc_remote config show l1:snap-target/snap2 --project no-snapshots || false
  lxc_remote project set l1:no-snapshots restricted.snapshots=block
  lxc_remote delete l1:snap-target --project no-snapshots

  # Snapshots of attached custom volumes are received after the root volume, so an instance without
  # snapshots of its own must still be rejected when one of its volumes has one. The copy and move
  # commands have no flag for the disk volumes mode, so the push migration is driven through the API
  # the way the client does it: the target instance is created first and the source is then pointed
  # at the target operation.
  lxc_remote storage create l1:volpool dir
  lxc_remote storage create l2:volpool dir
  lxc_remote init testimage l2:vol-source
  lxc_remote storage volume create l2:volpool vol-snap
  lxc_remote storage volume attach l2:volpool vol-snap vol-source /mnt

  local target_cert
  target_cert="$(lxc_remote query l1:/1.0 | jq --exit-status '.environment.certificate')"

  # push_all_exclusive <instance_only> <refresh> pushes vol-source into the restricted project with all
  # its exclusively attached volumes and prints the finished target operation. The target request carries
  # the source's writable fields the way the client's copy does: the target checks the volume against the
  # devices, and a refresh applies the config, which must keep the volatile keys a copy leaves out.
  push_all_exclusive() {
    local target_req target_op op_id secrets source_op_id
    target_req="$(lxc_remote query l2:/1.0/instances/vol-source | jq --exit-status --compact-output --argjson instance_only "$1" --argjson refresh "$2" '{name: "vol-target", type, architecture, config: (if $refresh then .config else (.config | with_entries(select((.key | startswith("volatile.") | not) or .key == "volatile.base_image"))) end), devices, ephemeral, profiles, stateful, description, source: {type: "migration", mode: "push", disk_volumes_mode: "all-exclusive", instance_only: $instance_only, refresh: $refresh}}')"
    target_op="$(lxc_remote query l1:"/1.0/instances?project=no-snapshots" -X POST -d "${target_req}")"
    op_id="$(jq --exit-status --raw-output '.id' <<< "${target_op}")"
    secrets="$(jq --exit-status --compact-output '.metadata | with_entries(select(.value | type == "string"))' <<< "${target_op}")"
    source_op_id="$(lxc_remote query l2:/1.0/instances/vol-source -X POST -d '{"migration": true, "disk_volumes_mode": "all-exclusive", "instance_only": '"$1"', "target": {"operation": "https://'"${LXD_ADDR}"'/1.0/operations/'"${op_id}"'", "certificate": '"${target_cert}"', "secrets": '"${secrets}"'}}' | jq --exit-status --raw-output '.id')"
    lxc_remote query l1:"/1.0/operations/${op_id}/wait?timeout=120"

    # The source operation ends on its own once the target closes the connection, but the source
    # instance stays busy until it does.
    lxc_remote query l2:"/1.0/operations/${source_op_id}/wait?timeout=120" > /dev/null
  }

  # With no snapshot on either side there is nothing to refuse, so the volume must arrive even though
  # snapshots were requested.
  push_all_exclusive false false | jq --exit-status '.status == "Success"'
  lxc_remote query l1:"/1.0/storage-pools/volpool/volumes/custom/vol-snap/snapshots?project=no-snapshots" | jq --exit-status 'length == 0'
  lxc_remote delete l1:vol-target --project no-snapshots
  lxc_remote storage volume delete l1:volpool vol-snap --project no-snapshots

  lxc_remote storage volume snapshot l2:volpool vol-snap snap0
  push_all_exclusive false false | jq --exit-status '.status == "Failure" and (.err | contains("does not allow for snapshot creation"))'
  ! lxc_remote info l1:vol-target --project no-snapshots || false
  ! lxc_remote storage volume show l1:volpool vol-snap --project no-snapshots || false

  # Without snapshots the same volume must still arrive, otherwise the rejection above could be caused
  # by some other restriction.
  push_all_exclusive true false | jq --exit-status '.status == "Success"'
  lxc_remote query l1:"/1.0/storage-pools/volpool/volumes/custom/vol-snap/snapshots?project=no-snapshots" | jq --exit-status 'length == 0'

  # A refresh deletes the extra instance snapshots on the target before the root volume is received and
  # the extra volume snapshots before the volume is received, so a rejected refresh must leave both in
  # place.
  lxc_remote project set l1:no-snapshots restricted.snapshots=allow
  push_all_exclusive false true | jq --exit-status '.status == "Success"'
  lxc_remote storage volume show l1:volpool vol-snap/snap0 --project no-snapshots > /dev/null
  lxc_remote snapshot l1:vol-target extra --project no-snapshots
  lxc_remote project set l1:no-snapshots restricted.snapshots=block
  lxc_remote storage volume snapshot l2:volpool vol-snap snap1
  lxc_remote storage volume delete l2:volpool vol-snap/snap0
  push_all_exclusive false true | jq --exit-status '.status == "Failure" and (.err | contains("does not allow for snapshot creation"))'
  lxc_remote config show l1:vol-target/extra --project no-snapshots > /dev/null
  lxc_remote storage volume show l1:volpool vol-snap/snap0 --project no-snapshots > /dev/null
  ! lxc_remote storage volume show l1:volpool vol-snap/snap1 --project no-snapshots || false

  # A custom volume migrated on its own is received by the storage volume sink, which has its own
  # receive path.
  lxc_remote storage volume create l2:volpool vol-alone
  lxc_remote storage volume snapshot l2:volpool vol-alone snap0

  for mode in push relay; do
    ! lxc_remote storage volume copy l2:volpool/vol-alone l1:volpool/vol-alone --target-project no-snapshots --mode="${mode}" || false
    ! lxc_remote storage volume show l1:volpool vol-alone --project no-snapshots || false
  done

  lxc_remote storage volume copy l2:volpool/vol-alone l1:volpool/vol-alone --target-project no-snapshots --mode=push --volume-only
  lxc_remote query l1:"/1.0/storage-pools/volpool/volumes/custom/vol-alone/snapshots?project=no-snapshots" | jq --exit-status 'length == 0'
  lxc_remote storage volume delete l1:volpool vol-alone --project no-snapshots

  lxc_remote project set l1:no-snapshots restricted.snapshots=allow
  lxc_remote storage volume copy l2:volpool/vol-alone l1:volpool/vol-alone --target-project no-snapshots --mode=push
  lxc_remote project set l1:no-snapshots restricted.snapshots=block
  lxc_remote storage volume snapshot l2:volpool vol-alone snap1
  lxc_remote storage volume delete l2:volpool vol-alone/snap0
  # In push mode the client reports the source operation, which fails on its data connection before it
  # reads the target's error, so relay mode is used to read the target's error.
  local refresh_err
  refresh_err="$(! CLIENT_DEBUG="" SHELL_TRACING="" lxc_remote storage volume copy l2:volpool/vol-alone l1:volpool/vol-alone --target-project no-snapshots --mode=relay --refresh 2>&1 || echo fail)"
  grep -F "does not allow for snapshot creation" <<< "${refresh_err}"
  lxc_remote storage volume show l1:volpool vol-alone/snap0 --project no-snapshots > /dev/null
  ! lxc_remote storage volume show l1:volpool vol-alone/snap1 --project no-snapshots || false

  lxc_remote storage volume delete l1:volpool vol-alone --project no-snapshots
  lxc_remote storage volume delete l2:volpool vol-alone
  lxc_remote delete l1:vol-target --project no-snapshots
  lxc_remote storage volume delete l1:volpool vol-snap --project no-snapshots
  lxc_remote delete l2:vol-source
  lxc_remote storage volume delete l2:volpool vol-snap
  lxc_remote storage delete l1:volpool
  lxc_remote storage delete l2:volpool

  lxc_remote delete l2:snap-source
  lxc_remote project delete l1:no-snapshots

  # Check migration with invalid snapshot config (disks attached with missing source pool and source path).
  lxc_remote init testimage l1:c1
  lxc_remote storage create l1:dir dir
  lxc_remote storage volume create l1:dir vol1 size=1MiB
  lxc_remote storage volume attach l1:dir vol1 c1 /mnt
  mkdir "$LXD_DIR/testvol2"
  lxc_remote config device add l1:c1 vol2 disk source="$LXD_DIR/testvol2" path=/vol2
  lxc_remote snapshot l1:c1 # Take snapshot with disk devices still attached.
  lxc_remote config device remove c1 vol1
  lxc_remote config device remove c1 vol2
  rmdir "$LXD_DIR/testvol2"
  lxc_remote copy l1:c1 l2:
  lxc_remote info l2:c1 | grep -wF snap0
  lxc_remote delete l1:c1 l2:c1
  lxc_remote storage volume delete l1:dir vol1
  lxc_remote storage delete l1:dir

  # Test optimized refresh
  lxc_remote init testimage l1:c1
  echo test | lxc_remote file push - l1:c1/tmp/foo
  lxc_remote copy l1:c1 l2:c1
  lxc_remote file pull l2:c1/tmp/foo .
  lxc_remote snapshot l1:c1
  echo test | lxc_remote file push - l1:c1/tmp/bar
  lxc_remote copy l1:c1 l2:c1 --refresh
  lxc_remote start l2:c1
  lxc_remote file pull l2:c1/tmp/foo .
  lxc_remote file pull l2:c1/tmp/bar .
  lxc_remote stop l2:c1 -f

  lxc_remote restore l2:c1 snap0
  lxc_remote start l2:c1
  lxc_remote file pull l2:c1/tmp/foo .
  ! lxc_remote file pull l2:c1/tmp/bar . || false
  lxc_remote stop l2:c1 -f

  rm foo bar

  lxc_remote delete l1:c1 l2:c1

  lxc_remote init testimage l1:c1
  # This creates snap0
  lxc_remote snapshot l1:c1
  # This creates snap1
  lxc_remote snapshot l1:c1
  lxc_remote copy l1:c1 l2:c1
  # This creates snap2
  lxc_remote snapshot l1:c1

  # Delete first snapshot from target
  lxc_remote delete l2:c1/snap0

  # Refresh
  lxc_remote copy l1:c1 l2:c1 --refresh

  lxc_remote delete l1:c1 l2:c1

  # In this scenario the source LXD server used to crash due to a missing slice check.
  # Let's test this to make sure it doesn't happen again.
  lxc_remote init testimage l1:c1
  lxc_remote copy l1:c1 l2:c1
  lxc_remote snapshot l1:c1
  lxc_remote snapshot l1:c1

  lxc_remote copy l1:c1 l2:c1 --refresh
  lxc_remote copy l1:c1 l2:c1 --refresh

  lxc_remote delete l1:c1 l2:c1

  # On btrfs, this used to cause a failure because btrfs couldn't find the parent subvolume.
  lxc_remote init testimage l1:c1
  lxc_remote copy l1:c1 l2:c1
  lxc_remote snapshot l1:c1
  lxc_remote copy l1:c1 l2:c1 --refresh
  lxc_remote snapshot l1:c1
  lxc_remote copy l1:c1 l2:c1 --refresh

  lxc_remote delete l1:c1 l2:c1

  # On btrfs, this used to cause a failure because snap10 was used as the parent of snap2, as it comes first in the
  # order of names, although the target did not have it yet.
  lxc_remote init testimage l1:c1
  lxc_remote snapshot l1:c1 snap0
  lxc_remote copy l1:c1 l2:c1
  lxc_remote snapshot l1:c1 snap2
  lxc_remote snapshot l1:c1 snap10
  lxc_remote copy l1:c1 l2:c1 --refresh
  lxc_remote query l2:/1.0/instances/c1/snapshots | jq --exit-status 'length == 3'

  lxc_remote delete l1:c1 l2:c1

  # On zfs, this used to crash due to a websocket read issue.
  lxc launch testimage c1
  lxc snapshot c1
  lxc copy c1 l2:c1 --stateless
  lxc copy c1 l2:c1 --stateless --refresh

  lxc_remote delete -f l1:c1 l2:c1

  # On zfs, refreshing a clone (no shared snapshots) via pull mode used to fail because
  # zfs receive cannot overwrite a clone with a full stream.
  sub_test "Refresh ZFS clone via pull mode succeeds when no shared snapshots exist"
  # c1 on l1 is created as a ZFS clone of the image snapshot.
  lxc_remote init testimage l1:c1
  # Copy c1 to l2 — l2:c1 is also a ZFS clone.
  lxc_remote copy l1:c1 l2:c1 --refresh
  # Pull c1 back from l2 to l1 with refresh. Since c1 on l1 has no snapshots,
  # there are no shared snapshots with l2:c1, so a full ZFS stream is used.
  # The existing l1:c1 clone must be deleted first or zfs receive fails.
  lxc_remote copy l2:c1 l1:c1 --refresh --mode=pull
  # Cleanup
  lxc_remote delete l1:c1 l2:c1

  # migrate ISO custom volumes
  truncate -s 8MiB foo.iso
  lxc storage volume import l1:"${pool}" ./foo.iso iso1
  lxc storage volume copy l1:"${pool}"/iso1 l2:"${remote_pool}"/iso1

  [ "$(lxc storage volume get --property l2:"${remote_pool}" iso1 content_type)" = "iso" ]
  lxc storage volume move l1:"${pool}"/iso1 l2:"${remote_pool}"/iso2
  [ "$(lxc storage volume get --property l2:"${remote_pool}" iso2 content_type)" = "iso" ]
  ! lxc storage volume show l1:"${pool}" iso1 || false

  lxc storage volume delete l2:"${remote_pool}" iso1
  lxc storage volume delete l2:"${remote_pool}" iso2
  rm -f foo.iso

  echo "==> Test container live migration (not supported)"
  lxc_remote launch testimage l1:migratee -c raw.lxc=lxc.console.path=none

  # Stateful stop is not supported for containers.
  ! lxc_remote stop --stateful l1:migratee || false

  # Stateful snapshots are not supported for containers.
  ! lxc_remote snapshot --stateful l1:migratee || false

  # Take stateless snapshot.
  lxc_remote snapshot l1:migratee

  # Check container isn't frozen.
  lxc_remote exec l1:migratee -- ls

  # Live migration is not supported for containers.
  ! lxc_remote move l1:migratee l2:migratee || false

  # Test stateless move of running container with snapshot.
  lxc_remote move --stateless l1:migratee l2:migratee

  # Test stateless copies
  lxc_remote copy --stateless l2:migratee/snap0 l1:migratee-new-name

  # Cleanup
  lxc_remote delete --force l2:migratee l1:migratee-new-name

  sub_test "Migration refuses an oversized control message"

  # The peer sends one control message larger than the migration read limit. The
  # source daemon must refuse it instead of reading it whole, and stay healthy.
  lxc init testimage oversized
  lxd-client migrate-oversized oversized | grep -xF "Oversized migration message rejected by the size limit; daemon healthy"

  # The daemon still serves the API after the refusal.
  lxc info oversized >/dev/null
  lxc delete oversized
}

# migration_secrets checks that the websocket secrets of a migration operation reach only the creator of the operation.
migration_secrets() {
  sub_test "Migration websocket secrets stay out of events and operation queries"

  lxc_remote init testimage l1:secrets

  local monfile="${TEST_DIR}/migration-secrets.jsonl"
  lxc_monitor_start "${monfile}" --type=operation --format=json
  local mon_pid="${LXC_MONITOR_PID}"

  # The create response carries the connection secrets to the creator.
  local created op_id
  created="$(lxc query -X POST /1.0/instances/secrets -d '{"migration": true}')"
  op_id="$(echo "${created}" | jq --exit-status -r '.id')"
  echo "${created}" | jq --exit-status '.class == "websocket" and (.metadata.control | type == "string") and (.metadata.fs | type == "string")'

  # Operation queries and operation events do not carry the secrets.
  secrets_check_operation "${op_id}" "${monfile}" '["control","fs","criu"]'

  # The source waits 10 seconds for a control connection that never comes. Cancel the operation when it still runs,
  # then wait for it to end.
  lxc query -X DELETE "/1.0/operations/${op_id}" || true
  lxc query "/1.0/operations/${op_id}/wait?timeout=30" > /dev/null || true
  kill_go_proc "${mon_pid}" || true
  rm -f "${monfile}"
  lxc_remote delete l1:secrets
}

# test_migration_device_node checks that device nodes received through migration are rejected.
test_migration_device_node() {
  local LXD2_DIR LXD2_ADDR pool1 pool2 token mode out rejected lxd_backend lxd2_backend files lockedPath locked

  # Optimized transfers (and hosts without AppArmor) reject device nodes in the security scan, but the AppArmor
  # profile of the rsync receiver denies CAP_MKNOD, so rsync fails first when creating them.
  rejected='Untrusted file tree contains device node|mknod ".*devnode" failed: Operation not permitted'

  lxd_backend="$(storage_backend "${LXD_DIR}")"

  ensure_import_testimage

  LXD2_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR="$(< "${LXD2_DIR}/lxd.addr")"
  LXD_DIR="${LXD2_DIR}" ensure_import_testimage

  # With LXD_BACKEND=random the target may use another backend than the source, in which case the transfer is not
  # optimized. Device nodes must be rejected either way, but some of the ways a rejected transfer is cleaned up
  # depend on the backend of the target.
  lxd2_backend="$(storage_backend "${LXD2_DIR}")"

  token="$(lxc config trust add --name foo -q)"
  lxc_remote remote add l1 "${LXD_ADDR}" --token "${token}"
  token="$(LXD_DIR="${LXD2_DIR}" lxc config trust add --name foo -q)"
  lxc_remote remote add l2 "${LXD2_ADDR}" --token "${token}"

  pool1="lxdtest-$(basename "${LXD_DIR}")"
  pool2="lxdtest-$(basename "${LXD2_DIR}")"

  # Device nodes are created from within a privileged container, in both its root disk and a custom volume.
  # The custom volume is only attached while writing to it, as the target does not have the source pool.
  lxc_remote init testimage l1:c1 -d "${SMALL_ROOT_DISK}" -c security.privileged=true
  lxc_remote storage volume create "l1:${pool1}" vol1 size=1MiB

  sub_test "Copy volumes containing whiteouts but no device nodes"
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

  # Plant the device nodes.
  lxc_remote storage volume attach "l1:${pool1}" vol1 c1 /mnt
  lxc_remote start l1:c1
  lxc_remote exec l1:c1 -- mknod /root/devnode c 1 3
  lxc_remote exec l1:c1 -- mknod /mnt/devnode c 1 3
  lxc_remote stop -f l1:c1
  lxc_remote storage volume detach "l1:${pool1}" vol1 c1

  for mode in pull push relay; do
    sub_test "Reject copying an instance containing a device node in ${mode} mode"
    if out="$(lxc_remote copy l1:c1 l2:c3 --instance-only --mode="${mode}" 2>&1)"; then
      echo "ERROR: Copying an instance with a device node in ${mode} mode unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -E "${rejected}"
    if lxc_remote info l2:c3 > /dev/null 2>&1; then
      echo "ERROR: Instance c3 unexpectedly exists after a rejected copy" >&2
      exit 1
    fi

    sub_test "Reject copying a custom volume containing a device node in ${mode} mode"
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

  sub_test "Reject moving an instance containing a device node"
  if lxc_remote move l1:c1 l2:c3 --instance-only; then
    echo "ERROR: Moving an instance with a device node unexpectedly succeeded" >&2
    exit 1
  fi

  lxc_remote info l1:c1 > /dev/null
  if lxc_remote info l2:c3 > /dev/null 2>&1; then
    echo "ERROR: Instance c3 unexpectedly exists after a rejected move" >&2
    exit 1
  fi

  sub_test "Leave no device nodes in the target when refreshing an instance is rejected"
  echo target > "${TEST_DIR}/target-marker"
  lxc_remote file push "${TEST_DIR}/target-marker" l2:c2/root/target-marker
  if out="$(lxc_remote copy l1:c1 l2:c2 --refresh --instance-only 2>&1)"; then
    echo "ERROR: Refreshing an instance with a device node unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -E "${rejected}"
  files="$(lxc_remote query "l2:/1.0/instances/c2/files?path=/root")"
  echo "${files}" | jq --exit-status 'all(. != "devnode") and any(. == "target-marker")'

  sub_test "Leave no device nodes in the target when refreshing a custom volume is rejected"
  lxc_remote storage volume create "l2:${pool2}" vol2 size=1MiB
  lxc_remote storage volume attach "l2:${pool2}" vol2 c2 /mnt
  lxc_remote start l2:c2
  lxc_remote exec l2:c2 -- touch /mnt/target-marker
  lxc_remote stop -f l2:c2
  lxc_remote storage volume detach "l2:${pool2}" vol2 c2
  if out="$(lxc_remote storage volume copy "l1:${pool1}/vol1" "l2:${pool2}/vol2" --volume-only --refresh 2>&1)"; then
    echo "ERROR: Refreshing a custom volume with a device node unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -E "${rejected}"
  lxc_remote storage volume attach "l2:${pool2}" vol2 c2 /mnt
  lxc_remote start l2:c2
  files="$(lxc_remote exec l2:c2 -- ls -A /mnt)"
  if echo "${files}" | grep -xF devnode; then
    echo "ERROR: Device node unexpectedly remains in the refreshed custom volume" >&2
    exit 1
  fi

  echo "${files}" | grep -xF target-marker

  lxc_remote delete -f l2:c2
  lxc_remote storage volume delete "l2:${pool2}" vol2
  rm "${TEST_DIR}/target-marker"

  if [ "${lxd_backend}" = "zfs" ]; then
    # Refreshing with snapshots uses ZFS send when the target is also ZFS. A device node in an immutable directory
    # cannot be removed from such a target, as ZFS send preserves the flag. c-imm2 shares no snapshot with the
    # source, so it gets a full stream. Other targets receive the instance through rsync, which rejects it.
    lxc_remote init testimage l1:c-imm -d "${SMALL_ROOT_DISK}" -c security.privileged=true
    lxc_remote copy l1:c-imm l2:c-imm2
    lxc_remote snapshot l1:c-imm snap0
    lxc_remote copy l1:c-imm l2:c-imm
    lxc_remote start l1:c-imm
    lockedPath="${LXD_DIR}/storage-pools/${pool1}/containers/c-imm/rootfs/root/locked"
    mkdir "${lockedPath}"
    mknod "${lockedPath}/devnode" c 1 3
    chattr +i "${lockedPath}"
    lxc_remote stop -f l1:c-imm

    sub_test "Roll back the target to the last common snapshot after a rejected refresh"
    if out="$(lxc_remote copy l1:c-imm l2:c-imm --refresh 2>&1)"; then
      echo "ERROR: Refreshing an instance with an immutable device node unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -E "${rejected}"
    lxc_remote query "l2:/1.0/instances/c-imm/files?path=/root" | jq --exit-status 'all(. != "locked")'

    sub_test "Reject refreshing an instance with an immutable device node and no common snapshot"
    if out="$(lxc_remote copy l1:c-imm l2:c-imm2 --refresh 2>&1)"; then
      echo "ERROR: Refreshing an instance with an immutable device node unexpectedly succeeded" >&2
      exit 1
    fi

    if [ "${lxd2_backend}" = "zfs" ]; then
      # The device node cannot be removed from the target, so its volume is deleted.
      echo "${out}" | grep -F 'deleted received volume as its untrusted content could not be removed'
      if lxc_remote query "l2:/1.0/instances/c-imm2/files?path=/root" > /dev/null 2>&1; then
        echo "ERROR: Target instance c-imm2 is unexpectedly readable after its volume was deleted" >&2
        exit 1
      fi
    else
      echo "${out}" | grep -E "${rejected}"
      lxc_remote query "l2:/1.0/instances/c-imm2/files?path=/root" | jq --exit-status 'all(. != "locked")'
    fi

    lxc_remote delete l1:c-imm l2:c-imm l2:c-imm2
  fi

  # A disallowed metadata entry in an immutable directory cannot be removed from the target once received.
  # Optimized transfers preserve the flag, so the target must be rolled back or left untouched. Where the
  # filesystem does not support the flag, the entry is still checked for.
  lxc_remote init testimage l1:c-meta -d "${SMALL_ROOT_DISK}"
  lxc_remote snapshot l1:c-meta snap0
  lxc_remote copy l1:c-meta l2:c-meta
  lxc_remote start l1:c-meta
  lockedPath="${LXD_DIR}/storage-pools/${pool1}/containers/c-meta/templates"
  mkdir -p "${lockedPath}"
  ln -s /etc/shadow "${lockedPath}/evil.tpl"
  locked=false
  if chattr +i "${lockedPath}"; then
    locked=true
  fi

  lxc_remote stop -f l1:c-meta

  # The marker is created after the last common snapshot, so ZFS and Ceph RBD targets, which roll back to it,
  # discard it.
  echo target > "${TEST_DIR}/target-marker"
  lxc_remote file push "${TEST_DIR}/target-marker" l2:c-meta/root/target-marker
  rm "${TEST_DIR}/target-marker"

  sub_test "Leave no disallowed metadata entries in the target when refreshing an instance is rejected"
  if out="$(lxc_remote copy l1:c-meta l2:c-meta --refresh 2>&1)"; then
    echo "ERROR: Refreshing an instance with a symlinked template unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -F 'Instance metadata contained disallowed entries'
  if lxc_remote config template list l2:c-meta | grep -wF evil.tpl; then
    echo "ERROR: Symlinked template unexpectedly remains in the refreshed instance" >&2
    exit 1
  fi

  if [ "${lxd2_backend}" != "zfs" ] && [ "${lxd2_backend}" != "ceph" ]; then
    lxc_remote query "l2:/1.0/instances/c-meta/files?path=/root" | jq --exit-status 'any(. == "target-marker")'
  fi

  if [ "${locked}" = "true" ]; then
    lxc_remote start l1:c-meta
    chattr -i "${lockedPath}"
  fi

  lxc_remote delete -f l1:c-meta l2:c-meta

  if [ "${lxd_backend}" = "btrfs" ] || [ "${lxd_backend}" = "dir" ]; then
    # The disk image file of a btrfs or dir custom block volume is a file in the volume's mount path. The source
    # refuses to send it if it is a symlink. An optimized btrfs transfer receives it as part of the subvolume, and
    # the target rejects it.
    lxc_remote storage volume create "l1:${pool1}" blk1 --type=block size=1MiB
    ln -sf /etc/shadow "${LXD_DIR}/storage-pools/${pool1}/custom/default_blk1/root.img"

    sub_test "Reject copying a custom block volume whose disk image file is a symlink"
    if out="$(lxc_remote storage volume copy "l1:${pool1}/blk1" "l2:${pool2}/blk2" 2>&1)"; then
      echo "ERROR: Copying a custom block volume with a symlinked disk image file unexpectedly succeeded" >&2
      exit 1
    fi

    echo "${out}" | grep -E 'Metadata file "root.img" is not a regular file|root\.img": .*too many levels of symbolic links'
    if lxc_remote storage volume show "l2:${pool2}" blk2 > /dev/null 2>&1; then
      echo "ERROR: Custom volume blk2 unexpectedly exists after a rejected copy" >&2
      exit 1
    fi

    lxc_remote storage volume delete "l1:${pool1}" blk1
  fi

  # Remove the device nodes from the main volumes so that they are only present in the snapshots.
  lxc_remote snapshot l1:c1 snap0
  lxc_remote storage volume snapshot "l1:${pool1}" vol1 snap0
  lxc_remote storage volume attach "l1:${pool1}" vol1 c1 /mnt
  lxc_remote start l1:c1
  lxc_remote exec l1:c1 -- rm /root/devnode /mnt/devnode
  lxc_remote stop -f l1:c1
  lxc_remote storage volume detach "l1:${pool1}" vol1 c1

  sub_test "Reject copying an instance containing a device node in a snapshot"
  if out="$(lxc_remote copy l1:c1 l2:c3 2>&1)"; then
    echo "ERROR: Copying an instance with a device node in a snapshot unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -E "${rejected}"
  if lxc_remote info l2:c3 > /dev/null 2>&1; then
    echo "ERROR: Instance c3 unexpectedly exists after a rejected copy" >&2
    exit 1
  fi

  sub_test "Reject copying a custom volume containing a device node in a snapshot"
  if out="$(lxc_remote storage volume copy "l1:${pool1}/vol1" "l2:${pool2}/vol2" 2>&1)"; then
    echo "ERROR: Copying a custom volume with a device node in a snapshot unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${out}" | grep -E "${rejected}"
  if lxc_remote storage volume show "l2:${pool2}" vol2 > /dev/null 2>&1; then
    echo "ERROR: Custom volume vol2 unexpectedly exists after a rejected copy" >&2
    exit 1
  fi

  sub_test "Copy the volumes once the device nodes are removed"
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
