package main

import (
	"github.com/canonical/lxd/shared/osroot"
)

// fileRoot is a directory that confines file operations to its tree.
// On Linux it is backed by osroot, which resolves every path component
// relative to an open directory file descriptor and never escapes the root.
type fileRoot = osroot.Root

// openFileRoot opens the named directory as a fileRoot.
func openFileRoot(name string) (*fileRoot, error) {
	return osroot.OpenRoot(name)
}
