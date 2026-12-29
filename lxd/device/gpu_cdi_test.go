package device

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/canonical/lxd/lxd/device/cdi"
)

func TestCDIFilePaths(t *testing.T) {
	devicesPath := "/var/lib/lxd/devices/c1"

	for _, devName := range []string{"gpu", "gpu-0", "gpu--0", "a..b", "x/../../escaped", "x/../../../../../etc/x"} {
		for _, path := range []string{cdiHooksFilePath(devicesPath, devName), cdiConfigDevicesFilePath(devicesPath, devName)} {
			if filepath.Dir(path) != devicesPath {
				t.Errorf("Path %q for device %q is outside of %q", path, devName, devicesPath)
			}
		}
	}

	// Names without "/" keep the paths that earlier LXD versions used.
	for _, devName := range []string{"gpu-0", "gpu--0"} {
		want := filepath.Join(devicesPath, devName+cdi.CDIHooksFileSuffix)
		got := cdiHooksFilePath(devicesPath, devName)
		if got != want {
			t.Errorf("Expected %q for device %q, got %q", want, devName, got)
		}
	}
}

func TestRemoveStaleCDIFiles(t *testing.T) {
	devicesPath := t.TempDir()

	removed := []string{
		"cdi.unix.gpu.dev-nvidia0",
		"cdi.disk.gpu.usr-lib-libcuda.so",
		"gpu" + cdi.CDIHooksFileSuffix,
		"gpu" + cdi.CDIConfigDevicesFileSuffix,
	}

	kept := []string{
		"cdi.unix.gpu2.dev-nvidia1",
		"cdi.disk.gpu2.usr-lib-libcuda.so",
		"gpu2" + cdi.CDIHooksFileSuffix,
		"gpu2" + cdi.CDIConfigDevicesFileSuffix,
		filepath.Join("disk.data.mnt", "cdi.unix.gpu.dev-nvidia0"),
	}

	err := os.Mkdir(filepath.Join(devicesPath, "disk.data.mnt"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range append(removed, kept...) {
		err = os.WriteFile(filepath.Join(devicesPath, name), nil, 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	err = removeStaleCDIFiles(devicesPath, "gpu")
	if err != nil {
		t.Fatalf("Failed removing stale CDI files: %v", err)
	}

	for _, name := range removed {
		_, err = os.Stat(filepath.Join(devicesPath, name))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Expected %q to be removed, got %v", name, err)
		}
	}

	for _, name := range kept {
		_, err = os.Stat(filepath.Join(devicesPath, name))
		if err != nil {
			t.Errorf("Expected %q to be kept: %v", name, err)
		}
	}
}
