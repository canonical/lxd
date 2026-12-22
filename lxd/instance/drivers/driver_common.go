package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	agentAPI "github.com/canonical/lxd/lxd-agent/api"
	"github.com/canonical/lxd/lxd/backup"
	backupConfig "github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/device"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/device/filters"
	"github.com/canonical/lxd/lxd/device/nictype"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/locking"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	storageDrivers "github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

// ErrExecCommandNotFound indicates the command is not found.
var ErrExecCommandNotFound = api.StatusErrorf(http.StatusBadRequest, "Command not found")

// ErrExecCommandNotExecutable indicates the command is not executable.
var ErrExecCommandNotExecutable = api.StatusErrorf(http.StatusBadRequest, "Command not executable")

// ErrInstanceIsStopped indicates that the instance is stopped.
var ErrInstanceIsStopped = api.StatusErrorf(http.StatusBadRequest, "The instance is already stopped")

// deviceManager is an interface that allows managing device lifecycle.
type deviceManager interface {
	deviceAdd(dev device.Device, instanceRunning bool) error
	deviceRemove(dev device.Device, instanceRunning bool) error
	deviceStart(dev device.Device, instanceRunning bool) (*deviceConfig.RunConfig, error)
	deviceStop(dev device.Device, instanceRunning bool, stopHookNetnsPath string) error
}

// common provides structure common to all instance types.
type common struct {
	state *state.State

	architecture    int
	creationDate    time.Time
	dbType          instancetype.Type
	description     string
	ephemeral       bool
	expandedConfig  map[string]string
	expandedDevices deviceConfig.Devices
	expiryDate      time.Time
	id              int
	lastUsedDate    time.Time
	localConfig     map[string]string
	localDevices    deviceConfig.Devices
	logger          logger.Logger
	name            string
	node            string
	profiles        []api.Profile
	project         api.Project
	isSnapshot      bool
	stateful        bool

	// Cached handles.
	// Do not use these variables directly, instead use their associated get functions so they
	// will be initialised on demand.
	storagePool storagePools.Pool

	// volatileSetPersistDisable indicates whether the VolatileSet function should persist changes to the DB.
	volatileSetPersistDisable bool
}

// rebuildConfigResetPolicy lists the volatile keys reset by a rebuild.
// The on-disk ID map is reset, but "volatile.idmap.next" is kept as the map allocated for the next start
// still applies. Dropping it would make the next start fall back to "volatile.idmap.current", which may be
// an older map that overlaps ranges since allocated to other containers.
var rebuildConfigResetPolicy = api.ConfigKeyPolicy{
	Remove: []string{
		"volatile.last_state.idmap",
	},
}

//
// SECTION: property getters
//

// Architecture returns the instance's architecture.
func (d *common) Architecture() int {
	return d.architecture
}

// CreationDate returns the instance's creation date.
func (d *common) CreationDate() time.Time {
	return d.creationDate
}

// Type returns the instance's type.
func (d *common) Type() instancetype.Type {
	return d.dbType
}

// Description returns the instance's description.
func (d *common) Description() string {
	return d.description
}

// IsEphemeral returns whether the instance is ephemeral or not.
func (d *common) IsEphemeral() bool {
	return d.ephemeral
}

// ExpandedConfig returns instance's expanded config.
func (d *common) ExpandedConfig() map[string]string {
	return d.expandedConfig
}

// ExpandedDevices returns instance's expanded device config.
func (d *common) ExpandedDevices() deviceConfig.Devices {
	return d.expandedDevices
}

// ExpiryDate returns when this snapshot expires.
func (d *common) ExpiryDate() time.Time {
	if d.isSnapshot {
		return d.expiryDate
	}

	// Return zero time if the instance is not a snapshot.
	return time.Time{}
}

// ID gets instances's ID.
func (d *common) ID() int {
	return d.id
}

// LastUsedDate returns the instance's last used date.
func (d *common) LastUsedDate() time.Time {
	return d.lastUsedDate
}

// LocalConfig returns the instance's local config.
func (d *common) LocalConfig() map[string]string {
	return d.localConfig
}

// LocalDevices returns the instance's local device config.
func (d *common) LocalDevices() deviceConfig.Devices {
	return d.localDevices
}

// Name returns the instance's name.
func (d *common) Name() string {
	return d.name
}

// CloudInitID returns the cloud-init instance-id.
func (d *common) CloudInitID() string {
	id := d.LocalConfig()["volatile.cloud-init.instance-id"]
	if id != "" {
		return id
	}

	return d.name
}

// Location returns instance's location.
func (d *common) Location() string {
	return d.node
}

// Profiles returns the instance's profiles.
func (d *common) Profiles() []api.Profile {
	return d.profiles
}

// Project returns instance's project.
func (d *common) Project() api.Project {
	return d.project
}

// IsSnapshot returns whether instance is snapshot or not.
func (d *common) IsSnapshot() bool {
	return d.isSnapshot
}

// IsStateful returns whether instance is stateful or not.
func (d *common) IsStateful() bool {
	return d.stateful
}

//
// SECTION: general functions
//

// Backups returns a list of backups.
func (d *common) Backups() ([]backup.InstanceBackup, error) {
	var backupNames []string

	// Get all the backups
	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		backupNames, err = tx.GetInstanceBackups(ctx, d.project.Name, d.name)
		return err
	})
	if err != nil {
		return nil, err
	}

	// Build the backup list
	backups := []backup.InstanceBackup{}
	for _, backupName := range backupNames {
		backup, err := instance.BackupLoadByName(d.state, d.project.Name, backupName)
		if err != nil {
			return nil, err
		}

		backups = append(backups, *backup)
	}

	return backups, nil
}

// DeferTemplateApply records a template trigger to apply on next instance start.
func (d *common) DeferTemplateApply(trigger instance.TemplateTrigger) error {
	// Avoid over-writing triggers that have already been set.
	if d.localConfig["volatile.apply_template"] != "" {
		return nil
	}

	volatileKey := "volatile.apply_template"
	err := d.VolatileSet(map[string]string{volatileKey: string(trigger)})
	if err != nil {
		return fmt.Errorf("Failed setting config key %q: %w", volatileKey, err)
	}

	return nil
}

// Snapshots returns a list of snapshots.
func (d *common) Snapshots() ([]instance.Instance, error) {
	if d.isSnapshot {
		return []instance.Instance{}, nil
	}

	var snapshotArgs map[int]db.InstanceArgs

	// Get all the snapshots for instance.
	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		filter := dbCluster.InstanceSnapshotFilter{
			Project:  &d.project.Name,
			Instance: &d.name,
		}

		dbSnapshots, err := dbCluster.GetInstanceSnapshots(ctx, tx.Tx(), filter)
		if err != nil {
			return err
		}

		dbInstances := make([]dbCluster.Instance, len(dbSnapshots))
		for i, s := range dbSnapshots {
			dbInstances[i] = s.ToInstance(d.name, d.node, d.dbType, d.architecture)
		}

		snapshotArgs, err = tx.InstancesToInstanceArgs(ctx, false, dbInstances...)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	snapshots := make([]instance.Instance, 0, len(snapshotArgs))
	for _, snapshotArg := range snapshotArgs {
		// Populate profile info that was already loaded.
		snapshotArg.Profiles = d.profiles

		snapInst, err := instance.Load(d.state, snapshotArg, d.project)
		if err != nil {
			return nil, err
		}

		snapshots = append(snapshots, instance.Instance(snapInst))
	}

	sort.SliceStable(snapshots, func(i, j int) bool {
		iCreation := snapshots[i].CreationDate()
		jCreation := snapshots[j].CreationDate()

		// Prefer sorting by creation date.
		if iCreation.Before(jCreation) {
			return true
		}

		// But if creation date is the same, then sort by ID.
		if iCreation.Equal(jCreation) && snapshots[i].ID() < snapshots[j].ID() {
			return true
		}

		return false
	})

	return snapshots, nil
}

// VolatileSet sets one or more volatile config keys.
func (d *common) VolatileSet(changes map[string]string) error {
	// Quick check.
	for key := range changes {
		if !strings.HasPrefix(key, instancetype.ConfigVolatilePrefix) {
			return errors.New("Only volatile keys can be modified with VolatileSet")
		}
	}

	// Update the database if required.
	if !d.volatileSetPersistDisable {
		var err error
		if d.isSnapshot {
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(_ context.Context, tx *db.ClusterTx) error {
				return tx.UpdateInstanceSnapshotConfig(d.id, changes)
			})
		} else {
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(_ context.Context, tx *db.ClusterTx) error {
				return tx.UpdateInstanceConfig(d.id, changes)
			})
		}

		if err != nil {
			return fmt.Errorf("Failed setting volatile config: %w", err)
		}
	}

	// Apply the change locally.
	for key, value := range changes {
		if value == "" {
			delete(d.expandedConfig, key)
			delete(d.localConfig, key)
			continue
		}

		d.expandedConfig[key] = value
		d.localConfig[key] = value
	}

	return nil
}

//
// SECTION: path getters
//

// ConsoleBufferLogPath returns the instance's console buffer log path.
func (d *common) ConsoleBufferLogPath() string {
	return filepath.Join(d.LogPath(), "console.log")
}

// DevicesPath returns the instance's devices path.
func (d *common) DevicesPath() string {
	name := project.Instance(d.project.Name, d.name)
	return shared.VarPath("devices", name)
}

// LogPath returns the instance's log path.
func (d *common) LogPath() string {
	name := project.Instance(d.project.Name, d.name)
	return shared.LogPath(name)
}

// Path returns the instance's path.
func (d *common) Path() string {
	return storagePools.InstancePath(d.dbType, d.project.Name, d.name, d.isSnapshot)
}

// OpenRootfs opens the instance's rootfs directory as a confined *os.Root.
// Caller must close the returned Root.
func (d *common) OpenRootfs() (*os.Root, error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	return filesystem.OpenDirInRoot(instanceRoot, "rootfs")
}

// OpenExecOutput opens the instance's exec-output directory as a confined *os.Root, creating it if absent.
// Caller must close the returned Root.
func (d *common) OpenExecOutput() (*os.Root, error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	return filesystem.OpenOrCreateDirInRoot(instanceRoot, "exec-output", 0700)
}

// OpenTemplates opens the instance's templates directory as a confined *os.Root, creating it if absent.
// Caller must close the returned Root.
func (d *common) OpenTemplates() (*os.Root, error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	return filesystem.OpenOrCreateDirInRoot(instanceRoot, "templates", 0700)
}

// OpenConfig opens the instance's config directory as a confined *os.Root, creating it if absent.
// Caller must close the returned Root.
func (d *common) OpenConfig() (*os.Root, error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	return filesystem.OpenOrCreateDirInRoot(instanceRoot, "config", 0500)
}

// OpenBitmaps opens the instance's bitmaps directory as a confined *os.Root.
// It fails with an error wrapping fs.ErrNotExist if the directory is absent.
// Caller must close the returned Root.
func (d *common) OpenBitmaps() (*os.Root, error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	return filesystem.OpenDirInRoot(instanceRoot, qemuBitmapsDir)
}

// OpenOrCreateBitmaps is like OpenBitmaps but creates the directory if absent.
// Caller must close the returned Root.
func (d *common) OpenOrCreateBitmaps() (*os.Root, error) {
	instanceRoot, err := d.OpenRoot()
	if err != nil {
		return nil, err
	}

	defer func() { _ = instanceRoot.Close() }()

	return filesystem.OpenOrCreateDirInRoot(instanceRoot, qemuBitmapsDir, 0700)
}

// OpenRoot opens the instance's root directory as a confined *os.Root.
func (d *common) OpenRoot() (*os.Root, error) {
	root, err := os.OpenRoot(d.Path())
	if err != nil {
		return nil, err
	}

	return root, nil
}

// OpenLogs opens the instance's log directory as a confined *os.Root.
// Caller must close the returned Root.
func (d *common) OpenLogs() (*os.Root, error) {
	return os.OpenRoot(d.LogPath())
}

// OpenDevices opens the instance's devices directory as a confined *os.Root.
// Caller must close the returned Root.
func (d *common) OpenDevices() (*os.Root, error) {
	return os.OpenRoot(d.DevicesPath())
}

// ShmountsPath returns the instance's shared mounts path.
func (d *common) ShmountsPath() string {
	name := project.Instance(d.project.Name, d.name)
	return shared.VarPath("shmounts", name)
}

// StatePath returns the instance's state path.
func (d *common) StatePath() string {
	return filepath.Join(d.Path(), "state")
}

// StoragePool returns the storage pool name.
func (d *common) StoragePool() (string, error) {
	pool, err := d.getStoragePool()
	if err != nil {
		return "", err
	}

	return pool.Name(), nil
}

//
// SECTION: internal functions
//

// deviceVolatile returns the named device's volatile config, with its device prefix removed from the keys.
func (d *common) deviceVolatile(devName string) map[string]string {
	prefix := "volatile." + devName + "."

	// The keys of a device named after this one plus "." also start with this device's prefix.
	var otherPrefixes []string
	for _, devices := range []deviceConfig.Devices{d.localDevices, d.expandedDevices} {
		for name := range devices {
			if strings.HasPrefix(name, devName+".") {
				otherPrefixes = append(otherPrefixes, "volatile."+name+".")
			}
		}
	}

	volatile := make(map[string]string)
	for k, v := range d.localConfig {
		key, found := strings.CutPrefix(k, prefix)
		if !found {
			continue
		}

		if shared.StringHasPrefix(k, otherPrefixes...) {
			continue
		}

		volatile[key] = v
	}

	return volatile
}

// deviceVolatileReset resets a device's volatile data when its removed or updated in such a way
// that it is removed then added immediately afterwards.
func (d *common) deviceVolatileReset(devName string, oldConfig, newConfig deviceConfig.Device) error {
	volatileClear := make(map[string]string)
	devicePrefix := "volatile." + devName + "."

	newNICType, err := nictype.NICType(d.state, d.project.Name, newConfig)
	if err != nil {
		return err
	}

	oldNICType, err := nictype.NICType(d.state, d.project.Name, oldConfig)
	if err != nil {
		return err
	}

	// If the device type has changed, remove all old volatile keys.
	// This will occur if the newConfig is empty (i.e the device is actually being removed) or
	// if the device type is being changed but keeping the same name.
	if newConfig["type"] != oldConfig["type"] || newNICType != oldNICType {
		for devKey := range d.deviceVolatile(devName) {
			volatileClear[devicePrefix+devKey] = ""
		}

		return d.VolatileSet(volatileClear)
	}

	// If the device type remains the same, then just remove any volatile keys that have
	// the same key name present in the new config (i.e the new config is replacing the
	// old volatile key).
	for devKey := range d.deviceVolatile(devName) {
		_, found := newConfig[devKey]
		if found {
			volatileClear[devicePrefix+devKey] = ""
		}
	}

	return d.VolatileSet(volatileClear)
}

// deviceVolatileGetFunc returns a function that retrieves a named device's volatile config and
// removes its device prefix from the keys.
func (d *common) deviceVolatileGetFunc(devName string) func() map[string]string {
	return func() map[string]string {
		return d.deviceVolatile(devName)
	}
}

// deviceVolatileSetFunc returns a function that can be called to save a named device's volatile
// config using keys that do not have the device's name prefixed.
func (d *common) deviceVolatileSetFunc(devName string) func(save map[string]string) error {
	return func(save map[string]string) error {
		volatileSave := make(map[string]string)
		for k, v := range save {
			volatileSave[fmt.Sprintf("volatile.%s.%s", devName, k)] = v
		}

		return d.VolatileSet(volatileSave)
	}
}

// postMigrateSendCommon handles common instance post-migration steps.
func (d *common) postMigrateSendCommon(inst instance.Instance, clusterMoveSourceName string) error {
	// Perform post-migration device cleanup.
	for devName, devConfig := range d.ExpandedDevices() {
		dev, err := d.deviceLoad(inst, devName, devConfig)
		if err != nil {
			logger.Error("Failed loading device during post-migration steps on source", logger.Ctx{"devName": devName, "err": err})
		}

		if dev != nil {
			err = dev.PostMigrateSend(clusterMoveSourceName)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// expandConfig applies the config of each profile in order, followed by the local config.
func (d *common) expandConfig() error {
	var globalConfigDump map[string]string
	if d.state.GlobalConfig != nil {
		globalConfigDump = d.state.GlobalConfig.Dump()
	}

	d.expandedConfig = instancetype.ExpandInstanceConfig(globalConfigDump, d.localConfig, d.profiles)
	d.expandedDevices = instancetype.ExpandInstanceDevices(d.localDevices, d.profiles)

	return nil
}

// restartCommon handles the common part of instance restarts.
func (d *common) restartCommon(ctx context.Context, inst instance.Instance, timeout time.Duration, progressReporter ioprogress.ProgressReporter) error {
	// Handle ephemeral instances.
	ephemeral := inst.IsEphemeral()

	ctxMap := logger.Ctx{
		"action":    "shutdown",
		"created":   d.creationDate,
		"ephemeral": ephemeral,
		"used":      d.lastUsedDate,
		"timeout":   timeout}

	d.logger.Info("Restarting instance", ctxMap)

	// Set when an interrupted restart deletes the ephemeral instance, so the flag isn't restored afterwards.
	deleted := false

	if ephemeral {
		// Unset ephemeral flag
		args := db.InstanceArgs{
			Architecture: inst.Architecture(),
			Config:       inst.LocalConfig(),
			Description:  inst.Description(),
			Devices:      inst.LocalDevices(),
			Ephemeral:    false,
			Profiles:     inst.Profiles(),
			Project:      inst.Project().Name,
			Type:         inst.Type(),
			Snapshot:     inst.IsSnapshot(),
		}

		err := inst.Update(ctx, args, instance.UpdateActionInternal)
		if err != nil {
			return err
		}

		// On function return, set the flag back on
		defer func() {
			if deleted {
				return
			}

			args.Ephemeral = ephemeral
			_ = inst.Update(ctx, args, instance.UpdateActionInternal)
		}()
	}

	// Setup a new operation for the stop/shutdown phase. This is done after the ephemeral flag update, as
	// Update() inherits and completes any running restart operation.
	op, err := operationlock.Create(d.Project().Name, d.Name(), operationlock.ActionRestart, true, true)
	if err != nil {
		return fmt.Errorf("Create restart operation: %w", err)
	}

	if timeout == 0 {
		err := inst.Stop(ctx, false)
		if err != nil {
			op.Done(err)
			return err
		}
	} else {
		if inst.IsFrozen() {
			err = errors.New("Instance is not running")
			op.Done(err)
			return err
		}

		err := inst.Shutdown(ctx, timeout)
		if err != nil {
			op.Done(err)
			return err
		}

		// A forced stop issued while waiting for the shutdown takes over the restart operation. The user
		// asked for the instance to be stopped, so don't start it again.
		if op.GetStopRequested() {
			d.logger.Info("Restart interrupted by stop request", ctxMap)

			// The stop ran while the ephemeral flag was unset, so the instance wasn't deleted by the
			// stop hook. Delete it now, the same way the stop hook would have.
			if ephemeral {
				err = inst.Delete(ctx, true, "", nil)
				if err != nil {
					return fmt.Errorf("Failed deleting ephemeral instance: %w", err)
				}

				deleted = true
			}

			return errors.New("Instance restart was interrupted by a stop request")
		}
	}

	// Setup a new operation for the start phase.
	op, err = operationlock.Create(d.Project().Name, d.Name(), operationlock.ActionRestart, true, true)
	if err != nil {
		return fmt.Errorf("Create restart (for start) operation: %w", err)
	}

	err = inst.Start(ctx, false, progressReporter)
	if err != nil {
		op.Done(err)
		return err
	}

	d.logger.Info("Restarted instance", ctxMap)
	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestarted.Event(ctx, d, nil))

	return nil
}

// rebuildCommon handles the common part of instance rebuilds.
func (d *common) rebuildCommon(ctx context.Context, inst instance.Instance, img *api.Image, progressReporter ioprogress.ProgressReporter) error {
	instLocalConfig := d.localConfig

	// Reset the "image.*" keys.
	for k := range instLocalConfig {
		if strings.HasPrefix(k, "image.") {
			delete(instLocalConfig, k)
		}
	}

	delete(instLocalConfig, "volatile.base_image")
	if img != nil {
		for k, v := range img.Properties {
			instLocalConfig["image."+k] = v
		}

		instLocalConfig["volatile.base_image"] = img.Fingerprint
		instLocalConfig["volatile.uuid.generation"] = instLocalConfig["volatile.uuid"]
	}

	// Reset relevant volatile keys.
	rebuildConfigResetPolicy.Apply(instLocalConfig, nil)

	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	err = pool.DeleteInstance(inst, progressReporter)
	if err != nil {
		return err
	}

	// Any saved runtime state was on the deleted volume, and the new volume must not be restored from a state
	// file supplied by the image.
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.UpdateInstanceStatefulFlag(ctx, d.id, false)
	})
	if err != nil {
		return fmt.Errorf("Failed clearing instance stateful flag: %w", err)
	}

	d.stateful = false

	// Rebuild as empty if there is no image provided.
	if img == nil {
		err = pool.CreateInstance(inst, nil)
		if err != nil {
			return err
		}
	} else {
		err = pool.CreateInstanceFromImage(ctx, inst, img.Fingerprint, progressReporter)
		if err != nil {
			return err
		}
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		err = dbCluster.UpdateInstanceConfig(ctx, tx.Tx(), int64(inst.ID()), instLocalConfig)
		if err != nil {
			return err
		}

		if img != nil {
			err = tx.UpdateImageLastUseDate(ctx, inst.Project().Name, img.Fingerprint, time.Now().UTC())
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	d.localConfig = instLocalConfig
	return nil
}

// deleteAttachedVolumeSnapshots deletes the attached volume snapshots for a snapshot instance.
// When diskVolumesMode is "all-exclusive", it deletes the attached volume snapshots.
// Only snapshots of volumes attached to the parent instance are deleted.
func (d *common) deleteAttachedVolumeSnapshots(ctx context.Context, snapInst instance.Instance, parent instance.Instance, diskVolumesMode string, progressReporter ioprogress.ProgressReporter) error {
	// Get attached volume snapshot UUIDs from the snapshot instance.
	attachedVolumeUUIDs, err := parseVolatileAttachedVolumes(snapInst)
	if err != nil {
		return err
	}

	if len(attachedVolumeUUIDs) == 0 {
		return nil
	}

	attachedVolumes, err := d.getAttachedVolumes(parent)
	if err != nil {
		return fmt.Errorf("Failed getting attached volumes: %w", err)
	}

	sharedVolumeNames, err := d.sharedAttachedVolumes(parent, attachedVolumes)
	if err != nil {
		return fmt.Errorf("Failed checking shared status of attached volumes: %w", err)
	}

	// Get attached volume snapshots.
	toDelete, err := d.getAttachedVolumeSnapshots(snapInst, attachedVolumeUUIDs, attachedVolumes)
	if err != nil {
		return fmt.Errorf("Failed getting attached volume snapshots: %w", err)
	}

	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	// Delete the attached volume snapshots.
	storageCache := storagePools.NewStorageCache(pool) // Create storage cache for pool lookups.
	for _, vol := range toDelete {
		// A volume another instance also attaches is not exclusive to this one, so its snapshots are left alone,
		// as an all-exclusive snapshot leaves the volume out and a restore refuses it.
		volName, _, _ := api.GetParentAndSnapshotName(vol.Name)
		_, isShared := sharedVolumeNames[vol.Pool+"/"+volName]
		if isShared {
			d.logger.Warn("Skipping volume snapshot of a volume attached to another instance", logger.Ctx{"pool": vol.Pool, "volume": vol.Name, "project": vol.Project})
			continue
		}

		pool, err := storageCache.GetPool(vol.Pool)
		if err != nil {
			return fmt.Errorf("Failed loading storage pool %q: %w", vol.Pool, err)
		}

		err = pool.DeleteCustomVolumeSnapshot(ctx, vol.Project, vol.Name, progressReporter)
		if err != nil {
			return fmt.Errorf("Failed deleting attached volume %q snapshot in storage pool %q: %w", vol.Name, vol.Pool, err)
		}
	}

	return nil
}

// validatePeerRename checks that the instance is not participating in a peer relationship.
func (d *common) validatePeerRename() error {
	for deviceName, devConfig := range d.LocalDevices() {
		if devConfig["type"] == "nic" && devConfig["peer"] != "" {
			return fmt.Errorf("Instance cannot be renamed while device %q is peered; unset its peer option first", deviceName)
		}
	}

	return nil
}

// deleteCommon handles common delete logic for LXC and QEMU instances.
//
// It performs the following shared operations:
// - Backup file lock management.
// - Operation lock setup.
// - Running state check.
// - Calls driver-specific delete function.
// - Attached volume snapshot deletion for snapshots (if diskVolumesMode is "all-exclusive").
// - Parent backup file update for snapshots.
func (d *common) deleteCommon(ctx context.Context, inst instance.Instance, force bool, diskVolumesMode string, progressReporter ioprogress.ProgressReporter) error {
	isSnapshot := inst.IsSnapshot()

	if isSnapshot {
		unlock, err := d.updateBackupFileLock(context.Background())
		if err != nil {
			return fmt.Errorf("Failed acquiring update backup file lock: %w", err)
		}

		defer unlock()
	}

	// Setup a new operation.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), operationlock.ActionDelete, nil, false, false)
	if err != nil {
		return fmt.Errorf("Failed creating instance delete operation: %w", err)
	}

	defer op.Done(nil)

	if inst.IsRunning() {
		return api.StatusErrorf(http.StatusBadRequest, "Instance is running")
	}

	// An export has the volume snapshots and the config volume snapshot of an instance snapshot mounted.
	// A virtual machine without a storage pool has no export.
	if inst.Type() == instancetype.VM {
		pool, err := d.getStoragePool()
		if err != nil && !response.IsNotFoundError(err) {
			return err
		}

		if pool != nil {
			err = storagePools.NBDExportInUse(pool.Name(), storageDrivers.VolumeTypeVM, d.project.Name, inst.Name())
			if err != nil {
				return err
			}
		}
	}

	var parent instance.Instance
	if isSnapshot {
		parentName, snapName, _ := api.GetParentAndSnapshotName(inst.Name())

		// Load the parent for backup file refresh.
		parent, err = instance.LoadByProjectAndName(d.state, d.project.Name, parentName)
		if err != nil {
			return fmt.Errorf("Invalid parent: %w", err)
		}

		// The bitmap named after the snapshot has no snapshot to belong to once the snapshot is deleted.
		if inst.Type() == instancetype.VM {
			err = parent.DeleteBitmap(snapName)
			if err != nil {
				return fmt.Errorf("Failed deleting bitmap: %w", err)
			}
		}
	}

	switch s := inst.(type) {
	case *lxc:
		err = s.delete(ctx, force)
		if err != nil {
			return err
		}

	case *qemu:
		err = s.delete(ctx, force)
		if err != nil {
			return err
		}

	default:
		d.logger.Error("Failed deleting instance")
	}

	if isSnapshot {
		// Delete attached volume snapshots (if requested).
		if diskVolumesMode == api.DiskVolumesModeAllExclusive {
			err = d.deleteAttachedVolumeSnapshots(ctx, inst, parent, diskVolumesMode, progressReporter)
			if err != nil {
				return fmt.Errorf("Failed deleting attached volume snapshots: %w", err)
			}
		}

		// Update the backup file.
		err = parent.UpdateBackupFile()
		if err != nil {
			return fmt.Errorf("Failed updating parent backup file: %w", err)
		}
	}

	return nil
}

// runHooks executes the callback functions returned from a function.
func (d *common) runHooks(hooks []func() error) error {
	// Run any post start hooks.
	for _, hook := range hooks {
		err := hook()
		if err != nil {
			return err
		}
	}

	return nil
}

// internalConfigKeyPolicy lists the config keys that only LXD writes. A user-requested instance update must not
// set, change or clear them, so it is applied with the instance's current config as the source. A nil source
// keeps the values of the request.
//
//   - "volatile.attached_volumes" records which volume snapshot each device maps to when an instance snapshot of
//     attached custom volumes is created. An all-exclusive delete or restore of the instance snapshot acts on the
//     volume snapshots it names (GHSA-38x5-q5r6-cc48).
var internalConfigKeyPolicy = api.ConfigKeyPolicy{
	Immutable: []string{
		"volatile.attached_volumes",
	},
}

// parseVolatileAttachedVolumes returns the device name to snapshot UUID map an all-exclusive snapshot records.
// A snapshot of an instance with no snapshottable attached volumes records nothing, so an absent key means
// the snapshot captured the root volume alone rather than that a record was lost.
func parseVolatileAttachedVolumes(snapInst instance.Instance) (map[string]string, error) {
	value := snapInst.LocalConfig()["volatile.attached_volumes"]
	if value == "" {
		return nil, nil
	}

	var attachedVolumeUUIDs map[string]string
	err := json.Unmarshal([]byte(value), &attachedVolumeUUIDs)
	if err != nil {
		return nil, fmt.Errorf(`Failed parsing "volatile.attached_volumes": %w`, err)
	}

	return attachedVolumeUUIDs, nil
}

// getAttachedVolumeSnapshots returns storage volume snapshots matching the snapshot UUIDs stored in "volatile.attached_volumes"
// that are snapshots of a volume in attachedVolumes.
// Used for multi-volume instance snapshot restores and deletes.
func (d *common) getAttachedVolumeSnapshots(inst instance.Instance, volatileAttachedVolumes map[string]string, attachedVolumes map[string]db.StorageVolume) ([]*db.StorageVolume, error) {
	// An empty record means the snapshot captured the root volume alone. Querying with no UUIDs would filter
	// nothing and return every custom volume in the project.
	if len(volatileAttachedVolumes) == 0 {
		return nil, nil
	}

	// Convert map values to slice of snapshot UUIDs for database query (filter storage volumes by snapshot UUID).
	uuids := make([]string, 0, len(volatileAttachedVolumes))
	for _, uuid := range volatileAttachedVolumes {
		uuids = append(uuids, uuid)
	}

	customType := dbCluster.StoragePoolVolumeTypeCustom
	instanceProject := inst.Project()
	effectiveProject := project.StorageVolumeProjectFromRecord(&instanceProject, dbCluster.StoragePoolVolumeTypeCustom)

	filter := db.StorageVolumeFilter{
		Type:    &customType,
		Project: &effectiveProject,
		UUIDs:   uuids,
	}

	var volumes []*db.StorageVolume
	err := d.state.DB.Cluster.Transaction(d.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		volumes, err = tx.GetStorageVolumes(ctx, true, filter)

		return err
	})
	if err != nil {
		return nil, err
	}

	// A recorded UUID can also be the UUID of a volume that is not a snapshot. It is skipped, as an error naming
	// it would disclose a volume the instance does not attach.
	attached, others := volumeSnapshotsOfAttachedVolumes(volumes, attachedVolumes)
	for _, vol := range others {
		d.logger.Warn("Skipping volume that is not a snapshot of a volume attached to the instance", logger.Ctx{"pool": vol.Pool, "volume": vol.Name, "project": vol.Project})
	}

	return attached, nil
}

// volumeSnapshotsOfAttachedVolumes splits volSnapshots into the snapshots of a volume in attachedVolumes and
// the others.
// The "volatile.attached_volumes" of an instance snapshot made by an older LXD, or recovered from a storage pool,
// can name a snapshot of any custom volume, and an all-exclusive delete or restore must only act on volumes the
// instance attaches. The volume is matched rather than the device, whose name can change after the snapshot.
// An ISO volume is never matched, as an all-exclusive snapshot leaves it out and the request handler does not
// check entitlements on it.
func volumeSnapshotsOfAttachedVolumes(volSnapshots []*db.StorageVolume, attachedVolumes map[string]db.StorageVolume) (attached []*db.StorageVolume, others []*db.StorageVolume) {
	for _, volSnapshot := range volSnapshots {
		isAttached := false
		for _, vol := range attachedVolumes {
			if vol.ContentType != dbCluster.StoragePoolVolumeContentTypeNameISO && isSnapshotOf(volSnapshot, vol) {
				isAttached = true
				break
			}
		}

		if isAttached {
			attached = append(attached, volSnapshot)
		} else {
			others = append(others, volSnapshot)
		}
	}

	return attached, others
}

// isSnapshotOf reports whether volSnapshot is a snapshot of vol.
func isSnapshotOf(volSnapshot *db.StorageVolume, vol db.StorageVolume) bool {
	parentName, _, isSnapshot := api.GetParentAndSnapshotName(volSnapshot.Name)

	return isSnapshot && vol.Project == volSnapshot.Project && vol.Pool == volSnapshot.Pool && vol.Name == parentName
}

// getAttachedVolumes returns a map of device names to storage volumes that are attached to the instance.
func (d *common) getAttachedVolumes(inst instance.Instance) (attachedVolumes map[string]db.StorageVolume, err error) {
	devices := inst.ExpandedDevices()

	// Retrieve the instance's root disk volume storage pool.
	_, rootDiskDevice, err := api.GetRootDiskDevice(devices.CloneNative())
	if err != nil {
		return nil, fmt.Errorf("Failed getting root disk: %w", err)
	}

	if rootDiskDevice["pool"] == "" {
		return nil, errors.New("The instance's root device is missing the pool property")
	}

	// Load the root disk volume's storage pool.
	rootDiskPool, err := storagePools.LoadByName(d.state, rootDiskDevice["pool"])
	if err != nil {
		return nil, fmt.Errorf("Failed loading storage pool: %w", err)
	}

	// Create a storage cache for pool lookups.
	storageCache := storagePools.NewStorageCache(rootDiskPool)

	// Get attached storage volumes.
	attachedVolumes = make(map[string]db.StorageVolume)
	instanceProject := inst.Project()

	// A project that does not own its custom volumes keeps them in the default project, which is where the
	// device's source resolves.
	storageProject := project.StorageVolumeProjectFromRecord(&instanceProject, dbCluster.StoragePoolVolumeTypeCustom)

	for name, dev := range devices.Filter(filters.IsCustomVolumeDisk) {
		// Storage cache lookup.
		pool, err := storageCache.GetPool(dev["pool"])
		if err != nil {
			return nil, fmt.Errorf("Failed getting storage pool of device %q: %w", name, err)
		}

		volName, _, _ := api.GetParentAndSnapshotName(dev["source"])

		err = d.state.DB.Cluster.Transaction(d.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
			vol, err := tx.GetStoragePoolVolume(ctx, pool.ID(), storageProject, dbCluster.StoragePoolVolumeTypeCustom, volName, true)
			if err != nil {
				return err
			}

			attachedVolumes[name] = *vol
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	return attachedVolumes, nil
}

// otherVolumeUsers reports the instances attaching each of the given custom volumes apart from inst itself,
// keyed as pool/name, using a single scan of the instance list. Volumes no other instance attaches have no
// entry, which is what makes them exclusive to inst.
func (d *common) otherVolumeUsers(inst instance.Instance, vols []*db.StorageVolume) (map[string][]db.InstanceArgs, error) {
	others := make(map[string][]db.InstanceArgs, len(vols))
	if len(vols) == 0 {
		return others, nil
	}

	instanceProject := inst.Project()
	storageProject := project.StorageVolumeProjectFromRecord(&instanceProject, dbCluster.StoragePoolVolumeTypeCustom)

	var users map[string][]db.InstanceArgs
	err := d.state.DB.Cluster.Transaction(d.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		users, err = storagePools.VolumesUsedBy(ctx, tx, storageProject, vols)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("Failed finding users of attached volumes: %w", err)
	}

	for volKey, volUsers := range users {
		volUsers = slices.DeleteFunc(volUsers, func(user db.InstanceArgs) bool {
			return instance.IsSameLogicalInstance(inst, &user)
		})

		if len(volUsers) > 0 {
			others[volKey] = volUsers
		}
	}

	return others, nil
}

// sharedAttachedVolumes returns the set of volumes in attachedVolumes that are also attached to at least one
// other instance in the same project. Profile references do not count here: a volume only reachable through a
// profile applied to this instance alone is still exclusive to it.
func (d *common) sharedAttachedVolumes(inst instance.Instance, attachedVolumes map[string]db.StorageVolume) (map[string]struct{}, error) {
	vols := make([]*db.StorageVolume, 0, len(attachedVolumes))
	for _, vol := range attachedVolumes {
		vols = append(vols, &vol)
	}

	others, err := d.otherVolumeUsers(inst, vols)
	if err != nil {
		return nil, err
	}

	sharedVols := make(map[string]struct{}, len(others))
	for volKey := range others {
		sharedVols[volKey] = struct{}{}
	}

	return sharedVols, nil
}

// snapshotCommon handles the common part of a snapshot.
// It creates the DB record and snapshots the instance, derives expiry from
// inst's "snapshots.expiry" if expiry is nil, mounts the instance to update
// backup.yaml, and reverts on error. The snapshot is marked stateful when
// stateful is true. When diskVolumesMode is set to [api.DiskVolumesModeAllExclusive],
// the instance's attached exclusive volumes are included in a crash-consistent
// snapshot. When bitmap is set, a bitmap named after the snapshot is created
// on every block volume of the snapshot, and the bitmaps each volume has are
// written into its volume metadata image for the config volume snapshot.
func (d *common) snapshotCommon(ctx context.Context, inst instance.Instance, name string, expiry *time.Time, stateful bool, diskVolumesMode string, bitmap bool, progressReporter ioprogress.ProgressReporter) (err error) {
	revert := revert.New()
	defer revert.Fail()

	snapshotCreationDate := time.Now().UTC()

	// If the expiry is unset, retrieve it from the instance's expanded config.
	if expiry == nil {
		// Use the snapshot creation date as reference for an exact expiry date.
		instanceSnapshotExpiry, err := shared.GetExpiry(snapshotCreationDate, inst.ExpandedConfig()["snapshots.expiry"])
		if err != nil {
			return fmt.Errorf("Failed getting snapshot expiry: %w", err)
		}

		expiry = &instanceSnapshotExpiry
	}

	// Load attached volumes for multi-volume snapshot (if requested).
	var attachedVolumes map[string]db.StorageVolume
	if diskVolumesMode == api.DiskVolumesModeAllExclusive {
		var err error
		attachedVolumes, err = d.getAttachedVolumes(inst)
		if err != nil {
			return fmt.Errorf("Failed getting attached volumes: %w", err)
		}
	}

	sharedVolumes, err := d.sharedAttachedVolumes(inst, attachedVolumes)
	if err != nil {
		return fmt.Errorf("Failed checking shared status of attached volumes: %w", err)
	}

	// Attached volumes to snapshot alongside the root, excluding ISO volumes whose
	// snapshots are unsupported, and volumes shared with other instances. An ISO-only
	// attachment does not need a crash-consistent freeze.
	snapshottableVolumes := make(map[string]db.StorageVolume, len(attachedVolumes))
	for deviceName, volume := range attachedVolumes {
		if volume.ContentType == dbCluster.StoragePoolVolumeContentTypeNameISO {
			continue
		}

		_, isShared := sharedVolumes[volume.Pool+"/"+volume.Name]
		if isShared {
			continue
		}

		snapshottableVolumes[deviceName] = volume
	}

	// "volatile.attached_volumes" is set below only from the volume snapshots this snapshot creates. A value on
	// the instance, such as one stored by an older LXD, must not be inherited, as an all-exclusive delete of the
	// snapshot deletes every volume snapshot the key references.
	snapConfig := maps.Clone(inst.LocalConfig())
	delete(snapConfig, "volatile.attached_volumes")

	// Setup the arguments.
	args := db.InstanceArgs{
		Project:      inst.Project().Name,
		Architecture: inst.Architecture(),
		Config:       snapConfig,
		Type:         inst.Type(),
		Snapshot:     true,
		Devices:      inst.LocalDevices(),
		Ephemeral:    inst.IsEphemeral(),
		Name:         inst.Name() + shared.SnapshotDelimiter + name,
		Profiles:     inst.Profiles(),
		Stateful:     stateful,
		ExpiryDate:   *expiry,
		CreationDate: snapshotCreationDate,
		Description:  inst.Description(),
	}

	// Create the snapshot.
	snap, snapInstOp, cleanup, err := instance.CreateInternal(ctx, d.state, args, true)
	if err != nil {
		return fmt.Errorf("Failed creating instance snapshot record %q: %w", name, err)
	}

	revert.Add(cleanup)
	defer snapInstOp.Done(err)

	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	// Freeze the instance if the driver requires it or if there are snapshottable attached volumes to ensure crash-consistent snapshots.
	if (pool.Driver().Info().RunningCopyFreeze || len(snapshottableVolumes) > 0) && inst.IsRunning() && !inst.IsFrozen() {
		if len(snapshottableVolumes) > 0 {
			d.logger.Info("Freezing instance to ensure crash-consistent multi-volume snapshot", logger.Ctx{"snapshot": snap.Name()})
		} else {
			d.logger.Debug("Freezing instance as required by the storage driver", logger.Ctx{"snapshot": snap.Name()})
		}

		err = inst.Freeze(ctx)
		if err != nil {
			return err
		}

		defer func() {
			if len(snapshottableVolumes) > 0 {
				d.logger.Info("Unfreezing instance after crash-consistent multi-volume snapshot", logger.Ctx{"snapshot": snap.Name()})
			} else {
				d.logger.Debug("Unfreezing instance after storage driver freeze", logger.Ctx{"snapshot": snap.Name()})
			}

			err := inst.Unfreeze(ctx)
			if err != nil {
				d.logger.Warn("Failed unfreezing instance after snapshot", logger.Ctx{"err": err})
			}
		}()
	}

	// Pick the UUID of the root volume snapshot up front, as the snapshot bitmap file of a
	// snapshot with a bitmap records it as the instance snapshot UUID.
	rootSnapshotUUID := uuid.New().String()

	// The storage snapshots read the volumes, which lack the guest's writes while an overlay is left uncommitted.
	// CreateSnapshotBitmaps commits the overlays of the disks it handles.
	if !bitmap {
		err = storagePools.CommitInstanceDiskOverlays(inst)
		if err != nil {
			return err
		}
	}

	// Create the bitmap of the snapshot before the storage snapshots, which then match the instant it was created at.
	if bitmap {
		rootDiskName, _, err := d.getRootDiskDevice()
		if err != nil {
			return fmt.Errorf("Failed getting root disk: %w", err)
		}

		deviceNames := make([]string, 0, len(snapshottableVolumes)+1)
		deviceNames = append(deviceNames, rootDiskName)
		for deviceName := range snapshottableVolumes {
			deviceNames = append(deviceNames, deviceName)
		}

		overlayDevices, err := inst.CreateSnapshotBitmaps(rootSnapshotUUID, deviceNames, name)
		if err != nil {
			return err
		}

		// The overlays are committed once the storage snapshots are taken.
		// When the commit fails, the snapshot is kept, as its config volume snapshot already has
		// the volume metadata images and the snapshot bitmap file, and the operation fails with
		// the error that names the disk.
		// The guest writes to the overlay until a later commit succeeds.
		defer func() {
			commitErr := inst.CommitDiskOverlays(overlayDevices)
			if commitErr != nil {
				d.logger.Error("Failed committing disk overlays after snapshot", logger.Ctx{"snapshot": snap.Name(), "err": commitErr})
				if err == nil {
					err = commitErr
				}
			}

			removeErr := inst.RemoveSnapshotBitmapFile(rootSnapshotUUID)
			if removeErr != nil {
				d.logger.Warn("Failed removing snapshot bitmap file after snapshot", logger.Ctx{"snapshot": snap.Name(), "err": removeErr})
			}
		}()

		// The bitmap has no snapshot to pair with once the snapshot is reverted.
		revert.Add(func() {
			err := inst.DeleteBitmap(name)
			if err != nil {
				d.logger.Warn("Failed deleting bitmap during revert", logger.Ctx{"bitmap": name, "err": err})
			}
		})
	}

	// Snapshot root disk.
	err = pool.CreateInstanceSnapshot(snap, inst, rootSnapshotUUID, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed creating instance root volume snapshot: %w", err)
	}

	revert.Add(func() {
		switch s := snap.(type) {
		case *lxc:
			_ = s.delete(context.Background(), true)
		case *qemu:
			_ = s.delete(context.Background(), true)
		default:
			d.logger.Error("Failed deleting snapshot during revert", logger.Ctx{"snapshot": snap.Name()})
		}
	})

	// Snapshot attached disk volumes. Nothing snapshottable means nothing to record, so the snapshot is left
	// without the key rather than carrying an empty map that later reads as a lost record.
	if len(snapshottableVolumes) > 0 {
		// Snapshot attached custom volumes.
		storageCache := storagePools.NewStorageCache(pool) // Create storage cache for pool lookups.
		volatileAttachedVolumes := make(map[string]string)
		instanceProject := inst.Project()
		instanceType := inst.Type()
		for deviceName, volume := range snapshottableVolumes {
			d.logger.Info("Creating attached volume snapshot", logger.Ctx{"pool": volume.Pool, "volume": volume.Name, "project": volume.Project})

			// Use shutdown context as we don't have access to the request context.
			snapshotName, err := storagePools.VolumeDetermineNextSnapshotName(d.state.ShutdownCtx, d.state, volume.Pool, volume.Name, volume.Config)
			if err != nil {
				return fmt.Errorf("Failed determining next snapshot name for attached volume %q in storage pool %q: %w", volume.Name, volume.Pool, err)
			}

			// Attached volume snapshot description.
			description := "Created alongside " + instanceType.String() + " " + snap.Name() + " snapshot in project " + instanceProject.Name

			// Storage cache lookup.
			pool, err := storageCache.GetPool(volume.Pool)
			if err != nil {
				return err
			}

			expiry := snap.ExpiryDate() // Attached volume snapshots inherit the expiry date of the instance snapshot.
			snapshotUUID, err := pool.CreateCustomVolumeSnapshot(ctx, volume.Project, volume.Name, snapshotName, description, &expiry, progressReporter)
			if err != nil {
				return fmt.Errorf("Failed creating attached volume %q snapshot %q in storage pool %q: %w", volume.Name, snapshotName, volume.Pool, err)
			}

			// Map device name to snapshot UUID.
			// This is used to identify the attached volume snapshots during restore.
			volatileAttachedVolumes[deviceName] = snapshotUUID.String()

			revert.Add(func() {
				err := pool.DeleteCustomVolumeSnapshot(ctx, volume.Project, volume.Name+"/"+snapshotName, progressReporter)
				if err != nil {
					d.logger.Warn("Failed deleting attached volume snapshot", logger.Ctx{"pool": volume.Pool, "volume": volume.Name, "snapshot": snapshotName, "project": volume.Project, "err": err})
				}
			})
		}

		marshalled, err := json.Marshal(volatileAttachedVolumes)
		if err != nil {
			return err
		}

		// Set "volatile.attached_volumes" to map of device name to snapshot UUID on the snapshot instance.
		err = snap.VolatileSet(map[string]string{
			"volatile.attached_volumes": string(marshalled),
		})
		if err != nil {
			return fmt.Errorf("Failed setting volatile.attached_volumes: %w", err)
		}
	}

	// Mount volume for backup.yaml writing.
	_, err = pool.MountInstance(inst, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed mounting instance root volume for backup file writing during snapshot: %w", err)
	}

	defer func() {
		err := pool.UnmountInstance(inst, progressReporter)
		// Unmounting volumes while an instance is running is expected to return [storageDrivers.ErrInUse].
		if err != nil && !errors.Is(err, storageDrivers.ErrInUse) {
			d.logger.Warn("Failed unmounting instance after snapshot", logger.Ctx{"err": err})
		}
	}()

	// Attempt to update backup.yaml for instance.
	err = inst.UpdateBackupFile()
	if err != nil {
		return fmt.Errorf("Failed updating instance backup file after snapshot: %w", err)
	}

	revert.Success()
	return nil
}

func updateProgress(progressReporter ioprogress.ProgressReporter, progress string) {
	if progressReporter == nil {
		return
	}

	handler := progressReporter.ProgressHandler("instance")
	handler(ioprogress.ProgressData{
		Text: progress,
	})
}

// restoreCommon handles the common part of a restore.
// It loads the instance's storage pool and creates a restore operation lock.
// If the instance is running, it temporarily clears the ephemeral flag (if set),
// stops the instance (which unmounts its storage), and then refreshes the restore
// operation lock. The original ephemeral flag is restored on return.
// It then applies the configuration from the source instance or snapshot to the
// target instance and updates snapshot metadata.
// When diskVolumesMode is set to [api.DiskVolumesModeAllExclusive], the instance's
// attached exclusive volumes are also restored.
//
// Returns:
// - wasRunning: whether the instance was running before restore.
// - op: the restore operation lock.
// - err: error, if any.
func (d *common) restoreCommon(ctx context.Context, inst instance.Instance, source instance.Instance, diskVolumesMode string, progressReporter ioprogress.ProgressReporter) (wasRunning bool, op *operationlock.InstanceOperation, err error) {
	// Load the storage driver.
	pool, err := d.getStoragePool()
	if err != nil {
		return false, nil, err
	}

	// Check the root disk of the snapshot before stopping the instance, as the update below fails on an
	// invalid root disk and would leave the instance stopped.
	err = d.validateRestoreRootDisk(source)
	if err != nil {
		return false, nil, err
	}

	// Get attached volume snapshots.
	var restoreVolumes []*db.StorageVolume
	if diskVolumesMode == api.DiskVolumesModeAllExclusive {
		restoreVolumes, err = d.resolveRestoreSnapshots(inst, source)
		if err != nil {
			return false, nil, err
		}
	}

	op, err = operationlock.Create(d.Project().Name, d.Name(), operationlock.ActionRestore, false, false)
	if err != nil {
		return false, nil, fmt.Errorf("Failed creating instance restore operation: %w", err)
	}

	// Stop the instance.
	wasRunning = inst.IsRunning()
	if wasRunning {
		ephemeral := d.IsEphemeral()
		if ephemeral {
			// Unset ephemeral flag.
			args := db.InstanceArgs{
				Architecture: d.Architecture(),
				Config:       d.LocalConfig(),
				Description:  d.Description(),
				Devices:      d.LocalDevices(),
				Ephemeral:    false,
				Profiles:     d.Profiles(),
				Project:      d.Project().Name,
				Type:         d.Type(),
				Snapshot:     d.IsSnapshot(),
			}

			err := inst.Update(ctx, args, instance.UpdateActionInternal)
			if err != nil {
				op.Done(err)
				return false, nil, err
			}

			// On function return, set the flag back on.
			defer func() {
				args.Ephemeral = ephemeral
				err = inst.Update(ctx, args, instance.UpdateActionInternal)
				if err != nil {
					d.logger.Error("Failed restoring ephemeral flag after restore", logger.Ctx{"err": err})
				}
			}()
		}

		// This will unmount the instance storage.
		err := inst.Stop(ctx, false)
		if err != nil {
			op.Done(err)
			return false, nil, err
		}

		// Refresh the operation as that one is now complete.
		op, err = operationlock.Create(d.Project().Name, d.Name(), operationlock.ActionRestore, false, false)
		if err != nil {
			return false, nil, fmt.Errorf("Failed creating instance restore operation: %w", err)
		}
	}

	// Remove "volatile.attached_volumes" from instance config (only needed for multi-volume snapshot restore).
	delete(source.LocalConfig(), "volatile.attached_volumes")

	// Restore the configuration.
	args := db.InstanceArgs{
		Architecture: source.Architecture(),
		Config:       source.LocalConfig(),
		Description:  source.Description(),
		Devices:      source.LocalDevices(),
		Ephemeral:    source.IsEphemeral(),
		Profiles:     source.Profiles(),
		Project:      source.Project().Name,
		Type:         source.Type(),
		Snapshot:     source.IsSnapshot(),
	}

	// Don't pass as user-requested as there's no way to fix a bad config.
	// This will call d.UpdateBackupFile() to ensure snapshot list is up to date.
	err = inst.Update(ctx, args, instance.UpdateActionInternal)
	if err != nil {
		op.Done(err)
		return false, nil, err
	}

	// Restore the rootfs.
	err = pool.RestoreInstanceSnapshot(ctx, inst, source, nil)
	if err != nil {
		op.Done(err)
		return false, nil, fmt.Errorf("Failed restoring snapshot rootfs: %w", err)
	}

	// Restore attached volume snapshots.
	if len(restoreVolumes) > 0 {
		storageCache := storagePools.NewStorageCache(pool) // Create storage cache for pool lookups.
		for _, volume := range restoreVolumes {
			volName, snapName, _ := api.GetParentAndSnapshotName(volume.Name)

			d.logger.Debug("Restoring attached volume snapshot", logger.Ctx{"pool": volume.Pool, "volume": volName, "snapshot": snapName, "project": volume.Project})

			pool, err := storageCache.GetPool(volume.Pool)
			if err != nil {
				return false, nil, fmt.Errorf("Failed loading storage pool %q: %w", volume.Pool, err)
			}

			// Check that restoring the volume snapshot doesn't exceed project limits.
			err = d.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				dbVolume, err := tx.GetStoragePoolVolume(ctx, pool.ID(), volume.Project, dbCluster.StoragePoolVolumeTypeCustom, volName, true)
				if err != nil {
					return err
				}

				return limits.AllowVolumeUpdate(ctx, d.state.GlobalConfig, tx, volume.Project, volume.Pool, volName, api.StorageVolumePut{}, dbVolume.Config)
			})
			if err != nil {
				return false, nil, fmt.Errorf("Failed checking if volume %q snapshot %q restore is allowed in storage pool %q: %w", volName, snapName, volume.Pool, err)
			}

			err = pool.RestoreCustomVolume(ctx, volume.Project, volName, snapName, progressReporter)
			if err != nil {
				return false, nil, fmt.Errorf("Failed restoring volume %q snapshot %q in storage pool %q: %w", volume.Name, snapName, volume.Pool, err)
			}
		}
	}

	// The config volume is restored with the metadata images of the snapshot, whose bitmaps record
	// neither the writes since the snapshot nor the restore of the volumes.
	err = inst.RemoveAllMetadataImages()
	if err != nil {
		return false, nil, fmt.Errorf("Failed removing metadata images: %w", err)
	}

	return wasRunning, op, nil
}

// validateRestoreRootDisk validates the root disk of the snapshot to restore. Unlike other devices, devicesUpdate
// does not skip an invalid root disk on internal updates.
func (d *common) validateRestoreRootDisk(source instance.Instance) error {
	for _, entry := range source.ExpandedDevices().Sorted() {
		if !filters.IsRootDisk(entry.Config) {
			continue
		}

		err := device.Validate(source, d.state, entry.Name, entry.Config.Clone())
		if err != nil {
			return fmt.Errorf("Failed validation for device %q: %w", entry.Name, err)
		}
	}

	return nil
}

// resolveRestoreSnapshots returns a list of snapshot volumes to include in an instance restore.
func (d *common) resolveRestoreSnapshots(inst instance.Instance, source instance.Instance) (restoreSnapshots []*db.StorageVolume, err error) {
	attachedVolumeUUIDs, err := parseVolatileAttachedVolumes(source)
	if err != nil {
		return nil, err
	}

	// Get attached volumes (map of device name -> volume).
	attachedVolumes, err := d.getAttachedVolumes(inst)
	if err != nil {
		return nil, fmt.Errorf("Failed getting attached volumes: %w", err)
	}

	// Get attached volume snapshots.
	attachedVolumeSnapshots, err := d.getAttachedVolumeSnapshots(source, attachedVolumeUUIDs, attachedVolumes)
	if err != nil {
		return nil, err
	}

	// Build map for fast lookups.
	uuidToVolume := make(map[string]*db.StorageVolume)
	for _, vol := range attachedVolumeSnapshots {
		uuidToVolume[vol.Config["volatile.uuid"]] = vol
	}

	var missing []db.StorageVolume
	var shared []db.StorageVolume

	// Check which attached volumes have matching snapshots.
	restoreSnapshots = make([]*db.StorageVolume, 0, len(attachedVolumeSnapshots))
	for deviceName, snapshotUUID := range attachedVolumeUUIDs {
		vol, ok := uuidToVolume[snapshotUUID]
		if ok {
			restoreSnapshots = append(restoreSnapshots, vol)
		} else {
			// Get volume details for logging.
			v, ok := attachedVolumes[deviceName]
			if ok {
				missing = append(missing, v)
			}
		}
	}

	// Detect shared volumes.
	// This is required because currently the only supported disk volumes mode is "all-exclusive".
	sharedVolumeNames, err := d.sharedAttachedVolumes(inst, attachedVolumes)
	if err != nil {
		return nil, fmt.Errorf("Failed checking shared status of attached volumes: %w", err)
	}

	// Only the volumes the snapshot recorded are restored, so only those have to be exclusive now. A
	// volume the snapshot skipped as shared is left alone either way. A volume is matched by the volume
	// snapshots to restore rather than by the device it was recorded under, whose name can change after the
	// snapshot.
	for _, v := range attachedVolumes {
		_, isShared := sharedVolumeNames[v.Pool+"/"+v.Name]
		if !isShared {
			continue
		}

		isRecorded := slices.ContainsFunc(restoreSnapshots, func(volSnapshot *db.StorageVolume) bool {
			return isSnapshotOf(volSnapshot, v)
		})

		// A volume attached through more than one device is reported once.
		isReported := slices.ContainsFunc(shared, func(sharedVol db.StorageVolume) bool {
			return sharedVol.Pool == v.Pool && sharedVol.Name == v.Name
		})

		if isRecorded && !isReported {
			shared = append(shared, v)
		}
	}

	// Log warnings for missing snapshots.
	for _, v := range missing {
		d.logger.Warn("Missing snapshot for attached volume", logger.Ctx{"pool": v.Pool, "volume": v.Name, "project": v.Project})
	}

	// Return error if any of the volumes are shared.
	if len(shared) > 0 {
		var errMsg strings.Builder
		errMsg.WriteString("Cannot restore source volumes for the following devices:\n")
		for _, v := range shared {
			errMsg.WriteString(v.Name)
			errMsg.WriteString(" (volume is shared)\n")
		}

		return nil, errors.New(errMsg.String())
	}

	// A snapshot records nothing when it was taken in root mode, and also when none of the attached volumes
	// could be captured, so the state here cannot tell the two apart. Report it the same way a partially
	// missing record is reported rather than refusing a restore the snapshot can still satisfy.
	if len(attachedVolumeUUIDs) == 0 && len(attachedVolumes) > 0 {
		d.logger.Warn("Snapshot holds no record of attached volumes, restoring the root volume alone", logger.Ctx{"snapshot": source.Name()})
	}

	return restoreSnapshots, nil
}

// insertConfigkey function attempts to insert the instance config key into the database. If the insert fails
// then the database is queried to check whether another query inserted the same key. If the key is still
// unpopulated then the insert query is retried until it succeeds or a retry limit is reached.
// If the insert succeeds or the key is found to have been populated then the value of the key is returned.
func (d *common) insertConfigkey(key string, value string) (string, error) {
	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		err := tx.CreateInstanceConfig(ctx, d.id, map[string]string{key: value})
		if err == nil {
			return nil
		}

		// Check if something else filled it in behind our back.
		existingValue, errCheckExists := tx.GetInstanceConfig(ctx, d.id, key)
		if errCheckExists != nil {
			return err
		}

		value = existingValue

		return nil
	})
	if err != nil {
		return "", err
	}

	return value, nil
}

// isRunningStatusCode returns if instance is running from status code.
func (d *common) isRunningStatusCode(statusCode api.StatusCode) bool {
	return statusCode != api.Error && statusCode != api.Stopped
}

// isStartableStatusCode returns an error if the status code means the instance cannot be started currently.
func (d *common) isStartableStatusCode(statusCode api.StatusCode) error {
	if d.isRunningStatusCode(statusCode) {
		return errors.New("The instance is already running")
	}

	// If the instance process exists but is crashed, don't allow starting until its been cleaned up, as it
	// would likely fail to start anyway or leave the old process untracked.
	if statusCode == api.Error {
		return fmt.Errorf("The instance cannot be started as in %s status", statusCode)
	}

	return nil
}

// isUserRequested returns whether the update action is user-requested.
func (d *common) isUserRequested(actionType instance.UpdateAction) bool {
	return actionType == instance.UpdateActionUser || actionType == instance.UpdateActionUserRefresh
}

// instanceOwnConfigChanged returns whether an update changes the config, devices or profile list of the instance
// itself. The volatile keys LXD sets while applying an update are ignored, so an update that only applies changed
// profiles does not count.
func instanceOwnConfigChanged(oldConfig map[string]string, newConfig map[string]string, oldDevices deviceConfig.Devices, newDevices deviceConfig.Devices, oldProfiles []api.Profile, newProfiles []api.Profile) bool {
	nonVolatile := func(config map[string]string) map[string]string {
		filtered := make(map[string]string, len(config))
		for key, value := range config {
			if !strings.HasPrefix(key, instancetype.ConfigVolatilePrefix) {
				filtered[key] = value
			}
		}

		return filtered
	}

	if !maps.Equal(nonVolatile(oldConfig), nonVolatile(newConfig)) {
		return true
	}

	deviceEqual := func(oldDevice deviceConfig.Device, newDevice deviceConfig.Device) bool {
		return maps.Equal(oldDevice, newDevice)
	}

	if !maps.EqualFunc(oldDevices, newDevices, deviceEqual) {
		return true
	}

	profileEqual := func(oldProfile api.Profile, newProfile api.Profile) bool {
		return oldProfile.Name == newProfile.Name
	}

	return !slices.EqualFunc(oldProfiles, newProfiles, profileEqual)
}

// getStartupSnapNameAndExpiry returns the name and expiry for a snapshot to be taken at startup.
func (d *common) getStartupSnapNameAndExpiry(inst instance.Instance) (string, *time.Time, error) {
	schedule := strings.ToLower(d.expandedConfig["snapshots.schedule"])
	if schedule == "" {
		return "", nil, nil
	}

	triggers := strings.Split(schedule, ", ")
	if !slices.Contains(triggers, "@startup") {
		return "", nil, nil
	}

	// Skip the startup snapshot when the project blocks snapshots, as the scheduled snapshot task does.
	err := limits.AllowSnapshotCreation(&d.project)
	if err != nil {
		return "", nil, nil
	}

	expiry, err := shared.GetExpiry(time.Now(), d.expandedConfig["snapshots.expiry"])
	if err != nil {
		return "", nil, err
	}

	name, err := instance.NextSnapshotName(d.state, inst, "snap%d")
	if err != nil {
		return "", nil, err
	}

	return name, &expiry, nil
}

// validateStartup checks any constraints that would prevent start up from succeeding under normal circumstances.
func (d *common) validateStartup(statusCode api.StatusCode) error {
	// Because the root disk is special and is mounted before the root disk device is setup we duplicate the
	// pre-start check here before the isStartableStatusCode check below so that if there is a problem loading
	// the instance status because the storage pool isn't available we don't mask the StatusServiceUnavailable
	// error with an ERROR status code from the instance check instead.
	_, rootDiskConf, err := api.GetRootDiskDevice(d.expandedDevices.CloneNative())
	if err != nil {
		return err
	}

	if !storagePools.IsAvailable(rootDiskConf["pool"]) {
		return api.StatusErrorf(http.StatusServiceUnavailable, "Storage pool %q unavailable on this server", rootDiskConf["pool"])
	}

	// Must happen before creating operation Start lock to avoid the status check returning Stopped due to the
	// existence of a Start operation lock.
	err = d.isStartableStatusCode(statusCode)
	if err != nil {
		return err
	}

	return nil
}

// Returns an api status code for any ongoing instance operations, or nil if no
// operation is ongoing.
func (d *common) operationStatusCode() *api.StatusCode {
	op := operationlock.Get(d.Project().Name, d.Name())
	if op != nil {
		if op.Action() == operationlock.ActionStart {
			stopped := api.Stopped
			return &stopped
		}

		if op.Action() == operationlock.ActionStop {
			if shared.IsTrue(d.LocalConfig()["volatile.last_state.ready"]) {
				ready := api.Ready
				return &ready
			}

			running := api.Running
			return &running
		}
	}

	return nil
}

// onStopOperationSetup creates or picks up the relevant operation. This is used in the stopns and stop hooks to
// ensure that a lock on their activities is held before the instance process is stopped. This prevents a start
// request run at the same time from overlapping with the stop process.
// Returns the operation (with the instance initiated marker set if the operation was created).
func (d *common) onStopOperationSetup(target string) (*operationlock.InstanceOperation, error) {
	var err error

	// Pick up the existing stop operation lock created in Start(), Restart(), Shutdown() or Stop() functions.
	// If there is another ongoing operation that isn't in our inheritable list, wait until that has finished
	// before proceeding to run the hook.
	op := operationlock.Get(d.Project().Name, d.Name())
	if op != nil && !op.ActionMatch(operationlock.ActionStart, operationlock.ActionRestart, operationlock.ActionStop, operationlock.ActionRestore, operationlock.ActionMigrate) {
		d.logger.Debug("Waiting for existing operation lock to finish before running hook", logger.Ctx{"action": op.Action()})
		_ = op.Wait(context.Background())
		op = nil
	}

	if op == nil {
		d.logger.Debug("Instance initiated stop", logger.Ctx{"action": target})

		action := operationlock.ActionStop
		if target == "reboot" {
			action = operationlock.ActionRestart
		}

		op, err = operationlock.Create(d.Project().Name, d.Name(), action, false, false)
		if err != nil {
			return nil, fmt.Errorf("Failed creating %q operation: %w", action, err)
		}

		op.SetInstanceInitiated(true)
	} else {
		d.logger.Debug("Instance operation lock inherited for stop", logger.Ctx{"action": op.Action()})
	}

	return op, nil
}

// warningsDelete deletes any persistent warnings for the instance.
func (d *common) warningsDelete() error {
	// Snapshot IDs come from a separate table and can match the ID of an unrelated instance.
	if d.IsSnapshot() {
		return nil
	}

	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return dbCluster.DeleteWarnings(ctx, tx.Tx(), dbCluster.EntityType(entity.TypeInstance), d.ID())
	})
	if err != nil {
		return fmt.Errorf("Failed deleting persistent warnings: %w", err)
	}

	return nil
}

// canMigrate determines if the given instance can be migrated and whether the migration
// can be live. In "auto" mode, the function checks each attached device of the instance
// to ensure they are all migratable.
func (d *common) canMigrate(inst instance.Instance) (migrate bool, live bool) {
	// Check policy for the instance.
	config := d.ExpandedConfig()
	val, ok := config["cluster.evacuate"]
	if !ok {
		val = api.ClusterEvacuateModeAuto
	}

	if val == api.ClusterEvacuateModeMigrate {
		return true, false
	}

	if val == api.ClusterEvacuateModeLiveMigrate {
		return true, true
	}

	if val == api.ClusterEvacuateModeStop {
		return false, false
	}

	// Look at attached devices.
	volatileGet := func() map[string]string { return map[string]string{} }
	volatileSet := func(_ map[string]string) error { return nil }
	for deviceName, rawConfig := range d.ExpandedDevices() {
		// Make sure to clone the devices config for new devices.
		// Some device drivers might modify the configuration and populate additional settings.
		dev, err := device.New(inst, d.state, deviceName, rawConfig.Clone(), volatileGet, volatileSet)
		if err != nil {
			logger.Warn("Instance will not be migrated due to a device error", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "device": dev.Name(), "err": err})
			return false, false
		}

		if !dev.CanMigrate() {
			logger.Warn("Instance will not be migrated because its device cannot be migrated", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "device": dev.Name()})
			return false, false
		}
	}

	// Check if set up for live migration.
	// Limit automatic live-migration to virtual machines for now.
	if inst.Type() == instancetype.VM {
		live = shared.IsTrue(config["migration.stateful"])
	}

	return true, live
}

// recordStoppedState clears readiness and records the power state to restore on startup.
func (d *common) recordStoppedState() error {
	powerState := instance.PowerStateStopped
	if d.state.InstanceStoppingForHostShutdown != nil && d.state.InstanceStoppingForHostShutdown(d.project.Name, d.name) {
		// Autostart uses the pre-shutdown state when boot.autostart is unset.
		// Save RUNNING here because the cluster may lose quorum before a later write.
		powerState = instance.PowerStateRunning
	}

	return d.VolatileSet(map[string]string{
		"volatile.last_state.power": powerState,
		"volatile.last_state.ready": "false",
	})
}

// recordLastState records last power and used time into local config and database config.
func (d *common) recordLastState() error {
	var err error

	// Record power state.
	d.localConfig["volatile.last_state.power"] = instance.PowerStateRunning
	d.expandedConfig["volatile.last_state.power"] = instance.PowerStateRunning

	// Database updates
	return d.state.DB.Cluster.Transaction(context.TODO(), func(_ context.Context, tx *db.ClusterTx) error {
		// Record power state.
		err = tx.UpdateInstancePowerState(d.id, instance.PowerStateRunning)
		if err != nil {
			err = fmt.Errorf("Error updating instance power state: %w", err)
			return err
		}

		// Update time instance last started time.
		err = tx.UpdateInstanceLastUsedDate(d.id, time.Now().UTC())
		if err != nil {
			err = fmt.Errorf("Error updating instance last used: %w", err)
			return err
		}

		return nil
	})
}

func (d *common) setCoreSched(pids []int) error {
	if !d.state.OS.CoreScheduling.Load() {
		return nil
	}

	args := []string{
		"forkcoresched",
	}

	for _, pid := range pids {
		args = append(args, strconv.Itoa(pid))
	}

	_, err := shared.RunCommand(context.Background(), d.state.OS.ExecPath, args...)
	return err
}

// getRootDiskDevice gets the name and configuration of the root disk device of an instance.
func (d *common) getRootDiskDevice() (string, map[string]string, error) {
	devices := d.ExpandedDevices()
	if d.IsSnapshot() {
		parentName, _, _ := api.GetParentAndSnapshotName(d.name)

		// Load the parent.
		storageInstance, err := instance.LoadByProjectAndName(d.state, d.project.Name, parentName)
		if err != nil {
			return "", nil, err
		}

		devices = storageInstance.ExpandedDevices()
	}

	// Retrieve the instance's storage pool.
	name, configuration, err := api.GetRootDiskDevice(devices.CloneNative())
	if err != nil {
		return "", nil, err
	}

	return name, configuration, nil
}

// resetInstanceID generates a new UUID and puts it in volatile.
func (d *common) resetInstanceID() error {
	err := d.VolatileSet(map[string]string{"volatile.cloud-init.instance-id": uuid.New().String()})
	if err != nil {
		return fmt.Errorf("Failed setting volatile.cloud-init.instance-id: %w", err)
	}

	return nil
}

// needsNewInstanceID checks the changed data in an Update call to determine if a new instance-id is necessary.
func (d *common) needsNewInstanceID(changedConfig []string, oldExpandedDevices deviceConfig.Devices) bool {
	// Look for cloud-init related config changes.
	for _, key := range []string{
		"cloud-init.vendor-data",
		"cloud-init.user-data",
		"cloud-init.network-config",
		"user.vendor-data",
		"user.user-data",
		"user.network-config",
	} {
		if slices.Contains(changedConfig, key) {
			return true
		}
	}

	// Additional SSH keys should also trigger an ID reset.
	for _, key := range changedConfig {
		if strings.HasPrefix(key, "cloud-init.ssh-keys.") {
			return true
		}
	}

	// Look for changes in network interface names.
	getNICNames := func(devs deviceConfig.Devices) []string {
		names := make([]string, 0, len(devs))
		for devName, dev := range devs {
			if dev["type"] != "nic" {
				continue
			}

			if dev["name"] != "" {
				names = append(names, dev["name"])
				continue
			}

			configKey := fmt.Sprintf("volatile.%s.name", devName)
			volatileName := d.localConfig[configKey]
			if volatileName != "" {
				names = append(names, dev["name"])
				continue
			}

			names = append(names, devName)
		}

		return names
	}

	oldNames := getNICNames(oldExpandedDevices)
	newNames := getNICNames(d.expandedDevices)

	for _, entry := range oldNames {
		if !slices.Contains(newNames, entry) {
			return true
		}
	}

	for _, entry := range newNames {
		if !slices.Contains(oldNames, entry) {
			return true
		}
	}

	return false
}

// getStoragePool returns the current storage pool handle. To avoid a DB lookup each time this
// function is called, the handle is cached internally in the struct.
func (d *common) getStoragePool() (storagePools.Pool, error) {
	if d.storagePool != nil {
		return d.storagePool, nil
	}

	var poolName string

	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		poolName, err = tx.GetInstancePool(ctx, d.Project().Name, d.Name())
		if err != nil {
			return fmt.Errorf("Failed getting instance pool: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	pool, err := storagePools.LoadByName(d.state, poolName)
	if err != nil {
		return nil, err
	}

	d.storagePool = pool

	return d.storagePool, nil
}

// getParentStoragePool retrieves the root disk device from the expanded devices.
func (d *common) getParentStoragePool() (string, error) {
	parentStoragePool := ""
	parentLocalRootDiskDeviceKey, parentLocalRootDiskDevice, _ := api.GetRootDiskDevice(d.ExpandedDevices().CloneNative())
	if parentLocalRootDiskDeviceKey != "" {
		parentStoragePool = parentLocalRootDiskDevice["pool"]
	}

	if parentStoragePool == "" {
		return "", errors.New("Instance's root device is missing the pool property")
	}

	return parentStoragePool, nil
}

// deviceLoad instantiates and validates a new device and returns it along with enriched config.
func (d *common) deviceLoad(inst instance.Instance, deviceName string, rawConfig deviceConfig.Device) (device.Device, error) {
	var configCopy deviceConfig.Device
	var err error

	// Create copy of config and load some fields from volatile if device is nic or infiniband.
	if slices.Contains([]string{"nic", "infiniband"}, rawConfig["type"]) {
		configCopy, err = inst.FillNetworkDevice(deviceName, rawConfig)
		if err != nil {
			return nil, err
		}
	} else {
		// Otherwise copy the config so it cannot be modified by device.
		configCopy = rawConfig.Clone()
	}

	dev, err := device.New(inst, d.state, deviceName, configCopy, d.deviceVolatileGetFunc(deviceName), d.deviceVolatileSetFunc(deviceName))

	// If validation fails with unsupported device type then don't return the device for use.
	if err != nil && errors.Is(err, device.ErrUnsupportedDevType) {
		return nil, err
	}

	// Return device even if error occurs as caller may still attempt to use device for stop and remove.
	return dev, err
}

// deviceAdd loads a new device and calls its Add() function.
func (d *common) deviceAdd(dev device.Device, instanceRunning bool) error {
	l := d.logger.AddContext(logger.Ctx{"device": dev.Name(), "type": dev.Config()["type"]})
	l.Debug("Adding device")

	if instanceRunning && !dev.CanHotPlug() {
		return errors.New("Device cannot be added when instance is running")
	}

	return dev.Add()
}

// deviceRemove loads a new device and calls its Remove() function.
func (d *common) deviceRemove(dev device.Device, instanceRunning bool) error {
	l := d.logger.AddContext(logger.Ctx{"device": dev.Name(), "type": dev.Config()["type"]})
	l.Debug("Removing device")

	if instanceRunning && !dev.CanHotPlug() {
		return errors.New("Device cannot be removed when instance is running")
	}

	return dev.Remove()
}

// devicesAdd adds devices to instance.
func (d *common) devicesAdd(inst instance.Instance, instanceRunning bool) (revert.Hook, error) {
	revert := revert.New()
	defer revert.Fail()

	for _, entry := range d.expandedDevices.Sorted() {
		dev, err := d.deviceLoad(inst, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			// If device conflicts with another device then do not call the deviceAdd function below
			// as this could cause the original device to be disrupted (such as allowing conflicting
			// static NIC DHCP leases to be created). Instead just log an error.
			// This will allow instances to be created with conflicting devices (such as when copying
			// or restoring a backup) and allows the user to manually fix the conflicts in order to
			// allow the instance to start.
			if api.StatusErrorCheck(err, http.StatusConflict) {
				d.logger.Error("Failed add validation for device, skipping add action", logger.Ctx{"device": entry.Name, "err": err})

				continue
			}

			return nil, fmt.Errorf("Failed add validation for device %q: %w", entry.Name, err)
		}

		err = d.deviceAdd(dev, instanceRunning)
		if err != nil {
			return nil, fmt.Errorf("Failed adding device %q: %w", dev.Name(), err)
		}

		revert.Add(func() { _ = d.deviceRemove(dev, instanceRunning) })
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, nil
}

// devicesRegister calls the Register() function on all of the instance's devices.
func (d *common) devicesRegister(inst instance.Instance) {
	for _, entry := range d.ExpandedDevices().Sorted() {
		dev, err := d.deviceLoad(inst, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			d.logger.Error("Failed register validation for device", logger.Ctx{"err": err, "device": entry.Name})
			continue
		}

		// Check whether device wants to register for any events.
		err = dev.Register()
		if err != nil {
			d.logger.Error("Failed registering device", logger.Ctx{"err": err, "device": entry.Name})
			continue
		}
	}
}

// devicesUpdate applies device changes to an instance.
// The root disk update is returned for the caller to run right before recording the changes, as a resize
// cannot be reverted.
func (d *common) devicesUpdate(inst instance.Instance, removeDevices deviceConfig.Devices, addDevices deviceConfig.Devices, updateDevices deviceConfig.Devices, oldExpandedDevices deviceConfig.Devices, instanceRunning bool, userRequested bool) (devlxdEvents []map[string]any, rootDiskUpdate func() error, err error) {
	revert := revert.New()
	defer revert.Fail()

	dm, ok := inst.(deviceManager)
	if !ok {
		return nil, nil, errors.New("Instance is not compatible with deviceManager interface")
	}

	var rootDisk device.Device

	// Remove devices in reverse order to how they were added.
	for _, entry := range removeDevices.Reversed() {
		l := d.logger.AddContext(logger.Ctx{"device": entry.Name, "userRequested": userRequested})
		dev, err := d.deviceLoad(inst, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			// Just log an error, but still allow the device to be removed if usable device returned.
			l.Error("Failed remove validation for device", logger.Ctx{"err": err})
		}

		// If a device was returned from deviceLoad even if validation fails, then try to stop and remove.
		if dev != nil {
			// A peered p2p device is replaced (removed and re-added) when its peer option
			// changes. Allow the removal half of that replacement even though the peer still
			// references the old device config; the add half re-establishes the relationship.
			// Changing the peer option is only allowed while both instances are stopped, so
			// restrict the exception to that specific transition. Any other replacement of a
			// peered NIC (for example changing hwaddr or converting it to another NIC type)
			// must still pass the pre-remove check so that it cannot remove the bridge and the
			// peer's port while the pair is in use.
			newDev, readding := addDevices[entry.Name]
			oldPeer := entry.Config["peer"]
			newPeer := newDev["peer"]
			peerChanged := readding && entry.Config["type"] == "nic" && newDev["type"] == "nic" && oldPeer != newPeer
			peerToPeer := newPeer != "" || newDev["nictype"] == "p2p"
			skipPreRemoveCheck := !instanceRunning && peerChanged && peerToPeer && (oldPeer != "" || newPeer != "")

			if !skipPreRemoveCheck {
				err = dev.PreRemoveCheck()
				if err != nil {
					return nil, nil, fmt.Errorf("Failed pre-remove check for device %q: %w", dev.Name(), err)
				}
			}

			if instanceRunning {
				err = dm.deviceStop(dev, instanceRunning, "")
				if err != nil {
					return nil, nil, fmt.Errorf("Failed stopping device %q: %w", dev.Name(), err)
				}

				devlxdEvents = append(devlxdEvents, map[string]any{
					"action": agentAPI.DeviceRemoved,
					"name":   entry.Name,
					"config": entry.Config,
				})
			}

			err = d.deviceRemove(dev, instanceRunning)
			if err != nil && err != device.ErrUnsupportedDevType {
				return nil, nil, fmt.Errorf("Failed removing device %q: %w", dev.Name(), err)
			}
		}

		// Check whether we are about to add the same device back with updated config and
		// if not, or if the device type has changed, then remove all volatile keys for
		// this device (as its an actual removal or a device type change).
		err = d.deviceVolatileReset(entry.Name, entry.Config, addDevices[entry.Name])
		if err != nil {
			return nil, nil, fmt.Errorf("Failed resetting volatile data for device %q: %w", entry.Name, err)
		}
	}

	// Add devices in sorted order, this ensures that device mounts are added in path order.
	for _, entry := range addDevices.Sorted() {
		l := d.logger.AddContext(logger.Ctx{"device": entry.Name, "userRequested": userRequested})
		dev, err := d.deviceLoad(inst, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			// The root disk size is accounted for in the project limits, so its config must never be
			// recorded without being applied.
			if userRequested || filters.IsRootDisk(entry.Config) {
				return nil, nil, fmt.Errorf("Failed add validation for device %q: %w", entry.Name, err)
			}

			// If update is non-user requested (i.e from a snapshot restore), there's nothing we can
			// do to fix the config and we don't want to prevent the snapshot restore so log and allow.
			l.Error("Failed add validation for device, skipping as non-user requested", logger.Ctx{"err": err})

			continue
		}

		err = d.deviceAdd(dev, instanceRunning)
		if err != nil {
			if userRequested || filters.IsRootDisk(entry.Config) {
				return nil, nil, fmt.Errorf("Failed adding device %q: %w", dev.Name(), err)
			}

			// If update is non-user requested (i.e from a snapshot restore), there's nothing we can
			// do to fix the config and we don't want to prevent the snapshot restore so log and allow.
			l.Error("Failed adding device, skipping as non-user requested", logger.Ctx{"err": err})
		}

		revert.Add(func() { _ = d.deviceRemove(dev, instanceRunning) })

		if instanceRunning {
			err = dev.PreStartCheck()
			if err != nil {
				return nil, nil, fmt.Errorf("Failed pre-start check for device %q: %w", dev.Name(), err)
			}

			runConf, err := dm.deviceStart(dev, instanceRunning)
			if err != nil && err != device.ErrUnsupportedDevType {
				return nil, nil, fmt.Errorf("Failed starting device %q: %w", dev.Name(), err)
			}

			revert.Add(func() { _ = dm.deviceStop(dev, instanceRunning, "") })

			event := map[string]any{
				"action": agentAPI.DeviceAdded,
				"name":   entry.Name,
				"config": entry.Config,
			}

			if runConf != nil && len(runConf.Mounts) > 0 {
				for _, opt := range runConf.Mounts[0].Opts {
					key, value, _ := strings.Cut(opt, "=")
					if key != "mountTag" {
						continue
					}

					if value == "" {
						return nil, nil, errors.New(`Empty "mountTag" on device's mount options`)
					}

					agentMount := instancetype.VMAgentMount{
						Source: value,
					}

					if shared.IsTrue(dev.Config()["readonly"]) {
						// Tell the agent to mount with "ro" option for consistency.
						agentMount.Options = []string{"ro"}
					}

					event["mount"] = agentMount
				}
			}

			devlxdEvents = append(devlxdEvents, event)
		}
	}

	for _, entry := range updateDevices.Sorted() {
		l := d.logger.AddContext(logger.Ctx{"device": entry.Name, "userRequested": userRequested})
		dev, err := d.deviceLoad(inst, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			if userRequested || filters.IsRootDisk(entry.Config) {
				return nil, nil, fmt.Errorf("Failed update validation for device %q: %w", entry.Name, err)
			}

			// If update is non-user requested (i.e from a snapshot restore), there's nothing we can
			// do to fix the config and we don't want to prevent the snapshot restore so log and allow.
			// By not calling dev.Update on validation error we avoid potentially disrupting another
			// existing device if this device conflicts with it (such as allowing conflicting static
			// NIC DHCP leases to be created).
			l.Error("Failed update validation for device, removing device", logger.Ctx{"err": err})

			// If a device was returned from deviceLoad when validation fails, then try to stop and
			// remove it. This is to prevent devices being left in a state that is different to the
			// invalid non-user requested config that has been applied to DB. The safest thing to do
			// is to cleanup the device and wait for the config to be corrected.
			if dev != nil {
				if instanceRunning {
					err = dm.deviceStop(dev, instanceRunning, "")
					if err != nil {
						l.Error("Failed stopping device after update validation failed", logger.Ctx{"err": err})
					}

					devlxdEvents = append(devlxdEvents, map[string]any{
						"action": agentAPI.DeviceUpdated,
						"name":   entry.Name,
						"config": entry.Config,
					})
				}

				err = d.deviceRemove(dev, instanceRunning)
				if err != nil && err != device.ErrUnsupportedDevType {
					l.Error("Failed removing device after update validation failed", logger.Ctx{"err": err})
				}
			}

			continue
		}

		// The root disk is updated last, by the caller, as a resize cannot be reverted.
		if filters.IsRootDisk(entry.Config) {
			rootDisk = dev
			continue
		}

		err = dev.Update(oldExpandedDevices, instanceRunning)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed updating device %q: %w", dev.Name(), err)
		}
	}

	// Keep the revert steps in case the root disk update fails.
	cleanup := revert.Clone().Fail
	revert.Success()

	rootDiskUpdate = func() error {
		if rootDisk == nil {
			return nil
		}

		err := rootDisk.Update(oldExpandedDevices, instanceRunning)
		if err != nil {
			cleanup()
			return fmt.Errorf("Failed updating device %q: %w", rootDisk.Name(), err)
		}

		return nil
	}

	return devlxdEvents, rootDiskUpdate, nil
}

// devicesRemove runs device removal function for each device.
func (d *common) devicesRemove(inst instance.Instance) {
	for _, entry := range d.expandedDevices.Reversed() {
		dev, err := d.deviceLoad(inst, entry.Name, entry.Config)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			// Just log an error, but still allow the device to be removed if usable device returned.
			d.logger.Error("Failed remove validation for device", logger.Ctx{"device": entry.Name, "err": err})
		}

		// If a usable device was returned from deviceLoad try to remove anyway, even if validation fails.
		// This allows for the scenario where a new version of LXD has additional validation restrictions
		// than older versions and we still need to allow previously valid devices to be stopped even if
		// they are no longer considered valid.
		if dev != nil {
			err = d.deviceRemove(dev, false)
			if err != nil {
				d.logger.Error("Failed removing device", logger.Ctx{"device": dev.Name(), "err": err})
			}
		}
	}
}

// updateBackupFileLock acquires the update backup file lock that protects concurrent access to actions that will call UpdateBackupFile() as part of their operation.
func (d *common) updateBackupFileLock(ctx context.Context) (locking.UnlockFunc, error) {
	parentName, _, _ := api.GetParentAndSnapshotName(d.Name())
	return locking.Lock(ctx, fmt.Sprintf("instance_updatebackupfile_%s_%s", d.Project().Name, parentName))
}

// deleteSnapshots calls the deleteFunc on each of the instance's snapshots in reverse order.
func (d *common) deleteSnapshots(deleteFunc func(snapInst instance.Instance) error) error {
	snapInsts, err := d.Snapshots()
	if err != nil {
		return err
	}

	snapInstsCount := len(snapInsts)

	for k := range snapInsts {
		// Delete the snapshots in reverse order.
		k = snapInstsCount - 1 - k
		err = deleteFunc(snapInsts[k])
		if err != nil {
			return fmt.Errorf("Failed deleting snapshot %q: %w", snapInsts[k].Name(), err)
		}
	}

	return nil
}

// checkRootVolumeNotInUse fails if the instance's root volume is in use on
// another instance.
func (d *common) checkRootVolumeNotInUse() error {
	// Make sure that the instance's root volume is not attached to another instance
	storagePool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	rootVolumeType, err := storagePools.InstanceTypeToVolumeType(d.Type())
	if err != nil {
		return err
	}

	rootVolumeDBType, err := storagePools.VolumeTypeToDBType(rootVolumeType)
	if err != nil {
		return err
	}

	var rootVolume *db.StorageVolume
	err = d.state.DB.Cluster.Transaction(d.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		rootVolume, err = tx.GetStoragePoolVolume(ctx, storagePool.ID(), d.Project().Name, rootVolumeDBType, d.Name(), true)
		return err
	})
	if err != nil {
		return err
	}

	err = storagePools.VolumeUsedByProfileDevices(d.state, storagePool.Name(), d.Project().Name, &rootVolume.StorageVolume, func(_ int64, _ api.Profile, _ api.Project, _ []string) error {
		return fmt.Errorf(`"%s/%s" is attached to a profile`, rootVolume.Type, rootVolume.Name)
	})
	if err != nil {
		return err
	}

	err = storagePools.VolumeUsedByInstanceDevices(d.state, storagePool.Name(), d.Project().Name, &rootVolume.StorageVolume, false, func(inst db.InstanceArgs, _ api.Project, _ []string) error {
		if inst.Name == d.Name() && inst.Project == d.Project().Name {
			return nil
		}

		return fmt.Errorf(`"%s/%s" is attached to another instance`, rootVolume.Type, rootVolume.Name)
	})
	if err != nil {
		return err
	}

	return nil
}

// removeUnixDevices reads the devices path and remove all unix devices.
func (d *common) removeUnixDevices() error {
	// Load the directory listing
	dents, err := os.ReadDir(d.DevicesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	// Go through all the unix devices
	for _, f := range dents {
		// Skip non-Unix devices
		if !strings.HasPrefix(f.Name(), "forkmknod.unix.") && !strings.HasPrefix(f.Name(), "unix.") && !strings.HasPrefix(f.Name(), device.IBDevPrefix) {
			continue
		}

		// Remove the entry
		devicePath := filepath.Join(d.DevicesPath(), f.Name())
		err := os.Remove(devicePath)
		if err != nil {
			d.logger.Error("Failed removing unix device", logger.Ctx{"err": err, "path": devicePath})
		}
	}

	return nil
}

func (d *common) removeDiskDevices() error {
	// Load the directory listing
	dents, err := os.ReadDir(d.DevicesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	// Go through all the unix devices
	for _, f := range dents {
		// Skip non-disk devices
		if !strings.HasPrefix(f.Name(), "disk.") {
			continue
		}

		// Always try to unmount the host side
		_ = unix.Unmount(filepath.Join(d.DevicesPath(), f.Name()), unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)

		// Remove the entry
		diskPath := filepath.Join(d.DevicesPath(), f.Name())
		err := os.Remove(diskPath)
		if err != nil {
			d.logger.Error("Failed removing disk device path", logger.Ctx{"err": err, "path": diskPath})
		}
	}

	return nil
}

// validateConfig validates the configuration.
func (d *common) validateConfig(allUpdatedDeviceKeys []string, addDevices deviceConfig.Devices, removeDevices deviceConfig.Devices, oldExpandedDevices deviceConfig.Devices, changedConfigKeys []string, oldExpandedConfig map[string]string, actionType instance.UpdateAction) error {
	if shared.StringPrefixInSlice(deviceConfig.ConfigInitialPrefix, allUpdatedDeviceKeys) {
		for devName, newDev := range addDevices {
			for k, newVal := range newDev {
				if !strings.HasPrefix(k, deviceConfig.ConfigInitialPrefix) {
					continue
				}

				oldDev, ok := removeDevices[devName]
				if !ok {
					return fmt.Errorf("New device %q with initial configuration %q cannot be added once the instance is created", devName, k)
				}

				if actionType == instance.UpdateActionUserRefresh && k == deviceConfig.ConfigInitialPrefix+"zfs.promote" {
					// Allow zfs.promote to be added only during refresh as this is needed for volume promotion.
					continue
				}

				oldVal, ok := oldDev[k]
				if !ok {
					return fmt.Errorf("Device %q initial configuration %q cannot be added once the instance is created", devName, k)
				}

				// If newVal is an empty string it means the initial configuration has been removed.
				if newVal != "" && newVal != oldVal {
					return fmt.Errorf("Device %q initial configuration %q cannot be modified once the instance is created", devName, k)
				}
			}
		}
	}

	userRequested := d.isUserRequested(actionType)

	if userRequested {
		// Look for deleted protected keys.
		protectedKeys := map[string]struct{}{
			"volatile.idmap.base":       {},
			"volatile.idmap.current":    {},
			"volatile.idmap.next":       {},
			"volatile.last_state.idmap": {},
			"volatile.uuid":             {},
		}

		for _, k := range changedConfigKeys {
			_, protected := protectedKeys[k]
			if !protected {
				continue
			}

			if d.expandedConfig[k] == "" {
				return fmt.Errorf("The protected %q config key cannot be deleted", k)
			}
		}

		// Do some validation of the config diff (allows mixed instance types for profiles).
		err := instance.ValidConfig(d.state.OS, d.expandedConfig, true, instancetype.Any)
		if err != nil {
			return fmt.Errorf("Invalid expanded config: %w", err)
		}

		// Do full expanded validation of the devices diff.
		err = instance.ValidDevices(d.state, d.project, d.Type(), d.Name(), d.localDevices, d.expandedDevices)
		if err != nil {
			return fmt.Errorf("Invalid expanded devices: %w", err)
		}

		// Validate root device
		_, oldRootDev, oldErr := api.GetRootDiskDevice(oldExpandedDevices.CloneNative())
		_, newRootDev, newErr := api.GetRootDiskDevice(d.expandedDevices.CloneNative())
		if oldErr == nil && newErr == nil && oldRootDev["pool"] != newRootDev["pool"] {
			return fmt.Errorf("Cannot update root disk device pool name to %q", newRootDev["pool"])
		}

		// Ensure the instance has a root disk.
		if newErr != nil {
			return fmt.Errorf("Invalid root disk device: %w", newErr)
		}

		// If security.protection.start is being removed, we need to make sure that
		// our root disk device is not attached to another instance.
		if shared.IsTrue(oldExpandedConfig["security.protection.start"]) && shared.IsFalseOrEmpty(d.expandedConfig["security.protection.start"]) {
			var dbVolType dbCluster.StoragePoolVolumeType
			switch d.dbType {
			case instancetype.Container:
				dbVolType = dbCluster.StoragePoolVolumeTypeContainer
			case instancetype.VM:
				dbVolType = dbCluster.StoragePoolVolumeTypeVM
			default:
				return fmt.Errorf(`Unknown instance type %q for checking "security.protection.start" removal`, d.dbType)
			}

			// Proceed to allow removing security.protection.start.
			err := allowRemoveSecurityProtectionStart(d.state, newRootDev["pool"], dbVolType, d.name, &d.project)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// migrationCreatesCustomVolumeSnapshots reports whether receiving the custom volumes listed in the source's index
// header creates a snapshot on this target. A volume that does not exist here creates every snapshot listed for it,
// an existing one only the listed snapshots it is missing.
func (d *common) migrationCreatesCustomVolumeSnapshots(srcInfo *migration.Info) (bool, error) {
	if srcInfo == nil || srcInfo.Config == nil {
		return false, nil
	}

	storageProject := project.StorageVolumeProjectFromRecord(&d.project, dbCluster.StoragePoolVolumeTypeCustom)

	for _, vol := range srcInfo.Config.Volumes {
		if vol == nil || vol.Type != dbCluster.StoragePoolVolumeTypeNameCustom || len(vol.Snapshots) == 0 {
			continue
		}

		sourceSnapshots := make([]*migration.Snapshot, 0, len(vol.Snapshots))
		for i, snap := range vol.Snapshots {
			if snap == nil {
				return false, fmt.Errorf("Invalid snapshot at index %d of custom volume %q in the index header", i, vol.Name)
			}

			sourceSnapshots = append(sourceSnapshots, migration.VolumeSnapshotToProtobuf(snap))
		}

		volPool, err := storagePools.LoadByName(d.state, vol.Pool)
		if err != nil {
			return false, fmt.Errorf("Failed loading storage pool %q for custom volume %q: %w", vol.Pool, vol.Name, err)
		}

		_, err = storagePools.VolumeDBGet(volPool, storageProject, vol.Name, storageDrivers.VolumeTypeCustom)
		if response.IsNotFoundError(err) {
			return true, nil
		}

		if err != nil {
			return false, fmt.Errorf("Failed checking for custom volume %q in pool %q: %w", vol.Name, vol.Pool, err)
		}

		syncSnapshots, _, _, err := storagePools.CustomVolumeSnapshotsCompare(volPool, storageProject, vol.Name, sourceSnapshots)
		if err != nil {
			return false, fmt.Errorf("Failed comparing snapshots of custom volume %q in pool %q: %w", vol.Name, vol.Pool, err)
		}

		if len(syncSnapshots) > 0 {
			return true, nil
		}
	}

	return false, nil
}

// migrateReceiveCustomVolumes receives the custom volumes attached to the instance from the migration source.
// The index header frame is always sent by a source at index header version 3 or higher, even when the instance has
// no attached custom volumes, so this never blocks waiting for a frame that is not coming. Snapshots follow the
// same setting as the instance's own snapshots.
func (d *common) migrateReceiveCustomVolumes(ctx context.Context, inst instance.Instance, conn io.ReadWriteCloser, indexHeaderVersion uint32, snapshots bool, attachedVolumes map[string]struct{}, reverter *revert.Reverter, progressReporter ioprogress.ProgressReporter) error {
	buf, err := migration.ReadFrame(conn)
	if err != nil {
		return fmt.Errorf("Failed reading custom volume index header: %w", err)
	}

	info := migration.Info{}

	err = json.Unmarshal(buf, &info)
	if err != nil {
		return fmt.Errorf("Failed decoding custom volume index header: %w", err)
	}

	if info.Config == nil {
		return errors.New("Missing custom volume index header")
	}

	if len(info.Config.Volumes) == 0 {
		return nil
	}

	storageProject := project.StorageVolumeProjectFromRecord(&d.project, dbCluster.StoragePoolVolumeTypeCustom)

	// The index frame was already checked against the target's devices, but the source chooses this list
	// separately, so the whole of it is validated before anything is received. One pass also keeps the
	// users of the announced volumes to a single scan of the instance list. Each entry lines up with the
	// volume of the same index, so the transfer loop reuses what was resolved here.
	type announcedVolume struct {
		pool   storagePools.Pool
		exists bool
	}

	announced := make([]announcedVolume, 0, len(info.Config.Volumes))
	existingVols := make([]*db.StorageVolume, 0, len(info.Config.Volumes))

	for i, vol := range info.Config.Volumes {
		if vol == nil {
			return fmt.Errorf("Invalid custom volume index header entry at index %d", i)
		}

		if vol.Type != dbCluster.StoragePoolVolumeTypeNameCustom || vol.Name == "" || vol.Pool == "" || shared.IsSnapshot(vol.Name) {
			return fmt.Errorf("Invalid custom volume %q at index header entry %d", vol.Name, i)
		}

		// The source picks what to send, so without this a source could create a volume the instance
		// never used or overwrite an unrelated one that already exists on the target.
		_, attached := attachedVolumes[vol.Pool+"/"+vol.Name]
		if !attached {
			return fmt.Errorf("Custom volume %q in pool %q is not attached to instance %q", vol.Name, vol.Pool, inst.Name())
		}

		volPool, err := storagePools.LoadByName(d.state, vol.Pool)
		if err != nil {
			return fmt.Errorf("Failed loading storage pool %q for custom volume %q: %w", vol.Pool, vol.Name, err)
		}

		dbVol, err := storagePools.VolumeDBGet(volPool, storageProject, vol.Name, storageDrivers.VolumeTypeCustom)
		if err != nil && !response.IsNotFoundError(err) {
			return fmt.Errorf("Failed checking for custom volume %q in pool %q: %w", vol.Name, vol.Pool, err)
		}

		if dbVol != nil {
			// A refresh writes into the volume that is already here, which only works when both sides
			// agree on what kind of volume it is.
			if dbVol.ContentType != vol.ContentType {
				return fmt.Errorf("Custom volume %q in pool %q has content type %q on the target but %q on the source", vol.Name, vol.Pool, dbVol.ContentType, vol.ContentType)
			}

			existingVols = append(existingVols, dbVol)
		}

		announced = append(announced, announcedVolume{pool: volPool, exists: dbVol != nil})
	}

	// A volume another instance here attaches must never be overwritten by a migration.
	others, err := d.otherVolumeUsers(inst, existingVols)
	if err != nil {
		return err
	}

	for _, vol := range info.Config.Volumes {
		if len(others[vol.Pool+"/"+vol.Name]) > 0 {
			return fmt.Errorf("Custom volume %q in pool %q is attached to another instance on the target", vol.Name, vol.Pool)
		}
	}

	for i, vol := range info.Config.Volumes {
		volPool := announced[i].pool
		exists := announced[i].exists

		offer := &migration.MigrationHeader{}

		err = migration.ProtoRecvFrame(conn, offer)
		if err != nil {
			return fmt.Errorf("Failed reading migration offer for custom volume %q: %w", vol.Name, err)
		}

		contentType := storageDrivers.ContentType(vol.ContentType)

		// The source never sets Refresh in the offer header, but MatchTypes needs it to pick the right types.
		offer.Refresh = &exists

		respTypes, err := migration.MatchTypes(offer, storagePools.FallbackMigrationType(contentType), volPool.MigrationTypes(contentType, exists, snapshots))
		if err != nil {
			return fmt.Errorf("Failed negotiating migration options for custom volume %q: %w", vol.Name, err)
		}

		respHeader := migration.TypesToHeader(respTypes...)
		respHeader.Refresh = &exists
		respHeader.IndexHeaderVersion = &indexHeaderVersion

		// A standby's custom volumes are already mirrored by Ceph, so only their records are transferred.
		metadataOnly := volPool.ProjectVolumesAreReadonly(inst.Project())
		respHeader.MetadataOnly = &metadataOnly
		respHeader.Snapshots = offer.Snapshots
		respHeader.SnapshotNames = offer.SnapshotNames

		// On a refresh only the snapshots the target is missing are requested, and the target snapshots the
		// source no longer has are deleted, matching the root volume.
		var deleteTargetSnapshotNames []string
		if exists && snapshots {
			respHeader.Snapshots, respHeader.SnapshotNames, deleteTargetSnapshotNames, err = storagePools.CustomVolumeSnapshotsCompare(volPool, storageProject, vol.Name, offer.GetSnapshots())
			if err != nil {
				return fmt.Errorf("Failed comparing snapshots of custom volume %q in pool %q: %w", vol.Name, vol.Pool, err)
			}
		}

		// The instance's BeforeCreateSnapshots hook checked the snapshots the index header listed, but the source
		// writes both the index header and this offer, so the offer is checked as well, before anything is deleted.
		// The snapshot records are created from the names, which a legacy offer sends without the snapshots.
		if snapshots && len(respHeader.SnapshotNames) > 0 {
			err = limits.AllowSnapshotCreation(&d.project)
			if err != nil {
				return err
			}
		}

		for _, deleteTargetSnapshotName := range deleteTargetSnapshotNames {
			err = volPool.DeleteCustomVolumeSnapshot(ctx, storageProject, deleteTargetSnapshotName, progressReporter)
			if err != nil {
				return fmt.Errorf("Failed deleting snapshot %q of custom volume %q in pool %q: %w", deleteTargetSnapshotName, vol.Name, vol.Pool, err)
			}
		}

		err = migration.ProtoSendFrame(conn, respHeader)
		if err != nil {
			return fmt.Errorf("Failed sending migration response for custom volume %q: %w", vol.Name, err)
		}

		volTargetArgs := migration.VolumeTargetArgs{
			IndexHeaderVersion: indexHeaderVersion,
			Name:               vol.Name,
			Description:        vol.Description,
			Config:             vol.Config,
			MigrationType:      respTypes[0],
			TrackProgress:      true,
			Refresh:            exists,
			ContentType:        vol.ContentType,
			VolumeOnly:         !snapshots,
			MetadataOnly:       metadataOnly,
		}

		// A zero length Snapshots slice indicates volume only migration in VolumeTargetArgs, so it is only
		// populated when snapshots were requested.
		if snapshots {
			volTargetArgs.Snapshots = respHeader.SnapshotNames
		}

		err = volPool.CreateCustomVolumeFromMigration(ctx, storageProject, conn, volTargetArgs, progressReporter)
		if err != nil {
			return fmt.Errorf("Failed receiving custom volume %q into pool %q: %w", vol.Name, vol.Pool, err)
		}

		// Only volumes created by this transfer are removed on failure, refreshed volumes keep their partial
		// state like the root volume does.
		// A standby's custom volumes are mirrors that Ceph owns, so a receive that fails part way
		// must leave them alone rather than delete the data it was describing.
		if !exists && !metadataOnly {
			reverter.Add(func() {
				// The errgroup context is already cancelled when reverts run.
				_ = volPool.DeleteCustomVolume(context.Background(), storageProject, vol.Name, nil)
			})
		}
	}

	return nil
}

// migrationCustomVolumes returns the backup config of the custom volumes that travel with the instance. Snapshots are
// included when requested, matching the instance's own snapshots.
func (d *common) migrationCustomVolumes(inst instance.Instance, pool storagePools.Pool, diskVolumesMode string, snapshots bool, progressReporter ioprogress.ProgressReporter) (*backupConfig.Config, error) {
	// The section is opt in. The frame still goes out for any other mode so that both sides stay in step
	// at index header version 3, but it lists nothing.
	if diskVolumesMode != api.DiskVolumesModeAllExclusive {
		return &backupConfig.Config{Version: api.BackupMetadataVersion2}, nil
	}

	// A project that inherits its volumes owns none of them, and the snapshot and restore APIs already
	// refuse to act on them from the instance. Migration follows the same rule, so those volumes stay
	// where they are and must exist on the target beforehand.
	instProject := inst.Project()
	if project.StorageVolumeProjectFromRecord(&instProject, dbCluster.StoragePoolVolumeTypeCustom) != instProject.Name {
		return &backupConfig.Config{Version: api.BackupMetadataVersion2}, nil
	}

	instConfig, err := pool.GenerateInstanceCustomVolumeBackupConfig(inst, nil, snapshots, progressReporter)
	if err != nil {
		return nil, fmt.Errorf("Failed generating custom volume index header: %w", err)
	}

	vols := make([]*db.StorageVolume, 0, len(instConfig.Volumes))
	for i, vol := range instConfig.Volumes {
		if vol == nil {
			return nil, fmt.Errorf("Custom volume index header contains nil volume at index %d", i)
		}

		vols = append(vols, &db.StorageVolume{StorageVolume: vol.StorageVolume})
	}

	// Only volumes used by this instance alone travel with it, counted over effective devices the way the
	// all-exclusive snapshot counts them: another instance makes a volume shared, a profile reference on its
	// own does not. Shared volumes need group placement, which is out of scope. A profile device that is
	// missing on the target is caught there, when the index header is checked against the effective config.
	others, err := d.otherVolumeUsers(inst, vols)
	if err != nil {
		return nil, err
	}

	volsConfig := &backupConfig.Config{Version: api.BackupMetadataVersion2}

	for _, vol := range instConfig.Volumes {
		if len(others[vol.Pool+"/"+vol.Name]) > 0 {
			continue
		}

		volsConfig.Volumes = append(volsConfig.Volumes, vol)
	}

	// The target only reads Volumes and always uses its own pool of the same name, so the pool config the
	// generator produces for backup.yaml is left out of the frames.
	return volsConfig, nil
}

// migrateSendCustomVolumes sends the instance's exclusively attached custom volumes to the migration target.
// The index header frame is sent even when there is no volume to send, so the target never blocks on it.
func (d *common) migrateSendCustomVolumes(conn io.ReadWriteCloser, indexHeaderVersion uint32, snapshots bool, volsConfig *backupConfig.Config, progressReporter ioprogress.ProgressReporter) error {
	headerJSON, err := json.Marshal(migration.Info{Config: volsConfig})
	if err != nil {
		return fmt.Errorf("Failed encoding custom volume index header: %w", err)
	}

	err = shared.WriteAll(conn, headerJSON)
	if err != nil {
		return fmt.Errorf("Failed sending custom volume index header: %w", err)
	}

	err = conn.Close() // End the frame.
	if err != nil {
		return fmt.Errorf("Failed closing custom volume index header frame: %w", err)
	}

	storageProject := project.StorageVolumeProjectFromRecord(&d.project, dbCluster.StoragePoolVolumeTypeCustom)

	for _, vol := range volsConfig.Volumes {
		volPool, err := storagePools.LoadByName(d.state, vol.Pool)
		if err != nil {
			return fmt.Errorf("Failed loading storage pool %q for custom volume %q: %w", vol.Pool, vol.Name, err)
		}

		contentType := storageDrivers.ContentType(vol.ContentType)

		types := volPool.MigrationTypes(contentType, false, snapshots)
		if len(types) == 0 {
			return fmt.Errorf("No source migration types available for custom volume %q", vol.Name)
		}

		offer := migration.TypesToHeader(types...)
		offer.IndexHeaderVersion = &indexHeaderVersion
		offer.SnapshotNames = make([]string, 0, len(vol.Snapshots))
		offer.Snapshots = make([]*migration.Snapshot, 0, len(vol.Snapshots))
		for _, snap := range vol.Snapshots {
			offer.SnapshotNames = append(offer.SnapshotNames, snap.Name)
			offer.Snapshots = append(offer.Snapshots, migration.VolumeSnapshotToProtobuf(snap))
		}

		err = migration.ProtoSendFrame(conn, offer)
		if err != nil {
			return fmt.Errorf("Failed sending migration offer for custom volume %q: %w", vol.Name, err)
		}

		resp := &migration.MigrationHeader{}

		err = migration.ProtoRecvFrame(conn, resp)
		if err != nil {
			return fmt.Errorf("Failed reading migration response for custom volume %q: %w", vol.Name, err)
		}

		matched, err := migration.MatchTypes(resp, storagePools.FallbackMigrationType(contentType), types)
		if err != nil {
			return fmt.Errorf("Failed negotiating migration options for custom volume %q: %w", vol.Name, err)
		}

		// A metadata-only response means the target expects the data to be mirrored already. Refuse if
		// this volume's pool does not mirror the project, because then the data was never transferred.
		if resp.GetMetadataOnly() && !volPool.Driver().ReplicatesProject(d.Project().Name) {
			return fmt.Errorf("The target holds a mirror of custom volume %q but storage pool %q does not carry %s", vol.Name, vol.Pool, storageDrivers.CephReplicatorPoolKey(d.Project().Name))
		}

		// On a refresh the target replies with only the snapshots it is missing, so the per volume index
		// frame and the transfer are trimmed to that set.
		snapshotNames := offer.SnapshotNames
		volSnapshots := vol.Snapshots
		if resp.GetRefresh() {
			err = migration.ValidateRequestedSnapshots(offer.SnapshotNames, resp.GetSnapshotNames())
			if err != nil {
				return fmt.Errorf("Failed validating snapshots requested by target for custom volume %q: %w", vol.Name, err)
			}

			snapshotNames = resp.GetSnapshotNames()
			volSnapshots = make([]*api.StorageVolumeSnapshot, 0, len(snapshotNames))
			for _, snap := range vol.Snapshots {
				if slices.Contains(snapshotNames, snap.Name) {
					volSnapshots = append(volSnapshots, snap)
				}
			}
		}

		// The per volume index frame describes a single custom volume, so it carries only that volume.
		volCopy := *vol
		volCopy.Snapshots = volSnapshots
		volConfig := &backupConfig.Config{Version: api.BackupMetadataVersion2, Volumes: []*backupConfig.Volume{&volCopy}}

		volSourceArgs := &migration.VolumeSourceArgs{
			IndexHeaderVersion: indexHeaderVersion,
			Name:               vol.Name,
			Snapshots:          snapshotNames,
			MigrationType:      matched[0],
			TrackProgress:      true,
			ContentType:        vol.ContentType,
			Refresh:            resp.GetRefresh(),
			VolumeOnly:         !snapshots,
			Info:               &migration.Info{Config: volConfig},
			MetadataOnly:       resp.GetMetadataOnly(),
		}

		err = volPool.MigrateCustomVolume(storageProject, conn, volSourceArgs, progressReporter)
		if err != nil {
			return fmt.Errorf("Failed sending custom volume %q from pool %q: %w", vol.Name, vol.Pool, err)
		}
	}

	return nil
}

// snapshotImportChecker validates snapshots received during a migration or copy against a target
// project's restrictions, so a forbidden snapshot is refused rather than recorded unchecked.
type snapshotImportChecker struct {
	state        *state.State
	restrictions *limits.ProjectInfo
}

// newSnapshotImportChecker fetches the target project restrictions once. It returns a nil checker
// when the project has no limits or restrictions.
func newSnapshotImportChecker(ctx context.Context, s *state.State, projectName string) (*snapshotImportChecker, error) {
	var restrictions *limits.ProjectInfo
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		restrictions, err = limits.FetchProject(ctx, tx, projectName, true)
		return err
	})
	if err != nil {
		return nil, err
	}

	if restrictions == nil {
		return nil, nil
	}

	return &snapshotImportChecker{
		state:        s,
		restrictions: restrictions,
	}, nil
}

// check returns an error if the received snapshot carries configuration or devices the target
// project forbids.
func (c *snapshotImportChecker) check(snapArgs db.InstanceArgs) error {
	profiles := make([]string, 0, len(snapArgs.Profiles))
	for _, profile := range snapArgs.Profiles {
		profiles = append(profiles, profile.Name)
	}

	snapshot := api.Instance{
		Name:    snapArgs.Name,
		Project: c.restrictions.Project.Name,
		Type:    snapArgs.Type.String(),
	}

	snapshot.SetWritable(api.InstancePut{
		Config:   snapArgs.Config,
		Devices:  snapArgs.Devices.CloneNative(),
		Profiles: profiles,
	})

	err := limits.AllowSnapshotImport(c.state.GlobalConfig, *c.restrictions, snapshot)
	if err != nil {
		return fmt.Errorf("Snapshot %q cannot be placed in project %q: %w", snapArgs.Name, c.restrictions.Project.Name, err)
	}

	return nil
}
