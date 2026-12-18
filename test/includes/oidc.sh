# mini-oidc related test helpers.

spawn_oidc() {
  local port=${1:-}

  # Return if OIDC is already set up.
  [ -e "${TEST_DIR}/oidc.pid" ] && return

  if [ "${port}" = "" ]; then
    port="$(local_tcp_port)"
  fi

  echo "${port}" > "${TEST_DIR}/oidc.port"
  mini-oidc "${port}" "${TEST_DIR}/oidc.user" &
  echo $! > "${TEST_DIR}/oidc.pid"

  sleep 3
}

kill_oidc() {
  [ ! -e "${TEST_DIR}/oidc.pid" ] && return

  kill_go_proc "$(< "${TEST_DIR}/oidc.pid")"
  rm -f "${TEST_DIR}/oidc.pid"
  rm -f "${TEST_DIR}/oidc.port"
  rm -f "${TEST_DIR}/oidc.user"
}

# set_oidc writes the mini-oidc user file with the given name and optional email address.
# The email address is marked as verified. Use update_oidc_user to change it.
set_oidc() {
  local name="${1}"
  local email="${2:-}"

  jq --null-input --arg name "${name}" --arg email "${email}" \
    '{name: $name, email_verified: true} + (if $email == "" then {} else {email: $email} end)' > "${TEST_DIR}/oidc.user.tmp"
  mv "${TEST_DIR}/oidc.user.tmp" "${TEST_DIR}/oidc.user"
}

# update_oidc_user applies the given jq arguments to the mini-oidc user file.
# Supported fields are "name", "email", "email_verified" (any JSON value, omitted if unset), "audience" (a list
# of strings added to the access token audience), and "extra_claims" (an object of additional claims).
# Example: update_oidc_user '.email_verified = false'
update_oidc_user() {
  jq "$@" "${TEST_DIR}/oidc.user" > "${TEST_DIR}/oidc.user.tmp"
  mv "${TEST_DIR}/oidc.user.tmp" "${TEST_DIR}/oidc.user"
}
