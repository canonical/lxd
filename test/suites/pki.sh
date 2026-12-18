# shellcheck disable=2031
test_pki() {
  if [ ! -d "/usr/share/easy-rsa/" ]; then
    echo "==> SKIP: The pki test requires easy-rsa to be installed"
    return
  fi

  # Setup the PKI.
  cp -R /usr/share/easy-rsa "${TEST_DIR}/pki"
  (
    set -e
    cd "${TEST_DIR}/pki"

    cat << EOF > vars
set_var EASYRSA_ALGO ec
set_var EASYRSA_BATCH yes
EOF

    # shellcheck disable=SC1091
    if [ -e pkitool ]; then
        . ./vars
        ./clean-all
        ./pkitool --initca
        ./pkitool lxd-client
        ./pkitool lxd-client-revoked
        # This will revoke the certificate but fail in the end as it tries to then verify the revoked certificate.
        ./revoke-full lxd-client-revoked || true
    else
        ./easyrsa init-pki
        echo "lxd" | ./easyrsa build-ca nopass
        ./easyrsa gen-crl
        ./easyrsa build-client-full restricted nopass
        ./easyrsa build-client-full restricted-new nopass
        ./easyrsa build-client-full unrestricted nopass
        ./easyrsa build-client-full ca-trusted nopass
        ./easyrsa build-client-full metrics-ca nopass
        ./easyrsa build-client-full prior-revoked nopass
        mkdir keys
        cp pki/private/* keys/
        cp pki/issued/* keys/
        cp pki/ca.crt keys/
        echo "yes" | ./easyrsa revoke prior-revoked
        ./easyrsa gen-crl
        cp pki/crl.pem keys/

        # easy-rsa cannot issue a CRL that is already expired, so use openssl directly.
        cat << EOF > crl.cnf
[ca]
default_ca = lxd
[lxd]
database = ${TEST_DIR}/pki/pki/index.txt
default_md = sha256
crl_extensions = crl_ext
[crl_ext]
authorityKeyIdentifier = keyid:always
EOF
        openssl ca -config crl.cnf -gencrl -keyfile pki/private/ca.key -cert pki/ca.crt -crl_lastupdate 20200101000000Z -crl_nextupdate 20200102000000Z -out keys/crl-expired.pem
    fi
  )

  # Setup the daemon.
  LXD5_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  chmod +x "${LXD5_DIR}"
  spawn_lxd "${LXD5_DIR}" true
  LXD5_ADDR=$(cat "${LXD5_DIR}/lxd.addr")

  # Add a certificate to the trust store that is not signed by the CA before enabling CA mode.
  token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo --quiet --project default)"
  lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password "${token}"

  # Shutdown LXD. The CA certificate and revokation list must be present at start up to enable PKI.
  shutdown_lxd "${LXD5_DIR}"
  cp "${TEST_DIR}/pki/keys/ca.crt" "${LXD5_DIR}/server.ca"
  cp "${TEST_DIR}/pki/keys/crl.pem" "${LXD5_DIR}/ca.crl"
  respawn_lxd "${LXD5_DIR}" true

  # New tmp directory for lxc client config.
  LXC5_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)

  # Confirm that a valid client certificate works.
  (
    set -e
    # shellcheck disable=2030
    export LXD_CONF="${LXC5_DIR}"

    ### Unrestricted CA signed client certificate with `core.trust_ca_certificates` disabled.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/unrestricted.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/unrestricted.key" "${LXD_CONF}/client.key"
    cp "${TEST_DIR}/pki/keys/ca.crt" "${LXD_CONF}/client.ca"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"

    # Try adding remote using an incorrect token. This should fail even though the client certificate
    # has been signed by the CA because `core.trust_ca_certificates` is not enabled.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password=bar || false

    # Add remote using the correct token.
    # This should work because the client certificate is signed by the CA.
    token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo -q)"
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password "${token}"

    # Should have trust store entry because `core.trust_ca_certificates` is disabled.
    lxc_remote config trust ls pki-lxd: | grep unrestricted

    # The certificate was not restricted, so should be able to view server config
    lxc_remote info pki-lxd: | grep -F 'core.https_address'
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq -e '.metadata.config."core.https_address"'

    sub_test "Verify an expired CRL rejects a trusted client certificate that it does not list"

    # Restart LXD with the expired CRL.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/keys/crl-expired.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "not authorized"'

    # The warning is not repeated for every rejected request.
    [ "$(grep -cF 'certificate revocation list is outside of its validity period' "${LXD5_DIR}/lxd.log")" = 1 ]

    # The local unix socket is not affected.
    LXD_DIR="${LXD5_DIR}" lxc query /1.0 | jq --exit-status '.auth == "trusted"'

    # Restart LXD with the current CRL to restore access.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/keys/crl.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true
    [ "$(lxc_remote config get pki-lxd: core.https_address)" = "${LXD5_ADDR}" ]

    # Revoke the client certificate
    cd "${TEST_DIR}/pki" && "${TEST_DIR}/pki/easyrsa" --batch revoke unrestricted keyCompromise && "${TEST_DIR}/pki/easyrsa" gen-crl && cd -

    # Restart LXD with the revoked certificate in the CRL.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/pki/crl.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    # Revoked certificate no longer has access even though it is in the trust store.
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    [ "$(curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq -e -r '.error')" = "not authorized" ]

    # Remove cert from truststore.
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    LXD_DIR="${LXD5_DIR}" lxc config trust remove "${fingerprint}"
    lxc_remote remote remove pki-lxd


    ### Restricted CA signed client certificate with `core.trust_ca_certificates` disabled.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/restricted.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/restricted.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"

    # Try adding remote using an incorrect token. This should fail even though the client certificate
    # has been signed by the CA because `core.trust_ca_certificates` is not enabled.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password=bar || false

    # Add remote using the correct token (restricted).
    # This should work because the client certificate is signed by the CA.
    token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo --quiet --restricted)"
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password "${token}"

    # Should have a trust store entry because `core.trust_ca_certificates` is disabled.
    lxc_remote config trust ls pki-lxd: | grep restricted

    # The certificate was restricted, so should not be able to view server config
    ! lxc_remote info pki-lxd: | grep -F 'core.https_address' || false
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq -e '.metadata.config."core.https_address"' || false

    # Enable `core.trust_ca_certificates`.
    LXD_DIR=${LXD5_DIR} lxc config set core.trust_ca_certificates true

    # The certificate was restricted, so should not be able to view server config even though `core.trust_ca_certificates` is now enabled.
    ! lxc_remote info pki-lxd: | grep -F 'core.https_address' || false
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq -e '.metadata.config."core.https_address"' || false

    # A restricted CA-signed client must not delete its own trust store entry to escape its restrictions and be
    # re-authenticated as an unrestricted client via `core.trust_ca_certificates` (GHSA-q3xj-r9qq-p638).
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    ! lxc_remote config trust remove "pki-lxd:${fingerprint}" || false
    LXD_DIR="${LXD5_DIR}" lxc config trust list --format csv | grep -F "client,foo,restricted,$(printf '%.12s' "${fingerprint}")"
    # Presenting the same certificate directly must still not grant unrestricted access.
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # Nor must it replace the certificate of its own trust store entry with another CA-signed certificate, which would
    # remove the current certificate from the trust store the same as deleting the entry (GHSA-q3xj-r9qq-p638).
    ! lxc_remote query -X PATCH "pki-lxd:/1.0/certificates/${fingerprint}" --data "$(jq --exit-status --null-input --arg cert "$(< "${TEST_DIR}/pki/keys/restricted-new.crt")" '{certificate: $cert}')" || false
    LXD_DIR="${LXD5_DIR}" lxc config trust list --format csv | grep -F "client,foo,restricted,$(printf '%.12s' "${fingerprint}")"
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false
    # An update that keeps the current certificate is still allowed.
    lxc_remote query -X PATCH "pki-lxd:/1.0/certificates/${fingerprint}" --data '{}'

    # Revoke the client certificate
    cd "${TEST_DIR}/pki" && "${TEST_DIR}/pki/easyrsa" --batch revoke restricted keyCompromise && "${TEST_DIR}/pki/easyrsa" gen-crl && cd -

    # Restart LXD with the revoked certificate in the CRL.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/pki/crl.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    # Revoked certificate no longer has access even though it is in the trust store.
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    [ "$(curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq -e -r '.error')" = "not authorized" ]

    # Remove cert from truststore.
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    LXD_DIR="${LXD5_DIR}" lxc config trust remove "${fingerprint}"
    lxc_remote remote remove pki-lxd

    # Unset `core.trust_ca_certificates`.
    LXD_DIR=${LXD5_DIR} lxc config unset core.trust_ca_certificates


    ### CA signed certificate with `core.trust_ca_certificates` enabled.

    # NOTE: These certificates cannot be restricted/unrestricted because no trust store entries are created for them.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/ca-trusted.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/ca-trusted.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"

    # Enable `core.trust_ca_certificates`.
    LXD_DIR=${LXD5_DIR} lxc config set core.trust_ca_certificates true

    # Add remote using a CA-signed client certificate, and not providing a token.
    # This should succeed because `core.trust_ca_certificates` is enabled.
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate

    # Client cert should not be present in trust store.
    ! lxc_remote config trust ls pki-lxd: | grep ca-trusted || false

    # Remove remote
    lxc_remote remote remove pki-lxd

    # Add the remote again using an incorrect token.
    # This should succeed as is the same as the test above but with an incorrect token rather than no token.
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password=bar

    # Client cert should not be present in trust store.
    ! lxc_remote config trust ls pki-lxd: | grep ca-trusted || false

    # The certificate is trusted as root because `core.trust_ca_certificates` is enabled.
    lxc_remote info pki-lxd: | grep -F 'core.https_address'
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq -e '.metadata.config."core.https_address"'

    sub_test "Verify an event stream of a PKI client is closed when its certificate is added to the trust store"
    # The certificate then authenticates through the restricted trust store entry instead (GHSA-q3xj-r9qq-p638).
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    tls_stream_open "${LXD5_ADDR}" "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" /1.0/events websocket "Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ=="
    kill -0 "${TLS_STREAM_PID}"
    LXD_DIR="${LXD5_DIR}" lxc config trust add "${LXD_CONF}/client.crt" --restricted
    tls_stream_wait_closed "${TLS_STREAM_PID}"
    LXD_DIR="${LXD5_DIR}" lxc config trust remove "${fingerprint}"

    sub_test "Verify an event stream of a PKI client is closed when core.trust_ca_certificates is disabled"
    tls_stream_open "${LXD5_ADDR}" "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" /1.0/events websocket "Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ=="
    kill -0 "${TLS_STREAM_PID}"

    # Unset `core.trust_ca_certificates` (this should work because the certificate is trusted as root as `core.trust_ca_certificates` is still enabled).
    lxc_remote config unset pki-lxd: core.trust_ca_certificates
    tls_stream_wait_closed "${TLS_STREAM_PID}"

    # Check that we no longer have access.
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    [ "$(curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq -e -r '.error')" = "not authorized" ]

    # Re-enable `core.trust_ca_certificates`.
    LXD_DIR=${LXD5_DIR} lxc config set core.trust_ca_certificates true

    # Revoke the client certificate
    cd "${TEST_DIR}/pki" && "${TEST_DIR}/pki/easyrsa" --batch revoke ca-trusted keyCompromise && "${TEST_DIR}/pki/easyrsa" gen-crl && cd -

    # Restart LXD with the revoked certificate.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/pki/crl.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    # Check that we no longer have access (certificate was previously trusted, but is now revoked).
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    [ "$(curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq -e -r '.error')" = "not authorized" ]

    # Remove remote.
    lxc remote remove pki-lxd

    ### CA signed metrics certificate with `core.trust_ca_certificates` enabled (GHSA-q3xj-r9qq-p638).

    # A metrics certificate is only allowed to reach the `/1.0/metrics` route. With `core.trust_ca_certificates`
    # enabled, the CA signature must not promote it to an unrestricted client on other routes.

    # Set up the client config.
    cp "${TEST_DIR}/pki/keys/metrics-ca.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/metrics-ca.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"

    # Add the CA-signed certificate to the trust store as a metrics certificate.
    LXD_DIR="${LXD5_DIR}" lxc config trust add "${LXD_CONF}/client.crt" --type=metrics
    LXD_DIR="${LXD5_DIR}" lxc config trust list --format csv | grep -E "^metrics,.*,$(printf '%.12s' "${fingerprint}"),"

    # The metrics certificate can reach the metrics endpoint.
    [ "$(curl -s -o /dev/null -w "%{http_code}" --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/metrics")" = "200" ]

    # But it must not be authenticated as an unrestricted client on a non-metrics route, despite the CA signature and
    # `core.trust_ca_certificates` being enabled. It is untrusted there.
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

    # Cleanup.
    LXD_DIR="${LXD5_DIR}" lxc config trust remove "${fingerprint}"

    ### CA signed certificate that has been revoked prior to connecting to LXD.
    # `core.trust_ca_certificates` is currently enabled.

    # Replace the client certificate with a revoked certificate in the CRL.
    cp "${TEST_DIR}/pki/keys/prior-revoked.crt" "${LXC5_DIR}/client.crt"
    cp "${TEST_DIR}/pki/keys/prior-revoked.key" "${LXC5_DIR}/client.key"

    # Try adding a remote using a revoked client certificate, and the correct token.
    # This should fail, and the revoked certificate should not be added to the trust store.
    token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo -q)"
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password "${token}" || false
    ! lxc config trust ls | grep prior-revoked || false

    # Try adding a remote using a revoked client certificate, and an incorrect token.
    # This should fail, as if the certificate is revoked and token is wrong then no access should be allowed.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password=incorrect || false

    # Unset `core.trust_ca_certificates` and re-test, there should be no change in behaviour as the certificate is revoked.
    LXD_DIR=${LXD5_DIR} lxc config unset core.trust_ca_certificates

    # Try adding a remote using a revoked client certificate, and the correct token.
    # This should fail, and the revoked certificate should not be added to the trust store.
    token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo -q)"
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password "${token}" || false
    ! lxc config trust ls | grep prior-revoked || false

    # Try adding a remote using a revoked client certificate, and an incorrect token.
    # This should fail, as if the certificate is revoked and token is wrong then no access should be allowed.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate --password=incorrect || false

    # Check we can't access anything with the revoked certificate.
    [ "$(curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq -e -r '.error')" = "not authorized" ]
  )

  # Confirm that we cannot add a remote using a certificate that is not signed by the CA.
  # Outside of the subshell above, `LXD_CONF` is not set to `LXD5_DIR` where the CA trusted certs are.
  # Since we added a certificate to the trust store prior to enabling PKI, the certificates in current `LXD_CONF` are
  # in the trust store, but not signed by the CA. So here we are checking that mTLS for a client does not work when CA
  # mode is enabled.
  token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo -q)"
  ! lxc_remote remote add pki-lxd2 "${LXD5_ADDR}" --accept-certificate --password "${token}" || false

  # Confirm that the certificate we added earlier cannot authenticate with LXD.
  lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
  ! lxc_remote ls pki-lxd: || false
  cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
  [ "$(curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq -e -r '.error')" = "not authorized" ]

  ### Show that mTLS still works for server certificates:

  # Trick LXD into thinking the client cert is a server certificate.
  LXD_DIR="${LXD5_DIR}" lxd sql global "UPDATE certificates SET type = 2 WHERE fingerprint = '$(cert_fingerprint "${LXD_CONF}/client.crt")'"
  shutdown_lxd "${LXD5_DIR}"
  respawn_lxd "${LXD5_DIR}" true

  # A server certificate should have root access, so we can see server configuration.
  lxc_remote info pki-lxd: | grep -F 'core.https_address'
  curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq -e '.metadata.config."core.https_address"'

  # Clean up.

  rm "${LXD_CONF}/client.pem"
  lxc remote rm pki-lxd

  kill_lxd "${LXD5_DIR}"
}
