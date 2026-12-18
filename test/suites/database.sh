# Test restore database backups after a failed upgrade.
test_database_restore() {
  local LXD_RESTORE_DIR
  LXD_RESTORE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"

  spawn_lxd "${LXD_RESTORE_DIR}" true

  # Set a config value before the broken upgrade.
  LXD_DIR="${LXD_RESTORE_DIR}" lxc config set core.https_allowed_credentials=true

  shutdown_lxd "${LXD_RESTORE_DIR}"

  # Simulate a broken update by dropping in a buggy patch.global.sql
  cat << EOF > "${LXD_RESTORE_DIR}/database/patch.global.sql"
UPDATE config SET value='false' WHERE key='core.https_allowed_credentials';
INSERT INTO broken(n) VALUES(1);
EOF

  # Starting LXD fails.
  ! LXD_DIR="${LXD_RESTORE_DIR}" lxd --logfile "${LXD_RESTORE_DIR}/lxd.log" "${SERVER_DEBUG-}" 2>&1 || false

  # Remove the broken patch
  rm -f "${LXD_RESTORE_DIR}/database/patch.global.sql"

  # Restore the backup
  mv "${LXD_RESTORE_DIR}/database/global" "${LXD_RESTORE_DIR}/database/global.old"
  mv "${LXD_RESTORE_DIR}/database/global.bak" "${LXD_RESTORE_DIR}/database/global"

  # Restart the daemon and check that our previous settings are still there
  respawn_lxd "${LXD_RESTORE_DIR}" true
  [ "$(LXD_DIR="${LXD_RESTORE_DIR}" lxc config get core.https_allowed_credentials)" = "true" ]

  kill_lxd "${LXD_RESTORE_DIR}"
}

test_database_no_disk_space() {
  local LXD_NOSPACE_DIR
  LXD_NOSPACE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"

  # Mount a tmpfs with limited space in the global database directory. A big file
  # takes the free space, so dqlite runs out of space when it grows its log and
  # database transactions fail.
  GLOBAL_DB_DIR="${LXD_NOSPACE_DIR}/database/global"
  BIG_FILE="${GLOBAL_DB_DIR}/bigfile"
  mkdir -p "${GLOBAL_DB_DIR}"
  mount -t tmpfs -o size=16M tmpfs "${GLOBAL_DB_DIR}"

  spawn_lxd "${LXD_NOSPACE_DIR}" true

  (
    set -e
    # shellcheck disable=SC2034,SC2030
    LXD_DIR="${LXD_NOSPACE_DIR}"

    lxc init --empty c

    # A 256KiB value keeps each request below the request body size limit but
    # still fills a database log segment quickly.
    DATA="${LXD_NOSPACE_DIR}/data"
    head -c 262144 < /dev/zero | tr '\0' '\141' > "${DATA}"

    # Take the free space in the database directory. cat stops with a non-zero
    # status when the tmpfs is full.
    ! cat /dev/zero > "${BIG_FILE}" || false

    # Overwrite one key so the config stays small while dqlite appends every
    # write to its log. A write fails once dqlite must grow the log and finds no
    # free space. A unique prefix makes each value different.
    for i in $(seq 200); do
        if ! printf 'v%d' "${i}" | cat - "${DATA}" | lxc config set c user.prop -; then
            break
        fi
    done

    # Make sure the loop stopped early because `lxc config set` failed.
    [ "${i}" -lt 200 ]

    # Commands that write to the database keep failing.
    ! lxc config set c user.prop - < "${DATA}" || false

    # Removing the big file makes the database happy again.
    rm "${BIG_FILE}"
    lxc config set c user.prop - < "${DATA}"
    lxc delete c
  )

  # XXX: forcibly kill LXD as it takes a long time to shut down due to
  # LXD/dqlite recovery from the out of disk space condition.
  # Use lazy umount to allow umounting before LXD is killed.
  umount --lazy "${GLOBAL_DB_DIR}"
  kill_lxd "${LXD_NOSPACE_DIR}"
}
