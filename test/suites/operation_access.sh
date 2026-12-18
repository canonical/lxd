# wait_operation_cancelled waits until the operation is no longer running and checks that it was cancelled.
# Usage: wait_operation_cancelled <operation id> [timeout in seconds].
wait_operation_cancelled() {
  local op_id="${1}"
  local timeout="${2:-10}"
  local status

  for _ in $(seq "$((timeout * 10))"); do
    status="$(lxc query "/1.0/operations/${op_id}" | jq --exit-status --raw-output '.status' || true)"
    case "${status}" in
      Cancelled)
        return 0
        ;;
      Success|Failure)
        echo "Operation ${op_id} ended with status ${status} instead of being cancelled" >&2
        return 1
        ;;
      "")
        echo "Operation ${op_id} disappeared before it was seen as cancelled" >&2
        return 1
        ;;
      *)
        ;;
    esac

    sleep 0.1
  done

  echo "Operation ${op_id} still running after ${timeout}s" >&2
  return 1
}

# wait_process_started waits until a process whose command line matches the pattern runs on the host.
# Usage: wait_process_started <pattern>.
wait_process_started() {
  local pattern="${1}"

  for _ in $(seq 100); do
    if pgrep -f "${pattern}" >/dev/null; then
      return 0
    fi

    sleep 0.1
  done

  echo "No process matching ${pattern} after 10s" >&2
  return 1
}

test_operation_access_revocation() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc launch testimage c1

  # A fine-grained TLS identity that can exec into and access the console of c1.
  lxc auth group create revoke-group
  lxc auth group permission add revoke-group project default can_view
  lxc auth group permission add revoke-group instance c1 can_view project=default
  lxc auth group permission add revoke-group instance c1 can_exec project=default
  lxc auth group permission add revoke-group instance c1 can_access_console project=default

  local token
  token="$(lxc auth identity create tls/revoke-user --quiet --group revoke-group)"
  local revoke_conf
  revoke_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${revoke_conf}" gen_cert_and_key "client"
  LXD_CONF="${revoke_conf}" lxc remote add tls "${token}"

  local op_id

  sub_test "Verify an exec without websockets is cancelled and its command killed when the requestor loses can_exec"
  op_id="$(LXD_CONF="${revoke_conf}" lxc_remote query -X POST tls:/1.0/instances/c1/exec -d '{"command": ["sleep", "601"], "wait-for-websocket": false, "interactive": false}' | jq --exit-status --raw-output '.id')"
  wait_process_started "^sleep 601$"
  lxc auth group permission remove revoke-group instance c1 can_exec project=default
  wait_operation_cancelled "${op_id}"
  ! pgrep -f "^sleep 601$" || false

  sub_test "Verify a console whose websockets never connect is cancelled when the requestor loses can_access_console"
  op_id="$(LXD_CONF="${revoke_conf}" lxc_remote query -X POST tls:/1.0/instances/c1/console -d '{"type": "console", "width": 80, "height": 24}' | jq --exit-status --raw-output '.id')"
  [ "$(lxc query "/1.0/operations/${op_id}" | jq --exit-status --raw-output '.status')" = "Running" ]
  lxc auth group permission remove revoke-group instance c1 can_access_console project=default
  wait_operation_cancelled "${op_id}"

  sub_test "Verify an attached exec session is cancelled and its command killed when the requestor loses can_exec"
  lxc auth group permission add revoke-group instance c1 can_exec project=default
  LXD_CONF="${revoke_conf}" lxc_remote exec tls:c1 -- sleep 602 &
  local exec_pid=$!
  wait_process_started "^sleep 602$"
  op_id="$(lxc query "/1.0/operations?recursion=1" | jq --exit-status --raw-output '.running[] | select(.description == "Executing command" and .requestor.protocol == "tls") | .id')"
  lxc auth group permission remove revoke-group instance c1 can_exec project=default
  wait_operation_cancelled "${op_id}"
  ! wait "${exec_pid}" || false
  ! pgrep -f "^sleep 602$" || false

  sub_test "Verify a connected console session is cancelled when the requestor loses can_access_console"
  lxc auth group permission add revoke-group instance c1 can_access_console project=default
  LXD_CONF="${revoke_conf}" expect -c 'set timeout 60; spawn lxc console tls:c1; expect "To detach from the console"; expect eof' &
  local console_pid=$!
  op_id=""
  for _ in $(seq 100); do
    op_id="$(lxc query "/1.0/operations?recursion=1" | jq --exit-status --raw-output '.running[]? | select(.description == "Showing console" and .requestor.protocol == "tls") | .id' || true)"
    [ -n "${op_id}" ] && break
    sleep 0.1
  done

  [ -n "${op_id}" ]
  lxc auth group permission remove revoke-group instance c1 can_access_console project=default
  wait_operation_cancelled "${op_id}"
  wait "${console_pid}"

  sub_test "Verify an image publish is cancelled and creates no image when the requestor loses can_create_images"
  lxc launch testimage c2
  # Random data makes the compression take long enough to revoke the access during the publish.
  lxc exec c2 -- dd if=/dev/urandom of=/big bs=1M count=256
  lxc stop -f c2
  lxc auth group permission add revoke-group project default can_create_images
  lxc auth group permission add revoke-group instance c2 can_view project=default
  local images_before
  images_before="$(lxc image list --format csv | wc -l)"
  op_id="$(LXD_CONF="${revoke_conf}" lxc_remote query -X POST tls:/1.0/images -d '{"source": {"type": "instance", "name": "c2"}, "compression_algorithm": "gzip"}' | jq --exit-status --raw-output '.id')"
  lxc auth group permission remove revoke-group project default can_create_images
  wait_operation_cancelled "${op_id}" 60
  [ "$(lxc image list --format csv | wc -l)" = "${images_before}" ]

  sub_test "Verify a custom volume backup is cancelled when the requestor loses can_manage_backups"
  local pool_name
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"
  lxc storage volume create "${pool_name}" vol1
  lxc storage volume attach "${pool_name}" vol1 c2 /mnt
  lxc start c2
  lxc exec c2 -- dd if=/dev/urandom of=/mnt/big bs=1M count=256
  lxc auth group permission add revoke-group storage_volume vol1 can_view project=default pool="${pool_name}" type=custom
  lxc auth group permission add revoke-group storage_volume vol1 can_manage_backups project=default pool="${pool_name}" type=custom
  op_id="$(LXD_CONF="${revoke_conf}" lxc_remote query -X POST "tls:/1.0/storage-pools/${pool_name}/volumes/custom/vol1/backups" -d '{"name": "b1", "compression_algorithm": "gzip"}' | jq --exit-status --raw-output '.id')"
  lxc auth group permission remove revoke-group storage_volume vol1 can_manage_backups project=default pool="${pool_name}" type=custom
  wait_operation_cancelled "${op_id}" 60
  [ "$(lxc query "/1.0/storage-pools/${pool_name}/volumes/custom/vol1/backups" | jq --exit-status 'length')" = "0" ]

  sub_test "Verify an interactive exec is cancelled when its client keeps the websockets open and the requestor loses can_exec"
  lxc auth group permission add revoke-group instance c1 can_exec project=default
  local exec_op
  exec_op="$(LXD_CONF="${revoke_conf}" lxc_remote query -X POST tls:/1.0/instances/c1/exec -d '{"command": ["sleep", "604"], "wait-for-websocket": true, "interactive": true}')"
  op_id="$(jq --exit-status --raw-output '.id' <<< "${exec_op}")"
  local ws_headers=("Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==")
  # These clients never send anything and never close, so only the daemon can end the session.
  tls_stream_open "${LXD_ADDR}" "${revoke_conf}/client.crt" "${revoke_conf}/client.key" "/1.0/operations/${op_id}/websocket?secret=$(jq --exit-status --raw-output '.metadata.fds.control' <<< "${exec_op}")" websocket "${ws_headers[@]}"
  local control_pid="${TLS_STREAM_PID}"
  tls_stream_open "${LXD_ADDR}" "${revoke_conf}/client.crt" "${revoke_conf}/client.key" "/1.0/operations/${op_id}/websocket?secret=$(jq --exit-status --raw-output '.metadata.fds["0"]' <<< "${exec_op}")" websocket "${ws_headers[@]}"
  local data_pid="${TLS_STREAM_PID}"
  wait_process_started "^sleep 604$"
  lxc auth group permission remove revoke-group instance c1 can_exec project=default
  wait_operation_cancelled "${op_id}"
  ! pgrep -f "^sleep 604$" || false
  tls_stream_wait_closed "${data_pid}"
  tls_stream_wait_closed "${control_pid}"

  sub_test "Verify an exec started with a bearer token is cancelled when the token is reissued"
  lxc auth group permission add revoke-group instance c1 can_exec project=default
  lxc auth identity create bearer/revoke-bearer --group revoke-group
  local bearer_token
  bearer_token="$(lxc auth identity token issue bearer/revoke-bearer --quiet)"
  op_id="$(curl -s -k -H "Authorization: Bearer ${bearer_token}" -X POST -d '{"command": ["sleep", "605"], "wait-for-websocket": false, "interactive": false}' "https://${LXD_ADDR}/1.0/instances/c1/exec" | jq --exit-status --raw-output '.metadata.id')"
  wait_process_started "^sleep 605$"
  lxc auth identity token issue bearer/revoke-bearer --quiet > /dev/null
  wait_operation_cancelled "${op_id}"
  ! pgrep -f "^sleep 605$" || false
  lxc auth identity delete bearer/revoke-bearer
  lxc auth group permission remove revoke-group instance c1 can_exec project=default

  sub_test "Verify an attached exec session ends and its command is killed when the requestor is removed"
  lxc auth group permission add revoke-group instance c1 can_exec project=default
  LXD_CONF="${revoke_conf}" lxc_remote exec tls:c1 -- sleep 603 &
  exec_pid=$!
  wait_process_started "^sleep 603$"
  # Removing the identity also closes the event stream of the client and deletes the operations of the identity, so
  # only check that the session ends.
  lxc auth identity delete tls/revoke-user
  ! wait "${exec_pid}" || false
  for _ in $(seq 100); do
    pgrep -f "^sleep 603$" >/dev/null || break
    sleep 0.1
  done
  ! pgrep -f "^sleep 603$" || false

  sub_test "Verify an exec of an admin is not cancelled by a sweep"
  op_id="$(lxc query -X POST /1.0/instances/c1/exec -d '{"command": ["sleep", "3"], "wait-for-websocket": false, "interactive": false}' | jq --exit-status --raw-output '.id')"
  lxc auth group permission remove revoke-group instance c1 can_exec project=default
  lxc query "/1.0/operations/${op_id}/wait?timeout=10" | jq --exit-status '.status == "Success"'

  # Cleanup.
  rm -rf "${revoke_conf}"
  lxc auth group delete revoke-group
  lxc delete -f c1 c2
  lxc storage volume delete "${pool_name}" vol1
}
