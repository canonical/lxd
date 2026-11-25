test_oidc() {
  # shellcheck disable=2153
  ensure_has_localhost_remote "${LXD_ADDR}"

  # Check OIDC scopes validation
  ! lxc config set oidc.scopes "my-scope" || false # Doesn't contain "email" or "openid"
  ! lxc config set oidc.scopes "my-scope email" || false # Doesn't contain "openid"
  ! lxc config set oidc.scopes "my-scope openid" || false # Doesn't contain "email"

  lxc config set oidc.scopes "my-scope email openid" # Valid
  lxc config unset oidc.scopes # Should reset to include profile and offline access claims

  # Setup OIDC
  spawn_oidc
  lxc config set "oidc.issuer=http://127.0.0.1:$(< "${TEST_DIR}/oidc.port")/" "oidc.client.id=device"

  # Expect this to fail. No user set.
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  # Set a user with no email address
  set_oidc test-user

  # Expect this to fail. mini-oidc will issue a token but adding the remote will fail because no email address will be
  # returned from /userinfo
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  # Set a user with an email address
  set_oidc test-user test-user@example.com

  # The email address must be verified. Each of these should fail because "email_verified" is not true.
  for email_verified in false '"false"' 1 null; do
    echo "==> Check login fails when email_verified is ${email_verified}"
    # shellcheck disable=SC2016 # $email_verified is a jq variable.
    update_oidc_user --argjson email_verified "${email_verified}" '.email_verified = $email_verified'
    ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false
  done

  echo "==> Check login fails when email_verified is not set"
  update_oidc_user 'del(.email_verified)'
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  # No identity should have been created by the failed logins.
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com'")" = 0 ]

  # Mark the email as verified.
  update_oidc_user '.email_verified = true'

  # This should succeed.
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc

  # The user should now be logged in and their email should show in the "auth_user_name" field.
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted"'
  lxc query oidc:/1.0 | jq --exit-status '.auth_user_name == "test-user@example.com"'

  # OIDC user should be added to identities table.
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com' AND auth_method = 2")" = 1 ]

  sub_test "Verify an unverified email cannot be used to take over an existing identity"
  lxc remote remove oidc

  # Another IdP user (different subject) claims the same email address without having verified it. This must fail and
  # the existing identity must remain pinned to the original subject.
  update_oidc_user '.name = "other-user" | .email_verified = false'
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com' AND json_extract(metadata, '$.subject') = 'test-user'")" = 1 ]

  sub_test "Verify email_verified claim string values"
  # Delete the identity so that the email address is checked again (subjects of known identities are not re-checked
  # via /userinfo).
  lxc auth identity delete oidc/test-user@example.com
  set_oidc test-user test-user@example.com
  update_oidc_user '.email_verified = "true"'
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted" and .auth_user_name == "test-user@example.com"'
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com'")" = 1 ]
  update_oidc_user '.email_verified = true'

  sub_test "Verify access token audience"
  lxc remote remove oidc
  lxc config set oidc.audience=lxd-test-audience

  # mini-oidc only sets the client ID as the audience by default. This should fail.
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  # The audience does not contain the configured audience. This should fail.
  update_oidc_user '.audience = ["some-other-audience"]'
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  # The audience contains the configured audience. This should succeed.
  update_oidc_user '.audience = ["some-other-audience", "lxd-test-audience"]'
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted" and .auth_user_name == "test-user@example.com"'

  # Check the access token issued by mini-oidc contains the expected audience.
  #
  # Here we're getting the access token, then getting the payload (middle section - JWTs have three base64 encoded
  # sections delimited by a '.') and decoding it.
  #
  # If base64 -d returns an error we ignore it and pipe stderr to /dev/null, this is because the JWT does not contain
  # "=" padding at the end. When base64 encounters this, it returns what it was able to decode and an error.
  #
  # If any of this fails, the payload variable will be empty and the jq assertion below will fail.
  payload="$(jq --raw-output --exit-status '.access_token' "${LXD_CONF}/oidctokens/oidc.json" | cut -d. -f2 | base64 -d 2>/dev/null || true)"
  jq --exit-status '.aud | sort == ["device", "lxd-test-audience", "some-other-audience"]' <<< "${payload}"

  # The audience is checked when verifying the bearer token. Removing the audience from future tokens should not
  # affect the existing access token.
  update_oidc_user 'del(.audience)'
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted"'

  # A new login should fail.
  lxc remote remove oidc
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  # Unsetting the audience should allow login again.
  lxc config unset oidc.audience
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted"'

  # Cleanup OIDC
  lxc auth identity delete oidc/test-user@example.com
  lxc remote remove oidc
  lxc config set oidc.issuer="" oidc.client.id=""
  kill_oidc
}
