package drivers

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openBeneath opens relPath beneath the directory rootFd with flags without following any symlink and, if
// noXDev is true, without crossing a mount, through openat2 or, on kernels without it, openBeneathByComponent.
func openBeneath(rootFd int, relPath string, flags int, noXDev bool) (int, error) {
	resolve := uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS)
	if noXDev {
		resolve |= unix.RESOLVE_NO_XDEV
	}

	fd, err := unix.Openat2(rootFd, relPath, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Resolve: resolve,
	})
	if err == nil || !isOpenat2Unsupported(err) {
		return fd, err
	}

	return openBeneathByComponent(rootFd, relPath, flags, noXDev)
}

// isOpenat2Unsupported reports whether err from openat2 means that the kernel or a seccomp policy does not
// support the call or its resolve flags.
func isOpenat2Unsupported(err error) bool {
	return errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM)
}

// openBeneathByComponent opens relPath beneath the directory rootFd with flags, one path component at a
// time with O_NOFOLLOW. It refuses absolute paths, ".." components, symlinks and, if noXDev is true, any
// component on another mount than rootFd.
func openBeneathByComponent(rootFd int, relPath string, flags int, noXDev bool) (int, error) {
	if relPath == "" {
		return -1, unix.ENOENT
	}

	if filepath.IsAbs(relPath) {
		return -1, unix.EXDEV
	}

	var parts []string
	for _, part := range strings.Split(relPath, "/") {
		if part == "" || part == "." {
			continue
		}

		if part == ".." {
			return -1, unix.EXDEV
		}

		parts = append(parts, part)
	}

	rootMountID := -1
	if noXDev {
		var err error
		rootMountID, err = fdMountID(rootFd)
		if err != nil {
			return -1, err
		}
	}

	dirFd := rootFd
	defer func() {
		if dirFd != rootFd {
			_ = unix.Close(dirFd)
		}
	}()

	// Open intermediate components as O_PATH directories and the last one with the caller's flags.
	name := "."
	for len(parts) > 0 {
		name = parts[0]
		parts = parts[1:]
		if len(parts) == 0 {
			break
		}

		fd, err := openBeneathStep(dirFd, name, unix.O_PATH|unix.O_DIRECTORY, rootMountID)
		if err != nil {
			return -1, err
		}

		if dirFd != rootFd {
			_ = unix.Close(dirFd)
		}

		dirFd = fd
	}

	return openBeneathStep(dirFd, name, flags, rootMountID)
}

// openBeneathStep opens the single component name in dirFd with flags without following it, and checks that
// it is not a symlink and, if rootMountID is not -1, that it is on that mount.
func openBeneathStep(dirFd int, name string, flags int, rootMountID int) (int, error) {
	fd, err := unix.Openat(dirFd, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}

	var stat unix.Stat_t
	err = unix.Fstat(fd, &stat)
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}

	// O_PATH with O_NOFOLLOW opens a symlink itself rather than failing.
	if stat.Mode&unix.S_IFMT == unix.S_IFLNK {
		_ = unix.Close(fd)
		return -1, unix.ELOOP
	}

	if rootMountID != -1 {
		mountID, err := fdMountID(fd)
		if err != nil {
			_ = unix.Close(fd)
			return -1, err
		}

		if mountID != rootMountID {
			_ = unix.Close(fd)
			return -1, unix.EXDEV
		}
	}

	return fd, nil
}

// fdMountID returns the ID of the mount that holds the file open as fd, which unlike the device number is the
// same for all subvolumes of a btrfs filesystem.
func fdMountID(fd int) (int, error) {
	_, mountID, err := unix.NameToHandleAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return -1, err
	}

	return mountID, nil
}
