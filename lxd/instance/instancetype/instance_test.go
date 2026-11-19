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
