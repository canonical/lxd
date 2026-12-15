test_kernel_limits() {
  echo "==> API extension kernel_limits"

  ensure_import_testimage
  lxc init testimage limits
  # Set it to a limit < 65536 because older systemd's do not have my nofile
  # limit patch.
  lxc config set limits limits.kernel.nofile 3000
  lxc start limits
  pid="$(lxc info limits | awk '/^PID/ {print $2}')"
  soft="$(awk '/^Max open files/ {print $4}' /proc/"${pid}"/limits)"
  hard="$(awk '/^Max open files/ {print $5}' /proc/"${pid}"/limits)"

  lxc delete --force limits

  [ "${soft}" = "3000" ] && [ "${hard}" = "3000" ]
}

test_container_limits_update_revert() {
  if [ "$(stat -f -c %T /sys/fs/cgroup)" != "cgroup2fs" ]; then
    export TEST_UNMET_REQUIREMENT="Requires the unified cgroup hierarchy"
    return 0
  fi

  ensure_import_testimage
  lxc launch testimage c1 --config limits.processes=100

  local initPID cgroupPath
  initPID="$(lxc list -f csv -c p c1)"
  cgroupPath="/sys/fs/cgroup$(awk -F: '$1 == "0" {print $3}' "/proc/${initPID}/cgroup")"
  [ "$(cat "${cgroupPath}/pids.max")" = "100" ]

  sub_test "A failed update does not keep the new live limits"
  # Loading a missing kernel module fails while the limits are applied live. The order the
  # keys are applied in is random, so try a few times.
  for _ in $(seq 5); do
    if lxc config set c1 limits.processes=1000 linux.kernel_modules=lxd-test-missing-module; then
      echo "ERROR: Update with a missing kernel module succeeded"
      exit 1
    fi

    [ "$(lxc config get c1 limits.processes)" = "100" ]
    [ "$(cat "${cgroupPath}/pids.max")" = "100" ]
  done

  if [ -e "${cgroupPath}/memory.max" ]; then
    sub_test "A failed update does not keep a new memory limit on an unlimited container"
    [ "$(cat "${cgroupPath}/memory.max")" = "max" ]
    for _ in $(seq 5); do
      if lxc config set c1 limits.memory=128MiB linux.kernel_modules=lxd-test-missing-module; then
        echo "ERROR: Update with a missing kernel module succeeded"
        exit 1
      fi

      [ "$(lxc config get c1 limits.memory || echo fail)" = "" ]
      [ "$(cat "${cgroupPath}/memory.max")" = "max" ]
    done
  fi

  lxc delete --force c1
}
