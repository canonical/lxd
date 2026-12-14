package drivers

import (
	"context"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
	log "gopkg.in/inconshreveable/log15.v2"

	"github.com/canonical/lxd/lxd/archive"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/revert"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/instancewriter"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osroot"
)

// genericVolumeBlockExtension extension used for generic block volume disk files.
const genericVolumeBlockExtension = "img"

// genericVolumeDiskFile used to indicate the file name used for block volume disk files.
const genericVolumeDiskFile = "root.img"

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
func genericVFSRenameVolume(d Driver, vol Volume, newVolName string, op *operations.Operation) error {
	if vol.IsSnapshot() {
		return fmt.Errorf("Volume must not be a snapshot")
	}

	revert := revert.New()
	defer revert.Fail()

	// Rename the volume itself.
	srcVolumePath := GetVolumeMountPath(d.Name(), vol.volType, vol.name)
	dstVolumePath := GetVolumeMountPath(d.Name(), vol.volType, newVolName)

	if shared.PathExists(srcVolumePath) {
		err := os.Rename(srcVolumePath, dstVolumePath)
		if err != nil {
			return errors.Wrapf(err, "Failed to rename %q to %q", srcVolumePath, dstVolumePath)
		}
		revert.Add(func() { os.Rename(dstVolumePath, srcVolumePath) })
	}

	// And if present, the snapshots too.
	srcSnapshotDir := GetVolumeSnapshotDir(d.Name(), vol.volType, vol.name)
	dstSnapshotDir := GetVolumeSnapshotDir(d.Name(), vol.volType, newVolName)

	if shared.PathExists(srcSnapshotDir) {
		err := os.Rename(srcSnapshotDir, dstSnapshotDir)
		if err != nil {
			return errors.Wrapf(err, "Failed to rename %q to %q", srcSnapshotDir, dstSnapshotDir)
		}
		revert.Add(func() { os.Rename(dstSnapshotDir, srcSnapshotDir) })
	}

	revert.Success()
	return nil
}

// genericVFSVolumeSnapshots is a generic VolumeSnapshots implementation for VFS-only drivers.
func genericVFSVolumeSnapshots(d Driver, vol Volume, op *operations.Operation) ([]string, error) {
	snapshotDir := GetVolumeSnapshotDir(d.Name(), vol.volType, vol.name)
	snapshots := []string{}

	ents, err := ioutil.ReadDir(snapshotDir)
	if err != nil {
		// If the snapshots directory doesn't exist, there are no snapshots.
		if os.IsNotExist(err) {
			return snapshots, nil
		}

		return nil, errors.Wrapf(err, "Failed to list directory %q", snapshotDir)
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
func genericVFSRenameVolumeSnapshot(d Driver, snapVol Volume, newSnapshotName string, op *operations.Operation) error {
	if !snapVol.IsSnapshot() {
		return fmt.Errorf("Volume must be a snapshot")
	}

	parentName, _, _ := shared.InstanceGetParentAndSnapshotName(snapVol.name)
	oldPath := snapVol.MountPath()
	newPath := GetVolumeMountPath(d.Name(), snapVol.volType, GetSnapshotVolumeName(parentName, newSnapshotName))

	if shared.PathExists(oldPath) {
		err := os.Rename(oldPath, newPath)
		if err != nil {
			return errors.Wrapf(err, "Failed to rename %q to %q", oldPath, newPath)
		}
	}

	return nil
}

// genericVFSMigrateVolume is a generic MigrateVolume implementation for VFS-only drivers.
func genericVFSMigrateVolume(d Driver, s *state.State, vol Volume, conn io.ReadWriteCloser, volSrcArgs *migration.VolumeSourceArgs, op *operations.Operation) error {
	bwlimit := d.Config()["rsync.bwlimit"]
	var rsyncArgs []string

	// For VM volumes, exclude the generic root disk image file from being transferred via rsync, as it will
	// be transferred later using a different method.
	if vol.IsVMBlock() {
		if volSrcArgs.MigrationType.FSType != migration.MigrationFSType_BLOCK_AND_RSYNC {
			return ErrNotSupported
		}

		rsyncArgs = []string{"--exclude", genericVolumeDiskFile}
	} else if vol.contentType == ContentTypeBlock && volSrcArgs.MigrationType.FSType != migration.MigrationFSType_BLOCK_AND_RSYNC || vol.contentType == ContentTypeFS && volSrcArgs.MigrationType.FSType != migration.MigrationFSType_RSYNC {
		return ErrNotSupported
	}

	// Define function to send a filesystem volume.
	sendFSVol := func(vol Volume, conn io.ReadWriteCloser, mountPath string) error {
		var wrapper *ioprogress.ProgressTracker
		if volSrcArgs.TrackProgress {
			wrapper = migration.ProgressTracker(op, "fs_progress", vol.name)
		}

		path := shared.AddSlash(mountPath)

		d.Logger().Debug("Sending filesystem volume", log.Ctx{"volName": vol.name, "path": path, "bwlimit": bwlimit, "rsyncArgs": rsyncArgs})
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
		defer conn.Close()

		var wrapper *ioprogress.ProgressTracker
		if volSrcArgs.TrackProgress {
			wrapper = migration.ProgressTracker(op, "block_progress", vol.name)
		}

		path, err := d.GetVolumeDiskPath(vol)
		if err != nil {
			return errors.Wrapf(err, "Error getting VM block volume disk path")
		}

		from, err := os.Open(path)
		if err != nil {
			return errors.Wrapf(err, "Error opening file for reading %q", path)
		}
		defer from.Close()

		// Setup progress tracker.
		fromPipe := io.ReadCloser(from)
		if wrapper != nil {
			fromPipe = &ioprogress.ProgressReader{
				ReadCloser: fromPipe,
				Tracker:    wrapper,
			}
		}

		d.Logger().Debug("Sending block volume", log.Ctx{"volName": vol.name, "path": path})
		_, err = io.Copy(conn, fromPipe)
		if err != nil {
			return errors.Wrapf(err, "Error copying %q to migration connection", path)
		}

		return nil
	}

	// Send all snapshots to target.
	for _, snapName := range volSrcArgs.Snapshots {
		snapshot, err := vol.NewSnapshot(snapName)
		if err != nil {
			return err
		}

		// Send snapshot to target (ensure local snapshot volume is mounted if needed).
		err = snapshot.MountTask(func(mountPath string, op *operations.Operation) error {
			if vol.contentType != ContentTypeBlock || vol.volType != VolumeTypeCustom {
				err := sendFSVol(snapshot, conn, mountPath)
				if err != nil {
					return err
				}
			}

			if vol.IsVMBlock() || vol.contentType == ContentTypeBlock && vol.volType == VolumeTypeCustom {
				err = sendBlockVol(snapshot, conn)
				if err != nil {
					return err
				}
			}

			return nil
		}, op)
		if err != nil {
			return err
		}
	}

	// Send volume to target (ensure local volume is mounted if needed).
	return vol.MountTask(func(mountPath string, op *operations.Operation) error {
		if vol.contentType != ContentTypeBlock || vol.volType != VolumeTypeCustom {
			err := sendFSVol(vol, conn, mountPath)
			if err != nil {
				return err
			}
		}

		if vol.IsVMBlock() || vol.contentType == ContentTypeBlock && vol.volType == VolumeTypeCustom {
			err := sendBlockVol(vol, conn)
			if err != nil {
				return err
			}
		}

		return nil
	}, op)
}

// protectRsyncRefresh saves the destination before an in-place receive. Call finish after
// unmounting the volume and reverting any snapshots created from the incoming stream.
func protectRsyncRefresh(d Driver, vol Volume, incomingSnapshots []string, op *operations.Operation) (func(error) error, error) {
	id := uuid.NewString()
	name, err := d.rsyncRefreshSnapshotName(vol, incomingSnapshots, id)
	if err != nil {
		return nil, err
	}

	snapshot, err := vol.NewSnapshot(name)
	if err != nil {
		return nil, err
	}

	err = d.CreateVolumeSnapshot(snapshot, op)
	if err != nil {
		return nil, fmt.Errorf("Failed saving volume before refresh: %w", err)
	}

	return func(receiveErr error) error {
		if receiveErr != nil {
			err := d.RestoreVolume(vol, name, op)
			if err != nil {
				// Keep the snapshot for recovery if the driver could not restore it.
				return fmt.Errorf("%w (failed restoring pre-refresh snapshot %q: %v)", receiveErr, snapshot.name, err)
			}
		}

		err := d.DeleteVolumeSnapshot(snapshot, op)
		if err != nil {
			d.Logger().Warn("Failed deleting pre-refresh snapshot", log.Ctx{"snapshot": snapshot.name, "err": err})
		}

		return receiveErr
	}, nil
}

// genericVFSCreateVolumeFromMigration receives a volume and its snapshots over a non-optimized method.
// initVolume is run against the main volume (not the snapshots) and is often used for quota initialization.
func genericVFSCreateVolumeFromMigration(d Driver, initVolume func(vol Volume) (func(), error), vol Volume, conn io.ReadWriteCloser, volTargetArgs migration.VolumeTargetArgs, preFiller *VolumeFiller, op *operations.Operation) (retErr error) {
	// Check migration transport type matches volume type.
	if vol.contentType == ContentTypeBlock {
		if volTargetArgs.MigrationType.FSType != migration.MigrationFSType_BLOCK_AND_RSYNC {
			return ErrNotSupported
		}
	} else if volTargetArgs.MigrationType.FSType != migration.MigrationFSType_RSYNC {
		return ErrNotSupported
	}

	if volTargetArgs.Refresh && (vol.contentType == ContentTypeFS || vol.IsVMBlock()) {
		finish, err := protectRsyncRefresh(d, vol, volTargetArgs.Snapshots, op)
		if err != nil {
			return err
		}

		defer func() { retErr = finish(retErr) }()
	}

	revert := revert.New()
	defer revert.Fail()

	// Create the main volume if not refreshing.
	if !volTargetArgs.Refresh {
		err := d.CreateVolume(vol, preFiller, op)
		if err != nil {
			return err
		}

		revert.Add(func() { d.DeleteVolume(vol, op) })
	}

	recvFSVol := func(volName string, conn io.ReadWriteCloser, mountPath string) error {
		path := shared.AddSlash(mountPath)
		var wrapper *ioprogress.ProgressTracker
		if volTargetArgs.TrackProgress {
			wrapper = migration.ProgressTracker(op, "fs_progress", volName)
		}

		d.Logger().Debug("Receiving filesystem volume", log.Ctx{"volName": volName, "path": path})
		err := rsync.Recv(path, conn, wrapper, volTargetArgs.MigrationType.Features)
		if err != nil {
			return err
		}

		return filesystem.SanitizeReceivedVolume(mountPath, vol.Type() != VolumeTypeCustom)
	}

	recvBlockVol := func(volName string, conn io.ReadWriteCloser, path string, diskIsImageFile bool) error {
		var wrapper *ioprogress.ProgressTracker
		if volTargetArgs.TrackProgress {
			wrapper = migration.ProgressTracker(op, "block_progress", volName)
		}

		var to *os.File
		var err error

		if !diskIsImageFile {
			// Driver-provided device path (e.g. /dev/vg/lv), not derived from volume content.
			to, err = os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
			if err != nil {
				return errors.Wrapf(err, "Error opening file for writing %q", path)
			}
		} else {
			// Image file inside the volume, which may contain untrusted received content.
			// Open confined to the volume mount path and without following symlinks.
			root, err := osroot.OpenRoot(vol.MountPath())
			if err != nil {
				return errors.Wrapf(err, "Error opening file for writing %q", path)
			}

			to, err = filesystem.OpenRegularFileInRoot(root, filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0644)
			_ = root.Close()
			if err != nil {
				return errors.Wrapf(err, "Error opening file for writing %q", path)
			}
		}

		defer to.Close()

		// Setup progress tracker.
		fromPipe := io.ReadCloser(conn)
		if wrapper != nil {
			fromPipe = &ioprogress.ProgressReader{
				ReadCloser: fromPipe,
				Tracker:    wrapper,
			}
		}

		d.Logger().Debug("Receiving block volume", log.Ctx{"volName": volName, "path": path})
		_, err = io.Copy(to, fromPipe)
		if err != nil {
			return errors.Wrapf(err, "Error copying from migration connection to %q", path)
		}

		return nil
	}

	// Ensure the volume is mounted.
	err := vol.MountTask(func(mountPath string, op *operations.Operation) error {
		var err error

		// Setup paths to the main volume. We will receive each snapshot to these paths and then create
		// a snapshot of the main volume for each one.
		pathBlock := ""
		diskIsImageFile := false

		if vol.IsVMBlock() || vol.contentType == ContentTypeBlock && vol.volType == VolumeTypeCustom {
			pathBlock, err = d.GetVolumeDiskPath(vol)
			if err != nil {
				return errors.Wrapf(err, "Error getting VM block volume disk path")
			}

			diskIsImageFile, err = volumeDiskIsImageFile(d, vol)
			if err != nil {
				return fmt.Errorf("Failed checking disk format: %w", err)
			}
		}

		// Snapshots are sent first by the sender, so create these first.
		for _, snapName := range volTargetArgs.Snapshots {
			fullSnapshotName := GetSnapshotVolumeName(vol.name, snapName)
			snapVol := NewVolume(d, d.Name(), vol.volType, vol.contentType, fullSnapshotName, vol.config, vol.poolConfig)

			if snapVol.contentType != ContentTypeBlock || snapVol.volType != VolumeTypeCustom { // Receive the filesystem snapshot first (as it is sent first).
				err = recvFSVol(snapVol.name, conn, mountPath)
				if err != nil {
					return err
				}
			}

			// Receive the block snapshot next (if needed).
			if vol.IsVMBlock() || vol.contentType == ContentTypeBlock && vol.volType == VolumeTypeCustom {
				err = recvBlockVol(snapVol.name, conn, pathBlock, diskIsImageFile)
				if err != nil {
					return err
				}
			}

			// Create the snapshot itself.
			d.Logger().Debug("Creating snapshot", log.Ctx{"volName": snapVol.Name()})
			err = d.CreateVolumeSnapshot(snapVol, op)
			if err != nil {
				return err
			}

			// Setup the revert.
			revert.Add(func() {
				d.DeleteVolumeSnapshot(snapVol, op)
			})
		}

		// Run volume-specific init logic.
		if initVolume != nil {
			_, err := initVolume(vol)
			if err != nil {
				return err
			}
		}

		if vol.contentType != ContentTypeBlock || vol.volType != VolumeTypeCustom {
			// Receive main volume.
			err = recvFSVol(vol.name, conn, mountPath)
			if err != nil {
				return err
			}
		}

		// Receive the final main volume sync if needed.
		if volTargetArgs.Live && (vol.contentType != ContentTypeBlock || vol.volType != VolumeTypeCustom) {
			d.Logger().Debug("Starting main volume final sync", log.Ctx{"volName": vol.name, "path": shared.AddSlash(mountPath)})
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
		if vol.IsVMBlock() || vol.contentType == ContentTypeBlock && vol.volType == VolumeTypeCustom {
			err = recvBlockVol(vol.name, conn, pathBlock, diskIsImageFile)
			if err != nil {
				return err
			}
		}

		return nil
	}, op)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// genericVFSHasVolume is a generic HasVolume implementation for VFS-only drivers.
func genericVFSHasVolume(vol Volume) bool {
	if shared.PathExists(vol.MountPath()) {
		return true
	}

	return false
}

// genericVFSGetVolumeDiskPath is a generic GetVolumeDiskPath implementation for VFS-only drivers.
func genericVFSGetVolumeDiskPath(vol Volume) (string, error) {
	if vol.contentType != ContentTypeBlock {
		return "", ErrNotSupported
	}

	return filepath.Join(vol.MountPath(), genericVolumeDiskFile), nil
}

// genericVFSBackupVolume is a generic BackupVolume implementation for VFS-only drivers.
func genericVFSBackupVolume(d Driver, vol Volume, tarWriter *instancewriter.InstanceTarWriter, snapshots []string, op *operations.Operation) error {
	if len(snapshots) > 0 {
		// Check requested snapshot match those in storage.
		err := vol.SnapshotsMatch(snapshots, op)
		if err != nil {
			return err
		}
	}

	// Define a function that can copy a volume into the backup target location.
	backupVolume := func(v Volume, prefix string) error {
		return v.MountTask(func(mountPath string, op *operations.Operation) error {
			// Reset hard link cache as we are copying a new volume (instance or snapshot).
			tarWriter.ResetHardLinkMap()

			if v.contentType == ContentTypeBlock {
				blockPath, err := d.GetVolumeDiskPath(v)
				if err != nil {
					errMsg := "Error getting VM block volume disk path"
					if vol.volType == VolumeTypeCustom {
						errMsg = "Error getting custom block volume disk path"
					}

					return errors.Wrapf(err, errMsg)
				}

				var from *os.File
				var blockDiskSize int64
				var exclude []string // Files to exclude from filesystem volume backup.

				if filepath.Dir(blockPath) != mountPath {
					// Driver-provided device path (e.g. /dev/vg/lv), not derived from volume content.
					// Get size of disk block device for tarball header.
					blockDiskSize, err = BlockDiskSizeBytes(blockPath)
					if err != nil {
						return errors.Wrapf(err, "Error getting block device size %q", blockPath)
					}

					from, err = os.Open(blockPath)
					if err != nil {
						return errors.Wrapf(err, "Error opening file for reading %q", blockPath)
					}
				} else {
					// Image file inside the volume, which may contain untrusted content.
					// Open confined to the volume mount path and ensure it is a regular file.
					root, err := osroot.OpenRoot(mountPath)
					if err != nil {
						return errors.Wrapf(err, "Error opening file for reading %q", blockPath)
					}

					from, err = filesystem.OpenRegularFileInRoot(root, filepath.Base(blockPath), os.O_RDONLY|unix.O_NOFOLLOW, 0)
					_ = root.Close()
					if err != nil {
						return errors.Wrapf(err, "Error opening file for reading %q", blockPath)
					}

					fileInfo, err := from.Stat()
					if err != nil {
						_ = from.Close()
						return errors.Wrapf(err, "Error getting file size %q", blockPath)
					}

					blockDiskSize = fileInfo.Size()

					// Exclude the volume root disk file from the filesystem volume backup.
					// We will read it as a block file later instead.
					exclude = append(exclude, blockPath)
				}

				defer func() { _ = from.Close() }()

				if v.IsVMBlock() {
					logMsg := "Copying virtual machine config volume"

					volRoot, err := osroot.OpenRoot(mountPath)
					if err != nil {
						return err
					}

					defer func() { _ = volRoot.Close() }()

					d.Logger().Debug(logMsg, log.Ctx{"sourcePath": mountPath, "prefix": prefix})
					err = filepath.Walk(mountPath, func(srcPath string, fi os.FileInfo, err error) error {
						if err != nil {
							return err
						}

						// Skip any exluded files.
						if shared.StringHasPrefix(srcPath, exclude...) {
							return nil
						}

						relPath, err := filepath.Rel(mountPath, srcPath)
						if err != nil {
							return err
						}

						name := filepath.Join(prefix, strings.TrimPrefix(srcPath, mountPath))
						err = tarWriter.WriteFileInRoot(name, volRoot, relPath, false)
						if err != nil {
							return errors.Wrapf(err, "Error adding %q as %q to tarball", srcPath, name)
						}

						return nil
					})
					if err != nil {
						return err
					}
				}

				name := fmt.Sprintf("%s.%s", prefix, genericVolumeBlockExtension)

				logMsg := "Copying virtual machine block volume"
				if vol.volType == VolumeTypeCustom {
					logMsg = "Copying custom block volume"
				}

				d.Logger().Debug(logMsg, log.Ctx{"sourcePath": blockPath, "file": name, "size": blockDiskSize})

				fi := instancewriter.FileInfo{
					FileName:    name,
					FileSize:    blockDiskSize,
					FileMode:    0600,
					FileModTime: time.Now(),
				}

				err = tarWriter.WriteFileFromReader(from, &fi)
				if err != nil {
					return errors.Wrapf(err, "Error copying %q as %q to tarball", blockPath, name)
				}
			} else {
				logMsg := "Copying container filesystem volume"
				if vol.volType == VolumeTypeCustom {
					logMsg = "Copying custom filesystem volume"
				}

				d.Logger().Debug(logMsg, log.Ctx{"sourcePath": mountPath, "prefix": prefix})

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

				volRoot, err := osroot.OpenRoot(mountPath)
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

						return errors.Wrapf(err, "Error walking file during export: %q", srcPath)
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
						return errors.Wrapf(err, "Error adding %q as %q to tarball", srcPath, name)
					}

					return nil
				})
			}

			return nil
		}, op)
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
			prefix := filepath.Join(snapshotsPrefix, snapName)
			snapVol, err := vol.NewSnapshot(snapName)
			if err != nil {
				return err
			}

			err = backupVolume(snapVol, prefix)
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

	err := backupVolume(vol, prefix)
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
func genericVFSBackupUnpack(d Driver, sysOS *sys.OS, vol Volume, snapshots []string, srcData io.ReadSeeker, op *operations.Operation) (VolumePostHook, revert.Hook, error) {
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
			return errors.Wrapf(err, "Error clearing volume before unpack")
		}

		// Unpack the filesystem parts of the volume (for containers and custom filesystem volumes that is
		// the respective root filesystem data or volume itself, and for VMs that is the config volume).
		// Custom block volumes do not have a filesystem component to their volumes.
		if !vol.IsCustomBlock() {
			// Prepare tar arguments.
			srcParts := strings.Split(srcPrefix, string(os.PathSeparator))
			args := append(append([]string(nil), tarArgs...), "-")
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
				// and so strip-components flag works fine.
				args = append(args, "--no-overwrite-dir", fmt.Sprintf("--strip-components=%d", len(srcParts)))
			}

			// Pass the directory to unpack after the end-of-options marker.
			args = append(args, "--", srcPrefix)

			// Extract filesystem volume.
			d.Logger().Debug(fmt.Sprintf("Unpacking %s filesystem volume", volTypeName), log.Ctx{"source": srcPrefix, "target": mountPath, "args": args})
			_, err = srcData.Seek(0, io.SeekStart)
			if err != nil {
				return err
			}

			f, err := os.Open(mountPath)
			if err != nil {
				return err
			}

			defer f.Close()

			var allowedCmds []string
			if len(unpacker) > 0 {
				allowedCmds = append(allowedCmds, unpacker[0])
			}

			err = archive.ExtractWithFds(sysOS, "tar", args, allowedCmds, "", io.NopCloser(r), f)
			if err != nil {
				return errors.Wrapf(err, "Error starting unpack")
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
			targetPath, err := d.GetVolumeDiskPath(vol)
			if err != nil {
				return err
			}

			srcFile := fmt.Sprintf("%s.%s", srcPrefix, genericVolumeBlockExtension)

			tr, cancelFunc, err := archive.CompressedTarReader(sysOS, context.Background(), r, unpacker, "")
			if err != nil {
				return err
			}
			defer cancelFunc()

			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break // End of archive.
				}
				if err != nil {
					return err
				}

				if hdr.Name == srcFile {
					var allowUnsafeResize bool

					// Open block file (use O_CREATE to support drivers that use image files).
					var to *os.File

					if !diskIsImageFile {
						// Driver-provided device path (e.g. /dev/vg/lv), not derived from volume content.
						to, err = os.OpenFile(targetPath, os.O_WRONLY, 0)
						if err != nil {
							return errors.Wrapf(err, "Error opening file for writing %q", targetPath)
						}

						defer to.Close()
					} else {
						// Image file inside the volume, which may contain untrusted unpacked content.
						// Open confined to the volume mount path. Truncation happens after the file type check.
						root, err := osroot.OpenRoot(vol.MountPath())
						if err != nil {
							return errors.Wrapf(err, "Error opening file for writing %q", targetPath)
						}

						to, err = filesystem.OpenRegularFileInRoot(root, filepath.Base(targetPath), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0644)
						_ = root.Close()
						if err != nil {
							return errors.Wrapf(err, "Error opening file for writing %q", targetPath)
						}

						defer to.Close()
					}

					// Restore original size of volume from raw block backup file size.
					d.Logger().Debug("Setting volume size from source", log.Ctx{"source": srcFile, "target": targetPath, "size": hdr.Size})

					// Allow potentially destructive resize of volume as we are going to be
					// overwriting it entirely anyway. This allows shrinking of block volumes.
					allowUnsafeResize = true
					err = d.SetVolumeQuota(vol, fmt.Sprintf("%d", hdr.Size), allowUnsafeResize, op)
					if err != nil {
						return err
					}

					logMsg := "Unpacking virtual machine block volume"
					if vol.volType == VolumeTypeCustom {
						logMsg = "Unpacking custom block volume"
					}

					d.Logger().Debug(logMsg, log.Ctx{"source": srcFile, "target": targetPath})
					_, err = io.Copy(to, tr)
					if err != nil {
						return err
					}

					cancelFunc()
					return nil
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
			diskIsImageFile, err = volumeDiskIsImageFile(d, vol)
			if err != nil {
				return fmt.Errorf("Failed checking disk format: %w", err)
			}
		}

		err := extractVolume(r, tarArgs, unpacker, srcPrefix, mountPath, diskIsImageFile)
		if err != nil {
			return err
		}

		// Perform security scan on unpacked content.
		return securityScanVolume(d, vol, mountPath)
	}

	revert := revert.New()
	defer revert.Fail()

	// Find the compression algorithm used for backup source data.
	srcData.Seek(0, 0)
	tarArgs, _, unpacker, err := shared.DetectCompressionFile(srcData)
	if err != nil {
		return nil, nil, err
	}

	if d.HasVolume(vol) {
		return nil, nil, fmt.Errorf("Cannot restore volume, already exists on target")
	}

	// Create new empty volume.
	err = d.CreateVolume(vol, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	revert.Add(func() { d.DeleteVolume(vol, op) })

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
		err = vol.MountTask(func(mountPath string, op *operations.Operation) error {
			backupSnapshotPrefix := fmt.Sprintf("%s/%s", backupSnapshotsPrefix, snapName)
			return unpackVolume(srcData, tarArgs, unpacker, backupSnapshotPrefix, mountPath)
		}, op)
		if err != nil {
			return nil, nil, err
		}

		snapVol, err := vol.NewSnapshot(snapName)
		if err != nil {
			return nil, nil, err
		}

		d.Logger().Debug("Creating volume snapshot", log.Ctx{"snapshotName": snapVol.Name()})
		err = d.CreateVolumeSnapshot(snapVol, op)
		if err != nil {
			return nil, nil, err
		}
		revert.Add(func() { d.DeleteVolumeSnapshot(snapVol, op) })
	}

	err = d.MountVolume(vol, op)
	if err != nil {
		return nil, nil, err
	}
	revert.Add(func() { d.UnmountVolume(vol, false, op) })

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

	revertExternal := revert.Clone() // Clone before calling revert.Success() so we can return the Fail func.
	revert.Success()

	var postHook VolumePostHook
	if vol.volType != VolumeTypeCustom {
		// Leave volume mounted (as is needed during backup.yaml generation during latter parts of the
		// backup restoration process). Create a post hook function that will be called at the end of the
		// backup restore process to unmount the volume if needed.
		postHook = func(vol Volume) error {
			_, err = d.UnmountVolume(vol, false, op)
			if err != nil {
				return err
			}

			return nil
		}
	} else {
		// For custom volumes unmount now, there is no post hook as there is no backup.yaml to generate.
		d.UnmountVolume(vol, false, op)
	}

	return postHook, revertExternal.Fail, nil
}

// volumeDiskIsImageFile returns true if the volume's block disk is an image file located directly in the
// volume's mount path (e.g. root.img on dir/btrfs), rather than a driver-provided block device (e.g. /dev/vg/lv).
// Returns false if the driver does not support disk paths for the volume (e.g. filesystem volumes).
// Returns an error if the volume is not a block volume, or if there is a failure getting the volume disk path.
func volumeDiskIsImageFile(d Driver, vol Volume) (bool, error) {
	if vol.contentType != ContentTypeBlock {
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

	disallowed, err := filesystem.CheckInstanceMetadata(mountPath, false)
	if err != nil {
		return fmt.Errorf("Failed checking instance metadata: %w", err)
	}

	if len(disallowed) > 0 {
		return fmt.Errorf("Instance metadata contained disallowed entries: %v", disallowed)
	}

	return nil
}

// genericVFSCopyVolume copies a volume and its snapshots using a non-optimized method.
// initVolume is run against the main volume (not the snapshots) and is often used for quota initialization.
func genericVFSCopyVolume(d Driver, initVolume func(vol Volume) (func(), error), vol Volume, srcVol Volume, srcSnapshots []Volume, refresh bool, op *operations.Operation) error {
	if vol.contentType != srcVol.contentType {
		return fmt.Errorf("Content type of source and target must be the same")
	}

	bwlimit := d.Config()["rsync.bwlimit"]

	revert := revert.New()
	defer revert.Fail()

	// Create the main volume if not refreshing.
	if !refresh {
		err := d.CreateVolume(vol, nil, op)
		if err != nil {
			return err
		}

		revert.Add(func() { d.DeleteVolume(vol, op) })
	}

	// Ensure the volume is mounted.
	err := vol.MountTask(func(mountPath string, op *operations.Operation) error {
		// If copying snapshots is indicated, check the source isn't itself a snapshot.
		if len(srcSnapshots) > 0 && !srcVol.IsSnapshot() {
			for _, srcSnapshot := range srcSnapshots {
				_, snapName, _ := shared.InstanceGetParentAndSnapshotName(srcSnapshot.name)

				// Mount the source snapshot.
				err := srcSnapshot.MountTask(func(srcMountPath string, op *operations.Operation) error {
					// Copy the snapshot.
					_, err := rsync.LocalCopy(srcMountPath, mountPath, bwlimit, true)
					if err != nil {
						return err
					}

					if srcSnapshot.IsVMBlock() {
						srcDevPath, err := d.GetVolumeDiskPath(srcSnapshot)
						if err != nil {
							return err
						}

						targetDevPath, err := d.GetVolumeDiskPath(vol)
						if err != nil {
							return err
						}

						err = copyDevice(srcDevPath, targetDevPath)
						if err != nil {
							return err
						}
					}

					return nil
				}, op)
				if err != nil {
					return err
				}

				fullSnapName := GetSnapshotVolumeName(vol.name, snapName)
				snapVol := NewVolume(d, d.Name(), vol.volType, vol.contentType, fullSnapName, vol.config, vol.poolConfig)

				// Create the snapshot itself.
				d.Logger().Debug("Creating snapshot", log.Ctx{"volName": snapVol.Name()})
				err = d.CreateVolumeSnapshot(snapVol, op)
				if err != nil {
					return err
				}

				// Setup the revert.
				revert.Add(func() {
					d.DeleteVolumeSnapshot(snapVol, op)
				})
			}
		}

		// Run volume-specific init logic.
		if initVolume != nil {
			_, err := initVolume(vol)
			if err != nil {
				return err
			}
		}

		// Copy source to destination (mounting each volume if needed).
		err := srcVol.MountTask(func(srcMountPath string, op *operations.Operation) error {
			_, err := rsync.LocalCopy(srcMountPath, mountPath, bwlimit, true)
			if err != nil {
				return err
			}

			if srcVol.IsVMBlock() {
				srcDevPath, err := d.GetVolumeDiskPath(srcVol)
				if err != nil {
					return err
				}

				targetDevPath, err := d.GetVolumeDiskPath(vol)
				if err != nil {
					return err
				}

				err = copyDevice(srcDevPath, targetDevPath)
				if err != nil {
					return err
				}
			}

			return nil
		}, op)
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
	}, op)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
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
			return nil, errors.Wrapf(err, "Failed to list directory %q for volume type %q", volTypePath, volType)
		}

		for _, ent := range ents {
			contentType := ContentTypeFS
			if volType == VolumeTypeVM {
				contentType = ContentTypeBlock
			} else if volType == VolumeTypeCustom && shared.PathExists(filepath.Join(volTypePath, ent.Name(), genericVolumeDiskFile)) {
				contentType = ContentTypeBlock
			}

			vols = append(vols, NewVolume(d, poolName, volType, contentType, ent.Name(), make(map[string]string), poolConfig))
		}
	}

	return vols, nil
}
