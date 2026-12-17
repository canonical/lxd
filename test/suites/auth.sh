test_authorization() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"
  tls_user_fingerprint="$(lxc config trust list --format json | jq --exit-status --raw-output '.[0].fingerprint')"

  ### GROUP MANAGEMENT ###
  lxc auth group create test-group

  # Invalid entity types
  ! lxc auth group permission add test-group not_an_entity_type admin || false
  ! lxc auth group permission add test-group not_an_entity_type not_an_entity_name admin || false

  # Entity types with no entitlements
  ! lxc auth group permission add test-group container fake_name can_view || false # No entitlements defined for containers (use instance).
  ! lxc auth group permission add test-group instance_backup fake_name can_view || false # No entitlements defined for instance backups (use can_manage_backups on parent instance).
  ! lxc auth group permission add test-group instance_snapshot fake_name can_view || false # No entitlements defined for instance snapshots (use can_manage_snapshots on parent instance).
  ! lxc auth group permission add test-group node fake_name can_view || false # No entitlements defined for cluster members (use server entitlements).
  ! lxc auth group permission add test-group operation fake_name can_view || false # No entitlements defined for operations (use operation secrets).
  ! lxc auth group permission add test-group storage_volume_backup fake_name can_view || false # No entitlements defined for storage volume backups (use can_manage_backups on parent volume).
  ! lxc auth group permission add test-group storage_volume_snapshot fake_name can_view || false # No entitlements defined for storage volume snapshots (use can_manage_snapshots on parent volume).
  ! lxc auth group permission add test-group warning fake_name can_view || false # No entitlements defined for warnings (may contain sensitive data, use server level entitlements).
  ! lxc auth group permission add test-group cluster_group fake_name can_view || false # No entitlements defined for cluster groups (use server entitlements).

  # Server permissions
  lxc auth group permission add test-group server admin # Valid
  lxc auth group permission remove test-group server admin # Valid
  ! lxc auth group permission remove test-group server admin || false # Permission already removed
  ! lxc auth group permission add test-group server not_a_server_entitlement || false # Invalid entitlement

  # Certificate permissions.
  ! lxc auth group permission add test-group certificate notacertificate can_view || false # Not found
  lxc auth group permission add test-group certificate "${tls_user_fingerprint}" can_view # Valid
  lxc auth group permission remove test-group certificate "${tls_user_fingerprint}" can_view
  ! lxc auth group permission remove test-group certificate "${tls_user_fingerprint}" can_view || false # Already removed
  ! lxc auth group permission add test-group identity "tls/${tls_user_fingerprint}" can_view || false # The certificate is not an identity, it is a certificate.

  # Project permissions.
  ! lxc auth group permission add test-group project not-found operator || false # Not found
  lxc auth group permission add test-group project default operator # Valid
  lxc auth group permission remove test-group project default operator # Valid
  ! lxc auth group permission remove test-group project default operator || false # Already removed
  ! lxc auth group permission add test-group project default not_a_project_entitlement || false # Invalid entitlement

  # Instance permissions.
  ! lxc auth group permission add test-group instance c1 can_exec project=default || false # Not found
  lxc init --empty c1

  # Cannot grant can_view on the instance while the project cannot be viewed.
  [ "$("${_LXC}" auth group permission add test-group instance c1 can_view project=default 2>&1 >/dev/null)" = 'Error: Entitlement "can_view" on entity type "instance" references "/1.0/projects/default", but the entity cannot be viewed by the group' ]
  lxc auth group permission add test-group project default can_view

  # Cannot grant can_exec without can_view on the instance.
  [ "$("${_LXC}" auth group permission add test-group instance c1 can_exec project=default 2>&1 >/dev/null)" = 'Error: Entitlement "can_exec" on entity type "instance" references "/1.0/instances/c1?project=default", but the entity cannot be viewed by the group' ]
  lxc auth group permission add test-group instance c1 can_view project=default # Valid
  lxc auth group permission add test-group instance c1 can_exec project=default # Valid

  # Cannot remove can_view from instance while can_exec is still granted
  [ "$("${_LXC}" auth group permission remove test-group instance c1 can_view project=default 2>&1 >/dev/null)" = 'Error: Entitlement "can_exec" on entity type "instance" references "/1.0/instances/c1?project=default", but the entity cannot be viewed by the group' ]
  lxc auth group permission remove test-group instance c1 can_exec project=default # Valid
  ! lxc auth group permission remove test-group instance c1 can_exec project=default || false # Already removed
  ! lxc auth group permission add test-group instance c1 not_an_instance_entitlement project=default || false # Invalid entitlement

  # Cannot removed can_view on the project while can_view is still granted on the instance.
  [ "$("${_LXC}" auth group permission remove test-group project default can_view 2>&1 >/dev/null)" = 'Error: Entitlement "can_view" on entity type "instance" references "/1.0/projects/default", but the entity cannot be viewed by the group' ]
  lxc auth group permission remove test-group instance c1 can_view project=default # Valid
  lxc auth group permission remove test-group project default can_view # Valid

  # Instance snapshot permissions, these are not valid because permissions can only be granted on the parent instance.
  lxc snapshot c1 c1-snap
  ! lxc auth group permission add test-group instance_snapshot c1-snap can_view || false
  ! lxc auth group permission add test-group instance_snapshot c1-snap can_edit || false
  ! lxc auth group permission add test-group instance_snapshot c1-snap can_delete || false

  # Storage volume permissions.
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"
  lxc storage volume create "${pool_name}" vol1
  ! lxc auth group permission add test-group storage_volume vol1 can_manage_backups || false # No project, pool, or volume type
  ! lxc auth group permission add test-group storage_volume vol1 can_manage_backups project=default pool="${pool_name}" type=custom || false # Cannot view default project
  lxc auth group permission add test-group project default viewer # Use the viewer role here to assert that validation works with computed relations too.
  lxc auth group permission add test-group storage_volume vol1 can_manage_backups project=default pool="${pool_name}" type=custom # Valid
  lxc auth group permission remove test-group storage_volume vol1 can_manage_backups project=default pool="${pool_name}" type=custom # Valid
  ! lxc auth group permission remove test-group storage_volume vol1 can_manage_backups project=default pool="${pool_name}" type=custom || false # Already removed
  ! lxc auth group permission remove test-group storage_volume vol1 not_a_storage_volume_entitlement project=default pool="${pool_name}" type=custom || false # Invalid entitlement
  lxc auth group permission remove test-group project default viewer

  # Storage volume snapshot permissions, these are not valid because permissions can only be granted on the parent volume.
  lxc storage volume snapshot "${pool_name}" vol1 vol1-snap
  ! lxc auth group permission add test-group storage_volume_snapshot vol1-snap can_view project=default pool="${pool_name}" type=custom || false
  ! lxc auth group permission add test-group storage_volume_snapshot vol1-snap can_edit project=default pool="${pool_name}" type=custom || false
  ! lxc auth group permission add test-group storage_volume_snapshot vol1-snap can_delete project=default pool="${pool_name}" type=custom || false

  lxc storage volume delete "${pool_name}" vol1

  # Test permission is removed automatically when instance is removed.
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group instance c1 can_edit project=default # Valid
  lxc rm c1 --force
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM auth_groups_permissions WHERE entitlement = 'can_edit'")" = 0 ] # Permission should be removed when instance is removed.
  lxc auth group permission remove test-group project default can_view

  # Network permissions
  ! lxc auth group permission add test-group network n1 can_view project=default || false # Not found
  lxc network create n1 ipv4.address=none ipv6.address=none
  ! lxc auth group permission add test-group network n1 can_view || false # No project
  ! lxc auth group permission add test-group network n1 can_view project=default || false # Cannot view default project
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group network n1 can_view project=default # Valid
  lxc auth group permission remove test-group network n1 can_view project=default # Valid
  ! lxc auth group permission remove test-group network n1 can_view project=default || false # Already removed
  ! lxc auth group permission add test-group network n1 not_a_network_entitlement project=default || false # Invalid entitlement
  lxc auth group permission remove test-group project default can_view
  lxc network rm n1

  ### BUILT-IN ADMINS GROUP ###
  admins_group="admins"
  admins_url="/1.0/auth/groups/${admins_group}"
  server_admin_permission='{"entity_type": "server", "url": "/1.0", "entitlement": "admin"}'
  project_operator_permission='{"entity_type": "project", "url": "/1.0/projects/default", "entitlement": "operator"}'

  sub_test "The admins group is seeded with the server admin permission and is immutable"
  lxc query "${admins_url}" | jq --exit-status ".permissions == [${server_admin_permission}]"
  [ "$("${_LXC}" query -X POST "${admins_url}" -d '{"name": "not-admins"}' 2>&1 >/dev/null)" = 'Error: The admins group cannot be renamed' ]
  [ "$("${_LXC}" query -X DELETE "${admins_url}" 2>&1 >/dev/null)" = 'Error: The admins group cannot be deleted' ]

  # Even a no-op update is rejected while the group holds the server admin permission.
  [ "$("${_LXC}" query -X PUT "${admins_url}" -d "{\"permissions\": [${server_admin_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group cannot be modified' ]
  [ "$("${_LXC}" query -X PUT "${admins_url}" -d "{\"description\": \"Not allowed\", \"permissions\": [${server_admin_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group cannot be modified' ]
  [ "$("${_LXC}" query -X PATCH "${admins_url}" -d "{\"permissions\": [${project_operator_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group cannot be modified' ]
  lxc query "${admins_url}" | jq --exit-status ".permissions == [${server_admin_permission}]"

  sub_test "The admins group can be granted the server admin permission if it does not have it"
  # Simulate an installation that was upgraded from a LXD version that did not seed the admins group permissions.
  lxd sql global "DELETE FROM auth_groups_permissions WHERE auth_group_id = (SELECT id FROM auth_groups WHERE name = '${admins_group}')"
  lxc query "${admins_url}" | jq --exit-status '.permissions == []'

  # Only the server admin permission (and nothing else) may be granted.
  [ "$("${_LXC}" query -X PUT "${admins_url}" -d '{"permissions": []}' 2>&1 >/dev/null)" = 'Error: The admins group can only be granted the server admin permission' ]
  [ "$("${_LXC}" query -X PUT "${admins_url}" -d "{\"permissions\": [${project_operator_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group can only be granted the server admin permission' ]
  [ "$("${_LXC}" query -X PUT "${admins_url}" -d "{\"permissions\": [${server_admin_permission}, ${project_operator_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group can only be granted the server admin permission' ]
  [ "$("${_LXC}" query -X PATCH "${admins_url}" -d "{\"permissions\": [${project_operator_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group can only be granted the server admin permission' ]
  lxc query "${admins_url}" | jq --exit-status '.permissions == []'

  # PATCH with exactly the server admin permission is allowed, and makes the group immutable again.
  lxc query -X PATCH "${admins_url}" -d "{\"permissions\": [${server_admin_permission}]}"
  lxc query "${admins_url}" | jq --exit-status ".permissions == [${server_admin_permission}]"
  [ "$("${_LXC}" query -X PATCH "${admins_url}" -d "{\"permissions\": [${server_admin_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group cannot be modified' ]

  # PUT with exactly the server admin permission is allowed too.
  lxd sql global "DELETE FROM auth_groups_permissions WHERE auth_group_id = (SELECT id FROM auth_groups WHERE name = '${admins_group}')"
  lxc query -X PUT "${admins_url}" -d "{\"permissions\": [${server_admin_permission}]}"
  lxc query "${admins_url}" | jq --exit-status ".permissions == [${server_admin_permission}]"
  [ "$("${_LXC}" query -X PUT "${admins_url}" -d "{\"permissions\": [${server_admin_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group cannot be modified' ]

  sub_test "The admins group can only be created with no permissions or the server admin permission"
  # Simulate an installation that was upgraded from a LXD version that predates the built-in admins group.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM auth_groups WHERE name = '${admins_group}'"
  [ "$("${_LXC}" query -X POST /1.0/auth/groups -d "{\"name\": \"${admins_group}\", \"permissions\": [${project_operator_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group can only be granted the server admin permission' ]
  [ "$("${_LXC}" query -X POST /1.0/auth/groups -d "{\"name\": \"${admins_group}\", \"permissions\": [${server_admin_permission}, ${project_operator_permission}]}" 2>&1 >/dev/null)" = 'Error: The admins group can only be granted the server admin permission' ]

  # Creating the group without permissions is allowed, it can then be granted the server admin permission.
  lxc auth group create "${admins_group}"
  lxc query "${admins_url}" | jq --exit-status '.permissions == []'
  lxc query -X PUT "${admins_url}" -d "{\"permissions\": [${server_admin_permission}]}"
  lxc query "${admins_url}" | jq --exit-status ".permissions == [${server_admin_permission}]"

  # Creating the group with exactly the server admin permission is allowed.
  lxd sql global "PRAGMA foreign_keys=ON; DELETE FROM auth_groups WHERE name = '${admins_group}'"
  lxc query -X POST /1.0/auth/groups -d "{\"name\": \"${admins_group}\", \"description\": \"Server administrators\", \"permissions\": [${server_admin_permission}]}"
  lxc query "${admins_url}" | jq --exit-status ".permissions == [${server_admin_permission}]"
  lxc query "${admins_url}" | jq --exit-status '.description == "Server administrators"'

  ### IDENTITY MANAGEMENT ###
  lxc config trust show "${tls_user_fingerprint}"
  ! lxc auth identity group add "tls/${tls_user_fingerprint}" test-group || false # TLS identities cannot be added to groups (yet).

  spawn_oidc
  oidc_issuer="http://127.0.0.1:$(< "${TEST_DIR}/oidc.port")/"
  lxc config set "oidc.issuer=${oidc_issuer}" "oidc.client.id=device"

  set_oidc test-user test-user@example.com
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc

  ! lxc auth identity group add oidc/test-user@example.com not-found || false # Group not found
  [ "$(my_curl -X PUT -H 'Content-Type: application/json' --data '{"groups":["test-group","not-found1","not-found2"]}' "https://${LXD_ADDR}/1.0/auth/identities/oidc/test-user@example.com" | jq --exit-status --raw-output '.error')" = 'One or more groups were not found: "not-found1", "not-found2"' ] # Groups not found error (only contains the groups that were not found).
  lxc auth identity group add oidc/test-user@example.com test-group # Valid
  lxc auth identity group remove oidc/test-user@example.com test-group
  lxc query /1.0/auth/identities/oidc/test-user@example.com | jq --exit-status '.groups == []'
  lxc auth identity group add oidc/test-user@example.com test-group

  # Test certificate chain handling with trust tokens and authentication.
  sub_test "TLS identity certificate chain handling during onboarding and authentication"

  # 1. Generate an untrusted client leaf and an arbitrary target certificate.
  gen_cert_and_key "chain_leaf"
  gen_cert_and_key "chain_target"

  # shellcheck disable=SC2153
  leaf_fingerprint="$(cert_fingerprint "${LXD_CONF}/chain_leaf.crt")"
  target_fingerprint="$(cert_fingerprint "${LXD_CONF}/chain_target.crt")"

  # Build a multi-certificate chain: [leaf, target].
  cat "${LXD_CONF}/chain_leaf.crt" "${LXD_CONF}/chain_target.crt" > "${TEST_DIR}/chain_injected.pem"

  # 2. Issue a TLS identity trust token.
  chain_token="$(lxc auth identity create tls/chain-user --quiet --group test-group)"

  # 3. Attempt onboarding using the multi-certificate chain.
  # The client proves ownership of chain_leaf.key during the TLS handshake.
  curl -k -s \
    --cert "${TEST_DIR}/chain_injected.pem" \
    --key "${LXD_CONF}/chain_leaf.key" \
    -X POST \
    -H "Content-Type: application/json" \
    --data "{\"trust_token\": \"${chain_token}\"}" \
    "https://${LXD_ADDR}/1.0/auth/identities/tls" | jq --exit-status '.type == "sync" and .status_code == 200'

  # 4. Assert that the activated identity matches the LEAF certificate, NOT the injected secondary certificate.
  lxc auth identity list --format csv --columns atnig | grep -xF "tls,Client certificate,chain-user,${leaf_fingerprint},test-group"
  ! lxc auth identity list --format csv | grep -F "${target_fingerprint}" || false

  # 5. Assert that the client presenting the chain signed by chain_leaf.key is now authenticated.
  curl -k -s \
    --cert "${TEST_DIR}/chain_injected.pem" \
    --key "${LXD_CONF}/chain_leaf.key" \
    "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'

  # 6. Assert that a client using chain_target.key is NOT authenticated (it was never trusted).
  curl -k -s \
    --cert "${LXD_CONF}/chain_target.crt" \
    --key "${LXD_CONF}/chain_target.key" \
    "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  # 7. Assert that an untrusted leaf bundling an already trusted certificate cannot authenticate.
  # An attacker generates their own keypair and bundles the newly trusted 'chain_leaf.crt' into their chain.
  gen_cert_and_key "untrusted_attacker"
  cat "${LXD_CONF}/untrusted_attacker.crt" "${LXD_CONF}/chain_leaf.crt" > "${TEST_DIR}/spoofed_chain.pem"

  curl -k -s \
    --cert "${TEST_DIR}/spoofed_chain.pem" \
    --key "${LXD_CONF}/untrusted_attacker.key" \
    "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  # Clean up identity and temporary certificates.
  lxc auth identity delete "tls/${leaf_fingerprint}"
  rm "${TEST_DIR}/chain_injected.pem" "${TEST_DIR}/spoofed_chain.pem"
  rm "${LXD_CONF}"/{chain_leaf,chain_target,untrusted_attacker}.{crt,key}

  # Cannot create identities that are not tls
  ! lxc auth identity create oidc/jane.doe@example.com || false
  ! lxc auth identity create foo/bar || false

  # Get a token
  tls_identity_token="$(lxc auth identity create tls/test-user --quiet --group test-group)"
  LXD_CONF2=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF2}" gen_cert_and_key "client"

  echo "==> Check that empty client name is not allowed for creating certificate add token."
  LXD_CONF="${LXD_CONF2}" my_curl -X POST -H 'Content-Type: application/json' "https://${LXD_ADDR}/1.0/certificates" --data '{"token": true, "type": "client"}' | jq --exit-status --raw-output '.error == "Client name must not be empty"'

  # Cannot use the token with the certificates API and the correct error is returned.
  LXD_CONF="${LXD_CONF2}" my_curl -X POST -H 'Content-Type: application/json' "https://${LXD_ADDR}/1.0/certificates" --data '{"trust_token": "'"${tls_identity_token}"'"}' | jq --exit-status --raw-output '.error == "Failed during search for certificate add token operation: TLS Identity token detected (you must update your client)"'

  # Can use the token with remote add command.
  LXD_CONF="${LXD_CONF2}" lxc remote add tls "${tls_identity_token}"
  LXD_CONF="${LXD_CONF2}" lxc_remote query tls:/1.0 | jq --exit-status '.auth == "trusted"'

  # Check a token cannot be used when expired
  lxc config set core.remote_token_expiry=1S
  tls_identity_token2="$(lxc auth identity create tls/test-user2 --quiet)"
  sleep 1.1
  LXD_CONF3=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF3}" gen_cert_and_key "client"
  ! LXD_CONF="${LXD_CONF3}" lxc remote add tls "${tls_identity_token2}" || false

  # The token was used, so the pending identity should be deleted.
  [ "$(lxc auth identity list --format csv | grep -cF 'pending')" = 0 ]

  # Check token prune task works
  lxc auth identity create tls/test-user2 --quiet
  [ "$(lxc auth identity list --format csv | grep -cF 'pending')" = 1 ]
  sleep 2 # Wait for token to expire (expiry is still set to 1 second)
  lxc query --request POST /internal/testing/prune-tokens
  [ "$(lxc auth identity list --format csv | grep -cF 'pending')" = 0 ]

  # Check users have been added to the group.
  tls_identity_fingerprint="$(cert_fingerprint "${LXD_CONF2}/client.crt")"
  lxc auth identity list --format csv | grep -F 'oidc,OIDC client," ",test-user@example.com,test-group'
  lxc auth identity list --format csv | grep -F "tls,Client certificate,test-user,${tls_identity_fingerprint},test-group"

  # Test bearer token.
  #
  # LXC reads bearer tokens from the LXD_AUTH_BEARER_TOKEN environment variable. When set, it takes
  # precedence over TLS auth, which lets us reuse the same test flow across scenarios.
  #
  # To test bearer auth, we still need a non-unix remote (lxc will not respect bearer token over unix socket).
  # Therefore, we add a remote using a TLS identity, then supply LXD_AUTH_BEARER_TOKEN for the actual calls so
  # bearer is used.
  LXD_CONF4=$(mktemp -d -p "${TEST_DIR}" XXX)
  tls_bearer_remote_token="$(lxc auth identity create tls/bearer-remote-user --quiet --group test-group)"
  LXD_CONF="${LXD_CONF4}" lxc remote add bearer "${tls_bearer_remote_token}"
  LXD_CONF="${LXD_CONF4}" lxc_remote query bearer:/1.0 | jq --exit-status '.auth == "trusted"'
  lxc auth identity create bearer/test-user --group test-group
  bearer_identity_id="$(lxc auth identity show bearer/test-user | grep "^id:" | cut -d' ' -f2)"
  bearer_identity_token="$(lxc auth identity token issue bearer/test-user --quiet)"

  # Test `lxc auth identity info`
  expectedOIDCInfo='authentication_method: oidc
type: OIDC client
id: test-user@example.com
name: '"'"' '"'"'
groups:
- test-group
tls_certificate: ""
effective_groups:
- test-group
effective_permissions: []
fine_grained: true'

  [ "$(lxc auth identity info oidc:)" = "${expectedOIDCInfo}" ]

  expectedTLSInfo="authentication_method: tls
type: Client certificate
id: ${tls_identity_fingerprint}
name: test-user
groups:
- test-group
tls_certificate: |
$(awk '{printf "  %s\n", $0}' "${LXD_CONF2}/client.crt")
effective_groups:
- test-group
effective_permissions: []
fine_grained: true"

  # Compare result without certificate expiry, which is non-deterministic.
  currentIdentity="$(LXD_CONF="${LXD_CONF2}" lxc auth identity info tls:)"
  [ "$(printf '%s\n' "${currentIdentity}" | sed '/^expires_at: /d')" = "${expectedTLSInfo}" ]

  # Ensure the expiration date in response has valid format ("YYYY-MM-DDThh:mm:ssZ").
  certExpiresAt="$(printf '%s\n' "${currentIdentity}" | sed -n 's/^expires_at: //p')"
  [[ "${certExpiresAt}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]

  # The certificate expiry is derived from the presented peer certificate for the current identity, but from the
  # stored certificate when the identity is shown. Both describe the same certificate, so their expiry must match.
  [ "$(date -u -d "$(lxc query "/1.0/auth/identities/tls/${tls_identity_fingerprint}" | jq --exit-status --raw-output '.expires_at')" +%s)" = "$(date -u -d "${certExpiresAt}" +%s)" ]

  expectedBearerInfo="authentication_method: bearer
type: Client token bearer
id: ${bearer_identity_id}
name: test-user
groups:
- test-group
tls_certificate: \"\"
effective_groups:
- test-group
effective_permissions: []
fine_grained: true"

  # When bearer token is passed using environment variable, it will take precedence over the OIDC/TLS
  # authentication, however, we need HTTPS remote to get the identity info. We simply reuse the remote
  # used for testing TLS authentication.
  currentIdentity="$(LXD_CONF="${LXD_CONF4}" LXD_AUTH_BEARER_TOKEN="${bearer_identity_token}" lxc auth identity info bearer:)"

  # Compare result without token expiry, which is non-deterministic.
  [ "$(printf '%s\n' "${currentIdentity}" | sed '/^expires_at: /d')" = "${expectedBearerInfo}" ]

  # Ensure the expiration date in response has valid format ("YYYY-MM-DDThh:mm:ssZ").
  tokenExpiresAt="$(printf '%s\n' "${currentIdentity}" | sed -n 's/^expires_at: //p')"
  [[ "${tokenExpiresAt}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]

  # Identity permissions.
  ! lxc auth group permission add test-group identity test-user@example.com can_view || false # Missing authentication method
  lxc auth group permission add test-group identity oidc/test-user@example.com can_view # Valid
  lxc auth group permission remove test-group identity oidc/test-user@example.com can_view
  ! lxc auth group permission remove test-group identity oidc/test-user@example.com can_view || false # Already removed

  ! lxc auth group permission add test-group identity "${tls_identity_fingerprint}" can_view || false # Missing authentication method
  lxc auth group permission add test-group identity "tls/${tls_identity_fingerprint}" can_view # Valid
  lxc auth group permission remove test-group identity "tls/${tls_identity_fingerprint}" can_view
  ! lxc auth group permission remove test-group identity "tls/${tls_identity_fingerprint}" can_view || false # Already removed

  lxc auth identity create tls/tmp
  pending_identity_id="$(lxc auth identity list --format csv | grep -F 'Client certificate (pending)' | cut -d, -f4)"
  ! lxc auth group permission add test-group identity "${pending_identity_id}" can_view || false # Missing authentication method
  lxc auth group permission add test-group identity "tls/${pending_identity_id}" can_view # Valid
  lxc auth group permission remove test-group identity "tls/${pending_identity_id}" can_view
  ! lxc auth group permission remove test-group identity "tls/${pending_identity_id}" can_view || false # Already removed
  lxc auth identity delete tls/tmp

  lxc auth identity create devlxd/tmp
  # A newly created DevLXD bearer identity is pending until a token is issued.
  [ "$(lxc auth identity show devlxd/tmp | sed -n 's/^type: //p')" = "DevLXD token bearer (pending)" ]
  devlxd_identity_id="$(lxc auth identity show devlxd/tmp | grep "^id:" | cut -d' ' -f2)"
  ! lxc auth group permission add test-group identity "${devlxd_identity_id}" can_view || false # Missing authentication method
  lxc auth group permission add test-group identity "devlxd/${devlxd_identity_id}" can_view # Valid
  lxc auth group permission remove test-group identity "devlxd/${devlxd_identity_id}" can_view
  ! lxc auth group permission remove test-group identity "devlxd/${devlxd_identity_id}" can_view || false # Already removed
  lxc auth identity delete devlxd/tmp

  lxc auth identity create bearer/tmp
  tmp_bearer_identity_id="$(lxc auth identity show bearer/tmp | grep "^id:" | cut -d' ' -f2)"
  ! lxc auth group permission add test-group identity "${tmp_bearer_identity_id}" can_view || false # Missing authentication method
  lxc auth group permission add test-group identity "bearer/${tmp_bearer_identity_id}" can_view # Valid
  lxc auth group permission remove test-group identity "bearer/${tmp_bearer_identity_id}" can_view
  ! lxc auth group permission remove test-group identity "bearer/${tmp_bearer_identity_id}" can_view || false # Already removed
  lxc auth identity delete bearer/tmp

  # Ensure bearer token can be used to authenticate with main LXD API.
  # Use curl instead of lxc to ensure API interaction is correct.
  lxc auth identity create bearer/tmp
  tmp_bearer_identity_id="$(lxc auth identity show bearer/tmp | grep "^id:" | cut -d' ' -f2)"

  # A bearer identity with no issued token is pending and has no expiry to report.
  [ "$(lxc auth identity show bearer/tmp | sed -n 's/^type: //p')" = "Client token bearer (pending)" ]
  lxc query "/1.0/auth/identities/bearer/${tmp_bearer_identity_id}" | jq --exit-status '.expires_at == null'

  # Pruning expired tokens must not remove a pending bearer identity, which holds no token and is waiting for one
  # to be issued, unlike a pending TLS identity whose token secret expires.
  lxc query --request POST /internal/testing/prune-tokens
  [ "$(lxc auth identity show bearer/tmp | sed -n 's/^type: //p')" = "Client token bearer (pending)" ]

  tmp_bearer_identity_token="$(lxc auth identity token issue bearer/tmp --quiet)"

  # Issuing a token promotes the identity from pending to its active type.
  [ "$(lxc auth identity show bearer/tmp | sed -n 's/^type: //p')" = "Client token bearer" ]

  # Once a token is issued, the identity reports its expiry when shown, not only via the current identity endpoint.
  # The reported expiry must match the "exp" claim of the issued token exactly, so that the identity and the token
  # it was issued cannot describe different expiries.
  tmp_bearer_token_payload="$(printf '%s' "${tmp_bearer_identity_token}" | cut -d. -f2 | base64 -d 2>/dev/null || true)"
  tmp_bearer_token_exp="$(jq --exit-status --raw-output '.exp' <<< "${tmp_bearer_token_payload}")"
  tmp_bearer_listed_expiry="$(lxc query "/1.0/auth/identities/bearer/${tmp_bearer_identity_id}" | jq --exit-status --raw-output '.expires_at')"
  [ "$(date -u -d "${tmp_bearer_listed_expiry}" +%s)" = "${tmp_bearer_token_exp}" ]

  # The expiry is also reported when listing identities recursively.
  tmp_bearer_recursive_expiry="$(lxc query "/1.0/auth/identities/bearer?recursion=1" | jq --exit-status --raw-output --arg id "${tmp_bearer_identity_id}" '.[] | select(.id == $id) | .expires_at')"
  [ "$(date -u -d "${tmp_bearer_recursive_expiry}" +%s)" = "${tmp_bearer_token_exp}" ]

  curl -s -k -H "Authorization: Bearer ${tmp_bearer_identity_token}" "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'
  curl -s -k -H "Authorization: Bearer ${tmp_bearer_identity_token}" "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth_user_method == "bearer"'
  curl -s -k -H "Authorization: Bearer ${tmp_bearer_identity_token}" "https://${LXD_ADDR}/1.0" | jq --exit-status --arg id "${tmp_bearer_identity_id}" '.metadata.auth_user_name == $id'

  # Check that bearer token revocation works.
  lxc auth identity token revoke bearer/tmp
  curl -s -k -H "Authorization: Bearer ${tmp_bearer_identity_token}" "https://${LXD_ADDR}/1.0" | jq --exit-status '.error_code == 403'

  # Revoking the token demotes the identity back to its pending type and clears the reported expiry, so that a
  # revoked token is not advertised as still valid.
  [ "$(lxc auth identity show bearer/tmp | sed -n 's/^type: //p')" = "Client token bearer (pending)" ]
  lxc query "/1.0/auth/identities/bearer/${tmp_bearer_identity_id}" | jq --exit-status '.expires_at == null'

  # An identity that was demoted to pending by a revocation must also survive token pruning.
  lxc query --request POST /internal/testing/prune-tokens
  [ "$(lxc auth identity show bearer/tmp | sed -n 's/^type: //p')" = "Client token bearer (pending)" ]

  lxc auth identity delete bearer/tmp

  # Ensure DevLXD token cannot be used to authenticate with main LXD API.
  lxc auth identity create devlxd/tmp
  devlxd_identity_token="$(lxc auth identity token issue devlxd/tmp --quiet)"
  # Issuing a token promotes the DevLXD identity to its active type.
  [ "$(lxc auth identity show devlxd/tmp | sed -n 's/^type: //p')" = "DevLXD token bearer" ]
  curl -s -k -H "Authorization: Bearer ${devlxd_identity_token}" "https://${LXD_ADDR}/1.0" | jq --exit-status '.error_code == 403'
  lxc auth identity delete devlxd/tmp

  ### IDENTITY PROVIDER GROUP MANAGEMENT ###
  lxc auth identity-provider-group create test-idp-group
  ! lxc auth identity-provider-group group add test-idp-group not-found || false # Group not found
  lxc auth identity-provider-group group add test-idp-group test-group
  lxc auth identity-provider-group group remove test-idp-group test-group
  ! lxc auth identity-provider-group group remove test-idp-group test-group || false # Group not mapped

  # Check effective groups in recursive identity listing include IdP-mapped groups.
  lxc auth group create test-idp-mapped-group
  lxc auth identity-provider-group group add test-idp-group test-idp-mapped-group
  lxd sql global "UPDATE identities SET metadata = json_set(metadata, '\$.identity_provider_groups', json('[\"test-idp-group\"]')) WHERE auth_method = 2 AND identifier = 'test-user@example.com'"
  lxc query /1.0/auth/identities?recursion=2 | jq --exit-status '
    any(.[]; .authentication_method == "oidc" and .id == "test-user@example.com" and (.effective_groups | sort) == ["test-group", "test-idp-mapped-group"])
  '
  lxc query /1.0/auth/identities/oidc/test-user@example.com/state | jq --exit-status '
    .effective_groups | sort == ["test-group", "test-idp-mapped-group"]
  '

  output="$(lxc auth identity show oidc/test-user@example.com)"
  echo "$output" | grep -q "effective_groups:"
  echo "$output" | grep -q "test-group"
  echo "$output" | grep -q "test-idp-mapped-group"

  lxc auth identity-provider-group group remove test-idp-group test-idp-mapped-group
  lxc auth group delete test-idp-mapped-group

  ### PERMISSION INSPECTION ###
  list_output="$(lxc auth permission list --format csv)"

  # grep for some easily grepable things.
  echo "${list_output}" | grep -Fq 'identity,/1.0/auth/identities/oidc/test-user@example.com,"can_delete,can_edit,can_view"'
  echo "${list_output}" | grep -Fq 'group,/1.0/auth/groups/test-group,"can_delete,can_edit,can_view"'
  echo "${list_output}" | grep -Fq 'identity_provider_group,/1.0/auth/identity-provider-groups/test-idp-group,"can_delete,can_edit,can_view"'
  echo "${list_output}" | grep -Fq 'image_alias,/1.0/images/aliases/testimage?project=default,"can_delete,can_edit,can_view"'
  echo "${list_output}" | grep -Fq 'profile,/1.0/profiles/default?project=default,"can_delete,can_edit,can_view"'
  echo "${list_output}" | grep -Fq 'project,/1.0/projects/default,"can_create_image_aliases,can_create_images,can_create_instances,..."'

  list_output="$(lxc auth permission list entity_type=server --format csv --max-entitlements 0)"
  echo "${list_output}" | grep -Fq 'server,/1.0,"admin:(admins),can_create_cluster_links,can_create_groups,can_create_identities,can_create_identity_provider_groups,can_create_image_registries,can_create_projects,can_create_storage_pools,can_delete_cluster_links,can_delete_groups,can_delete_identities,can_delete_identity_provider_groups,can_delete_image_registries,can_delete_projects,can_delete_storage_pools,can_edit,can_edit_cluster_links,can_edit_groups,can_edit_identities,can_edit_identity_provider_groups,can_edit_image_registries,can_edit_projects,can_edit_storage_pools,can_override_cluster_target_restriction,can_view_cluster_links,can_view_events,can_view_groups,can_view_identities,can_view_identity_provider_groups,can_view_image_registries,can_view_metrics,can_view_operations,can_view_permissions,can_view_projects,can_view_resources,can_view_unmanaged_networks,can_view_warnings,permission_manager,project_manager,storage_pool_manager,viewer"'

  list_output="$(lxc auth permission list entity_type=project --format csv --max-entitlements 0)"
  echo "${list_output}" | grep -Fq 'project,/1.0/projects/default,"can_create_image_aliases,can_create_images,can_create_instances,can_create_network_acls,can_create_network_zones,can_create_networks,can_create_placement_groups,can_create_profiles,can_create_replicators,can_create_storage_buckets,can_create_storage_volumes,can_delete,can_delete_image_aliases,can_delete_images,can_delete_instances,can_delete_network_acls,can_delete_network_zones,can_delete_networks,can_delete_placement_groups,can_delete_profiles,can_delete_replicators,can_delete_storage_buckets,can_delete_storage_volumes,can_edit,can_edit_image_aliases,can_edit_images,can_edit_instances,can_edit_network_acls,can_edit_network_zones,can_edit_networks,can_edit_placement_groups,can_edit_profiles,can_edit_replicators,can_edit_storage_buckets,can_edit_storage_volumes,can_operate_instances,can_view,can_view_events,can_view_image_aliases,can_view_images,can_view_instances,can_view_metrics,can_view_network_acls,can_view_network_zones,can_view_networks,can_view_operations,can_view_placement_groups,can_view_profiles,can_view_replicators,can_view_storage_buckets,can_view_storage_volumes,image_alias_manager,image_manager,instance_manager,network_acl_manager,network_manager,network_zone_manager,operator,placement_group_manager,profile_manager,replicator_manager,storage_bucket_manager,storage_volume_manager,viewer"'

  # Test max entitlements flag doesn't apply to entitlements that are assigned.
  lxc auth group permission add test-group server viewer
  lxc auth group permission add test-group server project_manager
  list_output="$(lxc auth permission list entity_type=server --format csv)"
  echo "${list_output}" | grep -Fq 'server,/1.0,"admin:(admins),project_manager:(test-group),viewer:(test-group),can_create_cluster_links,can_create_groups,can_create_identities,..."'

  # Remove existing group permissions before testing fine-grained auth.
  lxc auth group permission remove test-group server viewer
  lxc auth group permission remove test-group server project_manager

  LXD_CONF="${LXD_CONF2}" events_filtering

  # Check storage pool used-by URLs
  storage_pool_used_by "oidc"
  LXD_CONF="${LXD_CONF2}" storage_pool_used_by "tls"
  LXD_CONF="${LXD_CONF4}" LXD_AUTH_BEARER_TOKEN="${bearer_identity_token}" storage_pool_used_by "bearer"

  # Check network used-by URLs
  network_used_by "oidc"
  LXD_CONF="${LXD_CONF2}" network_used_by "tls"
  LXD_CONF="${LXD_CONF4}" LXD_AUTH_BEARER_TOKEN="${bearer_identity_token}" network_used_by "bearer"

  # Perform access checks
  fine_grained_authorization "oidc"
  LXD_CONF="${LXD_CONF2}" fine_grained_authorization "tls"
  LXD_CONF="${LXD_CONF4}" LXD_AUTH_BEARER_TOKEN="${bearer_identity_token}" fine_grained_authorization "bearer"

  # Perform access check compatibility with project feature flags
  auth_project_features "oidc"
  LXD_CONF="${LXD_CONF2}" auth_project_features "tls"
  LXD_CONF="${LXD_CONF4}" LXD_AUTH_BEARER_TOKEN="${bearer_identity_token}" auth_project_features "bearer"

  # Entitlement enrichment
  entities_enrichment_with_entitlements

  # Access checks with project specific networks.
  auth_ovn "oidc"
  LXD_CONF="${LXD_CONF2}" auth_ovn "tls"
  LXD_CONF="${LXD_CONF4}" LXD_AUTH_BEARER_TOKEN="${bearer_identity_token}" auth_ovn "bearer"

  # The OIDC identity should be able to delete themselves without any permissions.
  lxc auth identity group remove oidc/test-user@example.com test-group
  lxc_remote auth identity info oidc: | grep -F 'effective_permissions: []'
  lxc_remote auth identity delete oidc:oidc/test-user@example.com
  ! lxc auth identity list --format csv | grep -F 'test-user@example.com' || false

  # When the OIDC identity re-authenticates they should reappear in the database
  lxc_remote query oidc:/1.0 | jq --exit-status '.auth == "trusted"'
  lxc auth identity list --format csv | grep -F 'test-user@example.com'
  lxc_remote auth identity info oidc: | grep -F 'effective_permissions: []'

  # The OIDC identity cannot see or delete the TLS identity.
  ! lxc_remote auth identity show "oidc:tls/${tls_identity_fingerprint}" || false
  ! lxc_remote auth identity delete "oidc:tls/${tls_identity_fingerprint}" || false

  # The OIDC identity, when added to a group that can edit the TLS identity, cannot change group membership for the
  # TLS identity unless it is able to see all of the groups that the TLS identity is a member of.
  lxc auth group create tls-identity-editors
  lxc auth group permission add tls-identity-editors identity "tls/${tls_identity_fingerprint}" can_view
  lxc auth group permission add tls-identity-editors identity "tls/${tls_identity_fingerprint}" can_edit
  lxc auth identity group add oidc/test-user@example.com tls-identity-editors
  ! lxc_remote auth identity group add "oidc:tls/${tls_identity_fingerprint}" tls-identity-editors || false
  lxc auth group permission add tls-identity-editors group test-group can_view
  lxc_remote auth identity group add "oidc:tls/${tls_identity_fingerprint}" tls-identity-editors
  lxc auth group delete tls-identity-editors

  sub_test "Only server can_edit can delete or replace TLS identities while core.trust_ca_certificates is enabled"

  # A CA-signed certificate that is not in the trust store authenticates as an unrestricted PKI client while
  # core.trust_ca_certificates is enabled, so deleting or replacing a TLS identity grants its holder admin access
  # (GHSA-q3xj-r9qq-p638).
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "victim"
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "victim-new"
  victim_new_cert="$(jq --exit-status --null-input --arg cert "$(< "${TEST_DIR}/victim-new.crt")" '{tls_certificate: $cert}')"
  lxc auth identity create tls/victim "${TEST_DIR}/victim.crt"
  lxc auth identity create tls/victim-pending
  lxc auth group create identity-managers
  lxc auth group permission add identity-managers server can_delete_identities
  lxc auth group permission add identity-managers server can_edit_identities
  lxc auth identity group add "tls/${tls_identity_fingerprint}" identity-managers
  lxc config set core.trust_ca_certificates true

  # Permission to delete or edit identities is not enough.
  ! LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete tls:tls/victim || false
  ! LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete tls:tls/victim-pending || false
  ! LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete "tls:tls/${tls_identity_fingerprint}" || false
  ! LXD_CONF="${LXD_CONF2}" lxc_remote query -X PATCH tls:/1.0/auth/identities/tls/victim --data "${victim_new_cert}" || false
  lxc auth identity list --format csv | grep -F "$(cert_fingerprint "${TEST_DIR}/victim.crt")"
  lxc auth identity list --format csv | grep -F victim-pending

  # Permission to edit the server configuration is enough.
  lxc auth group permission add identity-managers server can_edit
  LXD_CONF="${LXD_CONF2}" lxc_remote query -X PATCH tls:/1.0/auth/identities/tls/victim --data "${victim_new_cert}"
  lxc auth identity list --format csv | grep -F "$(cert_fingerprint "${TEST_DIR}/victim-new.crt")"
  LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete tls:tls/victim
  LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete tls:tls/victim-pending
  lxc auth group permission remove identity-managers server can_edit

  # With core.trust_ca_certificates disabled, permission to delete identities is enough again.
  lxc config unset core.trust_ca_certificates
  lxc auth identity create tls/victim "${TEST_DIR}/victim.crt"
  LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete tls:tls/victim
  ! lxc auth identity list --format csv | grep -F "$(cert_fingerprint "${TEST_DIR}/victim.crt")" || false
  lxc auth group delete identity-managers

  # Send an incomplete request body that the handler waits for after the access check passed.
  local slow_body_out
  slow_body_out="$(mktemp -p "${TEST_DIR}" XXX)"
  printf 'PUT /1.0/auth/identities/tls/test-user HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 4096\r\n\r\n{' "${LXD_ADDR}" | openssl s_client -quiet -connect "${LXD_ADDR}" -cert "${LXD_CONF2}/client.crt" -key "${LXD_CONF2}/client.key" > "${slow_body_out}" 2>&1 &
  local slow_body_pid=$!
  sleep 1
  kill -0 "${slow_body_pid}"

  # The TLS identity can see and delete itself
  LXD_CONF="${LXD_CONF2}" lxc_remote auth identity list tls: --format csv | grep -wF "${tls_identity_fingerprint}"
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM certificates WHERE fingerprint = '${tls_identity_fingerprint}'")" = 1 ]
  LXD_CONF="${LXD_CONF2}" lxc_remote auth identity delete "tls:tls/${tls_identity_fingerprint}"
  ! lxc auth identity list --format csv | grep -F "${tls_identity_fingerprint}" || false
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM certificates WHERE fingerprint = '${tls_identity_fingerprint}'")" = 0 ]

  sub_test "Verify a request of a TLS identity is closed while it sends the body when the identity is deleted"
  tls_stream_wait_closed "${slow_body_pid}"
  ! grep -F 'HTTP/1.1' "${slow_body_out}" || false

  # The TLS identity is not trusted after deletion.
  LXD_CONF="${LXD_CONF2}" lxc_remote query tls:/1.0 | jq --exit-status '.auth == "untrusted"'

  # Check that a pending TLS identity can be added to groups.
  lxc auth identity create tls/foobar
  lxc auth identity group add tls/foobar test-group
  lxc auth identity delete tls/foobar

  # Check a TLS identity can update their own certificate.
  # First create a new TLS identity and add it to test-group
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "user4"
  lxc auth identity create tls/test-user4 "${TEST_DIR}/user4.crt"
  lxc auth identity group add tls/test-user4 test-group
  user4_crt="$(awk '{printf "%s\\n", $0}' "${TEST_DIR}/user4.crt")"

  # Create another certificate to update to
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "user5"
  user5_crt="$(awk '{printf "%s\\n", $0}' "${TEST_DIR}/user5.crt")"

  # We're using my_curl because the lxc wrapper function splits the --data argument on the spaces between "BEGIN CERTIFICATE" and lxc query returns a usage error.
  # We could use lxc edit as it accepts stdin input, but replacing the certificate in the yaml was quite complicated.

  # This asserts that test-user4 cannot change their own group membership
  LXD_CONF="${TEST_DIR}" CERTNAME="user4" my_curl "https://${LXD_ADDR}/1.0/auth/identities/tls/test-user4" -X PUT -H 'Content-Type: application/json' --data '{"tls_certificate":"'"${user5_crt}"'"}' | jq --exit-status '.error_code == 403'

  # This asserts that test-user4 can change their own certificate as long as the groups are unchanged
  LXD_CONF="${TEST_DIR}" CERTNAME="user4" my_curl "https://${LXD_ADDR}/1.0/auth/identities/tls/test-user4" -X PUT -H 'Content-Type: application/json' --data '{"tls_certificate":"'"${user5_crt}"'", "groups":["test-group"]}' | jq --exit-status '.status_code == 200'

  # The original certificate is untrusted after the update
  LXD_CONF="${TEST_DIR}" CERTNAME="user4" my_curl "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  # The new certificate is trusted after the update
  LXD_CONF="${TEST_DIR}" CERTNAME="user5" my_curl "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'

  # Do the same tests with patch. test-user4 cannot change their group membership
  LXD_CONF="${TEST_DIR}" CERTNAME="user5" my_curl "https://${LXD_ADDR}/1.0/auth/identities/tls/test-user4" -X PATCH -H 'Content-Type: application/json' --data '{"tls_certificate":"'"${user4_crt}"'", "groups":["new-group"]}' | jq --exit-status '.error_code == 403'

  # Change the certificate back to the original, using patch. Here no groups are in the request, only the certificate.
  LXD_CONF="${TEST_DIR}" CERTNAME="user5" my_curl "https://${LXD_ADDR}/1.0/auth/identities/tls/test-user4" -X PATCH -H 'Content-Type: application/json' --data '{"tls_certificate":"'"${user4_crt}"'"}' | jq --exit-status '.status_code == 200'

  # The previous certificate is untrusted and the reverted certificate is trusted again
  LXD_CONF="${TEST_DIR}" CERTNAME="user5" my_curl "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'
  LXD_CONF="${TEST_DIR}" CERTNAME="user4" my_curl "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "trusted"'

  # Check that an unrestricted client certificate is not fine grained.
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "unrestricted"
  unrestricted_fingerprint_short="$(cert_fingerprint "${TEST_DIR}/unrestricted.crt" | head -c12)"
  lxc config trust add "${TEST_DIR}/unrestricted.crt"
  lxc config trust show "${unrestricted_fingerprint_short}" | grep -xF "restricted: false"
  LXD_CONF="${TEST_DIR}" CERTNAME=unrestricted my_curl -X GET "https://${LXD_ADDR}/1.0/auth/identities/current" | jq --exit-status '.metadata.fine_grained == false'
  lxc config trust remove "${unrestricted_fingerprint_short}"

  # Check that it is not possible to send a certificate in the request body to update an OIDC or bearer identity.
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "user6"
  user6_cert="$(awk '{printf "%s\\n", $0}' "${TEST_DIR}/user6.crt")"
  lxc auth identity create devlxd/test-bearer

  # As an admin
  ! lxc query -X PUT /1.0/auth/identities/bearer/test-bearer -d "{\"tls_certificate\":\"${user6_cert}\",\"name\":\" \",\"identifier\":\"test-user@example.com\"}" || false
  [ "$("${_LXC}" query -X PUT /1.0/auth/identities/bearer/test-bearer -d "{\"tls_certificate\":\"${user6_cert}\",\"name\":\" \",\"identifier\":\"test-user@example.com\"}"  2>&1 >/dev/null)" = 'Error: Cannot update certificate for identities of type "DevLXD token bearer (pending)"' ]
  ! lxc query -X PATCH /1.0/auth/identities/bearer/test-bearer -d "{\"tls_certificate\":\"${user6_cert}\"}" || false
  [ "$("${_LXC}" query -X PATCH /1.0/auth/identities/bearer/test-bearer -d "{\"tls_certificate\":\"${user6_cert}\"}" 2>&1 >/dev/null)" = 'Error: Cannot update certificate for identities of type "DevLXD token bearer (pending)"' ]
  ! lxc query -X PUT /1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\",\"name\":\" \",\"identifier\":\"test-user@example.com\"}" || false
  [ "$("${_LXC}" query -X PUT /1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\",\"name\":\" \",\"identifier\":\"test-user@example.com\"}"  2>&1 >/dev/null)" = 'Error: Cannot update certificate for identities of type "OIDC client"' ]
  ! lxc query -X PATCH /1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\"}" || false
  [ "$("${_LXC}" query -X PATCH /1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\"}" 2>&1 >/dev/null)" = 'Error: Cannot update certificate for identities of type "OIDC client"' ]

  # Or the OIDC identity (can't test the bearer identity as they can't authenticate to the main API yet)
  ! lxc query -X PUT oidc:/1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\",\"name\":\" \",\"identifier\":\"test-user@example.com\"}" || false
  [ "$("${_LXC}" query -X PUT oidc:/1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\",\"name\":\" \",\"identifier\":\"test-user@example.com\"}"  2>&1 >/dev/null)" = 'Error: Forbidden' ]
  ! lxc query -X PATCH oidc:/1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\"}" || false
  [ "$("${_LXC}" query -X PATCH oidc:/1.0/auth/identities/oidc/test-user@example.com -d "{\"tls_certificate\":\"${user6_cert}\"}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]

  # Make sure the TLS identity cannot be created from a peer certificate when authenticated using a bearer token.
  # This can only be performed by the initial UI identity (bearer identities should send a certificate in the request body).
  lxc auth identity create bearer/tmp
  lxc auth identity group add bearer/tmp admins
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "user7"
  tmp_bearer_identity_token="$(lxc auth identity token issue bearer/tmp --quiet)"

  my_curl -s --cert "${TEST_DIR}/user7.crt" --key "${TEST_DIR}/user7.key" "https://${LXD_ADDR}/1.0/auth/identities/tls" -H "Authorization: Bearer ${tmp_bearer_identity_token}" -d '{"name":"peer-tls-cert", "groups":["admins"]}' | jq --exit-status '.error_code == 400 and .error == "Must provide a certificate"'
  my_curl -s --cert "${TEST_DIR}/user7.crt" --key "${TEST_DIR}/user7.key" "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  lxc auth identity delete bearer/test-user
  lxc auth identity delete bearer/tmp
  lxc auth identity delete tls/bearer-remote-user
  lxc auth identity group add oidc/test-user@example.com test-group

  # Cleanup
  lxc auth group delete test-group
  lxc auth identity-provider-group delete test-idp-group
  lxc auth identity delete oidc/test-user@example.com
  lxc remote remove oidc
  rm -r "${LXD_CONF2}"
  rm -r "${LXD_CONF3}"
  rm -r "${LXD_CONF4}"
  rm "${TEST_DIR}"/unrestricted.{crt,key}
  rm "${TEST_DIR}"/user{4,5,6,7}.{crt,key}
  lxc config set core.remote_token_expiry="" oidc.issuer="" oidc.client.id=""
  kill_oidc
}

events_filtering() {
  monfile="${TEST_DIR}/monitor-out.jsonl"

  # Monitor as fine-grained identity with no permissions.
  lxc remote switch tls
  lxc_monitor_start "${monfile}" --all-projects --format json
  monitor_pid="${LXC_MONITOR_PID}"
  lxc remote switch local

  # Create an image via unix socket, then kill the monitor process.
  lxc profile create p1
  kill_go_proc "${monitor_pid}" || true

  # The file should be empty.
  [ "$(cat "${monfile}" || echo fail)" = "" ]
  rm "${monfile}"
  lxc profile delete p1

  # Monitor as fine-grained identity with can_view_events in the default project.
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_view_events
  lxc remote switch tls
  lxc_monitor_start "${monfile}" --all-projects --format json
  monitor_pid="${LXC_MONITOR_PID}"
  lxc remote switch local

  # Create a profile via unix socket, then kill the monitor process.
  lxc profile create p1
  kill_go_proc "${monitor_pid}" || true

  # The file should contain a single "profile-created" lifecycle event because the identity that is monitoring
  # has can_view_events, but is not the same caller that started the operation.
  jq --exit-status --slurp 'length == 1 and .[0].type == "lifecycle" and .[0].metadata.action == "profile-created"' "${monfile}"
  lxc profile delete p1
  rm "${monfile}"
  lxc auth group permission remove test-group project default can_view_events

  # Monitor as fine-grained identity that creates the profile with minimal permissions.
  lxc auth group permission add test-group project default can_create_profiles
  lxc remote switch tls
  lxc_monitor_start "${monfile}" --all-projects --format json
  monitor_pid="${LXC_MONITOR_PID}"
  lxc remote switch local

  # Create a profile via the fine-grained identity, without view permissions.
  lxc profile create tls:p1
  kill_go_proc "${monitor_pid}" || true

  # The file should contain the lifecycle event, because the identity that is monitoring is the same identity that
  # created the profile.
  jq --exit-status --slurp 'any(.type == "lifecycle" and .metadata.action == "profile-created")' "${monfile}"
  lxc profile delete p1
  rm "${monfile}"
  lxc auth group permission remove test-group project default can_create_profiles
  lxc auth group permission remove test-group project default can_view
}

storage_pool_used_by() {
  remote="${1}"

  # test-group must have no permissions to start the test.
  lxc query /1.0/auth/groups/test-group | jq --exit-status '.permissions == []'

  # Allow the test group to view the default project so that entitlements can be granted against entities within it.
  lxc auth group permission add test-group project default can_view

  # Test storage pool used-by filtering
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"

  # Used-by list should have only the default profile, but in case of any leftover entries from previous tests get a
  # start size for the list and work against that.
  start_length=$(lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length')

  # Members of test-group have no permissions, so they should get an empty list.
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by == []'

  # Launch instance. Should appear in pool used-by list. Members of test-group still can't see anything.
  lxc init --empty c1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length+1))"
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by == []'

  # Allow members of test-group to view the instance. They should see it in the used-by list.
  lxc auth group permission add test-group instance c1 can_view project=default
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 1'


  # Take a snapshot. Used-by length should increase. Members of test-group should see the snapshot.
  lxc snapshot c1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length+2))"
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 2'

  # Take another snapshot and check again. This is done because filtering used-by lists takes a slightly different code
  # path when it receives multiple URLs of the same entity type.
  lxc snapshot c1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length+3))"
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 3'

  # Perform the same checks with storage volume snapshots.
  lxc storage volume create "${pool_name}" vol1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length+4))"
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 3'

  lxc auth group permission add test-group storage_volume vol1 can_view project=default pool="${pool_name}" type=custom
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 4'

  lxc storage volume snapshot "${pool_name}" vol1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length+5))"
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 5'

  lxc storage volume snapshot "${pool_name}" vol1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length+6))"
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 6'

  # Remove can_view on the volume and check the volume and snapshots are no longer in the used-by list.
  lxc auth group permission remove test-group storage_volume vol1 can_view project=default pool="${pool_name}" type=custom
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by | length == 3'

  # Remove can_view on the instance and check the volume and snapshots are no longer in the used-by list.
  lxc auth group permission remove test-group instance c1 can_view project=default
  lxc_remote query "${remote}:/1.0/storage-pools/${pool_name}" | jq --exit-status '.used_by == []'

  # Clean up storage volume used-by tests.
  lxc auth group permission remove test-group project default can_view
  lxc delete c1 -f
  lxc storage volume delete "${pool_name}" vol1
  lxc query "/1.0/storage-pools/${pool_name}" | jq --exit-status ".used_by | length == $((start_length))"
}

network_used_by() {
  remote="${1}"

  # test-group must have no permissions to start the test.
  lxc query /1.0/auth/groups/test-group | jq --exit-status '.permissions == []'

  # Allow the test group to view the default project so that entitlements can be granted against entities within it.
  lxc auth group permission add test-group project default can_view

  # Test storage pool
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"

  # Test network for used-by filtering
  lxc network create n1 ipv4.address=none ipv6.address=none
  lxc auth group permission add test-group network n1 can_view project=default

  # Used-by list should be empty.
  lxc_remote query "${remote}:/1.0/networks/n1" | jq --exit-status '.used_by == []'

  # Launch instance. Should appear in networks used-by list. Members of test-group still can't see anything.
  lxc init --empty c1 --storage "${pool_name}" --network n1
  lxc query "/1.0/networks/n1" | jq --exit-status '.used_by | length == 1'
  lxc_remote query "${remote}:/1.0/networks/n1" | jq --exit-status '.used_by == []'

  # Allow members of test-group to view the instance. They should see it in the used-by list.
  lxc auth group permission add test-group instance c1 can_view project=default
  lxc_remote query "${remote}:/1.0/networks/n1" | jq --exit-status '.used_by | length == 1'

  # Launch instance in another project. Should appear in networks used-by list. Members of test-group still can't see anything.
  lxc project create foo
  lxc init --empty c2 --storage "${pool_name}" --network n1 --project=foo
  lxc query "/1.0/networks/n1" | jq --exit-status '.used_by | length == 2'
  lxc_remote query "${remote}:/1.0/networks/n1" | jq --exit-status '.used_by | length == 1'

  # Allow members of test-group to view the instance. They should see it in the used-by list.
  lxc auth group permission add test-group project foo can_view
  lxc auth group permission add test-group instance c2 can_view project=foo
  lxc_remote query "${remote}:/1.0/networks/n1" | jq --exit-status '.used_by | length == 2'

  # Clean up network used-by resources.
  lxc delete c1 -f
  lxc delete c2 --project foo -f
  lxc project delete foo
  lxc network delete n1
  lxc auth group permission remove test-group project default can_view
}

fine_grained_authorization() {
  # test-group must have no permissions to start the test.
  lxc query /1.0/auth/groups/test-group | jq --exit-status '.permissions == []'

  remote="${1}"

  echo "==> Checking permissions for member of group with no permissions..."
  user_is_not_server_admin "${remote}"
  user_is_not_server_operator "${remote}"
  user_is_not_project_manager "${remote}"
  user_is_not_project_operator "${remote}"

  # Project list will not fail but there will be no output.
  [ "$(lxc project list "${remote}:" -f csv || echo fail)" = "" ]
  ! lxc project show "${remote}:default" || false

  # Give the test-group the `admin` entitlement on entity type `server`.
  lxc auth group permission add test-group server admin

  echo "==> Checking permissions for member of group with admin entitlement on server..."
  user_is_server_admin "${remote}"
  user_is_server_operator "${remote}"
  user_can_edit_projects "${remote}"
  user_is_project_operator "${remote}"

  # Give the test-group the `project_manager` entitlement on entity type `server`.
  lxc auth group permission remove test-group server admin
  lxc auth group permission add test-group server project_manager

  echo "==> Checking permissions for member of group with project_manager entitlement on server..."
  user_is_not_server_admin "${remote}"
  user_is_server_operator "${remote}"
  user_can_edit_projects "${remote}"
  user_is_project_operator "${remote}"

  # Give the test-group the `operator` entitlement on the default project.
  lxc auth group permission remove test-group server project_manager
  lxc auth group permission add test-group project default operator

  echo "==> Checking permissions for member of group with operator entitlement on default project..."
  user_is_not_server_admin "${remote}"
  user_is_not_server_operator "${remote}"
  user_is_not_project_manager "${remote}"
  user_is_project_operator "${remote}"

  lxc auth group permission remove test-group project default operator

  # Can't create a permission for an instance that doesn't exist.
  ! lxc auth group permission add test-group instance user-foo user project=default || false

  # Create an instance for testing the `user` entitlement on entity type `instance`.
  lxc launch testimage user-foo

  # Change permission to "user" for instance "user-foo"
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group instance user-foo user project=default

  echo "==> Checking permissions for member of group with user entitlement on instance user-foo in default project..."
  user_is_instance_user "${remote}" user-foo # Pass instance name into test as we don't have permission to create one.
  lxc delete user-foo --force # Must clean this up now as subsequent tests assume a clean project.
  lxc auth group permission remove test-group project default can_view

  sub_test "NBD exports require can_connect_nbd"
  # Both NBD handlers reject a request without the NBD upgrade header before they load the snapshot or the volume.
  # That error therefore shows that the request passed the access check.
  lxc init --empty nbd-foo
  lxc snapshot nbd-foo snap0
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"
  lxc storage volume create "${pool_name}" nbd-vol --type=block size=1MiB

  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group instance nbd-foo can_view project=default
  lxc auth group permission add test-group storage_volume nbd-vol can_view project=default pool="${pool_name}" type=custom

  # The bitmap listing rejects a container snapshot after the access check, which can_view passes.
  [ "$(! "${_LXC}" query "${remote}:/1.0/instances/nbd-foo/snapshots/snap0/bitmaps" 2>&1 >/dev/null || echo fail)" = 'Error: Dirty bitmaps are not supported for containers' ]
  [ "$("${_LXC}" query "${remote}:/1.0/instances/nbd-foo/snapshots/snap0/nbd" 2>&1 >/dev/null)" = 'Error: Forbidden' ]
  [ "$("${_LXC}" query -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom/nbd-vol/nbd" 2>&1 >/dev/null)" = 'Error: Forbidden' ]

  lxc auth group permission add test-group instance nbd-foo can_connect_nbd project=default
  [ "$("${_LXC}" query "${remote}:/1.0/instances/nbd-foo/snapshots/snap0/nbd" 2>&1 >/dev/null)" = 'Error: Missing or invalid upgrade header' ]
  [ "$("${_LXC}" query -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom/nbd-vol/nbd" 2>&1 >/dev/null)" = 'Error: Forbidden' ]

  lxc auth group permission add test-group storage_volume nbd-vol can_connect_nbd project=default pool="${pool_name}" type=custom
  [ "$("${_LXC}" query -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom/nbd-vol/nbd" 2>&1 >/dev/null)" = 'Error: Missing or invalid upgrade header' ]

  lxc auth group permission remove test-group storage_volume nbd-vol can_connect_nbd project=default pool="${pool_name}" type=custom
  lxc auth group permission remove test-group storage_volume nbd-vol can_view project=default pool="${pool_name}" type=custom
  lxc auth group permission remove test-group instance nbd-foo can_connect_nbd project=default
  lxc auth group permission remove test-group instance nbd-foo can_view project=default
  lxc auth group permission remove test-group project default can_view
  lxc storage volume delete "${pool_name}" nbd-vol
  lxc delete nbd-foo

  sub_test "Instance copy requires source visibility"
  lxc init --empty copy-source
  lxc snapshot copy-source snap0

  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_create_instances

  ! lxc_remote query --wait -X POST "${remote}:/1.0/instances?project=default" -d '{"name":"copy-target","source":{"type":"copy","source":"copy-source","project":"default"}}' || false
  ! lxc_remote query --wait -X POST "${remote}:/1.0/instances?project=default" -d '{"name":"copy-target-snap","source":{"type":"copy","source":"copy-source/snap0","project":"default"}}' || false

  lxc auth group permission add test-group instance copy-source can_view project=default

  lxc_remote query --wait -X POST "${remote}:/1.0/instances?project=default" -d '{"name":"copy-target","source":{"type":"copy","source":"copy-source","project":"default"}}'
  lxc_remote query --wait -X POST "${remote}:/1.0/instances?project=default" -d '{"name":"copy-target-snap","source":{"type":"copy","source":"copy-source/snap0","project":"default"}}'

  lxc auth group permission remove test-group instance copy-source can_view project=default
  lxc auth group permission remove test-group project default can_create_instances
  lxc auth group permission remove test-group project default can_view
  lxc delete copy-target-snap copy-target copy-source

  sub_test "Storage volume copy requires source visibility"
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"
  lxc storage volume create "${pool_name}" copy-source-vol
  lxc storage volume snapshot "${pool_name}" copy-source-vol snap0

  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_create_storage_volumes

  # Without can_view on the source volume the copy is denied. This must hold both when the source type is
  # explicitly "copy" and when it is omitted, as an omitted source type is still treated as a copy.
  ! lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol","type":"custom","source":{"name":"copy-source-vol","type":"copy","pool":"'"${pool_name}"'","project":"default"}}' || false
  ! lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol-snap","type":"custom","source":{"name":"copy-source-vol/snap0","type":"copy","pool":"'"${pool_name}"'","project":"default"}}' || false
  ! lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol-notype","type":"custom","source":{"name":"copy-source-vol","pool":"'"${pool_name}"'","project":"default"}}' || false
  ! lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol-notype-snap","type":"custom","source":{"name":"copy-source-vol/snap0","pool":"'"${pool_name}"'","project":"default"}}' || false

  lxc auth group permission add test-group storage_volume copy-source-vol can_view project=default pool="${pool_name}" type=custom

  # With can_view on the source volume the copy succeeds, again for both the explicit and the omitted source type.
  lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol","type":"custom","source":{"name":"copy-source-vol","type":"copy","pool":"'"${pool_name}"'","project":"default"}}'
  lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol-snap","type":"custom","source":{"name":"copy-source-vol/snap0","type":"copy","pool":"'"${pool_name}"'","project":"default"}}'
  lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol-notype","type":"custom","source":{"name":"copy-source-vol","pool":"'"${pool_name}"'","project":"default"}}'
  lxc_remote query --wait -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom?project=default" -d '{"name":"copy-target-vol-notype-snap","type":"custom","source":{"name":"copy-source-vol/snap0","pool":"'"${pool_name}"'","project":"default"}}'

  lxc auth group permission remove test-group storage_volume copy-source-vol can_view project=default pool="${pool_name}" type=custom
  lxc auth group permission remove test-group project default can_create_storage_volumes
  lxc auth group permission remove test-group project default can_view
  lxc storage volume delete "${pool_name}" copy-target-vol-snap
  lxc storage volume delete "${pool_name}" copy-target-vol
  lxc storage volume delete "${pool_name}" copy-target-vol-notype-snap
  lxc storage volume delete "${pool_name}" copy-target-vol-notype
  lxc storage volume delete "${pool_name}" copy-source-vol

  sub_test "Instance refresh requires can_edit on the existing target"
  lxc init --empty refresh-source
  lxc init --empty refresh-target
  lxc snapshot refresh-target snap0

  # Send the target's own config and architecture so that only the permission check can refuse the refresh.
  refresh_config="$(lxc query /1.0/instances/refresh-target | jq --exit-status --compact-output '.config')"
  refresh_arch="$(lxc query /1.0/instances/refresh-target | jq --exit-status --raw-output '.architecture')"
  refresh_body='{"name":"refresh-target","config":'"${refresh_config}"',"source":{"type":"copy","source":"refresh-source","project":"default","refresh":true}}'
  refresh_start_body='{"name":"refresh-target","start":true,"config":'"${refresh_config}"',"source":{"type":"copy","source":"refresh-source","project":"default","refresh":true}}'
  refresh_migration_body='{"name":"refresh-target","architecture":"'"${refresh_arch}"'","config":'"${refresh_config}"',"source":{"type":"migration","mode":"push","refresh":true}}'
  refresh_live_body='{"name":"refresh-target","architecture":"'"${refresh_arch}"'","config":'"${refresh_config}"',"source":{"type":"migration","mode":"push","live":true,"refresh":true}}'

  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_create_instances
  lxc auth group permission add test-group instance refresh-source can_view project=default

  # Without permission on the target, a migration refresh is refused before any operation is created.
  [ "$("${_LXC}" query -X POST "${remote}:/1.0/instances?project=default" -d "${refresh_migration_body}" 2>&1 >/dev/null)" = 'Error: Not Found' ]

  # Viewing the target is not enough to refresh it, for either source type.
  lxc auth group permission add test-group instance refresh-target can_view project=default
  [ "$("${_LXC}" query --wait -X POST "${remote}:/1.0/instances?project=default" -d "${refresh_body}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]
  [ "$("${_LXC}" query -X POST "${remote}:/1.0/instances?project=default" -d "${refresh_migration_body}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]

  # The snapshot is still there, so the target was not refreshed.
  lxc query /1.0/instances/refresh-target/snapshots | jq --exit-status '. == ["/1.0/instances/refresh-target/snapshots/snap0"]'

  # A refresh towards an unused name is a plain create.
  lxc_remote query --wait -X POST "${remote}:/1.0/instances?project=default" -d '{"name":"refresh-new","source":{"type":"copy","source":"refresh-source","project":"default","refresh":true}}'
  lxc query /1.0/instances/refresh-new | jq --exit-status '.name == "refresh-new"'

  # With can_edit the refresh is allowed, but starting the target also needs can_update_state.
  lxc auth group permission add test-group instance refresh-target can_edit project=default
  [ "$("${_LXC}" query --wait -X POST "${remote}:/1.0/instances?project=default" -d "${refresh_start_body}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]

  # A live migration starts the target as well.
  [ "$("${_LXC}" query -X POST "${remote}:/1.0/instances?project=default" -d "${refresh_live_body}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]
  lxc query /1.0/instances/refresh-target/snapshots | jq --exit-status '. == ["/1.0/instances/refresh-target/snapshots/snap0"]'

  lxc_remote query --wait -X POST "${remote}:/1.0/instances?project=default" -d "${refresh_body}"
  lxc query /1.0/instances/refresh-target/snapshots | jq --exit-status '. == []'

  lxc auth group permission remove test-group instance refresh-target can_edit project=default
  lxc auth group permission remove test-group instance refresh-target can_view project=default
  lxc auth group permission remove test-group instance refresh-source can_view project=default
  lxc auth group permission remove test-group project default can_create_instances
  lxc auth group permission remove test-group project default can_view
  lxc delete refresh-new refresh-target refresh-source

  sub_test "Storage volume refresh requires can_edit on the existing target"
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"
  lxc storage volume create "${pool_name}" refresh-source-vol
  lxc storage volume create "${pool_name}" refresh-target-vol
  lxc storage volume snapshot "${pool_name}" refresh-target-vol snap0

  refresh_vol_url="/1.0/storage-pools/${pool_name}/volumes/custom?project=default"
  refresh_vol_body='{"name":"refresh-target-vol","type":"custom","source":{"name":"refresh-source-vol","type":"copy","pool":"'"${pool_name}"'","project":"default","refresh":true}}'
  refresh_vol_migration_body='{"name":"refresh-target-vol","type":"custom","source":{"type":"migration","mode":"push","refresh":true}}'

  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_create_storage_volumes
  lxc auth group permission add test-group storage_volume refresh-source-vol can_view project=default pool="${pool_name}" type=custom

  # Without permission on the target, a migration refresh is refused before any operation is created.
  [ "$("${_LXC}" query -X POST "${remote}:${refresh_vol_url}" -d "${refresh_vol_migration_body}" 2>&1 >/dev/null)" = 'Error: Not Found' ]

  # Viewing the target is not enough to refresh it, for either source type.
  lxc auth group permission add test-group storage_volume refresh-target-vol can_view project=default pool="${pool_name}" type=custom
  [ "$("${_LXC}" query --wait -X POST "${remote}:${refresh_vol_url}" -d "${refresh_vol_body}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]
  [ "$("${_LXC}" query -X POST "${remote}:${refresh_vol_url}" -d "${refresh_vol_migration_body}" 2>&1 >/dev/null)" = 'Error: Forbidden' ]
  lxc storage volume show "${pool_name}" refresh-target-vol/snap0

  # A refresh towards an unused name is a plain create.
  lxc_remote query --wait -X POST "${remote}:${refresh_vol_url}" -d '{"name":"refresh-new-vol","type":"custom","source":{"name":"refresh-source-vol","type":"copy","pool":"'"${pool_name}"'","project":"default","refresh":true}}'
  lxc storage volume show "${pool_name}" refresh-new-vol

  # With can_edit the refresh is allowed and removes the target-only snapshot.
  lxc auth group permission add test-group storage_volume refresh-target-vol can_edit project=default pool="${pool_name}" type=custom
  lxc_remote query --wait -X POST "${remote}:${refresh_vol_url}" -d "${refresh_vol_body}"
  if lxc storage volume show "${pool_name}" refresh-target-vol/snap0; then
    echo "ERROR: the allowed refresh left the target snapshot in place, so it did not run"
    exit 1
  fi

  lxc auth group permission remove test-group storage_volume refresh-target-vol can_edit project=default pool="${pool_name}" type=custom
  lxc auth group permission remove test-group storage_volume refresh-target-vol can_view project=default pool="${pool_name}" type=custom
  lxc auth group permission remove test-group storage_volume refresh-source-vol can_view project=default pool="${pool_name}" type=custom
  lxc auth group permission remove test-group project default can_create_storage_volumes
  lxc auth group permission remove test-group project default can_view
  lxc storage volume delete "${pool_name}" refresh-new-vol
  lxc storage volume delete "${pool_name}" refresh-target-vol
  lxc storage volume delete "${pool_name}" refresh-source-vol

  echo "==> Checking 'can_view_warnings' entitlement..."
  # Delete previous warnings
  lxc query --wait /1.0/warnings\?recursion=1 | jq --exit-status --raw-output '.[].uuid' | xargs -n1 lxc warning delete

  # Create a global warning (no node and no project)
  lxc query --wait -X POST -d '{"type_code": 0, "message": "authorization warning"}' /internal/testing/warnings

  # Check we are not able to view warnings currently
  ! lxc_remote warning list "${remote}:" || false

  # Add "can_view_warnings" permission to group.
  lxc auth group permission add test-group server can_view_warnings

  # Check we can view the warning we just created.
  lxc_remote query "${remote}:/1.0/warnings?recursion=1" | jq --exit-status --raw-output '[.[] | select(.last_message == "authorization warning")] | length == 1'

  lxc auth group permission remove test-group server can_view_warnings

  # Check we are only able to view public configuration.
  # Here we explicitly a setting that contains an actual password.
  lxc config set loki.auth.password bar

  # Authenticated user sees the clusters volatile.uuid plus public OIDC configuration.
  lxc_remote query "${remote}:/1.0" | jq --exit-status '.config."oidc.issuer" == "'"${oidc_issuer}"'" and .config."oidc.device.client.id" == "device" and (.config | length) == 3'

  # Untrusted caller only sees the public OIDC configuration.
  curl -k "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata | .config."oidc.issuer" == "'"${oidc_issuer}"'" and .config."oidc.device.client.id" == "device" and (.config | length) == 2' # Untrusted caller does not see volatile.uuid, but sees public OIDC config.

  # Check we are not able to set any server config currently.
  ! lxc_remote config set "${remote}:" loki.auth.password bar2 || false

  # Add "can_edit" permission to group.
  lxc auth group permission add test-group server can_edit

  # Check we can view the server's config.
  lxc_remote query "${remote}:/1.0" | jq --exit-status '.config."loki.auth.password" == "bar"'

  # Check we can modify the server's config.
  lxc_remote config set "${remote}:" loki.auth.password bar2

  lxc auth group permission remove test-group server can_edit
  lxc config unset loki.auth.password

  # Check we are not able to view any storage pool config currently.
  lxc storage create test-pool dir
  lxc storage set test-pool user.foo bar
  lxc_remote query "${remote}:/1.0/storage-pools/test-pool" | jq --exit-status '.config == null'
  lxc_remote query "${remote}:/1.0/storage-pools/test-pool" | jq --exit-status '.config."user.foo" == null'

  # Add "can_edit" permission to storage pool.
  lxc auth group permission add test-group storage_pool test-pool can_edit

  # Check we can view the storage pool's config.
  lxc_remote query "${remote}:/1.0/storage-pools/test-pool" | jq --exit-status '.config."user.foo" == "bar"'

  lxc auth group permission remove test-group storage_pool test-pool can_edit
  lxc storage delete test-pool
}

user_is_not_server_admin() {
  remote="${1}"

  # Can always see server info (type-bound public access https://openfga.dev/docs/modeling/public-access).
  lxc_remote info "${remote}:" > /dev/null

  # Cannot get any config.
  [ "$(lxc_remote config get "${remote}:" core.https_address || echo fail)" = "" ]

  # Cannot set any config.
  ! lxc_remote config set "${remote}:" core.proxy_https=https://example.com || false

  # Should still be able to list storage pools but not be able to see any storage pool config or delete.
  [ "$(lxc_remote storage list "${remote}:" -f csv | wc -l)" = 1 ]
  lxc_remote storage create test-pool dir
  ! lxc_remote storage set "${remote}:test-pool" rsync.compression=true || false
  ! lxc_remote storage show "${remote}:test-pool" | grep -F 'source:' || false
  ! lxc_remote storage delete "${remote}:test-pool" || false
  lxc_remote storage delete test-pool

  # Should not be able to create a storage pool.
  ! lxc_remote storage create "${remote}:test" dir || false

  # Should not be able to see certificates
  [ "$(lxc_remote config trust list "${remote}:" -f csv || echo fail)" = "" ]

  # Cannot edit certificates.
  fingerprint="$(lxc config trust list -f csv | cut -d, -f4)"
  ! lxc config trust show "${fingerprint}" | sed -e "s/restricted: false/restricted: true/" | lxc_remote config trust edit "${remote}:${fingerprint}" || false
}

user_is_not_server_operator() {
  remote="${1}"

  # Should not be able to create a project.
  ! lxc_remote project create "${remote}:new-project" || false
}

user_is_server_admin() {
  remote="${1}"

  # Should be able to see server config.
  lxc_remote info "${remote}:" | grep -F 'core.https_address'

  ## Should be able to add/remove certificates.
  # Create a temporary lxc config directory with some certs to test with.
  TMP_LXD_CONF=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${TMP_LXD_CONF}" gen_cert_and_key client
  tmp_cert_fingerprint="$(cert_fingerprint "${TMP_LXD_CONF}/client.crt")"

  # Can get a certificate add token as a server administrator.
  certificate_add_token="$(lxc_remote config trust add "${remote}:" --name test --quiet)"

  # The token works.
  # Make sure the join token is used during remote addition and the bearer token does not take precedence.
  LXD_AUTH_BEARER_TOKEN="" LXD_CONF="${TMP_LXD_CONF}" lxc_remote remote add test-remote "${certificate_add_token}"

  # Clean up test certificate and config dir.
  lxc_remote config trust remove "${remote}:${tmp_cert_fingerprint}"
  rm -r "${TMP_LXD_CONF}"

  ## Should be able to create/edit/delete a storage pool.
  lxc_remote storage create "${remote}:test-pool" dir
  lxc_remote storage set "${remote}:test-pool" rsync.compression=true
  lxc_remote storage show "${remote}:test-pool" | grep -F 'rsync.compression:'
  lxc_remote storage delete "${remote}:test-pool"

  # Should be able to view all managed and unmanaged networks
  host_networks="$(ip a | grep -P '^\d+:' | cut -d' ' -f2 | tr -d ':' | grep -vP '^veth.*' | sort)"
  lxd_networks="$(lxc_remote query "${remote}:/1.0/networks?recursion=1" | jq --exit-status --raw-output '.[].name' | sort)"
  [ "${host_networks}" = "${lxd_networks}" ]
}

user_is_server_operator() {
  remote="${1}"

  # Should be able to see projects.
  lxc_remote project list "${remote}:" -f csv | grep -wF "default"

  # Should be able to create/edit/delete a project.
  lxc_remote project create "${remote}:test-project"
  lxc_remote project show "${remote}:test-project" | sed -e 's/description: ""/description: "Test Project"/' | lxc_remote project edit "${remote}:test-project"
  lxc_remote project delete "${remote}:test-project"
}

user_can_edit_projects() {
  remote="${1}"

  lxc_remote project set "${remote}:default" user.foo bar
  lxc_remote project unset "${remote}:default" user.foo
}

user_is_not_project_manager() {
  remote="${1}"

  ! lxc_remote project set "${remote}:default" user.foo bar || false
  ! lxc_remote project unset "${remote}:default" user.foo || false
}

user_is_project_operator() {
  remote="${1}"

    # Should be able to create/edit/delete project level resources
    lxc_remote profile create "${remote}:test-profile"
    lxc_remote profile device add "${remote}:test-profile" eth0 none
    lxc_remote profile delete "${remote}:test-profile"
    lxc_remote network create "${remote}:test-network" ipv4.address=none ipv6.address=none
    lxc_remote network set "${remote}:test-network" bridge.mtu=1500
    lxc_remote network delete "${remote}:test-network"
    lxc_remote network acl create "${remote}:test-network-acl"
    lxc_remote network acl delete "${remote}:test-network-acl"
    lxc_remote network zone create "${remote}:test-network-zone"
    lxc_remote network zone delete "${remote}:test-network-zone"
    pool_name="$(lxc_remote storage list "${remote}:" -f csv | cut -d, -f1)"
    lxc_remote storage volume create "${remote}:${pool_name}" test-volume
    lxc_remote query "${remote}:/1.0/storage-volumes" | grep -F "/1.0/storage-pools/${pool_name}/volumes/custom/test-volume"
    lxc_remote query "${remote}:/1.0/storage-volumes/custom" | grep -F "/1.0/storage-pools/${pool_name}/volumes/custom/test-volume"

    # The NBD handlers check the upgrade header after the access check.
    [ "$("${_LXC}" query -X POST "${remote}:/1.0/storage-pools/${pool_name}/volumes/custom/test-volume/nbd" 2>&1 >/dev/null)" = 'Error: Missing or invalid upgrade header' ]
    lxc_remote storage volume delete "${remote}:${pool_name}" test-volume
    lxc_remote launch testimage "${remote}:operator-foo"
    lxc_remote exec "${remote}:operator-foo" -- echo "bar"
    [ "$("${_LXC}" query "${remote}:/1.0/instances/operator-foo/snapshots/snap0/nbd" 2>&1 >/dev/null)" = 'Error: Missing or invalid upgrade header' ]
    lxc_remote delete "${remote}:operator-foo" --force
}

user_is_not_project_operator() {
  remote="${1}"

  # Should not be able to see or create any instances.
  lxc_remote init --empty c1
  ! lxc_remote list "${remote}:" -f csv || false
  [ "$(lxc_remote list "${remote}:" -f csv --all-projects || echo fail)" = "" ]
  ! lxc_remote init --empty "${remote}:test-instance" || false
  lxc_remote delete c1

  # Should not be able to see network allocations.
  ! lxc_remote network list-allocations "${remote}:" -f csv || false
  [ "$(lxc_remote network list-allocations "${remote}:" --all-projects -f csv || echo fail)" = "" ]

  # Should not be able to see or create networks.
  ! lxc_remote network list "${remote}:" -f csv || false
  ! lxc_remote network create "${remote}:test-network" || false

  # Should not be able to see or create network ACLs.
  lxc_remote network acl create acl1
  ! lxc_remote network acl list "${remote}:" -f csv || false
  [ "$(lxc_remote network acl list "${remote}:" -f csv --all-projects || echo fail)" = "" ]
  ! lxc_remote network acl create "${remote}:test-acl" || false
  lxc_remote network acl delete acl1

  # Should not be able to see or create network zones.
  lxc_remote network zone create zone1
  ! lxc_remote network zone list "${remote}:" -f csv || false
  [ "$(lxc_remote network zone list "${remote}:" -f csv --all-projects || echo fail)" = "" ]
  ! lxc_remote network zone create "${remote}:test-zone" || false
  lxc_remote network zone delete zone1

  # Should not be able to see or create profiles.
  ! lxc_remote profile list "${remote}:" -f csv || false
  [ "$(lxc_remote profile list "${remote}:" -f csv --all-projects || echo fail)" = "" ]
  ! lxc_remote profile create "${remote}:test-profile" || false

  # Should not be able to see or create image aliases
  test_image_fingerprint="$(lxc_remote image info testimage | awk '/^Fingerprint/ {print $2}')"
  ! lxc_remote image alias list "${remote}:" -f csv || false
  ! lxc_remote image alias create "${remote}:testimage2" "${test_image_fingerprint}" || false

  # Should not be able to see or create storage pool volumes.
  pool_name="$(lxc_remote storage list "${remote}:" -f csv | cut -d, -f1)"
  lxc_remote storage volume create "${pool_name}" vol1
  ! lxc_remote storage volume list "${remote}:${pool_name}" -f csv || false
  [ "$(lxc_remote storage volume list "${remote}:${pool_name}" --all-projects -f csv || echo fail)" = "" ]
  ! lxc_remote storage volume list "${remote}:" -f csv || false
  [ "$(lxc_remote storage volume list "${remote}:" --all-projects -f csv || echo fail)" = "" ]
  ! lxc_remote storage volume create "${remote}:${pool_name}" test-volume || false
  lxc_remote storage volume delete "${pool_name}" vol1

  # Should not be able to see any operations.
  ! lxc_remote operation list "${remote}:" -f csv || false
  [ "$(lxc_remote operation list "${remote}:" --all-projects -f csv || echo fail)" = "" ]

  # Image list will still work but none will be shown because none are public.
  [ "$(lxc_remote image list "${remote}:" -f csv || echo fail)" = "" ]
  [ "$(lxc_remote image list "${remote}:" -f csv --all-projects || echo fail)" = "" ]

  # Image edit will fail. Note that this fails with "not found" because we fail to resolve the alias (image is not public
  # so it is not returned from the DB).
  ! lxc_remote image set-property "${remote}:testimage" requirements.secureboot true || false
  test_image_fingerprint_short="$(echo "${test_image_fingerprint}" | cut -c1-12)"
  ! lxc_remote image set-property "${remote}:${test_image_fingerprint_short}" requirements.secureboot true || false

  # Should be able to list public images.
  lxc_remote image show testimage | sed -e "s/public: false/public: true/" | lxc_remote image edit testimage
  lxc_remote image list "${remote}:" -f csv | grep -wF "${test_image_fingerprint_short}"
  lxc_remote image show testimage | sed -e "s/public: true/public: false/" | lxc_remote image edit testimage

  # Should be able to list and show built-in image registries, but not modify any.
  lxc image registry create foo url=https://www.example.com
  [ "$(lxc image registry list "${remote}:" -f csv | cut -d, -f1 | paste -sd, -)" = 'images,ubuntu,ubuntu-daily,ubuntu-minimal,ubuntu-minimal-daily' ]
  lxc image registry show "${remote}:images"
  ! lxc image registry show "${remote}:foo" || false
  ! lxc image registry set "${remote}:foo" url=https://foo.example.com || false
  lxc image registry delete foo
}

user_is_instance_user() {
  remote="${1}"
  instance_name="${2}"

  # Check we can still interact with the instance.
  touch "${TEST_DIR}/tmp"
  lxc_remote file push "${TEST_DIR}/tmp" "${remote}:${instance_name}/root/tmpfile.txt"
  lxc_remote exec "${remote}:${instance_name}" -- rm /root/tmpfile.txt
  rm "${TEST_DIR}/tmp"

  # The user entitlement grants can_connect_nbd on the instance.
  # The NBD handler checks the upgrade header after the access check.
  [ "$("${_LXC}" query "${remote}:/1.0/instances/${instance_name}/snapshots/snap0/nbd" 2>&1 >/dev/null)" = 'Error: Missing or invalid upgrade header' ]

  # We can't edit the instance though
  ! lxc_remote config set "${remote}:${instance_name}" user.fizz=buzz || false
}

auth_project_features() {
  ensure_import_testimage
  remote="${1}"

  # test-group must have no permissions to start the test.
  lxc query /1.0/auth/groups/test-group | jq --exit-status '.permissions == []'

  # Create project blah
  lxc project create blah

  # Validate view with no permissions
  [ "$(lxc_remote project list "${remote}:" --format csv || echo fail)" = "" ]

  # Allow operator permissions on project blah
  lxc auth group permission add test-group project blah operator

  # Confirm we can still view storage pools
  [ "$(lxc_remote storage list "${remote}:" --format csv | wc -l)" = 1 ]

  # Confirm we cannot view storage pool configuration
  pool_name="$(lxc_remote storage list "${remote}:" --format csv | cut -d, -f1)"
  [ "$(lxc_remote storage get "${remote}:${pool_name}" source || echo fail)" = "" ]

  # Validate restricted view
  ! lxc_remote project list "${remote}:" --format csv | grep -w ^default || false
  lxc_remote project list "${remote}:" --format csv | grep -w ^blah

  # Validate that the restricted caller cannot edit or delete the project.
  ! lxc_remote project set "${remote}:blah" user.foo=bar || false
  ! lxc_remote project delete "${remote}:blah" || false

  # Validate restricted caller cannot create projects.
  ! lxc_remote project create "${remote}:blah1" || false

  # Validate restricted caller cannot see resources in projects they do not have access to.
  ! lxc_remote list "${remote}:" --project default --format csv || false
  ! lxc_remote profile list "${remote}:" --project default --format csv || false
  [ "$(lxc_remote profile list "${remote}:" --all-projects --format csv)" = "blah,default,Default LXD profile for project blah,0" ]
  ! lxc_remote network list "${remote}:" --project default --format csv || false
  ! lxc_remote operation list "${remote}:" --project default --format csv || false
  ! lxc_remote network zone list "${remote}:" --project default --format csv || false
  [ "$(lxc_remote network zone list "${remote}:" --all-projects --format csv || echo fail)" = "" ]
  [ "$(lxc_remote network list "${remote}:" --all-projects --format csv || echo fail)" = "" ]
  [ "$(lxc_remote network acl list "${remote}:" --all-projects --format csv || echo fail)" = "" ]
  ! lxc_remote storage volume list "${remote}:${pool_name}" --project default --format csv || false
  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "${lxd_backend}" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    create_object_storage_pool s3
    ! lxc_remote storage bucket list "${remote}:s3" --project default --format csv || false
    [ "$(lxc_remote storage bucket list "${remote}:s3" --all-projects --format csv || echo fail)" = "" ]
  fi

  ### Validate images.
  test_image_fingerprint="$(lxc image info testimage --project default | awk '/^Fingerprint/ {print $2}')"

  # We can always list images, but there are no public images in the default project now, so the list should be empty.
  [ "$(lxc_remote image list "${remote}:" --project default --format csv || echo fail)" = "" ]
  # The list should also be empty when the --all-projects flag is set to true.
  [ "$(lxc_remote image list "${remote}:" --all-projects --format csv || echo fail)" = "" ]
  ! lxc_remote image show "${remote}:testimage" --project default || false

  # Set the image to public and ensure we can view it.
  lxc image show testimage --project default | sed -e "s/public: false/public: true/" | lxc image edit testimage --project default
  [ "$(lxc_remote image list "${remote}:" --project default --format csv | wc -l)" = 1 ] # --project flag set to default.
  [ "$(lxc_remote image list "${remote}:" --all-projects --format csv | wc -l)" = 1 ] # --all-projects flag set to true.
  lxc_remote image show "${remote}:testimage" --project default

  # Check we can export the public image:
  lxc image export "${remote}:testimage" "${TEST_DIR}/" --project default
  [ "${test_image_fingerprint}" = "$(sha256sum "${TEST_DIR}/${test_image_fingerprint}.tar"* | cut -d' ' -f1)" ]

  # While the image is public, copy it to the blah project and create an alias for it.
  lxc_remote image copy "${remote}:testimage" "${remote}:" --project default --target-project blah
  lxc_remote image alias create "${remote}:testimage" "${test_image_fingerprint}" --project blah

  # Restore privacy on the test image in the default project.
  lxc image show testimage --project default | sed -e "s/public: true/public: false/" | lxc image edit testimage --project default

  # Set up a profile in the blah project. Additionally ensures project operator can edit profiles.
  lxc profile show default | lxc_remote profile edit "${remote}:default" --project blah

  # Create an instance (using the test image copied from the default project while it was public).
  lxc_remote init testimage "${remote}:blah-instance" --project blah

  # Create a custom volume.
  lxc_remote storage volume create "${remote}:${pool_name}" blah-volume --project blah

  # The instance root volume is reported through the instance, so the used-by list holds one custom volume, one instance, one image, and one profile URL.
  [ "$(lxc_remote project list "${remote}:" --format csv | cut -d, -f9)" = "4" ]

  # Delete resources in project blah so that we can modify project features.
  lxc_remote delete "${remote}:blah-instance" --project blah
  lxc_remote storage volume delete "${remote}:${pool_name}" blah-volume --project blah
  lxc_remote image delete "${remote}:${test_image_fingerprint}" --project blah

  # Ensure we can create and view resources that are not enabled for the project (e.g. their effective project is
  # the default project).

  ### IMAGES (initial value is true for new projects)

  # Unset the images feature (the default is false).
  lxc project unset blah features.images

  # The test image in the default project *not* should be visible by default via project blah.
  ! lxc_remote image info "${remote}:${test_image_fingerprint}" --project blah || false
  ! lxc_remote image show "${remote}:${test_image_fingerprint}" --project blah || false
  test_image_fingerprint_short="$(echo "${test_image_fingerprint}" | cut -c1-12)"
  ! lxc_remote image list "${remote}:" --project blah | grep -F "${test_image_fingerprint_short}" || false

  # Make the images in the default project viewable to members of test-group
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_view_images

  # The test image in the default project should now be visible via project blah.
  lxc_remote image info "${remote}:${test_image_fingerprint}" --project blah
  lxc_remote image show "${remote}:${test_image_fingerprint}" --project blah
  lxc_remote image list "${remote}:" --project blah | grep -F "${test_image_fingerprint_short}"

  # Members of test-group can view it via project default.
  lxc_remote image info "${remote}:${test_image_fingerprint}" --project default
  lxc_remote image show "${remote}:${test_image_fingerprint}" --project default
  lxc_remote image list "${remote}:" --project default | grep -F "${test_image_fingerprint_short}"

  # Members of test-group cannot edit the image.
  ! lxc_remote image set-property "${remote}:${test_image_fingerprint}" requirements.secureboot true --project blah || false
  ! lxc_remote image unset-property "${remote}:${test_image_fingerprint}" requirements.secureboot --project blah || false

  # Members of test-group cannot delete the image.
  ! lxc_remote image delete "${remote}:${test_image_fingerprint}" --project blah || false

  # Delete it anyway to test that we can import a new one.
  lxc image delete "${test_image_fingerprint}" --project default

  # Members of test-group cannot create images unless they have can_create_images in the default project.
  ! lxc_remote image import "${TEST_DIR}/${test_image_fingerprint}.tar"* "${remote}:" --project blah || false
  lxc auth group permission add test-group project default can_create_images
  lxc_remote image import "${TEST_DIR}/${test_image_fingerprint}.tar"* "${remote}:" --project blah

  sub_test "Verify can_create_images in the default project only publishes instances the caller can view"
  lxc init "${test_image_fingerprint}" blah-instance --project blah
  publish_fingerprint="$(lxc_remote query -X POST --wait "${remote}:/1.0/images?project=blah" --data '{"source":{"type":"instance","name":"blah-instance"}}' | jq --exit-status --raw-output '.metadata.fingerprint')"
  lxc image delete "${publish_fingerprint}" --project default
  lxc delete blah-instance --project blah

  lxc project create blah-hidden -c features.images=false -c features.profiles=false
  # The image was imported through project blah, so it has no profiles in the default project. Use the default profile
  # of the default project, which project blah-hidden shares, to get a root disk.
  lxc init "${test_image_fingerprint}" hidden-instance --project blah-hidden --profile default
  # Only compare the last line, as xtrace output (LXD_VERBOSE) is also captured by 2>&1.
  err="$(lxc_remote query -X POST "${remote}:/1.0/images?project=blah-hidden" --data '{"source":{"type":"instance","name":"hidden-instance"}}' 2>&1 || true)"
  [ "${err##*$'\n'}" = "Error: Not Found" ]
  lxc snapshot hidden-instance snap0 --project blah-hidden
  err="$(lxc_remote query -X POST "${remote}:/1.0/images?project=blah-hidden" --data '{"source":{"type":"snapshot","name":"hidden-instance/snap0"}}' 2>&1 || true)"
  [ "${err##*$'\n'}" = "Error: Not Found" ]
  lxc delete hidden-instance --project blah-hidden
  lxc project delete blah-hidden

  # Members of test-group cannot create image aliases unless they have can_create_image_aliases in the default project.
  ! lxc_remote image alias create "${remote}:testimage" "${test_image_fingerprint}" --project blah || false
  lxc auth group permission add test-group project default can_create_image_aliases
  lxc_remote image alias create "${remote}:testimage" "${test_image_fingerprint}" --project blah

  # We can view the image we've created via project blah (whose effective project is default) because we've granted the
  # group permission to view all images in the default project.
  lxc_remote image show "${remote}:${test_image_fingerprint}" --project blah
  lxc_remote image show "${remote}:${test_image_fingerprint}" --project default

  # Image clean up
  lxc image delete "${test_image_fingerprint}" --project default
  lxc auth group permission remove test-group project default can_view_images
  lxc auth group permission remove test-group project default can_create_images
  lxc auth group permission remove test-group project default can_create_image_aliases
  lxc auth group permission remove test-group project default can_view
  rm "${TEST_DIR}/${test_image_fingerprint}.tar"*

  ### NETWORKS (initial value is false in new projects).

  # Create a network in the default project.
  networkName="net$$"
  lxc network create "${networkName}" --project default ipv4.address=none ipv6.address=none

  # The network we created in the default project is not visible in project blah.
  ! lxc_remote network show "${remote}:${networkName}" --project blah || false
  ! lxc_remote network list "${remote}:" --project blah | grep -F "${networkName}" || false
  [ "$(lxc_remote network list "${remote}:" --all-projects -f csv || echo fail)" = "" ]

  # Make networks in the default project viewable to members of test-group
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_view_networks

  # The network we created in the default project is now visible in project blah.
  lxc_remote network show "${remote}:${networkName}" --project blah
  lxc_remote network list "${remote}:" --project blah | grep -F "${networkName}"

  # Members of test-group can view it via project default.
  lxc_remote network show "${remote}:${networkName}" --project default
  lxc_remote network list "${remote}:" --project default | grep -F "${networkName}"

  # Members of test-group can view it using the "all-projects" flag.
  [ "$(lxc_remote network list "${remote}:" --all-projects -f csv | grep -cF "${networkName}")" = 1 ]

  # Members of test-group cannot edit the network.
  ! lxc_remote network set "${remote}:${networkName}" user.foo=bar --project blah || false

  # Members of test-group cannot delete the network.
  ! lxc_remote network delete "${remote}:${networkName}" --project blah || false

  # Members of test-group cannot create networks unless they have can_create_networks in the default project
  ! lxc_remote network create "${remote}:blah-network" --project blah ipv4.address=none ipv6.address=none || false
  lxc auth group permission add test-group project default can_create_networks
  lxc_remote network create "${remote}:blah-network" --project blah ipv4.address=none ipv6.address=none

  # The network is visible only because we have granted view access on networks in the default project.
  lxc_remote network show "${remote}:blah-network" --project blah
  lxc_remote network list "${remote}:" --project blah | grep blah-network

  # Members of test-group can view it via the default project.
  lxc_remote network show "${remote}:blah-network" --project default

  # Members of test-group cannot edit the network.
  ! lxc_remote network set "${remote}:blah-network" user.foo=bar --project blah || false

  # Members of test-group cannot delete the network.
  ! lxc_remote network delete "${remote}:blah-network" --project blah || false

  # Network clean up
  lxc network delete "${networkName}" --project blah
  lxc network delete blah-network --project blah
  lxc auth group permission remove test-group project default can_view_networks
  lxc auth group permission remove test-group project default can_create_networks
  lxc auth group permission remove test-group project default can_view

  ### NETWORK ZONES (initial value is false in new projects).

  # Create a network zone in the default project.
  zoneName="zone$$"
  lxc network zone create "${zoneName}" --project default

  # The network zone we created in the default project is *not* visible in project blah.
  ! lxc_remote network zone show "${remote}:${zoneName}" --project blah || false
  ! lxc_remote network zone list "${remote}:" --project blah | grep -F "${zoneName}" || false
  ! lxc_remote network zone list "${remote}:" --all-projects | grep -F "${zoneName}" || false

  # Allow view access to network zones in the default project.
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_view_network_zones

  # Members of test-group can now view the network zone via the default project and via the blah project.
  lxc_remote network zone show "${remote}:${zoneName}" --project default
  lxc_remote network zone list "${remote}:" --project default | grep -F "${zoneName}"
  lxc_remote network zone show "${remote}:${zoneName}" --project blah
  lxc_remote network zone list "${remote}:" --project blah | grep -F "${zoneName}"
  lxc_remote network zone list "${remote}:" --all-projects | grep -F "${zoneName}"

  # Members of test-group cannot edit the network zone.
  ! lxc_remote network zone set "${remote}:${zoneName}" user.foo=bar --project blah || false

  # Members of test-group cannot delete the network zone.
  ! lxc_remote network zone delete "${remote}:${zoneName}" --project blah || false

  # Members of test-group cannot create network zones unless they have can_create_network_zones in the default project.
  ! lxc_remote network zone create "${remote}:blah-zone" --project blah || false
  lxc auth group permission add test-group project default can_create_network_zones
  lxc_remote network zone create "${remote}:blah-zone" --project blah

  # Network zone is visible to members of test-group in project blah (because they can view network zones in the default project).
  lxc_remote network zone show "${remote}:blah-zone" --project blah
  lxc_remote network zone list "${remote}:" --project blah | grep blah-zone
  lxc_remote network zone show "${remote}:blah-zone" --project default
  lxc_remote network zone list "${remote}:" --project default | grep blah-zone
  lxc_remote network zone list "${remote}:" --all-projects | grep -F blah-zone

  # Members of test-group cannot delete the network zone.
  ! lxc_remote network zone delete "${remote}:blah-zone" --project blah || false

  # Network zone clean up
  lxc network zone delete "${zoneName}" --project blah
  lxc network zone delete blah-zone --project blah
  lxc auth group permission remove test-group project default can_view_network_zones
  lxc auth group permission remove test-group project default can_create_network_zones
  lxc auth group permission remove test-group project default can_view

  ### Network allocations

  # Create a network in the default project.
  networkName="net$$"
  lxc network create "${networkName}" --project default ipv4.address=192.0.2.1/24 ipv6.address=2001:db8:1:2::1/64

  # Create instances in the default project and in the blah project that use the network.
  ensure_import_testimage
  lxc image copy testimage local: --project default --target-project blah
  lxc init testimage foo --network "${networkName}"

  # To create the instance in the blah project we need to temporarily grant view access on the network.
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group network "${networkName}" can_view project=default
  lxc_remote init testimage "${remote}:bar" --network "${networkName}" --project blah
  lxc auth group permission remove test-group network "${networkName}" can_view project=default

  # Members of test-group can't view allocations in the default project (this should return an empty list).
  [ "$(lxc network list-allocations "${remote}:" --project default --format csv || echo fail)" = "" ]

  # Members of test-group *can* view allocations for all projects, but results are filtered. Since they can't view networks
  # in the default project, they won't see anything yet.
  [ "$(lxc network list-allocations "${remote}:" --all-projects --format csv || echo fail)" = "" ]

  # Allow the test-group to view networks in the default project.
  lxc auth group permission add test-group project default can_view_networks

  # Members of test-group can view allocations for the blah project. Since blah doesn't have networks enabled, members
  # of test-group should see allocations for the default project, but they can't see the foo instance.
  [ "$(lxc network list-allocations "${remote}:" --project blah --format csv | wc -l)" = 3 ]
  ! lxc network list-allocations "${remote}:" --project blah --format csv | grep 'instances/foo' || false

  # All projects requests should now show the same results
  [ "$(lxc network list-allocations "${remote}:" --all-projects --format csv | wc -l)" = 3 ]
  ! lxc network list-allocations "${remote}:" --all-projects --format csv | grep 'instances/foo' || false

  # Clean up
  lxc delete foo
  lxc delete bar --project blah
  lxc image delete testimage --project blah
  lxc network delete "${networkName}"
  lxc auth group permission remove test-group project default can_view_networks
  lxc auth group permission remove test-group project default can_view

  ### PROFILES (initial value is true for new projects)

  # Unset the profiles feature (the default is false).
  lxc project unset blah features.profiles

  # Create a profile in the default project.
  profileName="prof$$"
  lxc profile create "${profileName}" --project default

  # The profile we created in the default project is not visible in project blah.
  ! lxc_remote profile show "${remote}:${profileName}" --project blah || false
  ! lxc_remote profile list "${remote}:" --project blah | grep -F "${profileName}" || false
  lxc project switch blah
  ! lxc_remote profile list "${remote}:" --all-projects | grep -F "${profileName}" || false
  lxc project switch default

  # Grant members of test-group permission to view profiles in the default project
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_view_profiles

  # The profile we just created is now visible via the default project and via the blah project
  lxc_remote profile show "${remote}:${profileName}" --project default
  lxc_remote profile list "${remote}:" --project default | grep -F "${profileName}"
  lxc_remote profile show "${remote}:${profileName}" --project blah
  lxc_remote profile list "${remote}:" --project blah | grep -F "${profileName}"

  # Members of test-group cannot edit the profile.
  ! lxc_remote profile set "${remote}:${profileName}" user.foo=bar --project blah || false

  # Members of test-group cannot delete the profile.
  ! lxc_remote profile delete "${remote}:${profileName}" --project blah || false

  # Members of test-group cannot create profiles unless they have can_create_profiles in the default project
  ! lxc_remote profile create "${remote}:blah-profile" --project blah || false
  lxc auth group permission add test-group project default can_create_profiles
  lxc_remote profile create "${remote}:blah-profile" --project blah

  # Profile is visible to members of test-group in project blah and project default.
  lxc_remote profile show "${remote}:blah-profile" --project blah
  lxc_remote profile list "${remote}:" --project blah | grep blah-profile
  lxc_remote profile show "${remote}:blah-profile" --project default
  lxc_remote profile list "${remote}:" --project default | grep blah-profile

  # Members of test-group cannot delete the profile.
  ! lxc_remote profile delete "${remote}:blah-profile" --project blah || false

  # Profile clean up
  lxc profile delete "${profileName}" --project blah
  lxc profile delete blah-profile --project blah
  lxc auth group permission remove test-group project default can_view_profiles
  lxc auth group permission remove test-group project default can_create_profiles
  lxc auth group permission remove test-group project default can_view

  ### STORAGE VOLUMES (initial value is true for new projects)

  # Unset the storage volumes feature (the default is false).
  lxc project unset blah features.storage.volumes

  sub_test "Project operator can view instance root volumes when custom storage is shared"

  # Instance root volumes still belong to the requested project, even when custom volumes are shared with the default project.
  rootVolumeInstance="root-volume-instance"
  lxc init --empty "${rootVolumeInstance}" --project blah --storage "${pool_name}"

  # A project operator should see the instance root volume through both storage volume list endpoints.
  rootVolumePath="/1.0/storage-pools/${pool_name}/volumes/container/${rootVolumeInstance}"
  lxc_remote query "${remote}:/1.0/storage-volumes?project=blah" | jq --exit-status --arg path "${rootVolumePath}" 'any(.[]; startswith($path))'
  lxc_remote query "${remote}:/1.0/storage-volumes?project=blah&recursion=1" | jq --exit-status --arg name "${rootVolumeInstance}" 'any(.[]; .type == "container" and .name == $name and .project == "blah")'

  lxc delete "${rootVolumeInstance}" --project blah

  # Create a storage volume in the default project.
  volName="vol$$"
  lxc storage volume create "${pool_name}" "${volName}" --project default

  # The storage volume we created in the default project is not visible in project blah.
  ! lxc_remote storage volume show "${remote}:${pool_name}" "${volName}" --project blah || false
  ! lxc_remote storage volume list "${remote}:${pool_name}" --project blah | grep -F "${volName}" || false

  # Grant members of test-group permission to view storage volumes in project default
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group project default can_view_storage_volumes

  # Members of test-group can view it via project default and project blah.
  lxc_remote storage volume show "${remote}:${pool_name}" "${volName}" --project default
  lxc_remote storage volume list "${remote}:${pool_name}" --project default | grep -F "${volName}"
  lxc_remote storage volume show "${remote}:${pool_name}" "${volName}" --project blah
  lxc_remote storage volume list "${remote}:${pool_name}" --project blah | grep -F "${volName}"

  # Members of test-group cannot edit the storage volume.
  ! lxc_remote storage volume set "${remote}:${pool_name}" "${volName}" user.foo=bar --project blah || false

  # Members of test-group cannot delete the storage volume.
  ! lxc_remote storage volume delete "${remote}:${pool_name}" "${volName}" --project blah || false

  # Members of test-group cannot create storage volumes unless they have can_create_storage_volumes in the default project
  ! lxc_remote storage volume create "${remote}:${pool_name}" blah-volume --project blah || false
  lxc auth group permission add test-group project default can_create_storage_volumes
  lxc_remote storage volume create "${remote}:${pool_name}" blah-volume --project blah

  # Storage volume is visible to members of test-group in project blah (because they can view volumes in the default project).
  lxc_remote storage volume show "${remote}:${pool_name}" blah-volume --project blah
  lxc_remote storage volume list "${remote}:${pool_name}" --project blah | grep blah-volume
  lxc_remote storage volume show "${remote}:${pool_name}" blah-volume --project default
  lxc_remote storage volume list "${remote}:${pool_name}" --project default | grep blah-volume

  # Members of test-group cannot delete the storage volume.
  ! lxc_remote storage volume delete "${remote}:${pool_name}" blah-volume --project blah || false

  # Storage volume clean up
  lxc storage volume delete "${pool_name}" "${volName}"
  lxc storage volume delete "${pool_name}" blah-volume
  lxc auth group permission remove test-group project default can_view_storage_volumes
  lxc auth group permission remove test-group project default can_create_storage_volumes
  lxc auth group permission remove test-group project default can_view

  ### STORAGE BUCKETS (initial value is true for new projects)
  if [ "$(storage_backend "$LXD_DIR")" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    # Unset the storage buckets feature (the default is false).
    lxc project unset blah features.storage.buckets

    # Create a storage bucket in the default project.
    bucketName="bucket$$"
    lxc storage bucket create s3 "${bucketName}" --project default

    # The storage bucket we created in the default project is not visible in project blah.
    ! lxc_remote storage bucket show "${remote}:s3" "${bucketName}" --project blah || false
    ! lxc_remote storage bucket list "${remote}:s3" --project blah | grep -F "${bucketName}" || false
    [ "$(lxc_remote storage bucket list "${remote}:s3" --all-projects -f csv || echo fail)" = "" ]

    # Grant view permission on storage buckets in project default to members of test-group
    lxc auth group permission add test-group project default can_view
    lxc auth group permission add test-group project default can_view_storage_buckets

    # Members of test-group can now view the bucket via project default and project blah.
    lxc_remote storage bucket show "${remote}:s3" "${bucketName}" --project default
    lxc_remote storage bucket list "${remote}:s3" --project default | grep -F "${bucketName}"
    lxc_remote storage bucket show "${remote}:s3" "${bucketName}" --project blah
    lxc_remote storage bucket list "${remote}:s3" --project blah | grep -F "${bucketName}"

    # Members of test-group can now view the bucket using the "all-projects" flag.
    [ "$(lxc_remote storage bucket list "${remote}:s3" --all-projects -f csv | grep -cF "${bucketName}")" = 1 ]

    # Members of test-group cannot edit the storage bucket.
    ! lxc_remote storage bucket set "${remote}:s3" "${bucketName}" user.foo=bar --project blah || false

    # Members of test-group cannot delete the storage bucket.
    ! lxc_remote storage bucket delete "${remote}:s3" "${bucketName}" --project blah || false

    # Members of test-group cannot create storage buckets unless they have can_create_storage_buckets in the default project
    ! lxc_remote storage bucket create "${remote}:s3" blah-bucket --project blah || false
    lxc auth group permission add test-group project default can_create_storage_buckets
    lxc_remote storage bucket create "${remote}:s3" blah-bucket --project blah

    # Storage bucket is visible to members of test-group in project blah (because they can view buckets in the default project).
    lxc_remote storage bucket show "${remote}:s3" blah-bucket --project blah
    lxc_remote storage bucket list "${remote}:s3" --project blah | grep blah-bucket
    [ "$(lxc_remote storage bucket list "${remote}:s3" --all-projects -f csv | grep -cF 'blah-bucket')" = 1 ]

    # Members of test-group cannot delete the storage bucket.
    ! lxc_remote storage bucket delete "${remote}:s3" blah-bucket --project blah || false

    # Cleanup storage buckets
    lxc storage bucket delete s3 blah-bucket --project blah
    lxc storage bucket delete s3 "${bucketName}" --project blah
    lxc auth group permission remove test-group project default can_view_storage_buckets
    lxc auth group permission remove test-group project default can_create_storage_buckets
    lxc auth group permission remove test-group project default can_view
    delete_object_storage_pool s3
  fi

  # General clean up
  lxc project delete blah
}

auth_ovn() {
  remote="${1}"

  if ! ovn_enabled; then
    echo "==> SKIP: OVN not configured. Skipping project specific network authorization tests..."
    return
  fi

  setup_ovn

  uplink_network="uplink$$"

  echo "Create a dummy physical network for use as an uplink."
  ip link add dummy0 type dummy
  lxc network create "${uplink_network}" --type=physical parent=dummy0

  echo "Set OVN ranges."
  lxc network set "${uplink_network}" ipv4.ovn.ranges=192.0.2.100-192.0.2.254
  lxc network set "${uplink_network}" ipv6.ovn.ranges=2001:db8:1:2::100-2001:db8:1:2::254

  echo "Set IP routes that include OVN ranges."
  lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/24
  lxc network set "${uplink_network}" ipv6.routes=2001:db8:1:2::/64

  echo "Create a project and grant the fine-grained identity operator access."
  lxc project create foo -c features.networks=true
  lxc auth group permission add test-group project foo operator
  lxc auth group permission add test-group project default can_view
  lxc auth group permission add test-group network "${uplink_network}" can_view project=default

  echo "Create an OVN network as the fine-grained identity and check access."
  lxc network create "${remote}:my-network" --type ovn --project foo network="${uplink_network}" ipv4.address=192.0.2.1/24 ipv6.address=2001:db8:1:2::1/64
  [ "$(lxc network list -f csv "${remote}:" --project foo | wc -l)" = 1 ]
  [ "$(lxc network list -f csv "${remote}:" --all-projects | wc -l)" = 2 ] # ovn network + uplink

  echo "Delete the OVN network as the fine-grained identity and check access."
  lxc network delete "${remote}:my-network" --project foo
  [ "$(lxc network list -f csv "${remote}:" --project foo || echo fail)" = "" ]
  [ "$(lxc network list -f csv "${remote}:" --all-projects | wc -l)" = 1 ] # uplink only

  # Clean up
  lxc network delete "${uplink_network}"
  lxc auth group permission remove test-group project default can_view
  ip link delete dummy0
  lxc project delete foo
  unset_ovn_configuration
}

entities_enrichment_with_entitlements() {
  # These tests use jq extensively to perform assertions on API responses. In all cases, this:
  # 1. Invokes jq with --exit-status so that it exits with a non-zero code when a conditional is not met. (See
  #    https://jqlang.org/manual/#conditionals-and-comparisons)
  # 2. Accesses the .access_entitlements json field.
  # 3. Sorts the array alphabetically.
  # 4. Converts the sorted array to csv.
  # 5. Evaluates a conditional (asserting that the access entitlements are correct).
  #
  # When performing assertions on an array of responses, the "all" function is used (see https://jqlang.org/manual/#all).
  # This function evaluates a conditional for all elements of an array, and returns true only if the conditional returns
  # true for all elements. In all cases, this:
  # 1. Calls "all".
  # 2. Performs different assertions (steps 2-5 above) for each element in the array.
  # 3. Has an "else" condition containing only "false". This asserts that we do not expect any extra array elements.
  #
  # Sometimes an --arg is passed into jq. This is to make bash variables referenceable within jq.

  # Create a new test project, add some entitlements on it and check that these are reflected in the 'access_entitlements' field returned from the API.
  lxc project create test-project1
  lxc auth group permission add test-group project test-project1 can_view
  lxc auth group permission add test-group project test-project1 can_edit
  lxc auth group permission add test-group project test-project1 can_delete
  lxc project create test-project2
  lxc auth group permission add test-group project test-project2 operator
  lxc auth group permission add test-group project default can_view

  # Check the created project entitlements given a list of candidate entitlements (some should not be returned, this depends on the privilege of the caller).
  lxc_remote query "oidc:/1.0/projects/test-project1?with-access-entitlements=can_view,can_edit,can_delete,can_create_instances,can_create_networks" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/projects/test-project2?with-access-entitlements=can_view,can_edit,can_delete,can_create_instances,can_create_networks" | jq --exit-status '.access_entitlements | sort | @csv == "can_create_instances","can_create_networks","can_view"'
  lxc_remote query "oidc:/1.0/projects?recursion=1&with-access-entitlements=can_view,can_edit,can_delete,can_create_instances,can_create_networks" | jq --exit-status '
    all(
      if .name == "test-project1" then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      elif .name == "test-project2" then
        .access_entitlements | sort | @csv == "\"can_create_instances\",\"can_create_networks\",\"can_view\""
      elif .name == "default" then
        .access_entitlements | sort | @csv == "\"can_view\""
      else
        false
      end
    )
  '
  lxc project delete test-project1
  lxc project delete test-project2

  # Repeat the same test for other entity types.
  # Instance
  lxc init --empty test-foo
  lxc init --empty test-bar
  lxc auth group permission add test-group instance test-foo can_view project=default
  lxc auth group permission add test-group instance test-foo can_edit project=default
  lxc auth group permission add test-group instance test-foo can_delete project=default
  lxc auth group permission add test-group instance test-bar operator project=default
  lxc query -X POST --wait -d '{"name":"test-backup"}' /1.0/instances/test-foo/backups

  # A caller with view permission cannot export an instance backup.
  if lxc_remote query "oidc:/1.0/instances/test-foo/backups/test-backup/export?project=default" >/dev/null 2>&1; then
    echo "ERROR: A caller with view permission exported an instance backup" >&2
    exit 1
  fi

  # A caller with can_manage_backups can export an instance backup.
  lxc auth group permission add test-group instance test-foo can_manage_backups project=default
  lxc_remote query "oidc:/1.0/instances/test-foo/backups/test-backup/export?project=default" >/dev/null
  lxc auth group permission remove test-group instance test-foo can_manage_backups project=default

  # Test instances with multiple levels of recursion to ensure entitlements are reported on instance and expanded instance responses.
  lxc_remote query "oidc:/1.0/instances/test-foo?project=default&recursion=1&with-access-entitlements=can_view,can_edit,can_delete,can_exec" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/instances/test-bar?project=default&with-access-entitlements=can_view,can_edit,can_delete,can_exec" | jq --exit-status '.access_entitlements | sort | @csv == "can_exec","can_view"'
  lxc_remote query "oidc:/1.0/instances?recursion=1&with-access-entitlements=can_view,can_edit,can_delete,can_exec" | jq --exit-status '
    all(
      if .name == "test-foo" then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      elif .name == "test-bar" then
        .access_entitlements | sort | @csv == "\"can_exec\",\"can_view\""
      else
        false
      end
    )
  '
  lxc_remote query "oidc:/1.0/instances?recursion=2&with-access-entitlements=can_view,can_edit,can_delete,can_exec" | jq --exit-status '
    all(
      if .name == "test-foo" then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      elif .name == "test-bar" then
        .access_entitlements | sort | @csv == "\"can_exec\",\"can_view\""
      else
        false
      end
    )
  '
  lxc query -X DELETE --wait /1.0/instances/test-foo/backups/test-backup
  lxc delete test-foo
  lxc delete test-bar

  # Storage pool
  local pool_name
  pool_name="$(lxc storage list -f csv | cut -d, -f1)"
  lxc storage create foo dir
  lxc storage create bar dir
  lxc auth group permission add test-group storage_pool "${pool_name}" can_edit
  lxc auth group permission add test-group storage_pool "${pool_name}" can_delete
  lxc auth group permission add test-group storage_pool bar can_edit
  lxc_remote query "oidc:/1.0/storage-pools/${pool_name}?with-access-entitlements=can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit"'
  lxc_remote query "oidc:/1.0/storage-pools?recursion=1&with-access-entitlements=can_edit,can_delete" | jq --exit-status --arg pool_name "${pool_name}" '
    all(
      if .name == $pool_name then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\""
      elif .name == "foo" then
        # No entitlements were granted for storage pool foo, but all authenticated callers can view storage pools.
        # Expect access_entitlements to be null, as it has an omitempty JSON tag.
        .access_entitlements == null
      elif .name == "bar" then
        .access_entitlements | sort | @csv == "\"can_edit\""
      else
        false
      end
    )
  '

  lxc storage delete foo
  lxc storage delete bar
  lxc auth group permission remove test-group storage_pool "${pool_name}" can_edit
  lxc auth group permission remove test-group storage_pool "${pool_name}" can_delete

  # Storage volume
  lxc storage volume create "${pool_name}" test-volume1
  lxc storage volume create "${pool_name}" test-volume2
  lxc auth group permission add test-group storage_volume test-volume1 can_view project=default pool="${pool_name}" type=custom
  lxc auth group permission add test-group storage_volume test-volume1 can_edit project=default pool="${pool_name}" type=custom
  lxc auth group permission add test-group storage_volume test-volume1 can_delete project=default pool="${pool_name}" type=custom
  lxc auth group permission add test-group storage_volume test-volume2 can_view project=default pool="${pool_name}" type=custom
  lxc query -X POST --wait -d '{"name":"test-backup"}' "/1.0/storage-pools/${pool_name}/volumes/custom/test-volume2/backups?project=default"
  lxc_remote query "oidc:/1.0/storage-pools/${pool_name}/volumes/custom/test-volume1?project=default&with-access-entitlements=can_view,can_edit,can_delete,can_manage_backups,can_manage_snapshots" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/storage-pools/${pool_name}/volumes/custom/test-volume2?project=default&with-access-entitlements=can_view,can_edit,can_delete,can_manage_backups,can_manage_snapshots" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'

  # A caller with view permission cannot export a custom volume backup.
  if lxc_remote query "oidc:/1.0/storage-pools/${pool_name}/volumes/custom/test-volume2/backups/test-backup/export?project=default" >/dev/null 2>&1; then
    echo "ERROR: A caller with view permission exported a custom volume backup" >&2
    exit 1
  fi

  # A caller with can_manage_backups can export a custom volume backup.
  lxc auth group permission add test-group storage_volume test-volume2 can_manage_backups project=default pool="${pool_name}" type=custom
  lxc_remote query "oidc:/1.0/storage-pools/${pool_name}/volumes/custom/test-volume2/backups/test-backup/export?project=default" >/dev/null
  lxc auth group permission remove test-group storage_volume test-volume2 can_manage_backups project=default pool="${pool_name}" type=custom

  lxc_remote query "oidc:/1.0/storage-pools/${pool_name}/volumes/custom?recursion=1&with-access-entitlements=can_view,can_edit,can_delete,can_manage_backups,can_manage_snapshots" | jq --exit-status '
    all(
      if .name == "test-volume1" then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      elif .name == "test-volume2" then
        .access_entitlements | sort | @csv == "\"can_view\""
      else
        false
      end
    )
  '

  lxc query -X DELETE --wait "/1.0/storage-pools/${pool_name}/volumes/custom/test-volume2/backups/test-backup?project=default"
  lxc storage volume delete "${pool_name}" test-volume1
  lxc storage volume delete "${pool_name}" test-volume2

  # Auth group
  lxc auth group create test-group2
  lxc auth group create test-group3
  lxc auth group permission add test-group group test-group2 can_view
  lxc auth group permission add test-group group test-group3 can_view
  lxc auth group permission add test-group group test-group3 can_edit
  lxc_remote query "oidc:/1.0/auth/groups/test-group2?with-access-entitlements=can_view,can_edit" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/auth/groups/test-group3?with-access-entitlements=can_view,can_edit" | jq --exit-status '.access_entitlements | sort | @csv == "can_edit","can_view"'
  lxc_remote query "oidc:/1.0/auth/groups?recursion=1&with-access-entitlements=can_view,can_edit" | jq --exit-status '
    all(
      if .name == "test-group" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif .name == "test-group2" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif .name == "test-group3" then
        .access_entitlements | sort | @csv == "\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  lxc auth group delete test-group2
  lxc auth group delete test-group3

  # Certificate
  LXD_CONF="${TEST_DIR}" gen_cert_and_key test1
  LXD_CONF="${TEST_DIR}" gen_cert_and_key test2
  lxc config trust add "${TEST_DIR}/test1.crt"
  lxc config trust add "${TEST_DIR}/test2.crt"
  test1Fingerprint="$(cert_fingerprint "${TEST_DIR}/test1.crt")"
  test2Fingerprint="$(cert_fingerprint "${TEST_DIR}/test2.crt")"

  lxc auth group permission add test-group certificate "${test1Fingerprint}" can_view
  lxc auth group permission add test-group certificate "${test2Fingerprint}" can_view
  lxc auth group permission add test-group certificate "${test2Fingerprint}" can_edit
  lxc_remote query "oidc:/1.0/certificates/${test1Fingerprint}?with-access-entitlements=can_view,can_edit" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/certificates/${test2Fingerprint}?with-access-entitlements=can_view,can_edit" | jq --exit-status '.access_entitlements | sort | @csv == "can_edit","can_view"'
  lxc_remote query "oidc:/1.0/certificates?recursion=1&with-access-entitlements=can_view,can_edit" | jq --exit-status --arg f1 "$test1Fingerprint" --arg f2 "$test2Fingerprint" '
    all(
      if .fingerprint == $f1 then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif .fingerprint == $f2 then
        .access_entitlements | sort | @csv == "\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  rm "${TEST_DIR}"/test{1,2}.{crt,key}
  lxc config trust remove "${test1Fingerprint}"
  lxc config trust remove "${test2Fingerprint}"

  # Identity provider group
  lxc auth identity-provider-group create test-idp-group2
  lxc auth identity-provider-group create test-idp-group3
  lxc auth group permission add test-group identity_provider_group test-idp-group2 can_view
  lxc auth group permission add test-group identity_provider_group test-idp-group3 can_view
  lxc auth group permission add test-group identity_provider_group test-idp-group3 can_edit
  lxc auth group permission add test-group identity_provider_group test-idp-group3 can_delete
  lxc_remote query "oidc:/1.0/auth/identity-provider-groups/test-idp-group2?with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/auth/identity-provider-groups/test-idp-group3?with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/auth/identity-provider-groups?recursion=1&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '
    all(
      if .name == "test-idp-group2" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif (.name == "test-idp-group3") then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  lxc auth identity-provider-group delete test-idp-group2
  lxc auth identity-provider-group delete test-idp-group3

  # Image
  ensure_import_testimage
  imgFingerprint="$(lxc query /1.0/images/aliases/testimage | jq --exit-status --raw-output '.target')"
  lxc auth group permission add test-group image "${imgFingerprint}" can_view project=default
  lxc auth group permission add test-group image "${imgFingerprint}" can_edit project=default
  lxc auth group permission add test-group image "${imgFingerprint}" can_delete project=default
  lxc_remote query "oidc:/1.0/images/${imgFingerprint}?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/images?project=default&recursion=1&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status --arg fingerprint "$imgFingerprint" '
    all(
      if .fingerprint == $fingerprint then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  lxc image delete "${imgFingerprint}"

  # Profile
  lxc profile create test-profile1
  lxc profile create test-profile2
  lxc auth group permission add test-group profile test-profile1 can_view project=default
  lxc auth group permission add test-group profile test-profile2 can_view project=default
  lxc auth group permission add test-group profile test-profile2 can_edit project=default
  lxc auth group permission add test-group profile test-profile2 can_delete project=default
  lxc_remote query "oidc:/1.0/profiles/test-profile1?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/profiles/test-profile2?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/profiles?project=default&recursion=1&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '
    all(
      if .name == "test-profile1" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif (.name == "test-profile2") then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  lxc profile delete test-profile1
  lxc profile delete test-profile2

  # Network
  lxc network create test-network1 ipv4.address=none ipv6.address=none
  lxc network create test-network2 ipv4.address=none ipv6.address=none
  lxc auth group permission add test-group network test-network1 can_view project=default
  lxc auth group permission add test-group network test-network2 can_view project=default
  lxc auth group permission add test-group network test-network2 can_edit project=default
  lxc auth group permission add test-group network test-network2 can_delete project=default
  lxc_remote query "oidc:/1.0/networks/test-network1?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/networks/test-network2?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/networks?project=default&recursion=1&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '
    all(
      if .name == "test-network1" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif (.name == "test-network2") then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  lxc network delete test-network1
  lxc network delete test-network2

  # Network ACL
  lxc network acl create acl1
  lxc network acl create acl2
  lxc auth group permission add test-group network_acl acl1 can_view project=default
  lxc auth group permission add test-group network_acl acl2 can_view project=default
  lxc auth group permission add test-group network_acl acl2 can_edit project=default
  lxc auth group permission add test-group network_acl acl2 can_delete project=default
  lxc_remote query "oidc:/1.0/network-acls/acl1?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/network-acls/acl2?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/network-acls?project=default&recursion=1&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '
    all(
      if .name == "acl1" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif (.name == "acl2") then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '

  lxc network acl delete acl1
  lxc network acl delete acl2

  # Network zone

  lxc network zone create zone1
  lxc network zone create zone2
  lxc network zone set zone1 peers.viewer.key=viewer-secret
  lxc network zone set zone2 peers.editor.key=editor-secret

  lxc auth group permission add test-group network_zone zone1 can_view project=default
  lxc auth group permission add test-group network_zone zone2 can_view project=default
  lxc auth group permission add test-group network_zone zone2 can_edit project=default
  lxc auth group permission add test-group network_zone zone2 can_delete project=default
  lxc_remote query "oidc:/1.0/network-zones/zone1?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "\"can_view\""'
  lxc_remote query "oidc:/1.0/network-zones/zone2?project=default&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '.access_entitlements | sort | @csv == "can_delete","can_edit","can_view"'
  lxc_remote query "oidc:/1.0/network-zones/zone1?project=default" | jq --exit-status '.config | has("peers.viewer.key") | not'
  lxc_remote query "oidc:/1.0/network-zones/zone2?project=default" | jq --exit-status '.config."peers.editor.key" == "editor-secret"'
  lxc_remote query "oidc:/1.0/network-zones?project=default&recursion=1&with-access-entitlements=can_view,can_edit,can_delete" | jq --exit-status '
    all(
      if .name == "zone1" then
        .access_entitlements | sort | @csv == "\"can_view\""
      elif (.name == "zone2") then
        .access_entitlements | sort | @csv == "\"can_delete\",\"can_edit\",\"can_view\""
      else
        false
      end
    )
  '
  lxc_remote query "oidc:/1.0/network-zones?project=default&recursion=1" | jq --exit-status '
    (map(select(.name == "zone1"))[0].config | has("peers.viewer.key") | not) and
    (map(select(.name == "zone2"))[0].config."peers.editor.key" == "editor-secret")
  '

  lxc network zone delete zone1
  lxc network zone delete zone2

  lxc auth group permission remove test-group project default can_view

  # Server
  lxc auth group permission add test-group server admin
  lxc_remote query "oidc:/1.0?with-access-entitlements=admin,viewer,project_manager" | jq --exit-status '.access_entitlements | sort | @csv == "admin","project_manager","viewer"'

  lxc auth group permission remove test-group server admin
}

test_ui_initial_access_link() {
  echo "==> Test initial UI access link"
  lxd init --ui-initial-access-link

  # Issuing the initial UI token promotes the identity from pending to its active type.
  [ "$(lxc auth identity show bearer/ui-admin-initial | sed -n 's/^type: //p')" = "Initial UI token bearer" ]

  # Regenerate while identity already exists.
  lxd init --ui-initial-access-link

  # Ensure the identity cannot be edited.
  ! lxc auth identity edit bearer/ui-admin-initial <<< "groups: []" || false

  # Regenerate after deleting the identity.
  lxc auth identity delete bearer/ui-admin-initial
  lxd init --ui-initial-access-link

  # Parse UI access URL and bearer token.
  output=$(lxd init --ui-initial-access-link)
  url="https://${output#*https://}"
  token="${url#*token=}"

  echo "==> Testing initial UI link access"
  loginOutput=$(curl -s -k -i -H "User-Agent: Mozilla" "${url}")

  if ! grep -q "token_bearer_session=" <<< "${loginOutput}"; then
    echo "Error: Cookie not set when accessing generated initial UI link"
    return 1
  fi

  # Check redirect location
  if ! grep -i "Location: /ui/" <<< "${loginOutput}"; then
    echo "Error: Redirect to /ui/ not set when accessing generated initial UI link"
    return 1
  fi

  # Extract the cookie value
  cookie=$(grep -i "set-cookie: token_bearer_session=" <<< "${loginOutput}" | head -n 1 | sed 's/.*token_bearer_session=\([^;]*\).*/\1/')
  if [ "${cookie}" != "${token}" ]; then
    echo "Error: Cookie value does not match token"
    return 1
  fi

  echo "==> Testing LXD access with cookie"
  serverInfoOutput=$(curl -s -k -H "User-Agent: Mozilla" -H "Cookie: token_bearer_session=${cookie}" "https://${LXD_ADDR}/1.0")

  # Ensure we are trusted.
  if ! echo "${serverInfoOutput}" | jq --exit-status '.metadata.auth == "trusted"'; then
    echo "Error: Client is not trusted when accessing using token_bearer_session cookie"
    return 1
  fi

  # Ensure authentication method is bearer.
  if ! echo "${serverInfoOutput}" | jq --exit-status '.metadata.auth_user_method == "bearer"'; then
    echo "Error: Auth method is not bearer when accessing using token_bearer_session cookie"
    return 1
  fi

  echo "==> Testing current identity information"
  currentIdentityOutput=$(curl -s -k -H "User-Agent: Mozilla" -H "Cookie: token_bearer_session=${cookie}" "https://${LXD_ADDR}/1.0/auth/identities/current")

  if ! echo "${currentIdentityOutput}" | jq --exit-status '.metadata.authentication_method == "bearer"'; then
    echo "Error: Current identity information does not include correct token"
    return 1
  fi

  # Ensure token expiry date is set.
  if ! echo "${currentIdentityOutput}" | jq --exit-status '.metadata.expires_at? != null'; then
    echo "Error: LXD info should include bearer token expiration date"
    return 1
  fi

  echo "==> Testing TLS identity creation from initial UI identity peer certificate"
  LXD_CONF="${TEST_DIR}" gen_cert_and_key "initial-tls-user"
  curl --silent --insecure -X "POST" \
    -H "User-Agent: Mozilla" \
    -H "Sec-Fetch-Site: same-origin" \
    -H "Cookie: token_bearer_session=${cookie}" \
    -H "Content-Type: application/json" \
    -d '{"name":"initial-tls-user", "groups":["admins"]}' \
    --cert "${TEST_DIR}/initial-tls-user.crt" \
    --key "${TEST_DIR}/initial-tls-user.key" \
    "https://${LXD_ADDR}/1.0/auth/identities/tls"
  info=$(curl --silent --insecure --cert "${TEST_DIR}/initial-tls-user.crt" --key "${TEST_DIR}/initial-tls-user.key" "https://${LXD_ADDR}/1.0")
  echo "${info}" | jq --exit-status '.metadata.auth == "trusted"'
  echo "${info}" | jq --exit-status '.metadata.auth_user_method == "tls"'

  echo "==> Testing bearer logout"
  logoutOutput=$(curl -s -k -i -H "Cookie: token_bearer_session=${cookie}" "https://${LXD_ADDR}/bearer/logout")

  # Ensure bearer logout redirects to the UI login page.
  if ! grep -i "Location: /ui/login" <<< "${logoutOutput}"; then
    echo "Error: Redirect to /ui/login not found on logout"
    return 1
  fi

  # Ensure an empty cookie is set on logout.
  if ! grep -i "set-cookie: token_bearer_session=;" <<< "${logoutOutput}"; then
    echo "Error: Cookie not cleared on logout"
    return 1
  fi

  # Ensure cookie max-age is set to 0 on logout.
  if ! grep -i "Max-Age=0" <<< "${logoutOutput}"; then
    echo "Error: Cookie Max-Age not set to 0 on logout"
    return 1
  fi

  echo "==> Testing revoked token access"
  lxc auth identity token revoke bearer/ui-admin-initial

  # Revoking the token demotes the identity back to its pending type.
  [ "$(lxc auth identity show bearer/ui-admin-initial | sed -n 's/^type: //p')" = "Initial UI token bearer (pending)" ]

  loginOutput=$(curl -s -k -i -H "User-Agent: Mozilla" "${url}")

  if grep -q "token_bearer_session=" <<< "${loginOutput}"; then
    echo "Error: Cookie set when accessing generated initial UI link with invalid token"
    return 1
  fi

  # Despite invalid token, LXD should still redirect to the UI, but it should set a query parameter to indicate the failure.
  if ! grep -i "Location: /ui/?initial-access-link-invalid" <<< "${loginOutput}"; then
    echo "Error: Redirect to /ui/ not set when accessing generated initial UI link"
    return 1
  fi

  # Ensure access is forbidden when using the revoked token.
  curl -s -k -H "User-Agent: Mozilla" -H "Cookie: token_bearer_session=${cookie}" "https://${LXD_ADDR}/1.0/auth/identities/current" | jq --exit-status '.error_code == 403'

  # Regenerate while the identity is pending, which is the state a revoked token leaves it in.
  lxd init --ui-initial-access-link
  [ "$(lxc auth identity show bearer/ui-admin-initial | sed -n 's/^type: //p')" = "Initial UI token bearer" ]

  # Cleanup.
  lxc auth identity delete bearer/ui-admin-initial
  lxc auth identity delete tls/initial-tls-user
  rm "${TEST_DIR}"/initial-tls-user.{crt,key}
}
