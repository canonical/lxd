test_container_syscall_interception() {
  ensure_import_testimage

  lxc launch testimage c1 -c limits.memory=123MiB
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
  lxc config set c1 security.syscalls.intercept.mknod=true
  lxc start c1

  sub_test "Intercepted mknod creates the device node"
  lxc exec c1 -- mknod /root/null c 1 3
  lxc exec c1 -- test -c /root/null

  sub_test "Intercepted mknod works from a thread other than the main one"
  lxc exec c1 -- /root/threadmknod /root/null-thread
  lxc exec c1 -- test -c /root/null-thread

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
