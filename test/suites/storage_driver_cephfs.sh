test_storage_driver_cephfs() {
  local lxd_backend target out quota rc=0

  lxd_backend=$(storage_backend "${LXD_DIR}")
  if [ "${lxd_backend}" != "ceph" ]; then
    export TEST_UNMET_REQUIREMENT="ceph specific test, not for ${lxd_backend}"
    return
  fi

  if [ -z "${LXD_CEPH_CEPHFS:-}" ]; then
    export TEST_UNMET_REQUIREMENT="required 'LXD_CEPH_CEPHFS' not set"
    return
  fi

  sub_test "Restore a deleted file and its xattrs after a failed CephFS refresh"
  lxc storage create cephfs cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")"
  lxc storage create refresh-source dir
  lxc storage volume create refresh-source source
  lxc storage volume snapshot refresh-source source incoming
  lxc storage volume create cephfs target size=100MiB

  target="${LXD_DIR}/storage-pools/cephfs/custom/default_target"
  echo before > "${target}/marker"
  setfattr -n user.marker -v original "${target}/marker"
  sync "${target}/marker"
  quota="$(getfattr --only-values --absolute-names -n ceph.quota.max_bytes "${target}")"
  [ "${quota}" -gt 0 ]

  # Reserve the incoming snapshot name directly in CephFS. The empty source snapshot
  # deletes the marker before LXD tries to create the snapshot and hits the collision.
  mkdir "${target}/.snap/incoming"
  if ! echo before | cmp - "${target}/.snap/incoming/marker"; then
    rmdir "${target}/.snap/incoming"
    return 1
  fi
  out=$(lxc storage volume copy refresh-source/source cephfs/target --refresh 2>&1) || rc=$?
  rmdir "${target}/.snap/incoming"

  [ "${rc}" -ne 0 ]
  echo "${out}" | grep -F '.snap/incoming: file exists'
  echo before | cmp - "${target}/marker"
  [ "$(getfattr --only-values --absolute-names -n user.marker "${target}/marker")" = original ]
  [ "$(getfattr --only-values --absolute-names -n ceph.quota.max_bytes "${target}")" = "${quota}" ]

  lxc storage volume delete cephfs target
  lxc storage volume delete refresh-source source
  lxc storage delete refresh-source
  lxc storage delete cephfs

  # Test invalid key combinations for auto-creation of cephfs entities.
  ! lxc storage create cephfs cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")" cephfs.osd_pg_num=32 || false
  ! lxc storage create cephfs cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")" cephfs.meta_pool=xyz || false
  ! lxc storage create cephfs cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")" cephfs.data_pool=xyz || false
  ! lxc storage create cephfs cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")" cephfs.create_missing=true cephfs.data_pool=xyz_data cephfs.meta_pool=xyz_meta || false
  ! lxc storage create cephfs cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")" volume.security.shared=true || false

  # Test cephfs storage volumes.
  for fs in "cephfs" "cephfs2" ; do
    if [ "${fs}" = "cephfs" ]; then
      # Create one cephfs with pre-existing OSDs.
      lxc storage create "${fs}" cephfs cephfs.path="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")"
    else
      # Create one cephfs by creating the OSDs and the cephfs itself.
      lxc storage create "${fs}" cephfs cephfs.path=cephfs2 cephfs.create_missing=true cephfs.data_pool=xyz_data cephfs.meta_pool=xyz_meta
    fi

    # Confirm got cleaned up properly
    lxc storage info "${fs}"

    # Creation, rename and deletion
    lxc storage volume create "${fs}" vol1
    lxc storage volume set "${fs}" vol1 size 100MiB
    lxc storage volume rename "${fs}" vol1 vol2
    lxc storage volume copy "${fs}"/vol2 "${fs}"/vol1
    lxc storage volume delete "${fs}" vol1
    lxc storage volume delete "${fs}" vol2

    # Snapshots
    lxc storage volume create "${fs}" vol1
    lxc storage volume snapshot "${fs}" vol1
    lxc storage volume snapshot "${fs}" vol1
    lxc storage volume snapshot "${fs}" vol1 blah1
    lxc storage volume rename "${fs}" vol1/blah1 vol1/blah2
    lxc storage volume snapshot "${fs}" vol1 blah1
    lxc storage volume delete "${fs}" vol1/snap0
    lxc storage volume delete "${fs}" vol1/snap1
    lxc storage volume restore "${fs}" vol1 blah1
    lxc storage volume copy "${fs}"/vol1 "${fs}"/vol2 --volume-only
    lxc storage volume copy "${fs}"/vol1 "${fs}"/vol3 --volume-only
    lxc storage volume delete "${fs}" vol1
    lxc storage volume delete "${fs}" vol2
    lxc storage volume delete "${fs}" vol3

    # Cleanup
    lxc storage delete "${fs}"

    # Remove the filesystem so we can create a new one.
    ceph fs fail "${fs}"
    ceph fs rm "${fs}" --yes-i-really-mean-it
  done

  # Recreate the fs for other tests.
  ceph fs new cephfs cephfs_meta cephfs_data --force
}
