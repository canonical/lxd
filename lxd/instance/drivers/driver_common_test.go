package drivers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/shared/api"
)

func TestInstanceOwnConfigChanged(t *testing.T) {
	config := map[string]string{"limits.cpu": "1", "volatile.eth0.hwaddr": "00:16:3e:00:00:01"}
	devices := deviceConfig.Devices{"eth0": deviceConfig.Device{"type": "nic", "network": "lxdbr0"}}
	profiles := []api.Profile{{Name: "default"}}

	tests := []struct {
		name        string
		newConfig   map[string]string
		newDevices  deviceConfig.Devices
		newProfiles []api.Profile
		changed     bool
	}{
		{
			name:        "Only volatile keys changed",
			newConfig:   map[string]string{"limits.cpu": "1", "volatile.eth0.hwaddr": "00:16:3e:00:00:02", "volatile.uuid": "x"},
			newDevices:  devices,
			newProfiles: profiles,
			changed:     false,
		},
		{
			name:        "Config key changed",
			newConfig:   map[string]string{"limits.cpu": "2", "volatile.eth0.hwaddr": "00:16:3e:00:00:01"},
			newDevices:  devices,
			newProfiles: profiles,
			changed:     true,
		},
		{
			name:        "Device changed",
			newConfig:   config,
			newDevices:  deviceConfig.Devices{"eth0": deviceConfig.Device{"type": "nic", "network": "other"}},
			newProfiles: profiles,
			changed:     true,
		},
		{
			name:        "Profile list changed",
			newConfig:   config,
			newDevices:  devices,
			newProfiles: []api.Profile{{Name: "default"}, {Name: "extra"}},
			changed:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.changed, instanceOwnConfigChanged(config, tt.newConfig, devices, tt.newDevices, profiles, tt.newProfiles))
		})
	}
}
