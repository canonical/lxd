package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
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

	var insts map[int]db.InstanceArgs
	var projects map[string]*api.Project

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

		// Update the database.
		devices, err := cluster.APIToDevices(req.Devices)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfile(ctx, tx.Tx(), p.Name, profileName, cluster.Profile{
			Project:     p.Name,
			Name:        profileName,
			Description: req.Description,
		})
		if err != nil {
			return err
		}

		id, err := cluster.GetProfileID(ctx, tx.Tx(), p.Name, profileName)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfileConfig(ctx, tx.Tx(), id, req.Config)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfileDevices(ctx, tx.Tx(), id, devices)
		if err != nil {
			return err
		}

		newProfiles, err := cluster.GetProfilesIfEnabled(ctx, tx.Tx(), p.Name, []string{profileName})
		if err != nil {
			return err
		}

		if len(newProfiles) != 1 {
			return fmt.Errorf("Failed finding profile %q in project %q", profileName, p.Name)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Update all the instances on this node using the profile. Must be done after db.TxCommit due to DB lock.
	failures := map[*db.InstanceArgs]error{}
	for _, it := range insts {
		inst := it // Local var for instance pointer.

		if inst.Node != "" && inst.Node != s.ServerName {
			continue // This instance does not belong to this member, skip.
		}

		err := doProfileUpdateInstance(ctx, s, inst, *projects[inst.Project])
		if err != nil {
			failures[&inst] = err
		}
	}

	if len(failures) != 0 {
		var msg strings.Builder
		msg.WriteString("The following instances failed updating (profile change still saved):\n")
		for inst, err := range failures {
			fmt.Fprintf(&msg, " - Project: %s, Instance: %s: %v\n", inst.Project, inst.Name, err)
		}

		return errors.New(msg.String())
	}

	return nil
}

// Like doProfileUpdate but does not update the database, since it was already
// updated by doProfileUpdate itself, called on the notifying node.
func doProfileUpdateCluster(ctx context.Context, s *state.State, projectName string, profileName string, old api.ProfilePut) error {
	insts, projects, err := getProfileInstancesInfo(ctx, s.DB.Cluster, projectName, profileName)
	if err != nil {
		return fmt.Errorf("Failed querying instances associated with profile %q: %w", profileName, err)
	}

	failures := map[*db.InstanceArgs]error{}
	for _, it := range insts {
		inst := it // Local var for instance pointer.

		if inst.Node != "" && inst.Node != s.ServerName {
			continue // This instance does not belong to this member, skip.
		}

		for i, profile := range inst.Profiles {
			if profile.Name == profileName {
				// As profile has already been updated in the database by this point, overwrite the
				// new config from the database with the old config and devices, so that
				// doProfileUpdateInstance will detect the changes and apply them.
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

	if len(failures) != 0 {
		var msg strings.Builder
		msg.WriteString("The following instances failed updating (profile change still saved):\n")
		for inst, err := range failures {
			fmt.Fprintf(&msg, " - Project: %s, Instance: %s: %v\n", inst.Project, inst.Name, err)
		}

		return errors.New(msg.String())
	}

	return nil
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
