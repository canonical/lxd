package drivers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/archive"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instancewriter"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/block"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

// genericVolumeBlockExtension extension used for generic block volume disk files.
const genericVolumeBlockExtension = "img"

// genericVolumeDiskFile used to indicate the file name used for block volume disk files.
const genericVolumeDiskFile = "root.img"

// genericISOVolumeSuffix suffix used for generic iso content type volumes.
const genericISOVolumeSuffix = ".iso"

// genericVFSGetResources is a generic GetResources implementation for VFS-only drivers.
func genericVFSGetResources(d Driver) (*api.ResourcesStoragePool, error) {
	// Get the VFS information
	st, err := filesystem.StatVFS(GetPoolMountPath(d.Name()))
	if err != nil {
		return nil, err
	}

	// Fill in the struct
	res := api.ResourcesStoragePool{}
	res.Space.Total = st.Blocks * uint64(st.Bsize)
	res.Space.Used = (st.Blocks - st.Bfree) * uint64(st.Bsize)

	// Some filesystems don't report inodes since they allocate them
	// dynamically e.g. btrfs.
	if st.Files > 0 {
		res.Inodes.Total = st.Files
		res.Inodes.Used = st.Files - st.Ffree
	}

	return &res, nil
}

// genericVFSRenameVolume is a generic RenameVolume implementation for VFS-only drivers.
func genericVFSRenameVolume(d Driver, vol Volume, newVolName string) error {
	if vol.IsSnapshot() {
		return errors.New("Volume must not be a snapshot")
	}

	revert := revert.New()
	defer revert.Fail()

	// Rename the volume itself.
	srcVolumePath := GetVolumeMountPath(d.Name(), vol.volType, vol.name)
	dstVolumePath := GetVolumeMountPath(d.Name(), vol.volType, newVolName)

	err := os.Rename(srcVolumePath, dstVolumePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Failed renaming %q to %q: %w", srcVolumePath, dstVolumePath, err)
	}

	if err == nil {
		revert.Add(func() { _ = os.Rename(dstVolumePath, srcVolumePath) })
	}

	// And if present, the snapshots too.
	srcSnapshotDir := GetVolumeSnapshotDir(d.Name(), vol.volType, vol.name)
	dstSnapshotDir := GetVolumeSnapshotDir(d.Name(), vol.volType, newVolName)

	err = os.Rename(srcSnapshotDir, dstSnapshotDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Failed renaming %q to %q: %w", srcSnapshotDir, dstSnapshotDir, err)
	}

	if err == nil {
		revert.Add(func() { _ = os.Rename(dstSnapshotDir, srcSnapshotDir) })
	}

	revert.Success()
	return nil
}

// genericVFSVolumeSnapshots is a generic VolumeSnapshots implementation for VFS-only drivers.
func genericVFSVolumeSnapshots(d Driver, vol Volume) ([]string, error) {
	snapshotDir := GetVolumeSnapshotDir(d.Name(), vol.volType, vol.name)
	snapshots := []string{}

	ents, err := os.ReadDir(snapshotDir)
	if err != nil {
		// If the snapshots directory doesn't exist, there are no snapshots.
		if os.IsNotExist(err) {
			return snapshots, nil
		}

		return nil, fmt.Errorf("Failed listing directory %q: %w", snapshotDir, err)
	}

	for _, ent := range ents {
		fileInfo, err := os.Stat(filepath.Join(snapshotDir, ent.Name()))
		if err != nil {
			return nil, err
		}

		if !fileInfo.IsDir() {
			continue
		}

		snapshots = append(snapshots, ent.Name())
	}

	return snapshots, nil
}

// genericVFSRenameVolumeSnapshot is a generic RenameVolumeSnapshot implementation for VFS-only drivers.
func genericVFSRenameVolumeSnapshot(d Driver, snapVol Volume, newSnapshotName string, progressReporter ioprogress.ProgressReporter) error {
	if !snapVol.IsSnapshot() {
		return errors.New("Volume must be a snapshot")
	}

	parentName, _, _ := api.GetParentAndSnapshotName(snapVol.name)
	oldPath := snapVol.MountPath()
	newPath := GetVolumeMountPath(d.Name(), snapVol.volType, GetSnapshotVolumeName(parentName, newSnapshotName))

	err := os.Rename(oldPath, newPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Failed renaming %q to %q: %w", oldPath, newPath, err)
	}

	return nil
}

// genericVFSMigrateVolume is a generic MigrateVolume implementation for VFS-only drivers.
func genericVFSMigrateVolume(d Driver, s *state.State, vol VolumeCopy, conn io.ReadWriteCloser, volSrcArgs *migration.VolumeSourceArgs, progressReporter ioprogress.ProgressReporter) error {
	bwlimit := d.Config()["rsync.bwlimit"]
	var rsyncArgs []string

	// For VM volumes, exclude the generic root disk image file from being transferred via rsync, as it will
	// be transferred later using a different method.
	if vol.IsVMBlock() {
		if volSrcArgs.MigrationType.FSType != migration.MigrationFSType_BLOCK_AND_RSYNC {
			return ErrNotSupported
		}

		rsyncArgs = []string{"--exclude", genericVolumeDiskFile}
	} else if IsContentBlock(vol.contentType) {
		if volSrcArgs.MigrationType.FSType != migration.MigrationFSType_BLOCK_AND_RSYNC {
			return ErrNotSupported
		}
	} else if vol.contentType == ContentTypeFS {
		if !slices.Contains([]migration.MigrationFSType{migration.MigrationFSType_RSYNC, migration.MigrationFSType_RBD_AND_RSYNC}, volSrcArgs.MigrationType.FSType) {
			return ErrNotSupported
		}
	}

	// Define function to send a filesystem volume.
	sendFSVol := func(vol Volume, conn io.ReadWriteCloser, mountPath string) error {
		var wrapper ioprogress.ReaderWrapper
		if volSrcArgs.TrackProgress {
			wrapper = ioprogress.NewProgressReaderWrapper(ioprogress.WithDescriptiveProgressReporter("fs", vol.name, progressReporter))
		}

		path := shared.AddSlash(mountPath)

		d.Logger().Debug("Sending filesystem volume", logger.Ctx{"volName": vol.name, "path": path, "bwlimit": bwlimit, "rsyncArgs": rsyncArgs})
		err := rsync.Send(vol.name, path, conn, wrapper, volSrcArgs.MigrationType.Features, bwlimit, s.OS.ExecPath, rsyncArgs...)

		status, _ := shared.ExitStatus(err)
		if volSrcArgs.AllowInconsistent && status == 24 {
			return nil
		}

		return err
	}

	// Define function to send a block volume.
	sendBlockVol := func(vol Volume, conn io.ReadWriteCloser) error {
		// Close when done to indicate to target side we are finished sending this volume.
		defer func() { _ = conn.Close() }()

		path, err := d.GetVolumeDiskPath(vol)
		if err != nil {
			return fmt.Errorf("Error getting VM block volume disk path: %w", err)
		}

		from, err := openVolumeDiskFile(vol, path, os.O_RDONLY)
		if err != nil {
			return fmt.Errorf("Error opening file for reading %q: %w", path, err)
		}

		defer func() { _ = from.Close() }()

		// Setup progress tracker.
		fromPipe := io.ReadCloser(from)
		if volSrcArgs.TrackProgress {
			fromPipe = ioprogress.NewProgressReader(fromPipe, ioprogress.WithDescriptiveProgressReporter("block", vol.name, progressReporter))
		}

		d.Logger().Debug("Sending block volume", logger.Ctx{"volName": vol.name, "path": path})
		_, err = io.Copy(conn, fromPipe)
		if err != nil {
			return fmt.Errorf("Error copying %q to migration connection: %w", path, err)
		}

		err = from.Close()
		if err != nil {
			return fmt.Errorf("Failed closing file %q: %w", path, err)
		}

		return nil
	}

	// Send all snapshots to target.
	for _, snapName := range volSrcArgs.Snapshots {
		found := false
		var snapVol Volume
		for _, snapshot := range vol.Snapshots {
			_, snapshotName, _ := api.GetParentAndSnapshotName(snapshot.name)
			if snapshotName == snapName {
				snapVol = snapshot
				found = true
				break
			}
		}

		if !found {
			return fmt.Errorf("Snapshot %q missing in volume's list", snapName)
		}

		// Send snapshot to target (ensure local snapshot volume is mounted if needed).
		err := snapVol.MountTask(func(mountPath string, progressReporter ioprogress.ProgressReporter) error {
			if !IsContentBlock(vol.contentType) || vol.volType != VolumeTypeCustom {
				err := sendFSVol(snapVol, conn, mountPath)
				if err != nil {
					return err
				}
			}

			if vol.IsVMBlock() || (IsContentBlock(vol.contentType) && vol.volType == VolumeTypeCustom) {
				err := sendBlockVol(snapVol, conn)
				if err != nil {
					return err
				}
			}

			return nil
		}, progressReporter)
		if err != nil {
			return err
		}
	}

	// Send volume to target (ensure local volume is mounted if needed).
	return vol.MountTask(func(mountPath string, progressReporter ioprogress.ProgressReporter) error {
		if !IsContentBlock(vol.contentType) || vol.volType != VolumeTypeCustom {
			err := sendFSVol(vol.Volume, conn, mountPath)
			if err != nil {
				return err
			}
		}

		if vol.IsVMBlock() || (IsContentBlock(vol.contentType) && vol.volType == VolumeTypeCustom) {
			err := sendBlockVol(vol.Volume, conn)
			if err != nil {
				return err
			}
		}

		return nil
	}, progressReporter)
}

// protectRsyncRefresh saves the destination before an in-place receive. Call finish after
// unmounting the volume and reverting any snapshots created from the incoming stream.
func protectRsyncRefresh(d Driver, vol Volume, incomingSnapshots []string, progressReporter ioprogress.ProgressReporter) (func(error) error, error) {
	id := uuid.NewString()
	name, err := d.rsyncRefreshSnapshotName(vol, incomingSnapshots, id)
	if err != nil {
		return nil, err
	}

	snapshot, err := vol.NewSnapshot(name)
	if err != nil {
		return nil, err
	}

	snapshot.config["volatile.uuid"] = id
	snapshot.SetParentUUID(vol.config["volatile.uuid"])
	err = d.CreateVolumeSnapshot(snapshot, progressReporter)
	if err != nil {
		return nil, fmt.Errorf("Failed saving volume before refresh: %w", err)
	}

	return func(receiveErr error) error {
		if receiveErr != nil {
			err := d.RestoreVolume(vol, snapshot, progressReporter)
			if err != nil {
				// Keep the snapshot for recovery if the driver could not restore it.
				return errors.Join(receiveErr, fmt.Errorf("Failed restoring pre-refresh snapshot %q: %w", snapshot.name, err))
			}
		}

		err := d.DeleteVolumeSnapshot(snapshot, progressReporter)
		if err != nil {
			d.Logger().Warn("Failed deleting pre-refresh snapshot", logger.Ctx{"snapshot": snapshot.name, "err": err})
		}

		return receiveErr
	}, nil
}

// genericVFSCreateVolumeFromMigration receives a volume and its snapshots over a non-optimized method.
// initVolume is run against the main volume (not the snapshots) and is often used for quota initialization.
func genericVFSCreateVolumeFromMigration(d Driver, initVolume func(vol Volume) (revert.Hook, error), vol VolumeCopy, conn io.ReadWriteCloser, volTargetArgs migration.VolumeTargetArgs, preFiller *VolumeFiller, progressReporter ioprogress.ProgressReporter) (cleanup revert.Hook, retErr error) {
	// Check migration transport type matches volume type.
	if IsContentBlock(vol.contentType) {
		if volTargetArgs.MigrationType.FSType != migration.MigrationFSType_BLOCK_AND_RSYNC {
			return nil, ErrNotSupported
		}
	} else if !slices.Contains([]migration.MigrationFSType{migration.MigrationFSType_RSYNC, migration.MigrationFSType_RBD_AND_RSYNC}, volTargetArgs.MigrationType.FSType) {
		return nil, ErrNotSupported
	}

	if volTargetArgs.Refresh && (vol.contentType == ContentTypeFS || vol.IsVMBlock()) {
		finish, err := protectRsyncRefresh(d, vol.Volume, volTargetArgs.Snapshots, progressReporter)
		if err != nil {
			return nil, err
		}

		defer func() { retErr = finish(retErr) }()
	}

	revert := revert.New()
	defer revert.Fail()

	// Create the main volume if not refreshing.
	if !volTargetArgs.Refresh {
		err := d.CreateVolume(vol.Volume, preFiller, progressReporter)
		if err != nil {
			return nil, err
		}

		revert.Add(func() { _ = d.DeleteVolume(vol.Volume, progressReporter) })
	}

	recvFSVol := func(volName string, conn io.ReadWriteCloser, mountPath string) error {
		path := shared.AddSlash(mountPath)
		var wrapper ioprogress.ReaderWrapper
		if volTargetArgs.TrackProgress {
			wrapper = ioprogress.NewProgressReaderWrapper(ioprogress.WithDescriptiveProgressReporter("fs", volName, progressReporter))
		}

		d.Logger().Debug("Receiving filesystem volume started", logger.Ctx{"volName": volName, "path": path, "features": volTargetArgs.MigrationType.Features})
		defer d.Logger().Debug("Receiving filesystem volume stopped", logger.Ctx{"volName": volName, "path": path})

		err := rsync.Recv(path, conn, wrapper, volTargetArgs.MigrationType.Features)
		if err != nil {
			return err
		}

		return filesystem.SanitizeReceivedVolume(mountPath, vol.Type().IsInstance(), vol.Type() == VolumeTypeVM)
	}

	recvBlockVol := func(volName string, conn io.ReadWriteCloser, path string, diskIsImageFile bool) error {
		var to *os.File
		var err error

		if !diskIsImageFile {
			to, err = os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
			if err != nil {
				return fmt.Errorf("Error opening file for writing %q: %w", path, err)
			}
		} else {
			root, err := os.OpenRoot(vol.MountPath())
			if err != nil {
				return fmt.Errorf("Error opening file for writing %q: %w", path, err)
			}

			to, err = filesystem.OpenRegularFileInRoot(root, filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0644)
			_ = root.Close()
			if err != nil {
				return fmt.Errorf("Error opening file for writing %q: %w", path, err)
			}
		}

		defer func() { _ = to.Close() }()

		// Setup progress tracker.
		fromPipe := io.ReadCloser(conn)
		if volTargetArgs.TrackProgress {
			fromPipe = ioprogress.NewProgressReader(fromPipe, ioprogress.WithDescriptiveProgressReporter("block", volName, progressReporter))
		}

		d.Logger().Debug("Receiving block volume started", logger.Ctx{"volName": volName, "path": path})
		defer d.Logger().Debug("Receiving block volume stopped", logger.Ctx{"volName": volName, "path": path})

		_, err = io.Copy(to, fromPipe)
		if err != nil {
			return fmt.Errorf("Error copying from migration connection to %q: %w", path, err)
		}

		// Flush buffered writes before the volume is snapshotted or its device is deactivated.
		err = to.Sync()
		if err != nil {
			return fmt.Errorf("Failed syncing block volume %q: %w", path, err)
		}

		return to.Close()
	}

	// Ensure the volume is mounted.
	err := vol.MountTask(func(mountPath string, progressReporter ioprogress.ProgressReporter) error {
		var err error

		// Setup paths to the main volume. We will receive each snapshot to these paths and then create
		// a snapshot of the main volume for each one.
		pathBlock := ""
		diskIsImageFile := false

		if vol.IsVMBlock() || (IsContentBlock(vol.contentType) && vol.volType == VolumeTypeCustom) {
			pathBlock, err = d.GetVolumeDiskPath(vol.Volume)
			if err != nil {
				return fmt.Errorf("Error getting VM block volume disk path: %w", err)
			}

			diskIsImageFile, err = volumeDiskIsImageFile(d, vol.Volume)
			if err != nil {
				return fmt.Errorf("Failed checking disk format: %w", err)
			}
		}

		// Snapshots are sent first by the sender, so create these first.
		for _, snapName := range volTargetArgs.Snapshots {
			found := false
			var snapVol Volume
			for _, snapshot := range vol.Snapshots {
				_, snapshotName, _ := api.GetParentAndSnapshotName(snapshot.name)
				if snapshotName == snapName {
					snapVol = snapshot
					found = true
					break
				}
			}

			if !found {
				return fmt.Errorf("Snapshot %q missing in volume's list", snapName)
			}

			if !IsContentBlock(snapVol.contentType) || snapVol.volType != VolumeTypeCustom { // Receive the filesystem snapshot first (as it is sent first).
				err = recvFSVol(snapVol.name, conn, mountPath)
				if err != nil {
					return err
				}
			}

			// Receive the block snapshot next (if needed).
			if vol.IsVMBlock() || (IsContentBlock(vol.contentType) && vol.volType == VolumeTypeCustom) {
				err = recvBlockVol(snapVol.name, conn, pathBlock, diskIsImageFile)
				if err != nil {
					return err
				}
			}

			// Create the snapshot itself.
			d.Logger().Debug("Creating snapshot", logger.Ctx{"volName": snapVol.Name()})
			err = d.CreateVolumeSnapshot(snapVol, progressReporter)
			if err != nil {
				return err
			}

			// Setup the revert.
			revert.Add(func() {
				_ = d.DeleteVolumeSnapshot(snapVol, progressReporter)
			})
		}

		// Run volume-specific init logic.
		if initVolume != nil {
			_, err := initVolume(vol.Volume)
			if err != nil {
				return err
			}
		}

		if !IsContentBlock(vol.contentType) || vol.volType != VolumeTypeCustom {
			// Receive main volume.
			err = recvFSVol(vol.name, conn, mountPath)
			if err != nil {
				return err
			}
		}

		// Receive the final main volume sync if needed.
		if volTargetArgs.Live && (!IsContentBlock(vol.contentType) || vol.volType != VolumeTypeCustom) {
			d.Logger().Debug("Starting main volume final sync", logger.Ctx{"volName": vol.name, "path": shared.AddSlash(mountPath)})
			err = recvFSVol(vol.name, conn, mountPath)
			if err != nil {
				return err
			}
		}

		// Run EnsureMountPath after mounting and syncing to ensure the mounted directory has the
		// correct permissions set.
		err = vol.EnsureMountPath()
		if err != nil {
			return err
		}

		// Receive the block volume next (if needed).
		if vol.IsVMBlock() || (IsContentBlock(vol.contentType) && vol.volType == VolumeTypeCustom) {
			err = recvBlockVol(vol.name, conn, pathBlock, diskIsImageFile)
			if err != nil {
				return err
			}
		}

		return nil
	}, progressReporter)
	if err != nil {
		return nil, err
	}

	cleanup = revert.Clone().Fail
	revert.Success()
	return cleanup, nil
}

// genericVFSHasVolume is a generic HasVolume implementation for VFS-only drivers.
func genericVFSHasVolume(vol Volume) (bool, error) {
	_, err := os.Lstat(vol.MountPath())
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

// genericVFSGetVolumeDiskPath is a generic GetVolumeDiskPath implementation for VFS-only drivers.
func genericVFSGetVolumeDiskPath(vol Volume) (string, error) {
	if !IsContentBlock(vol.contentType) {
		return "", ErrNotSupported
	}

	return filepath.Join(vol.MountPath(), genericVolumeDiskFile), nil
}

// openVolumeDiskFile opens the block disk file at path of vol with the given flags.
// A disk file inside the volume's mount path is volume content, which may have been replaced with a
// symlink or a FIFO, so it is opened without following symlinks or blocking and must be a regular file.
// Any other path is a driver-provided device (e.g. /dev/vg/lv) and is opened as is.
func openVolumeDiskFile(vol Volume, path string, flag int) (*os.File, error) {
	mountPath := filepath.Clean(vol.MountPath())
	if filepath.Dir(filepath.Clean(path)) != mountPath {
		return os.OpenFile(path, flag, 0)
	}

	f, err := os.OpenFile(path, flag|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}

	fileInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	if !fileInfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("Volume disk file %q is not a regular file", path)
	}

	return f, nil
}

// genericVFSBackupVolume is a generic BackupVolume implementation for VFS-only drivers.
func genericVFSBackupVolume(d Driver, vol VolumeCopy, tarWriter *instancewriter.InstanceTarWriter, snapshots []string, progressReporter ioprogress.ProgressReporter) error {
	if len(snapshots) > 0 {
		// Check requested snapshot match those in storage.
		err := d.CheckVolumeSnapshots(vol.Volume, vol.Snapshots)
		if err != nil {
			return err
		}
	}

	// Define a function that can copy a volume into the backup target location.
	backupVolume := func(v Volume, prefix string) error {
		return v.MountTask(func(mountPath string, progressReporter ioprogress.ProgressReporter) error {
			// Reset hard link cache as we are copying a new volume (instance or snapshot).
			tarWriter.ResetHardLinkMap()

			// Never include the backup config in the tarball.
			alwaysExcludedPaths := []string{
				filepath.Join(mountPath, "backup.yaml"),
			}

			if v.contentType != ContentTypeBlock {
				logMsg := "Copying container filesystem volume"
				if vol.volType == VolumeTypeCustom {
					logMsg = "Copying custom filesystem volume"
				}

				d.Logger().Debug(logMsg, logger.Ctx{"sourcePath": mountPath, "prefix": prefix})

				// Follow the target if mountPath is a symlink.
				// Functions like filepath.Walk() won't list any directory content otherwise.
				target, err := os.Readlink(mountPath)
				if err == nil {
					// Make sure the target is valid before return it.
					_, err = os.Stat(target)
					if err == nil {
						mountPath = target
					}
				}

				volRoot, err := os.OpenRoot(mountPath)
				if err != nil {
					return err
				}

				defer func() { _ = volRoot.Close() }()

				return filepath.Walk(mountPath, func(srcPath string, fi os.FileInfo, err error) error {
					if err != nil {
						if os.IsNotExist(err) {
							logger.Warnf("File vanished during export: %q, skipping", srcPath)
							return nil
						}

						return fmt.Errorf("Error walking file during export: %q: %w", srcPath, err)
					}

					// Skip any excluded files.
					if shared.StringHasPrefix(srcPath, alwaysExcludedPaths...) {
						return nil
					}

					relPath, err := filepath.Rel(mountPath, srcPath)
					if err != nil {
						return err
					}

					name := filepath.Join(prefix, strings.TrimPrefix(srcPath, mountPath))

					// Write the file to the tarball with ignoreGrowth enabled so that if the
					// source file grows during copy we only copy up to the original size.
					// This means that the file in the tarball may be inconsistent.
					err = tarWriter.WriteFileInRoot(name, volRoot, relPath, true)
					if err != nil {
						return fmt.Errorf("Error adding %q as %q to tarball: %w", srcPath, name, err)
					}

					return nil
				})
			}

			blockPath, err := d.GetVolumeDiskPath(v)
			if err != nil {
				errMsg := "Error getting VM block volume disk path"
				if vol.volType == VolumeTypeCustom {
					errMsg = "Error getting custom block volume disk path"
				}

				return fmt.Errorf(errMsg+": %w", err)
			}

			var from *os.File
			var blockDiskSize int64
			var exclude []string // Files to exclude from filesystem volume backup.

			if filepath.Dir(blockPath) != mountPath {
				// Driver-provided device path (e.g. /dev/vg/lv), not derived from volume content.
				// Get size of disk block device for tarball header.
				blockDiskSize, err = block.DiskSizeBytes(blockPath)
				if err != nil {
					return fmt.Errorf("Error getting block device size %q: %w", blockPath, err)
				}

				from, err = os.Open(blockPath)
				if err != nil {
					return fmt.Errorf("Error opening file for reading %q: %w", blockPath, err)
				}
			} else {
				// Image file inside the volume, which may contain untrusted content.
				// Open confined to the volume mount path and ensure it is a regular file.
				root, err := os.OpenRoot(mountPath)
				if err != nil {
					return fmt.Errorf("Error opening file for reading %q: %w", blockPath, err)
				}

				from, err = filesystem.OpenRegularFileInRoot(root, filepath.Base(blockPath), os.O_RDONLY|unix.O_NOFOLLOW, 0)
				_ = root.Close()
				if err != nil {
					return fmt.Errorf("Error opening file for reading %q: %w", blockPath, err)
				}

				fileInfo, err := from.Stat()
				if err != nil {
					_ = from.Close()
					return fmt.Errorf("Error getting file size %q: %w", blockPath, err)
				}

				blockDiskSize = fileInfo.Size()

				// Exclude the volume root disk file from the filesystem volume backup.
				// We will read it as a block file later instead.
				exclude = append(exclude, blockPath)
			}

			defer func() { _ = from.Close() }()

			if v.IsVMBlock() {
				logMsg := "Copying virtual machine config volume"

				combinedExcludedPaths := append(exclude, alwaysExcludedPaths...)

				volRoot, err := os.OpenRoot(mountPath)
				if err != nil {
					return err
				}

				defer func() { _ = volRoot.Close() }()

				d.Logger().Debug(logMsg, logger.Ctx{"sourcePath": mountPath, "prefix": prefix})
				err = filepath.Walk(mountPath, func(srcPath string, fi os.FileInfo, err error) error {
					if err != nil {
						return err
					}

					// Skip any excluded files.
					if shared.StringHasPrefix(srcPath, combinedExcludedPaths...) {
						return nil
					}

					relPath, err := filepath.Rel(mountPath, srcPath)
					if err != nil {
						return err
					}

					name := filepath.Join(prefix, strings.TrimPrefix(srcPath, mountPath))
					err = tarWriter.WriteFileInRoot(name, volRoot, relPath, false)
					if err != nil {
						return fmt.Errorf("Error adding %q as %q to tarball: %w", srcPath, name, err)
					}

					return nil
				})
				if err != nil {
					return err
				}
			}

			name := prefix + "." + genericVolumeBlockExtension

			logMsg := "Copying virtual machine block volume"
			if vol.volType == VolumeTypeCustom {
				logMsg = "Copying custom block volume"
			}

			d.Logger().Debug(logMsg, logger.Ctx{"sourcePath": blockPath, "file": name, "size": blockDiskSize})

			fi := instancewriter.FileInfo{
				FileName:    name,
				FileSize:    blockDiskSize,
				FileMode:    0600,
				FileModTime: time.Now(),
			}

			err = tarWriter.WriteFileFromReader(from, &fi)
			if err != nil {
				return fmt.Errorf("Error copying %q as %q to tarball: %w", blockPath, name, err)
			}

			err = from.Close()
			if err != nil {
				return fmt.Errorf("Failed closing file %q: %w", blockPath, err)
			}

			return nil
		}, progressReporter)
	}

	// Handle snapshots.
	if len(snapshots) > 0 {
		snapshotsPrefix := "backup/snapshots"
		if vol.IsVMBlock() {
			snapshotsPrefix = "backup/virtual-machine-snapshots"
		} else if vol.volType == VolumeTypeCustom {
			snapshotsPrefix = "backup/volume-snapshots"
		}

		for _, snapName := range snapshots {
			found := false
			var snapVol Volume
			for _, snapshot := range vol.Snapshots {
				_, snapshotName, _ := api.GetParentAndSnapshotName(snapshot.name)
				if snapshotName == snapName {
					snapVol = snapshot
					found = true
					break
				}
			}

			if !found {
				return fmt.Errorf("Snapshot %q missing in volume's list", snapName)
			}

			prefix := filepath.Join(snapshotsPrefix, snapName)
			err := backupVolume(snapVol, prefix)
			if err != nil {
				return err
			}
		}
	}

	// Copy the main volume itself.
	prefix := "backup/container"
	if vol.IsVMBlock() {
		prefix = "backup/virtual-machine"
	} else if vol.volType == VolumeTypeCustom {
		prefix = "backup/volume"
	}

	err := backupVolume(vol.Volume, prefix)
	if err != nil {
		return err
	}

	return nil
}

// customVolumeTarTransformArg builds a GNU tar --transform option that rewrites srcPrefix to "."
// for archive member names and hardlink targets without altering symlink targets.
func customVolumeTarTransformArg(srcPrefix string) string {
	escapedPrefix := strings.ReplaceAll(regexp.QuoteMeta(srcPrefix), "/", `\/`)
	return "--transform=s/^" + escapedPrefix + `($|\/)/.\1/xS`
}

// genericVFSBackupUnpack unpacks a non-optimized backup tarball through a storage driver.
// Returns a post hook function that should be called once the database entries for the restored backup have been
// created and a revert function that can be used to undo the actions this function performs should something
// subsequently fail. For VolumeTypeCustom volumes, a nil post hook is returned as it is expected that the DB
// record be created before the volume is unpacked due to differences in the archive format that allows this.
func genericVFSBackupUnpack(d Driver, s *state.State, vol VolumeCopy, snapshots []string, srcData io.ReadSeeker, progressReporter ioprogress.ProgressReporter) (VolumePostHook, revert.Hook, error) {
	// Define function to extract a volume from a backup tarball file.
	extractVolume := func(r io.ReadSeeker, tarArgs []string, unpacker []string, srcPrefix string, mountPath string, diskIsImageFile bool) error {
		volTypeName := "container"
		if vol.IsVMBlock() {
			volTypeName = "virtual machine"
		} else if vol.volType == VolumeTypeCustom {
			volTypeName = "custom"
		}

		// Clear the volume ready for unpack.
		err := wipeDirectory(mountPath)
		if err != nil {
			return fmt.Errorf("Error clearing volume before unpack: %w", err)
		}

		// Unpack the filesystem parts of the volume (for containers and custom filesystem volumes that is
		// the respective root filesystem data or volume itself, and for VMs that is the config volume).
		// Custom block volumes do not have a filesystem component to their volumes.
		if !vol.IsCustomBlock() {
			// Prepare tar arguments.
			numSrcParts := strings.Count(srcPrefix, string(os.PathSeparator)) + 1
			args := append(slices.Clone(tarArgs), "-")
			args = append(args, archive.CommonTarExtractArgs(mountPath)...)
			args = append(args, "--no-unquote")

			if vol.Type() == VolumeTypeCustom {
				// If the volume type is custom, then we need to ensure that we restore the top level
				// directory's ownership from the backup. We cannot use --strip-components flag because it
				// removes the top level directory from the unpack list. Instead we use the --transform
				// flag to remove the prefix path and transform it into the "." current unpack directory.
				args = append(args, customVolumeTarTransformArg(srcPrefix))
			} else {
				// For instance volumes, the user created files are stored in the rootfs sub-directory
				// and so strip-components flag works fine. Preserve mountPath's restrictive permissions.
				args = append(args, "--no-overwrite-dir", "--strip-components="+strconv.Itoa(numSrcParts))
			}

			// Directory to unpack comes after end-of-options marker.
			args = append(args, "--", srcPrefix)

			// Extract filesystem volume.
			d.Logger().Debug("Unpacking "+volTypeName+" filesystem volume", logger.Ctx{"source": srcPrefix, "target": mountPath, "args": fmt.Sprintf("%+v", args)})
			_, err := srcData.Seek(0, io.SeekStart)
			if err != nil {
				return err
			}

			f, err := os.OpenFile(mountPath, os.O_RDONLY, 0)
			if err != nil {
				return fmt.Errorf("Error opening directory: %w", err)
			}

			defer func() { _ = f.Close() }()

			allowedCmds := []string{}
			if len(unpacker) > 0 {
				allowedCmds = append(allowedCmds, unpacker[0])
			}

			err = archive.ExtractWithFds(s, "tar", args, allowedCmds, "", io.NopCloser(r), f)
			if err != nil {
				return fmt.Errorf("Error starting unpack: %w", err)
			}

			if vol.Type() != VolumeTypeCustom {
				// Never keep a backup provided LXC config file at the root of the volume as liblxc
				// would load it.
				err = filesystem.RemoveLXCConfigFile(mountPath)
				if err != nil {
					return err
				}
			}
		}

		// Extract block file to block volume.
		if vol.contentType == ContentTypeBlock {
			targetPath, err := d.GetVolumeDiskPath(vol.Volume)
			if err != nil {
				return err
			}

			srcFile := srcPrefix + "." + genericVolumeBlockExtension

			tr, cancelFunc, err := archive.CompressedTarReader(s, context.Background(), r, unpacker, "")
			if err != nil {
				return err
			}

			defer cancelFunc()

			unpack := func(size int64) error {
				var allowUnsafeResize bool

				// Open block file (use O_CREATE to support drivers that use image files).
				var to *os.File

				if !diskIsImageFile {
					// Driver-provided device path (e.g. /dev/vg/lv), not derived from volume content.
					to, err = os.OpenFile(targetPath, os.O_WRONLY, 0)
					if err != nil {
						return fmt.Errorf("Error opening file for writing %q: %w", targetPath, err)
					}

					defer to.Close()
				} else {
					// Image file inside the volume, which may contain untrusted unpacked content.
					// Open confined to the volume mount path. Truncation happens after the file type check.
					root, err := os.OpenRoot(vol.MountPath())
					if err != nil {
						return fmt.Errorf("Error opening file for writing %q: %w", targetPath, err)
					}

					to, err = filesystem.OpenRegularFileInRoot(root, filepath.Base(targetPath), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0644)
					_ = root.Close()
					if err != nil {
						return fmt.Errorf("Error opening file for writing %q: %w", targetPath, err)
					}

					defer to.Close()
				}

				// Restore original size of volume from raw block backup file size.
				d.Logger().Debug("Setting volume size from source", logger.Ctx{"source": srcFile, "target": targetPath, "size": size})

				// Allow potentially destructive resize of volume as we are going to be
				// overwriting it entirely anyway. This allows shrinking of block volumes.
				allowUnsafeResize = true
				err = d.SetVolumeQuota(vol.Volume, strconv.FormatInt(size, 10), allowUnsafeResize, progressReporter)
				if err != nil {
					return err
				}

				logMsg := "Unpacking virtual machine block volume"
				if vol.volType == VolumeTypeCustom {
					logMsg = "Unpacking custom block volume"
				}

				d.Logger().Debug(logMsg, logger.Ctx{"source": srcFile, "target": targetPath})
				_, err = io.Copy(to, tr)
				if err != nil {
					return err
				}

				cancelFunc()
				return nil
			}

			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break // End of archive.
				}

				if err != nil {
					return err
				}

				if hdr.Name == srcFile {
					return unpack(hdr.Size)
				}
			}

			return fmt.Errorf("Could not find %q", srcFile)
		}

		return nil
	}

	// Define function to unpack and then scan a volume from a backup tarball file.
	// This must be called while the volume is mounted, as some drivers (e.g. ZFS) only expose the
	// volume's disk device while it is active.
	unpackVolume := func(r io.ReadSeeker, tarArgs []string, unpacker []string, srcPrefix string, mountPath string) error {
		var diskIsImageFile bool
		if vol.contentType == ContentTypeBlock {
			var err error
			diskIsImageFile, err = volumeDiskIsImageFile(d, vol.Volume)
			if err != nil {
				return fmt.Errorf("Failed checking disk format: %w", err)
			}
		}

		err := extractVolume(r, tarArgs, unpacker, srcPrefix, mountPath, diskIsImageFile)
		if err != nil {
			return err
		}

		// Perform security scan on unpacked content.
		return securityScanVolume(d, vol.Volume, mountPath)
	}

	revert := revert.New()
	defer revert.Fail()

	// Find the compression algorithm used for backup source data.
	_, err := srcData.Seek(0, io.SeekStart)
	if err != nil {
		return nil, nil, err
	}

	tarArgs, _, unpacker, err := shared.DetectCompressionFile(srcData)
	if err != nil {
		return nil, nil, err
	}

	volExists, err := d.HasVolume(vol.Volume)
	if err != nil {
		return nil, nil, err
	}

	if volExists {
		return nil, nil, errors.New("Cannot restore volume, already exists on target")
	}

	// Create new empty volume.
	err = d.CreateVolume(vol.Volume, nil, nil)
	if err != nil {
		return nil, nil, err
	}

	revert.Add(func() { _ = d.DeleteVolume(vol.Volume, progressReporter) })

	if len(snapshots) > 0 {
		// Create new snapshots directory.
		err := createParentSnapshotDirIfMissing(d.Name(), vol.volType, vol.name)
		if err != nil {
			return nil, nil, err
		}
	}

	backupSnapshotsPrefix := "backup/snapshots"
	if vol.IsVMBlock() {
		backupSnapshotsPrefix = "backup/virtual-machine-snapshots"
	} else if vol.volType == VolumeTypeCustom {
		backupSnapshotsPrefix = "backup/volume-snapshots"
	}

	for _, snapName := range snapshots {
		// Defend against path traversal attacks.
		err := instancetype.ValidSnapName(snapName)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid snapshot name %q: %w", snapName, err)
		}

		found := false
		var snapVol Volume
		for _, snapshot := range vol.Snapshots {
			_, snapshotName, _ := api.GetParentAndSnapshotName(snapshot.name)
			if snapshotName == snapName {
				snapVol = snapshot
				found = true
				break
			}
		}

		if !found {
			return nil, nil, fmt.Errorf("Snapshot %q missing in volume's list", snapName)
		}

		err = vol.MountTask(func(mountPath string, progressReporter ioprogress.ProgressReporter) error {
			backupSnapshotPrefix := backupSnapshotsPrefix + "/" + snapName
			return unpackVolume(srcData, tarArgs, unpacker, backupSnapshotPrefix, mountPath)
		}, progressReporter)
		if err != nil {
			return nil, nil, err
		}

		d.Logger().Debug("Creating volume snapshot", logger.Ctx{"snapshotName": snapVol.Name()})
		err = d.CreateVolumeSnapshot(snapVol, progressReporter)
		if err != nil {
			return nil, nil, err
		}

		revert.Add(func() { _ = d.DeleteVolumeSnapshot(snapVol, progressReporter) })
	}

	err = d.MountVolume(vol.Volume, progressReporter)
	if err != nil {
		return nil, nil, err
	}

	revert.Add(func() { _, _ = d.UnmountVolume(vol.Volume, false, progressReporter) })

	backupPrefix := "backup/container"
	if vol.IsVMBlock() {
		backupPrefix = "backup/virtual-machine"
	} else if vol.volType == VolumeTypeCustom {
		backupPrefix = "backup/volume"
	}

	mountPath := vol.MountPath()
	err = unpackVolume(srcData, tarArgs, unpacker, backupPrefix, mountPath)
	if err != nil {
		return nil, nil, err
	}

	// Run EnsureMountPath after mounting and unpacking to ensure the mounted directory has the
	// correct permissions set.
	err = vol.EnsureMountPath()
	if err != nil {
		return nil, nil, err
	}

	cleanup := revert.Clone().Fail // Clone before calling revert.Success() so we can return the Fail func.
	revert.Success()

	var postHook VolumePostHook
	if vol.volType != VolumeTypeCustom {
		// Leave volume mounted (as is needed during backup.yaml generation during latter parts of the
		// backup restoration process). Create a post hook function that will be called at the end of the
		// backup restore process to unmount the volume if needed.
		postHook = func(vol Volume) error {
			_, err = d.UnmountVolume(vol, false, progressReporter)
			if err != nil {
				return err
			}

			return nil
		}
	} else {
		// For custom volumes unmount now, there is no post hook as there is no backup.yaml to generate.
		_, err = d.UnmountVolume(vol.Volume, false, progressReporter)
		if err != nil {
			return nil, nil, err
		}
	}

	return postHook, cleanup, nil
}

// volumeDiskIsImageFile returns true if the volume's block disk is an image file located directly in the
// volume's mount path (e.g. root.img on dir/btrfs), rather than a driver-provided block device (e.g. /dev/vg/lv).
// Returns false if the driver does not support disk paths for the volume (e.g. filesystem volumes).
// Returns an error if the volume is not a block volume, or if there is a failure getting the volume disk path.
func volumeDiskIsImageFile(d Driver, vol Volume) (bool, error) {
	if !IsContentBlock(vol.contentType) {
		return false, fmt.Errorf("Cannot check disk format of non-block volume %q", vol.name)
	}

	diskPath, err := d.GetVolumeDiskPath(vol)
	if err != nil {
		return false, fmt.Errorf("Failed getting volume disk path: %w", err)
	}

	return filepath.Dir(diskPath) == vol.MountPath(), nil
}

// securityScanVolume runs [filesystem.SecurityScan] on the untrusted content of vol mounted at mountPath.
// For instance volumes and custom block volumes the metadata files (including the disk image file) are also
// checked for regularity, and for instance volumes the metadata area is checked with
// [filesystem.CheckInstanceMetadata] without removing anything, so that the content is never modified.
// Custom block volumes whose disk is not an image file in the mount path are skipped, as their content is
// never mounted on the host.
func securityScanVolume(d Driver, vol Volume, mountPath string) error {
	if vol.IsCustomBlock() {
		diskIsImageFile, err := volumeDiskIsImageFile(d, vol)
		if err != nil {
			return fmt.Errorf("Failed checking disk format: %w", err)
		}

		if !diskIsImageFile {
			return nil
		}
	}

	err := filesystem.SecurityScan(mountPath, vol.volType != VolumeTypeCustom || vol.IsCustomBlock())
	if err != nil {
		return err
	}

	if !vol.volType.IsInstance() {
		return nil
	}

	disallowed, err := filesystem.CheckInstanceMetadata(mountPath, vol.volType == VolumeTypeVM, false)
	if err != nil {
		return fmt.Errorf("Failed checking instance metadata: %w", err)
	}

	if len(disallowed) > 0 {
		return fmt.Errorf("Instance metadata contained disallowed entries: %v", disallowed)
	}

	return nil
}

// cleanFailedRefreshVolume handles untrusted content that may have been received into the existing filesystem
// volume vol before a refresh failed, as the volume is kept on failure. If rollback is not nil, it is called to
// return the volume to the snapshot that the refresh started from. Otherwise, or if that fails, device nodes and
// disallowed entries in the metadata area of instance volumes are removed. If they cannot all be removed, the
// volume is deleted so that its untrusted content cannot be used. Returns recvErr, wrapped with any cleanup error.
func cleanFailedRefreshVolume(d Driver, vol Volume, recvErr error, rollback func() error, progressReporter ioprogress.ProgressReporter) error {
	removeContent := func() error {
		return removeUntrustedContent(d, vol, progressReporter)
	}

	deleteVolume := func() error {
		return d.DeleteVolume(vol, progressReporter)
	}

	return cleanFailedRefresh(d.Logger(), vol.name, recvErr, rollback, removeContent, deleteVolume)
}

// cleanFailedRefresh runs rollback (if not nil), falling back to removeContent and then to deleteVolume.
func cleanFailedRefresh(l logger.Logger, volName string, recvErr error, rollback func() error, removeContent func() error, deleteVolume func() error) error {
	if rollback != nil {
		err := rollback()
		if err == nil {
			return recvErr
		}

		l.Warn("Failed rolling back received volume, removing untrusted content instead", logger.Ctx{"volName": volName, "err": err})
	}

	err := removeContent()
	if err == nil {
		return recvErr
	}

	deleteErr := deleteVolume()
	if deleteErr != nil {
		return fmt.Errorf("%w (failed removing untrusted content from received volume: %w; failed deleting received volume: %w)", recvErr, err, deleteErr)
	}

	return fmt.Errorf("%w (deleted received volume as its untrusted content could not be removed: %w)", recvErr, err)
}

// removeUntrustedContent removes device nodes from the filesystem volume vol, as well as disallowed entries in the
// metadata area of instance volumes. The volume is mounted for the duration of the removal.
func removeUntrustedContent(d Driver, vol Volume, progressReporter ioprogress.ProgressReporter) error {
	exists, err := d.HasVolume(vol)
	if err != nil {
		return fmt.Errorf("Failed checking if received volume exists: %w", err)
	}

	if !exists {
		return nil
	}

	return vol.MountTask(func(mountPath string, _ ioprogress.ProgressReporter) error {
		removed, err := filesystem.RemoveDeviceNodes(mountPath)
		if len(removed) > 0 {
			d.Logger().Warn("Removed device nodes from received volume", logger.Ctx{"volName": vol.name, "paths": removed})
		}

		if err != nil {
			return fmt.Errorf("Failed removing device nodes: %w", err)
		}

		if !vol.volType.IsInstance() {
			return nil
		}

		removed, err = filesystem.CheckInstanceMetadata(mountPath, vol.volType == VolumeTypeVM, true)
		if len(removed) > 0 {
			d.Logger().Warn("Removed disallowed instance metadata entries from received volume", logger.Ctx{"volName": vol.name, "paths": removed})
		}

		if err != nil {
			return fmt.Errorf("Failed removing disallowed instance metadata entries: %w", err)
		}

		return nil
	}, progressReporter)
}

// genericVFSCopyVolume copies a volume and its snapshots using a non-optimized method.
// initVolume is run against the main volume (not the snapshots) and is often used for quota initialization.
func genericVFSCopyVolume(d Driver, initVolume func(vol Volume) (revert.Hook, error), vol VolumeCopy, srcVol VolumeCopy, refreshSnapshots []string, refresh bool, allowInconsistent bool, progressReporter ioprogress.ProgressReporter) (revert.Hook, error) {
	if vol.contentType != srcVol.contentType {
		return nil, errors.New("Content type of source and target must be the same")
	}

	bwlimit := d.Config()["rsync.bwlimit"]

	var rsyncArgs []string

	if srcVol.IsVMBlock() {
		rsyncArgs = append(rsyncArgs, "--exclude", genericVolumeDiskFile)
	}

	revert := revert.New()
	defer revert.Fail()

	// Create the main volume if not refreshing.
	if !refresh {
		err := d.CreateVolume(vol.Volume, nil, progressReporter)
		if err != nil {
			return nil, err
		}

		revert.Add(func() { _ = d.DeleteVolume(vol.Volume, progressReporter) })
	}

	// Define function to send a filesystem volume.
	sendFSVol := func(srcPath string, targetPath string) error {
		d.Logger().Debug("Copying fileystem volume", logger.Ctx{"sourcePath": srcPath, "targetPath": targetPath, "bwlimit": bwlimit, "rsyncArgs": rsyncArgs})
		_, err := rsync.LocalCopy(srcPath, targetPath, bwlimit, true, rsyncArgs...)

		status, _ := shared.ExitStatus(err)
		if allowInconsistent && status == 24 {
			return nil
		}

		return err
	}

	// Define function to send a block volume.
	sendBlockVol := func(srcVol Volume, targetVol Volume) error {
		srcDevPath, err := d.GetVolumeDiskPath(srcVol)
		if err != nil {
			return err
		}

		targetDevPath, err := d.GetVolumeDiskPath(targetVol)
		if err != nil {
			return err
		}

		d.Logger().Debug("Copying block volume", logger.Ctx{"srcDevPath": srcDevPath, "targetPath": targetDevPath})
		err = copyDevice(srcDevPath, targetDevPath)
		if err != nil {
			return err
		}

		return nil
	}

	// Ensure the volume is mounted.
	err := vol.MountTask(func(targetMountPath string, progressReporter ioprogress.ProgressReporter) error {
		// If copying snapshots is indicated, check the source isn't itself a snapshot.
		if len(refreshSnapshots) > 0 && !srcVol.IsSnapshot() {
			for _, refreshSnapshot := range refreshSnapshots {
				found := false
				var srcSnapVol Volume
				for _, snapshot := range srcVol.Snapshots {
					_, snapshotName, _ := api.GetParentAndSnapshotName(snapshot.name)
					if snapshotName == refreshSnapshot {
						srcSnapVol = snapshot
						found = true
						break
					}
				}

				if !found {
					return fmt.Errorf("Source snapshot %q missing in volume's list", refreshSnapshot)
				}

				// Mount the source snapshot and copy it to the target main volume.
				// A snapshot will then be taken next so it is stored in the correct volume and
				// subsequent filesystem rsync transfers benefit from only transferring the files
				// that changed between snapshots.
				err := srcSnapVol.MountTask(func(srcMountPath string, progressReporter ioprogress.ProgressReporter) error {
					if srcSnapVol.contentType != ContentTypeBlock || srcSnapVol.volType != VolumeTypeCustom {
						err := sendFSVol(srcMountPath, targetMountPath)
						if err != nil {
							return err
						}
					}

					if srcSnapVol.IsVMBlock() || srcSnapVol.contentType == ContentTypeBlock && srcSnapVol.volType == VolumeTypeCustom {
						err := sendBlockVol(srcSnapVol, vol.Volume)
						if err != nil {
							return err
						}
					}

					return nil
				}, progressReporter)
				if err != nil {
					return err
				}

				found = false
				var snapVol Volume
				for _, snapshot := range vol.Snapshots {
					_, snapshotName, _ := api.GetParentAndSnapshotName(snapshot.name)
					if snapshotName == refreshSnapshot {
						snapVol = snapshot
						found = true
						break
					}
				}

				if !found {
					return fmt.Errorf("Snapshot %q missing in volume's list", refreshSnapshot)
				}

				// Create the snapshot itself.
				d.Logger().Debug("Creating snapshot", logger.Ctx{"volName": snapVol.Name()})
				err = d.CreateVolumeSnapshot(snapVol, progressReporter)
				if err != nil {
					return err
				}

				// Setup the revert.
				revert.Add(func() {
					_ = d.DeleteVolumeSnapshot(snapVol, progressReporter)
				})
			}
		}

		// Run volume-specific init logic.
		if initVolume != nil {
			_, err := initVolume(vol.Volume)
			if err != nil {
				return err
			}
		}

		// Copy source to destination (mounting each volume if needed).
		err := srcVol.MountTask(func(srcMountPath string, progressReporter ioprogress.ProgressReporter) error {
			if srcVol.contentType != ContentTypeBlock || srcVol.volType != VolumeTypeCustom {
				err := sendFSVol(srcMountPath, targetMountPath)
				if err != nil {
					return err
				}
			}

			if srcVol.IsVMBlock() || srcVol.contentType == ContentTypeBlock && srcVol.volType == VolumeTypeCustom {
				err := sendBlockVol(srcVol.Volume, vol.Volume)
				if err != nil {
					return err
				}
			}

			return nil
		}, progressReporter)
		if err != nil {
			return err
		}

		// Run EnsureMountPath after mounting and copying to ensure the mounted directory has the
		// correct permissions set.
		err = vol.EnsureMountPath()
		if err != nil {
			return err
		}

		return nil
	}, progressReporter)
	if err != nil {
		return nil, err
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, nil
}

// genericVFSListVolumes returns a list of LXD volumes in storage pool.
func genericVFSListVolumes(d Driver) ([]Volume, error) {
	var vols []Volume
	poolName := d.Name()
	poolConfig := d.Config()
	poolMountPath := GetPoolMountPath(poolName)

	for _, volType := range d.Info().VolumeTypes {
		if len(BaseDirectories[volType].Paths) < 1 {
			return nil, fmt.Errorf("Cannot get base directory name for volume type %q", volType)
		}

		volTypePath := filepath.Join(poolMountPath, BaseDirectories[volType].Paths[0])
		ents, err := os.ReadDir(volTypePath)
		if err != nil {
			return nil, fmt.Errorf("Failed listing directory %q for volume type %q: %w", volTypePath, volType, err)
		}

		for _, ent := range ents {
			volName := ent.Name()

			contentType := ContentTypeFS
			if volType == VolumeTypeVM {
				contentType = ContentTypeBlock
			} else if volType == VolumeTypeCustom && shared.PathExists(filepath.Join(volTypePath, volName, genericVolumeDiskFile)) {
				if strings.HasSuffix(ent.Name(), genericISOVolumeSuffix) {
					contentType = ContentTypeISO
					volName = strings.TrimSuffix(volName, genericISOVolumeSuffix)
				} else {
					contentType = ContentTypeBlock
				}
			}

			vols = append(vols, NewVolume(d, poolName, volType, contentType, volName, make(map[string]string), poolConfig))
		}
	}

	return vols, nil
}

type getVolumePathFunc func(Volume, bool) (string, revert.Hook, error)
type volumeUnmapFunc func(vol Volume) error

// activateTask runs task with the block device of the volume mapped through getDevicePath but not
// mounted, and unmaps it once task returns. A volume that is already mapped is refused.
func activateTask(vol Volume, getDevicePath getVolumePathFunc, task func(devPath string) error) error {
	if (vol.volType != VolumeTypeVM && vol.volType != VolumeTypeCustom) || vol.contentType != ContentTypeBlock {
		return ErrNotSupported
	}

	unlock, err := vol.MountLock()
	if err != nil {
		return err
	}

	defer unlock()

	// Check if the device is already mapped (but don't map if not).
	// The lookup fails when the volume is not mapped. Return any other failure.
	devPath, _, err := getDevicePath(vol, false)
	if err != nil && !errors.Is(err, block.ErrDeviceNotFound) && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	if devPath != "" && shared.PathExists(devPath) {
		return api.StatusErrorf(http.StatusConflict, "Volume is already active")
	}

	volDevPath, cleanup, err := getDevicePath(vol, true)
	if err != nil {
		return err
	}

	defer cleanup()

	return task(volDevPath)
}

// mountVolume mounts a volume and increments ref counter. Please use unmountVolume() helper when done with the volume.
func mountVolume(d Driver, vol Volume, getDevicePath getVolumePathFunc, progressReporter ioprogress.ProgressReporter) error {
	unlock, err := vol.MountLock()
	if err != nil {
		return err
	}

	defer unlock()

	revert := revert.New()
	defer revert.Fail()

	// Activate volume if needed.
	volDevPath, cleanup, err := getDevicePath(vol, !vol.MountInUse())
	if err != nil {
		return err
	}

	revert.Add(cleanup)

	switch vol.contentType {
	case ContentTypeFS:
		mountPath := vol.MountPath()
		if !filesystem.IsMountPoint(mountPath) {
			err = vol.EnsureMountPath()
			if err != nil {
				return err
			}

			fsType := vol.ConfigBlockFilesystem()

			if vol.mountFilesystemProbe {
				fsType, err = block.DiskFSType(volDevPath)
				if err != nil {
					return fmt.Errorf("Failed probing filesystem: %w", err)
				}
			}

			mountFlags, mountOptions := filesystem.ResolveMountOptions(strings.Split(vol.ConfigBlockMountOptions(), ","))
			err = TryMount(context.TODO(), volDevPath, mountPath, fsType, mountFlags, mountOptions)
			if err != nil {
				return err
			}

			d.Logger().Debug("Mounted volume", logger.Ctx{"volName": vol.name, "dev": volDevPath, "path": mountPath, "options": mountOptions})
		}

	case ContentTypeBlock:
		// For VMs, mount the filesystem volume.
		if vol.IsVMBlock() {
			fsVol := vol.NewVMBlockFilesystemVolume()
			err := d.MountVolume(fsVol, progressReporter)
			if err != nil {
				return err
			}
		}
	}

	vol.MountRefCountIncrement() // From here on it is up to caller to call unmountVolume() when done.
	revert.Success()
	return nil
}

func unmountVolume(d Driver, vol Volume, keepBlockDev bool, getDevicePath getVolumePathFunc, unmapVolume volumeUnmapFunc, progressReporter ioprogress.ProgressReporter) (bool, error) {
	l := d.Logger().AddContext(logger.Ctx{"volName": vol.name})
	unlock, err := vol.MountLock()
	if err != nil {
		return false, err
	}

	defer unlock()

	ourUnmount := false
	mountPath := vol.MountPath()
	refCount := vol.MountRefCountDecrement()

	// Attempt to unmount the volume.
	if vol.contentType == ContentTypeFS && filesystem.IsMountPoint(mountPath) {
		if refCount > 0 {
			l.Debug("Skipping unmount as in use", logger.Ctx{"refCount": refCount})
			return false, ErrInUse
		}

		err := TryUnmount(mountPath, unix.MNT_DETACH)
		if err != nil {
			return false, err
		}

		l.Debug("Unmounted volume", logger.Ctx{"path": mountPath, "keepBlockDev": keepBlockDev})

		// Attempt to unmap.
		if !keepBlockDev {
			err = unmapVolume(vol)
			if err != nil {
				return false, err
			}
		}

		ourUnmount = true
	} else if IsContentBlock(vol.contentType) {
		// For VMs, unmount the filesystem volume.
		if vol.IsVMBlock() {
			fsVol := vol.NewVMBlockFilesystemVolume()
			ourUnmount, err = d.UnmountVolume(fsVol, false, progressReporter)
			if err != nil {
				return false, err
			}
		}

		if !keepBlockDev {
			// Check if device is currently mapped (but don't map if not).
			devPath, _, _ := getDevicePath(vol, false)
			if devPath != "" && shared.PathExists(devPath) {
				if refCount > 0 {
					l.Debug("Skipping unmount as in use", logger.Ctx{"refCount": refCount})
					return false, ErrInUse
				}

				// Attempt to unmap.
				err := unmapVolume(vol)
				if err != nil {
					return false, err
				}

				ourUnmount = true
			}
		}
	}

	return ourUnmount, nil
}
