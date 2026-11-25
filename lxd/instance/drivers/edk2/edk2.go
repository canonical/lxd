// Package edk2 contains the EDK2 (OVMF) firmware definitions used by VMs.
package edk2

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
