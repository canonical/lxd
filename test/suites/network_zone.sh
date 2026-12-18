test_network_zone() {
  ensure_import_testimage

  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"

  lxc config unset core.https_address

  # Create a network
  netName=lxdt$$
  lxc network create "${netName}" \
        ipv4.address=192.0.2.1/24 \
        ipv6.address=fd42:4242:4242:1010::1/64 \
        ipv6.dhcp.stateful=true

  # Create the zones
  ! lxc network zone create /lxd.example.net || false
  lxc network zone create lxd.example.net/withslash
  lxc network zone delete lxd.example.net/withslash
  lxc network zone create lxd.example.net
  lxc network zone create 2.0.192.in-addr.arpa
  lxc network zone create 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa

  # Create project and forward zone in project.
  lxc project create foo \
    -c features.images=false \
    -c restricted=true \
    -c restricted.networks.zones=example.net

  # Put an instance on the network in each project.
  lxc init testimage c1 --network "${netName}" -d eth0,ipv4.address=192.0.2.42 -d eth0,ipv6.address=fd42:4242:4242:1010::42
  lxc init testimage c2 --network "${netName}" --storage "${poolName}" -d eth0,ipv4.address=192.0.2.43 -d eth0,ipv6.address=fd42:4242:4242:1010::43 --project foo

  # Check features.networks.zones can be enabled if false in a non-empty project, but cannot be disabled again.
  lxc project set foo features.networks.zones=true
  ! lxc project set foo features.networks.zones=false || false

  # Check restricted.networks.zones is working.
  ! lxc network zone create lxdfoo.restricted.net --project foo || false

  # Create zone in project.
  lxc network zone create lxdfoo.example.net --project foo

  # Check listing zones from all projects.
  lxc network zone list --all-projects -f csv | grep -F 'default,lxd.example.net'
  lxc network zone list --all-projects -f csv | grep -F 'foo,lxdfoo.example.net'

  # Check associating a network to a missing zone isn't allowed.
  ! lxc network set "${netName}" dns.zone.forward missing || false
  ! lxc network set "${netName}" dns.zone.reverse.ipv4 missing || false
  ! lxc network set "${netName}" dns.zone.reverse.ipv6 missing || false

  # Check a restricted project can only use the zones allowed by restricted.networks.zones.
  lxc project set default restricted=true restricted.devices.nic=allow restricted.networks.zones=lxd.example.net
  ! lxc network set "${netName}" dns.zone.forward=lxdfoo.example.net || false
  lxc network set "${netName}" dns.zone.forward=lxd.example.net
  lxc network unset "${netName}" dns.zone.forward
  lxc project unset default restricted
  lxc project unset default restricted.devices.nic
  lxc project unset default restricted.networks.zones

  # Link the zones to the network
  lxc network set "${netName}" \
    dns.zone.forward="lxd.example.net, lxdfoo.example.net" \
    dns.zone.reverse.ipv4=2.0.192.in-addr.arpa \
    dns.zone.reverse.ipv6=0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa

  # Check that associating a network to multiple forward zones from the same project isn't allowed.
  lxc network zone create lxd2.example.net
  ! lxc network set "${netName}" dns.zone.forward "lxd.example.net, lxd2.example.net" || false
  lxc network zone delete lxd2.example.net

  # Check associating a network to multiple reverse zones isn't allowed.
  ! lxc network set "${netName}" dns.zone.reverse.ipv4 "2.0.192.in-addr.arpa, lxd.example.net" || false
  ! lxc network set "${netName}" dns.zone.reverse.ipv6 "0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa, lxd.example.net" || false

  lxc start c1
  lxc start c2 --project foo

  # Setup DNS peers
  lxc network zone set lxd.example.net peers.test.address=192.0.2.1
  lxc network zone set lxdfoo.example.net peers.test.address=192.0.2.1 --project=foo
  lxc network zone set 2.0.192.in-addr.arpa peers.test.address=192.0.2.1
  lxc network zone set 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa peers.test.address=192.0.2.1

  # Enable the DNS listener on the bridge itself
  DNS_ADDR="192.0.2.1"
  DNS_PORT="8853"
  lxc config set core.dns_address "${DNS_ADDR}:${DNS_PORT}"

  # Check the zones
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep "${netName}.gw.lxd.example.net.\s\+300\s\+IN\s\+A\s\+"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep "c1.lxd.example.net.\s\+300\s\+IN\s\+A\s\+"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep "${netName}.gw.lxd.example.net.\s\+300\s\+IN\s\+AAAA\s\+"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep "c1.lxd.example.net.\s\+300\s\+IN\s\+AAAA\s\+"

  # Check the c2 instance from project foo isn't in the forward view of lxd.example.net
  ! dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep "c2.lxd.example.net" || false

  # Check the c2 instance is the lxdfoo.example.net zone view, but not the network's gateways.
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net
  ! dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net | grep "${netName}.gw.lxdfoo.example.net.\s\+300\s\+IN\s\+A\s\+" || false
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net | grep "c2.lxdfoo.example.net.\s\+300\s\+IN\s\+A\s\+"
  ! dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net | grep "${netName}.gw.lxdfoo.example.net.\s\+300\s\+IN\s\+AAAA\s\+" || false
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net | grep "c2.lxdfoo.example.net.\s\+300\s\+IN\s\+AAAA\s\+"

  # Check the c1 instance from project default isn't in the forward view of lxdfoo.example.net
  ! dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net | grep "c1.lxd.example.net" || false

  # Check reverse zones include records from both projects associated to the relevant forward zone name.
  [ "$(dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep -Fcw "PTR")" = "3" ]
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep "300\s\+IN\s\+PTR\s\+${netName}.gw.lxd.example.net."
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep "300\s\+IN\s\+PTR\s\+c1.lxd.example.net."
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep "300\s\+IN\s\+PTR\s\+c2.lxdfoo.example.net."

  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa
  [ "$(dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa | grep -Fcw "PTR")" = "3" ]
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa | grep "300\s\+IN\s\+PTR\s\+${netName}.gw.lxd.example.net."
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa | grep "300\s\+IN\s\+PTR\s\+c1.lxd.example.net."
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa | grep "300\s\+IN\s\+PTR\s\+c2.lxdfoo.example.net."

  # Check a forward zone name too long for a PTR record does not break the reverse zone.
  longZone="$(printf '%63s' '' | tr ' ' a).$(printf '%63s' '' | tr ' ' b).$(printf '%63s' '' | tr ' ' c).$(printf '%49s' '' | tr ' ' d).example.net"
  lxc network zone create "${longZone}" --project foo
  lxc network set "${netName}" dns.zone.forward="lxd.example.net, ${longZone}"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep "300\s\+IN\s\+PTR\s\+c1.lxd.example.net."
  lxc network set "${netName}" dns.zone.forward="lxd.example.net, lxdfoo.example.net"
  lxc network zone delete "${longZone}" --project foo

  # Test extra records
  lxc network zone record create lxd.example.net demo user.foo=bar
  ! lxc network zone record create lxd.example.net demo user.foo=bar || false
  lxc network zone record entry add lxd.example.net demo A 1.1.1.1 --ttl 900
  lxc network zone record entry add lxd.example.net demo A 2.2.2.2
  lxc network zone record entry add lxd.example.net demo AAAA 1111::1111 --ttl 1800
  lxc network zone record entry add lxd.example.net demo AAAA 2222::2222
  lxc network zone record entry add lxd.example.net demo MX "1 mx1.example.net." --ttl 900
  lxc network zone record entry add lxd.example.net demo MX "10 mx2.example.net." --ttl 900
  lxc network zone record list lxd.example.net
  [ "$(dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -Fc demo.lxd.example.net)" = "6" ]
  lxc network zone record entry remove lxd.example.net demo A 1.1.1.1

  # Check values that would change the lines of the zone file are rejected.
  ! lxc network zone record entry add lxd.example.net demo A "$(printf '3.3.3.3\ninjected 300 IN A 6.6.6.6')" || false
  # shellcheck disable=SC2016
  ! lxc network zone record entry add lxd.example.net demo A "$(printf '3.3.3.3\n$ORIGIN injected.example.net.')" || false
  ! lxc network zone record create lxd.example.net "bad;name" || false
  ! lxc network zone set lxd.example.net dns.nameservers="ns1.example.net (" || false
  ! lxc network zone create "bad name.example.net" || false
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -F demo.lxd.example.net

  # Check records stored before they were validated are left out of the zone file.
  zoneID="$(lxd sql global --format csv "SELECT id FROM networks_zones WHERE name = 'lxd.example.net'")"
  lxd sql global "INSERT INTO networks_zones_records (network_zone_id, name, description, entries) VALUES (${zoneID}, 'old bad', '', '[{\"type\":\"A\",\"value\":\"6.6.6.6\"}]'), (${zoneID}, 'old', '', '[{\"type\":\"A\",\"value\":\"7.7.7.7\\n\$ORIGIN injected.example.net.\"}]')"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -F demo.lxd.example.net
  ! dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -F -e 6.6.6.6 -e 7.7.7.7 || false
  lxd sql global "DELETE FROM networks_zones_records WHERE network_zone_id = ${zoneID} AND name IN ('old bad', 'old')"

  lxd sql global 'SELECT * FROM networks_zones_records'
  lxc network zone record create lxdfoo.example.net demo user.foo=bar --project foo
  ! lxc network zone record create lxdfoo.example.net demo user.foo=bar --project foo || false
  lxc network zone record entry add lxdfoo.example.net demo A 1.1.1.1 --ttl 900 --project foo
  lxc network zone record entry add lxdfoo.example.net demo A 2.2.2.2 --project foo
  lxc network zone record entry add lxdfoo.example.net demo AAAA 1111::1111 --ttl 1800 --project foo
  lxc network zone record entry add lxdfoo.example.net demo AAAA 2222::2222 --project foo
  lxc network zone record entry add lxdfoo.example.net demo MX "1 mx1.example.net." --ttl 900 --project foo
  lxc network zone record entry add lxdfoo.example.net demo MX "10 mx2.example.net." --ttl 900 --project foo
  lxc network zone record list lxdfoo.example.net --project foo
  [ "$(dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxdfoo.example.net | grep -Fc demo.lxdfoo.example.net)" = "6" ]
  lxc network zone record entry remove lxdfoo.example.net demo A 1.1.1.1 --project foo

  # Test patching of network zone record.
  lxc network zone record create lxd.example.net patchtest user.key1=val1 user.key2=val2
  lxc network zone record entry add lxd.example.net patchtest A 3.3.3.3 --ttl 600

  # Patch config. Description, entries, and other config keys must be preserved.
  lxc query --wait -X PATCH /1.0/network-zones/lxd.example.net/records/patchtest -d '{"config": {"user.key1": "updated"}}'
  record_output="$(lxc query /1.0/network-zones/lxd.example.net/records/patchtest)"
  echo "${record_output}" | jq --exit-status '.config["user.key1"] == "updated"'
  echo "${record_output}" | jq --exit-status '.config["user.key2"] == "val2"'
  echo "${record_output}" | jq --exit-status '.entries | length == 1'

  # Patch entries. Description and config must be preserved.
  lxc query --wait -X PATCH /1.0/network-zones/lxd.example.net/records/patchtest -d '{"entries": [{"type": "A", "value": "4.4.4.4", "ttl": 300}]}'
  record_output="$(lxc query /1.0/network-zones/lxd.example.net/records/patchtest)"
  echo "${record_output}" | jq --exit-status '.config["user.key1"] == "updated"'
  echo "${record_output}" | jq --exit-status '.config["user.key2"] == "val2"'
  echo "${record_output}" | jq --exit-status '.entries[0].value == "4.4.4.4"'

  lxc network zone record delete lxd.example.net patchtest

  # Check that the listener survives a restart of LXD
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net

  # Cleanup
  lxc delete -f c1
  lxc delete -f c2 --project foo
  lxc network delete "${netName}"
  lxc network zone delete lxd.example.net
  lxc network zone delete lxdfoo.example.net --project foo
  lxc network zone delete 2.0.192.in-addr.arpa
  lxc network zone delete 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa
  lxc project delete foo

  lxc config unset core.dns_address
  lxc config set core.https_address "${LXD_ADDR}"
}
