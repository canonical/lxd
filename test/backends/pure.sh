pure_setup() {
  local LXD_DIR="${1}"

  echo "==> Setting up Everpure backend in ${1}"
}

# pure_configure creates Everpure storage pool and configures instance root disk
# device in default profile to use that storage pool.
pure_configure() {
  local LXD_DIR="${1}"
  local POOL_NAME="${2:-"lxdtest-${LXD_DIR##*/}"}" # Use the last part of the LXD_DIR as pool name
  local VOLUME_SIZE="${3:-"${DEFAULT_VOLUME_SIZE}"}"

  echo "==> Configuring Everpure backend in ${LXD_DIR}"

  # Create Everpure storage pool.
  {
    printf 'config: '
    pure_pool_config "${VOLUME_SIZE}"
  } | SHELL_TRACING="" CLIENT_DEBUG="" lxc storage create "${POOL_NAME}" pure

  # Add the storage pool to the default profile.
  lxc profile device add default root disk path="/" pool="${POOL_NAME}"
}

# Emit a pool configuration for callers that pass it on standard input.
pure_pool_config() {
  jq --exit-status --null-input --compact-output --arg mode "${PURE_MODE:-nvme/tcp}" \
    --arg verify "${PURE_GATEWAY_VERIFY:-true}" --arg size "${1:-${DEFAULT_VOLUME_SIZE}}" '{
    "pure.mode": $mode,
    "pure.gateway": env.PURE_GATEWAY,
    "pure.gateway.verify": $verify,
    "pure.api.token": env.PURE_API_TOKEN,
    "volume.size": $size
  }'
}

# configure_pure_pool creates new Everpure storage pool with a given name.
# Additional arguments are appended to the lxc storage create command.
# If there is anything on the stdin, the content is passed to the lxc storage create command as stdin as well.
configure_pure_pool() {
  poolName="${1}"
  shift 1

  if [ -p /dev/stdin ]; then
    # Use heredoc if there's input on stdin
    lxc storage create "${poolName}" pure \
      pure.gateway="${PURE_GATEWAY}" \
      pure.gateway.verify="${PURE_GATEWAY_VERIFY:-true}" \
      pure.api.token="${PURE_API_TOKEN}" \
      pure.mode="${PURE_MODE:-nvme}" \
      "$@" <<EOF
$(cat)
EOF
  else
    # Run without stdin if no heredoc is provided
    lxc storage create "${poolName}" pure \
      pure.gateway="${PURE_GATEWAY}" \
      pure.gateway.verify="${PURE_GATEWAY_VERIFY:-true}" \
      pure.api.token="${PURE_API_TOKEN}" \
      pure.mode="${PURE_MODE:-nvme}" \
      "$@"
  fi
}

pure_teardown() {
  local LXD_DIR="${1}"

  echo "==> Tearing down Everpure backend in ${LXD_DIR}"
}
