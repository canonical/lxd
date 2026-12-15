package network

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
)

func TestInterfaceExists(t *testing.T) {
	tests := []struct {
		nic      string
		expected bool
	}{
		{"", false},
		{".", false},
		{"..", false},
		{"../lo", false},
		{"lo/..", false},
		{"a/b", false},
		{"lo", shared.PathExists("/sys/class/net/lo")},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.expected, InterfaceExists(tt.nic), "nic=%q", tt.nic)
	}
}

func TestSubnetContains(t *testing.T) {
	tests := []struct {
		outer    string
		inner    string
		expected bool
	}{
		{"10.0.0.0/8", "10.1.0.0/16", true},
		{"10.1.0.0/16", "10.0.0.0/8", false},
		{"10.0.0.0/8", "192.168.0.0/16", false},
		{"2001:db8::/32", "2001:db8:1::/48", true},
		{"10.0.0.0/8", "2001:db8::/32", false},
		// IPv4-mapped IPv6 subnets are sized as the IPv4 subnets they are.
		{"10.0.0.0/8", "::ffff:10.1.0.0/112", true},
		{"::ffff:10.0.0.0/104", "10.1.0.0/16", true},
		{"10.1.0.0/16", "::ffff:10.0.0.0/104", false},
	}

	for _, tt := range tests {
		_, outer, err := net.ParseCIDR(tt.outer)
		require.NoError(t, err)

		_, inner, err := net.ParseCIDR(tt.inner)
		require.NoError(t, err)

		assert.Equal(t, tt.expected, SubnetContains(outer, inner), "outer=%q inner=%q", tt.outer, tt.inner)
	}
}
