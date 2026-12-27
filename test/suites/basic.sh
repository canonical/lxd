# _compression_argument_refused runs a command and checks that it fails on the given compression argument.
_compression_argument_refused() {
  local expected="${1}"
  shift

  local output
  if output="$(CLIENT_DEBUG="" SHELL_TRACING="" "$@" 2>&1)"; then
    echo "ERROR: Compression argument ${expected} was accepted by: $*" >&2
    exit 1
  fi

  echo "${output}" | grep -F "Invalid compression argument \"${expected}\""
}

test_basic_usage() {
  ensure_import_testimage
  ensure_has_localhost_remote "${LXD_ADDR}"

  # Test image export
  sum="$(lxc image info testimage | awk '/^Fingerprint/ {print $2}')"
  lxc image export testimage "${LXD_DIR}/"
  [ "${sum}" = "$(sha256sum "${LXD_DIR}/${sum}.tar"* | cut -d' ' -f1)" ]

  # Test an alias with slashes
  lxc image show "${sum}"
  lxc image alias create a/b/ "${sum}"

  echo "Test using alias with slashes"
  lxc init a/b/ c1 -d "${SMALL_ROOT_DISK}"
  lxc delete c1

  # Ensure aliased image won't launch with vm flag set
  ! lxc launch a/b/ --vm || false

  lxc image alias delete a/b/

  # Test alias list filtering
  lxc image alias create foo "${sum}"
  lxc image alias create bar "${sum}"
  lxc image alias list local: | grep -wF foo
  lxc image alias list local: | grep -wF bar
  ! lxc image alias list local: foo | grep -wF bar || false
  lxc image alias list local: "${sum}" | grep -wF foo
  ! lxc image alias list local: non-existent | grep -wF non-existent || false
  lxc image alias delete foo
  lxc image alias delete bar

  lxc image alias create foo "${sum}"
  lxc image alias rename foo bar
  ! lxc image alias list | grep -wF foo || false  # the old name is gone
  lxc image alias delete bar

  # Test image list output formats (table & json)
  lxc image list --format table | grep -wF testimage
  lxc image list --format json \
    | jq --exit-status '.[]|select(.alias[0].name="testimage").aliases | .[] | .name == "testimage"'

  # Test image delete
  lxc image delete testimage

  # test GET /1.0, since the client always puts to /1.0/
  my_curl --fail --output /dev/null "https://${LXD_ADDR}/1.0"
  my_curl --fail --output /dev/null "https://${LXD_ADDR}/1.0/instances"

  # Re-import the image
  mv "${LXD_DIR}/${sum}.tar"* "${LXD_DIR}/testimage.tar"
  lxc image import "${LXD_DIR}/testimage.tar" --alias testimage user.foo=bar --public
  [ "$(lxc image get-property testimage user.foo)" = "bar" ]
  lxc image show testimage | grep -xF "public: true"
  lxc image delete testimage
  lxc image import "${LXD_DIR}/testimage.tar" --alias testimage
  rm "${LXD_DIR}/testimage.tar"

  # Test filename for image export
  lxc image export testimage "${LXD_DIR}/"
  [ "${sum}" = "$(sha256sum "${LXD_DIR}/${sum}.tar"* | cut -d' ' -f1)" ]
  rm "${LXD_DIR}/${sum}.tar"*

  # Test custom filename for image export
  lxc image export testimage "${LXD_DIR}/foo"
  [ "${sum}" = "$(sha256sum "${LXD_DIR}/foo.tar"* | cut -d' ' -f1)" ]
  rm "${LXD_DIR}/foo.tar"*

  # Test image export with a split image.
  deps/import-busybox --split --alias splitimage

  sum="$(lxc image info splitimage | awk '/^Fingerprint/ {print $2}')"

  lxc image export splitimage "${LXD_DIR}"
  [ "${sum}" = "$(cat "${LXD_DIR}/meta-${sum}.tar"* "${LXD_DIR}/${sum}.tar"* | sha256sum | cut -d' ' -f1)" ]

  # Delete the split image and exported files
  rm "${LXD_DIR}/meta-${sum}.tar"* "${LXD_DIR}/${sum}.tar"*
  lxc image delete splitimage

  # Redo the split image export test, this time with the --filename flag
  # to tell import-busybox to set the 'busybox' filename in the upload.
  # The sum should remain the same as its the same image.
  deps/import-busybox --split --filename --alias splitimage

  lxc image export splitimage "${LXD_DIR}"
  [ "${sum}" = "$(cat "${LXD_DIR}/meta-${sum}.tar"* "${LXD_DIR}/${sum}.tar"* | sha256sum | cut -d' ' -f1)" ]

  # Delete the split image and exported files
  rm "${LXD_DIR}/${sum}.tar"*
  rm "${LXD_DIR}/meta-${sum}.tar"*
  lxc image delete splitimage

  # Test --no-profiles flag
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"
  ! lxc init testimage foo --no-profiles || false
  lxc init testimage foo --no-profiles -s "${poolName}"
  lxc delete -f foo

  # Test container creation
  lxc init testimage foo
  lxc list | grep foo | grep STOPPED
  lxc list fo | grep foo | grep STOPPED

  echo "Invalid container names"
  ! lxc init --empty ".." || false
  # Escaping `\` multiple times due to `lxc` wrapper script munging the first layer
  ! lxc init --empty "\\\\" || false
  ! lxc init --empty "/" || false
  ! lxc init --empty ";" || false

  echo "Too small containers"
  ! lxc init --empty c1 -c limits.memory=0 || false
  ! lxc init --empty c1 -c limits.memory=0% || false

  echo "Containers with snapshots"
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1
  # Invalid snapshot names
  ! lxc snapshot c1 ".." || false
  # Escaping `\` multiple times due to `lxc` wrapper script munging the first layer
  ! lxc snapshot c1 "\\\\" || false
  ! lxc snapshot c1 "/" || false
  [ "$(lxc list -f csv -c S c1)" = "1" ]
  lxc start c1
  lxc snapshot c1
  [ "$(lxc list -f csv -c S c1)" = "2" ]
  lxc delete --force c1

  # Test log directory cleanup after deletion
  [ ! -d "${LXD_DIR}/logs/c1" ]

  # Test list json format
  lxc list --format json | jq --exit-status '.[] | .name == "foo"'

  # Test list with --columns and --fast
  ! lxc list --columns=nsp --fast || false

  # Check volatile.apply_template is correct.
  [ "$(lxc config get foo volatile.apply_template)" = "create" ]

  # Start the instance to clear apply_template.
  lxc start foo
  [ "$(lxc config get foo volatile.apply_template || echo fail)" = "" ]

  # Check volatile.last_state.power is correct.
  [ "$(lxc config get foo volatile.last_state.power)" = "RUNNING" ]

  # Check copying instance clears volatile.last_state.power.
  lxc copy foo bar
  [ "$(lxc config get bar volatile.last_state.power || echo fail)" = "" ]

  # Check that volatile.uuid is regenerated on copy.
  [ "$(lxc config get foo volatile.uuid)" != "$(lxc config get bar volatile.uuid)" ]

  # Check that volatile.uuid can be overridden on copy.
  lxc delete bar
  barUUID="$(uuidgen)"
  lxc copy foo bar -c volatile.uuid="${barUUID}"
  [ "$(lxc config get bar volatile.uuid)" = "${barUUID}" ]

  # Check that volatile.uuid is applied to copy on refresh.
  lxc copy foo bar --refresh
  [ "$(lxc config get foo volatile.uuid)" = "$(lxc config get bar volatile.uuid)" ]

  # Check that volatile.last_state.power is cleared even on refresh.
  [ "$(lxc config get bar volatile.last_state.power || echo fail)" = "" ]

  lxc delete foo -f

  # Test starting container after copy.
  lxc copy bar foo --start
  [ "$(lxc list -f csv -c s foo)" = "RUNNING" ]

  lxc stop foo -f
  lxc delete bar

  # Test container rename
  lxc move foo bar
  [ "$(lxc list -c n -f csv)" = "bar" ]

  # Check volatile.apply_template is altered during rename.
  [ "$(lxc config get bar volatile.apply_template)" = "rename" ]

  lxc rename bar foo
  [ "$(lxc list -c n -f csv)" = "foo" ]

  # Check volatile.apply_template is kept until applied (instance start).
  [ "$(lxc config get foo volatile.apply_template)" = "rename" ]
  lxc rename foo bar

  # gen untrusted cert
  gen_cert_and_key client3

  # don't allow requests without a cert to get trusted data
  [ "$(curl -k -s -o /dev/null -w "%{http_code}" "https://${LXD_ADDR}/1.0/instances/foo")" = "403" ]

  # Test unprivileged container publish
  lxc publish bar --alias=foo-image prop1=val1
  [ "$(lxc image get-property foo-image prop1)" = "val1" ]
  ! CERTNAME="client3" my_curl "https://${LXD_ADDR}/1.0/images" | grep -F "/1.0/images/" || false
  lxc image delete foo-image

  # Test container publish with existing alias
  lxc publish bar --alias=foo-image --alias=bar-image2
  lxc launch testimage baz
  # change the container filesystem so the resulting image is different
  lxc exec baz -- touch /somefile
  lxc stop baz --force
  # publishing another image with same alias should fail
  ! lxc publish baz --alias=foo-image || false
  # publishing another image with same alias and '--reuse' flag should success
  lxc publish baz --alias=foo-image --reuse
  fooImage=$(lxc image list -cF -fcsv foo-image)
  barImage2=$(lxc image list -cF -fcsv bar-image2)
  lxc delete baz
  lxc image delete foo-image bar-image2

  # the first image should have bar-image2 alias and the second image foo-image alias
  if [ "$fooImage" = "$barImage2" ]; then
    echo "foo-image and bar-image2 aliases should be assigned to two different images"
    false
  fi


  # Test container publish with existing alias
  lxc publish bar --alias=foo-image --alias=bar-image2
  lxc launch testimage baz
  # change the container filesystem so the resulting image is different
  lxc exec baz -- touch /somefile
  lxc stop baz --force
  # publishing another image with same aliases
  lxc publish baz --alias=foo-image --alias=bar-image2 --reuse
  fooImage=$(lxc image list -cF -fcsv foo-image)
  barImage2=$(lxc image list -cF -fcsv bar-image2)
  lxc delete baz
  lxc image delete foo-image

  # the second image should have foo-image and bar-image2 aliases and the first one should be removed
  if [ "$fooImage" != "$barImage2" ]; then
    echo "foo-image and bar-image2 aliases should be assigned to the same image"
    false
  fi

  # Ensure invalid compression algorithm is rejected.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc publish bar --compression=ls 2>&1)" = 'Error: Invalid compression algorithm "ls"' ]

  # Ensure compression algorithm cannot be supplied with dangerous arguments.
  lxc init testimage c1
  ! lxc publish c1 --compression="zstd -d -f --pass-through -o ${TEST_DIR}/busybox -- ${LXD_DIR}/containers/c1/rootfs/bin/busybox" || false
  if [ -e "${TEST_DIR}/busybox" ]; then
    echo "Custom compression attack successful!" >&2
    exit 1
  fi
  lxc delete c1

  # Ensure only the arguments known for each compression command are accepted.
  _compression_argument_refused "--keep" lxc publish bar --compression="gzip --keep"
  _compression_argument_refused "-T0" lxc publish bar --compression="zstd -T0"
  _compression_argument_refused "-9" lxc publish bar --compression="squashfs -9"
  _compression_argument_refused "--keep" lxc query --request POST --data '{"name":"b1","compression_algorithm":"gzip --keep"}' /1.0/instances/bar/backups
  _compression_argument_refused "--keep" lxc config set backups.compression_algorithm "gzip --keep"
  _compression_argument_refused "--keep" lxc config set images.compression_algorithm "gzip --keep"
  _compression_argument_refused "-T0" lxc project set default backups.compression_algorithm "zstd -T0"
  _compression_argument_refused "-T0" lxc project set default images.compression_algorithm "zstd -T0"

  # Test image compression on publish
  lxc publish bar --alias=foo-image-compressed --compression=bzip2 prop=val1
  [ "$(lxc image get-property foo-image-compressed prop)" = "val1" ]
  ! CERTNAME="client3" my_curl "https://${LXD_ADDR}/1.0/images" | grep -F "/1.0/images/" || false
  lxc image delete foo-image-compressed

  # Test compression options
  lxc publish bar --alias=foo-image-compressed --compression="gzip --rsyncable" prop=val1
  lxc image delete foo-image-compressed
  lxc publish bar --alias=foo-image-compressed --compression="gzip -1" prop=val1
  lxc image delete foo-image-compressed

  # Test privileged container publish
  lxc profile create priv
  lxc profile set priv security.privileged true
  lxc init testimage barpriv -p default -p priv
  lxc publish barpriv --alias=foo-image prop1=val1
  [ "$(lxc image get-property foo-image prop1)" = "val1" ]
  ! CERTNAME="client3" my_curl "https://${LXD_ADDR}/1.0/images" | grep -F "/1.0/images/" || false
  lxc image delete foo-image
  lxc delete barpriv

  # make sure that privileged containers are not world-readable
  lxc init testimage foo2 -p priv -s "lxdtest-$(basename "${LXD_DIR}")"
  [ "$(stat -L -c "%a" "${LXD_DIR}/containers/foo2")" = "100" ]
  lxc delete foo2
  lxc profile delete priv

  # Test that containers without metadata.yaml are published successfully.
  lxc init testimage nometadata
  rm -f "${LXD_DIR}/containers/nometadata/metadata.yaml"
  lxc publish nometadata --alias=nometadata-image
  lxc image delete nometadata-image
  lxc delete nometadata

  # Test public images
  lxc publish --public bar --alias=bar-image2
  CERTNAME="client3" my_curl "https://${LXD_ADDR}/1.0/images" | grep -F "/1.0/images/"
  lxc image delete bar-image2

  echo "Check that instances can be initialized, launched, and refreshed from private images in non-default projects"

  local LXD2_DIR
  LXD2_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD2_DIR}" true

  LXD_DIR="${LXD2_DIR}" ensure_import_testimage
  LXD_DIR="${LXD2_DIR}" lxc project create bar
  LXD_DIR="${LXD2_DIR}" lxc image copy testimage local: --alias testimage --target-project bar

  LXD_DIR="${LXD2_DIR}" lxc project create foo
  LXD_DIR="${LXD2_DIR}" lxc profile show default | LXD_DIR="${LXD2_DIR}" lxc profile edit default --project foo
  LXD_DIR="${LXD2_DIR}" lxc init testimage c1 --project bar --target-project foo
  LXD_DIR="${LXD2_DIR}" lxc launch testimage c2 --project bar --target-project foo
  LXD_DIR="${LXD2_DIR}" lxc file push --quiet "$(command -v devlxd-client)" c2/bin/ --project foo
  LXD_DIR="${LXD2_DIR}" setup_instance_gocoverage c2 foo
  LXD_DIR="${LXD2_DIR}" lxc exec c2 --project foo -- devlxd-client get-state | jq --exit-status '.auth == "untrusted"'
  LXD_DIR="${LXD2_DIR}" lxc rebuild testimage c2 --project bar --target-project foo --force
  ! LXD_DIR="${LXD2_DIR}" lxc exec c2 --project foo -- devlxd-client get-state || false
  LXD_DIR="${LXD2_DIR}" lxc delete c1 c2 --project foo --force

  shutdown_lxd "${LXD2_DIR}"
  rm -rf "${LXD2_DIR}"

  # Test invalid instance names
  [ "$(! "${_LXC}" init testimage -- -abc 2>&1 1>/dev/null || echo fail)" = 'Error: Invalid instance name "-abc": Name must not start with "-" character' ]
  [ "$(! "${_LXC}" init testimage abc- 2>&1 1>/dev/null || echo fail)" = 'Error: Invalid instance name "abc-": Name must not end with "-" character' ]
  [ "$(! "${_LXC}" init testimage 1234 2>&1 1>/dev/null || echo fail)" = 'Error: Invalid instance name "1234": Name cannot be a number' ]
  [ "$(! "${_LXC}" init testimage foo.bar 2>&1 1>/dev/null || echo fail)" = 'Error: Invalid instance name "foo.bar": Name can only contain alphanumeric and hyphen characters' ]
  [ "$(! "${_LXC}" init testimage a_b_c 2>&1 1>/dev/null || echo fail)" = 'Error: Invalid instance name "a_b_c": Name can only contain alphanumeric and hyphen characters' ]
  [ "$(! "${_LXC}" init testimage aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 2>&1 1>/dev/null || echo fail)" = 'Error: Invalid instance name "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": Name must be 1-63 characters long' ]

  # Test snapshot publish
  lxc snapshot bar
  lxc publish bar/snap0 --alias foo
  lxc init foo bar2
  lxc list -c n | grep bar2
  lxc delete bar2
  lxc image delete foo

  # Delete the bar container we've used for several tests
  [ -L "${LXD_DIR}/snapshots/bar" ]
  local snapshots_target
  snapshots_target="$(readlink "${LXD_DIR}/snapshots/bar")"
  [ -d "${snapshots_target}" ]
  lxc delete bar

  # lxc delete should also delete all snapshots of bar (the symlink and its target)
  [ ! -L "${LXD_DIR}/snapshots/bar" ]
  [ ! -e "${LXD_DIR}/snapshots/bar" ]
  [ ! -e "${snapshots_target}" ]

  # Test alias support
  cp "${LXD_CONF}/config.yml" "${LXD_CONF}/config.yml.bak"

  #   1. Basic built-in alias functionality
  [ "$(lxc ls)" = "$(lxc list)" ]
  #   2. Basic user-defined alias functionality
  printf "aliases:\\n  l: list\\n" >> "${LXD_CONF}/config.yml"
  [ "$(lxc l)" = "$(lxc list)" ]
  #   3. Built-in aliases and user-defined aliases can coexist
  [ "$(lxc ls)" = "$(lxc l)" ]
  #   4. Multi-argument alias keys and values
  echo "  i ls: image list" >> "${LXD_CONF}/config.yml"
  [ "$(lxc i ls)" = "$(lxc image list)" ]
  #   5. Aliases where len(keys) != len(values) (expansion/contraction of number of arguments)
  printf "  ils: image list\\n  container ls: list\\n" >> "${LXD_CONF}/config.yml"
  [ "$(lxc ils)" = "$(lxc image list)" ]
  [ "$(lxc container ls)" = "$(lxc list)" ]
  #   6. User-defined aliases override built-in aliases
  echo "  cp: list" >> "${LXD_CONF}/config.yml"
  [ "$(lxc ls)" = "$(lxc cp)" ]
  #   7. User-defined aliases override commands and don't recurse
  lxc init --empty foo
  LXC_CONFIG_SHOW=$(lxc config show foo --expanded)
  echo "  config show: config show --expanded" >> "${LXD_CONF}/config.yml"
  [ "$(lxc config show foo)" = "$LXC_CONFIG_SHOW" ]
  lxc delete foo

  # Restore the config to remove the aliases
  mv "${LXD_CONF}/config.yml.bak" "${LXD_CONF}/config.yml"

  # Test randomly named container creation
  RDNAME="$(lxc init --empty --quiet | sed 's/Instance name is: //')"
  lxc delete "${RDNAME}"

  # Test "nonetype" container creation
  wait_for "${LXD_ADDR}" my_curl -X POST --fail-with-body -H 'Content-Type: application/json' "https://${LXD_ADDR}/1.0/instances" \
        -d '{"name":"nonetype","source":{"type":"none"}}'
  lxc delete nonetype

  # Test "nonetype" container creation with an LXC config
  wait_for "${LXD_ADDR}" my_curl -X POST --fail-with-body -H 'Content-Type: application/json' "https://${LXD_ADDR}/1.0/instances" \
        -d '{"name":"configtest","config":{"raw.lxc":"lxc.hook.clone=/bin/true"},"source":{"type":"none"}}'
  # shellcheck disable=SC2102
  my_curl "https://${LXD_ADDR}/1.0/instances/configtest" | jq --exit-status '.metadata.config["raw.lxc"] == "lxc.hook.clone=/bin/true"'
  lxc delete configtest

  # Test activateifneeded/shutdown
  LXD_ACTIVATION_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_ACTIVATION_DIR}" true
  (
    set -e
    # shellcheck disable=SC2030
    LXD_DIR=${LXD_ACTIVATION_DIR}
    ensure_import_testimage
    lxd activateifneeded --debug 2>&1 | grep -F "Daemon has core.https_address set, activating..."
    lxc config unset core.https_address --force-local
    ! lxd activateifneeded --debug 2>&1 | grep -F "activating..." || false
    lxc init testimage autostart --force-local
    ! lxd activateifneeded --debug 2>&1 | grep -F "activating..." || false
    lxc config set autostart boot.autostart true --force-local

    # Restart the daemon, this forces the global database to be dumped to disk.
    shutdown_lxd "${LXD_DIR}"
    respawn_lxd "${LXD_DIR}" true
    lxc stop --force autostart --force-local

    lxd activateifneeded --debug 2>&1 | grep -F "Daemon has auto-started instances, activating..."

    lxc config unset autostart boot.autostart --force-local

    # Restart the daemon, this forces the global database to be dumped to disk.
    shutdown_lxd "${LXD_DIR}"
    respawn_lxd "${LXD_DIR}" true

    ! lxd activateifneeded --debug 2>&1 | grep -F "activating..." || false

    lxc start autostart --force-local
    PID="$(lxc list --force-local -f csv -c p autostart)"
    shutdown_lxd "${LXD_DIR}"

    # Stopping LXD should also stop the instances
    ! [ -d "/proc/${PID}" ] || false

    # `lxd activateifneeded` will error out due to LXD being stopped and not having any Unix socket to wake it up
    # but it should also log something about the activation status
    OUTPUT="$(! lxd activateifneeded --debug 2>&1 || false)"
    echo "${OUTPUT}" | grep -F "Daemon has auto-started instances, activating..."

    # shellcheck disable=SC2031
    respawn_lxd "${LXD_DIR}" true

    lxc list --force-local autostart | grep -wF RUNNING

    # Check for scheduled instance snapshots
    lxc stop --force autostart --force-local
    lxc config set autostart snapshots.schedule "* * * * *" --force-local
    shutdown_lxd "${LXD_DIR}"

    # `lxd activateifneeded` will error out due to LXD being stopped and not having any Unix socket to wake it up
    # but it should also log something about the activation status
    OUTPUT="$(! lxd activateifneeded --debug 2>&1 || false)"
    echo "${OUTPUT}" | grep -F "Daemon has scheduled instance snapshots, activating..."

    # shellcheck disable=SC2031
    respawn_lxd "${LXD_DIR}" true

    lxc config unset autostart snapshots.schedule --force-local

    # Check for scheduled volume snapshots
    storage_pool="lxdtest-$(basename "${LXD_DIR}")"

    lxc storage volume create "${storage_pool}" vol --force-local

    shutdown_lxd "${LXD_DIR}"
    ! lxd activateifneeded --debug 2>&1 | grep -F "activating..." || false

    # shellcheck disable=SC2031
    respawn_lxd "${LXD_DIR}" true

    lxc storage volume set "${storage_pool}" vol snapshots.schedule="* * * * *" --force-local

    shutdown_lxd "${LXD_DIR}"

    # `lxd activateifneeded` will error out due to LXD being stopped and not having any Unix socket to wake it up
    # but it should also log something about the activation status
    OUTPUT="$(! lxd activateifneeded --debug 2>&1 || false)"
    echo "${OUTPUT}" | grep -F "Daemon has scheduled volume snapshots, activating..."

    # shellcheck disable=SC2031
    respawn_lxd "${LXD_DIR}" true

    lxc delete autostart --force --force-local
    lxc storage volume delete "${storage_pool}" vol --force-local
  )
  # shellcheck disable=SC2031,2269
  LXD_DIR=${LXD_DIR}
  kill_lxd "${LXD_ACTIVATION_DIR}"

  # Create and start a container
  lxc launch testimage foo
  [ "$(lxc list -f csv -c ns)" = "foo,RUNNING" ]
  # Record the MAC address
  mac1=$(lxc exec foo -- cat /sys/class/net/eth0/address)

  if lxc info | grep -F 'unpriv_binfmt: "true"'; then
    # Test binfmt_misc support
    lxc exec foo -- mount -t binfmt_misc none /proc/sys/fs/binfmt_misc
    [ "$(lxc exec foo -- cat /proc/sys/fs/binfmt_misc/status)" = "enabled" ]
  fi

  # Reboot to check if the MAC persists across restarts
  lxc restart foo --force
  mac2=$(lxc exec foo -- cat /sys/class/net/eth0/address)
  if [ -n "${mac1}" ] && [ -n "${mac2}" ] && [ "${mac1}" != "${mac2}" ]; then
    echo "==> MAC addresses didn't match across restarts (${mac1} vs ${mac2})"
    false
  fi

  # Test freeze/pause
  lxc pause foo
  [ "$(lxc list -f csv -c s foo)" = "FROZEN" ]
  ! lxc stop foo || false
  lxc start foo
  [ "$(lxc list -f csv -c s foo)" = "RUNNING" ]
  lxc pause foo
  [ "$(lxc list -f csv -c s foo)" = "FROZEN" ]
  lxc stop -f foo
  lxc start foo

  # Test instance types
  lxc init --empty test-limits -t c0.5-m0.2 -d "${SMALL_ROOT_DISK}"
  [ "$(lxc config get test-limits limits.cpu)" = "1" ]
  [ "$(lxc config get test-limits limits.cpu.allowance)" = "50%" ]
  [ "$(lxc config get test-limits limits.memory)" = "204MiB" ]
  lxc delete test-limits

  # Test last_used_at field is working properly
  lxc init testimage last-used-at-test
  lxc list last-used-at-test --format json | jq --exit-status '.[].last_used_at == "1970-01-01T00:00:00Z"'
  lxc start last-used-at-test
  lxc list last-used-at-test --format json | jq --exit-status '.[].last_used_at != "1970-01-01T00:00:00Z"'
  lxc delete last-used-at-test --force

  # Test user, group and cwd
  [ "$(lxc exec foo --user 1000 -- id -u)" = "1000" ]
  [ "$(lxc exec foo --group 1000 -- id -g)" = "1000" ]
  [ "$(lxc exec foo --cwd /tmp -- pwd)" = "/tmp" ]

  [ "$(lxc exec foo --user 1234 --group 5678 --cwd /tmp -- id -u)" = "1234" ]
  [ "$(lxc exec foo --user 1234 --group 5678 --cwd /tmp -- id -g)" = "5678" ]
  [ "$(lxc exec foo --user 1234 --group 5678 --cwd /tmp -- pwd)" = "/tmp" ]
  [ "$(lxc exec foo -- pwd)" = "/root" ]
  # check that we can set the environment
  lxc exec --env BEST_BAND=meshuggah foo -- env | grep -xF BEST_BAND=meshuggah

  # check that environment variables work with profiles
  lxc profile create clash

  # check that environment variables cannot contain line breaks
  local invalidEnvValue="foo
  bar"
  ! lxc profile set clash environment.INVALID_ENV_VALUE="${invalidEnvValue}" || false
  ! lxc config set foo environment.INVALID_ENV_VALUE="${invalidEnvValue}" || false

  # check that keys written to the LXC configuration cannot contain line breaks or "=" in their key or value
  local key
  for key in environment.INVALID linux.sysctl.net.ipv4.ip_forward limits.kernel.nofile; do
    ! lxc profile set clash "${key}=${invalidEnvValue}" || false
    ! lxc config set foo "${key}=${invalidEnvValue}" || false
    ! lxc profile set clash "${key}${invalidEnvValue}=1" || false
    ! lxc config set foo "${key}${invalidEnvValue}=1" || false
  done

  # Profile updates run as an operation, so check the result of the operation rather than the exit code of lxc query.
  local op_id
  op_id="$(lxc query -X PATCH /1.0/profiles/clash --data '{"config": {"environment.FOO=BAR": "1"}}' | jq --exit-status --raw-output '.id')"
  lxc query "/1.0/operations/${op_id}/wait?timeout=30" | jq --exit-status '
    .status == "Failure" and
    .err_code == 500 and
    (.err | contains("Invalid configuration key \"environment.FOO=BAR\": Key cannot contain \"=\""))
  '

  # Instance updates via PATCH are synchronous, so lxc query fails directly.
  [ "$(! "${_LXC}" query -X PATCH /1.0/instances/foo --data '{"config": {"environment.FOO=BAR": "1"}}' 2>&1)" = 'Error: Invalid config: Invalid configuration key "environment.FOO=BAR": Key cannot contain "="' ]

  # check that a line break in the key suffix is rejected
  op_id="$(lxc query -X PATCH /1.0/profiles/clash --data '{"config": {"environment.FOO\nBAR": "1"}}' | jq --exit-status --raw-output '.id')"
  lxc query "/1.0/operations/${op_id}/wait?timeout=30" | jq --exit-status '
    .status == "Failure" and
    .err_code == 500 and
    (.err | contains("Invalid configuration key \"environment.FOO\\nBAR\": Key cannot contain control characters (including line breaks)"))
  '

  [ "$(! "${_LXC}" query -X PATCH /1.0/instances/foo --data '{"config": {"environment.FOO\nBAR": "1"}}' 2>&1)" = 'Error: Invalid config: Invalid configuration key "environment.FOO\nBAR": Key cannot contain control characters (including line breaks)' ]

  lxc profile set clash environment.BEST_BAND=clash
  lxc profile add foo clash
  lxc exec foo -- env | grep -xF BEST_BAND=clash
  lxc exec --env BEST_BAND=meshuggah foo -- env | grep -xF BEST_BAND=meshuggah
  lxc profile remove foo clash
  ! lxc exec foo -- env | grep -F BEST_BAND= || false
  lxc exec --env BEST_BAND=meshuggah foo -- env | grep -xF BEST_BAND=meshuggah
  lxc profile delete clash

  # check that we can get the return code for a non- wait-for-websocket exec
  op="$(my_curl -X POST --fail-with-body -H 'Content-Type: application/json' "https://${LXD_ADDR}/1.0/instances/foo/exec" -d '{"command": ["echo", "test"], "environment": {}, "wait-for-websocket": false, "interactive": false}' | jq --exit-status --raw-output .operation)"
  my_curl "https://${LXD_ADDR}${op}/wait" | jq --exit-status '.metadata.metadata.return != "null"'

  # test file transfer
  echo abc > "${LXD_DIR}/in"

  lxc file push "${LXD_DIR}/in" foo/root/
  lxc file push "${LXD_DIR}/in" foo/root/in1
  echo def | lxc file push - foo/root/in2
  [ "$(lxc exec foo -- /bin/cat /root/in)" = "abc" ]
  [ "$(lxc file pull foo/root/in1 -)" = "abc" ]
  [ "$(lxc file pull foo/root/in2 -)" = "def" ]
  lxc file delete foo/root/in foo/root/in1 foo/root/in2

  rm "${LXD_DIR}/in"

  # test lxc file edit doesn't change target file's owner and permissions
  echo "content" | lxc file push - foo/tmp/edit_test
  lxc exec foo -- chown 55:55 /tmp/edit_test
  lxc exec foo -- chmod 555 /tmp/edit_test
  echo "new content" | lxc file edit foo/tmp/edit_test
  [ "$(lxc exec foo -- cat /tmp/edit_test)" = "new content" ]
  [ "$(lxc exec foo -- stat -c '%u %g %a' /tmp/edit_test)" = "55 55 555" ]

  # make sure stdin is chowned to our container root uid (Issue #590)
  [ -t 0 ] && [ -t 1 ] && lxc exec foo -- chown 1000:1000 /proc/self/fd/0

  # test exec with/without "--" separator
  lxc exec foo -- true
  lxc exec foo true

  # Detect regressions/hangs in exec
  sum=$(ps aux | tee "${LXD_DIR}/out" | lxc exec foo -- md5sum)
  [ "${sum}" = "$(md5sum < "${LXD_DIR}/out")" ]
  rm "${LXD_DIR}/out"

  # Check piping stdin into exec
  echo foo | lxc exec foo -- tee /tmp/foo
  [ "$(lxc file pull foo/tmp/foo -)" = "foo" ]

  # cleanup
  lxc delete foo -f

  lxc launch testimage deleterunning
  my_curl -X DELETE "https://${LXD_ADDR}/1.0/instances/deleterunning" | grep "Instance is running"
  lxc delete deleterunning -f

  # check that an apparmor profile is created for this container, that it is
  # unloaded on stop, and that it is deleted when the container is deleted
  lxc launch testimage lxd-apparmor-test

  aa_namespace="lxd-lxd-apparmor-test_<$(echo "${LXD_DIR}" | sed -e 's/\//-/g' -e 's/^.//')>"
  aa-status | grep -F -e ":${aa_namespace}:unconfined" -e ":${aa_namespace}://unconfined"
  lxc stop lxd-apparmor-test --force
  ! aa-status | grep -F ":${aa_namespace}:" || false

  lxc delete lxd-apparmor-test
  [ ! -f "${LXD_DIR}/security/apparmor/profiles/lxd-lxd-apparmor-test" ]

  if [ "$(awk '/^Seccomp:/ {print $2}' "/proc/self/status")" -eq "0" ]; then
    lxc launch testimage lxd-seccomp-test
    init="$(lxc list -f csv -c p lxd-seccomp-test)"
    [ "$(awk '/^Seccomp:/ {print $2}' "/proc/${init}/status")" -eq "2" ]
    lxc stop --force lxd-seccomp-test
    lxc config set lxd-seccomp-test security.syscalls.deny_default false
    lxc start lxd-seccomp-test
    init="$(lxc list -f csv -c p lxd-seccomp-test)"
    [ "$(awk '/^Seccomp:/ {print $2}' "/proc/${init}/status")" -eq "0" ]
    lxc delete --force lxd-seccomp-test
  else
    echo "==> SKIP: seccomp tests (seccomp filtering is externally enabled)"
  fi

  # Test boot.host_shutdown_timeout config setting
  lxc init --empty configtest --config boot.host_shutdown_timeout=45
  [ "$(lxc config get configtest boot.host_shutdown_timeout)" -eq 45 ]
  lxc config set configtest boot.host_shutdown_timeout 15
  [ "$(lxc config get configtest boot.host_shutdown_timeout)" -eq 15 ]
  lxc delete configtest

  # Test deleting multiple images
  # Start 3 containers to create 3 different images
  lxc launch testimage c1
  lxc launch testimage c2
  lxc launch testimage c3
  lxc exec c1 -- touch /tmp/c1
  lxc exec c2 -- touch /tmp/c2
  lxc exec c3 -- touch /tmp/c3
  lxc publish --force c1 --alias=image1
  lxc publish --force c2 --alias=image2
  lxc publish --force c3 --alias=image3
  # Delete multiple images with lxc delete and confirm they're deleted
  lxc image delete local:image1 local:image2 local:image3
  ! lxc image list | grep -wF image1 || false
  ! lxc image list | grep -wF image2 || false
  ! lxc image list | grep -wF image3 || false
  # Cleanup the containers
  lxc delete --force c1 c2 c3

  # Test --all flag
  lxc init testimage c1
  lxc init testimage c2
  lxc start --all
  lxc list | grep c1 | grep RUNNING
  lxc list | grep c2 | grep RUNNING

  # Test --all flag on project with no instances
  lxc project create p1
  lxc start --all --project p1
  lxc project delete p1

  # Find the respective operation
  bulk_op="$(lxc query -X GET '/1.0/operations?recursion=2' | jq --exit-status '.. | objects | select(.description == "Updating the state of multiple instances")')"

  # There should be 2 child operations under one parent operation, that's 3 operations in total.
  # Explanation of the jq query:
  #  - .children? // [] : safely access children (empty array if missing).
  #  -[., (.children? // [])[]] : create an array containing:
  #    - the parent object .
  #    - all its children
  #  - length — count them.
  jq --exit-status '([., (.children? // [])[]] | length) == 3' <<< "${bulk_op}"

  # Grab the ID of the parent operation
  parent_op="$(jq --raw-output --exit-status '.id' <<< "${bulk_op}")"

  # Check there are 3 operations in total when querying the specific operation ID too.
  lxc query -X GET "/1.0/operations/${parent_op}?recursion=1" | jq --exit-status '.. | objects | select(.description == "Updating the state of multiple instances") | ([., (.children? // [])[]] | length) == 3'

  lxc freeze c2
  lxc list | grep c2 | grep FROZEN
  lxc start --all
  lxc list | grep c1 | grep RUNNING
  lxc list | grep c2 | grep RUNNING

  ! lxc stop --all c1 || false
  lxc stop --all -f
  lxc list | grep c1 | grep STOPPED
  lxc list | grep c2 | grep STOPPED
  # Cleanup the containers
  lxc delete --force c1 c2

  # Test --all flag in a non-default project
  lxc project create foo
  ensure_import_testimage foo
  lxc profile show default | lxc profile edit default --project foo
  lxc init testimage c1 --project foo
  lxc init testimage c2 --project foo
  lxc start --all --project foo
  lxc list --project foo | grep c1 | grep RUNNING
  lxc list --project foo | grep c2 | grep RUNNING

  lxc freeze c2 --project foo
  lxc list --project foo | grep c2 | grep FROZEN
  lxc start --all --project foo
  lxc list --project foo | grep c1 | grep RUNNING
  lxc list --project foo | grep c2 | grep RUNNING

  ! lxc stop --all c1 --project foo || false
  lxc stop --all --force --project foo
  lxc list --project foo | grep c1 | grep STOPPED
  lxc list --project foo | grep c2 | grep STOPPED

  # Cleanup the containers and project
  lxc delete --force c1 c2 --project foo
  lxc image delete testimage --project foo
  lxc project delete foo

  # The `lxd start --all` and `lxc stop --all` tests creation bulk operation with the parent operation of type 72 (InstanceStateUpdateBulk).
  # Bulk operations are persisted for 24 hours, so we need to clean them up.
  lxd sql global 'DELETE FROM operations WHERE type=72'

  # Ephemeral
  lxc launch testimage foo --ephemeral
  OLD_INIT="$(lxc list -f csv -c p foo)"

  REBOOTED="false"

  for _ in $(seq 60); do
    NEW_INIT="$(lxc list -f csv -c p foo)"

    # If init process is running, check if is old or new process.
    if [ -n "${NEW_INIT}" ]; then
      if [ "${OLD_INIT}" != "${NEW_INIT}" ]; then
        REBOOTED="true"
        break
      else
        lxc exec foo -- reboot -f || true  # Signal to running old init process to reboot if not rebooted yet.
      fi
    fi

    sleep 0.5
  done

  [ "${REBOOTED}" = "true" ]

  lxc publish foo --alias foo --force
  lxc image delete foo

  lxc restart -f foo
  lxc stop foo --force
  ! lxc list | grep -wF foo || false

  # Test renaming/deletion of the default profile
  ! lxc profile rename default foobar || false
  ! lxc profile delete default || false

  lxc init --empty c1
  result="$(! lxc config device override c1 root pool=bla 2>&1)"
  if ! echo "${result}" | grep "Error: Cannot update root disk device pool name"; then
    echo "Should fail device override because root disk device storage pool cannot be changed."
    false
  fi

  lxc delete c1

  # Should fail to override root device storage pool when the new pool does not exist.
  ! lxc init testimage c1 -d root,pool=bla || false

  # Should succeed in overriding root device storage pool when the pool does exist and the override occurs at create time.
  lxc storage create bla dir
  lxc init --empty c1 -d root,pool=bla
  lxc config show c1 --expanded | grep -Pz '  root:\n    path: /\n    pool: bla\n    type: disk\n'

  lxc storage volume create bla vol1
  lxc storage volume create bla vol2
  lxc config device add c1 dev disk source=vol1 pool=bla path=/vol

  # Should not be able to override a device that is not part of a profile (i.e. has been specifically added).
  result="$(! lxc config device override c1 dev source=vol2 2>&1)"
  if ! echo "${result}" | grep "Error: The device already exists"; then
    echo "Should fail because device is defined against the instance not the profile."
    false
  fi

  lxc delete c1
  lxc storage volume delete bla vol1
  lxc storage volume delete bla vol2
  lxc storage delete bla

  # Test rebuilding an instance with its original image.
  lxc launch testimage c1
  lxc exec c1 -- touch /data.txt
  lxc exec c1 -- sync
  lxc stop -f c1
  lxc rebuild testimage c1
  lxc start c1
  ! lxc exec c1 -- stat /data.txt || false
  lxc delete c1 -f

  # Test a forced rebuild and make sure the volatile.uuid is preserved across the rebuild.
  lxc launch testimage c1
  ORIGINAL_UUID="$(lxc config get c1 volatile.uuid)"
  ! lxc rebuild testimage c1 || false
  lxc rebuild testimage c1 --force
  [ "$(lxc config get c1 volatile.uuid)" = "${ORIGINAL_UUID}" ]
  lxc delete c1 -f

  # Test rebuilding an instance with a new image.
  lxc init c1 --empty
  [ "$(lxc config get c1 image.os || echo fail)" = "" ]
  lxc rebuild testimage c1
  [ "$(lxc config get c1 image.os)" = "BusyBox" ]
  lxc start c1

  # An unprivileged container rebuilt before its first start must still get an ID map.
  [ "$(lxc config get c1 volatile.idmap.current)" != "[]" ]
  [ "$(lxc exec c1 -- cat /proc/self/uid_map | awk '{print $3}')" != "4294967295" ]
  lxc delete c1 -f

  # An unprivileged container whose saved ID map is empty must get one on rebuild.
  lxc init testimage c1
  lxc config set c1 volatile.idmap.current '[]'
  lxc rebuild testimage c1
  lxc start c1
  [ "$(lxc config get c1 volatile.idmap.current)" != "[]" ]
  [ "$(lxc exec c1 -- cat /proc/self/uid_map | awk '{print $3}')" != "4294967295" ]
  lxc delete c1 -f

  # Starting an unprivileged container without an ID map must be refused.
  lxc init testimage c1
  lxc config set c1 volatile.idmap.next '[]'
  lxc config set c1 volatile.idmap.current '[]'
  ! lxc start c1 || false
  lxc delete c1

  # The saved runtime state is on the volume a rebuild replaces, so a rebuilt instance must not be stateful.
  lxc init testimage c1
  lxd sql global "UPDATE instances SET stateful=1 WHERE name='c1'"
  lxc query /1.0/instances/c1 | jq --exit-status '.stateful == true'
  lxc rebuild testimage c1
  lxc query /1.0/instances/c1 | jq --exit-status '.stateful == false'
  lxc start c1
  lxc delete -f c1

  # Test rebuilding an instance with an empty file system.
  lxc init testimage c1
  [ "$(lxc config get c1 image.os)" = "BusyBox" ]
  lxc rebuild c1 --empty
  [ "$(lxc config get c1 image.os || echo fail)" = "" ]
  lxc delete c1

  # Test that rebuild succeeds after a file operation.
  lxc init testimage c1
  lxc file create c1/foo
  lxc rebuild testimage c1
  lxc delete c1

  # Test assigning an empty profile (with no root disk device) to an instance.
  lxc init --empty c1
  lxc profile create foo
  ! lxc profile assign c1 foo || false
  lxc profile delete foo
  lxc delete c1

  # Test assigning a profile through a YAML file to an instance.
  local poolName
  poolName="lxdtest-$(basename "${LXD_DIR}")"
  lxc profile create foo << EOF
config:
  limits.cpu: 2
  limits.memory: 1024MiB
description: Test profile
devices:
  root:
    path: /
    pool: ${poolName}
    type: disk
EOF
  lxc init --empty c1 --profile foo
  [ "$(lxc config get c1 limits.cpu --expanded)" = "2" ]
  [ "$(lxc config get c1 limits.memory --expanded)" = "1024MiB" ]
  lxc delete c1
  lxc profile delete foo

  # Multiple ephemeral instances delete
  lxc launch testimage c1 --ephemeral
  lxc launch testimage c2 --ephemeral
  lxc launch testimage c3 --ephemeral

  # Check deletion via force delete and force stop code paths
  lxc delete -f c1
  lxc stop -f c2 c3
  [ "$(lxc list -f csv -c n || echo fail)" = "" ]

  sub_test "instance-shutdown lifecycle events say whether the instance restarts"
  lxc launch testimage c1
  local monfile="${TEST_DIR}/instance-shutdown.jsonl"
  lxc_monitor_start "${monfile}" --type=lifecycle --format=json
  local mon_pid="${LXC_MONITOR_PID}"

  # Guest initiated reboot.
  lxc exec c1 -- reboot -f || true
  for _ in $(seq 30); do
    jq --exit-status --slurp 'any(.[]; .metadata.action == "instance-restarted")' "${monfile}" && break
    sleep 1
  done

  # Guest initiated power off.
  lxc exec c1 -- poweroff -f || true
  for _ in $(seq 30); do
    [ "$(lxc list -f csv -c s c1)" = "STOPPED" ] && break
    sleep 1
  done

  # Clean restart and shutdown through the API.
  lxc start c1
  lxc restart c1
  lxc stop c1

  # A forced stop sends no instance-shutdown event.
  lxc start c1
  lxc stop --force c1
  for _ in $(seq 10); do
    jq --exit-status --slurp 'any(.[]; .metadata.action == "instance-stopped")' "${monfile}" && break
    sleep 1
  done

  kill_go_proc "${mon_pid}"
  jq --exit-status --slurp '[.[] | select(.metadata.action == "instance-shutdown") | .metadata.context.action] == ["reboot", "stop", "reboot", "stop"]' "${monfile}"
  rm "${monfile}"
  lxc delete c1

  # Cleanup
  fingerprint="$(lxc config trust ls --format csv | cut -d, -f4)"
  lxc config trust remove "${fingerprint}"
  lxc remote remove localhost
}

_loopback_ip_addresses_check() {
  local instance="${1}"
  local ipv4="${2}"
  local ipv6="${3}"

  sub_test "Non-loopback addresses on lo are shown by lxc list"
  lxc list -f csv -c 4 "${instance}" | grep -F "${ipv4} (lo)"
  lxc list -f csv -c 6 "${instance}" | grep -F "${ipv6} (lo)"

  sub_test "Loopback addresses on lo remain hidden by lxc list"
  ! lxc list -f csv -c 4 "${instance}" | grep -E '^"?127\.0\.0\.1 \(lo\)"?$' || false
  ! lxc list -f csv -c 6 "${instance}" | grep -E '^"?::1 \(lo\)"?$' || false

  sub_test "lxc info shows lo with the non-loopback addresses"
  lxc info "${instance}" | grep -F "${ipv4}/32 (global)"
  lxc info "${instance}" | grep -F "${ipv6}/128 (global)"

  sub_test "The addresses are present in the instance state"
  lxc list -f json "${instance}" | jq --exit-status \
    --arg instance "${instance}" \
    --arg ipv4 "${ipv4}" \
    '.[] | select(.name == $instance) | .state.network.lo.addresses | any(.address == $ipv4)'
}

test_loopback_ip_addresses() {
  ensure_import_testimage

  lxc launch testimage lo-test
  lxc exec lo-test -- ip addr add 192.0.2.10/32 dev lo
  lxc exec lo-test -- ip -6 addr add 2001:db8::10/128 dev lo
  _loopback_ip_addresses_check lo-test 192.0.2.10 2001:db8::10
  lxc delete -f lo-test
}

test_loopback_ip_addresses_vm() {
  ensure_import_ubuntu_vm_image

  lxc launch ubuntu-vm lo-vm-test --vm -c limits.memory=384MiB -d "${SMALL_VM_ROOT_DISK}"
  waitInstanceReady lo-vm-test
  lxc exec lo-vm-test -- ip addr add 192.0.2.11/32 dev lo
  lxc exec lo-vm-test -- ip -6 addr add 2001:db8::11/128 dev lo
  _loopback_ip_addresses_check lo-vm-test 192.0.2.11 2001:db8::11
  lxc delete -f lo-vm-test
}

# systemd-logind must be running for a VM to act on the ACPI power button.
# Booting a small VM can take over 120s in CI, longer than a single lxc call may
# run, so wait across several calls.
_wait_logind() {
  local name="${1}"
  for _ in 1 2 3; do
    lxc exec "${name}" -- timeout 100 sh -c 'until systemctl is-active --quiet systemd-logind; do sleep 1; done' && return 0
  done
  return 1
}

# Run "lxc <action> <name>" and check the instance-shutdown event's context
# action. The monitor is started just before the action because every lxc call,
# including "lxc monitor", is stopped after 120s.
_check_shutdown_action() {
  local action="${1}" name="${2}" expected="${3}"
  local monfile="${TEST_DIR}/instance-shutdown-${action}.jsonl"
  lxc_monitor_start "${monfile}" --type=lifecycle --format=json
  local mon_pid="${LXC_MONITOR_PID}"

  lxc "${action}" "${name}"

  for _ in $(seq 10); do
    jq --exit-status --slurp 'any(.[]; .metadata.action == "instance-shutdown")' "${monfile}" && break
    sleep 1
  done

  kill_go_proc "${mon_pid}"
  jq --exit-status --slurp --arg expected "${expected}" '[.[] | select(.metadata.action == "instance-shutdown") | .metadata.context.action] == [$expected]' "${monfile}"
  rm "${monfile}"
}

test_instance_shutdown_action_vm() {
  ensure_import_ubuntu_vm_image

  lxc launch ubuntu-vm v1 --vm -c limits.memory=384MiB -d "${SMALL_VM_ROOT_DISK}"
  waitInstanceReady v1
  _wait_logind v1
  _check_shutdown_action restart v1 reboot

  waitInstanceReady v1
  _wait_logind v1
  _check_shutdown_action stop v1 stop

  lxc delete -f v1
}

test_snap_basic_usage_vm() {
  ensure_import_ubuntu_vm_image

  echo "==> Create a VM suitable for stateful stop/start"
  lxc launch ubuntu-vm v1 --vm -c migration.stateful=true -c limits.memory=384MiB -d root,size.state=384MiB -d "${SMALL_VM_ROOT_DISK}"
  waitInstanceReady v1

  echo "==> Stateful stop"
  INITIAL_BOOT_ID="$(lxc exec v1 -- cat /proc/sys/kernel/random/boot_id)"
  lxc stop --stateful v1
  [ "$(lxc list -f csv -c s)" = "STOPPED" ]

  echo "==> Stateful start"
  lxc start v1
  # the lxd-agent needs a bit of time to dial back in even when statefully restored
  waitInstanceReady v1
  [ "$(lxc exec v1 -- cat /proc/sys/kernel/random/boot_id)" = "${INITIAL_BOOT_ID}" ]
  check_proc_unprivileged "$(lxc query /1.0/instances/v1/state | jq --exit-status .pid)" qemu

  sub_test "Stateful snapshot restore"
  lxc snapshot v1 s1 --stateful
  lxc restore v1 s1 --stateful
  waitInstanceReady v1
  [ "$(lxc exec v1 -- cat /proc/sys/kernel/random/boot_id)" = "${INITIAL_BOOT_ID}" ]
  check_proc_unprivileged "$(lxc query /1.0/instances/v1/state | jq --exit-status .pid)" qemu

  sub_test "Hotplug a NIC and read the config share in a statefully restored VM"
  # migration.stateful=true only allows extra disks from shared storage pools.
  lxc config device add v1 eth1 nic nictype=p2p name=eth1
  lxc exec v1 -- mkdir -p /mnt-config
  lxc exec v1 -- mount -t 9p config /mnt-config
  lxc exec v1 -- test -s /mnt-config/agent.crt
  lxc exec v1 -- umount /mnt-config

  # Cleanup
  lxc delete -f v1
}

test_basic_version() {
  for bin in lxc lxd lxd-agent lxd-benchmark lxd-convert lxd-user fuidshift; do
    "${bin}" --version
    "${bin}" --help
  done

  # lxd subcommands
  for sub in activateifneeded callhook import init manpage migratedump netcat recover shutdown sql version waitready cluster; do
      lxd "${sub}" --help
  done

  # lxd fork subcommands, except for: forkcoresched forkexec forkproxy forksyscall forkuevent
  for sub in forkconsole forkdns forkfile forklimits forkmigrate forksyscallgo forkmount forknet forkstart forkzfs; do
      lxd "${sub}" --help
  done
}

test_server_info() {
  # Ensure server always reports support for containers.
  lxc query /1.0 | jq --exit-status '.environment.instance_types | contains(["container"])'

  # Ensure server reports support for VMs if it should test them.
  if [ "${LXD_VM_TESTS}" = "1" ]; then
    lxc query /1.0 | jq --exit-status '.environment.instance_types | contains(["virtual-machine"])'
  fi

  # Ensure the version number has the format (X.Y.Z for LTSes and X.Y otherwise)
  if lxc query /1.0 | jq --exit-status '.environment.server_lts == true'; then
    lxc query /1.0 | jq --exit-status --raw-output '.environment.server_version' | grep -xE '[0-9]+\.[0-9]+\.[0-9]+'
  else
    lxc query /1.0 | jq --exit-status --raw-output '.environment.server_version' | grep -xE '[0-9]+\.[0-9]+'
  fi
}

test_duplicate_detection() {
  ensure_import_testimage
  test_image_fingerprint="$(lxc query /1.0/images/aliases/testimage | jq --exit-status --raw-output '.target')"

  lxc auth group create foo
  [ "$(! "${_LXC}" auth group create foo 2>&1 1>/dev/null)" = 'Error: Authorization group already exists' ]
  lxc auth group create bar
  [ "$(! "${_LXC}" auth group rename bar foo 2>&1 1>/dev/null)" = 'Error: Authorization group already exists' ]
  lxc auth group delete foo
  lxc auth group delete bar

  lxc auth identity-provider-group create foo
  [ "$(! "${_LXC}" auth identity-provider-group create foo 2>&1 1>/dev/null)" = 'Error: Identity provider group "foo" already exists' ]
  lxc auth identity-provider-group create bar
  [ "$(! "${_LXC}" auth identity-provider-group rename bar foo 2>&1 1>/dev/null)" = 'Error: Identity provider group "foo" already exists' ]
  lxc auth identity-provider-group delete foo
  lxc auth identity-provider-group delete bar

  # Do not use tls/foo as it may clash with an existing cert injected by ensure_has_localhost_remote
  lxc auth identity create tls/bar
  [ "$(! "${_LXC}" auth identity create tls/bar 2>&1 1>/dev/null)" = 'Error: An identity with name "bar" already exists' ]
  lxc auth identity delete tls/bar

  lxc project create foo
  [ "$(! "${_LXC}" project create foo 2>&1 1>/dev/null)" = 'Error: Project "foo" already exists' ]
  lxc project create bar
  [ "$(! "${_LXC}" project rename bar foo 2>&1 1>/dev/null)" = 'Error: A project named "foo" already exists' ]
  lxc project delete foo
  lxc project delete bar

  [ "$(! "${_LXC}" image alias create testimage "${test_image_fingerprint}" 2>&1 1>/dev/null)" = 'Error: Alias "testimage" already exists' ]

  lxc init foo --empty
  [ "$(! "${_LXC}" init foo --empty 2>&1 1>/dev/null)" = 'Error: Instance "foo" already exists' ]
  lxc init bar --empty
  [ "$(! "${_LXC}" rename bar foo 2>&1 1>/dev/null)" = 'Error: Name "foo" already in use' ]
  lxc delete bar

  lxc snapshot foo snap0
  [ "$(! "${_LXC}" snapshot foo snap0 2>&1 1>/dev/null)" = 'Error: Failed creating instance snapshot record "snap0": Snapshot "foo/snap0" already exists' ]
  lxc snapshot foo snap1
  [ "$(! "${_LXC}" rename foo/snap1 foo/snap0 2>&1 1>/dev/null)" = 'Error: Name "foo/snap0" already in use' ]
  lxc delete foo

  lxc network create foo
  [ "$(! "${_LXC}" network create foo 2>&1 1>/dev/null)" = 'Error: The network already exists' ]
  lxc network create bar ipv4.address=none ipv6.address=none
  [ "$(! "${_LXC}" network rename bar foo 2>&1 1>/dev/null)" = 'Error: Network "foo" already exists' ]
  lxc network delete bar

  lxc network acl create foo
  [ "$(! "${_LXC}" network acl create foo 2>&1 1>/dev/null)" = 'Error: The network ACL already exists' ]
  lxc network acl create bar
  [ "$(! "${_LXC}" network acl rename bar foo 2>&1 1>/dev/null)" = 'Error: An ACL by that name exists already' ]
  lxc network acl delete foo
  lxc network acl delete bar

  lxc network zone create foo
  [ "$(! "${_LXC}" network zone create foo 2>&1 1>/dev/null)" = 'Error: The network zone already exists' ]
  lxc network zone delete foo

  lxc network forward create foo 10.1.1.1
  [ "$(! "${_LXC}" network forward create foo 10.1.1.1 2>&1 1>/dev/null)" = 'Error: Failed creating forward: A forward for that listen address already exists' ]
  lxc network forward delete foo 10.1.1.1

  lxc network forward create foo 2001:db8::1
  [ "$(! "${_LXC}" network forward create foo 2001:db8::1 2>&1 1>/dev/null)" = 'Error: Failed creating forward: A forward for that listen address already exists' ]
  lxc network forward delete foo 2001:db8::1

  lxc network delete foo

  if ovn_enabled; then
    setup_ovn
    uplink_network="uplink$$"
    ip link add dummy0 type dummy
    lxc network create "${uplink_network}" --type=physical parent=dummy0
    lxc network set "${uplink_network}" ipv4.ovn.ranges=192.0.2.100-192.0.2.254
    lxc network set "${uplink_network}" ipv6.ovn.ranges=2001:db8:1:2::100-2001:db8:1:2::254
    lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/24
    lxc network set "${uplink_network}" ipv6.routes=2001:db8:1:2::/64
    lxc network create foo-ovn --type ovn network="${uplink_network}"

    lxc network load-balancer create foo-ovn 192.0.2.10
    [ "$(! "${_LXC}" network load-balancer create foo-ovn 192.0.2.10 2>&1 1>/dev/null)" = 'Error: Failed creating load balancer: Listen address "192.0.2.10" overlaps with another network or NIC' ]
    lxc network load-balancer delete foo-ovn 192.0.2.10

    lxc network create foo-ovn2 --type ovn network="${uplink_network}"
    lxc network peer create foo-ovn foo foo-ovn2
    [ "$(! "${_LXC}" network peer create foo-ovn foo foo-ovn2 2>&1 1>/dev/null)" = 'Error: Failed creating peer: A peer for that name already exists' ]
    lxc network peer delete foo-ovn foo

    lxc network delete foo-ovn
    lxc network delete foo-ovn2
    lxc network delete "${uplink_network}"
    ip link delete dummy0
    unset_ovn_configuration
  fi

  lxc profile create foo
  [ "$(! "${_LXC}" profile create foo 2>&1 1>/dev/null)" = 'Error: Error inserting "foo" into database: The profile already exists' ]
  lxc profile create bar
  [ "$(! "${_LXC}" profile rename bar foo 2>&1 1>/dev/null)" = 'Error: Name "foo" already in use' ]
  lxc profile delete foo
  lxc profile delete bar

  lxc storage create foo dir
  [ "$(! "${_LXC}" storage create foo dir 2>&1 1>/dev/null)" = 'Error: Storage pool "foo" already exists' ]

  lxc storage volume create foo foo
  [ "$(! "${_LXC}" storage volume create foo foo 2>&1 1>/dev/null)" = 'Error: Volume by that name already exists' ]
  lxc storage volume create foo bar
  [ "$(! "${_LXC}" storage volume rename foo bar foo 2>&1 1>/dev/null)" = 'Error: Volume by that name already exists' ]
  lxc storage volume delete foo bar

  lxc storage volume snapshot foo foo snap0
  [ "$(! "${_LXC}" storage volume snapshot foo foo snap0 2>&1 1>/dev/null)" = 'Error: Snapshot "snap0" already in use' ]
  lxc storage volume snapshot foo foo snap1
  [ "$(! "${_LXC}" storage volume rename foo foo/snap1 foo/snap0 2>&1 1>/dev/null)" = 'Error: Storage volume snapshot "snap0" already exists for volume "foo"' ]
  lxc storage volume delete foo foo
  lxc storage delete foo
}
