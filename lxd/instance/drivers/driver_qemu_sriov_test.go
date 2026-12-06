package drivers

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
)

func TestQemuSRIOVGroupAllocation(t *testing.T) {
	var cfg []cfgSection
	bus := qemuNewBus("pcie", &cfg)

	group := "lxd_sriov_p2p0"

	busName, address, multifunction := bus.allocateSRIOV(group)
	require.NotEmpty(t, busName)
	assert.Equal(t, "00.0", address)
	assert.True(t, multifunction)

	for i := 1; i <= qemuSRIOVMaxVFs; i++ {
		vfBusName, vfAddress, vfMultifunction := bus.allocateSRIOV(group)
		assert.Equal(t, busName, vfBusName)
		assert.Equal(t, fmt.Sprintf("00.%d", i), vfAddress)
		assert.False(t, vfMultifunction)
	}
}

func TestQemuSRIOVGroups(t *testing.T) {
	pf := &deviceConfig.RunConfig{NetworkInterface: []deviceConfig.RunConfigItem{
		{Key: "devName", Value: "p2p0"},
		{Key: "sriov-role", Value: "pf"},
	}}

	vf1 := &deviceConfig.RunConfig{NetworkInterface: []deviceConfig.RunConfigItem{
		{Key: "devName", Value: "p2p2"},
		{Key: "sriov-role", Value: "vf"},
		{Key: "sriov-pf", Value: "p2p0"},
	}}

	vf2 := &deviceConfig.RunConfig{NetworkInterface: []deviceConfig.RunConfigItem{
		{Key: "devName", Value: "p2p1"},
		{Key: "sriov-role", Value: "vf"},
		{Key: "sriov-pf", Value: "p2p0"},
	}}

	groups, handled, err := qemuSRIOVGroups([]*deviceConfig.RunConfig{vf1, pf, vf2})
	require.NoError(t, err)
	require.Len(t, groups, 1)

	group := groups[pf]
	require.NotNil(t, group)
	assert.Equal(t, pf, group.pf)
	require.Len(t, group.vfs, 2)
	assert.Equal(t, "p2p1", qemuRunConfigValue(group.vfs[0], "devName"))
	assert.Equal(t, "p2p2", qemuRunConfigValue(group.vfs[1], "devName"))
	assert.True(t, handled[vf1])
	assert.True(t, handled[vf2])
}

func TestQemuSRIOVGroupsMissingParent(t *testing.T) {
	vf := &deviceConfig.RunConfig{NetworkInterface: []deviceConfig.RunConfigItem{
		{Key: "devName", Value: "p2p1"},
		{Key: "sriov-role", Value: "vf"},
		{Key: "sriov-pf", Value: "p2p0"},
	}}

	_, _, err := qemuSRIOVGroups([]*deviceConfig.RunConfig{vf})
	require.ErrorContains(t, err, `parent "p2p0" not found`)
}

func TestQemuSRIOVGroupAllocationNamespace(t *testing.T) {
	var cfg []cfgSection
	bus := qemuNewBus("pcie", &cfg)

	// An ordinary device whose name produces the same suffix as an SR-IOV group
	// must not share that group.
	ordinaryBus, ordinaryAddress, ordinaryMultifunction := bus.allocate("lxd_sriov_p2p0")
	assert.Equal(t, "00.0", ordinaryAddress)
	assert.True(t, ordinaryMultifunction)

	sriovBus, sriovAddress, sriovMultifunction := bus.allocateSRIOV("lxd_sriov_p2p0")
	assert.NotEqual(t, ordinaryBus, sriovBus)
	assert.Equal(t, "00.0", sriovAddress)
	assert.True(t, sriovMultifunction)
}
