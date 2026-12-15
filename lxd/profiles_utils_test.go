package main

import (
	"errors"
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

func TestProfileUpdateFailuresIsTyped(t *testing.T) {
	inst := db.InstanceArgs{Project: "default", Name: "c1"}
	err := profileUpdateFailures(map[*db.InstanceArgs]error{&inst: errors.New("Boom")})

	var instancesErr profileInstancesError
	if !errors.As(err, &instancesErr) {
		t.Fatalf("Expected a profileInstancesError, got %T", err)
	}
}

func TestProfileLimitLowered(t *testing.T) {
	tests := []struct {
		key      string
		old      string
		new      string
		expected bool
	}{
		{"limits.cpu", "4", "2", true},
		{"limits.cpu", "2", "4", false},
		{"limits.cpu", "4", "4", false},
		{"limits.cpu", "", "2", true},
		{"limits.cpu", "2", "", false},
		{"limits.cpu", "0-3", "2", true},
		{"limits.cpu", "2", "0-3", false},
		{"limits.cpu", "0-3", "0,1", true},
		{"limits.cpu", "4", "garbage", true},
		{"limits.memory", "2GiB", "1GiB", true},
		{"limits.memory", "1GiB", "2GiB", false},
		{"limits.memory", "1GiB", "1024MiB", false},
		{"limits.memory", "50%", "25%", true},
		{"limits.memory", "25%", "50%", false},
		{"limits.memory", "50%", "1GiB", true},
		{"limits.memory", "", "1GiB", true},
		{"limits.memory", "1GiB", "", false},
	}

	for _, tt := range tests {
		got := profileLimitLowered(tt.key, tt.old, tt.new)
		if got != tt.expected {
			t.Errorf("%s from %q to %q: expected lowered %v, got %v", tt.key, tt.old, tt.new, tt.expected, got)
		}
	}
}

func TestProfileLimitsRevertNeeded(t *testing.T) {
	limited := &api.Project{Name: "limited", Config: map[string]string{"limits.cpu": "8", "limits.memory": "8GiB"}}
	unlimited := &api.Project{Name: "unlimited"}
	projects := map[string]*api.Project{"limited": limited, "unlimited": unlimited}

	tests := []struct {
		name         string
		failedIn     string
		running      bool
		other        map[string]string
		local        map[string]string
		old          map[string]string
		new          map[string]string
		expectRevert bool
	}{
		{"CPU lowered in limited project", "limited", true, nil, nil, map[string]string{"limits.cpu": "4"}, map[string]string{"limits.cpu": "2"}, true},
		{"Memory lowered in limited project", "limited", true, nil, nil, map[string]string{"limits.memory": "4GiB"}, map[string]string{"limits.memory": "2GiB"}, true},
		{"CPU raised in limited project", "limited", true, nil, nil, map[string]string{"limits.cpu": "2"}, map[string]string{"limits.cpu": "4"}, false},
		{"Other key changed in limited project", "limited", true, nil, nil, map[string]string{"user.foo": "a"}, map[string]string{"user.foo": "b"}, false},
		{"CPU lowered in unlimited project", "unlimited", true, nil, nil, map[string]string{"limits.cpu": "4"}, map[string]string{"limits.cpu": "2"}, false},
		{"CPU lowered on a stopped instance", "limited", false, nil, nil, map[string]string{"limits.cpu": "4"}, map[string]string{"limits.cpu": "2"}, false},
		{"CPU unset falls back to a lower value of another profile", "limited", true, map[string]string{"limits.cpu": "1"}, nil, map[string]string{"limits.cpu": "4"}, map[string]string{}, true},
		{"CPU lowered but set on the instance", "limited", true, nil, map[string]string{"limits.cpu": "4"}, map[string]string{"limits.cpu": "4"}, map[string]string{"limits.cpu": "2"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := db.InstanceArgs{
				Project: tt.failedIn,
				Name:    "c1",
				Config:  tt.local,
				Profiles: []api.Profile{
					{Name: "other", Config: tt.other},
					{Name: "limits", Config: tt.old},
				},
			}

			failures := map[*db.InstanceArgs]error{&inst: errors.New("Boom")}
			isRunning := func(*db.InstanceArgs) bool { return tt.running }
			got := profileLimitsRevertNeeded(failures, projects, "limits", api.ProfilePut{Config: tt.old}, api.ProfilePut{Config: tt.new}, isRunning)
			if got != tt.expectRevert {
				t.Errorf("Expected revert %v, got %v", tt.expectRevert, got)
			}
		})
	}
}

func TestProfileUpdateNotifyRevert(t *testing.T) {
	old := api.ProfilePut{Config: map[string]string{"limits.cpu": "2", "limits.memory": "4GiB"}}
	applied := api.ProfilePut{Config: map[string]string{"limits.cpu": "4", "limits.memory": "2GiB"}}

	tests := []struct {
		name          string
		revertOnApply bool
		revertOnUndo  bool
		restoreErr    error
		expectNotify  []api.ProfilePut
		expectRestore int
		expectErr     bool
	}{
		{"No member asks for a revert", false, false, nil, []api.ProfilePut{old}, 0, false},
		{"A member asks for a revert", true, false, nil, []api.ProfilePut{old, applied}, 1, true},
		{"A member fails applying the revert", true, true, nil, []api.ProfilePut{old, applied}, 1, true},
		{"The profile changed before the revert", true, false, errors.New("Profile was changed concurrently"), []api.ProfilePut{old}, 1, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			applyRevertErr := errors.New("Cannot lower limit")
			undoRevertErr := errors.New("Undo revert failed")
			var notified []api.ProfilePut
			notify := func(sent api.ProfilePut) (error, error) {
				notified = append(notified, sent)

				// The first notification sends the replaced profile, a later one undoes the applied profile.
				if len(notified) == 1 && tt.revertOnApply {
					return applyRevertErr, nil
				}

				if len(notified) > 1 && tt.revertOnUndo {
					return undoRevertErr, nil
				}

				return nil, nil
			}

			restored := 0
			restore := func() error {
				restored++
				return tt.restoreErr
			}

			err := profileUpdateNotifyRevert("default", "limits", old, applied, notify, restore)
			if (err != nil) != tt.expectErr {
				t.Errorf("Expected error %v, got %v", tt.expectErr, err)
			}

			if tt.revertOnApply && !errors.Is(err, applyRevertErr) {
				t.Errorf("Expected error wrapping %v, got %v", applyRevertErr, err)
			}

			if restored != tt.expectRestore {
				t.Errorf("Expected %d restores, got %d", tt.expectRestore, restored)
			}

			if len(notified) != len(tt.expectNotify) {
				t.Fatalf("Expected %d notifications, got %d", len(tt.expectNotify), len(notified))
			}

			for i := range notified {
				if !profilePutEqual(notified[i], tt.expectNotify[i]) {
					t.Errorf("Notification %d: expected %v, got %v", i, tt.expectNotify[i], notified[i])
				}
			}
		})
	}
}
