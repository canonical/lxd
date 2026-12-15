test_container_syscall_interception() {
  ensure_import_testimage

  (
    cd syscall/threadmknod || return
    # Use -buildvcs=false here to prevent git complaining about untrusted directory when tests are run as root.
    CGO_ENABLED=0 go build -v -buildvcs=false ./...
  )

  lxc launch testimage c1

  echo "==> mknod is denied without interception"
  lxc file push syscall/threadmknod/threadmknod c1/root/threadmknod
  if lxc exec c1 -- mknod /root/null c 1 3; then
    echo "ERROR: mknod succeeded without interception" >&2
    exit 1
  fi

  lxc stop -f c1
  lxc config set c1 security.syscalls.intercept.mknod=true
  lxc start c1

  echo "==> Intercepted mknod creates the device node"
  lxc exec c1 -- mknod /root/null c 1 3
  lxc exec c1 -- test -c /root/null

  echo "==> Intercepted mknod works from a thread other than the main one"
  lxc exec c1 -- /root/threadmknod /root/null-thread
  lxc exec c1 -- test -c /root/null-thread

  lxc delete -f c1
}

test_container_syscall_interception_fuse() {
  ensure_import_testimage

  (
    cd syscall/syscallmount || return
    # Use -buildvcs=false here to prevent git complaining about untrusted directory when tests are run as root.
    CGO_ENABLED=0 go build -v -buildvcs=false ./...
  )

  # Privileged containers get no syscall interception, so this needs an unprivileged one.
  lxc launch testimage c1 -c security.syscalls.intercept.mount=true -c security.syscalls.intercept.mount.fuse=ext4=fakefuse
  lxc file push --mode=0755 syscall/syscallmount/syscallmount c1/bin/syscallmount

  # A fake mount.fuse records the IDs and PID namespace it runs with.
  # It is pushed as a file, as the lxc test wrapper evaluates its arguments again.
  local fake_fuse="${TEST_DIR}/mount.fuse"
  cat > "${fake_fuse}" << 'EOF'
#!/bin/sh
echo "$(id -ru) $(readlink /proc/self/ns/pid)" > /tmp/fuse.log
EOF

  for dir in /bin /sbin /usr/bin /usr/sbin; do
    lxc exec c1 -- mkdir -p "${dir}"
    lxc file push --mode=0755 "${fake_fuse}" "c1${dir}/mount.fuse"
  done

  rm -f "${fake_fuse}"

  lxc exec c1 -- mkdir -p /tmp/fuse-target
  lxc exec c1 -- chmod 1777 /tmp

  echo "==> Intercepted FUSE mount is refused for a caller without CAP_SYS_ADMIN"
  if lxc exec c1 --user 1000 --group 1000 -- /bin/syscallmount ext4 none /tmp/fuse-target; then
    echo "ERROR: Intercepted FUSE mount succeeded for an unprivileged caller" >&2
    exit 1
  fi

  if lxc exec c1 -- test -e /tmp/fuse.log; then
    echo "ERROR: mount.fuse ran for an unprivileged caller" >&2
    exit 1
  fi

  echo "==> Intercepted FUSE mount runs mount.fuse for root"
  lxc exec c1 -- /bin/syscallmount ext4 none /tmp/fuse-target
  [ "$(lxc exec c1 -- cat /tmp/fuse.log)" = "0 $(lxc exec c1 -- readlink /proc/self/ns/pid)" ]

  echo "==> Intercepted FUSE mount from a nested user namespace stays in the container PID namespace"
  lxc exec c1 -- rm /tmp/fuse.log
  lxc exec c1 -- /bin/syscallmount --userns-mntns ext4 none /tmp/fuse-target
  [ "$(lxc exec c1 -- cat /tmp/fuse.log)" = "0 $(lxc exec c1 -- readlink /proc/self/ns/pid)" ]

  lxc delete -f c1
}
