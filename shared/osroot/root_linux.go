// Package osroot provides Root, a stand-in for os.Root (added in Go 1.24) for toolchains that lack it.
//
// A Root confines filesystem operations to a directory. Paths are resolved one component at a time
// relative to open directory file descriptors, without following symlinks implicitly. Symlinks are
// followed only when their target stays inside the root, and ".." may not leave the root. Paths that
// would escape fail with an error that, like os.Root, reads "path escapes from parent".
package osroot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// maxSymlinks is the number of symlinks a single path resolution may follow, as in the Linux kernel.
const maxSymlinks = 40

// errPathEscapes is returned when a path would leave the root. The message matches os.Root.
var errPathEscapes = errors.New("path escapes from parent")

// Root may be used to only access files within a single directory tree.
// It mirrors the subset of os.Root that LXD uses, and is safe for concurrent use.
type Root struct {
	name string
	mu   sync.RWMutex
	fd   int
}

// OpenRoot opens the named directory for use as a Root.
// Symlinks in name are followed, as with os.OpenRoot.
func OpenRoot(name string) (*Root, error) {
	fd, err := unix.Open(name, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}

	return &Root{name: name, fd: fd}, nil
}

// Name returns the name of the directory presented to OpenRoot.
func (r *Root) Name() string {
	return r.name
}

// Close closes the Root.
func (r *Root) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.fd < 0 {
		return nil
	}

	err := unix.Close(r.fd)
	r.fd = -1
	return err
}

// followSymlink is returned by a final operation to have the walk follow the symlink it found.
type followSymlink struct {
	target string
}

func (*followSymlink) Error() string {
	return "symlink"
}

// splitPath splits a path into its components, dropping empty and "." components.
func splitPath(name string) []string {
	var out []string
	for _, part := range strings.Split(name, "/") {
		if part != "" && part != "." {
			out = append(out, part)
		}
	}

	return out
}

// walk resolves every component of name but the last within the root, then calls final with the
// directory holding the last component and that component's name ("." when name refers to a
// directory reached through "." or ".."). If final returns a *followSymlink, the walk continues with
// the symlink target in place of the last component.
func (r *Root) walk(name string, final func(dirFd int, base string) error) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.fd < 0 {
		return os.ErrClosed
	}

	if filepath.IsAbs(name) {
		return errPathEscapes
	}

	// Directories opened during the walk. The last one is the current directory.
	var dirs []int
	defer func() {
		for _, fd := range dirs {
			_ = unix.Close(fd)
		}
	}()

	current := func() int {
		if len(dirs) == 0 {
			return r.fd
		}

		return dirs[len(dirs)-1]
	}

	parts := splitPath(name)
	links := 0

	follow := func(target string, rest []string) ([]string, error) {
		links++
		if links > maxSymlinks {
			return nil, unix.ELOOP
		}

		if filepath.IsAbs(target) {
			return nil, errPathEscapes
		}

		return append(splitPath(target), rest...), nil
	}

	for {
		base := "."
		for len(parts) > 0 {
			part := parts[0]
			if part == ".." {
				if len(dirs) == 0 {
					return errPathEscapes
				}

				_ = unix.Close(dirs[len(dirs)-1])
				dirs = dirs[:len(dirs)-1]
				parts = parts[1:]
				continue
			}

			if len(parts) == 1 {
				base = part
				break
			}

			fd, err := unix.Openat(current(), part, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err == nil {
				dirs = append(dirs, fd)
				parts = parts[1:]
				continue
			}

			if !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
				return err
			}

			target, linkErr := readlinkat(current(), part)
			if linkErr != nil {
				return err
			}

			parts, err = follow(target, parts[1:])
			if err != nil {
				return err
			}
		}

		err := final(current(), base)
		var link *followSymlink
		if !errors.As(err, &link) {
			return err
		}

		parts, err = follow(link.target, nil)
		if err != nil {
			return err
		}
	}
}

// do runs walk and wraps any error in an *os.PathError.
func (r *Root) do(op string, name string, final func(dirFd int, base string) error) error {
	err := r.walk(name, final)
	if err != nil {
		return &os.PathError{Op: op, Path: name, Err: err}
	}

	return nil
}

func readlinkat(dirFd int, name string) (string, error) {
	for size := 128; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(dirFd, name, buf)
		if err != nil {
			return "", err
		}

		if n < size {
			return string(buf[:n]), nil
		}
	}
}

// openPath returns an O_PATH file descriptor for base in dirFd, which refers to the symlink itself if base is one.
func openPath(dirFd int, base string) (int, error) {
	return unix.Openat(dirFd, base, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openPathFollow returns an O_PATH file for base in dirFd, or a *followSymlink if base is a symlink.
func openPathFollow(dirFd int, base string) (*os.File, error) {
	fd, err := openPath(dirFd, base)
	if err != nil {
		return nil, err
	}

	f := os.NewFile(uintptr(fd), base)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	if info.Mode()&fs.ModeSymlink == 0 {
		return f, nil
	}

	_ = f.Close()

	target, err := readlinkat(dirFd, base)
	if err != nil {
		return nil, err
	}

	return nil, &followSymlink{target: target}
}

// procPath returns a path through which the kernel reaches the file an O_PATH descriptor refers to.
// It lets operations that have no file descriptor variant act on that file and nothing else.
func procPath(f *os.File) string {
	return "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
}

// openFollow opens base in dirFd with flags (which include O_NOFOLLOW), and asks the walk to follow
// base if it is a symlink.
func openFollow(dirFd int, base string, flags int, perm uint32, follow bool) (int, error) {
	fd, err := unix.Openat(dirFd, base, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
	if err == nil {
		return fd, nil
	}

	if !follow || (!errors.Is(err, unix.ELOOP) && !errors.Is(err, unix.ENOTDIR)) {
		return -1, err
	}

	target, linkErr := readlinkat(dirFd, base)
	if linkErr != nil {
		return -1, err
	}

	return -1, &followSymlink{target: target}
}

// Open opens the named file in the root for reading.
func (r *Root) Open(name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDONLY, 0)
}

// Create creates or truncates the named file in the root.
func (r *Root) Create(name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
}

// OpenFile opens the named file in the root.
// A final symlink is followed when it stays inside the root, unless flag contains O_NOFOLLOW.
func (r *Root) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	var file *os.File
	err := r.do("openat", name, func(dirFd int, base string) error {
		fd, err := openFollow(dirFd, base, flag, syscallMode(perm), flag&unix.O_NOFOLLOW == 0)
		if err != nil {
			return err
		}

		file = os.NewFile(uintptr(fd), name)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return file, nil
}

// OpenRoot opens the named directory in the root as a new Root.
func (r *Root) OpenRoot(name string) (*Root, error) {
	var sub *Root
	err := r.do("openat", name, func(dirFd int, base string) error {
		fd, err := openFollow(dirFd, base, unix.O_PATH|unix.O_DIRECTORY, 0, true)
		if err != nil {
			return err
		}

		sub = &Root{name: filepath.Join(r.name, name), fd: fd}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return sub, nil
}

// Stat returns a FileInfo describing the named file in the root, following a final symlink.
func (r *Root) Stat(name string) (fs.FileInfo, error) {
	var info fs.FileInfo
	err := r.do("statat", name, func(dirFd int, base string) error {
		f, err := openPathFollow(dirFd, base)
		if err != nil {
			return err
		}

		defer func() { _ = f.Close() }()

		info, err = f.Stat()
		return err
	})
	if err != nil {
		return nil, err
	}

	return info, nil
}

// Lstat returns a FileInfo describing the named file in the root, without following a final symlink.
func (r *Root) Lstat(name string) (fs.FileInfo, error) {
	var info fs.FileInfo
	err := r.do("lstatat", name, func(dirFd int, base string) error {
		fd, err := openPath(dirFd, base)
		if err != nil {
			return err
		}

		f := os.NewFile(uintptr(fd), base)
		defer func() { _ = f.Close() }()

		info, err = f.Stat()
		return err
	})
	if err != nil {
		return nil, err
	}

	return info, nil
}

// Readlink returns the destination of the named symlink in the root.
func (r *Root) Readlink(name string) (string, error) {
	var target string
	err := r.do("readlinkat", name, func(dirFd int, base string) error {
		var err error
		target, err = readlinkat(dirFd, base)
		return err
	})
	if err != nil {
		return "", err
	}

	return target, nil
}

// Mkdir creates a new directory in the root.
func (r *Root) Mkdir(name string, perm fs.FileMode) error {
	return r.do("mkdirat", name, func(dirFd int, base string) error {
		return unix.Mkdirat(dirFd, base, syscallMode(perm))
	})
}

// MkdirAll creates the named directory in the root, along with any missing parents.
func (r *Root) MkdirAll(name string, perm fs.FileMode) error {
	if filepath.IsAbs(name) {
		return &os.PathError{Op: "mkdirat", Path: name, Err: errPathEscapes}
	}

	parts := splitPath(name)
	for i := range parts {
		if parts[i] == ".." {
			continue
		}

		err := r.Mkdir(strings.Join(parts[:i+1], "/"), perm)
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}

	info, err := r.Stat(name)
	if err != nil {
		return err
	}

	if !info.IsDir() {
		return &os.PathError{Op: "mkdirat", Path: name, Err: unix.ENOTDIR}
	}

	return nil
}

// Remove removes the named file or empty directory in the root. A final symlink is removed, not followed.
func (r *Root) Remove(name string) error {
	return r.do("removeat", name, func(dirFd int, base string) error {
		return removeAt(dirFd, base)
	})
}

func removeAt(dirFd int, base string) error {
	err := unix.Unlinkat(dirFd, base, 0)
	if err == nil {
		return nil
	}

	dirErr := unix.Unlinkat(dirFd, base, unix.AT_REMOVEDIR)
	if dirErr == nil {
		return nil
	}

	// unlink and rmdir disagree on which error to report for the other's file type, but rmdir of a
	// non-directory always reports ENOTDIR, so use that to pick the relevant error.
	if !errors.Is(dirErr, unix.ENOTDIR) {
		return dirErr
	}

	return err
}

// RemoveAll removes the named file or directory and any children it contains, without following symlinks.
// It returns nil if the path does not exist.
func (r *Root) RemoveAll(name string) error {
	return r.do("RemoveAll", name, func(dirFd int, base string) error {
		if base == "." {
			return unix.EINVAL
		}

		err := removeAllAt(dirFd, base)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}

		return err
	})
}

func removeAllAt(dirFd int, base string) error {
	err := removeAt(dirFd, base)
	if err == nil || errors.Is(err, unix.ENOENT) {
		return err
	}

	fd, openErr := unix.Openat(dirFd, base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if openErr != nil {
		// Not a directory that can be descended into, so the removal error stands.
		return err
	}

	dir := os.NewFile(uintptr(fd), base)
	defer func() { _ = dir.Close() }()

	for {
		names, readErr := dir.Readdirnames(1024)
		for _, child := range names {
			err := removeAllAt(fd, child)
			if err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
		}

		if readErr != nil || len(names) == 0 {
			break
		}
	}

	err = unix.Unlinkat(dirFd, base, unix.AT_REMOVEDIR)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	return err
}

// Chmod changes the mode of the named file in the root, following a final symlink.
func (r *Root) Chmod(name string, mode fs.FileMode) error {
	return r.do("chmodat", name, func(dirFd int, base string) error {
		f, err := openPathFollow(dirFd, base)
		if err != nil {
			return err
		}

		defer func() { _ = f.Close() }()

		// fchmod does not accept O_PATH descriptors, so change the mode through the descriptor's proc entry.
		return unix.Chmod(procPath(f), syscallMode(mode))
	})
}

// Chown changes the numeric uid and gid of the named file in the root, following a final symlink.
func (r *Root) Chown(name string, uid int, gid int) error {
	return r.do("chownat", name, func(dirFd int, base string) error {
		f, err := openPathFollow(dirFd, base)
		if err != nil {
			return err
		}

		defer func() { _ = f.Close() }()

		return unix.Fchownat(int(f.Fd()), "", uid, gid, unix.AT_EMPTY_PATH)
	})
}

// Lchown changes the numeric uid and gid of the named file in the root, without following a final symlink.
func (r *Root) Lchown(name string, uid int, gid int) error {
	return r.do("lchownat", name, func(dirFd int, base string) error {
		return unix.Fchownat(dirFd, base, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
	})
}

// Chtimes changes the access and modification times of the named file in the root, following a final symlink.
// A zero time leaves the corresponding time unchanged.
func (r *Root) Chtimes(name string, atime time.Time, mtime time.Time) error {
	return r.do("chtimesat", name, func(dirFd int, base string) error {
		f, err := openPathFollow(dirFd, base)
		if err != nil {
			return err
		}

		defer func() { _ = f.Close() }()

		ts := []unix.Timespec{timespec(atime), timespec(mtime)}
		return unix.UtimesNanoAt(unix.AT_FDCWD, procPath(f), ts, 0)
	})
}

// Symlink creates newname in the root as a symbolic link to oldname. The target is not checked.
func (r *Root) Symlink(oldname string, newname string) error {
	return r.do("symlinkat", newname, func(dirFd int, base string) error {
		return unix.Symlinkat(oldname, dirFd, base)
	})
}

// FS returns a file system for the tree of files in the root.
func (r *Root) FS() fs.FS {
	return rootFS{r: r}
}

type rootFS struct {
	r *Root
}

func (rfs rootFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrInvalid}
	}

	f, err := rfs.r.Open(name)
	if err != nil {
		return nil, err
	}

	return f, nil
}

func (rfs rootFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &os.PathError{Op: "stat", Path: name, Err: os.ErrInvalid}
	}

	return rfs.r.Stat(name)
}

func timespec(t time.Time) unix.Timespec {
	if t.IsZero() {
		return unix.Timespec{Sec: 0, Nsec: unix.UTIME_OMIT}
	}

	return unix.NsecToTimespec(t.UnixNano())
}

// syscallMode converts a FileMode into the mode bits the kernel expects.
func syscallMode(mode fs.FileMode) uint32 {
	out := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		out |= unix.S_ISUID
	}

	if mode&fs.ModeSetgid != 0 {
		out |= unix.S_ISGID
	}

	if mode&fs.ModeSticky != 0 {
		out |= unix.S_ISVTX
	}

	return out
}
