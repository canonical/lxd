test_lxd_migrate_token_pinning() {
  local LXD_ISSUER_DIR issuer_url source_dir token
  LXD_ISSUER_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ISSUER_DIR}" true
  issuer_url="https://$(< "${LXD_ISSUER_DIR}/lxd.addr")"

  # The token check happens before any data is sent, so an empty root filesystem is enough.
  source_dir=$(mktemp -d -p "${TEST_DIR}" XXX)

  token="$(LXD_DIR="${LXD_ISSUER_DIR}" lxc config trust add --name migrate-pinned --quiet)"

  sub_test "A trust token is not sent to a server that presents a different certificate"
  [ "$(SHELL_TRACING="" lxd-migrate --non-interactive --type container --name c1 --source "${source_dir}" --server "https://${LXD_ADDR}" --token "${token}" 2>&1)" = "Error: Server certificate fingerprint does not match the trust token" ]

  # The other server did not receive the token, so no certificate with the token name is in its trust store.
  lxc config trust list -f json | jq --exit-status '[.[] | select(.name == "migrate-pinned")] | length == 0'

  # A token is single use, so it still being listed shows that it was not used.
  LXD_DIR="${LXD_ISSUER_DIR}" lxc config trust list-tokens -f json | jq --exit-status '[.[] | select(.ClientName == "migrate-pinned")] | length == 1'

  sub_test "The same trust token is accepted by the server that issued it"
  lxd-migrate --non-interactive --type container --name c1 --source "${source_dir}" --server "${issuer_url}" --token "${token}"
  LXD_DIR="${LXD_ISSUER_DIR}" lxc list -f csv -c n | grep -xF c1
  LXD_DIR="${LXD_ISSUER_DIR}" lxc config trust list-tokens -f json | jq --exit-status 'length == 0'
  LXD_DIR="${LXD_ISSUER_DIR}" lxc delete c1

  rm -rf "${source_dir}"
  kill_lxd "${LXD_ISSUER_DIR}"
}
