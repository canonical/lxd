package filesystem

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osroot"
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

func parseMountinfo(name string) int {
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
	defer f.Close()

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
	ret := parseMountinfo(path)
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
	fs, _ := Detect(path)
	if err == nil && fs == "btrfs" {
		return false
	}

	return true
}

// MkdirAllOwner creates a directory named path, along with any necessary parents, in root.
// It sets the ownership of the created directories to the provided uid and gid.
func MkdirAllOwner(root *osroot.Root, path string, perm os.FileMode, uid int, gid int) error {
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
