package drivers

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Test_btrfs_validateSubVolumeHeader asserts that subvolume paths from an optimized backup or
// migration header which escape the volume mount point are rejected.
func Test_btrfs_validateSubVolumeHeader(t *testing.T) {
	driver := &btrfs{}

	tests := []struct {
		name      string
		paths     []string
		wantError string
	}{
		{
			name:  "Volume top only",
			paths: []string{"/"},
		},
		{
			name:  "Nested subvolumes within the volume",
			paths: []string{"/", "/foo", "/foo/bar"},
		},
		{
			name:      "Relative traversal escapes the mount point",
			paths:     []string{"/", "../../../../etc/cron.d"},
			wantError: `Subvolume path "../../../../etc/cron.d" must be within the volume`,
		},
		{
			name:      "Rooted traversal escapes a nested mount point",
			paths:     []string{"/foo/../../../etc"},
			wantError: `Subvolume path "/foo/../../../etc" must be within the volume`,
		},
		{
			name:      "Empty path is rejected",
			paths:     []string{""},
			wantError: `Subvolume path "" must be within the volume`,
		},
		{
			name:      "One crafted entry among valid ones is rejected",
			paths:     []string{"/", "/foo", "../etc/cron.d"},
			wantError: `Subvolume path "../etc/cron.d" must be within the volume`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := BTRFSMetaDataHeader{}
			for _, path := range test.paths {
				header.Subvolumes = append(header.Subvolumes, BTRFSSubVolume{Path: path})
			}

			err := driver.validateSubVolumeHeader(header, nil)
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test_btrfs_validateSubVolumeHeader_snapshots asserts that invalid snapshot names provided by
// the client in a header are rejected.
func Test_btrfs_validateSubVolumeHeader_snapshots(t *testing.T) {
	driver := &btrfs{}

	tests := []struct {
		name              string
		snapshot          string
		expectedSnapshots []string
		wantError         string
	}{
		{
			name:              "Snapshot within the expected set",
			snapshot:          "snap0",
			expectedSnapshots: []string{"snap0", "snap1"},
		},
		{
			name:              "Traversal in the snapshot name is rejected",
			snapshot:          "../../containers/victim",
			expectedSnapshots: []string{"../../containers/victim"},
			wantError:         `Invalid subvolume snapshot name "../../containers/victim": Invalid instance snapshot name "../../containers/victim": Cannot contain *, spaces, forward or back slashes`,
		},
		{
			name:              "Valid snapshot outside the expected set is rejected",
			snapshot:          "rogue",
			expectedSnapshots: []string{"snap0"},
			wantError:         `Subvolume snapshot "rogue" does not belong to the volume`,
		},
		{
			name:      "Nil expected set skips containment but keeps name validation",
			snapshot:  "snap0",
			wantError: "",
		},
		{
			name:      "Dot as the snapshot name is rejected",
			snapshot:  ".",
			wantError: `Invalid subvolume snapshot name "."`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := BTRFSMetaDataHeader{Subvolumes: []BTRFSSubVolume{
				{Path: string(filepath.Separator), Snapshot: ""},
				{Path: string(filepath.Separator), Snapshot: test.snapshot},
			}}

			err := driver.validateSubVolumeHeader(header, test.expectedSnapshots)
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test_btrfs_resolveSubvolumeDest asserts that a symlink in the restored content cannot redirect a
// subvolume to a destination outside the volume.
func Test_btrfs_resolveSubvolumeDest(t *testing.T) {
	driver := &btrfs{}

	t.Run("Nested destination within the volume", func(t *testing.T) {
		base := t.TempDir()
		volRoot := filepath.Join(base, "vol")
		require.NoError(t, os.Mkdir(volRoot, 0700))
		require.NoError(t, os.Mkdir(filepath.Join(volRoot, "sub"), 0700))

		src := filepath.Join(base, "src")
		require.NoError(t, os.Mkdir(src, 0700))

		dest, closer, err := driver.resolveSubvolumeDest(volRoot, "/sub/target")
		require.NoError(t, err)
		defer closer()

		require.NoError(t, os.Rename(src, dest))
		require.DirExists(t, filepath.Join(volRoot, "sub", "target"))
	})

	t.Run("Symlink escaping the volume is rejected", func(t *testing.T) {
		base := t.TempDir()
		volRoot := filepath.Join(base, "vol")
		require.NoError(t, os.Mkdir(volRoot, 0700))

		outside := filepath.Join(base, "outside")
		require.NoError(t, os.Mkdir(outside, 0700))

		require.NoError(t, os.Symlink("../outside", filepath.Join(volRoot, "evil")))

		_, _, err := driver.resolveSubvolumeDest(volRoot, "/evil/planted")
		require.Error(t, err)
		require.NoDirExists(t, filepath.Join(outside, "planted"))
	})

	t.Run("In-bounds symlink is rejected", func(t *testing.T) {
		base := t.TempDir()
		volRoot := filepath.Join(base, "vol")
		require.NoError(t, os.Mkdir(volRoot, 0700))
		require.NoError(t, os.Mkdir(filepath.Join(volRoot, "real"), 0700))
		require.NoError(t, os.Symlink("real", filepath.Join(volRoot, "link")))

		_, _, err := driver.resolveSubvolumeDest(volRoot, "/link/target")
		require.Error(t, err)
	})

	t.Run("Volume top destination", func(t *testing.T) {
		base := t.TempDir()
		volRoot := filepath.Join(base, "vol")
		require.NoError(t, os.Mkdir(volRoot, 0700))

		dest, closer, err := driver.resolveSubvolumeDest(volRoot, "/")
		require.NoError(t, err)
		defer closer()

		require.Equal(t, volRoot, dest)
	})
}

func Test_instanceRootfsSubvolumePath(t *testing.T) {
	tests := []struct {
		subVolPath   string
		wantPath     string
		wantInRootfs bool
	}{
		{subVolPath: "/rootfs", wantPath: "/", wantInRootfs: true},
		{subVolPath: "/rootfs/var/lib/machines", wantPath: "/var/lib/machines", wantInRootfs: true},
		{subVolPath: "/templates/sub"},
		{subVolPath: "/rootfsx/sub"},
		{subVolPath: "/rootfs/../templates/sub"},
		{subVolPath: "/"},
	}

	for _, tt := range tests {
		t.Run(tt.subVolPath, func(t *testing.T) {
			path, inRootfs := instanceRootfsSubvolumePath(tt.subVolPath)
			require.Equal(t, tt.wantInRootfs, inRootfs)
			require.Equal(t, tt.wantPath, path)
		})
	}
}

// Test_btrfs_ioctlVolArgsSize asserts that the ioctl argument structures match the size encoded in the
// ioctl numbers they are passed to.
func Test_btrfs_ioctlVolArgsSize(t *testing.T) {
	ioctlSize := func(nr uint64) uintptr {
		return uintptr((nr >> 16) & 0x3fff)
	}

	require.Equal(t, ioctlSize(ioctlBtrfsSnapCreateV2), unsafe.Sizeof(btrfsIoctlVolArgsV2{}))
	require.Equal(t, ioctlSize(ioctlBtrfsSnapDestroy), unsafe.Sizeof(btrfsIoctlVolArgs{}))
	require.Equal(t, ioctlSize(ioctlBtrfsSetReceivedSubvol), unsafe.Sizeof(btrfsIoctlReceivedSubvolArgs{}))
}

// Test_btrfs_openVolumeDir asserts that nested subvolume paths are opened without following symlinks or
// leaving the volume, so that a symlink swapped in after listing cannot redirect an operation.
func Test_btrfs_openVolumeDir(t *testing.T) {
	base := t.TempDir()
	volRoot := filepath.Join(base, "vol")
	require.NoError(t, os.MkdirAll(filepath.Join(volRoot, "a", "b"), 0700))

	outside := filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "b"), 0700))

	require.NoError(t, os.Symlink(outside, filepath.Join(volRoot, "abs")))
	require.NoError(t, os.Symlink("../outside", filepath.Join(volRoot, "rel")))
	require.NoError(t, os.Symlink("b", filepath.Join(volRoot, "a", "inside")))

	tests := []struct {
		name    string
		subPath string
		wantErr bool
	}{
		{name: "Volume itself", subPath: "."},
		{name: "Nested directory", subPath: "a/b"},
		{name: "Absolute symlink leaving the volume", subPath: "abs/b", wantErr: true},
		{name: "Relative symlink leaving the volume", subPath: "rel/b", wantErr: true},
		{name: "Symlink as last component", subPath: "rel", wantErr: true},
		{name: "Symlink staying inside the volume", subPath: "a/inside", wantErr: true},
		{name: "Parent directory", subPath: "../outside", wantErr: true},
		{name: "Absolute path", subPath: outside, wantErr: true},
		{name: "Empty path", subPath: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := openVolumeDir(volRoot, tt.subPath)
			if tt.wantErr {
				require.Error(t, err)
				require.False(t, isNestedSubvolumeReadonly(volRoot, tt.subPath))
				_, err = checkNestedSubvolume(volRoot, "/"+tt.subPath)
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, filepath.Join(volRoot, tt.subPath), f.Name())
			require.NoError(t, f.Close())
		})
	}
}

// Test_openSubvolumeBeneath asserts that only a btrfs subvolume reached without following any
// symlink is accepted as a received subvolume. The subvolume cases need TMPDIR on btrfs and
// permission to create subvolumes, and are skipped otherwise.
func Test_openSubvolumeBeneath(t *testing.T) {
	root := t.TempDir()

	var statfs unix.Statfs_t
	err := unix.Statfs(root, &statfs)
	require.NoError(t, err)

	hasSubvolume := false
	if statfs.Type == unix.BTRFS_SUPER_MAGIC {
		err = exec.Command("btrfs", "subvolume", "create", filepath.Join(root, "subvol")).Run()
		hasSubvolume = err == nil
		if hasSubvolume {
			t.Cleanup(func() { _ = exec.Command("btrfs", "subvolume", "delete", filepath.Join(root, "subvol")).Run() })
		}
	}

	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "file"), nil, 0600))
	require.NoError(t, os.Symlink("subvol", filepath.Join(root, "link")))
	require.NoError(t, os.Symlink("/", filepath.Join(root, "abslink")))
	require.NoError(t, os.Symlink(".", filepath.Join(root, "dirlink")))

	tests := []struct {
		name         string
		path         string
		needsSubvol  bool
		wantAccepted bool
	}{
		{name: "Subvolume", path: "subvol", needsSubvol: true, wantAccepted: true},
		{name: "Plain directory", path: "dir"},
		{name: "Regular file", path: "file"},
		{name: "Symlink to subvolume", path: "link"},
		{name: "Symlink to host root", path: "abslink"},
		{name: "Subvolume through symlinked directory", path: "dirlink/subvol"},
		{name: "Missing", path: "missing"},
		{name: "Root itself", path: "."},
		{name: "Outside root", path: ".."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.needsSubvol && !hasSubvolume {
				t.Skip("Cannot create btrfs subvolumes in TMPDIR")
			}

			f, err := openSubvolumeBeneath(root, filepath.Join(root, tt.path))
			if !tt.wantAccepted {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.NoError(t, f.Close())
		})
	}
}
