//go:build !agent

package filesystem

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func scanTestWriteFile(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0755)
	require.NoError(t, err)

	err = os.WriteFile(path, []byte("test"), 0644)
	require.NoError(t, err)
}

func scanTestMkdir(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(path, 0755)
	require.NoError(t, err)
}

func scanTestSymlink(t *testing.T, target string, path string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0755)
	require.NoError(t, err)

	err = os.Symlink(target, path)
	require.NoError(t, err)
}

func scanTestMkfifo(t *testing.T, path string) {
	t.Helper()

	err := unix.Mkfifo(path, 0644)
	require.NoError(t, err)
}

// scanTestMockMknod writes a regular file with 0600 permissions. This avoids needing CAP_MKNOD for the unit test.
func scanTestMockMknod(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0755)
	require.NoError(t, err)

	err = os.WriteFile(path, []byte("dev"), 0600)
	require.NoError(t, err)
}

// isMockDeviceNode returns true if the file perms are 0600 (the perms that mock device node files have).
func isMockDeviceNode(info fs.FileInfo) bool {
	return info.Mode().Perm() == 0600
}

func TestSecurityScan(t *testing.T) {
	irregularMetadataErr := `Metadata file "metadata.yaml" is not a regular file`
	irregularBackupErr := `Metadata file "backup.yaml" is not a regular file`
	deviceNodeErr := "Untrusted file tree contains device node"

	tests := []struct {
		name    string
		isImage bool
		setup   func(t *testing.T, dir string)
		wantErr string
	}{
		// Happy path.
		{
			name:    "Empty tree (non-image)",
			isImage: false,
			setup:   func(t *testing.T, dir string) {},
		},
		{
			name:    "Empty tree (image)",
			isImage: true,
			setup:   func(t *testing.T, dir string) {},
		},
		{
			name:    "Nested regular files and directories (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "a.txt"))
				scanTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
				scanTestMkdir(t, filepath.Join(dir, "rootfs", "dev"))
			},
		},
		{
			name:    "Regular metadata files (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "metadata.yaml"))
				scanTestWriteFile(t, filepath.Join(dir, "backup.yaml"))
				scanTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
				scanTestMkdir(t, filepath.Join(dir, "templates"))
			},
		},
		{
			name:    "Missing metadata files are allowed (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
			},
		},
		{
			name:    "Symlink to device node is not followed (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestSymlink(t, "/dev/null", filepath.Join(dir, "rootfs", "dev", "null"))
			},
		},
		{
			name:    "Symlink to device node is not followed (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "metadata.yaml"))
				scanTestSymlink(t, "/dev/null", filepath.Join(dir, "rootfs", "dev", "null"))
			},
		},
		{
			name:    "Symlinked directory is not followed (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestSymlink(t, "/dev", filepath.Join(dir, "rootfs", "dev"))
			},
		},

		// Irregular metadata files.
		{
			name:    "Symlinked metadata.yaml (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "real.yaml"))
				scanTestSymlink(t, "real.yaml", filepath.Join(dir, "metadata.yaml"))
			},
			wantErr: irregularMetadataErr,
		},
		{
			name:    "Symlinked metadata.yaml pointing outside root (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestSymlink(t, "/etc/hostname", filepath.Join(dir, "metadata.yaml"))
			},
			wantErr: irregularMetadataErr,
		},
		{
			name:    "Dangling symlinked metadata.yaml (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestSymlink(t, "does-not-exist", filepath.Join(dir, "metadata.yaml"))
			},
			wantErr: irregularMetadataErr,
		},
		{
			name:    "Symlinked backup.yaml (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "metadata.yaml"))
				scanTestWriteFile(t, filepath.Join(dir, "real.yaml"))
				scanTestSymlink(t, "real.yaml", filepath.Join(dir, "backup.yaml"))
			},
			wantErr: irregularBackupErr,
		},
		{
			name:    "Directory metadata.yaml (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestMkdir(t, filepath.Join(dir, "metadata.yaml"))
			},
			wantErr: irregularMetadataErr,
		},
		{
			name:    "FIFO metadata.yaml (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestMkfifo(t, filepath.Join(dir, "metadata.yaml"))
			},
			wantErr: irregularMetadataErr,
		},
		{
			name:    "Symlinked metadata.yaml is ignored (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "real.yaml"))
				scanTestSymlink(t, "real.yaml", filepath.Join(dir, "metadata.yaml"))
				scanTestSymlink(t, "real.yaml", filepath.Join(dir, "backup.yaml"))
			},
		},
		{
			name:    "Directory metadata.yaml is ignored (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestMkdir(t, filepath.Join(dir, "metadata.yaml"))
			},
		},
		{
			name:    "FIFO metadata.yaml is ignored (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestMkfifo(t, filepath.Join(dir, "metadata.yaml"))
			},
		},

		// Device nodes.
		{
			name:    "Character device at top level (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestMockMknod(t, filepath.Join(dir, "null"))
			},
			wantErr: deviceNodeErr,
		},
		{
			name:    "Character device at top level (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "metadata.yaml"))
				scanTestMockMknod(t, filepath.Join(dir, "null"))
			},
			wantErr: deviceNodeErr,
		},
		{
			name:    "Nested block device (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
				scanTestMockMknod(t, filepath.Join(dir, "rootfs", "dev", "loop0"))
			},
			wantErr: deviceNodeErr,
		},
		{
			name:    "Nested block device (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "metadata.yaml"))
				scanTestWriteFile(t, filepath.Join(dir, "backup.yaml"))
				scanTestMockMknod(t, filepath.Join(dir, "rootfs", "dev", "loop0"))
			},
			wantErr: deviceNodeErr,
		},
		{
			name:    "Device node with irregular metadata reports metadata error first (image)",
			isImage: true,
			setup: func(t *testing.T, dir string) {
				scanTestMkdir(t, filepath.Join(dir, "metadata.yaml"))
				scanTestMockMknod(t, filepath.Join(dir, "rootfs", "dev", "null"))
			},
			wantErr: irregularMetadataErr,
		},
		{
			name:    "Device node with irregular metadata reports device error (non-image)",
			isImage: false,
			setup: func(t *testing.T, dir string) {
				scanTestMkdir(t, filepath.Join(dir, "metadata.yaml"))
				scanTestMockMknod(t, filepath.Join(dir, "rootfs", "dev", "null"))
			},
			wantErr: deviceNodeErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.setup(t, dir)

			err := securityScan(dir, tt.isImage, isMockDeviceNode)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestSecurityScanAllowsWhiteouts(t *testing.T) {
	for _, isImage := range []bool{false, true} {
		dir := t.TempDir()
		scanTestMkdir(t, filepath.Join(dir, "rootfs", "etc"))

		// Creating a whiteout (0:0 character device) does not require CAP_MKNOD since Linux 5.8.
		err := unix.Mknod(filepath.Join(dir, "rootfs", "etc", "removed"), unix.S_IFCHR, 0)
		if err != nil {
			t.Skipf("Cannot create whiteout device: %v", err)
		}

		err = SecurityScan(dir, isImage)
		require.NoError(t, err)
	}
}

func TestSecurityScanMissingRoot(t *testing.T) {
	for _, isImage := range []bool{false, true} {
		err := SecurityScan(filepath.Join(t.TempDir(), "does-not-exist"), isImage)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestSanitizeReceivedVolume(t *testing.T) {
	uid := os.Getuid()
	gid := os.Getgid()

	t.Run("instance volume restores mount path permissions", func(t *testing.T) {
		dir := t.TempDir()
		scanTestWriteFile(t, filepath.Join(dir, "config"))
		scanTestWriteFile(t, filepath.Join(dir, "rootfs", "config"))
		require.NoError(t, os.Chmod(dir, 0o777))

		require.NoError(t, sanitizeReceivedVolume(dir, true, false, uid, gid, 0o700, isMockDeviceNode))

		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		assert.NoFileExists(t, filepath.Join(dir, "config"))
		assert.FileExists(t, filepath.Join(dir, "rootfs", "config"))
	})

	t.Run("custom volume preserves mount path permissions", func(t *testing.T) {
		dir := t.TempDir()
		scanTestWriteFile(t, filepath.Join(dir, "config"))
		scanTestSymlink(t, "/etc/shadow", filepath.Join(dir, "templates", "shadow.tpl"))
		require.NoError(t, os.Chmod(dir, 0o750))

		require.NoError(t, sanitizeReceivedVolume(dir, false, false, uid, gid, 0o700, isMockDeviceNode))

		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
		assert.FileExists(t, filepath.Join(dir, "config"))
	})

	t.Run("rejects device nodes and irregular metadata after locking mount path", func(t *testing.T) {
		dir := t.TempDir()
		scanTestMockMknod(t, filepath.Join(dir, "rootfs", "devnode"))
		require.NoError(t, os.Chmod(dir, 0o777))

		err := sanitizeReceivedVolume(dir, true, false, uid, gid, 0o700, isMockDeviceNode)
		require.ErrorContains(t, err, "Untrusted file tree contains device node")

		// Mount path permissions are restored even when the scan rejects the received tree.
		info, statErr := os.Stat(dir)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

		symDir := t.TempDir()
		scanTestSymlink(t, "/etc/shadow", filepath.Join(symDir, "root.img"))
		err = sanitizeReceivedVolume(symDir, true, false, uid, gid, 0o700, isMockDeviceNode)
		require.ErrorContains(t, err, `Metadata file "root.img" is not a regular file`)
	})

	t.Run("rejects disallowed instance metadata while allowing VM NVRAM symlink", func(t *testing.T) {
		tplDir := t.TempDir()
		scanTestSymlink(t, "/etc/shadow", filepath.Join(tplDir, "templates", "shadow.tpl"))
		err := sanitizeReceivedVolume(tplDir, true, false, uid, gid, 0o700, isMockDeviceNode)
		require.ErrorContains(t, err, "Instance metadata contained disallowed entries")
		_, statErr := os.Lstat(filepath.Join(tplDir, "templates", "shadow.tpl"))
		require.ErrorIs(t, statErr, os.ErrNotExist)

		hardlinkDir := t.TempDir()
		scanTestWriteFile(t, filepath.Join(hardlinkDir, "rootfs", "guestfile"))
		require.NoError(t, os.Link(filepath.Join(hardlinkDir, "rootfs", "guestfile"), filepath.Join(hardlinkDir, "metadata.yaml")))
		err = sanitizeReceivedVolume(hardlinkDir, true, false, uid, gid, 0o700, isMockDeviceNode)
		require.ErrorContains(t, err, "Instance metadata contained disallowed entries")
		_, statErr = os.Lstat(filepath.Join(hardlinkDir, "metadata.yaml"))
		require.ErrorIs(t, statErr, os.ErrNotExist)

		vmDir := t.TempDir()
		scanTestWriteFile(t, filepath.Join(vmDir, "OVMF_VARS.fd"))
		scanTestSymlink(t, "OVMF_VARS.fd", filepath.Join(vmDir, "qemu.nvram"))
		require.NoError(t, sanitizeReceivedVolume(vmDir, true, true, uid, gid, 0o700, isMockDeviceNode))

		err = sanitizeReceivedVolume(vmDir, true, false, uid, gid, 0o700, isMockDeviceNode)
		require.ErrorContains(t, err, "Instance metadata contained disallowed entries")
	})
}

func TestSanitizeReceivedCRIUDir(t *testing.T) {
	uid := os.Getuid()
	gid := os.Getgid()

	t.Run("restores permissions and allows regular files and sibling parent symlinks", func(t *testing.T) {
		dir := t.TempDir()
		scanTestWriteFile(t, filepath.Join(dir, "action.sh"))
		scanTestWriteFile(t, filepath.Join(dir, "001", "pages-1.img"))
		scanTestWriteFile(t, filepath.Join(dir, "final", "core-1.img"))
		scanTestSymlink(t, "../001", filepath.Join(dir, "final", "parent"))
		require.NoError(t, os.Chmod(dir, 0o777))

		require.NoError(t, sanitizeReceivedCRIUDir(dir, uid, gid, 0o700))

		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		_, err = os.Lstat(filepath.Join(dir, "final", "parent"))
		require.NoError(t, err)
	})

	t.Run("rejects disallowed symlinks, hard links, and special files while locking directory", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, dir string) string
		}{
			{
				name: "external symlink",
				setup: func(t *testing.T, dir string) string {
					p := filepath.Join(dir, "final", "restore.log")
					scanTestSymlink(t, "/etc/shadow", p)
					return p
				},
			},
			{
				name: "escaping parent symlink",
				setup: func(t *testing.T, dir string) string {
					p := filepath.Join(dir, "final", "parent")
					scanTestSymlink(t, "../../outside", p)
					return p
				},
			},
			{
				name: "self-referential parent symlink",
				setup: func(t *testing.T, dir string) string {
					p := filepath.Join(dir, "final", "parent")
					scanTestSymlink(t, "../final", p)
					return p
				},
			},
			{
				name: "dangling parent symlink",
				setup: func(t *testing.T, dir string) string {
					p := filepath.Join(dir, "final", "parent")
					scanTestSymlink(t, "../001", p)
					return p
				},
			},
			{
				name: "parent symlink targeting symlink",
				setup: func(t *testing.T, dir string) string {
					scanTestSymlink(t, "/etc", filepath.Join(dir, "001"))
					p := filepath.Join(dir, "final", "parent")
					scanTestSymlink(t, "../001", p)
					return p
				},
			},
			{
				name: "root-level parent symlink",
				setup: func(t *testing.T, dir string) string {
					scanTestMkdir(t, filepath.Join(dir, "001"))
					p := filepath.Join(dir, "parent")
					scanTestSymlink(t, "../001", p)
					return p
				},
			},
			{
				name: "hard-linked file",
				setup: func(t *testing.T, dir string) string {
					outside := filepath.Join(t.TempDir(), "outside")
					scanTestWriteFile(t, outside)
					dst := filepath.Join(dir, "final", "pages-1.img")
					scanTestMkdir(t, filepath.Dir(dst))
					require.NoError(t, os.Link(outside, dst))
					return dst
				},
			},
			{
				name: "fifo",
				setup: func(t *testing.T, dir string) string {
					scanTestMkdir(t, filepath.Join(dir, "final"))
					p := filepath.Join(dir, "final", "pipe")
					scanTestMkfifo(t, p)
					return p
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				badPath := tc.setup(t, dir)
				require.NoError(t, os.Chmod(dir, 0o777))

				err := sanitizeReceivedCRIUDir(dir, uid, gid, 0o700)
				require.ErrorContains(t, err, "CRIU state directory contained disallowed entries")

				info, statErr := os.Stat(dir)
				require.NoError(t, statErr)
				assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

				_, statErr = os.Lstat(badPath)
				require.ErrorIs(t, statErr, os.ErrNotExist)
			})
		}
	})
}

func TestRemoveDeviceNodes(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, dir string)
		wantRemoved []string
		wantKept    []string
	}{
		{
			name:     "No device nodes",
			setup:    func(t *testing.T, dir string) { scanTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname")) },
			wantKept: []string{"rootfs/etc/hostname"},
		},
		{
			name: "Nested device nodes are removed",
			setup: func(t *testing.T, dir string) {
				scanTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
				scanTestMockMknod(t, filepath.Join(dir, "null"))
				scanTestMockMknod(t, filepath.Join(dir, "rootfs", "dev", "loop0"))
			},
			wantRemoved: []string{"null", "rootfs/dev/loop0"},
			wantKept:    []string{"rootfs/etc/hostname", "rootfs/dev"},
		},
		{
			name: "Symlinked directory is not followed",
			setup: func(t *testing.T, dir string) {
				outside := t.TempDir()
				scanTestMockMknod(t, filepath.Join(outside, "null"))
				scanTestSymlink(t, outside, filepath.Join(dir, "rootfs", "dev"))
			},
			wantKept: []string{"rootfs/dev"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.setup(t, dir)

			removed, err := removeDeviceNodes(dir, isMockDeviceNode)
			require.NoError(t, err)
			require.ElementsMatch(t, tt.wantRemoved, removed)

			for _, path := range tt.wantRemoved {
				_, err := os.Lstat(filepath.Join(dir, path))
				require.ErrorIs(t, err, os.ErrNotExist)
			}

			for _, path := range tt.wantKept {
				_, err := os.Lstat(filepath.Join(dir, path))
				require.NoError(t, err)
			}

			err = securityScan(dir, false, isMockDeviceNode)
			require.NoError(t, err)
		})
	}
}

func TestRemoveDeviceNodesContinuesPastErrors(t *testing.T) {
	dir := t.TempDir()

	// A non-empty directory with mock device node permissions cannot be removed (and cannot be read unless root).
	stuck := filepath.Join(dir, "a-stuck")
	scanTestWriteFile(t, filepath.Join(stuck, "file"))
	err := os.Chmod(stuck, 0600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chmod(stuck, 0755) })

	scanTestMockMknod(t, filepath.Join(dir, "z-null"))

	removed, err := removeDeviceNodes(dir, isMockDeviceNode)
	require.ErrorContains(t, err, `"a-stuck"`)
	require.Equal(t, []string{"z-null"}, removed)

	_, err = os.Lstat(filepath.Join(dir, "z-null"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRemoveDeviceNodesKeepsWhiteouts(t *testing.T) {
	dir := t.TempDir()
	whiteout := filepath.Join(dir, "removed")

	// Creating a whiteout (0:0 character device) does not require CAP_MKNOD since Linux 5.8.
	err := unix.Mknod(whiteout, unix.S_IFCHR, 0)
	if err != nil {
		t.Skipf("Cannot create whiteout device: %v", err)
	}

	removed, err := RemoveDeviceNodes(dir)
	require.NoError(t, err)
	require.Empty(t, removed)

	_, err = os.Lstat(whiteout)
	require.NoError(t, err)
}
