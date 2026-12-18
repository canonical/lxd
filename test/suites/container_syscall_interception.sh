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

test_container_syscall_interception_caller_rights() {
  ensure_import_testimage

  for helper in setxattr syscallmount; do
    (
      cd "syscall/${helper}" || return
      # Use -buildvcs=false here to prevent git complaining about untrusted directory when tests are run as root.
      CGO_ENABLED=0 go build -v -buildvcs=false ./...
    )
  done

  # A host root owned directory that container root cannot write to.
  local host_dir="${TEST_DIR}/intercept-host"
  mkdir -p "${host_dir}"
  chmod 0755 "${host_dir}"

  lxc launch testimage c1 -c security.syscalls.intercept.mknod=true -c security.syscalls.intercept.setxattr=true -c security.syscalls.intercept.mount=true -c security.syscalls.intercept.mount.allowed=tmpfs
  lxc config device add c1 host disk source="${host_dir}" path=/mnt/host
  lxc file push --mode=0755 syscall/setxattr/setxattr c1/bin/setxattr
  lxc file push --mode=0755 syscall/syscallmount/syscallmount c1/bin/syscallmount

  echo "==> Intercepted mknod is refused in a directory the caller cannot write to"
  if lxc exec c1 -- mknod /mnt/host/null c 1 3; then
    echo "ERROR: Intercepted mknod succeeded in a host owned directory" >&2
    exit 1
  fi

  [ ! -e "${host_dir}/null" ]

  echo "==> Intercepted mknod still works where the caller can write"
  lxc exec c1 -- mknod /root/null c 1 3
  lxc exec c1 -- test -c /root/null

  echo "==> Intercepted mknod creates the node in the directory it checked"
  lxc exec c1 -- mkdir /root/sub
  lxc exec c1 --cwd /root -- mknod sub/null c 1 3
  lxc exec c1 -- test -c /root/sub/null

  echo "==> Intercepted whiteout setxattr is refused on a path the caller cannot write to"
  if lxc exec c1 -- /bin/setxattr /mnt/host; then
    echo "ERROR: Intercepted setxattr succeeded on a host owned directory" >&2
    exit 1
  fi

  if syscall/setxattr/setxattr "${host_dir}" get; then
    echo "ERROR: Whiteout xattr was set on a host owned directory" >&2
    exit 1
  fi

  echo "==> Intercepted whiteout setxattr still works where the caller can write"
  lxc exec c1 -- mkdir /root/opaque
  lxc exec c1 -- /bin/setxattr /root/opaque

  echo "==> Intercepted mount is refused from a user namespace that does not own the mount namespace"
  lxc exec c1 -- mkdir -p /root/mnt
  if lxc exec c1 -- /bin/syscallmount --userns tmpfs none /root/mnt; then
    echo "ERROR: Intercepted mount succeeded from a nested user namespace" >&2
    exit 1
  fi

  echo "==> Intercepted mount still works for container root"
  lxc exec c1 -- /bin/syscallmount tmpfs none /root/mnt

  lxc delete -f c1
  rm -rf "${host_dir}"
}
