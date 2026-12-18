package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/network/acl"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/version"
)

var networkACLsCmd = APIEndpoint{
	Path:            "network-acls",
	MetricsType:     entity.TypeNetwork,
	ProjectSpecific: true,

	Get:  APIEndpointAction{Handler: networkACLsGet, AccessHandler: allowAuthenticated, AllProjectsMode: allProjectsModeDisallowRestrictedTLSClients},
	Post: APIEndpointAction{Handler: networkACLsPost, AccessHandler: networkACLAccessHandler(auth.EntitlementCanCreateNetworkACLs)},
}

var networkACLCmd = APIEndpoint{
	Path:            "network-acls/{name}",
	MetricsType:     entity.TypeNetwork,
	ProjectSpecific: true,

	Delete: APIEndpointAction{Handler: networkACLDelete, AccessHandler: networkACLAccessHandler(auth.EntitlementCanDelete)},
	Get:    APIEndpointAction{Handler: networkACLGet, AccessHandler: networkACLAccessHandler(auth.EntitlementCanView)},
	Put:    APIEndpointAction{Handler: networkACLPut, AccessHandler: networkACLAccessHandler(auth.EntitlementCanEdit)},
	Patch:  APIEndpointAction{Handler: networkACLPut, AccessHandler: networkACLAccessHandler(auth.EntitlementCanEdit)},
	Post:   APIEndpointAction{Handler: networkACLPost, AccessHandler: networkACLAccessHandler(auth.EntitlementCanEdit)},
}

var networkACLLogCmd = APIEndpoint{
	Path:            "network-acls/{name}/log",
	MetricsType:     entity.TypeNetwork,
	ProjectSpecific: true,

	Get: APIEndpointAction{Handler: networkACLLogGet, AccessHandler: networkACLAccessHandler(auth.EntitlementCanView)},
}

func networkACLAccessHandler(entitlement auth.Entitlement) func(d *Daemon, r *http.Request) response.Response {
	return func(d *Daemon, r *http.Request) response.Response {
		requestProject := request.ProjectParam(r)

		s := d.State()
		effectiveProject, _, err := project.NetworkProject(s.DB.Cluster, requestProject)
		if err != nil {
			return response.SmartError(err)
		}

		request.SetContextValue(r, request.CtxEffectiveProjectName, effectiveProject)

		var u *api.URL
		switch entitlement {
		case auth.EntitlementCanCreateNetworkACLs:
			u = entity.ProjectURL(effectiveProject)
		default:
			u = entity.NetworkACLURL(effectiveProject, r.PathValue("name"))
		}

		err = s.Authorizer.CheckPermission(r.Context(), u, entitlement)
		if err != nil {
			return response.SmartError(err)
		}

		return response.EmptySyncResponse
	}
}

// API endpoints.

// swagger:operation GET /1.0/network-acls network-acls network_acls_get
//
//  Get the network ACLs
//
//  Returns a list of network ACLs (URLs).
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
//      description: Retrieve network ACLs from all projects
//      type: boolean
//      example: true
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
//                "/1.0/network-acls/foo",
//                "/1.0/network-acls/bar"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/network-acls?recursion=1 network-acls network_acls_get_recursion1
//
//	Get the network ACLs
//
//	Returns a list of network ACLs (structs).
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
//	    description: Retrieve network ACLs from all projects
//	    type: boolean
//	    example: true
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
//	          description: List of network ACLs
//	          items:
//	            $ref: "#/definitions/NetworkACL"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLsGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	requestProjectName, allProjects, err := request.ProjectParams(r)
	if err != nil {
		return response.SmartError(err)
	}

	var effectiveProjectName string
	if !allProjects {
		// Project specific requests require an effective project, when "features.networks" is enabled this is the requested project, otherwise it is the default project.
		effectiveProjectName, _, err = project.NetworkProject(s.DB.Cluster, requestProjectName)
		if err != nil {
			return response.SmartError(err)
		}

		// If the request is project specific, then set effective project name in the request context so that the authorizer can generate the correct URL.
		request.SetContextValue(r, request.CtxEffectiveProjectName, effectiveProjectName)
	}

	recursion, _ := util.IsRecursionRequest(r)
	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeNetworkACL, true)
	if err != nil {
		return response.SmartError(err)
	}

	var aclNames map[string][]string
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		if allProjects {
			// Get list of Network ACLs across all projects.
			aclNames, err = tx.GetNetworkACLsAllProjects(ctx)
			if err != nil {
				return err
			}
		} else {
			// Get list of Network ACLs.
			acls, err := tx.GetNetworkACLs(ctx, effectiveProjectName)
			if err != nil {
				return err
			}

			// ACL names should be mapped to the requested project for project specific requests.
			aclNames = map[string][]string{}
			aclNames[requestProjectName] = acls
		}

		return err
	})
	if err != nil {
		return response.InternalError(err)
	}

	userHasPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), auth.EntitlementCanView, entity.TypeNetworkACL)
	if err != nil {
		return response.SmartError(err)
	}

	resultString := []string{}
	resultMap := []*api.NetworkACL{}
	urlToNetworkACL := make(map[*api.URL]auth.EntitlementReporter)
	for projectName, acls := range aclNames {
		authProjectName := projectName
		if !allProjects {
			authProjectName = effectiveProjectName
		}

		allowedACLNames := make([]string, 0, len(acls))
		for _, aclName := range acls {
			if userHasPermission(entity.NetworkACLURL(authProjectName, aclName)) {
				allowedACLNames = append(allowedACLNames, aclName)
			}
		}

		if recursion == 0 {
			for _, aclName := range allowedACLNames {
				resultString = append(resultString, api.NewURL().Path(version.APIVersion, "network-acls", aclName).String())
			}

			continue
		}

		// Find the users of all listed ACLs of the project in one pass, as each pass reads every network, profile and instance.
		usedBy, _ := acl.UsedByNames(r.Context(), s, authProjectName, allowedACLNames...) // Ignore errors in UsedBy, will return nil.

		for _, aclName := range allowedACLNames {
			netACL, err := acl.LoadByName(r.Context(), s, authProjectName, aclName)
			if err != nil {
				return response.SmartError(err)
			}

			netACLInfo := netACL.Info()
			netACLInfo.UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, usedBy[aclName])
			netACLInfo.Project = projectName

			resultMap = append(resultMap, netACLInfo)
			urlToNetworkACL[entity.NetworkACLURL(authProjectName, aclName)] = netACLInfo
		}
	}

	if recursion == 0 {
		return response.SyncResponse(true, resultString)
	}

	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeNetworkACL, withEntitlements, urlToNetworkACL)
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponse(true, resultMap)
}

// swagger:operation POST /1.0/network-acls network-acls network_acls_post
//
//	Add a network ACL
//
//	Creates a new network ACL.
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
//	    name: acl
//	    description: ACL
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworkACLsPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLsPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	requestProject := request.ProjectParam(r)
	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	req := api.NetworkACLsPost{}

	// Parse the request into a record.
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	_, err = acl.LoadByName(r.Context(), s, effectiveProjectName, req.Name)
	if err == nil {
		return response.BadRequest(errors.New("The network ACL already exists"))
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		err = acl.Create(ctx, s, effectiveProjectName, &req)
		if err != nil {
			return err
		}

		netACL, err := acl.LoadByName(ctx, s, effectiveProjectName, req.Name)
		if err != nil {
			return err
		}

		s.Events.SendLifecycle(effectiveProjectName, lifecycle.NetworkACLCreated.Event(netACL, request.CreateRequestor(ctx), nil))

		return nil
	}

	args := operations.OperationArgs{
		ProjectName: requestProject,
		Type:        operationtype.NetworkACLCreate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   entity.ProjectURL(effectiveProjectName),
		Metadata: map[string]any{
			api.MetadataEntityURL: entity.NetworkACLURL(requestProject, req.Name).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation DELETE /1.0/network-acls/{name} network-acls network_acl_delete
//
//	Delete the network ACL
//
//	Removes the network ACL.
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
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLDelete(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	aclName := r.PathValue("name")
	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	clientType := requestor.ClientType()

	// Load the ACL before creating the operation so we can return a synchronous 404 if not found.
	netACL, err := acl.LoadByName(r.Context(), s, effectiveProjectName, aclName)
	if err != nil {
		return response.SmartError(err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		err := netACL.Delete(ctx)
		if err != nil {
			return fmt.Errorf("Failed deleting network ACL %q: %w", netACL.Info().Name, err)
		}

		if !clientType.IsClusterOperationNotification() {
			s.Events.SendLifecycle(effectiveProjectName, lifecycle.NetworkACLDeleted.Event(netACL, request.CreateRequestor(ctx), nil))
		}

		return nil
	}

	if clientType.IsClusterOperationNotification() {
		err := run(r.Context(), nil)
		if err != nil {
			return response.SmartError(err)
		}

		return response.EmptySyncResponse
	}

	args := operations.OperationArgs{
		ProjectName: request.ProjectParam(r),
		Type:        operationtype.NetworkACLDelete,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   entity.NetworkACLURL(effectiveProjectName, aclName),
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation GET /1.0/network-acls/{name} network-acls network_acl_get
//
//	Get the network ACL
//
//	Gets a specific network ACL.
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
//	responses:
//	  "200":
//	    description: ACL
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
//	          $ref: "#/definitions/NetworkACL"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	aclName := r.PathValue("name")
	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeNetworkACL, false)
	if err != nil {
		return response.SmartError(err)
	}

	netACL, err := acl.LoadByName(r.Context(), s, projectName, aclName)
	if err != nil {
		return response.SmartError(err)
	}

	info := netACL.Info()
	info.UsedBy, err = netACL.UsedBy()
	if err != nil {
		return response.SmartError(err)
	}

	info.UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, info.UsedBy)
	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeNetworkACL, withEntitlements, map[*api.URL]auth.EntitlementReporter{entity.NetworkACLURL(projectName, aclName): info})
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponseETag(true, info, netACL.Etag())
}

// swagger:operation PATCH /1.0/network-acls/{name} network-acls network_acl_patch
//
//  Partially update the network ACL
//
//  Updates a subset of the network ACL configuration.
//
//  ---
//  consumes:
//    - application/json
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      example: default
//    - in: body
//      name: acl
//      description: ACL configuration
//      required: true
//      schema:
//        $ref: "#/definitions/NetworkACLPut"
//  responses:
//    "202":
//      $ref: "#/responses/Operation"
//    "400":
//      $ref: "#/responses/BadRequest"
//    "403":
//      $ref: "#/responses/Forbidden"
//    "412":
//      $ref: "#/responses/PreconditionFailed"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation PUT /1.0/network-acls/{name} network-acls network_acl_put
//
//	Update the network ACL
//
//	Updates the entire network ACL configuration.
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
//	    name: acl
//	    description: ACL configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworkACLPut"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLPut(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	aclName := r.PathValue("name")
	// Get the existing Network ACL.
	netACL, err := acl.LoadByName(r.Context(), s, projectName, aclName)
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the ETag.
	err = util.EtagCheck(r, netACL.Etag())
	if err != nil {
		return response.PreconditionFailed(err)
	}

	req := api.NetworkACLPut{}

	// Decode the request.
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if r.Method == http.MethodPatch {
		// If config being updated via "patch" method, then merge all existing config with the keys that
		// are present in the request config.
		for k, v := range netACL.Info().Config {
			_, ok := req.Config[k]
			if !ok {
				req.Config[k] = v
			}
		}
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	clientType := requestor.ClientType()

	run := func(ctx context.Context, op *operations.Operation) error {
		err = netACL.Update(ctx, &req, clientType)
		if err != nil {
			return err
		}

		if !clientType.IsClusterOperationNotification() {
			requestor := request.CreateRequestor(ctx)
			s.Events.SendLifecycle(projectName, lifecycle.NetworkACLUpdated.Event(netACL, requestor, nil))
		}

		return nil
	}

	if clientType.IsClusterOperationNotification() {
		// Operation notification from the leader node: handle synchronously.
		err := run(r.Context(), nil)
		if err != nil {
			return response.SmartError(err)
		}

		return response.EmptySyncResponse
	}

	args := operations.OperationArgs{
		ProjectName: request.ProjectParam(r),
		Type:        operationtype.NetworkACLUpdate,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   entity.NetworkACLURL(projectName, aclName),
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation POST /1.0/network-acls/{name} network-acls network_acl_post
//
//	Rename the network ACL
//
//	Renames an existing network ACL.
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
//	    name: acl
//	    description: ACL rename request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworkACLPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	aclName := r.PathValue("name")
	requestProject := request.ProjectParam(r)
	effectiveProjectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	req := api.NetworkACLPost{}

	// Parse the request.
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Get the existing Network ACL.
	netACL, err := acl.LoadByName(r.Context(), s, effectiveProjectName, aclName)
	if err != nil {
		return response.SmartError(err)
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		err = netACL.Rename(ctx, req.Name)
		if err != nil {
			return err
		}

		requestor := request.CreateRequestor(ctx)
		lc := lifecycle.NetworkACLRenamed.Event(netACL, requestor, logger.Ctx{"old_name": aclName})
		s.Events.SendLifecycle(effectiveProjectName, lc)

		return nil
	}

	args := operations.OperationArgs{
		ProjectName: requestProject,
		Type:        operationtype.NetworkACLRename,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		EntityURL:   entity.NetworkACLURL(effectiveProjectName, aclName),
		Metadata: map[string]any{
			api.MetadataOriginalEntityURL: entity.NetworkACLURL(requestProject, aclName).String(),
			api.MetadataEntityURL:         entity.NetworkACLURL(requestProject, req.Name).String(),
		},
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation GET /1.0/network-acls/{name}/log network-acls network_acl_log_get
//
//	Get the network ACL log
//
//	Gets a specific network ACL log entries.
//
//	---
//	produces:
//	  - application/octet-stream
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	responses:
//	  "200":
//	     description: Raw log file
//	     content:
//	       application/octet-stream:
//	         schema:
//	           type: string
//	           example: LOG-ENTRY
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkACLLogGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName, err := request.GetContextValue[string](r.Context(), request.CtxEffectiveProjectName)
	if err != nil {
		return response.SmartError(err)
	}

	aclName := r.PathValue("name")
	netACL, err := acl.LoadByName(r.Context(), s, projectName, aclName)
	if err != nil {
		return response.SmartError(err)
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	log, err := netACL.GetLog(r.Context(), requestor.ClientType())
	if err != nil {
		return response.SmartError(err)
	}

	ent := response.FileResponseEntry{}
	ent.File = bytes.NewReader([]byte(log))
	ent.FileModified = time.Now()
	ent.FileSize = int64(len(log))

	return response.FileResponse([]response.FileResponseEntry{ent}, nil)
}
