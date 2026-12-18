test_remote_url() {
  # shellcheck disable=2153
  for url in "${LXD_ADDR}" "https://${LXD_ADDR}"; do
    lxc_remote remote add test "${url}" --accept-certificate --password foo
    lxc_remote info test:
    lxc_remote config trust list | awk '/@/ {print $8}' | while read -r line ; do
      lxc_remote config trust remove "\"${line}\""
    done
    lxc_remote remote remove test
  done

  # shellcheck disable=2153
  urls="${LXD_DIR}/unix.socket unix:${LXD_DIR}/unix.socket unix://${LXD_DIR}/unix.socket"

  # an invalid protocol returns an error
  ! lxc_remote remote add test "${url}" --accept-certificate --password foo --protocol foo || false

  for url in ${urls}; do
    lxc_remote remote add test "${url}"
    lxc_remote remote remove test
  done

  # Check that we can add simplestream remotes with valid certs without confirmation
  if [ -z "${LXD_OFFLINE:-}" ]; then
    lxc_remote remote add ubuntu1 https://cloud-images.ubuntu.com/releases/ --protocol=simplestreams
    lxc_remote remote add ubuntu2 https://cloud-images.ubuntu.com:443/releases/ --protocol=simplestreams
    lxc_remote remote remove ubuntu1
    lxc_remote remote remove ubuntu2
  fi
}

test_remote_url_with_token() {
  # Try adding remote using a correctly constructed but invalid token
  invalid_token="eyJjbGllbnRfbmFtZSI6IiIsImZpbmdlcnByaW50IjoiMWM0MmMzOTgxOWIyNGJiYjQxNGFhYTY2NDUwNzlmZGY2NDQ4MTUzMDcxNjA0YTFjODJjMjVhN2JhNjBkZmViMCIsImFkZHJlc3NlcyI6WyIxOTIuMTY4LjE3OC4yNDo4NDQzIiwiWzIwMDM6Zjc6MzcxMToyMzAwOmQ5ZmY6NWRiMDo3ZTA2OmQ1ODldOjg0NDMiLCIxMC41OC4yLjE6ODQ0MyIsIjEwLjAuMy4xOjg0NDMiLCIxOTIuMTY4LjE3OC43MDo4NDQzIiwiWzIwMDM6Zjc6MzcxMToyMzAwOjQwMTY6ODVkNDo2M2FlOjNhYWVdOjg0NDMiLCIxMC4xMjQuODYuMTo4NDQzIiwiW2ZkNDI6ZTY5Zjo3OTczOjIyMjU6OjFdOjg0NDMiXSwic2VjcmV0IjoiODVlMGU5YmViODk0ZTFhMTU3YmYxODI4YTk0Y2IwYTdjY2YxMzQ4NzMyN2ZjMTY3MDcyY2JlNjQ3NmVmOGJkMiJ9"
  ! lxc_remote remote add test "${invalid_token}" || false

  # Generate token for client foo
  echo foo | lxc config trust add -q

  # Listing all tokens should show only a single one
  [ "$(lxc config trust list-tokens -f json | jq '[.[] | select(.ClientName == "foo")] |  length')" -eq 1 ]

  # Extract token
  token="$(lxc config trust list-tokens -f json | jq '.[].Token')"

  # Invalidate token so that it cannot be used again
  lxc config trust revoke-token foo

  # Ensure the token is invalidated
  [ "$(lxc config trust list-tokens -f json | jq 'length')" -eq 0 ]

  # Try adding the remote using the invalidated token
  ! lxc_remote remote add test "${token}" || false

  # Generate token for client foo
  lxc project create foo
  echo foo | lxc config trust add -q --projects foo --restricted

  # Extract the token
  token="$(lxc config trust list-tokens -f json | jq -r '.[].Token')"

  # Add the valid token
  lxc_remote remote add test "${token}"

  # Ensure the token is invalidated
  [ "$(lxc config trust list-tokens -f json | jq 'length')" -eq 0 ]

  # List instances as the remote has been added
  lxc_remote ls test:

  # Clean up
  lxc_remote remote remove test
  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Generate new token
  echo foo | lxc config trust add -q

  # Extract token
  token="$(lxc config trust list-tokens -f json | jq '.[].Token')"

  # create new certificate
  gen_cert_and_key "${TEST_DIR}/token-client.key" "${TEST_DIR}/token-client.crt" "lxd.local"

  # Try accessing instances (this should fail)
  [ "$(curl -k -s --key "${TEST_DIR}/token-client.key" --cert "${TEST_DIR}/token-client.crt" "https://${LXD_ADDR}/1.0/instances" | jq '.error_code')" -eq 403 ]

  # Add valid token
  curl -k -s --key "${TEST_DIR}/token-client.key" --cert "${TEST_DIR}/token-client.crt" -X POST -d "{\"password\": ${token}}" "https://${LXD_ADDR}/1.0/certificates"

  # Check if we can see instances
  [ "$(curl -k -s --key "${TEST_DIR}/token-client.key" --cert "${TEST_DIR}/token-client.crt" "https://${LXD_ADDR}/1.0/instances" | jq '.status_code')" -eq 200 ]

  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Generate new token
  echo foo | lxc config trust add -q --projects foo --restricted

  # Extract token
  token="$(lxc config trust list-tokens -f json | jq '.[].Token')"

  # Add valid token but override projects
  curl -k -s --key "${TEST_DIR}/token-client.key" --cert "${TEST_DIR}/token-client.crt" -X POST -d "{\"password\":${token},\"projects\":[\"default\",\"foo\"],\"restricted\":false}" "https://${LXD_ADDR}/1.0/certificates"

  # Check if we can see instances in the foo project
  [ "$(curl -k -s --key "${TEST_DIR}/token-client.key" --cert "${TEST_DIR}/token-client.crt" "https://${LXD_ADDR}/1.0/instances?project=foo" | jq '.status_code')" -eq 200 ]

  # Check if we can see instances in the default project (this should fail)
  [ "$(curl -k -s --key "${TEST_DIR}/token-client.key" --cert "${TEST_DIR}/token-client.crt" "https://${LXD_ADDR}/1.0/instances" | jq '.error_code')" -eq 403 ]

  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Set token expiry to 1 seconds
  lxc config set core.remote_token_expiry 1S

  # Generate new token
  token="$(lxc config trust add --name foo | tail -n1)"

  # Try adding remote. This should succeed.
  lxc_remote remote add test "${token}"

  # Remove all trusted clients
  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Remove remote
  lxc_remote remote rm test

  # Generate new token
  token="$(lxc config trust add --name foo | tail -n1)"

  # This will cause the token to expire
  sleep 2

  # Try adding remote. This should fail.
  ! lxc_remote remote add test "${token}" || false

  # Unset token expiry
  lxc config unset core.remote_token_expiry

  sub_test "Certificate add token secrets are only returned to sufficiently privileged callers"

  # Call the lxc binary directly for background monitors so that they can be killed.
  local lxc_bin
  lxc_bin="$(unset -f lxc; command -v lxc)"

  local viewer_conf manager_conf fresh_conf
  viewer_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  manager_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  fresh_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"

  # The viewer is a restricted client that can see operations in the default project, but is not an admin so must not see token secrets.
  local client_token
  client_token="$(lxc config trust add --name token-viewer --quiet --restricted --projects default)"
  LXD_CONF="${viewer_conf}" lxc_remote remote add token-viewer "${client_token}"

  # The manager is an unrestricted (admin) client so can see token secrets and revoke tokens created by others.
  client_token="$(lxc config trust add --name token-manager --quiet)"
  LXD_CONF="${manager_conf}" lxc_remote remote add token-manager "${client_token}"

  # Watch operation events as the admin and as the viewer.
  local admin_monfile="${TEST_DIR}/token-secrets-admin.jsonl"
  local viewer_monfile="${TEST_DIR}/token-secrets-viewer.jsonl"
  "${lxc_bin}" monitor --type=operation --format=json > "${admin_monfile}" &
  local admin_mon_pid=$!
  LXD_CONF="${viewer_conf}" "${lxc_bin}" monitor token-viewer: --type=operation --format=json > "${viewer_monfile}" &
  local viewer_mon_pid=$!
  # Give the monitors a moment to connect.
  sleep 1

  # The creator of the token receives the secret.
  local secret_token secret
  secret_token="$(lxc config trust add --name token-secrets --quiet)"
  secret="$(echo "${secret_token}" | base64 -d | jq --exit-status --raw-output '.secret')"
  [ -n "${secret}" ]

  # The admin sees the secret when listing operations.
  local op_id
  op_id="$(lxc query "/1.0/operations?project=default&recursion=1" | jq --exit-status --raw-output --arg secret "${secret}" 'first(.[][] | select(.class == "token" and .metadata.secret == $secret)) | .id')"
  [ -n "${op_id}" ]

  sub_test "Token secrets are not returned via operation queries to restricted clients"
  local viewer_output
  viewer_output="$(LXD_CONF="${viewer_conf}" lxc_remote query "token-viewer:/1.0/operations?project=default&recursion=1")"
  echo "${viewer_output}" | jq --exit-status --arg id "${op_id}" '[.[][] | select(.id == $id)] | length == 1 and all(.metadata | has("secret") | not)'
  ! echo "${viewer_output}" | grep -F "${secret}" || false

  viewer_output="$(LXD_CONF="${viewer_conf}" lxc_remote query "token-viewer:/1.0/operations/${op_id}")"
  echo "${viewer_output}" | jq --exit-status '.class == "token" and (.metadata | has("secret") | not)'
  ! echo "${viewer_output}" | grep -F "${secret}" || false

  sub_test "Tokens listed by restricted clients cannot be used or revoked"
  viewer_output="$(LXD_CONF="${viewer_conf}" lxc_remote config trust list-tokens token-viewer: --format json)"
  echo "${viewer_output}" | jq --exit-status --arg token "${secret_token}" 'type == "array" and all(.[]; .Token != $token)'
  ! echo "${viewer_output}" | grep -F "${secret}" || false

  # Any token listed by the viewer must not be usable to add a remote from a new client.
  local listed_token listed_tokens
  listed_tokens="$(echo "${viewer_output}" | jq --exit-status --raw-output 'map(.Token) | join(" ")')"
  for listed_token in ${listed_tokens}; do
    ! LXD_CONF="${fresh_conf}" lxc_remote remote add token-secrets "${listed_token}" || false
  done

  # The viewer cannot revoke the token by name.
  ! LXD_CONF="${viewer_conf}" lxc_remote config trust revoke-token token-viewer:token-secrets || false

  # The token is still valid.
  lxc config trust list-tokens --format json | jq --exit-status --arg token "${secret_token}" '[.[] | select(.ClientName == "token-secrets" and .Token == $token)] | length == 1'

  sub_test "Tokens can be listed and revoked by admin clients"
  LXD_CONF="${manager_conf}" lxc_remote query "token-manager:/1.0/operations/${op_id}" | jq --exit-status --arg secret "${secret}" '.metadata.secret == $secret'
  LXD_CONF="${manager_conf}" lxc_remote config trust list-tokens token-manager: --format json | jq --exit-status --arg token "${secret_token}" '[.[] | select(.ClientName == "token-secrets" and .Token == $token)] | length == 1'
  LXD_CONF="${manager_conf}" lxc_remote config trust revoke-token token-manager:token-secrets
  lxc config trust list-tokens --format json | jq --exit-status '[.[] | select(.ClientName == "token-secrets")] | length == 0'

  sub_test "Token secrets are not sent in operation events"
  local monfile
  for monfile in "${admin_monfile}" "${viewer_monfile}"; do
    for _ in $(seq 50); do
      jq --exit-status --slurp --arg id "${op_id}" 'map(select(.metadata.id == $id)) | length >= 1' "${monfile}" > /dev/null 2>&1 && break
      sleep 0.1
    done

    jq --exit-status --slurp --arg id "${op_id}" 'map(select(.metadata.id == $id)) | length >= 1 and all((.metadata.metadata // {}) | has("secret") | not)' "${monfile}"
    ! grep -F "${secret}" "${monfile}" || false
  done

  # Clean up
  kill -9 "${admin_mon_pid}" || true
  kill -9 "${viewer_mon_pid}" || true
  rm -f "${admin_monfile}" "${viewer_monfile}"
  lxc config trust remove "$(cert_fingerprint "${viewer_conf}/client.crt")"
  lxc config trust remove "$(cert_fingerprint "${manager_conf}/client.crt")"
  rm -rf "${viewer_conf}" "${manager_conf}" "${fresh_conf}"

  # Delete project
  lxc project delete foo
}

test_remote_admin() {
  ! lxc_remote remote add badpass "${LXD_ADDR}" --accept-certificate --password bad || false
  ! lxc_remote list badpass: || false

  lxc_remote remote add foo "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote list | grep 'foo'

  lxc_remote remote set-default foo
  [ "$(lxc_remote remote get-default)" = "foo" ]

  lxc_remote remote rename foo bar
  lxc_remote remote list | grep 'bar'
  lxc_remote remote list | grep -v 'foo'
  [ "$(lxc_remote remote get-default)" = "bar" ]

  ! lxc_remote remote remove bar || false
  lxc_remote remote set-default local
  lxc_remote remote remove bar

  # This is a test for #91, we expect this to block asking for a password if we
  # tried to re-add our cert.
  echo y | lxc_remote remote add foo "${LXD_ADDR}"
  lxc_remote remote remove foo

  # we just re-add our cert under a different name to test the cert
  # manipulation mechanism.
  gen_cert client2

  # Test for #623
  lxc_remote remote add test-623 "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote remove test-623

  # now re-add under a different alias
  lxc_remote config trust add "${LXD_CONF}/client2.crt"
  if [ "$(lxc_remote config trust list | wc -l)" -ne 7 ]; then
    echo "wrong number of certs"
    false
  fi
}

test_remote_header_size_limit() {
  # Credentials in the request line, headers and cookies are parsed before the caller is authenticated, so the
  # servers bound the request line and headers to 32KiB in total. Go allows up to 4KiB beyond that on HTTP/1.1.
  # Build the large values and send the requests in subshells with xtrace disabled so the values are not dumped to
  # test logs while keeping tracing intact in the parent shell. Each subshell prints the response codes.
  local codes

  sub_test "Headers below the limit are accepted"
  codes="$(
    { set +x; } 2>/dev/null
    accepted="$(head -c 16384 /dev/zero | tr '\0' 'a')"
    for proto in --http1.1 --http2; do
      curl -k -s "${proto}" -o /dev/null -w '%{http_code} ' -H "Authorization: Bearer ${accepted}" "https://${LXD_ADDR}/1.0"
      curl -k -s "${proto}" -o /dev/null -w '%{http_code} ' -H "Cookie: token_bearer_session=${accepted}" "https://${LXD_ADDR}/1.0"
      curl -k -s "${proto}" -o /dev/null -w '%{http_code} ' "https://${LXD_ADDR}/1.0?token=${accepted}"
    done

    curl -s --unix-socket "${LXD_DIR}/unix.socket" -o /dev/null -w '%{http_code}' -H "Authorization: Bearer ${accepted}" "lxd/1.0"
  )"
  [ "${codes}" = "200 200 200 200 200 200 200" ]

  sub_test "Oversized headers are rejected over HTTP/1.1"
  codes="$(
    { set +x; } 2>/dev/null
    rejected="$(head -c 40960 /dev/zero | tr '\0' 'a')"

    # Many headers that are each small are bounded by the same limit.
    many_headers=()
    for i in $(seq 40); do
      many_headers+=(-H "X-LXD-test-${i}: ${rejected:0:1024}")
    done

    curl -k -s --http1.1 -o /dev/null -w '%{http_code} ' -H "Authorization: Bearer ${rejected}" "https://${LXD_ADDR}/1.0"
    curl -k -s --http1.1 -o /dev/null -w '%{http_code} ' -H "Cookie: token_bearer_session=${rejected}" "https://${LXD_ADDR}/1.0"
    curl -k -s --http1.1 -o /dev/null -w '%{http_code} ' "https://${LXD_ADDR}/1.0?token=${rejected}"
    curl -k -s --http1.1 -o /dev/null -w '%{http_code}' "${many_headers[@]}" "https://${LXD_ADDR}/1.0"
  )"
  [ "${codes}" = "431 431 431 431" ]

  sub_test "Oversized headers are rejected over the unix socket"
  codes="$(
    { set +x; } 2>/dev/null
    rejected="$(head -c 40960 /dev/zero | tr '\0' 'a')"
    curl -s --unix-socket "${LXD_DIR}/unix.socket" -o /dev/null -w '%{http_code}' -H "Authorization: Bearer ${rejected}" "lxd/1.0"
  )"
  [ "${codes}" = "431" ]

  # Over HTTP/2 the server advertises the limit in its settings and closes the connection when a client exceeds it,
  # so no response is received.
  sub_test "Oversized headers are rejected over HTTP/2"
  codes="$(
    { set +x; } 2>/dev/null
    rejected="$(head -c 40960 /dev/zero | tr '\0' 'a')"
    curl -k -s --http2 -o /dev/null -w '%{http_code} ' -H "Authorization: Bearer ${rejected}" "https://${LXD_ADDR}/1.0" || true
    curl -k -s --http2 -o /dev/null -w '%{http_code}' "https://${LXD_ADDR}/1.0?token=${rejected}" || true
  )"
  [ "${codes}" = "000 000" ]
}

test_remote_usage() {
  # shellcheck disable=2039,3043
  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD2_DIR}"
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(cat "${LXD2_DIR}/lxd.addr")

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  lxc_remote remote add lxd2 "${LXD2_ADDR}" --accept-certificate --password foo

  # we need a public image on localhost

  lxc_remote image export localhost:testimage "${LXD_DIR}/foo"
  lxc_remote image delete localhost:testimage
  sum=$(sha256sum "${LXD_DIR}/foo.tar.xz" | cut -d' ' -f1)
  lxc_remote image import "${LXD_DIR}/foo.tar.xz" localhost: --public
  lxc_remote image alias create localhost:testimage "${sum}"

  lxc_remote image delete "lxd2:${sum}" || true

  lxc_remote image copy localhost:testimage lxd2: --copy-aliases --public
  lxc_remote image delete "localhost:${sum}"
  lxc_remote image copy "lxd2:${sum}" local: --copy-aliases --public
  lxc_remote image info localhost:testimage
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2:
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:$(echo "${sum}" | colrm 3)" lxd2:
  lxc_remote image delete "lxd2:${sum}"

  # test a private image
  lxc_remote image copy "localhost:${sum}" lxd2:
  lxc_remote image delete "localhost:${sum}"
  lxc_remote init "lxd2:${sum}" localhost:c1
  lxc_remote delete localhost:c1

  lxc_remote image alias create localhost:testimage "${sum}"

  # test remote publish
  lxc_remote init testimage pub
  lxc_remote publish pub lxd2: --alias bar --public a=b
  lxc_remote image show lxd2:bar | grep -q "a: b"
  lxc_remote image show lxd2:bar | grep -q "public: true"
  ! lxc_remote image show bar || false
  lxc_remote delete pub

  # test spawn from public server
  lxc_remote remote add lxd2-public "${LXD2_ADDR}" --public --accept-certificate
  lxc_remote init lxd2-public:bar pub
  lxc_remote image delete lxd2:bar
  lxc_remote delete pub

  # Double launch to test if the image downloads only once.
  lxc_remote init localhost:testimage lxd2:c1 &
  C1PID=$!

  lxc_remote init localhost:testimage lxd2:c2
  lxc_remote delete lxd2:c2

  wait "${C1PID}"
  lxc_remote delete lxd2:c1

  # launch testimage stored on localhost as container c1 on lxd2
  lxc_remote launch localhost:testimage lxd2:c1

  # make sure it is running
  lxc_remote list lxd2: | grep c1 | grep RUNNING
  lxc_remote info lxd2:c1
  lxc_remote stop lxd2:c1 --force
  lxc_remote delete lxd2:c1

  # Test that local and public servers can be accessed without a client cert
  mv "${LXD_CONF}/client.crt" "${LXD_CONF}/client.crt.bak"
  mv "${LXD_CONF}/client.key" "${LXD_CONF}/client.key.bak"

  # testimage should still exist on the local server.
  lxc_remote image list local: | grep -q testimage

  # Skip the truly remote servers in offline mode.
  # There should always be Ubuntu images in the results from cloud-images.ubuntu.com remote.
  # And test for alpine in the images.lxd.canonical.com remote.
  if [ -z "${LXD_OFFLINE:-}" ]; then
    lxc_remote image list images: | grep -i -c alpine
    lxc_remote image list ubuntu: | grep -i -c ubuntu
  fi

  mv "${LXD_CONF}/client.crt.bak" "${LXD_CONF}/client.crt"
  mv "${LXD_CONF}/client.key.bak" "${LXD_CONF}/client.key"

  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image alias create localhost:foo "${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2: --mode=push
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -q 'public: false'
  ! lxc_remote image show lxd2:foo || false
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2: --mode=push --copy-aliases --public
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -q 'public: true'
  lxc_remote image show lxd2:foo
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2: --mode=push --copy-aliases --alias=bar
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:foo
  lxc_remote image show lxd2:bar
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2: --mode=relay
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -q 'public: false'
  ! lxc_remote image show lxd2:foo || false
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2: --mode=relay --copy-aliases --public
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -q 'public: true'
  lxc_remote image show lxd2:foo
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy "localhost:${sum}" lxd2: --mode=relay --copy-aliases --alias=bar
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:foo
  lxc_remote image show lxd2:bar
  lxc_remote image delete "lxd2:${sum}"

  # Test image copy between projects
  lxc_remote project create lxd2:foo
  lxc_remote image copy "localhost:${sum}" lxd2: --target-project foo
  lxc_remote image show lxd2:"${sum}" --project foo
  lxc_remote image delete "lxd2:${sum}" --project foo
  lxc_remote image copy "localhost:${sum}" lxd2: --target-project foo --mode=push
  lxc_remote image show lxd2:"${sum}" --project foo
  lxc_remote image delete "lxd2:${sum}" --project foo
  lxc_remote image copy "localhost:${sum}" lxd2: --target-project foo --mode=relay
  lxc_remote image show lxd2:"${sum}" --project foo
  lxc_remote image delete "lxd2:${sum}" --project foo
  lxc_remote project delete lxd2:foo

  lxc_remote image alias delete localhost:foo

  lxc_remote remote remove lxd2
  lxc_remote remote remove lxd2-public

  kill_lxd "$LXD2_DIR"
}
