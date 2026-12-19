test_network_ovn_cross_project() {
  if ! ovn_enabled; then
    export TEST_UNMET_REQUIREMENT="OVN not configured"
    return
  fi

  setup_ovn

  local uplink_network="xupl$$"
  local ovn_network="xovn$$"
  local project="xproj$$"
  local pool
  pool="$(lxc profile device get default root pool)"

  echo "==> Create an uplink and a default project OVN network shared with a restricted project."
  ip link add xdummy0 type dummy
  lxc network create "${uplink_network}" --type=physical parent=xdummy0 \
    ipv4.gateway=192.0.2.1/24 ipv6.gateway=2001:db8:1:2::1/64 \
    ipv4.ovn.ranges=192.0.2.100-192.0.2.254 ipv6.ovn.ranges=2001:db8:1:2::100-2001:db8:1:2::254 \
    ipv4.routes=192.0.2.0/24,198.51.100.0/24 ipv6.routes=2001:db8:1:2::/64,2001:db8:2::/64
  lxc network create "${ovn_network}" --type=ovn network="${uplink_network}" \
    ipv4.address=10.24.150.1/24 ipv4.nat=true ipv6.address=fd42:bd85:5f89:6293::1/64 ipv6.nat=true
  local router
  router="lxd-net$(lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovn_network}'")-lr"

  lxc project create "${project}" -c features.networks=false -c features.images=false -c features.profiles=true \
    -c restricted=true -c restricted.networks.access="${ovn_network}"
  lxc profile device add default root disk path=/ pool="${pool}" --project "${project}"
  lxc profile device add default eth0 nic network="${ovn_network}" --project "${project}"
  lxc init --empty c1 --project "${project}"

  echo "==> External routes of a NIC on a shared network are limited to the instance project's restricted subnets."
  lxc project set "${project}" restricted.networks.subnets="${uplink_network}:198.51.100.0/26"
  ! lxc config device override c1 eth0 ipv4.routes.external=198.51.100.128/26 --project "${project}" || false
  lxc config device override c1 eth0 ipv4.routes.external=198.51.100.0/26 --project "${project}"
  lxc config device remove c1 eth0 --project "${project}"
  lxc project unset "${project}" restricted.networks.subnets

  echo "==> Internal routes on a shared network are reserved to the network's project."
  ! lxc config device override c1 eth0 ipv4.routes=10.24.150.0/24 --project "${project}" || false
  ! lxc config device override c1 eth0 ipv6.routes=fd42:bd85:5f89:6293::/64 --project "${project}" || false
  lxc project set "${project}" restricted=false
  lxc config device override c1 eth0 ipv4.routes=10.24.151.0/24 --project "${project}"
  lxc snapshot c1 snap-routes --project "${project}"
  lxc config device remove c1 eth0 --project "${project}"
  lxc project set "${project}" restricted=true

  echo "==> Snapshot restores and profile updates can't add internal routes in a restricted project."
  ! lxc restore c1 snap-routes --project "${project}" || false
  ! lxc config device get c1 eth0 ipv4.routes --project "${project}" | grep -F '10.24.151.0/24' || false
  ! ovn-nbctl lr-route-list "${router}" | grep -wF '10.24.151.0/24' || false
  lxc delete c1/snap-routes --project "${project}"
  ! lxc profile device set default eth0 ipv4.routes=10.24.151.0/24 --project "${project}" || false
  [ "$(lxc profile device get default eth0 ipv4.routes --project "${project}" || echo fail)" = "" ]

  local addr_set
  addr_set="lxd_net$(lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovn_network}'")_routes_ip4"

  echo "==> Removing a NIC's routes leaves the router's default route alone."
  lxc init --empty c-route -s "${pool}"
  lxc config device add c-route eth1 nic network="${ovn_network}" ipv4.routes=10.24.152.0/24
  ovn-nbctl lr-route-list "${router}" | grep -wF '10.24.152.0/24'
  lxc config device remove c-route eth1
  ! ovn-nbctl lr-route-list "${router}" | grep -wF '10.24.152.0/24' || false
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'

  echo "==> A NIC can replace the router's default route, which is restored when it is removed."
  lxc config device add c-route eth1 nic network="${ovn_network}" ipv4.address=10.24.150.10 ipv4.routes=0.0.0.0/0
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-int'

  echo "==> The uplink spoofing policy is skipped for a family whose internal addresses include a default route."
  ! ovn-nbctl lr-policy-list "${router}" | grep -F 'lrp-ext"' | grep -F '_ip4' || false
  ovn-nbctl lr-policy-list "${router}" | grep -F 'lrp-ext"' | grep -F '_ip6'

  echo "==> Updating the network keeps the NIC's default route."
  lxc network set "${ovn_network}" user.foo=bar
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-int'
  ! ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext' || false
  lxc network unset "${ovn_network}" user.foo

  echo "==> Deleting a copy that never owned the default route keeps the original NIC's route."
  lxc copy c-route c-copy
  lxc delete c-copy
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-int'
  ovn-nbctl get address_set "${addr_set}" addresses | grep -F '0.0.0.0/0'

  lxc config device remove c-route eth1
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'
  ovn-nbctl lr-policy-list "${router}" | grep -F 'lrp-ext"' | grep -F '_ip4'
  lxc delete c-route

  echo "==> A NIC can't replace a peered network's routes."
  lxc network create ovnpeer --type=ovn network="${uplink_network}"
  local peer_router
  peer_router="lxd-net$(lxd sql global --format csv "SELECT id FROM networks WHERE name = 'ovnpeer'")-lr"
  lxc network peer create "${ovn_network}" topeer ovnpeer
  lxc network peer create ovnpeer fromovn "${ovn_network}"
  lxc init --empty c-peer -s "${pool}"
  ! lxc config device add c-peer eth1 nic network="${ovn_network}" ipv4.routes=0.0.0.0/0 || false
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'
  ovn-nbctl lr-route-list "${peer_router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'
  lxc config device add c-peer eth1 nic network="${ovn_network}" ipv4.routes=10.24.153.0/24
  ovn-nbctl lr-route-list "${peer_router}" | grep -wF '10.24.153.0/24'
  lxc config device remove c-peer eth1
  ! ovn-nbctl lr-route-list "${peer_router}" | grep -wF '10.24.153.0/24' || false
  ovn-nbctl lr-route-list "${peer_router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'

  echo "==> A NIC can't take over another NIC's route on the same network."
  lxc init --empty c-peer2 -s "${pool}"
  lxc config device add c-peer eth1 nic network="${ovn_network}" ipv4.routes=10.24.154.0/24
  ! lxc config device add c-peer2 eth1 nic network="${ovn_network}" ipv4.routes=10.24.154.0/24 || false
  ovn-nbctl lr-route-list "${router}" | grep -wF '10.24.154.0/24'
  ovn-nbctl lr-route-list "${peer_router}" | grep -wF '10.24.154.0/24'
  ovn-nbctl get address_set "${addr_set}" addresses | grep -F '10.24.154.0/24'
  lxc config device remove c-peer eth1
  ! ovn-nbctl lr-route-list "${router}" | grep -wF '10.24.154.0/24' || false
  ! ovn-nbctl lr-route-list "${peer_router}" | grep -wF '10.24.154.0/24' || false
  ! ovn-nbctl get address_set "${addr_set}" addresses | grep -F '10.24.154.0/24' || false
  lxc delete c-peer c-peer2
  lxc network peer delete ovnpeer fromovn
  lxc network peer delete "${ovn_network}" topeer
  lxc network delete ovnpeer

  echo "==> A static address can't take another NIC's dynamic address."
  lxc init --empty c-dyn -n "${ovn_network}" -s "${pool}"
  local net_id dyn_port dyn_ip=""
  net_id="$(lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovn_network}'")"
  dyn_port="lxd-net${net_id}-instance-$(lxc config get c-dyn volatile.uuid)-eth0"
  for _ in $(seq 10); do
    dyn_ip="$(ovn-nbctl get logical_switch_port "${dyn_port}" dynamic_addresses | grep -oE '10\.24\.150\.[0-9]+' || true)"
    [ -n "${dyn_ip}" ] && break
    sleep 0.5
  done
  [ -n "${dyn_ip}" ]
  # On 5.21 an address change re-adds the NIC, which skips creating the port of a NIC with a conflicting
  # address, so the conflict is only reported when starting the NIC.
  lxc config device override c1 eth0 ipv4.address="${dyn_ip}" --project "${project}"
  ! ovn-nbctl list logical_switch_port "lxd-net${net_id}-instance-$(lxc config get c1 volatile.uuid --project "${project}")-eth0" || false
  ! ovn-nbctl find dns "external_ids:lxd_switch_port=lxd-net${net_id}-instance-$(lxc config get c1 volatile.uuid --project "${project}")-eth0" | grep -F _uuid || false
  lxc config device remove c1 eth0 --project "${project}"

  echo "==> An ACL change doesn't create the port of a NIC with a conflicting address."
  lxc network acl create xacl$$
  lxc init --empty c-acl -s "${pool}"
  lxc config device add c-acl eth0 nic network="${ovn_network}" ipv4.address="${dyn_ip}"
  ! lxc config device set c-acl eth0 security.acls=xacl$$ || false
  ! ovn-nbctl list logical_switch_port "lxd-net${net_id}-instance-$(lxc config get c-acl volatile.uuid)-eth0" || false
  lxc delete c-acl
  lxc network acl delete xacl$$
  lxc delete c-dyn

  echo "==> The router drops uplink traffic spoofing the network's internal addresses."
  [ "$(ovn-nbctl lr-policy-list "${router}" | grep -F 'lrp-ext"' | grep -cF '_ip4')" = "1" ]
  [ "$(ovn-nbctl lr-policy-list "${router}" | grep -F 'lrp-ext"' | grep -cF '_ip6')" = "1" ]

  echo "==> Profile changes and snapshot restores can't claim another instance's external route."
  lxc init --empty c-ext -n "${ovn_network}" -s "${pool}"
  lxc config device set c-ext eth0 ipv4.routes.external=198.51.100.192/26
  lxc profile create xprof
  lxc profile device add xprof eth0 nic network="${ovn_network}"
  lxc init --empty c-prof -p default -p xprof -s "${pool}"
  ! lxc profile device set xprof eth0 ipv4.routes.external=198.51.100.192/26 || false
  [ "$(lxc profile device get xprof eth0 ipv4.routes.external || echo fail)" = "" ]
  lxc config device unset c-ext eth0 ipv4.routes.external
  lxc config device override c-prof eth0 ipv4.routes.external=198.51.100.192/26
  lxc snapshot c-prof snap0
  lxc config device remove c-prof eth0
  lxc config device set c-ext eth0 ipv4.routes.external=198.51.100.192/26
  ! lxc restore c-prof snap0 || false
  lxc delete c-prof c-ext
  lxc profile delete xprof

  echo "==> Addresses of instances directly on the uplink can't be claimed through OVN."
  lxc init --empty c-uplink --no-profiles -s "${pool}"
  lxc config device add c-uplink eth0 nic nictype=routed parent=xdummy0 ipv4.address=198.51.100.10
  ! lxc config device override c1 eth0 ipv4.routes.external=198.51.100.0/26 --project "${project}" || false
  ! lxc network forward create "${ovn_network}" 198.51.100.10 || false
  lxc delete c-uplink

  echo "==> Restricted projects can't choose the router MAC address on the uplink."
  lxc project create xmac -c features.networks=true -c restricted=true -c restricted.networks.uplinks="${uplink_network}"
  lxc network create xmacnet --type=ovn network="${uplink_network}" bridge.hwaddr=00:16:3e:aa:bb:cc --project xmac
  local mac_router
  mac_router="lxd-net$(lxd sql global --format csv "SELECT id FROM networks WHERE name = 'xmacnet'")-lr"
  [ "$(ovn-nbctl get logical_router_port "${mac_router}-lrp-ext" mac)" != '"00:16:3e:aa:bb:cc"' ]
  [ "$(ovn-nbctl get logical_router_port "${mac_router}-lrp-int" mac)" = '"00:16:3e:aa:bb:cc"' ]
  lxc network delete xmacnet --project xmac
  lxc project delete xmac

  echo "==> Restricted projects can't use the SNAT address of a network from another project."
  lxc network set "${uplink_network}" ovn.ingress_mode=routed
  lxc network set "${ovn_network}" ipv4.nat.address=198.51.100.200
  ! lxc config device override c1 eth0 ipv4.routes.external=198.51.100.200/32 --project "${project}" || false
  lxc project set "${project}" restricted=false
  lxc config device override c1 eth0 ipv4.routes.external=198.51.100.200/32 --project "${project}"
  lxc config device remove c1 eth0 --project "${project}"
  lxc project set "${project}" restricted=true
  lxc network unset "${ovn_network}" ipv4.nat.address
  lxc network unset "${uplink_network}" ovn.ingress_mode

  echo "==> Changing the uplink re-validates forwards and NIC external routes."
  ip link add xdummy1 type dummy
  lxc network create "${uplink_network}b" --type=physical parent=xdummy1 \
    ipv4.gateway=203.0.113.1/24 ipv4.ovn.ranges=203.0.113.100-203.0.113.254 ipv4.routes=203.0.113.0/24
  lxc network forward create "${ovn_network}" 198.51.100.60
  ! lxc network set "${ovn_network}" network="${uplink_network}b" || false
  [ "$(lxc network get "${ovn_network}" network)" = "${uplink_network}" ]
  lxc network forward delete "${ovn_network}" 198.51.100.60

  echo "==> Internal forwards don't prevent changing the uplink."
  lxc network forward create "${ovn_network}" 10.24.150.200
  lxc network set "${ovn_network}" network="${uplink_network}b"
  lxc network set "${ovn_network}" network="${uplink_network}"
  lxc network forward delete "${ovn_network}" 10.24.150.200
  lxc network delete "${uplink_network}b"
  ip link delete xdummy1

  echo "==> Peering is refused if a running NIC's route would replace the peer network's routes."
  lxc network create ovnpeer --type=ovn network="${uplink_network}"
  peer_router="lxd-net$(lxd sql global --format csv "SELECT id FROM networks WHERE name = 'ovnpeer'")-lr"
  lxc init --empty c-own -s "${pool}"
  lxc config device add c-own eth1 nic network=ovnpeer ipv4.routes=10.24.155.0/24
  lxc init --empty c-peer -s "${pool}"
  lxc config device add c-peer eth1 nic network="${ovn_network}" ipv4.routes=10.24.155.0/24
  lxc network peer create "${ovn_network}" topeer ovnpeer
  ! lxc network peer create ovnpeer fromovn "${ovn_network}" || false
  ovn-nbctl lr-route-list "${peer_router}" | grep -wF '10.24.155.0/24' | grep -F -- '-lrp-int'
  ovn-nbctl lr-route-list "${peer_router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'
  ovn-nbctl lr-route-list "${router}" | grep -F '0.0.0.0/0' | grep -wF 'lrp-ext'
  lxc network peer show "${ovn_network}" topeer | grep -xF 'status: Pending'
  ! ovn-nbctl lr-policy-list "${router}" | grep -F 'lrp-peer-net' || false
  ! ovn-nbctl lr-policy-list "${peer_router}" | grep -F 'lrp-peer-net' || false
  lxc delete c-own c-peer
  lxc network peer delete "${ovn_network}" topeer
  lxc network delete ovnpeer

  echo "==> Cleanup."
  lxc delete c1 --project "${project}"
  lxc profile device remove default eth0 --project "${project}"
  lxc profile device remove default root --project "${project}"
  lxc project delete "${project}"
  lxc network delete "${ovn_network}"
  lxc network delete "${uplink_network}"
  ip link delete xdummy0

  unset_ovn_configuration
}
