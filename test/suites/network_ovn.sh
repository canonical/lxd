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

  ovn_encap_iface_name="$(ip -json address | jq -r '.[] | select(.addr_info | .[] | .local == "'"${ovn_encap_ip}"'" ) | .ifname')"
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

  c1_mac_address="$(lxc query /1.0/instances/c1 | jq -er '.config."volatile.eth0.hwaddr"')"
  c1_uuid="$(lxc query /1.0/instances/c1 | jq -er '.config."volatile.uuid"')"
  c1_internal_switch_port_name="${chassis_group_name}-instance-${c1_uuid}-eth0"

  # Busybox test image won't bring up the IPv4 interface by itself. Get the address and bring it up.
  c1_ipv4_address="$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" dynamic_addresses | tr -d '"' | cut -d' ' -f 2)"
  c1_ipv6_address="$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" dynamic_addresses | tr -d '"' | cut -d' ' -f 3)"
  lxc exec c1 -- ip -4 addr add "${c1_ipv4_address}/24" dev eth0
  lxc exec c1 -- ip -4 route add default via 10.24.140.1 dev eth0

  # Should now be able to get the same IPv4 address from the instance state.
  [ "$(lxc query /1.0/instances/c1?recursion=1 | jq -er '.state.network.eth0.addresses | .[] | select(.family == "inet").address')" = "${c1_ipv4_address}" ]

  # For IPv6, the interface will come up on it's own via SLAAC but we need to wait for DAD.
  wait_for_dad c1 eth0

  # Once up, we can verify the address is the same as in the dynamic addresses of the logical switch port.
  [ "$(lxc query /1.0/instances/c1?recursion=1 | jq -er '.state.network.eth0.addresses | .[] | select(.family == "inet6" and .scope == "global").address')" = "${c1_ipv6_address}" ]

  # Assert switch port configuration.
  ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" addresses | jq --exit-status '.[0] == "'"${c1_mac_address}"' dynamic"'
  [ "$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" dynamic_addresses)" = '"'"${c1_mac_address} ${c1_ipv4_address} ${c1_ipv6_address}"'"' ]
  [ "$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" external_ids:lxd_location)" = "none" ] # standalone location.
  [ "$(ovn-nbctl get logical_switch_port "${c1_internal_switch_port_name}" external_ids:lxd_switch)" = "${internal_switch_name}" ]

  # Assert DNS configuration.
  dns_entry_uuid="$(ovn-nbctl --format csv --no-headings find dns "external_ids:lxd_switch_port=${c1_internal_switch_port_name}" | cut -d, -f1)"
  [ "$(ovn-nbctl get dns "${dns_entry_uuid}" external_ids:lxd_switch)" = "${internal_switch_name}" ]
  [ "$(ovn-nbctl get dns "${dns_entry_uuid}" records:c1.lxd)" = '"'"${c1_ipv4_address} ${c1_ipv6_address}"'"' ]

  # Test DNS resolution.
  [ "$(lxc exec c1 -- nslookup c1.lxd 10.10.10.1 | grep -cF "${c1_ipv6_address}")" = 1 ]
  [ "$(lxc exec c1 -- nslookup c1.lxd fd42:4242:4242:1010::1 | grep -cF "${c1_ipv6_address}")" = 1 ]

  [ "$(lxc exec c1 -- nslookup "${c1_ipv4_address}" 10.10.10.1 | grep -cF c1.lxd)" = 1 ]
  [ "$(lxc exec c1 -- nslookup "${c1_ipv4_address}" fd42:4242:4242:1010::1 | grep -cF c1.lxd)" = 1 ]

  [ "$(lxc exec c1 -- nslookup "${c1_ipv6_address}" 10.10.10.1 | grep -cF c1.lxd)" = 1 ]
  [ "$(lxc exec c1 -- nslookup "${c1_ipv6_address}" fd42:4242:4242:1010::1 | grep -cF c1.lxd)" = 1 ]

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
  lxc network load-balancer port add "${ovn_network}" 192.0.2.1 tcp 80 c1-backend
  lxc network load-balancer port add "${ovn_network}" 2001:db8:1:2::1 tcp 80 c1-backend
  lxc network load-balancer port add "${ovn_network}" "${volatile_ip4}" udp 162 c1-backend
  lxc network load-balancer port add "${ovn_network}" "${volatile_ip6}" udp 162 c1-backend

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
  lxc network load-balancer port add "${ovn_network}" 10.24.140.20 tcp 80 c1-backend
  lxc network load-balancer port add "${ovn_network}" fd42:bd85:5f89:5293::20 tcp 80 c1-backend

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
    -c features.profiles=false \
    -c features.storage.volumes=false

  lxc project switch testovn

  # Project uplink IP limits are exclusive to projects with features.networks enabled.
  ! lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}" 0 || false
  ! lxc project set testovn limits.networks.uplink_ips.ipv6."${uplink_network}" 0 || false
  lxc project set testovn features.networks true
  lxc project set testovn limits.networks.uplink_ips.ipv4."${uplink_network}"=3 limits.networks.uplink_ips.ipv6."${uplink_network}"=3

  # We cannot restrict a project with uplink IP limits set.
  lxc project set testovn features.profiles true # Needed to restrict project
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
  lxc project set testovn features.profiles false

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


setup_instance_ip4_interface() {
  local uuid internal_switch_port_name ipv4_address

  uuid="$(lxc query /1.0/instances/"${1}" | jq -er '.config."volatile.uuid"')"
  internal_switch_port_name="${chassis_group_name}-instance-${uuid}-eth0"

  ipv4_address="$(ovn-nbctl get logical_switch_port "${internal_switch_port_name}" dynamic_addresses | tr -d '"' | cut -d' ' -f 2)"

  lxc exec "${1}" -- ip -4 addr add "${ipv4_address}/24" dev eth0
  lxc exec "${1}" -- ip -4 route add default via 10.24.140.1 dev eth0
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
