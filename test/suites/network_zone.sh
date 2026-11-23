test_network_zone() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc config unset core.https_address

  # Create a network
  netName=lxdt$$
  lxc network create "${netName}" \
        ipv4.address=192.0.2.1/24 \
        ipv6.address=fd42:4242:4242:1010::1/64

  # Enable the DNS listener on the bridge itself
  lxc config set core.dns_address 192.0.2.1:8853

  # Create the zones
  ! lxc network zone create /lxd.example.net || false
  lxc network zone create lxd.example.net/withslash
  lxc network zone delete lxd.example.net/withslash
  lxc network zone create lxd.example.net
  lxc network zone create 2.0.192.in-addr.arpa
  lxc network zone create 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa

  # Check a restricted project can only use the zones allowed by restricted.networks.zones.
  lxc project set default restricted=true restricted.devices.nic=allow restricted.networks.zones=lxd.example.net
  ! lxc network set "${netName}" dns.zone.reverse.ipv4=2.0.192.in-addr.arpa || false
  lxc network set "${netName}" dns.zone.forward=lxd.example.net
  lxc network unset "${netName}" dns.zone.forward
  lxc project unset default restricted
  lxc project unset default restricted.networks.zones
  lxc project unset default restricted.devices.nic

  # Link the zones to the network
  lxc network set "${netName}" \
    dns.zone.forward=lxd.example.net \
    dns.zone.reverse.ipv4=2.0.192.in-addr.arpa \
    dns.zone.reverse.ipv6=0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa

  # Put an instance on the network
  lxc init testimage c1 --network "${netName}"
  lxc config device set c1 eth0 ipv4.address=192.0.2.42
  lxc start c1

  # Wait for IPv4 and IPv6 addresses
  while :; do
    sleep 1
    [ -n "$(lxc list -c6 --format=csv c1)" ] || continue
    break
  done

  # Setup DNS peers
  lxc network zone set lxd.example.net peers.test.address=192.0.2.1
  lxc network zone set 2.0.192.in-addr.arpa peers.test.address=192.0.2.1
  lxc network zone set 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa peers.test.address=192.0.2.1

  # Check the zones
  DNS_ADDR="$(lxc config get core.dns_address | cut -d: -f1)"
  DNS_PORT="$(lxc config get core.dns_address | cut -d: -f2)"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -v "SOA" | grep "A"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep "AAAA"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep "PTR"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa | grep "PTR"

  # Check a forward zone name too long for a PTR record does not break the reverse zone.
  longZone="$(printf '%63s' '' | tr ' ' a).$(printf '%63s' '' | tr ' ' b).$(printf '%63s' '' | tr ' ' c).$(printf '%49s' '' | tr ' ' d).example.net"
  lxc network zone create "${longZone}"
  lxc network set "${netName}" dns.zone.forward="${longZone}"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr 2.0.192.in-addr.arpa | grep "SOA"
  lxc network set "${netName}" dns.zone.forward=lxd.example.net
  lxc network zone delete "${longZone}"

  # Test extra records
  lxc network zone record create lxd.example.net demo user.foo=bar
  lxc network zone record entry add lxd.example.net demo A 1.1.1.1 --ttl 900
  lxc network zone record entry add lxd.example.net demo A 2.2.2.2
  lxc network zone record entry add lxd.example.net demo AAAA 1111::1111 --ttl 1800
  lxc network zone record entry add lxd.example.net demo AAAA 2222::2222
  lxc network zone record entry add lxd.example.net demo MX "1 mx1.example.net." --ttl 900
  lxc network zone record entry add lxd.example.net demo MX "10 mx2.example.net." --ttl 900
  lxc network zone record list lxd.example.net
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep demo

  # Check values that would change the lines of the zone file are rejected.
  ! lxc network zone record entry add lxd.example.net demo A "$(printf '3.3.3.3\ninjected 300 IN A 6.6.6.6')" || false
  # shellcheck disable=SC2016
  ! lxc network zone record entry add lxd.example.net demo A "$(printf '3.3.3.3\n\\$ORIGIN injected.example.net.')" || false
  ! lxc network zone record create lxd.example.net "bad;name" || false
  ! lxc network zone set lxd.example.net dns.nameservers="ns1.example.net (" || false
  ! lxc network zone create "bad name.example.net" || false
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -F demo.lxd.example.net

  # Check records stored before they were validated are left out of the zone file.
  zoneID="(SELECT id FROM networks_zones WHERE name = 'lxd.example.net')"
  lxd sql global "INSERT INTO networks_zones_records (network_zone_id, name, description, entries) VALUES (${zoneID}, 'old bad', '', '[{\"type\":\"A\",\"value\":\"6.6.6.6\"}]'), (${zoneID}, 'old', '', '[{\"type\":\"A\",\"value\":\"7.7.7.7\\n\$ORIGIN injected.example.net.\"}]')"
  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -F demo.lxd.example.net
  ! dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net | grep -F -e 6.6.6.6 -e 7.7.7.7 || false
  lxd sql global "DELETE FROM networks_zones_records WHERE network_zone_id = ${zoneID} AND name IN ('old bad', 'old')"

  # Check that the listener survives a restart of LXD
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  dig "@${DNS_ADDR}" -p "${DNS_PORT}" axfr lxd.example.net

  # Cleanup
  lxc delete -f c1
  lxc network delete "${netName}"
  lxc network zone delete lxd.example.net
  lxc network zone delete 2.0.192.in-addr.arpa
  lxc network zone delete 0.1.0.1.2.4.2.4.2.4.2.4.2.4.d.f.ip6.arpa

  lxc config unset core.dns_address
  lxc config set core.https_address "${LXD_ADDR}"
}
