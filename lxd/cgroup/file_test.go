package cgroup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnifiedPath(t *testing.T) {
	for _, tt := range []struct {
		name       string
		membership string
		want       string
	}{
		{"root", "0::/\n", "/"},
		{"delegated", "0::/system.slice/lxd.service\n", "/system.slice/lxd.service"},
		{"colon in path", "0::/child:1\n", "/child:1"},
		{"legacy", "1:name=systemd:/init.scope\n", ""},
		{"separate v1 mount", "1:net_cls:/\n0::/init.scope\n", "/init.scope"},
		{"separate v1 mount last", "0::/init.scope\n1:net_cls:/\n", "/init.scope"},
		{"empty", "", ""},
		{"outside namespace", "0::/../other\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, err := unifiedPath(tt.membership)
			if tt.want == "" {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.want, path)
		})
	}
}

// TestHierarchyRoot distinguishes the conventional hybrid layout from a unified
// root, including when the daemon has only a subset of the host's controllers.
func TestHierarchyRoot(t *testing.T) {
	root := t.TempDir()
	err := os.MkdirAll(filepath.Join(root, "unified", "daemon"), 0755)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(root, "unified", "daemon", "cgroup.controllers"), []byte("cpu"), 0600)
	require.NoError(t, err)

	_, err = detectResources(root, "/daemon")
	require.ErrorContains(t, err, "requires a unified cgroup v2 hierarchy")

	err = os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory"), 0600)
	require.NoError(t, err)
	err = os.Mkdir(filepath.Join(root, "daemon"), 0755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(root, "daemon", "cgroup.controllers"), []byte("cpu"), 0600)
	require.NoError(t, err)

	info, err := detectResources(root, "/daemon")
	require.NoError(t, err)
	require.True(t, info.Supports(CPU))
	require.False(t, info.Supports(Memory))
}
