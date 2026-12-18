test_storage_driver_cephfs() {
  # shellcheck disable=2039,3043
  local lxd_backend target out quota rc=0

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "$lxd_backend" != "ceph" ] || [ -z "${LXD_CEPH_CEPHFS:-}" ]; then
    return
  fi

  sub_test "Restore a deleted file and its xattrs after a failed CephFS refresh"
  lxc storage create cephfs cephfs source="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")"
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

  # Second create (confirm got cleaned up properly)
  lxc storage create cephfs cephfs source="${LXD_CEPH_CEPHFS}/$(basename "${LXD_DIR}")"
  lxc storage info cephfs

  # Creation, rename and deletion
  lxc storage volume create cephfs vol1
  lxc storage volume set cephfs vol1 size 100MiB
  lxc storage volume rename cephfs vol1 vol2
  lxc storage volume copy cephfs/vol2 cephfs/vol1
  lxc storage volume delete cephfs vol1
  lxc storage volume delete cephfs vol2

  # Snapshots
  lxc storage volume create cephfs vol1
  lxc storage volume snapshot cephfs vol1
  lxc storage volume snapshot cephfs vol1
  lxc storage volume snapshot cephfs vol1 blah1
  lxc storage volume rename cephfs vol1/blah1 vol1/blah2
  lxc storage volume snapshot cephfs vol1 blah1
  lxc storage volume delete cephfs vol1/snap0
  lxc storage volume delete cephfs vol1/snap1
  lxc storage volume restore cephfs vol1 blah1
  lxc storage volume copy cephfs/vol1 cephfs/vol2 --volume-only
  lxc storage volume copy cephfs/vol1 cephfs/vol3 --volume-only
  lxc storage volume delete cephfs vol1
  lxc storage volume delete cephfs vol2
  lxc storage volume delete cephfs vol3

  # Cleanup
  lxc storage delete cephfs
}
