package drivers

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/linux"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared/logger"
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

// Test_btrfs_validateReturnedSubvolumes asserts that a migration refresh reply may only include
// subvolumes the source offered in the first place.
func Test_btrfs_validateReturnedSubvolumes(t *testing.T) {
	driver := &btrfs{}

	sent := []BTRFSSubVolume{
		{Snapshot: "", Path: "/", UUID: "uuid-root", Readonly: false},
		{Snapshot: "", Path: "/foo", UUID: "uuid-foo", Readonly: true},
		{Snapshot: "snap0", Path: "/", UUID: "uuid-snap0", Readonly: true},
	}

	tests := []struct {
		name      string
		returned  []BTRFSSubVolume
		wantError string
	}{
		{
			name:     "Empty reply",
			returned: nil,
		},
		{
			name: "Subset of offered entries, readonly ignored",
			returned: []BTRFSSubVolume{
				{Snapshot: "", Path: "/", UUID: "uuid-root"},
				{Snapshot: "snap0", Path: "/", UUID: "uuid-snap0"},
			},
		},
		{
			name: "Lexically local path the source never offered is rejected",
			returned: []BTRFSSubVolume{
				{Snapshot: "", Path: "/evil", UUID: "uuid-root"},
			},
			wantError: `Returned subvolume path "/evil" (snapshot "") was not offered by the source`,
		},
		{
			name: "Offered path with a different UUID is rejected",
			returned: []BTRFSSubVolume{
				{Snapshot: "", Path: "/foo", UUID: "uuid-forged"},
			},
			wantError: `Returned subvolume path "/foo" (snapshot "") was not offered by the source`,
		},
		{
			name: "Offered path under a different snapshot is rejected",
			returned: []BTRFSSubVolume{
				{Snapshot: "snap0", Path: "/foo", UUID: "uuid-foo"},
			},
			wantError: `Returned subvolume path "/foo" (snapshot "snap0") was not offered by the source`,
		},
		{
			name: "One crafted entry among valid ones is rejected",
			returned: []BTRFSSubVolume{
				{Snapshot: "", Path: "/", UUID: "uuid-root"},
				{Snapshot: "", Path: "/foo", UUID: "uuid-foo"},
				{Snapshot: "", Path: "/foo/../../etc", UUID: "uuid-foo"},
			},
			wantError: `Returned subvolume path "/foo/../../etc" (snapshot "") was not offered by the source`,
		},
		{
			name: "Offered entry returned more than once is rejected",
			returned: []BTRFSSubVolume{
				{Snapshot: "snap0", Path: "/", UUID: "uuid-snap0"},
				{Snapshot: "", Path: "/", UUID: "uuid-root"},
				{Snapshot: "snap0", Path: "/", UUID: "uuid-snap0"},
			},
			wantError: `Returned subvolume path "/" (snapshot "snap0") more than once`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := driver.validateReturnedSubvolumes(sent, test.returned)
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test_btrfs_resolveSubvolumeDest asserts that the destination resolves within the volume,
// and that a symlink cannot redirect it outside the volume.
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

	t.Run("In-bounds symlink is followed but stays within the volume", func(t *testing.T) {
		base := t.TempDir()
		volRoot := filepath.Join(base, "vol")
		require.NoError(t, os.Mkdir(volRoot, 0700))
		require.NoError(t, os.Mkdir(filepath.Join(volRoot, "real"), 0700))
		require.NoError(t, os.Symlink("real", filepath.Join(volRoot, "link")))

		src := filepath.Join(base, "src")
		require.NoError(t, os.Mkdir(src, 0700))

		dest, closer, err := driver.resolveSubvolumeDest(volRoot, "/link/target")
		require.NoError(t, err)
		defer closer()

		require.NoError(t, os.Rename(src, dest))
		require.DirExists(t, filepath.Join(volRoot, "real", "target"))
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

	require.Equal(t, ioctlSize(linux.IoctlBtrfsSnapCreateV2), unsafe.Sizeof(btrfsIoctlVolArgsV2{}))
	require.Equal(t, ioctlSize(linux.IoctlBtrfsSnapDestroy), unsafe.Sizeof(btrfsIoctlVolArgs{}))
}

// Test_btrfs_parseSubvolumeList asserts that entries forged with a line break in a subvolume name cannot
// make the listing return paths outside the volume or the same path twice.
func Test_btrfs_parseSubvolumeList(t *testing.T) {
	output := strings.Join([]string{
		"ID 256 gen 10 top level 5 path containers/c1",
		"ID 257 gen 11 top level 256 path containers/c1/rootfs/a",
		"ID 258 gen 12 top level 257 path containers/c1/rootfs/a/b",
		"ID 259 gen 13 top level 5 path containers/c2",
		"ID 260 gen 14 top level 256 path containers/c1/rootfs/x y",
		"ID 1 gen 1 top level 5 path containers/c1/../c2",
		"ID 1 gen 1 top level 5 path containers/c1/rootfs/../../c2",
		"ID 1 gen 1 top level 5 path containers/c1/rootfs/a",
		"ID 1 gen 1 top level 5 path containers/c1/rootfs/a//b",
		"ID 1 gen 1 top level 5 path containers/c1/rootfs/./c",
		"ID 1 gen 1 top level 5 path containers/c1/rootfs/d/",
		"ID 1 gen 1 top level 5 path containers/c1/",
		"ID 1 gen 1 top level 5 path containers/c10/rootfs",
		"ID 261 gen 15 top level 256 path containers/c1/rootfs/e",
	}, "\n")

	result := parseSubvolumeList(strings.NewReader(output), "containers/c1/")
	require.Equal(t, []string{"rootfs/a", "rootfs/a/b", "rootfs/e"}, result)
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
				require.False(t, isSubvolumeBeneath(volRoot, tt.subPath))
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

// Test_btrfs_deleteReceivedSubvolume asserts that the cleanup of received subvolumes does not follow a
// symlink that a later stream left in place of a received subvolume or of a directory leading to it. The
// subvolume case needs TMPDIR on btrfs and permission to create subvolumes, and is skipped otherwise.
func Test_btrfs_deleteReceivedSubvolume(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "migration")
	outside := filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "snap0"), 0700))
	require.NoError(t, os.MkdirAll(outside, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "victim"), nil, 0640))

	require.NoError(t, os.Symlink(filepath.Join(outside, "victim"), filepath.Join(root, "snap0", "victim")))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "snap1")))

	driver := &btrfs{common{state: &state.State{OS: &sys.OS{}}, logger: logger.AddContext(logger.Ctx{})}}

	for _, path := range []string{filepath.Join(root, "snap0", "victim"), filepath.Join(root, "snap1", "victim")} {
		require.Error(t, driver.deleteReceivedSubvolume(root, path))

		info, err := os.Stat(filepath.Join(outside, "victim"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0640), info.Mode().Perm())
	}

	var statfs unix.Statfs_t
	require.NoError(t, unix.Statfs(root, &statfs))
	if statfs.Type != unix.BTRFS_SUPER_MAGIC {
		t.Skip("TMPDIR is not on btrfs")
	}

	subVol := filepath.Join(root, "snap0", "subvol")
	err := exec.Command("btrfs", "subvolume", "create", subVol).Run()
	if err != nil {
		t.Skip("Cannot create btrfs subvolumes in TMPDIR")
	}

	t.Cleanup(func() { _ = exec.Command("btrfs", "subvolume", "delete", subVol).Run() })

	require.NoError(t, exec.Command("btrfs", "property", "set", "-ts", subVol, "ro", "true").Run())
	require.NoError(t, driver.deleteReceivedSubvolume(root, subVol))
	require.NoFileExists(t, subVol)
}

// Test_btrfs_deleteReceivedSubvolumes asserts that every subvolume left beneath the receive directory is
// deleted, including nested ones that are not recorded, and that a symlink to a subvolume outside it is not
// followed. It walks the tree as when running in a user namespace, needs TMPDIR on btrfs and permission to
// create subvolumes, and is skipped otherwise.
func Test_btrfs_deleteReceivedSubvolumes(t *testing.T) {
	lxdDir := t.TempDir()
	t.Setenv("LXD_DIR", lxdDir)

	var statfs unix.Statfs_t
	require.NoError(t, unix.Statfs(lxdDir, &statfs))
	if statfs.Type != unix.BTRFS_SUPER_MAGIC {
		t.Skip("TMPDIR is not on btrfs")
	}

	root := filepath.Join(lxdDir, "storage-pools", "pool", "containers", "migration.1")
	outside := filepath.Join(lxdDir, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "snap0", "dir"), 0700))

	subVols := []string{outside, filepath.Join(root, "a"), filepath.Join(root, "a", "nested"), filepath.Join(root, "snap0", "dir", "b")}
	for _, subVol := range subVols {
		err := exec.Command("btrfs", "subvolume", "create", subVol).Run()
		if err != nil {
			t.Skip("Cannot create btrfs subvolumes in TMPDIR")
		}

		t.Cleanup(func() { _ = exec.Command("btrfs", "subvolume", "delete", subVol).Run() })
	}

	require.NoError(t, os.Symlink(outside, filepath.Join(root, "snap0", "link")))

	driver := &btrfs{common{name: "pool", state: &state.State{OS: &sys.OS{RunningInUserNS: true}}, logger: logger.AddContext(logger.Ctx{})}}
	driver.deleteReceivedSubvolumes(root)

	for _, subVol := range subVols[1:] {
		require.NoDirExists(t, subVol)
	}

	require.DirExists(t, outside)
}
