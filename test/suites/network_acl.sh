test_network_acl() {
  firewallDriver=$(lxc info | awk -F ":" '/firewall:/{gsub(/ /, "", $0); print $2}')
  netName=lxdt$$

  lxc network create "${netName}" ipv4.address=192.0.2.1/24 ipv6.address=fd42:4242:4242:1010::1/64

  # Check basic ACL creation, listing, deletion and project namespacing support.
  ! lxc network acl create 192.168.1.1 || false # Don't allow non-hostname compatible names.
  lxc network acl create testacl
  lxc project create testproj -c features.networks=true
  lxc project create testproj2 -c features.networks=false
  lxc project create testproj3 -c features.networks=true
  lxc network acl create testacl --project testproj
  lxc network acl create testacl2 --project testproj3
  [ "$(lxc project show testproj | grep -cwF 'testacl')" = 1 ] # Check project sees testacl using it.
  ! lxc network acl create testacl --project testproj2 || false
  [ "$(lxc network acl ls -f csv | grep -cwF 'testacl')" = 1 ]
  [ "$(lxc network acl ls -f csv --project testproj | grep -cwF 'testacl')" = 1 ]
  [ "$(lxc network acl ls --project testproj3 -f csv | grep -cwF 'testacl2')" = 1 ]
  [ "$(lxc network acl ls --all-projects -f csv | grep -cwF 'testacl2')" = 1 ]
  ! lxc network acl ls -f csv | grep -wF 'testacl2' || false
  lxc network acl delete testacl
  lxc network acl delete testacl --project testproj
  lxc network acl delete testacl2 --project testproj3
  [ "$(lxc network acl ls -f csv || echo fail)" = "" ]
  [ "$(lxc network acl ls -f csv || echo fail)" = "" ]
  [ "$(lxc network acl ls -f csv --project testproj || echo fail)" = "" ]
  [ "$(lxc network acl ls --project testproj3 -f csv || echo fail)" = "" ]
  [ "$(lxc network acl ls --all-projects -f csv || echo fail)" = "" ]
  lxc project delete testproj
  lxc project delete testproj3

  # ACL creation from stdin.
  lxc network acl create testacl << EOF
description: Test ACL
egress: []
ingress:
- action: allow
  source: 192.168.1.1/32
  destination: 192.168.1.2/32
  protocol: tcp
  source_port: ""
  destination_port: "22"
  icmp_type: ""
  icmp_code: ""
  description: ""
  state: enabled
config:
  user.mykey: foo
EOF
  acl_show_output="$(lxc network acl list -f json | jq --exit-status '.[] | select(.name == "testacl")')"
  jq --exit-status '.description == "Test ACL"' <<< "${acl_show_output}"
  jq --exit-status '.ingress[0].action == "allow"' <<< "${acl_show_output}"
  jq --exit-status '.ingress[0].source == "192.168.1.1/32"' <<< "${acl_show_output}"
  jq --exit-status '.ingress[0].destination == "192.168.1.2/32"' <<< "${acl_show_output}"
  jq --exit-status '.ingress[0].destination_port == "22"' <<< "${acl_show_output}"
  jq --exit-status '.config["user.mykey"] == "foo"' <<< "${acl_show_output}"

  # ACL Patch. Check for merged config and replaced description, ingress and egress fields.
  lxc query --wait -X PATCH -d '{"config": {"user.myotherkey": "bah"}}' /1.0/network-acls/testacl
  acl_show_output="$(lxc network acl list -f json | jq --exit-status '.[] | select(.name == "testacl")')"
  jq --exit-status '.config["user.mykey"] == "foo"' <<< "${acl_show_output}"
  jq --exit-status '.config["user.myotherkey"] == "bah"' <<< "${acl_show_output}"
  jq --exit-status '.description == ""' <<< "${acl_show_output}"
  jq --exit-status '.ingress == []' <<< "${acl_show_output}"
  jq --exit-status '.egress == []' <<< "${acl_show_output}"

  # ACL edit from stdin.
  lxc network acl edit testacl << EOF
description: Test ACL updated
egress: []
ingress:
- action: allow
  source: 192.168.1.1/32
  destination: 192.168.1.2/32
  protocol: tcp
  source_port: ""
  destination_port: "22"
  icmp_type: ""
  icmp_code: ""
  description: "a rule description"
  state: enabled
config:
  user.mykey: foo
EOF
  acl_show_output=$(lxc network acl show testacl)
  [ "$(echo "$acl_show_output" | grep -cF 'description: Test ACL updated')" = 1 ]
  [ "$(echo "$acl_show_output" | grep -cF 'description: a rule description')" = 1 ]

  # ACL rule addition.
  ! lxc network acl rule add testacl outbound || false # Invalid direction
  ! lxc network acl rule add testacl ingress invalidfield=foo || false # Invalid field
  ! lxc network acl rule add testacl ingress action=accept || false # Invalid action
  ! lxc network acl rule add testacl ingress action=allow state=foo || false # Invalid state
  ! lxc network acl rule add testacl ingress action=allow source=foo || false # Invalid source
  ! lxc network acl rule add testacl ingress action=allow destination=foo || false # Invalid destination
  ! lxc network acl rule add testacl ingress action=allow source_port=foo || false # Invalid source port
  ! lxc network acl rule add testacl ingress action=allow destination_port=foo || false # Invalid destination port
  ! lxc network acl rule add testacl ingress action=allow source_port=999999999 || false # Invalid source port
  ! lxc network acl rule add testacl ingress action=allow destination_port=999999999 || false # Invalid destination port
  ! lxc network acl rule add testacl ingress action=allow protocol=foo || false # Invalid protocol
  ! lxc network acl rule add testacl ingress action=allow protocol=udp icmp_code=1 || false # Invalid icmp combination
  ! lxc network acl rule add testacl ingress action=allow protocol=icmp4 icmp_code=256 || false # Invalid icmp combination
  ! lxc network acl rule add testacl ingress action=allow protocol=icmp6 icmp_type=-1 || false # Invalid icmp combination

  echo "iptables does not support ipranges (192.168.1.1-192.168.1.3) so use CIDR instead"
  daddr="192.168.1.1-192.168.1.3"
  if [ "$firewallDriver" = "xtables" ]; then
    daddr="192.168.1.0/24"
  fi

  lxc network acl rule add testacl ingress action=allow source=192.168.1.2/32 protocol=tcp destination="${daddr}" destination_port="22, 2222-2223"
  ! lxc network acl rule add testacl ingress action=allow source=192.168.1.2/32 protocol=tcp destination="${daddr}" destination_port=22,2222-2223 || false # Dupe rule detection
  acl_show_output=$(lxc network acl show testacl)
  [ "$(echo "$acl_show_output" | grep -cF "destination: ${daddr}")" = 1 ]
  [ "$(echo "$acl_show_output" | grep -cF 'state: enabled')" -ge 2 ] # Default state enabled for new rules.

  echo "Apply ACL to network"
  lxc network set "${netName}" security.acls=testacl

  echo "Verify corresponding firewall rules"
  if [ "$firewallDriver" = "xtables" ]; then
    iptables -w -S | grep -xF -- "-A lxd_acl_${netName} -s 192.168.1.2/32 -d ${daddr} -o ${netName} -p tcp -m multiport --dports 22,2222:2223 -j ACCEPT"
  else
    nft -nn list chain inet lxd "acl.${netName}" | grep -F "oifname \"${netName}\" ip saddr 192.168.1.2 ip daddr ${daddr} tcp dport { 22, 2222-2223 } accept"
  fi

  if [ "$firewallDriver" = "nftables" ]; then
    sub_test "Check ACL and forwarding policy chains are never left empty while the network is reconfigured"
    nftMonitorLog="$(mktemp)"
    nft monitor > "${nftMonitorLog}" &
    nftMonitorPID=$!
    for _ in $(seq 50); do
      nft add table inet "${netName}mon"
      nft delete table inet "${netName}mon"
      if grep -qF "add table inet ${netName}mon" "${nftMonitorLog}"; then
        break
      fi

      sleep 0.1
    done

    lxc network set "${netName}" ipv4.dhcp.expiry=2h
    lxc network unset "${netName}" ipv4.dhcp.expiry
    kill "${nftMonitorPID}"
    wait "${nftMonitorPID}" || true

    # Each "# new generation" line ends an nftables transaction. In any transaction, a protected chain that has
    # rules or itself deleted must also have rules added.
    awk -v chains="fwd.${netName} acl.${netName} aclin.${netName} aclout.${netName} aclfwd.${netName}" '
      BEGIN { split(chains, c, " "); for (i in c) protected[c[i]] = 1 }
      $3 == "inet" && $4 == "lxd" && ($5 in protected) && $1 == "delete" { removed[$5] = 1 }
      $3 == "inet" && $4 == "lxd" && ($5 in protected) && $1 == "add" && $2 == "rule" { added[$5] = 1 }
      /^# new generation/ {
        for (ch in removed) if (!(ch in added)) { print "Chain " ch " left empty or deleted: " $0; bad = 1 }
        delete removed; delete added
      }
      END { exit bad }' "${nftMonitorLog}"
    rm "${nftMonitorLog}"

    nft -nn list chain inet lxd "acl.${netName}" | grep -F "oifname \"${netName}\" ip saddr 192.168.1.2 ip daddr ${daddr} tcp dport { 22, 2222-2223 } accept"
    nft -nn list chain inet lxd "fwd.${netName}"
  fi

  echo "Stop applying ACL to test network"
  lxc network unset "${netName}" security.acls

  if [ "$firewallDriver" = "nftables" ]; then
    echo "Check ACL chains are removed once no ACL applies"
    for chain in acl aclin aclout aclfwd; do
      ! nft list chain inet lxd "${chain}.${netName}" || false
    done

    echo "Check forwarding policy chain is removed once the network firewall is disabled"
    lxc network set "${netName}" ipv4.firewall=false ipv6.firewall=false
    ! nft list chain inet lxd "fwd.${netName}" || false
  fi

  echo "Delete test network"
  lxc network delete "${netName}"

  # ACL rule removal.
  lxc network acl rule add testacl ingress action=allow source=192.168.1.3/32 protocol=tcp destination="${daddr}" destination_port=22,2222-2223 description="removal rule test"
  ! lxc network acl rule remove testacl ingress || false # Fail if match multiple rules with no filter and no --force.
  ! lxc network acl rule remove testacl ingress destination_port=22,2222-2223 || false # Fail if match multiple rules with filter and no --force.
  lxc network acl rule remove testacl ingress description="removal rule test" # Single matching rule removal.
  ! lxc network acl rule remove testacl ingress description="removal rule test" || false # No match for removal fails.
  lxc network acl rule remove testacl ingress --force # Remove all ingress rules.
  [ "$(lxc network acl show testacl | grep -cF 'ingress: []')" = 1 ] # Check all ingress rules removed.

  # ACL rename.
  ! lxc network acl rename testacl 192.168.1.1 || false # Don't allow non-hostname compatible names.
  lxc network acl rename testacl testacl2
  lxc network acl show testacl2

  # ACL custom config.
  lxc network acl set testacl2 user.somekey foo
  [ "$(lxc network acl get testacl2 user.somekey | grep -cwF 'foo')" = 1 ]
  ! lxc network acl set testacl2 non.userkey || false
  lxc network acl unset testacl2 user.somekey
  [ "$(lxc network acl get testacl2 user.somekey || echo fail)" = "" ]

  lxc network acl delete testacl2
}
