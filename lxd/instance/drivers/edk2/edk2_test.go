package edk2

import (
	"testing"
)

func TestIsFirmwareVarsCandidate(t *testing.T) {
	for _, valid := range []string{
		"OVMF_VARS.4MB.fd",
		"OVMF_VARS.2MB.fd",
		"OVMF_VARS.fd",
		"OVMF_VARS.4MB.ms.fd",
		"OVMF_VARS.ms.fd",
		"OVMF_VARS.4MB.CSM.fd",
		"OVMF_VARS.CSM.fd",
	} {
		if !IsFirmwareVarsCandidate(valid) {
			t.Errorf("Expected %q to be a valid firmware vars candidate", valid)
		}
	}

	for _, invalid := range []string{
		"",
		".",
		"..",
		"qemu.nvram",
		"backup.yaml",
		"metadata.yaml",
		"rootfs",
		"root.img",
		"OVMF_CODE.4MB.fd",
		"/etc/shadow",
		"../OVMF_VARS.fd",
	} {
		if IsFirmwareVarsCandidate(invalid) {
			t.Errorf("Expected %q not to be a valid firmware vars candidate", invalid)
		}
	}
}
