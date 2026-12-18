package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/db/query"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/task"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/validate"
	"github.com/canonical/lxd/shared/version"
)

var clusterLinksCmd = APIEndpoint{
	Path:        "cluster/links",
	MetricsType: entity.TypeClusterLink,

	Get:  APIEndpointAction{Handler: clusterLinksGet, AccessHandler: allowAuthenticated},
	Post: APIEndpointAction{Handler: clusterLinksPost, AllowUntrusted: true},
}

var clusterLinkCmd = APIEndpoint{
	Path:        "cluster/links/{name}",
	MetricsType: entity.TypeClusterLink,

	Get:    APIEndpointAction{Handler: clusterLinkGet, AccessHandler: allowPermission(entity.TypeClusterLink, auth.EntitlementCanView, "name")},
	Post:   APIEndpointAction{Handler: clusterLinkPost, AccessHandler: allowPermission(entity.TypeClusterLink, auth.EntitlementCanEdit, "name")},
	Patch:  APIEndpointAction{Handler: clusterLinkPatch, AccessHandler: allowPermission(entity.TypeClusterLink, auth.EntitlementCanEdit, "name")},
	Put:    APIEndpointAction{Handler: clusterLinkPut, AccessHandler: allowPermission(entity.TypeClusterLink, auth.EntitlementCanEdit, "name")},
	Delete: APIEndpointAction{Handler: clusterLinkDelete, AccessHandler: allowPermission(entity.TypeClusterLink, auth.EntitlementCanDelete, "name")},
}

var clusterLinkStateCmd = APIEndpoint{
	Path:        "cluster/links/{name}/state",
	MetricsType: entity.TypeClusterLink,

	Get: APIEndpointAction{Handler: clusterLinkStateGet, AccessHandler: allowPermission(entity.TypeClusterLink, auth.EntitlementCanView, "name")},
}

// swagger:operation GET /1.0/cluster/links cluster-links cluster_links_get
//
//		Get the cluster links
//
//		Returns a list of cluster links (URLs).
//
//		---
//		produces:
//		  - application/json
//		responses:
//		  "200":
//		    description: API endpoints
//		    schema:
//		      type: object
//		      description: Sync response
//		      properties:
//		        type:
//		          type: string
//		          description: Response type
//		          example: sync
//		        status:
//		          type: string
//		          description: Status description
//		          example: Success
//		        status_code:
//		          type: integer
//		          description: Status code
//		          example: 200
//		        metadata:
//		          type: array
//		          description: List of endpoints
//		          items:
//		            type: string
//		          example: |-
//		            [
//		              "/1.0/cluster/links/primary",
//		              "/1.0/cluster/links/backup"
//		            ]
//		  "400":
//		    $ref: "#/responses/BadRequest"
//		  "403":
//		    $ref: "#/responses/Forbidden"
//		  "500":
//		    $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/cluster/links?recursion=1 cluster-links cluster_links_get_recursion1
//
//	Get the cluster links
//
//	Returns a list of cluster links (structs).
//
//	---
//	produces:
//	  - application/json
//	responses:
//	  "200":
//	    description: Cluster links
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
//	          description: List of cluster links
//	          items:
//	            $ref: "#/definitions/ClusterLink"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterLinksGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	recursion, _ := util.IsRecursionRequest(r)
	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeClusterLink, true)
	if err != nil {
		return response.SmartError(err)
	}

	userHasPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), auth.EntitlementCanView, entity.TypeClusterLink)
	if err != nil {
		return response.InternalError(err)
	}

	var clusterLinks []dbCluster.ClusterLinkRow
	var clusterLinkURLs []string
	var allConfigs map[int64]map[string]string
	var allUsedBy map[string][]string
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		clusterLinks, clusterLinkURLs, err = dbCluster.GetClusterLinksAndURLs(ctx, tx.Tx(), func(link dbCluster.ClusterLinkRow) bool {
			return userHasPermission(entity.ClusterLinkURL(link.Name))
		})
		if err != nil {
			return err
		}

		if recursion != 0 && len(clusterLinks) > 0 {
			allConfigs, err = dbCluster.ClusterLinksConfigStore().GetAll(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed loading cluster link configs: %w", err)
			}

			allUsedBy, err = dbCluster.GetClusterLinksUsedBy(ctx, tx.Tx(), nil, false)
			if err != nil {
				return fmt.Errorf("Failed loading cluster link usage: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if recursion == 0 {
		return response.SyncResponse(true, clusterLinkURLs)
	}

	apiClusterLinks := make([]*api.ClusterLink, 0, len(clusterLinks))
	for _, link := range clusterLinks {
		apiClusterLink := link.ToAPI(allConfigs)
		apiClusterLink.UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, allUsedBy[link.Name])
		apiClusterLinks = append(apiClusterLinks, apiClusterLink)
	}

	if len(withEntitlements) > 0 {
		urlToClusterLink := make(map[*api.URL]auth.EntitlementReporter, len(apiClusterLinks))
		for _, c := range apiClusterLinks {
			u := entity.ClusterLinkURL(c.Name)
			urlToClusterLink[u] = c
		}

		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeClusterLink, withEntitlements, urlToClusterLink)
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponse(true, apiClusterLinks)
}

// swagger:operation GET /1.0/cluster/links/{name} cluster-links cluster_link_get
//
//	Get the cluster link
//
//	Gets a specific cluster link.
//
//	---
//	produces:
//	  - application/json
//	responses:
//	  "200":
//	    description: Cluster link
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
//	          $ref: "#/definitions/ClusterLink"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterLinkGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeClusterLink, false)
	if err != nil {
		return response.SmartError(err)
	}

	name := r.PathValue("name")
	var apiClusterLink *api.ClusterLink
	var usedByMap map[string][]string
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbClusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), name)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link: %w", err)
		}

		config, err := dbCluster.ClusterLinksConfigStore().GetByEntityIDs(ctx, tx.Tx(), dbClusterLink.ID)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link config: %w", err)
		}

		apiClusterLink = dbClusterLink.ToAPI(config)

		usedByMap, err = dbCluster.GetClusterLinksUsedBy(ctx, tx.Tx(), &name, false)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link usage: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	apiClusterLink.UsedBy = project.FilterUsedBy(r.Context(), s.Authorizer, usedByMap[name])

	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeClusterLink, withEntitlements, map[*api.URL]auth.EntitlementReporter{entity.ClusterLinkURL(name): apiClusterLink})
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponseETag(true, apiClusterLink, apiClusterLink.Writable())
}

// updateClusterLink is shared between [clusterLinkPut] and [clusterLinkPatch].
func updateClusterLink(s *state.State, r *http.Request, isPatch bool) response.Response {
	name := r.PathValue("name")
	var err error
	var dbClusterLink *dbCluster.ClusterLinkRow
	var apiClusterLink *api.ClusterLink
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get cluster link by name.
		dbClusterLink, err = dbCluster.GetClusterLink(ctx, tx.Tx(), name)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link: %w", err)
		}

		config, err := dbCluster.ClusterLinksConfigStore().GetByEntityIDs(ctx, tx.Tx(), dbClusterLink.ID)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link config: %w", err)
		}

		apiClusterLink = dbClusterLink.ToAPI(config)
		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Validate ETag.
	err = util.EtagCheck(r, apiClusterLink.Writable())
	if err != nil {
		return response.PreconditionFailed(err)
	}

	// Parse the request.
	req := api.ClusterLinkPut{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Reject attempts to add, remove, or change volatile.* keys — these are managed internally only.
	// For PUT (strict), the volatile key set must be identical to the current config.
	// For PATCH (non-strict), omitted volatile keys are allowed; they are restored below.
	err = checkVolatileConfig(apiClusterLink.Config, req.Config, !isPatch)
	if err != nil {
		return response.BadRequest(err)
	}

	// Re-insert existing volatile values so they are preserved across PUT/PATCH.
	for k, currentVal := range apiClusterLink.Config {
		if !strings.HasPrefix(k, "volatile.") {
			continue
		}

		if req.Config == nil {
			req.Config = map[string]string{}
		}

		req.Config[k] = currentVal
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Update the fields from the request.
		err = clusterLinkValidateConfig(req.Config)
		if err != nil {
			return err
		}

		if isPatch {
			// Populate request config with current values.
			if req.Config == nil {
				req.Config = apiClusterLink.Config
			} else {
				for k, v := range apiClusterLink.Config {
					_, ok := req.Config[k]
					if !ok {
						req.Config[k] = v
					}
				}
			}
		}

		if !isPatch || req.Description != "" {
			dbClusterLink.Description = req.Description
		}

		err = dbCluster.UpdateClusterLink(ctx, tx.Tx(), *dbClusterLink)
		if err != nil {
			return err
		}

		err = dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), dbClusterLink.ID, req.Config)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Send cluster link lifecycle event.
	requestor := request.CreateRequestor(r.Context())
	s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkUpdated.Event(name, requestor, nil))

	return response.EmptySyncResponse
}

// swagger:operation PATCH /1.0/cluster/links/{name} cluster-links cluster_link_patch
//
//	Update the cluster link
//
//	Updates a subset of the cluster link configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster_link
//	    description: Update cluster link request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterLinkPut"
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
func clusterLinkPatch(d *Daemon, r *http.Request) response.Response {
	return updateClusterLink(d.State(), r, true)
}

// swagger:operation PUT /1.0/cluster/links/{name} cluster-links cluster_link_put
//
//	Update the cluster link
//
//	Updates the cluster link configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster_link
//	    description: Update cluster link request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterLinkPut"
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
func clusterLinkPut(d *Daemon, r *http.Request) response.Response {
	return updateClusterLink(d.State(), r, false)
}

// swagger:operation POST /1.0/cluster/links/{name} cluster-links cluster_link_post
//
//	Rename the cluster link
//
//	Renames the cluster link.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: cluster_link
//	    description: Rename cluster link request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterLinkPost"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterLinkPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	req := api.ClusterLinkPost{}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	name := r.PathValue("name")
	err = validateClusterLinkName(req.Name)
	if err != nil {
		return response.BadRequest(err)
	}

	networkCert := s.Endpoints.NetworkCert()
	serverCert := s.ServerCert()
	notify := newIdentityNotificationFunc(s, r, networkCert, serverCert)

	var identityIdentifier string

	// Get the existing cluster link.
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Prevent rename if the cluster link is referenced by any entity.
		usedBy, err := dbCluster.GetClusterLinksUsedBy(ctx, tx.Tx(), &name, true)
		if err != nil {
			return err
		}

		if len(usedBy[name]) > 0 {
			return api.StatusErrorf(http.StatusBadRequest, "Cluster link is currently in use")
		}

		clusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), name)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link: %w", err)
		}

		// Get identity for notification and lifecycle event (bidirectional links only).
		if clusterLink.IdentityID != nil {
			identity, err := dbCluster.GetIdentityByID(ctx, tx.Tx(), *clusterLink.IdentityID)
			if err != nil {
				return fmt.Errorf("Failed getting identity with ID %d: %w", *clusterLink.IdentityID, err)
			}

			identityIdentifier = identity.Identifier

			// Rename identity.
			identity.Name = req.Name
			err = query.UpdateByPrimaryKey(ctx, tx.Tx(), *identity)
			if err != nil {
				return err
			}
		}

		// Rename cluster link.
		err = dbCluster.RenameClusterLink(ctx, tx.Tx(), name, req.Name)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Send cluster link lifecycle event.
	requestor := request.CreateRequestor(r.Context())
	s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkRenamed.Event(req.Name, requestor, logger.Ctx{"old_name": name}))

	// Notify other members and update the identity cache (bidirectional links only).
	if identityIdentifier != "" {
		_, err = notify(lifecycle.IdentityUpdated, api.AuthenticationMethodTLS, identityIdentifier, true, true)
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.EmptySyncResponse
}

// swagger:operation DELETE /1.0/cluster/links/{name} cluster-links cluster_link_delete
//
//	Delete the cluster link
//
//	Deletes the cluster link.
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
func clusterLinkDelete(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	name := r.PathValue("name")
	var err error
	networkCert := s.Endpoints.NetworkCert()
	serverCert := s.ServerCert()
	notify := newIdentityNotificationFunc(s, r, networkCert, serverCert)

	var hasIdentity bool
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		clusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), name)
		if err != nil {
			return err
		}

		hasIdentity = clusterLink.IdentityID != nil
		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Deleting the cluster link deletes its identity, which removes the certificate of the remote cluster from the
	// trust store.
	if hasIdentity {
		err = certificateValidateRemoval(r.Context(), s)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Update DB entry.
	var identityIdentifier string
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Prevent deletion if the cluster link is referenced by any entity.
		usedBy, err := dbCluster.GetClusterLinksUsedBy(ctx, tx.Tx(), &name, true)
		if err != nil {
			return err
		}

		if len(usedBy[name]) > 0 {
			return api.StatusErrorf(http.StatusBadRequest, "Cluster link is currently in use")
		}

		// Get cluster link.
		clusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), name)
		if err != nil {
			return err
		}

		if clusterLink.IdentityID != nil {
			// The cluster link was replaced by one with an identity after the check above.
			if !hasIdentity {
				return api.StatusErrorf(http.StatusConflict, "Cluster link was modified concurrently, please retry")
			}

			// For bidirectional links, deleting the identity cascades to delete the cluster link.
			identity, err := dbCluster.GetIdentityByID(ctx, tx.Tx(), *clusterLink.IdentityID)
			if err != nil {
				return fmt.Errorf("Failed getting identity with ID %d: %w", *clusterLink.IdentityID, err)
			}

			identityIdentifier = identity.Identifier
			err = dbCluster.DeleteIdentityByAuthenticationMethodAndIdentifier(ctx, tx.Tx(), api.AuthenticationMethodTLS, identity.Identifier)
			if err != nil {
				return err
			}
		} else {
			// For links with no associated identity (unidirectional and public), delete the cluster link directly.
			err = dbCluster.DeleteClusterLink(ctx, tx.Tx(), name)
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return response.SmartError(fmt.Errorf("Error deleting %q from database: %w", name, err))
	}

	// Send cluster link lifecycle event.
	requestor := request.CreateRequestor(r.Context())
	s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkDeleted.Event(name, requestor, nil))

	// Notify other members, update the cache, send an identity lifecycle event, and send an identity deleted security event (bidirectional links only).
	if identityIdentifier != "" {
		_, err = notify(lifecycle.IdentityDeleted, api.AuthenticationMethodTLS, identityIdentifier, true, true)
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.EmptySyncResponse
}

// clusterLinkRequestMode identifies which creation/activation flow a POST /1.0/cluster/links request is for.
type clusterLinkRequestMode int

const (
	// clusterLinkRequestPendingPublic creates a pending public cluster link and fetches the remote cluster's certificate for user verification.
	clusterLinkRequestPendingPublic clusterLinkRequestMode = iota
	// clusterLinkRequestConfirmPublic pins the previously fetched certificate onto a pending public cluster link, activating it.
	clusterLinkRequestConfirmPublic
	// clusterLinkRequestPending creates a pending cluster link and returns a trust token for the remote cluster.
	clusterLinkRequestPending
	// clusterLinkRequestUnidirectional creates a unidirectional cluster link using a trust token from the remote cluster.
	clusterLinkRequestUnidirectional
	// clusterLinkRequestBidirectional creates a bidirectional cluster link using a trust token from the remote cluster.
	clusterLinkRequestBidirectional
	// clusterLinkRequestActivate activates a pending cluster link using the trust token it was created with.
	clusterLinkRequestActivate
)

// validateReplicationClusterLink checks that the named cluster link exists, is of a type that can
// carry replication traffic, and is visible to the caller. Replication requires the remote cluster to
// authenticate the connection, so link types that present no client certificate are rejected here
// rather than part-way through a replication run.
func validateReplicationClusterLink(ctx context.Context, s *state.State, name string) error {
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		clusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), name)
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				return api.StatusErrorf(http.StatusNotFound, "Cluster link %q not found", name)
			}

			return err
		}

		if !api.ClusterLinkTypePresentsClientCertificate(string(clusterLink.Type)) {
			return api.StatusErrorf(http.StatusBadRequest, "Cluster link %q is of type %q, which cannot be used for replication", name, clusterLink.Type)
		}

		return nil
	})
	if err != nil {
		return err
	}

	return s.Authorizer.CheckPermission(ctx, entity.ClusterLinkURL(name), auth.EntitlementCanView)
}

// validateClusterLinksPostRequest validates the field combinations of a cluster link creation request and
// classifies which flow it is for. Returned errors carry the HTTP status code to respond with.
func validateClusterLinksPostRequest(req api.ClusterLinksPost, clusterLinkType dbCluster.ClusterLinkType, addresses []string) (clusterLinkRequestMode, error) {
	if clusterLinkType == dbCluster.ClusterLinkType(api.ClusterLinkTypePublic) {
		if req.Name == "" {
			return 0, api.StatusErrorf(http.StatusBadRequest, "Public cluster links require a name")
		}

		if req.TrustToken != "" {
			return 0, api.StatusErrorf(http.StatusBadRequest, "Trust token cannot be set for public cluster links")
		}

		if len(req.AuthGroups) > 0 {
			return 0, api.StatusErrorf(http.StatusBadRequest, "Auth groups cannot be set for public cluster links")
		}

		// Public links are confirmed by echoing the fingerprint returned when the pending link was
		// created; the certificate itself is never resubmitted, so it has no meaning here.
		if req.ClusterCertificate != "" {
			return 0, api.StatusErrorf(http.StatusBadRequest, "Cluster certificate cannot be set for public cluster links")
		}

		if req.Fingerprint == "" {
			// The pending phase is the only one that contacts the remote, so it is the only one
			// that needs an address to contact.
			if req.RemoteAddress == "" {
				return 0, api.StatusErrorf(http.StatusBadRequest, "Public cluster links require remote_address")
			}

			return clusterLinkRequestPendingPublic, nil
		}

		// Confirming pins the address recorded when the pending link was created, so an address sent
		// here would be silently ignored. Reject it rather than letting a caller believe they chose
		// the address that gets pinned.
		if req.RemoteAddress != "" {
			return 0, api.StatusErrorf(http.StatusBadRequest, "Remote address cannot be set when confirming a pending public cluster link")
		}

		return clusterLinkRequestConfirmPublic, nil
	}

	if req.RemoteAddress != "" {
		return 0, api.StatusErrorf(http.StatusBadRequest, "Remote address can only be set for public cluster links")
	}

	if req.Fingerprint != "" {
		return 0, api.StatusErrorf(http.StatusBadRequest, "Cluster certificate fingerprint can only be set for public cluster links")
	}

	if req.Name != "" && req.TrustToken == "" {
		return clusterLinkRequestPending, nil
	}

	// All remaining modes require a trust token.
	if req.TrustToken == "" {
		return 0, api.StatusErrorf(http.StatusForbidden, "Trust token required")
	}

	if req.Name != "" {
		if clusterLinkType == dbCluster.ClusterLinkType(api.ClusterLinkTypeUnidirectional) {
			return clusterLinkRequestUnidirectional, nil
		}

		return clusterLinkRequestBidirectional, nil
	}

	if len(addresses) > 0 {
		return clusterLinkRequestActivate, nil
	}

	return 0, api.StatusErrorf(http.StatusBadRequest, `Invalid cluster link request: expected one of pending creation (name without trust_token), active creation (name with trust_token), or activation (trust_token with non-empty "volatile.addresses")`)
}

// swagger:operation POST /1.0/cluster/links cluster-links cluster_links_post
//
//	Add a cluster link
//
//	Creates a new cluster link.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: clusterLink
//	    description: Cluster link
//	    required: true
//	    schema:
//	      $ref: "#/definitions/ClusterLinksPost"
//	responses:
//	  "200":
//	    oneOf:
//	      - $ref: "#/responses/CertificateAddToken"
//	      - $ref: "#/responses/ClusterLinkCertificate"
//	      - $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterLinksPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// Parse the request.
	req := api.ClusterLinksPost{}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	clusterLinkType, err := validateClusterLinkType(req.Type)
	if err != nil {
		return response.BadRequest(err)
	}

	if req.Name != "" {
		err = validateClusterLinkName(req.Name)
		if err != nil {
			return response.BadRequest(err)
		}
	}

	addresses := shared.SplitNTrimSpace(req.Config["volatile.addresses"], ",", -1, true)

	mode, err := validateClusterLinksPostRequest(req, clusterLinkType, addresses)
	if err != nil {
		return response.SmartError(err)
	}

	requestor := request.CreateRequestor(r.Context())

	// Public links create no identity, so they're dispatched before notify is set up.
	if mode == clusterLinkRequestPendingPublic {
		return clusterLinkCreatePendingPublic(s, r, req, requestor)
	}

	if mode == clusterLinkRequestConfirmPublic {
		return clusterLinkConfirmPublic(s, r, req, requestor)
	}

	networkCert := s.Endpoints.NetworkCert()
	serverCert := s.ServerCert()
	notify := newIdentityNotificationFunc(s, r, networkCert, serverCert)

	var trustToken *api.CertificateAddToken
	if req.TrustToken != "" {
		trustToken, err = shared.CertificateTokenDecode(req.TrustToken)
		if err != nil {
			return response.Forbidden(fmt.Errorf("Invalid trust token: %w", err))
		}
	}

	switch mode {
	case clusterLinkRequestPending:
		return clusterLinkCreatePending(s, r, req, clusterLinkType, notify, requestor)
	case clusterLinkRequestUnidirectional:
		return clusterLinkCreateUnidirectional(s, r, req, requestor, trustToken)
	case clusterLinkRequestBidirectional:
		return clusterLinkCreateActive(s, r, req, clusterLinkType, networkCert, notify, requestor, trustToken)
	case clusterLinkRequestActivate:
		return clusterLinkActivate(s, r, req, notify, requestor, trustToken, addresses)
	default:
		return response.InternalError(fmt.Errorf("Unhandled cluster link request mode %d", mode))
	}
}

// clusterLinkCreatePending handles a request to create a pending cluster link (name provided, no trust token).
// It creates a pending identity and cluster link in the database and returns a trust token for the remote cluster to use.
func clusterLinkCreatePending(s *state.State, r *http.Request, req api.ClusterLinksPost, clusterLinkType dbCluster.ClusterLinkType, notify identityNotificationFunc, requestor *api.EventLifecycleRequestor) response.Response {
	// Check if the caller has permission to create identities.
	err := s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateIdentities)
	if err != nil {
		return response.SmartError(err)
	}

	// Check if the caller has permission to create cluster links.
	// Unidirectional links only create an identity on this side, so no cluster link is created.
	if clusterLinkType != dbCluster.ClusterLinkType(api.ClusterLinkTypeUnidirectional) {
		err = s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateClusterLinks)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Create certificate add token.
	token, err := createCertificateAddToken(s, req.Name, api.IdentityTypeCertificateClusterLink)
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed generating trust token: %w", err))
	}

	// Generate an identifier for the identity and calculate its metadata.
	identifier := uuid.New()
	metadata := dbCluster.PendingTLSMetadata{
		Secret: token.Secret,
		Expiry: token.ExpiresAt,
	}

	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed encoding pending TLS identity metadata: %w", err))
	}

	// Create the pending identity and cluster link.
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := query.Create(ctx, tx.Tx(), dbCluster.IdentitiesRow{
			AuthMethod: dbCluster.AuthMethod(api.AuthenticationMethodTLS),
			Type:       dbCluster.IdentityType(api.IdentityTypeCertificateClusterLinkPending),
			Identifier: identifier.String(),
			Name:       req.Name,
			Metadata:   string(metadataJSON),
		})
		if err != nil {
			return err
		}

		// Set auth groups.
		if len(req.AuthGroups) > 0 {
			err = dbCluster.SetIdentityAuthGroups(ctx, tx.Tx(), id, req.AuthGroups)
			if err != nil {
				return err
			}
		}

		err = clusterLinkValidateConfig(req.Config)
		if err != nil {
			return err
		}

		// For unidirectional links, B only creates an identity for A. There is no cluster link
		// row on B's side; A stores the link and B's certificate. B manages A's access solely
		// through the identity.
		if clusterLinkType == dbCluster.ClusterLinkType(api.ClusterLinkTypeUnidirectional) {
			return nil
		}

		clusterLinkID, err := dbCluster.CreateClusterLink(ctx, tx.Tx(), dbCluster.ClusterLinkRow{
			IdentityID:  &id,
			Name:        req.Name,
			Description: req.Description,
			Type:        clusterLinkType,
		})
		if err != nil {
			return fmt.Errorf("Error inserting %q into database: %w", req.Name, err)
		}

		err = dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), clusterLinkID, req.Config)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed creating pending TLS identity: %w", err))
	}

	// Send cluster link lifecycle event (bidirectional only; B has no cluster link row for unidirectional links).
	if clusterLinkType == dbCluster.ClusterLinkType(api.ClusterLinkTypeBidirectional) {
		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkCreated.Event(req.Name, requestor, nil))
	}

	// Notify other members, update the cache, send an identity lifecycle event, and send an identity created security event.
	lc, err := notify(lifecycle.IdentityCreated, api.AuthenticationMethodTLS, identifier.String(), false, true)
	if err != nil {
		return response.SmartError(err)
	}

	return response.SyncResponseLocation(true, token, lc.Source)
}

// clusterLinkListenAddresses returns bootstrap addresses for cluster-link tokens and activation.
// Clustered servers advertise their member address, while standalone servers use the HTTPS listener.
func clusterLinkListenAddresses(clustered bool, httpsAddress string, clusterAddress string) ([]string, error) {
	address := httpsAddress
	configKey := "core.https_address"
	if clustered {
		address = clusterAddress
		configKey = "cluster.https_address"
	}

	if address == "" {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Cannot determine advertised address: %q is not configured", configKey)
	}

	return util.ListenAddresses(address)
}

// clusterLinkCreateActive handles a request to create an active cluster link (name and trust token provided).
// It validates the remote cluster certificate, creates the identity and cluster link locally, then activates the pending cluster link on the remote cluster.
func clusterLinkCreateActive(s *state.State, r *http.Request, req api.ClusterLinksPost, clusterLinkType dbCluster.ClusterLinkType, networkCert *shared.CertInfo, notify identityNotificationFunc, requestor *api.EventLifecycleRequestor, trustToken *api.CertificateAddToken) response.Response {
	// Check if the caller has permission to create identities.
	err := s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateIdentities)
	if err != nil {
		return response.SmartError(err)
	}

	// Check if the caller has permission to create cluster links.
	err = s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateClusterLinks)
	if err != nil {
		return response.SmartError(err)
	}

	if len(trustToken.Addresses) == 0 {
		return response.BadRequest(errors.New("No cluster addresses provided in trust token"))
	}

	cert, _, err := cluster.CheckClusterLinkCertificate(r.Context(), trustToken.Addresses, trustToken.Fingerprint, version.UserAgent)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Failed validating cluster certificate: %w", err))
	}

	clusterCert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))

	fingerprint, err := validateIdentityCert(networkCert, clusterCert)
	if err != nil {
		return response.SmartError(err)
	}

	listenAddresses, err := clusterLinkListenAddresses(s.ServerClustered, s.LocalConfig.HTTPSAddress(), s.LocalConfig.ClusterAddress())
	if err != nil {
		return response.SmartError(err)
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Create the identity and its certificate.
		id, err := dbCluster.CreateTLSIdentity(ctx, tx.Tx(), req.Name, api.IdentityTypeCertificateClusterLink, fingerprint, clusterCert)
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusConflict) {
				return api.NewStatusError(http.StatusConflict, "A cluster link already exists between these clusters")
			}

			return err
		}

		// Set auth groups.
		if len(req.AuthGroups) > 0 {
			err = dbCluster.SetIdentityAuthGroups(ctx, tx.Tx(), id, req.AuthGroups)
			if err != nil {
				return err
			}
		}

		// Create cluster link DB entry.
		clusterLinkID, err := dbCluster.CreateClusterLink(ctx, tx.Tx(), dbCluster.ClusterLinkRow{
			IdentityID:  &id,
			Name:        req.Name,
			Description: req.Description,
			Type:        clusterLinkType,
		})
		if err != nil {
			return fmt.Errorf("Error inserting %q into database: %w", req.Name, err)
		}

		if req.Config == nil {
			req.Config = map[string]string{}
		}

		err = clusterLinkValidateConfig(req.Config)
		if err != nil {
			return err
		}

		req.Config["volatile.addresses"] = strings.Join(trustToken.Addresses, ",")
		err = dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), clusterLinkID, req.Config)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() {
		err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			return dbCluster.DeleteIdentityByAuthenticationMethodAndIdentifier(ctx, tx.Tx(), api.AuthenticationMethodTLS, fingerprint)
		})
		if err != nil {
			logger.Warn("Failed cleaning up cluster link after activation failure", logger.Ctx{"err": err, "clusterLinkName": req.Name, "fingerprint": fingerprint})
		}
	})

	activationErrs := make([]error, 0, len(trustToken.Addresses))

	clusterLinksPost := api.ClusterLinksPost{
		TrustToken:         trustToken.String(),
		Type:               req.Type,
		ClusterCertificate: string(networkCert.PublicKey()),
		Config:             map[string]string{"volatile.addresses": strings.Join(listenAddresses, ",")},
	}

	args := &lxd.ConnectionArgs{
		TLSServerCert: clusterCert,
		UserAgent:     version.UserAgent,
	}

	nextMemberClient, disconnectMemberClients := cluster.GetNextMemberClient(r.Context(), trustToken.Addresses, args)
	defer disconnectMemberClients()

	// Send POST to remote /1.0/cluster/links to activate pending cluster link using token.
	for {
		client, clusterAddress, err := nextMemberClient()
		if err != nil {
			activationErrs = append(activationErrs, err)
			// error getting client for next address, so no more addresses to try
			break
		}

		err = client.CreateClusterLink(clusterLinksPost)
		if err != nil {
			activationErrs = append(activationErrs, fmt.Errorf("Remote cluster address %q: %w", clusterAddress, err))
			// error creating cluster link on remote, so try next address
			continue
		}

		// Send cluster link lifecycle event.
		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkCreated.Event(req.Name, requestor, nil))

		// Notify other members, update the cache, send an identity lifecycle event, and send an identity created security event.
		lc, err := notify(lifecycle.IdentityCreated, api.AuthenticationMethodTLS, fingerprint, true, true)
		if err != nil {
			return response.SmartError(err)
		}

		// The client used above does not present our cluster certificate, so it is not trusted by the
		// remote cluster and cannot be reused for listing its cluster members.
		targetClient, err := cluster.ConnectClusterLink(r.Context(), s, req.Name)
		if err != nil {
			logger.Warn("Failed connecting to cluster link after link creation", logger.Ctx{"err": err, "clusterLinkName": req.Name})
		} else if targetClient != nil {
			err = cluster.RefreshClusterLinkVolatileAddresses(r.Context(), s, req.Name, targetClient)
			targetClient.Disconnect()
			if err != nil {
				logger.Warn("Failed refreshing cluster link addresses after link creation", logger.Ctx{"err": err, "clusterLinkName": req.Name})
			}
		}

		reverter.Success()

		return response.SyncResponseLocation(true, nil, lc.Source)
	}

	var statusErr error
	errStrings := make([]string, 0, len(activationErrs))
	for _, err := range activationErrs {
		errStrings = append(errStrings, err.Error())

		// Capture the first error that carries an HTTP status code so it can be
		// preserved in the response via SmartError rather than falling back to a
		// generic 502 Bad Gateway.
		if statusErr == nil {
			_, found := api.StatusErrorMatch(err)
			if found {
				statusErr = err
			}
		}
	}

	if statusErr != nil {
		return response.SmartError(fmt.Errorf("Failed activating cluster link %q after trying %d address(es): %w", req.Name, len(trustToken.Addresses), statusErr))
	}

	return response.SmartError(api.StatusErrorf(http.StatusBadGateway, "Failed activating cluster link %q: %s", req.Name, strings.Join(errStrings, "; ")))
}

// clusterLinkActivate handles a server-side request to activate a pending bidirectional cluster link using a trust token provided by another cluster. The caller is the remote cluster, not a human operator.
func clusterLinkActivate(s *state.State, r *http.Request, req api.ClusterLinksPost, notify identityNotificationFunc, requestor *api.EventLifecycleRequestor, trustToken *api.CertificateAddToken, addresses []string) response.Response {
	if trustToken.Type != api.IdentityTypeCertificateClusterLink {
		return response.Forbidden(fmt.Errorf("Invalid trust token type %q", trustToken.Type))
	}

	// Check there is a matching pending cluster link identity.
	identifier, err := tlsIdentityTokenValidate(r.Context(), s, *trustToken)
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed during search for pending identity: %w", err))
	}

	if req.ClusterCertificate == "" {
		return response.BadRequest(errors.New("Cluster certificate required"))
	}

	cert, err := shared.ParseCert([]byte(req.ClusterCertificate))
	if err != nil {
		// This should not happen.
		return response.InternalError(err)
	}

	// Calculate cluster certificate fingerprint.
	fingerprint, err := shared.CertFingerprintStr(req.ClusterCertificate)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Failed calculating fingerprint: %w", err))
	}

	// Validate that the addresses are reachable and return consistent certificates with fingerprints matching that of the requestor's cluster certificate.
	cert, _, err = cluster.CheckClusterLinkCertificate(r.Context(), addresses, fingerprint, version.UserAgent)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Failed validating cluster certificate: %w", err))
	}

	var clusterLinkName string
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Activate the pending identity with the certificate.
		err = dbCluster.ActivateTLSIdentity(ctx, tx.Tx(), identifier, cert)
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusConflict) {
				return api.NewStatusError(http.StatusConflict, "A cluster link already exists between these clusters")
			}

			return fmt.Errorf("Failed activating identity %q: %w", identifier.String(), err)
		}

		identity, err := dbCluster.GetIdentityByNameOrIdentifier(ctx, tx.Tx(), api.AuthenticationMethodTLS, fingerprint)
		if err != nil {
			return fmt.Errorf("Failed loading identity: %w", err)
		}

		// Get cluster link by name.
		clusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), identity.Name)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link: %w", err)
		}

		clusterLinkName = clusterLink.Name
		configurator := dbCluster.ClusterLinksConfigStore()
		config, err := configurator.GetByEntityID(ctx, tx.Tx(), clusterLink.ID)
		if err != nil {
			return fmt.Errorf("Failed loading cluster link config: %w", err)
		}

		// Activate the pending cluster link by updating only volatile keys from the request.
		// This preserves any user.* configuration set while the link was pending.
		err = configurator.Set(ctx, tx.Tx(), clusterLink.ID, mergeClusterLinkActivationConfig(config, req.Config))
		if err != nil {
			return fmt.Errorf("Failed activating cluster link %q: %w", clusterLink.Name, err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	targetClient, err := cluster.ConnectClusterLink(r.Context(), s, clusterLinkName)
	if err != nil {
		logger.Warn("Failed connecting to cluster link after link activation", logger.Ctx{"err": err, "clusterLinkName": clusterLinkName})
	} else if targetClient != nil {
		err = cluster.RefreshClusterLinkVolatileAddresses(r.Context(), s, clusterLinkName, targetClient)
		targetClient.Disconnect()
		if err != nil {
			logger.Warn("Failed refreshing cluster link addresses after link activation", logger.Ctx{"err": err, "clusterLinkName": clusterLinkName})
		}
	}

	// Send cluster link lifecycle event.
	s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkCreated.Event(clusterLinkName, requestor, nil))

	// Notify other members, update the cache, send an identity lifecycle event, and send an identity updated security event.
	lc, err := notify(lifecycle.IdentityUpdated, api.AuthenticationMethodTLS, fingerprint, true, true)
	if err != nil {
		return response.SmartError(err)
	}

	return response.SyncResponseLocation(true, nil, lc.Source)
}

// validateClusterLinkName validates cluster link names used in API paths and entity records.
func validateClusterLinkName(name string) error {
	if name == "" {
		return errors.New("Cluster link name cannot be empty")
	}

	err := validate.IsURLSegmentSafe(name)
	if err != nil {
		return err
	}

	// Defend against path traversal attacks.
	if !shared.IsFileName(name) {
		return fmt.Errorf("Invalid name %q, may not contain slashes or consecutive dots", name)
	}

	err = validate.IsEntityName(name)
	if err != nil {
		return err
	}

	return nil
}

// validateClusterLinkType returns the requested cluster link type if it is explicitly set
// to a supported value.
func validateClusterLinkType(reqType string) (dbCluster.ClusterLinkType, error) {
	clusterLinkType := dbCluster.ClusterLinkType(reqType)
	_, err := clusterLinkType.Value()
	if err != nil {
		return "", err
	}

	return clusterLinkType, nil
}

// checkVolatileConfig returns an error if any volatile.* keys were added, removed, or changed in updated relative to current.
// When strict is true (PUT semantics), the volatile key sets must be identical; when false (PATCH semantics), omitted volatile keys are allowed but changed or new volatile keys are still rejected.
func checkVolatileConfig(current, updated map[string]string, strict bool) error {
	currentVolatile := make(map[string]string)
	for k, v := range current {
		if strings.HasPrefix(k, "volatile.") {
			currentVolatile[k] = v
		}
	}

	updatedVolatile := make(map[string]string)
	for k, v := range updated {
		if strings.HasPrefix(k, "volatile.") {
			updatedVolatile[k] = v
		}
	}

	if strict {
		if !maps.Equal(currentVolatile, updatedVolatile) {
			return errors.New("Volatile configuration keys cannot be modified")
		}

		return nil
	}

	// Non-strict (PATCH): volatile keys may be omitted, but present keys must be unchanged.
	for k, uv := range updatedVolatile {
		cv, ok := currentVolatile[k]
		if !ok || cv != uv {
			return errors.New("Volatile configuration keys cannot be modified")
		}
	}

	return nil
}

// mergeClusterLinkActivationConfig preserves existing cluster link config and only applies
// volatile updates supplied by the activation request.
func mergeClusterLinkActivationConfig(current, updated map[string]string) map[string]string {
	merged := maps.Clone(current)
	if merged == nil {
		merged = map[string]string{}
	}

	for k, v := range updated {
		if strings.HasPrefix(k, "volatile.") {
			merged[k] = v
		}
	}

	return merged
}

// clusterLinkValidateConfig validates the configuration keys/values for cluster links.
func clusterLinkValidateConfig(config map[string]string) error {
	clusterLinkConfigKeys := map[string]func(value string) error{
		// lxdmeta:generate(entities=cluster; group=link-volatile-conf; key=volatile.addresses)
		// A comma-separated list of cluster link member addresses.
		// ---
		//  type: string
		//  shortdesc: Cluster link member addresses.
		//  scope: global
		"volatile.addresses": func(value string) error {
			for _, addr := range shared.SplitNTrimSpace(value, ",", -1, true) {
				host, portStr, err := net.SplitHostPort(addr)
				if err != nil {
					return fmt.Errorf("Invalid address format: %w", err)
				}

				// Allow IP addresses and hostnames.
				if host == "" {
					return fmt.Errorf("Invalid host: %q", host)
				}

				ip := net.ParseIP(host)
				if ip == nil {
					err = validate.IsDomainName(host)
					if err != nil {
						return err
					}
				}

				err = validate.IsNetworkPort(portStr)
				if err != nil {
					return fmt.Errorf("Invalid port: %w", err)
				}
			}

			return nil
		},

		// lxdmeta:generate(entities=cluster; group=link-volatile-conf; key=volatile.pending_certificate)
		// The PEM-encoded certificate fetched for a pending public cluster link, awaiting confirmation.
		// ---
		//  type: string
		//  shortdesc: Pending public cluster link certificate.
		//  scope: global
		"volatile.pending_certificate": func(value string) error {
			_, err := shared.ParseCert([]byte(value))
			return err
		},

		// lxdmeta:generate(entities=cluster; group=link-volatile-conf; key=volatile.pending_address)
		// The address that was contacted and verified for a pending public cluster link, awaiting confirmation.
		// ---
		//  type: string
		//  shortdesc: Pending public cluster link address.
		//  scope: global
		"volatile.pending_address": func(value string) error {
			_, portStr, err := net.SplitHostPort(value)
			if err != nil {
				return fmt.Errorf("Invalid address format: %w", err)
			}

			return validate.IsNetworkPort(portStr)
		},

		// lxdmeta:generate(entities=cluster; group=link-volatile-conf; key=volatile.uuid)
		// The UUID of the linked cluster.
		// ---
		//  type: string
		//  shortdesc: Linked cluster UUID.
		//  scope: global
		"volatile.uuid": validate.IsUUID,
	}

	for k, v := range config {
		// User keys are free for all.

		// lxdmeta:generate(entities=cluster; group=link-conf; key=user.*)
		// User keys can be used in search.
		// ---
		//  type: string
		//  shortdesc: Free form user key/value storage
		if strings.HasPrefix(k, "user.") {
			continue
		}

		validator, ok := clusterLinkConfigKeys[k]
		if !ok {
			return fmt.Errorf("Invalid cluster link configuration key %q", k)
		}

		err := validator(v)
		if err != nil {
			return fmt.Errorf("Invalid cluster link configuration key %q value: %w", k, err)
		}
	}

	return nil
}

// autoRefreshClusterLinkVolatileAddressesTask returns a task function and schedule for refreshing cluster link volatile addresses.
// Volatile addresses are refreshed daily and the task only runs on the cluster leader.
func autoRefreshClusterLinkVolatileAddressesTask(stateFunc func() *state.State) (task.Func, task.Schedule) {
	f := func(ctx context.Context) {
		s := stateFunc()

		leaderInfo, err := s.LeaderInfo()
		if err != nil {
			logger.Error("Failed getting leader cluster member address", logger.Ctx{"err": err})
			return
		}

		if !leaderInfo.Leader {
			logger.Debug("Skipping refresh cluster link address task since we're not leader")
			return
		}

		opRun := func(ctx context.Context, op *operations.Operation) error {
			return autoRefreshClusterLinkVolatileAddresses(ctx, s)
		}

		logger.Info("Refreshing cluster link addresses")
		op, err := operations.ScheduleServerOperation(s, operations.OperationArgs{
			Type:    operationtype.RefreshClusterLinkVolatileAddresses,
			Class:   operationtype.OperationClassTask,
			RunHook: opRun,
		})
		if err != nil {
			logger.Error("Failed creating refresh cluster link addresses operation", logger.Ctx{"err": err})
			return
		}

		err = op.Wait(ctx)
		if err != nil {
			logger.Error("Failed refreshing cluster link addresses", logger.Ctx{"err": err})
			return
		}

		logger.Info("Cluster link addresses refreshed")
	}

	return f, task.Daily()
}

// autoRefreshClusterLinkVolatileAddresses refreshes the volatile addresses of all cluster links.
func autoRefreshClusterLinkVolatileAddresses(ctx context.Context, s *state.State) error {
	var names []string
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		links, err := dbCluster.GetClusterLinks(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading cluster links: %w", err)
		}

		names = make([]string, len(links))
		for i, l := range links {
			names[i] = l.Name
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, name := range names {
		targetClient, err := cluster.ConnectClusterLink(ctx, s, name)
		if err != nil {
			logger.Warn("Failed connecting to cluster link", logger.Ctx{"err": err, "clusterLinkName": name})
			continue
		}

		if targetClient == nil {
			// Pending or otherwise incomplete cluster link with no addresses to refresh.
			continue
		}

		err = cluster.RefreshClusterLinkVolatileAddresses(ctx, s, name, targetClient)
		targetClient.Disconnect()
		if err != nil {
			logger.Warn("Failed refreshing cluster link addresses", logger.Ctx{"err": err, "clusterLinkName": name})
		}
	}

	return nil
}

// swagger:operation GET /1.0/cluster/links/{name}/state cluster-links cluster_link_state_get
//
//	Get the cluster link state
//
//	Get a specific cluster link state.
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
//	responses:
//	  "200":
//	    description: Cluster link state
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
//	          $ref: "#/definitions/ClusterLinkState"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func clusterLinkStateGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	target := request.QueryParam(r, "target")
	resp := forwardedResponseToNode(r.Context(), s, target)
	if resp != nil {
		return resp
	}

	name := r.PathValue("name")
	var err error
	l := logger.AddContext(logger.Ctx{"clusterLinkName": name})

	var clusterLink *api.ClusterLink
	clusterCert := s.Endpoints.NetworkCert()

	var targetCert *x509.Certificate
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		_, clusterLink, targetCert, err = cluster.LoadClusterLinkAndCert(ctx, tx.Tx(), name)
		return err
	})
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading cluster link %q: %w", name, err))
	}

	var args *lxd.ConnectionArgs
	if api.ClusterLinkTypePresentsClientCertificate(clusterLink.Type) {
		args, err = cluster.GetClusterLinkConnectionArgs(clusterCert, targetCert)
		if err != nil {
			return response.SmartError(err)
		}
	} else {
		args = cluster.GetPublicClusterLinkConnectionArgs(targetCert)
	}

	args.SkipGetServer = true

	// Determine cluster link member status by establishing a connection to each member's address.
	// Before establishing a connection, we assume the member is unreachable. Once a connection is established, we update the member's status to unauthenticated. If the returned response data contains an "auth" field with the value "trusted", we update the member's status to active.
	addresses := shared.SplitNTrimSpace(clusterLink.Config["volatile.addresses"], ",", -1, false)
	clusterLinkState := api.ClusterLinkState{
		ClusterLinkMembersState: make([]api.ClusterLinkMemberState, len(addresses)),
	}

	if len(addresses) == 0 {
		return response.BadRequest(errors.New("No cluster link member addresses found"))
	}

	var wg sync.WaitGroup
	for i, address := range addresses {
		wg.Go(func() {
			clusterLinkMember := api.ClusterLinkMemberState{
				Address: address,
				Status:  api.ClusterLinkMemberStatusUnreachable,
			}

			targetClient, err := lxd.ConnectLXD("https://"+address, args)
			if err != nil {
				l.Warn("Failed connecting to cluster link member", logger.Ctx{"address": address, "err": err})
			} else {
				resp, _, err := targetClient.RawQuery(http.MethodGet, "/1.0", nil, "")
				if err != nil {
					l.Warn("Failed querying cluster link member", logger.Ctx{"address": address, "err": err})
				} else {
					var serverInfo api.Server
					// api.Server is the canonical response type for /1.0, but it embeds shared API structs without full json tags.
					//nolint:musttag
					_ = json.Unmarshal(resp.Metadata, &serverInfo)

					// When the cluster link member is reachable, move its status from unreachable to unauthenticated.
					if resp.StatusCode == http.StatusOK {
						clusterLinkMember.Status = api.ClusterLinkMemberStatusUnauthenticated
					}

					// Set [api.ClusterLinkMemberState.Status] based on the "auth" field.
					// The status is only considered active when the value of "auth" is "trusted".
					if serverInfo.Auth == api.AuthTrusted {
						clusterLinkMember.Status = api.ClusterLinkMemberStatusActive
					}

					clusterLinkMember.ServerName = serverInfo.Environment.ServerName
				}
			}

			clusterLinkState.ClusterLinkMembersState[i] = clusterLinkMember
		})
	}

	wg.Wait()

	return response.SyncResponse(true, clusterLinkState)
}

// clusterLinkCreateUnidirectional handles creation of a unidirectional cluster link.
// A (image client) consumes a token issued by B (image host) to create a one-way link.
// A pins B's certificate locally and calls back to B to activate B's pending identity for A.
func clusterLinkCreateUnidirectional(s *state.State, r *http.Request, req api.ClusterLinksPost, requestor *api.EventLifecycleRequestor, trustToken *api.CertificateAddToken) response.Response {
	// Check if the caller has permission to create cluster links.
	err := s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateClusterLinks)
	if err != nil {
		return response.SmartError(err)
	}

	if len(trustToken.Addresses) == 0 {
		return response.BadRequest(errors.New("No cluster addresses provided in trust token"))
	}

	// Retrieve and verify B's certificate.
	remoteCert, _, err := cluster.CheckClusterLinkCertificate(r.Context(), trustToken.Addresses, trustToken.Fingerprint, version.UserAgent)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Failed validating cluster certificate: %w", err))
	}

	remotePEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: remoteCert.Raw}))
	fingerprint := shared.CertFingerprint(remoteCert)

	networkCert := s.Endpoints.NetworkCert()

	// Store the cluster link and B's certificate locally. No identity for B; B never connects here.
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		clusterLinkID, err := dbCluster.CreateClusterLink(ctx, tx.Tx(), dbCluster.ClusterLinkRow{
			IdentityID:  nil,
			Name:        req.Name,
			Description: req.Description,
			Type:        dbCluster.ClusterLinkType(api.ClusterLinkTypeUnidirectional),
		})
		if err != nil {
			return fmt.Errorf("Failed creating cluster link %q: %w", req.Name, err)
		}

		if req.Config == nil {
			req.Config = map[string]string{}
		}

		err = clusterLinkValidateConfig(req.Config)
		if err != nil {
			return err
		}

		req.Config["volatile.addresses"] = strings.Join(trustToken.Addresses, ",")
		err = dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), clusterLinkID, req.Config)
		if err != nil {
			return err
		}

		return dbCluster.SetClusterLinkCertificate(ctx, tx.Tx(), clusterLinkID, fingerprint, remotePEM)
	})
	if err != nil {
		return response.SmartError(err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() {
		err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			return dbCluster.DeleteClusterLink(ctx, tx.Tx(), req.Name)
		})
		if err != nil {
			logger.Warn("Failed cleaning up unidirectional cluster link after activation failure", logger.Ctx{"err": err, "clusterLinkName": req.Name})
		}
	})

	// Call B to activate B's pending identity for A using the identity API.
	// Present A's cluster certificate as a TLS client cert so B can extract it
	// from the TLS handshake and associate it with the activated identity.
	activationErrs := make([]error, 0, len(trustToken.Addresses))

	identityReq := api.IdentitiesTLSPost{
		TrustToken: trustToken.String(),
	}

	privateKey, err := networkCert.PrivateKeyPEM()
	if err != nil {
		return response.SmartError(err)
	}

	args := &lxd.ConnectionArgs{
		TLSServerCert: remotePEM,
		TLSClientCert: string(networkCert.PublicKey()),
		TLSClientKey:  string(privateKey),
		UserAgent:     version.UserAgent,
	}

	nextMemberClient, disconnectMemberClients := cluster.GetNextMemberClient(r.Context(), trustToken.Addresses, args)
	defer disconnectMemberClients()

	for {
		client, clusterAddress, err := nextMemberClient()
		if err != nil {
			activationErrs = append(activationErrs, err)
			break
		}

		err = client.CreateIdentityTLS(identityReq)
		if err != nil {
			activationErrs = append(activationErrs, fmt.Errorf("Remote cluster address %q: %w", clusterAddress, err))
			continue
		}

		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkCreated.Event(req.Name, requestor, nil))

		// The identity was just activated for our cluster certificate, which this client presents, so
		// the established connection is now trusted and can be reused for listing the cluster members.
		err = cluster.RefreshClusterLinkVolatileAddresses(r.Context(), s, req.Name, client)
		if err != nil {
			logger.Warn("Failed refreshing cluster link addresses after link creation", logger.Ctx{"err": err, "clusterLinkName": req.Name})
		}

		reverter.Success()

		return response.EmptySyncResponse
	}

	var statusErr error
	errStrings := make([]string, 0, len(activationErrs))
	for _, err := range activationErrs {
		errStrings = append(errStrings, err.Error())

		// Capture the first error that carries an HTTP status code so it can be
		// preserved in the response via SmartError rather than falling back to a
		// generic 502 Bad Gateway.
		if statusErr == nil {
			_, found := api.StatusErrorMatch(err)
			if found {
				statusErr = err
			}
		}
	}

	if statusErr != nil {
		return response.SmartError(fmt.Errorf("Failed activating unidirectional cluster link %q after trying %d address(es): %w", req.Name, len(trustToken.Addresses), statusErr))
	}

	return response.SmartError(api.StatusErrorf(http.StatusBadGateway, "Failed activating unidirectional cluster link %q: %s", req.Name, strings.Join(errStrings, "; ")))
}

// clusterLinkCreatePendingPublic handles the first phase of public cluster link creation: it fetches the
// remote cluster's certificate, stores it (unpinned) on a pending cluster link row, and returns its
// fingerprint to the caller. The caller must present that fingerprint to the user and, if accepted,
// echo it back via a confirm request (clusterLinkConfirmPublic), which verifies it matches before
// pinning the stored certificate and activating the link. No identity is created on either side.
func clusterLinkCreatePendingPublic(s *state.State, r *http.Request, req api.ClusterLinksPost, requestor *api.EventLifecycleRequestor) response.Response {
	// Check if the caller has permission to create cluster links.
	err := s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateClusterLinks)
	if err != nil {
		return response.SmartError(err)
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	// Volatile keys track the link's own pending and active state and are managed solely by this
	// handler and clusterLinkConfirmPublic, so discard any the caller supplied. In particular a
	// caller-set volatile.addresses would make the new link look already confirmed, leaving it
	// impossible to confirm and only deletable.
	for k := range req.Config {
		if strings.HasPrefix(k, "volatile.") {
			delete(req.Config, k)
		}
	}

	// Validate before contacting the remote so invalid config fails fast without a network round trip.
	err = clusterLinkValidateConfig(req.Config)
	if err != nil {
		return response.SmartError(err)
	}

	canonicalAddress := util.CanonicalNetworkAddress(req.RemoteAddress, shared.HTTPSDefaultPort)
	cert, err := shared.GetRemoteCertificate(r.Context(), "https://"+canonicalAddress, version.UserAgent)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed retrieving certificate from %q: %w", req.RemoteAddress, err))
	}

	// Confirm the address is actually serving the LXD API before returning its certificate for pinning.
	err = cluster.VerifyClusterLinkServer(r.Context(), canonicalAddress, cert, version.UserAgent)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed verifying %q is a LXD server: %w", req.RemoteAddress, err))
	}

	fingerprint := shared.CertFingerprint(cert)

	// The fetched certificate and the canonical address it was fetched from are held here pending
	// confirmation, so clusterLinkConfirmPublic can verify the certificate matches and pin exactly
	// the address that was verified, without re-contacting the remote. Neither is promoted (via
	// dbCluster.SetClusterLinkCertificate and volatile.addresses) until confirmed, so the link
	// stays entirely inert until then.
	req.Config["volatile.pending_certificate"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	req.Config["volatile.pending_address"] = canonicalAddress

	var refreshed bool
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Re-running this phase against an existing unconfirmed link refreshes its pending state
		// rather than failing on the unique name constraint, so a caller interrupted at the
		// confirmation prompt can simply retry.
		existing, err := dbCluster.GetClusterLink(ctx, tx.Tx(), req.Name)
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return err
		}

		if existing != nil {
			if existing.Type != dbCluster.ClusterLinkType(api.ClusterLinkTypePublic) {
				return api.StatusErrorf(http.StatusConflict, "Cluster link %q already exists and is not a public cluster link", req.Name)
			}

			existingConfig, err := dbCluster.ClusterLinksConfigStore().GetByEntityIDs(ctx, tx.Tx(), existing.ID)
			if err != nil {
				return err
			}

			if existingConfig[existing.ID]["volatile.addresses"] != "" {
				return api.StatusErrorf(http.StatusConflict, "Cluster link %q has already been confirmed", req.Name)
			}

			// Refresh only the pending state. ClusterLinksConfigStore().Set replaces the whole
			// config, so merge onto what is already stored rather than dropping any non-volatile
			// keys set when the link was first created.
			mergedConfig := make(map[string]string, len(req.Config))
			maps.Copy(mergedConfig, existingConfig[existing.ID])
			maps.Copy(mergedConfig, req.Config)

			if req.Description != "" && req.Description != existing.Description {
				existing.Description = req.Description
				err = dbCluster.UpdateClusterLink(ctx, tx.Tx(), *existing)
				if err != nil {
					return err
				}
			}

			refreshed = true

			return dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), existing.ID, mergedConfig)
		}

		clusterLinkID, err := dbCluster.CreateClusterLink(ctx, tx.Tx(), dbCluster.ClusterLinkRow{
			IdentityID:  nil,
			Name:        req.Name,
			Description: req.Description,
			Type:        dbCluster.ClusterLinkType(api.ClusterLinkTypePublic),
		})
		if err != nil {
			return fmt.Errorf("Failed creating cluster link %q: %w", req.Name, err)
		}

		return dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), clusterLinkID, req.Config)
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Only a genuinely new link is a creation; refreshing a pending one must not emit a second
	// created event for the same link.
	if !refreshed {
		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkCreated.Event(req.Name, requestor, nil))
	}

	return response.SyncResponse(true, api.ClusterLinkCertificate{
		Fingerprint: fingerprint,
	})
}

// clusterLinkConfirmPublic handles the second phase of public cluster link creation: it verifies the
// submitted fingerprint matches that of the certificate fetched by clusterLinkCreatePendingPublic,
// then pins that certificate and activates the pending link. The remote is not contacted again here;
// the fingerprint must match what was already fetched when the pending link was created.
func clusterLinkConfirmPublic(s *state.State, r *http.Request, req api.ClusterLinksPost, requestor *api.EventLifecycleRequestor) response.Response {
	// Check if the caller has permission to create cluster links.
	err := s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateClusterLinks)
	if err != nil {
		return response.SmartError(err)
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		clusterLink, err := dbCluster.GetClusterLink(ctx, tx.Tx(), req.Name)
		if err != nil {
			return fmt.Errorf("Failed loading pending cluster link %q: %w", req.Name, err)
		}

		if clusterLink.Type != dbCluster.ClusterLinkType(api.ClusterLinkTypePublic) {
			return api.StatusErrorf(http.StatusBadRequest, "Cluster link %q is not a public cluster link", req.Name)
		}

		config, err := dbCluster.ClusterLinksConfigStore().GetByEntityIDs(ctx, tx.Tx(), clusterLink.ID)
		if err != nil {
			return err
		}

		if config[clusterLink.ID] == nil {
			config[clusterLink.ID] = map[string]string{}
		}

		if config[clusterLink.ID]["volatile.addresses"] != "" {
			return api.StatusErrorf(http.StatusConflict, "Cluster link %q has already been confirmed", req.Name)
		}

		pendingPEM := config[clusterLink.ID]["volatile.pending_certificate"]
		if pendingPEM == "" {
			return fmt.Errorf("Cluster link %q has no pending certificate to confirm", req.Name)
		}

		pendingAddress := config[clusterLink.ID]["volatile.pending_address"]
		if pendingAddress == "" {
			return fmt.Errorf("Cluster link %q has no pending address to confirm", req.Name)
		}

		pendingCert, err := shared.ParseCert([]byte(pendingPEM))
		if err != nil {
			return err
		}

		// Compare case-insensitively so an upper-cased echo of the fingerprint is still accepted.
		fingerprint := shared.CertFingerprint(pendingCert)
		if !strings.EqualFold(fingerprint, req.Fingerprint) {
			return api.StatusErrorf(http.StatusBadRequest, "Certificate fingerprint does not match the fingerprint returned when the pending cluster link was created")
		}

		err = dbCluster.SetClusterLinkCertificate(ctx, tx.Tx(), clusterLink.ID, fingerprint, pendingPEM)
		if err != nil {
			return err
		}

		// Promote the address recorded when the pending link was created rather than anything sent
		// with this request. That address is canonical (so it carries an explicit port, which
		// cluster.ConnectCluster requires) and is the one that was verified to serve the LXD API.
		config[clusterLink.ID]["volatile.pending_certificate"] = ""
		config[clusterLink.ID]["volatile.pending_address"] = ""
		config[clusterLink.ID]["volatile.addresses"] = pendingAddress

		return dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), clusterLink.ID, config[clusterLink.ID])
	})
	if err != nil {
		return response.SmartError(err)
	}

	s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterLinkUpdated.Event(req.Name, requestor, nil))

	return response.EmptySyncResponse
}
