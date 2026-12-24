package storage

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v2"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/archive"
	"github.com/canonical/lxd/lxd/backup"
	backupConfig "github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/device/filters"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/lxd/instancewriter"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/locking"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/block"
	"github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/storage/memorypipe"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/features"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/units"
)

var unavailablePools = make(map[string]struct{})
var unavailablePoolsMu = sync.Mutex{}

// instanceDiskVolumeEffectiveFields fields from the instance disks that are applied to the volume's effective
// config (but not stored in the disk's volume database record).
var instanceDiskVolumeEffectiveFields = []string{
	"size",
	"size.state",
}

type lxdBackend struct {
	driver drivers.Driver
	id     int64
	db     api.StoragePool
	name   string
	state  *state.State
	logger logger.Logger
	nodes  map[int64]db.StoragePoolNode
}

// ID returns the storage pool ID.
func (b *lxdBackend) ID() int64 {
	return b.id
}

// Name returns the storage pool name.
func (b *lxdBackend) Name() string {
	return b.name
}

// Description returns the storage pool description.
func (b *lxdBackend) Description() string {
	return b.db.Description
}

// ValidateName validates the provided name, and returns an error if it's not a valid storage name.
func (b *lxdBackend) ValidateName(value string) error {
	err := drivers.ValidPoolName(value)
	if err != nil {
		return fmt.Errorf("Invalid pool name %q: %w", value, err)
	}

	return nil
}

// Validate storage pool config.
func (b *lxdBackend) Validate(config map[string]string) error {
	err := b.Driver().Validate(config)
	if err != nil {
		return err
	}

	// The driver sees the pool config alone, so what its keys name in the database is checked here.
	return validateCephReplicatorProjects(context.TODO(), b.state, config)
}

// validateSource checks whether or not the provided underlying source (based on the config) can be used.
func (b *lxdBackend) validateSource() error {
	// First let the source be validated by the driver itself.
	err := b.Driver().ValidateSource()
	if err != nil {
		return fmt.Errorf("Failed validating source: %w", err)
	}

	// Second check if the same source is already used by any storage pool on this node.
	sourceIdentifier, err := b.Driver().SourceIdentifier()
	if err != nil {
		return err
	}

	// The driver decided to skip further source verification by returning an empty identifier.
	// Skip comparing it against the identifier from other storage pools of the same type.
	if sourceIdentifier == "" {
		return nil
	}

	var poolNames []string

	// Fetch the node local config of each storage pool.
	err = b.state.DB.Cluster.Transaction(b.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		poolNames, err = tx.GetCreatedStoragePoolNames(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading config for storage pools on %q: %w", b.state.ServerName, err)
		}

		return nil
	})
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return err
	}

	for _, poolName := range poolNames {
		// Skip ourselves.
		if poolName == b.name {
			continue
		}

		pool, err := LoadByName(b.state, poolName)
		if err != nil {
			return fmt.Errorf("Failed loading storage pool %q: %w", poolName, err)
		}

		// Skip pools with other drivers.
		if pool.Driver().Info().Name != b.db.Driver {
			continue
		}

		existingSourceIdentifier, err := pool.Driver().SourceIdentifier()
		if err != nil {
			return err
		}

		if existingSourceIdentifier == sourceIdentifier {
			return fmt.Errorf("Cannot use source as it's already in use by pool %q", pool.Name())
		}
	}

	return nil
}

// Status returns the storage pool status.
func (b *lxdBackend) Status() string {
	return b.db.Status
}

// LocalStatus returns storage pool status of the local cluster member.
func (b *lxdBackend) LocalStatus() string {
	// Check if pool is unavailable locally and replace status if so.
	// But don't modify b.db.Status as the status may be recovered later so we don't want to persist it here.
	if !IsAvailable(b.name) {
		return api.StoragePoolStatusUnvailable
	}

	node, exists := b.nodes[b.state.DB.Cluster.GetNodeID()]
	if !exists {
		return api.StoragePoolStatusUnknown
	}

	return db.StoragePoolStateToAPIStatus(node.State)
}

// isStatusReady returns an error if pool is not ready for use on this server.
func (b *lxdBackend) isStatusReady() error {
	if b.Status() == api.StoragePoolStatusPending {
		return errors.New("Specified pool is not fully created")
	}

	if b.LocalStatus() == api.StoragePoolStatusUnvailable {
		return api.StatusErrorf(http.StatusServiceUnavailable, "Storage pool is unavailable on this server")
	}

	return nil
}

// ToAPI returns the storage pool as an API representation.
func (b *lxdBackend) ToAPI() api.StoragePool {
	return b.db
}

// Driver returns the storage pool driver.
func (b *lxdBackend) Driver() drivers.Driver {
	return b.driver
}

// MigrationTypes returns the migration transport method preferred when sending a migration,
// based on the migration method requested by the driver's ability. The snapshots argument
// indicates whether snapshots are migrated as well. It is used to determine whether to use
// optimized migration.
func (b *lxdBackend) MigrationTypes(contentType drivers.ContentType, refresh bool, copySnapshots bool) []migration.Type {
	return b.driver.MigrationTypes(contentType, refresh, copySnapshots)
}

// Create creates the storage pool layout on the storage device.
// localOnly is used for clustering where only a single node should do remote storage setup.
func (b *lxdBackend) Create(clientType request.ClientType, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"config": b.db.Config, "description": b.db.Description, "clientType": clientType})
	l.Debug("Create started")
	defer l.Debug("Create finished")

	// Validate name.
	err := b.ValidateName(b.name)
	if err != nil {
		return err
	}

	// Validate config.
	err = b.driver.Validate(b.db.Config)
	if err != nil {
		return err
	}

	revert := revert.New()
	defer revert.Fail()

	path := drivers.GetPoolMountPath(b.name)

	recoverSource := shared.IsTrue(b.db.Config["source.recover"])

	if shared.IsDir(path) {
		if !recoverSource {
			return fmt.Errorf("Storage pool directory %q already exists", path)
		}
	} else {
		// Create the storage path.
		err = os.MkdirAll(path, 0711)
		if err != nil {
			return fmt.Errorf("Failed creating storage pool directory %q: %w", path, err)
		}

		revert.Add(func() { _ = os.RemoveAll(path) })
	}

	// Fill in the missing config.
	// This is required before asking the driver for further source validation.
	// The storage driver also expects the missing config to be present
	// before trying to create or mount the actual storage pool.
	err = b.Driver().FillConfig()
	if err != nil {
		return err
	}

	// Validate source.
	// Ensure this is executed after creating the pool's storage path.
	// Some drivers like dir expect the directory to be present for source validation.
	err = b.validateSource()
	if err != nil {
		return err
	}

	if b.driver.Info().Remote && clientType != request.ClientTypeNormal {
		if !b.driver.Info().MountedRoot {
			// Create the directory structure.
			err = b.createStorageStructure(path)
			if err != nil {
				return err
			}
		}

		// Dealing with a remote storage pool, we're done now.
		revert.Success()
		return nil
	}

	poolExists := false

	// Check if we can already mount the pool before we have created it.
	// This is an indicator to check whether the pool already exists on storage.
	// If it doesn't, then try to create it and perform the mount a second time.
	if recoverSource {
		ourMount, err := b.driver.Mount()
		if err != nil {
			return fmt.Errorf("Failed recovering existing source for pool %q: %w", b.name, err)
		}

		// Unmount the pool if we have mounted it as part of probing for its existence.
		if ourMount {
			_, err := b.driver.Unmount()
			if err != nil {
				return fmt.Errorf("Failed unmounting pool %q after probing for its existence: %w", b.name, err)
			}
		}

		l.Info("Recovering existing source for pool", logger.Ctx{"pool": b.name})
		poolExists = true
	}

	if !poolExists {
		// Create the storage pool on the storage device.
		err = b.driver.Create()
		if err != nil {
			return err
		}

		revert.Add(func() { _ = b.driver.Delete(progressReporter) })

		// Mount the storage pool.
		ourMount, err := b.driver.Mount()
		if err != nil {
			return err
		}

		// We expect the caller of create to mount the pool if needed, so we should unmount after
		// storage struct has been created.
		if ourMount {
			defer func() { _, _ = b.driver.Unmount() }()
		}

		// Create the directory structure.
		err = b.createStorageStructure(path)
		if err != nil {
			return err
		}
	}

	revert.Success()
	return nil
}

// GetNewVolume returns a drivers.Volume that doesn't yet exist in the database.
// It contains copies of the supplied volume config, including a new UUID, and the pools config.
// Use the returned drivers.Volume as the base for actions performed on the new volume.
func (b *lxdBackend) GetNewVolume(volType drivers.VolumeType, contentType drivers.ContentType, volName string, volConfig map[string]string) drivers.Volume {
	newVol := b.GetVolume(volType, contentType, volName, volConfig)

	// Set a new UUID.
	newVol.Config()["volatile.uuid"] = uuid.New().String()
	return newVol
}

// GetVolume returns a drivers.Volume containing copies of the supplied volume config and the pools config.
func (b *lxdBackend) GetVolume(volType drivers.VolumeType, contentType drivers.ContentType, volName string, volConfig map[string]string) drivers.Volume {
	return drivers.NewVolume(b.driver, b.name, volType, contentType, volName, volConfig, b.db.Config).Clone()
}

// forEachProjectVolume runs fn against the driver volume of every instance and custom volume a
// project holds on this pool.
// Snapshots are left out because a replica carries them along with the volume they belong to.
// Image volumes are left out because nothing writes to one after it is unpacked, so a replica has
// nothing to gain from it.
func (b *lxdBackend) forEachProjectVolume(ctx context.Context, projectName string, fn func(vol drivers.Volume) error) error {
	volTypeContainer := cluster.StoragePoolVolumeTypeContainer
	volTypeVM := cluster.StoragePoolVolumeTypeVM
	volTypeCustom := cluster.StoragePoolVolumeTypeCustom

	var dbVolumes []*db.StorageVolume

	err := b.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		dbVolumes, err = tx.GetStorageVolumes(ctx, false,
			db.StorageVolumeFilter{Project: &projectName, PoolID: &b.id, Type: &volTypeContainer},
			db.StorageVolumeFilter{Project: &projectName, PoolID: &b.id, Type: &volTypeVM},
			db.StorageVolumeFilter{Project: &projectName, PoolID: &b.id, Type: &volTypeCustom},
		)

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed loading the volumes of project %q: %w", projectName, err)
	}

	for _, dbVolume := range dbVolumes {
		if shared.IsSnapshot(dbVolume.Name) {
			continue
		}

		dbVolType, err := cluster.StoragePoolVolumeTypeFromName(dbVolume.Type)
		if err != nil {
			return fmt.Errorf("Failed reading the type of volume %q: %w", dbVolume.Name, err)
		}

		dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(dbVolume.ContentType)
		if err != nil {
			return fmt.Errorf("Failed reading the content type of volume %q: %w", dbVolume.Name, err)
		}

		volType := VolumeDBTypeToType(dbVolType)

		// Custom volumes carry the project in their storage name everywhere, instance volumes
		// only outside the default project, and either way it ends up in the volume name the
		// driver acts on.
		volStorageName := project.StorageVolume(dbVolume.Project, dbVolume.Name)
		if volType != drivers.VolumeTypeCustom {
			volStorageName = project.Instance(dbVolume.Project, dbVolume.Name)
		}

		err = fn(b.GetVolume(volType, VolumeDBContentTypeToContentType(dbContentType), volStorageName, dbVolume.Config))
		if err != nil {
			return err
		}
	}

	return nil
}

// MirrorProjectVolumes enrolls the volumes a project holds on this pool into replication and sends
// their current state to the peer.
func (b *lxdBackend) MirrorProjectVolumes(ctx context.Context, projectName string) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName})
	l.Debug("MirrorProjectVolumes started")
	defer l.Debug("MirrorProjectVolumes finished")

	return b.forEachProjectVolume(ctx, projectName, func(vol drivers.Volume) error {
		err := b.driver.EnableVolumeMirroring(vol)
		if err != nil {
			return err
		}

		return b.driver.CreateVolumeMirrorSnapshot(vol)
	})
}

// ConfirmProjectVolumeMirrors returns the volumes a project holds on this pool whose newest mirror
// snapshot the peer has not replayed yet. The peer is the one the pool's ceph.replicator key names.
func (b *lxdBackend) ConfirmProjectVolumeMirrors(ctx context.Context, projectName string) ([]string, error) {
	peerSite := b.db.Config[drivers.CephReplicatorPoolKey(projectName)]

	var pending []string

	err := b.forEachProjectVolume(ctx, projectName, func(vol drivers.Volume) error {
		replayed, err := b.driver.VolumeMirrorReplayed(vol, peerSite)
		if err != nil {
			return err
		}

		if !replayed {
			pending = append(pending, vol.Name())
		}

		return nil
	})

	return pending, err
}

// PromoteProjectVolumes makes the replicated volumes a project holds on this pool writable.
func (b *lxdBackend) PromoteProjectVolumes(ctx context.Context, projectName string, force bool) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "force": force})
	l.Debug("PromoteProjectVolumes started")
	defer l.Debug("PromoteProjectVolumes finished")

	return b.forEachProjectVolume(ctx, projectName, func(vol drivers.Volume) error {
		return b.driver.PromoteMirroredVolume(vol, force)
	})
}

// DemoteProjectVolumes makes the replicated volumes a project holds on this pool read-only, so that
// the site taking over can promote its own copies.
func (b *lxdBackend) DemoteProjectVolumes(ctx context.Context, projectName string) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName})
	l.Debug("DemoteProjectVolumes started")
	defer l.Debug("DemoteProjectVolumes finished")

	return b.forEachProjectVolume(ctx, projectName, func(vol drivers.Volume) error {
		return b.driver.DemoteMirroredVolume(vol)
	})
}

// ProjectVolumesAreReadonly reports whether the volumes a project keeps on this pool must be left
// as they are, neither written to nor deleted. A standby's replicated volumes are non-primary copies
// the driver's replication owns. A leader writes to its own volumes even while they are replicated.
func (b *lxdBackend) ProjectVolumesAreReadonly(proj api.Project) bool {
	return proj.ReplicaMode == api.ReplicatorProjectModeStandby && b.driver.ReplicatesProject(proj.Name)
}

// projectVolumesAreReadonlyByName answers ProjectVolumesAreReadonly for callers that only have the
// project's name. The driver is asked first, so the project is only loaded when it is replicated.
func (b *lxdBackend) projectVolumesAreReadonlyByName(ctx context.Context, projectName string) (bool, error) {
	if !b.driver.ReplicatesProject(projectName) {
		return false, nil
	}

	var proj *api.Project
	err := b.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
		if err != nil {
			return err
		}

		proj, err = dbProject.ToAPI(ctx, tx.Tx())
		return err
	})
	if err != nil {
		return false, fmt.Errorf("Failed loading project %q: %w", projectName, err)
	}

	return b.ProjectVolumesAreReadonly(*proj), nil
}

// GetResources returns utilisation information about the pool.
func (b *lxdBackend) GetResources() (*api.ResourcesStoragePool, error) {
	l := b.logger.AddContext(nil)
	l.Debug("GetResources started")
	defer l.Debug("GetResources finished")

	return b.driver.GetResources()
}

// IsUsed returns whether the storage pool is used by any volumes or profiles (excluding image volumes).
func (b *lxdBackend) IsUsed() (bool, error) {
	usedBy, err := UsedBy(context.TODO(), b.state, b, true, true, cluster.StoragePoolVolumeTypeNameImage)
	if err != nil {
		return false, err
	}

	return len(usedBy) > 0, nil
}

// Update updates the pool config.
func (b *lxdBackend) Update(clientType request.ClientType, newDesc string, newConfig map[string]string, _ ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"newDesc": newDesc, "newConfig": newConfig})
	l.Debug("Update started")
	defer l.Debug("Update finished")

	// Validate config.
	err := b.driver.Validate(newConfig)
	if err != nil {
		return err
	}

	// Diff the configurations.
	changedConfig, userOnly := b.detectChangedConfig(b.db.Config, newConfig)

	// Check if the pool source is being changed that the local state is still pending, otherwise prevent it.
	_, sourceChanged := changedConfig["source"]
	if sourceChanged && b.LocalStatus() != api.StoragePoolStatusPending {
		return errors.New("Pool source cannot be changed when not in pending state")
	}

	// Prevent shrinking the storage pool.
	newSize, sizeChanged := changedConfig["size"]
	if sizeChanged {
		oldSizeBytes, _ := units.ParseByteSizeString(b.db.Config["size"])
		newSizeBytes, _ := units.ParseByteSizeString(newSize)

		if newSizeBytes < oldSizeBytes {
			return errors.New("Pool cannot be shrunk")
		}
	}

	// Apply changes to local member if both global pool and node are not pending and non-user config changed.
	// Otherwise just apply changes to DB (below) ready for the actual global create request to be initiated.
	if len(changedConfig) > 0 && b.Status() != api.StoragePoolStatusPending && b.LocalStatus() != api.StoragePoolStatusPending && !userOnly {
		err = b.driver.Update(changedConfig)
		if err != nil {
			return err
		}
	}

	// Update the database if something changed and we're in ClientTypeNormal mode.
	if clientType == request.ClientTypeNormal && (len(changedConfig) > 0 || newDesc != b.db.Description) {
		err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateStoragePool(ctx, b.name, newDesc, newConfig)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// warningsDelete deletes any persistent warnings for the pool.
func (b *lxdBackend) warningsDelete() error {
	err := b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return cluster.DeleteWarnings(ctx, tx.Tx(), cluster.EntityType(entity.TypeStoragePool), int(b.ID()))
	})
	if err != nil {
		return fmt.Errorf("Failed deleting persistent warnings: %w", err)
	}

	return nil
}

// Delete removes the pool.
func (b *lxdBackend) Delete(clientType request.ClientType, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"clientType": clientType})
	l.Debug("Delete started")
	defer l.Debug("Delete finished")

	// Delete any persistent warnings for pool.
	err := b.warningsDelete()
	if err != nil {
		return err
	}

	// If completely gone, just return
	path := shared.VarPath("storage-pools", b.name)
	if !shared.PathExists(path) {
		return nil
	}

	if clientType != request.ClientTypeNormal && b.driver.Info().Remote {
		if b.driver.Info().MountedRoot {
			_, err := b.driver.Unmount()
			if err != nil {
				return err
			}
		} else {
			// Remote storage may have leftover entries caused by
			// volumes that were moved or delete while a particular system was offline.
			err := os.RemoveAll(path)
			if err != nil {
				return err
			}
		}
	} else {
		// Remove any left over image volumes.
		// This can occur during partial image unpack or if the storage pool has been recovered from an
		// instace backup file and the image volume DB records were not restored.
		// If non-image volumes exist, we don't delete the, even if they can then prevent the storage pool
		// from being deleted, because they should not exist by this point and we don't want to end up
		// removing an instance or custom volume accidentally.
		// Errors listing volumes are ignored, as we should still try and delete the storage pool.
		vols, _ := b.driver.ListVolumes()
		for _, vol := range vols {
			if vol.Type() == drivers.VolumeTypeImage {
				err := b.driver.DeleteVolume(vol, progressReporter)
				if err != nil {
					return fmt.Errorf("Failed deleting left over image volume %q (%s): %w", vol.Name(), vol.ContentType(), err)
				}

				l.Warn("Deleted left over image volume", logger.Ctx{"volName": vol.Name(), "contentType": vol.ContentType()})
			}
		}

		// Delete the low-level storage.
		err := b.driver.Delete(progressReporter)
		if err != nil {
			return err
		}
	}

	// Delete the mountpoint.
	err = os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("Failed removing directory %q: %w", path, err)
	}

	unavailablePoolsMu.Lock()
	delete(unavailablePools, b.Name())
	unavailablePoolsMu.Unlock()

	return nil
}

// Mount mounts the storage pool.
func (b *lxdBackend) Mount() (bool, error) {
	b.logger.Debug("Mount started")
	defer b.logger.Debug("Mount finished")

	revert := revert.New()
	defer revert.Fail()

	revert.Add(func() {
		unavailablePoolsMu.Lock()
		unavailablePools[b.Name()] = struct{}{}
		unavailablePoolsMu.Unlock()
	})

	path := drivers.GetPoolMountPath(b.name)

	// Create the storage path if needed.
	if !shared.IsDir(path) {
		err := os.MkdirAll(path, 0711)
		if err != nil {
			return false, fmt.Errorf("Failed creating storage pool directory %q: %w", path, err)
		}
	}

	ourMount, err := b.driver.Mount()
	if err != nil {
		return false, err
	}

	if ourMount {
		revert.Add(func() { _, _ = b.Unmount() })
	}

	// Create the directory structure (if needed) after mounted.
	err = b.createStorageStructure(path)
	if err != nil {
		return false, err
	}

	revert.Success()

	// Ensure pool is marked as available now its mounted.
	unavailablePoolsMu.Lock()
	delete(unavailablePools, b.Name())
	unavailablePoolsMu.Unlock()

	return ourMount, nil
}

// Unmount unmounts the storage pool.
func (b *lxdBackend) Unmount() (bool, error) {
	b.logger.Debug("Unmount started")
	defer b.logger.Debug("Unmount finished")

	return b.driver.Unmount()
}

// ApplyPatch runs the requested patch at both backend and driver level.
func (b *lxdBackend) ApplyPatch(name string) error {
	b.logger.Info("Applying patch", logger.Ctx{"name": name})

	// Run early backend patches.
	patch, ok := lxdEarlyPatches[name]
	if ok {
		err := patch(b)
		if err != nil {
			return err
		}
	}

	// Run the driver patch itself.
	err := b.driver.ApplyPatch(name)
	if err != nil {
		return err
	}

	// Run late backend patches.
	patch, ok = lxdLatePatches[name]
	if ok {
		err := patch(b)
		if err != nil {
			return err
		}
	}

	return nil
}

// stripImageMetadata strips disallowed entries from an unpacked image directory and errors if any were found.
func stripImageMetadata(path string) error {
	disallowed, err := filesystem.CheckInstanceMetadata(path, false, true)
	if len(disallowed) > 0 {
		err = errors.Join(fmt.Errorf("Image metadata contained disallowed entries: %v", disallowed), err)
	}

	return err
}

// stripVolumeMetadata mounts the instance volume (or snapshot), checks and (for writable volumes)
// strips disallowed metadata entries, and returns an error if any were found.
func (b *lxdBackend) stripVolumeMetadata(vol drivers.Volume, progressReporter ioprogress.ProgressReporter) error {
	isVM := vol.Type() == drivers.VolumeTypeVM

	// Only the filesystem part of a VM holds metadata.
	if vol.IsVMBlock() {
		vol = vol.NewVMBlockFilesystemVolume()
	}

	// Snapshots are mounted read-only via MountVolumeSnapshot; rejecting them causes the caller's
	// revert hook to delete the entire imported/migrated instance and its snapshots.
	remove := !vol.IsSnapshot()

	return vol.MountTask(func(mountPath string, _ ioprogress.ProgressReporter) error {
		disallowed, err := filesystem.CheckInstanceMetadata(mountPath, isVM, remove)
		if len(disallowed) > 0 {
			b.logger.Warn("Disallowed entries found in instance metadata", logger.Ctx{"volume": vol.Name(), "paths": disallowed})
			err = errors.Join(fmt.Errorf("Instance metadata contained disallowed entries: %v", disallowed), err)
		}

		return err
	}, progressReporter)
}

// stripSnapshotVolumesMetadata checks metadata in each snapshot volume whose snapshot name is in
// snapshotNames, propagating the parent volume UUID when required by the storage driver.
func (b *lxdBackend) stripSnapshotVolumesMetadata(vol drivers.Volume, snapshots []drivers.Volume, snapshotNames []string, progressReporter ioprogress.ProgressReporter) error {
	for _, snapVol := range snapshots {
		_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
		if !slices.Contains(snapshotNames, snapName) {
			continue
		}

		if b.driver.Info().PopulateParentVolumeUUID {
			snapVol.SetParentUUID(vol.Config()["volatile.uuid"])
		}

		err := b.stripVolumeMetadata(snapVol, progressReporter)
		if err != nil {
			return err
		}
	}

	return nil
}

// ensureInstanceSymlink creates a symlink in the instance directory to the instance's mount path
// if doesn't exist already.
func (b *lxdBackend) ensureInstanceSymlink(instanceType instancetype.Type, projectName string, instanceName string, mountPath string) error {
	if shared.IsSnapshot(instanceName) {
		return errors.New("Instance must not be snapshot")
	}

	symlinkPath := InstancePath(instanceType, projectName, instanceName, false)

	// Remove any old symlinks left over by previous bugs that may point to a different pool.
	err := os.Remove(symlinkPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Failed removing symlink %q: %w", symlinkPath, err)
	}

	// Create new symlink.
	err = os.Symlink(mountPath, symlinkPath)
	if err != nil {
		return fmt.Errorf("Failed creating symlink from %q to %q: %w", mountPath, symlinkPath, err)
	}

	return nil
}

// removeInstanceSymlink removes a symlink in the instance directory to the instance's mount path.
func (b *lxdBackend) removeInstanceSymlink(instanceType instancetype.Type, projectName string, instanceName string) error {
	symlinkPath := InstancePath(instanceType, projectName, instanceName, false)

	err := os.Remove(symlinkPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Failed removing symlink %q: %w", symlinkPath, err)
	}

	return nil
}

// ensureInstanceSnapshotSymlink creates a symlink in the snapshot directory to the instance's
// snapshot path if doesn't exist already.
func (b *lxdBackend) ensureInstanceSnapshotSymlink(instanceType instancetype.Type, projectName string, instanceName string) error {
	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(instanceType)
	if err != nil {
		return err
	}

	parentName, _, _ := api.GetParentAndSnapshotName(instanceName)
	snapshotSymlink := InstancePath(instanceType, projectName, parentName, true)
	volStorageName := project.Instance(projectName, parentName)

	snapshotTargetPath := drivers.GetVolumeSnapshotDir(b.name, volType, volStorageName)

	// Remove any old symlinks left over by previous bugs that may point to a different pool.
	err = os.Remove(snapshotSymlink)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Failed removing symlink %q: %w", snapshotSymlink, err)
	}

	// Create new symlink.
	err = os.Symlink(snapshotTargetPath, snapshotSymlink)
	if err != nil {
		return fmt.Errorf("Failed creating symlink from %q to %q: %w", snapshotTargetPath, snapshotSymlink, err)
	}

	return nil
}

// removeInstanceSnapshotSymlinkIfUnused removes the symlink in the snapshot directory to the
// instance's snapshot path if the snapshot path is missing. It is expected that the driver will
// remove the instance's snapshot path after the last snapshot is removed or the volume is deleted.
func (b *lxdBackend) removeInstanceSnapshotSymlinkIfUnused(instanceType instancetype.Type, projectName string, instanceName string) error {
	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(instanceType)
	if err != nil {
		return err
	}

	parentName, _, _ := api.GetParentAndSnapshotName(instanceName)
	snapshotSymlink := InstancePath(instanceType, projectName, parentName, true)
	volStorageName := project.Instance(projectName, parentName)

	snapshotTargetPath := drivers.GetVolumeSnapshotDir(b.name, volType, volStorageName)

	// If snapshot parent directory doesn't exist, remove symlink.
	if !shared.PathExists(snapshotTargetPath) {
		err := os.Remove(snapshotSymlink)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("Failed removing symlink %q: %w", snapshotSymlink, err)
		}
	}

	return nil
}

// applyInstanceRootDiskOverrides applies the instance's root disk config to the volume's config.
func (b *lxdBackend) applyInstanceRootDiskOverrides(inst instance.Instance, vol *drivers.Volume) error {
	_, rootDiskConf, err := api.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
	if err != nil {
		return err
	}

	for _, k := range instanceDiskVolumeEffectiveFields {
		if rootDiskConf[k] != "" {
			switch k {
			case "size":
				vol.SetConfigSize(rootDiskConf[k])
			case "size.state":
				vol.SetConfigStateSize(rootDiskConf[k])
			default:
				return fmt.Errorf("Unsupported instance disk volume override field %q", k)
			}
		}
	}

	return nil
}

// applyInstanceRootDiskInitialValues applies the instance's root disk initial config to the volume's config.
func (b *lxdBackend) applyInstanceRootDiskInitialValues(inst instance.Instance, volConfig map[string]string) error {
	_, rootDiskConf, err := api.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
	if err != nil {
		return err
	}

	for k, v := range rootDiskConf {
		prefix, newKey, found := strings.Cut(k, config.ConfigInitialPrefix)
		if found && prefix == "" {
			volConfig[newKey] = v
		}
	}

	return nil
}

// CreateInstance creates an empty instance.
func (b *lxdBackend) CreateInstance(inst instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("CreateInstance started")
	defer l.Debug("CreateInstance finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	revert := revert.New()
	defer revert.Fail()

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetNewVolume(volType, contentType, volStorageName, map[string]string{})

	err = b.applyInstanceRootDiskInitialValues(inst, vol.Config())
	if err != nil {
		return err
	}

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), "", volType, false, vol.Config(), inst.CreationDate(), time.Time{}, contentType, true, false)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	err = b.driver.CreateVolume(vol, nil, progressReporter)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = b.DeleteInstance(inst, progressReporter) })

	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return err
	}

	err = inst.DeferTemplateApply(instance.TemplateTriggerCreate)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// CreateInstanceFromBackup restores a backup file onto the storage device. Because the backup file
// is unpacked and restored onto the storage device before the instance is created in the database
// it is necessary to return two functions; a post hook that can be run once the instance has been
// created in the database to run any storage layer finalisations, and a revert hook that can be
// run if the instance database load process fails that will remove anything created thus far.
func (b *lxdBackend) CreateInstanceFromBackup(srcBackup backup.Info, srcData io.ReadSeeker, progressReporter ioprogress.ProgressReporter) (func(instance.Instance) error, revert.Hook, error) {
	if srcBackup.Config == nil {
		return nil, nil, errors.New("Backup config is missing")
	}

	if srcBackup.Config.Instance == nil {
		return nil, nil, errors.New("Instance definition in backup config is missing")
	}

	l := b.logger.AddContext(logger.Ctx{"project": srcBackup.Project, "instance": srcBackup.Name, "snapshots": srcBackup.Snapshots, "optimizedStorage": *srcBackup.OptimizedStorage})
	l.Debug("CreateInstanceFromBackup started")
	defer l.Debug("CreateInstanceFromBackup finished")

	// Validate the names in the backup.yaml file as these could be malicious.
	err := instancetype.ValidName(srcBackup.Name, false)
	if err != nil {
		return nil, nil, err
	}

	err = instancetype.ValidName(srcBackup.Config.Instance.Name, false)
	if err != nil {
		return nil, nil, err
	}

	for _, snapName := range srcBackup.Snapshots {
		snapInstName := srcBackup.Name + shared.SnapshotDelimiter + snapName
		err = instancetype.ValidName(snapInstName, true)
		if err != nil {
			return nil, nil, err
		}
	}

	for i, snap := range srcBackup.Config.Snapshots {
		if snap == nil {
			return nil, nil, fmt.Errorf("Nil instance snapshot definition found at index %d", i)
		}

		snapInstName := srcBackup.Name + shared.SnapshotDelimiter + snap.Name
		err = instancetype.ValidName(snapInstName, true)
		if err != nil {
			return nil, nil, err
		}
	}

	// Get the volume name on storage.
	volStorageName := project.Instance(srcBackup.Project, srcBackup.Name)

	// Get the instance type.
	instanceType, err := instancetype.New(string(srcBackup.Type))
	if err != nil {
		return nil, nil, err
	}

	// Get the volume type.
	volType, err := InstanceTypeToVolumeType(instanceType)
	if err != nil {
		return nil, nil, err
	}

	contentType := drivers.ContentTypeFS
	if volType == drivers.VolumeTypeVM {
		contentType = drivers.ContentTypeBlock
	}

	var volumeConfig map[string]string

	// Check if the backup config contains a root volume and populate it for later use.
	var rootVol *backupConfig.Volume

	// Returns an error if the backup doesn't contain a root volume.
	rootVol, err = srcBackup.Config.RootVolume()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed getting the root volume: %w", err)
	}

	err = drivers.ValidVolumeName(rootVol.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("Invalid volume name %q: %w", rootVol.Name, err)
	}

	volumeConfig = rootVol.Config

	// Don't use GetNewVolume as the new volume' UUID got already set beforehand.
	vol := b.GetVolume(volType, contentType, volStorageName, volumeConfig)

	sourceSnapshots := make([]drivers.Volume, 0, len(rootVol.Snapshots))
	for i, volSnap := range rootVol.Snapshots {
		if volSnap == nil {
			return nil, nil, fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
		}

		err = drivers.ValidVolumeName(volSnap.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid volume snapshot name %q: %w", volSnap.Name, err)
		}

		snapshotName := drivers.GetSnapshotVolumeName(srcBackup.Name, volSnap.Name)
		snapshotStorageName := project.Instance(srcBackup.Project, snapshotName)

		// Don't use GetNewVolume as the new snapshot's UUID got already set beforehand.
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, volSnap.Config))
	}

	// Refuse to take over the path of an existing instance whose volume lives elsewhere, such as on
	// another pool. A dangling symlink is a leftover and may be replaced.
	symlinkPath := InstancePath(instanceType, srcBackup.Project, srcBackup.Name, false)
	symlinkTarget, err := os.Readlink(symlinkPath)
	if err == nil && symlinkTarget != vol.MountPath() && shared.PathExists(symlinkTarget) {
		return nil, nil, api.StatusErrorf(http.StatusConflict, "Cannot restore instance %q, it already exists on another storage pool", srcBackup.Name)
	}

	importRevert := revert.New()
	defer importRevert.Fail()

	volCopy := drivers.NewVolumeCopy(vol, sourceSnapshots...)

	// Unpack the backup into the new storage volume(s).
	volPostHook, revertHook, err := b.driver.CreateVolumeFromBackup(volCopy, srcBackup, srcData, progressReporter)
	if err != nil {
		return nil, nil, err
	}

	if revertHook != nil {
		importRevert.Add(revertHook)
	}

	// Strip disallowed entries before any host-side use of the metadata area.
	err = b.stripVolumeMetadata(vol, progressReporter)
	if err != nil {
		return nil, nil, fmt.Errorf("Backup metadata check failed: %w", err)
	}

	for _, snapName := range srcBackup.Snapshots {
		var snapVol drivers.Volume
		for _, s := range sourceSnapshots {
			_, sName, _ := api.GetParentAndSnapshotName(s.Name())
			if sName == snapName {
				snapVol = s
				break
			}
		}

		if snapVol.Name() == "" {
			snapVol, err = vol.NewSnapshot(snapName)
			if err != nil {
				return nil, nil, err
			}
		}

		if b.driver.Info().PopulateParentVolumeUUID {
			snapVol.SetParentUUID(vol.Config()["volatile.uuid"])
		}

		err = b.stripVolumeMetadata(snapVol, progressReporter)
		if err != nil {
			return nil, nil, fmt.Errorf("Backup snapshot %q metadata check failed: %w", snapName, err)
		}
	}

	err = b.ensureInstanceSymlink(instanceType, srcBackup.Project, srcBackup.Name, vol.MountPath())
	if err != nil {
		return nil, nil, err
	}

	importRevert.Add(func() {
		_ = b.removeInstanceSymlink(instanceType, srcBackup.Project, srcBackup.Name)
	})

	if len(srcBackup.Snapshots) > 0 {
		err = b.ensureInstanceSnapshotSymlink(instanceType, srcBackup.Project, srcBackup.Name)
		if err != nil {
			return nil, nil, err
		}

		importRevert.Add(func() {
			_ = b.removeInstanceSnapshotSymlinkIfUnused(instanceType, srcBackup.Project, srcBackup.Name)
		})
	}

	// Create a post hook function that will use the instance (that will be created) to setup a new volume
	// containing the instance's root disk device's config so that the driver's post hook function can access
	// that config to perform any post instance creation setup.
	postHook := func(inst instance.Instance) error {
		l.Debug("CreateInstanceFromBackup post hook started")
		defer l.Debug("CreateInstanceFromBackup post hook finished")

		postHookRevert := revert.New()
		defer postHookRevert.Fail()

		// Create database entry for new storage volume.
		var volumeDescription string
		var volumeConfig map[string]string
		volumeCreationDate := inst.CreationDate()

		// If the backup restore interface provides volume config use it, otherwise use
		// default volume config for the storage pool.
		volumeDescription = rootVol.Description
		volumeConfig = rootVol.Config

		// Use volume's creation date if available.
		if !rootVol.CreatedAt.IsZero() {
			volumeCreationDate = rootVol.CreatedAt
		}

		// Validate config and create database entry for new storage volume.
		// Strip unsupported config keys (in case the export was made from a different type of storage pool).
		err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), volumeDescription, volType, false, volumeConfig, volumeCreationDate, time.Time{}, contentType, true, true)
		if err != nil {
			return err
		}

		postHookRevert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

		for i, backupFileSnap := range srcBackup.Snapshots {
			var volumeSnapDescription string
			var volumeSnapConfig map[string]string
			var volumeSnapExpiryDate time.Time
			var volumeSnapCreationDate time.Time

			// Check if snapshot volume config is available for restore and matches snapshot name.
			if srcBackup.Config != nil {
				if len(srcBackup.Config.Snapshots) > i && srcBackup.Config.Snapshots[i] != nil && srcBackup.Config.Snapshots[i].Name == backupFileSnap {
					// Use instance snapshot's creation date if snap info available.
					volumeSnapCreationDate = srcBackup.Config.Snapshots[i].CreatedAt
				}

				if len(rootVol.Snapshots) > i && rootVol.Snapshots[i] != nil && rootVol.Snapshots[i].Name == backupFileSnap {
					// If the backup restore interface provides volume snapshot config use it,
					// otherwise use default volume config for the storage pool.
					volumeSnapDescription = rootVol.Snapshots[i].Description
					volumeSnapConfig = rootVol.Snapshots[i].Config

					if rootVol.Snapshots[i].ExpiresAt != nil {
						volumeSnapExpiryDate = *rootVol.Snapshots[i].ExpiresAt
					}

					// Use volume's creation date if available.
					if !rootVol.Snapshots[i].CreatedAt.IsZero() {
						volumeSnapCreationDate = rootVol.Snapshots[i].CreatedAt
					}
				}
			}

			newSnapshotName := drivers.GetSnapshotVolumeName(inst.Name(), backupFileSnap)

			// Validate config and create database entry for new storage volume.
			// Strip unsupported config keys (in case the export was made from a different type of storage pool).
			err = VolumeDBCreate(b, inst.Project().Name, newSnapshotName, volumeSnapDescription, volType, true, volumeSnapConfig, volumeSnapCreationDate, volumeSnapExpiryDate, contentType, true, true)
			if err != nil {
				return err
			}

			postHookRevert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, newSnapshotName, volType) })
		}

		// Generate the effective root device volume for instance.
		volStorageName := project.Instance(inst.Project().Name, inst.Name())
		vol := b.GetVolume(volType, contentType, volStorageName, volumeConfig)
		err = b.applyInstanceRootDiskOverrides(inst, &vol)
		if err != nil {
			return err
		}

		volBackupConf, err := b.GenerateInstanceCustomVolumeBackupConfig(inst, nil, true, progressReporter)
		if err != nil {
			return fmt.Errorf("Failed generating instance custom volume config: %w", err)
		}

		// Save any changes that have occurred to the instance's config to the on-disk backup.yaml file.
		// Use the global metadata version.
		err = b.UpdateInstanceBackupFile(inst, false, volBackupConf, backupConfig.DefaultMetadataVersion, progressReporter)
		if err != nil {
			return fmt.Errorf("Failed updating backup file: %w", err)
		}

		// If the driver returned a post hook, run it now.
		if volPostHook != nil {
			// Initialise new volume containing root disk config supplied in instance.
			err = volPostHook(vol)
			if err != nil {
				return err
			}
		}

		rootDiskConf := vol.Config()

		// Apply quota config from root device if its set. Should be done after driver's post hook if set
		// so that any volume initialisation has been completed first.
		if rootDiskConf["size"] != "" {
			size := rootDiskConf["size"]
			l.Debug("Applying volume quota from root disk config", logger.Ctx{"size": size})

			allowUnsafeResize := false

			if vol.Type() == drivers.VolumeTypeContainer {
				// Enable allowUnsafeResize for container imports so that filesystem resize
				// safety checks are avoided in order to allow more imports to succeed when
				// otherwise the pre-resize estimated checks of resize2fs would prevent
				// import. If there is truly insufficient size to complete the import the
				// resize will still fail, but its OK as we will then delete the volume
				// rather than leaving it in a corrupted state. We don't need to do this
				// for non-container volumes (nor should we) because block volumes won't
				// error if we shrink them too much, and custom volumes can be created at
				// the correct size immediately and don't need a post-import resize step.
				allowUnsafeResize = true
			}

			err = b.driver.SetVolumeQuota(vol, size, allowUnsafeResize, progressReporter)
			if err != nil {
				// The restored volume can end up being larger than the root disk config's size
				// property due to the block boundary rounding some storage drivers use. As such
				// if the restored volume is larger than the config's size and it cannot be shrunk
				// to the equivalent size on the target storage driver, don't fail as the backup
				// has still been restored successfully.
				if !errors.Is(err, drivers.ErrCannotBeShrunk) {
					return fmt.Errorf("Failed applying volume quota to root disk: %w", err)
				}

				l.Warn("Could not apply volume quota from root disk config as restored volume cannot be shrunk", logger.Ctx{"size": size})
			}

			// Apply the filesystem volume quota (only when main volume is block).
			if vol.IsVMBlock() {
				vmStateSize := rootDiskConf["size.state"]

				// Apply default VM config filesystem size if main volume size is specified and
				// no custom vmStateSize is specified. This way if the main volume size is empty
				// (i.e removing quota) then this will also pass empty quota for the config
				// filesystem volume as well, allowing a former quota to be removed from both
				// volumes.
				if vmStateSize == "" && size != "" {
					vmStateSize = b.driver.Info().DefaultVMBlockFilesystemSize
				}

				l.Debug("Applying filesystem volume quota from root disk config", logger.Ctx{"size.state": vmStateSize})

				fsVol := vol.NewVMBlockFilesystemVolume()
				err := b.driver.SetVolumeQuota(fsVol, vmStateSize, allowUnsafeResize, progressReporter)
				if err != nil {
					if !errors.Is(err, drivers.ErrCannotBeShrunk) {
						return fmt.Errorf("Failed applying filesystem volume quota to root disk: %w", err)
					}

					l.Warn("Could not apply VM filesystem volume quota from root disk config as restored volume cannot be shrunk", logger.Ctx{"size": vmStateSize})
				}
			}
		}

		postHookRevert.Success()
		return nil
	}

	importRevert.Success()
	return postHook, revertHook, nil
}

// CreateInstanceFromCopy copies an instance volume and optionally its snapshots to new volume(s).
func (b *lxdBackend) CreateInstanceFromCopy(ctx context.Context, inst instance.Instance, src instance.Instance, snapshots bool, allowInconsistent bool, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "src": src.Name(), "snapshots": snapshots})
	l.Debug("CreateInstanceFromCopy started")
	defer l.Debug("CreateInstanceFromCopy finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if inst.Type() != src.Type() {
		return errors.New("Instance types must match")
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Get the source storage pool.
	srcPool, err := LoadByInstance(b.state, src)
	if err != nil {
		return err
	}

	srcPoolBackend, ok := srcPool.(*lxdBackend)
	if !ok {
		return errors.New("Source pool is not a lxdBackend")
	}

	volSrcConfig, err := srcPool.GenerateInstanceCustomVolumeBackupConfig(src, nil, true, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating instance custom volume copy config: %w", err)
	}

	// Check source volume exists, and get its config including all of the snapshots.
	srcConfig, err := srcPool.GenerateInstanceBackupConfig(src, true, volSrcConfig, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating instance copy config: %w", err)
	}

	rootVol, err := srcConfig.RootVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the root volume: %w", err)
	}

	// Use the information from the backup config to create a list of all the source volume's snapshots.
	// This way we don't have to retrieve them separately from the database.
	sourceSnapshots := make([]drivers.Volume, 0, len(rootVol.Snapshots))
	for i, sourceSnap := range rootVol.Snapshots {
		if sourceSnap == nil {
			return fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
		}

		snapshotName := drivers.GetSnapshotVolumeName(src.Name(), sourceSnap.Name)
		snapshotStorageName := project.Instance(src.Project().Name, snapshotName)
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, sourceSnap.Config))
	}

	// Unset the snapshots in the backup config if not requested by the caller.
	// Those were only required to create the list of source volume snapshots.
	if !snapshots {
		srcConfig.Snapshots = nil
		rootVol.Snapshots = nil
	}

	// If we are copying snapshots, retrieve a list of snapshots from source volume.
	var snapshotNames []string
	if snapshots {
		snapshotNames = make([]string, 0, len(rootVol.Snapshots))
		for i, snapshot := range rootVol.Snapshots {
			if snapshot == nil {
				return fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
			}

			snapshotNames = append(snapshotNames, snapshot.Name)
		}
	}

	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetNewVolume(volType, contentType, volStorageName, rootVol.Config)

	// Apply any initial config values from new instance's root disk device to the new volume.
	err = b.applyInstanceRootDiskInitialValues(inst, vol.Config())
	if err != nil {
		return err
	}

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		return errors.New("Cannot create volume, already exists on target storage")
	}

	// Setup reverter.
	revert := revert.New()
	defer revert.Fail()

	// Some driver backing stores require that running instances be frozen during copy.
	if !src.IsSnapshot() && srcPoolBackend.driver.Info().RunningCopyFreeze && src.IsRunning() && !src.IsFrozen() && !allowInconsistent {
		b.logger.Info("Freezing instance for consistent copy")
		err = src.Freeze(ctx)
		if err != nil {
			return err
		}

		defer func() { _ = src.Unfreeze(ctx) }()

		// Attempt to sync the filesystem.
		err = filesystem.SyncFS(src.Path())
		if err != nil {
			l.Warn("Failed flushing writes to instance volume", logger.Ctx{"err": err})
		}
	}

	revert.Add(func() { _ = b.DeleteInstance(inst, progressReporter) })

	if b.Name() == srcPool.Name() {
		l.Debug("CreateInstanceFromCopy same-pool mode detected")

		// Validate config and create database entry for new storage volume.
		err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), "", vol.Type(), false, vol.Config(), inst.CreationDate(), time.Time{}, contentType, false, true)
		if err != nil {
			return err
		}

		revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

		targetSnapshots := make([]drivers.Volume, 0, len(snapshotNames))

		// Create database entries for new storage volume snapshots.
		for i, snapName := range snapshotNames {
			newSnapshotName := drivers.GetSnapshotVolumeName(inst.Name(), snapName)
			var volumeSnapExpiryDate time.Time
			if rootVol.Snapshots[i].ExpiresAt != nil {
				volumeSnapExpiryDate = *rootVol.Snapshots[i].ExpiresAt
			}

			newSnapshotStorageName := project.Instance(inst.Project().Name, newSnapshotName)
			snapVol := b.GetNewVolume(volType, contentType, newSnapshotStorageName, rootVol.Snapshots[i].Config)

			// Validate config and create database entry for new storage volume.
			err = VolumeDBCreate(b, inst.Project().Name, newSnapshotName, rootVol.Snapshots[i].Description, vol.Type(), true, snapVol.Config(), rootVol.Snapshots[i].CreatedAt, volumeSnapExpiryDate, vol.ContentType(), false, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, newSnapshotName, vol.Type()) })

			targetSnapshots = append(targetSnapshots, snapVol)
		}

		// Generate the effective root device volume for instance.
		err = b.applyInstanceRootDiskOverrides(inst, &vol)
		if err != nil {
			return err
		}

		// Get the src volume name on storage.
		srcVolStorageName := project.Instance(src.Project().Name, src.Name())
		srcVol := b.GetVolume(volType, contentType, srcVolStorageName, rootVol.Config)

		// Set the parent volume's UUID.
		if b.driver.Info().PopulateParentVolumeUUID {
			parentUUID, err := b.getParentVolumeUUID(srcVol, src.Project().Name)
			if err != nil {
				return err
			}

			srcVol.SetParentUUID(parentUUID)
		}

		volCopy := drivers.NewVolumeCopy(vol, targetSnapshots...)
		srcVolCopy := drivers.NewVolumeCopy(srcVol, sourceSnapshots...)

		err = b.driver.CreateVolumeFromCopy(volCopy, srcVolCopy, allowInconsistent, progressReporter)
		if err != nil {
			return err
		}

		// Delete newly copied storage volumes if a subsequent check fails (before VolumeDBDelete runs).
		revert.Add(func() {
			for _, snapVol := range slices.Backward(targetSnapshots) {
				if b.driver.Info().PopulateParentVolumeUUID {
					snapVol.SetParentUUID(vol.Config()["volatile.uuid"])
				}

				_ = b.driver.DeleteVolumeSnapshot(snapVol, progressReporter)
			}

			_ = b.driver.DeleteVolume(vol, progressReporter)
		})

		// Strip disallowed entries from copied data (cross-pool copies are checked in CreateInstanceFromMigration).
		err = b.stripVolumeMetadata(vol, progressReporter)
		if err != nil {
			return err
		}

		err = b.stripSnapshotVolumesMetadata(vol, targetSnapshots, snapshotNames, progressReporter)
		if err != nil {
			return err
		}
	} else {
		// We are copying volumes between storage pools so use migration system as it will
		// be able to negotiate a common transfer method between pool types.
		l.Debug("CreateInstanceFromCopy cross-pool mode detected")

		// Negotiate the migration type to use.
		offeredTypes := srcPool.MigrationTypes(contentType, false, snapshots)
		offerHeader := migration.TypesToHeader(offeredTypes...)
		migrationTypes, err := migration.MatchTypes(offerHeader, FallbackMigrationType(contentType), b.MigrationTypes(contentType, false, snapshots))
		if err != nil {
			return fmt.Errorf("Failed negotiating copy migration type: %w", err)
		}

		var srcVolumeSize int64

		// For VMs, get source volume size so that target can create the volume the same size.
		if src.Type() == instancetype.VM {
			srcVolumeSize, err = InstanceDiskBlockSize(srcPool, src, progressReporter)
			if err != nil {
				return fmt.Errorf("Failed getting source disk size: %w", err)
			}
		}

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Run sender and receiver in separate go routines to prevent deadlocks.
		g, ctx := errgroup.WithContext(ctx)

		// Use in-memory pipe pair to simulate a connection between the sender and receiver.
		// Use context from error group so that if either side fails the pipes are closed.
		aEnd, bEnd := memorypipe.NewPipePair(ctx)

		// Start each side of the migration concurrently and collect any errors.
		g.Go(func() error {
			return srcPool.MigrateInstance(ctx, src, aEnd, &migration.VolumeSourceArgs{
				IndexHeaderVersion: migration.IndexHeaderVersion,
				Name:               src.Name(),
				Snapshots:          snapshotNames,
				MigrationType:      migrationTypes[0],
				TrackProgress:      true, // Do use a progress tracker on sender.
				AllowInconsistent:  allowInconsistent,
				VolumeOnly:         !snapshots,
				Info:               &migration.Info{Config: srcConfig},
			}, progressReporter)
		})

		g.Go(func() error {
			return b.CreateInstanceFromMigration(ctx, inst, bEnd, migration.VolumeTargetArgs{
				IndexHeaderVersion: migration.IndexHeaderVersion,
				Name:               inst.Name(),
				Snapshots:          snapshotNames,
				MigrationType:      migrationTypes[0],
				VolumeSize:         srcVolumeSize, // Block size setting override.
				TrackProgress:      false,         // Do not use a progress tracker on receiver.
				VolumeOnly:         !snapshots,
			}, progressReporter)
		})

		err = g.Wait()
		if err != nil {
			return fmt.Errorf("Create instance volume from copy failed: %w", err)
		}
	}

	// Setup the symlinks.
	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name())
		_ = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
	})

	if len(snapshotNames) > 0 {
		err = b.ensureInstanceSnapshotSymlink(inst.Type(), inst.Project().Name, inst.Name())
		if err != nil {
			return err
		}
	}

	revert.Success()
	return nil
}

// RefreshCustomVolume refreshes custom volumes (and optionally snapshots) during the custom volume copy operations.
// Snapshots that are not present in the source but are in the destination are removed from the
// destination if snapshots are included in the synchronization.
func (b *lxdBackend) RefreshCustomVolume(ctx context.Context, projectName, srcProjectName, volName, desc string, config map[string]string, srcPoolName, srcVolName string, snapshots bool, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "srcProjectName": srcProjectName, "volName": volName, "desc": desc, "config": config, "srcPoolName": srcPoolName, "srcVolName": srcVolName, "snapshots": snapshots})
	l.Debug("RefreshCustomVolume started")
	defer l.Debug("RefreshCustomVolume finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if srcProjectName == "" {
		srcProjectName = projectName
	}

	// Setup the source pool backend instance.
	var srcPool Pool
	if b.name == srcPoolName {
		srcPool = b // Source and target are in the same pool so share pool var.
	} else {
		// Source is in a different pool to target, so load the pool.
		srcPool, err = LoadByName(b.state, srcPoolName)
		if err != nil {
			return err
		}
	}

	// Check source volume exists and is custom type, and get its config including all of the snapshots.
	srcConfig, err := srcPool.GenerateCustomVolumeBackupConfig(srcProjectName, srcVolName, true, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating refresh config of volume %q in pool %q and project %q: %w", srcVolName, srcPoolName, srcProjectName, err)
	}

	customVol, err := srcConfig.CustomVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the custom volume: %w", err)
	}

	contentDBType, err := cluster.StoragePoolVolumeContentTypeFromName(customVol.ContentType)
	if err != nil {
		return err
	}

	// Get the source volume's content type.
	contentType := VolumeDBContentTypeToContentType(contentDBType)

	if contentType != drivers.ContentTypeFS && contentType != drivers.ContentTypeBlock {
		return fmt.Errorf("Volume of content type %q cannot be refreshed", contentType)
	}

	storagePoolSupported := slices.Contains(b.Driver().Info().VolumeTypes, drivers.VolumeTypeCustom)

	if !storagePoolSupported {
		return errors.New("Storage pool does not support custom volume type")
	}

	// Use the information from the backup config to create a list of all the source volume's snapshots.
	// This way we don't have to retrieve them separately from the database.
	sourceSnapshots := make([]drivers.Volume, 0, len(customVol.Snapshots))
	for i, sourceSnap := range customVol.Snapshots {
		if sourceSnap == nil {
			return fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
		}

		snapshotName := drivers.GetSnapshotVolumeName(customVol.Name, sourceSnap.Name)
		snapshotStorageName := project.StorageVolume(srcProjectName, snapshotName)
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(drivers.VolumeTypeCustom, contentType, snapshotStorageName, sourceSnap.Config))
	}

	// Unset the snapshots in the backup config if not requested by the caller.
	// Those were only required to create the list of source volume snapshots.
	if !snapshots {
		customVol.Snapshots = nil
	}

	revert := revert.New()
	defer revert.Fail()

	// Load the target volume from database.
	dbVol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeType(customVol.Type))
	if err != nil {
		return err
	}

	// A refresh writes into the existing volume, which only works when both sides agree on its content type.
	if dbVol.ContentType != customVol.ContentType {
		return api.StatusErrorf(http.StatusBadRequest, "Custom volume %q has content type %q on the target but %q on the source", volName, dbVol.ContentType, customVol.ContentType)
	}

	// The refresh writes the volume, and the bitmaps persisted at the last stop do not record its writes.
	err = b.deleteRefreshedVolumeBitmaps(projectName, dbVol)
	if err != nil {
		return err
	}

	// Only send the snapshots that the target needs when refreshing.
	// There is currently no recorded creation timestamp, so we can only detect changes based on name.
	var snapshotNames []string
	if snapshots {
		// Compare snapshots.
		sourceSnapshotComparable := make([]ComparableSnapshot, 0, len(customVol.Snapshots))
		for i, sourceSnap := range customVol.Snapshots {
			if sourceSnap == nil {
				return fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
			}

			sourceSnapshotComparable = append(sourceSnapshotComparable, ComparableSnapshot{
				Name:         sourceSnap.Name,
				CreationDate: sourceSnap.CreatedAt,
			})
		}

		// Get a list of already existing snapshots on the target volume.
		targetSnaps, err := VolumeDBSnapshotsGet(b, projectName, dbVol.Name, drivers.VolumeTypeCustom)
		if err != nil {
			return err
		}

		targetSnapshotsComparable := make([]ComparableSnapshot, 0, len(targetSnaps))
		for _, targetSnap := range targetSnaps {
			_, targetSnapName, _ := api.GetParentAndSnapshotName(targetSnap.Name)

			targetSnapshotsComparable = append(targetSnapshotsComparable, ComparableSnapshot{
				Name:         targetSnapName,
				CreationDate: targetSnap.CreationDate,
			})
		}

		syncSourceSnapshotIndexes, deleteTargetSnapshotIndexes := CompareSnapshots(sourceSnapshotComparable, targetSnapshotsComparable)

		// Delete extra snapshots first.
		for _, deleteTargetSnapIndex := range deleteTargetSnapshotIndexes {
			err = b.DeleteCustomVolumeSnapshot(ctx, projectName, targetSnaps[deleteTargetSnapIndex].Name, progressReporter)
			if err != nil {
				return err
			}
		}

		// Ensure that only the requested snapshots are included in the source config.
		allSnapshots := customVol.Snapshots
		customVol.Snapshots = make([]*api.StorageVolumeSnapshot, 0, len(syncSourceSnapshotIndexes))
		for _, syncSourceSnapIndex := range syncSourceSnapshotIndexes {
			snapshotNames = append(snapshotNames, allSnapshots[syncSourceSnapIndex].Name)
			customVol.Snapshots = append(customVol.Snapshots, allSnapshots[syncSourceSnapIndex])
		}
	}

	volStorageName := project.StorageVolume(projectName, dbVol.Name)
	vol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, dbVol.Config)

	// Get the src volume name on storage.
	srcVolStorageName := project.StorageVolume(srcProjectName, customVol.Name)
	srcVol := srcPool.GetVolume(drivers.VolumeTypeCustom, contentType, srcVolStorageName, customVol.Config)

	if srcPool == b {
		l.Debug("RefreshCustomVolume same-pool mode detected")

		// Only refresh the snapshots that the target needs.
		srcSnapVols := make([]string, 0, len(customVol.Snapshots))
		for i, srcSnap := range customVol.Snapshots {
			if srcSnap == nil {
				return fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
			}

			newSnapshotName := drivers.GetSnapshotVolumeName(dbVol.Name, srcSnap.Name)
			snapExpiryDate := time.Time{}
			if srcSnap.ExpiresAt != nil {
				snapExpiryDate = *srcSnap.ExpiresAt
			}

			// Generate source snapshot volumes list.
			targetSnapVolStorageName := project.StorageVolume(projectName, newSnapshotName)
			targetSnapVol := b.GetNewVolume(drivers.VolumeTypeCustom, contentType, targetSnapVolStorageName, srcSnap.Config)

			// Validate config and create database entry for new storage volume from source volume config.
			err = VolumeDBCreate(b, projectName, newSnapshotName, srcSnap.Description, drivers.VolumeTypeCustom, true, targetSnapVol.Config(), srcSnap.CreatedAt, snapExpiryDate, contentType, false, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, projectName, newSnapshotName, vol.Type()) })

			// Extend the list of snapshots that require refresh.
			srcSnapVols = append(srcSnapVols, srcSnap.Name)
		}

		// Reload the final target volume's snapshots.
		// Some snapshots might have been removed from the target volume if they aren't anymore present on the source volume.
		// Other snapshots might require a refresh if they have been deleted from the target volume in the meantime.
		// Get the snapshots directly from the database to ensure they are in the right order.
		targetSnaps, err := VolumeDBSnapshotsGet(b, projectName, dbVol.Name, drivers.VolumeTypeCustom)
		if err != nil {
			return err
		}

		targetSnapshots := make([]drivers.Volume, 0, len(targetSnaps))
		for _, targetSnap := range targetSnaps {
			snapshotStorageName := project.StorageVolume(projectName, targetSnap.Name)
			targetSnapshots = append(targetSnapshots, b.GetVolume(drivers.VolumeTypeCustom, contentType, snapshotStorageName, targetSnap.Config))
		}

		volCopy := drivers.NewVolumeCopy(vol, targetSnapshots...)
		srcVolCopy := drivers.NewVolumeCopy(srcVol, sourceSnapshots...)

		err = b.driver.RefreshVolume(volCopy, srcVolCopy, srcSnapVols, false, progressReporter)
		if err != nil {
			return err
		}
	} else {
		l.Debug("RefreshCustomVolume cross-pool mode detected")

		// Negotiate the migration type to use.
		offeredTypes := srcPool.MigrationTypes(contentType, true, snapshots)
		offerHeader := migration.TypesToHeader(offeredTypes...)
		migrationTypes, err := migration.MatchTypes(offerHeader, FallbackMigrationType(contentType), b.MigrationTypes(contentType, true, snapshots))
		if err != nil {
			return fmt.Errorf("Failed negotiating copy migration type: %w", err)
		}

		var volSize int64

		if contentType == drivers.ContentTypeBlock {
			err = srcVol.MountTask(func(_ string, _ ioprogress.ProgressReporter) error {
				srcPoolBackend, ok := srcPool.(*lxdBackend)
				if !ok {
					return errors.New("Pool is not a lxdBackend")
				}

				volDiskPath, err := srcPoolBackend.driver.GetVolumeDiskPath(srcVol)
				if err != nil {
					return err
				}

				volSize, err = block.DiskSizeBytes(volDiskPath)
				if err != nil {
					return err
				}

				return nil
			}, nil)
			if err != nil {
				return err
			}
		}

		ctx, cancel := context.WithCancel(ctx)

		// Use in-memory pipe pair to simulate a connection between the sender and receiver.
		aEnd, bEnd := memorypipe.NewPipePair(ctx)

		// Run sender and receiver in separate go routines to prevent deadlocks.
		aEndErrCh := make(chan error, 1)
		bEndErrCh := make(chan error, 1)
		go func() {
			err := srcPool.MigrateCustomVolume(srcProjectName, aEnd, &migration.VolumeSourceArgs{
				IndexHeaderVersion: migration.IndexHeaderVersion,
				Name:               customVol.Name,
				Snapshots:          snapshotNames,
				MigrationType:      migrationTypes[0],
				TrackProgress:      true, // Do use a progress tracker on sender.
				ContentType:        string(contentType),
				Info:               &migration.Info{Config: srcConfig},
			}, progressReporter)

			if err != nil {
				cancel()
			}

			aEndErrCh <- err
		}()

		go func() {
			err := b.CreateCustomVolumeFromMigration(ctx, projectName, bEnd, migration.VolumeTargetArgs{
				IndexHeaderVersion: migration.IndexHeaderVersion,
				Name:               dbVol.Name,
				Description:        desc,
				Config:             config,
				Snapshots:          snapshotNames,
				MigrationType:      migrationTypes[0],
				TrackProgress:      false, // Do not use a progress tracker on receiver.
				ContentType:        string(contentType),
				VolumeSize:         volSize, // Block size setting override.
				Refresh:            true,
			}, progressReporter)

			if err != nil {
				cancel()
			}

			bEndErrCh <- err
		}()

		// Capture errors from the sender and receiver from their result channels.
		errs := []error{}
		aEndErr := <-aEndErrCh
		if aEndErr != nil {
			_ = aEnd.Close()
			errs = append(errs, aEndErr)
		}

		bEndErr := <-bEndErrCh
		if bEndErr != nil {
			errs = append(errs, bEndErr)
		}

		cancel()

		if len(errs) > 0 {
			return fmt.Errorf("Refresh custom volume from copy failed: %v", errs)
		}
	}

	revert.Success()
	return nil
}

// RefreshInstance synchronises one instance's volume (and optionally snapshots) over another.
// Snapshots that are not present in the source but are in the destination are removed from the
// destination if snapshots are included in the synchronisation. An empty srcSnapshots argument
// indicates a volume-only refresh.
func (b *lxdBackend) RefreshInstance(ctx context.Context, inst instance.Instance, src instance.Instance, srcSnapshots []instance.Instance, allowInconsistent bool, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "src": src.Name(), "srcSnapshots": len(srcSnapshots)})
	l.Debug("RefreshInstance started")
	defer l.Debug("RefreshInstance finished")

	// This indicates whether or not it's a volume-only refresh.
	snapshots := len(srcSnapshots) > 0

	if inst.Type() != src.Type() {
		return errors.New("Instance types must match")
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	err = b.applyInstanceRootDiskInitialValues(inst, vol.Config())
	if err != nil {
		return err
	}

	// Get the source storage pool.
	srcPool, err := LoadByInstance(b.state, src)
	if err != nil {
		return err
	}

	srcPoolBackend, ok := srcPool.(*lxdBackend)
	if !ok {
		return errors.New("Source pool is not a lxdBackend")
	}

	volSrcConfig, err := srcPool.GenerateInstanceCustomVolumeBackupConfig(src, nil, true, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating instance custom volume refresh config: %w", err)
	}

	// Check source volume exists, and get its config including all of the snapshots.
	srcConfig, err := srcPool.GenerateInstanceBackupConfig(src, true, volSrcConfig, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating instance refresh config: %w", err)
	}

	rootVol, err := srcConfig.RootVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the root volume: %w", err)
	}

	// Ensure that only the requested snapshots are included in the source config.
	allSnapshots := rootVol.Snapshots
	sourceSnapshots := make([]drivers.Volume, 0, len(rootVol.Snapshots))
	rootVol.Snapshots = make([]*api.StorageVolumeSnapshot, 0, len(srcSnapshots))
	for i := range allSnapshots {
		snapshotName := drivers.GetSnapshotVolumeName(src.Name(), allSnapshots[i].Name)
		snapshotStorageName := project.Instance(src.Project().Name, snapshotName)

		// Use the information from the backup config to create a list of all the source volume's snapshots.
		// This way we don't have to retrieve them separately from the database.
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, allSnapshots[i].Config))

		found := false
		for _, srcSnapshot := range srcSnapshots {
			_, srcSnapshotName, _ := api.GetParentAndSnapshotName(srcSnapshot.Name())
			if srcSnapshotName == allSnapshots[i].Name {
				found = true
				break
			}
		}

		if found {
			rootVol.Snapshots = append(rootVol.Snapshots, allSnapshots[i])
		}
	}

	// Unset the snapshots in the backup config if not requested by the caller.
	// Those were only required to create the list of source volume snapshots.
	if !snapshots {
		srcConfig.Snapshots = nil
		rootVol.Snapshots = nil
	}

	// Get source volume construct.
	srcVolStorageName := project.Instance(src.Project().Name, src.Name())
	srcVol := b.GetVolume(volType, contentType, srcVolStorageName, rootVol.Config)

	// Get source snapshot volume constructs.
	snapshotNames := make([]string, 0, len(rootVol.Snapshots))
	for i := range rootVol.Snapshots {
		if rootVol.Snapshots[i] == nil {
			return fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
		}

		snapshotNames = append(snapshotNames, rootVol.Snapshots[i].Name)
	}

	revert := revert.New()
	defer revert.Fail()

	// Some driver backing stores require that running instances be frozen during copy.
	if !src.IsSnapshot() && srcPoolBackend.driver.Info().RunningCopyFreeze && src.IsRunning() && !src.IsFrozen() && !allowInconsistent {
		b.logger.Info("Freezing instance for consistent refresh")
		err = src.Freeze(ctx)
		if err != nil {
			return err
		}

		defer func() { _ = src.Unfreeze(ctx) }()

		// Attempt to sync the filesystem.
		err = filesystem.SyncFS(src.Path())
		if err != nil {
			l.Warn("Failed flushing writes to instance volume", logger.Ctx{"err": err})
		}
	}

	if b.Name() == srcPool.Name() {
		l.Debug("RefreshInstance same-pool mode detected")

		// Create database entries for new storage volume snapshots.
		for i := range rootVol.Snapshots {
			if rootVol.Snapshots[i] == nil {
				return fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
			}

			newSnapshotName := drivers.GetSnapshotVolumeName(inst.Name(), rootVol.Snapshots[i].Name)

			var volumeSnapExpiryDate time.Time
			if rootVol.Snapshots[i].ExpiresAt != nil {
				volumeSnapExpiryDate = *rootVol.Snapshots[i].ExpiresAt
			}

			// Create a new snapshot volume with its own config and UUID.
			snapVol := b.GetNewVolume(volType, contentType, newSnapshotName, rootVol.Snapshots[i].Config)

			// Validate config and create database entry for new storage volume.
			err = VolumeDBCreate(b, inst.Project().Name, newSnapshotName, rootVol.Snapshots[i].Description, volType, true, snapVol.Config(), rootVol.Snapshots[i].CreatedAt, volumeSnapExpiryDate, contentType, false, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, newSnapshotName, volType) })
		}

		// Get all of the target instance's snapshots.
		// Afterwards load the volume from the snapshot to ensure the right ordering.
		instSnapshots, err := inst.Snapshots()
		if err != nil {
			return err
		}

		targetSnapshots := make([]drivers.Volume, 0, len(instSnapshots))
		for _, instSnapshot := range instSnapshots {
			snap, err := VolumeDBGet(b, inst.Project().Name, instSnapshot.Name(), volType)
			if err != nil {
				return err
			}

			snapshotStorageName := project.Instance(inst.Project().Name, snap.Name)
			targetSnapshots = append(targetSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, snap.Config))
		}

		// Track which target snapshots do not yet exist on storage so revert only removes snapshots
		// created by this refresh, never pre-existing ones.
		newSnapshots := make([]drivers.Volume, 0, len(snapshotNames))
		for _, snapVol := range targetSnapshots {
			_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
			if !slices.Contains(snapshotNames, snapName) {
				continue
			}

			if b.driver.Info().PopulateParentVolumeUUID {
				snapVol.SetParentUUID(vol.Config()["volatile.uuid"])
			}

			exists, err := b.driver.HasVolume(snapVol)
			if err != nil {
				return err
			}

			if !exists {
				newSnapshots = append(newSnapshots, snapVol)
			}
		}

		volCopy := drivers.NewVolumeCopy(vol, targetSnapshots...)
		srcVolCopy := drivers.NewVolumeCopy(srcVol, sourceSnapshots...)

		// A failed refresh cannot be reverted, so strip whatever it left behind in the instance volume.
		revert.Add(func() {
			err := b.stripVolumeMetadata(vol, progressReporter)
			if err != nil {
				l.Warn("Failed stripping instance metadata after failed refresh", logger.Ctx{"err": err})
			}
		})

		err = b.driver.RefreshVolume(volCopy, srcVolCopy, snapshotNames, allowInconsistent, progressReporter)
		if err != nil {
			return err
		}

		// Delete snapshot volumes created by this refresh if a subsequent check fails so they are not left orphaned.
		for _, snapVol := range newSnapshots {
			snapVolCopy := snapVol
			revert.Add(func() { _ = b.driver.DeleteVolumeSnapshot(snapVolCopy, progressReporter) })
		}

		// Strip disallowed entries from refreshed data (cross-pool refreshes are checked in CreateInstanceFromMigration).
		err = b.stripVolumeMetadata(vol, progressReporter)
		if err != nil {
			return err
		}

		err = b.stripSnapshotVolumesMetadata(vol, targetSnapshots, snapshotNames, progressReporter)
		if err != nil {
			return err
		}
	} else {
		// We are copying volumes between storage pools so use migration system as it will
		// be able to negotiate a common transfer method between pool types.
		l.Debug("RefreshInstance cross-pool mode detected")

		// Negotiate the migration type to use.
		offeredTypes := srcPool.MigrationTypes(contentType, true, snapshots)
		offerHeader := migration.TypesToHeader(offeredTypes...)
		migrationTypes, err := migration.MatchTypes(offerHeader, FallbackMigrationType(contentType), b.MigrationTypes(contentType, true, snapshots))
		if err != nil {
			return fmt.Errorf("Failed negotiating copy migration type: %w", err)
		}

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Run sender and receiver in separate go routines to prevent deadlocks.
		g, ctx := errgroup.WithContext(ctx)

		// Use in-memory pipe pair to simulate a connection between the sender and receiver.
		// Use context from error group so that if either side fails the pipes are closed.
		aEnd, bEnd := memorypipe.NewPipePair(ctx)

		// Start each side of the migration concurrently and collect any errors.
		g.Go(func() error {
			return srcPool.MigrateInstance(ctx, src, aEnd, &migration.VolumeSourceArgs{
				IndexHeaderVersion: migration.IndexHeaderVersion,
				Name:               src.Name(),
				Snapshots:          snapshotNames,
				MigrationType:      migrationTypes[0],
				TrackProgress:      true, // Do use a progress tracker on sender.
				AllowInconsistent:  allowInconsistent,
				Refresh:            true, // Indicate to sender to use incremental streams.
				Info:               &migration.Info{Config: srcConfig},
				VolumeOnly:         !snapshots,
			}, progressReporter)
		})

		g.Go(func() error {
			return b.CreateInstanceFromMigration(ctx, inst, bEnd, migration.VolumeTargetArgs{
				IndexHeaderVersion: migration.IndexHeaderVersion,
				Name:               inst.Name(),
				Snapshots:          snapshotNames,
				MigrationType:      migrationTypes[0],
				Refresh:            true,  // Indicate to receiver volume should exist.
				TrackProgress:      false, // Do not use a progress tracker on receiver.
				VolumeOnly:         !snapshots,
			}, progressReporter)
		})

		err = g.Wait()
		if err != nil {
			return fmt.Errorf("Create instance volume from copy failed: %w", err)
		}
	}

	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return err
	}

	// Align target root volume config with source after a successful refresh while preserving immutable target values.
	newConfig := rootVol.Config
	instanceVolumeConfigPolicy.Apply(newConfig, dbVol.Config)

	err = b.UpdateInstance(ctx, inst, dbVol.Description, newConfig, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed applying refresh source root volume config: %w", err)
	}

	err = inst.DeferTemplateApply(instance.TemplateTriggerCopy)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// imageFiller returns a function that can be used as a filler function with CreateVolume().
// The function returned will unpack the specified image archive into the specified mount path
// provided, and for VM images, a raw root block path is required to unpack the qcow2 image into.
func (b *lxdBackend) imageFiller(fingerprint string, progressReporter ioprogress.ProgressReporter, projectName string) func(vol drivers.Volume, rootBlockPath string, allowUnsafeResize bool) (int64, error) {
	return func(vol drivers.Volume, rootBlockPath string, allowUnsafeResize bool) (int64, error) {
		var progressHandler ioprogress.ProgressHandler
		if progressReporter != nil {
			// No operation is passed when this function is called as part of pre-migration setup.
			// If an operation is passed, pass a progress handler to ImageUnpack.
			// A progress handler is passed rather than a progress tracker so that the tracker does not need to be
			// modified by the general archive functions that ImageUnpack calls out to.
			// Those general archive functions don't know what description to apply to the progress data, so instead
			// wrap the progress handler here and prepend the description.
			opHandler := progressReporter.ProgressHandler("create_instance_from_image_unpack")
			progressHandler = func(data ioprogress.ProgressData) {
				data.Text = "Unpacking image: " + data.Text
				opHandler(data)
			}
		}

		imageFile := filepath.Join(b.state.ImagesStoragePath(projectName), fingerprint)
		return ImageUnpack(b.state, projectName, imageFile, vol, rootBlockPath, allowUnsafeResize, progressHandler)
	}
}

// isoFiller returns a function that can be used as a filler function with CreateVolume().
// The function returned will copy the ISO content into the specified mount path
// provided.
func (b *lxdBackend) isoFiller(data io.Reader) func(vol drivers.Volume, rootBlockPath string, allowUnsafeResize bool) (int64, error) {
	return func(_ drivers.Volume, rootBlockPath string, _ bool) (int64, error) {
		f, err := os.OpenFile(rootBlockPath, os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return -1, err
		}

		defer func() { _ = f.Close() }()

		return io.Copy(f, data)
	}
}

// imageConversionFiller returns a function that converts an image from the given path to the instance's volume.
// Function returns the unpacked image size on success. Otherwise, it returns -1 for size and an error.
func (b *lxdBackend) imageConversionFiller(imgPath string, imgFormat string, progressReporter ioprogress.ProgressReporter) func(vol drivers.Volume, rootBlockPath string, allowUnsafeResize bool) (sizeInBytes int64, err error) {
	return func(vol drivers.Volume, _ string, _ bool) (int64, error) {
		diskPath, err := b.driver.GetVolumeDiskPath(vol)
		if err != nil {
			return -1, fmt.Errorf("Failed getting instance volume disk path: %v", err)
		}

		// Ensure conversion supports the uploaded image format.
		supportedImageFormats := []string{"qcow", "qcow2", "raw", "vdi", "vhdx", "vmdk"}
		if !slices.Contains(supportedImageFormats, imgFormat) {
			return -1, fmt.Errorf("Unsupported image format %q, allowed formats are [%s]", imgFormat, strings.Join(supportedImageFormats, ", "))
		}

		// Setup the progress tracker.
		var tracker *ioprogress.ProgressTracker
		if progressReporter != nil {
			description := "Converting image format from " + imgFormat + " to raw"
			tracker = ioprogress.NewProgressTracker(ioprogress.WithDescriptiveProgressReporter("format", description, progressReporter))
		}

		// Convert uploaded image from backups directory into RAW format on the instance volume.
		cmd := []string{
			// Run with low priority to reduce CPU impact on other processes.
			"nice", "-n19",
			"qemu-img", "convert", "-p", "-f", imgFormat, "-O", "raw", imgPath, diskPath, "-t", "writeback",
		}

		// Check for Direct I/O support.
		from, err := os.OpenFile(imgPath, unix.O_DIRECT|unix.O_RDONLY, 0)
		if err == nil {
			cmd = append(cmd, "-T", "none")
			_ = from.Close()
		}

		to, err := os.OpenFile(diskPath, unix.O_DIRECT|unix.O_WRONLY, 0)
		if err == nil {
			cmd = append(cmd, "-t", "none")
			_ = to.Close()
		}

		b.logger.Debug("Image conversion started", logger.Ctx{"from": imgFormat, "to": "raw"})
		defer b.logger.Debug("Image conversion finished", logger.Ctx{"from": imgFormat, "to": "raw"})

		out, err := apparmor.QemuImg(b.state.OS, cmd, imgPath, diskPath, tracker)
		if err != nil {
			b.logger.Debug("Image conversion failed", logger.Ctx{"error": out})
			return -1, fmt.Errorf("qemu-img convert: failed converting image from %q to %q format: %v", imgFormat, "raw", err)
		}

		// Remove the image after the conversion to free up the space as soon as possible.
		err = os.Remove(imgPath)
		if err != nil {
			return -1, err
		}

		// Convert volume size to bytes.
		volSizeBytes, err := units.ParseByteSizeString(vol.ConfigSize())
		if err != nil {
			return -1, err
		}

		return volSizeBytes, nil
	}
}

// recvVolumeFiller returns a function that receives the instance's volume.
// Function returns the volume size on success. Otherwise, it returns -1 for size and an error.
func (b *lxdBackend) recvVolumeFiller(conn io.ReadWriteCloser, contentType drivers.ContentType, args migration.VolumeTargetArgs, progressReporter ioprogress.ProgressReporter) func(vol drivers.Volume, rootBlockPath string, allowUnsafeResize bool) (sizeInBytes int64, err error) {
	return func(vol drivers.Volume, rootBlockPath string, _ bool) (int64, error) {
		if contentType == drivers.ContentTypeFS {
			// Receive filesystem.
			err := b.recvFS(vol.MountPath(), vol.Name(), conn, args, progressReporter)
			if err != nil {
				return -1, err
			}
		} else {
			// Receive block volume.
			to, err := os.OpenFile(rootBlockPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
			if err != nil {
				return -1, fmt.Errorf("Error opening file for writing %q: %w", rootBlockPath, err)
			}

			defer func() { _ = to.Close() }()

			err = b.recvBlockVol(to, vol.Name(), conn, args, progressReporter)
			if err != nil {
				return -1, err
			}
		}

		// Convert volume size to bytes.
		volSizeBytes, err := units.ParseByteSizeString(vol.ConfigSize())
		if err != nil {
			return -1, err
		}

		return volSizeBytes, nil
	}
}

func (b *lxdBackend) recvBlockVol(toFile *os.File, volName string, conn io.ReadWriteCloser, args migration.VolumeTargetArgs, progressReporter ioprogress.ProgressReporter) error {
	b.logger.Debug("Receive block volume started", logger.Ctx{"volName": volName})
	defer b.logger.Debug("Receive block volume finished", logger.Ctx{"volName": volName})

	fromPipe := io.ReadCloser(conn)
	if args.TrackProgress {
		fromPipe = ioprogress.NewProgressReader(conn, ioprogress.WithDescriptiveProgressReporter("block", "Transferring instance", progressReporter))
	}

	_, err := io.Copy(toFile, fromPipe)
	if err != nil {
		return fmt.Errorf("Error copying from migration connection to %q: %w", toFile.Name(), err)
	}

	// Reset the file's read pointer to the beginning, otherwise we cannot read the tar's header.
	_, err = toFile.Seek(0, io.SeekStart)
	if err != nil {
		return err
	}

	// Ensure that the received file is not a tarball, which is also the case for OVA format.
	_, err = tar.NewReader(toFile).Next()
	if err == nil {
		return errors.New("Instance cannot be imported from a tar archive or OVA file")
	}

	return toFile.Close()
}

func (b *lxdBackend) recvFS(path string, volName string, conn io.ReadWriteCloser, args migration.VolumeTargetArgs, progressReporter ioprogress.ProgressReporter) error {
	b.logger.Debug("Receiving filesystem volume started", logger.Ctx{"volName": volName, "path": path, "features": args.MigrationType.Features})
	defer b.logger.Debug("Receiving filesystem volume stopped", logger.Ctx{"volName": volName, "path": path})

	var wrapper ioprogress.ReaderWrapper
	if args.TrackProgress {
		wrapper = ioprogress.NewProgressReaderWrapper(ioprogress.WithDescriptiveProgressReporter("fs", "Transferring instance", progressReporter))
	}

	err := rsync.Recv(shared.AddSlash(path), conn, wrapper, args.MigrationType.Features)
	if err != nil {
		return err
	}

	return filesystem.SanitizeReceivedVolume(path, true, false)
}

// CreateInstanceFromImage creates a new volume for an instance populated with the image requested.
// On failure caller is expected to call DeleteInstance() to clean up.
func (b *lxdBackend) CreateInstanceFromImage(ctx context.Context, inst instance.Instance, fingerprint string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("CreateInstanceFromImage started")
	defer l.Debug("CreateInstanceFromImage finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	revert := revert.New()
	defer revert.Fail()

	volumeConfig := make(map[string]string)
	err = b.applyInstanceRootDiskInitialValues(inst, volumeConfig)
	if err != nil {
		return err
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetNewVolume(volType, contentType, volStorageName, volumeConfig)

	// Set the parent volume UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, inst.Project().Name)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), "", volType, false, vol.Config(), inst.CreationDate(), time.Time{}, contentType, true, false)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	// Leave reverting on failure to caller, they are expected to call DeleteInstance().

	volFiller := drivers.VolumeFiller{
		Fingerprint: fingerprint,
		Fill:        b.imageFiller(fingerprint, progressReporter, inst.Project().Name),
	}

	// Ensure the required image variant exists; nil means fall back to slow-unpack.
	imgVol, err := b.EnsureImage(ctx, fingerprint, inst.Project().Name, inst, progressReporter)
	if err != nil {
		return err
	}

	// Clone from the cached image volume when one was prepared; otherwise
	// fall back to unpacking the image directly into the instance volume.
	if imgVol != nil {
		// Work out what size the image volume should be as if we were creating from scratch.
		// This takes into account the existing volume's "volatile.rootfs.size" setting if set so
		// as to avoid trying to shrink a larger image volume back to the default size when it is
		// allowed to be larger than the default as the pool doesn't specify a volume.size.
		newVolSize, err := vol.ConfigSizeFromSource(*imgVol)
		if err != nil {
			return err
		}

		vol.SetConfigSize(newVolSize)

		err = b.driver.CreateVolumeFromCopy(drivers.NewVolumeCopy(vol), drivers.NewVolumeCopy(*imgVol), false, progressReporter)
		if errors.Is(err, drivers.ErrCannotBeShrunk) {
			// Cached image is larger than the requested instance size and
			// cannot be shrunk; slow-unpack a correctly sized volume without
			// disturbing the shared image.
			b.logger.Info("Image volume cannot be shrunk to requested size, falling back to unpack", logger.Ctx{"err": err, "fingerprint": fingerprint})
			err = b.driver.CreateVolume(vol, &volFiller, progressReporter)
		}

		if err != nil {
			return err
		}
	} else {
		err = b.driver.CreateVolume(vol, &volFiller, progressReporter)
		if err != nil {
			return err
		}
	}

	// Strip disallowed entries from data introduced by the image.
	err = b.stripVolumeMetadata(vol, progressReporter)
	if err != nil {
		return err
	}

	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return err
	}

	err = inst.DeferTemplateApply(instance.TemplateTriggerCreate)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// CreateInstanceFromMigration receives an instance being migrated.
// The args.Name and args.Config fields are ignored and, instance properties are used instead.
func (b *lxdBackend) CreateInstanceFromMigration(ctx context.Context, inst instance.Instance, conn io.ReadWriteCloser, args migration.VolumeTargetArgs, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "args": fmt.Sprintf("%+v", args)})
	l.Debug("CreateInstanceFromMigration started")
	defer l.Debug("CreateInstanceFromMigration finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if args.Config != nil {
		return errors.New("Migration VolumeTargetArgs.Config cannot be set for instances")
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Receive index header from source if applicable and respond confirming receipt.
	// This will also communicate the args.Refresh setting back to the source (in case it was changed by the
	// caller if the instance DB record already exists).
	// The devices the target deferred point at volumes that must arrive with the instance, and every volume
	// the source lists must have a device in the instance's effective config here, or a profile on the target
	// lacks it. Checking both against the header reports the problem before the root disk is transferred,
	// instead of after the whole instance has been received.
	// The attached set is only filled when the request asked for the volumes, so an older source is refused
	// whenever there is something to transfer, not only when a target volume happened to be missing.
	// Otherwise a refresh would report success with every custom volume left stale. This sits outside the
	// header callback because a source too old to send any header never reaches the callback at all.
	if len(args.AttachedCustomVolumes) > 0 && args.IndexHeaderVersion < migration.IndexHeaderVersionCustomVolumes {
		return errors.New("The source does not support transferring custom volumes with the instance")
	}

	checkVolumes := func(info *migration.Info) error {
		listed := make(map[string]struct{})
		if info.Config != nil {
			for _, vol := range info.Config.Volumes {
				if vol != nil && vol.Type == string(backupConfig.TypeCustom) {
					listed[vol.Pool+"/"+vol.Name] = struct{}{}
				}
			}
		}

		for volKey := range args.DeferredCustomVolumes {
			_, ok := listed[volKey]
			if !ok {
				// Name the member, as a per member pool holds the volume on one member only.
				if b.state.ServerClustered {
					return fmt.Errorf("Custom volume %q is missing on the target member %q and the source will not transfer it", volKey, b.state.ServerName)
				}

				return fmt.Errorf("Custom volume %q is missing on the target and the source will not transfer it", volKey)
			}
		}

		// Only a sink that receives custom volumes has a device list to check the announcement against. A
		// copy between pools on this server reuses the same header but leaves the custom volumes alone.
		if args.AttachedCustomVolumes == nil {
			return nil
		}

		for volKey := range listed {
			_, ok := args.AttachedCustomVolumes[volKey]
			if !ok {
				return fmt.Errorf("Custom volume %q travels with the instance but no device of the instance or its profiles on the target references it", volKey)
			}
		}

		// A volume another instance here attaches must never be overwritten. Refusing while the header is
		// still being answered leaves the root volume and every custom volume untouched, which a refusal
		// once the transfer has started would not.
		instProject := inst.Project()
		storageProject := project.StorageVolumeProjectFromRecord(&instProject, cluster.StoragePoolVolumeTypeCustom)

		existing := make([]*db.StorageVolume, 0, len(listed))
		for volKey := range listed {
			poolName, volName, _ := strings.Cut(volKey, "/")

			volPool, err := LoadByName(b.state, poolName)
			if err != nil {
				return fmt.Errorf("Failed loading storage pool %q for custom volume %q: %w", poolName, volName, err)
			}

			dbVol, err := VolumeDBGet(volPool, storageProject, volName, drivers.VolumeTypeCustom)
			if err != nil {
				if !response.IsNotFoundError(err) {
					return fmt.Errorf("Failed checking for custom volume %q in pool %q: %w", volName, poolName, err)
				}

				continue
			}

			existing = append(existing, dbVol)
		}

		var users map[string][]db.InstanceArgs
		err := b.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			var err error
			users, err = VolumesUsedBy(ctx, tx, storageProject, existing)
			return err
		})
		if err != nil {
			return fmt.Errorf("Failed finding users of the announced custom volumes: %w", err)
		}

		for volKey, volUsers := range users {
			for _, user := range volUsers {
				if !instance.IsSameLogicalInstance(inst, &user) {
					return fmt.Errorf("Custom volume %q is attached to another instance on the target", volKey)
				}
			}
		}

		return nil
	}

	srcInfo, err := b.migrationIndexHeaderReceive(l, args.IndexHeaderVersion, conn, args.Refresh, checkVolumes)
	if err != nil {
		return err
	}

	// Now that we got the source details, validate against the instance limits.
	_, rootDiskConf, err := api.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
	if err != nil {
		return err
	}

	if rootDiskConf["size"] != "" {
		rootDiskConfBytes, err := units.ParseByteSizeString(rootDiskConf["size"])
		if err != nil {
			return err
		}

		// Compare volume size with configured root size.
		// Add a 4MiB allowed extra to account for round to nearest extent (16k on ZFS, 4MiB on LVM).
		if (rootDiskConfBytes + (4 * 1024 * 1024)) < args.VolumeSize {
			// Convert to IEC format for nicer error.
			rootDiskSize := units.GetByteSizeStringIEC(rootDiskConfBytes, 2)
			migrationSourceSize := units.GetByteSizeStringIEC(args.VolumeSize, 2)
			return fmt.Errorf("Volume size (%s + 4MiB overhead) is less than source disk size (%s)", rootDiskSize, migrationSourceSize)
		}
	}

	var volumeDescription string
	var volumeConfig map[string]string

	// Check if the volume exists in database
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	var rootVol *backupConfig.Volume
	if srcInfo != nil && srcInfo.Config != nil {
		rootVol, err = srcInfo.Config.RootVolume()
		if err != nil {
			return fmt.Errorf("Failed getting the root volume: %w", err)
		}
	}

	// Prefer using existing volume config (to allow mounting existing volume correctly).
	if dbVol != nil {
		volumeConfig = dbVol.Config
		volumeDescription = dbVol.Description
	} else if rootVol != nil {
		volumeConfig = rootVol.Config
		volumeDescription = rootVol.Description
	} else {
		volumeConfig = make(map[string]string)
		volumeDescription = args.Description
	}

	isRemoteClusterMove := args.ClusterMoveSourceName != "" && b.driver.Info().Remote

	// A read-only volume, such as a standby's Ceph mirror, arrives by other means than this
	// transfer, so the pre-filler and the delete on failure are kept off it.
	volumesReadonly := b.ProjectVolumesAreReadonly(inst.Project())

	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	var vol drivers.Volume
	if isRemoteClusterMove || args.Refresh || args.MetadataOnly {
		// In case it's a cluster move don't instantiate a new volume.
		// Instead load the existing volume and config from the database.
		// A metadata-only receive also loads the existing volume, so the record keeps the leader's
		// volatile.uuid.
		vol = b.GetVolume(volType, contentType, volStorageName, volumeConfig)
	} else {
		vol = b.GetNewVolume(volType, contentType, volStorageName, volumeConfig)
	}

	// Ensure storage volume settings are honored when doing migration.
	// This is only done for non-optimized migration because some storage volume settings,
	// in particular block mode, cannot be honored when doing optimized migration.
	if args.MigrationType.FSType == migration.MigrationFSType_RSYNC || args.MigrationType.FSType == migration.MigrationFSType_BLOCK_AND_RSYNC {
		vol.SetHasSource(false)

		err = b.driver.FillVolumeConfig(vol)
		if err != nil {
			return fmt.Errorf("Failed filling volume config: %w", err)
		}
	}

	// Check if the volume exists on storage.
	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	// A metadata-only receive creates the records of a volume Ceph has already mirrored, so the
	// volume must exist. It is also missing when the project is named differently on the two
	// clusters, because the image name includes the project name.
	if args.MetadataOnly && !volExists {
		return fmt.Errorf("Metadata-only migration requires volume %q to already exist on storage pool %q", vol.Name(), b.name)
	}

	// Check for inconsistencies between database and storage before continuing.
	// A volume on storage without a database record is normally an inconsistency. On a metadata-only
	// receive it is expected on the first run, because Ceph mirrored the volume and this receive
	// creates its record, so the error is skipped.
	if dbVol == nil && volExists && !args.MetadataOnly {
		return errors.New("Volume already exists on storage but not in database")
	}

	if dbVol != nil && !volExists {
		return fmt.Errorf("Volume %q exists in database on member %q but not on storage, this may be an orphaned entry from a previous failed migration. Refer to the how-to guide on recovering orphaned volume entries in the documentation", inst.Name(), dbVol.Location)
	}

	// Consistency check for refresh mode.
	// We expect that the args.Refresh setting will have already been set to false by the caller as part of
	// detecting if the instance DB record exists or not. If we get here then something has gone wrong.
	if args.Refresh && !volExists {
		return errors.New("Cannot refresh volume, does not exist on migration target storage")
	}

	revert := revert.New()
	defer revert.Fail()

	if !args.Refresh {
		// An existing volume is normally an error here, or a cluster move whose records already exist.
		// On a metadata-only receive the volume exists and its record does not, so the record is created.
		if volExists && !args.MetadataOnly {
			if !isRemoteClusterMove {
				return errors.New("Cannot create volume, already exists on migration target storage")
			}
		} else {
			// Validate config and create database entry for new storage volume if not refreshing.
			// Strip unsupported config keys (in case the export was made from a different type of storage pool).
			err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), volumeDescription, volType, false, vol.Config(), inst.CreationDate(), time.Time{}, contentType, true, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })
		}
	}

	if args.BeforeCreateSnapshots != nil {
		err = args.BeforeCreateSnapshots(srcInfo)
		if err != nil {
			return err
		}
	}

	if !isRemoteClusterMove {
		for i, snapName := range args.Snapshots {
			newSnapshotName := drivers.GetSnapshotVolumeName(inst.Name(), snapName)
			snapConfig := vol.Config()           // Use parent volume config by default.
			snapDescription := volumeDescription // Use parent volume description by default.
			snapExpiryDate := time.Time{}
			snapCreationDate := time.Time{}

			// If the source snapshot config is available, use that.
			if srcInfo != nil && srcInfo.Config != nil {
				if len(srcInfo.Config.Snapshots) > i && srcInfo.Config.Snapshots[i] != nil && srcInfo.Config.Snapshots[i].Name == snapName {
					// Use instance snapshot's creation date if snap info available.
					snapCreationDate = srcInfo.Config.Snapshots[i].CreatedAt
				}

				if rootVol != nil && len(rootVol.Snapshots) > i && rootVol.Snapshots[i] != nil && rootVol.Snapshots[i].Name == snapName {
					// Check if snapshot volume config is available then use it.
					snapDescription = rootVol.Snapshots[i].Description
					snapConfig = rootVol.Snapshots[i].Config

					if rootVol.Snapshots[i].ExpiresAt != nil {
						snapExpiryDate = *rootVol.Snapshots[i].ExpiresAt
					}

					// Use volume's creation date if available.
					if !rootVol.Snapshots[i].CreatedAt.IsZero() {
						snapCreationDate = rootVol.Snapshots[i].CreatedAt
					}
				}
			}

			// Create a new snapshot volume with its own config and UUID.
			snapVol := b.GetNewVolume(volType, contentType, newSnapshotName, snapConfig)

			// Validate config and create database entry for new storage volume.
			// Strip unsupported config keys (in case the export was made from a different type of storage pool).
			err = VolumeDBCreate(b, inst.Project().Name, newSnapshotName, snapDescription, volType, true, snapVol.Config(), snapCreationDate, snapExpiryDate, contentType, true, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, newSnapshotName, volType) })
		}
	}

	// Generate the effective root device volume for instance.
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	// Override args.Name and args.Config to ensure volume is created based on instance.
	args.Config = vol.Config()
	args.Name = inst.Name()

	projectName := inst.Project().Name

	// If migration header supplies a volume size, then use that as block volume size instead of pool default.
	// This way if the volume being received is larger than the pool default size, the block volume created
	// will still be able to accommodate it.
	if args.VolumeSize > 0 && contentType == drivers.ContentTypeBlock {
		l.Debug("Setting volume size from offer header", logger.Ctx{"size": args.VolumeSize})
		args.Config["size"] = strconv.FormatInt(args.VolumeSize, 10)
	} else if args.Config["size"] != "" {
		l.Debug("Using volume size from root disk config", logger.Ctx{"size": args.Config["size"]})
	}

	var preFiller drivers.VolumeFiller

	if !args.Refresh && !isRemoteClusterMove && !volumesReadonly {
		// If the negotiated migration method is rsync and the instance's base image is
		// already on the host then setup a pre-filler that will unpack the local image
		// to try and speed up the rsync of the incoming volume by avoiding the need to
		// transfer the base image files too.
		if args.MigrationType.FSType == migration.MigrationFSType_RSYNC {
			fingerprint := inst.ExpandedConfig()["volatile.base_image"]
			imageExists := false

			if fingerprint != "" {
				err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
					// Confirm that the image is present in the project.
					_, _, err = tx.GetImage(ctx, fingerprint, cluster.ImageFilter{Project: &projectName})

					return err
				})
				if err != nil && !response.IsNotFoundError(err) {
					return err
				}

				// Make sure that the image is available locally too (not guaranteed in clusters).
				imagePath := filepath.Join(b.state.ImagesStoragePath(inst.Project().Name), fingerprint)
				imageExists = err == nil && shared.PathExists(imagePath)
			}

			if imageExists {
				l.Debug("Using optimised migration from existing image", logger.Ctx{"fingerprint": fingerprint})

				// Populate the volume filler with the fingerprint and image filler
				// function that can be used by the driver to pre-populate the
				// volume with the contents of the image.
				preFiller = drivers.VolumeFiller{
					Fingerprint: fingerprint,
					Fill:        b.imageFiller(fingerprint, progressReporter, inst.Project().Name),
				}

				// Ensure if the image doesn't yet exist on a driver which supports
				// optimized storage, then it gets created first.
				_, err = b.EnsureImage(ctx, preFiller.Fingerprint, inst.Project().Name, inst, progressReporter)
				if err != nil {
					return err
				}
			}
		}
	}

	// Retrieve a list of target volume snapshots.
	// Afterwards load the volume from the snapshot to ensure the right ordering.
	instSnapshots, err := inst.Snapshots()
	if err != nil {
		return err
	}

	targetSnapshots := make([]drivers.Volume, 0, len(instSnapshots))
	for _, instSnapshot := range instSnapshots {
		snap, err := VolumeDBGet(b, inst.Project().Name, instSnapshot.Name(), volType)
		if err != nil {
			return err
		}

		snapshotStorageName := project.Instance(inst.Project().Name, instSnapshot.Name())
		targetSnapshots = append(targetSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, snap.Config))
	}

	// Set the parent volume's UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, projectName)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	volCopy := drivers.NewVolumeCopy(vol, targetSnapshots...)

	// Track which received snapshots do not yet exist on storage so revert only removes snapshots
	// created by this migration, never pre-existing ones on a refresh. Run this before
	// BeforeTransferStart so a lookup failure aborts while target config can still be restored.
	var newSnapshots []drivers.Volume
	if !isRemoteClusterMove && !volumesReadonly && !args.MetadataOnly {
		newSnapshots = make([]drivers.Volume, 0, len(args.Snapshots))
		for _, snapVol := range targetSnapshots {
			_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
			if !slices.Contains(args.Snapshots, snapName) {
				continue
			}

			if b.driver.Info().PopulateParentVolumeUUID {
				snapVol.SetParentUUID(vol.Config()["volatile.uuid"])
			}

			exists, err := b.driver.HasVolume(snapVol)
			if err != nil {
				return err
			}

			if !exists {
				newSnapshots = append(newSnapshots, snapVol)
			}
		}
	}

	// We have read the offer and prepared the records but nothing has been written to disk yet.
	// The next step passes the connection to the storage driver, which may perform writes.
	// Call the BeforeTransferStart hook if present. This is the caller's last chance to abort the receive
	// with the disks untouched.
	if args.BeforeTransferStart != nil {
		err = args.BeforeTransferStart()
		if err != nil {
			return err
		}
	}

	// A failed refresh cannot be reverted, so strip whatever it left behind in the instance volume.
	if args.Refresh && !isRemoteClusterMove && !volumesReadonly && !args.MetadataOnly {
		revert.Add(func() {
			err := b.stripVolumeMetadata(vol, progressReporter)
			if err != nil {
				l.Warn("Failed stripping instance metadata after failed refresh", logger.Ctx{"err": err})
			}
		})
	}

	err = b.driver.CreateVolumeFromMigration(volCopy, conn, args, &preFiller, progressReporter)
	if err != nil {
		return err
	}

	if !isRemoteClusterMove && !volumesReadonly && !args.MetadataOnly {
		revert.Add(func() {
			for _, newSnapshot := range slices.Backward(newSnapshots) {
				_ = b.driver.DeleteVolumeSnapshot(newSnapshot, progressReporter)
			}

			if !args.Refresh {
				_ = b.driver.DeleteVolume(vol, progressReporter)
			}
		})

		// Strip disallowed entries from migrated data, skipping cluster moves, read-only mirrors and
		// metadata-only receives where no new data was transferred or the volume is not locally writable.
		err = b.stripVolumeMetadata(vol, progressReporter)
		if err != nil {
			return err
		}

		err = b.stripSnapshotVolumesMetadata(vol, targetSnapshots, args.Snapshots, progressReporter)
		if err != nil {
			return err
		}
	}

	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return err
	}

	if !args.Refresh {
		revert.Add(func() {
			_ = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name())
			_ = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
		})
	}

	if len(args.Snapshots) > 0 {
		err = b.ensureInstanceSnapshotSymlink(inst.Type(), inst.Project().Name, inst.Name())
		if err != nil {
			return err
		}
	}

	revert.Success()
	return nil
}

// CreateInstanceFromConversion receives a disk or filesystem and creates and instance from it.
// Based on the provided conversion options, the received disk is converted into the raw format
// and/or the virtio drivers are injected into it.
func (b *lxdBackend) CreateInstanceFromConversion(inst instance.Instance, conn io.ReadWriteCloser, args migration.VolumeTargetArgs, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "args": fmt.Sprintf("%+v", args)})
	l.Debug("CreateInstanceFromConversion started")
	defer l.Debug("CreateInstanceFromConversion finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if args.Config != nil {
		return errors.New("VolumeTargetArgs.Config cannot be set for conversion")
	}

	if args.Refresh {
		return errors.New("Volume cannot be refreshed during conversion")
	}

	if len(args.Snapshots) > 0 {
		return errors.New("Snapshots cannot be received during conversion")
	}

	isRemoteClusterMove := args.ClusterMoveSourceName != "" && b.driver.Info().Remote
	if isRemoteClusterMove {
		return errors.New("Conversion cannot be used for moving instances between members")
	}

	contentType := InstanceContentType(inst)
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	volConfig := make(map[string]string)
	vol := b.GetNewVolume(volType, contentType, volStorageName, volConfig)

	// Ensure storage volume settings are honored when doing conversion.
	vol.SetHasSource(false)
	err = b.driver.FillVolumeConfig(vol)
	if err != nil {
		return fmt.Errorf("Failed filling volume config: %w", err)
	}

	// Check if the volume exists in database
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	if dbVol != nil {
		return fmt.Errorf("Volume for instance %q already exists in database", inst.Name())
	}

	// Check if the volume exists on storage.
	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		return errors.New("Volume already exists on storage but not in database")
	}

	revert := revert.New()
	defer revert.Fail()

	// Validate config and create database entry for new storage volume if not refreshing.
	// Strip unsupported config keys (in case the export was made from a different type of storage pool).
	err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), args.Description, volType, false, vol.Config(), inst.CreationDate(), time.Time{}, contentType, false, true)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

	// Generate the effective root device volume for instance.
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	// Get instance's root disk device from local devices. Do not use expanded devices, as we want
	// to determine whether the root disk volume size was explicitly set by the client.
	canResizeRootDiskSize := true
	_, rootDiskConf, err := api.GetRootDiskDevice(inst.LocalDevices().CloneNative())
	if err == nil && rootDiskConf != nil && rootDiskConf["size"] != "" {
		// User has explicitly configured the root disk device. Therefore, we should not mess
		// with the root disk configuration.
		canResizeRootDiskSize = false
	}

	var srcDiskSize int64
	var volFiller drivers.VolumeFiller

	if slices.Contains(args.ConversionOptions, "format") {
		// When conversion option "format" is enabled, we need to upload the image
		// to a temporary location before converting it into the desired format.
		// The conversion cannot be done in-place, therefore the image has to be
		// saved in an intermediate location.
		conversionID := "conversion_" + inst.Project().Name + "_" + inst.Name()
		imgPath := filepath.Join(b.state.BackupsStoragePath(inst.Project().Name), conversionID)

		// Create new file in backups directory.
		to, err := os.OpenFile(imgPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
		if err != nil {
			return fmt.Errorf("Error opening file for writing %q: %w", imgPath, err)
		}

		// Ensure temporary image in backups directory is removed regardless of the conversion success.
		defer func() {
			_ = to.Close()
			_ = os.Remove(imgPath)
		}()

		// Receive the image for conversion.
		err = b.recvBlockVol(to, vol.Name(), conn, args, progressReporter)
		if err != nil {
			return err
		}

		// Extract image format and size.
		imgFormat, imgBytes, err := qemuImageInfo(b.state.OS, imgPath, nil)
		if err != nil {
			return err
		}

		srcDiskSize = imgBytes

		if canResizeRootDiskSize {
			// Set size of the volume to the uncompressed image size.
			l.Debug("Setting volume size to uncompressed image size", logger.Ctx{"size": imgBytes})
			vol.SetConfigSize(strconv.FormatInt(imgBytes, 10))
		}

		// Convert received image into instance volume.
		volFiller.Fill = b.imageConversionFiller(imgPath, imgFormat, progressReporter)
	} else {
		// If volume size is provided, then use that as block volume size instead of pool default.
		// This way if the volume being received is larger than the pool default size, the created
		// block volume will still be able to accommodate it.
		if canResizeRootDiskSize && contentType == drivers.ContentTypeBlock && args.VolumeSize > 0 {
			l.Debug("Setting volume size to source disk size", logger.Ctx{"size": args.VolumeSize})
			vol.SetConfigSize(strconv.FormatInt(args.VolumeSize, 10))
		}

		srcDiskSize = args.VolumeSize

		// If formatting is not required, receive the volume (block / FS) directly
		// into the instance volume.
		volFiller.Fill = b.recvVolumeFiller(conn, contentType, args, progressReporter)
	}

	// Parse volume size into bytes.
	volBytes, err := units.ParseByteSizeString(vol.ConfigSize())
	if err != nil {
		return errors.New("Failed parsing instance volume size")
	}

	// Parse source disk size into bytes.
	srcSize, err := units.ParseByteSizeString(strconv.FormatInt(srcDiskSize, 10))
	if err != nil {
		return errors.New("Failed parsing source disk size")
	}

	// Ensure source disk will fit into the instance volume.
	if volBytes < srcSize {
		// Convert to IEC format for nicer error.
		imgSize := units.GetByteSizeStringIEC(srcSize, 2)
		volSize := units.GetByteSizeStringIEC(volBytes, 2)
		return fmt.Errorf("Volume size (%s) is less than source disk size (%s)", volSize, imgSize)
	}

	err = b.driver.CreateVolume(vol, &volFiller, progressReporter)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = b.driver.DeleteVolume(vol, progressReporter) })

	// At this point, the instance's volume is populated. If "virtio" option is enabled,
	// inject the virtio drivers.
	if slices.Contains(args.ConversionOptions, "virtio") {
		b.logger.Debug("Inject virtio drivers started")
		defer b.logger.Debug("Inject virtio drivers finished")

		err = b.driver.MountVolume(vol, progressReporter)
		if err != nil {
			return err
		}

		defer func() { _, _ = b.driver.UnmountVolume(vol, true, progressReporter) }()

		diskPath, err := b.driver.GetVolumeDiskPath(vol)
		if err != nil {
			return err
		}

		// Run virt-v2v-in-place to inject virtio drivers.
		cmd := exec.Command(
			// Run with low priority to reduce the CPU impact on other processes.
			"nice", "-n19",
			"virt-v2v-in-place", "-i", "disk", "-if", "raw", "--block-driver", "virtio-scsi", diskPath,
		)

		// Instruct virt-v2v-in-place where to search for windows drivers.
		cmd.Env = append(os.Environ(),
			"VIRTIO_WIN=/usr/share/virtio-win/virtio-win.iso",
			"VIRT_TOOLS_DATA_DIR=/usr/share/virt-tools",
		)

		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("Failed injecting virtio drivers: %w (%s)", err, string(out))
		}
	}

	// Strip disallowed entries from converted volume metadata.
	err = b.stripVolumeMetadata(vol, progressReporter)
	if err != nil {
		return err
	}

	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// RenameInstance renames the instance's root volume and any snapshot volumes.
func (b *lxdBackend) RenameInstance(inst instance.Instance, newName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "newName": newName})
	l.Debug("RenameInstance started")
	defer l.Debug("RenameInstance finished")

	if inst.IsSnapshot() {
		return errors.New("Instance cannot be a snapshot")
	}

	if shared.IsSnapshot(newName) {
		return errors.New("New name cannot be a snapshot")
	}

	// Quick checks.
	err := instancetype.ValidName(newName, false)
	if err != nil {
		return err
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	volDBType, err := VolumeTypeToDBType(volType)
	if err != nil {
		return err
	}

	revert := revert.New()
	defer revert.Fail()

	volume, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	var snapshots []string

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get any snapshots the instance has in the format <instance name>/<snapshot name>.
		snapshots, err = tx.GetInstanceSnapshotsNames(ctx, inst.Project().Name, inst.Name())

		return err
	})
	if err != nil {
		return err
	}

	if len(snapshots) > 0 {
		revert.Add(func() {
			_ = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, newName)
			_ = b.ensureInstanceSnapshotSymlink(inst.Type(), inst.Project().Name, inst.Name())
		})
	}

	// Rename each snapshot DB record to have the new parent volume prefix.
	for _, srcSnapshot := range snapshots {
		_, snapName, _ := api.GetParentAndSnapshotName(srcSnapshot)
		newSnapVolName := drivers.GetSnapshotVolumeName(newName, snapName)

		err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.RenameStoragePoolVolume(ctx, inst.Project().Name, srcSnapshot, newSnapVolName, volDBType, b.ID())
		})
		if err != nil {
			return err
		}

		revert.Add(func() {
			_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.RenameStoragePoolVolume(ctx, inst.Project().Name, newSnapVolName, srcSnapshot, volDBType, b.ID())
			})
		})
	}

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Rename the parent volume DB record.
		return tx.RenameStoragePoolVolume(ctx, inst.Project().Name, inst.Name(), newName, volDBType, b.ID())
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.RenameStoragePoolVolume(ctx, inst.Project().Name, newName, inst.Name(), volDBType, b.ID())
		})
	})

	// Rename the volume and its snapshots on the storage device.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	newVolStorageName := project.Instance(inst.Project().Name, newName)
	contentType := InstanceContentType(inst)

	vol := b.GetVolume(volType, contentType, volStorageName, volume.Config)

	err = b.driver.RenameVolume(vol, newVolStorageName, progressReporter)
	if err != nil {
		return err
	}

	revert.Add(func() {
		// Renaming a volume doesn't change its UUID.
		// Pass the same configuration as for the initial rename operation.
		newVol := b.GetVolume(volType, contentType, newVolStorageName, volume.Config)
		_ = b.driver.RenameVolume(newVol, volStorageName, progressReporter)
	})

	// Remove old instance symlink and create new one.
	err = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), drivers.GetVolumeMountPath(b.name, volType, volStorageName))
	})

	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, newName, drivers.GetVolumeMountPath(b.name, volType, newVolStorageName))
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, newName)
	})

	// Remove old instance snapshot symlink and create a new one if needed.
	err = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return err
	}

	if len(snapshots) > 0 {
		err = b.ensureInstanceSnapshotSymlink(inst.Type(), inst.Project().Name, newName)
		if err != nil {
			return err
		}
	}

	revert.Success()
	return nil
}

// DeleteInstance removes the instance's root volume (all snapshots need to be removed first).
func (b *lxdBackend) DeleteInstance(inst instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("DeleteInstance started")
	defer l.Debug("DeleteInstance finished")

	if inst.IsSnapshot() {
		return errors.New("Instance must not be a snapshot")
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	// Get any snapshot volume DB records that the instance has.
	dbVolSnaps, err := VolumeDBSnapshotsGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Check all snapshots are already removed.
	if len(dbVolSnaps) > 0 {
		return errors.New("Cannot remove an instance volume that has snapshots")
	}

	// Get the volume name on storage.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)

	// Delete the volume from the storage device. Must come after snapshots are removed.
	// Must come before DB VolumeDBDelete so that the volume ID is still available.
	l.Debug("Deleting instance volume", logger.Ctx{"volName": volStorageName})

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		err = b.driver.DeleteVolume(vol, progressReporter)
		if err != nil {
			return fmt.Errorf("Error deleting storage volume: %w", err)
		}
	}

	// Remove symlinks.
	err = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return err
	}

	err = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return err
	}

	// Remove the volume record from the database.
	err = VolumeDBDelete(b, inst.Project().Name, inst.Name(), vol.Type())
	if err != nil {
		return err
	}

	return nil
}

// instanceVolumeConfigPolicy stores immutable config keys for instance root volumes.
var instanceVolumeConfigPolicy = api.ConfigKeyPolicy{
	Immutable: []string{
		"volatile.uuid",
		"size",
		"size.state",
		"block.filesystem",
	},
}

// customVolumeConfigPolicy stores immutable config keys for custom volumes.
var customVolumeConfigPolicy = api.ConfigKeyPolicy{
	Immutable: []string{
		"block.filesystem",
		"volatile.uuid",
	},
}

// unmappedVolumeIDMapPolicy stores config keys stripped when volume is unmapped.
var unmappedVolumeIDMapPolicy = api.ConfigKeyPolicy{
	Remove: []string{
		"volatile.idmap.last",
		"volatile.idmap.next",
	},
}

// UpdateInstance updates an instance volume's config.
func (b *lxdBackend) UpdateInstance(ctx context.Context, inst instance.Instance, newDesc string, newConfig map[string]string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "newDesc": newDesc, "newConfig": newConfig})
	l.Debug("UpdateInstance started")
	defer l.Debug("UpdateInstance finished")

	if inst.IsSnapshot() {
		return errors.New("Instance cannot be a snapshot")
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	volDBType, err := VolumeTypeToDBType(volType)
	if err != nil {
		return err
	}

	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	contentType := InstanceContentType(inst)

	// Validate config.
	newVol := b.GetVolume(volType, contentType, volStorageName, newConfig)
	err = b.driver.ValidateVolume(newVol, false)
	if err != nil {
		return err
	}

	// Get current config to compare what has changed.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Apply config changes if there are any.
	changedConfig, userOnly := b.detectChangedConfig(dbVol.Config, newConfig)
	if len(changedConfig) != 0 {
		// Check immutable volume config keys are unchanged.
		for _, key := range instanceVolumeConfigPolicy.Immutable {
			_, changed := changedConfig[key]
			if changed {
				return fmt.Errorf("Instance volume %q property cannot be changed", key)
			}
		}

		if shared.IsFalseOrEmpty(changedConfig["security.shared"]) && volDBType == cluster.StoragePoolVolumeTypeVM {
			err = allowRemoveSecurityShared(b.state, inst.Project().Name, &dbVol.StorageVolume)
			if err != nil {
				return err
			}
		}

		if shared.IsTrue(changedConfig["security.shared"]) && volDBType == cluster.StoragePoolVolumeTypeVM {
			// Enabling security.shared lets another instance write to the volume, which an NBD
			// export and a snapshot with a bitmap both assume they have exclusive access to.
			// The export holds the NBD lock of the instance and the snapshot holds its operation.
			// Refuse the change while either is held, and keep both for the rest of the update to
			// keep either from starting in the meantime.
			lockName := nbdInstanceLockName(inst.Project().Name, inst.Name())
			unlock := locking.TryLock(lockName)
			if unlock == nil {
				return nbdConflictError(b.state, lockName, fmt.Sprintf("instance %q", inst.Name()))
			}

			defer unlock()

			// Only a running instance can have a snapshot with a bitmap, and a stopped one cannot
			// start while the NBD lock is held.
			// The operation of a stopped instance is left alone, as a refresh holds it while it
			// applies the config of the source volume.
			if inst.IsRunning() {
				op, err := operationlock.Create(inst.Project().Name, inst.Name(), operationlock.ActionUpdate, false, false)
				if err != nil {
					return err
				}

				defer op.Done(nil)
			}

			// The bitmaps record the writes of this instance only, and another instance can now write to the volume.
			// An overlay left on the disk is committed before the image is deleted with it.
			rootDiskName, _, err := api.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
			if err != nil {
				return err
			}

			err = inst.CommitDiskOverlays([]string{rootDiskName})
			if err != nil {
				return err
			}

			err = inst.DeleteVolumeBitmaps(rootDiskName)
			if err != nil {
				return fmt.Errorf("Failed deleting bitmaps: %w", err)
			}
		}

		// Generate the effective root device volume for instance.
		volStorageName := project.Instance(inst.Project().Name, inst.Name())
		curVol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
		err = b.applyInstanceRootDiskOverrides(inst, &curVol)
		if err != nil {
			return err
		}

		if !userOnly {
			err = b.driver.UpdateVolume(curVol, changedConfig)
			if err != nil {
				return err
			}
		}
	}

	// Update the database if something changed.
	if len(changedConfig) != 0 || newDesc != dbVol.Description {
		err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateStoragePoolVolume(ctx, inst.Project().Name, inst.Name(), volDBType, b.ID(), newDesc, newConfig)
		})
		if err != nil {
			return err
		}
	}

	b.state.Events.SendLifecycle(inst.Project().Name, lifecycle.StorageVolumeUpdated.Event(ctx, newVol, string(newVol.Type()), inst.Project().Name, nil))

	return nil
}

// UpdateInstanceSnapshot updates an instance snapshot volume's description.
// Volume config is not allowed to be updated and will return an error.
func (b *lxdBackend) UpdateInstanceSnapshot(ctx context.Context, inst instance.Instance, newDesc string, newConfig map[string]string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "newDesc": newDesc, "newConfig": newConfig})
	l.Debug("UpdateInstanceSnapshot started")
	defer l.Debug("UpdateInstanceSnapshot finished")

	if !inst.IsSnapshot() {
		return errors.New("Instance must be a snapshot")
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	return b.updateVolumeDescriptionOnly(ctx, inst.Project().Name, inst.Name(), volType, newDesc, newConfig, progressReporter)
}

// MigrateInstance sends an instance volume for migration.
// The args.Name field is ignored and the name of the instance is used instead.
func (b *lxdBackend) MigrateInstance(ctx context.Context, inst instance.Instance, conn io.ReadWriteCloser, args *migration.VolumeSourceArgs, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "args": fmt.Sprintf("%+v", args)})
	l.Debug("MigrateInstance started")
	defer l.Debug("MigrateInstance finished")

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	if len(args.Snapshots) > 0 && args.FinalSync {
		return errors.New("Snapshots should not be transferred during final sync")
	}

	if args.Info == nil {
		return errors.New("Migration info required")
	}

	if args.Info.Config == nil {
		return errors.New("Migration config required")
	}

	rootVol, err := args.Info.Config.RootVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the root volume: %w", err)
	}

	if rootVol.Config == nil {
		return errors.New("Volume config is required")
	}

	if len(args.Snapshots) != len(rootVol.Snapshots) {
		return fmt.Errorf("Requested snapshots count (%d) does not match volume snapshot config count (%d)", len(args.Snapshots), len(rootVol.Snapshots))
	}

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	// Retrieve a list of snapshots.
	// Afterwards load the volume from the snapshot to ensure the right ordering.
	instSnapshots, err := inst.Snapshots()
	if err != nil {
		return err
	}

	sourceSnapshots := make([]drivers.Volume, 0, len(instSnapshots))
	for _, instSnapshot := range instSnapshots {
		snap, err := VolumeDBGet(b, inst.Project().Name, instSnapshot.Name(), volType)
		if err != nil {
			return err
		}

		snapshotStorageName := project.Instance(inst.Project().Name, snap.Name)
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, snap.Config))
	}

	args.Name = inst.Name() // Override args.Name to ensure instance volume is sent.

	// Send migration index header frame with volume info and wait for receipt if not doing final sync.
	if !args.FinalSync {
		resp, err := b.migrationIndexHeaderSend(l, args.IndexHeaderVersion, conn, args.Info)
		if err != nil {
			return err
		}

		if resp.Refresh != nil {
			args.Refresh = *resp.Refresh
		}
	}

	// Detect if source pool driver doesn't support cheap temporary snapshots that allow consistent copy when
	// running, or if the negotiated protocol is VM non-optimized, meaning a complete raw copy of the active
	// volume is being sent.
	// TODO this can be relaxed in the future if the storage drivers that have RunningCopyFreeze=false make
	// temporary snapshots for block volumes too. But for now this is not the case and we must detect when a
	// generic migration transfer protocol has been negotiated between source and target pools.
	runningCopyFreeze := b.driver.Info().RunningCopyFreeze || args.MigrationType.FSType == migration.MigrationFSType_BLOCK_AND_RSYNC

	// Freeze the instance if not already frozen/stopped, allowInconsistent is not enabled and when its not
	// possible to make a consistent copy with the instance running.
	if !inst.IsSnapshot() && runningCopyFreeze && inst.IsRunning() && !inst.IsFrozen() && !args.AllowInconsistent {
		b.logger.Info("Freezing instance for consistent migration transfer")
		err = inst.Freeze(ctx)
		if err != nil {
			return err
		}

		defer func() { _ = inst.Unfreeze(ctx) }()

		// Attempt to sync the filesystem.
		err = filesystem.SyncFS(inst.Path())
		if err != nil {
			l.Warn("Failed flushing writes to instance volume", logger.Ctx{"err": err})
		}
	}

	// Set the parent volume UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, inst.Project().Name)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	volCopy := drivers.NewVolumeCopy(vol, sourceSnapshots...)

	err = b.driver.MigrateVolume(volCopy, conn, args, progressReporter)
	if err != nil {
		return err
	}

	return nil
}

// CleanupInstancePaths removes any remaining mount paths and symlinks for the instance and its snapshots.
func (b *lxdBackend) CleanupInstancePaths(inst instance.Instance, _ ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("CleanupInstancePaths started")
	defer l.Debug("CleanupInstancePaths finished")

	if inst.IsSnapshot() {
		return errors.New("Instance must not be a snapshot")
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	// Get the volume name on storage.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)

	// Remove empty snapshot mount paths.
	snapshotDir := drivers.GetVolumeSnapshotDir(b.Name(), vol.Type(), vol.Name())

	ents, err := os.ReadDir(snapshotDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed listing instance snapshots directory %q: %w", snapshotDir, err)
	}

	for _, ent := range ents {
		filePath := filepath.Join(snapshotDir, ent.Name())
		fileInfo, err := os.Stat(filePath)
		if err != nil {
			return err
		}

		if !fileInfo.IsDir() {
			continue
		}

		// Remove empty snapshot mount path.
		err = os.Remove(filePath)
		if err != nil {
			return fmt.Errorf("Failed removing instance snapshot mount path %q: %w", filePath, err)
		}
	}

	err = os.Remove(snapshotDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed removing instance snapshots directory %q: %w", snapshotDir, err)
	}

	// Remove empty mount path.
	err = os.Remove(vol.MountPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed removing instance mount path %q: %w", vol.MountPath(), err)
	}

	// Remove symlinks.
	err = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return fmt.Errorf("Failed removing instance symlink: %w", err)
	}

	err = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return fmt.Errorf("Failed removing instance snapshots symlink: %w", err)
	}

	return nil
}

// BackupInstance creates an instance backup.
func (b *lxdBackend) BackupInstance(inst instance.Instance, tarWriter *instancewriter.InstanceTarWriter, optimized bool, snapshots bool, version uint32, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "optimized": optimized, "snapshots": snapshots})
	l.Debug("BackupInstance started")
	defer l.Debug("BackupInstance finished")

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	var snapNames []string
	var sourceSnapshots []drivers.Volume
	if snapshots {
		// Get snapshots in age order, oldest first, and pass names to storage driver.
		instSnapshots, err := inst.Snapshots()
		if err != nil {
			return err
		}

		snapNames = make([]string, 0, len(instSnapshots))
		sourceSnapshots = make([]drivers.Volume, 0, len(instSnapshots))
		for _, instSnapshot := range instSnapshots {
			// Retrieve the underlying volume.
			snapVol, err := VolumeDBGet(b, inst.Project().Name, instSnapshot.Name(), volType)
			if err != nil {
				return err
			}

			_, snapName, _ := api.GetParentAndSnapshotName(instSnapshot.Name())
			snapNames = append(snapNames, snapName)
			snapshotStorageName := project.Instance(inst.Project().Name, instSnapshot.Name())
			sourceSnapshots = append(sourceSnapshots, b.GetVolume(volType, contentType, snapshotStorageName, snapVol.Config))
		}
	}

	volCopy := drivers.NewVolumeCopy(vol, sourceSnapshots...)

	err = b.driver.BackupVolume(volCopy, inst.Project().Name, tarWriter, optimized, snapNames, progressReporter)
	if err != nil {
		return err
	}

	return nil
}

// GetInstanceUsage returns the disk usage of the instance's root volume.
func (b *lxdBackend) GetInstanceUsage(inst instance.Instance) (*VolumeUsage, error) {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("GetInstanceUsage started")
	defer l.Debug("GetInstanceUsage finished")

	err := b.isStatusReady()
	if err != nil {
		return nil, err
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return nil, err
	}

	contentType := InstanceContentType(inst)
	val := VolumeUsage{}

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return nil, err
	}

	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)

	// Get the usage
	// If storage driver does not support getting the volume usage, proceed getting the total.
	usedBytes, err := b.driver.GetVolumeUsage(vol)
	if err != nil && !errors.Is(err, drivers.ErrNotSupported) {
		return nil, err
	}

	// If driver does not support getting volume usage, this value should be 0.
	if usedBytes > 0 {
		val.Used = usedBytes
	}

	// Get the total size.
	_, rootDiskConf, err := api.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
	if err != nil {
		return nil, err
	}

	sizeStr, ok := rootDiskConf["size"]
	if ok {
		total, err := units.ParseByteSizeString(sizeStr)
		if err != nil {
			return nil, err
		}

		if total >= 0 {
			val.Total = total
		}
	}

	return &val, nil
}

// SetInstanceQuota sets the quota on the instance's root volume.
// Returns ErrInUse if the instance is running and the storage driver doesn't support online resizing.
func (b *lxdBackend) SetInstanceQuota(inst instance.Instance, size string, vmStateSize string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "size": size, "vm_state_size": vmStateSize})
	l.Debug("SetInstanceQuota started")
	defer l.Debug("SetInstanceQuota finished")

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentVolume := InstanceContentType(inst)
	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Apply the main volume quota.
	vol := b.GetVolume(volType, contentVolume, volStorageName, dbVol.Config)
	err = b.driver.SetVolumeQuota(vol, size, false, progressReporter)
	if err != nil {
		return err
	}

	// Apply the filesystem volume quota (only when main volume is block).
	if vol.IsVMBlock() {
		// Apply default VM config filesystem size if main volume size is specified and no custom
		// vmStateSize is specified. This way if the main volume size is empty (i.e removing quota) then
		// this will also pass empty quota for the config filesystem volume as well, allowing a former
		// quota to be removed from both volumes.
		if vmStateSize == "" && size != "" {
			vmStateSize = b.driver.Info().DefaultVMBlockFilesystemSize
		}

		fsVol := vol.NewVMBlockFilesystemVolume()
		err := b.driver.SetVolumeQuota(fsVol, vmStateSize, false, progressReporter)
		if err != nil {
			return err
		}
	}

	return nil
}

// MountInstance mounts the instance's root volume.
func (b *lxdBackend) MountInstance(inst instance.Instance, progressReporter ioprogress.ProgressReporter) (*MountInfo, error) {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("MountInstance started")
	defer l.Debug("MountInstance finished")

	err := b.isStatusReady()
	if err != nil {
		return nil, err
	}

	revert := revert.New()
	defer revert.Fail()

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return nil, err
	}

	contentType := InstanceContentType(inst)

	// Get the volume.
	var vol drivers.Volume
	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	if inst.ID() > -1 {
		// Load storage volume from database.
		dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
		if err != nil {
			return nil, err
		}

		// Generate the effective root device volume for instance.
		vol = b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
		err = b.applyInstanceRootDiskOverrides(inst, &vol)
		if err != nil {
			return nil, err
		}
	} else {
		contentType := InstanceContentType(inst)
		vol = b.GetVolume(volType, contentType, volStorageName, nil)
	}

	err = b.driver.MountVolume(vol, progressReporter)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _, _ = b.driver.UnmountVolume(vol, false, progressReporter) })

	var mountInfo MountInfo

	if inst.Type() == instancetype.VM {
		diskPath, err := b.driver.GetVolumeDiskPath(vol)
		if err != nil {
			return nil, fmt.Errorf("Failed getting disk path: %w", err)
		}

		mountInfo.DevSource = config.DevSourcePath{
			Path: diskPath,
		}
	}

	revert.Success() // From here on it is up to caller to call UnmountInstance() when done.

	// Handle delegation.
	if b.driver.CanDelegateVolume(vol) {
		mountInfo.PostHooks = append(mountInfo.PostHooks, func(inst instance.Instance) error {
			pid := inst.InitPID()

			// Only apply to running instances.
			if pid < 1 {
				return nil
			}

			return b.driver.DelegateVolume(vol, pid)
		})
	}

	return &mountInfo, nil
}

// UnmountInstance unmounts the instance's root volume.
func (b *lxdBackend) UnmountInstance(inst instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("UnmountInstance started")
	defer l.Debug("UnmountInstance finished")

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Get the volume.
	var vol drivers.Volume
	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	if inst.ID() > -1 {
		// Load storage volume from database.
		dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
		if err != nil {
			return err
		}

		// Generate the effective root device volume for instance.
		vol = b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
		err = b.applyInstanceRootDiskOverrides(inst, &vol)
		if err != nil {
			return err
		}
	} else {
		vol = b.GetVolume(volType, contentType, volStorageName, nil)
	}

	_, err = b.driver.UnmountVolume(vol, false, progressReporter)

	return err
}

// CreateInstanceSnapshot creates a snapshot of an instance volume.
// The snapshot volume gets the given UUID.
func (b *lxdBackend) CreateInstanceSnapshot(inst instance.Instance, src instance.Instance, snapshotUUID string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "src": src.Name()})
	l.Debug("CreateInstanceSnapshot started")
	defer l.Debug("CreateInstanceSnapshot finished")

	if inst.Type() != src.Type() {
		return errors.New("Instance types must match")
	}

	if !inst.IsSnapshot() {
		return errors.New("Instance must be a snapshot")
	}

	if src.IsSnapshot() {
		return errors.New("Source instance cannot be a snapshot")
	}

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	srcDBVol, err := VolumeDBGet(b, src.Project().Name, src.Name(), volType)
	if err != nil {
		return err
	}

	parentUUID := srcDBVol.Config["volatile.uuid"]
	if parentUUID == "" {
		return fmt.Errorf(`Instance volume %q is missing the required "volatile.uuid" setting`, src.Name())
	}

	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	// Get the volume.
	vol := b.GetNewVolume(volType, contentType, volStorageName, srcDBVol.Config)
	vol.Config()["volatile.uuid"] = snapshotUUID

	// Set the parent volume's UUID.
	vol.SetParentUUID(parentUUID)

	revert := revert.New()
	defer revert.Fail()

	// Lock this operation to ensure that the only one snapshot is made at the time.
	// Other operations will wait for this one to finish.
	unlock, err := locking.Lock(context.TODO(), drivers.OperationLockName("CreateInstanceSnapshot", b.name, vol.Type(), contentType, project.Instance(src.Project().Name, src.Name())))
	if err != nil {
		return err
	}

	defer unlock()

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), srcDBVol.Description, volType, true, vol.Config(), inst.CreationDate(), time.Time{}, contentType, false, true)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

	// Attempt to sync the filesystem before taking the snapshot.
	// If RunningCopyFreeze is false for the driver in use, it means the driver syncs the volume on snapshot, so we don't have to do it here.
	if b.driver.Info().RunningCopyFreeze {
		err = filesystem.SyncFS(src.Path())
		if err != nil {
			l.Warn("Failed flushing writes to instance volume", logger.Ctx{"err": err})
		}
	}

	err = b.driver.CreateVolumeSnapshot(vol, progressReporter)
	if err != nil {
		return err
	}

	err = b.ensureInstanceSnapshotSymlink(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// RenameInstanceSnapshot renames an instance snapshot.
func (b *lxdBackend) RenameInstanceSnapshot(inst instance.Instance, newName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "newName": newName})
	l.Debug("RenameInstanceSnapshot started")
	defer l.Debug("RenameInstanceSnapshot finished")

	revert := revert.New()
	defer revert.Fail()

	if !inst.IsSnapshot() {
		return errors.New("Instance must be a snapshot")
	}

	if shared.IsSnapshot(newName) {
		return errors.New("New name cannot be a snapshot")
	}

	// Quick checks.
	err := instancetype.ValidName(newName, false)
	if err != nil {
		return err
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	volDBType, err := VolumeTypeToDBType(volType)
	if err != nil {
		return err
	}

	parentName, oldSnapshotName, isSnap := api.GetParentAndSnapshotName(inst.Name())
	if !isSnap {
		return errors.New("Volume name must be a snapshot")
	}

	contentType := InstanceContentType(inst)
	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Rename storage volume snapshot.
	snapVol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.driver.RenameVolumeSnapshot(snapVol, newName, progressReporter)
	if err != nil {
		return err
	}

	newVolName := drivers.GetSnapshotVolumeName(parentName, newName)

	revert.Add(func() {
		// Revert rename.
		// Renaming a volume snapshot doesn't change its UUID.
		// Pass the same configuration as for the initial rename operation.
		newSnapVol := b.GetVolume(volType, contentType, project.Instance(inst.Project().Name, newVolName), dbVol.Config)
		_ = b.driver.RenameVolumeSnapshot(newSnapVol, oldSnapshotName, progressReporter)
	})

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Rename DB volume record.
		return tx.RenameStoragePoolVolume(ctx, inst.Project().Name, inst.Name(), newVolName, volDBType, b.ID())
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Rename DB volume record back.
			return tx.RenameStoragePoolVolume(ctx, inst.Project().Name, newVolName, inst.Name(), volDBType, b.ID())
		})
	})

	volBackupConf, err := b.GenerateInstanceCustomVolumeBackupConfig(inst, nil, true, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating instance custom volume config: %w", err)
	}

	// Ensure the backup file reflects current config.
	// Use the global metadata version.
	err = b.UpdateInstanceBackupFile(inst, true, volBackupConf, backupConfig.DefaultMetadataVersion, progressReporter)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// DeleteInstanceSnapshot removes the snapshot volume for the supplied snapshot instance.
func (b *lxdBackend) DeleteInstanceSnapshot(inst instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("DeleteInstanceSnapshot started")
	defer l.Debug("DeleteInstanceSnapshot finished")

	parentName, snapName, isSnap := api.GetParentAndSnapshotName(inst.Name())
	if !inst.IsSnapshot() || !isSnap {
		return errors.New("Instance must be a snapshot")
	}

	// Check we can convert the instance to the volume types needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Get the parent volume name on storage.
	parentStorageName := project.Instance(inst.Project().Name, parentName)

	// Delete the snapshot from the storage device.
	// Must come before DB VolumeDBDelete so that the volume ID is still available.
	l.Debug("Deleting instance snapshot volume", logger.Ctx{"volName": parentStorageName, "snapshotName": snapName})

	snapVolName := drivers.GetSnapshotVolumeName(parentStorageName, snapName)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	vol := b.GetVolume(volType, contentType, snapVolName, dbVol.Config)

	// Set the parent volume UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, inst.Project().Name)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	// A standby's image is non-primary, so the driver cannot delete the snapshot from it. Ceph
	// deletes it when it replays the leader's deletion, so only the record is deleted here.
	if volExists && b.ProjectVolumesAreReadonly(inst.Project()) {
		l.Debug("Skipping the storage snapshot deletion of a standby replica")
	} else if volExists {
		err = b.driver.DeleteVolumeSnapshot(vol, progressReporter)
		if err != nil {
			return err
		}
	}

	// Delete symlink if needed.
	err = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
	if err != nil {
		return err
	}

	// Remove the snapshot volume record from the database if exists.
	err = VolumeDBDelete(b, inst.Project().Name, inst.Name(), vol.Type())
	if err != nil {
		return err
	}

	return nil
}

// RestoreInstanceSnapshot restores an instance snapshot.
func (b *lxdBackend) RestoreInstanceSnapshot(ctx context.Context, inst instance.Instance, src instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "src": src.Name()})
	l.Debug("RestoreInstanceSnapshot started")
	defer l.Debug("RestoreInstanceSnapshot finished")

	revert := revert.New()
	defer revert.Fail()

	if inst.Type() != src.Type() {
		return errors.New("Instance types must match")
	}

	if inst.IsSnapshot() {
		return errors.New("Instance must not be snapshot")
	}

	if !src.IsSnapshot() {
		return errors.New("Source instance must be a snapshot")
	}

	// Target instance must not be running.
	if inst.IsRunning() {
		return errors.New("Instance must not be running to restore")
	}

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	if !shared.IsSnapshot(src.Name()) {
		return errors.New("Volume name must be a snapshot")
	}

	// Load storage volume from database.
	srcDBVol, err := VolumeDBGet(b, src.Project().Name, src.Name(), volType)
	if err != nil {
		return err
	}

	// Restore snapshot volume config if different.
	changedConfig, _ := b.detectChangedConfig(dbVol.Config, srcDBVol.Config)
	if len(changedConfig) != 0 || dbVol.Description != srcDBVol.Description {
		volDBType, err := VolumeTypeToDBType(volType)
		if err != nil {
			return err
		}

		volUUID := dbVol.Config["volatile.uuid"]
		if volUUID == "" {
			return fmt.Errorf(`Instance volume %q is missing the required "volatile.uuid" setting`, inst.Name())
		}

		// Set the actual target volume's UUID.
		// This is required because we have just copied the source volume's config.
		srcDBVol.Config["volatile.uuid"] = volUUID

		err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateStoragePoolVolume(ctx, inst.Project().Name, inst.Name(), volDBType, b.ID(), srcDBVol.Description, srcDBVol.Config)
		})
		if err != nil {
			return err
		}

		revert.Add(func() {
			// Update the instance snapshot with its old config.
			// This will also reset its UUID.
			_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpdateStoragePoolVolume(ctx, inst.Project().Name, inst.Name(), volDBType, b.ID(), dbVol.Description, dbVol.Config)
			})
		})
	}

	// Get the volume's snapshot from the DB.
	dbSnapVol, err := VolumeDBGet(b, src.Project().Name, src.Name(), volType)
	if err != nil {
		return err
	}

	snapshotStorageName := project.StorageVolume(src.Project().Name, dbSnapVol.Name)
	snapVol := b.GetVolume(volType, contentType, snapshotStorageName, dbSnapVol.Config)

	if b.driver.Info().PopulateParentVolumeUUID {
		snapVol.SetParentUUID(dbVol.Config["volatile.uuid"])
	}

	// A failed restore cannot be reverted, so strip whatever it left behind in the instance volume.
	revert.Add(func() {
		err := b.stripVolumeMetadata(vol, progressReporter)
		if err != nil {
			l.Warn("Failed stripping instance metadata after failed restore", logger.Ctx{"err": err})
		}
	})

	err = b.driver.RestoreVolume(vol, snapVol, progressReporter)
	if err != nil {
		snapErr, ok := err.(drivers.ErrDeleteSnapshots)
		if !ok {
			return err
		}

		// We need to delete some snapshots and try again.
		snaps, err := inst.Snapshots()
		if err != nil {
			return err
		}

		// Go through all the snapshots.
		for _, snap := range snaps {
			_, snapName, _ := api.GetParentAndSnapshotName(snap.Name())
			if !slices.Contains(snapErr.Snapshots, snapName) {
				continue
			}

			// Delete snapshot instance if listed in the error as one that needs removing.
			err := snap.Delete(ctx, true, "", progressReporter)
			if err != nil {
				return err
			}
		}

		// Now try restoring again.
		err = b.driver.RestoreVolume(vol, snapVol, progressReporter)
		if err != nil {
			return err
		}
	}

	// Strip disallowed entries materialized from the snapshot (restore cannot be reverted,
	// so stripping neutralizes them even though an error is returned).
	err = b.stripVolumeMetadata(vol, progressReporter)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// MountInstanceSnapshot mounts an instance snapshot. It is mounted as read only so that the
// snapshot cannot be modified.
func (b *lxdBackend) MountInstanceSnapshot(inst instance.Instance, progressReporter ioprogress.ProgressReporter) (*MountInfo, error) {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("MountInstanceSnapshot started")
	defer l.Debug("MountInstanceSnapshot finished")

	if !inst.IsSnapshot() {
		return nil, errors.New("Instance must be a snapshot")
	}

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return nil, err
	}

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return nil, err
	}

	contentType := InstanceContentType(inst)

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return nil, err
	}

	// Set the parent volume UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, inst.Project().Name)
		if err != nil {
			return nil, err
		}

		vol.SetParentUUID(parentUUID)
	}

	// Mount the snapshot.
	err = b.driver.MountVolumeSnapshot(vol, progressReporter)
	if err != nil {
		return nil, err
	}

	var mountInfo MountInfo

	if inst.Type() == instancetype.VM {
		diskPath, err := b.driver.GetVolumeDiskPath(vol)
		if err != nil {
			return nil, fmt.Errorf("Failed getting disk path: %w", err)
		}

		mountInfo.DevSource = config.DevSourcePath{
			Path: diskPath,
		}
	}

	return &mountInfo, nil
}

// UnmountInstanceSnapshot unmounts an instance snapshot.
func (b *lxdBackend) UnmountInstanceSnapshot(inst instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("UnmountInstanceSnapshot started")
	defer l.Debug("UnmountInstanceSnapshot finished")

	if !inst.IsSnapshot() {
		return errors.New("Instance must be a snapshot")
	}

	// Check we can convert the instance to the volume type needed.
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	contentType := InstanceContentType(inst)

	// Load storage volume from database.
	dbVol, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return err
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	vol := b.GetVolume(volType, contentType, volStorageName, dbVol.Config)
	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return err
	}

	// Set the parent volume UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, inst.Project().Name)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	// Unmount volume.
	_, err = b.driver.UnmountVolumeSnapshot(vol, progressReporter)

	return err
}

// EnsureImage materialises the cached image variant the caller needs and returns
// a handle for use as a clone source. When inst is supplied the variant is derived
// from its root-disk config; otherwise pool defaults are used.
//
// Only the pool-default variant has a storage_volumes DB record; per-instance variants
// live on disk only. Returns nil when the driver cannot serve the requested variant.
func (b *lxdBackend) EnsureImage(ctx context.Context, fingerprint string, projectName string, inst instance.Instance, progressReporter ioprogress.ProgressReporter) (*drivers.Volume, error) {
	l := b.logger.AddContext(logger.Ctx{"fingerprint": fingerprint})
	l.Debug("EnsureImage started")
	defer l.Debug("EnsureImage finished")

	err := b.isStatusReady()
	if err != nil {
		return nil, err
	}

	if !b.driver.Info().OptimizedImages {
		return nil, nil // Nothing to do for drivers that do not support optimized images volumes.
	}

	// We need to lock this operation to ensure that the image is not being created multiple times.
	// Uses a lock name of "EnsureImage_<fingerprint>" to avoid deadlocking with CreateVolume below that also
	// establishes a lock on the volume type & name if it needs to mount the volume before filling.
	unlock, err := locking.Lock(context.TODO(), drivers.OperationLockName("EnsureImage", b.name, drivers.VolumeTypeImage, "", fingerprint))
	if err != nil {
		return nil, err
	}

	defer unlock()

	var image *api.Image

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Load image info from database.
		_, image, err = tx.GetImageFromAnyProject(ctx, fingerprint)

		return err
	})
	if err != nil {
		return nil, err
	}

	// Derive content type from image type. Image types are not the same as instance types, so don't use
	// instance type constants for comparison.
	contentType := drivers.ContentTypeFS
	if image.Type == "virtual-machine" {
		contentType = drivers.ContentTypeBlock
	}

	imgVolConfig := make(map[string]string)
	if inst != nil {
		err = b.applyInstanceRootDiskInitialValues(inst, imgVolConfig)
		if err != nil {
			return nil, err
		}
	}

	imgVol := b.GetNewVolume(drivers.VolumeTypeImage, contentType, image.Fingerprint, imgVolConfig)
	err = b.driver.FillVolumeConfig(imgVol)
	if err != nil {
		return nil, err
	}

	poolDefaultVol := b.GetNewVolume(drivers.VolumeTypeImage, contentType, image.Fingerprint, nil)
	err = b.driver.FillVolumeConfig(poolDefaultVol)
	if err != nil {
		return nil, err
	}

	isPoolDefault := b.driver.ImageVolumeConfigMatch(imgVol, poolDefaultVol)

	imgDBVol, err := VolumeDBGet(b, api.ProjectDefaultName, image.Fingerprint, drivers.VolumeTypeImage)
	if err != nil && !response.IsNotFoundError(err) {
		return nil, err
	}

	if imgDBVol != nil {
		existingVol := b.GetVolume(drivers.VolumeTypeImage, contentType, image.Fingerprint, imgDBVol.Config)

		if !isPoolDefault {
			// Only carry over the recorded UUID when the recorded volume exists, so the
			// driver can detect the variant mismatch. Otherwise, an incompatible variant
			// would be created under the UUID still recorded for the pool-default volume.
			hasExisting, err := b.driver.HasVolume(existingVol)
			if err != nil {
				return nil, err
			}

			if hasExisting {
				imgVol.Config()["volatile.uuid"] = existingVol.Config()["volatile.uuid"]
			}
		} else if b.driver.ImageVolumeConfigMatch(existingVol, imgVol) {
			imgVol = existingVol
		} else {
			l.Debug("Image volume configuration differs from storage pool configuration, regenerating image volume")
			err = b.DeleteImage(ctx, image.Fingerprint, progressReporter)
			if err != nil {
				return nil, err
			}

			imgDBVol = nil
		}
	}

	// Detect leftover/partial-unpack: an on-disk pool-default variant with
	// no DB record. This can occur when LXD exits during unpack, or when the
	// storage pool has been recovered without recreating volume DB records.
	// The driver's EnsureImage would otherwise treat the leftover as a valid
	// cached image and we'd record a DB entry pointing at corrupt data.
	if isPoolDefault && imgDBVol == nil {
		hasLeftover, err := b.driver.HasVolume(imgVol)
		if err != nil {
			return nil, err
		}

		if hasLeftover {
			l.Warn("Deleting leftover/partially unpacked image volume")
			err = b.driver.DeleteVolume(imgVol, progressReporter)
			if err != nil {
				return nil, fmt.Errorf("Failed deleting leftover/partially unpacked image volume: %w", err)
			}
		}
	}

	volFiller := drivers.VolumeFiller{
		Fingerprint: image.Fingerprint,
		Fill:        b.imageFiller(image.Fingerprint, progressReporter, projectName),
	}

	err = b.driver.EnsureImage(imgVol, &volFiller, progressReporter)
	if errors.Is(err, drivers.ErrImageVariantNotSupported) {
		if !isPoolDefault {
			// Per-instance variant exists but doesn't match the requested
			// config. Mutating it could disturb other instances cloning
			// from it, so signal the caller to slow-unpack a one-off.
			return nil, nil
		}

		// Pool-default variant is stale relative to current pool config
		// (e.g. zfs.blocksize changed). It's safe to drop and recreate
		// because subsequent clones expect the new defaults anyway.
		err = b.driver.DeleteVolume(imgVol, progressReporter)
		if err != nil {
			return nil, err
		}

		err = b.driver.EnsureImage(imgVol, &volFiller, progressReporter)
	}

	if err != nil {
		return nil, err
	}

	if !isPoolDefault {
		// Per-instance variants live on disk only; no DB row to reconcile.
		return &imgVol, nil
	}

	// Pool-default variant: the on-disk volume was just (re)materialised
	// by the driver. If the DB reconcile below fails, drop the on-disk
	// volume so the next call can re-run the whole flow cleanly instead
	// of finding an orphan.
	revert := revert.New()
	defer revert.Fail()

	revert.Add(func() { _ = b.driver.DeleteVolume(imgVol, progressReporter) })

	if volFiller.Size != 0 {
		imgVol.Config()["volatile.rootfs.size"] = strconv.FormatInt(volFiller.Size, 10)
	}

	if imgDBVol != nil && volFiller.Size == 0 {
		// Pool-default variant already existed and wasn't repacked; the DB
		// record already reflects current state.
		revert.Success()
		return &imgVol, nil
	}

	if imgDBVol != nil {
		err = VolumeDBDelete(b, api.ProjectDefaultName, image.Fingerprint, drivers.VolumeTypeImage)
		if err != nil {
			return nil, err
		}
	}

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, api.ProjectDefaultName, image.Fingerprint, "", drivers.VolumeTypeImage, false, imgVol.Config(), time.Now().UTC(), time.Time{}, contentType, false, false)
	if err != nil {
		return nil, err
	}

	revert.Success()
	return &imgVol, nil
}

// DeleteImage removes an image from the database and underlying storage device if needed.
func (b *lxdBackend) DeleteImage(ctx context.Context, fingerprint string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"fingerprint": fingerprint})
	l.Debug("DeleteImage started")
	defer l.Debug("DeleteImage finished")

	// We need to lock this operation to ensure that the image is not being deleted multiple times.
	unlock, err := locking.Lock(context.TODO(), drivers.OperationLockName("DeleteImage", b.name, drivers.VolumeTypeImage, "", fingerprint))
	if err != nil {
		return err
	}

	defer unlock()

	// Load the storage volume in order to get the volume config which is needed for some drivers.
	imgDBVol, err := VolumeDBGet(b, api.ProjectDefaultName, fingerprint, drivers.VolumeTypeImage)
	if err != nil {
		return err
	}

	// Get the content type.
	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(imgDBVol.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	vol := b.GetVolume(drivers.VolumeTypeImage, contentType, fingerprint, imgDBVol.Config)

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		err = b.driver.DeleteVolume(vol, progressReporter)
		if err != nil {
			return err
		}
	}

	err = VolumeDBDelete(b, api.ProjectDefaultName, fingerprint, vol.Type())
	if err != nil {
		return err
	}

	b.state.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.StorageVolumeDeleted.Event(ctx, vol, string(vol.Type()), api.ProjectDefaultName, nil))

	return nil
}

// updateVolumeDescriptionOnly is a helper function used when handling update requests for volumes
// that only allow their descriptions to be updated. If any config supplied differs from the
// current volume's config then an error is returned.
func (b *lxdBackend) updateVolumeDescriptionOnly(ctx context.Context, projectName string, volName string, volType drivers.VolumeType, newDesc string, newConfig map[string]string, progressReporter ioprogress.ProgressReporter) error {
	volDBType, err := VolumeTypeToDBType(volType)
	if err != nil {
		return err
	}

	// Get current config to compare what has changed.
	curVol, err := VolumeDBGet(b, projectName, volName, volType)
	if err != nil {
		return err
	}

	if newConfig != nil {
		changedConfig, _ := b.detectChangedConfig(curVol.Config, newConfig)
		if len(changedConfig) != 0 {
			return errors.New("Volume config is not editable")
		}
	}

	// Update the database if description changed. Use current config.
	if newDesc != curVol.Description {
		err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateStoragePoolVolume(ctx, projectName, volName, volDBType, b.ID(), newDesc, curVol.Config)
		})
		if err != nil {
			return err
		}
	}

	// Get content type.
	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(curVol.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	// Validate config.
	vol := b.GetVolume(drivers.VolumeType(curVol.Type), contentType, volName, newConfig)

	if !vol.IsSnapshot() {
		b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeUpdated.Event(ctx, vol, string(vol.Type()), projectName, nil))
	} else {
		b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeSnapshotUpdated.Event(ctx, vol, string(vol.Type()), projectName, nil))
	}

	return nil
}

// UpdateImage updates image config.
func (b *lxdBackend) UpdateImage(ctx context.Context, fingerprint string, newDesc string, newConfig map[string]string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"fingerprint": fingerprint, "newDesc": newDesc, "newConfig": newConfig})
	l.Debug("UpdateImage started")
	defer l.Debug("UpdateImage finished")

	return b.updateVolumeDescriptionOnly(ctx, api.ProjectDefaultName, fingerprint, drivers.VolumeTypeImage, newDesc, newConfig, progressReporter)
}

// CreateBucket creates an object bucket.
func (b *lxdBackend) CreateBucket(projectName string, bucket api.StorageBucketsPost) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "bucketName": bucket.Name, "desc": bucket.Description, "config": bucket.Config})
	l.Debug("CreateBucket started")
	defer l.Debug("CreateBucket finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if !b.Driver().Info().Buckets {
		return errors.New("Storage pool does not support buckets")
	}

	// Validate config and create database entry for new storage bucket.
	revert := revert.New()
	defer revert.Fail()

	bucketVolName := project.StorageVolume(projectName, bucket.Name)
	bucketVol := b.GetNewVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config)

	// Set the new bucket volume's UUID.
	bucket.Config["volatile.uuid"] = bucketVol.Config()["volatile.uuid"]

	bucketID, err := BucketDBCreate(context.TODO(), b, projectName, &bucket)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = BucketDBDelete(context.TODO(), b, bucketID) })

	// Handle per-driver implementation for remote storage drivers.
	err = b.driver.CreateBucket(bucketVol)
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// UpdateBucket updates an object bucket.
func (b *lxdBackend) UpdateBucket(projectName string, bucketName string, bucket api.StorageBucketPut) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "bucketName": bucketName, "desc": bucket.Description, "config": bucket.Config})
	l.Debug("UpdateBucket started")
	defer l.Debug("UpdateBucket finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if !b.Driver().Info().Buckets {
		return errors.New("Storage pool does not support buckets")
	}

	// Get current config to compare what has changed.
	var curBucket *db.StorageBucket
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		curBucket, err = tx.GetStoragePoolBucket(ctx, b.id, projectName, false, bucketName)
		return err
	})
	if err != nil {
		return err
	}

	bucketVolName := project.StorageVolume(projectName, curBucket.Name)

	curBucketVol := b.GetVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, curBucket.Config)

	// Validate config.
	newBucketVol := b.GetVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config)

	err = b.driver.ValidateBucket(newBucketVol)
	if err != nil {
		return err
	}

	err = b.driver.ValidateVolume(newBucketVol, false)
	if err != nil {
		return err
	}

	curBucketEtagHash, err := util.EtagHash(curBucket.Etag())
	if err != nil {
		return err
	}

	newBucket := api.StorageBucket{
		Name:        curBucket.Name,
		Description: bucket.Description,
		Config:      bucket.Config,
	}

	newBucketEtagHash, err := util.EtagHash(newBucket.Etag())
	if err != nil {
		return err
	}

	if curBucketEtagHash == newBucketEtagHash {
		return nil // Nothing has changed.
	}

	changedConfig, userOnly := b.detectChangedConfig(curBucket.Config, bucket.Config)
	if len(changedConfig) > 0 && !userOnly {
		// Handle per-driver implementation for remote storage drivers.
		err = b.driver.UpdateBucket(curBucketVol, changedConfig)
		if err != nil {
			return err
		}
	}

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Update the database record.
		return tx.UpdateStoragePoolBucket(ctx, b.id, curBucket.ID, bucket)
	})
	if err != nil {
		return err
	}

	return nil
}

// DeleteBucket deletes an object bucket.
func (b *lxdBackend) DeleteBucket(projectName string, bucketName string) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "bucketName": bucketName})
	l.Debug("DeleteBucket started")
	defer l.Debug("DeleteBucket finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if !b.Driver().Info().Buckets {
		return errors.New("Storage pool does not support buckets")
	}

	var bucket *db.StorageBucket
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		bucket, err = tx.GetStoragePoolBucket(ctx, b.id, projectName, false, bucketName)
		return err
	})
	if err != nil {
		return err
	}

	bucketVolName := project.StorageVolume(projectName, bucket.Name)
	bucketVol := b.GetVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config)

	// Handle per-driver implementation for remote storage drivers.
	err = b.driver.DeleteBucket(bucketVol)
	if err != nil {
		return err
	}

	return BucketDBDelete(context.TODO(), b, bucket.ID)
}

// CreateBucketKey creates an object bucket key.
func (b *lxdBackend) CreateBucketKey(projectName string, bucketName string, key api.StorageBucketKeysPost) (*api.StorageBucketKey, error) {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "bucketName": bucketName, "keyName": key.Name, "desc": key.Description, "role": key.Role})
	l.Debug("CreateBucketKey started")
	defer l.Debug("CreateBucketKey finished")

	err := b.isStatusReady()
	if err != nil {
		return nil, err
	}

	if !b.Driver().Info().Buckets {
		return nil, errors.New("Storage pool does not support buckets")
	}

	revert := revert.New()
	defer revert.Fail()

	var bucket *db.StorageBucket
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		bucket, err = tx.GetStoragePoolBucket(ctx, b.id, projectName, false, bucketName)
		return err
	})
	if err != nil {
		return nil, err
	}

	bucketVolName := project.StorageVolume(projectName, bucket.Name)
	bucketVol := b.GetVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config)

	// Create the bucket key on the storage device.
	creds := drivers.S3Credentials{
		AccessKey: key.AccessKey,
		SecretKey: key.SecretKey,
	}

	err = b.driver.ValidateBucketKey(key.Name, creds, key.Role)
	if err != nil {
		return nil, err
	}

	// Handle per-driver implementation for remote storage drivers.
	newCreds, err := b.driver.CreateBucketKey(bucketVol, key.Name, creds, key.Role)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = b.driver.DeleteBucketKey(bucketVol, key.Name) })

	key.AccessKey = newCreds.AccessKey
	key.SecretKey = newCreds.SecretKey

	newKey := api.StorageBucketKey{
		Name:        key.Name,
		Description: key.Description,
		Role:        key.Role,
		AccessKey:   key.AccessKey,
		SecretKey:   key.SecretKey,
	}

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		_, err = tx.CreateStoragePoolBucketKey(ctx, bucket.ID, key)

		return err
	})
	if err != nil {
		return nil, err
	}

	revert.Success()
	return &newKey, err
}

// UpdateBucketKey updates bucket key.
func (b *lxdBackend) UpdateBucketKey(projectName string, bucketName string, keyName string, key api.StorageBucketKeyPut) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "bucketName": bucketName, "keyName": keyName, "desc": key.Description, "role": key.Role})
	l.Debug("UpdateBucketKey started")
	defer l.Debug("UpdateBucketKey finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if !b.Driver().Info().Buckets {
		return errors.New("Storage pool does not support buckets")
	}

	// Get current config to compare what has changed.
	var bucket *db.StorageBucket
	var curBucketKey *db.StorageBucketKey
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		bucket, err = tx.GetStoragePoolBucket(ctx, b.id, projectName, false, bucketName)
		if err != nil {
			return err
		}

		curBucketKey, err = tx.GetStoragePoolBucketKey(ctx, bucket.ID, keyName)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	curBucketKeyEtagHash, err := util.EtagHash(curBucketKey.Etag())
	if err != nil {
		return err
	}

	newBucketKey := api.StorageBucketKey{
		Name:        curBucketKey.Name,
		Role:        key.Role,
		Description: key.Description,
		AccessKey:   key.AccessKey,
		SecretKey:   key.SecretKey,
	}

	newBucketKeyEtagHash, err := util.EtagHash(newBucketKey.Etag())
	if err != nil {
		return err
	}

	if curBucketKeyEtagHash == newBucketKeyEtagHash {
		return nil // Nothing has changed.
	}

	bucketVolName := project.StorageVolume(projectName, bucket.Name)
	bucketVol := b.GetVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config)

	creds := drivers.S3Credentials{
		AccessKey: newBucketKey.AccessKey,
		SecretKey: newBucketKey.SecretKey,
	}

	err = b.driver.ValidateBucketKey(keyName, creds, key.Role)
	if err != nil {
		return err
	}

	// Handle per-driver implementation for remote storage drivers.
	newCreds, err := b.driver.UpdateBucketKey(bucketVol, keyName, creds, key.Role)
	if err != nil {
		return err
	}

	key.AccessKey = newCreds.AccessKey
	key.SecretKey = newCreds.SecretKey

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Update the database record.
		return tx.UpdateStoragePoolBucketKey(ctx, bucket.ID, curBucketKey.ID, key)
	})
	if err != nil {
		return err
	}

	return nil
}

// DeleteBucketKey deletes an object bucket key.
func (b *lxdBackend) DeleteBucketKey(projectName string, bucketName string, keyName string) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "bucketName": bucketName, "keyName": keyName})
	l.Debug("DeleteBucketKey started")
	defer l.Debug("DeleteBucketKey finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if !b.Driver().Info().Buckets {
		return errors.New("Storage pool does not support buckets")
	}

	var bucket *db.StorageBucket
	var bucketKey *db.StorageBucketKey
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		bucket, err = tx.GetStoragePoolBucket(ctx, b.id, projectName, false, bucketName)
		if err != nil {
			return err
		}

		bucketKey, err = tx.GetStoragePoolBucketKey(ctx, bucket.ID, keyName)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Handle per-driver implementation for remote storage drivers.
	bucketVolName := project.StorageVolume(projectName, bucket.Name)
	bucketVol := b.GetVolume(drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config)

	// Delete the bucket key from the storage device.
	err = b.driver.DeleteBucketKey(bucketVol, keyName)
	if err != nil {
		return err
	}

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.DeleteStoragePoolBucketKey(ctx, bucket.ID, bucketKey.ID)
	})
	if err != nil {
		return fmt.Errorf("Failed deleting bucket key from database: %w", err)
	}

	return nil
}

// GetBucketURL returns S3 URL for bucket.
func (b *lxdBackend) GetBucketURL(bucketName string) *url.URL {
	err := b.isStatusReady()
	if err != nil {
		return nil
	}

	if !b.Driver().Info().Buckets {
		return nil
	}

	// Handle per-driver implementation for remote storage drivers.
	return b.driver.GetBucketURL(bucketName)
}

// CreateCustomVolume creates an empty custom volume.
func (b *lxdBackend) CreateCustomVolume(ctx context.Context, projectName string, volName string, desc string, config map[string]string, contentType drivers.ContentType, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "desc": desc, "config": config, "contentType": contentType})
	l.Debug("CreateCustomVolume started")
	defer l.Debug("CreateCustomVolume finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)
	vol := b.GetNewVolume(drivers.VolumeTypeCustom, contentType, volStorageName, config)

	storagePoolSupported := slices.Contains(b.Driver().Info().VolumeTypes, drivers.VolumeTypeCustom)

	if !storagePoolSupported {
		return errors.New("Storage pool does not support custom volume type")
	}

	revert := revert.New()
	defer revert.Fail()

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, projectName, volName, desc, vol.Type(), false, vol.Config(), time.Now().UTC(), time.Time{}, vol.ContentType(), false, false)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, projectName, volName, vol.Type()) })

	// Create the empty custom volume on the storage device.
	err = b.driver.CreateVolume(vol, nil, progressReporter)
	if err != nil {
		return err
	}

	eventCtx := logger.Ctx{"type": vol.Type()}
	if !b.Driver().Info().Remote {
		eventCtx["location"] = b.state.ServerName
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeCreated.Event(ctx, vol, string(vol.Type()), projectName, eventCtx))

	revert.Success()
	return nil
}

// CreateCustomVolumeFromCopy creates a custom volume from an existing custom volume.
// It copies the snapshots from the source volume by default, but can be disabled if requested.
func (b *lxdBackend) CreateCustomVolumeFromCopy(ctx context.Context, projectName, srcProjectName, volName, desc string, config map[string]string, srcPoolName, srcVolName string, snapshots bool, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "srcProjectName": srcProjectName, "volName": volName, "desc": desc, "config": config, "srcPoolName": srcPoolName, "srcVolName": srcVolName, "snapshots": snapshots})
	l.Debug("CreateCustomVolumeFromCopy started")
	defer l.Debug("CreateCustomVolumeFromCopy finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	if srcProjectName == "" {
		srcProjectName = projectName
	}

	// Setup the source pool backend instance.
	var srcPool Pool
	if b.name == srcPoolName {
		srcPool = b // Source and target are in the same pool so share pool var.
	} else {
		// Source is in a different pool to target, so load the pool.
		srcPool, err = LoadByName(b.state, srcPoolName)
		if err != nil {
			return err
		}
	}

	// Check source volume exists and is custom type, and get its config including all of the snapshots.
	srcConfig, err := srcPool.GenerateCustomVolumeBackupConfig(srcProjectName, srcVolName, true, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating copy config of volume %q in pool %q and project %q: %w", srcVolName, srcPoolName, srcProjectName, err)
	}

	customVol, err := srcConfig.CustomVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the custom volume: %w", err)
	}

	// Use the source volume's config if not supplied.
	if config == nil {
		config = customVol.Config
	}

	// Use the source volume's description if not supplied.
	if desc == "" {
		desc = customVol.Description
	}

	contentDBType, err := cluster.StoragePoolVolumeContentTypeFromName(customVol.ContentType)
	if err != nil {
		return err
	}

	// Get the source volume's content type.
	contentType := VolumeDBContentTypeToContentType(contentDBType)

	storagePoolSupported := slices.Contains(b.Driver().Info().VolumeTypes, drivers.VolumeTypeCustom)

	if !storagePoolSupported {
		return errors.New("Storage pool does not support custom volume type")
	}

	// Use the information from the backup config to create a list of all the source volume's snapshots.
	// This way we don't have to retrieve them separately from the database.
	sourceSnapshots := make([]drivers.Volume, 0, len(customVol.Snapshots))
	for i, sourceSnap := range customVol.Snapshots {
		if sourceSnap == nil {
			return fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
		}

		snapshotName := drivers.GetSnapshotVolumeName(customVol.Name, sourceSnap.Name)
		snapshotStorageName := project.StorageVolume(srcProjectName, snapshotName)
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(drivers.VolumeTypeCustom, contentType, snapshotStorageName, sourceSnap.Config))
	}

	// Unset the snapshots in the backup config if not requested by the caller.
	// Those were only required to create the list of source volume snapshots.
	if !snapshots {
		customVol.Snapshots = nil
	}

	// If we are copying snapshots, retrieve a list of snapshots from source volume.
	var snapshotNames []string
	if snapshots {
		snapshotNames = make([]string, 0, len(customVol.Snapshots))
		for i, snapshot := range customVol.Snapshots {
			if snapshot == nil {
				return fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
			}

			snapshotNames = append(snapshotNames, snapshot.Name)
		}
	}

	revert := revert.New()
	defer revert.Fail()

	// Get the src volume name on storage.
	srcVolStorageName := project.StorageVolume(srcProjectName, customVol.Name)
	srcVol := srcPool.GetVolume(drivers.VolumeTypeCustom, contentType, srcVolStorageName, customVol.Config)

	// If the source and target are in the same pool then use CreateVolumeFromCopy rather than
	// migration system as it will be quicker.
	if srcPool == b {
		l.Debug("CreateCustomVolumeFromCopy same-pool mode detected")

		// Get the volume name on storage.
		volStorageName := project.StorageVolume(projectName, volName)
		vol := b.GetNewVolume(drivers.VolumeTypeCustom, contentType, volStorageName, config)

		// Validate config and create database entry for new storage volume.
		err = VolumeDBCreate(b, projectName, volName, desc, vol.Type(), false, vol.Config(), time.Now().UTC(), time.Time{}, vol.ContentType(), false, true)
		if err != nil {
			return err
		}

		revert.Add(func() { _ = VolumeDBDelete(b, projectName, volName, vol.Type()) })

		targetSnapshots := make([]drivers.Volume, 0, len(snapshotNames))

		// Create database entries for new storage volume snapshots.
		for i, snapName := range snapshotNames {
			newSnapshotName := drivers.GetSnapshotVolumeName(volName, snapName)
			var volumeSnapExpiryDate time.Time
			if customVol.Snapshots[i].ExpiresAt != nil {
				volumeSnapExpiryDate = *customVol.Snapshots[i].ExpiresAt
			}

			// Create a new snapshot volume with its own config and UUID.
			snapVol := b.GetNewVolume(vol.Type(), contentType, newSnapshotName, customVol.Snapshots[i].Config)

			// Validate config and create database entry for new storage volume.
			err = VolumeDBCreate(b, projectName, newSnapshotName, customVol.Snapshots[i].Description, vol.Type(), true, snapVol.Config(), customVol.Snapshots[i].CreatedAt, volumeSnapExpiryDate, vol.ContentType(), false, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, projectName, newSnapshotName, vol.Type()) })

			newSnapshotStorageName := project.StorageVolume(projectName, newSnapshotName)
			targetSnapshots = append(targetSnapshots, b.GetVolume(drivers.VolumeTypeCustom, contentType, newSnapshotStorageName, snapVol.Config()))
		}

		volCopy := drivers.NewVolumeCopy(vol, targetSnapshots...)
		srcVolCopy := drivers.NewVolumeCopy(srcVol, sourceSnapshots...)

		err = b.driver.CreateVolumeFromCopy(volCopy, srcVolCopy, false, progressReporter)
		if err != nil {
			return err
		}

		eventCtx := logger.Ctx{"type": vol.Type()}
		if !b.Driver().Info().Remote {
			eventCtx["location"] = b.state.ServerName
		}

		b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeCreated.Event(ctx, vol, string(vol.Type()), projectName, eventCtx))

		revert.Success()
		return nil
	}

	// We are copying volumes between storage pools so use migration system as it will be able
	// to negotiate a common transfer method between pool types.
	l.Debug("CreateCustomVolumeFromCopy cross-pool mode detected")

	// Negotiate the migration type to use.
	offeredTypes := srcPool.MigrationTypes(contentType, false, snapshots)
	offerHeader := migration.TypesToHeader(offeredTypes...)
	migrationTypes, err := migration.MatchTypes(offerHeader, FallbackMigrationType(contentType), b.MigrationTypes(contentType, false, snapshots))
	if err != nil {
		return fmt.Errorf("Failed negotiating copy migration type: %w", err)
	}

	// If we're copying block volumes, the target block volume needs to be
	// at least the size of the source volume, otherwise we'll run into
	// "no space left on device".
	var volSize int64

	if drivers.IsContentBlock(contentType) {
		err = srcVol.MountTask(func(_ string, _ ioprogress.ProgressReporter) error {
			srcPoolBackend, ok := srcPool.(*lxdBackend)
			if !ok {
				return errors.New("Pool is not a lxdBackend")
			}

			volDiskPath, err := srcPoolBackend.driver.GetVolumeDiskPath(srcVol)
			if err != nil {
				return err
			}

			volSize, err = block.DiskSizeBytes(volDiskPath)
			if err != nil {
				return err
			}

			return nil
		}, nil)
		if err != nil {
			return err
		}
	}

	ctx, cancel := context.WithCancel(ctx)

	// Use in-memory pipe pair to simulate a connection between the sender and receiver.
	aEnd, bEnd := memorypipe.NewPipePair(ctx)

	// Run sender and receiver in separate go routines to prevent deadlocks.
	aEndErrCh := make(chan error, 1)
	bEndErrCh := make(chan error, 1)
	go func() {
		err := srcPool.MigrateCustomVolume(srcProjectName, aEnd, &migration.VolumeSourceArgs{
			IndexHeaderVersion: migration.IndexHeaderVersion,
			Name:               customVol.Name,
			Snapshots:          snapshotNames,
			MigrationType:      migrationTypes[0],
			TrackProgress:      true, // Do use a progress tracker on sender.
			ContentType:        string(contentType),
			Info:               &migration.Info{Config: srcConfig},
			VolumeOnly:         !snapshots,
		}, progressReporter)

		if err != nil {
			cancel()
		}

		aEndErrCh <- err
	}()

	go func() {
		err := b.CreateCustomVolumeFromMigration(ctx, projectName, bEnd, migration.VolumeTargetArgs{
			IndexHeaderVersion: migration.IndexHeaderVersion,
			Name:               volName,
			Description:        desc,
			Config:             config,
			Snapshots:          snapshotNames,
			MigrationType:      migrationTypes[0],
			TrackProgress:      false, // Do not use a progress tracker on receiver.
			ContentType:        string(contentType),
			VolumeSize:         volSize, // Block size setting override.
			VolumeOnly:         !snapshots,
		}, progressReporter)

		if err != nil {
			cancel()
		}

		bEndErrCh <- err
	}()

	// Capture errors from the sender and receiver from their result channels.
	errs := []error{}
	aEndErr := <-aEndErrCh
	if aEndErr != nil {
		_ = aEnd.Close()
		errs = append(errs, aEndErr)
	}

	bEndErr := <-bEndErrCh
	if bEndErr != nil {
		errs = append(errs, bEndErr)
	}

	cancel()

	if len(errs) > 0 {
		return fmt.Errorf("Create custom volume from copy failed: %v", errs)
	}

	revert.Success()
	return nil
}

// migrationIndexHeaderSend sends the migration index header to target and waits for confirmation of receipt.
func (b *lxdBackend) migrationIndexHeaderSend(l logger.Logger, indexHeaderVersion uint32, conn io.ReadWriteCloser, info *migration.Info) (*migration.InfoResponse, error) {
	infoResp := migration.InfoResponse{}

	// Send migration index header frame to target if applicable and wait for receipt.
	if indexHeaderVersion > 0 {
		// In case the remote is using header version 1,
		// rewrite from the new to the old format to stay backwards compatible.
		if indexHeaderVersion == 1 {
			var err error

			// Don't pass the index header version directly to ConvertFormat.
			// The version of the index header might diverge from the backup metadata version.
			info.Config, err = backup.ConvertFormat(info.Config, api.BackupMetadataVersion1)
			if err != nil {
				return nil, fmt.Errorf("Failed converting backup config to version %d: %w", api.BackupMetadataVersion1, err)
			}
		}

		headerJSON, err := json.Marshal(info)
		if err != nil {
			return nil, fmt.Errorf("Failed encoding migration index header: %w", err)
		}

		_, err = conn.Write(headerJSON)
		if err != nil {
			return nil, fmt.Errorf("Failed sending migration index header: %w", err)
		}

		err = conn.Close() // End the frame.
		if err != nil {
			return nil, fmt.Errorf("Failed closing migration index header frame: %w", err)
		}

		l.Debug("Sent migration index header, waiting for response", logger.Ctx{"version": indexHeaderVersion})

		respBuf, err := migration.ReadFrame(conn)
		if err != nil {
			return nil, fmt.Errorf("Failed reading migration index header: %w", err)
		}

		err = json.Unmarshal(respBuf, &infoResp)
		if err != nil {
			return nil, fmt.Errorf("Failed decoding migration index header response: %w", err)
		}

		respErr := infoResp.Err()
		if respErr != nil {
			return nil, fmt.Errorf("Failed negotiating migration options: %w", respErr)
		}

		l.Info("Received migration index header response", logger.Ctx{"response": fmt.Sprintf("%+v", infoResp), "version": indexHeaderVersion})
	}

	return &infoResp, nil
}

// migrationIndexHeaderReceive receives migration index header from source and sends confirmation of receipt.
// Returns the received source index header info.
// The optional check runs on the decoded header before the response is sent, so a refusal reaches the source
// as the response's error rather than as a dropped connection.
func (b *lxdBackend) migrationIndexHeaderReceive(l logger.Logger, indexHeaderVersion uint32, conn io.ReadWriteCloser, refresh bool, check func(*migration.Info) error) (*migration.Info, error) {
	info := migration.Info{}

	// Receive index header from source if applicable and respond confirming receipt.
	if indexHeaderVersion > 0 {
		l.Debug("Waiting for migration index header", logger.Ctx{"version": indexHeaderVersion})

		buf, err := migration.ReadFrame(conn)
		if err != nil {
			return nil, fmt.Errorf("Failed reading migration index header: %w", err)
		}

		err = json.Unmarshal(buf, &info)
		if err != nil {
			return nil, fmt.Errorf("Failed decoding migration index header: %w", err)
		}

		l.Info("Received migration index header, sending response", logger.Ctx{"version": indexHeaderVersion})

		infoResp := migration.InfoResponse{StatusCode: http.StatusOK, Refresh: &refresh}

		var checkErr error
		if check != nil {
			checkErr = check(&info)
			if checkErr != nil {
				infoResp = migration.InfoResponse{StatusCode: http.StatusBadRequest, Error: checkErr.Error()}
			}
		}

		headerJSON, err := json.Marshal(infoResp)
		if err != nil {
			return nil, fmt.Errorf("Failed encoding migration index header response: %w", err)
		}

		_, err = conn.Write(headerJSON)
		if err != nil {
			return nil, fmt.Errorf("Failed sending migration index header response: %w", err)
		}

		err = conn.Close() // End the frame.
		if err != nil {
			return nil, fmt.Errorf("Failed closing migration index header response frame: %w", err)
		}

		if checkErr != nil {
			return nil, checkErr
		}

		// In all cases upgrade the format into the new one.
		info.Config, err = backup.ConvertFormat(info.Config, api.BackupMetadataVersion2)
		if err != nil {
			return nil, fmt.Errorf("Failed converting backup config to version %d: %w", api.BackupMetadataVersion2, err)
		}

		l.Debug("Sent migration index header response", logger.Ctx{"version": indexHeaderVersion})
	}

	return &info, nil
}

// MigrateCustomVolume sends a volume for migration.
func (b *lxdBackend) MigrateCustomVolume(projectName string, conn io.ReadWriteCloser, args *migration.VolumeSourceArgs, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": args.Name, "args": fmt.Sprintf("%+v", args)})
	l.Debug("MigrateCustomVolume started")
	defer l.Debug("MigrateCustomVolume finished")

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, args.Name)

	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(args.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	if args.Info == nil {
		return errors.New("Migration info required")
	}

	if args.Info.Config == nil {
		return errors.New("Migration config required")
	}

	customVol, err := args.Info.Config.CustomVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the custom volume: %w", err)
	}

	if customVol.Config == nil {
		return errors.New("Volume config is required")
	}

	if len(args.Snapshots) != len(customVol.Snapshots) {
		return fmt.Errorf("Requested snapshots count (%d) does not match volume snapshot config count (%d)", len(args.Snapshots), len(customVol.Snapshots))
	}

	// Send migration index header frame with volume info and wait for receipt.
	resp, err := b.migrationIndexHeaderSend(l, args.IndexHeaderVersion, conn, args.Info)
	if err != nil {
		return err
	}

	if resp.Refresh != nil {
		args.Refresh = *resp.Refresh
	}

	vol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, customVol.Config)

	// Retrieve a list of snapshots.
	allSourceSnapshots, err := VolumeDBSnapshotsGet(b, projectName, args.Name, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	sourceSnapshots := make([]drivers.Volume, 0, len(allSourceSnapshots))
	for _, sourceSnapshot := range allSourceSnapshots {
		snapshotStorageName := project.StorageVolume(projectName, sourceSnapshot.Name)
		sourceSnapshots = append(sourceSnapshots, b.GetVolume(drivers.VolumeTypeCustom, contentType, snapshotStorageName, sourceSnapshot.Config))
	}

	volCopy := drivers.NewVolumeCopy(vol, sourceSnapshots...)

	err = b.driver.MigrateVolume(volCopy, conn, args, progressReporter)
	if err != nil {
		return err
	}

	return nil
}

// CreateCustomVolumeFromMigration receives a volume being migrated.
func (b *lxdBackend) CreateCustomVolumeFromMigration(ctx context.Context, projectName string, conn io.ReadWriteCloser, args migration.VolumeTargetArgs, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": args.Name, "args": fmt.Sprintf("%+v", args)})
	l.Debug("CreateCustomVolumeFromMigration started")
	defer l.Debug("CreateCustomVolumeFromMigration finished")

	err := b.isStatusReady()
	if err != nil {
		return err
	}

	storagePoolSupported := slices.Contains(b.Driver().Info().VolumeTypes, drivers.VolumeTypeCustom)

	if !storagePoolSupported {
		return errors.New("Storage pool does not support custom volume type")
	}

	// The snapshot names come from the migration source and name the mount paths of the received
	// snapshots, so refuse any name the snapshot API would not accept before a record or a path is made.
	for _, snapName := range args.Snapshots {
		err = drivers.ValidVolumeName(snapName)
		if err != nil {
			return fmt.Errorf("Invalid snapshot name %q: %w", snapName, err)
		}
	}

	// Refuse snapshots from the migration source for content types that do not support them.
	contentType := drivers.ContentType(args.ContentType)
	if len(args.Snapshots) > 0 && contentType != drivers.ContentTypeFS && contentType != drivers.ContentTypeBlock {
		return fmt.Errorf("Volume of content type %q does not support snapshots", contentType)
	}

	var volumeConfig map[string]string

	// Check if the volume exists in database.
	dbVol, err := VolumeDBGet(b, projectName, args.Name, drivers.VolumeTypeCustom)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	// Prefer using existing volume config (to allow mounting existing volume correctly).
	if dbVol != nil {
		// A refresh writes into the existing volume, which only works when both sides agree on its content type.
		if dbVol.ContentType != args.ContentType {
			return api.StatusErrorf(http.StatusBadRequest, "Custom volume %q has content type %q on the target but %q on the source", args.Name, dbVol.ContentType, args.ContentType)
		}

		volumeConfig = dbVol.Config
	} else {
		volumeConfig = args.Config
	}

	// Check if the volume exists on storage.
	var vol drivers.Volume
	volStorageName := project.StorageVolume(projectName, args.Name)
	// A metadata-only receive loads the existing volume as a refresh does, so the record keeps the
	// leader's volatile.uuid.
	if args.Refresh || args.MetadataOnly {
		vol = b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(args.ContentType), volStorageName, volumeConfig)
	} else {
		vol = b.GetNewVolume(drivers.VolumeTypeCustom, drivers.ContentType(args.ContentType), volStorageName, volumeConfig)
	}

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	// A metadata-only receive creates the records of a volume Ceph has already mirrored, so the
	// volume must exist.
	if args.MetadataOnly && !volExists {
		return fmt.Errorf("Metadata-only migration requires volume %q to already exist on storage pool %q", vol.Name(), b.name)
	}

	// Check for inconsistencies between database and storage before continuing.
	// A volume on storage without a database record is normally an inconsistency. On a metadata-only
	// receive it is expected on the first run, because Ceph mirrored the volume and this receive
	// creates its record, so the error is skipped.
	if dbVol == nil && volExists && !args.MetadataOnly {
		return errors.New("Volume already exists on storage but not in database")
	}

	if dbVol != nil && !volExists {
		return fmt.Errorf("Volume %q exists in database on member %q but not on storage, this may be an orphaned entry from a previous failed migration. Refer to the how-to guide on recovering orphaned volume entries in the documentation", args.Name, dbVol.Location)
	}

	// Disable refresh mode if volume doesn't exist yet.
	// Unlike in CreateInstanceFromMigration there is no existing check for if the volume exists, so we must do
	// it here and disable refresh mode if the volume doesn't exist.
	// On a metadata-only receive the volume exists and its record does not, so the record is created.
	if args.Refresh && !volExists {
		args.Refresh = false
	} else if !args.Refresh && volExists && !args.MetadataOnly {
		return errors.New("Cannot create volume, already exists on migration target storage")
	}

	// The refresh writes the volume, and the bitmaps persisted at the last stop do not record its writes.
	// A metadata-only receive writes the records only.
	if args.Refresh && !args.MetadataOnly && dbVol != nil {
		err = b.deleteRefreshedVolumeBitmaps(projectName, dbVol)
		if err != nil {
			return err
		}
	}

	// VolumeSize is set to the actual size of the underlying block device.
	// The target should use this value if present, otherwise it might get an error like
	// "no space left on device".
	if args.VolumeSize > 0 {
		vol.SetConfigSize(strconv.FormatInt(args.VolumeSize, 10))
	}

	// Receive index header from source if applicable and respond confirming receipt.
	// This will also let the source know whether to actually perform a refresh, as the target
	// will set Refresh to false if the volume doesn't exist.
	srcInfo, err := b.migrationIndexHeaderReceive(l, args.IndexHeaderVersion, conn, args.Refresh, nil)
	if err != nil {
		return err
	}

	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, projectName)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	revert := revert.New()
	defer revert.Fail()

	if !args.Refresh {
		// Validate config and create database entry for new storage volume.
		// Strip unsupported config keys (in case the export was made from a different type of storage pool).
		err = VolumeDBCreate(b, projectName, args.Name, args.Description, vol.Type(), false, vol.Config(), time.Now().UTC(), time.Time{}, vol.ContentType(), true, true)
		if err != nil {
			return err
		}

		revert.Add(func() { _ = VolumeDBDelete(b, projectName, args.Name, vol.Type()) })
	}

	if len(args.Snapshots) > 0 {
		// Create database entries for new storage volume snapshots.
		for _, snapName := range args.Snapshots {
			newSnapshotName := drivers.GetSnapshotVolumeName(args.Name, snapName)

			snapConfig := vol.Config() // Use parent volume config by default.
			snapDescription := args.Description
			snapExpiryDate := time.Time{}
			snapCreationDate := time.Time{}

			// If the source snapshot config is available, use that.
			if srcInfo != nil && srcInfo.Config != nil {
				customVol, err := srcInfo.Config.CustomVolume()
				if err != nil {
					return fmt.Errorf("Failed getting the custom volume: %w", err)
				}

				for i, srcSnap := range customVol.Snapshots {
					if srcSnap == nil {
						return fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
					}

					if srcSnap.Name != snapName {
						continue
					}

					snapConfig = srcSnap.Config
					snapDescription = srcSnap.Description

					if srcSnap.ExpiresAt != nil {
						snapExpiryDate = *srcSnap.ExpiresAt
					}

					snapCreationDate = srcSnap.CreatedAt

					break
				}
			}

			// Create a new snapshot volume with its own config and UUID.
			snapVol := b.GetNewVolume(vol.Type(), vol.ContentType(), newSnapshotName, snapConfig)

			// Validate config and create database entry for new storage volume.
			// Strip unsupported config keys (in case the export was made from a different type of storage pool).
			err = VolumeDBCreate(b, projectName, newSnapshotName, snapDescription, vol.Type(), true, snapVol.Config(), snapCreationDate, snapExpiryDate, vol.ContentType(), true, true)
			if err != nil {
				return err
			}

			revert.Add(func() { _ = VolumeDBDelete(b, projectName, newSnapshotName, vol.Type()) })
		}
	}

	// Retrieve a list of target volume snapshots.
	allTargetSnapshots, err := VolumeDBSnapshotsGet(b, projectName, args.Name, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	targetSnapshots := make([]drivers.Volume, 0, len(allTargetSnapshots))
	for _, targetSnapshot := range allTargetSnapshots {
		snapshotStorageName := project.StorageVolume(projectName, targetSnapshot.Name)
		targetSnapshots = append(targetSnapshots, b.GetVolume(drivers.VolumeTypeCustom, vol.ContentType(), snapshotStorageName, targetSnapshot.Config))
	}

	volCopy := drivers.NewVolumeCopy(vol, targetSnapshots...)

	err = b.driver.CreateVolumeFromMigration(volCopy, conn, args, nil, progressReporter)
	if err != nil {
		return err
	}

	eventCtx := logger.Ctx{"type": vol.Type()}
	if !b.Driver().Info().Remote {
		eventCtx["location"] = b.state.ServerName
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeCreated.Event(ctx, vol, string(vol.Type()), projectName, eventCtx))

	revert.Success()
	return nil
}

// RenameCustomVolume renames a custom volume and its snapshots.
func (b *lxdBackend) RenameCustomVolume(ctx context.Context, projectName string, volName string, newVolName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "newVolName": newVolName})
	l.Debug("RenameCustomVolume started")
	defer l.Debug("RenameCustomVolume finished")

	if shared.IsSnapshot(volName) {
		return errors.New("Volume name cannot be a snapshot")
	}

	if shared.IsSnapshot(newVolName) {
		return errors.New("New volume name cannot be a snapshot")
	}

	// Silence the static analysis tool
	err := drivers.ValidVolumeName(newVolName)
	if err != nil {
		return fmt.Errorf("Invalid volume name %q: %w", newVolName, err)
	}

	revert := revert.New()
	defer revert.Fail()

	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Rename each snapshot to have the new parent volume prefix.
	snapshots, err := VolumeDBSnapshotsGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	for _, srcSnapshot := range snapshots {
		_, snapName, _ := api.GetParentAndSnapshotName(srcSnapshot.Name)
		newSnapVolName := drivers.GetSnapshotVolumeName(newVolName, snapName)
		err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.RenameStoragePoolVolume(ctx, projectName, srcSnapshot.Name, newSnapVolName, cluster.StoragePoolVolumeTypeCustom, b.ID())
		})
		if err != nil {
			return err
		}

		revert.Add(func() {
			_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.RenameStoragePoolVolume(ctx, projectName, newSnapVolName, srcSnapshot.Name, cluster.StoragePoolVolumeTypeCustom, b.ID())
			})
		})
	}

	var backups []db.StoragePoolVolumeBackup

	// Rename each backup to have the new parent volume prefix.
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		backups, err = tx.GetStoragePoolVolumeBackups(ctx, projectName, volName, b.ID())
		return err
	})
	if err != nil {
		return err
	}

	for _, br := range backups {
		backupRow := br // Local var for revert.
		_, backupName, _ := api.GetParentAndSnapshotName(backupRow.Name)
		newVolBackupName := drivers.GetSnapshotVolumeName(newVolName, backupName)
		volBackup := backup.NewVolumeBackup(b.state, projectName, b.name, volName, backupRow.ID, backupRow.Name, backupRow.CreationDate, backupRow.ExpiryDate, backupRow.VolumeOnly, backupRow.OptimizedStorage)
		err = volBackup.Rename(newVolBackupName)
		if err != nil {
			return fmt.Errorf("Failed renaming backup %q to %q: %w", backupRow.Name, newVolBackupName, err)
		}

		revert.Add(func() {
			_ = volBackup.Rename(backupRow.Name)
		})
	}

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.RenameStoragePoolVolume(ctx, projectName, volName, newVolName, cluster.StoragePoolVolumeTypeCustom, b.ID())
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.RenameStoragePoolVolume(ctx, projectName, newVolName, volName, cluster.StoragePoolVolumeTypeCustom, b.ID())
		})
	})

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)
	newVolStorageName := project.StorageVolume(projectName, newVolName)

	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), volStorageName, volume.Config)

	err = b.driver.RenameVolume(vol, newVolStorageName, progressReporter)
	if err != nil {
		return err
	}

	vol = b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), newVolStorageName, nil)
	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeRenamed.Event(ctx, vol, string(vol.Type()), projectName, logger.Ctx{"old_name": volName}))

	revert.Success()
	return nil
}

// detectChangedConfig returns the config that has changed between current and new config maps.
// Also returns a boolean indicating whether all of the changed keys start with "user.".
// Deleted keys will be returned as having an empty string value.
func (b *lxdBackend) detectChangedConfig(curConfig, newConfig map[string]string) (map[string]string, bool) {
	// Diff the configurations.
	changedConfig := make(map[string]string)
	userOnly := true
	for key := range curConfig {
		if curConfig[key] != newConfig[key] {
			if !strings.HasPrefix(key, "user.") {
				userOnly = false
			}

			changedConfig[key] = newConfig[key] // Will be empty string on deleted keys.
		}
	}

	for key := range newConfig {
		if curConfig[key] != newConfig[key] {
			if !strings.HasPrefix(key, "user.") {
				userOnly = false
			}

			changedConfig[key] = newConfig[key]
		}
	}

	return changedConfig, userOnly
}

func allowRemoveSecurityShared(s *state.State, projectName string, volume *api.StorageVolume) error {
	err := VolumeUsedByProfileDevices(s, volume.Pool, projectName, volume, func(_ int64, _ api.Profile, _ api.Project, _ []string) error {
		return errors.New("Cannot disable security.shared on block storage volume as it is attached to profile(s)")
	})
	if err != nil {
		return err
	}

	usedByInstances := 0

	err = VolumeUsedByInstanceDevices(s, volume.Pool, projectName, volume, true, func(inst db.InstanceArgs, _ api.Project, _ []string) error {
		// Don't consider a virtual-machine to be using its root volume if security.protection.start=true
		if volume.Type == cluster.StoragePoolVolumeTypeNameVM && inst.Type == instancetype.VM && volume.Project == inst.Project && volume.Name == inst.Name {
			apiInst, err := inst.ToAPI()
			if err != nil {
				return err
			}

			apiInst.ExpandedConfig = instancetype.ExpandInstanceConfig(s.GlobalConfig.Dump(), apiInst.Config, inst.Profiles)

			if shared.IsTrue(apiInst.ExpandedConfig["security.protection.start"]) {
				return nil
			}
		}

		usedByInstances++

		if usedByInstances > 1 {
			return errors.New("Cannot disable security.shared on block storage volume as it is attached to more than one instance")
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// UpdateCustomVolume applies the supplied config to the custom volume.
func (b *lxdBackend) UpdateCustomVolume(ctx context.Context, projectName string, volName string, newDesc string, newConfig map[string]string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "newDesc": newDesc, "newConfig": newConfig})
	l.Debug("UpdateCustomVolume started")
	defer l.Debug("UpdateCustomVolume finished")

	if shared.IsSnapshot(volName) {
		return api.NewStatusError(http.StatusBadRequest, "Volume name cannot be a snapshot")
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	// Serialize updates, so that one cannot record a config that another has since changed on storage.
	unlock, err := locking.Lock(ctx, drivers.OperationLockName("UpdateCustomVolume", b.name, drivers.VolumeTypeCustom, "", volStorageName))
	if err != nil {
		return err
	}

	defer unlock()

	// Get current config to compare what has changed.
	curVol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Get content type.
	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(curVol.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	// Validate config.
	newVol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, newConfig)
	err = b.driver.ValidateVolume(newVol, false)
	if err != nil {
		return err
	}

	// Apply config changes if there are any.
	changedConfig, userOnly := b.detectChangedConfig(curVol.Config, newConfig)

	// Exit if neither the config nor the description got changed as it's a noop.
	if len(changedConfig) == 0 && newDesc == curVol.Description {
		return nil
	}

	var instances []instance.Instance
	instanceDevices := make(map[instance.Instance][]string)
	err = VolumeUsedByInstanceDevices(b.state, b.name, projectName, &curVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		_, ok := changedConfig["security.shifted"]
		// Confirm that no running instances are using it when changing shifted state.
		if ok && inst.IsRunning() {
			return api.NewStatusError(http.StatusBadRequest, "Cannot modify shifting with running instances using the volume")
		}

		instances = append(instances, inst)
		instanceDevices[inst] = usedByDevices
		return nil
	})
	if err != nil {
		return err
	}

	if len(changedConfig) != 0 {
		// Forbid changing the config for ISO custom volumes as they are read-only.
		if contentType == drivers.ContentTypeISO {
			return api.NewStatusError(http.StatusBadRequest, "Custom ISO volume config cannot be changed")
		}

		// Check immutable custom volume config keys are unchanged.
		for _, key := range customVolumeConfigPolicy.Immutable {
			_, changed := changedConfig[key]
			if changed {
				return api.NewStatusError(http.StatusBadRequest, fmt.Sprintf(`Custom volume %q property cannot be changed`, key))
			}
		}

		isBlock := curVol.ContentType == cluster.StoragePoolVolumeContentTypeNameBlock
		sharedEnabled := false
		sharedVolume, ok := changedConfig["security.shared"]
		if ok && isBlock {
			if shared.IsFalseOrEmpty(sharedVolume) {
				err = allowRemoveSecurityShared(b.state, projectName, &curVol.StorageVolume)
				if err != nil {
					return err
				}
			} else {
				sharedEnabled = true

				// Enabling security.shared lets another instance write to the volume, which an NBD
				// export assumes it has exclusive access to.
				// The export holds the volume's NBD lock.
				// Refuse the change while it is held, and keep the lock for the rest of the update
				// to keep an export from starting.
				// A stopped instance cannot start while the lock is held.
				lockName := nbdVolumeLockName(b.nbdVolumeLockMember(), b.name, projectName, volName)
				unlock := locking.TryLock(lockName)
				if unlock == nil {
					return nbdConflictError(b.state, lockName, fmt.Sprintf("volume %q", b.name+"/"+volName))
				}

				defer unlock()
			}
		}

		_, sizeChanged := changedConfig["size"]
		sizeChanged = sizeChanged && isBlock

		// Enabling security.shared and resizing the volume delete its bitmaps, which a snapshot
		// with a bitmap in progress creates while it holds the operation of the attached running
		// instance.
		// Both changes are refused while such a snapshot runs, and hold the operation for the rest
		// of the update to keep one from starting.
		if sharedEnabled || sizeChanged {
			for _, inst := range instances {
				if !inst.IsRunning() {
					continue
				}

				op, err := operationlock.Create(inst.Project().Name, inst.Name(), operationlock.ActionUpdate, false, false)
				if err != nil {
					return err
				}

				defer op.Done(nil)
			}

			err = b.commitAttachedVolumeDiskOverlays(instanceDevices)
			if err != nil {
				return err
			}

			// The bitmaps record the writes of the attached virtual machine only, and another
			// instance can write to a shared volume.
			// A resize changes the size of the volume, which its bitmaps and volume metadata image must match.
			// The next snapshot with a bitmap creates the image again.
			action := "resize the volume"
			if sharedEnabled {
				action = "enable security.shared"
			}

			err = b.deleteAttachedVolumeBitmaps(curVol, instanceDevices, action)
			if err != nil {
				return err
			}
		}

		curVol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, curVol.Config)
		if !userOnly {
			err = b.driver.UpdateVolume(curVol, changedConfig)
			if err != nil {
				if errors.Is(err, drivers.ErrInUse) {
					return api.StatusErrorf(http.StatusLocked, "%w", err)
				}

				return err
			}
		}
	}

	// Unset idmap keys if volume is unmapped.
	if shared.IsTrue(newConfig["security.unmapped"]) {
		unmappedVolumeIDMapPolicy.Apply(newConfig, nil)
	}

	revert := revert.New()
	defer revert.Fail()

	// Add the backup file revert before changing the DB record.
	// This ensures the updated DB entry is reverted before trying to reset the file.
	revert.Add(func() {
		// Reset the instance backup file if the custom volume update didn't succeed.
		_ = b.UpdateCustomVolumeBackupFiles(projectName, volName, true, instances, progressReporter)
	})

	// Update the database.
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.UpdateStoragePoolVolume(ctx, projectName, volName, cluster.StoragePoolVolumeTypeCustom, b.ID(), newDesc, newConfig)
	})
	if err != nil {
		return err
	}

	// Once the storage has been changed, keep the new config in the database so that it matches the
	// volume, which the project limits account for.
	if len(changedConfig) == 0 || userOnly {
		revert.Add(func() {
			// Update the custom volume with its old config.
			_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpdateStoragePoolVolume(ctx, projectName, volName, cluster.StoragePoolVolumeTypeCustom, b.ID(), curVol.Description, curVol.Config)
			})
		})
	}

	// Update the instance's backup files.
	err = b.UpdateCustomVolumeBackupFiles(projectName, volName, true, instances, progressReporter)
	if err != nil {
		return err
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeUpdated.Event(ctx, newVol, string(newVol.Type()), projectName, nil))

	revert.Success()
	return nil
}

// commitAttachedVolumeDiskOverlays commits the overlays that a failed commit left on the disks a
// custom volume is attached through, before the volume metadata image of the volume is deleted
// together with its overlay.
func (b *lxdBackend) commitAttachedVolumeDiskOverlays(instanceDevices map[instance.Instance][]string) error {
	for inst, deviceNames := range instanceDevices {
		if inst.Type() != instancetype.VM || inst.Location() != b.state.ServerName {
			continue
		}

		err := inst.CommitDiskOverlays(deviceNames)
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteAttachedVolumeSnapshotBitmaps removes from a custom volume the bitmaps created with its
// volume snapshot of the given UUID, on every virtual machine and disk device the volume is
// attached through.
// These are the bitmaps named after the instance snapshots that record the volume snapshot in
// volatile.attached_volumes.
// A virtual machine on another member is skipped, and the bitmaps are removed by its next snapshot with a bitmap.
func (b *lxdBackend) deleteAttachedVolumeSnapshotBitmaps(instanceDevices map[instance.Instance][]string, snapshotUUID string) error {
	for inst, deviceNames := range instanceDevices {
		if inst.Type() != instancetype.VM {
			continue
		}

		if inst.Location() != b.state.ServerName {
			b.logger.Warn("Skipping bitmap removal of a virtual machine on another cluster member", logger.Ctx{"instance": inst.Name(), "location": inst.Location(), "snapshotUUID": snapshotUUID})
			continue
		}

		snapshots, err := inst.Snapshots()
		if err != nil {
			return err
		}

		for _, snapshot := range snapshots {
			value := snapshot.LocalConfig()["volatile.attached_volumes"]
			if value == "" {
				continue
			}

			var attachedVolumes map[string]string
			err = json.Unmarshal([]byte(value), &attachedVolumes)
			if err != nil {
				return fmt.Errorf(`Failed parsing "volatile.attached_volumes" of snapshot %q: %w`, snapshot.Name(), err)
			}

			if !slices.Contains(slices.Collect(maps.Values(attachedVolumes)), snapshotUUID) {
				continue
			}

			_, snapName, _ := api.GetParentAndSnapshotName(snapshot.Name())
			for _, deviceName := range deviceNames {
				err = inst.DeleteDiskBitmap(deviceName, snapName)
				if err != nil {
					return fmt.Errorf("Failed deleting bitmap %q: %w", snapName, err)
				}
			}
		}
	}

	return nil
}

// deleteAttachedVolumeBitmaps deletes the bitmaps of a custom volume from every virtual machine
// and disk device the volume is attached through, before the volume is written by something other
// than that virtual machine or once another instance can write to it.
// Only the member of a virtual machine can access its QEMU process and config volume.
// The request is therefore refused for a virtual machine on another member when the volume can
// have bitmaps, and action names the request in that error.
func (b *lxdBackend) deleteAttachedVolumeBitmaps(vol *db.StorageVolume, instanceDevices map[instance.Instance][]string, action string) error {
	// Only a block volume that is not shared has bitmaps, and only while changed block tracking is enabled.
	hasBitmaps := features.IsEnabled(features.ChangedBlockTracking) && vol.ContentType == cluster.StoragePoolVolumeContentTypeNameBlock && shared.IsFalseOrEmpty(vol.Config["security.shared"])

	for inst, deviceNames := range instanceDevices {
		if inst.Type() != instancetype.VM {
			continue
		}

		if inst.Location() != b.state.ServerName {
			if !hasBitmaps {
				continue
			}

			return api.StatusErrorf(http.StatusBadRequest, "Volume is attached to virtual machine %q, %s with its cluster member %q as the target", inst.Name(), action, inst.Location())
		}

		for _, deviceName := range deviceNames {
			err := inst.DeleteVolumeBitmaps(deviceName)
			if err != nil {
				return fmt.Errorf("Failed deleting bitmaps: %w", err)
			}
		}
	}

	return nil
}

// deleteRefreshedVolumeBitmaps deletes the bitmaps of a custom volume from every virtual machine
// the volume is attached to, before a refresh writes the volume.
func (b *lxdBackend) deleteRefreshedVolumeBitmaps(projectName string, vol *db.StorageVolume) error {
	instanceDevices := make(map[instance.Instance][]string)
	err := VolumeUsedByInstanceDevices(b.state, b.name, projectName, &vol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		instanceDevices[inst] = usedByDevices
		return nil
	})
	if err != nil {
		return err
	}

	return b.deleteAttachedVolumeBitmaps(vol, instanceDevices, "refresh the volume")
}

// UpdateCustomVolumeSnapshot updates the description of a custom volume snapshot.
// Volume config is not allowed to be updated and will return an error.
func (b *lxdBackend) UpdateCustomVolumeSnapshot(ctx context.Context, projectName string, volName string, newDesc string, newConfig map[string]string, newExpiryDate time.Time, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "newDesc": newDesc, "newConfig": newConfig, "newExpiryDate": newExpiryDate})
	l.Debug("UpdateCustomVolumeSnapshot started")
	defer l.Debug("UpdateCustomVolumeSnapshot finished")

	parentName, _, isSnap := api.GetParentAndSnapshotName(volName)
	if !isSnap {
		return errors.New("Volume must be a snapshot")
	}

	// Get current config to compare what has changed.
	curVol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	var curExpiryDate time.Time

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		curExpiryDate, err = tx.GetStorageVolumeSnapshotExpiry(ctx, curVol.ID)

		return err
	})
	if err != nil {
		return err
	}

	if newConfig != nil {
		changedConfig, _ := b.detectChangedConfig(curVol.Config, newConfig)
		if len(changedConfig) != 0 {
			return errors.New("Volume config is not editable")
		}
	}

	// Exit if neither the description nor the expiry got changed as it's a noop.
	if newDesc == curVol.Description && newExpiryDate.Equal(curExpiryDate) {
		return nil
	}

	// Fetch parent vol.
	parentVol, err := VolumeDBGet(b, projectName, parentName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	var instances []instance.Instance

	// Fetch all instances which are currently using the custom volume in one of their devices.
	err = VolumeUsedByInstanceDevices(b.state, b.name, projectName, &parentVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, _ []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		instances = append(instances, inst)
		return nil
	})
	if err != nil {
		return err
	}

	revert := revert.New()
	defer revert.Fail()

	// Add the instance's backup file revert before adding the DB record reverter.
	// This ensures the renamed DB entry is reverted before trying to reset the file.
	revert.Add(func() {
		_ = b.UpdateCustomVolumeBackupFiles(projectName, parentName, true, instances, progressReporter)
	})

	// Update the database. Use current config.
	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.UpdateStorageVolumeSnapshot(ctx, projectName, volName, cluster.StoragePoolVolumeTypeCustom, b.ID(), newDesc, curVol.Config, newExpiryDate)
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateStorageVolumeSnapshot(ctx, projectName, volName, cluster.StoragePoolVolumeTypeCustom, b.ID(), curVol.Description, curVol.Config, curExpiryDate)
		})
	})

	// Update the instance's backup files.
	err = b.UpdateCustomVolumeBackupFiles(projectName, parentName, true, instances, progressReporter)
	if err != nil {
		return err
	}

	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(curVol.ContentType), curVol.Name, curVol.Config)
	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeSnapshotUpdated.Event(ctx, vol, string(vol.Type()), projectName, nil))

	revert.Success()
	return nil
}

// DeleteCustomVolume removes a custom volume and its snapshots.
func (b *lxdBackend) DeleteCustomVolume(ctx context.Context, projectName string, volName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName})
	l.Debug("DeleteCustomVolume started")
	defer l.Debug("DeleteCustomVolume finished")

	if shared.IsSnapshot(volName) {
		return errors.New("Volume name cannot be a snapshot")
	}

	// Retrieve a list of snapshots.
	snapshots, err := VolumeDBSnapshotsGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Remove each snapshot.
	for _, snapshot := range snapshots {
		err = b.DeleteCustomVolumeSnapshot(ctx, projectName, snapshot.Name, progressReporter)
		if err != nil {
			return err
		}
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	// Get the volume.
	curVol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Get the content type.
	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(curVol.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	vol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, curVol.Config)

	// Delete the volume from the storage device. Must come after snapshots are removed.
	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		err = b.driver.DeleteVolume(vol, progressReporter)
		if err != nil {
			return err
		}
	}

	// Remove backups directory for volume.
	backupsPath := filepath.Join(b.state.BackupsStoragePath(projectName), "custom", b.name, project.StorageVolume(projectName, volName))
	err = os.RemoveAll(backupsPath)
	if err != nil {
		return fmt.Errorf("Failed removing volume backups directory %q: %w", backupsPath, err)
	}

	// Finally, remove the volume record from the database.
	err = VolumeDBDelete(b, projectName, volName, vol.Type())
	if err != nil {
		return err
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeDeleted.Event(ctx, vol, string(vol.Type()), projectName, nil))

	return nil
}

// GetCustomVolumeUsage returns the disk space used by the custom volume.
func (b *lxdBackend) GetCustomVolumeUsage(projectName, volName string) (*VolumeUsage, error) {
	err := b.isStatusReady()
	if err != nil {
		return nil, err
	}

	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	val := VolumeUsage{}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), volStorageName, volume.Config)

	// Get the usage.
	usedBytes, err := b.driver.GetVolumeUsage(vol)
	if err != nil && !errors.Is(err, drivers.ErrNotSupported) {
		return nil, err
	}

	// If retrieving usage is unsupported, Used should be 0.
	if usedBytes > 0 {
		val.Used = usedBytes
	}

	// Get the total size.
	sizeStr, ok := vol.Config()["size"]
	if ok {
		total, err := units.ParseByteSizeString(sizeStr)
		if err != nil {
			return nil, err
		}

		if total >= 0 {
			val.Total = total
		}
	}

	return &val, nil
}

// MountCustomVolume mounts a custom volume.
func (b *lxdBackend) MountCustomVolume(projectName, volName string, progressReporter ioprogress.ProgressReporter) (*MountInfo, error) {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName})
	l.Debug("MountCustomVolume started")
	defer l.Debug("MountCustomVolume finished")

	err := b.isStatusReady()
	if err != nil {
		return nil, err
	}

	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)
	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), volStorageName, volume.Config)

	// Perform the mount.
	mountInfo := &MountInfo{}
	err = b.driver.MountVolume(vol, progressReporter)
	if err != nil {
		return nil, err
	}

	// Handle delegation.
	if b.driver.CanDelegateVolume(vol) {
		mountInfo.PostHooks = append(mountInfo.PostHooks, func(inst instance.Instance) error {
			pid := inst.InitPID()

			// Only apply to running instances.
			if pid < 1 {
				return nil
			}

			return b.driver.DelegateVolume(vol, pid)
		})
	}

	return mountInfo, nil
}

// UnmountCustomVolume unmounts a custom volume.
func (b *lxdBackend) UnmountCustomVolume(projectName, volName string, progressReporter ioprogress.ProgressReporter) (bool, error) {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName})
	l.Debug("UnmountCustomVolume started")
	defer l.Debug("UnmountCustomVolume finished")

	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return false, err
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)
	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), volStorageName, volume.Config)

	return b.driver.UnmountVolume(vol, false, progressReporter)
}

// ImportCustomVolume takes an existing custom volume on the storage backend and ensures that the DB records,
// volume directories and symlinks are restored as needed to make it operational with LXD.
// Used during the recovery import stage.
func (b *lxdBackend) ImportCustomVolume(projectName string, poolVol *backupConfig.Config, _ ioprogress.ProgressReporter) (revert.Hook, error) {
	customVol, err := poolVol.CustomVolume()
	if err != nil {
		return nil, fmt.Errorf("Failed getting the custom volume: %w", err)
	}

	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": customVol.Name})
	l.Debug("ImportCustomVolume started")
	defer l.Debug("ImportCustomVolume finished")

	revert := revert.New()
	defer revert.Fail()

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, customVol.Name)

	// Copy volume config from backup file if present (so VolumeDBCreate can safely modify the copy if needed).
	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(customVol.ContentType), volStorageName, customVol.Config)

	// Only modify the UUID if not already set by the original volume.
	// A custom volume can either be imported directly through its name (which loses any further information)
	// or by checking an instances backup config (which lists all of the volumes original configuration).
	// In the latter case we don't want to override the original UUID to allow a consistent recovery.
	if vol.Config()["volatile.uuid"] == "" {
		vol.Config()["volatile.uuid"] = uuid.New().String()
	}

	// Validate config and create database entry for restored storage volume.
	err = VolumeDBCreate(b, projectName, customVol.Name, customVol.Description, drivers.VolumeTypeCustom, false, vol.Config(), customVol.CreatedAt, time.Time{}, drivers.ContentType(customVol.ContentType), false, true)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, projectName, customVol.Name, drivers.VolumeTypeCustom) })

	// Create the storage volume snapshot DB records.
	for i, poolVolSnap := range customVol.Snapshots {
		if poolVolSnap == nil {
			return nil, fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
		}

		fullSnapName := drivers.GetSnapshotVolumeName(customVol.Name, poolVolSnap.Name)

		// Copy volume config from backup file if present
		// (so VolumeDBCreate can safely modify the copy if needed).
		snapVol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(poolVolSnap.ContentType), fullSnapName, poolVolSnap.Config)

		snapVolConfig := snapVol.Config()

		// See the comment for the custom volume above.
		// The same also applies for its snapshots.
		if snapVolConfig["volatile.uuid"] == "" {
			snapVolConfig["volatile.uuid"] = uuid.New().String()
		}

		// Validate config and create database entry for restored storage volume.
		err = VolumeDBCreate(b, projectName, fullSnapName, poolVolSnap.Description, drivers.VolumeTypeCustom, true, snapVol.Config(), poolVolSnap.CreatedAt, time.Time{}, drivers.ContentType(poolVolSnap.ContentType), false, true)
		if err != nil {
			return nil, err
		}

		revert.Add(func() { _ = VolumeDBDelete(b, projectName, fullSnapName, drivers.VolumeTypeCustom) })
	}

	// Create the mount path if needed.
	err = vol.EnsureMountPath()
	if err != nil {
		return nil, err
	}

	// Create snapshot mount paths and snapshot parent directory if needed.
	for i, poolVolSnap := range customVol.Snapshots {
		if poolVolSnap == nil {
			return nil, fmt.Errorf("Backup config contains nil custom volume snapshot at index %d", i)
		}

		l.Debug("Ensuring instance snapshot mount path", logger.Ctx{"snapshot": poolVolSnap.Name})

		snapVol, err := vol.NewSnapshot(poolVolSnap.Name)
		if err != nil {
			return nil, err
		}

		err = snapVol.EnsureMountPath()
		if err != nil {
			return nil, err
		}
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, err
}

// CreateCustomVolumeSnapshot creates a snapshot of a custom volume.
// A new UUID is generated for the snapshot and returned upon success.
// The UUID is used to fill "volatile.attached_volumes" for multi-volume snapshot and restore functionality.
func (b *lxdBackend) CreateCustomVolumeSnapshot(ctx context.Context, projectName string, volName string, newSnapshotName string, newDescription string, newExpiryDate *time.Time, progressReporter ioprogress.ProgressReporter) (*uuid.UUID, error) {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "newSnapshotName": newSnapshotName, "newDescription": newDescription})

	// Avoid logging a nil *time.Time, whose String method panics on a nil receiver.
	if newExpiryDate != nil {
		l = l.AddContext(logger.Ctx{"newExpiryDate": *newExpiryDate})
	}

	l.Debug("CreateCustomVolumeSnapshot started")
	defer l.Debug("CreateCustomVolumeSnapshot finished")

	if shared.IsSnapshot(volName) {
		return nil, errors.New("Volume does not support snapshots")
	}

	if shared.IsSnapshot(newSnapshotName) {
		return nil, errors.New("Snapshot name is not a valid snapshot name")
	}

	// The name names the snapshot's mount path and, for automatic snapshots, comes from the volume's
	// snapshots.pattern rather than from the API handler's validation, so check it here.
	err := drivers.ValidVolumeName(newSnapshotName)
	if err != nil {
		return nil, fmt.Errorf("Invalid snapshot name %q: %w", newSnapshotName, err)
	}

	fullSnapshotName := drivers.GetSnapshotVolumeName(volName, newSnapshotName)

	// Lock this operation to ensure that only one snapshot is made at a time.
	// Lock before loading the volume as it may be replaced while waiting.
	unlock, err := locking.Lock(context.TODO(), drivers.OperationLockName("CreateCustomVolumeSnapshot", b.name, drivers.VolumeTypeCustom, "", project.StorageVolume(projectName, volName)))
	if err != nil {
		return nil, err
	}

	defer unlock()

	// Check snapshot volume doesn't exist already.
	volume, err := VolumeDBGet(b, projectName, fullSnapshotName, drivers.VolumeTypeCustom)
	if err != nil && !response.IsNotFoundError(err) {
		return nil, err
	} else if volume != nil {
		return nil, api.StatusErrorf(http.StatusConflict, "Snapshot by that name already exists")
	}

	// Load parent volume information and check it exists.
	parentVol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		if response.IsNotFoundError(err) {
			return nil, api.StatusErrorf(http.StatusNotFound, "Parent volume does not exist")
		}

		return nil, err
	}

	volDBContentType, err := cluster.StoragePoolVolumeContentTypeFromName(parentVol.ContentType)
	if err != nil {
		return nil, err
	}

	contentType := VolumeDBContentTypeToContentType(volDBContentType)

	if contentType != drivers.ContentTypeFS && contentType != drivers.ContentTypeBlock {
		return nil, fmt.Errorf("Volume of content type %q does not support snapshots", contentType)
	}

	mountPath := drivers.GetVolumeMountPath(parentVol.Pool, drivers.VolumeType(parentVol.Type), project.StorageVolume(projectName, volName))

	// If the volume is a filesystem and is mounted, attempt to sync the filesystem before taking the snapshot.
	// If RunningCopyFreeze is false for the driver in use, it means the driver syncs the volume on snapshot,
	// so we don't have to do it here.
	if parentVol.ContentType == cluster.StoragePoolVolumeContentTypeNameFS && b.driver.Info().RunningCopyFreeze && filesystem.IsMountPoint(mountPath) {
		err = filesystem.SyncFS(mountPath)
		if err != nil {
			l.Warn("Failed flushing writes to custom volume", logger.Ctx{"err": err})
		}
	}

	parentUUID := parentVol.Config["volatile.uuid"]
	if parentUUID == "" {
		return nil, fmt.Errorf(`Volume %q is missing the required "volatile.uuid" setting`, parentVol.Name)
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, fullSnapshotName)
	vol := b.GetNewVolume(drivers.VolumeTypeCustom, contentType, volStorageName, parentVol.Config)

	// Set the parent volume's UUID.
	vol.SetParentUUID(parentUUID)

	// Parse snapshot volume's UUID.
	snapshotUUID, err := uuid.Parse(vol.Config()["volatile.uuid"])
	if err != nil {
		return nil, fmt.Errorf("Failed parsing custom volume snapshot UUID: %w", err)
	}

	revert := revert.New()
	defer revert.Fail()

	// Set the description if it's not empty.
	description := parentVol.Description
	if newDescription != "" {
		description = newDescription
	}

	snapshotCreationDate := time.Now().UTC()

	// Fill in the expiry.
	if newExpiryDate == nil {
		expiry, err := shared.GetExpiry(snapshotCreationDate, parentVol.Config["snapshots.expiry"])
		if err != nil {
			return nil, err
		}

		newExpiryDate = &expiry
	}

	var instances []instance.Instance

	// Fetch all instances which are currently using the custom volume in one of their devices.
	err = VolumeUsedByInstanceDevices(b.state, b.name, projectName, &parentVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, _ []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		instances = append(instances, inst)
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Add the instance's backup file revert before adding the DB record reverter.
	// This ensures the added DB entry is reverted before trying to reset the file.
	revert.Add(func() {
		_ = b.UpdateCustomVolumeBackupFiles(projectName, volName, true, instances, progressReporter)
	})

	// Validate config and create database entry for new storage volume.
	// Copy volume config from parent.
	err = VolumeDBCreate(b, projectName, fullSnapshotName, description, drivers.VolumeTypeCustom, true, vol.Config(), snapshotCreationDate, *newExpiryDate, drivers.ContentType(parentVol.ContentType), false, true)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, projectName, fullSnapshotName, drivers.VolumeTypeCustom) })

	// Create the snapshot on the storage device.
	err = b.driver.CreateVolumeSnapshot(vol, progressReporter)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = b.driver.DeleteVolumeSnapshot(vol, progressReporter) })

	// Update the backup config file of the corresponding instances.
	err = b.UpdateCustomVolumeBackupFiles(projectName, volName, true, instances, progressReporter)
	if err != nil {
		return nil, err
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeSnapshotCreated.Event(ctx, vol, string(vol.Type()), projectName, logger.Ctx{"type": vol.Type()}))

	revert.Success()
	return &snapshotUUID, nil
}

// RenameCustomVolumeSnapshot renames a custom volume.
func (b *lxdBackend) RenameCustomVolumeSnapshot(ctx context.Context, projectName string, volName string, newSnapshotName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "newSnapshotName": newSnapshotName})
	l.Debug("RenameCustomVolumeSnapshot started")
	defer l.Debug("RenameCustomVolumeSnapshot finished")

	parentName, oldSnapshotName, isSnap := api.GetParentAndSnapshotName(volName)
	if !isSnap {
		return errors.New("Volume name must be a snapshot")
	}

	if shared.IsSnapshot(newSnapshotName) {
		return errors.New("Invalid new snapshot name")
	}

	// The new name names the snapshot's mount path, so refuse any name the snapshot API would not accept
	// rather than relying on the caller having done so.
	err := drivers.ValidVolumeName(newSnapshotName)
	if err != nil {
		return fmt.Errorf("Invalid snapshot name %q: %w", newSnapshotName, err)
	}

	// Check if a snapshot already exists with the same name
	_, err = VolumeDBGet(b, projectName, drivers.GetSnapshotVolumeName(parentName, newSnapshotName), drivers.VolumeTypeCustom)
	if err == nil {
		return api.StatusErrorf(http.StatusConflict, "Storage volume snapshot %q already exists for volume %q", newSnapshotName, parentName)
	}

	// Fetch the snapshot vol.
	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), volStorageName, volume.Config)

	// Fetch the parent vol.
	parentVol, err := VolumeDBGet(b, projectName, parentName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	var instances []instance.Instance

	// Fetch all instances which are currently using the custom volume in one of their devices.
	err = VolumeUsedByInstanceDevices(b.state, b.name, projectName, &parentVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, _ []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		instances = append(instances, inst)
		return nil
	})
	if err != nil {
		return err
	}

	err = NBDExportInUse(b.name, drivers.VolumeTypeCustom, projectName, volName)
	if err != nil {
		return err
	}

	revert := revert.New()
	defer revert.Fail()

	err = b.driver.RenameVolumeSnapshot(vol, newSnapshotName, progressReporter)
	if err != nil {
		return err
	}

	newVolName := drivers.GetSnapshotVolumeName(parentName, newSnapshotName)

	revert.Add(func() {
		// Get the volume name on storage.
		newVolStorageName := project.StorageVolume(projectName, newVolName)

		// Revert rename.
		// Renaming a volume snapshot doesn't change its UUID.
		// Pass the same configuration as for the initial rename operation.
		newVol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), newVolStorageName, volume.Config)
		_ = b.driver.RenameVolumeSnapshot(newVol, oldSnapshotName, progressReporter)
	})

	// Add the instance's backup file revert before adding the DB record reverter.
	// This ensures the renamed DB entry is reverted before trying to reset the file.
	revert.Add(func() {
		_ = b.UpdateCustomVolumeBackupFiles(projectName, parentName, true, instances, progressReporter)
	})

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.RenameStoragePoolVolume(ctx, projectName, volName, newVolName, cluster.StoragePoolVolumeTypeCustom, b.ID())
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.RenameStoragePoolVolume(ctx, projectName, newVolName, volName, cluster.StoragePoolVolumeTypeCustom, b.ID())
		})
	})

	// Update the backup config file of the corresponding instances.
	err = b.UpdateCustomVolumeBackupFiles(projectName, parentName, true, instances, progressReporter)
	if err != nil {
		return err
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeSnapshotRenamed.Event(ctx, vol, string(vol.Type()), projectName, logger.Ctx{"old_name": oldSnapshotName}))

	revert.Success()
	return nil
}

// DeleteCustomVolumeSnapshot removes a custom volume snapshot.
func (b *lxdBackend) DeleteCustomVolumeSnapshot(ctx context.Context, projectName string, volName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName})
	l.Debug("DeleteCustomVolumeSnapshot started")
	defer l.Debug("DeleteCustomVolumeSnapshot finished")

	parentVolName, _, isSnapshot := api.GetParentAndSnapshotName(volName)
	if !isSnapshot {
		return errors.New("Volume name must be a snapshot")
	}

	// Get the volume.
	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Get the content type.
	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(volume.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	vol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, volume.Config)

	// Set the parent volume's UUID.
	if b.driver.Info().PopulateParentVolumeUUID {
		parentUUID, err := b.getParentVolumeUUID(vol, projectName)
		if err != nil {
			return err
		}

		vol.SetParentUUID(parentUUID)
	}

	// Get the parent volume.
	parentVol, err := VolumeDBGet(b, projectName, parentVolName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	var instances []instance.Instance
	instanceDevices := make(map[instance.Instance][]string)

	// Fetch all instances which are currently using the custom volume in one of their devices.
	err = VolumeUsedByInstanceDevices(b.state, b.name, projectName, &parentVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		instances = append(instances, inst)
		instanceDevices[inst] = usedByDevices
		return nil
	})
	if err != nil {
		return err
	}

	// Delete the snapshot from the storage device.
	// Must come before DB VolumeDBDelete so that the volume ID is still available.
	err = NBDExportInUse(b.name, drivers.VolumeTypeCustom, projectName, volName)
	if err != nil {
		return err
	}

	// The bitmaps created with this volume snapshot have no snapshot to belong to once it is deleted.
	err = b.deleteAttachedVolumeSnapshotBitmaps(instanceDevices, volume.Config["volatile.uuid"])
	if err != nil {
		return err
	}

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	// A standby's image is non-primary, so the driver cannot delete the snapshot from it. Ceph
	// deletes it when it replays the leader's deletion, so only the record is deleted here.
	volumesReadonly, err := b.projectVolumesAreReadonlyByName(ctx, projectName)
	if err != nil {
		return err
	}

	if volExists && volumesReadonly {
		l.Debug("Skipping the storage snapshot deletion of a standby replica")
	} else if volExists {
		err := b.driver.DeleteVolumeSnapshot(vol, progressReporter)
		if err != nil {
			return err
		}
	}

	// Remove the snapshot volume record from the database.
	err = VolumeDBDelete(b, projectName, volName, vol.Type())
	if err != nil {
		return err
	}

	// Update the backup config file of the corresponding instances.
	err = b.UpdateCustomVolumeBackupFiles(projectName, parentVolName, true, instances, progressReporter)
	if err != nil {
		return err
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeSnapshotDeleted.Event(ctx, vol, string(vol.Type()), projectName, nil))

	return nil
}

// RestoreCustomVolume restores a custom volume from a snapshot.
func (b *lxdBackend) RestoreCustomVolume(ctx context.Context, projectName string, volName string, snapshotName string, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volName": volName, "snapshotName": snapshotName})
	l.Debug("RestoreCustomVolume started")
	defer l.Debug("RestoreCustomVolume finished")

	// Quick checks.
	if shared.IsSnapshot(volName) {
		return errors.New("Volume cannot be snapshot")
	}

	if shared.IsSnapshot(snapshotName) {
		return errors.New("Invalid snapshot name")
	}

	// Get current volume.
	curVol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Check that the volume isn't in use by running instances.
	instanceDevices := make(map[instance.Instance][]string)
	err = VolumeUsedByInstanceDevices(b.state, b.Name(), projectName, &curVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		inst, err := instance.Load(b.state, dbInst, project)
		if err != nil {
			return err
		}

		if inst.IsRunning() {
			return errors.New("Cannot restore custom volume used by running instances")
		}

		instanceDevices[inst] = usedByDevices
		return nil
	})
	if err != nil {
		return err
	}

	// The restore writes the volume, and the bitmaps persisted at the last stop do not record its writes.
	err = b.deleteAttachedVolumeBitmaps(curVol, instanceDevices, "restore the volume")
	if err != nil {
		return err
	}

	dbContentType, err := cluster.StoragePoolVolumeContentTypeFromName(curVol.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(dbContentType)

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)
	vol := b.GetVolume(drivers.VolumeTypeCustom, contentType, volStorageName, curVol.Config)

	// Get the volume's snapshot from the DB.
	fullSnapshotName := drivers.GetSnapshotVolumeName(volName, snapshotName)
	dbSnapVol, err := VolumeDBGet(b, projectName, fullSnapshotName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	snapshotStorageName := project.StorageVolume(projectName, dbSnapVol.Name)
	snapVol := b.GetVolume(drivers.VolumeTypeCustom, contentType, snapshotStorageName, dbSnapVol.Config)

	if b.driver.Info().PopulateParentVolumeUUID {
		snapVol.SetParentUUID(curVol.Config["volatile.uuid"])
	}

	err = b.driver.RestoreVolume(vol, snapVol, progressReporter)
	if err != nil {
		snapErr, ok := err.(drivers.ErrDeleteSnapshots)
		if ok {
			// We need to delete some snapshots and try again.
			for _, snapName := range snapErr.Snapshots {
				err := b.DeleteCustomVolumeSnapshot(ctx, projectName, volName+"/"+snapName, progressReporter)
				if err != nil {
					return err
				}
			}

			// Now try again.
			err = b.driver.RestoreVolume(vol, snapVol, progressReporter)
			if err != nil {
				return err
			}
		}

		return err
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeRestored.Event(ctx, vol, string(vol.Type()), projectName, logger.Ctx{"snapshot": snapshotName}))

	return nil
}

func (b *lxdBackend) createStorageStructure(path string) error {
	for _, volType := range b.driver.Info().VolumeTypes {
		for _, name := range drivers.BaseDirectories[volType].Paths {
			path := filepath.Join(path, name)
			err := os.MkdirAll(path, drivers.BaseDirectories[volType].Mode)
			if err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("Failed creating directory %q: %w", path, err)
			}
		}
	}

	return nil
}

// UpdateCustomVolumeBackupFiles writes the custom volume's config to the backup.yaml file of the corresponding instances.
func (b *lxdBackend) UpdateCustomVolumeBackupFiles(projectName string, volName string, snapshots bool, instances []instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volume": volName, "snapshots": snapshots})
	l.Debug("UpdateCustomVolumeBackupFiles started")
	defer l.Debug("UpdateCustomVolumeBackupFiles finished")

	backupVolConfCache := NewStorageCache(b)

	// Update the backup config file of all instances.
	for _, inst := range instances {
		// Only the member of an instance can access its instance volume and write its backup file.
		// Backup files of instances on other members keep the previous volume config, and
		// recovery uses the most recently modified backup file.
		if inst.Location() != b.state.ServerName {
			continue
		}

		instanceVolBackupConf, err := b.GenerateInstanceCustomVolumeBackupConfig(inst, backupVolConfCache, snapshots, progressReporter)
		if err != nil {
			return err
		}

		poolName, err := inst.StoragePool()
		if err != nil {
			return err
		}

		pool, err := backupVolConfCache.GetPool(poolName)
		if err != nil {
			return err
		}

		// Try updating all of the instance's backup files using a best effort strategy.
		// In case a custom volume is used by many instances, it might happen that an instance gets deleted
		// whilst this function tries to propagate an update of a custom volume.
		// A lock isn't acquired in this case for all the instances as this might cause too much interruption
		// as every update of an instance's backup file requires mounting the corresponding volume.
		err = pool.UpdateInstanceBackupFile(inst, snapshots, instanceVolBackupConf, backupConfig.DefaultMetadataVersion, progressReporter)
		if err != nil {
			logger.Error("Failed updating backup file", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "err": err})
		}
	}

	return nil
}

// GenerateCustomVolumeBackupConfig returns the backup config entry for this volume.
func (b *lxdBackend) GenerateCustomVolumeBackupConfig(projectName string, volName string, snapshots bool, _ ioprogress.ProgressReporter) (*backupConfig.Config, error) {
	vol, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	if vol.Type != cluster.StoragePoolVolumeTypeNameCustom {
		return nil, fmt.Errorf("Unsupported volume type %q", vol.Type)
	}

	volConfig := &backupConfig.Volume{
		StorageVolume: vol.StorageVolume,
	}

	if snapshots {
		dbVolSnaps, err := VolumeDBSnapshotsGet(b, projectName, vol.Name, drivers.VolumeTypeCustom)
		if err != nil {
			return nil, err
		}

		volConfig.Snapshots = make([]*api.StorageVolumeSnapshot, 0, len(dbVolSnaps))
		for i := range dbVolSnaps {
			_, snapName, _ := api.GetParentAndSnapshotName(dbVolSnaps[i].Name)

			snapshot := api.StorageVolumeSnapshot{
				Name:        snapName, // Snapshot only name, not full name.
				Description: dbVolSnaps[i].Description,
				ExpiresAt:   &dbVolSnaps[i].ExpiryDate,
				Config:      dbVolSnaps[i].Config,
				ContentType: dbVolSnaps[i].ContentType,
				CreatedAt:   dbVolSnaps[i].CreationDate,
			}

			volConfig.Snapshots = append(volConfig.Snapshots, &snapshot)
		}
	}

	return &backupConfig.Config{
		Version: api.BackupMetadataVersion2,
		Volumes: []*backupConfig.Volume{volConfig},
		Pools:   []*backupConfig.BackupStoragePool{{StoragePool: &b.db}},
	}, nil
}

// GenerateInstanceBackupConfig returns the backup config entry for this instance.
// The Instance field is only populated for non-snapshot instances.
func (b *lxdBackend) GenerateInstanceBackupConfig(inst instance.Instance, snapshots bool, volBackupConf *backupConfig.Config, _ ioprogress.ProgressReporter) (*backupConfig.Config, error) {
	// Generate the YAML.
	ci, _, err := inst.Render()
	if err != nil {
		return nil, fmt.Errorf("Failed rendering instance metadata: %w", err)
	}

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return nil, err
	}

	volume, err := VolumeDBGet(b, inst.Project().Name, inst.Name(), volType)
	if err != nil {
		return nil, err
	}

	rootVolumeConfig := &backupConfig.Volume{
		StorageVolume: volume.StorageVolume,
	}

	config := &backupConfig.Config{
		Version: api.BackupMetadataVersion2,
		Pools:   []*backupConfig.BackupStoragePool{{StoragePool: &b.db}},
		Volumes: []*backupConfig.Volume{rootVolumeConfig},
	}

	// Add profiles from instance.
	instProfiles := inst.Profiles()
	config.Profiles = make([]*api.Profile, len(instProfiles))
	for i := range instProfiles {
		config.Profiles[i] = &instProfiles[i]
	}

	// Only populate Instance field for non-snapshot instances.
	if !inst.IsSnapshot() {
		var ok bool
		config.Instance, ok = ci.(*api.Instance)
		if !ok {
			return nil, fmt.Errorf("Failed casting %q into its API representation", inst.Name())
		}

		if snapshots {
			snapshots, err := inst.Snapshots()
			if err != nil {
				return nil, fmt.Errorf("Failed getting snapshots: %w", err)
			}

			config.Snapshots = make([]*api.InstanceSnapshot, 0, len(snapshots))
			for _, s := range snapshots {
				si, _, err := s.Render()
				if err != nil {
					return nil, err
				}

				config.Snapshots = append(config.Snapshots, si.(*api.InstanceSnapshot))
			}

			dbVolSnaps, err := VolumeDBSnapshotsGet(b, inst.Project().Name, inst.Name(), volType)
			if err != nil {
				return nil, err
			}

			if len(snapshots) != len(dbVolSnaps) {
				return nil, errors.New("Instance snapshot record count does not match instance snapshot volume record count")
			}

			rootVolumeConfig.Snapshots = make([]*api.StorageVolumeSnapshot, 0, len(dbVolSnaps))
			for i := range dbVolSnaps {
				foundInstanceSnapshot := false
				for _, snap := range snapshots {
					if snap.Name() == dbVolSnaps[i].Name {
						foundInstanceSnapshot = true
						break
					}
				}

				if !foundInstanceSnapshot {
					return nil, fmt.Errorf("Instance snapshot record missing for %q", dbVolSnaps[i].Name)
				}

				_, snapName, _ := api.GetParentAndSnapshotName(dbVolSnaps[i].Name)

				rootVolumeConfig.Snapshots = append(rootVolumeConfig.Snapshots, &api.StorageVolumeSnapshot{
					Name:        snapName,
					Description: dbVolSnaps[i].Description,
					ExpiresAt:   &dbVolSnaps[i].ExpiryDate,
					Config:      dbVolSnaps[i].Config,
					ContentType: dbVolSnaps[i].ContentType,
					CreatedAt:   dbVolSnaps[i].CreationDate,
				})
			}
		}

		if volBackupConf != nil {
			// Append all custom volumes to the list containing the instance's root volume.
			// Usually the list of custom volumes is generated using the backend's GenerateInstanceCustomVolumeBackupConfig
			// which is already de-duping the list of volumes in case the same volume is attached multiple times to the same instance.
			config.Volumes = append(config.Volumes, volBackupConf.Volumes...)

			// Append all custom volume pools to the list containing the instance's root volume pool.
			for _, volPool := range volBackupConf.Pools {
				existing := false
				for _, existingPool := range config.Pools {
					// Skip already existing pools in case the custom volume shares the same
					// pool with the instance volume or any other custom volume.
					if volPool.Name == existingPool.Name {
						existing = true
					}
				}

				if !existing {
					config.Pools = append(config.Pools, volPool)
				}
			}
		}
	}

	return config, nil
}

// UpdateInstanceBackupFile writes the instance's config to the backup.yaml file on the storage device.
func (b *lxdBackend) UpdateInstanceBackupFile(inst instance.Instance, snapshots bool, volBackupConf *backupConfig.Config, version uint32, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("UpdateInstanceBackupFile started")
	defer l.Debug("UpdateInstanceBackupFile finished")

	// We only write backup files out for actual instances.
	if inst.IsSnapshot() {
		return nil
	}

	// Writing the backup file mounts the volume and writes to it, which a read-only volume cannot
	// take. Every caller reaches the writer through here, including the ordinary instance update a
	// refresh goes through, so the skip belongs here rather than at each call site.
	if b.ProjectVolumesAreReadonly(inst.Project()) {
		l.Info("Skipping the backup file write of a read-only volume")
		return nil
	}

	config, err := b.GenerateInstanceBackupConfig(inst, snapshots, volBackupConf, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed generating instance config: %w", err)
	}

	// Get the volume name on storage.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())
	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	rootVol, err := config.RootVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the root volume: %w", err)
	}

	contentType := InstanceContentType(inst)
	vol := b.GetVolume(volType, contentType, volStorageName, rootVol.Config)

	// Only need to activate and mount the VM's config volume.
	if inst.Type() == instancetype.VM {
		vol = vol.NewVMBlockFilesystemVolume()
	}

	// Downgrade the config in case the old backup format was requested.
	// Do this as one of the last steps to allow working on the latest format beforehand.
	config, err = backup.ConvertFormat(config, version)
	if err != nil {
		return fmt.Errorf("Failed converting backup config to version %d: %w", version, err)
	}

	// Update pool information in the backup.yaml file.
	err = vol.MountTask(func(_ string, _ ioprogress.ProgressReporter) error {
		instRoot, err := inst.OpenRoot()
		if err != nil {
			return fmt.Errorf("Failed opening instance root: %w", err)
		}

		defer func() { _ = instRoot.Close() }()

		data, err := yaml.Marshal(config)
		if err != nil {
			return err
		}

		// Write the YAML exclusively so we never write through a planted hard link or special file.
		err = filesystem.WriteFileExclusiveInRoot(instRoot, "backup.yaml", data, 0400)
		if err != nil {
			return fmt.Errorf("Failed writing backup.yaml: %w", err)
		}

		return nil
	}, progressReporter)

	return err
}

// CheckInstanceBackupFileSnapshots compares the snapshots on the storage device to those defined in the backup
// config supplied and returns an error if they do not match.
func (b *lxdBackend) CheckInstanceBackupFileSnapshots(backupConf *backupConfig.Config, projectName string, progressReporter ioprogress.ProgressReporter) ([]*api.InstanceSnapshot, error) {
	if backupConf == nil {
		return nil, errors.New("Backup config is missing")
	}

	if backupConf.Instance == nil {
		return nil, errors.New("Instance definition in backup config is missing")
	}

	l := b.logger.AddContext(logger.Ctx{"project": projectName, "instance": backupConf.Instance.Name})
	l.Debug("CheckInstanceBackupFileSnapshots started")
	defer l.Debug("CheckInstanceBackupFileSnapshots finished")

	instType, err := instancetype.New(string(backupConf.Instance.Type))
	if err != nil {
		return nil, err
	}

	volType, err := InstanceTypeToVolumeType(instType)
	if err != nil {
		return nil, err
	}

	// Get the volume name on storage.
	volStorageName := project.Instance(projectName, backupConf.Instance.Name)

	contentType := drivers.ContentTypeFS
	if volType == drivers.VolumeTypeVM {
		contentType = drivers.ContentTypeBlock
	}

	rootVol, err := backupConf.RootVolume()
	if err != nil {
		return nil, fmt.Errorf("Failed getting the root volume: %w", err)
	}

	// Use the volume's config from the backup config.
	// Some storage drivers might require the UUID to generate the volume name.
	vol := b.GetVolume(volType, contentType, volStorageName, rootVol.Config)

	// Get a list of snapshots that exist on storage device.
	driverSnapshots, err := vol.Snapshots(progressReporter)
	if err != nil {
		return nil, err
	}

	if len(backupConf.Snapshots) != len(driverSnapshots) {
		return nil, fmt.Errorf("Snapshot count in backup config and storage device are different: %w", ErrBackupSnapshotsMismatch)
	}

	volSnaps := make([]drivers.Volume, 0, len(rootVol.Snapshots))
	for i, snap := range rootVol.Snapshots {
		if snap == nil {
			return nil, fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
		}

		snapName := drivers.GetSnapshotVolumeName(backupConf.Instance.Name, snap.Name)
		volSnaps = append(volSnaps, b.GetVolume(volType, contentType, snapName, snap.Config))
	}

	err = b.driver.CheckVolumeSnapshots(vol, volSnaps)
	if err != nil {
		return nil, err
	}

	return backupConf.Snapshots, nil
}

// normalizeUnknownVolumes tries to normalize volumes returned from a driver's ListVolumes.
// In addition it skips unknown custom volumes which cannot be recovered by name.
// This might be the case if the volume name is based on its UUID which cannot be translated to the original name.
// Instead we have to identify which instance in LXD belongs to the respective volume to normalize its name.
// This is necessary to not disturb potentially running instances in case we are trying to re-mount an instance's volume
// which is already mounted to the system by its actual name which we don't yet know because we haven't looked into
// the instances backup config file.
// Therefore try to lookup the instance's root volume using the volume's UUID.
// An instance's root volume always has the same name as its parent instance.
func (b *lxdBackend) normalizeUnknownVolumes(ctx context.Context, poolVols []drivers.Volume) ([]drivers.Volume, error) {
	normalizedUnknownVols := make([]drivers.Volume, 0, len(poolVols))

	err := b.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		for _, vol := range poolVols {
			volUUID := vol.Config()["volatile.uuid"]

			if b.driver.Info().UUIDVolumeNames {
				// This is likely an indicator that the storage driver's ListVolumes returned volumes with a set name.
				// We have to skip those volumes as they are not following the protocol.
				if vol.Name() != "" {
					logger.Warn("Cannot normalize unknown volume with already set name", logger.Ctx{"pool": b.name, "volume": vol.Name()})
					continue
				}

				// Skip custom volumes from drivers using the volume's UUID for their name.
				// Instead the volume should be attached to any of the instances so it can be
				// recovered through the respective backup config file.
				if vol.Type() == drivers.VolumeTypeCustom {
					continue
				}

				// Fetch the instance's volume from the DB in case it already exists by using its unique UUID.
				dbVol, err := tx.GetStoragePoolVolumeWithUUID(ctx, volUUID)
				if err != nil && !response.IsNotFoundError(err) {
					return fmt.Errorf("Failed getting storage volume for UUID %q on pool %q: %w", volUUID, b.name, err)
				}

				// Only perform further checks if we were able to get the volume by its UUID.
				// In this case the name is always non-empty.
				// The default value of StorageVolumeArgs.Type is 0 (StoragePoolVolumeTypeContainer)
				// which would lead to wrong checks in case the volume doesn't yet exist in the DB.
				if dbVol.Name != "" {
					dbVolType := VolumeDBTypeToType(dbVol.Type)

					// Reject volumes if their type on storage is different to what is already known in the DB.
					if dbVolType != vol.Type() {
						return fmt.Errorf("Volume %q in pool %q has type %q but is already known under type %q", dbVol.Name, b.name, vol.Type(), dbVolType)
					}
				}

				// Create a new volume struct with the actual name of the instance.
				// This allows crafting the right mount path for the backup config to check whether or not
				// it already exists and the instance is currently running.
				// The new volume name might either be empty (if unknown) or set to the known name from the DB.
				newVol := b.GetVolume(vol.Type(), vol.ContentType(), dbVol.Name, vol.Config())

				// In case the new volume's name is empty, set a custom mount path based on the volume's UUID.
				// This ensures when mounting the volume, we are picking a unique path as the actual volume's name is empty.
				if dbVol.Name == "" {
					newVol.SetMountCustomPath(drivers.GetVolumeMountPath(b.name, newVol.Type(), volUUID))
				}

				normalizedUnknownVols = append(normalizedUnknownVols, newVol)
			} else {
				// This is likely an indicator that the storage driver's ListVolumes returned volumes without a set name.
				// We have to skip those volumes as they are not following the protocol.
				if vol.Name() == "" {
					logger.Warn("Cannot normalize unknown volume with empty name", logger.Ctx{"pool": b.name, "uuid": volUUID})
					continue
				}

				normalizedUnknownVols = append(normalizedUnknownVols, vol)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return normalizedUnknownVols, nil
}

// ListUnknownVolumes returns volumes that exist on the storage pool but don't have records in the database.
// Returns the unknown volumes parsed/generated backup config in a slice (keyed on project name).
func (b *lxdBackend) ListUnknownVolumes(progressReporter ioprogress.ProgressReporter) (map[string][]*backupConfig.Config, error) {
	// Get a list of volumes on the storage pool. We only expect to get 1 volume per logical LXD volume.
	// So for VMs we only expect to get the block volume for a VM and not its filesystem one too. This way we
	// can operate on the volume using the existing storage pool functions and let the pool then handle the
	// associated filesystem volume as needed.
	poolVols, err := b.driver.ListVolumes()
	if err != nil {
		return nil, fmt.Errorf("Failed getting pool volumes: %w", err)
	}

	poolVols, err = b.normalizeUnknownVolumes(context.TODO(), poolVols)
	if err != nil {
		return nil, fmt.Errorf("Failed resolving pool volumes: %w", err)
	}

	projectVols := make(map[string][]*backupConfig.Config)

	for _, poolVol := range poolVols {
		volType := poolVol.Type()

		// If the storage driver has returned a filesystem volume for a VM, this is a break of protocol.
		if volType == drivers.VolumeTypeVM && poolVol.ContentType() == drivers.ContentTypeFS {
			return nil, fmt.Errorf("Storage driver returned unexpected VM volume with filesystem content type (%q)", poolVol.Name())
		}

		switch volType {
		case drivers.VolumeTypeVM, drivers.VolumeTypeContainer:
			err = b.detectUnknownInstanceAndCustomVolumes(&poolVol, projectVols, progressReporter)
			if err != nil {
				return nil, fmt.Errorf("Failed detecting unknown instances: %w", err)
			}

		case drivers.VolumeTypeCustom:
			// Get a new volume from the one returned by the storage driver.
			// This sets a new UUID for the volume that will be used later on for its database entry.
			poolVol = b.GetNewVolume(poolVol.Type(), poolVol.ContentType(), poolVol.Name(), poolVol.Config())
			err = b.detectUnknownCustomVolume(&poolVol, projectVols, progressReporter)
			if err != nil {
				return nil, fmt.Errorf("Failed detecting unknown custom volumes: %w", err)
			}
		}
	}

	return projectVols, nil
}

// cleanupUnknownVolumeMountPath cleans up the left over mount path using the volume's UUID.
// In case an unknown volume wasn't known in the DB, we couldn't normalize it to find out its actual name.
// This caused the volume to be mounted under its UUID (last part of the mount path).
// After recovery the volume gets mounted under its actual name which would leave an empty directory behind.
func (b *lxdBackend) cleanupUnknownVolumeMountPath(poolVol *drivers.Volume) error {
	// Cleanup is only required for volumes which don't have a name.
	// This is the subset of volumes returned from drivers using UUID's for the volume name
	// which weren't yet known to LXD before running the recovery.
	if b.driver.Info().UUIDVolumeNames && poolVol.Name() == "" {
		mountPath := poolVol.MountPath()
		mountPathBase := path.Base(mountPath)

		// It looks like the mount path already used the instance's name so skip the cleanup.
		if mountPathBase != poolVol.Config()["volatile.uuid"] {
			return nil
		}

		mountPathEmpty, err := shared.PathIsEmpty(mountPath)
		if err != nil {
			return fmt.Errorf("Failed checking if unknown volume's directory %q is empty: %w", mountPath, err)
		}

		if !mountPathEmpty {
			return fmt.Errorf("Cannot cleanup unknown volume's directory %q as it's not empty", mountPath)
		}

		err = os.Remove(mountPath)
		if err != nil {
			return fmt.Errorf("Failed cleaning up unknown volume's directory %q: %w", mountPath, err)
		}
	}

	return nil
}

// detectUnknownInstanceAndCustomVolumes parses the given volume's backup config and detects if an instance's volume is unknown.
// It then runs a series of consistency checks that compare the contents of the backup file to
// the state of the volume on disk, and if all checks out, it adds the parsed backup file contents to projectVols.
// In any case it also checks whether or not the instance has unknown custom volumes attached and appends them to projectVols too.
// If any custom volumes were found, they are each put into their own backup config and removed from the instance's backup config.
// This follows the same process applied by detectUnknownCustomVolume.
func (b *lxdBackend) detectUnknownInstanceAndCustomVolumes(vol *drivers.Volume, projectVols map[string][]*backupConfig.Config, progressReporter ioprogress.ProgressReporter) error {
	var backupConf *backupConfig.Config
	var err error

	mountPath := vol.MountPath()

	volRoot, err := os.OpenRoot(mountPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("Failed opening volume mount path %q: %w", mountPath, err)
	}

	var backupFile os.FileInfo

	if volRoot != nil {
		defer func() { _ = volRoot.Close() }()

		backupFile, err = volRoot.Lstat("backup.yaml")
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("Failed getting info for backup.yaml in volume mount path %q: %w", mountPath, err)
		}
	}

	// If the instance is running, it should already be mounted, so check if the backup file
	// is already accessible, and if so parse it directly, without disturbing the mount count.
	// It is important to not always run the volume's MountTask.
	// In a situation in which the instance is still running, but the DB was lost and the LXD daemon was restarted,
	// the mount's ref counter is lost and not restored on start up.
	// That means when running MountTask, it won't interfere with the running instance, but as there
	// aren't anymore traces of the original mount, it will try to unmount the volume as the ref counter
	// will be zero at the end of MountTask.
	if backupFile != nil {
		backupConf, err = backup.ParseConfigYamlFile(volRoot)
		if err != nil {
			return fmt.Errorf("Failed parsing backup.yaml file: %w", err)
		}
	} else {
		// If backup file not accessible, we take this to mean the instance isn't running
		// and so we need to mount the volume to access the backup file and then unmount.
		// This will also create the mount path if needed.
		err = vol.MountTask(func(_ string, _ ioprogress.ProgressReporter) error {
			// Open up the root again after mounting the volume.
			volRoot, err := os.OpenRoot(mountPath)
			if err != nil {
				return fmt.Errorf("Failed opening volume mount path %q: %w", mountPath, err)
			}

			defer func() { _ = volRoot.Close() }()

			backupConf, err = backup.ParseConfigYamlFile(volRoot)
			if err != nil {
				return fmt.Errorf("Failed parsing backup.yaml file: %w", err)
			}

			return nil
		}, progressReporter)
		if err != nil {
			return err
		}

		err = b.cleanupUnknownVolumeMountPath(vol)
		if err != nil {
			return fmt.Errorf("Failed cleaning up mount path %q of unknown volume: %w", vol.MountPath(), err)
		}
	}

	if backupConf.Instance == nil {
		// Drivers with UUID based volume names don't populate a name.
		// Instead return the volume's custom mount path which contains its UUID for reference.
		if b.driver.Info().UUIDVolumeNames {
			return fmt.Errorf("Instance on volume path %q has no instance information in its backup file", vol.MountPath())
		}

		return fmt.Errorf("Instance on volume %q has no instance information in its backup file", vol.Name())
	}

	instName := backupConf.Instance.Name
	projectName := backupConf.Instance.Project

	// Run some consistency checks on the backup file contents.
	if backupConf.Pools != nil {
		rootVolPool, err := backupConf.RootVolumePool()
		if err != nil {
			return fmt.Errorf("Failed getting the root volume's pool: %w", err)
		}

		if rootVolPool.Name != b.name {
			return fmt.Errorf("Instance %q in project %q has pool name mismatch in its backup file (%q does not match's pool's %q)", instName, projectName, rootVolPool.Name, b.name)
		}

		if rootVolPool.Driver != b.Driver().Info().Name {
			return fmt.Errorf("Instance %q in project %q has pool driver mismatch in its backup file (%q does not match's pool's %q)", instName, projectName, rootVolPool.Driver, b.Driver().Name())
		}
	}

	volType := vol.Type()

	apiInstType, err := VolumeTypeToAPIInstanceType(volType)
	if err != nil {
		return fmt.Errorf("Failed checking instance type for instance %q in project %q: %w", instName, projectName, err)
	}

	if apiInstType != api.InstanceType(backupConf.Instance.Type) {
		return fmt.Errorf("Instance %q in project %q has a different instance type in its backup file (%q)", instName, projectName, backupConf.Instance.Type)
	}

	rootVol, err := backupConf.RootVolume()
	if err != nil {
		return fmt.Errorf("Instance %q in project %q has no volume information in its backup file: %w", instName, projectName, err)
	}

	if instName != rootVol.Name {
		return fmt.Errorf("Instance %q in project %q has a different volume name in its backup file (%q)", instName, projectName, rootVol.Name)
	}

	instVolDBType, err := cluster.StoragePoolVolumeTypeFromName(rootVol.Type)
	if err != nil {
		return fmt.Errorf("Failed checking instance volume type for instance %q in project %q: %w", instName, projectName, err)
	}

	instVolType := VolumeDBTypeToType(instVolDBType)

	if volType != instVolType {
		return fmt.Errorf("Instance %q in project %q has a different volume type in its backup file (%q)", instName, projectName, rootVol.Type)
	}

	var instID int
	var instSnapshots []string

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Check if an entry for the instance already exists in the DB.
		instID, err = tx.GetInstanceID(ctx, projectName, instName)
		if err != nil && !response.IsNotFoundError(err) {
			return err
		}

		instSnapshots, err = tx.GetInstanceSnapshotsNames(ctx, projectName, instName)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Check if any entry for the instance volume already exists in the DB.
	// This will return no record for any temporary pool structs being used (as ID is -1).
	volume, err := VolumeDBGet(b, projectName, instName, volType)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	// Check if either instance or storage volume already exist in the DB.
	// If only one of them exists this is considered to be an error.
	if instID > 0 && volume == nil {
		return fmt.Errorf("Instance %q in project %q already has instance DB record", instName, projectName)
	} else if instID <= 0 && volume != nil {
		return fmt.Errorf("Instance %q in project %q already has storage DB record", instName, projectName)
	}

	backupVolConfCache := NewStorageCache(b)

	// Iterate over the custom volumes attached to the instance.
	for _, customVol := range backupConf.Volumes {
		if customVol == nil {
			return fmt.Errorf("Instance %q in project %q has nil custom volume in backup file", instName, projectName)
		}

		// Skip the instances root volume.
		if customVol == rootVol {
			continue
		}

		var customVolConfigPool *api.StoragePool

		// Fetch the custom volume's corresponding pool representation from the backup config's list of pools.
		for _, pool := range backupConf.Pools {
			if pool.Name == customVol.Pool {
				customVolConfigPool = pool.StoragePool
				break
			}
		}

		// The custom volume might be located on a different pool.
		// Therefore try to load the right pool.
		customVolPool, err := backupVolConfCache.GetPool(customVol.Pool)
		if err != nil {
			if !api.StatusErrorCheck(err, http.StatusNotFound) {
				return fmt.Errorf("Failed loading pool %q for custom volume %q in project %q: %w", customVol.Pool, customVol.Name, customVol.Project, err)
			}

			// We don't know the pool which hosts the custom volume.
			// Try to add both the pool and custom volume to allow notifying the user.

			// In case the custom volume's pool is missing from the list of pools,
			// that is a break of protocol for the version 2 metadata format.
			// To allow this check being backwards compatible with older metadata formats, we skip this custom volume
			// as we cannot collect enough information to provide a hint about the pool creation.
			if customVolConfigPool == nil {
				continue
			}

			// Initialise a temporary pool with the recovered info.
			poolInfo := api.StoragePool{
				Name:   customVolConfigPool.Name,
				Driver: customVolConfigPool.Driver,
				Config: customVolConfigPool.Config,
				Status: api.StoragePoolStatusCreated,
			}

			customVolPool, err = NewTemporary(b.state, &poolInfo)
			if err != nil {
				return fmt.Errorf("Failed initialising unknown pool %q: %w", customVolConfigPool.Name, err)
			}

			// Populate configuration with default values.
			err := customVolPool.Driver().FillConfig()
			if err != nil {
				return fmt.Errorf("Failed evaluating the default configuration values for unknown pool %q: %w", customVolConfigPool.Name, err)
			}

			err = customVolPool.Driver().Validate(poolInfo.Config)
			if err != nil {
				return fmt.Errorf("Failed config validation for unknown pool %q: %w", customVolConfigPool.Name, err)
			}
		}

		// Check if any entry for the custom volume already exists in the DB.
		// This will return no record for any temporary pool structs being used (as ID is -1).
		volume, err := VolumeDBGet(customVolPool, customVol.Project, customVol.Name, drivers.VolumeTypeCustom)
		if err != nil && !response.IsNotFoundError(err) {
			return fmt.Errorf("Failed checking if custom volume %q in project %q exists on pool %q: %w", customVol.Name, customVol.Project, customVolPool.Name(), err)
		}

		if volume != nil {
			// Storage record already exists in DB, no recovery needed.
			continue
		}

		// Use the last modification time from the instance's backup config.
		backupConf := backupConfig.NewConfig(backupConf.LastModified())
		backupConf.Volumes = []*backupConfig.Volume{customVol}

		backupConf.Pools = []*backupConfig.BackupStoragePool{{StoragePool: customVolConfigPool}}

		// Add custom volume to unknown volumes list for the project.
		if projectVols[customVol.Project] == nil {
			projectVols[customVol.Project] = []*backupConfig.Config{backupConf}
		} else {
			projectVols[customVol.Project] = append(projectVols[customVol.Project], backupConf)
		}
	}

	// Unset the custom volumes as we don't want them to be returned twice.
	// Once as a custom volume backup config and another time as part of the instance's backup config.
	backupConf.Volumes = slices.DeleteFunc(backupConf.Volumes, func(vol *backupConfig.Volume) bool {
		return vol != rootVol
	})

	// Instance record and storage record don't exist in DB, continue recovering the instance.
	if instID <= 0 && volume == nil {
		// Check snapshots are consistent between storage layer and backup config file.
		_, err = b.CheckInstanceBackupFileSnapshots(backupConf, projectName, nil)
		if err != nil {
			return fmt.Errorf("Instance %q in project %q has snapshot inconsistency: %w", instName, projectName, err)
		}

		// Check there are no existing DB records present for snapshots.
		for _, snapshot := range backupConf.Snapshots {
			if snapshot == nil {
				return fmt.Errorf("Instance %q in project %q has nil snapshot in backup file", instName, projectName)
			}

			fullSnapshotName := drivers.GetSnapshotVolumeName(instName, snapshot.Name)

			// Check if an entry for the instance already exists in the DB.
			if slices.Contains(instSnapshots, fullSnapshotName) {
				return fmt.Errorf("Instance %q snapshot %q in project %q already has instance DB record", instName, snapshot.Name, projectName)
			}

			// Check if any entry for the instance snapshot volume already exists in the DB.
			// This will return no record for any temporary pool structs being used (as ID is -1).
			volume, err := VolumeDBGet(b, projectName, fullSnapshotName, volType)
			if err != nil && !response.IsNotFoundError(err) {
				return fmt.Errorf("Failed checking if instance %q snapshot %q volume in project %q exists on pool %q: %w", instName, snapshot.Name, projectName, b.Name(), err)
			} else if volume != nil {
				return fmt.Errorf("Instance %q snapshot %q in project %q already has storage DB record", instName, snapshot.Name, projectName)
			}
		}

		// Add to volume to unknown volumes list for the project.
		if projectVols[projectName] == nil {
			projectVols[projectName] = []*backupConfig.Config{backupConf}
		} else {
			projectVols[projectName] = append(projectVols[projectName], backupConf)
		}
	}

	return nil
}

// detectUnknownCustomVolume detects if a volume is unknown and if so attempts to discover the filesystem of the
// volume (for filesystem volumes). It then runs a series of consistency checks, and if all checks out, it adds
// generates a simulated backup config for the custom volume and adds it to projectVols.
func (b *lxdBackend) detectUnknownCustomVolume(vol *drivers.Volume, projectVols map[string][]*backupConfig.Config, progressReporter ioprogress.ProgressReporter) error {
	volType := vol.Type()

	projectName, volName := project.StorageVolumeParts(vol.Name())

	// Check if any entry for the custom volume already exists in the DB.
	// This will return no record for any temporary pool structs being used (as ID is -1).
	volume, err := VolumeDBGet(b, projectName, volName, volType)
	if err != nil && !response.IsNotFoundError(err) {
		return err
	} else if volume != nil {
		return nil // Storage record already exists in DB, no recovery needed.
	}

	// Get a list of snapshots that exist on storage device.
	snapshots, err := b.driver.VolumeSnapshots(*vol)
	if err != nil {
		return err
	}

	contentType := vol.ContentType()
	var apiContentType string

	switch contentType {
	case drivers.ContentTypeBlock:
		apiContentType = cluster.StoragePoolVolumeContentTypeNameBlock
	case drivers.ContentTypeISO:
		apiContentType = cluster.StoragePoolVolumeContentTypeNameISO
	case drivers.ContentTypeFS:
		apiContentType = cluster.StoragePoolVolumeContentTypeNameFS

		// Detect block volume filesystem (by mounting it (if not already) with filesystem probe mode).
		if vol.IsBlockBacked() {
			var blockFS string
			mountPath := vol.MountPath()
			if filesystem.IsMountPoint(mountPath) {
				blockFS, err = filesystem.Detect(mountPath)
				if err != nil {
					return err
				}
			} else {
				err = vol.MountTask(func(mountPath string, _ ioprogress.ProgressReporter) error {
					blockFS, err = filesystem.Detect(mountPath)
					if err != nil {
						return err
					}

					return nil
				}, progressReporter)
				if err != nil {
					return err
				}
			}

			// Record detected filesystem in config.
			vol.Config()["block.filesystem"] = blockFS
		}

	default:
		return fmt.Errorf("Unknown custom volume content type %q", contentType)
	}

	// This may not always be the correct thing to do, but seeing as we don't know what the volume's config
	// was lets take a best guess that it was the default config.
	err = b.driver.FillVolumeConfig(*vol)
	if err != nil {
		return fmt.Errorf("Failed filling custom volume default config: %w", err)
	}

	// Check the filesystem detected is valid for the storage driver.
	err = b.driver.ValidateVolume(*vol, false)
	if err != nil {
		return fmt.Errorf("Failed custom volume validation: %w", err)
	}

	customVol := &backupConfig.Volume{
		Pool:        b.name,
		Project:     projectName,
		Name:        volName,
		Type:        cluster.StoragePoolVolumeTypeNameCustom,
		ContentType: apiContentType,
		Config:      vol.Config(),
	}

	// Populate snapshot volumes.
	for _, snapOnlyName := range snapshots {
		snapFullName := drivers.GetSnapshotVolumeName(volName, snapOnlyName)

		// Have to assume the snapshot volume config is same as parent.
		snapVol := b.GetNewVolume(volType, contentType, snapFullName, vol.Config())

		customVol.Snapshots = append(customVol.Snapshots, &api.StorageVolumeSnapshot{
			Name:        snapOnlyName, // Snapshot only name, not full name.
			Config:      snapVol.Config(),
			ContentType: apiContentType,
		})
	}

	// When crafting the backup config of a custom volume, always include the volume
	// itself and its respective pool in the lists of volumes and pools.
	backupConf := &backupConfig.Config{
		Volumes: []*backupConfig.Volume{customVol},
		Pools:   []*backupConfig.BackupStoragePool{{StoragePool: &b.db}},
	}

	// Add to volume to unknown volumes list for the project.
	if projectVols[projectName] == nil {
		projectVols[projectName] = []*backupConfig.Config{backupConf}
	} else {
		projectVols[projectName] = append(projectVols[projectName], backupConf)
	}

	return nil
}

// ImportInstance takes an existing instance volume on the storage backend and ensures that the volume directories
// and symlinks are restored as needed to make it operational with LXD. Used during the recovery import stage.
// If the instance exists on the local cluster member then the local mount status is restored as needed.
// If the optional poolVol argument is provided then it is used to create the storage volume database records.
func (b *lxdBackend) ImportInstance(inst instance.Instance, poolVol *backupConfig.Config, progressReporter ioprogress.ProgressReporter) (revert.Hook, error) {
	l := b.logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
	l.Debug("ImportInstance started")
	defer l.Debug("ImportInstance finished")

	volType, err := InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return nil, err
	}

	var snapshots []string

	err = b.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get any snapshots the instance has in the format <instance name>/<snapshot name>.
		snapshots, err = tx.GetInstanceSnapshotsNames(ctx, inst.Project().Name, inst.Name())

		return err
	})
	if err != nil {
		return nil, err
	}

	contentType := InstanceContentType(inst)

	revert := revert.New()
	defer revert.Fail()

	var volumeConfig map[string]string

	var rootVol *backupConfig.Volume
	if poolVol != nil {
		rootVol, err = poolVol.RootVolume()
		if err != nil {
			return nil, fmt.Errorf("Failed getting the root volume: %w", err)
		}

		// Use volume config from backup file config if present.
		volumeConfig = rootVol.Config
	}

	// Generate the effective root device volume for instance.
	volStorageName := project.Instance(inst.Project().Name, inst.Name())

	// Copy the volume's config so VolumeDBCreate can safely modify the copy if needed.
	// Don't generate a new UUID as we are importing an existing instance's volume.
	vol := b.GetVolume(volType, contentType, volStorageName, volumeConfig)

	volConfig := vol.Config()

	// In case the instance got lost on an old LXD which didn't set a volume's UUID,
	// ensure we set a new one.
	if volConfig["volatile.uuid"] == "" {
		volConfig["volatile.uuid"] = uuid.New().String()
	}

	// Create storage volume database records if in recover mode.
	if poolVol != nil {
		creationDate := inst.CreationDate()

		if rootVol != nil {
			if !rootVol.CreatedAt.IsZero() {
				creationDate = rootVol.CreatedAt
			}
		}

		// Validate config and create database entry for recovered storage volume.
		err = VolumeDBCreate(b, inst.Project().Name, inst.Name(), "", volType, false, vol.Config(), creationDate, time.Time{}, contentType, false, true)
		if err != nil {
			return nil, err
		}

		revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, inst.Name(), volType) })

		if len(snapshots) > 0 && len(rootVol.Snapshots) > 0 {
			// Create storage volume snapshot DB records from the entries in the backup file config.
			for i, poolVolSnap := range rootVol.Snapshots {
				if poolVolSnap == nil {
					return nil, fmt.Errorf("Nil root volume snapshot definition found at index %d", i)
				}

				fullSnapName := drivers.GetSnapshotVolumeName(inst.Name(), poolVolSnap.Name)

				// Copy volume config from backup file if present,
				// so VolumeDBCreate can safely modify the copy if needed.
				// Don't generate a new UUID as we are importing an existing instance's snapshot volume.
				snapVol := b.GetVolume(volType, contentType, fullSnapName, poolVolSnap.Config)

				snapVolConfig := snapVol.Config()

				// See the comment for the instance's root volume above.
				// The same also applies for its snapshots.
				if snapVolConfig["volatile.uuid"] == "" {
					snapVolConfig["volatile.uuid"] = uuid.New().String()
				}

				// Validate config and create database entry for recovered storage volume.
				err = VolumeDBCreate(b, inst.Project().Name, fullSnapName, poolVolSnap.Description, volType, true, snapVol.Config(), poolVolSnap.CreatedAt, time.Time{}, contentType, false, true)
				if err != nil {
					return nil, err
				}

				revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, fullSnapName, volType) })
			}
		} else {
			b.logger.Warn("Missing volume snapshot info in backup config, using parent volume config")

			// Create storage volume snapshot DB records based on instance snapshot list, as the
			// backup config doesn't contain the required info. This is needed because there was a
			// historical bug that meant that the instance's backup file didn't store the storage
			// volume snapshot info.
			for _, i := range snapshots {
				fullSnapName := i // Local var for revert.

				// Copy the parent volume's config,
				// so VolumeDBCreate can safely modify the copy if needed.
				snapVol := b.GetNewVolume(volType, contentType, fullSnapName, volumeConfig)

				// Validate config and create database entry for new storage volume.
				err = VolumeDBCreate(b, inst.Project().Name, fullSnapName, "", volType, true, snapVol.Config(), time.Time{}, time.Time{}, contentType, false, true)
				if err != nil {
					return nil, err
				}

				revert.Add(func() { _ = VolumeDBDelete(b, inst.Project().Name, fullSnapName, volType) })
			}
		}
	}

	err = b.applyInstanceRootDiskOverrides(inst, &vol)
	if err != nil {
		return nil, err
	}

	err = vol.EnsureMountPath()
	if err != nil {
		return nil, err
	}

	// Only attempt to restore mount status on instance's local cluster member.
	if inst.Location() == b.state.ServerName {
		l.Debug("Restoring local instance mount status")

		if inst.IsRunning() {
			// If the instance is running then this implies the volume is mounted, but if the LXD
			// daemon has been restarted since the DB records were removed then there will be no mount
			// reference counter showing the volume is in use. If this is the case then call mount the
			// volume to increment the reference counter.
			if !vol.MountInUse() {
				_, err = b.MountInstance(inst, progressReporter)
				if err != nil {
					return nil, fmt.Errorf("Failed mounting instance: %w", err)
				}
			}
		} else {
			// If the instance isn't running then try and unmount it to ensure consistent state after
			// import.
			err = b.UnmountInstance(inst, progressReporter)
			if err != nil {
				return nil, fmt.Errorf("Failed unmounting instance: %w", err)
			}
		}
	}

	// Create symlink.
	err = b.ensureInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name(), vol.MountPath())
	if err != nil {
		return nil, err
	}

	revert.Add(func() {
		// Remove symlinks.
		_ = b.removeInstanceSymlink(inst.Type(), inst.Project().Name, inst.Name())
		_ = b.removeInstanceSnapshotSymlinkIfUnused(inst.Type(), inst.Project().Name, inst.Name())
	})

	// Create snapshot mount paths and snapshot symlink if needed.
	if len(snapshots) > 0 {
		for _, snapName := range snapshots {
			_, snapOnlyName, _ := api.GetParentAndSnapshotName(snapName)
			l.Debug("Ensuring instance snapshot mount path", logger.Ctx{"snapshot": snapOnlyName})

			snapVol, err := vol.NewSnapshot(snapOnlyName)
			if err != nil {
				return nil, err
			}

			err = snapVol.EnsureMountPath()
			if err != nil {
				return nil, err
			}
		}

		err = b.ensureInstanceSnapshotSymlink(inst.Type(), inst.Project().Name, inst.Name())
		if err != nil {
			return nil, err
		}
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, err
}

// BackupCustomVolume creates a backup of an existing custom volume.
func (b *lxdBackend) BackupCustomVolume(projectName string, volName string, tarWriter *instancewriter.InstanceTarWriter, optimized bool, snapshots bool, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volume": volName, "optimized": optimized, "snapshots": snapshots})
	l.Debug("BackupCustomVolume started")
	defer l.Debug("BackupCustomVolume finished")

	volume, err := VolumeDBGet(b, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return err
	}

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volume.Name)

	contentDBType, err := cluster.StoragePoolVolumeContentTypeFromName(volume.ContentType)
	if err != nil {
		return err
	}

	contentType := VolumeDBContentTypeToContentType(contentDBType)

	if contentType != drivers.ContentTypeFS && contentType != drivers.ContentTypeBlock {
		return fmt.Errorf("Volume of content type %q cannot be backed up", contentType)
	}

	var snapNames []string
	var sourceSnapshots []drivers.Volume
	if snapshots {
		// Get snapshots in age order, oldest first, and pass names to storage driver.
		volSnaps, err := VolumeDBSnapshotsGet(b, projectName, volName, drivers.VolumeTypeCustom)
		if err != nil {
			return err
		}

		snapNames = make([]string, 0, len(volSnaps))
		sourceSnapshots = make([]drivers.Volume, 0, len(volSnaps))
		for _, volSnap := range volSnaps {
			_, snapName, _ := api.GetParentAndSnapshotName(volSnap.Name)
			snapNames = append(snapNames, snapName)

			snapshotStorageName := project.StorageVolume(projectName, volSnap.Name)
			sourceSnapshots = append(sourceSnapshots, b.GetVolume(drivers.VolumeTypeCustom, contentType, snapshotStorageName, volSnap.Config))
		}
	}

	vol := b.GetVolume(drivers.VolumeTypeCustom, drivers.ContentType(volume.ContentType), volStorageName, volume.Config)

	volCopy := drivers.NewVolumeCopy(vol, sourceSnapshots...)

	err = b.driver.BackupVolume(volCopy, projectName, tarWriter, optimized, snapNames, progressReporter)
	if err != nil {
		return err
	}

	return nil
}

// CreateCustomVolumeFromISO creates a custom volume from the given ISO source data.
func (b *lxdBackend) CreateCustomVolumeFromISO(ctx context.Context, projectName string, volName string, srcData io.ReadSeeker, size int64, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volume": volName})
	l.Debug("CreateCustomVolumeFromISO started")
	defer l.Debug("CreateCustomVolumeFromISO finished")

	// Validate the name of the volume as this could be malicious.
	err := drivers.ValidVolumeName(volName)
	if err != nil {
		return fmt.Errorf("Invalid volume name %q: %w", volName, err)
	}

	// Check whether we are allowed to create volumes.
	req := api.StorageVolumesPost{
		Name: volName,
		Config: map[string]string{
			"size": strconv.FormatInt(size, 10),
		},
	}

	err = b.state.DB.Cluster.Transaction(b.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		return limits.AllowVolumeCreation(ctx, b.state.GlobalConfig, tx, projectName, b.name, req)
	})
	if err != nil {
		return fmt.Errorf("Failed checking volume creation allowed: %w", err)
	}

	revert := revert.New()
	defer revert.Fail()

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	vol := b.GetNewVolume(drivers.VolumeTypeCustom, drivers.ContentTypeISO, volStorageName, req.Config)

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		return fmt.Errorf("Cannot create volume %q, volume already exists on storage pool %q", volName, b.name)
	}

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, projectName, volName, "", vol.Type(), false, vol.Config(), time.Now(), time.Time{}, vol.ContentType(), true, true)
	if err != nil {
		return fmt.Errorf("Failed creating database entry for custom volume: %w", err)
	}

	revert.Add(func() { _ = VolumeDBDelete(b, projectName, volName, vol.Type()) })

	_, err = srcData.Seek(0, io.SeekStart)
	if err != nil {
		return err
	}

	volFiller := drivers.VolumeFiller{
		Fill: b.isoFiller(srcData),
	}

	// Unpack the ISO into the new storage volume(s).
	err = b.driver.CreateVolume(vol, &volFiller, progressReporter)
	if err != nil {
		return fmt.Errorf("Failed creating volume: %w", err)
	}

	eventCtx := logger.Ctx{"type": vol.Type()}
	if !b.Driver().Info().Remote {
		eventCtx["location"] = b.state.ServerName
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeCreated.Event(ctx, vol, string(vol.Type()), projectName, eventCtx))

	revert.Success()
	return nil
}

// CreateCustomVolumeFromTarball creates a custom volume from the given backup info.
func (b *lxdBackend) CreateCustomVolumeFromTarball(ctx context.Context, projectName string, volName string, srcData *os.File, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": projectName, "volume": volName})
	l.Debug("CreateCustomVolumeFromTarball started")
	defer l.Debug("CreateCustomVolumeFromTarball finished")

	// Validate the name of the volume as this could be malicious.
	err := drivers.ValidVolumeName(volName)
	if err != nil {
		return fmt.Errorf("Invalid volume name %q: %w", volName, err)
	}

	// Check whether we are allowed to create volumes.
	req := api.StorageVolumesPost{
		Name:   volName,
		Config: map[string]string{},
	}

	err = b.state.DB.Cluster.Transaction(b.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		return limits.AllowVolumeCreation(ctx, b.state.GlobalConfig, tx, projectName, b.name, req)
	})
	if err != nil {
		return fmt.Errorf("Failed checking volume creation allowed: %w", err)
	}

	revert := revert.New()
	defer revert.Fail()

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(projectName, volName)

	vol := b.GetNewVolume(drivers.VolumeTypeCustom, drivers.ContentTypeFS, volStorageName, req.Config)

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		return fmt.Errorf("Cannot create volume %q, volume already exists on storage pool %q", volName, b.name)
	}

	// Validate config and create database entry for new storage volume.
	err = VolumeDBCreate(b, projectName, volName, "", vol.Type(), false, vol.Config(), time.Now(), time.Time{}, vol.ContentType(), true, true)
	if err != nil {
		return fmt.Errorf("Failed creating database entry for custom volume: %w", err)
	}

	revert.Add(func() { _ = VolumeDBDelete(b, projectName, volName, vol.Type()) })

	// Create new empty volume.
	err = b.driver.CreateVolume(vol, nil, nil)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = b.driver.DeleteVolume(vol, progressReporter) })

	// Mount the volume to unpack the tarball into it.
	err = b.driver.MountVolume(vol, progressReporter)
	if err != nil {
		return err
	}

	revert.Add(func() { _, _ = b.driver.UnmountVolume(vol, false, progressReporter) })

	mountPath := vol.MountPath()
	err = archive.UnpackRaw(b.state, srcData.Name(), mountPath, vol.IsBlockBacked(), nil)
	if err != nil {
		return err
	}

	// Run EnsureMountPath after mounting and unpacking to ensure the mounted directory has the
	// correct permissions set.
	err = vol.EnsureMountPath()
	if err != nil {
		return err
	}

	revert.Success()

	_, err = b.driver.UnmountVolume(vol, false, progressReporter)
	if err != nil {
		return err
	}

	eventCtx := logger.Ctx{"type": vol.Type()}
	if !b.Driver().Info().Remote {
		eventCtx["location"] = b.state.ServerName
	}

	b.state.Events.SendLifecycle(projectName, lifecycle.StorageVolumeCreated.Event(ctx, vol, string(vol.Type()), projectName, eventCtx))

	return nil
}

// CreateCustomVolumeFromBackup creates a custom volume from the given backup info.
func (b *lxdBackend) CreateCustomVolumeFromBackup(ctx context.Context, srcBackup backup.Info, srcData io.ReadSeeker, progressReporter ioprogress.ProgressReporter) error {
	l := b.logger.AddContext(logger.Ctx{"project": srcBackup.Project, "volume": srcBackup.Name, "snapshots": srcBackup.Snapshots, "optimizedStorage": *srcBackup.OptimizedStorage})
	l.Debug("CreateCustomVolumeFromBackup started")
	defer l.Debug("CreateCustomVolumeFromBackup finished")

	if srcBackup.Config == nil {
		return errors.New("Valid volume config not found in index")
	}

	customVol, err := srcBackup.Config.CustomVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the custom volume: %w", err)
	}

	if len(srcBackup.Snapshots) != len(customVol.Snapshots) {
		return errors.New("Valid volume snapshot config not found in index")
	}

	// Validate the names in the index.yaml file as these could be malicious.
	err = drivers.ValidVolumeName(srcBackup.Name)
	if err != nil {
		return fmt.Errorf("Invalid backup name %q: %w", srcBackup.Name, err)
	}

	err = drivers.ValidVolumeName(customVol.Name)
	if err != nil {
		return fmt.Errorf("Invalid volume name %q: %w", customVol.Name, err)
	}

	for _, snapName := range srcBackup.Snapshots {
		err = drivers.ValidVolumeName(snapName)
		if err != nil {
			return fmt.Errorf("Invalid backup snapshot name %q: %w", snapName, err)
		}
	}

	for i, snap := range customVol.Snapshots {
		if snap == nil {
			return fmt.Errorf("Nil custom volume snapshot definition found at index %d", i)
		}

		err = drivers.ValidVolumeName(snap.Name)
		if err != nil {
			return fmt.Errorf("Invalid custom volume snapshot name %q: %w", snap.Name, err)
		}
	}

	// Check whether we are allowed to create volumes.
	req := api.StorageVolumesPost{
		Config: customVol.Config,
		Name:   srcBackup.Name,
	}

	err = b.state.DB.Cluster.Transaction(b.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		return limits.AllowVolumeCreation(ctx, b.state.GlobalConfig, tx, srcBackup.Project, b.name, req)
	})
	if err != nil {
		return fmt.Errorf("Failed checking volume creation allowed: %w", err)
	}

	revert := revert.New()
	defer revert.Fail()

	// Get the volume name on storage.
	volStorageName := project.StorageVolume(srcBackup.Project, srcBackup.Name)

	vol := b.GetNewVolume(drivers.VolumeTypeCustom, drivers.ContentType(customVol.ContentType), volStorageName, customVol.Config)

	volExists, err := b.driver.HasVolume(vol)
	if err != nil {
		return err
	}

	if volExists {
		return fmt.Errorf("Cannot create volume %q, volume already exists on storage pool %q", srcBackup.Name, b.name)
	}

	// Validate config and create database entry for new storage volume.
	// Strip unsupported config keys (in case the export was made from a different type of storage pool).
	err = VolumeDBCreate(b, srcBackup.Project, srcBackup.Name, customVol.Description, vol.Type(), false, vol.Config(), customVol.CreatedAt, time.Time{}, vol.ContentType(), true, true)
	if err != nil {
		return err
	}

	revert.Add(func() { _ = VolumeDBDelete(b, srcBackup.Project, srcBackup.Name, vol.Type()) })

	sourceSnapshots := make([]drivers.Volume, 0, len(customVol.Snapshots))

	// Create database entries for new storage volume snapshots.
	for i, s := range customVol.Snapshots {
		if s == nil {
			return fmt.Errorf("Nil custom volume snapshot definition found at index %d", i)
		}

		snapshot := s // Local var for revert.
		snapName := snapshot.Name

		// Due to a historical bug, the volume snapshot names were sometimes written in their full form
		// (<parent>/<snap>) rather than the expected snapshot name only form, so we need to handle both.
		if shared.IsSnapshot(snapshot.Name) {
			_, snapName, _ = api.GetParentAndSnapshotName(snapshot.Name)
		}

		fullSnapName := drivers.GetSnapshotVolumeName(srcBackup.Name, snapName)
		snapVolStorageName := project.StorageVolume(srcBackup.Project, fullSnapName)
		snapVol := b.GetNewVolume(drivers.VolumeTypeCustom, drivers.ContentType(customVol.ContentType), snapVolStorageName, snapshot.Config)

		// Validate config and create database entry for new storage volume.
		// Strip unsupported config keys (in case the export was made from a different type of storage pool).
		var snapExpiryDate time.Time
		if snapshot.ExpiresAt != nil {
			snapExpiryDate = *snapshot.ExpiresAt
		}

		err = VolumeDBCreate(b, srcBackup.Project, fullSnapName, snapshot.Description, snapVol.Type(), true, snapVol.Config(), snapshot.CreatedAt, snapExpiryDate, snapVol.ContentType(), true, true)
		if err != nil {
			return err
		}

		revert.Add(func() { _ = VolumeDBDelete(b, srcBackup.Project, fullSnapName, snapVol.Type()) })

		sourceSnapshots = append(sourceSnapshots, snapVol)
	}

	volCopy := drivers.NewVolumeCopy(vol, sourceSnapshots...)

	// Unpack the backup into the new storage volume(s).
	volPostHook, revertHook, err := b.driver.CreateVolumeFromBackup(volCopy, srcBackup, srcData, progressReporter)
	if err != nil {
		return err
	}

	if revertHook != nil {
		revert.Add(revertHook)
	}

	// If the driver returned a post hook, return error as custom volumes don't need post hooks and we expect
	// the storage driver to understand this distinction and ensure that all activities done in the postHook
	// normally are done in CreateVolumeFromBackup as the DB record is created ahead of time.
	if volPostHook != nil {
		return errors.New("Custom volume restore does not support post hooks")
	}

	eventCtx := logger.Ctx{"type": vol.Type()}
	if !b.Driver().Info().Remote {
		eventCtx["location"] = b.state.ServerName
	}

	b.state.Events.SendLifecycle(srcBackup.Project, lifecycle.StorageVolumeCreated.Event(ctx, vol, string(vol.Type()), srcBackup.Project, eventCtx))

	revert.Success()
	return nil
}

// getParentVolumeUUID returns the UUID of the parent's volume.
// If the volume has no parent, an empty string is returned.
func (b *lxdBackend) getParentVolumeUUID(vol drivers.Volume, projectName string) (string, error) {
	parentName, _, isSnapshot := api.GetParentAndSnapshotName(vol.Name())
	if !isSnapshot {
		// Volume has no parent.
		return "", nil
	}

	// Ensure the parent name does not contain a project prefix.
	_, parentName = project.StorageVolumeParts(parentName)

	// Load storage volume from the database.
	parentDBVol, err := VolumeDBGet(b, projectName, parentName, vol.Type())
	if err != nil {
		return "", fmt.Errorf("Failed extracting parent UUID from snapshot %q in project %q: %w", vol.Name(), projectName, err)
	}

	// Extract parent volume UUID.
	parentUUID := parentDBVol.Config["volatile.uuid"]
	if parentUUID == "" {
		return "", fmt.Errorf("Parent volume %q of snapshot %q in project %q does not have UUID set", parentName, vol.Name(), projectName)
	}

	return parentUUID, nil
}

// GenerateInstanceCustomVolumeBackupConfig returns the backup config entry for this instance's custom volumes.
// To not require looking up all the entities from the DB for every instance, the custom volume's backup config
// can be created independently from the actual instance's main backup config by specifying an optional cache.
// The caller can decide to use this cache across multiple instances.
// That is helpful in situations where a custom volume gets updated which causes the backup config files of all
// instances using this volume to be updated.
func (b *lxdBackend) GenerateInstanceCustomVolumeBackupConfig(inst instance.Instance, cache *storageCache, snapshots bool, progressReporter ioprogress.ProgressReporter) (*backupConfig.Config, error) {
	// Setup a cache if not provided.
	// This will allow caching pool and volume backup configs for the given instance.
	if cache == nil {
		cache = NewStorageCache(b)
	}

	// Get the right project name for the disk device.
	instanceProject := inst.Project()
	projectName := project.StorageVolumeProjectFromRecord(&instanceProject, cluster.StoragePoolVolumeTypeCustom)

	var instanceBackupConf = &backupConfig.Config{}

	// Skip non-disk devices, host filesystem shares without a pool and the instance's root disk itself.
	for _, device := range inst.ExpandedDevices().Filter(filters.IsCustomVolumeDisk) {
		vol, err := cache.getVolume(projectName, device["pool"], device["source"], snapshots, progressReporter)
		if err != nil {
			// When restoring an instance from snapshot, some of the custom vols which were attached
			// whilst taking the snapshot might not exist anymore.
			// To not cause failures during restore, skip those volumes because we cannot include them in the instance's backup config.
			// These volumes are still listed in the list of instance devices and will cause an error when
			// trying to start the instance.
			// The instance cannot be started in any case until the non-existing disk device gets removed.
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				logger.Warn("Missing custom volume to include in instance's backup config", logger.Ctx{"project": projectName, "pool": device["pool"], "volume": device["source"], "instance": inst.Name()})

				continue
			}

			return nil, err
		}

		volPool, err := cache.GetPool(device["pool"])
		if err != nil {
			return nil, err
		}

		volFound := false
		for i, existingVol := range instanceBackupConf.Volumes {
			if existingVol == nil {
				return nil, fmt.Errorf("Instance backup config contains nil custom volume at index %d", i)
			}

			// A volume can be considered identical if both it's name and pool is matching.
			if existingVol.Name == vol.Name && existingVol.Pool == volPool.Name() {
				volFound = true
			}
		}

		// Append vol to the backup config if it doesn't yet exist.
		if !volFound {
			instanceBackupConf.Volumes = append(instanceBackupConf.Volumes, vol)
		}

		poolFound := false
		for _, existingPool := range instanceBackupConf.Pools {
			if existingPool.Name == volPool.Name() {
				poolFound = true
			}
		}

		// Append vol pool to the backup config if it doesn't yet exist.
		if !poolFound {
			apiPool := volPool.ToAPI()
			instanceBackupConf.Pools = append(instanceBackupConf.Pools, &backupConfig.BackupStoragePool{StoragePool: &apiPool})
		}
	}

	return instanceBackupConf, nil
}
