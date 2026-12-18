//go:build linux && cgo && !agent

package cluster

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/canonical/lxd/shared/api"
)

func TestCheckGrowth(t *testing.T) {
	config := func(count int) map[string]string {
		config := make(map[string]string, count)
		for i := range count {
			config[fmt.Sprintf("user.%d", i)] = "x"
		}

		return config
	}

	devices := func(count int, keys int) map[string]map[string]string {
		devices := make(map[string]map[string]string, count)
		for i := range count {
			devices[fmt.Sprintf("dev%d", i)] = config(keys)
		}

		return devices
	}

	tests := []struct {
		name       string
		oldConfig  map[string]string
		config     map[string]string
		oldDevices map[string]map[string]string
		devices    map[string]map[string]string
		wantErr    bool
	}{
		{name: "At the limits", config: config(MaxConfigKeys), devices: devices(MaxDevices, MaxDeviceConfigKeys/MaxDevices)},
		{name: "Too many config keys", config: config(MaxConfigKeys + 1), wantErr: true},
		{name: "Empty values are not counted", config: map[string]string{"user.a": ""}},
		{name: "Too many devices", devices: devices(MaxDevices+1, 0), wantErr: true},
		{name: "Too many device config keys", devices: devices(1, MaxDeviceConfigKeys+1), wantErr: true},
		{name: "Config over the limit not growing", oldConfig: config(MaxConfigKeys + 2), config: config(MaxConfigKeys + 2)},
		{name: "Config over the limit growing", oldConfig: config(MaxConfigKeys + 1), config: config(MaxConfigKeys + 2), wantErr: true},
		{name: "Devices over the limit not growing", oldDevices: devices(MaxDevices+1, 0), devices: devices(MaxDevices+1, 0)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := CheckGrowth(test.oldConfig, test.config, test.oldDevices, test.devices)
			if test.wantErr {
				assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
