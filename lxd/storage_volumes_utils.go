package main

import (
	"context"
	"net/http"
	"strings"

	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/version"
)

var supportedVolumeTypes = []int{db.StoragePoolVolumeTypeContainer, db.StoragePoolVolumeTypeVM, db.StoragePoolVolumeTypeCustom, db.StoragePoolVolumeTypeImage}

func storagePoolVolumeUpdateUsers(s *state.State, projectName string, oldPoolName string, oldVol *api.StorageVolume, newPoolName string, newVol *api.StorageVolume, reverter *revert.Reverter) error {
	type instanceUser struct {
		id            int
		projectName   string
		instanceName  string
		usedByDevices []string
	}

	var instanceUsers []instanceUser

	// Collect users first. The callback runs inside a database transaction.
	err := storagePools.VolumeUsedByInstanceDevices(s, oldPoolName, projectName, oldVol, false, func(dbInst db.InstanceArgs, _ api.Project, usedByDevices []string) error {
		instanceUsers = append(instanceUsers, instanceUser{
			id:            dbInst.ID,
			projectName:   dbInst.Project,
			instanceName:  dbInst.Name,
			usedByDevices: usedByDevices,
		})

		return nil
	})
	if err != nil {
		return err
	}

	for _, user := range instanceUsers {
		err = storagePoolVolumeUpdateInstanceUser(s, user.projectName, user.instanceName, user.id, user.usedByDevices, oldPoolName, oldVol.Name, newPoolName, newVol.Name, reverter)
		if err != nil {
			return err
		}
	}

	return storagePools.VolumeUsedByProfileDevices(s, oldPoolName, projectName, oldVol, func(profileID int64, profile api.Profile, p api.Project, usedByDevices []string) error {
		devices := deviceConfig.NewDevices(profile.Devices)
		changed := storagePoolVolumeUpdateDeviceSources(devices, usedByDevices, oldPoolName, oldVol.Name, newPoolName, newVol.Name)
		if len(changed) == 0 {
			return nil
		}

		// A profile update can fail after persisting its settings.
		reverter.Add(func() {
			id, current, err := s.DB.Cluster.GetProfile(p.Name, profile.Name)
			if err != nil {
				if !api.StatusErrorCheck(err, http.StatusNotFound) {
					logger.Error("Failed loading profile for volume reference rollback", logger.Ctx{"project": p.Name, "profile": profile.Name, "err": err})
				}

				return
			}

			if id != profileID {
				return
			}

			devices := deviceConfig.NewDevices(current.Devices)
			if len(storagePoolVolumeUpdateDeviceSources(devices, changed, newPoolName, newVol.Name, oldPoolName, oldVol.Name)) == 0 {
				return
			}

			restore := current.ProfilePut
			restore.Devices = devices.CloneNative()
			err = doProfileUpdate(s, p, profile.Name, profileID, current, restore)
			if err != nil {
				logger.Error("Failed reverting profile volume references", logger.Ctx{"project": p.Name, "profile": profile.Name, "err": err})
			}
		})

		req := profile.ProfilePut
		req.Devices = devices.CloneNative()
		return doProfileUpdate(s, p, profile.Name, profileID, &profile, req)
	})
}

// storagePoolVolumeUpdateDeviceSources rewrites only disk devices still pointing to the expected volume.
// It returns the device names that changed so rollback can limit itself to those devices.
func storagePoolVolumeUpdateDeviceSources(devices deviceConfig.Devices, names []string, oldPoolName string, oldVolName string, newPoolName string, newVolName string) []string {
	var changed []string
	for _, name := range names {
		dev := devices[name]
		if dev["type"] != "disk" || dev["pool"] != oldPoolName || dev["source"] != oldVolName {
			continue
		}

		dev["pool"] = newPoolName
		dev["source"] = newVolName
		changed = append(changed, name)
	}

	return changed
}

// storagePoolVolumeUpdateInstanceUser updates or reverts a single instance's volume references.
// Load the current state under the operation lock to preserve other instance settings.
func storagePoolVolumeUpdateInstanceUser(s *state.State, projectName string, instanceName string, instanceID int, usedByDevices []string, oldPoolName string, oldVolName string, newPoolName string, newVolName string, reverter *revert.Reverter) error {
	unlock, err := instanceOperationLock(s.ShutdownCtx, projectName, instanceName)
	if err != nil {
		return err
	}

	defer unlock()

	inst, err := instance.LoadByProjectAndName(s, projectName, instanceName)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}

		return err
	}

	if inst.ID() != instanceID {
		return nil
	}

	devices := inst.LocalDevices().Clone()
	changed := storagePoolVolumeUpdateDeviceSources(devices, usedByDevices, oldPoolName, oldVolName, newPoolName, newVolName)
	if len(changed) == 0 {
		return nil
	}

	if reverter != nil {
		reverter.Add(func() {
			err := storagePoolVolumeUpdateInstanceUser(s, projectName, instanceName, instanceID, changed, newPoolName, newVolName, oldPoolName, oldVolName, nil)
			if err != nil {
				logger.Error("Failed reverting instance volume references", logger.Ctx{"project": projectName, "instance": instanceName, "err": err})
			}
		})
	}

	return inst.Update(db.InstanceArgs{
		Architecture: inst.Architecture(),
		Description:  inst.Description(),
		Config:       inst.LocalConfig(),
		Devices:      devices,
		Ephemeral:    inst.IsEphemeral(),
		Profiles:     inst.Profiles(),
		Project:      inst.Project().Name,
		Type:         inst.Type(),
		Snapshot:     inst.IsSnapshot(),
	}, false)
}

// storagePoolVolumeUsedByGet returns a list of URL resources that use the volume. A volume list shares
// volumeUsers across its volumes so that the volume users are only loaded once.
func storagePoolVolumeUsedByGet(ctx context.Context, requestProjectName string, poolName string, vol *db.StorageVolume, volumeUsers *storagePools.VolumeUsers) ([]string, error) {
	// Handle instance volumes.
	if vol.Type == db.StoragePoolVolumeTypeNameContainer || vol.Type == db.StoragePoolVolumeTypeNameVM {
		volName, snapName, isSnap := api.GetParentAndSnapshotName(vol.Name)
		if isSnap {
			return []string{api.NewURL().Path(version.APIVersion, "instances", volName, "snapshots", snapName).Project(vol.Project).String()}, nil
		}

		return []string{api.NewURL().Path(version.APIVersion, "instances", volName).Project(vol.Project).String()}, nil
	}

	// Handle image volumes.
	if vol.Type == db.StoragePoolVolumeTypeNameImage {
		return []string{api.NewURL().Path(version.APIVersion, "images", vol.Name).Project(requestProjectName).Target(vol.Location).String()}, nil
	}

	// Check if the daemon itself is using it.
	used, err := volumeUsers.UsedByDaemon(ctx, poolName, vol.Name)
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
	err = volumeUsers.InstancesUsing(ctx, poolName, vol.Project, &vol.StorageVolume, func(inst db.InstanceArgs, p api.Project, usedByDevices []string) error {
		volumeUsedBy = append(volumeUsedBy, api.NewURL().Path(version.APIVersion, "instances", inst.Name).Project(inst.Project).String())
		return nil
	})
	if err != nil {
		return []string{}, err
	}

	err = volumeUsers.ProfilesUsing(ctx, poolName, requestProjectName, &vol.StorageVolume, func(profileID int64, profile api.Profile, p api.Project, usedByDevices []string) error {
		volumeUsedBy = append(volumeUsedBy, api.NewURL().Path(version.APIVersion, "profiles", profile.Name).Project(p.Name).String())
		return nil
	})
	if err != nil {
		return []string{}, err
	}

	return volumeUsedBy, nil
}

// storagePoolVolumeCheckNotUsed returns an error if instances or profiles use the custom volume. Devices only refer
// to volumes of their own storage project, so a volume in use cannot move to another project.
func storagePoolVolumeCheckNotUsed(s *state.State, projectName string, poolName string, vol *db.StorageVolume) error {
	volumeUsedBy, err := storagePoolVolumeUsedByGet(context.TODO(), projectName, poolName, vol, storagePools.NewVolumeUsers(s))
	if err != nil {
		return err
	}

	if len(volumeUsedBy) > 0 {
		return api.StatusErrorf(http.StatusBadRequest, "The storage volume is still in use")
	}

	return nil
}

func storagePoolVolumeBackupLoadByName(s *state.State, projectName, poolName, backupName string) (*backup.VolumeBackup, error) {
	b, err := s.DB.Cluster.GetStoragePoolVolumeBackup(projectName, poolName, backupName)
	if err != nil {
		return nil, err
	}

	volumeName := strings.Split(backupName, "/")[0]
	backup := backup.NewVolumeBackup(s, projectName, poolName, volumeName, b.ID, b.Name, b.CreationDate, b.ExpiryDate, b.VolumeOnly, b.OptimizedStorage)

	return backup, nil
}
