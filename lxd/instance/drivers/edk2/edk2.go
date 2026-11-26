// Package edk2 contains the EDK2 (OVMF) firmware definitions used by VMs.
package edk2

import (
	"slices"
	"strings"
)

// FirmwarePair represents a combination of firmware code and vars files.
type FirmwarePair struct {
	Code string
	Vars string
}

// GenericFirmwares are the generic OVMF firmwares in order of preference.
var GenericFirmwares = []FirmwarePair{
	{Code: "OVMF_CODE.4MB.fd", Vars: "OVMF_VARS.4MB.fd"},
	{Code: "OVMF_CODE.2MB.fd", Vars: "OVMF_VARS.2MB.fd"},
	{Code: "OVMF_CODE.fd", Vars: "OVMF_VARS.fd"},
	{Code: "OVMF_CODE.fd", Vars: "qemu.nvram"},
}

// SecurebootFirmwares are the secure boot OVMF firmwares in order of preference.
var SecurebootFirmwares = []FirmwarePair{
	{Code: "OVMF_CODE.4MB.fd", Vars: "OVMF_VARS.4MB.ms.fd"},
	{Code: "OVMF_CODE.2MB.fd", Vars: "OVMF_VARS.2MB.ms.fd"},
	{Code: "OVMF_CODE.fd", Vars: "OVMF_VARS.ms.fd"},
	{Code: "OVMF_CODE.fd", Vars: "qemu.nvram"},
}

// CSMFirmwares are the CSM OVMF firmwares in order of preference.
var CSMFirmwares = []FirmwarePair{
	{Code: "OVMF_CODE.4MB.CSM.fd", Vars: "OVMF_VARS.4MB.CSM.fd"},
	{Code: "OVMF_CODE.2MB.CSM.fd", Vars: "OVMF_VARS.2MB.CSM.fd"},
	{Code: "OVMF_CODE.CSM.fd", Vars: "OVMF_VARS.CSM.fd"},
}

// additionalFirmwareVarsCandidates lists firmware vars file names used by newer LXD releases
// and other architectures/distributions so that VMs migrated or imported into LXD 5.0 with a
// qemu.nvram symlink targeting one of them are not rejected during metadata validation.
var additionalFirmwareVarsCandidates = []string{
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
}

// IsFirmwareVarsCandidate reports whether name is a known firmware vars file name
// that a VM's qemu.nvram symlink may legitimately point to.
func IsFirmwareVarsCandidate(name string) bool {
	if name == "" || name == "qemu.nvram" || strings.Contains(name, "/") {
		return false
	}

	if slices.Contains(additionalFirmwareVarsCandidates, name) {
		return true
	}

	for _, firmwares := range [][]FirmwarePair{GenericFirmwares, SecurebootFirmwares, CSMFirmwares} {
		for _, firmware := range firmwares {
			if firmware.Vars == name {
				return true
			}
		}
	}

	return false
}
