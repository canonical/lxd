# uuidgen: Generate a random UUID
uuidgen() {
  echo "$(< /proc/sys/kernel/random/uuid)"
}

# tls_stream_open opens a streaming API connection with openssl s_client and waits until LXD switches protocols.
# s_client does not answer websocket pings, so LXD closes an event stream opened this way after about 35 seconds.
# Usage: tls_stream_open <address> <cert> <key> <path> <upgrade> [header...]. Sets TLS_STREAM_PID.
tls_stream_open() {
  local address="${1}"
  local cert="${2}"
  local key="${3}"
  local path="${4}"
  local upgrade="${5}"
  shift 5

  local request header out
  request="GET ${path} HTTP/1.1\r\nHost: ${address}\r\nConnection: Upgrade\r\nUpgrade: ${upgrade}\r\n"
  for header in "$@"; do
    request="${request}${header}\r\n"
  done

  out="$(mktemp -p "${TEST_DIR}" XXX)"

  # -quiet implies -ign_eof, so s_client keeps the connection open after sending the request and only exits when LXD
  # closes it.
  printf '%b\r\n' "${request}" | openssl s_client -quiet -connect "${address}" -cert "${cert}" -key "${key}" > "${out}" 2>&1 &
  TLS_STREAM_PID=$!

  for _ in $(seq 100); do
    if grep -qF "101 Switching Protocols" "${out}"; then
      return 0
    fi

    if ! kill -0 "${TLS_STREAM_PID}" 2>/dev/null; then
      echo "Stream to ${path} was closed before switching protocols" >&2
      cat "${out}" >&2
      return 1
    fi

    sleep 0.1
  done

  echo "Stream to ${path} did not switch protocols after 10s" >&2
  cat "${out}" >&2
  return 1
}

# tls_stream_wait_closed waits until LXD closes a connection opened with tls_stream_open.
# Usage: tls_stream_wait_closed <pid> [timeout in seconds].
tls_stream_wait_closed() {
  local pid="${1}"
  local timeout="${2:-10}"

  for _ in $(seq "$((timeout * 10))"); do
    if ! kill -0 "${pid}" 2>/dev/null; then
      wait "${pid}" || true
      return 0
    fi

    sleep 0.1
  done

  echo "Stream ${pid} still open after ${timeout}s" >&2
  return 1
}
