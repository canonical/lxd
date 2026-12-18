package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/resources"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/units"
)

// checkProfileNICDeviceUsage checks if there are any instances of this profile attached to network load balancer pools.
// The profile update cannot remove the mandatory nic device referenced by the load balancer pool.
func checkProfileNICDeviceUsage(ctx context.Context, tx *db.ClusterTx, insts map[int]db.InstanceArgs, profileName string, req api.ProfilePut) error {
	// Check if there are any instances of this profile attached to network load balancer pools.
	// The profile update cannot remove the mandatory nic device.
	for _, inst := range insts {
		var networkNames []string

		// Check if this instance is a member of any load balancer pool.
		poolInstRows, err := cluster.GetNetworksLoadBalancerPoolInstanceRowsByID(ctx, tx.Tx(), int64(inst.ID))
		if err != nil {
			return err
		}

		// Exit early if instance is not a member of any pool.
		if len(poolInstRows) == 0 {
			continue
		}

		for _, poolInstRow := range poolInstRows {
			// Get the pool to find its network.
			pool, err := cluster.GetNetworksLoadBalancerPoolRowByID(ctx, tx.Tx(), poolInstRow.PoolID)
			if err != nil {
				return err
			}

			// Get the network name from the pool's network ID.
			networkName, _, err := tx.GetNetworkNameAndProjectWithID(ctx, int(pool.NetworkID))
			if err != nil {
				return err
			}

			networkNames = append(networkNames, networkName)
		}

		// Build the new expanded devices with the updated profile.
		newProfiles := make([]api.Profile, len(inst.Profiles))
		copy(newProfiles, inst.Profiles)
		for i, prof := range newProfiles {
			// Find the profile being updated and update its devices.
			if prof.Name == profileName {
				newProfiles[i].Devices = req.Devices
				break
			}
		}

		newExpandedDevices := instancetype.ExpandInstanceDevices(inst.Devices.Clone(), newProfiles)

		for _, networkName := range networkNames {
			// Check if the new expanded devices still have a NIC connected to this network.
			hasNIC := false
			for _, devConfig := range newExpandedDevices {
				if devConfig["type"] != "nic" {
					continue
				}

				if network.NICUsesNetwork(devConfig, &api.Network{Name: networkName}) {
					hasNIC = true
					break
				}
			}

			if !hasNIC {
				return errors.New("At least one instance relies on this profile's nic device for network load balancer pool membership")
			}
		}
	}

	return nil
}

// checkProfileRootDiskUsage checks that a profile update does not change or remove the
// expanded root disk pool of any instance using the profile.
// This also covers a profile gaining a root disk it did not have before, which would move
// the root disk of instances that inherited it from another profile.
func checkProfileRootDiskUsage(insts map[int]db.InstanceArgs, profileName string, newDevices map[string]map[string]string) error {
	for _, inst := range insts {
		_, oldRootDiskDevice, err := api.GetRootDiskDevice(instancetype.ExpandInstanceDevices(inst.Devices, inst.Profiles).CloneNative())
		if err != nil {
			continue
		}

		// Expand the instance devices with the new profile devices.
		newProfiles := slices.Clone(inst.Profiles)
		for i := range newProfiles {
			if newProfiles[i].Name == profileName {
				newProfiles[i].Devices = newDevices
			}
		}

		_, newRootDiskDevice, err := api.GetRootDiskDevice(instancetype.ExpandInstanceDevices(inst.Devices, newProfiles).CloneNative())
		if err != nil || oldRootDiskDevice["pool"] != newRootDiskDevice["pool"] {
			return errors.New("At least one instance relies on this profile's root disk device")
		}
	}

	return nil
}

// profileInstancesError is returned when a profile update was saved but could not be applied to some
// local instances.
type profileInstancesError struct {
	msg string
}

// Error returns the list of instances that failed updating.
func (e profileInstancesError) Error() string {
	return e.msg
}

// profileFailuresMessage lists the instances that failed updating, and what happened to the profile change.
func profileFailuresMessage(outcome string, failures map[*db.InstanceArgs]error) string {
	var msg strings.Builder
	fmt.Fprintf(&msg, "The following instances failed updating (%s):\n", outcome)
	for inst, err := range failures {
		fmt.Fprintf(&msg, " - Project: %s, Instance: %s: %v\n", inst.Project, inst.Name, err)
	}

	return msg.String()
}

// profileUpdateFailures returns the error reporting the instances a saved profile update could not be
// applied to.
func profileUpdateFailures(failures map[*db.InstanceArgs]error) error {
	return profileInstancesError{msg: profileFailuresMessage("profile change still saved", failures)}
}

// doProfileUpdate updates the profile and the local instances using it.
// On return, profile holds the profile that got replaced, even when the error is a
// profileInstancesError, as the update was saved then.
func doProfileUpdate(ctx context.Context, s *state.State, p api.Project, profileName string, profile *api.Profile, req api.ProfilePut) error {
	// Quick checks.
	err := instance.ValidConfig(s.OS, req.Config, false, instancetype.Any)
	if err != nil {
		return err
	}

	// Profiles can be applied to any instance type, so just use instancetype.Any type for validation so that
	// instance type specific validation checks are not performed.
	err = instance.ValidDevices(s, p, instancetype.Any, "", deviceConfig.NewDevices(req.Devices), nil)
	if err != nil {
		return err
	}

	insts, projects, err := getProfileInstancesInfo(ctx, s.DB.Cluster, p.Name, profileName)
	if err != nil {
		return fmt.Errorf("Failed querying instances associated with profile %q: %w", profileName, err)
	}

	var old *api.Profile

	// Check the OVN external routes the profile change brings to its instances aren't used elsewhere.
	// Instance device validation doesn't run for profile changes until after they're saved.
	err = profileUpdateCheckOVNRoutes(s, insts, projects, profileName, req)
	if err != nil {
		return err
	}

	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Query instances using the profile, check root disk pool invariance, check project
		// limits and restrictions for the profile's own project and every project whose
		// instances inherit the profile, and write the updated profile all in one transaction
		// so a concurrent profile attachment or project restriction change cannot bypass any
		// check.
		var err error

		insts, projects, err = getProfileInstancesInfoTx(ctx, tx, p.Name, profileName)
		if err != nil {
			return fmt.Errorf("Failed querying instances associated with profile %q: %w", profileName, err)
		}

		// Check that the update does not change or remove the root disk pool of an instance using the profile.
		err = checkProfileRootDiskUsage(insts, profileName, req.Devices)
		if err != nil {
			return err
		}

		affectedProjects := []string{p.Name}
		for instProject := range projects {
			if instProject != p.Name {
				affectedProjects = append(affectedProjects, instProject)
			}
		}

		slices.Sort(affectedProjects)

		for _, projectName := range affectedProjects {
			err = limits.AllowProfileUpdate(ctx, s.GlobalConfig, tx, projectName, profileName, req)
			if err != nil {
				return err
			}
		}

		// Check for instances which are referenced by load balancer pools through a nic device in this profile.
		err = checkProfileNICDeviceUsage(ctx, tx, insts, profileName, req)
		if err != nil {
			return err
		}

		// Load the profile being replaced, as it may have changed since the caller loaded it.
		_, old, err = tx.GetProfile(ctx, p.Name, profileName)
		if err != nil {
			return err
		}

		return updateProfileDB(ctx, tx, p.Name, profileName, req, true)
	})
	if err != nil {
		return err
	}

	// Hand the replaced profile back to the caller, it is the old profile sent in cluster notifications.
	*profile = *old

	// Update all the instances on this node using the profile. Must be done after db.TxCommit due to DB lock.
	// The instances were loaded ahead of the update, so diff against what actually got replaced.
	failures := updateProfileLocalInstances(ctx, s, insts, projects, profileName, old.Writable())
	if len(failures) == 0 {
		return nil
	}

	isRunning := func(inst *db.InstanceArgs) bool { return profileInstanceRunning(s, inst) }
	if profileLimitsRevertNeeded(failures, projects, profileName, old.Writable(), req, isRunning) {
		return profileUpdateRevert(ctx, s, p.Name, profileName, req, old.Writable(), failures)
	}

	return profileUpdateFailures(failures)
}

// updateProfileDB replaces the profile in the database with req.
func updateProfileDB(ctx context.Context, tx *db.ClusterTx, projectName string, profileName string, req api.ProfilePut, checkLimits bool) error {
	devices, err := cluster.APIToDevices(req.Devices)
	if err != nil {
		return err
	}

	err = cluster.UpdateProfile(ctx, tx.Tx(), projectName, profileName, cluster.Profile{
		Project:     projectName,
		Name:        profileName,
		Description: req.Description,
	})
	if err != nil {
		return err
	}

	id, err := cluster.GetProfileID(ctx, tx.Tx(), projectName, profileName)
	if err != nil {
		return err
	}

	if checkLimits {
		err = cluster.CheckLimits(ctx, tx.Tx(), "profiles", "profile", id, req.Config, devices)
		if err != nil {
			return err
		}
	}

	err = cluster.UpdateProfileConfig(ctx, tx.Tx(), id, req.Config)
	if err != nil {
		return err
	}

	err = cluster.UpdateProfileDevices(ctx, tx.Tx(), id, devices)
	if err != nil {
		return err
	}

	newProfiles, err := cluster.GetProfilesIfEnabled(ctx, tx.Tx(), projectName, []string{profileName})
	if err != nil {
		return err
	}

	if len(newProfiles) != 1 {
		return fmt.Errorf("Failed finding profile %q in project %q", profileName, projectName)
	}

	return nil
}

// updateProfileLocalInstances applies the profile in the database to the instances of this member using it.
// The old profile is what the instances were last updated with. It returns the instances that failed updating.
func updateProfileLocalInstances(ctx context.Context, s *state.State, insts map[int]db.InstanceArgs, projects map[string]*api.Project, profileName string, old api.ProfilePut) map[*db.InstanceArgs]error {
	failures := map[*db.InstanceArgs]error{}
	for _, it := range insts {
		inst := it // Local var for instance pointer.

		if inst.Node != "" && inst.Node != s.ServerName {
			continue // This instance does not belong to this member, skip.
		}

		// Overwrite the profile config from the database with the old config and devices, so that
		// doProfileUpdateInstance will detect the changes and apply them.
		inst.Profiles = slices.Clone(inst.Profiles)
		for i, profile := range inst.Profiles {
			if profile.Name == profileName {
				inst.Profiles[i].Config = old.Config
				inst.Profiles[i].Devices = old.Devices
				break
			}
		}

		err := doProfileUpdateInstance(ctx, s, inst, *projects[inst.Project])
		if err != nil {
			failures[&inst] = err
		}
	}

	return failures
}

// profileLimitsKeys are the profile keys which, when they cannot be applied to a running instance, would let
// the instance use more than the project limit of the same name accounts for.
var profileLimitsKeys = []string{"limits.cpu", "limits.memory"}

// profileLimitLowered returns whether changing the limits.cpu or limits.memory value from old to new lowers it.
// An empty value is unlimited. Values that cannot be compared are taken as lowered.
func profileLimitLowered(key string, oldValue string, newValue string) bool {
	if oldValue == newValue || newValue == "" {
		return false
	}

	if oldValue == "" {
		return true
	}

	parse := func(value string) (float64, error) {
		if key == "limits.cpu" {
			count, err := strconv.ParseInt(value, 10, 64)
			if err == nil {
				return float64(count), nil
			}

			cpus, err := resources.ParseCpuset(value)
			if err != nil {
				return 0, err
			}

			return float64(len(cpus)), nil
		}

		percent, isPercent := strings.CutSuffix(value, "%")
		if isPercent {
			return strconv.ParseFloat(percent, 64)
		}

		size, err := units.ParseByteSizeString(value)
		return float64(size), err
	}

	oldLimit, err := parse(oldValue)
	if err != nil {
		return true
	}

	newLimit, err := parse(newValue)
	if err != nil {
		return true
	}

	// Percentages and absolute sizes cannot be compared.
	if strings.HasSuffix(oldValue, "%") != strings.HasSuffix(newValue, "%") {
		return true
	}

	return newLimit < oldLimit
}

// profileLimitsRevertNeeded returns whether a profile update must be reverted because it lowered a limit of a
// running instance that failed applying it, and whose project accounts for that limit.
// The limits are compared in the expanded config of each instance, as other profiles or the instance itself can
// set them too.
func profileLimitsRevertNeeded(failures map[*db.InstanceArgs]error, projects map[string]*api.Project, profileName string, old api.ProfilePut, req api.ProfilePut, isRunning func(inst *db.InstanceArgs) bool) bool {
	expand := func(inst *db.InstanceArgs, profileConfig map[string]string) map[string]string {
		profiles := slices.Clone(inst.Profiles)
		for i := range profiles {
			if profiles[i].Name == profileName {
				profiles[i].Config = profileConfig
			}
		}

		return instancetype.ExpandInstanceConfig(nil, inst.Config, profiles)
	}

	for inst := range failures {
		p := projects[inst.Project]
		if p == nil {
			continue
		}

		oldExpanded := expand(inst, old.Config)
		newExpanded := expand(inst, req.Config)

		for _, key := range profileLimitsKeys {
			if p.Config[key] == "" || !profileLimitLowered(key, oldExpanded[key], newExpanded[key]) {
				continue
			}

			// A stopped instance holds nothing.
			if isRunning(inst) {
				return true
			}

			break
		}
	}

	return false
}

// profileInstanceRunning returns whether the instance is running. An instance that cannot be loaded is taken as
// running.
func profileInstanceRunning(s *state.State, inst *db.InstanceArgs) bool {
	loaded, err := instance.LoadByProjectAndName(s, inst.Project, inst.Name)
	if err != nil {
		return true
	}

	return loaded.IsRunning()
}

// profilePutEqual returns whether two profiles have the same description, config and devices.
func profilePutEqual(a api.ProfilePut, b api.ProfilePut) bool {
	if a.Description != b.Description || !maps.Equal(a.Config, b.Config) || len(a.Devices) != len(b.Devices) {
		return false
	}

	for name, dev := range a.Devices {
		other, ok := b.Devices[name]
		if !ok || !maps.Equal(dev, other) {
			return false
		}
	}

	return true
}

// profileLimitsError is returned when a profile update was reverted because a running instance could not
// apply a changed limit that its project accounts for.
type profileLimitsError struct {
	msg string
}

// Error returns the list of instances that failed updating.
func (e profileLimitsError) Error() string {
	return e.msg
}

// profileRevertRequestError is returned by a cluster member that could not apply a profile update which lowered a
// limit its project accounts for. The member does not revert the profile itself, it asks the notifying member to.
type profileRevertRequestError struct {
	msg string
}

// Error returns the list of instances that failed updating.
func (e profileRevertRequestError) Error() string {
	return e.msg
}

// profileRevertRequestedKey is the operation metadata key a cluster member sets when it returns a
// profileRevertRequestError, so that the notifying member knows it must revert the profile.
const profileRevertRequestedKey = "profile_revert_requested"

// profileUpdateRevert restores the restore profile in the database, if it still holds the applied profile,
// and applies it again to the instances of this member.
func profileUpdateRevert(ctx context.Context, s *state.State, projectName string, profileName string, applied api.ProfilePut, restore api.ProfilePut, failures map[*db.InstanceArgs]error) error {
	err := profileUpdateRestore(ctx, s, projectName, profileName, applied, restore)
	if err != nil {
		logger.Error("Failed reverting profile update", logger.Ctx{"project": projectName, "profile": profileName, "err": err})
		return profileUpdateFailures(failures)
	}

	return profileLimitsError{msg: profileFailuresMessage("profile change reverted", failures)}
}

// profileUpdateRestore restores the restore profile in the database, if it still holds the applied profile,
// and applies it again to the instances of this member. Only the member that saved the applied profile calls
// it, so that a member failing to apply the restored profile never reverts the revert.
func profileUpdateRestore(ctx context.Context, s *state.State, projectName string, profileName string, applied api.ProfilePut, restore api.ProfilePut) error {
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, current, err := tx.GetProfile(ctx, projectName, profileName)
		if err != nil {
			return err
		}

		if !profilePutEqual(current.Writable(), applied) {
			return errors.New("Profile was changed concurrently")
		}

		return updateProfileDB(ctx, tx, projectName, profileName, restore, false)
	})
	if err != nil {
		return err
	}

	profileRevertLocalInstances(ctx, s, projectName, profileName, applied)

	return nil
}

// profileRevertLocalInstances applies the reverted profile to the instances of this member, replacing the applied
// profile. It does not go through doProfileUpdateCluster, as a failure there would revert the revert.
func profileRevertLocalInstances(ctx context.Context, s *state.State, projectName string, profileName string, applied api.ProfilePut) {
	insts, projects, err := getProfileInstancesInfo(ctx, s.DB.Cluster, projectName, profileName)
	if err != nil {
		logger.Error("Failed querying instances to revert profile update", logger.Ctx{"project": projectName, "profile": profileName, "err": err})
		return
	}

	revertFailures := updateProfileLocalInstances(ctx, s, insts, projects, profileName, applied)
	for inst, err := range revertFailures {
		logger.Error("Failed reverting profile update on instance", logger.Ctx{"project": inst.Project, "instance": inst.Name, "profile": profileName, "err": err})
	}
}

// profileUpdateNotifyRevert notifies the other cluster members that the profile replaced old, and reverts the
// profile to old if a member asks for it. The notify function returns the error of a member asking for a revert
// separately from the other errors, and restore reverts the profile in the database and on this member.
// After a revert, the members are notified once more to apply the restored profile. A member failing then cannot
// ask for another revert: the revert is only logged, so that the profile never goes back to the applied one.
func profileUpdateNotifyRevert(projectName string, profileName string, old api.ProfilePut, applied api.ProfilePut, notify func(old api.ProfilePut) (revertErr error, err error), restore func() error) error {
	revertErr, err := notify(old)
	if revertErr == nil {
		return err
	}

	restoreErr := restore()
	if restoreErr != nil {
		return fmt.Errorf("Failed reverting profile update: %w (after: %w)", restoreErr, revertErr)
	}

	undoRevertErr, undoErr := notify(applied)
	if undoRevertErr != nil || undoErr != nil {
		logger.Error("Failed notifying cluster members of profile update revert", logger.Ctx{"project": projectName, "profile": profileName, "err": errors.Join(undoRevertErr, undoErr)})
	}

	return fmt.Errorf("Profile change reverted: %w", revertErr)
}

// Like doProfileUpdate but does not update the database, since it was already
// updated by doProfileUpdate itself, called on the notifying node.
// If the profile must be reverted, it returns a profileRevertRequestError and leaves the revert to the notifying
// member.
func doProfileUpdateCluster(ctx context.Context, s *state.State, projectName string, profileName string, old api.ProfilePut) error {
	insts, projects, err := getProfileInstancesInfo(ctx, s.DB.Cluster, projectName, profileName)
	if err != nil {
		return fmt.Errorf("Failed querying instances associated with profile %q: %w", profileName, err)
	}

	failures := updateProfileLocalInstances(ctx, s, insts, projects, profileName, old)
	if len(failures) == 0 {
		return nil
	}

	var current *api.Profile
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, current, err = tx.GetProfile(ctx, projectName, profileName)
		return err
	})
	if err != nil {
		// Fail closed if we cannot read the current profile to confirm whether limits were lowered.
		logger.Error("Failed reading current profile after cluster update failure, requesting revert", logger.Ctx{"project": projectName, "profile": profileName, "err": err})
		return profileRevertRequestError{msg: profileFailuresMessage("profile change must be reverted", failures)}
	}

	isRunning := func(inst *db.InstanceArgs) bool { return profileInstanceRunning(s, inst) }
	if profileLimitsRevertNeeded(failures, projects, profileName, old, current.Writable(), isRunning) {
		return profileRevertRequestError{msg: profileFailuresMessage("profile change must be reverted", failures)}
	}

	return profileUpdateFailures(failures)
}

// Profile update of a single instance.
func doProfileUpdateInstance(ctx context.Context, s *state.State, args db.InstanceArgs, p api.Project) error {
	profileNames := make([]string, 0, len(args.Profiles))

	for _, profile := range args.Profiles {
		profileNames = append(profileNames, profile.Name)
	}

	var profiles []api.Profile

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		profiles, err = tx.GetProfiles(ctx, args.Project, profileNames)

		return err
	})
	if err != nil {
		return err
	}

	// The instance data was queried some time ago. Refresh the instance's own settings so that concurrent
	// changes are not reverted, while keeping the old profile config for detecting the profile changes.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		dbInst, err := cluster.GetInstance(ctx, tx.Tx(), args.Project, args.Name)
		if err != nil {
			return err
		}

		freshArgs, err := tx.InstancesToInstanceArgs(ctx, false, *dbInst)
		if err != nil {
			return err
		}

		fresh := freshArgs[dbInst.ID]
		args.ID = fresh.ID
		args.Architecture = fresh.Architecture
		args.Config = fresh.Config
		args.Description = fresh.Description
		args.Devices = fresh.Devices
		args.Ephemeral = fresh.Ephemeral

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed refreshing instance %q in project %q: %w", args.Name, args.Project, err)
	}

	// Load the instance using the old profile config.
	inst, err := instance.Load(s, args, p)
	if err != nil {
		return err
	}

	// Update will internally load the new profile configs and detect the changes to apply.
	return inst.Update(ctx, db.InstanceArgs{
		Architecture: inst.Architecture(),
		Config:       inst.LocalConfig(),
		Description:  inst.Description(),
		Devices:      inst.LocalDevices(),
		Ephemeral:    inst.IsEphemeral(),
		Profiles:     profiles, // Supply with new profile config.
		Project:      inst.Project().Name,
		Type:         inst.Type(),
		Snapshot:     inst.IsSnapshot(),
	}, instance.UpdateActionUser)
}

// Query the db for information about instances associated with the given profile.
func getProfileInstancesInfo(ctx context.Context, dbCluster *db.Cluster, projectName string, profileName string) (map[int]db.InstanceArgs, map[string]*api.Project, error) {
	var instances map[int]db.InstanceArgs
	var projects map[string]*api.Project

	err := dbCluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		instances, projects, err = getProfileInstancesInfoTx(ctx, tx, projectName, profileName)

		return err
	})
	if err != nil {
		return nil, nil, err
	}

	return instances, projects, nil
}

// getProfileInstancesInfoTx queries information about instances associated with the given profile
// within an existing database transaction.
func getProfileInstancesInfoTx(ctx context.Context, tx *db.ClusterTx, projectName string, profileName string) (map[int]db.InstanceArgs, map[string]*api.Project, error) {
	projectInstNames, err := tx.GetInstancesWithProfile(ctx, projectName, profileName)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed querying instances with profile %q: %w", profileName, err)
	}

	projects := make(map[string]*api.Project)
	var dbInstances []cluster.Instance

	for instProject, instNames := range projectInstNames {
		// Load project if not already loaded.
		_, found := projects[instProject]
		if !found {
			dbProject, err := cluster.GetProject(ctx, tx.Tx(), instProject)
			if err != nil {
				return nil, nil, fmt.Errorf("Failed fetching instances: %w", err)
			}

			projects[instProject], err = dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return nil, nil, fmt.Errorf("Failed fetching instances: %w", err)
			}
		}

		for _, instName := range instNames {
			dbInst, err := cluster.GetInstance(ctx, tx.Tx(), instProject, instName)
			if err != nil {
				return nil, nil, fmt.Errorf("Failed fetching instances: %w", err)
			}

			dbInstances = append(dbInstances, *dbInst)
		}
	}

	instances, err := tx.InstancesToInstanceArgs(ctx, true, dbInstances...)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed fetching instances: %w", err)
	}

	return instances, projects, nil
}

// profileUpdateCheckOVNRoutes checks the routes of OVN NICs changed by a profile update for each of
// its instances, including those on other cluster members.
func profileUpdateCheckOVNRoutes(s *state.State, insts map[int]db.InstanceArgs, projects map[string]*api.Project, profileName string, req api.ProfilePut) error {
	for _, args := range insts {
		p := projects[args.Project]
		if p == nil {
			continue
		}

		newProfiles := make([]api.Profile, len(args.Profiles))
		copy(newProfiles, args.Profiles)
		for i, prof := range newProfiles {
			if prof.Name == profileName {
				newProfiles[i].Devices = req.Devices
				break
			}
		}

		oldDevices := instancetype.ExpandInstanceDevices(args.Devices.Clone(), args.Profiles)
		newDevices := instancetype.ExpandInstanceDevices(args.Devices.Clone(), newProfiles)

		// Only load the instance when a changed NIC has routes.
		hasRoutes := false
		for name, dev := range newDevices {
			if dev["type"] == "nic" && (dev["ipv4.routes"] != "" || dev["ipv6.routes"] != "" || dev["ipv4.routes.external"] != "" || dev["ipv6.routes.external"] != "") && !maps.Equal(oldDevices[name], dev) {
				hasRoutes = true
				break
			}
		}

		if !hasRoutes {
			continue
		}

		inst, err := instance.Load(s, args, *p)
		if err != nil {
			return err
		}

		err = validateOVNExternalRoutes(s, inst, *p, newDevices, oldDevices, false)
		if err != nil {
			return fmt.Errorf("Instance %q in project %q: %w", args.Name, args.Project, err)
		}
	}

	return nil
}
