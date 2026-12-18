test_request_body_limit() {
  ensure_has_localhost_remote "${LXD_ADDR}"

  # Build a request body larger than the 8MiB limit.
  oversized="$(mktemp -p "${TEST_DIR}" XXX)"
  printf '{"name":"oversized","source":{"type":"none"},"config":{"user.blob":"' > "${oversized}"
  head -c 9437184 /dev/zero | tr '\0' 'A' >> "${oversized}"
  printf '"}}' >> "${oversized}"

  sub_test "Oversized body on a normal endpoint is rejected"
  code="$(my_curl -o /dev/null -w '%{http_code}' -X POST "https://${LXD_ADDR}/1.0/profiles" --data-binary @"${oversized}")"
  if [ "${code}" != "400" ] && [ "${code}" != "413" ]; then
    echo "ERROR: oversized profile body not rejected (HTTP ${code})"
    return 1
  fi

  # The oversized profile must not exist.
  if lxc profile show oversized >/dev/null 2>&1; then
    echo "ERROR: oversized profile was created"
    return 1
  fi

  sub_test "Oversized JSON body on an upload endpoint is rejected"
  code="$(my_curl -o /dev/null -w '%{http_code}' -X POST "https://${LXD_ADDR}/1.0/instances" --data-binary @"${oversized}")"
  if [ "${code}" != "400" ] && [ "${code}" != "413" ]; then
    echo "ERROR: oversized instance body not rejected (HTTP ${code})"
    return 1
  fi

  # The router caps the body before authentication, so an unauthenticated client cannot make the
  # daemon allocate from an oversized body on a public endpoint. POST /1.0/certificates decodes the
  # body first and answers 403 for a valid small untrusted request. The oversized body has its bulk
  # in fields the certificate struct does not define, so without the limit it would decode and reach
  # the 403 trust check. A 400 or 413 confirms the limit stopped it before the handler ran.
  sub_test "Oversized body on an unauthenticated public endpoint is rejected before the handler"
  code="$(curl -k -s -o /dev/null -w '%{http_code}' -X POST "https://${LXD_ADDR}/1.0/certificates" --data-binary @"${oversized}")"
  if [ "${code}" != "400" ] && [ "${code}" != "413" ]; then
    echo "ERROR: oversized unauthenticated certificate body not rejected (HTTP ${code})"
    return 1
  fi

  # A parameterized octet-stream content type is exempt at the router because the handler streams such
  # uploads to disk. The instance create handler only streams an exact octet-stream header and decodes
  # the rest as JSON, so a parameterized header reaches a JSON decoder that bounds the body itself.
  sub_test "Oversized parameterized octet-stream on a JSON-fallback endpoint is bounded by the handler"
  code="$(my_curl -o /dev/null -w '%{http_code}' -X POST "https://${LXD_ADDR}/1.0/instances" -H 'Content-Type: application/octet-stream; charset=utf-8' --data-binary @"${oversized}")"
  if [ "${code}" != "400" ] && [ "${code}" != "413" ]; then
    echo "ERROR: oversized parameterized octet-stream instance body not rejected (HTTP ${code})"
    return 1
  fi

  rm -f "${oversized}"

  sub_test "A normal small request still succeeds"
  lxc profile create smallprofile
  lxc profile delete smallprofile
}
