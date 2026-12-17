test_init_interactive() {
  # - lxd init
  LXD_INIT_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_INIT_DIR}" false

  (
    set -e
    # shellcheck disable=SC2034
    LXD_DIR=${LXD_INIT_DIR}

    # XXX We need to remove the eth0 device from the default profile, which
    #     is typically attached by spawn_lxd.
    if lxc profile device get default eth0 name; then
      lxc profile device remove default eth0
    fi

    lxd init <<EOF
no
yes
my-storage-pool
dir
yes
lxdt$$
auto
none
no
no
no
yes
EOF

    [ "$(lxc config get images.auto_update_interval)" = "0" ]
    lxc network list | grep -wF "lxdt$$"
    lxc storage list | grep -wF "my-storage-pool"
    lxc profile show default | grep -F "pool: my-storage-pool"
    lxc profile show default | grep -F "network: lxdt$$"
    echo -ne 'config: {}\ndevices: {}' | lxc profile edit default
    lxc network delete lxdt$$
  )
  kill_lxd "${LXD_INIT_DIR}"
}

test_init_interactive_storage() {
  local driver initDir pool
  driver="$(storage_backend "${LXD_INITIAL_DIR}")"
  if [ "${driver}" = pure ]; then
    export TEST_UNMET_REQUIREMENT="Interactive init has no prompts for Pure Storage connection details"
    return
  fi

  initDir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  pool="lxdtest-$(basename "${initDir}")"
  spawn_lxd "${initDir}" false

  sub_test "Create a ${driver} pool through interactive init"
  LXD_DIR="${initDir}" poolDriver="${driver}" poolName="${pool}" expect <<'EOF'
set timeout 120
spawn lxd init
expect {
  "Do you want to configure a new storage pool?*: " {send "yes\r"; exp_continue}
  "Name of the new storage pool*: " {send "$env(poolName)\r"; exp_continue}
  "Name of the storage backend to use*: " {send "$env(poolDriver)\r"; exp_continue}
  "Create a new * pool?*: " {send "yes\r"; exp_continue}
  "Size in GiB of the new loop device*: " {send "1GiB\r"; exp_continue}
  "Name of the existing CEPH cluster*: " {send "\r"; exp_continue}
  "Name of the OSD storage pool*: " {send "$env(poolName)\r"; exp_continue}
  "Number of placement groups*: " {send "8\r"; exp_continue}
  "Do you want to continue without thin provisioning?*: " {send "yes\r"; exp_continue}
  "(yes/no)*: " {send "no\r"; exp_continue}
  timeout {exit 1}
  eof {exit [lindex [wait] 3]}
}
EOF

  LXD_DIR="${initDir}" lxc query "/1.0/storage-pools/${pool}" | jq --exit-status --arg driver "${driver}" '.driver == $driver'
  [ "$(LXD_DIR="${initDir}" lxc profile device get default root pool)" = "${pool}" ]
  case "${driver}" in
    btrfs|lvm|zfs) [ "$(LXD_DIR="${initDir}" lxc storage get "${pool}" size)" = "1GiB" ] ;;
    ceph) [ "$(LXD_DIR="${initDir}" lxc storage get "${pool}" ceph.osd.pool_name)" = "${pool}" ] ;;
    dir) [ "$(LXD_DIR="${initDir}" lxc storage get "${pool}" source)" = "${initDir}/storage-pools/${pool}" ] ;;
    *) echo "Unknown interactive storage driver: ${driver}" >&2; return 1 ;;
  esac

  LXD_DIR="${initDir}" lxc profile device remove default root
  LXD_DIR="${initDir}" lxc storage delete "${pool}"
  kill_lxd "${initDir}"
}
