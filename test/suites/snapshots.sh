test_snapshots() {
  ensure_has_localhost_remote "${LXD_ADDR}"

  ensure_import_testimage

  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")
  snapshots "${lxd_backend}" "lxdtest-$(basename "${LXD_DIR}")"

  if [ "${lxd_backend}" = "lvm" ]; then
    pool="lxdtest-$(basename "${LXD_DIR}")-non-thinpool-lvm-snapshots"

    # Test that non-thinpool lvm backends work fine with snapshots.
    lxc storage create "${pool}" lvm lvm.use_thinpool=false volume.size="${DEFAULT_VOLUME_SIZE}"
    lxc profile device set default root pool "${pool}"

    snapshots "${lxd_backend}" "${pool}"

    lxc profile device set default root pool "lxdtest-$(basename "${LXD_DIR}")"

    lxc storage delete "${pool}"
  fi
}

snapshots() {
  local lxd_backend pool
  lxd_backend="$1"
  pool="$2"

  lxc init testimage foo -d "${SMALL_ROOT_DISK}"

  echo "Verify that / is not permitted in snapshots.pattern"
  lxc config set foo snapshots.pattern="/"
  SNAP_ERR="$(! lxc snapshot foo 2>&1)"
  echo "${SNAP_ERR}" | grep -xF 'Error: Invalid snapshot name: Cannot contain "/"'
  [ "$(lxc list -f csv -c S foo)" = "0" ]

  echo "Test pongo2 template restrictions"
  # XXX: using wordcount filter to avoid `\n` or other unexpected char.
  lxc config set foo snapshots.pattern='{% filter wordcount %}{% include \"/etc/hosts\" %}{% endfilter %}'
  SNAP_ERR="$(! lxc snapshot foo 2>&1)"
  echo "${SNAP_ERR}" | grep -F "Usage of tag 'include' is not allowed (sandbox restriction active)"
  [ "$(lxc list -f csv -c S foo)" = "0" ]
  lxc config unset foo snapshots.pattern

  lxc snapshot foo
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ -d "${LXD_DIR}/snapshots/foo/snap0" ]
  fi

  # Check if the snapshot has an UUID
  [ -n "$(lxc storage volume get "${pool}" container/foo/snap0 volatile.uuid)" ]

  # Check if the snapshot's UUID is different from the parent volume
  [ "$(lxc storage volume get "${pool}" container/foo/snap0 volatile.uuid)" != "$(lxc storage volume get "${pool}" container/foo volatile.uuid)" ]

  # Check if the snapshot's UUID can be modified
  ! lxc storage volume set "${pool}" container/foo/snap0 volatile.uuid "2d94c537-5eff-4751-95b1-6a1b7d11f849" || false

  # Check snapshot configuration editing
  # Test that only expires_at field can be modified for instance snapshots

  tmp_yaml=$(mktemp)
  ERROR_MSG='Error: Only "expires_at" field(s) can be modified for instance snapshots'

  # Test all non-editable properties.
  for field in name architecture config devices ephemeral profiles stateful created_at last_used_at; do
    lxc config show foo/snap0 > "$tmp_yaml"
    local value
    case $field in
      config|devices)
        value="{}"
        ;;
      profiles)
        value="[]"
        ;;
      ephemeral|stateful)
        value="true"
        ;;
      created_at|last_used_at)
        value="2024-01-01T00:00:00Z"
        ;;
      *)
        value="invalid-${field}"
        ;;
    esac

    # Drop nested lines under the replaced key so block-style YAML stays valid.
    awk -v f="$field" -v v="$value" '$0 ~ "^" f ":" {print f ": " v; skip=1; next} skip && /^[A-Za-z_][A-Za-z0-9_]*:/ {skip=0} skip {next} {print}' "$tmp_yaml" > "${tmp_yaml}.new"
    mv "${tmp_yaml}.new" "$tmp_yaml"

    local output
    if output="$(CLIENT_DEBUG="" SHELL_TRACING="" lxc config edit foo/snap0 < "$tmp_yaml" 2>&1)"; then
      false
    else
      echo "$output" | grep -xF "$ERROR_MSG"
    fi
  done
  rm "${tmp_yaml}"

  # Test that expires_at can be modified
  expiry_date=$(date -u -d '+1 day' '+%Y-%m-%dT%H:%M:%SZ')
  lxc config show foo/snap0 | sed "s/^expires_at:.*/expires_at: ${expiry_date}/" | lxc config edit foo/snap0
  lxc config show foo/snap0 | grep -xF "expires_at: ${expiry_date}"

  lxc snapshot foo
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ -d "${LXD_DIR}/snapshots/foo/snap1" ]
  fi

  lxc snapshot foo tester
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ -d "${LXD_DIR}/snapshots/foo/tester" ]
  fi

  # Create a snapshot with an expiry date specified in a YAML
  expiry_date_in_few_minutes=$(date -u -d '+10 minute' '+%Y-%m-%dT%H:%M:%SZ')
  lxc snapshot foo tester_yaml <<EOF
expires_at: ${expiry_date_in_few_minutes}
EOF
  # Check that the expiry date is set correctly
  lxc config show foo/tester_yaml | grep "expires_at: ${expiry_date_in_few_minutes}"
  # Delete the snapshot
  lxc delete foo/tester_yaml

  # Check if the instance with snapshots and non-default profile can be copied to a new project
  lxc profile create source-profile
  lxc profile add foo source-profile
  lxc project create test-project

  lxc copy foo foo --no-profiles -s "${pool}" --project default --target-project test-project
  [ "$(lxc list -f csv -c S --project test-project foo)" = "3" ]
  lxc delete --project=test-project foo

  lxc profile create target-profile --project=test-project
  lxc copy foo foo --profile=target-profile -s "${pool}" --target-project=test-project
  [ "$(lxc list -f csv -c S --project test-project foo)" = "3" ]
  lxc delete --project test-project foo

  lxc profile delete target-profile --project=test-project
  lxc profile remove foo source-profile
  lxc profile delete source-profile
  lxc project delete test-project

  lxc copy foo/tester foosnap1
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" != "lvm" ] && [ "${lxd_backend}" != "zfs" ] && [ "$lxd_backend" != "ceph" ]; then
    [ -d "${LXD_DIR}/containers/foosnap1/rootfs" ]
  fi

  lxc delete foo/snap0
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ ! -d "${LXD_DIR}/snapshots/foo/snap0" ]
  fi

  # test deleting multiple snapshots
  lxc snapshot foo snap2
  lxc snapshot foo snap3
  lxc delete foo/snap2 foo/snap3
  ! lxc info foo | grep -wF snap2 || false
  ! lxc info foo | grep -wF snap3 || false

  # no CLI for this, so we use the API directly (rename a snapshot)
  wait_for "${LXD_ADDR}" my_curl -X POST --fail-with-body -H 'Content-Type: application/json' "https://${LXD_ADDR}/1.0/instances/foo/snapshots/tester" -d '{"name":"tester2"}'
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ ! -d "${LXD_DIR}/snapshots/foo/tester" ]
  fi

  lxc move foo/tester2 foo/tester-two
  lxc delete foo/tester-two
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ ! -d "${LXD_DIR}/snapshots/foo/tester-two" ]
  fi

  lxc snapshot foo namechange
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ -d "${LXD_DIR}/snapshots/foo/namechange" ]
  fi
  lxc move foo foople
  [ ! -d "${LXD_DIR}/containers/foo" ]
  [ -d "${LXD_DIR}/containers/foople" ]
  # FIXME: make this backend agnostic
  if [ "$lxd_backend" = "dir" ]; then
    [ -d "${LXD_DIR}/snapshots/foople/namechange" ]
  fi

  lxc delete foople
  lxc delete foosnap1
  [ ! -d "${LXD_DIR}/containers/foople" ]
  [ ! -d "${LXD_DIR}/containers/foosnap1" ]
}

test_snapshot_restore() {
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")

  snap_restore "${lxd_backend}" "lxdtest-$(basename "${LXD_DIR}")"

  if [ "${lxd_backend}" = "lvm" ]; then
    pool="lxdtest-$(basename "${LXD_DIR}")-non-thinpool-lvm-snap-restore"

    # Test that non-thinpool lvm backends work fine with snapshots.
    lxc storage create "${pool}" lvm lvm.use_thinpool=false volume.size="${DEFAULT_VOLUME_SIZE}"
    lxc profile device set default root pool "${pool}"

    snap_restore "${lxd_backend}" "${pool}"

    lxc profile device set default root pool "lxdtest-$(basename "${LXD_DIR}")"

    lxc storage delete "${pool}"
  fi
}

snap_restore() {
  local lxd_backend pool
  lxd_backend="${1}"
  pool="${2}"

  ensure_import_testimage

  ##########################################################
  # PREPARATION
  ##########################################################

  ## create some state we will check for when snapshot is restored

  ## prepare snap0
  lxc launch testimage bar -d "${SMALL_ROOT_DISK}"

  ## set description
  lxc config set bar --property description="test_description_snap0"

  echo snap0 > state
  lxc file push state bar/root/state
  lxc file push state bar/root/file_only_in_snap0
  lxc exec bar -- mkdir /root/dir_only_in_snap0
  lxc exec bar -- ln -s file_only_in_snap0 /root/statelink
  lxc stop bar --force

  lxc storage volume set "${pool}" container/bar user.foo=snap0

  # Check parent volume.block.filesystem is copied to snapshot and not from pool.
  if [ "$lxd_backend" = "lvm" ] || [ "$lxd_backend" = "ceph" ]; then
    # Change pool volume.block.filesystem setting after creation of instance and before snapshot.
    lxc storage set "${pool}" volume.block.filesystem=xfs
  fi

  lxc snapshot bar snap0

  ## prepare snap1
  lxc start bar
  echo snap1 > state
  lxc file push state bar/root/state
  lxc file push state bar/root/file_only_in_snap1

  lxc exec bar -- rmdir /root/dir_only_in_snap0
  lxc exec bar -- rm /root/file_only_in_snap0
  lxc exec bar -- rm /root/statelink
  lxc exec bar -- ln -s file_only_in_snap1 /root/statelink
  lxc exec bar -- mkdir /root/dir_only_in_snap1
  initialUUID=$(lxc config get bar volatile.uuid)
  initialGenerationID=$(lxc config get bar volatile.uuid.generation)
  initialVolumeUUID=$(lxc storage volume get "${pool}" container/bar volatile.uuid)
  lxc stop bar --force
  lxc storage volume set "${pool}" container/bar user.foo=snap1

  # Delete the state file we created to prevent leaking.
  rm state

  lxc config set bar limits.cpu 1

  lxc snapshot bar snap1
  lxc storage volume set "${pool}" container/bar user.foo=postsnaps

  # Check volume.block.filesystem on storage volume in parent and snapshot match.
  if [ "${lxd_backend}" = "lvm" ] || [ "${lxd_backend}" = "ceph" ]; then
    # Change pool volume.block.filesystem setting after creation of instance and before snapshot.
    parentFS=$(lxc storage volume get "${pool}" container/bar block.filesystem)
    snapFS=$(lxc storage volume get "${pool}" container/bar/snap0 block.filesystem)

    if [ "${parentFS}" != "${snapFS}" ]; then
      echo "block.filesystem settings do not match in parent and snapshot"
      false
    fi

    lxc storage unset "${pool}" volume.block.filesystem
  fi

  ##########################################################

  if [ "$lxd_backend" != "zfs" ]; then
    # The problem here is that you can't `zfs rollback` to a snapshot with a
    # parent, which snap0 has (snap1).
    restore_and_compare_fs snap0

    # Check container config has been restored (limits.cpu is unset)
    cpus=$(lxc config get bar limits.cpu)
    if [ -n "${cpus}" ]; then
      echo "==> config didn't match expected value after restore (${cpus})"
      false
    fi

    # Check container description is restored
    description=$(lxc config get bar --property description)
    [ "${description}" = "test_description_snap0" ]

    # Check storage volume has been restored (user.foo=snap0)
    [ "$(lxc storage volume get "${pool}" container/bar user.foo)" = "snap0" ]
  fi

  ##########################################################

  # test restore using full snapshot name
  restore_and_compare_fs snap1

  # Check that instances UUID remain the same before and after snapshoting
  newUUID=$(lxc config get bar volatile.uuid)
  if [ "${initialUUID}" != "${newUUID}" ]; then
    echo "==> UUID of the instance should remain the same after restoring its snapshot"
    false
  fi

  # Check that the generation UUID from before changes compared to the one after snapshoting
  newGenerationID=$(lxc config get bar volatile.uuid.generation)
  if [ "${initialGenerationID}" = "${newGenerationID}" ]; then
    echo "==> Generation UUID of the instance should change after restoring its snapshot"
    false
  fi

  # Check if the volumes's UUID is the same as the original volume
  [ "$(lxc storage volume get "${pool}" container/bar volatile.uuid)" = "${initialVolumeUUID}" ]

  # Check that instances have two different UUID after a snapshot copy
  lxc init --empty bar2 -d "${SMALL_ROOT_DISK}"
  initialUUID=$(lxc config get bar2 volatile.uuid)
  initialGenerationID=$(lxc config get bar2 volatile.uuid.generation)
  lxc copy bar2 bar3
  newUUID=$(lxc config get bar3 volatile.uuid)
  newGenerationID=$(lxc config get bar3 volatile.uuid.generation)

  if [ "${initialGenerationID}" = "${newGenerationID}" ] || [ "${initialUUID}" = "${newUUID}" ]; then
    echo "==> UUIDs of the instance should be different after copying snapshot into instance"
    false
  fi

  lxc delete bar2 bar3

  # Check config value in snapshot has been restored
  cpus=$(lxc config get bar limits.cpu)
  if [ "${cpus}" != "1" ]; then
   echo "==> config didn't match expected value after restore (${cpus})"
   false
  fi

  # Check storage volume has been restored (user.foo=snap0)
  [ "$(lxc storage volume get "${pool}" container/bar user.foo)" = "snap1" ]

  ##########################################################

  # Start container and then restore snapshot to verify the running state after restore.
  lxc start bar

  if [ "$lxd_backend" != "zfs" ]; then
    # see comment above about snap0
    restore_and_compare_fs snap0

    # check container is running after restore
    [ "$(lxc list -f csv -c s)" = "RUNNING" ]
  fi

  lxc delete --force bar

  # Test if container's with hyphen's in their names are treated correctly.
  lxc init --empty a-b -d "${SMALL_ROOT_DISK}"
  lxc snapshot a-b base
  lxc restore a-b base
  lxc snapshot a-b c-d
  lxc restore a-b c-d
  lxc delete -f a-b

  # Check snapshot creation dates.
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1
  lxc storage volume show "${pool}" container/c1 | grep '^created_at: 2'
  lxc storage volume show "${pool}" container/c1/snap0 | grep '^created_at: 2'
  lxc copy c1 c2
  lxc storage volume show "${pool}" container/c2 | grep '^created_at: 2'
  [ "$(lxc storage volume show "${pool}" container/c1/snap0 | awk /created_at:/)" = "$(lxc storage volume show "${pool}" container/c2/snap0 | awk /created_at:/)" ]
  lxc delete c1 c2

  # Check the restore isn't blocked by not anymore existing custom volumes.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc storage volume create "${pool}" foo
  lxc storage volume attach "${pool}" foo c1 path=/mnt
  lxc snapshot c1
  lxc storage volume detach "${pool}" foo c1
  lxc storage volume delete "${pool}" foo
  lxc restore c1 snap0
  ! lxc start c1 || false # Fails because custom vol foo in "${pool}" doesn't exist anymore.
  lxc config device remove c1 foo
  lxc start c1
  lxc delete -f c1
}

restore_and_compare_fs() {
  snap=${1}
  echo "==> Restoring ${snap}"

  lxc restore bar "${snap}"

  # FIXME: make this backend agnostic
  if [ "$(storage_backend "$LXD_DIR")" = "dir" ]; then
    # Recursive diff of container FS
    diff -r "${LXD_DIR}/containers/bar/rootfs" "${LXD_DIR}/snapshots/bar/${snap}/rootfs"
  fi
}

test_snapshot_restore_invalid_root_disk() {
  local tamper_dir="${LXD_DIR}/snapshot-tamper"

  ensure_import_testimage
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc config device set c1 root boot.priority=10
  lxc snapshot c1 snap0
  lxc config device set c1 root boot.priority=20

  # Make the root disk of the snapshot invalid through a backup import, which does not validate snapshots.
  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  lxc delete c1
  mkdir "${tamper_dir}"
  tar --warning=no-timestamp -xzf "${LXD_DIR}/c1.tar.gz" -C "${tamper_dir}"
  # Only the snapshot has boot.priority 10, the instance has 20.
  sed -i 's/boot.priority: "\?10"\?$/boot.priority: invalid/' "${tamper_dir}/backup/index.yaml"
  grep -qF 'boot.priority: invalid' "${tamper_dir}/backup/index.yaml"
  tar -czf "${LXD_DIR}/c1-tampered.tar.gz" -C "${tamper_dir}" backup
  lxc import "${LXD_DIR}/c1-tampered.tar.gz"

  sub_test "Restoring a snapshot with an invalid root disk fails"
  restore_err="$(! lxc restore c1 snap0 2>&1 || false)"
  grep -qF 'validation for device "root"' <<< "${restore_err}"
  [ "$(lxc config device get c1 root boot.priority)" = "20" ]

  sub_test "Restoring a snapshot with an invalid root disk leaves a running instance running"
  lxc start c1
  restore_err="$(! lxc restore c1 snap0 2>&1 || false)"
  grep -qF 'validation for device "root"' <<< "${restore_err}"
  [ "$(lxc list -f csv -c s c1)" = "RUNNING" ]
  [ "$(lxc config device get c1 root boot.priority)" = "20" ]

  lxc delete -f c1
  rm -rf "${tamper_dir}" "${LXD_DIR}/c1.tar.gz" "${LXD_DIR}/c1-tampered.tar.gz"
}

test_snapshot_expiry() {
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1
  lxc config show c1/snap0 | grep -F 'expires_at: 0001-01-01T00:00:00Z'
  [ "$(lxc config get --property c1/snap0 expires_at)" = "0001-01-01 00:00:00 +0000 UTC" ]

  # Check the API returns the zero time representation when listing all snapshots in recursive mode.
  lxc query "/1.0/instances/c1?recursion=2" | jq --exit-status '.snapshots[] | select(.name == "snap0") | .expires_at == "0001-01-01T00:00:00Z"'

  lxc config set c1 snapshots.expiry '1d'
  lxc snapshot c1

  # Get snapshot created_at and expires_at properties.
  # Remove the " +0000 UTC" from the end of the timestamp so we can add one day using `date`.
  created_at="$(lxc config get c1/snap1 --property created_at | awk -F' +' '{print $1}')"
  expires_at="$(lxc config get c1/snap1 --property expires_at | awk -F' +' '{print $1}')"

  # Check if the expires_at property is exactly 1d ahead.
  [ "$(date -d "${created_at} today + 1days")" = "$(date -d "${expires_at}")" ]

  lxc copy c1 c2
  lxc config show c2/snap1 | grep -F 'expires_at: 2'
  [ "$(lxc config get --property c2/snap1 expires_at)" != "0001-01-01 00:00:00 +0000 UTC" ]

  lxc snapshot c1 --no-expiry
  lxc config show c1/snap2 | grep -F 'expires_at: 0001-01-01T00:00:00Z'
  [ "$(lxc config get --property c1/snap2 expires_at)" = "0001-01-01 00:00:00 +0000 UTC" ]

  lxc delete c1 c2
}

test_snapshot_schedule() {
  ensure_import_testimage

  # Check we get a snapshot on first start
  lxc launch testimage c1 -d "${SMALL_ROOT_DISK}" -c snapshots.schedule='@startup'
  [ "$(lxc list --columns S --format csv)" = "1" ]

  # Check we can set various schedule formats
  lxc config set c1 snapshots.schedule='@startup, @daily'
  lxc config set c1 snapshots.schedule='@startup, 10 5,6 * * *'
  lxc config set c1 snapshots.schedule='@startup, 10 5-8 * * *'
  lxc config set c1 snapshots.schedule='@startup, 10 2,5-8/2 * * *'

  # Check we get a new snapshot on restart
  lxc restart c1 -f
  [ "$(lxc list --columns S --format csv)" = "2" ]

  # Set schedule to be every minute. The daemon will create a snapshot every time the task is run.
  lxc config set c1 snapshots.schedule='* * * * *'

  # Check an actual scheduled snapshot run via the internal testing endpoint and check we get a new snapshot.
  lxc query -X POST /internal/testing/snapshot-scheduled-task
  # Note: checking for 3 or more as the schedule might have created more
  [ "$(lxc list --columns S --format csv)" -ge "3" ]

  lxc delete -f c1

  # A project that blocks snapshots gets no snapshot on startup either.
  lxc project create snap-block -c features.images=false -c restricted=true -c restricted.devices.nic=allow -c restricted.snapshots=block
  lxc profile show default | lxc profile edit default --project snap-block
  lxc launch testimage c1 --project snap-block -d "${SMALL_ROOT_DISK}" -c snapshots.schedule='@startup'
  [ "$(lxc list --project snap-block --columns sS --format csv)" = "RUNNING,0" ]
  lxc delete -f c1 --project snap-block
  lxc project delete snap-block
}

test_snapshot_volume_db_recovery() {
  ensure_import_testimage

  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1
  lxc snapshot c1
  lxc start c1
  lxc stop -f c1
  lxd sql global 'DELETE FROM storage_volumes_snapshots' # Remove volume snapshot DB records.
  lxd sql local 'DELETE FROM  patches WHERE name = "storage_missing_snapshot_records"' # Clear patch indicator.
  ! lxc start c1 || false # Shouldn't be able to start as backup.yaml generation checks for DB consistency.
  lxd shutdown
  respawn_lxd "${LXD_DIR}" true
  lxc storage volume show "${poolName}" container/c1/snap0 | grep "Auto repaired"
  lxc storage volume show "${poolName}" container/c1/snap1 | grep "Auto repaired"
  lxc start c1
  lxc delete -f c1
}

test_snapshot_fail() {
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")

  if [ "${lxd_backend}" != "zfs" ]; then
    export TEST_UNMET_REQUIREMENT="zfs specific test, not for ${lxd_backend}"
    return 0
  fi

  ensure_import_testimage

  # Containers should fail to snapshot when root is full (can't write to backup.yaml)
  lxc launch testimage c1 --device root,size=1MiB
  if lxc exec c1 -- dd if=/dev/urandom of=/root/big.bin count=1 bs=2M; then
    echo "Writing more data than the root size should have failed"
    false
  fi

  ! lxc snapshot c1 || false

  # Make sure that the snapshot creation failed (c1 has 0 snapshots)
  [ "$(lxc list --columns nS --format csv c1)" = "c1,0" ]

  lxc delete --force c1
}

test_snapshot_multi_volume() {
  ensure_import_testimage

  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  echo "Check snapshotting root disk."
  lxc init testimage c1
  lxc snapshot c1 c1-snap0
  lxc start c1
  lxc config show c1/c1-snap0

  # Attach volumes for multi-volume snapshot.
  lxc storage volume create "${poolName}" non-shared
  lxc storage volume create "${poolName}" shared
  lxc storage volume attach "${poolName}" shared c1 /mnt/shared
  lxc storage volume attach "${poolName}" non-shared c1 /mnt/non-shared
  lxc config set c1 snapshots.expiry=2H
  lxc storage volume set "${poolName}" non-shared snapshots.expiry=1H

  # Test files.
  lxc exec c1 -- touch /mnt/shared/snap1 /mnt/non-shared/snap1 snap1

  echo "Check attached volume snapshots inherit expiry from instance snapshot."
  lxc snapshot c1 c1-snap1 --disk-volumes=all-exclusive
  [ "$(lxc storage volume get "${poolName}" non-shared/snap0 expires_at --property)" = "$(lxc config get c1/c1-snap1 expires_at --property)" ]
  [ "$(lxc storage volume get "${poolName}" shared/snap0 expires_at --property)" = "$(lxc config get c1/c1-snap1 expires_at --property)" ]

  # Remove created files.
  lxc exec c1 -- rm /mnt/shared/snap1 /mnt/non-shared/snap1 snap1

  echo "Check multi-volume restore."
  lxc restore c1 c1/c1-snap1 --disk-volumes=all-exclusive
  lxc exec c1 -- test -f snap1
  lxc exec c1 -- test -f /mnt/non-shared/snap1
  lxc exec c1 -- test -f /mnt/shared/snap1

  # New test files for next snapshot.
  lxc exec c1 -- rm /mnt/shared/snap1 /mnt/non-shared/snap1 snap1
  lxc exec c1 -- touch /mnt/shared/snap2 /mnt/non-shared/snap2 snap2

  echo "Check multi-volume snapshot."
  # Record the log position so the assertions below are scoped to this snapshot, not an earlier one.
  local logLinesBefore=0
  if [ -n "${SERVER_DEBUG:-}" ]; then
    logLinesBefore=$(wc -l < "${LXD_DIR}/lxd.log")
  fi

  lxc snapshot c1 c1-snap2 --disk-volumes=all-exclusive
  lxc info c1 # For debugging and coverage.

  # The crash-consistency INFO logs only reach lxd.log when the daemon runs verbose.
  if [ -n "${SERVER_DEBUG:-}" ]; then
    local newLogs
    newLogs="$(tail --lines="+$((logLinesBefore + 1))" "${LXD_DIR}/lxd.log")"
    grep -qF "Freezing instance to ensure crash-consistent multi-volume snapshot" <<< "${newLogs}"
    [ "$(grep -cF "Creating attached volume snapshot" <<< "${newLogs}")" = "2" ]
    grep -qF "Unfreezing instance after crash-consistent multi-volume snapshot" <<< "${newLogs}"
  fi

  # Remove created files.
  lxc exec c1 -- rm /mnt/shared/snap2 /mnt/non-shared/snap2 snap2

  echo "Check restore fails when volume is attached to another instance."
  lxc init testimage c2
  lxc storage volume attach "${poolName}" shared c2 /mnt
  ! lxc restore c1 c1/c1-snap2 --disk-volumes=all-exclusive || false

  echo "Delete second instance and retry restore."
  lxc delete -f c2

  echo "Check previously shared volume included after multi-volume restore."
  lxc restore c1 c1/c1-snap2 --disk-volumes=all-exclusive
  lxc exec c1 -- test -f snap2
  lxc exec c1 -- test -f /mnt/non-shared/snap2
  lxc exec c1 -- test -f /mnt/shared/snap2

  # If using zfs, we can only restore the latest snapshot.
  if [ "$(storage_backend "$LXD_DIR")" = "zfs" ]; then
    lxc delete c1/c1-snap2
    lxc storage volume delete "${poolName}" non-shared/snap1
  fi

  echo "Check root volume restore."
  lxc restore c1 c1/c1-snap1 --disk-volumes=root
  lxc exec c1 -- test -f snap1
  ! lxc exec c1 -- test -f /mnt/non-shared/snap1 || false
  ! lxc exec c1 -- test -f /mnt/shared/snap1 || false

  echo "Check \"volatile.attached_volumes\" is not included in the instance config post-restore."
  [ "$(lxc config get c1 volatile.attached_volumes || echo fail)" = "" ]

  echo "Check deleting multi-volume snapshot also deletes attached volume snapshots when requested."
  lxc snapshot c1 c1-snap3 --disk-volumes=all-exclusive
  lxc storage volume list -f csv | grep -F "Created alongside container c1/c1-snap3 snapshot in project default"
  lxc delete c1/c1-snap3 --disk-volumes=all-exclusive
  ! lxc storage volume list -f csv | grep -F "Created alongside container c1/c1-snap3 snapshot in project default" || false

  # A volume attached to more than one instance is left out of an all-exclusive snapshot, so an instance
  # whose volumes are all shared records nothing and its snapshot must still delete cleanly.
  echo "Check an all-exclusive snapshot skips volumes attached to another instance."
  lxc init testimage c3
  lxc storage volume attach "${poolName}" shared c3 /mnt/shared
  lxc snapshot c1 c1-snap4 --disk-volumes=all-exclusive
  [ "$(lxc storage volume list --format csv | grep -cF "Created alongside container c1/c1-snap4 snapshot in project default")" = "1" ]
  # Restoring it puts back the recorded volume and leaves the shared one alone.
  lxc restore c1 c1-snap4 --disk-volumes=all-exclusive
  lxc delete c1/c1-snap4 --disk-volumes=all-exclusive

  echo "Check an all-exclusive snapshot of an instance whose volumes are all shared."
  lxc snapshot c3 c3-snap0 --disk-volumes=all-exclusive
  [ "$(lxc config get c3/c3-snap0 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c3/c3-snap0 --disk-volumes=all-exclusive

  # A device attaching a snapshot holds its parent volume in place, so a volume whose snapshot another
  # instance attaches is not exclusive to the instance attaching the volume itself.
  echo "Check an all-exclusive snapshot skips a volume whose snapshot another instance attaches."
  lxc storage volume snapshot "${poolName}" non-shared shared-snap
  lxc config device add c3 non-shared-snap disk pool="${poolName}" source=non-shared source.snapshot=shared-snap path=/mnt/non-shared-snap
  lxc snapshot c1 c1-snap5 --disk-volumes=all-exclusive
  [ "$(lxc config get c1/c1-snap5 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c1/c1-snap5 --disk-volumes=all-exclusive
  lxc config device remove c3 non-shared-snap

  lxc delete --force c3

  echo "Check snapshotting with custom device name."
  lxc storage volume create "${poolName}" vol-custom-name
  lxc storage volume attach "${poolName}" vol-custom-name c1 custom-device-name /mnt/custom-name
  lxc snapshot c1 c1-snap-custom --disk-volumes=all-exclusive
  lxc delete c1/c1-snap-custom
  lxc storage volume detach "${poolName}" vol-custom-name c1
  lxc storage volume delete "${poolName}" vol-custom-name

  # Unlike a copy, a move keeps the custom volume snapshots "volatile.attached_volumes" names.
  echo "Check a local move keeps \"volatile.attached_volumes\" on the snapshots."
  lxc init --empty c4 -d "${SMALL_ROOT_DISK}"
  lxc storage volume create "${poolName}" vol-move
  lxc storage volume attach "${poolName}" vol-move c4 /mnt
  lxc snapshot c4 c4-snap0 --disk-volumes=all-exclusive
  local attachedVolumes
  attachedVolumes="$(lxc config get c4/c4-snap0 volatile.attached_volumes)"
  [ -n "${attachedVolumes}" ]
  lxc project create move-target -c features.storage.volumes=false
  lxc move c4 --target-project move-target
  [ "$(lxc config get c4/c4-snap0 volatile.attached_volumes --project move-target)" = "${attachedVolumes}" ]
  lxc delete c4 --project move-target
  lxc project delete move-target
  lxc storage volume delete "${poolName}" vol-move

  # Cleanup.
  lxc delete c1 -f
  lxc storage volume delete "${poolName}" shared
  lxc storage volume delete "${poolName}" non-shared
}

# Regression test for GHSA-38x5-q5r6-cc48: an instance create or update must not be able to set, change or
# clear "volatile.attached_volumes", a new snapshot must not inherit it from the instance, a migration, a copy or a
# backup import must not store it on a snapshot, and an all-exclusive delete or restore must not act on a
# snapshot of a volume the instance does not attach.
test_snapshot_volatile_attached_volumes_forgery() {
  ensure_import_testimage

  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  echo "Check a forged \"volatile.attached_volumes\" given when creating an instance is dropped rather than persisted."
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}" -c volatile.attached_volumes='{"mnt":"00000000-0000-0000-0000-000000000000"}'
  [ "$(lxc config get c1 volatile.attached_volumes || echo fail)" = "" ]

  echo "Check a forged \"volatile.attached_volumes\" with no prior value is dropped rather than persisted."
  lxc config set c1 volatile.attached_volumes='{"mnt":"00000000-0000-0000-0000-000000000000"}'
  [ "$(lxc config get c1 volatile.attached_volumes || echo fail)" = "" ]

  echo "Check the forged mapping cannot be used to delete a custom volume snapshot the instance never attached."
  lxc storage volume create "${poolName}" victim
  lxc storage volume snapshot "${poolName}" victim vsnap
  local victimUUID
  victimUUID="$(lxc storage volume show "${poolName}" victim/vsnap | yq -r --exit-status '.config."volatile.uuid"')"
  local forged="{\"mnt\":\"${victimUUID}\"}"

  lxc config set c1 "volatile.attached_volumes=${forged}"
  [ "$(lxc config get c1 volatile.attached_volumes || echo fail)" = "" ]
  lxc query -X PATCH /1.0/instances/c1 -d "$(jq --null-input --exit-status --arg forged "${forged}" '{config: {"volatile.attached_volumes": $forged}}')"
  [ "$(lxc config get c1 volatile.attached_volumes || echo fail)" = "" ]

  lxc snapshot c1 c1-snap0
  [ "$(lxc config get c1/c1-snap0 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c1/c1-snap0 --disk-volumes=all-exclusive

  echo "Check the victim volume snapshot survived."
  lxc storage volume show "${poolName}" victim/vsnap

  if [ "${LXD_VM_TESTS}" = "1" ]; then
    echo "Check the same forged mapping on a virtual machine."
    lxc init --empty --vm v1 --device "${SMALL_ROOT_DISK}"
    lxc config set v1 "volatile.attached_volumes=${forged}"
    [ "$(lxc config get v1 volatile.attached_volumes || echo fail)" = "" ]
    lxc snapshot v1 v1-snap0
    [ "$(lxc config get v1/v1-snap0 volatile.attached_volumes || echo fail)" = "" ]
    lxc delete v1/v1-snap0 --disk-volumes=all-exclusive
    lxc storage volume show "${poolName}" victim/vsnap
    lxc delete v1
  fi

  echo "Check a value stored on the instance by an older LXD cannot be changed or cleared, and is not inherited by a new snapshot."
  lxd sql global "INSERT INTO instances_config (instance_id, key, value) SELECT id, 'volatile.attached_volumes', '${forged}' FROM instances WHERE name = 'c1'" | grep -xF "Rows affected: 1"
  [ "$(lxc config get c1 volatile.attached_volumes)" = "${forged}" ]
  lxc config set c1 volatile.attached_volumes='{"mnt":"00000000-0000-0000-0000-000000000000"}'
  [ "$(lxc config get c1 volatile.attached_volumes)" = "${forged}" ]
  lxc config unset c1 volatile.attached_volumes
  [ "$(lxc config get c1 volatile.attached_volumes)" = "${forged}" ]
  lxc snapshot c1 c1-snap1
  [ "$(lxc config get c1/c1-snap1 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c1/c1-snap1 --disk-volumes=all-exclusive
  lxc storage volume show "${poolName}" victim/vsnap

  echo "Check a forged mapping on a snapshot made by an older LXD is not used by an all-exclusive restore or delete."
  # The file is written after the victim volume snapshot, so restoring the volume from it removes the file. A
  # volume attached to a running instance cannot be restored, so c2 is stopped for the restore.
  lxc launch testimage c2 -d "${SMALL_ROOT_DISK}"
  lxc storage volume attach "${poolName}" victim c2 /mnt
  lxc exec c2 -- touch /mnt/after-vsnap
  lxc stop -f c2
  lxc snapshot c1 c1-snap2
  lxd sql global "INSERT INTO instances_snapshots_config (instance_snapshot_id, key, value) SELECT instances_snapshots.id, 'volatile.attached_volumes', '${forged}' FROM instances_snapshots JOIN instances ON instances.id = instances_snapshots.instance_id WHERE instances.name = 'c1' AND instances_snapshots.name = 'c1-snap2'" | grep -xF "Rows affected: 1"
  [ "$(lxc config get c1/c1-snap2 volatile.attached_volumes)" = "${forged}" ]
  lxc restore c1 c1-snap2 --disk-volumes=all-exclusive
  lxc start c2
  lxc exec c2 -- test -f /mnt/after-vsnap
  lxc delete c1/c1-snap2 --disk-volumes=all-exclusive
  lxc storage volume show "${poolName}" victim/vsnap

  echo "Check a forged mapping is not used for a volume the instance attaches together with another instance."
  # The device names differ from the one the forged mapping records, so only the volume can match them.
  lxc storage volume attach "${poolName}" victim c1 data /mnt
  lxc storage volume attach "${poolName}" victim c1 data2 /mnt2
  lxc snapshot c1 c1-snap3
  lxd sql global "INSERT INTO instances_snapshots_config (instance_snapshot_id, key, value) SELECT instances_snapshots.id, 'volatile.attached_volumes', '${forged}' FROM instances_snapshots JOIN instances ON instances.id = instances_snapshots.instance_id WHERE instances.name = 'c1' AND instances_snapshots.name = 'c1-snap3'" | grep -xF "Rows affected: 1"
  local restoreErr
  if restoreErr="$(lxc restore c1 c1-snap3 --disk-volumes=all-exclusive 2>&1)"; then
    echo "ERROR: An all-exclusive restore of a volume shared with another instance succeeded"
    exit 1
  fi

  # The volume is reported once, although two devices attach it.
  [ "$(grep -cxF "victim (volume is shared)" <<< "${restoreErr}")" = "1" ]
  lxc exec c2 -- test -f /mnt/after-vsnap
  lxc delete c1/c1-snap3 --disk-volumes=all-exclusive
  lxc storage volume show "${poolName}" victim/vsnap

  echo "Check a forged mapping naming a volume that is not a snapshot is skipped by an all-exclusive delete."
  local victimVolumeUUID
  victimVolumeUUID="$(lxc storage volume show "${poolName}" victim | yq -r --exit-status '.config."volatile.uuid"')"
  lxc snapshot c1 c1-snap4
  lxd sql global "INSERT INTO instances_snapshots_config (instance_snapshot_id, key, value) SELECT instances_snapshots.id, 'volatile.attached_volumes', '{\"mnt\":\"${victimVolumeUUID}\"}' FROM instances_snapshots JOIN instances ON instances.id = instances_snapshots.instance_id WHERE instances.name = 'c1' AND instances_snapshots.name = 'c1-snap4'" | grep -xF "Rows affected: 1"
  lxc delete c1/c1-snap4 --disk-volumes=all-exclusive
  lxc storage volume show "${poolName}" victim

  echo "Check a forged mapping on a snapshot received through a migration or a local copy is dropped."
  ensure_has_localhost_remote "${LXD_ADDR}"
  lxc snapshot c1 c1-snap5
  lxd sql global "INSERT INTO instances_snapshots_config (instance_snapshot_id, key, value) SELECT instances_snapshots.id, 'volatile.attached_volumes', '${forged}' FROM instances_snapshots JOIN instances ON instances.id = instances_snapshots.instance_id WHERE instances.name = 'c1' AND instances_snapshots.name = 'c1-snap5'" | grep -xF "Rows affected: 1"
  lxc copy c1 localhost:c3
  [ "$(lxc config get c3/c1-snap5 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c3
  lxc copy c1 c3
  [ "$(lxc config get c3/c1-snap5 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c3

  echo "Check a forged mapping on an instance and a snapshot in an imported backup is dropped."
  # The victim volume is attached to c1 alone from here on, so an all-exclusive delete acts on its snapshots.
  lxc delete -f c2
  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  lxc delete c1
  lxc import "${LXD_DIR}/c1.tar.gz"
  rm "${LXD_DIR}/c1.tar.gz"
  [ "$(lxc config get c1 volatile.attached_volumes || echo fail)" = "" ]
  [ "$(lxc config get c1/c1-snap5 volatile.attached_volumes || echo fail)" = "" ]
  lxc delete c1/c1-snap5 --disk-volumes=all-exclusive
  lxc storage volume show "${poolName}" victim/vsnap

  # Cleanup.
  lxc delete c1
  lxc storage volume delete "${poolName}" victim
}

# An all-exclusive snapshot, restore or snapshot delete acts on the custom volumes attached to the instance, so
# each requires the entitlement on the volume that the storage volume endpoint requires for the same action.
test_snapshot_multi_volume_permissions() {
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc storage volume create "${poolName}" vol1
  lxc storage volume attach "${poolName}" vol1 c1 /mnt
  lxc snapshot c1 c1-snap0 --disk-volumes=all-exclusive
  lxc query "/1.0/storage-pools/${poolName}/volumes/custom/vol1/snapshots" | jq --exit-status 'length == 1'

  echo "Set up a fine-grained TLS identity that can edit and snapshot the instance, and view the volume."
  local conf
  conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${conf}" gen_cert_and_key "client"
  lxc auth group create snapshotters
  lxc auth group permission add snapshotters project default can_view # Required to grant entitlements on project resources.
  lxc auth group permission add snapshotters instance c1 can_edit project=default
  lxc auth group permission add snapshotters instance c1 can_manage_snapshots project=default
  lxc auth group permission add snapshotters storage_volume vol1 can_view project=default pool="${poolName}" type=custom
  local token
  token="$(lxc auth identity create tls/snapshotter --quiet --group snapshotters)"
  LXD_CONF="${conf}" lxc_remote remote add restricted "${token}"

  echo "Check the identity cannot snapshot, restore or delete in all-exclusive mode without entitlements on the volume."
  local output
  if output="$(LXD_CONF="${conf}" lxc_remote snapshot restricted:c1 c1-snap1 --disk-volumes=all-exclusive 2>&1)"; then
    echo "ERROR: An all-exclusive snapshot succeeded without can_manage_snapshots on the attached volume"
    exit 1
  fi

  grep -wF "Forbidden" <<< "${output}"

  if output="$(LXD_CONF="${conf}" lxc_remote restore restricted:c1 c1-snap0 --disk-volumes=all-exclusive 2>&1)"; then
    echo "ERROR: An all-exclusive restore succeeded without can_edit on the attached volume"
    exit 1
  fi

  grep -wF "Forbidden" <<< "${output}"

  if output="$(LXD_CONF="${conf}" lxc_remote delete restricted:c1/c1-snap0 --disk-volumes=all-exclusive 2>&1)"; then
    echo "ERROR: An all-exclusive snapshot delete succeeded without can_manage_snapshots on the attached volume"
    exit 1
  fi

  grep -wF "Forbidden" <<< "${output}"
  lxc config show c1/c1-snap0 > /dev/null
  lxc query "/1.0/storage-pools/${poolName}/volumes/custom/vol1/snapshots" | jq --exit-status 'length == 1'

  echo "Check the identity can snapshot, restore and delete in root mode."
  LXD_CONF="${conf}" lxc_remote snapshot restricted:c1 c1-snap1
  LXD_CONF="${conf}" lxc_remote restore restricted:c1 c1-snap1
  LXD_CONF="${conf}" lxc_remote delete restricted:c1/c1-snap1
  lxc query "/1.0/storage-pools/${poolName}/volumes/custom/vol1/snapshots" | jq --exit-status 'length == 1'

  echo "Check can_manage_snapshots on the volume allows an all-exclusive snapshot and delete, but not a restore."
  lxc auth group permission add snapshotters storage_volume vol1 can_manage_snapshots project=default pool="${poolName}" type=custom
  LXD_CONF="${conf}" lxc_remote snapshot restricted:c1 c1-snap1 --disk-volumes=all-exclusive
  lxc query "/1.0/storage-pools/${poolName}/volumes/custom/vol1/snapshots" | jq --exit-status 'length == 2'

  if output="$(LXD_CONF="${conf}" lxc_remote restore restricted:c1 c1-snap1 --disk-volumes=all-exclusive 2>&1)"; then
    echo "ERROR: An all-exclusive restore succeeded without can_edit on the attached volume"
    exit 1
  fi

  grep -wF "Forbidden" <<< "${output}"
  LXD_CONF="${conf}" lxc_remote delete restricted:c1/c1-snap1 --disk-volumes=all-exclusive
  lxc query "/1.0/storage-pools/${poolName}/volumes/custom/vol1/snapshots" | jq --exit-status 'length == 1'

  echo "Check can_edit on the volume allows an all-exclusive restore."
  lxc auth group permission add snapshotters storage_volume vol1 can_edit project=default pool="${poolName}" type=custom
  LXD_CONF="${conf}" lxc_remote restore restricted:c1 c1-snap0 --disk-volumes=all-exclusive

  # Cleanup.
  lxc auth identity delete tls/snapshotter
  lxc auth group delete snapshotters
  lxc delete c1
  lxc storage volume delete "${poolName}" vol1
}
