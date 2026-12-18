# Test OVN cluster-wide operations and startup patches.
test_network_ovn_cluster() {
  if ! ovn_enabled; then
    export TEST_UNMET_REQUIREMENT="OVN not configured"
    return
  fi

  # shellcheck disable=SC2039,3043,SC2034
  local LXD_DIR ns driver port index target secret
  # shellcheck disable=SC2039,3043
  local LXD_ONE_DIR LXD_TWO_DIR cert nb_conn ovn_id router_port switch_name nd_rs_uuid ns1_pid ns2_pid
  local prefix="lxd$$"
  local bridge="${prefix}"
  local ns1="${prefix}1"
  local ns2="${prefix}2"
  local uplink="ovnuplink$$"
  local ovs_br="ovnbr$$"
  local ovnnet="ovnnet$$"
  local acl_name="ovnacl$$"

  # Ensure OVN NB starts clean.
  clear_ovn_nb_db

  setup_clustering_bridge

  setup_clustering_netns 1
  LXD_ONE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd_and_bootstrap_cluster "${ns1}" "${bridge}" "${LXD_ONE_DIR}"

  cert=$(sed ':a;N;$!ba;s/\n/\n\n/g' "${LXD_ONE_DIR}/cluster.crt")

  setup_clustering_netns 2
  LXD_TWO_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd_and_join_cluster "${ns2}" "${bridge}" "${cert}" 2 1 "${LXD_TWO_DIR}"

  # Cluster members run in isolated network namespaces bridged via 100.64.1.1/16,
  # so rewrite loopback OVN NB endpoints to the host bridge address.
  nb_conn="${LXD_OVN_NB_CONNECTION//127.0.0.1/100.64.1.1}"
  if [[ "${nb_conn}" =~ ^ssl: ]]; then
    LXD_DIR="${LXD_ONE_DIR}" lxc config set \
      network.ovn.northbound_connection="${nb_conn}" \
      network.ovn.client_cert="$(< "${LXD_OVN_NB_CLIENT_CRT_FILE}")" \
      network.ovn.client_key="$(< "${LXD_OVN_NB_CLIENT_KEY_FILE}")" \
      network.ovn.ca_cert="$(< "${LXD_OVN_NB_CA_CRT_FILE}")"
  else
    LXD_DIR="${LXD_ONE_DIR}" lxc config set network.ovn.northbound_connection="${nb_conn}"
  fi

  # Create a host OVS bridge and matching dummy interfaces in each member netns so a
  # physical uplink can be attached via OVN bridge mappings without cross-netns veths.
  ovs-vsctl --may-exist add-br "${ovs_br}"
  ns1_pid="$(< "${TEST_DIR}/ns/${ns1}/PID")"
  ns2_pid="$(< "${TEST_DIR}/ns/${ns2}/PID")"
  nsenter -m -n -t "${ns1_pid}" -- ip link add "${ovs_br}" type dummy
  nsenter -m -n -t "${ns1_pid}" -- ip link set "${ovs_br}" up
  nsenter -m -n -t "${ns2_pid}" -- ip link add "${ovs_br}" type dummy
  nsenter -m -n -t "${ns2_pid}" -- ip link set "${ovs_br}" up

  # Create a cluster-wide physical uplink and an OVN network with an ACL attached.
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${uplink}" --type=physical parent="${ovs_br}" --target node1
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${uplink}" --type=physical parent="${ovs_br}" --target node2
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${uplink}" --type=physical \
    ipv4.gateway=10.10.30.1/24 \
    ipv4.ovn.ranges=10.10.30.200-10.10.30.254 \
    ipv6.gateway=fd42:4242:4242:1030::1/64 \
    ipv6.ovn.ranges=fd42:4242:4242:1030::200-fd42:4242:4242:1030::254

  LXD_DIR="${LXD_ONE_DIR}" lxc network acl create "${acl_name}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network create "${ovnnet}" --type=ovn network="${uplink}" \
    bridge.mtu=1442 \
    ipv4.address=10.10.31.1/24 ipv4.nat=true \
    ipv6.address=fd42:4242:4242:1031::1/64 ipv6.nat=true \
    security.acls="${acl_name}"

  ovn_id="$(LXD_DIR="${LXD_ONE_DIR}" lxd sql global --format csv "SELECT id FROM networks WHERE name = '${ovnnet}'")"
  switch_name="lxd-net${ovn_id}-ls-int"
  router_port="${switch_name}-lsp-router"

  # Revert the switch's baseline nd_rs rule to the pre-patch format and remove from-lport baseline rules.
  nd_rs_uuid="$(ovn-nbctl --bare --columns=_uuid find acl \
    "external_ids:lxd_switch=${switch_name}" \
    "direction=to-lport" \
    "match=\"outport == \\\"${router_port}\\\" && ip6.dst == ff02::2 && nd_rs\"")"
  [ -n "${nd_rs_uuid}" ]
  ovn-nbctl set acl "${nd_rs_uuid}" "match=\"outport == \\\"${router_port}\\\" && nd_rs\""

  local from_uuid
  for from_uuid in $(ovn-nbctl --bare --columns=_uuid find acl "external_ids:lxd_switch=${switch_name}" "direction=from-lport"); do
    ovn-nbctl remove logical_switch "${switch_name}" acls "${from_uuid}"
  done

  # Clear patch marker on both members so both evaluate network_ovn_acl_rules on restart.
  LXD_DIR="${LXD_ONE_DIR}" lxd sql local "DELETE FROM patches WHERE name='network_ovn_acl_rules'"
  LXD_DIR="${LXD_TWO_DIR}" lxd sql local "DELETE FROM patches WHERE name='network_ovn_acl_rules'"

  # Restart non-selected member (node2) first: it must mark the patch applied without touching OVN NB.
  shutdown_lxd "${LXD_TWO_DIR}"
  LXD_NETNS="${ns2}" respawn_lxd "${LXD_TWO_DIR}" true
  LXD_DIR="${LXD_TWO_DIR}" lxd sql local --format csv "SELECT name FROM patches WHERE name='network_ovn_acl_rules'" | grep -Fx "network_ovn_acl_rules"
  ovn-nbctl --bare --columns=match find acl "external_ids:lxd_switch=${switch_name}" "direction=to-lport" | grep -Fx "outport == \"${router_port}\" && nd_rs"
  [ -z "$(ovn-nbctl --bare --columns=_uuid find acl "external_ids:lxd_switch=${switch_name}" "direction=from-lport" || echo fail)" ]

  # Restart selected member (node1): it must upgrade the baseline rules and restore from-lport rules.
  shutdown_lxd "${LXD_ONE_DIR}"
  LXD_NETNS="${ns1}" respawn_lxd "${LXD_ONE_DIR}" true
  LXD_DIR="${LXD_ONE_DIR}" lxd sql local --format csv "SELECT name FROM patches WHERE name='network_ovn_acl_rules'" | grep -Fx "network_ovn_acl_rules"
  ovn-nbctl --bare --columns=match find acl "external_ids:lxd_switch=${switch_name}" "direction=to-lport" | grep -Fx "outport == \"${router_port}\" && ip6.dst == ff02::2 && nd_rs"
  [ -n "$(ovn-nbctl --bare --columns=_uuid find acl "external_ids:lxd_switch=${switch_name}" "direction=from-lport")" ]

  # Cleanup cluster resources and daemons.
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${ovnnet}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network acl delete "${acl_name}"
  LXD_DIR="${LXD_ONE_DIR}" lxc network delete "${uplink}"

  nsenter -m -n -t "${ns1_pid}" -- ip link del "${ovs_br}"
  nsenter -m -n -t "${ns2_pid}" -- ip link del "${ovs_br}"
  ovs-vsctl --if-exists del-br "${ovs_br}"

  LXD_DIR="${LXD_TWO_DIR}" lxd shutdown
  LXD_DIR="${LXD_ONE_DIR}" lxd shutdown

  rm -f "${LXD_TWO_DIR}/unix.socket"
  rm -f "${LXD_ONE_DIR}/unix.socket"

  teardown_clustering_netns
  teardown_clustering_bridge

  kill_lxd "${LXD_ONE_DIR}"
  kill_lxd "${LXD_TWO_DIR}"
}
