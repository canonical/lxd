package filesystem

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/shared/logger"
)

// Filesystem magic numbers.
const (
	FilesystemSuperMagicZfs = 0x2fc12fc1
)

// StatVFS retrieves Virtual File System (VFS) info about a path.
func StatVFS(path string) (*unix.Statfs_t, error) {
	var st unix.Statfs_t

	err := unix.Statfs(path, &st)
	if err != nil {
		return nil, err
	}

	return &st, nil
}

// Detect returns the filesystem on which the passed-in path sits.
func Detect(path string) (string, error) {
	fs, err := StatVFS(path)
	if err != nil {
		return "", err
	}

	return FSTypeToName(int32(fs.Type))
}

// FSTypeToName returns the name of the given fs type.
// The fsType is from the Type field of unix.Statfs_t. We use int32 so that this function behaves the same on both
// 32bit and 64bit platforms by requiring any 64bit FS types to be overflowed before being passed in. They will
// then be compared with equally overflowed FS type constant values.
func FSTypeToName(fsType int32) (string, error) {
	// This function is needed to allow FS type constants that overflow an int32 to be overflowed without a
	// compile error on 32bit platforms. This allows us to use any 64bit constants from the unix package on
	// both 64bit and 32bit platforms without having to define the constant in its rolled over form on 32bit.
	to32 := func(fsType int64) int32 {
		return int32(fsType)
	}

	switch fsType {
	case to32(unix.BTRFS_SUPER_MAGIC): // BTRFS' constant required overflowing to an int32.
		return "btrfs", nil
	case unix.TMPFS_MAGIC:
		return "tmpfs", nil
	case unix.EXT4_SUPER_MAGIC:
		return "ext4", nil
	case unix.XFS_SUPER_MAGIC:
		return "xfs", nil
	case unix.NFS_SUPER_MAGIC:
		return "nfs", nil
	case FilesystemSuperMagicZfs:
		return "zfs", nil
	}

	logger.Debugf("Unknown backing filesystem type: 0x%x", fsType)
	return fmt.Sprintf("0x%x", fsType), nil
}

// unescapeMountinfoPath decodes the octal escapes, such as "\040" for a space, that the kernel uses for paths in mountinfo.
func unescapeMountinfoPath(path string) string {
	if !strings.Contains(path, `\`) {
		return path
	}

	var b strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+3 < len(path) {
			value, err := strconv.ParseUint(path[i+1:i+4], 8, 8)
			if err == nil {
				b.WriteByte(byte(value))
				i += 3
				continue
			}
		}

		b.WriteByte(path[i])
	}

	return b.String()
}

func hasMountEntry(name string) int {
	// In case someone uses symlinks we need to look for the actual
	// mountpoint.
	actualPath, err := filepath.EvalSymlinks(name)
	if err != nil {
		return -1
	}

	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return -1
	}

	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()

		// Fields are separated by single ASCII spaces, and other whitespace in a path is not escaped.
		tokens := strings.Split(line, " ")
		if len(tokens) < 5 {
			return -1
		}

		cleanPath := filepath.Clean(unescapeMountinfoPath(tokens[4]))
		if cleanPath == actualPath {
			return 1
		}
	}

	return 0
}

// mountSetattr is the mount_setattr system call.
var mountSetattr = unix.MountSetattr

// SetMountNoSuidNoDev makes the mount at path, and every mount below it, ignore setuid bits and device nodes.
func SetMountNoSuidNoDev(path string) error {
	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV}

	err := mountSetattr(unix.AT_FDCWD, path, unix.AT_RECURSIVE|unix.AT_SYMLINK_NOFOLLOW, &attr)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		// Kernels before 5.12 have no mount_setattr, and some seccomp policies deny it with EPERM.
		err = remountNoSuidNoDev(path)
	}

	if err != nil {
		return fmt.Errorf("Failed setting nosuid and nodev on mount %q: %w", path, err)
	}

	return nil
}

// remountNoSuidNoDev sets nosuid and nodev on the mount at path with a bind remount that keeps its read-only and noexec flags.
// The remount changes only the mount at path, so the submounts of a recursive share keep their setuid bits and device nodes.
func remountNoSuidNoDev(path string) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	defer func() { _ = unix.Close(fd) }()

	var st unix.Statfs_t
	err = unix.Fstatfs(fd, &st)
	if err != nil {
		return err
	}

	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_NOSUID | unix.MS_NODEV)

	// A bind remount clears the flags that it does not get, and a user namespace cannot clear locked flags.
	if int64(st.Flags)&unix.ST_RDONLY != 0 {
		flags |= unix.MS_RDONLY
	}

	if int64(st.Flags)&unix.ST_NOEXEC != 0 {
		flags |= unix.MS_NOEXEC
	}

	return unix.Mount("", fmt.Sprintf("/proc/self/fd/%d", fd), "", flags, "")
}

// IsMountPoint returns true if path is a mount point.
func IsMountPoint(path string) bool {
	// If we find a mount entry, it is obviously a mount point.
	ret := hasMountEntry(path)
	if ret == 1 {
		return true
	}

	// Get the stat details.
	stat, err := os.Stat(path)
	if err != nil {
		return false
	}

	rootStat, err := os.Lstat(path + "/..")
	if err != nil {
		return false
	}

	// If the directory has the same device as parent, then it's not a mountpoint.
	if stat.Sys().(*syscall.Stat_t).Dev == rootStat.Sys().(*syscall.Stat_t).Dev {
		return false
	}

	// Btrfs annoyingly uses a different Dev id for different subvolumes on the same mount.
	// So for btrfs, we require a matching mount entry in mountinfo.
	fs, err := Detect(path)
	if err == nil && fs == "btrfs" {
		return false
	}

	return true
}

// SyncFS will force a filesystem sync for the filesystem backing the provided path.
func SyncFS(path string) error {
	// Get us a file descriptor.
	fsFile, err := os.Open(path)
	if err != nil {
		return err
	}

	defer func() { _ = fsFile.Close() }()

	// Call SyncFS.
	return unix.Syncfs(int(fsFile.Fd()))
}

// PathNameEncode encodes a path string to be used as part of a file name.
// The encoding scheme replaces "-" with "--" and then "/" with "-".
func PathNameEncode(text string) string {
	return strings.Replace(strings.Replace(text, "-", "--", -1), "/", "-", -1)
}

// PathNameDecode decodes a string containing an encoded path back to its original form.
// The decoding scheme converts "-" back to "/" and "--" back to "-".
func PathNameDecode(text string) string {
	// This converts "--" to the null character "\0" first, to allow remaining "-" chars to be
	// converted back to "/" before making a final pass to convert "\0" back to original "-".
	return strings.Replace(strings.Replace(strings.Replace(text, "--", "\000", -1), "-", "/", -1), "\000", "-", -1)
}

// mountOption represents an individual mount option.
type mountOption struct {
	capture bool
	flag    uintptr
}

// mountFlagTypes represents a list of possible mount flags.
var mountFlagTypes = map[string]mountOption{
	"async":         {false, unix.MS_SYNCHRONOUS},
	"atime":         {false, unix.MS_NOATIME},
	"bind":          {true, unix.MS_BIND},
	"defaults":      {true, 0},
	"dev":           {false, unix.MS_NODEV},
	"diratime":      {false, unix.MS_NODIRATIME},
	"dirsync":       {true, unix.MS_DIRSYNC},
	"exec":          {false, unix.MS_NOEXEC},
	"lazytime":      {true, unix.MS_LAZYTIME},
	"mand":          {true, unix.MS_MANDLOCK},
	"noatime":       {true, unix.MS_NOATIME},
	"nodev":         {true, unix.MS_NODEV},
	"nodiratime":    {true, unix.MS_NODIRATIME},
	"noexec":        {true, unix.MS_NOEXEC},
	"nomand":        {false, unix.MS_MANDLOCK},
	"norelatime":    {false, unix.MS_RELATIME},
	"nostrictatime": {false, unix.MS_STRICTATIME},
	"nosuid":        {true, unix.MS_NOSUID},
	"rbind":         {true, unix.MS_BIND | unix.MS_REC},
	"relatime":      {true, unix.MS_RELATIME},
	"remount":       {true, unix.MS_REMOUNT},
	"ro":            {true, unix.MS_RDONLY},
	"rw":            {false, unix.MS_RDONLY},
	"strictatime":   {true, unix.MS_STRICTATIME},
	"suid":          {false, unix.MS_NOSUID},
	"sync":          {true, unix.MS_SYNCHRONOUS},
}

// ResolveMountOptions resolves the provided mount options.
func ResolveMountOptions(options []string) (uintptr, string) {
	mountFlags := uintptr(0)
	var mountOptions []string

	for i := range options {
		do, ok := mountFlagTypes[options[i]]
		if !ok {
			mountOptions = append(mountOptions, options[i])
			continue
		}

		if do.capture {
			mountFlags |= do.flag
		} else {
			mountFlags &= ^do.flag
		}
	}

	return mountFlags, strings.Join(mountOptions, ",")
}

// ErrNoMountInfoEntry is returned by GetMountinfo when the mountinfo file held no
// entry for the path. Callers that need to tell this apart from a real failure to
// read or parse the file should check for it with errors.Is rather than treating
// every returned error the same way.
var ErrNoMountInfoEntry = errors.New("No mountinfo entry found")

// GetMountinfo tracks down the mount entry for the path in the given mountinfo
// file and returns all MountInfo fields. Entries holding fewer than 5 fields are
// never matched, so the slice returned always has at least the 5 fields up to and
// including the mount point.
//
// The path is located by stat'ing it and matching the mount ID the kernel reports
// against the first field of each entry, so both arguments have to describe the
// same mount tree. Pass "/proc/self/mountinfo" to look a path up in the caller's
// own mount namespace. To look one up in another process' mount namespace, pass
// that process' "/proc/<pid>/mountinfo" together with a path routed through
// "/proc/<pid>/root": a bare path would be resolved in the caller's namespace,
// whose mount IDs do not appear in the other process' file.
//
// The entry returned is the mount the path lives in, which is not necessarily one
// mounted at the path itself. To tell those apart, compare the returned mount
// point (field 4) against the path as the mountinfo file spells it, which is not
// always the path passed in: mount points are written relative to the root of the
// namespace the file describes, so a path routed through "/proc/<pid>/root"
// appears there with that prefix stripped.
func GetMountinfo(mountinfoPath string, path string) ([]string, error) {
	stat := &unix.Statx_t{}
	err := unix.Statx(0, path, 0, 0, stat)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(mountinfoPath)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	statMountID := strconv.FormatUint(stat.Mnt_id, 10)

	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadString('\n')

		tokens := strings.Fields(line)
		if len(tokens) >= 5 && tokens[0] == statMountID {
			return tokens, nil
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			return nil, err
		}
	}

	return nil, ErrNoMountInfoEntry
}

// MkdirAllOwner creates a directory named path, along with any necessary parents, in root.
// It sets the ownership of the created directories to the provided uid and gid.
func MkdirAllOwner(root *os.Root, path string, perm os.FileMode, uid int, gid int) error {
	// This function is a slightly modified version of MkdirAll from the Go standard library.
	// https://golang.org/src/os/path.go?s=488:535#L9

	// Fast path: if we can tell whether path is a directory or file, stop with success or error.
	dir, err := root.Stat(path)
	if err == nil {
		if dir.IsDir() {
			return nil
		}

		return &os.PathError{Op: "mkdir", Path: path, Err: syscall.ENOTDIR}
	}

	// Slow path: make sure parent exists and then call Mkdir for path.
	i := len(path)
	for i > 0 && os.IsPathSeparator(path[i-1]) { // Skip trailing path separator.
		i--
	}

	j := i
	for j > 0 && !os.IsPathSeparator(path[j-1]) { // Scan backward over element.
		j--
	}

	if j > 1 {
		// Create parent.
		err = MkdirAllOwner(root, path[0:j-1], perm, uid, gid)
		if err != nil {
			return err
		}
	}

	// Parent now exists; invoke Mkdir and use its result.
	err = root.Mkdir(path, perm)
	if err != nil {
		// Handle arguments like "foo/." by
		// double-checking that directory doesn't exist.
		dir, err1 := root.Lstat(path)
		if err1 == nil && dir.IsDir() {
			return nil
		}

		return err
	}

	// Only set ownership on the directory we just created.
	err = root.Chown(path, uid, gid)
	if err != nil {
		return err
	}

	return nil
}

// StatDeviceID stats path and returns the device ID (major:minor) of the
// filesystem it lives on, in the same form as the third field of a mountinfo
// entry. Other helpers that derive information from a path by stat'ing it should
// follow the same StatXxx naming.
func StatDeviceID(path string) (string, error) {
	var st unix.Stat_t

	err := unix.Stat(path, &st)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("%d:%d", unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev))), nil
}

// RemoveLXCConfigFile removes any "config" entry from the root of a container volume.
// The container volume root is exposed to liblxc as "<lxcpath>/<name>", and liblxc automatically loads
// "<lxcpath>/<name>/config" as the container configuration. As the volume content may come from untrusted
// sources (images, backups), such a file must never be kept. The entry is removed without following symlinks.
func RemoveLXCConfigFile(volMountPath string) error {
	err := os.RemoveAll(filepath.Join(volMountPath, "config"))
	if err != nil {
		return fmt.Errorf("Failed removing LXC config file from volume %q: %w", volMountPath, err)
	}

	return nil
}
