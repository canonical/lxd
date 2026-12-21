package drivers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/locking"
	"github.com/canonical/lxd/lxd/refcount"
	"github.com/canonical/lxd/lxd/storage/block"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/units"
	"github.com/canonical/lxd/shared/version"
)

// lvmBlockVolSuffix suffix used for block content type volumes.
const lvmBlockVolSuffix = ".block"

// lvmISOVolSuffix suffix used for iso content type volumes.
const lvmISOVolSuffix = ".iso"

// lvmSnapshotSeparator separator character used between volume name and snapshot name in logical volume names.
const lvmSnapshotSeparator = "-"

// lvmEscapedHyphen used to escape hyphens in volume names to avoid conflicts with lvmSnapshotSeparator.
const lvmEscapedHyphen = "--"

// lvmThinpoolDefaultName is the default name for the thinpool volume.
const lvmThinpoolDefaultName = "LXDThinPool"

// usesThinpool indicates whether the config specifies to use a thin pool or not.
func (d *lvm) usesThinpool() bool {
	// Default is to use a thinpool.
	return shared.IsTrueOrEmpty(d.config["lvm.use_thinpool"])
}

// thinpoolName returns the thinpool volume to use.
func (d *lvm) thinpoolName() string {
	if d.config["lvm.thinpool_name"] != "" {
		return d.config["lvm.thinpool_name"]
	}

	return lvmThinpoolDefaultName
}

// openLoopFile opens a loop device and returns the device path.
func (d *lvm) openLoopFile(source string) (string, error) {
	if source == "" {
		return "", errors.New("No source property found for the storage pool")
	}

	if filepath.IsAbs(source) && !shared.IsBlockdevPath(source) {
		unlock, err := locking.Lock(context.TODO(), OperationLockName("openLoopFile", d.name, "", "", ""))
		if err != nil {
			return "", err
		}

		defer unlock()

		loopDeviceName, err := loopDeviceSetup(source)
		if err != nil {
			return "", err
		}

		return loopDeviceName, nil
	}

	return "", errors.New("Source is not loop file")
}

// isLVMNotFoundExitError checks whether the supplied error is an exit error from an LVM command
// meaning that the object was not found. Returns true if it is (exit status 5) false if not.
func (d *lvm) isLVMNotFoundExitError(err error) bool {
	exitStatus, _ := shared.ExitStatus(err)
	return exitStatus == 5
}

// physicalVolumeExists checks if an LVM Physical Volume exists.
func (d *lvm) physicalVolumeExists(pvName string) (bool, error) {
	_, err := shared.RunCommand(context.TODO(), "pvs", "--noheadings", "-o", "pv_name", pvName)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return false, nil
		}

		return false, fmt.Errorf("Error checking for LVM physical volume %q: %w", pvName, err)
	}

	return true, nil
}

// volumeGroupExists checks if an LVM Volume Group exists and returns any tags on that volume group.
func (d *lvm) volumeGroupExists(vgName string) (bool, []string, error) {
	output, err := shared.RunCommand(context.TODO(), "vgs", "--noheadings", "-o", "vg_tags", vgName)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return false, nil, nil
		}

		return false, nil, fmt.Errorf("Error checking for LVM volume group %q: %w", vgName, err)
	}

	output = strings.TrimSpace(output)
	tags := strings.Split(output, ",")

	return true, tags, nil
}

// volumeGroupExtentSize gets the volume group's physical extent size in bytes.
func (d *lvm) volumeGroupExtentSize(vgName string) (int64, error) {
	output, err := shared.RunCommand(context.TODO(), "vgs", "--noheadings", "--nosuffix", "--units", "b", "-o", "vg_extent_size", vgName)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return -1, api.StatusErrorf(http.StatusNotFound, "LVM volume group not found")
		}

		return -1, err
	}

	output = strings.TrimSpace(output)
	return strconv.ParseInt(output, 10, 64)
}

// countLogicalVolumes gets the count of volumes (both normal and thin) in a volume group.
func (d *lvm) countLogicalVolumes(vgName string) (int, error) {
	output, err := shared.RunCommand(context.TODO(), "vgs", "--noheadings", "-o", "lv_count", vgName)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return -1, api.StatusErrorf(http.StatusNotFound, "LVM volume group not found")
		}

		return -1, fmt.Errorf("Error counting logical volumes in LVM volume group %q: %w", vgName, err)
	}

	output = strings.TrimSpace(output)
	return strconv.Atoi(output)
}

// countThinVolumes gets the count of thin volumes in a thin pool.
func (d *lvm) countThinVolumes(vgName, poolName string) (int, error) {
	output, err := shared.RunCommand(context.TODO(), "lvs", "--noheadings", "-o", "thin_count", vgName+"/"+poolName)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return -1, api.StatusErrorf(http.StatusNotFound, "LVM volume group not found")
		}

		return -1, fmt.Errorf("Error counting thin volumes in LVM volume group %q: %w", vgName, err)
	}

	output = strings.TrimSpace(output)
	return strconv.Atoi(output)
}

// thinpoolExists checks whether the specified thinpool exists in a volume group.
func (d *lvm) thinpoolExists(vgName string, poolName string) (bool, error) {
	output, err := shared.RunCommand(context.TODO(), "lvs", "--noheadings", "-o", "lv_attr", vgName+"/"+poolName)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return false, nil
		}

		return false, fmt.Errorf("Error checking for LVM thin pool %q: %w", poolName, err)
	}

	// Found LV named poolname, check type:
	attrs := strings.TrimSpace(string(output[:]))
	if strings.HasPrefix(attrs, "t") {
		return true, nil
	}

	return false, fmt.Errorf("LVM volume named %q exists but is not a thin pool", poolName)
}

// logicalVolumeExists checks whether the specified logical volume exists.
func (d *lvm) logicalVolumeExists(volDevPath string) (bool, error) {
	_, err := shared.RunCommand(context.TODO(), "lvs", "--noheadings", "-o", "lv_name", volDevPath)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return false, nil
		}

		return false, fmt.Errorf("Error checking for LVM logical volume %q: %w", volDevPath, err)
	}

	return true, nil
}

// createDefaultThinPool creates the default thinpool in the pool's volume group.
// If thinpoolSizeBytes >0 will manually set the thinpool volume size. Otherwise it will use 100% of the free space
// in the volume group.
// If pool lvm.thinpool_metadata_size setting >0 will manually set metadata size for the thinpool, otherwise LVM
// will pick an appropriate size.
func (d *lvm) createDefaultThinPool(lvmVersion, thinPoolName string, thinpoolSizeBytes int64) error {
	lvmThinPool := d.config["lvm.vg_name"] + "/" + thinPoolName

	args := []string{
		"--yes",
		"--wipesignatures", "y",
		"--thinpool", lvmThinPool,
	}

	thinpoolMetadataSizeBytes, err := d.roundedSizeBytesString(d.config["lvm.thinpool_metadata_size"])
	if err != nil {
		return fmt.Errorf("Invalid lvm.thinpool_metadata_size: %w", err)
	}

	if thinpoolMetadataSizeBytes > 0 {
		args = append(args, "--poolmetadatasize", strconv.FormatInt(thinpoolMetadataSizeBytes, 10)+"b")
	}

	if thinpoolSizeBytes > 0 {
		args = append(args, "--size", strconv.FormatInt(thinpoolSizeBytes, 10)+"b")
	} else {
		args = append(args, "--extents", "100%FREE")
	}

	// Because the thin pool is created as an LVM volume, if the volume stripes option is set we need to apply
	// it to the thin pool volume, as it cannot be applied to the thin volumes themselves.
	if d.config["volume.lvm.stripes"] != "" {
		args = append(args, "--stripes", d.config["volume.lvm.stripes"])

		if d.config["volume.lvm.stripes.size"] != "" {
			stripSizeBytes, err := d.roundedSizeBytesString(d.config["volume.lvm.stripes.size"])
			if err != nil {
				return fmt.Errorf("Invalid volume stripe size %q: %w", d.config["volume.lvm.stripes.size"], err)
			}

			args = append(args, "--stripesize", strconv.FormatInt(stripSizeBytes, 10)+"b")
		}
	}

	// Create the thin pool volume.
	_, err = shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "lvcreate", args...)
	if err != nil {
		return fmt.Errorf("Error creating LVM thin pool named %q: %w", thinPoolName, err)
	}

	return nil
}

// lvmVersionIsAtLeast checks whether the installed version of LVM is at least the specific version.
func (d *lvm) lvmVersionIsAtLeast(sTypeVersion string, versionString string) (bool, error) {
	lvmVersionString, _, _ := strings.Cut(sTypeVersion, "/")

	lvmVersion, err := version.Parse(lvmVersionString)
	if err != nil {
		return false, err
	}

	inVersion, err := version.Parse(versionString)
	if err != nil {
		return false, err
	}

	if lvmVersion.Compare(inVersion) < 0 {
		return false, nil
	}

	return true, nil
}

// roundedSizeString rounds the size to the nearest multiple of 512 bytes as the LVM tools require this.
func (d *lvm) roundedSizeBytesString(size string) (int64, error) {
	sizeBytes, err := units.ParseByteSizeString(size)
	if err != nil {
		return 0, err
	}

	if sizeBytes <= 0 {
		return 0, nil
	}

	// LVM tools require sizes in multiples of 512 bytes.
	const minSizeBytes = 512
	if sizeBytes < minSizeBytes {
		sizeBytes = minSizeBytes
	}

	// Round the size to closest minSizeBytes bytes.
	sizeBytes = int64(sizeBytes/minSizeBytes) * minSizeBytes

	return sizeBytes, nil
}

// createLogicalVolume creates a logical volume.
func (d *lvm) createLogicalVolume(vgName, thinPoolName string, vol Volume, makeThinLv bool) error {
	var err error

	lvSizeBytes, err := d.roundedSizeBytesString(vol.ConfigSize())
	if err != nil {
		return err
	}

	lvFullName := d.lvmFullVolumeName(vol.volType, vol.contentType, vol.name)

	args := []string{
		"--name", lvFullName,
		"--yes",
		"--wipesignatures", "y",
	}

	if makeThinLv {
		targetVg := vgName + "/" + thinPoolName
		args = append(args,
			"--thin",
			"--virtualsize", strconv.FormatInt(lvSizeBytes, 10)+"b",
			targetVg,
		)
	} else {
		args = append(args,
			"--size", strconv.FormatInt(lvSizeBytes, 10)+"b",
			vgName,
		)

		// As we are creating a normal logical volume we can apply stripes settings if specified.
		stripes := vol.ExpandedConfig("lvm.stripes")
		if stripes != "" {
			args = append(args, "--stripes", stripes)

			stripeSize := vol.ExpandedConfig("lvm.stripes.size")
			if stripeSize != "" {
				stripSizeBytes, err := d.roundedSizeBytesString(stripeSize)
				if err != nil {
					return fmt.Errorf("Invalid volume stripe size %q: %w", stripeSize, err)
				}

				args = append(args, "--stripesize", strconv.FormatInt(stripSizeBytes, 10)+"b")
			}
		}
	}

	_, err = shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "lvcreate", args...)
	if err != nil {
		return fmt.Errorf("Error creating LVM logical volume %q: %w", lvFullName, err)
	}

	volDevPath := d.lvmDevPath(vgName, vol.volType, vol.contentType, vol.name)

	if vol.contentType == ContentTypeFS {
		_, err = makeFSType(volDevPath, vol.ConfigBlockFilesystem(), nil)
		if err != nil {
			return fmt.Errorf("Error making filesystem on LVM logical volume: %w", err)
		}
	} else if !d.usesThinpool() {
		// Make sure we get an empty LV.
		err := block.ClearBlock(volDevPath, 0)
		if err != nil {
			return fmt.Errorf("Error clearing LVM logical volume: %w", err)
		}
	}

	// Disable auto activation of volume.
	// Must be done after volume create so that zeroing and signature wiping can take place.
	_, err = shared.RunCommand(context.TODO(), "lvchange", "--setactivationskip", "y", volDevPath)
	if err != nil {
		return fmt.Errorf("Failed setting activation skip on LVM logical volume %q: %w", volDevPath, err)
	}

	d.logger.Debug("Logical volume created", logger.Ctx{"vg_name": vgName, "lv_name": lvFullName, "size": strconv.FormatInt(lvSizeBytes, 10) + "b", "fs": vol.ConfigBlockFilesystem()})
	return nil
}

// createLogicalVolumeSnapshot creates a snapshot of a logical volume.
func (d *lvm) createLogicalVolumeSnapshot(vgName string, srcVol Volume, snapVol Volume, readonly bool, makeThinLv bool) (string, error) {
	srcVolDevPath := d.lvmDevPath(vgName, srcVol.volType, srcVol.contentType, srcVol.name)

	snapLvName := d.lvmFullVolumeName(snapVol.volType, snapVol.contentType, snapVol.name)
	logCtx := logger.Ctx{"vg_name": vgName, "lv_name": snapLvName, "src_dev": srcVolDevPath, "thin": makeThinLv}
	args := []string{"-n", snapLvName, "-s", srcVolDevPath, "--setactivationskip", "y"}

	// If the source is not a thin volume the size needs to be specified.
	// Create snapshot at 100% the size of the origin to allow restoring it to the origin volume without
	// filling up the CoW snapshot volume and causing it to become invalid.
	if !makeThinLv {
		args = append(args, "-l", "100%ORIGIN")
	}

	if readonly {
		args = append(args, "-pr")
	} else {
		args = append(args, "-prw")
	}

	revert := revert.New()
	defer revert.Fail()

	_, err := shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "lvcreate", args...)
	if err != nil {
		return "", fmt.Errorf("Error creating LV snapshot named %q: %w", snapLvName, err)
	}

	d.logger.Debug("Logical volume snapshot created", logCtx)

	revert.Add(func() {
		_ = d.removeLogicalVolume(d.lvmDevPath(vgName, snapVol.volType, snapVol.contentType, snapVol.name))
	})

	targetVolDevPath := d.lvmDevPath(vgName, snapVol.volType, snapVol.contentType, snapVol.name)

	revert.Success()
	return targetVolDevPath, nil
}

// removeLogicalVolume removes a logical volume.
func (d *lvm) removeLogicalVolume(volDevPath string) error {
	_, err := shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "lvremove", "-f", volDevPath)
	if err != nil {
		return err
	}

	d.logger.Debug("Logical volume removed", logger.Ctx{"dev": volDevPath})

	return nil
}

// renameLogicalVolume renames a logical volume.
func (d *lvm) renameLogicalVolume(volDevPath string, newVolDevPath string) error {
	_, err := shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "lvrename", volDevPath, newVolDevPath)
	if err != nil {
		return err
	}

	d.logger.Debug("Logical volume renamed", logger.Ctx{"dev": volDevPath, "new_dev": newVolDevPath})

	return nil
}

// lvmFullVolumeName returns the logical volume's full name with volume type prefix. It also converts the supplied
// volName to a name suitable for use as a logical volume using volNameToLVName(). If an empty volType is passed
// then just the volName is returned. If an invalid volType is passed then an empty string is returned.
// If a content type of ContentTypeBlock is supplied then the volume name is suffixed with lvmBlockVolSuffix.
func (d *lvm) lvmFullVolumeName(volType VolumeType, contentType ContentType, volName string) string {
	if volType == "" {
		return volName
	}

	contentTypeSuffix := ""
	switch contentType {
	case ContentTypeBlock:
		contentTypeSuffix = lvmBlockVolSuffix
	case ContentTypeISO:
		contentTypeSuffix = lvmISOVolSuffix
	}

	// Escape the volume name to a name suitable for using as a logical volume.
	lvName := strings.ReplaceAll(strings.ReplaceAll(volName, "-", lvmEscapedHyphen), shared.SnapshotDelimiter, lvmSnapshotSeparator)

	return string(volType) + "_" + lvName + contentTypeSuffix
}

// rsyncRefreshSnapshotName fits the recovery snapshot in the device-mapper name limit.
func (d *lvm) rsyncRefreshSnapshotName(vol Volume, incomingSnapshots []string, id string) (string, error) {
	// lvmFullVolumeName includes the snapshot separator and the VM block suffix.
	// Device-mapper doubles hyphens in both the VG and LV and joins them with one hyphen.
	lv := d.lvmFullVolumeName(vol.volType, vol.contentType, GetSnapshotVolumeName(vol.name, ""))
	vg := d.config["lvm.vg_name"]
	dmName := strings.ReplaceAll(vg, "-", "--") + "-" + strings.ReplaceAll(lv, "-", "--")
	available := unix.DM_NAME_LEN - 1 - len(dmName)
	if !d.usesThinpool() {
		available -= len("-cow")

		// Restoring a classic snapshot of XFS or Btrfs mounts a temporary writable snapshot.
		if regenerateFilesystemUUIDNeeded(vol.ConfigBlockFilesystem()) {
			available -= len(tmpVolSuffix)
		}
	}

	// Thin restore renames the original LV with tmpVolSuffix. Its name has
	// no snapshot separator (two bytes in the device-mapper name).
	if available < 1 || (d.usesThinpool() && available+len("--") < len(tmpVolSuffix)) {
		return "", fmt.Errorf("No room for a recovery snapshot name for LVM volume %q in volume group %q", vol.name, vg)
	}

	// Keep the UUID intact whenever possible, without the hyphens LVM would escape.
	name := strings.ReplaceAll(id, "-", "")
	if len(name) <= available && !slices.Contains(incomingSnapshots, name) {
		return name, nil
	}

	// A shortened name can collide with an existing snapshot, including one
	// retained for recovery, or with a snapshot we are about to receive.
	existing, err := d.VolumeSnapshots(vol)
	if err != nil {
		return "", err
	}

	used := make(map[string]bool, len(existing)+len(incomingSnapshots))
	for _, snap := range existing {
		used[snap] = true
	}

	for _, snap := range incomingSnapshots {
		used[snap] = true
	}

	name = name[:min(available, len(name))]
	for i := 0; used[name]; i++ {
		name = strconv.FormatInt(int64(i), 36)
		if len(name) > available {
			return "", fmt.Errorf("No free recovery snapshot name for LVM volume %q in volume group %q", vol.name, vg)
		}
	}

	return name, nil
}

// lvmDevPath returns the path to the LVM volume device. Empty string is returned if invalid volType supplied.
func (d *lvm) lvmDevPath(vgName string, volType VolumeType, contentType ContentType, volName string) string {
	fullVolName := d.lvmFullVolumeName(volType, contentType, volName)
	if fullVolName == "" {
		return "" // Invalid volType supplied.
	}

	return "/dev/" + vgName + "/" + fullVolName
}

// resizeLogicalVolume resizes an LVM logical volume. This function does not resize any filesystem inside the LV.
func (d *lvm) resizeLogicalVolume(lvPath string, sizeBytes int64) error {
	isRecent, err := d.lvmVersionIsAtLeast(lvmVersion, "2.03.17")
	if err != nil {
		return fmt.Errorf("Error checking LVM version: %w", err)
	}

	args := []string{"-L", strconv.FormatInt(sizeBytes, 10) + "b", "-f"}
	if isRecent {
		args = append(args, "--fs=ignore")
	}

	args = append(args, lvPath)

	_, err = shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "lvresize", args...)
	if err != nil {
		return err
	}

	d.logger.Debug("Logical volume resized", logger.Ctx{"dev": lvPath, "size": strconv.FormatInt(sizeBytes, 10) + "b"})
	return nil
}

// copyThinpoolVolume makes an optimised copy of a thinpool volume (and for VMs its config
// filesystem volume) by using thinpool snapshots under a single reverter.
func (d *lvm) copyThinpoolVolume(vol, srcVol Volume, srcSnapshots []string, refresh bool) error {
	reverter := revert.New()
	defer reverter.Fail()

	removeVolPaths, err := d.copyOneThinpoolVolume(reverter, vol, srcVol, srcSnapshots, refresh)
	if err != nil {
		return err
	}

	// For VMs, also copy or refresh the config filesystem volume under the same reverter so a
	// failure rolls back the block volume and its snapshots too.
	if vol.IsVMBlock() {
		srcFSVol := srcVol.NewVMBlockFilesystemVolume()
		fsVol := vol.NewVMBlockFilesystemVolume()

		fsRemoveVolPaths, err := d.copyOneThinpoolVolume(reverter, fsVol, srcFSVol, srcSnapshots, refresh)
		if err != nil {
			return err
		}

		removeVolPaths = append(removeVolPaths, fsRemoveVolPaths...)
	}

	// Commit the replacements before removing the saved originals so a failure while cleaning up
	// a tmpVolSuffix LV never triggers rollback after an earlier original was already deleted.
	reverter.Success()

	// Clean up original volumes left that were renamed with a tmpVolSuffix suffix.
	// The replacements are already committed, so log cleanup failures and continue rather than
	// returning an error that would cause the caller to roll back DB records and skip validation.
	for _, removeVolPath := range removeVolPaths {
		err := d.removeLogicalVolume(removeVolPath)
		if err != nil {
			d.logger.Warn("Failed removing temporary LVM volume", logger.Ctx{"dev": removeVolPath, "err": err})
		}
	}

	return nil
}

// copyOneThinpoolVolume copies or refreshes a single thinpool LV and its snapshots, registering
// rollback hooks on reverter and returning any temporarily renamed LV paths to remove on commit.
func (d *lvm) copyOneThinpoolVolume(reverter *revert.Reverter, vol, srcVol Volume, srcSnapshots []string, refresh bool) ([]string, error) {
	removeVolPaths := []string{}

	// If copying snapshots is indicated, check the source isn't itself a snapshot.
	if len(srcSnapshots) > 0 && !srcVol.IsSnapshot() {
		// Create the parent snapshot directory.
		err := createParentSnapshotDirIfMissing(d.name, vol.volType, vol.name)
		if err != nil {
			return nil, err
		}

		for _, srcSnapshot := range srcSnapshots {
			newFullSnapName := GetSnapshotVolumeName(vol.name, srcSnapshot)
			newSnapVol := NewVolume(d, d.Name(), vol.volType, vol.contentType, newFullSnapName, vol.config, vol.poolConfig)

			volExists, err := d.HasVolume(newSnapVol)
			if err != nil {
				return nil, err
			}

			if volExists {
				return nil, fmt.Errorf("LVM snapshot volume already exists %q", newSnapVol.name)
			}

			newSnapVolPath := newSnapVol.MountPath()
			err = newSnapVol.EnsureMountPath()
			if err != nil {
				return nil, err
			}

			reverter.Add(func() { _ = os.RemoveAll(newSnapVolPath) })

			srcSnapshot, err := srcVol.NewSnapshot(srcSnapshot)
			if err != nil {
				return nil, err
			}

			// We do not modify the original snapshot so as to avoid damaging if it is corrupted for
			// some reason. If the filesystem needs to have a unique UUID generated in order to mount
			// this will be done at restore time to be safe.
			_, err = d.createLogicalVolumeSnapshot(d.config["lvm.vg_name"], srcSnapshot, newSnapVol, true, d.usesThinpool())
			if err != nil {
				return nil, fmt.Errorf("Error creating LVM logical volume snapshot: %w", err)
			}

			snapDevPath := d.lvmDevPath(d.config["lvm.vg_name"], newSnapVol.volType, newSnapVol.contentType, newSnapVol.name)
			reverter.Add(func() {
				_ = d.removeLogicalVolume(snapDevPath)
			})
		}
	}

	// Handle copying the main volume.
	volExists, err := d.HasVolume(vol)
	if err != nil {
		return nil, err
	}

	if volExists {
		if !refresh {
			return nil, fmt.Errorf("LVM volume already exists %q", vol.name)
		}

		newVolDevPath := d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, vol.name)
		tmpVolName := vol.name + tmpVolSuffix
		tmpVolDevPath := d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, tmpVolName)

		// Rename existing volume to temporary new name so we can revert if needed.
		err := d.renameLogicalVolume(newVolDevPath, tmpVolDevPath)
		if err != nil {
			return nil, fmt.Errorf("Error temporarily renaming original LVM logical volume: %w", err)
		}

		// Record this volume to be removed at the very end.
		removeVolPaths = append(removeVolPaths, tmpVolDevPath)

		reverter.Add(func() {
			// Rename the original volume back to the original name.
			_ = d.renameLogicalVolume(tmpVolDevPath, newVolDevPath)
		})
	} else {
		volPath := vol.MountPath()
		err := vol.EnsureMountPath()
		if err != nil {
			return nil, err
		}

		reverter.Add(func() { _ = os.RemoveAll(volPath) })
	}

	// Create snapshot of source volume as new volume.
	_, err = d.createLogicalVolumeSnapshot(d.config["lvm.vg_name"], srcVol, vol, false, d.usesThinpool())
	if err != nil {
		return nil, fmt.Errorf("Error creating LVM logical volume snapshot: %w", err)
	}

	volDevPath := d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, vol.name)

	reverter.Add(func() {
		_ = d.removeLogicalVolume(volDevPath)
	})

	if vol.contentType == ContentTypeFS {
		// Generate a new filesystem UUID if needed (this is required because some filesystems won't allow
		// volumes with the same UUID to be mounted at the same time). This should be done before volume
		// resize as some filesystems will need to mount the filesystem to resize.
		if regenerateFilesystemUUIDNeeded(vol.ConfigBlockFilesystem()) {
			_, err = d.activateVolume(vol)
			if err != nil {
				return nil, err
			}

			d.logger.Debug("Regenerating filesystem UUID", logger.Ctx{"dev": volDevPath, "fs": vol.ConfigBlockFilesystem()})
			err = regenerateFilesystemUUID(vol.ConfigBlockFilesystem(), volDevPath)
			if err != nil {
				return nil, err
			}
		}

		// Mount the volume and ensure the permissions are set correctly inside the mounted volume.
		err = vol.MountTask(func(_ string, _ ioprogress.ProgressReporter) error {
			return vol.EnsureMountPath()
		}, nil)
		if err != nil {
			return nil, err
		}
	}

	// Resize volume to the size specified. Only uses volume "size" property and does not use pool/defaults
	// to give the caller more control over the size being used.
	err = d.SetVolumeQuota(vol, vol.config["size"], false, nil)
	if err != nil {
		return nil, err
	}

	return removeVolPaths, nil
}

// logicalVolumeSize gets the size in bytes of a logical volume.
func (d *lvm) logicalVolumeSize(volDevPath string) (int64, error) {
	output, err := shared.RunCommand(context.TODO(), "lvs", "--noheadings", "--nosuffix", "--units", "b", "-o", "lv_size", volDevPath)
	if err != nil {
		if d.isLVMNotFoundExitError(err) {
			return -1, api.StatusErrorf(http.StatusNotFound, "LVM volume not found")
		}

		return -1, fmt.Errorf("Error getting size of LVM volume %q: %w", volDevPath, err)
	}

	output = strings.TrimSpace(output)
	return strconv.ParseInt(output, 10, 64)
}

func (d *lvm) thinPoolVolumeUsage(volDevPath string) (totalSize uint64, usedSize uint64, err error) {
	args := []string{
		volDevPath,
		"--noheadings",
		"--units", "b",
		"--nosuffix",
		"--separator", ",",
		"-o", "lv_size,data_percent,metadata_percent,lv_metadata_size",
	}

	out, err := shared.RunCommand(context.TODO(), "lvs", args...)
	if err != nil {
		return 0, 0, err
	}

	parts := shared.SplitNTrimSpace(out, ",", -1, true)
	if len(parts) < 4 {
		return 0, 0, errors.New("Unexpected output from lvs command")
	}

	dataSize, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("Failed parsing thin volume total size (%q): %w", parts[0], err)
	}

	// Used percentage is not available if thin volume isn't activated.
	if parts[1] == "" {
		return 0, 0, ErrNotSupported
	}

	dataPerc, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		return 0, 0, fmt.Errorf("Failed parsing thin volume used percentage (%q): %w", parts[1], err)
	}

	metaPerc := float64(0)

	// For thin volumes there is no metadata percentage. This is only for the thin pool volume itself.
	if parts[2] != "" {
		metaPerc, err = strconv.ParseFloat(parts[2], 64)
		if err != nil {
			return 0, 0, fmt.Errorf("Failed parsing thin pool metadata used percentage (%q): %w", parts[2], err)
		}
	}

	metadataSize := uint64(0)

	// For thin volumes there is no metadata size. This is only for the thin pool volume itself.
	if parts[3] != "" {
		metadataSize, err = strconv.ParseUint(parts[3], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("Failed parsing thin pool metadata size (%q): %w", parts[3], err)
		}
	}

	totalSize = dataSize + metadataSize
	usedSize = uint64(float64(dataSize)*dataPerc/100) + uint64(float64(metadataSize)*metaPerc/100)

	return totalSize, usedSize, nil
}

// parseLogicalVolumeSnapshot parses a raw logical volume name (from lvs command) and checks whether it is a
// snapshot of the supplied parent volume. Returns unescaped parsed snapshot name if snapshot volume recognised,
// empty string if not. The parent is required due to limitations in the naming scheme that LXD has historically
// been used for naming logical volumes meaning that additional context of the parent is required to accurately
// recognise snapshot volumes that belong to the parent.
func (d *lvm) parseLogicalVolumeSnapshot(parent Volume, lvmVolName string) string {
	fullVolName := d.lvmFullVolumeName(parent.volType, parent.contentType, parent.name)

	// If block volume, remove the block suffix ready for comparison with LV list.
	if parent.IsVMBlock() || (parent.volType == VolumeTypeCustom && parent.contentType == ContentTypeBlock) {
		if !strings.HasSuffix(lvmVolName, lvmBlockVolSuffix) {
			return ""
		}

		// Remove the block suffix so that snapshot names can be compared and extracted without the suffix.
		fullVolName = strings.TrimSuffix(fullVolName, lvmBlockVolSuffix)
		lvmVolName = strings.TrimSuffix(lvmVolName, lvmBlockVolSuffix)
	}

	// Prefix we would expect for a snapshot of the parent volume.
	snapPrefix := fullVolName + lvmSnapshotSeparator

	// Prefix used when escaping "-" in volume names. Doesn't indicate a snapshot of parent.
	badPrefix := fullVolName + lvmEscapedHyphen

	// Check the volume matches the snapshot prefix, but doesn't match the prefix that indicates a similarly
	// named volume that just has escaped "-" characters in it.
	if strings.HasPrefix(lvmVolName, snapPrefix) && !strings.HasPrefix(lvmVolName, badPrefix) {
		// Remove volume name prefix (including snapshot delimiter) and unescape snapshot name.
		return strings.ReplaceAll(strings.TrimPrefix(lvmVolName, snapPrefix), lvmEscapedHyphen, "-")
	}

	return ""
}

func (d *lvm) activationRefCountName(vol Volume) string {
	parentName := vol.Name()

	// For non-thinpool volumes, activating an LV activates all of its snapshots
	// (and vice versa). The activation ref counter should consider the parent
	// and its snapshots to have the same activation.
	if vol.IsSnapshot() && !d.usesThinpool() {
		parentName, _, _ = api.GetParentAndSnapshotName(vol.Name())
	}

	return OperationLockName("Activate", vol.Pool(), vol.Type(), vol.ContentType(), parentName)
}

func (d *lvm) activationRefCountIncrement(vol Volume) uint {
	return refcount.Increment(d.activationRefCountName(vol), 1)
}

func (d *lvm) activationRefCountDecrement(vol Volume) uint {
	return refcount.Decrement(d.activationRefCountName(vol), 1)
}

func (d *lvm) lockActivation(vol Volume) (locking.UnlockFunc, error) {
	return locking.Lock(context.TODO(), d.activationRefCountName(vol))
}

func (d *lvm) activationRefCountDecrementLocked(vol Volume) {
	unlock, err := d.lockActivation(vol)
	if err == nil {
		defer unlock()
	}

	d.activationRefCountDecrement(vol)
}

// tmpSnapshotVolume returns the temporary snapshot volume if one exists for vol, otherwise vol.
// When mounting a snapshot whose filesystem requires a fresh UUID, a temporary LV is activated
// instead of the snapshot itself; callers tracking activation refcounts must use the same LV.
func (d *lvm) tmpSnapshotVolume(vol Volume) (Volume, bool, error) {
	if vol.contentType != ContentTypeFS || !vol.IsSnapshot() {
		return vol, false, nil
	}

	tmpVolName := vol.name + tmpVolSuffix
	tmpVolDevPath := d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, tmpVolName)
	exists, err := d.logicalVolumeExists(tmpVolDevPath)
	if err != nil {
		return Volume{}, false, fmt.Errorf("Failed checking existence of temporary LVM snapshot volume %q: %w", tmpVolDevPath, err)
	}

	if !exists {
		return vol, false, nil
	}

	return NewVolume(d, d.name, vol.volType, vol.contentType, tmpVolName, vol.config, vol.poolConfig), true, nil
}

// activateVolume activates an LVM logical volume if not already present. Returns true if activated, false if not.
func (d *lvm) activateVolume(vol Volume) (bool, error) {
	unlock, err := d.lockActivation(vol)
	if err != nil {
		return false, err
	}

	defer unlock()

	var volDevPath string

	if d.usesThinpool() {
		volDevPath = d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, vol.name)
	} else {
		// Use parent for non-thinpool vols as activating the parent volume also activates its snapshots.
		parent, _, _ := api.GetParentAndSnapshotName(vol.Name())
		volDevPath = d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, parent)
	}

	if !shared.PathExists(volDevPath) {
		_, err := shared.RunCommand(context.TODO(), "lvchange", "--activate", "y", "--ignoreactivationskip", volDevPath)
		if err != nil {
			return false, fmt.Errorf("Failed activating LVM logical volume %q: %w", volDevPath, err)
		}

		d.logger.Debug("Activated logical volume", logger.Ctx{"volName": vol.Name(), "dev": volDevPath})

		d.activationRefCountIncrement(vol)
		return true, nil
	}

	d.activationRefCountIncrement(vol)
	return false, nil
}

// deactivateVolume deactivates an LVM logical volume if present. Returns true if deactivated, false if not.
func (d *lvm) deactivateVolume(vol Volume) (bool, error) {
	unlock, err := d.lockActivation(vol)
	if err != nil {
		return false, err
	}

	defer unlock()

	refCount := d.activationRefCountDecrement(vol)
	if refCount > 0 {
		d.logger.Debug("Skipping deactivate as in use", logger.Ctx{"volume": vol.Name(), "volume-type": vol.Type(), "content-type": vol.ContentType(), "refCount": refCount})

		// Could return ErrInUse here, except it would imply that the volume itself
		// is in use in more than one place; that's not the case. We're only
		// guarding the deactivation of the block volume, not its use.
		return false, nil
	}

	var volDevPath string

	if d.usesThinpool() {
		volDevPath = d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, vol.name)
	} else {
		// Use parent for non-thinpool vols as deactivating the parent volume also deactivates its snapshots.
		parent, _, _ := api.GetParentAndSnapshotName(vol.Name())
		volDevPath = d.lvmDevPath(d.config["lvm.vg_name"], vol.volType, vol.contentType, parent)
	}

	if shared.PathExists(volDevPath) {
		// Keep trying to deactivate a few times in case the device is still being flushed.
		var err error
		for i := range 20 {
			_, err = shared.RunCommand(context.TODO(), "lvchange", "--activate", "n", "--ignoreactivationskip", volDevPath)
			if err == nil {
				break
			}

			logger.Debug("Failed deactivating LVM logical volume", logger.Ctx{"path": volDevPath, "attempt": i, "err": err})
			time.Sleep(500 * time.Millisecond)
		}

		if err != nil {
			return false, fmt.Errorf("Failed deactivating LVM logical volume %q: %w", volDevPath, err)
		}

		d.logger.Debug("Deactivated logical volume", logger.Ctx{"volName": vol.Name(), "dev": volDevPath})
		return true, nil
	}

	return false, nil
}
