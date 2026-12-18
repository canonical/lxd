package device

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/shared"
)

// deviceJoinPath joins together prefix and text delimited by a "." for device path generation.
func deviceJoinPath(parts ...string) string {
	return strings.Join(parts, ".")
}

// validatePCIDevice returns whether a configured PCI device exists under the given address.
// It also returns nil, if an empty address is supplied.
func validatePCIDevice(address string) error {
	if address != "" && !shared.PathExists("/sys/bus/pci/devices/"+address) {
		return fmt.Errorf("Invalid PCI address (no device found): %s", address)
	}

	return nil
}

// checkAttachedRunningProcess checks if a device is tied to running processes.
func checkAttachedRunningProcesses(devicePath string) ([]string, error) {
	var processes []string
	procDir := "/proc"
	files, err := os.ReadDir(procDir)
	if err != nil {
		return nil, fmt.Errorf("failed reading /proc directory: %w", err)
	}

	for _, file := range files {
		// Check if the directory name is a number (i.e., a PID).
		fileName := file.Name()
		_, err := strconv.Atoi(fileName)
		if err != nil {
			continue
		}

		mapsFile := filepath.Join(procDir, fileName, "maps")
		f, err := os.Open(mapsFile)
		if err != nil {
			continue // If we can't read a process's maps file, skip it.
		}

		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), devicePath) {
				processes = append(processes, fileName)
				break
			}
		}

		scanErr := scanner.Err()
		f.Close()
		if scanErr != nil {
			continue // Process may have exited mid-scan.
		}
	}

	return processes, nil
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
