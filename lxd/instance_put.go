package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/device/nictype"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/version"
)

// swagger:operation PUT /1.0/instances/{name} instances instance_put
//
//	Update the instance
//
//	Updates the instance configuration or trigger a snapshot restore.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: body
//	    name: instance
//	    description: Update request
//	    schema:
//	      $ref: "#/definitions/InstancePut"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instancePut(d *Daemon, r *http.Request) response.Response {
	// Don't mess with instance while in setup mode.
	<-d.waitReady.Done()

	s := d.State()

	projectName, name, resp := forwardedInstanceResponse(s, r)
	if resp != nil {
		return resp
	}

	// Parse the request before locking and loading the instance, so it is not applied to an outdated copy.
	configRaw := api.InstancePut{}
	err := json.NewDecoder(r.Body).Decode(&configRaw)
	if err != nil {
		return response.BadRequest(err)
	}

	revert := revert.New()
	defer revert.Fail()

	unlock, err := instanceOperationLock(s.ShutdownCtx, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	revert.Add(func() {
		unlock()
	})

	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the ETag
	etag := []any{inst.Architecture(), inst.LocalConfig(), inst.LocalDevices(), inst.IsEphemeral(), inst.Profiles()}
	err = util.EtagCheck(r, etag)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	architecture, err := osarch.ArchitectureId(configRaw.Architecture)
	if err != nil {
		architecture = 0
	}

	var do func(context.Context, *operations.Operation) error
	var opType operationtype.Type
	if configRaw.Restore == "" {
		// Check project limits.
		apiProfiles := make([]api.Profile, 0, len(configRaw.Profiles))
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			profiles, err := cluster.GetProfilesIfEnabled(ctx, tx.Tx(), projectName, configRaw.Profiles)
			if err != nil {
				return err
			}

			profileConfigs, err := cluster.GetConfig(ctx, tx.Tx(), "profile")
			if err != nil {
				return err
			}

			profileDevices, err := cluster.GetDevices(ctx, tx.Tx(), "profile")
			if err != nil {
				return err
			}

			for _, profile := range profiles {
				apiProfile, err := profile.ToAPI(ctx, tx.Tx(), profileConfigs, profileDevices)
				if err != nil {
					return err
				}

				apiProfiles = append(apiProfiles, *apiProfile)
			}

			return limits.AllowInstanceUpdate(ctx, s.GlobalConfig, tx, projectName, name, inst.ID(), configRaw, false)
		})
		if err != nil {
			return response.SmartError(err)
		}

		// Update container configuration
		do = func(ctx context.Context, _ *operations.Operation) error {
			defer unlock()

			args := db.InstanceArgs{
				Architecture: architecture,
				Config:       configRaw.Config,
				Description:  configRaw.Description,
				Devices:      deviceConfig.NewDevices(configRaw.Devices),
				Ephemeral:    configRaw.Ephemeral,
				Profiles:     apiProfiles,
				Project:      projectName,
			}

			err = inst.Update(ctx, args, instance.UpdateActionUser)
			if err != nil {
				return err
			}

			return nil
		}

		opType = operationtype.InstanceUpdate
	} else {
		// A project that does not own its custom volumes has none to restore, so only allow the root disk.
		// This is the rule the storage layer applies, so an unset key counts as inheriting.
		if shared.IsFalseOrEmpty(inst.Project().Config["features.storage.volumes"]) && configRaw.RestoreDiskVolumesMode == api.DiskVolumesModeAllExclusive {
			return response.BadRequest(errors.New("Project does not have features.storage.volumes enabled"))
		}

		// An all-exclusive restore restores the custom volumes attached to the instance.
		if configRaw.RestoreDiskVolumesMode == api.DiskVolumesModeAllExclusive {
			err = instanceCheckAttachedVolumesAccess(r.Context(), s, inst, auth.EntitlementCanEdit)
			if err != nil {
				return response.SmartError(err)
			}
		}

		// Snapshot Restore
		do = func(ctx context.Context, op *operations.Operation) error {
			defer unlock()

			return instanceSnapRestore(ctx, s, projectName, name, configRaw, op)
		}

		opType = operationtype.SnapshotRestore
	}

	args := operations.OperationArgs{
		ProjectName: projectName,
		EntityURL:   api.NewURL().Path(version.APIVersion, "instances", name).Project(projectName),
		Type:        opType,
		Class:       operationtype.OperationClassTask,
		RunHook:     do,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	revert.Success()
	return response.OperationResponse(op)
}

func instanceSnapRestore(ctx context.Context, s *state.State, projectName string, name string, req api.InstancePut, op *operations.Operation) error {
	// normalize snapshot name
	snap := req.Restore
	if !shared.IsSnapshot(snap) {
		snap = name + shared.SnapshotDelimiter + snap
	}

	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return err
	}

	source, err := instance.LoadByProjectAndName(s, projectName, snap)
	if err != nil {
		switch {
		case response.IsNotFoundError(err):
			return api.NewStatusError(http.StatusBadRequest, "Snapshot "+snap+" does not exist")
		default:
			return err
		}
	}

	// Build the instance config that restoring the snapshot would apply, so it can be
	// validated against the project's restrictions and limits below.
	snapProfileNames := make([]string, 0, len(source.Profiles()))
	for _, profile := range source.Profiles() {
		snapProfileNames = append(snapProfileNames, profile.Name)
	}

	// Copy the snapshot's config rather than using it directly, and strip
	// "volatile.attached_volumes": it's set by LXD on the snapshot itself for
	// multi-volume restores and is never present on the live instance, so comparing
	// it as-is would always be rejected as an unexpected volatile key change.
	snapConfigMap := maps.Clone(source.LocalConfig())
	delete(snapConfigMap, "volatile.attached_volumes")

	snapConfig := api.InstancePut{
		Config:   snapConfigMap,
		Devices:  source.LocalDevices().CloneNative(),
		Profiles: snapProfileNames,
	}

	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Check that restoring the snapshot does not violate the project's restrictions
		// or limits. A snapshot can carry config that was permitted when it was taken but
		// is forbidden in the instance's current project (for example low-level keys such
		// as raw.lxc or raw.qemu after the instance was moved into a restricted project).
		// Restoring re-applies the snapshot's config to the instance, so it must be
		// validated the same way a direct instance update is.
		return limits.AllowInstanceUpdate(ctx, s.GlobalConfig, tx, projectName, name, inst.ID(), snapConfig, true)
	})
	if err != nil {
		return err
	}

	// Check the OVN external routes the restore brings back aren't used by another instance.
	// The restore replaces all of the instance's NICs, so none of the current ones is a conflict.
	err = validateOVNExternalRoutes(s, inst, inst.Project(), source.ExpandedDevices(), inst.ExpandedDevices(), true)
	if err != nil {
		return fmt.Errorf("Invalid devices: %w", err)
	}

	// Generate a new `volatile.uuid.generation` to differentiate this instance restored from a snapshot from the original instance.
	source.LocalConfig()["volatile.uuid.generation"] = uuid.New().String()

	err = inst.Restore(ctx, source, req.Stateful, req.RestoreDiskVolumesMode, op)
	if err != nil {
		return err
	}

	return nil
}

// validateOVNExternalRoutes checks that the external routes of the OVN NICs in devices that differ from
// oldDevices aren't used elsewhere. Each NIC is left out of its own overlap check. If allOwnDevices is true,
// all of the instance's current NICs are left out (used when all of them get replaced).
func validateOVNExternalRoutes(s *state.State, inst instance.Instance, p api.Project, devices deviceConfig.Devices, oldDevices deviceConfig.Devices, allOwnDevices bool) error {
	for name, dev := range devices {
		if dev["type"] != "nic" {
			continue
		}

		// A device left as is can't add a conflict.
		if maps.Equal(oldDevices[name], dev) {
			continue
		}

		nicType, err := nictype.NICType(s, p.Name, dev)
		if err != nil || nicType != "ovn" {
			continue
		}

		// Internal routes are installed on the network's router, so they are reserved to the network's own
		// project (or unrestricted projects), as checked by the NIC's validation which is skipped here.
		networkProjectName := project.NetworkProjectFromRecord(&p)
		if shared.IsTrue(p.Config["restricted"]) && p.Name != networkProjectName {
			for _, key := range []string{"ipv4.routes", "ipv6.routes"} {
				if dev[key] != "" {
					return fmt.Errorf("Device validation failed for %q: Cannot use %q in a restricted project on a network from another project", name, key)
				}
			}
		}

		var routes []*net.IPNet
		for _, key := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
			if dev[key] == "" {
				continue
			}

			routes, err = network.SubnetParseAppend(routes, shared.SplitNTrimSpace(dev[key], ",", -1, false)...)
			if err != nil {
				return fmt.Errorf("Device validation failed for %q: %w", name, err)
			}
		}

		if len(routes) == 0 {
			continue
		}

		n, err := network.LoadByName(s, networkProjectName, dev["network"])
		if err != nil {
			return fmt.Errorf("Failed loading network %q: %w", dev["network"], err)
		}

		ovnNet, ok := n.(interface {
			InstanceDevicePortValidateExternalRoutes(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, externalRoutes []*net.IPNet) error
		})
		if !ok {
			continue
		}

		deviceName := name
		if allOwnDevices {
			deviceName = ""
		}

		err = ovnNet.InstanceDevicePortValidateExternalRoutes(p, inst, deviceName, routes)
		if err != nil {
			return fmt.Errorf("Device validation failed for %q: %w", name, err)
		}
	}

	return nil
}
