package drivers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Test_openBeneathByComponent asserts that the fallback for kernels without openat2 accepts and refuses the
// same paths as openat2 does, so that a symlink or a mount cannot redirect an open out of the root.
func Test_openBeneathByComponent(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "mnt"), 0700))

	outside := filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "b"), 0700))

	require.NoError(t, os.Symlink(outside, filepath.Join(root, "abs")))
	require.NoError(t, os.Symlink("../outside", filepath.Join(root, "rel")))
	require.NoError(t, os.Symlink("b", filepath.Join(root, "a", "inside")))
	require.NoError(t, os.Symlink("/proc/self/root", filepath.Join(root, "magic")))

	// A mount beneath the root is only possible with enough privileges.
	hasMount := unix.Mount("tmpfs", filepath.Join(root, "mnt"), "tmpfs", 0, "") == nil
	if hasMount {
		t.Cleanup(func() { _ = unix.Unmount(filepath.Join(root, "mnt"), unix.MNT_DETACH) })
		require.NoError(t, os.Mkdir(filepath.Join(root, "mnt", "c"), 0700))
	}

	rootFd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(rootFd) })

	dirFlags := unix.O_RDONLY | unix.O_DIRECTORY

	tests := []struct {
		name       string
		path       string
		flags      int
		noXDev     bool
		needsMount bool
		wantErr    bool
	}{
		{name: "Root itself", path: ".", flags: dirFlags, noXDev: true},
		{name: "Nested directory", path: "a/b", flags: dirFlags, noXDev: true},
		{name: "Nested directory with redundant separators", path: "a//./b/", flags: dirFlags, noXDev: true},
		{name: "Absolute symlink leaving the root", path: "abs/b", flags: dirFlags, wantErr: true},
		{name: "Relative symlink leaving the root", path: "rel/b", flags: dirFlags, wantErr: true},
		{name: "Symlink as last component", path: "rel", flags: dirFlags, wantErr: true},
		{name: "Symlink as last component opened as O_PATH", path: "rel", flags: unix.O_PATH, wantErr: true},
		{name: "Symlink staying inside the root", path: "a/inside", flags: dirFlags, wantErr: true},
		{name: "Magic link", path: "magic", flags: unix.O_PATH, wantErr: true},
		{name: "Parent directory", path: "../outside", flags: dirFlags, wantErr: true},
		{name: "Absolute path", path: outside, flags: dirFlags, wantErr: true},
		{name: "Empty path", path: "", flags: dirFlags, wantErr: true},
		{name: "Missing", path: "a/missing", flags: dirFlags, wantErr: true},
		{name: "Mount when allowed", path: "mnt/c", flags: dirFlags, needsMount: true},
		{name: "Mount when refused", path: "mnt/c", flags: dirFlags, noXDev: true, needsMount: true, wantErr: true},
		{name: "Mount point when refused", path: "mnt", flags: dirFlags, noXDev: true, needsMount: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.needsMount && !hasMount {
				t.Skip("Cannot mount tmpfs")
			}

			// openBeneath uses openat2 where the kernel has it, which gives the result the fallback must match.
			for name, open := range map[string]func(int, string, int, bool) (int, error){
				"openBeneath":            openBeneath,
				"openBeneathByComponent": openBeneathByComponent,
			} {
				fd, err := open(rootFd, tt.path, tt.flags, tt.noXDev)
				if tt.wantErr {
					require.Error(t, err, name)
					continue
				}

				require.NoError(t, err, name)

				var got unix.Stat_t
				require.NoError(t, unix.Fstat(fd, &got), name)
				require.NoError(t, unix.Close(fd), name)

				var want unix.Stat_t
				require.NoError(t, unix.Stat(filepath.Join(root, tt.path), &want), name)
				require.Equal(t, want.Dev, got.Dev, name)
				require.Equal(t, want.Ino, got.Ino, name)
			}
		})
	}
}
