package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/certificate"
	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/request/security"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
)

var certificatesCmd = APIEndpoint{
	Path:        "certificates",
	MetricsType: entity.TypeCertificate,

	Get:  APIEndpointAction{Handler: certificatesGet, AccessHandler: allowAuthenticated},
	Post: APIEndpointAction{Handler: certificatesPost, AllowUntrusted: true},
}

var certificateCmd = APIEndpoint{
	Path:        "certificates/{fingerprint}",
	MetricsType: entity.TypeCertificate,

	Delete: APIEndpointAction{Handler: certificateDelete, AccessHandler: allowAuthenticated},
	Get:    APIEndpointAction{Handler: certificateGet, AccessHandler: allowAuthenticated},
	Patch:  APIEndpointAction{Handler: certificatePatch, AccessHandler: allowAuthenticated},
	Put:    APIEndpointAction{Handler: certificatePut, AccessHandler: allowAuthenticated},
}

// swagger:operation GET /1.0/certificates certificates certificates_get
//
//  Get the trusted certificates
//
//  Returns a list of trusted certificates (URLs).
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
//                "/1.0/certificates/390fdd27ed5dc2408edc11fe602eafceb6c025ddbad9341dfdcb1056a8dd98b1",
//                "/1.0/certificates/22aee3f051f96abe6d7756892eecabf4b4b22e2ba877840a4ca981e9ea54030a"
//              ]
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/certificates?recursion=1 certificates certificates_get_recursion1
//
//	Get the trusted certificates
//
//	Returns a list of trusted certificates (structs).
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
//	          description: List of certificates
//	          items:
//	            $ref: "#/definitions/Certificate"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func certificatesGet(d *Daemon, r *http.Request) response.Response {
	recursion, _ := util.IsRecursionRequest(r)
	s := d.State()

	userHasPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), auth.EntitlementCanView, entity.TypeCertificate)
	if err != nil {
		return response.SmartError(err)
	}

	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeCertificate, true)
	if err != nil {
		return response.SmartError(err)
	}

	var certificates []dbCluster.CertificateLegacy
	var certificateIDToProjects map[int64][]string
	var certURLs []string
	err = d.State().DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		certificates, certURLs, err = dbCluster.GetCertificatesAndURLsLegacy(ctx, tx.Tx(), func(c dbCluster.CertificateLegacy) bool {
			return userHasPermission(entity.CertificateURL(c.Fingerprint))
		})
		if err != nil {
			return err
		}

		if recursion == 0 || len(certificates) == 0 {
			return nil
		}

		certificateIDToProjects, err = dbCluster.GetCertificateLegacyProjects(ctx, tx.Tx(), nil)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if recursion == 0 {
		return response.SyncResponse(true, certURLs)
	}

	urlToCertificate := make(map[*api.URL]auth.EntitlementReporter)
	certResponses := make([]*api.Certificate, 0, len(certificates))
	for _, cert := range certificates {
		certResponse, err := cert.ToAPI(certificateIDToProjects)
		if err != nil {
			return response.SmartError(err)
		}

		certResponses = append(certResponses, certResponse)
		urlToCertificate[entity.CertificateURL(cert.Fingerprint)] = certResponse
	}

	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeCertificate, withEntitlements, urlToCertificate)
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponse(true, certResponses)
}

// clusterMemberJoinTokenValid searches for cluster join token that matches the join token provided.
// Returns matching operation if found and cancels the operation, otherwise returns nil.
func clusterMemberJoinTokenValid(s *state.State, r *http.Request, joinToken *api.ClusterMemberJoinToken) (*api.Operation, error) {
	ops, err := operationsGetByType(r.Context(), s, "", operationtype.ClusterJoinToken, false)
	if err != nil {
		return nil, fmt.Errorf("Failed getting cluster join token operations: %w", err)
	}

	var foundOp *api.Operation
	joinTokenSecretBytes := []byte(joinToken.Secret)
	for _, op := range ops {
		if op.StatusCode != api.Running {
			continue // Tokens are single use, so if cancelled but not deleted yet its not available.
		}

		opSecret, ok := op.Metadata["secret"]
		if !ok {
			continue
		}

		opServerName, ok := op.Metadata["serverName"]
		if !ok {
			continue
		}

		if opServerName != joinToken.ServerName {
			continue
		}

		// Assert opSecret is a string then convert to []byte for constant time comparison.
		opSecretStr, ok := opSecret.(string)
		if !ok {
			continue
		}

		if subtle.ConstantTimeCompare([]byte(opSecretStr), joinTokenSecretBytes) == 1 {
			foundOp = op
			break
		}
	}

	if foundOp != nil {
		// Token is single-use, so cancel it now.
		err = operationCancelToken(r.Context(), s, "", foundOp)
		if err != nil {
			return nil, fmt.Errorf("Failed canceling operation %q: %w", foundOp.ID, err)
		}

		expiresAt, ok := foundOp.Metadata["expiresAt"]
		if ok {
			expiryStr, ok := expiresAt.(string)
			if !ok {
				return nil, fmt.Errorf("Unexpected expiry type in cluster join token operation: %T (%v)", expiresAt, expiresAt)
			}

			expiry, err := time.Parse(time.RFC3339Nano, expiryStr)
			if err != nil {
				return nil, fmt.Errorf("Invalid expiry format in cluster join token operation: %w (%q)", err, expiryStr)
			}

			// Check if token has expired.
			if time.Now().After(expiry) {
				return nil, api.StatusErrorf(http.StatusForbidden, "Token has expired")
			}
		}

		return foundOp, nil
	}

	// No operation found.
	return nil, nil
}

// certificateTokenValid searches for certificate token that matches the add token provided.
// If an operation is found it is cancelled and the request metadata is returned. If no operation is found then a nil value
// is returned. An error is only returned if an internal error occurs, or if a token is found but is not valid.
func certificateTokenValid(s *state.State, r *http.Request, addToken *api.CertificateAddToken) (*api.CertificatesPost, error) {
	ops, err := operationsGetByType(r.Context(), s, api.ProjectDefaultName, operationtype.CertificateAddToken, false)
	if err != nil {
		return nil, fmt.Errorf("Failed getting certificate token operations: %w", err)
	}

	var foundOp *api.Operation
	addTokenSecretBytes := []byte(addToken.Secret)
	for _, op := range ops {
		if op.StatusCode != api.Running {
			continue // Tokens are single use, so if cancelled but not deleted yet its not available.
		}

		opSecret, ok := op.Metadata["secret"]
		if !ok {
			continue
		}

		// Assert opSecret is a string then convert to []byte for constant time comparison.
		opSecretStr, ok := opSecret.(string)
		if !ok {
			continue
		}

		if subtle.ConstantTimeCompare([]byte(opSecretStr), addTokenSecretBytes) == 1 {
			foundOp = op
			break
		}
	}

	if foundOp == nil {
		err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error
			_, err = dbCluster.GetPendingTLSIdentityByTokenSecret(ctx, tx.Tx(), addToken.Secret)
			return err
		})
		if err == nil {
			return nil, api.NewStatusError(http.StatusBadRequest, "TLS Identity token detected (you must update your client)")
		}

		// No operation found.
		return nil, nil
	}

	// Token is single-use, so cancel it now.
	err = operationCancelToken(r.Context(), s, api.ProjectDefaultName, foundOp)
	if err != nil {
		return nil, fmt.Errorf("Failed canceling operation %q: %w", foundOp.ID, err)
	}

	expiresAt, ok := foundOp.Metadata["expiresAt"]
	if ok {
		expiryStr, ok := expiresAt.(string)
		if !ok {
			return nil, fmt.Errorf("Unexpected expiry type in certificate add operation: %T (%v)", expiresAt, expiresAt)
		}

		expiry, err := time.Parse(time.RFC3339Nano, expiryStr)
		if err != nil {
			return nil, fmt.Errorf("Invalid expiry format in certificate add operation: %w (%q)", err, expiryStr)
		}

		// Check if token has expired.
		if time.Now().After(expiry) {
			return nil, api.StatusErrorf(http.StatusForbidden, "Token has expired")
		}
	}

	// Certificate add tokens must have a request field in the metadata.
	tokenReqAny, ok := foundOp.Metadata["request"]
	if !ok {
		return nil, errors.New(`Missing "request" key in certificate add operation data`)
	}

	var tokenReq api.CertificatesPost
	buf := bytes.NewBuffer(nil)
	err = json.NewEncoder(buf).Encode(tokenReqAny)
	if err != nil {
		return nil, fmt.Errorf("Bad certificate add operation data: %w", err)
	}

	err = json.NewDecoder(buf).Decode(&tokenReq)
	if err != nil {
		return nil, fmt.Errorf("Bad certificate add operation data: %w", err)
	}

	return &tokenReq, nil
}

// swagger:operation POST /1.0/certificates?public certificates certificates_post_untrusted
//
//  Add a trusted certificate
//
//  Adds a certificate to the trust store as an untrusted user.
//  In this mode, the `token` property must be set to the correct value.
//
//  The `certificate` field can be omitted in which case the TLS client
//  certificate in use for the connection will be retrieved and added to the
//  trust store.
//
//  The `?public` part of the URL isn't required, it's simply used to
//  separate the two behaviors of this endpoint.
//
//  ---
//  consumes:
//    - application/json
//  produces:
//    - application/json
//  parameters:
//    - in: body
//      name: certificate
//      description: Certificate
//      required: true
//      schema:
//        $ref: "#/definitions/CertificatesPost"
//  responses:
//    "200":
//      $ref: "#/responses/EmptySyncResponse"
//    "400":
//      $ref: "#/responses/BadRequest"
//    "403":
//      $ref: "#/responses/Forbidden"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation POST /1.0/certificates certificates certificates_post
//
//	Add a trusted certificate
//
//	Adds a certificate to the trust store.
//	In this mode, the `token` property is always ignored.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: certificate
//	    description: Certificate
//	    required: true
//	    schema:
//	      $ref: "#/definitions/CertificatesPost"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func certificatesPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// Parse the request.
	req := api.CertificatesPost{}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if req.Password != "" { //nolint:staticcheck
		return response.NotImplemented(errors.New("Password authentication is no longer supported, please update your client"))
	}

	// Validate name.
	if strings.HasPrefix(req.Name, "-") || strings.Contains(req.Name, "/") {
		return response.BadRequest(fmt.Errorf("Invalid certificate name %q, name must not start with a hyphen or contain forward slashes", req.Name))
	}

	localHTTPSAddress := s.LocalConfig.HTTPSAddress()

	// Reject projects list without restricted flag to prevent misleading configurations.
	if len(req.Projects) > 0 && !req.Restricted {
		return response.BadRequest(errors.New("Projects can only be specified for restricted certificates. Set restricted=true or remove projects"))
	}

	// Validate request for creating certificate add token.
	if req.Token {
		if req.Certificate != "" {
			return response.BadRequest(errors.New("Cannot use certificate if token is requested"))
		}

		if req.Type != "client" {
			return response.BadRequest(errors.New("Tokens can only be issued for client certificates"))
		}

		if req.Name == "" {
			return response.BadRequest(errors.New("Client name must not be empty"))
		}

		if localHTTPSAddress == "" {
			return response.BadRequest(errors.New("Cannot issue token when server is not listening on network"))
		}
	}

	// Check if the caller has permission to create certificates.
	var userCanCreateCertificates bool
	err = s.Authorizer.CheckPermission(r.Context(), entity.ServerURL(), auth.EntitlementCanCreateIdentities)
	if err != nil && !auth.IsDeniedError(err) {
		return response.SmartError(err)
	} else if err == nil {
		userCanCreateCertificates = true
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(errors.New("Failed getting authentication status: Missing request context info"))
	}

	// If caller is already trusted and the trust token is provided, we validate the token and cancel
	// the corresponding token operation.
	if requestor.IsTrusted() && req.TrustToken != "" {
		// Decode the trust token.
		joinToken, err := shared.CertificateTokenDecode(req.TrustToken)
		if err != nil {
			return response.Forbidden(nil)
		}

		// Validate the token and cancel the corresponding operation.
		tokenReq, err := certificateTokenValid(s, r, joinToken)
		if err != nil {
			return response.InternalError(fmt.Errorf("Failed during search for certificate add token operation: %w", err))
		}

		if tokenReq == nil {
			return response.Forbidden(errors.New("No matching certificate add operation found"))
		}

		return response.Conflict(errors.New("Client is already trusted"))
	}

	// If caller is already trusted and does not have permission to create certificates, they cannot create more certificates.
	if requestor.IsTrusted() && !userCanCreateCertificates && req.Certificate == "" && !req.Token {
		return response.BadRequest(errors.New("Client is already trusted"))
	}

	if !userCanCreateCertificates {
		// Non-admin cannot issue tokens.
		if req.Token {
			return response.Forbidden(nil)
		}

		// A token is required for non-admin users.
		if req.TrustToken == "" {
			return response.Forbidden(nil)
		}

		// Check if cluster member join token supplied as token.
		joinToken, err := shared.JoinTokenDecode(req.TrustToken)
		if err == nil {
			// If so then check there is a matching join operation.
			joinOp, err := clusterMemberJoinTokenValid(s, r, joinToken)
			if err != nil {
				return response.InternalError(fmt.Errorf("Failed during search for join token operation: %w", err))
			}

			if joinOp == nil {
				return response.Forbidden(errors.New("No matching cluster join operation found"))
			}
		} else {
			// Check if certificate add token supplied as token.
			joinToken, err := shared.CertificateTokenDecode(req.TrustToken)
			if err != nil {
				return response.Forbidden(nil)
			}

			// If so then check there is a matching join operation.
			tokenReq, err := certificateTokenValid(s, r, joinToken)
			if err != nil {
				return response.SmartError(fmt.Errorf("Failed during search for certificate add token operation: %w", err))
			}

			if tokenReq == nil {
				return response.Forbidden(errors.New("No matching certificate add operation found"))
			}

			// Create a new request from the token data as the user isn't allowed to override anything.
			req = api.CertificatesPost{
				Name:       tokenReq.Name,
				Type:       tokenReq.Type,
				Restricted: tokenReq.Restricted,
				Projects:   tokenReq.Projects,
			}
		}
	}

	dbReqType, err := certificate.FromAPIType(req.Type)
	if err != nil {
		return response.BadRequest(err)
	}

	// Extract the certificate.
	var cert *x509.Certificate
	if req.Certificate != "" {
		// Add supplied certificate.
		data, err := base64.StdEncoding.DecodeString(req.Certificate)
		if err != nil {
			return response.BadRequest(err)
		}

		cert, err = x509.ParseCertificate(data)
		if err != nil {
			return response.BadRequest(fmt.Errorf("Invalid certificate material: %w", err))
		}
	} else if req.Token {
		token, err := createCertificateAddToken(s, req.Name, "")
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed creating certificate add token: %w", err))
		}

		if req.Projects == nil {
			req.Projects = []string{}
		}

		meta := map[string]any{
			"secret":      token.Secret,
			"fingerprint": token.Fingerprint,
			"addresses":   token.Addresses,
			"request":     req,
		}

		// If tokens should expire, add the expiry date to the op's metadata.
		expiry := s.GlobalConfig.RemoteTokenExpiry()

		if expiry != "" {
			expiresAt, err := shared.GetExpiry(time.Now(), expiry)
			if err != nil {
				return response.InternalError(err)
			}

			meta["expiresAt"] = expiresAt
		}

		args := operations.OperationArgs{
			ProjectName: api.ProjectDefaultName,
			Type:        operationtype.CertificateAddToken,
			Class:       operationtype.OperationClassToken,
			Metadata:    meta,
		}

		op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
		if err != nil {
			return response.InternalError(err)
		}

		return response.OperationResponse(op)
	} else if r.TLS != nil {
		cert, err = request.GetPeerCertificate(r)
		if err != nil {
			return response.BadRequest(errors.New("No client certificate provided"))
		}
	} else {
		return response.BadRequest(errors.New("Cannot use TLS data on non-TLS link"))
	}

	// Check validity.
	networkCert := d.endpoints.NetworkCert()
	err = certificateValidate(networkCert, cert)
	if err != nil {
		return response.BadRequest(err)
	}

	// Calculate the fingerprint.
	fingerprint := shared.CertFingerprint(cert)

	// Figure out a name.
	name := req.Name
	if name == "" {
		// Try to pull the CN.
		name = cert.Subject.CommonName
		if name == "" {
			// Fallback to the client's IP address.
			remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				return response.InternalError(err)
			}

			name = remoteHost
		}
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Check if we already have the certificate.
		existingCert, _ := dbCluster.GetCertificateLegacyByFingerprintPrefix(ctx, tx.Tx(), fingerprint)
		if existingCert != nil {
			return api.StatusErrorf(http.StatusConflict, "Certificate already in trust store")
		}

		// Store the certificate in the cluster database.
		dbCert := dbCluster.CertificateLegacy{
			Fingerprint: shared.CertFingerprint(cert),
			Type:        dbReqType,
			Name:        name,
			Certificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})),
			Restricted:  req.Restricted,
		}

		_, err := dbCluster.CreateCertificateLegacyWithProjects(ctx, tx.Tx(), dbCert, req.Projects)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Reload the identity cache to add the new certificate. This runs before the notification below so that
	// the local cache is refreshed even when notifying another cluster member fails.
	s.UpdateIdentityCache()

	// Send a notification to other cluster members to refresh their identity cache.
	notifier, err := cluster.NewNotifier(s, networkCert, s.ServerCert(), cluster.NotifyAlive)
	if err != nil {
		return response.SmartError(err)
	}

	err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
		_, _, err := client.RawQuery(http.MethodPost, "/internal/identity-cache-refresh", nil, "")
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	lc := lifecycle.CertificateCreated.Event(fingerprint, request.CreateRequestor(r.Context()), nil)
	s.Events.SendLifecycle("", lc)

	return response.SyncResponseLocation(true, nil, lc.Source)
}

// swagger:operation GET /1.0/certificates/{fingerprint} certificates certificate_get
//
//	Get the trusted certificate
//
//	Gets a specific certificate entry from the trust store.
//
//	---
//	produces:
//	  - application/json
//	responses:
//	  "200":
//	    description: Certificate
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
//	          $ref: "#/definitions/Certificate"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func certificateGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()
	fingerprint := r.PathValue("fingerprint")
	withEntitlements, err := extractEntitlementsFromQuery(r, entity.TypeCertificate, false)
	if err != nil {
		return response.SmartError(err)
	}

	var cert *dbCluster.CertificateLegacy
	var projects map[int64][]string
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		cert, err = dbCluster.GetCertificateLegacyByFingerprintPrefix(ctx, tx.Tx(), fingerprint)
		if err != nil {
			return err
		}

		projects, err = dbCluster.GetCertificateLegacyProjects(ctx, tx.Tx(), &cert.ID)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	apiCert, err := cert.ToAPI(projects)
	if err != nil {
		return response.SmartError(err)
	}

	err = s.Authorizer.CheckPermission(r.Context(), entity.CertificateURL(cert.Fingerprint), auth.EntitlementCanView)
	if err != nil {
		return response.SmartError(err)
	}

	if len(withEntitlements) > 0 {
		err = reportEntitlements(r.Context(), s.Authorizer, entity.TypeCertificate, withEntitlements, map[*api.URL]auth.EntitlementReporter{entity.CertificateURL(cert.Fingerprint): apiCert})
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponseETag(true, apiCert, apiCert)
}

// swagger:operation PUT /1.0/certificates/{fingerprint} certificates certificate_put
//
//	Update the trusted certificate
//
//	Updates the entire certificate configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: certificate
//	    description: Certificate configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/CertificatePut"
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
func certificatePut(d *Daemon, r *http.Request) response.Response {
	fingerprint := r.PathValue("fingerprint")
	// Get current database record.
	var cert *dbCluster.CertificateLegacy
	var projectMap map[int64][]string
	var err error
	err = d.State().DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		cert, err = dbCluster.GetCertificateLegacyByFingerprintPrefix(ctx, tx.Tx(), fingerprint)
		if err != nil {
			return err
		}

		projectMap, err = dbCluster.GetCertificateLegacyProjects(ctx, tx.Tx(), &cert.ID)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	apiEntry, err := cert.ToAPI(projectMap)
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the ETag.
	err = util.EtagCheck(r, apiEntry)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	// Parse the request.
	req := api.CertificatePut{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Apply the update.
	return doCertificateUpdate(r.Context(), d, *cert, apiEntry.Projects, req, r)
}

// swagger:operation PATCH /1.0/certificates/{fingerprint} certificates certificate_patch
//
//	Partially update the trusted certificate
//
//	Updates a subset of the certificate configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: body
//	    name: certificate
//	    description: Certificate configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/CertificatePut"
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
func certificatePatch(d *Daemon, r *http.Request) response.Response {
	fingerprint := r.PathValue("fingerprint")
	// Get current database record.
	var cert *dbCluster.CertificateLegacy
	var projectMap map[int64][]string
	var err error
	err = d.State().DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		cert, err = dbCluster.GetCertificateLegacyByFingerprintPrefix(ctx, tx.Tx(), fingerprint)
		if err != nil {
			return err
		}

		projectMap, err = dbCluster.GetCertificateLegacyProjects(ctx, tx.Tx(), &cert.ID)
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	apiEntry, err := cert.ToAPI(projectMap)
	if err != nil {
		return response.SmartError(err)
	}

	// Validate the ETag.
	err = util.EtagCheck(r, apiEntry)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	// Apply the changes.
	req := *apiEntry
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	return doCertificateUpdate(r.Context(), d, *cert, apiEntry.Projects, req.Writable(), r)
}

func doCertificateUpdate(ctx context.Context, d *Daemon, cert dbCluster.CertificateLegacy, certProjects []string, req api.CertificatePut, r *http.Request) response.Response {
	s := d.State()

	reqCertType, err := certificate.FromAPIType(req.Type)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid certificate type: %w", err))
	}

	if reqCertType != cert.Type {
		return response.Forbidden(errors.New("The certificate type cannot be changed"))
	}

	err = s.Authorizer.CheckPermission(r.Context(), entity.CertificateURL(cert.Fingerprint), auth.EntitlementCanEdit)
	if err != nil {
		if !auth.IsDeniedError(err) {
			return response.SmartError(err)
		}

		// If the caller does not have permission to edit the certificate, they may be trying to edit their own certificate.
		// We allow all TLS identities to update their own certificates. This is useful if their client certificate is about to expire.
		// They are prevented from modifying any other fields.
		return doCertificateUpdateUnprivileged(ctx, s, cert, certProjects, req)
	}

	networkCert := d.endpoints.NetworkCert()
	oldFingerprint := cert.Fingerprint
	certChanged := false
	if req.Certificate != "" && cert.Certificate != req.Certificate {
		// Add supplied certificate.
		x509Cert, err := shared.ParseCert([]byte(req.Certificate))
		if err != nil {
			return response.BadRequest(fmt.Errorf("Invalid certificate material: %w", err))
		}

		cert.Certificate = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: x509Cert.Raw}))
		cert.Fingerprint = shared.CertFingerprint(x509Cert)
		certChanged = true

		// Check validity.
		err = certificateValidate(networkCert, x509Cert)
		if err != nil {
			return response.BadRequest(err)
		}

		if cert.Fingerprint != oldFingerprint {
			err = certificateValidateRemoval(r.Context(), s)
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Reject projects list without restricted flag to prevent misleading configurations.
	if len(req.Projects) > 0 && !req.Restricted {
		return response.BadRequest(errors.New("Projects can only be specified for restricted certificates"))
	}

	cert.Name = req.Name
	cert.Restricted = req.Restricted

	// Update the database record.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		err = dbCluster.UpdateCertificateLegacy(ctx, tx.Tx(), cert)
		if err != nil {
			return err
		}

		return dbCluster.UpdateCertificateLegacyProjects(ctx, tx.Tx(), cert.ID, req.Projects)
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Reload the identity cache before notifying other cluster members, so that a failed notification cannot
	// leave a replaced certificate trusted on this member.
	authConnRelease(ctx)
	s.UpdateIdentityCache()

	// Notify other cluster members to update their identity cache.
	notifier, err := cluster.NewNotifier(s, networkCert, s.ServerCert(), cluster.NotifyAlive)
	if err != nil {
		return response.SmartError(err)
	}

	err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
		_, _, err := client.RawQuery(http.MethodPost, "/internal/identity-cache-refresh", nil, "")
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	s.Events.SendLifecycle("", lifecycle.CertificateUpdated.Event(cert.Fingerprint, request.CreateRequestor(r.Context()), nil))

	// Only emit when the certificate material actually changed; name,
	// restricted, or projects edits are not a credential change. The old
	// fingerprint is the event suffix so audit consumers can correlate the
	// event with the previous credential.
	if certChanged {
		ev := security.AuthnCertificateChange.WithSuffix(oldFingerprint).
			UserEvent(r.Context(), security.LevelInfo, "TLS client certificate changed")
		s.Events.SendSecurity(ev)
	}

	return response.EmptySyncResponse
}

func doCertificateUpdateUnprivileged(ctx context.Context, s *state.State, cert dbCluster.CertificateLegacy, certProjects []string, req api.CertificatePut) response.Response {
	requestor, err := request.GetRequestor(ctx)
	if err != nil {
		return response.SmartError(err)
	}

	// The caller may only update their own certificate.
	if requestor.Username != cert.Fingerprint {
		return response.Forbidden(nil)
	}

	// Ensure the user is not trying to change fields other than the certificate.
	// The certificate type has already been checked in doCertificateUpdate
	if cert.Restricted != req.Restricted || cert.Name != req.Name || len(certProjects) != len(req.Projects) {
		return response.Forbidden(errors.New("Only the certificate can be changed"))
	}

	for i := range certProjects {
		if certProjects[i] != req.Projects[i] {
			return response.Forbidden(errors.New("Only the certificate can be changed"))
		}
	}

	// Add supplied certificate.
	x509Cert, err := shared.ParseCert([]byte(req.Certificate))
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid certificate material: %w", err))
	}

	// Check validity.
	networkCert := s.Endpoints.NetworkCert()
	err = certificateValidate(networkCert, x509Cert)
	if err != nil {
		return response.BadRequest(err)
	}

	oldFingerprint := cert.Fingerprint
	newCertificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: x509Cert.Raw}))
	newFingerprint := shared.CertFingerprint(x509Cert)

	if newFingerprint != oldFingerprint {
		err = certificateValidateRemoval(ctx, s)
		if err != nil {
			return response.SmartError(err)
		}
	}

	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Re-read the record inside the transaction and apply the change to that fresh copy. The record passed in
		// was read in an earlier transaction, so an administrator could have changed the restricted flag, name or
		// projects in the meantime. Writing back the stale copy would silently revert that change and let a
		// restricted client escape its restriction, so the update must only touch the certificate material.
		current, err := dbCluster.GetCertificateLegacyByFingerprintPrefix(ctx, tx.Tx(), oldFingerprint)
		if err != nil {
			return err
		}

		// Reject the request if an administrator changed the restricted flag, name or projects since the record
		// was read, rather than reverting their change.
		currentProjects, err := dbCluster.GetCertificateLegacyProjects(ctx, tx.Tx(), &current.ID)
		if err != nil {
			return err
		}

		if current.Restricted != cert.Restricted || current.Name != cert.Name || !slices.Equal(currentProjects[current.ID], certProjects) {
			return api.StatusErrorf(http.StatusConflict, "Certificate was modified concurrently, please retry")
		}

		current.Certificate = newCertificate
		current.Fingerprint = newFingerprint

		return dbCluster.UpdateCertificateLegacy(ctx, tx.Tx(), *current)
	})
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed updating certificate: %w", err))
	}

	// Reload the identity cache before notifying other cluster members, so that a failed notification cannot
	// leave a replaced certificate trusted on this member.
	authConnRelease(ctx)
	s.UpdateIdentityCache()

	// Notify other cluster members to update their identity cache.
	notifier, err := cluster.NewNotifier(s, networkCert, s.ServerCert(), cluster.NotifyAlive)
	if err != nil {
		return response.SmartError(err)
	}

	err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
		_, _, err := client.RawQuery(http.MethodPost, "/internal/identity-cache-refresh", nil, "")
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	s.Events.SendLifecycle("", lifecycle.CertificateUpdated.Event(newFingerprint, request.CreateRequestor(ctx), nil))

	// Emit the same event as the privileged path so certificate replacements
	// are auditable regardless of who triggered them. The fingerprint changes
	// whenever the certificate material does, and the helpers above already
	// require Certificate to be supplied in the request, so the gate exists
	// purely as a safety net against accidental no-op updates.
	if newFingerprint != oldFingerprint {
		ev := security.AuthnCertificateChange.WithSuffix(oldFingerprint).
			UserEvent(ctx, security.LevelInfo, "TLS client certificate changed (self-update)")
		s.Events.SendSecurity(ev)
	}

	return response.EmptySyncResponse
}

// swagger:operation DELETE /1.0/certificates/{fingerprint} certificates certificate_delete
//
//	Delete the trusted certificate
//
//	Removes the certificate from the trust store.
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
func certificateDelete(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	fingerprint := r.PathValue("fingerprint")
	var certInfo *dbCluster.CertificateLegacy
	err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get current database record.
		var err error
		certInfo, err = dbCluster.GetCertificateLegacyByFingerprintPrefix(ctx, tx.Tx(), fingerprint)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Disallow deletion of server certificates.
	if certInfo.Type == certificate.TypeServer {
		return response.BadRequest(errors.New("Cannot delete a server certificate. Remove the cluster member instead"))
	}

	var userCanEditCertificate bool
	err = s.Authorizer.CheckPermission(r.Context(), entity.CertificateURL(certInfo.Fingerprint), auth.EntitlementCanDelete)
	if err != nil && !auth.IsDeniedError(err) {
		return response.SmartError(err)
	} else if err == nil {
		userCanEditCertificate = true
	}

	// Non-admins are able to delete only their own certificate.
	if !userCanEditCertificate {
		if r.TLS == nil {
			return response.Forbidden(errors.New("Cannot delete certificate"))
		}

		cert, err := shared.ParseCert([]byte(certInfo.Certificate))
		if err != nil {
			// This should not happen
			return response.InternalError(err)
		}

		trustedCerts := map[string]x509.Certificate{
			certInfo.Name: *cert,
		}

		peerCertificate, err := request.GetPeerCertificate(r)
		if err != nil {
			return response.Forbidden(errors.New("Certificate cannot be deleted"))
		}

		trusted, _ := util.CheckMutualTLS(*peerCertificate, trustedCerts)
		if !trusted {
			return response.Forbidden(errors.New("Certificate cannot be deleted"))
		}
	}

	err = certificateValidateRemoval(r.Context(), s)
	if err != nil {
		return response.SmartError(err)
	}

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Perform the delete with the expanded fingerprint.
		return dbCluster.DeleteCertificateLegacy(ctx, tx.Tx(), certInfo.Fingerprint)
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Reload the local cache immediately after the deletion is committed, independently of the peer notification
	// below. This refreshes the local identity cache and closes any connections authenticated with the removed
	// certificate even when notifying another cluster member fails.
	authConnRelease(r.Context())
	s.UpdateIdentityCache()

	// Notify other cluster members so that they update their identity cache.
	notifier, err := cluster.NewNotifier(s, s.Endpoints.NetworkCert(), s.ServerCert(), cluster.NotifyAlive)
	if err != nil {
		return response.SmartError(err)
	}

	err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
		_, _, err := client.RawQuery(http.MethodPost, "/internal/identity-cache-refresh", nil, "")
		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	s.Events.SendLifecycle("", lifecycle.CertificateDeleted.Event(fingerprint, request.CreateRequestor(r.Context()), nil))

	return response.EmptySyncResponse
}

func certificateValidate(networkCert *shared.CertInfo, cert *x509.Certificate) error {
	// Verify cert is valid.
	now := time.Now()
	if now.Before(cert.NotBefore) {
		return api.NewStatusError(http.StatusBadRequest, "The provided certificate is not valid yet")
	}

	if now.After(cert.NotAfter) {
		return api.NewStatusError(http.StatusBadRequest, "The provided certificate is expired")
	}

	if networkCert != nil && networkCert.CA() != nil {
		// If we are in CA mode, we only allow adding certificates that are signed by the CA.
		trusted, _, _ := util.CheckCASignature(*cert, networkCert)
		if !trusted {
			return api.NewStatusError(http.StatusForbidden, "The certificate is not trusted by the CA or has been revoked")
		}
	}

	if cert.PublicKeyAlgorithm == x509.RSA {
		pubKey, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok {
			return errors.New("Cannot validate the RSA certificate")
		}

		// Check that we're dealing with at least 2048bit (Size returns a value in bytes).
		if pubKey.Size()*8 < 2048 {
			return api.NewStatusError(http.StatusBadRequest, "RSA key is too weak (minimum of 2048bit)")
		}
	}

	return nil
}

// certificateValidateRemoval checks whether the caller may delete a TLS identity or certificate, or replace its
// certificate with another one. While core.trust_ca_certificates is enabled, a CA-signed certificate that is not in the
// trust store authenticates as an unrestricted PKI client, so removing one grants its holder admin access. That
// requires permission to edit the server configuration, the same permission that enables core.trust_ca_certificates.
func certificateValidateRemoval(ctx context.Context, s *state.State) error {
	if !s.GlobalConfig.TrustCACertificates() {
		return nil
	}

	err := s.Authorizer.CheckPermission(ctx, entity.ServerURL(), auth.EntitlementCanEdit)
	if auth.IsDeniedError(err) {
		return api.NewStatusError(http.StatusForbidden, "The certificate can only be deleted or replaced by a client that can edit the server configuration while core.trust_ca_certificates is enabled")
	}

	return err
}
