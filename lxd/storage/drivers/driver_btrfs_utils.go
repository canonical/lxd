package drivers

import (
	"bytes"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v2"

	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/revert"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
)

// Errors
var errBtrfsNoQuota = fmt.Errorf("Quotas disabled on filesystem")
var errBtrfsNoQGroup = fmt.Errorf("Unable to find quota group")

// btrfsIoctlReceivedSubvolArgs matches struct btrfs_ioctl_received_subvol_args.
type btrfsIoctlReceivedSubvolArgs struct {
	uuid [16]byte
	_    [23]uint64 // stransid, rtransid, stime, rtime, flags and reserved.
}

// clearReceivedUUID clears the "Received UUID" field on the open subvolume, which must be writable, using ioctl.
func clearReceivedUUID(f *os.File) error {
	args := btrfsIoctlReceivedSubvolArgs{}

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), ioctlBtrfsSetReceivedSubvol, uintptr(unsafe.Pointer(&args)))
	if errno != 0 {
		return fmt.Errorf("Failed setting received UUID: %w", unix.Errno(errno))
	}

	return nil
}

func (d *btrfs) getMountOptions() string {
	// Allow overriding the default options.
	if d.config["btrfs.mount_options"] != "" {
		return d.config["btrfs.mount_options"]
	}

	return "user_subvol_rm_allowed"
}

func (d *btrfs) isSubvolume(path string) bool {
	// Stat the path.
	fs := unix.Stat_t{}
	err := unix.Lstat(path, &fs)
	if err != nil {
		return false
	}

	// Check if BTRFS_FIRST_FREE_OBJECTID is the inode number.
	if fs.Ino != 256 {
		return false
	}

	return true
}

func (d *btrfs) getSubvolumes(path string) ([]string, error) {
	result := []string{}

	// Make sure the path has a trailing slash.
	if !strings.HasSuffix(path, "/") {
		path = path + "/"
	}

	// Walk through the entire tree looking for subvolumes.
	err := filepath.Walk(path, func(fpath string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Ignore the base path.
		if strings.TrimRight(fpath, "/") == strings.TrimRight(path, "/") {
			return nil
		}

		// Subvolumes can only be directories.
		if !fi.IsDir() {
			return nil
		}

		// Check if a subvolume.
		if d.isSubvolume(fpath) {
			result = append(result, strings.TrimPrefix(fpath, path))
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// btrfsIoctlVolArgs matches struct btrfs_ioctl_vol_args.
type btrfsIoctlVolArgs struct {
	fd   int64
	name [4088]byte
}

// btrfsIoctlVolArgsV2 matches struct btrfs_ioctl_vol_args_v2.
type btrfsIoctlVolArgsV2 struct {
	fd   int64
	_    [6]uint64 // transid, flags, size/qgroup_inherit and unused.
	name [4040]byte
}

// openVolumeDir opens the directory at subPath inside the volume at rootPath without following symlinks
// or leaving the volume. The content of a volume can be changed by its user at any time, so subPath must
// not be resolved again as a path string once it has been checked.
func openVolumeDir(rootPath string, subPath string) (*os.File, error) {
	if subPath != "." && !isLocalPath(subPath) {
		return nil, fmt.Errorf("Subvolume path %q must be within the volume", subPath)
	}

	rootFd, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening volume path %q: %w", rootPath, err)
	}

	defer func() { _ = unix.Close(rootFd) }()

	fd, err := openBeneath(rootFd, subPath, unix.O_RDONLY|unix.O_DIRECTORY, true)
	if err != nil {
		return nil, fmt.Errorf("Failed opening subvolume path %q: %w", filepath.Join(rootPath, subPath), err)
	}

	return os.NewFile(uintptr(fd), filepath.Join(rootPath, subPath)), nil
}

// snapshotNestedSubvolume creates a snapshot of the subvolume at subPath inside the volume at path, at the
// same location inside the volume at dest. Both locations are reached without following symlinks.
func (d *btrfs) snapshotNestedSubvolume(path string, dest string, subPath string) error {
	src, err := openVolumeDir(path, subPath)
	if err != nil {
		return err
	}

	defer func() { _ = src.Close() }()

	destParent, err := openVolumeDir(dest, filepath.Dir(subPath))
	if err != nil {
		return err
	}

	defer func() { _ = destParent.Close() }()

	name := filepath.Base(subPath)

	// Clear the empty directory left in place of the nested subvolume by the parent snapshot.
	_ = unix.Unlinkat(int(destParent.Fd()), name, unix.AT_REMOVEDIR)

	// Use the ioctl as "btrfs subvolume snapshot" would resolve both paths again.
	args := btrfsIoctlVolArgsV2{fd: int64(src.Fd())}
	copy(args.name[:len(args.name)-1], name)

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, destParent.Fd(), ioctlBtrfsSnapCreateV2, uintptr(unsafe.Pointer(&args)))
	if errno != 0 {
		return fmt.Errorf("Failed creating snapshot of %q at %q: %w", src.Name(), filepath.Join(dest, subPath), unix.Errno(errno))
	}

	return nil
}

// deleteNestedSubvolume deletes the subvolume at subPath inside the volume at rootPath without following
// symlinks.
func (d *btrfs) deleteNestedSubvolume(rootPath string, subPath string) error {
	subVol, err := openVolumeDir(rootPath, subPath)
	if err != nil {
		return err
	}

	defer func() { _ = subVol.Close() }()

	parent, err := openVolumeDir(rootPath, filepath.Dir(subPath))
	if err != nil {
		return err
	}

	defer func() { _ = parent.Close() }()

	// Attempt (but don't fail on) to delete any qgroup on the subvolume.
	// The btrfs command reaches the subvolume through the file descriptor held by this process.
	fdPath := "/proc/" + strconv.Itoa(os.Getpid()) + "/fd/" + strconv.Itoa(int(subVol.Fd()))
	qgroup, _, err := d.getQGroup(fdPath)
	if err == nil {
		_, _ = shared.RunCommand("btrfs", "qgroup", "destroy", qgroup, fdPath)
	}

	// Temporarily change ownership & mode to help with nesting.
	_ = subVol.Chmod(0700)
	_ = subVol.Chown(0, 0)

	// Use the ioctl as "btrfs subvolume delete" would resolve the path again.
	args := btrfsIoctlVolArgs{}
	copy(args.name[:len(args.name)-1], filepath.Base(subPath))

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, parent.Fd(), ioctlBtrfsSnapDestroy, uintptr(unsafe.Pointer(&args)))
	if errno != 0 {
		return unix.Errno(errno)
	}

	return nil
}

// setNestedSubvolumeReadonlyProperty sets the readonly property on the subvolume at subPath inside the volume
// at rootPath without following symlinks.
func (d *btrfs) setNestedSubvolumeReadonlyProperty(rootPath string, subPath string, readonly bool) error {
	// Silently ignore requests when running in a user namespace (see setSubvolumeReadonlyProperty).
	if d.state.OS.RunningInUserNS {
		return nil
	}

	// Accept both relative paths and the absolute paths stored in BTRFSSubVolume, where "/" is the volume itself.
	relPath := strings.TrimPrefix(subPath, string(filepath.Separator))
	if relPath == "" {
		relPath = "."
	}

	subVol, err := openVolumeDir(rootPath, relPath)
	if err != nil {
		return err
	}

	defer func() { _ = subVol.Close() }()

	return setSubvolumeFileReadonly(subVol, readonly)
}

// setSubvolumeFileReadonly sets the readonly property on the open subvolume. Use the ioctls as
// "btrfs property set" would resolve the path again. Callers must skip this when running in a user namespace
// (see setSubvolumeReadonlyProperty).
func setSubvolumeFileReadonly(subVol *os.File, readonly bool) error {
	var flags uint64
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), ioctlBtrfsSubvolGetflags, uintptr(unsafe.Pointer(&flags)))
	if errno != 0 {
		return fmt.Errorf("Failed getting flags of subvolume %q: %w", subVol.Name(), unix.Errno(errno))
	}

	wasReadonly := flags&btrfsSubvolRdonly != 0
	if wasReadonly == readonly {
		return nil
	}

	flags ^= btrfsSubvolRdonly

	_, _, errno = unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), ioctlBtrfsSubvolSetflags, uintptr(unsafe.Pointer(&flags)))
	if errno != 0 {
		return fmt.Errorf("Failed setting readonly property on subvolume %q: %w", subVol.Name(), unix.Errno(errno))
	}

	// Like "btrfs property set -f", clear the received UUID of a subvolume made writable, as it would
	// otherwise wrongly mark its changed content as matching the sent subvolume for incremental sends.
	if wasReadonly {
		err := clearReceivedUUID(subVol)
		if err != nil {
			return err
		}
	}

	return nil
}

// isNestedSubvolumeReadonly checks whether the subvolume at subPath inside the volume at rootPath is
// read-only without following symlinks.
func isNestedSubvolumeReadonly(rootPath string, subPath string) bool {
	subVol, err := openVolumeDir(rootPath, subPath)
	if err != nil {
		return false
	}

	defer func() { _ = subVol.Close() }()

	var flags uint64
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), ioctlBtrfsSubvolGetflags, uintptr(unsafe.Pointer(&flags)))
	if errno != 0 {
		return false
	}

	return flags&btrfsSubvolRdonly != 0
}

// checkNestedSubvolume checks without following symlinks that the BTRFSSubVolume path subPath, where "/" is
// the volume itself, is a subvolume inside the volume at rootPath. It returns the path relative to rootPath.
func checkNestedSubvolume(rootPath string, subPath string) (string, error) {
	relPath := strings.TrimPrefix(subPath, string(filepath.Separator))
	if relPath == "" {
		relPath = "."
	}

	subVol, err := openVolumeDir(rootPath, relPath)
	if err != nil {
		return "", err
	}

	defer func() { _ = subVol.Close() }()

	stat := unix.Stat_t{}
	err = unix.Fstat(int(subVol.Fd()), &stat)
	if err != nil {
		return "", fmt.Errorf("Failed getting info of %q: %w", subVol.Name(), err)
	}

	// Check if BTRFS_FIRST_FREE_OBJECTID is the inode number. As openVolumeDir does not cross mounts, the
	// subvolume is on the same btrfs filesystem as rootPath.
	if stat.Ino != 256 {
		return "", fmt.Errorf("Path %q is not a btrfs subvolume", subVol.Name())
	}

	return relPath, nil
}

// snapshotSubvolume creates a snapshot of the specified path at the dest supplied. If recursion is true and
// sub volumes are found below the path then they are created at the relative location in dest.
func (d *btrfs) snapshotSubvolume(path string, dest string, recursion bool) error {
	// Single subvolume deletion.
	snapshot := func(path string, dest string) error {
		_, err := shared.RunCommand("btrfs", "subvolume", "snapshot", path, dest)
		if err != nil {
			return err
		}

		return nil
	}

	// First snapshot the root.
	err := snapshot(path, dest)
	if err != nil {
		return err
	}

	// Now snapshot all subvolumes of the root.
	if recursion {
		// Get the subvolumes list.
		subSubVols, err := d.getSubvolumes(path)
		if err != nil {
			return err
		}
		sort.Sort(sort.StringSlice(subSubVols))

		for _, subSubVol := range subSubVols {
			err := d.snapshotNestedSubvolume(path, dest, subSubVol)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (d *btrfs) deleteSubvolume(rootPath string, recursion bool) error {
	// Single subvolume deletion.
	destroy := func(path string) error {
		// Attempt (but don't fail on) to delete any qgroup on the subvolume.
		qgroup, _, err := d.getQGroup(path)
		if err == nil {
			shared.RunCommand("btrfs", "qgroup", "destroy", qgroup, path)
		}

		// Temporarily change ownership & mode to help with nesting.
		os.Chmod(path, 0700)
		os.Chown(path, 0, 0)

		// Delete the subvolume itself.
		_, err = shared.RunCommand("btrfs", "subvolume", "delete", path)

		return err
	}

	err := d.setSubvolumeReadonlyProperty(rootPath, false)
	if err != nil {
		return errors.Wrapf(err, "Failed setting subvolume writable %q", rootPath)
	}

	// Attempt to delete the root subvol itself (short path).
	err = destroy(rootPath)
	if err == nil {
		return nil
	}

	// Delete subsubvols.
	if recursion {
		// Get the subvolumes list.
		subSubVols, err := d.getSubvolumes(rootPath)
		if err != nil {
			return err
		}

		// Perform a first pass and ensure all sub volumes are writable.
		sort.Sort(sort.StringSlice(subSubVols))
		for _, subSubVol := range subSubVols {
			subSubVolPath := filepath.Join(rootPath, subSubVol)
			err = d.setNestedSubvolumeReadonlyProperty(rootPath, subSubVol, false)
			if err != nil {
				return errors.Wrapf(err, "Failed setting subvolume writable %q", subSubVolPath)
			}
		}

		// Perform a second pass to delete subvolumes.
		sort.Sort(sort.Reverse(sort.StringSlice(subSubVols)))
		for _, subSubVol := range subSubVols {
			subSubVolPath := filepath.Join(rootPath, subSubVol)
			err := d.deleteNestedSubvolume(rootPath, subSubVol)
			if err != nil {
				return errors.Wrapf(err, "Failed deleting subvolume %q", subSubVolPath)
			}
		}
	}

	// Delete the root subvol itself.
	err = destroy(rootPath)
	if err != nil {
		return errors.Wrapf(err, "Failed deleting subvolume %q", rootPath)
	}

	return nil
}

func (d *btrfs) getQGroup(path string) (string, int64, error) {
	// Try to get the qgroup details.
	output, err := shared.RunCommand("btrfs", "qgroup", "show", "-e", "-f", "--raw", path)
	if err != nil {
		return "", -1, errBtrfsNoQuota
	}

	// Parse to extract the qgroup identifier.
	var qgroup string
	usage := int64(-1)
	for _, line := range strings.Split(output, "\n") {
		if line == "" || strings.HasPrefix(line, "qgroupid") || strings.HasPrefix(line, "---") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) != 4 {
			continue
		}

		qgroup = fields[0]
		val, err := strconv.ParseInt(fields[2], 10, 64)
		if err == nil {
			usage = val
		}

		break
	}

	if qgroup == "" {
		return "", -1, errBtrfsNoQGroup
	}

	return qgroup, usage, nil
}

func (d *btrfs) sendSubvolume(path string, parent string, conn io.ReadWriteCloser, tracker *ioprogress.ProgressTracker) error {
	// Assemble btrfs send command.
	args := []string{"send"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	args = append(args, path)
	cmd := exec.Command("btrfs", args...)

	// Setup AppArmor confinement for the btrfs command.
	cleanup, err := apparmor.BtrfsWrapper(d.state.OS, cmd, path, "", GetPoolMountPath(d.name))
	if err != nil {
		return err
	}

	defer cleanup()

	// Prepare stdout/stderr.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	// Setup progress tracker.
	stdoutPipe := stdout
	if tracker != nil {
		stdoutPipe = &ioprogress.ProgressReader{
			ReadCloser: stdout,
			Tracker:    tracker,
		}
	}

	// Forward any output on stdout.
	chStdoutPipe := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, stdoutPipe)
		chStdoutPipe <- err
		conn.Close()
		cmd.Process.Kill() // This closes stderr.
	}()

	// Run the command.
	err = cmd.Start()
	if err != nil {
		return err
	}

	// Read any error.
	output, err := ioutil.ReadAll(stderr)
	if err != nil {
		logger.Errorf("Problem reading btrfs send stderr: %s", err)
	}

	// Handle errors.
	errs := []error{}
	chStdoutPipeErr := <-chStdoutPipe

	err = cmd.Wait()
	if err != nil {
		errs = append(errs, err)

		if chStdoutPipeErr != nil {
			errs = append(errs, chStdoutPipeErr)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("Btrfs send failed: %v (%s)", errs, string(output))
	}

	return nil
}

// setSubvolumeReadonlyProperty sets the readonly property on the subvolume to true or false.
func (d *btrfs) setSubvolumeReadonlyProperty(path string, readonly bool) error {
	// Silently ignore requests to set subvolume readonly property if running in a user namespace as we won't
	// be able to change it if it is readonly already, and making it readonly will mean we cannot undo it.
	if d.state.OS.RunningInUserNS {
		return nil
	}

	args := []string{"property", "set"}
	if btrfsPropertyForce {
		args = append(args, "-f")
	}
	args = append(args, "-ts", path, "ro", fmt.Sprintf("%t", readonly))

	_, err := shared.RunCommand("btrfs", args...)
	return err
}

// BTRFSSubVolume is the structure used to store information about a subvolume.
// Note: This is used by both migration and backup subsystems so do not modify without considering both!
type BTRFSSubVolume struct {
	Path     string `json:"path" yaml:"path"`         // Path inside the volume where the subvolume belongs (so / is the top of the volume tree).
	Snapshot string `json:"snapshot" yaml:"snapshot"` // Snapshot name the subvolume belongs to.
	Readonly bool   `json:"readonly" yaml:"readonly"` // Is the sub volume read only or not.
}

// getSubvolumesMetaData retrieves subvolume meta data with paths relative to the root volume.
// The first item in the returned list is the root subvolume itself.
func (d *btrfs) getSubvolumesMetaData(vol Volume) ([]BTRFSSubVolume, error) {
	var subVols []BTRFSSubVolume

	snapName := ""
	if vol.IsSnapshot() {
		_, snapName, _ = shared.InstanceGetParentAndSnapshotName(vol.name)
	}

	// Add main root volume to subvolumes list first.
	subVols = append(subVols, BTRFSSubVolume{
		Snapshot: snapName,
		Path:     string(filepath.Separator),
		Readonly: BTRFSSubVolumeIsRo(vol.MountPath()),
	})

	// Find any subvolumes in volume.
	subVolPaths, err := d.getSubvolumes(vol.MountPath())
	if err != nil {
		return nil, err
	}
	sort.Sort(sort.StringSlice(subVolPaths))

	// Add any subvolumes under the root subvolume with relative path to root.
	for _, subVolPath := range subVolPaths {
		subVols = append(subVols, BTRFSSubVolume{
			Snapshot: snapName,
			Path:     fmt.Sprintf("%s%s", string(filepath.Separator), subVolPath),
			Readonly: isNestedSubvolumeReadonly(vol.MountPath(), subVolPath),
		})
	}

	return subVols, nil
}

// BTRFSMetaDataHeader is the meta data header about the volumes being sent/stored.
// Note: This is used by both migration and backup subsystems so do not modify without considering both!
type BTRFSMetaDataHeader struct {
	Subvolumes []BTRFSSubVolume `json:"subvolumes" yaml:"subvolumes"` // Sub volumes inside the volume (including the top level ones).
}

// restorationHeader scans the volume and any specified snapshots, returning a header containing subvolume metadata
// for use in restoring a volume and its snapshots onto another system. The metadata returned represents how the
// subvolumes should be restored, not necessarily how they are on disk now. Most of the time this is the same,
// however in circumstances where the volume being scanned is itself a snapshot, the returned metadata will
// not report the volume as readonly or as being a snapshot, as the expectation is that this volume will be
// restored on the target system as a normal volume and not a snapshot.
func (d *btrfs) restorationHeader(vol Volume, snapshots []string) (*BTRFSMetaDataHeader, error) {
	var migrationHeader BTRFSMetaDataHeader

	// Add snapshots to volumes list.
	for _, snapName := range snapshots {
		snapVol, _ := vol.NewSnapshot(snapName)

		// Add snapshot root volume to volumes list.
		subVols, err := d.getSubvolumesMetaData(snapVol)
		if err != nil {
			return nil, err
		}

		migrationHeader.Subvolumes = append(migrationHeader.Subvolumes, subVols...)
	}

	// Add main root volume to volumes list.
	subVols, err := d.getSubvolumesMetaData(vol)
	if err != nil {
		return nil, err
	}

	// If vol is a snapshot itself, we force the volume as writable (even if it isn't on disk) and remove the
	// snapshot name indicator as the expectation is that this volume is going to be restored on the target
	// system as a normal (non-snapshot) writable volume.
	if vol.IsSnapshot() {
		subVols[0].Readonly = false
		for i := range subVols {
			subVols[i].Snapshot = ""
		}
	}

	migrationHeader.Subvolumes = append(migrationHeader.Subvolumes, subVols...)
	return &migrationHeader, nil
}

// isLocalPath reports whether a volume relative path stays within the volume it belongs to. It
// stands in for filepath.IsLocal, which this Go version does not provide.
func isLocalPath(path string) bool {
	if path == "" || filepath.IsAbs(path) {
		return false
	}

	cleaned := filepath.Clean(path)

	return cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, ".."+string(filepath.Separator))
}

// validateSubVolumeHeader rejects a metadata header whose subvolume paths or snapshot names could
// escape the parent volume.
func (d *btrfs) validateSubVolumeHeader(header BTRFSMetaDataHeader, expectedSnapshots []string) error {
	for _, subVol := range header.Subvolumes {
		if subVol.Snapshot != "" {
			err := instancetype.ValidSnapName(subVol.Snapshot)
			if err != nil {
				return errors.Wrapf(err, "Invalid subvolume snapshot name %q", subVol.Snapshot)
			}

			// ValidSnapName accepts ".", which filepath.Clean collapses to the parent snapshot
			// directory.
			if subVol.Snapshot == "." {
				return fmt.Errorf("Invalid subvolume snapshot name %q", subVol.Snapshot)
			}

			if expectedSnapshots != nil && !shared.StringInSlice(subVol.Snapshot, expectedSnapshots) {
				return fmt.Errorf("Subvolume snapshot %q does not belong to the volume", subVol.Snapshot)
			}
		}

		if subVol.Path == string(filepath.Separator) {
			// The volume top ("/") is always in bounds.
			continue
		}

		if !isLocalPath(strings.TrimPrefix(subVol.Path, string(filepath.Separator))) {
			return fmt.Errorf("Subvolume path %q must be within the volume", subVol.Path)
		}
	}

	return nil
}

// resolveSubvolumeDest resolves subVolPath within the volume rooted at volRoot to a destination
// path that cannot escape the volume via a symlink in the restored content, which a lexical check
// on the header path cannot catch. Each path component is opened with O_NOFOLLOW, so a symlink
// anywhere in the path is refused rather than followed. The returned path is valid until closer
// is called.
func (d *btrfs) resolveSubvolumeDest(volRoot string, subVolPath string) (string, func(), error) {
	rel := strings.TrimPrefix(subVolPath, string(filepath.Separator))
	if rel == "" {
		// The destination is the volume root itself, whose parent is the trusted pool directory.
		return volRoot, func() {}, nil
	}

	rel = filepath.Clean(rel)

	parentFd, err := unix.Open(volRoot, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", nil, errors.Wrapf(err, "Failed opening volume root %q", volRoot)
	}

	dir := filepath.Dir(rel)
	if dir != "." {
		for _, name := range strings.Split(dir, string(filepath.Separator)) {
			nextFd, err := unix.Openat(parentFd, name, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			unix.Close(parentFd)
			if err != nil {
				return "", nil, errors.Wrapf(err, "Failed resolving subvolume path %q within volume %q", subVolPath, volRoot)
			}

			parentFd = nextFd
		}
	}

	// Address the final component through the verified parent fd rather than re-walking the path.
	dest := filepath.Join("/proc/self/fd", strconv.Itoa(parentFd), filepath.Base(rel))
	closer := func() { unix.Close(parentFd) }

	return dest, closer, nil
}

// instanceRootfsSubvolumePath returns the path of the nested subvolume at subVolPath within an instance volume
// relative to the instance root filesystem, or false if the subvolume is not within it.
func instanceRootfsSubvolumePath(subVolPath string) (string, bool) {
	cleanPath := filepath.Clean(subVolPath)
	if cleanPath == "/rootfs" {
		return string(filepath.Separator), true
	}

	if !strings.HasPrefix(cleanPath, "/rootfs/") {
		return "", false
	}

	return string(filepath.Separator) + strings.TrimPrefix(cleanPath, "/rootfs/"), true
}

// loadOptimizedBackupHeader extracts optimized backup header from a given ReadSeeker.
// Snapshot names in the header are validated against expectedSnapshots.
func (d *btrfs) loadOptimizedBackupHeader(r io.ReadSeeker, expectedSnapshots []string) (*BTRFSMetaDataHeader, error) {
	header := BTRFSMetaDataHeader{}

	// Extract.
	tr, cancelFunc, err := backup.TarReader(r, d.state.OS)
	if err != nil {
		return nil, err
	}
	defer cancelFunc()

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break // End of archive.
		}
		if err != nil {
			return nil, errors.Wrapf(err, "Error reading backup file for optimized backup header file")
		}

		if hdr.Name == "backup/optimized_header.yaml" {
			err = yaml.NewDecoder(shared.MaxBytesReader(tr, shared.MaxYAMLFileBytes)).Decode(&header)
			if err != nil {
				return nil, errors.Wrapf(err, "Error parsing optimized backup header file")
			}

			// Defend against path traversal attacks.
			err = d.validateSubVolumeHeader(header, expectedSnapshots)
			if err != nil {
				return nil, err
			}

			return &header, nil
		}
	}

	return nil, fmt.Errorf("Optimized backup header file not found")
}

// receiveSubVolume receives a subvolume from an io.Reader into the receivePath, then checks that it is a subvolume
// and returns the path to the received subvolume.
func (d *btrfs) receiveSubVolume(r io.Reader, receivePath string) (string, error) {
	// Check target path is empty before receive.
	files, err := ioutil.ReadDir(receivePath)
	if err != nil {
		return "", errors.Wrapf(err, "Failed listing contents of %q", receivePath)
	}
	if len(files) > 0 {
		return "", fmt.Errorf("Target path is not empty %q", receivePath)
	}

	// -C confines the receive process to receivePath using chroot, as an extra layer of
	// confinement on top of the AppArmor profile applied below.
	args := []string{"receive", "-e", "-C", receivePath}

	cmd := exec.Command("btrfs", args...)
	cmd.Stdin = r
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	// The pool's mount point still needs to be granted to the AppArmor profile since btrfs
	// receive scans the filesystem (including reading /proc/self/mounts) to auto-detect the
	// mount point and to find the parent subvolume for incremental receives.
	poolMountPath := GetPoolMountPath(d.name)

	// Setup AppArmor confinement for the btrfs command.
	cleanup, err := apparmor.BtrfsWrapper(d.state.OS, cmd, "", receivePath, poolMountPath)
	if err != nil {
		return "", err
	}

	defer cleanup()

	err = cmd.Run()
	if err != nil {
		err := shared.RunError{
			Msg:    fmt.Sprintf("Failed to run: btrfs %s: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String())),
			Stdout: stdout.String(),
			Stderr: stderr.String(),
			Err:    err,
		}

		return "", err
	}

	// Check contents of target path is expected after receive.
	files, err = ioutil.ReadDir(receivePath)
	if err != nil {
		return "", errors.Wrapf(err, "Failed listing contents of %q", receivePath)
	}

	if len(files) != 1 {
		return "", fmt.Errorf("Unpack target path contains %d files, expected 1 file after unpack", len(files))
	}

	subVolPath := filepath.Join(receivePath, files[0].Name())

	// The stream is only confined to receivePath, so what it left there may not be a subvolume.
	err = d.checkReceivedSubvolume(subVolPath)
	if err != nil {
		return "", err
	}

	return subVolPath, nil
}

// openSubvolumeBeneath opens path, which must be beneath rootPath, without following any symlink
// and checks that it is the root of a btrfs subvolume.
func openSubvolumeBeneath(rootPath string, path string) (*os.File, error) {
	relPath, err := filepath.Rel(rootPath, path)
	if err != nil || !isLocalPath(relPath) {
		return nil, fmt.Errorf("Path %q is not beneath %q", path, rootPath)
	}

	root, err := os.OpenFile(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening %q: %w", rootPath, err)
	}

	defer func() { _ = root.Close() }()

	fd, err := openBeneath(int(root.Fd()), relPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, false)
	if err != nil {
		return nil, fmt.Errorf("Failed opening subvolume %q: %w", path, err)
	}

	f := os.NewFile(uintptr(fd), path)

	var statfs unix.Statfs_t
	err = unix.Fstatfs(fd, &statfs)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("Failed getting filesystem info of %q: %w", path, err)
	}

	fsType, err := filesystem.FSTypeToName(int32(statfs.Type))
	if err != nil || fsType != "btrfs" {
		_ = f.Close()
		return nil, fmt.Errorf("Path %q is not on a btrfs filesystem", path)
	}

	var stat unix.Stat_t
	err = unix.Fstat(fd, &stat)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("Failed getting info of %q: %w", path, err)
	}

	// BTRFS_FIRST_FREE_OBJECTID is the inode number of the root directory of every subvolume.
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Ino != 256 {
		_ = f.Close()
		return nil, fmt.Errorf("Path %q is not a btrfs subvolume", path)
	}

	return f, nil
}

// openReceivedSubvolume opens path, which must be a subvolume of the pool, without following any symlink.
func (d *btrfs) openReceivedSubvolume(path string) (*os.File, error) {
	f, err := openSubvolumeBeneath(GetPoolMountPath(d.name), path)
	if err != nil {
		return nil, fmt.Errorf("Invalid received subvolume: %w", err)
	}

	return f, nil
}

// checkReceivedSubvolume checks that path is a subvolume of the pool reached without following any symlink.
func (d *btrfs) checkReceivedSubvolume(path string) error {
	f, err := d.openReceivedSubvolume(path)
	if err != nil {
		return err
	}

	return f.Close()
}

// prepareReceivedSubvolume opens the received subvolume at path and makes it writable before it is moved to
// its final location. If resetRoot is true, it also resets its owner and mode to those of a newly created
// instance volume, so that the stream cannot expose the instance's content to host users. Later streams may
// have replaced path or a directory leading to it, so it is checked again, and the returned file must be used
// rather than resolving path again.
func (d *btrfs) prepareReceivedSubvolume(path string, resetRoot bool) (*os.File, error) {
	f, err := d.openReceivedSubvolume(path)
	if err != nil {
		return nil, err
	}

	revert := revert.New()
	defer revert.Fail()

	revert.Add(func() { _ = f.Close() })

	// Silently ignore requests when running in a user namespace (see setSubvolumeReadonlyProperty).
	if !d.state.OS.RunningInUserNS {
		err = setSubvolumeFileReadonly(f, false)
		if err != nil {
			return nil, err
		}
	}

	if resetRoot {
		err = f.Chown(0, 0)
		if err != nil {
			return nil, fmt.Errorf("Failed chowning received subvolume %q: %w", path, err)
		}

		err = f.Chmod(0100)
		if err != nil {
			return nil, fmt.Errorf("Failed chmoding received subvolume %q: %w", path, err)
		}
	}

	revert.Success()

	return f, nil
}

// checkMovedSubvolume checks that the subvolume now at dest is the open subvolume f. Every btrfs
// subvolume has its own device number, so it identifies the subvolume.
func checkMovedSubvolume(f *os.File, dest string) error {
	var expected unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &expected)
	if err != nil {
		return fmt.Errorf("Failed getting info of %q: %w", f.Name(), err)
	}

	var actual unix.Stat_t
	err = unix.Lstat(dest, &actual)
	if err != nil {
		return fmt.Errorf("Failed getting info of %q: %w", dest, err)
	}

	if actual.Dev != expected.Dev || actual.Ino != expected.Ino {
		return fmt.Errorf("Subvolume moved to %q is not the received subvolume %q", dest, f.Name())
	}

	return nil
}
