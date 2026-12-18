package device

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/shared"
)

// deviceJoinPath joins together prefix and text delimited by a "." for device path generation.
func deviceJoinPath(parts ...string) string {
	return strings.Join(parts, ".")
}

// validatePCIDevice returns whether a configured PCI device exists. It also returns true, if no device
// has been specified.
func validatePCIDevice(address string) error {
	if address != "" && !shared.PathExists(fmt.Sprintf("/sys/bus/pci/devices/%s", address)) {
		return fmt.Errorf("Invalid PCI address (no device found): %s", address)
	}

	return nil
}

// createDevicesDir creates the devices directory of inst if it is missing, with the access that its start gives.
// A container's directory is restricted to container root, and a VM's directory keeps mode 0711.
func createDevicesDir(inst instance.Instance) error {
	devicesPath := inst.DevicesPath()
	if shared.PathExists(devicesPath) {
		return nil
	}

	c, isContainer := inst.(instance.Container)
	if !isContainer {
		err := os.Mkdir(devicesPath, 0o711)
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("Failed creating devices path %q: %w", devicesPath, err)
		}

		return nil
	}

	idmapSet, err := c.CurrentIdmap()
	if err != nil {
		return fmt.Errorf("Failed getting container ID map: %w", err)
	}

	return instance.CreateContainerHostDir(devicesPath, idmapSet)
}
