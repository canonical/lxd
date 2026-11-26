package main

import (
	"fmt"

	"github.com/pkg/errors"
	log "gopkg.in/inconshreveable/log15.v2"

	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/revert"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/version"
)

var supportedVolumeTypes = []int{db.StoragePoolVolumeTypeContainer, db.StoragePoolVolumeTypeVM, db.StoragePoolVolumeTypeCustom, db.StoragePoolVolumeTypeImage}
var supportedVolumeTypesInstances = []int{db.StoragePoolVolumeTypeContainer, db.StoragePoolVolumeTypeVM}

func storagePoolVolumeUpdateUsers(d *Daemon, projectName string, oldPoolName string, oldVol *api.StorageVolume, newPoolName string, newVol *api.StorageVolume, reverter *revert.Reverter) error {
	s := d.State()
	type instanceUser struct {
		id            int
		projectName   string
		instanceName  string
		usedByDevices []string
	}

	var instanceUsers []instanceUser

	// Collect users first. The callback runs inside a database transaction.
	err := storagePools.VolumeUsedByInstanceDevices(s, oldPoolName, projectName, oldVol, false, func(dbInst db.Instance, _ db.Project, _ []api.Profile, usedByDevices []string) error {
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

	return storagePools.VolumeUsedByProfileDevices(s, oldPoolName, projectName, oldVol, func(dbProfile db.Profile, _ db.Project, usedByDevices []string) error {
		profileID := int64(dbProfile.ID)
		profile := *db.ProfileToAPI(&dbProfile)
		profileProjectName := dbProfile.Project
		devices := deviceConfig.NewDevices(profile.Devices)
		changed := storagePoolVolumeUpdateDeviceSources(devices, usedByDevices, oldPoolName, oldVol.Name, newPoolName, newVol.Name)
		if len(changed) == 0 {
			return nil
		}

		// A profile update can fail after persisting its settings.
		reverter.Add(func() {
			id, current, err := d.cluster.GetProfile(dbProfile.Project, profile.Name)
			if err != nil {
				if errors.Cause(err) != db.ErrNoSuchObject {
					logger.Error("Failed loading profile for volume reference rollback", log.Ctx{"project": dbProfile.Project, "profile": profile.Name, "err": err})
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
			err = doProfileUpdate(d, profileProjectName, profile.Name, profileID, current, restore)
			if err != nil {
				logger.Error("Failed reverting profile volume references", log.Ctx{"project": dbProfile.Project, "profile": profile.Name, "err": err})
			}
		})

		req := profile.ProfilePut
		req.Devices = devices.CloneNative()
		return doProfileUpdate(d, profileProjectName, profile.Name, profileID, &profile, req)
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
	unlock := instanceOperationLock(projectName, instanceName)

	defer unlock()

	inst, err := instance.LoadByProjectAndName(s, projectName, instanceName)
	if err != nil {
		if errors.Cause(err) == db.ErrNoSuchObject {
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
				logger.Error("Failed reverting instance volume references", log.Ctx{"project": projectName, "instance": instanceName, "err": err})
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
		Project:      inst.Project(),
		Type:         inst.Type(),
		Snapshot:     inst.IsSnapshot(),
	}, false)
}

// volumeUsedBy = append(volumeUsedBy, fmt.Sprintf("/%s/containers/%s", version.APIVersion, ct))
func storagePoolVolumeUsedByGet(s *state.State, projectName string, poolName string, vol *api.StorageVolume) ([]string, error) {
	// Handle instance volumes.
	if vol.Type == db.StoragePoolVolumeTypeNameContainer || vol.Type == db.StoragePoolVolumeTypeNameVM {
		cName, sName, snap := shared.InstanceGetParentAndSnapshotName(vol.Name)
		if snap {
			if projectName == project.Default {
				return []string{fmt.Sprintf("/%s/instances/%s/snapshots/%s", version.APIVersion, cName, sName)}, nil
			}

			return []string{fmt.Sprintf("/%s/instances/%s/snapshots/%s?project=%s", version.APIVersion, cName, sName, projectName)}, nil
		}

		if projectName == project.Default {
			return []string{fmt.Sprintf("/%s/instances/%s", version.APIVersion, cName)}, nil
		}

		return []string{fmt.Sprintf("/%s/instances/%s?project=%s", version.APIVersion, cName, projectName)}, nil
	}

	// Handle image volumes.
	if vol.Type == db.StoragePoolVolumeTypeNameImage {
		if projectName == project.Default {
			return []string{fmt.Sprintf("/%s/images/%s", version.APIVersion, vol.Name)}, nil
		}

		return []string{fmt.Sprintf("/%s/images/%s?project=%s", version.APIVersion, vol.Name, projectName)}, nil
	}

	// Check if the daemon itself is using it.
	used, err := storagePools.VolumeUsedByDaemon(s, poolName, vol.Name)
	if err != nil {
		return []string{}, err
	}

	if used {
		return []string{fmt.Sprintf("/%s", version.APIVersion)}, nil
	}

	// Look for instances using this volume.
	volumeUsedBy := []string{}

	// Pass false to expandDevices, as we only want to see instances directly using a volume, rather than their
	// profiles using a volume.
	err = storagePools.VolumeUsedByInstanceDevices(s, poolName, projectName, vol, false, func(inst db.Instance, p db.Project, profiles []api.Profile, usedByDevices []string) error {
		if inst.Project == project.Default {
			volumeUsedBy = append(volumeUsedBy, fmt.Sprintf("/%s/instances/%s", version.APIVersion, inst.Name))
		} else {
			volumeUsedBy = append(volumeUsedBy, fmt.Sprintf("/%s/instances/%s?project=%s", version.APIVersion, inst.Name, inst.Project))
		}

		return nil
	})
	if err != nil {
		return []string{}, err
	}

	err = storagePools.VolumeUsedByProfileDevices(s, poolName, projectName, vol, func(profile db.Profile, p db.Project, usedByDevices []string) error {
		if profile.Project == project.Default {
			volumeUsedBy = append(volumeUsedBy, fmt.Sprintf("/%s/profiles/%s", version.APIVersion, profile.Name))
		} else {
			volumeUsedBy = append(volumeUsedBy, fmt.Sprintf("/%s/profiles/%s?project=%s", version.APIVersion, profile.Name, profile.Project))
		}

		return nil
	})
	if err != nil {
		return []string{}, err
	}

	return volumeUsedBy, nil
}
