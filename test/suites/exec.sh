exec_container_noninteractive() {
    [ "$(echo "abc${1}" | lxc exec x1 --force-noninteractive -- cat)" = "abc${1}" ]
}

exec_container_interactive() {
    [ "$(echo "abc${1}" | lxc exec x1 -- cat)" = "abc${1}" ]
}

test_exec() {
  ensure_import_testimage

  lxc launch testimage x1
  [ "$(lxc list -f csv -c s x1)" = "RUNNING" ]

  for i in $(seq 1 25); do
    exec_container_interactive "${i}" > "${LXD_DIR}/exec-${i}.out" 2>&1
  done

  for i in $(seq 1 25); do
    exec_container_noninteractive "${i}" > "${LXD_DIR}/exec-${i}.out" 2>&1
  done

  # Check non-websocket based exec works.
  opID="$(lxc query -X POST -d '{"command":["touch","/root/foo1"],"record-output":false}' /1.0/instances/x1/exec | jq -er .id)"
  sleep 0.1
  lxc query  "/1.0/operations/${opID}" | jq -e '.metadata.return == 0'
  lxc exec x1 -- stat /root/foo1

  opID="$(lxc query -X POST -d '{"command":["missingcmd"],"record-output":false}' /1.0/instances/x1/exec | jq -er .id)"
  sleep 0.1
  lxc query "/1.0/operations/${opID}" | jq -e '.metadata.return == 127'

  sub_test "Non-recorded exec output does not reach host log files"
  opID="$(lxc query -X POST -d '{"command":["sh","-c","echo EXEC_STDOUT_LEAK; echo EXEC_STDERR_LEAK >&2"],"record-output":false}' /1.0/instances/x1/exec | jq --raw-output --exit-status .id)"
  lxc query "/1.0/operations/${opID}/wait" | jq --exit-status '.metadata.return == 0'
  if grep -rF -e EXEC_STDOUT_LEAK -e EXEC_STDERR_LEAK "${LXD_DIR}/logs/x1/"; then
    echo "ERROR: Non-recorded exec output was written to the instance log files"
    exit 1
  fi

  echo "hello" | lxc exec x1 -- tee /root/foo1
  opID="$(lxc query -X POST -d '{"command":["cat","/root/foo1"],"record-output":true}' /1.0/instances/x1/exec | jq -er .id)"
  sleep 0.1
  stdOutURL="$(lxc query "/1.0/operations/${opID}" | jq -er '.metadata.output["1"]')"
  [ "$(lxc query "${stdOutURL}")" = "hello" ]

  exec_secrets

  lxc delete --force x1
}

# exec_secrets checks that the websocket secrets of an exec operation reach only the creator of the operation.
exec_secrets() {
  sub_test "Exec websocket secrets stay out of events and operation queries"

  local monfile="${TEST_DIR}/exec-secrets.jsonl"
  lxc monitor --type=operation --format=json > "${monfile}" &
  local mon_pid=$!
  # Give the monitor a moment to connect.
  sleep 1

  # The create response carries the connection secrets to the creator.
  local created op_id
  created="$(lxc query -X POST /1.0/instances/x1/exec -d '{"command":["true"],"wait-for-websocket":true,"interactive":false}')"
  op_id="$(echo "${created}" | jq --exit-status -r '.id')"
  echo "${created}" | jq --exit-status '.class == "websocket" and (.metadata.fds.control | type == "string") and (.metadata.fds["0"] | type == "string")'

  # Operation queries and operation events do not carry the secrets.
  secrets_check_operation "${op_id}" "${monfile}" '["fds"]'

  # The exec waits 5 seconds for websocket connections that never come, then it ends.
  lxc query "/1.0/operations/${op_id}/wait?timeout=30" > /dev/null || true
  kill -9 "${mon_pid}" || true
  rm -f "${monfile}"
}

test_concurrent_exec() {
  ensure_import_testimage

  lxc launch testimage x1
  [ "$(lxc list -f csv -c s x1)" = "RUNNING" ]

  PIDS=""
  for i in $(seq 1 25); do
    exec_container_interactive "${i}" > "${LXD_DIR}/exec-${i}.out" 2>&1 &
    PIDS="${PIDS} $!"
  done

  for i in $(seq 1 25); do
    exec_container_noninteractive "${i}" > "${LXD_DIR}/exec-${i}.out" 2>&1 &
    PIDS="${PIDS} $!"
  done

  for pid in ${PIDS}; do
    wait "${pid}"
  done

  lxc delete --force x1
}

test_exec_exit_code() {
  ensure_import_testimage
  lxc launch testimage x1

  lxc exec x1 -- true || exitCode=$?
  [ "${exitCode:-0}" -eq 0 ]

  lxc exec x1 -- false || exitCode=$?
  [ "${exitCode:-0}" -eq 1 ]

  lxc exec x1 -- /root || exitCode=$?
  [ "${exitCode:-0}" -eq 126 ]

  lxc exec x1 -- invalid-command || exitCode=$?
  [ "${exitCode:-0}" -eq 127 ]

  # Signaling the process spawned by lxc exec and checking its exit code.
  # Simulates what can happen if the container stops in the middle of lxc exec.
  (sleep 1 && lxc exec x1 -- killall -s SIGTERM sleep) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 143 ] # 128 + 15(SIGTERM)

  (sleep 1 && lxc exec x1 -- killall -s SIGHUP sleep) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 129 ] # 128 + 1(SIGHUP)

  (sleep 1 && lxc exec x1 -- killall -s SIGKILL sleep) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 137 ] # 128 + 9(SIGKILL)

  # Try disconnecting a container stopping forcefully.
  (sleep 1 && lxc stop -f x1) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 137 ]
  wait $!

  lxc delete --force x1
}
