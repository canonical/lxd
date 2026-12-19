_ensure_removed() {
  if lxc exec foo -- stat /dev/ttyS0; then
    echo "device should have been removed; $*"
    false
  fi
}

_unix_dev_test() {
    lxc start foo
    lxc config device add foo tty unix-char "$@"
    lxc exec foo -- stat /dev/ttyS0
    lxc restart foo --force
    lxc exec foo -- stat /dev/ttyS0
    lxc config device remove foo tty
    _ensure_removed "was not hot-removed"
    lxc restart foo --force
    _ensure_removed "removed device re-appeared after container reboot"
    lxc stop foo --force
}

_unix_devs() {
  if [ ! -e /dev/ttyS0 ] || [ ! -e /dev/ttyS1 ]; then
     echo "==> SKIP: /dev/ttyS0 or /dev/ttyS1 are missing"
     return
  fi

  echo "Testing passing char device /dev/ttyS0"
  _unix_dev_test path=/dev/ttyS0

  echo "Testing passing char device 4 64"
  _unix_dev_test path=/dev/ttyS0 major=4 minor=64

  echo "Testing passing char device source=/dev/ttyS0"
  _unix_dev_test source=/dev/ttyS0

  echo "Testing passing char device path=/dev/ttyS0 source=/dev/ttyS0"
  _unix_dev_test path=/dev/ttyS0 source=/dev/ttyS0

  echo "Testing passing char device path=/dev/ttyS0 source=/dev/ttyS1"
  _unix_dev_test path=/dev/ttyS0 source=/dev/ttyS1
}

_ensure_fs_unmounted() {
  if lxc exec foo -- mountpoint /mnt/hello; then
    echo "device should have been removed; $*"
    false
  fi
}

_loop_mounts() {
  configure_loop_device loop_file_1 loop_device_1

  # shellcheck disable=SC2154
  mkfs.ext4 -E assume_storage_prezeroed=1 -m0 -F "${loop_device_1}"

  mkdir -p "${TEST_DIR}/mnt"
  mount "${loop_device_1}" "${TEST_DIR}/mnt"
  touch "${TEST_DIR}/mnt/hello"
  umount -l "${TEST_DIR}/mnt"
  lxc start foo
  lxc config device add foo mnt disk source="${loop_device_1}" path=/mnt
  lxc exec foo -- stat /mnt/hello
  # Note - we need to add a set_running_config_item to lxc
  # or work around its absence somehow.  Once that's done, we
  # can run the following two lines:
  #lxc exec foo -- reboot
  #lxc exec foo -- stat /mnt/hello
  lxc restart foo --force
  lxc exec foo -- stat /mnt/hello
  lxc config device remove foo mnt
  _ensure_fs_unmounted "fs should have been hot-unmounted"
  lxc restart foo --force
  _ensure_fs_unmounted "removed fs re-appeared after restart"
  lxc stop foo --force

  # shellcheck disable=SC2154
  deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
}

_mount_order() {
  mkdir -p "${TEST_DIR}/order/empty"
  mkdir -p "${TEST_DIR}/order/full"
  touch "${TEST_DIR}/order/full/filler"

  # The idea here is that sometimes (depending on how golang randomizes the
  # config) the empty dir will have the contents of full in it, but sometimes
  # it won't depending on whether the devices below are processed in order or
  # not. This should not be racy, and they should *always* be processed in path
  # order, so the filler file should always be there.
  lxc config device add foo order disk source="${TEST_DIR}/order" path=/mnt
  lxc config device add foo orderFull disk source="${TEST_DIR}/order/full" path=/mnt/empty

  lxc start foo
  lxc exec foo -- cat /mnt/empty/filler
  lxc stop foo --force

  rm -rf "${TEST_DIR}/order"
}

test_config_profiles() {
  # Unset LXD_DEVMONITOR_DIR as this test uses devices in /dev instead of TEST_DIR.
  local OLD_LXD_DEVMONITOR_DIR="${LXD_DEVMONITOR_DIR-}"
  local DEVMONITOR_DIR_WAS_SET="${LXD_DEVMONITOR_DIR+x}"
  unset LXD_DEVMONITOR_DIR
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  ensure_import_testimage

  lxc init testimage foo -s "lxdtest-$(basename "${LXD_DIR}")"
  lxc profile list | grep default

  # setting an invalid config item should error out when setting it, not get
  # into the database and never let the user edit the container again.
  ! lxc config set foo raw.lxc lxc.notaconfigkey=invalid || false

  # validate unsets
  lxc profile set default user.foo bar
  lxc profile show default | grep -F user.foo
  lxc profile unset default user.foo
  ! lxc profile show default | grep -F user.foo || false

  lxc profile device set default eth0 limits.egress 100Mbit
  lxc profile show default | grep -F limits.egress
  lxc profile device unset default eth0 limits.egress
  ! lxc profile show default | grep -F limits.egress || false

  # check that various profile application mechanisms work
  lxc profile create one
  lxc profile create two
  lxc profile assign foo one,two
  lxc list -f json foo | jq --exit-status '.[0].profiles == ["one","two"]'
  lxc profile assign foo ""
  lxc list -f json foo | jq --exit-status '.[0].profiles == []'
  lxc profile apply foo one # backwards compat check with `lxc profile apply`
  lxc list -f json foo | jq --exit-status '.[0].profiles == ["one"]'
  lxc profile assign foo ""
  lxc profile add foo one
  lxc list -f json foo | jq --exit-status '.[0].profiles == ["one"]'
  lxc profile remove foo one
  lxc list -f json foo | jq --exit-status '.[0].profiles == []'

  lxc profile create stdintest
  echo "BADCONF" | lxc profile set stdintest user.user_data -
  lxc profile show stdintest | grep -wF BADCONF
  lxc profile delete stdintest

  echo "BADCONF" | lxc config set foo user.user_data -
  lxc config show foo | grep -wF BADCONF
  lxc config unset foo user.user_data

  mkdir -p "${TEST_DIR}/mnt1"
  lxc config device add foo mnt1 disk source="${TEST_DIR}/mnt1" path=/mnt1 readonly=true
  lxc profile create onenic
  lxc profile device add onenic eth0 nic nictype=p2p
  lxc profile assign foo onenic
  lxc profile create unconfined

  lxc profile set unconfined raw.lxc "lxc.apparmor.profile=unconfined"

  lxc profile assign foo onenic,unconfined

  # test profile rename
  lxc profile create foo
  lxc profile rename foo bar
  ! lxc profile list | grep -wF foo || false  # the old name is gone
  lxc profile delete bar

  [ "$(lxc config device get foo mnt1 path)" = "/mnt1" ]
  [ "$(lxc config get --property foo profiles)" = "[onenic unconfined]" ]
  lxc profile list | grep -wF onenic
  [ "$(lxc profile device get onenic eth0 nictype)" = "p2p" ]

  # test setting limits.cpu.pin_strategy at the local config and profile level
  ! lxc config set foo limits.cpu.pin_strategy=auto || false
  [ "$(lxc config get foo limits.cpu.pin_strategy || echo fail)" = "" ]
  lxc profile set default limits.cpu.pin_strategy=auto
  ! lxc profile set default limits.cpu=1-2 || false # test adding a cpu limit with limits.cpu.pin_strategy set (should fail)
  lxc profile unset default limits.cpu.pin_strategy

  # test live-adding a nic
  veth_host_name="veth$$"
  lxc start foo
  lxc exec foo -- grep "/mnt1.*ro," /proc/self/mountinfo
  ! lxc config show foo | grep -F "raw.lxc" || false
  lxc config show foo --expanded | grep -F "raw.lxc"
  ! lxc config show foo | grep -vF "volatile.eth0" | grep -wF "eth0" || false
  lxc config show foo --expanded | grep -vF "volatile.eth0" | grep -wF "eth0"
  lxc config device add foo eth2 nic nictype=p2p name=eth10 host_name="${veth_host_name}"
  lxc exec foo -- ip link | grep -wF eth0
  lxc exec foo -- ip link | grep -wF eth10
  lxc config device list foo | grep -wF eth2
  lxc config device remove foo eth2

  # test live-adding a disk
  mkdir "${TEST_DIR}/mnt2"
  touch "${TEST_DIR}/mnt2/hosts"
  lxc config device add foo mnt2 disk source="${TEST_DIR}/mnt2" path=/mnt2 readonly=true
  lxc exec foo -- grep "/mnt2.*ro," /proc/self/mountinfo
  lxc exec foo -- ls /mnt2/hosts
  lxc restart --force foo
  lxc exec foo -- ls /mnt2/hosts
  lxc config device remove foo mnt2
  ! lxc exec foo -- ls /mnt2/hosts || false
  lxc restart --force foo
  ! lxc exec foo -- ls /mnt2/hosts || false
  lxc stop foo --force

  lxc config set foo user.prop value
  [ "$(lxc list -f csv -c n user.prop=value)" = "foo" ]
  lxc config unset foo user.prop

  # Test for invalid raw.lxc
  ! lxc config set foo raw.lxc a || false
  ! lxc profile set default raw.lxc a || false

  if [ "$(lxc list -f csv -c n user.prop=value)" != "" ]; then
    echo "property unset failed"
    false
  fi

  if lxc config set foo user.prop 2>/dev/null; then
    echo "property set succeeded when it shouldn't have"
    false
  fi

  # Test unsetting config keys
  lxc config set core.metrics_authentication false
  [ "$(lxc config get core.metrics_authentication)" = "false" ]

  lxc config unset core.metrics_authentication
  [ -z "$(lxc config get core.metrics_authentication || echo fail)" ]

  # Validate user.* keys
  ! lxc config set user.⍾ foo || false
  lxc config set user.foo bar
  lxc config unset user.foo

  # Test unsetting multiple keys at once
  lxc config set foo user.prop1=value1 user.prop2=value2
  lxc config unset foo user.prop1 user.prop2
  [ -z "$(lxc config get foo user.prop1 || echo fail)" ]
  [ -z "$(lxc config get foo user.prop2 || echo fail)" ]

  lxc config set user.foo=bar user.bar=baz
  lxc config unset user.foo user.bar
  [ -z "$(lxc config get user.foo || echo fail)" ]
  [ -z "$(lxc config get user.bar || echo fail)" ]

  _unix_devs

  _loop_mounts

  _mount_order

  _config_injection_validation

  _profile_update_keeps_instance_config

  _custom_volume_rename_updates_users

  lxc delete foo

  rm -rf "${TEST_DIR}/mnt1"
  rm -rf "${TEST_DIR}/mnt2"

  lxc launch testimage foo -s "lxdtest-$(basename "${LXD_DIR}")" -p onenic -p unconfined

  [ "$(lxc exec foo -- cat /proc/self/attr/current)" = "unconfined" ]
  lxc exec foo -- ls /sys/class/net | grep -wF eth0

  lxc delete --force foo

  # Restore LXD_DEVMONITOR_DIR
  if [ -n "${DEVMONITOR_DIR_WAS_SET}" ]; then
    export LXD_DEVMONITOR_DIR="${OLD_LXD_DEVMONITOR_DIR}"
  fi
}


_config_injection_validation() {
  sub_test "Verify seccomp syscall lists and volatile hwaddr keys reject injected content"
  for key in security.syscalls.allow security.syscalls.deny; do
    ! lxc config set foo "${key}" $'read\n[all]\nmount notify' || false
    ! lxc config set foo "${key}" "[all]" || false
    ! lxc config set foo "${key}" "mknod notify" || false
    ! lxc config set foo "${key}" "allowlist" || false
    lxc config set foo "${key}" $'keyctl errno 38\nadd_key'
    lxc config unset foo "${key}"
  done

  ! lxc config set foo volatile.eth0.hwaddr $'00:16:3e:00:00:01\nfoo,bar' || false
  ! lxc config set foo volatile.eth0.hwaddr "00:16:3e:00:00:01,set:foo" || false
  lxc config set foo volatile.eth0.hwaddr 00:16:3e:00:00:01
  lxc config unset foo volatile.eth0.hwaddr
}

_profile_update_keeps_instance_config() {
  sub_test "Verify updating a profile keeps the instance's own config, devices and description"
  lxc profile create keepprof
  lxc profile add foo keepprof
  lxc config set foo user.keep=1
  lxc config device add foo keepdev unix-char path=/dev/keepdev source=/dev/null

  lxc profile set keepprof user.profile=1
  [ "$(lxc config get foo user.keep)" = "1" ]
  lxc config device get foo keepdev path | grep -xF /dev/keepdev
  [ "$(lxc config get foo user.profile --expanded)" = "1" ]

  lxc profile rename keepprof keepprof2
  lxc config device remove foo keepdev
  lxc config unset foo user.keep
  lxc profile remove foo keepprof2
  lxc profile delete keepprof2
}

_custom_volume_rename_updates_users() {
  local pool
  pool="lxdtest-$(basename "${LXD_DIR}")"

  sub_test "Verify renaming a custom volume updates instance and profile devices"
  lxc storage volume create "${pool}" renamevol1
  lxc config device add foo renamedev disk pool="${pool}" source=renamevol1 path=/mnt/renamevol
  lxc config set foo user.keep=1
  lxc profile create renameprof
  lxc profile device add renameprof renamedev disk pool="${pool}" source=renamevol1 path=/mnt/renamevol2
  lxc profile add foo renameprof

  lxc storage volume rename "${pool}" renamevol1 renamevol2
  [ "$(lxc config device get foo renamedev source)" = "renamevol2" ]
  [ "$(lxc profile device get renameprof renamedev source)" = "renamevol2" ]
  [ "$(lxc config get foo user.keep)" = "1" ]

  lxc profile remove foo renameprof
  lxc profile delete renameprof
  lxc config device remove foo renamedev
  lxc config unset foo user.keep
  lxc storage volume delete "${pool}" renamevol2
}

test_config_edit() {
    local unbuffer=""
    if ! tty -s; then
        unbuffer="$(command -v unbuffer)"
        if [ -z "${unbuffer}" ]; then
            export TEST_UNMET_REQUIREMENT="Requires a terminal or 'unbuffer' command"
            return 0
        fi
    fi

    lxc init --empty foo
    lxc config set foo --property description="hello"
    lxc config show foo | sed 's/^description:.*/description: bar/' | lxc config edit foo
    [ "$(lxc config get foo --property description)" = "bar" ]

    # Check instance name is included in edit screen.
    output=$(EDITOR="cat" ${unbuffer} timeout --foreground 120 "${_LXC}" config edit foo)
    echo "${output}" | grep -xF "name: foo"

    # Check expanded config isn't included in edit screen.
    ! echo "${output}" | grep -F "expanded" || false

    lxc delete foo
}

test_property() {
  ensure_import_testimage

  lxc init --empty foo

  # Set a property of an instance
  lxc config set foo description="a new description" --property
  # Check that the property is set
  [ "$(lxc config get foo description --property)" = "a new description" ]

  # Unset a property of an instance
  lxc config unset foo description --property
  # Check that the property is unset
  [ "$(lxc config get foo description --property || echo fail)" = "" ]

  # Set a property of an instance (bool)
  lxc config set foo ephemeral=true --property
  # Check that the property is set
  [ "$(lxc config get foo ephemeral --property)" = "true" ]

  # Unset a property of an instance (bool)
  lxc config unset foo ephemeral --property
  # Check that the property is unset (i.e false)
  [ "$(lxc config get foo ephemeral --property)" = "false" ]

  # Create a snap of the instance to set its expiration timestamp
  lxc snapshot foo s1
  lxc config set foo/s1 expires_at="2038-03-23T17:38:37.753398689-04:00" --property
  [ "$(lxc config get foo/s1 expires_at --property)" = "2038-03-23 17:38:37.753398689 -0400 -0400" ]
  lxc config show foo/s1 | grep -F "expires_at: 2038-03-23T17:38:37.753398689-04:00"
  lxc config unset foo/s1 expires_at --property
  lxc config show foo/s1 | grep -F "expires_at: 0001-01-01T00:00:00Z"
  lxc delete foo

  # Create a storage volume, create a volume snapshot and set its expiration timestamp
  local storage_pool
  storage_pool="lxdtest-$(basename "${LXD_DIR}")"
  storage_volume="${storage_pool}-vol"

  lxc storage volume create "${storage_pool}" "${storage_volume}" size=1MiB
  lxc launch testimage c1 -s "${storage_pool}"

  # This will create a snapshot named 'snap0'
  lxc storage volume snapshot "${storage_pool}" "${storage_volume}"

  lxc storage volume set "${storage_pool}" "${storage_volume}"/snap0 expires_at="2038-03-23T17:38:37.753398689-04:00" --property
  lxc storage volume show "${storage_pool}" "${storage_volume}/snap0" | grep 'expires_at: 2038-03-23T17:38:37.753398689-04:00'
  lxc storage volume unset "${storage_pool}" "${storage_volume}"/snap0 expires_at --property
  lxc storage volume show "${storage_pool}" "${storage_volume}/snap0" | grep 'expires_at: 0001-01-01T00:00:00Z'

  # Toggle the ephemeral flag on a running instance and check that it is deleted on stop
  lxc config set c1 ephemeral=true --property
  [ "$(lxc config get c1 ephemeral --property)" = "true" ]
  lxc stop -f c1
  [ "$(lxc list -f csv -c n || echo fail)" = "" ]

  lxc storage volume delete "${storage_pool}" "${storage_volume}"
}

test_config_edit_container_snapshot_pool_config() {
    local storage_pool
    storage_pool="lxdtest-$(basename "${LXD_DIR}")"

    lxc init --empty c1 -s "$storage_pool"
    lxc snapshot c1 s1
    # edit the container volume name
    lxc storage volume show "$storage_pool" container/c1 | \
        sed 's/^description:.*/description: bar/' | \
        lxc storage volume edit "$storage_pool" container/c1
    lxc storage volume show "$storage_pool" container/c1 | grep -xF 'description: bar'
    # edit the container snapshot volume name
    lxc storage volume show "$storage_pool" container/c1/s1 | \
        sed 's/^description:.*/description: baz/' | \
        lxc storage volume edit "$storage_pool" container/c1/s1
    lxc storage volume show "$storage_pool" container/c1/s1 | grep -xF 'description: baz'
    lxc delete c1
}

test_container_metadata() {
    ensure_import_testimage
    lxc init testimage c

    # metadata for the container are printed
    lxc config metadata show c | grep -wF BusyBox

    # metadata can be edited
    lxc config metadata show c | sed 's/BusyBox/BB/' | lxc config metadata edit c
    lxc config metadata show c | grep -wF BB

    # templates can be listed
    lxc config template list c | grep -F template.tpl

    # template content can be returned
    lxc config template show c template.tpl | grep -F "name:"

    # templates can be added
    lxc config template create c my.tpl
    lxc config template list c | grep -F my.tpl

    # templates cannot contain some illegal chars
    ! lxc config template create c foo/bar || false
    ! lxc config template create c foo..bar || false

    # template content can be updated
    echo "some content" | lxc config template edit c my.tpl
    lxc config template show c my.tpl | grep -F "some content"

    # templates can be removed
    lxc config template delete c my.tpl
    ! lxc config template list c | grep -F my.tpl || false

    lxc delete c
}

test_container_snapshot_config() {
    local unbuffer=""
    if ! tty -s; then
        unbuffer="$(command -v unbuffer)"
        if [ -z "${unbuffer}" ]; then
            export TEST_UNMET_REQUIREMENT="Requires a terminal or 'unbuffer' command"
            return 0
        fi
    fi

    lxc init --empty foo
    lxc snapshot foo
    [ "$(lxc config get foo/snap0 expires_at --property)" = "0001-01-01 00:00:00 +0000 UTC" ]

    echo 'expires_at: 2100-01-01T00:00:00Z' | lxc config edit foo/snap0
    [ "$(lxc config get foo/snap0 expires_at --property)" = "2100-01-01 00:00:00 +0000 UTC" ]

    # Remove expiry date using zero time
    echo 'expires_at: 0001-01-01T00:00:00Z' | lxc config edit foo/snap0
    [ "$(lxc config get foo/snap0 expires_at --property)" = "0001-01-01 00:00:00 +0000 UTC" ]

    echo 'expires_at: 2100-01-01T00:00:00Z' | lxc config edit foo/snap0
    [ "$(lxc config get foo/snap0 expires_at --property)" = "2100-01-01 00:00:00 +0000 UTC" ]

    # Remove expiry date using empty value
    echo 'expires_at:' | lxc config edit foo/snap0
    [ "$(lxc config get foo/snap0 expires_at --property)" = "0001-01-01 00:00:00 +0000 UTC" ]

    # Check instance name is included in edit screen.
    output=$(EDITOR="cat" ${unbuffer} timeout --foreground 120 "${_LXC}" config edit foo/snap0)
    echo "${output}" | grep -xF "name: snap0"

    # Check expanded config isn't included in edit screen.
    ! echo "${output}" | grep -F "expanded" || false

    lxc delete foo
}

test_container_sysctl() {
  ensure_import_testimage

  # Use a per network namespace sysctl that is writable from within the
  # container and whose value differs from the default (1024).
  local key="net.ipv4.ip_unprivileged_port_start"
  local path="/proc/sys/net/ipv4/ip_unprivileged_port_start"

  # Set at creation time.
  lxc launch testimage c1 --config "linux.sysctl.${key}=1000"
  [ "$(lxc exec c1 -- cat "${path}")" = "1000" ]

  # Set on a running instance (not live-updatable, so applied on next start).
  lxc config set c1 "linux.sysctl.${key}=1001"
  lxc restart c1 --force
  [ "$(lxc exec c1 -- cat "${path}")" = "1001" ]

  # Set through a profile applied to a running instance.
  lxc profile create sysctl
  lxc profile set sysctl "linux.sysctl.${key}=1002"
  lxc config unset c1 "linux.sysctl.${key}"
  lxc profile add c1 sysctl
  lxc restart c1 --force
  [ "$(lxc exec c1 -- cat "${path}")" = "1002" ]

  # Change the key on a profile already attached to a running instance.
  lxc profile set sysctl "linux.sysctl.${key}=1003"
  lxc restart c1 --force
  [ "$(lxc exec c1 -- cat "${path}")" = "1003" ]

  lxc delete --force c1
  lxc profile delete sysctl
}
