package dnsmasq

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_staticAllocationFileName(t *testing.T) {
	projectName := "test.project"
	instanceName := "test-instance"
	deviceName := "test/.-_--.device"
	fileName := StaticAllocationFileName(projectName, instanceName, deviceName)
	assert.Equal(t, "test.project_test-instance.test-.--_----.device", fileName)

	// Device "bar_c1.eth0" of "foo" in the default project must not share the file of "eth0" of "c1" in "foo.bar".
	assert.NotEqual(t, StaticAllocationFileName("foo.bar", "c1", "eth0"), StaticAllocationFileName("default", "foo", "bar_c1.eth0"))
}
