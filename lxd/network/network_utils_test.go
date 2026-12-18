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

func TestParsePortRange(t *testing.T) {
	tests := []struct {
		value    string
		wantBase int64
		wantSize int64
		wantErr  bool
	}{
		{value: "80", wantBase: 80, wantSize: 1},
		{value: "0-65535", wantBase: 0, wantSize: 65536},
		{value: "65536", wantErr: true},
		{value: "1-65536", wantErr: true},
		{value: "1-9223372036854775806", wantErr: true},
		{value: "0-9223372036854775807", wantErr: true},
		{value: "81-80", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			base, size, err := ParsePortRange(tt.value)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantBase, base)
			assert.Equal(t, tt.wantSize, size)
		})
	}
}
