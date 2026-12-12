package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/shared/api"
)

const pciSysDevicesPath = "/sys/bus/pci/devices"

// pciClaimLock serializes checking that a PCI device is unused and recording its new user.
var pciClaimLock sync.Mutex

// pciFunctionSlots returns the slot names of the functions of the same PCI device that share its IOMMU group.
// If the device has no IOMMU group, only its own slot name is returned.
func pciFunctionSlots(sysDevicesPath string, slotName string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysDevicesPath, slotName, "iommu_group", "devices"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{slotName}, nil
		}

		return nil, fmt.Errorf("Failed listing IOMMU group of PCI device %q: %w", slotName, err)
	}

	prefix, _, _ := strings.Cut(slotName, ".")

	slots := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix+".") {
			slots = append(slots, entry.Name())
		}
	}

	return slots, nil
}

// claimPCIDevice checks that no other running or starting instance on this member uses any of the PCI slots.
// On success, the returned function must be called once the caller has recorded the slot in its volatile config.
func (d *deviceCommon) claimPCIDevice(slotNames ...string) (func(), error) {
	pciClaimLock.Lock()

	err := d.checkPCIDeviceUnused(slotNames)
	if err != nil {
		pciClaimLock.Unlock()
		return nil, err
	}

	return pciClaimLock.Unlock, nil
}

// checkPCIDeviceUnused returns an error if another running or starting instance on this member uses any of the PCI slots.
func (d *deviceCommon) checkPCIDeviceUnused(slotNames []string) error {
	node := d.inst.Location()

	type holder struct {
		inst     db.InstanceArgs
		project  api.Project
		slotName string
	}

	var holders []holder

	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(dbInst db.InstanceArgs, p api.Project) error {
			for key, value := range dbInst.Config {
				if !strings.HasPrefix(key, instancetype.ConfigVolatilePrefix) || !strings.HasSuffix(key, ".last_state.pci.slot.name") {
					continue
				}

				if slices.Contains(slotNames, value) {
					holders = append(holders, holder{inst: dbInst, project: p, slotName: value})
					break
				}
			}

			return nil
		}, cluster.InstanceFilter{Node: &node})
	})
	if err != nil {
		return fmt.Errorf("Failed loading instances: %w", err)
	}

	for _, h := range holders {
		if instance.IsSameLogicalInstance(d.inst, &h.inst) {
			continue
		}

		// The slot stays recorded if the host went down, so only refuse if the instance is using it now.
		// A starting instance records the slot before it is reported as running.
		op := operationlock.Get(h.inst.Project, h.inst.Name)
		if op.Action() != operationlock.ActionStart && op.Action() != operationlock.ActionRestart {
			inst, err := instance.Load(d.state, h.inst, h.project)
			if err != nil {
				return fmt.Errorf("Failed loading instance %q in project %q: %w", h.inst.Name, h.inst.Project, err)
			}

			// An instance in an error state may still hold the device.
			if inst.State() == strings.ToUpper(api.Stopped.String()) {
				continue
			}
		}

		if h.inst.Project != d.inst.Project().Name {
			return fmt.Errorf("PCI device %q is already in use by an instance in another project", h.slotName)
		}

		return fmt.Errorf("PCI device %q is already in use by instance %q", h.slotName, h.inst.Name)
	}

	return nil
}
