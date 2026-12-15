test_remote_url() {
  # Add remotes using password.
  # shellcheck disable=2153
  for url in "${LXD_ADDR}" "https://${LXD_ADDR}"; do
    lxc_remote remote add test "${url}" --accept-certificate --password foo
    lxc_remote info test:
    lxc_remote config trust list | awk '/@/ {print $8}' | while read -r line ; do
      lxc_remote config trust remove "${line}"
    done
    lxc_remote remote remove test
  done

  # Add remotes by setting the token explicitly.
  # shellcheck disable=2153
  for url in "${LXD_ADDR}" "https://${LXD_ADDR}"; do
    token="$(lxc config trust add --name foo -q)"
    lxc_remote remote add test "${url}" --token "${token}"
    lxc_remote info test:
    for fingerprint in $(lxc_remote config trust list -f csv | awk -F, '{print $4}'); do
      lxc_remote config trust remove "${fingerprint}"
    done
    lxc_remote remote remove test
  done

  # invalid certificate names returns an error
  ! lxc_remote config trust add --name -foo || false
  ! lxc_remote config trust add --name fo/o || false

  # shellcheck disable=2153
  urls="${LXD_DIR}/unix.socket unix:${LXD_DIR}/unix.socket unix://${LXD_DIR}/unix.socket"

  # an invalid protocol returns an error
  ! lxc_remote remote add test "${url}" --accept-certificate --password foo --protocol foo || false
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc_remote remote add test "${url}" --protocol foo 2>&1)" = "Error: Invalid protocol: foo" ]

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
  [ "$(lxc config trust list-tokens -f json | jq -r 'length')" -eq 0 ]

  # List instances as the remote has been added
  lxc_remote ls test:

  # Clean up
  lxc_remote remote remove test
  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Generate new token
  echo foo | lxc config trust add -q

  # Extract token
  token="$(lxc config trust list-tokens -f json | jq -r '.[].Token')"

  # create new certificate
  gen_cert_and_key "token-client"

  # Try accessing instances (this should fail)
  [ "$(CERTNAME="token-client" my_curl "https://${LXD_ADDR}/1.0/instances" | jq -r '.error_code')" -eq 403 ]

  # Add valid token
  CERTNAME="token-client" my_curl -X POST --fail-with-body -H 'Content-Type: application/json' -d '{"password": "'"${token}"'"}' "https://${LXD_ADDR}/1.0/certificates"

  # Check if we can see instances
  [ "$(CERTNAME="token-client" my_curl "https://${LXD_ADDR}/1.0/instances" | jq -r '.status_code')" -eq 200 ]

  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Generate new token
  echo foo | lxc config trust add -q --projects foo --restricted

  # Extract token
  token="$(lxc config trust list-tokens -f json | jq -r '.[].Token')"

  # Ensure there is a default expiry set (expressed in UTC)
  expiresAt="$(lxc config trust list-tokens -f json | jq --exit-status --raw-output '.[].ExpiresAt')"
  [[ "${expiresAt}" =~ UTC$ ]]

  # Add valid token but override projects
  CERTNAME="token-client" my_curl -X POST --fail-with-body -H 'Content-Type: application/json' -d '{"password": "'"${token}"'","projects":["default","foo"],"restricted":false}' "https://${LXD_ADDR}/1.0/certificates"

  # Check if we can see instances in the foo project
  [ "$(CERTNAME="token-client" my_curl "https://${LXD_ADDR}/1.0/instances?project=foo" | jq -r '.status_code')" -eq 200 ]

  # Check if we can see instances in the default project (this should fail)
  [ "$(CERTNAME="token-client" my_curl "https://${LXD_ADDR}/1.0/instances" | jq -r '.error_code')" -eq 403 ]

  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Set token expiry to 1 seconds
  lxc config set core.remote_token_expiry 1S

  # Generate new token
  token="$(lxc config trust add --name foo --quiet)"

  # Try adding remote. This should succeed.
  lxc_remote remote add test "${token}"

  # Remove all trusted clients
  lxc config trust rm "$(lxc config trust list -f json | jq -r '.[].fingerprint')"

  # Remove remote
  lxc_remote remote rm test

  # Generate new token
  token="$(lxc config trust add --name foo --quiet)"

  # This will cause the token to expire
  sleep 2

  # Try adding remote. This should fail.
  ! lxc_remote remote add test "${token}" || false

  # Check token prune task
  lxc config trust add --name foo --quiet # Create a token
  [ "$(lxc operation list --format csv | grep -cF 'TOKEN,Executing operation,RUNNING')" -eq 1 ] # Expect only one token operation to be running
  running_token_operation_uuid="$(lxc operation list --format csv | grep -F 'TOKEN,Executing operation,RUNNING' | cut -d, -f1)" # Get the operation UUID
  sleep 2 # Wait for token to expire (expiry still set to 2 seconds)
  lxc query --request POST /internal/testing/prune-tokens # Prune tokens
  [ "$(lxc query "/1.0/operations/${running_token_operation_uuid}" | jq -r '.status')" = "Cancelled" ] # Expect the operation to be cancelled

  # Unset token expiry
  lxc config unset core.remote_token_expiry

  sub_test "Certificate add token secrets are only returned to sufficiently privileged callers"

  # The viewer can see operations in the default project, but cannot view server operations so must not see token secrets.
  lxc auth group create token-viewer
  lxc auth group permission add token-viewer project default can_view
  lxc auth group permission add token-viewer project default can_view_operations

  # The manager has `can_edit` on `server` so can see token secrets and revoke tokens created by others.
  # The token operation is in the default project, so `can_view_operations` on the project is also needed to see it at all.
  lxc auth group create token-manager
  lxc auth group permission add token-manager project default can_view
  lxc auth group permission add token-manager project default can_view_operations
  lxc auth group permission add token-manager server can_edit

  local viewer_conf manager_conf fresh_conf
  viewer_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  manager_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  fresh_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${viewer_conf}" gen_cert_and_key "client"
  LXD_CONF="${manager_conf}" gen_cert_and_key "client"
  LXD_CONF="${fresh_conf}" gen_cert_and_key "client"

  local identity_token
  identity_token="$(lxc auth identity create tls/token-viewer --quiet --group token-viewer)"
  LXD_CONF="${viewer_conf}" lxc_remote remote add token-viewer "${identity_token}"
  identity_token="$(lxc auth identity create tls/token-manager --quiet --group token-manager)"
  LXD_CONF="${manager_conf}" lxc_remote remote add token-manager "${identity_token}"

  # Watch operation events as the admin and as the viewer.
  local admin_monfile="${TEST_DIR}/token-secrets-admin.jsonl"
  local viewer_monfile="${TEST_DIR}/token-secrets-viewer.jsonl"
  lxc monitor --type=operation --format=json > "${admin_monfile}" &
  local admin_mon_pid=$!
  LXD_CONF="${viewer_conf}" lxc_remote monitor token-viewer: --type=operation --format=json > "${viewer_monfile}" &
  local viewer_mon_pid=$!
  # Give the monitors a moment to connect.
  sleep 1

  # The creator of the token receives the secret.
  local secret_token secret
  secret_token="$(lxc config trust add --name token-secrets --quiet)"
  secret="$(echo "${secret_token}" | base64 -d | jq --exit-status --raw-output '.secret')"
  [ -n "${secret}" ]

  # The admin can view server operations, so sees the secret when listing operations.
  local op_id
  op_id="$(lxc query "/1.0/operations?project=default&recursion=1" | jq --exit-status --raw-output --arg secret "${secret}" 'first(.[][] | select(.class == "token" and .metadata.secret == $secret)) | .id')"
  [ -n "${op_id}" ]

  sub_test "Token secrets are not returned via operation queries without can_view_operations on server"
  local viewer_output
  viewer_output="$(LXD_CONF="${viewer_conf}" lxc_remote query "token-viewer:/1.0/operations?project=default&recursion=1")"
  echo "${viewer_output}" | jq --exit-status --arg id "${op_id}" '[.[][] | select(.id == $id)] | length == 1 and all(.metadata | has("secret") | not)'
  ! echo "${viewer_output}" | grep -F "${secret}" || false

  viewer_output="$(LXD_CONF="${viewer_conf}" lxc_remote query "token-viewer:/1.0/operations/${op_id}")"
  echo "${viewer_output}" | jq --exit-status '.class == "token" and (.metadata | has("secret") | not)'
  ! echo "${viewer_output}" | grep -F "${secret}" || false

  sub_test "Tokens listed without can_view_operations on server cannot be used or revoked"
  viewer_output="$(LXD_CONF="${viewer_conf}" lxc_remote config trust list-tokens token-viewer: --format json)"
  echo "${viewer_output}" | jq --exit-status --arg token "${secret_token}" 'type == "array" and all(.[]; .Token != $token)'
  ! echo "${viewer_output}" | grep -F "${secret}" || false

  # Any token listed by the viewer must not be usable to add a remote from a new client.
  local listed_token listed_tokens
  listed_tokens="$(echo "${viewer_output}" | jq --exit-status --raw-output 'map(.Token) | join(" ")')"
  for listed_token in ${listed_tokens}; do
    ! LXD_CONF="${fresh_conf}" lxc_remote remote add token-secrets "${listed_token}" || false
  done

  # The viewer cannot revoke the token.
  ! LXD_CONF="${viewer_conf}" lxc_remote config trust revoke-token token-viewer:token-secrets || false

  # The token is still valid.
  lxc config trust list-tokens --format json | jq --exit-status --arg token "${secret_token}" '[.[] | select(.ClientName == "token-secrets" and .Token == $token)] | length == 1'

  sub_test "Tokens can be listed and revoked with can_view_operations on server"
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
  lxc auth identity delete tls/token-viewer
  lxc auth identity delete tls/token-manager
  lxc auth group delete token-viewer
  lxc auth group delete token-manager
  rm -rf "${viewer_conf}" "${manager_conf}" "${fresh_conf}"

  # Delete project
  lxc project delete foo
}

test_remote_admin() {
  echo "Verify that a bad password does not succeed in adding remote"
  ! lxc_remote remote add badpass "${LXD_ADDR}" --accept-certificate --password bad || false
  ! lxc_remote list badpass: || false

  echo "Verify error due to bad token and inspect error message"
  OUTPUT="$(! lxc_remote remote add badtoken "${LXD_ADDR}" --token badtoken 2>&1 || false)"
  echo "${OUTPUT}" | grep -F "Error: Failed to decode trust token:"

  echo "Verify that a bad token does not succeed in adding remote"
  ! lxc_remote remote add badtoken "${LXD_ADDR}" --token badtoken || false
  ! lxc_remote remote list | grep -wF badtoken || false

  lxc_remote remote add foo "${LXD_ADDR}" --accept-certificate --password foo
  lxc_remote remote list | grep -wF 'foo'
  fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
  lxc_remote config trust remove "${fingerprint}"
  lxc_remote remote remove foo

  token="$(lxc config trust add --name foo -q)"

  # Ensure trust token cannot be used with --accept-certificate.
  ! lxc_remote remote add foo "${LXD_ADDR}" --accept-certificate --token "${token}" || false

  lxc_remote remote add foo "${LXD_ADDR}" --token "${token}"
  lxc_remote remote list | grep -wF 'foo'

  lxc_remote remote set-default foo
  [ "$(lxc_remote remote get-default)" = "foo" ]

  lxc_remote remote rename foo bar
  lxc_remote remote list | grep 'bar'
  ! lxc_remote remote list | grep -F 'foo' || false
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
  gen_cert_and_key client2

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
  # Remove any leftover localhost remote from prior tests
  lxc remote remove localhost || true

  local LXD2_DIR LXD2_ADDR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD2_DIR}" true
  LXD2_ADDR=$(< "${LXD2_DIR}/lxd.addr")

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

  lxc_remote image copy --quiet localhost:testimage lxd2: --copy-aliases --public
  lxc_remote image delete "localhost:${sum}"
  lxc_remote image copy --quiet "lxd2:${sum}" local: --copy-aliases --public
  lxc_remote image info localhost:testimage
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2:
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum:0:12}" lxd2:
  lxc_remote image delete "lxd2:${sum}"

  # test a private image
  lxc_remote image copy --quiet "localhost:${sum}" lxd2:
  lxc_remote image delete "localhost:${sum}"
  lxc_remote init --quiet "lxd2:${sum}" localhost:c1
  lxc_remote delete localhost:c1

  lxc_remote image alias create localhost:testimage "${sum}"

  # test remote publish
  lxc_remote init --quiet testimage pub
  lxc_remote publish --quiet pub lxd2: --alias bar --public a=b
  lxc_remote image show lxd2:bar | grep -F "a: b"
  lxc_remote image show lxd2:bar | grep -xF "public: true"
  fingerprint="$(lxc image list -f csv -c F lxd2:bar)"
  ! lxc_remote image show bar || false
  lxc_remote delete pub

  # test spawn from public server
  lxc_remote remote add lxd2-public "${LXD2_ADDR}" --public --accept-certificate
  lxc_remote init --quiet lxd2-public:bar pub
  lxc_remote image delete lxd2:bar
  lxc_remote delete pub
  lxc_remote image delete "${fingerprint}"

  # Double launch to test if the image downloads only once.
  lxc_remote init --quiet localhost:testimage lxd2:c1 &
  C1PID=$!

  lxc_remote init --quiet localhost:testimage lxd2:c2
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
  lxc_remote image list local: | grep -wF testimage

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

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --mode=push
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -xF 'public: false'
  ! lxc_remote image show lxd2:foo || false
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --mode=push --copy-aliases --public
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -xF 'public: true'
  lxc_remote image show lxd2:foo
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --mode=push --copy-aliases --alias=bar
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:foo
  lxc_remote image show lxd2:bar
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --mode=relay
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -xF 'public: false'
  ! lxc_remote image show lxd2:foo || false
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --mode=relay --copy-aliases --public
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:"${sum}" | grep -xF 'public: true'
  lxc_remote image show lxd2:foo
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --mode=relay --copy-aliases --alias=bar
  lxc_remote image show lxd2:"${sum}"
  lxc_remote image show lxd2:foo
  lxc_remote image show lxd2:bar
  lxc_remote image delete "lxd2:${sum}"

  # Test image copy between projects
  lxc_remote project create lxd2:foo
  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --target-project foo
  lxc_remote image show lxd2:"${sum}" --project foo
  lxc_remote image delete "lxd2:${sum}" --project foo
  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --target-project foo --mode=push
  lxc_remote image show lxd2:"${sum}" --project foo
  lxc_remote image delete "lxd2:${sum}" --project foo
  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --target-project foo --mode=relay
  lxc_remote image show lxd2:"${sum}" --project foo
  lxc_remote image delete "lxd2:${sum}" --project foo
  lxc_remote project delete lxd2:foo

  # Test image copy with --profile option
  lxc_remote profile create lxd2:foo
  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --profile foo
  lxc_remote image show lxd2:"${sum}" | grep -xF -- '- foo'
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --profile foo --mode=push
  lxc_remote image show lxd2:"${sum}" | grep -xF -- '- foo'
  lxc_remote image delete "lxd2:${sum}"

  lxc_remote image copy --quiet "localhost:${sum}" lxd2: --profile foo --mode=relay
  lxc_remote image show lxd2:"${sum}" | grep -xF -- '- foo'
  lxc_remote image delete "lxd2:${sum}"
  lxc_remote profile delete lxd2:foo

  lxc_remote image copy --quiet localhost:testimage lxd2: --alias bar
  # Get the `cached` and `aliases` fields for the image `bar` in lxd2
  cached=$(lxc_remote image info lxd2:bar | awk '/^Cached/ { print $2 }')
  alias=$(lxc_remote image info lxd2:bar | grep -xF -A 1 "Aliases:" | tail -n1 | awk '{print $2}')

  # Check that image is not cached
  [ "${cached}" = "no" ]
  # Check that the alias is correct
  [ "${alias}" = "bar" ]

  # Now, lets delete the image and observe that when its downloaded implicitly as part of an instance create,
  # the image becomes `cached` and has no alias.
  fingerprint=$(lxc_remote image info lxd2:bar | awk '/^Fingerprint/ { print $2 }')
  lxc_remote image delete lxd2:bar
  lxc_remote init --quiet localhost:testimage lxd2:c1
  cached=$(lxc_remote image info "lxd2:${fingerprint}" | awk '/^Cached/ { print $2 }')
  # The `cached` field should be set to `yes` since the image was implicitly downloaded by the instance create operation
  [ "${cached}" = "yes" ]
  # There should be no alias for the image
  [ "$(lxc_remote image list "lxd2:${fingerprint}" -f csv -c l || echo fail)" = "" ]

  # Finally, lets copy the remote image explicitly to the local server with an alias like we did before
  lxc_remote image copy --quiet localhost:testimage lxd2: --alias bar
  cached=$(lxc_remote image info lxd2:bar | awk '/^Cached/ { print $2 }')
  alias=$(lxc_remote image info lxd2:bar | grep -xF -A 1 "Aliases:" | tail -n1 | awk '{print $2}')
  # The `cached` field should be set to `no` since the image was explicitly copied.
  [ "${cached}" = "no" ]
  # The alias should be set to `bar`.
  [ "${alias}" = "bar" ]

  lxc_remote image alias delete localhost:foo

  lxc_remote image delete localhost:testimage
  lxc_remote remote remove lxd2
  lxc_remote remote remove lxd2-public

  kill_lxd "$LXD2_DIR"
}
