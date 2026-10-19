package device

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared/validate"
)

type tpmTestInstance struct {
	instance.Instance
	path        string
	devicesPath string
}

func (i tpmTestInstance) Path() string {
	return i.path
}

func (i tpmTestInstance) DevicesPath() string {
	return i.devicesPath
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
		inst:  tpmTestContainerInstance{tpmTestInstance{devicesPath: devicesPath}},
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

func TestTPMPathNameEncode(t *testing.T) {
	tests := []struct {
		name     string
		expected string
	}{
		{name: "tpm-device", expected: "tpm-device"},
		{name: "legacy/tpm", expected: "legacy/tpm"},
		{name: "x/../../escaped", expected: "x%2F..%2F..%2Fescaped"},
		{name: "x//escaped", expected: "x%2F%2Fescaped"},
	}

	for _, test := range tests {
		actual := tpmPathNameEncode(test.name)
		if actual != test.expected {
			t.Errorf("Unexpected encoded name for %q: got %q, expected %q", test.name, actual, test.expected)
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
		inst: tpmTestInstance{devicesPath: devicesPath},
		name: name,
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

func TestTPMRemoveDoesNotRemoveOutsideStateDirectory(t *testing.T) {
	name := "x/../../escaped"
	err := validate.IsDeviceName(name)
	if err != nil {
		t.Fatalf("Expected device name to pass validation: %v", err)
	}

	root := t.TempDir()
	instancePath := filepath.Join(root, "instance")
	canaryPath := filepath.Join(root, "escaped")
	encodedPath := filepath.Join(instancePath, "tpm."+tpmPathNameEncode(name))
	err = os.MkdirAll(encodedPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating encoded TPM state directory: %v", err)
	}

	err = os.WriteFile(canaryPath, []byte("keep"), 0600)
	if err != nil {
		t.Fatalf("Failed creating state canary: %v", err)
	}

	dev := tpm{deviceCommon: deviceCommon{
		inst: tpmTestInstance{path: instancePath},
		name: name,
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
