# _nic_bridged_filtering_frame_delivered sends an IPv6 frame from the eth0 interface in the network namespace of
# senderPid and succeeds if it is received on listenIface in the network namespace of listenerPid (or of the host if
# empty). The remaining arguments describe the frame: <srcMAC> <dstMAC> <kind> <srcIP> <dstIP> [<target> <tllaMAC>
# [<decoyTarget>]]. The kind is one of "dhcpv6", "rs", "na" or "na-dstopt". A "na-dstopt" neighbor advertisement
# follows a Destination Options extension header whose padding holds decoyTarget and srcMAC where the target and
# TLLA MAC would be found in a neighbor advertisement without extension headers. A srcIP of "eui64" is the
# link-local address derived from srcMAC.
_nic_bridged_filtering_frame_delivered() {
  local senderPid="$1"
  local listenerPid="$2"
  local listenIface="$3"
  shift 3
  local marker="lxd-test-$$-${RANDOM}"
  local workDir listenPid rc
  workDir="$(mktemp -d)"

  cat > "${workDir}/frame.py" <<'EOF'
import pathlib
import socket
import struct
import sys
import time

mode, iface, marker = sys.argv[1], sys.argv[2], sys.argv[3].encode()

if mode == "listen":
    ready_file, received_file = sys.argv[4], sys.argv[5]
    sock = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0003))
    sock.bind((iface, 0))
    sock.settimeout(0.2)
    pathlib.Path(ready_file).write_text("ready", encoding="utf-8")
    deadline = time.monotonic() + 2
    while time.monotonic() < deadline:
        try:
            data = sock.recv(65535)
        except socket.timeout:
            continue

        if marker in data:
            pathlib.Path(received_file).write_text("received", encoding="utf-8")
            break

    sys.exit(0)


def checksum(data):
    if len(data) % 2:
        data += b"\0"

    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)

    return ~total & 0xFFFF


src_mac, dst_mac, kind, src_ip, dst_ip = sys.argv[4:9]
mac = bytes.fromhex(src_mac.replace(":", ""))
if src_ip == "eui64":
    src_ip = socket.inet_ntop(socket.AF_INET6, b"\xfe\x80" + b"\0" * 6 + bytes([mac[0] ^ 2]) + mac[1:3] + b"\xff\xfe" + mac[3:])

src = socket.inet_pton(socket.AF_INET6, src_ip)
dst = socket.inet_pton(socket.AF_INET6, dst_ip)
ext = b""
if kind == "dhcpv6":
    next_header, csum_offset = 17, 6
    payload = b"\x01\x00\x00\x01" + marker
    upper = struct.pack("!HHHH", 546, 547, 8 + len(payload), 0) + payload
elif kind == "rs":
    next_header, csum_offset = 58, 2
    upper = struct.pack("!BBHI", 133, 0, 0, 0) + marker
elif kind in ("na", "na-dstopt"):
    next_header, csum_offset = 58, 2
    target = socket.inet_pton(socket.AF_INET6, sys.argv[9])
    tlla = bytes.fromhex(sys.argv[10].replace(":", ""))
    upper = struct.pack("!BBHI", 136, 0, 0, 0x20000000) + target + b"\x02\x01" + tlla + marker
    if kind == "na-dstopt":
        # Destination Options header holding a PadN option that spans packet offsets 44 to 71, with the decoy
        # target at offset 48 and the source MAC at offset 66.
        decoy = socket.inet_pton(socket.AF_INET6, sys.argv[11])
        ext = bytes([58, 3, 1, 28]) + b"\0" * 4 + decoy + b"\0" * 2 + mac
else:
    sys.exit("Unknown frame kind " + kind)

pseudo = src + dst + struct.pack("!I3xB", len(upper), next_header)
csum = checksum(pseudo + upper)
upper = upper[:csum_offset] + struct.pack("!H", csum) + upper[csum_offset + 2:]
first_header = 60 if ext else next_header
packet = struct.pack("!IHBB", 6 << 28, len(ext) + len(upper), first_header, 255) + src + dst + ext + upper
frame = bytes.fromhex(dst_mac.replace(":", "")) + mac + b"\x86\xdd" + packet

sock = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
sock.bind((iface, 0))
sock.send(frame)
EOF

  if [ -n "${listenerPid}" ]; then
    nsenter -t "${listenerPid}" -n python3 "${workDir}/frame.py" listen "${listenIface}" "${marker}" "${workDir}/ready" "${workDir}/received" &
  else
    python3 "${workDir}/frame.py" listen "${listenIface}" "${marker}" "${workDir}/ready" "${workDir}/received" &
  fi

  listenPid=$!
  for _ in $(seq 50); do
    if [ -e "${workDir}/ready" ]; then
      break
    fi

    sleep 0.1
  done

  nsenter -t "${senderPid}" -n python3 "${workDir}/frame.py" send eth0 "${marker}" "$@"
  wait "${listenPid}"

  rc=1
  if [ -e "${workDir}/received" ]; then
    rc=0
  fi

  rm -rf "${workDir}"
  return "${rc}"
}

test_container_devices_nic_bridged_filtering() {
  firewallDriver=$(lxc info | awk -F ":" '/firewall:/{gsub(/ /, "", $0); print $2}')

  if [ "$firewallDriver" != "xtables" ] && [ "$firewallDriver" != "nftables" ]; then
    echo "Unrecognised firewall driver: ${firewallDriver}"
    false
  fi

  if [ "$firewallDriver" = "xtables" ]; then
    if readlink -f "$(command -v ebtables)" | grep -wF nft >/dev/null; then
      echo "==> SKIP: ebtables must be legacy version (try update-alternatives --set ebtables /usr/sbin/ebtables-legacy)"
      return
    fi
  fi

  ensure_import_testimage

  # Record how many nics we started with.
  startNicCount=$(find /sys/class/net | wc -l)

  ctPrefix="nt$$"
  brName="lxdt$$"

  # Standard bridge with random subnet and a bunch of options.
  lxc network create "${brName}"
  lxc network set "${brName}" dns.mode managed
  lxc network set "${brName}" dns.domain blah
  lxc network set "${brName}" ipv4.nat true

  # Routing is required for container to container traffic as filtering requires br_netfilter module.
  # This then causes bridged traffic to go through the FORWARD chain in iptables.
  lxc network set "${brName}" ipv4.routing true
  lxc network set "${brName}" ipv6.routing true

  lxc network set "${brName}" ipv6.dhcp.stateful true
  lxc network set "${brName}" bridge.hwaddr 00:11:22:33:44:55
  lxc network set "${brName}" ipv4.address 192.0.2.1/24
  lxc network set "${brName}" ipv6.address 2001:db8:1::1/64
  [ "$(< "/sys/class/net/${brName}/address")" = "00:11:22:33:44:55" ]

  # Create profile for new containers by atomically modifying nictype and parent to ensure validation passes.
  lxc profile show default | sed  "s/nictype: p2p/nictype: bridged\\n    parent: ${brName}/" | lxc profile create "${ctPrefix}"

  # Launch first container.
  lxc init testimage "${ctPrefix}A" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}A" eth0 nic nictype=nic name=eth0 nictype=bridged parent="${brName}"
  lxc start "${ctPrefix}A"
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.2/24 dev eth0

  # Launch second container.
  lxc init testimage "${ctPrefix}B" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}B" eth0 nic nictype=nic name=eth0 nictype=bridged parent="${brName}"
  lxc start "${ctPrefix}B"
  lxc exec "${ctPrefix}B" -- ip a add 192.0.2.3/24 dev eth0

  # Check basic connectivity without any filtering.
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3

  # Enable MAC filtering on CT A and test.
  lxc config device set "${ctPrefix}A" eth0 security.mac_filtering true
  ctAMAC=$(lxc config get "${ctPrefix}A" volatile.eth0.hwaddr)

  # Check MAC filter is present in firewall.
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)
  if [ "$firewallDriver" = "xtables" ]; then
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${ctAMAC} -i ${ctAHost} -j DROP" ; then
      echo "MAC filter not applied as part of mac_filtering in ebtables"
      false
    fi
    if ! iptables -w -t raw -S PREROUTING | grep -iF -- "--mac-source ${ctAMAC} -m udp --dport 67 -m u32 ! --u32"; then
      echo "MAC DHCP chaddr filter not applied as part of mac_filtering in iptables"
      false
    fi
  else
    # shellcheck disable=SC2001
    macHex=$(echo "${ctAMAC}" |sed "s/://g")
    macDec=$(printf "%d" 0x"${macHex}")
    macHex=$(printf "0x%x" "${macDec}")

    for table in "prert" "in"
    do
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether saddr != ${ctAMAC} drop"; then
        echo "MAC filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done

    for table in "in" "fwd"
    do
      rules=$(nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0")

      if ! echo "${rules}" | grep -F "iifname \"${ctAHost}\" arp saddr ether != ${ctAMAC} drop"; then
        echo "MAC ARP filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 @th,208,48 != (${macHex}|${macDec}) drop"; then
        echo "MAC NDP filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      # DHCP chaddr anti-spoof: an instance must not release or alter another instance's lease or
      # DNS name by forging the BOOTP chaddr (GHSA-ch2g-rpx5-6fhp).
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" ether type 0x0800 udp dport 67 @th,288,48 != (${macHex}|${macDec}) drop"; then
        echo "MAC DHCP chaddr filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Setup fake MAC inside container.
  lxc exec "${ctPrefix}A" -- ip link set dev eth0 address 00:11:22:33:44:56 up

  # Check that ping is no longer working (i.e its filtered after fake MAC setup).
  if lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1; then
      echo "MAC filter not working to host"
      false
  fi

  # Check that ping is no longer working (i.e its filtered after fake MAC setup).
  if lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3; then
      echo "MAC filter not working to other container"
      false
  fi

  # Restore real MAC
  lxc exec "${ctPrefix}A" -- ip link set dev eth0 address "${ctAMAC}" up

  # Check basic connectivity with MAC filtering but real MAC configured.
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3

  # Stop CT A and check filters are cleaned up.
  lxc stop -f "${ctPrefix}A"
  if [ "$firewallDriver" = "xtables" ]; then
    if ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${ctAMAC} -i ${ctAHost} -j DROP" ; then
        echo "MAC filter still applied as part of mac_filtering in ebtables"
        false
    fi
    if iptables -w -t raw -S PREROUTING | grep -iF -- "--mac-source ${ctAMAC} "; then
        echo "MAC DHCP chaddr filter still applied as part of mac_filtering in iptables"
        false
    fi
  else
    for table in "prert" "in" "fwd"; do
      if nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0"; then
        echo "MAC filter still applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Add a fake IPv4 and check connectivity
  lxc start "${ctPrefix}A"
  lxc exec "${ctPrefix}A" -- ip link set dev eth0 address "${ctAMAC}" up
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.254/24 dev eth0
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3

  # Enable IPv4 filtering on CT A and test (disable security.mac_filtering to check its applied too).
  lxc config device set "${ctPrefix}A" eth0 ipv4.address 192.0.2.2
  lxc config device set "${ctPrefix}A" eth0 security.mac_filtering false
  lxc config device set "${ctPrefix}A" eth0 security.ipv4_filtering true
  lxc config device set "${ctPrefix}A" eth0 ipv4.routes 198.51.100.0/24
  lxc config device set "${ctPrefix}A" eth0 ipv4.routes.external 203.0.113.0/24

  # Check MAC and IPv4 filter is present in firewall.
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)
  if [ "$firewallDriver" = "xtables" ]; then
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${ctAMAC} -i ${ctAHost} -j DROP" ; then
      echo "MAC filter not applied as part of ipv4_filtering in ebtables"
      false
    fi
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F "192.0.2.2" ; then
        echo "IPv4 filter not applied as part of ipv4_filtering in ebtables"
        false
    fi
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F "198.51.100.0/24" ; then
        echo "IPv4 filter for ipv4.routes not applied as part of ipv4_filtering in ebtables"
        false
    fi
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F "203.0.113.0/24" ; then
        echo "IPv4 filter for ipv4.routes.external not applied as part of ipv4_filtering in ebtables"
        false
    fi
  else
    for table in "prert" "in"
    do
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether saddr != ${ctAMAC} drop"; then
        echo "MAC filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done

    for table in "in" "fwd"
    do
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" arp saddr ether != ${ctAMAC} drop"; then
        echo "MAC ARP filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ip saddr 192.0.2.2 accept"; then
        echo "IPv4 filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" arp saddr ip 192.0.2.2 accept"; then
        echo "IPv4 ARP filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ip saddr 198.51.100.0/24 accept"; then
        echo "IPv4 filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" arp saddr ip 198.51.100.0/24 accept"; then
        echo "IPv4 ARP filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ip saddr 203.0.113.0/24 accept"; then
        echo "IPv4 filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" arp saddr ip 203.0.113.0/24 accept"; then
        echo "IPv4 ARP filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Check DHCPv4 allocation still works.
  lxc exec "${ctPrefix}A" -- ip link set dev eth0 address "${ctAMAC}" up
  lxc exec "${ctPrefix}A" -- udhcpc -f -i eth0 -n -q -t5
  lxc exec "${ctPrefix}A" -- ip a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.2/24 dev eth0

  # Check basic connectivity with IPv4 filtering and real IPs configured.
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3

  # Add a fake IP
  lxc exec "${ctPrefix}A" -- ip a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.254/24 dev eth0

  # Check that ping is no longer working (i.e its filtered after fake IP setup).
  if lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1; then
      echo "IPv4 filter not working to host"
      false
  fi

  # Check that ping is no longer working (i.e its filtered after fake IP setup).
  if lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3; then
      echo "IPv4 filter not working to other container"
      false
  fi

  # Add a fake IP within ipv4.routes range (198.51.100.0/24)
  lxc exec "${ctPrefix}A" -- ip a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 198.51.100.1/32 dev eth0
  lxc exec "${ctPrefix}A" -- ip r add 192.0.2.0/24 dev eth0
  lxc exec "${ctPrefix}B" -- ip r add 198.51.100.0/24 dev eth0

  # Check that ping is still working (i.e the filter did not apply to the ipv4.routes subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1; then
      echo "IPv4 filter is preventing traffic from within ipv4.routes"
      false
  fi

  # Check that ping is still working (i.e the filter did not apply to the ipv4.routes subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3; then
      echo "IPv4 filter is preventing traffic from within ipv4.routes"
      false
  fi

  # Add a fake IP within ipv4.routes.external range (203.0.113.0/24)
  lxc exec "${ctPrefix}A" -- ip a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 203.0.113.1/32 dev eth0
  lxc exec "${ctPrefix}A" -- ip r add 192.0.2.0/24 dev eth0
  lxc exec "${ctPrefix}B" -- ip r add 203.0.113.0/24 dev eth0

  # Check that ping is still working (i.e the filter did not apply to the ipv4.routes.external subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1; then
      echo "IPv4 filter is preventing traffic from within ipv4.routes.external"
      false
  fi

  # Check that ping is still working (i.e the filter did not apply to the ipv4.routes.external subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.3; then
      echo "IPv4 filter is preventing traffic from within ipv4.routes.external"
      false
  fi

  # Stop CT A and check filters are cleaned up in firewall.
  lxc stop -f "${ctPrefix}A"
  if [ "$firewallDriver" = "xtables" ]; then
    if ebtables --concurrent -L --Lmac2 --Lx | grep -F "${ctAHost}" ; then
        echo "IPv4 filter still applied as part of ipv4_filtering in ebtables"
        false
    fi
  else
    for table in "prert" "in" "fwd"; do
      if nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0"; then
        echo "IPv4 filter still applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Remove static IP and check IP filter works with previous DHCP lease.
  rm "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0"
  lxc config device unset "${ctPrefix}A" eth0 ipv4.address
  lxc start "${ctPrefix}A"
  if ! grep -F "192.0.2.2" "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0" ; then
    echo "dnsmasq host config doesnt contain previous lease as static IPv4 config"
    false
  fi

  lxc stop -f "${ctPrefix}A"
  lxc config device set "${ctPrefix}A" eth0 security.ipv4_filtering false
  rm "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0"

  # Simulate 192.0.2.2 being used by another container, next free IP is 192.0.2.3
  kill "$(awk '/^pid/ {print $2}' "${LXD_DIR}"/networks/"${brName}"/dnsmasq.pid)"
  echo "$(date --date="1hour" +%s) 00:16:3e:55:4c:fd 192.0.2.2 c1 ff:6f:c3:ab:c5:00:02:00:00:ab:11:f8:5c:3d:73:db:b2:6a:06" > "${LXD_DIR}/networks/${brName}/dnsmasq.leases"
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true
  lxc config device set "${ctPrefix}A" eth0 security.ipv4_filtering true
  lxc start "${ctPrefix}A"

  if ! grep -F "192.0.2.3" "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0" ; then
    echo "dnsmasq host config doesnt contain sequentially allocated static IPv4 config"
    false
  fi

  # Simulate changing DHCPv4 ranges.
  lxc stop -f "${ctPrefix}A"
  lxc network set "${brName}" ipv4.dhcp.ranges "192.0.2.100-192.0.2.110"
  lxc start "${ctPrefix}A"

  if ! grep -F "192.0.2.100" "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0" ; then
    echo "dnsmasq host config doesnt contain sequentially range allocated static IPv4 config"
    false
  fi

  # Make sure br_netfilter is loaded, needed for IPv6 filtering.
  modprobe br_netfilter || true
  read -r CALL_IP6TABLES < /proc/sys/net/bridge/bridge-nf-call-ip6tables || true
  if [ "${CALL_IP6TABLES:-0}" -ne 1 ]; then
    echo "br_netfilter didn't load, skipping IPv6 filter checks"
    lxc delete -f "${ctPrefix}A"
    lxc delete -f "${ctPrefix}B"
    lxc profile delete "${ctPrefix}"
    lxc network delete "${brName}"
    modprobe -r br_netfilter || true
    return
  fi

  # Add a fake IPv6 and check connectivity
  lxc exec "${ctPrefix}B" -- ip -6 a add 2001:db8:1::3/64 dev eth0
  wait_for_dad "${ctPrefix}B" eth0

  lxc exec "${ctPrefix}A" -- ip link set dev eth0 address "${ctAMAC}" up
  lxc exec "${ctPrefix}A" -- ip -6 a add 2001:db8:1::254 dev eth0
  wait_for_dad "${ctPrefix}A" eth0
  lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::1
  lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::3

  # Enable IPv6 filtering on CT A and test (disable security.mac_filtering to check its applied too).
  lxc config device set "${ctPrefix}A" eth0 ipv6.address 2001:db8:1::2
  lxc config device set "${ctPrefix}A" eth0 security.mac_filtering false
  lxc config device set "${ctPrefix}A" eth0 security.ipv6_filtering true

  # Set the ipv6.routes with mask ::ffff (i.e. subnet is last four hex digits)
  lxc config device set "${ctPrefix}A" eth0 ipv6.routes 2001:db8:2::/64
  lxc config device set "${ctPrefix}A" eth0 ipv6.routes.external 2001:db8:3::/64

  # Check MAC filter is present in firewall.
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)
  # shellcheck disable=SC2001
  macHex=$(echo "${ctAMAC}" |sed "s/://g")

  if [ "$firewallDriver" = "xtables" ]; then
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${ctAMAC} -i ${ctAHost} -j DROP" ; then
        echo "MAC filter not applied as part of ipv6_filtering in ebtables"
        false
    fi

    # Check NDP MAC filter is present in ip6tables.
    if ! ip6tables -S -w -t filter | grep -F "${macHex}" ; then
        echo "MAC NDP filter not applied as part of ipv6_filtering in ip6tables"
        false
    fi

    # Check NDP IPv6 filter is present in ip6tables.
    if ! ip6tables -S -w -t filter | grep -F "20010db8000100000000000000000002" ; then
        echo "IPv6 NDP filter not applied as part of ipv6_filtering in ip6tables"
        false
    fi

    # Check NDP IPv6 filter for ipv6.routes is present in ip6tables.
    if ! ip6tables -S -w -t filter | grep -F "20010db800020000" ; then
        echo "IPv6 NDP filter for ipv6.routes not applied as part of ipv6_filtering in ip6tables"
        false
    fi

    # Check NDP IPv6 filter for ipv6.routes.external is present in ip6tables.
    if ! ip6tables -S -w -t filter | grep -F "20010db800030000" ; then
        echo "IPv6 NDP filter for ipv6.routes.external not applied as part of ipv6_filtering in ip6tables"
        false
    fi

    # Check IPv6 filter is present in ebtables.
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F "2001:db8:1::2" ; then
        echo "IPv6 filter not applied as part of ipv6_filtering in ebtables"
        false
    fi

    # Check IPv6 RA filter is present in ebtables.
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-i ${ctAHost} --ip6-proto ipv6-icmp --ip6-icmp-type router-advertisement -j DROP" ; then
        echo "IPv6 RA filter not applied as part of ipv6_filtering in ebtables"
        false
    fi
  else
    macDec=$(printf "%d" 0x"${macHex}")
    macHex=$(printf "0x%x" "${macDec}")
    ipv6Hex="0x20010db8000100000000000000000002"
    ipv6Dec="42540766411283801782723599580828532738"
    ipv6RoutesHex="0x20010db800020000"
    ipv6RoutesDec="2306139568115679232"
    ipv6RoutesExternalHex="0x20010db800030000"
    ipv6RoutesExternalDec="2306139568115744768"

    for table in "prert" "in"
    do
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether saddr != ${ctAMAC} drop"; then
        echo "MAC filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done

    for table in "in" "fwd"
    do
      rules=$(nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0")

      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" arp saddr ether != ${ctAMAC} drop"; then
        echo "MAC ARP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 @th,208,48 != (${macHex}|${macDec}) drop"; then
        echo "MAC NDP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 (@th,64,128 (${ipv6Hex}|${ipv6Dec})|icmpv6 taddr 2001:db8:1::2) accept"; then
        echo "IPv6 NDP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" ip6 saddr 2001:db8:1::2 accept"; then
        echo "IPv6 filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 (@th,64,64 (${ipv6RoutesHex}|${ipv6RoutesDec})|icmpv6 taddr 2001:db8:2::/64) accept"; then
        echo "IPv6 NDP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" ip6 saddr 2001:db8:2::/64 accept"; then
        echo "IPv6 filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 (@th,64,64 (${ipv6RoutesExternalHex}|${ipv6RoutesExternalDec})|icmpv6 taddr 2001:db8:3::/64) accept"; then
        echo "IPv6 NDP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" ip6 saddr 2001:db8:3::/64 accept"; then
        echo "IPv6 filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -F "iifname \"${ctAHost}\" icmpv6 type 134 drop"; then
        echo "IPv6 RA filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  lxc exec "${ctPrefix}A" -- ip link set dev eth0 address "${ctAMAC}" up

  # Check DHCPv6 allocation still works (if udhcpc6 is in busybox image).
  if lxc exec "${ctPrefix}A" -- busybox --list | grep udhcpc6 ; then
      lxc exec "${ctPrefix}A" -- udhcpc6 -f -i eth0 -n -q -t5 2>&1 | grep 'IPv6 obtained'
  fi

  sub_test "Check DHCPv6 and router solicitations to the host are only allowed from the instance link-local address"
  ctAPid="$(lxc query "/1.0/instances/${ctPrefix}A/state" | jq --exit-status '.pid')"
  _nic_bridged_filtering_frame_delivered "${ctAPid}" "" "${brName}" "${ctAMAC}" 33:33:00:01:00:02 dhcpv6 eui64 ff02::1:2
  _nic_bridged_filtering_frame_delivered "${ctAPid}" "" "${brName}" "${ctAMAC}" 33:33:00:00:00:02 rs eui64 ff02::2
  # Link-local address of another instance (MAC 00:16:3e:00:00:99).
  if _nic_bridged_filtering_frame_delivered "${ctAPid}" "" "${brName}" "${ctAMAC}" 33:33:00:01:00:02 dhcpv6 fe80::216:3eff:fe00:99 ff02::1:2; then
    echo "DHCPv6 from a spoofed link-local address reached the host"
    false
  fi

  if _nic_bridged_filtering_frame_delivered "${ctAPid}" "" "${brName}" "${ctAMAC}" 33:33:00:00:00:02 rs fe80::216:3eff:fe00:99 ff02::2; then
    echo "Router solicitation from a spoofed link-local address reached the host"
    false
  fi

  sub_test "Check neighbor advertisements are only allowed for the instance IPv6 addresses"
  ctBPid="$(lxc query "/1.0/instances/${ctPrefix}B/state" | jq --exit-status '.pid')"
  # Each case is checked on the way to the host (bridge) and to the other instance (forwarded to B).
  for listener in "::${brName}" "${ctBPid}::eth0"; do
    listenerPid="${listener%%::*}"
    listenIface="${listener##*::}"

    _nic_bridged_filtering_frame_delivered "${ctAPid}" "${listenerPid}" "${listenIface}" "${ctAMAC}" 33:33:00:00:00:01 na 2001:db8:1::2 ff02::1 2001:db8:1::2 "${ctAMAC}"

    # Target address of B from an allowed source address.
    if _nic_bridged_filtering_frame_delivered "${ctAPid}" "${listenerPid}" "${listenIface}" "${ctAMAC}" 33:33:00:00:00:01 na 2001:db8:1::2 ff02::1 2001:db8:1::3 "${ctAMAC}"; then
      echo "Neighbor advertisement for another instance address from an allowed source address was delivered (${listenIface})"
      false
    fi

    # Target address of B behind an extension header that puts an allowed target where it would be without it.
    if _nic_bridged_filtering_frame_delivered "${ctAPid}" "${listenerPid}" "${listenIface}" "${ctAMAC}" 33:33:00:00:00:01 na-dstopt eui64 ff02::1 2001:db8:1::3 "${ctAMAC}" 2001:db8:1::2; then
      echo "Neighbor advertisement for another instance address behind an extension header was delivered (${listenIface})"
      false
    fi

    # Spoofed TLLA MAC behind an extension header that puts the instance MAC where it would be without it.
    if _nic_bridged_filtering_frame_delivered "${ctAPid}" "${listenerPid}" "${listenIface}" "${ctAMAC}" 33:33:00:00:00:01 na-dstopt 2001:db8:1::2 ff02::1 2001:db8:1::2 00:16:3e:00:00:99 2001:db8:1::2; then
      echo "Neighbor advertisement with a spoofed MAC behind an extension header was delivered (${listenIface})"
      false
    fi
  done

  lxc exec "${ctPrefix}A" -- ip -6 a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip -6 a add 2001:db8:1::2/64 dev eth0
  wait_for_dad "${ctPrefix}A" eth0

  # Check basic connectivity with IPv6 filtering and real IPs configured.
  lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::1
  lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::3

  # Add a fake IP
  lxc exec "${ctPrefix}A" -- ip -6 a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip -6 a add 2001:db8:1::254/64 dev eth0
  wait_for_dad "${ctPrefix}A" eth0

  # Check that ping is no longer working (i.e its filtered after fake IP setup).
  if lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::1; then
      echo "IPv6 filter not working to host"
      false
  fi

  # Check that ping is no longer working (i.e its filtered after fake IP setup).
  if lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::3; then
      echo "IPv6 filter not working to other container"
      false
  fi

  # Add a fake IP within ipv6.routes range (2001:db8:2::/64)
  lxc exec "${ctPrefix}A" -- ip -6 a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip -6 a add 2001:db8:2::1/128 dev eth0
  lxc exec "${ctPrefix}A" -- ip -6 r add 2001:db8:1::/64 dev eth0
  lxc exec "${ctPrefix}B" -- ip -6 r add 2001:db8:2::/64 dev eth0
  wait_for_dad "${ctPrefix}A" eth0

  # Check that ping is still working (i.e the filter did not apply to the ipv6.routes subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::1; then
      echo "IPv6 filter is preventing traffic from from within ipv6.routes"
      false
  fi

  # Check that ping is still working (i.e the filter did not apply to the ipv6.routes subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::3; then
      echo "IPv6 filter is preventing traffic from within ipv6.routes"
      false
  fi

  # Add a fake IP within ipv6.routes.external range (2001:db8:0:0:2::/96)
  lxc exec "${ctPrefix}A" -- ip -6 a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip -6 a add 2001:db8:3::1/128 dev eth0
  lxc exec "${ctPrefix}B" -- ip -6 r add 2001:db8:3::/64 dev eth0
  wait_for_dad "${ctPrefix}A" eth0

  # Check that ping is still working (i.e the filter did not apply to the ipv6.routes.external subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::1; then
      echo "IPv6 filter is preventing traffic from within ipv6.routes.external"
      false
  fi

  # Check that ping is still working (i.e the filter did not apply to the ipv6.routes subnet).
  if ! lxc exec "${ctPrefix}A" -- ping -6 -nc2 -i0.1 -W1 2001:db8:1::3; then
      echo "IPv6 filter is preventing traffic from within ipv6.routes.external"
      false
  fi

  # Stop CT A and check filters are cleaned up.
  lxc stop -f "${ctPrefix}A"
  if [ "$firewallDriver" = "xtables" ]; then
    if ebtables --concurrent -L --Lmac2 --Lx | grep -F "${ctAHost}" ; then
        echo "IPv6 filter still applied as part of ipv6_filtering in ebtables"
        false
    fi
  else
    for table in "prert" "in" "fwd"; do
      if nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0"; then
        echo "IPv6 filter still applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Check volatile cleanup on stop.
  if [ "$(lxc config show "${ctPrefix}A" | grep -F volatile.eth0 | grep -vF volatile.eth0.hwaddr)" != "" ]; then
    echo "unexpected volatile key remains"
    false
  fi

  # Set static MAC so that SLAAC address is derived predictably and check it is applied to static config.
  lxc config device unset "${ctPrefix}A" eth0 ipv6.address
  lxc config device set "${ctPrefix}A" eth0 hwaddr 00:16:3e:92:f3:c1
  lxc config device set "${ctPrefix}A" eth0 security.ipv6_filtering false
  rm "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0"
  lxc config device set "${ctPrefix}A" eth0 security.ipv6_filtering true
  lxc start "${ctPrefix}A"
  if ! grep -F "[2001:db8:1:0:216:3eff:fe92:f3c1]" "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0" ; then
    echo "dnsmasq host config doesnt contain dynamically allocated static IPv6 config"
    false
  fi

  lxc stop -f "${ctPrefix}A"
  lxc config device set "${ctPrefix}A" eth0 security.ipv6_filtering false
  rm "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0"

  # Simulate SLAAC 2001:db8:1::216:3eff:fe92:f3c1 being used by another container, next free IP is 2001:db8:1::2
  kill "$(awk '/^pid/ {print $2}' "${LXD_DIR}"/networks/"${brName}"/dnsmasq.pid)"
  echo "$(date --date="1hour" +%s) 1875094469 2001:db8:1::216:3eff:fe92:f3c1 c1 00:02:00:00:ab:11:f8:5c:3d:73:db:b2:6a:06" > "${LXD_DIR}/networks/${brName}/dnsmasq.leases"
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true
  lxc config device set "${ctPrefix}A" eth0 security.ipv6_filtering true
  lxc start "${ctPrefix}A"
  if ! grep -F "[2001:db8:1::2]" "${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${ctPrefix}A.eth0" ; then
    echo "dnsmasq host config doesnt contain sequentially allocated static IPv6 config"
    false
  fi

  lxc delete -f "${ctPrefix}A"
  lxc delete -f "${ctPrefix}B"

  # Check filtering works when ipv4 and ipv6 addresses are set to none on the nic device and the parent network is managed.
  lxc init testimage "${ctPrefix}A" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}A" eth0 nic \
    name=eth0 \
    nictype=bridged \
    parent="${brName}" \
    security.ipv4_filtering=true \
    security.ipv6_filtering=true \
    ipv4.address=none \
    ipv6.address=none
  lxc start "${ctPrefix}A"
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)

  # When IPv{n} addresses are "none", every packet should be dropped.
  if [ "$firewallDriver" = "xtables" ]; then
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -p ARP -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -p ARP -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -p IPv4 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -p IPv4 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -p IPv6 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -p IPv6 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -i ${ctAHost} -j DROP"
  else
    for table in "in" "fwd"
    do
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type 0x0806 drop" # ARP
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type 0x0800 drop" # IPv4
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type 0x86dd drop" # IPv6
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type != { 0x0800, 0x0806, 0x86dd } drop"
    done
  fi

  lxc delete -f "${ctPrefix}A"

  sub_test "Check NIC filters are not shared with a same-named NIC in another project"
  # Device "p_c1.eth0" of instance "${ctPrefix}" in the default project used to get the same firewall label and
  # DHCP static allocation file as device "eth0" of instance "c1" in project "${ctPrefix}.p".
  victimProject="${ctPrefix}.p"
  lxc project create "${victimProject}" -c features.images=false -c features.profiles=false
  lxc init testimage c1 --project "${victimProject}" -p "${ctPrefix}"
  lxc config device add c1 eth0 nic --project "${victimProject}" name=eth0 nictype=bridged parent="${brName}" security.mac_filtering=true
  lxc start c1 --project "${victimProject}"
  victimHost=$(lxc config get c1 volatile.eth0.host_name --project "${victimProject}")
  victimMAC=$(lxc config get c1 volatile.eth0.hwaddr --project "${victimProject}")
  victimStaticFile="${LXD_DIR}/networks/${brName}/dnsmasq.hosts/${victimProject}_c1.eth0"
  [ -f "${victimStaticFile}" ]

  lxc init testimage "${ctPrefix}" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}" eth0 none
  lxc config device add "${ctPrefix}" p_c1.eth0 nic name=eth0 nictype=bridged parent="${brName}" security.mac_filtering=true
  lxc start "${ctPrefix}"
  lxc stop -f "${ctPrefix}"

  if [ "$firewallDriver" = "xtables" ]; then
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${victimMAC} -i ${victimHost} -j DROP"
  else
    for table in "prert" "in" "fwd"; do
      nft -nn list chain bridge lxd "${table}.${victimProject}_c1.eth0" | grep -F "iifname \"${victimHost}\""
    done
  fi

  lxc delete "${ctPrefix}"
  [ -f "${victimStaticFile}" ]

  lxc delete -f c1 --project "${victimProject}"
  lxc project delete "${victimProject}"

  # Check filtering works with non-DHCP statically defined IPs and a bridge with no IP address and DHCP disabled.
  lxc network set "${brName}" ipv4.dhcp false
  lxc network set "${brName}" ipv4.address none

  lxc network set "${brName}" ipv6.dhcp false
  lxc network set "${brName}" ipv6.address none

  lxc network set "${brName}" ipv6.dhcp.stateful false
  lxc init testimage "${ctPrefix}A" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}A" eth0 nic \
    nictype=nic \
    name=eth0 \
    nictype=bridged \
    parent="${brName}" \
    ipv4.address=192.0.2.2 \
    ipv6.address=2001:db8::2 \
    security.ipv4_filtering=true \
    security.ipv6_filtering=true
  lxc start "${ctPrefix}A"

  # Check MAC filter is present in ebtables.
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)
  ctAMAC=$(lxc config get "${ctPrefix}A" volatile.eth0.hwaddr)
  # shellcheck disable=SC2001
  macHex=$(echo "${ctAMAC}" |sed "s/://g")

  if [ "$firewallDriver" = "xtables" ]; then
    # Check MAC filter is present in ebtables.
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${ctAMAC} -i ${ctAHost} -j DROP" ; then
        echo "MAC filter not applied as part of ipv4_filtering in ebtables"
        false
    fi

    # Check MAC NDP filter is present in ip6tables.
    if ! ip6tables -S -w -t filter | grep -F "${macHex}" ; then
        echo "MAC NDP ip6tables filter not applied as part of ipv6_filtering in ip6tables"
        false
    fi

    # Check IPv4 filter is present in ebtables.
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F "192.0.2.2" ; then
        echo "IPv4 filter not applied as part of ipv4_filtering in ebtables"
        false
    fi

    # Check IPv6 filter is present in ebtables.
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F "2001:db8::2" ; then
        echo "IPv6 filter not applied as part of ipv6_filtering in ebtables"
        false
    fi

    # Check IPv6 filter is present in ip6tables.
    if ! ip6tables -S -w -t filter | grep -F "20010db8000000000000000000000002" ; then
        echo "IPv6 filter not applied as part of ipv6_filtering in ip6tables"
        false
    fi
  else
    # shellcheck disable=SC2001
    macHex=$(echo "${ctAMAC}" |sed "s/://g")
    macDec=$(printf "%d" 0x"${macHex}")
    macHex=$(printf "0x%x" "${macDec}")
    ipv6Hex="0x20010db8000000000000000000000002"
    ipv6Dec="42540766411282592856903984951653826562"

    for table in "prert" "in"
    do
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether saddr != ${ctAMAC} drop"; then
        echo "MAC filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done

    for table in "in" "fwd"
    do
      rules=$(nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0")

      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" arp saddr ether != ${ctAMAC} drop"; then
        echo "MAC ARP filter not applied as part of ipv4_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 @th,208,48 != (${macHex}|${macDec}) drop"; then
        echo "MAC NDP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 (@th,64,128 (${ipv6Hex}|${ipv6Dec})|icmpv6 taddr 2001:db8::2) accept"; then
        echo "IPv6 NDP filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" ip6 saddr 2001:db8::2 accept"; then
        echo "IPv6 filter not applied as part of ipv6_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Check that you cannot remove static IPs with filtering enabled and DHCP disabled.
  if lxc config device unset "${ctPrefix}A" eth0 ipv4.address ; then
    echo "Shouldn't be able to unset IPv4 address with ipv4_filtering enabled and DHCPv4 disabled"
  fi

  if lxc config device unset "${ctPrefix}A" eth0 ipv6.address ; then
    echo "Shouldn't be able to unset IPv6 address with ipv4_filtering enabled and DHCPv6 disabled"
  fi

  # Delete container and check filters are cleaned up.
  lxc delete -f "${ctPrefix}A"
  if [ "$firewallDriver" = "xtables" ]; then
    if ebtables --concurrent -L --Lmac2 --Lx | grep -F "${ctAHost}" ; then
        echo "ebtables filter still applied after delete"
        false
    fi
  else
    for table in "prert" "in" "fwd"; do
      if nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0"; then
        echo "nftables filter still applied after delete (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Test MAC filtering on unmanaged bridge.
  ip link add "${brName}2" type bridge
  ip a add 192.0.2.1/24 dev "${brName}2"
  ip a add 2001:db8::1/64 dev "${brName}2"
  ip link set "${brName}2" up

  lxc init testimage "${ctPrefix}A" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}A" eth0 nic \
    nictype=nic \
    name=eth0 \
    nictype=bridged \
    parent="${brName}2" \
    security.mac_filtering=true
  lxc start "${ctPrefix}A"

  # Check MAC filter is present in firewall.
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)
  ctAMAC=$(lxc config get "${ctPrefix}A" volatile.eth0.hwaddr)

  if [ "$firewallDriver" = "xtables" ]; then
    if ! ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-s ! ${ctAMAC} -i ${ctAHost} -j DROP" ; then
        echo "MAC ebtables filter not applied as part of mac_filtering in ebtables"
        false
    fi
  else
    # shellcheck disable=SC2001
    macHex=$(echo "${ctAMAC}" |sed "s/://g")
    macDec=$(printf "%d" 0x"${macHex}")
    macHex=$(printf "0x%x" "${macDec}")

    for table in "prert" "in"
    do
      if ! nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether saddr != ${ctAMAC} drop"; then
        echo "MAC filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done

    for table in "in" "fwd"
    do
      rules=$(nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0")

      if ! echo "${rules}" | grep "iifname \"${ctAHost}\" arp saddr ether != ${ctAMAC} drop"; then
        echo "MAC ARP filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi

      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" icmpv6 type 136 @th,208,48 != (${macHex}|${macDec}) drop"; then
        echo "MAC NDP filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
      # DHCP chaddr anti-spoof: an instance must not release or alter another instance's lease or
      # DNS name by forging the BOOTP chaddr (GHSA-ch2g-rpx5-6fhp).
      if ! echo "${rules}" | grep -P "iifname \"${ctAHost}\" ether type 0x0800 udp dport 67 @th,288,48 != (${macHex}|${macDec}) drop"; then
        echo "MAC DHCP chaddr filter not applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Stop container and check filters are cleaned up.
  lxc stop -f "${ctPrefix}A"
  if [ "$firewallDriver" = "xtables" ]; then
    if ebtables --concurrent -L --Lmac2 --Lx | grep -F "${ctAHost}" ; then
        echo "MAC filter still applied as part of mac_filtering in ebtables"
        false
    fi
  else
    for table in "prert" "in" "fwd"; do
      if nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0"; then
        echo "MAC filter still applied as part of mac_filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # Check manual IPs cannot be specified on an unmanaged bridged without using IP filtering.
  ! lxc config device set "${ctPrefix}A" eth0 ipv4.address=192.0.2.2 || false
  ! lxc config device set "${ctPrefix}A" eth0 ipv6.address=2001:db8::2 || false

  # Check IP filtering cannot be enabled without manual IP assigned in LXD config.
  ! lxc config device set "${ctPrefix}A" eth0 security.ipv4_filtering=true || false
  lxc config device set "${ctPrefix}A" eth0 ipv4.address=192.0.2.2 security.ipv4_filtering=true
  ! lxc config device set "${ctPrefix}A" eth0 security.ipv6_filtering=true || false
    lxc config device set "${ctPrefix}A" eth0 ipv6.address=2001:db8::2 security.ipv6_filtering=true

  lxc start "${ctPrefix}A"
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.2/24 dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 2001:db8::2/64 dev eth0

  wait_for_dad "${ctPrefix}A" eth0

  # Check basic connectivity without any filtering.
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1
  lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 2001:db8::1

  # Check fraudulent IPs are blocked.
  lxc exec "${ctPrefix}A" -- ip a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.3/24 dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 2001:db8::3/64 dev eth0

  ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1 || false
  ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 2001:db8::1 || false

  # Check IP filtering can be enabled with IP assigned as none in LXD config.
  lxc config device set "${ctPrefix}A" eth0 ipv4.address=none security.ipv4_filtering=true
  lxc config device set "${ctPrefix}A" eth0 ipv6.address=none security.ipv6_filtering=true
  lxc exec "${ctPrefix}A" -- ip a flush dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 192.0.2.2/24 dev eth0
  lxc exec "${ctPrefix}A" -- ip a add 2001:db8::2/64 dev eth0
  ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 192.0.2.1 || false
  ! lxc exec "${ctPrefix}A" -- ping -nc2 -i0.1 -W1 2001:db8::1 || false

  lxc delete -f "${ctPrefix}A"
  ip link delete "${brName}2"

  # Check filtering works with no IP addresses (total protocol blocking).
  lxc network set "${brName}" ipv4.dhcp false
  lxc network set "${brName}" ipv4.address none
  lxc network set "${brName}" ipv6.dhcp false
  lxc network set "${brName}" ipv6.address none
  lxc network set "${brName}" ipv6.dhcp.stateful false

  lxc init testimage "${ctPrefix}A" -p "${ctPrefix}"
  lxc config device add "${ctPrefix}A" eth0 nic \
    nictype=nic \
    name=eth0 \
    nictype=bridged \
    parent="${brName}" \
    security.ipv4_filtering=true \
    security.ipv6_filtering=true
  lxc start "${ctPrefix}A"
  ctAHost=$(lxc config get "${ctPrefix}A" volatile.eth0.host_name)

  if [ "$firewallDriver" = "xtables" ]; then
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -p ARP -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -p ARP -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -p IPv4 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -p IPv4 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A INPUT -p IPv6 -i ${ctAHost} -j DROP"
    ebtables --concurrent -L --Lmac2 --Lx | grep -F -- "-A FORWARD -p IPv6 -i ${ctAHost} -j DROP"
  else
    for table in "in" "fwd"
    do
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type 0x0806 drop" # ARP
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type 0x0800 drop" # IPv4
      nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0" | grep -F "iifname \"${ctAHost}\" ether type 0x86dd drop" # IPv6
    done
  fi

  # Delete container and check filters are cleaned up.
  lxc delete -f "${ctPrefix}A"
  if [ "$firewallDriver" = "xtables" ]; then
    if ebtables --concurrent -L --Lmac2 --Lx | grep -F "${ctAHost}" ; then
        echo "Filters still applied as part of IP filter in ebtables"
        false
    fi
  else
    for table in "prert" "in" "fwd"; do
      if nft -nn list chain bridge lxd "${table}.${ctPrefix}A.eth0"; then
        echo "Filters still applied as part of IP filtering in nftables (${table}.${ctPrefix}A.eth0)"
        false
      fi
    done
  fi

  # IP filtering relies on bridge netfilter hooks, so it must be refused on Open vSwitch bridges.
  # MAC filtering only enforces the source MAC there, which requires nftables.
  if command -v ovs-vsctl >/dev/null && ovs-vsctl show >/dev/null 2>&1; then
    sub_test "Filtering on Open vSwitch bridges"
    ovs-vsctl add-br ovs-filt0
    lxc init testimage "${ctPrefix}-ovs" --no-profiles -s "$(lxc profile device get default root pool)"
    lxc config device add "${ctPrefix}-ovs" eth0 nic nictype=bridged parent=ovs-filt0 security.ipv4_filtering=true ipv4.address=192.0.2.10
    ! lxc start "${ctPrefix}-ovs" || false
    lxc config device set "${ctPrefix}-ovs" eth0 security.ipv4_filtering= ipv4.address=
    lxc config device set "${ctPrefix}-ovs" eth0 security.ipv6_filtering=true ipv6.address=2001:db8::10
    ! lxc start "${ctPrefix}-ovs" || false
    lxc config device set "${ctPrefix}-ovs" eth0 security.ipv6_filtering= ipv6.address=
    lxc config device set "${ctPrefix}-ovs" eth0 security.mac_filtering=true
    if [ "$firewallDriver" = "nftables" ]; then
      lxc start "${ctPrefix}-ovs"
      nft list chain netdev lxd "ingress.${ctPrefix}-ovs.eth0"
      # A refused update must not remove the MAC filter already in place.
      ! lxc config device set "${ctPrefix}-ovs" eth0 security.ipv4_filtering=true ipv4.address=192.0.2.10 || false
      nft list chain netdev lxd "ingress.${ctPrefix}-ovs.eth0"
    else
      ! lxc start "${ctPrefix}-ovs" || false
    fi
    lxc delete -f "${ctPrefix}-ovs"
    ovs-vsctl del-br ovs-filt0
  else
    echo "==> SKIP: Open vSwitch not available, skipping OVS bridge filtering check"
  fi

  # Cleanup.
  lxc profile delete "${ctPrefix}"
  lxc network delete "${brName}"

  # Check we haven't left any NICS lying around.
  endNicCount=$(find /sys/class/net | wc -l)
  if [ "$startNicCount" != "$endNicCount" ]; then
    echo "leftover NICS detected"
    false
  fi

  # Cleanup
  modprobe -r br_netfilter || true
}
