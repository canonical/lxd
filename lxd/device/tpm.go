package device

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/canonical/lxd/lxd/apparmor"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/subprocess"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/validate"
)

type tpm struct {
	deviceCommon
}

// CanMigrate returns whether the device can be migrated to any other cluster member.
func (d *tpm) CanMigrate() bool {
	return true
}

// validateConfig checks the supplied config for correctness.
func (d *tpm) validateConfig(instConf instance.ConfigReader) error {
	instType := instConf.Type()
	if !instanceSupported(instType, instancetype.Container, instancetype.VM) {
		return ErrUnsupportedDevType
	}

	rules := map[string]func(string) error{}

	// lxdmeta:generate(entities=device-tpm; group=device-conf; key=path)
	// For example: `/dev/tpm0`
	// ---
	//  type: string
	//  required: for containers
	//  shortdesc: Path inside the container

	// lxdmeta:generate(entities=device-tpm; group=device-conf; key=pathrm)
	// For example: `/dev/tpmrm0`
	// ---
	//  type: string
	//  required: for containers
	//  shortdesc: Resource manager path inside the container
	if instType == instancetype.Container {
		rules["path"] = validate.Required(validate.IsNotEmpty, validate.IsInstanceDevicePath, unixValidDestPath)
		rules["pathrm"] = validate.Required(validate.IsNotEmpty, validate.IsInstanceDevicePath, unixValidDestPath)
	} else {
		rules["path"] = validate.IsAny
		rules["pathrm"] = validate.IsAny
	}

	err := d.config.Validate(rules)
	if err != nil {
		return fmt.Errorf("Failed validating config: %w", err)
	}

	return nil
}

// validateEnvironment checks if the TPM emulator is available.
func (d *tpm) validateEnvironment() error {
	// Validate the required binary.
	_, err := exec.LookPath("swtpm")
	if err != nil {
		return fmt.Errorf("Required tool %q is missing", "swtpm")
	}

	if d.inst.Type() == instancetype.Container {
		// Load module tpm_vtpm_proxy which creates the /dev/vtpmx device, required
		// by the TPM emulator.
		module := "tpm_vtpm_proxy"

		err := util.LoadModule(module)
		if err != nil {
			return fmt.Errorf("Failed loading kernel module %q: %w", module, err)
		}
	}

	return nil
}

// Start is run when the device is added to the instance.
func (d *tpm) Start() (*deviceConfig.RunConfig, error) {
	err := d.validateEnvironment()
	if err != nil {
		return nil, fmt.Errorf("Failed validating environment: %w", err)
	}

	tpmDevName := "tpm." + filesystem.PathNameEncode(d.name)
	tpmDevPath := filepath.Join(d.inst.Path(), tpmDevName)

	// Create the device directory through the confined instance root as swtpm writes its state into it.
	// This fails if the entry exists but is not a directory or is a symlink.
	instanceRoot, err := d.inst.OpenRoot()
	if err != nil {
		return nil, fmt.Errorf("Failed opening instance path: %w", err)
	}

	defer func() { _ = instanceRoot.Close() }()

	tpmDevRoot, err := filesystem.OpenOrCreateDirInRoot(instanceRoot, tpmDevName, 0700)
	if err != nil {
		return nil, fmt.Errorf("Failed creating device path %q: %w", tpmDevPath, err)
	}

	_ = tpmDevRoot.Close()

	if d.inst.Type() == instancetype.VM {
		return d.startVM()
	}

	return d.startContainer()
}

func (d *tpm) startContainer() (*deviceConfig.RunConfig, error) {
	revert := revert.New()
	defer revert.Fail()

	escapedDeviceName := filesystem.PathNameEncode(d.name)
	tpmDevPath := filepath.Join(d.inst.Path(), "tpm."+escapedDeviceName)
	logFileName := fmt.Sprintf("tpm.%s.log", escapedDeviceName)

	logPath := filepath.Join(d.inst.LogPath(), logFileName)

	profile, err := apparmor.SwtpmLoad(d.state.OS, d.inst, d, tpmDevPath, logPath)
	if err != nil {
		return nil, fmt.Errorf("Failed loading AppArmor profile for swtpm: %w", err)
	}

	revert.Add(func() { _ = apparmor.SwtpmUnload(d.state.OS, d.inst, d) })

	logs, err := d.inst.OpenLogs()
	if err != nil {
		return nil, err
	}

	defer func() { _ = logs.Close() }()

	proc, err := subprocess.NewProcessInRoot("swtpm", []string{"chardev", "--tpm2", "--tpmstate", "dir=" + tpmDevPath, "--vtpm-proxy"}, logs, logFileName, "")
	if err != nil {
		return nil, fmt.Errorf("Failed creating new process: %w", err)
	}

	proc.SetApparmor(profile)

	err = proc.Start(context.Background())
	if err != nil {
		return nil, fmt.Errorf("Failed starting process %q: %w", "swtpm", err)
	}

	// Stop the TPM emulator if anything goes wrong.
	revert.Add(func() { _ = proc.Stop() })

	err = d.saveProcess(proc, tpmPIDFileName(d.name))
	if err != nil {
		return nil, fmt.Errorf("Failed saving swtpm state for device %q: %w", d.name, err)
	}

	// We need to capture the output of the TPM emulator since it contains the device path. To do
	// that, we wait until something has been written to the log file (stdout redirect), and then
	// read it.
	for range 20 {
		fi, err := logs.Stat(logFileName)
		if err != nil {
			return nil, fmt.Errorf("Failed statting %q: %w", logFileName, err)
		}

		if fi.Size() > 0 {
			break
		}

		time.Sleep(500 * time.Millisecond)
	}

	line, err := logs.ReadFile(logFileName)
	if err != nil {
		return nil, fmt.Errorf("Failed reading %q: %w", logFileName, err)
	}

	// The output will be something like:
	//   New TPM device: /dev/tpm1 (major/minor = 253/1)
	// The device numbers come from sysfs as the resource manager has its own major.
	_, devInfo, found := strings.Cut(string(line), "/dev/tpm")
	if !found {
		return nil, errors.New("Failed getting TPM device information")
	}

	var index int
	var major, minor uint32

	_, err = fmt.Sscanf(devInfo, "%d (major/minor = %d/%d)", &index, &major, &minor)
	if err != nil {
		return nil, fmt.Errorf("Failed retrieving TPM device index and major/minor number: %w", err)
	}

	sysMajor, sysMinor, err := tpmSysfsDevNum(fmt.Sprintf("/sys/class/tpm/tpm%d/dev", index))
	if err != nil {
		return nil, err
	}

	// Make sure sysfs describes the device swtpm reported.
	if sysMajor != major || sysMinor != minor {
		return nil, fmt.Errorf("TPM device %d does not match the reported device numbers", index)
	}

	majorRM, minorRM, err := tpmSysfsDevNum(fmt.Sprintf("/sys/class/tpmrm/tpmrm%d/dev", index))
	if err != nil {
		return nil, err
	}

	runConf := deviceConfig.RunConfig{}

	err = unixDeviceSetupCharNum(d.state, d.inst.DevicesPath(), "unix", d.name, d.config, major, minor, d.config["path"], false, &runConf)
	if err != nil {
		return nil, fmt.Errorf("Failed setting up unix device: %w", err)
	}

	err = unixDeviceSetupCharNum(d.state, d.inst.DevicesPath(), "unix", d.name, d.config, majorRM, minorRM, d.config["pathrm"], false, &runConf)
	if err != nil {
		return nil, fmt.Errorf("Failed setting up unix device: %w", err)
	}

	revert.Success()

	return &runConf, nil
}

// tpmSysfsDevNum returns the device numbers from a sysfs dev file.
func tpmSysfsDevNum(path string) (major uint32, minor uint32, err error) {
	var content []byte

	// The kernel creates the file shortly after swtpm reports the device.
	for range 20 {
		content, err = os.ReadFile(path)
		if !errors.Is(err, os.ErrNotExist) {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if err != nil {
		return 0, 0, fmt.Errorf("Failed reading %q: %w", path, err)
	}

	_, err = fmt.Sscanf(strings.TrimSpace(string(content)), "%d:%d", &major, &minor)
	if err != nil {
		return 0, 0, fmt.Errorf("Failed parsing %q: %w", path, err)
	}

	return major, minor, nil
}

func (d *tpm) startVM() (*deviceConfig.RunConfig, error) {
	revert := revert.New()
	defer revert.Fail()

	if d.inst.Type() == instancetype.VM && shared.IsTrue(d.inst.ExpandedConfig()["migration.stateful"]) {
		return nil, errors.New("TPM devices cannot be used when migration.stateful is enabled")
	}

	escapedDeviceName := filesystem.PathNameEncode(d.name)
	tpmDevPath := filepath.Join(d.inst.Path(), "tpm."+escapedDeviceName)
	socketPath := filepath.Join(tpmDevPath, fmt.Sprintf("swtpm-%s.sock", escapedDeviceName))
	runConf := deviceConfig.RunConfig{
		TPMDevice: []deviceConfig.RunConfigItem{
			{Key: "devName", Value: d.name},
			{Key: "path", Value: socketPath},
		},
	}

	// Remove old socket if needed.
	_ = os.Remove(socketPath)

	// Trickery to handle paths > 108 chars.
	socketFileDir, err := os.Open(filepath.Dir(socketPath))
	if err != nil {
		return nil, err
	}

	defer func() { _ = socketFileDir.Close() }()

	socketFile := fmt.Sprintf("/proc/self/fd/%d/%s", socketFileDir.Fd(), filepath.Base(socketPath))

	listener, err := net.Listen("unix", socketFile)
	if err != nil {
		return nil, fmt.Errorf("Failed creating unix listener for swtpm: %w", err)
	}

	revert.Add(func() {
		_ = listener.Close()
		_ = os.Remove(socketPath)
	})

	unixListener, ok := listener.(*net.UnixListener)
	if !ok {
		return nil, errors.New("Failed getting UnixListener for swtpm")
	}

	revert.Add(func() {
		_ = unixListener.Close()
	})

	// Request the unix listener is closed after QEMU has connected on startup.
	runConf.PostHooks = append(runConf.PostHooks, unixListener.Close)

	unixFile, err := unixListener.File()
	if err != nil {
		return nil, fmt.Errorf("Failed getting unix listener file for swtpm: %w", err)
	}

	defer func() { _ = unixFile.Close() }()

	profile, err := apparmor.SwtpmLoad(d.state.OS, d.inst, d, tpmDevPath, "")
	if err != nil {
		return nil, fmt.Errorf("Failed loading AppArmor profile for swtpm: %w", err)
	}

	revert.Add(func() { _ = apparmor.SwtpmUnload(d.state.OS, d.inst, d) })

	proc, err := subprocess.NewProcess("swtpm", []string{"socket", "--tpm2", "--tpmstate", "dir=" + tpmDevPath, "--ctrl", "type=unixio,fd=3"}, "", "")
	if err != nil {
		return nil, err
	}

	proc.SetApparmor(profile)

	// Start the TPM emulator.
	fdFiles := []*os.File{
		unixFile,
	}

	err = proc.StartWithFiles(context.Background(), fdFiles)
	if err != nil {
		return nil, fmt.Errorf("Failed starting swtpm for device %q: %w", d.name, err)
	}

	revert.Add(func() { _ = proc.Stop() })

	err = d.saveProcess(proc, tpmPIDFileName(d.name))
	if err != nil {
		return nil, fmt.Errorf("Failed saving swtpm state for device %q: %w", d.name, err)
	}

	runConf.Revert = revert.Clone().Fail
	revert.Success()

	return &runConf, nil
}

// legacyTPMPIDFileName returns the swtpm PID file name used before the name was prefixed.
func legacyTPMPIDFileName(deviceName string) string {
	return filesystem.PathNameEncode(deviceName) + ".pid"
}

// MigrateLegacyTPMPIDFile renames a TPM device's unprefixed swtpm PID file to the prefixed name.
// An upgrade patch uses it so that Stop can find an swtpm started before the name was prefixed.
// It acts only when the legacy file exists, is a regular file owned by root and is not a mount point,
// so a disk mounted at the legacy name is never renamed, which would reintroduce the name collision.
func MigrateLegacyTPMPIDFile(devicesPath string, deviceName string) error {
	legacyPath := filepath.Join(devicesPath, legacyTPMPIDFileName(deviceName))
	currentPath := filepath.Join(devicesPath, tpmPIDFileName(deviceName))

	info, err := os.Lstat(legacyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	// A symlink, directory or device node is not a swtpm PID file.
	if !info.Mode().IsRegular() {
		return nil
	}

	// The daemon already wrote the prefixed file, so leave the legacy one for device cleanup.
	if shared.PathExists(currentPath) {
		return nil
	}

	// A disk mounted at the legacy name is a mount point, so skip it.
	if filesystem.IsMountPoint(legacyPath) {
		return nil
	}

	// The daemon writes the PID file as root, so a file owned by another user is not ours.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return nil
	}

	return os.Rename(legacyPath, currentPath)
}

// tpmPIDFileName returns the name of the swtpm PID file in the instance's devices directory.
// A device name cannot start with a dot, so the leading dot keeps the name apart from any file or mount
// that is named after a device, such as a disk mount or a PID file written before the name was prefixed.
func tpmPIDFileName(deviceName string) string {
	return ".swtpm-" + filesystem.PathNameEncode(deviceName) + ".pid"
}

// saveProcess saves the swtpm process details to the named file in the instance's devices directory.
func (d *tpm) saveProcess(proc *subprocess.Process, pidFileName string) error {
	devices, err := d.inst.OpenDevices()
	if err != nil {
		return err
	}

	defer func() { _ = devices.Close() }()

	return proc.SaveInRoot(devices, pidFileName)
}

// Stop terminates the TPM emulator.
func (d *tpm) Stop() (*deviceConfig.RunConfig, error) {
	pidFileName := tpmPIDFileName(d.name)
	runConf := deviceConfig.RunConfig{}

	devices, err := d.inst.OpenDevices()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if devices != nil {
		defer func() { _ = devices.Close() }()

		_, err = devices.Stat(pidFileName)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("Failed checking process file %q: %w", pidFileName, err)
		}

		if err == nil {
			defer func() { _ = devices.Remove(pidFileName) }()

			proc, err := subprocess.ImportProcessFromRoot(devices, pidFileName)
			if err != nil {
				return nil, fmt.Errorf("Failed importing process %q: %w", pidFileName, err)
			}

			// The TPM emulator will usually exit automatically when the tpm device is no longer in use,
			// i.e. the instance is stopped. Therefore, we only fail if the running process couldn't
			// be stopped.
			err = proc.Stop()
			if err != nil && err != subprocess.ErrNotRunning {
				return nil, fmt.Errorf("Failed stopping imported process %q: %w", pidFileName, err)
			}
		}
	}

	err = apparmor.SwtpmUnload(d.state.OS, d.inst, d)
	if err != nil {
		return nil, fmt.Errorf("Failed unloading AppArmor profile for swtpm: %w", err)
	}

	if d.inst.Type() == instancetype.Container {
		err := unixDeviceRemove(d.inst.DevicesPath(), "unix", d.name, "", &runConf)
		if err != nil {
			return nil, fmt.Errorf("Failed removing unix device: %w", err)
		}

		runConf.PostHooks = append(runConf.PostHooks, func() error {
			err := unixDeviceDeleteFiles(d.state, d.inst.DevicesPath(), "unix", d.name, "")
			if err != nil {
				return fmt.Errorf("Failed deleting files for device %q: %w", d.name, err)
			}

			return nil
		})
	}

	return &runConf, nil
}

// Remove removes the TPM state file.
func (d *tpm) Remove() error {
	err := apparmor.SwtpmDelete(d.state.OS, d.inst, d)
	if err != nil {
		return fmt.Errorf("Failed deleting AppArmor profile for swtpm: %w", err)
	}

	escapedDeviceName := filesystem.PathNameEncode(d.name)

	root, err := d.inst.OpenRoot()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	defer func() { _ = root.Close() }()

	return root.RemoveAll("tpm." + escapedDeviceName)
}
