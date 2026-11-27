package cdi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"tags.cncf.io/container-device-interface/specs-go"
)

func TestSpecMountToNativeDev_SkipNvidiaDeviceListVolumeMounts(t *testing.T) {
	hostPath := t.TempDir()

	mounts := []*specs.Mount{
		// Marker added by the NVIDIA CDI spec generator.
		{HostPath: "/dev/null", ContainerPath: "/var/run/nvidia-container-devices/void", Options: []string{"ro", "nosuid", "nodev", "bind"}},
		{HostPath: "/dev/null", ContainerPath: "/var/run/nvidia-container-devices/../nvidia-container-devices/all"},
		{HostPath: "/dev/null", ContainerPath: "/run/nvidia-container-devices/void"},
		// Paths merely sharing the prefix must be kept.
		{HostPath: hostPath, ContainerPath: "/var/run/nvidia-container-devices-other"},
		{HostPath: hostPath, ContainerPath: "/run/nvidia-persistenced/socket"},
		{HostPath: hostPath, ContainerPath: "/mnt/container"},
	}

	configDevices := &ConfigDevices{}
	_, err := specMountToNativeDev(configDevices, ID{Vendor: NVIDIA, Class: GPU, Name: "0"}, mounts)
	require.NoError(t, err)

	require.Len(t, configDevices.BindMounts, 3)
	assert.Equal(t, "/var/run/nvidia-container-devices-other", configDevices.BindMounts[0]["path"])
	assert.Equal(t, "/run/nvidia-persistenced/socket", configDevices.BindMounts[1]["path"])
	assert.Equal(t, "/mnt/container", configDevices.BindMounts[2]["path"])
}
