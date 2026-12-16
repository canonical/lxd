package drivers

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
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
	initVolume := func(Volume) (revert.Hook, error) {
		require.NoError(t, os.WriteFile(data, []byte("change"), 0o600))
		require.NoError(t, os.Chtimes(data, info.ModTime(), info.ModTime()))
		require.NoError(t, os.WriteFile(filepath.Join(vol.MountPath(), "partial"), nil, 0o600))
		return nil, nil
	}

	conn, peer := net.Pipe()
	defer func() { _ = conn.Close() }()
	require.NoError(t, peer.Close())

	args := migration.VolumeTargetArgs{Refresh: true, MigrationType: migration.Type{FSType: migration.MigrationFSType_RSYNC}}
	_, err = genericVFSCreateVolumeFromMigration(d, initVolume, NewVolumeCopy(vol), conn, args, nil, nil)
	require.ErrorContains(t, err, "Rsync receive failed")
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
	err := d.CreateVolumeFromMigration(NewVolumeCopy(vol), nil, args, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires rsync 3.1.3")
	require.NoDirExists(t, vol.MountPath())

	err = d.RestoreVolume(vol, Volume{}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires rsync 3.1.3")
}
