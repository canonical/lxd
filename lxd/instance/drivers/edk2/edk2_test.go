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
		"OVMF_VARS_4M.fd",
		"OVMF_VARS_4M.ms.fd",
		"OVMF_VARS_4M.secboot.fd",
		"OVMF_VARS.4m.fd",
		"OVMF_VARS.secboot.fd",
		"AAVMF_VARS.fd",
		"AAVMF_VARS.ms.fd",
		"RISCV_VIRT_VARS.fd",
		"ovmf-x86_64-4m-vars.bin",
		"ovmf-x86_64-vars.bin",
		"ovmf-x86_64-ms-4m-vars.bin",
		"ovmf-x86_64-ms-vars.bin",
		"bios-256k.bin",
		"seabios.bin",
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
