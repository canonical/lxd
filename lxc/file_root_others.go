//go:build !linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/canonical/lxd/shared"
)

// fileRoot is a best-effort, path-based confinement of file operations to a directory tree
// for platforms where the openat-based osroot package is not available.
//
// Every operation re-checks with shared.SecurePathCheck that the path (or, for operations that
// must not follow a final symlink, its parent directory) resolves inside the root. These checks
// are subject to time-of-check/time-of-use races on intermediate directories. OpenFile never
// follows a symlink in the final path component: it refuses existing symlinks, only creates new
// files with O_EXCL and verifies that the opened file is the entry found at the path before
// truncating it.
type fileRoot struct {
	name string
	real string
}

// openFileRoot opens the named directory as a fileRoot.
func openFileRoot(name string) (*fileRoot, error) {
	realName, err := filepath.EvalSymlinks(name)
	if err != nil {
		return nil, err
	}

	realName, err = filepath.Abs(realName)
	if err != nil {
		return nil, err
	}

	fi, err := os.Stat(realName)
	if err != nil {
		return nil, err
	}

	if !fi.IsDir() {
		return nil, &os.PathError{Op: "openat", Path: name, Err: errors.New("not a directory")}
	}

	return &fileRoot{name: name, real: realName}, nil
}

// Name returns the name of the directory presented to openFileRoot.
func (r *fileRoot) Name() string {
	return r.name
}

// Close is a no-op as the fallback root holds no resources.
func (r *fileRoot) Close() error {
	return nil
}

// path returns the host path for name after checking that it stays inside the root.
// If follow is false, only the parent directory is resolved so that a final symlink
// component may point anywhere (e.g. for Lstat, Remove or Symlink).
func (r *fileRoot) path(op string, name string, follow bool) (string, error) {
	full := filepath.Join(r.real, name)

	check := full
	if !follow && full != r.real {
		check = filepath.Dir(full)
	}

	err := shared.SecurePathCheck(r.real, check, false)
	if err != nil {
		return "", &os.PathError{Op: op, Path: name, Err: fmt.Errorf("path escapes from parent: %w", err)}
	}

	return full, nil
}

// Lstat returns the FileInfo for name without following a final symlink.
func (r *fileRoot) Lstat(name string) (fs.FileInfo, error) {
	p, err := r.path("lstatat", name, false)
	if err != nil {
		return nil, err
	}

	return os.Lstat(p)
}

// Remove removes the named file or empty directory without following a final symlink.
func (r *fileRoot) Remove(name string) error {
	p, err := r.path("removeat", name, false)
	if err != nil {
		return err
	}

	return os.Remove(p)
}

// Symlink creates newname as a symbolic link to oldname.
func (r *fileRoot) Symlink(oldname string, newname string) error {
	p, err := r.path("symlinkat", newname, false)
	if err != nil {
		return err
	}

	return os.Symlink(oldname, p)
}

// MkdirAll creates the named directory and any missing parents.
func (r *fileRoot) MkdirAll(name string, perm fs.FileMode) error {
	p, err := r.path("mkdirat", name, true)
	if err != nil {
		return err
	}

	return os.MkdirAll(p, perm)
}

// Chmod changes the mode of the named file.
func (r *fileRoot) Chmod(name string, mode fs.FileMode) error {
	p, err := r.path("chmodat", name, true)
	if err != nil {
		return err
	}

	return os.Chmod(p, mode)
}

// OpenRoot opens the named directory as a new fileRoot.
func (r *fileRoot) OpenRoot(name string) (*fileRoot, error) {
	p, err := r.path("openat", name, true)
	if err != nil {
		return nil, err
	}

	sub, err := openFileRoot(p)
	if err != nil {
		return nil, err
	}

	sub.name = filepath.Join(r.name, name)

	return sub, nil
}

// OpenFile opens the named file without following a final symlink component.
func (r *fileRoot) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	p, err := r.path("openat", name, false)
	if err != nil {
		return nil, err
	}

	errSymlink := &os.PathError{Op: "openat", Path: name, Err: errors.New("refusing to follow symlink")}

	openFlag := flag &^ os.O_TRUNC
	fi, err := os.Lstat(p)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, errSymlink
		}

		// The entry exists, so never create: a symlink swapped in now cannot create files elsewhere.
		openFlag &^= os.O_CREATE
	} else if os.IsNotExist(err) && flag&os.O_CREATE != 0 {
		// O_EXCL fails on any existing entry, including a (dangling) symlink.
		openFlag |= os.O_EXCL
	} else {
		return nil, err
	}

	f, err := os.OpenFile(p, openFlag, perm)
	if err != nil {
		return nil, err
	}

	// Check the opened file is the entry at the path, not a symlink target swapped in.
	ofi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	lfi, err := os.Lstat(p)
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	if lfi.Mode()&os.ModeSymlink != 0 || !os.SameFile(ofi, lfi) {
		_ = f.Close()
		return nil, errSymlink
	}

	if flag&os.O_TRUNC != 0 {
		err = f.Truncate(0)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
	}

	return f, nil
}
