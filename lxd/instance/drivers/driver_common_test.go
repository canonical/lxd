package drivers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
)

func TestDeviceVolatile(t *testing.T) {
	d := &common{
		localConfig: map[string]string{
			"volatile.eth0.hwaddr":           "00:16:3e:00:00:01",
			"volatile.eth0.last_state.mtu":   "1500",
			"volatile.eth0.100.hwaddr":       "00:16:3e:00:00:02",
			"volatile.eth0.100.host_name":    "veth100",
			"volatile.eth0.removed.hwaddr":   "00:16:3e:00:00:03",
			"volatile.eth1.hwaddr":           "00:16:3e:00:00:04",
			"volatile.base_image":            "abc",
			"volatile.eth0.100.last_state.x": "y",
		},
		localDevices: deviceConfig.Devices{
			"eth0": {"type": "nic"},
		},
		expandedDevices: deviceConfig.Devices{
			"eth0":     {"type": "nic"},
			"eth0.100": {"type": "nic"},
			"eth1":     {"type": "nic"},
		},
	}

	// Keys of a device that no longer exists are still attributed to the shorter device name.
	assert.Equal(t, map[string]string{
		"hwaddr":         "00:16:3e:00:00:01",
		"last_state.mtu": "1500",
		"removed.hwaddr": "00:16:3e:00:00:03",
	}, d.deviceVolatile("eth0"))

	assert.Equal(t, map[string]string{
		"hwaddr":       "00:16:3e:00:00:02",
		"host_name":    "veth100",
		"last_state.x": "y",
	}, d.deviceVolatile("eth0.100"))

	assert.Equal(t, map[string]string{"hwaddr": "00:16:3e:00:00:04"}, d.deviceVolatile("eth1"))
	assert.Empty(t, d.deviceVolatile("eth2"))
}

func TestNeedsNewInstanceID(t *testing.T) {
	nic := deviceConfig.Device{"type": "nic"}
	tests := []struct {
		name          string
		changedConfig []string
		localConfig   map[string]string
		oldDevices    deviceConfig.Devices
		newDevices    deviceConfig.Devices
		want          bool
	}{
		{name: "no change", want: false},
		{name: "unrelated key", changedConfig: []string{"limits.cpu", "user.foo"}, want: false},
		{name: "cloud-init user-data", changedConfig: []string{"cloud-init.user-data"}, want: true},
		{name: "cloud-init vendor-data", changedConfig: []string{"cloud-init.vendor-data"}, want: true},
		{name: "cloud-init network-config", changedConfig: []string{"cloud-init.network-config"}, want: true},
		{name: "user user-data", changedConfig: []string{"user.user-data"}, want: true},
		{name: "user vendor-data", changedConfig: []string{"user.vendor-data"}, want: true},
		{name: "user network-config", changedConfig: []string{"user.network-config"}, want: true},
		{name: "cloud-init ssh key", changedConfig: []string{"cloud-init.ssh-keys.alice"}, want: true},
		{
			name:       "named NIC added",
			oldDevices: deviceConfig.Devices{"eth0": {"type": "nic", "name": "eth0"}},
			newDevices: deviceConfig.Devices{"eth0": {"type": "nic", "name": "eth0"}, "eth1": {"type": "nic", "name": "eth1"}},
			want:       true,
		},
		{
			name:       "NIC renamed",
			oldDevices: deviceConfig.Devices{"eth0": {"type": "nic", "name": "eth0"}},
			newDevices: deviceConfig.Devices{"eth0": {"type": "nic", "name": "eth9"}},
			want:       true,
		},
		{
			name:       "non-NIC device added",
			oldDevices: deviceConfig.Devices{"eth0": {"type": "nic", "name": "eth0"}},
			newDevices: deviceConfig.Devices{"eth0": {"type": "nic", "name": "eth0"}, "data": {"type": "disk", "path": "/data"}},
			want:       false,
		},
		{
			// Loading the new NIC has already stored its generated name by the time the check runs.
			name:        "NIC with a volatile name added",
			localConfig: map[string]string{"volatile.net0.name": "eth0", "volatile.net1.name": "eth1"},
			oldDevices:  deviceConfig.Devices{"net0": nic},
			newDevices:  deviceConfig.Devices{"net0": nic, "net1": nic},
			want:        true,
		},
		{
			name:        "NICs with volatile names unchanged",
			localConfig: map[string]string{"volatile.net0.name": "eth0", "volatile.net1.name": "eth1"},
			oldDevices:  deviceConfig.Devices{"net0": nic, "net1": nic},
			newDevices:  deviceConfig.Devices{"net0": nic, "net1": nic},
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &common{localConfig: tt.localConfig, expandedDevices: tt.newDevices}
			assert.Equal(t, tt.want, d.needsNewInstanceID(tt.changedConfig, tt.oldDevices))
		})
	}
}
