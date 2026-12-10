package cgroup

import (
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
