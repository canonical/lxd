package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flosch/pongo2"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/archive"
	"github.com/canonical/lxd/lxd/config"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/device/filters"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/locking"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/node"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/block"
	"github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/validate"
)

const defaultSnapshotPattern = "snap%d"

// ConfigDiff returns a diff of the provided configs. Additionally, it returns whether or not
// only user properties have been changed.
func ConfigDiff(oldConfig map[string]string, newConfig map[string]string) ([]string, bool) {
	changedConfig := util.ChangedConfigKeys(oldConfig, newConfig)

	// Skip on no change
	if len(changedConfig) == 0 {
		return nil, false
	}

	userOnly := !slices.ContainsFunc(changedConfig, func(key string) bool {
		return !strings.HasPrefix(key, "user.")
	})

	return changedConfig, userOnly
}

// VolumeTypeToDBType converts volume type to internal volume type DB code.
func VolumeTypeToDBType(volType drivers.VolumeType) (cluster.StoragePoolVolumeType, error) {
	switch volType {
	case drivers.VolumeTypeContainer:
		return cluster.StoragePoolVolumeTypeContainer, nil
	case drivers.VolumeTypeVM:
		return cluster.StoragePoolVolumeTypeVM, nil
	case drivers.VolumeTypeImage:
		return cluster.StoragePoolVolumeTypeImage, nil
	case drivers.VolumeTypeCustom:
		return cluster.StoragePoolVolumeTypeCustom, nil
	}

	return -1, fmt.Errorf("Invalid storage volume type: %q", volType)
}

// VolumeDBTypeToType converts internal volume type DB code to storage driver volume type.
func VolumeDBTypeToType(volDBType cluster.StoragePoolVolumeType) drivers.VolumeType {
	switch volDBType {
	case cluster.StoragePoolVolumeTypeContainer:
		return drivers.VolumeTypeContainer
	case cluster.StoragePoolVolumeTypeVM:
		return drivers.VolumeTypeVM
	case cluster.StoragePoolVolumeTypeImage:
		return drivers.VolumeTypeImage
	case cluster.StoragePoolVolumeTypeCustom:
		return drivers.VolumeTypeCustom
	}

	return drivers.VolumeTypeCustom
}

// InstanceTypeToVolumeType converts instance type to storage driver volume type.
func InstanceTypeToVolumeType(instType instancetype.Type) (drivers.VolumeType, error) {
	switch instType {
	case instancetype.Container:
		return drivers.VolumeTypeContainer, nil
	case instancetype.VM:
		return drivers.VolumeTypeVM, nil
	}

	return "", errors.New("Invalid instance type")
}

// VolumeTypeToAPIInstanceType converts storage driver volume type to API instance type type.
func VolumeTypeToAPIInstanceType(volType drivers.VolumeType) (api.InstanceType, error) {
	switch volType {
	case drivers.VolumeTypeContainer:
		return api.InstanceTypeContainer, nil
	case drivers.VolumeTypeVM:
		return api.InstanceTypeVM, nil
	}

	return api.InstanceTypeAny, errors.New("Volume type does not have equivalent instance type")
}

// VolumeContentTypeToDBContentType converts volume type to internal code.
func VolumeContentTypeToDBContentType(contentType drivers.ContentType) (cluster.StoragePoolVolumeContentType, error) {
	switch contentType {
	case drivers.ContentTypeBlock:
		return cluster.StoragePoolVolumeContentTypeBlock, nil
	case drivers.ContentTypeFS:
		return cluster.StoragePoolVolumeContentTypeFS, nil
	case drivers.ContentTypeISO:
		return cluster.StoragePoolVolumeContentTypeISO, nil
	}

	return -1, errors.New("Invalid volume content type")
}

// VolumeDBContentTypeToContentType converts internal content type DB code to driver representation.
func VolumeDBContentTypeToContentType(volDBType cluster.StoragePoolVolumeContentType) drivers.ContentType {
	switch volDBType {
	case cluster.StoragePoolVolumeContentTypeBlock:
		return drivers.ContentTypeBlock
	case cluster.StoragePoolVolumeContentTypeFS:
		return drivers.ContentTypeFS
	case cluster.StoragePoolVolumeContentTypeISO:
		return drivers.ContentTypeISO
	}

	return drivers.ContentTypeFS
}

// VolumeDBGet loads a volume from the database.
func VolumeDBGet(pool Pool, projectName string, volumeName string, volumeType drivers.VolumeType) (*db.StorageVolume, error) {
	p, ok := pool.(*lxdBackend)
	if !ok {
		return nil, errors.New("Pool is not a lxdBackend")
	}

	volDBType, err := VolumeTypeToDBType(volumeType)
	if err != nil {
		return nil, err
	}

	// Get the storage volume.
	var dbVolume *db.StorageVolume
	err = p.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, pool.ID(), projectName, volDBType, volumeName, true)
		if err != nil {
			if response.IsNotFoundError(err) {
				return fmt.Errorf("Storage volume %q in project %q of type %q does not exist on pool %q: %w", volumeName, projectName, volumeType, pool.Name(), err)
			}

			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return dbVolume, nil
}

// VolumeDBCreate creates a volume in the database.
// If volumeConfig is supplied, it is modified with any driver level default config options (if not set).
// If removeUnknownKeys is true, any unknown config keys are removed from volumeConfig rather than failing.
func VolumeDBCreate(pool Pool, projectName string, volumeName string, volumeDescription string, volumeType drivers.VolumeType, snapshot bool, volumeConfig map[string]string, creationDate time.Time, expiryDate time.Time, contentType drivers.ContentType, removeUnknownKeys bool, hasSource bool) error {
	p, ok := pool.(*lxdBackend)
	if !ok {
		return errors.New("Pool is not a lxdBackend")
	}

	// Prevent using this function to create storage volume bucket records.
	if volumeType == drivers.VolumeTypeBucket {
		return errors.New("Cannot store volume using bucket type")
	}

	// If the volumeType represents an instance type then check that the volumeConfig doesn't contain any of
	// the instance disk effective override fields (which should not be stored in the database).
	if volumeType.IsInstance() {
		for _, k := range instanceDiskVolumeEffectiveFields {
			_, found := volumeConfig[k]
			if found {
				return fmt.Errorf("Instance disk effective override field %q should not be stored in volume config", k)
			}
		}
	}

	// Convert the volume type to our internal integer representation.
	volDBType, err := VolumeTypeToDBType(volumeType)
	if err != nil {
		return err
	}

	volDBContentType, err := VolumeContentTypeToDBContentType(contentType)
	if err != nil {
		return err
	}

	// Make sure that we don't pass a nil to the next function.
	if volumeConfig == nil {
		volumeConfig = map[string]string{}
	}

	volType := VolumeDBTypeToType(volDBType)
	vol := drivers.NewVolume(pool.Driver(), pool.Name(), volType, contentType, volumeName, volumeConfig, pool.Driver().Config())

	// Set source indicator.
	vol.SetHasSource(hasSource)

	// Fill default config.
	err = pool.Driver().FillVolumeConfig(vol)
	if err != nil {
		return err
	}

	// Validate config.
	err = pool.Driver().ValidateVolume(vol, removeUnknownKeys)
	if err != nil {
		return err
	}

	// Special zfs.promote handling.
	// We don't want to store this in the database as it's a one-time operation.
	// So record its value, remove it from the config, and then restore it after DB insertion.
	// This avoids future copies of the volume inheriting the zfs.promote setting.
	volConfig := vol.Config()
	zfsPromote, zfsPromoteFound := volConfig["zfs.promote"]
	if zfsPromoteFound {
		delete(volConfig, "zfs.promote")
		defer func() {
			volConfig["zfs.promote"] = zfsPromote
		}()
	}

	err = p.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Check the project's features again, as they may have changed since the request was checked.
		if volType == drivers.VolumeTypeCustom {
			dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
			if err != nil {
				return err
			}

			apiProject, err := dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			if project.StorageVolumeProjectFromRecord(apiProject, cluster.StoragePoolVolumeTypeCustom) != projectName {
				return api.StatusErrorf(http.StatusBadRequest, "Project %q does not have features.storage.volumes enabled", projectName)
			}
		}

		// Create the database entry for the storage volume.
		if snapshot {
			_, err = tx.CreateStorageVolumeSnapshot(ctx, projectName, volumeName, volumeDescription, volDBType, pool.ID(), vol.Config(), creationDate, expiryDate)
		} else {
			_, err = tx.CreateStoragePoolVolume(ctx, projectName, volumeName, volumeDescription, volDBType, pool.ID(), vol.Config(), volDBContentType, creationDate)
		}

		return err
	})
	if err != nil {
		return fmt.Errorf("Error inserting volume %q for project %q in pool %q of type %q into database: %w", volumeName, projectName, pool.Name(), volumeType, err)
	}

	return nil
}

// VolumeDBDelete deletes a volume from the database.
func VolumeDBDelete(pool Pool, projectName string, volumeName string, volumeType drivers.VolumeType) error {
	p, ok := pool.(*lxdBackend)
	if !ok {
		return errors.New("Pool is not a lxdBackend")
	}

	// Convert the volume type to our internal integer representation.
	volDBType, err := VolumeTypeToDBType(volumeType)
	if err != nil {
		return err
	}

	err = p.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.RemoveStoragePoolVolume(ctx, projectName, volumeName, volDBType, pool.ID())
	})
	if err != nil && !response.IsNotFoundError(err) {
		return fmt.Errorf("Error deleting storage volume from database: %w", err)
	}

	return nil
}

// VolumeDBSnapshotsGet loads a list of snapshots volumes from the database.
func VolumeDBSnapshotsGet(pool Pool, projectName string, volume string, volumeType drivers.VolumeType) ([]db.StorageVolumeArgs, error) {
	p, ok := pool.(*lxdBackend)
	if !ok {
		return nil, errors.New("Pool is not a lxdBackend")
	}

	volDBType, err := VolumeTypeToDBType(volumeType)
	if err != nil {
		return nil, err
	}

	var snapshots []db.StorageVolumeArgs

	err = p.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		snapshots, err = tx.GetLocalStoragePoolVolumeSnapshotsWithType(ctx, projectName, volume, volDBType, pool.ID())

		return err
	})
	if err != nil {
		return nil, err
	}

	return snapshots, nil
}

// BucketDBCreate creates a bucket in the database.
// The supplied bucket's config may be modified with defaults for the storage pool being used.
// Returns bucket DB record ID.
func BucketDBCreate(ctx context.Context, pool Pool, projectName string, bucket *api.StorageBucketsPost) (int64, error) {
	p, ok := pool.(*lxdBackend)
	if !ok {
		return -1, errors.New("Pool is not a lxdBackend")
	}

	// Make sure that we don't pass a nil to the next function.
	if bucket.Config == nil {
		bucket.Config = map[string]string{}
	}

	bucketVolName := project.StorageVolume(projectName, bucket.Name)
	bucketVol := drivers.NewVolume(pool.Driver(), pool.Name(), drivers.VolumeTypeBucket, drivers.ContentTypeFS, bucketVolName, bucket.Config, pool.Driver().Config())

	// Fill default config.
	err := pool.Driver().FillVolumeConfig(bucketVol)
	if err != nil {
		return -1, err
	}

	// Validate bucket name.
	err = pool.Driver().ValidateBucket(bucketVol)
	if err != nil {
		return -1, err
	}

	// Validate bucket volume config.
	err = pool.Driver().ValidateVolume(bucketVol, false)
	if err != nil {
		return -1, err
	}

	var bucketID int64

	err = p.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Check the project's features again, as they may have changed since the request was checked.
		dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
		if err != nil {
			return err
		}

		apiProject, err := dbProject.ToAPI(ctx, tx.Tx())
		if err != nil {
			return err
		}

		if project.StorageBucketProjectFromRecord(apiProject) != projectName {
			return api.StatusErrorf(http.StatusBadRequest, "Project %q does not have features.storage.buckets enabled", projectName)
		}

		// Create the database entry for the storage bucket.
		bucketID, err = tx.CreateStoragePoolBucket(ctx, p.ID(), projectName, *bucket)

		return err
	})
	if err != nil {
		return -1, fmt.Errorf("Failed inserting storage bucket %q for project %q in pool %q into database: %w", bucket.Name, projectName, pool.Name(), err)
	}

	return bucketID, nil
}

// BucketDBDelete deletes a bucket from the database.
func BucketDBDelete(ctx context.Context, pool Pool, bucketID int64) error {
	p, ok := pool.(*lxdBackend)
	if !ok {
		return errors.New("Pool is not a lxdBackend")
	}

	err := p.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.DeleteStoragePoolBucket(ctx, p.ID(), bucketID)
	})
	if err != nil && !response.IsNotFoundError(err) {
		return fmt.Errorf("Failed deleting storage bucket from database: %w", err)
	}

	return nil
}

// poolAndVolumeCommonRules returns a map of pool and volume config common rules common to all drivers.
// When vol argument is nil function returns pool specific rules.
func poolAndVolumeCommonRules(vol *drivers.Volume) map[string]func(string) error {
	rules := map[string]func(string) error{
		// Note: size should not be modifiable for non-custom volumes and should be checked
		// in the relevant volume update functions.

		// lxdmeta:generate(entities=storage-btrfs,storage-lvm,storage-zfs; group=pool-conf; key=size)
		//
		// When creating loop-based pools, specify the size in bytes ({ref}`suffixes <instances-limit-units>` are supported).
		// You can increase the size to grow the storage pool.
		//
		// The default (`auto`) creates a storage pool that uses 20% of the free disk space,
		// with a minimum of 5 GiB and a maximum of 30 GiB.
		// ---
		//  type: string
		//  defaultdesc: auto (20% of free disk space, >= 5 GiB and <= 30 GiB)
		//  shortdesc: Size of the storage pool (for loop-based pools)
		//  scope: local

		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs; group=volume-conf; key=size)
		//
		// ---
		//  type: string
		//  condition: appropriate driver
		//  defaultdesc: same as `volume.size`
		//  shortdesc: Size/quota of the storage volume
		//  scope: global

		// lxdmeta:generate(entities=storage-cephobject; group=bucket-conf; key=size)
		//
		// ---
		//  type: string
		//  shortdesc: Quota of the storage bucket
		//  scope: local
		"size": validate.Optional(validate.IsSize),
		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=snapshots.expiry)
		// Specify an expression like `1M 2H 3d 4w 5m 6y`.
		// ---
		//  type: string
		//  condition: custom volume
		//  defaultdesc: same as `volume.snapshots.expiry`
		//  shortdesc: Time until snapshots are deleted
		//  scope: global
		"snapshots.expiry": func(value string) error {
			// Validate expression
			_, err := shared.GetExpiry(time.Time{}, value)
			return err
		},
		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=snapshots.schedule)
		// Specify either a cron expression (`<minute> <hour> <dom> <month> <dow>`), a comma-separated list of schedule aliases (`@hourly`, `@daily`, `@midnight`, `@weekly`, `@monthly`, `@annually`, `@yearly`), or leave empty to disable automatic snapshots (the default).
		// ---
		//  type: string
		//  condition: custom volume
		//  defaultdesc: same as `snapshots.schedule`
		//  shortdesc: Schedule for automatic volume snapshots
		//  scope: global
		"snapshots.schedule": validate.Optional(validate.IsCron([]string{"@hourly", "@daily", "@midnight", "@weekly", "@monthly", "@annually", "@yearly"})),
		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=snapshots.pattern)
		// You can specify a naming template for scheduled snapshots and unnamed snapshots.
		//
		// {{snapshot_pattern_detail}}
		// ---
		//  type: string
		//  condition: custom volume
		//  defaultdesc: same as `volume.snapshots.pattern` or `snap%d`
		//  shortdesc: Template for the snapshot name
		//  scope: global
		"snapshots.pattern": validate.IsAny,
	}

	// security.shifted and security.unmapped are only relevant for custom filesystem volumes.
	if vol == nil || (vol.Type() == drivers.VolumeTypeCustom && vol.ContentType() == drivers.ContentTypeFS) {
		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=security.shifted)
		// Enable this option to allow the volume to be attached to multiple isolated instances.
		// ---
		//  type: bool
		//  condition: custom volume
		//  defaultdesc: same as `volume.security.shifted` or `false`
		//  shortdesc: Enable ID shifting overlay
		//  scope: global
		rules["security.shifted"] = validate.Optional(validate.IsBool)
		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=security.unmapped)
		//
		// ---
		//  type: bool
		//  condition: custom volume
		//  defaultdesc: same as `volume.security.unmapped` or `false`
		//  shortdesc: Disable ID mapping for the volume
		//  scope: global
		rules["security.unmapped"] = validate.Optional(validate.IsBool)
	}

	// security.shared guards virtual-machine and custom block volumes.
	if vol == nil || ((vol.Type() == drivers.VolumeTypeCustom || vol.Type() == drivers.VolumeTypeVM) && vol.ContentType() == drivers.ContentTypeBlock) {
		// lxdmeta:generate(entities=storage-btrfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=security.shared)
		// Enable this option to allow the volume to be shared across multiple instances despite the possibility of data loss.
		//
		// ---
		//  type: bool
		//  condition: virtual-machine or custom block volume
		//  defaultdesc: same as `volume.security.shared` or `false`
		//  shortdesc: Enable volume sharing
		//  scope: global
		rules["security.shared"] = validate.Optional(validate.IsBool)
	}

	// Those keys are only valid for volumes.
	if vol != nil {
		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=volatile.uuid)
		//
		// ---
		//  type: string
		//  defaultdesc: random UUID
		//  shortdesc: Volume UUID
		//  scope: global
		rules["volatile.uuid"] = validate.Optional(validate.IsUUID)

		// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=volatile.devlxd.owner)
		//
		// ---
		//  type: string
		//  defaultdesc: DevLXD owner identity ID
		//  shortdesc: ID of the DevLXD identity that owns the volume
		//  scope: global
		rules["volatile.devlxd.owner"] = validate.Optional(validate.IsUUID)
	}

	return rules
}

// validatePoolCommonRules returns a map of pool config rules common to all drivers.
func validatePoolCommonRules() map[string]func(string) error {
	rules := map[string]func(string) error{
		// lxdmeta:generate(entities=storage-btrfs,storage-lvm,storage-zfs; group=pool-conf; key=source.wipe)
		// Set this option to `true` to wipe the block device specified in `source`
		// prior to creating the storage pool.
		// ---
		//  type: bool
		//  defaultdesc: `false`
		//  shortdesc: Whether to wipe the block device before creating the pool
		//  scope: local
		"source.wipe": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=storage-dir,storage-lvm,storage-btrfs,storage-zfs,storage-ceph,storage-cephfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra,storage-cephobject; group=pool-conf; key=source.recover)
		// Set this option to true to recover an existing source which was previously created by LXD.
		// ---
		//  type: bool
		//  defaultdesc: `false`
		//  shortdesc: Whether to recover an existing `source`
		//  scope: local
		"source.recover":          validate.Optional(validate.IsBool),
		"volatile.initial_source": validate.IsAny,
		// lxdmeta:generate(entities=storage-dir,storage-lvm,storage-btrfs,storage-zfs,storage-ceph,storage-cephfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=pool-conf; key=rsync.bwlimit)
		// When `rsync` must be used to transfer storage entities, this option specifies the upper limit
		// to be placed on the socket I/O.
		// ---
		//  type: string
		//  defaultdesc: `0` (no limit)
		//  shortdesc: Upper limit on the socket I/O for `rsync`
		//  scope: global
		"rsync.bwlimit": validate.Optional(validate.IsSize),
		// lxdmeta:generate(entities=storage-dir,storage-lvm,storage-btrfs,storage-zfs,storage-ceph,storage-cephfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=pool-conf; key=rsync.compression)
		//
		// ---
		//  type: bool
		//  defaultdesc: `true`
		//  shortdesc: Whether to use compression while migrating storage pools
		//  scope: global
		"rsync.compression": validate.Optional(validate.IsBool),

		// lxdmeta:generate(entities=storage-dir,storage-lvm,storage-btrfs,storage-zfs,storage-ceph,storage-cephfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra,storage-cephobject; group=pool-conf; key=user.*)
		//
		// ---
		//  type: string
		//  shortdesc: User-provided free-form key/value pairs
		//  scope: global
	}

	// Add to pool config rules (prefixed with volume.*) which are common for pool and volume.
	for volRule, volValidator := range poolAndVolumeCommonRules(nil) {
		rules["volume."+volRule] = volValidator
	}

	return rules
}

// validateLocalPoolCommonRules returns a map of pool config rules common to local drivers.
func validateLocalPoolCommonRules() map[string]func(string) error {
	rules := map[string]func(string) error{
		// lxdmeta:generate(entities=storage-btrfs; group=pool-conf; key=source)
		//
		// ---
		//  type: string
		//  shortdesc: Path to an existing block device, loop file, or Btrfs subvolume
		//  scope: local

		// lxdmeta:generate(entities=storage-dir; group=pool-conf; key=source)
		//
		// ---
		//  type: string
		//  shortdesc: Path to an existing directory
		//  scope: local

		// lxdmeta:generate(entities=storage-lvm; group=pool-conf; key=source)
		//
		// ---
		//  type: string
		//  shortdesc: Path to an existing block device, loop file, or LVM volume group
		//  scope: local

		// lxdmeta:generate(entities=storage-zfs; group=pool-conf; key=source)
		//
		// ---
		//  type: string
		//  shortdesc: Path to an existing block device, loop file, or ZFS dataset/pool
		//  scope: local
		"source": validate.IsAny,
	}

	return rules
}

// validateVolumeCommonRules returns a map of volume config rules common to all drivers.
func validateVolumeCommonRules(vol drivers.Volume) map[string]func(string) error {
	rules := poolAndVolumeCommonRules(&vol)

	// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=user.*)
	//
	// ---
	//  type: string
	//  shortdesc: User-provided free-form key/value pairs
	//  scope: global

	// lxdmeta:generate(entities=storage-cephobject; group=bucket-conf; key=user.*)
	//
	// ---
	//  type: string
	//  shortdesc: User-provided free-form key/value pairs
	//  scope: global

	// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=volatile.idmap.last)
	//
	// ---
	//   type: string
	//   shortdesc: JSON-serialized UID/GID map that has been applied to the volume
	//   condition: filesystem

	// lxdmeta:generate(entities=storage-btrfs,storage-cephfs,storage-ceph,storage-dir,storage-lvm,storage-zfs,storage-powerflex,storage-powerstore,storage-pure,storage-alletra; group=volume-conf; key=volatile.idmap.next)
	//
	// ---
	//   type: string
	//   shortdesc: JSON-serialized UID/GID map that has been applied to the volume
	//   condition: filesystem
	if vol.ContentType() == drivers.ContentTypeFS {
		rules["volatile.idmap.last"] = validate.IsAny
		rules["volatile.idmap.next"] = validate.IsAny
	}

	// block.mount_options and block.filesystem settings are only relevant for drivers that are block backed
	// and when there is a filesystem to actually mount. This includes filesystem volumes and VM Block volumes,
	// as they have an associated config filesystem volume that shares the config.
	if vol.IsBlockBacked() && (vol.ContentType() == drivers.ContentTypeFS || vol.IsVMBlock()) {
		rules["block.mount_options"] = validate.IsAny

		// Note: block.filesystem should not be modifiable after volume created.
		// This should be checked in the relevant volume update functions.
		rules["block.filesystem"] = validate.IsAny
	}

	// volatile.rootfs.size is only used for image volumes.
	if vol.Type() == drivers.VolumeTypeImage {
		rules["volatile.rootfs.size"] = validate.Optional(validate.IsInt64)
	}

	return rules
}

// ImageUnpack unpacks a filesystem image into the destination path.
// There are several formats that images can come in:
// Container Format A: Separate metadata tarball and root squashfs file.
//   - Unpack metadata tarball into mountPath.
//   - Unpack root squashfs file into mountPath/rootfs.
//
// Container Format B: Combined tarball containing metadata files and root squashfs.
//   - Unpack combined tarball into mountPath.
//
// VM Format A: Separate metadata tarball and root qcow2 file.
//   - Unpack metadata tarball into mountPath.
//   - Check rootBlockPath is a file and convert qcow2 file into raw format in rootBlockPath.
func ImageUnpack(s *state.State, projectName string, imageFile string, vol drivers.Volume, destBlockFile string, allowUnsafeResize bool, progressHandler ioprogress.ProgressHandler) (int64, error) {
	l := logger.Log.AddContext(logger.Ctx{"imageFile": imageFile, "volName": vol.Name()})
	l.Info("Image unpack started")
	defer l.Info("Image unpack stopped")

	// For all formats, first unpack the metadata (or combined) tarball into destPath.
	imageRootfsFile := imageFile + ".rootfs"
	destPath := vol.MountPath()

	// If no destBlockFile supplied then this is a container image unpack.
	if destBlockFile == "" {
		rootfsPath := filepath.Join(destPath, "rootfs")

		// Unpack the main image file.
		err := archive.UnpackImage(s, imageFile, destPath, vol.IsBlockBacked(), progressHandler)
		if err != nil {
			return -1, err
		}

		destRoot, err := os.OpenRoot(destPath)
		if err != nil {
			return -1, fmt.Errorf("Failed opening volume mount path %q: %w", destPath, err)
		}

		defer func() { _ = destRoot.Close() }()

		// Create the rootfs directory if missing and reject an existing "rootfs" entry from the
		// metadata tarball that is not a directory (e.g. a symlink pointing outside the volume).
		rootfsRoot, err := filesystem.OpenOrCreateDirInRoot(destRoot, "rootfs", 0755)
		if err != nil {
			return -1, fmt.Errorf("Failed opening image rootfs directory: %w", err)
		}

		defer func() { _ = rootfsRoot.Close() }()

		// Strip any other disallowed entries from the metadata area before unpacking rootfs.
		err = stripImageMetadata(destPath)
		if err != nil {
			return -1, err
		}

		// Try unpacking a separate rootfs file if present.
		err = archive.UnpackImageRootfs(s, imageRootfsFile, rootfsPath, vol.IsBlockBacked(), progressHandler)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return -1, err
		}

		// Check that the container image unpack has resulted in a populated rootfs dir.
		rootfsDir, err := rootfsRoot.Open(".")
		if err != nil {
			return -1, fmt.Errorf("Image is missing a rootfs: %s", imageFile)
		}

		defer func() { _ = rootfsDir.Close() }()

		entries, err := rootfsDir.ReadDir(1)
		if err != nil || len(entries) == 0 {
			return -1, fmt.Errorf("Image is missing a rootfs: %s", imageFile)
		}

		// Never keep an image provided LXC config file at the root of the volume as liblxc would load it.
		err = filesystem.RemoveLXCConfigFile(destPath)
		if err != nil {
			return -1, err
		}

		// Done with this.
		return 0, nil
	}

	// If a rootBlockPath is supplied then this is a VM image unpack.

	// Validate the target.
	fileInfo, err := os.Stat(destBlockFile)
	if err != nil && !os.IsNotExist(err) {
		return -1, err
	}

	if fileInfo != nil && fileInfo.IsDir() {
		// If the dest block file exists, and it is a directory, fail.
		return -1, fmt.Errorf("Root block path is not a file: %s", destBlockFile)
	}

	// convertBlockImage converts the qcow2 block image file into a raw block device. If needed it will attempt
	// to enlarge the destination volume to accommodate the unpacked qcow2 image file.
	convertBlockImage := func(imgPath string, dstPath string, progressHandler ioprogress.ProgressHandler) (int64, error) {
		tracker := ioprogress.NewProgressTracker(ioprogress.WithProgressHandler(progressHandler))
		imgFormat, imgVirtualSize, err := qemuImageInfo(s.OS, imgPath, tracker)
		if err != nil {
			return -1, err
		}

		// Belt and braces qcow2 check.
		if imgFormat != "qcow2" {
			return -1, fmt.Errorf("Unexpected image format %q", imgFormat)
		}

		// Check whether image is allowed to be unpacked into pool volume. Create a partial image volume
		// struct and then use it to check that target volume size can be set as needed.
		imgVolConfig := map[string]string{
			"volatile.rootfs.size": strconv.FormatInt(imgVirtualSize, 10),
		}

		imgVol := drivers.NewVolume(nil, "", drivers.VolumeTypeImage, drivers.ContentTypeBlock, "", imgVolConfig, nil)

		l.Debug("Checking image unpack size")
		newVolSize, err := vol.ConfigSizeFromSource(imgVol)
		if err != nil {
			return -1, err
		}

		volSizeBytes, err := block.DiskSizeBytes(dstPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return -1, fmt.Errorf("Error getting current size of %q: %w", dstPath, err)
			}
		} else if volSizeBytes < imgVirtualSize {
			// If the target volume's size is smaller than the image unpack size, then we need to
			// increase the target volume's size.
			l.Debug("Increasing volume size", logger.Ctx{"imgPath": imgPath, "dstPath": dstPath, "oldSize": volSizeBytes, "newSize": newVolSize, "allowUnsafeResize": allowUnsafeResize})
			err = vol.SetQuota(newVolSize, allowUnsafeResize, nil)
			if err != nil {
				return -1, fmt.Errorf("Error increasing volume size: %w", err)
			}
		}

		// Convert the qcow2 format to a raw block device.
		l.Debug("Converting qcow2 image to raw disk", logger.Ctx{"imgPath": imgPath, "dstPath": dstPath})

		cmd := []string{
			"nice", "-n19", // Run with low priority to reduce CPU impact on other processes.
			"qemu-img", "convert", "-p", "-f", "qcow2", "-O", "raw", "-t", "writeback",
		}

		// Check for Direct I/O support.
		from, err := os.OpenFile(imgPath, unix.O_DIRECT|unix.O_RDONLY, 0)
		if err == nil {
			cmd = append(cmd, "-T", "none")
			_ = from.Close()
		}

		to, err := os.OpenFile(dstPath, unix.O_DIRECT|unix.O_WRONLY, 0)
		if err == nil {
			cmd = append(cmd, "-t", "none")
			_ = to.Close()
		}

		// Extra options when dealing with block devices.
		if shared.IsBlockdevPath(dstPath) {
			// Parallel unpacking.
			cmd = append(cmd, "-W")

			// Our block devices are clean, so skip zeroes.
			cmd = append(cmd, "-n", "--target-is-zero")
		}

		cmd = append(cmd, imgPath, dstPath)

		_, err = apparmor.QemuImg(s.OS, cmd, imgPath, dstPath, tracker)
		if err != nil {
			return -1, fmt.Errorf("Failed converting image to raw at %q: %w", dstPath, err)
		}

		return imgVirtualSize, nil
	}

	var imgSize int64

	if shared.PathExists(imageRootfsFile) {
		// Unpack the main image file.
		err := archive.UnpackImage(s, imageFile, destPath, vol.IsBlockBacked(), progressHandler)
		if err != nil {
			return -1, err
		}

		err = stripImageMetadata(destPath)
		if err != nil {
			return -1, err
		}

		// Convert the qcow2 format to a raw block device.
		imgSize, err = convertBlockImage(imageRootfsFile, destBlockFile, progressHandler)
		if err != nil {
			return -1, err
		}
	} else {
		// Dealing with unified tarballs require an initial unpack to a temporary directory.
		tempDir, err := os.MkdirTemp(s.ImagesStoragePath(projectName), "lxd_image_unpack_")
		if err != nil {
			return -1, err
		}

		defer func() { _ = os.RemoveAll(tempDir) }()

		// Unpack the whole image.
		err = archive.UnpackImage(s, imageFile, tempDir, vol.IsBlockBacked(), progressHandler)
		if err != nil {
			return -1, err
		}

		err = stripImageMetadata(tempDir)
		if err != nil {
			return -1, err
		}

		imgPath := filepath.Join(tempDir, "rootfs.img")

		// Convert the qcow2 format to a raw block device.
		imgSize, err = convertBlockImage(imgPath, destBlockFile, progressHandler)
		if err != nil {
			return -1, err
		}

		// Delete the qcow2.
		err = os.Remove(imgPath)
		if err != nil {
			return -1, fmt.Errorf("Failed removing %q: %w", imgPath, err)
		}

		// Transfer the content excluding the destBlockFile name so that we don't delete the block file
		// created above if the storage driver stores image files in the same directory as destPath.
		_, err = rsync.LocalCopy(tempDir, destPath, "", true, "--exclude", filepath.Base(destBlockFile))
		if err != nil {
			return -1, err
		}
	}

	return imgSize, nil
}

// qemuImageInfo retrieves the format and virtual size of an image (size after unpacking the image)
// on the given path.
func qemuImageInfo(sysOS *sys.OS, imagePath string, tracker *ioprogress.ProgressTracker) (format string, bytes int64, err error) {
	cmd := []string{
		// Use prlimit because qemu-img can consume considerable RAM & CPU time if fed
		// a maliciously crafted disk image. Since cloud tenants are not to be trusted,
		// ensure QEMU is limited to 1 GiB address space and 2 seconds of CPU time.
		// This should be more than enough for real world images.
		"prlimit", "--cpu=2", "--as=1073741824",
		"qemu-img", "info", imagePath, "--output", "json",
	}

	out, err := apparmor.QemuImg(sysOS, cmd, imagePath, "", tracker)
	if err != nil {
		return "", -1, fmt.Errorf("qemu-img info: %v", err)
	}

	return parseQemuImageInfo(out)
}

// parseQemuImageInfo parses the JSON output of qemu-img info and returns the format and virtual size.
// Images referring to other files are rejected, as qemu-img would open them as root on the host.
func parseQemuImageInfo(out string) (format string, bytes int64, err error) {
	imgInfo := struct {
		Format         string `json:"format"`
		VirtualSize    int64  `json:"virtual-size"` // Image size after unpacking.
		BackingFile    string `json:"backing-filename"`
		FormatSpecific struct {
			Data struct {
				DataFile string `json:"data-file"`
			} `json:"data"`
		} `json:"format-specific"`
	}{}

	err = json.Unmarshal([]byte(out), &imgInfo)
	if err != nil {
		return "", -1, fmt.Errorf("Failed unmarshalling image info: %v", err)
	}

	if imgInfo.BackingFile != "" {
		return "", -1, errors.New("Image with a backing file is not allowed")
	}

	if imgInfo.FormatSpecific.Data.DataFile != "" {
		return "", -1, errors.New("Image with an external data file is not allowed")
	}

	return imgInfo.Format, imgInfo.VirtualSize, nil
}

// InstanceContentType returns the instance's content type.
func InstanceContentType(inst instance.Instance) drivers.ContentType {
	contentType := drivers.ContentTypeFS
	if inst.Type() == instancetype.VM {
		contentType = drivers.ContentTypeBlock
	}

	return contentType
}

// volumeIsUsedByDevice; true when vol is referred to by dev, assumes the volume
// belongs to the correct project to be referenced by the instance.
// instanceType=instanceType.Any indicates the device is used by a profile.
// The instanceName argument is only used if instanceType != instanceType.Any.
func volumeIsUsedByDevice(vol api.StorageVolume, instanceType instancetype.Type, instanceName string, dev map[string]string) (bool, error) {
	if dev["type"] != cluster.TypeDisk.String() {
		return false, nil
	}

	if dev["pool"] != vol.Pool {
		return false, nil
	}

	if instanceType != instancetype.Any && filters.IsRootDisk(dev) {
		rootVolumeType, err := InstanceTypeToVolumeType(instanceType)
		if err != nil {
			return false, err
		}

		rootVolumeDBType, err := VolumeTypeToDBType(rootVolumeType)
		if err != nil {
			return false, err
		}

		if instanceName == vol.Name && rootVolumeDBType.String() == vol.Type {
			return true, nil
		}
	}

	var volName string
	var snapName string

	if shared.IsSnapshot(vol.Name) {
		parts := strings.SplitN(vol.Name, shared.SnapshotDelimiter, 2)
		volName, snapName = parts[0], parts[1]
	} else if dev["source.snapshot"] != "" {
		// vol is not a snapshot but dev refers to one
		return false, nil
	} else {
		volName = vol.Name
	}

	volumeTypeName := cluster.StoragePoolVolumeTypeNameCustom
	if dev["source.type"] != "" {
		volumeTypeName = dev["source.type"]
	}

	if volumeTypeName == vol.Type && dev["source"] == volName && dev["source.snapshot"] == snapName {
		return true, nil
	}

	return false, nil
}

// VolumeUsedByProfileDevices finds profiles using a volume and passes them to profileFunc for evaluation.
// The profileFunc is provided with a profile config, project config and a list of device names that are using
// the volume.
func VolumeUsedByProfileDevices(s *state.State, poolName string, projectName string, vol *api.StorageVolume, profileFunc func(profileID int64, profile api.Profile, project api.Project, usedByDevices []string) error) error {
	// Convert the volume type name to our internal integer representation.
	volumeType, err := cluster.StoragePoolVolumeTypeFromName(vol.Type)
	if err != nil {
		return err
	}

	var profiles []api.Profile
	var profileIDs []int64
	var profileProjects []*api.Project
	// Retrieve required info from the database in single transaction for performance.
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projects, err := cluster.GetProjects(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading projects: %w", err)
		}

		// Index of all projects by name.
		projectMap := make(map[string]*api.Project, len(projects))
		for _, project := range projects {
			projectMap[project.Name], err = project.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed loading config for project %q: %w", project.Name, err)
			}
		}

		dbProfiles, err := cluster.GetProfiles(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading profiles: %w", err)
		}

		// Get all the profile configs.
		profileConfigs, err := cluster.GetConfig(ctx, tx.Tx(), "profile")
		if err != nil {
			return fmt.Errorf("Failed loading profile configs: %w", err)
		}

		// Get all the profile devices.
		profileDevices, err := cluster.GetDevices(ctx, tx.Tx(), "profile")
		if err != nil {
			return fmt.Errorf("Failed loading profile devices: %w", err)
		}

		for _, profile := range dbProfiles {
			apiProfile, err := profile.ToAPI(ctx, tx.Tx(), profileConfigs, profileDevices)
			if err != nil {
				return fmt.Errorf("Failed getting API Profile %q: %w", profile.Name, err)
			}

			profileIDs = append(profileIDs, int64(profile.ID))
			profiles = append(profiles, *apiProfile)
		}

		profileProjects = make([]*api.Project, len(dbProfiles))
		for i, p := range dbProfiles {
			profileProjects[i] = projectMap[p.Project]
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Iterate all profiles, consider only those which belong to a project that has the same effective
	// storage project as volume.
	for i, profile := range profiles {
		profileStorageProject := project.StorageVolumeProjectFromRecord(profileProjects[i], volumeType)

		// Check profile's storage project is the same as the volume's project.
		// If not then the volume names mentioned in the profile's config cannot be referring to volumes
		// in the volume's project we are trying to match, and this profile cannot possibly be using it.
		if projectName != profileStorageProject {
			continue
		}

		var usedByDevices []string

		// Iterate through each of the profiles's devices, looking for disks in the same pool as volume.
		// Then try and match the volume name against the profile device's "source" property.
		for name, dev := range profile.Devices {
			usesVol, err := volumeIsUsedByDevice(*vol, instancetype.Any, "", dev)
			if err != nil {
				return err
			}

			if usesVol {
				usedByDevices = append(usedByDevices, name)
			}
		}

		if len(usedByDevices) > 0 {
			err = profileFunc(profileIDs[i], profile, *profileProjects[i], usedByDevices)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// VolumesUsedBy scans the instance list once for the whole set of custom volumes and reports the instances
// attaching each one through their expanded devices, keyed as pool/name. Volumes nothing attaches have no
// entry. A volume reachable through a profile is reported under every instance using that profile, which is
// what decides whether a volume is exclusive to one instance.
func VolumesUsedBy(ctx context.Context, tx *db.ClusterTx, projectName string, vols []*db.StorageVolume) (map[string][]db.InstanceArgs, error) {
	usedBy := make(map[string][]db.InstanceArgs)

	// With no volumes to match there is nothing to find, so skip the scans entirely.
	if len(vols) == 0 {
		return usedBy, nil
	}

	err := tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
		instStorageProject := project.StorageVolumeProjectFromRecord(&p, cluster.StoragePoolVolumeTypeCustom)
		if projectName != instStorageProject {
			return nil
		}

		devices := instancetype.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)
		for _, vol := range vols {
			// A member-pinned volume cannot be in use by an instance on another member.
			if vol.Location != "" && inst.Node != vol.Location {
				continue
			}

			for _, dev := range devices {
				usesVol, err := volumeIsUsedByDevice(vol.StorageVolume, inst.Type, inst.Name, dev)
				if err != nil {
					return fmt.Errorf("Failed checking use of volume %q in pool %q: %w", vol.Name, vol.Pool, err)
				}

				// A device attaching a snapshot is not reported against the parent volume, but it
				// does hold the parent in place. Ownership has to count it, otherwise a volume whose
				// snapshots other instances attach looks exclusive to this one and travels with it.
				if !usesVol && dev["source.snapshot"] != "" && dev["type"] == cluster.TypeDisk.String() && dev["pool"] == vol.Pool {
					usesVol = dev["source"] == vol.Name
				}

				if usesVol {
					volKey := vol.Pool + "/" + vol.Name
					usedBy[volKey] = append(usedBy[volKey], inst)
					break
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return usedBy, nil
}

// CustomVolumeSnapshotsCompare compares the snapshots the source offers for a custom volume with the ones the
// target already holds. It returns the subset the source still needs to send, their names, and the names of the
// target snapshots the source no longer has. Nothing is deleted.
func CustomVolumeSnapshotsCompare(pool Pool, projectName string, volName string, sourceSnapshots []*migration.Snapshot) (syncSnapshots []*migration.Snapshot, syncSnapshotNames []string, deleteTargetSnapshotNames []string, err error) {
	sourceComparable := make([]ComparableSnapshot, 0, len(sourceSnapshots))
	for _, sourceSnap := range sourceSnapshots {
		sourceComparable = append(sourceComparable, ComparableSnapshot{
			Name:         sourceSnap.GetName(),
			CreationDate: time.Unix(sourceSnap.GetCreationDate(), 0),
		})
	}

	targetSnapshots, err := VolumeDBSnapshotsGet(pool, projectName, volName, drivers.VolumeTypeCustom)
	if err != nil {
		return nil, nil, nil, err
	}

	targetComparable := make([]ComparableSnapshot, 0, len(targetSnapshots))
	for _, targetSnap := range targetSnapshots {
		_, targetSnapName, _ := api.GetParentAndSnapshotName(targetSnap.Name)

		// The offer carries creation dates at second granularity, so compare at that granularity.
		targetComparable = append(targetComparable, ComparableSnapshot{
			Name:         targetSnapName,
			CreationDate: time.Unix(targetSnap.CreationDate.Unix(), 0),
		})
	}

	syncSourceIndexes, deleteTargetIndexes := CompareSnapshots(sourceComparable, targetComparable)

	deleteTargetSnapshotNames = make([]string, 0, len(deleteTargetIndexes))
	for _, deleteTargetIndex := range deleteTargetIndexes {
		deleteTargetSnapshotNames = append(deleteTargetSnapshotNames, targetSnapshots[deleteTargetIndex].Name)
	}

	syncSnapshots = make([]*migration.Snapshot, 0, len(syncSourceIndexes))
	syncSnapshotNames = make([]string, 0, len(syncSourceIndexes))
	for _, syncSourceIndex := range syncSourceIndexes {
		syncSnapshots = append(syncSnapshots, sourceSnapshots[syncSourceIndex])
		syncSnapshotNames = append(syncSnapshotNames, sourceSnapshots[syncSourceIndex].GetName())
	}

	return syncSnapshots, syncSnapshotNames, deleteTargetSnapshotNames, nil
}

// VolumeUsedByInstanceDevices finds instances using a volume (either directly or via their expanded profiles if
// expandDevices is true) and passes them to instanceFunc for evaluation. If instanceFunc returns an error then it
// is returned immediately. The instanceFunc is executed during a DB transaction, so DB queries are not permitted.
// The instanceFunc is provided with a instance config, project config, instance's profiles and a list of device
// names that are using the volume.
func VolumeUsedByInstanceDevices(s *state.State, poolName string, projectName string, vol *api.StorageVolume, expandDevices bool, instanceFunc func(inst db.InstanceArgs, project api.Project, usedByDevices []string) error) error {
	// Convert the volume type name to our internal integer representation.
	volumeType, err := cluster.StoragePoolVolumeTypeFromName(vol.Type)
	if err != nil {
		return err
	}

	return s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			// If the volume has a specific cluster member which is different than the instance then skip as
			// instance cannot be using this volume.
			if vol.Location != "" && inst.Node != vol.Location {
				return nil
			}

			instStorageProject := project.StorageVolumeProjectFromRecord(&p, volumeType)

			// Check instance's storage project is the same as the volume's project.
			// If not then the volume names mentioned in the instance's config cannot be referring to volumes
			// in the volume's project we are trying to match, and this instance cannot possibly be using it.
			if projectName != instStorageProject {
				return nil
			}

			// Use local devices for usage check by if expandDevices is false (but don't modify instance).
			devices := inst.Devices

			// Expand devices for usage check if expandDevices is true.
			if expandDevices {
				devices = instancetype.ExpandInstanceDevices(devices.Clone(), inst.Profiles)
			}

			var usedByDevices []string

			// Iterate through each of the instance's devices, looking for disks in the same pool as volume.
			// Then try and match the volume name against the instance device's "source" property.
			for devName, dev := range devices {
				usesVol, err := volumeIsUsedByDevice(*vol, inst.Type, inst.Name, dev)
				if err != nil {
					return err
				}

				if usesVol {
					usedByDevices = append(usedByDevices, devName)
				}
			}

			if len(usedByDevices) > 0 {
				err = instanceFunc(inst, p, usedByDevices)
				if err != nil {
					return err
				}
			}

			return nil
		})
	})
}

// VolumeUsedByExclusiveRemoteInstancesWithProfiles checks if custom volume is exclusively attached to a remote
// instance. Returns the remote instance that has the volume exclusively attached. Returns nil if volume available.
func VolumeUsedByExclusiveRemoteInstancesWithProfiles(s *state.State, poolName string, projectName string, vol *api.StorageVolume) (*db.InstanceArgs, error) {
	pool, err := LoadByName(s, poolName)
	if err != nil {
		return nil, fmt.Errorf("Failed loading storage pool %q: %w", poolName, err)
	}

	info := pool.Driver().Info()

	// Always return nil if the storage driver supports mounting volumes on multiple nodes at once.
	if info.VolumeMultiNode {
		return nil, nil
	}

	// Find if volume is attached to a remote instance.
	var remoteInstance *db.InstanceArgs
	err = VolumeUsedByInstanceDevices(s, poolName, projectName, vol, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		if dbInst.Node != s.ServerName {
			remoteInstance = &dbInst
			return db.ErrListStop // Stop the search, this volume is attached to a remote instance.
		}

		return nil
	})
	if err != nil && err != db.ErrListStop {
		return nil, err
	}

	return remoteInstance, nil
}

// VolumeUsedByDaemon indicates whether the volume is used by daemon storage.
func VolumeUsedByDaemon(s *state.State, poolName string, volumeName string) (bool, error) {
	var nodeConfig *node.Config
	var err error
	err = s.DB.Node.Transaction(context.TODO(), func(ctx context.Context, tx *db.NodeTx) error {
		nodeConfig, err = node.ConfigLoad(ctx, tx)
		return err
	})
	if err != nil {
		return false, err
	}

	// Check if volume is referenced in project level storage settings.
	fullName := poolName + "/" + volumeName
	for configKey, value := range nodeConfig.Dump() {
		// Skip any keys that are not storage volumes related.
		_, storageType := config.ParseDaemonStorageConfigKey(configKey)
		if storageType == "" {
			continue
		}

		if value == fullName {
			return true, nil
		}
	}

	return false, nil
}

// volumeUsersDevice is a disk device of an instance or a profile, owner is the index of that instance or profile.
type volumeUsersDevice struct {
	owner  int
	name   string
	config map[string]string
}

// volumeUsersInstance is an instance loaded by VolumeUsers.
type volumeUsersInstance struct {
	inst    db.InstanceArgs
	project api.Project
}

// volumeUsersProfile is a profile loaded by VolumeUsers.
type volumeUsersProfile struct {
	id      int64
	profile api.Profile
	project api.Project
}

// VolumeUsers finds the users of storage volumes. It loads the instances, profiles and daemon storage settings
// once, on first use, so that a volume list does not reload them for every volume.
type VolumeUsers struct {
	state *state.State

	loaded          bool
	daemonVolumes   map[string]struct{}
	instances       []volumeUsersInstance
	instanceDevices map[string][]volumeUsersDevice
	profiles        []volumeUsersProfile
	profileDevices  map[string][]volumeUsersDevice
}

// NewVolumeUsers returns a VolumeUsers which has yet to load the volume users.
func NewVolumeUsers(s *state.State) *VolumeUsers {
	return &VolumeUsers{state: s}
}

// volumeUsersKey returns the key under which a disk device referring to the named volume of the pool is indexed.
func volumeUsersKey(poolName string, volumeName string) string {
	return poolName + "/" + volumeName
}

// load fills in the daemon storage volumes and the disk devices of all instances and profiles.
func (u *VolumeUsers) load(ctx context.Context) error {
	if u.loaded {
		return nil
	}

	var nodeConfig *node.Config
	err := u.state.DB.Node.Transaction(ctx, func(ctx context.Context, tx *db.NodeTx) error {
		var err error
		nodeConfig, err = node.ConfigLoad(ctx, tx)
		return err
	})
	if err != nil {
		return err
	}

	u.daemonVolumes = make(map[string]struct{})
	for configKey, value := range nodeConfig.Dump() {
		_, storageType := config.ParseDaemonStorageConfigKey(configKey)
		if storageType == "" {
			continue
		}

		u.daemonVolumes[value] = struct{}{}
	}

	// indexDevices indexes the disk devices by the volumes they can refer to. Any disk can refer to its source
	// volume, and an instance root disk also refers to the volume of its instance.
	indexDevices := func(index map[string][]volumeUsersDevice, owner int, instanceName string, devices map[string]map[string]string) {
		for devName, dev := range devices {
			if dev["type"] != cluster.TypeDisk.String() || dev["pool"] == "" {
				continue
			}

			device := volumeUsersDevice{owner: owner, name: devName, config: dev}

			if dev["source"] != "" {
				key := volumeUsersKey(dev["pool"], dev["source"])
				index[key] = append(index[key], device)
			}

			if instanceName != "" && instanceName != dev["source"] && filters.IsRootDisk(dev) {
				key := volumeUsersKey(dev["pool"], instanceName)
				index[key] = append(index[key], device)
			}
		}
	}

	u.instanceDevices = make(map[string][]volumeUsersDevice)
	u.profileDevices = make(map[string][]volumeUsersDevice)

	err = u.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		err := tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			indexDevices(u.instanceDevices, len(u.instances), inst.Name, inst.Devices.CloneNative())
			u.instances = append(u.instances, volumeUsersInstance{inst: inst, project: p})
			return nil
		})
		if err != nil {
			return err
		}

		projects, err := cluster.GetProjects(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading projects: %w", err)
		}

		projectMap := make(map[string]*api.Project, len(projects))
		for _, p := range projects {
			projectMap[p.Name], err = p.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed loading config for project %q: %w", p.Name, err)
			}
		}

		dbProfiles, err := cluster.GetProfiles(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading profiles: %w", err)
		}

		profileConfigs, err := cluster.GetConfig(ctx, tx.Tx(), "profile")
		if err != nil {
			return fmt.Errorf("Failed loading profile configs: %w", err)
		}

		profileDevices, err := cluster.GetDevices(ctx, tx.Tx(), "profile")
		if err != nil {
			return fmt.Errorf("Failed loading profile devices: %w", err)
		}

		for _, dbProfile := range dbProfiles {
			apiProfile, err := dbProfile.ToAPI(ctx, tx.Tx(), profileConfigs, profileDevices)
			if err != nil {
				return fmt.Errorf("Failed getting API Profile %q: %w", dbProfile.Name, err)
			}

			p := projectMap[dbProfile.Project]
			if p == nil {
				return fmt.Errorf("Failed finding project %q of profile %q", dbProfile.Project, dbProfile.Name)
			}

			indexDevices(u.profileDevices, len(u.profiles), "", apiProfile.Devices)
			u.profiles = append(u.profiles, volumeUsersProfile{id: int64(dbProfile.ID), profile: *apiProfile, project: *p})
		}

		return nil
	})
	if err != nil {
		return err
	}

	u.loaded = true

	return nil
}

// candidates returns the indexed devices that can refer to the volume, grouped by owner in ascending order.
func (u *VolumeUsers) candidates(index map[string][]volumeUsersDevice, vol *api.StorageVolume) ([]int, map[int][]volumeUsersDevice) {
	parentName, _, _ := api.GetParentAndSnapshotName(vol.Name)

	devices := slices.Clone(index[volumeUsersKey(vol.Pool, vol.Name)])
	if parentName != vol.Name {
		devices = append(devices, index[volumeUsersKey(vol.Pool, parentName)]...)
	}

	byOwner := make(map[int][]volumeUsersDevice)
	for _, dev := range devices {
		byOwner[dev.owner] = append(byOwner[dev.owner], dev)
	}

	return slices.Sorted(maps.Keys(byOwner)), byOwner
}

// UsedByDaemon indicates whether the volume is used by daemon storage.
func (u *VolumeUsers) UsedByDaemon(ctx context.Context, poolName string, volumeName string) (bool, error) {
	err := u.load(ctx)
	if err != nil {
		return false, err
	}

	_, ok := u.daemonVolumes[poolName+"/"+volumeName]

	return ok, nil
}

// InstancesUsing finds instances whose local devices use the volume and passes them to instanceFunc, like
// VolumeUsedByInstanceDevices with expandDevices set to false.
func (u *VolumeUsers) InstancesUsing(ctx context.Context, projectName string, vol *api.StorageVolume, instanceFunc func(inst db.InstanceArgs, project api.Project, usedByDevices []string) error) error {
	err := u.load(ctx)
	if err != nil {
		return err
	}

	volumeType, err := cluster.StoragePoolVolumeTypeFromName(vol.Type)
	if err != nil {
		return err
	}

	owners, byOwner := u.candidates(u.instanceDevices, vol)
	for _, owner := range owners {
		inst := u.instances[owner].inst
		p := u.instances[owner].project

		if vol.Location != "" && inst.Node != vol.Location {
			continue
		}

		if projectName != project.StorageVolumeProjectFromRecord(&p, volumeType) {
			continue
		}

		var usedByDevices []string
		for _, dev := range byOwner[owner] {
			usesVol, err := volumeIsUsedByDevice(*vol, inst.Type, inst.Name, dev.config)
			if err != nil {
				return err
			}

			if usesVol && !slices.Contains(usedByDevices, dev.name) {
				usedByDevices = append(usedByDevices, dev.name)
			}
		}

		if len(usedByDevices) > 0 {
			err = instanceFunc(inst, p, usedByDevices)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// ProfilesUsing finds profiles using the volume and passes them to profileFunc, like VolumeUsedByProfileDevices.
func (u *VolumeUsers) ProfilesUsing(ctx context.Context, projectName string, vol *api.StorageVolume, profileFunc func(profileID int64, profile api.Profile, project api.Project, usedByDevices []string) error) error {
	err := u.load(ctx)
	if err != nil {
		return err
	}

	volumeType, err := cluster.StoragePoolVolumeTypeFromName(vol.Type)
	if err != nil {
		return err
	}

	owners, byOwner := u.candidates(u.profileDevices, vol)
	for _, owner := range owners {
		profile := u.profiles[owner]

		if projectName != project.StorageVolumeProjectFromRecord(&profile.project, volumeType) {
			continue
		}

		var usedByDevices []string
		for _, dev := range byOwner[owner] {
			usesVol, err := volumeIsUsedByDevice(*vol, instancetype.Any, "", dev.config)
			if err != nil {
				return err
			}

			if usesVol && !slices.Contains(usedByDevices, dev.name) {
				usedByDevices = append(usedByDevices, dev.name)
			}
		}

		if len(usedByDevices) > 0 {
			err = profileFunc(profile.id, profile.profile, profile.project, usedByDevices)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// FallbackMigrationType returns the fallback migration transport to use based on volume content type.
func FallbackMigrationType(contentType drivers.ContentType) migration.MigrationFSType {
	if drivers.IsContentBlock(contentType) {
		return migration.MigrationFSType_BLOCK_AND_RSYNC
	}

	return migration.MigrationFSType_RSYNC
}

// RenderSnapshotUsage can be used as an optional argument to Instance.Render() to return snapshot usage.
// As this is a relatively expensive operation it is provided as an optional feature rather than on by default.
func RenderSnapshotUsage(s *state.State, snapInst instance.Instance) func(response any) error {
	return func(response any) error {
		apiRes, ok := response.(*api.InstanceSnapshot)
		if !ok {
			return nil
		}

		pool, err := LoadByInstance(s, snapInst)
		if err == nil {
			// It is important that the snapshot not be mounted here as mounting a snapshot can trigger a very
			// expensive filesystem UUID regeneration, so we rely on the driver implementation to get the info
			// we are requesting as cheaply as possible.
			volumeState, err := pool.GetInstanceUsage(snapInst)
			if err == nil {
				apiRes.Size = volumeState.Used
			}
		}

		return nil
	}
}

// InstanceMount mounts an instance's storage volume (if not already mounted).
// Please call InstanceUnmount when finished.
func InstanceMount(pool Pool, inst instance.Instance, progressReporter ioprogress.ProgressReporter) (*MountInfo, error) {
	var err error
	var mountInfo *MountInfo

	if inst.IsSnapshot() {
		mountInfo, err = pool.MountInstanceSnapshot(inst, progressReporter)
		if err != nil {
			return nil, err
		}
	} else {
		mountInfo, err = pool.MountInstance(inst, progressReporter)
		if err != nil {
			return nil, err
		}
	}

	return mountInfo, nil
}

// InstanceUnmount unmounts an instance's storage volume (if not in use).
func InstanceUnmount(pool Pool, inst instance.Instance, progressReporter ioprogress.ProgressReporter) error {
	var err error

	if inst.IsSnapshot() {
		err = pool.UnmountInstanceSnapshot(inst, progressReporter)
	} else {
		err = pool.UnmountInstance(inst, progressReporter)
	}

	return err
}

// InstanceDiskBlockSize returns the block device size for the instance's disk.
// This will mount the instance if not already mounted and will unmount at the end if needed.
func InstanceDiskBlockSize(pool Pool, inst instance.Instance, progressReporter ioprogress.ProgressReporter) (int64, error) {
	mountInfo, err := InstanceMount(pool, inst, progressReporter)
	if err != nil {
		return -1, err
	}

	defer func() { _ = InstanceUnmount(pool, inst, progressReporter) }()

	devSource, isPath := mountInfo.DevSource.(deviceConfig.DevSourcePath)

	if !isPath {
		return -1, fmt.Errorf("Unhandled DevSource type %T", mountInfo.DevSource)
	}

	if devSource.Path == "" {
		return -1, errors.New("No disk path available from mount")
	}

	blockDiskSize, err := block.DiskSizeBytes(devSource.Path)
	if err != nil {
		return -1, fmt.Errorf("Error getting block disk size %q: %w", devSource.Path, err)
	}

	return blockDiskSize, nil
}

// InstanceByVolumeName returns the virtual machine whose root volume the volume is, or the
// instance that the custom volume is attached to, and the name of its disk device.
// The instance does not need to be running.
func InstanceByVolumeName(s *state.State, poolName string, projectName string, volumeName string, volumeType cluster.StoragePoolVolumeType) (instance.Instance, string, error) {
	if volumeType == cluster.StoragePoolVolumeTypeVM {
		inst, err := instance.LoadByProjectAndName(s, projectName, volumeName)
		if err != nil {
			return nil, "", err
		}

		rootDiskName, _, err := api.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
		if err != nil {
			return nil, "", err
		}

		return inst, rootDiskName, nil
	}

	if volumeType != cluster.StoragePoolVolumeTypeCustom {
		return nil, "", api.StatusErrorf(http.StatusBadRequest, "Volumes of type %q cannot be attached to an instance", volumeType)
	}

	pool, err := LoadByName(s, poolName)
	if err != nil {
		return nil, "", err
	}

	dbVol, err := VolumeDBGet(pool, projectName, volumeName, drivers.VolumeTypeCustom)
	if err != nil {
		return nil, "", err
	}

	var instArgs *db.InstanceArgs
	var instProject api.Project
	var deviceName string

	err = VolumeUsedByInstanceDevices(s, pool.Name(), projectName, &dbVol.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		if dbInst.Type != instancetype.VM {
			return api.StatusErrorf(http.StatusBadRequest, "Volume is attached to container %q", dbInst.Name)
		}

		if instArgs != nil {
			return api.StatusErrorf(http.StatusBadRequest, "Volume is attached to multiple instances (%q and %q)", instArgs.Name, dbInst.Name)
		}

		// A bitmap or an NBD export is added to one QEMU block node.
		// A volume attached through several disk devices of the same instance therefore has no single node to address.
		if len(usedByDevices) > 1 {
			return api.StatusErrorf(http.StatusBadRequest, "Volume is attached to instance %q through multiple disk devices (%s)", dbInst.Name, strings.Join(usedByDevices, ", "))
		}

		instArgs = &dbInst
		instProject = project
		deviceName = usedByDevices[0]

		return nil
	})
	if err != nil {
		return nil, "", err
	}

	if instArgs == nil {
		return nil, "", ErrVolumeNotAttached
	}

	inst, err := instance.Load(s, *instArgs, instProject)
	if err != nil {
		return nil, "", err
	}

	return inst, deviceName, nil
}

// qcow2ImageOpts returns the image options that open the metadata image at path with the null-co
// driver as its data file, for the qemu-img commands that read or change only its metadata.
// The data file recorded in the image is a temporary file that no longer exists.
func qcow2ImageOpts(path string) string {
	return "driver=qcow2,file.filename=" + qcow2EscapeOpt(path) + ",data-file.driver=null-co"
}

// qcow2EscapeOpt escapes a value for use in a qemu-img option string, where a comma separates options.
func qcow2EscapeOpt(value string) string {
	return strings.ReplaceAll(value, ",", ",,")
}

// qcow2FilePath returns the path that a qemu-img process opens the file at the given index of the
// files it inherits under. The images are opened through an [os.Root] and passed to qemu-img.
// This keeps qemu-img from resolving a name on the config volume, where a symlink could point outside the root.
func qcow2FilePath(index int) string {
	return "/proc/self/fd/" + strconv.Itoa(3+index)
}

// qcow2CreateFile creates an empty file of the given name in root for qemu-img to write an image into.
// An existing entry is removed and the file is created exclusively.
// This replaces a symlink rather than following it.
func qcow2CreateFile(root *os.Root, name string) (*os.File, error) {
	err := root.Remove(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	return filesystem.OpenRegularFileInRoot(root, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
}

// Qcow2Create creates an empty qcow2 image of the given virtual size with the given name in root,
// replacing any existing file.
func Qcow2Create(root *os.Root, name string, size int64) error {
	image, err := qcow2CreateFile(root, name)
	if err != nil {
		return err
	}

	defer func() { _ = image.Close() }()

	_, err = shared.RunCommandInheritFds(context.TODO(), []*os.File{image}, "qemu-img", "create", "-f", "qcow2", qcow2FilePath(0), strconv.FormatInt(size, 10))
	if err != nil {
		// A failed creation can leave a partially written file behind.
		_ = root.Remove(name)
		return fmt.Errorf("Failed creating image %q: %w", image.Name(), err)
	}

	return nil
}

// Qcow2CreateMetadataImage creates a metadata image of the given virtual size with the given name
// in root, replacing any existing file. The image stores bitmaps only.
// It is created with an external data file, which lets it be opened with a null block device in
// place of the volume whose bitmaps it stores.
// Without data_file_raw, no table is preallocated for the data.
// The data file is a temporary file, because qemu-img opens and truncates the data file it is
// given and must not open the volume itself.
// The clusters are 64 KiB, as every bitmap data cluster is written whole and a small cluster keeps
// a bitmap with few set bits small.
func Qcow2CreateMetadataImage(root *os.Root, name string, size int64) error {
	image, err := qcow2CreateFile(root, name)
	if err != nil {
		return err
	}

	defer func() { _ = image.Close() }()

	dataName := name + ".data"
	dataFile, err := qcow2CreateFile(root, dataName)
	if err != nil {
		_ = root.Remove(name)
		return err
	}

	defer func() {
		_ = dataFile.Close()
		_ = root.Remove(dataName)
	}()

	files := []*os.File{image, dataFile}
	_, err = shared.RunCommandInheritFds(context.TODO(), files, "qemu-img", "create", "-f", "raw", qcow2FilePath(1), strconv.FormatInt(size, 10))
	if err != nil {
		_ = root.Remove(name)
		return fmt.Errorf("Failed creating temporary data file %q: %w", dataFile.Name(), err)
	}

	// A new bitmap takes no space beyond its bitmap table, which references the clusters that hold its bits.
	// The first set bit in a part of the bitmap that has no cluster yet makes QEMU allocate one cluster for it.
	// Each further set bit outside the allocated clusters allocates one more.
	// A smaller cluster size makes the bitmap grow in smaller steps.
	// The larger bitmap table that it needs costs little compared to the clusters themselves.
	// 64 KiB is also the qemu-img default.
	options := "data_file=" + qcow2FilePath(1) + ",cluster_size=64K"
	_, err = shared.RunCommandInheritFds(context.TODO(), files, "qemu-img", "create", "-f", "qcow2", "-o", options, qcow2FilePath(0), strconv.FormatInt(size, 10))
	if err == nil {
		// The image records the path of its data file.
		// Replace the descriptor path, which names an unrelated file in any other process that
		// opens the image, with the name of the temporary file, which is removed on return.
		_, err = shared.RunCommandInheritFds(context.TODO(), files, "qemu-img", "amend", "-f", "qcow2", "-o", "data_file="+qcow2EscapeOpt(dataName), qcow2FilePath(0))
	}

	if err != nil {
		// A failed creation can leave a partially written file behind.
		_ = root.Remove(name)
		return fmt.Errorf("Failed creating metadata image %q: %w", image.Name(), err)
	}

	return nil
}

// Qcow2Bitmap describes a bitmap stored in a qcow2 image.
type Qcow2Bitmap struct {
	// Name of the bitmap.
	Name string

	// Size in bytes of the block represented by one bit of the bitmap.
	Granularity int64

	// Whether the bitmap recorded every write since it was created.
	// A bitmap with the "in-use" flag was loaded by a QEMU process that did not write it back.
	// This means it missed writes.
	Valid bool
}

// qcow2Info is the part of the output of qemu-img info that describes a qcow2 image.
type qcow2Info struct {
	VirtualSize    int64 `json:"virtual-size"`
	FormatSpecific struct {
		Data struct {
			Bitmaps []struct {
				Name        string   `json:"name"`
				Granularity int64    `json:"granularity"`
				Flags       []string `json:"flags"`
			} `json:"bitmaps"`
		} `json:"data"`
	} `json:"format-specific"`
}

// bitmaps returns the bitmaps of the image.
func (info *qcow2Info) bitmaps() []Qcow2Bitmap {
	bitmaps := make([]Qcow2Bitmap, 0, len(info.FormatSpecific.Data.Bitmaps))
	for _, bitmap := range info.FormatSpecific.Data.Bitmaps {
		bitmaps = append(bitmaps, Qcow2Bitmap{
			Name:        bitmap.Name,
			Granularity: bitmap.Granularity,
			Valid:       !slices.Contains(bitmap.Flags, "in-use"),
		})
	}

	return bitmaps
}

// qcow2ImageInfo reads the image with qemu-img info, opened with the given qemu-img arguments,
// which name the image by qcow2FilePath(0).
func qcow2ImageInfo(image *os.File, imageArgs ...string) (*qcow2Info, error) {
	output, err := shared.RunCommandInheritFds(context.TODO(), []*os.File{image}, "qemu-img", append([]string{"info", "--output=json"}, imageArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("Failed reading image %q: %w", image.Name(), err)
	}

	var info qcow2Info
	err = json.Unmarshal([]byte(output), &info)
	if err != nil {
		return nil, fmt.Errorf("Failed parsing image %q: %w", image.Name(), err)
	}

	return &info, nil
}

// Qcow2VirtualSize returns the virtual size of the metadata image with the given name in root.
func Qcow2VirtualSize(root *os.Root, name string) (int64, error) {
	image, err := filesystem.OpenRegularInRoot(root, name)
	if err != nil {
		return 0, err
	}

	defer func() { _ = image.Close() }()

	info, err := qcow2ImageInfo(image, "--image-opts", qcow2ImageOpts(qcow2FilePath(0)))
	if err != nil {
		return 0, err
	}

	return info.VirtualSize, nil
}

// Qcow2Bitmaps returns the bitmaps stored in the metadata image with the given name in root.
func Qcow2Bitmaps(root *os.Root, name string) ([]Qcow2Bitmap, error) {
	image, err := filesystem.OpenRegularInRoot(root, name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = image.Close() }()

	info, err := qcow2ImageInfo(image, "--image-opts", qcow2ImageOpts(qcow2FilePath(0)))
	if err != nil {
		return nil, err
	}

	return info.bitmaps(), nil
}

// Qcow2RemoveBitmap removes the named bitmap from the metadata image with the given name in root.
func Qcow2RemoveBitmap(root *os.Root, name string, bitmapName string) error {
	image, err := filesystem.OpenRegularFileInRoot(root, name, os.O_RDWR, 0)
	if err != nil {
		return err
	}

	defer func() { _ = image.Close() }()

	_, err = shared.RunCommandInheritFds(context.TODO(), []*os.File{image}, "qemu-img", "bitmap", "--remove", "--image-opts", qcow2ImageOpts(qcow2FilePath(0)), bitmapName)
	if err != nil {
		return fmt.Errorf("Failed removing bitmap %q from %q: %w", bitmapName, image.Name(), err)
	}

	return nil
}

// Qcow2Commit commits the overlay with the given name in root into the block volume at devicePath.
// The overlay has no backing file of its own. The volume is therefore given as its backing file.
func Qcow2Commit(root *os.Root, overlayName string, devicePath string) error {
	info, err := os.Stat(devicePath)
	if err != nil {
		return err
	}

	backingDriver := "file"
	if shared.IsBlockdev(info.Mode()) {
		backingDriver = "host_device"
	}

	overlay, err := filesystem.OpenRegularFileInRoot(root, overlayName, os.O_RDWR, 0)
	if err != nil {
		return err
	}

	defer func() { _ = overlay.Close() }()

	options := []string{
		"driver=qcow2",
		"file.filename=" + qcow2FilePath(0),
		"backing.driver=" + backingDriver,
		"backing.filename=" + qcow2EscapeOpt(devicePath),
	}

	_, err = shared.RunCommandInheritFds(context.TODO(), []*os.File{overlay}, "qemu-img", "commit", "--image-opts", strings.Join(options, ","))
	if err != nil {
		return fmt.Errorf("Failed committing overlay %q: %w", overlay.Name(), err)
	}

	return nil
}

// ComparableSnapshot is used when comparing snapshots on different pools to see whether they differ.
type ComparableSnapshot struct {
	// Name of the snapshot (without the parent name).
	Name string

	// Identifier of the snapshot (that remains the same when copied between pools).
	ID string

	// Creation date time of the snapshot.
	CreationDate time.Time
}

// CompareSnapshots returns a list of snapshot indexes (from the associated input slices) to sync from the source
// and to delete from the target respectively.
// A snapshot will be added to "to sync from source" slice if it either doesn't exist in the target or its ID or
// creation date is different to the source.
// A snapshot will be added to the "to delete from target" slice if it doesn't exist in the source or its ID or
// creation date is different to the source.
func CompareSnapshots(sourceSnapshots []ComparableSnapshot, targetSnapshots []ComparableSnapshot) (syncSourceSnapshots []int, deleteTargetSnapshots []int) {
	// Compare source and target.
	sourceSnapshotsByName := make(map[string]*ComparableSnapshot, len(sourceSnapshots))
	targetSnapshotsByName := make(map[string]*ComparableSnapshot, len(targetSnapshots))

	var syncFromSource, deleteFromTarget []int

	// Generate a list of source snapshots by name.
	for sourceSnapIndex := range sourceSnapshots {
		sourceSnapshotsByName[sourceSnapshots[sourceSnapIndex].Name] = &sourceSnapshots[sourceSnapIndex]
	}

	// If target snapshot doesn't exist in source, or its creation date or ID differ,
	// then mark it for deletion on target.
	for targetSnapIndex := range targetSnapshots {
		// Generate a list of target snapshots by name for later comparison.
		targetSnapshotsByName[targetSnapshots[targetSnapIndex].Name] = &targetSnapshots[targetSnapIndex]

		sourceSnap, sourceSnapExists := sourceSnapshotsByName[targetSnapshots[targetSnapIndex].Name]
		if !sourceSnapExists || !sourceSnap.CreationDate.Equal(targetSnapshots[targetSnapIndex].CreationDate) || sourceSnap.ID != targetSnapshots[targetSnapIndex].ID {
			deleteFromTarget = append(deleteFromTarget, targetSnapIndex)
		}
	}

	// If source snapshot doesn't exist in target, or its creation date or ID differ,
	// then mark it for syncing to target.
	for sourceSnapIndex := range sourceSnapshots {
		targetSnap, targetSnapExists := targetSnapshotsByName[sourceSnapshots[sourceSnapIndex].Name]
		if !targetSnapExists || !targetSnap.CreationDate.Equal(sourceSnapshots[sourceSnapIndex].CreationDate) || targetSnap.ID != sourceSnapshots[sourceSnapIndex].ID {
			syncFromSource = append(syncFromSource, sourceSnapIndex)
		}
	}

	return syncFromSource, deleteFromTarget
}

// VolumeDetermineNextSnapshotName determines a name for next snapshot of a volume
// following the volume's snapshots.pattern or the provided default pattern.
func VolumeDetermineNextSnapshotName(ctx context.Context, s *state.State, pool string, volumeName string, volumeConfig map[string]string) (string, error) {
	var err error

	pattern, ok := volumeConfig["snapshots.pattern"]
	if !ok {
		pattern = defaultSnapshotPattern
	}

	pattern, err = shared.RenderTemplate(pattern, pongo2.Context{
		"creation_date": time.Now(),
	})
	if err != nil {
		return "", err
	}

	count := strings.Count(pattern, "%d")
	if count > 1 {
		return "", errors.New("Snapshot pattern may contain '%%d' only once")
	} else if count == 1 {
		var i int
		_ = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			i = tx.GetNextStorageVolumeSnapshotIndex(ctx, pool, volumeName, cluster.StoragePoolVolumeTypeCustom, pattern)

			return nil
		})

		return strings.Replace(pattern, "%d", strconv.Itoa(i), 1), nil
	}

	snapshotExists := false

	var snapshots []db.StorageVolumeArgs
	var projects []string
	var pools []string

	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		projects, err = cluster.GetProjectNames(ctx, tx.Tx())
		if err != nil {
			return err
		}

		pools, err = tx.GetStoragePoolNames(ctx)
		if err != nil {
			return err
		}

		for _, pool := range pools {
			var poolID int64
			poolID, err = tx.GetStoragePoolID(ctx, pool)
			if err != nil {
				return err
			}

			for _, project := range projects {
				snaps, err := tx.GetLocalStoragePoolVolumeSnapshotsWithType(ctx, project, volumeName, cluster.StoragePoolVolumeTypeCustom, poolID)
				if err != nil {
					return err
				}

				snapshots = append(snapshots, snaps...)
			}
		}

		for _, snap := range snapshots {
			_, snapOnlyName, _ := api.GetParentAndSnapshotName(snap.Name)

			if snapOnlyName == pattern {
				snapshotExists = true
				break
			}
		}

		if snapshotExists {
			i := tx.GetNextStorageVolumeSnapshotIndex(ctx, pool, volumeName, cluster.StoragePoolVolumeTypeCustom, pattern)
			pattern = strings.Replace(pattern, "%d", strconv.Itoa(i), 1)
		}

		return nil
	})
	if err != nil {
		return "", err
	}

	return pattern, nil
}

// nbdInstanceLockName returns the NBD lock name of an instance.
// An NBD session of the root volume of the instance holds the lock for its duration.
// The operations that take it besides a session are listed in nbdConflictError.
func nbdInstanceLockName(projectName string, instName string) string {
	return "NBDInstanceOperation_" + project.Instance(projectName, instName)
}

// nbdVolumeLockName returns the NBD lock name of a custom volume, which an NBD session of the
// volume holds for its duration.
// On a local pool the same volume name is a different volume on each member.
// Therefore, memberName scopes the lock to one member.
// It is empty for a remote pool, whose volume is one shared entity across the cluster.
func nbdVolumeLockName(memberName string, poolName string, projectName string, volName string) string {
	lockName := drivers.OperationLockName("NBD", poolName, drivers.VolumeTypeCustom, drivers.ContentTypeBlock, project.StorageVolume(projectName, volName))
	if memberName != "" {
		return memberName + "/" + lockName
	}

	return lockName
}

// nbdConflictError returns the error for a request refused because an NBD session holds lockName,
// where description names the locked instance or volume.
// A session takes its lock name as the conflict reference of the operation that runs it.
// The error therefore names that operation whenever it is already registered.
func nbdConflictError(s *state.State, lockName string, description string) error {
	var holder *cluster.Operation
	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		holder, err = cluster.GetRunningOperationByConflictReference(ctx, tx.Tx(), lockName)

		return err
	})
	if err != nil {
		// The lock is also held with no conflict reference while an instance starts or migrates,
		// while one of its snapshots is renamed and while security.shared is updated, and before a
		// session registers its operation.
		return api.StatusErrorf(http.StatusConflict, "Another operation is already in progress for %s", description)
	}

	return api.StatusErrorf(http.StatusConflict, "Operation %q (%s) is already running for %s", holder.Row.UUID, holder.Row.Type.Description(), description)
}

// nbdLockedSession opens an NBD session with connect while holding the named NBD lock, until the
// returned cleanup function runs.
// description names the locked instance or volume in the error returned when the lock is held.
// The returned lock name is for the caller to set as the conflict reference of the operation representing the session.
// The lock keeps a second session from starting on this member, and the conflict reference on other members.
func nbdLockedSession(s *state.State, lockName string, description string, connect func() (net.Conn, func(), error)) (net.Conn, func(), string, error) {
	unlock := locking.TryLock(lockName)
	if unlock == nil {
		return nil, nil, "", nbdConflictError(s, lockName, description)
	}

	conn, disconnect, err := connect()
	if err != nil {
		unlock()
		return nil, nil, "", err
	}

	// Unlocking releases whatever entry holds the name at the time.
	// A repeated cleanup must therefore not evict the lock of a newer session.
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			disconnect()
			unlock()
		})
	}

	return conn, cleanup, lockName, nil
}

// LockInstanceNBD takes the NBD locks of an instance's root volume and of each attached custom
// block volume, which the NBD sessions of those volumes hold.
// It returns a conflict error naming the operation of an ongoing session, and keeps a new session
// from starting until the returned cleanup function runs.
// ISO and shared volumes are skipped, as NBD refuses them.
// A container takes no lock, as NBD refuses its volumes.
func LockInstanceNBD(s *state.State, inst instance.Instance) (func(), error) {
	if inst.Type() != instancetype.VM {
		return func() {}, nil
	}

	var unlocks []func()
	release := func() {
		for _, unlock := range unlocks {
			unlock()
		}
	}

	lockName := nbdInstanceLockName(inst.Project().Name, inst.Name())
	unlock := locking.TryLock(lockName)
	if unlock == nil {
		return nil, nbdConflictError(s, lockName, fmt.Sprintf("instance %q", inst.Name()))
	}

	unlocks = append(unlocks, unlock)

	// An attached block volume can be exported directly by qemu-nbd while the instance is stopped,
	// under a lock the root instance lock does not cover.
	instProject := inst.Project()
	volProject := project.StorageVolumeProjectFromRecord(&instProject, cluster.StoragePoolVolumeTypeCustom)

	// Cache the pool per name so a pool used by several devices loads once.
	pools := make(map[string]Pool)
	for _, devConf := range inst.ExpandedDevices() {
		if !filters.IsCustomVolumeBlockDisk(devConf) {
			continue
		}

		poolName := devConf["pool"]
		pool, ok := pools[poolName]
		if !ok {
			var err error
			pool, err = LoadByName(s, poolName)
			if err != nil {
				release()
				return nil, err
			}

			pools[poolName] = pool
		}

		// The root volume of another virtual machine is exported under that instance's lock.
		if devConf["source.type"] == cluster.StoragePoolVolumeTypeNameVM {
			dbVol, err := VolumeDBGet(pool, instProject.Name, devConf["source"], drivers.VolumeTypeVM)
			if err != nil {
				release()
				return nil, err
			}

			// GetVolumeNBD refuses shared volumes.
			// Leave them unlocked to let instances that share such a volume start at the same time.
			if shared.IsTrue(dbVol.Config["security.shared"]) {
				continue
			}

			lockName := nbdInstanceLockName(instProject.Name, devConf["source"])
			unlock := locking.TryLock(lockName)
			if unlock == nil {
				release()
				return nil, nbdConflictError(s, lockName, fmt.Sprintf("instance %q", devConf["source"]))
			}

			unlocks = append(unlocks, unlock)
			continue
		}

		dbVol, err := VolumeDBGet(pool, volProject, devConf["source"], drivers.VolumeTypeCustom)
		if err != nil {
			release()
			return nil, err
		}

		// GetVolumeNBD refuses ISO and shared volumes.
		// Leave them unlocked to let instances that share such a volume start at the same time.
		if dbVol.ContentType != cluster.StoragePoolVolumeContentTypeNameBlock || shared.IsTrue(dbVol.Config["security.shared"]) {
			continue
		}

		// Scope the lock to this member on a local pool, as nbdVolumeLockName describes.
		lockMember := ""
		if !pool.Driver().Info().Remote {
			lockMember = s.ServerName
		}

		lockName := nbdVolumeLockName(lockMember, poolName, volProject, devConf["source"])
		unlock := locking.TryLock(lockName)
		if unlock == nil {
			release()
			return nil, nbdConflictError(s, lockName, fmt.Sprintf("volume %q", poolName+"/"+devConf["source"]))
		}

		unlocks = append(unlocks, unlock)
	}

	return release, nil
}

// CommitInstanceDiskOverlays commits the overlays that a failed commit left on the disks of a
// virtual machine, before a storage snapshot, a copy, a backup or a migration reads the volumes.
// Until then the volumes lack the guest's writes since the last snapshot with a bitmap.
func CommitInstanceDiskOverlays(inst instance.Instance) error {
	if inst.Type() != instancetype.VM {
		return nil
	}

	return inst.CommitDiskOverlays(slices.Collect(maps.Keys(inst.ExpandedDevices())))
}

// CommitCustomVolumeDiskOverlay commits the overlay that a failed commit left on the disk of the
// virtual machine a custom volume is attached to, before the volume is read by a storage snapshot,
// a copy, a backup or a migration, or written by an NBD export.
// A volume that is not attached to a virtual machine on this member is skipped.
func CommitCustomVolumeDiskOverlay(s *state.State, poolName string, projectName string, volName string) error {
	inst, deviceName, err := InstanceByVolumeName(s, poolName, projectName, volName, cluster.StoragePoolVolumeTypeCustom)
	if err != nil || inst.Location() != s.ServerName {
		return nil
	}

	return inst.CommitDiskOverlays([]string{deviceName})
}
