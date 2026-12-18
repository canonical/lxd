test_container_copy_incremental() {
  local lxd_backend
  lxd_backend="$(storage_backend "${LXD_DIR}")"

  ensure_import_testimage

  do_copy "" ""

  # cross-pool copy
  local other_backend="dir"
  if [ "${lxd_backend}" = "dir" ]; then
    other_backend="btrfs"
  fi
  local source_pool
  source_pool="lxdtest-$(basename "${LXD_DIR}")-${other_backend}-pool"
  lxc storage create "${source_pool}" "${other_backend}"

  do_copy "${source_pool}" "lxdtest-$(basename "${LXD_DIR}")"
  lxc storage rm "${source_pool}"
}

do_copy() {
  local source_pool="${1}"
  local target_pool="${2}"

  if [ -z "${source_pool}" ]; then
    source_pool="lxdtest-$(basename "${LXD_DIR}")"
  fi

  lxc init testimage c1 -s "${source_pool}"
  lxc storage volume set "${source_pool}" container/c1 user.foo=init

  # Set size to check this is supported during copy.
  lxc config device set c1 root size="${DEFAULT_VOLUME_SIZE}"

  targetPoolFlag=
  if [ -n "${target_pool}" ]; then
    targetPoolFlag="-s ${target_pool}"
  else
    target_pool="${source_pool}"
  fi

  # Initial copy
  # shellcheck disable=2086
  lxc copy c1 c2 ${targetPoolFlag}
  [ "$(lxc storage volume get "${target_pool}" container/c2 user.foo)" = "init" ]

  lxc start c1 c2

  # Target container may not be running when refreshing
  # shellcheck disable=2086
  ! lxc copy c1 c2 --refresh ${targetPoolFlag} || false

  # Create test file in c1
  lxc exec c1 -- touch /root/testfile1

  lxc stop -f c2

  # Refresh the container and validate the contents
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh ${targetPoolFlag}
  lxc start c2
  lxc exec c2 -- test -f /root/testfile1
  lxc stop -f c2

  sub_test "Refresh applies config override for local copy"
  lxc config set c1 user.refresh-copy-config source
  c2_idmap_next_before="$(lxc config get c2 volatile.idmap.next)"
  c2_last_state_power_before="$(lxc config get c2 volatile.last_state.power)"
  [ "$(lxc config get c1 volatile.last_state.power)" = "RUNNING" ]
  [ "${c2_last_state_power_before}" = "STOPPED" ]
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh -c user.refresh-copy-config=override -c user.refresh-copy-new-key=added ${targetPoolFlag}
  # Verify refresh config override is applied on target.
  [ "$(lxc config get c2 user.refresh-copy-config)" = "override" ]
  # Verify refresh can add a new config key on target.
  [ "$(lxc config get c2 user.refresh-copy-new-key)" = "added" ]
  # Verify root disk pool stays on the chosen target pool.
  lxc query /1.0/instances/c2 | jq --exit-status --arg target_pool "${target_pool}" '.expanded_devices | to_entries | any(.value.type == "disk" and .value.path == "/" and .value.pool == $target_pool)'
  # Verify refresh with config overrides does not clobber volatile keys.
  [ "$(lxc config get c2 volatile.idmap.next)" = "${c2_idmap_next_before}" ]
  [ "$(lxc config get c2 volatile.last_state.power)" = "${c2_last_state_power_before}" ]

  # This will create snapshot c1/snap0 (with /root/testfile1 only) and c1/snap1 (with /root/testfile1 and /root/snap1file).
  lxc storage volume set "${source_pool}" container/c1 user.foo=snap0
  lxc snapshot c1
  lxc exec c1 -- touch /root/snap1file
  lxc storage volume set "${source_pool}" container/c1 user.foo=snap1
  lxc snapshot c1
  lxc storage volume set "${source_pool}" container/c1 user.foo=main

  # Remove the snapshot files from live c1 so its contents diverge from both snapshots, then refresh.
  lxc exec c1 -- rm /root/testfile1 /root/snap1file
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh --instance-only ${targetPoolFlag}
  lxc start c2
  ! lxc exec c2 -- test -f /root/testfile1 || false
  ! lxc exec c2 -- test -f /root/snap1file || false
  lxc stop -f c1 c2

  # Check whether snapshot c2/snap0 has been created
  ! lxc config show c2/snap0 || false
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh ${targetPoolFlag}
  lxc config show c2/snap0
  lxc config show c2/snap1
  [ "$(lxc storage volume get "${target_pool}" container/c2 user.foo)" = "main" ]
  [ "$(lxc storage volume get "${target_pool}" container/c2/snap0 user.foo)" = "snap0" ]
  [ "$(lxc storage volume get "${target_pool}" container/c2/snap1 user.foo)" = "snap1" ]

  # This will create snapshot c2/snap2
  lxc snapshot c2
  lxc config show c2/snap2
  lxc storage volume show "${target_pool}" container/c2/snap2

  # This should remove c2/snap2
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh ${targetPoolFlag}
  ! lxc config show c2/snap2 || false
  ! lxc storage volume show "${target_pool}" container/c2/snap2 || false

  sub_test "Reject snapshot with disallowed metadata entry on copy and refresh"
  lxc start c1
  local c1_templates_dir
  c1_templates_dir="$(realpath "${LXD_DIR}/containers/c1")/templates"
  mkdir -p "${c1_templates_dir}"
  ln -s /etc/shadow "${c1_templates_dir}/evil.tpl"
  lxc snapshot c1 snap-bad
  rm -f "${c1_templates_dir}/evil.tpl"
  lxc stop -f c1

  local copy_err
  # shellcheck disable=2086
  if copy_err="$(lxc copy c1 c-bad-copy ${targetPoolFlag} 2>&1)"; then
    echo "ERROR: Copying an instance with a disallowed entry in snapshot metadata unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${copy_err}" | grep -qF "disallowed entries"
  ! lxc info c-bad-copy || false
  ! lxc storage volume show "${target_pool}" container/c-bad-copy || false
  ! lxc storage volume show "${target_pool}" container/c-bad-copy/snap-bad || false
  [ ! -e "${LXD_DIR}/storage-pools/${target_pool}/containers/c-bad-copy" ]
  [ ! -e "${LXD_DIR}/storage-pools/${target_pool}/containers-snapshots/c-bad-copy/snap-bad" ]

  # shellcheck disable=2086
  if copy_err="$(lxc copy c1 c2 --refresh ${targetPoolFlag} 2>&1)"; then
    echo "ERROR: Refreshing an instance with a disallowed entry in snapshot metadata unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${copy_err}" | grep -qF "disallowed entries"
  lxc info c2
  lxc storage volume show "${target_pool}" container/c2
  lxc config show c2/snap0
  lxc config show c2/snap1
  lxc storage volume show "${target_pool}" container/c2/snap0
  lxc storage volume show "${target_pool}" container/c2/snap1
  ! lxc config show c2/snap-bad || false
  ! lxc storage volume show "${target_pool}" container/c2/snap-bad || false
  [ ! -e "${LXD_DIR}/storage-pools/${target_pool}/containers-snapshots/c2/snap-bad" ]
  lxc delete c1/snap-bad

  sub_test "Strip disallowed metadata entries left by a failed refresh"
  # A tree whose path exceeds PATH_MAX, sorted before the disallowed entry, makes the refresh fail part way.
  local deep_name c2_path
  deep_name="$(printf 'a%.0s' {1..243})"
  c2_path="$(realpath "${LXD_DIR}/containers/c2")"
  lxc start c1
  (
    cd "${c1_templates_dir}/.." || exit 1
    for _ in $(seq 17); do
      mkdir "${deep_name}"
      cd "${deep_name}" || exit 1
    done
  )
  ln -s /etc/shadow "${c1_templates_dir}/evil.tpl"
  lxc stop -f c1

  # shellcheck disable=2086
  if lxc copy c1 c2 --refresh --instance-only ${targetPoolFlag}; then
    echo "ERROR: Refreshing an instance with an over-long path in its metadata unexpectedly succeeded" >&2
    exit 1
  fi

  [ ! -L "${c2_path}/templates/evil.tpl" ]

  lxc start c1
  rm -rf "${c1_templates_dir:?}/../${deep_name}" "${c1_templates_dir}/evil.tpl"
  lxc stop -f c1
  rm -rf "${c2_path:?}/${deep_name}"

  sub_test "Copied and refreshed snapshots preserve their own filesystem contents"
  # Copy c1 with its snapshots into a fresh container c3 and check snapshot contents on both c3 (copy) and c2 (refresh).
  # shellcheck disable=2086
  lxc copy c1 c3 ${targetPoolFlag}

  for target_inst in c3 c2; do
    lxc start "${target_inst}"
    ! lxc exec "${target_inst}" -- test -f /root/testfile1 || false
    ! lxc exec "${target_inst}" -- test -f /root/snap1file || false
    lxc stop -f "${target_inst}"

    # Restore from newest to oldest and remove snap1 first so backends like ZFS can roll back to snap0.
    lxc restore "${target_inst}" snap1
    lxc start "${target_inst}"
    lxc exec "${target_inst}" -- test -f /root/testfile1
    lxc exec "${target_inst}" -- test -f /root/snap1file
    lxc stop -f "${target_inst}"
    lxc delete "${target_inst}/snap1"

    lxc restore "${target_inst}" snap0
    lxc start "${target_inst}"
    lxc exec "${target_inst}" -- test -f /root/testfile1
    ! lxc exec "${target_inst}" -- test -f /root/snap1file || false
    lxc stop -f "${target_inst}"
  done

  lxc delete c1 c2 c3
}

test_container_copy_start() {
  local lxd_backend
  lxd_backend="$(storage_backend "${LXD_DIR}")"

  ensure_import_testimage
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"

  echo "==> Check that a copied container by default is stopped"
  lxc copy c1 c2
  [ "$(lxc list -f csv -c s c2)" = "STOPPED" ]

  sub_test "Copied container inherits the source architecture via raw API without architecture field"
  lxc delete -f c2
  lxc query --request POST --wait /1.0/instances --data '{
    "name": "c2",
    "source": {
      "type": "copy",
      "source": "c1"
    }
  }'
  local source_arch target_arch
  source_arch="$(lxc query /1.0/instances/c1 | jq --exit-status --raw-output '.architecture')"
  target_arch="$(lxc query /1.0/instances/c2 | jq --exit-status --raw-output '.architecture')"
  [ "${source_arch}" = "${target_arch}" ]

  lxc delete -f c2

  echo "==> Check that a container can be copied and started with the same command"
  lxc copy c1 c2 --start

  echo "==> Check the copied container is running"
  [ "$(lxc list -f csv -c s c2)" = "RUNNING" ]

  lxc stop -f c2

  echo "==> Check --refresh cannot be used together with --start"
  ! lxc copy c1 c2 --refresh --start || false

  lxc delete -f c2
  lxc snapshot c1

  echo "==> Check that a container snapshot can be copied and started with the same command"
  lxc copy c1/snap0 c2 --start

  echo "==> Check the copied container is running"
  [ "$(lxc list -f csv -c s c2)" = "RUNNING" ]

  lxc delete -f c2

  poolDriver="$(storage_backend "${LXD_DIR}")"

  # Spawn an additional cluster to allow copy through migration.
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node.
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Spawn a third node.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Set up a TLS identity with admin permissions.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create copy
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add copy server admin

  # Create a token on the LXD cluster.
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity create tls/copy --group=copy --quiet)"

  # Add the LXD cluster as a remote.
  lxc remote add cls 100.64.1.101:8443 --token="${token}"

  # Create a temp network for binding the local LXD to allow pull mode migration.
  lxc network create foo
  new_address="$(lxc network get foo ipv4.address | cut -d/ -f1)"
  old_address="$(lxc config get core.https_address)"
  lxc config set core.https_address "${new_address}:8443"

  for mode in pull push relay; do
    echo "==> Check that a container can be copied to a remote and started with the same command (${mode} mode)"
    lxc copy c1 cls:c2 --mode "${mode}" --start

    echo "==> Check the copied container is running"
    [ "$(lxc list -f csv -c s cls:c2)" = "RUNNING" ]

    lxc delete -f cls:c2

    echo "==> Check that a container snapshot can be copied to a remote and started with the same command (${mode} mode)"
    lxc copy c1/snap0 cls:c2 --mode "${mode}" --start

    echo "==> Check the copied container is running"
    [ "$(lxc list -f csv -c s cls:c2)" = "RUNNING" ]

    lxc delete -f cls:c2
  done

  # Ensure we can do cross-pool copy.
  local other_backend="dir"
  if [ "${lxd_backend}" = "dir" ]; then
    other_backend="btrfs"
  fi
  local new_pool
  new_pool="lxdtest-$(basename "${LXD_DIR}")-${other_backend}-pool"
  lxc storage create "${new_pool}" "${other_backend}"

  echo "==> Check that a container which is copied between pools can be started with the same command"
  lxc copy c1 c2 --storage "${new_pool}" --start

  echo "==> Check the copied container is running"
  [ "$(lxc list -f csv -c s c2)" = "RUNNING" ]

  lxc delete -f c2

  echo "==> Check that a container snapshot which is copied between pools can be started with the same command"
  lxc copy c1/snap0 c2 --storage "${new_pool}" --start

  echo "==> Check the copied container is running"
  [ "$(lxc list -f csv -c s c2)" = "RUNNING" ]

  lxc delete -f c2

  # Use the cluster to check start after copy on the same pool but between different members.
  lxc copy c1 cls:c1 --target node1
  lxc snapshot cls:c1

  # Keep a source on node1 for copies requested through node2 and placed on node3.
  LXD_DIR="${LXD_ONE_DIR}" lxc copy c1 c-redirect-source --target node1

  # When the server decides to use copy instead of migration, the mode is ignored.
  # This is the case when using a remote pool.
  for mode in pull push relay; do
    echo "==> Check that a container can be copied to a different member and started with the same command (${mode} mode)"
    LXD_DIR="${LXD_ONE_DIR}" lxc copy c1 c2 --target node2 --mode "${mode}" --start

    echo "==> Check the copied container is running"
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c2)" = "RUNNING" ]

    LXD_DIR="${LXD_ONE_DIR}" lxc delete -f c2

    echo "==> Check that a container snapshot can be copied to a different member and started with the same command (${mode} mode)"
    LXD_DIR="${LXD_ONE_DIR}" lxc copy c1/snap0 c2 --target node2 --mode "${mode}" --start

    echo "==> Check the copied container is running"
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c2)" = "RUNNING" ]

    LXD_DIR="${LXD_ONE_DIR}" lxc delete -f c2

    echo "==> Check the instance copy can be triggered from any other member than the source with a final placement on a different member"
    LXD_DIR="${LXD_TWO_DIR}" lxc copy c-redirect-source c3 --target node3 --mode "${mode}" --start

    echo "==> Check the instance was placed on node3"
    LXD_DIR="${LXD_ONE_DIR}" lxc info c3 | grep -xF "Location: node3"

    echo "==> Check the copied container is running"
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c3)" = "RUNNING" ]

    LXD_DIR="${LXD_ONE_DIR}" lxc delete -f c3
  done

  # Cleanup
  lxc delete -f c1
  lxc delete -f cls:c1 cls:c-redirect-source
  lxc remote remove cls
  lxc config set core.https_address "${old_address}"
  lxc network delete foo
  lxc storage delete "${new_pool}"

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}
