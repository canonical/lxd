package edk2

import (
	"testing"
)

func TestIsFirmwareVarsCandidate(t *testing.T) {
	for _, valid := range []string{
		"OVMF_VARS_4M.fd",
		"OVMF_VARS.4MB.ms.fd",
		"OVMF_VARS.4MB.CSM.fd",
		"AAVMF_VARS.fd",
		"bios-256k.bin",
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
		"/etc/shadow",
		"../OVMF_VARS.fd",
	} {
		if IsFirmwareVarsCandidate(invalid) {
			t.Errorf("Expected %q not to be a valid firmware vars candidate", invalid)
		}
	}
}
