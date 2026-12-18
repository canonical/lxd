package main

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/version"
)

var supportedVolumeTypes = []cluster.StoragePoolVolumeType{cluster.StoragePoolVolumeTypeContainer, cluster.StoragePoolVolumeTypeVM, cluster.StoragePoolVolumeTypeCustom, cluster.StoragePoolVolumeTypeImage}

// storagePoolVolumeCheckNotUsedByDaemon returns a Forbidden error if the custom volume (or the parent of a
// custom volume snapshot) is used by LXD itself for daemon storage on the local member.
func storagePoolVolumeCheckNotUsedByDaemon(s *state.State, projectName string, poolName string, volumeName string) error {
	// Daemon storage volumes always reside in the default project (regardless of project specific daemon volumes
	// e.g. storage.project.{project}.backups_volume={pool}/p1_backups still expects "p1_backups" to be in the default project.
	if projectName != api.ProjectDefaultName {
		return nil
	}

	parentName, _, _ := api.GetParentAndSnapshotName(volumeName)

	used, err := storagePools.VolumeUsedByDaemon(s, poolName, parentName)
	if err != nil {
		return err
	}

	if used {
		return api.NewStatusError(http.StatusForbidden, "Volume is in use")
	}

	return nil
}

// storagePoolVolumeCheckDaemonVolumeUpdate returns a Forbidden error if the custom volume is used by LXD itself
// for daemon storage on the local member and the update restores a snapshot or changes any config key other
// than "size" or "user.*". Description changes are always allowed.
func storagePoolVolumeCheckDaemonVolumeUpdate(s *state.State, projectName string, poolName string, volumeName string, oldConfig map[string]string, newConfig map[string]string, restore string) error {
	changed := restore != ""
	if !changed {
		for _, cfg := range []map[string]string{oldConfig, newConfig} {
			for key := range cfg {
				if key != "size" && !strings.HasPrefix(key, "user.") && oldConfig[key] != newConfig[key] {
					changed = true
					break
				}
			}
		}
	}

	if !changed {
		return nil
	}

	// Daemon storage volumes always reside in the default project.
	if projectName != api.ProjectDefaultName {
		return nil
	}

	used, err := storagePools.VolumeUsedByDaemon(s, poolName, volumeName)
	if err != nil {
		return err
	}

	if used {
		return api.NewStatusError(http.StatusForbidden, "Volume is used by LXD itself and only its size, description, and user keys can be changed")
	}

	return nil
}

func storagePoolVolumeUpdateUsers(ctx context.Context, s *state.State, projectName string, oldPoolName string, oldVol *api.StorageVolume, newPoolName string, newVol *api.StorageVolume) (revert.Hook, error) {
	revert := revert.New()
	defer revert.Fail()

	type instanceUser struct {
		projectName   string
		instanceName  string
		usedByDevices []string
	}

	var instanceUsers []instanceUser

	// Get all instances that are using the volume with a local (non-expanded) device.
	err := storagePools.VolumeUsedByInstanceDevices(s, oldPoolName, projectName, oldVol, false, func(dbInst db.InstanceArgs, _ api.Project, usedByDevices []string) error {
		instanceUsers = append(instanceUsers, instanceUser{
			projectName:   dbInst.Project,
			instanceName:  dbInst.Name,
			usedByDevices: usedByDevices,
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Iterate over all instances and update their devices.
	// Don't perform this within a transaction as the instance's Update will persist the updates to file.
	// Furthermore this allows requesting further information from the database down the line.
	for _, user := range instanceUsers {
		err = storagePoolVolumeUpdateInstanceUser(ctx, s, user.projectName, user.instanceName, user.usedByDevices, newPoolName, newVol.Name, revert)
		if err != nil {
			return nil, err
		}
	}

	// Update all profiles that are using the volume with a device.
	err = storagePools.VolumeUsedByProfileDevices(s, oldPoolName, projectName, oldVol, func(profileID int64, profile api.Profile, p api.Project, usedByDevices []string) error {
		newDevices := make(map[string]map[string]string, len(profile.Devices))

		for devName, dev := range profile.Devices {
			for key, val := range dev {
				_, exists := newDevices[devName]
				if !exists {
					newDevices[devName] = make(map[string]string, len(dev))
				}

				newDevices[devName][key] = val
			}

			if slices.Contains(usedByDevices, devName) {
				newDevices[devName]["pool"] = newPoolName
				newDevices[devName]["source"] = newVol.Name
			}
		}

		pUpdate := api.ProfilePut{
			Config:      profile.Config,
			Description: profile.Description,
			Devices:     newDevices,
		}

		err = doProfileUpdate(ctx, s, p, profile.Name, &profile, pUpdate)
		if err != nil {
			return err
		}

		revert.Add(func() {
			original := api.ProfilePut{
				Config:      profile.Config,
				Description: profile.Description,
				Devices:     profile.Devices,
			}

			err := doProfileUpdate(ctx, s, p, profile.Name, &profile, original)
			if err != nil {
				logger.Error("Failed reverting profile update", logger.Ctx{"project": p.Name, "profile": profile.Name, "error": err})
			}
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, nil
}

// storagePoolVolumeUpdateInstanceUser updates the devices of a single instance that refer to a renamed or moved
// custom volume. The instance operation lock is held while the instance is reloaded from the database and
// updated, so that concurrent instance updates are neither lost nor overwritten by a stale copy.
func storagePoolVolumeUpdateInstanceUser(ctx context.Context, s *state.State, projectName string, instanceName string, usedByDevices []string, newPoolName string, newVolName string, reverter *revert.Reverter) error {
	unlock, err := instanceOperationLock(ctx, projectName, instanceName)
	if err != nil {
		return err
	}

	defer unlock()

	// Load the current instance state while holding the lock to avoid writing back a stale copy.
	inst, err := instance.LoadByProjectAndName(s, projectName, instanceName)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil // The instance was deleted in the meantime.
		}

		return err
	}

	localDevices := inst.LocalDevices()
	newDevices := localDevices.Clone()

	for _, devName := range usedByDevices {
		_, exists := newDevices[devName]
		if exists {
			newDevices[devName]["pool"] = newPoolName
			newDevices[devName]["source"] = newVolName
		}
	}

	args := db.InstanceArgs{
		Architecture: inst.Architecture(),
		Description:  inst.Description(),
		Config:       inst.LocalConfig(),
		Devices:      newDevices,
		Ephemeral:    inst.IsEphemeral(),
		Profiles:     inst.Profiles(),
		Project:      inst.Project().Name,
		Type:         inst.Type(),
		Snapshot:     inst.IsSnapshot(),
	}

	err = inst.Update(ctx, args, instance.UpdateActionInternal)
	if err != nil {
		return err
	}

	reverter.Add(func() {
		unlock, err := instanceOperationLock(ctx, projectName, instanceName)
		if err != nil {
			logger.Error("Failed reverting instance update", logger.Ctx{"project": projectName, "instance": instanceName, "error": err})
			return
		}

		defer unlock()

		inst, err := instance.LoadByProjectAndName(s, projectName, instanceName)
		if err != nil {
			logger.Error("Failed reverting instance update", logger.Ctx{"project": projectName, "instance": instanceName, "error": err})
			return
		}

		// Only restore the devices, keeping any other concurrent changes to the instance.
		oldArgs := db.InstanceArgs{
			Architecture: inst.Architecture(),
			Description:  inst.Description(),
			Config:       inst.LocalConfig(),
			Devices:      localDevices,
			Ephemeral:    inst.IsEphemeral(),
			Profiles:     inst.Profiles(),
			Project:      inst.Project().Name,
			Type:         inst.Type(),
			Snapshot:     inst.IsSnapshot(),
		}

		err = inst.Update(ctx, oldArgs, instance.UpdateActionInternal)
		if err != nil {
			logger.Error("Failed reverting instance update", logger.Ctx{"project": projectName, "instance": instanceName, "error": err})
		}
	})

	return nil
}

// storagePoolVolumeUsedByGet returns a list of URL resources that use the volume. A volume list shares
// volumeUsers across its volumes so that the volume users are only loaded once.
func storagePoolVolumeUsedByGet(ctx context.Context, requestProjectName string, vol *db.StorageVolume, volumeUsers *storagePools.VolumeUsers) ([]string, error) {
	if vol.Type == cluster.StoragePoolVolumeTypeNameContainer {
		volName, snapName, isSnap := api.GetParentAndSnapshotName(vol.Name)
		if isSnap {
			return []string{api.NewURL().Path(version.APIVersion, "instances", volName, "snapshots", snapName).Project(vol.Project).String()}, nil
		}

		return []string{api.NewURL().Path(version.APIVersion, "instances", volName).Project(vol.Project).String()}, nil
	}

	// Handle image volumes.
	if vol.Type == cluster.StoragePoolVolumeTypeNameImage {
		return []string{api.NewURL().Path(version.APIVersion, "images", vol.Name).Project(requestProjectName).Target(vol.Location).String()}, nil
	}

	// Check if the daemon itself is using it.
	used, err := volumeUsers.UsedByDaemon(ctx, vol.Pool, vol.Name)
	if err != nil {
		return []string{}, err
	}

	if used {
		return []string{api.NewURL().Path(version.APIVersion).String()}, nil
	}

	// Look for instances using this volume.
	volumeUsedBy := []string{}

	// Pass false to expandDevices, as we only want to see instances directly using a volume, rather than their
	// profiles using a volume.
	err = volumeUsers.InstancesUsing(ctx, vol.Project, &vol.StorageVolume, func(inst db.InstanceArgs, _ api.Project, _ []string) error {
		volumeUsedBy = append(volumeUsedBy, api.NewURL().Path(version.APIVersion, "instances", inst.Name).Project(inst.Project).String())
		return nil
	})
	if err != nil {
		return []string{}, err
	}

	err = volumeUsers.ProfilesUsing(ctx, requestProjectName, &vol.StorageVolume, func(_ int64, profile api.Profile, p api.Project, _ []string) error {
		volumeUsedBy = append(volumeUsedBy, api.NewURL().Path(version.APIVersion, "profiles", profile.Name).Project(p.Name).String())
		return nil
	})
	if err != nil {
		return []string{}, err
	}

	// Handle instance volumes.
	if vol.Type == cluster.StoragePoolVolumeTypeNameVM {
		volName, snapName, isSnap := api.GetParentAndSnapshotName(vol.Name)
		if isSnap {
			return []string{api.NewURL().Path(version.APIVersion, "instances", volName, "snapshots", snapName).Project(vol.Project).String()}, nil
		}

		// VolumeUsedByInstanceDevices will find virtual-machine/container volumes
		// when they are a root disk device in an instance's unexpanded devices,
		// but not in a profile's devices.
		// Since every virtual-machine/container volume is always in use by its
		// corresponding instance, this ensures that it is reported.
		instancePath := api.NewURL().Path(version.APIVersion, "instances", volName).Project(vol.Project).String()
		if !slices.Contains(volumeUsedBy, instancePath) {
			volumeUsedBy = append(volumeUsedBy, instancePath)
		}
	}

	return volumeUsedBy, nil
}

// storagePoolVolumeCheckNotUsed returns an error if instances or profiles use the custom volume. Devices only refer
// to volumes of their own storage project, so a volume in use cannot move to another project.
func storagePoolVolumeCheckNotUsed(ctx context.Context, s *state.State, effectiveProjectName string, vol *db.StorageVolume) error {
	volumeUsedBy, err := storagePoolVolumeUsedByGet(ctx, effectiveProjectName, vol, storagePools.NewVolumeUsers(s))
	if err != nil {
		return err
	}

	if len(volumeUsedBy) > 0 {
		return api.StatusErrorf(http.StatusBadRequest, "The storage volume is still in use")
	}

	return nil
}

func storagePoolVolumeBackupLoadByName(ctx context.Context, s *state.State, projectName, poolName, backupName string) (*backup.VolumeBackup, error) {
	var b db.StoragePoolVolumeBackup

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		b, err = tx.GetStoragePoolVolumeBackup(ctx, projectName, poolName, backupName)
		return err
	})
	if err != nil {
		return nil, err
	}

	volumeName, _, _ := strings.Cut(backupName, "/")
	backup := backup.NewVolumeBackup(s, projectName, poolName, volumeName, b.ID, b.Name, b.CreationDate, b.ExpiryDate, b.VolumeOnly, b.OptimizedStorage)

	return backup, nil
}
