test_container_devices_nic_physical() {
  ensure_import_testimage

  ctName="nt$$"
  dummyMAC="aa:3b:97:97:0f:d5"
  ctMAC="0a:92:a7:0d:b7:d9"

  networkName="testnet"

  # Create dummy interface for use as parent.
  ip link add "${ctName}" address "${dummyMAC}" type dummy

  # Record how many nics we started with.
  startNicCount=$(find /sys/class/net | wc -l)

  # Create test container from default profile.
  lxc init testimage "${ctName}"

  # Add physical device to container/
  lxc config device add "${ctName}" eth0 nic \
    nictype=physical \
    parent="${ctName}" \
    name=eth0 \
    mtu=1400 \
    hwaddr="${ctMAC}"

  # Launch container and check it has nic applied correctly.
  lxc start "${ctName}"

  # Check custom MTU is applied if feature available in LXD.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth0/mtu)" != "1400" ]; then
    echo "mtu invalid"
    false
  fi

  # Check custom MAC is applied in container.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth0/address)" != "${ctMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Check volatile cleanup on stop.
  lxc stop -f "${ctName}"
  if lxc config show "${ctName}" | grep volatile.eth0 ; then
    echo "unexpected volatile key remains"
    false
  fi

  # Check original MTU is restored on physical device.
  if [ "$(< /sys/class/net/"${ctName}"/mtu)" != "1500" ]; then
    echo "mtu invalid"
    false
  fi

  # Check original MAC is restored on physical device.
   if [ "$(< /sys/class/net/"${ctName}"/address)" != "${dummyMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Remove boot time physical device and check MTU is restored.
  lxc start "${ctName}"
  lxc config device remove "${ctName}" eth0

  # Check original MTU is restored on physical device.
  if [ "$(< /sys/class/net/"${ctName}"/mtu)" != "1500" ]; then
    echo "mtu invalid"
    false
  fi

  # Check original MAC is restored on physical device.
   if [ "$(< /sys/class/net/"${ctName}"/address)" != "${dummyMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Test hot-plugging physical device based on vlan parent.
  # Make the MTU higher than the original boot time 1400 MTU above to check that the
  # parent device's MTU is reset on removal to the pre-boot value on host (expect >=1500).
  ip link set "${ctName}" up #VLAN requires parent nic be up.
  lxc config device add "${ctName}" eth0 nic \
    nictype=physical \
    parent="${ctName}" \
    name=eth0 \
    vlan=10 \
    hwaddr="${ctMAC}" \
    mtu=1401 #Higher than 1400 boot time value above

  # Check custom MTU is applied if feature available in LXD.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth0/mtu)" != "1401" ]; then
    echo "mtu invalid"
    false
  fi

  # Check custom MAC is applied in container.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth0/address)" != "${ctMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Remove hot-plugged physical device and check MTU is restored.
  lxc config device remove "${ctName}" eth0

  # Check original MTU is restored on physical device.
  if [ "$(< /sys/class/net/"${ctName}"/mtu)" != "1500" ]; then
    echo "mtu invalid"
    false
  fi

  # Check original MAC is restored on physical device.
   if [ "$(< /sys/class/net/"${ctName}"/address)" != "${dummyMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Test hot-plugging physical device based on existing parent.
  # Make the MTU higher than the original boot time 1400 MTU above to check that the
  # parent device's MTU is reset on removal to the pre-boot value on host (expect >=1500).
  lxc config device add "${ctName}" eth0 nic \
    nictype=physical \
    parent="${ctName}" \
    name=eth0 \
    hwaddr="${ctMAC}" \
    mtu=1402 #Higher than 1400 boot time value above

  # Check custom MTU is applied if feature available in LXD.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth0/mtu)" != "1402" ]; then
    echo "mtu invalid"
    false
  fi

  # Check custom MAC is applied in container.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth0/address)" != "${ctMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Test removing a physical device an check its MTU gets restored to default 1500 mtu
  lxc config device remove "${ctName}" eth0

  # Check original MTU is restored on physical device.
  if [ "$(< /sys/class/net/"${ctName}"/mtu)" != "1500" ]; then
    echo "mtu invalid"
    false
  fi

  # Check original MAC is restored on physical device.
   if [ "$(< /sys/class/net/"${ctName}"/address)" != "${dummyMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # Test hot-plugging physical device based on existing parent with new name that LXC doesn't know about.
  lxc config device add "${ctName}" eth1 nic \
    nictype=physical \
    parent="${ctName}" \
    hwaddr="${ctMAC}" \
    mtu=1402 #Higher than 1400 boot time value above

  # Stop the container, LXC doesn't know about the nic, so we will rely on LXD to restore it.
  lxc stop -f "${ctName}"

  # Check original MTU is restored on physical device.
  if [ "$(< /sys/class/net/"${ctName}"/mtu)" != "1500" ]; then
    echo "mtu invalid"
    false
  fi

  # Check original MAC is restored on physical device.
   if [ "$(< /sys/class/net/"${ctName}"/address)" != "${dummyMAC}" ]; then
    echo "mac invalid"
    false
  fi

  # create a dummy test network of type physical
  lxc network create "${networkName}" --type=physical parent="${ctName}" mtu=1400

  # remove existing device nic of the container
  lxc config device remove "${ctName}" eth1

  # Test adding a physical network to container
  lxc config device add "${ctName}" eth1 nic \
    network="${networkName}"

  # Check that network config has been applied
  if ! lxc config show "${ctName}" | grep -F "network: ${networkName}" ; then
    echo "no network configuration detected"
    false
  fi

  # Check container can start with the physical network configuration
  lxc start "${ctName}"

  # Check custom MTU is applied if feature available in LXD.
  if [ "$(lxc exec "${ctName}" -- cat /sys/class/net/eth1/mtu)" != "1400" ]; then
    echo "mtu invalid"
    false
  fi

  lxc delete "${ctName}" -f

  lxc network delete "${networkName}"

  # Check we haven't left any NICS lying around.
  endNicCount=$(find /sys/class/net | wc -l)
  if [ "$startNicCount" != "$endNicCount" ]; then
    echo "leftover NICS detected"
    false
  fi

  # Remove dummy interface (should still exist).
  ip link delete "${ctName}"

  if ! modprobe netdevsim; then
    if [[ "$(uname -r)" =~ -azure$ ]]; then
      echo "==> SKIP: netdevsim.ko is missing, skipping returned device check"
      return
    fi

    install_packages "linux-modules-extra-$(uname -r)"
    modprobe netdevsim
  fi

  sub_test "Check an interface returned in place of the physical device is not restored"
  local nsimID nsimDev
  nsimID="$((RANDOM + 1000))"
  echo "${nsimID} 1" > /sys/bus/netdevsim/new_device
  udevadm settle
  nsimDev="$(basename "/sys/bus/netdevsim/devices/netdevsim${nsimID}/net/"*)"

  lxc launch testimage "${ctName}"
  lxc config device add "${ctName}" eth1 nic nictype=physical parent="${nsimDev}" name=eth1

  # Rename the device inside the container and create a veth under its name.
  lxc exec "${ctName}" -- ip link set eth1 name nsim0
  lxc exec "${ctName}" -- ip link add eth1 type veth peer name peer0

  ! lxc config device remove "${ctName}" eth1 || false
  [ ! -e "/sys/class/net/${nsimDev}" ]

  # A hot-plugged device returns to the host when the instance stops, under the name the instance gave it.
  lxc stop -f "${ctName}"
  [ -e "/sys/bus/netdevsim/devices/netdevsim${nsimID}/net/nsim0" ]

  lxc delete "${ctName}"

  sub_test "Check an interface returned in place of an existing VLAN interface is not restored"
  ip link set nsim0 up
  ip link add link nsim0 name nsim0.20 type vlan id 20
  lxc launch testimage "${ctName}"
  lxc config device add "${ctName}" eth1 nic nictype=physical parent=nsim0 vlan=20 name=eth1
  lxc config device remove "${ctName}" eth1
  [ -e /sys/class/net/nsim0.20 ]

  # Rename the VLAN interface inside the container and create a veth under its name.
  lxc config device add "${ctName}" eth1 nic nictype=physical parent=nsim0 vlan=20 name=eth1
  lxc exec "${ctName}" -- ip link set eth1 name vlan0
  lxc exec "${ctName}" -- ip link add eth1 type veth peer name peer0
  ! lxc config device remove "${ctName}" eth1 || false
  [ ! -e /sys/class/net/nsim0.20 ]

  lxc delete -f "${ctName}"
  echo "${nsimID}" > /sys/bus/netdevsim/del_device
}
