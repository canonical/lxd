//go:build linux && cgo
// +build linux,cgo

package drivers

/*
#include <linux/btrfs.h>
*/
import "C"

// ioctlBtrfsSetReceivedSubvol is used to set information about a received subvolume.
const ioctlBtrfsSetReceivedSubvol = C.BTRFS_IOC_SET_RECEIVED_SUBVOL

// ioctlBtrfsSnapCreateV2 is used to create a snapshot of a subvolume.
const ioctlBtrfsSnapCreateV2 = C.BTRFS_IOC_SNAP_CREATE_V2

// ioctlBtrfsSnapDestroy is used to delete a subvolume.
const ioctlBtrfsSnapDestroy = C.BTRFS_IOC_SNAP_DESTROY

// ioctlBtrfsSubvolGetflags is used to get the flags of a subvolume.
const ioctlBtrfsSubvolGetflags = C.BTRFS_IOC_SUBVOL_GETFLAGS

// ioctlBtrfsSubvolSetflags is used to set the flags of a subvolume.
const ioctlBtrfsSubvolSetflags = C.BTRFS_IOC_SUBVOL_SETFLAGS

// btrfsSubvolRdonly is the subvolume flag marking a subvolume read-only.
const btrfsSubvolRdonly = C.BTRFS_SUBVOL_RDONLY
