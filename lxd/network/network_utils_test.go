package network

import (
	"testing"

	"github.com/stretchr/testify/assert"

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
