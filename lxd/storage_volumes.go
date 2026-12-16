package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/canonical/lxd/lxd/archive"
	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/backup"
	lxdCluster "github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/locking"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	storageDrivers "github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/filter"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/version"
	"github.com/canonical/lxd/shared/ws"
)

var storageVolumesCmd = APIEndpoint{
	Path:            "storage-volumes",
	MetricsType:     entity.TypeStoragePool,
	ProjectSpecific: true,

	Get: APIEndpointAction{Handler: storagePoolVolumesGet, AccessHandler: allowAuthenticated, AllProjectsMode: allProjectsModeDisallowRestrictedTLSClients},
}

var storageVolumesTypeCmd = APIEndpoint{
	Path:            "storage-volumes/{type}",
	MetricsType:     entity.TypeStoragePool,
	ProjectSpecific: true,

	Get: APIEndpointAction{Handler: storagePoolVolumesGet, AccessHandler: allowAuthenticated, AllProjectsMode: allProjectsModeDisallowRestrictedTLSClients},
}

var storagePoolVolumesCmd = APIEndpoint{
	Path:            "storage-pools/{poolName}/volumes",
	MetricsType:     entity.TypeStoragePool,
	ProjectSpecific: true,

	Get:  APIEndpointAction{Handler: storagePoolVolumesGet, AccessHandler: allowAuthenticated, AllProjectsMode: allProjectsModeDisallowRestrictedTLSClients},
	Post: APIEndpointAction{Handler: storagePoolVolumesPost, AccessHandler: storagePoolVolumeTypePostAccessHandler, ContentTypes: []string{"application/json", "application/octet-stream"}},
}

var storagePoolVolumesTypeCmd = APIEndpoint{
	Path:            "storage-pools/{poolName}/volumes/{type}",
	MetricsType:     entity.TypeStoragePool,
	ProjectSpecific: true,

	Get:  APIEndpointAction{Handler: storagePoolVolumesGet, AccessHandler: allowAuthenticated, AllProjectsMode: allProjectsModeDisallowRestrictedTLSClients},
	Post: APIEndpointAction{Handler: storagePoolVolumesPost, AccessHandler: storagePoolVolumeTypePostAccessHandler, ContentTypes: []string{"application/json", "application/octet-stream"}},
}

var storagePoolVolumeTypeCmd = APIEndpoint{
	Path:            "storage-pools/{poolName}/volumes/{type}/{volumeName}",
	MetricsType:     entity.TypeStoragePool,
	ProjectSpecific: true,

	Delete: APIEndpointAction{Handler: storagePoolVolumeDelete, AccessHandler: storagePoolVolumeTypeAccessHandler(auth.EntitlementCanDelete)},
	Get:    APIEndpointAction{Handler: storagePoolVolumeGet, AccessHandler: storagePoolVolumeTypeAccessHandler(auth.EntitlementCanView)},
	Patch:  APIEndpointAction{Handler: storagePoolVolumePatch, AccessHandler: storagePoolVolumeTypeAccessHandler(auth.EntitlementCanEdit)},
	Post:   APIEndpointAction{Handler: storagePoolVolumePost, AccessHandler: storagePoolVolumeTypeAccessHandler(auth.EntitlementCanEdit)},
	Put:    APIEndpointAction{Handler: storagePoolVolumePut, AccessHandler: storagePoolVolumeTypeAccessHandler(auth.EntitlementCanEdit)},
}

func storagePoolVolumeTypePostAccessHandler(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// Get the effective project. Only custom volumes can be created via this API.
	effectiveProject, err := project.StorageVolumeProject(s.DB.Cluster, request.ProjectParam(r), cluster.StoragePoolVolumeTypeCustom)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed getting effective project name: %w", err))
	}

	request.SetContextValue(r, request.CtxEffectiveProjectName, effectiveProject)
	err = checkRequestPermission(s, r, entity.ProjectURL(effectiveProject), auth.EntitlementCanCreateStorageVolumes)
	if err != nil {
		return response.SmartError(err)
	}

	return response.EmptySyncResponse
}

// storagePoolVolumeTypeAccessHandler returns an access handler which checks the given entitlement on a storage volume.
func storagePoolVolumeTypeAccessHandler(entitlement auth.Entitlement) func(d *Daemon, r *http.Request) response.Response {
	return func(d *Daemon, r *http.Request) response.Response {
		s := d.State()

		err := checkStoragePoolVolumeTypeAccess(s, r, entitlement)
		if err != nil {
			return response.SmartError(err)
		}

		return response.EmptySyncResponse
	}
}

// checkStoragePoolVolumeTypeAccess checks the given entitlement on a storage volume, snapshot, or backup.
// If the check is successful, returns nil, otherwise returns an error.
func checkStoragePoolVolumeTypeAccess(s *state.State, r *http.Request, entitlement auth.Entitlement) error {
	err := addStoragePoolVolumeDetailsToRequestContext(s, r)
	if err != nil {
		return err
	}

	details, err := request.GetContextValue[storageVolumeDetails](r.Context(), ctxStorageVolumeDetails)
	if err != nil {
		return err
	}

	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return err
	}

	var isBackupOrSnapshot bool
	var u *api.URL
	switch {
	case details.snapshotName != "":
		u = entity.StorageVolumeSnapshotURL(effectiveProjectName, details.location, details.pool.Name(), details.volumeTypeName, details.volumeName, details.snapshotName)
		isBackupOrSnapshot = true
	case details.backupName != "":
		u = entity.StorageVolumeBackupURL(effectiveProjectName, details.location, details.pool.Name(), details.volumeTypeName, details.volumeName, details.backupName)
		isBackupOrSnapshot = true
	default:
		u = entity.StorageVolumeURL(effectiveProjectName, details.location, details.pool.Name(), details.volumeTypeName, details.volumeName)
	}

	err = checkRequestPermission(s, r, u, entitlement)
	if err != nil {
		return err
	}

	// If the volume is located here, check whether it is a daemon storage volume.
	// Daemon storage volumes are always custom volumes in the default project.
	// The location is empty when not clustered.
	isLocal := details.location == "" || details.location == s.ServerName
	if isLocal && details.volumeType == cluster.StoragePoolVolumeTypeCustom && effectiveProjectName == api.ProjectDefaultName {
		usedByDaemon, err := storagePools.VolumeUsedByDaemon(s, details.pool.Name(), details.volumeName)
		if err != nil {
			return fmt.Errorf("Failed checking if volume is in use by daemon: %w", err)
		}

		// Anyone who can view a daemon volume may see that it exists, but its backups and snapshots
		// and any other action require server administrator permissions.
		if usedByDaemon && (entitlement != auth.EntitlementCanView || isBackupOrSnapshot) {
			err = checkRequestPermission(s, r, entity.ServerURL(), auth.EntitlementCanEdit)
			if err != nil {
				return err
			}

			if isBackupOrSnapshot || slices.Contains([]auth.Entitlement{auth.EntitlementCanManageBackups, auth.EntitlementCanManageSnapshots}, entitlement) {
				return api.NewStatusError(http.StatusBadRequest, "Volume is in use by daemon and does not have backups or snapshots")
			}
		}
	}

	return nil
}

// swagger:operation GET /1.0/storage-volumes storage storage_volumes_get
//
//  Get the storage volumes
//
//  Returns a list of storage volumes (URLs).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: query
//      name: all-projects
//      description: Indicates whether volumes from all projects should be returned
//      type: bool
//      example: true
//    - in: query
//      name: target
//      description: Cluster member name
//      type: string
//      example: lxd01
//    - in: query
//      name: filter
//      description: Collection filter
//      type: string
//      example: default
//  responses:
//    "200":
//      description: API endpoints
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
//            type: array
//            description: List of endpoints
//            items:
//              type: string
//            example: |-
//              [
//                "/1.0/storage-pools/local/volumes/container/a1",
//                "/1.0/storage-pools/local/volumes/container/a2",
//                "/1.0/storage-pools/local/volumes/custom/backups",
//                "/1.0/storage-pools/local/volumes/custom/images"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-volumes?recursion=1 storage storage_pool_volumes_get_recursion1
//
//  Get the storage volumes
//
//  Returns a list of storage volumes (structs).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: query
//      name: all-projects
//      description: Indicates whether volumes from all projects should be returned
//      type: bool
//      example: true
//    - in: query
//      name: target
//      description: Cluster member name
//      type: string
//      example: lxd01
//    - in: query
//      name: filter
//      description: Collection filter
//      type: string
//      example: default
//  responses:
//    "200":
//      description: API endpoints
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
//            type: array
//            description: List of storage volumes
//            items:
//              $ref: "#/definitions/StorageVolume"
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-volumes/{type} storage storage_pool_volumes_type_get
//
//  Get the storage volumes
//
//  Returns a list of storage volumes (URLs) (type specific endpoint).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: query
//      name: all-projects
//      description: Indicates whether volumes from all projects should be returned
//      type: bool
//      example: true
//    - in: query
//      name: target
//      description: Cluster member name
//      type: string
//      example: lxd01
//  responses:
//    "200":
//      description: API endpoints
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
//            type: array
//            description: List of endpoints
//            items:
//              type: string
//            example: |-
//              [
//                "/1.0/storage-pools/local/volumes/custom/backups",
//                "/1.0/storage-pools/local/volumes/custom/images"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-volumes/{type}?recursion=1 storage storage_pool_volumes_type_get_recursion1
//
//	Get the storage volumes
//
//	Returns a list of storage volumes (structs) (type specific endpoint).
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: query
//	    name: all-projects
//	    description: Indicates whether volumes from all projects should be returned
//	    type: bool
//	    example: true
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	responses:
//	  "200":
//	    description: API endpoints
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
//	          type: array
//	          description: List of storage volumes
//	          items:
//	            $ref: "#/definitions/StorageVolume"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-pools/{poolName}/volumes storage storage_pool_volumes_get
//
//  Get the storage volumes
//
//  Returns a list of storage volumes (URLs).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: query
//      name: all-projects
//      description: Indicates whether volumes from all projects should be returned
//      type: bool
//      example: true
//    - in: query
//      name: target
//      description: Cluster member name
//      type: string
//      example: lxd01
//    - in: query
//      name: filter
//      description: Collection filter
//      type: string
//      example: default
//  responses:
//    "200":
//      description: API endpoints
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
//            type: array
//            description: List of endpoints
//            items:
//              type: string
//            example: |-
//              [
//                "/1.0/storage-pools/local/volumes/container/a1",
//                "/1.0/storage-pools/local/volumes/container/a2",
//                "/1.0/storage-pools/local/volumes/custom/backups",
//                "/1.0/storage-pools/local/volumes/custom/images"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-pools/{poolName}/volumes?recursion=1 storage storage_pool_volumes_get_recursion1
//
//  Get the storage volumes
//
//  Returns a list of storage volumes (structs).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: query
//      name: all-projects
//      description: Indicates whether volumes from all projects should be returned
//      type: bool
//      example: true
//    - in: query
//      name: target
//      description: Cluster member name
//      type: string
//      example: lxd01
//    - in: query
//      name: filter
//      description: Collection filter
//      type: string
//      example: default
//  responses:
//    "200":
//      description: API endpoints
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
//            type: array
//            description: List of storage volumes
//            items:
//              $ref: "#/definitions/StorageVolume"
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-pools/{poolName}/volumes/{type} storage storage_pool_volumes_type_get
//
//  Get the storage volumes
//
//  Returns a list of storage volumes (URLs) (type specific endpoint).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: query
//      name: all-projects
//      description: Indicates whether volumes from all projects should be returned
//      type: bool
//      example: true
//    - in: query
//      name: target
//      description: Cluster member name
//      type: string
//      example: lxd01
//  responses:
//    "200":
//      description: API endpoints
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
//            type: array
//            description: List of endpoints
//            items:
//              type: string
//            example: |-
//              [
//                "/1.0/storage-pools/local/volumes/custom/backups",
//                "/1.0/storage-pools/local/volumes/custom/images"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/storage-pools/{poolName}/volumes/{type}?recursion=1 storage storage_pool_volumes_type_get_recursion1
//
//	Get the storage volumes
//
//	Returns a list of storage volumes (structs) (type specific endpoint).
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: query
//	    name: all-projects
//	    description: Indicates whether volumes from all projects should be returned
//	    type: bool
//	    example: true
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	responses:
//	  "200":
//	    description: API endpoints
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
//	          type: array
//	          description: List of storage volumes
//	          items:
//	            $ref: "#/definitions/StorageVolume"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumesGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	targetMember := request.QueryParam(r, "target")
	memberSpecific := targetMember != ""

	poolName := r.PathValue("poolName")

	// Detect if we want to also return entitlements for each volume.
	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeStorageVolume, true)
	if err != nil {
		return response.SmartError(err)
	}

	// Check if current route is in /1.0/storage-volumes
	allPools := poolName == ""

	// Get the name of the volume type.
	volumeTypeName := r.PathValue("type")
	// Convert volume type name to internal integer representation if requested.
	var volumeType cluster.StoragePoolVolumeType
	if volumeTypeName != "" {
		volumeType, err = cluster.StoragePoolVolumeTypeFromName(volumeTypeName)
		if err != nil {
			return response.BadRequest(err)
		}
	}

	filterStr := r.FormValue("filter")
	clauses, err := filter.Parse(filterStr, filter.QueryOperatorSet())
	if err != nil {
		return response.SmartError(fmt.Errorf("Invalid filter: %w", err))
	}

	var poolID int64

	if !allPools {
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			poolID, err = tx.GetStoragePoolID(ctx, poolName)

			return err
		})
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Detect project mode.
	requestProjectName, allProjects, err := request.ProjectParams(r)
	if err != nil {
		return response.SmartError(err)
	}

	var dbVolumes []*db.StorageVolume
	var projectImages []string
	var customVolProjectName string

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		if !allProjects {
			dbProject, err := cluster.GetProject(ctx, tx.Tx(), requestProjectName)
			if err != nil {
				return err
			}

			p, err := dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			// The project name used for custom volumes varies based on whether the
			// project has the features.storage.volumes feature enabled.
			customVolProjectName = project.StorageVolumeProjectFromRecord(p, cluster.StoragePoolVolumeTypeCustom)

			projectImages, err = tx.GetImagesFingerprints(ctx, requestProjectName, false)
			if err != nil {
				return err
			}
		}

		filters := make([]db.StorageVolumeFilter, 0)

		for i := range supportedVolumeTypes {
			supportedVolType := supportedVolumeTypes[i] // Local variable for use as pointer below.

			if volumeTypeName != "" && supportedVolType != volumeType {
				continue // Only include the requested type if specified.
			}

			switch supportedVolType {
			case cluster.StoragePoolVolumeTypeCustom:
				volTypeCustom := cluster.StoragePoolVolumeTypeCustom
				filter := db.StorageVolumeFilter{
					Type: &volTypeCustom,
				}

				if !allProjects {
					filter.Project = &customVolProjectName
				}

				filters = append(filters, filter)
			case cluster.StoragePoolVolumeTypeImage:
				// Image volumes are effectively a cache and are always linked to default project.
				// We filter the ones relevant to requested project below after the query has run.
				volTypeImage := cluster.StoragePoolVolumeTypeImage
				filters = append(filters, db.StorageVolumeFilter{
					Type: &volTypeImage,
				})
			default:
				// Include instance volume types using the specified project.
				filter := db.StorageVolumeFilter{
					Type: &supportedVolType,
				}

				if !allProjects {
					filter.Project = &requestProjectName
				}

				filters = append(filters, filter)
			}
		}

		if allPools {
			dbVolumes, err = tx.GetStorageVolumes(ctx, memberSpecific, filters...)
			if err != nil {
				return fmt.Errorf("Failed loading storage volumes: %w", err)
			}

			return err
		}

		for i := range filters {
			filters[i].PoolID = &poolID
		}

		dbVolumes, err = tx.GetStorageVolumes(ctx, memberSpecific, filters...)
		if err != nil {
			return fmt.Errorf("Failed loading storage volumes: %w", err)
		}

		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	volumeUsers := storagePools.NewVolumeUsers(s)

	// Pre-fill UsedBy if using filtering.
	if clauses != nil && len(clauses.Clauses) > 0 {
		for i, vol := range dbVolumes {
			volumeUsedBy, err := storagePoolVolumeUsedByGet(r.Context(), requestProjectName, vol, volumeUsers)
			if err != nil {
				return response.InternalError(err)
			}

			dbVolumes[i].UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, volumeUsedBy)
		}
	}

	// Filter the results.
	dbVolumes, err = filterVolumes(dbVolumes, clauses, allProjects, projectImages)
	if err != nil {
		return response.SmartError(err)
	}

	// Sort by type then volume name.
	sort.SliceStable(dbVolumes, func(i, j int) bool {
		volA := dbVolumes[i]
		volB := dbVolumes[j]

		if volA.Type != volB.Type {
			return dbVolumes[i].Type < dbVolumes[j].Type
		}

		return volA.Name < volB.Name
	})

	// If we're requesting for just one project, set the effective project name of volumes in this project.
	if !allProjects {
		request.SetContextValue(r, request.CtxEffectiveProjectName, customVolProjectName)
	}

	userHasPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), auth.EntitlementCanView, entity.TypeStorageVolume)
	if err != nil {
		return response.SmartError(err)
	}

	recursion, _ := util.IsRecursionRequest(r)
	if recursion > 0 {
		volumes := make([]*api.StorageVolume, 0, len(dbVolumes))
		urlToVolume := make(map[*api.URL]auth.EntitlementReporter)
		for _, dbVol := range dbVolumes {
			vol := &dbVol.StorageVolume

			volumeName, _, _ := api.GetParentAndSnapshotName(vol.Name)
			if !userHasPermission(entity.StorageVolumeURL(vol.Project, vol.Location, dbVol.Pool, dbVol.Type, volumeName)) {
				continue
			}

			// Fill in UsedBy if we haven't previously done so.
			if clauses == nil || len(clauses.Clauses) == 0 {
				volumeUsedBy, err := storagePoolVolumeUsedByGet(r.Context(), requestProjectName, dbVol, volumeUsers)
				if err != nil {
					return response.InternalError(err)
				}

				vol.UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, volumeUsedBy)
			}

			volumes = append(volumes, vol)
			urlToVolume[entity.StorageVolumeURL(vol.Project, vol.Location, vol.Pool, vol.Type, vol.Name)] = vol
		}

		if len(withEntitlements) > 0 {
			err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeStorageVolume, withEntitlements, urlToVolume)
			if err != nil {
				return response.SmartError(err)
			}
		}

		return response.SyncResponse(true, volumes)
	}

	urls := make([]string, 0, len(dbVolumes))
	for _, dbVol := range dbVolumes {
		volumeName, _, _ := api.GetParentAndSnapshotName(dbVol.Name)

		if !userHasPermission(entity.StorageVolumeURL(dbVol.Project, dbVol.Location, dbVol.Pool, dbVol.Type, volumeName)) {
			continue
		}

		urls = append(urls, dbVol.StorageVolume.URL(version.APIVersion).String())
	}

	return response.SyncResponse(true, urls)
}

// filterVolumes returns a filtered list of volumes that match the given clauses.
func filterVolumes(volumes []*db.StorageVolume, clauses *filter.ClauseSet, allProjects bool, filterProjectImages []string) ([]*db.StorageVolume, error) {
	// FilterStorageVolume is for filtering purpose only.
	// It allows to filter snapshots by using default filter mechanism.
	type FilterStorageVolume struct {
		api.StorageVolume `yaml:",inline"`
		Snapshot          string `yaml:"snapshot"`
	}

	filtered := []*db.StorageVolume{}
	var clauseSet filter.ClauseSet
	if clauses != nil {
		clauseSet = *clauses
	}

	for _, volume := range volumes {
		// Filter out image volumes that are not used by this project.
		if volume.Type == cluster.StoragePoolVolumeTypeNameImage && !allProjects && !slices.Contains(filterProjectImages, volume.Name) {
			continue
		}

		tmpVolume := FilterStorageVolume{
			StorageVolume: volume.StorageVolume,
			Snapshot:      strconv.FormatBool(strings.Contains(volume.Name, shared.SnapshotDelimiter)),
		}

		match, err := filter.Match(tmpVolume, clauseSet)
		if err != nil {
			return nil, err
		}

		if !match {
			continue
		}

		filtered = append(filtered, volume)
	}

	return filtered, nil
}

// swagger:operation POST /1.0/storage-pools/{poolName}/volumes storage storage_pool_volumes_post
//
//	Add a storage volume
//
//	Creates a new storage volume.
//	Will return an empty sync response on simple volume creation but an operation on copy or migration.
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
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: volume
//	    description: Storage volume
//	    required: true
//	    schema:
//	      $ref: "#/definitions/StorageVolumesPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"

// swagger:operation POST /1.0/storage-pools/{poolName}/volumes/{type} storage storage_pool_volumes_type_post
//
//	Add a storage volume
//
//	Creates a new storage volume (type specific endpoint).
//	Will return an empty sync response on simple volume creation but an operation on copy or migration.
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
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: volume
//	    description: Storage volume
//	    required: true
//	    schema:
//	      $ref: "#/definitions/StorageVolumesPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumesPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	poolName := r.PathValue("poolName")
	requestProjectName := request.ProjectParam(r)
	projectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	// If we're getting binary content, process separately.
	if r.Header.Get("Content-Type") == "application/octet-stream" {
		switch r.Header.Get("X-LXD-type") {
		case "iso":
			return createStoragePoolVolumeFromISO(s, r, requestProjectName, projectName, r.Body, poolName, r.Header.Get("X-LXD-name"))
		case "tar":
			return createStoragePoolVolumeFromTarball(s, r, requestProjectName, projectName, r.Body, poolName, r.Header.Get("X-LXD-name"))
		default:
			return createStoragePoolVolumeFromBackup(s, r, requestProjectName, projectName, r.Body, poolName, r.Header.Get("X-LXD-name"))
		}
	}

	req := api.StorageVolumesPost{}

	// Parse the request. The router exempts octet-stream uploads from the body size limit, so bound
	// the JSON decode here to limit a parameterized octet-stream body that reaches this decoder.
	err = json.NewDecoder(shared.MaxBytesReader(r.Body, requestSizeLimit)).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Check new volume name is valid.
	err = storageDrivers.ValidVolumeName(req.Name)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid volume name %q: %w", req.Name, err))
	}

	// Backward compatibility.
	if req.ContentType == "" {
		req.ContentType = cluster.StoragePoolVolumeContentTypeNameFS
	}

	_, err = cluster.StoragePoolVolumeContentTypeFromName(req.ContentType)
	if err != nil {
		return response.BadRequest(err)
	}

	// Handle being called through the typed URL.
	if r.PathValue("type") != "" {
		req.Type = r.PathValue("type")
	}

	// We currently only allow to create storage volumes of type storagePoolVolumeTypeCustom.
	// So check, that nothing else was requested.
	if req.Type != cluster.StoragePoolVolumeTypeNameCustom {
		return response.BadRequest(fmt.Errorf("Currently not allowed to create storage volumes of type %q", req.Type))
	}

	// Backward compatibility: a request that names a source volume but omits the source type is a copy.
	// Normalize it here so the source authorization check below and the switch arm that performs the
	// copy both observe the same source type. Otherwise a request that omits the source type reaches the
	// copy code path (via the empty case of the switch below) without the source volume's can_view check.
	if req.Source.Type == "" && req.Source.Name != "" {
		req.Source.Type = api.SourceTypeCopy
	}

	if req.Source.Type == api.SourceTypeCopy {
		if req.Source.Name == "" {
			return response.BadRequest(errors.New("No source volume name supplied"))
		}

		if req.Source.Project == "" {
			req.Source.Project = requestProjectName
		}

		sourceProjectName, err := project.StorageVolumeProject(s.DB.Cluster, req.Source.Project, cluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return response.SmartError(err)
		}

		var sourceURL *api.URL
		sourceVolumeName, snapshotName, isSnapshot := api.GetParentAndSnapshotName(req.Source.Name)
		if isSnapshot {
			sourceURL = entity.StorageVolumeSnapshotURL(sourceProjectName, req.Source.Location, req.Source.Pool, req.Type, sourceVolumeName, snapshotName)
		} else {
			sourceURL = entity.StorageVolumeURL(sourceProjectName, req.Source.Location, req.Source.Pool, req.Type, req.Source.Name)
		}

		err = s.Authorizer.CheckPermission(r.Context(), sourceURL, auth.EntitlementCanView)
		if err != nil {
			return response.SmartError(err)
		}
	}

	var poolID int64
	var dbVolume *db.StorageVolume

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		poolID, err = tx.GetStoragePoolID(ctx, poolName)
		if err != nil {
			return err
		}

		// Check if destination volume exists.
		dbVolume, err = tx.GetStoragePoolVolume(ctx, poolID, projectName, cluster.StoragePoolVolumeTypeCustom, req.Name, true)
		if err != nil && !response.IsNotFoundError(err) {
			return err
		}

		err = limits.AllowVolumeCreation(ctx, s.GlobalConfig, tx, projectName, poolName, req)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	} else if dbVolume != nil && !req.Source.Refresh {
		return response.Conflict(errors.New("Volume by that name already exists"))
	}

	if dbVolume != nil {
		// A refresh overwrites an existing volume, so require permission to edit it.
		targetURL := entity.StorageVolumeURL(dbVolume.Project, dbVolume.Location, dbVolume.Pool, dbVolume.Type, dbVolume.Name)

		err = checkRequestPermission(s, r, targetURL, auth.EntitlementCanEdit)
		if err != nil {
			return response.SmartError(err)
		}

		// Reject mismatched migration refreshes before starting the migration or syncing snapshots.
		if req.Source.Type == api.SourceTypeMigration && dbVolume.ContentType != req.ContentType {
			return response.BadRequest(fmt.Errorf("Custom volume %q has content type %q on the target but %q on the source", dbVolume.Name, dbVolume.ContentType, req.ContentType))
		}

		// A refresh must not overwrite a volume used for daemon storage on this member.
		err = storagePoolVolumeCheckNotUsedByDaemon(s, projectName, poolName, req.Name)
		if err != nil {
			return response.SmartError(err)
		}
	} else {
		// Nothing to refresh, so the request can only create a volume.
		req.Source.Refresh = false
	}

	// Check if we need to switch to migration
	serverName := s.ServerName
	var nodeAddress string

	if s.ServerClustered && target != "" && (req.Source.Location != "" && serverName != req.Source.Location) {
		err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			nodeInfo, err := tx.GetNodeByName(ctx, req.Source.Location)
			if err != nil {
				return err
			}

			nodeAddress = nodeInfo.Address

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		if nodeAddress == "" {
			return response.BadRequest(errors.New("The source is currently offline"))
		}

		return clusterCopyCustomVolumeInternal(s, r, nodeAddress, requestProjectName, projectName, poolName, &req)
	}

	switch req.Source.Type {
	case "":
		// Makes no sense to create an empty ISO volume.
		if req.ContentType == "iso" {
			return response.BadRequest(errors.New("Creation of empty iso volumes is not allowed, either copy or import"))
		}

		return doVolumeCreateOrCopy(s, r, requestProjectName, projectName, poolName, &req)
	case api.SourceTypeCopy:
		sourceProjectName, err := project.StorageVolumeProject(s.DB.Cluster, req.Source.Project, cluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return response.SmartError(err)
		}

		err = storagePoolVolumeCheckNotUsedByDaemon(s, sourceProjectName, req.Source.Pool, req.Source.Name)
		if err != nil {
			return response.SmartError(err)
		}

		if dbVolume != nil {
			return doCustomVolumeRefresh(s, r, requestProjectName, projectName, poolName, &req)
		}

		return doVolumeCreateOrCopy(s, r, requestProjectName, projectName, poolName, &req)
	case api.SourceTypeMigration:
		return doVolumeMigration(s, r, requestProjectName, projectName, poolName, &req)
	default:
		return response.BadRequest(fmt.Errorf("Unknown source type %q", req.Source.Type))
	}
}

func clusterCopyCustomVolumeInternal(s *state.State, r *http.Request, sourceAddress string, requestProjectName string, projectName string, poolName string, req *api.StorageVolumesPost) response.Response {
	client, err := lxdCluster.Connect(r.Context(), sourceAddress, s.Endpoints.NetworkCert(), s.ServerCert(), false)
	if err != nil {
		return response.SmartError(err)
	}

	// A snapshot can only be a migration source through its own endpoint.
	var sourceURL *api.URL
	var pullReq any
	srcVolParentName, srcVolSnapName, srcIsSnapshot := api.GetParentAndSnapshotName(req.Source.Name)
	if srcIsSnapshot {
		sourceURL = api.NewURL().Path(version.APIVersion, "storage-pools", req.Source.Pool, "volumes", "custom", srcVolParentName, "snapshots", srcVolSnapName).Project(req.Source.Project)
		pullReq = api.StorageVolumeSnapshotPost{
			Name:      srcVolSnapName,
			Migration: true,
		}
	} else {
		sourceURL = api.NewURL().Path(version.APIVersion, "storage-pools", req.Source.Pool, "volumes", "custom", req.Source.Name).Project(req.Source.Project)
		pullReq = api.StorageVolumePost{
			Name:       req.Source.Name,
			Pool:       req.Source.Pool,
			Migration:  true,
			VolumeOnly: req.Source.VolumeOnly,
			Project:    projectName,
			Source: api.StorageVolumeSource{
				Location: req.Source.Location,
			},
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
	req.Source.Operation = "https://" + sourceAddress + api.NewURL().Path(version.APIVersion, "operations", opAPI.ID).String()
	req.Source.Websockets = websockets
	req.Source.Project = ""

	return doVolumeMigration(s, r, requestProjectName, projectName, poolName, req)
}

func doCustomVolumeRefresh(s *state.State, r *http.Request, requestProjectName string, projectName string, poolName string, req *api.StorageVolumesPost) response.Response {
	pool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return response.SmartError(err)
	}

	var srcProjectName string
	if req.Source.Project != "" {
		srcProjectName, err = project.StorageVolumeProject(s.DB.Cluster, req.Source.Project, cluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return response.SmartError(err)
		}
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		revert := revert.New()
		defer revert.Fail()

		if req.Source.Name == "" {
			return errors.New("No source volume name supplied")
		}

		// The refresh reads the source volume, which lacks the guest's writes while an overlay is left uncommitted.
		if !shared.IsSnapshot(req.Source.Name) {
			err = storagePools.CommitCustomVolumeDiskOverlay(s, req.Source.Pool, srcProjectName, req.Source.Name)
			if err != nil {
				return err
			}
		}

		err = pool.RefreshCustomVolume(ctx, projectName, srcProjectName, req.Name, req.Description, req.Config, req.Source.Pool, req.Source.Name, !req.Source.VolumeOnly, op)
		if err != nil {
			return err
		}

		revert.Success()
		return nil
	}

	// Get the source pool to determine the full URL of the volume.
	srcPool, err := storagePools.LoadByName(s, req.Source.Pool)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading source pool: %w", err))
	}

	// Set volume location in URL if clustered and on local storage.
	location := ""
	if s.ServerClustered && !srcPool.Driver().Info().Remote {
		location = req.Source.Location
	}

	var opType operationtype.Type
	var volumeURL *api.URL
	if shared.IsSnapshot(req.Source.Name) {
		opType = operationtype.VolumeSnapshotCopy
		vName, sName, _ := api.GetParentAndSnapshotName(req.Source.Name)
		volumeURL = api.NewURL().Path(version.APIVersion, "storage-pools", req.Source.Pool, "volumes", req.Type, vName, "snapshots", sName).Project(srcProjectName).Target(location)
	} else {
		opType = operationtype.VolumeCopy
		volumeURL = api.NewURL().Path(version.APIVersion, "storage-pools", req.Source.Pool, "volumes", req.Type, req.Source.Name).Project(srcProjectName).Target(location)
	}

	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		Type:        opType,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   volumeURL,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

func doVolumeCreateOrCopy(s *state.State, r *http.Request, requestProjectName string, projectName string, poolName string, req *api.StorageVolumesPost) response.Response {
	pool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return response.SmartError(err)
	}

	var srcProjectName string
	if req.Source.Project != "" {
		srcProjectName, err = project.StorageVolumeProject(s.DB.Cluster, req.Source.Project, cluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return response.SmartError(err)
		}
	}

	volumeDBContentType, err := cluster.StoragePoolVolumeContentTypeFromName(req.ContentType)
	if err != nil {
		return response.SmartError(err)
	}

	contentType := storagePools.VolumeDBContentTypeToContentType(volumeDBContentType)

	requestProjectURL := entity.ProjectURL(requestProjectName)
	var run func(ctx context.Context, op *operations.Operation) error
	var opType operationtype.Type
	var entityURL *api.URL
	metadata := make(map[string]any)
	if req.Source.Name == "" {
		opType = operationtype.VolumeCreate
		entityURL = requestProjectURL
		metadata[api.MetadataEntityURL] = api.NewURL().Path(version.APIVersion, "storage-pools", pool.Name(), "volumes", cluster.StoragePoolVolumeTypeNameCustom, req.Name).Project(requestProjectName).String()
		run = func(ctx context.Context, op *operations.Operation) error {
			return pool.CreateCustomVolume(ctx, projectName, req.Name, req.Description, req.Config, contentType, op)
		}
	} else {
		// We're copying a volume from this node.
		// When looking up the entity for the operation, we look for the volumes located on the nodes based on the target parameter.
		// If the server is clustered and the source pool is local, we need to set the target.
		srcPool, err := storagePools.LoadByName(s, req.Source.Pool)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed loading source pool: %w", err))
		}

		location := ""
		if s.ServerClustered && !srcPool.Driver().Info().Remote {
			location = req.Source.Location
		}

		if shared.IsSnapshot(req.Source.Name) {
			opType = operationtype.VolumeSnapshotCopy
			vName, sName, _ := api.GetParentAndSnapshotName(req.Source.Name)
			entityURL = entity.StorageVolumeSnapshotURL(srcProjectName, location, req.Source.Pool, req.Type, vName, sName)
		} else {
			opType = operationtype.VolumeCopy
			entityURL = entity.StorageVolumeURL(srcProjectName, location, req.Source.Pool, req.Type, req.Source.Name)
		}

		run = func(ctx context.Context, op *operations.Operation) error {
			// The copy reads the source volume, which lacks the guest's writes while an overlay is left uncommitted.
			if !shared.IsSnapshot(req.Source.Name) {
				err := storagePools.CommitCustomVolumeDiskOverlay(s, req.Source.Pool, srcProjectName, req.Source.Name)
				if err != nil {
					return err
				}
			}

			return pool.CreateCustomVolumeFromCopy(ctx, projectName, srcProjectName, req.Name, req.Description, req.Config, req.Source.Pool, req.Source.Name, !req.Source.VolumeOnly, op)
		}
	}

	// Volume copy operations potentially take a long time, so run as an async operation.
	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		Type:        opType,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   entityURL,
		Metadata:    metadata,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

func doVolumeMigration(s *state.State, r *http.Request, requestProjectName string, projectName string, poolName string, req *api.StorageVolumesPost) response.Response {
	// Validate migration mode
	if req.Source.Mode != "pull" && req.Source.Mode != "push" {
		return response.NotImplemented(fmt.Errorf("Mode %q not implemented", req.Source.Mode))
	}

	// create new certificate
	var err error
	var cert *x509.Certificate
	if req.Source.Certificate != "" {
		cert, err = shared.ParseCert([]byte(req.Source.Certificate))
		if err != nil {
			return response.InternalError(err)
		}
	}

	config, err := shared.GetTLSConfig(cert)
	if err != nil {
		return response.InternalError(err)
	}

	push := req.Source.Mode == "push"

	// Initialise migrationArgs, don't set the Storage property yet, this is done in DoStorage,
	// to avoid this function relying on the legacy storage layer.
	migrationArgs := migrationSinkArgs{
		url: req.Source.Operation,
		// BulkBufferSize is used here since this single dialer is shared across
		// all migration connections (control/fs) for this sink; the extra buffer
		// memory on the non-bulk connections is negligible given there are only a
		// handful of connections per migration operation.
		dialer: &websocket.Dialer{
			TLSClientConfig:  config,
			NetDialContext:   shared.RFC3493Dialer,
			HandshakeTimeout: time.Second * 5,
			ReadBufferSize:   ws.BulkBufferSize,
			WriteBufferSize:  ws.BulkBufferSize,
		},
		secrets:    req.Source.Websockets,
		push:       push,
		volumeOnly: req.Source.VolumeOnly,
		refresh:    req.Source.Refresh,
	}

	sink, err := newStorageMigrationSink(&migrationArgs)
	if err != nil {
		return response.InternalError(err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		// Migrations only stop when their websockets close, so close them when the operation is cancelled.
		stopOnCancel := context.AfterFunc(ctx, sink.abort)
		defer stopOnCancel()

		// And finally run the migration.
		err = sink.DoStorage(ctx, s, projectName, poolName, req, op)
		if err != nil {
			logger.Error("Error during migration sink", logger.Ctx{"err": err})
			return fmt.Errorf("Error transferring storage volume: %s", err)
		}

		return nil
	}

	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		RunHook:     run,
		Type:        operationtype.VolumeCreate,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", requestProjectName),
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "storage-pools", poolName, "volumes", req.Type, req.Name).Project(requestProjectName).String(),
		},
	}

	if push {
		args.Class = operationtype.OperationClassWebsocket
		maps.Copy(args.Metadata, sink.Metadata())
		args.ConnectHook = sink.Connect
	} else {
		args.Class = operationtype.OperationClassTask
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.SmartError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation POST /1.0/storage-pools/{poolName}/volumes/{type}/{volumeName} storage storage_pool_volume_type_post
//
//	Rename or move/migrate a storage volume
//
//	Renames, moves a storage volume between pools or migrates an instance to another server.
//
//	The returned operation metadata will vary based on what's requested.
//	For rename or move within the same server, this is a simple background operation with progress data.
//	For migration, in the push case, this will similarly be a background
//	operation with progress data, for the pull case, it will be a websocket
//	operation with a number of secrets to be passed to the target server.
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
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: migration
//	    description: Migration request
//	    schema:
//	      $ref: "#/definitions/StorageVolumePost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumePost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	details, err := request.GetContextValue[storageVolumeDetails](r.Context(), ctxStorageVolumeDetails)
	if err != nil {
		return response.SmartError(err)
	}

	if shared.IsSnapshot(details.volumeName) {
		return response.BadRequest(errors.New("Invalid volume name"))
	}

	req := api.StorageVolumePost{}

	// Parse the request.
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Check new volume name is valid.
	err = storageDrivers.ValidVolumeName(req.Name)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid volume name %q: %w", req.Name, err))
	}

	// We currently only allow to create storage volumes of type storagePoolVolumeTypeCustom.
	// So check, that nothing else was requested.
	if details.volumeTypeName != cluster.StoragePoolVolumeTypeNameCustom {
		return response.BadRequest(fmt.Errorf("Renaming storage volumes of type %q is not allowed", details.volumeTypeName))
	}

	requestProjectName := request.ProjectParam(r)
	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	targetProjectName := effectiveProjectName
	if req.Project != "" {
		targetProjectName, err = project.StorageVolumeProject(s.DB.Cluster, req.Project, cluster.StoragePoolVolumeTypeCustom)
		if err != nil {
			return response.SmartError(err)
		}

		// Check whether the effective storage project differs from the requested target project.
		// If they do it means that the requested target project doesn't have features.storage.volumes
		// and this means that the volume would effectively be moved into the default project, and so we
		// require the user explicitly indicates this by targeting it directly.
		if targetProjectName != req.Project {
			return response.BadRequest(errors.New("Target project does not have features.storage.volumes enabled"))
		}

		if targetProjectName != api.ProjectDefaultName && effectiveProjectName == targetProjectName {
			return response.BadRequest(errors.New("Project and target project are the same"))
		}

		// Check if user has permission to copy/move the volume into the effective project corresponding to the target.
		err := s.Authorizer.CheckPermission(r.Context(), entity.ProjectURL(targetProjectName), auth.EntitlementCanCreateStorageVolumes)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// We need to restore the body of the request since it has already been read, and if we
	// forwarded it now no body would be written out.
	buf := bytes.Buffer{}
	err = json.NewEncoder(&buf).Encode(req)
	if err != nil {
		return response.SmartError(err)
	}

	r.Body = shared.BytesReadCloser{Buf: &buf}

	target := request.QueryParam(r, "target")

	// Check if clustered.
	if s.ServerClustered && target != "" && req.Source.Location != "" && req.Migration {
		// The target query parameter is the destination member, so the volume is located on the source member.
		// The location is only set for local pools.
		sourceLocation := ""
		if details.location != "" {
			sourceLocation = req.Source.Location
		}

		// The access handler checked the volume at the target location, so check the volume being moved.
		err = s.Authorizer.CheckPermission(r.Context(), entity.StorageVolumeURL(effectiveProjectName, sourceLocation, details.pool.Name(), details.volumeTypeName, details.volumeName), auth.EntitlementCanEdit)
		if err != nil {
			return response.SmartError(err)
		}

		resp := forwardedResponseToNode(r.Context(), s, req.Source.Location)
		if resp != nil {
			return resp
		}

		err = storagePoolVolumeCheckNotUsedByDaemon(s, effectiveProjectName, details.pool.Name(), details.volumeName)
		if err != nil {
			return response.SmartError(err)
		}

		var targetProject *api.Project
		var targetMemberInfo *db.NodeInfo

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			p, err := cluster.GetProject(ctx, tx.Tx(), effectiveProjectName)
			if err != nil {
				return err
			}

			targetProject, err = p.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			allMembers, err := tx.GetNodes(ctx)
			if err != nil {
				return fmt.Errorf("Failed getting cluster members: %w", err)
			}

			targetMemberInfo, _, err = limits.CheckTarget(ctx, s.Authorizer, tx, targetProject, target, allMembers)
			if err != nil {
				return err
			}

			if targetMemberInfo == nil {
				return fmt.Errorf("Failed checking cluster member %q", target)
			}

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		if targetMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) {
			return response.BadRequest(errors.New("Target cluster member is offline"))
		}

		run := func(ctx context.Context, op *operations.Operation) error {
			return migrateStorageVolume(ctx, s, details.volumeName, details.pool.Name(), targetMemberInfo.Name, effectiveProjectName, req, op)
		}

		args := operations.OperationArgs{
			ProjectName: requestProjectName, // Request project may differ from effective project.
			EntityURL:   api.NewURL().Path(version.APIVersion, "storage-pools", details.pool.Name(), "volumes", "custom", details.volumeName).Project(effectiveProjectName).Target(sourceLocation),
			Type:        operationtype.VolumeMigrate,
			Class:       operationtype.OperationClassTask,
			RunHook:     run,
		}

		op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
		if err != nil {
			return response.InternalError(err)
		}

		return response.OperationResponse(op)
	}

	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	// If source is set, we know the source and the target, and therefore don't need this function to figure out where to forward the request to.
	if req.Source.Location == "" {
		resp := forwardedResponseIfVolumeIsRemote(r.Context(), s)
		if resp != nil {
			return resp
		}
	}

	// This is a migration request so send back requested secrets.
	if req.Migration {
		// Migration sources are used for both cross-member copies and moves.
		err = storagePoolVolumeCheckNotUsedByDaemon(s, effectiveProjectName, details.pool.Name(), details.volumeName)
		if err != nil {
			return response.SmartError(err)
		}

		return storagePoolVolumeTypePostMigration(s, r, requestProjectName, effectiveProjectName, details, req)
	}

	// Retrieve ID of the storage pool (and check if the storage pool exists).
	var targetPoolID int64
	var targetPoolName string

	if req.Pool != "" {
		targetPoolName = req.Pool
	} else {
		targetPoolName = details.pool.Name()
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		targetPoolID, err = tx.GetStoragePoolID(ctx, targetPoolName)

		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Check that the name isn't already in use.
		_, err = tx.GetStoragePoolNodeVolumeID(ctx, targetProjectName, req.Name, details.volumeType, targetPoolID)

		return err
	})
	if !response.IsNotFoundError(err) {
		if err != nil {
			return response.InternalError(err)
		}

		return response.Conflict(errors.New("Volume by that name already exists"))
	}

	// Check if the daemon itself is using it.
	used, err := storagePools.VolumeUsedByDaemon(s, details.pool.Name(), details.volumeName)
	if err != nil {
		return response.SmartError(err)
	}

	if used {
		return response.SmartError(errors.New("Volume is used by LXD itself and cannot be renamed"))
	}

	var dbVolume *db.StorageVolume
	var volumeNotFound bool
	var targetIsSet bool

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, details.pool.ID(), effectiveProjectName, details.volumeType, details.volumeName, true)
		if err != nil {
			// Check if the user provided an incorrect target query parameter and return a helpful error message.
			_, volumeNotFound = api.StatusErrorMatch(err, http.StatusNotFound)
			targetIsSet = r.URL.Query().Get("target") != ""

			return err
		}

		return nil
	})
	if err != nil {
		if s.ServerClustered && targetIsSet && volumeNotFound {
			return response.NotFound(errors.New("Storage volume not found on this cluster member"))
		}

		return response.SmartError(err)
	}

	if effectiveProjectName != targetProjectName {
		err = storagePoolVolumeCheckNotUsed(r.Context(), s, effectiveProjectName, dbVolume)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Check if a running instance is using it.
	err = storagePools.VolumeUsedByInstanceDevices(s, details.pool.Name(), effectiveProjectName, &dbVolume.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		inst, err := instance.Load(s, dbInst, project)
		if err != nil {
			return err
		}

		if inst.IsRunning() {
			return errors.New("Volume is still in use by running instances")
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Detect a rename request.
	if (req.Pool == "" || req.Pool == details.pool.Name()) && (effectiveProjectName == targetProjectName) {
		return storagePoolVolumeTypePostRename(s, r, details, effectiveProjectName, &dbVolume.StorageVolume, req)
	}

	// Otherwise this is a move request.
	return storagePoolVolumeTypePostMove(s, r, details, effectiveProjectName, targetProjectName, &dbVolume.StorageVolume, req)
}

func migrateStorageVolume(ctx context.Context, s *state.State, sourceVolumeName string, sourcePoolName string, targetNode string, projectName string, req api.StorageVolumePost, op *operations.Operation) error {
	if targetNode == req.Source.Location {
		return errors.New("Target must be different than storage volumes' current location")
	}

	var err error
	var srcMember, newMember db.NodeInfo

	// If the source member is online then get its address so we can connect to it and see if the
	// instance is running later.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		srcMember, err = tx.GetNodeByName(ctx, req.Source.Location)
		if err != nil {
			return fmt.Errorf("Failed getting current cluster member of storage volume %q", req.Source.Name)
		}

		newMember, err = tx.GetNodeByName(ctx, targetNode)
		if err != nil {
			return fmt.Errorf("Failed loading new cluster member for storage volume: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	srcPool, err := storagePools.LoadByName(s, sourcePoolName)
	if err != nil {
		return fmt.Errorf("Failed loading storage volume storage pool: %w", err)
	}

	f, err := storageVolumePostClusteringMigrate(s, srcPool, projectName, sourceVolumeName, req.Pool, req.Project, req.Name, srcMember, newMember, req.VolumeOnly)
	if err != nil {
		return err
	}

	return f(ctx, op)
}

func storageVolumePostClusteringMigrate(s *state.State, srcPool storagePools.Pool, srcProjectName string, srcVolumeName string, newPoolName string, newProjectName string, newVolumeName string, srcMember db.NodeInfo, newMember db.NodeInfo, volumeOnly bool) (func(ctx context.Context, op *operations.Operation) error, error) {
	srcMemberOffline := srcMember.Name != s.ServerName && srcMember.IsOffline(s.GlobalConfig.OfflineThreshold())

	// Make sure that the source member is online if we end up being called from another member after a
	// redirection due to the source member being offline.
	if srcMemberOffline {
		return nil, errors.New("The cluster member hosting the storage volume is offline")
	}

	// Load the source volume so its config, description, and content type are preserved on the destination.
	srcVol, err := storagePools.VolumeDBGet(srcPool, srcProjectName, srcVolumeName, storageDrivers.VolumeTypeCustom)
	if err != nil {
		return nil, fmt.Errorf("Failed loading source storage volume: %w", err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		if newVolumeName == "" {
			newVolumeName = srcVolumeName
		}

		networkCert := s.Endpoints.NetworkCert()

		// Connect to the destination member, i.e. the member to migrate the custom volume to.
		// Use the notify argument to indicate to the destination that we are moving a custom volume between
		// cluster members.
		dest, err := lxdCluster.Connect(ctx, newMember.Address, networkCert, s.ServerCert(), true)
		if err != nil {
			return fmt.Errorf("Failed connecting to destination server %q: %w", newMember.Address, err)
		}

		dest = dest.UseTarget(newMember.Name).UseProject(srcProjectName)

		srcMigration, err := newStorageMigrationSource(volumeOnly, nil)
		if err != nil {
			return fmt.Errorf("Failed setting up storage volume migration on source: %w", err)
		}

		run := func(ctx context.Context, op *operations.Operation) error {
			// Migrations do not currently cancel via context.
			// The only way to cancel them is by disconnecting the websocket.
			// This goroutine disconnects the migration websocket if the context is cancelled before the migration is complete.
			done := make(chan struct{})
			defer close(done)

			go func() {
				select {
				case <-done:
					return
				case <-ctx.Done():
					srcMigration.abort()
				}
			}()

			err = srcMigration.DoStorage(ctx, s, srcProjectName, srcPool.Name(), srcVolumeName, op)
			if err != nil {
				return err
			}

			err = srcPool.DeleteCustomVolume(ctx, srcProjectName, srcVolumeName, op)
			if err != nil {
				return err
			}

			return nil
		}

		// Add the target parameter if the source pool is not remote and the server is clustered.
		// This is required to uniquely reference a storage volume since names are not unique within a project or pool.
		sourceVolumeURL := api.NewURL().Path(version.APIVersion, "storage-pools", srcPool.Name(), "volumes", "custom", srcVolumeName).Project(srcProjectName)
		if s.ServerClustered && !srcPool.Driver().Info().Remote {
			sourceVolumeURL.Target(srcMember.Name)
		}

		args := operations.OperationArgs{
			ProjectName: srcProjectName,
			Type:        operationtype.VolumeMigrate,
			Class:       operationtype.OperationClassWebsocket,
			EntityURL:   sourceVolumeURL,
			Metadata:    srcMigration.Metadata(),
			RunHook:     run,
			ConnectHook: srcMigration.Connect,
		}

		srcOp, err := operations.ScheduleUserOperationFromOperation(s, op, args)
		if err != nil {
			return err
		}

		sourceSecrets := make(map[string]string, len(srcMigration.conns))
		for connName, conn := range srcMigration.conns {
			sourceSecrets[connName] = conn.Secret()
		}

		// Request pull mode migration on destination.
		createOp, err := dest.CreateStoragePoolVolume(newPoolName, api.StorageVolumesPost{
			Name:        newVolumeName,
			Type:        "custom",
			ContentType: srcVol.ContentType,
			StorageVolumePut: api.StorageVolumePut{
				Config:      srcVol.Config,
				Description: srcVol.Description,
			},
			Source: api.StorageVolumeSource{
				Type:        api.SourceTypeMigration,
				Mode:        "pull",
				Operation:   "https://" + srcMember.Address + srcOp.URL(),
				Websockets:  sourceSecrets,
				Certificate: string(networkCert.PublicKey()),
				Name:        newVolumeName,
				Pool:        newPoolName,
				Project:     newProjectName,
			},
		})
		if err == nil {
			err = createOp.Wait()
		}

		if err != nil {
			return fmt.Errorf("Failed requesting instance create on destination: %w", err)
		}

		return nil
	}

	return run, nil
}

// storagePoolVolumeTypePostMigration handles volume migration type POST requests.
func storagePoolVolumeTypePostMigration(state *state.State, r *http.Request, requestProjectName string, effectiveProjectName string, details storageVolumeDetails, req api.StorageVolumePost) response.Response {
	if req.Target != nil {
		// A project without features.storage.volumes shares its custom volumes with the default project, so the
		// request project is checked as well as the effective (owner) project.
		var requestProjectConfig, effectiveProjectConfig map[string]string
		err := state.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error
			requestProjectConfig, err = cluster.GetProjectConfig(ctx, tx.Tx(), requestProjectName)
			if err != nil {
				return err
			}

			if effectiveProjectName == requestProjectName {
				effectiveProjectConfig = requestProjectConfig

				return nil
			}

			effectiveProjectConfig, err = cluster.GetProjectConfig(ctx, tx.Tx(), effectiveProjectName)

			return err
		})
		if err != nil {
			return response.SmartError(err)
		}

		resp := denyRestrictedPushModeMigration(r, state, req.Target.Operation, req.Target.Certificate, requestProjectConfig, effectiveProjectConfig)
		if resp != nil {
			return resp
		}
	}

	ws, err := newStorageMigrationSource(req.VolumeOnly, req.Target)
	if err != nil {
		return response.InternalError(err)
	}

	var entityURL *api.URL
	var opType operationtype.Type
	srcVolParentName, srcVolSnapName, srcIsSnapshot := api.GetParentAndSnapshotName(details.fullName)
	if srcIsSnapshot {
		opType = operationtype.VolumeSnapshotTransfer
		entityURL = api.NewURL().Path(version.APIVersion, "storage-pools", details.pool.Name(), "volumes", "custom", srcVolParentName, "snapshots", srcVolSnapName).Project(effectiveProjectName).Target(details.location)
	} else {
		opType = operationtype.VolumeMigrate
		entityURL = api.NewURL().Path(version.APIVersion, "storage-pools", details.pool.Name(), "volumes", "custom", details.volumeName).Project(effectiveProjectName).Target(details.location)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		// Migrations only stop when their websockets close, so close them when the operation is cancelled.
		stopOnCancel := context.AfterFunc(ctx, ws.abort)
		defer stopOnCancel()

		// The migration reads the volume, which lacks the guest's writes while an overlay is left uncommitted.
		if !srcIsSnapshot {
			err := storagePools.CommitCustomVolumeDiskOverlay(state, details.pool.Name(), effectiveProjectName, details.volumeName)
			if err != nil {
				return err
			}
		}

		return ws.DoStorage(ctx, state, effectiveProjectName, details.pool.Name(), details.fullName, op)
	}

	if req.Target != nil {
		// Push mode.
		args := operations.OperationArgs{
			ProjectName: requestProjectName,
			Type:        opType,
			Class:       operationtype.OperationClassTask,
			EntityURL:   entityURL,
			RunHook:     run,
		}

		op, err := operations.ScheduleUserOperationFromRequest(state, r, args)
		if err != nil {
			return response.InternalError(err)
		}

		return response.OperationResponse(op)
	}

	// Pull mode.
	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		Type:        opType,
		Class:       operationtype.OperationClassWebsocket,
		EntityURL:   entityURL,
		Metadata:    ws.Metadata(),
		RunHook:     run,
		ConnectHook: ws.Connect,
	}

	op, err := operations.ScheduleUserOperationFromRequest(state, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// storagePoolVolumeTypePostRename handles volume rename type POST requests.
func storagePoolVolumeTypePostRename(s *state.State, r *http.Request, details storageVolumeDetails, projectName string, vol *api.StorageVolume, req api.StorageVolumePost) response.Response {
	newVol := *vol
	newVol.Name = req.Name

	run := func(ctx context.Context, op *operations.Operation) error {
		revert := revert.New()
		defer revert.Fail()

		err := details.pool.RenameCustomVolume(ctx, projectName, vol.Name, req.Name, op)
		if err != nil {
			return err
		}

		revert.Add(func() {
			_ = details.pool.RenameCustomVolume(ctx, projectName, req.Name, vol.Name, op)
		})

		// Update devices using the volume in instances and profiles.
		// Perform this operation after the actual rename of the volume.
		// This ensures the database entries are up to date.
		_, err = storagePoolVolumeUpdateUsers(ctx, s, projectName, details.pool.Name(), vol, details.pool.Name(), &newVol)
		if err != nil {
			return err
		}

		revert.Success()
		return nil
	}

	volumeURL := api.NewURL().Path(version.APIVersion, "storage-pools", details.pool.Name(), "volumes", cluster.StoragePoolVolumeTypeNameCustom, vol.Name).Project(projectName).Target(details.location)
	args := operations.OperationArgs{
		ProjectName: request.ProjectParam(r),
		Type:        operationtype.VolumeMove,
		Class:       operationtype.OperationClassTask,
		EntityURL:   volumeURL,
		RunHook:     run,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// storagePoolVolumeTypePostMove handles volume move type POST requests.
func storagePoolVolumeTypePostMove(s *state.State, r *http.Request, details storageVolumeDetails, effectiveProjectName string, targetProjectName string, vol *api.StorageVolume, req api.StorageVolumePost) response.Response {
	newVol := *vol
	newVol.Name = req.Name

	newPool, err := storagePools.LoadByName(s, req.Pool)
	if err != nil {
		return response.SmartError(err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		revert := revert.New()
		defer revert.Fail()

		// Check that moving the volume into the target pool/project doesn't exceed its limits.
		// This also covers same-project moves to a different pool, since projects can set
		// per-pool disk quotas via "limits.disk.pool.<poolName>". AllowVolumeMove relocates
		// the source volume's existing entry for same-project moves so its size isn't
		// double-counted against the target project's aggregate limits, and treats a
		// cross-project move as a plain creation in the target project.
		err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			limitsReq := api.StorageVolumesPost{
				Description: vol.Description,
				Config:      vol.Config,
				Name:        newVol.Name,
				Type:        vol.Type,
			}

			return limits.AllowVolumeMove(ctx, s.GlobalConfig, tx, effectiveProjectName, details.pool.Name(), vol.Name, targetProjectName, newPool.Name(), limitsReq)
		})
		if err != nil {
			return err
		}

		// Update devices using the volume in instances and profiles. Devices cannot follow the volume to another
		// project, and storagePoolVolumePost refuses to move a volume in use to another project.
		if effectiveProjectName == targetProjectName {
			cleanup, err := storagePoolVolumeUpdateUsers(ctx, s, effectiveProjectName, details.pool.Name(), vol, newPool.Name(), &newVol)
			if err != nil {
				return err
			}

			revert.Add(cleanup)
		}

		// Provide empty description and nil config to instruct CreateCustomVolumeFromCopy to copy it
		// from source volume.
		err = newPool.CreateCustomVolumeFromCopy(ctx, targetProjectName, effectiveProjectName, newVol.Name, "", nil, details.pool.Name(), vol.Name, true, op)
		if err != nil {
			return err
		}

		// Check again right before the source volume is deleted, as it may have been attached since the request
		// was checked.
		if effectiveProjectName != targetProjectName {
			err = storagePoolVolumeCheckNotUsed(ctx, s, effectiveProjectName, &db.StorageVolume{StorageVolume: *vol})
			if err != nil {
				_ = newPool.DeleteCustomVolume(context.Background(), targetProjectName, newVol.Name, op)

				return err
			}
		}

		err = details.pool.DeleteCustomVolume(ctx, effectiveProjectName, vol.Name, op)
		if err != nil {
			return err
		}

		revert.Success()
		return nil
	}

	volumeURL := entity.StorageVolumeURL(effectiveProjectName, vol.Location, vol.Pool, vol.Type, vol.Name)
	args := operations.OperationArgs{
		ProjectName: request.ProjectParam(r), // Request project may differ from effective project.
		EntityURL:   volumeURL,
		Type:        operationtype.VolumeMove,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation GET /1.0/storage-pools/{poolName}/volumes/{type}/{volumeName} storage storage_pool_volume_type_get
//
//	Get the storage volume
//
//	Gets a specific storage volume.
//
//	---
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
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	responses:
//	  "200":
//	    description: Storage volume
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
//	          $ref: "#/definitions/StorageVolume"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumeGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	details, err := request.GetContextValue[storageVolumeDetails](r.Context(), ctxStorageVolumeDetails)
	if err != nil {
		return response.SmartError(err)
	}

	// Check that the storage volume type is valid.
	if !slices.Contains(supportedVolumeTypes, details.volumeType) {
		return response.BadRequest(fmt.Errorf("Invalid storage volume type %q", details.volumeTypeName))
	}

	requestProjectName := request.ProjectParam(r)
	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	// Detect if we want to also return entitlements for each volume.
	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeStorageVolume, false)
	if err != nil {
		return response.SmartError(err)
	}

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	resp = forwardedResponseIfVolumeIsRemote(r.Context(), s)
	if resp != nil {
		return resp
	}

	var dbVolume *db.StorageVolume

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the storage volume.
		dbVolume, err = tx.GetStoragePoolVolume(ctx, details.pool.ID(), effectiveProjectName, details.volumeType, details.volumeName, true)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	volumeUsedBy, err := storagePoolVolumeUsedByGet(r.Context(), requestProjectName, dbVolume, storagePools.NewVolumeUsers(s))
	if err != nil {
		return response.SmartError(err)
	}

	dbVolume.UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, volumeUsedBy)

	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeStorageVolume, withEntitlements, map[*api.URL]auth.EntitlementReporter{entity.StorageVolumeURL(dbVolume.Project, dbVolume.Location, dbVolume.Pool, dbVolume.Type, dbVolume.Name): dbVolume})
		if err != nil {
			return response.SmartError(err)
		}
	}

	etag := []any{details.volumeName, dbVolume.Type, dbVolume.Config}

	return response.SyncResponseETag(true, dbVolume.StorageVolume, etag)
}

// swagger:operation PUT /1.0/storage-pools/{poolName}/volumes/{type}/{volumeName} storage storage_pool_volume_type_put
//
//	Update the storage volume
//
//	Updates the entire storage volume configuration.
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
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: storage volume
//	    description: Storage volume configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/StorageVolumePut"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "423":
//	    $ref: "#/responses/StatusLocked"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumePut(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	details, err := request.GetContextValue[storageVolumeDetails](r.Context(), ctxStorageVolumeDetails)
	if err != nil {
		return response.SmartError(err)
	}

	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	// Check that the storage volume type is valid.
	if !slices.Contains(supportedVolumeTypes, details.volumeType) {
		return response.BadRequest(fmt.Errorf("Invalid storage volume type %q", details.volumeTypeName))
	}

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	resp = forwardedResponseIfVolumeIsRemote(r.Context(), s)
	if resp != nil {
		return resp
	}

	// Get the existing storage volume.
	var dbVolume *db.StorageVolume
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, details.pool.ID(), effectiveProjectName, details.volumeType, details.volumeName, true)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the ETag
	etag := []any{details.volumeName, dbVolume.Type, dbVolume.Config}

	err = util.EtagCheck(r, etag)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	req := api.StorageVolumePut{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if details.volumeType == cluster.StoragePoolVolumeTypeCustom {
		// A restore without a config change leaves the existing config in place.
		newConfig := req.Config
		if newConfig == nil && req.Restore != "" {
			newConfig = dbVolume.Config
		}

		err = storagePoolVolumeCheckDaemonVolumeUpdate(s, effectiveProjectName, details.pool.Name(), details.volumeName, dbVolume.Config, newConfig, req.Restore)
		if err != nil {
			return response.SmartError(err)
		}
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		// Checks that applying putReq to the volume doesn't exceed project limits.
		checkVolumeUpdateLimits := func(putReq api.StorageVolumePut) error {
			return s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				currentVolume, err := tx.GetStoragePoolVolume(ctx, details.pool.ID(), effectiveProjectName, details.volumeType, details.volumeName, true)
				if err != nil {
					return err
				}

				return limits.AllowVolumeUpdate(ctx, s.GlobalConfig, tx, effectiveProjectName, details.pool.Name(), details.volumeName, putReq, currentVolume.Config)
			})
		}

		switch details.volumeType {
		case cluster.StoragePoolVolumeTypeCustom:
			// Serialize custom volume quota checks and updates per project so concurrent
			// PUT/PATCH operations cannot both observe pre-update sizes and exceed limits.disk.
			unlock, err := locking.Lock(ctx, "ProjectVolumeUpdate_"+effectiveProjectName)
			if err != nil {
				return err
			}

			defer unlock()

			// Restore custom volume from snapshot if requested. This should occur first
			// before applying config changes so that changes are applied to the
			// restored volume.
			if req.Restore != "" {
				// Check that restoring the snapshot doesn't exceed project limits. Restoring
				// doesn't change the volume's own config row, so checking against the volume's
				// current config (via a nil req.Config) reflects the state after restore
				// accurately. Skip this when a config change is also requested below, since
				// that check already validates the final config and re-running this one against
				// the stale pre-restore config would just repeat the same project-wide scan.
				if req.Config == nil {
					err = checkVolumeUpdateLimits(api.StorageVolumePut{})
					if err != nil {
						return err
					}
				}

				err = details.pool.RestoreCustomVolume(ctx, effectiveProjectName, dbVolume.Name, req.Restore, op)
				if err != nil {
					return err
				}
			}

			// Handle custom volume update requests.
			// Only apply changes during a snapshot restore if a non-nil config is supplied to avoid clearing
			// the volume's config if only restoring snapshot.
			if req.Config != nil || req.Restore == "" {
				// Possibly check if project limits are honored.
				err = checkVolumeUpdateLimits(req)
				if err != nil {
					return err
				}

				err = details.pool.UpdateCustomVolume(ctx, effectiveProjectName, dbVolume.Name, req.Description, req.Config, op)
				if err != nil {
					return err
				}
			}
		case cluster.StoragePoolVolumeTypeContainer, cluster.StoragePoolVolumeTypeVM:
			inst, err := instance.LoadByProjectAndName(s, effectiveProjectName, dbVolume.Name)
			if err != nil {
				return err
			}

			// Handle instance volume update requests.
			err = details.pool.UpdateInstance(ctx, inst, req.Description, req.Config, op)
			if err != nil {
				return err
			}

		case cluster.StoragePoolVolumeTypeImage:
			// Handle image update requests.
			err = details.pool.UpdateImage(ctx, dbVolume.Name, req.Description, req.Config, op)
			if err != nil {
				return err
			}

		default:
			return errors.New("Invalid volume type")
		}

		return nil
	}

	volumeURL := entity.StorageVolumeURL(effectiveProjectName, details.location, details.pool.Name(), details.volumeTypeName, details.volumeName)
	args := operations.OperationArgs{
		ProjectName: request.ProjectParam(r),
		Type:        operationtype.VolumeUpdate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   volumeURL,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation PATCH /1.0/storage-pools/{poolName}/volumes/{type}/{volumeName} storage storage_pool_volume_type_patch
//
//	Partially update the storage volume
//
//	Updates a subset of the storage volume configuration.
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
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	  - in: body
//	    name: storage volume
//	    description: Storage volume configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/StorageVolumePut"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "423":
//	    $ref: "#/responses/StatusLocked"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumePatch(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	details, err := request.GetContextValue[storageVolumeDetails](r.Context(), ctxStorageVolumeDetails)
	if err != nil {
		return response.SmartError(err)
	}

	if shared.IsSnapshot(details.volumeName) {
		return response.BadRequest(errors.New("Invalid volume name"))
	}

	// Check that the storage volume type is custom.
	if details.volumeType != cluster.StoragePoolVolumeTypeCustom {
		return response.BadRequest(fmt.Errorf("Invalid storage volume type %q", details.volumeTypeName))
	}

	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	resp = forwardedResponseIfVolumeIsRemote(r.Context(), s)
	if resp != nil {
		return resp
	}

	// Get the existing storage volume.
	var dbVolume *db.StorageVolume
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, details.pool.ID(), effectiveProjectName, details.volumeType, details.volumeName, true)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the ETag.
	etag := []any{details.volumeName, dbVolume.Type, dbVolume.Config}

	err = util.EtagCheck(r, etag)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	req := api.StorageVolumePut{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	patchConfig := maps.Clone(req.Config)

	// Merge current config with requested changes for synchronous validation.
	for k, v := range dbVolume.Config {
		_, ok := req.Config[k]
		if !ok {
			req.Config[k] = v
		}
	}

	err = storagePoolVolumeCheckDaemonVolumeUpdate(s, effectiveProjectName, details.pool.Name(), details.volumeName, dbVolume.Config, req.Config, "")
	if err != nil {
		return response.SmartError(err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		// Serialize custom volume quota checks and updates per project so concurrent
		// PUT/PATCH operations cannot both observe pre-update sizes or clobber merged keys.
		unlock, err := locking.Lock(ctx, "ProjectVolumeUpdate_"+effectiveProjectName)
		if err != nil {
			return err
		}

		defer unlock()

		var mergedReq api.StorageVolumePut
		var currentVolume *db.StorageVolume

		err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			currentVolume, err = tx.GetStoragePoolVolume(ctx, details.pool.ID(), effectiveProjectName, details.volumeType, details.volumeName, true)
			if err != nil {
				return err
			}

			mergedConfig := maps.Clone(currentVolume.Config)
			if mergedConfig == nil {
				mergedConfig = map[string]string{}
			}

			maps.Copy(mergedConfig, patchConfig)

			mergedReq = req
			mergedReq.Config = mergedConfig

			return limits.AllowVolumeUpdate(ctx, s.GlobalConfig, tx, effectiveProjectName, details.pool.Name(), details.volumeName, mergedReq, currentVolume.Config)
		})
		if err != nil {
			return err
		}

		return details.pool.UpdateCustomVolume(ctx, effectiveProjectName, currentVolume.Name, mergedReq.Description, mergedReq.Config, op)
	}

	volumeURL := entity.StorageVolumeURL(effectiveProjectName, details.location, details.pool.Name(), details.volumeTypeName, details.volumeName)
	args := operations.OperationArgs{
		ProjectName: request.ProjectParam(r),
		Type:        operationtype.VolumeUpdate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   volumeURL,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation DELETE /1.0/storage-pools/{poolName}/volumes/{type}/{volumeName} storage storage_pool_volume_type_delete
//
//	Delete the storage volume
//
//	Removes the storage volume.
//
//	---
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
//	    description: Cluster member name
//	    type: string
//	    example: lxd01
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func storagePoolVolumeDelete(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	details, err := request.GetContextValue[storageVolumeDetails](r.Context(), ctxStorageVolumeDetails)
	if err != nil {
		return response.SmartError(err)
	}

	if shared.IsSnapshot(details.volumeName) {
		return response.BadRequest(fmt.Errorf("Invalid storage volume %q", details.volumeName))
	}

	// Check that the storage volume type is valid.
	if !slices.Contains(supportedVolumeTypes, details.volumeType) {
		return response.BadRequest(fmt.Errorf("Invalid storage volume type %q", details.volumeTypeName))
	}

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	resp = forwardedResponseIfVolumeIsRemote(r.Context(), s)
	if resp != nil {
		return resp
	}

	requestProjectName := request.ProjectParam(r)

	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	var opScheduler operations.OperationScheduler = func(s *state.State, args operations.OperationArgs) (*operations.Operation, error) {
		return operations.ScheduleUserOperationFromRequest(s, r, args)
	}

	op, err := doStoragePoolVolumeDelete(r.Context(), opScheduler, s, details.volumeName, details.volumeType, details.pool, requestProjectName, effectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	return response.OperationResponse(op)
}

// doStoragePoolVolumeDelete returns an [operations.Operation] that, when run, will delete the given storage volume in the given project and pool.
func doStoragePoolVolumeDelete(ctx context.Context, opScheduler operations.OperationScheduler, s *state.State, name string, volType cluster.StoragePoolVolumeType, pool storagePools.Pool, requestProjectName string, effectiveProjectName string) (*operations.Operation, error) {
	if volType != cluster.StoragePoolVolumeTypeCustom && volType != cluster.StoragePoolVolumeTypeImage {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Storage volumes of type %q cannot be deleted directly", volType.String())
	}

	// Get the storage volume.
	var dbVolume *db.StorageVolume
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		dbVolume, err = tx.GetStoragePoolVolume(ctx, pool.ID(), effectiveProjectName, volType, name, true)
		return err
	})
	if err != nil {
		return nil, err
	}

	volumeUsedBy, err := storagePoolVolumeUsedByGet(ctx, requestProjectName, dbVolume, storagePools.NewVolumeUsers(s))
	if err != nil {
		return nil, err
	}

	// isImageURL checks whether the provided usedByURL represents an image resource for the fingerprint.
	isImageURL := func(usedByURL string, fingerprint string) bool {
		usedBy, _ := url.Parse(usedByURL)
		if usedBy == nil {
			return false
		}

		img := api.NewURL().Path(version.APIVersion, "images", fingerprint)
		return usedBy.Path == img.URL.Path
	}

	if len(volumeUsedBy) > 0 {
		if len(volumeUsedBy) != 1 || volType != cluster.StoragePoolVolumeTypeImage || !isImageURL(volumeUsedBy[0], dbVolume.Name) {
			return nil, api.NewStatusError(http.StatusBadRequest, "The storage volume is still in use")
		}
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		switch volType {
		case cluster.StoragePoolVolumeTypeCustom:
			return pool.DeleteCustomVolume(ctx, effectiveProjectName, name, op)
		case cluster.StoragePoolVolumeTypeImage:
			return pool.DeleteImage(ctx, name, op)
		default:
			return api.StatusErrorf(http.StatusBadRequest, "Storage volumes of type %q cannot be deleted directly", volType.String())
		}
	}

	volumeURL := api.NewURL().Path(version.APIVersion, "storage-pools", pool.Name(), "volumes", volType.String(), name).Project(effectiveProjectName)

	// We're deleting the volume on this node.
	// When looking up the entity for the operation, we look for the volumes located on the nodes based on the target parameter.
	// If the server is clustered, we need to set the target.
	// Note that in this case "storageVolumeDetails" might not be set in the context, because this function is also called
	// when force deleting a project (this means that we can't use `details.location` directly for the target parameter
	// and instead need to do this check).
	if s.ServerClustered && !pool.Driver().Info().Remote {
		volumeURL = volumeURL.Target(s.ServerName)
	}

	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		EntityURL:   volumeURL,
		Type:        operationtype.VolumeDelete,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
	}

	op, err := opScheduler(s, args)
	if err != nil {
		return nil, err
	}

	return op, nil
}

// checkCustomVolumeImportable checks that a custom volume with the given name can be created on the pool.
// This allows rejecting an import before receiving its potentially large data.
func checkCustomVolumeImportable(ctx context.Context, s *state.State, projectName string, poolName string, volName string) response.Response {
	err := storageDrivers.ValidVolumeName(volName)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid volume name %q: %w", volName, err))
	}

	var dbVolume *db.StorageVolume

	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		poolID, err := tx.GetStoragePoolID(ctx, poolName)
		if err != nil {
			return err
		}

		dbVolume, err = tx.GetStoragePoolVolume(ctx, poolID, projectName, cluster.StoragePoolVolumeTypeCustom, volName, true)
		if err != nil && !response.IsNotFoundError(err) {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if dbVolume != nil {
		return response.Conflict(errors.New("Volume by that name already exists"))
	}

	return nil
}

func createStoragePoolVolumeFromISO(s *state.State, r *http.Request, requestProjectName string, projectName string, data io.Reader, pool string, volName string) response.Response {
	revert := revert.New()
	defer revert.Fail()

	if volName == "" {
		return response.BadRequest(errors.New("Missing volume name"))
	}

	resp := checkCustomVolumeImportable(r.Context(), s, projectName, pool, volName)
	if resp != nil {
		return resp
	}

	// Create isos directory if needed.
	isosPath := shared.VarPath("isos")
	err := os.MkdirAll(isosPath, 0711)
	if err != nil {
		return response.InternalError(err)
	}

	// Create temporary file to store uploaded ISO data.
	isoFile, err := os.CreateTemp(isosPath, "lxd_iso_")
	if err != nil {
		return response.InternalError(err)
	}

	defer func() { _ = os.Remove(isoFile.Name()) }()
	revert.Add(func() { _ = isoFile.Close() })

	// Stream uploaded ISO data into temporary file.
	writer, uploadRes, err := uploadQuotaWriter(r.Context(), s, projectName, pool, isoFile)
	if err != nil {
		return response.SmartError(err)
	}

	revert.Add(uploadRes.Release)

	size, err := io.Copy(writer, data)
	if err != nil {
		return response.InternalError(err)
	}

	uploadRes.Shrink(size)

	// Copy reverter so far so we can use it inside run after this function has finished.
	runRevert := revert.Clone()

	run := func(ctx context.Context, op *operations.Operation) error {
		defer uploadRes.Release()
		defer func() { _ = isoFile.Close() }()
		defer runRevert.Fail()

		pool, err := storagePools.LoadByName(s, pool)
		if err != nil {
			return err
		}

		// Dump ISO to storage.
		err = pool.CreateCustomVolumeFromISO(ctx, projectName, volName, isoFile, size, op)
		if err != nil {
			return fmt.Errorf("Failed creating custom volume from ISO: %w", err)
		}

		runRevert.Success()
		return nil
	}

	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", requestProjectName),
		Type:        operationtype.VolumeCreate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "storage-pools", pool, "volumes", cluster.StoragePoolVolumeTypeNameCustom, volName).Project(requestProjectName).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	revert.Success()
	return response.OperationResponse(op)
}

func createStoragePoolVolumeFromTarball(s *state.State, r *http.Request, requestProjectName string, projectName string, data io.Reader, poolName string, volName string) response.Response {
	revert := revert.New()
	defer revert.Fail()

	if volName == "" {
		return response.BadRequest(errors.New("Missing volume name"))
	}

	resp := checkCustomVolumeImportable(r.Context(), s, projectName, poolName, volName)
	if resp != nil {
		return resp
	}

	// Create temporary file to store uploaded tar archive.
	tarFile, err := os.CreateTemp(s.BackupsStoragePath(projectName), backup.WorkingDirPrefix+"_")
	if err != nil {
		return response.InternalError(err)
	}

	revert.Add(func() { _ = os.Remove(tarFile.Name()) })

	// Stream uploaded backup data into temporary file.
	writer, uploadRes, err := uploadQuotaWriter(r.Context(), s, projectName, poolName, tarFile)
	if err != nil {
		return response.SmartError(err)
	}

	revert.Add(uploadRes.Release)

	written, err := io.Copy(writer, data)
	if err != nil {
		return response.InternalError(err)
	}

	uploadRes.Shrink(written)

	run := func(ctx context.Context, op *operations.Operation) error {
		defer uploadRes.Release()
		defer func() { _ = os.Remove(tarFile.Name()) }()

		pool, err := storagePools.LoadByName(s, poolName)
		if err != nil {
			return err
		}

		// Dump tarball to storage.
		err = pool.CreateCustomVolumeFromTarball(ctx, projectName, volName, tarFile, op)
		if err != nil {
			return fmt.Errorf("Failed creating custom volume from tar archive: %w", err)
		}

		return nil
	}

	requestProjectURL := api.NewURL().Path(version.APIVersion, "projects", requestProjectName)
	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		Type:        operationtype.VolumeCreate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   requestProjectURL,
		Metadata: map[string]any{
			api.MetadataEntityURL: api.NewURL().Path(version.APIVersion, "storage-pools", poolName, "volumes", cluster.StoragePoolVolumeTypeNameCustom, volName).Project(requestProjectName).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	revert.Success()
	return response.OperationResponse(op)
}

func createStoragePoolVolumeFromBackup(s *state.State, r *http.Request, requestProjectName string, projectName string, data io.Reader, pool string, volName string) response.Response {
	revert := revert.New()
	defer revert.Fail()

	// Create temporary file to store uploaded backup data.
	backupFile, err := os.CreateTemp(s.BackupsStoragePath(projectName), backup.WorkingDirPrefix+"_")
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
		tarFile, err := os.CreateTemp(s.BackupsStoragePath(projectName), backup.WorkingDirPrefix+"_decompress_")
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

	bInfo.Project = projectName

	// Override pool.
	if pool != "" {
		bInfo.Pool = pool
	}

	// Override volume name.
	if volName != "" {
		bInfo.Name = volName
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

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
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

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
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

		// Dump tarball to storage.
		err = pool.CreateCustomVolumeFromBackup(ctx, *bInfo, backupFile, op)
		if err != nil {
			return fmt.Errorf("Create custom volume from backup: %w", err)
		}

		runRevert.Success()
		return nil
	}

	args := operations.OperationArgs{
		ProjectName: requestProjectName,
		EntityURL:   api.NewURL().Path(version.APIVersion, "projects", projectName),
		Type:        operationtype.CustomVolumeBackupRestore,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	revert.Success()
	return response.OperationResponse(op)
}

// ctxStorageVolumeDetails is the request.CtxKey corresponding to storageVolumeDetails, which is added to the request
// context in addStoragePoolVolumeDetailsToRequestContext.
const ctxStorageVolumeDetails request.CtxKey = "storage-volume-details"

// storageVolumeDetails contains details common to all storage volume, snapshot, and backup requests. A value of this
// type is added to the request context when addStoragePoolVolumeDetailsToRequestContext is called (it is called by
// storagePoolVolumeTypeAccessHandler). We do this to avoid repeated logic when parsing the request details and/or
// making database calls to get the storage pool or effective project. These fields are required for storage volume,
// snapshot, and backup access checks, and are subsequently available in the storage volume (snapshot/backup) handlers.
type storageVolumeDetails struct {
	volumeName         string
	volumeTypeName     string
	volumeType         cluster.StoragePoolVolumeType
	snapshotName       string
	backupName         string
	fullName           string
	location           string
	pool               storagePools.Pool
	forwardingNodeInfo *db.NodeInfo
}

// addStoragePoolVolumeDetailsToRequestContext extracts storageVolumeDetails from the http.Request and adds it to the
// request context with the ctxStorageVolumeDetails request.CtxKey. Additionally, the effective project of the storage
// volume is added to the request.Info.
func addStoragePoolVolumeDetailsToRequestContext(s *state.State, r *http.Request) error {
	var details storageVolumeDetails
	var location string

	// Defer function to set the details in the request context. This is because we can return early in certain
	// optimisations and ensures the details are always set.
	defer func() {
		// Check if the pool is remote or not.
		// Check for nil in case there was an error.
		var remote bool
		if details.pool != nil {
			driver := details.pool.Driver()
			if driver != nil {
				remote = driver.Info().Remote
			}
		}

		// Only set the location if the pool is not remote.
		if !remote {
			details.location = location
		}

		// Set the full name to the volume name if not already set by snapshot or backup.
		if details.fullName == "" {
			details.fullName = details.volumeName
		}

		request.SetContextValue(r, ctxStorageVolumeDetails, details)
	}()

	volumeName := r.PathValue("volumeName")

	details.volumeName = volumeName

	if shared.IsSnapshot(volumeName) {
		return api.StatusErrorf(http.StatusBadRequest, "Invalid storage volume %q", volumeName)
	}

	volumeTypeName := r.PathValue("type")

	details.volumeTypeName = volumeTypeName

	// Convert the volume type name to our internal integer representation.
	volumeType, err := cluster.StoragePoolVolumeTypeFromName(volumeTypeName)
	if err != nil {
		return api.StatusErrorf(http.StatusBadRequest, "Failed getting storage volume type: %w", err)
	}

	details.volumeType = volumeType

	// Get snapshot name if present
	snapshotName := r.PathValue("snapshotName")
	if snapshotName != "" {
		details.snapshotName = snapshotName
		details.fullName = volumeName + shared.SnapshotDelimiter + details.snapshotName
	}

	// Get backup name if present
	backupName := r.PathValue("backupName")
	if backupName != "" {
		details.backupName = backupName
		details.fullName = volumeName + shared.SnapshotDelimiter + details.backupName
	}

	// Get the name of the storage pool the volume is supposed to be attached to.
	poolName := r.PathValue("poolName")

	// Load the storage pool containing the volume. This is required by the access handler as all remote volumes
	// do not have a location (regardless of whether the caller used a target parameter to send the request to a
	// particular member).
	storagePool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return err
	}

	details.pool = storagePool

	// Get the effective project.
	effectiveProject, err := project.StorageVolumeProject(s.DB.Cluster, request.ProjectParam(r), volumeType)
	if err != nil {
		return fmt.Errorf("Failed getting effective project name: %w", err)
	}

	request.SetContextValue(r, request.CtxEffectiveProjectName, effectiveProject)

	// If the target is set, the location of the volume is user specified, so we don't need to perform further logic.
	target := request.QueryParam(r, "target")
	if target != "" {
		location = target
		return nil
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return err
	}

	// If the request has already been forwarded, the other member already performed the logic to determine the volume
	// location, so we can set the location in the volume details as ourselves.
	if requestor.IsForwarded() {
		location = s.ServerName
		return nil
	}

	// Get information about the cluster member containing the volume.
	remoteNodeInfo, err := getRemoteVolumeNodeInfo(r.Context(), s, poolName, effectiveProject, volumeName, volumeType)
	if err != nil {
		return err
	}

	details.forwardingNodeInfo = remoteNodeInfo
	if remoteNodeInfo != nil {
		location = remoteNodeInfo.Name
	} else if s.ServerClustered {
		location = s.ServerName
	}

	return nil
}

// getRemoteVolumeNodeInfo figures out the cluster member on which the volume with the given name is defined. If it is
// the local cluster member it returns nil and no error. If it is another cluster member it returns a db.NodeInfo containing
// the name and address of the remote member. If there is more than one cluster member with a matching volume name, an
// error is returned.
func getRemoteVolumeNodeInfo(ctx context.Context, s *state.State, poolName string, projectName string, volumeName string, volumeType cluster.StoragePoolVolumeType) (*db.NodeInfo, error) {
	// If we're not clustered, then the volume must exist locally.
	if !s.ServerClustered {
		return nil, nil
	}

	localNodeID := s.DB.Cluster.GetNodeID()
	var err error
	var nodes []db.NodeInfo
	var poolID int64
	var dbVolume *db.StorageVolume
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		poolID, err = tx.GetStoragePoolID(ctx, poolName)
		if err != nil {
			return err
		}

		nodes, err = tx.GetStorageVolumeNodes(ctx, poolID, projectName, volumeName, volumeType)
		if err != nil && !errors.Is(err, db.ErrNoClusterMember) {
			return err
		} else if err == nil {
			return nil
		}

		// If we couldn't get the nodes directly, get the volume for a subsequent check.
		dbVolume, err = tx.GetStoragePoolVolume(ctx, poolID, projectName, volumeType, volumeName, true)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// If volume uses a remote storage driver and so has no explicit cluster member, then we need to check
	// whether it is exclusively attached to remote instance, and if so then we need to forward the request to
	// the node where it is currently used. This avoids conflicting with another member when using it locally.
	if dbVolume != nil {
		remoteInstance, err := storagePools.VolumeUsedByExclusiveRemoteInstancesWithProfiles(s, poolName, projectName, &dbVolume.StorageVolume)
		if err != nil {
			return nil, fmt.Errorf("Failed checking if volume %q is available: %w", volumeName, err)
		}

		if remoteInstance == nil {
			// Volume isn't exclusively attached to an instance. Use local cluster member.
			return nil, nil
		}

		var instNode db.NodeInfo
		err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			instNode, err = tx.GetNodeByName(ctx, remoteInstance.Node)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("Failed getting cluster member info for %q: %w", remoteInstance.Node, err)
		}

		// Replace node list with instance's cluster member node (which might be local member).
		nodes = []db.NodeInfo{instNode}
	}

	nodeCount := len(nodes)
	if nodeCount > 1 {
		return nil, fmt.Errorf("More than one cluster member has a volume named %q. Please target a specific member", volumeName)
	} else if nodeCount < 1 {
		// Should never get here.
		return nil, fmt.Errorf("Volume %q has empty cluster member list", volumeName)
	}

	node := nodes[0]
	if node.ID == localNodeID {
		// Use local cluster member if volume belongs to this local member.
		return nil, nil
	}

	// Connect to remote cluster member.
	return &node, nil
}
