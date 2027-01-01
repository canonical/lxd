package drivers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v2"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/linux"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

// Errors.
var errBtrfsNoQuota = errors.New("Quotas disabled on filesystem")
var errBtrfsNoQGroup = errors.New("Cannot find quota group")

// btrfsISOVolSuffix suffix used for iso content type volumes.
const btrfsISOVolSuffix = ".iso"

// btrfsIoctlReceivedSubvolArgs matches struct btrfs_ioctl_received_subvol_args.
type btrfsIoctlReceivedSubvolArgs struct {
	uuid [16]byte
	_    [22]uint64 // padding
}

// setReceivedUUID sets the "Received UUID" field on the open subvolume using ioctl.
func setReceivedUUID(f *os.File, UUID string) error {
	args := btrfsIoctlReceivedSubvolArgs{}

	strUUID, err := uuid.Parse(UUID)
	if err != nil {
		return fmt.Errorf("Failed parsing UUID: %w", err)
	}

	binUUID, err := strUUID.MarshalBinary()
	if err != nil {
		return fmt.Errorf("Failed converting UUID: %w", err)
	}

	copy(args.uuid[:], binUUID)

	return setReceivedSubvol(f, &args)
}

// clearReceivedUUID clears the "Received UUID" field on the open subvolume using ioctl.
func clearReceivedUUID(f *os.File) error {
	return setReceivedSubvol(f, &btrfsIoctlReceivedSubvolArgs{})
}

// setReceivedSubvol calls BTRFS_IOC_SET_RECEIVED_SUBVOL on the open subvolume, which must be writable.
func setReceivedSubvol(f *os.File, args *btrfsIoctlReceivedSubvolArgs) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), linux.IoctlBtrfsSetReceivedSubvol, uintptr(unsafe.Pointer(args)))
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

// isSubvolume checks if the path is a btrfs subvolume. It first checks the filesystem type, then checks if BTRFS_FIRST_FREE_OBJECTID (256)
// is the inode number. Both checks are required because a non-btrfs filesystem can also use inode 256.
func (d *btrfs) isSubvolume(path string) bool {
	// A non-Btrfs filesystem can also use inode 256.
	statfs := unix.Statfs_t{}
	err := unix.Statfs(path, &statfs)
	if err != nil {
		return false
	}

	fsType, err := filesystem.FSTypeToName(int32(statfs.Type))
	if err != nil || fsType != "btrfs" {
		return false
	}

	// Stat the path.
	fs := unix.Stat_t{}
	err = unix.Lstat(path, &fs)
	if err != nil {
		return false
	}

	// Check if BTRFS_FIRST_FREE_OBJECTID is the inode number.
	if fs.Ino != 256 {
		return false
	}

	return true
}

func (d *btrfs) hasSubvolumes(path string) (bool, error) {
	var stdout strings.Builder

	err := shared.RunCommandWithFds(d.state.ShutdownCtx, nil, &stdout, "btrfs", "subvolume", "list", "-o", path)
	if err != nil {
		return false, err
	}

	return stdout.Len() > 0, nil
}

func (d *btrfs) getSubvolumes(path string) ([]string, error) {
	// Make sure the path has a trailing slash.
	if !strings.HasSuffix(path, "/") {
		path = path + "/"
	}

	poolMountPath := GetPoolMountPath(d.name)
	if !strings.HasPrefix(path, poolMountPath+"/") {
		return nil, fmt.Errorf("%q is outside pool mount path %q", path, poolMountPath)
	}

	var result []string

	if d.state.OS.RunningInUserNS {
		// If using BTRFS in a nested container we cannot use "btrfs subvolume list" due to a permission error.
		// So instead walk the directory tree testing each directory to see if it is subvolume.
		err := filepath.Walk(path, func(fpath string, entry fs.FileInfo, err error) error {
			if err != nil {
				return err
			}

			// Ignore the base path.
			if strings.TrimRight(fpath, "/") == strings.TrimRight(path, "/") {
				return nil
			}

			// Subvolumes can only be directories.
			if !entry.IsDir() {
				return nil
			}

			// Check if directory is a subvolume.
			if d.isSubvolume(fpath) {
				result = append(result, strings.TrimPrefix(fpath, path))
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		// If not running inside a nested container we can use "btrfs subvolume list" to get subvolumes which is more
		// performant than walking the directory tree.
		var stdout bytes.Buffer
		err := shared.RunCommandWithFds(d.state.ShutdownCtx, nil, &stdout, "btrfs", "subvolume", "list", poolMountPath)
		if err != nil {
			return nil, err
		}

		for _, subVolPath := range parseSubvolumeList(&stdout, strings.TrimPrefix(path, poolMountPath+"/")) {
			// Only keep entries that really are subvolumes inside the volume.
			if !isSubvolumeBeneath(path, subVolPath) {
				continue
			}

			result = append(result, subVolPath)
		}
	}

	return result, nil
}

// parseSubvolumeList parses the output of "btrfs subvolume list" and returns the unique paths of the
// subvolumes found below prefix, relative to prefix. As the paths are printed unescaped, a line break in a
// file name can forge entries, so only clean relative paths are returned and the caller must check that
// each of them really is a subvolume.
func parseSubvolumeList(r io.Reader, prefix string) []string {
	var result []string

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())

		if len(fields) != 9 {
			continue
		}

		subVolPath, found := strings.CutPrefix(fields[8], prefix)
		if !found {
			continue
		}

		if !filepath.IsLocal(subVolPath) || subVolPath != filepath.Clean(subVolPath) || slices.Contains(result, subVolPath) {
			continue
		}

		result = append(result, subVolPath)
	}

	return result
}

// isSubvolumeBeneath checks that subPath is a subvolume reached from rootPath without following symlinks.
func isSubvolumeBeneath(rootPath string, subPath string) bool {
	subVol, err := openVolumeDir(rootPath, subPath)
	if err != nil {
		return false
	}

	defer func() { _ = subVol.Close() }()

	stat := unix.Stat_t{}
	err = unix.Fstat(int(subVol.Fd()), &stat)
	if err != nil {
		return false
	}

	// Check if BTRFS_FIRST_FREE_OBJECTID is the inode number. As openVolumeDir does not cross mounts, the
	// subvolume is on the same btrfs filesystem as rootPath.
	return stat.Ino == 256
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
	if subPath != "." && !filepath.IsLocal(subPath) {
		return nil, fmt.Errorf("Subvolume path %q must be within the volume", subPath)
	}

	rootFd, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening volume path %q: %w", rootPath, err)
	}

	defer func() { _ = unix.Close(rootFd) }()

	fd, err := unix.Openat2(rootFd, subPath, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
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

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, destParent.Fd(), linux.IoctlBtrfsSnapCreateV2, uintptr(unsafe.Pointer(&args)))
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
		_, _ = shared.RunCommand(context.TODO(), "btrfs", "qgroup", "destroy", qgroup, fdPath)
	}

	// Temporarily change ownership & mode to help with nesting.
	_ = subVol.Chmod(0700)
	_ = subVol.Chown(0, 0)

	// Use the ioctl as "btrfs subvolume delete" would resolve the path again.
	args := btrfsIoctlVolArgs{}
	copy(args.name[:len(args.name)-1], filepath.Base(subPath))

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, parent.Fd(), linux.IoctlBtrfsSnapDestroy, uintptr(unsafe.Pointer(&args)))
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
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), linux.IoctlBtrfsSubvolGetflags, uintptr(unsafe.Pointer(&flags)))
	if errno != 0 {
		return fmt.Errorf("Failed getting flags of subvolume %q: %w", subVol.Name(), unix.Errno(errno))
	}

	wasReadonly := flags&linux.BtrfsSubvolRdonly != 0
	if wasReadonly == readonly {
		return nil
	}

	flags ^= linux.BtrfsSubvolRdonly

	_, _, errno = unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), linux.IoctlBtrfsSubvolSetflags, uintptr(unsafe.Pointer(&flags)))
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
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), linux.IoctlBtrfsSubvolGetflags, uintptr(unsafe.Pointer(&flags)))
	if errno != 0 {
		return false
	}

	return flags&linux.BtrfsSubvolRdonly != 0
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
func (d *btrfs) snapshotSubvolume(path string, dest string, recursion bool) (revert.Hook, error) {
	revert := revert.New()
	defer revert.Fail()

	// Single subvolume creation.
	snapshot := func(path string, dest string) error {
		_, err := shared.RunCommand(context.TODO(), "btrfs", "subvolume", "snapshot", path, dest)
		if err != nil {
			return err
		}

		revert.Add(func() {
			// Don't delete recursive since there already is a revert hook
			// for each subvolume that got created.
			_ = d.deleteSubvolume(dest, false)
		})

		return nil
	}

	// First snapshot the root.
	err := snapshot(path, dest)
	if err != nil {
		return nil, err
	}

	// Now snapshot all subvolumes of the root.
	if recursion {
		// Get the subvolumes list.
		subSubVols, err := d.getSubvolumes(path)
		if err != nil {
			return nil, err
		}

		sort.Strings(subSubVols)

		for _, subSubVol := range subSubVols {
			err := d.snapshotNestedSubvolume(path, dest, subSubVol)
			if err != nil {
				return nil, err
			}

			revert.Add(func() { _ = d.deleteNestedSubvolume(dest, subSubVol) })
		}
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, nil
}

func (d *btrfs) deleteSubvolume(rootPath string, recursion bool) error {
	// Single subvolume deletion.
	destroy := func(path string) error {
		// Attempt (but don't fail on) to delete any qgroup on the subvolume.
		qgroup, _, err := d.getQGroup(path)
		if err == nil {
			_, _ = shared.RunCommand(context.TODO(), "btrfs", "qgroup", "destroy", qgroup, path)
		}

		// Temporarily change ownership & mode to help with nesting.
		_ = os.Chmod(path, 0700)
		_ = os.Chown(path, 0, 0)

		// Delete the subvolume itself.
		_, err = shared.RunCommand(context.TODO(), "btrfs", "subvolume", "delete", path)

		return err
	}

	// Try and ensure volume is writable to possibility of destroy failing.
	err := d.setSubvolumeReadonlyProperty(rootPath, false)
	if err != nil {
		d.logger.Warn("Failed setting subvolume writable", logger.Ctx{"path": rootPath, "err": err})
	}

	// Attempt to delete the root subvol itself (short path).
	err = destroy(rootPath)
	if err == nil {
		return nil
	} else if !recursion {
		return fmt.Errorf("Failed deleting subvolume %q: %w", rootPath, err)
	}

	// Delete subsubvols as recursion enabled.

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
			d.logger.Warn("Failed setting subvolume writable", logger.Ctx{"path": subSubVolPath, "err": err})
		}
	}

	// Perform a second pass to delete subvolumes.
	sort.Sort(sort.Reverse(sort.StringSlice(subSubVols)))
	for _, subSubVol := range subSubVols {
		subSubVolPath := filepath.Join(rootPath, subSubVol)
		err := d.deleteNestedSubvolume(rootPath, subSubVol)
		if err != nil {
			return fmt.Errorf("Failed deleting subvolume %q: %w", subSubVolPath, err)
		}
	}

	// Delete the root subvol itself.
	err = destroy(rootPath)
	if err != nil {
		return fmt.Errorf("Failed deleting subvolume %q: %w", rootPath, err)
	}

	return nil
}

func (d *btrfs) getQGroup(path string) (string, int64, error) {
	// Try to get the qgroup details.
	output, err := shared.RunCommand(context.TODO(), "btrfs", "qgroup", "show", "-e", "-f", "--raw", path)
	if err != nil {
		return "", -1, errBtrfsNoQuota
	}

	// Parse to extract the qgroup identifier.
	var qgroup string
	usage := int64(-1)
	for line := range strings.SplitSeq(output, "\n") {
		// Use case-insensitive field title match because BTRFS tooling changed casing between versions.
		if line == "" || strings.HasPrefix(strings.ToLower(line), "qgroupid") || strings.HasPrefix(line, "-") {
			continue
		}

		fields := strings.Fields(line)

		// The BTRFS tooling changed the number of columns between versions so we only check for minimum.
		if len(fields) < 3 {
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

func (d *btrfs) sendSubvolume(path string, parent string, conn io.ReadWriteCloser, writerWrapper ioprogress.WriterWrapper) error {
	defer func() { _ = conn.Close() }()

	// Assemble btrfs send command.
	args := []string{"send"}
	if parent != "" {
		args = append(args, "-p", parent)
	}

	args = append(args, path)
	cmd := exec.Command("btrfs", args...)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	// Setup progress tracker.
	var stdout io.WriteCloser = conn
	if writerWrapper != nil {
		stdout = writerWrapper(conn)
	}

	cmd.Stdout = stdout

	// Setup AppArmor confinement for the btrfs command.
	cleanup, err := apparmor.BtrfsWrapper(d.state.OS, cmd, path, "", GetPoolMountPath(d.name))
	if err != nil {
		return err
	}

	defer cleanup()

	// Run the command.
	err = cmd.Start()
	if err != nil {
		return err
	}

	// Read any error.
	output, err := io.ReadAll(stderr)
	if err != nil {
		logger.Errorf("Problem reading btrfs send stderr: %s", err)
	}

	err = cmd.Wait()
	if err != nil {
		return fmt.Errorf("Btrfs send failed: %w (%s)", err, string(output))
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

	args = append(args, "-ts", path, "ro", strconv.FormatBool(readonly))

	_, err := shared.RunCommand(context.TODO(), "btrfs", args...)
	return err
}

// BTRFSSubVolume is the structure used to store information about a subvolume.
// Note: This is used by both migration and backup subsystems so do not modify without considering both!
type BTRFSSubVolume struct {
	Path     string `json:"path" yaml:"path"`         // Path inside the volume where the subvolume belongs (so / is the top of the volume tree).
	Snapshot string `json:"snapshot" yaml:"snapshot"` // Snapshot name the subvolume belongs to.
	Readonly bool   `json:"readonly" yaml:"readonly"` // Is the sub volume read only or not.
	UUID     string `json:"uuid" yaml:"uuid"`         // The subvolume UUID.
}

// getSubvolumesMetaData retrieves subvolume meta data with paths relative to the root volume.
// The first item in the returned list is the root subvolume itself.
func (d *btrfs) getSubvolumesMetaData(vol Volume) ([]BTRFSSubVolume, error) {
	snapName := ""
	if vol.IsSnapshot() {
		_, snapName, _ = api.GetParentAndSnapshotName(vol.name)
	}

	// Find any subvolumes in volume.
	subVolPaths, err := d.getSubvolumes(vol.MountPath())
	if err != nil {
		return nil, err
	}

	sort.Strings(subVolPaths)

	// Add main root volume to subvolumes list first.
	subVols := make([]BTRFSSubVolume, 0, len(subVolPaths)+1)
	subVols = append(subVols, BTRFSSubVolume{
		Snapshot: snapName,
		Path:     string(filepath.Separator),
		Readonly: btrfsSubVolumeIsRo(vol.MountPath()),
	})

	// Add any subvolumes under the root subvolume with relative path to root.
	for _, subVolPath := range subVolPaths {
		subVols = append(subVols, BTRFSSubVolume{
			Snapshot: snapName,
			Path:     string(filepath.Separator) + subVolPath,
			Readonly: isNestedSubvolumeReadonly(vol.MountPath(), subVolPath),
		})
	}

	stdout := strings.Builder{}

	poolMountPath := GetPoolMountPath(vol.pool)

	if !d.state.OS.RunningInUserNS {
		// List all subvolumes in the given filesystem with their UUIDs and received UUIDs.
		err = shared.RunCommandWithFds(d.state.ShutdownCtx, nil, &stdout, "btrfs", "subvolume", "list", "-u", "-R", poolMountPath)
		if err != nil {
			return nil, err
		}

		uuidMap := make(map[string]string)
		duplicates := make(map[string]bool)

		scanner := bufio.NewScanner(strings.NewReader(stdout.String()))

		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())

			if len(fields) != 13 {
				continue
			}

			subVolPath := filepath.Join(poolMountPath, fields[12])

			// Paths are printed unescaped, so a line break in a file name can forge an entry for the path
			// of a real subvolume. Do not trust a UUID for a path listed more than once.
			_, found := uuidMap[subVolPath]
			if found {
				duplicates[subVolPath] = true
			}

			uuidMap[subVolPath] = fields[10]
		}

		for subVolPath := range duplicates {
			delete(uuidMap, subVolPath)
		}

		for i, subVol := range subVols {
			subVols[i].UUID = uuidMap[filepath.Join(vol.MountPath(), subVol.Path)]
		}
	}

	return subVols, nil
}

func (d *btrfs) getSubVolumeReceivedUUID(vol Volume) (string, error) {
	stdout := strings.Builder{}

	poolMountPath := GetPoolMountPath(vol.pool)

	// List all subvolumes in the given filesystem with their UUIDs.
	err := shared.RunCommandWithFds(d.state.ShutdownCtx, nil, &stdout, "btrfs", "subvolume", "list", "-R", poolMountPath)
	if err != nil {
		return "", err
	}

	var receivedUUID string
	matches := 0

	scanner := bufio.NewScanner(strings.NewReader(stdout.String()))

	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())

		if len(fields) != 11 {
			continue
		}

		if vol.MountPath() == filepath.Join(poolMountPath, fields[10]) {
			matches++
			receivedUUID = fields[8]
		}
	}

	// Paths are printed unescaped, so a line break in a file name can forge an entry for the path of a
	// real subvolume. Do not trust a received UUID for a path listed more than once.
	if matches != 1 || receivedUUID == "-" {
		return "", nil
	}

	return receivedUUID, nil
}

// selectSubvolumesToSync returns the snapshots and subvolumes from a migration refresh header that the
// target still needs. localSubvolumes maps each target snapshot to its received UUID.
// A snapshot missing on the target must be negotiated. A snapshot already on the target is not negotiated
// when its name and creation date match, but is still received when its received UUID differs.
func (d *btrfs) selectSubvolumesToSync(subvolumes []BTRFSSubVolume, localSubvolumes map[string]string, negotiatedSnapshots []string) ([]string, []BTRFSSubVolume, error) {
	snapshots := []string{}
	var syncSubvolumes []BTRFSSubVolume

	for _, migrationSnap := range subvolumes {
		receivedUUID, ok := localSubvolumes[migrationSnap.Snapshot]
		// Skip this snapshot as it exists on both the source and target, and has the same GUID.
		if ok && receivedUUID == migrationSnap.UUID {
			continue
		}

		if migrationSnap.Path == "/" && migrationSnap.Snapshot != "" {
			if !ok && !slices.Contains(negotiatedSnapshots, migrationSnap.Snapshot) {
				return nil, nil, fmt.Errorf("Subvolume snapshot %q was not negotiated for this migration", migrationSnap.Snapshot)
			}

			snapshots = append(snapshots, migrationSnap.Snapshot)
		}

		syncSubvolumes = append(syncSubvolumes, migrationSnap)
	}

	return snapshots, syncSubvolumes, nil
}

// sendParentSnapshot returns the name of the newest snapshot older than snapName that the target has, as
// "btrfs receive" fails if the target does not have the parent that was given to "btrfs send".
// The snapshots must be in order of creation, and missing contains those that the target does not have.
// An empty snapName means the volume itself, which is newer than all its snapshots.
// Returns an empty string if there is no such snapshot.
func sendParentSnapshot(snapshots []string, missing []string, snapName string) string {
	end := len(snapshots)
	if snapName != "" {
		end = slices.Index(snapshots, snapName)
	}

	for i := end - 1; i >= 0; i-- {
		if !slices.Contains(missing, snapshots[i]) {
			return snapshots[i]
		}
	}

	return ""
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

// validateSubVolumeHeader rejects a metadata header whose subvolume paths or snapshot names could
// escape the parent volume.
func (d *btrfs) validateSubVolumeHeader(header BTRFSMetaDataHeader, expectedSnapshots []string) error {
	for _, subVol := range header.Subvolumes {
		if subVol.Snapshot != "" {
			err := instancetype.ValidSnapName(subVol.Snapshot)
			if err != nil {
				return fmt.Errorf("Invalid subvolume snapshot name %q: %w", subVol.Snapshot, err)
			}

			// ValidSnapName accepts ".", which filepath.Clean collapses to the parent snapshot directory.
			if subVol.Snapshot == "." {
				return fmt.Errorf("Invalid subvolume snapshot name %q", subVol.Snapshot)
			}

			if expectedSnapshots != nil && !slices.Contains(expectedSnapshots, subVol.Snapshot) {
				return fmt.Errorf("Subvolume snapshot %q does not belong to the volume", subVol.Snapshot)
			}
		}

		if subVol.Path == string(filepath.Separator) {
			// The volume top ("/") is always in bounds.
			continue
		}

		if !filepath.IsLocal(strings.TrimPrefix(subVol.Path, string(filepath.Separator))) {
			return fmt.Errorf("Subvolume path %q must be within the volume", subVol.Path)
		}
	}

	return nil
}

// validateReturnedSubvolumes rejects a migration refresh reply whose subvolume entries were not
// among those the source offered, or occur more than once.
func (d *btrfs) validateReturnedSubvolumes(sent []BTRFSSubVolume, returned []BTRFSSubVolume) error {
	type subVolKey struct {
		Snapshot string
		Path     string
		UUID     string
	}

	offered := make(map[subVolKey]struct{}, len(sent))
	for _, subVol := range sent {
		offered[subVolKey{Snapshot: subVol.Snapshot, Path: subVol.Path, UUID: subVol.UUID}] = struct{}{}
	}

	seen := make(map[subVolKey]struct{}, len(returned))
	for _, subVol := range returned {
		key := subVolKey{Snapshot: subVol.Snapshot, Path: subVol.Path, UUID: subVol.UUID}

		_, ok := offered[key]
		if !ok {
			return fmt.Errorf("Returned subvolume path %q (snapshot %q) was not offered by the source", subVol.Path, subVol.Snapshot)
		}

		_, found := seen[key]
		if found {
			return fmt.Errorf("Returned subvolume path %q (snapshot %q) more than once", subVol.Path, subVol.Snapshot)
		}

		seen[key] = struct{}{}
	}

	return nil
}

// resolveSubvolumeDest resolves subVolPath within the volume rooted at volRoot to a destination
// path that cannot escape the volume via a symlink in the restored content, which a lexical check
// on the header path cannot catch. The returned path is valid until closer is called.
func (d *btrfs) resolveSubvolumeDest(volRoot string, subVolPath string) (dest string, closer func(), err error) {
	rel := strings.TrimPrefix(subVolPath, string(filepath.Separator))
	if rel == "" {
		// The destination is the volume root itself, whose parent is the trusted pool directory.
		return volRoot, func() {}, nil
	}

	root, err := os.OpenRoot(volRoot)
	if err != nil {
		return "", nil, fmt.Errorf("Failed opening volume root %q: %w", volRoot, err)
	}

	parent, err := root.Open(filepath.Dir(rel))
	if err != nil {
		_ = root.Close()
		return "", nil, fmt.Errorf("Failed resolving subvolume path %q within volume %q: %w", subVolPath, volRoot, err)
	}

	// Address the final component through the verified parent fd rather than re-walking the path.
	dest = filepath.Join("/proc/self/fd", strconv.Itoa(int(parent.Fd())), filepath.Base(rel))
	closer = func() {
		_ = parent.Close()
		_ = root.Close()
	}

	return dest, closer, nil
}

// instanceRootfsSubvolumePath returns the path of the nested subvolume at subVolPath within an instance volume
// relative to the instance root filesystem, or false if the subvolume is not within it.
func instanceRootfsSubvolumePath(subVolPath string) (string, bool) {
	cleanPath := filepath.Clean(subVolPath)
	if cleanPath == "/rootfs" {
		return string(filepath.Separator), true
	}

	rel, ok := strings.CutPrefix(cleanPath, "/rootfs/")
	if !ok {
		return "", false
	}

	return string(filepath.Separator) + rel, true
}

// loadOptimizedBackupHeader extracts optimized backup header from a given ReadSeeker.
// Snapshot names in the header are validated against expectedSnapshots.
func (d *btrfs) loadOptimizedBackupHeader(r io.ReadSeeker, expectedSnapshots []string) (*BTRFSMetaDataHeader, error) {
	header := BTRFSMetaDataHeader{}

	// Extract.
	tr, cancelFunc, err := backup.TarReader(d.state, r)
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
			return nil, fmt.Errorf("Error reading backup file for optimized backup header file: %w", err)
		}

		if hdr.Name == "backup/optimized_header.yaml" {
			err = yaml.NewDecoder(shared.MaxBytesReader(tr, shared.MaxYAMLFileBytes)).Decode(&header)
			if err != nil {
				return nil, fmt.Errorf("Error parsing optimized backup header file: %w", err)
			}

			// Defend against path traversal attacks.
			err = d.validateSubVolumeHeader(header, expectedSnapshots)
			if err != nil {
				return nil, err
			}

			cancelFunc()
			return &header, nil
		}
	}

	return nil, errors.New("Optimized backup header file not found")
}

// receiveSubVolume receives a subvolume from an io.Reader into the receivePath and returns the path to the received subvolume.
func (d *btrfs) receiveSubVolume(r io.ReadCloser, receivePath string, wrapper ioprogress.ReaderWrapper) (string, error) {
	files, err := os.ReadDir(receivePath)
	if err != nil {
		return "", fmt.Errorf("Failed listing contents of %q: %w", receivePath, err)
	}

	// Setup progress tracker.
	stdin := r
	if wrapper != nil {
		stdin = wrapper(r)
	}

	// -C confines the receive process to receivePath using chroot, as an extra layer of
	// confinement on top of the AppArmor profile applied below.
	args := []string{"receive", "-e", "-C", receivePath}

	cmd := exec.Command("btrfs", args...)
	cmd.Stdin = stdin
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
		return "", shared.NewRunError("btrfs", args, err, &stdout, &stderr)
	}

	// Check contents of target path is expected after receive.
	newFiles, err := os.ReadDir(receivePath)
	if err != nil {
		return "", fmt.Errorf("Failed listing contents of %q: %w", receivePath, err)
	}

	filename := ""

	// Identify the latest received path.
	for _, a := range newFiles {
		found := false

		for _, b := range files {
			if a.Name() == b.Name() {
				found = true
				break
			}
		}

		if !found {
			filename = a.Name()
			break
		}
	}

	if filename == "" {
		return "", errors.New("Failed determining received subvolume")
	}

	subVolPath := filepath.Join(receivePath, filename)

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
	if err != nil || relPath == "." || !filepath.IsLocal(relPath) {
		return nil, fmt.Errorf("Path %q is not beneath %q", path, rootPath)
	}

	root, err := os.OpenFile(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening %q: %w", rootPath, err)
	}

	defer func() { _ = root.Close() }()

	fd, err := unix.Openat2(int(root.Fd()), relPath, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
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

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { _ = f.Close() })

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

	reverter.Success()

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

// getDiskPathFromFSUUID returns the disk hosting the filesystem with the given UUID.
func (d *btrfs) getDiskPathFromFSUUID(uuid string) (string, error) {
	uuid, err := shared.RunCommand(context.TODO(), "blkid", "--cache=/dev/null", "--uuid", uuid)
	if err != nil {
		return "", fmt.Errorf("Failed locating a device for filesystem UUID %q: %w", uuid, err)
	}

	if uuid == "" {
		return "", fmt.Errorf("Failed locating a device for filesystem UUID %q", uuid)
	}

	return strings.TrimSpace(uuid), nil
}
