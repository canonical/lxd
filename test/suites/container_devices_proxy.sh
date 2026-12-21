# Wait for an IPv4 TCP or UDP listener to bind inside a container's network namespace.
# Reads /proc/<pid>/net/{tcp,udp} passively so single-shot socat TCP listeners are not consumed.
wait_container_port() {
  local pid="${1}"
  local proto="${2}"
  local port="${3}"
  local hex_port state

  hex_port="$(printf '%04X' "${port}")"
  if [ "${proto}" = "tcp" ]; then
    state="0A" # TCP_LISTEN
  else
    state="07" # TCP_CLOSE (unconnected bound UDP socket)
  fi

  for _ in $(seq 100); do
    if awk -v port=":${hex_port}" -v state="${state}" 'NR>1 && substr($2, length($2)-4) == port && $3 ~ /:0000$/ && $4 == state { found=1; exit } END { exit !found }' "/proc/${pid}/net/${proto}"; then
      return 0
    fi
    sleep 0.05
  done

  echo "Timed out waiting for ${proto} port ${port} in container pid ${pid}"
  return 1
}

# Wait for a stream Unix socket listener to enter LISTEN state inside a container's network namespace.
wait_container_unix_sock() {
  local pid="${1}"
  local sock="${2}"

  for _ in $(seq 100); do
    if awk -v sock="${sock}" 'NR>1 && $4 == "00010000" && $5 == "0001" && $6 == "01" && $8 == sock { found=1; exit } END { exit !found }' "/proc/${pid}/net/unix"; then
      return 0
    fi
    sleep 0.05
  done

  echo "Timed out waiting for unix socket ${sock} in container pid ${pid}"
  return 1
}

test_container_devices_proxy() {
  ensure_import_testimage

  HOST_TCP_PORT="$(local_tcp_port)"
  HOST_TCP_PORT2="$(local_tcp_port)"
  HOST_TCP_PORT3="$(local_tcp_port)"

  container_devices_proxy_validation
  container_devices_proxy_tcp
  container_devices_proxy_tcp_proxy_protocol
  container_devices_proxy_tcp_unix
  container_devices_proxy_tcp_udp
  container_devices_proxy_udp
  container_devices_proxy_unix
  container_devices_proxy_unix_udp
  container_devices_proxy_unix_tcp
  container_devices_proxy_with_overlapping_forward_net
  container_devices_proxy_stop_during_start
  container_devices_proxy_listen_error

  unset HOST_TCP_PORT HOST_TCP_PORT2 HOST_TCP_PORT3
}

container_devices_proxy_validation() {
  echo "====> Testing proxy validation"

  # Setup
  lxc launch testimage proxyTester

  # Check that connecting to a DNS name is not allowed (security risk).
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:localhost:4321 bind=host ; then
    echo "Proxy device shouldn't allow connect hostnames, only IPs"
    false
  fi

  # Check using wildcard addresses isn't allowed in NAT mode.
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:0.0.0.0:$HOST_TCP_PORT" connect=tcp:0.0.0.0:4321 nat=true ; then
    echo "Proxy device shouldn't allow wildcard IPv4 listen addresses in NAT mode"
    false
  fi
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:[::]:$HOST_TCP_PORT" connect=tcp:0.0.0.0:4321 nat=true ; then
    echo "Proxy device shouldn't allow wildcard IPv6 listen addresses in NAT mode"
    false
  fi

  # Check using mixing IP versions in listen/connect addresses isn't allowed in NAT mode.
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" "connect=tcp:[::]:4321" nat=true ; then
    echo "Proxy device shouldn't allow mixing IP address versions in NAT mode"
    false
  fi
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:[::1]:$HOST_TCP_PORT" connect=tcp:0.0.0.0:4321 nat=true ; then
    echo "Proxy device shouldn't allow mixing IP address versions in NAT mode"
    false
  fi

  # Check user proxy_protocol isn't allowed in NAT mode.
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:[::1]:$HOST_TCP_PORT" "connect=tcp:[::]:4321" nat=true proxy_protocol=true ; then
    echo "Proxy device shouldn't allow proxy_protocol in NAT mode"
    false
  fi

  # Check that old invalid config doesn't prevent device being stopped and removed cleanly.
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:127.0.0.1:4321 bind=host
  lxd sql global "UPDATE instances_devices_config SET value='tcp:localhost:4321' WHERE value='tcp:127.0.0.1:4321';"
  lxc config device remove proxyTester proxyDev

  # Add the device again with the same listen param so if the old process hasn't been stopped it will fail to start.
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:127.0.0.1:4321 bind=host
  lxc config device remove proxyTester proxyDev

  # Check that the device name can't make the device use paths outside of its own.
  echo canary > "${LXD_DIR}/devices/escaped"
  echo canary > "${LXD_DIR}/logs/escaped.log"
  lxc config device add proxyTester "x/../../escaped" proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:127.0.0.1:4321 bind=host
  local devID
  devID="$(printf '%s' "x/../../escaped" | sha256sum | cut -d' ' -f1)"
  [ -s "${LXD_DIR}/devices/proxyTester/proxy.${devID}" ]
  [ -s "${LXD_DIR}/logs/proxyTester/proxy.${devID}.log" ]
  [ ! -e "${LXD_DIR}/security/apparmor/escaped_proxyTester" ]
  lxc config device remove proxyTester "x/../../escaped"
  [ "$(< "${LXD_DIR}/devices/escaped")" = "canary" ]
  [ "$(< "${LXD_DIR}/logs/escaped.log")" = "canary" ]
  rm "${LXD_DIR}/devices/escaped" "${LXD_DIR}/logs/escaped.log"

  # Check that the forkproxy process is gone so the same listen address can be used again.
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:127.0.0.1:4321 bind=host

  lxc delete -f proxyTester
}

container_devices_proxy_tcp_proxy_protocol() {
  echo "====> Testing tcp proxying with proxy_protocol"

  MESSAGE="Proxy device test string: proxy_protocol"
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Any boolean value accepted by the validator must enable the PROXY header.
  for value in true yes 1 on; do
    nsenter -n -U -t "${PID}" -- socat tcp4-listen:4321 exec:/bin/cat &
    NSENTER_PID=$!
    wait_container_port "${PID}" tcp 4321
    lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:127.0.0.1:4321 bind=host proxy_protocol="${value}"

    ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
    kill "${NSENTER_PID}" 2>/dev/null || true
    wait "${NSENTER_PID}" 2>/dev/null || true
    lxc config device remove proxyTester proxyDev

    if [[ "${ECHO%%$'\n'*}" != "PROXY TCP4 "* ]]; then
      echo "Proxy device did not send the PROXY header with proxy_protocol=${value}"
      false
    fi
  done

  lxc delete -f proxyTester
}

container_devices_proxy_tcp() {
  echo "====> Testing tcp proxying"

  # Setup
  MESSAGE="Proxy device test string: tcp"
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" tcp 4321
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=tcp:127.0.0.1:4321 bind=host

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" tcp 4321

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  # Change the port
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:1337 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" tcp 1337
  lxc config device set proxyTester proxyDev connect tcp:127.0.0.1:1337

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  # Initial test: Setting up multiple TCP port proxies
  lxc config device remove proxyTester proxyDev

  # Set up three socat listeners in the container
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4322 exec:/bin/cat &
  NSENTER_PID1=$!
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4323 exec:/bin/cat &
  NSENTER_PID2=$!
  wait_container_port "${PID}" tcp 4321
  wait_container_port "${PID}" tcp 4322
  wait_container_port "${PID}" tcp 4323

  # Create a proxy device that maps three host ports to three container ports
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT,$HOST_TCP_PORT2,$HOST_TCP_PORT3" connect=tcp:127.0.0.1:4321-4323 bind=host

  echo "Testing standard TCP connection through proxy"
  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true
  echo "Testing standard TCP connection through proxy with different port"
  ECHO1=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT2}",shut-down)
  kill "${NSENTER_PID1}" 2>/dev/null || true
  wait "${NSENTER_PID1}" 2>/dev/null || true
  echo "Testing half-closed TCP connection through proxy"
  ECHO2=$( echo "${MESSAGE}" | nc -N 127.0.0.1 "${HOST_TCP_PORT3}") # the -N flag to netcat closes the socket after EOF on input
  kill "${NSENTER_PID2}" 2>/dev/null || true
  wait "${NSENTER_PID2}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  if [ "${ECHO1}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  if [ "${ECHO2}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  # Cleanup
  lxc delete -f proxyTester

  # Try NAT
  lxc init testimage nattest

  lxc network create lxdt$$ dns.domain=test dns.mode=managed ipv6.dhcp.stateful=true ipv4.address=192.0.2.1/24 ipv6.address=2001:db8::1/64
  lxc network attach lxdt$$ nattest eth0
  v4_addr="192.0.2.10"
  v6_addr="2001:db8::100"
  lxc config device set nattest eth0 ipv4.address="${v4_addr}" ipv6.address="${v6_addr}"

  firewallDriver=$(lxc info | awk -F ":" '/firewall:/{gsub(/ /, "", $0); print $2}')

  lxc start nattest
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  lxc config device add nattest validNAT proxy listen="tcp:127.0.0.1:1234" connect="tcp:${v4_addr}:1234" bind=host
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  # enable NAT
  lxc config device set nattest validNAT nat true
  if [ "$firewallDriver" = "xtables" ]; then
    iptables -w -t nat -S | grep -F -- "-A PREROUTING -d 127.0.0.1/32 -p tcp -m tcp --dport 1234 -m comment --comment \"generated for LXD container nattest (validNAT)\" -j DNAT --to-destination ${v4_addr}:1234"
    iptables -w -t nat -S | grep -F -- "-A OUTPUT -d 127.0.0.1/32 -p tcp -m tcp --dport 1234 -m comment --comment \"generated for LXD container nattest (validNAT)\" -j DNAT --to-destination ${v4_addr}:1234"
    iptables -w -t nat -S | grep -F -- "-A POSTROUTING -s ${v4_addr}/32 -d ${v4_addr}/32 -p tcp -m tcp --dport 1234 -m comment --comment \"generated for LXD container nattest (validNAT)\" -j MASQUERADE"
  else
    [ "$(nft -nn list chain inet lxd prert.nattest.validNAT | grep -cF "ip daddr 127.0.0.1 tcp dport 1234 dnat ip to ${v4_addr}:1234")" = "1" ]
    [ "$(nft -nn list chain inet lxd out.nattest.validNAT | grep -cF "ip daddr 127.0.0.1 tcp dport 1234 dnat ip to ${v4_addr}:1234")" = "1" ]
  fi

  lxc config device remove nattest validNAT
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  lxc config device add nattest validNAT proxy listen="tcp:127.0.0.1:1234-1235" connect="tcp:${v4_addr}:1234" bind=host nat=true
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "3" ]
  else
    [ "$(nft -nn list chain inet lxd prert.nattest.validNAT | grep -cF "ip daddr 127.0.0.1 tcp dport 1234-1235 dnat ip to ${v4_addr}:1234")" = "1" ]
    [ "$(nft -nn list chain inet lxd out.nattest.validNAT | grep -cF "ip daddr 127.0.0.1 tcp dport 1234-1235 dnat ip to ${v4_addr}:1234")" = "1" ]
  fi

  lxc config device remove nattest validNAT
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  lxc config device add nattest validNAT proxy listen="tcp:127.0.0.1:1234-1235" connect="tcp:${v4_addr}:1234-1235" bind=host nat=true
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "3" ]
  else
    [ "$(nft -nn list chain inet lxd prert.nattest.validNAT | grep -cF "ip daddr 127.0.0.1 tcp dport 1234-1235 dnat ip to ${v4_addr}")" = "1" ]
    [ "$(nft -nn list chain inet lxd out.nattest.validNAT | grep -cF "ip daddr 127.0.0.1 tcp dport 1234-1235 dnat ip to ${v4_addr}")" = "1" ]
  fi

  lxc config device remove nattest validNAT
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  # IPv6 test
  lxc config device add nattest validNAT proxy listen="tcp:[::1]:1234" connect="tcp:[::]:1234" bind=host nat=true
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(ip6tables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "3" ]
  else
    [ "$(nft -nn list chain inet lxd prert.nattest.validNAT | grep -cF "ip6 daddr ::1 tcp dport 1234 dnat ip6 to [${v6_addr}]:1234")" = "1" ]
    [ "$(nft -nn list chain inet lxd out.nattest.validNAT | grep -cF "ip6 daddr ::1 tcp dport 1234 dnat ip6 to [${v6_addr}]:1234")" = "1" ]
  fi

  lxc config device unset nattest validNAT nat
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(ip6tables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  lxc config device remove nattest validNAT

  # This won't enable NAT
  lxc config device add nattest invalidNAT proxy listen="tcp:127.0.0.1:1234" connect="udp:${v4_addr}:1234" bind=host
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (invalidNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.invalidNAT || false
    ! nft -nn list chain inet lxd out.nattest.invalidNAT || false
  fi

  lxc delete -f nattest
  if [ "$firewallDriver" = "xtables" ]; then
    [ "$(iptables -w -t nat -S | grep -cF "generated for LXD container nattest (validNAT)")" = "0" ]
  else
    ! nft -nn list chain inet lxd prert.nattest.validNAT || false
    ! nft -nn list chain inet lxd out.nattest.validNAT || false
  fi

  lxc network delete lxdt$$
}

container_devices_proxy_unix() {
  echo "====> Testing unix proxying"

  # Setup
  MESSAGE="Proxy device test string: unix"
  HOST_SOCK="${TEST_DIR}/lxdtest-$(basename "${LXD_DIR}")-host.sock"
  lxc launch testimage proxyTester

  # Some busybox images don't have /tmp globally accessible.
  lxc exec proxyTester -- chmod 1777 /tmp
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  (
    cd "/proc/${PID}/root/tmp/" || exit
    umask 0000
    exec nsenter -n -U -t "${PID}" -- socat unix-listen:"lxdtest-$(basename "${LXD_DIR}").sock",unlink-early exec:/bin/cat
  ) &
  NSENTER_PID=$!
  wait_container_unix_sock "${PID}" "lxdtest-$(basename "${LXD_DIR}").sock"

  lxc config device add proxyTester proxyDev proxy "listen=unix:${HOST_SOCK}" uid=1234 gid=1234 mode=0660 security.uid=1234 security.gid=1234 connect=unix:/tmp/"lxdtest-$(basename "${LXD_DIR}").sock" bind=host
  [ "$(stat -c '%u:%g:%a' "${HOST_SOCK}")" = "1234:1234:660" ]

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  (
    cd "/proc/${PID}/root/tmp/" || exit
    umask 0000
    exec nsenter -n -U -t "${PID}" -- socat unix-listen:"lxdtest-$(basename "${LXD_DIR}").sock",unlink-early exec:/bin/cat
  ) &
  NSENTER_PID=$!
  wait_container_unix_sock "${PID}" "lxdtest-$(basename "${LXD_DIR}").sock"

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Change the socket
  (
    cd "/proc/${PID}/root/tmp/" || exit
    umask 0000
    exec nsenter -n -U -t "${PID}" -- socat unix-listen:"lxdtest-$(basename "${LXD_DIR}")-2.sock",unlink-early exec:/bin/cat
  ) &
  NSENTER_PID=$!
  wait_container_unix_sock "${PID}" "lxdtest-$(basename "${LXD_DIR}")-2.sock"

  lxc config device set proxyTester proxyDev connect unix:/tmp/"lxdtest-$(basename "${LXD_DIR}")-2.sock"

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  # Ensure host socket removed upon device removal.
  lxc config device remove proxyTester proxyDev
  if [ -e "${HOST_SOCK}" ]; then
    echo "Host socket was not removed upon device removal"
    false
  fi

  sub_test "Check owner and mode of instance-bound unix socket"
  lxc config device add proxyTester proxyDev proxy listen=unix:/tmp/proxy.sock uid=1234 gid=1234 mode=0660 connect=tcp:127.0.0.1:4321 bind=instance
  [ "$(lxc exec proxyTester -- stat -c '%u:%g:%a' /tmp/proxy.sock)" = "1234:1234:660" ]

  # Cleanup
  lxc delete -f proxyTester
}

container_devices_proxy_tcp_unix() {
  echo "====> Testing tcp to unix proxying"

  # Setup
  MESSAGE="Proxy device test string: tcp -> unix"
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  (
    cd "/proc/${PID}/root/tmp/" || exit
    umask 0000
    exec nsenter -n -U -t "${PID}" -- socat unix-listen:"lxdtest-$(basename "${LXD_DIR}").sock",unlink-early exec:/bin/cat
  ) &
  NSENTER_PID=$!
  wait_container_unix_sock "${PID}" "lxdtest-$(basename "${LXD_DIR}").sock"

  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:${HOST_TCP_PORT}" connect=unix:/tmp/"lxdtest-$(basename "${LXD_DIR}").sock" bind=host

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  (
    cd "/proc/${PID}/root/tmp/" || exit
    umask 0000
    exec nsenter -n -U -t "${PID}" -- socat unix-listen:"lxdtest-$(basename "${LXD_DIR}").sock",unlink-early exec:/bin/cat
  ) &
  NSENTER_PID=$!
  wait_container_unix_sock "${PID}" "lxdtest-$(basename "${LXD_DIR}").sock"

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  # Change the socket
  (
    cd "/proc/${PID}/root/tmp/" || exit
    umask 0000
    exec nsenter -n -U -t "${PID}" -- socat unix-listen:"lxdtest-$(basename "${LXD_DIR}")-2.sock",unlink-early exec:/bin/cat
  ) &
  NSENTER_PID=$!
  wait_container_unix_sock "${PID}" "lxdtest-$(basename "${LXD_DIR}")-2.sock"

  lxc config device set proxyTester proxyDev connect unix:/tmp/"lxdtest-$(basename "${LXD_DIR}")-2.sock"

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  # Cleanup
  lxc delete -f proxyTester
}

container_devices_proxy_unix_tcp() {
  echo "====> Testing unix to tcp proxying"

  # Setup
  MESSAGE="Proxy device test string: unix -> tcp"
  HOST_SOCK="${TEST_DIR}/lxdtest-$(basename "${LXD_DIR}")-host.sock"
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" tcp 4321
  lxc config device add proxyTester proxyDev proxy "listen=unix:${HOST_SOCK}" connect=tcp:127.0.0.1:4321 bind=host

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" tcp 4321

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Change the port
  nsenter -n -U -t "${PID}" -- socat tcp4-listen:1337 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" tcp 1337
  lxc config device set proxyTester proxyDev connect tcp:127.0.0.1:1337

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Cleanup
  lxc delete -f proxyTester
}

container_devices_proxy_udp() {
  echo "====> Testing udp proxying"

  # Setup
  MESSAGE="Proxy device test string: udp"
  HOST_UDP_PORT=$(local_udp_port)
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  nsenter -n -U -t "${PID}" -- socat udp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 4321
  lxc config device add proxyTester proxyDev proxy "listen=udp:127.0.0.1:$HOST_UDP_PORT" connect=udp:127.0.0.1:4321 bind=host

  ECHO=$( echo "${MESSAGE}" | socat - udp:127.0.0.1:"${HOST_UDP_PORT}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  nsenter -n -U -t "${PID}" -- socat udp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 4321

  ECHO=$( echo "${MESSAGE}" | socat - udp:127.0.0.1:"${HOST_UDP_PORT}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  # Change the port
  nsenter -n -U -t "${PID}" -- socat udp4-listen:1337 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 1337
  lxc config device set proxyTester proxyDev connect udp:127.0.0.1:1337

  ECHO=$( echo "${MESSAGE}" | socat - udp:127.0.0.1:"${HOST_UDP_PORT}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  # Cleanup
  lxc delete -f proxyTester
}

container_devices_proxy_unix_udp() {
  echo "====> Testing unix to udp proxying"

  # Setup
  MESSAGE="Proxy device test string: unix -> udp"
  HOST_SOCK="${TEST_DIR}/lxdtest-$(basename "${LXD_DIR}")-host.sock"
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  nsenter -n -U -t "${PID}" -- socat udp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 4321
  lxc config device add proxyTester proxyDev proxy "listen=unix:${HOST_SOCK}" connect=udp:127.0.0.1:4321 bind=host

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  nsenter -n -U -t "${PID}" -- socat udp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 4321

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Change the port
  nsenter -n -U -t "${PID}" -- socat udp4-listen:1337 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 1337
  lxc config device set proxyTester proxyDev connect udp:127.0.0.1:1337

  ECHO=$( (echo "${MESSAGE}" ; sleep 0.1) | socat - unix:"${HOST_SOCK}")
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  rm -f "${HOST_SOCK}"

  # Cleanup
  lxc delete -f proxyTester
}

container_devices_proxy_tcp_udp() {
  echo "====> Testing tcp to udp proxying"

  # Setup
  MESSAGE="Proxy device test string: tcp -> udp"
  lxc launch testimage proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"

  # Initial test
  nsenter -n -U -t "${PID}" -- socat udp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 4321
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:$HOST_TCP_PORT" connect=udp:127.0.0.1:4321 bind=host

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly send data from host to container"
    false
  fi

  # Restart the container
  lxc restart -f proxyTester
  PID="$(lxc query /1.0/instances/proxyTester/state | jq --exit-status .pid)"
  nsenter -n -U -t "${PID}" -- socat udp4-listen:4321 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 4321

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart on container restart"
    false
  fi

  # Change the port
  nsenter -n -U -t "${PID}" -- socat udp4-listen:1337 exec:/bin/cat &
  NSENTER_PID=$!
  wait_container_port "${PID}" udp 1337
  lxc config device set proxyTester proxyDev connect udp:127.0.0.1:1337

  ECHO=$( echo "${MESSAGE}" | socat - tcp4:127.0.0.1:"${HOST_TCP_PORT}",shut-down)
  kill "${NSENTER_PID}" 2>/dev/null || true
  wait "${NSENTER_PID}" 2>/dev/null || true

  if [ "${ECHO}" != "${MESSAGE}" ]; then
    cat "${LXD_DIR}/logs/proxyTester/proxy.proxyDev.log"
    echo "Proxy device did not properly restart when config was updated"
    false
  fi

  # Cleanup
  lxc delete -f proxyTester
}

container_devices_proxy_with_overlapping_forward_net() {
  echo "====> Testing proxy creation with overlapping network forward"

  netName="testnet"

  lxc network create "${netName}" \
        ipv4.address=192.0.2.1/24 \
        ipv6.address=none

  overlappingAddr="192.0.2.2"
  proxyTesterStaticIP="192.0.2.3"

  # First, launch container with a static IP
  lxc launch testimage proxyTester
  lxc config device add proxyTester eth0 nic \
    nictype=bridged \
    name=eth0 \
    parent="${netName}" \
    ipv4.address="${proxyTesterStaticIP}"

  # Check creating empty forward doesn't create any firewall rules.
  lxc network forward create "${netName}" "${overlappingAddr}"

  # Test overlapping issue (network forward exists --> proxy creation should fail)
  ! lxc config device add proxyTester proxyDev proxy "listen=tcp:${overlappingAddr}:$HOST_TCP_PORT" "connect=tcp:${proxyTesterStaticIP}:4321" nat=true || false

  # Intermediary cleanup
  lxc delete -f proxyTester
  lxc network forward delete "${netName}" "${overlappingAddr}"

  # Same operations as before but in the reverse order
  lxc launch testimage proxyTester
  lxc config device add proxyTester eth0 nic \
    nictype=bridged \
    name=eth0 \
    parent="${netName}" \
    ipv4.address="${proxyTesterStaticIP}"

  lxc config device add proxyTester proxyDev proxy "listen=tcp:${overlappingAddr}:$HOST_TCP_PORT" "connect=tcp:${proxyTesterStaticIP}:4321" nat=true

  # Test overlapping issue (proxy exists --> network forward creation should fail)
  ! lxc network forward create "${netName}" "${overlappingAddr}" || false

  # Final cleanup
  lxc delete -f proxyTester
  lxc network delete "${netName}"
}

# proxy_instance_forkproxy_running succeeds if a forkproxy process logs to the given instance's log directory.
proxy_instance_forkproxy_running() {
  local instance="${1}" pid log
  for pid in $(pgrep -f "forkproxy -- "); do
    log="$(readlink "/proc/${pid}/fd/1" 2>/dev/null || true)"
    if [[ "${log}" == *"/logs/${instance}/proxy."* ]]; then
      return 0
    fi
  done

  return 1
}

container_devices_proxy_stop_during_start() {
  echo "====> Testing proxy cleanup when the instance stops during start"
  local netName="lxdt$$" firewallDriver

  firewallDriver="$(lxc info | awk -F ":" '/firewall:/{gsub(/ /, "", $0); print $2}')"

  lxc network create "${netName}" ipv4.address=192.0.2.1/24 ipv6.address=none
  lxc init testimage proxyTester -n "${netName}"
  lxc config device set proxyTester eth0 ipv4.address=192.0.2.10
  # Let the init exit shortly after the start so the stop hook runs while the device is still being started.
  lxc config set proxyTester raw.lxc="lxc.init.cmd=/bin/sleep 1"

  # Test both the forkproxy and the NAT mode.
  for nat in false true; do
    lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:${HOST_TCP_PORT}" connect=tcp:192.0.2.10:4321 bind=host nat="${nat}"

    for _ in $(seq 5); do
      # Whether the start itself succeeds depends on the timing, the cleanup must happen either way.
      if lxc start proxyTester; then
        # Wait for the instance to stop on its own.
        for _ in $(seq 20); do
          [ "$(lxc list -f csv -c s proxyTester)" = "STOPPED" ] && break
          sleep 0.5
        done
      fi

      # No forkproxy process may be left behind for the stopped instance.
      ! proxy_instance_forkproxy_running proxyTester || false

      # No NAT rules may be left behind for the stopped instance.
      if [ "${firewallDriver}" = "xtables" ]; then
        if iptables -w -t nat -S | grep -F "generated for LXD container proxyTester (proxyDev)"; then
          echo "ERROR: NAT rules left behind for stopped instance"
          exit 1
        fi
      else
        ! nft -nn list chain inet lxd prert.proxyTester.proxyDev || false
        ! nft -nn list chain inet lxd out.proxyTester.proxyDev || false
      fi
    done

    lxc config device remove proxyTester proxyDev
  done

  lxc delete -f proxyTester
  lxc network delete "${netName}"
}

container_devices_proxy_listen_error() {
  echo "====> Testing proxy listen errors are reported"
  local port socatPID
  port="$(local_tcp_port)"

  # Occupy the listen address outside of LXD so that forkproxy fails binding it.
  socat tcp4-listen:"${port}",bind=127.0.0.1,reuseaddr,fork exec:/bin/cat &
  socatPID=$!
  sleep 0.5

  lxc launch testimage proxyTester

  sub_test "Hot-plug with busy listen address"
  if lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:${port}" connect=tcp:127.0.0.1:4321 bind=host 2>"${TEST_DIR}/proxy.err"; then
    echo "ERROR: Proxy device added with busy listen address"
    exit 1
  fi

  grep -F "Failed listening on" "${TEST_DIR}/proxy.err"
  ! proxy_instance_forkproxy_running proxyTester || false

  sub_test "Start with busy listen address"
  lxc stop -f proxyTester
  lxc config device add proxyTester proxyDev proxy "listen=tcp:127.0.0.1:${port}" connect=tcp:127.0.0.1:4321 bind=host
  if lxc start proxyTester 2>"${TEST_DIR}/proxy.err"; then
    echo "ERROR: Instance started with busy proxy listen address"
    exit 1
  fi

  grep -F "Failed listening on" "${TEST_DIR}/proxy.err"
  ! proxy_instance_forkproxy_running proxyTester || false

  rm "${TEST_DIR}/proxy.err"
  kill "${socatPID}"
  wait "${socatPID}" || true
  lxc delete -f proxyTester
}
