package device

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/filesystem"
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

func (i tpmTestInstance) Type() instancetype.Type {
	return instancetype.VM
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
