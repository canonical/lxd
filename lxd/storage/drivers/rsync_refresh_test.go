package drivers

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/shared/logger"
)

func TestInterruptedRsyncRefresh(t *testing.T) {
	t.Setenv("LXD_DIR", t.TempDir())
	d := &dir{common: common{name: "pool", logger: logger.Log}}
	vol := NewVolume(d, d.name, VolumeTypeCustom, ContentTypeFS, "target", nil, nil)
	require.NoError(t, os.MkdirAll(vol.MountPath(), 0o700))
	snapDir := GetVolumeSnapshotDir(d.name, vol.volType, vol.name)
	require.NoError(t, os.MkdirAll(filepath.Dir(snapDir), 0o700))

	data := filepath.Join(vol.MountPath(), "data")
	require.NoError(t, os.WriteFile(data, []byte("before"), 0o600))
	info, err := os.Stat(data)
	require.NoError(t, err)

	// Change existing data before the interrupted receive. Equal size and mtime
	// must not cause rsync's quick check to skip the file during restoration.
	initVolume := func(Volume) (func(), error) {
		require.NoError(t, os.WriteFile(data, []byte("change"), 0o600))
		require.NoError(t, os.Chtimes(data, info.ModTime(), info.ModTime()))
		require.NoError(t, os.WriteFile(filepath.Join(vol.MountPath(), "partial"), nil, 0o600))
		return nil, nil
	}

	conn, peer := net.Pipe()
	defer func() { _ = conn.Close() }()
	require.NoError(t, peer.Close())

	args := migration.VolumeTargetArgs{Refresh: true, MigrationType: migration.Type{FSType: migration.MigrationFSType_RSYNC}}
	err = genericVFSCreateVolumeFromMigration(d, initVolume, vol, conn, args, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Rsync receive failed")
	contents, err := os.ReadFile(data)
	require.NoError(t, err)
	require.Equal(t, "before", string(contents))
	require.NoFileExists(t, filepath.Join(vol.MountPath(), "partial"))
	require.NoDirExists(t, snapDir)
}

func TestCephFSRequiresRsyncXattrFilters(t *testing.T) {
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "rsync"), []byte("#!/bin/sh\necho 'rsync  version 3.1.2  protocol version 31'\n"), 0o755))
	t.Setenv("PATH", binDir)
	t.Setenv("LXD_DIR", t.TempDir())

	d := &cephfs{common: common{name: "pool", logger: logger.Log}}
	vol := NewVolume(d, d.name, VolumeTypeCustom, ContentTypeFS, "target", nil, nil)
	args := migration.VolumeTargetArgs{Refresh: true, MigrationType: migration.Type{FSType: migration.MigrationFSType_RSYNC}}
	err := d.CreateVolumeFromMigration(vol, nil, args, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires rsync 3.1.3")
	require.NoDirExists(t, vol.MountPath())

	err = d.RestoreVolume(vol, "snap0", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires rsync 3.1.3")
}

func TestCephFSRefreshRollback(t *testing.T) {
	t.Setenv("LXD_DIR", t.TempDir())
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "rsync"), []byte("#!/bin/sh\necho 'rsync  version 3.1.3  protocol version 31'\n"), 0o755))
	t.Setenv("PATH", binDir)

	d := &cephfs{common: common{name: "pool", logger: logger.Log}}
	vol := NewVolume(d, d.name, VolumeTypeCustom, ContentTypeFS, "target", nil, nil)
	nativeDir := filepath.Join(vol.MountPath(), ".snap")
	require.NoError(t, os.MkdirAll(nativeDir, 0o700))
	snapDir := GetVolumeSnapshotDir(d.name, vol.volType, vol.name)
	require.NoError(t, os.MkdirAll(filepath.Dir(snapDir), 0o700))

	finish, err := protectRsyncRefresh(d, vol, nil, nil)
	require.NoError(t, err)
	snapshots, err := os.ReadDir(nativeDir)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	snapshotPath := filepath.Join(nativeDir, snapshots[0].Name())

	// Check the restore command at the rsync boundary. A refused restore must
	// leave the original snapshot available for recovery.
	previous := rsync.RunWrapper
	t.Cleanup(func() { rsync.RunWrapper = previous })
	called := false
	rsync.RunWrapper = func(cmd *exec.Cmd, source string, destination string, socket string, xattrs bool) (func(), error) {
		called = true
		require.Equal(t, snapshotPath+"/", source)
		require.Equal(t, vol.MountPath(), destination)
		require.True(t, xattrs)
		for _, arg := range []string{"--checksum", "--filter=-x security.selinux", "--filter=-x ceph.*", "--filter=-x system.*"} {
			require.Contains(t, cmd.Args, arg)
		}

		return nil, os.ErrPermission
	}

	err = finish(errors.New("interrupted receive"))
	require.True(t, called)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed restoring pre-refresh snapshot")
	require.Contains(t, err.Error(), snapshots[0].Name())
	require.DirExists(t, snapshotPath)
}
