package drivers

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLxcCommandSocket(t *testing.T) {
	lxcPath := "/var/snap/lxd/common/lxd/containers"
	longName := strings.Repeat("p", 30) + "_" + strings.Repeat("c", 40)

	tests := []struct {
		name     string
		instance string
		expected string
	}{
		{
			name:     "short name uses the path",
			instance: "proj_c1",
			expected: "@" + lxcPath + "/proj_c1/command",
		},
		{
			name:     "longest name using the path",
			instance: strings.Repeat("a", 105-len(lxcPath+"//command")),
			expected: "@" + lxcPath + "/" + strings.Repeat("a", 105-len(lxcPath+"//command")) + "/command",
		},
		{
			name:     "long name uses the hash",
			instance: longName,
			expected: "@lxc/2f55f1171ff19fcd/command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, lxcCommandSocket(lxcPath, tt.instance))
		})
	}
}

func TestLxcCommandSocketConflict(t *testing.T) {
	lxcPath := "/var/snap/lxd/common/lxd/containers"
	longName := strings.Repeat("p", 30) + "_" + strings.Repeat("c", 40)

	tests := []struct {
		name     string
		instance string
		others   []string
		conflict string
	}{
		{
			name:     "short names are never shared",
			instance: "proj_c1",
			others:   []string{"proj_c1"},
		},
		{
			name:     "different long names",
			instance: longName,
			others:   []string{"proj_c1", longName + "x"},
		},
		{
			name:     "long name with the same hash",
			instance: longName,
			others:   []string{"proj_c1", longName},
			conflict: longName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			other, conflict := lxcCommandSocketConflict(lxcPath, tt.instance, tt.others)
			assert.Equal(t, tt.conflict != "", conflict)
			assert.Equal(t, tt.conflict, other)
		})
	}
}
