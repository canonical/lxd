package main

import (
	"testing"

	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/shared/api"
)

func TestCheckProfileRootDiskUsage(t *testing.T) {
	rootOn := func(pool string) map[string]string {
		return map[string]string{"type": "disk", "path": "/", "pool": pool}
	}

	nic := map[string]string{"type": "nic", "network": "lxdbr0"}

	tests := []struct {
		name         string
		instDevices  deviceConfig.Devices
		profiles     []api.Profile
		newDevices   map[string]map[string]string
		expectRefuse bool
	}{
		{
			name:     "Profile without root disk gains a root disk on another pool",
			profiles: []api.Profile{{Name: "default", Devices: map[string]map[string]string{"root": rootOn("pool1")}}, {Name: "extra", Devices: map[string]map[string]string{"eth0": nic}}},
			newDevices: map[string]map[string]string{
				"eth0":  nic,
				"root2": rootOn("pool2"),
			},
			expectRefuse: true,
		},
		{
			name:     "Profile without root disk overrides the root disk key with another pool",
			profiles: []api.Profile{{Name: "default", Devices: map[string]map[string]string{"root": rootOn("pool1")}}, {Name: "extra", Devices: map[string]map[string]string{}}},
			newDevices: map[string]map[string]string{
				"root": rootOn("pool2"),
			},
			expectRefuse: true,
		},
		{
			name:         "Profile root disk moves to another pool",
			profiles:     []api.Profile{{Name: "extra", Devices: map[string]map[string]string{"root": rootOn("pool1")}}},
			newDevices:   map[string]map[string]string{"root": rootOn("pool2")},
			expectRefuse: true,
		},
		{
			name:         "Profile root disk is removed",
			profiles:     []api.Profile{{Name: "extra", Devices: map[string]map[string]string{"root": rootOn("pool1")}}},
			newDevices:   map[string]map[string]string{},
			expectRefuse: true,
		},
		{
			name:       "Profile root disk on the same pool gets a size",
			profiles:   []api.Profile{{Name: "extra", Devices: map[string]map[string]string{"root": rootOn("pool1")}}},
			newDevices: map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "pool1", "size": "10GiB"}},
		},
		{
			name:        "Instance root disk overrides the profile",
			instDevices: deviceConfig.Devices{"root": rootOn("pool1")},
			profiles:    []api.Profile{{Name: "extra", Devices: map[string]map[string]string{"root": rootOn("pool1")}}},
			newDevices:  map[string]map[string]string{"root": rootOn("pool2")},
		},
		{
			name:       "Later profile root disk overrides the profile",
			profiles:   []api.Profile{{Name: "extra", Devices: map[string]map[string]string{}}, {Name: "default", Devices: map[string]map[string]string{"root": rootOn("pool1")}}},
			newDevices: map[string]map[string]string{"root": rootOn("pool2")},
		},
		{
			name:       "Profile without root disk changes another device",
			profiles:   []api.Profile{{Name: "default", Devices: map[string]map[string]string{"root": rootOn("pool1")}}, {Name: "extra", Devices: map[string]map[string]string{}}},
			newDevices: map[string]map[string]string{"eth0": nic},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			insts := map[int]db.InstanceArgs{
				1: {Name: "c1", Project: api.ProjectDefaultName, Devices: tt.instDevices, Profiles: tt.profiles},
			}

			err := checkProfileRootDiskUsage(insts, "extra", tt.newDevices)
			if tt.expectRefuse && err == nil {
				t.Fatal("Expected the profile update to be refused")
			}

			if !tt.expectRefuse && err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
		})
	}
}
