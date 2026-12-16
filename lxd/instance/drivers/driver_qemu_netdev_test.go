package drivers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNICQueueCount checks that the NIC queue count has a lower bound and is capped at the kernel limit.
func TestNICQueueCount(t *testing.T) {
	tests := []struct {
		cpuCount int
		expected int
	}{
		{0, 2},
		{1, 2},
		{2, 2},
		{8, 8},
		{256, 256},
		{257, 256},
		{100000, 256},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.expected, nicQueueCount(tt.cpuCount), "cpuCount=%d", tt.cpuCount)
	}
}
