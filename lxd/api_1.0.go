package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/auth/oidc"
	backupConfig "github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/lxd/cluster"
	clusterConfig "github.com/canonical/lxd/lxd/cluster/config"
	"github.com/canonical/lxd/lxd/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	dbOIDC "github.com/canonical/lxd/lxd/db/oidc"
	instanceDrivers "github.com/canonical/lxd/lxd/instance/drivers"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/node"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/request/security"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/features"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/version"
)

var api10Cmd = APIEndpoint{
	MetricsType: entity.TypeServer,

	Get:   APIEndpointAction{Handler: api10Get, AllowUntrusted: true},
	Patch: APIEndpointAction{Handler: api10Patch, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
	Put:   APIEndpointAction{Handler: api10Put, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
}

var api10 = []APIEndpoint{
	api10Cmd,
	api10StateCmd,
	api10ResourcesCmd,
	certificateCmd,
	certificatesCmd,
	clusterCmd,
	clusterGroupCmd,
	clusterGroupsCmd,
	clusterMemberCmd,
	clusterMemberStateCmd,
	clusterMembersCmd,
	clusterLinkCmd,
	clusterLinksCmd,
	clusterLinkStateCmd,
	clusterCertificateCmd,
	replicatorCmd,
	replicatorsCmd,
	replicatorStateCmd,
	instanceBackupCmd,
	instanceBackupExportCmd,
	instanceBackupsCmd,
	instanceCmd,
	instanceConsoleCmd,
	instanceExecCmd,
	instanceFileCmd,
	instanceExecOutputCmd,
	instanceExecOutputsCmd,
	instanceLogCmd,
	instanceLogsCmd,
	instanceMetadataCmd,
	instanceMetadataTemplatesCmd,
	instancesCmd,
	instanceRebuildCmd,
	instanceSFTPCmd,
	instanceSnapshotCmd,
	instanceSnapshotsCmd,
	instanceStateCmd,
	instanceUEFIVarsCmd,
	eventsCmd,
	imageAliasesCmd,
	imageRegistriesCmd,
	imageRegistryCmd,
	imageRegistryImagesCmd,
	imagesCmd,
	imageSubCmd,
	metadataConfigurationCmd,
	networkCmd,
	networkLeasesCmd,
	networksCmd,
	networkStateCmd,
	networkACLCmd,
	networkACLsCmd,
	networkACLLogCmd,
	networkAllocationsCmd,
	networkForwardCmd,
	networkForwardsCmd,
	networkLoadBalancerCmd,
	networkLoadBalancersCmd,
	networkLoadBalancerPoolCmd,
	networkLoadBalancerPoolStateCmd,
	networkLoadBalancerPoolsCmd,
	networkPeerCmd,
	networkPeersCmd,
	networkZoneCmd,
	networkZonesCmd,
	networkZoneRecordCmd,
	networkZoneRecordsCmd,
	operationCmd,
	operationsCmd,
	operationWait,
	operationWebsocket,
	profileCmd,
	profilesCmd,
	projectCmd,
	projectsCmd,
	projectStateCmd,
	storagePoolCmd,
	storagePoolResourcesCmd,
	storagePoolsCmd,
	storagePoolBucketsCmd,
	storagePoolBucketCmd,
	storagePoolBucketKeysCmd,
	storagePoolBucketKeyCmd,
	storagePoolVolumesCmd,
	storagePoolVolumeSnapshotsTypeCmd,
	storagePoolVolumeSnapshotTypeCmd,
	storagePoolVolumesTypeCmd,
	storagePoolVolumeTypeCmd,
	storagePoolVolumeTypeCustomBackupsCmd,
	storagePoolVolumeTypeCustomBackupCmd,
	storagePoolVolumeTypeCustomBackupExportCmd,
	storagePoolVolumeTypeStateCmd,
	warningsCmd,
	warningCmd,
	metricsCmd,
	identitiesCmd,
	currentIdentityCmd,
	tlsIdentityCmd,
	oidcIdentityCmd,
	tlsIdentitiesCmd,
	oidcIdentitiesCmd,
	bearerIdentitiesCmd,
	bearerIdentityCmd,
	bearerIdentityTokenCmd,
	tlsIdentityStateCmd,
	oidcIdentityStateCmd,
	bearerIdentityStateCmd,
	authGroupsCmd,
	authGroupCmd,
	identityProviderGroupsCmd,
	identityProviderGroupCmd,
	permissionsCmd,
	storageVolumesCmd,
	storageVolumesTypeCmd,
	oidcSessionsCmd,
	oidcSessionCmd,
	placementGroupsCmd,
	placementGroupCmd,
}

// changedBlockTrackingCmds are the API endpoints gated behind the changed_block_tracking feature preview.
var changedBlockTrackingCmds = []APIEndpoint{
	instanceSnapshotBitmapsCmd,
	instanceSnapshotBitmapCmd,
	instanceSnapshotNBDCmd,
	storagePoolVolumeTypeNBDCmd,
}

// init adds the changed block tracking API endpoints to api10 when the preview is enabled.
func init() {
	if features.IsEnabled(features.ChangedBlockTracking) {
		api10 = append(api10, changedBlockTrackingCmds...)
	}
}

// swagger:operation GET /1.0?public server server_get_untrusted
//
//  Get the server environment
//
//  Shows a small subset of the server environment and configuration
//  which is required by untrusted clients to reach a server.
//
//  The `?public` part of the URL isn't required, it's simply used to
//  separate the two behaviors of this endpoint.
//
//  ---
//  produces:
//    - application/json
//  responses:
//    "200":
//      description: Server environment and configuration
//      schema:
//        type: object
//        description: Sync response
//        properties:
//          type:
//            type: string
//            description: Response type
//            example: sync
//          status:
//            type: string
//            description: Status description
//            example: Success
//          status_code:
//            type: integer
//            description: Status code
//            example: 200
//          metadata:
//            $ref: "#/definitions/ServerUntrusted"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0 server server_get
//
//	Get the server environment and configuration
//
//	Shows the full server environment and configuration.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: query
//	    name: redacted
//	    description: Replace the values of secret configuration keys and proxy passwords with "[redacted]"
//	    type: boolean
//	    example: true
//	responses:
//	  "200":
//	    description: Server environment and configuration
//	    schema:
//	      type: object
//	      description: Sync response
//	      properties:
//	        type:
//	          type: string
//	          description: Response type
//	          example: sync
//	        status:
//	          type: string
//	          description: Status description
//	          example: Success
//	        status_code:
//	          type: integer
//	          description: Status code
//	          example: 200
//	        metadata:
//	          $ref: "#/definitions/Server"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func api10Get(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// Get the authentication methods.
	authMethods := []string{
		api.AuthenticationMethodTLS,
		api.AuthenticationMethodBearer,
	}

	if d.oidcVerifier.Load() != nil {
		authMethods = append(authMethods, api.AuthenticationMethodOIDC)
	}

	// The storage_volume_block_tracking extension stays in the compiled-in list so the
	// cluster-wide API extension count is stable, but it is not advertised while the
	// changed_block_tracking preview is disabled and its endpoints are unregistered.
	apiExtensions := version.APIExtensions
	if !features.IsEnabled(features.ChangedBlockTracking) {
		apiExtensions = slices.DeleteFunc(slices.Clone(version.APIExtensions), func(ext string) bool {
			return ext == "storage_volume_block_tracking"
		})
	}

	srv := api.ServerUntrusted{
		APIExtensions:     apiExtensions,
		APIStatus:         "stable",
		APIVersion:        version.APIVersion,
		Public:            false,
		Auth:              api.AuthUntrusted,
		AuthMethods:       authMethods,
		ClientCertificate: r.TLS != nil && len(r.TLS.PeerCertificates) > 0,
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	// If not authenticated, return now.
	if !requestor.IsTrusted() {
		srv.Config = s.GlobalConfig.DumpPublic(false)
		return response.SyncResponseETag(true, srv, nil)
	}

	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeServer, false)
	if err != nil {
		return response.SmartError(err)
	}

	// If a target was specified, forward the request to the relevant node.
	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	srv.Auth = api.AuthTrusted

	localHTTPSAddress := s.LocalConfig.HTTPSAddress()

	addresses, err := util.ListenAddresses(localHTTPSAddress)
	if err != nil {
		return response.InternalError(err)
	}

	// When clustered, use the node name, otherwise use the hostname.
	var serverName string
	if s.ServerClustered {
		serverName = s.ServerName
	} else {
		hostname, err := os.Hostname()
		if err != nil {
			return response.SmartError(err)
		}

		serverName = hostname
	}

	certificate := string(s.Endpoints.NetworkPublicKey())
	var certificateFingerprint string
	if certificate != "" {
		certificateFingerprint, err = shared.CertFingerprintStr(certificate)
		if err != nil {
			return response.InternalError(err)
		}
	}

	architectures := []string{}

	for _, architecture := range s.OS.Architectures {
		architectureName, err := osarch.ArchitectureName(architecture)
		if err != nil {
			return response.InternalError(err)
		}

		architectures = append(architectures, architectureName)
	}

	projectName := r.FormValue("project")
	if projectName == "" {
		projectName = api.ProjectDefaultName
	}

	env := api.ServerEnvironment{
		Addresses:                  addresses,
		Architectures:              architectures,
		BackupMetadataVersionRange: []uint32{api.BackupMetadataVersion1, backupConfig.MaxMetadataVersion},
		Certificate:                certificate,
		CertificateFingerprint:     certificateFingerprint,
		Kernel:                     s.OS.Uname.Sysname,
		KernelArchitecture:         s.OS.Uname.Machine,
		KernelVersion:              s.OS.Uname.Release,
		OSName:                     s.OS.ReleaseInfo["NAME"],
		OSVersion:                  s.OS.ReleaseInfo["VERSION_ID"],
		Project:                    projectName,
		Server:                     "lxd",
		ServerPid:                  os.Getpid(),
		ServerVersion:              version.Version,
		ServerLTS:                  version.IsLTSVersion,
		ServerClustered:            s.ServerClustered,
		ServerEventMode:            string(cluster.ServerEventMode()),
		ServerName:                 serverName,
		Firewall:                   s.Firewall.String(),
	}

	env.KernelFeatures = map[string]string{
		"bpf_token":                 strconv.FormatBool(s.OS.BPFToken),
		"netnsid_getifaddrs":        strconv.FormatBool(s.OS.NetnsGetifaddrs),
		"uevent_injection":          strconv.FormatBool(s.OS.UeventInjection),
		"unpriv_binfmt":             strconv.FormatBool(s.OS.UnprivBinfmt),
		"unpriv_fscaps":             strconv.FormatBool(s.OS.VFS3Fscaps),
		"seccomp_listener":          strconv.FormatBool(s.OS.SeccompListener),
		"seccomp_listener_continue": strconv.FormatBool(s.OS.SeccompListenerContinue),
		"idmapped_mounts":           strconv.FormatBool(s.OS.IdmappedMounts),
	}

	drivers := instanceDrivers.DriverStatuses()

	// Sort drivers map keys in order to produce consistent results.
	driverKeys := make([]instancetype.Type, 0, len(drivers))
	for k := range drivers {
		driverKeys = append(driverKeys, k)
	}

	slices.Sort(driverKeys)

	for _, key := range driverKeys {
		driver := drivers[key]

		// Only report the supported drivers.
		if !driver.Supported {
			continue
		}

		if env.Driver != "" {
			env.Driver = env.Driver + " | " + driver.Info.Name
		} else {
			env.Driver = driver.Info.Name
		}

		// Get the version of the instance drivers in use.
		if env.DriverVersion != "" {
			env.DriverVersion = env.DriverVersion + " | " + driver.Info.Version
		} else {
			env.DriverVersion = driver.Info.Version
		}

		// Add supported instance types.
		instType := driver.Info.Type.String()
		if !slices.Contains(env.InstanceTypes, instType) {
			env.InstanceTypes = append(env.InstanceTypes, instType)
		}
	}

	if s.OS.LXCFeatures != nil {
		env.LXCFeatures = map[string]string{}
		for k, v := range s.OS.LXCFeatures {
			env.LXCFeatures[k] = strconv.FormatBool(v)
		}
	}

	supportedStorageDrivers, usedStorageDrivers := readStoragePoolDriversCache()
	for driver, version := range usedStorageDrivers {
		if env.Storage != "" {
			env.Storage = env.Storage + " | " + driver
		} else {
			env.Storage = driver
		}

		// Get the version of the storage drivers in use.
		if env.StorageVersion != "" {
			env.StorageVersion = env.StorageVersion + " | " + version
		} else {
			env.StorageVersion = version
		}
	}

	env.StorageSupportedDrivers = supportedStorageDrivers

	fullSrv := &api.Server{ServerUntrusted: srv}
	fullSrv.Environment = env
	fullSrv.AuthUserName = requestor.Username
	fullSrv.AuthUserMethod = requestor.Protocol

	// Only allow identities that can edit configuration to view it as sensitive information may be stored there.
	err = s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanEdit)
	if err != nil {
		if !auth.IsDeniedError(err) {
			return response.SmartError(err)
		}

		fullSrv.Config = s.GlobalConfig.DumpPublic(true)
	} else {
		daemonConfig, err := daemonConfigRender(s)
		if err != nil {
			return response.InternalError(err)
		}

		if shared.IsTrue(request.QueryParam(r, "redacted")) {
			clusterConfig.RedactSecrets(daemonConfig)
		}

		// Convert the internal map[string]string config to the API format of map[string]any.
		fullSrv.Config = make(map[string]any, len(daemonConfig))
		for key, value := range daemonConfig {
			fullSrv.Config[key] = value
		}
	}

	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeServer, withEntitlements, map[*api.URL]auth.EntitlementReporter{entity.ServerURL(): fullSrv})
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponseETag(true, fullSrv, fullSrv.Config)
}

// swagger:operation PUT /1.0 server server_put
//
//	Update the server configuration
//
//	Updates the entire server configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: server
//	    description: Server configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ServerPut"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func api10Put(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// If a target was specified, forward the request to the relevant node.
	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	// Don't apply changes to settings until daemon is fully started.
	<-d.waitReady.Done()

	req := api.ServerPut{}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	// If this is a notification from a cluster node, just run the triggers
	// for reacting to the values that changed.
	if requestor.IsClusterNotification() {
		logger.Debug("Handling config changed notification")
		changed := make(map[string]string)
		for key, value := range req.Config {
			stringValue, ok := value.(string)
			if !ok {
				return response.BadRequest(fmt.Errorf("Invalid config value type for %q: expected string", key))
			}

			changed[key] = stringValue
		}

		// Get the current (updated) config.
		var config *clusterConfig.Config
		err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error
			config, err = clusterConfig.Load(ctx, tx)
			return err
		})
		if err != nil {
			return response.SmartError(err)
		}

		// Update the daemon config.
		d.globalConfigMu.Lock()
		d.globalConfig = config
		d.globalConfigMu.Unlock()

		// Copy the old config so that the update triggers have access to it.
		// In this case it will not be used as we are not changing any node values.
		oldNodeConfig := s.LocalConfig.Dump()

		// Run any update triggers.
		err = doAPI10UpdateTriggers(d, nil, changed, oldNodeConfig, s.LocalConfig, config)
		if err != nil {
			return response.SmartError(err)
		}

		return response.EmptySyncResponse
	}

	render, err := daemonConfigRender(s)
	if err != nil {
		return response.SmartError(err)
	}

	err = util.EtagCheck(r, render)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	return doAPI10Update(d, r, req, false)
}

// swagger:operation PATCH /1.0 server server_patch
//
//	Partially update the server configuration
//
//	Updates a subset of the server configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: server
//	    description: Server configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ServerPut"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func api10Patch(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// If a target was specified, forward the request to the relevant node.
	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	// Don't apply changes to settings until daemon is fully started.
	<-d.waitReady.Done()

	render, err := daemonConfigRender(s)
	if err != nil {
		return response.InternalError(err)
	}

	err = util.EtagCheck(r, render)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	req := api.ServerPut{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if req.Config == nil {
		return response.EmptySyncResponse
	}

	return doAPI10Update(d, r, req, true)
}

func validateStorageVolumes(s *state.State, ctx context.Context, nodeValues map[string]string, oldNodeConfig map[string]string, newNodeConfig *node.Config) error {
	var err error
	projectsImagesStorage := make(map[string]string)
	projectsBackupsStorage := make(map[string]string)
	for key, value := range nodeValues {
		if !strings.HasPrefix(key, "storage.") {
			continue
		}

		// Validate the storage volume.
		if nodeValues[key] != oldNodeConfig[key] {
			// Store validated name back into nodeValues to ensure its not classifed as raw user input.
			nodeValues[key], err = daemonStorageValidate(s, nodeValues[key])
			if err != nil {
				return fmt.Errorf("Failed validation of %q: %w", key, err)
			}
		}

		// Validate project storage settings.
		projectName, _ := config.ParseDaemonStorageConfigKey(key)
		if projectName == "" {
			continue
		}

		var project *api.Project
		err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
			if err != nil {
				return err
			}

			project, err = dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			project.UsedBy, err = projectUsedBy(ctx, tx, dbProject)
			return err
		})
		if err != nil {
			return fmt.Errorf("Failed loading project %q: %w", projectName, err)
		}

		// Disallow setting external storage on non-empty projects.
		if nodeValues[key] != oldNodeConfig[key] && isProjectInUse(project.UsedBy) {
			return fmt.Errorf("Project config %q cannot be changed on non-empty projects", key)
		}

		// Disallow setting external storage for images on projects without images.
		if strings.HasSuffix(key, ".images_volume") && shared.IsFalseOrEmpty(project.Config["features.images"]) {
			return fmt.Errorf("Project %q does not have `features.images` set, so it cannot have images storage configured", project)
		}

		// Don't allow setting the project storage the same as as the daemon-level storage volume.
		if value != "" && strings.HasSuffix(key, ".images_volume") {
			if value == newNodeConfig.StorageImagesVolume("") {
				return fmt.Errorf(`Failed validation of %q: storage volume already configured as the daemon images storage`, key)
			}

			projectsImagesStorage[value] = projectName
		}

		if value != "" && strings.HasSuffix(key, ".backups_volume") {
			if value == newNodeConfig.StorageBackupsVolume("") {
				return fmt.Errorf(`Failed validation of %q: storage volume already configured as the daemon backups storage`, key)
			}

			projectsBackupsStorage[value] = projectName
		}
	}

	// Don't allow the daemon-level storage to be set the same as any of the project settings.
	if nodeValues["storage.backups_volume"] != "" && nodeValues["storage.backups_volume"] != newNodeConfig.StorageBackupsVolume("") {
		volume := nodeValues["storage.backups_volume"]
		if projectsBackupsStorage[volume] != "" {
			return fmt.Errorf(`Failed validation of %q: storage volume already configured as backups storage of project %q`, "storage.backups_volume", projectsBackupsStorage[nodeValues["storage.backups_volume"]])
		}
	}

	if nodeValues["storage.images_volume"] != "" && nodeValues["storage.images_volume"] != newNodeConfig.StorageImagesVolume("") {
		volume := nodeValues["storage.images_volume"]
		if projectsImagesStorage[volume] != "" {
			return fmt.Errorf(`Failed validation of %q: storage volume already configured as images storage of project %q`, "storage.images_volume", projectsImagesStorage[nodeValues["storage.images_volume"]])
		}
	}

	return nil
}

// validateOIDCConfiguration inspects the OIDC related values in a configuration update to enforce certain constraints.
// This can't be handled by the config map, as the validation functions don't have access to other configuration values,
// so we need to validate separately.
func validateOIDCConfiguration(config *clusterConfig.Config, requestConfig map[string]string, patch bool) error {
	// Enforce that "oidc.session.expiry" is not greater than "core.auth_secret_expiry". We cannot allow this, otherwise
	// we might encounter OIDC session tokens that ought to be valid, but that we can't verify because they have been
	// signed by a key derived from a core secret that is too old and has been rotated out and deleted.
	coreAuthSecretExpiry := requestConfig["core.auth_secret_expiry"]
	if coreAuthSecretExpiry == "" {
		// If value is unset in request. For PATCH it is unchanged, but for PUT it will reset to the default.
		if patch {
			coreAuthSecretExpiry = config.AuthSecretExpiry()
		} else {
			coreAuthSecretExpiry = "1m"
		}
	}

	oidcSessionExpiry := requestConfig["oidc.session.expiry"]
	if oidcSessionExpiry == "" {
		// If value is unset in request. For PATCH it is unchanged, but for PUT it will reset to the default.
		if patch {
			oidcSessionExpiry = config.OIDCSessionExpiry()
		} else {
			oidcSessionExpiry = "1w"
		}
	}

	// Calculate expirations with reference to the current time.
	now := time.Now().UTC()
	coreAuthSecretExpiryTime, err := shared.GetExpiry(now, coreAuthSecretExpiry)
	if err != nil {
		return api.StatusErrorf(http.StatusBadRequest, "Failed validating core auth secret expiry: %w", err)
	}

	oidcSessionExpiryTime, err := shared.GetExpiry(now, oidcSessionExpiry)
	if err != nil {
		return api.StatusErrorf(http.StatusBadRequest, "Failed validating oidc session expiry: %w", err)
	}

	// Check if an OIDC session created now, would expire after a core auth secret created now.
	if oidcSessionExpiryTime.After(coreAuthSecretExpiryTime) {
		return api.StatusErrorf(http.StatusBadRequest, "OIDC session expiry %q must not be greater than the auth secret expiry %q", oidcSessionExpiry, coreAuthSecretExpiry)
	}

	// Check that the oidc.device.client.id will not be set without oidc.client.id being set.
	newClientID, hasNewClientID := requestConfig["oidc.client.id"]
	newDeviceClientID, hasNewDeviceClientID := requestConfig["oidc.device.client.id"]
	var clientIDWillBeUnset, deviceClientIDWillBeSet bool
	if patch {
		// Get the current client ID.
		_, currentClientID, _, _, _, _, _, _ := config.OIDCServer()

		// Get the current device client ID. Note that we are not using the value returned from config.OIDCServer here
		// because that value defaults to the client ID if not set.
		currentDeviceClientID := config.OIDCDeviceClientID()

		// Client ID will be unset if the current value is not set and no new value was sent or if a new empty value was sent.
		clientIDWillBeUnset = (!hasNewClientID && currentClientID == "") || (hasNewClientID && newClientID == "")

		// Device client ID will be set if the current value is set and no new value was sent or if a new non-empty value was sent.
		deviceClientIDWillBeSet = (!hasNewDeviceClientID && currentDeviceClientID != "") || (hasNewDeviceClientID && newDeviceClientID != "")
	} else {
		// For PUT we can just check the sent values.
		clientIDWillBeUnset = newClientID == ""
		deviceClientIDWillBeSet = newDeviceClientID != ""
	}

	if clientIDWillBeUnset && deviceClientIDWillBeSet {
		return api.NewStatusError(http.StatusBadRequest, `"oidc.device.client.id" cannot be set if "oidc.client.id" is unset`)
	}

	return nil
}

// applyOIDCConfigurationChanges enforces constraints on OIDC configuration changes that require database access.
// It must be called within the same transaction that updates the cluster configuration.
func applyOIDCConfigurationChanges(ctx context.Context, tx *sql.Tx, oldConfig map[string]string, changed map[string]string) error {
	// Uniqueness of an identity is enforced as the (iss, sub) pair. See https://openid.net/specs/openid-connect-core-1_0-final.html#ClaimStability.
	// We store the subject of each identity along with their email, and enforce that the subject does not change.
	// If the issuer changes, we cannot guarantee identity uniqueness, so this cannot be allowed while OIDC identities exist on the system.
	_, issuerChanged := changed["oidc.issuer"]
	if issuerChanged {
		oidcIdentitiesExist, err := dbCluster.OIDCIdentitiesExist(ctx, tx)
		if err != nil {
			return err
		}

		if oidcIdentitiesExist {
			return api.NewStatusError(http.StatusBadRequest, "OIDC issuer cannot be changed while OIDC identities exist")
		}
	}

	// If email verification was skipped, existing sessions may have been created for identities whose email address
	// would not pass verification. Revoke all sessions so that every identity must re-authenticate.
	newEmailVerificationClaim, emailVerificationClaimChanged := changed["oidc.email.verification_claim"]
	if emailVerificationClaimChanged && oldConfig["oidc.email.verification_claim"] == "none" && newEmailVerificationClaim != "none" {
		err := dbCluster.DeleteAllOIDCSessions(ctx, tx)
		if err != nil {
			return err
		}

		logger.Info("Revoked all OIDC sessions due to enabling email verification")
	}

	return nil
}

func doAPI10Update(d *Daemon, r *http.Request, req api.ServerPut, patch bool) response.Response {
	s := d.State()

	// Convert the request config to a map[string]string.
	stringReqConfig := make(map[string]string, len(req.Config))
	for key, value := range req.Config {
		var ok bool
		stringReqConfig[key], ok = value.(string)
		if !ok {
			return response.BadRequest(fmt.Errorf("Unexpected type for %q: %T", key, value))
		}
	}

	// Validate the cluster UUID has not been changed.
	clusterUUID := s.GlobalConfig.ClusterUUID()
	receivedClusterUUID, ok := stringReqConfig["volatile.uuid"]

	// If present, it must be identical (for both PUT and PATCH requests).
	if ok {
		if receivedClusterUUID != clusterUUID {
			return response.BadRequest(errors.New("The cluster UUID cannot be changed"))
		}
	} else if !patch {
		// If not present, this is allowed for PATCH but not for PUT.
		return response.BadRequest(errors.New("The cluster UUID cannot be changed"))
	}

	d.globalConfigMu.Lock()
	currentGlobalConfig := d.globalConfig
	d.globalConfigMu.Unlock()

	err := validateOIDCConfiguration(currentGlobalConfig, stringReqConfig, patch)
	if err != nil {
		return response.SmartError(err)
	}

	// First deal with config specific to the local daemon
	nodeValues := map[string]string{}

	node.ConfigSchema.RLock()
	for key := range node.ConfigSchema.Types {
		value, ok := stringReqConfig[key]
		if ok {
			nodeValues[key] = value
			delete(stringReqConfig, key)
		}
	}
	node.ConfigSchema.RUnlock()

	// The config load validation has to allow loading of arbitrary per-project `storage.project.{name}` keys,
	// as the list of projects is stored in the cluster database which is not available at the time when node
	// config is loaded from the local database.
	// In order not to allow setting any of these arbitrary values, we disallow that for those which were not
	// explicitly added to the ConfigSchema above here.
	for key := range stringReqConfig {
		if config.IsProjectStorageConfig(key) {
			return response.BadRequest(fmt.Errorf("Cannot set %q: Unknown key", key))
		}
	}

	var nodeChanged map[string]string
	var newNodeConfig *node.Config
	var oldNodeConfig map[string]string

	err = s.DB.Node.Transaction(r.Context(), func(ctx context.Context, tx *db.NodeTx) error {
		var err error
		newNodeConfig, err = node.ConfigLoad(ctx, tx)
		if err != nil {
			return fmt.Errorf("Failed loading local config: %w", err)
		}

		// Keep old config around in case something goes wrong. In that case the config will be reverted.
		oldNodeConfig = newNodeConfig.Dump()

		// We currently don't allow changing the cluster.https_address once it's set.
		if s.ServerClustered {
			curConfig, err := tx.Config(ctx)
			if err != nil {
				return fmt.Errorf("Cannot fetch local config from database: %w", err)
			}

			newClusterHTTPSAddress := ""
			newClusterHTTPSAddressAny, found := nodeValues["cluster.https_address"]
			if found {
				newClusterHTTPSAddress = newClusterHTTPSAddressAny
			} else if patch {
				newClusterHTTPSAddress = curConfig["cluster.https_address"]
			}

			if curConfig["cluster.https_address"] != newClusterHTTPSAddress {
				return api.StatusErrorf(http.StatusBadRequest, "Changing cluster.https_address is currently not supported")
			}
		}

		// Validate the storage volumes.
		err = validateStorageVolumes(s, r.Context(), nodeValues, oldNodeConfig, newNodeConfig)
		if err != nil {
			return fmt.Errorf("Failed validating storage volumes: %w", err)
		}

		if patch {
			nodeChanged, err = newNodeConfig.Patch(nodeValues)
		} else {
			nodeChanged, err = newNodeConfig.Replace(nodeValues)
		}

		return err
	})
	if err != nil {
		switch err.(type) {
		case config.ErrorList:
			return response.BadRequest(err)
		default:
			return response.SmartError(err)
		}
	}

	revert := revert.New()
	defer revert.Fail()

	if len(nodeChanged) > 0 {
		revert.Add(func() {
			// Use context.Background for revert in case client disconnects after changes made and an error occurs.
			err := s.DB.Node.Transaction(context.Background(), func(ctx context.Context, tx *db.NodeTx) error {
				newNodeConfig, err := node.ConfigLoad(ctx, tx)
				if err != nil {
					return fmt.Errorf("Failed loading local config: %w", err)
				}

				_, err = newNodeConfig.Replace(oldNodeConfig)
				if err != nil {
					return fmt.Errorf("Failed updating local config: %w", err)
				}

				return nil
			})

			if err != nil {
				logger.Warn("Failed reverting local config", logger.Ctx{"err": err})
			}
		})
	}

	// Then deal with cluster wide configuration
	var clusterChanged map[string]string
	var newClusterConfig *clusterConfig.Config
	var oldClusterConfig map[string]string

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		newClusterConfig, err = clusterConfig.Load(ctx, tx)
		if err != nil {
			return fmt.Errorf("Failed loading cluster config: %w", err)
		}

		// Keep old config around in case something goes wrong. In that case the config will be reverted.
		oldClusterConfig = newClusterConfig.Dump()

		if patch {
			clusterChanged, err = newClusterConfig.Patch(tx, stringReqConfig)
		} else {
			clusterChanged, err = newClusterConfig.Replace(tx, stringReqConfig)
		}

		if err != nil {
			return err
		}

		return applyOIDCConfigurationChanges(ctx, tx.Tx(), oldClusterConfig, clusterChanged)
	})
	if err != nil {
		switch err.(type) {
		case config.ErrorList:
			return response.BadRequest(err)
		default:
			return response.SmartError(err)
		}
	}

	if len(clusterChanged) > 0 {
		revert.Add(func() {
			// Use context.Background for revert in case client disconnects after changes made and an error occurs.
			err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
				newClusterConfig, err := clusterConfig.Load(ctx, tx)
				if err != nil {
					return fmt.Errorf("Failed loading cluster config: %w", err)
				}

				_, err = newClusterConfig.Replace(tx, oldClusterConfig)
				if err != nil {
					return fmt.Errorf("Failed updating cluster config: %w", err)
				}

				return nil
			})

			if err != nil {
				logger.Warn("Failed reverting cluster config", logger.Ctx{"err": err})
			}
		})

		// Notify the other nodes about cluster config changes
		notifier, err := cluster.NewNotifier(s, s.Endpoints.NetworkCert(), s.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return response.SmartError(err)
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			server, etag, err := client.GetServer()
			if err != nil {
				return err
			}

			serverPut := server.Writable()
			serverPut.Config = make(map[string]any)
			// Only propagate cluster-wide changes.
			for key, value := range clusterChanged {
				serverPut.Config[key] = value
			}

			return client.UpdateServer(serverPut, etag)
		})
		if err != nil {
			logger.Error("Failed notifying other members about config change", logger.Ctx{"err": err})
			return response.SmartError(err)
		}
	}

	// Update the daemon config.
	d.globalConfigMu.Lock()

	// Keep old config around in case something goes wrong. In that case the config will be reverted.
	currentClusterConfig := d.globalConfig
	currentNodeConfig := d.localConfig

	// Replace with new config
	d.globalConfig = newClusterConfig
	d.localConfig = newNodeConfig
	d.globalConfigMu.Unlock()

	// Ensures old daemon config to be replaced on failure.
	revert.Add(func() {
		d.globalConfigMu.Lock()
		d.globalConfig = currentClusterConfig
		d.localConfig = currentNodeConfig
		d.globalConfigMu.Unlock()
	})

	// Run any update triggers.
	authConnRelease(r.Context())
	err = doAPI10UpdateTriggers(d, nodeChanged, clusterChanged, oldNodeConfig, newNodeConfig, newClusterConfig)
	if err != nil {
		return response.SmartError(err)
	}

	revert.Success()

	s.Events.SendLifecycle("", lifecycle.ConfigUpdated.Event(request.CreateRequestor(r.Context()), nil))

	return response.EmptySyncResponse
}

func doAPI10UpdateTriggers(d *Daemon, nodeChanged, clusterChanged map[string]string, oldNodeConfig map[string]string, newNodeConfig *node.Config, newClusterConfig *clusterConfig.Config) error {
	s := d.State()

	bgpChanged := false
	dnsChanged := false
	lokiChanged := false
	acmeDomainChanged := false
	acmeCAURLChanged := false
	oidcChanged := false
	syslogSocketChanged := false
	trustCAChanged := false

	for key := range clusterChanged {
		switch key {
		case "core.https_trusted_proxy":
			s.Endpoints.NetworkUpdateTrustedProxy(clusterChanged[key])
		case "core.trust_ca_certificates":
			// Close any connections of CA-signed clients that are no longer trusted.
			d.authConns.closeUntrusted()
			trustCAChanged = true
		case "core.proxy_http":
			fallthrough
		case "core.proxy_https":
			fallthrough
		case "core.proxy_ignore_hosts":
			daemonConfigSetProxy(d, newClusterConfig)
		case "cluster.images_minimal_replica":
			err := autoSyncImages(s.ShutdownCtx, s)
			if err != nil {
				logger.Warn("Could not auto-sync images", logger.Ctx{"err": err})
			}

		case "cluster.offline_threshold":
			d.gateway.HeartbeatOfflineThreshold = newClusterConfig.OfflineThreshold()
			d.taskClusterHeartbeat.Reset()
		case "images.auto_update_interval":
			fallthrough
		case "images.remote_cache_expiry":
			if !s.OS.MockMode {
				d.taskPruneImages.Reset()
			}

		case "core.bgp_asn":
			bgpChanged = true
		case "loki.api.url":
			fallthrough
		case "loki.api.check_ready":
			fallthrough
		case "loki.auth.username":
			fallthrough
		case "loki.auth.password":
			fallthrough
		case "loki.api.ca_cert":
			fallthrough
		case "loki.instance":
			fallthrough
		case "loki.labels":
			fallthrough
		case "loki.loglevel":
			fallthrough
		case "loki.types":
			lokiChanged = true
		case "acme.ca_url":
			acmeCAURLChanged = true
		case "acme.domain":
			acmeDomainChanged = true
		case "oidc.issuer", "oidc.client.id", "oidc.client.secret", "oidc.scopes", "oidc.audience", "oidc.groups.claim", "oidc.device.client.id", "oidc.email.verification_claim":
			oidcChanged = true
		}
	}

	projectVolumeConfigKeys := make([]string, 0)
	for key := range nodeChanged {
		switch key {
		case "core.bgp_address":
			fallthrough
		case "core.bgp_routerid":
			bgpChanged = true
		case "core.dns_address":
			dnsChanged = true
		case "core.syslog_socket":
			syslogSocketChanged = true
		default:
			projectName, _ := config.ParseDaemonStorageConfigKey(key)
			if projectName != "" {
				projectVolumeConfigKeys = append(projectVolumeConfigKeys, key)
			}
		}
	}

	// Process some additional keys. We do it sequentially because some keys are
	// correlated with others, and need to be processed first (for example
	// core.https_address need to be processed before
	// cluster.https_address).
	value, ok := nodeChanged["core.https_address"]
	coreHTTPSAddressUnset := false
	if ok {
		if value == "" {
			coreHTTPSAddressUnset = true
		}

		err := s.Endpoints.NetworkUpdateAddress(value)
		if err != nil {
			return err
		}

		s.Endpoints.NetworkUpdateTrustedProxy(newClusterConfig.HTTPSTrustedProxy())
	}

	// If the cluster.https_address is changed, or if the core.https_address is unset then we need to ensure
	// that, if set, the cluster's HTTPS address is re-activated.
	_, ok = nodeChanged["cluster.https_address"]
	if ok || (coreHTTPSAddressUnset && newNodeConfig.ClusterAddress() != "") {
		err := s.Endpoints.ClusterUpdateAddress(newNodeConfig.ClusterAddress())
		if err != nil {
			return err
		}

		s.Endpoints.NetworkUpdateTrustedProxy(newClusterConfig.HTTPSTrustedProxy())
	}

	value, ok = nodeChanged["core.debug_address"]
	if ok {
		err := s.Endpoints.PprofUpdateAddress(value)
		if err != nil {
			return err
		}
	}

	value, ok = nodeChanged["core.metrics_address"]
	if ok {
		err := s.Endpoints.MetricsUpdateAddress(value, s.Endpoints.NetworkCert())
		if err != nil {
			return err
		}
	}

	value, ok = nodeChanged["storage.backups_volume"]
	if ok {
		oldValue := oldNodeConfig["storage.backups_volume"]
		err := daemonStorageMove(s, config.DaemonStorageTypeBackups, oldValue, value)
		if err != nil {
			return err
		}
	}

	value, ok = nodeChanged["storage.images_volume"]
	if ok {
		oldValue := oldNodeConfig["storage.images_volume"]
		err := daemonStorageMove(s, config.DaemonStorageTypeImages, oldValue, value)
		if err != nil {
			return err
		}
	}

	for _, projectVolumeConfigKey := range projectVolumeConfigKeys {
		oldValue := oldNodeConfig[projectVolumeConfigKey]
		_, storageType := config.ParseDaemonStorageConfigKey(projectVolumeConfigKey)
		err := projectStorageVolumeChange(s, oldValue, nodeChanged[projectVolumeConfigKey], storageType)
		if err != nil {
			return fmt.Errorf("Failed setting local config %q: %w", projectVolumeConfigKey, err)
		}
	}

	if bgpChanged {
		address := newNodeConfig.BGPAddress()
		asn := newClusterConfig.BGPASN()
		routerid := newNodeConfig.BGPRouterID()

		if asn > math.MaxUint32 {
			return errors.New("Cannot convert BGP ASN to uint32: Upper bound exceeded")
		}

		err := s.BGP.Configure(address, uint32(asn), net.ParseIP(routerid))
		if err != nil {
			return fmt.Errorf("Failed reconfiguring BGP: %w", err)
		}
	}

	if dnsChanged {
		address := newNodeConfig.DNSAddress()

		err := s.DNS.Reconfigure(address)
		if err != nil {
			return fmt.Errorf("Failed reconfiguring DNS: %w", err)
		}
	}

	if lokiChanged {
		lokiURL, lokiCheckReady, lokiUsername, lokiPassword, lokiCACert, lokiInstance, lokiLoglevel, lokiLabels, lokiTypes := newClusterConfig.LokiServer()

		if lokiURL == "" || lokiLoglevel == "" || len(lokiTypes) == 0 {
			if d.lokiClient != nil {
				// Emit "monitoring disabled" security event, since loki configuration is being unset.
				// This should be the last log entry that is sent to loki.
				d.events.SendSecurity(security.SysMonitorDisabled.ServerEvent(security.LevelWarning, "Loki monitoring disabled"))
			}

			d.internalListener.RemoveHandler("loki")
			if d.lokiClient != nil {
				d.lokiClient.Stop()
				d.lokiClient = nil
			}
		} else {
			err := d.setupLoki(lokiURL, lokiCheckReady, lokiUsername, lokiPassword, lokiCACert, lokiInstance, lokiLoglevel, lokiLabels, lokiTypes)
			if err != nil {
				return err
			}
		}
	}

	if acmeCAURLChanged || acmeDomainChanged {
		err := autoRenewCertificate(s.ShutdownCtx, d, acmeCAURLChanged)
		if err != nil {
			return err
		}
	}

	if oidcChanged {
		oidcIssuer, oidcClientID, oidcClientSecret, oidcScopes, oidcAudience, oidcGroupsClaim, oidcDeviceClientID, emailVerificationClaim := newClusterConfig.OIDCServer()

		if oidcIssuer == "" || oidcClientID == "" {
			d.oidcVerifier.Store(nil)
		} else {
			var err error

			httpClientFunc := func() (*http.Client, error) {
				return util.HTTPClient("", d.proxy)
			}

			expiryFunc := func() string {
				d.globalConfigMu.Lock()
				defer d.globalConfigMu.Unlock()
				return d.globalConfig.OIDCSessionExpiry()
			}

			sessionHandler := dbOIDC.NewSessionHandler(d.db.Cluster, d.events, expiryFunc)
			oidcVerifier, err := oidc.NewVerifier(s.ShutdownCtx, oidcIssuer, oidcClientID, oidcClientSecret, oidcScopes, oidcAudience, oidcGroupsClaim, oidcDeviceClientID, emailVerificationClaim, newClusterConfig.ClusterUUID(), d.endpoints.NetworkAddress(), s.CoreAuthSecrets, httpClientFunc, sessionHandler)
			if err != nil {
				return fmt.Errorf("Failed creating verifier: %w", err)
			}

			d.oidcVerifier.Store(oidcVerifier)
		}
	}

	if syslogSocketChanged {
		err := d.setupSyslogSocket(newNodeConfig.SyslogSocket())
		if err != nil {
			return err
		}
	}

	// Cancel any operations of CA-signed clients that are no longer trusted, once the whole change has applied.
	if trustCAChanged {
		go d.operationAccess.sweep(d.shutdownCtx)
	}

	return nil
}
