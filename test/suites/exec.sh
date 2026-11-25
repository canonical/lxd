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

  sub_test "Non-recorded exec output does not reach host log files"
  opID="$(lxc query -X POST -d '{"command":["sh","-c","echo EXEC_STDOUT_LEAK; echo EXEC_STDERR_LEAK >&2"],"record-output":false}' /1.0/instances/x1/exec | jq --raw-output --exit-status .id)"
  lxc query "/1.0/operations/${opID}/wait" | jq --exit-status '.metadata.return == 0'
  if grep -rF -e EXEC_STDOUT_LEAK -e EXEC_STDERR_LEAK "${LXD_DIR}/logs/x1/"; then
    echo "ERROR: Non-recorded exec output was written to the instance log files"
    exit 1
  fi

  echo "hello" | lxc exec x1 -- tee /root/foo1
  opID="$(lxc query -X POST -d '{"command":["cat","/root/foo1"],"record-output":true}' /1.0/instances/x1/exec | jq --raw-output --exit-status .id)"
  sleep 0.1
  stdOutURL="$(lxc query "/1.0/operations/${opID}" | jq --raw-output --exit-status '.metadata.output["1"]')"
  [ "$(lxc query "${stdOutURL}")" = "hello" ]

  exec_secrets
  exec_args

  lxc delete --force x1
}

# exec_args checks that forkexec arguments reach the instance intact and stay off the host command line.
exec_args() {
  sub_test "Exec environment values with special characters round-trip"
  local value
  value="$(printf 'a=b;c#d [e]\n  f  ')"
  # shellcheck disable=SC2016
  [ "$(lxc exec x1 --env "FOO=${value}" -- sh -c 'printf %s "${FOO}"')" = "${value}" ]

  sub_test "Exec command arguments containing -- and empty strings are preserved"
  [ "$(lxc exec x1 -- printf '%s|' a -- '' b)" = "a|--||b|" ]

  sub_test "Exec cwd, user and group are honored"
  [ "$(lxc exec x1 --cwd /root -- pwd)" = "/root" ]
  [ "$(lxc exec x1 --user 1234 --group 5678 -- id -u)" = "1234" ]
  [ "$(lxc exec x1 --user 1234 --group 5678 -- id -g)" = "5678" ]

  sub_test "Exec handles large multi-page argument payloads"
  # The payload must stay within the kernel execve limits that still apply inside the instance.
  # Build the payload and run `lxc exec` in a subshell with xtrace disabled and `SHELL_TRACING=""`
  # (otherwise `lxc_remote` re-enables `set -x`) so the 1 MiB arguments are not dumped to test logs
  # while keeping tracing intact in the parent shell.
  local total_len
  total_len="$(
    { set +x; } 2>/dev/null
    chunk="$(head -c 65536 /dev/zero | tr '\0' 'x')"
    env_args=()
    for i in $(seq 16); do
      env_args+=(--env "BIG${i}=${chunk}")
    done

    # shellcheck disable=SC2016
    SHELL_TRACING="" lxc exec x1 "${env_args[@]}" -- sh -c 'n=0; for i in $(seq 16); do eval "n=\$((n + \${#BIG${i}}))"; done; printf %s "${n}"'
  )"
  [ "${total_len}" = "1048576" ]

  sub_test "Exec environment and command are not exposed in the forkexec command line"
  local secret
  secret="secret-$(uuidgen)"
  lxc exec x1 --env "SECRET=${secret}" -- sh -c 'sleep 10' "${secret}" &
  local exec_pid=$!

  local lxd_pid
  lxd_pid="$(cat "${LXD_DIR}/lxd.pid")"

  local forkexec_pids=""
  for _ in $(seq 50); do
    forkexec_pids="$(pgrep -P "${lxd_pid}" -f '(^|/)lxd forkexec x1 ' || true)"
    [ -n "${forkexec_pids}" ] && break
    sleep 0.1
  done

  if [ -z "${forkexec_pids}" ]; then
    echo "ERROR: forkexec process not found"
    exit 1
  fi

  local pid
  for pid in ${forkexec_pids}; do
    # Only "forkexec" and its six positional arguments may follow argv[0].
    [ "$(tr -cd '\0' < "/proc/${pid}/cmdline" | wc -c)" = "8" ]
    [ "$(tr '\0' '\n' < "/proc/${pid}/cmdline" | sed -n 2p)" = "forkexec" ]
    if tr '\0' '\n' < "/proc/${pid}/cmdline" | grep -xF -e "--" -e "env" -e "cmd" >/dev/null; then
      echo "ERROR: env or cmd section found in forkexec command line"
      exit 1
    fi

    if tr '\0' '\n' < "/proc/${pid}/cmdline" | grep -F "${secret}" >/dev/null; then
      echo "ERROR: secret found in forkexec command line"
      exit 1
    fi
  done

  wait "${exec_pid}"

  sub_test "Exec rejects arguments containing NUL bytes"
  ! lxc query -X POST --wait /1.0/instances/x1/exec -d '{"command":["echo","foo\u0000bar"]}' || false
  ! lxc query -X POST --wait /1.0/instances/x1/exec -d '{"command":["echo","ok"],"environment":{"FOO":"bar\u0000baz"}}' || false

  sub_test "Exec arguments are passed intact to privileged containers"
  # Privileged containers use LXC_MEMFD_REXEC, so forkexec is re-executed before parsing its arguments.
  lxc config set x1 security.privileged=true
  lxc restart x1 --force
  # shellcheck disable=SC2016
  [ "$(lxc exec x1 --env "FOO=${value}" -- sh -c 'printf %s "${FOO}"')" = "${value}" ]
  [ "$(lxc exec x1 -- printf '%s|' a -- '' b)" = "a|--||b|" ]
  lxc config unset x1 security.privileged
  lxc restart x1 --force
}

# exec_secrets checks that the websocket secrets of an exec operation reach only the creator of the operation.
exec_secrets() {
  sub_test "Exec websocket secrets stay out of events and operation queries"

  local monfile="${TEST_DIR}/exec-secrets.jsonl"
  lxc_monitor_start "${monfile}" --type=operation --format=json
  local mon_pid="${LXC_MONITOR_PID}"

  # The create response carries the connection secrets to the creator.
  local created op_id
  created="$(lxc query -X POST /1.0/instances/x1/exec -d '{"command":["true"],"wait-for-websocket":true,"interactive":false}')"
  op_id="$(echo "${created}" | jq --exit-status -r '.id')"
  echo "${created}" | jq --exit-status '.class == "websocket" and (.metadata.fds.control | type == "string") and (.metadata.fds["0"] | type == "string")'

  # Operation queries and operation events do not carry the secrets.
  secrets_check_operation "${op_id}" "${monfile}" '["fds"]'

  # The exec waits 10 seconds for websocket connections that never come, then it ends.
  lxc query "/1.0/operations/${op_id}/wait?timeout=30" > /dev/null || true
  kill_go_proc "${mon_pid}" || true
  rm -f "${monfile}"
}

test_exec_vm() {
  ensure_import_ubuntu_vm_image

  lxc launch ubuntu-vm v1 --vm -c limits.memory=384MiB -d "${SMALL_VM_ROOT_DISK}"
  waitInstanceReady v1

  # Check non-websocket based exec lets the command run to completion.
  # The command used to be killed (exit 137) before or while it ran.
  for _ in $(seq 1 10); do
    lxc query -X POST --wait -d '{"command":["sleep","1"],"record-output":false}' /1.0/instances/v1/exec | jq --exit-status '.metadata.return == 0'
    lxc query -X POST --wait -d '{"command":["sh","-c","exit 3"],"record-output":false}' /1.0/instances/v1/exec | jq --exit-status '.metadata.return == 3'
  done

  lxc query -X POST --wait -d '{"command":["touch","/root/foo1"],"record-output":false}' /1.0/instances/v1/exec | jq --exit-status '.metadata.return == 0'
  lxc exec v1 -- stat /root/foo1

  # Check output is still recorded.
  opID="$(lxc query -X POST --wait -d '{"command":["echo","hello"],"record-output":true}' /1.0/instances/v1/exec | jq --raw-output --exit-status .id)"
  stdOutURL="$(lxc query "/1.0/operations/${opID}" | jq --raw-output --exit-status '.metadata.output["1"]')"
  [ "$(lxc query "${stdOutURL}")" = "hello" ]

  lxc delete --force v1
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

test_exec_frozen_cgroup() {
  if [ "$(stat -f -c %T /sys/fs/cgroup)" != "cgroup2fs" ]; then
    export TEST_UNMET_REQUIREMENT="Requires the unified cgroup hierarchy"
    return 0
  fi

  ensure_import_testimage
  lxc launch testimage x1

  # Freeze the container cgroup behind LXD's back so the attach stalls.
  local initPID cgroupPath
  initPID="$(lxc query /1.0/instances/x1/state | jq --exit-status '.pid')"
  cgroupPath="/sys/fs/cgroup$(awk -F: '$1 == "0" {print $3}' "/proc/${initPID}/cgroup")"
  echo 1 > "${cgroupPath}/cgroup.freeze"

  sub_test "Exec into a frozen cgroup times out"
  if timeout 60 lxc exec x1 -- true; then
    echo "ERROR: Exec into a frozen cgroup succeeded"
    exit 1
  fi

  sub_test "Exec into a frozen cgroup leaves no forkexec helper behind"
  if pgrep -f "forkexec x1 "; then
    echo "ERROR: Exec into a frozen cgroup left a forkexec helper behind"
    exit 1
  fi

  echo 0 > "${cgroupPath}/cgroup.freeze"
  lxc exec x1 -- true

  lxc delete --force x1
}
