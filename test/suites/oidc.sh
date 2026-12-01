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

  sub_test "Verify a verified email with a different subject cannot take over an existing identity"
  # Another IdP user (different subject) claims the same email address and it is verified. Email verification passes,
  # so the login is rejected because the subject does not match the one pinned to the existing identity.
  update_oidc_user '.name = "other-user" | .email_verified = true'
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com' AND json_extract(metadata, '$.subject') = 'test-user'")" = 1 ]
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5")" = 1 ]

  # The original subject can still log in.
  update_oidc_user '.name = "test-user"'
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted" and .auth_user_name == "test-user@example.com"'
  lxc remote remove oidc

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

  sub_test "Verify custom email verification claim"
  # Subjects of known identities are not re-checked via /userinfo, so the identity must be deleted after each successful
  # login for the configured claim to be checked again.
  lxc remote remove oidc
  lxc auth identity delete oidc/test-user@example.com
  lxc config set oidc.email.verification_claim=custom_email_verified

  # The configured claim is not present. This should fail even though "email_verified" is true.
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false

  for value in false '"false"' '"no"' '"0"' '""' '"foo"' 0 1 null '{}' '[]'; do
    echo "==> Check login fails when custom_email_verified is ${value}"
    # shellcheck disable=SC2016 # $value is a jq variable.
    update_oidc_user --argjson value "${value}" '.extra_claims.custom_email_verified = $value'
    ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false
  done

  # No identity should have been created by the failed logins.
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com'")" = 0 ]

  # The "email_verified" claim is ignored when a different claim is configured.
  update_oidc_user '.email_verified = false'
  for value in true '"true"' '"1"' '"yes"' '"on"'; do
    echo "==> Check login succeeds when custom_email_verified is ${value}"
    # shellcheck disable=SC2016 # $value is a jq variable.
    update_oidc_user --argjson value "${value}" '.extra_claims.custom_email_verified = $value'
    lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
    lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted" and .auth_user_name == "test-user@example.com"'
    lxc remote remove oidc
    lxc auth identity delete oidc/test-user@example.com
  done

  sub_test "Verify email verification can be skipped"
  lxc config set oidc.email.verification_claim=none
  for value in false '"false"' null; do
    echo "==> Check login succeeds when email_verified is ${value} and verification is skipped"
    # shellcheck disable=SC2016 # $value is a jq variable.
    update_oidc_user --argjson value "${value}" '.email_verified = $value | del(.extra_claims)'
    lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
    lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted" and .auth_user_name == "test-user@example.com"'
    lxc remote remove oidc
    lxc auth identity delete oidc/test-user@example.com
  done

  # Reverting to the default should require "email_verified" again.
  lxc config unset oidc.email.verification_claim
  update_oidc_user '.email_verified = false'
  ! lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc || false
  [ "$(lxd sql global --format csv "SELECT COUNT(*) FROM identities WHERE type = 5 AND identifier = 'test-user@example.com'")" = 0 ]
  update_oidc_user '.email_verified = true'
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted"'

  sub_test "Verify oidc.issuer cannot be changed while OIDC identities exist"
  oidc_issuer="$(lxc config get oidc.issuer)"
  other_issuer="http://127.0.0.1:$(< "${TEST_DIR}/oidc.port")/other"
  ! lxc config set oidc.issuer="${other_issuer}" || false
  ! lxc config unset oidc.issuer || false
  ! lxc config set oidc.issuer="" oidc.client.id="" || false
  curl -s -X PATCH --unix-socket "${LXD_DIR}/unix.socket" --data "{\"config\": {\"oidc.issuer\": \"${other_issuer}\"}}" lxd/1.0 | \
    jq --exit-status '.error_code == 400 and .error == "OIDC issuer cannot be changed while OIDC identities exist"'
  [ "$(lxc config get oidc.issuer)" = "${oidc_issuer}" ]
  [ -n "$(lxc config get oidc.client.id)" ]

  # Setting the issuer to its current value is not a change.
  lxc config set oidc.issuer="${oidc_issuer}"
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted"'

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
