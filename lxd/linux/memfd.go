//go:build linux

package linux

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/shared/revert"
)

// CreateMemfd creates a new memfd for the provided byte slice.
func CreateMemfd(content []byte) (*os.File, error) {
	revert := revert.New()
	defer revert.Fail()

	// Create the memfd.
	fd, err := unix.MemfdCreate("memfd", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = unix.Close(fd) })

	// Set its size.
	err = unix.Ftruncate(fd, int64(len(content)))
	if err != nil {
		return nil, err
	}

	// Prepare the storage.
	data, err := unix.Mmap(fd, 0, len(content), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}

	// Write the content.
	copy(data, content)

	// Cleanup.
	err = unix.Munmap(data)
	if err != nil {
		return nil, err
	}

	revert.Success()
	return os.NewFile(uintptr(fd), "memfd"), nil
}

// CreateSealedMemfd creates a new memfd containing the provided byte slice and seals it
// so that its content and size can no longer be changed.
func CreateSealedMemfd(name string, content []byte) (*os.File, error) {
	revert := revert.New()
	defer revert.Fail()

	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = unix.Close(fd) })

	f := os.NewFile(uintptr(fd), name)
	revert.Add(func() { _ = f.Close() })

	// Write with pwrite rather than mmap as F_SEAL_WRITE cannot be added while a
	// writable shared mapping exists.
	_, err = f.WriteAt(content, 0)
	if err != nil {
		return nil, err
	}

	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_WRITE|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_SEAL)
	if err != nil {
		return nil, err
	}

	revert.Success()
	return f, nil
}
