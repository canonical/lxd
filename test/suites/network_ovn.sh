test_network_ovn() {
  if ! ovn_enabled; then
    export TEST_UNMET_REQUIREMENT="OVN not configured"
    return
  fi

  ensure_import_testimage

  # Create an associative array holding table names and the expected number of rows for that table.
  declare -A tables

  reset_row_count() {
    # Populate the array with expected initial values (must be empty).
    # The "Conn" table may have a row depending on the protocol in the connection (so we ignore it).
    tables["ACL"]=0
    tables["Address_Set"]=0
    tables["BFD"]=0
    tables["Copp"]=0
    tables["DHCP_Options"]=0
    tables["DNS"]=0
    tables["Forwarding_Group"]=0
    tables["Gateway_Chassis"]=0
    tables["HA_Chassis"]=0
    tables["HA_Chassis_Group"]=0
    tables["Load_Balancer"]=0
    tables["Load_Balancer_Group"]=0
    tables["Load_Balancer_Health_Check"]=0
    tables["Logical_Router"]=0
    tables["Logical_Router_Policy"]=0
    tables["Logical_Router_Port"]=0
    tables["Logical_Router_Static_Route"]=0
    tables["Logical_Switch"]=0
    tables["Logical_Switch_Port"]=0
    tables["Meter"]=0
    tables["Meter_Band"]=0
    tables["NAT"]=0
    tables["NB_Global"]=0
    tables["Port_Group"]=0
    tables["QoS"]=0
    tables["SSL"]=0

    # NB_Global should always have one row.
    tables["NB_Global"]=1
  }

  # Function to assert that the associative array matches what is in the northbound database.
  assert_row_count() {
    local count table_name
    for table_name in "${!tables[@]}"; do
      count="${tables[${table_name}]}"
      echo "Checking ${table_name} has ${count} rows..."
      [ "$(ovn-nbctl --format csv --no-headings list "${table_name}" | wc -l)" = "${count}" ]
    done
  }

  # Validate northbound database is initially empty (so we don't inadvertently break anything).
  reset_row_count
  assert_row_count

  setup_ovn

  uplink_network="uplink$$"
  ovn_network="ovn$$"

  ########################################################################################################################

  echo "Test OVN with an uplink network of type physical."

  echo "Create a dummy physical network for use as an uplink."
  ip link add dummy0 type dummy
  lxc network create "${uplink_network}" --type=physical parent=dummy0

  echo "Set OVN ranges."
  lxc network set "${uplink_network}" ipv4.ovn.ranges=192.0.2.100-192.0.2.254 ipv6.ovn.ranges=2001:db8:1:2::100-2001:db8:1:2::254

  echo "Set IP routes that include OVN ranges."
  lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/24 ipv6.routes=2001:db8:1:2::/64

  # Check invalid bridge.mtu values
  [ "$(! "${_LXC}" network create "${ovn_network}" --type ovn network="${uplink_network}" bridge.mtu=67 2>&1 1>/dev/null)" = 'Error: Invalid value for network "'"${ovn_network}"'" option "bridge.mtu": Out of MTU range (68-16384) "67"' ]
  [ "$(! "${_LXC}" network create "${ovn_network}" --type ovn network="${uplink_network}" bridge.mtu=16385 2>&1 1>/dev/null)" = 'Error: Invalid value for network "'"${ovn_network}"'" option "bridge.mtu": Out of MTU range (68-16384) "16385"' ]

  echo "Create an OVN network."
  lxc network create "${ovn_network}" --type ovn network="${uplink_network}"
  lxc network create "${ovn_network}_jumbo" --type ovn network="${uplink_network}" bridge.mtu=8942
  [ "$(lxc network get "${ovn_network}" bridge.mtu || echo fail)" = "1442" ] # check auto mtu calculation works.
  [ "$(lxc network get "${ovn_network}_jumbo" bridge.mtu || echo fail)" = "8942" ]

  echo "Check that no forward can be created with a listen address that is not in the uplink's routes."
  ! lxc network forward create "${ovn_network}" 192.0.3.1 || false
  ! lxc network forward create "${ovn_network}" 2001:db8:1:3::1 || false

  echo "Check that no forward can be created on the uplink with a listen address that overlaps with OVN ranges."
  ! lxc network forward create "${ovn_network}" 192.0.2.100 || false
  ! lxc network forward create "${ovn_network}" 2001:db8:1:2::100 || false

  echo "Create a couple of forwards outside of OVN ranges but on the same network."
  lxc network forward create "${ovn_network}" 192.0.2.10
  lxc network forward create "${ovn_network}" 2001:db8:1:2::10

  echo "Check that removing IP routes on uplink for existing OVN forwards fails."
  ! lxc network unset "${uplink_network}" ipv4.routes || false
  ! lxc network unset "${uplink_network}" ipv6.routes || false

  echo "Clean up forwards."
  lxc network forward delete "${ovn_network}" 192.0.2.10
  lxc network forward delete "${ovn_network}" 2001:db8:1:2::10

  echo "Check that no load balancer can be created with a listen address that is not in the uplink's routes."
  ! lxc network load-balancer create "${ovn_network}" 192.0.3.1 || false
  ! lxc network load-balancer create "${ovn_network}" 2001:db8:1:3::1 || false

  echo "Check that no load balancer can be created with a listen address that overlaps with the uplink's OVN ranges."
  ! lxc network load-balancer create "${ovn_network}" 192.0.2.100 || false
  ! lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::100 || false

  echo "Create a couple of load balancers outside of OVN ranges but on the same network."
  lxc network load-balancer create "${ovn_network}" 192.0.2.10
  lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::10

  echo "Check that removing IP routes on uplink for existing OVN load balancers fails."
  ! lxc network unset "${uplink_network}" ipv4.routes || false
  ! lxc network unset "${uplink_network}" ipv6.routes || false

  echo "Clean up load balancers."
  lxc network load-balancer delete "${ovn_network}" 192.0.2.10
  lxc network load-balancer delete "${ovn_network}" 2001:db8:1:2::10

  echo "Check that instance NIC passthrough with ipv4.routes.external does not allow using IPs from OVN range."
  ! lxc launch testimage c1 -n "${ovn_network}" -d eth0,ipv4.routes.external=192.0.2.100/32 || false

  echo "Check that instance NIC passthrough with ipv6.routes.external does not allow using IPs from OVN range."
  ! lxc launch testimage c2 -n "${ovn_network}" -d eth0,ipv6.routes.external=2001:db8:1:2::100/128 || false

  echo "Check that instance NIC passthrough with ipv4.routes.external allows using IPs outside of OVN ranges but on the same network."
  lxc launch testimage c1 -n "${ovn_network}" -d eth0,ipv4.routes.external=192.0.2.10/32

  echo "Check that instance NIC passthrough with ipv6.routes.external allows using IPs outside of OVN ranges but on the same network."
  lxc launch testimage c2 -n "${ovn_network}" -d eth0,ipv6.routes.external=2001:db8:1:2::10/128

  echo "Check that c1 eth0 MTU is set to bridge.mtu value in container matches br-int on host side to avoid lowering."
  c1Eth0Hostname="$(lxc config get c1 volatile.eth0.host_name)"
  [ "$(< "/sys/class/net/${c1Eth0Hostname}/mtu")" = "1500" ]
  [ "$(lxc exec c1 -- cat /sys/class/net/eth0/mtu)" = "1442" ]

  lxc launch testimage c3 -n "${ovn_network}_jumbo"
  c3Eth0Hostname="$(lxc config get c3 volatile.eth0.host_name)"
  [ "$(< "/sys/class/net/${c3Eth0Hostname}/mtu")" = "8942" ]
  [ "$(lxc exec c3 -- cat /sys/class/net/eth0/mtu)" = "8942" ]

  if [ "${LXD_VM_TESTS}" != "0" ]; then
    ensure_import_ubuntu_vm_image

    local pool orig_volume_size
    pool="lxdtest-$(basename "${LXD_DIR}")"
    orig_volume_size="$(lxc storage get "${pool}" volume.size)"
    if [ -n "${orig_volume_size:-}" ]; then
      echo "==> Override the volume.size to accommodate a large VM"
      lxc storage set "${pool}" volume.size "${SMALLEST_VM_ROOT_DISK}"
    fi

    lxc launch ubuntu-vm v1 --vm --config limits.memory=384MiB --device "${SMALL_VM_ROOT_DISK}" -n "${ovn_network}"
    v1Eth0Hostname="$(lxc config get v1 volatile.eth0.host_name)"
    [ "$(< "/sys/class/net/${v1Eth0Hostname}/mtu")" = "1500" ]
    waitInstanceReady v1
    [ "$(lxc exec v1 -- cat /sys/class/net/enp5s0/mtu)" = "1442" ]
    lxc stop --force v1

    lxc config device set v1 eth0 network "${ovn_network}_jumbo"
    lxc start v1
    v1Eth0Hostname="$(lxc config get v1 volatile.eth0.host_name)"
    [ "$(< "/sys/class/net/${v1Eth0Hostname}/mtu")" = "8942" ]
    waitInstanceReady v1
    [ "$(lxc exec v1 -- cat /sys/class/net/enp5s0/mtu)" = "8942" ]
    lxc delete --force v1

    if [ -n "${orig_volume_size:-}" ]; then
      echo "==> Restore the volume.size"
      lxc storage set "${pool}" volume.size "${orig_volume_size}"
    fi
  fi

  echo "Clean up instances."
  lxc delete --force c1 c2 c3

  lxc network delete "${ovn_network}_jumbo"

  echo "Check that removing IP routes on uplink works when there are no dependent OVN forwards."
  lxc network set "${uplink_network}" ipv4.routes= ipv6.routes=

  echo "Set ipv4.gateway and ipv6.gateway for the uplink."
  lxc network set "${uplink_network}" ipv4.gateway=192.0.2.1/24 ipv6.gateway=2001:db8:1:2::1/64

  echo "Update the uplink's ipv4.routes and ipv6.routes to include the gateway addresses."
  lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/29 ipv6.routes=2001:db8:1:2::/125

  echo "Check that automatic allocation does not allocate uplink's ipv4.gateway and ipv6.gateway for forwards."
  auto_allocate_forwards_ip4 "192.0.2"
  auto_allocate_forwards_ip6 "2001:db8:1:2"

  echo "Check that automatic allocation does not allocate uplink's ipv4.gateway and ipv6.gateway for load balancers."
  auto_allocate_load_balancers_ip4 "192.0.2"
  auto_allocate_load_balancers_ip6 "2001:db8:1:2"

  echo "Clean up created networks."
  lxc network delete "${ovn_network}"
  lxc network delete "${uplink_network}"
  ip link delete dummy0

  ########################################################################################################################

  echo "Test OVN with an uplink network of type bridge."

  echo "Create a bridge for use as an uplink."
  lxc network create "${uplink_network}" \
      ipv4.address=10.10.10.1/24 ipv4.nat=true \
      ipv4.dhcp.ranges=10.10.10.2-10.10.10.199 \
      ipv4.ovn.ranges=10.10.10.200-10.10.10.254 \
      ipv6.address=fd42:4242:4242:1010::1/64 ipv6.nat=true \
      ipv6.ovn.ranges=fd42:4242:4242:1010::200-fd42:4242:4242:1010::254 \
      ipv4.routes=192.0.2.0/24 ipv6.routes=2001:db8:1:2::/64

  echo "Check that no forward can be created on the uplink bridge with a listen address that overlaps with OVN ranges."
  ! lxc network forward create "${uplink_network}" 10.10.10.200 || false
  ! lxc network forward create "${uplink_network}" fd42:4242:4242:1010::200 || false

  echo "==> Create an OVN network with ipv6.address initially disabled."
  lxc network create "${ovn_network}" --type ovn network="${uplink_network}" \
      ipv4.address=10.24.140.1/24 ipv4.nat=true \
      ipv6.address=none

  echo "==> Change the network's ipv4.address to 10.24.140.1/12."
  lxc network set "${ovn_network}" ipv4.address=10.24.140.1/12

  echo "==> Enable ipv6.address for the network."
  lxc network set "${ovn_network}" ipv6.address=fd42:bd85:5f89:5293::1/64 ipv6.nat=true

  echo "==> Change the network's ipv4.address back to 10.24.140.1/24."
  lxc network set "${ovn_network}" ipv4.address=10.24.140.1/24

  # Check this created the correct number of entries.
  tables["ACL"]=31
  tables["Address_Set"]=2
  tables["DHCP_Options"]=2
  tables["HA_Chassis"]=1
  tables["HA_Chassis_Group"]=1
  tables["Logical_Router"]=1
  tables["Logical_Router_Policy"]=5 # Includes the 2 uplink anti-spoofing drop policies.
  tables["Logical_Router_Port"]=2
  tables["Logical_Router_Static_Route"]=2
  tables["Logical_Switch"]=2
  tables["Logical_Switch_Port"]=3
  tables["NAT"]=2
  tables["Port_Group"]=1
  assert_row_count

  ovn_network_id="$(lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovn_network}'")"

  # Check expected chassis and chassis group are created.
  chassis_group_name="lxd-net${ovn_network_id}"
  chassis_id="$(ovn-nbctl --format json get ha_chassis_group "${chassis_group_name}" ha_chassis | tr -d '[]')"
  ovn-nbctl get ha_chassis "${chassis_id}" priority

  # Check expected logical router has the correct name.
  logical_router_name="${chassis_group_name}-lr"
  ovn-nbctl get logical_router "${logical_router_name}" options

  # Get the expected MTU. This can be different when in different environments. Below replicates logic in LXD
  # for setting the optimal MTU when it isn't specified on network creation.
  mtu=1500
  geneve_overhead=58 # IPv4 overhead

  ovn_encap_ip="$(ovs-vsctl get open_vswitch . external_ids:ovn-encap-ip | tr -d '"')"
  if [[ "${ovn_encap_ip}" =~ .*:.* ]]; then
    geneve_overhead=78 # IPv6 overhead
  fi

  ovn_encap_iface_name="$(ip -json address | jq --raw-output --exit-status '.[] | select(.addr_info | .[] | .local == "'"${ovn_encap_ip}"'" ) | .ifname')"
  ovn_encap_iface_mtu="$(< "/sys/class/net/${ovn_encap_iface_name}/mtu")"

  # MTU is 1500 if overlay MTU is greater than or equal to 1500 plus the overhead.
  # Otherwise it is 1500 minus the overhead.
  if [ "${ovn_encap_iface_mtu}" -lt $((mtu+geneve_overhead)) ]; then
    mtu=$((mtu-geneve_overhead))
  fi

  # Check external logical router port exists and has default gateway MTU.
  external_router_port_name="${logical_router_name}-lrp-ext"
  [ "$(ovn-nbctl get logical_router_port "${external_router_port_name}" options:gateway_mtu)" = '"'"${mtu}"'"' ]

  # Check IPs.
  ovn-nbctl get logical_router_port "${external_router_port_name}" networks | jq --exit-status '.[0] == "10.10.10.200/24"'
  ovn-nbctl get logical_router_port "${external_router_port_name}" networks | jq --exit-status '.[1] == "fd42:4242:4242:1010::200/64"'

  # Internal logical router port exists and has default gateway MTU.
  internal_router_port_name="${logical_router_name}-lrp-int"
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" options:gateway_mtu)" = '"'"${mtu}"'"' ]

  # Check ipv6 RA configs.
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" ipv6_ra_configs:address_mode)" = "dhcpv6_stateless" ]
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" ipv6_ra_configs:dnssl)" = "lxd" ]
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" ipv6_ra_configs:max_interval)" = '"60"' ]
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" ipv6_ra_configs:min_interval)" = '"30"' ]
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" ipv6_ra_configs:rdnss)" = '"fd42:4242:4242:1010::1"' ]
  [ "$(ovn-nbctl get logical_router_port "${internal_router_port_name}" ipv6_ra_configs:send_periodic)" = '"true"' ]

  # Check IPs.
  ovn-nbctl get logical_router_port "${internal_router_port_name}" networks | jq --exit-status '.[0] == "10.24.140.1/24"'
  ovn-nbctl get logical_router_port "${internal_router_port_name}" networks | jq --exit-status '.[1] == "fd42:bd85:5f89:5293::1/64"'

  # Check external switch is created.
  external_switch_name="${chassis_group_name}-ls-ext"
  ovn-nbctl get logical_switch "${external_switch_name}" other_config

  # Check internal switch settings.
  internal_switch_name="${chassis_group_name}-ls-int"
  [ "$(ovn-nbctl get logical_switch "${internal_switch_name}" other_config:exclude_ips)" = '"10.24.140.1"' ]
  [ "$(ovn-nbctl get logical_switch "${internal_switch_name}" other_config:ipv6_prefix)" = '"fd42:bd85:5f89:5293::/64"' ]
  [ "$(ovn-nbctl get logical_switch "${internal_switch_name}" other_config:subnet)" = '"10.24.140.0/24"' ]
  [ "$(ovn-nbctl get logical_switch "${internal_switch_name}" load_balancer | tr -d '[]' | awk -F, '{print NF}')" = "0" ]

  # Check external switch port settings (provider).
  provider_external_switch_port_name="${external_switch_name}-lsp-provider"
  [ "$(ovn-nbctl get logical_switch_port "${provider_external_switch_port_name}" type)" = "localnet" ]
  [ "$(ovn-nbctl get logical_switch_port "${provider_external_switch_port_name}" options:network_name)" = "${uplink_network}" ]

  # Check external switch port settings (router).
  router_external_switch_port_name="${external_switch_name}-lsp-router"
  [ "$(ovn-nbctl get logical_switch_port "${router_external_switch_port_name}" type)" = "router" ]
  [ "$(ovn-nbctl get logical_switch_port "${router_external_switch_port_name}" options:router-port)" = "${external_router_port_name}" ]
  [ "$(ovn-nbctl get logical_switch_port "${router_external_switch_port_name}" options:nat-addresses)" = "router" ]

  # Check internal switch port settings (router).
  router_internal_switch_port_name="${internal_switch_name}-lsp-router"
  [ "$(ovn-nbctl get logical_switch_port "${router_internal_switch_port_name}" type)" = "router" ]
  [ "$(ovn-nbctl get logical_switch_port "${router_internal_switch_port_name}" options:router-port)" = "${internal_router_port_name}" ]
  [ "$(ovn-nbctl get logical_switch_port "${router_internal_switch_port_name}" options:nat-addresses)" = "router" ]

  # Check port group settings.
  port_group_name="lxd_net${ovn_network_id}"
  [ "$(ovn-nbctl get port_group "${port_group_name}" external_ids:lxd_project_id)" = '"1"' ]
  [ "$(ovn-nbctl get port_group "${port_group_name}" external_ids:lxd_switch)" = "${internal_switch_name}" ]

  # Check address sets.
  address_set_ipv4_name="${port_group_name}_routes_ip4"
  ovn-nbctl get address_set "${address_set_ipv4_name}" addresses | jq --exit-status '.[0] == "10.24.140.0/24"'

  address_set_ipv6_name="${port_group_name}_routes_ip6"
  ovn-nbctl get address_set "${address_set_ipv6_name}" addresses | jq --exit-status '.[0] == "fd42:bd85:5f89:5293::/64"'

  # Check internal switch DHCP options (excluding server_mac address which is random).
  ovn-nbctl --data=bare --no-headings --columns=options find dhcp_options cidr=10.24.140.0/24 | grep -F 'dns_server={10.10.10.1} domain_name="lxd" lease_time=3600 mtu='"${mtu}"' router=10.24.140.1 server_id=10.24.140.1'
  ovn-nbctl --data=bare --no-headings --columns=options find dhcp_options cidr="fd42\:bd85\:5f89\:5293\:\:/64" | grep -F 'dns_server={fd42:4242:4242:1010::1} domain_search="lxd"'

  # Check that uplink volatile address keys cannot be removed when associated network address is set.
  ! lxc network unset "${ovn_network}" volatile.network.ipv4.address || false
  ! lxc network unset "${ovn_network}" volatile.network.ipv6.address || false

  # Check that volatile uplink IPs must be in the allowed ranges specified on the uplink.
  ! lxc network set "${ovn_network}" volatile.network.ipv4.address=10.10.10.199 || false
  ! lxc network set "${ovn_network}" volatile.network.ipv6.address=fd42:4242:4242:1010::199 || false

  sub_test "A chosen OVN router uplink address must be free and in the uplink's allocation space"

  # Keep the server-allocated addresses so the later checks stay stable.
  ovn_uplink_ipv4="$(lxc network get "${ovn_network}" volatile.network.ipv4.address)"
  ovn_uplink_ipv6="$(lxc network get "${ovn_network}" volatile.network.ipv6.address)"

  # A second OVN network gets its own uplink addresses allocated by the server.
  lxc network create "${ovn_network}_b" --type ovn network="${uplink_network}"
  used_uplink_ipv4="$(lxc network get "${ovn_network}_b" volatile.network.ipv4.address)"
  used_uplink_ipv6="$(lxc network get "${ovn_network}_b" volatile.network.ipv6.address)"

  # An in-range uplink IP already used by another OVN network's router cannot be reused.
  ! lxc network set "${ovn_network}" volatile.network.ipv4.address="${used_uplink_ipv4}" || false
  ! lxc network set "${ovn_network}" volatile.network.ipv6.address="${used_uplink_ipv6}" || false

  # An uplink address outside of the uplink's OVN ranges cannot be used.
  ! lxc network set "${ovn_network}" volatile.network.ipv4.address=10.10.10.1 || false
  ! lxc network set "${ovn_network}" volatile.network.ipv6.address=fd42:4242:4242:1010::1 || false

  # A free in-range uplink IP can be selected.
  lxc network set "${ovn_network}" volatile.network.ipv4.address=10.10.10.253
  lxc network set "${ovn_network}" volatile.network.ipv6.address=fd42:4242:4242:1010::253
  [ "$(lxc network get "${ovn_network}" volatile.network.ipv4.address)" = "10.10.10.253" ]
  [ "$(lxc network get "${ovn_network}" volatile.network.ipv6.address)" = "fd42:4242:4242:1010::253" ]

  # Restore the server-allocated addresses.
  lxc network set "${ovn_network}" volatile.network.ipv4.address="${ovn_uplink_ipv4}"
  lxc network set "${ovn_network}" volatile.network.ipv6.address="${ovn_uplink_ipv6}"

  lxc network delete "${ovn_network}_b"

  sub_test "A chosen OVN router uplink address must be free and in the subnet of an uplink without OVN ranges"

  lxc network create "upnr$$" \
      ipv4.address=10.10.20.1/24 ipv4.nat=true \
      ipv6.address=fd42:4242:4242:1020::1/64 ipv6.nat=true

  # The uplink gateway address cannot be used.
  ! lxc network create "ovnr$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.20.1 || false
  ! lxc network create "ovnr$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.20.5 volatile.network.ipv6.address=fd42:4242:4242:1020::1 || false

  # An address outside of the uplink subnet cannot be used.
  ! lxc network create "ovnr$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.21.5 || false
  ! lxc network create "ovnr$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.20.5 volatile.network.ipv6.address=fd42:4242:4242:1021::5 || false

  # A free address in the uplink subnet can be selected.
  lxc network create "ovnr$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.20.5 volatile.network.ipv6.address=fd42:4242:4242:1020::5
  [ "$(lxc network get "ovnr$$" volatile.network.ipv4.address)" = "10.10.20.5" ]
  [ "$(lxc network get "ovnr$$" volatile.network.ipv6.address)" = "fd42:4242:4242:1020::5" ]

  # The address of a different OVN network's router cannot be reused.
  ! lxc network create "ovnq$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.20.5 || false
  ! lxc network create "ovnq$$" --type ovn network="upnr$$" volatile.network.ipv4.address=10.10.20.6 volatile.network.ipv6.address=fd42:4242:4242:1020::5 || false

  lxc network delete "ovnr$$"
  lxc network delete "upnr$$"

  echo "Launch an instance on the OVN network and assert configuration changes."
  lxc launch testimage c1 --network "${ovn_network}"

  # Check that this created the expected number of entries.
  tables["DNS"]=$((tables["DNS"]+1))
  tables["Logical_Switch_Port"]=$((tables["Logical_Switch_Port"]+1))
  assert_row_count

  c1_mac_address="$(lxc query /1.0/instances/c1 | jq --raw-output --exit-status '.config."volatile.eth0.hwaddr"')"
  c1_uuid="$(lxc query /1.0/instances/c1 | jq --raw-output --exit-status '.config."volatile.uuid"')"
  c1_internal_switch_port_name="${chassis_group_name}-instance-${c1_uuid}-eth0"

  # Busybox test image won't bring up the IPv4 interface by itself. Get the address and bring it up.
  c1_ipv4_address="$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" dynamic_addresses | tr -d '"' | cut -d' ' -f 2)"
  c1_ipv6_address="$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" dynamic_addresses | tr -d '"' | cut -d' ' -f 3)"
  lxc exec c1 -- ip -4 addr add "${c1_ipv4_address}/24" dev eth0
  lxc exec c1 -- ip -4 route add default via 10.24.140.1 dev eth0

  # Should now be able to get the same IPv4 address from the instance state.
  lxc query /1.0/instances/c1?recursion=1 | jq --exit-status --arg addr "${c1_ipv4_address}" '.state.network.eth0.addresses | any(.family == "inet" and .address == $addr)'

  # For IPv6, the interface will come up on it's own via SLAAC but we need to wait for DAD.
  wait_for_dad c1 eth0

  # Once up, we can verify the address is the same as in the dynamic addresses of the logical switch port.
  lxc query /1.0/instances/c1?recursion=1 | jq --exit-status --arg addr "${c1_ipv6_address}" '.state.network.eth0.addresses | any(.family == "inet6" and .scope == "global" and .address == $addr)'

  # Assert switch port configuration.
  ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" addresses | jq --exit-status '.[0] == "'"${c1_mac_address}"' dynamic"'
  dynamic_addresses="$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" dynamic_addresses | tr -d '"')"
  [[ " ${dynamic_addresses} " == *" ${c1_mac_address} "* ]]
  [[ " ${dynamic_addresses} " == *" ${c1_ipv4_address} "* ]]
  [[ " ${dynamic_addresses} " == *" ${c1_ipv6_address} "* ]]
  [ "$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" external_ids:lxd_location)" = "none" ] # standalone location.
  [ "$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" external_ids:lxd_switch)" = "${internal_switch_name}" ]

  # Assert DNS configuration.
  dns_entry_uuid="$(ovn-nbctl --format csv --no-headings find dns "external_ids:lxd_switch_port=${c1_internal_switch_port_name}" | cut -d, -f1)"
  [ "$(ovn-nbctl get dns "${dns_entry_uuid}" external_ids:lxd_switch)" = "${internal_switch_name}" ]
  dns_records="$(ovn-nbctl get dns "${dns_entry_uuid}" records:c1.lxd)"
  grep -Fq "${c1_ipv4_address}" <<< "${dns_records}"
  grep -Fq "${c1_ipv6_address}" <<< "${dns_records}"

  # Test DNS resolution.
  [ "$(lxc exec c1 -- nslookup c1.lxd 10.10.10.1 | grep -cF "${c1_ipv6_address}")" = 1 ]
  [ "$(lxc exec c1 -- nslookup c1.lxd fd42:4242:4242:1010::1 | grep -cF "${c1_ipv6_address}")" = 1 ]

  [ "$(lxc exec c1 -- nslookup "${c1_ipv4_address}" 10.10.10.1 | grep -cF c1.lxd)" = 1 ]
  [ "$(lxc exec c1 -- nslookup "${c1_ipv4_address}" fd42:4242:4242:1010::1 | grep -cF c1.lxd)" = 1 ]

  [ "$(lxc exec c1 -- nslookup "${c1_ipv6_address}" 10.10.10.1 | grep -cF c1.lxd)" = 1 ]
  [ "$(lxc exec c1 -- nslookup "${c1_ipv6_address}" fd42:4242:4242:1010::1 | grep -cF c1.lxd)" = 1 ]

  echo "Change dns.domain and assert DNS records and resolution update for running instances."
  lxc network set "${ovn_network}" dns.domain=testdomain.test

  # Check OVN DNS records table reflects new domain.
  dns_records="$(ovn-nbctl get dns "${dns_entry_uuid}" records:c1.testdomain.test)"
  grep -Fq "${c1_ipv4_address}" <<< "${dns_records}"
  grep -Fq "${c1_ipv6_address}" <<< "${dns_records}"

  if ovn-nbctl get dns "${dns_entry_uuid}" records:c1.lxd; then
    echo "c1.lxd record leftover found" >&2
    false
  fi

  # Test DNS resolution with new domain.
  [ "$(lxc exec c1 -- nslookup c1.testdomain.test 10.10.10.1 | grep -cF "${c1_ipv6_address}")" = 1 ]
  [ "$(lxc exec c1 -- nslookup c1.testdomain.test fd42:4242:4242:1010::1 | grep -cF "${c1_ipv6_address}")" = 1 ]

  [ "$(lxc exec c1 -- nslookup "${c1_ipv4_address}" 10.10.10.1 | grep -cF c1.testdomain.test)" = 1 ]
  [ "$(lxc exec c1 -- nslookup "${c1_ipv4_address}" fd42:4242:4242:1010::1 | grep -cF c1.testdomain.test)" = 1 ]

  [ "$(lxc exec c1 -- nslookup "${c1_ipv6_address}" 10.10.10.1 | grep -cF c1.testdomain.test)" = 1 ]
  [ "$(lxc exec c1 -- nslookup "${c1_ipv6_address}" fd42:4242:4242:1010::1 | grep -cF c1.testdomain.test)" = 1 ]

  # Check unsetting dns.domain restores records back to default domain.
  lxc network unset "${ovn_network}" dns.domain
  dns_records="$(ovn-nbctl get dns "${dns_entry_uuid}" records:c1.lxd)"
  grep -Fq "${c1_ipv4_address}" <<< "${dns_records}"
  grep -Fq "${c1_ipv6_address}" <<< "${dns_records}"

  echo "Check that default target address of a network forward cannot be a network address."
  ! lxc network forward create "${ovn_network}" 192.0.2.1 target_address=10.24.140.0 || false
  ! lxc network forward create "${ovn_network}" 2001:db8:1:2::1 target_address=fd42:bd85:5f89:5293:: || false

  echo "Check that default target address of a network forward cannot be a broadcast address."
  ! lxc network forward create "${ovn_network}" 192.0.2.1 target_address=10.24.140.255 || false

  echo "Create a couple of forwards without a target address."
  lxc network forward create "${ovn_network}" 192.0.2.1
  lxc network forward create "${ovn_network}" 2001:db8:1:2::1
  [ "$(ovn-nbctl list load_balancer | grep -cF name)" = 0 ]

  volatile_ip4=$(lxc network get "${ovn_network}" volatile.network.ipv4.address | cut -d/ -f1)
  volatile_ip6=$(lxc network get "${ovn_network}" volatile.network.ipv6.address | cut -d/ -f1)

  echo "Add volatile.network.ipv4.address to the uplink's routes."
  lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/24,"${volatile_ip4}/32"

  echo "Add volatile.network.ipv6.address to the uplink's routes."
  lxc network set "${uplink_network}" ipv6.routes=2001:db8:1:2::/64,"${volatile_ip6}/128"

  echo "Create a forward with a listener on volatile.network.ipv4.address."
  lxc network forward create "${ovn_network}" "${volatile_ip4}"

  echo "Create a forward with a listener on volatile.network.ipv6.address."
  lxc network forward create "${ovn_network}" "${volatile_ip6}"

  echo "Check that the network accepts an update when its forwards use its uplink addresses."
  lxc network set "${ovn_network}" user.foo=bar
  lxc network unset "${ovn_network}" user.foo

  echo "Check that removing IP routes on uplink for existing OVN forwards fails."
  ! lxc network unset "${uplink_network}" ipv4.routes || false
  ! lxc network unset "${uplink_network}" ipv6.routes || false

  echo "Check that the target address of a network forward cannot be a network address."
  ! lxc network forward port add "${ovn_network}" 192.0.2.1 tcp 80 10.24.140.0 80 || false
  ! lxc network forward port add "${ovn_network}" 2001:db8:1:2::1 tcp 80 fd42:bd85:5f89:5293:: 80 || false

  echo "Check that the target address of a network forward cannot be a broadcast address."
  ! lxc network forward port add "${ovn_network}" 192.0.2.1 tcp 80 10.24.140.255 80 || false

  echo "Configure ports for the forwards."
  lxc network forward port add "${ovn_network}" 192.0.2.1 tcp 80 "${c1_ipv4_address}" 80
  lxc network forward port add "${ovn_network}" 2001:db8:1:2::1 tcp 80 "${c1_ipv6_address}" 80
  lxc network forward port add "${ovn_network}" "${volatile_ip4}" udp 162 "${c1_ipv4_address}" 162
  lxc network forward port add "${ovn_network}" "${volatile_ip6}" udp 162 "${c1_ipv6_address}" 162

  echo "Check that forwards are associated with the internal OVN switch."
  [ "$(ovn-nbctl get logical_switch "${internal_switch_name}" load_balancer | tr -d '[]' | awk -F, '{print NF}')" = "4" ]

  echo "Clean up forwards."
  lxc network forward delete "${ovn_network}" 192.0.2.1
  lxc network forward delete "${ovn_network}" 2001:db8:1:2::1
  lxc network forward delete "${ovn_network}" "${volatile_ip4}"
  lxc network forward delete "${ovn_network}" "${volatile_ip6}"

  echo "Create a couple of load balancers."
  lxc network load-balancer create "${ovn_network}" 192.0.2.1
  lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::1
  [ "$(ovn-nbctl list load_balancer | grep -cF name)" = 0 ]

  echo "List load balancers."
  lxc network load-balancer list "${ovn_network}"

  echo "Check that a load balancer with an invalid listen address cannot be created."
  ! lxc network load-balancer create "${ovn_network}" not-a-ip || false

  echo "Create a load balancer with a listener on volatile.network.ipv4.address."
  lxc network load-balancer create "${ovn_network}" "${volatile_ip4}"

  echo "Create a load balancer with a listener on volatile.network.ipv6.address."
  lxc network load-balancer create "${ovn_network}" "${volatile_ip6}"

  echo "Check that removing IP routes on uplink for existing OVN load balancers fails."
  ! lxc network unset "${uplink_network}" ipv4.routes || false
  ! lxc network unset "${uplink_network}" ipv6.routes || false

  echo "Check that target address for load balancer backend cannot be a network address."
  ! lxc network load-balancer backend add "${ovn_network}" 192.0.2.1 test-backend 10.24.140.0 80 || false
  ! lxc network load-balancer backend add "${ovn_network}" 2001:db8:1:2::1 test-backend fd42:bd85:5f89:5293:: 80 || false

  echo "Check that target address for load balancer backend cannot be a broadcast address."
  ! lxc network load-balancer backend add "${ovn_network}" 192.0.2.1 test-backend 10.24.140.255 80 || false

  echo "Create a valid backend for each load balancer."
  lxc network load-balancer backend add "${ovn_network}" 192.0.2.1 c1-backend "${c1_ipv4_address}" 80
  lxc network load-balancer backend add "${ovn_network}" 2001:db8:1:2::1 c1-backend "${c1_ipv6_address}" 80
  lxc network load-balancer backend add "${ovn_network}" "${volatile_ip4}" c1-backend "${c1_ipv4_address}" 162
  lxc network load-balancer backend add "${ovn_network}" "${volatile_ip6}" c1-backend "${c1_ipv6_address}" 162

  echo "Configure ports for the load balancers."
  lxc network load-balancer port add "${ovn_network}" 192.0.2.1 tcp 80 target_backend=c1-backend
  lxc network load-balancer port add "${ovn_network}" 2001:db8:1:2::1 tcp 80 target_backend=c1-backend
  lxc network load-balancer port add "${ovn_network}" "${volatile_ip4}" udp 162 target_backend=c1-backend
  lxc network load-balancer port add "${ovn_network}" "${volatile_ip6}" udp 162 target_backend=c1-backend

  echo "Check that load balancers are associated with the internal OVN switch."
  [ "$(ovn-nbctl get logical_switch "${internal_switch_name}" load_balancer | tr -d '[]' | awk -F, '{print NF}')" = "4" ]

  echo "Clean up load balancers."
  lxc network load-balancer delete "${ovn_network}" 192.0.2.1
  lxc network load-balancer delete "${ovn_network}" 2001:db8:1:2::1
  lxc network load-balancer delete "${ovn_network}" "${volatile_ip4}"
  lxc network load-balancer delete "${ovn_network}" "${volatile_ip6}"

  echo "Test internal OVN network forwards and load balancers."

  echo "Check that no internal forward or load balancer can be created with a listen address of OVN gateway."
  ! lxc network forward create "${ovn_network}" 10.24.140.1 || false
  ! lxc network forward create "${ovn_network}" fd42:bd85:5f89:5293::1 || false
  ! lxc network load-balancer create "${ovn_network}" 10.24.140.1 || false
  ! lxc network load-balancer create "${ovn_network}" fd42:bd85:5f89:5293::1 || false

  echo "Check that no internal forward or load balancer can be created with a listen address taken by instance NIC."
  ! lxc network forward create "${ovn_network}" "${c1_ipv4_address}" || false
  ! lxc network forward create "${ovn_network}" "${c1_ipv6_address}" || false
  ! lxc network load-balancer create "${ovn_network}" "${c1_ipv4_address}" || false
  ! lxc network load-balancer create "${ovn_network}" "${c1_ipv6_address}" || false

  echo "Check that default target address of an internal forward cannot be a network address."
  ! lxc network forward create "${ovn_network}" 10.24.140.10 target_address=10.24.140.0 || false
  ! lxc network forward create "${ovn_network}" fd42:bd85:5f89:5293::10 target_address=fd42:bd85:5f89:5293:: || false

  echo "Check that default target address of an internal forward cannot be a broadcast address."
  ! lxc network forward create "${ovn_network}" 10.24.140.10 target_address=10.24.140.255 || false

  echo "Create internal forwards with a listen address that is an internal OVN IP."
  lxc network forward create "${ovn_network}" 10.24.140.10
  lxc network forward create "${ovn_network}" fd42:bd85:5f89:5293::10

  echo "Create internal load balancers with a listen address that is an internal OVN IP."
  lxc network load-balancer create "${ovn_network}" 10.24.140.20
  lxc network load-balancer create "${ovn_network}" fd42:bd85:5f89:5293::20

  echo "Check that no internal forward or load balancer can be created with a listen address taken by another listener."
  ! lxc network forward create "${ovn_network}" 10.24.140.10 || false
  ! lxc network forward create "${ovn_network}" 10.24.140.20 || false
  ! lxc network forward create "${ovn_network}" fd42:bd85:5f89:5293::10 || false
  ! lxc network forward create "${ovn_network}" fd42:bd85:5f89:5293::20 || false
  ! lxc network load-balancer create "${ovn_network}" 10.24.140.10 || false
  ! lxc network load-balancer create "${ovn_network}" 10.24.140.20 || false
  ! lxc network load-balancer create "${ovn_network}" fd42:bd85:5f89:5293::10 || false
  ! lxc network load-balancer create "${ovn_network}" fd42:bd85:5f89:5293::20 || false

  echo "Check that the target address of an internal forward cannot be a network address."
  ! lxc network forward port add "${ovn_network}" 10.24.140.10 tcp 80 10.24.140.0 80 || false
  ! lxc network forward port add "${ovn_network}" fd42:bd85:5f89:5293::10 tcp 80 fd42:bd85:5f89:5293:: 80 || false

  echo "Check that the target address of an internal forward cannot be a broadcast address."
  ! lxc network forward port add "${ovn_network}" 10.24.140.10 tcp 80 10.24.140.255 80 || false

  echo "Configure ports for internal forwards."
  lxc network forward port add "${ovn_network}" 10.24.140.10 tcp 80 "${c1_ipv4_address}" 80
  lxc network forward port add "${ovn_network}" fd42:bd85:5f89:5293::10 tcp 80 "${c1_ipv6_address}" 80

  echo "Clean up internal forwards."
  lxc network forward delete "${ovn_network}" 10.24.140.10
  lxc network forward delete "${ovn_network}" fd42:bd85:5f89:5293::10

  echo "Check that target address for internal load balancer backend cannot be a network address."
  ! lxc network load-balancer backend add "${ovn_network}" 10.24.140.20 test-backend 10.24.140.0 80 || false
  ! lxc network load-balancer backend add "${ovn_network}" fd42:bd85:5f89:5293::20 test-backend fd42:bd85:5f89:5293:: 80 || false

  echo "Check that target address for internal load balancer backend cannot be a broadcast address."
  ! lxc network load-balancer backend add "${ovn_network}" 10.24.140.20 test-backend 10.24.140.255 80 || false

  echo "Create a valid backend for each internal load balancer."
  lxc network load-balancer backend add "${ovn_network}" 10.24.140.20 c1-backend "${c1_ipv4_address}" 80
  lxc network load-balancer backend add "${ovn_network}" fd42:bd85:5f89:5293::20 c1-backend "${c1_ipv6_address}" 80

  echo "Configure ports for internal load balancers."
  lxc network load-balancer port add "${ovn_network}" 10.24.140.20 tcp 80 target_backend=c1-backend
  lxc network load-balancer port add "${ovn_network}" fd42:bd85:5f89:5293::20 tcp 80 target_backend=c1-backend

  echo "Clean up internal load balancers."
  lxc network load-balancer delete "${ovn_network}" 10.24.140.20
  lxc network load-balancer delete "${ovn_network}" fd42:bd85:5f89:5293::20

  echo "Clean up the instance."
  lxc delete c1 --force

  sub_test "Check that network forwards and load balancers can be created for IPv4 only network."
  # 1. Disable the ipv6.address for the network.
  lxc network set "${ovn_network}" ipv6.address=none ipv6.nat=false
  # 2. Create one external and one internal network forwards.
  lxc network forward create "${ovn_network}" 192.0.2.1
  lxc network forward create "${ovn_network}" 10.24.140.10
  # 3. Clean up network forwards.
  lxc network forward delete "${ovn_network}" 192.0.2.1
  lxc network forward delete "${ovn_network}" 10.24.140.10
  # 4. Create one external and one internal load balancers.
  lxc network load-balancer create "${ovn_network}" 192.0.2.1
  lxc network load-balancer create "${ovn_network}" 10.24.140.10
  # 5. Clean up load balancers.
  lxc network load-balancer delete "${ovn_network}" 192.0.2.1
  lxc network load-balancer delete "${ovn_network}" 10.24.140.10
  # 6. Check that IPv6 forwards and load balancers cannot be created for IPv4 only network.
  ! lxc network forward create "${ovn_network}" 2001:db8:1:2::1 || false
  ! lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::1 || false
  # 7. Enable the ipv6.address back.
  lxc network set "${ovn_network}" ipv6.address=fd42:bd85:5f89:5293::1/64 ipv6.nat=true

  sub_test "Check that network forwards and load balancers can be created for IPv6 only network."
  # 1. Disable the ipv4.address for the network.
  lxc network set "${ovn_network}" ipv4.address=none ipv4.nat=false
  # 2. Create one external and one internal network forwards.
  lxc network forward create "${ovn_network}" 2001:db8:1:2::1
  lxc network forward create "${ovn_network}" fd42:bd85:5f89:5293::10
  # 3. Clean up network forwards.
  lxc network forward delete "${ovn_network}" 2001:db8:1:2::1
  lxc network forward delete "${ovn_network}" fd42:bd85:5f89:5293::10
  # 4. Create one external and one internal load balancers.
  lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::1
  lxc network load-balancer create "${ovn_network}" fd42:bd85:5f89:5293::10
  # 5. Clean up load balancers.
  lxc network load-balancer delete "${ovn_network}" 2001:db8:1:2::1
  lxc network load-balancer delete "${ovn_network}" fd42:bd85:5f89:5293::10
  # 6. Check that IPv4 forwards and load balancers cannot be created for IPv6 only network.
  ! lxc network forward create "${ovn_network}" 192.0.2.1 || false
  ! lxc network load-balancer create "${ovn_network}" 192.0.2.1 || false
  # 7. Enable the ipv4.address back.
  lxc network set "${ovn_network}" ipv4.address=10.24.140.1/24 ipv4.nat=true

  sub_test "Check that editing a load balancer doesn't replace it with a new one."
  # 1. Create a load balancer.
  lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::1
  # 2. Create a dummy backend.
  lxc network load-balancer backend add "${ovn_network}" 2001:db8:1:2::1 c1 fd42:bd85:5f89:5293::10
  # 3. Setup a port pointing to the backend.
  lxc network load-balancer port add "${ovn_network}" 2001:db8:1:2::1 tcp 80 target_backend=c1
  # 4. Get the load balancer's internal UUID.
  load_balancer_name="${chassis_group_name}-lb-2001:db8:1:2::1-tcp"
  load_balancer_uuid="$(ovn-nbctl get load_balancer "${load_balancer_name}" _uuid)"
  # 5. Edit the load balancer by setting another listen port.
  lxc network load-balancer show "${ovn_network}" 2001:db8:1:2::1 | yq --exit-status '.ports.[].listen_port = "8080"' | lxc network load-balancer edit "${ovn_network}" 2001:db8:1:2::1
  # 6. Check the load balancer's UUID is still identical.
  lxc network load-balancer show "${ovn_network}" 2001:db8:1:2::1 | yq --exit-status '.ports.[].listen_port == "8080"'
  [ "$(ovn-nbctl get load_balancer "${load_balancer_name}" _uuid)" = "${load_balancer_uuid}" ]
  # 7. Cleanup load balancer.
  lxc network load-balancer delete "${ovn_network}" 2001:db8:1:2::1

  echo "Check that instance NIC passthrough with ipv4.routes.external does not allow using volatile.network.ipv4.address."
  ! lxc launch testimage c1 -n "${ovn_network}" -d eth0,ipv4.routes.external="${volatile_ip4}/32" || false

  echo "Check that instance NIC passthrough with ipv6.routes.external does not allow using volatile.network.ipv6.address."
  ! lxc launch testimage c1 -n "${ovn_network}" -d eth0,ipv6.routes.external="${volatile_ip6}/128" || false

  echo "Test DHCP reservation."

  echo "Set ipv4.dhcp.ranges for the OVN network that reserve three IPs (10.24.140.10-10.24.140.12)."
  lxc network set "${ovn_network}" ipv4.dhcp.ranges=10.24.140.10-10.24.140.12

  echo "Launch three instances on the OVN network."
  lxc launch testimage c1 --network "${ovn_network}"
  lxc launch testimage c2 --network "${ovn_network}"
  lxc launch testimage c3 --network "${ovn_network}"

  echo "Bring up the IPv4 interface for each instance."
  setup_instance_ip4_interface "c1"
  setup_instance_ip4_interface "c2"
  setup_instance_ip4_interface "c3"

  echo "Check that the 4th instance creation fails because all reserved dynamic addresses are taken."
  ! lxc launch testimage c4 --network "${ovn_network}" || false

  echo "Check IPs assigned to instances."
  [ "$(lxc list -f csv -c 4 c1)" = "10.24.140.10 (eth0)" ]
  [ "$(lxc list -f csv -c 4 c2)" = "10.24.140.11 (eth0)" ]
  [ "$(lxc list -f csv -c 4 c3)" = "10.24.140.12 (eth0)" ]

  echo "Check the exclude_ips field on the OVN logical switch, it should contain all IPs except ipv4.dhcp.ranges."
  [ "$(ovn-nbctl list logical_switch | grep -Fc 'exclude_ips="10.24.140.1..10.24.140.9 10.24.140.13..10.24.140.255"')" = "1" ]

  echo "Delete the instances."
  lxc delete --force c1 c2 c3

  echo "Test automatic allocation of an allowed external IP addresses for forwards and load balancers."

  echo "Update uplink's routes to include the uplink's IPv4 and IPv6 gateway addresses."
  lxc network set "${uplink_network}" ipv4.routes=10.10.10.0/29
  lxc network set "${uplink_network}" ipv6.routes=fd42:4242:4242:1010::/125

  echo "Check that automatic allocation does not allocate uplink's ipv4.address and ipv6.address for forwards."
  auto_allocate_forwards_ip4 "10.10.10"
  auto_allocate_forwards_ip6 "fd42:4242:4242:1010"

  echo "Check that automatic allocation does not allocate uplink's ipv4.address and ipv6.address for load balancers."
  auto_allocate_load_balancers_ip4 "10.10.10"
  auto_allocate_load_balancers_ip6 "fd42:4242:4242:1010"

  echo "Set ipv4.dhcp.gateway for the uplink."
  lxc network set "${uplink_network}" ipv4.dhcp.gateway=192.0.2.1

  echo "Update the uplink's ipv4.routes to include the gateway address."
  lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/29

  echo "Check that automatic allocation does not allocate uplink's ipv4.dhcp.gateway for forwards."
  auto_allocate_forwards_ip4 "192.0.2"

  echo "Check that automatic allocation does not allocate uplink's ipv4.dhcp.gateway for load balancers."
  auto_allocate_load_balancers_ip4 "192.0.2"

  echo "Delete the OVN network in the default project."
  lxc network delete "${ovn_network}"

  echo "Unset ipv4.dhcp.gateway for the uplink."
  lxc network unset "${uplink_network}" ipv4.dhcp.gateway

  echo "Reset the uplink's routes."
  lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/24 ipv6.routes=2001:db8:1:2::/64

  echo "Test ha_chassis removal on shutdown."
  shutdown_lxd "${LXD_DIR}"
  ! ovn-nbctl get ha_chassis "${chassis_id}" priority || false
  respawn_lxd "${LXD_DIR}" true

  ########################################################################################################################

  echo "Create project for following tests."
  lxc project create testovn \
    -c features.images=false \
    -c features.profiles=true \
    -c features.storage.volumes=false

  lxc project switch testovn

  # Project uplink IP limits are exclusive to projects with features.networks enabled.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 0 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" 0 || false
  lxc project set testovn features.networks true
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=3 limits.networks.uplink_ips.ipv6."${uplink_network}"=3

  # We cannot restrict a project with uplink IP limits set.
  ! lxc project set testovn restricted true || false
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"= limits.networks.uplink_ips.ipv6."${uplink_network}"=

  # Cannot restrict a project that is using a forbidden uplink.
  lxc network create restriction-test network="${uplink_network}" --project testovn
  ! lxc project set testovn restricted true || false
  lxc project set testovn restricted.networks.uplinks="${uplink_network}" restricted=true
  ! lxc project unset testovn restricted.networks.uplinks="${uplink_network}" || false
  lxc network delete restriction-test --project testovn
  lxc project unset testovn restricted.networks.uplinks

  # We cannot set uplink IP limits on a restricted project unless the target network is in its allowed uplinks.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 1 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" 1 || false
  lxc project set testovn restricted.networks.uplinks="${uplink_network}"

  # Networks outside of the default project must not touch the state directory of a same-named default project network.
  local shadowed="lxdt$$"
  mkdir -p "${LXD_DIR}/networks/${shadowed}"
  touch "${LXD_DIR}/networks/${shadowed}/dnsmasq.leases"
  lxc network create "${shadowed}" network="${uplink_network}" --project testovn
  lxc network rename "${shadowed}" "${shadowed}-new" --project testovn
  [ -f "${LXD_DIR}/networks/${shadowed}/dnsmasq.leases" ]
  lxc network rename "${shadowed}-new" "${shadowed}" --project testovn
  [ -f "${LXD_DIR}/networks/${shadowed}/dnsmasq.leases" ]
  lxc network delete "${shadowed}" --project testovn
  [ -f "${LXD_DIR}/networks/${shadowed}/dnsmasq.leases" ]
  rm -rf "${LXD_DIR}/networks/${shadowed}"

  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=1 limits.networks.uplink_ips.ipv6."${uplink_network}"=1

  # Project uplink IP limits have to be non negative numbers.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" true || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" something || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" -1 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" true || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" something || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" -1 || false

  # Check project uplink IP limits are enforced on OVN network creation.
  lxc network create first-ovn-network network="${uplink_network}"
  ! lxc network create second-ovn-network network="${uplink_network}" --type=ovn || false
  ! lxc network create second-ovn-network network="${uplink_network}" --type=ovn volatile.network.ipv4.address=10.10.10.250 volatile.network.ipv6.address=fd42:4242:4242:1010::250 || false
  lxc network delete first-ovn-network
  lxc network create second-ovn-network network="${uplink_network}" --type=ovn

  # Only when both limits are relaxed, we are able to create another network.
  ! lxc network create failed-ovn-network --project testovn --type=ovn || false
  lxc project unset testovn limits.networks.uplink_ips.ipv6."${uplink_network}"
  ! lxc network create failed-ovn-network --project testovn --type=ovn || false
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 2
  lxc network create third-ovn-network --project testovn --type=ovn

  # Cannot set uplink IP limits lower than the currently used uplink IPs.
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=3 limits.networks.uplink_ips.ipv6."${uplink_network}"=3
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 1 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" 1 || false
  lxc network delete third-ovn-network --project testovn
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 1

  # Cannot set uplink IP limits for a network that is not suitable to be an uplink.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4.non-existent 2 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6.non-existent 2 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv4.third-ovn-network 2 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6.third-ovn-network 2 || false

  # A bit of cleanup.
  lxc network delete second-ovn-network --project testovn
  ! lxc project unset testovn restricted.networks.uplinks || false # Cannot unset while having limits set for the uplink network.
  lxc project set testovn restricted false
  lxc project set testovn restricted.networks.uplinks= limits.networks.uplink_ips.ipv4."${uplink_network}"= limits.networks.uplink_ips.ipv6."${uplink_network}"=

  echo "Create an OVN network isolated in a project."
  project_ovn_network="project-ovn$$"
  lxc network create "${project_ovn_network}" --type ovn network="${uplink_network}" \
    ipv4.address=10.24.140.1/24 ipv4.nat=true \
    ipv6.address=fd42:bd85:5f89:5293::1/64 ipv6.nat=true

  echo "Check that no forward can be created with a listen address that is not in the uplink's routes."
  ! lxc network forward create "${project_ovn_network}" 192.0.3.1 || false
  ! lxc network forward create "${project_ovn_network}" 2001:db8:1:3::1 || false

  echo "Create a couple of forwards without a target address."
  lxc network forward create "${project_ovn_network}" 192.0.2.1
  lxc network forward create "${project_ovn_network}" 2001:db8:1:2::1
  [ "$(ovn-nbctl list load_balancer | grep -cF name)" = 0 ]

  # Cannot set uplink IP limits lower than the currently used uplink IPs.
  # There is one ovn network created and one forward of each protocol, so 2 IPs in use for each protocol.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 1 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" 1 || false
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=2 limits.networks.uplink_ips.ipv6."${uplink_network}"=2

  # Check project uplink IP limits are enforced on network forward creation.
  ! lxc network forward create "${project_ovn_network}" 192.0.2.2 || false
  ! lxc network forward create "${project_ovn_network}" 2001:db8:1:2::2 || false
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=3 limits.networks.uplink_ips.ipv6."${uplink_network}"=3
  lxc network forward create "${project_ovn_network}" 192.0.2.2
  lxc network forward create "${project_ovn_network}" 2001:db8:1:2::2

  # Clean up
  lxc network forward delete "${project_ovn_network}" 192.0.2.2
  lxc network forward delete "${project_ovn_network}" 2001:db8:1:2::2
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"= limits.networks.uplink_ips.ipv6."${uplink_network}"=
  lxc network forward delete "${project_ovn_network}" 192.0.2.1
  lxc network forward delete "${project_ovn_network}" 2001:db8:1:2::1

  echo "Check that no load balancer can be created with a listen address that is not in the uplink's routes."
  ! lxc network load-balancer create "${project_ovn_network}" 192.0.3.1 || false
  ! lxc network load-balancer create "${project_ovn_network}" 2001:db8:1:3::1 || false

  echo "Create a couple of load balancers."
  lxc network load-balancer create "${project_ovn_network}" 192.0.2.1
  lxc network load-balancer create "${project_ovn_network}" 2001:db8:1:2::1
  [ "$(ovn-nbctl list load_balancer | grep -cF name)" = 0 ]

  # Cannot set uplink IP limits lower than the currently used uplink IPs.
  # There is one ovn network created and one load balancer for each protocol, so 2 IPs in use for each protocol.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 1 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" 1 || false
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=2 limits.networks.uplink_ips.ipv6."${uplink_network}"=2

  # Check project uplink IP limits are enforced on load balancer creation.
  ! lxc network load-balancer create "${project_ovn_network}" 192.0.2.2 || false
  ! lxc network load-balancer create "${project_ovn_network}" 2001:db8:1:2::2 || false
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=3 limits.networks.uplink_ips.ipv6."${uplink_network}"=3
  lxc network load-balancer create "${project_ovn_network}" 192.0.2.2
  lxc network load-balancer create "${project_ovn_network}" 2001:db8:1:2::2

  echo "==> Delete load balancers and the network."
  lxc network load-balancer delete "${project_ovn_network}" 192.0.2.2
  lxc network load-balancer delete "${project_ovn_network}" 2001:db8:1:2::2
  lxc network delete "${project_ovn_network}"

  echo "==> Test that limits.networks is enforced."

  echo "==> Set limits.networks=1 for the project."
  lxc project set testovn limits.networks=1

  echo "==> Create project network ovn1."
  lxc network create ovn1 --type=ovn network="${uplink_network}" ipv4.address=192.0.2.1/24 ipv6.address=2001:db8:1:2::1/64

  echo "==> Check that creating more networks is not allowed because limits.networks=1."
  ! lxc network create ovn2 --type=ovn network="${uplink_network}" || false

  echo "==> Check that limits.networks is enforced during project update."
  ! lxc project set testovn limits.networks=0 || false

  echo "==> Delete the network."
  lxc network delete ovn1

  echo "==> Check that updating limits.networks is allowed now that there are no created networks."
  lxc project set testovn limits.networks=0

  echo "==> Clean up the project."
  lxc project switch default
  lxc project delete testovn

  lxc network delete "${uplink_network}"

  # Validate northbound database is now empty.
  reset_row_count
  assert_row_count

  ########################################################################################################################

  echo "==> Test OVN load balancer pools."

  echo "Create a bridge for use as an uplink."
  lxc network create "${uplink_network}" \
      ipv4.address=10.10.10.1/24 ipv4.nat=true \
      ipv4.dhcp.ranges=10.10.10.2-10.10.10.199 \
      ipv4.ovn.ranges=10.10.10.200-10.10.10.254 \
      ipv6.address=fd42:4242:4242:1010::1/64 ipv6.nat=true \
      ipv6.ovn.ranges=fd42:4242:4242:1010::200-fd42:4242:4242:1010::254 \
      ipv4.routes=192.0.2.0/24 ipv6.routes=2001:db8:1:2::/64

  echo "==> Create an OVN network."
  lxc network create "${ovn_network}" --type ovn network="${uplink_network}" \
    ipv4.address=10.24.140.1/24 ipv4.nat=true \
    ipv6.address=fd42:bd85:5f89:5293::1/64 ipv6.nat=true

  echo "==> Create load balancers for both IP families on the OVN network (internal)."
  lxc network load-balancer create "${ovn_network}" 10.24.140.100
  lxc network load-balancer create "${ovn_network}" fd42:bd85:5f89:5293::100

  echo "==> Create load balancers for both IP families on the UPLINK network (external)."
  lxc network load-balancer create "${ovn_network}" 192.0.2.100
  lxc network load-balancer create "${ovn_network}" 2001:db8:1:2::100

  echo "==> Ensure we can reach into the OVN network for internal load balancer checks."
  router_ipv4="$(lxc network get "${ovn_network}" volatile.network.ipv4.address)"
  router_ipv6="$(lxc network get "${ovn_network}" volatile.network.ipv6.address)"
  ip route add 10.24.140.100 via "${router_ipv4}"
  ip route add 192.0.2.100 via "${router_ipv4}"
  ip -6 route add fd42:bd85:5f89:5293::100 via "${router_ipv6}"
  ip -6 route add 2001:db8:1:2::100 via "${router_ipv6}"

  load_balancer_ips=("10.24.140.100" "fd42:bd85:5f89:5293::100" "192.0.2.100" "2001:db8:1:2::100")

  echo "==> Create a load balancer pool using 80, TCP and a short interval to speed up tests"
  lxc network load-balancer pool create "${ovn_network}" http target_port=80 healthcheck.interval=1 healthcheck.timeout=1

  echo "==> Check the list of load balancer pools shows the created pool."
  lxc network load-balancer pool list "${ovn_network}" -f json | jq --exit-status 'length == 1'

  echo "==> Check that the load balancer pool shows the right target port."
  [ "$(lxc network load-balancer pool get "${ovn_network}" http target_port)" = "80" ]

  echo "==> Check that the load balancer pool shows the right interval."
  [ "$(lxc network load-balancer pool get "${ovn_network}" http healthcheck.interval)" = "1" ]

  echo "==> Check that the load balancer pool shows the right timeout."
  [ "$(lxc network load-balancer pool get "${ovn_network}" http healthcheck.timeout)" = "1" ]

  echo "==> Check that the load balancer pool shows port tcp if none was provided during creation."
  [ "$(lxc network load-balancer pool get "${ovn_network}" http protocol)" = "tcp" ]

  echo "==> Check the list of load balancer pool instances is empty."
  lxc network load-balancer pool show "${ovn_network}" http | yq --exit-status '.instances | length == 0'

  echo "==> Create a project that uses the OVN network of the default project."
  lxc project create testovn -c features.networks=false
  lxc project switch testovn

  echo "==> Check that any load balancer pool operation is forbidden on networks outside of the project."
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer pool list "${ovn_network}" 2>&1)" = 'Error: Project "testovn" requires features.networks=true' ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer pool show "${ovn_network}" http 2>&1)" = 'Error: Project "testovn" requires features.networks=true' ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer pool edit "${ovn_network}" http 2>&1)" = 'Error: Project "testovn" requires features.networks=true' ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer pool create "${ovn_network}" http2 target_port=80 2>&1)" = 'Error: Project "testovn" requires features.networks=true' ]

  echo "==> Switch back to the default project."
  lxc project delete testovn

  # Required in setup_instance_ip4_interface.
  ovn_network_id="$(lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovn_network}'")"
  chassis_group_name="lxd-net${ovn_network_id}"

  echo "==> Create targets for the load balancer pool."
  for i in 1 2 3; do
    lxc launch testimage "c${i}" -n "${ovn_network}"
    setup_instance_ip4_interface "c${i}"
  done

  echo "==> Attach targets to the load balancer pool."
  for i in 1 2 3; do
    lxc network load-balancer pool instance add "${ovn_network}" http "c${i}"
  done

  echo "==> Check that the load balancer pool shows three backends."
  lxc network load-balancer pool show "${ovn_network}" http | yq --exit-status '.instances | length == 3'

  echo "==> Check the load balancer pool for both IP families after assigning it to a port."
  for ip in "${load_balancer_ips[@]}"; do
    bracketed_ip="$(wrap_ipv6 "${ip}")"

    echo "==> Check that a port range cannot be used to reference a pool."
    [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer port add "${ovn_network}" "${ip}" tcp 80-81 target_pool=http 2>&1)" = 'Error: Failed updating load balancer: Port ranges cannot be used with pool in port specification 0' ]

    echo "==> Create a load balancer port using the pool."
    lxc network load-balancer port add "${ovn_network}" "${ip}" tcp 80 target_pool=http

    echo "==> Check the pool cannot be removed when being referenced by a port."
    [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer pool delete "${ovn_network}" http 2>&1)" = 'Error: Failed deleting load balancer pool: Pool "http" is still referenced by at least one load balancer port' ]

    echo "==> Setup a fourth instance which doesn't have an interface in the OVN network."
    lxc init testimage c4

    echo "==> Check the instance without interface cannot be attached to the load balancer pool as it's referenced by a port."
    [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer pool instance add "${ovn_network}" http c4 2>&1)" = 'Error: Failed updating load balancer pool: Failed updating load balancer "'"${ip}"'": Instance "c4" does not have a device in network "'"${ovn_network}"'"' ]

    lxc rm -f c4

    echo "==> Check we cannot remove instance devices while they are actively used by a load balancer port."
    [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc config device remove c1 eth0 2>&1)" = 'Error: Failed pre-remove check for device "eth0": Instance "c1" is referenced by load balancer pool "http" and listen address "'"${ip}"'"' ]

    echo "==> Create a profile with a network device in the OVN network."
    lxc profile show default | lxc profile create foo
    lxc profile device set foo eth0 network="${ovn_network}"

    echo "==> Setup a fourth instance using the profile."
    lxc init testimage c4 -p foo

    echo "==> Check the instance can be added to the pool."
    lxc network load-balancer pool instance add "${ovn_network}" http c4

    echo "==> Check the profile device cannot be removed while the interface is used by a load balancer port."
    [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc profile device remove foo eth0 2>&1)" = "Error: At least one instance relies on this profile's nic device for network load balancer pool membership" ]

    echo "==> Check the instance status is unknown as it was added to the pool in a stopped state."
    # "unknown" means it's not added to the load balancer and there is no service monitor which reports a status for it.
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80".[] | select(.instance == "c4").status == "unknown"'

    echo "==> Check the instance can be removed which also removes its participation in the load balancer pool."
    lxc rm -f c4

    echo "==> Check the instance is removed from the pool."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.instance == "c4")) | length == 0'

    lxc profile delete foo

    echo "==> Check the load balancer pool shows as being used."
    lxc network load-balancer pool show "${ovn_network}" http | yq --exit-status '.used_by | length == 1'

    echo "==> Check the load balancer pool's state shows a single load balancer."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers" | length == 1'

    echo "==> Check the load balancer pool's state shows three targets for port 80."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | length == 3'

    echo "==> Check the target isn't online as there isn't any service running inside the instance."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status != "online")) | length == 3'

    echo "==> Spawn a web server in the first two instances to serve traffic on port 80."
    for i in 1 2; do
      lxc exec "c${i}" -- sh -c 'hostname > /tmp/index.html && httpd -p 80 -h /tmp'
    done

    echo "==> Wait for the targets to become healthy."
    wait_for_pool_status "${ovn_network}" "${bracketed_ip}" http online 2

    echo "==> Check that the first instance target is online."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "online" and .instance == "c1")) | length == 1'

    echo "==> Check that the second instance target is online."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "online" and .instance == "c2")) | length == 1'

    echo "==> Check that the third instance target is still marked as offline."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status != "online" and .instance == "c3")) | length == 1'

    echo "==> Check that the load balancers accordingly distribute traffic to the first two instances."
    probe_pool_targets "${bracketed_ip}" c1 c2

    echo "==> Tear down the second server."
    # XXX: On modern Ubuntu (26.04+), kernel.apparmor_restrict_unprivileged_unconfined=1 prevents 'killall' from killing httpd in the container
    #      so instead use an external pkill scoped to the container's PID namespace to ensure the httpd process is killed.
    PARENT_PID="$(lxc list -f csv -c p c2)"
    pkill --parent "${PARENT_PID}" --full httpd

    echo "==> Wait for the second instance target to become unhealthy."
    for i in $(seq 1 3); do
      if lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "online" and .instance == "c2")) | length == 0'; then
        break
      fi

      # As the pool has a check interval of 1 second, the target should be marked unhealthy after 3 iterations.
      if [ "$i" -eq 3 ]; then
        echo "Target failed to become unhealthy within the expected time"
        exit 1
      fi

      sleep 1
    done

    echo "==> Check that the first instance target is online."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "online" and .instance == "c1")) | length == 1'

    echo "==> Check that the second instance target is offline."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "offline" and .instance == "c2")) | length == 1'

    echo "==> Check that the third instance target is still marked as offline."
    lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "offline" and .instance == "c3")) | length == 1'

    echo "==> Check that the load balancers accordingly distribute traffic only to the first instance"
    probe_pool_targets "${bracketed_ip}" c1

    echo "==> Start the web server in the third instance."
    lxc exec c3 -- sh -c 'hostname > /tmp/index.html && httpd -p 80 -h /tmp'

    echo "==> Wait for the new target to become healthy."
    wait_for_pool_status "${ovn_network}" "${bracketed_ip}" http online 2

    echo "==> Check that the load balancers accordingly distribute traffic to the first and third instances."
    probe_pool_targets "${bracketed_ip}" c1 c3

    echo "==> Stop the first instance."
    lxc stop -f c1

    echo "==> Check the health check status of the first instances becomes unhealthy."
    for i in $(seq 1 3); do
      if lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."'"${bracketed_ip}"':80" | map(select(.status == "offline" and .instance == "c1")) | length == 1'; then
        break
      fi

      # As the pool has a check interval of 1 second, the target should be marked unhealthy after 3 iterations.
      if [ "$i" -eq 3 ]; then
        echo "Target failed to become unhealthy within the expected time"
        exit 1
      fi

      sleep 1
    done

    echo "==> Monitor the status does not yield online until it is reachable again."
    (
      timeout=10
      elapsed=0
      while true; do
        status="$(lxc network load-balancer pool info "${ovn_network}" http | yq -r --exit-status '."load-balancers"."'"${bracketed_ip}"':80".[] | select(.instance == "c1").status')"
        if [ "${status}" = "online" ]; then
          exit 0
        fi

        elapsed=$((elapsed + 1))
        if [ "${elapsed}" -ge "${timeout}" ]; then
          echo "ERROR: Timed out waiting for c1 target to become online" >&2
          exit 1
        fi

        sleep 1
      done
    ) &

    monitor_pid="$!"

    echo "==> Start c1 and its web server."
    lxc start c1
    setup_instance_ip4_interface c1
    lxc exec c1 -- sh -c 'hostname > /tmp/index.html && httpd -p 80 -h /tmp'

    echo "==> Wait for background monitor to confirm clean offline-to-online transition."
    wait "${monitor_pid}"

    echo "==> Remove the first instance from the pool."
    lxc network load-balancer pool instance remove "${ovn_network}" http c1

    echo "==> Add the first instance back to the pool."
    lxc network load-balancer pool instance add "${ovn_network}" http c1

    echo "==> Monitor the status of the first instance yields online after it is added back to the pool and the target is healthy."
    (
      timeout=10
      elapsed=0
      while true; do
        status="$(lxc network load-balancer pool info "${ovn_network}" http | yq -r --exit-status '."load-balancers"."'"${bracketed_ip}"':80".[] | select(.instance == "c1").status')"
        if [ "${status}" = "online" ]; then
          exit 0
        fi

        # "offline" means that the instance target isn't reachable.
        #   This can happen transiently after re-adding the instance to the pool.
        # "unknown" means there is no health check for the instance.
        #   It's not yet added to the LB, but already in the DB so the state endpoint appends it to the list of targets for which a service monitor exists.
        # "pending" means OVN hasn't yet probed the instance target.
        # "" means the yq command didn't find the instance and cannot report a status.
        if [ "${status}" != "offline" ] && [ "${status}" != "unknown" ] && [ "${status}" != "pending" ] && [ "${status}" != "" ]; then
          echo "ERROR: Unexpected status '${status}' for c1 target" >&2
          exit 1
        fi

        elapsed=$((elapsed + 1))
        if [ "${elapsed}" -ge "${timeout}" ]; then
          echo "ERROR: Timed out waiting for c1 target to become online" >&2
          exit 1
        fi

        sleep 1
      done
    ) &

    monitor_pid="$!"

    echo "==> Wait for background monitor to confirm clean transition to online status."
    wait "${monitor_pid}"

    echo "==> Tear down the first and third servers."
    # XXX: On modern Ubuntu (26.04+), kernel.apparmor_restrict_unprivileged_unconfined=1 prevents 'killall' from killing httpd in the container
    #      so instead use an external pkill scoped to the container's PID namespace to ensure the httpd processes are killed.
    for i in 1 3; do
      PARENT_PID="$(lxc list -f csv -c p "c${i}")"
      pkill --parent "${PARENT_PID}" --full httpd
    done

    echo "==> Cleanup port."
    lxc network load-balancer port remove "${ovn_network}" "${ip}" tcp 80
  done

  echo "==> Detach instances from the load balancer pool by deleting them."
  for i in 1 2 3; do
    lxc rm -f "c${i}"
  done

  echo "==> Check the list of load balancer pool instances is empty."
  lxc network load-balancer pool show "${ovn_network}" http | yq --exit-status '.instances | length == 0'

  echo "==> Create a new instance (and target) with pre-defined address and attach it to the pool."
  lxc launch testimage c1 -n "${ovn_network}" -d "eth0,ipv4.address=10.24.140.50"
  setup_instance_ip4_interface c1
  lxc exec c1 -- sh -c 'hostname > /tmp/index.html && httpd -p 80 -h /tmp'
  lxc network load-balancer pool instance add "${ovn_network}" http c1

  echo "==> Create a dual-stack load balancer using the same pool."
  lxc network load-balancer port add "${ovn_network}" 192.0.2.100 tcp 80 target_pool=http
  lxc network load-balancer port add "${ovn_network}" 2001:db8:1:2::100 tcp 80 target_pool=http

  echo "==> Wait for the new target to become healthy for the dual-stack load balancer."
  wait_for_pool_status "${ovn_network}" 192.0.2.100 http online 1
  wait_for_pool_status "${ovn_network}" "$(wrap_ipv6 2001:db8:1:2::100)" http online 1

  echo "==> Check the load balancer pool shows as being used twice."
  lxc network load-balancer pool show "${ovn_network}" http | yq --exit-status '.used_by | length == 2'

  echo "==> Check the load balancer pool's state shows two load balancers."
  lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers" | length == 2'

  echo "==> Check that the load balancers accordingly distribute traffic to the single instance."
  probe_pool_targets 192.0.2.100 c1
  probe_pool_targets "$(wrap_ipv6 2001:db8:1:2::100)" c1

  echo "==> Check that disabling the pool health check moves the target status to unknown."
  lxc network load-balancer pool set "${ovn_network}" http healthcheck=false
  lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."192.0.2.100:80" | map(select(.status == "unknown")) | length == 1'
  lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."[2001:db8:1:2::100]:80" | map(select(.status == "unknown")) | length == 1'

  echo "==> Check that unsetting the healthcheck configuration re-enables it by default."
  lxc network load-balancer pool unset "${ovn_network}" http healthcheck
  lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."192.0.2.100:80" | map(select(.status != "unknown")) | length == 1'
  lxc network load-balancer pool info "${ovn_network}" http | yq --exit-status '."load-balancers"."[2001:db8:1:2::100]:80" | map(select(.status != "unknown")) | length == 1'

  echo "==> Wait for the target to become healthy again for the dual-stack load balancer."
  wait_for_pool_status "${ovn_network}" 192.0.2.100 http online 1
  wait_for_pool_status "${ovn_network}" "$(wrap_ipv6 2001:db8:1:2::100)" http online 1

  echo "==> Change the instance IPv4 address and check the load balancer updates the target address accordingly."
  lxc config device set c1 eth0 ipv4.address=10.24.140.51
  # Mimic what the DHCP client would do.
  setup_instance_ip4_interface c1

  echo "==> Wait for the target to become healthy again for the dual-stack load balancer."
  wait_for_pool_status "${ovn_network}" 192.0.2.100 http online 1
  # Only IPv4 address was changed so IPv6 target should remain online.
  wait_for_pool_status "${ovn_network}" "$(wrap_ipv6 2001:db8:1:2::100)" http online 1

  echo "==> Check that the load balancers accordingly distribute traffic to the single instance."
  probe_pool_targets 192.0.2.100 c1
  probe_pool_targets "$(wrap_ipv6 2001:db8:1:2::100)" c1

  echo "==> Change the pool's target port to something invalid and use the instance override to restore."
  lxc network load-balancer pool set "${ovn_network}" http target_port=81
  lxc network load-balancer pool show "${ovn_network}" http | yq --exit-status '.instances[].target_port = "80"' | lxc network load-balancer pool edit "${ovn_network}" http

  echo "==> Wait for the target to become healthy again for the dual-stack load balancer."
  wait_for_pool_status "${ovn_network}" 192.0.2.100 http online 1
  wait_for_pool_status "${ovn_network}" "$(wrap_ipv6 2001:db8:1:2::100)" http online 1

  echo "==> Check that the load balancers accordingly distribute traffic to the single instance."
  probe_pool_targets 192.0.2.100 c1
  probe_pool_targets "$(wrap_ipv6 2001:db8:1:2::100)" c1

  echo "==> Create a second pool containing the same instance and a conflicting target port."
  lxc network load-balancer pool create "${ovn_network}" http2 target_port=80
  lxc network load-balancer pool instance add "${ovn_network}" http2 c1

  echo "==> Check that we cannot setup another port referencing an already used instance target port (with an already existing health check from pool http)"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc network load-balancer port add "${ovn_network}" 192.0.2.100 tcp 8080 target_pool=http2 2>&1)" = 'Error: Failed updating load balancer: Instance "c1" with port "80" and protocol "tcp" is already in use by load balancer "192.0.2.100:80" and pool "http"' ]

  echo "==> Check that a pool update failing on its parent load balancer leaves the pool instances unchanged."
  lxc network load-balancer pool instance remove "${ovn_network}" http2 c1
  lxc network load-balancer port add "${ovn_network}" 192.0.2.100 tcp 8080 target_pool=http2
  ! lxc network load-balancer pool instance add "${ovn_network}" http2 c1 || false
  lxc network load-balancer pool show "${ovn_network}" http2 | yq --exit-status '.instances | length == 0'
  lxc network load-balancer port remove "${ovn_network}" 192.0.2.100 tcp 8080

  echo "==> Cleanup."
  for ip in "${load_balancer_ips[@]}"; do
    lxc network load-balancer delete "${ovn_network}" "${ip}"
  done
  lxc rm -f c1
  # Don't delete the "http" pool manually.
  # It should get deleted when deleting the parent "${ovn_network}".
  lxc network load-balancer pool delete "${ovn_network}" http2
  ip route del 10.24.140.100
  ip route del 192.0.2.100
  ip -6 route del fd42:bd85:5f89:5293::100
  ip -6 route del 2001:db8:1:2::100
  # Also deletes the "http" pool.
  lxc network delete "${ovn_network}"
  lxc network delete "${uplink_network}"

  # Validate northbound database is now empty.
  reset_row_count
  assert_row_count

  echo "==> Test BGP multi-network route isolation and next-hop rewriting with identical default routes on OVN."
  local bgp_port bgp_router_id bgp_asn
  bgp_port="$(local_tcp_port)"
  bgp_router_id="192.0.2.1"
  bgp_asn="65000"

  lxc config set core.bgp_address="127.0.0.1:${bgp_port}" core.bgp_routerid="${bgp_router_id}" core.bgp_asn="${bgp_asn}"

  local uplink1="uplink1$$"
  local uplink2="uplink2$$"
  local uplink3="uplink3$$"
  local uplink4="uplink4$$"
  local ovnnet1="ovnnet1$$"
  local ovnnet2="ovnnet2$$"
  local ovnnet3="ovnnet3$$"
  local ovnnet4="ovnnet4$$"
  local ovnnet5="ovnnet5$$"

  test_network_ovn_cleanup_bgp() {
    lxc delete -f c-ovn-bgp >/dev/null 2>&1 || true
    lxc network forward delete "${ovnnet1}" 192.0.2.50 >/dev/null 2>&1 || true
    lxc network forward delete "${ovnnet2}" 198.51.100.50 >/dev/null 2>&1 || true
    lxc network load-balancer delete "${ovnnet1}" 192.0.2.60 >/dev/null 2>&1 || true
    lxc network load-balancer delete "${ovnnet2}" 198.51.100.60 >/dev/null 2>&1 || true
    lxc network delete "${ovnnet1}" >/dev/null 2>&1 || true
    lxc network delete "${ovnnet2}" >/dev/null 2>&1 || true
    lxc network delete "${ovnnet3}" >/dev/null 2>&1 || true
    lxc network delete "${ovnnet4}" >/dev/null 2>&1 || true
    lxc network delete "${ovnnet5}" >/dev/null 2>&1 || true
    lxc network delete "${uplink1}" >/dev/null 2>&1 || true
    lxc network delete "${uplink2}" >/dev/null 2>&1 || true
    lxc network delete "${uplink3}" >/dev/null 2>&1 || true
    lxc network delete "${uplink4}" >/dev/null 2>&1 || true
    ip link delete "dummy1$$" >/dev/null 2>&1 || true
    ip link delete "dummy2$$" >/dev/null 2>&1 || true
    ip link delete "dummy3$$" >/dev/null 2>&1 || true
    ip link delete "dummy4$$" >/dev/null 2>&1 || true
    lxc config set core.bgp_address="" core.bgp_routerid="" core.bgp_asn="" >/dev/null 2>&1 || true
  }

  ip link add "dummy1$$" type dummy
  ip link add "dummy2$$" type dummy
  ip link add "dummy3$$" type dummy
  ip link add "dummy4$$" type dummy

  lxc network create "${uplink1}" --type=physical parent="dummy1$$" \
    ipv4.gateway="192.0.2.1/24" ipv6.gateway="2001:db8:1111::1/64" \
    ipv4.ovn.ranges="192.0.2.100-192.0.2.200" ipv6.ovn.ranges="2001:db8:1111::100-2001:db8:1111::200" \
    ipv4.routes="192.0.2.0/24,0.0.0.0/0" ipv4.routes.anycast=true \
    ipv6.routes="2001:db8:1111::/64,::/0" ipv6.routes.anycast=true \
    ovn.ingress_mode="routed" \
    bgp.peers.peer1.address="127.0.0.2" bgp.peers.peer1.asn="65001"

  lxc network create "${uplink2}" --type=physical parent="dummy2$$" \
    ipv4.gateway="198.51.100.1/24" ipv6.gateway="2001:db8:2222::1/64" \
    ipv4.ovn.ranges="198.51.100.100-198.51.100.200" ipv6.ovn.ranges="2001:db8:2222::100-2001:db8:2222::200" \
    ipv4.routes="198.51.100.0/24,0.0.0.0/0" ipv4.routes.anycast=true \
    ipv6.routes="2001:db8:2222::/64,::/0" ipv6.routes.anycast=true \
    ovn.ingress_mode="routed" \
    bgp.peers.peer2.address="127.0.0.3" bgp.peers.peer2.asn="65002"

  # A third uplink shares uplink1's BGP peer address, standing in for two uplinks
  # peering with the same upstream router. Both must be able to advertise their
  # own networks' routes over that one shared session.
  lxc network create "${uplink3}" --type=physical parent="dummy3$$" \
    ipv4.gateway="203.0.113.1/24" ipv6.gateway="2001:db8:3333::1/64" \
    ipv4.ovn.ranges="203.0.113.100-203.0.113.200" ipv6.ovn.ranges="2001:db8:3333::100-2001:db8:3333::200" \
    ipv4.routes="203.0.113.0/24,0.0.0.0/0" ipv4.routes.anycast=true \
    ipv6.routes="2001:db8:3333::/64,::/0" ipv6.routes.anycast=true \
    ovn.ingress_mode="routed" \
    bgp.peers.peer1.address="127.0.0.2" bgp.peers.peer1.asn="65001"

  # Disable NAT so that each OVN network's own subnets are advertised, and give
  # them fixed internal subnets so that the advertised prefixes are known.
  lxc network create "${ovnnet1}" --type=ovn network="${uplink1}" \
    ipv4.address="10.20.0.1/24" ipv6.address="2001:db8:aaaa::1/64" ipv4.nat=false ipv6.nat=false
  lxc network create "${ovnnet2}" --type=ovn network="${uplink2}" \
    ipv4.address="10.30.0.1/24" ipv6.address="2001:db8:bbbb::1/64" ipv4.nat=false ipv6.nat=false
  lxc network create "${ovnnet3}" --type=ovn network="${uplink3}" \
    ipv4.address="10.40.0.1/24" ipv6.address="2001:db8:cccc::1/64" ipv4.nat=false ipv6.nat=false

  # Add a forward and a load balancer to two of the OVN networks, leaving the
  # third with only its own subnets. The forward and the load balancer of the
  # first network are advertised over the peer it shares with the third, so that
  # peer carries both kinds of listener as well as a network's own subnets. The
  # listen addresses are within the uplink's routes but outside its OVN ranges.
  lxc network forward create "${ovnnet1}" 192.0.2.50
  lxc network forward create "${ovnnet2}" 198.51.100.50
  lxc network load-balancer create "${ovnnet1}" 192.0.2.60
  lxc network load-balancer create "${ovnnet2}" 198.51.100.60

  local ovn1_router_ip4 ovn1_router_ip6 ovn2_router_ip4 ovn2_router_ip6 ovn3_router_ip4 ovn3_router_ip6
  ovn1_router_ip4="$(lxc network get "${ovnnet1}" volatile.network.ipv4.address | cut -d/ -f1)"
  ovn1_router_ip6="$(lxc network get "${ovnnet1}" volatile.network.ipv6.address | cut -d/ -f1)"
  ovn2_router_ip4="$(lxc network get "${ovnnet2}" volatile.network.ipv4.address | cut -d/ -f1)"
  ovn2_router_ip6="$(lxc network get "${ovnnet2}" volatile.network.ipv6.address | cut -d/ -f1)"
  ovn3_router_ip4="$(lxc network get "${ovnnet3}" volatile.network.ipv4.address | cut -d/ -f1)"
  ovn3_router_ip6="$(lxc network get "${ovnnet3}" volatile.network.ipv6.address | cut -d/ -f1)"

  lxc init testimage c-ovn-bgp
  lxc config device add c-ovn-bgp eth0 nic network="${ovnnet1}" ipv4.routes.external="0.0.0.0/0" ipv6.routes.external="::/0"
  lxc config device add c-ovn-bgp eth1 nic network="${ovnnet2}" ipv4.routes.external="0.0.0.0/0" ipv6.routes.external="::/0"
  lxc start c-ovn-bgp

  # assert_peer_route checks that the BGP debug output advertises the given prefix
  # with the given next-hop to the given peer.
  assert_peer_route() {
    jq --exit-status --arg peer "$1" --arg prefix "$2" --arg nh "$3" \
      '.peers[] | select(.address == $peer) | [.routes[] | select(.prefix == $prefix and .nexthop == $nh)] | length == 1' \
      <<< "$4" >/dev/null
  }

  # refute_peer_route checks that the BGP debug output does not advertise the
  # given prefix to the given peer.
  refute_peer_route() {
    jq --exit-status --arg peer "$1" --arg prefix "$2" \
      '[.peers[] | select(.address == $peer) | .routes[] | select(.prefix == $prefix)] | length == 0' \
      <<< "$3" >/dev/null
  }

  # wait_for_bgp_routes waits for the BGP debug output to advertise the expected
  # total number of routes, and prints it. The routes are only asserted
  # individually after this, so that a route that has not been propagated yet is
  # not reported as missing. The optional second argument is how many seconds to
  # wait for.
  wait_for_bgp_routes() {
    local expected="$1"
    local maxWait="${2:-30}"
    local out=""

    for _ in $(seq "${maxWait}"); do
      out="$(lxc query /internal/testing/bgp 2>/dev/null || true)"
      if [ -n "${out}" ] && jq --exit-status --argjson expected "${expected}" \
        '[.peers[] | .routes // [] | .[]] | length == $expected' <<< "${out}" >/dev/null 2>&1; then
        printf '%s' "${out}"
        return 0
      fi

      sleep 1
    done

    echo "ERROR: Expected ${expected} advertised BGP routes after ${maxWait}s, aborting" >&2
    lxc query /internal/testing/bgp >&2 || true
    return 1
  }

  # Check peer route announcements, waiting first for the expected number of
  # routes to appear: each OVN network's own subnets, its forward, its load
  # balancer and its instance NIC external routes, each with the OVN router's
  # next-hop. ovnnet3 is reached through the peer that uplink3 shares with
  # uplink1.
  sub_test "Export OVN network routes to the uplink's BGP peers"
  local output=""
  output="$(wait_for_bgp_routes 14)"

  # Each uplink's peer must receive its OVN network's own subnets, its forwards,
  # its load balancers and its instance NIC external routes, each with the OVN
  # router's next-hop.
  assert_peer_route 127.0.0.2 "10.20.0.0/24" "${ovn1_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "2001:db8:aaaa::/64" "${ovn1_router_ip6}" "${output}"
  assert_peer_route 127.0.0.2 "192.0.2.50/32" "${ovn1_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "192.0.2.60/32" "${ovn1_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "0.0.0.0/0" "${ovn1_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "::/0" "${ovn1_router_ip6}" "${output}"

  assert_peer_route 127.0.0.3 "10.30.0.0/24" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "2001:db8:bbbb::/64" "${ovn2_router_ip6}" "${output}"
  assert_peer_route 127.0.0.3 "198.51.100.50/32" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "198.51.100.60/32" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "0.0.0.0/0" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "::/0" "${ovn2_router_ip6}" "${output}"

  # The shared peer carries the OVN network of both of the uplinks using it.
  assert_peer_route 127.0.0.2 "10.40.0.0/24" "${ovn3_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "2001:db8:cccc::/64" "${ovn3_router_ip6}" "${output}"

  # Each peer must only receive routes belonging to its own uplink's OVN network.
  sub_test "Keep OVN network routes isolated per uplink"
  local prefix
  for prefix in "10.30.0.0/24" "2001:db8:bbbb::/64" "198.51.100.50/32" "198.51.100.60/32"; do
    refute_peer_route 127.0.0.2 "${prefix}" "${output}"
  done

  for prefix in "10.20.0.0/24" "2001:db8:aaaa::/64" "192.0.2.50/32" "192.0.2.60/32" "10.40.0.0/24" "2001:db8:cccc::/64"; do
    refute_peer_route 127.0.0.3 "${prefix}" "${output}"
  done

  # The peer address shared by uplink1 and uplink3 must list both as owners.
  jq --exit-status '[.peers[] | select(.address == "127.0.0.2") | .owners | length] == [2]' <<< "${output}"

  # A network that would reach the same peer with a prefix another network
  # already advertises there with a different next-hop must be refused, as the
  # shared session can only advertise one of the next-hops. ovnnet4 takes
  # ovnnet1's subnet and is attached to uplink3, which shares uplink1's peer.
  sub_test "Refuse a network whose prefix conflicts with a shared peer"
  local conflictOut
  if conflictOut="$(lxc network create "${ovnnet4}" --type=ovn network="${uplink3}" \
      ipv4.address="10.20.0.1/24" ipv4.nat=false 2>&1)"; then
    echo "ERROR: Creating a network that advertises a prefix already advertised with a second next-hop succeeded, aborting" >&2
    exit 1
  fi

  if ! grep -qF "more than one next-hop" <<< "${conflictOut}"; then
    echo "ERROR: Expected a BGP prefix conflict to be reported, got: ${conflictOut}" >&2
    exit 1
  fi

  # The same conflict must be refused when a network reaches an already
  # advertising peer by being pointed at it after the fact, rather than when it
  # starts. uplink4 advertises ovnnet1's subnet over its own peer, so moving that
  # peer onto uplink1's address would give the prefix a second next-hop there.
  sub_test "Refuse pointing an uplink at a peer advertising the prefix differently"
  lxc network create "${uplink4}" --type=physical parent="dummy4$$" \
    ipv4.gateway="10.10.10.1/24" \
    ipv4.ovn.ranges="10.10.10.100-10.10.10.200" \
    ipv4.routes="10.10.10.0/24,0.0.0.0/0" ipv4.routes.anycast=true \
    ovn.ingress_mode="routed" \
    bgp.peers.peer1.address="127.0.0.4" bgp.peers.peer1.asn="65001"
  lxc network create "${ovnnet5}" --type=ovn network="${uplink4}" \
    ipv4.address="10.20.0.1/24" ipv4.nat=false

  local conflictSetOut
  if conflictSetOut="$(lxc network set "${uplink4}" bgp.peers.peer1.address="127.0.0.2" 2>&1)"; then
    echo "ERROR: Pointing ${uplink4} at a peer already advertising 10.20.0.0/24 with a different next-hop succeeded, aborting" >&2
    exit 1
  fi

  if ! grep -qF "more than one next-hop" <<< "${conflictSetOut}"; then
    echo "ERROR: Expected a BGP prefix conflict to be reported, got: ${conflictSetOut}" >&2
    exit 1
  fi

  # Remove the extra uplink and network, leaving the routes expected below.
  lxc network delete "${ovnnet5}"
  lxc network delete "${uplink4}"

  # Restart LXD and check that every route is re-advertised on network start,
  # including the load balancers'. Load balancer prefixes are exported when the
  # network is set up, so a failure here means they are missing from the network
  # start path.
  sub_test "Re-advertise OVN network routes after an LXD restart"
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  output="$(wait_for_bgp_routes 14 60)"

  # Check the load balancer prefixes specifically, so a partial restoration names
  # the missing route.
  assert_peer_route 127.0.0.2 "192.0.2.60/32" "${ovn1_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "198.51.100.60/32" "${ovn2_router_ip4}" "${output}"

  # Delete the instance and the first OVN network, then check that all of its
  # routes (including the load balancer's) are withdrawn from its uplink's peer
  # while the second network's routes are unaffected.
  sub_test "Withdraw OVN network routes when the network is deleted"
  lxc delete -f c-ovn-bgp
  lxc network delete "${ovnnet1}"

  # Wait for the deleted network's routes and the deleted instance's external
  # routes to be withdrawn from both peers, leaving those of ovnnet2 and
  # ovnnet3.
  output="$(wait_for_bgp_routes 6)"

  # None of the deleted network's routes may remain advertised.
  refute_peer_route 127.0.0.2 "10.20.0.0/24" "${output}"
  refute_peer_route 127.0.0.2 "2001:db8:aaaa::/64" "${output}"
  refute_peer_route 127.0.0.2 "192.0.2.50/32" "${output}"
  refute_peer_route 127.0.0.2 "192.0.2.60/32" "${output}"
  refute_peer_route 127.0.0.2 "0.0.0.0/0" "${output}"
  refute_peer_route 127.0.0.2 "::/0" "${output}"

  # The deleted instance's external routes are withdrawn from the other peer too.
  refute_peer_route 127.0.0.3 "0.0.0.0/0" "${output}"
  refute_peer_route 127.0.0.3 "::/0" "${output}"

  # The second network's routes must be unaffected, as must those of the OVN
  # network reached over the peer that uplink3 shares with uplink1.
  assert_peer_route 127.0.0.3 "10.30.0.0/24" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "198.51.100.50/32" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.3 "198.51.100.60/32" "${ovn2_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "10.40.0.0/24" "${ovn3_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "2001:db8:cccc::/64" "${ovn3_router_ip6}" "${output}"

  # Release uplink1's use of the peer it shares with uplink3. The session must
  # stay up for uplink3, which keeps advertising its own network's routes.
  sub_test "Keep a shared BGP peer up while another uplink still uses it"
  lxc network unset "${uplink1}" bgp.peers.peer1.address
  lxc network unset "${uplink1}" bgp.peers.peer1.asn

  # Wait for ${uplink1} to release the shared peer, then check that ${uplink3}
  # keeps advertising its network's routes over it.
  local released=false
  for _ in $(seq 30); do
    output="$(lxc query /internal/testing/bgp 2>/dev/null || true)"
    if [ -n "${output}" ] && jq --exit-status '[.peers[] | select(.address == "127.0.0.2") | .owners | length] == [1]' <<< "${output}" >/dev/null 2>&1; then
      released=true
      break
    fi

    sleep 1
  done

  # Fail explicitly if releasing one uplink took the shared session with it.
  if [ "${released}" != "true" ]; then
    echo "ERROR: Shared peer 127.0.0.2 was not kept up for ${uplink3} after ${uplink1} released it, aborting" >&2
    lxc query /internal/testing/bgp >&2 || true
    exit 1
  fi

  assert_peer_route 127.0.0.2 "10.40.0.0/24" "${ovn3_router_ip4}" "${output}"
  assert_peer_route 127.0.0.2 "2001:db8:cccc::/64" "${ovn3_router_ip6}" "${output}"

  unset -f assert_peer_route refute_peer_route wait_for_bgp_routes

  test_network_ovn_cleanup_bgp
  unset -f test_network_ovn_cleanup_bgp

  network_ovn_acl_security

  # Validate northbound database is now empty.
  reset_row_count
  assert_row_count

  unset_ovn_configuration
}

network_ovn_acl_security() {
  sub_test "OVN ACL security enforcement and edge cases"

  local uplink="upacl$$"
  local ovn_a="ovna$$"
  local ovn_b="ovnb$$"
  local acl_deny="acl-deny-$$"
  local acl_peer="acl-peer-$$"
  local acl_rev="acl-rev-$$"
  local acl_log="acl-log-$$"
  local acl_cidr="acl-cidr-$$"

  lxc network create "${uplink}" \
    ipv4.address=10.10.20.1/24 ipv4.nat=true \
    ipv4.dhcp.ranges=10.10.20.2-10.10.20.199 \
    ipv4.ovn.ranges=10.10.20.200-10.10.20.254 \
    ipv6.address=fd42:4242:4242:1020::1/64 ipv6.nat=true \
    ipv6.ovn.ranges=fd42:4242:4242:1020::200-fd42:4242:4242:1020::254 \
    ipv4.routes=192.0.2.0/24 ipv6.routes=2001:db8:1:2::/64

  lxc network create "${ovn_a}" --type=ovn network="${uplink}" \
    ipv4.address=10.10.21.1/24 ipv4.nat=true \
    ipv6.address=fd42:4242:4242:1021::1/64 ipv6.nat=true

  lxc network create "${ovn_b}" --type=ovn network="${uplink}" \
    ipv4.address=10.10.22.1/24 ipv4.nat=true \
    ipv6.address=fd42:4242:4242:1022::1/64 ipv6.nat=true

  lxc network peer create "${ovn_a}" peera "${ovn_b}"
  lxc network peer create "${ovn_b}" peerb "${ovn_a}"

  # 1. Baseline DHCP and Router Solicitation rules are scoped to router / standard destinations (0002).
  ovn-nbctl --bare --columns=match find acl | grep -F 'ip4.dst == 10.10.21.1 && udp.dst == 67'
  ovn-nbctl --bare --columns=match find acl | grep -F 'ip6.dst == fd42:4242:4242:1021::1 && udp.dst == 547'
  ovn-nbctl --bare --columns=match find acl | grep -F 'ip6.dst == ff02::2 && nd_rs'
  ! ovn-nbctl --bare --columns=match find acl | grep -F 'udp.dst == 67' | grep -vF 'ip4.dst ==' || false

  # Launch two instances on ovn_a and configure their IPv4 addresses.
  lxc network acl create "${acl_deny}"
  lxc network set "${ovn_a}" security.acls="${acl_deny}"

  lxc launch testimage acl-c1 --network "${ovn_a}"
  lxc launch testimage acl-c2 --network "${ovn_a}"

  local ovn_a_id c1_uuid c2_uuid c1_lsp c2_lsp c1_ip4 c2_ip4
  ovn_a_id="$(lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovn_a}'")"
  c1_uuid="$(lxc query /1.0/instances/acl-c1 | jq --raw-output --exit-status '.config."volatile.uuid"')"
  c2_uuid="$(lxc query /1.0/instances/acl-c2 | jq --raw-output --exit-status '.config."volatile.uuid"')"
  c1_lsp="lxd-net${ovn_a_id}-instance-${c1_uuid}-eth0"
  c2_lsp="lxd-net${ovn_a_id}-instance-${c2_uuid}-eth0"
  c1_ip4="$(ovn-nbctl get logical_switch_port "${c1_lsp}" dynamic_addresses | tr -d '"' | cut -d' ' -f2)"
  c2_ip4="$(ovn-nbctl get logical_switch_port "${c2_lsp}" dynamic_addresses | tr -d '"' | cut -d' ' -f2)"
  lxc exec acl-c1 -- ip -4 addr add "${c1_ip4}/24" dev eth0
  lxc exec acl-c1 -- ip -4 route add default via 10.10.21.1 dev eth0
  lxc exec acl-c2 -- ip -4 addr add "${c2_ip4}/24" dev eth0
  lxc exec acl-c2 -- ip -4 route add default via 10.10.21.1 dev eth0

  # 2. Egress ACLs use from-lport with apply-after-lb=true and block VIP DNAT bypass (0003).
  local c1_egress_uuid
  c1_egress_uuid="$(ovn-nbctl --bare --columns=_uuid find acl "match=\"inport == \\\"${c1_lsp}\\\"\"" | head -n1)"
  [ -n "${c1_egress_uuid}" ]
  [ "$(ovn-nbctl get acl "${c1_egress_uuid}" direction)" = "from-lport" ]
  [ "$(ovn-nbctl get acl "${c1_egress_uuid}" options:apply-after-lb)" = '"true"' ]

  # Create a network forward VIP pointing to acl-c2 and allow only the VIP (not acl-c2's backend IP).
  # Because egress ACLs run after LB/DNAT (apply-after-lb=true), pinging the VIP must still be blocked.
  lxc network forward create "${ovn_a}" 192.0.2.50 target_address="${c2_ip4}"
  lxc network acl rule add "${acl_deny}" egress action=allow protocol=icmp4 destination=192.0.2.50/32
  lxc network acl rule add "${acl_deny}" ingress action=allow protocol=icmp4 source="${c1_ip4}/32"
  ! lxc exec acl-c1 -- ping -c1 -W2 192.0.2.50 || false

  # Allowing the real backend IP permits traffic as expected.
  lxc network acl rule add "${acl_deny}" egress action=allow protocol=icmp4 destination="${c2_ip4}/32"
  lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}"

  lxc network forward delete "${ovn_a}" 192.0.2.50
  lxc network acl rule remove "${acl_deny}" egress action=allow protocol=icmp4 destination=192.0.2.50/32
  lxc network acl rule remove "${acl_deny}" egress action=allow protocol=icmp4 destination="${c2_ip4}/32"
  lxc network acl rule remove "${acl_deny}" ingress action=allow protocol=icmp4 source="${c1_ip4}/32"

  # 2b. Egress rules targeting @external, @internal, and another ACL name must work in from-lport
  #     for both explicit allow (under default reject) and explicit drop (under default allow).
  local acl_target="acl-target-$$"
  lxc network acl create "${acl_target}"
  lxc config device set acl-c2 eth0 security.acls="${acl_target}"

  # Default reject + explicit allow for @external, @internal, and ACL name.
  ! lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1 || false
  ! lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}" || false

  lxc network acl rule add "${acl_deny}" egress action=allow protocol=icmp4 destination="@external"
  lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1
  ! lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}" || false
  lxc network acl rule remove "${acl_deny}" egress action=allow protocol=icmp4 destination="@external"

  lxc network acl rule add "${acl_deny}" egress action=allow protocol=icmp4 destination="@internal"
  lxc network acl rule add "${acl_target}" ingress action=allow protocol=icmp4 source="@internal"
  lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}"
  ! lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1 || false
  lxc network acl rule remove "${acl_deny}" egress action=allow protocol=icmp4 destination="@internal"
  lxc network acl rule remove "${acl_target}" ingress action=allow protocol=icmp4 source="@internal"

  lxc network acl rule add "${acl_deny}" egress action=allow protocol=icmp4 destination="${acl_target}"
  lxc network acl rule add "${acl_target}" ingress action=allow protocol=icmp4 source="${acl_deny}"
  lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}"
  ! lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1 || false
  lxc network acl rule remove "${acl_deny}" egress action=allow protocol=icmp4 destination="${acl_target}"
  lxc network acl rule remove "${acl_target}" ingress action=allow protocol=icmp4 source="${acl_deny}"

  # Default allow + explicit drop for @external, @internal, and ACL name.
  lxc network set "${ovn_a}" security.acls.default.egress.action=allow security.acls.default.ingress.action=allow
  lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1
  lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}"

  lxc network acl rule add "${acl_deny}" egress action=drop protocol=icmp4 destination="@external"
  ! lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1 || false
  lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}"
  lxc network acl rule remove "${acl_deny}" egress action=drop protocol=icmp4 destination="@external"

  # Dropping @internal without a protocol filter must block other instances while still
  # allowing traffic to the internal network gateway (e.g. gateway ping, DNS, unicast DHCP).
  lxc network acl rule add "${acl_deny}" egress action=drop destination="@internal"
  ! lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}" || false
  lxc exec acl-c1 -- ping -c1 -W2 10.10.21.1
  lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1
  lxc network acl rule remove "${acl_deny}" egress action=drop destination="@internal"

  lxc network acl rule add "${acl_deny}" egress action=drop protocol=icmp4 destination="${acl_target}"
  ! lxc exec acl-c1 -- ping -c1 -W2 "${c2_ip4}" || false
  lxc exec acl-c1 -- ping -c1 -W2 10.10.20.1
  lxc network acl rule remove "${acl_deny}" egress action=drop protocol=icmp4 destination="${acl_target}"

  lxc network unset "${ovn_a}" security.acls.default.egress.action
  lxc network unset "${ovn_a}" security.acls.default.ingress.action
  lxc config device unset acl-c2 eth0 security.acls
  lxc network acl delete "${acl_target}"

  # 3. Referenced ACL port group is created when updating an already-attached ACL (0004),
  #    and security.acls.default.egress.logged=true is honored on from-lport default rule.
  lxc network acl create "${acl_log}"
  lxc network acl rule add "${acl_deny}" ingress action=allow source="${acl_log}"
  local acl_log_id
  acl_log_id="$(lxd sql global --format csv "SELECT id FROM networks_acls WHERE name = '${acl_log}'")"
  ovn-nbctl --bare --columns=name find port_group | grep -Fx "lxd_acl${acl_log_id}"
  lxc network acl rule remove "${acl_deny}" ingress action=allow source="${acl_log}"

  lxc network set "${ovn_a}" security.acls="${acl_log}" security.acls.default.egress.logged=true
  c1_egress_uuid="$(ovn-nbctl --bare --columns=_uuid find acl "match=\"inport == \\\"${c1_lsp}\\\"\"" | head -n1)"
  [ "$(ovn-nbctl get acl "${c1_egress_uuid}" direction)" = "from-lport" ]
  [ "$(ovn-nbctl get acl "${c1_egress_uuid}" log)" = "true" ]
  lxc network unset "${ovn_a}" security.acls.default.egress.logged
  lxc network set "${ovn_a}" security.acls="${acl_deny}"
  lxc network acl delete "${acl_log}"

  # 4. Cross-network peer references are rejected across all attachment vectors and reverse order (0005),
  #    and egress-only peer references block peer deletion (0009).
  lxc network acl create "${acl_peer}"
  lxc network acl rule add "${acl_peer}" egress action=allow destination="@${ovn_a}/peera"

  # Egress-only peer reference must prevent deleting peera (0009).
  ! lxc network peer delete "${ovn_a}" peera || false

  # Network attachment on ovn_b must fail.
  ! lxc network set "${ovn_b}" security.acls="${acl_peer}" || false

  # Direct instance NIC attachment on ovn_b must fail.
  ! lxc init testimage acl-peer-inst --network "${ovn_b}" --device "eth0,security.acls=${acl_peer}" || false

  # Profile NIC attachment on ovn_b must fail.
  lxc profile create "prof-peer-$$"
  ! lxc profile device add "prof-peer-$$" eth0 nic network="${ovn_b}" security.acls="${acl_peer}" || false
  lxc profile delete "prof-peer-$$"

  # Reverse order: attach empty ACL to ovn_b, then add rule referencing ovn_a's peer — must fail.
  lxc network acl create "${acl_rev}"
  lxc network set "${ovn_b}" security.acls="${acl_rev}"
  ! lxc network acl rule add "${acl_rev}" egress action=allow destination="@${ovn_a}/peera" || false
  lxc network unset "${ovn_b}" security.acls
  lxc network acl delete "${acl_rev}"

  # 5. CIDR host bits and IPv4-mapped IPv6 subjects are canonicalized (0006).
  lxc network acl create "${acl_cidr}"
  lxc network acl rule add "${acl_cidr}" ingress action=allow source=192.0.2.5/24
  lxc network acl rule add "${acl_cidr}" ingress action=allow source=2001:db8::5/64
  lxc network acl rule add "${acl_cidr}" ingress action=allow source=::ffff:192.0.2.1
  lxc network set "${ovn_a}" security.acls="${acl_deny},${acl_cidr}"
  ovn-nbctl --bare --columns=match find acl | grep -F 'ip4.src == 192.0.2.0/24'
  ovn-nbctl --bare --columns=match find acl | grep -F 'ip6.src == 2001:db8::/64'
  ovn-nbctl --bare --columns=match find acl | grep -F 'ip4.src == 192.0.2.1'
  lxc network set "${ovn_a}" security.acls="${acl_deny}"
  lxc network acl delete "${acl_cidr}"

  # 6. ACL ID-prefix deletion safety in both directions (0007).
  local short_acl long_acl short_id long_id
  short_acl="acl-id-short-$$"
  lxc network acl create "${short_acl}"
  short_id="$(lxd sql global --format csv "SELECT id FROM networks_acls WHERE name = '${short_acl}'")"
  # Create ACLs until we obtain one whose ID starts with short_id (e.g. short_id*10).
  local extra_acls=()
  local target_id=$((short_id * 10))
  local cur_id="${short_id}"
  while [ "${cur_id}" -lt "${target_id}" ]; do
    local tmp_acl="acl-pad-${cur_id}-$$"
    lxc network acl create "${tmp_acl}"
    cur_id="$(lxd sql global --format csv "SELECT id FROM networks_acls WHERE name = '${tmp_acl}'")"
    if [ "${cur_id}" -eq "${target_id}" ]; then
      long_acl="${tmp_acl}"
    else
      extra_acls+=("${tmp_acl}")
    fi
  done
  for tmp_acl in "${extra_acls[@]}"; do
    lxc network acl delete "${tmp_acl}"
  done
  long_id="${target_id}"

  lxc network set "${ovn_a}" security.acls="${short_acl},${long_acl}"
  ovn-nbctl --bare --columns=name find port_group | grep -Fx "lxd_acl${short_id}"
  ovn-nbctl --bare --columns=name find port_group | grep -Fx "lxd_acl${long_id}"

  # Detach/delete short_id ACL and verify long_id port group survives.
  lxc network set "${ovn_a}" security.acls="${long_acl}"
  lxc network acl delete "${short_acl}"
  ! ovn-nbctl --bare --columns=name find port_group | grep -Fx "lxd_acl${short_id}" || false
  ovn-nbctl --bare --columns=name find port_group | grep -Fx "lxd_acl${long_id}"

  # Clean up long_acl and restore acl_deny.
  lxc network set "${ovn_a}" security.acls="${acl_deny}"
  lxc network acl delete "${long_acl}"

  # 7. Long NIC name with default ACL logging does not exceed OVN's 63-char name limit (0008).
  lxc network set "${ovn_a}" security.acls.default.ingress.logged=true security.acls.default.egress.logged=true
  lxc init testimage acl-longnic --network "${ovn_a}"
  lxc config device remove acl-longnic eth0
  lxc config device add acl-longnic "eth01234567890123456789012345678901234567890" nic network="${ovn_a}"
  lxc start acl-longnic
  local acl_name
  while IFS= read -r acl_name; do
    [ -z "${acl_name}" ] && continue
    [ "${#acl_name}" -le 63 ]
  done <<< "$(ovn-nbctl --bare --columns=name find acl)"
  lxc delete -f acl-longnic
  lxc network unset "${ovn_a}" security.acls.default.ingress.logged
  lxc network unset "${ovn_a}" security.acls.default.egress.logged

  # 8. Per-NIC security.acls.default.*.action cannot bypass network default action (0013).
  # Network has security.acls=acl_deny (default reject); NIC cannot override to allow.
  ! lxc config device set acl-c1 eth0 security.acls="${acl_deny}" security.acls.default.egress.action=allow || false

  # Restricted project enforces the same rule.
  local default_pool
  default_pool="$(lxc profile device get default root pool)"
  lxc project create "proj-acl-$$" \
    -c features.images=false -c features.profiles=true -c features.networks=false \
    -c restricted=true -c "restricted.networks.access=${ovn_a}"
  lxc profile device add default root disk path=/ pool="${default_pool}" --project "proj-acl-$$"
  if lxc init testimage acl-proj-c1 --project "proj-acl-$$" --network "${ovn_a}" \
    --device "eth0,security.acls=${acl_deny}" \
    --device "eth0,security.acls.default.egress.action=allow"; then
    echo "ERROR: Restricted project NIC unexpectedly overrode network ACL default action" >&2
    exit 1
  fi
  lxc project delete "proj-acl-$$"

  # Runtime tightening: network allow -> reject updates NIC default egress ACL to reject.
  lxc network set "${ovn_a}" security.acls.default.egress.action=allow
  lxc config device set acl-c1 eth0 security.acls="${acl_deny}" security.acls.default.egress.action=allow
  lxc network set "${ovn_a}" security.acls.default.egress.action=reject
  c1_egress_uuid="$(ovn-nbctl --bare --columns=_uuid find acl "match=\"inport == \\\"${c1_lsp}\\\"\"" | head -n1)"
  [ "$(ovn-nbctl get acl "${c1_egress_uuid}" action)" = "reject" ]
  lxc config device unset acl-c1 eth0 security.acls.default.egress.action
  lxc config device unset acl-c1 eth0 security.acls

  # Backward compatibility: when network has NO security.acls, NIC may set default.egress.action=allow.
  lxc init testimage acl-compat --network "${ovn_b}" \
    --device "eth0,security.acls=${acl_deny}" \
    --device "eth0,security.acls.default.egress.action=allow"
  lxc delete -f acl-compat

  # 9. Startup patch network_ovn_acl_rules retries when OVN is unreachable and upgrades legacy to-lport egress default ACLs (0012).
  local c2_egress_uuid orig_nb_conn
  lxc config set acl-c2 boot.autostart=false
  c2_egress_uuid="$(ovn-nbctl --bare --columns=_uuid find acl "match=\"inport == \\\"${c2_lsp}\\\"\"" | head -n1)"
  ovn-nbctl set acl "${c2_egress_uuid}" direction=to-lport action=allow
  ovn-nbctl remove acl "${c2_egress_uuid}" options apply-after-lb
  lxd sql local "DELETE FROM patches WHERE name='network_ovn_acl_rules'"

  # Retry resilience: with OVN unreachable, LXD starts without crashing and leaves the patch unrecorded.
  orig_nb_conn="$(lxc config get network.ovn.northbound_connection)"
  lxc config set network.ovn.northbound_connection="tcp:127.0.0.1:1"
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true
  ! lxd sql local --format csv "SELECT name FROM patches WHERE name='network_ovn_acl_rules'" | grep -Fx "network_ovn_acl_rules" || false

  # Restore OVN connection and restart; patch must now run, record itself, and upgrade the legacy ACL.
  lxc config set network.ovn.northbound_connection="${orig_nb_conn}"
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true
  lxd sql local --format csv "SELECT name FROM patches WHERE name='network_ovn_acl_rules'" | grep -Fx "network_ovn_acl_rules"
  c2_egress_uuid="$(ovn-nbctl --bare --columns=_uuid find acl "match=\"inport == \\\"${c2_lsp}\\\"\"" | head -n1)"
  [ "$(ovn-nbctl get acl "${c2_egress_uuid}" direction)" = "from-lport" ]
  [ "$(ovn-nbctl get acl "${c2_egress_uuid}" action)" = "allow-related" ]
  [ "$(ovn-nbctl get acl "${c2_egress_uuid}" options:apply-after-lb)" = '"true"' ]

  # Cleanup everything so assert_row_count verifies zero leaked OVN NB rows.
  lxc delete -f acl-c1 acl-c2
  lxc network unset "${ovn_a}" security.acls
  lxc network unset "${ovn_a}" security.acls.default.egress.action
  lxc network acl delete "${acl_peer}"
  lxc network acl delete "${acl_deny}"
  lxc network peer delete "${ovn_a}" peera
  lxc network peer delete "${ovn_b}" peerb
  lxc network delete "${ovn_a}"
  lxc network delete "${ovn_b}"
  lxc network delete "${uplink}"
}

wait_for_pool_status() {
  network="${1}"
  load_balancer_ip="${2}"
  pool="${3}"
  status="${4}"
  targets="${5}"

  for i in $(seq 1 5); do
    if lxc network load-balancer pool info "${network}" "${pool}" | yq --exit-status '."load-balancers"."'"${load_balancer_ip}"':80" | map(select(.status == "'"${status}"'")) | length == '"${targets}"''; then
      break
    fi

    # As the pool has a check interval of 1 second, the targets should be present after 5 iterations/seconds.
    if [ "$i" -eq 5 ]; then
      echo "${targets} targets failed to become ${status} within the expected time"
      exit 1
    fi

    sleep 1
  done
}

probe_pool_targets() {
  load_balancer_ip="${1}"
  shift
  valid_responses=("$@")

  # Declare an array to track all responses.
  declare -A seen
  for valid in "${valid_responses[@]}"; do
    seen["${valid}"]=false
  done

  # Try 100 times to be sure we got a response from all instances, as the load balancer may choose the same instance for multiple consecutive requests.
  for i in $(seq 1 100); do
    # We have to use a fairly long connect timeout to ensure the first request goes through when using OVN load balancer health checks.
    # When using the gateway/router as source IP for the health checks, there seems to be an initial MAC binding missing which drops
    # the backend's reply for the SYN sent by curl.
    # Therefore wait for retransmit.
    # All of the following requests will go through immediately.
    response="$(curl --silent --connect-timeout 120 -H "Connection: close" "http://${load_balancer_ip}:80")"
    match=false
    for valid in "${valid_responses[@]}"; do
      if [ "${response}" = "${valid}" ]; then
        # Indicate we got a valid response.
        match=true

        # Record the response.
        seen["${response}"]=true
        break
      fi
    done

    # Exit in case the response wasn't expected.
    if [ "${match}" = "false" ]; then
      echo "Unexpected response from load balancer: ${response}"
      exit 1
    fi
  done

  # Check that every expected response was observed at least once.
  for valid in "${valid_responses[@]}"; do
    if [ "${seen[${valid}]}" = "false" ]; then
      echo "Load balancer never responded with: ${valid}"
      exit 1
    fi
  done
}

instance_ip4_address() {
  local uuid internal_switch_port_name address

  uuid="$(lxc query /1.0/instances/"${1}" | jq --raw-output --exit-status '.config."volatile.uuid"')"
  internal_switch_port_name="${chassis_group_name}-instance-${uuid}-eth0"

  # If no explicit ipv4.address is set on the instance, check the dynamic_addresses field.
  address="$(ovn-nbctl get logical_switch_port "${internal_switch_port_name}" dynamic_addresses | tr -d '"' | cut -d' ' -f 2)"
  if [ "${address}" = "[]" ]; then
    # There are no dynamic addresses, get the one which was specifically set in the addresses field.
    ovn-nbctl get logical_switch_port "${internal_switch_port_name}" addresses | tr -d '"' | cut -d' ' -f 2
  else
    echo "${address}"
  fi
}

setup_instance_ip4_interface() {
  local address gateway

  # First flush all addresses currently set on the device.
  lxc exec "${1}" -- ip -4 addr flush dev eth0
  address="$(instance_ip4_address "${1}")"
  lxc exec "${1}" -- ip -4 addr add "${address}/24" dev eth0
  # Replace the default route if it already exists.
  gateway="${address%.*}.1"
  lxc exec "${1}" -- ip -4 route replace default via "${gateway}" dev eth0
}

auto_allocate_forwards_ip4() {
  # Network X.X.X.0/29 has 5 usable addresses (.2, .3, .4, .5, .6), excluding the uplink's gateway (.1), broadcast address (.7), and network address (.0).
  echo "Allocate all available IPv4 addresses for forwards."
  for _ in $(seq 5); do
    lxc network forward create "${ovn_network}" --allocate=ipv4
  done

  echo "Check that there is no forward with uplink's IPv4 gateway."
  ! lxc network forward show "${ovn_network}" "${1}.1" || false

  echo "Check that there is no more available IPv4 addresses left."
  ! lxc network forward create "${ovn_network}" --allocate=ipv4 || false

  echo "Clean up forwards."
  for i in $(seq 2 6); do
    lxc network forward delete "${ovn_network}" "${1}.${i}"
  done
}

auto_allocate_forwards_ip6() {
  # Network X:X:X:X::/125 has 6 usable addresses (::2, ::3, ::4, ::5, ::6, ::7), excluding the uplink's gateway (::1) and the subnet-router anycast address (::).
  echo "Allocate all available IPv6 addresses for forwards."
  for _ in $(seq 6); do
    lxc network forward create "${ovn_network}" --allocate=ipv6
  done

  echo "Check that there is no forward with uplink's IPv6 gateway."
  ! lxc network forward show "${ovn_network}" "${1}::1" || false

  echo "Check that there is no more available IPv6 addresses left."
  ! lxc network forward create "${ovn_network}" --allocate=ipv6 || false

  echo "Clean up forwards."
  for i in $(seq 2 7); do
    lxc network forward delete "${ovn_network}" "${1}::${i}"
  done
}

auto_allocate_load_balancers_ip4() {
  # Network X.X.X.0/29 has 5 usable addresses (.2, .3, .4, .5, .6), excluding the uplink's gateway (.1), broadcast address (.7), and network address (.0).
  echo "Allocate all available IPv4 addresses for load balancers."
  for _ in $(seq 5); do
    lxc network load-balancer create "${ovn_network}" --allocate=ipv4
  done

  echo "Check that there is no load balancer with uplink's IPv4 gateway."
  ! lxc network load-balancer show "${ovn_network}" "${1}.1" || false

  echo "Check that there is no more available IPv4 addresses left."
  ! lxc network load-balancer create "${ovn_network}" --allocate=ipv4 || false

  echo "Clean up load balancers."
  for i in $(seq 2 6); do
    lxc network load-balancer delete "${ovn_network}" "${1}.${i}"
  done
}

auto_allocate_load_balancers_ip6() {
  # Network X:X:X:X::/125 has 6 usable addresses (::2, ::3, ::4, ::5, ::6, ::7), excluding the uplink's gateway (::1) and the subnet-router anycast address (::).
  echo "Allocate all available IPv6 addresses for load balancers."
  for _ in $(seq 6); do
    lxc network load-balancer create "${ovn_network}" --allocate=ipv6
  done

  echo "Check that there is no load balancer with uplink's IPv6 gateway."
  ! lxc network load-balancer show "${ovn_network}" "${1}::1" || false

  echo "Check that there is no more available IPv6 addresses left."
  ! lxc network load-balancer create "${ovn_network}" --allocate=ipv6 || false

  echo "Clean up load balancers."
  for i in $(seq 2 7); do
    lxc network load-balancer delete "${ovn_network}" "${1}::${i}"
  done
}

wrap_ipv6() {
    local ip="$1"
    if [[ "${ip}" == *:* && "${ip}" != \[*\] ]]; then
        printf '[%s]\n' "${ip}"
    else
        printf '%s\n' "${ip}"
    fi
}