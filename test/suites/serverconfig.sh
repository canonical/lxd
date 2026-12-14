test_server_config() {
  ensure_has_localhost_remote "${LXD_ADDR}"

  _server_config_password
  _server_config_access
  _server_config_storage
  _server_config_user_microcloud
}

_server_config_password() {
  lxc config set core.trust_password 123456

  config=$(lxc config show)
  echo "${config}" | grep -q "trust_password"
  echo "${config}" | grep -q -v "123456"

  lxc config unset core.trust_password
  lxc config show | grep -Fv "trust_password"

  # PATCH
  my_curl -X PATCH "https://${LXD_ADDR}/1.0" -d '{"config":{"core.https_address":"'"${LXD_ADDR}"'"}}' | jq -e '.status == "Success" and .status_code == 200'
}

_server_config_access() {
  # test untrusted server GET
  ! my_curl "https://$(< "${LXD_ADDR}")/1.0" | grep -wF "environment" || false

  # test authentication type, only tls is enabled by default
  curl --silent --unix-socket "$LXD_DIR/unix.socket" "lxd/1.0" | jq --exit-status '.metadata.auth_methods | .[] == "tls"'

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
}

_server_config_storage() {
  local lxd_backend output dv_conf dv_token

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "$lxd_backend" = "ceph" ]; then
    # The volume doesn't have to be present as the check errors after testing for the remote storage pool.
    ! lxc config set storage.backups_volume "${pool}/foo" | grep -F "Error: Failed validation of \"storage.backups_volume\": Remote storage pool \"${pool}\" cannot be used" || false
    ! lxc config set storage.images_volume "${pool}/foo" | grep -F "Error: Failed validation of \"storage.images_volume\": Remote storage pool \"${pool}\" cannot be used" || false

    return
  fi

  ensure_import_testimage
  pool=$(lxc profile device get default root pool)

  lxc init testimage foo
  lxc query --wait /1.0/containers/foo/backups -X POST -d '{"expires_at": "2100-01-01T10:00:00-05:00"}'

  # Record before
  BACKUPS_BEFORE=$(cd "${LXD_DIR}/backups/" && find . | sort)
  IMAGES_BEFORE=$(cd "${LXD_DIR}/images/" && find . | sort)

  lxc storage volume create "${pool}" backups
  lxc storage volume create "${pool}" images

  # Validate errors
  ! lxc config set storage.backups_volume foo/bar || false
  ! lxc config set storage.images_volume foo/bar || false
  ! lxc config set storage.backups_volume "${pool}/bar" || false
  ! lxc config set storage.images_volume "${pool}/bar" || false

  lxc storage volume snapshot "${pool}" backups
  lxc storage volume snapshot "${pool}" images
  ! lxc config set storage.backups_volume "${pool}/backups" || false
  ! lxc config set storage.images_volume "${pool}/images" || false

  lxc storage volume delete "${pool}" backups/snap0
  lxc storage volume delete "${pool}" images/snap0

  # Set the configuration
  lxc config set storage.backups_volume "${pool}/backups"
  lxc config set storage.images_volume "${pool}/images"

  # Validate the symlinks point to new locations
  [ "$(realpath "${LXD_DIR}/backups")" = "${LXD_DIR}/storage-pools/${pool}/custom/default_backups" ]
  [ "$(realpath "${LXD_DIR}/images")" = "${LXD_DIR}/storage-pools/${pool}/custom/default_images" ]

  # Record after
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

  # Validate more errors
  ! lxc storage volume delete "${pool}" backups || false
  ! lxc storage volume delete "${pool}" images || false
  ! lxc storage volume rename "${pool}" backups backups1 || false
  ! lxc storage volume rename "${pool}" images images1 || false
  ! lxc storage volume snapshot "${pool}" backups || false
  ! lxc storage volume snapshot "${pool}" images || false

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

  # Unset the config and remove the volumes
  lxc config set storage.backups_volume="" storage.images_volume=""
  lxc storage volume delete "${pool}" backups
  lxc storage volume delete "${pool}" images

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
  lxc delete -f foo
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
