package device

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/shared/api"
)

func TestDiskSourceIsCeph(t *testing.T) {
	tests := []struct {
		name       string
		config     deviceConfig.Device
		wantCeph   bool
		wantCephFS bool
	}{
		{"ceph source", deviceConfig.Device{"source": "ceph:pool/image"}, true, false},
		{"cephfs source", deviceConfig.Device{"source": "cephfs:fs/path"}, false, true},
		{"local path", deviceConfig.Device{"source": "/mnt/data"}, false, false},
		{"custom volume named like a ceph source", deviceConfig.Device{"pool": "default", "source": "ceph:pool/image"}, false, false},
		{"custom volume named like a cephfs source", deviceConfig.Device{"pool": "default", "source": "cephfs:fs/path"}, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &disk{}
			d.config = tt.config

			if d.sourceIsCeph() != tt.wantCeph {
				t.Errorf("sourceIsCeph() = %v, want %v", d.sourceIsCeph(), tt.wantCeph)
			}

			if d.sourceIsCephFs() != tt.wantCephFS {
				t.Errorf("sourceIsCephFs() = %v, want %v", d.sourceIsCephFs(), tt.wantCephFS)
			}
		})
	}
}

type diskTestInstance struct {
	instance.Instance
	name    string
	project string
}

func (i diskTestInstance) Name() string {
	return i.name
}

func (i diskTestInstance) Project() api.Project {
	return api.Project{Name: i.project}
}

func TestIsSameInstance(t *testing.T) {
	tests := []struct {
		name string
		a    diskTestInstance
		b    diskTestInstance
		want bool
	}{
		{"same project and name", diskTestInstance{name: "c1", project: "p1"}, diskTestInstance{name: "c1", project: "p1"}, true},
		{"same name in another project", diskTestInstance{name: "c1", project: "p1"}, diskTestInstance{name: "c1", project: "p2"}, false},
		{"another name in the same project", diskTestInstance{name: "c1", project: "p1"}, diskTestInstance{name: "c2", project: "p1"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSameInstance(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("isSameInstance() = %v, want %v", got, tt.want)
			}
		})
	}
}

type diskConfigDriveTestInstance struct {
	diskTestInstance
	path        string
	devicesPath string
}

func (i diskConfigDriveTestInstance) Path() string {
	return i.path
}

func (i diskConfigDriveTestInstance) DevicesPath() string {
	return i.devicesPath
}

func (i diskConfigDriveTestInstance) ExpandedConfig() map[string]string {
	return map[string]string{"cloud-init.user-data": "#cloud-config\n{}"}
}

func (i diskConfigDriveTestInstance) CloudInitID() string {
	return "test"
}

func (i diskConfigDriveTestInstance) OpenRoot() (*os.Root, error) {
	return os.OpenRoot(i.path)
}

func TestGenerateVMConfigDriveDoesNotUseDeviceMountPath(t *testing.T) {
	// Stand in for mkisofs, the test only checks the scratch dir handling.
	binDir := t.TempDir()
	err := os.WriteFile(filepath.Join(binDir, "mkisofs"), []byte("#!/bin/sh\nexit 0\n"), 0700)
	if err != nil {
		t.Fatalf("Failed creating fake mkisofs: %v", err)
	}

	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	root := t.TempDir()
	instPath := filepath.Join(root, "instance")
	devicesPath := filepath.Join(root, "devices")
	for _, dir := range []string{instPath, devicesPath} {
		err = os.Mkdir(dir, 0700)
		if err != nil {
			t.Fatalf("Failed creating %q: %v", dir, err)
		}
	}

	// A directory share named "share" with path "/mnt" is mounted at "disk.share.mnt" and
	// holds a symlink planted by the guest.
	hostFile := filepath.Join(root, "host-file")
	err = os.WriteFile(hostFile, []byte("keep"), 0600)
	if err != nil {
		t.Fatalf("Failed creating host file: %v", err)
	}

	shareDir := filepath.Join(devicesPath, "disk.share.mnt")
	err = os.Mkdir(shareDir, 0700)
	if err != nil {
		t.Fatalf("Failed creating share dir: %v", err)
	}

	err = os.Symlink(hostFile, filepath.Join(shareDir, "user-data"))
	if err != nil {
		t.Fatalf("Failed creating symlink: %v", err)
	}

	d := &disk{}
	d.name = "disk.share.mnt"
	d.inst = diskConfigDriveTestInstance{
		diskTestInstance: diskTestInstance{name: "v1", project: "default"},
		path:             instPath,
		devicesPath:      devicesPath,
	}

	_, err = d.generateVMConfigDrive()
	if err != nil {
		t.Fatalf("Failed generating config drive: %v", err)
	}

	content, err := os.ReadFile(hostFile)
	if err != nil {
		t.Fatalf("Failed reading host file: %v", err)
	}

	if string(content) != "keep" {
		t.Errorf("Host file was written through the share: %q", content)
	}

	_, err = os.Lstat(filepath.Join(shareDir, "user-data"))
	if err != nil {
		t.Errorf("Share content was removed: %v", err)
	}

	entries, err := os.ReadDir(devicesPath)
	if err != nil {
		t.Fatalf("Failed reading devices dir: %v", err)
	}

	if len(entries) != 1 || entries[0].Name() != "disk.share.mnt" {
		t.Errorf("Devices dir should only hold the share after generating the config drive, got %v", entries)
	}
}

type diskRestrictedProjectTestInstance struct {
	instance.Instance
	project api.Project
}

func (i diskRestrictedProjectTestInstance) Project() api.Project {
	return i.project
}

func TestValidateEnvironmentSourcePathRestrictedProject(t *testing.T) {
	allowedDir := t.TempDir()
	otherDir := t.TempDir()

	for _, projectName := range []string{api.ProjectDefaultName, "p1"} {
		t.Run(projectName, func(t *testing.T) {
			inst := diskRestrictedProjectTestInstance{project: api.Project{
				Name: projectName,
				Config: map[string]string{
					"restricted":                    "true",
					"restricted.devices.disk.paths": allowedDir,
				},
			}}

			d := &disk{}
			d.inst = inst
			d.config = deviceConfig.Device{"source": allowedDir, "path": "/mnt"}

			err := d.validateEnvironmentSourcePath()
			if err != nil {
				t.Fatalf("Failed validating allowed source: %v", err)
			}

			if d.restrictedParentSourcePath != allowedDir {
				t.Errorf("Restricted parent source path = %q, want %q", d.restrictedParentSourcePath, allowedDir)
			}

			d = &disk{}
			d.inst = inst
			d.config = deviceConfig.Device{"source": otherDir, "path": "/mnt"}

			err = d.validateEnvironmentSourcePath()
			if err == nil {
				t.Error("Expected source outside of the allowed paths to be refused")
			}
		})
	}
}

func TestUpdateVolumeIdmapConfigKeepsConcurrentChanges(t *testing.T) {
	db.StorageRemoteDriverNames = func() []string { return nil }

	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	poolID, err := c.CreateStoragePool("pool1", "", "dir", nil)
	require.NoError(t, err)

	_, err = c.CreateStoragePoolVolume("default", "vol1", "Old", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "1GiB", "security.shifted": "false"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	// A volume update happens while the volume is being shifted.
	err = c.UpdateStoragePoolVolume("default", "vol1", db.StoragePoolVolumeTypeCustom, poolID, "New", map[string]string{"size": "5GiB", "security.shifted": "false"})
	require.NoError(t, err)

	err = c.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		return updateVolumeIdmapConfig(ctx, tx, poolID, "default", "vol1", db.StoragePoolVolumeTypeCustom, "[last]", "[next]")
	})
	require.NoError(t, err)

	var vol *db.StorageVolume
	err = c.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		vol, err = tx.GetStoragePoolVolume(ctx, poolID, "default", db.StoragePoolVolumeTypeCustom, "vol1", true)
		return err
	})
	require.NoError(t, err)
	require.Equal(t, "New", vol.Description)
	require.Equal(t, map[string]string{
		"size":                "5GiB",
		"security.shifted":    "false",
		"volatile.idmap.last": "[last]",
		"volatile.idmap.next": "[next]",
	}, vol.Config)
}

// TestMigrateLegacyVirtfsProxyHelperPIDFile checks that the migration renames only a legacy virtfs-proxy-helper
// PID file, and not the virtiofsd PID file of another disk that has the same legacy name.
// Both cases need root so the PID file is owned by root.
func TestMigrateLegacyVirtfsProxyHelperPIDFile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Needs root so the PID files are owned by root")
	}

	writePIDFile := func(t *testing.T, path string, command string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte("name: "+command+"\npid: 123\n"), 0o600))
	}

	t.Run("renames a legacy virtfs-proxy-helper PID file", func(t *testing.T) {
		dir := t.TempDir()
		legacyPath := filepath.Join(dir, legacyVirtfsProxyHelperPIDFileName("share"))
		currentPath := filepath.Join(dir, virtfsProxyHelperPIDFileName("share"))
		writePIDFile(t, legacyPath, "/usr/lib/qemu/virtfs-proxy-helper")

		require.NoError(t, MigrateLegacyVirtfsProxyHelperPIDFile(dir, "share"))
		require.NoFileExists(t, legacyPath)
		require.FileExists(t, currentPath)
	})

	t.Run("skips the virtiofsd PID file of another disk", func(t *testing.T) {
		dir := t.TempDir()
		d := &disk{deviceCommon: deviceCommon{name: "share", inst: tpmTestInstance{devicesPath: dir}}}
		_, virtiofsdPIDPath := d.vmVirtiofsdPaths()

		// The legacy virtfs-proxy-helper PID file name of disk "virtio-fs.share" is the virtiofsd one of "share".
		devName := "virtio-fs.share"
		require.Equal(t, filepath.Base(virtiofsdPIDPath), legacyVirtfsProxyHelperPIDFileName(devName))
		require.NotEqual(t, filepath.Base(virtiofsdPIDPath), virtfsProxyHelperPIDFileName(devName))
		writePIDFile(t, virtiofsdPIDPath, "/usr/libexec/virtiofsd")

		require.NoError(t, MigrateLegacyVirtfsProxyHelperPIDFile(dir, devName))
		require.FileExists(t, virtiofsdPIDPath)
		require.NoFileExists(t, filepath.Join(dir, virtfsProxyHelperPIDFileName(devName)))
	})
}
