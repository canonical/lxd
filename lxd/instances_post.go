package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	petname "github.com/dustinkirkland/golang-petname"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/archive"
	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/device/filters"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/placement"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/registry"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	storageDrivers "github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/version"
)

func ensureDownloadedImageFitWithinBudget(ctx context.Context, s *state.State, op *operations.Operation, p api.Project, imgAlias string, source api.InstanceSource, imgType string) (*api.Image, error) {
	var autoUpdate bool
	var err error
	if p.Config["images.auto_update_cached"] != "" {
		autoUpdate = shared.IsTrue(p.Config["images.auto_update_cached"])
	} else {
		autoUpdate = s.GlobalConfig.ImagesAutoUpdateCached()
	}

	var budget int64
	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		budget, err = limits.GetImageSpaceBudget(ctx, s.GlobalConfig, tx, p.Name)
		return err
	})
	if err != nil {
		return nil, err
	}

	// Project to associate image with.
	imgProject := p.Name

	// If "features.images" is disabled for the project, associate the image with the "default" project.
	if shared.IsFalseOrEmpty(p.Config["features.images"]) {
		imgProject = api.ProjectDefaultName
	}

	imgDownloaded, err := ImageDownload(ctx, s, op, &ImageDownloadArgs{
		ImageRegistry:     source.ImageRegistry,
		Secret:            source.Secret,
		Alias:             imgAlias,
		SetCached:         true,
		Type:              imgType,
		AutoUpdate:        autoUpdate,
		Public:            false,
		PreferCached:      true,
		ProjectName:       imgProject,
		Budget:            budget,
		SourceProjectName: source.Project,
	})
	if err != nil {
		return nil, err
	}

	return imgDownloaded, nil
}

func createFromImage(r *http.Request, s *state.State, p api.Project, profiles []api.Profile, img *api.Image, imgAlias string, req *api.InstancesPost) response.Response {
	if s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		devices := deviceConfig.NewDevices(req.Devices)

		args := db.InstanceArgs{
			Project:     p.Name,
			Config:      req.Config,
			Type:        dbType,
			Description: req.Description,
			Devices:     deviceConfig.ApplyDeviceInitialValues(devices, profiles),
			Ephemeral:   req.Ephemeral,
			Name:        req.Name,
			Profiles:    profiles,
		}

		if req.Source.ImageRegistry != "" {
			img, err = ensureDownloadedImageFitWithinBudget(ctx, s, op, p, imgAlias, req.Source, string(req.Type))
			if err != nil {
				return err
			}
		} else if img != nil {
			err := ensureImageIsLocallyAvailable(ctx, s, img, args.Project)
			if err != nil {
				return err
			}
		} else {
			return errors.New("Image not provided for instance creation")
		}

		args.Architecture, err = osarch.ArchitectureId(img.Architecture)
		if err != nil {
			return err
		}

		// Actually create the instance.
		err = instanceCreateFromImage(ctx, s, img, args, op)
		if err != nil {
			return err
		}

		return instanceCreateFinish(ctx, s, req, args, nil, op)
	}

	args := operations.OperationArgs{
		ProjectName: p.Name,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", p.Name),
		Type:        operationtype.InstanceCreate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "instances", req.Name).Project(p.Name).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

func createFromNone(r *http.Request, s *state.State, projectName string, profiles []api.Profile, req *api.InstancesPost) response.Response {
	if s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	devices := deviceConfig.NewDevices(req.Devices)

	args := db.InstanceArgs{
		Project:     projectName,
		Config:      req.Config,
		Type:        dbType,
		Description: req.Description,
		Devices:     deviceConfig.ApplyDeviceInitialValues(devices, profiles),
		Ephemeral:   req.Ephemeral,
		Name:        req.Name,
		Profiles:    profiles,
	}

	if req.Architecture != "" {
		architecture, err := osarch.ArchitectureId(req.Architecture)
		if err != nil {
			return response.InternalError(err)
		}

		args.Architecture = architecture
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		// Actually create the instance.
		_, err := instanceCreateAsEmpty(ctx, s, args, op)
		if err != nil {
			return err
		}

		return instanceCreateFinish(ctx, s, req, args, nil, op)
	}

	opArgs := operations.OperationArgs{
		ProjectName: projectName,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", projectName),
		Type:        operationtype.InstanceCreate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "instances", req.Name).Project(projectName).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, opArgs)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// instanceMigrationSinkResult holds the outputs of prepareInstanceMigrationSink needed by
// callers to construct operations or run the migration directly.
type instanceMigrationSinkResult struct {
	// run performs the actual migration transfer. It must be called exactly once.
	run func(ctx context.Context, op *operations.Operation) error
	// push indicates whether the migration source will push data to us.
	push bool
	// sink provides Metadata() and Connect() for push-mode operation args.
	sink *migrationSink
	// revert must be disarmed by the caller (via Success) once the run function
	// is guaranteed to be invoked. If the caller fails before that point,
	// deferring revert.Fail() ensures proper cleanup.
	revert *revert.Reverter
}

// prepareInstanceMigrationSink sets up a migration sink for receiving an instance via pull or
// push migration. It handles both new-instance creation and refresh of an existing instance.
// The returned result contains a run hook, a reverter, and (for push mode) the sink.
//
// The caller must arrange for result.revert.Fail() on error and result.revert.Success() once
// the run hook is guaranteed to be invoked (e.g. after scheduling the operation).
func prepareInstanceMigrationSink(ctx context.Context, s *state.State, projectName string, profiles []api.Profile, req *api.InstancesPost, clusterMoveSourceName string) (result *instanceMigrationSinkResult, err error) {
	// Validate migration mode.
	if req.Source.Mode != "pull" && req.Source.Mode != "push" {
		return nil, fmt.Errorf("Mode %q not implemented", req.Source.Mode)
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return nil, err
	}

	if dbType != instancetype.Container && dbType != instancetype.VM {
		return nil, fmt.Errorf("Instance type not supported %q", req.Type)
	}

	storagePool, args, err := setupInstanceArgs(s, dbType, projectName, profiles, req)
	if err != nil {
		return nil, fmt.Errorf("Failed setting up instance args: %w", err)
	}

	localDevices := args.Devices.Clone()

	var deferredDevices []string

	// Custom volumes the instance's devices refer to, keyed pool/name. A migration only ever creates or
	// refreshes volumes from this set, so a source cannot make the target touch an unrelated volume.
	attachedVolumes := map[string]struct{}{}

	// The subset whose device is masked below because the volume, or the snapshot the device attaches, is
	// missing here. The source's index header must list each of them, so a volume that will not arrive is
	// reported before any data moves.
	deferredVolumes := map[string]struct{}{}

	// The deferred volumes that do not exist here at all. The transfer is what creates them, so they are
	// what a failed device restoration has to clean up. A volume that only lacks a snapshot stays.
	missingVolumes := map[string]struct{}{}

	// The project the custom volumes live in, empty while no device refers to one.
	var storageProjectName string

	diskVolumesMode := req.Source.DiskVolumesMode
	if diskVolumesMode != "" && diskVolumesMode != api.DiskVolumesModeRoot && diskVolumesMode != api.DiskVolumesModeAllExclusive {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Invalid disk volumes mode %q", diskVolumesMode)
	}

	// A live migration carries the root volume alone, so accepting the mode would report success for
	// volumes that never moved. The source refuses the same combination.
	if req.Source.Live && diskVolumesMode == api.DiskVolumesModeAllExclusive {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Custom volumes cannot travel with a live migration")
	}

	// Cluster moves and live requests never carry custom volumes, so they keep the existing early validation.
	if clusterMoveSourceName == "" && !req.Source.Live {
		storageProjectName, err = project.StorageVolumeProject(s.DB.Cluster, projectName, dbCluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return nil, err
		}

		// A project that does not own its custom volumes has none to receive, so only the root disk can
		// travel. The snapshot, restore and source side migration refuse the mode for the same reason.
		if storageProjectName != projectName && diskVolumesMode == api.DiskVolumesModeAllExclusive {
			return nil, api.StatusErrorf(http.StatusBadRequest, "Project does not have features.storage.volumes enabled")
		}

		// Only all-exclusive mode transfers volumes, so leaving the set empty in the other modes is what
		// makes the target refuse an announcement the request never asked for.
		if diskVolumesMode == api.DiskVolumesModeAllExclusive {
			customVolumeDevices := instancetype.ExpandInstanceDevices(args.Devices.Clone(), profiles).Filter(filters.IsCustomVolumeDisk)
			for devName, dev := range customVolumeDevices {
				attachedVolumes[dev["pool"]+"/"+dev["source"]] = struct{}{}

				// Any effective device, from the instance or a profile, may point at a volume that only
				// exists on the source and so cannot validate yet. Mask those until the transfer has
				// delivered the volume. A profile device is masked by a local override of the same name,
				// which the restoration drops again.
				//
				// Leave the device alone if its pool cannot be loaded so the normal device validation
				// reports the pool problem.
				volPool, err := storagePools.LoadByName(s, dev["pool"])
				if err != nil {
					continue
				}

				volKey := dev["pool"] + "/" + dev["source"]

				_, err = storagePools.VolumeDBGet(volPool, storageProjectName, dev["source"], storageDrivers.VolumeTypeCustom)
				if err != nil && !response.IsNotFoundError(err) {
					return nil, err
				}

				if err != nil {
					missingVolumes[volKey] = struct{}{}
				} else {
					// The parent existing says nothing about a snapshot the device attaches, so that is
					// checked on its own. The transfer is still keyed by the parent, which carries its
					// snapshots with it.
					if dev["source.snapshot"] == "" {
						continue
					}

					_, err = storagePools.VolumeDBGet(volPool, storageProjectName, dev["source"]+shared.SnapshotDelimiter+dev["source.snapshot"], storageDrivers.VolumeTypeCustom)
					if err == nil {
						continue
					}

					if !response.IsNotFoundError(err) {
						return nil, err
					}
				}

				args.Devices[devName] = deviceConfig.Device{"type": "none"}
				deferredDevices = append(deferredDevices, devName)
				deferredVolumes[volKey] = struct{}{}
			}
		}
	}

	var inst instance.Instance
	var instOp *operationlock.InstanceOperation

	// Early check for refresh and cluster same name move to check instance exists.
	if req.Source.Refresh || (clusterMoveSourceName != "" && clusterMoveSourceName == req.Name) {
		inst, err = instance.LoadByProjectAndName(s, projectName, req.Name)
		if err != nil {
			if response.IsNotFoundError(err) && clusterMoveSourceName != "" {
				return nil, errors.New("Cluster move does not allow renaming")
			}

			// The caller only asks for a refresh of an existing instance.
			return nil, err
		}
	}

	// Reject any attempts to refresh a running instance.
	if req.Source.Refresh && inst != nil && inst.IsRunning() {
		return nil, fmt.Errorf("Cannot refresh running instance %q", req.Name)
	}

	rev := revert.New()
	defer func() {
		if err != nil {
			rev.Fail()
		}
	}()

	// Set for a refresh only, as only a refresh has an instance record to restore.
	var beforeTransferStart func() error

	// We keep the ContainerOnly for backward compatibility.
	instanceOnly := req.Source.InstanceOnly || req.Source.ContainerOnly //nolint:staticcheck,unused

	created := inst == nil

	if inst == nil {
		_, err = storagePools.LoadByName(s, storagePool)
		if err != nil {
			return nil, fmt.Errorf("Failed loading storage pool: %w", err)
		}

		api.InstanceCreateConfigKeyPolicy.Apply(args.Config, nil)

		// Create the instance DB record for main instance.
		// Note: At this stage we do not yet know if snapshots are going to be received and so we cannot
		// create their DB records. This will be done if needed in the migrationSink.Do() function called
		// as part of the operation below.
		var cleanup revert.Hook
		inst, instOp, cleanup, err = instance.CreateInternal(ctx, s, *args, true)
		if err != nil {
			return nil, fmt.Errorf("Failed creating instance record: %w", err)
		}

		rev.Add(cleanup)
	} else {
		// For refresh requests, validate and apply target config before migration transfer starts.
		// Skip this during internal cluster move requests, where config update semantics differ.
		if req.Source.Refresh && clusterMoveSourceName == "" {
			// The update below applies the source's record to the instance before any data moves.
			// If the refresh fails before data is written, restore the previous record, as the disks
			// still match it. After that the disks may be partly refreshed, so keep the new record.
			// To achieve this we:
			// 1. Add the restore to its own reverter, and that reverter's fail hook to the migration's.
			// 2. Call success on the restore reverter right before the data transfer starts, so a later
			//    failure no longer restores the record.
			restoreRevert := revert.New()
			restoreRevert.Add(instanceRefreshRestoreHook(inst))
			rev.Add(restoreRevert.Fail)
			beforeTransferStart = func() error {
				restoreRevert.Success()

				return nil
			}

			// The request carries the source's volatile state, which describes the source and not this
			// instance. Keeping the power state of a source that was running would mark a stopped
			// instance as running here, so it would start with the daemon and block a replicator restore.
			// The idmap keys belong to the target as well, so this uses the same policy the client
			// applies to its own refresh requests.
			if args.Config == nil {
				args.Config = map[string]string{}
			}

			api.InstanceRefreshConfigKeyPolicy.Apply(args.Config, inst.LocalConfig())

			err = inst.Update(ctx, *args, instance.UpdateActionUserRefresh)
			if err != nil {
				return nil, fmt.Errorf("Failed applying refresh target instance config: %w", err)
			}
		}

		instOp, err = inst.LockExclusive()
		if err != nil {
			return nil, fmt.Errorf("Failed getting exclusive access to instance: %w", err)
		}
	}

	rev.Add(func() { instOp.Done(err) })

	push := false
	var dialer *websocket.Dialer

	if req.Source.Mode == "push" {
		push = true
	} else {
		// bulk is passed as true here since this single dialer is shared across all
		// migration connections (control/fs/state) for this sink; the extra buffer
		// memory on the non-bulk connections is negligible given there are only a
		// handful of connections per migration operation.
		dialer, err = setupWebsocketDialer(req.Source.Certificate, true)
		if err != nil {
			return nil, fmt.Errorf("Failed setting up websocket dialer for migration sink connections: %w", err)
		}
	}

	migrationArgs := migrationSinkArgs{
		url:                   req.Source.Operation,
		dialer:                dialer,
		instance:              inst,
		secrets:               req.Source.Websockets,
		push:                  push,
		live:                  req.Source.Live,
		instanceOnly:          instanceOnly,
		clusterMoveSourceName: clusterMoveSourceName,
		refresh:               req.Source.Refresh,
		beforeTransferStart:   beforeTransferStart,
		attachedVolumes:       attachedVolumes,
		deferredVolumes:       deferredVolumes,
	}

	sink, err := newMigrationSink(&migrationArgs)
	if err != nil {
		return nil, fmt.Errorf("Failed creating migration sink: %w", err)
	}

	// Copy reverter so far so we can use it inside run after this function has finished.
	runRevert := rev.Clone()

	run := func(ctx context.Context, op *operations.Operation) error {
		defer runRevert.Fail()

		// And finally run the migration.
		err = sink.Do(ctx, instOp, op)
		if err != nil {
			// A refresh that fails after the data transfer started keeps the source's record, so say so.
			if beforeTransferStart != nil && errors.Is(err, instance.ErrMigrationTransferStarted) {
				err = fmt.Errorf("Instance configuration was not restored because its disks may be partly refreshed: %w", err)
			}

			err = fmt.Errorf("Error transferring instance data: %w", err)
			instOp.Done(err) // Complete operation that was created earlier, to release lock.

			return err
		}

		// The lock is released first because restoring the devices goes through an instance update, which
		// takes an instance operation of its own and would wait on this one.
		instOp.Done(nil) // Complete operation that was created earlier, to release lock.

		// Nothing else removes the volumes the transfer created: the migration disarmed their own revert
		// hooks on success, and the masked devices mean an all-exclusive delete would not find them. The
		// instance goes first because its restored devices reference them.
		discardReceived := func() {
			// A migration that deferred nothing created no volume here.
			if len(deferredVolumes) == 0 {
				return
			}

			// A refresh keeps its instance, and the revert restores the devices it had. Without this a
			// create would also leave behind an instance whose devices point at nothing, and its root
			// volume would then block the retry.
			if created {
				_ = inst.Delete(context.Background(), true, api.DiskVolumesModeRoot, nil)
			}

			for volKey := range missingVolumes {
				poolName, volName, _ := strings.Cut(volKey, "/")

				volPool, poolErr := storagePools.LoadByName(s, poolName)
				if poolErr != nil {
					logger.Warn("Failed loading storage pool to remove received custom volume", logger.Ctx{"pool": poolName, "volume": volName, "err": poolErr})
					continue
				}

				delErr := volPool.DeleteCustomVolume(context.Background(), storageProjectName, volName, nil)
				if delErr != nil {
					logger.Warn("Failed removing received custom volume", logger.Ctx{"pool": poolName, "volume": volName, "err": delErr})
				}
			}
		}

		// The transfer has delivered every volume it will deliver, so validation of the real devices can run
		// now. A volume that is still missing was not exclusive on the source and has to exist on the target
		// beforehand.
		if len(deferredDevices) > 0 {
			// Reload the instance, as its devices may have changed while the lock was released. The reloaded
			// instance also carries the volatile keys the transfer set, such as volatile.last_state.idmap.
			var reloadedInst instance.Instance
			reloadedInst, err = instance.LoadByProjectAndName(s, inst.Project().Name, inst.Name())
			if err != nil {
				discardReceived()

				return fmt.Errorf("Failed loading instance: %w", err)
			}

			// Another instance created under the same name while the lock was released must not get the devices.
			// The instance this migration created is gone then, so only the received volumes are discarded.
			if reloadedInst.ID() != inst.ID() {
				created = false
				discardReceived()

				return api.StatusErrorf(http.StatusConflict, "Instance %q in project %q was replaced during the migration", inst.Name(), inst.Project().Name)
			}

			inst = reloadedInst

			devices := inst.LocalDevices().Clone()

			for _, devName := range deferredDevices {
				// Dropping the local key lets a profile device resurface.
				delete(devices, devName)

				localDevice, found := localDevices[devName]
				if found {
					devices[devName] = localDevice
				}
			}

			updateArgs := db.InstanceArgs{
				Architecture: inst.Architecture(),
				Config:       inst.LocalConfig(),
				Description:  inst.Description(),
				Devices:      devices,
				Ephemeral:    inst.IsEphemeral(),
				Profiles:     inst.Profiles(),
				Project:      inst.Project().Name,
				Type:         inst.Type(),
			}

			err = inst.Update(ctx, updateArgs, instance.UpdateActionUserRefresh)
			if err != nil {
				discardReceived()

				return fmt.Errorf("Failed restoring custom volume devices: %w", err)
			}
		}

		// Start up the instance if requested by the client.
		if req != nil && req.Start {
			err := inst.Start(ctx, false, op)
			if err != nil {
				discardReceived()

				return fmt.Errorf("Failed starting instance %q: %w", inst.Name(), err)
			}
		}

		runRevert.Success()
		return nil
	}

	return &instanceMigrationSinkResult{
		run:    run,
		push:   push,
		sink:   sink,
		revert: rev,
	}, nil
}

func createFromMigration(r *http.Request, s *state.State, projectName string, profiles []api.Profile, req *api.InstancesPost, isClusterNotification bool) response.Response {
	requestor, err := request.GetRequestor(r.Context())
	if err == nil {
		if requestor.Protocol == "" {
			return response.SmartError(errors.New("Failed checking request origin: Protocol not set in request context"))
		}

		// If the protocol is not [request.ProtocolCluster] (e.g. not an internal request) and the node has been
		// evacuated, reject the request.
		if s.DB.Cluster.LocalNodeIsEvacuated() && requestor.Protocol != request.ProtocolCluster {
			return response.Forbidden(errors.New("Cluster member is evacuated"))
		}
	}

	// Decide if this is an internal cluster move request.
	var clusterMoveSourceName string
	if isClusterNotification && req.Source.Source != "" {
		clusterMoveSourceName = req.Source.Source
	}

	result, err := prepareInstanceMigrationSink(r.Context(), s, projectName, profiles, req, clusterMoveSourceName)
	if err != nil {
		return response.SmartError(err)
	}

	defer result.revert.Fail()

	opArgs := operations.OperationArgs{
		ProjectName: projectName,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", projectName),
		Type:        operationtype.InstanceCreate,
		RunHook:     result.run,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "instances", req.Name).Project(projectName).String(),
		},
	}

	if result.push {
		opArgs.Class = operationtype.OperationClassWebsocket
		opArgs.Metadata = result.sink.Metadata()
		opArgs.ConnectHook = result.sink.Connect
	} else {
		opArgs.Class = operationtype.OperationClassTask
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, opArgs)
	if err != nil {
		return response.InternalError(err)
	}

	result.revert.Success()
	return response.OperationResponse(op)
}

// createFromConversion receives the root disk (container FS or VM block volume) from the client and creates an
// instance from it. Conversion options also allow the uploaded image to be converted into a raw format.
func createFromConversion(r *http.Request, s *state.State, projectName string, profiles []api.Profile, req *api.InstancesPost) response.Response {
	if s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	// Validate migration mode.
	if req.Source.Mode != "push" {
		return response.NotImplemented(fmt.Errorf("Mode %q not implemented", req.Source.Mode))
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	// Only virtual machines support additional conversion options.
	if dbType != instancetype.VM && len(req.Source.ConversionOptions) > 0 {
		return response.BadRequest(fmt.Errorf("Conversion options can only be used with virtual machines. Instance type %q does not support conversion options", req.Type))
	}

	// Validate conversion options.
	for _, opt := range req.Source.ConversionOptions {
		if !slices.Contains([]string{"format", "virtio"}, opt) {
			return response.BadRequest(fmt.Errorf("Invalid conversion option %q", opt))
		}
	}

	storagePool, args, err := setupInstanceArgs(s, dbType, projectName, profiles, req)
	if err != nil {
		return response.SmartError(err)
	}

	revert := revert.New()
	defer revert.Fail()

	_, err = storagePools.LoadByName(s, storagePool)
	if err != nil {
		return response.InternalError(err)
	}

	// Create the instance DB record for main instance.
	inst, instOp, cleanup, err := instance.CreateInternal(r.Context(), s, *args, true)
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed creating instance record: %w", err))
	}

	revert.Add(cleanup)

	revert.Add(func() { instOp.Done(err) })

	conversionArgs := conversionSinkArgs{
		url:               req.Source.Operation,
		secrets:           req.Source.Websockets,
		sourceDiskSize:    req.Source.SourceDiskSize,
		conversionOptions: req.Source.ConversionOptions,
		instance:          inst,
	}

	sink, err := newConversionSink(&conversionArgs)
	if err != nil {
		return response.InternalError(err)
	}

	// Copy reverter so far so we can use it inside run after this function has finished.
	runRevert := revert.Clone()

	run := func(ctx context.Context, op *operations.Operation) error {
		defer runRevert.Fail()

		// And finally run the migration.
		err = sink.Do(s, instOp, op)
		if err != nil {
			err = fmt.Errorf("Error transferring instance data: %w", err)
			instOp.Done(err) // Complete operation that was created earlier, to release lock.

			return err
		}

		instOp.Done(nil) // Complete operation that was created earlier, to release lock.
		runRevert.Success()
		return nil
	}

	metadata := sink.Metadata()
	metadata[api.MetadataEntityURL] = api.NewURL().Path(version.APIVersion, "instances", req.Name).Project(projectName).String()
	opArgs := operations.OperationArgs{
		ProjectName: projectName,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", projectName),
		Type:        operationtype.InstanceCreate,
		Class:       operationtype.OperationClassWebsocket,
		Metadata:    metadata,
		RunHook:     run,
		ConnectHook: sink.Connect,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, opArgs)
	if err != nil {
		return response.InternalError(err)
	}

	revert.Success()
	return response.OperationResponse(op)
}

func createFromCopy(r *http.Request, s *state.State, projectName string, profiles []api.Profile, req *api.InstancesPost, targetMemberInfo *db.NodeInfo) response.Response {
	if s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	if req.Source.Source == "" {
		return response.BadRequest(errors.New("Must specify a source instance"))
	}

	sourceProject := req.Source.Project
	if sourceProject == "" {
		sourceProject = projectName
	}

	targetProject := projectName

	source, err := instance.LoadByProjectAndName(s, sourceProject, req.Source.Source)
	if err != nil {
		return response.SmartError(err)
	}

	// For cross-project copies, validate that the instance and its snapshots satisfy the target
	// project's restrictions before starting the copy operation. This check must run before any
	// cluster-redirect early returns so that cross-cluster copies are also covered.
	if sourceProject != targetProject {
		profileNames := make([]string, 0, len(profiles))
		for _, p := range profiles {
			profileNames = append(profileNames, p.Name)
		}

		// Resolve the effective target root disk device the same way instanceCreateAsCopy
		// does: expand the request's devices with the target project's profiles. This
		// yields the root disk device key that each snapshot's root disk will be aligned
		// to (adjustSnapRootDiskPool), and the pool that the snapshots will actually be
		// created on.
		targetDevices := instancetype.ExpandInstanceDevices(deviceConfig.NewDevices(req.Devices), profiles)
		rootDevKey, rootDev, err := api.GetRootDiskDevice(targetDevices.CloneNative())
		if err != nil && !errors.Is(err, api.ErrNoRootDisk) {
			// The only other error is ErrMultipleRootDisks, a client/config error.
			return response.BadRequest(err)
		}

		targetPool := rootDev["pool"]

		// If no pool is set on the resolved root disk (neither the request nor the
		// profiles specify one), fall back to the same single-pool resolution the copy
		// relies on.
		if targetPool == "" {
			targetPool, _, _, _, err = instanceFindStoragePool(s, targetProject, req)
			if err != nil {
				return response.SmartError(err)
			}
		}

		// When neither the request nor the profiles define a root disk, the create path
		// injects one with a generated name (see setupInstanceArgs). Mirror that name
		// selection so snapshots are aligned to the same key rather than an empty device
		// name.
		if rootDevKey == "" {
			rootDevKey = freeRootDiskDeviceName(deviceConfig.NewDevices(req.Devices))
		}

		// We keep the ContainerOnly for backward compatibility.
		copyInstanceOnly := req.Source.InstanceOnly || req.Source.ContainerOnly //nolint:staticcheck,unused
		err = checkTargetProjectRestrictions(r.Context(), s, source, targetProject, sourceProject, req.Name, req.Config, req.Devices, profileNames, copyInstanceOnly, req.Source.OverrideSnapshotProfiles, rootDevKey, targetPool)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// When clustered, use the node name, otherwise use the hostname.
	if s.ServerClustered {
		serverName := s.ServerName

		if serverName != source.Location() {
			// Check if we are copying the instance from a different or remote pool.
			_, rootDevice, _ := api.GetRootDiskDevice(source.ExpandedDevices().CloneNative())
			sourcePoolName := rootDevice["pool"]

			destPoolName, _, _, _, err := instanceFindStoragePool(s, targetProject, req)
			if err != nil {
				return response.SmartError(err)
			}

			if sourcePoolName != destPoolName {
				// Redirect to migration
				return clusterCopyContainerInternal(r, s, source, projectName, profiles, req)
			}

			pool, err := storagePools.LoadByName(s, sourcePoolName)
			if err != nil {
				return response.SmartError(fmt.Errorf("Failed loading pool %q of instance %q: %w", sourcePoolName, source.Name(), err))
			}

			// 1) If a remote driver does not support optimized volume copy on the storage array, this means
			// LXD mounts both the source and target volume and copies the contents from one volume to the other.
			// In case the instance is running and the volume is mounted on the source, the target LXD cannot
			// also mount the source volume so the copy always has to be performed on the source LXD.
			// 2) If we use a remote driver which supports optimized copy of volumes,
			// we don't want to use the migration protocol but instead rely on the standard instance copy
			// as it's cheaper to perform the copy on the storage array directly without performing migration.
			if !pool.Driver().Info().Remote {
				// Redirect to migration
				return clusterCopyContainerInternal(r, s, source, projectName, profiles, req)
			}
		}
	}

	// The following must always run on the source LXD.
	// This ensures that if the instance is running, its filesystem can be frozen before performing the copy.

	if req.Stateful {
		sourceName, _, _ := api.GetParentAndSnapshotName(source.Name())
		if sourceName != req.Name {
			return response.BadRequest(fmt.Errorf("Instance name cannot be changed during stateful copy (%q to %q)", sourceName, req.Name))
		}
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	// If type isn't specified, match the source type.
	if req.Type == "" {
		dbType = source.Type()
	}

	if dbType != instancetype.Any && dbType != source.Type() {
		return response.BadRequest(errors.New("Instance type should not be specified or should match source type"))
	}

	args := db.InstanceArgs{
		Project:      targetProject,
		Architecture: source.Architecture(),
		BaseImage:    req.Source.BaseImage,
		Config:       req.Config,
		Type:         source.Type(),
		Description:  req.Description,
		Devices:      deviceConfig.NewDevices(req.Devices),
		Ephemeral:    req.Ephemeral,
		Name:         req.Name,
		Profiles:     profiles,
		Stateful:     req.Stateful,
	}

	// Define client here to allow reuse.
	var targetClient lxd.InstanceServer

	moveInstToTarget := func(ctx context.Context, target string) error {
		// Safety checks.
		if targetMemberInfo == nil {
			return fmt.Errorf("Target information is missing to move instance %q", req.Name)
		}

		if targetClient == nil {
			targetClient, err = cluster.Connect(ctx, targetMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), false)
			if err != nil {
				return fmt.Errorf("Failed connecting to member %q: %w", targetMemberInfo.Name, err)
			}
		}

		targetClient = targetClient.UseTarget(target)

		op, err := targetClient.MigrateInstance(req.Name, api.InstancePost{
			// We don't have to handle live migration as the instance is always stopped.
			Migration: true,
		})
		if err != nil {
			return err
		}

		return op.Wait()
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		revert := revert.New()
		defer revert.Fail()

		if s.ServerClustered && targetMemberInfo != nil && targetMemberInfo.Name != s.ServerName {
			// Move the instance to the source member in case of refresh.
			// At this stage we only handle instances on remote storage.
			// An instance creation (refresh) with a running source instance always requires both the source and target instance to be on the same member.
			// If the source is running, this ensures it can be frozen accordingly.
			if req.Source.Refresh {
				logger.Debug("Migrate instance to local source before copy", logger.Ctx{"local": s.ServerName, "target": targetMemberInfo.Name, "targetAddress": targetMemberInfo.Address})
				err = moveInstToTarget(ctx, s.ServerName)
				if err != nil {
					return err
				}

				// Move the instance back to its target in case of failure during copy.
				revert.Add(func() {
					logger.Debug("Migrate instance back to target after failed copy", logger.Ctx{"local": s.ServerName, "target": targetMemberInfo.Name, "targetAddress": targetMemberInfo.Address})
					_ = moveInstToTarget(ctx, targetMemberInfo.Name)
				})
			}
		}

		// Actually create the instance.
		targetInst, err := instanceCreateAsCopy(ctx, s, instanceCreateAsCopyOpts{
			sourceInstance: source,
			targetInstance: args,
			// We keep the ContainerOnly for backward compatibility.
			instanceOnly:             req.Source.InstanceOnly || req.Source.ContainerOnly, //nolint:staticcheck,unused
			refresh:                  req.Source.Refresh,
			applyTemplateTrigger:     true,
			allowInconsistent:        req.Source.AllowInconsistent,
			overrideSnapshotProfiles: req.Source.OverrideSnapshotProfiles,
		}, op)
		if err != nil {
			return err
		}

		revert.Success()

		// Move the instance in case it's not yet at its requested target.
		if s.ServerClustered && targetMemberInfo != nil && targetInst.Location() != targetMemberInfo.Name {
			logger.Debug("Migrate instance to final target after copy", logger.Ctx{"local": s.ServerName, "target": targetMemberInfo.Name, "targetAddress": targetMemberInfo.Address})

			// At this stage we move the entire instance with all of its snapshots.
			// In case the actual copy operation was requested with InstanceOnly=true, the copied instance doesn't have snapshots.
			err = moveInstToTarget(ctx, targetMemberInfo.Name)
			if err != nil {
				return err
			}
		}

		return instanceCreateFinish(ctx, s, req, args, targetClient, op)
	}

	var opType operationtype.Type
	var entityURL *api.URL
	if shared.IsSnapshot(req.Source.Source) {
		opType = operationtype.SnapshotCopy
		cName, sName, _ := api.GetParentAndSnapshotName(req.Source.Source)
		snapshotURL := api.NewURL().Path(version.APIVersion, "instances", cName, "snapshots", sName).Project(req.Source.Project)
		entityURL = snapshotURL
	} else {
		opType = operationtype.InstanceCopy
		instanceURL := api.NewURL().Path(version.APIVersion, "instances", req.Source.Source).Project(req.Source.Project)
		entityURL = instanceURL
	}

	opArgs := operations.OperationArgs{
		ProjectName: targetProject,
		EntityURL:   entityURL,
		Type:        opType,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "instances", req.Name).Project(projectName).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, opArgs)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

func createFromBackup(s *state.State, r *http.Request, projectName string, data io.Reader, pool string, instanceName string, devices map[string]map[string]string) response.Response {
	revert := revert.New()
	defer revert.Fail()

	backupsPath := s.BackupsStoragePath(projectName)

	// Create temporary file to store uploaded backup data.
	backupFile, err := os.CreateTemp(backupsPath, backup.WorkingDirPrefix+"_")
	if err != nil {
		return response.InternalError(err)
	}

	defer func() { _ = os.Remove(backupFile.Name()) }()
	revert.Add(func() { _ = backupFile.Close() })

	// Stream uploaded backup data into temporary file.
	uploadRes, err := reserveUploadSpace(r.Context(), s, projectName, pool)
	if err != nil {
		return response.SmartError(err)
	}

	revert.Add(uploadRes.Release)

	written, err := io.Copy(shared.NewQuotaWriter(backupFile, uploadRes.Budget()), data)
	if err != nil {
		return response.InternalError(err)
	}

	// Detect squashfs compression and convert to tarball.
	_, err = backupFile.Seek(0, io.SeekStart)
	if err != nil {
		return response.InternalError(err)
	}

	_, algo, decomArgs, err := shared.DetectCompressionFile(backupFile)
	if err != nil {
		return response.InternalError(err)
	}

	if algo == ".squashfs" {
		// Pass the temporary file as program argument to the decompression command.
		decomArgs := append(decomArgs, backupFile.Name())

		// Create temporary file to store the decompressed tarball in.
		tarFile, err := os.CreateTemp(backupsPath, backup.WorkingDirPrefix+"_decompress_")
		if err != nil {
			return response.InternalError(err)
		}

		defer func() { _ = os.Remove(tarFile.Name()) }()

		// Decompress to tarFile temporary file, bounded by the remaining upload budget while
		// backupFile is still on disk.
		decomBudget := uploadRes.Budget()
		if decomBudget >= 0 {
			decomBudget = max(decomBudget-written, 0)
		}

		err = archive.DecompressFile(s, decomArgs[0], decomArgs[1:], backupFile.Name(), tarFile, decomBudget)
		if err != nil {
			return response.InternalError(err)
		}

		// We don't need the original squashfs file anymore.
		_ = backupFile.Close()
		_ = os.Remove(backupFile.Name())

		// Replace the backup file handle with the handle to the tar file.
		backupFile = tarFile

		tarInfo, statErr := tarFile.Stat()
		if statErr == nil {
			uploadRes.Shrink(tarInfo.Size())
		}
	} else {
		uploadRes.Shrink(written)
	}

	// Parse the backup information.
	_, err = backupFile.Seek(0, io.SeekStart)
	if err != nil {
		return response.InternalError(err)
	}

	logger.Debug("Reading backup file info")
	bInfo, err := backup.GetInfo(s, backupFile)
	if err != nil {
		return response.BadRequest(err)
	}

	if bInfo.Config == nil {
		return response.BadRequest(errors.New("Backup config is missing"))
	}

	if bInfo.Config.Instance == nil {
		return response.BadRequest(errors.New("Instance definition in backup config is missing"))
	}

	// Initialise the devices maps.
	if bInfo.Config.Instance.Devices == nil {
		bInfo.Config.Instance.Devices = make(map[string]map[string]string, 0)
	}

	if bInfo.Config.Instance.ExpandedDevices == nil {
		bInfo.Config.Instance.ExpandedDevices = make(map[string]map[string]string, 0)
	}

	// An all-exclusive delete or restore of an instance snapshot acts on the custom volume snapshots its
	// "volatile.attached_volumes" names. The backup config is written by the caller, so the key is not imported.
	delete(bInfo.Config.Instance.Config, "volatile.attached_volumes")
	for _, snapshot := range bInfo.Config.Snapshots {
		if snapshot != nil {
			delete(snapshot.Config, "volatile.attached_volumes")
		}
	}

	// Apply device overrides.
	// Ensure this is performed before checking permissions.
	// Do this before calling internalImportRootDevicePopulate (later in internalImportFromBackup) so that device overrides are taken into account.
	resultingDevices, err := shared.ApplyDeviceOverrides(bInfo.Config.Instance.Devices, bInfo.Config.Instance.ExpandedDevices, devices)
	if err != nil {
		return response.BadRequest(err)
	}

	bInfo.Config.Instance.Devices = resultingDevices
	bInfo.Project = projectName

	// Override pool.
	if pool != "" {
		bInfo.Pool = pool
	}

	rootVol, err := bInfo.Config.RootVolume()
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed getting the root volume: %w", err))
	}

	// Override instance name.
	// The instance name in the backup config must also be updated as it is used to identify the root
	// volume in the backup config.
	if instanceName != "" {
		bInfo.Name = instanceName
		bInfo.Config.Instance.Name = instanceName
		rootVol.Name = instanceName
	}

	// Override the volume's UUID.
	// Normally a volume (and its snapshots) gets a new UUID if their config doesn't already have
	// a `volatile.uuid` field during creation of the volume's record in the DB.
	// When importing a backup we have to ensure to not pass the backup volume's UUID when
	// calling the actual backend functions for the target volume that perform some preliminary validation checks.
	if rootVol.Config == nil {
		rootVol.Config = make(map[string]string)
	}

	rootVol.Config["volatile.uuid"] = uuid.New().String()

	// Check project permissions.
	var restrictions *limits.ProjectInfo
	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		restrictions, err = limits.FetchProject(ctx, tx, projectName, true)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	req := api.InstancesPost{
		InstancePut: bInfo.Config.Instance.Writable(),
		Name:        bInfo.Name,
		Source:      api.InstanceSource{}, // Only relevant for "copy" or "migration", but may not be nil.
		Type:        api.InstanceType(bInfo.Config.Instance.Type),
	}

	// Check restrictions/limits if defined on project.
	if restrictions != nil {
		err = limits.AllowInstanceCreation(s.GlobalConfig, *restrictions, req)
		if err != nil {
			return response.SmartError(err)
		}

		// Verify snapshot creation is permitted before iterating over individual snapshots.
		if len(bInfo.Config.Snapshots) > 0 {
			err = limits.AllowSnapshotCreation(&restrictions.Project)
			if err != nil {
				return response.SmartError(err)
			}
		}

		for i, snapshot := range bInfo.Config.Snapshots {
			if snapshot == nil {
				return response.SmartError(fmt.Errorf("Nil instance snapshot definition found at index %d", i))
			}

			snapshotReq := api.InstancesPost{
				Architecture: snapshot.Architecture,
				Config:       snapshot.Config,
				Devices:      snapshot.Devices,
				Ephemeral:    snapshot.Ephemeral,
				Profiles:     snapshot.Profiles,
				Stateful:     snapshot.Stateful,
				Name:         bInfo.Name + "/" + snapshot.Name,
				Source:       api.InstanceSource{}, // Only relevant for "copy" or "migration", but may not be nil.
				Type:         api.InstanceType(bInfo.Config.Instance.Type),
			}

			err = limits.AllowInstanceCreation(s.GlobalConfig, *restrictions, snapshotReq)
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Override the volume snapshot's UUID.
	for i, snapshot := range rootVol.Snapshots {
		if snapshot == nil {
			return response.SmartError(fmt.Errorf("Nil root volume snapshot definition found at index %d", i))
		}

		if snapshot.Config == nil {
			snapshot.Config = make(map[string]string)
		}

		snapshot.Config["volatile.uuid"] = uuid.New().String()
	}

	logger.Debug("Backup file info loaded", logger.Ctx{
		"type":      bInfo.Type,
		"name":      bInfo.Name,
		"project":   bInfo.Project,
		"backend":   bInfo.Backend,
		"pool":      bInfo.Pool,
		"optimized": *bInfo.OptimizedStorage,
		"snapshots": bInfo.Snapshots,
	})

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Check storage pool exists.
		_, _, _, err = tx.GetStoragePoolInAnyState(ctx, bInfo.Pool)

		return err
	})
	if response.IsNotFoundError(err) {
		// The storage pool doesn't exist. If backup is in binary format (so we cannot alter
		// the backup.yaml) or the pool has been specified directly from the user restoring
		// the backup then we cannot proceed so return an error.
		if *bInfo.OptimizedStorage || pool != "" {
			return response.InternalError(fmt.Errorf("Storage pool not found: %w", err))
		}

		var profile *api.Profile

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Otherwise try and restore to the project's default profile pool.
			_, profile, err = tx.GetProfile(ctx, bInfo.Project, "default")

			return err
		})
		if err != nil {
			return response.InternalError(fmt.Errorf("Failed getting default profile: %w", err))
		}

		_, v, err := api.GetRootDiskDevice(profile.Devices)
		if err != nil {
			return response.InternalError(fmt.Errorf("Failed getting root disk device: %w", err))
		}

		// Use the default-profile's root pool.
		bInfo.Pool = v["pool"]
	} else if err != nil {
		return response.InternalError(err)
	}

	// Check that the instance name is not already in use before touching storage.
	err = checkInstanceNameAvailable(r.Context(), s, bInfo.Project, bInfo.Name)
	if err != nil {
		return response.SmartError(err)
	}

	// Ensure the backup's config included in the index reflects the current state.
	// It is used later to create the actual backup's config.
	err = backup.UpdateInstanceConfigInPlace(s.DB.Cluster, bInfo)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed updating backup index file in place: %w", err))
	}

	// Copy reverter so far so we can use it inside run after this function has finished.
	runRevert := revert.Clone()

	run := func(ctx context.Context, op *operations.Operation) error {
		defer uploadRes.Release()
		defer func() { _ = backupFile.Close() }()
		defer runRevert.Fail()

		pool, err := storagePools.LoadByName(s, bInfo.Pool)
		if err != nil {
			return err
		}

		// Check if the backup is optimized that the source pool driver matches the target pool driver.
		if *bInfo.OptimizedStorage && pool.Driver().Info().Name != bInfo.Backend {
			return fmt.Errorf("Optimized backup storage driver %q differs from the target storage pool driver %q", bInfo.Backend, pool.Driver().Info().Name)
		}

		// The volume is unpacked before the instance is created in the database, so serialize imports
		// under the same name until the instance exists, and check the name again once holding the lock.
		unlock, err := instanceOperationLock(ctx, bInfo.Project, bInfo.Name)
		if err != nil {
			return err
		}

		defer unlock()

		err = checkInstanceNameAvailable(ctx, s, bInfo.Project, bInfo.Name)
		if err != nil {
			return err
		}

		// Dump tarball to storage. Because the backup file is unpacked and restored onto the storage
		// device before the instance is created in the database it is necessary to return two functions;
		// a post hook that can be run once the instance has been created in the database to run any
		// storage layer finalisations, and a revert hook that can be run if the instance database load
		// process fails that will remove anything created thus far.
		postHook, revertHook, err := pool.CreateInstanceFromBackup(*bInfo, backupFile, nil)
		if err != nil {
			return fmt.Errorf("Create instance from backup: %w", err)
		}

		runRevert.Add(revertHook)

		err = internalImportFromBackup(ctx, s, bInfo, instanceName != "")
		if err != nil {
			return fmt.Errorf("Failed importing backup: %w", err)
		}

		inst, err := instance.LoadByProjectAndName(s, bInfo.Project, bInfo.Name)
		if err != nil {
			return fmt.Errorf("Failed loading instance: %w", err)
		}

		// Clean up created instance if the post hook fails below.
		runRevert.Add(func() { _ = inst.Delete(ctx, true, "", op) })

		// Run the storage post hook to perform any final actions now that the instance has been created
		// in the database (this normally includes unmounting volumes that were mounted).
		// This also writes the backup config to disk.
		if postHook != nil {
			err = postHook(inst)
			if err != nil {
				return fmt.Errorf("Post hook failed: %w", err)
			}
		}

		// The backup contains the metadata images of the exported instance, whose bitmaps record
		// neither the writes to the imported volumes nor their snapshots.
		err = inst.RemoveAllMetadataImages()
		if err != nil {
			return fmt.Errorf("Failed removing metadata images: %w", err)
		}

		runRevert.Success()

		return instanceCreateFinish(ctx, s, &req, db.InstanceArgs{Name: bInfo.Name, Project: bInfo.Project}, nil, op)
	}

	args := operations.OperationArgs{
		ProjectName: bInfo.Project,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", bInfo.Project),
		Type:        operationtype.BackupRestore,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "instances", bInfo.Name).Project(bInfo.Project).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	revert.Success()
	return response.OperationResponse(op)
}

// checkInstanceNameAvailable returns a conflict error if an instance with the given name exists in the project.
func checkInstanceNameAvailable(ctx context.Context, s *state.State, projectName string, instanceName string) error {
	return s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		existingID, err := tx.GetInstanceID(ctx, projectName, instanceName)
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return fmt.Errorf("Failed checking for existing instance: %w", err)
		} else if existingID > 0 {
			return api.StatusErrorf(http.StatusConflict, "Instance %q already exists", instanceName)
		}

		return nil
	})
}

// instanceProfilesFromNames loads the named profiles used by the given project and returns them as
// API structs in the same order as the input names. If the project does not have "features.profiles"
// enabled, the profiles are loaded from the default project. It is intended to be called inside a
// cluster transaction.
func instanceProfilesFromNames(ctx context.Context, tx *db.ClusterTx, projectName string, names []string) ([]api.Profile, error) {
	if len(names) == 0 {
		return []api.Profile{}, nil
	}

	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			return nil, api.StatusErrorf(http.StatusBadRequest, "Duplicate profile found in request")
		}

		seen[name] = true
	}

	// A project without "features.profiles" uses the profiles of the default project.
	hasProfiles, err := dbCluster.ProjectHasProfiles(ctx, tx.Tx(), projectName)
	if err != nil {
		return nil, fmt.Errorf("Failed checking if project %q has its own profiles: %w", projectName, err)
	}

	if !hasProfiles {
		projectName = api.ProjectDefaultName
	}

	// Load all profiles of the project rather than building a query from the client provided list.
	dbProfiles, err := dbCluster.GetProfiles(ctx, tx.Tx(), dbCluster.ProfileFilter{Project: &projectName})
	if err != nil {
		return nil, err
	}

	dbProfileConfigs, err := dbCluster.GetConfig(ctx, tx.Tx(), "profile")
	if err != nil {
		return nil, err
	}

	dbProfileDevices, err := dbCluster.GetDevices(ctx, tx.Tx(), "profile")
	if err != nil {
		return nil, err
	}

	profilesByName := make(map[string]dbCluster.Profile, len(dbProfiles))
	for _, p := range dbProfiles {
		profilesByName[p.Name] = p
	}

	profiles := make([]api.Profile, 0, len(names))
	for _, name := range names {
		profile, found := profilesByName[name]
		if !found {
			return nil, fmt.Errorf("Profile %q not found in project %q", name, projectName)
		}

		apiProfile, err := profile.ToAPI(ctx, tx.Tx(), dbProfileConfigs, dbProfileDevices)
		if err != nil {
			return nil, err
		}

		profiles = append(profiles, *apiProfile)
	}

	return profiles, nil
}

// freeRootDiskDeviceName returns a name for an injected root disk device that does not
// collide with an existing device in devices, trying "root" first and then "root0",
// "root1" and so on.
func freeRootDiskDeviceName(devices deviceConfig.Devices) string {
	name := "root"
	for i := range 100 {
		if devices[name] == nil {
			break
		}

		name = "root" + strconv.Itoa(i)
	}

	return name
}

// setupInstanceArgs sets the database instance arguments and determines the storage pool to use.
func setupInstanceArgs(s *state.State, instType instancetype.Type, projectName string, profiles []api.Profile, req *api.InstancesPost) (storagePool string, instArgs *db.InstanceArgs, err error) {
	// Parse the architecture name
	architecture, err := osarch.ArchitectureId(req.Architecture)
	if err != nil {
		return "", nil, api.StatusErrorf(http.StatusBadRequest, "%w", err)
	}

	// Prepare the instance creation request.
	args := db.InstanceArgs{
		Project:      projectName,
		Architecture: architecture,
		BaseImage:    req.Source.BaseImage,
		Config:       req.Config,
		Type:         instType,
		Devices:      deviceConfig.NewDevices(req.Devices),
		Description:  req.Description,
		Ephemeral:    req.Ephemeral,
		Name:         req.Name,
		Profiles:     profiles,
		Stateful:     req.Stateful,
	}

	storagePool, storagePoolProfile, localRootDiskDeviceKey, localRootDiskDevice, err := instanceFindStoragePool(s, projectName, req)
	if err != nil {
		return "", nil, err
	}

	if storagePool == "" {
		return "", nil, api.StatusErrorf(http.StatusBadRequest, "Cannot find a storage pool for the instance to use")
	}

	if localRootDiskDeviceKey == "" && storagePoolProfile == "" {
		// Give the instance it's own local root disk device with a pool property.
		rootDev := map[string]string{}
		rootDev["type"] = "disk"
		rootDev["path"] = "/"
		rootDev["pool"] = storagePool
		if args.Devices == nil {
			args.Devices = deviceConfig.Devices{}
		}

		// Make sure that we do not overwrite a device the user is currently using
		// under the name "root".
		rootDevName := freeRootDiskDeviceName(args.Devices)

		args.Devices[rootDevName] = rootDev
	} else if localRootDiskDeviceKey != "" && localRootDiskDevice["pool"] == "" {
		args.Devices[localRootDiskDeviceKey]["pool"] = storagePool
	}

	return storagePool, &args, nil
}

// swagger:operation POST /1.0/instances instances instances_post
//
//	Create a new instance
//
//	Creates a new instance on LXD.
//	Depending on the source, this can create an instance from an existing
//	local image, remote image, existing local instance or snapshot, remote
//	migration stream or backup file.
//
//	---
//	consumes:
//	  - application/json
//	  - application/octet-stream
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: query
//	    name: target
//	    description: Cluster member
//	    type: string
//	    example: default
//	  - in: body
//	    name: instance
//	    description: Instance request
//	    required: false
//	    schema:
//	      $ref: "#/definitions/InstancesPost"
//	  - in: body
//	    name: raw_backup
//	    description: Raw backup file
//	    required: false
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instancesPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	targetProjectName := request.ProjectParam(r)

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	clusterNotification := requestor.IsClusterNotification()

	logger.Debug("Responding to instance create")

	// If we're getting binary content, process separately
	if r.Header.Get("Content-Type") == "application/octet-stream" {
		deviceMap := map[string]map[string]string{}

		if r.Header.Get("X-LXD-devices") != "" {
			devProps, err := url.ParseQuery(r.Header.Get("X-LXD-devices"))
			if err != nil {
				return response.BadRequest(err)
			}

			for devKey := range devProps {
				deviceMap[devKey] = map[string]string{}

				props, err := url.ParseQuery(devProps.Get(devKey))
				if err != nil {
					return response.BadRequest(err)
				}

				for k := range props {
					deviceMap[devKey][k] = props.Get(k)
				}
			}
		}

		return createFromBackup(s, r, targetProjectName, r.Body, r.Header.Get("X-LXD-pool"), r.Header.Get("X-LXD-name"), deviceMap)
	}

	// Parse the request. The router exempts octet-stream uploads from the body size limit, so bound
	// the JSON decode here to limit a parameterized octet-stream body that reaches this decoder.
	req := api.InstancesPost{}
	err = json.NewDecoder(shared.MaxBytesReader(r.Body, requestSizeLimit)).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Set type from URL if missing
	urlType, err := urlInstanceTypeDetect(r)
	if err != nil {
		return response.InternalError(err)
	}

	if req.Type == "" && urlType != instancetype.Any {
		req.Type = api.InstanceType(urlType.String())
	}

	if req.Devices == nil {
		req.Devices = map[string]map[string]string{}
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	if req.Source.Type == api.SourceTypeCopy {
		if req.Source.Source == "" {
			return response.BadRequest(errors.New("Must specify a source instance"))
		}

		if req.Source.Project == "" {
			req.Source.Project = targetProjectName
		}

		var sourceURL *api.URL
		instanceName, snapshotName, isSnapshot := api.GetParentAndSnapshotName(req.Source.Source)
		if isSnapshot {
			sourceURL = entity.InstanceSnapshotURL(req.Source.Project, instanceName, snapshotName)
		} else {
			sourceURL = entity.InstanceURL(req.Source.Project, req.Source.Source)
		}

		err = s.Authorizer.CheckPermission(r.Context(), sourceURL, auth.EntitlementCanView)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// A refresh onto a missing instance is a plain create, which is decided once here.
	var refreshTarget *dbCluster.Instance
	if req.Source.Refresh {
		refreshTarget, err = instancesPostLoadRefreshTarget(r.Context(), s, targetProjectName, req.Name)
		if err != nil {
			return response.SmartError(err)
		}

		req.Source.Refresh = refreshTarget != nil
	}

	// A refresh overwrites an existing instance, so require permission to edit it.
	// Cluster notifications were already authorized by the forwarding member.
	if req.Source.Refresh && !clusterNotification {
		err = instancesPostCheckRefreshTarget(r.Context(), s, targetProjectName, &req)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// The source instance can be set for a migration only during cluster move.
	if req.Source.Type == api.SourceTypeMigration && req.Source.Source != "" && !clusterNotification {
		return response.BadRequest(errors.New("Cannot specify a source instance for a migration"))
	}

	if req.InstanceType != "" {
		conf, err := instanceParseType(req.InstanceType)
		if err != nil {
			return response.BadRequest(err)
		}

		for k, v := range conf {
			if req.Config[k] == "" {
				req.Config[k] = v
			}
		}
	}

	// Translate the deprecated Server and Protocol image source fields into an image registry
	// for backward compatibility with older clients.
	err = resolveDeprecatedInstanceSource(r.Context(), s, targetProjectName, &req.Source)
	if err != nil {
		return response.SmartError(err)
	}

	var targetProject *api.Project
	var profiles []api.Profile
	var sourceInst *dbCluster.Instance
	var sourceInstPoolName string
	var sourceImage *api.Image
	var sourceImageRef string
	var sourceMemberInfo *db.NodeInfo
	var candidateMembers []db.NodeInfo
	var targetMemberInfo *db.NodeInfo
	var targetGroupName string
	var placementGroupName string
	var imageAuthorizationChecker func() error
	var imageRegistry *api.ImageRegistry
	var remoteServer lxd.ImageServer

	// If an image registry is specified, we connect to it here before starting the main transaction.
	// This is to avoid a nested transaction when calling ConnectImageRegistry.
	// A connected image registry is needed to determined suitable architectures for instance creation.
	if req.Source.ImageRegistry != "" {
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			dbImageRegistry, err := dbCluster.GetImageRegistry(ctx, tx.Tx(), req.Source.ImageRegistry)
			if err != nil {
				if response.IsNotFoundError(err) {
					return api.StatusErrorf(http.StatusNotFound, "Image registry not found")
				}

				return fmt.Errorf("Failed fetching image registry %q: %w", req.Source.ImageRegistry, err)
			}

			config, err := dbCluster.GetImageRegistryConfig(ctx, tx.Tx(), &dbImageRegistry.ID)
			if err != nil {
				return fmt.Errorf("Failed loading image registry config: %w", err)
			}

			imageRegistry = dbImageRegistry.ToAPI(config)
			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		// Connect to the image registry.
		remoteServer, err = registry.ConnectImageRegistry(r.Context(), s, *imageRegistry)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// If the instance type wasn't specified and we have a LXD protocol registry, pre-fetch the image
	// type from the remote so we can infer it inside the main transaction without making a
	// network call while holding the DB lock.
	var remoteImageType string
	if req.Type == "" && imageRegistry != nil && imageRegistry.Protocol == api.ImageRegistryProtocolLXD && remoteServer != nil {
		imgRef := req.Source.Fingerprint
		if imgRef == "" {
			imgRef = req.Source.Alias
		}

		if imgRef != "" {
			// Try resolving as an alias first, as the fingerprint field may contain an alias name.
			alias, _, err := remoteServer.GetImageAlias(imgRef)
			if err == nil {
				remoteImageType = alias.Type
			} else {
				// Fall back to fetching by fingerprint.
				info, _, err := remoteServer.GetImage(imgRef)
				if err == nil {
					remoteImageType = info.Type
				}
			}
		}
	}

	// Set to true once we find that the request is currently handled on a member which isn't hosting the source instance.
	sourceInstOnDifferentMember := false

	target := request.QueryParam(r, "target")

	// Run a first transaction to figure out details about the source and target.
	// To accommodate the different scenarios for copy (and refresh), the API handler can go into the following code paths:
	// 1) Internal copy as the source is using a remote pool:
	//   a) If the request is currently handled on a member which isn't hosting the source instance, redirect to it.
	//   b) If we are already on the right member which is hosting the source, continue with the copy.
	// 2) Regular copy when using local storage for the source instance:
	//   a) If the request is currently handled on another member than the one elected as the target (placement), redirect to it.
	//   b) If we are already on the right member which was selected to be the target, continue with the copy.
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		if !s.ServerClustered && target != "" {
			return api.StatusErrorf(http.StatusBadRequest, "Target only allowed when clustered")
		}

		dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), targetProjectName)
		if err != nil {
			return fmt.Errorf("Failed loading project %q: %w", targetProjectName, err)
		}

		targetProject, err = dbProject.ToAPI(ctx, tx.Tx())
		if err != nil {
			return err
		}

		err = project.CheckStandbyReplica(ctx, tx, targetProject, requestor)
		if err != nil {
			return err
		}

		var allMembers []db.NodeInfo

		if s.ServerClustered && !clusterNotification {
			allMembers, err = tx.GetNodes(ctx)
			if err != nil {
				return fmt.Errorf("Failed getting cluster members: %w", err)
			}

			// Check if the given target is allowed and try to resolve the right member or group
			targetMemberInfo, targetGroupName, err = limits.CheckTarget(ctx, s.Authorizer, tx, targetProject, target, allMembers)
			if err != nil {
				return err
			}
		}

		profileProject := project.ProfileProjectFromRecord(targetProject)

		switch req.Source.Type {
		case api.SourceTypeCopy:
			sourceInst, err = instance.LoadInstanceDatabaseObject(ctx, tx, req.Source.Project, req.Source.Source)
			if err != nil {
				return err
			}

			req.Type = api.InstanceType(sourceInst.Type.String())

			// Use source instance's architecture.
			req.Architecture, err = osarch.ArchitectureName(sourceInst.Architecture)
			if err != nil {
				return err
			}

			// Use source instance's profiles if no profile override.
			if req.Profiles == nil {
				sourceInstArgs, err := tx.InstancesToInstanceArgs(ctx, true, *sourceInst)
				if err != nil {
					return err
				}

				req.Profiles = make([]string, 0, len(sourceInstArgs[sourceInst.ID].Profiles))
				for _, profile := range sourceInstArgs[sourceInst.ID].Profiles {
					req.Profiles = append(req.Profiles, profile.Name)
				}
			}

			// Identify source member to be able to forward the request to the source in case the request
			// was made on a different cluster member and the type is copy.
			if s.ServerClustered && !clusterNotification && req.Source.Type == api.SourceTypeCopy {
				// When performing a copy with refresh, don't trigger another placement but instead
				// populate the targetMemberInfo based on the target instance's location.
				// This ensures the instance isn't moved across the cluster after refresh and
				// we don't try to identify a different eligible cluster member.
				if refreshTarget != nil {
					targetMemberInfo = clusterMemberByName(allMembers, refreshTarget.Node)
					if targetMemberInfo == nil {
						return fmt.Errorf("Failed finding target cluster member %q", refreshTarget.Node)
					}
				}

				sourceMemberInfo = clusterMemberByName(allMembers, sourceInst.Node)
				if sourceMemberInfo == nil {
					return fmt.Errorf("Failed finding source cluster member %q", sourceInst.Node)
				}

				// If we cannot find the source instance's pool name this indicates the request is currently handled
				// by another cluster member.
				sourceInstPoolName, err = tx.GetInstancePool(ctx, sourceInst.Project, sourceInst.Name)
				if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
					return fmt.Errorf("Failed loading pool name of instance %q in project %q: %w", sourceInst.Name, sourceInst.Project, err)
				}

				// Exit the transaction early and indicate we potentially have to forward the request to the source.
				if sourceMemberInfo.Name != s.ServerName {
					sourceInstOnDifferentMember = true
					return nil
				}
			}

		case api.SourceTypeImage:
			// Try to resolve the source image from cache.
			sourceImage, imageAuthorizationChecker, err = resolveSourceImageFromCache(r, s, tx, targetProject.Name, req.Source, &sourceImageRef, string(req.Type))
			if err != nil {
				return err
			}

			// If type wasn't specified, match the image type where appropriate.
			if req.Type == "" {
				// We infer the type from the image if:
				// 1) It's a local image/alias (imageRegistry is nil).
				// 2) It's from a LXD protocol registry.
				// This replicates the legacy client-side behavior where only local images
				// and images from LXD remotes were subject to automatic type detection.
				// We explicitly skip inference for simplestreams registries to maintain the
				// default of creating a container.
				if imageRegistry == nil || imageRegistry.Protocol == api.ImageRegistryProtocolLXD {
					var imgType string
					if sourceImage != nil {
						imgType = sourceImage.Type
					} else if remoteImageType != "" {
						imgType = remoteImageType
					}

					if imgType != "" {
						dbType, err := instancetype.New(imgType)
						if err == nil {
							req.Type = api.InstanceType(dbType.String())
						}
					}
				}
			}

			// If image has an entry in the database then use its profiles if no override provided.
			if sourceImage != nil && req.Profiles == nil {
				req.Architecture = sourceImage.Architecture
				req.Profiles = sourceImage.Profiles
			}

		case api.SourceTypeMigration:
			// When performing a migration with refresh, route the request to the cluster member
			// that owns the existing instance rather than triggering new placement logic.
			if s.ServerClustered && !clusterNotification && refreshTarget != nil && targetMemberInfo == nil {
				targetMemberInfo = clusterMemberByName(allMembers, refreshTarget.Node)
				if targetMemberInfo == nil {
					return fmt.Errorf("Failed finding target cluster member %q", refreshTarget.Node)
				}
			}
		}

		// Use default profile if no profile list specified (not even an empty list).
		// This mirrors the logic in instance.CreateInternal() that would occur anyway.
		if req.Profiles == nil {
			req.Profiles = []string{"default"}
		}

		// Initialise the profile info list (even if an empty list is provided so this isn't left as nil).
		// This way instances can still be created without any profiles by providing a non-nil empty list.
		profiles = make([]api.Profile, 0, len(req.Profiles))

		// Load profiles.
		if len(req.Profiles) > 0 {
			profiles, err = instanceProfilesFromNames(ctx, tx, profileProject, req.Profiles)
			if err != nil {
				return err
			}
		}

		// Generate automatic instance name if not specified.
		if req.Name == "" {
			names, err := tx.GetInstanceNames(ctx, targetProjectName)
			if err != nil {
				return err
			}

			i := 0
			for {
				i++
				req.Name = petname.Generate(2, "-")
				if !slices.Contains(names, req.Name) {
					break
				}

				if i > 100 {
					return errors.New("Could not generate a new unique name after 100 tries")
				}
			}

			logger.Debug("No name provided for new instance, using auto-generated name", logger.Ctx{"project": targetProjectName, "instance": req.Name})
		}

		err = instancetype.ValidName(req.Name, false)
		if err != nil {
			return err
		}

		// Check that the name isn't already in use.
		// We skip this check for copy with refresh and intra-cluster moves as in those cases the instance already exists.
		if !req.Source.Refresh && !clusterNotification && req.Source.Source == "" {
			existingID, err := tx.GetInstanceID(ctx, targetProjectName, req.Name)
			if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
				return fmt.Errorf("Failed checking for existing instance: %w", err)
			} else if existingID > 0 {
				return api.StatusErrorf(http.StatusConflict, "Instance %q already exists", req.Name)
			}
		}

		if s.ServerClustered && !clusterNotification && targetMemberInfo == nil {
			// Determine which cluster members are suitable for this instance based on its image architecture.
			// We pass the pre-connected remoteServer (if any) to resolve architectures for registry-based images.
			architectures, err := instance.SuitableArchitectures(ctx, s, tx, targetProjectName, sourceInst, sourceImageRef, req, remoteServer)
			if err != nil {
				return err
			}

			// If no architectures have been ascertained from the source then use the default
			// architecture from project or global config if available.
			if len(architectures) < 1 {
				defaultArch := targetProject.Config["images.default_architecture"]
				if defaultArch == "" {
					defaultArch = s.GlobalConfig.ImagesDefaultArchitecture()
				}

				if defaultArch != "" {
					defaultArchID, err := osarch.ArchitectureId(defaultArch)
					if err != nil {
						return err
					}

					architectures = append(architectures, defaultArchID)
				} else {
					architectures = nil // Don't exclude candidate members based on architecture.
				}
			}

			clusterGroupsAllowed := limits.GetRestrictedClusterGroups(targetProject)

			candidateMembers, err = tx.GetCandidateMembers(ctx, allMembers, architectures, targetGroupName, clusterGroupsAllowed, s.GlobalConfig.OfflineThreshold())
			if err != nil {
				return err
			}

			expandedConfig := instancetype.ExpandInstanceConfig(s.GlobalConfig.Dump(), req.Config, profiles)
			placementGroupName = expandedConfig["placement.group"]
			targetMemberInfo, err = instancesPostSelectClusterMember(ctx, tx, placementGroupName, candidateMembers, targetProject.Name)
			if err != nil {
				return err
			}
		}

		if !clusterNotification {
			// If type wasn't specified and couldn't be inferred, default to container.
			if req.Type == "" {
				req.Type = api.InstanceTypeContainer
			}

			// Check that the project's limits are not violated. Note this check is performed after
			// automatically generated config values (such as ones from an InstanceType) have been set.
			restrictions, err := limits.FetchProject(ctx, tx, targetProjectName, true)
			if err != nil {
				return err
			}

			// Check restrictions/limits if defined on project.
			if restrictions != nil {
				err = limits.AllowInstanceCreation(s.GlobalConfig, *restrictions, req)
				if err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Verify the caller has access to the image if it's from a different project, and to retrieve the image's metadata
	// (such as profiles) so they can be applied to the instance.
	if imageAuthorizationChecker != nil {
		err = imageAuthorizationChecker()
		if err != nil {
			return response.SmartError(err)
		}
	}

	poolSupportsInternalCopy := false

	if s.ServerClustered && req.Source.Type == api.SourceTypeCopy && sourceInstPoolName != "" {
		// Try loading the instance's pool.
		// If the request is running on a member different to the one hosting the source instance, the pool won't be found.
		// In this case it's already clear we cannot support internal copy and won't attempt to load the driver.
		sourceInstPool, err := storagePools.LoadByName(s, sourceInstPoolName)
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return response.SmartError(err)
		}

		if sourceInstPool != nil {
			poolSupportsInternalCopy = sourceInstPool.Driver().Info().Remote
		}
	}

	// Case 1a).
	// Redirect the copy request to the cluster member which currently holds the source instance.
	if sourceInstOnDifferentMember && sourceMemberInfo != nil && poolSupportsInternalCopy {
		client, err := cluster.Connect(r.Context(), sourceMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), false)
		if err != nil {
			return response.SmartError(err)
		}

		// Keep the intended target around for the final move operation.
		// If no target is supplied, source member auto-placement will apply.
		logger.Debug("Forward instance post copy request", logger.Ctx{"local": s.ServerName, "target": sourceMemberInfo.Name, "targetAddress": sourceMemberInfo.Address})
		opAPI, err := requestOperation(client, api.NewURL().Path(version.APIVersion, "instances").Project(targetProjectName).Target(target), req)
		if err != nil {
			return response.SmartError(err)
		}

		return response.ForwardedOperationResponse(opAPI)
	}

	// Record the cluster group as a volatile config key if present.
	if !clusterNotification && placementGroupName == "" && targetGroupName != "" {
		req.Config["volatile.cluster.group"] = targetGroupName
	}

	// Case 2a).
	// Redirect the request to the target cluster member.
	if targetMemberInfo != nil && targetMemberInfo.Address != "" && targetMemberInfo.Name != s.ServerName && !poolSupportsInternalCopy {
		client, err := cluster.Connect(r.Context(), targetMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), true)
		if err != nil {
			return response.SmartError(err)
		}

		logger.Debug("Forward instance post request", logger.Ctx{"local": s.ServerName, "target": targetMemberInfo.Name, "targetAddress": targetMemberInfo.Address})
		opAPI, err := requestOperation(client, api.NewURL().Path(version.APIVersion, "instances").Project(targetProjectName).Target(targetMemberInfo.Name), req)
		if err != nil {
			return response.SmartError(err)
		}

		return response.ForwardedOperationResponse(opAPI)
	}

	// Cases 1b and 2b).
	// Perform the actual copy (including internal copy when clustered).

	switch req.Source.Type {
	case api.SourceTypeImage:
		return createFromImage(r, s, *targetProject, profiles, sourceImage, sourceImageRef, &req)
	case api.SourceTypeNone:
		return createFromNone(r, s, targetProjectName, profiles, &req)
	case api.SourceTypeMigration:
		return createFromMigration(r, s, targetProjectName, profiles, &req, clusterNotification)
	case api.SourceTypeConversion:
		return createFromConversion(r, s, targetProjectName, profiles, &req)
	case api.SourceTypeCopy:
		// Inside the copy handler we perform additional checks whether or not we can actually do a copy or need to fall back to migration.
		// This is the case when e.g. different pools are used for source and target instance.
		return createFromCopy(r, s, targetProjectName, profiles, &req, targetMemberInfo)
	default:
		return response.BadRequest(fmt.Errorf("Unknown source type %s", req.Source.Type))
	}
}

// instancesPostLoadRefreshTarget loads the database record of the instance that a refresh would overwrite.
// It returns nil if there is no such instance.
func instancesPostLoadRefreshTarget(ctx context.Context, s *state.State, projectName string, instanceName string) (*dbCluster.Instance, error) {
	var target *dbCluster.Instance

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		target, err = dbCluster.GetInstance(ctx, tx.Tx(), projectName, instanceName)
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return fmt.Errorf("Failed loading refresh target instance: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return target, nil
}

// instancesPostCheckRefreshTarget checks that the caller can edit the refresh target, and start it if requested.
func instancesPostCheckRefreshTarget(ctx context.Context, s *state.State, projectName string, req *api.InstancesPost) error {
	targetURL := entity.InstanceURL(projectName, req.Name)

	err := s.Authorizer.CheckPermission(ctx, targetURL, auth.EntitlementCanEdit)
	if err != nil {
		return err
	}

	// A live migration starts the target as well.
	if !req.Start && !req.Source.Live {
		return nil
	}

	return s.Authorizer.CheckPermission(ctx, targetURL, auth.EntitlementCanUpdateState)
}

// instancesPostSelectClusterMember determines which cluster member to use for placing an instance during creation or migration.
// It first checks whether the instance belongs to a placement group and, if so, applies the placement group’s policy and rigor to filter the available members.
// Among the remaining candidates, the member with the fewest existing instances is selected.
// If the instance does not belong to a placement group, the member with the fewest instances is chosen from all candidates.
func instancesPostSelectClusterMember(ctx context.Context, tx *db.ClusterTx, placementGroupName string, candidateMembers []db.NodeInfo, projectName string) (*db.NodeInfo, error) {
	// Check if instance is using a placement group.
	if placementGroupName == "" {
		return tx.GetNodeWithLeastInstances(ctx, candidateMembers)
	}

	placementGroup, err := dbCluster.GetPlacementGroup(ctx, tx.Tx(), placementGroupName, projectName)
	if err != nil {
		return nil, err
	}

	configs, err := dbCluster.PlacementGroupsConfigStore().GetByEntityIDs(ctx, tx.Tx(), placementGroup.Row.ID)
	if err != nil {
		return nil, err
	}

	apiPlacementGroup := placementGroup.ToAPI(configs)

	filteredCandidates, err := placement.Filter(ctx, tx, candidateMembers, *apiPlacementGroup, false)
	if err != nil {
		return nil, err
	}

	// Early return if only a single candidate.
	if len(filteredCandidates) == 1 {
		return &filteredCandidates[0], nil
	}

	// Use filtered candidates to pick the node with least instances.
	return tx.GetNodeWithLeastInstances(ctx, filteredCandidates)
}

func instanceFindStoragePool(s *state.State, projectName string, req *api.InstancesPost) (storagePool string, storagePoolProfile string, localRootDiskDeviceKey string, localRootDiskDevice map[string]string, err error) {
	// Grab the container's root device if one is specified
	localRootDiskDeviceKey, localRootDiskDevice, _ = api.GetRootDiskDevice(req.Devices)
	if localRootDiskDeviceKey != "" {
		storagePool = localRootDiskDevice["pool"]
	}

	// Handle copying/moving between two storage-api LXD instances.
	if storagePool != "" {
		err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			_, err := tx.GetStoragePoolID(ctx, storagePool)

			return err
		})
		if response.IsNotFoundError(err) {
			storagePool = ""
			// Unset the local root disk device storage pool if not
			// found.
			localRootDiskDevice["pool"] = ""
		}
	}

	// If we don't have a valid pool yet, look through profiles
	if storagePool == "" {
		err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			for _, pName := range req.Profiles {
				_, p, err := tx.GetProfile(ctx, projectName, pName)
				if err != nil {
					return err
				}

				k, v, _ := api.GetRootDiskDevice(p.Devices)
				if k != "" && v["pool"] != "" {
					// Keep going as we want the last one in the profile chain
					storagePool = v["pool"]
					storagePoolProfile = pName
				}
			}

			return nil
		})
		if err != nil {
			return "", "", "", nil, err
		}
	}

	// If there is just a single pool in the database, use that
	if storagePool == "" {
		logger.Debug("No valid storage pool in the instance's local root disk device and profiles found")

		var pools []string

		err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			pools, err = tx.GetStoragePoolNames(ctx)

			return err
		})
		if err != nil {
			if response.IsNotFoundError(err) {
				return "", "", "", nil, api.StatusErrorf(http.StatusBadRequest, "This LXD instance does not have any storage pools configured")
			}

			return "", "", "", nil, err
		}

		if len(pools) == 1 {
			storagePool = pools[0]
		}
	}

	return storagePool, storagePoolProfile, localRootDiskDeviceKey, localRootDiskDevice, nil
}

func clusterCopyContainerInternal(r *http.Request, s *state.State, source instance.Instance, projectName string, profiles []api.Profile, req *api.InstancesPost) response.Response {
	// Locate the source of the container
	var nodeAddress string
	err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Load source node.
		nodeAddress, err = tx.GetNodeAddressOfInstance(ctx, source.Project().Name, source.Name(), source.Type())
		if err != nil {
			return fmt.Errorf("Failed getting address of instance's member: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if nodeAddress == "" {
		return response.BadRequest(errors.New("The source instance is currently offline"))
	}

	// Connect to the container source
	client, err := cluster.Connect(r.Context(), nodeAddress, s.Endpoints.NetworkCert(), s.ServerCert(), false)
	if err != nil {
		return response.SmartError(err)
	}

	// Setup websockets
	var sourceURL *api.URL
	var pullReq any
	if shared.IsSnapshot(req.Source.Source) {
		cName, sName, _ := api.GetParentAndSnapshotName(req.Source.Source)
		sourceURL = api.NewURL().Path(version.APIVersion, "instances", cName, "snapshots", sName).Project(source.Project().Name)
		pullReq = api.InstanceSnapshotPost{
			Migration: true,
			Live:      req.Source.Live,
			Name:      req.Name,
		}
	} else {
		// We keep the ContainerOnly for backward compatibility.
		instanceOnly := req.Source.InstanceOnly || req.Source.ContainerOnly //nolint:staticcheck,unused
		sourceURL = api.NewURL().Path(version.APIVersion, "instances", req.Source.Source).Project(source.Project().Name)
		pullReq = api.InstancePost{
			Migration:     true,
			Live:          req.Source.Live,
			ContainerOnly: instanceOnly, //nolint:staticcheck
			InstanceOnly:  instanceOnly,
			Name:          req.Name,
		}
	}

	opAPI, err := requestOperation(client, sourceURL, pullReq)
	if err != nil {
		return response.SmartError(err)
	}

	websockets, err := opAPI.WebsocketSecrets()
	if err != nil {
		return response.SmartError(err)
	}

	// Reset the source for a migration
	req.Source.Type = api.SourceTypeMigration
	req.Source.Certificate = string(s.Endpoints.NetworkCert().PublicKey())
	req.Source.Mode = "pull"
	req.Source.Operation = "https://" + nodeAddress + api.NewURL().Path(version.APIVersion, "operations", opAPI.ID).String()
	req.Source.Websockets = websockets
	req.Source.Source = ""
	req.Source.Project = ""

	// Run the migration
	return createFromMigration(r, s, projectName, profiles, req, false)
}

// instanceCreateFinish finalizes the creation process of an instance by starting it based on
// the Start field of the request.
func instanceCreateFinish(ctx context.Context, s *state.State, req *api.InstancesPost, args db.InstanceArgs, client lxd.InstanceServer, op *operations.Operation) error {
	if req == nil || !req.Start {
		return nil
	}

	// If a client is provided start the instance on a remote cluster member.
	if client != nil {
		op, err := client.UpdateInstanceState(req.Name, api.InstanceStatePut{
			Action: "start",
		}, "")
		if err != nil {
			return fmt.Errorf("Failed starting instance %q: %w", req.Name, err)
		}

		return op.Wait()
	}

	// Start the instance locally.
	inst, err := instance.LoadByProjectAndName(s, args.Project, args.Name)
	if err != nil {
		return fmt.Errorf("Failed loading the instance: %w", err)
	}

	return inst.Start(ctx, false, op)
}

// clusterMemberByName returns a pointer to the db.NodeInfo entry in members
// whose Name matches the given name, or nil if no match is found.
func clusterMemberByName(members []db.NodeInfo, name string) *db.NodeInfo {
	for i := range members {
		if members[i].Name == name {
			return &members[i]
		}
	}

	return nil
}
