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

test_container_syscall_interception_bpf() {
  ensure_import_testimage

  lxc launch testimage c1 -c security.syscalls.intercept.bpf=true -c security.syscalls.intercept.bpf.devices=true
  lxc file push --quiet --mode=0755 "$(command -v bpfload)" c1/bin/bpfload

  sub_test "Intercepted bpf loads a device program"
  lxc exec c1 -- /bin/bpfload plain

  sub_test "Intercepted bpf refuses a device program reading kernel memory"
  if lxc exec c1 -- /bin/bpfload probe; then
    echo "ERROR: Intercepted bpf loaded a program calling bpf_probe_read_kernel" >&2
    exit 1
  fi

  lxc delete -f c1
}

test_container_syscall_interception_fuse() {
  ensure_import_testimage

  # Privileged containers get no syscall interception, so this needs an unprivileged one.
  lxc launch testimage c1 -c security.syscalls.intercept.mount=true -c security.syscalls.intercept.mount.fuse=ext4=fakefuse
  lxc file push --quiet --mode=0755 "$(command -v syscallmount)" c1/bin/syscallmount

  # A fake mount.fuse records the IDs and PID namespace it runs with.
  for dir in /bin /sbin /usr/bin /usr/sbin; do
    lxc exec c1 -- sh -c "mkdir -p ${dir} && printf '#!/bin/sh\necho \"\$(id -ru) \$(readlink /proc/self/ns/pid)\" > /tmp/fuse.log\n' > ${dir}/mount.fuse && chmod 755 ${dir}/mount.fuse"
  done

  lxc exec c1 -- mkdir -p /tmp/fuse-target
  lxc exec c1 -- chmod 1777 /tmp

  sub_test "Intercepted FUSE mount is refused for a caller without CAP_SYS_ADMIN"
  if lxc exec c1 --user 1000 --group 1000 -- /bin/syscallmount ext4 none /tmp/fuse-target; then
    echo "ERROR: Intercepted FUSE mount succeeded for an unprivileged caller" >&2
    exit 1
  fi

  if lxc exec c1 -- test -e /tmp/fuse.log; then
    echo "ERROR: mount.fuse ran for an unprivileged caller" >&2
    exit 1
  fi

  sub_test "Intercepted FUSE mount runs mount.fuse for root"
  lxc exec c1 -- /bin/syscallmount ext4 none /tmp/fuse-target
  [ "$(lxc exec c1 -- cat /tmp/fuse.log)" = "0 $(lxc exec c1 -- readlink /proc/self/ns/pid)" ]

  sub_test "Intercepted FUSE mount from a nested user namespace stays in the container PID namespace"
  lxc exec c1 -- rm /tmp/fuse.log
  lxc exec c1 -- /bin/syscallmount --userns-mntns ext4 none /tmp/fuse-target
  [ "$(lxc exec c1 -- cat /tmp/fuse.log)" = "0 $(lxc exec c1 -- readlink /proc/self/ns/pid)" ]

  lxc delete -f c1
}

test_container_syscall_interception_caller_rights() {
  ensure_import_testimage

  # A host root owned directory that container root cannot write to.
  local host_dir="${TEST_DIR}/intercept-host"
  mkdir -p "${host_dir}"
  chmod 0755 "${host_dir}"

  lxc launch testimage c1 -c security.syscalls.intercept.mknod=true -c security.syscalls.intercept.setxattr=true -c security.syscalls.intercept.mount=true -c security.syscalls.intercept.mount.allowed=tmpfs
  lxc config device add c1 host disk source="${host_dir}" path=/mnt/host
  lxc file push --quiet --mode=0755 "$(command -v setxattr)" c1/bin/setxattr
  lxc file push --quiet --mode=0755 "$(command -v syscallmount)" c1/bin/syscallmount

  sub_test "Intercepted mknod is refused in a directory the caller cannot write to"
  if lxc exec c1 -- mknod /mnt/host/null c 1 3; then
    echo "ERROR: Intercepted mknod succeeded in a host owned directory" >&2
    exit 1
  fi

  [ ! -e "${host_dir}/null" ]

  sub_test "Intercepted mknod still works where the caller can write"
  lxc exec c1 -- mknod /root/null c 1 3
  lxc exec c1 -- test -c /root/null

  sub_test "Intercepted mknod creates the node in the directory it checked"
  lxc exec c1 -- mkdir /root/sub
  lxc exec c1 --cwd /root -- mknod sub/null c 1 3
  lxc exec c1 -- test -c /root/sub/null

  sub_test "Intercepted whiteout setxattr is refused on a path the caller cannot write to"
  if lxc exec c1 -- /bin/setxattr /mnt/host; then
    echo "ERROR: Intercepted setxattr succeeded on a host owned directory" >&2
    exit 1
  fi

  if setxattr "${host_dir}" get; then
    echo "ERROR: Whiteout xattr was set on a host owned directory" >&2
    exit 1
  fi

  sub_test "Intercepted whiteout setxattr still works where the caller can write"
  lxc exec c1 -- mkdir /root/opaque
  lxc exec c1 -- /bin/setxattr /root/opaque

  sub_test "Intercepted mount is refused from a user namespace that does not own the mount namespace"
  lxc exec c1 -- mkdir -p /root/mnt
  if lxc exec c1 -- /bin/syscallmount --userns tmpfs none /root/mnt; then
    echo "ERROR: Intercepted mount succeeded from a nested user namespace" >&2
    exit 1
  fi

  sub_test "Intercepted mount still works for container root"
  lxc exec c1 -- /bin/syscallmount tmpfs none /root/mnt

  lxc delete -f c1
  rm -rf "${host_dir}"
}
