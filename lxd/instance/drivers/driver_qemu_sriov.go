package drivers

import (
	"errors"
	"fmt"
	"sort"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
)

// qemuSRIOVGroup describes a p2p SR-IOV PF and the VFs nested under it.
type qemuSRIOVGroup struct {
	pf  *deviceConfig.RunConfig
	vfs []*deviceConfig.RunConfig
}

// qemuSRIOVMaxVFs is the maximum number of VFs per PF. A PCIe slot has eight functions;
// the PF uses function 0 and VFs use functions 1-7.
const qemuSRIOVMaxVFs = 7

// busAllocatorGroup allocates a function in a shared multi-function PCIe slot.
type busAllocatorGroup func(deviceName string, group string, countSlot bool) (busName string, busAddress string, multifunction bool, err error)

// qemuNetDevBusAllocation is a pre-allocated PCIe slot/function for an SR-IOV NIC.
type qemuNetDevBusAllocation struct {
	rootBus       string
	address       string
	multifunction bool
}

// qemuRunConfigValue returns the value of a network interface run config item.
func qemuRunConfigValue(runConf *deviceConfig.RunConfig, key string) string {
	for _, item := range runConf.NetworkInterface {
		if item.Key == key {
			return item.Value
		}
	}

	return ""
}

// qemuSRIOVGroups identifies SR-IOV p2p groups from the device run configs.
func qemuSRIOVGroups(devConfs []*deviceConfig.RunConfig) (map[*deviceConfig.RunConfig]*qemuSRIOVGroup, map[*deviceConfig.RunConfig]bool, error) {
	pfs := make(map[string]*qemuSRIOVGroup)
	vfs := make(map[*deviceConfig.RunConfig]string)
	groups := make(map[*deviceConfig.RunConfig]*qemuSRIOVGroup)
	handled := make(map[*deviceConfig.RunConfig]bool)

	for _, runConf := range devConfs {
		switch qemuRunConfigValue(runConf, "sriov-role") {
		case "pf":
			devName := qemuRunConfigValue(runConf, "devName")
			if devName == "" {
				return nil, nil, errors.New("SR-IOV parent NIC has no device name")
			}

			group := &qemuSRIOVGroup{pf: runConf}
			pfs[devName] = group
			groups[runConf] = group
		case "vf":
			parent := qemuRunConfigValue(runConf, "sriov-pf")
			if parent == "" {
				return nil, nil, errors.New("Nested p2p NIC has no parent")
			}

			vfs[runConf] = parent
		}
	}

	for runConf, parent := range vfs {
		group, ok := pfs[parent]
		if !ok {
			return nil, nil, fmt.Errorf("Nested p2p NIC parent %q not found", parent)
		}

		group.vfs = append(group.vfs, runConf)
		handled[runConf] = true
	}

	for runConf, group := range groups {
		if len(group.vfs) == 0 {
			delete(groups, runConf)
			continue
		}

		if len(group.vfs) > qemuSRIOVMaxVFs {
			return nil, nil, fmt.Errorf("SR-IOV parent has %d nested NICs; at most %d are supported", len(group.vfs), qemuSRIOVMaxVFs)
		}

		sort.Slice(group.vfs, func(i int, j int) bool {
			return qemuRunConfigValue(group.vfs[i], "devName") < qemuRunConfigValue(group.vfs[j], "devName")
		})
	}

	return groups, handled, nil
}

// addSRIOVNetDevConfig allocates the PF and VF PCIe functions for an SR-IOV group and returns
// the monitor hooks in the order QEMU requires: all VFs first, then the PF.
func (d *qemu) addSRIOVNetDevConfig(busName string, busAllocate busAllocator, busAllocateGroup busAllocatorGroup, bootIndexes map[string]int, group *qemuSRIOVGroup) ([]monitorHook, error) {
	pfDevName := qemuRunConfigValue(group.pf, "devName")
	groupKey := "lxd_sriov_" + pfDevName

	// Allocate the PF first so it gets function 0 and the shared root port.
	pfBus, pfAddr, pfMulti, err := busAllocateGroup(pfDevName, groupKey, true)
	if err != nil {
		return nil, fmt.Errorf("Failed allocating SR-IOV parent %q: %w", pfDevName, err)
	}

	vfAllocs := make([]qemuNetDevBusAllocation, len(group.vfs))
	for i, vf := range group.vfs {
		vfDevName := qemuRunConfigValue(vf, "devName")
		vfBus, vfAddr, vfMulti, err := busAllocateGroup(vfDevName, groupKey, false)
		if err != nil {
			return nil, fmt.Errorf("Failed allocating SR-IOV VF %q: %w", vfDevName, err)
		}

		vfAllocs[i] = qemuNetDevBusAllocation{rootBus: vfBus, address: vfAddr, multifunction: vfMulti}
	}

	hooks := make([]monitorHook, 0, len(group.vfs)+1)

	// QEMU requires all VFs to exist before the PF is realized.
	for i, vf := range group.vfs {
		alloc := vfAllocs[i]
		monHook, err := d.addNetDevConfig(busName, busAllocate, bootIndexes, vf.NetworkInterface, &alloc)
		if err != nil {
			return nil, err
		}

		hooks = append(hooks, monHook)
	}

	pfAlloc := qemuNetDevBusAllocation{rootBus: pfBus, address: pfAddr, multifunction: pfMulti}
	monHook, err := d.addNetDevConfig(busName, busAllocate, bootIndexes, group.pf.NetworkInterface, &pfAlloc)
	if err != nil {
		return nil, err
	}

	hooks = append(hooks, monHook)

	return hooks, nil
}
