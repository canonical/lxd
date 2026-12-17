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
    exec_container_interactive "${i}"
  done

  for i in $(seq 1 25); do
    exec_container_noninteractive "${i}"
  done

  # Check non-websocket based exec works.
  opID="$(lxc query -X POST -d '{"command":["touch","/root/foo1"],"record-output":false}' /1.0/instances/x1/exec | jq --raw-output --exit-status .id)"
  sleep 0.1
  lxc query  "/1.0/operations/${opID}" | jq --exit-status '.metadata.return == 0'
  lxc exec x1 -- stat /root/foo1

  opID="$(lxc query -X POST -d '{"command":["missingcmd"],"record-output":false}' /1.0/instances/x1/exec | jq --raw-output --exit-status .id)"
  sleep 0.1
  lxc query "/1.0/operations/${opID}" | jq --exit-status '.metadata.return == 127'

  echo "hello" | lxc exec x1 -- tee /root/foo1
  opID="$(lxc query -X POST -d '{"command":["cat","/root/foo1"],"record-output":true}' /1.0/instances/x1/exec | jq --raw-output --exit-status .id)"
  sleep 0.1
  stdOutURL="$(lxc query "/1.0/operations/${opID}" | jq --raw-output --exit-status '.metadata.output["1"]')"
  [ "$(lxc query "${stdOutURL}")" = "hello" ]

  lxc delete --force x1
}

test_exec_stdin_truncation() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc launch testimage x1

  # Closing the stdin websocket too early used to truncate the input over a remote (TLS) connection.
  # Run the loop in a subshell with xtrace disabled to avoid flooding test logs with hundreds of iterations.
  (
    { set +x; } 2>/dev/null
    for size in 1024 3324 65536; do
      for i in $(seq 1 50); do
        got="$(head -c "${size}" /dev/zero | SHELL_TRACING="" lxc_remote exec localhost:x1 -- wc -c)"
        if [ "${got}" != "${size}" ]; then
          echo "stdin truncated (size=${size}, iter=${i}, got=${got})" >&2
          exit 1
        fi

        got="$(head -c "${size}" /dev/zero | SHELL_TRACING="" lxc_remote exec localhost:x1 --force-noninteractive -- wc -c)"
        if [ "${got}" != "${size}" ]; then
          echo "stdin truncated with --force-noninteractive (size=${size}, iter=${i}, got=${got})" >&2
          exit 1
        fi
      done
    done
  )

  lxc delete --force x1
}

test_concurrent_exec() {
  ensure_import_testimage

  lxc launch testimage x1
  [ "$(lxc list -f csv -c s x1)" = "RUNNING" ]

  PIDS=""
  for i in $(seq 1 25); do
    exec_container_interactive "${i}" &
    PIDS="${PIDS} $!"
  done

  for i in $(seq 1 25); do
    exec_container_noninteractive "${i}" &
    PIDS="${PIDS} $!"
  done

  for pid in ${PIDS}; do
    wait "${pid}"
  done

  lxc delete --force x1
}

test_exec_exit_code() {
  local initial_unprivileged_unconfined
  initial_unprivileged_unconfined="$(sysctl -n kernel.apparmor_restrict_unprivileged_unconfined 2>/dev/null || echo 0)"

  if [ "${initial_unprivileged_unconfined}" -ne 0 ]; then
    echo "==> Enabling unprivileged unconfined support in the kernel"
    sysctl --write kernel.apparmor_restrict_unprivileged_unconfined=0
  fi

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
  (sleep 0.1 && lxc exec x1 -- killall -TERM sleep) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 143 ] # 128 + 15(SIGTERM)

  (sleep 0.1 && lxc exec x1 -- killall -HUP sleep) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 129 ] # 128 + 1(SIGHUP)

  (sleep 0.1 && lxc exec x1 -- killall -KILL sleep) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 137 ] # 128 + 9(SIGKILL)

  # Try disconnecting a container stopping forcefully.
  (sleep 0.1 && lxc stop -f x1) &
  lxc exec x1 -- sleep 60 || exitCode=$?
  [ "${exitCode:-0}" -eq 137 ]
  wait $!

  lxc delete x1

  if [ "${initial_unprivileged_unconfined}" -ne 0 ]; then
    echo "==> Restoring unprivileged unconfined support in the kernel"
    sysctl --write kernel.apparmor_restrict_unprivileged_unconfined="${initial_unprivileged_unconfined}"
  fi
}
