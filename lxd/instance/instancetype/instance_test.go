package instancetype

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigKeyCheckerMicroVM(t *testing.T) {
	tests := []struct {
		key   string
		valid bool
	}{
		// Valid keys for MicroVM (from Any)
		{"limits.cpu", true},
		{"limits.memory", true},
		{"security.protection.delete", true},
		{"raw.apparmor", true},
		{"user.my-key", true},
		{"environment.MY_VAR", true},

		// VM-only keys must not be valid for MicroVM (no inheritance from VM)
		{"agent.nic_config", false},
		{"raw.qemu", false},
		{"raw.qemu.conf", false},
		{"boot.mode", false},
		{"boot.debug_edk2", false},
		{"security.agent.metrics", false},
		{"security.sev", false},
		{"limits.max_bus_ports", false},

		// Container-only keys must not be valid for MicroVM
		{"raw.lxc", false},
		{"raw.seccomp", false},
		{"security.nesting", false},
		{"security.privileged", false},
		{"security.protection.shift", false},

		// Unknown / random keys
		{"invalid.key", false},
		{"random_config_key", false},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			_, err := ConfigKeyChecker(tt.key, MicroVM)
			if tt.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestConfigKeyCheckerLXCConfigKeys(t *testing.T) {
	prefixes := []string{"environment.", "linux.sysctl.", "limits.kernel."}

	tests := []struct {
		name       string
		suffix     string
		value      string
		keyValid   bool
		valueValid bool
	}{
		{name: "valid", suffix: "net.ipv4.ip_forward", value: "1", keyValid: true, valueValid: true},
		{name: "value with spaces and symbols", suffix: "FOO_BAR", value: "a b=c:/d", keyValid: true, valueValid: true},
		{name: "empty value", suffix: "FOO", value: "", keyValid: true, valueValid: true},
		{name: "value with line feed", suffix: "FOO", value: "foo\nlxc.hook.pre-start=/bin/sh", keyValid: true},
		{name: "value with carriage return", suffix: "FOO", value: "foo\rbar", keyValid: true},
		{name: "value with NUL", suffix: "FOO", value: "foo\x00bar", keyValid: true},
		{name: "value with tab", suffix: "FOO", value: "foo\tbar", keyValid: true},
		{name: "value with DEL", suffix: "FOO", value: "foo\x7fbar", keyValid: true},
		{name: "value with C1 control", suffix: "FOO", value: "foo\u0085bar", keyValid: true},
		{name: "key with line feed", suffix: "FOO\nlxc.hook.pre-start", value: "bar"},
		{name: "key with carriage return", suffix: "FOO\r", value: "bar"},
		{name: "key with NUL", suffix: "FOO\x00", value: "bar"},
		{name: "key with equals", suffix: "FOO=BAR", value: "bar"},
	}

	for _, instanceType := range []Type{Any, Container, VM, MicroVM} {
		for _, prefix := range prefixes {
			for _, tt := range tests {
				key := prefix + tt.suffix
				t.Run(fmt.Sprintf("%s/%s/%s", instanceType, prefix, tt.name), func(t *testing.T) {
					checker, err := ConfigKeyChecker(key, instanceType)
					if !tt.keyValid {
						assert.Error(t, err)
						return
					}

					require.NoError(t, err)

					err = checker(tt.value)
					if tt.valueValid {
						assert.NoError(t, err)
					} else {
						assert.Error(t, err)
					}
				})
			}
		}
	}
}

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
		for _, instType := range []Type{Container, VM, Any} {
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

func TestConfigKeyCheckerSeccompSyscallList(t *testing.T) {
	tests := []struct {
		value string
		valid bool
	}{
		{"", true},
		{"keyctl", true},
		{"keyctl\nmount\n", true},
		{"keyctl errno 38\nadd_key kill\n", true},
		{"keyctl\n[all]\nsched_setscheduler notify\n", false},
		{"keyctl\n[x86_64]\nmount\n", false},
		{"  [all]", false},
		{"mknod notify", false},
		{"mknod NOTIFY [1,8192,SCMP_CMP_MASKED_EQ,61440]", false},
		{"allowlist", false},
		{"mount-x", false},
	}

	for _, key := range []string{"security.syscalls.allow", "security.syscalls.deny"} {
		checker, err := ConfigKeyChecker(key, Container)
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
