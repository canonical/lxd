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
  oidc_port="$(< "${TEST_DIR}/oidc.port")"
  # Ensure a clean state before testing validation & rollback
  lxc config unset oidc.issuer
  lxc config unset oidc.client.id

  # Should be failed on wrong issuer.
  ! lxc config set oidc.issuer="http://127.0.0.1:22" oidc.client.id="device" || false # Wrong port
  ! lxc config set "oidc.issuer=http://127.0.0.1:${oidc_port}/wrong-path" "oidc.client.id=device" || false # Invalid path
  ! lxc config set "oidc.issuer=https://idp.example.com/" "oidc.client.id=device" || false # Invalid host
  ! lxc config set "oidc.issuer=http://127.0.0.1:$(< "${TEST_DIR}/oidc.port")/" "oidc.device.client.id=device" || false # Cannot set device client ID without client ID.


  # Should remain empty as above tests failed.
  [ -z "$(lxc config get oidc.client.id || echo fail)" ]
  [ -z "$(lxc config get oidc.issuer || echo fail)" ]

  lxc config set "oidc.issuer=http://127.0.0.1:${oidc_port}/" "oidc.client.id=$(uuidgen)" "oidc.device.client.id=device" # Valid Configuration

  ! lxc config unset oidc.client.id || false # Can't remove client ID without removing device client ID first.
  ! lxc config set oidc.issuer="" oidc.client.id="" || false # Can't remove client ID without removing device client ID first.
  curl -s -X PATCH --unix-socket "${LXD_DIR}/unix.socket" --data '{"config": {"oidc.client.id":""}}' lxd/1.0 | \
    jq --exit-status '.error_code == 400 and .error == "\"oidc.device.client.id\" cannot be set if \"oidc.client.id\" is unset"' # Can't remove client ID without removing device client ID first.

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

  # A session should have been created.
  [ "$(lxc auth oidc-session list --format csv test-user@example.com | wc -l)" = 1 ]

  # A session cookie should be saved
  jq --exit-status '."127.0.0.1"."127.0.0.1;/;session" | .Name == "session" and .Path == "/" and .Secure and .HttpOnly and .Persistent and .HostOnly and .Domain == "127.0.0.1" and .SameSite == "SameSite=Strict"' "${LXD_CONF}/jars/oidc"

  # Get the JWT payload.
  #
  # Here we're getting the value of the cookie, then getting the payload (middle section - JWTs have three base64
  # encoded sections delimited by a '.') and decoding it.
  #
  # If base64 -d returns an error we ignore it and pipe stderr to /dev/null, this is because the JWT does not contain
  # "=" padding at the end. When base64 encounters this, it returns what it was able to decode and an error.
  #
  # If any of this fails, the payload variable will be empty and the jq assertions below will fail.
  payload="$(jq --raw-output --exit-status '."127.0.0.1"."127.0.0.1;/;session".Value' "${LXD_CONF}/jars/oidc" | cut -d. -f2 | base64 -d 2>/dev/null || true)"

  cluster_uuid="$(lxc config get volatile.uuid)"
  session_uuid="$(lxc auth oidc-session list --format csv test-user@example.com | cut -d, -f3)"
  jq --exit-status --arg cluster_uuid "${cluster_uuid}" --arg session_uuid "${session_uuid}" '.iss == "lxd:"+$cluster_uuid and .sub == $session_uuid and (.aud | length) == 1 and .aud[0] == "lxd:"+$cluster_uuid' <<< "${payload}"

  # Shutdown mini-oidc and restart LXD.
  kill_oidc
  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  # LXD was not able to instantiate an OIDC verifier at startup.
  lxc query /1.0 | jq --exit-status '.auth_methods == ["tls", "bearer"]'

  # The user should not be able to authenticate even though their session is still valid
  # because the OIDC verifier is not available. Via the CLI, the user cannot even call endpoints that allow untrusted
  # requests because the X-LXD-authenticated header is being set by the client.
  [ "$("${_LXC}" query oidc:/1.0 2>&1 1>/dev/null)" = "Error: Forbidden" ]

  # Restart mini-oidc using the same port. This function already sleeps for 3 seconds to ensure everything is up.
  # LXD is attempting to perform discovery in the background and should succeed by the time the function exits.
  spawn_oidc "${oidc_port}"

  # Set up the user file (it was deleted on kill_oidc).
  set_oidc test-user test-user@example.com

  # OIDC authentication should now be available.
  lxc_remote query /1.0 | jq --exit-status '.auth_methods == ["tls", "bearer", "oidc"]'

  # The user should now be logged in.
  lxc_remote query oidc:/1.0 | jq --exit-status '.auth == "trusted"'

  sub_test "Verify email_verified claim string values"
  lxc remote remove oidc
  update_oidc_user '.email_verified = "true"'
  lxc remote add --accept-certificate oidc "${LXD_ADDR}" --auth-type oidc
  lxc query oidc:/1.0 | jq --exit-status '.auth == "trusted" and .auth_user_name == "test-user@example.com"'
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
  # See above for an explanation of how the JWT payload is decoded.
  payload="$(jq --raw-output --exit-status '.access_token' "${LXD_CONF}/oidctokens/oidc.json" | cut -d. -f2 | base64 -d 2>/dev/null || true)"
  jq --exit-status '.aud | sort == ["device", "lxd-test-audience", "some-other-audience"]' <<< "${payload}"

  # The audience is only checked when verifying a bearer token. Removing the audience from future tokens should not
  # affect the existing session.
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
  lxc config set oidc.issuer="" oidc.client.id="" oidc.device.client.id=""
  kill_oidc
}
