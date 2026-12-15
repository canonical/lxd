package linux

/*
#include <linux/btrfs.h>
*/
import "C"

// IoctlBtrfsSnapCreateV2 is used to create a snapshot of a subvolume.
const IoctlBtrfsSnapCreateV2 = C.BTRFS_IOC_SNAP_CREATE_V2

// IoctlBtrfsSnapDestroy is used to delete a subvolume.
const IoctlBtrfsSnapDestroy = C.BTRFS_IOC_SNAP_DESTROY

// IoctlBtrfsSubvolGetflags is used to get the flags of a subvolume.
const IoctlBtrfsSubvolGetflags = C.BTRFS_IOC_SUBVOL_GETFLAGS

// IoctlBtrfsSubvolSetflags is used to set the flags of a subvolume.
const IoctlBtrfsSubvolSetflags = C.BTRFS_IOC_SUBVOL_SETFLAGS

// BtrfsSubvolRdonly is the subvolume flag marking a subvolume read-only.
const BtrfsSubvolRdonly = C.BTRFS_SUBVOL_RDONLY
