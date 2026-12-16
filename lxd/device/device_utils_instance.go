package device

import (
	"errors"
	"maps"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/state"
)

// instanceSupported is a helper function to check instance type is supported for validation.
// Always returns true if supplied instance type is Any, to support profile validation.
func instanceSupported(instType instancetype.Type, supportedTypes ...instancetype.Type) bool {
	// If instance type is Any, then profile validation is occurring and we need to support this.
	if instType == instancetype.Any {
		return true
	}

	for _, supportedType := range supportedTypes {
		if instType == supportedType {
			return true
		}
	}

	return false
}

// instanceCheckDevice checks that the instance currently has a device of that name with the same config.
// An event handler can outlive the device it was registered for, so it must check this before it adds
// anything to the instance.
func instanceCheckDevice(s *state.State, projectName string, instanceName string, deviceName string, devConfig deviceConfig.Device) error {
	inst, err := instance.LoadByProjectAndName(s, projectName, instanceName)
	if err != nil {
		return err
	}

	current, ok := inst.ExpandedDevices()[deviceName]
	if !ok || !maps.Equal(current, devConfig) {
		return errors.New("Instance no longer has the device")
	}

	return nil
}
