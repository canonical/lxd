package filesystem

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/osroot"
)

// OpenRegularFileInRoot opens name inside root with the given flags and ensures it is a regular file
// (no FIFO or device). Symlinks are resolved by osroot.Root and therefore cannot leave the root.
// A missing file is only allowed with O_CREATE.
func OpenRegularFileInRoot(root *osroot.Root, name string, flag int, perm os.FileMode) (*os.File, error) {
	info, err := root.Stat(name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) || flag&os.O_CREATE == 0 {
			return nil, err
		}
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Entry %q is not a regular file", name)
	}

	return root.OpenFile(name, flag, perm)
}

// OpenDirInRoot opens the directory name inside parent as a confined *osroot.Root.
// It rejects symlinks and non-directories, so name cannot be redirected elsewhere inside parent.
func OpenDirInRoot(parent *osroot.Root, name string) (*osroot.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}

	if !info.IsDir() {
		return nil, fmt.Errorf("Entry %q is not a directory", name)
	}

	return parent.OpenRoot(name)
}

// OpenOrCreateDirInRoot is like OpenDirInRoot but creates name with mode if it does not exist.
func OpenOrCreateDirInRoot(parent *osroot.Root, name string, mode os.FileMode) (*osroot.Root, error) {
	err := parent.Mkdir(name, mode)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}

	return OpenDirInRoot(parent, name)
}

// maxRegularFileBytes defines the maximum size ReadRegularFileInRoot will read into memory.
const maxRegularFileBytes = 1024 * 1024

// OpenRegularInRoot opens name inside root for reading and ensures it is a regular file.
func OpenRegularInRoot(root *osroot.Root, name string) (*os.File, error) {
	return OpenRegularFileInRoot(root, name, os.O_RDONLY, 0)
}

// ReadRegularFileInRoot reads the regular file name inside root up to maxRegularFileBytes.
func ReadRegularFileInRoot(root *osroot.Root, name string) ([]byte, error) {
	f, err := OpenRegularInRoot(root, name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(shared.MaxBytesReader(f, maxRegularFileBytes))
	if err != nil {
		return nil, err
	}

	return data, nil
}

// WriteRegularFileInRoot writes data to the regular file name inside root, creating or truncating it.
func WriteRegularFileInRoot(root *osroot.Root, name string, data []byte, perm os.FileMode) error {
	return CopyToRegularFileInRoot(root, name, bytes.NewReader(data), perm)
}

// CopyToRegularFileInRoot copies the content of r to the regular file name inside root, creating or truncating it.
func CopyToRegularFileInRoot(root *osroot.Root, name string, r io.Reader, perm os.FileMode) error {
	f, err := OpenRegularFileInRoot(root, name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}

	_, err = io.Copy(f, r)
	if err != nil {
		_ = f.Close()
		return err
	}

	return f.Close()
}
