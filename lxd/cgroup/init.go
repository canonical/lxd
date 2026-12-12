package cgroup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/warningtype"
	"github.com/canonical/lxd/shared"
)

const cgPath = "/sys/fs/cgroup"

// Info describes the cgroup features available to the daemon.
type Info struct {
	Namespacing bool
	resources   map[Resource]bool
}

// Supports reports whether the host provides the given resource.
func (info Info) Supports(resource Resource) bool {
	return info.resources[resource]
}

// Warnings returns a list of CGroup warnings.
func (info *Info) Warnings() []cluster.Warning {
	warnings := []cluster.Warning{}

	if !info.Supports(IO) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupBlkio,
			LastMessage: "disk I/O limits will be ignored",
		})
	}

	if !info.Supports(IO) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupBlkioWeight,
			LastMessage: "disk priority will be ignored",
		})
	}

	if !info.Supports(CPU) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupCPUController,
			LastMessage: "CPU time limits will be ignored",
		})
	}

	if !info.Supports(CPU) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupCPUacctController,
			LastMessage: "CPU accounting will not be available",
		})
	}

	if !info.Supports(CPUSet) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupCPUController,
			LastMessage: "CPU pinning will be ignored",
		})
	}

	if !info.Supports(Devices) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupDevicesController,
			LastMessage: "device access control will not work",
		})
	}

	if !info.Supports(Freezer) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupFreezerController,
			LastMessage: "pausing/resuming containers will not work",
		})
	}

	if !info.Supports(Hugetlb) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupHugetlbController,
			LastMessage: "hugepage limits will be ignored",
		})
	}

	if !info.Supports(Memory) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupMemoryController,
			LastMessage: "memory limits will be ignored",
		})
	}

	if !info.Supports(Pids) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupPidsController,
			LastMessage: "process limits will be ignored",
		})
	}

	if !info.Supports(MemorySwap) {
		warnings = append(warnings, cluster.Warning{
			TypeCode:    warningtype.MissingCGroupMemorySwapAccounting,
			LastMessage: "swap limits will be ignored",
		})
	}

	return warnings
}

// Init detects the controllers available to LXD in the unified hierarchy.
func Init() (Info, error) {
	path, err := processPath("self")
	if err != nil {
		return Info{}, err
	}

	info, err := detectResources(cgPath, path)
	if err != nil {
		return Info{}, err
	}

	info.Namespacing = shared.PathExists("/proc/self/ns/cgroup")
	return info, nil
}

// A hybrid host mounts v2 below the cgroup root. An unrelated v1 controller
// mounted elsewhere on a unified host does not affect LXD's v2 hierarchy.
func detectResources(root string, path string) (Info, error) {
	_, err := os.Stat(filepath.Join(root, "cgroup.controllers"))
	if errors.Is(err, os.ErrNotExist) {
		return Info{}, errors.New("LXD requires a unified cgroup v2 hierarchy on the host")
	}

	if err != nil {
		return Info{}, err
	}

	data, err := os.ReadFile(filepath.Join(root, path, "cgroup.controllers"))
	if err != nil {
		return Info{}, fmt.Errorf("Failed reading cgroup v2 controllers: %w", err)
	}

	info := Info{
		resources: map[Resource]bool{Devices: true, Freezer: true},
	}

	for controller := range strings.FieldsSeq(string(data)) {
		info.resources[Resource(controller)] = true
	}

	if info.Supports(Memory) {
		for _, resource := range []Resource{MemorySwap, MemorySwapUsage} {
			info.resources[resource] = shared.PathExists(filepath.Join(root, "init.scope", string(resource)))
		}
	}

	return info, nil
}
