package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/instance"
	instanceDrivers "github.com/canonical/lxd/lxd/instance/drivers"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/placement"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/validate"
	"github.com/canonical/lxd/shared/version"
)

type evacuateStopFunc func(ctx context.Context, inst instance.Instance) error
type evacuateMigrateFunc func(ctx context.Context, s *state.State, inst instance.Instance, targetMemberInfo *db.NodeInfo, live bool, startInstance bool, op *operations.Operation) error

const clusterMemberEvacuateRestoreConflictReference = "cluster-member-evacuation"

type evacuateOpts struct {
	s               *state.State
	gateway         *cluster.Gateway
	instances       []instance.Instance
	mode            string
	srcMemberName   string
	stopInstance    evacuateStopFunc
	migrateInstance evacuateMigrateFunc
	op              *operations.Operation
}

var clusterMembersCmd = APIEndpoint{
	Path:        "cluster/members",
	MetricsType: entity.TypeClusterMember,

	Get:  APIEndpointAction{Handler: clusterMembersGet, AccessHandler: allowAuthenticated},
	Post: APIEndpointAction{Handler: clusterMembersPost, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
}

var clusterMemberCmd = APIEndpoint{
	Path:        "cluster/members/{name}",
	MetricsType: entity.TypeClusterMember,

	Delete: APIEndpointAction{Handler: clusterMemberDelete, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
	Get:    APIEndpointAction{Handler: clusterMemberGet, AccessHandler: allowAuthenticated},
	Patch:  APIEndpointAction{Handler: clusterMemberPatch, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
	Put:    APIEndpointAction{Handler: clusterMemberPut, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
	Post:   APIEndpointAction{Handler: clusterMemberPost, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
}

var clusterMemberStateCmd = APIEndpoint{
	Path:        "cluster/members/{name}/state",
	MetricsType: entity.TypeClusterMember,

	Get:  APIEndpointAction{Handler: clusterMemberStateGet, AccessHandler: allowAuthenticated},
	Post: APIEndpointAction{Handler: clusterMemberStatePost, AccessHandler: allowPermission(entity.TypeServer, auth.EntitlementCanEdit)},
}

// swagger:operation GET /1.0/cluster/members cluster cluster_members_get
//
//  Get the cluster members
//
//  Returns a list of cluster members (URLs).
//
//  ---
//  produces:
//    - application/json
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
//                "/1.0/cluster/members/lxd01",
//                "/1.0/cluster/members/lxd02"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/cluster/members?recursion=1 cluster cluster_members_get_recursion1
//
//	Get the cluster members
//
//	Returns a list of cluster members (structs).
//
//	---
//	produces:
//	  - application/json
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
//	          description: List of cluster members
//	          items:
//	            $ref: "#/definitions/ClusterMember"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/cluster/members?recursion=2 cluster cluster_members_get_recursion2
//
//	Get the cluster members with their state
//
//	Returns a list of cluster members (structs) including their state.
//	The state of each member is fetched in parallel. It is null for offline
//	members and for members whose state could not be retrieved.
//
//	---
//	produces:
//	  - application/json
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
//	          description: List of cluster members
//	          items:
//	            $ref: "#/definitions/ClusterMemberFull"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMembersGet(d *Daemon, r *http.Request) response.Response {
	recursion, _ := util.IsRecursionRequest(r)
	s := d.State()

	leaderInfo, err := s.LeaderInfo()
	if err != nil {
		return response.InternalError(err)
	}

	if !leaderInfo.Clustered {
		return response.InternalError(cluster.ErrNodeIsNotClustered)
	}

	var raftNodes []db.RaftNode
	err = s.DB.Node.Transaction(r.Context(), func(ctx context.Context, tx *db.NodeTx) error {
		raftNodes, err = tx.GetRaftNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading RAFT nodes: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	var members []db.NodeInfo
	var membersInfo []api.ClusterMember
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		failureDomains, err := tx.GetFailureDomainsNames(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading failure domains names: %w", err)
		}

		members, err = tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		if recursion > 0 {
			memberFailureDomains, err := tx.GetNodesFailureDomains(ctx)
			if err != nil {
				return fmt.Errorf("Failed loading member failure domains: %w", err)
			}

			args := db.NodeInfoArgs{
				LeaderAddress:        leaderInfo.Address,
				FailureDomains:       failureDomains,
				MemberFailureDomains: memberFailureDomains,
				OfflineThreshold:     s.GlobalConfig.OfflineThreshold(),
				Members:              members,
				RaftNodes:            raftNodes,
			}

			membersInfo = make([]api.ClusterMember, 0, len(members))
			for i := range members {
				member, err := members[i].ToAPI(ctx, tx, args)
				if err != nil {
					return err
				}

				membersInfo = append(membersInfo, *member)
			}
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if recursion > 1 {
		offlineThreshold := s.GlobalConfig.OfflineThreshold()
		membersFull := make([]api.ClusterMemberFull, len(membersInfo))

		var wg sync.WaitGroup
		for i := range members {
			membersFull[i].ClusterMember = membersInfo[i]

			if members[i].IsOffline(offlineThreshold) {
				continue
			}

			wg.Go(func() {
				memberState, err := clusterMemberStateFetch(r.Context(), s, members[i])
				if err != nil {
					logger.Warn("Failed getting cluster member state", logger.Ctx{"member": members[i].Name, "err": err})
					return
				}

				membersFull[i].State = memberState
			})
		}

		wg.Wait()

		return response.SyncResponse(true, membersFull)
	}

	if recursion > 0 {
		return response.SyncResponse(true, membersInfo)
	}

	urls := make([]string, 0, len(members))
	for _, member := range members {
		u := api.NewURL().Path(version.APIVersion, "cluster", "members", member.Name)
		urls = append(urls, u.String())
	}

	return response.SyncResponse(true, urls)
}

// clusterMemberStateFetch returns the state of the given cluster member, either locally or by querying the member.
func clusterMemberStateFetch(ctx context.Context, s *state.State, member db.NodeInfo) (*api.ClusterMemberState, error) {
	if member.Name == s.ServerName {
		return cluster.MemberState(ctx, s)
	}

	client, err := cluster.Connect(ctx, member.Address, s.Endpoints.NetworkCert(), s.ServerCert(), false)
	if err != nil {
		return nil, fmt.Errorf("Failed connecting to cluster member %q: %w", member.Name, err)
	}

	memberState, _, err := client.GetClusterMemberState(member.Name)
	if err != nil {
		return nil, fmt.Errorf("Failed getting state of cluster member %q: %w", member.Name, err)
	}

	return memberState, nil
}

var clusterMembersPostMu sync.Mutex // Used to prevent races when creating cluster join tokens.

// swagger:operation POST /1.0/cluster/members cluster cluster_members_post
//
//	Request a join token
//
//	Requests a join token to add a cluster member.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster
//	    description: Cluster member add request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterMembersPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMembersPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	req := api.ClusterMembersPost{}

	// Parse the request.
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if !s.ServerClustered {
		return response.BadRequest(errors.New("This server is not clustered"))
	}

	if req.ServerName == "none" {
		return response.BadRequest(fmt.Errorf("Join token name cannot be %q", req.ServerName))
	}

	expiry, err := shared.GetExpiry(time.Now(), s.GlobalConfig.ClusterJoinTokenExpiry())
	if err != nil {
		return response.BadRequest(err)
	}

	// Get target addresses for existing online members, so that it can be encoded into the join token so that
	// the joining member will not have to specify a joining address during the join process.
	// Use anonymous interface type to align with how the API response will be returned for consistency when
	// retrieving remote operations.
	onlineNodeAddresses := make([]any, 0)

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the nodes.
		members, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		// Filter to online members.
		onlineNodeAddresses = make([]any, 0, len(members))
		for _, member := range members {
			if member.State == db.ClusterMemberStateEvacuated || member.IsOffline(s.GlobalConfig.OfflineThreshold()) {
				continue
			}

			onlineNodeAddresses = append(onlineNodeAddresses, member.Address)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if len(onlineNodeAddresses) < 1 {
		return response.InternalError(errors.New("There are no online cluster members"))
	}

	// Lock to prevent concurrent requests racing the operationsGetByType function and creating duplicates.
	// We have to do this because collecting all of the operations from existing cluster members can take time.
	clusterMembersPostMu.Lock()
	defer clusterMembersPostMu.Unlock()

	// Remove any existing join tokens for the requested cluster member, this way we only ever have one active
	// join token for each potential new member, and it has the most recent active members list for joining.
	// This also ensures any historically unused (but potentially published) join tokens are removed.
	ops, err := operationsGetByType(r.Context(), s, "", operationtype.ClusterJoinToken, false)
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed getting cluster join token operations: %w", err))
	}

	for _, op := range ops {
		if op.StatusCode != api.Running {
			continue // Tokens are single use, so if cancelled but not deleted yet its not available.
		}

		opServerName, ok := op.Metadata["serverName"]
		if !ok {
			continue
		}

		if opServerName == req.ServerName {
			// Join token operation matches requested server name, so lets cancel it.
			logger.Warn("Cancelling duplicate join token operation", logger.Ctx{"operation": op.ID, "serverName": opServerName})
			err = operationCancelToken(r.Context(), s, "", op)
			if err != nil {
				return response.InternalError(fmt.Errorf("Failed cancelling operation %q: %w", op.ID, err))
			}
		}
	}

	// Generate join secret for new member. This will be stored inside the join token operation and will be
	// supplied by the joining member (encoded inside the join token) which will allow us to lookup the correct
	// operation in order to validate the requested joining server name is correct and authorised.
	joinSecret, err := shared.RandomCryptoString()
	if err != nil {
		return response.InternalError(err)
	}

	// Generate fingerprint of network certificate so joining member can automatically trust the correct
	// certificate when it is presented during the join process.
	fingerprint, err := shared.CertFingerprintStr(string(s.Endpoints.NetworkPublicKey()))
	if err != nil {
		return response.InternalError(err)
	}

	meta := map[string]any{
		"serverName":  req.ServerName, // Add server name to allow validation of name during join process.
		"secret":      joinSecret,
		"fingerprint": fingerprint,
		"addresses":   onlineNodeAddresses,
		"expiresAt":   expiry,
	}

	args := operations.OperationArgs{
		Type:     operationtype.ClusterJoinToken,
		Class:    operationtype.OperationClassToken,
		Metadata: meta,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	s.Events.SendLifecycle(request.ProjectParam(r), lifecycle.ClusterTokenCreated.Event("members", op.EventLifecycleRequestor(), nil))

	return response.OperationResponse(op)
}

// swagger:operation GET /1.0/cluster/members/{name} cluster cluster_member_get
//
//	Get the cluster member
//
//	Gets a specific cluster member.
//
//	---
//	produces:
//	  - application/json
//	responses:
//	  "200":
//	    description: Cluster member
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
//	          $ref: "#/definitions/ClusterMember"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMemberGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	leaderInfo, err := s.LeaderInfo()
	if err != nil {
		return response.InternalError(err)
	}

	if !leaderInfo.Clustered {
		return response.InternalError(cluster.ErrNodeIsNotClustered)
	}

	name := r.PathValue("name")
	var raftNodes []db.RaftNode
	err = s.DB.Node.Transaction(r.Context(), func(ctx context.Context, tx *db.NodeTx) error {
		raftNodes, err = tx.GetRaftNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading RAFT nodes: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	var memberInfo *api.ClusterMember
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		failureDomains, err := tx.GetFailureDomainsNames(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading failure domains names: %w", err)
		}

		memberFailureDomains, err := tx.GetNodesFailureDomains(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading member failure domains: %w", err)
		}

		members, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		var member db.NodeInfo
		for _, m := range members {
			if m.Name == name {
				member = m
				break
			}
		}

		if member.ID == 0 {
			return api.StatusErrorf(http.StatusNotFound, "Cluster member not found %v", member)
		}

		args := db.NodeInfoArgs{
			LeaderAddress:        leaderInfo.Address,
			FailureDomains:       failureDomains,
			MemberFailureDomains: memberFailureDomains,
			OfflineThreshold:     s.GlobalConfig.OfflineThreshold(),
			Members:              members,
			RaftNodes:            raftNodes,
		}

		memberInfo, err = member.ToAPI(ctx, tx, args)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	return response.SyncResponseETag(true, memberInfo, memberInfo.Writable())
}

// swagger:operation PATCH /1.0/cluster/members/{name} cluster cluster_member_patch
//
//	Partially update the cluster member
//
//	Updates a subset of the cluster member configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster
//	    description: Cluster member configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterMemberPut"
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
func clusterMemberPatch(d *Daemon, r *http.Request) response.Response {
	return updateClusterMember(d.State(), d.gateway, r, true)
}

// swagger:operation PUT /1.0/cluster/members/{name} cluster cluster_member_put
//
//	Update the cluster member
//
//	Updates the entire cluster member configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster
//	    description: Cluster member configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterMemberPut"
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
func clusterMemberPut(d *Daemon, r *http.Request) response.Response {
	return updateClusterMember(d.State(), d.gateway, r, false)
}

// updateClusterMember is shared between clusterMemberPut and clusterMemberPatch.
func updateClusterMember(s *state.State, gateway *cluster.Gateway, r *http.Request, isPatch bool) response.Response {
	name := r.PathValue("name")
	resp := forwardedResponseToNode(r.Context(), s, name)
	if resp != nil {
		return resp
	}

	leaderAddress, err := gateway.LeaderAddress()
	if err != nil {
		return response.InternalError(err)
	}

	var raftNodes []db.RaftNode
	err = s.DB.Node.Transaction(r.Context(), func(ctx context.Context, tx *db.NodeTx) error {
		raftNodes, err = tx.GetRaftNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading RAFT nodes: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	var member db.NodeInfo
	var memberInfo *api.ClusterMember
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		failureDomains, err := tx.GetFailureDomainsNames(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading failure domains names: %w", err)
		}

		memberFailureDomains, err := tx.GetNodesFailureDomains(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading member failure domains: %w", err)
		}

		members, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		for _, m := range members {
			if m.Name == name {
				member = m
				break
			}
		}

		if member.ID == 0 {
			return api.StatusErrorf(http.StatusNotFound, "Cluster member not found")
		}

		args := db.NodeInfoArgs{
			LeaderAddress:        leaderAddress,
			FailureDomains:       failureDomains,
			MemberFailureDomains: memberFailureDomains,
			OfflineThreshold:     s.GlobalConfig.OfflineThreshold(),
			Members:              members,
			RaftNodes:            raftNodes,
		}

		memberInfo, err = member.ToAPI(ctx, tx, args)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the request is fine
	err = util.EtagCheck(r, memberInfo.Writable())
	if err != nil {
		return response.PreconditionFailed(err)
	}

	// Parse the request
	req := api.ClusterMemberPut{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Validate the request (preserves automatic roles)
	req.Roles, err = validateClusterMemberRoles(memberInfo.Roles, req.Roles)
	if err != nil {
		return response.BadRequest(err)
	}

	// Validate config before database transaction.
	err = clusterValidateConfig(req.Config)
	if err != nil {
		return response.BadRequest(err)
	}

	// Nodes must belong to at least one group.
	if len(req.Groups) == 0 {
		return response.BadRequest(errors.New("Cluster members need to belong to at least one group"))
	}

	// Convert the roles.
	newRoles := make([]db.ClusterRole, 0, len(req.Roles))
	for _, role := range req.Roles {
		newRoles = append(newRoles, db.ClusterRole(role))
	}

	// Update the database
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		nodeInfo, err := tx.GetNodeByName(ctx, name)
		if err != nil {
			return fmt.Errorf("Loading node information: %w", err)
		}

		if isPatch {
			// Populate request config with current values.
			if req.Config == nil {
				req.Config = nodeInfo.Config
			} else {
				for k, v := range nodeInfo.Config {
					_, ok := req.Config[k]
					if !ok {
						req.Config[k] = v
					}
				}
			}
		}

		// Update node config.
		err = tx.UpdateNodeConfig(ctx, nodeInfo.ID, req.Config)
		if err != nil {
			return fmt.Errorf("Failed updating cluster member config: %w", err)
		}

		// Update the description.
		if req.Description != memberInfo.Description {
			err = tx.SetDescription(nodeInfo.ID, req.Description)
			if err != nil {
				return fmt.Errorf("Update description: %w", err)
			}
		}

		// Update the roles.
		err = tx.UpdateNodeRoles(nodeInfo.ID, newRoles)
		if err != nil {
			return fmt.Errorf("Update roles: %w", err)
		}

		err = tx.UpdateNodeFailureDomain(ctx, nodeInfo.ID, req.FailureDomain)
		if err != nil {
			return fmt.Errorf("Update failure domain: %w", err)
		}

		// Update the cluster groups.
		err = tx.UpdateNodeClusterGroups(ctx, nodeInfo.ID, req.Groups)
		if err != nil {
			return fmt.Errorf("Update cluster groups: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// If cluster roles changed, then distribute the info to all members.
	if s.Endpoints != nil && clusterRolesChanged(member.Roles, newRoles) {
		cluster.NotifyHeartbeat(s, gateway)
	}

	requestor := request.CreateRequestor(r.Context())
	s.Events.SendLifecycle(request.ProjectParam(r), lifecycle.ClusterMemberUpdated.Event(name, requestor, nil))

	return response.EmptySyncResponse
}

// clusterRolesChanged checks whether custom roles have changed between oldRoles and newRoles.
func clusterRolesChanged(oldRoles []db.ClusterRole, newRoles []db.ClusterRole) bool {
	// Get custom roles to check against.
	customRoles := slices.Collect(maps.Values(db.ClusterRoles[db.ClusterRoleClassCustom]))

	// Filter roles to only custom (user-assignable) roles.
	newCustomRoles := make([]db.ClusterRole, 0, len(newRoles))
	oldCustomRoles := make([]db.ClusterRole, 0, len(oldRoles))

	for _, role := range newRoles {
		if slices.Contains(customRoles, role) {
			newCustomRoles = append(newCustomRoles, role)
		}
	}

	for _, role := range oldRoles {
		if slices.Contains(customRoles, role) {
			oldCustomRoles = append(oldCustomRoles, role)
		}
	}

	// Sort old and new roles for comparison.
	sortedOld := slices.Sorted(slices.Values(oldCustomRoles))
	sortedNew := slices.Sorted(slices.Values(newCustomRoles))

	return !slices.Equal(sortedOld, sortedNew)
}

// validateClusterMemberRoles validates and normalizes the requested roles for a cluster member update.
// It preserves any automatic roles not included in the request, then validates that:
// - Automatic roles cannot be added manually.
// - All requested roles are valid (exist in [db.ClusterRoles] map).
// - No duplicate roles are present in the request.
//
// Returns the normalized role list with automatic roles preserved.
func validateClusterMemberRoles(currentRoles []string, requestedRoles []string) ([]string, error) {
	// Used to check if a role is automatic.
	isAutomaticRole := func(role string) bool {
		return slices.Contains(slices.Collect(maps.Values(db.ClusterRoles[db.ClusterRoleClassAutomatic])), db.ClusterRole(role))
	}

	// Used to check if a role exists in either custom or automatic roles.
	isValidRole := func(role string) bool {
		for _, roles := range db.ClusterRoles {
			if slices.Contains(slices.Collect(maps.Values(roles)), db.ClusterRole(role)) {
				return true
			}
		}

		return false
	}

	// Preserve automatic roles not included in request.
	// This prevents removing automatic roles when updating cluster members.
	normalizedRoles := make([]string, len(requestedRoles))
	copy(normalizedRoles, requestedRoles)

	for _, currentRole := range currentRoles {
		if !slices.Contains(normalizedRoles, currentRole) && isAutomaticRole(currentRole) {
			normalizedRoles = append(normalizedRoles, currentRole)
		}
	}

	// Track seen roles to detect duplicates.
	seenRoles := make(map[string]bool, len(normalizedRoles))

	// Validate each role in the normalized list.
	for _, role := range normalizedRoles {
		// Check for duplicates
		if seenRoles[role] {
			return nil, fmt.Errorf("Duplicate role %q in request", role)
		}

		seenRoles[role] = true

		// Check if role exists and validate it.
		if !isValidRole(role) {
			return nil, fmt.Errorf("Invalid cluster role %q", role)
		}

		// Custom roles are always allowed.
		if !isAutomaticRole(role) {
			continue
		}

		// Automatic roles: can only be kept, not added.
		if !slices.Contains(currentRoles, role) {
			return nil, fmt.Errorf("The automatically assigned %q role cannot be added manually", role)
		}
	}

	return normalizedRoles, nil
}

// clusterValidateConfig validates the configuration keys/values for cluster members.
func clusterValidateConfig(config map[string]string) error {
	clusterConfigKeys := map[string]func(value string) error{
		// lxdmeta:generate(entities=cluster; group=cluster; key=scheduler.instance)
		// Possible values are `all`, `manual`, and `group`. See
		// {ref}`clustering-instance-placement` for more information.
		// ---
		//  type: string
		//  defaultdesc: `all`
		//  shortdesc: Controls how instances are scheduled to run on this member
		"scheduler.instance": validate.Optional(validate.IsOneOf("all", "group", "manual")),
	}

	for k, v := range config {
		// User keys are free for all.

		// lxdmeta:generate(entities=cluster; group=cluster; key=user.*)
		// User keys can be used in search.
		// ---
		//  type: string
		//  shortdesc: Free form user key/value storage
		if strings.HasPrefix(k, "user.") {
			continue
		}

		validator, ok := clusterConfigKeys[k]
		if !ok {
			return fmt.Errorf("Invalid cluster configuration key %q", k)
		}

		err := validator(v)
		if err != nil {
			return fmt.Errorf("Invalid cluster configuration key %q value", k)
		}
	}

	return nil
}

// swagger:operation POST /1.0/cluster/members/{name} cluster cluster_member_post
//
//	Rename the cluster member
//
//	Renames an existing cluster member.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster
//	    description: Cluster member rename request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterMemberPost"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMemberPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	memberName := r.PathValue("name")
	var err error
	// Forward request.
	resp := forwardedResponseToNode(r.Context(), s, memberName)
	if resp != nil {
		return resp
	}

	req := api.ClusterMemberPost{}

	// Parse the request
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		err := tx.RenameNode(ctx, memberName, req.ServerName)
		if err != nil {
			return err
		}

		// Keep the member's server certificate trust store entry in sync with the member name. The entry is keyed
		// by name, so leaving it under the old name would strand it when the member is later removed, which keeps
		// the removed member's server certificate trusted.
		return dbCluster.RenameIdentityByNameAndType(ctx, tx.Tx(), memberName, req.ServerName, api.IdentityTypeCertificateServer)
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Update local server name.
	d.globalConfigMu.Lock()
	d.serverName = req.ServerName
	d.globalConfigMu.Unlock()

	d.events.SetLocalLocation(d.serverName)

	requestor := request.CreateRequestor(r.Context())
	s.Events.SendLifecycle(request.ProjectParam(r), lifecycle.ClusterMemberRenamed.Event(req.ServerName, requestor, logger.Ctx{"old_name": memberName}))

	return response.EmptySyncResponse
}

// swagger:operation DELETE /1.0/cluster/members/{name} cluster cluster_member_delete
//
//	Delete the cluster member
//
//	Removes the member from the cluster.
//
//	---
//	produces:
//	  - application/json
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMemberDelete(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// Redirect all requests to the leader, which is the one with
	// knowledge of which nodes are part of the raft cluster.
	leaderInfo, err := s.LeaderInfo()
	if err != nil {
		return response.SmartError(err)
	}

	if !leaderInfo.Clustered {
		return response.InternalError(cluster.ErrNodeIsNotClustered)
	}

	name := r.PathValue("name")
	force := shared.IsTrue(r.FormValue("force"))

	localClusterAddress := s.LocalConfig.ClusterAddress()

	var localInfo, leaderNodeInfo db.NodeInfo
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		localInfo, err = tx.GetNodeByAddress(ctx, localClusterAddress)
		if err != nil {
			return fmt.Errorf("Failed loading local member info %q: %w", localClusterAddress, err)
		}

		leaderNodeInfo, err = tx.GetNodeByAddress(ctx, leaderInfo.Address)
		if err != nil {
			return fmt.Errorf("Failed loading leader member info %q: %w", leaderInfo.Address, err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Get information about the cluster.
	var nodes []db.RaftNode
	err = s.DB.Node.Transaction(r.Context(), func(ctx context.Context, tx *db.NodeTx) error {
		var err error
		nodes, err = tx.GetRaftNodes(ctx)
		return err
	})
	if err != nil {
		return response.SmartError(fmt.Errorf("Cannot get raft nodes: %w", err))
	}

	if !leaderInfo.Leader {
		if localInfo.Name == name {
			// If the member being removed is ourselves and we are not the leader, then lock the
			// clusterPutDisableMu before we forward the request to the leader, so that when the leader
			// goes on to request clusterPutDisable back to ourselves it won't be actioned until we
			// have returned this request back to the original client.
			clusterPutDisableMu.Lock()
			logger.Info("Acquired cluster self removal lock", logger.Ctx{"member": localInfo.Name})

			go func() {
				<-r.Context().Done() // Wait until request is finished.

				logger.Info("Releasing cluster self removal lock", logger.Ctx{"member": localInfo.Name})
				clusterPutDisableMu.Unlock()
			}()
		}

		logger.Debug("Redirect member delete request", logger.Ctx{"leader": leaderInfo.Address})
		client, err := cluster.Connect(r.Context(), leaderInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), false)
		if err != nil {
			return response.SmartError(err)
		}

		err = client.DeleteClusterMember(name, force)
		if err != nil {
			return response.SmartError(err)
		}

		// If we are the only remaining node, wait until promotion to leader,
		// then update cluster certs.
		if name == leaderNodeInfo.Name && len(nodes) == 2 {
			err = d.gateway.WaitLeadership()
			if err != nil {
				return response.SmartError(err)
			}

			authConnRelease(r.Context())
			s.UpdateIdentityCache()
		}

		return response.ManualResponse(func(w http.ResponseWriter) error {
			err := response.EmptySyncResponse.Render(w, r)
			if err != nil {
				return err
			}

			// Send the response before replacing the LXD daemon process.
			f, ok := w.(http.Flusher)
			if !ok {
				return errors.New("http.ResponseWriter is not type http.Flusher")
			}

			f.Flush()

			return nil
		})
	}

	// Get lock now we are on leader.
	d.clusterMembershipMutex.Lock()
	defer d.clusterMembershipMutex.Unlock()

	// If we are removing the leader of a 2 node cluster, ensure the other node can be a leader.
	if name == leaderNodeInfo.Name && len(nodes) == 2 {
		for i := range nodes {
			if nodes[i].Address != leaderInfo.Address && nodes[i].Role != db.RaftVoter {
				// Promote the remaining node.
				nodes[i].Role = db.RaftVoter
				err := changeMemberRole(r.Context(), s, nodes[i].Address, nodes)
				if err != nil {
					return response.SmartError(fmt.Errorf("Cannot promote remaining cluster member to leader: %w", err))
				}

				break
			}
		}
	}

	logger.Info("Deleting member from cluster", logger.Ctx{"name": name, "force": force})

	err = autoSyncImages(s.ShutdownCtx, s)
	if err != nil {
		if !force {
			return response.SmartError(fmt.Errorf("Failed syncing images: %w", err))
		}

		// If force is set, only show a warning instead of returning an error.
		logger.Warn("Failed syncing images")
	}

	// First check that the node is clear from containers and images and
	// make it leave the database cluster, if it's part of it.
	address, err := cluster.Leave(s, d.gateway, name, force)
	if err != nil {
		return response.SmartError(err)
	}

	if !force {
		// Try to gracefully delete all networks and storage pools on it.
		// Use ClientTypeOperationNotifier so the leaving member only deletes its local
		// networks and storage pools without propagating the operation to other cluster members.
		client, err := cluster.ConnectNotification(r.Context(), address, s.Endpoints.NetworkCert(), s.ServerCert(), request.ClientTypeOperationNotifier)
		if err != nil {
			return response.SmartError(err)
		}

		// Get a list of projects for networks.
		var networkProjectNames []string

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			networkProjectNames, err = dbCluster.GetProjectNames(ctx, tx.Tx())
			return err
		})
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed loading projects for networks: %w", err))
		}

		for _, networkProjectName := range networkProjectNames {
			var networks []string

			err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
				networks, err = tx.GetNetworks(ctx, networkProjectName)

				return err
			})
			if err != nil {
				return response.SmartError(err)
			}

			for _, name := range networks {
				op, err := client.UseProject(networkProjectName).DeleteNetwork(name)
				if err == nil {
					err = op.Wait()
				}

				if err != nil {
					return response.SmartError(err)
				}
			}
		}

		var pools []string

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Delete all the pools on this node
			pools, err = tx.GetStoragePoolNames(ctx)

			return err
		})
		if err != nil && !response.IsNotFoundError(err) {
			return response.SmartError(err)
		}

		for _, name := range pools {
			op, err := client.DeleteStoragePool(name)
			if err == nil {
				err = op.Wait()
			}

			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Remove node from the database
	err = cluster.Purge(s.DB.Cluster, name)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed removing member from database: %w", err))
	}

	memberRoles, evacuatedMembers, err := getClusterMemberRolesAndEvacuatedMembers(r.Context(), s)
	if err != nil {
		return response.SmartError(err)
	}

	err = rebalanceMemberRoles(r.Context(), s, d.gateway, nil, memberRoles, evacuatedMembers)
	if err != nil {
		logger.Warnf("Failed rebalancing dqlite nodes: %v", err)
	}

	// If this leader node removed itself, just disable clustering.
	if address == localClusterAddress {
		return clusterPutDisable(d, r, api.ClusterPut{})
	} else if !force {
		// Try to gracefully reset the database on the node.
		client, err := cluster.Connect(r.Context(), address, s.Endpoints.NetworkCert(), s.ServerCert(), true)
		if err != nil {
			return response.SmartError(err)
		}

		put := api.ClusterPut{
			Enabled: false,
		}

		_, err = client.UpdateCluster(put, "")
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed cleaning up the member: %w", err))
		}
	}

	// Refresh the trusted certificate cache now that the member certificate has been removed.
	// We do not need to notify the other members here because the next heartbeat will trigger member change
	// detection and updateIdentityCache is called as part of that.
	authConnRelease(r.Context())
	s.UpdateIdentityCache()

	// Ensure all images are available after this node has been deleted.
	err = autoSyncImages(s.ShutdownCtx, s)
	if err != nil {
		logger.Warn("Failed syncing images")
	}

	requestor := request.CreateRequestor(r.Context())
	s.Events.SendLifecycle(request.ProjectParam(r), lifecycle.ClusterMemberRemoved.Event(name, requestor, nil))

	return response.EmptySyncResponse
}

// swagger:operation GET /1.0/cluster/members/{name}/state cluster cluster_member_state_get
//
//	Get state of the cluster member
//
//	Gets state of a specific cluster member.
//
//	---
//	produces:
//	  - application/json
//	responses:
//	  "200":
//	    description: Cluster member state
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
//	          $ref: "#/definitions/ClusterMemberState"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMemberStateGet(d *Daemon, r *http.Request) response.Response {
	memberName := r.PathValue("name")
	s := d.State()

	// Forward request.
	resp := forwardedResponseToNode(r.Context(), s, memberName)
	if resp != nil {
		return resp
	}

	memberState, err := cluster.MemberState(r.Context(), s)
	if err != nil {
		return response.SmartError(err)
	}

	return response.SyncResponse(true, memberState)
}

// swagger:operation POST /1.0/cluster/members/{name}/state cluster cluster_member_state_post
//
//	Evacuate or restore a cluster member
//
//	Evacuates or restores a cluster member.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster
//	    description: Cluster member state
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterMemberStatePost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterMemberStatePost(d *Daemon, r *http.Request) response.Response {
	memberName := r.PathValue("name")
	var err error
	s := d.State()

	// Forward request
	resp := forwardedResponseToNode(r.Context(), s, memberName)
	if resp != nil {
		return resp
	}

	// Parse the request
	req := api.ClusterMemberStatePost{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Run some pre-checks before evacuating or restoring the cluster member.
	// It's important that those checks runs on the to be restored cluster member.
	if s.NetworkReady.Err() == nil {
		return response.BadRequest(fmt.Errorf("Cannot %s %q because some networks have not started yet", req.Action, d.serverName))
	} else if s.StorageReady.Err() == nil {
		return response.BadRequest(fmt.Errorf("Cannot %s %q because some storage pools have not started yet", req.Action, d.serverName))
	}

	switch req.Action {
	case api.ClusterMemberActionEvacuate:
		err = validateEvacuateRequest(r.Context(), s, memberName)
		if err != nil {
			return response.BadRequest(err)
		}

		if !req.Force {
			err = validateClusterMemberEvacuation(r.Context(), s, memberName)
			if err != nil {
				return response.BadRequest(err)
			}
		}

		stopFunc := func(ctx context.Context, inst instance.Instance) error {
			l := logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})

			// Get the shutdown timeout for the instance.
			timeout := inst.ExpandedConfig()["boot.host_shutdown_timeout"]
			val, err := strconv.Atoi(timeout)
			if err != nil {
				val = evacuateHostShutdownDefaultTimeout
			}

			// Start with a clean shutdown.
			err = inst.Shutdown(ctx, time.Duration(val)*time.Second)
			if err != nil {
				l.Warn("Failed shutting down instance, forcing stop", logger.Ctx{"err": err})

				// Fallback to forced stop.
				err = inst.Stop(ctx, false)
				if err != nil && !errors.Is(err, instanceDrivers.ErrInstanceIsStopped) {
					return fmt.Errorf("Failed stopping instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
				}
			}

			// Mark the instance as RUNNING in volatile so its state can be properly restored.
			err = inst.VolatileSet(map[string]string{"volatile.last_state.power": instance.PowerStateRunning})
			if err != nil {
				l.Warn("Failed setting instance state to RUNNING", logger.Ctx{"err": err})
			}

			return nil
		}

		migrateFunc := func(ctx context.Context, s *state.State, inst instance.Instance, targetMemberInfo *db.NodeInfo, live bool, startInstance bool, op *operations.Operation) error {
			// Migrate the instance.
			req := api.InstancePost{
				Name: inst.Name(),
				Live: live,
			}

			err := migrateInstance(ctx, s, inst, targetMemberInfo.Name, "", req, nil, op)
			if err != nil {
				return fmt.Errorf("Failed migrating instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
			}

			if !startInstance || live {
				return nil
			}

			// Start it back up on target.
			dest, err := cluster.Connect(ctx, targetMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), true)
			if err != nil {
				return fmt.Errorf("Failed connecting to destination %q for instance %q in project %q: %w", targetMemberInfo.Address, inst.Name(), inst.Project().Name, err)
			}

			dest = dest.UseProject(inst.Project().Name)

			reportEvacuationProgress(op, fmt.Sprintf("Starting %q in project %q", inst.Name(), inst.Project().Name))
			startOp, err := dest.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "start"}, "")
			if err != nil {
				return err
			}

			err = startOp.Wait()
			if err != nil {
				return err
			}

			return nil
		}

		run := func(ctx context.Context, op *operations.Operation) error {
			return evacuateClusterMember(ctx, s, d.gateway, op, memberName, req.Mode, req.Force, stopFunc, migrateFunc)
		}

		args := operations.OperationArgs{
			ProjectName: "",
			Type:        operationtype.ClusterMemberEvacuate,
			Class:       operationtype.OperationClassTask,
			RunHook:     run,
			// Use ConflictReference to enforce cluster-wide evacuation exclusivity; this prevents evacuation race conditions.
			ConflictReference: clusterMemberEvacuateRestoreConflictReference,
		}

		op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
		if err != nil {
			return response.SmartError(err)
		}

		return response.OperationResponse(op)
	case api.ClusterMemberActionRestore:
		ops, err := operationsGetByType(r.Context(), s, "", operationtype.ClusterMemberEvacuate, true)
		if err != nil {
			return response.SmartError(err)
		}

		for _, op := range ops {
			if op.Location == memberName && !op.StatusCode.IsFinal() {
				return response.BadRequest(fmt.Errorf("Cannot restore %q while an evacuate operation is in progress", memberName))
			}
		}

		return restoreClusterMember(d, r, req.Mode)
	}

	return response.BadRequest(fmt.Errorf("Unknown action %q", req.Action))
}

func reportEvacuationProgress(progressReporter ioprogress.ProgressReporter, message string) {
	if progressReporter == nil {
		return
	}

	handler := progressReporter.ProgressHandler("evacuation")
	handler(ioprogress.ProgressData{Text: message})
}

func evacuateClusterSetState(s *state.State, name string, state int) error {
	return s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the node.
		node, err := tx.GetNodeByName(ctx, name)
		if err != nil {
			return fmt.Errorf("Failed getting cluster member by name: %w", err)
		}

		if node.State == db.ClusterMemberStatePending {
			return errors.New("Cannot evacuate or restore a pending cluster member")
		}

		// Do nothing if the node is already in expected state.
		if node.State == state {
			switch state {
			case db.ClusterMemberStateEvacuated:
				return errors.New("Cluster member is already evacuated")
			case db.ClusterMemberStateCreated:
				return errors.New("Cluster member is already restored")
			}

			return errors.New("Cluster member is already in requested state")
		}

		// Set node status to requested value.
		err = tx.UpdateNodeStatus(node.ID, state)
		if err != nil {
			return fmt.Errorf("Failed updating cluster member status: %w", err)
		}

		return nil
	})
}

// evacuateHostShutdownDefaultTimeout default timeout (in seconds) for waiting for clean shutdown to complete.
const evacuateHostShutdownDefaultTimeout = 30

// validateEvacuateRequest checks that no conflicting operation is already running before
// allowing an evacuation to proceed. It rejects the request if a restore is in progress
// for the target member, or if any cluster-wide evacuation is already running.
// Note: the ConflictReference on the operation provides a race-safe fallback, but checking
// here gives a clear error message before the quorum check runs.
func validateEvacuateRequest(ctx context.Context, s *state.State, memberName string) error {
	ops, err := operationsGetByType(ctx, s, "", operationtype.ClusterMemberRestore, true)
	if err != nil {
		return err
	}

	for _, op := range ops {
		if op.Location == memberName && !op.StatusCode.IsFinal() {
			return fmt.Errorf("Cannot evacuate %q while a restore operation is in progress", memberName)
		}
	}

	evacOps, err := operationsGetByType(ctx, s, "", operationtype.ClusterMemberEvacuate, true)
	if err != nil {
		return err
	}

	for _, op := range evacOps {
		if !op.StatusCode.IsFinal() {
			return fmt.Errorf("Cannot evacuate %q while another cluster member evacuation is in progress", memberName)
		}
	}

	return nil
}

// validateClusterMemberEvacuation rejects evacuating an online raft voter when
// doing so would leave too few online voters to preserve raft quorum, even
// after accounting for the narrow case where rebalance can first promote an
// online standby/spare to replace the evacuated voter.
func validateClusterMemberEvacuation(ctx context.Context, s *state.State, memberName string) error {
	var member db.NodeInfo
	var members []db.NodeInfo
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		members, err = tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		for _, m := range members {
			if m.Name == memberName {
				member = m
				return nil
			}
		}

		return api.StatusErrorf(http.StatusNotFound, "Cluster member %q not found", memberName)
	})
	if err != nil {
		return err
	}

	memberRoles := make(map[string][]db.ClusterRole, len(members))
	connectivity := make(map[string]bool, len(members))
	var evacuatedMembers []string
	offlineThreshold := s.GlobalConfig.OfflineThreshold()
	for _, m := range members {
		memberRoles[m.Address] = m.Roles
		connectivity[m.Address] = !m.IsOffline(offlineThreshold)
		if m.State == db.ClusterMemberStateEvacuated {
			evacuatedMembers = append(evacuatedMembers, m.Address)
		}
	}

	var raftNodes []db.RaftNode
	err = s.DB.Node.Transaction(ctx, func(ctx context.Context, tx *db.NodeTx) error {
		var err error
		raftNodes, err = tx.GetRaftNodes(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed getting raft nodes: %w", err)
	}

	return checkEvacuationQuorum(member, raftNodes, connectivity, evacuatedMembers, memberRoles, offlineThreshold)
}

// checkEvacuationQuorum determines whether evacuating targetMember would break
// raft quorum. It returns an error if evacuation should be rejected.
//
// Evacuation is allowed when:
//   - the target is not currently a raft voter, or
//   - the target is offline (already not contributing to quorum), or
//   - enough online voters remain after removal to meet the required majority, or
//   - an online standby or spare exists that can be promoted first, and the
//     cluster currently has enough voters to make that promotion decision.
func checkEvacuationQuorum(targetMember db.NodeInfo, raftNodes []db.RaftNode, connectivity map[string]bool, evacuatedMembers []string, memberRoles map[string][]db.ClusterRole, offlineThreshold time.Duration) error {
	totalVoters := 0
	onlineVoters := 0
	onlineReplacementCandidates := 0
	targetRole := db.RaftSpare

	// Evaluate control-plane mode as if the target were already removed so that
	// the pre-flight replacement-candidate filter matches the post-evacuation
	// reality. If the target is one of exactly 3 CP members, including it would
	// incorrectly keep CP mode active and exclude non-CP standbys that would
	// legitimately be eligible after evacuation.
	memberRolesWithoutTarget := make(map[string][]db.ClusterRole, len(memberRoles))
	for addr, roles := range memberRoles {
		if addr != targetMember.Address {
			memberRolesWithoutTarget[addr] = roles
		}
	}

	controlPlaneActive := cluster.IsControlPlaneActive(memberRolesWithoutTarget)

	for _, raftNode := range raftNodes {
		switch raftNode.Role {
		case db.RaftVoter:
			totalVoters++
			if connectivity[raftNode.Address] && !slices.Contains(evacuatedMembers, raftNode.Address) {
				onlineVoters++
			}

			if raftNode.Address == targetMember.Address {
				targetRole = raftNode.Role
			}

		case db.RaftStandBy, db.RaftSpare:
			if !connectivity[raftNode.Address] || slices.Contains(evacuatedMembers, raftNode.Address) {
				continue
			}

			if controlPlaneActive && !slices.Contains(memberRoles[raftNode.Address], db.ClusterRoleControlPlane) {
				continue
			}

			onlineReplacementCandidates++
		}
	}

	// If the target is already evacuated in the DB its voter raft role is a stale
	// artifact (not yet demoted by rebalance). It is not contributing to quorum,
	// so the check is not applicable.
	if targetRole != db.RaftVoter || targetMember.IsOffline(offlineThreshold) || slices.Contains(evacuatedMembers, targetMember.Address) {
		return nil
	}

	requiredMajority := (totalVoters-1)/2 + 1
	remainingOnlineVoters := onlineVoters - 1
	if remainingOnlineVoters >= requiredMajority {
		return nil
	}

	currentMajority := totalVoters/2 + 1
	canPromoteReplacement := onlineVoters >= currentMajority &&
		remainingOnlineVoters+1 >= requiredMajority &&
		onlineReplacementCandidates > 0 &&
		onlineVoters > 1
	if !canPromoteReplacement {
		return errors.New("Insufficient online voters to maintain quorum")
	}

	return nil
}

// ensureEvacuationLeadershipHandover transfers raft leadership away from the
// member being evacuated before evacuation proceeds, if that member is the
// current raft leader.
func ensureEvacuationLeadershipHandover(ctx context.Context, s *state.State, gateway *cluster.Gateway, name string) error {
	leaderInfo, err := s.LeaderInfo()
	if err != nil {
		return err
	}

	if !leaderInfo.Clustered {
		return nil
	}

	// Look up the address of the member being evacuated to determine whether
	// it is the raft leader. This check is done by name rather than by
	// assuming the local member is the evacuated one, so the function is
	// correct regardless of which cluster member the API handler runs on.
	var memberAddress string
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		member, err := tx.GetNodeByName(ctx, name)
		if err != nil {
			return err
		}

		memberAddress = member.Address
		return nil
	})
	if err != nil {
		return err
	}

	if memberAddress != leaderInfo.Address {
		return nil
	}

	memberRoles, evacuatedMembers, err := getClusterMemberRolesAndEvacuatedMembers(ctx, s)
	if err != nil {
		return err
	}

	logger.Info("Transferring leadership before cluster member evacuation", logger.Ctx{"member": name})
	err = gateway.TransferLeadership(memberRoles, evacuatedMembers...)
	if err != nil {
		return fmt.Errorf("Failed transferring leadership before evacuation: %w", err)
	}

	return nil
}

// evacuateClusterMember marks the member evacuated, rebalances raft roles, and
// then migrates or stops workloads before evacuating networks.
// When force is true, the pre-evacuation quorum check is skipped.
func evacuateClusterMember(ctx context.Context, s *state.State, gateway *cluster.Gateway, op *operations.Operation, name string, mode string, force bool, stopInstance evacuateStopFunc, migrateInstance evacuateMigrateFunc) error {
	// The instances are retrieved in a separate transaction, after the node is in EVACUATED state.
	var dbInstances []dbCluster.Instance
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// If evacuating, consider only the instances on the node which needs to be evacuated.
		var err error
		dbInstances, err = dbCluster.GetInstances(ctx, tx.Tx(), dbCluster.InstanceFilter{Node: &name})
		if err != nil {
			return fmt.Errorf("Failed getting instances: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	instances := make([]instance.Instance, 0, len(dbInstances))

	for _, dbInst := range dbInstances {
		inst, err := instance.LoadByProjectAndName(s, dbInst.Project, dbInst.Name)
		if err != nil {
			return fmt.Errorf("Failed loading instance: %w", err)
		}

		instances = append(instances, inst)
	}

	err = ensureEvacuationLeadershipHandover(ctx, s, gateway, name)
	if err != nil {
		if !force {
			return err
		}

		logger.Warn("Leadership handover failed during forced evacuation; rebalance will promote a non-evacuated standby or spare to voter to take over from the evacuated leader", logger.Ctx{"err": err, "member": name})
	}

	// Set node status to EVACUATED.
	err = evacuateClusterSetState(s, name, db.ClusterMemberStateEvacuated)
	if err != nil {
		return err
	}

	// Once the member is marked EVACUATED we don't roll it back on later failure,
	// because raft role changes may already have committed on the leader.
	evacuationCommittedError := func(err error) error {
		return fmt.Errorf("%w (cluster member remains evacuated)", err)
	}

	// Trigger a raft rebalance now that the member is marked EVACUATED, before
	// migrating workloads. The rebalance demotes the evacuated member's voter or
	// standby role and promotes a replacement. It must run after the member is
	// marked EVACUATED: rolesAdjust reads the member state and only excludes
	// evacuated members from promotion candidacy (and prioritizes demoting them)
	// once the state is committed. If we rebalanced first, the member could be
	// re-selected as a voter/standby.
	err = triggerClusterRebalance(ctx, s)
	if err != nil {
		if !force {
			return evacuationCommittedError(err)
		}

		logger.Warn("Proceeding with forced evacuation after role rebalance failure", logger.Ctx{"err": err, "member": name})
	}

	// If leadership was transferred during the rebalance (e.g. this node was
	// the leader and got evacuated), trigger a second rebalance on the new
	// leader so it can demote this node before the API returns.
	leaderInfo, leaderInfoErr := s.LeaderInfo()
	if leaderInfoErr == nil && leaderInfo.Clustered && !leaderInfo.Leader {
		err = triggerClusterRebalance(ctx, s)
		if err != nil {
			if !force {
				return evacuationCommittedError(err)
			}

			logger.Warn("Proceeding with forced evacuation after follow-up rebalance failure", logger.Ctx{"err": err, "member": name})
		}
	}

	opts := evacuateOpts{
		s:               s,
		gateway:         gateway,
		instances:       instances,
		mode:            mode,
		srcMemberName:   name,
		stopInstance:    stopInstance,
		migrateInstance: migrateInstance,
		op:              op,
	}

	err = evacuateInstances(context.Background(), opts)
	if err != nil {
		return evacuationCommittedError(err)
	}

	// Evacuate networks too.
	networkStop(s, true)

	s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterMemberEvacuated.Event(name, op.EventLifecycleRequestor(), nil))

	return nil
}

func evacuateInstances(ctx context.Context, opts evacuateOpts) error {
	if opts.migrateInstance == nil {
		return errors.New("Missing migration callback function")
	}

	// Prepare a placement group cache to avoid reloading the same group repeatedly.
	pgCache := placement.NewCache()

	for _, inst := range opts.instances {
		instProject := inst.Project()
		l := logger.AddContext(logger.Ctx{"project": instProject.Name, "instance": inst.Name()})

		// Check if migratable.
		migrate, live := inst.CanMigrate()

		// Apply overrides.
		if opts.mode != "" {
			switch opts.mode {
			case api.ClusterEvacuateModeStop:
				migrate = false
				live = false
			case api.ClusterEvacuateModeMigrate:
				migrate = true
				live = false
			case api.ClusterEvacuateModeLiveMigrate:
				migrate = true
				live = true
			default:
				return fmt.Errorf("Invalid evacuation mode: %q", opts.mode)
			}
		}

		// Stop the instance if needed.
		isRunning := inst.IsRunning()
		if opts.stopInstance != nil && isRunning && (!migrate || !live) {
			reportEvacuationProgress(opts.op, fmt.Sprintf("Stopping %q in project %q", inst.Name(), instProject.Name))

			err := opts.stopInstance(ctx, inst)
			if err != nil {
				return err
			}
		}

		// If not migratable, the instance is just stopped.
		if !migrate {
			continue
		}

		// Find a new location for the instance.
		targetMemberInfo, err := evacuateClusterSelectTarget(ctx, opts.s, inst, pgCache)
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				// Skip migration if no target is available.
				l.Warn("No migration target available for instance")
				continue
			}

			return err
		}

		// Start migrating the instance.
		reportEvacuationProgress(opts.op, fmt.Sprintf("Migrating %q in project %q to %q", inst.Name(), instProject.Name, targetMemberInfo.Name))

		// Set origin server (but skip if already set as that suggests more than one server being evacuated).
		if inst.LocalConfig()["volatile.evacuate.origin"] == "" {
			_ = inst.VolatileSet(map[string]string{"volatile.evacuate.origin": opts.srcMemberName})
		}

		start := isRunning || instanceShouldAutoStart(inst)
		err = opts.migrateInstance(ctx, opts.s, inst, targetMemberInfo, live, start, opts.op)
		if err != nil {
			return err
		}
	}

	return nil
}

func evacuateClusterSelectTarget(ctx context.Context, s *state.State, inst instance.Instance, pgCache *placement.Cache) (*db.NodeInfo, error) {
	var targetMemberInfo *db.NodeInfo
	var candidateMembers []db.NodeInfo

	// Get candidate cluster members to move instances to.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		allMembers, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		// Placement groups and cluster group targets are mutually exclusive, with placement groups taking precedence.
		_, clusterGroupName := limits.TargetDetect(inst.LocalConfig()["volatile.cluster.group"])
		placementGroupName, ok := inst.ExpandedConfig()["placement.group"]

		instProject := inst.Project()
		clusterGroupsAllowed := limits.GetRestrictedClusterGroups(&instProject)

		// Filter offline servers.
		candidateMembers, err = tx.GetCandidateMembers(ctx, allMembers, []int{inst.Architecture()}, "", clusterGroupsAllowed, s.GlobalConfig.OfflineThreshold())
		if err != nil {
			return err
		}

		if ok {
			// Filter candidates by placement group.
			apiPlacementGroup, err := pgCache.Get(ctx, tx, placementGroupName, inst.Project().Name)
			if err != nil {
				return err
			}

			filteredCandidates, err := placement.Filter(ctx, tx, candidateMembers, *apiPlacementGroup, true)
			if err != nil {
				// If no candidates remain due to placement constraints, signal not found so caller can skip instance during evacuation.
				if api.StatusErrorCheck(err, http.StatusConflict) {
					return api.StatusErrorf(http.StatusNotFound, "No eligible target cluster members after applying placement group %q", apiPlacementGroup.Name)
				}

				return err
			}

			// If placement group filtering returns candidates, use them.
			if len(filteredCandidates) > 0 {
				candidateMembers = filteredCandidates
			}
		} else if clusterGroupName != "" {
			// Filter candidates by cluster group.
			newMembers := make([]db.NodeInfo, 0, len(candidateMembers))
			for _, member := range candidateMembers {
				if !slices.Contains(member.Groups, clusterGroupName) {
					continue
				}

				newMembers = append(newMembers, member)
			}

			candidateMembers = newMembers
		}

		// Find the least loaded cluster member which supports the instance's architecture.
		targetMemberInfo, err = tx.GetNodeWithLeastInstances(ctx, candidateMembers)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return targetMemberInfo, nil
}

func restoreClusterMember(d *Daemon, r *http.Request, mode string) response.Response {
	s := d.State()

	originName := r.PathValue("name")

	skipInstances := false
	if mode != "" {
		switch mode {
		case api.ClusterRestoreModeSkip:
			skipInstances = true
		default:
			return response.BadRequest(fmt.Errorf("Invalid mode: %q", mode))
		}
	}

	run := func(ctx context.Context, op *operations.Operation) error {
		var instances []instance.Instance
		var localInstances []instance.Instance

		// A restored member can be restored again to restore the instances that failed to restore.
		memberRestored := false
		restoreAgain := false

		// List inside the operation, once it holds the conflict reference, so the locations cannot go stale.
		if !skipInstances {
			err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				err := tx.InstanceList(ctx, func(dbInst db.InstanceArgs, p api.Project) error {
					inst, err := instance.Load(s, dbInst, p)
					if err != nil {
						return fmt.Errorf("Failed loading instance %q in project %q: %w", dbInst.Name, dbInst.Project, err)
					}

					if dbInst.Node == originName {
						localInstances = append(localInstances, inst)

						return nil
					}

					// Only consider instances where "volatile.evacuate.origin" is set to the node which needs to be restored.
					val, ok := inst.LocalConfig()["volatile.evacuate.origin"]
					if !ok || val != originName {
						return nil
					}

					instances = append(instances, inst)

					return nil
				})
				if err != nil {
					return fmt.Errorf("Failed getting instances: %w", err)
				}

				member, err := tx.GetNodeByName(ctx, originName)
				if err != nil {
					return fmt.Errorf("Failed getting cluster member by name: %w", err)
				}

				memberRestored = member.State == db.ClusterMemberStateCreated

				return nil
			})
			if err != nil {
				return err
			}

			// Only start the local instances that were running before the evacuation and are not running now.
			localInstances = slices.DeleteFunc(localInstances, func(inst instance.Instance) bool {
				return inst.LocalConfig()["volatile.last_state.power"] != instance.PowerStateRunning || inst.IsRunning()
			})

			restoreAgain = memberRestored && (len(instances) > 0 || len(localInstances) > 0)
		}

		// Setup a reverter.
		revert := revert.New()
		defer revert.Fail()

		// A member restored before already has its networks started.
		if !restoreAgain {
			// Set node status to CREATED.
			err := evacuateClusterSetState(s, originName, db.ClusterMemberStateCreated)
			if err != nil {
				return err
			}

			// Ensure node is put into its previous state if anything fails.
			revert.Add(func() {
				_ = evacuateClusterSetState(s, originName, db.ClusterMemberStateEvacuated)
			})

			// Restore the networks.
			err = networkStartup(d.State, true)
			if err != nil {
				return err
			}
		}

		// Instances failing to restore are reported at the end. They do not keep the member evacuated.
		var restoreErrs []error

		if !skipInstances {
			// Restart the local instances.
			for _, inst := range localInstances {
				reportEvacuationProgress(op, fmt.Sprintf("Starting %q in project %q", inst.Name(), inst.Project().Name))

				err := inst.Start(ctx, false, op)
				if err != nil {
					restoreErrs = append(restoreErrs, fmt.Errorf("Failed starting instance %q: %w", inst.Name(), err))
				}
			}

			restoreRemoteInstance := func(inst instance.Instance) error {
				l := logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})

				// Check if live-migratable.
				_, live := inst.CanMigrate()

				reportEvacuationProgress(op, fmt.Sprintf("Migrating %q in project %q from %q", inst.Name(), inst.Project().Name, inst.Location()))

				var sourceNode db.NodeInfo
				err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
					var err error

					sourceNode, err = tx.GetNodeByName(ctx, inst.Location())
					if err != nil {
						return fmt.Errorf("Failed getting node %q: %w", inst.Location(), err)
					}

					return nil
				})
				if err != nil {
					return fmt.Errorf("Failed getting node: %w", err)
				}

				source, err := cluster.Connect(ctx, sourceNode.Address, s.Endpoints.NetworkCert(), s.ServerCert(), true)
				if err != nil {
					return fmt.Errorf("Failed connecting to source: %w", err)
				}

				source = source.UseProject(inst.Project().Name)

				apiInst, _, err := source.GetInstance(inst.Name())
				if err != nil {
					return fmt.Errorf("Failed getting instance %q: %w", inst.Name(), err)
				}

				isRunning := apiInst.StatusCode == api.Running
				if isRunning && !live {
					reportEvacuationProgress(op, fmt.Sprintf("Stopping %q in project %q", inst.Name(), inst.Project().Name))

					timeout := inst.ExpandedConfig()["boot.host_shutdown_timeout"]
					val, err := strconv.Atoi(timeout)
					if err != nil {
						val = evacuateHostShutdownDefaultTimeout
					}

					// Attempt a clean stop.
					stopOp, err := source.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "stop", Force: false, Timeout: val}, "")
					if err != nil {
						return fmt.Errorf("Failed stopping instance %q: %w", inst.Name(), err)
					}

					// Wait for the stop operation to complete or timeout.
					err = stopOp.Wait()
					if err != nil {
						l.Warn("Failed shutting down instance, forcing stop", logger.Ctx{"err": err})

						// On failure, attempt a forceful stop.
						stopOp, err = source.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "stop", Force: true}, "")
						if err != nil {
							// If this fails too, fail restoring this instance.
							return fmt.Errorf("Failed stopping instance %q: %w", inst.Name(), err)
						}

						// Wait for the forceful stop to complete.
						err = stopOp.Wait()
						if err != nil && !strings.Contains(err.Error(), "The instance is already stopped") {
							return fmt.Errorf("Failed stopping instance %q: %w", inst.Name(), err)
						}
					}
				}

				req := api.InstancePost{
					Name:      inst.Name(),
					Migration: true,
					Live:      live,
				}

				source = source.UseTarget(originName)

				migrationOp, err := source.MigrateInstance(inst.Name(), req)
				if err != nil {
					return fmt.Errorf("Migration API failure: %w", err)
				}

				err = migrationOp.Wait()
				if err != nil {
					return fmt.Errorf("Failed waiting for migration to finish: %w", err)
				}

				// Reload the instance after migration.
				inst, err = instance.LoadByProjectAndName(s, inst.Project().Name, inst.Name())
				if err != nil {
					return fmt.Errorf("Failed loading instance: %w", err)
				}

				config := inst.LocalConfig()
				delete(config, "volatile.evacuate.origin")

				args := db.InstanceArgs{
					Architecture: inst.Architecture(),
					Config:       config,
					Description:  inst.Description(),
					Devices:      inst.LocalDevices(),
					Ephemeral:    inst.IsEphemeral(),
					Profiles:     inst.Profiles(),
					Project:      inst.Project().Name,
					ExpiryDate:   inst.ExpiryDate(),
				}

				err = inst.Update(ctx, args, instance.UpdateActionInternal)
				if err != nil {
					return fmt.Errorf("Failed updating instance %q: %w", inst.Name(), err)
				}

				if !isRunning || live {
					return nil
				}

				reportEvacuationProgress(op, fmt.Sprintf("Starting %q in project %q", inst.Name(), inst.Project().Name))

				err = inst.Start(ctx, false, op)
				if err != nil {
					return fmt.Errorf("Failed starting instance %q: %w", inst.Name(), err)
				}

				return nil
			}

			// Migrate back the remote instances.
			for _, inst := range instances {
				err := restoreRemoteInstance(inst)
				if err != nil {
					restoreErrs = append(restoreErrs, err)
				}
			}

			logger.Info("Cluster member restored", logger.Ctx{"member": originName})
		} else {
			logger.Info("Cluster member restored (instances skipped)", logger.Ctx{"member": originName})
		}

		revert.Success()

		err := triggerClusterRebalance(ctx, s)
		if err != nil {
			logger.Warn("Could not rebalance cluster member roles after restore", logger.Ctx{"err": err, "member": originName})
		}

		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterMemberRestored.Event(originName, op.EventLifecycleRequestor(), nil))

		return errors.Join(restoreErrs...)
	}

	args := operations.OperationArgs{
		ProjectName: "",
		Type:        operationtype.ClusterMemberRestore,
		Class:       operationtype.OperationClassTask,
		RunHook:     run,
		// Shared with evacuations so a restore cannot run concurrently with an evacuation or another restore.
		ConflictReference: clusterMemberEvacuateRestoreConflictReference,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.SmartError(err)
	}

	return response.OperationResponse(op)
}
