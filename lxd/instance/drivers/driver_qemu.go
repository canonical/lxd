package drivers

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/flosch/pongo2"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/kballard/go-shellquote"
	"github.com/mdlayher/vsock"
	"github.com/pkg/sftp"
	"go.yaml.in/yaml/v2"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/client"
	agentAPI "github.com/canonical/lxd/lxd-agent/api"
	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/lxd/cgroup"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/warningtype"
	"github.com/canonical/lxd/lxd/device"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/device/filters"
	"github.com/canonical/lxd/lxd/device/nictype"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/drivers/edk2"
	"github.com/canonical/lxd/lxd/instance/drivers/qmp"
	"github.com/canonical/lxd/lxd/instance/drivers/uefi"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/lxd/instancewriter"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/linux"
	"github.com/canonical/lxd/lxd/metrics"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/resources"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	storageDrivers "github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/subprocess"
	"github.com/canonical/lxd/lxd/util"
	lxdvsock "github.com/canonical/lxd/lxd/vsock"
	"github.com/canonical/lxd/lxd/warnings"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/units"
	"github.com/canonical/lxd/shared/validate"
	"github.com/canonical/lxd/shared/version"
)

// QEMUDefaultCPUCores defines the default number of cores a VM will get if no limit specified.
const QEMUDefaultCPUCores = 1

// QEMUDefaultMemSize is the default memory size for VMs if no limit specified.
const QEMUDefaultMemSize = "1GiB"

// QEMUDefaultMaxBusPorts is the default number of PCI ports available for VMs.
const QEMUDefaultMaxBusPorts uint8 = 8

// qemuSerialChardevName is used to communicate state via qmp between Qemu and LXD.
const qemuSerialChardevName = "qemu_serial-chardev"

// qemuPCIDeviceIDStart is the first PCI slot used for user configurable devices.
const qemuPCIDeviceIDStart uint8 = 4

// qemuDeviceIDPrefix used as part of the name given QEMU devices generated from user added devices.
const qemuDeviceIDPrefix = "dev-lxd_"

// qemuDeviceNameMaxLength used to indicate the maximum length of a qemu device ID.
const qemuDeviceIDMaxLength = 63

// qemuDeviceNamePrefix used as part of the name given QEMU blockdevs, netdevs and device tags generated from user added devices.
const qemuDeviceNamePrefix = "lxd_"

// qemuDeviceNameMaxLength used to indicate the maximum length of a qemu block node name and device tags.
const qemuDeviceNameMaxLength = 31

// qemuMigrationNBDExportName is the name of the disk device export by the migration NBD server.
const qemuMigrationNBDExportName = "lxd_root"

// qemuAgentCertMaxSize is the maximum size of an agent certificate or key file.
const qemuAgentCertMaxSize = 64 * 1024

// guestShutdownTargets maps an instance to the target of a guest initiated shutdown whose QEMU
// process LXD ends after persisting the bitmaps.
// The quit raises a second shutdown event, which finishes the stop with that target.
var guestShutdownTargets sync.Map

// qemuSparseUSBPorts is the amount of sparse USB ports for VMs.
// 4 are reserved, and the other 4 can be used for any USB device.
const qemuSparseUSBPorts = 8

// qemuBusModePersistent is the volatile.bus.mode for persistent bus allocation mode.
const qemuBusModePersistent = "persistent"

// agentConnectTimeout is the amount of time to wait when connecting to the QEMU agent before timing out.
const agentConnectTimeout = 3 * time.Second

var errQemuAgentOffline = errors.New("LXD VM agent is not currently running")

type monitorHook func(m *qmp.Monitor) error

// qemuLoad creates a Qemu instance from the supplied InstanceArgs.
func qemuLoad(s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error) {
	// Create the instance struct.
	d := qemuInstantiate(s, args, nil, p)

	// Expand config and devices.
	err := d.expandConfig()
	if err != nil {
		return nil, err
	}

	return d, nil
}

// qemuInstantiate creates a Qemu struct without expanding config. The expandedDevices argument is
// used during device config validation when the devices have already been expanded and we do not
// have access to the profiles used to do it. This can be safely passed as nil if not required.
func qemuInstantiate(s *state.State, args db.InstanceArgs, expandedDevices deviceConfig.Devices, p api.Project) *qemu {
	d := &qemu{
		state: s,

		architecture: args.Architecture,
		creationDate: args.CreationDate,
		dbType:       args.Type,
		description:  args.Description,
		ephemeral:    args.Ephemeral,
		expiryDate:   args.ExpiryDate,
		id:           args.ID,
		lastUsedDate: args.LastUsedDate,
		localConfig:  args.Config,
		localDevices: args.Devices,
		logger:       logger.AddContext(logger.Ctx{"instanceType": args.Type, "instance": args.Name, "project": args.Project}),
		name:         args.Name,
		node:         args.Node,
		profiles:     args.Profiles,
		project:      p,
		isSnapshot:   args.Snapshot,
		stateful:     args.Stateful,
	}

	// Get the architecture name.
	archName, err := osarch.ArchitectureName(d.architecture)
	if err == nil {
		d.architectureName = archName
	}

	// Cleanup the zero values.
	if d.expiryDate.IsZero() {
		d.expiryDate = time.Time{}
	}

	if d.creationDate.IsZero() {
		d.creationDate = time.Time{}
	}

	if d.lastUsedDate.IsZero() {
		d.lastUsedDate = time.Time{}
	}

	// This is passed during expanded config validation.
	if expandedDevices != nil {
		d.expandedDevices = expandedDevices
	}

	return d
}

// qemuCreate creates a new storage volume record and returns an initialised Instance.
// Returns a revert fail function that can be used to undo this function if a subsequent step fails.
func qemuCreate(ctx context.Context, s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, revert.Hook, error) {
	revert := revert.New()
	defer revert.Fail()

	// Create the instance struct.
	d := &qemu{
		state: s,

		architecture: args.Architecture,
		creationDate: args.CreationDate,
		dbType:       args.Type,
		description:  args.Description,
		ephemeral:    args.Ephemeral,
		expiryDate:   args.ExpiryDate,
		id:           args.ID,
		lastUsedDate: args.LastUsedDate,
		localConfig:  args.Config,
		localDevices: args.Devices,
		logger:       logger.AddContext(logger.Ctx{"instanceType": args.Type, "instance": args.Name, "project": args.Project}),
		name:         args.Name,
		node:         args.Node,
		profiles:     args.Profiles,
		project:      p,
		isSnapshot:   args.Snapshot,
		stateful:     args.Stateful,
	}

	// Get the architecture name.
	archName, err := osarch.ArchitectureName(d.architecture)
	if err == nil {
		d.architectureName = archName
	}

	// Cleanup the zero values.
	if d.expiryDate.IsZero() {
		d.expiryDate = time.Time{}
	}

	if d.creationDate.IsZero() {
		d.creationDate = time.Time{}
	}

	if d.lastUsedDate.IsZero() {
		d.lastUsedDate = time.Time{}
	}

	if args.Snapshot {
		d.logger.Info("Creating instance snapshot", logger.Ctx{"ephemeral": d.ephemeral})
	} else {
		d.logger.Info("Creating instance", logger.Ctx{"ephemeral": d.ephemeral})
	}

	// Load the config.
	err = d.init()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed expanding config: %w", err)
	}

	// When not a snapshot, perform full validation.
	if !args.Snapshot {
		// Validate expanded config (allows mixed instance types for profiles).
		err = instance.ValidConfig(s.OS, d.expandedConfig, true, instancetype.Any)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid config: %w", err)
		}

		err = instance.ValidDevices(s, d.project, d.Type(), d.Name(), d.localDevices, d.expandedDevices)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid devices: %w", err)
		}
	}

	// Retrieve the instance's storage pool.
	_, rootDiskDevice, err := d.getRootDiskDevice()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed getting root disk: %w", err)
	}

	if rootDiskDevice["pool"] == "" {
		return nil, nil, errors.New("The instance's root device is missing the pool property")
	}

	// Initialize the storage pool.
	d.storagePool, err = storagePools.LoadByName(d.state, rootDiskDevice["pool"])
	if err != nil {
		return nil, nil, fmt.Errorf("Failed loading storage pool: %w", err)
	}

	volType, err := storagePools.InstanceTypeToVolumeType(d.Type())
	if err != nil {
		return nil, nil, err
	}

	storagePoolSupported := slices.Contains(d.storagePool.Driver().Info().VolumeTypes, volType)

	if !storagePoolSupported {
		return nil, nil, errors.New("Storage pool does not support instance type")
	}

	if !d.IsSnapshot() {
		// Add devices to instance.
		cleanup, err := d.devicesAdd(d, false)
		if err != nil {
			return nil, nil, err
		}

		revert.Add(cleanup)
	}

	if d.isSnapshot {
		d.logger.Info("Created instance snapshot", logger.Ctx{"ephemeral": d.ephemeral})
	} else {
		d.logger.Info("Created instance", logger.Ctx{"ephemeral": d.ephemeral})
	}

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotCreated.Event(ctx, d, nil))
	} else {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceCreated.Event(ctx, d, map[string]any{
			"type":         api.InstanceTypeVM,
			"storage-pool": d.storagePool.Name(),
			"location":     d.Location(),
		}))
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return d, cleanup, err
}

// qemu is the QEMU virtual machine driver.
type qemu struct {
	common

	// Path to firmware, set at start time.
	firmwarePath string

	// Cached handles.
	// Do not use these variables directly, instead use their associated get functions so they
	// will be initialised on demand.
	architectureName string

	// Stateful migration streams.
	migrationReceiveStateful map[string]io.ReadWriteCloser
}

// getAgentClient returns the current agent client handle.
// Callers should check that the instance is running (and therefore mounted) before caling this function,
// otherwise the qmp.Connect call will fail to use the monitor socket file.
func (d *qemu) getAgentClient() (*http.Client, error) {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return nil, err
	}

	if !monitor.AgentStarted() {
		return nil, errQemuAgentOffline
	}

	// The connection uses mutual authentication, so use the LXD server's key & cert for client.
	// Read the certificates rather than generating them: the instance is already
	// running, so they exist, and generating here would write into a possibly
	// unmounted instance directory (see readAgentCert).
	agentCert, clientCert, clientKey, err := d.readAgentCert()
	if err != nil {
		return nil, err
	}

	// Existing vsock ID from volatile.
	vsockID, err := d.getVsockID()
	if err != nil {
		return nil, err
	}

	agent, err := lxdvsock.HTTPClient(vsockID, shared.HTTPSDefaultPort, clientCert, clientKey, agentCert)
	if err != nil {
		return nil, err
	}

	return agent, nil
}

func (d *qemu) getMonitorEventHandler() func(event string, data map[string]any) {
	// Create local variables from instance properties we need so as not to keep references to instance around
	// after we have returned the callback function.
	instProject := d.Project()
	instanceName := d.Name()
	state := d.state

	return func(event string, data map[string]any) {
		if !slices.Contains([]string{qmp.EventVMShutdown, qmp.EventAgentStarted}, event) {
			return // Do not bother loading the instance from DB if we are not going to handle the event.
		}

		var err error
		var d *qemu // Redefine d as local variable inside callback to avoid keeping references around.

		inst := instanceRefGet(instProject.Name, instanceName)
		if inst == nil {
			inst, err = instance.LoadByProjectAndName(state, instProject.Name, instanceName)
			if err != nil {
				l := logger.AddContext(logger.Ctx{"project": instProject.Name, "instance": instanceName})
				// If DB not available, try loading from backup file.
				l.Warn("Failed loading instance from database to handle monitor event, trying backup file", logger.Ctx{"err": err})

				instancePath := filepath.Join(shared.VarPath("virtual-machines"), project.Instance(instProject.Name, instanceName))
				inst, err = instance.LoadFromBackup(state, instProject.Name, instancePath)
				if err != nil {
					l.Error("Failed loading instance to handle monitor event", logger.Ctx{"err": err})
					return
				}
			}
		}

		d, ok := inst.(*qemu)
		if !ok || d == nil {
			logger.Error("Failed casting instance to *qemu")
			return
		}

		switch event {
		case qmp.EventAgentStarted:
			d.logger.Debug("Instance agent started")
			err := d.advertiseVsockAddress()
			if err != nil {
				d.logger.Warn("Failed advertising vsock address to instance agent", logger.Ctx{"err": err})
				return
			}

		case qmp.EventVMShutdown:
			target := "stop"
			entry, ok := data["reason"]
			if ok && entry == "guest-reset" {
				target = "reboot"
			}

			if entry == qmp.EventVMShutdownReasonDisconnect {
				d.logger.Warn("Instance stopped", logger.Ctx{"target": target, "reason": data["reason"]})
			} else {
				d.logger.Debug("Instance stopped", logger.Ctx{"target": target, "reason": data["reason"]})
			}

			// Once a metadata disk node was added, QEMU pauses on a guest shutdown or reset instead of exiting.
			// LXD then sets up the stop operation, waiting for an ongoing operation it cannot inherit,
			// persists the bitmaps and asks QEMU to quit.
			// The quit raises a second event, which runs the stop hook with the target of the first.
			// A process without a metadata disk node exits on its own, and the stop hook runs at once.
			key := project.Instance(instProject.Name, instanceName)
			guest, _ := data["guest"].(bool)
			if guest {
				var monitor *qmp.Monitor
				var runState string
				monitor, err = qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
				if err == nil {
					runState, err = monitor.Status()
				}

				if err != nil {
					d.logger.Debug("VM process exited on its own after a guest shutdown", logger.Ctx{"err": err})
				}

				if err == nil && runState == "shutdown" {
					var op *operationlock.InstanceOperation
					op, err = d.onStopOperationSetup(target)
					if err == nil {
						guestShutdownTargets.Store(key, target)
						err = d.persistAndQuit(monitor)
						if err == nil {
							return
						}

						guestShutdownTargets.Delete(key)
					}

					d.logger.Warn("Failed ending the VM process after a guest shutdown, killing it", logger.Ctx{"err": err})
					err = d.forceStop()
					if err != nil {
						d.logger.Error("Failed killing the VM process after a guest shutdown", logger.Ctx{"err": err})
						op.Done(err)
						return
					}
				}
			} else {
				storedTarget, ok := guestShutdownTargets.LoadAndDelete(key)
				if ok {
					target, _ = storedTarget.(string)
				}
			}

			err = d.onStop(context.Background(), target)
			if err != nil {
				d.logger.Error("Failed cleanly stopping instance", logger.Ctx{"err": err})
				return
			}
		}
	}
}

// mount the instance's config volume if needed.
func (d *qemu) mount() (*storagePools.MountInfo, error) {
	var pool storagePools.Pool
	pool, err := d.getStoragePool()
	if err != nil {
		return nil, err
	}

	if d.IsSnapshot() {
		mountInfo, err := pool.MountInstanceSnapshot(d, nil)
		if err != nil {
			return nil, err
		}

		return mountInfo, nil
	}

	mountInfo, err := pool.MountInstance(d, nil)
	if err != nil {
		return nil, err
	}

	return mountInfo, nil
}

// unmount the instance's config volume if needed.
func (d *qemu) unmount() error {
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	err = pool.UnmountInstance(d, nil)
	if err != nil {
		return err
	}

	return nil
}

// readAgentCert reads the instance's existing agent certificates, without ever
// creating them.
//
// It is meant for callers that run while the instance is already up, where the
// certificates are expected to have been created at startup. Those callers must
// not fall back to generating a fresh set.
//
// These live on the instance's config volume, which for a running instance is of
// course mounted -- but not necessarily in the mount namespace of the daemon
// asking. After a snap refresh the daemon restarts into a new namespace, where
// the config volume is not mounted until RegisterDevices re-establishes it, and
// getAgentClient is driven by QMP events that can fire before that happens.
// Generating then writes a stray set into the *underlying* instance directory and
// breaks the agent connection, which still trusts the original certificates. The
// stray files get shadowed once the config volume is mounted over them, and
// resurface at deletion time as "Failed removing ... directory not empty".
func (d *qemu) readAgentCert() (agentCert string, clientCert string, clientKey string, err error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return "", "", "", err
	}

	defer func() { _ = instanceRoot.Close() }()

	for _, f := range []struct {
		out  *string
		name string
	}{
		{&agentCert, "agent.crt"},
		{&clientCert, "agent-client.crt"},
		{&clientKey, "agent-client.key"},
	} {
		contents, err := filesystem.ReadRegularFileInRoot(instanceRoot, f.name)
		if err != nil {
			return "", "", "", fmt.Errorf("Failed reading agent TLS material %q (the instance's config volume may not be mounted in this mount namespace): %w", f.name, err)
		}

		if len(contents) > qemuAgentCertMaxSize {
			return "", "", "", fmt.Errorf("Agent TLS material %q is larger than %d bytes", f.name, qemuAgentCertMaxSize)
		}

		*f.out = string(contents)
	}

	// The files can come with an image or a backup, and signing with a large RSA key costs a lot of CPU on
	// each agent connection. LXD only generates EC keys.
	err = validateAgentClientKey([]byte(clientKey))
	if err != nil {
		return "", "", "", err
	}

	return agentCert, clientCert, clientKey, nil
}

// validateAgentClientKey checks that the agent client key is an EC private key.
func validateAgentClientKey(key []byte) error {
	block, _ := pem.Decode(key)
	if block == nil || block.Type != "EC PRIVATE KEY" {
		return errors.New("Agent client key is not an EC private key")
	}

	_, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("Failed parsing agent client key: %w", err)
	}

	return nil
}

// findOrGenCertRoot generates the certificate and key files inside root unless both already exist.
func (d *qemu) findOrGenCertRoot(root *os.Root, certFile string, keyFile string, client bool) error {
	_, certErr := root.Stat(certFile)
	_, keyErr := root.Stat(keyFile)
	if certErr == nil && keyErr == nil {
		return nil
	}

	certBytes, keyBytes, err := shared.GenerateMemCert(client, shared.CertOptions{})
	if err != nil {
		return err
	}

	err = filesystem.WriteRegularFileInRoot(root, certFile, certBytes, 0644)
	if err != nil {
		return fmt.Errorf("Failed writing cert file: %w", err)
	}

	err = filesystem.WriteRegularFileInRoot(root, keyFile, keyBytes, 0600)
	if err != nil {
		return fmt.Errorf("Failed writing key file: %w", err)
	}

	return nil
}

// generateAgentCert creates the necessary server key and certificate if needed.
//
// This writes into the instance's directory, so it must only be called on paths
// where the instance's volume is known to be mounted (e.g. instance startup).
// Callers that merely need to read the certificates of a running instance must
// use readAgentCert instead.
func (d *qemu) generateAgentCert() (agentCert string, agentKey string, clientCert string, clientKey string, err error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return "", "", "", "", err
	}

	defer func() { _ = instanceRoot.Close() }()

	// Create server certificate.
	err = d.findOrGenCertRoot(instanceRoot, "agent.crt", "agent.key", false)
	if err != nil {
		return "", "", "", "", err
	}

	// Create client certificate.
	err = d.findOrGenCertRoot(instanceRoot, "agent-client.crt", "agent-client.key", true)
	if err != nil {
		return "", "", "", "", err
	}

	// Read back what was just created. Everything but the server key is shared
	// with the read-only path.
	agentCert, clientCert, clientKey, err = d.readAgentCert()
	if err != nil {
		return "", "", "", "", err
	}

	agentKeyBytes, err := filesystem.ReadRegularFileInRoot(instanceRoot, "agent.key")
	if err != nil {
		return "", "", "", "", err
	}

	return agentCert, string(agentKeyBytes), clientCert, clientKey, nil
}

// Freeze freezes the instance.
func (d *qemu) Freeze(ctx context.Context) error {
	// Connect to the monitor.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	// Send the stop command.
	err = monitor.Pause()
	if err != nil {
		return err
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstancePaused.Event(ctx, d, nil))
	return nil
}

// configDriveMountPath returns the path for the config drive bind mount.
func (d *qemu) configDriveMountPath() string {
	return filepath.Join(d.DevicesPath(), "config.mount")
}

// configDriveMountPathClear attempts to unmount the config drive bind mount and remove the directory.
func (d *qemu) configDriveMountPathClear() error {
	// Unmount the nested lxd-agent bind mount first, otherwise the parent mount is busy.
	agentMntPath := filepath.Join(d.configDriveMountPath(), "lxd-agent")
	if filesystem.IsMountPoint(agentMntPath) {
		err := storageDrivers.TryUnmount(agentMntPath, unix.MNT_DETACH)
		if err != nil {
			return fmt.Errorf("Failed unmounting lxd-agent bind mount %q: %w", agentMntPath, err)
		}
	}

	return device.DiskMountClear(d.configDriveMountPath())
}

// configVirtiofsdPaths returns the path for the socket and PID file to use with config drive virtiofsd process.
func (d *qemu) configVirtiofsdPaths() (sockPath string, pidPath string) {
	logPath := d.LogPath()
	sockPath = filepath.Join(logPath, "virtio-fs.config.sock")
	pidPath = filepath.Join(logPath, "virtiofsd.pid")

	return sockPath, pidPath
}

// pidWait waits for the QEMU process to exit. Does this in a way that doesn't require the LXD process to be a
// parent of the QEMU process (in order to allow for LXD to be restarted after the VM was started).
// Returns true if process stopped, false if timeout was exceeded.
func (d *qemu) pidWait(timeout time.Duration) bool {
	waitUntil := time.Now().Add(timeout)
	for {
		pid, _ := d.pid()
		if pid <= 0 {
			break
		}

		if time.Now().After(waitUntil) {
			return false
		}

		time.Sleep(time.Millisecond * 250)
	}

	return true
}

// onStop is run when the instance stops.
func (d *qemu) onStop(ctx context.Context, target string) error {
	d.logger.Debug("onStop hook started", logger.Ctx{"target": target})
	defer d.logger.Debug("onStop hook finished", logger.Ctx{"target": target})

	// Create/pick up operation.
	op, err := d.onStopOperationSetup(target)
	if err != nil {
		return err
	}

	// Unlock on return
	defer op.Done(nil)

	// Wait for QEMU process to end (to avoiding racing start when restarting).
	// Wait up to 5 minutes to allow for flushing any pending data to disk.
	d.logger.Debug("Waiting for VM process to finish")
	waitTimeout := time.Minute * 5
	processEnded := d.pidWait(waitTimeout)
	if processEnded {
		d.logger.Debug("VM process finished")
	} else {
		// Log a warning, but continue clean up as best we can.
		d.logger.Error("VM process failed stopping", logger.Ctx{"timeout": waitTimeout})
	}

	// Record power state.
	err = d.recordStoppedState()
	if err != nil {
		// Don't return an error here as we still want to cleanup the instance even if DB not available.
		d.logger.Error("Failed recording last power state", logger.Ctx{"err": err})
	}

	// Cleanup.
	d.cleanupDevices() // Must be called before unmount.
	_ = os.Remove(d.pidFilePath())
	_ = os.Remove(d.monitorPath())

	// Stop the storage for the instance.
	err = d.unmount()
	if err != nil && !errors.Is(err, storageDrivers.ErrInUse) {
		// If we are migrating an instance and receive status locked error (indicating the device or
		// resource is busy) during unmount while LXD_TEST_LIVE_MIGRATION_ON_THE_SAME_HOST is set,
		// we ignore the error.
		// The server is running on the same host in which case it is not possible to unmount
		// the source device because it is already used by the destination (migrated) instance.
		isLiveMigrationTest := shared.IsTrue(os.Getenv("LXD_TEST_LIVE_MIGRATION_ON_THE_SAME_HOST"))

		//nolint:revive // Ignore early-return for clarity.
		if isLiveMigrationTest && op.Action() == operationlock.ActionMigrate && api.StatusErrorCheck(err, http.StatusLocked) {
			d.logger.Warn("Failed unmounting source instance during migration", logger.Ctx{"err": err})
		} else {
			err = fmt.Errorf("Failed unmounting instance: %w", err)
			op.Done(err)
			return err
		}
	}

	// Unload the apparmor profile
	err = apparmor.InstanceUnload(d.state.OS, d)
	if err != nil {
		op.Done(err)
		return err
	}

	// Log and emit lifecycle if not user triggered.
	if op.GetInstanceInitiated() {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceShutdown.Event(ctx, d, nil))
	} else if op.Action() != operationlock.ActionMigrate {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStopped.Event(ctx, d, nil))
	}

	// Reboot the instance.
	if target == "reboot" {
		// Progress tracking here is not useful. We are in the on stop hook, which is called via lxc hook, so progress
		// reporting would not be returned to the original client.
		err = d.Start(ctx, false, nil)
		if err != nil {
			op.Done(err)
			return err
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestarted.Event(ctx, d, nil))
	} else if d.ephemeral {
		// Destroy ephemeral virtual machines.
		err = d.delete(ctx, true)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	return nil
}

// Shutdown shuts the instance down.
func (d *qemu) Shutdown(ctx context.Context, timeout time.Duration) error {
	d.logger.Debug("Shutdown started", logger.Ctx{"timeout": timeout})
	defer d.logger.Debug("Shutdown finished", logger.Ctx{"timeout": timeout})

	// Must be run prior to creating the operation lock.
	statusCode := d.statusCode()
	if !d.isRunningStatusCode(statusCode) {
		if statusCode == api.Error {
			return fmt.Errorf("The instance cannot be cleanly shutdown as in %s status", statusCode)
		}

		return ErrInstanceIsStopped
	}

	// Setup a new operation.
	// Allow inheriting of ongoing restart operation (we are called from restartCommon).
	// Allow reuse when creating a new stop operation. This allows the Stop() function to inherit operation.
	// Allow reuse of a reusable ongoing stop operation as Shutdown() may be called earlier, which allows reuse
	// of its operations. This allow for multiple Shutdown() attempts.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), operationlock.ActionStop, []operationlock.Action{operationlock.ActionRestart}, true, true)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusableSucceeded) {
			// An existing matching operation has now succeeded, return.
			return nil
		}

		return err
	}

	// If frozen, resume so the signal can be handled.
	if d.IsFrozen() {
		err := d.Unfreeze(ctx)
		if err != nil {
			return err
		}
	}

	// Connect to the monitor.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		op.Done(err)
		return err
	}

	// Indicate to the onStop hook that if the VM stops it was due to a clean shutdown because the VM responded
	// to the powerdown request.
	op.SetInstanceInitiated(true)

	// A guest that already powered off is paused by QEMU until LXD persists the bitmaps and ends the process.
	runState, err := monitor.Status()
	if err == nil && runState == "shutdown" {
		err = d.persistAndQuit(monitor)
		if err != nil {
			op.Done(err)
			return err
		}
	} else {
		// Send the system_powerdown command.
		err = monitor.Powerdown()
		if err != nil {
			if err == qmp.ErrMonitorDisconnect {
				op.Done(nil)
				return nil
			}

			op.Done(err)
			return err
		}

		// Wait 500ms for the first event to be received by the guest.
		time.Sleep(500 * time.Millisecond)

		// Send a second system_powerdown command (required to get Windows to shutdown).
		err = monitor.Powerdown()
		if err != nil {
			if err == qmp.ErrMonitorDisconnect {
				op.Done(nil)
				return nil
			}

			op.Done(err)
			return err
		}

		d.logger.Debug("Shutdown request sent to instance")
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Wait for operation lock to be Done or context to timeout. The operation lock is normally completed by
	// onStop which picks up the same lock and then marks it as Done after the instance stops and the devices
	// have been cleaned up. However if the operation has failed for another reason we collect the error here.
	err = op.Wait(ctx)
	status := d.statusCode()
	if status != api.Stopped {
		errPrefix := fmt.Errorf("Failed shutting down instance, status is %q", status)

		if err != nil {
			return fmt.Errorf("%s: %w", errPrefix.Error(), err)
		}

		return errPrefix
	}

	// Now handle errors from shutdown sequence and return to caller if wasn't completed cleanly.
	if err != nil {
		return err
	}

	return nil
}

// Restart restart the instance.
func (d *qemu) Restart(ctx context.Context, timeout time.Duration, progressReporter ioprogress.ProgressReporter) error {
	return d.restartCommon(ctx, d, timeout, progressReporter)
}

// Rebuild rebuilds the instance using the supplied image fingerprint as source.
func (d *qemu) Rebuild(ctx context.Context, img *api.Image, op *operations.Operation) error {
	return d.rebuildCommon(ctx, d, img, op)
}

// killQemuProcess kills specified process. Optimistically attempts to wait for the process to fully exit, but does
// not return an error if the Wait call fails. This is because this function is used in scenarios where LXD has
// been restarted after the VM has been started and is no longer the parent of the QEMU process.
// The caller should use another method to ensure that the QEMU process has fully exited instead.
// Returns an error if the Kill signal couldn't be sent to the process (for any other reason apart from the process
// not existing).
func (d *qemu) killQemuProcess(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		if err == os.ErrProcessDone {
			return nil
		}

		return err
	}

	err = proc.Kill()
	if err != nil {
		if err == os.ErrProcessDone {
			return nil
		}

		return err
	}

	// Wait for process to exit, but don't return an error if this fails as it may be called when LXD isn't
	// the parent of the process, and we have still sent the kill signal as per the function's description.
	_, err = proc.Wait()
	if err != nil {
		if strings.Contains(err.Error(), "no child processes") {
			return nil
		}

		d.logger.Warn("Failed collecting VM process exit status", logger.Ctx{"pid": pid, "err": err})
	}

	return nil
}

// restoreState restores the VM state from a file handle.
func (d *qemu) restoreStateHandle(ctx context.Context, monitor *qmp.Monitor, f *os.File) error {
	err := monitor.SendFile("migration", f)
	if err != nil {
		return err
	}

	err = monitor.MigrateIncoming(ctx, "fd:migration")
	if err != nil {
		return err
	}

	return nil
}

// restoreState restores VM state from state file or from migration source if d.migrationReceiveStateful set.
func (d *qemu) restoreState(monitor *qmp.Monitor) error {
	if d.migrationReceiveStateful != nil {
		stateConn := d.migrationReceiveStateful[api.SecretNameState]
		if stateConn == nil {
			return errors.New("Migration state connection is not initialized")
		}

		// Perform non-shared storage transfer if requested.
		filesystemConn := d.migrationReceiveStateful[api.SecretNameFilesystem]
		if filesystemConn != nil {
			nbdConn, err := monitor.NBDServerStart(d.LogPath())
			if err != nil {
				return fmt.Errorf("Failed starting NBD server: %w", err)
			}

			d.logger.Debug("Migration NBD server started")

			defer func() {
				_ = nbdConn.Close()
				_ = monitor.NBDServerStop()
			}()

			err = monitor.NBDBlockExportAdd(qemuMigrationNBDExportName)
			if err != nil {
				return fmt.Errorf("Failed adding root disk to NBD server: %w", err)
			}

			go func() {
				d.logger.Debug("Migration storage NBD export starting")

				go func() { _, _ = io.Copy(filesystemConn, nbdConn) }()

				_, _ = io.Copy(nbdConn, filesystemConn)
				_ = nbdConn.Close()

				d.logger.Debug("Migration storage NBD export finished")
			}()

			defer func() { _ = filesystemConn.Close() }()
		}

		// Receive checkpoint from QEMU process on source.
		d.logger.Debug("Stateful migration checkpoint receive starting")
		pipeRead, pipeWrite, err := os.Pipe()
		if err != nil {
			return err
		}

		go func() {
			_, err := io.Copy(pipeWrite, stateConn)
			if err != nil {
				d.logger.Warn("Failed reading from state connection", logger.Ctx{"err": err})
			}

			_ = pipeRead.Close()
			_ = pipeWrite.Close()
		}()

		err = d.restoreStateHandle(context.Background(), monitor, pipeRead)
		if err != nil {
			return fmt.Errorf("Failed restoring checkpoint from source: %w", err)
		}

		d.logger.Debug("Stateful migration checkpoint receive finished")
	} else {
		statePath := d.StatePath()
		d.logger.Debug("Stateful checkpoint restore starting", logger.Ctx{"source": statePath})
		defer d.logger.Debug("Stateful checkpoint restore finished", logger.Ctx{"source": statePath})

		instanceRoot, err := d.OpenRoot()
		if err != nil {
			return fmt.Errorf("Failed opening instance root: %w", err)
		}

		defer func() { _ = instanceRoot.Close() }()

		stateFile, err := filesystem.OpenRegularInRoot(instanceRoot, filepath.Base(statePath))
		if err != nil {
			return fmt.Errorf("Failed opening state file %q: %w", statePath, err)
		}

		defer func() { _ = stateFile.Close() }()

		uncompressedState, err := gzip.NewReader(stateFile)
		if err != nil {
			return fmt.Errorf("Failed opening state gzip reader: %w", err)
		}

		defer func() { _ = uncompressedState.Close() }()

		pipeRead, pipeWrite, err := os.Pipe()
		if err != nil {
			return err
		}

		go func() {
			_, err := io.Copy(pipeWrite, uncompressedState)
			if err != nil {
				d.logger.Warn("Failed reading from state file", logger.Ctx{"path": statePath, "err": err})
			}

			_ = pipeRead.Close()
			_ = pipeWrite.Close()
		}()

		err = d.restoreStateHandle(context.Background(), monitor, pipeRead)
		if err != nil {
			return fmt.Errorf("Failed restoring state from %q: %w", stateFile.Name(), err)
		}
	}

	return nil
}

// saveStateHandle dumps the current VM state to a file handle.
// Once started, the VM is in a paused state and it's up to the caller to wait for the transfer to complete and
// resume or kill the VM guest.
func (d *qemu) saveStateHandle(monitor *qmp.Monitor, f *os.File) error {
	// Send the target file to qemu.
	err := monitor.SendFile("migration", f)
	if err != nil {
		return err
	}

	// Issue the migration command.
	err = monitor.Migrate("fd:migration")
	if err != nil {
		return err
	}

	return nil
}

// saveState dumps the current VM state to the state file.
// Once dumped, the VM is in a paused state and it's up to the caller to resume or kill it.
func (d *qemu) saveState(monitor *qmp.Monitor) error {
	statePath := d.StatePath()
	d.logger.Debug("Stateful checkpoint starting", logger.Ctx{"target": statePath})
	defer d.logger.Debug("Stateful checkpoint finished", logger.Ctx{"target": statePath})

	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return err
	}

	defer func() { _ = instanceRoot.Close() }()

	stateFileName := filepath.Base(statePath)

	// Save the checkpoint to state file, creating it exclusively through the confined instance root so that
	// a planted symlink is never written through.
	// No user other than the owner should have access to the state file.
	err = instanceRoot.Remove(stateFileName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	stateFile, err := filesystem.OpenRegularFileInRoot(instanceRoot, stateFileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}

	defer func() { _ = stateFile.Close() }()

	compressedState, err := gzip.NewWriterLevel(stateFile, gzip.BestSpeed)
	if err != nil {
		return err
	}

	defer func() { _ = compressedState.Close() }()

	pipeRead, pipeWrite, err := os.Pipe()
	if err != nil {
		return err
	}

	defer func() {
		_ = pipeRead.Close()
		_ = pipeWrite.Close()
	}()

	go func() { _, _ = io.Copy(compressedState, pipeRead) }()

	err = d.saveStateHandle(monitor, pipeWrite)
	if err != nil {
		return fmt.Errorf("Failed initializing state save to %q: %w", stateFile.Name(), err)
	}

	err = monitor.MigrateWait("completed")
	if err != nil {
		return fmt.Errorf("Failed saving state to %q: %w", stateFile.Name(), err)
	}

	return nil
}

// validateRootDiskStatefulStop validates the state of the root disk before stopping the instance.
func (d *qemu) validateRootDiskStatefulStop() error {
	// checks if the root disk device exists and retrieves the storage pool.
	_, rootDiskDevice, err := d.getRootDiskDevice()
	if err != nil {
		return fmt.Errorf("Failed getting root disk: %w", err)
	}

	// Don't access d.storagePool directly since it isn't populated at this stage.
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	stateDiskSizeStr := pool.Driver().Info().DefaultVMBlockFilesystemSize
	if rootDiskDevice["size.state"] != "" {
		stateDiskSizeStr = rootDiskDevice["size.state"]
	}

	stateDiskSize, err := units.ParseByteSizeString(stateDiskSizeStr)
	if err != nil {
		return fmt.Errorf("Failed parsing root disk size.state: %w", err)
	}

	memoryLimitStr := QEMUDefaultMemSize
	if d.expandedConfig["limits.memory"] != "" {
		memoryLimitStr = d.expandedConfig["limits.memory"]
	}

	memoryLimit, err := parseMemoryStr(memoryLimitStr)
	if err != nil {
		return fmt.Errorf("Failed parsing limits.memory: %w", err)
	}

	if stateDiskSize < memoryLimit {
		return errors.New("When migration.stateful is enabled the root disk's size.state setting should be set to at least the limits.memory size in order to accommodate the stateful stop file")
	}

	return nil
}

// validateStartup checks any constraints that would prevent start up from succeeding under normal circumstances.
func (d *qemu) validateStartup(stateful bool, statusCode api.StatusCode) error {
	err := d.common.validateStartup(statusCode)
	if err != nil {
		return err
	}

	// Cannot perform stateful start unless config is appropriately set.
	if stateful && shared.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) {
		return errors.New("Stateful start requires migration.stateful to be set to true")
	}

	// Check if instance is start protected.
	if shared.IsTrue(d.expandedConfig["security.protection.start"]) {
		return errors.New("Instance is protected from being started")
	}

	// QEMU must never keep running as root.
	if d.state.OS.UnprivUser == "" || d.state.OS.UnprivGroup == "" {
		return errors.New("QEMU requires an unprivileged user and group")
	}

	// Validate the firmware network boot configuration.
	_, err = d.networkBootFirmwareArgs()
	if err != nil {
		return err
	}

	return nil
}

// Start starts the instance.
func (d *qemu) Start(ctx context.Context, stateful bool, progressReporter ioprogress.ProgressReporter) error {
	unlock, err := d.updateBackupFileLock(context.Background())
	if err != nil {
		return err
	}

	defer unlock()

	return d.start(ctx, stateful, nil, progressReporter)
}

// start starts the instance and can use an existing InstanceOperation lock.
func (d *qemu) start(ctx context.Context, stateful bool, op *operationlock.InstanceOperation, progressReporter ioprogress.ProgressReporter) error {
	d.logger.Debug("Start started", logger.Ctx{"stateful": stateful})
	defer d.logger.Debug("Start finished", logger.Ctx{"stateful": stateful})

	// Check that we are startable before creating an operation lock.
	// Must happen before creating operation Start lock to avoid the status check returning Stopped due to the
	// existence of a Start operation lock.
	err := d.validateStartup(stateful, d.statusCode())
	if err != nil {
		return err
	}

	// Cache UEFI support for this architecture.
	supportsUEFI := d.architectureSupportsUEFI(d.architecture)

	// Ensure secure boot is disabled for images that don't support it.
	bootMode := d.effectiveBootMode()
	if shared.IsFalse(d.localConfig["image.requirements.secureboot"]) && bootMode == instancetype.BootModeUEFISecureBoot {
		return errors.New("The image used by this instance is incompatible with secure boot. Set boot.mode=uefi-nosecureboot")
	}

	if bootMode == instancetype.BootModeBIOS {
		// Ensure BIOS mode is only used on x86_64.
		if d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
			return errors.New("BIOS mode is only supported on x86_64. Set boot.mode=uefi-secureboot")
		}

		// boot.debug_edk2 requires UEFI and cannot be used with BIOS mode.
		if shared.IsTrue(d.expandedConfig["boot.debug_edk2"]) {
			return errors.New("boot.debug_edk2 cannot be enabled when boot.mode=bios")
		}
	}

	// Setup a new operation if needed.
	if op == nil {
		op, err = operationlock.CreateWaitGet(d.Project().Name, d.Name(), operationlock.ActionStart, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore}, false, false)
		if err != nil {
			if errors.Is(err, operationlock.ErrNonReusableSucceeded) {
				// An existing matching operation has now succeeded, return.
				return nil
			}

			return fmt.Errorf("Failed creating instance start operation: %w", err)
		}
	}

	// Starting opens the block volumes of the instance.
	// Refuse while an NBD export writes any of them, and keep one from starting until the start has completed.
	unlockNBD, err := storagePools.LockInstanceNBD(d.state, d)
	if err != nil {
		op.Done(err)
		return err
	}

	// An NBD export checks the instance status under the lock, and statusCode returns Stopped while
	// the start operation exists. Deferred last, op.Done runs before the lock is released.
	defer unlockNBD()
	defer op.Done(nil)

	// Ensure the correct vhost_vsock kernel module is loaded before establishing the vsock.
	err = util.LoadModule("vhost_vsock")
	if err != nil {
		op.Done(err)
		return err
	}

	revert := revert.New()
	defer revert.Fail()

	// Rotate the log file.
	logfile := d.LogFilePath()
	err = os.Rename(logfile, logfile+".old")
	if err != nil && !os.IsNotExist(err) {
		op.Done(err)
		return err
	}

	// Remove stale edk2 debug log if boot.debug_edk2 is not enabled.
	if shared.IsFalseOrEmpty(d.expandedConfig["boot.debug_edk2"]) {
		err = os.Remove(d.EDK2LogFilePath())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			op.Done(err)
			return fmt.Errorf("Failed removing edk2 log file: %w", err)
		}
	}

	// Remove old pid file if needed.
	pidFilePath := d.pidFilePath()
	err = os.Remove(pidFilePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		op.Done(err)
		return fmt.Errorf("Failed removing old PID file %q: %w", pidFilePath, err)
	}

	// Mount the instance's config volume.
	mountInfo, err := d.mount()
	if err != nil {
		op.Done(err)
		return err
	}

	revert.Add(func() { _ = d.unmount() })

	// The metadata images of detached volumes and the snapshot bitmap files left by a failed
	// snapshot are of no use to the instance.
	if d.bitmapsEnabled() {
		disks, err := d.disksSupportingBitmaps()
		if err != nil {
			op.Done(err)
			return err
		}

		err = d.pruneMetadataImages(disks)
		if err != nil {
			op.Done(err)
			return fmt.Errorf("Failed pruning metadata images: %w", err)
		}
	}

	// An overlay file left by a process that ended before committing it contains guest writes that the volume lacks.
	// It is committed here, before QEMU opens the volume, as a failed commit in QEMU would kill
	// the process with every volume metadata image open and leave their bitmaps in use.
	// A live migration target skips it, as the process of the source still runs.
	if d.migrationReceiveStateful == nil {
		overlayDisks, err := d.disksWithOverlayFiles()
		if err != nil {
			op.Done(err)
			return err
		}

		if len(overlayDisks) > 0 {
			err = d.commitOverlayFiles(overlayDisks)
			if err != nil {
				op.Done(err)
				return err
			}
		}
	}

	// Define a set of files to open and pass their file descriptors to QEMU command.
	fdFiles := make([]*os.File, 0)

	// Ensure passed files are closed after start has returned (either because QEMU has started or on error).
	defer func() {
		for _, file := range fdFiles {
			_ = file.Close()
		}
	}()

	// New or existing vsock ID from volatile.
	vsockID, vsockF, err := d.nextVsockID()
	if err != nil {
		op.Done(err)
		return err
	}

	// Add allocated QEMU vhost file descriptor.
	vsockFD := d.addFileDescriptor(&fdFiles, vsockF)

	volatileSet := make(map[string]string)

	// Update vsock ID in volatile if needed for recovery (do this before UpdateBackupFile() call).
	oldVsockID := d.localConfig["volatile.vsock_id"]
	newVsockID := strconv.FormatUint(uint64(vsockID), 10)
	if oldVsockID != newVsockID {
		volatileSet["volatile.vsock_id"] = newVsockID
	}

	// Generate UUID if not present (do this before UpdateBackupFile() call).
	instUUID := d.localConfig["volatile.uuid"]
	if instUUID == "" {
		instUUID = uuid.New().String()
		volatileSet["volatile.uuid"] = instUUID
	}

	// For a VM instance, we must also set the VM generation ID.
	vmGenUUID := d.localConfig["volatile.uuid.generation"]
	if vmGenUUID == "" {
		vmGenUUID = instUUID
		volatileSet["volatile.uuid.generation"] = vmGenUUID
	}

	// Resolve the host lxd-agent once so the config drive placeholder and the bind mount
	// below agree on the same binary. Empty if the agent is not installed.
	lxdAgentSrcPath, err := d.lxdAgentSourcePath()
	if err != nil {
		err = fmt.Errorf("Failed resolving lxd-agent path: %w", err)
		op.Done(err)
		return err
	}

	// Generate the config drive.
	err = d.generateConfigShare(lxdAgentSrcPath)
	if err != nil {
		op.Done(err)
		return err
	}

	// Create all needed paths.
	err = os.MkdirAll(d.LogPath(), 0700)
	if err != nil {
		op.Done(err)
		return err
	}

	err = os.MkdirAll(d.DevicesPath(), 0711)
	if err != nil {
		op.Done(err)
		return err
	}

	err = os.MkdirAll(d.ShmountsPath(), 0711)
	if err != nil {
		op.Done(err)
		return err
	}

	// Copy EDK2 settings firmware to nvram file if needed.
	// This firmware file can be modified by the VM so it must be copied from the defaults.
	if supportsUEFI {
		// ovmfNeedsUpdate checks if the NVRAM file must be regenerated from the
		// firmware template. This action is destructive in the sense that the
		// NVRAM state is lost which is not ideal but also not terrible as it is
		// rarely used (only for custom SB keys, boot order tweaks, etc). This
		// covers cases where the existing NVRAM content is genuinely
		// incompatible with the current firmware. The OVMF 4MB -> _4M rename
		// (content-compatible) is handled separately below.
		ovmfNeedsUpdate := func(nvramTarget string) bool {
			if !shared.InSnap() {
				return false
			}

			if filepath.Base(nvramTarget) == "qemu.nvram" {
				// Older versions of LXD didn't setup a symlink from qemu.nvram to a named
				// firmware variant specific file, but rather copied the template directly.
				// So if the resolved target is infact still just the qemu.nvram file we
				// know its an older version of the firmware and it needs regenerating.
				return true
			} else if strings.Contains(nvramTarget, "OVMF") {
				// The 2MB firmware was deprecated in the LXD snap.
				// Detect this by the absence of both "4MB" and "_4M" in the nvram file target.
				// Note: "_4M" must also be accepted as valid to handle VMs that were already
				// migrated to the new naming convention (e.g. by an updated snap).
				if !strings.Contains(nvramTarget, "4MB") && !strings.Contains(nvramTarget, "_4M") {
					return true
				}

				// The EDK2-based CSM firmwares were replaced with Seabios in the LXD snap.
				// Detect this by the presence of "CSM" in the nvram file target.
				if strings.Contains(nvramTarget, "CSM") {
					return true
				}
			}

			return false
		}

		// Check if nvram path and its target exist.
		nvramMissing := false
		nvramTarget := ""

		instanceRoot, err := d.OpenRoot()
		if err != nil {
			op.Done(err)
			return err
		}

		// Stat follows the symlink inside the confined root, so a dangling link counts as missing.
		_, err = instanceRoot.Stat(filepath.Base(d.nvramPath()))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				_ = instanceRoot.Close()
				op.Done(err)
				return err
			}

			nvramMissing = true
		} else {
			nvramTarget, err = d.nvramTargetName(instanceRoot)
			if err != nil {
				_ = instanceRoot.Close()
				op.Done(err)
				return err
			}
		}

		// Decide if nvram file needs to be setup/refreshed.
		if nvramMissing || shared.IsTrue(d.localConfig["volatile.apply_nvram"]) || ovmfNeedsUpdate(nvramTarget) {
			err = d.setupNvram(instanceRoot)
			if err != nil {
				_ = instanceRoot.Close()
				op.Done(err)
				return err
			}
		} else if !nvramMissing {
			// When the firmware filename convention changed but the content is
			// identical (e.g. OVMF 4MB -> _4M on x86_64, or OVMF-named arm64 ->
			// AAVMF), rename the existing file to preserve boot order, custom
			// Secure Boot keys, and other NVRAM state. renameNvram only proceeds
			// when the preferred firmware actually exists in the snap, making it
			// safe to deploy this LXD change before the snap is updated.
			_, err = d.renameNvram(instanceRoot, nvramTarget)
			if err != nil {
				_ = instanceRoot.Close()
				op.Done(err)
				return err
			}
		}

		_ = instanceRoot.Close()
	}

	// Clear volatile.apply_nvram if set.
	if d.localConfig["volatile.apply_nvram"] != "" {
		volatileSet["volatile.apply_nvram"] = ""
	}

	// Apply any volatile changes that need to be made.
	err = d.VolatileSet(volatileSet)
	if err != nil {
		op.Done(err)
		return err
	}

	devConfs := make([]*deviceConfig.RunConfig, 0, len(d.expandedDevices))
	postStartHooks := []func() error{}

	sortedDevices := d.expandedDevices.Sorted()
	startDevices := make([]device.Device, 0, len(sortedDevices))

	// Load devices in sorted order, this ensures that device mounts are added in path order.
	// Loading all devices first means that validation of all devices occurs before starting any of them.
	for _, entry := range sortedDevices {
		dev, err := d.deviceLoad(d, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			err = fmt.Errorf("Failed start validation for device %q: %w", entry.Name, err)
			op.Done(err)
			return err
		}

		// Run pre-start of check all devices before starting any device to avoid expensive revert.
		err = dev.PreStartCheck()
		if err != nil {
			op.Done(err)
			return fmt.Errorf("Failed pre-start check for device %q: %w", dev.Name(), err)
		}

		startDevices = append(startDevices, dev)
	}

	// Start devices in order.
	for i := range startDevices {
		dev := startDevices[i] // Local var for revert.

		// Start the device.
		runConf, err := d.deviceStart(dev, false)
		if err != nil {
			err = fmt.Errorf("Failed starting device %q: %w", dev.Name(), err)
			op.Done(err)
			return err
		}

		revert.Add(func() {
			err := d.deviceStop(dev, false, "")
			if err != nil {
				d.logger.Error("Failed cleaning up device", logger.Ctx{"device": dev.Name(), "err": err})
			}
		})

		if runConf == nil {
			continue
		}

		// Extract the previous bus number from volatile config if set.
		// Used in generateQemuConfigFile() to ensure that the bus number is consistent across restarts.
		deviceVolatileKey := "volatile." + dev.Name() + busDeviceVolatileSuffix
		if d.localConfig[deviceVolatileKey] != "" {
			busNum, err := strconv.ParseUint(d.localConfig[deviceVolatileKey], 10, 8)
			if err != nil {
				err = fmt.Errorf("Failed parsing volatile key %q: %w", deviceVolatileKey, err)
				op.Done(err)
				return err
			}

			runConf.BusNum = uint8(busNum)
		}

		if runConf.Revert != nil {
			revert.Add(runConf.Revert)
		}

		// Add post-start hooks
		if len(runConf.PostHooks) > 0 {
			postStartHooks = append(postStartHooks, runConf.PostHooks...)
		}

		devConfs = append(devConfs, runConf)
	}

	// Setup the config drive readonly bind mount. Important that this come after the root disk device start.
	// in order to allow unmounts triggered by deferred resizes of the root volume.
	configMntPath := d.configDriveMountPath()
	err = d.configDriveMountPathClear()
	if err != nil {
		err = fmt.Errorf("Failed cleaning config drive mount path %q: %w", configMntPath, err)
		op.Done(err)
		return err
	}

	err = os.Mkdir(configMntPath, 0700)
	if err != nil {
		err = fmt.Errorf("Failed creating device mount path %q for config drive: %w", configMntPath, err)
		op.Done(err)
		return err
	}

	revert.Add(func() { _ = d.configDriveMountPathClear() })

	// Mount the config drive device as readonly. This way it will be readonly irrespective of whether its
	// exported via 9p for virtio-fs.
	// Open the config directory as confined root first, this fails if it is not a real directory
	// (e.g. a symlink planted through an imported backup) and would otherwise expose arbitrary host paths.
	configRoot, err := d.OpenConfig()
	if err != nil {
		err = fmt.Errorf("Failed opening config drive directory: %w", err)
		op.Done(err)
		return err
	}

	defer func() { _ = configRoot.Close() }()

	err = device.DiskMount(configRoot.Name(), configMntPath, false, "", []string{"ro"}, "none")
	if err != nil {
		err = fmt.Errorf("Failed mounting device mount path %q for config drive: %w", configMntPath, err)
		op.Done(err)
		return err
	}

	// Bind-mount the host lxd-agent over the placeholder so its bytes come from the host,
	// not the quota'd config volume (see generateConfigShare). This intentionally pins the
	// running daemon's agent revision for the VM's lifetime, as the daemon does for itself.
	if lxdAgentSrcPath != "" {
		agentDstPath := filepath.Join(configMntPath, "lxd-agent")
		err = device.DiskMount(lxdAgentSrcPath, agentDstPath, false, "", []string{"ro"}, "none")
		if err != nil {
			err = fmt.Errorf("Failed mounting lxd-agent into config drive: %w", err)
			op.Done(err)
			return err
		}
	}

	// Setup virtiofsd for the config drive mount path.
	// This is used by the lxd-agent in preference to 9p (due to its improved performance) and in scenarios
	// where 9p isn't available in the VM guest OS.
	configSockPath, configPIDPath := d.configVirtiofsdPaths()
	revertFunc, err := device.DiskVMVirtiofsdStart(d, configSockPath, configPIDPath, "", configMntPath, nil, 0)
	if err != nil {
		var errUnsupported device.UnsupportedError
		if !errors.As(err, &errUnsupported) {
			// Resolve previous warning.
			_ = warnings.ResolveWarningsByNodeAndProjectAndType(d.state.DB.Cluster, d.node, d.project.Name, warningtype.MissingVirtiofsd)
			err = fmt.Errorf("Failed setting up virtiofsd for config drive: %w", err)
			op.Done(err)
			return err
		}

		d.logger.Warn("Cannot use virtio-fs for config drive, using 9p as a fallback", logger.Ctx{"err": errUnsupported})

		if errUnsupported == device.ErrMissingVirtiofsd {
			_ = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				// Create a warning if virtiofsd is missing.
				return tx.UpsertWarning(ctx, d.node, d.project.Name, entity.TypeInstance, d.ID(), warningtype.MissingVirtiofsd, "Using 9p as a fallback")
			})
		} else {
			// Resolve previous warning.
			_ = warnings.ResolveWarningsByNodeAndProjectAndType(d.state.DB.Cluster, d.node, d.project.Name, warningtype.MissingVirtiofsd)
		}
	} else {
		revert.Add(revertFunc)
	}

	// Get qemu configuration and check qemu is installed.
	qemuPath, qemuBus, err := d.qemuArchConfig(d.architecture)
	if err != nil {
		op.Done(err)
		return err
	}

	// Snapshot if needed.
	snapName, expiry, err := d.getStartupSnapNameAndExpiry(d)
	if err != nil {
		err = fmt.Errorf("Failed getting startup snapshot info: %w", err)
		op.Done(err)
		return err
	}

	if snapName != "" && expiry != nil {
		err := d.snapshot(ctx, snapName, expiry, false, api.DiskVolumesModeRoot, false, progressReporter)
		if err != nil {
			err = fmt.Errorf("Failed taking startup snapshot: %w", err)
			op.Done(err)
			return err
		}
	}

	// Get CPU information.
	cpuInfo, err := d.cpuTopology(d.expandedConfig["limits.cpu"])
	if err != nil {
		op.Done(err)
		return err
	}

	// Determine the vCPU hotplug limit (SMP "maxcpus").
	// QEMU requires an identical SMP topology on both ends of a live migration, so on
	// stateful start (stateful resume or live migration target) reuse the value
	// recorded when the VM booted rather than recomputing it from the local host's
	// CPU count.
	maxCPUs := 0
	if stateful {
		maxCPUs, _ = strconv.Atoi(d.localConfig["volatile.cpu.maxcpus"])
	}

	if maxCPUs == 0 {
		maxCPUs, err = d.maxCPUs(cpuInfo)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	newMaxCPUs := strconv.Itoa(maxCPUs)
	if d.localConfig["volatile.cpu.maxcpus"] != newMaxCPUs {
		err = d.VolatileSet(map[string]string{"volatile.cpu.maxcpus": newMaxCPUs})
		if err != nil {
			op.Done(err)
			return err
		}
	}

	// Determine additional CPU flags.
	cpuExtensions := []string{}

	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		// If using Linux 5.10 or later, use HyperV optimizations when not using migration.stateful or BIOS mode.
		// Hyper-V extensions can cause problems with live migration and Windows booting in BIOS mode.
		minVer, _ := version.NewDottedVersion("5.10.0")
		if d.state.OS.KernelVersion.Compare(minVer) >= 0 && shared.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) && d.effectiveBootMode() != instancetype.BootModeBIOS {
			// x86_64 with UEFI can use hv_time (bundled in hv_passthrough) to improve Windows guest performance.
			cpuExtensions = append(cpuExtensions, "hv_passthrough")
		}

		// x86_64 requires the use of topoext when SMT is used.
		if cpuInfo.threads > 1 {
			cpuExtensions = append(cpuExtensions, "topoext")
		}
	}

	cpuType := "host"
	if len(cpuExtensions) > 0 {
		cpuType += "," + strings.Join(cpuExtensions, ",")
	}

	// Generate the QEMU configuration.
	confFile, monHooks, err := d.generateQemuConfigFile(cpuInfo, maxCPUs, mountInfo, qemuBus, vsockFD, devConfs, &fdFiles)
	if err != nil {
		op.Done(err)
		return err
	}

	// Start QEMU.
	qemuCmd := []string{
		"--",
		qemuPath,
		"-S",
		"-name", d.Name(),
		"-uuid", instUUID,
		"-daemonize",
		"-cpu", cpuType,
		"-nographic",
		"-serial", "chardev:console",
		"-nodefaults",
		"-no-user-config",
		"-sandbox", "on,obsolete=deny,elevateprivileges=allow,spawn=allow,resourcecontrol=deny",
		"-readconfig", confFile,
		"-spice", d.spiceCmdlineConfig(),
		"-pidfile", d.pidFilePath(),
		"-D", d.LogFilePath(),
	}

	// If user wants to run with debug version of edk2
	if shared.IsTrue(d.expandedConfig["boot.debug_edk2"]) {
		// Here we ask the Qemu to redirect debug console output from I/O port to the file.
		// 0x402 is the default PcdDebugIoPort value in the edk2.
		// This I/O port is used by DebugLib in the edk2 to print debug messages.
		qemuCmd = append(qemuCmd, "-debugcon", "file:"+d.EDK2LogFilePath(), "-global", "isa-debugcon.iobase=0x402")
	}

	// Configure the firmware network boot families.
	networkBootArgs, err := d.networkBootFirmwareArgs()
	if err != nil {
		op.Done(err)
		return err
	}

	qemuCmd = append(qemuCmd, networkBootArgs...)

	// If stateful, restore now.
	if stateful {
		if !d.stateful {
			err = errors.New("Instance has no existing state to restore")
			op.Done(err)
			return err
		}

		qemuCmd = append(qemuCmd, "-incoming", "defer")
	} else if d.stateful {
		// Stateless start requested but state is present, delete it.
		err := os.Remove(d.StatePath())
		if err != nil && !os.IsNotExist(err) {
			op.Done(err)
			return err
		}

		d.stateful = false
		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateInstanceStatefulFlag(ctx, d.id, false)
		})
		if err != nil {
			op.Done(err)
			return fmt.Errorf("Error updating instance stateful flag: %w", err)
		}
	}

	// SMBIOS only on x86_64 and aarch64.
	if supportsUEFI {
		qemuCmd = append(qemuCmd, "-smbios", "type=2,manufacturer=Canonical Ltd.,product=LXD")
	}

	if supportsUEFI {
		// Ensure UEFI nvram file is writable by the QEMU process.
		// This is needed when doing stateful snapshots because the QEMU process will reopen the
		// file for writing.
		nvramRoot, err := d.OpenRoot()
		if err != nil {
			op.Done(err)
			return err
		}

		err = d.chownNvram(nvramRoot)
		_ = nvramRoot.Close()
		if err != nil {
			op.Done(err)
			return err
		}
	}

	// Change ownership of config directory files so they are accessible to the
	// unprivileged qemu process so that the 9p share can work.
	//
	// Security note: The 9P share will present the UID owner of these files on the host
	// to the VM. In order to ensure that non-root users in the VM cannot access these
	// files be sure to mount the 9P share in the VM with the "access=0" option to allow
	// only root user in VM to access the mounted share.
	err = fs.WalkDir(configRoot.FS(), ".", func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		return configRoot.Lchown(path, int(d.state.OS.UnprivUID), -1)
	})
	if err != nil {
		op.Done(err)
		return err
	}

	// Handle hugepages on architectures where we don't set NUMA nodes.
	if d.architecture != osarch.ARCH_64BIT_INTEL_X86 && shared.IsTrue(d.expandedConfig["limits.memory.hugepages"]) {
		hugetlb, err := util.HugepagesPath()
		if err != nil {
			op.Done(err)
			return err
		}

		qemuCmd = append(qemuCmd, "-mem-path", hugetlb, "-mem-prealloc")
	}

	if d.expandedConfig["raw.qemu"] != "" {
		fields, err := shellquote.Split(d.expandedConfig["raw.qemu"])
		if err != nil {
			op.Done(err)
			return err
		}

		qemuCmd = append(qemuCmd, fields...)
	}

	// Drop privileges with uid:gid, which sets only that group, not the primary and supplementary groups of the user.
	// QEMU applies the last user option, so this comes after raw.qemu.
	runAs := fmt.Sprintf("%d:%d", d.state.OS.UnprivUID, d.state.OS.UnprivGID)
	qemuVer, _ := d.version()
	qemuVer91, _ := version.NewDottedVersion("9.1.0")

	// Since QEMU 9.1 the parameter `runas` has been marked as deprecated.
	if qemuVer != nil && qemuVer.Compare(qemuVer91) >= 0 {
		qemuCmd = append(qemuCmd, "-run-with", "user="+runAs)
	} else {
		qemuCmd = append(qemuCmd, "-runas", runAs)
	}

	// Run the qemu command via forklimits so we can selectively increase ulimits.
	forkLimitsCmd := []string{
		"forklimits",
	}

	if !d.state.OS.RunningInUserNS {
		// Required for PCI passthrough.
		forkLimitsCmd = append(forkLimitsCmd, "limit=memlock:unlimited:unlimited")
	}

	for i := range fdFiles {
		// Pass through any file descriptors as 3+i (as first 3 file descriptors are taken as standard).
		forkLimitsCmd = append(forkLimitsCmd, fmt.Sprintf("fd=%d", 3+i))
	}

	// Setup background process.
	earlyLogFilePath := d.EarlyLogFilePath()
	p, err := subprocess.NewProcess(d.state.OS.ExecPath, append(forkLimitsCmd, qemuCmd...), earlyLogFilePath, earlyLogFilePath)
	if err != nil {
		op.Done(err)
		return err
	}

	// Load the AppArmor profile
	err = apparmor.InstanceLoad(d.state.OS, d)
	if err != nil {
		op.Done(err)
		return err
	}

	p.SetApparmor(apparmor.InstanceProfileName(d))

	// Update the backup.yaml file just before starting the instance process, but after all devices have been
	// setup, so that the backup file contains the volatile keys used for this instance start, so that they can
	// be used for instance cleanup.
	err = d.UpdateBackupFile()
	if err != nil {
		err = fmt.Errorf("Failed updating backup file: %w", err)
		op.Done(err)
		return err
	}

	err = p.StartWithFiles(context.Background(), fdFiles)
	if err != nil {
		op.Done(err)
		return err
	}

	_, err = p.Wait(context.Background())
	if err != nil {
		stderr, _ := os.ReadFile(earlyLogFilePath)
		err = fmt.Errorf("Failed running: %s: %s: %w", strings.Join(p.Args, " "), string(stderr), err)
		op.Done(err)
		return err
	}

	pid, err := d.pid()
	if err != nil || pid <= 0 {
		d.logger.Error("Failed getting VM process ID", logger.Ctx{"err": err, "pid": pid})
		op.Done(err)
		return err
	}

	revert.Add(func() {
		_ = d.killQemuProcess(pid)
	})

	// Start QMP monitoring.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		op.Done(err)
		return err
	}

	// Don't allow the monitor to trigger a disconnection shutdown event until cleanly started so that the
	// onStop hook isn't triggered prematurely (as this function's reverter will clean up on failure to start).
	monitor.SetOnDisconnectEvent(false)

	// We need to hotplug vCPUs now if:
	// - architecture supports hotplug
	// - no explicit vCPU pinning was specified (cpuInfo.vcpus == nil)
	// - we have more than one vCPU set
	if d.architectureSupportsCPUHotplug() && cpuInfo.vcpus == nil && cpuInfo.cores > 1 {
		// Setup CPUs and core scheduling for hotpluggable CPU systems.
		err := d.setCPUs(cpuInfo.cores)
		if err != nil {
			err = fmt.Errorf("Failed adding CPUs: %w", err)
			op.Done(err)
			return err
		}
	} else {
		// Setup just core scheduling if we don't need to hotplug vCPUs

		// Get the list of PIDs from the VM.
		pids, err := monitor.GetCPUs()
		if err != nil {
			op.Done(err)
			return err
		}

		err = d.setCoreSched(pids)
		if err != nil {
			err = fmt.Errorf("Failed allocating new core scheduling domain for vCPU threads: %w", err)
			op.Done(err)
			return err
		}
	}

	// Trigger a rebalance procedure which will set vCPU affinity (pinning) (explicit or implicit)
	cgroup.TaskSchedulerTrigger(d.dbType, d.name, "started")

	// Run monitor hooks from devices.
	for _, monHook := range monHooks {
		err = monHook(monitor)
		if err != nil {
			op.Done(err)
			return fmt.Errorf("Failed setting up device via monitor: %w", err)
		}
	}

	// Due to a bug in QEMU, devices added using QMP's device_add command do not have their bootindex option
	// respected (even if added before emuation is started). To workaround this we must reset the VM in order
	// for it to rebuild its boot config and to take into account the devices bootindex settings.
	// This also means we cannot start the QEMU process with the -no-reboot flag, so we set the same reboot
	// action below after this call.
	err = monitor.Reset()
	if err != nil {
		op.Done(err)
		return fmt.Errorf("Failed resetting VM: %w", err)
	}

	// Set the equivalent of the -no-reboot flag (which we can't set because of the reset bug above) via QMP.
	// This ensures that if the guest initiates a reboot that the SHUTDOWN event is generated instead with the
	// reason set to "guest-reset" so that the event handler returned from getMonitorEventHandler() can restart
	// the guest instead.
	// The shutdown action stays at its default, poweroff, until addMetadataDiskNode sets it to pause.
	actions := map[string]string{
		"reboot": "shutdown", // Do not reset on reboot. Let LXD handle reboots.
		"panic":  "pause",    // Pause on panics to allow investigation.
	}

	err = monitor.SetAction(actions)
	if err != nil {
		op.Done(err)
		return fmt.Errorf("Failed setting reboot action: %w", err)
	}

	// Restore the state.
	if stateful {
		err = d.restoreState(monitor)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	// Start the VM.
	err = monitor.Start()
	if err != nil {
		err = fmt.Errorf("Failed starting VM: %w", err)
		op.Done(err)
		return err
	}

	// Finish handling stateful start.
	if stateful {
		// Cleanup state.
		_ = os.Remove(d.StatePath())
		d.stateful = false

		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateInstanceStatefulFlag(ctx, d.id, false)
		})
		if err != nil {
			op.Done(err)
			return fmt.Errorf("Error updating instance stateful flag: %w", err)
		}
	}

	// Record last start state.
	err = d.recordLastState()
	if err != nil {
		op.Done(err)
		return err
	}

	revert.Success()

	// Run any post-start hooks.
	err = d.runHooks(postStartHooks)
	if err != nil {
		op.Done(err) // Must come before Stop() otherwise stop will not proceed.

		// Shut down the VM if hooks fail.
		_ = d.Stop(ctx, false)
		return err
	}

	if op.Action() == "start" {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStarted.Event(ctx, d, nil))
	}

	// The VM started cleanly so now enable the unexpected disconnection event to ensure the onStop hook is
	// run if QMP unexpectedly disconnects.
	monitor.SetOnDisconnectEvent(true)
	op.Done(nil)
	return nil
}

// FirmwarePath returns the path to firmware, set at start time.
func (d *qemu) FirmwarePath() string {
	return d.firmwarePath
}

func (d *qemu) setupSEV(fdFiles *[]*os.File) (*qemuSevOpts, error) {
	if d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
		return nil, errors.New("AMD SEV support is only available on x86_64 systems")
	}

	// Get the QEMU features to check if AMD SEV is supported.
	info := DriverStatuses()[instancetype.VM].Info
	_, smeFound := info.Features["sme"]
	sev, sevFound := info.Features["sev"]
	if !smeFound || !sevFound {
		return nil, errors.New("AMD SEV is not supported by the host")
	}

	// Get the SEV guest `cbitpos` and `reducedPhysBits`.
	sevCapabilities, ok := sev.(qmp.AMDSEVCapabilities)
	if !ok {
		return nil, errors.New(`Failed getting the guest "sev" capabilities`)
	}

	cbitpos := sevCapabilities.CBitPos
	reducedPhysBits := sevCapabilities.ReducedPhysBits

	// Write user's dh-cert and session-data to file descriptors.
	var dhCertFD, sessionDataFD int
	if d.expandedConfig["security.sev.session.dh"] != "" {
		dhCert, err := os.CreateTemp("", "lxd_sev_dh_cert_")
		if err != nil {
			return nil, err
		}

		err = os.Remove(dhCert.Name())
		if err != nil {
			return nil, err
		}

		_, err = dhCert.WriteString(d.expandedConfig["security.sev.session.dh"])
		if err != nil {
			return nil, err
		}

		dhCertFD = d.addFileDescriptor(fdFiles, dhCert)
	}

	if d.expandedConfig["security.sev.session.data"] != "" {
		sessionData, err := os.CreateTemp("", "lxd_sev_session_data_")
		if err != nil {
			return nil, err
		}

		err = os.Remove(sessionData.Name())
		if err != nil {
			return nil, err
		}

		_, err = sessionData.WriteString(d.expandedConfig["security.sev.session.data"])
		if err != nil {
			return nil, err
		}

		sessionDataFD = d.addFileDescriptor(fdFiles, sessionData)
	}

	sevOpts := &qemuSevOpts{}
	sevOpts.cbitpos = cbitpos
	sevOpts.reducedPhysBits = reducedPhysBits
	if dhCertFD > 0 && sessionDataFD > 0 {
		sevOpts.dhCertFD = fmt.Sprintf("/proc/self/fd/%d", dhCertFD)
		sevOpts.sessionDataFD = fmt.Sprintf("/proc/self/fd/%d", sessionDataFD)
	}

	if shared.IsTrue(d.expandedConfig["security.sev.policy.es"]) {
		_, sevES := info.Features["sev-es"]
		if !sevES {
			return nil, errors.New("AMD SEV-ES is not supported by the host")
		}

		// This bit mask is used to specify a guest policy. '0x5' is for SEV-ES. The details of the available policies can be found in the link below (see chapter 3)
		// https://www.amd.com/system/files/TechDocs/55766_SEV-KM_API_Specification.pdf
		sevOpts.policy = "0x5"
	} else {
		// '0x1' is for a regular SEV policy.
		sevOpts.policy = "0x1"
	}

	return sevOpts, nil
}

// getAgentConnectionInfo returns the connection info the lxd-agent needs to connect to the LXD
// server.
func (d *qemu) getAgentConnectionInfo() (*agentAPI.API10Put, error) {
	addr := d.state.Endpoints.VsockAddress()
	if addr == nil {
		return nil, nil
	}

	vsockaddr, ok := addr.(*vsock.Addr)
	if !ok {
		return nil, errors.New("Listen address is not vsock.Addr")
	}

	req := agentAPI.API10Put{
		Certificate: string(d.state.Endpoints.NetworkCert().PublicKey()),
		Devlxd:      shared.IsTrueOrEmpty(d.expandedConfig["security.devlxd"]),
		CID:         vsock.Host, // Always tell lxd-agent to connect to LXD using Host Context ID to support nesting.
		Port:        vsockaddr.Port,
	}

	return &req, nil
}

// advertiseVsockAddress advertises the CID and port to the VM.
func (d *qemu) advertiseVsockAddress() error {
	client, err := d.getAgentClient()
	if err != nil {
		return fmt.Errorf("Failed getting agent client handle: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), agentConnectTimeout)
	defer cancel()

	agent, err := lxd.ConnectLXDHTTPWithContext(ctx, nil, client)
	if err != nil {
		return fmt.Errorf("Failed connecting to lxd-agent: %w", err)
	}

	defer agent.Disconnect()

	connInfo, err := d.getAgentConnectionInfo()
	if err != nil {
		return err
	}

	if connInfo == nil {
		return nil
	}

	_, _, err = agent.RawQuery(http.MethodPut, "/1.0", connInfo, "")
	if err != nil {
		return fmt.Errorf("Failed sending VM sock address to lxd-agent: %w", err)
	}

	return nil
}

// AgentCertificate returns the server certificate of the lxd-agent.
func (d *qemu) AgentCertificate() *x509.Certificate {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil
	}

	defer func() { _ = instanceRoot.Close() }()

	configRoot, err := filesystem.OpenDirInRoot(instanceRoot, "config")
	if err != nil {
		return nil
	}

	defer func() { _ = configRoot.Close() }()

	agentCert, err := filesystem.ReadRegularFileInRoot(configRoot, "agent.crt")
	if err != nil {
		return nil
	}

	cert, err := shared.ParseCert(agentCert)
	if err != nil {
		return nil
	}

	return cert
}

func (d *qemu) architectureSupportsUEFI(arch int) bool {
	return slices.Contains([]int{osarch.ARCH_64BIT_INTEL_X86,
		osarch.ARCH_64BIT_ARMV8_LITTLE_ENDIAN,
		osarch.ARCH_64BIT_RISCV_LITTLE_ENDIAN},
		arch)
}

func (d *qemu) effectiveBootMode() string {
	bootMode := d.expandedConfig["boot.mode"]
	if bootMode == "" {
		return instancetype.BootModeUEFISecureBoot
	}

	return bootMode
}

// networkBootFirmwareArgs returns the QEMU fw_cfg arguments that control which firmware network stacks
// and PXE families are enabled for the VM. It returns nil if neither boot.network.family nor
// boot.pxe.family is set.
func (d *qemu) networkBootFirmwareArgs() ([]string, error) {
	networkFamily := d.expandedConfig["boot.network.family"]
	pxeFamily := d.expandedConfig["boot.pxe.family"]
	if networkFamily == "" && pxeFamily == "" {
		return nil, nil
	}

	// These switches are OVMF runtime configuration options.
	if d.effectiveBootMode() == instancetype.BootModeBIOS {
		return nil, errors.New("boot.network.family and boot.pxe.family require UEFI firmware")
	}

	if d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
		return nil, errors.New("boot.network.family and boot.pxe.family are only supported on x86_64")
	}

	if networkFamily == "" {
		networkFamily = instancetype.NetworkFamilyBoth
	}

	if pxeFamily == "" {
		pxeFamily = networkFamily
	}

	if !networkFamilyIncludes(networkFamily, pxeFamily) {
		return nil, fmt.Errorf("boot.pxe.family %q includes a family disabled by boot.network.family %q", pxeFamily, networkFamily)
	}

	// The raw QEMU command line can set the same fw_cfg entries. Reject the combination instead of
	// relying on duplicate-entry precedence.
	rawQEMU := d.expandedConfig["raw.qemu"]
	if rawQEMU != "" {
		rawOptions, err := shellquote.Split(rawQEMU)
		if err != nil {
			return nil, fmt.Errorf("Failed parsing raw.qemu: %w", err)
		}

		for _, option := range rawOptions {
			for _, name := range []string{
				"opt/org.tianocore/IPv4Support",
				"opt/org.tianocore/IPv6Support",
				"opt/org.tianocore/IPv4PXESupport",
				"opt/org.tianocore/IPv6PXESupport",
			} {
				if strings.Contains(option, name) {
					return nil, fmt.Errorf("boot.network.family and boot.pxe.family cannot be combined with raw.qemu %q", name)
				}
			}
		}
	}

	var args []string
	addDisable := func(name string, disabled bool) {
		if disabled {
			args = append(args, "-fw_cfg", "name=opt/org.tianocore/"+name+",string=no")
		}
	}

	addDisable("IPv4Support", networkFamily == instancetype.NetworkFamilyIPv6 || networkFamily == instancetype.NetworkFamilyNone)
	addDisable("IPv6Support", networkFamily == instancetype.NetworkFamilyIPv4 || networkFamily == instancetype.NetworkFamilyNone)
	addDisable("IPv4PXESupport", pxeFamily == instancetype.NetworkFamilyIPv6 || pxeFamily == instancetype.NetworkFamilyNone)
	addDisable("IPv6PXESupport", pxeFamily == instancetype.NetworkFamilyIPv4 || pxeFamily == instancetype.NetworkFamilyNone)

	return args, nil
}

// networkFamilyIncludes returns whether pxeFamily is a subset of networkFamily.
func networkFamilyIncludes(networkFamily, pxeFamily string) bool {
	if pxeFamily == instancetype.NetworkFamilyNone {
		return true
	}

	switch networkFamily {
	case instancetype.NetworkFamilyBoth:
		return true
	case instancetype.NetworkFamilyIPv4:
		return pxeFamily == instancetype.NetworkFamilyIPv4
	case instancetype.NetworkFamilyIPv6:
		return pxeFamily == instancetype.NetworkFamilyIPv6
	}

	return false
}

// renameNvram renames the existing NVRAM vars file when the firmware filename has
// changed but the content remains compatible, preserving any existing boot settings
// such as boot order or custom Secure Boot keys. This covers:
//   - OVMF 4MB -> _4M rename on x86_64 (identical binary content)
//   - OVMF-named arm64 EDK2 -> AAVMF rename (both are AArch64 EDK2 builds)
//
// Returns true if the rename was performed successfully.
func (d *qemu) renameNvram(instanceRoot *os.Root, nvramBasename string) (bool, error) {
	if !shared.InSnap() {
		return false, nil
	}

	nvramName := filepath.Base(d.nvramPath())

	// Only applicable to OVMF 4MB variants: the 4MB size is the content-compatible
	// baseline used across all renames handled here (x86_64 _4M and arm64 AAVMF).
	if !strings.Contains(nvramBasename, "OVMF") || !strings.Contains(nvramBasename, "4MB") {
		return false, nil
	}

	// Determine the expected firmware for this VM's boot mode.
	var firmwares []edk2.FirmwarePair
	switch d.effectiveBootMode() {
	case instancetype.BootModeUEFISecureBoot:
		firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.SECUREBOOT)
	default:
		firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.GENERIC)
	}

	if len(firmwares) == 0 {
		return false, nil
	}

	// The preferred (first available) firmware determines the new vars filename.
	newVarsName := filepath.Base(firmwares[0].Vars)

	// Nothing to rename if the preferred firmware already matches the current one.
	if newVarsName == nvramBasename {
		return false, nil
	}

	// If the destination already exists the file was previously migrated (e.g. by an earlier
	// LXD start that failed mid-way). Skip the rename to avoid overwriting current NVRAM state.
	_, err := instanceRoot.Lstat(newVarsName)
	if err == nil {
		d.logger.Info("Skipping NVRAM vars file rename, destination already exists", logger.Ctx{"source": nvramBasename, "destination": newVarsName})
		return false, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("Failed checking existing NVRAM vars file %q: %w", newVarsName, err)
	}

	// Rename the vars file and update the symlink atomically so that a failure mid-way
	// does not leave the instance in an unbootable state.
	rev := revert.New()
	defer rev.Fail()

	err = instanceRoot.Rename(nvramBasename, newVarsName)
	if err != nil {
		return false, fmt.Errorf("Failed renaming NVRAM vars file %q to %q: %w", nvramBasename, newVarsName, err)
	}

	rev.Add(func() { _ = instanceRoot.Rename(newVarsName, nvramBasename) })

	// Update the symlink via a temporary name so the replacement is atomic.
	tmpNvramName := nvramName + ".tmp"
	_ = instanceRoot.Remove(tmpNvramName)

	err = instanceRoot.Symlink(newVarsName, tmpNvramName)
	if err != nil {
		return false, fmt.Errorf("Failed creating temporary NVRAM symlink to %q: %w", newVarsName, err)
	}

	err = instanceRoot.Rename(tmpNvramName, nvramName)
	if err != nil {
		_ = instanceRoot.Remove(tmpNvramName)
		return false, fmt.Errorf("Failed updating NVRAM symlink to %q: %w", newVarsName, err)
	}

	rev.Success()

	d.logger.Info("Renamed NVRAM vars file", logger.Ctx{"old": nvramBasename, "new": newVarsName})
	return true, nil
}

func (d *qemu) setupNvram(instanceRoot *os.Root) error {
	d.logger.Debug("Generating NVRAM")

	// Cleanup existing variables file.
	for _, varsName := range edk2.GetArchitectureFirmwareVarsCandidates(d.architecture) {
		err := instanceRoot.Remove(varsName)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("Failed removing firmware vars file %q: %w", varsName, err)
		}
	}

	// Determine expected firmware.
	var firmwares []edk2.FirmwarePair
	bootMode := d.effectiveBootMode()
	switch bootMode {
	case instancetype.BootModeBIOS:
		firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.CSM)
	case instancetype.BootModeUEFISecureBoot:
		firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.SECUREBOOT)
		if len(firmwares) == 0 {
			return errors.New("Secure boot firmware not available. Set boot.mode=uefi-nosecureboot")
		}

	default:
		firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.GENERIC)
	}

	// Find the template file.
	var vmFirmwarePath string
	var vmFirmwareName string
	for _, firmware := range firmwares {
		varsPath, err := filepath.EvalSymlinks(firmware.Vars)
		if err != nil {
			continue
		}

		if shared.PathExists(varsPath) {
			vmFirmwarePath = varsPath
			vmFirmwareName = filepath.Base(firmware.Vars)
			break
		}
	}

	if vmFirmwarePath == "" {
		return fmt.Errorf("Could not find one of the required VM firmware files: %+v", firmwares)
	}

	// Copy the template.
	varsFile, err := os.Open(vmFirmwarePath)
	if err != nil {
		return err
	}

	defer func() { _ = varsFile.Close() }()

	varsInfo, err := varsFile.Stat()
	if err != nil {
		return err
	}

	err = filesystem.CopyToRegularFileInRoot(instanceRoot, vmFirmwareName, varsFile, varsInfo.Mode().Perm())
	if err != nil {
		return err
	}

	// Generate a symlink.
	// This is so qemu.nvram can always be assumed to be the EDK2 vars file.
	// The real file name is then used to determine what firmware must be selected.
	nvramName := filepath.Base(d.nvramPath())
	_ = instanceRoot.Remove(nvramName)
	err = instanceRoot.Symlink(vmFirmwareName, nvramName)
	if err != nil {
		return err
	}

	return nil
}

func (d *qemu) qemuArchConfig(arch int) (path string, bus string, err error) {
	basePath := ""
	if shared.InSnap() {
		snapQEMUPrefix := os.Getenv("SNAP_QEMU_PREFIX")
		if snapQEMUPrefix != "" {
			basePath = filepath.Join(os.Getenv("SNAP"), snapQEMUPrefix) + "/bin/"
		}
	}

	switch arch {
	case osarch.ARCH_64BIT_INTEL_X86:
		path, err := exec.LookPath(basePath + "qemu-system-x86_64")
		if err != nil {
			return "", "", err
		}

		return path, "pcie", nil
	case osarch.ARCH_32BIT_ARMV7_LITTLE_ENDIAN, osarch.ARCH_32BIT_ARMV8_LITTLE_ENDIAN, osarch.ARCH_64BIT_ARMV8_LITTLE_ENDIAN:
		path, err := exec.LookPath(basePath + "qemu-system-aarch64")
		if err != nil {
			return "", "", err
		}

		return path, "pcie", nil
	case osarch.ARCH_64BIT_POWERPC_LITTLE_ENDIAN:
		path, err := exec.LookPath(basePath + "qemu-system-ppc64")
		if err != nil {
			return "", "", err
		}

		return path, "pci", nil
	case osarch.ARCH_64BIT_RISCV_LITTLE_ENDIAN:
		path, err := exec.LookPath(basePath + "qemu-system-riscv64")
		if err != nil {
			return "", "", err
		}

		return path, "pcie", nil
	case osarch.ARCH_64BIT_S390_BIG_ENDIAN:
		path, err := exec.LookPath(basePath + "qemu-system-s390x")
		if err != nil {
			return "", "", err
		}

		return path, "ccw", nil
	}

	return "", "", errors.New("Architecture is not supported for virtual machines")
}

// RegisterDevices calls the Register() function on all of the instance's devices.
func (d *qemu) RegisterDevices() {
	d.devicesRegister(d)
}

func (d *qemu) saveConnectionInfo(connInfo *agentAPI.API10Put) error {
	configRoot, err := d.OpenConfig()
	if err != nil {
		return err
	}

	defer func() { _ = configRoot.Close() }()

	f, err := filesystem.OpenRegularFileInRoot(configRoot, "agent.conf", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
	if err != nil {
		return err
	}

	defer func() {
		_ = f.Close()
	}()

	err = json.NewEncoder(f).Encode(connInfo)
	if err != nil {
		return err
	}

	return nil
}

// OnHook is the top-level hook handler.
func (d *qemu) OnHook(_ string, _ map[string]string) error {
	return instance.ErrNotImplemented
}

// deviceStart loads a new device and calls its Start() function.
func (d *qemu) deviceStart(dev device.Device, instanceRunning bool) (*deviceConfig.RunConfig, error) {
	configCopy := dev.Config()
	l := d.logger.AddContext(logger.Ctx{"device": dev.Name(), "type": configCopy["type"]})
	l.Debug("Starting device")

	revert := revert.New()
	defer revert.Fail()

	if instanceRunning && !dev.CanHotPlug() {
		return nil, errors.New("Device cannot be started when instance is running")
	}

	runConf, err := dev.Start()
	if err != nil {
		return nil, err
	}

	revert.Add(func() {
		runConf, _ := dev.Stop()
		if runConf != nil {
			_ = d.runHooks(runConf.PostHooks)
		}
	})

	// If runConf supplied and the instance is running, perform any instance
	// specific setup of device and then live attach it to the instance.
	if runConf != nil && instanceRunning {
		// Attach NIC to running instance.
		if len(runConf.NetworkInterface) > 0 {
			err = d.deviceAttachNIC(runConf.NetworkInterface)
			if err != nil {
				return nil, err
			}
		}

		// Attach disk to running instance.
		for i, mount := range runConf.Mounts {
			if mount.FSType == "virtiofs" {
				mountTag, err := d.deviceAttachPath(dev.Name())
				if err != nil {
					return nil, err
				}

				runConf.Mounts[i].Opts = append(runConf.Mounts[i].Opts, "mountTag="+mountTag)
			} else {
				err = d.deviceAttachBlockDevice(mount)
				if err != nil {
					return nil, err
				}
			}
		}

		// Attach USB to running instance.
		for _, usbDev := range runConf.USBDevice {
			err = d.deviceAttachUSB(usbDev)
			if err != nil {
				return nil, err
			}
		}

		// Attach PCI to running instance.
		if len(runConf.PCIDevice) > 0 {
			err = d.deviceAttachPCI(runConf.PCIDevice)
			if err != nil {
				return nil, err
			}
		}

		// If running, run post start hooks now (if not, they will be run
		// once the instance is started).
		err = d.runHooks(runConf.PostHooks)
		if err != nil {
			return nil, err
		}
	}

	revert.Success()
	return runConf, nil
}

// getPCISlotCount returns the number of PCI slots currently provisioned in the instance.
func (d *qemu) getPCISlotCount() (pciSlots uint8, err error) {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return 0, err
	}

	// Get the current PCI devices.
	devices, err := monitor.QueryPCI()
	if err != nil {
		return 0, fmt.Errorf("Failed querying PCI devices: %w", err)
	}

	for _, dev := range devices {
		if strings.HasPrefix(dev.DevID, busDevicePortPrefix) {
			pciSlots++
		}
	}

	return pciSlots, nil
}

// getMaxPCISlotCount returns the maximum allowed number of PCI/PCIe slots for the instance.
func (d *qemu) getMaxPCISlotCount() (pciSlotCountMax uint8, err error) {
	pciSlotCountMaxStr, ok := d.expandedConfig["limits.max_bus_ports"]
	if ok && pciSlotCountMaxStr != "" {
		val, err := strconv.ParseUint(pciSlotCountMaxStr, 10, 8)
		if err != nil {
			return 0, fmt.Errorf("Failed parsing %q: %w", "limits.max_bus_ports", err)
		}

		return uint8(val), nil
	}

	// Return the default value for "limits.max_bus_ports".
	return QEMUDefaultMaxBusPorts, nil
}

// busAllocatePCIeHotplug provides a busAllocator implementation for hotplugging PCIe devices.
func (d *qemu) busAllocatePCIeHotplug(deviceName string, _ bool) (cleanup revert.Hook, busName string, busAddress string, multifunction bool, err error) {
	if d.localConfig["volatile.bus.mode"] != qemuBusModePersistent {
		return d.busAllocatePCIeHotplugLegacy(deviceName, false)
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Get current PCI slot count from QEMU.
	pciSlotCount, err := d.getPCISlotCount()
	if err != nil {
		return nil, "", "", false, fmt.Errorf("Failed getting PCI slot count: %w", err)
	}

	if pciSlotCount == 0 {
		return nil, "", "", false, errors.New("No PCIe slots available for hotplugging")
	}

	firstFunctionAddress := "00.0" // The address of the first function on the port.

	// Identify used PCIe slots based on device volatile keys.
	usedSlots := make(map[uint8]struct{})
	for eDevName := range d.expandedDevices {
		deviceVolatileKey := "volatile." + eDevName + busDeviceVolatileSuffix
		busNumStr := d.localConfig[deviceVolatileKey]
		if busNumStr == "" {
			continue // Skip devices without existing persistent bus number.
		}

		busNum, err := strconv.ParseUint(busNumStr, 10, 8)
		if err != nil {
			return nil, "", "", false, fmt.Errorf("Failed parsing volatile key %q: %w", deviceVolatileKey, err)
		}

		// Re-use existing PCIe port if its currently assigned to the device.
		// This occurs when an existing device's settings are changed and the device is hotplugged again.
		if eDevName == deviceName {
			busName = busDevicePortPrefix + busNumStr
			d.logger.Debug("Hotplugging device into bus (reuse)", logger.Ctx{"device": deviceName, "busType": "pcie", "bus": busName})

			cleanup := reverter.Clone().Fail
			reverter.Success()
			return cleanup, busName, firstFunctionAddress, false, nil
		}

		if busNum > 0 {
			// Record that this port is referenced by an existing device volatile key.
			usedSlots[uint8(busNum)] = struct{}{}
		}
	}

	deviceVolatileKey := "volatile." + deviceName + busDeviceVolatileSuffix

	// Find an unused PCIe slot by iterating through the available slots and checking against the used slots.
	for i := qemuPCIDeviceIDStart; i < pciSlotCount; i++ {
		_, used := usedSlots[i]
		if used {
			continue
		}

		busNum := strconv.FormatUint(uint64(i), 10)
		err = d.VolatileSet(map[string]string{deviceVolatileKey: busNum})
		if err != nil {
			return nil, "", "", false, fmt.Errorf("Failed setting config key %q: %w", deviceVolatileKey, err)
		}

		reverter.Add(func() {
			err := d.VolatileSet(map[string]string{deviceVolatileKey: ""})
			if err != nil {
				d.logger.Warn("Failed clearing config key", logger.Ctx{"key": deviceVolatileKey, "err": err})
			}
		})

		busName = busDevicePortPrefix + busNum
		d.logger.Debug("Hotplugging device into bus", logger.Ctx{"device": deviceName, "busType": "pcie", "bus": busName})

		cleanup := reverter.Clone().Fail
		reverter.Success()
		return cleanup, busName, firstFunctionAddress, false, nil
	}

	return nil, "", "", false, errors.New("No unused PCIe ports available for hotplugging")
}

// busAllocatePCIeHotplugLegacy provides a busAllocator implementation for hotplugging PCIe devices using the
// legacy sorted device ordering method.
func (d *qemu) busAllocatePCIeHotplugLegacy(deviceName string, _ bool) (cleanup revert.Hook, busName string, busAddress string, multifunction bool, err error) {
	pciDevID := qemuPCIDeviceIDStart

	// Iterate through all the instance devices in the same sorted order as is used when allocating the
	// boot time devices in order to find the PCI bus slot device we would have used at boot time.
	// Then attempt to use that same device, assuming it is available.
	for _, dev := range d.expandedDevices.Sorted() {
		if dev.Name == deviceName {
			break // Found our device.
		}

		pciDevID++
	}

	busName = busDevicePortPrefix + strconv.FormatUint(uint64(pciDevID), 10)
	busAddress = "00.0" // First function on the bus.

	d.logger.Debug("Hotplugging device into bus (legacy)", logger.Ctx{"device": deviceName, "busType": "pcie", "bus": busName})

	return nil, busName, busAddress, false, nil
}

func (d *qemu) deviceAttachPath(deviceName string) (mountTag string, err error) {
	deviceID := qemuDeviceNameOrID(qemuDeviceIDPrefix, deviceName, "-virtio-fs", qemuDeviceIDMaxLength)
	mountTag = qemuDeviceNameOrID(qemuDeviceNamePrefix, deviceName, "", qemuDeviceNameMaxLength)

	// Detect virtiofsd path.
	virtiofsdSockPath := filepath.Join(d.DevicesPath(), "virtio-fs."+filesystem.PathNameEncode(deviceName)+".sock")
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return "", fmt.Errorf("Failed connecting to QMP monitor: %w", err)
	}

	// Open a file descriptor to the socket file through O_PATH to avoid acessing the file descriptor to the sockfs inode.
	socketFile, err := os.OpenFile(virtiofsdSockPath, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("Failed opening virtiofsd socket file (virtiofsd is not running) %q: %w", virtiofsdSockPath, err)
		}

		return "", fmt.Errorf("Failed opening virtiofsd socket file %q: %w", virtiofsdSockPath, err)
	}

	defer func() {
		err := socketFile.Close()
		if err != nil {
			d.logger.Warn("Failed closing device socket file", logger.Ctx{"device": deviceName, "file": virtiofsdSockPath, "err": err})
		}
	}()

	shortPath := fmt.Sprintf("/dev/fd/%d", socketFile.Fd())

	addr, err := net.ResolveUnixAddr("unix", shortPath)
	if err != nil {
		return "", err
	}

	virtiofsSock, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return "", fmt.Errorf("Error connecting to virtiofs socket %q: %w", virtiofsdSockPath, err)
	}

	defer func() { _ = virtiofsSock.Close() }() // Close file after device has been added.

	virtiofsFile, err := virtiofsSock.File()
	if err != nil {
		return "", fmt.Errorf("Error opening virtiofs socket %q: %w", virtiofsdSockPath, err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	err = monitor.SendFile(virtiofsdSockPath, virtiofsFile)
	if err != nil {
		return "", fmt.Errorf("Failed sending virtiofs file descriptor: %w", err)
	}

	reverter.Add(func() { _ = monitor.CloseFile(virtiofsdSockPath) })

	err = monitor.AddCharDevice(map[string]any{
		"id": deviceID,
		"backend": map[string]any{
			"type": "socket",
			"data": map[string]any{
				"addr": map[string]any{
					"type": "fd",
					"data": map[string]any{
						"str": virtiofsdSockPath,
					},
				},
				"server": false,
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("Failed adding the character device: %w", err)
	}

	reverter.Add(func() { _ = monitor.RemoveCharDevice(deviceID) })

	// Try to get a PCI address for hotplugging.
	busCleanup, busName, busAddr, _, err := d.busAllocatePCIeHotplug(deviceName, false)
	if err != nil {
		return "", err
	}

	if busCleanup != nil {
		reverter.Add(busCleanup)
	}

	qemuDev := map[string]any{
		"driver":  "vhost-user-fs-pci",
		"bus":     busName,
		"addr":    busAddr,
		"tag":     mountTag,
		"chardev": deviceID,
		"id":      deviceID,
	}

	err = monitor.AddDevice(qemuDev)
	if err != nil {
		return "", fmt.Errorf("Failed adding the virtiofs device to port %q: %w", busName, err)
	}

	reverter.Success()
	return mountTag, nil
}

func (d *qemu) deviceAttachBlockDevice(mount deviceConfig.MountEntryItem) error {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return fmt.Errorf("Failed connecting to QMP monitor: %w", err)
	}

	monHook, err := d.addDriveConfig(d.busAllocatePCIeHotplug, nil, mount)
	if err != nil {
		return fmt.Errorf("Failed adding drive config: %w", err)
	}

	err = monHook(monitor)
	if err != nil {
		return fmt.Errorf("Failed setting up device via monitor: %w", err)
	}

	return nil
}

func (d *qemu) deviceDetachPath(deviceName string) error {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	deviceID := qemuDeviceNameOrID(qemuDeviceIDPrefix, deviceName, "-virtio-fs", qemuDeviceIDMaxLength)
	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return err
	}

	waitDuration := time.Second * 10
	waitUntil := time.Now().Add(waitDuration)
	for {
		err = monitor.RemoveCharDevice(deviceID)
		if err == nil {
			break
		}

		if api.StatusErrorCheck(err, http.StatusLocked) {
			time.Sleep(time.Second * 2)
			continue
		}

		if time.Now().After(waitUntil) {
			return fmt.Errorf("Failed detaching path device after %v", waitDuration)
		}
	}

	return nil
}

func (d *qemu) deviceDetachBlockDevice(deviceName string, devConf deviceConfig.Device) error {
	d.logger.Debug("Detaching block device", logger.Ctx{"device": deviceName})
	defer d.logger.Debug("Finished detaching block device", logger.Ctx{"device": deviceName})

	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	// The devices of the instance no longer list a device that is being removed or renamed.
	// Therefore, the disk is resolved from the config of the device.
	disk, err := d.bitmapDiskFromConfig(deviceName, devConf)
	if err != nil {
		return err
	}

	if disk != nil {
		// An overlay left by a failed commit contains the guest's latest writes to the disk.
		err = d.commitOverlays(monitor, []bitmapDisk{*disk})
		if err != nil {
			return err
		}

		// The bitmaps of the volume are written into its volume metadata image when the metadata disk node is removed.
		// Therefore, the writes the disk node recorded are merged into the metadata disk node first.
		err = d.persistBitmaps(monitor, []bitmapDisk{*disk})
		if err != nil {
			d.logger.Error("Failed persisting bitmaps before detach", logger.Ctx{"device": deviceName, "err": err})
		}
	}

	blockDevName := qemuDeviceNameOrID(qemuDeviceNamePrefix, deviceName, "", qemuDeviceNameMaxLength)

	err = monitor.RemoveFDFromFDSet(blockDevName)
	if err != nil {
		return err
	}

	deviceID := qemuDeviceIDPrefix + filesystem.PathNameEncode(deviceName)
	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return err
	}

	waitDuration := time.Second * 10
	waitUntil := time.Now().Add(waitDuration)
	for {
		err = monitor.RemoveBlockDevice(blockDevName)
		if err == nil {
			break
		}

		if time.Now().After(waitUntil) {
			return fmt.Errorf("Failed detaching block device after %v: %w", waitDuration, err)
		}

		if api.StatusErrorCheck(err, http.StatusLocked) {
			time.Sleep(time.Second * 2)
			continue
		}
	}

	// Removing the metadata disk node last writes the bitmaps of the volume into its image.
	// A disk without bitmaps, such as a shared volume, has no metadata disk node.
	nodeNames, err := monitor.QueryNamedBlockNodes()
	if err != nil {
		return err
	}

	if !slices.Contains(nodeNames, metadataDiskNodeName(deviceName)) {
		return nil
	}

	err = monitor.RemoveBlockDevice(metadataDiskNodeName(deviceName))
	if err != nil {
		return err
	}

	err = monitor.RemoveFDFromFDSet(metadataDiskNodeName(deviceName))
	if err != nil {
		return err
	}

	return nil
}

// deviceAttachNIC live attaches a NIC device to the instance.
func (d *qemu) deviceAttachNIC(netIF []deviceConfig.RunConfigItem) error {
	devName := ""
	for _, dev := range netIF {
		if dev.Key == "link" {
			devName = dev.Value
			break
		}
	}

	if devName == "" {
		return errors.New("Device did not provide a link property to use")
	}

	_, qemuBus, err := d.qemuArchConfig(d.architecture)
	if err != nil {
		return err
	}

	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	monHook, err := d.addNetDevConfig(qemuBus, d.busAllocatePCIeHotplug, nil, netIF, nil)
	if err != nil {
		return err
	}

	err = monHook(monitor)
	if err != nil {
		return fmt.Errorf("Failed setting up device via monitor: %w", err)
	}

	return nil
}

// deviceAttachPCI live attaches a generic PCI device to the instance.
func (d *qemu) deviceAttachPCI(pciConfig []deviceConfig.RunConfigItem) error {
	_, qemuBus, err := d.qemuArchConfig(d.architecture)
	if err != nil {
		return err
	}

	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	monHook, err := d.addPCIDevConfig(qemuBus, d.busAllocatePCIeHotplug, pciConfig)
	if err != nil {
		return err
	}

	err = monHook(monitor)
	if err != nil {
		return fmt.Errorf("Failed setting up device via monitor: %w", err)
	}

	return nil
}

// deviceStop loads a new device and calls its Stop() function.
func (d *qemu) deviceStop(dev device.Device, instanceRunning bool, _ string) error {
	configCopy := dev.Config()
	l := d.logger.AddContext(logger.Ctx{"device": dev.Name(), "type": configCopy["type"]})
	l.Debug("Stopping device")

	if instanceRunning && !dev.CanHotPlug() {
		return errors.New("Device cannot be stopped when instance is running")
	}

	runConf, err := dev.Stop()
	if err != nil {
		return err
	}

	if instanceRunning {
		// Detach NIC from running instance.
		if configCopy["type"] == "nic" {
			for _, usbDev := range runConf.USBDevice {
				err = d.deviceDetachUSB(usbDev)
				if err != nil {
					return err
				}
			}

			err = d.deviceDetachNIC(dev.Name())
			if err != nil {
				return err
			}
		}

		// Detach USB from running instance.
		if configCopy["type"] == "usb" && runConf != nil {
			for _, usbDev := range runConf.USBDevice {
				err = d.deviceDetachUSB(usbDev)
				if err != nil {
					return err
				}
			}
		}

		// Detach disk from running instance.
		if configCopy["type"] == "disk" {
			if configCopy["path"] != "" {
				err = d.deviceDetachPath(dev.Name())
				if err != nil {
					return err
				}
			} else {
				err = d.deviceDetachBlockDevice(dev.Name(), configCopy)
				if err != nil {
					return err
				}
			}
		}

		// Detach generic PCI device from running instance.
		if configCopy["type"] == "pci" {
			err = d.deviceDetachPCI(dev.Name())
			if err != nil {
				return err
			}
		}
	}

	if runConf != nil {
		// Run post stop hooks irrespective of run state of instance.
		err = d.runHooks(runConf.PostHooks)
		if err != nil {
			return err
		}
	}

	return nil
}

// deviceDetachNIC detaches a NIC device from a running instance.
func (d *qemu) deviceDetachNIC(deviceName string) error {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	escapedDeviceName := filesystem.PathNameEncode(deviceName)
	deviceID := qemuDeviceIDPrefix + escapedDeviceName
	netDevID := qemuDeviceNamePrefix + escapedDeviceName

	// Request removal of device.
	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return fmt.Errorf("Failed removing NIC device: %w", err)
	}

	err = monitor.RemoveNIC(netDevID)
	if err != nil {
		return err
	}

	_, qemuBus, err := d.qemuArchConfig(d.architecture)
	if err != nil {
		return err
	}

	if slices.Contains([]string{"pcie", "pci"}, qemuBus) {
		// Wait until the device is actually removed (or we timeout waiting).
		waitDuration := time.Second * 10
		waitUntil := time.Now().Add(waitDuration)
		for {
			devExists, err := monitor.CheckPCIDevice(deviceID)
			if err != nil {
				return fmt.Errorf("Failed getting PCI devices to check for NIC detach: %w", err)
			}

			if !devExists {
				break
			}

			if time.Now().After(waitUntil) {
				return fmt.Errorf("Failed detaching NIC after %v", waitDuration)
			}

			d.logger.Debug("Waiting for NIC device to be detached", logger.Ctx{"device": deviceName})
			time.Sleep(time.Second * 2)
		}
	}

	return nil
}

// deviceDetachPCI detaches a generic PCI device from a running instance.
func (d *qemu) deviceDetachPCI(deviceName string) error {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	escapedDeviceName := filesystem.PathNameEncode(deviceName)
	deviceID := qemuDeviceIDPrefix + escapedDeviceName

	// Request removal of device.
	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return fmt.Errorf("Failed removing PCI device: %w", err)
	}

	_, qemuBus, err := d.qemuArchConfig(d.architecture)
	if err != nil {
		return err
	}

	if slices.Contains([]string{"pcie", "pci"}, qemuBus) {
		// Wait until the device is actually removed (or we timeout waiting).
		waitDuration := time.Second * 10
		waitUntil := time.Now().Add(waitDuration)
		for {
			devExists, err := monitor.CheckPCIDevice(deviceID)
			if err != nil {
				return fmt.Errorf("Failed getting PCI devices to check for detach: %w", err)
			}

			if !devExists {
				break
			}

			if time.Now().After(waitUntil) {
				return fmt.Errorf("Failed detaching PCI device after %v", waitDuration)
			}

			d.logger.Debug("Waiting for PCI device to be detached", logger.Ctx{"device": deviceName})
			time.Sleep(time.Second * 2)
		}
	}

	return nil
}

func (d *qemu) monitorPath() string {
	return filepath.Join(d.LogPath(), "qemu.monitor")
}

// openNvram opens the UEFI firmware variables file through the confined instance root.
// The nvram path is a symlink to a file inside the instance directory, resolving any other target fails.
// The caller must close the returned file.
func (d *qemu) openNvram(root *os.Root, flag int) (*os.File, error) {
	return filesystem.OpenRegularFileInRoot(root, filepath.Base(d.nvramPath()), flag, 0)
}

// chownNvram makes the UEFI firmware variables file writable by the unprivileged QEMU user.
// The file is opened through the confined instance root (the nvram path is a symlink to a file next to it)
// and the ownership and mode are changed through the file descriptor. A missing file is not an error.
func (d *qemu) chownNvram(root *os.Root) error {
	nvRAMFile, err := d.openNvram(root, os.O_RDONLY)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	defer func() { _ = nvRAMFile.Close() }()

	err = nvRAMFile.Chown(int(d.state.OS.UnprivUID), -1)
	if err != nil {
		return err
	}

	return nvRAMFile.Chmod(0600)
}

// nvramPath returns the path to the UEFI firmware variables file.
func (d *qemu) nvramPath() string {
	return filepath.Join(d.Path(), "qemu.nvram")
}

// nvramTargetName returns the bare file name the NVRAM path resolves to, read through the confined root.
// If the NVRAM path is a regular file (older LXD versions) its own name is returned.
func (d *qemu) nvramTargetName(root *os.Root) (string, error) {
	nvramName := filepath.Base(d.nvramPath())

	target, err := root.Readlink(nvramName)
	if err != nil {
		// EINVAL means the path is not a symlink (older LXD copied the template directly).
		if errors.Is(err, unix.EINVAL) {
			return nvramName, nil
		}

		return "", fmt.Errorf("Failed reading NVRAM symlink: %w", err)
	}

	if target != filepath.Base(target) {
		return "", fmt.Errorf("Invalid NVRAM symlink target %q", target)
	}

	return target, nil
}

// UEFIVars reads UEFI Variables for instance.
func (d *qemu) UEFIVars() (*api.InstanceUEFIVars, error) {
	if !d.architectureSupportsUEFI(d.architecture) {
		return nil, errors.New("UEFI is not supported for this instance architecture")
	}

	bootMode := d.effectiveBootMode()
	if bootMode == instancetype.BootModeBIOS {
		return nil, errors.New("UEFI is disabled when BIOS boot mode is active")
	}

	// The NVRAM file lives on the instance's config volume which is not mounted while the instance is stopped.
	if !d.IsRunning() {
		_, err := d.mount()
		if err != nil {
			return nil, err
		}

		defer func() { _ = d.unmount() }()
	}

	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	nvramName := filepath.Base(d.nvramPath())

	// Initialise the NVRAM file if it doesn't exist so we return the default variables.
	_, err = instanceRoot.Stat(nvramName)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("Failed checking NVRAM file: %w", err)
		}

		// Ensure that a VM start or update isn't in progress.
		instOp, err := d.LockExclusive()
		if err != nil {
			return nil, fmt.Errorf("Failed getting exclusive access instance: %w", err)
		}

		// Re-check under lock to avoid racing with another goroutine.
		_, err = instanceRoot.Stat(nvramName)
		if errors.Is(err, fs.ErrNotExist) {
			err = d.setupNvram(instanceRoot)
			if err != nil {
				instOp.Done(err)
				return nil, fmt.Errorf("Failed setting up NVRAM: %w", err)
			}
		}

		instOp.Done(nil)
	}

	// Open the NVRAM file through the confined instance root so a symlink cannot escape the instance path.
	nvramFile, err := d.openNvram(instanceRoot, os.O_RDONLY)
	if err != nil {
		return nil, fmt.Errorf("Failed opening NVRAM file: %w", err)
	}

	defer func() { _ = nvramFile.Close() }()

	instanceUEFI, err := uefi.UEFIVars(d.state.OS, nvramFile)
	if err != nil {
		return nil, err
	}

	return instanceUEFI, nil
}

// UEFIVarsUpdate updates UEFI Variables for instance.
func (d *qemu) UEFIVarsUpdate(newUEFIVarsSet api.InstanceUEFIVars) error {
	if d.IsRunning() {
		return errors.New("UEFI variables editing is allowed for stopped VM instances only")
	}

	if !d.architectureSupportsUEFI(d.architecture) {
		return errors.New("UEFI is not supported for this instance architecture")
	}

	bootMode := d.effectiveBootMode()
	if bootMode == instancetype.BootModeBIOS {
		return errors.New("UEFI is disabled when BIOS boot mode is active")
	}

	// The NVRAM file lives on the instance's config volume which is not mounted while the instance is stopped.
	_, err := d.mount()
	if err != nil {
		return err
	}

	defer func() { _ = d.unmount() }()

	// Open the NVRAM file through the confined instance root so a symlink cannot escape the instance path.
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return err
	}

	defer func() { _ = instanceRoot.Close() }()

	nvramFile, err := d.openNvram(instanceRoot, os.O_WRONLY)
	if err != nil {
		return fmt.Errorf("Failed opening NVRAM file: %w", err)
	}

	defer func() { _ = nvramFile.Close() }()

	err = uefi.UEFIVarsUpdate(d.state.OS, newUEFIVarsSet, nvramFile)
	if err != nil {
		return err
	}

	return nil
}

func (d *qemu) consolePath() string {
	return filepath.Join(d.LogPath(), "qemu.console")
}

func (d *qemu) spicePath() string {
	return filepath.Join(d.LogPath(), "qemu.spice")
}

func (d *qemu) spiceCmdlineConfig() string {
	return "unix=on,disable-ticketing=on,addr=" + d.spicePath()
}

// lxdAgentSourcePath returns the resolved path to the host lxd-agent binary, or an empty
// string if it is not installed (the VM then starts without an up-to-date agent).
func (d *qemu) lxdAgentSourcePath() (string, error) {
	srcPath, err := exec.LookPath("lxd-agent")
	if err != nil {
		return "", nil
	}

	return filepath.EvalSymlinks(srcPath)
}

// generateConfigShare generates the config share directory that will be exported to the VM via
// a 9P share. Due to the unknown size of templates inside the images this directory is created
// inside the VM's config volume so that it can be restricted by quota.
// Requires the instance be mounted before calling this function.
func (d *qemu) generateConfigShare(lxdAgentSrcPath string) error {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return err
	}

	defer func() { _ = instanceRoot.Close() }()

	// Create config drive dir if doesn't exist, if it does exist, leave it around so we don't regenerate all
	// files causing unnecessary config drive snapshot usage.
	// All following operations are confined to this directory, symlinks leaving the instance directory are rejected.
	configRoot, err := d.OpenConfig()
	if err != nil {
		return fmt.Errorf("Failed opening config drive directory: %w", err)
	}

	defer func() { _ = configRoot.Close() }()

	// Keep only a placeholder here; the real binary is bind-mounted over it in start() so it
	// never occupies the quota'd config volume. Only touch it when a host agent exists to mount
	// later, else leave any existing binary in place.
	if lxdAgentSrcPath == "" {
		d.logger.Warn("lxd-agent not found, skipping its inclusion in the VM config drive")
	} else {
		// O_TRUNC reclaims the space used by a full binary copied by an older LXD version.
		f, err := filesystem.OpenRegularFileInRoot(configRoot, "lxd-agent", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0500)
		if err != nil {
			return fmt.Errorf("Failed creating lxd-agent placeholder: %w", err)
		}

		_ = f.Close()
	}

	agentCert, agentKey, clientCert, _, err := d.generateAgentCert()
	if err != nil {
		return err
	}

	err = filesystem.WriteRegularFileInRoot(configRoot, "server.crt", []byte(clientCert), 0400)
	if err != nil {
		return err
	}

	err = filesystem.WriteRegularFileInRoot(configRoot, "agent.crt", []byte(agentCert), 0400)
	if err != nil {
		return err
	}

	err = filesystem.WriteRegularFileInRoot(configRoot, "agent.key", []byte(agentKey), 0400)
	if err != nil {
		return err
	}

	// Systemd units.
	systemdRoot, err := filesystem.OpenOrCreateDirInRoot(configRoot, "systemd", 0500)
	if err != nil {
		return err
	}

	defer func() { _ = systemdRoot.Close() }()

	lxdAgentServiceUnit := `# Systemd unit for lxd-agent. It ensures the lxd-agent is copied from the shared filesystem before
# it is started. The service is triggered dynamically when the lxd-agent-generator is run inside a
# LXD VM, rather than being enabled at boot.
[Unit]
Description=LXD - agent
Documentation=https://canonical.com/lxd/docs/latest/
Before=multi-user.target cloud-init-local.service shutdown.target umount.target
After=local-fs.target systemd-journald.socket
Conflicts=shutdown.target
DefaultDependencies=no

# Containers see their host's DMI information, so the generator may add
# lxd-agent.service to the boot transaction if the container's host is a LXD VM
# with systemd older than 251. Prevent this by requiring a VM (systemd 244+).
ConditionVirtualization=vm

[Service]
Type=notify
RuntimeDirectory=lxd_agent
WorkingDirectory=-/run/lxd_agent
ExecStartPre=/usr/lib/systemd/lxd-agent-setup
ExecStart=/run/lxd_agent/lxd-agent
Restart=on-failure
RestartSec=5s
StartLimitInterval=60
StartLimitBurst=10
`

	// Service units are meant to be world-readable. Trying to restrict access
	// is ineffective as there are other means to access their content. This is
	// not an issue as the lxd-agent.service unit doesn't contain any sensitive
	// information.
	err = filesystem.WriteRegularFileInRoot(systemdRoot, "lxd-agent.service", []byte(lxdAgentServiceUnit), 0644)
	if err != nil {
		return err
	}

	// Setup script for lxd-agent that is executed by the lxd-agent systemd unit before lxd-agent is started.
	// The script sets up a temporary mount point, copies data from the mount (including lxd-agent binary),
	// and then unmounts it. It also ensures appropriate permissions for the LXD agent's runtime directory.
	lxdAgentSetupScript := `#!/bin/sh
set -eu
PREFIX="/run/lxd_agent"

# Functions.
mount_virtiofs() {
    mount -t virtiofs config "${PREFIX}/.mnt" -o ro >/dev/null 2>&1
}

mount_9p() {
    modprobe 9pnet_virtio >/dev/null 2>&1 || true
    mount -t 9p config "${PREFIX}/.mnt" -o ro,access=0,trans=virtio,size=1048576 >/dev/null 2>&1
}

fail() {
    umount -l "${PREFIX}" >/dev/null 2>&1 || true
    rmdir "${PREFIX}" >/dev/null 2>&1 || true
    echo "${1}"
    exit 1
}

# Setup the mount target.
umount -l "${PREFIX}" >/dev/null 2>&1 || true
mkdir -p "${PREFIX}"
mount -t tmpfs tmpfs "${PREFIX}" -o mode=0700,nodev,nosuid,noatime,size=50M
mkdir -p "${PREFIX}/.mnt"

# Try virtiofs first.
mount_virtiofs || mount_9p || fail "Could not mount virtiofs or 9p, failing."

# Copy the data.
cp -Ra --no-preserve=ownership "${PREFIX}/.mnt/"* "${PREFIX}"

# Unmount the temporary mount.
umount "${PREFIX}/.mnt"
rmdir "${PREFIX}/.mnt"

# Attempt to restore SELinux labels.
restorecon -R "${PREFIX}" >/dev/null 2>&1 || true
`

	err = filesystem.WriteRegularFileInRoot(systemdRoot, "lxd-agent-setup", []byte(lxdAgentSetupScript), 0500)
	if err != nil {
		return err
	}

	// The `lxd-agent.service` unit needs to only start when executing inside a LXD VM.
	// To achieve this, we use a systemd generator that checks for LXD-specific
	// DMI information and only adds the `lxd-agent.service` to the boot
	// transaction if it is running inside a LXD VM. However, some architectures
	// (like s390x) do not support DMI, so udev rules are used to trigger
	// the `lxd-agent.service` when either of the virtio ports is detected.
	// Udev rules are deployed unconditionally as a fallback for all architectures.
	udevRoot, err := filesystem.OpenOrCreateDirInRoot(configRoot, "udev", 0500)
	if err != nil {
		return err
	}

	defer func() { _ = udevRoot.Close() }()

	// udev conditions are evaluated sequentially so the order matters.
	// The SUBSYSTEM is part of the event so it is the cheapest check to perform.
	// The ATTR{name} requires a file read under `/sys`, so it should come last.

	// Udev rules to start the lxd-agent.service when QEMU serial devices (virtio-ports) appear.
	lxdAgentRules := `# This rule acts as the primary trigger for architectures without DMI
# (where the systemd generator is skipped). On architectures with DMI, this
# rule will also fire, but systemd will safely deduplicate the start request.
SUBSYSTEM=="virtio-ports", \
ATTR{name}=="com.canonical.lxd|org.linuxcontainers.lxd", \
TAG+="systemd", \
ENV{SYSTEMD_WANTS}+="lxd-agent.service"
`

	err = filesystem.WriteRegularFileInRoot(udevRoot, "99-lxd-agent.rules", []byte(lxdAgentRules), 0400)
	if err != nil {
		return err
	}

	// system generator to start the lxd-agent.service when LXD VMs are detected via DMI `board_name`.
	lxdAgentGenerator := `#!/bin/sh

# $1 = normal, $2 = early, $3 = late
OUT_DIR="${2}"
UNIT_NAME="lxd-agent.service"
SOURCE_UNIT="/usr/lib/systemd/system/${UNIT_NAME}"
TARGET_DIR="${OUT_DIR}/multi-user.target.wants"

# SYSTEMD_VIRTUALIZATION was added in version 251
[ "${SYSTEMD_VIRTUALIZATION:-vm:kvm}" = "vm:kvm" ] || exit 0

# In a LXD VM, the board name is set to "LXD"
f="/sys/class/dmi/id/board_name"
[ -r "${f}" ] || exit 0

read -r board_name < "${f}" || true
if [ "${board_name}" = "LXD" ]; then
  [ -d "${TARGET_DIR}" ] || mkdir -p "${TARGET_DIR}"
  ln -sf "${SOURCE_UNIT}" "${TARGET_DIR}/${UNIT_NAME}"
fi
`

	// System generators need to be executable as they are executed directly by systemd to determine which units to enable.
	err = filesystem.WriteRegularFileInRoot(systemdRoot, "lxd-agent-generator", []byte(lxdAgentGenerator), 0500)
	if err != nil {
		return err
	}

	// Install script for manual installs.
	lxdConfigShareInstall := `#!/bin/sh
if [ ! -e "systemd" ] || [ ! -e "lxd-agent" ]; then
    echo "This script must be run from within the config mount"
    exit 1
fi

# systemd systems always have /run/systemd/system/ created on boot.
if [ ! -d "/run/systemd/system/" ]; then
    echo "This script only works on systemd systems"
    exit 1
fi

for path in "/usr/lib/systemd" "/lib/systemd"; do
    [ -d "${path}/system" ] || continue
    LIB_SYSTEMD="${path}"
    break
done

if [ ! -d "${LIB_SYSTEMD:-}" ]; then
    echo "Could not find path to systemd"
    exit 1
fi

for path in "/usr/lib/udev" "/lib/udev"; do
    [ -d "${path}/rules.d/" ] || continue
    LIB_UDEV="${path}"
    break
done

if [ ! -d "${LIB_UDEV:-}" ]; then
    echo "Could not find path to udev"
    exit 1
fi

# Cleanup former units.
rm -f "${LIB_SYSTEMD}/system/lxd-agent-9p.service" \
    "${LIB_SYSTEMD}/system/lxd-agent-virtiofs.service" \
    /usr/lib/udev/rules.d/99-lxd-agent.rules \
    /lib/udev/rules.d/99-lxd-agent.rules \
    /etc/systemd/system/multi-user.target.wants/lxd-agent-9p.service \
    /etc/systemd/system/multi-user.target.wants/lxd-agent-virtiofs.service \
    /etc/systemd/system/multi-user.target.wants/lxd-agent.service

# Install the units.
if [ -e udev/99-lxd-agent.rules ]; then
  cp udev/99-lxd-agent.rules "${LIB_UDEV}/rules.d/"
fi
cp systemd/lxd-agent-setup "${LIB_SYSTEMD}/"
cp systemd/lxd-agent.service "${LIB_SYSTEMD}/system/"
mkdir -p "${LIB_SYSTEMD}/system-generators"
cp systemd/lxd-agent-generator "${LIB_SYSTEMD}/system-generators/"

# Adapt paths for systemd's lib location if needed.
if [ "/usr/lib/systemd" != "${LIB_SYSTEMD}" ]; then
    sed -i "s|/usr/lib/systemd|${LIB_SYSTEMD}|g" "${LIB_SYSTEMD}/system/lxd-agent.service" "${LIB_SYSTEMD}/system-generators/lxd-agent-generator"
fi

systemctl daemon-reload

# SELinux handling.
if getenforce >/dev/null 2>&1; then
    semanage fcontext -a -t bin_t /var/run/lxd_agent/lxd-agent
fi

echo ""
echo "LXD agent has been installed, reboot to confirm setup."
echo "To start it now, unmount this filesystem and run: systemctl start lxd-agent"
`

	err = filesystem.WriteRegularFileInRoot(configRoot, "install.sh", []byte(lxdConfigShareInstall), 0700)
	if err != nil {
		return err
	}

	// Templated files.
	// Clear path and recreate.
	err = configRoot.RemoveAll("files")
	if err != nil {
		return err
	}

	templateFilesRoot, err := filesystem.OpenOrCreateDirInRoot(configRoot, "files", 0500)
	if err != nil {
		return err
	}

	defer func() { _ = templateFilesRoot.Close() }()

	// Template anything that needs templating.
	key := "volatile.apply_template"
	if d.localConfig[key] != "" {
		// Run any template that needs running.
		err = d.templateApplyNow(instance.TemplateTrigger(d.localConfig[key]), templateFilesRoot)
		if err != nil {
			return fmt.Errorf("Failed applying template: %w", err)
		}

		err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Remove the volatile key from the DB.
			return tx.DeleteInstanceConfigKey(ctx, int64(d.id), key)
		})
		if err != nil {
			return err
		}
	}

	err = d.templateApplyNow("start", templateFilesRoot)
	if err != nil {
		return fmt.Errorf("Failed applying template: %w", err)
	}

	// Copy the template metadata itself too.
	metadataFile, err := filesystem.OpenRegularFileNoFollowInRoot(instanceRoot, "metadata.yaml")
	if err == nil {
		defer func() { _ = metadataFile.Close() }()

		err = filesystem.CopyToRegularFileInRoot(templateFilesRoot, "metadata.yaml", metadataFile, 0644)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// Clear NICConfigDir to ensure that no leftover configuration is erroneously applied by the agent.
	err = configRoot.RemoveAll(deviceConfig.NICConfigDir)
	if err != nil {
		return err
	}

	err = configRoot.Mkdir(deviceConfig.NICConfigDir, 0500)
	if err != nil {
		return err
	}

	// Writing the connection info the config drive allows the lxd-agent to start devlxd very
	// early. This is important for systemd services which want or require /dev/lxd/sock.
	connInfo, err := d.getAgentConnectionInfo()
	if err != nil {
		return err
	}

	if connInfo != nil {
		err = d.saveConnectionInfo(connInfo)
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *qemu) templateApplyNow(trigger instance.TemplateTrigger, outputRoot *os.Root) error {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return err
	}

	defer func() { _ = instanceRoot.Close() }()

	metadataFile, err := filesystem.OpenRegularFileNoFollowInRoot(instanceRoot, "metadata.yaml")
	if err != nil {
		// If there's no metadata, just return.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	defer func() { _ = metadataFile.Close() }()

	metadata, err := ParseImageMetadataFile(metadataFile)
	if err != nil {
		return fmt.Errorf("Failed reading metadata: %w", err)
	}

	// Figure out the instance architecture.
	arch, err := osarch.ArchitectureName(d.architecture)
	if err != nil {
		arch, err = osarch.ArchitectureName(d.state.OS.Architectures[0])
		if err != nil {
			return fmt.Errorf("Failed detecting system architecture: %w", err)
		}
	}

	// Generate the instance metadata.
	instanceMeta := make(map[string]string)
	instanceMeta["name"] = d.name
	instanceMeta["type"] = "virtual-machine"
	instanceMeta["architecture"] = arch

	if d.ephemeral {
		instanceMeta["ephemeral"] = "true"
	} else {
		instanceMeta["ephemeral"] = "false"
	}

	templatesRoot, err := d.OpenTemplates()
	if err != nil {
		return err
	}

	defer func() { _ = templatesRoot.Close() }()

	// Go through the templates.
	for tplPath, tpl := range metadata.Templates {
		err = func(tplPath string, tpl *api.ImageMetadataTemplate) error {
			var w *os.File

			// Check if the template should be applied now.
			found := slices.Contains(tpl.When, string(trigger))

			if !found {
				return nil
			}

			// Create the file itself. The confined *os.Root prevents the target
			// path from escaping the output directory.
			relPath := filepath.Clean(tpl.Template + ".out")

			w, err = filesystem.OpenRegularFileInRoot(outputRoot, relPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
			if err != nil {
				return fmt.Errorf("Failed creating template file %q: %w", tpl.Template, err)
			}

			defer func() { _ = w.Close() }()

			// Fix ownership and mode.
			err = w.Chmod(0644)
			if err != nil {
				return err
			}

			// Read the template.
			tplString, err := filesystem.ReadRegularFileNoFollowInRoot(templatesRoot, tpl.Template)
			if err != nil {
				return fmt.Errorf("Failed reading template file: %w", err)
			}

			configGet := func(confKey, confDefault *pongo2.Value) *pongo2.Value {
				val, ok := d.expandedConfig[confKey.String()]
				if !ok {
					return confDefault
				}

				return pongo2.AsValue(strings.TrimRight(val, "\r\n"))
			}

			// Render the template.
			err = shared.RenderTemplateFile(w, string(tplString), pongo2.Context{
				"trigger":    trigger,
				"path":       tplPath,
				"instance":   instanceMeta,
				"container":  instanceMeta, // FIXME: remove once most images have moved away.
				"config":     d.expandedConfig,
				"devices":    d.expandedDevices,
				"properties": tpl.Properties,
				"config_get": configGet,
			})
			if err != nil {
				return fmt.Errorf("Failed rendering template: %w", err)
			}

			return w.Close()
		}(tplPath, tpl)
		if err != nil {
			return err
		}
	}

	return nil
}

// deviceBootPriorities returns a map keyed on device name containing the boot index to use.
// Qemu tries to boot devices in order of boot index (lowest first).
func (d *qemu) deviceBootPriorities(base int) (map[string]int, error) {
	type devicePrios struct {
		Name     string
		BootPrio uint32
	}

	devices := []devicePrios{}

	for _, dev := range d.expandedDevices.Filter(filters.Or(filters.IsDisk, filters.IsNIC)).Sorted() {
		bootPrio := uint32(0) // Default to lowest priority.
		if dev.Config["boot.priority"] != "" {
			prio, err := strconv.ParseInt(dev.Config["boot.priority"], 10, 32)
			if err != nil {
				return nil, fmt.Errorf("Invalid boot.priority for device %q: %w", dev.Name, err)
			}

			bootPrio = uint32(prio)
		} else if dev.Config["path"] == "/" {
			bootPrio = 1 // Set boot priority of root disk higher than any device without a boot prio.
		}

		devices = append(devices, devicePrios{Name: dev.Name, BootPrio: bootPrio})
	}

	// Sort devices by priority (use SliceStable so that devices with the same boot priority stay in the same
	// order each boot based on the device order provided by the d.expandedDevices.Sorted() function).
	// This is important because as well as providing a predicable boot index order, the boot index number can
	// also be used for other properties (such as disk SCSI ID) which can result in it being given different
	// device names inside the guest based on the device order.
	sort.SliceStable(devices, func(i, j int) bool { return devices[i].BootPrio > devices[j].BootPrio })

	sortedDevs := make(map[string]int, len(devices))
	for bootIndex, dev := range devices {
		sortedDevs[dev.Name] = bootIndex + base
	}

	return sortedDevs, nil
}

// generateQemuConfigFile writes the qemu config file and returns its location.
// It writes the config file inside the VM's log path.
func (d *qemu) generateQemuConfigFile(cpuInfo *cpuTopology, maxCPUs int, mountInfo *storagePools.MountInfo, busName string, vsockFD int, devConfs []*deviceConfig.RunConfig, fdFiles *[]*os.File) (string, []monitorHook, error) {
	var monHooks []monitorHook

	cfg := qemuBase(&qemuBaseOpts{d.Architecture()})

	err := d.addCPUMemoryConfig(&cfg, cpuInfo, maxCPUs)
	if err != nil {
		return "", nil, err
	}

	// Parse raw.qemu.
	rawOptions := []string{}
	if d.expandedConfig["raw.qemu"] != "" {
		rawOptions, err = shellquote.Split(d.expandedConfig["raw.qemu"])
		if err != nil {
			return "", nil, err
		}
	}

	// Allow disabling the UEFI firmware.
	if slices.Contains(rawOptions, "-bios") || slices.Contains(rawOptions, "-kernel") {
		d.logger.Warn("Starting VM without default firmware (-bios or -kernel in raw.qemu)")
	} else if d.architectureSupportsUEFI(d.architecture) {
		// Open the UEFI NVRAM file and pass it via file descriptor to QEMU.
		// This is so the QEMU process can still read/write the file after it has dropped its user privs.
		instanceRoot, err := d.OpenRoot()
		if err != nil {
			return "", nil, err
		}

		nvRAMFile, err := d.openNvram(instanceRoot, os.O_RDONLY)
		_ = instanceRoot.Close()
		if err != nil {
			return "", nil, fmt.Errorf("Failed opening NVRAM file: %w", err)
		}

		// Determine expected firmware.
		var firmwares []edk2.FirmwarePair
		bootMode := d.effectiveBootMode()
		switch bootMode {
		case instancetype.BootModeBIOS:
			firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.CSM)
		case instancetype.BootModeUEFISecureBoot:
			firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.SECUREBOOT)
		default:
			firmwares = edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.GENERIC)
		}

		var efiCode string
		for _, firmware := range firmwares {
			if shared.PathExists(filepath.Join(d.Path(), filepath.Base(firmware.Vars))) {
				efiCode = firmware.Code
				break
			}
		}

		if efiCode == "" {
			return "", nil, fmt.Errorf("Cannot locate matching VM firmware: %+v", firmwares)
		}

		// Use debug version of firmware when boot.debug_edk2 is set.
		// The debug firmware path is derived by inserting ".debug" before the ".fd" extension.
		// An error is returned if the debug firmware file does not exist.
		if shared.IsTrue(d.expandedConfig["boot.debug_edk2"]) && strings.HasSuffix(efiCode, ".fd") {
			debugCode := strings.TrimSuffix(efiCode, ".fd") + ".debug.fd"
			if !shared.PathExists(debugCode) {
				return "", nil, fmt.Errorf("Cannot find debug firmware %q", debugCode)
			}

			efiCode = debugCode
		}

		driveFirmwareOpts := qemuDriveFirmwareOpts{
			roPath:    efiCode,
			nvramPath: fmt.Sprintf("/dev/fd/%d", d.addFileDescriptor(fdFiles, nvRAMFile)),
		}

		// Set firmware path for apparmor profile.
		d.firmwarePath = driveFirmwareOpts.roPath

		cfg = append(cfg, qemuDriveFirmware(&driveFirmwareOpts)...)
	}

	// QMP socket.
	cfg = append(cfg, qemuControlSocket(&qemuControlSocketOpts{d.monitorPath()})...)

	// Console output.
	cfg = append(cfg, qemuConsole(&qemuConsoleOpts{d.consolePath()})...)

	// Setup the bus allocator.
	bus := qemuNewBus(busName, &cfg)

	// Now add the fixed set of devices. The multi-function groups used for these fixed internal devices are
	// specifically chosen to ensure that we consume exactly 4 PCI bus ports (on PCIe bus). This ensures that
	// the first user device NIC added will use the 5th PCI bus port and will be consistently named enp5s0
	// on PCIe (which we need to maintain compatibility with network configuration in our existing VM images).
	// It's also meant to group all low-bandwidth internal devices onto a single address. PCIe bus allows a
	// total of 256 devices, but this assumes 32 chassis * 8 function. By using VFs for the internal fixed
	// devices we avoid consuming a chassis for each one. See also the qemuPCIDeviceIDStart constant.
	devBus, devAddr, multi := bus.allocate(busFunctionGroupGeneric)
	balloonOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	cfg = append(cfg, qemuBalloon(&balloonOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	rngOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	cfg = append(cfg, qemuRNG(&rngOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	keyboardOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	cfg = append(cfg, qemuKeyboard(&keyboardOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	tabletOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	cfg = append(cfg, qemuTablet(&tabletOpts)...)

	// Existing vsock ID from volatile.
	vsockID, err := d.getVsockID()
	if err != nil {
		return "", nil, err
	}

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	vsockOpts := qemuVsockOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		vsockFD: vsockFD,
		vsockID: vsockID,
	}

	cfg = append(cfg, qemuVsock(&vsockOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	serialOpts := qemuSerialOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		charDevName:      qemuSerialChardevName,
		ringbufSizeBytes: qmp.RingbufSize,
	}

	cfg = append(cfg, qemuSerial(&serialOpts)...)

	// s390x doesn't really have USB.
	if d.architecture != osarch.ARCH_64BIT_S390_BIG_ENDIAN {
		devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
		usbOpts := qemuUSBOpts{
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
			ports:         qemuSparseUSBPorts,
		}

		cfg = append(cfg, qemuUSB(&usbOpts)...)
	}

	// Allocate a regular entry to keep things aligned normally (avoid NICs getting a different name).
	devBus, devAddr, multi = bus.allocate(busFunctionGroupNone)
	bootMode := d.effectiveBootMode()
	if bootMode == instancetype.BootModeBIOS {
		// Allocate a direct entry so the SCSI controller can be seen by seabios.
		devBus, devAddr, multi = bus.allocateDirect()
	}

	scsiOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	cfg = append(cfg, qemuSCSI(&scsiOpts)...)

	// Always export the config directory as a 9p config drive, in case the host or VM guest doesn't support
	// virtio-fs.
	devBus, devAddr, multi = bus.allocate(busFunctionGroupConfig)
	driveConfig9pOpts := qemuDriveConfigOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		protocol: "9p",
		path:     d.configDriveMountPath(),
	}

	cfg = append(cfg, qemuDriveConfig(&driveConfig9pOpts)...)

	// If virtiofsd is running for the config directory then export the config drive via virtio-fs.
	// This is used by the lxd-agent in preference to 9p (due to its improved performance) and in scenarios
	// where 9p isn't available in the VM guest OS.
	configSockPath, _ := d.configVirtiofsdPaths()
	if shared.PathExists(configSockPath) {
		shortPath, err := d.shortenedFilePath(configSockPath, fdFiles)
		if err != nil {
			return "", nil, err
		}

		devBus, devAddr, multi = bus.allocate(busFunctionGroupConfig)
		driveConfigVirtioOpts := qemuDriveConfigOpts{
			dev: qemuDevOpts{
				busName:       bus.name,
				devBus:        devBus,
				devAddr:       devAddr,
				multifunction: multi,
			},
			protocol: "virtio-fs",
			path:     shortPath,
		}

		cfg = append(cfg, qemuDriveConfig(&driveConfigVirtioOpts)...)
	}

	// Allocate a regular entry to keep things aligned normally (avoid NICs getting a different name).
	devBus, devAddr, multi = bus.allocate(busFunctionGroupNone)
	bootMode = d.effectiveBootMode()
	if bootMode == instancetype.BootModeBIOS {
		// Allocate a direct entry so the GPU can be seen by seabios.
		devBus, devAddr, multi = bus.allocateDirect()
	}

	gpuOpts := qemuGpuOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		architecture: d.Architecture(),
	}

	cfg = append(cfg, qemuGPU(&gpuOpts)...)

	// If user has requested AMD SEV, check if supported and add to QEMU config.
	if shared.IsTrue(d.expandedConfig["security.sev"]) {
		sevOpts, err := d.setupSEV(fdFiles)
		if err != nil {
			return "", nil, err
		}

		if sevOpts != nil {
			for i := range cfg {
				if cfg[i].name == "machine" {
					cfg[i].entries = append(cfg[i].entries, cfgEntry{"memory-encryption", "sev0"})
					break
				}
			}

			cfg = append(cfg, qemuSEV(sevOpts)...)
		}
	}

	// Dynamic devices.
	base := 0
	if slices.Contains(rawOptions, "-kernel") {
		base = 1
	}

	bootIndexes, err := d.deviceBootPriorities(base)
	if err != nil {
		return "", nil, fmt.Errorf("Error calculating boot indexes: %w", err)
	}

	// Setup a bus allocator for use with generating QEMU pre-boot config file.
	volatileSet := make(map[string]string)
	if d.localConfig["volatile.bus.mode"] == "" && bus.name == "pcie" {
		volatileSet["volatile.bus.mode"] = qemuBusModePersistent // Enable persistent mode for PCIe bus.
	}

	lastBusName := ""                      // Use to detect when the main bus name changes from bus.allocate().
	lastBusNum := qemuPCIDeviceIDStart - 1 // Initialise to last built-in device bus number.
	usedSlots := 0                         // Calculate used PCI bus slots.

	// Get maximum allowed number of PCI/PCIe slots.
	pciSlotCountMax, err := d.getMaxPCISlotCount()
	if err != nil {
		return "", nil, fmt.Errorf("Failed getting PCI slot limit: %w", err)
	}

	// allocateBus allocates a device function and records its persistent bus order.
	allocateBus := func(deviceName string, group string, countSlot bool, sriov bool) (busName string, busAddress string, multifunction bool, err error) {
		if bus.name != "pci" && bus.name != "pcie" {
			return "", "", false, fmt.Errorf("Bus allocation not supported for bus type %q", bus.name)
		}

		if countSlot && usedSlots >= int(pciSlotCountMax) {
			return "", "", false, fmt.Errorf("PCI devices limit reached: used %d of %d slots; increase %s to allow more devices", usedSlots, pciSlotCountMax, "limits.max_bus_ports")
		}

		if sriov {
			busName, busAddress, multifunction = bus.allocateSRIOV(group)
		} else {
			busName, busAddress, multifunction = bus.allocate(group)
		}

		if busName != "" {
			d.logger.Debug("Plugging device into bus", logger.Ctx{"device": deviceName, "busType": bus.name, "bus": busName})

			if bus.name == "pcie" {
				if lastBusName != busName {
					lastBusName = busName
					lastBusNum++ // Increment bus number when bus name changes.
				}

				// Only PCIe supports hotplugging and needs to store the bus order number in volatile.
				// VFs share their PF's port, so only the PF reserves the bus number. Clear any
				// stale record from a device that used to be a VF.
				volatileKey := "volatile." + deviceName + busDeviceVolatileSuffix
				if countSlot {
					busNum := strings.TrimPrefix(busName, busDevicePortPrefix)
					if d.localConfig[volatileKey] != busNum {
						volatileSet[volatileKey] = busNum
					}
				} else if d.localConfig[volatileKey] != "" {
					volatileSet[volatileKey] = ""
				}
			}
		}

		if countSlot {
			usedSlots++
		}

		return busName, busAddress, multifunction, nil
	}

	// busAllocate allocates the next slot and records it into pending volatile for PCIe devices if needed.
	// This function should be called in the correct order to maintain a device's persistent bus order.
	busAllocate := func(deviceName string, enableMultifunction bool) (cleanup revert.Hook, busName string, busAddress string, multifunction bool, err error) {
		group := busFunctionGroupNone
		if enableMultifunction {
			group = "lxd_" + deviceName
		}

		busName, busAddress, multifunction, err = allocateBus(deviceName, group, true, false)
		return nil, busName, busAddress, multifunction, err
	}

	// busAllocateGroup allocates a function in a shared multi-function PCIe slot.
	// countSlot should be true only for the first function so the slot limit counts the slot once.
	busAllocateGroup := func(deviceName string, group string, countSlot bool) (busName string, busAddress string, multifunction bool, err error) {
		if bus.name != "pcie" {
			return "", "", false, errors.New("SR-IOV NICs require a PCIe machine type")
		}

		return allocateBus(deviceName, group, countSlot, true)
	}

	// Sort run configs by bus order (putting devices with no bus order after those with a bus order whilst
	// retaining their current ordering within those devices).
	slices.SortStableFunc(devConfs, func(a, b *deviceConfig.RunConfig) int {
		if a.BusNum == 0 && b.BusNum > 0 {
			return 1
		} else if a.BusNum > 0 && b.BusNum == 0 {
			return -1
		}

		return cmp.Compare(a.BusNum, b.BusNum)
	})

	// Identify SR-IOV p2p groups. VFs must be added to QEMU before their PF, so their monitor hooks
	// are emitted by the PF's loop iteration.
	sriovGroups, sriovVFsHandled, err := qemuSRIOVGroups(devConfs)
	if err != nil {
		return "", nil, err
	}

	// Number of spare hotplug ports to allocate.
	// Could go negative by the time its used (below) if there are gaps in the bus numbers.
	spareHotplugPorts := int(pciSlotCountMax)

	// These devices are sorted so that NICs are added first to ensure that the first NIC can use the 5th
	// PCIe bus port and will be consistently named enp5s0 for compatibility with network configuration in our
	// existing VM images. Even on non-PCIe busses having NICs first means that their names won't change when
	// other devices are added.
	for _, runConf := range devConfs {
		if bus.name == "pcie" && runConf.BusNum > lastBusNum {
			// If device has an existing persistent bus number that is higher than current number,
			// then allocate spare hotplug ports to fill any gap in the bus number sequence.
			// Decrement any allocated ports against the spare hotplug count so less are added at end.
			for i := lastBusNum + 1; i < runConf.BusNum; i++ {
				busName, _, _ := bus.allocate(busFunctionGroupNone)
				if lastBusName != busName {
					lastBusName = busName
					lastBusNum++        // Increment bus number when bus name changes.
					spareHotplugPorts-- // Reduce number of spare hotplug ports we add at end.
					d.logger.Debug("Allocating empty bus device", logger.Ctx{"bus": busName})
				}
			}
		}

		// Add drive devices.
		if len(runConf.Mounts) > 0 {
			for _, drive := range runConf.Mounts {
				var monHook monitorHook

				if drive.TargetPath == "/" {
					monHook, err = d.addRootDriveConfig(busAllocate, mountInfo, bootIndexes, drive)
				} else if drive.FSType == "virtiofs" {
					err = d.addDriveDirConfig(&cfg, bus.name, busAllocate, fdFiles, drive)
				} else {
					monHook, err = d.addDriveConfig(busAllocate, bootIndexes, drive)
				}

				if err != nil {
					return "", nil, fmt.Errorf("Failed setting up disk device %q: %w", drive.DevName, err)
				}

				if monHook != nil {
					monHooks = append(monHooks, monHook)
				}
			}
		}

		// Add network device.
		if len(runConf.NetworkInterface) > 0 {
			if !sriovVFsHandled[runConf] {
				group, isSRIOVPF := sriovGroups[runConf]
				if isSRIOVPF {
					sriovHooks, err := d.addSRIOVNetDevConfig(bus.name, busAllocate, busAllocateGroup, bootIndexes, group)
					if err != nil {
						return "", nil, err
					}

					monHooks = append(monHooks, sriovHooks...)
				} else {
					monHook, err := d.addNetDevConfig(bus.name, busAllocate, bootIndexes, runConf.NetworkInterface, nil)
					if err != nil {
						return "", nil, err
					}

					monHooks = append(monHooks, monHook)
				}
			}
		}

		// Add GPU device.
		if len(runConf.GPUDevice) > 0 {
			err = d.addGPUDevConfig(&cfg, bus.name, busAllocate, runConf.GPUDevice)
			if err != nil {
				return "", nil, err
			}
		}

		// Add PCI device.
		if len(runConf.PCIDevice) > 0 {
			monHook, err := d.addPCIDevConfig(bus.name, busAllocate, runConf.PCIDevice)
			if err != nil {
				return "", nil, err
			}

			monHooks = append(monHooks, monHook)
		}

		// Add USB devices.
		for _, usbDev := range runConf.USBDevice {
			monHook, err := d.addUSBDeviceConfig(usbDev)
			if err != nil {
				return "", nil, err
			}

			monHooks = append(monHooks, monHook)
		}

		// Add TPM device.
		if len(runConf.TPMDevice) > 0 {
			err = d.addTPMDeviceConfig(&cfg, runConf.TPMDevice, fdFiles)
			if err != nil {
				return "", nil, err
			}
		}
	}

	// Apply any volatile changes that need to be made.
	if len(volatileSet) > 0 {
		err = d.VolatileSet(volatileSet)
		if err != nil {
			return "", nil, err
		}
	}

	err = d.generateAgentMountsFile()
	if err != nil {
		return "", nil, fmt.Errorf("Failed generating agent mounts file: %w", err)
	}

	// VM generation ID is only available on x86.
	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		err = d.addVmgenDeviceConfig(&cfg, d.localConfig["volatile.uuid.generation"])
		if err != nil {
			return "", nil, err
		}
	}

	// Account for already used PCIe slots.
	spareHotplugPorts -= usedSlots

	// Allocate remaining empty PCIe slots for hotplug devices.
	for range spareHotplugPorts {
		busName, _, _ := bus.allocate(busFunctionGroupNone)
		d.logger.Debug("Allocating empty bus device", logger.Ctx{"bus": busName})
	}

	// process any user-specified overrides
	cfg = qemuRawCfgOverride(cfg, d.expandedConfig)
	// Write the config file to disk.
	sb := qemuStringifyCfg(cfg...)
	configPath := filepath.Join(d.LogPath(), "qemu.conf")
	return configPath, monHooks, os.WriteFile(configPath, []byte(sb.String()), 0640)
}

// addCPUMemoryConfig adds the qemu config required for setting the number of virtualised CPUs and memory.
// If sb is nil then no config is written.
func (d *qemu) addCPUMemoryConfig(cfg *[]cfgSection, cpuInfo *cpuTopology, maxCPUs int) error {
	cpuOpts := qemuCPUOpts{
		architecture:        d.architecture,
		cpuMaxCPUs:          maxCPUs,
		qemuMemObjectFormat: "indexed", // Supported by QEMU 6.0+
	}

	cpuPinning := false

	hostNodes := []uint64{}
	if cpuInfo.vcpus == nil {
		// If not pinning, default to exposing cores.
		// Only one CPU will be added here, as the others will be hotplugged during start.
		if d.architectureSupportsCPUHotplug() {
			cpuOpts.cpuCount = 1
			cpuOpts.cpuCores = 1
		} else {
			cpuOpts.cpuCount = cpuInfo.cores
			cpuOpts.cpuCores = cpuInfo.cores
		}

		cpuOpts.cpuSockets = 1
		cpuOpts.cpuThreads = 1
		hostNodes = []uint64{0}
	} else {
		cpuPinning = true

		// Figure out socket-id/core-id/thread-id for all vcpus.
		vcpuSocket := map[uint64]uint64{}
		vcpuCore := map[uint64]uint64{}
		vcpuThread := map[uint64]uint64{}
		vcpu := uint64(0)
		for i := range cpuInfo.sockets {
			for j := range cpuInfo.cores {
				for k := range cpuInfo.threads {
					vcpuSocket[vcpu] = uint64(i)
					vcpuCore[vcpu] = uint64(j)
					vcpuThread[vcpu] = uint64(k)
					vcpu++
				}
			}
		}

		// Prepare the NUMA map.
		//nolint:prealloc
		numa := []qemuNumaEntry{}
		//nolint:prealloc
		numaIDs := []uint64{}
		numaNode := uint64(0)

		// Iterate the host NUMA nodes in a stable order so the generated QEMU
		// config (node IDs, memory backends and vCPU mappings) stays consistent
		// across runs. cpuInfo.nodes is a map, whose iteration order is random.
		sortedHostNodes := slices.Sorted(maps.Keys(cpuInfo.nodes))
		for _, hostNode := range sortedHostNodes {
			entry := cpuInfo.nodes[hostNode]
			hostNodes = append(hostNodes, hostNode)

			numaIDs = append(numaIDs, numaNode)
			for _, vcpu := range entry {
				numa = append(numa, qemuNumaEntry{
					node:   numaNode,
					socket: vcpuSocket[vcpu],
					core:   vcpuCore[vcpu],
					thread: vcpuThread[vcpu],
				})
			}

			numaNode++
		}

		// Prepare context.
		cpuOpts.cpuCount = len(cpuInfo.vcpus)
		cpuOpts.cpuSockets = cpuInfo.sockets
		cpuOpts.cpuCores = cpuInfo.cores
		cpuOpts.cpuThreads = cpuInfo.threads
		cpuOpts.cpuNumaNodes = numaIDs
		cpuOpts.cpuNumaMapping = numa
		cpuOpts.cpuNumaHostNodes = hostNodes
	}

	// Configure memory limit.
	memSize := d.expandedConfig["limits.memory"]
	if memSize == "" {
		memSize = QEMUDefaultMemSize // Default if no memory limit specified.
	}

	memSizeBytes, err := parseMemoryStr(memSize)
	if err != nil {
		return fmt.Errorf("limits.memory invalid: %w", err)
	}

	cpuOpts.hugepages = ""
	if shared.IsTrue(d.expandedConfig["limits.memory.hugepages"]) {
		hugetlb, err := util.HugepagesPath()
		if err != nil {
			return err
		}

		cpuOpts.hugepages = hugetlb
	}

	// Determine per-node memory limit.
	memSizeMB := memSizeBytes / 1024 / 1024
	nodeMemory := memSizeMB
	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		// On x86_64 the memory is split across one backend per NUMA node.
		if len(hostNodes) == 0 {
			return errors.New("No NUMA nodes available for the requested CPUs")
		}

		nodeMemory = memSizeMB / int64(len(hostNodes))
	}

	cpuOpts.memory = nodeMemory

	if cfg != nil {
		*cfg = append(*cfg, qemuMemory(&qemuMemoryOpts{memSizeMB})...)
		*cfg = append(*cfg, qemuCPU(&cpuOpts, cpuPinning)...)
	}

	return nil
}

// addRootDriveConfig adds the qemu config required for adding the root drive.
func (d *qemu) addRootDriveConfig(busAllocate busAllocator, mountInfo *storagePools.MountInfo, bootIndexes map[string]int, rootDriveConf deviceConfig.MountEntryItem) (monitorHook, error) {
	if rootDriveConf.TargetPath != "/" {
		return nil, errors.New("Non-root drive config supplied")
	}

	devSource, isPath := mountInfo.DevSource.(deviceConfig.DevSourcePath)
	if !isPath {
		return nil, fmt.Errorf("Unhandled DevSource type %T", mountInfo.DevSource)
	}

	if !d.storagePool.Driver().Info().Remote && devSource.Path == "" {
		return nil, errors.New("No root disk path available from mount")
	}

	// Generate a new device config with the root device path expanded.
	driveConf := deviceConfig.MountEntryItem{
		DevName:    rootDriveConf.DevName,
		DevSource:  mountInfo.DevSource,
		Opts:       rootDriveConf.Opts,
		TargetPath: rootDriveConf.TargetPath,
		Limits:     rootDriveConf.Limits,
	}

	if d.storagePool.Driver().Info().Remote {
		vol := d.storagePool.GetVolume(storageDrivers.VolumeTypeVM, storageDrivers.ContentTypeBlock, project.Instance(d.project.Name, d.name), nil)

		if slices.Contains([]string{"ceph", "cephfs"}, d.storagePool.Driver().Info().Name) {
			config := d.storagePool.ToAPI().Config

			userName := config["ceph.user.name"]
			if userName == "" {
				userName = storageDrivers.CephDefaultUser
			}

			clusterName := config["ceph.cluster_name"]
			if clusterName == "" {
				clusterName = storageDrivers.CephDefaultCluster
			}

			rbdImageName, snapName := storageDrivers.CephGetRBDImageName(vol, false)

			driveConf.DevSource = deviceConfig.DevSourceRBD{
				ClusterName: clusterName,
				UserName:    userName,
				PoolName:    config["ceph.osd.pool_name"],
				ImageName:   rbdImageName,
				Snapshot:    snapName,
			}
		}
	}

	return d.addDriveConfig(busAllocate, bootIndexes, driveConf)
}

// addDriveDirConfig adds the qemu config required for adding a supplementary drive directory share.
func (d *qemu) addDriveDirConfig(cfg *[]cfgSection, busName string, busAllocate busAllocator, fdFiles *[]*os.File, driveConf deviceConfig.MountEntryItem) error {
	mountTag := qemuDeviceNameOrID(qemuDeviceNamePrefix, driveConf.DevName, "", qemuDeviceNameMaxLength)

	// Check if the disk device has provided a virtiofsd socket path.
	virtiofsdSock, isPath := driveConf.DevSource.(deviceConfig.DevSourcePath)
	if !isPath {
		return fmt.Errorf("Unhandled DevSource type %T", driveConf.DevSource)
	}

	if virtiofsdSock.Path == "" {
		return errors.New("No virtiofsd socket path provided")
	}

	shouldBusAllocate := busName == "pcie" || busName == "pci"

	reverter := revert.New()
	defer reverter.Fail()

	// If there is a virtiofsd socket path setup the virtio-fs share.

	shortPath, err := d.shortenedFilePath(virtiofsdSock.Path, fdFiles)
	if err != nil {
		return err
	}

	// Add virtio-fs device.
	driveDirVirtioOpts := qemuDriveDirOpts{
		devName:  driveConf.DevName,
		mountTag: mountTag,
		path:     shortPath,
		protocol: "virtio-fs",
	}

	if shouldBusAllocate {
		busCleanup, devBus, devAddr, multi, err := busAllocate(driveConf.DevName, true)
		if err != nil {
			return fmt.Errorf("Failed allocating bus for virtiofs disk device: %w", err)
		}

		if busCleanup != nil {
			reverter.Add(busCleanup)
		}

		driveDirVirtioOpts.dev = qemuDevOpts{
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		}
	}

	driveDirVirtioOpts.dev.busName = busName
	*cfg = append(*cfg, qemuDriveDir(&driveDirVirtioOpts)...)

	reverter.Success()
	return nil
}

// addDriveConfig adds the qemu config required for adding a supplementary drive.
func (d *qemu) addDriveConfig(busAllocate busAllocator, bootIndexes map[string]int, driveConf deviceConfig.MountEntryItem) (monitorHook, error) {
	// Check if the user has overridden the bus.
	busName := "virtio-scsi"
	for _, opt := range driveConf.Opts {
		name, found := strings.CutPrefix(opt, "bus=")
		if found {
			busName = name
			break
		}
	}

	aioMode := "native" // Use native kernel async IO and O_DIRECT by default.
	cacheMode := "none" // Bypass host cache, use O_DIRECT semantics by default.
	media := "disk"
	rbdSource, isRBDImage := driveConf.DevSource.(deviceConfig.DevSourceRBD)
	fdSource, isFd := driveConf.DevSource.(deviceConfig.DevSourceFD)
	pathSource, _ := driveConf.DevSource.(deviceConfig.DevSourcePath)

	// Check supported features.
	// Use io_uring over native for added performance (if supported by QEMU and kernel is recent enough).
	// We've seen issues starting VMs when running with io_ring AIO mode on kernels before 5.13.
	info := DriverStatuses()[instancetype.VM].Info
	minVer, _ := version.NewDottedVersion("5.13.0")
	_, ioUring := info.Features["io_uring"]
	if slices.Contains(driveConf.Opts, device.DiskIOUring) && ioUring && d.state.OS.KernelVersion.Compare(minVer) >= 0 {
		aioMode = "io_uring"
	}

	var isBlockDev bool

	// Detect device caches and I/O modes.
	if isRBDImage {
		// For RBD, we want writeback to allow for the system-configured "rbd cache" to take effect if present.
		cacheMode = "writeback"
	} else {
		// This should not be used for passing to QEMU, only for probing.
		srcDevPath := pathSource.Path

		if isFd {
			// Extract original dev path for additional probing below.
			srcDevPath = fdSource.Path

			pathSource.Path = fmt.Sprintf("/proc/self/fd/%d", fdSource.FD)
		} else if driveConf.TargetPath != "/" {
			// Only the root disk device is allowed to pass local devices to us without using an FD.
			return nil, fmt.Errorf("Disk device %q was not a file descriptor", driveConf.DevName)
		}

		srcDevPathInfo, err := os.Stat(srcDevPath)
		if err != nil {
			return nil, fmt.Errorf("Invalid source path %q: %w", srcDevPath, err)
		}

		isBlockDev = shared.IsBlockdev(srcDevPathInfo.Mode())

		// Handle I/O mode configuration.
		if !isBlockDev {
			// Disk dev path is a file, check what the backing filesystem is.
			fsType, err := filesystem.Detect(srcDevPath)
			if err != nil {
				return nil, fmt.Errorf("Failed detecting filesystem type of %q: %w", srcDevPath, err)
			}

			// If backing FS is ZFS or BTRFS, avoid using direct I/O and use host page cache only.
			// We've seen ZFS lock up and BTRFS checksum issues when using direct I/O on image files.
			if fsType == "zfs" || fsType == "btrfs" {
				aioMode = "threads"
				cacheMode = "writeback" // Use host cache, with neither O_DSYNC nor O_DIRECT semantics.
			} else {
				// Use host cache, with neither O_DSYNC nor O_DIRECT semantics if filesystem
				// doesn't support Direct I/O.
				f, err := os.OpenFile(srcDevPath, unix.O_DIRECT|unix.O_RDONLY, 0)
				if err != nil {
					cacheMode = "writeback"
				} else {
					_ = f.Close() // Do not leak FD.
				}
			}

			if cacheMode == "writeback" && driveConf.FSType != "iso9660" {
				// Only warn about using writeback cache if the drive image is writable.
				d.logger.Warn("Using writeback cache I/O", logger.Ctx{"device": driveConf.DevName, "devPath": srcDevPath, "fsType": fsType})
			}
		} else if !slices.Contains(driveConf.Opts, device.DiskDirectIO) {
			// If drive config indicates we need to use unsafe I/O then use it.
			d.logger.Warn("Using unsafe cache I/O", logger.Ctx{"device": driveConf.DevName, "devPath": srcDevPath})
			aioMode = "threads"
			cacheMode = "unsafe" // Use host cache, but ignore all sync requests from guest.
		}
	}

	// Special case ISO images as cdroms.
	if driveConf.FSType == "iso9660" {
		media = "cdrom"
	}

	// Check if the user has overridden the cache mode.
	for _, opt := range driveConf.Opts {
		mode, found := strings.CutPrefix(opt, "cache=")
		if found {
			cacheMode = mode
			break
		}
	}

	// QMP uses two separate values for the cache.
	var directCache bool  // True to bypass host cache and use O_DIRECT semantics
	var noFlushCache bool // True to ignore any flush requests for the device
	// "writeback" not supported yet, see https://gitlab.com/qemu-project/qemu/-/issues/3103
	// var writebackCache bool // True to complete writes once they are in the write page cache

	/*
		qemu's cache= modes and their interpretation.

		=============  ===============   ============   ==============
		\              cache.writeback   cache.direct   cache.no-flush
		=============  ===============   ============   ==============
		writeback      on                off            off
		none           on                on             off
		writethrough   off               off            off
		directsync     off               on             off
		unsafe         on                off            on
		=============  ===============   ============   ==============

		LXD lets users select io.cache=, and this influences opened files' modes
		we pass around as opened FD to qemu.
		The expectation should be that LXD's cache= equals Qemu's behavior.
	*/

	switch cacheMode {
	case "writeback":
		// writebackCache = true
		directCache = false
		noFlushCache = false
	case "none":
		// writebackCache = true
		directCache = true
		noFlushCache = false
	case "writethrough":
		// writebackCache = false
		directCache = false
		noFlushCache = false
	case "directsync":
		// writebackCache = false
		directCache = true
		noFlushCache = false
	case "unsafe":
		// writebackCache = true
		directCache = false
		noFlushCache = true
	default:
		return nil, fmt.Errorf("Unsupported cache mode: %q", cacheMode)
	}

	blockDev := map[string]any{
		"aio": aioMode,
		// BlockdevCacheOptions, which somehow doesn't contain BlockdevCacheInfo's "writeback" (yet).
		"cache": map[string]any{
			// "writeback": writebackCache,
			"direct":   directCache,
			"no-flush": noFlushCache,
		},
		"discard":   "unmap", // Forward as an unmap request. This is the same as `discard=on` in the qemu config file.
		"driver":    "file",
		"node-name": qemuDeviceNameOrID(qemuDeviceNamePrefix, driveConf.DevName, "", qemuDeviceNameMaxLength),
		"read-only": false,
	}

	var rbdSecret string

	// If driver is "file", QEMU requires the file to be a regular file.
	// However, if the file is a character or block device, driver needs to be set to "host_device".
	if isBlockDev {
		blockDev["driver"] = "host_device"
	} else if isRBDImage {
		blockDev["driver"] = "rbd"

		if rbdSource.UserName == "" {
			rbdSource.UserName = storageDrivers.CephDefaultUser
		}

		if rbdSource.ClusterName == "" {
			rbdSource.ClusterName = storageDrivers.CephDefaultCluster
		}

		if rbdSource.PoolName == "" {
			return nil, errors.New("Missing pool name")
		}

		// The aio option isn't available when using the rbd driver.
		delete(blockDev, "aio")
		blockDev["pool"] = rbdSource.PoolName
		blockDev["image"] = rbdSource.ImageName
		blockDev["user"] = rbdSource.UserName

		// Dereference ceph config path in case it's a symlink (e.g. MicroCeph).
		cephConfPath := "/etc/ceph/" + rbdSource.ClusterName + ".conf"
		target, err := filepath.EvalSymlinks(cephConfPath)
		if err == nil {
			cephConfPath = target
		}

		blockDev["conf"] = cephConfPath

		if rbdSource.Snapshot != "" {
			blockDev["snapshot"] = rbdSource.Snapshot
		}

		// Parse the secret (QEMU runs unprivileged and cannot read the keyring directly).
		rbdSecret, err = storageDrivers.CephKeyring(context.TODO(), rbdSource.ClusterName, rbdSource.UserName)
		if err != nil {
			return nil, err
		}
	}

	readonly := slices.Contains(driveConf.Opts, "ro")

	if readonly {
		blockDev["read-only"] = true
	}

	if !isRBDImage {
		blockDev["locking"] = "off"
	}

	escapedDeviceName := filesystem.PathNameEncode(driveConf.DevName)

	qemuDev := make(map[string]any)
	qemuDev["id"] = qemuDeviceIDPrefix + escapedDeviceName
	qemuDevDrive, ok := blockDev["node-name"].(string)
	if !ok {
		return nil, errors.New("Failed getting block device node-name")
	}

	qemuDev["drive"] = qemuDevDrive
	qemuDeviceSerial := qemuDeviceNamePrefix + escapedDeviceName
	qemuDev["serial"] = qemuDeviceSerial

	// Trim the serial down to 36 characters if longer than that, since this is the max size of a serial in QEMU.
	// Do not hash as to not break older guests that were relying on QEMU to reduce the size of the device serial.
	// Related to https://gitlab.com/qemu-project/qemu/-/commit/75997e182b695f2e3f0a2d649734952af5caf3ee
	if len(qemuDeviceSerial) > 36 {
		qemuDev["serial"] = qemuDeviceSerial[:36]
	}

	var busCleanup revert.Hook
	if busName == "virtio-scsi" {
		qemuDev["device_id"] = qemuDeviceSerial
		qemuDev["channel"] = 0
		qemuDev["lun"] = 1
		qemuDev["bus"] = "qemu_scsi.0"

		switch media {
		case "disk":
			qemuDev["driver"] = "scsi-hd"
		case "cdrom":
			qemuDev["driver"] = "scsi-cd"
		}
	} else if slices.Contains([]string{"nvme", "virtio-blk"}, busName) {
		qemuDev["driver"] = busName

		// Allocate a device port.
		var devBus, devAddr string
		var multi bool
		var err error
		busCleanup, devBus, devAddr, multi, err = busAllocate(driveConf.DevName, false)
		if err != nil {
			return nil, fmt.Errorf("Failed allocating bus for disk device %q: %w", driveConf.DevName, err)
		}

		// Populate the qemu device with port info.
		qemuDev["bus"] = devBus
		qemuDev["addr"] = devAddr
		qemuDev["multifunction"] = multi
	}

	if bootIndexes != nil {
		qemuDev["bootindex"] = bootIndexes[driveConf.DevName]
	}

	monHook := func(m *qmp.Monitor) error {
		reverter := revert.New()
		defer reverter.Fail()

		if busCleanup != nil {
			reverter.Add(busCleanup)
		}

		nodeName := qemuDeviceNameOrID(qemuDeviceNamePrefix, driveConf.DevName, "", qemuDeviceNameMaxLength)

		if isRBDImage {
			secretID := fmt.Sprintf("pool_%s_%s", blockDev["pool"], blockDev["user"])

			err := m.AddSecret(secretID, rbdSecret)
			if err != nil {
				return err
			}

			blockDev["key-secret"] = secretID
		} else {
			permissions := unix.O_RDWR

			if readonly {
				permissions = unix.O_RDONLY
			}

			// only open the file with O_DIRECT when the QEMU caching configuration expects this.
			// otherwise QEMU will error that the transferred FD has the wrong flags.
			// qemu checks this since 99c147e2f53726290bbdde795b6efbb4d9138657
			if directCache {
				permissions |= unix.O_DIRECT
			}

			f, err := os.OpenFile(pathSource.Path, permissions, 0)
			if err != nil {
				return fmt.Errorf("Failed opening file descriptor for disk device %q: %w", driveConf.DevName, err)
			}

			defer func() { _ = f.Close() }()

			info, err := m.SendFileWithFDSet(nodeName, f, readonly)
			if err != nil {
				return fmt.Errorf("Failed sending file descriptor of %q for disk device %q: %w", f.Name(), driveConf.DevName, err)
			}

			reverter.Add(func() {
				_ = m.RemoveFDFromFDSet(nodeName)
			})

			blockDev["filename"] = fmt.Sprintf("/dev/fdset/%d", info.ID)
		}

		err := m.AddBlockDevice(blockDev, qemuDev)
		if err != nil {
			return fmt.Errorf("Failed adding block device for disk device %q: %w", driveConf.DevName, err)
		}

		// A volume whose volume metadata image exists gets a metadata disk node over it, and the
		// bitmaps that load there get their disk bitmaps before the guest runs.
		disk, err := d.bitmapDisk(driveConf.DevName)
		if err != nil {
			return err
		}

		if disk != nil && d.bitmapsEnabled() {
			removeMetadataDisk, err := d.addMetadataDiskNode(m, *disk, false)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("Failed adding volume metadata image for disk device %q: %w", driveConf.DevName, err)
			}

			if err == nil {
				reverter.Add(removeMetadataDisk)

				err = d.restoreBitmaps(m, *disk)
				if err != nil {
					return err
				}
			}
		}

		if driveConf.Limits != nil {
			qemuDevID, ok := qemuDev["id"].(string)
			if !ok {
				return errors.New("Failed getting QEMU device id")
			}

			err = m.SetBlockThrottle(qemuDevID, int(driveConf.Limits.ReadBytes), int(driveConf.Limits.WriteBytes), int(driveConf.Limits.ReadIOps), int(driveConf.Limits.WriteIOps))
			if err != nil {
				return fmt.Errorf("Failed applying limits for disk device %q: %w", driveConf.DevName, err)
			}
		}

		reverter.Success()
		return nil
	}

	return monHook, nil
}

// addNetDevConfig adds the qemu config required for adding a network device.
// The qemuDev map is expected to be preconfigured with the settings for an existing port to use for the device.
// pciAlloc is optional and is used for devices whose PCIe slot/function is pre-allocated (SR-IOV PF/VFs).
func (d *qemu) addNetDevConfig(busName string, busAllocate busAllocator, bootIndexes map[string]int, nicConfig []deviceConfig.RunConfigItem, pciAlloc *qemuNetDevBusAllocation) (monitorHook, error) {
	var devName, nicName, devHwaddr, pciSlotName, pciIOMMUGroup, vDPADevName, vhostVDPAPath, maxVQP, mtu, name, sriovRole, sriovPF string
	for _, nicItem := range nicConfig {
		switch nicItem.Key {
		case "devName":
			devName = nicItem.Value
		case "link":
			nicName = nicItem.Value
		case "hwaddr":
			devHwaddr = nicItem.Value
		case "pciSlotName":
			pciSlotName = nicItem.Value
		case "pciIOMMUGroup":
			pciIOMMUGroup = nicItem.Value
		case "vDPADevName":
			vDPADevName = nicItem.Value
		case "vhostVDPAPath":
			vhostVDPAPath = nicItem.Value
		case "maxVQP":
			maxVQP = nicItem.Value
		case "mtu":
			mtu = nicItem.Value
		case "name":
			name = nicItem.Value
		case "sriov-role":
			sriovRole = nicItem.Value
		case "sriov-pf":
			sriovPF = nicItem.Value
		}
	}

	if sriovRole != "" {
		if sriovRole != "pf" && sriovRole != "vf" {
			return nil, fmt.Errorf("Invalid SR-IOV role %q", sriovRole)
		}

		if busName != "pcie" {
			return nil, errors.New("Nested p2p NICs require a PCIe machine type")
		}

		if pciAlloc == nil {
			return nil, errors.New("Nested p2p NICs cannot be hotplugged")
		}

		info := DriverStatuses()[instancetype.VM].Info
		_, ok := info.Features["sriov_vf"]
		if !ok {
			return nil, errors.New("Nested p2p NICs require QEMU with composable SR-IOV support (QEMU 10.0 or newer)")
		}

		if sriovRole == "vf" && sriovPF == "" {
			return nil, errors.New("Nested p2p NIC did not provide a parent")
		}
	}

	if shared.IsTrue(d.expandedConfig["agent.nic_config"]) {
		err := d.writeNICDevConfig(mtu, devName, name, devHwaddr)
		if err != nil {
			return nil, fmt.Errorf("Failed writing NIC config for device %q: %w", devName, err)
		}
	}

	qemuDev := make(map[string]any)

	var busCleanup revert.Hook

	// PCIe and PCI require a port device name to hotplug the NIC into.
	if slices.Contains([]string{"pcie", "pci"}, busName) {
		var devBus, devAddr string
		var multi bool

		if pciAlloc != nil {
			devBus = pciAlloc.rootBus
			devAddr = pciAlloc.address
			multi = pciAlloc.multifunction
		} else {
			var err error
			busCleanup, devBus, devAddr, multi, err = busAllocate(devName, false)
			if err != nil {
				return nil, fmt.Errorf("Failed allocating bus for NIC device %q: %w", devName, err)
			}
		}

		// Populate the qemu device with port info.
		qemuDev["bus"] = devBus
		qemuDev["addr"] = devAddr
		qemuDev["multifunction"] = multi
	}

	escapedDeviceName := filesystem.PathNameEncode(devName)
	qemuDev["id"] = qemuDeviceIDPrefix + escapedDeviceName

	if sriovPF != "" {
		qemuDev["sriov-pf"] = qemuDeviceIDPrefix + filesystem.PathNameEncode(sriovPF)
	}

	if len(bootIndexes) > 0 {
		bootIndex, found := bootIndexes[devName]
		if found {
			qemuDev["bootindex"] = bootIndex
		}
	}

	var monHook func(m *qmp.Monitor) error

	// configureQueues modifies qemuDev with the queue configuration based on vCPUs.
	// Returns the number of queues to use with NIC.
	configureQueues := func(cpuCount int) int {
		queueCount := nicQueueCount(cpuCount)

		// Number of vectors is number of vCPUs * 2 (RX/TX) + 2 (config/control MSI-X).
		vectors := 2*queueCount + 2
		if vectors > 0 {
			qemuDev["mq"] = true
			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["vectors"] = vectors
			}
		}

		return queueCount
	}

	// tapMonHook is a helper function used as the monitor hook for macvtap and tap interfaces to open
	// multi-queue file handles to both the interface device and the vhost-net device and pass them to QEMU.
	tapMonHook := func(deviceFile func() (*os.File, error)) func(m *qmp.Monitor) error {
		return func(m *qmp.Monitor) error {
			reverter := revert.New()
			defer reverter.Fail()

			if busCleanup != nil {
				reverter.Add(busCleanup)
			}

			cpus, err := m.QueryCPUs()
			if err != nil {
				return errors.New("Failed getting CPU list for NIC queues")
			}

			queueCount := configureQueues(len(cpus))

			// Enable vhost_net offloading if available.
			info := DriverStatuses()[instancetype.VM].Info
			_, vhostNetEnabled := info.Features["vhost_net"]

			// Open the device once for each queue and pass to QEMU.
			fds := make([]string, 0, queueCount)
			vhostfds := make([]string, 0, queueCount)
			for i := range queueCount {
				devFile, err := deviceFile()
				if err != nil {
					return fmt.Errorf("Error opening netdev file for queue %d: %w", i, err)
				}

				reverter.Add(func() { _ = devFile.Close() })

				devFDName := fmt.Sprintf("%s.%d", devFile.Name(), i)
				err = m.SendFile(devFDName, devFile)
				if err != nil {
					return fmt.Errorf("Failed sending %q file descriptor for queue %d: %w", devFDName, i, err)
				}

				reverter.Add(func() { _ = m.CloseFile(devFDName) })
				err = devFile.Close()
				if err != nil {
					return err
				}

				fds = append(fds, devFDName)

				if vhostNetEnabled {
					// Open a vhost-net file handle for each device file handle.
					vhostFile, err := os.OpenFile("/dev/vhost-net", os.O_RDWR, 0)
					if err != nil {
						return fmt.Errorf("Error opening /dev/vhost-net for queue %d: %w", i, err)
					}

					reverter.Add(func() { _ = vhostFile.Close() })
					vhostFDName := fmt.Sprintf("%s.%d", vhostFile.Name(), i)
					err = m.SendFile(vhostFDName, vhostFile)
					if err != nil {
						return fmt.Errorf("Failed sending %q file descriptor for queue %d: %w", vhostFDName, i, err)
					}

					err = vhostFile.Close()
					if err != nil {
						return err
					}

					reverter.Add(func() { _ = m.CloseFile(vhostFDName) })

					vhostfds = append(vhostfds, vhostFDName)
				}
			}

			qemuNetDev := map[string]any{
				"id":    qemuDeviceNamePrefix + escapedDeviceName,
				"type":  "tap",
				"vhost": vhostNetEnabled,
			}

			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["driver"] = "virtio-net-pci"
				// QEMU hard codes using efi-virtio.rom.
				// But that file contains only x86 code.
				if d.architecture != osarch.ARCH_32BIT_INTEL_X86 &&
					d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
					qemuDev["romfile"] = ""
				}
			} else if busName == "ccw" {
				qemuDev["driver"] = "virtio-net-ccw"
			}

			qemuNetDev["fds"] = strings.Join(fds, ":")

			if len(vhostfds) > 0 {
				qemuNetDev["vhostfds"] = strings.Join(vhostfds, ":")
			}

			qemuNetDevID, ok := qemuNetDev["id"].(string)
			if !ok {
				return errors.New("Failed getting QEMU netdev id")
			}

			qemuDev["netdev"] = qemuNetDevID
			qemuDev["mac"] = devHwaddr

			if mtu != "" {
				mtuUint, err := strconv.ParseUint(mtu, 10, 32)
				if err != nil {
					return fmt.Errorf("Failed parsing MTU %q: %w", mtu, err)
				}

				if mtuUint > 0 {
					qemuDev["host_mtu"] = mtuUint
				}
			}

			err = m.AddNIC(qemuNetDev, qemuDev)
			if err != nil {
				return fmt.Errorf("Failed setting up device %q: %w", devName, err)
			}

			reverter.Success()
			return nil
		}
	}

	// Detect MACVTAP interface types and figure out which tap device is being used.
	// This is so we can open a file handle to the tap device and pass it to the qemu process.
	if shared.PathExists("/sys/class/net/" + nicName + "/macvtap") {
		reverter := revert.New()
		defer reverter.Fail()

		if busCleanup != nil {
			reverter.Add(busCleanup)
		}

		content, err := os.ReadFile("/sys/class/net/" + nicName + "/ifindex")
		if err != nil {
			return nil, fmt.Errorf("Error getting tap device ifindex: %w", err)
		}

		ifindex, err := strconv.Atoi(strings.TrimSpace(string(content)))
		if err != nil {
			return nil, fmt.Errorf("Error parsing tap device ifindex: %w", err)
		}

		reverter.Success()

		devFile := func() (*os.File, error) {
			return os.OpenFile(fmt.Sprintf("/dev/tap%d", ifindex), os.O_RDWR, 0)
		}

		monHook = tapMonHook(devFile)
	} else if shared.PathExists("/sys/class/net/" + nicName + "/tun_flags") {
		// Detect TAP interface and use IOCTL TUNSETIFF on /dev/net/tun to get the file handle to it.
		// This is so we can open a file handle to the tap device and pass it to the qemu process.
		devFile := func() (*os.File, error) {
			revert := revert.New()
			defer revert.Fail()

			f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
			if err != nil {
				return nil, err
			}

			revert.Add(func() { _ = f.Close() })

			ifr, err := unix.NewIfreq(nicName)
			if err != nil {
				return nil, fmt.Errorf("Error creating new ifreq for %q: %w", nicName, err)
			}

			// These settings need to be compatible with what the LXD device created the interface with
			// and what QEMU is expecting.
			ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_ONE_QUEUE | unix.IFF_MULTI_QUEUE | unix.IFF_VNET_HDR)

			// Sets the file handle to point to the requested NIC interface.
			err = unix.IoctlIfreq(int(f.Fd()), unix.TUNSETIFF, ifr)
			if err != nil {
				return nil, fmt.Errorf("Error getting TAP file handle for %q: %w", nicName, err)
			}

			revert.Success()
			return f, nil
		}

		monHook = tapMonHook(devFile)
	} else if shared.PathExists(vhostVDPAPath) {
		monHook = func(m *qmp.Monitor) error {
			reverter := revert.New()
			defer reverter.Fail()

			if busCleanup != nil {
				reverter.Add(busCleanup)
			}

			vdpaDevFile, err := os.OpenFile(vhostVDPAPath, os.O_RDWR, 0)
			if err != nil {
				return fmt.Errorf("Error opening vDPA device file %q: %w", vhostVDPAPath, err)
			}

			defer func() { _ = vdpaDevFile.Close() }() // Close file after device has been added.

			vDPADevFDName := vdpaDevFile.Name() + ".0"
			err = m.SendFile(vDPADevFDName, vdpaDevFile)
			if err != nil {
				return fmt.Errorf("Failed sending %q file descriptor: %w", vDPADevFDName, err)
			}

			reverter.Add(func() { _ = m.CloseFile(vDPADevFDName) })

			queues, err := strconv.Atoi(maxVQP)
			if err != nil {
				return fmt.Errorf("Failed converting maxVQP (%q) to int: %w", maxVQP, err)
			}

			qemuNetDev := map[string]any{
				"id":      "vhost-" + vDPADevName,
				"type":    "vhost-vdpa",
				"vhostfd": vDPADevFDName,
				"queues":  queues,
			}

			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["driver"] = "virtio-net-pci"
				// QEMU hard codes using efi-virtio.rom.
				// But that file contains only x86 code.
				if d.architecture != osarch.ARCH_32BIT_INTEL_X86 &&
					d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
					qemuDev["romfile"] = ""
				}
			} else if busName == "ccw" {
				qemuDev["driver"] = "virtio-net-ccw"
			}

			qemuNetDevID, ok := qemuNetDev["id"].(string)
			if !ok {
				return errors.New("Failed getting QEMU netdev id")
			}

			qemuDev["netdev"] = qemuNetDevID
			qemuDev["page-per-vq"] = true
			qemuDev["iommu_platform"] = true
			qemuDev["disable-legacy"] = true

			err = m.AddNIC(qemuNetDev, qemuDev)
			if err != nil {
				return fmt.Errorf("Failed setting up device %q: %w", devName, err)
			}

			reverter.Success()
			return nil
		}
	} else if pciSlotName != "" {
		monHook = func(m *qmp.Monitor) error {
			reverter := revert.New()
			defer reverter.Fail()

			if busCleanup != nil {
				reverter.Add(busCleanup)
			}

			// Detect physical passthrough device.
			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["driver"] = "vfio-pci"
			} else if busName == "ccw" {
				qemuDev["driver"] = "vfio-ccw"
			}

			qemuDev["host"] = pciSlotName

			if pciIOMMUGroup == "" {
				return errors.New("No PCI IOMMU group supplied")
			}

			vfioGroupFile := "/dev/vfio/" + pciIOMMUGroup
			err := os.Chown(vfioGroupFile, int(d.state.OS.UnprivUID), -1)
			if err != nil {
				return fmt.Errorf("Failed chowning vfio group device %q: %w", vfioGroupFile, err)
			}

			reverter.Add(func() { _ = os.Chown(vfioGroupFile, 0, -1) })

			err = m.AddNIC(nil, qemuDev, d.vfioDeviceAddTimeout())
			if err != nil {
				return fmt.Errorf("Failed setting up device %q: %w", devName, err)
			}

			reverter.Success()
			return nil
		}
	}

	if monHook == nil {
		return nil, errors.New("Unrecognised device type")
	}

	return monHook, nil
}

// writeNICDevConfig writes the NIC config for the specified device into the NICConfigDir.
// This will be used by the lxd-agent to rename the NIC interfaces inside the VM guest.
func (d *qemu) writeNICDevConfig(mtuStr string, devName string, nicName string, devHwaddr string) error {
	// Parse MAC address to ensure it is in a canonical form (avoiding casing/presentation differences).
	hw, err := net.ParseMAC(devHwaddr)
	if err != nil {
		return fmt.Errorf("Failed parsing MAC %q: %w", devHwaddr, err)
	}

	nicConfig := deviceConfig.NICConfig{
		DeviceName: devName,
		NICName:    nicName,
		MACAddress: hw.String(),
	}

	if mtuStr != "" {
		mtuInt, err := strconv.ParseUint(mtuStr, 10, 32)
		if err != nil {
			return fmt.Errorf("Failed parsing MTU: %w", err)
		}

		nicConfig.MTU = uint32(mtuInt)
	}

	nicConfigBytes, err := json.Marshal(nicConfig)
	if err != nil {
		return fmt.Errorf("Failed encoding NIC config: %w", err)
	}

	configRoot, err := d.OpenConfig()
	if err != nil {
		return fmt.Errorf("Failed opening instance config directory: %w", err)
	}

	defer func() { _ = configRoot.Close() }()

	nicConfigRoot, err := filesystem.OpenOrCreateDirInRoot(configRoot, deviceConfig.NICConfigDir, 0500)
	if err != nil {
		return fmt.Errorf("Failed opening NIC config directory: %w", err)
	}

	defer func() { _ = nicConfigRoot.Close() }()

	nicFile := filesystem.PathNameEncode(nicConfig.DeviceName) + ".json"

	err = filesystem.WriteRegularFileInRoot(nicConfigRoot, nicFile, nicConfigBytes, 0700)
	if err != nil {
		return fmt.Errorf("Failed writing NIC config: %w", err)
	}

	return nil
}

// vfioDeviceAddTimeout returns the QMP device_add timeout to use when adding a
// device that attaches a VFIO device, such as a PCI passthrough device or a
// physical NIC.
//
// Attaching a VFIO device pins the guest memory for DMA, which takes longer on
// instances with a large memory limit than the default heavy command timeout,
// so the timeout is scaled with the instance memory limit.
func (d *qemu) vfioDeviceAddTimeout() time.Duration {
	memoryLimitStr := d.expandedConfig["limits.memory"]
	if memoryLimitStr == "" || shared.IsTrue(d.expandedConfig["limits.memory.hugepages"]) {
		return qmp.DeviceAddTimeout(0)
	}

	memoryLimit, err := parseMemoryStr(memoryLimitStr)
	if err != nil || memoryLimit <= 0 {
		return qmp.DeviceAddTimeout(0)
	}

	return qmp.DeviceAddTimeout(memoryLimit)
}

// addPCIDevConfig adds the qemu config required for adding a raw PCI device.
func (d *qemu) addPCIDevConfig(busName string, busAllocate busAllocator, pciConfig []deviceConfig.RunConfigItem) (monitorHook, error) {
	var devName, pciSlotName, pciIOMMUGroup string
	for _, pciItem := range pciConfig {
		switch pciItem.Key {
		case "devName":
			devName = pciItem.Value
		case "pciSlotName":
			pciSlotName = pciItem.Value
		case "pciIOMMUGroup":
			pciIOMMUGroup = pciItem.Value
		default:
			return nil, errors.New("Unexpected PCI configuration key: " + pciItem.Key)
		}
	}

	if !slices.Contains([]string{"pcie", "pci"}, busName) {
		return nil, errors.New("Attempting PCI passthrough on a non-PCI system")
	}

	// Try to get a PCI address for hotplugging.
	busCleanup, devBus, devAddr, multi, err := busAllocate(devName, false)
	if err != nil {
		return nil, fmt.Errorf("Failed allocating bus for PCI device %q: %w", devName, err)
	}

	escapedDeviceName := filesystem.PathNameEncode(devName)
	qemuDev := map[string]any{
		"driver":        "vfio-pci",
		"bus":           devBus,
		"addr":          devAddr,
		"id":            qemuDeviceIDPrefix + escapedDeviceName,
		"host":          pciSlotName,
		"multifunction": multi,
	}

	monHook := func(m *qmp.Monitor) error {
		reverter := revert.New()
		defer reverter.Fail()

		if busCleanup != nil {
			reverter.Add(busCleanup)
		}

		if pciIOMMUGroup == "" {
			return errors.New("No PCI IOMMU group supplied")
		}

		vfioGroupFile := "/dev/vfio/" + pciIOMMUGroup
		err = os.Chown(vfioGroupFile, int(d.state.OS.UnprivUID), -1)
		if err != nil {
			return fmt.Errorf("Failed chowning vfio group device %q: %w", vfioGroupFile, err)
		}

		reverter.Add(func() { _ = os.Chown(vfioGroupFile, 0, -1) })

		err = m.AddDevice(qemuDev, d.vfioDeviceAddTimeout())
		if err != nil {
			return fmt.Errorf("Failed setting up device %q: %w", devName, err)
		}

		reverter.Success()
		return nil
	}

	return monHook, nil
}

// addGPUDevConfig adds the qemu config required for adding a GPU device.
func (d *qemu) addGPUDevConfig(cfg *[]cfgSection, busName string, busAllocate busAllocator, gpuConfig []deviceConfig.RunConfigItem) error {
	var devName, pciSlotName, vgpu string
	for _, gpuItem := range gpuConfig {
		switch gpuItem.Key {
		case "devName":
			devName = gpuItem.Value
		case "pciSlotName":
			pciSlotName = gpuItem.Value
		case "vgpu":
			vgpu = gpuItem.Value
		}
	}

	pciDevPath := filepath.Join("/sys/bus/pci/devices", pciSlotName)

	vgaMode := func() bool {
		// No VGA mode on mdev.
		if vgpu != "" {
			return false
		}

		// No VGA mode on non-x86.
		if d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
			return false
		}

		// Only enable if present on the card.
		if !shared.PathExists(filepath.Join(pciDevPath, "boot_vga")) {
			return false
		}

		// Skip SRIOV VFs as those are shared with the host card.
		if shared.PathExists(filepath.Join(pciDevPath, "physfn")) {
			return false
		}

		return true
	}()

	_, devBus, devAddr, multi, err := busAllocate(devName, true)
	if err != nil {
		return fmt.Errorf("Failed allocating bus for GPU device %q: %w", devName, err)
	}

	gpuDevPhysicalOpts := qemuGPUDevPhysicalOpts{
		dev: qemuDevOpts{
			busName:       busName,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		devName:     devName,
		pciSlotName: pciSlotName,
		vga:         vgaMode,
		vgpu:        vgpu,
	}

	// Add main GPU device in VGA mode to qemu config.
	*cfg = append(*cfg, qemuGPUDevPhysical(&gpuDevPhysicalOpts)...)

	var iommuGroupPath string

	if vgpu != "" {
		iommuGroupPath = filepath.Join("/sys/bus/mdev/devices", vgpu, "iommu_group", "devices")
	} else {
		// Add any other related IOMMU VFs as generic PCI devices.
		iommuGroupPath = filepath.Join(pciDevPath, "iommu_group", "devices")
	}

	// Extract parent slot name by removing any virtual function ID.
	prefix, _, _ := strings.Cut(pciSlotName, ".")

	// Iterate the members of the IOMMU group and override any that match the parent slot name prefix.
	err = filepath.Walk(iommuGroupPath, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		iommuSlotName := filepath.Base(path) // Virtual function's address is dir name.

		// Match any VFs that are related to the GPU device (but not the GPU device itself).
		if strings.HasPrefix(iommuSlotName, prefix) && iommuSlotName != pciSlotName {
			// Add VF device without VGA mode to qemu config.
			_, devBus, devAddr, multi, err := busAllocate(devName, true)
			if err != nil {
				return fmt.Errorf("Failed allocating bus for GPU VF device %q: %w", devName, err)
			}

			gpuDevPhysicalOpts := qemuGPUDevPhysicalOpts{
				dev: qemuDevOpts{
					busName:       busName,
					devBus:        devBus,
					devAddr:       devAddr,
					multifunction: multi,
				},
				// Generate associated device name by combining main device name and VF ID.
				devName:     devName + "_" + devAddr,
				pciSlotName: iommuSlotName,
				vga:         false,
				vgpu:        "",
			}

			*cfg = append(*cfg, qemuGPUDevPhysical(&gpuDevPhysicalOpts)...)
		}

		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	return nil
}

func (d *qemu) addUSBDeviceConfig(usbDev deviceConfig.USBDeviceItem) (monitorHook, error) {
	qemuDev := map[string]any{
		"id":     qemuDeviceIDPrefix + usbDev.DeviceName,
		"driver": "usb-host",
		"bus":    "qemu_usb.0",
	}

	monHook := func(m *qmp.Monitor) error {
		revert := revert.New()
		defer revert.Fail()

		f, err := os.OpenFile(usbDev.HostDevicePath, unix.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("Failed opening host device: %w", err)
		}

		defer func() { _ = f.Close() }()

		qemuDevID, ok := qemuDev["id"].(string)
		if !ok {
			return errors.New("Failed getting QEMU device id")
		}

		info, err := m.SendFileWithFDSet(qemuDevID, f, false)
		if err != nil {
			return fmt.Errorf("Failed sending file descriptor: %w", err)
		}

		revert.Add(func() {
			_ = m.RemoveFDFromFDSet(qemuDevID)
		})

		qemuDev["hostdevice"] = fmt.Sprintf("/dev/fdset/%d", info.ID)

		err = m.AddDevice(qemuDev)
		if err != nil {
			return fmt.Errorf("Failed adding device: %w", err)
		}

		revert.Success()
		return nil
	}

	return monHook, nil
}

func (d *qemu) addTPMDeviceConfig(cfg *[]cfgSection, tpmConfig []deviceConfig.RunConfigItem, fdFiles *[]*os.File) error {
	var devName, socketPath string

	for _, tpmItem := range tpmConfig {
		switch tpmItem.Key {
		case "path":
			socketPath = tpmItem.Value
		case "devName":
			devName = tpmItem.Value
		}
	}

	shortPath, err := d.shortenedFilePath(socketPath, fdFiles)
	if err != nil {
		return err
	}

	tpmOpts := qemuTPMOpts{
		devName: devName,
		path:    shortPath,
	}
	*cfg = append(*cfg, qemuTPM(&tpmOpts)...)

	return nil
}

func (d *qemu) addVmgenDeviceConfig(cfg *[]cfgSection, guid string) error {
	vmgenIDOpts := qemuVmgenIDOpts{
		guid: guid,
	}
	*cfg = append(*cfg, qemuVmgen(&vmgenIDOpts)...)

	return nil
}

// pidFilePath returns the path where the qemu process should write its PID.
func (d *qemu) pidFilePath() string {
	return filepath.Join(d.LogPath(), "qemu.pid")
}

// pid gets the PID of the running qemu process. Returns 0 if PID file or process not found, and -1 if err non-nil.
func (d *qemu) pid() (int, error) {
	pidStr, err := os.ReadFile(d.pidFilePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil // PID file has gone.
		}

		return -1, err
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(pidStr)))
	if err != nil {
		return -1, err
	}

	cmdLineProcFilePath := fmt.Sprintf("/proc/%d/cmdline", pid)
	cmdLine, err := os.ReadFile(cmdLineProcFilePath)
	if err != nil {
		return 0, nil // Process has gone.
	}

	qemuSearchString := []byte("qemu-system")
	instUUID := []byte(d.localConfig["volatile.uuid"])
	if !bytes.Contains(cmdLine, qemuSearchString) || !bytes.Contains(cmdLine, instUUID) {
		return -1, errors.New("PID does not match the running process")
	}

	return pid, nil
}

// forceStop kills the QEMU prorcess if running.
func (d *qemu) forceStop() error {
	pid, _ := d.pid()
	if pid > 0 {
		err := d.killQemuProcess(pid)
		if err != nil {
			return fmt.Errorf("Failed stopping VM process %d: %w", pid, err)
		}
	}

	return nil
}

// Stop the VM.
func (d *qemu) Stop(ctx context.Context, stateful bool) error {
	d.logger.Debug("Stop started", logger.Ctx{"stateful": stateful})
	defer d.logger.Debug("Stop finished", logger.Ctx{"stateful": stateful})

	// Must be run prior to creating the operation lock.
	// Allow to proceed if statusCode is Error or Frozen as we may need to forcefully kill the QEMU process.
	// Also Stop() is called from migrateSendLive in some cases, and instance status will be Frozen then.
	statusCode := d.statusCode()
	if !d.isRunningStatusCode(statusCode) && statusCode != api.Error && statusCode != api.Frozen {
		return ErrInstanceIsStopped
	}

	// Check for stateful.
	if stateful {
		if shared.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) {
			return errors.New("Stateful stop requires migration.stateful to be set to true")
		}

		err := d.validateRootDiskStatefulStop()
		if err != nil {
			return err
		}
	}

	// Setup a new operation.
	// Allow inheriting of ongoing restart or restore operation (we are called from restartCommon and Restore).
	// Don't allow reuse when creating a new stop operation. This prevents other operations from intefering.
	// Allow reuse of a reusable ongoing stop operation as Shutdown() may be called first, which allows reuse
	// of its operations. This allow for Stop() to inherit from Shutdown() where instance is stuck.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), operationlock.ActionStop, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore, operationlock.ActionMigrate}, false, true)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusableSucceeded) {
			// An existing matching operation has now succeeded, return.
			return nil
		}

		return err
	}

	// Connect to the monitor.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		d.logger.Warn("Failed connecting to monitor, forcing stop", logger.Ctx{"err": err})

		// If we fail to connect, it's most likely because the VM is already off, but it could also be
		// because the qemu process is not responding, check if process still exists and kill it if needed.
		err = d.forceStop()
		if err != nil {
			op.Done(err)
			return err
		}

		// Wait for QEMU process to exit and perform device cleanup.
		err = d.onStop(ctx, "stop")
		if err != nil {
			op.Done(err)
			return err
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStopped.Event(ctx, d, nil))

		op.Done(nil)
		return nil
	}

	// Handle stateful stop.
	if stateful {
		// Once the state is saved, QEMU writes the store bitmaps into the volume metadata images
		// and removes them from the metadata disk nodes.
		// Therefore, the bitmaps are persisted on the paused guest before the state is saved.
		if d.bitmapsEnabled() {
			err = d.pauseAndPersist(monitor)
			if err != nil {
				_ = monitor.Start()
				op.Done(err)
				return err
			}
		}

		// Dump the state.
		err = d.saveState(monitor)
		if err != nil {
			// The guest keeps running when its state cannot be saved.
			if d.bitmapsEnabled() {
				_ = monitor.Start()
			}

			op.Done(err)
			return err
		}

		d.stateful = true
		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateInstanceStatefulFlag(ctx, d.id, true)
		})
		if err != nil {
			op.Done(err)
			return err
		}
	}

	// Get the wait channel.
	chDisconnect, err := monitor.Wait()
	if err != nil {
		d.logger.Warn("Failed getting monitor disconnection channel, forcing stop", logger.Ctx{"err": err})
		err = d.forceStop()
		if err != nil {
			op.Done(err)
			return err
		}
	} else {
		// Persist the bitmaps and request the VM stop immediately.
		err = d.persistAndQuit(monitor)
		if err != nil {
			d.logger.Warn("Failed sending monitor quit command, forcing stop", logger.Ctx{"err": err})
			err = d.forceStop()
			if err != nil {
				op.Done(err)
				return err
			}
		}

		// Wait for QEMU to exit (can take a while if pending I/O).
		// As this is a forceful stop of the VM we don't wait as long as during a clean shutdown because
		// the QEMU process may be not responding correctly.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
		defer cancel()

		select {
		case <-chDisconnect:
		case <-ctx.Done():
			d.logger.Warn("Timed out waiting for monitor to disconnect, forcing stop")

			err = d.forceStop()
			if err != nil {
				op.Done(err)
				return err
			}
		}
	}

	// Wait for operation lock to be Done. This is normally completed by onStop which picks up the same
	// operation lock and then marks it as Done after the instance stops and the devices have been cleaned up.
	// However if the operation has failed for another reason we will collect the error here.
	err = op.Wait(context.Background())
	status := d.statusCode()
	if status != api.Stopped {
		errPrefix := fmt.Errorf("Failed stopping instance, status is %q", status)

		if err != nil {
			return fmt.Errorf("%s: %w", errPrefix.Error(), err)
		}

		return errPrefix
	}

	// Now handle errors from stop sequence and return to caller if wasn't completed cleanly.
	if err != nil {
		return err
	}

	// Trigger a scheduler rebalance after DB changes made.
	cgroup.TaskSchedulerTrigger(d.dbType, d.name, "stopped")

	return nil
}

// Unfreeze restores the instance to running.
func (d *qemu) Unfreeze(ctx context.Context) error {
	// Connect to the monitor.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	// Send the cont command.
	err = monitor.Start()
	if err != nil {
		return err
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceResumed.Event(ctx, d, nil))
	return nil
}

// IsPrivileged does not apply to virtual machines. Always returns false.
func (d *qemu) IsPrivileged() bool {
	return false
}

// snapshot creates a snapshot of the instance.
// When bitmap is set, a bitmap named after the snapshot is created on every block volume of the snapshot.
func (d *qemu) snapshot(ctx context.Context, name string, expiry *time.Time, stateful bool, diskVolumesMode string, bitmap bool, progressReporter ioprogress.ProgressReporter) error {
	var err error
	var monitor *qmp.Monitor

	// Saving the state removes the store bitmaps from the metadata disk nodes until the guest
	// resumes, and the bitmap of the snapshot is created in between.
	if stateful && bitmap {
		return api.StatusErrorf(http.StatusBadRequest, "A snapshot with a bitmap cannot be stateful")
	}

	// Deal with state.
	if stateful {
		// Confirm the instance has stateful migration enabled.
		if shared.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) {
			return errors.New("Stateful snapshot requires migration.stateful to be set to true")
		}

		// Quick checks.
		if !d.IsRunning() {
			return errors.New("Cannot create a stateful snapshot. The instance is not running")
		}

		// Connect to the monitor.
		monitor, err = qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
		if err != nil {
			return err
		}

		// Dump the state.
		err = d.saveState(monitor)
		if err != nil {
			return err
		}
	}

	// Create the snapshot.
	err = d.snapshotCommon(ctx, d, name, expiry, stateful, diskVolumesMode, bitmap, progressReporter)
	if err != nil {
		return err
	}

	// Resume the VM once the disk state has been saved.
	if stateful {
		// Remove the state from the main volume.
		err = os.Remove(d.StatePath())
		if err != nil {
			return err
		}

		err = monitor.Start()
		if err != nil {
			return err
		}
	}

	return nil
}

// Snapshot takes a new snapshot.
func (d *qemu) Snapshot(ctx context.Context, name string, expiry *time.Time, stateful bool, diskVolumesMode string, bitmap bool, progressReporter ioprogress.ProgressReporter) error {
	unlock, err := d.updateBackupFileLock(context.Background())
	if err != nil {
		return err
	}

	defer unlock()

	// A snapshot with a bitmap adds overlays to the disks and commits them before it ends.
	// The operation refuses a stop, a restart and a migration of the instance until then, and a
	// guest shutdown and the stop hook wait for it.
	if bitmap {
		op, err := operationlock.Create(d.Project().Name, d.Name(), operationlock.ActionSnapshot, false, false)
		if err != nil {
			return err
		}

		defer op.Done(nil)
	}

	return d.snapshot(ctx, name, expiry, stateful, diskVolumesMode, bitmap, progressReporter)
}

// Restore restores an instance snapshot.
func (d *qemu) Restore(ctx context.Context, source instance.Instance, stateful bool, diskVolumesMode string, progressReporter ioprogress.ProgressReporter) error {
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
		"source":    source.Name(),
	}

	d.logger.Info("Restoring instance", ctxMap)

	wasRunning, op, err := d.restoreCommon(ctx, d, source, diskVolumesMode, progressReporter)
	if err != nil {
		op.Done(err)
		return err
	}

	d.stateful = stateful

	// Restart the instance.
	if wasRunning || stateful {
		d.logger.Debug("Starting instance after snapshot restore")
		err := d.Start(ctx, stateful, progressReporter)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestored.Event(ctx, d, map[string]any{"snapshot": source.Name()}))
	d.logger.Info("Restored instance", ctxMap)
	return nil
}

// Rename the instance. Accepts an argument to enable applying deferred TemplateTriggerRename.
func (d *qemu) Rename(ctx context.Context, newName string, applyTemplateTrigger bool) error {
	unlock, err := d.updateBackupFileLock(context.Background())
	if err != nil {
		return err
	}

	defer unlock()

	oldName := d.Name()
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
		"newname":   newName,
	}

	d.logger.Info("Renaming instance", ctxMap)

	// Quick checks.
	err = instancetype.ValidName(newName, d.IsSnapshot())
	if err != nil {
		return err
	}

	if !d.IsSnapshot() {
		err = d.validatePeerRename()
		if err != nil {
			return err
		}
	}

	err = d.checkRootVolumeNotInUse()
	if err != nil {
		return err
	}

	if d.IsRunning() {
		return errors.New("Renaming of running instance not allowed")
	}

	// Clean things up. A snapshot's paths are nested in those of its instance, so leave them alone.
	if !d.IsSnapshot() {
		d.cleanup()
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		return fmt.Errorf("Failed loading instance storage pool: %w", err)
	}

	// An export has the volume snapshots and the config volume snapshot of an instance snapshot mounted.
	err = storagePools.NBDExportInUse(pool.Name(), storageDrivers.VolumeTypeVM, d.project.Name, oldName)
	if err != nil {
		return err
	}

	if d.IsSnapshot() {
		parentName, oldSnapName, _ := api.GetParentAndSnapshotName(oldName)
		_, newSnapName, _ := api.GetParentAndSnapshotName(newName)

		// The bitmaps of the parent are named after its snapshots.
		// The bitmap of the old name therefore loses its snapshot.
		// A bitmap of the new name was left by a failed snapshot of that name and records the
		// writes since that failure, not since the snapshot that takes the name.
		// A backup tool references a bitmap by name. Therefore, neither bitmap is renamed.
		parent, err := instance.LoadByProjectAndName(d.state, d.project.Name, parentName)
		if err != nil {
			return fmt.Errorf("Failed loading parent instance: %w", err)
		}

		// Deleting the bitmaps must not overlap another operation on the parent, such as a stop
		// that persists them, nor a read-write NBD export of its volumes, which deletes them.
		op, err := operationlock.Create(parent.Project().Name, parent.Name(), operationlock.ActionSnapshot, false, false)
		if err != nil {
			return err
		}

		defer op.Done(nil)

		unlock, err := storagePools.LockInstanceNBD(d.state, parent)
		if err != nil {
			return err
		}

		defer unlock()

		for _, bitmapName := range []string{oldSnapName, newSnapName} {
			err = parent.DeleteBitmap(bitmapName)
			if err != nil {
				return fmt.Errorf("Failed deleting bitmap %q: %w", bitmapName, err)
			}
		}

		err = pool.RenameInstanceSnapshot(d, newSnapName, nil)
		if err != nil {
			return fmt.Errorf("Rename instance snapshot: %w", err)
		}
	} else {
		err = pool.RenameInstance(d, newName, nil)
		if err != nil {
			return fmt.Errorf("Rename instance: %w", err)
		}

		if applyTemplateTrigger {
			err = d.DeferTemplateApply(instance.TemplateTriggerRename)
			if err != nil {
				return err
			}
		}
	}

	if !d.IsSnapshot() {
		var results []string

		err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			// Rename all the instance snapshot database entries.
			results, err = tx.GetInstanceSnapshotsNames(ctx, d.project.Name, oldName)
			if err != nil {
				d.logger.Error("Failed getting instance snapshots", ctxMap)
				return fmt.Errorf("Failed getting instance snapshots: Failed getting instance snapshot names: %w", err)
			}

			for _, sname := range results {
				// Rename the snapshot.
				_, oldSnapName, _ := strings.Cut(sname, shared.SnapshotDelimiter)
				baseSnapName := filepath.Base(sname)

				err := dbCluster.RenameInstanceSnapshot(ctx, tx.Tx(), d.project.Name, oldName, oldSnapName, baseSnapName)
				if err != nil {
					d.logger.Error("Failed renaming snapshot", ctxMap)
					return err
				}
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	// Rename the instance database entry.
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		if d.IsSnapshot() {
			oldParent, oldSnap, _ := strings.Cut(oldName, shared.SnapshotDelimiter)
			_, newSnap, _ := strings.Cut(newName, shared.SnapshotDelimiter)
			return dbCluster.RenameInstanceSnapshot(ctx, tx.Tx(), d.project.Name, oldParent, oldSnap, newSnap)
		}

		return dbCluster.RenameInstance(ctx, tx.Tx(), d.project.Name, oldName, newName)
	})
	if err != nil {
		d.logger.Error("Failed renaming instance", ctxMap)
		return err
	}

	// Rename the logging path. A snapshot has none of its own.
	if !d.IsSnapshot() {
		newFullName := project.Instance(d.Project().Name, d.Name())
		_ = os.RemoveAll(shared.LogPath(newFullName))
		err = os.Rename(d.LogPath(), shared.LogPath(newFullName))
		if err != nil && !os.IsNotExist(err) {
			d.logger.Error("Failed renaming instance", ctxMap)
			return err
		}
	}

	revert := revert.New()
	defer revert.Fail()

	// Set the new name in the struct.
	d.name = newName
	revert.Add(func() { d.name = oldName })

	// Rename the backups.
	backups, err := d.Backups()
	if err != nil {
		return err
	}

	for _, backup := range backups {
		b := backup
		oldName := b.Name()
		_, backupName, _ := strings.Cut(oldName, "/")
		newName := newName + "/" + backupName

		err = b.Rename(ctx, newName)
		if err != nil {
			return err
		}

		revert.Add(func() { _ = b.Rename(context.Background(), oldName) })
	}

	// Update lease files.
	err = network.UpdateDNSMasqStatic(d.state, "")
	if err != nil {
		return err
	}

	// Reset cloud-init instance-id (causes a re-run on name changes).
	if !d.IsSnapshot() {
		err = d.resetInstanceID()
		if err != nil {
			return err
		}
	}

	// Update the backup file.
	err = d.UpdateBackupFile()
	if err != nil {
		return err
	}

	d.logger.Info("Renamed instance", ctxMap)

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotRenamed.Event(ctx, d, map[string]any{"old_name": oldName}))
	} else {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRenamed.Event(ctx, d, map[string]any{"old_name": oldName}))
	}

	revert.Success()
	return nil
}

// allowRemoveSecurityProtectionStart: security.protection.start can be removed
// from a VM when the root disk device has security.shared=true OR it is not
// attached to any other VMs.
func allowRemoveSecurityProtectionStart(state *state.State, poolName string, volumeType dbCluster.StoragePoolVolumeType, volumeName string, proj *api.Project) error {
	pool, err := storagePools.LoadByName(state, poolName)
	if err != nil {
		return err
	}

	volumeProject := project.StorageVolumeProjectFromRecord(proj, volumeType)

	var dbVolume *db.StorageVolume
	err = state.DB.Cluster.Transaction(state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, pool.ID(), volumeProject, volumeType, volumeName, true)
		return err
	})
	if err != nil {
		return fmt.Errorf(`Failed loading "%s/%s" from project %q: %w`, volumeType, volumeName, volumeProject, err)
	}

	if shared.IsFalseOrEmpty(dbVolume.Config["security.shared"]) {
		// Only check instances here, as a VM root volume cannot be part of a profile
		// when not using security.shared
		err := storagePools.VolumeUsedByInstanceDevices(state, pool.Name(), volumeProject, &dbVolume.StorageVolume, true, func(inst db.InstanceArgs, _ api.Project, _ []string) error {
			// The volume is always attached to its instance
			if proj.Name == inst.Project && volumeName == inst.Name {
				return nil
			}

			return errors.New("Cannot unset security.protection.start while the root device is attached to another instance")
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// Update the instance config.
func (d *qemu) Update(ctx context.Context, args db.InstanceArgs, actionType instance.UpdateAction) error {
	userRequested := d.isUserRequested(actionType)

	unlock, err := d.updateBackupFileLock(context.Background())
	if err != nil {
		return err
	}

	defer unlock()

	// Setup a new operation.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), operationlock.ActionUpdate, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore}, false, false)
	if err != nil {
		return fmt.Errorf("Failed creating instance update operation: %w", err)
	}

	defer op.Done(nil)

	// Setup the reverter.
	revert := revert.New()
	defer revert.Fail()

	// Set sane defaults for unset keys.
	if args.Project == "" {
		args.Project = api.ProjectDefaultName
	}

	if args.Architecture == 0 {
		args.Architecture = d.architecture
	}

	if args.Config == nil {
		args.Config = map[string]string{}
	}

	if args.Devices == nil {
		args.Devices = deviceConfig.Devices{}
	}

	if args.Profiles == nil {
		args.Profiles = []api.Profile{}
	}

	if userRequested {
		err := dbCluster.CheckGrowth(d.localConfig, args.Config, d.localDevices.CloneNative(), args.Devices.CloneNative())
		if err != nil {
			return err
		}

		// Validate the new config.
		err = instance.ValidConfig(d.state.OS, args.Config, false, d.dbType)
		if err != nil {
			return fmt.Errorf("Invalid config: %w", err)
		}

		// Validate the new devices without using expanded devices validation (expensive checks disabled).
		err = instance.ValidDevices(d.state, d.project, d.Type(), d.Name(), args.Devices, nil)
		if err != nil {
			return fmt.Errorf("Invalid devices: %w", err)
		}
	}

	var profiles []string

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Validate the new profiles.
		profiles, err = tx.GetProfileNames(ctx, args.Project)

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed getting profiles: %w", err)
	}

	checkedProfiles := []string{}
	for _, profile := range args.Profiles {
		if !slices.Contains(profiles, profile.Name) {
			return fmt.Errorf("Requested profile %q does not exist", profile.Name)
		}

		if slices.Contains(checkedProfiles, profile.Name) {
			return errors.New("Duplicate profile found in request")
		}

		checkedProfiles = append(checkedProfiles, profile.Name)
	}

	// Validate the new architecture.
	if args.Architecture != 0 {
		_, err = osarch.ArchitectureName(args.Architecture)
		if err != nil {
			return fmt.Errorf("Invalid architecture ID: %w", err)
		}
	}

	// Get a copy of the old configuration.
	oldDescription := d.Description()
	oldArchitecture := 0
	err = shared.DeepCopy(&d.architecture, &oldArchitecture)
	if err != nil {
		return err
	}

	oldEphemeral := false
	err = shared.DeepCopy(&d.ephemeral, &oldEphemeral)
	if err != nil {
		return err
	}

	oldExpandedDevices := deviceConfig.Devices{}
	err = shared.DeepCopy(&d.expandedDevices, &oldExpandedDevices)
	if err != nil {
		return err
	}

	oldExpandedConfig := map[string]string{}
	err = shared.DeepCopy(&d.expandedConfig, &oldExpandedConfig)
	if err != nil {
		return err
	}

	oldLocalDevices := deviceConfig.Devices{}
	err = shared.DeepCopy(&d.localDevices, &oldLocalDevices)
	if err != nil {
		return err
	}

	oldLocalConfig := map[string]string{}
	err = shared.DeepCopy(&d.localConfig, &oldLocalConfig)
	if err != nil {
		return err
	}

	oldProfiles := []api.Profile{}
	err = shared.DeepCopy(&d.profiles, &oldProfiles)
	if err != nil {
		return err
	}

	oldExpiryDate := d.expiryDate

	// Revert local changes if update fails.
	revert.Add(func() {
		d.description = oldDescription
		d.architecture = oldArchitecture
		d.ephemeral = oldEphemeral
		d.expandedConfig = oldExpandedConfig
		d.expandedDevices = oldExpandedDevices
		d.localConfig = oldLocalConfig
		d.localDevices = oldLocalDevices
		d.profiles = oldProfiles
		d.expiryDate = oldExpiryDate
	})

	if userRequested {
		internalConfigKeyPolicy.Apply(args.Config, oldLocalConfig)
	}

	// Apply the various changes to local vars.
	d.description = args.Description
	d.architecture = args.Architecture
	d.ephemeral = args.Ephemeral
	d.localConfig = args.Config
	d.localDevices = args.Devices
	d.profiles = args.Profiles
	d.expiryDate = args.ExpiryDate

	// Expand the config.
	err = d.expandConfig()
	if err != nil {
		return err
	}

	// Diff the configurations.
	changedConfig := util.ChangedConfigKeys(oldExpandedConfig, d.expandedConfig)

	// Diff the devices.
	removeDevices, addDevices, updateDevices, allUpdatedDeviceKeys := oldExpandedDevices.Update(d.expandedDevices, func(oldDevice deviceConfig.Device, newDevice deviceConfig.Device) []string {
		// This function needs to return a list of fields that are excluded from differences
		// between oldDevice and newDevice. The result of this is that as long as the
		// devices are otherwise identical except for the fields returned here, then the
		// device is considered to be being "updated" rather than "added & removed".
		oldDevType, err := device.LoadByType(d.state, d.Project().Name, oldDevice)
		if err != nil {
			return []string{} // Could not create Device, so this cannot be an update.
		}

		newDevType, err := device.LoadByType(d.state, d.Project().Name, newDevice)
		if err != nil {
			return []string{} // Could not create Device, so this cannot be an update.
		}

		return newDevType.UpdatableFields(oldDevType)
	})

	err = d.validateConfig(allUpdatedDeviceKeys, addDevices, removeDevices, oldExpandedDevices, changedConfig, oldExpandedConfig, actionType)
	if err != nil {
		return err
	}

	// If apparmor changed, re-validate the apparmor profile (even if not running).
	if slices.Contains(changedConfig, "raw.apparmor") {
		err = apparmor.InstanceValidate(d.state.OS, d)
		if err != nil {
			return fmt.Errorf("Parse AppArmor profile: %w", err)
		}
	}

	isRunning := d.IsRunning()

	// The bitmaps of a detached volume are not kept, as the volume can be written elsewhere before
	// it is attached again.
	// On a stopped instance the overlay of the volume is committed and its volume metadata image
	// is deleted before the device changes. This makes the detach fail when the commit fails.
	// On a running instance the detach closes the metadata disk node first, which writes the bitmaps into the image.
	// The image is therefore deleted afterwards.
	if !isRunning {
		err = d.removeDetachedMetadataImages(removeDevices)
		if err != nil {
			return err
		}
	}

	// Use the device interface to apply update changes.
	devlxdEvents, rootDiskUpdate, err := d.devicesUpdate(d, removeDevices, addDevices, updateDevices, oldExpandedDevices, isRunning, userRequested)
	if err != nil {
		return err
	}

	if isRunning {
		err = d.removeDetachedMetadataImages(removeDevices)
		if err != nil {
			return err
		}
	}

	cpuLimitWasChanged := false

	// Raises of the vCPUs or memory are applied after every other live change, as they are only
	// reverted if the guest gives the resources back. See the end of the update.
	var cpuRaise func() error
	var memoryRaise func() error

	if isRunning {
		// Re-generate the agent mounts file so that it reflects the current devices set.
		// This way if a directory disk is added immediately after VM start but before the lxd-agent has
		// started in the guest (such that it misses the devlxd notification event), the agent will still
		// be able to see the mount config for the new disk when it starts.
		err = d.generateAgentMountsFile()
		if err != nil {
			return fmt.Errorf("Failed generating agent mounts file: %w", err)
		}

		// Only certain keys can be changed on a running VM.
		liveUpdateKeys := []string{
			"cluster.evacuate",
			"limits.memory",
			"security.agent.metrics",
			"boot.mode",
			"security.devlxd",
			"security.devlxd.images",
			"security.devlxd.management.volumes",
			"placement.group",
		}

		liveUpdateKeyPrefixes := []string{
			"boot.",
			"cloud-init.",
			"environment.",
			"image.",
			"snapshots.",
			"user.",
			"volatile.",
		}

		isLiveUpdatable := func(key string) bool {
			// Skip container config keys for VMs
			_, ok := instancetype.InstanceConfigKeysContainer[key]
			if ok {
				return true
			}

			if key == "limits.cpu" {
				return d.architectureSupportsCPUHotplug()
			}

			if slices.Contains(liveUpdateKeys, key) {
				return true
			}

			if shared.StringHasPrefix(key, liveUpdateKeyPrefixes...) {
				return true
			}

			return false
		}

		// Check only keys that support live update have changed.
		for _, key := range changedConfig {
			if !isLiveUpdatable(key) {
				return fmt.Errorf("Key %q cannot be updated when VM is running", key)
			}
		}

		// Apply live update for each key.
		for _, key := range changedConfig {
			value := d.expandedConfig[key]

			switch key {
			case "limits.cpu":
				oldValue := oldExpandedConfig["limits.cpu"]
				oldLimit := 1

				if oldValue != "" {
					oldLimit, err = strconv.Atoi(oldValue)
					if err != nil {
						return fmt.Errorf("Cannot update key %q when using CPU pinning and the VM is running", key)
					}
				}

				// If the key is being unset, set it to default value.
				if value == "" {
					value = "1"
				}

				limit, err := strconv.Atoi(value)
				if err != nil {
					return errors.New("Cannot change CPU pinning when VM is running")
				}

				cpuLimitWasChanged = true

				if limit <= oldLimit {
					err = d.setCPUs(limit)
					if err != nil {
						return fmt.Errorf("Failed updating cpu limit: %w", err)
					}

					break
				}

				// Check the raise can be applied now, and apply it last.
				err = d.checkCPUsAvailable(limit)
				if err != nil {
					return fmt.Errorf("Failed updating cpu limit: %w", err)
				}

				cpuRaise = func() error {
					// The vCPUs hotplugged before a failure are unplugged by setCPUs itself.
					err := d.setCPUs(limit)
					if err != nil {
						return fmt.Errorf("Failed updating cpu limit: %w", err)
					}

					revert.Add(func() {
						err := d.setCPUs(oldLimit)
						if err != nil {
							d.logger.Error("Failed reverting cpu limit", logger.Ctx{"limit": oldLimit, "err": err})
						}
					})

					return nil
				}

			case "limits.memory":
				apply, undo, raise, err := d.updateMemoryLimit(value)
				if err != nil {
					return fmt.Errorf("Failed updating memory limit: %w", err)
				}

				if apply == nil {
					break
				}

				if raise {
					memoryRaise = func() error {
						// The balloon may have been resized even if waiting for the guest failed.
						revert.Add(undo)

						return apply()
					}

					break
				}

				err = apply()
				if err != nil {
					return fmt.Errorf("Failed updating memory limit: %w", err)
				}

			case "boot.mode":
				// Defer rebuilding nvram until next start.
				d.localConfig["volatile.apply_nvram"] = "true"
			case "security.devlxd":
				err = d.advertiseVsockAddress()
				if err != nil {
					return err
				}
			}
		}
	}

	if d.architectureSupportsUEFI(d.architecture) && slices.Contains(changedConfig, "boot.mode") {
		// setupNvram() requires instance's config volume to be mounted.
		// The easiest way to detect that is to check if instance is running.
		// TODO: extend storage API to be able to check if volume is already mounted?
		if !isRunning {
			// Mount the instance's config volume.
			_, err := d.mount()
			if err != nil {
				return err
			}

			defer func() { _ = d.unmount() }()
		}

		// Re-generate the NVRAM.
		instanceRoot, err := d.OpenRoot()
		if err != nil {
			return err
		}

		defer func() { _ = instanceRoot.Close() }()

		err = d.setupNvram(instanceRoot)
		if err != nil {
			return err
		}
	}

	// Re-generate the instance-id if needed.
	if !d.IsSnapshot() && d.needsNewInstanceID(changedConfig, oldExpandedDevices) {
		err = d.resetInstanceID()
		if err != nil {
			return err
		}
	}

	// If the instance is now assigned to a "placement.group", remove any previous "volatile.cluster.group".
	// This ensures the placement group takes precedence and avoids stale cluster group targeting during evacuation.
	if d.expandedConfig["placement.group"] != "" {
		if oldLocalConfig["volatile.cluster.group"] != "" {
			delete(d.localConfig, "volatile.cluster.group")
		}
	}

	// Apply the raised vCPUs and memory. Both depend on the guest, which can make them fail, so they
	// must run before the root disk update below. On failure, they are reverted.
	if cpuRaise != nil {
		err = cpuRaise()
		if err != nil {
			return err
		}
	}

	if memoryRaise != nil {
		err = memoryRaise()
		if err != nil {
			return fmt.Errorf("Failed updating memory limit: %w", err)
		}
	}

	// Update the root disk last, as a resize cannot be reverted. Only the database write may fail
	// after this point: do not add any step here whose outcome the guest or the user controls.
	err = rootDiskUpdate()
	if err != nil {
		return err
	}

	// A user change of the instance itself was checked against the project restrictions and limits before it
	// was applied, but the project or its profiles may have changed since. An update that only applies changed
	// profiles was checked by the profile update.
	checkProject := userRequested && instanceOwnConfigChanged(oldLocalConfig, d.localConfig, oldLocalDevices, d.localDevices, oldProfiles, d.profiles)

	// Finally, apply the changes to the database.
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Snapshots should update only their descriptions and expiry date.
		if d.IsSnapshot() {
			return tx.UpdateInstanceSnapshot(d.id, d.description, d.expiryDate)
		}

		object, err := dbCluster.GetInstance(ctx, tx.Tx(), d.project.Name, d.name)
		if err != nil {
			return err
		}

		// Do not write to another instance that took over the name.
		if object.ID != d.id {
			return api.StatusErrorf(http.StatusConflict, "Instance %q in project %q was replaced by another instance", d.name, d.project.Name)
		}

		object.Description = d.description
		object.Architecture = d.architecture
		object.Ephemeral = d.ephemeral
		object.ExpiryDate = sql.NullTime{Time: d.expiryDate, Valid: true}

		err = dbCluster.UpdateInstance(ctx, tx.Tx(), d.project.Name, d.name, *object)
		if err != nil {
			return err
		}

		err = dbCluster.UpdateInstanceConfig(ctx, tx.Tx(), int64(object.ID), d.localConfig)
		if err != nil {
			return err
		}

		// Do not store initial.* device config keys in database.
		initialDevicesConfig := d.localDevices.CutInitialConfig()
		defer func() { initialDevicesConfig.Copy(d.localDevices) }() // Restore after DB transaction.

		devices, err := dbCluster.APIToDevices(d.localDevices.CloneNative())
		if err != nil {
			return err
		}

		err = dbCluster.UpdateInstanceDevices(ctx, tx.Tx(), int64(object.ID), devices)
		if err != nil {
			return err
		}

		profileNames := make([]string, 0, len(d.profiles))
		for _, profile := range d.profiles {
			profileNames = append(profileNames, profile.Name)
		}

		err = dbCluster.UpdateInstanceProfiles(ctx, tx.Tx(), object.ID, object.Project, profileNames)
		if err != nil {
			return err
		}

		if checkProject {
			return limits.CheckProject(ctx, d.state.GlobalConfig, tx, d.project.Name)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed updating database: %w", err)
	}

	err = d.UpdateBackupFile()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed writing backup file: %w", err)
	}

	// Changes have been applied and recorded, do not revert if an error occurs from here.
	revert.Success()

	if cpuLimitWasChanged {
		// Trigger a scheduler rebalance after DB changes made.
		cgroup.TaskSchedulerTrigger(d.dbType, d.name, "changed")
	}

	if isRunning {
		// Send devlxd notifications only for user.* key changes
		for _, key := range changedConfig {
			if !strings.HasPrefix(key, "user.") {
				continue
			}

			msg := map[string]any{
				"key":       key,
				"old_value": oldExpandedConfig[key],
				"value":     d.expandedConfig[key],
			}

			err = d.devlxdEventSend("config", msg)
			if err != nil {
				return err
			}
		}

		// Device events.
		for _, event := range devlxdEvents {
			err = d.devlxdEventSend("device", event)
			if err != nil {
				return err
			}
		}
	}

	if userRequested {
		if d.isSnapshot {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotUpdated.Event(ctx, d, nil))
		} else {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceUpdated.Event(ctx, d, nil))
		}
	}

	return nil
}

// updateMemoryLimit checks that the memory limit of the running VM can be set to newLimit by resizing the balloon
// device. It returns a function that resizes it, or nil if there is nothing to do, a function that sets the balloon
// back to its current size, and whether this raises the memory.
func (d *qemu) updateMemoryLimit(newLimit string) (apply func() error, undo func(), raise bool, err error) {
	if newLimit == "" {
		return nil, nil, false, nil
	}

	if shared.IsTrue(d.expandedConfig["limits.memory.hugepages"]) {
		return nil, nil, false, errors.New("Cannot live update memory limit when using huge pages")
	}

	// Check new size string is valid and convert to bytes.
	newSizeBytes, err := parseMemoryStr(newLimit)
	if err != nil {
		return nil, nil, false, fmt.Errorf("Invalid memory size: %w", err)
	}

	newSizeMB := newSizeBytes / 1024 / 1024

	// Connect to the monitor.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return nil, nil, false, err // The VM is not running as no monitor socket available.
	}

	baseSizeBytes, err := monitor.GetMemorySizeBytes()
	if err != nil {
		return nil, nil, false, err
	}

	baseSizeMB := baseSizeBytes / 1024 / 1024

	curSizeBytes, err := monitor.GetMemoryBalloonSizeBytes()
	if err != nil {
		return nil, nil, false, err
	}

	curSizeMB := curSizeBytes / 1024 / 1024

	if curSizeMB == newSizeMB {
		return nil, nil, false, nil
	} else if baseSizeMB < newSizeMB {
		return nil, nil, false, fmt.Errorf("Cannot increase memory size beyond boot time size when VM is running (Boot time size %dMiB, new size %dMiB)", baseSizeMB, newSizeMB)
	}

	oldSizeBytes := curSizeBytes
	undo = func() {
		err := monitor.SetMemoryBalloonSizeBytes(oldSizeBytes)
		if err != nil {
			d.logger.Error("Failed reverting memory limit", logger.Ctx{"size": oldSizeBytes, "err": err})
		}
	}

	apply = func() error {
		// Set effective memory size.
		err := monitor.SetMemoryBalloonSizeBytes(newSizeBytes)
		if err != nil {
			return err
		}

		// Changing the memory balloon can take time, so poll the effectice size to check it has shrunk within 1%
		// of the target size, which we then take as success (it may still continue to shrink closer to target).
		for range 10 {
			curSizeBytes, err = monitor.GetMemoryBalloonSizeBytes()
			if err != nil {
				return err
			}

			curSizeMB = curSizeBytes / 1024 / 1024

			var diff int64
			if curSizeMB < newSizeMB {
				diff = newSizeMB - curSizeMB
			} else {
				diff = curSizeMB - newSizeMB
			}

			if diff <= (newSizeMB / 100) {
				return nil // We reached to within 1% of our target size.
			}

			time.Sleep(500 * time.Millisecond)
		}

		return fmt.Errorf("Failed setting memory to %dMiB (currently %dMiB) as it was taking too long", newSizeMB, curSizeMB)
	}

	return apply, undo, newSizeMB > oldSizeBytes/1024/1024, nil
}

func (d *qemu) cleanup() {
	// Unmount any leftovers
	_ = d.removeUnixDevices()
	_ = d.removeDiskDevices()

	// Remove the security profiles
	_ = apparmor.InstanceDelete(d.state.OS, d)

	// Remove the devices path
	_ = os.Remove(d.DevicesPath())

	// Remove the shmounts path
	_ = os.RemoveAll(d.ShmountsPath())
}

// cleanupDevices performs any needed device cleanup steps when instance is stopped.
// Must be called before root volume is unmounted.
func (d *qemu) cleanupDevices() {
	// Clear up the config drive virtiofsd process.
	err := device.DiskVMVirtiofsdStop(d.configVirtiofsdPaths())
	if err != nil {
		d.logger.Warn("Failed cleaning up config drive virtiofsd", logger.Ctx{"err": err})
	}

	// Clear up the config drive mount.
	err = d.configDriveMountPathClear()
	if err != nil {
		d.logger.Warn("Failed cleaning up config drive mount", logger.Ctx{"err": err})
	}

	for _, entry := range d.expandedDevices.Reversed() {
		dev, err := d.deviceLoad(d, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			// Just log an error, but still allow the device to be stopped if usable device returned.
			d.logger.Error("Failed stop validation for device", logger.Ctx{"device": entry.Name, "err": err})
		}

		// If a usable device was returned from deviceLoad try to stop anyway, even if validation fails.
		// This allows for the scenario where a new version of LXD has additional validation restrictions
		// than older versions and we still need to allow previously valid devices to be stopped even if
		// they are no longer considered valid.
		if dev != nil {
			err = d.deviceStop(dev, false, "")
			if err != nil {
				d.logger.Error("Failed stopping device", logger.Ctx{"device": dev.Name(), "err": err})
			}
		}
	}
}

func (d *qemu) init() error {
	// Compute the expanded config and device list.
	err := d.expandConfig()
	if err != nil {
		return err
	}

	return nil
}

// Delete the instance.
func (d *qemu) Delete(ctx context.Context, force bool, diskVolumesMode string, progressReporter ioprogress.ProgressReporter) error {
	return d.deleteCommon(ctx, d, force, diskVolumesMode, progressReporter)
}

// Delete the instance without creating an operation lock.
func (d *qemu) delete(ctx context.Context, force bool) error {
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
	}

	if d.isSnapshot {
		d.logger.Info("Deleting instance snapshot", ctxMap)
	} else {
		d.logger.Info("Deleting instance", ctxMap)
	}

	// Check if instance is delete protected.
	if !force && shared.IsTrue(d.expandedConfig["security.protection.delete"]) && !d.IsSnapshot() {
		return errors.New("Instance is protected from being deleted")
	}

	err := d.checkRootVolumeNotInUse()
	if err != nil {
		return err
	}

	// Delete any persistent warnings for instance.
	err = d.warningsDelete()
	if err != nil {
		return err
	}

	// Attempt to initialize storage interface for the instance.
	pool, err := d.getStoragePool()
	if err != nil && !response.IsNotFoundError(err) {
		return err
	} else if pool != nil {
		if d.IsSnapshot() {
			// Remove snapshot volume and database record.
			err = pool.DeleteInstanceSnapshot(d, nil)
			if err != nil {
				return err
			}
		} else {
			// Remove all snapshots.
			err := d.deleteSnapshots(func(snapInst instance.Instance) error {
				return snapInst.(*qemu).delete(ctx, true) // Internal delete function that does not lock.
			})
			if err != nil {
				return fmt.Errorf("Failed deleting instance snapshots: %w", err)
			}

			// Remove the storage volume and database records.
			err = pool.DeleteInstance(d, nil)
			if err != nil {
				return err
			}
		}
	}

	// Perform other cleanup steps if not snapshot.
	if !d.IsSnapshot() {
		// Remove all backups.
		backups, err := d.Backups()
		if err != nil {
			return err
		}

		for _, backup := range backups {
			err = backup.Delete(ctx)
			if err != nil {
				return err
			}
		}

		// Run device removal function for each device.
		d.devicesRemove(d)

		// Clean things up.
		d.cleanup()

		// Remove the log directory. Not handled by cleanup() as that is
		// also called during Rename() where logs should be preserved.
		_ = os.RemoveAll(d.LogPath())
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Remove the database record of the instance or snapshot instance.
		return tx.DeleteInstance(ctx, d.Project().Name, d.Name())
	})
	if err != nil {
		d.logger.Error("Failed deleting instance entry", logger.Ctx{"project": d.Project().Name})
		return err
	}

	if d.isSnapshot {
		d.logger.Info("Deleted instance snapshot", ctxMap)
	} else {
		d.logger.Info("Deleted instance", ctxMap)
	}

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotDeleted.Event(ctx, d, nil))
	} else {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceDeleted.Event(ctx, d, nil))
	}

	return nil
}

// Export publishes the instance.
func (d *qemu) Export(w io.Writer, properties map[string]string, expiration time.Time, tracker *ioprogress.ProgressTracker) (api.ImageMetadata, error) {
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
	}

	meta := api.ImageMetadata{}

	if d.IsRunning() {
		return meta, errors.New("Cannot export a running instance as an image")
	}

	d.logger.Info("Exporting instance", ctxMap)

	// Start the storage.
	mountInfo, err := d.mount()
	if err != nil {
		d.logger.Error("Failed exporting instance", ctxMap)
		return meta, err
	}

	defer func() { _ = d.unmount() }()

	// Create the tarball.
	tarWriter := instancewriter.NewInstanceTarWriter(w, nil)

	// Path inside the tar image is the pathname starting after cDir.
	cDir := d.Path()
	offset := len(cDir) + 1

	writeToTar := func(root *os.Root) filepath.WalkFunc {
		rootName := root.Name()
		return func(path string, _ os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			relPath, err := filepath.Rel(rootName, path)
			if err != nil {
				return err
			}

			err = tarWriter.WriteFileInRoot(path[offset:], root, relPath, false)
			if err != nil {
				d.logger.Debug("Error tarring up", logger.Ctx{"path": path, "err": err})
				return err
			}

			return nil
		}
	}

	instanceRoot, err := d.OpenRoot()
	if err != nil {
		_ = tarWriter.Close()
		d.logger.Error("Failed exporting instance", ctxMap)
		return meta, err
	}

	defer func() { _ = instanceRoot.Close() }()

	metadataFile, err := filesystem.OpenRegularFileNoFollowInRoot(instanceRoot, "metadata.yaml")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = tarWriter.Close()
		d.logger.Error("Failed exporting instance", ctxMap)
		return meta, err
	}

	var fnam string
	var existingMetadata *api.ImageMetadata

	if metadataFile != nil {
		defer func() { _ = metadataFile.Close() }()

		// Parse the metadata file.
		existingMetadata, err = ParseImageMetadataFile(metadataFile)
		if err != nil {
			_ = tarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return meta, err
		}

		fnam = filepath.Join(instanceRoot.Name(), "metadata.yaml")
	}

	if existingMetadata == nil {
		// Generate a new metadata.yaml.
		tempDir, err := os.MkdirTemp("", "lxd_lxd_metadata_")
		if err != nil {
			_ = tarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return meta, err
		}

		defer func() { _ = os.RemoveAll(tempDir) }()

		// Get the instance's architecture.
		var arch string
		if d.IsSnapshot() {
			parentName, _, _ := api.GetParentAndSnapshotName(d.name)
			parent, err := instance.LoadByProjectAndName(d.state, d.project.Name, parentName)
			if err != nil {
				_ = tarWriter.Close()
				d.logger.Error("Failed exporting instance", ctxMap)
				return meta, err
			}

			arch, _ = osarch.ArchitectureName(parent.Architecture())
		} else {
			arch, _ = osarch.ArchitectureName(d.architecture)
		}

		if arch == "" {
			arch, err = osarch.ArchitectureName(d.state.OS.Architectures[0])
			if err != nil {
				d.logger.Error("Failed exporting instance", ctxMap)
				return meta, err
			}
		}

		// Fill in the metadata.
		meta.Architecture = arch
		meta.CreationDate = time.Now().UTC().Unix()
		meta.Properties = properties
		if !expiration.IsZero() {
			meta.ExpiryDate = expiration.UTC().Unix()
		}

		data, err := yaml.Marshal(&meta)
		if err != nil {
			_ = tarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return meta, err
		}

		// Write the actual file.
		fnam = filepath.Join(tempDir, "metadata.yaml")
		err = os.WriteFile(fnam, data, 0644)
		if err != nil {
			_ = tarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return meta, err
		}

		err = tarWriter.WriteFile("metadata.yaml", fnam, false)
		if err != nil {
			_ = tarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return meta, err
		}
	} else {
		meta = *existingMetadata

		if !expiration.IsZero() {
			meta.ExpiryDate = expiration.UTC().Unix()
		}

		if properties != nil {
			meta.Properties = properties
		}

		if properties != nil || !expiration.IsZero() {
			// Generate a new metadata.yaml.
			tempDir, err := os.MkdirTemp("", "lxd_lxd_metadata_")
			if err != nil {
				_ = tarWriter.Close()
				d.logger.Error("Failed exporting instance", ctxMap)
				return meta, err
			}

			defer func() { _ = os.RemoveAll(tempDir) }()

			data, err := yaml.Marshal(&meta)
			if err != nil {
				_ = tarWriter.Close()
				d.logger.Error("Failed exporting instance", ctxMap)
				return meta, err
			}

			// Write the actual file.
			fnam = filepath.Join(tempDir, "metadata.yaml")
			err = os.WriteFile(fnam, data, 0644)
			if err != nil {
				_ = tarWriter.Close()
				d.logger.Error("Failed exporting instance", ctxMap)
				return meta, err
			}
		}

		// In both sub-cases the desired tar entry name is always "metadata.yaml".
		err = tarWriter.WriteFile("metadata.yaml", fnam, false)
		if err != nil {
			_ = tarWriter.Close()
			d.logger.Debug("Error writing to tarfile", logger.Ctx{"err": err})
			d.logger.Error("Failed exporting instance", ctxMap)
			return meta, err
		}
	}

	// Convert from raw to qcow2 and add to tarball.
	tmpPath, err := os.MkdirTemp(d.state.ImagesStoragePath(d.project.Name), "lxd_export_")
	if err != nil {
		return meta, err
	}

	defer func() { _ = os.RemoveAll(tmpPath) }()

	devSource, isPath := mountInfo.DevSource.(deviceConfig.DevSourcePath)

	if !isPath {
		return meta, fmt.Errorf("Unhandled DevSource type %T", mountInfo.DevSource)
	}

	if devSource.Path == "" {
		return meta, errors.New("No disk path available from mount")
	}

	fPath := tmpPath + "/rootfs.img"

	// Convert to qcow2 image.
	cmd := []string{
		"nice", "-n19", // Run with low priority to reduce CPU impact on other processes.
		"qemu-img", "convert", "-p", "-f", "raw", "-O", "qcow2", "-c",
	}

	revert := revert.New()
	defer revert.Fail()

	// Check for Direct I/O support.
	from, err := os.OpenFile(devSource.Path, unix.O_DIRECT|unix.O_RDONLY, 0)
	if err == nil {
		cmd = append(cmd, "-T", "none")
		_ = from.Close()
	}

	to, err := os.OpenFile(fPath, unix.O_DIRECT|unix.O_CREAT, 0)
	if err == nil {
		cmd = append(cmd, "-t", "none")
		_ = to.Close()
	}

	revert.Add(func() { _ = os.Remove(fPath) })

	cmd = append(cmd, devSource.Path, fPath)

	_, err = apparmor.QemuImg(d.state.OS, cmd, devSource.Path, fPath, tracker)
	if err != nil {
		return meta, fmt.Errorf("Failed converting instance to qcow2: %w", err)
	}

	imgOffset := len(tmpPath) + 1
	err = tarWriter.WriteFile(fPath[imgOffset:], fPath, false)
	if err != nil {
		return meta, err
	}

	// Include all the templates.
	templatesExportRoot, err := d.OpenTemplates()
	if err != nil {
		d.logger.Error("Failed exporting instance", ctxMap)
		return meta, err
	}

	defer func() { _ = templatesExportRoot.Close() }()

	fnam = templatesExportRoot.Name()

	err = filepath.Walk(fnam, writeToTar(templatesExportRoot))
	if err != nil {
		d.logger.Error("Failed exporting instance", ctxMap)
		return meta, err
	}

	err = tarWriter.Close()
	if err != nil {
		d.logger.Error("Failed exporting instance", ctxMap)
		return meta, err
	}

	revert.Success()
	d.logger.Info("Exported instance", ctxMap)
	return meta, nil
}

// MigrateSend controls the sending side of a migration.
func (d *qemu) MigrateSend(ctx context.Context, args instance.MigrateSendArgs, progressReporter ioprogress.ProgressReporter) (err error) {
	d.logger.Info("Migration send starting")
	defer d.logger.Info("Migration send stopped")

	// Check for stateful support.
	if args.Live && shared.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) {
		return errors.New("Stateful migration requires migration.stateful to be set to true")
	}

	// Setup a new operation, unless the caller already holds the instance operation and releases it itself.
	var op *operationlock.InstanceOperation
	if args.InstanceOperation == nil {
		op, err = operationlock.CreateWaitGet(d.Project().Name, d.Name(), operationlock.ActionMigrate, nil, false, true)
		if err != nil {
			return err
		}
	}

	// An NBD export changes the volumes that the migration transfers.
	unlockNBD, err := storagePools.LockInstanceNBD(d.state, d)
	if err != nil {
		op.Done(err)
		return err
	}

	defer unlockNBD()

	err = storagePools.CommitInstanceDiskOverlays(d)
	if err != nil {
		op.Done(err)
		return err
	}

	// Wait for essential migration connections before negotiation.
	connectionsCtx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	filesystemConn, err := args.FilesystemConn(connectionsCtx)
	if err != nil {
		op.Done(err)
		return err
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		err := fmt.Errorf("Failed loading instance: %w", err)
		op.Done(err)
		return err
	}

	// The refresh argument passed to MigrationTypes() is always set
	// to false here. The migration source/sender doesn't need to care whether
	// or not it's doing a refresh as the migration sink/receiver will know
	// this, and adjust the migration types accordingly.
	poolMigrationTypes := pool.MigrationTypes(storagePools.InstanceContentType(d), false, args.Snapshots)
	if len(poolMigrationTypes) == 0 {
		err := errors.New("No source migration types available")
		op.Done(err)
		return err
	}

	// Convert the pool's migration type options to an offer header to target.
	// Populate the Fs, ZfsFeatures and RsyncFeatures fields.
	offerHeader := migration.TypesToHeader(poolMigrationTypes...)

	// Offer to send index header.
	indexHeaderVersion := migration.IndexHeaderVersion
	offerHeader.IndexHeaderVersion = &indexHeaderVersion

	// For VMs, send block device size hint in offer header so that target can create the volume the same size.
	blockSize, err := storagePools.InstanceDiskBlockSize(pool, d, progressReporter)
	if err != nil {
		err := fmt.Errorf("Failed getting source disk size: %w", err)
		op.Done(err)
		return err
	}

	d.logger.Debug("Set migration offer volume size", logger.Ctx{"blockSize": blockSize})
	offerHeader.VolumeSize = &blockSize

	// The index frame lists the custom volumes that will follow the root volume, so the target can check the
	// devices it deferred before any data moves. In root mode the list is empty and the frame is unchanged.
	// A live request never carries custom volumes, so it lists none whatever the mode.
	diskVolumesMode := args.DiskVolumesMode
	if args.Live {
		diskVolumesMode = api.DiskVolumesModeRoot
	}

	volsConfig, err := d.migrationCustomVolumes(d, pool, diskVolumesMode, args.Snapshots, progressReporter)
	if err != nil {
		op.Done(err)
		return err
	}

	srcConfig, err := pool.GenerateInstanceBackupConfig(d, args.Snapshots, volsConfig, progressReporter)
	if err != nil {
		err := fmt.Errorf("Failed generating instance migration config: %w", err)
		op.Done(err)
		return err
	}

	// If we are copying snapshots, retrieve a list of snapshots from source volume.
	if args.Snapshots {
		offerHeader.SnapshotNames = make([]string, 0, len(srcConfig.Snapshots))
		offerHeader.Snapshots = make([]*migration.Snapshot, 0, len(srcConfig.Snapshots))

		for i := range srcConfig.Snapshots {
			if srcConfig.Snapshots[i] == nil {
				err := fmt.Errorf("Invalid snapshot information for snapshot index %d", i)
				op.Done(err)
				return err
			}

			offerHeader.SnapshotNames = append(offerHeader.SnapshotNames, srcConfig.Snapshots[i].Name)
			offerHeader.Snapshots = append(offerHeader.Snapshots, instance.SnapshotToProtobuf(srcConfig.Snapshots[i]))
		}
	}

	// Offer QEMU to QEMU live state transfer state transfer feature.
	// If the request is for live migration, then offer that live QEMU to QEMU state transfer can proceed.
	// Otherwise LXD will fallback to doing stateful stop, migrate, and then stateful start, which will still
	// fulfil the "live" part of the request, albeit with longer pause of the instance during the process.
	if args.Live {
		offerHeader.Criu = migration.CRIUType_VM_QEMU.Enum()
	}

	// Send offer to target.
	d.logger.Debug("Sending migration offer to target")
	err = args.ControlSend(offerHeader)
	if err != nil {
		err := fmt.Errorf("Failed sending migration offer header: %w", err)
		op.Done(err)
		return err
	}

	// Receive response from target.
	d.logger.Debug("Waiting for migration offer response from target")
	respHeader := &migration.MigrationHeader{}
	err = args.ControlReceive(respHeader)
	if err != nil {
		err := fmt.Errorf("Failed receiving migration offer response: %w", err)
		op.Done(err)
		return err
	}

	d.logger.Debug("Got migration offer response from target")

	// Negotiated migration types.
	migrationTypes, err := migration.MatchTypes(respHeader, migration.MigrationFSType_RSYNC, poolMigrationTypes)
	if err != nil {
		err := fmt.Errorf("Failed negotiating migration type: %w", err)
		op.Done(err)
		return err
	}

	// A metadata-only response means the target expects the data to be mirrored already. Refuse if
	// this pool does not mirror the project, because then the data was never transferred.
	if respHeader.GetMetadataOnly() && !pool.Driver().ReplicatesProject(d.Project().Name) {
		err := fmt.Errorf("The target holds a mirror of instance %q but storage pool %q does not carry %s", d.Name(), pool.Name(), storageDrivers.CephReplicatorPoolKey(d.Project().Name))
		op.Done(err)
		return err
	}

	volSourceArgs := &migration.VolumeSourceArgs{
		IndexHeaderVersion: respHeader.GetIndexHeaderVersion(), // Enable index header frame if supported.
		Name:               d.Name(),
		MigrationType:      migrationTypes[0],
		Snapshots:          offerHeader.SnapshotNames,
		TrackProgress:      true,
		Refresh:            respHeader.GetRefresh(),
		AllowInconsistent:  args.AllowInconsistent,
		VolumeOnly:         !args.Snapshots,
		Info:               &migration.Info{Config: srcConfig},
		ClusterMove:        args.ClusterMoveSourceName != "",
		MetadataOnly:       respHeader.GetMetadataOnly(),
	}

	// Only send the snapshots that the target requests when refreshing.
	if respHeader.GetRefresh() {
		rootVol, err := volSourceArgs.Info.Config.RootVolume()
		if err != nil {
			return fmt.Errorf("Failed getting the root volume: %w", err)
		}

		err = migration.ValidateRequestedSnapshots(offerHeader.SnapshotNames, respHeader.GetSnapshotNames())
		if err != nil {
			err := fmt.Errorf("Failed validating snapshots requested by target: %w", err)
			op.Done(err)
			return err
		}

		volSourceArgs.Snapshots = respHeader.GetSnapshotNames()
		allSnapshots := rootVol.Snapshots

		// Ensure that only the requested snapshots are included in the migration index header.
		rootVol.Snapshots = make([]*api.StorageVolumeSnapshot, 0, len(volSourceArgs.Snapshots))
		for i := range allSnapshots {
			if slices.Contains(volSourceArgs.Snapshots, allSnapshots[i].Name) {
				rootVol.Snapshots = append(rootVol.Snapshots, allSnapshots[i])
			}
		}
	}

	// Detect whether the far side has chosen to use QEMU to QEMU live state transfer mode, and if so then
	// wait for the connection to be established.
	var stateConn io.ReadWriteCloser
	if args.Live && respHeader.Criu != nil && *respHeader.Criu == migration.CRIUType_VM_QEMU {
		stateConn, err = args.StateConn(connectionsCtx)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	g, ctx := errgroup.WithContext(ctx)

	// Start control connection monitor.
	g.Go(func() error {
		d.logger.Debug("Migrate send control monitor started")
		defer d.logger.Debug("Migrate send control monitor finished")

		controlResult := make(chan error, 1) // Buffered to allow go routine to end if no readers.

		// This will read the result message from the target side and detect disconnections.
		go func() {
			resp := migration.MigrationControl{}
			err := args.ControlReceive(&resp)
			if err != nil {
				err = fmt.Errorf("Error reading migration control target: %w", err)
			} else if !resp.GetSuccess() {
				err = fmt.Errorf("Error from migration control target: %s", resp.GetMessage())
			}

			controlResult <- err
		}()

		// End as soon as we get control message/disconnection from the target side or a local error.
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case err = <-controlResult:
		}

		return err
	})

	// Start error monitoring routine, this will detect when an error is returned from the other routines,
	// and if that happens it will disconnect the migration connections which will trigger the other routines
	// to finish.
	go func() {
		<-ctx.Done()
		args.Disconnect()
	}()

	g.Go(func() error {
		d.logger.Debug("Migrate send transfer started")
		defer d.logger.Debug("Migrate send transfer finished")

		var err error

		// Start live state transfer using state connection if supported.
		if stateConn != nil {
			// When performing intra-cluster same-name move, take steps to prevent corruption
			// of volatile device config keys during start & stop of instance on source/target.
			if args.ClusterMoveSourceName == d.name {
				// Disable VolatileSet from persisting changes to the database.
				// This is so the volatile changes written by the running receiving member
				// are not lost when the source instance is stopped.
				d.volatileSetPersistDisable = true

				// Store a reference to this instance (which has the old volatile settings)
				// to allow the onStop hook to pick it up, which allows the devices being
				// stopped to access their volatile settings stored when the instance
				// originally started on this cluster member.
				instanceRefSet(d)
				defer instanceRefClear(d)
			}

			err = d.migrateSendLive(ctx, pool, args.ClusterMoveSourceName, blockSize, filesystemConn, stateConn, volSourceArgs, progressReporter)
			if err != nil {
				return err
			}
		} else {
			// Perform stateful stop if live state transfer is not supported by target.
			if args.Live {
				err = d.Stop(ctx, true)
				if err != nil {
					return fmt.Errorf("Failed statefully stopping instance: %w", err)
				}
			}

			err = pool.MigrateInstance(ctx, d, filesystemConn, volSourceArgs, progressReporter)
			if err != nil {
				return err
			}

			// A live request keeps writing to the volumes, and a live request that falls back to a
			// stateful stop still skips the device deferral on the target, so custom volumes never
			// travel with a live migration.
			if respHeader.GetIndexHeaderVersion() >= migration.IndexHeaderVersionCustomVolumes && args.ClusterMoveSourceName == "" && !args.Live {
				// The same list the index frame announced, so the target receives exactly what it was told to expect.
				err := d.migrateSendCustomVolumes(filesystemConn, respHeader.GetIndexHeaderVersion(), args.Snapshots, volsConfig, progressReporter)
				if err != nil {
					return err
				}
			}
		}

		return nil
	})

	// Wait for routines to finish and collect first error.
	{
		err := g.Wait()
		if err != nil {
			op.Done(err)
			return err
		}

		err = d.postMigrateSendCommon(d, args.ClusterMoveSourceName)
		if err != nil {
			d.logger.Error("Post-migration steps failed on source", logger.Ctx{"err": err})
		}

		op.Done(nil)
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceMigrated.Event(ctx, d, nil))
		return nil
	}
}

// migrateSendLive performs live migration send process.
func (d *qemu) migrateSendLive(ctx context.Context, pool storagePools.Pool, clusterMoveSourceName string, rootDiskSize int64, filesystemConn io.ReadWriteCloser, stateConn io.ReadWriteCloser, volSourceArgs *migration.VolumeSourceArgs, progressReporter ioprogress.ProgressReporter) error {
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	rootDiskName := "lxd_root"                  // Name of source disk device to sync from
	nbdTargetDiskName := "lxd_root_nbd"         // Name of NBD disk device added to local VM to sync to.
	rootSnapshotDiskName := "lxd_root_snapshot" // Name of snapshot disk device to use.

	// If we are performing an intra-cluster member move on a Ceph storage pool then we can treat this as
	// shared storage and avoid needing to sync the root disk.
	sharedStorage := clusterMoveSourceName != "" && pool.Driver().Info().Remote

	revert := revert.New()

	// Non-shared storage snapshot setup.
	if !sharedStorage {
		// Setup migration capabilities.
		capabilities := map[string]bool{
			// Automatically throttle down the guest to speed up convergence of RAM migration.
			"auto-converge": true,

			// Allow the migration to be paused after the source qemu releases the block devices but
			// before the serialisation of the device state, to avoid a race condition between
			// migration and blockdev-mirror. This requires that the migration be continued after it
			// has reached the "pre-switchover" status.
			"pause-before-switchover": true,

			// During storage migration encode blocks of zeroes efficiently.
			"zero-blocks": true,
		}

		err = monitor.MigrateSetCapabilities(capabilities)
		if err != nil {
			return fmt.Errorf("Failed setting migration capabilities: %w", err)
		}

		// Create a snapshot overlay with the maximum size set to the instance's root disk size for use as
		// a CoW target for the migration snapshot. This will be used during migration to store writes in
		// the guest whilst the storage driver is transferring the root disk and snapshots to the target.
		removeOverlay, err := d.addOverlay(monitor, rootSnapshotDiskName, rootDiskSize)
		if err != nil {
			return fmt.Errorf("Failed adding migration storage snapshot: %w", err)
		}

		defer removeOverlay()

		// Take a snapshot of the root disk and redirect writes to the snapshot disk.
		err = monitor.BlockDevSnapshot(rootDiskName, rootSnapshotDiskName)
		if err != nil {
			return fmt.Errorf("Failed taking temporary migration storage snapshot: %w", err)
		}

		revert.Add(func() {
			// Resume guest (this is needed as it will prevent merging the snapshot if paused).
			err = monitor.Start()
			if err != nil {
				d.logger.Warn("Failed resuming instance", logger.Ctx{"err": err})
			}

			// Try and merge snapshot back to the source disk on failure so we don't lose writes.
			err = monitor.BlockCommit(rootSnapshotDiskName)
			if err != nil {
				d.logger.Error("Failed merging migration storage snapshot", logger.Ctx{"err": err})
			}
		})

		defer revert.Fail() // Run the revert fail before the earlier defers.

		d.logger.Debug("Setup temporary migration storage snapshot")
	} else {
		// Still set some options for shared storage.
		capabilities := map[string]bool{
			// Automatically throttle down the guest to speed up convergence of RAM migration.
			"auto-converge": true,
		}

		err = monitor.MigrateSetCapabilities(capabilities)
		if err != nil {
			return fmt.Errorf("Failed setting migration capabilities: %w", err)
		}
	}

	// Perform storage transfer while instance is still running.
	// For shared storage the storage driver will likely not do much here, but we still call it anyway for the
	// sense checks it performs.
	// We enable AllowInconsistent mode as this allows for transferring the VM storage whilst it is running
	// and the snapshot we took earlier is designed to provide consistency anyway.
	volSourceArgs.AllowInconsistent = true
	err = pool.MigrateInstance(ctx, d, filesystemConn, volSourceArgs, progressReporter)
	if err != nil {
		return err
	}

	// Derive the effective storage project name from the instance config's project.
	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.project.Name, dbCluster.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	// Notify the shared disks that they're going to be accessed from another system.
	diskPools := make(map[string]storagePools.Pool, len(d.expandedDevices))
	for _, dev := range d.expandedDevices.Filter(filters.IsCustomVolumeDisk).Sorted() {
		poolName := dev.Config["pool"]
		diskPool, ok := diskPools[poolName]
		if !ok {
			// Load the pool for the disk.
			diskPool, err = storagePools.LoadByName(d.state, poolName)
			if err != nil {
				return fmt.Errorf("Failed loading storage pool: %w", err)
			}

			// Save it to the pools map to avoid loading it from the DB multiple times.
			diskPools[poolName] = diskPool
		}

		// Check that we're on shared storage and doing a cluster move.
		isRemoteClusterMove := clusterMoveSourceName != "" && diskPool.Driver().Info().Remote
		if !isRemoteClusterMove {
			continue
		}

		// Setup the volume entry.
		extraSourceArgs := &migration.VolumeSourceArgs{
			ClusterMove: true,
		}

		vol := diskPool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentTypeBlock, project.StorageVolume(storageProjectName, dev.Config["source"]), nil)
		volCopy := storageDrivers.NewVolumeCopy(vol)

		// Call MigrateVolume on the source.
		err = diskPool.Driver().MigrateVolume(volCopy, nil, extraSourceArgs, nil)
		if err != nil {
			return fmt.Errorf("Failed preparing device %q for migration: %w", dev.Name, err)
		}
	}

	// Non-shared storage snapshot transfer.
	if !sharedStorage {
		// A socket pair, unlike a listener, can't be connected to by anything else.
		nbdFDs, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("Failed creating NBD socket pair: %w", err)
		}

		qemuNBDFile := os.NewFile(uintptr(nbdFDs[0]), "nbd-qemu")
		defer func() { _ = qemuNBDFile.Close() }()

		lxdNBDFile := os.NewFile(uintptr(nbdFDs[1]), "nbd-lxd")
		nbdConn, err := net.FileConn(lxdNBDFile)
		_ = lxdNBDFile.Close()
		if err != nil {
			return fmt.Errorf("Failed getting NBD connection: %w", err)
		}

		err = monitor.SendFile(nbdTargetDiskName, qemuNBDFile)
		if err != nil {
			_ = nbdConn.Close()
			return fmt.Errorf("Failed sending NBD socket: %w", err)
		}

		go func() {
			defer func() { _ = nbdConn.Close() }()

			d.logger.Debug("NBD connection on source started")
			go func() { _, _ = io.Copy(filesystemConn, nbdConn) }()

			_, _ = io.Copy(nbdConn, filesystemConn)
			d.logger.Debug("NBD connection on source finished")
		}()

		// Connect to NBD migration target and add it the source instance as a disk device.
		d.logger.Debug("Connecting to migration NBD storage target")
		err = monitor.AddBlockDevice(map[string]any{
			"node-name": nbdTargetDiskName,
			"driver":    "raw",
			"file": map[string]any{
				"driver": "nbd",
				"export": qemuMigrationNBDExportName,
				"server": map[string]any{
					"type": "fd",
					"str":  nbdTargetDiskName,
				},
			},
		}, nil)
		if err != nil {
			// QEMU only takes the fd out of its table once it uses it.
			_ = monitor.CloseFile(nbdTargetDiskName)
			return fmt.Errorf("Failed adding NBD device: %w", err)
		}

		revert.Add(func() {
			time.Sleep(time.Second) // Wait for it to be released.
			err := monitor.RemoveBlockDevice(nbdTargetDiskName)
			if err != nil {
				d.logger.Warn("Failed removing NBD storage target device", logger.Ctx{"err": err})
			}
		})

		d.logger.Debug("Connected to migration NBD storage target")

		// Begin transferring any writes that occurred during the storage migration by transferring the
		// contents of the (top) migration snapshot to the target disk to bring them into sync.
		// Once this has completed the guest OS will be paused.
		d.logger.Debug("Migration storage snapshot transfer started")
		err = monitor.BlockDevMirror(rootSnapshotDiskName, nbdTargetDiskName)
		if err != nil {
			return fmt.Errorf("Failed transferring migration storage snapshot: %w", err)
		}

		revert.Add(func() {
			err = monitor.BlockJobCancel(rootSnapshotDiskName)
			if err != nil {
				d.logger.Error("Failed cancelling block job", logger.Ctx{"err": err})
			}
		})

		d.logger.Debug("Migration storage snapshot transfer finished")
	}

	d.logger.Debug("Stateful migration checkpoint send starting")

	// Send checkpoint to QEMU process on target. This will pause the guest OS (if not already paused).
	pipeRead, pipeWrite, err := os.Pipe()
	if err != nil {
		return err
	}

	defer func() { _ = pipeRead.Close() }()

	var stateTransfer errgroup.Group
	stateTransfer.Go(func() error {
		_, err := io.Copy(stateConn, pipeRead)
		if err != nil {
			_ = pipeRead.Close() // Let QEMU detect a broken state connection.
			return err
		}

		return stateConn.Close()
	})

	err = d.saveStateHandle(monitor, pipeWrite)
	_ = pipeWrite.Close() // Let the relay see EOF when QEMU closes its copy.
	if err != nil {
		return fmt.Errorf("Failed starting state transfer to target: %w", err)
	}

	// Non-shared storage snapshot transfer finalization.
	if !sharedStorage {
		// Wait until state transfer has reached pre-switchover state (the guest OS will remain paused).
		err = monitor.MigrateWait("pre-switchover")
		if err != nil {
			return fmt.Errorf("Failed waiting for state transfer to reach pre-switchover stage: %w", err)
		}

		d.logger.Debug("Stateful migration checkpoint reached pre-switchover phase")

		// Complete the migration snapshot sync process (the guest OS will remain paused).
		d.logger.Debug("Migration storage snapshot transfer commit started")
		err = monitor.BlockJobCancel(rootSnapshotDiskName)
		if err != nil {
			return fmt.Errorf("Failed cancelling block job: %w", err)
		}

		// Cancellation is asynchronous. Keep the guest paused and the NBD export available
		// until QEMU has flushed the mirror and released its block nodes.
		err = monitor.BlockJobWaitGone(rootSnapshotDiskName)
		if err != nil {
			return fmt.Errorf("Failed waiting for migration storage mirror to finish: %w", err)
		}

		d.logger.Debug("Migration storage snapshot transfer commit finished")

		// Finalise the migration state transfer (the guest OS will remain paused).
		err = monitor.MigrateContinue("pre-switchover")
		if err != nil {
			return fmt.Errorf("Failed continuing state transfer: %w", err)
		}

		d.logger.Debug("Stateful migration checkpoint send continuing")
	}

	// Wait until the migration state transfer has completed (the guest OS will remain paused).
	err = monitor.MigrateWait("completed")
	if err != nil {
		return fmt.Errorf("Failed waiting for state transfer to reach completed stage: %w", err)
	}

	// QEMU has finished writing to the pipe. The relay may still be sending the last bytes.
	err = stateTransfer.Wait()
	if err != nil {
		return fmt.Errorf("Failed sending migration checkpoint to target: %w", err)
	}

	d.logger.Debug("Stateful migration checkpoint send finished")

	if clusterMoveSourceName != "" {
		// If doing an intra-cluster member move then we will be deleting the instance on the source,
		// so lets just stop it after migration is completed.
		err = d.Stop(ctx, false)
		if err != nil {
			return fmt.Errorf("Failed stopping instance: %w", err)
		}
	} else {
		// Remove the NBD client disk.
		err := monitor.RemoveBlockDevice(nbdTargetDiskName)
		if err != nil {
			d.logger.Warn("Failed removing NBD storage target device", logger.Ctx{"err": err})
		}

		d.logger.Debug("Removed NBD storage target device")

		// Resume guest.
		err = monitor.Start()
		if err != nil {
			return fmt.Errorf("Failed resuming instance: %w", err)
		}

		d.logger.Debug("Resumed instance")

		// Merge snapshot back to the source disk so we don't lose the writes.
		d.logger.Debug("Merge migration storage snapshot on source started")
		err = monitor.BlockCommit(rootSnapshotDiskName)
		if err != nil {
			return fmt.Errorf("Failed merging migration storage snapshot: %w", err)
		}

		d.logger.Debug("Merge migration storage snapshot on source finished")
	}

	revert.Success()
	return nil
}

// MigrateReceive receives the migration offer from the source and negotiates the migration options.
// It establishes the necessary connections and transfers the filesystem and snapshots if required.
func (d *qemu) MigrateReceive(ctx context.Context, args instance.MigrateReceiveArgs, progressReporter ioprogress.ProgressReporter) error {
	d.logger.Info("Migration receive starting")
	defer d.logger.Info("Migration receive stopped")

	// Wait for essential migration connections before negotiation.
	connectionsCtx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	filesystemConn, err := args.FilesystemConn(connectionsCtx)
	if err != nil {
		return err
	}

	// Receive offer from source.
	d.logger.Debug("Waiting for migration offer from source")
	offerHeader := &migration.MigrationHeader{}
	err = args.ControlReceive(offerHeader)
	if err != nil {
		return fmt.Errorf("Failed receiving migration offer from source: %w", err)
	}

	// When doing a cluster same-name move we cannot load the storage pool using the instance's volume DB
	// record because it may be associated to the wrong cluster member. Instead we ascertain the pool to load
	// using the instance's root disk device.
	if args.ClusterMoveSourceName == d.name {
		_, rootDiskDevice, err := d.getRootDiskDevice()
		if err != nil {
			return fmt.Errorf("Failed getting root disk: %w", err)
		}

		if rootDiskDevice["pool"] == "" {
			return errors.New("The instance's root device is missing the pool property")
		}

		// Initialize the storage pool cache.
		d.storagePool, err = storagePools.LoadByName(d.state, rootDiskDevice["pool"])
		if err != nil {
			return fmt.Errorf("Failed loading storage pool: %w", err)
		}
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		return err
	}

	// The source will never set Refresh in the offer header.
	// However, to determine the correct migration type Refresh needs to be set.
	offerHeader.Refresh = &args.Refresh

	// Extract the source's migration type and then match it against our pool's supported types and features.
	// If a match is found the combined features list will be sent back to requester.
	contentType := storagePools.InstanceContentType(d)
	respTypes, err := migration.MatchTypes(offerHeader, storagePools.FallbackMigrationType(contentType), pool.MigrationTypes(contentType, args.Refresh, args.Snapshots))
	if err != nil {
		return err
	}

	// The migration header to be sent back to source with our target options.
	// Convert response type to response header and copy snapshot info into it.
	respHeader := migration.TypesToHeader(respTypes...)

	// Respond with our maximum supported header version if the requested version is higher than ours.
	// Otherwise just return the requested header version to the source.
	indexHeaderVersion := min(offerHeader.GetIndexHeaderVersion(), migration.IndexHeaderVersion)

	respHeader.IndexHeaderVersion = &indexHeaderVersion
	respHeader.SnapshotNames = offerHeader.SnapshotNames
	respHeader.Snapshots = offerHeader.Snapshots
	respHeader.Refresh = &args.Refresh

	// A standby project on a mirrored pool already holds the data, so only the records are
	// transferred. The target decides because only it knows it is such a standby.
	metadataOnly := pool.ProjectVolumesAreReadonly(d.Project())
	respHeader.MetadataOnly = &metadataOnly

	// The target snapshots the source no longer has. They are collected here for the response header and
	// deleted once the source's index header has passed the project check, so that a refresh the project
	// refuses leaves them in place.
	var deleteTargetSnapshots []instance.Instance

	if args.Refresh {
		// Get the remote snapshots on the source.
		sourceSnapshots := offerHeader.GetSnapshots()
		sourceSnapshotComparable := make([]storagePools.ComparableSnapshot, 0, len(sourceSnapshots))
		for _, sourceSnap := range sourceSnapshots {
			sourceSnapshotComparable = append(sourceSnapshotComparable, storagePools.ComparableSnapshot{
				Name:         sourceSnap.GetName(),
				CreationDate: time.Unix(sourceSnap.GetCreationDate(), 0),
			})
		}

		// Get existing snapshots on the local target.
		targetSnapshots, err := d.Snapshots()
		if err != nil {
			return err
		}

		targetSnapshotsComparable := make([]storagePools.ComparableSnapshot, 0, len(targetSnapshots))
		for _, targetSnap := range targetSnapshots {
			_, targetSnapName, _ := api.GetParentAndSnapshotName(targetSnap.Name())

			targetSnapshotsComparable = append(targetSnapshotsComparable, storagePools.ComparableSnapshot{
				Name:         targetSnapName,
				CreationDate: targetSnap.CreationDate(),
			})
		}

		// Compare the two sets.
		syncSourceSnapshotIndexes, deleteTargetSnapshotIndexes := storagePools.CompareSnapshots(sourceSnapshotComparable, targetSnapshotsComparable)

		for _, deleteTargetSnapshotIndex := range deleteTargetSnapshotIndexes {
			deleteTargetSnapshots = append(deleteTargetSnapshots, targetSnapshots[deleteTargetSnapshotIndex])
		}

		// Only request to send the snapshots that need updating.
		syncSnapshotNames := make([]string, 0, len(syncSourceSnapshotIndexes))
		syncSnapshots := make([]*migration.Snapshot, 0, len(syncSourceSnapshotIndexes))
		for _, syncSourceSnapshotIndex := range syncSourceSnapshotIndexes {
			syncSnapshotNames = append(syncSnapshotNames, sourceSnapshots[syncSourceSnapshotIndex].GetName())
			syncSnapshots = append(syncSnapshots, sourceSnapshots[syncSourceSnapshotIndex])
		}

		respHeader.Snapshots = syncSnapshots
		respHeader.SnapshotNames = syncSnapshotNames
		offerHeader.Snapshots = syncSnapshots
		offerHeader.SnapshotNames = syncSnapshotNames
	}

	// Negotiate support for QEMU to QEMU live state transfer.
	// If the request is for live migration, then respond that live QEMU to QEMU state transfer can proceed.
	// Otherwise LXD will fallback to doing stateful stop, migrate, and then stateful start, which will still
	// fulfil the "live" part of the request, albeit with longer pause of the instance during the process.
	poolInfo := pool.Driver().Info()
	var useStateConn bool
	if args.Live && offerHeader.Criu != nil && *offerHeader.Criu == migration.CRIUType_VM_QEMU {
		respHeader.Criu = migration.CRIUType_VM_QEMU.Enum()
		useStateConn = true
	}

	// Send response to source.
	d.logger.Debug("Sending migration response to source")
	err = args.ControlSend(respHeader)
	if err != nil {
		return fmt.Errorf("Failed sending migration response to source: %w", err)
	}

	d.logger.Debug("Sent migration response to source")

	// Establish state transfer connection if needed.
	var stateConn io.ReadWriteCloser
	if args.Live && useStateConn {
		stateConn, err = args.StateConn(connectionsCtx)
		if err != nil {
			return err
		}
	}

	revert := revert.New()
	defer revert.Fail()

	// Track whether the data transfer has started, because a failure after that point may leave the disks
	// partly written. The caller's hook runs first, as it can still abort the receive.
	transferStarted := false
	beforeTransferStart := sync.OnceValue(func() error {
		if args.BeforeTransferStart != nil {
			err := args.BeforeTransferStart()
			if err != nil {
				return err
			}
		}

		transferStarted = true

		return nil
	})

	g, ctx := errgroup.WithContext(ctx)

	// Start control connection monitor.
	g.Go(func() error {
		d.logger.Debug("Migrate receive control monitor started")
		defer d.logger.Debug("Migrate receive control monitor finished")

		controlResult := make(chan error, 1) // Buffered to allow go routine to end if no readers.

		// This will read the result message from the source side and detect disconnections.
		go func() {
			resp := migration.MigrationControl{}
			err := args.ControlReceive(&resp)
			if err != nil {
				err = fmt.Errorf("Error reading migration control source: %w", err)
			} else if !resp.GetSuccess() {
				err = fmt.Errorf("Error from migration control source: %s", resp.GetMessage())
			}

			controlResult <- err
		}()

		// End as soon as we get control message/disconnection from the source side or a local error.
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case err = <-controlResult:
		}

		return err
	})

	// Start error monitoring routine, this will detect when an error is returned from the other routines,
	// and if that happens it will disconnect the migration connections which will trigger the other routines
	// to finish.
	go func() {
		<-ctx.Done()
		args.Disconnect()
	}()

	// Start filesystem transfer routine and initialise a channel that carries its result. The routine's
	// error reaches the error group only after the routine has returned, so a waiter woken by the routine
	// finishing can still see an uncancelled context and mistake a failed transfer for a completed one.
	fsTransferDone := make(chan error, 1)
	g.Go(func() (err error) {
		defer func() { fsTransferDone <- err }()

		d.logger.Debug("Migrate receive transfer started")
		defer d.logger.Debug("Migrate receive transfer finished")

		snapshots := make([]*migration.Snapshot, 0)

		// Legacy: we only sent the snapshot names, so we just copy the instances's config over,
		// same as we used to do.
		if len(offerHeader.SnapshotNames) != len(offerHeader.Snapshots) {
			// Convert the instance to an api.InstanceSnapshot.

			profileNames := make([]string, 0, len(d.Profiles()))
			for _, p := range d.Profiles() {
				profileNames = append(profileNames, p.Name)
			}

			architectureName, _ := osarch.ArchitectureName(d.Architecture())
			apiInstSnap := &api.InstanceSnapshot{
				Architecture: architectureName,
				CreatedAt:    d.CreationDate(),
				ExpiresAt:    time.Time{},
				LastUsedAt:   d.LastUsedDate(),
				Config:       d.LocalConfig(),
				Devices:      d.LocalDevices().CloneNative(),
				Ephemeral:    d.IsEphemeral(),
				Stateful:     d.IsStateful(),
				Profiles:     profileNames,
			}

			for _, name := range offerHeader.SnapshotNames {
				base := instance.SnapshotToProtobuf(apiInstSnap)
				baseName := name
				base.Name = &baseName
				snapshots = append(snapshots, base)
			}
		} else {
			snapshots = offerHeader.Snapshots
		}

		volTargetArgs := migration.VolumeTargetArgs{
			IndexHeaderVersion:    respHeader.GetIndexHeaderVersion(),
			Name:                  d.Name(),
			MigrationType:         respTypes[0],
			Refresh:               args.Refresh,                // Indicate to receiver volume should exist.
			TrackProgress:         true,                        // Use a progress tracker on receiver to get in-cluster progress information.
			Live:                  false,                       // Indicates we will not get a final rootfs sync.
			VolumeSize:            offerHeader.GetVolumeSize(), // Block size setting override.
			VolumeOnly:            !args.Snapshots,
			ClusterMoveSourceName: args.ClusterMoveSourceName,
			MetadataOnly:          metadataOnly,
			DeferredCustomVolumes: args.DeferredVolumes,
			AttachedCustomVolumes: args.AttachedVolumes,
			BeforeTransferStart:   beforeTransferStart,
		}

		// At this point we have already figured out the parent instances's root
		// disk device so we can simply retrieve it from the expanded devices.
		parentStoragePool, err := d.getParentStoragePool()
		if err != nil {
			return err
		}

		// A zero length Snapshots slice indicates volume only migration in
		// VolumeTargetArgs. So if VolumeOnly was requested, do not populate them.
		if args.Snapshots {
			volTargetArgs.Snapshots = make([]string, 0, len(snapshots))
			for _, snap := range snapshots {
				volTargetArgs.Snapshots = append(volTargetArgs.Snapshots, *snap.Name)
			}
		}

		// The snapshots of the attached custom volumes are only listed in the source's index header, so the
		// project check waits for it. The target snapshots are deleted after the checks, so that a refresh the
		// project refuses leaves them in place, and before the snapshot records are created, as the source may
		// have recreated a snapshot under the same name.
		snapOps := []*operationlock.InstanceOperation{}
		volTargetArgs.BeforeCreateSnapshots = func(srcInfo *migration.Info) error {
			// A cluster move keeps the instance in its project, so its existing snapshots are kept even if
			// the project has since blocked snapshot creation. The source writes the index header, so the
			// custom volumes are checked again when they arrive.
			if args.Snapshots && args.ClusterMoveSourceName == "" {
				createsVolumeSnapshots, err := d.migrationCreatesCustomVolumeSnapshots(srcInfo)
				if err != nil {
					return err
				}

				if len(snapshots) > 0 || createsVolumeSnapshots {
					err = limits.AllowSnapshotCreation(&d.project)
					if err != nil {
						return err
					}
				}
			}

			// Only create snapshot instance DB records if not doing a cluster same-name move.
			// As otherwise the DB records will already exist.
			var snapArgsList []db.InstanceArgs
			if args.Snapshots && args.ClusterMoveSourceName != d.name && len(snapshots) > 0 {
				// Validate received snapshots against the target project restrictions, fetched once.
				snapChecker, err := newSnapshotImportChecker(ctx, d.state, d.project.Name)
				if err != nil {
					return err
				}

				snapArgsList = make([]db.InstanceArgs, 0, len(snapshots))
				for _, snap := range snapshots {
					snapArgs, err := instance.SnapshotProtobufToInstanceArgs(d.state, d, snap)
					if err != nil {
						return err
					}

					// The source writes the snapshot config, and a custom volume snapshot received with the
					// instance gets a new UUID, so "volatile.attached_volumes" names none of them. A cluster
					// move keeps the custom volume snapshots the key names.
					if args.ClusterMoveSourceName == "" {
						delete(snapArgs.Config, "volatile.attached_volumes")
					}

					// Ensure that snapshot and parent instance have the same storage pool in
					// their local root disk device. If the root disk device for the snapshot
					// comes from a profile on the new instance as well we don't need to do
					// anything.
					if snapArgs.Devices != nil {
						snapLocalRootDiskDeviceKey, _, _ := api.GetRootDiskDevice(snapArgs.Devices.CloneNative())
						if snapLocalRootDiskDeviceKey != "" {
							snapArgs.Devices[snapLocalRootDiskDeviceKey]["pool"] = parentStoragePool
						}
					}

					// Refuse a received snapshot that carries configuration or devices the
					// target project forbids, rather than recording it unchecked.
					if snapChecker != nil {
						err = snapChecker.check(*snapArgs)
						if err != nil {
							return err
						}
					}

					snapArgsList = append(snapArgsList, *snapArgs)
				}
			}

			for _, deleteTargetSnapshot := range deleteTargetSnapshots {
				err := deleteTargetSnapshot.Delete(ctx, true, "", progressReporter)
				if err != nil {
					return err
				}
			}

			for _, snapArgs := range snapArgsList {
				// Create the snapshot instance.
				_, snapInstOp, cleanup, err := instance.CreateInternal(ctx, d.state, snapArgs, true)
				if err != nil {
					return fmt.Errorf("Failed creating instance snapshot record %q: %w", snapArgs.Name, err)
				}

				revert.Add(cleanup)
				revert.Add(func() {
					snapInstOp.Done(err)
				})

				snapOps = append(snapOps, snapInstOp)
			}

			return nil
		}

		err = pool.CreateInstanceFromMigration(ctx, d, filesystemConn, volTargetArgs, progressReporter)
		if err != nil {
			return fmt.Errorf("Failed creating instance on target: %w", err)
		}

		// Derive the effective storage project name from the instance config's project.
		storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.project.Name, dbCluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return err
		}

		// Notify the shared disks that they're going to be accessed from another system.
		diskPools := make(map[string]storagePools.Pool, len(d.expandedDevices))
		for _, dev := range d.expandedDevices.Filter(filters.IsCustomVolumeDisk).Sorted() {
			poolName := dev.Config["pool"]
			diskPool, ok := diskPools[poolName]
			if !ok {
				// Load the pool for the disk.
				diskPool, err = storagePools.LoadByName(d.state, poolName)
				if err != nil {
					return fmt.Errorf("Failed loading storage pool: %w", err)
				}

				// Save it to the pools map to avoid loading it from the DB multiple times.
				diskPools[poolName] = diskPool
			}

			// Check that we're on shared storage and doing a cluster move.
			isRemoteClusterMove := args.ClusterMoveSourceName != "" && diskPool.Driver().Info().Remote
			if !isRemoteClusterMove {
				continue
			}

			// Setup the volume entry.
			extraTargetArgs := migration.VolumeTargetArgs{
				ClusterMoveSourceName: args.ClusterMoveSourceName,
			}

			vol := diskPool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentTypeBlock, project.StorageVolume(storageProjectName, dev.Config["source"]), nil)
			volCopy := storageDrivers.NewVolumeCopy(vol)

			// Notify shared storage driver to setup volume on cluster member.
			// This is needed to ensure that mount path exists and the volume is mounted.
			err = diskPool.Driver().CreateVolumeFromMigration(volCopy, nil, extraTargetArgs, nil, nil)
			if err != nil {
				return fmt.Errorf("Failed preparing device %q for migration: %w", dev.Name, err)
			}
		}

		// Read-only volumes, such as the mirrors Ceph owns on a standby, are not LXD's to delete, so
		// a receive that fails part way must leave them alone rather than delete the data it was
		// describing.
		volumesReadonly := pool.ProjectVolumesAreReadonly(d.Project())

		// Only delete all instance volumes on error if the pool volume creation has succeeded to
		// avoid deleting an existing conflicting volume.
		isRemoteClusterMove := args.ClusterMoveSourceName != "" && poolInfo.Remote
		if !volTargetArgs.Refresh && !isRemoteClusterMove && !volumesReadonly {
			revert.Add(func() {
				snapshots, _ := d.Snapshots()
				snapshotCount := len(snapshots)
				for k := range snapshots {
					// Delete the snapshots in reverse order.
					k = snapshotCount - 1 - k
					_ = pool.DeleteInstanceSnapshot(snapshots[k], nil)
				}

				_ = pool.DeleteInstance(d, nil)
			})
		}

		// Registered after the instance revert so the reverter removes the custom volumes first.
		// A live request keeps writing to the volumes, so those never travel with the instance. The
		// condition matches the source so both sides agree on whether the frames are coming.
		if respHeader.GetIndexHeaderVersion() >= migration.IndexHeaderVersionCustomVolumes && args.ClusterMoveSourceName == "" && !args.Live {
			err = d.migrateReceiveCustomVolumes(ctx, d, filesystemConn, respHeader.GetIndexHeaderVersion(), args.Snapshots, args.AttachedVolumes, revert, progressReporter)
			if err != nil {
				return err
			}
		}

		if args.ClusterMoveSourceName != d.name {
			err = d.DeferTemplateApply(instance.TemplateTriggerCopy)
			if err != nil {
				return err
			}
		}

		if args.Live {
			// Start live state transfer using state connection if supported.
			if stateConn != nil {
				d.migrationReceiveStateful = map[string]io.ReadWriteCloser{
					api.SecretNameState: stateConn,
				}

				// Populate the filesystem connection handle if doing non-shared storage migration.
				sharedStorage := args.ClusterMoveSourceName != "" && poolInfo.Remote
				if !sharedStorage {
					d.migrationReceiveStateful[api.SecretNameFilesystem] = filesystemConn
				}
			}

			// Although the instance technically isn't considered stateful, we set this to allow
			// starting from the migrated state file or migration state connection.
			d.stateful = true

			err = d.start(ctx, true, args.InstanceOperation, progressReporter)
			if err != nil {
				return err
			}
		}

		// The config volume has the metadata images of the source, whose bitmaps record neither
		// the writes to the volumes at this location nor their snapshots.
		// A move on a remote pool transfers no data and has the same images.
		// A live migration removes them after the start.
		// If the start fails, the images stay on the remote pool, where the source still has them open.
		err = d.RemoveAllMetadataImages()
		if err != nil {
			return fmt.Errorf("Failed removing metadata images: %w", err)
		}

		for _, op := range snapOps {
			op.Done(nil)
		}

		// Update the backup file after all mutations have completed.
		err = d.UpdateBackupFile()
		if err != nil {
			return fmt.Errorf("Failed writing backup file: %w", err)
		}

		return nil
	})

	{
		// Wait until the filesystem transfer routine has finished.
		fsTransferErr := <-fsTransferDone

		// If the transfer failed or the context is cancelled by this stage, then an error has occurred.
		// Wait for all routines to finish and collect the first error that occurred.
		if fsTransferErr != nil || ctx.Err() != nil {
			err := g.Wait()

			// Tell the source and the caller that the disks may be partly written.
			if err != nil && transferStarted {
				err = fmt.Errorf("%w: %w", instance.ErrMigrationTransferStarted, err)
			}

			// Send failure response to source.
			msg := migration.MigrationControl{
				Success: new(err == nil),
			}

			if err != nil {
				msg.Message = new(err.Error())
			}

			d.logger.Debug("Sending migration failure response to source", logger.Ctx{"err": err})
			sendErr := args.ControlSend(&msg)
			if sendErr != nil {
				d.logger.Warn("Failed sending migration failure to source", logger.Ctx{"err": sendErr})
			}

			return err
		}

		// Send success response to source to control as nothing has gone wrong so far.
		msg := migration.MigrationControl{
			Success: new(true),
		}

		d.logger.Debug("Sending migration success response to source", logger.Ctx{"success": msg.GetSuccess()})
		err := args.ControlSend(&msg)
		if err != nil {
			d.logger.Warn("Failed sending migration success to source", logger.Ctx{"err": err})
			return fmt.Errorf("Failed sending migration success to source: %w", err)
		}

		// Wait for all routines to finish (in this case it will be the control monitor) but do
		// not collect the error, as it will just be a disconnect error from the source.
		_ = g.Wait()

		revert.Success()
		return nil
	}
}

// ConversionReceive establishes the filesystem connection, transfers the filesystem / block volume,
// and creates an instance from it.
func (d *qemu) ConversionReceive(args instance.ConversionReceiveArgs, progressReporter ioprogress.ProgressReporter) error {
	d.logger.Info("Conversion receive starting")
	defer d.logger.Info("Conversion receive stopped")

	// Wait for filesystem connection.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	filesystemConn, err := args.FilesystemConn(ctx)
	if err != nil {
		return err
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		return err
	}

	// Ensure that configured root disk device is valid.
	_, err = d.getParentStoragePool()
	if err != nil {
		return err
	}

	volTargetArgs := migration.VolumeTargetArgs{
		Name:              d.Name(),
		TrackProgress:     true,                   // Use a progress tracker on receiver to get progress information.
		VolumeSize:        args.SourceDiskSize,    // Block volume size override.
		ConversionOptions: args.ConversionOptions, // Non-nil options indicate image conversion.
	}

	err = pool.CreateInstanceFromConversion(d, filesystemConn, volTargetArgs, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed creating instance on target: %w", err)
	}

	return nil
}

// CGroup is not implemented for VMs.
func (d *qemu) CGroup() (*cgroup.CGroup, error) {
	return nil, instance.ErrNotImplemented
}

// SetAffinity sets affinity for QEMU processes according with a set provided.
func (d *qemu) SetAffinity(set []string) error {
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		// this is not an error path, really. Instance can be stopped, for example.
		d.logger.Debug("Failed connecting to the QMP monitor. Instance is not running?", logger.Ctx{"name": d.Name(), "err": err})
		return nil
	}

	// Get the list of PIDs from the VM.
	pids, err := monitor.GetCPUs()
	if err != nil {
		return fmt.Errorf("Failed getting VM instance's QEMU process list: %w", err)
	}

	// Confirm nothing weird is going on.
	if len(set) != len(pids) {
		return fmt.Errorf("QEMU has different count of vCPUs (%v) than configured (%v)", pids, set)
	}

	for i, pid := range pids {
		affinitySet := unix.CPUSet{}
		cpuCoreIndex, _ := strconv.Atoi(set[i])
		affinitySet.Set(cpuCoreIndex)

		// Apply the pin.
		err := unix.SchedSetaffinity(pid, &affinitySet)
		if err != nil {
			return fmt.Errorf("Failed setting QEMU process affinity: %w", err)
		}
	}

	return nil
}

// FileSFTPConn returns a connection to the agent SFTP endpoint.
func (d *qemu) FileSFTPConn() (net.Conn, error) {
	// VMs, unlike containers, cannot perform file operations if not running and using the lxd-agent.
	if !d.IsRunning() {
		return nil, errors.New("Instance is not running")
	}

	// Connect to the agent.
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	// Get the HTTP transport.
	httpTransport, ok := client.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("FileSFTP transport is an invalid HTTP transport")
	}

	// Send the upgrade request.
	u, err := url.Parse("https://custom.socket/1.0/sftp")
	if err != nil {
		return nil, err
	}

	req := &http.Request{
		Method:     http.MethodGet,
		URL:        u,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Host:       u.Host,
	}

	req.Header["Upgrade"] = []string{"sftp"}
	req.Header["Connection"] = []string{"Upgrade"}

	conn, err := httpTransport.DialContext(context.Background(), "tcp", "8443")
	if err != nil {
		return nil, err
	}

	tlsConn := tls.Client(conn, httpTransport.TLSClientConfig)
	err = tlsConn.Handshake()
	if err != nil {
		return nil, err
	}

	err = req.Write(tlsConn)
	if err != nil {
		return nil, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("Dialing failed: expected status code 101 got %d", resp.StatusCode)
	}

	if resp.Header.Get("Upgrade") != "sftp" {
		return nil, errors.New("Missing or unexpected Upgrade header in response")
	}

	return tlsConn, nil
}

// FileSFTP returns an SFTP connection to the agent endpoint.
func (d *qemu) FileSFTP() (*sftp.Client, error) {
	// Connect to the forkfile daemon.
	conn, err := d.FileSFTPConn()
	if err != nil {
		return nil, err
	}

	// Get a SFTP client.
	client, err := sftp.NewClientPipe(conn, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	go func() {
		// Wait for the client to be done before closing the connection.
		_ = client.Wait()
		_ = conn.Close()
	}()

	return client, nil
}

// Console gets access to the instance's console.
func (d *qemu) Console(ctx context.Context, protocol string) (*os.File, chan error, error) {
	var path string
	switch protocol {
	case instance.ConsoleTypeConsole:
		path = d.consolePath()
	case instance.ConsoleTypeVGA:
		path = d.spicePath()
	default:
		return nil, nil, fmt.Errorf("Unknown protocol %q", protocol)
	}

	// Disconnection notification.
	chDisconnect := make(chan error, 1)

	// Open the console socket.
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, nil, fmt.Errorf("Connect to console socket %q: %w", path, err)
	}

	file, err := (conn.(*net.UnixConn)).File()
	if err != nil {
		return nil, nil, fmt.Errorf("Get socket file: %w", err)
	}

	_ = conn.Close()

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceConsole.Event(ctx, d, logger.Ctx{"type": protocol}))

	return file, chDisconnect, nil
}

// Exec a command inside the instance.
func (d *qemu) Exec(ctx context.Context, req api.InstanceExecPost, stdin *os.File, stdout *os.File, stderr *os.File) (instance.Cmd, error) {
	revert := revert.New()
	defer revert.Fail()

	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agent, err := lxd.ConnectLXDHTTP(nil, client)
	if err != nil {
		d.logger.Error("Failed connecting to lxd-agent", logger.Ctx{"err": err})
		return nil, errors.New("Failed connecting to lxd-agent")
	}

	revert.Add(agent.Disconnect)

	dataDone := make(chan bool)
	controlSendCh := make(chan api.InstanceExecControl)
	controlResCh := make(chan error)

	// This is the signal control handler, it receives signals from lxc CLI and forwards them to the VM agent.
	controlHandler := func(control *websocket.Conn) {
		closeMsg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		defer func() { _ = control.WriteMessage(websocket.CloseMessage, closeMsg) }()

		for {
			select {
			case cmd := <-controlSendCh:
				controlResCh <- control.WriteJSON(cmd)
			case <-dataDone:
				return
			}
		}
	}

	args := lxd.InstanceExecArgs{
		Stdin:    stdin,
		Stdout:   stdout,
		Stderr:   stderr,
		DataDone: dataDone,
		Control:  controlHandler,
	}

	// Always needed for VM exec, as even for non-websocket requests from the client we need to connect the
	// websockets for control and for capturing output to a file on the LXD server.
	req.WaitForWS = true

	// Similarly, output recording is performed on the host rather than in the guest, so clear that bit from the request.
	req.RecordOutput = false

	op, err := agent.ExecInstance("", req, &args)
	if err != nil {
		return nil, err
	}

	instCmd := &qemuCmd{
		cmd:              op,
		attachedChildPid: 0, // Process is not running on LXD host.
		dataDone:         args.DataDone,
		cleanupFunc:      revert.Clone().Fail, // Pass revert function clone as clean up function.
		controlSendCh:    controlSendCh,
		controlResCh:     controlResCh,
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceExec.Event(ctx, d, logger.Ctx{"command": req.Command}))

	revert.Success()
	return instCmd, nil
}

// Render returns info about the instance.
func (d *qemu) Render(options ...func(response any) error) (state any, etag any, err error) {
	profileNames := make([]string, 0, len(d.profiles))
	for _, profile := range d.profiles {
		profileNames = append(profileNames, profile.Name)
	}

	if d.IsSnapshot() {
		// Prepare the ETag
		etag := []any{d.expiryDate}

		snapState := api.InstanceSnapshot{
			Name:            strings.SplitN(d.name, "/", 2)[1],
			Architecture:    d.architectureName,
			Profiles:        profileNames,
			Config:          d.localConfig,
			ExpandedConfig:  d.expandedConfig,
			Devices:         d.localDevices.CloneNative(),
			ExpandedDevices: d.expandedDevices.CloneNative(),
			CreatedAt:       d.creationDate,
			LastUsedAt:      d.lastUsedDate,
			ExpiresAt:       d.expiryDate,
			Ephemeral:       d.ephemeral,
			Stateful:        d.stateful,

			// Default to uninitialised/error state (0 means no CoW usage).
			// The size can then be populated optionally via the options argument.
			Size: -1,
		}

		for _, option := range options {
			err := option(&snapState)
			if err != nil {
				return nil, nil, err
			}
		}

		return &snapState, etag, nil
	}

	// Prepare the ETag
	etag = []any{d.architecture, d.localConfig, d.localDevices, d.ephemeral, d.profiles}

	instState := api.Instance{
		Name:            d.name,
		Description:     d.description,
		Architecture:    d.architectureName,
		Profiles:        profileNames,
		Config:          d.localConfig,
		ExpandedConfig:  d.expandedConfig,
		Devices:         d.localDevices.CloneNative(),
		ExpandedDevices: d.expandedDevices.CloneNative(),
		CreatedAt:       d.creationDate,
		LastUsedAt:      d.lastUsedDate,
		Ephemeral:       d.ephemeral,
		Stateful:        d.stateful,
		Project:         d.project.Name,
		Location:        d.node,
		Type:            d.Type().String(),
		StatusCode:      api.Error, // Default to error status for remote instances that are unreachable.
	}

	// If instance is local then request status.
	if d.state.ServerName == d.Location() {
		instState.StatusCode = d.statusCode()
	}

	instState.Status = instState.StatusCode.String()

	for _, option := range options {
		err := option(&instState)
		if err != nil {
			return nil, nil, err
		}
	}

	return &instState, etag, nil
}

// RenderFull returns all info about the instance.
func (d *qemu) RenderFull(_ []net.Interface, opts ...instance.StateRenderOptions) (*api.InstanceFull, any, error) {
	if d.IsSnapshot() {
		return nil, nil, errors.New("RenderFull does not work with snapshots")
	}

	// Get the Instance struct.
	base, etag, err := d.Render()
	if err != nil {
		return nil, nil, err
	}

	// Convert to InstanceFull.
	vmState := api.InstanceFull{Instance: *base.(*api.Instance)}

	// Add the InstanceState (pass through opts).
	vmState.State, err = d.renderState(vmState.StatusCode, opts...)
	if err != nil {
		return nil, nil, err
	}

	// Add the InstanceSnapshots.
	snaps, err := d.Snapshots()
	if err != nil {
		return nil, nil, err
	}

	for _, snap := range snaps {
		render, _, err := snap.Render()
		if err != nil {
			return nil, nil, err
		}

		if vmState.Snapshots == nil {
			vmState.Snapshots = []api.InstanceSnapshot{}
		}

		vmState.Snapshots = append(vmState.Snapshots, *render.(*api.InstanceSnapshot))
	}

	// Add the InstanceBackups.
	backups, err := d.Backups()
	if err != nil {
		return nil, nil, err
	}

	for _, backup := range backups {
		render := backup.Render()

		if vmState.Backups == nil {
			vmState.Backups = []api.InstanceBackup{}
		}

		vmState.Backups = append(vmState.Backups, *render)
	}

	return &vmState, etag, nil
}

// renderState returns just state info about the instance.
func (d *qemu) renderState(statusCode api.StatusCode, opts ...instance.StateRenderOptions) (*api.InstanceState, error) {
	var err error

	// Determine which fields to include
	options := instance.DefaultStateRenderOptions()
	if len(opts) > 0 {
		options = opts[0]
	}

	status := &api.InstanceState{}
	pid, _ := d.pid()

	if d.isRunningStatusCode(statusCode) {
		if d.agentMetricsEnabled() {
			// Try and get state info from agent.
			status, err = d.agentGetState()
			if err != nil {
				if !errors.Is(err, errQemuAgentOffline) {
					d.logger.Warn("Could not get VM state from agent", logger.Ctx{"err": err})
				}

				// Fallback data if agent is not reachable.
				status = &api.InstanceState{}
				status.Processes = -1

				if options.IncludeNetwork {
					status.Network, err = d.getNetworkState()
					if err != nil {
						return nil, err
					}
				} else {
					status.Network = nil
				}
			} else {
				// Agent returned state - apply selective recursion filtering
				if !options.IncludeNetwork {
					status.Network = nil
				}

				if !options.IncludeDisk {
					status.Disk = nil
				}
			}
		} else {
			status.Processes = -1

			if options.IncludeNetwork {
				status.Network, err = d.getNetworkState()
				if err != nil {
					return nil, err
				}
			} else {
				status.Network = nil
			}
		}

		// Populate host_name for network devices (only if network is included).
		if options.IncludeNetwork && status.Network != nil {
			for k, m := range d.ExpandedDevices() {
				// We only care about nics.
				if m["type"] != "nic" {
					continue
				}

				// Get hwaddr from static or volatile config.
				hwaddr := m["hwaddr"]
				if hwaddr == "" {
					hwaddr = d.localConfig["volatile."+k+".hwaddr"]
				}

				// We have to match on hwaddr as device name can be different from the configured device
				// name when reported from the lxd-agent inside the VM (due to the guest OS choosing name).
				for netName, netStatus := range status.Network {
					if netStatus.Hwaddr == hwaddr {
						if netStatus.HostName == "" {
							netStatus.HostName = d.localConfig["volatile."+k+".host_name"]
							status.Network[netName] = netStatus
						}
					}
				}
			}
		}
	}

	status.Pid = int64(pid)
	status.Status = statusCode.String()
	status.StatusCode = statusCode

	// Disk - conditionally fetch (expensive operation)
	if options.IncludeDisk {
		status.Disk, err = d.diskState()
		if err != nil && !errors.Is(err, storageDrivers.ErrNotSupported) {
			d.logger.Info("Cannot get disk usage", logger.Ctx{"err": err})
		}
	} else {
		status.Disk = nil
	}

	return status, nil
}

// RenderState returns just state info about the instance.
func (d *qemu) RenderState(_ []net.Interface, opts ...instance.StateRenderOptions) (*api.InstanceState, error) {
	return d.renderState(d.statusCode(), opts...)
}

// diskState gets disk usage info.
func (d *qemu) diskState() (map[string]api.InstanceStateDisk, error) {
	pool, err := d.getStoragePool()
	if err != nil {
		return nil, err
	}

	// Get the root disk device config.
	rootDiskName, _, err := d.getRootDiskDevice()
	if err != nil {
		return nil, err
	}

	usage, err := pool.GetInstanceUsage(d)
	if err != nil {
		return nil, err
	}

	disk := map[string]api.InstanceStateDisk{}
	disk[rootDiskName] = api.InstanceStateDisk{
		Usage: usage.Used,
		Total: usage.Total,
	}

	return disk, nil
}

// agentGetState connects to the agent inside of the VM and does
// an API call to get the current state.
func (d *qemu) agentGetState() (*api.InstanceState, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), agentConnectTimeout)
	defer cancel()

	agent, err := lxd.ConnectLXDHTTPWithContext(ctx, nil, client)
	if err != nil {
		return nil, fmt.Errorf("Failed connecting to agent: %w", err)
	}

	defer agent.Disconnect()

	status, _, err := agent.GetInstanceState("")
	if err != nil {
		return nil, err
	}

	return status, nil
}

// IsRunning returns whether or not the instance is running.
func (d *qemu) IsRunning() bool {
	statusCode := d.statusCode()

	// The QEMU process still exists in Error status, so it counts as running and only a forced stop removes it.
	return d.isRunningStatusCode(statusCode) || statusCode == api.Error
}

// IsFrozen returns whether the instance frozen or not.
func (d *qemu) IsFrozen() bool {
	return d.statusCode() == api.Frozen
}

// CanMigrate returns whether the instance can be migrated.
func (d *qemu) CanMigrate() (canMigrate bool, live bool) {
	return d.canMigrate(d)
}

// LockExclusive attempts to get exclusive access to the instance's root volume.
func (d *qemu) LockExclusive() (*operationlock.InstanceOperation, error) {
	if d.IsRunning() {
		return nil, errors.New("Instance is running")
	}

	// Prevent concurrent operations the instance.
	op, err := operationlock.Create(d.Project().Name, d.Name(), operationlock.ActionCreate, false, false)
	if err != nil {
		return nil, err
	}

	return op, err
}

// DeviceEventHandler handles events occurring on the instance's devices.
func (d *qemu) DeviceEventHandler(runConf *deviceConfig.RunConfig) error {
	if !d.IsRunning() || runConf == nil {
		return nil
	}

	// Handle uevents.
	for _, uevent := range runConf.Uevents {
		for _, event := range uevent {
			key, value, found := strings.Cut(event, "=")

			if !found || key != "ACTION" {
				continue
			}

			switch value {
			case "add":
				for _, usbDev := range runConf.USBDevice {
					// This ensures that the device is actually removed from QEMU before adding it again.
					// In most cases the device will already be removed, but it is possible that the
					// device still exists in QEMU before trying to add it again.
					// If a USB device is physically detached from a running VM while the server
					// itself is stopped, QEMU in theory will not delete the device.
					err := d.deviceDetachUSB(usbDev)
					if err != nil {
						return err
					}

					err = d.deviceAttachUSB(usbDev)
					if err != nil {
						return err
					}
				}
			case "remove":
				for _, usbDev := range runConf.USBDevice {
					err := d.deviceDetachUSB(usbDev)
					if err != nil {
						return err
					}
				}
			}
		}
	}

	// Handle disk reconfiguration.
	for _, mount := range runConf.Mounts {
		if mount.Limits == nil {
			continue
		}

		// Get the QMP monitor.
		m, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
		if err != nil {
			return err
		}

		// Figure out the QEMU device ID.
		devID := qemuDeviceIDPrefix + filesystem.PathNameEncode(mount.DevName)

		// Apply the limits.
		err = m.SetBlockThrottle(devID, int(mount.Limits.ReadBytes), int(mount.Limits.WriteBytes), int(mount.Limits.ReadIOps), int(mount.Limits.WriteIOps))
		if err != nil {
			return fmt.Errorf("Failed applying limits for disk device %q: %w", mount.DevName, err)
		}
	}

	return nil
}

// reservedVsockID returns true if the given vsockID equals 0, 1 or 2.
// Those are reserved and we cannot use them.
func (d *qemu) reservedVsockID(vsockID uint32) bool {
	return vsockID <= 2
}

// getVsockID returns the vsock Context ID for the VM.
func (d *qemu) getVsockID() (uint32, error) {
	existingVsockID, ok := d.localConfig["volatile.vsock_id"]
	if !ok {
		return 0, errors.New("Context ID not set in volatile.vsock_id")
	}

	vsockID, err := strconv.ParseUint(existingVsockID, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("Failed parsing volatile.vsock_id: %q: %w", existingVsockID, err)
	}

	if d.reservedVsockID(uint32(vsockID)) {
		return 0, fmt.Errorf("Failed using reserved vsock Context ID: %d", vsockID)
	}

	return uint32(vsockID), nil
}

// acquireVsockID tries to occupy the given vsock Context ID.
// If the ID is free it returns the corresponding file handle.
func (d *qemu) acquireVsockID(vsockID uint32) (*os.File, error) {
	revert := revert.New()
	defer revert.Fail()

	vsockF, err := os.OpenFile("/dev/vhost-vsock", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening vhost socket: %w", err)
	}

	revert.Add(func() { _ = vsockF.Close() })

	// The vsock Context ID cannot be supplied as type uint32.
	vsockIDInt := uint64(vsockID)

	// Call the ioctl to set the context ID.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, vsockF.Fd(), linux.IoctlVhostVsockSetGuestCid, uintptr(unsafe.Pointer(&vsockIDInt)))
	if errno != 0 {
		if !errors.Is(errno, unix.EADDRINUSE) {
			return nil, fmt.Errorf("Failed ioctl syscall to vhost socket: %q", errno.Error())
		}

		// vsock Context ID is already in use.
		return nil, nil
	}

	revert.Success()
	return vsockF, nil
}

// acquireExistingVsockID tries to acquire an already existing vsock Context ID from volatile.
// It returns both the acquired ID and opened vsock file handle for QEMU.
func (d *qemu) acquireExistingVsockID() (uint32, *os.File, error) {
	vsockID, err := d.getVsockID()
	if err != nil {
		return 0, nil, err
	}

	// Check if the vsockID from last VM start is still not acquired in case the VM was stopped.
	f, err := d.acquireVsockID(vsockID)
	if err != nil {
		return 0, nil, err
	}

	return vsockID, f, nil
}

// nextVsockID tries to acquire the next free vsock Context ID for the VM.
// It returns both the acquired ID and opened vsock file handle for QEMU.
func (d *qemu) nextVsockID() (uint32, *os.File, error) {
	// Check if vsock ID from last VM start is present in volatile, then use that.
	// This allows a running VM to be recovered after DB record deletion and that an agent connection still works
	// after the VM's instance ID has changed.
	// Continue in case of error since the caller requires a valid vsockID in any case.
	vsockID, vsockF, _ := d.acquireExistingVsockID()
	if vsockID != 0 && vsockF != nil {
		return vsockID, vsockF, nil
	}

	// Ignore the error from before and start to acquire a new Context ID.
	instanceUUID, err := uuid.Parse(d.localConfig["volatile.uuid"])
	if err != nil {
		return 0, nil, fmt.Errorf("Failed parsing instance UUID from volatile.uuid: %w", err)
	}

	r, err := util.GetStableRandomGenerator(instanceUUID.String())
	if err != nil {
		return 0, nil, fmt.Errorf("Failed generating stable random seed from instance UUID %q: %w", instanceUUID, err)
	}

	timeout := time.Now().Add(5 * time.Second)

	// Try to find a new Context ID.
	for {
		if time.Now().After(timeout) {
			return 0, nil, errors.New("Timeout exceeded whilst trying to acquire the next vsock Context ID")
		}

		candidateVsockID := r.Uint32()

		if d.reservedVsockID(candidateVsockID) {
			continue
		}

		vsockF, err := d.acquireVsockID(candidateVsockID)
		if err != nil {
			return 0, nil, err
		}

		if vsockF != nil {
			return candidateVsockID, vsockF, nil
		}
	}
}

// InitPID returns the instance's current process ID.
func (d *qemu) InitPID() int {
	pid, _ := d.pid()
	return pid
}

func (d *qemu) statusCode() api.StatusCode {
	// Shortcut to avoid spamming QMP during ongoing operations.
	operationStatus := d.operationStatusCode()
	if operationStatus != nil {
		return *operationStatus
	}

	// Connect to the monitor.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		// If cannot connect to monitor, but qemu process in pid file still exists, then likely qemu
		// is unresponsive and this instance is in an error state.
		pid, _ := d.pid()
		if pid > 0 {
			return api.Error
		}

		// If we fail to connect, chances are the VM isn't running.
		return api.Stopped
	}

	status, err := monitor.Status()
	if err != nil {
		if err == qmp.ErrMonitorDisconnect {
			// If cannot connect to monitor, but qemu process in pid file still exists, then likely
			// qemu is unresponsive and this instance is in an error state.
			pid, _ := d.pid()
			if pid > 0 {
				return api.Error
			}

			return api.Stopped
		}

		return api.Error
	}

	switch status {
	case "prelaunch", "running":
		if status == "running" && shared.IsTrue(d.LocalConfig()["volatile.last_state.ready"]) {
			return api.Ready
		}

		return api.Running
	case "shutdown":
		// The guest powered off and QEMU stays paused until LXD persists the bitmaps and ends the process.
		return api.Stopping
	case "inmigrate", "postmigrate", "finish-migrate", "save-vm", "suspended", "paused":
		return api.Frozen
	default:
		return api.Error
	}
}

// State returns the instance's state code.
func (d *qemu) State() string {
	return strings.ToUpper(d.statusCode().String())
}

// EDK2LogFilePath returns the instance's edk2 log path. Only for edk2 debug version.
func (d *qemu) EDK2LogFilePath() string {
	return filepath.Join(d.LogPath(), "edk2.log")
}

// EarlyLogFilePath returns the instance's early log path.
func (d *qemu) EarlyLogFilePath() string {
	return filepath.Join(d.LogPath(), "qemu.early.log")
}

// LogFilePath returns the instance's log path.
func (d *qemu) LogFilePath() string {
	return filepath.Join(d.LogPath(), "qemu.log")
}

// FillNetworkDevice takes a nic or infiniband device type and enriches it with automatically
// generated name and hwaddr properties if these are missing from the device.
func (d *qemu) FillNetworkDevice(name string, m deviceConfig.Device) (deviceConfig.Device, error) {
	var err error

	newDevice := m.Clone()

	nicType, err := nictype.NICType(d.state, d.Project().Name, m)
	if err != nil {
		return nil, err
	}

	// Fill in the MAC address.
	if !slices.Contains([]string{"physical", "ipvlan", "sriov"}, nicType) && m["hwaddr"] == "" {
		configKey := "volatile." + name + ".hwaddr"
		volatileHwaddr := d.localConfig[configKey]
		if volatileHwaddr == "" {
			// Generate a new MAC address.
			volatileHwaddr, err = instance.DeviceNextInterfaceHWAddr()
			if err != nil || volatileHwaddr == "" {
				return nil, fmt.Errorf("Failed generating %q: %w", configKey, err)
			}

			// Update the database and update volatileHwaddr with stored value.
			volatileHwaddr, err = d.insertConfigkey(configKey, volatileHwaddr)
			if err != nil {
				return nil, fmt.Errorf("Failed storing generated config key %q: %w", configKey, err)
			}

			// Set stored value into current instance config.
			d.localConfig[configKey] = volatileHwaddr
			d.expandedConfig[configKey] = volatileHwaddr
		}

		if volatileHwaddr == "" {
			return nil, fmt.Errorf("Failed getting %q", configKey)
		}

		newDevice["hwaddr"] = volatileHwaddr
	}

	return newDevice, nil
}

// UpdateBackupFile writes the instance's backup.yaml file to storage.
func (d *qemu) UpdateBackupFile() error {
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	volBackupConf, err := pool.GenerateInstanceCustomVolumeBackupConfig(d, nil, true, nil)
	if err != nil {
		return fmt.Errorf("Failed generating instance custom volume config: %w", err)
	}

	// Use the global metadata version.
	return pool.UpdateInstanceBackupFile(d, true, volBackupConf, config.DefaultMetadataVersion, nil)
}

type cpuTopology struct {
	sockets int
	cores   int
	threads int
	vcpus   map[uint64]uint64
	nodes   map[uint64][]uint64
}

// maxCPUs returns the maximum number of vCPUs to expose to the VM, used as the vCPU
// hotplug limit ("maxcpus") for non-pinned topologies.
func (d *qemu) maxCPUs(cpuInfo *cpuTopology) (int, error) {
	cpu, err := resources.GetCPU()
	if err != nil {
		return 0, err
	}

	// Cap the max number of CPUs to 64 unless directly assigned more.
	maxCPUs := 64
	if int(cpu.Total) < maxCPUs {
		maxCPUs = int(cpu.Total)
	} else if cpuInfo.cores > maxCPUs {
		maxCPUs = cpuInfo.cores
	}

	return maxCPUs, nil
}

// nicQueueMax is the maximum number of queues the kernel allows on a TAP device.
const nicQueueMax = 256

// nicQueueCount returns the number of NIC queues to use for the given number of vCPUs.
// The number of queues is the same as the number of vCPUs, with a minimum of two queues
// and capped at the maximum number of queues supported by the kernel.
func nicQueueCount(cpuCount int) int {
	return min(max(cpuCount, 2), nicQueueMax)
}

// cpuTopology takes the CPU limit and computes the QEMU CPU topology.
func (d *qemu) cpuTopology(limit string) (*cpuTopology, error) {
	topology := &cpuTopology{}

	// Set default to 1 vCPU.
	if limit == "" {
		limit = "1"
	}

	// Check if pinned or floating.
	nrLimit, err := strconv.Atoi(limit)
	if err == nil {
		// Bound the vCPU count to avoid unbounded loops and allocations for stored configurations.
		if nrLimit < 1 || nrLimit >= validate.MaxCPUSetValue {
			return nil, fmt.Errorf("Invalid CPU limit %q (must be between 1 and %d)", limit, validate.MaxCPUSetValue-1)
		}

		// We're not dealing with a pinned setup.
		topology.sockets = 1
		topology.cores = nrLimit
		topology.threads = 1

		// Check for NUMA node assignment without pinning
		if d.expandedConfig["limits.cpu.nodes"] != "" {
			numaNodeIDs, err := resources.ParseNumaNodeSet(d.expandedConfig["limits.cpu.nodes"])
			if err != nil {
				return nil, fmt.Errorf("Invalid NUMA node selection: %v", err)
			}

			if len(numaNodeIDs) == 0 {
				return nil, fmt.Errorf("No NUMA nodes requested: %s", d.expandedConfig["limits.cpu.nodes"])
			}

			topology.vcpus = map[uint64]uint64{}
			topology.nodes = map[uint64][]uint64{}

			// Assign all vCPUs to the first specified node if a single NUMA node is specified
			// (Note: virtual to physical mapping doesn't matter in non-pinned mode)
			if len(numaNodeIDs) == 1 {
				node := numaNodeIDs[0]
				topology.nodes[uint64(node)] = []uint64{}
				for i := uint64(0); i < uint64(nrLimit); i++ {
					topology.vcpus[i] = i
					topology.nodes[uint64(node)] = append(topology.nodes[uint64(node)], i)
				}
			} else {
				// If multiple NUMA nodes are given, distribute vCPUs evenly across specified nodes.
				node := numaNodeIDs[0]
				topology.nodes[uint64(node)] = []uint64{}
				for i := uint64(0); i < uint64(nrLimit); i++ {
					topology.vcpus[i] = i
					topology.nodes[uint64(node)] = append(topology.nodes[uint64(node)], i)
				}
			}
		}

		return topology, nil
	}

	// Expand the pins.
	pins, err := resources.ParseCpuset(limit)
	if err != nil {
		return nil, err
	}

	// An empty set (e.g. a reversed range such as "3-1") would result in an invalid topology.
	if len(pins) == 0 {
		return nil, fmt.Errorf("No CPUs requested: %s", limit)
	}

	// Get CPU topology.
	cpus, err := resources.GetCPU()
	if err != nil {
		return nil, err
	}

	// Match tracking.
	vcpus := map[uint64]uint64{}
	sockets := map[uint64][]uint64{}
	cores := map[uint64][]uint64{}
	numaNodes := map[uint64][]uint64{}

	// Go through the physical CPUs looking for matches.
	i := uint64(0)
	for _, cpu := range cpus.Sockets {
		for _, core := range cpu.Cores {
			for _, thread := range core.Threads {
				for _, pin := range pins {
					if thread.ID == int64(pin) {
						// Found a matching CPU.
						vcpus[i] = uint64(pin)

						// Track cores per socket.
						_, ok := sockets[cpu.Socket]
						if !ok {
							sockets[cpu.Socket] = []uint64{}
						}

						if !slices.Contains(sockets[cpu.Socket], core.Core) {
							sockets[cpu.Socket] = append(sockets[cpu.Socket], core.Core)
						}

						// Track threads per core.
						_, ok = cores[core.Core]
						if !ok {
							cores[core.Core] = []uint64{}
						}

						if !slices.Contains(cores[core.Core], thread.Thread) {
							cores[core.Core] = append(cores[core.Core], thread.Thread)
						}

						// Record NUMA node for thread.
						_, ok = cores[core.Core]
						if !ok {
							numaNodes[thread.NUMANode] = []uint64{}
						}

						numaNodes[thread.NUMANode] = append(numaNodes[thread.NUMANode], i)

						i++
					}
				}
			}
		}
	}

	// Confirm we're getting the expected number of CPUs.
	if len(pins) != len(vcpus) {
		return nil, fmt.Errorf("Unavailable CPUs requested: %s", limit)
	}

	// Validate the topology.
	valid := true
	nrSockets := 0
	nrCores := 0
	nrThreads := 0

	// Confirm that there is no balancing inconsistencies.
	countCores := -1
	for _, cores := range sockets {
		if countCores != -1 && len(cores) != countCores {
			valid = false
			break
		}

		countCores = len(cores)
	}

	countThreads := -1
	for _, threads := range cores {
		if countThreads != -1 && len(threads) != countThreads {
			valid = false
			break
		}

		countThreads = len(threads)
	}

	// Check against double listing of CPU.
	if len(sockets)*countCores*countThreads != len(vcpus) {
		valid = false
	}

	// Build up the topology.
	if valid {
		// Valid topology.
		nrSockets = len(sockets)
		nrCores = countCores
		nrThreads = countThreads
	} else {
		d.logger.Warn("Instance uses a CPU pinning profile which does not match hardware layout")

		// Fallback on pretending everything are cores.
		nrSockets = 1
		nrCores = len(vcpus)
		nrThreads = 1
	}

	// Prepare struct.
	topology.sockets = nrSockets
	topology.cores = nrCores
	topology.threads = nrThreads
	topology.vcpus = vcpus
	topology.nodes = numaNodes

	return topology, nil
}

func (d *qemu) devlxdEventSend(eventType string, eventMessage map[string]any) error {
	event := shared.Jmap{}
	event["type"] = eventType
	event["timestamp"] = time.Now()
	event["metadata"] = eventMessage

	client, err := d.getAgentClient()
	if err != nil {
		// Don't fail if the VM simply doesn't have an agent.
		if err == errQemuAgentOffline {
			return nil
		}

		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), agentConnectTimeout)
	defer cancel()

	agent, err := lxd.ConnectLXDHTTPWithContext(ctx, nil, client)
	if err != nil {
		d.logger.Error("Failed connecting to lxd-agent", logger.Ctx{"err": err})
		return errors.New("Failed connecting to lxd-agent")
	}

	defer agent.Disconnect()

	_, _, err = agent.RawQuery(http.MethodPost, "/1.0/events", &event, "")
	if err != nil {
		return err
	}

	return nil
}

// Info returns "qemu" and the currently loaded qemu version.
func (d *qemu) Info() instance.Info {
	data := instance.Info{
		Name:     "qemu",
		Features: make(map[string]any),
		Type:     instancetype.VM,
		Error:    errors.New("Unknown error"),
	}

	if !shared.PathExists("/dev/kvm") {
		data.Error = errors.New("KVM support is missing (no /dev/kvm)")
		return data
	}

	err := util.LoadModule("vhost_vsock")
	if err != nil {
		data.Error = errors.New("vhost_vsock kernel module not loaded")
		return data
	}

	if !shared.PathExists("/dev/vsock") {
		data.Error = errors.New("Vsock support is missing (no /dev/vsock)")
		return data
	}

	hostArch, err := osarch.ArchitectureGetLocalID()
	if err != nil {
		logger.Errorf("Failed getting CPU architecture during QEMU initialization: %v", err)
		data.Error = errors.New("Failed getting CPU architecture")
		return data
	}

	qemuPath, _, err := d.qemuArchConfig(hostArch)
	if err != nil {
		data.Error = errors.New("QEMU command not available for CPU architecture")
		return data
	}

	stdout, err := shared.RunCommandCLocale(qemuPath, "--version")
	if err != nil {
		logger.Errorf("Failed getting version during QEMU initialization: %v", err)
		data.Error = errors.New("Failed getting QEMU version")
		return data
	}

	// $ qemu-system-x86_64 --version
	// QEMU emulator version 8.2.2 (Debian 1:8.2.2+ds-0ubuntu1.11)
	// Copyright (c) 2003-2023 Fabrice Bellard and the QEMU Project developers
	qemuOutput := strings.Fields(stdout)
	if len(qemuOutput) >= 4 {
		data.Version = qemuOutput[3]
	} else {
		data.Version = "unknown" // Not necessarily an error that should prevent us using driver.
	}

	if shared.InSnap() && os.Getenv("SNAP_QEMU_PREFIX") != "" {
		data.Version = data.Version + " (external)"
	}

	data.Features, err = d.checkFeatures(hostArch, qemuPath)
	if err != nil {
		logger.Errorf("Cannot run feature checks during QEMU initialization: %v", err)
		data.Error = errors.New("QEMU failed running feature checks")
		return data
	}

	data.Error = nil

	return data
}

func (d *qemu) checkFeatures(hostArch int, qemuPath string) (map[string]any, error) {
	monitorPath, err := os.CreateTemp("", "")
	if err != nil {
		return nil, err
	}

	defer func() { _ = os.Remove(monitorPath.Name()) }()

	qemuArgs := []string{
		qemuPath,
		"-S", // Do not start virtualisation.
		"-nographic",
		"-nodefaults",
		"-no-user-config",
		"-chardev", "socket,id=monitor,path=" + monitorPath.Name() + ",server=on,wait=off",
		"-mon", "chardev=monitor,mode=control",
		"-machine", qemuMachineType(hostArch),
	}

	if hostArch == osarch.ARCH_64BIT_INTEL_X86 {
		// On Intel, use KVM acceleration as it's needed for SEV detection.
		// This also happens to be less resource intensive but can't
		// trivially be performed on all architectures without extra care about the
		// machine type.
		qemuArgs = append(qemuArgs, "-accel", "kvm")
	}

	if d.architectureSupportsUEFI(hostArch) {
		// Try to locate a UEFI firmware.
		var efiPath string
		for _, firmwarePair := range edk2.GetArchitectureFirmwarePairsForUsage(hostArch, edk2.GENERIC) {
			if shared.PathExists(firmwarePair.Code) {
				logger.Info("Found VM UEFI firmware", logger.Ctx{"code": firmwarePair.Code, "vars": firmwarePair.Vars})
				efiPath = firmwarePair.Code
				break
			}
		}

		if efiPath == "" {
			return nil, errors.New("Cannot locate a VM UEFI firmware")
		}

		qemuArgs = append(qemuArgs, "-drive", "if=pflash,format=raw,readonly=on,file="+efiPath)
	}

	var stderr bytes.Buffer

	checkFeature := exec.Cmd{
		Path:   qemuPath,
		Args:   qemuArgs,
		Stderr: &stderr,
	}

	err = checkFeature.Start()
	if err != nil {
		// QEMU not operational. VM support missing.
		return nil, fmt.Errorf("Failed starting QEMU: %w", err)
	}

	defer func() { _ = checkFeature.Process.Kill() }()

	// Start go routine that waits for QEMU to exit and captures the exit error (if any).
	errWaitCh := make(chan error, 1)
	go func() {
		errWaitCh <- checkFeature.Wait()
	}()

	// Start go routine that tries to connect to QEMU's QMP socket in a loop (giving QEMU a chance to open it).
	ctx, cancelMonitorConnect := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelMonitorConnect()

	errMonitorCh := make(chan error, 1)
	var monitor *qmp.Monitor
	go func() {
		var err error

		// Try and connect to QMP socket until cancelled.
		for {
			monitor, err = qmp.Connect(monitorPath.Name(), qemuSerialChardevName, nil)
			// QMP successfully connected or we have been cancelled.
			if err == nil || ctx.Err() != nil {
				break
			}

			time.Sleep(50 * time.Millisecond)
		}

		// Return last QMP connection error.
		errMonitorCh <- err
	}()

	// Wait for premature QEMU exit or QMP to connect or timeout.
	select {
	case errMonitor := <-errMonitorCh:
		// A non-nil error here means that QMP failed to connect before timing out.
		// The last connection error is returned.
		// A nil error means QMP successfully connected and we can continue.
		if errMonitor != nil {
			return nil, fmt.Errorf("QEMU monitor connect error: %w", errMonitor)
		}

	case errWait := <-errWaitCh:
		// Any sort of premature exit, even a non-error one is problematic here, and should not occur.
		return nil, fmt.Errorf("QEMU premature exit: %w (%v)", errWait, strings.TrimSpace(stderr.String()))
	}

	defer monitor.Disconnect()

	features := make(map[string]any)

	blockDevPath, err := os.CreateTemp("", "")
	if err != nil {
		return nil, err
	}

	defer func() { _ = os.Remove(blockDevPath.Name()) }()

	// Check io_uring feature.
	blockDev := map[string]any{
		"node-name": qemuDeviceNamePrefix + "feature-check",
		"driver":    "file",
		"filename":  blockDevPath.Name(),
		"aio":       "io_uring",
	}

	err = monitor.AddBlockDevice(blockDev, nil)
	if err != nil {
		logger.Debug("Failed adding block device during VM feature check", logger.Ctx{"err": err})
	} else {
		features["io_uring"] = struct{}{}
	}

	// Check CPU hotplug feature.
	_, err = monitor.QueryHotpluggableCPUs()
	if err != nil {
		logger.Debug("Failed querying hotpluggable CPUs during VM feature check", logger.Ctx{"err": err})
	} else {
		features["cpu_hotplug"] = struct{}{}
	}

	// Check AMD SEV features (only for x86 architecture)
	if hostArch == osarch.ARCH_64BIT_INTEL_X86 {
		cmdline, err := os.ReadFile("/proc/cmdline")
		if err != nil {
			return nil, err
		}

		parts := strings.Fields(string(cmdline))

		// Check if SME is enabled in the kernel command line.
		if slices.Contains(parts, "mem_encrypt=on") {
			features["sme"] = struct{}{}
		}

		// Check if SEV/SEV-ES are enabled
		sev, err := os.ReadFile("/sys/module/kvm_amd/parameters/sev")
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		} else if strings.TrimSpace(string(sev)) == "Y" {
			// Host supports SEV, check if QEMU supports it as well.
			capabilities, err := monitor.SEVCapabilities()
			if err != nil {
				logger.Debug("Failed querying SEV capability during VM feature check", logger.Ctx{"err": err})
			} else {
				features["sev"] = capabilities

				// If SEV is enabled on host and supported by QEMU,
				// check if the SEV-ES extension is enabled.
				sevES, err := os.ReadFile("/sys/module/kvm_amd/parameters/sev_es")
				if err != nil {
					logger.Debug("Failed querying SEV-ES capability during VM feature check", logger.Ctx{"err": err})
				} else if strings.TrimSpace(string(sevES)) == "Y" {
					features["sev-es"] = struct{}{}
				}
			}
		}
	}

	// Check if vhost-net accelerator (for NIC CPU offloading) is available.
	if shared.PathExists("/dev/vhost-net") {
		features["vhost_net"] = struct{}{}
	}

	// Check if QEMU supports user-created SR-IOV VFs for virtio-net-pci.
	sriovHelp, _ := exec.Command(qemuPath, "-device", "virtio-net-pci,help").CombinedOutput()
	if strings.Contains(string(sriovHelp), "sriov-pf") {
		features["sriov_vf"] = struct{}{}
	}

	return features, nil
}

// version returns the QEMU version.
func (d *qemu) version() (*version.DottedVersion, error) {
	qemuVer := DriverStatuses()[instancetype.VM].Version
	if qemuVer == nil {
		return nil, errors.New("QEMU version unavailable")
	}

	return qemuVer, nil
}

// Metrics returns the metrics of the QEMU instance.
// If the instance is not running, it returns ErrInstanceIsStopped.
// If agent metrics are enabled, it tries to get the metrics from the agent.
// If the agent is not reachable, it falls back to getting the metrics directly from QEMU.
func (d *qemu) Metrics(_ []net.Interface) (*metrics.MetricSet, error) {
	if !d.IsRunning() {
		return nil, ErrInstanceIsStopped
	}

	if d.agentMetricsEnabled() {
		metrics, err := d.getAgentMetrics()
		if err != nil {
			if !errors.Is(err, errQemuAgentOffline) {
				d.logger.Warn("Could not get VM metrics from agent", logger.Ctx{"err": err})
			}

			// Fallback data if agent is not reachable.
			return d.getQemuMetrics()
		}

		return metrics, nil
	}

	return d.getQemuMetrics()
}

func (d *qemu) getAgentMetrics() (*metrics.MetricSet, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agent, err := lxd.ConnectLXDHTTP(nil, client)
	if err != nil {
		d.logger.Error("Failed connecting to lxd-agent", logger.Ctx{"project": d.Project().Name, "instance": d.Name(), "err": err})
		return nil, errors.New("Failed connecting to lxd-agent")
	}

	defer agent.Disconnect()

	resp, _, err := agent.RawQuery(http.MethodGet, "/1.0/metrics", nil, "")
	if err != nil {
		return nil, err
	}

	var m metrics.Metrics

	err = json.Unmarshal(resp.Metadata, &m)
	if err != nil {
		return nil, err
	}

	// The running state is hard-coded here as if we've made it to this point, the VM is running.
	metricSet, err := metrics.MetricSetFromAPI(&m, map[string]string{"project": d.project.Name, "name": d.name, "type": instancetype.VM.String(), "state": instance.PowerStateRunning})
	if err != nil {
		return nil, err
	}

	return metricSet, nil
}

func (d *qemu) getNetworkState() (map[string]api.InstanceStateNetwork, error) {
	networks := map[string]api.InstanceStateNetwork{}
	for k, m := range d.ExpandedDevices() {
		if m["type"] != "nic" {
			continue
		}

		dev, err := d.deviceLoad(d, k, m)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			d.logger.Warn("Failed state validation for device", logger.Ctx{"device": k, "err": err})
			continue
		}

		// Only some NIC types support fallback state mechanisms when there is no agent.
		nic, ok := dev.(device.NICState)
		if !ok {
			continue
		}

		network, err := nic.State()
		if err != nil {
			return nil, fmt.Errorf("Failed getting NIC state for %q: %w", k, err)
		}

		if network != nil {
			networks[k] = *network
		}
	}

	return networks, nil
}

func (d *qemu) agentMetricsEnabled() bool {
	return shared.IsTrueOrEmpty(d.expandedConfig["security.agent.metrics"])
}

func (d *qemu) deviceAttachUSB(usbConf deviceConfig.USBDeviceItem) error {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	monHook, err := d.addUSBDeviceConfig(usbConf)
	if err != nil {
		return err
	}

	err = monHook(monitor)
	if err != nil {
		return fmt.Errorf("Failed setting up device via monitor: %w", err)
	}

	return nil
}

func (d *qemu) deviceDetachUSB(usbDev deviceConfig.USBDeviceItem) error {
	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	deviceID := qemuDeviceIDPrefix + usbDev.DeviceName

	err = monitor.RemoveDevice(deviceID)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return fmt.Errorf("Failed removing device: %w", err)
	}

	err = monitor.RemoveFDFromFDSet(deviceID)
	if err != nil {
		return fmt.Errorf("Failed removing FD set: %w", err)
	}

	return nil
}

// checkCPUsAvailable checks that the running VM can be given count vCPUs.
func (d *qemu) checkCPUsAvailable(count int) error {
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	cpus, err := monitor.QueryHotpluggableCPUs()
	if err != nil {
		return fmt.Errorf("Failed querying hotpluggable CPUs: %w", err)
	}

	if count > len(cpus) {
		return errors.New("Cannot allocate more CPUs than available")
	}

	return nil
}

func (d *qemu) setCPUs(count int) error {
	if count == 0 {
		return nil
	}

	// Check if the agent is running.
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler())
	if err != nil {
		return err
	}

	cpus, err := monitor.QueryHotpluggableCPUs()
	if err != nil {
		return fmt.Errorf("Failed querying hotpluggable CPUs: %w", err)
	}

	var availableCPUs []qmp.HotpluggableCPU
	var hotpluggedCPUs []qmp.HotpluggableCPU

	// Count the available and hotplugged CPUs.
	for _, cpu := range cpus {
		// If qom-path is unset, the CPU is available.
		if cpu.QOMPath == "" {
			availableCPUs = append(availableCPUs, cpu)
		} else if strings.HasPrefix(cpu.QOMPath, "/machine/peripheral") {
			hotpluggedCPUs = append(hotpluggedCPUs, cpu)
		}
	}

	// The reserved CPUs includes both the hotplugged CPUs as well as the fixed one.
	totalReservedCPUs := len(hotpluggedCPUs) + 1

	// Nothing to do as the count matches the already reserved CPUs.
	if count == totalReservedCPUs {
		return nil
	}

	revert := revert.New()
	defer revert.Fail()

	// More CPUs requested.
	if count > totalReservedCPUs {
		// Cannot allocate more CPUs than the system provides.
		if count > len(cpus) {
			return errors.New("Cannot allocate more CPUs than available")
		}

		// This shouldn't trigger, but if it does, don't panic.
		if count-totalReservedCPUs > len(availableCPUs) {
			return errors.New("Cannot allocate more CPUs, not enough hotpluggable CPUs available")
		}

		// Only allocate the difference in CPUs.
		for i := range count - totalReservedCPUs {
			cpu := availableCPUs[i]

			devID := fmt.Sprintf("cpu%d%d%d", cpu.Props.SocketID, cpu.Props.CoreID, cpu.Props.ThreadID)

			qemuDev := map[string]any{
				"id":      devID,
				"driver":  cpu.Type,
				"core-id": cpu.Props.CoreID,
			}

			// No such thing as sockets and threads on s390x.
			if d.architecture != osarch.ARCH_64BIT_S390_BIG_ENDIAN {
				qemuDev["socket-id"] = cpu.Props.SocketID
				qemuDev["thread-id"] = cpu.Props.ThreadID
			}

			err := monitor.AddDevice(qemuDev)
			if err != nil {
				return fmt.Errorf("Failed adding device: %w", err)
			}

			revert.Add(func() {
				err := monitor.RemoveDevice(devID)
				d.logger.Warn("Failed removing CPU device", logger.Ctx{"err": err})
			})
		}
	} else {
		if totalReservedCPUs-count > len(hotpluggedCPUs) {
			// This shouldn't trigger, but if it does, don't panic.
			return errors.New("Cannot remove CPUs, not enough hotpluggable CPUs available")
		}

		// Less CPUs requested.
		for i := range totalReservedCPUs - count {
			cpu := hotpluggedCPUs[i]

			devID := filepath.Base(cpu.QOMPath)

			err := monitor.RemoveDevice(devID)
			if err != nil {
				return fmt.Errorf("Failed removing CPU: %w", err)
			}

			revert.Add(func() {
				err := monitor.AddDevice(map[string]any{
					"id":        devID,
					"driver":    cpu.Type,
					"socket-id": cpu.Props.SocketID,
					"core-id":   cpu.Props.CoreID,
					"thread-id": cpu.Props.ThreadID,
				})
				d.logger.Warn("Failed adding CPU device", logger.Ctx{"err": err})
			})
		}
	}

	var pids []int
	cpusWereSeen := false
	for range 50 {
		// Get the list of PIDs from the VM.
		pids, err = monitor.GetCPUs()
		if err != nil {
			return fmt.Errorf("Failed getting VM instance's QEMU process list: %w", err)
		}

		if count == len(pids) {
			cpusWereSeen = true
			break
		}

		time.Sleep(200 * time.Millisecond)
	}

	if !cpusWereSeen {
		return fmt.Errorf("Failed waiting until all vCPUs (%d) come online", count)
	}

	// actualize core scheduling data
	err = d.setCoreSched(pids)
	if err != nil {
		return fmt.Errorf("Failed allocating new core scheduling domain for vCPU threads: %w", err)
	}

	revert.Success()

	return nil
}

func (d *qemu) architectureSupportsCPUHotplug() bool {
	// Check supported features.
	info := DriverStatuses()[instancetype.VM].Info
	_, found := info.Features["cpu_hotplug"]
	return found
}

// addFileDescriptor adds a file path to the list of files to open and pass file descriptor to other processes.
// Returns the file descriptor number that the other process will receive.
func (d *qemu) addFileDescriptor(fdFiles *[]*os.File, file *os.File) int {
	// Append the tap device file path to the list of files to be opened and passed to qemu.
	*fdFiles = append(*fdFiles, file)
	return 2 + len(*fdFiles) // Use 2+fdFiles count, as first user file descriptor is 3.
}

// shortenedFilePath creates a shorter alternative path to a socket by using the file descriptor to the directory of the socket file.
// Used to handle paths > 108 chars.
// Files opened here must be closed outside this function once they are not needed anymore.
func (d *qemu) shortenedFilePath(originalSockPath string, fdFiles *[]*os.File) (string, error) {
	// Open a file descriptor to the socket file through O_PATH to avoid acessing the file descriptor to the sockfs inode.
	socketFile, err := os.OpenFile(originalSockPath, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("Failed opening device socket file %q: %w", originalSockPath, err)
	}

	return fmt.Sprintf("/dev/fd/%d", d.addFileDescriptor(fdFiles, socketFile)), nil
}

// generateAgentMountsFile generates the agent mounts file for the QEMU instance (if disk config has changed).
// This file is used by the agent to mount custom volumes and host filesystem shares into the VM.
func (d *qemu) generateAgentMountsFile() error {
	drives := d.expandedDevices.Filter(filters.Or(filters.IsCustomVolumeFilesystemDisk, filters.IsHostFilesystemShareDisk)).Sorted()
	agentMounts := make([]instancetype.VMAgentMount, 0, len(drives))

	for _, drive := range drives {
		agentMount := instancetype.VMAgentMount{
			Source: qemuDeviceNameOrID(qemuDeviceNamePrefix, drive.Name, "", qemuDeviceNameMaxLength),
			Target: drive.Config["path"],

			// Used by the agent to determine the type of mount (but it tries mounting virtiofs first).
			FSType: "virtiofs",
		}

		// Indicate to agent to mount this readonly. Note: This is purely to indicate to VM guest that this
		// is readonly, it should *not* be used as a security measure, as the VM guest could remount it R/W.
		// However this same option is used when adding the device to the VM to enforce readonly access.
		if shared.IsTrue(drive.Config["readonly"]) {
			agentMount.Options = append(agentMount.Options, "ro")
		}

		agentMounts = append(agentMounts, agentMount)
	}

	newAgentMountJSON, err := json.Marshal(agentMounts)
	if err != nil {
		return fmt.Errorf("Failed marshalling agent mounts to JSON: %w", err)
	}

	configRoot, err := d.OpenConfig()
	if err != nil {
		return fmt.Errorf("Failed opening instance config directory: %w", err)
	}

	defer func() { _ = configRoot.Close() }()

	const agentMountFile = "agent-mounts.json"

	// Check if agent mounts file already exists and if it matches the new one.
	curAgentMountJSON, _ := filesystem.ReadRegularFileInRoot(configRoot, agentMountFile)
	if bytes.Equal(curAgentMountJSON, newAgentMountJSON) {
		return nil // No change, nothing to do.
	}

	// Write the agent mount config.
	d.logger.Debug("Writing agent mounts config", logger.Ctx{"file": agentMountFile})
	err = filesystem.WriteRegularFileInRoot(configRoot, agentMountFile, newAgentMountJSON, 0400)
	if err != nil {
		return fmt.Errorf("Failed writing agent mounts file: %w", err)
	}

	return nil
}
