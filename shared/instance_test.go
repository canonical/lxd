package shared

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/instance/instancetype"
)

func TestConfigKeyCheckerVolatileHwaddr(t *testing.T) {
	tests := []struct {
		value string
		valid bool
	}{
		{"", true},
		{"00:16:3e:00:00:01", true},
		{"00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:01", true},
		{"not-a-mac", false},
		{"00:16:3e:00:00:01\n", false},
		{"00:16:3e:00:00:01,10.0.0.5,victim\n00:16:3e:aa:bb:cc,10.0.0.1,gateway-hijack", false},
	}

	keys := []string{"volatile.eth0.hwaddr", "volatile.eth0.last_state.hwaddr", "volatile.eth0.last_state.vf.hwaddr"}
	for _, key := range keys {
		for _, instType := range []instancetype.Type{instancetype.Container, instancetype.VM, instancetype.Any} {
			checker, err := ConfigKeyChecker(key, instType)
			require.NoError(t, err)

			for _, tt := range tests {
				err = checker(tt.value)
				if tt.valid {
					assert.NoError(t, err, "key %q value %q", key, tt.value)
				} else {
					assert.Error(t, err, "key %q value %q", key, tt.value)
				}
			}
		}
	}
}
