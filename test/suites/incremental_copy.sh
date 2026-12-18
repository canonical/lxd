test_incremental_copy() {
  local lxd_backend
  lxd_backend=$(storage_backend "$LXD_DIR")

  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  do_copy "" ""

  # cross-pool copy
  if [ "${lxd_backend}" != 'dir' ]; then
    # FIXME: Skip copies across old and new backends for now
    if ! storage_compatible "dir" "${lxd_backend}"; then
        true
        return
    fi

    local source_pool
    source_pool="lxdtest-$(basename "${LXD_DIR}")-dir-pool"
    lxc storage create "${source_pool}" dir
    do_copy "${source_pool}" "lxdtest-$(basename "${LXD_DIR}")"
    lxc storage rm "${source_pool}"
  fi
}

do_copy() {
  local source_pool=$1
  local target_pool=$2

  # Make sure the containers don't exist
  lxc rm -f c1 c2 || true

  if [ -z "${source_pool}" ]; then
    lxc init testimage c1
  else
    lxc init testimage c1 -s "${source_pool}"
  fi

  pool=
  if [ -n "${target_pool}" ]; then
    pool="-s ${target_pool}"
  fi

  # Initial copy
  # shellcheck disable=2086
  lxc copy c1 c2 ${pool}
  lxc start c1 c2

  # Target container may not be running when refreshing
  # shellcheck disable=2086
  ! lxc copy c1 c2 --refresh ${pool} || false

  # Create test file in c1
  lxc exec c1 -- touch /root/testfile1

  lxc stop -f c2

  # Refresh the container and validate the contents
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh ${pool}
  lxc start c2
  lxc exec c2 -- test -f /root/testfile1
  lxc stop -f c2

  # This will create snapshot c1/snap0
  lxc snapshot c1

  # Remove the testfile from c1 and refresh again
  lxc exec c1 -- rm /root/testfile1
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh --instance-only ${pool}
  lxc start c2
  ! lxc exec c2 -- test -f /root/testfile1 || false
  lxc stop -f c2

  # Check whether snapshot c2/snap0 has been created
  ! lxc config show c2/snap0 || false
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh ${pool}
  lxc config show c2/snap0

  # This will create snapshot c2/snap1
  lxc snapshot c2
  lxc config show c2/snap1

  # This should remove c2/snap1
  # shellcheck disable=2086
  lxc copy c1 c2 --refresh ${pool}
  ! lxc config show c2/snap1 || false

  # Reject snapshot with disallowed metadata entry on copy and refresh
  local effective_target_pool
  effective_target_pool="${target_pool}"
  if [ -z "${effective_target_pool}" ]; then
    effective_target_pool=$(lxc profile device get default root pool)
  fi

  local c1_templates_dir
  c1_templates_dir="$(realpath "${LXD_DIR}/containers/c1")/templates"
  mkdir -p "${c1_templates_dir}"
  ln -s /etc/shadow "${c1_templates_dir}/evil.tpl"
  lxc snapshot c1 snap-bad
  rm -f "${c1_templates_dir}/evil.tpl"
  lxc stop -f c1

  local copy_err
  # shellcheck disable=2086
  if copy_err="$(lxc copy c1 c-bad-copy ${pool} 2>&1)"; then
    echo "ERROR: Copying an instance with a disallowed entry in snapshot metadata unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${copy_err}" | grep -qF "disallowed entries"
  ! lxc info c-bad-copy || false
  ! lxc storage volume show "${effective_target_pool}" container/c-bad-copy || false
  ! lxc storage volume show "${effective_target_pool}" container/c-bad-copy/snap-bad || false
  [ ! -e "${LXD_DIR}/storage-pools/${effective_target_pool}/containers/c-bad-copy" ]
  [ ! -e "${LXD_DIR}/storage-pools/${effective_target_pool}/containers-snapshots/c-bad-copy/snap-bad" ]

  # shellcheck disable=2086
  if copy_err="$(lxc copy c1 c2 --refresh ${pool} 2>&1)"; then
    echo "ERROR: Refreshing an instance with a disallowed entry in snapshot metadata unexpectedly succeeded" >&2
    exit 1
  fi

  echo "${copy_err}" | grep -qF "disallowed entries"
  lxc info c2
  lxc storage volume show "${effective_target_pool}" container/c2
  lxc config show c2/snap0
  lxc storage volume show "${effective_target_pool}" container/c2/snap0
  ! lxc config show c2/snap-bad || false
  ! lxc storage volume show "${effective_target_pool}" container/c2/snap-bad || false
  [ ! -e "${LXD_DIR}/storage-pools/${effective_target_pool}/containers-snapshots/c2/snap-bad" ]
  lxc delete c1/snap-bad

  # Strip disallowed metadata entries left by a failed refresh.
  # A tree whose path exceeds PATH_MAX, sorted before the disallowed entry, makes the refresh fail part way.
  local deep_name c2_path
  deep_name="$(printf 'a%.0s' {1..243})"
  c2_path="$(realpath "${LXD_DIR}/containers/c2")"
  lxc start c1
  (
    cd "${c1_templates_dir}/.." || exit 1
    for _ in $(seq 17); do
      mkdir "${deep_name}"
      cd "${deep_name}" || exit 1
    done
  )
  ln -s /etc/shadow "${c1_templates_dir}/evil.tpl"
  lxc stop -f c1

  # shellcheck disable=2086
  if lxc copy c1 c2 --refresh --instance-only ${pool}; then
    echo "ERROR: Refreshing an instance with an over-long path in its metadata unexpectedly succeeded" >&2
    exit 1
  fi

  [ ! -L "${c2_path}/templates/evil.tpl" ]

  lxc start c1
  rm -rf "${c1_templates_dir:?}/../${deep_name}" "${c1_templates_dir}/evil.tpl"
  lxc stop -f c1
  rm -rf "${c2_path:?}/${deep_name}"

  lxc rm -f c1 c2
}
