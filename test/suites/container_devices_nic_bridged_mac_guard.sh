_mac_guard_instance_pid() {
  # shellcheck disable=SC2039,SC3043
  local instance
  instance="$1"

  lxc info "${instance}" | awk '/^[Pp][Ii][Dd]:/ && !pid {pid=$2} END {print pid}'
}

_mac_guard_fdb_has() {
  # shellcheck disable=SC2039,SC3043
  local bridgeName port mac
  bridgeName="$1"
  port="$2"
  mac="$3"

  bridge -j fdb show br "${bridgeName}" | jq --exit-status --arg port "${port}" --arg mac "${mac}" \
    'any(.[]; .ifname == $port and .mac == $mac)' >/dev/null
}

_mac_guard_udp_listen() {
  # shellcheck disable=SC2039,SC3043
  local pid bindIP port readyFile outFile
  pid="$1"
  bindIP="$2"
  port="$3"
  readyFile="$4"
  outFile="$5"

  nsenter -t "${pid}" -n python3 - "${bindIP}" "${port}" "${readyFile}" "${outFile}" <<'EOF'
import pathlib
import socket
import sys

bind_ip, port, ready_file, out_file = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
sock.settimeout(3.0)
sock.bind((bind_ip, port))
pathlib.Path(ready_file).write_text("ready", encoding="utf-8")
try:
    data, _ = sock.recvfrom(1024)
    pathlib.Path(out_file).write_bytes(data)
except socket.timeout:
    pass
finally:
    sock.close()
EOF
}

_mac_guard_assert_spoof_blocked() {
  # shellcheck disable=SC2039,SC3043
  local bridgeName bridgeMac victim victimHost victimMac victimPid attacker attackerHost attackerMac attackerPid workDir tag port payload victimListenPid attackerListenPid
  bridgeName="$1"
  bridgeMac="$2"
  victim="$3"
  victimHost="$4"
  victimMac="$5"
  victimPid="$6"
  attacker="$7"
  attackerHost="$8"
  attackerMac="$9"
  attackerPid="${10}"
  workDir="${11}"
  tag="${12}"
  port="19691"
  payload="victim-secret-${tag}-$$"

  # Refresh bridge FDB and host ARP entry for the victim before the spoof attempt.
  lxc exec -T -n "${victim}" -- ping -4 -nc1 -W1 192.0.2.1 >/dev/null
  if ! _mac_guard_fdb_has "${bridgeName}" "${victimHost}" "${victimMac}"; then
    echo "ERROR: Bridge FDB does not map victim MAC ${victimMac} to ${victimHost} before spoof (${tag})" >&2
    return 1
  fi

  # Configure attacker with victim's MAC and also bind victim's IP locally so it can
  # receive hijacked inbound UDP packets if the bridge FDB is poisoned.
  lxc exec -T -n "${attacker}" -- ip link set dev eth0 address "${victimMac}" up
  lxc exec -T -n "${attacker}" -- ip address replace 192.0.2.3/24 dev eth0
  lxc exec -T -n "${attacker}" -- ip address replace 192.0.2.2/24 dev eth0

  # Attempt both ARP broadcast and unicast IPv4 frames carrying the spoofed source MAC.
  lxc exec -T -n "${attacker}" -- ip neigh flush dev eth0 >/dev/null 2>&1
  if lxc exec -T -n "${attacker}" -- ping -4 -nc1 -W1 192.0.2.1 >/dev/null; then
    echo "ERROR: Spoofed MAC ARP/ICMP traffic from attacker unexpectedly succeeded (${tag})" >&2
    return 1
  fi

  lxc exec -T -n "${attacker}" -- arp -i eth0 -s 192.0.2.1 "${bridgeMac}"
  if lxc exec -T -n "${attacker}" -- ping -4 -nc1 -W1 192.0.2.1 >/dev/null; then
    echo "ERROR: Spoofed MAC unicast traffic from attacker unexpectedly succeeded (${tag})" >&2
    return 1
  fi
  lxc exec -T -n "${attacker}" -- arp -i eth0 -d 192.0.2.1 >/dev/null 2>&1 || true

  # Send a spoofed LLDP frame, which the bridge learns from without traversing bridge prerouting.
  # Only the nftables driver blocks these.
  if lxc query /1.0 | jq --exit-status '.environment.firewall == "nftables"' >/dev/null; then
    nsenter -t "${attackerPid}" -n python3 -c 'import socket, sys; s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW); s.bind(("eth0", 0)); s.send(bytes.fromhex("0180c200000e" + sys.argv[1].replace(":", "") + "88cc").ljust(60, b"\0"))' "${victimMac}"
  fi

  # Check end-to-end inbound traffic delivery before victim transmits anything that
  # would reclaim a poisoned FDB entry.
  rm -f "${workDir}/victim.ready" "${workDir}/victim.out" "${workDir}/attacker.ready" "${workDir}/attacker.out"
  _mac_guard_udp_listen "${victimPid}" "192.0.2.2" "${port}" "${workDir}/victim.ready" "${workDir}/victim.out" &
  victimListenPid=$!
  _mac_guard_udp_listen "${attackerPid}" "192.0.2.2" "${port}" "${workDir}/attacker.ready" "${workDir}/attacker.out" &
  attackerListenPid=$!

  for _ in $(seq 1 50); do
    if [ -f "${workDir}/victim.ready" ] && [ -f "${workDir}/attacker.ready" ]; then
      break
    fi
    sleep 0.05
  done

  if [ ! -f "${workDir}/victim.ready" ] || [ ! -f "${workDir}/attacker.ready" ]; then
    kill "${victimListenPid}" "${attackerListenPid}" 2>/dev/null || true
    wait "${victimListenPid}" "${attackerListenPid}" 2>/dev/null || true
    echo "ERROR: Timed out waiting for UDP listeners (${tag})" >&2
    return 1
  fi

  python3 - "192.0.2.1" "192.0.2.2" "${port}" "${payload}" <<'EOF'
import socket
import sys

src_ip, dst_ip, port, payload = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4]
sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
try:
    sock.bind((src_ip, 0))
    sock.sendto(payload.encode("utf-8"), (dst_ip, port))
finally:
    sock.close()
EOF

  wait "${victimListenPid}" "${attackerListenPid}"

  if [ -s "${workDir}/attacker.out" ]; then
    echo "ERROR: Attacker intercepted inbound UDP traffic addressed to victim (${tag}): $(cat "${workDir}/attacker.out")" >&2
    return 1
  fi

  if [ ! -f "${workDir}/victim.out" ] || [ "$(cat "${workDir}/victim.out")" != "${payload}" ]; then
    echo "ERROR: Victim did not receive inbound UDP traffic after spoof attempt (${tag})" >&2
    return 1
  fi

  # Verify the bridge FDB entry for the victim MAC was not moved to the attacker's port.
  if _mac_guard_fdb_has "${bridgeName}" "${attackerHost}" "${victimMac}"; then
    echo "ERROR: Bridge FDB learned spoofed victim MAC ${victimMac} on attacker port ${attackerHost} (${tag})" >&2
    return 1
  fi

  if ! _mac_guard_fdb_has "${bridgeName}" "${victimHost}" "${victimMac}"; then
    echo "ERROR: Bridge FDB lost victim MAC ${victimMac} on victim port ${victimHost} (${tag})" >&2
    return 1
  fi

  # Verify host-to-victim ICMP traffic is still delivered to the victim.
  if ! ping -4 -nc2 -i0.1 -W1 192.0.2.2 >/dev/null; then
    echo "ERROR: Host ping to victim failed after attacker MAC spoof attempt (${tag})" >&2
    return 1
  fi

  # Restore attacker's assigned MAC and IP and verify normal traffic still works.
  lxc exec -T -n "${attacker}" -- ip link set dev eth0 address "${attackerMac}" up
  lxc exec -T -n "${attacker}" -- ip address del 192.0.2.2/24 dev eth0
  lxc exec -T -n "${attacker}" -- ip address replace 192.0.2.3/24 dev eth0
  lxc exec -T -n "${attacker}" -- ip neigh flush dev eth0 >/dev/null 2>&1
  lxc exec -T -n "${attacker}" -- ping -4 -nc2 -i0.1 -W1 192.0.2.1 >/dev/null
  if ! _mac_guard_fdb_has "${bridgeName}" "${attackerHost}" "${attackerMac}"; then
    echo "ERROR: Bridge FDB did not learn attacker's assigned MAC ${attackerMac} on ${attackerHost} (${tag})" >&2
    return 1
  fi
}

test_container_devices_nic_bridged_mac_guard() {
  # shellcheck disable=SC2039,SC3043
  local bridgeName victim attacker customMac workDir bridgeMac victimHost victimMac victimPid attackerHost attackerMac attackerPid
  bridgeName="lxdbmac$$"
  victim="mac-victim-$$"
  attacker="mac-attacker-$$"
  customMac="02:00:00:00:00:99"
  workDir="${TEST_DIR}/mac-guard-$$"

  ensure_import_testimage
  mkdir -p "${workDir}"

  lxc network create "${bridgeName}" bridge.driver=native ipv4.address=192.0.2.1/24 ipv6.address=none
  bridgeMac=$(cat "/sys/class/net/${bridgeName}/address")

  lxc init testimage "${victim}"
  lxc config device add "${victim}" eth0 nic name=eth0 network="${bridgeName}"

  lxc init testimage "${attacker}"
  lxc config device add "${attacker}" eth0 nic name=eth0 network="${bridgeName}" security.mac_filtering=true

  lxc start "${victim}" "${attacker}"

  victimHost=$(lxc config get "${victim}" volatile.eth0.host_name)
  victimMac=$(lxc config get "${victim}" volatile.eth0.hwaddr)
  victimPid=$(_mac_guard_instance_pid "${victim}")

  attackerHost=$(lxc config get "${attacker}" volatile.eth0.host_name)
  attackerMac=$(lxc config get "${attacker}" volatile.eth0.hwaddr)
  attackerPid=$(_mac_guard_instance_pid "${attacker}")

  # Disable IPv6 inside both containers so unsolicited RS/MLD packets from the victim
  # cannot race and reclaim a poisoned FDB entry on vulnerable LXD versions.
  lxc exec -T -n "${victim}" -- sysctl -w net.ipv6.conf.eth0.disable_ipv6=1 >/dev/null
  lxc exec -T -n "${attacker}" -- sysctl -w net.ipv6.conf.eth0.disable_ipv6=1 >/dev/null

  lxc exec -T -n "${victim}" -- ip address replace 192.0.2.2/24 dev eth0
  lxc exec -T -n "${attacker}" -- ip address replace 192.0.2.3/24 dev eth0

  echo "==> Allow ordinary traffic and bridge learning for assigned MACs"
  lxc exec -T -n "${victim}" -- ping -4 -nc2 -i0.1 -W1 192.0.2.1 >/dev/null
  lxc exec -T -n "${attacker}" -- ping -4 -nc2 -i0.1 -W1 192.0.2.1 >/dev/null
  _mac_guard_fdb_has "${bridgeName}" "${victimHost}" "${victimMac}"
  _mac_guard_fdb_has "${bridgeName}" "${attackerHost}" "${attackerMac}"

  echo "==> Block bridge FDB poisoning and inbound traffic hijacking with security.mac_filtering at startup"
  _mac_guard_assert_spoof_blocked \
    "${bridgeName}" "${bridgeMac}" \
    "${victim}" "${victimHost}" "${victimMac}" "${victimPid}" \
    "${attacker}" "${attackerHost}" "${attackerMac}" "${attackerPid}" \
    "${workDir}" "startup"

  echo "==> Keep MAC spoof protection intact across limits.egress updates"
  lxc config device set "${attacker}" eth0 limits.egress=2Mbit
  lxc config device set "${attacker}" eth0 limits.egress=4Mbit
  _mac_guard_assert_spoof_blocked \
    "${bridgeName}" "${bridgeMac}" \
    "${victim}" "${victimHost}" "${victimMac}" "${victimPid}" \
    "${attacker}" "${attackerHost}" "${attackerMac}" "${attackerPid}" \
    "${workDir}" "egress-set"

  lxc config device unset "${attacker}" eth0 limits.egress
  _mac_guard_assert_spoof_blocked \
    "${bridgeName}" "${bridgeMac}" \
    "${victim}" "${victimHost}" "${victimMac}" "${victimPid}" \
    "${attacker}" "${attackerHost}" "${attackerMac}" "${attackerPid}" \
    "${workDir}" "egress-unset"

  echo "==> Disable MAC filtering on a running NIC and re-enable via security.ipv4_filtering"
  lxc config device set "${attacker}" eth0 security.mac_filtering=false
  lxc exec -T -n "${attacker}" -- ip link set dev eth0 address "${customMac}" up
  lxc exec -T -n "${attacker}" -- ip neigh flush dev eth0 >/dev/null 2>&1
  lxc exec -T -n "${attacker}" -- ping -4 -nc2 -i0.1 -W1 192.0.2.1 >/dev/null
  _mac_guard_fdb_has "${bridgeName}" "${attackerHost}" "${customMac}"

  lxc exec -T -n "${attacker}" -- ip link set dev eth0 address "${attackerMac}" up
  lxc exec -T -n "${attacker}" -- ip neigh flush dev eth0 >/dev/null 2>&1
  lxc config device set "${attacker}" eth0 ipv4.address=192.0.2.3 security.ipv4_filtering=true
  _mac_guard_assert_spoof_blocked \
    "${bridgeName}" "${bridgeMac}" \
    "${victim}" "${victimHost}" "${victimMac}" "${victimPid}" \
    "${attacker}" "${attackerHost}" "${attackerMac}" "${attackerPid}" \
    "${workDir}" "ipv4-filtering"

  lxc stop -f "${victim}" "${attacker}"
  [ ! -e "/sys/class/net/${victimHost}" ]
  [ ! -e "/sys/class/net/${attackerHost}" ]
  lxc delete "${victim}" "${attacker}"
  lxc network delete "${bridgeName}"
  rm -rf "${workDir}"
}
