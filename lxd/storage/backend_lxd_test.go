package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/shared/logger"
)

// TestRenameCustomVolumeSnapshotInvalidName checks that the backend refuses a new snapshot name that
// could escape the snapshot directory before it reaches the database or the driver.
func TestRenameCustomVolumeSnapshotInvalidName(t *testing.T) {
	require.NoError(t, logger.InitLogger("", "", true, true, nil))

	// The backend has no state or driver, so any call that gets past the name check would panic.
	b := &lxdBackend{logger: logger.AddContext(logger.Ctx{})}

	for _, newName := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		err := b.RenameCustomVolumeSnapshot(context.Background(), "default", "vol/snap0", newName, nil)
		require.ErrorContains(t, err, "snapshot name", "new snapshot name %q", newName)
	}
}

// TestCreateCustomVolumeSnapshotInvalidName checks that the backend refuses a snapshot name that
// could escape the snapshot directory, such as one expanded from snapshots.pattern.
func TestCreateCustomVolumeSnapshotInvalidName(t *testing.T) {
	require.NoError(t, logger.InitLogger("", "", true, true, nil))

	// The backend has no state or driver, so any call that gets past the name check would panic.
	b := &lxdBackend{logger: logger.AddContext(logger.Ctx{})}

	for _, newName := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		_, err := b.CreateCustomVolumeSnapshot(context.Background(), "default", "vol", newName, "", nil, nil)
		require.ErrorContains(t, err, "snapshot name", "new snapshot name %q", newName)
	}
}

func TestCheckMetadata(t *testing.T) {
	t.Run("strips disallowed entries on VM while keeping valid NVRAM symlink and rootfs", func(t *testing.T) {
		dir := t.TempDir()

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "rootfs"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "config"), 0o755))

		// Entries that must be kept.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "metadata.yaml"), []byte("a"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "hosts.tpl"), []byte("a"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "OVMF_VARS.fd"), []byte("vars"), 0o644))
		require.NoError(t, os.Symlink("OVMF_VARS.fd", filepath.Join(dir, "qemu.nvram")))

		// The guest rootfs is left alone, even with symlinks, FIFOs and hard links.
		require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(dir, "rootfs", "link")))
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "rootfs", "fifo"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "rootfs", "guestfile"), []byte("g"), 0o644))

		// Entries that must be removed: FIFO, symlink, hard link into rootfs, and misplaced qemu.nvram.
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "backup.yaml"), 0o644))
		require.NoError(t, os.Symlink("/etc/shadow", filepath.Join(dir, "templates", "shadow.tpl")))
		require.NoError(t, os.Link(filepath.Join(dir, "rootfs", "guestfile"), filepath.Join(dir, "templates", "linked.tpl")))
		require.NoError(t, os.Symlink("/etc/shadow", filepath.Join(dir, "config", "qemu.nvram")))

		disallowed, err := filesystem.CheckInstanceMetadata(dir, true, true)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{
			"backup.yaml",
			filepath.Join("templates", "shadow.tpl"),
			filepath.Join("templates", "linked.tpl"),
			filepath.Join("config", "qemu.nvram"),
		}, disallowed)

		for _, name := range []string{"metadata.yaml", "templates/hosts.tpl", "OVMF_VARS.fd", "qemu.nvram", "rootfs/link", "rootfs/fifo", "rootfs/guestfile"} {
			_, err = os.Lstat(filepath.Join(dir, name))
			require.NoError(t, err, name)
		}

		for _, name := range []string{"backup.yaml", "templates/shadow.tpl", "templates/linked.tpl", "config/qemu.nvram"} {
			_, err = os.Lstat(filepath.Join(dir, name))
			require.ErrorIs(t, err, os.ErrNotExist, name)
		}
	})

	t.Run("rejects qemu.nvram on containers and non-firmware targets on VMs", func(t *testing.T) {
		// On a container, qemu.nvram is not allowed even with a valid firmware name.
		ctDir := t.TempDir()
		require.NoError(t, os.Symlink("OVMF_VARS.fd", filepath.Join(ctDir, "qemu.nvram")))

		disallowed, err := filesystem.CheckInstanceMetadata(ctDir, false, true)
		require.NoError(t, err)
		require.Equal(t, []string{"qemu.nvram"}, disallowed)

		// On a VM, qemu.nvram pointing to backup.yaml or an external path is rejected.
		for _, target := range []string{"backup.yaml", "metadata.yaml", "qemu.nvram", "/etc/shadow", "../OVMF_VARS.fd"} {
			vmDir := t.TempDir()
			require.NoError(t, os.Symlink(target, filepath.Join(vmDir, "qemu.nvram")))

			disallowed, err := filesystem.CheckInstanceMetadata(vmDir, true, true)
			require.NoError(t, err, target)
			require.Equal(t, []string{"qemu.nvram"}, disallowed, target)
		}
	})

	t.Run("rejects rootfs symlink and supports read-only inspection", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Symlink("/etc", filepath.Join(dir, "rootfs")))
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644))

		// Read-only mode reports entries without removing them.
		disallowed, err := filesystem.CheckInstanceMetadata(dir, false, false)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"rootfs", "pipe"}, disallowed)

		for _, name := range []string{"rootfs", "pipe"} {
			_, err = os.Lstat(filepath.Join(dir, name))
			require.NoError(t, err, name)
		}
	})
	t.Run("strips entries past an over-long path", func(t *testing.T) {
		dir := t.TempDir()

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)

		defer func() { _ = root.Close() }()

		// A directory tree whose absolute path exceeds PATH_MAX, sorted before everything else.
		deep := strings.TrimSuffix(strings.Repeat(strings.Repeat("a", 243)+"/", 17), "/")
		require.NoError(t, root.MkdirAll(deep, 0o755))
		require.Greater(t, len(filepath.Join(dir, deep)), syscall.PathMax)
		require.NoError(t, root.Symlink("/", filepath.Join(deep, "link")))
		require.NoError(t, root.WriteFile(filepath.Join(deep, "file"), []byte("a"), 0o644))

		// Entries that must be removed, sorted after the deep tree.
		require.NoError(t, root.Symlink("/", "rootfs"))
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644))
		require.NoError(t, root.Mkdir("templates", 0o755))
		require.NoError(t, root.Symlink("/etc/shadow", filepath.Join("templates", "shadow.tpl")))

		disallowed, err := filesystem.CheckInstanceMetadata(dir, false, true)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{
			filepath.Join(deep, "link"),
			"rootfs",
			"pipe",
			filepath.Join("templates", "shadow.tpl"),
		}, disallowed)

		for _, name := range disallowed {
			_, err = root.Lstat(name)
			require.ErrorIs(t, err, os.ErrNotExist, name)
		}

		for _, name := range []string{filepath.Join(deep, "file"), "templates"} {
			_, err = root.Lstat(name)
			require.NoError(t, err, name)
		}
	})

	t.Run("keeps stripping past an unreadable directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("Directory permissions do not apply to root")
		}

		dir := t.TempDir()

		// An unreadable directory sorted before an entry that must be removed.
		require.NoError(t, os.Mkdir(filepath.Join(dir, "a"), 0o755))
		require.NoError(t, os.Symlink("/", filepath.Join(dir, "rootfs")))
		require.NoError(t, os.Chmod(filepath.Join(dir, "a"), 0))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "a"), 0o755) })

		disallowed, err := filesystem.CheckInstanceMetadata(dir, false, true)
		require.ErrorIs(t, err, os.ErrPermission)
		require.Equal(t, []string{"rootfs"}, disallowed)

		_, err = os.Lstat(filepath.Join(dir, "rootfs"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}
