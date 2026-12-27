test_clustering_enable() {
  # Override LXD_DIR for the test scope
  local LXD_DIR
  LXD_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
  spawn_lxd "${LXD_DIR}" false

  # Test specified core.https_address with no cluster.https_address
  [[ "$(lxc config get core.https_address)" =~ ^127\.0\.0\.1:[0-9]{4,5}$ ]]
  # Create a container.
  lxc storage create default dir
  lxc profile device add default root disk path="/" pool="default"
  lxc init --empty c1

  # Enable clustering.
  lxc cluster enable node1

  # Test the non-recursive mode to list cluster members.
  lxc query /1.0/cluster/members | jq --exit-status '.[0] == "/1.0/cluster/members/node1"'

  # Test the recursive mode to list cluster members.
  # The command implicitly sets the recursive=1 query paramter.
  lxc cluster list | grep -wF node1

  # The container is still there and now shows up as
  # being on node 1.
  [ "$(lxc list -f csv -c nL c1)" = "c1,node1" ]

  # Clustering can't be enabled on an already clustered instance.
  ! lxc cluster enable node2 || false

  # Delete the container
  lxc delete c1

  kill_lxd "${LXD_DIR}"

  # Test wildcard core.https_address with no cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set core.https_address=::
  # Enable clustering.
  ! lxc cluster enable node1 || false

  kill_lxd "${LXD_DIR}"

  # Test default port core.https_address with no cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set core.https_address=127.0.0.1
  # Enable clustering.
  lxc cluster enable node1
  lxc cluster list | grep -F 127.0.0.1:8443

  kill_lxd "${LXD_DIR}"

  # Test wildcard core.https_address with valid cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set core.https_address=:: cluster.https_address=127.0.0.1:8443
  # Enable clustering.
  lxc cluster enable node1
  lxc cluster list | grep -F 127.0.0.1:8443

  kill_lxd "${LXD_DIR}"

  # Test empty core.https_address with no cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config unset core.https_address
  # Enable clustering.
  ! lxc cluster enable node1 || false

  kill_lxd "${LXD_DIR}"

  # Test empty core.https_address with valid cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set core.https_address= cluster.https_address=127.0.0.1:8443
  # Enable clustering.
  lxc cluster enable node1
  lxc cluster list | grep -F 127.0.0.1:8443

  kill_lxd "${LXD_DIR}"

  # Test empty core.https_address with default port cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set core.https_address= cluster.https_address=127.0.0.1
  # Enable clustering.
  lxc cluster enable node1
  lxc cluster list | grep -F 127.0.0.1:8443

  kill_lxd "${LXD_DIR}"

  # Test covered cluster.https_address
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set core.https_address=127.0.0.1:8443 cluster.https_address=127.0.0.1:8443
  # Enable clustering.
  lxc cluster enable node1
  lxc cluster list | grep -F 127.0.0.1:8443

  kill_lxd "${LXD_DIR}"

  # Test cluster listener after reload
  mkdir "${LXD_DIR}"
  spawn_lxd "${LXD_DIR}" false

  lxc config set cluster.https_address=127.0.0.1:8443
  kill_go_proc "$(< "${LXD_DIR}/lxd.pid")"
  respawn_lxd "${LXD_DIR}" true
  # Enable clustering.
  lxc cluster enable node1
  lxc cluster list | grep -F 127.0.0.1:8443

  kill_lxd "${LXD_DIR}"
}

test_clustering_membership() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  # shellcheck disable=SC2153
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Neither server certificate can be deleted
  LXD_ONE_FINGERPRINT="$(cert_fingerprint "${LXD_ONE_DIR}/server.crt")"
  LXD_TWO_FINGERPRINT="$(cert_fingerprint "${LXD_TWO_DIR}/server.crt")"
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config trust remove "${LXD_ONE_FINGERPRINT}" || false
  ! LXD_DIR="${LXD_TWO_DIR}" lxc config trust remove "${LXD_ONE_FINGERPRINT}" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config trust remove "${LXD_TWO_FINGERPRINT}" || false
  ! LXD_DIR="${LXD_TWO_DIR}" lxc config trust remove "${LXD_TWO_FINGERPRINT}" || false

  # Configuration keys can be changed on any node.
  LXD_DIR="${LXD_TWO_DIR}" lxc config set cluster.offline_threshold 11
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster.offline_threshold)" = "11" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get cluster.offline_threshold)" = "11" ]

  # The preseeded network bridge exists on all nodes.
  # shellcheck disable=SC2154
  nsenter -m -n -t "$(< "${TEST_DIR}/ns/${ns1}/PID")" -- ip link show "${bridge}" > /dev/null
  nsenter -m -n -t "$(< "${TEST_DIR}/ns/${ns2}/PID")" -- ip link show "${bridge}" > /dev/null

  # Create a pending network and pool, to show that they are not
  # considered when checking if the joining node has all the required
  # networks and pools.
  LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 dir --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create net1 --target node2

  # Spawn a third node, using the non-leader node2 as join target.
  spawn_lxd_and_join_cluster "${cert}" 3 2 "${LXD_ONE_DIR}"

  # Spawn a fourth node, this will be a non-database node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Spawn a fifth node, using non-database node4 as join target.
  spawn_lxd_and_join_cluster "${cert}" 5 4 "${LXD_ONE_DIR}"

  # Wait a bit for raft roles to update.
  sleep 5

  # List all nodes, using clients points to different nodes and
  # checking which are database nodes and which are database-standby nodes.
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster list
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -xF -- '- database-leader'
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster list | grep -wFc "database-standby")" = "2" ]
  [ "$(LXD_DIR="${LXD_FIVE_DIR}" lxc cluster list | grep -wFc "database-voter")" = "2" ]

  # Show a single node
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node5 | grep -F "server_name: node5"

  # Client certificate are shared across all nodes.
  token="$(LXD_DIR=${LXD_ONE_DIR} lxc config trust add --name foo -q)"
  lxc remote add cluster 100.64.1.101:8443 --token="${token}"
  lxc remote set-url cluster https://100.64.1.102:8443
  lxc network list cluster: | grep -F "${bridge}"
  lxc remote remove cluster

  # Check info for single node (from local and remote node).
  LXD_DIR="${LXD_FIVE_DIR}" lxc cluster info node5
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster info node5

  sub_test "Check cluster members state is included with recursion=2"
  LXD_DIR="${LXD_TWO_DIR}" lxc query '/1.0/cluster/members?recursion=2' | jq --exit-status 'length == 5 and all(.[]; .server_name != "" and .state.sysinfo.logical_cpus > 0)'

  # Disable image replication
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.images_minimal_replica 1

  # Shutdown a database node, and wait a few seconds so it will be
  # detected as down.
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  sleep 11
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node3 | grep -xF "status: Offline"
  LXD_DIR="${LXD_TWO_DIR}" lxc query '/1.0/cluster/members?recursion=2' | jq --exit-status 'length == 5 and (map(select(.server_name == "node3"))[0].state == null) and all(.[] | select(.server_name != "node3"); .state != null)'

  # Gracefully remove a node and check trust certificate is removed.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF node4
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT COUNT(*) FROM identities WHERE type = 3 and name = "node4"')" = 1 ]
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster remove node4
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF node4 || false
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT COUNT(*) FROM identities WHERE type = 3 and name = "node4"')" = 0 ]

  # The node isn't clustered anymore.
  ! LXD_DIR="${LXD_FOUR_DIR}" lxc cluster list || false

  sub_test "Renaming a cluster member renames its server certificate trust store entry"
  # A renamed member's server certificate trust store entry (keyed by member name) must be renamed too. Otherwise the
  # entry is stranded under the old name and stays trusted after the member is removed (GHSA-q3xj-r9qq-p638).
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 3 and name = 'node5'")" = 1 ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster rename node5 node5renamed
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 3 and name = 'node5'")" = 0 ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 3 and name = 'node5renamed'")" = 1 ]
  # Rename back so the rest of the test is unaffected.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster rename node5renamed node5
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 3 and name = 'node5'")" = 1 ]

  # Generate a join token for the sixth node.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add --quiet node6)"

  # Check token is associated to correct name.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list-tokens | grep -wF node6 | grep -wF "${token}"

  # Spawn a sixth node, using join token.
  spawn_lxd_and_join_cluster "${cert}" 6 2 "${token}"

  # Check token has been deleted after join.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list-tokens
  ! LXD_DIR="${LXD_TWO_DIR}" lxc cluster list-tokens | grep -wF node6 || false

  # Generate a join token for a seventh node
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add --quiet node7)"

  # Check token is associated to correct name
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list-tokens | grep -wF node7 | grep -wF "${token}"

  # Revoke the token
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster revoke-token node7

  # Check token has been deleted
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list-tokens
  ! LXD_DIR="${LXD_TWO_DIR}" lxc cluster list-tokens | grep node7 || false

  # Set cluster token expiry to 30 seconds
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.join_token_expiry=30S

  # Generate a join token for an eigth and ninth node
  token_valid="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add --quiet node8)"

  # Spawn an eigth node, using join token.
  spawn_lxd_and_join_cluster "${cert}" 8 2 "${token_valid}"

  # This will cause the token to expire
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.join_token_expiry=1S
  token_expired="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add --quiet node9)"
  sleep 1.1

  # Spawn a ninth node, using join token.
  ! spawn_lxd_and_join_cluster "${cert}" 9 2 "${token_expired}" || false

  # Unset join_token_expiry which will set it to the default value of 3h
  LXD_DIR="${LXD_ONE_DIR}" lxc config unset cluster.join_token_expiry

  # shellcheck disable=SC2153
  LXD_DIR="${LXD_NINE_DIR}" lxd shutdown
  LXD_DIR="${LXD_EIGHT_DIR}" lxd shutdown
  LXD_DIR="${LXD_SIX_DIR}" lxd shutdown
  LXD_DIR="${LXD_FIVE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_NINE_DIR}/unix.socket"
  rm -f "${LXD_EIGHT_DIR}/unix.socket"
  rm -f "${LXD_SIX_DIR}/unix.socket"
  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_FIVE_DIR}"
  kill_lxd "${LXD_SIX_DIR}"
  kill_lxd "${LXD_EIGHT_DIR}"
  kill_lxd "${LXD_NINE_DIR}"
}

test_clustering_containers() {
  local pool_driver
  pool_driver="$(storage_backend "${LXD_INITIAL_DIR}")"

  echo "Create cluster with 3 nodes."
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  echo "Init a container on node2, using a client connected to node1."
  LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 testimage foo

  echo "The container is visible through both nodes."
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c nsL)" = "foo,STOPPED,node2" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c nsL)" = "foo,STOPPED,node2" ]

  echo "Start the container via node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc start foo
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c nsL)" = "foo,RUNNING,node2" ]

  echo "Trying to delete a node which has container results in an error."
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node2 || false

  echo "Exec a command in the container via node1."
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc exec foo -- hostname)" = "foo" ]

  echo "Pull, push and delete files from the container via node1."
  ! LXD_DIR="${LXD_ONE_DIR}" lxc file pull foo/non-existing-file "${TEST_DIR}/non-existing-file" || false
  mkdir "${TEST_DIR}/hello-world"
  echo "hello world" > "${TEST_DIR}/hello-world/text"
  LXD_DIR="${LXD_ONE_DIR}" lxc file push "${TEST_DIR}/hello-world/text" foo/hello-world-text
  LXD_DIR="${LXD_ONE_DIR}" lxc file pull foo/hello-world-text "${TEST_DIR}/hello-world-text"
  [ "$(< "${TEST_DIR}/hello-world-text")" = "hello world" ]
  rm "${TEST_DIR}/hello-world-text"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc file pull foo/hello-world-text -)" = "hello world" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc file push --recursive "${TEST_DIR}/hello-world" foo/
  rm -r "${TEST_DIR}/hello-world"
  LXD_DIR="${LXD_ONE_DIR}" lxc file pull --recursive foo/hello-world "${TEST_DIR}"
  [ "$(< "${TEST_DIR}/hello-world/text")" = "hello world" ]
  rm -r "${TEST_DIR}/hello-world"
  LXD_DIR="${LXD_ONE_DIR}" lxc file delete foo/hello-world/text
  ! LXD_DIR="${LXD_ONE_DIR}" lxc file pull foo/hello-world/text "${TEST_DIR}/hello-world-text" || false

  echo "Stop the container via node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc stop foo --force

  echo "Rename the container via node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc rename foo foo2
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c n)" = "foo2" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc rename foo2 foo

  echo "Show lxc.log via node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc info --show-log foo | grep -xF 'Log:'

  echo "Create, rename and delete a snapshot of the container via node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc snapshot foo foo-bak
  LXD_DIR="${LXD_ONE_DIR}" lxc info foo | grep -wF foo-bak
  LXD_DIR="${LXD_ONE_DIR}" lxc rename foo/foo-bak foo/foo-bak-2
  LXD_DIR="${LXD_ONE_DIR}" lxc delete foo/foo-bak-2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc info foo | grep -wF foo-bak-2 || false

  echo "Export from node1 the image that was imported on node2."
  LXD_DIR="${LXD_ONE_DIR}" lxc image export testimage "${TEST_DIR}/testimage"
  rm "${TEST_DIR}/testimage.tar"*

  echo "Create a container on node1 using the image that was stored on node2."
  LXD_DIR="${LXD_TWO_DIR}" lxc launch --target node1 testimage bar
  LXD_DIR="${LXD_TWO_DIR}" lxc stop bar --force
  LXD_DIR="${LXD_ONE_DIR}" lxc delete bar
  ! LXD_DIR="${LXD_TWO_DIR}" lxc list -c n | grep -wF bar || false

  echo "Create a container on node1 using a snapshot from node2."
  LXD_DIR="${LXD_ONE_DIR}" lxc snapshot foo foo-bak
  LXD_DIR="${LXD_TWO_DIR}" lxc copy foo/foo-bak bar --target node1
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L bar)" = "node1" ]
  LXD_DIR="${LXD_THREE_DIR}" lxc delete bar

  echo "Copy the container on node2 without specifying a target, using a client connected to non-source node1."
  # Ensure the source container is on node2
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L foo)" = "node2" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc copy foo auto-copy
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c n auto-copy)" = "auto-copy" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L auto-copy)" != "node2" ]
  LXD_DIR="${LXD_THREE_DIR}" lxc delete auto-copy

  echo "Refresh a container and check its placement afterwards."
  # Create stopped base container.
  LXD_DIR="${LXD_ONE_DIR}" lxc copy foo test-refresh --target node1

  # Create additional target project.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create foo
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="data" --project foo

  # Copies between members forward requests over the cluster port, so track the connections they leave behind.
  local conns_before
  conns_before="$(cluster_member_connections "${ns1}" | wc -l)"

  # Perform copy/refresh matrix test from every cluster member to ensure the request forwards work as expected
  # and test with both started and stopped containers.
  for state in "" "--start"; do
    for project in "default" "foo"; do
      for member in "node1" "node2" "node3"; do
        echo "Copy base container to target ${member}."
        # shellcheck disable=SC2248
        LXD_DIR="${LXD_ONE_DIR}" lxc copy test-refresh test-refresh-target --target "${member}" --target-project "${project}" ${state}

        echo "Check placement is correct."
        LXD_DIR="${LXD_ONE_DIR}" lxc info test-refresh-target --project "${project}" | grep -xF "Location: ${member}"

        echo "Refresh target container."
        if [ "${state}" = "--start" ]; then
          local expected_error

          echo "Refresh should be blocked if the instance is running."

          # When using a remote driver or when copying on the same member the internal copy is used instead of the migration protocol.
          if [ "${pool_driver}" != "ceph" ] && [ "${member}" != "node1" ]; then
            expected_error='Error: Cannot refresh running instance "test-refresh-target"'
          else
            expected_error="Error: Failed getting exclusive access to target instance: Instance is running"
          fi

          [ "$(LXD_DIR="${LXD_ONE_DIR}" CLIENT_DEBUG="" SHELL_TRACING="" lxc copy test-refresh test-refresh-target --refresh --target-project "${project}" 2>&1)" = "${expected_error}" ]
        else
          LXD_DIR="${LXD_ONE_DIR}" lxc copy test-refresh test-refresh-target --refresh --target-project "${project}"
        fi

        echo "Check placement hasn't changed during refresh."
        LXD_DIR="${LXD_ONE_DIR}" lxc info test-refresh-target --project "${project}" | grep -xF "Location: ${member}"

        echo "Check project hasn't changed during refresh."
        LXD_DIR="${LXD_ONE_DIR}" lxc info test-refresh-target --project "${project}"

        LXD_DIR="${LXD_ONE_DIR}" lxc delete -f test-refresh-target --project "${project}"
      done
    done
  done

  echo "Check the copies between members left no connections open on node1."
  # The client keeps an events websocket open for up to a minute after an operation it waited on, so wait a little longer than that.
  local conns_after
  for _ in $(seq 90); do
    conns_after="$(cluster_member_connections "${ns1}" | wc -l)"
    [ "${conns_after}" -gt "${conns_before}" ] || break
    sleep 1
  done

  if [ "${conns_after}" -gt "${conns_before}" ]; then
    echo "ERROR: node1 has ${conns_after} connections on the cluster port, expected at most ${conns_before}:"
    cluster_member_connections "${ns1}"
    exit 1
  fi

  LXD_DIR="${LXD_ONE_DIR}" lxc delete -f test-refresh
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo

  echo "Refresh copy when target does not exist yet should create the target."
  LXD_DIR="${LXD_ONE_DIR}" lxc copy foo refresh-new --refresh --target node3
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L refresh-new)" = "node3" ]

  echo "Subsequent refresh should succeed with the target already in place."
  LXD_DIR="${LXD_ONE_DIR}" lxc copy foo refresh-new --refresh
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L refresh-new)" = "node3" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc delete -f refresh-new

  echo "Copy the container on node2 to node3, using a client connected to node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc copy foo bar --target node3
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L bar)" = "node3" ]

  echo "Move the container on node3 to node1, using a client connected to node2 and a different container name than the original one."
  echo "Verify volatile.apply_template config key is preserved."
  local initial_template
  initial_template="$(LXD_DIR="${LXD_TWO_DIR}" lxc config get bar volatile.apply_template)"

  LXD_DIR="${LXD_TWO_DIR}" lxc move bar egg --target node2
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L egg)" = "node2" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get egg volatile.apply_template)" = "${initial_template}" ]

  echo "Move back to node3 the container on node1, keeping the same name."
  LXD_DIR="${LXD_TWO_DIR}" lxc move egg --target node3
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L egg)" = "node3" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get egg volatile.apply_template)" = "${initial_template}" ]

  echo "Live migration is not supported for containers."
  LXD_DIR="${LXD_TWO_DIR}" lxc start egg
  ! LXD_DIR="${LXD_TWO_DIR}" lxc move egg --target node1 || false
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c sL egg)" = "RUNNING,node3" ]
  LXD_DIR="${LXD_TWO_DIR}" lxc stop -f egg

  echo "Create backup that will make the instance impossible to move."
  LXD_DIR="${LXD_THREE_DIR}" lxc query -X POST --wait -d '{"name":"eggroll"}' /1.0/instances/egg/backups
  echo "Move should fail and container should remain on node3."
  [ "$(LXD_DIR="${LXD_THREE_DIR}" CLIENT_DEBUG="" SHELL_TRACING="" lxc move egg --target node2 2>&1)" = "Error: Migration API failure: Instance has backups" ]
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc list -f csv -c nsL egg)" = "egg,STOPPED,node3" ]

  LXD_DIR="${LXD_THREE_DIR}" lxc delete egg

  echo "Shutdown node 2, wait for it to be considered offline, and list containers."
  LXD_DIR="${LXD_THREE_DIR}" lxc config set cluster.offline_threshold 11
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  sleep 11
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c ns)" = "foo,ERROR" ]

  echo "For an instance on an offline member, we can get its config but not use recursion nor get instance state."
  LXD_DIR="${LXD_ONE_DIR}" lxc config show foo
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/foo" | jq --exit-status '.status == "Error"'
  ! LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/foo?recursion=1" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/foo/state" || false

  echo "Init a container without specifying any target. It will be placed on node1 since node2 is offline and both node1 and node3 have zero containers, but node1 has a lower node ID."
  LXD_DIR="${LXD_THREE_DIR}" lxc init --empty bar
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc list -f csv -c L bar)" = "node1" ]

  echo "Init a container without specifying any target. It will be placed on node3 since node2 is offline and node1 already has a container."
  LXD_DIR="${LXD_THREE_DIR}" lxc init --empty egg
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc list -f csv -c L egg)" = "node3" ]

  LXD_DIR="${LXD_ONE_DIR}" lxc delete egg bar

  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}

test_clustering_storage() {
  # The random storage backend is not supported in clustering tests,
  # since we need to have the same storage driver on all nodes, so use the driver chosen for the standalone pool.
  local poolDriver
  poolDriver="$(storage_backend "${LXD_INITIAL_DIR}")"

  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  # The state of the preseeded storage pool shows up as CREATED
  LXD_DIR="${LXD_ONE_DIR}" lxc storage list | grep -wF data | grep -wF CREATED

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # The state of the preseeded storage pool is still CREATED
  LXD_DIR="${LXD_ONE_DIR}" lxc storage list | grep -wF data | grep -wF CREATED

  # Check both nodes show preseeded storage pool created.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'data' AND nodes.name = 'node1'")" = "node1,1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'data' AND nodes.name = 'node2'")" = "node2,1" ]

  if [ "${poolDriver}" != "ceph" ]; then
    # Create a volume on node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create data web
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list data | grep -F web | grep -wF node1
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume list data | grep -F web | grep -wF node1

    # Since the volume name is unique to node1, it's possible to show, rename,
    # get the volume without specifying the --target parameter.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show data web | grep -F "location: node1"
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume rename data web webbaz
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume rename data webbaz web
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume get data web size

    # Create another volume on node2 with the same name of the one on
    # node1.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create --target node2 data web

    # Trying to show, rename or delete the web volume without --target
    # fails, because it's not unique.
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show data web || false
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage volume rename data web webbaz || false
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete data web || false

    LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c1 --target node1
    LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c2 --target node2
    LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c3 --target node2

    LXD_DIR="${LXD_TWO_DIR}" lxc config device add c1 web disk pool=data source=web path=/mnt/web
    LXD_DIR="${LXD_TWO_DIR}" lxc config device add c2 web disk pool=data source=web path=/mnt/web

    # Specifying the --target parameter shows the proper volume.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show --target node1 data web | grep -F "location: node1"
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show --target node2 data web | grep -F "location: node2"

    # Editing a volume from stdin honors --target and leaves the same-named volume on the other member untouched.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show --target node1 data web | sed 's/^description:.*/description: edited-node1/' | LXD_DIR="${LXD_TWO_DIR}" lxc storage volume edit --target node1 data web
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc storage volume get --target node1 data web description --property)" = "edited-node1" ]
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc storage volume get --target node2 data web description --property || echo fail)" = "" ]

    # Rename updates the disk devices that refer to the disk.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume rename --target node1 data web webbaz

    [ "$(LXD_DIR=${LXD_TWO_DIR} lxc config device get c1 web source)" = "webbaz" ]
    [ "$(LXD_DIR=${LXD_TWO_DIR} lxc config device get c2 web source)" = "web" ]

    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume rename --target node2 data web webbaz

    [ "$(LXD_DIR=${LXD_TWO_DIR} lxc config device get c1 web source)" = "webbaz" ]
    [ "$(LXD_DIR=${LXD_TWO_DIR} lxc config device get c2 web source)" = "webbaz" ]

    LXD_DIR="${LXD_TWO_DIR}" lxc config device remove c1 web

    # Renaming a local storage volume when attached via profile succeeds.
    LXD_DIR="${LXD_TWO_DIR}" lxc profile create stovol-webbaz
    LXD_DIR="${LXD_TWO_DIR}" lxc profile device add stovol-webbaz webbaz disk pool=data source=webbaz path=/mnt/web

    LXD_DIR="${LXD_TWO_DIR}" lxc profile add c3 stovol-webbaz # c2 and c3 both have webbaz attached

    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume rename --target node2 data webbaz webbaz2
    [ "$(LXD_DIR=${LXD_TWO_DIR} lxc profile device get stovol-webbaz webbaz source)" = "webbaz2" ]
    [ "$(LXD_DIR=${LXD_TWO_DIR} lxc config device get c2 web source)" = "webbaz2" ]

    LXD_DIR="${LXD_TWO_DIR}" lxc profile remove c3 stovol-webbaz
    LXD_DIR="${LXD_TWO_DIR}" lxc profile delete stovol-webbaz

    # Clean up.
    LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 c2 c3

    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete --target node2 data webbaz2

    # Since now there's only one volume in the pool left named webbaz,
    # it's possible to delete it without specifying --target.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete data webbaz
  fi

  # Ensure cleanup of the cluster's data pool to not leave any traces behind when we are using a different driver besides dir.
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_TWO_DIR}" lxc storage delete data

  # Ensure there are no left over storage pools in the preseeded cluster.
  LXD_DIR="${LXD_ONE_DIR}" lxc storage list -f json | jq --exit-status 'length == 0'

  # Trying to pass config values other than 'source' results in an error
  ! LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir source=/foo size=123 --target node1 || false

  # Test storage pool node state tracking using a dir pool.
  if [ "${poolDriver}" = "dir" ]; then
    # Create pending nodes.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" --target node1
    LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" --target node2
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node1'")" = "node1,0" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node2'")" = "node2,0" ]

    # Modify first pending node with invalid config and check it fails and all nodes are pending.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage set pool1 source=/tmp/not/exist --target node1
    ! LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" || false
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node1'")" = "node1,0" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node2'")" = "node2,0" ]

    # Run create on second node, so it succeeds and then fails notifying first node.
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" || false
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node1'")" = "node1,0" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node2'")" = "node2,1" ]

    # Check we cannot update global config while in pending state.
    ! LXD_DIR="${LXD_ONE_DIR}" lxc storage set pool1 rsync.bwlimit 10 || false
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage set pool1 rsync.bwlimit 10 || false

    # Check can delete pending pool and created nodes are cleaned up.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage show pool1 --target=node2
    LXD_TWO_SOURCE="$(LXD_DIR="${LXD_TWO_DIR}" lxc storage get pool1 source --target=node2)"
    stat "${LXD_TWO_SOURCE}/containers"
    LXD_DIR="${LXD_ONE_DIR}" lxc storage delete pool1
    ! stat "${LXD_TWO_SOURCE}/containers" || false

    # Create new partially created pool and check we can fix it.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" source=/tmp/not/exist --target node1
    LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" --target node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 | grep -F status: | grep -wF Pending
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" || false
    LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 | grep -F status: | grep -wF Errored
    LXD_DIR="${LXD_ONE_DIR}" lxc storage unset pool1 source --target node1
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" rsync.bwlimit=1000 || false # Check global config is rejected on re-create.
    LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}"
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" || false # Check re-create after successful create is rejected.
    LXD_ONE_SOURCE="$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get pool1 source --target=node1)"
    LXD_TWO_SOURCE="$(LXD_DIR="${LXD_TWO_DIR}" lxc storage get pool1 source --target=node2)"
    stat "${LXD_ONE_SOURCE}/containers"
    stat "${LXD_TWO_SOURCE}/containers"

    # Check both nodes marked created.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node1'")" = "node1,1" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,storage_pools_nodes.state FROM nodes JOIN storage_pools_nodes ON storage_pools_nodes.node_id = nodes.id JOIN storage_pools ON storage_pools.id = storage_pools_nodes.storage_pool_id WHERE storage_pools.name = 'pool1' AND nodes.name = 'node2'")" = "node2,1" ]

    # Check copying storage volumes works.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 vol1 --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume copy pool1/vol1 pool1/vol1 --target=node1 --destination-target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume copy pool1/vol1 pool1/vol1 --target=node1 --destination-target=node2 --refresh
    LXD_DIR="${LXD_ONE_DIR}" lxc project create foo

    # Check project-specific node settings work.
    LXD_DIR="${LXD_ONE_DIR}" lxc config set storage.project.foo.images_volume=pool1/vol1
    LXD_DIR="${LXD_TWO_DIR}" lxc config set storage.project.foo.images_volume=pool1/vol1
    LXD_DIR="${LXD_ONE_DIR}" lxc config set storage.project.foo.backups_volume=pool1/vol1
    LXD_DIR="${LXD_TWO_DIR}" lxc config set storage.project.foo.backups_volume=pool1/vol1
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get "storage.project.foo.images_volume")" = "pool1/vol1" ]
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get "storage.project.foo.images_volume")" = "pool1/vol1" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get "storage.project.foo.backups_volume")" = "pool1/vol1" ]
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get "storage.project.foo.backups_volume")" = "pool1/vol1" ]
    ! LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1 --target=node1 || false
    LXD_DIR="${LXD_ONE_DIR}" lxc config unset storage.project.foo.images_volume
    LXD_DIR="${LXD_TWO_DIR}" lxc config unset storage.project.foo.images_volume
    LXD_DIR="${LXD_ONE_DIR}" lxc config unset storage.project.foo.backups_volume
    LXD_DIR="${LXD_TWO_DIR}" lxc config unset storage.project.foo.backups_volume

    # Check volumes attached to an instance cannot be used for daemon storage on the instance's member only.
    LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 --target node1 -s pool1
    LXD_DIR="${LXD_ONE_DIR}" lxc config device add c1 vol1 disk pool=pool1 source=vol1 path=/mnt
    ! output=$(LXD_DIR="${LXD_ONE_DIR}" lxc config set storage.project.foo.images_volume=pool1/vol1 2>&1) || false
    [[ "${output}" == *'Storage volume "pool1/vol1" is attached to instance "c1" in project "default"' ]]
    ! output=$(LXD_DIR="${LXD_ONE_DIR}" lxc config set storage.backups_volume=pool1/vol1 2>&1) || false
    [[ "${output}" == *'Storage volume "pool1/vol1" is attached to instance "c1" in project "default"' ]]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get storage.project.foo.images_volume || echo fail)" = "" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get storage.backups_volume || echo fail)" = "" ]
    LXD_DIR="${LXD_TWO_DIR}" lxc config set storage.project.foo.images_volume=pool1/vol1
    LXD_DIR="${LXD_TWO_DIR}" lxc config unset storage.project.foo.images_volume
    LXD_DIR="${LXD_ONE_DIR}" lxc delete c1

    # Check volumes attached to a profile cannot be used for daemon storage on any member.
    LXD_DIR="${LXD_ONE_DIR}" lxc profile create daemon-storage
    LXD_DIR="${LXD_ONE_DIR}" lxc profile device add daemon-storage vol1 disk pool=pool1 source=vol1 path=/mnt
    for lxd_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}"; do
      ! output=$(LXD_DIR="${lxd_dir}" lxc config set storage.project.foo.backups_volume=pool1/vol1 2>&1) || false
      [[ "${output}" == *'Storage volume "pool1/vol1" is attached to profile "daemon-storage" in project "default"' ]]
      [ "$(LXD_DIR="${lxd_dir}" lxc config get storage.project.foo.backups_volume || echo fail)" = "" ]
    done

    LXD_DIR="${LXD_ONE_DIR}" lxc profile delete daemon-storage

    # Check project-specific daemon storage volumes are only in use on the member they are configured on.
    LXD_DIR="${LXD_ONE_DIR}" lxc config set storage.project.foo.images_volume=pool1/vol1
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get "storage.project.foo.images_volume" || echo fail)" = "" ]
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 vol1-src --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 vol1-src --target=node2
    for lxd_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}"; do
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume delete pool1 vol1 --target=node1 2>&1) || false
      [[ "${output}" == *"Error: The storage volume is still in use" ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume rename pool1 vol1 vol1-renamed --target=node1 2>&1) || false
      [[ "${output}" == *"Error: Volume is used by LXD itself and cannot be renamed" ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume snapshot pool1 vol1 --target=node1 2>&1) || false
      [[ "${output}" == *"Error: Volume is in use by daemon and does not have backups or snapshots" ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume export pool1 vol1 "${TEST_DIR}/vol1.tar.gz" --target=node1 2>&1) || false
      [[ "${output}" == *"Volume is in use by daemon and does not have backups or snapshots"* ]]
      [ ! -e "${TEST_DIR}/vol1.tar.gz" ]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume copy pool1/vol1 pool1/vol1-copy --target=node1 --destination-target=node1 2>&1) || false
      [[ "${output}" == *"Volume is in use"* ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume copy pool1/vol1 pool1/vol1-copy --target=node1 --destination-target=node2 2>&1) || false
      [[ "${output}" == *"Volume is in use"* ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume move pool1/vol1 pool1/vol1-copy --target=node1 --destination-target=node1 2>&1) || false
      [[ "${output}" == *"Volume is in use"* ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume move pool1/vol1 pool1/vol1-copy --target=node1 --destination-target=node2 2>&1) || false
      [[ "${output}" == *"Volume is in use"* ]]
      ! LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show pool1 vol1-copy --target=node1 || false
      ! LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show pool1 vol1-copy --target=node2 || false

      # The volume cannot be the target of a refresh from either member.
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume copy pool1/vol1-src pool1/vol1 --target=node1 --destination-target=node1 --refresh 2>&1) || false
      [[ "${output}" == *"Volume is in use"* ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume copy pool1/vol1-src pool1/vol1 --target=node2 --destination-target=node1 --refresh 2>&1) || false
      [[ "${output}" == *"Volume is in use"* ]]

      # Only the size, description, and user.* keys can be changed, via either PUT or PATCH.
      ! output=$(LXD_DIR="${lxd_dir}" lxc storage volume set pool1 vol1 security.shared=true --target=node1 2>&1) || false
      [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]
      ! output=$(LXD_DIR="${lxd_dir}" lxc query -X PATCH "/1.0/storage-pools/pool1/volumes/custom/vol1?target=node1" -d '{"config":{"security.shared":"true"}}' 2>&1) || false
      [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]
      [ "$(LXD_DIR="${lxd_dir}" lxc storage volume get pool1 vol1 security.shared --target=node1 || echo fail)" = "" ]
      LXD_DIR="${lxd_dir}" lxc query -X PATCH "/1.0/storage-pools/pool1/volumes/custom/vol1?target=node1" -d '{"description":"Daemon storage"}'
      [ "$(LXD_DIR="${lxd_dir}" lxc storage volume get pool1 vol1 --property description --target=node1)" = "Daemon storage" ]
      LXD_DIR="${lxd_dir}" lxc storage volume set pool1 vol1 --property description="" --target=node1
      LXD_DIR="${lxd_dir}" lxc storage volume set pool1 vol1 size=1GiB --target=node1
      LXD_DIR="${lxd_dir}" lxc storage volume set pool1 vol1 user.foo=bar --target=node1
      [ "$(LXD_DIR="${lxd_dir}" lxc storage volume get pool1 vol1 user.foo --target=node1)" = "bar" ]
      LXD_DIR="${lxd_dir}" lxc storage volume unset pool1 vol1 user.foo --target=node1
      [ "$(LXD_DIR="${lxd_dir}" lxc storage volume get pool1 vol1 size --target=node1)" = "1GiB" ]
      LXD_DIR="${lxd_dir}" lxc storage volume unset pool1 vol1 size --target=node1
    done

    # The volume with the same name on node2 is not used by node2 so is unaffected.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume snapshot pool1 vol1 snapUnused --target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1/snapUnused --target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume export pool1 vol1 "${TEST_DIR}/vol1.tar.gz" --target=node2
    rm "${TEST_DIR}/vol1.tar.gz"
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume copy pool1/vol1 pool1/vol1-copy --target=node2 --destination-target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1-copy --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume copy pool1/vol1-src pool1/vol1 --target=node1 --destination-target=node2 --refresh
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume set pool1 vol1 user.foo=bar --target=node2
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 vol1 user.foo --target=node2)" = "bar" ]
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume unset pool1 vol1 user.foo --target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1-src --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1-src --target=node2

    sub_test "Verify daemon storage volumes require can_edit on server"
    local dv_conf dv_token
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group create daemon-volumes
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add daemon-volumes project default can_view
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add daemon-volumes project default storage_volume_manager
    dv_token="$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity create tls/daemon-volumes-user --quiet --group daemon-volumes)"
    dv_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
    LXD_CONF="${dv_conf}" gen_cert_and_key "client"

    # Connect to node2 so that requests for the daemon volume on node1 are forwarded.
    LXD_TWO_ADDR="$(LXD_DIR="${LXD_TWO_DIR}" lxc config get core.https_address)"
    LXD_CONF="${dv_conf}" lxc remote add dv "https://${LXD_TWO_ADDR}" --token "${dv_token}"

    # The volume with the same name on node2 is not used by node2, so volume level permissions are sufficient.
    LXD_CONF="${dv_conf}" lxc_remote storage volume set dv:pool1 vol1 user.fine=grained --target=node2
    LXD_CONF="${dv_conf}" lxc_remote storage volume unset dv:pool1 vol1 user.fine --target=node2

    # Volume level permissions are sufficient to view the daemon volume on node1, but not to modify it.
    LXD_CONF="${dv_conf}" lxc_remote storage volume show dv:pool1 vol1 --target=node1
    ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume set dv:pool1 vol1 user.fine=grained --target=node1 2>&1)" || false
    [[ "${output}" == *"Forbidden" ]]
    ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume snapshot dv:pool1 vol1 --target=node1 2>&1)" || false
    [[ "${output}" == *"Forbidden" ]]
    ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume export dv:pool1 vol1 "${TEST_DIR}/vol1.tar.gz" --target=node1 2>&1)" || false
    [[ "${output}" == *"Forbidden" ]]
    [ ! -e "${TEST_DIR}/vol1.tar.gz" ]
    ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume delete dv:pool1 vol1 --target=node1 2>&1)" || false
    [[ "${output}" == *"Forbidden" ]]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 vol1 user.fine --target=node1 || echo fail)" = "" ]

    # With can_edit on server, the same restrictions apply as for an admin.
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add daemon-volumes server can_edit
    LXD_CONF="${dv_conf}" lxc_remote storage volume set dv:pool1 vol1 user.fine=grained --target=node1
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 vol1 user.fine --target=node1)" = "grained" ]
    LXD_CONF="${dv_conf}" lxc_remote storage volume unset dv:pool1 vol1 user.fine --target=node1
    ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume set dv:pool1 vol1 security.shared=true --target=node1 2>&1)" || false
    [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]

    LXD_DIR="${LXD_ONE_DIR}" lxc auth identity delete tls/daemon-volumes-user
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group delete daemon-volumes
    rm -rf "${dv_conf}"
    LXD_DIR="${LXD_ONE_DIR}" lxc config unset storage.project.foo.images_volume

    # Check copying storage volumes works on projects.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume copy pool1/vol1 pool1/vol1 --target=node1 --destination-target=node2 --target-project foo
    ! LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo || false

    # Check snapshotting storage volumes works.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume snapshot pool1 custom/vol1 snapNode1 --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume snapshot pool1 custom/vol1 snapNode2 --target=node2
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume info pool1 custom/vol1 --target=node1 | grep -cF snapNode1)" = 1 ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume info pool1 custom/vol1 --target=node2 | grep -cF snapNode2)" = 1 ]

    # Check updating storage volume snapshots works when LXD is clustered.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume set pool1 vol1/snapNode1 --property description=updated --target=node1
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 vol1/snapNode1 --property description --target=node1)" = "updated" ]

    # Check deleting storage volume snapshots works when LXD is clustered.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1/snapNode1 --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1/snapNode2 --target=node2
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume info pool1 custom/vol1 --target=node1 | grep -cF snapNode1)" = 0 ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume info pool1 custom/vol1 --target=node2 | grep -cF snapNode2)" = 0 ]

    # Check renaming storage volume works.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 vol2 --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume move pool1/vol2 pool1/vol3 --target=node1
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show pool1 vol3 | grep -wF node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume move pool1/vol3 pool1/vol2 --target=node1 --destination-target=node2
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show pool1 vol2 | grep -wF node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume rename pool1 vol2 vol3 --target=node2
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show pool1 vol3 | grep -wF node2

    sub_test "Verify cross-member volume move cannot move a same-named volume in another project"
    LXD_DIR="${LXD_ONE_DIR}" lxc project create proj-a
    LXD_DIR="${LXD_ONE_DIR}" lxc project create proj-b
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 samevol user.owner=proj-a --target=node1 --project proj-a
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 samevol user.owner=proj-b --target=node1 --project proj-b
    echo proj-a > "${LXD_ONE_SOURCE}/custom/proj-a_samevol/owner"
    echo proj-b > "${LXD_ONE_SOURCE}/custom/proj-b_samevol/owner"

    # Request a move of proj-a's volume to node2, but set the project in the request body to proj-b.
    LXD_DIR="${LXD_ONE_DIR}" lxc query --wait --request POST "/1.0/storage-pools/pool1/volumes/custom/samevol?project=proj-a&target=node2" \
      --data '{"name": "samevol", "pool": "pool1", "migration": true, "project": "proj-b", "source": {"location": "node1"}}'

    # proj-b's volume must be untouched and still on node1.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list pool1 --project proj-b --format csv --columns nL)" = "samevol,node1" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 samevol user.owner --target=node1 --project proj-b)" = "proj-b" ]
    [ "$(< "${LXD_ONE_SOURCE}/custom/proj-b_samevol/owner")" = "proj-b" ]
    ! stat "${LXD_TWO_SOURCE}/custom/proj-b_samevol" || false

    # Only proj-a's volume is moved, and it remains in proj-a.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list pool1 --project proj-a --format csv --columns nL)" = "samevol,node2" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 samevol user.owner --target=node2 --project proj-a)" = "proj-a" ]
    [ "$(< "${LXD_TWO_SOURCE}/custom/proj-a_samevol/owner")" = "proj-a" ]
    ! stat "${LXD_ONE_SOURCE}/custom/proj-a_samevol" || false

    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 samevol --target=node2 --project proj-a
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 samevol --target=node1 --project proj-b

    sub_test "Verify volume move between cluster members and projects at the same time"
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 movevol user.owner=proj-a --target=node1 --project proj-a
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 movevol user.owner=proj-b --target=node1 --project proj-b
    echo proj-a > "${LXD_ONE_SOURCE}/custom/proj-a_movevol/owner"
    echo proj-b > "${LXD_ONE_SOURCE}/custom/proj-b_movevol/owner"

    # Move proj-a's volume from node1 to node2 and into proj-b, which already has a same-named volume on node1.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume move pool1/movevol pool1/movevol --project proj-a --target=node1 --destination-target=node2 --target-project proj-b

    # The volume is gone from proj-a on both members.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list pool1 --project proj-a --format csv --columns nL || echo fail)" = "" ]
    ! stat "${LXD_ONE_SOURCE}/custom/proj-a_movevol" || false
    ! stat "${LXD_TWO_SOURCE}/custom/proj-a_movevol" || false

    # The moved volume is in proj-b on node2, with its config and data preserved.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list pool1 --project proj-b --format csv --columns nL | sort)" = "movevol,node1
movevol,node2" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 movevol user.owner --target=node2 --project proj-b)" = "proj-a" ]
    [ "$(< "${LXD_TWO_SOURCE}/custom/proj-b_movevol/owner")" = "proj-a" ]

    # proj-b's existing volume on node1 is untouched.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get pool1 movevol user.owner --target=node1 --project proj-b)" = "proj-b" ]
    [ "$(< "${LXD_ONE_SOURCE}/custom/proj-b_movevol/owner")" = "proj-b" ]

    sub_test "Verify cross-member volume move requires can_edit on the volume being moved"
    local mv_conf mv_token mv_req
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 authvol --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 authvol --target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group create volume-movers
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add volume-movers project default can_view
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add volume-movers storage_volume authvol can_view project=default pool=pool1 type=custom location=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add volume-movers storage_volume authvol can_edit project=default pool=pool1 type=custom location=node2
    mv_token="$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity create tls/volume-mover --quiet --group volume-movers)"
    mv_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
    LXD_CONF="${mv_conf}" gen_cert_and_key "client"
    LXD_CONF="${mv_conf}" lxc remote add mv "https://$(LXD_DIR="${LXD_ONE_DIR}" lxc config get core.https_address)" --token "${mv_token}"

    # The target query parameter is the destination member, so the request names the volume of the same name on
    # node2, which the identity can edit, while it moves the volume on node1.
    mv_req='{"name": "authvol-moved", "migration": true, "source": {"location": "node1"}}'
    ! output="$(LXD_CONF="${mv_conf}" lxc_remote query --wait --request POST "mv:/1.0/storage-pools/pool1/volumes/custom/authvol?target=node2" --data "${mv_req}" 2>&1)" || false
    [[ "${output}" == *"Forbidden" ]]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list pool1 --format csv --columns nL | grep -F authvol | sort)" = "authvol,node1
authvol,node2" ]

    LXD_DIR="${LXD_ONE_DIR}" lxc auth identity delete tls/volume-mover
    LXD_DIR="${LXD_ONE_DIR}" lxc auth group delete volume-movers
    rm -rf "${mv_conf}"
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 authvol --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 authvol --target=node2

    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 movevol --target=node1 --project proj-b
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 movevol --target=node2 --project proj-b
    LXD_DIR="${LXD_ONE_DIR}" lxc project delete proj-a
    LXD_DIR="${LXD_ONE_DIR}" lxc project delete proj-b

    # Delete pool and check cleaned up.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1 --target=node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1 --target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol1 --target=node2 --project=foo
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 vol3 --target=node2
    LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo
    LXD_DIR="${LXD_TWO_DIR}" lxc storage delete pool1
    ! stat "${LXD_ONE_SOURCE}/containers" || false
    ! stat "${LXD_TWO_SOURCE}/containers" || false

    sub_test "Verify node-specific storage pool config is applied on local pool creation"

    # Create temporary directories to use as node-specific sources for a new pool.
    pool2_node1_source="$(mktemp -d "${TEST_DIR}/pool2-node1-XXXXXX")"
    pool2_node2_source="$(mktemp -d "${TEST_DIR}/pool2-node2-XXXXXX")"

    # Register a distinct source directory per node in the pending pool record.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool2 dir "source=${pool2_node1_source}" --target node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool2 dir "source=${pool2_node2_source}" --target node2

    # Finalize the pool: this triggers storagePoolsPostCluster on the leader (node1).
    # Without the fix (passing req instead of nodeReq), the leader ignores its own
    # node-specific source and uses the default data-directory path instead.
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool2 dir

    # Confirm each node reflects its own node-specific source directory.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get pool2 source --target node1)" = "${pool2_node1_source}" ]
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get pool2 source --target node2)" = "${pool2_node2_source}" ]

    LXD_DIR="${LXD_ONE_DIR}" lxc storage delete pool2
    rm -rf "${pool2_node1_source}" "${pool2_node2_source}"
  fi

  # Set up node-specific storage pool keys for the selected backend.
  driver_config=""
  if [ "${poolDriver}" = "btrfs" ] || [ "${poolDriver}" = "lvm" ] || [ "${poolDriver}" = "zfs" ]; then
      driver_config="size=1GiB"
  fi

  # Define storage pools on the two nodes
  driver_config_node1="${driver_config}"
  driver_config_node2="${driver_config}"

  if [ "${poolDriver}" = "zfs" ]; then
      driver_config_node1="${driver_config_node1} zfs.pool_name=pool1-$(basename "${TEST_DIR}")-${ns1}"
      driver_config_node2="${driver_config_node1} zfs.pool_name=pool1-$(basename "${TEST_DIR}")-${ns2}"
  fi

  if [ "${poolDriver}" = "lvm" ]; then
      driver_config_node1="${driver_config_node1} lvm.vg_name=pool1-$(basename "${TEST_DIR}")-${ns1}"
      driver_config_node2="${driver_config_node1} lvm.vg_name=pool1-$(basename "${TEST_DIR}")-${ns2}"
  fi

  if [ -n "${driver_config_node1}" ]; then
    # shellcheck disable=SC2086
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" ${driver_config_node1} --target node1
  else
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" --target node1
  fi

  LXD_DIR="${LXD_TWO_DIR}" lxc storage show pool1 | grep -wF node1
  ! LXD_DIR="${LXD_TWO_DIR}" lxc storage show pool1 | grep -wF node2 || false
  if [ -n "${driver_config_node2}" ]; then
    # shellcheck disable=SC2086
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" ${driver_config_node2} --target node2
  else
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" --target node2
  fi
  LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 | grep -F status: | grep -wF Pending

  # A container can't be created when associated with a pending pool.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 -s pool1 --empty bar || false

  # The source config key is not legal for the final pool creation
  if [ "${poolDriver}" = "dir" ]; then
    ! LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir source=/foo || false
  fi

  # Create the storage pool
  if [ "${poolDriver}" = "lvm" ]; then
      LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" volume.size="${DEFAULT_VOLUME_SIZE}"
  elif [ "${poolDriver}" = "ceph" ]; then
      LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}" volume.size="${DEFAULT_VOLUME_SIZE}" ceph.osd.pg_num=16 ceph.osd.pool_name="lxdtest-$(basename "${TEST_DIR}")-pool1"
  else
      LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 "${poolDriver}"
  fi
  LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 | grep -F status: | grep -wF Created

  # Add the new pool to the default profile
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk pool=pool1 path=/

  # The 'source' config key is omitted when showing the cluster
  # configuration, and included when showing the node-specific one.
  ! LXD_DIR="${LXD_TWO_DIR}" lxc storage show pool1 | grep -wF source || false
  source1="$(basename "${LXD_ONE_DIR}")"
  source2="$(basename "${LXD_TWO_DIR}")"

  local source_key="source"
  if [ "${poolDriver}" = "ceph" ]; then
    # For Ceph the source field is the name of the underlying ceph pool.
    # Unlike local drivers, the Ceph driver exposes this pool name through the ceph.osd.pool_name key.
    source1="lxdtest-$(basename "${TEST_DIR}")"
    source2="${source1}"
    source_key="ceph.osd.pool_name"
  fi
  LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 --target node1 | grep -wF "${source_key}" | grep -F "${source1}"
  LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 --target node2 | grep -wF "${source_key}" | grep -F "${source2}"

  # Update the storage pool
  if [ "${poolDriver}" = "dir" ]; then
    LXD_DIR="${LXD_ONE_DIR}" lxc storage set pool1 rsync.bwlimit 10
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc storage get pool1 rsync.bwlimit)" = "10" ]
    LXD_DIR="${LXD_TWO_DIR}" lxc storage unset pool1 rsync.bwlimit
    ! LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 | grep -F rsync.bwlimit || false
  fi

  if [ "${poolDriver}" = "ceph" ]; then
    # Test migration of ceph-based containers
    LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage
    LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node2 -s pool1 testimage foo

    # The container can't be moved if it's running
    ! LXD_DIR="${LXD_TWO_DIR}" lxc move foo --target node1 || false

    # Stop the container and create a snapshot
    LXD_DIR="${LXD_ONE_DIR}" lxc stop foo --force
    LXD_DIR="${LXD_ONE_DIR}" lxc snapshot foo snap-test

    # Move the container to node1
    LXD_DIR="${LXD_TWO_DIR}" lxc move foo --target node1
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L foo)" = "node1" ]
    LXD_DIR="${LXD_TWO_DIR}" lxc info foo | grep -wF "snap-test"

    # Start and stop the container on its new node1 host
    LXD_DIR="${LXD_TWO_DIR}" lxc start foo
    LXD_DIR="${LXD_TWO_DIR}" lxc stop foo --force

    # Init a new container on node2 using the snapshot on node1
    LXD_DIR="${LXD_ONE_DIR}" lxc copy foo/snap-test egg --target node2
    LXD_DIR="${LXD_TWO_DIR}" lxc start egg
    LXD_DIR="${LXD_ONE_DIR}" lxc delete egg --force
  fi

  # If the driver has the same per-node storage pool config (e.g. size), make sure it's included in the
  # member_config, and actually added to a joining node so we can validate it.
  if [ "${poolDriver}" = "zfs" ] || [ "${poolDriver}" = "btrfs" ] || [ "${poolDriver}" = "ceph" ] || [ "${poolDriver}" = "lvm" ]; then
    # Spawn a third node
    setup_clustering_netns 3
    LXD_THREE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
    # shellcheck disable=SC2154
    ns3="${prefix}3"
    LXD_NETNS="${ns3}" spawn_lxd "${LXD_THREE_DIR}" false

    key=$(echo "${driver_config}" | cut -d'=' -f1)
    value=$(echo "${driver_config}" | cut -d'=' -f2-)

    # Set member_config to match `spawn_lxd_and_join_cluster` for 'data' and `driver_config` for 'pool1'.
    member_config='{"entity": "storage-pool","name":"pool1","key":"'"${key}"'","value":"'"${value}"'"}'
    if [ "${poolDriver}" = "zfs" ] || [ "${poolDriver}" = "btrfs" ] || [ "${poolDriver}" = "lvm" ] ; then
      member_config='{"entity": "storage-pool","name":"data","key":"size","value":"1GiB"},'"${member_config}"
    fi

    # Manually send the join request.
    local cert_json
    cert_json="$(cert_to_json "${LXD_ONE_DIR}/cluster.crt")"
    token="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add node3 --quiet)"
    op="$(curl --silent --unix-socket "${LXD_THREE_DIR}/unix.socket" --fail-with-body -H 'Content-Type: application/json' -X PUT "lxd/1.0/cluster" -d '{"server_name":"node3","enabled":true,"member_config":['"${member_config}"'],"server_address":"100.64.1.103:8443","cluster_address":"100.64.1.101:8443","cluster_certificate":'"${cert_json}"',"cluster_token":"'"${token}"'"}' | jq --exit-status --raw-output '.operation')"
    curl --silent --unix-socket "${LXD_THREE_DIR}/unix.socket" --fail-with-body "lxd${op}/wait"

    # Ensure that node-specific config appears on all nodes,
    # regardless of the pool being created before or after the node joined.
    for n in node1 node2 node3 ; do
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get pool1 "${key}" --target "${n}")" = "${value}" ]
    done

    # Other storage backends will be finished with the third node, so we can remove it.
    if [ "${poolDriver}" != "ceph" ]; then
      LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node3 --yes
    fi
  fi

  if [ "${poolDriver}" = "ceph" ]; then
    # Move the container to node3, renaming it
    LXD_DIR="${LXD_TWO_DIR}" lxc move foo bar --target node3
    [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L bar)" = "node3" ]
    LXD_DIR="${LXD_ONE_DIR}" lxc info bar | grep -wF "snap-test"

    # Shutdown node 3, and wait for it to be considered offline.
    LXD_DIR="${LXD_THREE_DIR}" lxc config set cluster.offline_threshold 11
    LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
    sleep 11

    # Move the container back to node2, even if node3 is offline
    LXD_DIR="${LXD_ONE_DIR}" lxc move bar --target node2
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L bar)" = "node2" ]
    LXD_DIR="${LXD_TWO_DIR}" lxc info bar | grep -wF "snap-test"

    # Start and stop the container on its new node2 host
    LXD_DIR="${LXD_TWO_DIR}" lxc start bar
    LXD_DIR="${LXD_ONE_DIR}" lxc stop bar --force

    LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node3 --force --yes

    LXD_DIR="${LXD_ONE_DIR}" lxc delete bar

    # Attach a custom volume to a container on node1
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 v1
    LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 -s pool1 --empty baz
    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume attach pool1 custom/v1 baz testDevice /opt

    # Trying to attach a custom volume to a container on another node fails
    LXD_DIR="${LXD_TWO_DIR}" lxc init --target node2 -s pool1 --empty buz
    ! LXD_DIR="${LXD_TWO_DIR}" lxc storage volume attach pool1 custom/v1 buz testDevice /opt || false

    # Create an unrelated volume and rename it on a node which differs from the
    # one running the container (issue #6435).
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume create pool1 v2
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume rename pool1 v2 v2-renamed
    LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete pool1 v2-renamed

    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume detach pool1 v1 baz

    LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete pool1 v1
    LXD_DIR="${LXD_ONE_DIR}" lxc delete baz buz

    LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  fi

  # Test migration of zfs/btrfs-based containers
  if [ "${poolDriver}" = "zfs" ] || [ "${poolDriver}" = "btrfs" ]; then
    # Launch a container on node2
    LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage
    LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node2 testimage foo
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L foo)" = "node2" ]

    # Stop the container and move it to node1
    LXD_DIR="${LXD_ONE_DIR}" lxc stop foo --force
    LXD_DIR="${LXD_TWO_DIR}" lxc move foo bar --target node1
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L bar)" = "node1" ]

    # Start and stop the migrated container on node1
    LXD_DIR="${LXD_TWO_DIR}" lxc start bar
    LXD_DIR="${LXD_ONE_DIR}" lxc stop bar --force

    # Rename the container locally on node1
    LXD_DIR="${LXD_TWO_DIR}" lxc rename bar foo
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L foo)" = "node1" ]

    # Copy the container without specifying a target, it will be placed on node2
    # since it's the one with the least number of containers (0 vs 1)
    LXD_DIR="${LXD_ONE_DIR}" lxc copy foo bar
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L bar)" = "node2" ]

    # Start and stop the copied container on node2
    LXD_DIR="${LXD_TWO_DIR}" lxc start bar
    LXD_DIR="${LXD_ONE_DIR}" lxc stop bar --force

    # Purge the containers
    LXD_DIR="${LXD_ONE_DIR}" lxc delete bar foo

    # Delete the image too.
    LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  fi

  # Delete the storage pool
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete pool1
  ! LXD_DIR="${LXD_ONE_DIR}" lxc storage list | grep -wF pool1 || false

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  if [ -n "${LXD_THREE_DIR:-}" ]; then
    kill_lxd "${LXD_THREE_DIR}"
  fi
}

# On a single-node cluster storage pools can be created either with the
# two-stage process required multi-node clusters, or directly with the normal
# procedure for non-clustered daemons.
test_clustering_storage_single_node() {
  # The random storage backend is not supported in clustering tests,
  # since we need to have the same storage driver on all nodes, so use the driver chosen for the standalone pool.
  local poolDriver
  poolDriver="$(storage_backend "${LXD_INITIAL_DIR}")"

  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  # Create a pending storage pool on the node.
  driver_config=""
  if [ "${poolDriver}" = "btrfs" ]; then
      driver_config="size=1GiB"
  fi
  if [ "${poolDriver}" = "zfs" ]; then
      driver_config="size=1GiB"
  fi
  driver_config_node="${driver_config}"
  if [ "${poolDriver}" = "zfs" ]; then
      driver_config_node="${driver_config_node} zfs.pool_name=pool1-$(basename "${TEST_DIR}")-${ns1}"
  fi

  if [ -n "${driver_config_node}" ]; then
    # shellcheck disable=SC2086
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" ${driver_config_node} --target node1
  else
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" --target node1
  fi

  # Finalize the storage pool creation
  if [ "${poolDriver}" = "ceph" ]; then
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" ceph.osd.pool_name="lxdtest-$(basename "${TEST_DIR}")-pool1"
  else
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}"
  fi

  LXD_DIR="${LXD_ONE_DIR}" lxc storage show pool1 | grep -F status: | grep -wF Created

  # Delete the storage pool
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete pool1

  # Create the storage pool directly, without the two-stage process.
  if [ -n "${driver_config_node}" ]; then
    # shellcheck disable=SC2086
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}" ${driver_config_node}
  else
    LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 "${poolDriver}"
  fi

  # Delete the storage pool
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete pool1

  # Ensure cleanup of the cluster's data pool to not leave any traces behind when we are using a different driver besides dir.
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete data
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_network() {
  spawn_lxd_and_bootstrap_cluster

  # The state of the preseeded network shows up as CREATED
  LXD_DIR="${LXD_ONE_DIR}" lxc network list | grep -F "${bridge}" | grep -wF CREATED

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Create a project with restricted.networks.subnets set to check the default networks are created before projects
  # when a member joins the cluster.
  LXD_DIR="${LXD_ONE_DIR}" lxc network set "${bridge}" ipv4.routes=192.0.2.0/24
  LXD_DIR="${LXD_ONE_DIR}" lxc project create foo \
    -c restricted=true \
    -c features.networks=true \
    -c restricted.networks.subnets="${bridge}":192.0.2.0/24

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # The state of the preseeded network is still CREATED
  LXD_DIR="${LXD_ONE_DIR}" lxc network list | grep -F "${bridge}" | grep -wF CREATED

  # Check both nodes show network created.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${bridge}' AND nodes.name = 'node1'")" = "node1,1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${bridge}' AND nodes.name = 'node2'")" = "node2,1" ]

  # Trying to pass config values other than
  # 'bridge.external_interfaces' results in an error
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create foo ipv4.address=auto --target node1 || false

  net="${bridge}x"

  # Define networks on the two nodes
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node1
  LXD_DIR="${LXD_TWO_DIR}" lxc network show  "${net}" | grep -wF node1
  ! LXD_DIR="${LXD_TWO_DIR}" lxc network show "${net}" | grep -wF node2 || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node2 || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" | grep -F status: | grep -wF Pending

  # A container can't be created when its NIC is associated with a pending network.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 -n "${net}" --empty bar || false

  # The bridge.external_interfaces config key is not legal for the final network creation
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" bridge.external_interfaces=foo || false

  # Since the lxc create command cannot create a network with a description, create a network with a description using the API.
  LXD_DIR="${LXD_ONE_DIR}" lxc query --wait -X POST /1.0/networks --data "{
    \"name\": \"${net}\",
    \"type\": \"bridge\",
    \"description\": \"bar\",
    \"config\": {
      \"ipv4.address\": \"none\",
      \"ipv6.address\": \"none\"
    }
  }"

  # Verify network is now created with description
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" | grep -F status: | grep -wF Created
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc network get --property "${net}" description)" = "bar" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" --target node2 | grep -F status: | grep -wF Created

  # FIXME: rename the network is not supported with clustering
  ! LXD_DIR="${LXD_TWO_DIR}" lxc network rename "${net}" "${net}-foo" || false

  # Delete the networks
  LXD_DIR="${LXD_TWO_DIR}" lxc network delete "${net}"
  LXD_DIR="${LXD_TWO_DIR}" lxc network delete "${bridge}"

  LXD_PID1="$(< "${LXD_ONE_DIR}/lxd.pid")"
  LXD_PID2="$(< "${LXD_TWO_DIR}/lxd.pid")"

  # Test network create partial failures.
  nsenter -n -t "${LXD_PID1}" -- ip link add "${net}" type dummy # Create dummy interface to conflict with network.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" | grep -F status: | grep -wF Pending # Check has pending status.

  # Run network create on other node1 (expect this to fail early due to existing interface).
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" | grep -F status: | grep -wF Errored # Check has errored status.

  # Check each node status (expect both node1 and node2 to be pending as local member running created failed first).
[ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${net}' AND nodes.name = 'node1'")" = "node1,0" ]
[ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${net}' AND nodes.name = 'node2'")" = "node2,0" ]

  # Run network create on other node2 (still excpect to fail on node1, but expect node2 create to succeed).
  ! LXD_DIR="${LXD_TWO_DIR}" lxc network create "${net}" || false

  # Check each node status (expect node1 to be pending and node2 to be created).
[ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${net}' AND nodes.name = 'node1'")" = "node1,0" ]
[ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${net}' AND nodes.name = 'node2'")" = "node2,1" ]

  # Check interfaces are expected types (dummy on node1 and bridge on node2).
  nsenter -n -t "${LXD_PID1}" -- ip -details link show "${net}" | grep -wF dummy
  nsenter -n -t "${LXD_PID2}" -- ip -details link show "${net}" | grep -wF bridge

  # Check we cannot update network global config while in pending state on either node.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network set "${net}" ipv4.dhcp false || false
  ! LXD_DIR="${LXD_TWO_DIR}" lxc network set "${net}" ipv4.dhcp false || false

  # Check we can update node-specific config on the node that has been created (and that it is applied).
  nsenter -n -t "${LXD_PID2}" -- ip link add "ext-${net}" type dummy # Create dummy interface to add to bridge.
  LXD_DIR="${LXD_TWO_DIR}" lxc network set "${net}" bridge.external_interfaces "ext-${net}" --target node2
  nsenter -n -t "${LXD_PID2}" -- ip link show "ext-${net}" | grep -wF "master ${net}"

  # Check we can update node-specific config on the node that hasn't been created (and that only DB is updated).
  nsenter -n -t "${LXD_PID1}" -- ip link add "ext-${net}" type dummy # Create dummy interface to add to bridge.
  nsenter -n -t "${LXD_PID1}" -- ip address add 192.0.2.1/32 dev "ext-${net}" # Add address to prevent attach.
  LXD_DIR="${LXD_ONE_DIR}" lxc network set "${net}" bridge.external_interfaces "ext-${net}" --target node1
  ! nsenter -n -t "${LXD_PID1}" -- ip link show "ext-${net}" | grep -wF "master ${net}" || false  # Don't expect to be attached.

  # Delete partially created network and check nodes that were created are cleaned up.
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net}"
  ! nsenter -n -t "${LXD_PID2}" -- ip link show "${net}" || false # Check bridge is removed.
  nsenter -n -t "${LXD_PID2}" -- ip link show "ext-${net}" # Check external interface still exists.
  nsenter -n -t "${LXD_PID1}" -- ip -details link show "${net}" | grep -wF dummy # Check node1 conflict still exists.

  # Create new partially created network and check we can fix it.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" --target node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" ipv4.address=192.0.2.1/24 ipv6.address=2001:db8::1/64 || false  # Fails due to NIC conflict but will set ipv{4,6}.address
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" | grep -F status: | grep -wF Errored # Check has errored status.
  nsenter -n -t "${LXD_PID1}" -- ip link delete "${net}" # Remove conflicting interface.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" ipv4.dhcp=false || false # Check supplying global config on re-create is blocked.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" # Check re-create succeeds.
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}" | grep -F status: | grep -wF Created # Check is created after fix.
  nsenter -n -t "${LXD_PID1}" -- ip -details link show "${net}" | grep -wF bridge # Check bridge exists.
  nsenter -n -t "${LXD_PID2}" -- ip -details link show "${net}" | grep -wF bridge # Check bridge exists.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net}" ipv4.address=192.0.2.1/24 ipv6.address=2001:db8::1/64 || false # Check re-create is blocked after success.

  # Check both nodes marked created.
[ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${net}' AND nodes.name = 'node1'")" = "node1,1" ]
[ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT nodes.name,networks_nodes.state FROM nodes JOIN networks_nodes ON networks_nodes.node_id = nodes.id JOIN networks ON networks.id = networks_nodes.network_id WHERE networks.name = '${net}' AND nodes.name = 'node2'")" = "node2,1" ]

  # Check instance can be connected to created network and assign static DHCP allocations.
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 -n "${net}" --empty c1
  LXD_DIR="${LXD_ONE_DIR}" lxc config device set c1 eth0 ipv4.address=192.0.2.2

  # Check cannot assign static IPv6 without stateful DHCPv6 enabled.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config device set c1 eth0 ipv6.address=2001:db8::2 || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network set "${net}" ipv6.dhcp.stateful=true
  LXD_DIR="${LXD_ONE_DIR}" lxc config device set c1 eth0 ipv6.address=2001:db8::2

  # Check duplicate static DHCP allocation detection is working for same server as c1.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 -n "${net}" --empty c2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config device set c2 eth0 ipv4.address=192.0.2.2 || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config device set c2 eth0 ipv6.address=2001:db8::2 || false

  # Check duplicate static DHCP allocation is allowed for instance on a different server.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 -n "${net}" --empty c3
  LXD_DIR="${LXD_ONE_DIR}" lxc config device set c3 eth0 ipv4.address=192.0.2.2
  LXD_DIR="${LXD_ONE_DIR}" lxc config device set c3 eth0 ipv6.address=2001:db8::2

  # Check duplicate MAC address assignment detection is working using both network and parent keys.
  c1MAC=$(LXD_DIR="${LXD_ONE_DIR}" lxc config get c1 volatile.eth0.hwaddr)
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config device set c2 eth0 hwaddr="${c1MAC}" || false
  LXD_DIR="${LXD_ONE_DIR}" lxc config device set c3 eth0 hwaddr="${c1MAC}"

  # Check duplicate static MAC assignment detection is working for same server as c1.
  LXD_DIR="${LXD_ONE_DIR}" lxc config device remove c2 eth0
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config device add c2 eth0 nic hwaddr="${c1MAC}" nictype=bridged parent="${net}" || false

  # Check duplicate static MAC assignment is allowed for instance on a different server.
  LXD_DIR="${LXD_ONE_DIR}" lxc config device remove c3 eth0
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c3 eth0 nic hwaddr="${c1MAC}" nictype=bridged parent="${net}"

  # Check networks local to a cluster member show up when targeting that member
  # and hidden when targeting other cluster members. Setup is in includes/clustering.sh
  LXD_DIR="${LXD_ONE_DIR}" lxc network list --target=node1 | grep -wF localBridge1
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network list --target=node1 | grep -wF localBridge2 || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network list --target=node2 | grep -wF localBridge1 || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network list --target=node2 | grep -wF localBridge2

  # Cleanup instances and image.
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3

  # Delete network.
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net}"
  ! nsenter -n -t "${LXD_PID1}" -- ip link show "${net}" || false # Check bridge is removed.
  ! nsenter -n -t "${LXD_PID2}" -- ip link show "${net}" || false # Check bridge is removed.

  LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo

  echo "Test creating physical networks."
  net1="${prefix}network1"
  net2="${prefix}network2"

  echo "Create two dummy interfaces (i1 and i2) on both nodes."
  nsenter -n -t "${LXD_PID1}" -- ip link add i1 type dummy
  nsenter -n -t "${LXD_PID1}" -- ip link add i2 type dummy
  nsenter -n -t "${LXD_PID2}" -- ip link add i1 type dummy
  nsenter -n -t "${LXD_PID2}" -- ip link add i2 type dummy

  echo "Create a physical network net1."
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --type=physical parent=i1 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --type=physical parent=i1 --target=node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --type=physical
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net1}" | grep -xF 'status: Created'

  echo "Check that parent interface i1 on node1 cannot be used for another physical network net2."
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i2 --target=node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Errored'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  echo "Check that parent interface i1 on node2 cannot be used for another physical network net2."
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i2 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Errored'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  echo "Create a physical network net2."
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i2 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i2 --target=node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Created'

  echo "Clean up physical networks."
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net1}"

  sub_test "Test VLAN-aware sharing of physical network parent interfaces"

  # Create a physical network net1 on VLAN 10 using parent i1 on both members.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --type=physical parent=i1 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --type=physical parent=i1 --target=node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --type=physical vlan=10
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net1}" | grep -xF 'status: Created'

  # Check that the same parent on both members can be shared on a different VLAN.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical vlan=20
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Created'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  # Check that the same parent and same VLAN cannot be shared on both members.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical vlan=10 || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Errored'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  # Check that a network without a VLAN cannot share a parent already in use on a VLAN.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Errored'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  # Check that a VLAN conflict on another member's parent interface alone is detected.
  # net2 uses the free parent i2 on node1 but parent i1 on node2, where net1 already uses VLAN 10.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i2 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node2
  ! LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical vlan=10 || false
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Errored'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  # Check that a different VLAN on a parent shared only via another member is allowed.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i2 --target=node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical parent=i1 --target=node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --type=physical vlan=30
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Created'
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"

  # Clean up.
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net1}"

  echo "Test concurrent creation of different bridge networks."
  net1="${net}"
  net2="${net}2"

  # Define both networks on both members.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" --target node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net2}" --target node2

  # Finalize both networks at the same time but routing request to different cluster members.
  # Tests that locking logic doesn't deadlock for operatio notification requests.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${net1}" ipv4.address=none ipv6.address=none &
  pid1=$!
  LXD_DIR="${LXD_TWO_DIR}" lxc network create "${net2}" ipv4.address=none ipv6.address=none &
  pid2=$!
  wait "${pid1}"
  wait "${pid2}"

  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net1}" | grep -xF 'status: Created'
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${net2}" | grep -xF 'status: Created'

  # Clean up concurrently created networks.
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net2}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${net1}"

  echo "Delete dummy interfaces."
  nsenter -n -t "${LXD_PID1}" -- ip link delete i2
  nsenter -n -t "${LXD_PID1}" -- ip link delete i1
  nsenter -n -t "${LXD_PID2}" -- ip link delete i2
  nsenter -n -t "${LXD_PID2}" -- ip link delete i1

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

# Perform an upgrade of a 2-member cluster, then a join a third member and
# perform one more upgrade
test_clustering_upgrade() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Respawn the second node, making it believe it has an higher
  # version than it actually has.
  export LXD_ARTIFICIALLY_BUMP_API_EXTENSIONS=1
  shutdown_lxd "${LXD_TWO_DIR}"
  LXD_NETNS="${ns2}" respawn_lxd "${LXD_TWO_DIR}" false

  # The second daemon is blocked waiting for the other to be upgraded
  ! LXD_DIR="${LXD_TWO_DIR}" lxd waitready --timeout=5 || false

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -F "message: LXD version is older than other members"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "message: LXD version is newer than other members"

  # Respawn the first node, so it matches the version the second node
  # believes to have.
  shutdown_lxd "${LXD_ONE_DIR}"
  LXD_NETNS="${ns1}" respawn_lxd "${LXD_ONE_DIR}" true

  # The second daemon has now unblocked
  LXD_DIR="${LXD_TWO_DIR}" lxd waitready --timeout=30

  # The cluster is again operational
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -c "Fully operational")" -eq 2 ]

  # Now spawn a third node and test the upgrade with a 3-node cluster.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Respawn the second node, making it believe it has an higher
  # version than it actually has.
  export LXD_ARTIFICIALLY_BUMP_API_EXTENSIONS=2
  shutdown_lxd "${LXD_TWO_DIR}"
  LXD_NETNS="${ns2}" respawn_lxd "${LXD_TWO_DIR}" false

  # The second daemon is blocked waiting for the other two to be
  # upgraded
  ! LXD_DIR="${LXD_TWO_DIR}" lxd waitready --timeout=5 || false

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -F "message: LXD version is older than other members"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "message: LXD version is newer than other members"
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster show node3 | grep -F "message: LXD version is older than other members"

  # Respawn the first node and third node, so they match the version
  # the second node believes to have.
  shutdown_lxd "${LXD_ONE_DIR}"
  LXD_NETNS="${ns1}" respawn_lxd "${LXD_ONE_DIR}" false
  shutdown_lxd "${LXD_THREE_DIR}"
  LXD_NETNS="${ns3}" respawn_lxd "${LXD_THREE_DIR}" true

  # The cluster is again operational
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -c "Fully operational")" -eq 3 ]

  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}

# Perform a downgrade of a 2-member cluster, then a join a third member and perform one more downgrade.
test_clustering_downgrade() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Respawn the second node, making it believe it has an lower version than it actually has.
  export LXD_ARTIFICIALLY_BUMP_API_EXTENSIONS=-1
  shutdown_lxd "${LXD_TWO_DIR}"
  LXD_NETNS="${ns2}" respawn_lxd "${LXD_TWO_DIR}" false

  # The second daemon is blocked waiting for the other to be upgraded
  ! LXD_DIR="${LXD_TWO_DIR}" lxd waitready --timeout=5 || false

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -F "message: LXD version is newer than other members"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "message: LXD version is older than other members"

  # Respawn the first node, so it matches the version the second node believes to have.
  shutdown_lxd "${LXD_ONE_DIR}"
  LXD_NETNS="${ns1}" respawn_lxd "${LXD_ONE_DIR}" true

  # The second daemon has now unblocked
  LXD_DIR="${LXD_TWO_DIR}" lxd waitready --timeout=30

  # The cluster is again operational
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -c "Fully operational")" -eq 2 ]

  # Now spawn a third node and test the upgrade with a 3-node cluster.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Respawn the second node, making it believe it has an lower version than it actually has.
  export LXD_ARTIFICIALLY_BUMP_API_EXTENSIONS=-2
  shutdown_lxd "${LXD_TWO_DIR}"
  LXD_NETNS="${ns2}" respawn_lxd "${LXD_TWO_DIR}" false

  # The second daemon is blocked waiting for the other two to be upgraded.
  ! LXD_DIR="${LXD_TWO_DIR}" lxd waitready --timeout=5 || false

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -F "message: LXD version is newer than other members"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "message: LXD version is older than other members"
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster show node3 | grep -F "message: LXD version is newer than other members"

  # Respawn the first node and third node, so they match the version the second node believes to have.
  shutdown_lxd "${LXD_ONE_DIR}"
  LXD_NETNS="${ns1}" respawn_lxd "${LXD_ONE_DIR}" false
  shutdown_lxd "${LXD_THREE_DIR}"
  LXD_NETNS="${ns3}" respawn_lxd "${LXD_THREE_DIR}" true

  # The cluster is again operational.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -c "Fully operational")" -eq 3 ]

  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}

# Perform an upgrade of a large cluster.
test_clustering_upgrade_large() {
  local N="$(($(nproc) * 2))"
  if [ "${N}" -gt 8 ]; then
    N=8
  fi

  local LXD_CLUSTER_DIR
  LXD_CLUSTER_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"

  LXD_DIR_KEEP="${LXD_CLUSTER_DIR}/1" spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  for i in $(seq 2 "${N}"); do
    LXD_DIR_KEEP="${LXD_CLUSTER_DIR}/${i}" spawn_lxd_and_join_cluster "${cert}" "${i}" 1 "${LXD_ONE_DIR}"
  done

  # Respawn all nodes in sequence, as if their version had been upgrade.
  export LXD_ARTIFICIALLY_BUMP_API_EXTENSIONS=1
  for i in $(seq "${N}" -1 1); do
    shutdown_lxd "${LXD_CLUSTER_DIR}/${i}"
    LXD_NETNS="${prefix}${i}" respawn_lxd "${LXD_CLUSTER_DIR}/${i}" false
  done

  LXD_DIR="${LXD_ONE_DIR}" lxd waitready --timeout=10
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "OFFLINE" || false

  for i in $(seq "${N}" -1 1); do
    LXD_DIR="${LXD_CLUSTER_DIR}/${i}" lxd shutdown
  done

  for i in $(seq "${N}"); do
    rm -f "${LXD_CLUSTER_DIR}/${i}/unix.socket"
  done

  teardown_clustering_netns
  teardown_clustering_bridge

  for i in $(seq "${N}"); do
    kill_lxd "${LXD_CLUSTER_DIR}/${i}"
  done
}

test_clustering_publish() {
  local poolDriver pool
  poolDriver="$(storage_backend "${LXD_INITIAL_DIR}")"
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"
  pool="$(LXD_DIR="${LXD_ONE_DIR}" lxc profile device get default root pool)"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Give LXD a couple of seconds to get event API connected properly
  sleep 2

  # Init a container on node2, using a client connected to node1
  sub_test "Test image publishing from instance and snapshot"
  LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 testimage foo -d "${SMALL_ROOT_DISK}"
  echo snapshot | LXD_DIR="${LXD_TWO_DIR}" lxc file push - foo/marker
  LXD_DIR="${LXD_TWO_DIR}" lxc snapshot foo backup
  echo instance | LXD_DIR="${LXD_TWO_DIR}" lxc file push - foo/marker

  LXD_DIR="${LXD_ONE_DIR}" lxc publish foo --alias=foo-image
  LXD_DIR="${LXD_ONE_DIR}" lxc image show foo-image | grep -F "public: false"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 foo-image published -d "${SMALL_ROOT_DISK}"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc file pull published/marker -)" = "instance" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc delete published
  LXD_DIR="${LXD_TWO_DIR}" lxc image delete foo-image

  LXD_DIR="${LXD_ONE_DIR}" lxc publish foo/backup --alias=foo-backup-image
  LXD_DIR="${LXD_ONE_DIR}" lxc image show foo-backup-image | grep -F "public: false"

  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 foo-backup-image published -d "${SMALL_ROOT_DISK}"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc file pull published/marker -)" = "snapshot" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc delete published
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete foo-backup-image
  LXD_DIR="${LXD_ONE_DIR}" lxc delete foo --force

  sub_test "Test image publishing in project with disabled image feature"
  project="img-publish-test"
  LXD_DIR="${LXD_ONE_DIR}" lxc project create "${project}"
  LXD_DIR="${LXD_ONE_DIR}" lxc project set "${project}" features.images=false
  LXD_DIR="${LXD_ONE_DIR}" lxc project set "${project}" features.storage.volumes=false
  LXD_DIR="${LXD_ONE_DIR}" lxc project set "${project}" features.profiles=false

  # Create and publish instance as an image in that project.
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage foo --project "${project}" -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc publish foo --project "${project}" --alias foo-image

  # Cleanup
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete foo-image --project "${project}"
  LXD_DIR="${LXD_ONE_DIR}" lxc delete foo --force --project "${project}"
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete "${project}"

  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete "${pool}"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_profiles() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage
  # TODO: Fix known race in importing small images that complete before event listener is setup.
  sleep 1

  # Create an empty profile.
  LXD_DIR="${LXD_TWO_DIR}" lxc profile create web

  # Launch two containers on the two nodes, using the above profile.
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node1 -p default -p web testimage c1
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node2 -p default -p web testimage c2

  # Edit the profile.
  local source
  source="$(mktemp -d -p "${TEST_DIR}" XXX)"
  touch "${source}/hello"
  chmod 755 "${source}"
  chmod 644 "${source}/hello"
  LXD_DIR="${LXD_TWO_DIR}" lxc profile edit web <<EOF
config: {}
description: ""
devices:
  web:
    path: /mnt
    source: "${source}"
    type: disk
name: web
used_by:
- /1.0/instances/c1
- /1.0/instances/c2
EOF

  LXD_DIR="${LXD_TWO_DIR}" lxc exec c1 -- test -e /mnt/hello
  LXD_DIR="${LXD_TWO_DIR}" lxc exec c2 -- test -e /mnt/hello

  # Check a profile PATCH is applied on every member.
  LXD_DIR="${LXD_TWO_DIR}" lxc query --wait -X PATCH /1.0/profiles/web -d "{\"devices\": {\"web2\": {\"type\": \"disk\", \"source\": \"${source}\", \"path\": \"/mnt2\"}}}"
  LXD_DIR="${LXD_TWO_DIR}" lxc exec c1 -- test -e /mnt2/hello
  LXD_DIR="${LXD_TWO_DIR}" lxc exec c2 -- test -e /mnt2/hello

  LXD_DIR="${LXD_TWO_DIR}" lxc stop c1 --force
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c2 --force

  rm -rf "${source}"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_update_cert() {
  spawn_lxd_and_bootstrap_cluster

  local cert_path key_path
  cert_path=$(mktemp -p "${TEST_DIR}" XXX)
  key_path=$(mktemp -p "${TEST_DIR}" XXX)

  # Save the certs
  cp "${LXD_ONE_DIR}/cluster.crt" "${cert_path}"
  cp "${LXD_ONE_DIR}/cluster.key" "${key_path}"

  # Tear down the instance
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  teardown_clustering_netns
  teardown_clustering_bridge
  kill_lxd "${LXD_ONE_DIR}"

  # Set up again
  # Bootstrap the first node
  LXD_DIR_KEEP="${LXD_ONE_DIR}" spawn_lxd_and_bootstrap_cluster

  # quick check
  ! cmp -s "${LXD_ONE_DIR}/cluster.crt" "${cert_path}" || false
  ! cmp -s "${LXD_ONE_DIR}/cluster.key" "${key_path}" || false

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Send update request
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${cert_path}" "${key_path}" -q

  cmp -s "${LXD_ONE_DIR}/cluster.crt" "${cert_path}"
  cmp -s "${LXD_TWO_DIR}/cluster.crt" "${cert_path}"

  cmp -s "${LXD_ONE_DIR}/cluster.key" "${key_path}"
  cmp -s "${LXD_TWO_DIR}/cluster.key" "${key_path}"

  LXD_DIR="${LXD_ONE_DIR}" lxc info --target node2 | grep -F "server_name: node2"
  LXD_DIR="${LXD_TWO_DIR}" lxc info --target node1 | grep -F "server_name: node1"

  sub_test "Verify an event stream is closed when the CRL reloaded by a certificate update revokes its certificate"
  # Updating the cluster certificate also reads the CA and the revocation list from disk (GHSA-q3xj-r9qq-p638).
  cp -R /usr/share/easy-rsa "${TEST_DIR}/stream-pki"
  (
    cd "${TEST_DIR}/stream-pki" || exit 1

    cat << EOF > vars
set_var EASYRSA_ALGO ec
set_var EASYRSA_BATCH yes
EOF

    ./easyrsa init-pki
    echo "lxd" | ./easyrsa build-ca nopass
    ./easyrsa build-client-full stream nopass
    ./easyrsa gen-crl
  )

  local pki_dir="${TEST_DIR}/stream-pki/pki"
  cp "${pki_dir}/ca.crt" "${LXD_ONE_DIR}/cluster.ca"
  cp "${pki_dir}/ca.crt" "${LXD_TWO_DIR}/cluster.ca"
  cp "${pki_dir}/crl.pem" "${LXD_ONE_DIR}/ca.crl"
  cp "${pki_dir}/crl.pem" "${LXD_TWO_DIR}/ca.crl"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${cert_path}" "${key_path}" -q
  LXD_DIR="${LXD_ONE_DIR}" lxc config trust add "${pki_dir}/issued/stream.crt"

  tls_stream_open 100.64.1.102:8443 "${pki_dir}/issued/stream.crt" "${pki_dir}/private/stream.key" /1.0/events websocket "Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ=="
  local stream_pid="${TLS_STREAM_PID}"

  (cd "${TEST_DIR}/stream-pki" && ./easyrsa --batch revoke stream && ./easyrsa gen-crl)
  cp "${pki_dir}/crl.pem" "${LXD_ONE_DIR}/ca.crl"
  cp "${pki_dir}/crl.pem" "${LXD_TWO_DIR}/ca.crl"
  kill -0 "${stream_pid}"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${cert_path}" "${key_path}" -q
  tls_stream_wait_closed "${stream_pid}"

  rm "${cert_path}" "${key_path}"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_update_cert_reversion() {
  spawn_lxd_and_bootstrap_cluster

  local cert_path key_path
  cert_path=$(mktemp -p "${TEST_DIR}" XXX)
  key_path=$(mktemp -p "${TEST_DIR}" XXX)

  # Save the certs
  cp "${LXD_ONE_DIR}/cluster.crt" "${cert_path}"
  cp "${LXD_ONE_DIR}/cluster.key" "${key_path}"

  # Tear down the instance
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  teardown_clustering_netns
  teardown_clustering_bridge
  kill_lxd "${LXD_ONE_DIR}"

  # Set up again
  # Bootstrap the first node
  LXD_DIR_KEEP="${LXD_ONE_DIR}" spawn_lxd_and_bootstrap_cluster

  # quick check
  ! cmp -s "${LXD_ONE_DIR}/cluster.crt" "${cert_path}" || false
  ! cmp -s "${LXD_ONE_DIR}/cluster.key" "${key_path}" || false

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Shutdown third node
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  kill_lxd "${LXD_THREE_DIR}"

  # Send update request
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${cert_path}" "${key_path}" -q || false

  ! cmp -s "${LXD_ONE_DIR}/cluster.crt" "${cert_path}" || false
  ! cmp -s "${LXD_TWO_DIR}/cluster.crt" "${cert_path}" || false

  ! cmp -s "${LXD_ONE_DIR}/cluster.key" "${key_path}" || false
  ! cmp -s "${LXD_TWO_DIR}/cluster.key" "${key_path}" || false

  LXD_DIR="${LXD_ONE_DIR}" lxc info --target node2 | grep -F "server_name: node2"
  LXD_DIR="${LXD_TWO_DIR}" lxc info --target node1 | grep -F "server_name: node1"

  LXD_DIR="${LXD_ONE_DIR}" lxc warning list | grep -F "Cannot update cluster certificate"

  rm "${cert_path}" "${key_path}"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_update_cert_token() {
  spawn_lxd_and_bootstrap_cluster

  local cert_path key_path
  cert_path=$(mktemp -p "${TEST_DIR}" XXX)
  key_path=$(mktemp -p "${TEST_DIR}" XXX)

  # Save the certs
  cp "${LXD_ONE_DIR}/cluster.crt" "${cert_path}"
  cp "${LXD_ONE_DIR}/cluster.key" "${key_path}"

  # Tear down the instance
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  teardown_clustering_netns
  teardown_clustering_bridge
  kill_lxd "${LXD_ONE_DIR}"

  # Set up again
  # Bootstrap the first node
  LXD_DIR_KEEP="${LXD_ONE_DIR}" spawn_lxd_and_bootstrap_cluster

  # quick check
  ! cmp -s "${LXD_ONE_DIR}/cluster.crt" "${cert_path}" || false
  ! cmp -s "${LXD_ONE_DIR}/cluster.key" "${key_path}" || false

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Get a token embedding the current cluster cert fingerprint
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"

  # Change the cluster cert
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${cert_path}" "${key_path}" -q

  cmp -s "${LXD_ONE_DIR}/cluster.crt" "${cert_path}"
  cmp -s "${LXD_TWO_DIR}/cluster.crt" "${cert_path}"

  cmp -s "${LXD_ONE_DIR}/cluster.key" "${key_path}"
  cmp -s "${LXD_TWO_DIR}/cluster.key" "${key_path}"

  # Verify the token with the wrong cert fingerprint is not usable due to the fingerprint mismatch
  url="https://100.64.1.101:8443"
  ! lxc remote add cluster "${token}" || false
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc remote add cluster "${token}" 2>&1)" = "Error: Certificate fingerprint mismatch between certificate token and server \"${url}\"" ]
  ! lxc remote add cluster --token "${token}" "${url}" || false
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc remote add cluster --token "${token}" "${url}" 2>&1)" = "Error: Certificate fingerprint mismatch between certificate token and server \"${url}\"" ]

  # Get a fresh token embedding the new cluster cert fingerprint
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"
  lxc remote add cluster "${token}"
  lxc cluster list cluster:
  lxc remote remove cluster

  sub_test "Token fingerprint is enforced for a cluster certificate signed by a CA the client trusts"
  local ca_dir conf_dir name
  ca_dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  conf_dir="$(mktemp -d -p "${TEST_DIR}" XXX)"

  # Create a CA and two cluster certificates signed by it. The members verify each other against the first DNS name.
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -days 1 -subj "/CN=test-ca" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -keyout "${ca_dir}/ca.key" -out "${ca_dir}/ca.crt"
  printf 'subjectAltName=DNS:lxd-cluster.test,IP:100.64.1.101,IP:100.64.1.102\nextendedKeyUsage=serverAuth,clientAuth\n' > "${ca_dir}/ext.cnf"
  for name in old new; do
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes -subj "/CN=lxd-cluster.test" \
      -keyout "${ca_dir}/${name}.key" -out "${ca_dir}/${name}.csr"
    openssl x509 -req -in "${ca_dir}/${name}.csr" -CA "${ca_dir}/ca.crt" -CAkey "${ca_dir}/ca.key" -CAcreateserial \
      -days 1 -sha384 -extfile "${ca_dir}/ext.cnf" -out "${ca_dir}/${name}.crt"
  done

  # The client trusts the CA, so it verifies the cluster certificate without storing it.
  cp "${ca_dir}/ca.crt" "${conf_dir}/client.ca"
  LXD_CONF="${conf_dir}" gen_cert_and_key client

  # The first client run prints a hint that must not end up in the output compared below.
  LXD_CONF="${conf_dir}" lxc remote list

  # Get a token embedding the fingerprint of the first certificate, then move the cluster to the second one.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${ca_dir}/old.crt" "${ca_dir}/old.key" -q
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name ca-pinned --quiet)"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster update-cert "${ca_dir}/new.crt" "${ca_dir}/new.key" -q

  # The certificate verifies but is not the one the token was issued for, so the token must not be sent.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_CONF="${conf_dir}" lxc remote add cluster "${token}" 2>&1)" = "Error: Certificate fingerprint mismatch between certificate token and server \"${url}\"" ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_CONF="${conf_dir}" lxc remote add cluster --token "${token}" "${url}" 2>&1)" = "Error: Certificate fingerprint mismatch between certificate token and server \"${url}\"" ]

  # A token is single use, so it still being listed shows that it never reached the cluster.
  LXD_DIR="${LXD_ONE_DIR}" lxc config trust list-tokens -f json | jq --exit-status '[.[] | select(.ClientName == "ca-pinned")] | length == 1'
  LXD_DIR="${LXD_ONE_DIR}" lxc config trust revoke-token ca-pinned

  # A token issued for the current certificate works, and no server certificate is stored as the CA is trusted.
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name ca-pinned --quiet)"
  LXD_CONF="${conf_dir}" lxc remote add cluster "${token}"
  LXD_CONF="${conf_dir}" lxc cluster list cluster:
  [ ! -e "${conf_dir}/servercerts/cluster.crt" ]
  LXD_CONF="${conf_dir}" lxc remote remove cluster

  rm -rf "${ca_dir}" "${conf_dir}"
  rm "${cert_path}" "${key_path}"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_join_api() {
  spawn_lxd_and_bootstrap_cluster

  setup_clustering_netns 2
  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  ns2="${prefix}2"
  LXD_NETNS="${ns2}" spawn_lxd "${LXD_TWO_DIR}" false

  # Check a join token cannot be created for the reserved name 'none'
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster add none --quiet || false

  local cert_json
  cert_json="$(cert_to_json "${LXD_ONE_DIR}/cluster.crt")"

  # Check a server with the name 'valid' cannot be joined when modifying the token.
  # Therefore replace the valid name in the token with 'none'.
  malicious_token="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add valid --quiet | base64 -d | jq --exit-status '.server_name |= "none"' | base64 --wrap=0)"
  op="$(curl --silent --unix-socket "${LXD_TWO_DIR}/unix.socket" --fail-with-body -H 'Content-Type: application/json' -X PUT "lxd/1.0/cluster" -d '{"server_name":"valid","enabled":true,"member_config":[{"entity": "storage-pool","name":"data","key":"source","value":""}],"server_address":"100.64.1.102:8443","cluster_address":"100.64.1.101:8443","cluster_certificate":'"${cert_json}"',"cluster_token":"'"${malicious_token}"'"}' | jq --exit-status --raw-output '.operation')"
  curl --silent --unix-socket "${LXD_TWO_DIR}/unix.socket" "lxd${op}/wait" | jq --exit-status '.metadata.status == "Failure"' >/dev/null

  # Check that the server cannot be joined using a valid token by changing it's name to 'none'.
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add valid2 --quiet)"
  curl --silent --unix-socket "${LXD_TWO_DIR}/unix.socket" -H 'Content-Type: application/json' -X PUT "lxd/1.0/cluster" -d '{"server_name":"none","enabled":true,"member_config":[{"entity": "storage-pool","name":"data","key":"source","value":""}],"server_address":"100.64.1.102:8443","cluster_address":"100.64.1.101:8443","cluster_certificate":'"${cert_json}"',"cluster_token":"'"${token}"'"}' | jq --exit-status '.error_code == 400'

  # Check the server can be joined.
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster add node2 --quiet)"
  op="$(curl --silent --unix-socket "${LXD_TWO_DIR}/unix.socket" --fail-with-body -H 'Content-Type: application/json' -X PUT "lxd/1.0/cluster" -d '{"server_name":"node2","enabled":true,"member_config":[{"entity": "storage-pool","name":"data","key":"source","value":""}],"server_address":"100.64.1.102:8443","cluster_address":"100.64.1.101:8443","cluster_certificate":'"${cert_json}"',"cluster_token":"'"${token}"'"}' | jq --exit-status --raw-output '.operation')"
  curl --silent --unix-socket "${LXD_TWO_DIR}/unix.socket" --fail-with-body "lxd${op}/wait"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "message: Fully operational"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_shutdown_nodes() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Init a container on node1, using a client connected to node1
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node1 testimage foo

  # Get container PID
  instance_pid="$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c p foo)"

  # Get server PIDs
  daemon_pid1=$(< "${LXD_ONE_DIR}/lxd.pid")
  daemon_pid2=$(< "${LXD_TWO_DIR}/lxd.pid")
  daemon_pid3=$(< "${LXD_THREE_DIR}/lxd.pid")

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  wait "${daemon_pid2}"

  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  wait "${daemon_pid3}"

  # Wait for raft election to take place and become aware that quorum has been lost (should take 3-6s).
  sleep 7

  # Make sure the database is not available to the first node
  ! LXD_DIR="${LXD_ONE_DIR}" timeout -k 5 5 lxc cluster ls || false

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  # Wait for LXD to terminate, otherwise the db will not be empty, and the
  # cleanup code will fail
  wait "${daemon_pid1}"

  # Container foo shouldn't be running anymore
  [ ! -e "/proc/${instance_pid}" ]

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}

test_clustering_projects() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Create a test project
  LXD_DIR="${LXD_ONE_DIR}" lxc project create p1
  LXD_DIR="${LXD_ONE_DIR}" lxc project switch p1
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="data"

  # Create a container in the project.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 --empty c1

  # The container is visible through both nodes
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c n)" = "c1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c n)" = "c1" ]

  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1

  # Remove the image file and DB record from node1.
  LXD_DIR="${LXD_TWO_DIR}" lxd sql global 'DELETE FROM images_nodes WHERE node_id = 1'

  # Check image import from node2 by creating container on node1 in other project.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 --empty c2 --project p1
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c2 --project p1

  LXD_DIR="${LXD_ONE_DIR}" lxc project switch default

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_metrics() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Create one running container in each node and a stopped one on the leader.
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node1 -d "${SMALL_ROOT_DISK}" testimage c1
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node1 --empty -d "${SMALL_ROOT_DISK}" stopped
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node2 -d "${SMALL_ROOT_DISK}" testimage c2

  # Check that scraping metrics on each node only includes started instances on that node.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/metrics" | grep 'name="c1"'
  ! LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/metrics" | grep 'name="stopped"' || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/metrics" | grep 'name="c2"' || false
  ! LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/metrics" | grep 'name="c1"' || false
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/metrics" | grep 'name="c2"'

  # Stopped container is counted on lxd_instances.
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/metrics | grep -xF 'lxd_instances{project="default",type="container"} 2'
  LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/metrics | grep -xF 'lxd_instances{project="default",type="container"} 1'

  # Remove previously existing warnings so they don't interfere with tests.
  LXD_DIR="${LXD_ONE_DIR}" lxc warning delete --all

  # Populate database with dummy warnings and check that each node only counts their own warnings.
  LXD_DIR="${LXD_ONE_DIR}" lxc query --wait -X POST -d '{"location": "node1", "type_code": 0, "message": "node1 is in a bad mood"}' /internal/testing/warnings
  LXD_DIR="${LXD_ONE_DIR}" lxc query --wait -X POST -d '{"location": "node1", "type_code": 1, "message": "node1 is bored"}' /internal/testing/warnings
  LXD_DIR="${LXD_ONE_DIR}" lxc query --wait -X POST -d '{"location": "node2", "type_code": 0, "message": "node2 is too cool for this"}' /internal/testing/warnings

  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/metrics" | grep -xF "lxd_warnings_total 2"
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/metrics" | grep -xF "lxd_warnings_total 1"

  # Add a nodeless warning and check if count incremented only on the leader node.
  LXD_DIR="${LXD_ONE_DIR}" lxc query --wait -X POST -d '{"type_code": 0, "message": "nodeless warning"}' /internal/testing/warnings

  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/metrics" | grep -xF "lxd_warnings_total 3"
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/metrics" | grep -xF "lxd_warnings_total 1"

  # Acknowledge/resolve a warning and check if the count decremented on the node relative to the resolved warning.
  uuid=$(LXD_DIR="${LXD_ONE_DIR}" lxc warning list --format json | jq --exit-status --raw-output '.[] | select(.last_message=="node1 is bored") | .uuid')
  LXD_DIR="${LXD_ONE_DIR}" lxc warning ack "${uuid}"

  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/metrics" | grep -xF "lxd_warnings_total 2"
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/metrics" | grep -xF "lxd_warnings_total 1"

  LXD_DIR="${LXD_ONE_DIR}" lxc delete -f c1 stopped c2
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_address() {
  spawn_lxd_and_bootstrap_cluster "dir" "8444"

  # The bootstrap node appears in the list with its cluster-specific port
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -F :8444
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF "database: true"

  # Add a remote using the core.https_address of the bootstrap node, and check
  # that the REST API is exposed.
  url="https://100.64.1.101:8443"
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"
  lxc remote add cluster --token "${token}" "${url}"
  lxc storage list cluster: | grep -F data

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node using a custom cluster port
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "dir" "8444"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -F node2
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node2 | grep -xF "database: true"

  # The new node appears with its custom cluster port
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep ^url | grep ':8444$'

  # The core.https_address config value can be changed and the REST API is still
  # accessible.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set "core.https_address" 100.64.1.101:9999
  url="https://100.64.1.101:9999"
  lxc remote set-url cluster "${url}"
  lxc storage list cluster:| grep -wF data

  # The cluster.https_address config value can't be changed.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config set "cluster.https_address" "100.64.1.101:8448" || false

  # Create a container using the REST API exposed over core.https_address.
  lxc init --target node2 --empty cluster:c1
  [ "$(lxc list -f csv -c nL cluster:)" = "c1,node2" ]

  # The core.https_address config value can be set to a wildcard address if
  # the port is the same as cluster.https_address.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set "core.https_address" "0.0.0.0:8444"

  sub_test "Verify cluster member is reachable via cluster.https_address when core.https_address is unset"
  # When core.https_address is unset, the member should still serve the REST API
  # on its cluster.https_address.
  LXD_DIR="${LXD_ONE_DIR}" lxc config unset "core.https_address"
  url="https://100.64.1.101:8444"
  lxc remote set-url cluster "${url}"
  lxc storage list cluster: | grep -wF data

  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  lxc remote remove cluster

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_image_replication() {
  local poolDriver pool
  poolDriver="$(storage_backend "${LXD_INITIAL_DIR}")"
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"
  pool="$(LXD_DIR="${LXD_ONE_DIR}" lxc profile device get default root pool)"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Image replication will be performed across all nodes in the cluster by default
  images_minimal_replica1=$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster.images_minimal_replica)
  images_minimal_replica2=$(LXD_DIR="${LXD_TWO_DIR}" lxc config get cluster.images_minimal_replica)
  [ "$images_minimal_replica1" = "" ]
  [ "$images_minimal_replica2" = "" ]

  # Import the test image on node1
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage

  # The image is visible through both nodes
  LXD_DIR="${LXD_ONE_DIR}" lxc image list | grep -wF testimage
  LXD_DIR="${LXD_TWO_DIR}" lxc image list | grep -wF testimage

  local node2ImagesDir output
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume create "${pool}" images
  if [ "${poolDriver}" = "ceph" ] || [ "${poolDriver}" = "pure" ]; then
    # Remote block volumes cannot be mounted as image storage by multiple members.
    if output=$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc config set storage.images_volume "${pool}/images" 2>&1); then
      echo "ERROR: A ${poolDriver} volume was accepted as image storage" >&2
      return 1
    fi

    [[ "${output}" == *"Failed validation of \"storage.images_volume\": Remote storage pool \"${pool}\" cannot be used" ]]
    node2ImagesDir="${LXD_TWO_DIR}/images"
  else
    LXD_DIR="${LXD_TWO_DIR}" lxc config set storage.images_volume "${pool}/images"
    # The volume is mounted in node2's mount namespace.
    node2ImagesDir="/proc/$(< "${LXD_TWO_DIR}/lxd.pid")/root${LXD_TWO_DIR}/storage-pools/${pool}/custom/default_images/images"
  fi

  # The image tarball is available on both nodes
  fingerprint=$(LXD_DIR="${LXD_ONE_DIR}" lxc image info testimage | awk '/^Fingerprint/ {print $2}')
  [ -f "${LXD_ONE_DIR}/images/${fingerprint}" ]
  [ -f "${node2ImagesDir}/${fingerprint}" ]

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Wait for the test image to be synced into the joined node on the background
  retries=10
  while [ "${retries}" != "0" ]; do
    if [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ]; then
        sleep 0.5
        retries=$((retries-1))
        continue
    fi
    break
  done

  if [ "${retries}" -eq 0 ]; then
      echo "Images failed to synced into the joined node"
      return 1
  fi

  # Delete the imported image
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${LXD_TWO_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${node2ImagesDir}/${fingerprint}" ] || false
  [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ] || false

  # Import the test image on node3
  LXD_DIR="${LXD_THREE_DIR}" ensure_import_testimage

  # The image is visible through all three nodes
  LXD_DIR="${LXD_ONE_DIR}" lxc image list | grep -wF testimage
  LXD_DIR="${LXD_TWO_DIR}" lxc image list | grep -wF testimage
  LXD_DIR="${LXD_THREE_DIR}" lxc image list | grep -wF testimage

  # The image tarball is available on all three nodes
  fingerprint=$(LXD_DIR="${LXD_ONE_DIR}" lxc image info testimage | awk '/^Fingerprint/ {print $2}')
  [ -f "${LXD_ONE_DIR}/images/${fingerprint}" ]
  [ -f "${node2ImagesDir}/${fingerprint}" ]
  [ -f "${LXD_THREE_DIR}/images/${fingerprint}" ]

  # Delete the imported image
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ]
  [ ! -f "${LXD_TWO_DIR}/images/${fingerprint}" ]
  [ ! -f "${node2ImagesDir}/${fingerprint}" ] || false
  [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ]

  # Import the image from the container
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 -d "${SMALL_ROOT_DISK}"

  # Modify the container's rootfs and create a new image from the container
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 -- touch /a
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force
  LXD_DIR="${LXD_ONE_DIR}" lxc publish c1 --alias new-image

  fingerprint=$(LXD_DIR="${LXD_ONE_DIR}" lxc image info new-image | awk '/^Fingerprint/ {print $2}')
  [ -f "${LXD_ONE_DIR}/images/${fingerprint}" ]
  [ -f "${node2ImagesDir}/${fingerprint}" ]
  [ -f "${LXD_THREE_DIR}/images/${fingerprint}" ]

  # Delete the imported image
  LXD_DIR="${LXD_TWO_DIR}" lxc image delete new-image
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${LXD_TWO_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${node2ImagesDir}/${fingerprint}" ] || false
  [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ] || false

  # Delete the container
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1

  # Delete the imported image
  fingerprint=$(LXD_DIR="${LXD_ONE_DIR}" lxc image info testimage | awk '/^Fingerprint/ {print $2}')
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${LXD_TWO_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${node2ImagesDir}/${fingerprint}" ] || false
  [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ] || false

  # Disable the image replication
  LXD_DIR="${LXD_TWO_DIR}" lxc config set cluster.images_minimal_replica 1
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F 'cluster.images_minimal_replica: "1"'
  LXD_DIR="${LXD_TWO_DIR}" lxc info | grep -F 'cluster.images_minimal_replica: "1"'
  LXD_DIR="${LXD_THREE_DIR}" lxc info | grep -F 'cluster.images_minimal_replica: "1"'

  # Import the test image on node2
  LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage

  # The image is visible through all three nodes
  LXD_DIR="${LXD_ONE_DIR}" lxc image list | grep -wF testimage
  LXD_DIR="${LXD_TWO_DIR}" lxc image list | grep -wF testimage
  LXD_DIR="${LXD_THREE_DIR}" lxc image list | grep -wF testimage

  # The image tarball is only available on node2
  fingerprint=$(LXD_DIR="${LXD_TWO_DIR}" lxc image info testimage | awk '/^Fingerprint/ {print $2}')
  [ -f "${node2ImagesDir}/${fingerprint}" ]
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ] || false

  # Delete the imported image
  LXD_DIR="${LXD_TWO_DIR}" lxc image delete testimage
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${LXD_TWO_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${node2ImagesDir}/${fingerprint}" ] || false
  [ ! -f "${LXD_THREE_DIR}/images/${fingerprint}" ] || false

  if [ -n "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get storage.images_volume)" ]; then
    LXD_DIR="${LXD_TWO_DIR}" lxc config unset storage.images_volume
  fi

  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${pool}" images
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete "${pool}"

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

test_clustering_image_proxy_bypass() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  sub_test "Image replication bypasses configured HTTP proxy"
  # Set core.proxy_https to a non-existent proxy. Cluster traffic should bypass the proxy entirely.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.proxy_https "http://127.0.0.1:1"
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.proxy_http "http://127.0.0.1:1"

  # Import the test image on node1
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage

  # The image should be visible through both nodes
  LXD_DIR="${LXD_ONE_DIR}" lxc image list | grep -wF testimage
  LXD_DIR="${LXD_TWO_DIR}" lxc image list | grep -wF testimage

  # The image tarball should be available on both nodes
  fingerprint=$(LXD_DIR="${LXD_ONE_DIR}" lxc image info testimage | awk '/^Fingerprint/ {print $2}')
  [ -f "${LXD_ONE_DIR}/images/${fingerprint}" ]
  [ -f "${LXD_TWO_DIR}/images/${fingerprint}" ]

  # Clean up the image
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  [ ! -f "${LXD_ONE_DIR}/images/${fingerprint}" ] || false
  [ ! -f "${LXD_TWO_DIR}/images/${fingerprint}" ] || false

  # Unset the proxy configuration
  LXD_DIR="${LXD_ONE_DIR}" lxc config unset core.proxy_https
  LXD_DIR="${LXD_ONE_DIR}" lxc config unset core.proxy_http

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_join_proxy_bypass() {
  sub_test "Cluster join bypasses HTTP_PROXY and HTTPS_PROXY environment variables"

  with_bad_proxy() {
    HTTP_PROXY="http://127.0.0.1:1" HTTPS_PROXY="http://127.0.0.1:1" \
    http_proxy="http://127.0.0.1:1" https_proxy="http://127.0.0.1:1" \
    "$@"
  }

  # Bootstrap the first node with proxy env vars pointing to an unreachable proxy.
  with_bad_proxy spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Join a second node with proxy env vars still set.
  with_bad_proxy spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Verify the cluster is functional by checking both nodes are present.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF node1
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF node2

  # Verify both nodes are online.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF "status: Online"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "status: Online"

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_dns() {
  # Because we do not want tests to only run on Ubuntu (due to cluster's fan network dependency)
  # instead we will just spawn forkdns directly and check DNS resolution.

  local ipRand forkdns_pid1 forkdns_pid2
  ipRand=$(shuf -i 0-9 -n 1)

  # Create first dummy interface for forkdns
  ip link add "${prefix}1" type dummy
  ip link set "${prefix}1" up
  ip a add 127.0.1.1"${ipRand}"/32 dev "${prefix}1"

  # Create forkdns config directory
  mkdir "${LXD_DIR}"/networks/lxdtest1/forkdns.servers -p

  # Launch forkdns (we expect syslog error about missing servers.conf file)
  lxd forkdns 127.0.1.1"${ipRand}":1053 lxd lxdtest1 &
  forkdns_pid1=$!

  # Create first dummy interface for forkdns
  ip link add "${prefix}2" type dummy
  ip link set "${prefix}2" up
  ip a add 127.0.1.2"${ipRand}"/32 dev "${prefix}2"

  # Create forkdns config directory
  mkdir "${LXD_DIR}"/networks/lxdtest2/forkdns.servers -p

  # Launch forkdns (we expect syslog error about missing servers.conf file)
  lxd forkdns 127.0.1.2"${ipRand}":1053 lxd lxdtest2 &
  forkdns_pid2=$!

  # Let the processes come up
  sleep 0.1

  # Create servers list file for forkdns1 pointing at forkdns2 (should be live reloaded)
  echo "127.0.1.2${ipRand}" > "${LXD_DIR}"/networks/lxdtest1/forkdns.servers/servers.conf.tmp
  mv "${LXD_DIR}"/networks/lxdtest1/forkdns.servers/servers.conf.tmp "${LXD_DIR}"/networks/lxdtest1/forkdns.servers/servers.conf

  # Create fake DHCP lease file on forkdns2 network
  echo "$(date +%s) 00:16:3e:98:05:40 10.140.78.145 test1 ff:2b:a8:0a:df:00:02:00:00:ab:11:36:ea:11:e5:37:e0:85:45" > "${LXD_DIR}"/networks/lxdtest2/dnsmasq.leases

  # Test querying forkdns1 for A record that is on forkdns2 network
  if ! dig @127.0.1.1"${ipRand}" -p1053 test1.lxd | grep -F "10.140.78.145" ; then
    echo "test1.lxd A DNS resolution failed"
    false
  fi

  # Test querying forkdns1 for AAAA record when equivalent A record is on forkdns2 network
  if ! dig @127.0.1.1"${ipRand}" -p1053 AAAA test1.lxd | grep -F "status: NOERROR" ; then
    echo "test1.lxd empty AAAAA DNS resolution failed"
    false
  fi

  # Test querying forkdns1 for PTR record that is on forkdns2 network
  if ! dig @127.0.1.1"${ipRand}" -p1053 -x 10.140.78.145 | grep -F "test1.lxd" ; then
    echo "10.140.78.145 PTR DNS resolution failed"
    false
  fi

  # Test querying forkdns1 for A record that is on forkdns2 network with recursion disabled to
  # ensure request isn't relayed
  if ! dig @127.0.1.1"${ipRand}" -p1053 +norecurse test1.lxd | grep -F "NXDOMAIN" ; then
    echo "test1.lxd A norecurse didnt return NXDOMAIN"
    false
  fi

  # Test querying forkdns1 for PTR record that is on forkdns2 network with recursion disabled to
  # ensure request isn't relayed
  if ! dig @127.0.1.1"${ipRand}" -p1053 +norecurse -x 10.140.78.145 | grep -F "NXDOMAIN" ; then
    echo "10.140.78.145 PTR norecurse didnt return NXDOMAIN"
    false
  fi

  # Cleanup
  kill_go_proc "${forkdns_pid1}"
  kill_go_proc "${forkdns_pid2}"
  ip link delete "${prefix}1"
  ip link delete "${prefix}2"
}

test_clustering_fan() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Import the test image on node1
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage

  local fanbridge="${prefix}f"

  echo "Create a fan bridge"
  LXD_DIR="${LXD_ONE_DIR}" lxc network create --target node1 "${fanbridge}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network create --target node2 "${fanbridge}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${fanbridge}" bridge.mode=fan dns.domain=fantastic
  LXD_DIR="${LXD_ONE_DIR}" lxc network show "${fanbridge}"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc network get "${fanbridge}" bridge.mode)" = "fan" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc network get "${fanbridge}" dns.domain)" = "fantastic" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc network get "${fanbridge}" fan.underlay_subnet)" = "100.64.0.0/16" ]

  echo "Create 2 containers"
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node1 testimage c1 -d "${SMALL_ROOT_DISK}" -n "${fanbridge}"
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node2 testimage c2 -d "${SMALL_ROOT_DISK}" -n "${fanbridge}"

  echo "Get DHCP leases"
  IP_C1="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 -- udhcpc -f -i eth0 -n -q -t5 2>&1 | awk '/obtained/ {print $4}')"
  IP_C2="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec c2 -- udhcpc -f -i eth0 -n -q -t5 2>&1 | awk '/obtained/ {print $4}')"

  echo "Configure IP addresses"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 -- ip addr add "${IP_C1}"/8 dev eth0
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c2 -- ip addr add "${IP_C2}"/8 dev eth0
  LXD_DIR="${LXD_ONE_DIR}" lxc list

  echo "Check that the containers are reachable from each other using IPs"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 -- ping -nc2 -i0.1 -W1 "${IP_C2}"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c2 -- ping -nc2 -i0.1 -W1 "${IP_C1}"

  echo "Check that the DHCP leases are cleaned up post-migration"
  grep -qF " c1 " "${LXD_ONE_DIR}/networks/${fanbridge}/dnsmasq.leases"
  LXD_DIR="${LXD_ONE_DIR}" lxc stop -f c1
  LXD_DIR="${LXD_ONE_DIR}" lxc move c1 --target node2
  LXD_DIR="${LXD_ONE_DIR}" lxc start c1
  if grep -qF " c1 " "${LXD_ONE_DIR}/networks/${fanbridge}/dnsmasq.leases" ; then
    echo "DHCP lease not released"
    false
  fi

  echo "Cleaning up"
  LXD_DIR="${LXD_ONE_DIR}" lxc delete -f c1 c2
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${fanbridge}"

  echo "Tearing down cluster"
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_recover() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Wait a bit for raft roles to update.
  sleep 5

  # Check the current database nodes
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster list-database | grep -F "100.64.1.101:8443"
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster list-database | grep -F "100.64.1.102:8443"
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster list-database | grep -F "100.64.1.103:8443"

  # Create a test project, just to insert something in the database.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create p1

  # Trying to recover a running daemon results in an error.
  ! LXD_DIR="${LXD_ONE_DIR}" lxd cluster recover-from-quorum-loss || false

  # Shutdown all nodes.
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  # Now recover the first node and restart it.
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster recover-from-quorum-loss -q
  respawn_lxd_cluster_member "${ns1}" "${LXD_ONE_DIR}"

  # The project we had created is still there
  LXD_DIR="${LXD_ONE_DIR}" lxc project list | grep -wF p1

  # The database nodes have been updated
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster list-database | grep -F "100.64.1.101:8443"
  ! LXD_DIR="${LXD_ONE_DIR}" lxd cluster list-database | grep -F "100.64.1.102:8443" || false

  # Cleanup the dead node.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node2 --force --yes
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node3 --force --yes

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}

# Putting HAproxy in front of a cluster allows to use a single address to access
# the cluster, filter out some bogus/spam/malicious requests without terminating
# TLS and while preserving the original client IP addresses.
test_clustering_ha() {
  local successes
  local failures
  local FOUND_RADOSGW

  # Workaround radosgw binding port 80
  FOUND_RADOSGW="false"
  if command -v microceph >/dev/null && ss --no-header -nltp 'sport inet:80' | grep -wF radosgw >/dev/null; then
    FOUND_RADOSGW="true"
    microceph disable rgw
  fi

  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  echo "Get IP:port of all cluster members"
  LXD_ONE_ADDR="$(LXD_DIR="${LXD_ONE_DIR}" lxc config get core.https_address)"
  LXD_TWO_ADDR="$(LXD_DIR="${LXD_TWO_DIR}" lxc config get core.https_address)"

  # Extract host and port of the first member
  LXD_ONE_HOST="$(echo "${LXD_ONE_ADDR}" | cut -d: -f1)"
  LXD_ONE_PORT="$(echo "${LXD_ONE_ADDR}" | cut -d: -f2)"

  echo "Configure HAproxy"
  FRONTEND_ADDR="127.1.2.3"
  HOSTNAME="$(hostname)"
  PROXY_PROTOCOL="true"
  CONN_RATE="20"
  setup_haproxy
  configure_haproxy "${FRONTEND_ADDR}" "${HOSTNAME}" "${PROXY_PROTOCOL}" "${CONN_RATE}" "${LXD_ONE_ADDR}" "${LXD_TWO_ADDR}" > /etc/haproxy/haproxy.cfg
  start_haproxy

  # Prepend a host entry for the HAProxy frontend address so existing hostname entries do not shadow it.
  sed -i "1i ${FRONTEND_ADDR} ${HOSTNAME}" /etc/hosts

  # A connection refusal would also pass the PROXY protocol rejection check below.
  if ! waitTCPPort "${HOSTNAME}" 443 open 50; then
    echo "Timed out connecting to the HAProxy frontend at ${HOSTNAME}:443" >&2
    ss -lntp 'sport = :443'
    journalctl --boot --unit=haproxy.service --lines=30 --no-pager
    return 1
  fi

  echo "Get a remote add token"
  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"

  if [ "${PROXY_PROTOCOL}" = "true" ]; then
    echo "Check that the communication fails due to using the PROXY protocol while LXD does not expect it"
    ! lxc remote add ha-cluster "https://${HOSTNAME}:443" --token "${token}" || false

    echo "Configure LXD to accept the PROXY protocol from HAproxy's address"
    HAPROXY_ADDR="$(ip route get "${LXD_ONE_HOST}" | sed -n '/src/ s/.* src \([^ ]\+\) .*/\1/p')"
    LXD_DIR="${LXD_ONE_DIR}" lxc config set core.https_trusted_proxy "${HAPROXY_ADDR}"
  fi

  echo "Add a remote going through the HAproxy"
  lxc remote add ha-cluster "https://${HOSTNAME}:443" --token "${token}"

  echo "Test connectivity through the HAproxy"
  lxc cluster list ha-cluster:

  echo "Test the HTTP listener for ACME support"
  # Wrong vhost
  [ "$(curl -s -o /dev/null -w "%{http_code}" --resolve "localhost:80:${FRONTEND_ADDR}" "http://localhost/.well-known/acme-challenge/")" = "403" ]
  # Wrong path
  [ "$(curl -s -o /dev/null -w "%{http_code}" "http://${HOSTNAME}/.well-known/foo-bar")" = "403" ]
  # Valid path
  [ "$(curl -s -o /dev/null -w "%{http_code}" "http://${HOSTNAME}/.well-known/acme-challenge/")" = "301" ]
  [ "$(curl -s -o /dev/null -w "%{redirect_url}" "http://${HOSTNAME}/.well-known/acme-challenge/")" = "https://${HOSTNAME}/.well-known/acme-challenge/" ]

  echo "Verify direct connectivity to a member that will later be removed"
  waitTCPPort "${LXD_ONE_HOST}" "${LXD_ONE_PORT}"

  echo "Remove one of the cluster members"
  lxc cluster remove ha-cluster:node1 --yes
  sleep 0.5
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  rm -f "${LXD_ONE_DIR}/unix.socket"
  waitTCPPort "${LXD_ONE_HOST}" "${LXD_ONE_PORT}" closed

  # Allow time for dqlite to reshuffle roles.
  sleep 0.5

  echo "Verify that remaining members are able to serve requests"
  lxc cluster list ha-cluster:

  echo "Test rate limit is enforced and some connections are rejected"
  successes=0
  failures=0
  for i in $(seq "$((CONN_RATE + 5))"); do
    echo "Connection attempt (${i})"
    if lxc query ha-cluster:/ >/dev/null; then
      successes="$((successes+1))"
    else
      failures="$((failures+1))"
    fi
  done

  echo "Successes: ${successes}, Failures: ${failures}"
  [ "${successes}" -ge 1 ]
  [ "${failures}" -ge 10 ]

  echo "Cleanup"
  lxc remote remove ha-cluster

  stop_haproxy
  sed -i '/^127\.1\.2\.3/ d' /etc/hosts

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"

  # Restore the original state of the system
  if [ "${FOUND_RADOSGW}" = "true" ]; then
    microceph enable rgw
  fi
}

# When a voter cluster member is shutdown, its role gets transferred to a spare
# node.
test_clustering_handover() {
  spawn_lxd_and_bootstrap_cluster

  echo "Launched member 1"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  echo "Launched member 2"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  echo "Launched member 3"

  # Spawn a fourth node, this will be a non-voter, stand-by node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  echo "Launched member 4"

  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list | grep -wFc "database-standby")" = "1" ]

  # Shutdown the first node.
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  echo "Stopped member 1"

  # The fourth node has been promoted, while the first one demoted.
  LXD_DIR="${LXD_THREE_DIR}" lxd sql local 'SELECT * FROM raft_nodes'
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster ls
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node4
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster show node1
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node4 | grep -xF -- "- database-voter"
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster show node1 | grep -xF "database: false"

  # Even if we shutdown one more node, the cluster is still available.
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown

  echo "Stopped member 2"

  LXD_DIR="${LXD_THREE_DIR}" lxc cluster list

  # Respawn the first node, which is now a spare, and the second node, which
  # is still a voter.
  echo "Respawning cluster members 1 and 2..."
  respawn_lxd_cluster_member "${ns1}" "${LXD_ONE_DIR}"
  respawn_lxd_cluster_member "${ns2}" "${LXD_TWO_DIR}"

  echo "Started members 1 and 2"

  # Shutdown two voters concurrently.
  echo "Shutting down cluster members 2 and 3..."
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown &
  pid1="$!"
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown &
  pid2="$!"

  wait "$pid1"
  wait "$pid2"
  echo "Cluster members 2 and 3 stopped..."

  echo "Stopped members 2 and 3"

  # Bringing back one of them restore the quorum.
  echo "Respawning cluster member 2..."
  respawn_lxd_cluster_member "${ns2}" "${LXD_TWO_DIR}"

  echo "Started member 2"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
}

# If a voter node crashes and is detected as offline, its role is migrated to a
# stand-by.
test_clustering_rebalance() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Spawn a fourth node
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Wait a bit for raft roles to update.
  sleep 5

  # Check there is one database-standby member.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list | grep -wFc "database-standby")" = "1" ]

  # Kill the second node.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.offline_threshold 11
  # XXX: intentionally not using `kill_go_proc` helper as we want abrupt termination (sacrificing some coverage data).
  kill -9 "$(< "${LXD_TWO_DIR}/lxd.pid")"

  # Wait for the second node to be considered offline and be replaced by the
  # fourth node.
  sleep 11

  # The second node is offline and has been demoted.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "status: Offline"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "database: false"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node4 | grep -xF "status: Online"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node4 | grep -xF -- "- database-voter"

  # Respawn the second node. It won't be able to disrupt the current leader,
  # since dqlite uses pre-vote.
  respawn_lxd_cluster_member "${ns2}" "${LXD_TWO_DIR}"
  sleep 12

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "status: Online"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "database: true"

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
}

test_clustering_rebalance_remove_leader() {
  echo "Create two node cluster"
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  echo "Verify clustering enabled on both nodes"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -F node1
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -F node2

  # Wait for cluster to stabilize and role rebalancing to complete
  echo "Waiting for both nodes to have database role..."
  for _ in $(seq 10); do
    if LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -F "database: true" && \
       LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "database: true"; then
      break
    fi
    sleep 0.5
  done

  echo "Verify we have two database nodes"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -F "database: true"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "database: true"

  echo "Remove the leader node from the cluster"
  # When a leader removes itself, clusterPutDisable() is called, which in turn calls ReplaceDaemon().
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node1 --force --yes

  echo "Wait for node1 daemon to restart after removal"
  # The daemon restarts itself after cluster removal via ReplaceDaemon()
  LXD_DIR="${LXD_ONE_DIR}" lxd waitready --timeout=30

  echo "Verify node1 is still functional with clustering disabled"
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F "server_clustered: false"

  echo "Verify node2 is still clustered and is now the only member"
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list # For debugging
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list -f csv | wc -l)" = "1" ]
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node2 | grep -F "database: true"

  echo "Clean up"
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

# Recover a cluster where a raft node was removed from the nodes table but not
# from the raft configuration.
test_clustering_remove_raft_node() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Configuration keys can be changed on any node.
  LXD_DIR="${LXD_TWO_DIR}" lxc config set cluster.offline_threshold 11
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F 'cluster.offline_threshold: "11"'
  LXD_DIR="${LXD_TWO_DIR}" lxc info | grep -F 'cluster.offline_threshold: "11"'

  # The preseeded network bridge exists on all nodes.
  nsenter -m -n -t "$(< "${TEST_DIR}/ns/${ns1}/PID")" -- ip link show "${bridge}" > /dev/null
  nsenter -m -n -t "$(< "${TEST_DIR}/ns/${ns2}/PID")" -- ip link show "${bridge}" > /dev/null

  # Create a pending network and pool, to show that they are not
  # considered when checking if the joining node has all the required
  # networks and pools.
  LXD_DIR="${LXD_TWO_DIR}" lxc storage create pool1 dir --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create net1 --target node2

  # Spawn a third node, using the non-leader node2 as join target.
  spawn_lxd_and_join_cluster "${cert}" 3 2 "${LXD_ONE_DIR}"

  # Spawn a fourth node, this will be a database-standby node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list

  # Kill the second node, to prevent it from transferring its database role at shutdown.
  # XXX: intentionally not using `kill_go_proc` helper as we want abrupt termination (sacrificing some coverage data).
  kill -9 "$(< "${LXD_TWO_DIR}/lxd.pid")"

  # Remove the second node from the database but not from the raft configuration.
  retries=10
  while [ "${retries}" != "0" ]; do
    LXD_DIR="${LXD_ONE_DIR}" lxd sql global "DELETE FROM nodes WHERE address = '100.64.1.102:8443'" && break
    sleep 0.5
    retries=$((retries-1))
  done

  if [ "${retries}" -eq 0 ]; then
      echo "Failed to remove node from database"
      return 1
  fi

  # Let the heartbeats catch up.
  sleep 11

  # The node does not appear anymore in the cluster list.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node2" || false

  # There are only 2 database nodes.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- database-leader"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node3 | grep -xF -- "- database-voter"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node4 | grep -xF -- "- database-voter"

  # The second node is still in the raft_nodes table.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql local --format csv "SELECT COUNT(*) FROM raft_nodes WHERE address = '100.64.1.102:8443'")" = 1 ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql local --format csv "SELECT COUNT(*) FROM raft_nodes")" = 4 ]

  # Force removing the raft node.
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster remove-raft-node -q "100.64.1.102"

  # Wait for a heartbeat to propagate and a rebalance to be performed.
  sleep 11

  # We're back to 3 database nodes.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- database-leader"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node3 | grep -xF -- "- database-voter"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node4 | grep -xF -- "- database-voter"

  # The second node is gone from the raft_nodes_table.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql local --format csv "SELECT COUNT(*) FROM raft_nodes WHERE address = '100.64.1.102:8443'")" = 0 ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql local --format csv "SELECT COUNT(*) FROM raft_nodes")" = 3 ]
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
}

test_clustering_failure_domains() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node, using the non-leader node2 as join target.
  spawn_lxd_and_join_cluster "${cert}" 3 2 "${LXD_ONE_DIR}"

  # Spawn a fourth node, this will be a non-database node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Spawn a fifth node, using non-database node4 as join target.
  spawn_lxd_and_join_cluster "${cert}" 5 4 "${LXD_ONE_DIR}"

  # Spawn a sixth node, using non-database node4 as join target.
  spawn_lxd_and_join_cluster "${cert}" 6 4 "${LXD_ONE_DIR}"

  # Default failure domain
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "failure_domain: default"

  # Test the new failure-domain subcommand by setting failure domains
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain set node1 az1
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain set node2 az2
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain set node3 az3
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain set node4 az1
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain set node5 az2
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain set node6 az3

  # Verify failure domain was set
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "failure_domain: az2"

  # Test the get subcommand
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster failure-domain get node2)" = "az2" ]

  # Shutdown a node in az2, its replacement is picked from az2.
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  sleep 3

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "database: false"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node5 | grep -xF "database: true"

  LXD_DIR="${LXD_SIX_DIR}" lxd shutdown
  LXD_DIR="${LXD_FIVE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_SIX_DIR}/unix.socket"
  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_FIVE_DIR}"
  kill_lxd "${LXD_SIX_DIR}"
}

test_clustering_image_refresh() {
  # The random storage backend is not supported in clustering tests,
  # since we need to have the same storage driver on all nodes, so use the driver chosen for the standalone pool.
  local poolDriver
  poolDriver="$(storage_backend "$LXD_INITIAL_DIR")"

  # Spawn first node
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.images_minimal_replica=1 images.auto_update_interval=1

  # The state of the preseeded storage pool shows up as CREATED
  LXD_DIR="${LXD_ONE_DIR}" lxc storage list | grep -wF data | grep -wF CREATED

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Spawn public node which has a public testimage
  setup_clustering_netns 4
  LXD_REMOTE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  ns4="${prefix}4"

  LXD_NETNS="${ns4}" spawn_lxd "${LXD_REMOTE_DIR}" false
  dir_configure "${LXD_REMOTE_DIR}"
  LXD_DIR="${LXD_REMOTE_DIR}" deps/import-busybox --alias testimage --public

  LXD_DIR="${LXD_REMOTE_DIR}" lxc config set core.https_address "100.64.1.104:8443"

  # Create an image registry backed by an authenticated cluster link to the remote.
  LXD_DIR="${LXD_REMOTE_DIR}" lxc auth group create img-group
  LXD_DIR="${LXD_REMOTE_DIR}" lxc auth group permission add img-group project default can_view
  LXD_DIR="${LXD_REMOTE_DIR}" lxc auth group permission add img-group project default can_view_images
  token="$(LXD_DIR="${LXD_REMOTE_DIR}" lxc cluster link create lxd_one --quiet --auth-group img-group)"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --token "${token}"
  LXD_DIR="${LXD_ONE_DIR}" lxc image registry create cluster cluster=lxd_two source_project=default

  sub_test "Image download via private LXD image registry"
  LXD_DIR="${LXD_ONE_DIR}" lxc project create registry-download
  LXD_DIR="${LXD_ONE_DIR}" lxc image copy cluster:testimage local: --alias clustertest --target-project registry-download
  cluster_fingerprint="$(LXD_DIR="${LXD_ONE_DIR}" lxc image info clustertest --project registry-download | awk '/^Fingerprint:/ {print $2}')"
  stat --terse "${LXD_ONE_DIR}/images/${cluster_fingerprint}"
  LXD_DIR="${LXD_ONE_DIR}" lxc image delete clustertest --project registry-download
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete registry-download

  LXD_DIR="${LXD_REMOTE_DIR}" lxc init testimage c1

  # Create additional projects
  LXD_DIR="${LXD_ONE_DIR}" lxc project create foo
  LXD_DIR="${LXD_ONE_DIR}" lxc project create bar

  # Copy default profile to all projects (this includes the root disk)
  LXD_DIR="${LXD_ONE_DIR}" lxc profile show default | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default --project foo
  LXD_DIR="${LXD_ONE_DIR}" lxc profile show default | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default --project bar

  for project in default foo bar; do
    # Copy the image to each project from the image registry.
    LXD_DIR="${LXD_ONE_DIR}" lxc image copy cluster:testimage local: --alias testimage --target-project "${project}"

    # Disable autoupdate for testimage in project foo
    if [ "${project}" = "foo" ]; then
      auto_update=false
    else
      auto_update=true
    fi

    LXD_DIR="${LXD_ONE_DIR}" lxc image show testimage --project "${project}" | sed -r "s/auto_update: .*/auto_update: ${auto_update}/g" | LXD_DIR="${LXD_ONE_DIR}" lxc image edit testimage --project "${project}"

    # Create a container in each project
    LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c1 --project "${project}"
  done

  old_fingerprint="$(LXD_DIR="${LXD_REMOTE_DIR}" lxc image info testimage | awk '/^Fingerprint:/ {print $2}')"

  # Check the image file was distributed initially to all members (because it was needed when creating an instance on each member).
  for lxd_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}" "${LXD_THREE_DIR}"; do
    stat --terse "${lxd_dir}/images/${old_fingerprint}"
  done

  # Modify public testimage
  echo "${RANDOM}" | LXD_DIR="${LXD_REMOTE_DIR}" lxc file push - c1/foo
  LXD_DIR="${LXD_REMOTE_DIR}" lxc publish c1 --alias testimage --reuse --public
  new_fingerprint="$(LXD_DIR="${LXD_REMOTE_DIR}" lxc image info testimage | awk '/^Fingerprint:/ {print $2}')"

  pids=""

  if [ "${poolDriver}" != "dir" ]; then
    # Check image storage volume records exist.
    if [ "${poolDriver}" = "ceph" ]; then
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${old_fingerprint}'")" = 1 ]
    else
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${old_fingerprint}'")" = 3 ]
    fi
  fi

  # Trigger image refresh on all nodes
  for lxd_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}" "${LXD_THREE_DIR}"; do
    LXD_DIR="${lxd_dir}" lxc query /internal/testing/image-refresh &
    pids="$! ${pids}"
  done

  # Wait for the image to be refreshed
  for pid in ${pids}; do
    # Don't fail if PID isn't available as the process could be done already.
    wait "${pid}" || true
  done

  # Check the image files were updated correctly.
  # Node 1 should have both old and new images because:
  # - It originally had the old image in a project with auto update disabled
  # - It also has an instance in a project with auto update enabled.
  # Node 2 should have only the old image because it only has an instance in a project with auto update disabled.
  # Node 3 should have only the new image because it only has an instance in a project with auto update enabled.
  stat --terse "${LXD_ONE_DIR}/images/${old_fingerprint}"
  stat --terse "${LXD_ONE_DIR}/images/${new_fingerprint}"
  stat --terse "${LXD_TWO_DIR}/images/${old_fingerprint}"
  stat --terse "${LXD_THREE_DIR}/images/${new_fingerprint}"

  if [ "${poolDriver}" != "dir" ]; then
    # Check image storage volume records actually removed from relevant members and replaced with new fingerprint.
    if [ "${poolDriver}" = "ceph" ]; then
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${old_fingerprint}'")" = 0 ]
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${new_fingerprint}'")" = 1 ]
    else
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${old_fingerprint}'")" = 1 ]
      [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${new_fingerprint}'")" = 2 ]
    fi
  fi

  # The projects default and bar should have received the new image
  # while project foo should still have the old image.
  # Also, it should only show 1 entry for the old image and 2 entries
  # for the new one.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="foo"')" = "${old_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM images WHERE fingerprint = '${old_fingerprint}'")" = 1 ]

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="default"')" = "${new_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="bar"')" = "${new_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM images WHERE fingerprint = '${new_fingerprint}'")" = 2 ]

  pids=""

  # Trigger image refresh on all nodes. This shouldn't do anything as the image
  # is already up-to-date.
  for lxd_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}" "${LXD_THREE_DIR}"; do
    LXD_DIR="${lxd_dir}" lxc query /internal/testing/image-refresh &
    pids="$! ${pids}"
  done

  # Wait for the image to be refreshed
  for pid in ${pids}; do
    # Don't fail if PID isn't available as the process could be done already.
    wait "${pid}" || true
  done

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="foo"')" = "${old_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM images WHERE fingerprint = '${old_fingerprint}'")" = 1 ]

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="default"')" = "${new_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="bar"')" = "${new_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM images WHERE fingerprint = '${new_fingerprint}'")" = 2 ]

  # Modify public testimage
  echo "${RANDOM}" | LXD_DIR="${LXD_REMOTE_DIR}" lxc file push - c1/foo
  LXD_DIR="${LXD_REMOTE_DIR}" lxc publish c1 --alias testimage --reuse --public
  new_fingerprint="$(LXD_DIR="${LXD_REMOTE_DIR}" lxc image info testimage | awk '/^Fingerprint:/ {print $2}')"

  pids=""

  # Trigger image refresh on all nodes
  for lxd_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}" "${LXD_THREE_DIR}"; do
    LXD_DIR="${lxd_dir}" lxc query /internal/testing/image-refresh &
    pids="$! ${pids}"
  done

  # Wait for the image to be refreshed
  for pid in ${pids}; do
    # Don't fail if PID isn't available as the process could be done already.
    wait "${pid}" || true
  done

  pids=""

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="foo"')" = "${old_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM images WHERE fingerprint = '${old_fingerprint}'")" = 1 ]

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="default"')" = "${new_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="bar"')" = "${new_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM images WHERE fingerprint = '${new_fingerprint}'")" = 2 ]

  # Modify public testimage again and refresh it through the API using a fingerprint prefix.
  echo "${RANDOM}" | LXD_DIR="${LXD_REMOTE_DIR}" lxc file push - c1/bar
  LXD_DIR="${LXD_REMOTE_DIR}" lxc publish c1 --alias testimage --reuse --public
  refreshed_fingerprint="$(LXD_DIR="${LXD_REMOTE_DIR}" lxc image info testimage | awk '/^Fingerprint:/ {print $2}')"
  [ "${refreshed_fingerprint}" != "${new_fingerprint}" ]

  # Record the members holding the image with auto update enabled. There must be at least two for the refreshed image to be distributed.
  member_ids="$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT DISTINCT images_nodes.node_id FROM images_nodes JOIN images ON images.id = images_nodes.image_id WHERE images.fingerprint = '${new_fingerprint}' AND images.auto_update = 1" | paste -sd,)"
  [ -n "${member_ids}" ]
  member_count="$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM nodes WHERE id IN (${member_ids})")"
  [ "${member_count}" -ge 2 ]

  for project in default bar; do
    LXD_DIR="${LXD_ONE_DIR}" lxc query -X POST --wait "/1.0/images/${new_fingerprint:0:12}/refresh?project=${project}"
  done

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="default"')" = "${refreshed_fingerprint}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT images.fingerprint FROM images JOIN projects ON images.project_id=projects.id WHERE projects.name="bar"')" = "${refreshed_fingerprint}" ]

  # The refreshed image must have been distributed to all members which held the previous one.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(DISTINCT images_nodes.node_id) FROM images_nodes JOIN images ON images.id = images_nodes.image_id WHERE images.fingerprint = '${refreshed_fingerprint}' AND images_nodes.node_id IN (${member_ids})")" = "${member_count}" ]

  if [ "${poolDriver}" != "dir" ]; then
    # The storage volumes of the previous image must have been removed from all members.
    # The dir driver is skipped as it has no optimized image volumes to begin with.
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT COUNT(*) FROM storage_volumes WHERE name = '${new_fingerprint}'")" = 0 ]
  fi

  # Clean up everything
  for project in default foo bar; do
    # shellcheck disable=SC2046
    LXD_DIR="${LXD_ONE_DIR}" lxc delete --project "${project}" $(LXD_DIR="${LXD_ONE_DIR}" lxc list --format csv --columns n --project "${project}")
    # shellcheck disable=SC2046
    LXD_DIR="${LXD_ONE_DIR}" lxc image delete --project "${project}" $(LXD_DIR="${LXD_ONE_DIR}" lxc image list --format csv --project "${project}" | cut -d, -f2)
  done

  # shellcheck disable=SC2046
  LXD_DIR="${LXD_REMOTE_DIR}" lxc delete $(LXD_DIR="${LXD_REMOTE_DIR}" lxc list --format csv --columns n)
  # shellcheck disable=SC2046
  LXD_DIR="${LXD_REMOTE_DIR}" lxc image delete $(LXD_DIR="${LXD_REMOTE_DIR}" lxc image list --format csv | cut -d, -f2)

  LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete bar

  # Ensure cleanup of the cluster's data pool to not leave any traces behind when we are using a different driver besides dir.
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete data

  LXD_DIR="${LXD_ONE_DIR}" lxc image registry delete cluster

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_REMOTE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_REMOTE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_REMOTE_DIR}"

  # shellcheck disable=SC2034
  LXD_NETNS=
}

test_clustering_evacuation() {
  wait_for_evacuation_op() {
    local lxd_dir="$1"
    local delay max_attempts i
    delay=0.2
    max_attempts=60

    # Check if the operation is still running in a loop. The jq command is a little complex because the response from
    # /1.0/operations?recursion=1 is an object where each key is the lowercased operation status, and each value is an
    # array of operations whose status matches the key. The command flattens this into a single array, then unwraps the
    # array to get a list of objects, then selects only the evacuation operation by its description, and checks the status code.
    for i in $(seq "${max_attempts}"); do
      if LXD_DIR="${lxd_dir}" lxc query /1.0/operations?recursion=1 | jq --exit-status '[.[]] | flatten | .[] | select(.description == "Evacuating cluster member") | .status_code >= 200'; then
        return 0
      fi

      sleep "${delay}"
    done

    echo "Evacuation operation still running after ${i} attempts (~${delay}s interval)"
    return 1
  }
  echo "Create cluster with 3 nodes"

  # The random storage backend is not supported in clustering tests,
  # since we need to have the same storage driver on all nodes, so use the driver chosen for the standalone pool.
  local poolDriver
  poolDriver="$(storage_backend "$LXD_INITIAL_DIR")"

  # Spawn first node
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  echo "Check the state of the preseeded storage pool shows up as CREATED"
  LXD_DIR="${LXD_ONE_DIR}" lxc storage list | grep -wF data | grep -wF CREATED

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}"

  echo "Create local pool"
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir --target node2
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir --target node3
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir

  echo "Create local storage volume"
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 vol1

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage

  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --target=node1 -c boot.host_shutdown_timeout=1

  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c2 --target=node1 -c boot.host_shutdown_timeout=1 -c cluster.evacuate=auto -s pool1

  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c3 --target=node1 -c boot.host_shutdown_timeout=1 -c cluster.evacuate=stop

  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c4 --target=node1 -c boot.host_shutdown_timeout=1 -c cluster.evacuate=migrate -s pool1

  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c5 -c boot.host_shutdown_timeout=1 --target=node1

  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c6 --target=node2 -c boot.host_shutdown_timeout=1

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create foo
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group assign node3 default,foo

  echo 'Create c7 on node1 with "volatile.cluster.group" set to "foo" to test evacuation respects the group constraint.'
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c7 --target=node1 -c volatile.cluster.group=foo
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc config get c7 volatile.cluster.group)" = "foo" ]
  # "volatile.cluster.group" is only checked during scheduling events (creation, migration, evacuation).
  # Expected: c7 created on node1.
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c7)" = "STOPPED,node1" ]

  # For debugging
  LXD_DIR="${LXD_TWO_DIR}" lxc list -c nsL

  local cluster_list
  echo "Verify node1 starts as the database leader"
  cluster_list="$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list -f json)"
  jq --exit-status '[.[] | select(any(.roles[]; . == "database-leader")) | .server_name] == ["node1"]' <<< "${cluster_list}"

  echo "Evacuate first node"
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster evacuate node1 --yes

  echo "Ensure the node is evacuated"
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -F "status: Evacuated"
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -xF "database: false"

  echo "Verify leadership moved away from the evacuated member"
  cluster_list="$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list -f json)"
  jq --exit-status '[.[] | select(any(.roles[]; . == "database-leader")) | .server_name] | length == 1 and .[0] != "node1"' <<< "${cluster_list}"

  # For debugging
  LXD_DIR="${LXD_TWO_DIR}" lxc list -c nsL

  echo 'Check c7 respects "volatile.cluster.group" and evacuates to the "foo" group (node3).'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c7)" = "STOPPED,node3" ]

  echo "Check status and location of all instances post-evacuation."
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c s  c1)" = "RUNNING" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L  c1)" != "node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c s  c2)" = "RUNNING" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L  c2)" != "node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c3)" = "STOPPED,node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c s  c4)" = "RUNNING" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L  c4)" != "node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c s  c5)" = "STOPPED" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L  c5)" != "node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c6)" = "RUNNING,node2" ]

  c1_location="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c1)"
  c2_location="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c2)"
  c4_location="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c4)"
  c5_location="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c5)"
  c6_location="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c6)"
  c7_location="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c7)"

  echo "Verify that instance migration to an evacuated node is not allowed."
  [[ "$(LXD_DIR="${LXD_TWO_DIR}" lxc move c5 --target=node1 2>&1)" == *"Error: Migration operation failure: The destination cluster member is evacuated"* ]]

  echo 'Restore first node with "skip" mode.'
  # "skip" mode restores cluster member status without starting instances or migrating back evacuated instances.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster restore node1 --action=skip --force

  echo 'Ensure the node is restored'
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -xF "status: Online"

  echo 'Verify that instances remain in their evacuated state/location'
  # c1 should stay on the node it was migrated to
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c1)" = "RUNNING,${c1_location}" ]
  # c2 should stay on the node it was migrated to
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c2)" = "RUNNING,${c2_location}" ]
  # c3 should remain stopped on node1
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c3)" = "STOPPED,node1" ]
  # c4 should stay on the node it was migrated to
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c4)" = "RUNNING,${c4_location}" ]
  # c5 should remain stopped on the node it was migrated to
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c5)" = "STOPPED,${c5_location}" ]
  # c6 should stay on the node it was already on
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c6)" = "RUNNING,${c6_location}" ]
  # c7 should stay on the node it was already on
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c7)" = "STOPPED,${c7_location}" ]

  wait_for_evacuation_op "${LXD_TWO_DIR}"

  # Now test a full restore for comparison
  echo 'Evacuate node1 again'
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster evacuate node1 --yes

  echo 'Ensure instances cannot be created on the evacuated node'
  ! LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c8 --target=node1 || false

  echo 'Ensure the node is evacuated'
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -xF "status: Evacuated"

  echo 'Restore first node (without "skip" mode)'
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster restore node1 --force

  # For debugging
  LXD_DIR="${LXD_TWO_DIR}" lxc list -c nsL

  echo 'Ensure the instances were moved back to the origin'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c1)" = "RUNNING,node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c2)" = "RUNNING,node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c3)" = "RUNNING,node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c4)" = "RUNNING,node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c5)" = "STOPPED,node1" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c6)" = "RUNNING,node2" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c sL c7)" = "STOPPED,node1" ]

  echo 'Move c7 to @default to check "volatile.cluster.group" is updated.'
  LXD_DIR="${LXD_TWO_DIR}" lxc move c7 --target=@default
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get c7 volatile.cluster.group)" = "default" ]

  echo 'Move c7 to verify "volatile.cluster.group" is cleared when moving to an explicit node outside the group.'
  LXD_DIR="${LXD_TWO_DIR}" lxc move c7 --target=node1

  echo 'Verify c7 is on the target node and "volatile.cluster.group" is cleared'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv -c L c7)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get c7 volatile.cluster.group || echo fail)" = "" ]

  echo 'Clean up'
  LXD_DIR="${LXD_TWO_DIR}" lxc delete -f c1 c2 c3 c4 c5 c6 c7

  echo "==> Test cluster evacuation with placement groups"

  echo "Create placement groups for evacuation tests"
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-evac-compact-permissive policy=compact rigor=permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-evac-compact-strict policy=compact rigor=strict
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-evac-spread-permissive policy=spread rigor=permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-evac-spread-strict policy=spread rigor=strict

  echo "==> Test: --target with placement.group is allowed"
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage target-test1 -c placement.group=pg-evac-compact-permissive -c cluster.evacuate=migrate --target node1
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L target-test1)" = "node1" ]

  echo "Verify migration with --target works when placement.group is set"
  LXD_DIR="${LXD_ONE_DIR}" lxc move target-test1 --target node2
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L target-test1)" = "node2" ]

  LXD_DIR="${LXD_ONE_DIR}" lxc delete target-test1 --force

  echo "==> Test evacuation: compact/permissive"
  # Expected: Instances preferentially on same node during evacuation, but not strictly enforced.
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-c1 -c placement.group=pg-evac-compact-permissive -c cluster.evacuate=migrate --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-c2 -c placement.group=pg-evac-compact-permissive -c cluster.evacuate=migrate --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-c3 -c placement.group=pg-evac-compact-permissive -c cluster.evacuate=migrate --target node1

  echo "Evacuating..."
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes

  echo "Verify all instances moved off node1"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c3)" != "node1" ]

  echo "Verify instances preferably on the same node"
  LXD_DIR="${LXD_ONE_DIR}" lxc list
  evac_node1=$(LXD_DIR="${LXD_ONE_DIR}" lxc list evac-c1 -f csv -c L)
  evac_node2=$(LXD_DIR="${LXD_ONE_DIR}" lxc list evac-c2 -f csv -c L)
  evac_node3=$(LXD_DIR="${LXD_ONE_DIR}" lxc list evac-c3 -f csv -c L)
  echo "evac-c1: ${evac_node1}, evac-c2: ${evac_node2}, evac-c3: ${evac_node3}"
  evac_nodes=$(printf "%s\n%s\n%s\n" "${evac_node1}" "${evac_node2}" "${evac_node3}" | sort -u | wc -l)
  echo "Instances on ${evac_nodes} different nodes"
  [ "${evac_nodes}" -le "3" ]

  echo "Restore node1 and move instances back"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force

  echo "Verify instances are back on node1"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c3)" = "node1" ]

  echo "==> Test evacuation: compact/strict"
  # Expected: All 3 instances end up on same cluster member.
  echo "Update placement group to compact/strict for existing instances"
  LXD_DIR="${LXD_ONE_DIR}" lxc config set evac-c1 placement.group pg-evac-compact-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc config set evac-c2 placement.group pg-evac-compact-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc config set evac-c3 placement.group pg-evac-compact-strict

  wait_for_evacuation_op "${LXD_ONE_DIR}"

  echo "Evacuating..."
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes

  echo "Verify all instances moved off node1"
  LXD_DIR="${LXD_ONE_DIR}" lxc list
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c3)" != "node1" ]

  echo "Verify all instances are on the same node"
  LXD_DIR="${LXD_ONE_DIR}" lxc list
  evac_node1=$(LXD_DIR="${LXD_ONE_DIR}" lxc list evac-c1 -f csv -c L)
  evac_node2=$(LXD_DIR="${LXD_ONE_DIR}" lxc list evac-c2 -f csv -c L)
  evac_node3=$(LXD_DIR="${LXD_ONE_DIR}" lxc list evac-c3 -f csv -c L)
  [ "${evac_node1}" = "${evac_node2}" ] && [ "${evac_node2}" = "${evac_node3}" ]

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force

  echo "Verify instances are back on node1"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c3)" = "node1" ]

  echo "==> Test evacuation: spread/permissive"
  # Expected: Instances distributed across at least 2 nodes (spread preference), but fallback acceptable.
  echo "Update placement group to spread/permissive for existing instances"
  LXD_DIR="${LXD_ONE_DIR}" lxc config set evac-c1 placement.group pg-evac-spread-permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc config set evac-c2 placement.group pg-evac-spread-permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc config set evac-c3 placement.group pg-evac-spread-permissive

  wait_for_evacuation_op "${LXD_ONE_DIR}"

  echo "Evacuating..."
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes

  echo "Verify all instances have moved off node1"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c3)" != "node1" ]

  echo "Verify instances are on at least 2 different nodes"
  LXD_DIR="${LXD_ONE_DIR}" lxc list
  evac_c1_node=$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)
  evac_c2_node=$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)
  evac_c3_node=$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c3)
  echo "evac-c1: ${evac_c1_node}, evac-c2: ${evac_c2_node}, evac-c3: ${evac_c3_node}"
  evac_nodes=$(printf "%s\n%s\n%s\n" "${evac_c1_node}" "${evac_c2_node}" "${evac_c3_node}" | sort -u | wc -l)
  echo "Instances on ${evac_nodes} different nodes"
  [ "${evac_nodes}" -ge "2" ]

  # For spread/strict, we need all instances on same node first, but that contradicts spread/strict's requirement
  # of one instance per node. So we delete and recreate for this test to get clean state.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force
  LXD_DIR="${LXD_ONE_DIR}" lxc delete evac-c1 evac-c2 evac-c3 --force

  echo "==> Test evacuation: spread/strict"
  # Expected: Both instances on different cluster members (strict enforcement).
  echo "Create 2 fresh instances with spread/strict placement group (only 2 nodes available after evacuation)"
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-c1 -c placement.group=pg-evac-spread-strict -c cluster.evacuate=migrate --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-c2 -c placement.group=pg-evac-spread-strict -c cluster.evacuate=migrate --target node1

  echo "Verify instances are on node1"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" = "node1" ]

  wait_for_evacuation_op "${LXD_ONE_DIR}"

  echo "Evacuating..."
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes

  echo "Verify all instances have moved off node1"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)" != "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)" != "node1" ]

  echo "Verify instances are on different nodes"
  LXD_DIR="${LXD_ONE_DIR}" lxc list
  evac_c1_node=$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c1)
  evac_c2_node=$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-c2)
  echo "evac-c1: ${evac_c1_node}, evac-c2: ${evac_c2_node}"
  [ "${evac_c1_node}" != "${evac_c2_node}" ]

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force
  LXD_DIR="${LXD_ONE_DIR}" lxc delete evac-c1 evac-c2 --force

  echo "==> Test: spread/strict with insufficient nodes for strict enforcement"
  # With 3 nodes and 3 instances, we can only place 2 instances on different nodes (only 2 available after evacuation).
  # The 3rd instance will be skipped and remain on the evacuated node.
  echo "Create 3 instances for spread/strict (more than available nodes)"
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-4a -c placement.group=pg-evac-spread-strict -c cluster.evacuate=migrate --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-4b -c placement.group=pg-evac-spread-strict -c cluster.evacuate=migrate --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-4c -c placement.group=pg-evac-spread-strict -c cluster.evacuate=migrate --target node1

  wait_for_evacuation_op "${LXD_ONE_DIR}"

  echo "Evacuating..."
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes
  LXD_DIR="${LXD_ONE_DIR}" lxc list # For debugging

  echo "Verify instances evacuated (with fallback behavior during evacuation)"
  node1_count=0
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-4a)" != "node1" ] && node1_count=$((node1_count+1))
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-4b)" != "node1" ] && node1_count=$((node1_count+1))
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L evac-4c)" != "node1" ] && node1_count=$((node1_count+1))
  echo "Instances successfully evacuated from node1: ${node1_count}/3"
  # We only expect 2 instances to evacuate (spread/strict has 2 nodes available excluding evacuated node)
  [ "${node1_count}" = "2" ]

  echo "Verify creating a 4th instance with spread/strict fails due to insufficient nodes"
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init testimage evac-4d -c placement.group=pg-evac-spread-strict -c cluster.evacuate=migrate || false

  echo "Cleaning up..."
  LXD_DIR="${LXD_ONE_DIR}" lxc delete evac-4a evac-4b evac-4c --force
  LXD_DIR="${LXD_TWO_DIR}" lxc image delete testimage

  # Clean up placement groups
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-evac-compact-permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-evac-compact-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-evac-spread-permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-evac-spread-strict

  # Ensure cleanup of the cluster's data pool to not leave any traces behind when we are using a different driver besides dir.
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete data

  # Shut down cluster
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

  # shellcheck disable=SC2034
  LXD_NETNS=
}

test_clustering_evacuation_quorum_force() {
  # Create a 2-node cluster. The second member joins as a standby, leaving
  # node1 as the only raft voter. The quorum pre-check computes:
  # requiredMajority=(totalVoters-1)/2+1 and remainingOnlineVoters=onlineVoters-1.
  # Here that becomes requiredMajority=(1-1)/2+1=1 and
  # remainingOnlineVoters=1-1=0, so evacuation without --force must fail (0 < 1).
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node.
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Verify the 2-node case above is rejected without --force.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes 2>&1)" = 'Error: Failed updating cluster member state: Insufficient online voters to maintain quorum' ]

  # Verify --force overrides the quorum safety check.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes --force

  # Verify the evacuation completed successfully and the raft role was demoted.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -xF "status: Evacuated"
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster show node1 | grep -xF "database: false"

  echo "Clean up"
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"

  # shellcheck disable=SC2034
  LXD_NETNS=
}

test_clustering_evacuation_restore_operations() {
  echo "Create cluster with 2 nodes"

  # The random storage backend is not supported in clustering tests,
  # since we need to have the same storage driver on all nodes, so use the driver chosen for the standalone pool.
  local poolDriver
  poolDriver="$(storage_backend "$LXD_INITIAL_DIR")"

  # Spawn first node
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage

  echo "Launch 3 containers on node1"
  for c in c{1..3}; do LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage "${c}" --target node1; done

  echo "Start node1 evacuation in background"
  # In a 2-node cluster node1 is the only raft voter, so bypass the pre-evacuation quorum guard.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --quiet --yes --force &
  evac_pid=$!
  sleep 0.5 # Wait a bit for the operation to register

  echo "Check evacuation fails while another evacuation is in progress"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc cluster evacuate node2 --yes 2>&1)" = 'Error: Failed updating cluster member state: Cannot evacuate "node2" while another cluster member evacuation is in progress' ]

  echo "Check restore fails while evacuation operation in progress"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force 2>&1)" = 'Error: Failed updating cluster member state: Cannot restore "node1" while an evacuate operation is in progress' ]

  echo "Check restore of another member fails while evacuation operation in progress"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc cluster restore node2 --force 2>&1)" = 'Error: Failed updating cluster member state: Failed creating "Restoring cluster member" operation record: An operation with this conflict reference is already running' ]

  echo "Wait for all containers to be evacuated"
  wait "${evac_pid}"

  echo "Verify all containers are no longer on node1 and have been evacuated to node2"
  for c in c{1..3}; do
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L "${c}")" = "node2" ]
  done

  echo "Start node1 restore in background"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --quiet --force &
  restore_pid=$!
  sleep 0.5 # Wait a bit for the operation to register

  echo "Check evacuation fails while restore operation in progress"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes 2>&1)" = 'Error: Failed updating cluster member state: Cannot evacuate "node1" while a restore operation is in progress' ]

  echo "Wait for all containers to be restored to node1"
  wait "${restore_pid}"

  echo "Verify all containers are no longer on node2 and have been restored to node1"
  for c in c{1..3}; do
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L "${c}")" = "node1" ]
  done

  echo "Clean up"
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c{1..3} --force
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${bridge}"

  # Ensure cleanup of the cluster's data pool to not leave any traces behind when we are using a different driver besides dir.
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete data

  shutdown_lxd "${LXD_ONE_DIR}"
  shutdown_lxd "${LXD_TWO_DIR}"

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_evacuation_restore_retry() {
  echo "Create cluster with 2 nodes"

  # The dir driver stores the instance volumes under a path the test can block.
  spawn_lxd_and_bootstrap_cluster dir

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" dir

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage

  echo "Create 2 containers on node1, a running container that stays on node1 and evacuate it"
  for c in c1 c2; do LXD_DIR="${LXD_ONE_DIR}" lxc init testimage "${c}" --target node1; done

  # Removing the disk source makes c3 fail to start on restore.
  local source="${TEST_DIR}/c3-source"
  mkdir "${source}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c3 --target node1 -c cluster.evacuate=stop
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c3 data disk source="${source}" path=/mnt
  LXD_DIR="${LXD_ONE_DIR}" lxc start c3

  # In a 2-node cluster node1 is the only raft voter, so bypass the pre-evacuation quorum guard.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node1 --yes --force
  for c in c1 c2; do
    [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L "${c}")" = "node2" ]
  done

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c3)" = "STOPPED" ]

  sub_test "Restore brings the member back when an instance cannot be restored"
  local blocker="${LXD_ONE_DIR}/storage-pools/data/containers/c1"
  [ ! -e "${blocker}" ]
  touch "${blocker}"
  rmdir "${source}"

  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force; then
    echo "ERROR: Restore succeeded although c1 cannot be moved back" >&2
    exit 1
  fi

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF "status: Online"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L c1)" = "node2" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L c2)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c3)" = "STOPPED" ]

  sub_test "Restoring again moves back the remaining instances"
  rm "${blocker}"
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force; then
    echo "ERROR: Restore succeeded although c3 cannot be started" >&2
    exit 1
  fi

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L c1)" = "node1" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get c1 volatile.evacuate.origin || echo fail)" = "" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c3)" = "STOPPED" ]

  sub_test "Restoring again starts the remaining local instances"
  mkdir "${source}"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c3)" = "RUNNING" ]

  sub_test "Restoring a member with no instances left to restore fails"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node1 --force 2>&1)" = 'Error: Cluster member is already restored' ]

  echo "Clean up"
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 --force
  rmdir "${source}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${bridge}"

  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete data

  shutdown_lxd "${LXD_ONE_DIR}"
  shutdown_lxd "${LXD_TWO_DIR}"

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_edit_configuration() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn 6 nodes in total for role coverage.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  spawn_lxd_and_join_cluster "${cert}" 5 1 "${LXD_ONE_DIR}"

  spawn_lxd_and_join_cluster "${cert}" 6 1 "${LXD_ONE_DIR}"

  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.offline_threshold 11

  # Ensure successful communication
  LXD_DIR="${LXD_ONE_DIR}" lxc info --target node2 | grep -F "server_name: node2"
  LXD_DIR="${LXD_TWO_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_THREE_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_FOUR_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_FIVE_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_SIX_DIR}" lxc info --target node1 | grep -F "server_name: node1"

  # Shut down all nodes, de-syncing the roles tables
  shutdown_lxd "${LXD_ONE_DIR}"
  shutdown_lxd "${LXD_TWO_DIR}"
  shutdown_lxd "${LXD_THREE_DIR}"
  shutdown_lxd "${LXD_FOUR_DIR}"

  # Force-kill the last two to prevent leadership loss.
  # XXX: intentionally not using `kill_go_proc` helper as we want abrupt termination (sacrificing some coverage data).
  daemon_pid=$(< "${LXD_FIVE_DIR}/lxd.pid")
  kill -9 "${daemon_pid}" 2>/dev/null || true
  daemon_pid=$(< "${LXD_SIX_DIR}/lxd.pid")
  kill -9 "${daemon_pid}" 2>/dev/null || true

  # Update the cluster configuration with new port numbers
  # lxd cluster edit generates ${LXD_DIR}/database/lxd_recovery_db.tar.gz
  LXD_DIR="${LXD_ONE_DIR}" lxd cluster show | sed -e "s/:8443/:9393/" | LXD_DIR="${LXD_ONE_DIR}" lxd cluster edit

  for other_dir in "${LXD_TWO_DIR}" "${LXD_THREE_DIR}" "${LXD_FOUR_DIR}" "${LXD_FIVE_DIR}" "${LXD_SIX_DIR}"; do
    cp "${LXD_ONE_DIR}/database/lxd_recovery_db.tar.gz" "${other_dir}/database/"
  done

  # While it does work to load the recovery DB on the node which generated it,
  # we should test to make sure that the recovery operation left the database
  # ready to go.
  rm "${LXD_ONE_DIR}/database/lxd_recovery_db.tar.gz"

  # Respawn the nodes
  LXD_NETNS="${ns1}" respawn_lxd "${LXD_ONE_DIR}" false
  LXD_NETNS="${ns2}" respawn_lxd "${LXD_TWO_DIR}" false
  LXD_NETNS="${ns3}" respawn_lxd "${LXD_THREE_DIR}" false
  LXD_NETNS="${ns4}" respawn_lxd "${LXD_FOUR_DIR}" false
  # shellcheck disable=SC2154
  LXD_NETNS="${ns5}" respawn_lxd "${LXD_FIVE_DIR}" false
  # Only wait on the last node, because we don't know who the voters are
  # shellcheck disable=SC2154
  LXD_NETNS="${ns6}" respawn_lxd "${LXD_SIX_DIR}" true

  # Wait for all members to be back online.
  wait_all_members_online "${LXD_SIX_DIR}"

  # Sanity check of the automated backup
  # We can't check that the backup has the same files as even LXD_ONE_DIR, because
  # the recovery process adds a segment to the global db dir, and may otherwise
  # alter dqlite files. This makes sure that the backup at least looks like `database/`.
  for dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}" "${LXD_THREE_DIR}" "${LXD_FOUR_DIR}" "${LXD_FIVE_DIR}" "${LXD_SIX_DIR}"; do
    backupFilename=$(find "${dir}" -name "db_backup.*.tar.gz")
    files=$(tar --list -f "${backupFilename}")
    # Check for dqlite segment files
    echo "${files}" | grep -xE -e "database/global/open-[0-9]" -e "database/global/[0-9]{16}-[0-9]{16}"
    echo "${files}" | grep -xF "database/local.db"

    # Recovery tarballs shouldn't be included in backups
    ! echo "${files}" | grep -F lxd_recovery_db.tar.gz || false
  done

  # Ensure successful communication
  LXD_DIR="${LXD_ONE_DIR}"   lxc info --target node2 | grep -F "server_name: node2"
  LXD_DIR="${LXD_TWO_DIR}"   lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_THREE_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_FOUR_DIR}"  lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_FIVE_DIR}"  lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_SIX_DIR}"   lxc info --target node1 | grep -F "server_name: node1"

  # Clean up
  shutdown_lxd "${LXD_ONE_DIR}"
  shutdown_lxd "${LXD_TWO_DIR}"
  shutdown_lxd "${LXD_THREE_DIR}"
  shutdown_lxd "${LXD_FOUR_DIR}"

  # Force-kill the last two to prevent leadership loss.
  # XXX: intentionally not using `kill_go_proc` helper as we want abrupt termination (sacrificing some coverage data).
  daemon_pid=$(< "${LXD_FIVE_DIR}/lxd.pid")
  kill -9 "${daemon_pid}" 2>/dev/null || true
  daemon_pid=$(< "${LXD_SIX_DIR}/lxd.pid")
  kill -9 "${daemon_pid}" 2>/dev/null || true

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_SIX_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_FIVE_DIR}"
  kill_lxd "${LXD_SIX_DIR}"
}

test_clustering_remove_members() {
  # Bootstrap the first node
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Spawn a fourth node
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Spawn a fifth node
  spawn_lxd_and_join_cluster "${cert}" 5 1 "${LXD_ONE_DIR}"

  # Spawn a sixth node
  spawn_lxd_and_join_cluster "${cert}" 6 1 "${LXD_ONE_DIR}"

  LXD_DIR="${LXD_ONE_DIR}" lxc info --target node2 | grep -F "server_name: node2"
  LXD_DIR="${LXD_TWO_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_THREE_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_FOUR_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_FIVE_DIR}" lxc info --target node1 | grep -F "server_name: node1"
  LXD_DIR="${LXD_SIX_DIR}" lxc info --target node1 | grep -F "server_name: node1"

  # stop node 6
  shutdown_lxd "${LXD_SIX_DIR}"

  # Remove node2 node3 node4 node5
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster rm node2
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster rm node3
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster rm node4
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster rm node5

  # Ensure the remaining node is working and node2, node3, node4,node5 successful reomve from cluster
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node2" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node3" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node4" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node5" || false
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node1"

  # Start node 6
  LXD_NETNS="${ns6}" respawn_lxd "${LXD_SIX_DIR}" true

  # make sure node6 is a spare node (no database roles)
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wF "node6"
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node6 | grep -E "\- database-(voter|standby|leader)$" || false

  # wait for leader update table raft_node of local database by heartbeat
  sleep 10s

  # Remove the leader, via the spare node
  LXD_DIR="${LXD_SIX_DIR}" lxc cluster rm node1

  # Ensure the remaining node is working and node1 had successful remove
  ! LXD_DIR="${LXD_SIX_DIR}" lxc cluster list | grep -wF "node1" || false
  LXD_DIR="${LXD_SIX_DIR}" lxc cluster list | grep -wF "node6"

  # Check whether node6 is changed from a spare node to a leader node.
  LXD_DIR="${LXD_SIX_DIR}" lxc cluster show node6 | grep -xF -- "- database-leader"

  # Spawn a seventh node
  spawn_lxd_and_join_cluster "${cert}" 7 6 "${LXD_SIX_DIR}"

  # Ensure the remaining node is working by join a new node7
  LXD_DIR="${LXD_SIX_DIR}" lxc info --target node7 | grep -F "server_name: node7"
  LXD_DIR="${LXD_SEVEN_DIR}" lxc info --target node6 | grep -F "server_name: node6"

  # Clean up
  shutdown_lxd "${LXD_ONE_DIR}"
  shutdown_lxd "${LXD_TWO_DIR}"
  shutdown_lxd "${LXD_THREE_DIR}"
  shutdown_lxd "${LXD_FOUR_DIR}"
  shutdown_lxd "${LXD_FIVE_DIR}"
  shutdown_lxd "${LXD_SIX_DIR}"
  shutdown_lxd "${LXD_SEVEN_DIR}"

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_SIX_DIR}/unix.socket"
  rm -f "${LXD_SEVEN_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_FIVE_DIR}"
  kill_lxd "${LXD_SIX_DIR}"
  kill_lxd "${LXD_SEVEN_DIR}"
}

test_clustering_autotarget() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Use node1 for all cluster actions.
  LXD_DIR="${LXD_ONE_DIR}"

  # Spawn c1 on node2 from node1
  lxc init --empty --target node2 c1
  [ "$(lxc list -f csv -c nL c1)" = "c1,node2" ]

  # Set node1 config to disable autotarget
  lxc cluster set node1 scheduler.instance manual

  # Spawn another node, autotargeting node2 although it has more instances.
  lxc init --empty c2
  [ "$(lxc list -f csv -c nL c2)" = "c2,node2" ]

  shutdown_lxd "${LXD_ONE_DIR}"
  shutdown_lxd "${LXD_TWO_DIR}"

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_groups() {
  echo 'Create cluster with 3 nodes'
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"
  LXD_DIR="${LXD_ONE_DIR}" lxc remote add cluster --token "${token}" "https://100.64.1.101:8443"

  # Initially, there is only the default group.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group show cluster:default
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups | jq --exit-status 'length == 1'

  # All nodes initially belong to the default group.
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/default | jq --exit-status '.members | length == 3'

  # Renaming the default group is not allowed.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster group rename cluster:default foobar || false

  lxc cluster list cluster:
  # Nodes need to belong to at least one group, removing it from the default group should therefore fail.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node1 default || false

  sub_test "Group creation and duplication checks"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:foo
  [ "$(! LXD_DIR="${LXD_ONE_DIR}" "${_LXC}" cluster group create cluster:foo 2>&1 1>/dev/null)" = 'Error: Cluster group "foo" already exists' ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:bar
  [ "$(! LXD_DIR="${LXD_ONE_DIR}" "${_LXC}" cluster group rename cluster:bar foo 2>&1 1>/dev/null)" = 'Error: Name "foo" already in use' ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:foo
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:bar

  sub_test "Group membership and rename rules"
  # Create new cluster group which should be empty.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:foobar
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/foobar | jq --exit-status '.members == []'

  # Copy both description and members from default group.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group show cluster:default | LXD_DIR="${LXD_ONE_DIR}" lxc cluster group edit cluster:foobar
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/foobar | jq --exit-status '.description == "Default cluster group"'
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/foobar | jq --exit-status '.members | length == 3'

  # Delete all members from new group.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node1 foobar
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node2 foobar
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node3 foobar

  # Add second node to new group. Node2 will now belong to both groups.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group assign cluster:node2 default,foobar
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node2 | jq --exit-status '.groups | any(. == "default")'
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node2 | jq --exit-status '.groups | any(. == "foobar")'

  # Deleting the "foobar" group should fail as it still has members.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:foobar || false

  # Since node2 now belongs to two groups, it can be removed from the default group.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node2 default
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node2

  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node2 | jq --exit-status '.groups | all(. != "default")'
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node2 | jq --exit-status '.groups | any(. == "foobar")'

  # Remove node2 from "foobar" group should fail as node2 is not in any other group.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node2 foobar || false

  # Rename group "foobar" to "blah".
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group rename cluster:foobar blah
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node2 | jq --exit-status '.groups | any(. == "blah")'

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:foobar2
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group assign cluster:node3 default,foobar2

  sub_test "Group CRUD"
  # Create a new group "newgroup".
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:newgroup
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/newgroup | jq --exit-status '.members == []'

  # Add node1 to the "newgroup" group.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group add cluster:node1 newgroup
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/members/node1 | jq --exit-status '.groups | any(. == "newgroup")'

  # Remove node1 from "newgroup".
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node1 newgroup

  # Delete cluster group "newgroup".
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:newgroup

  # Create a cluster group using yaml.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:yamlgroup <<EOF
description: foo
EOF

  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/yamlgroup | jq --exit-status '.description == "foo"'
  # Delete the cluster group "yamlgroup".
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:yamlgroup

  # Initialize a cluster group with multiple nodes.
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups -X POST -d '{"name":"multi-node-group","description":"","members":["node1","node2","node3"]}'

  # Ensure cluster group created with requested members.
  LXD_DIR="${LXD_ONE_DIR}" lxc query cluster:/1.0/cluster/groups/multi-node-group | jq --exit-status '.members | length == 3'

  # Remove nodes and delete cluster group.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node1 multi-node-group
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node2 multi-node-group
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group remove cluster:node3 multi-node-group

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:multi-node-group

  sub_test "Scheduling with groups and targeting"
  # With these settings:
  # - node1 will receive instances unless a different node is directly targeted (not via group)
  # - node2 will receive instances if either targeted by group or directly
  # - node3 will only receive instances if targeted directly
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster set cluster:node2 scheduler.instance=group
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster set cluster:node3 scheduler.instance=manual

  # Cluster group "foobar" does not exist and should therefore fail.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --target=@foobar || false

  # At this stage we have:
  # - node1 in group default accepting all instances
  # - node2 in group blah accepting group-only targeting
  # - node3 in group default accepting direct targeting only

  # c1 should go to node1.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c1)" = "node1" ]

  # c2 should go to node2. Additionally it should be possible to specify the network.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c2 --target=@blah --network "${bridge}"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c2)" = "node2" ]

  # c3 should go to node2 again. Additionally it should be possible to specify the storage pool.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c3 --target=@blah --storage data
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c3)" = "node2" ]

  # Direct targeting of node2 should work.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c4 --target=node2
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c4)" = "node2" ]

  # Direct targeting of node3 should work.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c5 --target=node3
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c5)" = "node3" ]

  sub_test "volatile.cluster.group and placement.group behavior"
  # Check "volatile.cluster.group" is set correctly.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster:c1 volatile.cluster.group || echo fail)" = "" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster:c2 volatile.cluster.group)" = "blah" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster:c3 volatile.cluster.group)" = "blah" ]

  # Setting a "placement.group" on an instance should clear "volatile.cluster.group".
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-test policy=spread rigor=permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster:c2 placement.group=pg-test
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster:c2 volatile.cluster.group || echo fail)" = "" ]

  # Creating with "placement.group" should not set "volatile.cluster.group".
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c6 --target=@blah -c placement.group=pg-test
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster:c6 volatile.cluster.group || echo fail)" = "" ]

  # Verify that instances with "volatile.cluster.group" are reported in used_by for the blah group.
  LXD_DIR="${LXD_ONE_DIR}" lxc_remote query cluster:/1.0/cluster/groups/blah | jq --exit-status '.used_by | .[] == "/1.0/instances/c3"'

  # Check deleting an in use cluster group fails.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete blah || false

  # Clean up for restricted project tests.
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 c4 c5 c6

  sub_test "Restricted project group references and visibility"
  # Create an empty cluster group and reference it from project config.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group create cluster:fizz
  LXD_DIR="${LXD_ONE_DIR}" lxc project create cluster:buzz -c restricted=true -c restricted.cluster.groups=fizz

  # Cannot launch an instance because fizz has no members.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --project buzz || false

  # Group fizz has no members, but it cannot be deleted because it is referenced by project buzz.
  LXD_DIR="${LXD_ONE_DIR}" lxc_remote query cluster:/1.0/cluster/groups/fizz | jq --exit-status '.used_by | .[] == "/1.0/projects/buzz"'
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:fizz || false

  # Restricted certificate does not see project fizz in cluster group used by URLs.
  token1="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add cluster: --name cg-cert1 --quiet --restricted --projects default)"
  LXD_CONF1=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF1}" gen_cert_and_key "client"
  LXD_CONF="${LXD_CONF1}" lxc remote add cluster_remote "${token1}"
  LXD_CONF="${LXD_CONF1}" lxc_remote query cluster_remote:/1.0/cluster/groups/fizz | jq --exit-status '.used_by == []'

  # Fine-grained TLS identity does not see project fizz in cluster group used by URLs unless any groups it is a member of have can_view on the project.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create cluster:test-group
  token2="$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity create cluster:tls/gc-cert2 --group test-group --quiet)"
  LXD_CONF2=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF2}" gen_cert_and_key "client"
  LXD_CONF="${LXD_CONF2}" lxc remote add cluster_remote "${token2}"
  LXD_CONF="${LXD_CONF2}" lxc_remote query cluster_remote:/1.0/cluster/groups/fizz | jq --exit-status '.used_by == []'
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add cluster:test-group project buzz can_view
  LXD_CONF="${LXD_CONF2}" lxc_remote query cluster_remote:/1.0/cluster/groups/fizz | jq --exit-status '.used_by | .[] == "/1.0/projects/buzz"'

  # Clean up.
  LXD_DIR="${LXD_ONE_DIR}" lxc config trust remove "cluster:$(cert_fingerprint "${LXD_CONF1}/client.crt")"
  LXD_DIR="${LXD_ONE_DIR}" lxc auth identity delete cluster:tls/gc-cert2
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group delete cluster:test-group
  rm -rf "${LXD_CONF1}" "${LXD_CONF2}"
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete cluster:buzz
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster group delete cluster:fizz

  sub_test "Restricted project targeting rules"
  LXD_DIR="${LXD_ONE_DIR}" lxc project create foo -c features.images=false -c restricted=true -c restricted.cluster.groups=blah
  LXD_DIR="${LXD_ONE_DIR}" lxc profile show default | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default --project foo

  # Check cannot create instance in restricted project that only allows blah group, when the only member that exists in the blah group also has scheduler.instance=group set (so it must be targeted via group or directly).
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --project foo || false

  # Check cannot create instance in restricted project when targeting a member that isn't in the restricted project's allowed cluster groups list.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --project foo --target=node1 || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --project foo --target=@foobar2 || false

  # Check can create instance in restricted project when not targeting any specific member, but that it will only be created on members within the project's allowed cluster groups list.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster unset cluster:node2 scheduler.instance
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --project foo
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c2 --project foo
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c1 --project foo)" = "node2" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c2 --project foo)" = "node2" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 --project foo

  # Check can specify any member or group when "restricted.cluster.groups" is empty.
  LXD_DIR="${LXD_ONE_DIR}" lxc project unset foo restricted.cluster.groups
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c1 --project foo --target=node1
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c1 --project foo)" = "node1" ]

  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty cluster:c2 --project foo --target=@blah
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L cluster:c2 --project foo)" = "node2" ]

  # Check "volatile.cluster.group" is set correctly.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get cluster:c2 --project foo volatile.cluster.group)" = "blah" ]

  # Re-set "restricted.cluster.groups" so we can verify both project and instance are in used_by.
  LXD_DIR="${LXD_ONE_DIR}" lxc project set foo restricted.cluster.groups=blah

  # Verify that both project foo and instance c2 with "volatile.cluster.group" are reported in used_by.
  LXD_DIR="${LXD_ONE_DIR}" lxc_remote query cluster:/1.0/cluster/groups/blah | jq --exit-status '.used_by | contains(["/1.0/instances/c2?project=foo", "/1.0/projects/foo"])'

  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 --project foo

  sub_test "Join a member while a project with networks is restricted to a cluster group"
  # Project features can only be changed once the project is empty.
  LXD_DIR="${LXD_ONE_DIR}" lxc project set foo features.networks=true

  # The joining member doesn't know about the cluster group until it has joined.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"
  [ "$(LXD_DIR="${LXD_FOUR_DIR}" lxc project get foo restricted.cluster.groups)" = "blah" ]

  # Clean up.
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo
  LXD_DIR="${LXD_ONE_DIR}" lxc remote rm cluster

  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
}

test_clustering_events() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node.
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Spawn a fourth node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Spawn a fifth node.
  spawn_lxd_and_join_cluster "${cert}" 5 1 "${LXD_ONE_DIR}"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_TWO_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_THREE_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_FOUR_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_FIVE_DIR}" lxc info | grep -F "server_event_mode: full-mesh"

  LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage

  # c1 should go to node1.
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --target=node1
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c L c1)" = "node1" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c2 --target=node2

  LXD_DIR="${LXD_ONE_DIR}" lxc_monitor_start "${TEST_DIR}/node1.log" --type=lifecycle
  monitorNode1PID="${LXC_MONITOR_PID}"
  LXD_DIR="${LXD_TWO_DIR}" lxc_monitor_start "${TEST_DIR}/node2.log" --type=lifecycle
  monitorNode2PID="${LXC_MONITOR_PID}"
  LXD_DIR="${LXD_THREE_DIR}" lxc_monitor_start "${TEST_DIR}/node3.log" --type=lifecycle
  monitorNode3PID="${LXC_MONITOR_PID}"

  # Restart instance generating restart lifecycle event.
  LXD_DIR="${LXD_ONE_DIR}" lxc restart -f c1
  LXD_DIR="${LXD_THREE_DIR}" lxc restart -f c2
  sleep 0.1

  # Check events were distributed.
  for i in 1 2 3; do
    cat "${TEST_DIR}/node${i}.log"
    [ "$(grep -wFc "instance-restarted" "${TEST_DIR}/node${i}.log")" = "2" ]
  done

  # Switch into hub mode by activating control-plane mode.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 control-plane
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster role add node2 control-plane
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster role add node3 control-plane
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wFc control-plane)" = "3" ]

  # Check events were distributed.
  for i in 1 2 3; do
    [ "$(grep -wFc "cluster-member-updated" "${TEST_DIR}/node${i}.log")" = "3" ]
  done

  sleep 1 # Wait for notification heartbeat to distribute new roles.
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F "server_event_mode: hub-server"
  LXD_DIR="${LXD_TWO_DIR}" lxc info | grep -F "server_event_mode: hub-server"
  LXD_DIR="${LXD_THREE_DIR}" lxc info | grep -F "server_event_mode: hub-server"
  LXD_DIR="${LXD_FOUR_DIR}" lxc info | grep -F "server_event_mode: hub-client"
  LXD_DIR="${LXD_FIVE_DIR}" lxc info | grep -F "server_event_mode: hub-client"

  # Restart instance generating restart lifecycle event.
  LXD_DIR="${LXD_ONE_DIR}" lxc restart -f c1
  LXD_DIR="${LXD_THREE_DIR}" lxc restart -f c2
  sleep 0.1

  # Check events were distributed.
  for i in 1 2 3; do
    cat "${TEST_DIR}/node${i}.log"
    [ "$(grep -wFc "instance-restarted" "${TEST_DIR}/node${i}.log")" = "4" ]
  done

  # Init container on node3 to check image distribution events work during event-hub mode.
  LXD_DIR="${LXD_THREE_DIR}" lxc init testimage c3 --target=node3

  for i in 1 2 3; do
    [ "$(grep -wFc "instance-created" "${TEST_DIR}/node${i}.log")" = "1" ]
  done

  # Switch into full-mesh mode by removing one control-plane role so there is <3 in the cluster.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node1 control-plane
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -wFc control-plane)" = "2" ]

  sleep 1 # Wait for notification heartbeat to distribute new roles.
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_TWO_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_THREE_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_FOUR_DIR}" lxc info | grep -F "server_event_mode: full-mesh"
  LXD_DIR="${LXD_FIVE_DIR}" lxc info | grep -F "server_event_mode: full-mesh"

  # Check events were distributed.
  for i in 1 2 3; do
    [ "$(grep -wFc "cluster-member-updated" "${TEST_DIR}/node${i}.log")" = "4" ]
  done

  # Restart instance generating restart lifecycle event.
  LXD_DIR="${LXD_ONE_DIR}" lxc restart -f c1
  LXD_DIR="${LXD_THREE_DIR}" lxc restart -f c2
  sleep 0.1

  # Check events were distributed.
  for i in 1 2 3; do
    cat "${TEST_DIR}/node${i}.log"
    [ "$(grep -wFc "instance-restarted" "${TEST_DIR}/node${i}.log")" = "6" ]
  done

  # Switch back into hub mode by reassigning control-plane roles to node3/node4/node5.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster role remove node2 control-plane
  LXD_DIR="${LXD_FOUR_DIR}" lxc cluster role add node4 control-plane
  LXD_DIR="${LXD_FIVE_DIR}" lxc cluster role add node5 control-plane

  # Check events were distributed.
  for i in 1 2 3; do
    [ "$(grep -wFc "cluster-member-updated" "${TEST_DIR}/node${i}.log")" = "7" ]
  done

  sleep 1 # Wait for notification heartbeat to distribute new roles.
  LXD_DIR="${LXD_ONE_DIR}" lxc info | grep -F "server_event_mode: hub-client"
  LXD_DIR="${LXD_TWO_DIR}" lxc info | grep -F "server_event_mode: hub-client"
  LXD_DIR="${LXD_THREE_DIR}" lxc info | grep -F "server_event_mode: hub-server"
  LXD_DIR="${LXD_FOUR_DIR}" lxc info | grep -F "server_event_mode: hub-server"
  LXD_DIR="${LXD_FIVE_DIR}" lxc info | grep -F "server_event_mode: hub-server"

  # Shutdown the hub servers.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.offline_threshold 11
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster ls

  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_FIVE_DIR}" lxd shutdown

  sleep 11
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster ls

  # Confirm that local operations are not blocked by having no event hubs running, but that events are not being
  # distributed.
  LXD_DIR="${LXD_ONE_DIR}" lxc restart -f c1
  sleep 0.1

  [ "$(grep -wFc "instance-restarted" "${TEST_DIR}/node1.log")" = "7" ]
  for i in 2 3; do
    cat "${TEST_DIR}/node${i}.log"
    [ "$(grep -wFc "instance-restarted" "${TEST_DIR}/node${i}.log")" = "6" ]
  done

  # Kill monitors.
  kill_go_proc "${monitorNode1PID}" || true
  kill_go_proc "${monitorNode2PID}" || true
  kill_go_proc "${monitorNode3PID}" || true

  # Cleanup
  # XXX: deleting c1 c2 and c3 at once causes the test to fail with
  # `No active cluster event listener clients` and `Failed heartbeat`
  LXD_DIR="${LXD_ONE_DIR}" lxc delete -f c1
  LXD_DIR="${LXD_TWO_DIR}" lxc delete -f c2
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_FIVE_DIR}"
}

test_clustering_roles() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node.
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Spawn a fourth node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Spawn a fifth node.
  spawn_lxd_and_join_cluster "${cert}" 5 1 "${LXD_ONE_DIR}"

  # With 3 database voters and 1 standby, 4 nodes will be given DB roles, so the remaining 5th node remains unassigned (a "spare").
  # Node5 is intentionally left spare so we can verify it has no database or control-plane roles and test that adding the control-plane role makes it eligible for database roles during rebalance.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.max_voters=3 cluster.max_standby=1 cluster.offline_threshold=11

  sleep 12 # Wait a bit for cluster to stabilize.

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster ls

  # Get cluster list once and reuse it for all queries.
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)
  echo "$cluster_list"

  # Find a member without database-voter role (to test adding it).
  non_voter_member="$(jq --exit-status --raw-output '[.[] | select(any(.roles[]; contains("database-voter")) | not) | .server_name] | first' <<< "${cluster_list}")"
  echo "Found non-voter member: ${non_voter_member}"

  # Find a member without database-standby role (to test adding it).
  non_standby_member="$(jq --exit-status --raw-output '[.[] | select(any(.roles[]; contains("database-standby")) | not) | .server_name] | first' <<< "${cluster_list}")"
  echo "Found non-standby member: ${non_standby_member}"

  # Find a member without database-leader role (to test adding it).
  non_leader_member="$(jq --exit-status --raw-output '[.[] | select(any(.roles[]; contains("database-leader")) | not) | .server_name] | first' <<< "${cluster_list}")"
  echo "Found non-leader member: ${non_leader_member}"

  sub_test "Role validation"
  # Reject automatic roles
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add "${non_voter_member}" database-voter 2>&1)" = 'Error: The automatically assigned "database-voter" role cannot be added manually' ]

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add "${non_standby_member}" database-standby 2>&1)" = 'Error: The automatically assigned "database-standby" role cannot be added manually' ]

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add "${non_leader_member}" database-leader 2>&1)" = 'Error: The automatically assigned "database-leader" role cannot be added manually' ]

  # Reject invalid role name
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 invalid-role 2>&1)" = 'Error: Invalid cluster role "invalid-role"' ]

  # Reject typo in role name
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 control-planee 2>&1)" = 'Error: Invalid cluster role "control-planee"' ]

  # Reject duplicate roles in request
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 control-plane,control-plane 2>&1)" = 'Error: Duplicate role "control-plane" in request' ]

  # Accept valid custom role addition
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 control-plane
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- control-plane"

  # Accept adding multiple custom roles
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 ovn-chassis
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- control-plane"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- ovn-chassis"

  # Reject adding role member already has
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 control-plane 2>&1)" = 'Error: Member "node1" already has role "control-plane"' ]

  # Accept removing custom role
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node1 control-plane
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- control-plane" || false
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1 | grep -xF -- "- ovn-chassis"

  # Reject removing role member does not have
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node1 control-plane 2>&1)" = 'Error: Member "node1" does not have role "control-plane"' ]

  sub_test "Control plane mode behavior"
  # Test safe incremental assignment: add control-plane to 2 members (below minimum for control plane mode)
  # Control plane mode remains inactive until 3 members have the control-plane role
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node1 control-plane
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node2 control-plane
  sleep 12 # Wait for heartbeat
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)

  # Control plane mode is inactive (2 < 3), so all members are still eligible for database roles
  # Verify node4 or node5 (spares without control-plane) can still have database roles
  jq --exit-status '[.[] | select(.server_name == "node4" or .server_name == "node5") | select(any(.roles[]; test("database-(leader|voter|standby)")))] | length > 0' <<< "${cluster_list}"

  # Activate control plane mode by assigning control-plane role to 3 members
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node3 control-plane
  sleep 12 # Wait for heartbeat cycle to detect control plane mode becoming active and demote non-control-plane members
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)

  # Verify control-plane displayed alongside database roles
  node1_show=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node1)
  grep -xF -- "- control-plane" <<< "${node1_show}"
  grep -E -- "- database-(leader|voter|standby)" <<< "${node1_show}"

  # node4 and node5 should now be spares (no database roles) since control plane mode is active
  # Verify node4 and node5 demoted to spares after control plane mode activated
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node4 | grep -E -- "- database-(leader|voter|standby)" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node5 | grep -E -- "- database-(leader|voter|standby)" || false

  # Test adding control-plane role to spare makes it eligible for database roles
  # Current: 3 control-plane members, max_voters=3, max_standby=1
  # Control plane mode active, only control-plane members eligible
  # We have 3 voters and room for 1 standby
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add node5 control-plane
  sleep 12 # Wait for heartbeat to promote node5 to standby
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node5 | grep -xF -- "- control-plane"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node5 | grep -E -- "- database-(leader|voter|standby)"
  echo "node5 promoted to database role after gaining control-plane"

  # Test removing control-plane role demotes member back to spare
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node5 control-plane
  sleep 12 # Wait for heartbeat to demote node5
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)

  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node5 | grep -xF -- "- control-plane" || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node5 | grep -E -- "- database-(leader|voter|standby)" || false
  echo "node5 demoted to spare after losing control-plane"

  # Test control plane mode becoming inactive when dropping below minimum members
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node3 control-plane
  sleep 12 # Wait for heartbeat to deactivate control plane mode (2 < 3)
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)

  jq --exit-status '[.[] | select(any(.roles[]; . == "control-plane"))] | length == 2' <<< "${cluster_list}"

  # Control plane mode is now inactive (2 < 3), so all members are eligible again
  # Verify at least one of the former spares (node4 or node5) gets promoted
  sleep 12 # Wait for promotion
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)
  jq --exit-status '[.[] | select(.server_name == "node4" or .server_name == "node5") | select(any(.roles[]; test("database-(leader|voter|standby)")))] | length > 0' <<< "${cluster_list}"

  # Verify we still have 3 database voters
  jq --exit-status '[.[] | select(any(.roles[]; contains("database-voter") or contains("database-leader")))] | length == 3' <<< "${cluster_list}"

  # Test voter replacement when activating control plane mode
  # Deactivate control plane mode
  # Remove remaining control-plane roles to fully deactivate mode
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node1 control-plane
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role remove node2 control-plane
  sleep 12

  # Ensure we have two spares available.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.max_standby=0
  sleep 12

  # Identify current leader, a non-leader voter that will keep the control-plane role,
  # and two spares that will be promoted into the control plane.
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)
  leader="$(jq --raw-output --exit-status '[.[] | select(any(.roles[]; . == "database-leader"))] | .[0].server_name' <<< "${cluster_list}")"
  control_plane_voter="$(jq --raw-output --exit-status --arg leader "${leader}" '[.[] | select(.server_name != $leader) | select(any(.roles[]; . == "database-voter"))] | .[0].server_name' <<< "${cluster_list}")"
  spare1="$(jq --raw-output --exit-status '[.[] | select(any(.roles[]; contains("database")) | not)] | .[0].server_name' <<< "${cluster_list}")"
  spare2="$(jq --raw-output --exit-status '[.[] | select(any(.roles[]; contains("database")) | not)] | .[1].server_name' <<< "${cluster_list}")"

  echo "Current leader: ${leader} (will remain non-control-plane during activation)"
  echo "Current control-plane voter: ${control_plane_voter}"
  echo "Current spares: ${spare1}, ${spare2}"
  # Verify we found the intended transition members.
  [ -n "${leader}" ] && [ -n "${control_plane_voter}" ] && [ -n "${spare1}" ] && [ -n "${spare2}" ]

  # Assign control-plane to 2 spares + 1 non-leader voter to activate control plane mode.
  # The current database leader is intentionally left without control-plane so rebalance
  # must transfer leadership before it can demote the old leader out of Raft.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add "${spare1}" control-plane
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add "${spare2}" control-plane
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster role add "${control_plane_voter}" control-plane
  sleep 12

  # Verify voter count during transition
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)
  jq --exit-status '[.[] | select(any(.roles[]; contains("database-voter") or contains("database-leader")))] | length > 0' <<< "${cluster_list}"

  sleep 24

  # Verify all voters now have control-plane role
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster list
  cluster_list=$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list -f json)
  jq --exit-status '[.[] | select(any(.roles[]; contains("database-voter") or contains("database-leader"))) | select(any(.roles[]; . == "control-plane") | not)] | length == 0' <<< "${cluster_list}"

  # Verify leadership transferred away from the original non-control-plane leader
  current_leader="$(jq --raw-output --exit-status '[.[] | select(any(.roles[]; . == "database-leader"))] | .[0].server_name' <<< "${cluster_list}")"
  [ "${current_leader}" != "${leader}" ]

  # Verify the original leader is no longer part of the database roles
  jq --exit-status --arg leader "${leader}" '[.[] | select(.server_name == $leader) | select(any(.roles[]; test("database-(leader|voter|standby)")))] | length == 0' <<< "${cluster_list}"

  # Verify non-control-plane members have no database roles
  jq --exit-status '[.[] | select(any(.roles[]; . == "control-plane") | not) | select(any(.roles[]; test("database-(leader|voter|standby)")))] | length == 0' <<< "${cluster_list}"

  # Cleanup
  LXD_DIR="${LXD_FIVE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_FIVE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_uuid() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # spawn an instance on the first LXD node
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 --target=node1
  # get its volatile.uuid
  uuid_before_move=$(LXD_DIR="${LXD_ONE_DIR}" lxc config get c1 volatile.uuid)
  # move the instance to the second LXD node
  LXD_DIR="${LXD_ONE_DIR}" lxc move c1 --target=node2
  # get the volatile.uuid of the moved instance on the second node
  uuid_after_move=$(LXD_DIR="${LXD_TWO_DIR}" lxc config get c1 volatile.uuid)

  # check that the uuid have not changed, else return an error
  if [ "${uuid_before_move}" != "${uuid_after_move}" ]; then
    echo "UUID changed after move"
    false
  fi

  # cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_trust_add() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Check using token that is expired

  # Set token expiry to 1 seconds
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.remote_token_expiry 1S

  # Get a certificate add token from LXD_ONE. The operation will run on LXD_ONE locally.
  lxd_one_token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"
  sleep 1.1

  # Expect one running token operation.
  operation_uuid="$(LXD_DIR="${LXD_ONE_DIR}" lxc operation list --format csv | grep -F "TOKEN,Certificate add token,RUNNING" | cut -d, -f1 )"
  LXD_DIR="${LXD_TWO_DIR}" lxc operation list --format csv | grep -F "${operation_uuid},TOKEN,Certificate add token,RUNNING"
  is_uuid_v7 "${operation_uuid}"

  # Get the address of LXD_TWO.
  lxd_two_address="https://$(LXD_DIR="${LXD_TWO_DIR}" lxc config get core.https_address)"

  # Test adding the remote using the address of LXD_TWO with the token operation running on LXD_ONE.
  # LXD_TWO does not have the operation running locally, so it should find the UUID of the operation in the database
  # and query LXD_ONE for it. LXD_TWO should cancel the operation by sending a DELETE /1.0/operations/{uuid} to LXD_ONE
  # and needs to parse the metadata of the operation into the correct type to complete the trust process.
  # The expiry time should be parsed and found to be expired so the add action should fail.
  ! lxc remote add lxd_two "${lxd_two_address}" --token "${lxd_one_token}" || false

  # Expect the operation to be cancelled.
  LXD_DIR="${LXD_ONE_DIR}" lxc operation list --format csv | grep -F "${operation_uuid},TOKEN,Certificate add token,CANCELLED"
  LXD_DIR="${LXD_TWO_DIR}" lxc operation list --format csv | grep -F "${operation_uuid},TOKEN,Certificate add token,CANCELLED"

  # Set token expiry to 1 hour
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.remote_token_expiry 1H

  # Check using token that isn't expired

  # Get a certificate add token from LXD_ONE. The operation will run on LXD_ONE locally.
  lxd_one_token="$(LXD_DIR="${LXD_ONE_DIR}" lxc config trust add --name foo --quiet)"

  # Expect one running token operation.
  operation_uuid="$(LXD_DIR="${LXD_ONE_DIR}" lxc operation list --format csv | grep -F "TOKEN,Certificate add token,RUNNING" | cut -d, -f1 )"
  LXD_DIR="${LXD_TWO_DIR}" lxc operation list --format csv | grep -F "${operation_uuid},TOKEN,Certificate add token,RUNNING"
  is_uuid_v7 "${operation_uuid}"

  # Test adding the remote using the address of LXD_TWO with the token operation running on LXD_ONE.
  # LXD_TWO does not have the operation running locally, so it should find the UUID of the operation in the database
  # and query LXD_ONE for it. LXD_TWO should cancel the operation by sending a DELETE /1.0/operations/{uuid} to LXD_ONE
  # and needs to parse the metadata of the operation into the correct type to complete the trust process.
  lxc remote add lxd_two "${lxd_two_address}" --token "${lxd_one_token}"

  # Expect the operation to be cancelled.
  LXD_DIR="${LXD_ONE_DIR}" lxc operation list --format csv | grep -F "${operation_uuid},TOKEN,Certificate add token,CANCELLED"
  LXD_DIR="${LXD_TWO_DIR}" lxc operation list --format csv | grep -F "${operation_uuid},TOKEN,Certificate add token,CANCELLED"

  # Clean up
  lxc remote rm lxd_two

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_projects_force_delete() {
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  echo "Capture baseline state before creating project."
  VOLUMES_BEFORE="$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list -f csv --all-projects)"
  ACLS_BEFORE="$(LXD_DIR="${LXD_ONE_DIR}" lxc network acl list -f csv --all-projects)"
  ZONES_BEFORE="$(LXD_DIR="${LXD_ONE_DIR}" lxc network zone list -f csv --all-projects)"
  PROFILES_BEFORE="$(LXD_DIR="${LXD_ONE_DIR}" lxc profile list -f csv --all-projects)"
  IMAGES_BEFORE="$(LXD_DIR="${LXD_ONE_DIR}" lxc image list -f csv --all-projects)"
  INSTANCES_BEFORE="$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv --all-projects)"

  echo "Create project with all features enabled."
  LXD_DIR="${LXD_ONE_DIR}" lxc project create foo -c features.networks=true -c features.networks.zones=true -c features.images=true -c features.profiles=true -c features.storage.volumes=true -c features.storage.buckets=true

  echo "Create storage volume in project on node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir --target node2
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create pool1 dir
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 custom/vol1 --project foo --target node1

  echo "Create network ACL in project."
  LXD_DIR="${LXD_ONE_DIR}" lxc network acl create acl1 --project foo

  echo "Create network zone in project."
  LXD_DIR="${LXD_ONE_DIR}" lxc network zone create zone1 --project foo

  echo "Create profile in project."
  LXD_DIR="${LXD_ONE_DIR}" lxc profile create profile1 --project foo

  echo "Add image to project."
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage foo

  echo "Create instance in project on node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 --project foo --target node1 -s pool1

  echo "Create another instance on node2."
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 --project foo --target node2 -s pool1

  echo "Create storage volume on node2."
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create pool1 custom/vol2 --project foo --target node2

  echo "Check entities exist on both nodes."
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c n --all-projects | grep -c "c[12]")" = 2 ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list -f csv -c n --all-projects | grep -c "vol[12]")" = 2 ]

  echo "Check that regular delete fails on non-empty project."
  ! LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo || false

  echo "Check forced project deletion from node1."
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo --force

  echo "Check project is deleted from both nodes."
  ! LXD_DIR="${LXD_ONE_DIR}" lxc project show foo || false
  ! LXD_DIR="${LXD_TWO_DIR}" lxc project show foo || false

  echo "Verify all entities were cleaned up by comparing before/after state."
  VOLUMES_AFTER="$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume list -f csv --all-projects)"
  ACLS_AFTER="$(LXD_DIR="${LXD_ONE_DIR}" lxc network acl list -f csv --all-projects)"
  ZONES_AFTER="$(LXD_DIR="${LXD_ONE_DIR}" lxc network zone list -f csv --all-projects)"
  PROFILES_AFTER="$(LXD_DIR="${LXD_ONE_DIR}" lxc profile list -f csv --all-projects)"
  IMAGES_AFTER="$(LXD_DIR="${LXD_ONE_DIR}" lxc image list -f csv --all-projects)"
  INSTANCES_AFTER="$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv --all-projects)"

  [ "${VOLUMES_BEFORE}" = "${VOLUMES_AFTER}" ]
  [ "${ACLS_BEFORE}" = "${ACLS_AFTER}" ]
  [ "${ZONES_BEFORE}" = "${ZONES_AFTER}" ]
  [ "${PROFILES_BEFORE}" = "${PROFILES_AFTER}" ]
  [ "${IMAGES_BEFORE}" = "${IMAGES_AFTER}" ]
  [ "${INSTANCES_BEFORE}" = "${INSTANCES_AFTER}" ]

  echo "Verify same state from node2."
  VOLUMES_AFTER_NODE2="$(LXD_DIR="${LXD_TWO_DIR}" lxc storage volume list -f csv --all-projects)"
  INSTANCES_AFTER_NODE2="$(LXD_DIR="${LXD_TWO_DIR}" lxc list -f csv --all-projects)"
  [ "${VOLUMES_BEFORE}" = "${VOLUMES_AFTER_NODE2}" ]
  [ "${INSTANCES_BEFORE}" = "${INSTANCES_AFTER_NODE2}" ]

  # Clean up cluster
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}

test_clustering_placement_groups() {
  echo "Create cluster with 5 members."
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Spawn a fourth node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  # Spawn a fifth node.
  spawn_lxd_and_join_cluster "${cert}" 5 1 "${LXD_ONE_DIR}"

  echo "==> Test spread/strict: initial placement"
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-spread-strict policy=spread rigor=strict

  echo "Create first instance (any node)"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 -c placement.group=pg-spread-strict
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c1)" = "STOPPED" ]

  echo "Verify placement group reports the instance in used_by"
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/placement-groups/pg-spread-strict" | jq --exit-status '.used_by | .[] == "/1.0/instances/c1"'
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/placement-groups/pg-spread-strict?recursion=1" | jq --exit-status '.used_by | .[] == "/1.0/instances/c1"'

  echo "==> Test spread/strict: second instance should be on different node"
  node1=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c1 -f csv -c L)
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 -c placement.group=pg-spread-strict
  node2=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c2 -f csv -c L)
  [ "${node1}" != "${node2}" ]

  echo "Verify placement group used_by contains both instances"
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/placement-groups/pg-spread-strict" | jq --exit-status '.used_by | contains(["/1.0/instances/c1", "/1.0/instances/c2"])'
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/placement-groups/pg-spread-strict?recursion=1" | jq --exit-status '.used_by | contains(["/1.0/instances/c1", "/1.0/instances/c2"])'

  echo "==> Test spread/strict: add instances to all 5 nodes"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c3 -c placement.group=pg-spread-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c4 -c placement.group=pg-spread-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c5 -c placement.group=pg-spread-strict

  echo "Verify all 5 instances are on different nodes"
  nodes=$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c nL | grep "^c[1-5]," | cut -d, -f2 | sort | uniq | wc -l)
  [ "${nodes}" = "5" ]

  echo "==> Test spread/strict: instance creation should fail with all members occupied"
  ! LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c6 -c placement.group=pg-spread-strict || false

  # Clean up for next test
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 c4 c5

  echo "==> Test spread/permissive: initial placement"
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-spread-permissive policy=spread rigor=permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 -c placement.group=pg-spread-permissive
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c1)" = "STOPPED" ]

  echo "==> Test spread/permissive: prefer nodes with minimum instances"

  echo "Create uneven distribution: 2 instances on node1, 2 on node2, 1 on node3"

  echo "Create instance on first node"
  node1=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c1 -f csv -c L)
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 -c placement.group=pg-spread-permissive --target "${node1}"

  echo "Create pair of instances on second node"
  for node in node1 node2 node3 node4 node5; do
    if [ "${node}" != "${node1}" ]; then
      node2="${node}"
      break
    fi
  done
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c3 -c placement.group=pg-spread-permissive --target "${node2}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c4 -c placement.group=pg-spread-permissive --target "${node2}"

  echo "Create instance on third node"
  for node in node1 node2 node3 node4 node5; do
    if [ "${node}" != "${node1}" ] && [ "${node}" != "${node2}" ]; then
      node3="${node}"
      break
    fi
  done
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c5 -c placement.group=pg-spread-permissive --target "${node3}"

  echo "Verify next instance goes to a node with 0 instances (node4 or node5)"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c6 -c placement.group=pg-spread-permissive
  node6=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c6 -f csv -c L)
  [ "${node6}" != "${node1}" ] && [ "${node6}" != "${node2}" ] && [ "${node6}" != "${node3}" ]

  # Clean up
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 c4 c5 c6

  echo "==> Test compact/strict: initial placement using node2 as target member"
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-compact-strict policy=compact rigor=strict
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 -c placement.group=pg-compact-strict --target node2
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c1)" = "STOPPED" ]

  echo "==> Test compact/strict: second instance on same node"
  node1=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c1 -f csv -c L)
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 -c placement.group=pg-compact-strict
  node2=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c2 -f csv -c L)
  [ "${node1}" = "node2" ] && [ "${node2}" = "node2" ]

  echo "==> Test compact/strict: picks member with most instances"
  echo "Manually place an instance on node3 to create split placement"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c3 -c placement.group=pg-compact-strict --target node3
  node3=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c3 -f csv -c L)
  [ "${node3}" = "node3" ]

  echo "New instance should go to node2 (2 instances) not node3 (1 instance)"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c4 -c placement.group=pg-compact-strict
  node4=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c4 -f csv -c L)
  [ "${node4}" = "node2" ]

  # Clean up
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 c4

  echo "==> Test compact/permissive: initial placement"
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-compact-permissive policy=compact rigor=permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 -c placement.group=pg-compact-permissive
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c s c1)" = "STOPPED" ]

  echo "==> Test compact/permissive: prefer same node"
  node1=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c1 -f csv -c L)
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 -c placement.group=pg-compact-permissive
  node2=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c2 -f csv -c L)
  [ "${node1}" = "${node2}" ]

  echo "==> Test compact/permissive: picks member with most instances"
  echo "Manually place an instance on different node to create split placement"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c3 -c placement.group=pg-compact-permissive --target node3
  node3=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c3 -f csv -c L)
  [ "${node3}" = "node3" ]

  echo "New instance should prefer node with most instances (node1/2) over node3"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c4 -c placement.group=pg-compact-permissive
  node4=$(LXD_DIR="${LXD_ONE_DIR}" lxc list c4 -f csv -c L)
  [ "${node4}" = "${node1}" ]

  # Clean up
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 c4

  echo "==> Test placement groups are project-specific"
  LXD_DIR="${LXD_ONE_DIR}" lxc project create test-project -c features.images=false -c features.profiles=false
  LXD_DIR="${LXD_ONE_DIR}" lxc project switch test-project

  # Same name in different project should work
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-spread-strict policy=spread rigor=strict
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group list | grep pg-spread-strict

  # Check used_by
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 -c placement.group=pg-spread-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/placement-groups/pg-spread-strict?project=test-project" | jq --exit-status '.used_by | .[] == "/1.0/instances/c1?project=test-project"'

  # Switch back to default
  LXD_DIR="${LXD_ONE_DIR}" lxc project switch default

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc placement-group list -f csv | wc -l)" = "4" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc placement-group list --project test-project -f csv | wc -l)" = "1" ]

  # Clean up
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete test-project --force

  echo "==> Test placement group validation: required fields"
  # Cannot create without policy
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid rigor=strict || false
  # Cannot create without rigor
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid policy=spread || false
  # Cannot create without both
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid || false

  echo "==> Test placement group validation: invalid values"
  # Invalid policy value
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid policy=invalid rigor=strict || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid policy=distribute rigor=strict || false
  # Invalid rigor value
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid policy=spread rigor=invalid || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid policy=spread rigor=hard || false
  # Create valid placement group for set validation tests
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-invalid-test policy=spread rigor=strict
  # Cannot set invalid policy
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group set pg-invalid-test policy invalid || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group set pg-invalid-test policy distribute || false
  # Cannot set invalid rigor
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group set pg-invalid-test rigor invalid || false
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group set pg-invalid-test rigor hard || false
  # Verify original values unchanged after failed sets
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc placement-group get pg-invalid-test policy)" = "spread" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc placement-group get pg-invalid-test rigor)" = "strict" ]
  # Clean up
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-invalid-test

  echo "==> Test placement group rename"
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group create pg-old policy=spread rigor=strict
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group rename pg-old pg-new
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group list | grep pg-new
  ! LXD_DIR="${LXD_ONE_DIR}" lxc placement-group list | grep pg-old || false

  # Clean up
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-new
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-spread-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-spread-permissive
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-compact-strict
  LXD_DIR="${LXD_ONE_DIR}" lxc placement-group delete pg-compact-permissive
  LXD_DIR="${LXD_FIVE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_FIVE_DIR}"
}

test_clustering_force_removal() {
  echo "Create cluster with 3 members."
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node.
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  # Spawn an instance on the third node.
  LXD_DIR="${LXD_THREE_DIR}" ensure_import_testimage
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage foo --target node3

  # Spawn another instance on another node using the same name.
  # This allows checking that the force removal doesn't accidentally clean too much.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create foo
  LXD_DIR="${LXD_TWO_DIR}" ensure_import_testimage foo
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage foo --storage data --target node2 --project foo

  # Create custom volumes in both projects with the same name.
  # This allows checking that the force removal doesn't accidentally clean too much.
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create data foo
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create data foo --project foo

  # Check the instances and volumes exist.
  LXD_DIR="${LXD_ONE_DIR}" lxc config show foo
  LXD_DIR="${LXD_ONE_DIR}" lxc config show foo --project foo
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show data foo
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show data foo --project foo

  # Check there are entries in the DB
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT COUNT(*) FROM instances WHERE name = "foo"')" = 2 ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT COUNT(*) FROM storage_volumes WHERE name = "foo"')" = 4 ]

  # Open event and SFTP streams before the third member is removed (GHSA-q3xj-r9qq-p638).
  gen_cert_and_key stream-client
  # shellcheck disable=SC2153
  local client_crt="${LXD_CONF}/stream-client.crt"
  local client_key="${LXD_CONF}/stream-client.key"
  LXD_DIR="${LXD_ONE_DIR}" lxc config trust add "${client_crt}"

  local ws_headers=("Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==")

  # An SFTP session that the third member forwards to the instance on the second member.
  tls_stream_open 100.64.1.103:8443 "${client_crt}" "${client_key}" "/1.0/instances/foo/sftp?project=foo" sftp
  local forwarded_sftp_pid="${TLS_STREAM_PID}"

  # An event stream that the third member opens on the first member on behalf of a Unix socket caller.
  tls_stream_open 100.64.1.101:8443 "${LXD_THREE_DIR}/server.crt" "${LXD_THREE_DIR}/server.key" /1.0/events websocket "${ws_headers[@]}" "X-LXD-forwarded-address: 100.64.1.103:8443" "X-LXD-forwarded-protocol: unix" "X-LXD-forwarded-username: root"
  local forwarded_events_pid="${TLS_STREAM_PID}"

  # An SFTP session that the first member forwards to the instance on the second member.
  tls_stream_open 100.64.1.101:8443 "${client_crt}" "${client_key}" "/1.0/instances/foo/sftp?project=foo" sftp
  local client_sftp_pid="${TLS_STREAM_PID}"

  # Force remove the third node.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node3 --force --yes

  sub_test "Verify streams authenticated with the certificate of a removed member are closed"
  # The first member refreshes its trust store when it removes the member, the second member on its next heartbeat.
  tls_stream_wait_closed "${forwarded_events_pid}"
  tls_stream_wait_closed "${forwarded_sftp_pid}" 60
  kill -0 "${client_sftp_pid}"

  sub_test "Verify streams of a TLS client are closed when its certificate is removed from the trust store"
  tls_stream_open 100.64.1.101:8443 "${client_crt}" "${client_key}" /1.0/events websocket "${ws_headers[@]}"
  local client_events_pid="${TLS_STREAM_PID}"

  LXD_DIR="${LXD_ONE_DIR}" lxc config trust remove "$(cert_fingerprint "${client_crt}")"
  tls_stream_wait_closed "${client_events_pid}"
  tls_stream_wait_closed "${client_sftp_pid}"

  # Check the instance on the removed node is gone.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config show foo || false

  # Check the other instance and volumes still exist.
  LXD_DIR="${LXD_ONE_DIR}" lxc config show foo --project foo
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show data foo
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show data foo --project foo

  # Check there are no traces of the removed instance left in the DB.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT COUNT(*) FROM instances WHERE name = "foo"')" = 1 ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv 'SELECT COUNT(*) FROM storage_volumes WHERE name = "foo"')" = 3 ]

  # Clean up.
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete data foo
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete foo --force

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

test_clustering_recovery() {
  # The random storage backend is not supported in clustering tests,
  # since we need to have the same storage driver on all nodes, so use the driver chosen for the standalone pool.
  local poolDriver
  poolDriver="$(storage_backend "$LXD_INITIAL_DIR")"

  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node.
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Spawn a third node using a custom loop device outside of LXD's directory.
  configure_loop_device loop_file_1 loop_device_1 128M  # 128M to accommodate for btrfs
  # shellcheck disable=SC2154
  source="${loop_device_1}"
  if [ "${poolDriver}" = "dir" ]; then
    # The dir driver is special as it requires the source to be a directory.
    mkfs.ext4 -E assume_storage_prezeroed=1 -m0 "${source}"
    mkdir -p "${TEST_DIR}/pools/data"
    mount "${source}" "${TEST_DIR}/pools/data"
    source="${TEST_DIR}/pools/data"
  fi
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}" 8443 "${source}"

  # Create an instance and custom volume on the third node's data pool.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1 -s data --target node3
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create data vol1 --target node3 size=32MiB

  # Kill the third cluster member.
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  kill_lxd "${LXD_THREE_DIR}"
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster remove node3 --force --yes

  # Check that both the instance and custom volume are gone.
  # When using Ceph RBD the volume is still present as it is not bound to any cluster member.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc config show c1 || false
  if [ "${poolDriver}" != "ceph" ]; then
    ! LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show data vol1 || false
  fi

  # Recreate the third cluster member.
  if [ "${poolDriver}" = "zfs" ]; then
    # Use the name of the existing ZFS zpool as source.
    source="lxdtest-$(basename "${TEST_DIR}")-${ns3}"
  fi
  # Recreate the original directory of the third cluster member.
  # We reuse the name (path) to ensure the same name of the underlying storage artifacts.
  LXD_DIR_KEEP="${LXD_THREE_DIR}" LXD_NETNS_KEEP="${ns3}" spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}" 8443 "${source}" true

  # Recover instance and custom volume from the third node's data pool.
  # We also require recovery for remote drivers as the DB entries got purged when force removing the cluster member.
  LXD_DIR="${LXD_THREE_DIR}" lxd recover <<EOF
yes
yes
EOF

  # Confirm that both the instance and custom volume were recovered.
  LXD_DIR="${LXD_ONE_DIR}" lxc config show c1
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume show data vol1

  # Cleanup.
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete data vol1

  # Ensure cleanup of the cluster's data pool to not leave any traces behind when we are using a different driver besides dir.
  printf 'config: {}\ndevices: {}' | LXD_DIR="${LXD_ONE_DIR}" lxc profile edit default
  LXD_DIR="${LXD_TWO_DIR}" lxc storage delete data

  if [ "${poolDriver}" = "dir" ]; then
    umount "${TEST_DIR}/pools/data"
    rm -rf "${TEST_DIR}/pools/data"
  fi
  sed -i "\\|^${loop_device_1}|d" "${TEST_DIR}/loops"
  losetup -d "${loop_device_1}"
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
}

test_clustering_project_limits() {
  # A single-node cluster is sufficient: the bug path fires whenever
  # s.ServerClustered is true and no explicit target is given.
  spawn_lxd_and_bootstrap_cluster

  sub_test "Verify limits.instances is enforced in a cluster (no target specified)"

  # Set limits.instances=0 so any creation attempt is immediately rejected.
  LXD_DIR="${LXD_ONE_DIR}" lxc project set default limits.instances 0

  # Creating an instance without a target must fail.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" CLIENT_DEBUG="" SHELL_TRACING="" lxc init --empty c1 2>&1 1>/dev/null)" = 'Error: Reached maximum number of instances in project "default"' ]

  # Verify no instances were created.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c n || echo fail)" = "" ]

  sub_test "Verify limits.instances is enforced in a cluster (explicit target specified)"

  # Creating an instance targeting a specific member must also fail.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" CLIENT_DEBUG="" SHELL_TRACING="" lxc init --empty c1 --target node1 2>&1 1>/dev/null)" = 'Error: Reached maximum number of instances in project "default"' ]

  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c n || echo fail)" = "" ]

  sub_test "Verify instance creation succeeds after raising the limit"

  LXD_DIR="${LXD_ONE_DIR}" lxc project set default limits.instances 1
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c1
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list -f csv -c n)" = "c1" ]

  # Lowering the limit below current usage must be denied.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" CLIENT_DEBUG="" SHELL_TRACING="" lxc project set default limits.instances 0 2>&1)" = 'Error: Cannot change "limits.instances" in project "default": "limits.instances" is too low: current instance count (1) would exceed the new limit (0)' ]

  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_link_auth() {
  # Create two standalone clustered LXD daemons to simulate two separate clusters.
  # We keep this test intentionally simple (single member per side) because it is
  # focused on basic cluster-link authentication and trust state transitions.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" false

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" false

  # Get the address of LXD_ONE.
  LXD_ONE_ADDR="$(LXD_DIR="${LXD_ONE_DIR}" lxc config get core.https_address)"

  # Enable clustering on LXD_ONE.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list | grep -cwF 'node1')" = 1 ]

  sub_test "Check client tokens retain the core HTTPS address"

  LXD_ONE_CORE_ADDR="127.0.0.1:$(local_tcp_port)"
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.https_address "${LXD_ONE_CORE_ADDR}"
  LXD_DIR="${LXD_ONE_DIR}" lxc auth identity create tls/link-address-client --quiet | base64 -d | jq --exit-status --arg address "${LXD_ONE_CORE_ADDR}" '.addresses == [$address]'
  LXD_DIR="${LXD_ONE_DIR}" lxc auth identity delete tls/link-address-client

  sub_test "Check cluster link tokens work without a core HTTPS listener"

  LXD_DIR="${LXD_ONE_DIR}" lxc config unset core.https_address
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create cluster-only --quiet | base64 -d | jq --exit-status --arg address "${LXD_ONE_ADDR}" '.addresses == [$address]'
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete cluster-only

  # Keep the member address explicit while exposing the core API on all IPv4 interfaces.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.https_address "0.0.0.0:${LXD_ONE_ADDR##*:}"

  sub_test "Check local cluster link deletion with pending identity"

  # Create pending cluster link on LXD_ONE
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --quiet

  # Check that it is not possible to create a cluster link with the same name as a pre-existing cluster link.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --quiet || false

  # Check pending cluster link identity is present on LXD_ONE
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -cF 'Cluster link certificate (pending)')" = 1 ]

  # Delete pending cluster link on LXD_ONE
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete foo

  # Check pending cluster link identity is removed
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -cF 'Cluster link certificate (pending)')" = 0 ]

  sub_test "Check cluster link trust establishment"

  # Get a cluster link trust token from LXD_ONE.
  # Create pending cluster link on LXD_ONE
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet)"

  sub_test "Check cluster link token advertises only the cluster address"
  echo "${LXD_ONE_TRUST_TOKEN}" | base64 -d | jq --exit-status --arg address "${LXD_ONE_ADDR}" '.addresses == [$address]'

  # Check that the cluster link identity on LXD_ONE is pending
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -cF 'Cluster link certificate (pending)')" = 1 ]

  sub_test "Check malformed cluster link request returns error"

  malformed_cluster_link_resp="$(curl --silent --unix-socket "${LXD_ONE_DIR}/unix.socket" -H 'Content-Type: application/json' -X POST "lxd/1.0/cluster/links" -d '{"trust_token": "'"${LXD_ONE_TRUST_TOKEN}"'","type":"bidirectional"}')"
  echo "${malformed_cluster_link_resp}" | jq --exit-status '.error_code == 400'
  echo "${malformed_cluster_link_resp}" | jq --exit-status '.error == "Invalid cluster link request: expected one of pending creation (name without trust_token), active creation (name with trust_token), or activation (trust_token with non-empty \"volatile.addresses\")"'

  # Get the address of LXD_TWO.
  LXD_TWO_ADDR="$(LXD_DIR="${LXD_TWO_DIR}" lxc config get core.https_address)"

  sub_test "Check standalone cluster link tokens use the core HTTPS address"

  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create standalone-address --quiet | base64 -d | jq --exit-status --arg address "${LXD_TWO_ADDR}" '.addresses == [$address]'
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link delete standalone-address

  # Enable clustering on LXD_TWO.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list | grep -cwF 'node2')" = 1 ]

  # Keep the member address explicit while exposing the core API on all IPv4 interfaces.
  LXD_DIR="${LXD_TWO_DIR}" lxc config set core.https_address "0.0.0.0:${LXD_TWO_ADDR##*:}"

  sub_test "Check failed cluster link activation rolls back local trust state"

  BROKEN_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create broken_link --quiet | base64 -d | jq --exit-status '.secret |= . + "-broken"' | base64 --wrap=0)"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create broken_link --token "${BROKEN_TRUST_TOKEN}" 2>&1)" = "Error: Failed activating cluster link \"broken_link\" after trying 1 address(es): Remote cluster address \"${LXD_ONE_ADDR}\": Failed during search for pending identity: Failed finding a matching pending identity: No pending identities found with given secret" ]

  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster link list --format csv | grep -cF 'broken_link')" = 0 ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc auth identity list --format csv | grep -cF 'broken_link')" = 0 ]

  # Check that LXD_TWO does not trust LXD_ONE after the failed activation.
  LXD_CONF="${LXD_ONE_DIR}" CERTNAME="cluster" CACERT="${LXD_TWO_DIR}/cluster.crt" trusted_curl "https://${LXD_TWO_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  # Delete the pending broken link from LXD_ONE before establishing the real link.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete broken_link

  # Create cluster link on LXD_TWO using the token from LXD_ONE
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}"

  # Check that the cluster link on LXD_TWO contains the address of LXD_ONE
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster link list --format csv | grep -cF "${LXD_ONE_ADDR}")" = 1 ]
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link info lxd_one
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster link show lxd_one | grep -cF 'type: bidirectional')" = 1 ]

  # Check that the cluster link identity on LXD_TWO is active
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc auth identity list --format csv | grep -vF '(pending)' | grep -cF 'Cluster link certificate')" = 1 ]

  # Check that the cluster link identity on LXD_ONE is active
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -cF 'Cluster link certificate')" = 1 ]

  # Check that the cluster link on LXD_ONE contains the address of LXD_TWO
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -cF "${LXD_TWO_ADDR}")" = 1 ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_two
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link show lxd_two | grep -cF 'type: bidirectional')" = 1 ]

  # Check that LXD_TWO trusts LXD_ONE
  LXD_CONF="${LXD_ONE_DIR}" CERTNAME="cluster" CACERT="${LXD_TWO_DIR}/cluster.crt" trusted_curl "https://${LXD_TWO_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'

  # Check that LXD_ONE trusts LXD_TWO
  LXD_CONF="${LXD_TWO_DIR}" CERTNAME="cluster" CACERT="${LXD_ONE_DIR}/cluster.crt" trusted_curl "https://${LXD_ONE_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'

  sub_test "Check cluster link addresses after activation and refresh"

  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/cluster/links/lxd_two | jq --exit-status --arg address "${LXD_TWO_ADDR}" '.config["volatile.addresses"] == $address'
  LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/cluster/links/lxd_one | jq --exit-status --arg address "${LXD_ONE_ADDR}" '.config["volatile.addresses"] == $address'
  LXD_DIR="${LXD_ONE_DIR}" lxc query -X POST --raw --wait /internal/testing/cluster/link/refresh-volatile-addresses
  LXD_DIR="${LXD_TWO_DIR}" lxc query -X POST --raw --wait /internal/testing/cluster/link/refresh-volatile-addresses
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/cluster/links/lxd_two | jq --exit-status --arg address "${LXD_TWO_ADDR}" '.config["volatile.addresses"] == $address'
  LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/cluster/links/lxd_one | jq --exit-status --arg address "${LXD_ONE_ADDR}" '.config["volatile.addresses"] == $address'

  sub_test "Check cluster link config get/set/unset"

  # Set a user config key on the cluster link.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link set lxd_two user.foo=bar

  # Verify the key is readable.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_two user.foo)" = "bar" ]

  # Unset the key and verify it is removed.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link unset lxd_two user.foo
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_two user.foo || echo fail)" = "" ]

  sub_test "Check volatile.* keys cannot be set by users"

  # Attempting to change volatile.addresses via set must fail.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link set lxd_two volatile.addresses=99.99.99.99:8443 2>&1)" = 'Error: Volatile configuration keys cannot be modified' ]

  # Verify volatile.addresses was not changed.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_two volatile.addresses)" != "99.99.99.99:8443" ]

  sub_test "Check cluster link deletion requires server can_edit while core.trust_ca_certificates is enabled"

  # Deleting the cluster link deletes its identity. With core.trust_ca_certificates enabled, a CA-signed certificate
  # that is not in the trust store authenticates as an unrestricted PKI client, so only a client that can edit the
  # server configuration may delete it, even if the remote cluster can delete cluster links (GHSA-q3xj-r9qq-p638).
  lxd_two_fingerprint="$(cert_fingerprint "${LXD_TWO_DIR}/cluster.crt")"
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create link-deleters
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add link-deleters server can_delete_cluster_links
  LXD_DIR="${LXD_ONE_DIR}" lxc auth identity group add "tls/${lxd_two_fingerprint}" link-deleters
  LXD_DIR="${LXD_ONE_DIR}" lxc config set core.trust_ca_certificates true
  LXD_CONF="${LXD_TWO_DIR}" CERTNAME="cluster" CACERT="${LXD_ONE_DIR}/cluster.crt" trusted_curl -X DELETE "https://${LXD_ONE_ADDR}/1.0/cluster/links/lxd_two" | jq --exit-status '.error_code == 403'
  LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -F "${lxd_two_fingerprint}"
  LXD_DIR="${LXD_ONE_DIR}" lxc config unset core.trust_ca_certificates
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group delete link-deleters

  sub_test "Check cluster link deletion and trust removal"

  # Delete cluster link on LXD_ONE
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete lxd_two

  # Check cluster link identity on LXD_ONE is removed
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -cF 'Cluster link certificate')" = 0 ]

  # Check that LXD_ONE no longer trusts LXD_TWO
  LXD_CONF="${LXD_TWO_DIR}" CERTNAME="cluster" CACERT="${LXD_ONE_DIR}/cluster.crt" trusted_curl "https://${LXD_ONE_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  # Check that LXD_TWO still trusts LXD_ONE
  LXD_CONF="${LXD_ONE_DIR}" CERTNAME="cluster" CACERT="${LXD_TWO_DIR}/cluster.crt" trusted_curl "https://${LXD_TWO_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'

  # Delete cluster link on LXD_TWO
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link delete lxd_one

  # Check cluster link identity on LXD_TWO is removed
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc auth identity list --format csv | grep -cF 'Cluster link certificate')" = 0 ]

  # Check that LXD_TWO no longer trusts LXD_ONE
  LXD_CONF="${LXD_ONE_DIR}" CERTNAME="cluster" CACERT="${LXD_TWO_DIR}/cluster.crt" trusted_curl "https://${LXD_TWO_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  # Cleanup
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_link_info() {
  # Create first 2-node cluster (node1,node2).
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Create second 2-node cluster (node3,node4).
  spawn_lxd_and_bootstrap_cluster "dir" "" 3

  cert="$(cert_to_yaml "${LXD_THREE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 4 3 "${LXD_THREE_DIR}"

  sub_test "Establish cluster link and refresh volatile addresses"

  # Create pending link on cluster A and activate it on cluster B.
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_three --quiet)"
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}"

  # Add a new member to cluster A and force a volatile address refresh on cluster B.
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 5 1 "${LXD_ONE_DIR}"
  LXD_DIR="${LXD_THREE_DIR}" lxc query -X POST --raw --wait /internal/testing/cluster/link/refresh-volatile-addresses

  sub_test "Check refreshed link addresses match cluster membership"

  local member_addresses
  member_addresses="$(LXD_DIR="${LXD_ONE_DIR}" lxc query '/1.0/cluster/members?recursion=1' | jq --exit-status '[.[].url | ltrimstr("https://")] | sort')"
  LXD_DIR="${LXD_THREE_DIR}" lxc query /1.0/cluster/links/lxd_one | jq --exit-status --argjson addresses "${member_addresses}" '(.config["volatile.addresses"] | split(",") | sort) == $addresses'

  sub_test "Check cluster link info reports active members"

  # Check link info from both clusters.
  link_info_node3="$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one)"
  echo "${link_info_node3}" | grep -F 'Cluster link members:'
  [ "$(echo "${link_info_node3}" | grep -cF 'ACTIVE')" = 3 ]
  link_info_node1="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_three)"
  echo "${link_info_node1}" | grep -F 'Cluster link members:'
  echo "${link_info_node1}" | grep -F 'ACTIVE'

  # Check link info through non-leader members on both clusters.
  link_info_node4="$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one --target node4)"
  [ "$(echo "${link_info_node4}" | grep -cF 'ACTIVE')" = 3 ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_three --target node2 | grep -F 'ACTIVE'

  sub_test "Check cluster link info reports unreachable members"

  # Take one linked member offline and ensure it is reported as unreachable.
  LXD_DIR="${LXD_FIVE_DIR}" lxd shutdown
  link_info_node3="$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one)"
  link_info_node4="$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one --target node4)"
  [ "$(echo "${link_info_node3}" | grep -cF 'UNREACHABLE')" = 1 ]
  [ "$(echo "${link_info_node4}" | grep -cF 'UNREACHABLE')" = 1 ]

  sub_test "Check cluster link info reports unauthenticated members"

  # Delete link on one side first and verify the remaining side reports it as unauthenticated.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete lxd_three
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one | grep -F 'UNAUTHENTICATED'
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one --target node4 | grep -F 'UNAUTHENTICATED'

  sub_test "Check cluster link info when linked cluster is completely down"

  # Shut down all remaining members of cluster A (node5 already down from previous sub_test).
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  # Cluster link info from cluster B should report all cluster A members as UNREACHABLE.
  link_info_down="$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster link info lxd_one)"
  [ "$(echo "${link_info_down}" | grep -cF 'UNREACHABLE')" = 3 ]

  # Cleanup remaining link.
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster link delete lxd_one

  # Cleanup.
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown

  rm -f "${LXD_FIVE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_FIVE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_replicator_basic() {
  # Create two standalone clustered LXD daemons to simulate two separate clusters.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  # Enable clustering on LXD_ONE.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  # Setup auth group on LXD_ONE.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  # Project edit permissions are required to edit project configuration.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit

  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"

  sub_test "Verify replica.cluster rejects invalid cluster link names"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=invalid-link 2>&1)" = 'Error: Invalid project configuration key "replica.cluster" value: Cluster link "invalid-link" not found' ]

  # Setup auth group on LXD_TWO.
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2

  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit

  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  sub_test "Verify promote and demote are rejected for projects outside a replication topology"

  # A project that takes no part in a replication topology cannot be promoted without --force.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project 2>&1)" = 'Error: Project "replicator-project" has no replicators, create a replicator before promoting to leader mode' ]

  # Demoting without replica.cluster would produce a standby that cannot identify the cluster
  # allowed to push into it, so every subsequent replicator run would be rejected.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project 2>&1)" = 'Error: Project "replicator-project" must have replica.cluster config set before demoting to standby mode' ]

  sub_test "Verify promote fails before target is in standby mode"

  # Both sides set replica.cluster so the replication direction can be reversed during a failover.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two

  # Create replicator on LXD_ONE first (defines target cluster).
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_two --project replicator-project

  # Attempt to promote should fail because target is not in standby mode.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project 2>&1)" = 'Error: Target project "replicator-project" on cluster "lxd_two" is not in standby mode' ]

  # Demote standby side, then promote leader side.
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  sub_test "Verify a leader with replicators cannot be demoted without replica.cluster"

  # Demoting a leader without replica.cluster would leave a standby that cannot identify the cluster
  # allowed to push into it, so every subsequent replicator run would be rejected.
  LXD_DIR="${LXD_ONE_DIR}" lxc project unset replicator-project replica.cluster
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project 2>&1)" = 'Error: Project "replicator-project" must have replica.cluster config set before demoting to standby mode' ]

  sub_test "Verify a force-demoted standby cannot be promoted without replica.cluster"

  # A replicator target is not necessarily the old leader, so it cannot stand in for
  # replica.cluster when checking that the old leader has stepped down.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project 2>&1)" = 'Error: Project "replicator-project" must have replica.cluster config set before promoting to leader mode' ]

  # Restore the original direction.
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  sub_test "Verify a planned switchover needs no --force in either direction"

  # The leader steps down first so the topology never has two leaders, then the standby takes over.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project promote-replica replicator-project

  # Switch back to the original direction the same way.
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage on both clusters.
  local pool_one pool_two
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator list --project replicator-project | grep -F 'my-replicator'
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator show my-replicator --project replicator-project

  sub_test "Verify cluster link used_by field"

  # Single GET reports the replicator in used_by.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/cluster/links/lxd_two" \
    | jq --exit-status '.used_by | contains(["/1.0/replicators/my-replicator?project=replicator-project"])'

  # List with recursion=1 also reports used_by.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/cluster/links?recursion=1" \
    | jq --exit-status 'map(select(.name == "lxd_two")) | .[0].used_by | contains(["/1.0/replicators/my-replicator?project=replicator-project"])'

  # Delete is blocked while a replicator references the link.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete lxd_two || false

  sub_test "Verify rename"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator rename my-replicator my-replicator-renamed --project replicator-project
  replicator_list="$(LXD_DIR="${LXD_ONE_DIR}" lxc replicator list --project replicator-project)"
  grep -qF 'my-replicator-renamed' <<< "${replicator_list}"
  if grep -qF 'my-replicator ' <<< "${replicator_list}"; then
    echo "ERROR: old replicator name still present after rename" >&2
    exit 1
  fi
  # Rename back so the rest of the test uses the original name.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator rename my-replicator-renamed my-replicator --project replicator-project
  grep -qF 'my-replicator' <<< "$(LXD_DIR="${LXD_ONE_DIR}" lxc replicator list --project replicator-project)"

  sub_test "Verify edit"

  # Pipe updated YAML into edit via stdin to update the description.
  printf 'description: "Updated description"\nconfig:\n  cluster: lxd_two\n' | LXD_DIR="${LXD_ONE_DIR}" lxc replicator edit my-replicator --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator show my-replicator --project replicator-project | grep -F 'Updated description'

  sub_test "Verify duplicate cluster link target is rejected"

  # Creating a second replicator in the same project that targets the same cluster link must fail.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator-2 cluster=lxd_two --project replicator-project 2>&1)" = 'Error: A replicator targeting cluster link "lxd_two" already exists in project "replicator-project"' ]

  # Re-saving the existing replicator with its own unchanged cluster link must still succeed (no false positive).
  printf 'description: "Updated description"\nconfig:\n  cluster: lxd_two\n' | LXD_DIR="${LXD_ONE_DIR}" lxc replicator edit my-replicator --project replicator-project

  sub_test "Verify direct instance creation is blocked in standby project"

  if CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c1-standby-bypass --project replicator-project 2>/dev/null; then
    echo "ERROR: Direct instance creation in standby project unexpectedly succeeded" >&2
    exit 1
  fi

  # Launch instances on LXD_ONE source project: one running, one stopped, one empty.
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c2 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c3 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 user.foo=bar --project replicator-project # Config should be copied during replicator run.

  sub_test "Run replicator and verify instances appear on LXD_TWO"

  local monfile
  monfile="$(mktemp -p "${TEST_DIR}" monitor.XXX)"
  LXD_DIR="${LXD_ONE_DIR}" lxc_monitor_start "${monfile}" --type=operation --project replicator-project --format=json
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  kill_go_proc "${LXC_MONITOR_PID}" || true

  # The transfer runs as part of the "Replicating instance" operations, not as separate "Migrating instance" operations.
  jq --exit-status --slurp 'any(.[]; .metadata.description == "Replicating instance") and all(.[]; .metadata.description != "Migrating instance")' "${monfile}"
  rm "${monfile}"

  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '.. | objects | select(.description == "Running replicator")')"
  jq --exit-status '([., (.children? // [])[]] | length) == 8 and .status == "Success" and .child_count == 7 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c3,STOPPED'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get c1 user.foo --project replicator-project)" = "bar" ]

  sub_test "Verify instance start is blocked on standby project"

  # Starting instances in a standby replica project is blocked to prevent split-brain
  # scenarios where the same instance runs on both the leader and standby clusters.
  # Instances must not be started until the project is promoted to leader mode.
  if CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc start c1 --project replicator-project 2>/dev/null; then
    echo "ERROR: Starting instance in standby project unexpectedly succeeded" >&2
    exit 1
  fi

  sub_test "Verify replicator is idempotent when instances already exist on target"

  # Run again without deleting instances from LXD_TWO first; the replicator must overwrite
  # (delete + recreate) existing instances and complete successfully.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 8 and .status == "Success" and .child_count == 7 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c3,STOPPED'

  sub_test "Verify replicator fails when standby project has restricted=true and blocks snapshots"

  # restricted=true sets restricted.snapshots to block by default, and each run sends the snapshot it takes
  # for replication.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project restricted=true
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 c2 c3 --project replicator-project
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project 2>&1)" = 'Error: One or more child operations failed' ]
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.status == "Failure" and ([.children[] | select(.description == "Replicating instance")] | length == 3 and all(.[]; .err | contains("Project \"replicator-project\" does not allow for snapshot creation")))' <<< "${bulk_op}"
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c n || echo fail)" = "" ]

  sub_test "Verify replicator succeeds when standby project has restricted=true and allows snapshots"

  # restricted=true blocks pull-mode migrations (the standby would be initiating a
  # connection back to the source, which restricted projects disallow).
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project restricted.snapshots=allow
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 8 and .status == "Success" and .child_count == 7 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  LXD_DIR="${LXD_TWO_DIR}" lxc project unset replicator-project restricted
  LXD_DIR="${LXD_TWO_DIR}" lxc project unset replicator-project restricted.snapshots

  sub_test "Verify concurrent replicator runs are rejected"

  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 c2 c3 --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project &
  run_pid=$!
  sleep 0.1 # Wait a bit for the operation to register

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project 2>&1)" = 'Error: Failed creating "Running replicator" operation record: An operation with this conflict reference is already running' ]

  wait "${run_pid}"

  sub_test "Verify info after run"

  replicator_info="$(LXD_DIR="${LXD_ONE_DIR}" lxc replicator info my-replicator --project replicator-project)"
  grep -F 'Status: Completed' <<< "${replicator_info}"
  grep -F 'Project: replicator-project' <<< "${replicator_info}"
  grep -F 'Last run:' <<< "${replicator_info}"

  sub_test "Verify info shows schedule and next run"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator set my-replicator schedule=@daily --project replicator-project
  replicator_info="$(LXD_DIR="${LXD_ONE_DIR}" lxc replicator info my-replicator --project replicator-project)"
  grep -F 'Schedule: @daily' <<< "${replicator_info}"
  grep -F 'Next run:' <<< "${replicator_info}"
  grep -F 'Last run:' <<< "${replicator_info}"
  # Unset schedule so it does not interfere with the rest of the test.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator unset my-replicator schedule --project replicator-project

  sub_test "Verify cluster link cannot be deleted while referenced by a replicator"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete lxd_two 2>&1)" = 'Error: Error deleting "lxd_two" from database: Cluster link is currently in use' ]

  sub_test "Verify cluster link cannot be deleted or renamed while referenced by a project's replica.cluster"

  # The standby project on LXD_TWO is the only thing that references the link to the leader.
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/cluster/links/lxd_one" \
    | jq --exit-status '.used_by == ["/1.0/projects/replicator-project"]'
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc cluster link delete lxd_one 2>&1)" = 'Error: Error deleting "lxd_one" from database: Cluster link is currently in use' ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_TWO_DIR}" lxc cluster link rename lxd_one lxd_one_renamed 2>&1)" = 'Error: Cluster link is currently in use' ]

  # Once the project no longer references the link it can be deleted.
  LXD_DIR="${LXD_TWO_DIR}" lxc project unset replicator-project replica.cluster
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/cluster/links/lxd_one" | jq --exit-status '.used_by | length == 0'
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link delete lxd_one

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_replicator_scheduled() {
  # Create two standalone clustered LXD daemons to simulate two separate clusters.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  # Enable clustering on both.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  # Setup auth groups and cluster links so promote validation can read the
  # target project through the cluster-link identity, just like the basic test.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project settings: both sides set replica.cluster so the direction can be
  # reversed during a failover, and the leader creates the replicator.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_two --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage on both clusters.
  local pool_one pool_two
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  # Launch one instance on the source project and set a config key that should
  # be replicated to the target side.
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 user.foo=bar --project replicator-project

  # Schedule the run after the instance exists. The replicator scheduler skips
  # its first post-start tick, so use an every-minute cron expression.
  # The internal trigger endpoint fires runScheduledReplicators synchronously,
  # avoiding any real-time wait for the scheduler's one-minute tick.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator set my-replicator schedule "* * * * *" --project replicator-project

  sub_test "Wait for the scheduled replicator run"

  LXD_DIR="${LXD_ONE_DIR}" lxc query -X POST --raw --wait /internal/testing/replicator/run-scheduler
  grep -F 'Status: Completed' <<< "$(LXD_DIR="${LXD_ONE_DIR}" lxc replicator info my-replicator --project replicator-project)"

  LXD_DIR="${LXD_TWO_DIR}" lxc list c1 --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get c1 user.foo --project replicator-project)" = "bar" ]

  local scheduled_op
  scheduled_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 4 and .status == "Success" and .child_count == 3 and (all(.children[]; .status == "Success"))' <<< "${scheduled_op}"

  sub_test "Verify scheduler skips replicator when source project is not in leader mode"

  local ops_before
  ops_before="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | length')"

  # Demote the source with --force (skips validation); the scheduler must now skip this replicator.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force

  # Trigger the scheduler synchronously; because the project is not in leader mode the scheduler
  # skips the replicator without creating a new operation.
  LXD_DIR="${LXD_ONE_DIR}" lxc query -X POST --raw --wait /internal/testing/replicator/run-scheduler
  LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' \
    | jq --exit-status --argjson before "${ops_before}" '[.. | objects | select(.description == "Running replicator")] | length == $before'

  # Restore leader mode before cleanup.
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_replicator_dr() {
  # Create two standalone clustered LXD daemons to simulate two separate clusters.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  # Enable clustering on both.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  # Setup auth groups and cluster links so promote validation can read the
  # target project through the cluster-link identity, just like the basic test.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project settings: both sides set replica.cluster so the direction can be
  # reversed during a failover, and the leader creates the replicator.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_two --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage on both clusters.
  local pool_one pool_two
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  sub_test "Initial replication: replicate c1 and c2 to LXD_TWO"

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 6 and .status == "Success" and .child_count == 5 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  # Each instance replication child operation names the instance it replicates.
  jq --exit-status '[.children[] | select(.description == "Replicating instance") | .metadata.entity_url] | (length == 2 and all(test("^/1.0/instances/c\\d\\?project=replicator-project$")))' <<< "${bulk_op}"
  # The finalization stage references the replicator URL in its metadata
  jq --exit-status '[.children[] | select(.description == "Finalizing replicator") | .metadata.entity_url] | (length == 1 and .[0] == "/1.0/replicators/my-replicator?project=replicator-project")' <<< "${bulk_op}"
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'

  sub_test "Disaster: kill LXD_ONE and promote LXD_TWO to leader"

  kill_go_proc "$(< "${LXD_ONE_DIR}/lxd.pid")"

  # Wait for LXD_TWO to observe LXD_ONE as unreachable before promoting.
  local i link_info
  for i in $(seq 30); do
    link_info="$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster link info lxd_one 2>/dev/null || true)"
    if grep -qF 'UNREACHABLE' <<< "${link_info}"; then
      break
    fi

    sleep 1
  done

  grep -F 'UNREACHABLE' <<< "${link_info}"

  # LXD_ONE is unreachable; promote-replica --force skips standby validation when the target is unreachable.
  LXD_DIR="${LXD_TWO_DIR}" lxc project promote-replica replicator-project --force
  # Both clusters now have leader mode set. Verify instance creation is allowed on LXD_TWO.
  LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c3 --project replicator-project -d "${SMALL_ROOT_DISK}"
  # Verify LXD_TWO can start a replicated instance as the new leader.
  LXD_DIR="${LXD_TWO_DIR}" lxc start c1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,RUNNING'

  sub_test "Recovery: LXD_ONE comes back online; replicator fails (both leader)"

  local cluster_state

  respawn_lxd "${LXD_ONE_DIR}" true

  # Wait for the local one-member cluster to settle after restart.
  for i in $(seq 30); do
    cluster_state="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list 2>/dev/null || true)"
    if echo "${cluster_state}" | grep -qwF "node1"; then
      break
    fi

    sleep 1
  done

  echo "${cluster_state}" | grep -wF "node1"

  # Wait for the source-side cluster link to observe the destination as active
  # again before asserting the validation error from replicator run.
  for i in $(seq 30); do
    link_info="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_two 2>/dev/null || true)"
    if grep -qF 'ACTIVE' <<< "${link_info}"; then
      break
    fi

    sleep 1
  done

  grep -F 'ACTIVE' <<< "${link_info}"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project 2>&1)" = 'Error: Project on the remote cluster must be in standby mode to run replicator' ]

  sub_test "Verify --restore is rejected when local instances are running"

  # No --force needed: replica.cluster is set on this side, so the leader may step down.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project
  # c1 is still running on LXD_ONE after respawn; --restore must be rejected with a clear error.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project 2>&1)" = 'Error: Instance "c1" is running, stop all project instances before restoring' ]

  sub_test "Restore: LXD_ONE is standby and restore c1, c2, and c3 from LXD_TWO"

  # c1 is running and must be stopped: the server rejects --restore if any local instance
  # is running to prevent partial restores. c2 is empty and already stopped.
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force --project replicator-project

  # The current leader pushes from a restricted project. Only a push that targets the configured cluster link
  # is allowed, so the restore must still succeed.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project restricted=true
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 5 and .status == "Success" and .child_count == 4 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  # Restore child operations name the project, because c3 was created on the current leader cluster
  # during failover and is missing locally until the operation creates it. The instance each child
  # restores is reported in the metadata.
  jq --exit-status '[.children[] | select(.description == "Restoring replicated instance") | .metadata.entity_url] | (length == 3 and all(test("^/1.0/instances/c\\d\\?project=replicator-project$")))' <<< "${bulk_op}"
  # The finalization stage references the replicator URL in its metadata
  jq --exit-status '[.children[] | select(.description == "Finalizing replicator") | .metadata.entity_url] | (length == 1 and .[0] == "/1.0/replicators/my-replicator?project=replicator-project")' <<< "${bulk_op}"
  # c1 and c2 are restored from LXD_TWO's current state; c3 (created on LXD_TWO during failover) is created from scratch.
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c3,STOPPED'

  sub_test "Restore: a second restore is accepted while c1 runs on LXD_TWO"

  # c1 is running on LXD_TWO. That power state belongs to LXD_TWO, so the restored copy must not
  # record it, otherwise the next restore refuses the stopped copy as running.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc config get c1 volatile.last_state.power --project replicator-project)" = "STOPPED" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project

  sub_test "Resume: demote LXD_TWO, promote LXD_ONE, verify replication resumes"

  # The restricted leader project was only needed for the restore pushes above.
  LXD_DIR="${LXD_TWO_DIR}" lxc project unset replicator-project restricted

  # Stop instances on LXD_TWO before demoting.
  for i in c1 c2 c3; do
    if [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc list "${i}" --project replicator-project --format csv -c s 2>/dev/null)" = "RUNNING" ]; then
      LXD_DIR="${LXD_TWO_DIR}" lxc stop "${i}" --force --project replicator-project
    fi
  done

  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 8 and .status == "Success" and .child_count == 7 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c3,STOPPED'

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_replicator_snapshot() {
  # Create two standalone clustered LXD daemons to simulate two separate clusters.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  # Enable clustering on both.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  # Setup auth groups and cluster links.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project settings: both sides set replica.cluster so the direction can be
  # reversed during a failover, and the leader creates the replicator.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create snap-replicator cluster=lxd_two --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage on both clusters.
  local pool_one pool_two
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project

  sub_test "Verify snapshotting creates a snapshot when instance has no snapshot schedule"

  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run snap-replicator --project replicator-project

  # A snapshot must have been created on the source instance.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 1'

  # Instance and snapshot must also have been replicated to LXD_TWO.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c1,STOPPED,1'

  sub_test "Verify snapshotting is skipped when instance has a snapshot schedule"

  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 snapshots.schedule="@daily" --project replicator-project

  snap_count_before="$(LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length')"
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run snap-replicator --project replicator-project

  # No new snapshot should have been created.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status "length == ${snap_count_before}"

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

# replicator_assert_run_status asserts the one-hot lxd_replicator_last_run_status gauge: the
# expected status reports 1 and every other status reports 0. Every status is emitted on every
# scrape so that a status change never leaves a stale series behind.
replicator_assert_run_status() {
  local metrics="${1}"
  local project="${2}"
  local name="${3}"
  local expected="${4}"
  local status value

  for status in Pending Running Completed Failed; do
    value=0
    if [ "${status}" = "${expected}" ]; then
      value=1
    fi

    grep -xF "lxd_replicator_last_run_status{name=\"${name}\",project=\"${project}\",status=\"${status}\"} ${value}" <<< "${metrics}"
  done
}

# replicator_metric_value prints the value of a replicator gauge that has project and name labels.
replicator_metric_value() {
  local metrics="${1}"
  local metric="${2}"
  local project="${3}"
  local name="${4}"

  awk -v key="${metric}{name=\"${name}\",project=\"${project}\"}" '$1 == key { print $2 }' <<< "${metrics}"
}

# replicator_wait_event waits for a lifecycle monitor file to contain an event matching the given
# jq filter, then asserts on it. The monitor writes asynchronously, so the event can land shortly
# after the command that triggered it has returned.
replicator_wait_event() {
  local monfile="${1}"
  local filter="${2}"
  local _

  for _ in $(seq 30); do
    if jq --exit-status --slurp "${filter}" "${monfile}" > /dev/null 2>&1; then
      break
    fi

    sleep 0.2
  done

  jq --exit-status --slurp "${filter}" "${monfile}"
}

test_clustering_replicator_metrics() {
  # Create two standalone clustered LXD daemons to simulate two separate clusters.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  # Enable clustering on both.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  # Setup auth groups and cluster links.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project settings: standby sets replica.cluster, leader creates replicator.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create metrics-replicator cluster=lxd_two --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage on both clusters.
  local pool_one pool_two
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  local metrics success_ts snapshot_ts previous_success_ts monfile

  sub_test "Verify a replicator that has never run reports as pending"

  metrics="$(LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/metrics)"

  # lxd_replicators is dense: every project reports a count, including projects without any
  # replicator, so that `lxd_replicators == 0` identifies unprotected projects.
  grep -xF 'lxd_replicators{project="replicator-project"} 1' <<< "${metrics}"
  grep -xF 'lxd_replicators{project="default"} 0' <<< "${metrics}"

  replicator_assert_run_status "${metrics}" replicator-project metrics-replicator Pending

  # A zero timestamp means no successful run has been recorded yet.
  [ "$(replicator_metric_value "${metrics}" lxd_replicator_last_success_timestamp replicator-project metrics-replicator)" = "0" ]
  [ "$(replicator_metric_value "${metrics}" lxd_replicator_last_success_oldest_snapshot_timestamp replicator-project metrics-replicator)" = "0" ]

  sub_test "Verify the target cluster does not report the source cluster's replicator"

  # The replicator only exists in the source cluster's database, so the target reports a count of
  # zero for the project and no per-replicator series at all.
  metrics="$(LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/metrics)"
  grep -xF 'lxd_replicators{project="replicator-project"} 0' <<< "${metrics}"
  if grep -F 'lxd_replicator_last_run_status{' <<< "${metrics}"; then
    echo "ERROR: target cluster reported a replicator status it does not own" >&2
    exit 1
  fi

  sub_test "Verify a successful run updates the metrics and emits a completion event"

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"

  monfile="${TEST_DIR}/replicator-events.jsonl"
  LXD_DIR="${LXD_ONE_DIR}" lxc_monitor_start "${monfile}" --all-projects --type=lifecycle --format=json

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run metrics-replicator --project replicator-project

  # The replicator-run event fires on completion (not when a manual run starts) and carries the
  # outcome of the run, including the recovery point it achieved.
  replicator_wait_event "${monfile}" \
    'map(select(.metadata.action == "replicator-run" and .metadata.context.status == "Completed" and .metadata.context.instances_total == 1 and .metadata.context.instances_failed == 0 and .metadata.context.effective_rpo_seconds >= 0)) | length == 1'

  metrics="$(LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/metrics)"
  replicator_assert_run_status "${metrics}" replicator-project metrics-replicator Completed

  # Both timestamps are now recorded, and the recovery point cannot be newer than the run that
  # established it.
  success_ts="$(replicator_metric_value "${metrics}" lxd_replicator_last_success_timestamp replicator-project metrics-replicator)"
  snapshot_ts="$(replicator_metric_value "${metrics}" lxd_replicator_last_success_oldest_snapshot_timestamp replicator-project metrics-replicator)"
  [ "${success_ts}" != "0" ]
  [ "${snapshot_ts}" != "0" ]
  jq --exit-status --null-input --argjson run "${success_ts}" --argjson snap "${snapshot_ts}" '$snap <= $run'

  sub_test "Verify a failed run is reported in the metrics, the event and a warning"

  LXD_DIR="${LXD_ONE_DIR}" lxc warning delete --all

  # Force the per-instance child operation to fail: the instance no longer exists on the target,
  # so it has to be created there, and the project forbids creating any instance.
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project limits.instances=0

  if LXD_DIR="${LXD_ONE_DIR}" lxc replicator run metrics-replicator --project replicator-project; then
    echo "ERROR: replicator run unexpectedly succeeded with a failing instance" >&2
    exit 1
  fi

  replicator_wait_event "${monfile}" \
    'map(select(.metadata.action == "replicator-run" and .metadata.context.status == "Failed" and .metadata.context.instances_total == 1 and .metadata.context.instances_failed == 1)) | length == 1'

  kill_go_proc "${LXC_MONITOR_PID}"

  metrics="$(LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/metrics)"
  replicator_assert_run_status "${metrics}" replicator-project metrics-replicator Failed

  # A failed run must not discard the recovery point recorded by the last successful run,
  # otherwise a single failure would erase the evidence that the project was ever protected.
  previous_success_ts="${success_ts}"
  [ "$(replicator_metric_value "${metrics}" lxd_replicator_last_success_timestamp replicator-project metrics-replicator)" = "${previous_success_ts}" ]

  # The failure is also surfaced as a warning against the replicator.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/warnings?recursion=1&project=replicator-project" \
    | jq --exit-status 'map(select(.type == "Replicator run failed" and .status != "resolved")) | length == 1'

  sub_test "Verify a later successful run clears the failure"

  LXD_DIR="${LXD_TWO_DIR}" lxc project unset replicator-project limits.instances
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run metrics-replicator --project replicator-project

  metrics="$(LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/metrics)"
  replicator_assert_run_status "${metrics}" replicator-project metrics-replicator Completed

  # The recovery point moved forward now that the run succeeded again.
  success_ts="$(replicator_metric_value "${metrics}" lxd_replicator_last_success_timestamp replicator-project metrics-replicator)"
  jq --exit-status --null-input --argjson new "${success_ts}" --argjson old "${previous_success_ts}" '$new >= $old'

  # The warning raised by the failed run is resolved rather than left behind.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/warnings?recursion=1&project=replicator-project" \
    | jq --exit-status 'map(select(.type == "Replicator run failed" and .status != "resolved")) | length == 0'

  sub_test "Verify a run that cannot start is recorded"

  # A run that fails before any per-instance operation is scheduled (here because the target
  # cluster is unreachable) must still be recorded. Otherwise the replicator would keep
  # reporting the status of its last successful run while every new run silently fails.
  LXD_DIR="${LXD_ONE_DIR}" lxc warning delete --all

  # Clean up the target while it is online, then tear it down so the next run cannot
  # connect. This avoids respawning the target daemon just for cleanup.
  # Delete c1 explicitly on each cluster because removing its snapshots on Ceph can
  # exceed kill_lxd's 10-second wait and leave the pool in use during teardown.
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_TWO_DIR}"

  if LXD_DIR="${LXD_ONE_DIR}" lxc replicator run metrics-replicator --project replicator-project; then
    echo "ERROR: replicator run unexpectedly succeeded with the target cluster down" >&2
    exit 1
  fi

  metrics="$(LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/metrics)"
  replicator_assert_run_status "${metrics}" replicator-project metrics-replicator Failed

  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/warnings?recursion=1&project=replicator-project" \
    | jq --exit-status 'map(select(.type == "Replicator run failed" and .status != "resolved")) | length == 1'

  # Cleanup
  rm -f "${monfile}"
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_replicator_multi_member() {
  local poolDriver
  poolDriver=$(storage_backend "${LXD_INITIAL_DIR}")

  # Ceph uses a single shared OSD pool name derived from TEST_DIR. Bootstrapping two
  # separate clusters (source + target) would create the same pool name twice, causing
  # "Pool seems to be in use by another LXD instance" errors.
  if [ "${poolDriver}" = "ceph" ]; then
    return
  fi

  # Source cluster: multi-member cluster (node1 + node2) to verify replication
  # of instances on remote cluster members.
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  local cert
  # shellcheck disable=SC2153
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Target cluster: separate single-node cluster (node3).
  spawn_lxd_and_bootstrap_cluster "${poolDriver}" "" 3

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc project create replicator-project

  # Setup auth groups.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit

  LXD_B_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_THREE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster link create lxd_a --token "${LXD_B_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project settings: both sides set replica.cluster so the direction can be
  # reversed during a failover, and the leader creates the replicator.
  LXD_DIR="${LXD_THREE_DIR}" lxc project set replicator-project replica.cluster=lxd_a
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_b
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_b --project replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage: the bootstrapped clusters already have a "data" pool;
  # add a root device to the default profile in the replicator project.
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool=data --project replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc profile device add default root disk path="/" pool=data --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project

  sub_test "Verify instances on different source members are replicated"

  # Create instances on different source cluster members.
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node1 testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 testimage c2 --project replicator-project -d "${SMALL_ROOT_DISK}"

  # Verify instances are on the expected members.
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c nL | grep -xF 'c1,node1'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c nL | grep -xF 'c2,node2'

  # The source project is restricted. The leader tells node2 to push c2, so node2 allows the push only because the
  # target is a configured cluster link. The replicator snapshots an instance on another member through the API, so
  # the project must allow snapshots.
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project restricted=true restricted.snapshots=allow

  # Run replicator.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Both instances must appear on the target cluster.
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'

  # The replicator operation must report success with two child operations.
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 6 and .status == "Success" and .child_count == 5 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"

  sub_test "Verify replicator metrics are reported by exactly one cluster member"

  # Replicator state is global to the cluster while the metrics endpoint is scraped per member,
  # so only the leader reports these gauges. If every member reported them, an aggregation such
  # as sum(lxd_replicator_last_run_status) would over-count by the number of members.
  local member_dir reporting_members=0
  for member_dir in "${LXD_ONE_DIR}" "${LXD_TWO_DIR}"; do
    if LXD_DIR="${member_dir}" lxc query /1.0/metrics | grep -F 'lxd_replicator_last_run_status{' > /dev/null; then
      reporting_members=$((reporting_members + 1))
    fi
  done

  [ "${reporting_members}" = "1" ]

  sub_test "Verify snapshotting works for instances on other cluster members"

  LXD_DIR="${LXD_THREE_DIR}" lxc delete c1 c2 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Snapshots must have been created on both source instances (the first run already took one,
  # so each instance now has two snapshots total).
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 2'
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c2/snapshots?project=replicator-project" | jq --exit-status 'length == 2'

  # Both instances and their snapshots must be on the target.
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c1,STOPPED,2'
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c2,STOPPED,2'

  sub_test "Verify idempotent run with instances on other cluster members"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 6 and .status == "Success" and .child_count == 5 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"

  # Snapshot count must have incremented on both source instances after the third run.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 3'
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c2/snapshots?project=replicator-project" | jq --exit-status 'length == 3'

  # Target must also reflect the new snapshots.
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c1,STOPPED,3'
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c2,STOPPED,3'

  sub_test "Verify --restore rejects running instances on other members"

  # Simulate failover: source becomes standby, target becomes leader.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force
  LXD_DIR="${LXD_THREE_DIR}" lxc project promote-replica replicator-project --force

  # c1 is still running on node1 — restore must refuse to proceed.
  if LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project 2>&1; then
    echo "ERROR: restore unexpectedly succeeded with a running instance" >&2
    exit 1
  fi

  sub_test "Verify --restore from target back to multi-member source"

  # Stop all instances on the source cluster before restore.
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force --project replicator-project 2>/dev/null || true

  # The current leader pushes the restore from a restricted project, so the cluster link check must allow it.
  LXD_DIR="${LXD_THREE_DIR}" lxc project set replicator-project restricted=true restricted.snapshots=allow

  # Run restore: pulls instances from the target (LXD_THREE) back to source (LXD_ONE).
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project

  # Restore operation must succeed with both instances.
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.status == "Success" and .child_count == 3 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"

  # Both instances must be present on the source cluster with their snapshots.
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c1,STOPPED,3'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c nsS | grep -xF 'c2,STOPPED,3'

  # Verify instances were restored to their original cluster members.
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c nL | grep -xF 'c1,node1'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c nL | grep -xF 'c2,node2'

  # Cleanup: instances exist on both clusters after replication + restore.
  LXD_DIR="${LXD_THREE_DIR}" lxc delete c1 c2 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 --project replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
  teardown_clustering_netns
  teardown_clustering_bridge
}

# replicator_unfinished_ops prints the number of operations with the given description that have not ended on a daemon.
# A cancelled operation stays in the Cancelling status, and keeps its locks, until its run hook returns.
replicator_unfinished_ops() {
  local dir="${1}" description="${2}"
  LXD_DIR="${dir}" lxc query '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status --arg d "${description}" '[.. | objects | select(.description? == $d and (.status? | IN("Pending", "Running", "Cancelling"))) | .id] | unique | length'
}

# replicator_wait_status waits up to 15 seconds for the replicator state to leave Running and prints it. A cancel
# must not wait for the frozen target, so this is shorter than any of the migration timeouts.
replicator_wait_status() {
  local _ status="Running"
  for _ in $(seq 30); do
    status="$(LXD_DIR="${LXD_ONE_DIR}" lxc query '/1.0/replicators/my-replicator/state?project=replicator-project' | jq --exit-status --raw-output .status)"
    [ "${status}" != "Running" ] && break
    sleep 0.5
  done

  echo "${status}"
}

test_clustering_replicator_cancel() {
  local poolDriver
  poolDriver=$(storage_backend "${LXD_INITIAL_DIR}")

  # Ceph uses a single shared OSD pool name derived from TEST_DIR, so it cannot bootstrap two clusters.
  if [ "${poolDriver}" = "ceph" ]; then
    return
  fi

  # Source cluster with two members, so that the run covers an instance on its own member and one on another member.
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  local cert
  # shellcheck disable=SC2153
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Target cluster: separate single-node cluster (node3).
  spawn_lxd_and_bootstrap_cluster "${poolDriver}" "" 3

  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc project create replicator-project

  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_B_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_THREE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_THREE_DIR}" lxc cluster link create lxd_a --token "${LXD_B_TRUST_TOKEN}" --auth-group replicator-group

  LXD_DIR="${LXD_THREE_DIR}" lxc project set replicator-project replica.cluster=lxd_a
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_b
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_b --project replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool=data size=256MiB --project replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc profile device add default root disk path="/" pool=data size=256MiB --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project

  # c1 is on the member that runs the replicator, c2 on another member. Each holds enough data that neither the
  # snapshot nor the transfer finishes straight away, while both still fit in the target's 1GiB pool.
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node1 testimage c1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch --target node2 testimage c2 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- dd if=/dev/urandom of=/root/data bs=1M count=128 status=none
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c2 --project replicator-project -- dd if=/dev/urandom of=/root/data bs=1M count=128 status=none

  local _ three_pid run_pid op_id status
  three_pid="$(< "${LXD_THREE_DIR}/lxd.pid")"

  sub_test "Verify cancelling a run during the snapshot stage replicates nothing"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project &
  run_pid=$!

  op_id=""
  for _ in $(seq 200); do
    op_id="$(LXD_DIR="${LXD_ONE_DIR}" lxc query '/1.0/operations?project=replicator-project&recursion=1' | jq --exit-status --raw-output '[.. | objects | select(.description? == "Running replicator" and .status? == "Running")][0].id // ""')"
    [ -n "${op_id}" ] && break
    sleep 0.05
  done

  [ -n "${op_id}" ]

  # Freeze the target cluster, so that nothing can be replicated even if the snapshots finish before the cancel.
  kill -STOP "${three_pid}"
  LXD_DIR="${LXD_ONE_DIR}" lxc operation delete "${op_id}" --project replicator-project
  status="$(replicator_wait_status)"
  kill -CONT "${three_pid}"
  wait "${run_pid}" || true

  [ "${status}" = "Failed" ]

  # The run must not end before the snapshot on the other member does, or the next run could pick the same snapshot name.
  [ "$(replicator_unfinished_ops "${LXD_TWO_DIR}" "Snapshotting instance")" = "0" ]

  # Forward operations that start after the cancel must not replicate their instance.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/operations/${op_id}?project=replicator-project" | jq --exit-status '.status == "Cancelled"'
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c n || echo fail)" = "" ]

  sub_test "Verify cancelling a run during the transfer stops the migrations on every member"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project &
  run_pid=$!

  # Wait for a destination sink, then freeze the target so that the transfer can't finish by itself.
  local sinks=0
  for _ in $(seq 600); do
    sinks="$(replicator_unfinished_ops "${LXD_THREE_DIR}" "Creating instance")"
    [ "${sinks}" != "0" ] && break
    sleep 0.05
  done

  kill -STOP "${three_pid}"
  [ "${sinks}" != "0" ]

  op_id="$(LXD_DIR="${LXD_ONE_DIR}" lxc query '/1.0/operations?project=replicator-project&recursion=1' | jq --exit-status --raw-output '[.. | objects | select(.description? == "Running replicator" and .status? == "Running")][0].id')"
  LXD_DIR="${LXD_ONE_DIR}" lxc operation delete "${op_id}" --project replicator-project
  status="$(replicator_wait_status)"

  # The migration sources must be gone on both members while the target is still frozen.
  local migrating_one migrating_two
  migrating_one="$(replicator_unfinished_ops "${LXD_ONE_DIR}" "Migrating instance")"
  migrating_two="$(replicator_unfinished_ops "${LXD_TWO_DIR}" "Migrating instance")"
  kill -CONT "${three_pid}"
  wait "${run_pid}" || true

  [ "${status}" = "Failed" ]
  [ "${migrating_one}" = "0" ]
  [ "${migrating_two}" = "0" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/operations/${op_id}?project=replicator-project" | jq --exit-status '.status == "Cancelled"'

  sub_test "Verify a run after a cancelled one completes"

  # A sink whose create request was cancelled in flight waits for its source until it times out, and requests sent
  # while the target was frozen can still arrive after it resumes. Wait until the target has had no unfinished
  # create for 2 seconds in a row.
  local idle=0
  for _ in $(seq 120); do
    if [ "$(replicator_unfinished_ops "${LXD_THREE_DIR}" "Creating instance")" = "0" ]; then
      idle=$((idle + 1))
      [ "${idle}" -ge 4 ] && break
    else
      idle=0
    fi

    sleep 0.5
  done

  [ "${idle}" -ge 4 ]

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc query '/1.0/replicators/my-replicator/state?project=replicator-project' | jq --exit-status --raw-output .status)" = "Completed" ]
  LXD_DIR="${LXD_THREE_DIR}" lxc list --project replicator-project -f csv -c n | sort | tr '\n' ' ' | grep -xF 'c1 c2 '

  # Cleanup
  LXD_DIR="${LXD_THREE_DIR}" lxc delete c1 c2 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 --force --project replicator-project
  LXD_DIR="${LXD_THREE_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
  teardown_clustering_netns
  teardown_clustering_bridge
}

test_clustering_replicator_evacuated_member() {
  local poolDriver
  poolDriver=$(storage_backend "${LXD_INITIAL_DIR}")

  # Ceph pools are global, so running two separate clusters (source + target) on the
  # same host would create the same pool name twice, causing
  # "Pool seems to be in use by another LXD instance" errors.
  if [ "${poolDriver}" = "ceph" ]; then
    return
  fi

  # Source cluster: 3-member cluster (node1 + node2 + node3).
  spawn_lxd_and_bootstrap_cluster "${poolDriver}"

  local cert
  # shellcheck disable=SC2153
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}" "${poolDriver}"
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}" "${poolDriver}"

  # Target cluster: separate single-node cluster (node4).
  spawn_lxd_and_bootstrap_cluster "${poolDriver}" "" 4

  # Create projects on both clusters.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_FOUR_DIR}" lxc project create replicator-project

  # Setup auth groups.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit

  LXD_B_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_FOUR_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_FOUR_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_FOUR_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_FOUR_DIR}" lxc cluster link create lxd_a --token "${LXD_B_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project settings: both sides set replica.cluster so the direction can be
  # reversed during a failover, and the leader creates the replicator.
  LXD_DIR="${LXD_FOUR_DIR}" lxc project set replicator-project replica.cluster=lxd_a
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_b
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_b --project replicator-project
  LXD_DIR="${LXD_FOUR_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage profiles.
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool=data --project replicator-project
  LXD_DIR="${LXD_FOUR_DIR}" lxc profile device add default root disk path="/" pool=data --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project

  sub_test "Forward replication with evacuated member"

  # Create stopped instances on node2 and node3.
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node3 testimage c2 --project replicator-project -d "${SMALL_ROOT_DISK}"

  # Ensure instances move during evacuation.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 cluster.evacuate=migrate --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c2 cluster.evacuate=migrate --project replicator-project

  # Evacuate node2; c1 should migrate to node1 or node3.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster evacuate node2 --yes
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -F "status: Evacuated"

  # c1 must no longer be on node2.
  c1_location="$(LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c L c1)"
  [ "${c1_location}" != "node2" ]

  # Run replicator.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Both instances must appear on the target cluster.
  LXD_DIR="${LXD_FOUR_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_FOUR_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'

  sub_test "Idempotent replication with evacuated member"

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Replicator operation must succeed with two child operations.
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.status == "Success" and .child_count == 5 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"

  sub_test "Restore with evacuated member"

  # Simulate failover: source becomes standby, target becomes leader.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force
  LXD_DIR="${LXD_FOUR_DIR}" lxc project promote-replica replicator-project --force

  # Run restore with node2 still evacuated.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project

  # Both instances must be present on the source cluster.
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'

  # c1 should have been restored to its post-evacuation location (not node2).
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c L c1)" = "${c1_location}" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c L c2)" = "node3" ]

  sub_test "Forward replication with down member"

  # Flip back to leader mode.
  LXD_DIR="${LXD_FOUR_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Bring node2 back online. Use --action=skip because instances were already
  # restored to their post-evacuation locations by the replicator restore.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster restore node2 --action=skip --force

  # Move c1 to node2 and create c3 on node2.
  LXD_DIR="${LXD_ONE_DIR}" lxc move c1 --target node2 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc init --target node2 testimage c3 --project replicator-project -d "${SMALL_ROOT_DISK}"

  # Shut down node2 to simulate a down member.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.offline_threshold 11
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  sleep 11

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster show node2 | grep -xF "status: Offline"

  # Delete target instances so the replicator creates fresh copies.
  LXD_DIR="${LXD_FOUR_DIR}" lxc delete c1 c2 --project replicator-project

  # Run the replicator; instances on node2 (c1, c3) should fail, c2 on node3 should succeed.
  if LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project 2>&1; then
    echo "ERROR: replicator unexpectedly succeeded with a down member" >&2
    exit 1
  fi

  # c2 (on node3) must have been replicated despite the partial failure.
  LXD_DIR="${LXD_FOUR_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'

  # Cleanup.
  # Respawn node2 so the source cluster has quorum for cleanup commands.
  respawn_lxd_cluster_member "${ns2}" "${LXD_TWO_DIR}"
  LXD_DIR="${LXD_FOUR_DIR}" lxc delete c2 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 c2 c3 --project replicator-project
  LXD_DIR="${LXD_FOUR_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  # Gracefully shut down the 3-node source cluster while quorum still
  # exists, then call kill_lxd for leftover checks and filesystem cleanup.
  # Shut down node3 first (node1+node2 maintain quorum), then node2
  # (node1+node2 = 2/3 quorum). Node1 is the last voter so it cannot
  # achieve quorum; remove its socket and force-kill its process.
  LXD_DIR="${LXD_THREE_DIR}" timeout -k 30 30 lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" timeout -k 30 30 lxd shutdown
  rm -f "${LXD_ONE_DIR}/unix.socket"
  kill -9 "$(cat "${LXD_ONE_DIR}/lxd.pid")" 2>/dev/null || true
  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
  teardown_clustering_netns
  teardown_clustering_bridge
}

test_clustering_replicator_vm() {
  # The volume pair helper wires the two clusters and creates "volpool" on both, which the custom
  # volumes need because a replicated volume must live on a pool of the same name on each side.
  local vol_pool
  setup_replicator_volume_test vm-replicator

  # Neither dir nor lvm has an optimized migration, so every snapshot arrives on the standby as a full
  # copy of the 3.5 GiB root, and dir also copies it in full for every local snapshot. The replicator
  # snapshots on every run, so a real VM root does not fit the test directory on either driver. The
  # helper gives both daemons the same driver, so checking the source covers the standby as well.
  local lxd_backend
  lxd_backend="$(storage_backend "${LXD_ONE_DIR}")"
  if [ "${lxd_backend}" = "dir" ] || [ "${lxd_backend}" = "lvm" ]; then
    teardown_replicator_volume_test
    export TEST_UNMET_REQUIREMENT="every replicator snapshot is a full copy of the VM root on ${lxd_backend}"
    return 0
  fi

  # Block backends create the test pools with a volume size far below a VM root disk, so lift it where set.
  local pool_one pool_two orig_volume_size
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  orig_volume_size="$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get "${pool_one}" volume.size)"
  if [ -n "${orig_volume_size}" ]; then
    LXD_DIR="${LXD_ONE_DIR}" lxc storage set "${pool_one}" volume.size="${SMALLEST_VM_ROOT_DISK}"
    LXD_DIR="${LXD_TWO_DIR}" lxc storage set "${pool_two}" volume.size="${SMALLEST_VM_ROOT_DISK}"
  fi

  sub_test "Verify VM replication carries the root disk and the exclusive volumes"

  # A running VM with data on its root disk rather than an empty one, so the run moves real blocks and
  # the refresh below carries a real delta. Both kinds of custom volume a VM can carry are attached as
  # well: the block volume reaches the guest as a disk and the filesystem volume over virtiofs. The
  # checksums are compared once the copy boots on the standby.
  local blk_dev='/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_lxd_blkdisk'
  local payload_sum blk_sum
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_ubuntu_vm_image replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc init ubuntu-vm v1 --vm --config limits.memory=384MiB --device "${SMALL_VM_ROOT_DISK}" --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${vol_pool}" vm-blk --type block size=16MiB --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${vol_pool}" vm-fs --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add v1 blkdisk disk pool="${vol_pool}" source=vm-blk --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add v1 fsdisk disk pool="${vol_pool}" source=vm-fs path=/mnt --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc start v1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" waitInstanceReady v1 replicator-project
  payload_sum="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec v1 --project replicator-project -- sh -c 'dd if=/dev/urandom of=/root/payload.bin bs=1M count=8 status=none && sync && sha256sum /root/payload.bin')"
  blk_sum="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec v1 --project replicator-project -- sh -c "dd if=/dev/urandom of=${blk_dev} bs=1M count=8 conv=fsync status=none && sha256sum ${blk_dev}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec v1 --project replicator-project -- sh -c 'echo run1 > /mnt/marker && sync'

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run vm-replicator --project replicator-project

  # VM must appear on the target cluster with its snapshot (the first run snapshots unconditionally).
  # Both volumes travel inside its migration and come out attached to the copy.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ntS | grep -xF 'v1,VIRTUAL-MACHINE,1'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/vm-blk?project=replicator-project" \
    | jq --exit-status '.used_by == ["/1.0/instances/v1?project=replicator-project"]'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/vm-fs?project=replicator-project" \
    | jq --exit-status '.used_by == ["/1.0/instances/v1?project=replicator-project"]'

  sub_test "Verify VM replication creates a snapshot"

  LXD_DIR="${LXD_TWO_DIR}" lxc delete v1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run vm-replicator --project replicator-project

  # Source now has two snapshots: one from the first run, one from this run.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/v1/snapshots?project=replicator-project" | jq --exit-status 'length == 2'

  # VM and both snapshots must be on the target.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ntS | grep -xF 'v1,VIRTUAL-MACHINE,2'

  sub_test "Verify idempotent second run for VM replication"

  # Overwrite the payload, the block volume and the marker so the refresh has a delta to carry, then run
  # again without deleting anything; this exercises the refresh (Refresh: true) path which previously
  # failed with backup file write errors (#18205).
  payload_sum="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec v1 --project replicator-project -- sh -c 'dd if=/dev/urandom of=/root/payload.bin bs=1M count=8 status=none && sync && sha256sum /root/payload.bin')"
  blk_sum="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec v1 --project replicator-project -- sh -c "dd if=/dev/urandom of=${blk_dev} bs=1M count=8 conv=fsync status=none && sha256sum ${blk_dev}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec v1 --project replicator-project -- sh -c 'echo run2 > /mnt/marker && sync'
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run vm-replicator --project replicator-project

  # Operation must succeed. The volumes travel inside the instance child, so the run has no volume children.
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.status == "Success" and .child_count == 3 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"

  # Each run adds a snapshot; source now has three.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/v1/snapshots?project=replicator-project" | jq --exit-status 'length == 3'

  # VM must still exist with all three snapshots on the target. The all-exclusive snapshot covers the
  # volumes too, and their snapshots travel with them, so the standby copies hold three each as well.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ntS | grep -xF 'v1,VIRTUAL-MACHINE,3'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/vm-blk/snapshots?project=replicator-project" | jq --exit-status 'length == 3'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/vm-fs/snapshots?project=replicator-project" | jq --exit-status 'length == 3'

  sub_test "Verify the replicated VM boots on the promoted standby with the leader's data"

  # The standby cannot start instances, so the roles are swapped first. The leader carries no
  # replica.cluster, hence the forced demote; the standby then passes promote validation on its own.
  LXD_DIR="${LXD_ONE_DIR}" lxc stop v1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force
  LXD_DIR="${LXD_TWO_DIR}" lxc project promote-replica replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc start v1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" waitInstanceReady v1 replicator-project
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc exec v1 --project replicator-project -- sha256sum /root/payload.bin)" = "${payload_sum}" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc exec v1 --project replicator-project -- sha256sum "${blk_dev}")" = "${blk_sum}" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc exec v1 --project replicator-project -- cat /mnt/marker)" = "run2" ]

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc delete v1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc delete v1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${vol_pool}" vm-blk --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${vol_pool}" vm-fs --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${vol_pool}" vm-blk --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${vol_pool}" vm-fs --project replicator-project
  teardown_replicator_volume_test
}

test_clustering_replicator_container() {
  # The volume pair helper wires the two clusters and creates "volpool" on both, which the custom
  # volume needs because a replicated volume must live on a pool of the same name on each side.
  local vol_pool
  setup_replicator_volume_test

  sub_test "Verify container replication carries the rootfs and the exclusive volume"

  # The VM scenario moves its root as a block volume and skips dir and lvm, so the rootfs of a container
  # is a different path: a filesystem volume that dir and lvm copy with rsync and the other backends send
  # as a stream. A running container with data on its rootfs covers that path on every backend, and the
  # refresh below carries a real delta through it. A container cannot carry a block volume, so only a
  # filesystem volume is attached, and it reaches the container as a bind mount rather than over virtiofs.
  # The checksum is compared once the copy starts on the standby.
  local payload_sum
  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c1 --device "${SMALL_ROOT_DISK}" --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${vol_pool}" ct-fs --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c1 fsdisk disk pool="${vol_pool}" source=ct-fs path=/mnt --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc start c1 --project replicator-project
  payload_sum="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'dd if=/dev/urandom of=/root/payload.bin bs=1M count=4 status=none && sync && sha256sum /root/payload.bin')"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo run1 > /mnt/marker && sync'

  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Container must appear on the target cluster with its snapshot (the first run snapshots unconditionally).
  # The volume travels inside its migration and comes out attached to the copy.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ntS | grep -xF 'c1,CONTAINER,1'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/ct-fs?project=replicator-project" \
    | jq --exit-status '.used_by == ["/1.0/instances/c1?project=replicator-project"]'

  sub_test "Verify container replication creates a snapshot"

  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Source now has two snapshots: one from the first run, one from this run.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 2'

  # Container and both snapshots must be on the target.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ntS | grep -xF 'c1,CONTAINER,2'

  sub_test "Verify idempotent second run for container replication"

  # Overwrite the payload and the marker so the refresh has a delta to carry, then run again without
  # deleting anything; this exercises the refresh (Refresh: true) path.
  payload_sum="$(LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'dd if=/dev/urandom of=/root/payload.bin bs=1M count=4 status=none && sync && sha256sum /root/payload.bin')"
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo run2 > /mnt/marker && sync'
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Operation must succeed. The volume travels inside the instance child, so the run has no volume children.
  local bulk_op
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.status == "Success" and .child_count == 3 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"

  # Each run adds a snapshot; source now has three.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 3'

  # Container must still exist with all three snapshots on the target. The all-exclusive snapshot covers
  # the volume too, and its snapshots travel with it, so the standby copy holds three as well.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ntS | grep -xF 'c1,CONTAINER,3'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/ct-fs/snapshots?project=replicator-project" | jq --exit-status 'length == 3'

  sub_test "Verify the replicated container starts on the promoted standby with the leader's data"

  # The standby cannot start instances, so the roles are swapped first. The leader carries no
  # replica.cluster, hence the forced demote; the standby then passes promote validation on its own.
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force
  LXD_DIR="${LXD_TWO_DIR}" lxc project promote-replica replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc start c1 --project replicator-project
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc exec c1 --project replicator-project -- sha256sum /root/payload.bin)" = "${payload_sum}" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc exec c1 --project replicator-project -- cat /mnt/marker)" = "run2" ]

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${vol_pool}" ct-fs --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${vol_pool}" ct-fs --project replicator-project
  teardown_replicator_volume_test
}

test_clustering_replicator_unclustered() {
  # Create two standalone LXD daemons.  Neither enables clustering so each
  # node's DB address remains the unclustered sentinel "0.0.0.0".  This
  # exercises the wildcard-address fallback that was added to make both
  # replicator run and replicator run --restore work against unclustered
  # standby clusters.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true

  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  # Both daemons are intentionally left unclustered (no lxc cluster enable).

  # Create projects on both.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  sub_test "Verify clear-replica resets a project's replica mode back to empty"

  LXD_DIR="${LXD_ONE_DIR}" lxc project create replica-state-project

  # New projects have no replica mode set.
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replica-state-project | jq --exit-status 'has("replica_mode") | not'

  # clear-replica is rejected when the project has no replica mode set.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project clear-replica replica-state-project 2>&1)" = 'Error: Project "replica-state-project" is not in a replica mode' ]

  # clear-replica resets the replica mode back to empty from leader mode.
  # --force is required: the project has no replicators, so it is not part of a replication topology.
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replica-state-project --force
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replica-state-project | jq --exit-status '.replica_mode == "leader"'
  LXD_DIR="${LXD_ONE_DIR}" lxc project clear-replica replica-state-project
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replica-state-project | jq --exit-status 'has("replica_mode") | not'

  # clear-replica resets the replica mode back to empty from standby mode, but only with --force:
  # clearing a standby drops the record of which cluster was replicating into it, which would
  # otherwise let the project be promoted under the weaker no-replica-mode rules.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replica-state-project --force
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replica-state-project | jq --exit-status '.replica_mode == "standby"'
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project clear-replica replica-state-project 2>&1)" = 'Error: Project "replica-state-project" is a standby replica, use --force to clear its replica mode' ]
  LXD_DIR="${LXD_ONE_DIR}" lxc project clear-replica replica-state-project --force
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replica-state-project | jq --exit-status 'has("replica_mode") | not'

  LXD_DIR="${LXD_ONE_DIR}" lxc project delete replica-state-project

  # Setup auth groups and cluster links so that promote validation can reach
  # the target project through the cluster-link identity.
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"

  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  # Configure replica project: LXD_ONE is leader, LXD_TWO is standby. Both sides set
  # replica.cluster so the direction can be reversed during a failover.
  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_two --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  # Setup storage on both clusters.
  local pool_one pool_two
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  pool_two="lxdtest-$(basename "${LXD_TWO_DIR}")"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  sub_test "Forward replication: unclustered leader replicates c1 and c2 to unclustered standby"

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc init --empty c2 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 6 and .status == "Success" and .child_count == 5 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'

  sub_test "Disaster: kill LXD_ONE and promote LXD_TWO to leader"

  kill_go_proc "$(< "${LXD_ONE_DIR}/lxd.pid")"

  # Wait for LXD_TWO to observe LXD_ONE as unreachable before promoting.
  local i link_info
  for i in $(seq 30); do
    link_info="$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster link info lxd_one 2>/dev/null || true)"
    if grep -qF 'UNREACHABLE' <<< "${link_info}"; then
      break
    fi

    sleep 1
  done

  grep -F 'UNREACHABLE' <<< "${link_info}"

  # promote-replica --force skips standby validation when the target is unreachable.
  LXD_DIR="${LXD_TWO_DIR}" lxc project promote-replica replicator-project --force
  # Create c3 on LXD_TWO (new leader) during the failover window.
  LXD_DIR="${LXD_TWO_DIR}" lxc init --empty c3 --project replicator-project -d "${SMALL_ROOT_DISK}"

  sub_test "Recovery: LXD_ONE comes back online; forward replicator run is rejected"

  # respawn_lxd calls lxd waitready so LXD_ONE is responsive on return.
  respawn_lxd "${LXD_ONE_DIR}" true

  # Wait for LXD_ONE to observe LXD_TWO as ACTIVE via the cluster link.
  for i in $(seq 30); do
    link_info="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_two 2>/dev/null || true)"
    if grep -qF 'ACTIVE' <<< "${link_info}"; then
      break
    fi

    sleep 1
  done

  grep -F 'ACTIVE' <<< "${link_info}"

  # LXD_ONE still has leader mode set; forward run must be rejected because LXD_TWO
  # (the target) is now also leader.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project 2>&1)" = 'Error: Project on the remote cluster must be in standby mode to run replicator' ]

  sub_test "Verify --restore is rejected when local instances are running"

  # No --force needed: replica.cluster is set on this side, so the leader may step down.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project
  # c1 is still running on LXD_ONE after respawn; --restore must be rejected.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project 2>&1)" = 'Error: Instance "c1" is running, stop all project instances before restoring' ]

  sub_test "Restore: unclustered standby LXD_ONE restores c1, c2, and c3 from LXD_TWO"

  # Stop c1 before restore; c2 is already stopped.
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force --project replicator-project
  # LXD_ONE is an unclustered standby (DB address = "0.0.0.0"). The restore path
  # must fall back to core.https_address rather than the sentinel address.
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query -X GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '([., (.children? // [])[]] | length) == 5 and .status == "Success" and .child_count == 4 and (all(.children[]; .status == "Success"))' <<< "${bulk_op}"
  # c1 and c2 are restored from LXD_TWO; c3 was created during failover and is also restored.
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c2,STOPPED'
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project -f csv -c ns | grep -xF 'c3,STOPPED'

  # Cleanup
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project

  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_link_unidirectional() {
  # Cluster A = LXD_ONE + LXD_TWO, Cluster B = LXD_THREE + LXD_FOUR.

  # Create first 2-node cluster (node1, node2).
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Create second 2-node cluster (node3, node4).
  spawn_lxd_and_bootstrap_cluster "dir" "" 3

  cert="$(cert_to_yaml "${LXD_THREE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 4 3 "${LXD_THREE_DIR}"

  sub_test "Check CLI validation for unidirectional flags"

  # --unidirectional and --public are mutually exclusive.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --unidirectional --public --remote-address 1.2.3.4:8443 2>&1)" = 'Error: if any flags in the group [unidirectional public] are set none of the others can be; [public unidirectional] were all set' ]

  # --unidirectional without --token must fail.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --unidirectional 2>&1)" = 'Error: --unidirectional requires --token' ]

  # --auth-group cannot be used with unidirectional links.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --unidirectional --token fake --auth-group mygroup 2>&1)" = 'Error: if any flags in the group [unidirectional auth-group] are set none of the others can be; [auth-group unidirectional] were all set' ]

  sub_test "Check unidirectional link token issuance only requires can_create_identities"

  # Create a fine-grained identity on Cluster B that can create identities but not cluster links.
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group create link-issuers
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group permission add link-issuers server can_create_identities
  issuer_token="$(LXD_DIR="${LXD_THREE_DIR}" lxc auth identity create tls/link-issuer --group link-issuers --quiet)"
  LXD_CONF_ISSUER="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${LXD_CONF_ISSUER}" gen_cert_and_key "client"
  LXD_CONF="${LXD_CONF_ISSUER}" lxc remote add cluster_b "${issuer_token}"

  # Bidirectional pending links still require can_create_cluster_links.
  if LXD_CONF="${LXD_CONF_ISSUER}" lxc cluster link create cluster_b:lxd_one --quiet; then
    echo "ERROR: bidirectional cluster link created without can_create_cluster_links" >&2
    exit 1
  fi

  sub_test "Check unidirectional link creation"

  # Cluster B issues a pending identity token via auth identity create.
  UNIDIRECTIONAL_TOKEN="$(LXD_CONF="${LXD_CONF_ISSUER}" lxc auth identity create cluster_b:cluster-link/lxd_one --quiet)"

  # Clean up the issuer identity on Cluster B.
  LXD_DIR="${LXD_THREE_DIR}" lxc auth identity delete tls/link-issuer
  LXD_DIR="${LXD_THREE_DIR}" lxc auth group delete link-issuers
  rm -rf "${LXD_CONF_ISSUER}"

  # Cluster A consumes the token and creates a unidirectional link to Cluster B.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_three --token "${UNIDIRECTIONAL_TOKEN}" --unidirectional

  # Cluster A should have the cluster link with no associated identity (unidirectional; A never authenticates to B).
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_three'
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link show lxd_three | grep -xF 'type: unidirectional'
  if LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -wF 'lxd_three'; then
    echo "ERROR: identity 'lxd_three' unexpectedly found on Cluster A" >&2
    exit 1
  fi

  # Cluster B should have an active identity for Cluster A but no cluster link record.
  LXD_DIR="${LXD_THREE_DIR}" lxc auth identity list --format csv | grep -vF '(pending)' | grep -wF 'Cluster link certificate'
  if LXD_DIR="${LXD_THREE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_one'; then
    echo "ERROR: cluster link 'lxd_one' unexpectedly found on Cluster B" >&2
    exit 1
  fi

  sub_test "Check unidirectional link: volatile.addresses populated on Cluster A"

  # Cluster A stores Cluster B's addresses in volatile.addresses so it can reach B.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_three volatile.addresses)" != "" ]

  sub_test "Check unidirectional link: Cluster B has no cluster link record"

  # Cluster B has no cluster link record for A; A's addresses are never persisted on B.
  if LXD_DIR="${LXD_THREE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_one'; then
    echo "ERROR: cluster link 'lxd_one' unexpectedly found on Cluster B" >&2
    exit 1
  fi

  sub_test "Check unidirectional link deletion"

  # Delete from Cluster A; only A's link row is removed. Cluster B retains its identity for A.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete lxd_three
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_three'; then
    echo "ERROR: cluster link 'lxd_three' unexpectedly found on Cluster A after deletion" >&2
    exit 1
  fi

  # Cluster B retains its identity after Cluster A's side is deleted.
  LXD_DIR="${LXD_THREE_DIR}" lxc auth identity list --format csv | grep -vF '(pending)' | grep -wF 'Cluster link certificate'

  # Delete B's identity for A to fully revoke access; B has no cluster link row to delete.
  LXD_DIR="${LXD_THREE_DIR}" lxc auth identity delete cluster-link/lxd_one
  if LXD_DIR="${LXD_THREE_DIR}" lxc auth identity list --format csv | grep -wF 'Cluster link certificate'; then
    echo "ERROR: cluster link certificate unexpectedly found on Cluster B after deletion" >&2
    exit 1
  fi

  # Cleanup.
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_link_public() {
  # A syntactically valid fingerprint that never matches a real certificate.
  wrong_fingerprint="$(printf 'a%.0s' $(seq 64))"

  # Cluster A = LXD_ONE + LXD_TWO, Cluster B = LXD_THREE + LXD_FOUR.
  # Public links are created on A alone; B is never contacted beyond the initial certificate fetch.

  # Create first 2-node cluster (node1, node2).
  spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Create second 2-node cluster (node3, node4).
  spawn_lxd_and_bootstrap_cluster "dir" "" 3

  cert="$(cert_to_yaml "${LXD_THREE_DIR}/cluster.crt")"
  spawn_lxd_and_join_cluster "${cert}" 4 3 "${LXD_THREE_DIR}"

  LXD_B_ADDR="$(LXD_DIR="${LXD_THREE_DIR}" lxc config get core.https_address)"
  # Same address without the port, for the canonicalization check below.
  LXD_B_HOST="${LXD_B_ADDR%:*}"

  sub_test "Check CLI validation for public flags"

  # --public requires --remote-address, and vice versa. Both directions are enforced by cobra.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --public 2>&1)" = 'Error: if any flags in the group [public remote-address] are set they must all be set; missing [remote-address]' ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --remote-address "${LXD_B_ADDR}" 2>&1)" = 'Error: if any flags in the group [public remote-address] are set they must all be set; missing [public]' ]

  # Public links create no identity, so auth groups are meaningless for them.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --public --remote-address "${LXD_B_ADDR}" --auth-group mygroup 2>&1)" = 'Error: if any flags in the group [public auth-group] are set none of the others can be; [auth-group public] were all set' ]

  # Public links use no token; accepting one would silently ignore it.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create foo --public --remote-address "${LXD_B_ADDR}" --token fake 2>&1)" = 'Error: if any flags in the group [public token] are set none of the others can be; [public token] were all set' ]

  sub_test "Check pending creation rejected for public type without remote_address"

  # Directly calling the API with type=public and a name but no
  # remote_address must be rejected.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data '{"name":"bad-link","type":"public"}' 2>&1)" = 'Error: Public cluster links require remote_address' ]

  # Ensure no link was created.
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'bad-link'; then
    echo "ERROR: cluster link 'bad-link' unexpectedly created for pending public request" >&2
    exit 1
  fi

  sub_test "Check confirming a public link with no matching pending link is rejected"

  # The fingerprint is compared against the pending link's own certificate, so its value is
  # irrelevant here: no link named "no-such-link" exists to look up.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"no-such-link\",\"type\":\"public\",\"fingerprint\":\"${wrong_fingerprint}\"}" 2>&1)" = 'Error: Failed loading pending cluster link "no-such-link": Failed loading cluster link: Cluster link not found' ]

  sub_test "Check public link: certificate rejection"

  # Responding 'n' to the fingerprint prompt must abort link creation.
  # Use 2>&1 >/dev/null to capture only stderr (the error message), discarding the interactive prompt on stdout.
  [ "$(printf 'n\n' | CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --public --remote-address "${LXD_B_ADDR}" 2>&1 >/dev/null)" = 'Error: Remote cluster certificate NACKed by user' ]
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_b'; then
    echo "ERROR: cluster link 'lxd_b' unexpectedly found on A after certificate rejection" >&2
    exit 1
  fi

  # A wrong fingerprint of the right length must fail immediately rather than re-prompting, so
  # scripts feeding a stale fingerprint cannot hang.
  [ "$(printf '%s\n' "${wrong_fingerprint}" | CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --public --remote-address "${LXD_B_ADDR}" 2>&1 >/dev/null)" = 'Error: The provided fingerprint does not match the remote cluster certificate fingerprint' ]
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_b'; then
    echo "ERROR: cluster link 'lxd_b' unexpectedly found on A after fingerprint mismatch" >&2
    exit 1
  fi

  # Losing stdin entirely must also clean up the pending link rather than orphaning it.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --public --remote-address "${LXD_B_ADDR}" < /dev/null || false
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_b'; then
    echo "ERROR: cluster link 'lxd_b' unexpectedly left pending on A after stdin EOF" >&2
    exit 1
  fi

  sub_test "Check caller-supplied volatile keys are ignored when creating a pending link"

  # A caller-set volatile.addresses would otherwise make the pending link look already confirmed,
  # leaving it impossible to confirm and only deletable.
  pending="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"volatile_link\",\"type\":\"public\",\"remote_address\":\"${LXD_B_ADDR}\",\"config\":{\"volatile.addresses\":\"1.2.3.4:8443\"}}")"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get volatile_link volatile.addresses || echo fail)" = "" ]

  # The link is still confirmable, proving the injected key did not brick it. Feed back the
  # fingerprint the server actually returned rather than assuming which certificate the remote
  # presents.
  fingerprint="$(echo "${pending}" | jq --exit-status --raw-output '.fingerprint')"
  LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"volatile_link\",\"type\":\"public\",\"fingerprint\":\"${fingerprint}\"}" > /dev/null
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get volatile_link volatile.addresses)" = "${LXD_B_ADDR}" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete volatile_link

  sub_test "Check re-running the pending phase refreshes an unconfirmed link"

  # A caller interrupted at the confirmation prompt must be able to simply retry rather than
  # hitting a unique name conflict on a link they cannot see a way to clean up.
  LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"retry_link\",\"type\":\"public\",\"remote_address\":\"${LXD_B_ADDR}\"}" > /dev/null
  LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"retry_link\",\"type\":\"public\",\"remote_address\":\"${LXD_B_ADDR}\"}" > /dev/null
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete retry_link

  sub_test "Check confirming a public link with a mismatched certificate is rejected"

  # Create a pending public link directly via the API (bypassing the CLI) so we can attempt
  # confirming with a certificate that does not match what was actually fetched.
  LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"mismatch_link\",\"type\":\"public\",\"remote_address\":\"${LXD_B_ADDR}\"}" > /dev/null

  # Attempt to confirm with a fingerprint that is not the one returned for this link.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"mismatch_link\",\"type\":\"public\",\"fingerprint\":\"${wrong_fingerprint}\"}" 2>&1)" = 'Error: Certificate fingerprint does not match the fingerprint returned when the pending cluster link was created' ]

  # The link must remain pending: no volatile.addresses set, so it's still inert.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get mismatch_link volatile.addresses || echo fail)" = "" ]

  # Clean up the still-pending link.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete mismatch_link

  sub_test "Check confirm rejects a resubmitted remote address and pins the verified one"

  # remote_address belongs to the pending phase only. Confirming always pins the address the
  # server fetched and verified, so an address sent here must be rejected rather than silently
  # ignored, which would let a caller believe they chose the address that gets pinned.
  pending="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"address_link\",\"type\":\"public\",\"remote_address\":\"${LXD_B_ADDR}\"}")"
  fingerprint="$(echo "${pending}" | jq --exit-status --raw-output '.fingerprint')"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"address_link\",\"type\":\"public\",\"remote_address\":\"192.0.2.1:8443\",\"fingerprint\":\"${fingerprint}\"}" 2>&1)" = 'Error: Remote address cannot be set when confirming a pending public cluster link' ]

  # The rejection must leave the link pending rather than half-confirmed.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get address_link volatile.addresses || echo fail)" = "" ]

  # Confirming without an address succeeds and pins the address verified during the pending phase.
  LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"address_link\",\"type\":\"public\",\"fingerprint\":\"${fingerprint}\"}" > /dev/null
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get address_link volatile.addresses)" = "${LXD_B_ADDR}" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete address_link

  sub_test "Check a port-less remote address is canonicalized before being pinned"

  # cluster.ConnectCluster does not default the port, so an address pinned without one would
  # silently connect to :443 and never reach the remote cluster.
  printf 'y\n' | LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create noport_link --public --remote-address "${LXD_B_HOST}"
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get noport_link volatile.addresses)" = "${LXD_B_HOST}:8443" ]
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete noport_link

  sub_test "Check public link creation"

  # Responding 'y' to the fingerprint prompt creates the link on A only.
  printf 'y\n' | LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_b --public --remote-address "${LXD_B_ADDR}"

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_b'
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link show lxd_b | grep -xF 'type: public'

  # Both pending keys are cleared once confirmed; only volatile.addresses remains.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_b volatile.pending_certificate || echo fail)" = "" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_b volatile.pending_address || echo fail)" = "" ]
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link get lxd_b volatile.addresses)" = "${LXD_B_ADDR}" ]

  # B must have no knowledge of this link. No name is ever sent to B (it is contacted only for the
  # TLS handshake), so assert its link list is empty rather than probing for a particular name.
  [ "$(LXD_DIR="${LXD_THREE_DIR}" lxc cluster link list --format csv || echo fail)" = "" ]

  if LXD_DIR="${LXD_THREE_DIR}" lxc auth identity list --format csv | grep -wF 'Cluster link certificate'; then
    echo "ERROR: cluster link certificate unexpectedly found on B" >&2
    exit 1
  fi

  # No identity should exist on A either.
  if LXD_DIR="${LXD_ONE_DIR}" lxc auth identity list --format csv | grep -wF 'Cluster link certificate'; then
    echo "ERROR: cluster link certificate unexpectedly found on A" >&2
    exit 1
  fi

  sub_test "Check confirming an already-confirmed public link is rejected"

  # lxd_b is already confirmed above; resubmitting a confirm request must fail with a conflict
  # rather than silently re-pinning a (possibly different) certificate.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"lxd_b\",\"type\":\"public\",\"fingerprint\":\"${wrong_fingerprint}\"}" 2>&1)" = 'Error: Cluster link "lxd_b" has already been confirmed' ]

  # Re-running the pending phase against a confirmed link must conflict too, rather than
  # resetting it to pending.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST /1.0/cluster/links --data "{\"name\":\"lxd_b\",\"type\":\"public\",\"remote_address\":\"${LXD_B_ADDR}\"}" 2>&1)" = 'Error: Cluster link "lxd_b" has already been confirmed' ]

  sub_test "Check public link: link state reachable"

  # This is a real request over the link: 'cluster link info' dials each member address using the
  # public connection args. Public links present no client certificate, so the remote sees an
  # untrusted connection and the expected state is UNAUTHENTICATED (reachable but not trusted),
  # not ACTIVE.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_b | grep -wF 'UNAUTHENTICATED'

  sub_test "Check public links are rejected by replicators and project replication"

  # Public links present no client certificate, so B cannot authenticate the connection.
  # Replication needs authenticated access and must reject the link up front.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replica-public-project
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_b --project replica-public-project 2>&1)" = 'Error: Invalid value for replicator configuration key "cluster": Cluster link "lxd_b" is of type "public", which cannot be used for replication' ]

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project set replica-public-project replica.cluster=lxd_b 2>&1)" = 'Error: Invalid project configuration key "replica.cluster" value: Cluster link "lxd_b" is of type "public", which cannot be used for replication' ]

  LXD_DIR="${LXD_ONE_DIR}" lxc project delete replica-public-project

  sub_test "Check public link deletion"

  # Deleting the link on A should succeed without any identity cleanup.
  LXD_DIR="${LXD_ONE_DIR}" lxc cluster link delete lxd_b
  if LXD_DIR="${LXD_ONE_DIR}" lxc cluster link list --format csv | grep -wF 'lxd_b'; then
    echo "ERROR: cluster link 'lxd_b' unexpectedly found on A after deletion" >&2
    exit 1
  fi

  # Cleanup.
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_FOUR_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_FOUR_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}

test_clustering_acme() {
  echo "==> Setting up clustering ACME test"

  # Set up the clustering bridge (100.64.1.1/16)
  setup_clustering_bridge

  # Start mini-acme on the bridge IP so it's reachable from all cluster nodes.
  local ACME_DOMAIN="lxd$$.example.com"

  # Syntax: spawn_acme <validation-addr> <listen-addr>
  # - Listen on bridge IP (100.64.1.1) accessible from all cluster nodes
  # - Validate against node1 (100.64.1.101:8443) since it is the leader
  # - Advertise bridge IP in ACME directory URLs
  spawn_acme "100.64.1.101:8443" "100.64.1.1"

  local ACME_PORT
  ACME_PORT="$(< "${TEST_DIR}/acme.port")"

  sub_test "Bootstrap cluster with ACME CA certificate"

  echo "Create cluster with 3 nodes."
  LEGO_CA_CERTIFICATES="${TEST_DIR}/mini-acme-ca.crt" spawn_lxd_and_bootstrap_cluster

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  LEGO_CA_CERTIFICATES="${TEST_DIR}/mini-acme-ca.crt" spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  # Spawn a third node
  LEGO_CA_CERTIFICATES="${TEST_DIR}/mini-acme-ca.crt" spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  sub_test "Configure ACME on cluster node"

  # Configure ACME to use mini-acme server. Use LXD_TWO (leader is LXD_ONE) to update the config so that we test config
  # forwarding and updating of certificates across the cluster.
  LXD_DIR="${LXD_TWO_DIR}" lxc config set \
    acme.agree_tos=true \
    acme.ca_url="https://100.64.1.1:${ACME_PORT}/directory" \
    acme.domain="${ACME_DOMAIN}" \
    acme.email="coyote@acme.example.com"

  sub_test "Verify ACME certificate is served"

  # Verify all members are using the ACME certificate
  for i in $(seq 3); do
    success=0
    for _ in $(seq 10); do
      # Use --resolve to map domain to the cluster node IP.
      if curl -s --cacert "${TEST_DIR}/mini-acme-ca.crt" --resolve "${ACME_DOMAIN}:8443:100.64.1.10${i}" -o /dev/null "https://${ACME_DOMAIN}:8443/"; then
        success=1
        break
      fi

      sleep 0.3
    done

    if [ "${success}" = 0 ]; then
      echo "Failed verifying ACME certificate on member ${i}"
      false
    fi
  done

  # Cleanup
  echo "==> Cleaning up clustering ACME test"

  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"

  kill_acme
}

test_clustering_durable_operations() {
  spawn_lxd_and_bootstrap_cluster
  echo "Launched member 1"

  local cert
  cert="$(cert_to_yaml "${LXD_ONE_DIR}/cluster.crt")"

  # Spawn a second node
  spawn_lxd_and_join_cluster "${cert}" 2 1 "${LXD_ONE_DIR}"

  echo "Launched member 2"

  # Spawn a third node
  spawn_lxd_and_join_cluster "${cert}" 3 1 "${LXD_ONE_DIR}"

  echo "Launched member 3"

  # Spawn a fourth node, this will be a non-voter, stand-by node.
  spawn_lxd_and_join_cluster "${cert}" 4 1 "${LXD_ONE_DIR}"

  echo "Launched member 4"

  LXD_DIR="${LXD_TWO_DIR}" lxc cluster list
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster list | grep -wFc "database-standby")" = "1" ]

  # Set the offline threshold to the minimum allowed value
  LXD_DIR="${LXD_ONE_DIR}" lxc config set cluster.offline_threshold=11

  sub_test "Durable operation moves to leader when member is killed"

  # Spawn a durable operation on node 2 and sleep to ensure it starts.
  # At the moment we know that node1 is the leader because it is the member that was bootstrapped.
  operation_id="$(LXD_DIR="${LXD_TWO_DIR}" lxd_durable_wait_operation "12s")"
  sleep 1

  # Kill the second node.
  kill_go_proc "$(< "${LXD_TWO_DIR}/lxd.pid")"
  echo "Stopped member 2"

  # Wait for the operation to succeed. In this time it will have moved to the leader.
  succeeded=0
  for i in $(seq 60); do
    if LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/operations/${operation_id}" | jq --exit-status '.status == "Success" and .location == "node1"'; then
      succeeded=1
      break
    fi

    sleep 1
  done

  if [ "${succeeded}" = 0 ]; then
    echo "Durable operation did not move to the leader"
    false
  fi

  # Respawn the second node.
  echo "Respawning cluster member 2..."
  respawn_lxd_cluster_member "${ns2}" "${LXD_TWO_DIR}"

  echo "Started member 2"

  # Wait for node2 to be detected as back online.
  for _ in $(seq 20); do
    if [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/cluster/members/node2 | jq --exit-status -r '.status')" = 'Online' ]; then
      break
    fi

    sleep 1
  done

  echo "Member 2 is online"

  sub_test "Durable operation restarts on new leader when current leader is killed"

  # Spawn a durable operation on the leader and sleep to ensure it starts
  operation_id="$(LXD_DIR="${LXD_ONE_DIR}" lxd_durable_wait_operation "12s")"
  sleep 1

  # Shutdown the leader.
  kill_go_proc "$(< "${LXD_ONE_DIR}/lxd.pid")"
  echo "Stopped leader (member 1)"

  # Wait for the operation to succeed. In this time leader election should occur and the operation should restart on the new leader.
  succeeded=0
  for i in $(seq 60); do
    leader="$(lxd_leader_name "${LXD_TWO_DIR}")"
    if LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/operations/${operation_id}" | jq --exit-status '.status == "Success" and .location == "'"${leader}"'"'; then
      succeeded=1
      break
    fi

    sleep 1
  done

  if [ "${succeeded}" = 0 ]; then
    echo "Durable operation was not restarted on the newly elected leader"
    false
  fi

  echo "Respawning member 1"
  respawn_lxd_cluster_member "${ns1}" "${LXD_ONE_DIR}"
  echo "Started member 1"

  # Wait for previous leader to be detected as back online.
  for _ in $(seq 20); do
    if [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/cluster/members/node1 | jq --exit-status -r '.status')" = 'Online' ]; then
      break
    fi

    sleep 1
  done

  echo "Member 1 is now online"

  sub_test "Durable operation moves to leader when non-leader member is network partitioned"

  # Spawn a durable operation on a non-leader node.
  # We know that node1 is not the leader because it has just respawned and rejoined.
  operation_id="$(LXD_DIR="${LXD_ONE_DIR}" lxd_durable_wait_operation "12s")"
  sleep 1

  # Partition the node from the network by blocking traffic on port 8443 (cluster HTTPS port)
  echo "Partitioning node1 from network"
  ip netns exec "${ns1}" iptables -A INPUT -p tcp --dport 8443 -j DROP
  ip netns exec "${ns1}" iptables -A OUTPUT -p tcp --sport 8443 -j DROP

  # Wait for the operation to succeed on the leader
  succeeded=0
  for i in $(seq 60); do
    leader="$(lxd_leader_name "${LXD_ONE_DIR}")"
    # Query from a non-partitioned node
    if LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/operations/${operation_id}" | jq --exit-status '.status == "Success" and .location == "'"${leader}"'"'; then
      succeeded=1
      break
    fi

    sleep 1
  done

  if [ "${succeeded}" = 0 ]; then
    echo "Durable operation did not move to the leader after network partition"
    # Clean up partition before failing
    ip netns exec "${ns1}" iptables -F || true
    false
  fi

  # Verify the operation was cancelled on the partitioned node by checking it's not in the local operations list
  # Note: We cannot query the partitioned node's API due to the partition, so we'll verify after removing partition

  # Remove the network partition
  echo "Removing network partition"
  ip netns exec "${ns1}" iptables -F

  # Wait for partitioned member to be detected as back online.
  for _ in $(seq 20); do
    if [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc query /1.0/cluster/members/node1 | jq --exit-status -r '.status')" = 'Online' ]; then
      break
    fi

    sleep 1
  done

  sub_test "Durable operation restarts on new leader when current leader is partitioned from the network"

  # Spawn a durable operation on the current leader.
  # We don't know who the leader is, so find it first.
  leader_name="$(lxd_leader_name "${LXD_ONE_DIR}")"
  leader_dir="$(lxd_dir_from_name "${leader_name}")"
  leader_ns="${bridge}${leader_name#node}"
  operation_id="$(LXD_DIR="${leader_dir}" lxd_durable_wait_operation "12s")"
  sleep 1

  # Partition the node from the network by blocking traffic on port 8443 (cluster HTTPS port)
  echo "Partitioning ${leader_name} from network"
  ip netns exec "${leader_ns}" iptables -A INPUT -p tcp --dport 8443 -j DROP
  ip netns exec "${leader_ns}" iptables -A OUTPUT -p tcp --sport 8443 -j DROP

  # Wait for the operation to succeed on the leader
  succeeded=0
  for i in $(seq 60); do
    leader="$(lxd_leader_name "${LXD_ONE_DIR}")"
    # Query from a non-partitioned node
    if LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/operations/${operation_id}" | jq --exit-status '.status == "Success" and .location == "'"${leader}"'"'; then
      succeeded=1
      break
    fi

    sleep 1
  done

  if [ "${succeeded}" = 0 ]; then
    echo "Durable operation did not move to the new leader after the previous leader was partitioned from the network"
    # Clean up partition before failing
    ip netns exec "${leader_ns}" iptables -F || true
    false
  fi

  # Verify the operation was cancelled on the partitioned node by checking it's not in the local operations list
  # Note: We cannot query the partitioned node's API due to the partition, so we'll verify after removing partition

  # Remove the network partition
  echo "Removing network partition"
  ip netns exec "${leader_ns}" iptables -F

  # Wait for partitioned member to be detected as back online.
  for _ in $(seq 20); do
    if [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/cluster/members/${leader_name}" | jq --exit-status -r '.status')" = 'Online' ]; then
      break
    fi

    sleep 1
  done

  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown
  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_THREE_DIR}" lxd shutdown
  LXD_DIR="${LXD_FOUR_DIR}" lxd shutdown

  rm -f "${LXD_ONE_DIR}/unix.socket"
  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_THREE_DIR}/unix.socket"
  rm -f "${LXD_FOUR_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_THREE_DIR}"
  kill_lxd "${LXD_FOUR_DIR}"
}

test_clustering_replicator_volumes() {
  # Wiring up the leader and standby cluster pair dominates the runtime, so both
  # scenarios share a single pair that is set up once. Each scenario removes the
  # instances and volumes it creates so the next one starts from a clean project.
  local vol_pool
  setup_replicator_volume_test

  _clustering_replicator_volume_forward

  # The restore scenario swaps the leader and standby roles, so it must run last.
  _clustering_replicator_volume_restore

  teardown_replicator_volume_test
}

_clustering_replicator_volume_forward() {
  sub_test "Exclusively attached volume replicates inside its instance migration with the crash-consistent snapshot"

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${vol_pool}" excl-vol --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c1 datadisk disk pool="${vol_pool}" source=excl-vol path=/mnt --project replicator-project

  # A marker written before the run proves the volume data travels, not only the volume record. The
  # standby cannot start the instance, so the volume is exported there and the marker read from the tarball.
  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo run1 > /mnt/marker'
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Both the instance and the exclusive volume must appear on the standby, with the volume
  # attached to the replicated instance.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/excl-vol?project=replicator-project" \
    | jq --exit-status '.name == "excl-vol" and .used_by == ["/1.0/instances/c1?project=replicator-project"]'
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume export "${vol_pool}" excl-vol "${TEST_DIR}/excl-vol.tar.gz" --project replicator-project
  [ "$(tar -xOf "${TEST_DIR}/excl-vol.tar.gz" backup/volume/marker)" = "run1" ]

  # The instance's all-exclusive snapshot covers excl-vol, so both hold exactly one snapshot on
  # the leader, and the volume snapshot travels with the volume so the standby holds it too.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 1'
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/excl-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 1'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/excl-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 1'

  # The volume travels inside the instance's forward child, so the run has no volume children:
  # one snapshot and one forward child for c1 plus the finalize child.
  local bulk_op
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' \
    | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '
    .status == "Success"
    and .child_count == 3
    and (all(.children[]; .status == "Success"))
    and ([.children[] | select(.description == "Snapshotting instance for replication")] | length) == 1
    and ([.children[] | select(.description == "Replicating instance")] | length) == 1
  ' <<< "${bulk_op}"

  sub_test "Second run refreshes the volume and carries only the new snapshot"

  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo run2 > /mnt/marker'
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/excl-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 2'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/excl-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 2'
  # The refresh has to carry the changed data, not only the new snapshot.
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume export "${vol_pool}" excl-vol "${TEST_DIR}/excl-vol.tar.gz" --project replicator-project
  [ "$(tar -xOf "${TEST_DIR}/excl-vol.tar.gz" backup/volume/marker)" = "run2" ]
  rm -f "${TEST_DIR}/excl-vol.tar.gz"

  sub_test "Volume attached through a profile is refused until the standby profile carries the device"

  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${vol_pool}" prof-vol --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile create volprofile --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add volprofile profdisk disk pool="${vol_pool}" source=prof-vol path=/prof --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile add c1 volprofile --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile create volprofile --project replicator-project

  # Set a key on the leader to detect its config leaking to the standby copy.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 user.leader-change=1 --project replicator-project

  # c1 alone uses prof-vol, so it is exclusive and the leader lists it in the index header. The standby's
  # copy of the profile has no device for it, so nothing in c1's effective config there references the
  # volume and the migration is refused at the header, before any data moves.
  ! LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project || false
  ! LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show "${vol_pool}" prof-vol --project replicator-project || false
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' \
    | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '
    [.children[] | select(.description == "Replicating instance")]
    | length == 1 and all(.status == "Failure" and (.err | test("no device of the instance or its profiles on the target references it")))
  ' <<< "${bulk_op}"

  # The refused run leaves the standby copy without the new key and profile.
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/instances/c1?project=replicator-project" \
    | jq --exit-status '(.config | has("user.leader-change") | not) and .profiles == ["default"]'

  # A profile device validates against an existing volume, so the standby is prepared by creating the
  # volume first and then adding the device. The run then refreshes the empty volume from the leader, with
  # its snapshots, and c1 reaches it through the profile rather than through a leftover local device.
  # The refused run had already taken its snapshot before the migration was turned away, and a snapshot is
  # kept on failure because it is the leader's rollback point. So the leader holds two snapshots of prof-vol
  # by now and the refresh carries both.
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume create "${vol_pool}" prof-vol --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add volprofile profdisk disk pool="${vol_pool}" source=prof-vol path=/prof --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/instances/c1?project=replicator-project" \
    | jq --exit-status '.expanded_devices.profdisk.source == "prof-vol" and (.devices | has("profdisk") | not) and .config["user.leader-change"] == "1" and .profiles == ["default", "volprofile"]'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/prof-vol?project=replicator-project" \
    | jq --exit-status '.used_by == ["/1.0/profiles/volprofile?project=replicator-project"]'
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/prof-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 2'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/prof-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 2'
  replicator_info="$(LXD_DIR="${LXD_ONE_DIR}" lxc replicator info my-replicator --project replicator-project)"
  grep -F 'prof-vol' <<< "${replicator_info}"

  sub_test "Refresh that fails after the transfer started keeps the received config"

  # Only dir exposes the standby rootfs as a directory, so a read-only bind mount can fail the write after
  # the header is accepted. The new file gives the refresh something to write.
  if [ "$(storage_backend "${LXD_TWO_DIR}")" = "dir" ]; then
    local standby_rootfs run_rc
    standby_rootfs="${LXD_TWO_DIR}/storage-pools/lxdtest-$(basename "${LXD_TWO_DIR}")/containers/replicator-project_c1/rootfs"
    LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 user.leader-change=2 --project replicator-project
    LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo changed > /root/changed'
    mount --bind "${standby_rootfs}" "${standby_rootfs}"
    mount -o remount,bind,ro "${standby_rootfs}"
    # Unmount before checking the outcome, so a failure does not leave the rootfs read-only.
    run_rc=0
    LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project || run_rc=$?
    umount "${standby_rootfs}"
    if [ "${run_rc}" = "0" ]; then
      echo "ERROR: replicator run succeeded with a read-only standby rootfs"
      exit 1
    fi

    # Data had started moving, so the copy keeps the leader's key and the standby's operation says why.
    LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/instances/c1?project=replicator-project" \
      | jq --exit-status '.config["user.leader-change"] == "2"'
    LXD_DIR="${LXD_TWO_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' \
      | jq --exit-status '[.. | objects | select(.description == "Creating instance")] | max_by(.created_at) | .status == "Failure" and (.err | test("configuration was not restored")) and (.err | test("transfer had started"))'

    # The leader's operation says the transfer had started.
    LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' \
      | jq --exit-status '
        [.. | objects | select(.description == "Running replicator")] | max_by(.created_at)
        | [.children[] | select(.description == "Replicating instance")]
        | length == 1 and all(.status == "Failure" and (.err | test("transfer had started")))
      '

    # The next run refreshes the copy.
    LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  fi

  LXD_DIR="${LXD_ONE_DIR}" lxc profile remove c1 volprofile --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile remove c1 volprofile --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile delete volprofile --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile delete volprofile --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${vol_pool}" prof-vol --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${vol_pool}" prof-vol --project replicator-project

  sub_test "Migration request rejects an unknown disk volumes mode"

  local query_err
  query_err="$(! CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc query --request POST --data '{"migration": true, "disk_volumes_mode": "bogus"}' "/1.0/instances/c1?project=replicator-project" 2>&1 || echo fail)"
  grep -F 'Invalid disk volumes mode "bogus"' <<< "${query_err}"

  # Cleanup
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 --force --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${vol_pool}" excl-vol --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${vol_pool}" excl-vol --project replicator-project
}

_clustering_replicator_volume_restore() {
  sub_test "Initial replication: replicate an instance with an exclusive volume to LXD_TWO"

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc launch testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${vol_pool}" replicated-vol --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c1 datadisk disk pool="${vol_pool}" source=replicated-vol path=/mnt --project replicator-project

  LXD_DIR="${LXD_ONE_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo before > /mnt/marker'
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project

  # Both the instance and the volume must be on LXD_TWO.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/replicated-vol?project=replicator-project" \
    | jq --exit-status '.name == "replicated-vol"'

  sub_test "Disaster: kill LXD_ONE and promote LXD_TWO to leader"

  kill_go_proc "$(< "${LXD_ONE_DIR}/lxd.pid")"

  # Wait for LXD_TWO to observe LXD_ONE as unreachable before promoting.
  local i link_info
  for i in $(seq 30); do
    if link_info="$(LXD_DIR="${LXD_TWO_DIR}" lxc cluster link info lxd_one)" && grep -qF 'UNREACHABLE' <<< "${link_info}"; then
      break
    fi

    sleep 1
  done

  grep -F 'UNREACHABLE' <<< "${link_info}"

  LXD_DIR="${LXD_TWO_DIR}" lxc project promote-replica replicator-project --force

  # The promoted copy can run, so the data that arrived with the volume is checked from inside the
  # instance, and the marker is changed so the restore has data of its own to bring back.
  LXD_DIR="${LXD_TWO_DIR}" lxc start c1 --project replicator-project
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc exec c1 --project replicator-project -- cat /mnt/marker)" = "before" ]
  LXD_DIR="${LXD_TWO_DIR}" lxc exec c1 --project replicator-project -- sh -c 'echo after-failover > /mnt/marker'
  LXD_DIR="${LXD_TWO_DIR}" lxc stop c1 --force --project replicator-project

  # Snapshot the volume on the new leader so the restore has something to bring back.
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume snapshot "${vol_pool}" replicated-vol --project replicator-project

  sub_test "Recovery: LXD_ONE comes back online as standby and restores the instance with its volume from LXD_TWO"

  local cluster_state
  respawn_lxd "${LXD_ONE_DIR}" true

  # Wait for the local one-member cluster to settle after restart.
  for i in $(seq 30); do
    if cluster_state="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster list)" && grep -qwF "node1" <<< "${cluster_state}"; then
      break
    fi

    sleep 1
  done

  grep -wF "node1" <<< "${cluster_state}"

  # Wait for the cluster link to LXD_TWO to become active again.
  for i in $(seq 30); do
    if link_info="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link info lxd_two)" && grep -qF 'ACTIVE' <<< "${link_info}"; then
      break
    fi

    sleep 1
  done

  grep -F 'ACTIVE' <<< "${link_info}"

  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project --force
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project

  # The volume comes back inside the instance refresh and carries the snapshot taken on LXD_TWO
  # after the failover, on top of the one from the initial replication.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/storage-pools/${vol_pool}/volumes/custom/replicated-vol/snapshots?project=replicator-project" \
    | jq --exit-status 'length == 2'
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume export "${vol_pool}" replicated-vol "${TEST_DIR}/replicated-vol.tar.gz" --project replicator-project
  [ "$(tar -xOf "${TEST_DIR}/replicated-vol.tar.gz" backup/volume/marker)" = "after-failover" ]
  rm -f "${TEST_DIR}/replicated-vol.tar.gz"

  # The restore run produced one instance child (c1) and the finalize child, all successful.
  local bulk_op
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' \
    | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '
    .status == "Success"
    and .child_count == 2
    and ([.children[] | select(.description == "Restoring replicated instance")] | length) == 1
    and (all(.children[]; .status == "Success"))
  ' <<< "${bulk_op}"

  # Cleanup
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 --force --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${vol_pool}" replicated-vol --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${vol_pool}" replicated-vol --project replicator-project
}

test_clustering_replicator_ceph_mirror() {
  # The suite runs each backend in turn and, under random, every spawned daemon draws its own. The
  # guard reads the backend of the current run so the two daemons cannot end up on different ones.
  # shellcheck disable=SC2153
  if [ "${LXD_BACKEND}" != "ceph" ]; then
    echo "==> SKIP: Ceph RBD mirroring needs the ceph backend"
    return
  fi

  # Two standalone clustered LXD daemons on the one MicroCeph cluster CI provides. Enrollment and the
  # trigger act on the images for real; nothing replays them, so the run fails at the confirm.
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ONE_DIR}" true
  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_TWO_DIR}" true

  LXD_DIR="${LXD_ONE_DIR}" lxc cluster enable node1
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster enable node2
  LXD_DIR="${LXD_ONE_DIR}" lxc project create replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project create replicator-project

  LXD_DIR="${LXD_ONE_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_ONE_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_ONE_TRUST_TOKEN="$(LXD_DIR="${LXD_ONE_DIR}" lxc cluster link create lxd_two --quiet --auth-group replicator-group)"
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group create replicator-group
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project operator
  LXD_DIR="${LXD_TWO_DIR}" lxc auth group permission add replicator-group project replicator-project can_edit
  LXD_DIR="${LXD_TWO_DIR}" lxc cluster link create lxd_one --token "${LXD_ONE_TRUST_TOKEN}" --auth-group replicator-group

  LXD_DIR="${LXD_TWO_DIR}" lxc project set replicator-project replica.cluster=lxd_one
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator create my-replicator cluster=lxd_two --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project

  local pool_one pool_two osd_pool_one peer_uuid
  pool_one="lxdtest-$(basename "${LXD_ONE_DIR}")"
  # The transferred records name the pool of an attached volume, so the standby's pool has the same
  # name as the leader's, as it would across two sites. Both daemons use one Ceph cluster here, so
  # it gets its own OSD pool.
  pool_two="${pool_one}"
  LXD_DIR="${LXD_TWO_DIR}" lxc storage create "${pool_two}" ceph "ceph.osd.pool_name=lxdtest-$(basename "${LXD_TWO_DIR}")-mirror"
  osd_pool_one="$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get "${pool_one}" ceph.osd.pool_name)"
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device add default root disk path="/" pool="${pool_one}" --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device add default root disk path="/" pool="${pool_two}" --project replicator-project

  sub_test "A mirrored project pushes its records and fails the run when the peer never replays"

  # Image mode is the only mode the replicator supports. A registered rx-tx peer is what lets Ceph accept
  # a mirror snapshot; no rbd-mirror daemon runs here, so the peer never reports a replay.
  rbd mirror pool enable "${osd_pool_one}" image
  peer_uuid="$(rbd mirror pool peer add "${osd_pool_one}" client.admin@site-b --direction rx-tx)"
  # Containers are clones of their image by default, and Ceph refuses to mirror a clone whose parent is
  # not mirrored. Set before the first container is created.
  LXD_DIR="${LXD_ONE_DIR}" lxc storage set "${pool_one}" ceph.rbd.clone_copy=false ceph.replicator.replicator-project=site-b
  # The standby's pool carries the key too, which makes it ask for a metadata-only migration.
  LXD_DIR="${LXD_TWO_DIR}" lxc storage set "${pool_two}" ceph.rbd.clone_copy=false ceph.replicator.replicator-project=site-a

  LXD_DIR="${LXD_ONE_DIR}" ensure_import_testimage replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create "${pool_one}" vol1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc init testimage c1 --project replicator-project -d "${SMALL_ROOT_DISK}"
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c1 vol1 disk pool="${pool_one}" source=vol1 path=/mnt/vol1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 user.foo=bar --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc snapshot c1 snap0 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc start c1 --project replicator-project

  # No rbd-mirror daemon runs here, so empty images with the names the mirror would use stand in for
  # the mirrored images. The receive only checks that they exist and does not write to them.
  # The snapshot on c1's stand-in lets a later refresh reach the snapshot deletion guard.
  local osd_pool_two
  osd_pool_two="$(LXD_DIR="${LXD_TWO_DIR}" lxc storage get "${pool_two}" ceph.osd.pool_name)"
  rbd create --size 1M "${osd_pool_two}/container_replicator-project_c1"
  rbd snap create "${osd_pool_two}/container_replicator-project_c1@snapshot_snap0"
  rbd create --size 1M "${osd_pool_two}/custom_replicator-project_vol1"

  local logLinesBefore=0
  if [ -n "${SERVER_DEBUG:-}" ]; then
    logLinesBefore=$(wc -l < "${LXD_TWO_DIR}/lxd.log")
  fi

  ! LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project || false
  local bulk_op
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  # Snapshot, mirror, forward and finalize children. The mirror stage fails at the confirm because
  # no daemon runs. The forward stage still runs and creates the records.
  jq --exit-status '.status == "Failure" and .child_count == 4 and ([.children[].description] | sort == ["Finalizing replicator", "Mirroring replicated volumes", "Replicating instance", "Snapshotting instance for replication"])' <<< "${bulk_op}"
  jq --exit-status '.children[] | select(.description == "Replicating instance") | .status == "Success"' <<< "${bulk_op}"
  jq --exit-status '.children[] | select(.description == "Mirroring replicated volumes") | .status == "Failure" and (.err | test("peer site"; "i"))' <<< "${bulk_op}"
  # The LXD snapshot was taken, the images are enrolled and carry the triggered mirror snapshot.
  LXD_DIR="${LXD_ONE_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 2'
  rbd --format json info "${osd_pool_one}/container_replicator-project_c1" | jq --exit-status '.mirroring.mode == "snapshot" and .mirroring.primary == true'
  rbd --format json snap ls --all "${osd_pool_one}/container_replicator-project_c1" | jq --exit-status 'any(.[]; .namespace.type == "mirror")'
  rbd --format json info "${osd_pool_one}/custom_replicator-project_vol1" | jq --exit-status '.mirroring.mode == "snapshot" and .mirroring.primary == true'
  # The standby has the records: the instance with its config and snapshots, and the attached volume.
  # Both keep the leader's volume UUID.
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ns | grep -xF 'c1,STOPPED'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get c1 user.foo --project replicator-project)" = "bar" ]
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 2'
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc storage volume get "${pool_two}" container/c1 volatile.uuid --project replicator-project)" = "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get "${pool_one}" container/c1 volatile.uuid --project replicator-project)" ]
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc storage volume get "${pool_two}" vol1 volatile.uuid --project replicator-project)" = "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage volume get "${pool_one}" vol1 volatile.uuid --project replicator-project)" ]
  # The backup file write is skipped on every run. The skip is only logged when the daemon runs verbose.
  if [ -n "${SERVER_DEBUG:-}" ]; then
    local newLogs
    newLogs="$(tail --lines="+$((logLinesBefore + 1))" "${LXD_TWO_DIR}/lxd.log")"
    grep -qF "Skipping the backup file write of a read-only volume" <<< "${newLogs}"
  fi

  sub_test "A second run refreshes the records and an absent image fails the push"

  # The refresh transfers a config change and deletes the record of a snapshot the leader deleted.
  # The snapshot is still on the stand-in image, so without the guard the driver would be asked to
  # delete it from a mirrored image.
  LXD_DIR="${LXD_ONE_DIR}" lxc config set c1 user.foo=baz --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1/snap0 --project replicator-project
  ! LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project || false
  [ "$(LXD_DIR="${LXD_TWO_DIR}" lxc config get c1 user.foo --project replicator-project)" = "baz" ]
  LXD_DIR="${LXD_TWO_DIR}" lxc query "/1.0/instances/c1/snapshots?project=replicator-project" | jq --exit-status 'length == 2 and all(.[]; endswith("/snap0") | not)'
  rbd --format json snap ls "${osd_pool_two}/container_replicator-project_c1" | jq --exit-status 'any(.[]; .name == "snapshot_snap0")'
  # Enrolling an enrolled image is a no-op for Ceph, so the second run gets past the enable and fails at
  # the confirm like the first.
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.children[] | select(.description == "Mirroring replicated volumes") | .status == "Failure" and (.err | test("peer site"; "i"))' <<< "${bulk_op}"

  # The receive requires the image to exist, so the forward stage fails without it. The mirror stage
  # ran first and failed at the confirm, as in every run here.
  rbd snap purge "${osd_pool_two}/container_replicator-project_c1"
  rbd rm "${osd_pool_two}/container_replicator-project_c1"
  ! LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project || false
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.children[] | select(.description == "Replicating instance") | .status == "Failure"' <<< "${bulk_op}"
  jq --exit-status '.children[] | select(.description == "Mirroring replicated volumes") | .status == "Failure" and (.err | test("peer site"; "i"))' <<< "${bulk_op}"
  # The target closes the connections as soon as its receive fails, so the source only sees a closed
  # connection. The reason is in the standby's log, where the quotes around the name are escaped.
  grep -F "Metadata-only migration requires volume \\\"replicator-project_c1\\\" to already exist on storage pool \\\"${pool_two}\\\"" "${LXD_TWO_DIR}/lxd.log"
  # The stand-in is recreated so that the records can be deleted the ordinary way later.
  rbd create --size 1M "${osd_pool_two}/container_replicator-project_c1"

  sub_test "Restore is refused on a mirrored project"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --restore --project replicator-project 2>&1)" = 'Error: Project "replicator-project" is mirrored through Ceph, promote its volumes instead of restoring them' ]

  sub_test "The key names an existing project and a forced delete removes it"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc storage set "${pool_one}" ceph.replicator.missing=site-b 2>&1)" = 'Error: Invalid storage pool configuration: Invalid option "ceph.replicator.missing", project "missing" does not exist' ]
  # The project is empty, so an ordinary delete gets past the emptiness check and reaches the key.
  LXD_DIR="${LXD_ONE_DIR}" lxc project create mirrored-empty
  LXD_DIR="${LXD_ONE_DIR}" lxc storage set "${pool_one}" ceph.replicator.mirrored-empty=site-b
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project delete mirrored-empty 2>&1)" = 'Error: Project "mirrored-empty" is mirrored by a storage pool, unset its ceph.replicator.mirrored-empty key first' ]
  LXD_DIR="${LXD_ONE_DIR}" lxc project delete mirrored-empty --force
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get "${pool_one}" ceph.replicator.mirrored-empty || echo fail)" = "" ]
  # The rest of the pool's config stays, the other project's key included.
  [ "$(LXD_DIR="${LXD_ONE_DIR}" lxc storage get "${pool_one}" ceph.replicator.replicator-project)" = "site-b" ]

  sub_test "Rename and an unmirrored attached volume are refused on a mirrored project"

  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project rename replicator-project renamed 2>&1)" = 'Error: Project "replicator-project" is mirrored by a storage pool, unset its ceph.replicator.replicator-project key first' ]
  # A volume attached only to c1 is transferred inside its migration, so it has to be on a mirrored pool too.
  LXD_DIR="${LXD_ONE_DIR}" lxc storage create unmirrored dir
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume create unmirrored v1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc config device add c1 v1 disk pool=unmirrored source=v1 path=/mnt/v1 --project replicator-project
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project 2>&1)" = 'Error: Instance "c1" attaches volume "v1" from storage pool "unmirrored", which does not carry ceph.replicator.replicator-project while the project is mirrored' ]
  LXD_DIR="${LXD_ONE_DIR}" lxc config device remove c1 v1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete unmirrored v1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage delete unmirrored

  sub_test "Demote and promote the mirrored project's volumes"

  local osd_image="${osd_pool_one}/container_replicator-project_c1"

  # Demoting an image out from under a running guest is refused.
  LXD_DIR="${LXD_ONE_DIR}" lxc project set replicator-project replica.cluster=lxd_two
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project 2>&1)" = 'Error: Instance "c1" is running, stop all project instances before demoting' ]
  LXD_DIR="${LXD_ONE_DIR}" lxc stop c1 --force --project replicator-project

  # The mode flips first, then the image goes non-primary.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replicator-project | jq --exit-status '.replica_mode == "standby"'
  rbd --format json info "${osd_image}" | jq --exit-status '.mirroring.primary == false'

  # A demotion can be run again on a project that is already standby, which is how one that failed
  # part way is completed. The driver tolerates the image being non-primary already.
  LXD_DIR="${LXD_ONE_DIR}" lxc project demote-replica replicator-project

  # An unforced promotion succeeds because no peer holds the primary, and the image is writable again.
  LXD_DIR="${LXD_ONE_DIR}" lxc project promote-replica replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc query /1.0/projects/replicator-project | jq --exit-status '.replica_mode == "leader"'
  rbd --format json info "${osd_image}" | jq --exit-status '.mirroring.primary == true'
  LXD_DIR="${LXD_ONE_DIR}" lxc start c1 --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc list --project replicator-project --format csv --columns ns | grep -xF 'c1,RUNNING'

  sub_test "A standby that asks for the records is refused by a pool without the key"

  # The standby's pool still carries the key, so it asks for a metadata-only migration. The leader's
  # pool no longer mirrors the project, so the data is not mirrored and the source refuses.
  LXD_DIR="${LXD_ONE_DIR}" lxc storage unset "${pool_one}" ceph.replicator.replicator-project
  ! LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project || false
  bulk_op="$(LXD_DIR="${LXD_ONE_DIR}" lxc query --request GET '/1.0/operations?project=replicator-project&recursion=2' | jq --exit-status '[.. | objects | select(.description == "Running replicator")] | max_by(.created_at)')"
  jq --exit-status '.child_count == 3 and (.children[] | select(.description == "Replicating instance") | .status == "Failure" and (.err | test("does not carry ceph.replicator.replicator-project")))' <<< "${bulk_op}"

  sub_test "A pool without the key keeps the migration variant"

  # The standby's records describe the stand-in images, so they are deleted before the ordinary
  # migration transfers the volumes.
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${pool_two}" vol1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage unset "${pool_two}" ceph.replicator.replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc replicator run my-replicator --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc list --project replicator-project --format csv --columns ns | grep -xF 'c1,STOPPED'
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume show "${pool_two}" vol1 --project replicator-project

  # Cleanup. Pool mirroring cannot be disabled while an image is enrolled or a peer is registered.
  LXD_DIR="${LXD_TWO_DIR}" lxc delete c1 --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage volume delete "${pool_two}" vol1 --project replicator-project
  rbd mirror image disable "${osd_pool_one}/container_replicator-project_c1"
  rbd mirror image disable "${osd_pool_one}/custom_replicator-project_vol1"
  LXD_DIR="${LXD_ONE_DIR}" lxc delete c1 --force --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc storage volume delete "${pool_one}" vol1 --project replicator-project
  rbd mirror pool peer remove "${osd_pool_one}" "${peer_uuid}"
  rbd mirror pool disable "${osd_pool_one}"
  LXD_DIR="${LXD_TWO_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_ONE_DIR}" lxc profile device remove default root --project replicator-project
  LXD_DIR="${LXD_TWO_DIR}" lxc storage delete "${pool_two}"
  kill_lxd "${LXD_TWO_DIR}"
  kill_lxd "${LXD_ONE_DIR}"
}
