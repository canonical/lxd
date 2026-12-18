# shellcheck disable=2031
test_pki() {
  # Setup the PKI.
  cp -R /usr/share/easy-rsa "${TEST_DIR}/pki"
  (
    set -e
    cd "${TEST_DIR}/pki"

    cat << EOF > vars
set_var EASYRSA_ALGO ec
set_var EASYRSA_BATCH yes
EOF

    ./easyrsa init-pki
    echo "lxd" | ./easyrsa build-ca nopass
    ./easyrsa gen-crl
    ./easyrsa build-client-full restricted nopass
    ./easyrsa build-client-full restricted-new nopass
    ./easyrsa build-client-full unrestricted nopass
    ./easyrsa build-client-full fine-grained nopass
    ./easyrsa build-client-full fine-grained-new nopass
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
  )

  # Setup the daemon.
  LXD5_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD5_DIR}" true
  LXD5_ADDR=$(< "${LXD5_DIR}/lxd.addr")

  # Add a certificate to the trust store that is not signed by the CA before enabling CA mode.
  token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo --quiet --project default)"
  lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}"

  cert_common_name="$(openssl x509 -noout -subject -in "${LXD_CONF}/client.crt" -nameopt multiline | awk -F' = ' '/commonName/ {print $2}')"
  LXD_DIR="${LXD5_DIR}" lxc config trust list --format csv | grep -F "client,foo,${cert_common_name},$(cert_fingerprint "${LXD_CONF}/client.crt" | cut -c1-12)"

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
    export LXD_DIR="${LXD5_DIR}"

    ### Unrestricted CA signed client certificate with `core.trust_ca_certificates` disabled.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/unrestricted.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/unrestricted.key" "${LXD_CONF}/client.key"
    cp "${TEST_DIR}/pki/keys/ca.crt" "${LXD_CONF}/client.ca"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"

    # Try adding remote using an incorrect token. This should fail even though the client certificate
    # has been signed by the CA because `core.trust_ca_certificates` is not enabled.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token=bar || false

    # Add remote using the correct token.
    # This should work because the client certificate is signed by the CA.
    token="$(lxc config trust add --name bar -q)"
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}"

    # Should have trust store entry because `core.trust_ca_certificates` is disabled.
    lxc_remote config trust list pki-lxd: --format csv | grep -F "client,bar,unrestricted,$(printf '%.12s' "${fingerprint}")"
    [ "$(lxc config trust list --format csv | wc -l)" = 2 ]

    # The certificate was not restricted, so should be able to view server config
    [ "$(lxc_remote config get pki-lxd: core.https_address)" != "" ]
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"'

    sub_test "Verify an expired CRL rejects a trusted client certificate that it does not list"

    # Restart LXD with the expired CRL.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/keys/crl-expired.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'

    # The warning is not repeated for every rejected request.
    [ "$(grep -cF 'certificate revocation list is outside of its validity period' "${LXD5_DIR}/lxd.log")" = 1 ]

    # The local unix socket is not affected.
    lxc query /1.0 | jq --exit-status '.auth == "trusted"'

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
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'

    # Remove cert from truststore.
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    lxc config trust remove "${fingerprint}"
    lxc_remote remote remove pki-lxd
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    # The certificate is now revoked, we shouldn't be able to re-add it.
    token="$(lxc config trust add --name snap -q)"
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}" || false
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    ### Restricted CA signed client certificate with `core.trust_ca_certificates` disabled.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/restricted.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/restricted.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"

    # Try adding remote using an incorrect token. This should fail even though the client certificate
    # has been signed by the CA because `core.trust_ca_certificates` is not enabled.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token=bar || false

    # Add remote using the correct token (restricted).
    # This should work because the client certificate is signed by the CA.
    token="$(lxc config trust add --name baz --quiet --restricted)"
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}"

    # Should have a trust store entry because `core.trust_ca_certificates` is disabled.
    lxc_remote config trust list pki-lxd: --format csv | grep -F "client,baz,restricted,$(printf '%.12s' "${fingerprint}")"
    [ "$(lxc config trust list --format csv | wc -l)" = 2 ]

    # The certificate was restricted, so should not be able to view server config
    [ "$(lxc_remote config get pki-lxd: core.https_address || echo fail)" = "" ]
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # Enable `core.trust_ca_certificates`.
    lxc config set core.trust_ca_certificates true

    # The certificate was restricted, so should not be able to view server config even though `core.trust_ca_certificates` is now enabled.
    [ "$(lxc_remote config get pki-lxd: core.https_address || echo fail)" = "" ]
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # A restricted CA-signed client must not delete its own trust store entry to escape its restrictions and be
    # re-authenticated as an unrestricted PKI client via `core.trust_ca_certificates` (GHSA-q3xj-r9qq-p638).
    ! lxc_remote config trust remove "pki-lxd:${fingerprint}" || false
    [ "$(lxc config trust list --format csv | wc -l)" = 2 ]
    # Presenting the same certificate directly must still not grant unrestricted access.
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # Nor must it replace the certificate of its own trust store entry with another CA-signed certificate, which would
    # remove the current certificate from the trust store the same as deleting the entry (GHSA-q3xj-r9qq-p638).
    ! lxc_remote query -X PATCH "pki-lxd:/1.0/certificates/${fingerprint}" --data "$(jq --exit-status --null-input --arg cert "$(< "${TEST_DIR}/pki/keys/restricted-new.crt")" '{certificate: $cert}')" || false
    lxc config trust list --format csv | grep -F "client,baz,restricted,$(printf '%.12s' "${fingerprint}")"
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
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'

    # Remove cert from truststore.
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    lxc config trust remove "${fingerprint}"
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]
    lxc_remote remote remove pki-lxd

    # Unset `core.trust_ca_certificates`.
    lxc config unset core.trust_ca_certificates

    # The certificate is now revoked, we shouldn't be able to re-add it.
    token="$(lxc config trust add --name crackle -q)"
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}" || false
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    ### Fine-grained TLS identity with `core.trust_ca_certificates` disabled.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/fine-grained.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/fine-grained.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"

    # Try adding remote using an incorrect token. This should fail even though the client certificate
    # has been signed by the CA because `core.trust_ca_certificates` is not enabled.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token=bar || false

    # Add remote using the correct token.
    # This should work because the client certificate is signed by the CA.
    token="$(lxc auth identity create tls/fizz --quiet)"
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}"

    # Should be shown in `identity list` because `core.trust_ca_certificates` is disabled.
    lxc_remote auth identity list pki-lxd: --format csv | grep -F "tls,Client certificate,fizz,${fingerprint}"

    # Should not be shown `lxc config trust list` because it is a fine-grained identity that can't be managed via this subcommand.
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    # The identity is not a member of any groups, so should not be able to view server config
    [ "$(lxc_remote config get pki-lxd: core.https_address || echo fail)" = "" ]
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # Enable `core.trust_ca_certificates`.
    lxc config set core.trust_ca_certificates true

    # The identity is not a member of any groups, so should not be able to view server config even though `core.trust_ca_certificates` is now enabled.
    [ "$(lxc_remote config get pki-lxd: core.https_address || echo fail)" = "" ]
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # The identity must not replace its own certificate with another CA-signed certificate. The current certificate
    # would leave the trust store and be re-authenticated as an unrestricted PKI client (GHSA-q3xj-r9qq-p638).
    new_cert="$(jq --exit-status --null-input --arg cert "$(< "${TEST_DIR}/pki/keys/fine-grained-new.crt")" '{tls_certificate: $cert}')"
    ! lxc_remote query -X PATCH "pki-lxd:/1.0/auth/identities/tls/${fingerprint}" --data "${new_cert}" || false
    ! lxc_remote query -X PUT "pki-lxd:/1.0/auth/identities/tls/${fingerprint}" --data "${new_cert}" || false
    lxc auth identity list --format csv | grep -F "tls,Client certificate,fizz,${fingerprint}"
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # Nor must it delete its own identity, which removes the certificate from the trust store the same way.
    ! lxc_remote query -X DELETE "pki-lxd:/1.0/auth/identities/tls/${fingerprint}" || false
    lxc auth identity list --format csv | grep -F "tls,Client certificate,fizz,${fingerprint}"
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false

    # Permission to delete or edit identities is not enough either. Only a client that can edit the server
    # configuration may delete or replace a certificate in the trust store, its own or another one, while
    # `core.trust_ca_certificates` is enabled.
    lxc auth group create identity-managers
    lxc auth group permission add identity-managers server can_delete_identities
    lxc auth group permission add identity-managers server can_edit_identities
    lxc auth identity group add "tls/${fingerprint}" identity-managers
    lxc config trust add "${TEST_DIR}/pki/keys/restricted-new.crt" --name legacy-ca --restricted --projects default
    legacy_fingerprint="$(cert_fingerprint "${TEST_DIR}/pki/keys/restricted-new.crt")"
    new_legacy_cert="$(jq --exit-status --null-input --arg cert "$(< "${TEST_DIR}/pki/keys/fine-grained-new.crt")" '{certificate: $cert}')"
    new_cert_with_groups="$(jq --exit-status --null-input --arg cert "$(< "${TEST_DIR}/pki/keys/fine-grained-new.crt")" '{tls_certificate: $cert, groups: ["identity-managers"]}')"
    ! lxc_remote query -X DELETE "pki-lxd:/1.0/auth/identities/tls/${fingerprint}" || false
    ! lxc_remote query -X PATCH "pki-lxd:/1.0/auth/identities/tls/${fingerprint}" --data "${new_cert}" || false
    ! lxc_remote query -X PUT "pki-lxd:/1.0/auth/identities/tls/${fingerprint}" --data "${new_cert_with_groups}" || false
    lxc auth identity list --format csv | grep -F "tls,Client certificate,fizz,${fingerprint}"
    ! lxc_remote query -X DELETE "pki-lxd:/1.0/certificates/${legacy_fingerprint}" || false
    ! lxc_remote query -X PATCH "pki-lxd:/1.0/certificates/${legacy_fingerprint}" --data "${new_legacy_cert}" || false
    lxc config trust list --format csv | grep -F "client,legacy-ca,restricted-new,$(printf '%.12s' "${legacy_fingerprint}")"
    ! curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"' || false
    lxc config trust remove "${legacy_fingerprint}"
    lxc auth group delete identity-managers

    # Revoke the client certificate
    cd "${TEST_DIR}/pki" && "${TEST_DIR}/pki/easyrsa" --batch revoke fine-grained keyCompromise && "${TEST_DIR}/pki/easyrsa" gen-crl && cd -

    # Restart LXD with the revoked certificate in the CRL.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/pki/crl.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    # Revoked certificate no longer has access even though it is in the trust store.
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'

    # Remove cert from truststore.
    lxc auth identity delete "tls/${fingerprint}"
    lxc_remote remote remove pki-lxd

    # Unset `core.trust_ca_certificates`.
    lxc config unset core.trust_ca_certificates

    # The certificate is now revoked, we can create a pending identity.
    token="$(lxc auth identity create tls/buzz --quiet)"
    lxc auth identity list --format csv | grep -F 'tls,Client certificate (pending),buzz'
    # But adding the remote will not work
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}" || false
    # And the identity should still be pending.
    lxc auth identity list --format csv | grep -F 'tls,Client certificate (pending),buzz'

    # The pending TLS identity can be deleted
    lxc auth identity delete tls/buzz

    ### CA signed certificate with `core.trust_ca_certificates` enabled.

    # NOTE: These certificates cannot be restricted/unrestricted because no trust store entries are created for them.

    # Set up the client config
    cp "${TEST_DIR}/pki/keys/ca-trusted.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/ca-trusted.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"

    # Enable `core.trust_ca_certificates`.
    lxc config set core.trust_ca_certificates true

    # Add remote using a CA-signed client certificate, and not providing a token.
    # This should succeed because `core.trust_ca_certificates` is enabled.
    lxc_remote remote add pki-lxd "${LXD5_ADDR}" --accept-certificate

    # Client cert should not be present in trust store.
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    # The certificate is trusted as root because `core.trust_ca_certificates` is enabled.
    [ "$(lxc_remote config get pki-lxd: core.https_address)" != "" ]
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"'

    sub_test "Verify an event stream of a PKI client is closed when its certificate is added to the trust store"
    # The certificate then authenticates through the restricted trust store entry instead (GHSA-q3xj-r9qq-p638).
    tls_stream_open "${LXD5_ADDR}" "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" /1.0/events websocket "Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ=="
    kill -0 "${TLS_STREAM_PID}"
    lxc config trust add "${LXD_CONF}/client.crt" --restricted
    tls_stream_wait_closed "${TLS_STREAM_PID}"
    lxc config trust remove "${fingerprint}"

    sub_test "Verify an event stream of a PKI client is closed when core.trust_ca_certificates is disabled"
    tls_stream_open "${LXD5_ADDR}" "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" /1.0/events websocket "Sec-WebSocket-Version: 13" "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ=="
    kill -0 "${TLS_STREAM_PID}"

    # Unset `core.trust_ca_certificates` (this should work because the certificate is trusted as root as `core.trust_ca_certificates` is still enabled).
    lxc_remote config unset pki-lxd: core.trust_ca_certificates
    tls_stream_wait_closed "${TLS_STREAM_PID}"

    # Check that we no longer have access.
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'

    # Re-enable `core.trust_ca_certificates`.
    lxc config set core.trust_ca_certificates true

    # Revoke the client certificate
    cd "${TEST_DIR}/pki" && "${TEST_DIR}/pki/easyrsa" --batch revoke ca-trusted keyCompromise && "${TEST_DIR}/pki/easyrsa" gen-crl && cd -

    # Restart LXD with the revoked certificate.
    shutdown_lxd "${LXD5_DIR}"
    cp "${TEST_DIR}/pki/pki/crl.pem" "${LXD5_DIR}/ca.crl"
    respawn_lxd "${LXD5_DIR}" true

    # Check that we no longer have access (certificate was previously trusted, but is now revoked).
    lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
    ! lxc_remote ls pki-lxd: || false
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'

    # Remove remote.
    lxc remote remove pki-lxd

    ### CA signed metrics certificate with `core.trust_ca_certificates` enabled (GHSA-q3xj-r9qq-p638).

    # A metrics certificate is only allowed to reach the `/1.0/metrics` route. With `core.trust_ca_certificates`
    # enabled, the CA signature must not promote it to an unrestricted PKI client on other routes.

    # Set up the client config.
    cp "${TEST_DIR}/pki/keys/metrics-ca.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/keys/metrics-ca.key" "${LXD_CONF}/client.key"
    cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"

    # Add the CA-signed certificate to the trust store as a metrics certificate.
    lxc config trust add "${LXD_CONF}/client.crt" --type=metrics
    lxc config trust list --format csv | grep -E "^metrics,.*,$(printf '%.12s' "${fingerprint}"),"
    [ "$(lxc config trust list --format csv | wc -l)" = 2 ]

    # Enable `core.trust_ca_certificates`.
    lxc config set core.trust_ca_certificates true

    # The metrics certificate can reach the metrics endpoint.
    [ "$(curl -s -o /dev/null -w "%{http_code}" --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/metrics")" = "200" ]

    # But it must not be authenticated as an unrestricted PKI client on a non-metrics route, despite the CA
    # signature and `core.trust_ca_certificates` being enabled. It is untrusted there.
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

    # Cleanup.
    lxc config trust remove "${fingerprint}"
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    ### CA signed certificate that has been revoked prior to connecting to LXD.
    # `core.trust_ca_certificates` is currently enabled.

    # Replace the client certificate with a revoked certificate in the CRL.
    cp "${TEST_DIR}/pki/keys/prior-revoked.crt" "${LXC5_DIR}/client.crt"
    cp "${TEST_DIR}/pki/keys/prior-revoked.key" "${LXC5_DIR}/client.key"

    # Try adding a remote using a revoked client certificate, and the correct token.
    # This should fail, and the revoked certificate should not be added to the trust store.
    token="$(lxc config trust add --name spam -q)"
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}" || false
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    # Try adding a remote using a revoked client certificate, and an incorrect token.
    # This should fail, as if the certificate is revoked and token is wrong then no access should be allowed.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token=incorrect || false

    # Unset `core.trust_ca_certificates` and re-test, there should be no change in behaviour as the certificate is revoked.
    lxc config unset core.trust_ca_certificates

    # Try adding a remote using a revoked client certificate, and the correct token.
    # This should fail, and the revoked certificate should not be added to the trust store.
    token="$(lxc config trust add --name ham -q)"
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}" || false
    [ "$(lxc config trust list --format csv | wc -l)" = 1 ]

    # The revoked certificate is not valid when an identity token is used either.
    token="$(lxc auth identity create tls/pop --quiet)"
    lxc auth identity list --format csv | grep -F 'tls,Client certificate (pending),pop'
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token "${token}" || false
    lxc auth identity list --format csv | grep -F 'tls,Client certificate (pending),pop'
    lxc auth identity delete tls/pop


    # Try adding a remote using a revoked client certificate, and an incorrect token.
    # This should fail, as if the certificate is revoked and token is wrong then no access should be allowed.
    ! lxc_remote remote add pki-lxd "${LXD5_ADDR}" --token=incorrect || false

    # Check we can't access anything with the revoked certificate.
    curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'
  )

  # Confirm that we cannot add a remote using a certificate that is not signed by the CA.
  # Outside of the subshell above, `LXD_CONF` is not set to `LXD5_DIR` where the CA trusted certs are.
  # Since we added a certificate to the trust store prior to enabling PKI, the certificates in current `LXD_CONF` are
  # in the trust store, but not signed by the CA. So here we are checking that mTLS for a client does not work when CA
  # mode is enabled.
  token="$(LXD_DIR=${LXD5_DIR} lxc config trust add --name foo -q)"
  ! lxc_remote remote add pki-lxd2 "${LXD5_ADDR}" --token "${token}" || false
  [ "$(LXD_DIR="${LXD5_DIR}" lxc config trust list --format csv | wc -l)" = 1 ]

  # Confirm that the certificate we added earlier cannot authenticate with LXD.
  lxc_remote info pki-lxd: | grep -F 'auth: untrusted'
  ! lxc_remote ls pki-lxd: || false
  cat "${LXD_CONF}/client.crt" "${LXD_CONF}/client.key" > "${LXD_CONF}/client.pem"
  curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0/instances" | jq --exit-status '.error == "Forbidden"'


  ### Show that mTLS still works for server certificates:

  # Trick LXD into thinking the client cert is a server certificate.
  LXD_DIR="${LXD5_DIR}" lxd sql global "UPDATE identities SET type = 3 WHERE identifier = '$(cert_fingerprint "${LXD_CONF}/client.crt")'"
  LXD_DIR="${LXD5_DIR}" lxc query -X POST "/internal/identity-cache-refresh"

  # A server certificate should have root access, so we can see server configuration.
  [ "$(lxc_remote config get pki-lxd: core.https_address)" != "" ]
  curl -s --cert "${LXD_CONF}/client.pem" --cacert "${LXD5_DIR}/server.crt" "https://${LXD5_ADDR}/1.0" | jq --exit-status '.metadata.config."core.https_address"'

  ### CA signed server certificate and `client.ca`: no certificate prompt.

  # Issue a server certificate that is valid for 127.0.0.1 so that the CA alone can verify it.
  (
    set -e
    cd "${TEST_DIR}/pki"
    ./easyrsa --subject-alt-name="IP:127.0.0.1" build-server-full ca-server nopass
    ./easyrsa build-client-full ca-auto nopass
  )

  LXD6_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
  cp "${TEST_DIR}/pki/pki/issued/ca-server.crt" "${LXD6_DIR}/server.crt"
  cp "${TEST_DIR}/pki/pki/private/ca-server.key" "${LXD6_DIR}/server.key"
  cp "${TEST_DIR}/pki/pki/ca.crt" "${LXD6_DIR}/server.ca"
  cp "${TEST_DIR}/pki/pki/crl.pem" "${LXD6_DIR}/ca.crl"
  spawn_lxd "${LXD6_DIR}" false
  LXD6_ADDR="$(< "${LXD6_DIR}/lxd.addr")"
  LXD_DIR="${LXD6_DIR}" lxc config set core.trust_ca_certificates true
  server_fingerprint="$(cert_fingerprint "${LXD6_DIR}/server.crt")"

  # Check the setup: the CA alone must verify the server certificate for 127.0.0.1.
  curl -s --cacert "${TEST_DIR}/pki/pki/ca.crt" "https://${LXD6_ADDR}/1.0" | jq --exit-status '.metadata.auth == "untrusted"'

  LXC6_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
  (
    set -e
    # shellcheck disable=2030
    export LXD_CONF="${LXC6_DIR}"
    cp "${TEST_DIR}/pki/pki/issued/ca-auto.crt" "${LXD_CONF}/client.crt"
    cp "${TEST_DIR}/pki/pki/private/ca-auto.key" "${LXD_CONF}/client.key"

    sub_test "Verify a CA signed server certificate is prompted for without client.ca"
    out="$(CLIENT_DEBUG="" SHELL_TRACING="" lxc_remote remote add pki-ca "${LXD6_ADDR}" < /dev/null 2>&1 || true)"
    echo "${out}" | grep -F "Certificate fingerprint: ${server_fingerprint}"
    [ ! -e "${LXD_CONF}/servercerts/pki-ca.crt" ]

    sub_test "Verify client.ca trusts a CA signed server certificate without prompting"
    cp "${TEST_DIR}/pki/pki/ca.crt" "${LXD_CONF}/client.ca"
    out="$(CLIENT_DEBUG="" SHELL_TRACING="" lxc_remote remote add pki-ca "${LXD6_ADDR}" < /dev/null 2>&1)"
    if echo "${out}" | grep -F "Certificate fingerprint"; then
      echo "ERROR: Unexpected certificate prompt with client.ca present"
      exit 1
    fi

    [ ! -e "${LXD_CONF}/servercerts/pki-ca.crt" ]
    lxc_remote info pki-ca: | grep -F 'auth: trusted'
    lxc_remote remote remove pki-ca
  )

  kill_lxd "${LXD6_DIR}"

  # Clean up.

  rm "${LXD_CONF}/client.pem"
  lxc remote rm pki-lxd

  kill_lxd "${LXD5_DIR}"
}

test_pki_mldsa() {
  local sig_algs
  sig_algs="$(openssl list -signature-algorithms)"
  if ! grep -Fi 'ML-DSA-65' <<< "${sig_algs}" > /dev/null || ! grep -Fi 'ML-DSA-87' <<< "${sig_algs}" > /dev/null; then
    if (
      # shellcheck source=/dev/null
      . /etc/os-release
      # XXX: Revisit this threshold once OpenSSL 3.5 is backported to Ubuntu 24.04.
      [ "${ID}" = ubuntu ] && dpkg --compare-versions "${VERSION_ID:-0}" ge 26.04
    ); then
      echo "Ubuntu 26.04 and later require OpenSSL ML-DSA-65 and ML-DSA-87 support" >&2
      return 1
    fi

    export TEST_UNMET_REQUIREMENT="OpenSSL ML-DSA-65 and ML-DSA-87 support is required"
    return
  fi

  local dir client_dir address fingerprint new_cert
  dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
  client_dir="$(mktemp -d -p "${TEST_DIR}" XXX)"

  sub_test "Verify ML-DSA-65 enrollment, ML-DSA-87 rotation and daemon restart"

  openssl req -x509 -newkey ML-DSA-87 -noenc -days 1 -subj /CN=mldsa-ca \
    -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign \
    -keyout "${client_dir}/ca.key" -out "${dir}/server.ca"
  spawn_lxd "${dir}" false
  address="$(< "${dir}/lxd.addr")"

  # Issue both client identities outside LXD and use the regular CLI for each handshake.
  # Go reads the seed-only PKCS#8 encoding of ML-DSA private keys.
  openssl req -new -newkey ML-DSA-65 -provparam ml-dsa.output_formats=seed-only -noenc -subj /CN=client \
    -addext extendedKeyUsage=clientAuth -keyout "${client_dir}/client.key" -out "${client_dir}/client.csr"
  openssl x509 -req -in "${client_dir}/client.csr" -CA "${dir}/server.ca" -CAkey "${client_dir}/ca.key" \
    -copy_extensions copy -days 1 -out "${client_dir}/client.crt"

  openssl req -new -newkey ML-DSA-87 -provparam ml-dsa.output_formats=seed-only -noenc -subj /CN=next \
    -addext extendedKeyUsage=clientAuth -keyout "${client_dir}/next.key" -out "${client_dir}/next.csr"
  openssl x509 -req -in "${client_dir}/next.csr" -CA "${dir}/server.ca" -CAkey "${client_dir}/ca.key" \
    -copy_extensions copy -days 1 -out "${client_dir}/next.crt"

  fingerprint="$(cert_fingerprint "${client_dir}/client.crt")"
  LXD_DIR="${dir}" lxc config trust add "${client_dir}/client.crt" --name mldsa
  LXD_CONF="${client_dir}" lxc_remote remote add pqc "${address}" --accept-certificate
  LXD_CONF="${client_dir}" lxc_remote query pqc:/1.0 | jq --exit-status '.auth == "trusted"'

  new_cert="$(jq --exit-status -n --rawfile cert "${client_dir}/next.crt" '{certificate: $cert, name: "mldsa", type: "client"}')"
  LXD_DIR="${dir}" lxc query --request PUT --data "${new_cert}" "/1.0/certificates/${fingerprint}"
  LXD_CONF="${client_dir}" lxc_remote query pqc:/1.0 | jq --exit-status '.auth == "untrusted"'
  mv "${client_dir}/next.crt" "${client_dir}/client.crt"
  mv "${client_dir}/next.key" "${client_dir}/client.key"

  shutdown_lxd "${dir}"
  respawn_lxd "${dir}" true
  LXD_CONF="${client_dir}" lxc_remote query pqc:/1.0 | jq --exit-status '.auth == "trusted"'

  sub_test "Verify OpenSSL client authentication with an ML-DSA-87 leaf"

  # OpenSSL honors Go's signature_algorithms_cert extension, so sign the ML-DSA-87 leaf with an ECDSA CA.
  openssl req -x509 -newkey EC -pkeyopt ec_paramgen_curve:P-384 -noenc -days 1 -subj /CN=ecdsa-ca \
    -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign \
    -keyout "${client_dir}/ec-ca.key" -out "${dir}/server.ca"
  openssl req -new -newkey ML-DSA-87 -noenc -subj /CN=curl-client \
    -addext extendedKeyUsage=clientAuth -keyout "${client_dir}/curl.key" -out "${client_dir}/curl.csr"
  openssl x509 -req -in "${client_dir}/curl.csr" -CA "${dir}/server.ca" -CAkey "${client_dir}/ec-ca.key" \
    -copy_extensions copy -days 1 -out "${client_dir}/curl.crt"

  shutdown_lxd "${dir}"
  respawn_lxd "${dir}" true
  curl --silent --show-error --fail --cacert "${dir}/server.crt" \
    --cert "${client_dir}/curl.crt" --key "${client_dir}/curl.key" "https://${address}/1.0" \
    | jq --exit-status '.metadata.auth == "untrusted"'
  LXD_DIR="${dir}" lxc config trust add "${client_dir}/curl.crt" --name mldsa-curl
  curl --silent --show-error --fail --cacert "${dir}/server.crt" \
    --cert "${client_dir}/curl.crt" --key "${client_dir}/curl.key" "https://${address}/1.0" \
    | jq --exit-status '.metadata.auth == "trusted"'

  kill_lxd "${dir}"
}
