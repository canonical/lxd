package device

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsValidBridgeName(t *testing.T) {
	tests := []struct {
		name     string
		expected bool
	}{
		{"", false},
		{".", false},
		{"..", false},
		{"../x", false},
		{"../../storage-pools/default/containers/c1/rootfs/tmp", false},
		{"a/b", false},
		{"lxdbr0", true},
		{"br0.100", true},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.expected, isValidBridgeName(tt.name), "name=%q", tt.name)
	}
}

func TestNicValidHostTable(t *testing.T) {
	tests := []struct {
		value   string
		wantErr bool
	}{
		{"0", true},
		{"100", false},
		{"254", false},
		{"255", true},
		{"abc", true},
	}

	for _, tt := range tests {
		err := nicValidHostTable(tt.value)
		assert.Equal(t, tt.wantErr, err != nil, "value=%q err=%v", tt.value, err)
	}
}
