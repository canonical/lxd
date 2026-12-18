//go:build !armhf && !arm && !arm32

package cdi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/NVIDIA/nvidia-container-toolkit/pkg/nvcdi"
	"github.com/NVIDIA/nvidia-container-toolkit/pkg/nvcdi/transform"
	"go.yaml.in/yaml/v2"
	cdicache "tags.cncf.io/container-device-interface/pkg/cdi"
	"tags.cncf.io/container-device-interface/specs-go"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
)

const (
	// defaultNvidiaTegraMountSpecPath is default location of CSV files that define the modifications required to the OCI spec.
	defaultNvidiaTegraMountSpecPath = "/etc/nvidia-container-runtime/host-files-for-container.d"

	// cdiTestSpecDirsEnv is an internal test-only environment variable naming colon-separated
	// directories to search for pre-generated CDI specs before falling back to vendor generation.
	cdiTestSpecDirsEnv = "LXD_TEST_CDI_SPEC_DIRS"
)

// defaultNvidiaTegraCSVFiles returns the default CSV files for the Nvidia Tegra platform.
func defaultNvidiaTegraCSVFiles(rootPath string) []string {
	files := []string{
		"devices.csv",
		"drivers.csv",
		"l4t.csv",
	}

	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, filepath.Join(rootPath, defaultNvidiaTegraMountSpecPath, file))
	}

	return paths
}

// gpuInterfaceInfo holds details about the discovered GPU interface snap.
type gpuInterfaceInfo struct {
	snapName            string // snap name, e.g. "mesa-2604" or "mesa-2404".
	providerWrapperPath string // absolute path to the GPU provider wrapper binary.
	configSharePath     string // GPU-specific config search base path.
}

// gpuInterfaceCandidates lists the connected GPU interface runtime configurations
// in strict preference order (newest first).
var gpuInterfaceCandidates = []struct {
	snapName       string
	wrapperRelPath string
	configRelPath  string
}{
	// mesa-2604 stacks its assets inside 'mesa-2604/usr/share'.
	{
		snapName:       "mesa-2604",
		wrapperRelPath: "/gpu-2604/bin/gpu-2604-provider-wrapper",
		configRelPath:  "/gpu-2604/mesa-2604/usr/share",
	},
	// mesa-2404 exposes its assets directly at its layout mount slice root.
	{
		snapName:       "mesa-2404",
		wrapperRelPath: "/gpu-2404/bin/gpu-2404-provider-wrapper",
		configRelPath:  "/gpu-2404",
	},
}

// discoverGPUInterface discovers which GPU interface snap (mesa-2604 or mesa-2404) is
// connected to the LXD snap, preferring the newer version.
func discoverGPUInterface(snapRoot string) (*gpuInterfaceInfo, error) {
	for _, c := range gpuInterfaceCandidates {
		wrapperPath := snapRoot + c.wrapperRelPath
		if shared.PathExists(wrapperPath) {
			return &gpuInterfaceInfo{
				snapName:            c.snapName,
				providerWrapperPath: wrapperPath,
				configSharePath:     snapRoot + c.configRelPath,
			}, nil
		}
	}

	return nil, errors.New("Failed finding a GPU provider wrapper. Please ensure the mesa-2604 or mesa-2404 snap is connected to LXD")
}

// generateNvidiaSpec generates a CDI spec for an Nvidia vendor.
func generateNvidiaSpec(isCore bool, cdiID ID, inst instance.Instance) (*specs.Spec, error) {
	l := logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "cdiID": cdiID.String()})
	mode := nvcdi.ModeAuto
	if cdiID.Class == IGPU {
		mode = nvcdi.ModeCSV
	}

	indexDeviceNamer, err := nvcdi.NewDeviceNamer(nvcdi.DeviceNameStrategyIndex)
	if err != nil {
		return nil, fmt.Errorf("Failed creating device namer with index strategy: %w", err)
	}

	uuidDeviceNamer, err := nvcdi.NewDeviceNamer(nvcdi.DeviceNameStrategyUUID)
	if err != nil {
		return nil, fmt.Errorf("Failed creating device namer with uuid strategy: %w", err)
	}

	nvidiaCTKPath, err := exec.LookPath("nvidia-ctk")
	if err != nil {
		return nil, fmt.Errorf("Failed finding the nvidia-ctk binary: %w", err)
	}

	rootPath := ""
	devRootPath := ""
	configSearchPaths := []string{}
	if isCore {
		devRootPath = "/"

		gpuInfo, err := discoverGPUInterface(os.Getenv("SNAP"))
		if err != nil {
			return nil, err
		}

		//
		// NVIDIA_DRIVER_ROOT environment variable name comes from:
		// https://git.launchpad.net/~canonical-kernel-snaps/canonical-kernel-snaps/+git/kernel-snaps-u24.04/commit/?id=928d273d881abc8599f9cb754eeb753aa7113852
		//
		// You may wonder why we need this provider-wrapper printenv
		// NVIDIA_DRIVER_ROOT machinery instead of simple
		// os.Getenv("NVIDIA_DRIVER_ROOT"). Reason is that the mesa snap or
		// pc-kernel may be upgraded (refreshed) while LXD snap version remains
		// the same and there is no guarantee that NVIDIA_DRIVER_ROOT value
		// won't change between those refreshes...
		//
		cmd := []string{
			gpuInfo.providerWrapperPath,
			"printenv",
			"NVIDIA_DRIVER_ROOT",
		}

		rootPath, err = shared.RunCommand(context.TODO(), cmd[0], cmd[1:]...)
		if err != nil {
			return nil, fmt.Errorf("Failed determining NVIDIA driver root path: %w", err)
		}

		rootPath = strings.TrimSuffix(rootPath, "\n")
		configSearchPaths = []string{rootPath + "/usr/share", gpuInfo.configSharePath}

		// Let's ensure that pc-kernel snap is connected to the mesa snap.
		if !shared.PathExists(rootPath + "/usr/bin/nvidia-smi") {
			return nil, fmt.Errorf("Failed finding nvidia-smi tool in %q. Please ensure that pc-kernel snap is connected to %s.", rootPath, gpuInfo.snapName)
		}
	} else if shared.InSnap() {
		rootPath = "/var/lib/snapd/hostfs"
		devRootPath = rootPath
	}

	cdilib, err := nvcdi.New(
		nvcdi.WithDeviceNamers(indexDeviceNamer, uuidDeviceNamer),
		nvcdi.WithLogger(NewCDILogger(l)),
		nvcdi.WithDriverRoot(rootPath),
		nvcdi.WithDevRoot(devRootPath),
		nvcdi.WithNVIDIACDIHookPath(nvidiaCTKPath),
		nvcdi.WithMode(mode),
		nvcdi.WithCSVFiles(defaultNvidiaTegraCSVFiles(rootPath)),
		nvcdi.WithConfigSearchPaths(configSearchPaths),
		nvcdi.WithMergedDeviceOptions(transform.WithName("all")),
	)
	if err != nil {
		return nil, fmt.Errorf("Failed creating CDI library: %w", err)
	}

	specIface, err := cdilib.GetSpec()
	if err != nil {
		return nil, fmt.Errorf("Failed getting CDI spec interface: %w", err)
	}

	spec := specIface.Raw()
	if spec == nil {
		return nil, errors.New("CDI spec is nil")
	}

	// The spec definition can be quite large so we log it to a file.
	specPath := filepath.Join(inst.LogPath(), fmt.Sprintf("nvidia_cdi_spec.%s.log", strings.ReplaceAll(cdiID.String(), "/", "_")))
	specFile, err := os.Create(specPath)
	if err != nil {
		l.Warn("Failed creating a log file to hold a CDI spec", logger.Ctx{"specPath": specPath, "error": err})
		return spec, nil
	}

	defer specFile.Close()

	_, err = specFile.WriteString(logger.Pretty(spec))
	if err != nil {
		return nil, fmt.Errorf("Failed writing spec to %q: %v", specPath, err)
	}

	l.Debug("CDI spec has been successfully generated", logger.Ctx{"specPath": specPath})
	return spec, nil
}

func generateAMDSpec(isCore bool, cdiID ID, inst instance.Instance) (*specs.Spec, error) {
	l := logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "cdiID": cdiID.String()})

	amdCTKBinary := "amd-ctk"
	amdCTKPath, err := exec.LookPath(amdCTKBinary)
	if err != nil {
		return nil, fmt.Errorf("Failed finding the %q binary: %w", amdCTKBinary, err)
	}

	// No stdout support, no custom file name support from amd-ctk. The spec
	// must be named amd.json.
	specFile := filepath.Join(inst.LogPath(), "amd.json")

	cmd := []string{
		amdCTKPath,
		"cdi",
		"generate",
		"--output",
		specFile,
	}

	_, err = shared.RunCommand(context.TODO(), cmd[0], cmd[1:]...)
	if err != nil {
		return nil, fmt.Errorf("Failed generating AMD CDI spec: %w", err)
	}

	l.Debug("CDI spec has been successfully generated", logger.Ctx{"specPath": specFile})

	specRaw, err := os.ReadFile(specFile)
	if err != nil {
		return nil, fmt.Errorf("Failed reading AMD CDI spec: %w", err)
	}

	var spec specs.Spec
	err = yaml.Unmarshal(specRaw, &spec)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshaling AMD CDI spec: %w", err)
	}

	return &spec, nil
}

func testCDISpecDirs() []string {
	rawSpecDirs := os.Getenv(cdiTestSpecDirsEnv)
	if rawSpecDirs == "" {
		return nil
	}

	parts := filepath.SplitList(rawSpecDirs)
	specDirs := make([]string, 0, len(parts))
	for _, dir := range parts {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}

		specDirs = append(specDirs, shared.HostPathFollow(dir))
	}

	return specDirs
}

// findSpecInCDICache looks up a CDI spec containing the requested device in specDirs.
func findSpecInCDICache(cdiID ID, specDirs ...string) (*specs.Spec, error) {
	if len(specDirs) == 0 {
		return nil, nil
	}

	options := []cdicache.Option{
		cdicache.WithAutoRefresh(false),
		cdicache.WithSpecDirs(specDirs...),
	}

	cache, err := cdicache.NewCache(options...)
	if err != nil {
		return nil, fmt.Errorf("Failed creating CDI cache: %w", err)
	}

	device := cache.GetDevice(cdiID.String())
	if device == nil {
		cacheErrors := cache.GetErrors()
		if len(cacheErrors) > 0 {
			errs := make([]error, 0, len(cacheErrors))
			for _, specPath := range slices.Sorted(maps.Keys(cacheErrors)) {
				errs = append(errs, fmt.Errorf("%s: %w", specPath, errors.Join(cacheErrors[specPath]...)))
			}

			return nil, fmt.Errorf("Failed loading CDI specs from cache: %w", errors.Join(errs...))
		}

		return nil, nil
	}

	return device.GetSpec().Spec, nil
}

// generateSpec generates a CDI spec for the given CDI ID.
var generateSpec = func(isCore bool, cdiID ID, inst instance.Instance) (*specs.Spec, error) {
	specDirs := testCDISpecDirs()
	if len(specDirs) > 0 {
		spec, err := findSpecInCDICache(cdiID, specDirs...)
		if err != nil {
			return nil, err
		}

		if spec != nil {
			return spec, nil
		}
	}

	switch cdiID.Vendor {
	case NVIDIA:
		return generateNvidiaSpec(isCore, cdiID, inst)
	case AMD:
		return generateAMDSpec(isCore, cdiID, inst)
	default:
		return nil, fmt.Errorf("Unsupported CDI vendor (%q) for the spec generation", cdiID.Vendor)
	}
}
