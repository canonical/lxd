# _file_mount_start starts "lxc file mount" in the background and waits until it is ready.
# Usage: _file_mount_start <instance> <output file> [extra flags...]. Sets mountPID and fingerprint.
_file_mount_start() {
  local instance="${1}"
  local out_file="${2}"
  shift 2

  "${_LXC}" file mount "${instance}" --listen=127.0.0.1:2022 "$@" > "${out_file}" &
  mountPID=$!

  for _ in $(seq 100); do
    # The login line is printed last, after the listener and host key are set up.
    if grep -qE '^Login ' "${out_file}"; then
      fingerprint=$(sed -nE 's/^SSH host key fingerprint: SHA256:(.+)$/\1/p' "${out_file}")
      return 0
    fi

    if ! kill -0 "${mountPID}" 2>/dev/null; then
      echo "lxc file mount exited during startup" >&2
      cat "${out_file}" >&2
      return 1
    fi

    sleep 0.1
  done

  echo "lxc file mount not ready after 10s" >&2
  cat "${out_file}" >&2
  return 1
}

# _file_mount_stop stops the mount started by _file_mount_start.
_file_mount_stop() {
  kill_go_proc "${mountPID}"
  # Wait for exit so the listener releases port 2022 before the next mount.
  wait "${mountPID}" 2>/dev/null || true
}

test_filemanip() {
  # Workaround for shellcheck getting confused by "cd"
  set -e
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  echo "test" > "${TEST_DIR}"/filemanip

  lxc project create test -c features.profiles=false -c features.images=false -c features.storage.volumes=false
  lxc project switch test
  lxc launch testimage filemanip
  lxc exec filemanip --project=test -- ln -s /tmp/ /tmp/outside
  lxc file push "${TEST_DIR}"/filemanip filemanip/tmp/outside/

  [ ! -f /tmp/filemanip ]
  lxc exec filemanip --project=test -- ls /tmp/filemanip

  # missing files should return 404
  err=$(my_curl -o /dev/null -w "%{http_code}" -X GET "https://${LXD_ADDR}/1.0/instances/filemanip/files?path=/tmp/foo")
  [ "${err}" -eq "404" ]

  myuid=1522341878
  chown "${myuid}" "${TEST_DIR}/filemanip"
  lxc --project=test file push "${TEST_DIR}"/filemanip filemanip/root/
  [ "$(lxc exec filemanip --project=test -- cat /root/filemanip)" = "test" ]
  lxc --project=test file push -p "${TEST_DIR}"/filemanip filemanip/root/temp/
  [ "$(lxc exec filemanip --project=test -- cat /root/temp/filemanip)" = "test" ]
  chown root "${TEST_DIR}/filemanip"

  # Sparse files should remain sparse when pushed into an instance. The second
  # block is at 32M, leaving a trailing 32M hole that requires truncation.
  truncate -s 64M "${TEST_DIR}/sparse"
  dd if=/dev/urandom of="${TEST_DIR}/sparse" bs=4096 count=1 conv=notrunc status=none
  dd if=/dev/urandom of="${TEST_DIR}/sparse" bs=4096 count=1 seek=8191 conv=notrunc status=none
  lxc file push "${TEST_DIR}/sparse" filemanip/tmp/sparse
  [ "$(lxc exec filemanip --project=test -- stat -c "%s" /tmp/sparse)" = "67108864" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%b" /tmp/sparse)" -lt 4096 ]

  # Overwriting the existing file should still preserve holes.
  lxc file push "${TEST_DIR}/sparse" filemanip/tmp/sparse
  [ "$(lxc exec filemanip --project=test -- stat -c "%b" /tmp/sparse)" -lt 4096 ]

  # Verify that the content survives the sparse copy.
  lxc file pull filemanip/tmp/sparse "${TEST_DIR}/sparse-pulled"
  cmp "${TEST_DIR}/sparse" "${TEST_DIR}/sparse-pulled"
  rm -f "${TEST_DIR}/sparse-pulled"

  lxc exec filemanip --project=test -- rm /tmp/sparse

  # lxc {push|pull} -r
  mkdir "${TEST_DIR}"/source
  mkdir "${TEST_DIR}"/source/another_level
  chown 1000:1000 "${TEST_DIR}"/source/another_level
  echo "foo" > "${TEST_DIR}"/source/foo
  echo "bar" > "${TEST_DIR}"/source/bar
  ln -s bar "${TEST_DIR}"/source/baz

  lxc file push -p -r "${TEST_DIR}"/source filemanip/tmp/ptest

  [ "$(lxc exec filemanip --project=test -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%u" /tmp/ptest/source/another_level)" = "1000" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%g" /tmp/ptest/source/another_level)" = "1000" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%a" /tmp/ptest/source)" = "755" ]
  [ "$(lxc exec filemanip --project=test -- readlink /tmp/ptest/source/baz)" = "bar" ]

  lxc exec filemanip --project=test -- rm -rf /tmp/ptest/source

  # Test explicitly specifying permissions on push for files that already exist
  lxc file push "${TEST_DIR}"/source/foo filemanip/tmp/foo
  lxc file push --mode=664 --uid=1202 --gid=1203 "${TEST_DIR}"/source/foo filemanip/tmp/foo

  [ "$(lxc exec filemanip --project=test -- stat -c "%u" /tmp/foo)" = "1202" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%g" /tmp/foo)" = "1203" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%a" /tmp/foo)" = "664" ]

  lxc exec filemanip --project=test -- rm /tmp/foo

  # Test pushing/pulling a file with spaces
  echo "foo" > "${TEST_DIR}/source/file with spaces"

  lxc file push -p -r "${TEST_DIR}"/source filemanip/tmp/ptest
  lxc exec filemanip --project=test -- find /tmp/ptest/source | grep -F "file with spaces"
  rm -rf "${TEST_DIR}/source/file with spaces"

  lxc file pull -p -r filemanip/tmp/ptest "${TEST_DIR}/dest"
  find "${TEST_DIR}/dest/" | grep "file with spaces"
  rm -rf "${TEST_DIR}/dest"

  # Check that file permissions are not applied to intermediate directories
  lxc file push -p --mode=400 "${TEST_DIR}"/source/foo \
      filemanip/tmp/ptest/d1/d2/foo

  [ "$(lxc exec filemanip --project=test -- stat -c "%a" /tmp/ptest/d1)" = "750" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%a" /tmp/ptest/d1/d2)" = "750" ]

  lxc exec filemanip --project=test -- rm -rf /tmp/ptest/d1

  # Special case where we are in the same directory as the one we are currently
  # created.
  oldcwd=$(pwd)
  cd "${TEST_DIR}"

  lxc file push -r source filemanip/tmp/ptest

  [ "$(lxc exec filemanip --project=test -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%a" /tmp/ptest/source)" = "755" ]

  lxc exec filemanip --project=test -- rm -rf /tmp/ptest/source

  # Special case where we are in the same directory as the one we are currently
  # created.
  cd source

  lxc file push -r ./ filemanip/tmp/ptest

  [ "$(lxc exec filemanip --project=test -- stat -c "%u" /tmp/ptest/another_level)" = "1000" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%g" /tmp/ptest/another_level)" = "1000" ]

  lxc exec filemanip --project=test -- rm -rf /tmp/ptest/*

  lxc file push -r ../source filemanip/tmp/ptest

  [ "$(lxc exec filemanip --project=test -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
  [ "$(lxc exec filemanip --project=test -- stat -c "%a" /tmp/ptest/source)" = "755" ]

  # Switch back to old working directory.
  cd "${oldcwd}"

  mkdir "${TEST_DIR}"/dest
  lxc file pull -r filemanip/tmp/ptest/source "${TEST_DIR}"/dest

  [ "$(< "${TEST_DIR}"/dest/source/foo)" = "foo" ]
  [ "$(< "${TEST_DIR}"/dest/source/bar)" = "bar" ]

  [ "$(stat -c "%u" "${TEST_DIR}"/dest/source)" = "$(id -u)" ]
  [ "$(stat -c "%g" "${TEST_DIR}"/dest/source)" = "$(id -g)" ]
  [ "$(stat -c "%a" "${TEST_DIR}"/dest/source)" = "755" ]

  # Verify recursive pull is idempotent when target directories already exist
  # and that permissions are restored to match the source.
  # Change the existing symlink so the second pull must overwrite it.
  ln --symbolic --force --no-dereference foo "${TEST_DIR}"/dest/source/baz
  [ "$(readlink "${TEST_DIR}"/dest/source/baz)" = "foo" ]
  chmod 700 "${TEST_DIR}"/dest/source
  lxc file pull --create-dirs --recursive filemanip/tmp/ptest/source "${TEST_DIR}"/dest
  [ "$(stat -c "%a" "${TEST_DIR}"/dest/source)" = "755" ]
  [ -L "${TEST_DIR}"/dest/source/baz ]
  [ "$(basename "$(readlink "${TEST_DIR}"/dest/source/baz)")" = "bar" ]

  lxc file push -p "${TEST_DIR}"/source/foo local:filemanip/tmp/this/is/a/nonexistent/directory/
  lxc file pull local:filemanip/tmp/this/is/a/nonexistent/directory/foo "${TEST_DIR}"
  [ "$(< "${TEST_DIR}"/foo)" = "foo" ]

  lxc file push -p "${TEST_DIR}"/source/foo filemanip/.
  [ "$(lxc exec filemanip --project=test -- cat /foo)" = "foo" ]

  lxc file push -p "${TEST_DIR}"/source/foo filemanip/A/B/C/D/
  [ "$(lxc exec filemanip --project=test -- cat /A/B/C/D/foo)" = "foo" ]

  if [ "$(storage_backend "$LXD_DIR")" != "lvm" ]; then
    lxc launch testimage idmap -c "raw.idmap=both 0 0"
    [ "$(stat -c %u "${LXD_DIR}/containers/test_idmap/rootfs")" = "0" ]
    lxc delete idmap --force
  fi

  # Test lxc file create.

  # Create a new empty file.
  lxc file create filemanip/tmp/create-test
  [ -z "$(lxc exec filemanip --project=test -- cat /tmp/create-test || echo fail)" ]

  # This fails because the parent directory doesn't exist.
  ! lxc file create filemanip/tmp/create-test-dir/foo || false

  # Create foo along with the parent directory.
  lxc file create --create-dirs filemanip/tmp/create-test-dir/foo
  [ -z "$(lxc exec filemanip --project=test -- cat /tmp/create-test-dir/foo || echo fail)" ]

  # Create directory using --type flag.
  lxc file create --type=directory filemanip/tmp/create-test-dir/sub-dir
  lxc exec filemanip --project=test -- test -d /tmp/create-test-dir/sub-dir

  # Create directory using trailing "/".
  lxc file create filemanip/tmp/create-test-dir/sub-dir-1/
  lxc exec filemanip --project=test -- test -d /tmp/create-test-dir/sub-dir-1

  # Create symlink.
  lxc file create --type=symlink filemanip/tmp/create-symlink foo
  [ "$(lxc exec filemanip --project=test -- readlink /tmp/create-symlink)" = "foo" ]

  # Test SFTP functionality.
  CURL_OPTIONS="--silent --show-error"
  if grep -qxF 'VERSION_ID="24.04"' /etc/os-release; then
    # On 24.04, curl insists on checking ~/.ssh/known_hosts even if --hostpubsha256 is used.
    # --insecure disables that check while still allowing the fingerprint check to work.
    CURL_OPTIONS="${CURL_OPTIONS} --insecure"
  fi

  NOAUTH_FILE="$(mktemp)"
  _file_mount_start filemanip "${NOAUTH_FILE}" --no-auth
  rm "${NOAUTH_FILE}"

  # shellcheck disable=SC2086
  [ "$(curl ${CURL_OPTIONS} --hostpubsha256 "${fingerprint}" sftp://127.0.0.1:2022/foo)" = "foo" ]
  _file_mount_stop

  CREDS_FILE="$(mktemp)"
  _file_mount_start filemanip "${CREDS_FILE}"
  userCreds=$(sed -nE 's/^[^"]+ "([^"]+)" [^"]+ "([^"]+)"$/\1:\2/p' "${CREDS_FILE}")
  rm "${CREDS_FILE}"

  # shellcheck disable=SC2086
  [ "$(curl ${CURL_OPTIONS} --hostpubsha256 "${fingerprint}" --user "${userCreds}" sftp://127.0.0.1:2022/foo)" = "foo" ]
  _file_mount_stop

  sub_test "Verify recursive pull on case-insensitive filesystem does not write through symlinks"
  # A case-sensitive Linux instance can hold two entries in one directory whose names
  # differ only in case (e.g. "Link" and "link"). When pulled recursively onto a
  # case-insensitive client filesystem (reproduced here with ext4 casefold/+F), both
  # names resolve to the same local path.
  #
  # Test three symlink targets, each in its own subdirectory so we can ensure the
  # symlink is listed before the colliding regular file across all storage backends
  # (including ZFS, which uses a random per-directory ZAP hash salt):
  #   1. sibling: "${casefold_mnt}/home/.zshrc" (sibling in parent <target> dir)
  #   2. outside: "${TEST_DIR}/casefold-outside" (path outside <target> dir)
  #   3. intra:   "/tmp/casefold-src/cfg" (another file in the pulled tree)
  local casefold_file="" casefold_dev=""
  configure_loop_device casefold_file casefold_dev "64M"
  casefold_mnt="$(mktemp -d -p "${TEST_DIR}" casefold.XXX)"
  if mkfs.ext4 -q -O casefold -E assume_storage_prezeroed=1 -m0 "${casefold_dev}" 2>/dev/null \
    && mount "${casefold_dev}" "${casefold_mnt}" 2>/dev/null; then
    mkdir "${casefold_mnt}/home"
    if chattr +F "${casefold_mnt}/home" 2>/dev/null; then
      echo "safe-zshrc" > "${casefold_mnt}/home/.zshrc"
      echo "safe-outside" > "${TEST_DIR}/casefold-outside"

      lxc exec filemanip --project=test -- sh -c '
        mkdir -p /tmp/casefold-src/sibling /tmp/casefold-src/outside /tmp/casefold-src/intra
        echo "safe-cfg" > /tmp/casefold-src/cfg

        ln -s "'"${casefold_mnt}"'/home/.zshrc" /tmp/casefold-src/sibling/Link
        printf "sibling-payload" > /tmp/casefold-src/sibling/link

        ln -s "'"${TEST_DIR}"'/casefold-outside" /tmp/casefold-src/outside/Link
        printf "outside-payload" > /tmp/casefold-src/outside/link

        ln -s /tmp/casefold-src/cfg /tmp/casefold-src/intra/Link
        printf "intra-payload" > /tmp/casefold-src/intra/link
      '

      # Ensure the symlink entry comes first in LXD's directory listing for each
      # subdirectory. On creation-ordered filesystems (btrfs, linear ext4, shortform
      # xfs), "Link" is already first. On hash-ordered filesystems (ZFS microZAP,
      # ext4 htree), if "link" hashed ahead of "Link", swap which name is the symlink
      # within the same directory (preserving its hash salt).
      local sub link_target payload
      for sub in sibling outside intra; do
        case "${sub}" in
          sibling)
            link_target="${casefold_mnt}/home/.zshrc"
            payload="sibling-payload"
            ;;
          outside)
            link_target="${TEST_DIR}/casefold-outside"
            payload="outside-payload"
            ;;
          intra)
            link_target="/tmp/casefold-src/cfg"
            payload="intra-payload"
            ;;
          *)
            return 1
            ;;
        esac

        if ! my_curl "https://${LXD_ADDR}/1.0/instances/filemanip/files?path=/tmp/casefold-src/${sub}&project=test" | jq --exit-status '.metadata[0] == "Link"' >/dev/null; then
          lxc exec filemanip --project=test -- sh -c '
            rm -f "/tmp/casefold-src/'"${sub}"'/Link" "/tmp/casefold-src/'"${sub}"'/link"
            printf "%s" "'"${payload}"'" > "/tmp/casefold-src/'"${sub}"'/Link"
            ln -s "'"${link_target}"'" "/tmp/casefold-src/'"${sub}"'/link"
          '
        fi
      done

      lxc file pull --recursive filemanip/tmp/casefold-src "${casefold_mnt}/home"

      # Sibling in target, external file, and intra-tree file must all remain untouched.
      [ "$(< "${casefold_mnt}/home/.zshrc")" = "safe-zshrc" ]
      [ "$(< "${TEST_DIR}/casefold-outside")" = "safe-outside" ]
      [ "$(< "${casefold_mnt}/home/casefold-src/cfg")" = "safe-cfg" ]

      # Each subdirectory pulled the symlink first and the colliding regular file
      # second, so every final entry must be the regular file with its payload.
      [ ! -L "${casefold_mnt}/home/casefold-src/sibling/link" ]
      [ "$(< "${casefold_mnt}/home/casefold-src/sibling/link")" = "sibling-payload" ]
      [ ! -L "${casefold_mnt}/home/casefold-src/outside/link" ]
      [ "$(< "${casefold_mnt}/home/casefold-src/outside/link")" = "outside-payload" ]
      [ ! -L "${casefold_mnt}/home/casefold-src/intra/link" ]
      [ "$(< "${casefold_mnt}/home/casefold-src/intra/link")" = "intra-payload" ]

      rm -f "${TEST_DIR}/casefold-outside"
      lxc exec filemanip --project=test -- rm -rf /tmp/casefold-src
    else
      echo "==> SKIP: kernel does not support ext4 casefold (+F)"
    fi

    umount "${casefold_mnt}"
  else
    echo "==> SKIP: mkfs.ext4 or kernel does not support ext4 casefold"
  fi

  rmdir "${casefold_mnt}"
  deconfigure_loop_device "${casefold_file}" "${casefold_dev}"

  sub_test "Verify forkfile does not read instance NSS or locale files"
  # SFTP directory listings resolve file owner UIDs/GIDs and format mtimes, which in an
  # uninitialized glibc/Go runtime would parse /etc/nsswitch.conf (and dlopen NSS shared
  # objects) and read /etc/localtime from the current root filesystem. Because forkfile
  # locks NSS to "files" on the host before entering the instance and pins time.Local to
  # UTC, it must never open those files inside the instance. Replace both paths with
  # writerless FIFOs and use an unmapped UID/GID so any regression blocks on open() and
  # causes my_curl to fail once --max-time 5s elapses.
  lxc exec filemanip --project=test -- sh -c '
    mkdir -p /etc /tmp/nss-check
    touch /tmp/nss-check/unmapped
    chown 12345:12345 /tmp/nss-check/unmapped
    rm -f /etc/nsswitch.conf /etc/localtime
    mkfifo /etc/nsswitch.conf /etc/localtime
  '

  # Kill any existing forkfile process so the running-instance test spawns a fresh one.
  if [ -f "${LXD_DIR}/logs/test_filemanip/forkfile.yaml" ]; then
    kill -TERM "$(sed -n 's/^pid: //p' "${LXD_DIR}/logs/test_filemanip/forkfile.yaml")" 2>/dev/null || true
    for _ in $(seq 50); do
      [ ! -f "${LXD_DIR}/logs/test_filemanip/forkfile.yaml" ] && break
      sleep 0.1
    done
  fi

  my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip/files?path=/tmp/nss-check&project=test" | jq --exit-status '.metadata == ["unmapped"]'

  # Test stopped instance and a never-started copy containing the same FIFOs.
  lxc stop -f filemanip
  my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip/files?path=/tmp/nss-check&project=test" | jq --exit-status '.metadata == ["unmapped"]'

  lxc copy filemanip filemanip-never-started
  my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip-never-started/files?path=/tmp/nss-check&project=test" | jq --exit-status '.metadata == ["unmapped"]'
  lxc delete -f filemanip-never-started

  sub_test "Verify special files cannot be transferred"
  # Plant a device node (/dev/null's major:minor, so an unfixed read returns at once instead of
  # timing out) and a FIFO in an instance, then stop it: a stopped instance's forkfile runs as
  # host root.
  lxc launch testimage filemanip-special -c security.privileged=true
  lxc exec filemanip-special --project=test -- sh -c '
    mknod -m 666 /special-dev c 1 3
    ln -s /special-dev /special-dev-link
    mkfifo /special-fifo
    echo regular > /regular
  '

  # A running instance's device nodes are refused through the files API too.
  my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=/dev/null&project=test" | jq --exit-status '.error_code == 400 and (.error | contains("Cannot transfer special file"))'

  lxc stop -f filemanip-special

  # HEAD only stats the path, so it still reports special files.
  for special_path in /special-dev /special-fifo; do
    head_headers="$(my_curl --max-time 5 -sS -D - -o /dev/null -I "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=${special_path}&project=test")"
    grep -iq '^X-LXD-type: file' <<< "${head_headers}"
  done

  # GET and POST refuse device nodes and FIFOs, also through a symlink, without hanging.
  for special_path in /special-dev /special-fifo; do
    my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=${special_path}&project=test" | jq --exit-status '.error_code == 400 and (.error | contains("Cannot transfer special file"))'
  done

  for special_path in /special-dev /special-dev-link /special-fifo; do
    my_curl --max-time 5 -X POST --data-binary "payload" "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=${special_path}&project=test" | jq --exit-status '.error_code == 400 and (.error | contains("Cannot transfer special file"))'
  done

  [ "$(lxc file pull filemanip-special/regular -)" = "regular" ]

  # The SFTP path (lxc file mount) cannot open the device node either.
  NOAUTH_FILE="$(mktemp)"
  _file_mount_start filemanip-special "${NOAUTH_FILE}" --no-auth
  rm "${NOAUTH_FILE}"

  for special_path in /special-dev /special-dev-link; do
    # shellcheck disable=SC2086
    if curl ${CURL_OPTIONS} --max-time 5 --hostpubsha256 "${fingerprint}" -o /dev/null "sftp://127.0.0.1:2022${special_path}"; then
      echo "ERROR: SFTP read succeeded on device node ${special_path}"
      exit 1
    fi

    # shellcheck disable=SC2086
    if curl ${CURL_OPTIONS} --max-time 5 --hostpubsha256 "${fingerprint}" -T "${TEST_DIR}/filemanip" "sftp://127.0.0.1:2022${special_path}"; then
      echo "ERROR: SFTP write succeeded on device node ${special_path}"
      exit 1
    fi
  done

  # shellcheck disable=SC2086
  [ "$(curl ${CURL_OPTIONS} --max-time 5 --hostpubsha256 "${fingerprint}" sftp://127.0.0.1:2022/regular)" = "regular" ]

  # Reading the FIFO over lxc file mount blocks, but it must not keep forkfile busy forever: starting
  # the instance stops forkfile and kills it once the stop timeout passes, instead of waiting for the
  # blocked read. The read itself only ends when the client gives up, so end it here.
  # shellcheck disable=SC2086
  curl ${CURL_OPTIONS} --max-time 120 --hostpubsha256 "${fingerprint}" -o /dev/null "sftp://127.0.0.1:2022/special-fifo" &
  fifoPID=$!
  sleep 2
  timeout 90 lxc start filemanip-special
  kill "${fifoPID}" 2>/dev/null || true
  wait "${fifoPID}" || true

  _file_mount_stop

  # Special files can still be deleted.
  lxc file delete filemanip-special/special-dev
  lxc file delete filemanip-special/special-fifo
  lxc delete -f filemanip-special

  lxc delete -f filemanip

  rm "${TEST_DIR}"/filemanip
  rm -rf "${TEST_DIR}/source" "${TEST_DIR}/dest"
  lxc project switch default
  lxc project delete test
}

test_filemanip_req_content_type() {
  ensure_import_testimage

  inst="c-file-push"

  lxc launch testimage "${inst}"

  # This ensures strings.Reader works correctly with the content-type check.
  # The specific here is that the net/http package will configure the
  # content-length on the request, which in LXD triggers content-type check.
  lxd-client file-push "${inst}" /tmp/status.txt "success"
  [ "$(lxc exec "${inst}" -- cat /tmp/status.txt)" = "success" ]

  lxc delete "${inst}" --force
}

test_filemanip_proc_namespaces() {
  ensure_import_testimage

  lxc launch testimage c-proc-ns

  # Parts of /proc follow the namespaces of the reader, so they must show the container's view.
  # The file API cannot read /proc/sys files as their size is 0, so list a directory instead.
  local api_ifaces
  api_ifaces="$(lxc query "/1.0/instances/c-proc-ns/files?path=/proc/sys/net/ipv4/conf" | jq --exit-status -r '.[]' | sort)"
  [ "${api_ifaces}" = "$(lxc exec c-proc-ns -- ls -1 /proc/sys/net/ipv4/conf | sort)" ]
  [ "${api_ifaces}" != "$(find /proc/sys/net/ipv4/conf -mindepth 1 -maxdepth 1 -printf '%f\n' | sort)" ]

  lxc delete c-proc-ns --force
}

# _forkfile_copy_worker is the per-worker body of test_filemanip_concurrent_copy.
# Each worker repeatedly copies the stopped base instance into a new instance,
# immediately performs a file push on the copy, then deletes it. Any failure
# whose error message mentions "forkfile.sock" is appended to error_file.
_forkfile_copy_worker() {
  local worker_idx="${1}"
  local base_name="${2}"
  local copy_prefix="${3}"
  local iterations="${4}"
  local error_file="${5}"

  local i name err

  for i in $(seq "${iterations}"); do
    name="${copy_prefix}-${worker_idx}-${i}"

    lxc copy "${base_name}" "${name}"

    if ! err=$(lxc file push /dev/null "${name}/forkfile-race-test" 2>&1); then
      if grep -qF "forkfile.sock" <<< "${err}"; then
        printf '%s\n' "${err}" >> "${error_file}"
      else
        printf 'worker %s: unexpected file operation error: %s\n' "${worker_idx}" "${err}" >&2
        return 1
      fi
    fi

    lxc delete "${name}"
  done
}

# Regression test for the forkfile socket race condition in fileSFTPConnNoLock
# (lxd/instance/drivers/driver_lxc.go) detailed in
# https://github.com/canonical/lxd/issues/18403
#
# The race: net.UnixListener stores the socket path as /proc/self/fd/<N>/forkfile.sock
# where N is an open directory fd.  That fd is closed when fileSFTPConnNoLock returns,
# making N available for reuse.  A background goroutine holding the listener then calls
# Close(), which resolves the now-recycled /proc/self/fd/<N> through whichever directory
# fd N currently refers to and unlinks that instance's socket — causing the next caller's
# DialUnix to fail with ENOENT.
#
# File systems that support instant copy (e.g. ZFS, Btrfs) eliminates the storage I/O delay
# between copy completion and the first file operation, making the race window reliably
# hit.  On slower backends the window exists but is too narrow to trigger consistently.
# This test uses Btrfs because its CoW is the fastest making test time shorter.
test_filemanip_concurrent_copy() {

  if [ "$(storage_backend "$LXD_DIR")" != "btrfs" ]; then
    export TEST_UNMET_REQUIREMENT="requires btrfs backend"
    return
  fi

  ensure_import_testimage

  local rand base copy_prefix workers iterations error_file pids w pid

  rand="${RANDOM}"
  base="forkfile-base-${rand}"
  copy_prefix="forkfile-copy-${rand}"
  workers=12
  iterations=12
  error_file="$(mktemp -p "${TEST_DIR}" "forkfile-error-${rand}-XXXX")"
  pids=""

  lxc init testimage "${base}"

  for w in $(seq "${workers}"); do
    _forkfile_copy_worker "${w}" "${base}" "${copy_prefix}" "${iterations}" "${error_file}" &
    pids="${pids} $!"
  done

  local rc failed_pid
  failed_pid=""

  for pid in ${pids}; do
    if wait "${pid}"; then
      rc=0
    else
      rc=$?
    fi

    if [ "${rc}" -ne 0 ] && [ "${rc}" -ne 127 ] && [ -z "${failed_pid}" ]; then
      failed_pid="${pid}:${rc}"
    fi
  done

  # Delete any copies left behind by a worker killed mid-iteration.
  # Workers delete their own copies on success, so most of these won't exist.
  for w in $(seq "${workers}"); do
    for i in $(seq "${iterations}"); do
      lxc delete "${copy_prefix}-${w}-${i}" 2>/dev/null || true
    done
  done

  lxc delete "${base}"

  if [ -n "${failed_pid}" ]; then
    echo "worker ${failed_pid%%:*} failed with exit status ${failed_pid##*:}"
  fi

  sub_test "Assert no forkfile socket race condition errors"
  if [ -s "${error_file}" ]; then
    echo "==> forkfile socket race detected:"
    cat "${error_file}"
    false
  fi

  rm "${error_file}"

  sub_test "Assert no unexpected file operation errors"
  [ -z "${failed_pid}" ]
}
