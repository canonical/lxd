test_server_config() {
  ensure_has_localhost_remote "${LXD_ADDR}"

  _server_config_access
  _server_config_storage
  _server_config_storage_project
  _server_config_auth
  _server_config_cluster_uuid
  _server_config_user_microcloud
  _server_config_ui_serving
}

_server_config_cluster_uuid() {
  # Validate that the cluster UUID cannot be changed

  # PUT
  ! lxc config unset volatile.uuid || false
  ! lxc config set volatile.uuid="$(uuidgen)" || false
  cluster_uuid="$(lxc config get volatile.uuid)"
  lxc config set volatile.uuid="${cluster_uuid}"

  # PATCH
  my_curl -X PATCH "https://${LXD_ADDR}/1.0" -d '{"config":{"core.https_address":"'"${LXD_ADDR}"'"}}' | jq --exit-status '.status == "Success" and .status_code == 200'
  my_curl -X PATCH "https://${LXD_ADDR}/1.0" -d '{"config":{"core.https_address":"'"${LXD_ADDR}"'","volatile.uuid":""}}' | jq --exit-status '.error == "The cluster UUID cannot be changed" and .error_code == 400'
  my_curl -X PATCH "https://${LXD_ADDR}/1.0" -d '{"config":{"core.https_address":"'"${LXD_ADDR}"'","volatile.uuid":"'"$(uuidgen)"'"}}' | jq --exit-status '.error == "The cluster UUID cannot be changed" and .error_code == 400'
  my_curl -X PATCH "https://${LXD_ADDR}/1.0" -d '{"config":{"core.https_address":"'"${LXD_ADDR}"'","volatile.uuid":"'"${cluster_uuid}"'"}}' | jq --exit-status '.status == "Success" and .status_code == 200'

  # Check that the cluster UUID matches the server UUID
  [ "$(< "${LXD_DIR}/server.uuid")" = "${cluster_uuid}" ]
}

_server_config_auth() {
  # Validate oidc.session.expiry cannot be set to less than one hour
  lxc config set oidc.session.expiry='1H'
  ! lxc config set oidc.session.expiry='59M 59S' || false
  lxc config set oidc.session.expiry='59M 60S'
  ! lxc config set oidc.session.expiry='3599S' || false
  lxc config set oidc.session.expiry='3600S'
  lxc config unset oidc.session.expiry

  # Validate core.auth_secret_expiry cannot be set to less than oidc.session.expiry
  # oidc.session.expiry is currently unset and defaults to one week.
  lxc config set core.auth_secret_expiry='1w'
  ! lxc config set core.auth_secret_expiry='6d 23H 59M 59S' || false
  lxc config set core.auth_secret_expiry='6d 23H 59M 60S'
  ! lxc config set core.auth_secret_expiry='1439M 59S' || false

  # Lower the oidc session expiry to one hour, then check that the auth secret expiry still
  # cannot be set to less than one day.
  lxc config set oidc.session.expiry='1H' core.auth_secret_expiry='1d'
  ! lxc config set core.auth_secret_expiry='23H 59M 59S' || false
  lxc config set core.auth_secret_expiry='23H 59M 60S'
  ! lxc config set core.auth_secret_expiry='1439M 59S' || false
  lxc config set core.auth_secret_expiry='1439M 60S'
  ! lxc config set core.auth_secret_expiry='86399S' || false
  lxc config set core.auth_secret_expiry='86400S'

  # Cleanup
  lxc config set oidc.session.expiry="" core.auth_secret_expiry=""
}

_server_config_access() {
  # test untrusted server GET
  local UNTRUSTED_GET
  UNTRUSTED_GET="$(curl --insecure --silent --fail-with-body "https://${LXD_ADDR}/1.0")"

  if [ -z "${UNTRUSTED_GET}" ]; then
    echo "Untrusted server GET returned an empty response"
    false
  fi

  if grep -wF "environment" <<< "${UNTRUSTED_GET}"; then
    echo "Untrusted server GET returned environment"
    false
  fi

  # test authentication type, only tls and bearer are enabled by default
  curl --silent --unix-socket "$LXD_DIR/unix.socket" "lxd/1.0" | jq --exit-status '.metadata.auth_methods == ["tls","bearer"]'

  # test Sec-Fetch-Site header validation.
  # We use PATCH request here because CSRF protection only examines unsafe state-changing requests (e.g. PATCH, POST, PUT, DELETE).
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -X PATCH -H 'Sec-Fetch-Site: same-origin' -d '{"config": {"core.shutdown_timeout": "10"}}' "lxd/1.0")" = "200" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -X PATCH -H 'Sec-Fetch-Site: cross-site' -d '{"config": {"core.shutdown_timeout": "10"}}' "lxd/1.0")" = "403" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -X PATCH -H 'Sec-Fetch-Site: same-site' -d '{"config": {"core.shutdown_timeout": "10"}}' "lxd/1.0")" = "403" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -X PATCH -H 'Sec-Fetch-Site: none' -d '{"config": {"core.shutdown_timeout": "10"}}' "lxd/1.0")" = "403" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -X PATCH -H 'Origin: https://evil.example' -d '{"config": {"core.shutdown_timeout": "10"}}' "lxd/1.0")" = "403" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -X PATCH -H 'User-Agent: Mozilla/5.0' -d '{"config": {"core.shutdown_timeout": "10"}}' "lxd/1.0")" = "403" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -H 'Sec-Fetch-Site: none' "lxd/1.0")" = "200" ]

  # test content type validation.
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -H "User-Agent: Mozilla/5.0" -H "Content-Type: application/json" "lxd/1.0")" = "200" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -H "User-Agent: Mozilla/5.0" -H "Content-Type: foo" "lxd/1.0")" = "415" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{http_code}" -o /dev/null -H "User-Agent: LXD" -H "Content-Type: foo" "lxd/1.0")" = "200" ]

  # test that the /ui redirect works
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -w "%{url_effective}" -o /dev/null --location -H "User-Agent: Mozilla/5.0" "lxd/")" = "http://lxd/ui/" ]

  sub_test "Verify /ui and /documentation return correct Content-Type when not served"
  # When LXD_UI is not set, /ui/ returns 503 with text/html, not application/json.
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{http_code}" "lxd/ui/")" = "503" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{content_type}" "lxd/ui/")" = "text/html" ]

  # When LXD_DOCUMENTATION is not set, /documentation/ returns 404 with application/json.
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{http_code}" "lxd/documentation/")" = "404" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{content_type}" "lxd/documentation/")" = "application/json" ]
}

_server_config_ui_serving() {
  # Regression test: LXD_UI and LXD_DOCUMENTATION files must be served as text/html,
  # not as application/json (which createCmd pre-sets before dispatching to handlers).
  local ui_dir doc_dir
  ui_dir="$(mktemp -d)"
  doc_dir="$(mktemp -d)"
  echo "<html><body>UI</body></html>" > "${ui_dir}/app.html"
  echo "<html><body>Docs</body></html>" > "${doc_dir}/guide.html"

  shutdown_lxd "${LXD_DIR}"
  LXD_UI="${ui_dir}" LXD_DOCUMENTATION="${doc_dir}" respawn_lxd "${LXD_DIR}" true

  sub_test "Verify /ui files are served as text/html (not application/json)"
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{http_code}" "lxd/ui/app.html")" = "200" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{content_type}" "lxd/ui/app.html")" = "text/html; charset=utf-8" ]

  sub_test "Verify /documentation files are served as text/html (not application/json)"
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{http_code}" "lxd/documentation/guide.html")" = "200" ]
  [ "$(curl --silent --unix-socket "$LXD_DIR/unix.socket" -o /dev/null -w "%{content_type}" "lxd/documentation/guide.html")" = "text/html; charset=utf-8" ]

  shutdown_lxd "${LXD_DIR}"
  respawn_lxd "${LXD_DIR}" true

  rm -rf "${ui_dir}" "${doc_dir}"
}

_server_config_storage() {
  local lxd_backend output dv_conf dv_token

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "$lxd_backend" = "ceph" ]; then
    # The volume doesn't have to be present as the check errors after testing for the remote storage pool.
    ! output=$(lxc config set storage.backups_volume "${pool}/foo" 2>&1) || false
    [[ "${output}" == "Error: Failed validation of \"storage.backups_volume\": Remote storage pool \"${pool}\" cannot be used" ]]
    ! output=$(lxc config set storage.images_volume "${pool}/foo" 2>&1) || false
    [[ "${output}" == "Error: Failed validation of \"storage.images_volume\": Remote storage pool \"${pool}\" cannot be used" ]]

    return
  fi

  ensure_import_testimage
  local pool
  pool="lxdtest-$(basename "${LXD_DIR}")"

  lxc init testimage foo
  lxc query --wait /1.0/instances/foo/backups -X POST -d '{"expires_at": "2100-01-01T10:00:00-05:00"}'

  # Record before
  BACKUPS_BEFORE=$(cd "${LXD_DIR}/backups/" && find . | sort)
  IMAGES_BEFORE=$(cd "${LXD_DIR}/images/" && find . | sort)

  lxc storage volume create "${pool}" backups
  lxc storage volume create "${pool}" images

  # Validate errors
  ! output=$(lxc config set storage.backups_volume foo/bar 2>&1) || false
  [[ "${output}" == *"Storage pool not found" ]]
  ! output=$(lxc config set storage.images_volume foo/bar 2>&1) || false
  [[ "${output}" == *"Storage pool not found" ]]
  ! output=$(lxc config set storage.backups_volume "${pool}/bar" 2>&1) || false
  [[ "${output}" == *"Storage volume not found" ]]
  ! output=$(lxc config set storage.images_volume "${pool}/bar" 2>&1) || false
  [[ "${output}" == *"Storage volume not found" ]]

  lxc storage volume snapshot "${pool}" backups
  lxc storage volume snapshot "${pool}" images
  ! output=$(lxc config set storage.backups_volume "${pool}/backups" 2>&1) || false
  [[ "${output}" == *"Storage volumes for use by LXD itself cannot have snapshots" ]]
  ! output=$(lxc config set storage.images_volume "${pool}/images" 2>&1) || false
  [[ "${output}" == *"Storage volumes for use by LXD itself cannot have snapshots" ]]

  lxc storage volume delete "${pool}" backups/snap0
  lxc storage volume delete "${pool}" images/snap0

  # Set the configuration
  lxc config set storage.backups_volume "${pool}/backups"
  lxc config set storage.images_volume "${pool}/images"

  # Regression test for the case where project deletion unmounted the daemon storage volume.
  lxc project create foo
  lxc project delete foo
  [ -d "${LXD_DIR}/storage-pools/${pool}/custom/default_images/images" ]

  # Validate the old location is really gone
  [ ! -e "${LXD_DIR}/backups" ]
  [ ! -e "${LXD_DIR}/images" ]

  # Record after
  BACKUPS_AFTER=$(cd "${LXD_DIR}/storage-pools/${pool}/custom/default_backups/backups" && find . | sort)
  IMAGES_AFTER=$(cd "${LXD_DIR}/storage-pools/${pool}/custom/default_images/images" && find . | sort)

  # Validate content
  if [ "${BACKUPS_BEFORE}" != "${BACKUPS_AFTER}" ]; then
    echo "Backups dir content mismatch"
    false
  fi

  if [ "${IMAGES_BEFORE}" != "${IMAGES_AFTER}" ]; then
    echo "Images dir content mismatch"
    false
  fi

  # Validate more errors
  _server_config_storage_assert_volume_in_use "${pool}" backups foo
  _server_config_storage_assert_volume_in_use "${pool}" images foo

  sub_test "Check daemon storage volumes require can_edit on server"
  lxc storage volume create "${pool}" notdaemon
  lxc auth group create daemon-volumes
  lxc auth group permission add daemon-volumes project default can_view
  lxc auth group permission add daemon-volumes project default storage_volume_manager
  dv_token="$(lxc auth identity create tls/daemon-volumes-user --quiet --group daemon-volumes)"
  dv_conf="$(mktemp -d -p "${TEST_DIR}" XXX)"
  LXD_CONF="${dv_conf}" gen_cert_and_key "client"
  LXD_CONF="${dv_conf}" lxc remote add dv "${dv_token}"

  # Volume level permissions are sufficient for volumes not used by the daemon.
  LXD_CONF="${dv_conf}" lxc_remote storage volume set "dv:${pool}" notdaemon user.fine=grained
  LXD_CONF="${dv_conf}" lxc_remote storage volume snapshot "dv:${pool}" notdaemon

  # Volume level permissions are sufficient to view a volume used by the daemon, but not to modify it.
  LXD_CONF="${dv_conf}" lxc_remote storage volume show "dv:${pool}" backups
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume set "dv:${pool}" backups user.fine=grained 2>&1)" || false
  [[ "${output}" == *"Forbidden" ]]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume snapshot "dv:${pool}" backups 2>&1)" || false
  [[ "${output}" == *"Forbidden" ]]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume export "dv:${pool}" backups "${TEST_DIR}/backups.tar.gz" 2>&1)" || false
  [[ "${output}" == *"Forbidden" ]]
  [ ! -e "${TEST_DIR}/backups.tar.gz" ]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume delete "dv:${pool}" backups 2>&1)" || false
  [[ "${output}" == *"Forbidden" ]]
  [ "$(lxc storage volume get "${pool}" backups user.fine || echo fail)" = "" ]

  # Volume level permissions are not sufficient to view backups or snapshots of a volume used by the daemon.
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote query "dv:/1.0/storage-pools/${pool}/volumes/custom/backups/backups/backup0" 2>&1)" || false
  [[ "${output}" == *"Forbidden" ]]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote query "dv:/1.0/storage-pools/${pool}/volumes/custom/backups/snapshots/snap0" 2>&1)" || false
  [[ "${output}" == *"Forbidden" ]]

  # With can_edit on server, the same restrictions apply as for an admin.
  lxc auth group permission add daemon-volumes server can_edit
  LXD_CONF="${dv_conf}" lxc_remote storage volume set "dv:${pool}" backups user.fine=grained
  [ "$(lxc storage volume get "${pool}" backups user.fine)" = "grained" ]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote storage volume set "dv:${pool}" backups security.shared=true 2>&1)" || false
  [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote query "dv:/1.0/storage-pools/${pool}/volumes/custom/backups/backups/backup0" 2>&1)" || false
  [[ "${output}" == *"Volume is in use by daemon and does not have backups or snapshots" ]]
  ! output="$(LXD_CONF="${dv_conf}" lxc_remote query "dv:/1.0/storage-pools/${pool}/volumes/custom/backups/snapshots/snap0" 2>&1)" || false
  [[ "${output}" == *"Volume is in use by daemon and does not have backups or snapshots" ]]

  lxc storage volume unset "${pool}" backups user.fine
  lxc auth identity delete tls/daemon-volumes-user
  lxc auth group delete daemon-volumes
  lxc storage volume delete "${pool}" notdaemon/snap0
  lxc storage volume delete "${pool}" notdaemon
  rm -rf "${dv_conf}"

  # Modify container and publish to image on custom volume.
  lxc start foo
  lxc exec foo -- touch /root/foo
  lxc stop -f foo
  lxc publish foo --alias fooimage

  # Init container from published image on custom volume.
  lxc init fooimage foo2
  lxc delete foo2
  lxc image delete fooimage

  # Put both storages on the same shared volume
  lxc storage volume create "${pool}" shared
  lxc config set storage.backups_volume="" storage.images_volume=""
  lxc config set storage.backups_volume "${pool}/shared"
  lxc config set storage.images_volume "${pool}/shared"

  # Unset the config and remove the volumes
  lxc config set storage.backups_volume="" storage.images_volume=""
  lxc storage volume delete "${pool}" backups
  lxc storage volume delete "${pool}" images
  lxc storage volume delete "${pool}" shared

  # Record again after unsetting
  BACKUPS_AFTER=$(cd "${LXD_DIR}/backups/" && find . | sort)
  IMAGES_AFTER=$(cd "${LXD_DIR}/images/" && find . | sort)

  # Validate content
  if [ "${BACKUPS_BEFORE}" != "${BACKUPS_AFTER}" ]; then
    echo "Backups dir content mismatch"
    false
  fi

  if [ "${IMAGES_BEFORE}" != "${IMAGES_AFTER}" ]; then
    echo "Images dir content mismatch"
    false
  fi

  # Cleanup
  lxc delete foo
}

# _server_config_storage_assert_volume_in_use asserts that a custom volume used for daemon storage cannot be
# deleted, renamed, snapshotted, restored, exported, copied, refreshed or attached to an instance or profile, and
# that only its size, description, and user keys can be changed.
_server_config_storage_assert_volume_in_use() {
  local pool="${1}"
  local vol="${2}"
  local instance="${3}"
  local output size

  ! output=$(lxc storage volume delete "${pool}" "${vol}" 2>&1) || false
  [[ "${output}" == *"Error: The storage volume is still in use" ]]
  ! output=$(lxc storage volume rename "${pool}" "${vol}" "${vol}1" 2>&1) || false
  [[ "${output}" == *"Error: Volume is used by LXD itself and cannot be renamed" ]]
  ! output=$(lxc storage volume snapshot "${pool}" "${vol}" 2>&1) || false
  [[ "${output}" == *"Error: Volume is in use by daemon and does not have backups or snapshots" ]]
  ! output=$(lxc storage volume export "${pool}" "${vol}" "${TEST_DIR}/${vol}.tar.gz" 2>&1) || false
  [[ "${output}" == *"Volume is in use by daemon and does not have backups or snapshots"* ]]
  [ ! -e "${TEST_DIR}/${vol}.tar.gz" ]
  ! output=$(lxc storage volume copy "${pool}/${vol}" "${pool}/${vol}-copy" 2>&1) || false
  [[ "${output}" == *"Volume is in use"* ]]
  ! output=$(lxc storage volume move "${pool}/${vol}" "${pool}/${vol}-copy" 2>&1) || false
  [[ "${output}" == *"Error: Volume is used by LXD itself and cannot be renamed"* ]]
  ! lxc storage volume show "${pool}" "${vol}-copy" || false
  lxc storage volume create "${pool}" "${vol}-src"
  ! output=$(lxc storage volume copy "${pool}/${vol}-src" "${pool}/${vol}" --refresh 2>&1) || false
  [[ "${output}" == *"Volume is in use"* ]]
  lxc storage volume delete "${pool}" "${vol}-src"
  ! output=$(lxc storage volume attach "${pool}" "${vol}" "${instance}" /mnt 2>&1) || false
  [[ "${output}" == *"Volume is in use"* ]]
  ! output=$(lxc profile device add default "${vol}" disk pool="${pool}" source="${vol}" path=/mnt 2>&1) || false
  [[ "${output}" == *"Volume is in use"* ]]

  # Only the size, description, and user.* config can be changed, via either PUT or PATCH.
  ! output=$(lxc storage volume set "${pool}" "${vol}" security.shared=true 2>&1) || false
  [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]
  ! output=$(lxc query -X PATCH "/1.0/storage-pools/${pool}/volumes/custom/${vol}" -d '{"config":{"security.shared":"true"}}' 2>&1) || false
  [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]
  ! output=$(lxc storage volume restore "${pool}" "${vol}" snap0 2>&1) || false
  [[ "${output}" == *"Error: Volume is used by LXD itself and only its size, description, and user keys can be changed" ]]
  [ "$(lxc storage volume get "${pool}" "${vol}" security.shared || echo fail)" = "" ]

  lxc query -X PATCH "/1.0/storage-pools/${pool}/volumes/custom/${vol}" -d '{"description":"Daemon storage"}'
  [ "$(lxc storage volume get "${pool}" "${vol}" --property description)" = "Daemon storage" ]
  lxc storage volume set "${pool}" "${vol}" --property description=""
  [ "$(lxc storage volume get "${pool}" "${vol}" --property description || echo fail)" = "" ]
  lxc storage volume set "${pool}" "${vol}" user.foo=bar
  [ "$(lxc storage volume get "${pool}" "${vol}" user.foo)" = "bar" ]

  # Grow the volume, as some drivers cannot shrink a mounted volume.
  size="$(lxc storage volume get "${pool}" "${vol}" size)"
  if [ -z "${size}" ]; then
    size="1GiB"
  else
    size="$(( $(numfmt --from=iec-i "${size%B}") + 67108864 ))"
  fi

  lxc storage volume set "${pool}" "${vol}" size="${size}"
  [ "$(lxc storage volume get "${pool}" "${vol}" size)" = "${size}" ]
}

_server_config_storage_project() {
  local lxd_backend pool output
  lxd_backend=$(storage_backend "$LXD_DIR")
  pool="lxdtest-$(basename "${LXD_DIR}")"

  lxc project create daemon-storage

  if [ "$lxd_backend" = "ceph" ]; then
    # The volume doesn't have to be present as the check errors after testing for the remote storage pool.
    ! output=$(lxc config set storage.project.daemon-storage.backups_volume "${pool}/foo" 2>&1) || false
    [[ "${output}" == "Error: Failed validation of \"storage.project.daemon-storage.backups_volume\": Remote storage pool \"${pool}\" cannot be used" ]]
    ! output=$(lxc config set storage.project.daemon-storage.images_volume "${pool}/foo" 2>&1) || false
    [[ "${output}" == "Error: Failed validation of \"storage.project.daemon-storage.images_volume\": Remote storage pool \"${pool}\" cannot be used" ]]

    lxc project delete daemon-storage
    return
  fi

  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc storage volume create "${pool}" project-backups
  lxc storage volume create "${pool}" project-images

  sub_test "Verify project daemon storage volume validation"
  ! output=$(lxc config set storage.project.daemon-storage.backups_volume foo/bar 2>&1) || false
  [[ "${output}" == *"Storage pool not found" ]]
  ! output=$(lxc config set storage.project.daemon-storage.images_volume foo/bar 2>&1) || false
  [[ "${output}" == *"Storage pool not found" ]]
  ! output=$(lxc config set storage.project.daemon-storage.backups_volume "${pool}/bar" 2>&1) || false
  [[ "${output}" == *"Storage volume not found" ]]
  ! output=$(lxc config set storage.project.daemon-storage.images_volume "${pool}/bar" 2>&1) || false
  [[ "${output}" == *"Storage volume not found" ]]

  lxc storage volume snapshot "${pool}" project-backups
  lxc storage volume snapshot "${pool}" project-images
  ! output=$(lxc config set storage.project.daemon-storage.backups_volume "${pool}/project-backups" 2>&1) || false
  [[ "${output}" == *"Storage volumes for use by LXD itself cannot have snapshots" ]]
  ! output=$(lxc config set storage.project.daemon-storage.images_volume "${pool}/project-images" 2>&1) || false
  [[ "${output}" == *"Storage volumes for use by LXD itself cannot have snapshots" ]]

  lxc storage volume delete "${pool}" project-backups/snap0
  lxc storage volume delete "${pool}" project-images/snap0

  sub_test "Verify volumes attached to instances or profiles cannot be used for project daemon storage"
  lxc storage volume attach "${pool}" project-backups c1 /mnt
  ! output=$(lxc config set storage.project.daemon-storage.backups_volume "${pool}/project-backups" 2>&1) || false
  [[ "${output}" == *"Storage volume \"${pool}/project-backups\" is attached to instance \"c1\" in project \"default\"" ]]
  ! output=$(lxc config set storage.backups_volume "${pool}/project-backups" 2>&1) || false
  [[ "${output}" == *"Storage volume \"${pool}/project-backups\" is attached to instance \"c1\" in project \"default\"" ]]
  [ "$(lxc config get storage.project.daemon-storage.backups_volume || echo fail)" = "" ]
  lxc storage volume detach "${pool}" project-backups c1

  lxc profile create daemon-storage
  lxc profile device add daemon-storage project-images disk pool="${pool}" source=project-images path=/mnt
  ! output=$(lxc config set storage.project.daemon-storage.images_volume "${pool}/project-images" 2>&1) || false
  [[ "${output}" == *"Storage volume \"${pool}/project-images\" is attached to profile \"daemon-storage\" in project \"default\"" ]]
  [ "$(lxc config get storage.project.daemon-storage.images_volume || echo fail)" = "" ]
  lxc profile delete daemon-storage

  # Profiles in projects without features.storage.volumes reference custom volumes in the default project.
  lxc project create daemon-storage-profiles -c features.profiles=true -c features.storage.volumes=false
  lxc profile device add default project-images disk pool="${pool}" source=project-images path=/mnt --project daemon-storage-profiles
  ! output=$(lxc config set storage.project.daemon-storage.images_volume "${pool}/project-images" 2>&1) || false
  [[ "${output}" == *"Storage volume \"${pool}/project-images\" is attached to profile \"default\" in project \"daemon-storage-profiles\"" ]]
  [ "$(lxc config get storage.project.daemon-storage.images_volume || echo fail)" = "" ]
  lxc profile device remove default project-images --project daemon-storage-profiles
  lxc project delete daemon-storage-profiles

  lxc config set storage.project.daemon-storage.backups_volume "${pool}/project-backups"
  lxc config set storage.project.daemon-storage.images_volume "${pool}/project-images"

  sub_test "Verify project daemon storage volumes cannot be modified, read or attached"
  _server_config_storage_assert_volume_in_use "${pool}" project-backups c1
  _server_config_storage_assert_volume_in_use "${pool}" project-images c1

  sub_test "Verify project daemon storage volumes are released after unsetting the configuration"
  lxc config set storage.project.daemon-storage.backups_volume="" storage.project.daemon-storage.images_volume=""
  lxc storage volume snapshot "${pool}" project-backups
  lxc storage volume delete "${pool}" project-backups/snap0
  lxc storage volume copy "${pool}/project-images" "${pool}/project-images-copy"
  lxc storage volume delete "${pool}" project-images-copy

  sub_test "Verify project daemon storage volumes are released after deleting the project"
  lxc config set storage.project.daemon-storage.backups_volume "${pool}/project-backups"
  _server_config_storage_assert_volume_in_use "${pool}" project-backups c1
  lxc project delete daemon-storage
  [ "$(lxc config get storage.project.daemon-storage.backups_volume || echo fail)" = "" ]

  # Cleanup
  lxc storage volume delete "${pool}" project-backups
  lxc storage volume delete "${pool}" project-images
  lxc delete c1
}

_server_config_user_microcloud() {
  # Set config key user.microcloud, which is readable by untrusted clients
  lxc config set user.microcloud true
  [ "$(lxc config get user.microcloud)" = "true" ]
  curl --silent --insecure "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.config["user.microcloud"] == "true"'

  # Set config key user.foo, which is not exposed to untrusted clients
  lxc config set user.foo bar
  [ "$(lxc config get user.foo)" = "bar" ]
  curl --silent --insecure "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.config["user.foo"] == null'

  # Unset all config and check it worked
  lxc config set user.microcloud="" user.foo=""
  [ "$(lxc config get user.microcloud || echo fail)" = "" ]
  [ "$(lxc config get user.foo || echo fail)" = "" ]
  curl --silent --insecure "https://${LXD_ADDR}/1.0" | jq --exit-status '.metadata.config == null'
}
