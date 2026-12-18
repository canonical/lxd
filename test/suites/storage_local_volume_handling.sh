test_storage_local_volume_handling() {
  local LXD_STORAGE_DIR lxd_backend out
  lxd_backend=$(storage_backend "$LXD_DIR")
  LXD_STORAGE_DIR=$(mktemp -d -p "${TEST_DIR}" XXXXXXXXX)
  spawn_lxd "${LXD_STORAGE_DIR}" false

  (
    set -e
    # shellcheck disable=2030
    LXD_DIR="${LXD_STORAGE_DIR}"
    pool_base="lxdtest-$(basename "${LXD_DIR}")"

    if storage_backend_available "btrfs"; then
      lxc storage create "${pool_base}-btrfs" btrfs size=1GiB
    fi

    if storage_backend_available "ceph"; then
      lxc storage create "${pool_base}-ceph" ceph volume.size="${DEFAULT_VOLUME_SIZE}" ceph.osd.pg_num=8
      if [ -n "${LXD_CEPH_CEPHFS:-}" ]; then
        lxc storage create "${pool_base}-cephfs" cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")-cephfs"
      fi
    fi

    lxc storage create "${pool_base}-dir" dir

    if storage_backend_available "lvm"; then
      lxc storage create "${pool_base}-lvm" lvm volume.size="${DEFAULT_VOLUME_SIZE}"
    fi

    if storage_backend_available "zfs"; then
      lxc storage create "${pool_base}-zfs" zfs size=1GiB
    fi

    if storage_backend_available "pure"; then
      configure_pure_pool "${pool_base}-pure"
    fi

    # Test all combinations of our storage drivers

    driver="${lxd_backend}"
    pool="${pool_base}-${driver}"
    project="${pool_base}-project"
    pool_opts=

    if [ "$driver" = "btrfs" ] || [ "$driver" = "zfs" ]; then
      pool_opts="size=1GiB"
    fi

    if [ "$driver" = "ceph" ]; then
      pool_opts="volume.size=${DEFAULT_VOLUME_SIZE} ceph.osd.pg_num=16"
    fi

    if [ "$driver" = "lvm" ] || [ "$driver" = "pure" ]; then
      pool_opts="volume.size=${DEFAULT_VOLUME_SIZE}"
    fi

    if [ "$driver" = "pure" ]; then
      configure_pure_pool "${pool}1" "${pool_opts}"
    elif [ -n "${pool_opts}" ]; then
      # shellcheck disable=SC2086,SC2248
      lxc storage create "${pool}1" "${driver}" ${pool_opts}
    else
      lxc storage create "${pool}1" "${driver}"
    fi

    lxc storage volume create "${pool}" vol1
    lxc storage volume set "${pool}" vol1 user.foo=snap0
    lxc storage volume set "${pool}" vol1 snapshots.expiry=1H

    lxc storage volume create "${pool}" blockVol --type=block size="${DEFAULT_VOLUME_SIZE}"
    truncate -s 8MiB foo.iso
    lxc storage volume import "${pool}" ./foo.iso isoVol

    # security.shared is only allowed for block volumes
    ! lxc storage volume set "${pool}" vol1 security.shared true || false
    ! lxc storage volume set "${pool}" isoVol security.shared true || false
    lxc storage volume set "${pool}" blockVol security.shared true

    sub_test "Verify block volumes with snapshots are copied between pools"
    lxc storage volume snapshot "${pool}" blockVol
    lxc storage volume copy "${pool}/blockVol" "${pool}1/blockVol"
    lxc storage volume show "${pool}1" blockVol | grep -xF 'content_type: block'
    lxc storage volume show "${pool}1" blockVol/snap0
    lxc storage volume delete "${pool}1" blockVol

    sub_test "Verify ISO volume snapshots are refused when migrating between pools"
    # ISO volumes do not support snapshots, so add a snapshot record behind the API's back.
    lxd sql global "INSERT INTO storage_volumes_snapshots (id, storage_volume_id, name, description) SELECT (SELECT MAX(id) + 1 FROM storage_volumes_all), id, 'snap0', '' FROM storage_volumes WHERE name = 'isoVol' AND storage_pool_id = (SELECT id FROM storage_pools WHERE name = '${pool}')" | grep -xF "Rows affected: 1"
    if out="$(lxc storage volume copy "${pool}/isoVol" "${pool}1/isoVol" 2>&1)"; then
      echo "ERROR: ISO volume snapshots were accepted by the migration target"
      exit 1
    fi

    echo "${out}" | grep -F 'Volume of content type "iso" does not support snapshots'
    ! lxc storage volume show "${pool}1" isoVol || false
    lxc storage volume copy --volume-only "${pool}/isoVol" "${pool}1/isoVol"
    lxc storage volume show "${pool}1" isoVol | grep -xF 'content_type: iso'
    lxc storage volume delete "${pool}1" isoVol
    lxd sql global "DELETE FROM storage_volumes_snapshots WHERE name = 'snap0' AND storage_volume_id = (SELECT id FROM storage_volumes WHERE name = 'isoVol' AND storage_pool_id = (SELECT id FROM storage_pools WHERE name = '${pool}'))" | grep -xF "Rows affected: 1"

    lxc storage volume delete "${pool}" blockVol
    lxc storage volume delete "${pool}" isoVol

    # This will create the snapshot vol1/snap0
    lxc storage volume snapshot "${pool}" vol1

    # This will create the snapshot vol1/snap1
    lxc storage volume set "${pool}" vol1 user.foo=snap1
    lxc storage volume snapshot "${pool}" vol1
    lxc storage volume set "${pool}" vol1 user.foo=postsnap1

    # Copy volume with snapshots in same pool
    lxc storage volume copy "${pool}/vol1" "${pool}/vol1copy"

    # Ensure the target snapshots are there
    lxc storage volume show "${pool}" vol1copy/snap0
    lxc storage volume show "${pool}" vol1copy/snap1

    # Check snapshot volume config was copied
    [ "$(lxc storage volume get "${pool}" vol1copy user.foo)" = "postsnap1" ]
    [ "$(lxc storage volume get "${pool}" vol1copy/snap0 user.foo)" = "snap0" ]
    [ "$(lxc storage volume get "${pool}" vol1copy/snap1 user.foo)" = "snap1" ]

    # Check the volume and snapshot UUIDs are different
    [ "$(lxc storage volume get "${pool}" vol1 volatile.uuid)" != "$(lxc storage volume get "${pool}" vol1copy volatile.uuid)" ]
    [ "$(lxc storage volume get "${pool}" vol1/snap0 volatile.uuid)" != "$(lxc storage volume get "${pool}" vol1copy/snap0 volatile.uuid)" ]
    [ "$(lxc storage volume get "${pool}" vol1/snap1 volatile.uuid)" != "$(lxc storage volume get "${pool}" vol1copy/snap1 volatile.uuid)" ]
    lxc storage volume delete "${pool}" vol1copy

    # Copy volume with snapshots in different pool
    lxc storage volume copy "${pool}/vol1" "${pool}1/vol1"

    # Ensure the target snapshots are there
    lxc storage volume show "${pool}1" vol1/snap0
    lxc storage volume show "${pool}1" vol1/snap1

    # Check snapshot volume config was copied
    [ "$(lxc storage volume get "${pool}1" vol1 user.foo)" = "postsnap1" ]
    [ "$(lxc storage volume get "${pool}1" vol1/snap0 user.foo)" = "snap0" ]
    [ "$(lxc storage volume get "${pool}1" vol1/snap1 user.foo)" = "snap1" ]

    # Copy volume only
    lxc storage volume copy --volume-only "${pool}/vol1" "${pool}1/vol2"

    # Ensure the target snapshots are not there
    ! lxc storage volume show "${pool}1" vol2/snap0 || false
    ! lxc storage volume show "${pool}1" vol2/snap1 || false

    # Check snapshot volume config was copied
    [ "$(lxc storage volume get "${pool}1" vol2 user.foo)" = "postsnap1" ]

    # Copy snapshot to volume
    lxc storage volume copy "${pool}/vol1/snap0" "${pool}1/vol3"

    # Check snapshot volume config was copied from snapshot
    lxc storage volume show "${pool}1" vol3
    [ "$(lxc storage volume get "${pool}1" vol3 user.foo)" = "snap0" ]

    # Rename custom volume using `lxc storage volume move`
    lxc storage volume move "${pool}1/vol1" "${pool}1/vol4"
    lxc storage volume move "${pool}1/vol4" "${pool}1/vol1"

    # Move volume between projects
    lxc project create "${project}"
    lxc storage volume move "${pool}1/vol1" "${pool}1/vol1" --project default --target-project "${project}"
    lxc storage volume show "${pool}1" vol1 --project "${project}"
    lxc storage volume move "${pool}1/vol1" "${pool}1/vol1" --project "${project}" --target-project default
    lxc storage volume show "${pool}1" vol1 --project default

    # Create empty ISO volumes is not allowed
    ! lxc storage volume create "${pool}" isoVol --type=iso || false

    # Create new pools
    lxc storage create pool_1 dir
    lxc storage create pool_2 dir

    # Create volumes with same name on another pool
    lxc storage volume create pool_1 vol1
    lxc storage volume create pool_2 vol1
    lxc storage volume create pool_1 vol2
    lxc storage volume create pool_2 vol2

    # List volumes from all pools
    lxc storage volume list --format csv --columns pn | grep -xF "pool_1,vol1"
    lxc storage volume list --format csv --columns pn | grep -xF "pool_2,vol1"
    lxc storage volume list --format csv --columns pn | grep -xF "pool_1,vol2"
    lxc storage volume list --format csv --columns pn | grep -xF "pool_2,vol2"

    lxc storage volume delete pool_1 vol1
    lxc storage volume delete pool_1 vol2
    lxc storage delete pool_1
    lxc storage volume delete pool_2 vol1
    lxc storage volume delete pool_2 vol2
    lxc storage delete pool_2
    lxc project delete "${project}"
    lxc storage volume delete "${pool}1" vol1
    lxc storage volume delete "${pool}1" vol2
    lxc storage volume delete "${pool}1" vol3
    lxc storage volume move "${pool}/vol1" "${pool}1/vol1"
    ! lxc storage volume show "${pool}" vol1 || false
    lxc storage volume show "${pool}1" vol1
    lxc storage volume delete "${pool}1" vol1
    lxc storage delete "${pool}1"

    for source_driver in "btrfs" "ceph" "cephfs" "dir" "lvm" "zfs" "pure"; do
      for target_driver in "btrfs" "ceph" "cephfs" "dir" "lvm" "zfs" "pure"; do
        # shellcheck disable=SC2235
        if [ "$source_driver" != "$target_driver" ] \
            && ([ "$lxd_backend" = "$source_driver" ] || ([ "$lxd_backend" = "ceph" ] && [ "$source_driver" = "cephfs" ] && [ -n "${LXD_CEPH_CEPHFS:-}" ])) \
            && storage_backend_available "$source_driver" && storage_backend_available "$target_driver"; then
          source_pool="${pool_base}-${source_driver}"
          target_pool="${pool_base}-${target_driver}"

          # source_driver -> target_driver
          lxc storage volume create "${source_pool}" vol1
          # This will create the snapshot vol1/snap0
          lxc storage volume snapshot "${source_pool}" vol1
          # Copy volume with snapshots
          lxc storage volume copy "${source_pool}/vol1" "${target_pool}/vol1"
          # Ensure the target snapshot is there
          lxc storage volume show "${target_pool}" vol1/snap0
          # Copy volume only
          lxc storage volume copy --volume-only "${source_pool}/vol1" "${target_pool}/vol2"
          # Copy snapshot to volume
          lxc storage volume copy "${source_pool}/vol1/snap0" "${target_pool}/vol3"
          lxc storage volume delete "${target_pool}" vol1
          lxc storage volume delete "${target_pool}" vol2
          lxc storage volume delete "${target_pool}" vol3
          lxc storage volume move "${source_pool}/vol1" "${target_pool}/vol1"
          ! lxc storage volume show "${source_pool}" vol1 || false
          lxc storage volume show "${target_pool}" vol1
          lxc storage volume delete "${target_pool}" vol1

          # target_driver -> source_driver
          lxc storage volume create "${target_pool}" vol1
          lxc storage volume copy "${target_pool}/vol1" "${source_pool}/vol1"
          lxc storage volume delete "${source_pool}" vol1

          lxc storage volume move "${target_pool}/vol1" "${source_pool}/vol1"
          ! lxc storage volume show "${target_pool}" vol1 || false
          lxc storage volume show "${source_pool}" vol1
          lxc storage volume delete "${source_pool}" vol1

          if [ "${source_driver}" = "cephfs" ] || [ "${target_driver}" = "cephfs" ]; then
            continue
          fi

          # create custom block volume without snapshots
          lxc storage volume create "${source_pool}" vol1 --type=block size=4194304
          lxc storage volume copy "${source_pool}/vol1" "${target_pool}/vol1"
          lxc storage volume show "${target_pool}" vol1 | grep -xF 'content_type: block'

          # create custom block volume with a snapshot
          lxc storage volume create "${source_pool}" vol2 --type=block size=4194304
          lxc storage volume snapshot "${source_pool}" vol2
          lxc storage volume show "${source_pool}" vol2/snap0 | grep -xF 'content_type: block'

          # restore snapshot
          lxc storage volume restore "${source_pool}" vol2 snap0
          lxc storage volume show "${source_pool}" vol2 | grep -xF 'content_type: block'

          # copy with snapshots
          lxc storage volume copy "${source_pool}/vol2" "${target_pool}/vol2"
          lxc storage volume show "${target_pool}" vol2 | grep -xF 'content_type: block'
          lxc storage volume show "${target_pool}" vol2/snap0 | grep -xF 'content_type: block'

          # copy without snapshots
          lxc storage volume copy "${source_pool}/vol2" "${target_pool}/vol3" --volume-only
          lxc storage volume show "${target_pool}" vol3 | grep -xF 'content_type: block'
          ! lxc storage volume show "${target_pool}" vol3/snap0 || false

          # move images
          lxc storage volume move "${source_pool}/vol2" "${target_pool}/vol4"
          ! lxc storage volume show "${source_pool}" vol2 || false
          lxc storage volume show "${target_pool}" vol4 | grep -xF 'content_type: block'
          lxc storage volume show "${target_pool}" vol4/snap0 | grep -xF 'content_type: block'

          # check refreshing volumes

          # create storage volume with user config differing over snapshots
          lxc storage volume create "${source_pool}" vol5 --type=block size=4194304
          lxc storage volume set "${source_pool}" vol5 user.foo=snap0vol5
          lxc storage volume snapshot "${source_pool}" vol5
          lxc storage volume set "${source_pool}" vol5 user.foo=snap1vol5
          lxc storage volume snapshot "${source_pool}" vol5
          lxc storage volume set "${source_pool}" vol5 user.foo=snapremovevol5
          lxc storage volume snapshot "${source_pool}" vol5 snapremove
          lxc storage volume set "${source_pool}" vol5 user.foo=postsnap1vol5

          # create storage volume with user config differing over snapshots and additional snapshot than vol5
          lxc storage volume create "${source_pool}" vol6 --type=block size=4194304
          lxc storage volume set "${source_pool}" vol6 user.foo=snap0vol6
          lxc storage volume snapshot "${source_pool}" vol6
          lxc storage volume set "${source_pool}" vol6 user.foo=snap1vol6
          lxc storage volume snapshot "${source_pool}" vol6
          lxc storage volume set "${source_pool}" vol6 user.foo=snap2vol6
          lxc storage volume snapshot "${source_pool}" vol6
          lxc storage volume set "${source_pool}" vol6 user.foo=postsnap1vol6

          # copy to new volume destination with refresh flag
          lxc storage volume copy --refresh "${source_pool}/vol5" "${target_pool}/vol5"

          # check snapshot volumes (including config) were copied
          [ "$(lxc storage volume get "${target_pool}" vol5 user.foo)" = "postsnap1vol5" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snap0 user.foo)" = "snap0vol5" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snap1 user.foo)" = "snap1vol5" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snapremove user.foo)" = "snapremovevol5" ]

          # incremental copy to existing volume destination with refresh flag
          lxc storage volume copy --refresh "${source_pool}/vol6" "${target_pool}/vol5"

          # check snapshot volumes (including config) was overridden from new source and that missing snapshot is
          # present and that the missing snapshot has been removed.
          # Note: Due to a known issue we are currently only diffing the snapshots by name and creation date, so infact existing
          # snapshots of the same name and date won't be overwritten even if their config or contents is different.
          [ "$(lxc storage volume get "${target_pool}" vol5 user.foo)" = "postsnap1vol5" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snap0 user.foo)" = "snap0vol6" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snap1 user.foo)" = "snap1vol6" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snap2 user.foo)" = "snap2vol6" ]
          ! lxc storage volume get "${target_pool}" vol5/snapremove user.foo || false

          # check that another refresh doesn't change the volume's and snapshot's UUID
          old_uuid="$(lxc storage volume get "${target_pool}" vol5 volatile.uuid)"
          old_snap0_uuid="$(lxc storage volume get "${target_pool}" vol5/snap0 volatile.uuid)"
          lxc storage volume copy --refresh "${source_pool}/vol6" "${target_pool}/vol5"
          [ "$(lxc storage volume get "${target_pool}" vol5 volatile.uuid)" = "${old_uuid}" ]
          [ "$(lxc storage volume get "${target_pool}" vol5/snap0 volatile.uuid)" = "${old_snap0_uuid}" ]

          # check refreshing a filesystem volume from a block volume is rejected
          lxc storage volume create "${source_pool}" volfs
          if out="$(lxc storage volume copy --refresh "${source_pool}/vol6" "${source_pool}/volfs" 2>&1)"; then
            echo "ERROR: refresh of a filesystem volume from a block volume was accepted"
            exit 1
          fi

          echo "${out}" | grep -F 'Custom volume "volfs" has content type "filesystem" on the target but "block" on the source'
          lxc storage volume delete "${source_pool}" volfs

          # copy ISO custom volumes
          lxc storage volume import "${source_pool}" ./foo.iso iso1
          lxc storage volume copy "${source_pool}/iso1" "${target_pool}/iso1"
          lxc storage volume show "${target_pool}" iso1 | grep -xF 'content_type: iso'
          lxc storage volume move "${source_pool}/iso1" "${target_pool}/iso2"
          lxc storage volume show "${target_pool}" iso2 | grep -xF 'content_type: iso'
          ! lxc storage volume show "${source_pool}" iso1 || false

          # clean up
          lxc storage volume delete "${source_pool}" vol1
          lxc storage volume delete "${target_pool}" vol1
          lxc storage volume delete "${target_pool}" vol2
          lxc storage volume delete "${target_pool}" vol3
          lxc storage volume delete "${target_pool}" vol4
          lxc storage volume delete "${source_pool}" vol5
          lxc storage volume delete "${target_pool}" vol5
          lxc storage volume delete "${source_pool}" vol6
          lxc storage volume delete "${target_pool}" iso1
          lxc storage volume delete "${target_pool}" iso2
        fi
      done
    done

    rm -f foo.iso
  )

  # shellcheck disable=SC2031,2269
  LXD_DIR="${LXD_DIR}"
  kill_lxd "${LXD_STORAGE_DIR}"
}
