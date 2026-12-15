package device

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/subprocess"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/validate"
)

type tpmTestInstance struct {
	instance.Instance
	name        string
	path        string
	devicesPath string
}

func (i tpmTestInstance) Name() string {
	return i.name
}

func (i tpmTestInstance) Project() api.Project {
	return api.Project{Name: "default"}
}

func (i tpmTestInstance) Path() string {
	return i.path
}

func (i tpmTestInstance) DevicesPath() string {
	return i.devicesPath
}

func (i tpmTestInstance) OpenDevices() (*os.Root, error) {
	return os.OpenRoot(i.devicesPath)
}

func (i tpmTestInstance) OpenRoot() (*os.Root, error) {
	return os.OpenRoot(i.path)
}

func (i tpmTestInstance) Type() instancetype.Type {
	return instancetype.VM
}

type tpmTestContainerInstance struct {
	tpmTestInstance
}

func (i tpmTestContainerInstance) Type() instancetype.Type {
	return instancetype.Container
}

func TestTPMStopRemovesEncodedPIDFileForDashedName(t *testing.T) {
	name := "test-dev1"
	root := t.TempDir()
	devicesPath := filepath.Join(root, "devices")
	err := os.MkdirAll(devicesPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating devices path: %v", err)
	}

	process, err := subprocess.NewProcess("sleep", []string{"30"}, "", "")
	if err != nil {
		t.Fatalf("Failed creating process: %v", err)
	}

	err = process.Start(context.Background())
	if err != nil {
		t.Fatalf("Failed starting process: %v", err)
	}

	t.Cleanup(func() { _ = process.Stop() })

	encodedPIDPath := filepath.Join(devicesPath, ".swtpm-test--dev1.pid")
	err = process.Save(encodedPIDPath)
	if err != nil {
		t.Fatalf("Failed saving process: %v", err)
	}

	rawPIDPath := filepath.Join(devicesPath, name+".pid")
	err = os.WriteFile(rawPIDPath, []byte("keep"), 0600)
	if err != nil {
		t.Fatalf("Failed creating raw-name PID canary: %v", err)
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst:  tpmTestInstance{name: name, devicesPath: devicesPath},
		name:  name,
		state: &state.State{OS: &sys.OS{}},
	}}

	_, err = dev.Stop()
	if err != nil {
		t.Fatalf("Failed stopping TPM device: %v", err)
	}

	_, err = os.Stat(encodedPIDPath)
	if !os.IsNotExist(err) {
		t.Fatalf("Expected encoded PID file to be removed, got error: %v", err)
	}

	_, err = os.Stat(rawPIDPath)
	if err != nil {
		t.Fatalf("Raw-name PID canary was removed: %v", err)
	}
}

func TestTPMStopDeletesContainerDeviceFiles(t *testing.T) {
	devicesPath := t.TempDir()
	devicePaths := []string{
		"unix.test--dev1.dev-tpm0",
		"unix.test--dev1.dev-tpmrm0",
	}

	for _, devicePath := range devicePaths {
		err := os.Symlink("/dev/null", filepath.Join(devicesPath, devicePath))
		if err != nil {
			t.Fatalf("Failed creating device file: %v", err)
		}
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst:  tpmTestContainerInstance{tpmTestInstance{name: "test-dev1", devicesPath: devicesPath}},
		name:  "test-dev1",
		state: &state.State{OS: &sys.OS{}},
	}}

	runConf, err := dev.Stop()
	if err != nil {
		t.Fatalf("Failed stopping TPM device: %v", err)
	}

	for _, postHook := range runConf.PostHooks {
		err = postHook()
		if err != nil {
			t.Fatalf("Failed running TPM device post-hook: %v", err)
		}
	}

	for _, devicePath := range devicePaths {
		_, err = os.Lstat(filepath.Join(devicesPath, devicePath))
		if !os.IsNotExist(err) {
			t.Fatalf("Expected device file %q to be removed, got error: %v", devicePath, err)
		}
	}
}

func TestTPMStopDoesNotRemoveOutsidePIDFile(t *testing.T) {
	name := "x/../../escaped"
	err := validate.IsDeviceName(name)
	if err != nil {
		t.Fatalf("Expected device name to pass validation: %v", err)
	}

	root := t.TempDir()
	devicesPath := filepath.Join(root, "devices")
	canaryPath := filepath.Join(root, "escaped.pid")
	err = os.WriteFile(canaryPath, []byte("not a process file"), 0600)
	if err != nil {
		t.Fatalf("Failed creating PID canary: %v", err)
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst:  tpmTestInstance{name: name, devicesPath: devicesPath},
		name:  name,
		state: &state.State{OS: &sys.OS{}},
	}}

	_, err = dev.Stop()
	if err != nil {
		t.Fatalf("Failed stopping TPM device: %v", err)
	}

	_, err = os.Stat(canaryPath)
	if err != nil {
		t.Fatalf("PID canary was removed: %v", err)
	}
}

func TestTPMStopFailsOnEscapingPIDFile(t *testing.T) {
	root := t.TempDir()
	devicesPath := filepath.Join(root, "devices")
	err := os.Mkdir(devicesPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating devices directory: %v", err)
	}

	canaryPath := filepath.Join(root, "outside.pid")
	err = os.WriteFile(canaryPath, []byte("not a process file"), 0600)
	if err != nil {
		t.Fatalf("Failed creating PID canary: %v", err)
	}

	pidPath := filepath.Join(devicesPath, ".swtpm-tpm0.pid")
	err = os.Symlink(canaryPath, pidPath)
	if err != nil {
		t.Fatalf("Failed creating PID file symlink: %v", err)
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst: tpmTestInstance{devicesPath: devicesPath},
		name: "tpm0",
	}}

	_, err = dev.Stop()
	if err == nil {
		t.Fatal("Expected stopping a TPM device with an escaping PID file to fail")
	}

	_, err = os.Lstat(pidPath)
	if err != nil {
		t.Fatalf("Escaping PID file was removed: %v", err)
	}
}

func TestTPMRemoveDoesNotRemoveOutsideStateDirectory(t *testing.T) {
	name := "x/../../escaped"
	err := validate.IsDeviceName(name)
	if err != nil {
		t.Fatalf("Expected device name to pass validation: %v", err)
	}

	root := t.TempDir()
	instancePath := filepath.Join(root, "instance")
	canaryPath := filepath.Join(root, "escaped")
	encodedPath := filepath.Join(instancePath, "tpm."+filesystem.PathNameEncode(name))
	err = os.MkdirAll(encodedPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating encoded TPM state directory: %v", err)
	}

	err = os.WriteFile(canaryPath, []byte("keep"), 0600)
	if err != nil {
		t.Fatalf("Failed creating state canary: %v", err)
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst:  tpmTestInstance{name: name, path: instancePath},
		name:  name,
		state: &state.State{OS: &sys.OS{}},
	}}

	err = dev.Remove()
	if err != nil {
		t.Fatalf("Failed removing TPM device: %v", err)
	}

	_, err = os.Stat(canaryPath)
	if err != nil {
		t.Fatalf("State canary was removed: %v", err)
	}

	_, err = os.Stat(encodedPath)
	if !os.IsNotExist(err) {
		t.Fatalf("Expected encoded TPM state directory to be removed, got error: %v", err)
	}
}

func TestTPMRemoveDeletesEncodedStateDirectoryForDashedName(t *testing.T) {
	name := "test-dev1"
	root := t.TempDir()
	instancePath := filepath.Join(root, "instance")
	encodedPath := filepath.Join(instancePath, "tpm.test--dev1")
	rawPath := filepath.Join(instancePath, "tpm."+name)
	err := os.MkdirAll(encodedPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating encoded TPM state directory: %v", err)
	}

	err = os.MkdirAll(rawPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating raw-name TPM state directory: %v", err)
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst:  tpmTestInstance{name: name, path: instancePath},
		name:  name,
		state: &state.State{OS: &sys.OS{}},
	}}

	err = dev.Remove()
	if err != nil {
		t.Fatalf("Failed removing TPM device: %v", err)
	}

	_, err = os.Stat(encodedPath)
	if !os.IsNotExist(err) {
		t.Fatalf("Expected encoded TPM state directory to be removed, got error: %v", err)
	}

	_, err = os.Stat(rawPath)
	if err != nil {
		t.Fatalf("Raw-name TPM state directory was removed: %v", err)
	}
}

func TestTPMStopIgnoresDiskMountedAtLegacyPIDPath(t *testing.T) {
	devicesPath := t.TempDir()

	// A disk named "x" with path "/y.pid" is mounted where a TPM named "disk.x.y" used to keep its PID file.
	diskDev := &disk{}
	diskDev.inst = tpmTestInstance{devicesPath: devicesPath}
	diskPath := diskDev.getDevicePath("x", map[string]string{"path": "/y.pid"})

	process, err := subprocess.NewProcess("sleep", []string{"30"}, "", "")
	if err != nil {
		t.Fatalf("Failed creating process: %v", err)
	}

	err = process.Start(context.Background())
	if err != nil {
		t.Fatalf("Failed starting process: %v", err)
	}

	t.Cleanup(func() { _ = process.Stop() })

	// The instance controls the content of the disk, and makes it point at another process.
	err = process.Save(diskPath)
	if err != nil {
		t.Fatalf("Failed saving process: %v", err)
	}

	name := "disk.x.y"
	dev := tpm{deviceCommon: deviceCommon{
		inst:  tpmTestInstance{name: name, devicesPath: devicesPath},
		name:  name,
		state: &state.State{OS: &sys.OS{}},
	}}

	_, err = dev.Stop()
	if err != nil {
		t.Fatalf("Failed stopping TPM device: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err = process.Wait(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Process referenced by the disk was stopped: %v", err)
	}

	_, err = os.Stat(diskPath)
	if err != nil {
		t.Fatalf("Disk mount path was removed: %v", err)
	}
}

// TestMigrateLegacyTPMPIDFile checks that the migration renames only a genuine legacy PID file.
// The rename and the mount-point cases need root, for example in a user namespace with `unshare -Urm`.
func TestMigrateLegacyTPMPIDFile(t *testing.T) {
	devName := "tpm0"
	legacyName := legacyTPMPIDFileName(devName)
	currentName := tpmPIDFileName(devName)

	t.Run("renames a legacy regular PID file", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Needs root so the PID file is owned by root")
		}

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, legacyName), []byte("123"), 0o600))

		require.NoError(t, MigrateLegacyTPMPIDFile(dir, devName))
		assert.NoFileExists(t, filepath.Join(dir, legacyName))
		assert.FileExists(t, filepath.Join(dir, currentName))
	})

	t.Run("migrates devices whose names nest, in any order", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Needs root so the PID files are owned by root")
		}

		// The legacy name of "swtpm/tpm0" is "swtpm-tpm0.pid", which must not be mistaken for a migrated "tpm0".
		names := []string{"tpm0", "swtpm/tpm0"}
		for _, order := range [][]string{names, {names[1], names[0]}} {
			dir := t.TempDir()
			for _, n := range names {
				require.NoError(t, os.WriteFile(filepath.Join(dir, legacyTPMPIDFileName(n)), []byte(n), 0o600))
			}

			for _, n := range order {
				require.NoError(t, MigrateLegacyTPMPIDFile(dir, n))
			}

			for _, n := range names {
				content, err := os.ReadFile(filepath.Join(dir, tpmPIDFileName(n)))
				require.NoError(t, err, "order %v: %q not migrated", order, n)
				assert.Equal(t, n, string(content))
				assert.NoFileExists(t, filepath.Join(dir, legacyTPMPIDFileName(n)))
			}
		}
	})

	t.Run("skips a missing legacy file", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, MigrateLegacyTPMPIDFile(dir, devName))
		assert.NoFileExists(t, filepath.Join(dir, currentName))
	})

	t.Run("skips a symlink at the legacy name", func(t *testing.T) {
		dir := t.TempDir()
		canary := filepath.Join(dir, "canary")
		require.NoError(t, os.WriteFile(canary, []byte("x"), 0o600))
		require.NoError(t, os.Symlink(canary, filepath.Join(dir, legacyName)))

		require.NoError(t, MigrateLegacyTPMPIDFile(dir, devName))
		assert.NoFileExists(t, filepath.Join(dir, currentName))
		assert.FileExists(t, canary)
	})

	t.Run("skips when the prefixed file already exists", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, legacyName), []byte("1"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, currentName), []byte("2"), 0o600))

		require.NoError(t, MigrateLegacyTPMPIDFile(dir, devName))
		assert.FileExists(t, filepath.Join(dir, legacyName))
	})

	t.Run("skips a disk mounted at the legacy name", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Needs root to create a mount")
		}

		dir := t.TempDir()
		legacyPath := filepath.Join(dir, legacyName)
		require.NoError(t, os.WriteFile(legacyPath, nil, 0o600))

		src := filepath.Join(dir, "src")
		require.NoError(t, os.WriteFile(src, []byte("guest"), 0o600))
		require.NoError(t, unix.Mount(src, legacyPath, "none", unix.MS_BIND, ""))
		t.Cleanup(func() { _ = unix.Unmount(legacyPath, unix.MNT_DETACH) })

		require.NoError(t, MigrateLegacyTPMPIDFile(dir, devName))
		assert.NoFileExists(t, filepath.Join(dir, currentName))
		assert.True(t, filesystem.IsMountPoint(legacyPath))
	})
}
