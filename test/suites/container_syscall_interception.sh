test_container_syscall_interception() {
  ensure_import_testimage

  lxc launch testimage c1 -c limits.memory=123MiB
  setup_instance_gocoverage c1
  lxc file push --quiet "$(command -v sysinfo)" c1/root/sysinfo
  lxc exec c1 -- /root/sysinfo
  ! lxc exec c1 -- /root/sysinfo | grep "Totalram:128974848 " || false
  lxc stop -f c1
  lxc config set c1 security.syscalls.intercept.sysinfo=true
  lxc start c1
  lxc exec c1 -- /root/sysinfo
  lxc exec c1 -- /root/sysinfo | grep "Totalram:128974848 "

  sub_test "mknod is denied without interception"
  lxc file push --quiet "$(command -v threadmknod)" c1/root/threadmknod
  if lxc exec c1 -- mknod /root/null c 1 3; then
    echo "ERROR: mknod succeeded without interception" >&2
    exit 1
  fi

  lxc stop -f c1
  lxc config set c1 security.syscalls.intercept.mknod=true security.syscalls.intercept.setxattr=true
  lxc start c1

  sub_test "Intercepted mknod creates the device node"
  lxc exec c1 -- mknod /root/null c 1 3
  lxc exec c1 -- test -c /root/null

  sub_test "Intercepted mknod works from a thread other than the main one"
  lxc exec c1 -- /root/threadmknod /root/null-thread
  lxc exec c1 -- test -c /root/null-thread

  sub_test "Intercepted setxattr on a FIFO without a writer does not block"
  lxc file push --quiet "$(command -v setxattr)" c1/root/setxattr
  fifo="/root/test.fifo"
  lxc exec c1 -- mkfifo "${fifo}"

  # Access the FIFO through the container's mount namespace to stay storage backend agnostic.
  fifo_host="/proc/$(lxc query /1.0/instances/c1/state | jq --exit-status .pid)/root${fifo}"

  if ! timeout 30 lxc exec c1 -- /root/setxattr "${fifo}"; then
    echo "ERROR: Intercepted setxattr on a FIFO failed or blocked" >&2
    : <> "${fifo_host}"
    exit 1
  fi

  [ "$(setxattr "${fifo_host}" get)" = "y" ]

  sub_test "Check sched_setscheduler interception resolves pids in the container pid namespace"
  lxc stop -f c1
  lxc config set c1 security.syscalls.intercept.sched_setscheduler=true
  lxc start c1
  lxc file push --quiet "$(command -v sched_setscheduler)" c1/root/sched_setscheduler

  lxc exec c1 -- sh -c 'sleep 60 > /dev/null 2>&1 &'
  container_pid="$(lxc exec c1 -- pidof sleep)"

  [ "$(lxc exec c1 -- /root/sched_setscheduler "${container_pid}" 3)" = "3" ]
  [ "$(lxc exec c1 -- /root/sched_setscheduler 0 3)" = "3" ]

  lxc delete -f c1
}
