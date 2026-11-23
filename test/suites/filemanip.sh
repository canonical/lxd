test_filemanip() {
  # Workaround for shellcheck getting confused by "cd"
  set -e
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  echo "test" > "${TEST_DIR}"/filemanip

  lxc launch testimage filemanip
  lxc exec filemanip -- ln -s /tmp/ /tmp/outside
  lxc file push "${TEST_DIR}"/filemanip filemanip/tmp/outside/

  [ ! -f /tmp/filemanip ]
  lxc exec filemanip -- ls /tmp/filemanip

  # missing files should return 404
  err=$(my_curl -o /dev/null -w "%{http_code}" -X GET "https://${LXD_ADDR}/1.0/containers/filemanip/files?path=/tmp/foo")
  [ "${err}" -eq "404" ]

  # lxc {push|pull} -r
  mkdir "${TEST_DIR}"/source
  mkdir "${TEST_DIR}"/source/another_level
  chown 1000:1000 "${TEST_DIR}"/source/another_level
  echo "foo" > "${TEST_DIR}"/source/foo
  echo "bar" > "${TEST_DIR}"/source/bar
  ln -s bar "${TEST_DIR}"/source/baz

  lxc file push -p -r "${TEST_DIR}"/source filemanip/tmp/ptest

  [ "$(lxc exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
  [ "$(lxc exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
  [ "$(lxc exec filemanip -- stat -c "%u" /tmp/ptest/source/another_level)" = "1000" ]
  [ "$(lxc exec filemanip -- stat -c "%g" /tmp/ptest/source/another_level)" = "1000" ]
  [ "$(lxc exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
  [ "$(lxc exec filemanip -- readlink /tmp/ptest/source/baz)" = "bar" ]

  lxc exec filemanip -- rm -rf /tmp/ptest/source

  # Test pushing/pulling a file with spaces
  echo "foo" > "${TEST_DIR}/source/file with spaces"

  lxc file push -p -r "${TEST_DIR}"/source filemanip/tmp/ptest
  lxc exec filemanip -- find /tmp/ptest/source | grep -q "file with spaces"
  rm -rf "${TEST_DIR}/source/file with spaces"

  lxc file pull -p -r filemanip/tmp/ptest "${TEST_DIR}/dest"
  find "${TEST_DIR}/dest/" | grep "file with spaces"
  rm -rf "${TEST_DIR}/dest"

  # Check that file permissions are not applied to intermediate directories
  lxc file push -p --mode=400 "${TEST_DIR}"/source/foo \
      filemanip/tmp/ptest/d1/d2/foo

  [ "$(lxc exec filemanip -- stat -c "%a" /tmp/ptest/d1)" = "750" ]
  [ "$(lxc exec filemanip -- stat -c "%a" /tmp/ptest/d1/d2)" = "750" ]

  lxc exec filemanip -- rm -rf /tmp/ptest/d1

  # Special case where we are in the same directory as the one we are currently
  # created.
  oldcwd=$(pwd)
  cd "${TEST_DIR}"

  lxc file push -r source filemanip/tmp/ptest

  [ "$(lxc exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
  [ "$(lxc exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
  [ "$(lxc exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]

  lxc exec filemanip -- rm -rf /tmp/ptest/source

  # Special case where we are in the same directory as the one we are currently
  # created.
  cd source

  lxc file push -r ./ filemanip/tmp/ptest

  [ "$(lxc exec filemanip -- stat -c "%u" /tmp/ptest/another_level)" = "1000" ]
  [ "$(lxc exec filemanip -- stat -c "%g" /tmp/ptest/another_level)" = "1000" ]

  lxc exec filemanip -- rm -rf /tmp/ptest/*

  lxc file push -r ../source filemanip/tmp/ptest

  [ "$(lxc exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
  [ "$(lxc exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
  [ "$(lxc exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]

  # Switch back to old working directory.
  cd "${oldcwd}"

  mkdir "${TEST_DIR}"/dest
  lxc file pull -r filemanip/tmp/ptest/source "${TEST_DIR}"/dest

  [ "$(cat "${TEST_DIR}"/dest/source/foo)" = "foo" ]
  [ "$(cat "${TEST_DIR}"/dest/source/bar)" = "bar" ]

  [ "$(stat -c "%u" "${TEST_DIR}"/dest/source)" = "$(id -u)" ]
  [ "$(stat -c "%g" "${TEST_DIR}"/dest/source)" = "$(id -g)" ]
  [ "$(stat -c "%a" "${TEST_DIR}"/dest/source)" = "755" ]

  lxc file push -p "${TEST_DIR}"/source/foo local:filemanip/tmp/this/is/a/nonexistent/directory/
  lxc file pull local:filemanip/tmp/this/is/a/nonexistent/directory/foo "${TEST_DIR}"
  [ "$(cat "${TEST_DIR}"/foo)" = "foo" ]

  echo "==> Verify recursive pull on case-insensitive filesystem does not write through symlinks"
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
  # shellcheck disable=SC2039,3043
  local casefold_file="" casefold_dev=""
  configure_loop_device casefold_file casefold_dev
  casefold_mnt="$(mktemp -d -p "${TEST_DIR}" casefold.XXX)"
  if mkfs.ext4 -q -O casefold -m0 "${casefold_dev}" 2>/dev/null \
    && mount "${casefold_dev}" "${casefold_mnt}" 2>/dev/null; then
    mkdir "${casefold_mnt}/home"
    if chattr +F "${casefold_mnt}/home" 2>/dev/null; then
      echo "safe-zshrc" > "${casefold_mnt}/home/.zshrc"
      echo "safe-outside" > "${TEST_DIR}/casefold-outside"

      # The lxc test wrapper evals its arguments, so avoid double quotes inside the scripts.
      lxc exec filemanip -- sh -c '
        mkdir -p /tmp/casefold-src/sibling /tmp/casefold-src/outside /tmp/casefold-src/intra
        echo safe-cfg > /tmp/casefold-src/cfg

        ln -s '"${casefold_mnt}"'/home/.zshrc /tmp/casefold-src/sibling/Link
        printf sibling-payload > /tmp/casefold-src/sibling/link

        ln -s '"${TEST_DIR}"'/casefold-outside /tmp/casefold-src/outside/Link
        printf outside-payload > /tmp/casefold-src/outside/link

        ln -s /tmp/casefold-src/cfg /tmp/casefold-src/intra/Link
        printf intra-payload > /tmp/casefold-src/intra/link
      '

      # Ensure the symlink entry comes first in LXD's directory listing for each
      # subdirectory. On creation-ordered filesystems (btrfs, linear ext4, shortform
      # xfs), "Link" is already first. On hash-ordered filesystems (ZFS microZAP,
      # ext4 htree), if "link" hashed ahead of "Link", swap which name is the symlink
      # within the same directory (preserving its hash salt).
      # shellcheck disable=SC2039,3043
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

        if ! my_curl "https://${LXD_ADDR}/1.0/instances/filemanip/files?path=/tmp/casefold-src/${sub}" | jq --exit-status '.metadata[0] == "Link"' >/dev/null; then
          lxc exec filemanip -- sh -c '
            rm -f /tmp/casefold-src/'"${sub}"'/Link /tmp/casefold-src/'"${sub}"'/link
            printf %s '"${payload}"' > /tmp/casefold-src/'"${sub}"'/Link
            ln -s '"${link_target}"' /tmp/casefold-src/'"${sub}"'/link
          '
        fi
      done

      lxc file pull --recursive filemanip/tmp/casefold-src "${casefold_mnt}/home"

      # Sibling in target, external file, and intra-tree file must all remain untouched.
      [ "$(cat "${casefold_mnt}/home/.zshrc")" = "safe-zshrc" ]
      [ "$(cat "${TEST_DIR}/casefold-outside")" = "safe-outside" ]
      [ "$(cat "${casefold_mnt}/home/casefold-src/cfg")" = "safe-cfg" ]

      # Each subdirectory pulled the symlink first and the colliding regular file
      # second, so every final entry must be the regular file with its payload.
      [ ! -L "${casefold_mnt}/home/casefold-src/sibling/link" ]
      [ "$(cat "${casefold_mnt}/home/casefold-src/sibling/link")" = "sibling-payload" ]
      [ ! -L "${casefold_mnt}/home/casefold-src/outside/link" ]
      [ "$(cat "${casefold_mnt}/home/casefold-src/outside/link")" = "outside-payload" ]
      [ ! -L "${casefold_mnt}/home/casefold-src/intra/link" ]
      [ "$(cat "${casefold_mnt}/home/casefold-src/intra/link")" = "intra-payload" ]

      rm -f "${TEST_DIR}/casefold-outside"
      lxc exec filemanip -- rm -rf /tmp/casefold-src
    else
      echo "==> SKIP: kernel does not support ext4 casefold (+F)"
    fi

    umount "${casefold_mnt}"
  else
    echo "==> SKIP: mkfs.ext4 or kernel does not support ext4 casefold"
  fi

  rmdir "${casefold_mnt}"
  deconfigure_loop_device "${casefold_file}" "${casefold_dev}"

  lxc file push -p "${TEST_DIR}"/source/foo filemanip/.
  [ "$(lxc exec filemanip cat /foo)" = "foo" ]

  lxc file push -p "${TEST_DIR}"/source/foo filemanip/A/B/C/D/
  [ "$(lxc exec filemanip cat /A/B/C/D/foo)" = "foo" ]

  lxc delete filemanip -f

  if [ "$(storage_backend "$LXD_DIR")" != "lvm" ]; then
    lxc launch testimage idmap -c "raw.idmap=both 0 0"
    [ "$(stat -c %u "${LXD_DIR}/containers/idmap/rootfs")" = "0" ]
    lxc delete idmap --force
  fi

  # Verify special files cannot be transferred.
  # Plant a device node (/dev/null's major:minor, so an unfixed read returns at once instead of
  # timing out) and a FIFO in an instance, then stop it: a stopped instance's forkfile runs as
  # host root.
  lxc launch testimage filemanip-special -c security.privileged=true
  lxc exec filemanip-special -- sh -c '
    mknod -m 666 /special-dev c 1 3
    ln -s /special-dev /special-dev-link
    mkfifo /special-fifo
    echo regular > /regular
  '

  # A running instance's device nodes are refused through the files API too.
  my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=/dev/null" | jq --exit-status '.error_code == 400 and (.error | contains("Cannot transfer special file"))'

  lxc stop -f filemanip-special

  # GET and POST refuse device nodes and FIFOs, also through a symlink, without hanging.
  for special_path in /special-dev /special-fifo; do
    my_curl --max-time 5 "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=${special_path}" | jq --exit-status '.error_code == 400 and (.error | contains("Cannot transfer special file"))'
  done

  for special_path in /special-dev /special-dev-link /special-fifo; do
    my_curl --max-time 5 -X POST --data-binary "payload" "https://${LXD_ADDR}/1.0/instances/filemanip-special/files?path=${special_path}" | jq --exit-status '.error_code == 400 and (.error | contains("Cannot transfer special file"))'
  done

  [ "$(lxc file pull filemanip-special/regular -)" = "regular" ]

  # Special files can still be deleted.
  lxc file delete filemanip-special/special-dev
  lxc file delete filemanip-special/special-fifo
  lxc delete -f filemanip-special
}
