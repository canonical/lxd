test_init_preseed() {
  # - lxd init --preseed
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")
  LXD_INIT_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_INIT_DIR}" false

  (
    set -e
    # shellcheck disable=SC2034
    LXD_DIR=${LXD_INIT_DIR}

    storage_pool="lxdtest-$(basename "${LXD_DIR}")-data"
    storage_volume="${storage_pool}-volume"
    local config_key=source config_value
    case "${lxd_backend}" in
      zfs)
        config_value="lxdtest-$(basename "${LXD_DIR}")-preseed-pool"
        configure_loop_device loop_file_4 loop_device_4
        # shellcheck disable=SC2154
        zpool create -f -m none -O compression=on "${config_value}" "${loop_device_4}"
        ;;
      ceph)
        config_key=ceph.osd.pool_name
        config_value="${storage_pool}"
        ;;
      btrfs|lvm)
        config_key=size
        config_value=1GiB
        ;;
      dir)
        config_value="${LXD_DIR}/storage-pools/${storage_pool}"
        ;;
      pure)
        config_key=pure.mode
        config_value="${PURE_MODE:-nvme/tcp}"
        ;;
      *) echo "Unknown preseed storage driver: ${lxd_backend}" >&2; return 1 ;;
    esac

    lxd init --preseed <<EOF
config:
  core.https_address: 127.0.0.1:9999
  images.auto_update_interval: 15
storage_pools:
- name: ${storage_pool}
  driver: ${lxd_backend}
  config: $(set -e; _init_preseed_pool_config "${config_key}" "${config_value}")
storage_volumes:
- name: ${storage_volume}
  pool: ${storage_pool}
  config:
    size: ${DEFAULT_VOLUME_SIZE}
networks:
- name: lxdt$$
  type: bridge
  config:
    ipv4.address: none
    ipv6.address: none
profiles:
- name: default
  devices:
    root:
      path: /
      pool: ${storage_pool}
      type: disk
- name: test-profile
  description: "Test profile"
  config:
    limits.memory: 2GiB
  devices:
    test0:
      name: test0
      nictype: bridged
      parent: lxdt$$
      type: nic
EOF

    lxc info | grep -F 'core.https_address: 127.0.0.1:9999'
    lxc info | grep -F 'images.auto_update_interval: "15"'
    lxc network list | grep -wF "lxdt$$"
    lxc query "/1.0/storage-pools/${storage_pool}" | jq --exit-status --arg driver "${lxd_backend}" \
      --arg key "${config_key}" --arg value "${config_value}" '.driver == $driver and .config[$key] == $value'
    lxc storage volume list "${storage_pool}" | grep -wF "${storage_volume}"
    lxc profile list | grep -wF "test-profile"
    lxc profile show default | grep -wF "pool: ${storage_pool}"
    lxc profile show test-profile | grep -wF "limits.memory: 2GiB"
    lxc profile show test-profile | grep -wF "nictype: bridged"
    lxc profile show test-profile | grep -wF "parent: lxdt$$"
    echo -ne 'config: {}\ndevices: {}' | lxc profile edit default
    lxc profile delete test-profile
    lxc network delete lxdt$$
    lxc storage volume delete "${storage_pool}" "${storage_volume}"
    lxc storage delete "${storage_pool}"

    if [ "$lxd_backend" = "zfs" ]; then
        # shellcheck disable=SC2154
        deconfigure_loop_device "${loop_file_4}" "${loop_device_4}"
    fi
  )
  kill_lxd "${LXD_INIT_DIR}"
}

_init_preseed_pool_config() {
  if [ "${1}" = pure.mode ]; then
    pure_pool_config
  else
    jq --exit-status --null-input --compact-output --arg key "${1}" --arg value "${2}" '{($key): $value}'
  fi
}
