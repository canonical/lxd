package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Rican7/retry"
	"github.com/Rican7/retry/backoff"
	"github.com/Rican7/retry/strategy"
	dqliteClient "github.com/canonical/go-dqlite/v3/client"
	"github.com/canonical/go-dqlite/v3/driver"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/acme"
	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/auth/bearer"
	authDrivers "github.com/canonical/lxd/lxd/auth/drivers"
	"github.com/canonical/lxd/lxd/auth/oidc"
	"github.com/canonical/lxd/lxd/bgp"
	"github.com/canonical/lxd/lxd/cluster"
	clusterConfig "github.com/canonical/lxd/lxd/cluster/config"
	"github.com/canonical/lxd/lxd/config"
	"github.com/canonical/lxd/lxd/daemon"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	dbOIDC "github.com/canonical/lxd/lxd/db/oidc"
	"github.com/canonical/lxd/lxd/db/openfga"
	"github.com/canonical/lxd/lxd/db/warningtype"
	"github.com/canonical/lxd/lxd/dns"
	"github.com/canonical/lxd/lxd/endpoints"
	"github.com/canonical/lxd/lxd/events"
	"github.com/canonical/lxd/lxd/firewall"
	"github.com/canonical/lxd/lxd/fsmonitor"
	fsmonitorDrivers "github.com/canonical/lxd/lxd/fsmonitor/drivers"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/lxd/instance"
	instanceDrivers "github.com/canonical/lxd/lxd/instance/drivers"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/loki"
	"github.com/canonical/lxd/lxd/metrics"
	networkZone "github.com/canonical/lxd/lxd/network/zone"
	"github.com/canonical/lxd/lxd/node"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/request/security"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/lxd/seccomp"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/block"
	storageDrivers "github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/lxd/task"
	"github.com/canonical/lxd/lxd/ubuntupro"
	"github.com/canonical/lxd/lxd/ucred"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/lxd/warnings"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/version"
)

var crossOriginProtection = http.NewCrossOriginProtection()

// checkCrossOriginRequest rejects cross-origin unsafe HTTP requests.
// In addition to Go's http.CrossOriginProtection checks (Sec-Fetch-Site and Origin),
// it rejects Sec-Fetch-Site: none on unsafe methods and browser requests that omit
// both Sec-Fetch-Site and Origin, because legitimate browser API calls from LXD-UI
// always send Sec-Fetch-Site: same-origin and/or a matching Origin header.
func checkCrossOriginRequest(r *http.Request) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}

	secFetchSite := r.Header.Get("Sec-Fetch-Site")
	if secFetchSite != "" && secFetchSite != "same-origin" {
		return errors.New("Forbidden Sec-Fetch-Site header value")
	}

	if secFetchSite == "" && r.Header.Get("Origin") == "" && isBrowserClient(r) {
		return errors.New("Forbidden Sec-Fetch-Site header value")
	}

	return crossOriginProtection.Check(r)
}

// A Daemon can respond to requests from a shared client.
type Daemon struct {
	identityCache *identity.Cache
	authConns     *authConnTracker
	os            *sys.OS
	db            *db.DB
	firewall      firewall.Firewall
	bgp           *bgp.Server
	dns           *dns.Server

	// operationAccess cancels the operations whose requestor no longer has access.
	operationAccess *operationAccessRevoker

	// Event servers
	devLXDEvents     *events.DevLXDServer
	events           *events.Server
	internalListener *events.InternalListener

	// Tasks registry for long-running background tasks
	// Keep clustering tasks separate as they cause a lot of CPU wakeups
	tasks        *task.Group
	clusterTasks *task.Group

	// Indexes of tasks that need to be reset when their execution interval changes
	taskPruneImages      *task.Task
	taskClusterHeartbeat *task.Task

	// Stores startup time of daemon
	startTime time.Time

	// Whether daemon was started by systemd socket activation.
	systemdSocketActivated bool

	config    *DaemonConfig
	endpoints *endpoints.Endpoints
	gateway   *cluster.Gateway
	seccomp   *seccomp.Server

	proxy func(req *http.Request) (*url.URL, error)

	oidcVerifier atomic.Pointer[oidc.Verifier]

	// Stores last heartbeat node information to detect node changes.
	lastNodeList *cluster.APIHeartbeat

	// Serialize changes to cluster membership (joins, leaves, role
	// changes).
	clusterMembershipMutex sync.RWMutex

	serverCert    func() *shared.CertInfo
	serverCertInt *shared.CertInfo // Do not use this directly, use servertCert func.

	// Status control.
	startStopLock    sync.Mutex       // Prevent concurrent starts and stops.
	setupChan        chan struct{}    // Closed when basic Daemon setup is completed
	waitReady        cancel.Canceller // Cancelled when LXD is fully ready
	waitNetworkReady cancel.Canceller // Closed when all networks are ready.
	waitStorageReady cancel.Canceller // Closed when all storage pools are ready.
	shutdownCtx      cancel.Canceller // Cancelled when shutdown starts.
	shutdownDoneCh   chan error       // Receives the result of the d.Stop() function and tells LXD to end.

	// Running instances selected for shutdown by this daemon.
	hostShutdownInstances sync.Map

	// Device monitor for watching filesystem events
	devmonitor fsmonitor.FSMonitor

	// Keep track of skews.
	timeSkew bool

	// Configuration.
	globalConfig   *clusterConfig.Config
	localConfig    *node.Config
	globalConfigMu sync.Mutex

	// Cluster.
	serverName      string
	serverClustered bool

	lokiClient *loki.Client

	// HTTP-01 challenge provider for ACME
	http01Provider acme.HTTP01Provider

	// Authorization.
	authorizer auth.Authorizer

	// Syslog listener cancel function.
	syslogSocketCancel context.CancelFunc

	// Ubuntu Pro settings
	ubuntuPro *ubuntupro.Client

	// internalSecrets holds the current in-memory value of the secrets
	internalSecrets   dbCluster.AuthSecrets
	internalSecretsMu sync.Mutex

	// identityCacheMu serializes identity cache refreshes, so that a refresh that read the database earlier
	// cannot replace the result of one that read it later.
	identityCacheMu sync.Mutex
}

// DaemonConfig holds configuration values for Daemon.
type DaemonConfig struct {
	Group              string        // Group name the local unix socket should be chown'ed to
	Trace              []string      // List of sub-systems to trace
	RaftLatency        float64       // Coarse grain measure of the cluster latency
	DqliteSetupTimeout time.Duration // How long to wait for the cluster database to be up
}

// newDaemon returns a new Daemon object with the given configuration.
func newDaemon(config *DaemonConfig, os *sys.OS) *Daemon {
	shutdownCtx := cancel.New()

	d := &Daemon{
		identityCache:    &identity.Cache{},
		authConns:        newAuthConnTracker(),
		config:           config,
		tasks:            task.NewGroup(),
		clusterTasks:     task.NewGroup(),
		db:               &db.DB{},
		http01Provider:   acme.NewHTTP01Provider(),
		os:               os,
		setupChan:        make(chan struct{}),
		waitReady:        cancel.New(),
		waitNetworkReady: cancel.New(),
		waitStorageReady: cancel.New(),
		shutdownCtx:      shutdownCtx,
		shutdownDoneCh:   make(chan error),
	}

	d.serverCert = func() *shared.CertInfo { return d.serverCertInt }
	d.operationAccess = newOperationAccessRevoker(d)

	return d
}

// defaultDaemonConfig returns a DaemonConfig object with default values.
func defaultDaemonConfig() *DaemonConfig {
	return &DaemonConfig{
		RaftLatency:        3.0,
		DqliteSetupTimeout: 36 * time.Hour, // Account for snap refresh lag
	}
}

// defaultDaemon returns a new, un-initialized Daemon object with default values.
func defaultDaemon() *Daemon {
	config := defaultDaemonConfig()
	os := sys.DefaultOS()
	return newDaemon(config, os)
}

// APIEndpoint represents a URL in our API.
type APIEndpoint struct {
	Path        string      // Path pattern for this endpoint.
	MetricsType entity.Type // Main entity type related to this endpoint. Used by the API metrics.
	Get         APIEndpointAction
	Head        APIEndpointAction
	Put         APIEndpointAction
	Post        APIEndpointAction
	Delete      APIEndpointAction
	Patch       APIEndpointAction

	// ProjectSpecific indicates that the endpoint manages project specific resources.
	// This is used for global authorization checks.
	ProjectSpecific bool

	// EndpointResolver optionally resolves this endpoint to a more specific sub-endpoint based on the
	// request path. This is used when multiple logical endpoints share a single ServeMux pattern to avoid
	// pattern conflicts (e.g. images/aliases/{name...} vs images/{fingerprint}/export). When set, createCmd
	// dispatches to the resolved endpoint's action handlers instead of this endpoint's own actions.
	EndpointResolver func(r *http.Request) *APIEndpoint
}

// APIEndpointAction represents an action on an API endpoint.
type APIEndpointAction struct {
	Handler         func(d *Daemon, r *http.Request) response.Response
	AccessHandler   func(d *Daemon, r *http.Request) response.Response
	AllowUntrusted  bool
	AllProjectsMode allProjectsMode
	ContentTypes    []string // Client content types to allow.
}

// requestSizeLimit is the maximum size of an API request body for endpoints that do not stream it to disk.
// It bounds the memory the daemon allocates for a single request body. The limit leaves room for an exec
// request, whose body carries the command and environment of the process up to the execve limits.
const requestSizeLimit = 8 * 1024 * 1024

// limitRequestBody caps the request body at requestSizeLimit, unless the endpoint streams the request body
// to disk for its content type.
func limitRequestBody(w http.ResponseWriter, r *http.Request, allowedContentTypes []string) {
	contentType := r.Header.Get("Content-Type")

	// Exempt the content types whose handlers stream the body to disk, comparing a lowercased,
	// parameter-stripped media type so a header with a charset or a multipart boundary is still exempt.
	// Handlers that also decode JSON bound that decode, so an exempt body that reaches a JSON decoder
	// is still limited.
	mediaType := strings.ToLower(shared.SplitNTrimSpace(contentType, ";", 2, false)[0])
	streamsToDisk := mediaType == "application/octet-stream" || mediaType == "multipart/form-data"
	if streamsToDisk && slices.Contains(allowedContentTypes, mediaType) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, requestSizeLimit)
}

// allProjectsMode dictates how the all-projects query parameter is handled if present.
type allProjectsMode uint8

const (
	// allProjectsModeNotSupported is the default (zero) value.
	allProjectsModeNotSupported allProjectsMode = iota

	// allProjectsModeDisallowRestrictedTLSClients is used to prevent restricted TLS clients from querying resources
	// across all projects. This is to maintain legacy behaviour and can be removed when restricted TLS clients are removed.
	allProjectsModeDisallowRestrictedTLSClients

	// allProjectsModeAllowAll allows all (authenticated) callers to use the all projects query parameter.
	allProjectsModeAllowAll
)

// allowAuthenticated is an AccessHandler which allows only authenticated requests. This should be used in conjunction
// with further access control within the handler (e.g. to filter resources the user is able to view/edit).
func allowAuthenticated(_ *Daemon, r *http.Request) response.Response {
	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	if requestor.IsTrusted() {
		return response.EmptySyncResponse
	}

	return response.Forbidden(nil)
}

// allowPermission is a wrapper to check access against a given object, an object being an image, instance, network, etc.
// Mux vars should be passed in so that the object we are checking can be created. For example, a certificate object requires
// a fingerprint, the mux var for certificate fingerprints is "fingerprint", so that string should be passed in.
// Mux vars should always be passed in with the same order they appear in the API route.
func allowPermission(entityType entity.Type, entitlement auth.Entitlement, muxVars ...string) func(d *Daemon, r *http.Request) response.Response {
	return func(d *Daemon, r *http.Request) response.Response {
		s := d.State()
		var err error
		var entityURL *api.URL
		if entityType == entity.TypeServer {
			// For server permission checks, skip mux var logic.
			entityURL = entity.ServerURL()
		} else if entityType == entity.TypeProject && len(muxVars) == 0 {
			// If we're checking project permissions on a non-project endpoint (e.g. `can_create_instances` on POST /1.0/instances)
			// we get the project name from the query parameter.
			// If we're checking project permissions on a project endpoint, we expect to get the project name from its path variable
			// in the next else block.
			entityURL = entity.ProjectURL(request.ProjectParam(r))
		} else {
			muxValues := make([]string, 0, len(muxVars))
			for _, muxVar := range muxVars {
				muxValue := r.PathValue(muxVar)
				if muxValue == "" {
					return response.InternalError(fmt.Errorf("Failed performing permission check: Path argument label %q not found in request URL %q", muxVar, r.URL))
				}

				muxValues = append(muxValues, muxValue)
			}

			entityURL, err = entityType.URL(request.QueryParam(r, "project"), request.QueryParam(r, "target"), muxValues...)
			if err != nil {
				return response.InternalError(fmt.Errorf("Failed performing permission check: %w", err))
			}
		}

		// Validate whether the user has the needed permission
		err = checkRequestPermission(s, r, entityURL, entitlement)
		if err != nil {
			return response.SmartError(err)
		}

		return response.EmptySyncResponse
	}
}

// checkRequestPermission checks that the caller of the request has the entitlement on the entity. On success, it adds
// the check to the checks of the request, so that the operations that the request starts can check them again.
func checkRequestPermission(s *state.State, r *http.Request, entityURL *api.URL, entitlement auth.Entitlement) error {
	err := s.Authorizer.CheckPermission(r.Context(), entityURL, entitlement)
	if err != nil {
		return err
	}

	checks, _ := request.GetContextValue[[]auth.AccessCheck](r.Context(), request.CtxAccessChecks)
	checks = append(slices.Clone(checks), auth.AccessCheck{EntityURL: entityURL, Entitlement: entitlement})
	request.SetContextValue(r, request.CtxAccessChecks, checks)

	return nil
}

// reportEntitlements takes a map of entity URLs to EntitlementReporters (in practice, API types that implement the ReportEntitlements method), and
// reports the entitlements that the caller has on each entity URL to the corresponding EntitlementReporter.
func reportEntitlements(ctx context.Context, authorizer auth.Authorizer, entityType entity.Type, requestedEntitlements []auth.Entitlement, entityURLToEntitlementReporter map[*api.URL]auth.EntitlementReporter) error {
	// Nothing to do
	if len(entityURLToEntitlementReporter) == 0 {
		return nil
	}

	requestor, err := request.GetRequestor(ctx)
	if err != nil {
		return err
	}

	// No fine-grained identities are global admins. Check this first in case the caller is using e.g. the unix socket.
	if requestor.IsAdmin() {
		return api.NewStatusError(http.StatusBadRequest, "Cannot report entitlements for identities that do not use fine-grained authorization")
	}

	// Any other requestor should have an identity type present.
	identityType, err := requestor.CallerIdentityType()
	if err != nil {
		return err
	}

	// Check the identity type is fine-grained (it could be a restricted client certificate).
	if !identityType.IsFineGrained() {
		return api.NewStatusError(http.StatusBadRequest, "Cannot report entitlements for identities that do not use fine-grained authorization")
	}

	// In the case where we have only one entity URL, we'll use the authorizer's CheckPermission method
	// whereas if we have multiple entity URLs, we'll use the authorizer's GetPermissionChecker method that
	// is more efficient for returning entitlements for a batch of entities.
	if len(entityURLToEntitlementReporter) == 1 {
		for u, r := range entityURLToEntitlementReporter {
			entitlements := make([]string, 0, len(requestedEntitlements))
			for _, entitlement := range requestedEntitlements {
				err = authorizer.CheckPermission(ctx, u, entitlement)
				if err != nil {
					if auth.IsDeniedError(err) {
						continue
					}

					return fmt.Errorf("Failed checking entitlement %q for entity URL %q: %w", entitlement, u, err)
				}

				entitlements = append(entitlements, string(entitlement))
			}

			r.ReportEntitlements(entitlements)
		}

		return nil
	}

	checkersByEntitlement := make(map[auth.Entitlement]auth.PermissionChecker)
	for _, entitlement := range requestedEntitlements {
		checker, err := authorizer.GetPermissionChecker(ctx, entitlement, entityType)
		if err != nil {
			return fmt.Errorf("Failed getting a permission checker for entitlement %q and for entity type %q: %w", entitlement, entityType, err)
		}

		checkersByEntitlement[entitlement] = checker
	}

	for u, reporter := range entityURLToEntitlementReporter {
		entitlements := make([]string, 0, len(requestedEntitlements))
		for entitlement, checker := range checkersByEntitlement {
			if checker(u) {
				entitlements = append(entitlements, string(entitlement))
			}
		}

		reporter.ReportEntitlements(entitlements)
	}

	return nil
}

// extractEntitlementsFromQuery extracts the entitlements from the query string of the request.
func extractEntitlementsFromQuery(r *http.Request, entityType entity.Type, allowRecursion bool) ([]auth.Entitlement, error) {
	rawEntitlements := request.QueryParam(r, "with-access-entitlements")
	if rawEntitlements == "" {
		return nil, nil
	}

	allowedEntitlements := auth.EntityTypeToEntitlements[entityType]
	entitlements := strings.Split(rawEntitlements, ",")
	validEntitlements := make([]auth.Entitlement, 0, len(entitlements))
	for _, e := range entitlements {
		if !slices.Contains(allowedEntitlements, auth.Entitlement(e)) {
			return nil, api.StatusErrorf(http.StatusBadRequest, "Requested entitlement %q is not valid for entity type %q", e, entityType)
		}

		validEntitlements = append(validEntitlements, auth.Entitlement(e))
	}

	// Entitlements can only be requested when recursion is enabled for a request returning multiple entities (this function call uses `allowRecursion=true`).
	// If the request is meant to return a single entity, the entitlements can be requested regardless of the recursion setting (in this case, the function is called with `allowRecursion=false`).
	recursion, _ := util.IsRecursionRequest(r)
	if len(validEntitlements) > 0 && (recursion == 0 && allowRecursion) {
		return nil, errors.New("Entitlements can only be requested when recursion is enabled")
	}

	return validEntitlements, nil
}

// Authenticate validates an incoming http Request
// It will check over what protocol it came, what type of request it is and
// will validate the TLS certificate or OIDC token.
//
// This does not perform authorization, only validates authentication.
// Returns whether trusted or not, the username (or certificate fingerprint) of the trusted client, and the type of
// client that has been authenticated (cluster, unix, oidc or tls).
//
// allowUntrusted is the AllowUntrusted flag of the endpoint action being
// dispatched. It gates emission of authn_login_fail: the event is raised
// only when no auth method recognised the caller and the endpoint required
// authentication. Errors returned from this function never trigger the
// event because they may originate from a server-side fault (e.g. an
// unreachable IdP).
func (d *Daemon) Authenticate(w http.ResponseWriter, r *http.Request, oidcVerifier *oidc.Verifier, allowUntrusted bool) (*request.RequestorArgs, error) {
	peerCertificate, err := request.GetPeerCertificate(r)
	if err != nil && errors.Is(err, request.ErrNoTLS) {
		// For a socket, the server is listening on a file, but the client does not have an address.
		// Since there is no address, the kernel uses an unnamed unix socket address.
		// An unnamed or abstract Unix socket address is rendered as '@'.
		// Without TLS, we only accept unix socket access.
		if r.RemoteAddr != "@" {
			return nil, errors.New("Bad/missing TLS on network query")
		}

		// Get user credentials from the connection.
		// This is only to populate the username.
		// The caller already has permission by way of file permissions on the socket.
		cred, err := ucred.GetCredFromContext(r.Context())
		if err != nil {
			return nil, err
		}

		uid := strconv.FormatUint(uint64(cred.Uid), 10)
		username := "uid=" + uid

		u, err := user.LookupId(uid)
		if err == nil {
			username = u.Username
		}

		return &request.RequestorArgs{
			Trusted:  true,
			Username: username,
			Protocol: request.ProtocolUnix,
		}, nil
	}

	d.globalConfigMu.Lock()
	trustCACertificates := d.globalConfig.TrustCACertificates()
	clusterUUID := d.globalConfig.ClusterUUID()
	d.globalConfigMu.Unlock()

	// If client sent a peer certificate, check mTLS and CA.
	if peerCertificate != nil {
		requestor, err := authenticateTLS(peerCertificate, r.URL.Path, d.endpoints.NetworkCert(), trustCACertificates, d.identityCache)
		if err != nil {
			return nil, err
		} else if requestor != nil {
			return requestor, nil
		}
	}

	// Check if the caller has a bearer token.
	isBearerRequest, tokenLocation, token, subject := bearer.IsAPIRequest(r, clusterUUID)
	if isBearerRequest {
		if tokenLocation == auth.TokenLocationQuery {
			// Query token parameters are only valid for browser requests to the root URL.
			// The root URL handler validates the token and sets it as a session cookie.
			if r.URL.Path == "/" && isBrowserClient(r) {
				return &request.RequestorArgs{Trusted: false}, nil
			}

			return nil, api.StatusErrorf(http.StatusForbidden, "Token query parameter usage is not allowed for the /1.0 API")
		}

		bearerRequestor, err := bearer.Authenticate(r.Context(), subject, token, tokenLocation, d.identityCache, d.events.SendSecurity)
		if err != nil {
			return nil, fmt.Errorf("Failed verifying bearer token: %w", err)
		}

		// We successfully authenticated the user via bearer token.
		// The bearerRequestor contains the identity info (username, protocol=bearer).
		return bearerRequestor, nil
	}

	// Lastly, check OIDC authentication using the verifier.
	if oidcVerifier != nil && oidcVerifier.IsRequest(r) {
		result, err := oidcVerifier.Auth(w, r)
		if err != nil {
			return nil, fmt.Errorf("Failed OIDC Authentication: %w", err)
		}

		return &request.RequestorArgs{
			Trusted:  true,
			Username: result.Email,
			Protocol: api.AuthenticationMethodOIDC,
		}, nil
	}

	// Peer presented a client certificate but no auth method recognised the
	// caller. Emit only when the endpoint requires authentication; anonymous
	// requests (no peer cert, no bearer, no OIDC header) also reach this
	// point and intentionally do not emit.
	if !allowUntrusted && peerCertificate != nil {
		loginFail := security.AuthnLoginFail.WithSuffix(string(api.AuthenticationMethodTLS)).
			UserEvent(r.Context(), security.LevelWarning, "TLS authentication failure")
		d.events.SendSecurity(loginFail)
	}

	return &request.RequestorArgs{Trusted: false}, nil
}

// authenticateTLS checks a client certificate against the trust store in identityCache and, if trustCACertificates is
// true, against the CA of networkCert. It returns nil if the certificate does not authenticate the caller.
// The path is the request URL path, because metrics certificates are only accepted on metrics API routes.
func authenticateTLS(peerCertificate *x509.Certificate, path string, networkCert *shared.CertInfo, trustCACertificates bool, identityCache *identity.Cache) (*request.RequestorArgs, error) {
	peerCertificateFingerprint := shared.CertFingerprint(peerCertificate)

	// Anonymous function to call for each certificate type and it's associated protocol.
	authTLS := func(protocol string, certGetter func(...string) map[string]x509.Certificate) (*request.RequestorArgs, error) {
		// Did the client send any certificates we recognise?
		matchedCerts := certGetter(peerCertificateFingerprint)
		if len(matchedCerts) == 0 {
			// If not, they are not authenticated, but there is no error.
			return nil, nil
		} else if len(matchedCerts) > 1 {
			// If they matched more than one, we don't know who to authenticate the caller as, so return an error.
			return nil, api.StatusErrorf(http.StatusBadRequest, "Client sent too many credentials")
		}

		// Get the recognised fingerprint (there is only one).
		var matchedFingerprint string
		for k := range matchedCerts {
			matchedFingerprint = k
		}

		// We've recognised the fingerprint of the caller certificate, but now we need to perform a full mTLS check.
		trusted, _ := util.CheckMutualTLS(*peerCertificate, matchedCerts)
		if trusted {
			// If there is a server.ca file, then all client certificates must be signed by it.
			// This does not apply to server certificates.
			if protocol != request.ProtocolCluster && networkCert.CA() != nil {
				trusted, _, _ = util.CheckCASignature(*peerCertificate, networkCert)
				if !trusted {
					return nil, nil
				}
			}

			// Get expiration date of the matched certificate.
			certExpiresAt := peerCertificate.NotAfter.UTC()

			return &request.RequestorArgs{
				Trusted:   trusted,
				Protocol:  protocol,
				Username:  matchedFingerprint,
				ExpiresAt: &certExpiresAt,
			}, nil
		}

		return nil, nil
	}

	// Check server certificates.
	requestor, err := authTLS(request.ProtocolCluster, identityCache.GetServerCertificates)
	if err != nil {
		return nil, err
	} else if requestor != nil {
		return requestor, nil
	}

	// Check client certificates.
	requestor, err = authTLS(api.AuthenticationMethodTLS, identityCache.GetClientCertificates)
	if err != nil {
		return nil, err
	} else if requestor != nil {
		return requestor, nil
	}

	// Only check metrics certificates if it is a metrics API route.
	if strings.HasPrefix(path, "/1.0/metrics") {
		requestor, err = authTLS(api.AuthenticationMethodTLS, identityCache.GetMetricsCertificates)
		if err != nil {
			return nil, err
		} else if requestor != nil {
			return requestor, nil
		}
	}

	// Lastly, check if core.trust_ca_certificates is true. If so, allow all CA signed certificates without checking
	// mTLS.
	if networkCert.CA() != nil && trustCACertificates {
		trusted, _, _ := util.CheckCASignature(*peerCertificate, networkCert)

		// A CA-signed certificate is only treated as an unrestricted PKI client when its public key is not
		// already enrolled in the trust store. Otherwise a restricted or metrics-only client could escape its
		// trust store entry by presenting a re-encoded certificate (same key, new fingerprint) or by reaching
		// a non-metrics route. Such a certificate is not trusted here and must authenticate through its trust
		// store entry.
		if trusted && !identityCache.HasClientOrMetricsCertWithKey(peerCertificate.RawSubjectPublicKeyInfo) {
			return &request.RequestorArgs{
				Trusted:  true,
				Username: peerCertificateFingerprint,
				Protocol: request.ProtocolPKI,
			}, nil
		}
	}

	return nil, nil
}

// getCoreAuthSecrets gets a copy of the current, cluster-wide secrets. The approach can be summarized as follows:
// 1. Check if the current in-memory value is valid. If valid, return a copy.
// 2. Check if the current in-database value is valid. If valid, replace in-memory value and return a copy.
// 3. Rotate the in-database value within the transaction, then replace in-memory value and return a copy.
// Steps 2 and 3 must happen within the same transaction so that database locking enforces consistency across the
// cluster. Everything is performed with a lock on the in-memory value. Note that this approach assumes that the UTC
// time is synchronized across all cluster members, as this is used for validity checking.
func (d *Daemon) getCoreAuthSecrets(ctx context.Context) (dbCluster.AuthSecrets, error) {
	// Obtain a lock.
	d.internalSecretsMu.Lock()
	defer d.internalSecretsMu.Unlock()

	// Get the expiry.
	d.globalConfigMu.Lock()
	expiry := d.globalConfig.AuthSecretExpiry()
	d.globalConfigMu.Unlock()

	// Check if the current in-memory secrets are valid.
	err := d.internalSecrets.Validate(expiry)
	if err == nil {
		// If valid, return a copy.
		return slices.Clone(d.internalSecrets), nil
	}

	// Otherwise, start a transaction.
	err = d.db.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the secrets.
		secrets, err := dbCluster.GetCoreAuthSecrets(ctx, tx.Tx())
		if err != nil {
			return err
		}

		// Check if the secrets are valid (if no secrets were found, then they are not valid).
		err = secrets.Validate(expiry)
		if err == nil {
			// If valid, set internal secrets to the value defined in the database and exit transaction.
			d.internalSecrets = secrets
			return nil
		}

		// Rotate the secrets. If there were none, this will add the first value.
		rotatedSecrets, err := secrets.Rotate(ctx, tx.Tx())
		if err != nil {
			return err
		}

		// Set internal secrets to the new value and exit transaction.
		d.internalSecrets = rotatedSecrets
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Above transaction set the internal secrets to a new valid value. Return a copy.
	return slices.Clone(d.internalSecrets), nil
}

// State creates a new State instance linked to our internal db and os.
func (d *Daemon) State() *state.State {
	// If the daemon is shutting down, the context will be cancelled.
	// This information will be available throughout the code, and can be used to prevent new
	// operations from starting during shutdown.

	// Build a list of instance types.
	drivers := instanceDrivers.DriverStatuses()
	instanceTypes := make(map[instancetype.Type]error, len(drivers))
	for driverType, driver := range drivers {
		instanceTypes[driverType] = driver.Info.Error
	}

	d.globalConfigMu.Lock()
	globalConfig := d.globalConfig
	localConfig := d.localConfig
	d.globalConfigMu.Unlock()

	s := &state.State{
		ShutdownCtx:         d.shutdownCtx,
		DB:                  d.db,
		BGP:                 d.bgp,
		DNS:                 d.dns,
		OS:                  d.os,
		Endpoints:           d.endpoints,
		Events:              d.events,
		DevlxdEvents:        d.devLXDEvents,
		Firewall:            d.firewall,
		Proxy:               d.proxy,
		ServerCert:          d.serverCert,
		UpdateIdentityCache: func() { updateIdentityCache(d) },
		IdentityCache:       d.identityCache,
		InstanceTypes:       instanceTypes,
		DevMonitor:          d.devmonitor,
		GlobalConfig:        globalConfig,
		LocalConfig:         localConfig,
		ServerName:          d.serverName,
		ServerClustered:     d.serverClustered,
		StartTime:           d.startTime,
		Authorizer:          d.authorizer,
		UbuntuPro:           d.ubuntuPro,
		NetworkReady:        d.waitNetworkReady,
		StorageReady:        d.waitStorageReady,
		CoreAuthSecrets:     d.getCoreAuthSecrets,
	}

	s.InstanceStoppingForHostShutdown = d.instanceStoppingForHostShutdown

	s.LeaderInfo = func() (*state.LeaderInfo, error) {
		if !s.ServerClustered {
			return &state.LeaderInfo{
				Clustered: false,
				Leader:    true,
				Address:   "",
			}, nil
		}

		localClusterAddress := s.LocalConfig.ClusterAddress()
		leaderAddress, err := d.gateway.LeaderAddress()
		if err != nil {
			return nil, fmt.Errorf("Failed getting the address of the cluster leader: %w", err)
		}

		return &state.LeaderInfo{
			Clustered: true,
			Leader:    localClusterAddress == leaderAddress,
			Address:   leaderAddress,
		}, nil
	}

	s.ImagesStoragePath = func(projectName string) string {
		return daemonStoragePath(s.LocalConfig.StorageImagesVolume(projectName), config.DaemonStorageTypeImages)
	}

	s.BackupsStoragePath = func(projectName string) string {
		return daemonStoragePath(s.LocalConfig.StorageBackupsVolume(projectName), config.DaemonStorageTypeBackups)
	}

	return s
}

// createCmd creates API handlers for the provided endpoint including some useful behavior,
// such as appropriate authentication, authorization and checking server availability.
//
// The created handler also keeps track of handled requests for the API metrics
// for the main API endpoints.
func (d *Daemon) createCmd(restAPI *http.ServeMux, version string, c APIEndpoint) {
	var uri string
	if c.Path == "" {
		uri = "/" + version
	} else if version != "" {
		uri = "/" + version + "/" + c.Path
	} else {
		uri = "/" + c.Path
	}

	// Define a function to track the request for the API metrics if this is a main API endpoint (version 1.0).
	// This is used in the handler below.
	metricsTrackRequestIfNeeded := func(version string, r *http.Request, entityType entity.Type) {
		if version == "1.0" {
			metrics.TrackStartedRequest(r, entityType)
		}
	}

	restAPI.HandleFunc(uri, func(w http.ResponseWriter, r *http.Request) {
		// Resolve endpoint first if there is an EndpointResolver.
		// This ensures that any 404 responses can be generated early in the request handling process.
		endpoint := c
		if c.EndpointResolver != nil {
			resolved := c.EndpointResolver(r)
			if resolved == nil {
				metricsTrackRequestIfNeeded(version, r, c.MetricsType)

				// Resolver returned nil, meaning no matching sub-endpoint was found.
				// Return 404 Not Found rather than falling through to a 501.
				_ = response.NotFound(nil).Render(w, r)
				return
			}

			endpoint = *resolved
		}

		// Only endpoints from the main API (version 1.0) should be counted for the metrics.
		// This prevents internal endpoints from being included as well.
		metricsTrackRequestIfNeeded(version, r, endpoint.MetricsType)

		// Initialise the security audit context once per request so any
		// downstream auth path can emit security events without each call
		// site having to remember to populate the OWASP base fields.
		security.InitRequestAuditInfo(r)

		w.Header().Set("Content-Type", "application/json")

		if r.RemoteAddr != "@" || version != "internal" {
			// Block public API requests until we're done with basic
			// initialization tasks, such setting up the cluster database.
			select {
			case <-d.setupChan:
			default:
				response := response.Unavailable(errors.New("LXD daemon setup in progress"))
				_ = response.Render(w, r)
				return
			}
		}

		// Resolve the endpoint action up front so authentication knows
		// whether the endpoint requires authentication. This drives whether
		// authn_login_fail is emitted on a fallthrough (no auth method
		// recognised the caller).
		var endpointAction APIEndpointAction
		switch r.Method {
		case http.MethodGet:
			endpointAction = endpoint.Get
		case http.MethodHead:
			endpointAction = endpoint.Head
		case http.MethodPut:
			endpointAction = endpoint.Put
		case http.MethodPost:
			endpointAction = endpoint.Post
		case http.MethodDelete:
			endpointAction = endpoint.Delete
		case http.MethodPatch:
			endpointAction = endpoint.Patch
		default:
			_ = response.NotFound(fmt.Errorf("Method %q not found", r.Method)).Render(w, r)
			return
		}

		if endpointAction.Handler == nil {
			_ = response.NotImplemented(nil).Render(w, r)
			return
		}

		// Limit the request body size for endpoints that do not accept large uploads.
		limitRequestBody(w, r, endpointAction.ContentTypes)

		// Authentication
		oidcVerifier := d.oidcVerifier.Load()
		requestor, err := d.Authenticate(w, r, oidcVerifier, endpointAction.AllowUntrusted)
		if err != nil {
			_, ok := errors.AsType[oidc.AuthError](err)
			if ok {
				// Ensure the OIDC headers are set if needed.
				if oidcVerifier != nil {
					_ = oidcVerifier.WriteHeaders(w)
				}

				// Return 401 Unauthorized error. This indicates to the client that it needs to use the
				// headers we've set above to get an access token and try again.
				_ = response.Unauthorized(err).Render(w, r)
				return
			}

			_ = response.Forbidden(err).Render(w, r)
			return
		}

		// Initialise the request info.
		err = request.SetRequestor(r, d.requestorHook, *requestor)
		if err != nil {
			_ = response.SmartError(err).Render(w, r)
			return
		}

		// Reject internal queries to remote, non-cluster, clients
		if version == "internal" && !slices.Contains([]string{request.ProtocolUnix, request.ProtocolCluster}, requestor.Protocol) {
			// Except for the initial cluster accept request (done over trusted TLS)
			if !requestor.Trusted || c.Path != "cluster/accept" || requestor.Protocol != api.AuthenticationMethodTLS {
				logger.Warn("Rejecting remote internal API request", logger.Ctx{"ip": r.RemoteAddr})
				_ = response.Forbidden(nil).Render(w, r)
				return
			}
		}

		logCtx := logger.Ctx{"method": r.Method, "url": r.URL.RequestURI(), "ip": r.RemoteAddr, "protocol": requestor.Protocol}
		if requestor.Protocol == request.ProtocolCluster {
			logCtx["fingerprint"] = requestor.Username
		} else {
			logCtx["username"] = requestor.Username
		}

		untrustedOk := (r.Method == "GET" && endpoint.Get.AllowUntrusted) || (r.Method == "POST" && endpoint.Post.AllowUntrusted)
		if requestor.Trusted {
			logger.Debug("Handling API request", logCtx)
		} else if untrustedOk && r.Header.Get("X-LXD-authenticated") == "" {
			logger.Debug("Allowing untrusted "+r.Method, logger.Ctx{"url": r.URL.RequestURI(), "ip": r.RemoteAddr})
		} else {
			if oidcVerifier != nil {
				_ = oidcVerifier.WriteHeaders(w)
			}

			logger.Warn("Rejecting request from untrusted client", logger.Ctx{"ip": r.RemoteAddr})
			_ = response.Forbidden(nil).Render(w, r)
			return
		}

		// Set OpenFGA cache in request context.
		request.SetContextValue(r, request.CtxOpenFGARequestCache, &openfga.RequestCache{})

		// The access check only runs before the handler reads the request body and writes the response. If the caller
		// authenticated with a TLS certificate, close the connection when that certificate no longer authenticates the
		// caller, so that a removed or revoked client cannot keep sending a body or receiving a response.
		authConnTrusted := d.authConnCheck(r)
		if authConnTrusted != nil {
			conn, ok := r.Context().Value(request.CtxConn).(net.Conn)
			if ok {
				unregister := d.authConns.add(func() { _ = conn.Close() }, authConnTrusted)
				defer unregister()

				request.SetContextValue(r, request.CtxAuthConnUnregister, unregister)
			}
		}

		// Dump full request JSON when in debug mode
		if daemon.Debug && r.Method != "GET" && util.IsJSONRequest(r) {
			newBody := &bytes.Buffer{}
			captured := &bytes.Buffer{}
			multiW := io.MultiWriter(newBody, captured)
			_, err := io.Copy(multiW, r.Body)
			if err != nil {
				_ = response.SmartError(err).Render(w, r)
				return
			}

			r.Body = shared.BytesReadCloser{Buf: newBody}
			util.DebugJSON("API Request", captured, logger.AddContext(logCtx))
		}

		// Actually process the request
		var resp response.Response

		// Return Unavailable Error (503) if daemon is shutting down.
		// There are some exceptions:
		// - internal calls, e.g. lxd shutdown
		// - events endpoint as this is accessed when running `lxd shutdown`
		// - /1.0 endpoint
		// - /1.0/operations endpoints
		// - GET queries
		allowedDuringShutdown := func() bool {
			if version == "internal" {
				return true
			}

			if c.Path == "" || c.Path == "events" || c.Path == "operations" || strings.HasPrefix(c.Path, "operations/") {
				return true
			}

			if r.Method == "GET" {
				return true
			}

			return false
		}

		if d.shutdownCtx.Err() == context.Canceled && !allowedDuringShutdown() {
			_ = response.Unavailable(errors.New("LXD is shutting down")).Render(w, r)
			return
		}

		resp = handleRequest(d, r, endpointAction, endpoint.ProjectSpecific)

		// Handle errors
		err = resp.Render(w, r)
		if err != nil {
			writeErr := response.SmartError(err).Render(w, r)
			if writeErr != nil {
				logger.Warn("Failed writing error for HTTP response", logger.Ctx{"url": uri, "err": err, "writeErr": writeErr})
			}
		}
	})
}

// handleRequest is called from the HTTP handler func defined in (*Daemon).createCmd for all API endpoint actions.
func handleRequest(d *Daemon, r *http.Request, action APIEndpointAction, projectSpecific bool) response.Response {
	// Protect against CSRF for unsafe browser requests using Fetch metadata and Origin checks.
	if checkCrossOriginRequest(r) != nil {
		return response.ErrorResponse(http.StatusForbidden, "Forbidden Sec-Fetch-Site header value")
	}

	contentTypes := action.ContentTypes
	if len(contentTypes) == 0 {
		// Require application/json if not specified by handler.
		contentTypes = []string{"application/json"}
	}

	// Validate browser Content-Type if supplied, or if non-zero Content-Length supplied.
	if isBrowserClient(r) {
		contentTypeParts := shared.SplitNTrimSpace(r.Header.Get("Content-Type"), ";", 2, false) // Ignore multi-part boundary part.
		contentLength := r.Header.Get("Content-Length")
		hasContentLength := contentLength != "" && contentLength != "0"
		if (hasContentLength || contentTypeParts[0] != "") && !slices.Contains(contentTypes, contentTypeParts[0]) {
			return response.ErrorResponse(http.StatusUnsupportedMediaType, "Unsupported Content-Type for this request")
		}
	}

	// All APIEndpointActions should have an access handler or should allow untrusted requests.
	if action.AccessHandler == nil && !action.AllowUntrusted {
		return response.InternalError(fmt.Errorf("Access handler not defined for %s %s", r.Method, r.URL.RequestURI()))
	}

	// Get the requestor.
	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return response.SmartError(err)
	}

	// If the request is not trusted, only call the handler if the action allows it.
	if !requestor.IsTrusted() && !action.AllowUntrusted {
		return response.Forbidden(errors.New("You must be authenticated"))
	}

	// Global permission checks applied for project specific endpoints.
	// This can only be globally applied for trusted endpoints.
	// Endpoints that allow untrusted requests must enforce the project check themselves.
	if projectSpecific && !action.AllowUntrusted {
		projectName, allProjects, err := request.ProjectParams(r)
		if err != nil {
			return response.SmartError(err)
		}

		if allProjects {
			// Handle all-projects query parameter according to endpoint action specified mode.
			// The default value if unspecified is allProjectsModeNotSupported.
			switch action.AllProjectsMode {
			case allProjectsModeNotSupported:
				return response.BadRequest(errors.New("All projects queries are not supported"))
			case allProjectsModeDisallowRestrictedTLSClients:
				if requestor.IsIdentityType(api.IdentityTypeCertificateClientRestricted) {
					return response.Forbidden(errors.New("Certificate is restricted"))
				}

			case allProjectsModeAllowAll:
			}
		} else {
			// Check that the caller can view the requested project.
			err = d.authorizer.CheckPermission(r.Context(), entity.ProjectURL(projectName), auth.EntitlementCanView)
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Call the access handler if there is one.
	if action.AccessHandler != nil {
		resp := action.AccessHandler(d, r)
		if resp != response.EmptySyncResponse {
			return resp
		}
	}

	return action.Handler(d, r)
}

// have we setup shared mounts?
var sharedMountsLock sync.Mutex

// setupSharedMounts will mount any shared mounts needed, and set daemon.SharedMountsSetup to true.
func setupSharedMounts() error {
	// Check if we already went through this
	if daemon.SharedMountsSetup.Load() {
		return nil
	}

	// Get a lock to prevent races
	sharedMountsLock.Lock()
	defer sharedMountsLock.Unlock()

	// Check if already setup
	path := shared.VarPath("shmounts")
	if filesystem.IsMountPoint(path) {
		daemon.SharedMountsSetup.Store(true)
		return nil
	}

	// Mount a new tmpfs
	err := unix.Mount("tmpfs", path, "tmpfs", 0, "size=100k,mode=0711")
	if err != nil {
		return err
	}

	// Mark as MS_SHARED and MS_REC
	var flags uintptr = unix.MS_SHARED | unix.MS_REC
	err = unix.Mount(path, path, "none", flags, "")
	if err != nil {
		return err
	}

	daemon.SharedMountsSetup.Store(true)
	return nil
}

// Init starts daemon process.
func (d *Daemon) Init() error {
	d.startTime = time.Now()

	return d.init()
}

func (d *Daemon) setupLoki(URL string, checkReady bool, username string, password string, caCert string, instanceName string, logLevel string, labels []string, types []string) error {
	// Stop any existing loki client.
	if d.lokiClient != nil {
		d.internalListener.RemoveHandler("loki")
		d.lokiClient.Stop()
		d.lokiClient = nil
	}

	// Check basic requirements for starting a new client.
	if URL == "" || logLevel == "" || len(types) == 0 {
		return nil
	}

	// Validate the URL.
	u, err := url.Parse(URL)
	if err != nil {
		return err
	}

	// Handle standalone systems.
	var location string
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}

	if !d.serverClustered {
		location = hostname
		if instanceName == "" {
			instanceName = hostname
		}
	} else if instanceName == "" {
		instanceName = d.serverName
	}

	// Server-static OWASP fields for security event lines: derived from the
	// configured HTTPS listener so the Loki entry has a consistent host/port
	// regardless of which listener the request hit.
	var hostIP, port string
	d.globalConfigMu.Lock()
	clusterIdentifier := d.globalConfig.ClusterUUID()
	d.globalConfigMu.Unlock()

	httpsAddress := d.localConfig.HTTPSAddress()
	if httpsAddress != "" {
		host, p, splitErr := net.SplitHostPort(httpsAddress)
		if splitErr == nil {
			hostIP = host
			port = p
		}
	}

	// Start a new client.
	d.lokiClient, err = loki.NewClient(d.shutdownCtx, u, checkReady, username, password, caCert, instanceName, location, hostname, hostIP, port, clusterIdentifier, logLevel, labels, types)
	if err != nil {
		return err
	}

	// Attach the new client to the log handler.
	d.internalListener.AddHandler("loki", d.lokiClient.HandleEvent)

	return nil
}

func (d *Daemon) init() (err error) {
	d.startStopLock.Lock()
	defer d.startStopLock.Unlock()

	defer func() {
		if err != nil {
			// Use context.Background() rather than d.shutdownCtx because a shutdown
			// may be the reason init() failed, in which case d.shutdownCtx is already cancelled.
			shared.SnapSetHealth(context.Background(), shared.SnapHealthError, "LXD daemon failed to start")
		}
	}()

	var dbWarnings []dbCluster.Warning

	// Set default authorizer.
	d.authorizer, err = authDrivers.LoadAuthorizer(d.shutdownCtx, authDrivers.DriverTLS, logger.Log, authDrivers.WithSendSecurity(d.events.SendSecurity))
	if err != nil {
		return err
	}

	// Setup events
	d.devLXDEvents = events.NewDevLXDServer(daemon.Debug, daemon.Verbose)
	d.events, err = events.NewServer(daemon.Debug, daemon.Verbose, cluster.EventHubPush)
	if err != nil {
		return err
	}

	// Configure logging events.
	events.LoggingServer = d.events

	// Setup internal event listener
	d.internalListener = events.NewInternalListener(d.shutdownCtx, d.events)

	// Lets check if there's an existing LXD running
	err = endpoints.CheckAlreadyRunning(d.os.GetUnixSocket())
	if err != nil {
		return err
	}

	/* Print welcome message */
	mode := "normal"
	if d.os.MockMode {
		mode = "mock"
	}

	logger.Info("LXD is starting", logger.Ctx{"version": version.Version, "mode": mode, "path": shared.VarPath("")})

	/* List of sub-systems to trace */
	trace := d.config.Trace

	/* Initialize the operating system facade */
	dbWarnings, err = d.os.Init()
	if err != nil {
		return err
	}

	// Setup AppArmor wrapper.
	rsync.RunWrapper = func(cmd *exec.Cmd, source string, destination string, socket string, xattrs bool) (func(), error) {
		return apparmor.RsyncWrapper(d.os, cmd, source, destination, socket, xattrs)
	}

	// Confine the filesystem tools.
	block.FSToolWrapper = func(tool string, args []string, devPath string, mountPath string) (string, []string, func(), error) {
		return apparmor.FSToolWrapper(d.os, tool, args, devPath, mountPath)
	}

	// Bump some kernel limits to avoid issues
	for _, limit := range []int{unix.RLIMIT_NOFILE} {
		rLimit := unix.Rlimit{}
		err := unix.Getrlimit(limit, &rLimit)
		if err != nil {
			return err
		}

		rLimit.Cur = rLimit.Max

		err = unix.Setrlimit(limit, &rLimit)
		if err != nil {
			return err
		}
	}

	// LXC features available in 5.0.0+
	d.os.LXCFeatures = map[string]bool{
		"mount_injection_file":         true,
		"seccomp_notify":               true,
		"network_ipvlan":               true,
		"network_l2proxy":              true,
		"network_gateway_device_route": true,
		"network_phys_macvlan_mtu":     true,
		"network_veth_router":          true,
		"cgroup2":                      true,
		"pidfd":                        true,
		"seccomp_allow_deny_syntax":    true,
		"devpts_fd":                    true,
		"seccomp_proxy_send_notify_fd": true,
		"idmapped_mounts_v2":           true,
		"core_scheduling":              true,
	}

	// Look for kernel features
	logger.Info("Kernel features:")

	d.os.CloseRange = canUseCloseRange()
	if d.os.CloseRange {
		logger.Info(" - closing multiple file descriptors efficiently: yes")
	} else {
		logger.Info(" - closing multiple file descriptors efficiently: no")
	}

	d.os.NetnsGetifaddrs = canUseNetnsGetifaddrs()
	if d.os.NetnsGetifaddrs {
		logger.Info(" - netnsid-based network retrieval: yes")
	} else {
		logger.Info(" - netnsid-based network retrieval: no")
	}

	pidFds := canUsePidFds()
	d.os.PidFds.Store(pidFds)
	if pidFds {
		logger.Info(" - pidfds: yes")
	} else {
		logger.Info(" - pidfds: no")
	}

	coreScheduling := canUseCoreScheduling()
	d.os.CoreScheduling.Store(coreScheduling)
	if coreScheduling {
		logger.Info(" - core scheduling: yes")
	} else {
		logger.Info(" - core scheduling: no")
	}

	d.os.UeventInjection = canUseUeventInjection()
	if d.os.UeventInjection {
		logger.Info(" - uevent injection: yes")
	} else {
		logger.Info(" - uevent injection: no")
	}

	d.os.SeccompListener = canUseSeccompListener()
	if d.os.SeccompListener {
		logger.Info(" - seccomp listener: yes")
	} else {
		logger.Info(" - seccomp listener: no")
	}

	d.os.SeccompListenerContinue = canUseSeccompListenerContinue()
	if d.os.SeccompListenerContinue {
		logger.Info(" - seccomp listener continue syscalls: yes")
	} else {
		logger.Info(" - seccomp listener continue syscalls: no")
	}

	d.os.SeccompListenerAddfd = canUseSeccompListenerAddfd()
	if d.os.SeccompListenerAddfd {
		logger.Info(" - seccomp listener add file descriptors: yes")
	} else {
		logger.Info(" - seccomp listener add file descriptors: no")
	}

	d.os.PidFdSetns = canUsePidFdSetns()
	if d.os.PidFdSetns {
		logger.Info(" - attach to namespaces via pidfds: yes")
	} else {
		logger.Info(" - attach to namespaces via pidfds: no")
	}

	d.os.NativeTerminals = canUseNativeTerminals()
	if d.os.NativeTerminals {
		logger.Info(" - safe native terminal allocation: yes")
	} else {
		logger.Info(" - safe native terminal allocation: no")
	}

	d.os.UnprivBinfmt = canUseBinfmt()
	if d.os.UnprivBinfmt {
		logger.Info(" - unprivileged binfmt_misc: yes")
	} else {
		logger.Info(" - unprivileged binfmt_misc: no")
	}

	d.os.BPFToken = canUseBPFToken()
	if d.os.BPFToken {
		logger.Info(" - BPF Token: yes")
	} else {
		logger.Info(" - BPF Token: no")
	}

	/*
	 * During daemon startup we're the only thread that touches VFS3Fscaps
	 * so we don't need to bother with atomic.StoreInt32() when touching
	 * VFS3Fscaps.
	 */
	d.os.VFS3Fscaps = idmap.SupportsVFS3Fscaps("")
	if d.os.VFS3Fscaps {
		idmap.VFS3Fscaps = idmap.VFS3FscapsSupported
		logger.Info(" - unprivileged file capabilities: yes")
	} else {
		idmap.VFS3Fscaps = idmap.VFS3FscapsUnsupported
		logger.Info(" - unprivileged file capabilities: no")
	}

	dbWarnings = append(dbWarnings, d.os.CGInfo.Warnings()...)

	logger.Infof(" - cgroup layout: %s", d.os.CGInfo.Layout)

	for _, w := range dbWarnings {
		logger.Warnf(" - %s, %s", warningtype.TypeNames[warningtype.Type(w.TypeCode)], w.LastMessage)
	}

	// Detect idmapped mounts support.
	if shared.IsTrue(os.Getenv("LXD_IDMAPPED_MOUNTS_DISABLE")) {
		logger.Info(" - idmapped mounts kernel support: disabled")
	} else if kernelSupportsIdmappedMounts() {
		d.os.IdmappedMounts = true
		logger.Info(" - idmapped mounts kernel support: yes")
	} else {
		logger.Info(" - idmapped mounts kernel support: no")
	}

	// Detect and cached available instance types from operational drivers.
	drivers := instanceDrivers.DriverStatuses()
	for _, driver := range drivers {
		if driver.Warning != nil {
			dbWarnings = append(dbWarnings, *driver.Warning)
		}
	}

	// Validate the devices storage.
	testDev := shared.VarPath("devices", ".test")
	testDevNum := int(unix.Mkdev(0, 0))
	_ = os.Remove(testDev)
	err = unix.Mknod(testDev, 0600|unix.S_IFCHR, testDevNum)
	if err == nil {
		fd, err := os.Open(testDev)
		if err != nil && os.IsPermission(err) {
			logger.Warn("Cannot access device nodes, LXD likely running on a nodev mount")
			d.os.Nodev.Store(true)
		}

		_ = fd.Close()
		_ = os.Remove(testDev)
	}

	/* Initialize the database */
	err = initializeDbObject(d)
	if err != nil {
		return err
	}

	/* Setup network endpoint certificate */
	networkCert, err := util.LoadCert(d.os.VarDir)
	if err != nil {
		return err
	}

	/* Setup server certificate */
	serverCert, err := util.LoadServerCert(d.os.VarDir)
	if err != nil {
		return err
	}

	// Load cached local trusted certificates before starting listener and cluster database.
	err = updateIdentityCacheFromLocal(d)
	if err != nil {
		return err
	}

	d.serverClustered, err = cluster.Enabled(d.db.Node)
	if err != nil {
		return fmt.Errorf("Failed checking if clustered: %w", err)
	}

	// Detect if clustered, but not yet upgraded to per-server client certificates.
	if d.serverClustered && len(d.identityCache.GetServerCertificates()) < 1 {
		// If the cluster has not yet upgraded to per-server client certificates (by running patch
		// patchClusteringServerCertTrust) then temporarily use the network (cluster) certificate as client
		// certificate, and cause us to trust it for use as client certificate from the other members.
		networkCertFingerPrint := networkCert.Fingerprint()
		logger.Warn("No local trusted server certificates found, falling back to trusting network certificate", logger.Ctx{"fingerprint": networkCertFingerPrint})
		logger.Info("Set client certificate to network certificate", logger.Ctx{"fingerprint": networkCertFingerPrint})
		d.serverCertInt = networkCert
	} else {
		// If standalone or the local trusted certificates table is populated with server certificates then
		// use our local server certificate as client certificate for intra-cluster communication.
		logger.Info("Set client certificate to server certificate", logger.Ctx{"fingerprint": serverCert.Fingerprint()})
		d.serverCertInt = serverCert
	}

	// If we're clustered, check for an incoming recovery tarball
	if d.serverClustered {
		tarballPath := filepath.Join(d.db.Node.Dir(), cluster.RecoveryTarballName)

		if shared.PathExists(tarballPath) {
			err = cluster.DatabaseReplaceFromTarball(tarballPath, d.db.Node)
			if err != nil {
				return fmt.Errorf("Failed loading recovery tarball: %w", err)
			}
		}
	}

	// Load local config (must come after processing incoming recovery tarball as it can update local config).
	logger.Info("Loading daemon configuration")
	err = d.db.Node.Transaction(context.TODO(), func(ctx context.Context, tx *db.NodeTx) error {
		d.localConfig, err = node.ConfigLoad(ctx, tx)
		return err
	})
	if err != nil {
		return err
	}

	localHTTPAddress := d.localConfig.HTTPSAddress()
	localClusterAddress := d.localConfig.ClusterAddress()
	debugAddress := d.localConfig.DebugAddress()

	// Sense check for clustering mode.
	if localClusterAddress == "" && d.serverClustered {
		return errors.New("Server is clustered (has local raft addresses) but cluster.https_address is not set")
	}

	/* Setup dqlite */
	clusterLogLevel := "ERROR"
	if slices.Contains(trace, "dqlite") {
		clusterLogLevel = "TRACE"
	}

	d.gateway, err = cluster.NewGateway(
		d.shutdownCtx,
		d.db.Node,
		networkCert,
		d.State,
		cluster.Latency(d.config.RaftLatency),
		cluster.LogLevel(clusterLogLevel))
	if err != nil {
		return err
	}

	d.gateway.HeartbeatNodeHook = d.nodeRefreshTask

	/* Setup some mounts (nice to have) */
	if !d.os.MockMode {
		// Attempt to mount the shmounts tmpfs
		err := setupSharedMounts()
		if err != nil {
			logger.Warn("Failed setting up shared mounts", logger.Ctx{"err": err})
		}

		// Attempt to Mount the devLXD tmpfs
		devLXD := filepath.Join(d.os.VarDir, "devlxd")
		if !filesystem.IsMountPoint(devLXD) {
			err = unix.Mount("tmpfs", devLXD, "tmpfs", 0, "size=100k,mode=0755")
			if err != nil {
				logger.Warn("Failed mounting devLXD", logger.Ctx{"err": err})
			}
		}
	}

	if os.Getenv("LISTEN_PID") != "" {
		d.systemdSocketActivated = true
	}

	/* Setup the web server */
	endpointsConfig := &endpoints.Config{
		Dir:                  d.os.VarDir,
		UnixSocket:           d.os.GetUnixSocket(),
		Cert:                 networkCert,
		RestServer:           restServer(d),
		DevLxdServer:         devLXDServer(d),
		LocalUnixSocketGroup: d.config.Group,
		NetworkAddress:       localHTTPAddress,
		ClusterAddress:       localClusterAddress,
		DebugAddress:         debugAddress,
		MetricsServer:        metricsServer(d),
		VsockServer:          vSockServer(d),
		VsockSupport:         false,
	}

	// Enable vsock server support if VM instances supported.
	err, found := d.State().InstanceTypes[instancetype.VM]
	if found && err == nil {
		endpointsConfig.VsockSupport = true
	}

	d.endpoints, err = endpoints.Up(endpointsConfig)
	if err != nil {
		return err
	}

	// The unprivileged group must not reach the local socket, which socket activation may have created.
	if d.os.UnprivGroup != "" {
		var socketStat unix.Stat_t
		err = unix.Stat(d.os.GetUnixSocket(), &socketStat)
		if err != nil {
			return fmt.Errorf("Failed getting the group of the local socket: %w", err)
		}

		if socketStat.Gid == d.os.UnprivGID {
			return fmt.Errorf("The local socket group must not be the unprivileged group %q", d.os.UnprivGroup)
		}
	}

	// Have the db package determine remote storage drivers
	db.StorageRemoteDriverNames = storageDrivers.RemoteDriverNames

	/* Open the cluster database */
	for {
		logger.Info("Initializing global database")
		dir := filepath.Join(d.os.VarDir, "database")

		store := d.gateway.NodeStore()

		contextTimeout := 30 * time.Second
		if !d.serverClustered {
			// FIXME: this is a workaround for #5234. We set a very
			// high timeout when we're not clustered, since there's
			// actually no networking involved.
			contextTimeout = time.Minute
		}

		options := []driver.Option{
			driver.WithDialFunc(d.gateway.DialFunc()),
			driver.WithContext(d.gateway.Context()),
			driver.WithConnectionTimeout(10 * time.Second),
			driver.WithContextTimeout(contextTimeout),
			driver.WithLogFunc(cluster.DqliteLog),
		}

		if slices.Contains(trace, "database") {
			options = append(options, driver.WithTracing(dqliteClient.LogDebug))
		}

		// Assign cluster DB handle to d.gateway.Cluster so its immediately usable by gateway even if DB
		// returns StatusPreconditionFailed. This way its usable for heartbeats whilst it waits for the
		// other members to become aligned.
		d.gateway.Cluster, err = db.OpenCluster(d.shutdownCtx, "db.bin", store, localClusterAddress, dir, d.config.DqliteSetupTimeout, d.os.ServerUUID, options...)
		if err == nil {
			logger.Info("Initialized global database")

			// If cluster DB handle is established without issue, make available to the rest of LXD.
			d.db.Cluster = d.gateway.Cluster
			break
		} else if api.StatusErrorCheck(err, http.StatusPreconditionFailed) {
			// If some other nodes have schema or API versions less recent
			// than this node, we block until we receive a notification
			// from the last node being upgraded that everything should be
			// now fine, and then retry
			logger.Warn("Wait for other cluster members to align their versions, cluster not started yet")

			shared.SnapSetHealth(d.shutdownCtx, shared.SnapHealthWaiting, "Waiting for cluster members to align their versions after snap refresh")
			// The only thing we want to still do on this node is
			// to run the heartbeat task, in case we are the raft
			// leader.
			taskFunc, taskSchedule := cluster.HeartbeatTask(d.gateway)
			hbGroup := task.NewGroup()
			d.taskClusterHeartbeat = hbGroup.Add(taskFunc, taskSchedule)
			hbGroup.Start(d.shutdownCtx)

			{
				// Wait for refresh notification from other members.
				waitNotificationCtx, cancel := context.WithTimeout(d.shutdownCtx, time.Minute)
				d.gateway.WaitUpgradeNotification(waitNotificationCtx)
				cancel()
			}

			_ = hbGroup.Stop(time.Second)
			_ = d.gateway.Cluster.Close()

			d.gateway.HeartbeatLock.Lock()
			d.gateway.Cluster = nil
			d.gateway.HeartbeatLock.Unlock()

			continue
		}

		return fmt.Errorf("Failed initializing global database: %w", err)
	}

	// Load the embedded OpenFGA authorizer. This cannot be loaded until after the cluster database is initialised,
	// so the TLS authorizer must be loaded first to set up clustering.
	d.authorizer, err = authDrivers.LoadAuthorizer(d.shutdownCtx, authDrivers.DriverEmbeddedOpenFGA, logger.Log, authDrivers.WithOpenFGADatastore(openfga.NewOpenFGAStore(d.db.Cluster)), authDrivers.WithSendSecurity(d.events.SendSecurity))
	if err != nil {
		return err
	}

	d.firewall = firewall.New(d.os.KernelVersion)
	logger.Info("Firewall loaded driver", logger.Ctx{"driver": d.firewall})

	err = cluster.NotifyUpgradeCompleted(d.State(), networkCert, d.serverCert())
	if err != nil {
		// Ignore the error, since it's not fatal for this particular
		// node. In most cases it just means that some nodes are
		// offline.
		logger.Warn("Could not notify all nodes of database upgrade", logger.Ctx{"err": err})
	}

	// Apply all patches that need to be run before the cluster config gets loaded.
	err = patchesApply(d, patchPreLoadClusterConfig)
	if err != nil {
		return err
	}

	// Load server name and config before patches run (so they can access them from d.State()).
	err = d.db.Cluster.Transaction(d.shutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		globalConfig, err := clusterConfig.Load(ctx, tx)
		if err != nil {
			return err
		}

		// Get the local node (will be used if clustered).
		serverName, err := tx.GetLocalNodeName(ctx)
		if err != nil {
			return err
		}

		d.globalConfigMu.Lock()
		d.serverName = serverName
		d.globalConfig = globalConfig
		d.globalConfigMu.Unlock()

		// Add the per-project config options to the daemon config schema.
		projects, err := dbCluster.GetProjectNames(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed getting project names: %w", err)
		}

		node.ConfigSchema.Lock()
		for _, project := range projects {
			node.ConfigSchema.Types["storage.project."+project+".images_volume"] = config.Key{}
			node.ConfigSchema.Types["storage.project."+project+".backups_volume"] = config.Key{}
		}

		node.ConfigSchema.Unlock()

		return nil
	})
	if err != nil {
		return err
	}

	// Setup the user-agent.
	userAgentFeatures := []string{}
	if d.serverClustered {
		userAgentFeatures = append(userAgentFeatures, "cluster")

		// A clustered LXD might be part of a MicroCloud.
		d.globalConfigMu.Lock()
		userMicrocloud := d.globalConfig.UserMicrocloud()
		d.globalConfigMu.Unlock()

		if userMicrocloud {
			userAgentFeatures = append(userAgentFeatures, "microcloud")
		}
	}

	if len(userAgentFeatures) > 0 {
		err = version.UserAgentFeatures(userAgentFeatures)
		if err != nil {
			logger.Warn("Failed configuring LXD user agent", logger.Ctx{"err": err, "features": userAgentFeatures})
		}
	}

	d.events.SetLocalLocation(d.serverName)

	d.globalConfigMu.Lock()
	clusterUUID := d.globalConfig.ClusterUUID()
	d.globalConfigMu.Unlock()

	d.events.SetClusterIdentifier(clusterUUID)

	// Mount the storage pools.
	logger.Info("Initializing storage pools")
	err = storageStartup(d.State())
	if err != nil {
		return err
	}

	// Apply all patches that need to be run before daemon storage is initialised.
	err = patchesApply(d, patchPreDaemonStorage)
	if err != nil {
		return err
	}

	// Mount any daemon storage volumes.
	logger.Info("Initializing daemon storage mounts")
	err = daemonStorageMount(d.State())
	if err != nil {
		return err
	}

	// Create directories on daemon storage mounts.
	err = d.os.InitStorage(d.localConfig)
	if err != nil {
		return err
	}

	// Apply all patches that need to be run after daemon storage is initialised.
	err = patchesApply(d, patchPostDaemonStorage)
	if err != nil {
		return err
	}

	// Load server name and config after patches run (in case its been changed).
	err = d.db.Cluster.Transaction(d.shutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		config, err := clusterConfig.Load(ctx, tx)
		if err != nil {
			return err
		}

		// Get the local node (will be used if clustered).
		serverName, err := tx.GetLocalNodeName(ctx)
		if err != nil {
			return err
		}

		d.globalConfigMu.Lock()
		d.serverName = serverName
		d.globalConfig = config
		d.globalConfigMu.Unlock()

		return nil
	})
	if err != nil {
		return err
	}

	d.events.SetLocalLocation(d.serverName)

	d.globalConfigMu.Lock()
	clusterUUID = d.globalConfig.ClusterUUID()
	d.globalConfigMu.Unlock()

	d.events.SetClusterIdentifier(clusterUUID)

	// Get daemon configuration.
	bgpAddress := d.localConfig.BGPAddress()
	bgpRouterID := d.localConfig.BGPRouterID()

	// Get specific config keys.
	d.globalConfigMu.Lock()
	bgpASN := d.globalConfig.BGPASN()

	d.proxy = shared.ProxyFromConfig(d.globalConfig.ProxyHTTPS(), d.globalConfig.ProxyHTTP(), d.globalConfig.ProxyIgnoreHosts())

	d.gateway.HeartbeatOfflineThreshold = d.globalConfig.OfflineThreshold()
	lokiURL, lokiCheckReady, lokiUsername, lokiPassword, lokiCACert, lokiInstance, lokiLoglevel, lokiLabels, lokiTypes := d.globalConfig.LokiServer()
	syslogSocketEnabled := d.localConfig.SyslogSocket()

	d.endpoints.NetworkUpdateTrustedProxy(d.globalConfig.HTTPSTrustedProxy())
	d.globalConfigMu.Unlock()

	// Setup Loki logger.
	if lokiURL != "" {
		err = d.setupLoki(lokiURL, lokiCheckReady, lokiUsername, lokiPassword, lokiCACert, lokiInstance, lokiLoglevel, lokiLabels, lokiTypes)
		if err != nil {
			logger.Warn("Failed setting up Loki", logger.Ctx{"err": err})
		}
	}

	if syslogSocketEnabled {
		err = d.setupSyslogSocket(true)
		if err != nil {
			return err
		}
	}

	// Setup OIDC verifier
	initializeOIDCVerifier(d)

	// Setup BGP listener.
	d.bgp = bgp.NewServer()

	// Setup DNS listener.
	d.dns = dns.NewServer(d.db.Cluster, func(name string, full bool) (*dns.Zone, error) {
		// Fetch the zone.
		zone, err := networkZone.LoadByName(d.shutdownCtx, d.State(), name)
		if err != nil {
			return nil, err
		}

		zoneInfo := zone.Info()

		// Fill in the zone information.
		resp := &dns.Zone{}
		resp.Info = *zoneInfo

		if full {
			// Full content was requested.
			zoneBuilder, err := zone.Content(d.shutdownCtx)
			if err != nil {
				logger.Errorf("Failed rendering DNS zone %q: %v", name, err)
				return nil, err
			}

			resp.Content = strings.TrimSpace(zoneBuilder.String())
		} else {
			// SOA only.
			zoneBuilder, err := zone.SOA()
			if err != nil {
				logger.Errorf("Failed rendering DNS zone %q: %v", name, err)
				return nil, err
			}

			resp.Content = strings.TrimSpace(zoneBuilder.String())
		}

		return resp, nil
	})

	// Setup the networks.
	logger.Info("Initializing networks")

	err = networkStartup(d.State, false)
	if err != nil {
		return err
	}

	// Setup tertiary listeners that may use managed network addresses and must be started after networks.
	// A listener that cannot be started is reported and skipped rather than
	// stopping the daemon: instances and the API do not depend on it, and the
	// configuration behind it can only be corrected while the daemon is running.
	// The failures are kept in local variables rather than the function's named
	// return, so that a listener failure cannot be mistaken for one that should
	// stop the daemon from starting.
	if bgpAddress != "" && bgpASN != 0 && bgpRouterID != "" {
		if bgpASN > math.MaxUint32 {
			logger.Warn("Cannot convert BGP ASN to uint32: Upper bound exceeded", logger.Ctx{"asn": bgpASN})
		} else {
			startErr := d.bgp.Configure(bgpAddress, uint32(bgpASN), net.ParseIP(bgpRouterID))
			if startErr != nil {
				logger.Warn("Failed starting BGP server", logger.Ctx{"address": bgpAddress, "err": startErr})
			} else {
				logger.Info("Started BGP server")
			}
		}
	}

	dnsAddress := d.localConfig.DNSAddress()
	if dnsAddress != "" {
		startErr := d.dns.Start(dnsAddress)
		if startErr != nil {
			logger.Warn("Failed starting DNS server", logger.Ctx{"address": dnsAddress, "err": startErr})
		} else {
			logger.Info("Started DNS server")
		}
	}

	metricsAddress := d.localConfig.MetricsAddress()
	if metricsAddress != "" {
		startErr := d.endpoints.UpMetrics(metricsAddress)
		if startErr != nil {
			logger.Warn("Failed starting metrics listener", logger.Ctx{"address": metricsAddress, "err": startErr})
		}
	}

	// Apply all patches that need to be run after networks are initialised.
	err = patchesApply(d, patchPostNetworks)
	if err != nil {
		return err
	}

	var instances []instance.Instance

	if !d.os.MockMode {
		// Cleanup leftover images.
		pruneLeftoverImages(d.State())

		// Start the scheduler
		go deviceEventListener(d.State)

		prefixPath := os.Getenv("LXD_DEVMONITOR_DIR")
		if prefixPath == "" {
			prefixPath = "/dev"
		}

		logger.Info("Starting device monitor")

		d.devmonitor, err = fsmonitorDrivers.Load(d.State().ShutdownCtx, prefixPath, fsmonitor.EventAdd, fsmonitor.EventRemove)
		if err != nil {
			return err
		}

		// Must occur after d.devmonitor has been initialised.
		instances, err = instance.LoadNodeAll(d.State(), instancetype.Any)
		if err != nil {
			return fmt.Errorf("Failed loading local instances: %w", err)
		}

		err = patchesApply(d, patchPostInstancesLoaded)
		if err != nil {
			return err
		}

		// Register devices on running instances to receive events and reconnect to VM monitor sockets.
		// This should come after the event handler go routines have been started.
		devicesRegister(instances)

		// Setup seccomp handler
		if d.os.SeccompListener {
			seccompServer, err := seccomp.NewSeccompServer(d.State(), shared.VarPath("seccomp.socket"), func(pid int32, state *state.State) (seccomp.Instance, error) {
				c, _, err := getLXCMonitorContainer(state, pid)
				if err != nil || c == nil {
					logger.Warn("Could not match PID to container for seccomp", logger.Ctx{"pid": pid, "err": err})
					return nil, errPIDNotInContainer // Don't return error to avoid leaking details about the process.
				}

				return c, nil
			})
			if err != nil {
				return err
			}

			d.seccomp = seccompServer
			logger.Info("Started seccomp handler", logger.Ctx{"path": shared.VarPath("seccomp.socket")})
		}

		// Read the trusted identities
		updateIdentityCache(d)
	}

	err = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Remove volatile.last_state.ready key as we don't know if the instances are ready.
		return tx.DeleteReadyStateFromLocalInstances(ctx)
	})
	if err != nil {
		return fmt.Errorf("Failed deleting volatile.last_state.ready: %w", err)
	}

	close(d.setupChan)

	_ = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Create warnings that have been collected
		for _, w := range dbWarnings {
			err := tx.UpsertWarningLocalNode(ctx, "", "", -1, warningtype.Type(w.TypeCode), w.LastMessage)
			if err != nil {
				logger.Warn("Failed creating warning", logger.Ctx{"err": err})
			}
		}

		return nil
	})

	// Resolve warnings older than the daemon start time
	err = warnings.ResolveWarningsByLocalNodeOlderThan(d.db.Cluster, d.startTime)
	if err != nil {
		logger.Warn("Failed resolving warnings", logger.Ctx{"err": err})
	}

	// Start cluster tasks if needed.
	if d.serverClustered {
		d.startClusterTasks()
	}

	d.tasks = task.NewGroup()

	// FIXME: There's no hard reason for which we should not run these
	//        tasks in mock mode. However it requires that we tweak them so
	//        they exit gracefully without blocking (something we should do
	//        anyways) and they don't hit the internet or similar. Support
	//        for proper cancellation is something that has been started
	//        but has not been fully completed.
	if !d.os.MockMode {
		// Log expiry (daily)
		d.tasks.Add(expireLogsTask(d.State))

		// Remove expired images (daily)
		d.taskPruneImages = d.tasks.Add(pruneExpiredImagesTask(d.State))

		// Auto-update images (every 6 hours, configurable)
		d.tasks.Add(autoUpdateImagesTask(d.State))

		// Auto-update instance types (daily)
		d.tasks.Add(instanceRefreshTypesTask(d.State))

		// Remove expired backups (hourly)
		d.tasks.Add(pruneExpiredBackupsTask(d.State))

		// Prune expired instance snapshots and take snapshot of instances (minutely check of configurable cron expression)
		d.tasks.Add(pruneExpiredAndAutoCreateInstanceSnapshotsTask(d.State))

		// Prune expired custom volume snapshots and take snapshots of custom volumes (minutely check of configurable cron expression)
		d.tasks.Add(pruneExpiredAndAutoCreateCustomVolumeSnapshotsTask(d.State))

		// Remove resolved warnings (daily)
		d.tasks.Add(pruneResolvedWarningsTask(d.State))

		// Auto-renew server certificate (daily)
		d.tasks.Add(autoRenewCertificateTask(d))

		// Remove expired tokens (hourly)
		d.tasks.Add(autoRemoveExpiredTokensTask(d.State))

		// Run scheduled replicators (minutely check of configurable cron expression)
		d.tasks.Add(runScheduledReplicatorsTask(d.State))

		// Synchronize operations with the database (minutely)
		d.tasks.Add(synchronizeOperationsTask(d.State))

		// Refresh cluster link volatile addresses (daily).
		d.tasks.Add(autoRefreshClusterLinkVolatileAddressesTask(d.State))

		// Cancel operations whose requestor no longer has access (minutely).
		d.tasks.Add(recheckOperationAccessTask(d))
	}

	// Load Ubuntu Pro configuration before starting any instances.
	// Also add the Ubuntu Pro attachment status to the user agent.
	d.ubuntuPro = ubuntupro.New(d.shutdownCtx, d.os.ReleaseInfo["NAME"])

	// Start all background tasks.
	// Some background tasks might do HTTP requests which are best done once the user agent is fully configured.
	d.tasks.Start(d.shutdownCtx)

	// Restore instances
	instancesStart(d.shutdownCtx, d.State(), instances)

	// Re-balance in case things changed while LXD was down
	deviceTaskBalance(d.State())

	// Unblock incoming requests
	d.waitReady.Cancel()

	d.events.SendSecurity(security.SysStartup.ServerEvent(security.LevelInfo, "LXD daemon started"))

	logger.Info("Daemon started")

	shared.SnapSetHealth(d.shutdownCtx, shared.SnapHealthOkay, "")
	return nil
}

// requestorHook runs for all authenticated (trusted) client requests to the remote API or to the DevLXD API (via bearer auth).
// It gets the identity by the authentication method (protocol) and identifier (username) and returns authorization details.
func (d *Daemon) requestorHook(ctx context.Context, authenticationMethod string, identifier string) (*request.RequestorHookResult, error) {
	res := &request.RequestorHookResult{}
	err := d.db.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := dbCluster.GetIdentityByAuthenticationMethodAndIdentifier(ctx, tx.Tx(), authenticationMethod, identifier)
		if err != nil {
			return fmt.Errorf("Failed getting identity: %w", err)
		}

		idType, err := identity.New(string(id.Type))
		if err != nil {
			return fmt.Errorf("Failed determining type of identity: %w", err)
		}

		res.IdentityID = id.ID
		res.IdentityType = idType

		// If client is an admin, there are no groups or projects to get.
		if idType.IsAdmin() || idType.Name() == api.IdentityTypeCertificateMetricsUnrestricted {
			return nil
		}

		// If not fine-grained, get the project list.
		if !idType.IsFineGrained() {
			dbProjects, err := dbCluster.GetCertificateLegacyProjectsWithFeatures(ctx, tx.Tx(), id.ID)
			if err != nil {
				return fmt.Errorf("Failed getting projects for identity: %w", err)
			}

			res.Projects = dbProjects
			return nil
		}

		// Otherwise get the authorization groups.
		dbGroups, err := dbCluster.GetAuthGroupsByIdentityID(ctx, tx.Tx(), id.ID)
		if err != nil {
			return fmt.Errorf("Failed getting groups for identity: %w", err)
		}

		res.AuthGroups = make([]string, 0, len(dbGroups))
		for _, g := range dbGroups {
			res.AuthGroups = append(res.AuthGroups, g.Name)
		}

		if idType.Name() == api.IdentityTypeOIDCClient {
			metadata, err := id.OIDCMetadata()
			if err != nil {
				return fmt.Errorf("Failed reading OIDC identity metadata: %w", err)
			}

			if len(metadata.IdentityProviderGroups) > 0 {
				// If IdP groups are set, map them to LXD auth groups.
				res.IdentityProviderGroups = metadata.IdentityProviderGroups
				res.EffectiveAuthGroups, err = dbCluster.GetDistinctAuthGroupNamesFromIDPGroupNames(ctx, tx.Tx(), metadata.IdentityProviderGroups)
				if err != nil {
					return fmt.Errorf("Failed mapping identity provider groups to authorization groups: %w", err)
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return res, nil
}

func (d *Daemon) startClusterTasks() {
	// Add initial event listeners from global database members.
	// Run asynchronously so that connecting to remote members doesn't delay starting up other cluster tasks.
	go cluster.EventsUpdateListeners(d.endpoints, d.db.Cluster, d.serverCert, nil, d.events.Inject)

	d.clusterTasks = task.NewGroup()

	// Heartbeats
	d.taskClusterHeartbeat = d.clusterTasks.Add(cluster.HeartbeatTask(d.gateway))

	// Auto-sync images across the cluster (hourly)
	d.clusterTasks.Add(autoSyncImagesTask(d.State))

	// Remove orphaned operations
	d.clusterTasks.Add(autoRemoveOrphanedOperationsTask(d.State))

	// Remove expired OIDC sessions
	d.clusterTasks.Add(pruneExpiredOIDCSessionsTask(d.State))

	// Start all background tasks
	d.clusterTasks.Start(d.shutdownCtx)
}

func (d *Daemon) stopClusterTasks() {
	err := d.clusterTasks.Stop(3 * time.Second)
	if err != nil {
		logger.Warn("Failed stopping cluster tasks", logger.Ctx{"err": err})
	}

	d.clusterTasks = task.NewGroup()
}

// numRunningInstances returns the number of running instances.
func (d *Daemon) numRunningInstances(instances []instance.Instance) int {
	count := 0
	for _, instance := range instances {
		if instance.IsRunning() {
			count = count + 1
		}
	}

	return count
}

// cancelCancelableOps cancels all running cancelable operations.
func cancelCancelableOps(ctx context.Context) error {
	ops := operations.Clone()
	for _, op := range ops {
		_ = op.Cancel()
		_ = op.Wait(ctx)
	}

	return nil
}

// Stop stops the shared daemon.
func (d *Daemon) Stop(ctx context.Context, sig os.Signal) error {
	// Emit sys_shutdown before cancelling shutdownCtx so internal sinks (e.g. the Loki client)
	// are still alive to forward the event.
	if d.events != nil {
		d.events.SendSecurity(security.SysShutdown.ServerEvent(security.LevelInfo, "LXD daemon stopping"))
	}

	// Cancelling the context will make everyone aware that we're shutting down.
	d.shutdownCtx.Cancel()

	d.startStopLock.Lock()
	defer d.startStopLock.Unlock()

	logger.Info("Starting shutdown sequence", logger.Ctx{"signal": sig})

	s := d.State()

	// Skip the member-role handover if the cluster DB never opened (e.g. init()
	// failed between gateway creation and db.OpenCluster): there is no
	// membership state to hand over, and handoverMemberRole would dereference
	// the nil cluster DB. The gateway itself is still torn down below via
	// Kill() and Shutdown().
	if d.gateway != nil && d.db.Cluster != nil {
		d.stopClusterTasks()

		err := handoverMemberRole(d.State(), d.gateway)
		if err != nil {
			logger.Warn("Could not handover member's responsibilities", logger.Ctx{"err": err})
			d.gateway.Kill()
		}
	}

	var err error
	var instances []instance.Instance
	var instancesLoaded bool // If this is left as false this indicates an error loading instances.

	if d.db.Cluster != nil {
		instances, err = instance.LoadNodeAll(s, instancetype.Any)
		if err != nil {
			// List all instances on disk.
			logger.Warn("Loading local instances from disk as database is not available", logger.Ctx{"err": err})
			instances, err = instancesOnDisk(s)
			if err != nil {
				logger.Warn("Failed loading instances from disk", logger.Ctx{"err": err})
			}

			// Make all future queries fail fast as DB is not available.
			d.gateway.Kill()
			_ = d.db.Cluster.Close()
		}

		if err == nil {
			instancesLoaded = true
		}
	}

	// Handle shutdown (unix.SIGPWR) and reload (unix.SIGTERM) signals.
	if sig == unix.SIGPWR || sig == unix.SIGTERM {
		// Full shutdown requested.
		if sig == unix.SIGPWR {
			{
				logger.Debug("Shutting down instances")
				var instOperationWaitCtx context.Context
				var cancel context.CancelFunc
				if s.GlobalConfig != nil {
					instOperationWaitCtx, cancel = context.WithTimeout(ctx, s.GlobalConfig.ShutdownTimeout())
					defer cancel()
				} else {
					instOperationWaitCtx, cancel = context.WithCancel(ctx)
					cancel() // Don't wait for operations to finish.
				}

				d.instancesShutdown(instOperationWaitCtx, instances)
			}

			if d.db.Cluster != nil {
				// Try to cancel any cancelable operations.
				ctx, cancel := context.WithTimeout(context.Background(), s.GlobalConfig.ShutdownTimeout())
				defer cancel()

				err = cancelCancelableOps(ctx)
				if err != nil {
					logger.Error("Failed canceling cancelable operations", logger.Ctx{"err": err})
				}
			}

			// Stop networks.
			networkStop(s, false)

			// Unmount daemon image and backup volumes if set.
			logger.Info("Stopping daemon storage volumes")
			logger.Debug("Unmounting daemon storage volumes")
			volUnmountCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			err := daemonStorageVolumesUnmount(s, volUnmountCtx)
			if err != nil {
				logger.Error("Failed unmounting image and backup volumes", logger.Ctx{"err": err})
			}

			logger.Debug("Daemon storage volumes unmounted")

			// Unmount storage pools after instances stopped and images/backup volumes unmounted.
			storageStop(s)
		}

		if d.db.Cluster != nil {
			// Remove remaining operations before closing the database.
			err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				err := dbCluster.ClearStaleOperationsFromNodes(ctx, tx.Tx(), s.DB.Cluster.GetNodeID())
				if err != nil {
					logger.Warn("Failed clearing stale operations", logger.Ctx{"err": err, "node_id": s.DB.Cluster.GetNodeID()})
				}

				return nil
			})
			if err != nil {
				logger.Error("Failed cleaning up operations", logger.Ctx{"err": err})
			} else {
				logger.Debug("Operations deleted from the database")
			}
		}
	}

	if d.gateway != nil {
		d.gateway.Kill()
	}

	errs := []error{}
	trackError := func(err error, desc string) {
		if err != nil {
			errs = append(errs, fmt.Errorf(desc+": %w", err))
		}
	}

	trackError(d.tasks.Stop(3*time.Second), "Stop tasks")                // Give tasks a bit of time to cleanup.
	trackError(d.clusterTasks.Stop(3*time.Second), "Stop cluster tasks") // Give tasks a bit of time to cleanup.

	n := d.numRunningInstances(instances)
	shouldUnmount := instancesLoaded && n <= 0

	if d.db.Cluster != nil {
		logger.Info("Closing the database")
		err := d.db.Cluster.Close()
		if err != nil {
			logger.Warn("Could not close global database cleanly", logger.Ctx{"err": err})
		}
	}

	if d.db.Node != nil {
		trackError(d.db.Node.Close(), "Close local database")
	}

	if d.gateway != nil {
		trackError(d.gateway.Shutdown(), "Shutdown dqlite")
	}

	if d.endpoints != nil {
		trackError(d.endpoints.Down(), "Shutdown endpoints")
	}

	if shouldUnmount {
		logger.Info("Unmounting temporary filesystems")

		_ = unix.Unmount(shared.VarPath("devlxd"), unix.MNT_DETACH)
		_ = unix.Unmount(shared.VarPath("shmounts"), unix.MNT_DETACH)

		logger.Info("Done unmounting temporary filesystems")
	} else {
		logger.Info("Not unmounting temporary filesystems (instances are still running)")
	}

	if d.seccomp != nil {
		trackError(d.seccomp.Stop(), "Stop seccomp")
	}

	trackError(filesystem.SyncFS(filepath.Join(d.os.VarDir, "database")), "Sync database directory")

	n = len(errs)
	if n > 0 {
		format := "%v"
		if n > 1 {
			format += fmt.Sprint(" (and ", n, " more errors)")
		}

		err = fmt.Errorf(format, errs[0])
	}

	if err != nil {
		logger.Error("Failed cleanly shutting down daemon", logger.Ctx{"err": err})
	}

	return err
}

func (d *Daemon) setupSyslogSocket(enable bool) error {
	// Always cancel the context to ensure that no goroutines leak.
	if d.syslogSocketCancel != nil {
		logger.Debug("Stopping syslog socket")
		d.syslogSocketCancel()
	}

	if !enable {
		return nil
	}

	var ctx context.Context

	ctx, d.syslogSocketCancel = context.WithCancel(d.shutdownCtx)

	logger.Debug("Starting syslog socket")

	err := StartSyslogListener(ctx, d.events)
	if err != nil {
		return err
	}

	return nil
}

// Create a database connection and perform any updates needed.
func initializeDbObject(d *Daemon) error {
	logger.Info("Initializing local database")

	// Hook to run when the local database is created from scratch. It will
	// create the default profile and mark all patches as applied.
	freshHook := func(db *db.Node) error {
		for _, patchName := range patchesGetNames() {
			err := db.MarkPatchAsApplied(patchName)
			if err != nil {
				return err
			}
		}
		return nil
	}

	var err error
	d.db.Node, err = db.OpenNode(filepath.Join(d.os.VarDir, "database"), freshHook)
	if err != nil {
		return fmt.Errorf("Error creating database: %s", err)
	}

	return nil
}

// initializeOIDCVerifier attempts to initialise the [oidc.Verifier] in the background and set it on the [Daemon].
// OIDC initialization can fail because it calls out to the IdP to get endpoint information and JWKs (discovery).
// This is prone to failure, especially if the IdP is deployed within LXD as a VM (e.g. on reboot we need to wait for
// the VM to start).
func initializeOIDCVerifier(d *Daemon) {
	// If no issuer or client ID, then nothing to set up.
	d.globalConfigMu.Lock()
	issuer, clientID, _, _, _, _, _, _ := d.globalConfig.OIDCServer()
	if issuer == "" || clientID == "" {
		d.globalConfigMu.Unlock()
		return
	}

	d.globalConfigMu.Unlock()

	// Anonymous function to initialize the verifier.
	setupOIDC := func() error {
		// Don't attempt to configure the verifier if the daemon is shutting down.
		if d.shutdownCtx.Err() != nil {
			return nil
		}

		// If running in the background, an admin might update the config via /1.0 and the verifier might already be set.
		// If so, nothing to do.
		verifier := d.oidcVerifier.Load()
		if verifier != nil {
			return nil
		}

		// If no issuer or client ID, then nothing to set up. These values may have been unset via /1.0, if so, cancel retries by returning nil.
		d.globalConfigMu.Lock()
		issuer, clientID, clientSecret, scopes, audience, groupsClaim, deviceClientID, emailVerificationClaim := d.globalConfig.OIDCServer()
		if issuer == "" || clientID == "" {
			d.globalConfigMu.Unlock()
			return nil
		}

		d.globalConfigMu.Unlock()

		// Proxy set up (for LXD to reach the IdP).
		httpClientFunc := func() (*http.Client, error) {
			return util.HTTPClient("", d.proxy)
		}

		// Set up session handler and verifier. This will perform OIDC discovery and may fail.
		expiryFunc := func() string {
			d.globalConfigMu.Lock()
			defer d.globalConfigMu.Unlock()
			return d.globalConfig.OIDCSessionExpiry()
		}

		sessionHandler := dbOIDC.NewSessionHandler(d.db.Cluster, d.events, expiryFunc)

		var err error
		verifier, err = oidc.NewVerifier(d.shutdownCtx, issuer, clientID, clientSecret, scopes, audience, groupsClaim, deviceClientID, emailVerificationClaim, d.globalConfig.ClusterUUID(), d.endpoints.NetworkAddress(), d.getCoreAuthSecrets, httpClientFunc, sessionHandler)
		if err != nil {
			return err
		}

		d.oidcVerifier.Store(verifier)
		return nil
	}

	// Start goroutine to handle set up.
	go func() {
		var attemptLimit uint = 14
		algorithm := backoff.Fibonacci(time.Second)
		err := retry.Retry(func(attempt uint) error {
			err := setupOIDC()
			if err != nil {
				if attempt < attemptLimit {
					logger.Warn("Failed applying OIDC configuration", logger.Ctx{"err": err, "attempt": attempt, "retrying_in": algorithm(attempt)})
				} else {
					logger.Error("Failed applying OIDC configuration", logger.Ctx{"err": err, "attempt": attempt})
				}

				return err
			}

			return nil
		}, strategy.Backoff(algorithm), strategy.Limit(attemptLimit))

		if err != nil {
			err = d.db.Cluster.Transaction(d.shutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpsertWarningLocalNode(ctx, "", "", -1, warningtype.OIDCAuthenticationUnavailable, "Failed applying OIDC configuration")
			})
			if err != nil {
				logger.Error("Failed creating warning after failing to apply OIDC configuration", logger.Ctx{"err": err})
			}
		}
	}()
}

// hasMemberStateChanged returns true if the number of members, their addresses or state has changed.
func (d *Daemon) hasMemberStateChanged(heartbeatData *cluster.APIHeartbeat) bool {
	// No previous heartbeat data.
	if d.lastNodeList == nil {
		return true
	}

	// Member count has changed.
	if len(d.lastNodeList.Members) != len(heartbeatData.Members) {
		return true
	}

	// Check for member address or state changes.
	for lastMemberID, lastMember := range d.lastNodeList.Members {
		if heartbeatData.Members[lastMemberID].Address != lastMember.Address {
			return true
		}

		if heartbeatData.Members[lastMemberID].Online != lastMember.Online {
			return true
		}
	}

	return false
}

// heartbeatHandler handles heartbeat requests from other cluster members.
func (d *Daemon) heartbeatHandler(w http.ResponseWriter, r *http.Request, isLeader bool, hbData *cluster.APIHeartbeat) {
	s := d.State()

	var err error

	// Look for time skews.
	now := time.Now().UTC()

	if hbData.Time.Add(5*time.Second).Before(now) || hbData.Time.Add(-5*time.Second).After(now) {
		if !d.timeSkew {
			logger.Warn("Time skew detected between leader and local", logger.Ctx{"leaderTime": hbData.Time, "localTime": now})

			if d.db.Cluster != nil {
				err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
					return tx.UpsertWarningLocalNode(ctx, "", "", -1, warningtype.ClusterTimeSkew, fmt.Sprintf("leaderTime: %s, localTime: %s", hbData.Time, now))
				})
				if err != nil {
					logger.Warn("Failed creating cluster time skew warning", logger.Ctx{"err": err})
				}
			}
		}

		d.timeSkew = true
	} else {
		if d.timeSkew {
			logger.Warn("Time skew resolved")

			if d.db.Cluster != nil {
				err := warnings.ResolveWarningsByLocalNodeAndType(d.db.Cluster, warningtype.ClusterTimeSkew)
				if err != nil {
					logger.Warn("Failed resolving cluster time skew warning", logger.Ctx{"err": err})
				}
			}

			d.timeSkew = false
		}
	}

	// Extract the raft nodes from the heartbeat info.
	raftNodes := make([]db.RaftNode, 0)
	for _, node := range hbData.Members {
		if node.RaftID > 0 {
			raftNodes = append(raftNodes, db.RaftNode{
				ID:      node.RaftID,
				Address: node.Address,
				Role:    db.RaftRole(node.RaftRole),
				Name:    node.Name,
			})
		}
	}

	// Check we have been sent at least 1 raft node before wiping our set.
	if len(raftNodes) <= 0 {
		logger.Error("Empty raft member set received")
		http.Error(w, "400 Empty raft member set received", http.StatusBadRequest)
		return
	}

	// Accept raft node list from any heartbeat type so that we get freshest data quickly.
	logger.Debug("Replace current raft nodes", logger.Ctx{"raftMembers": raftNodes})
	err = d.db.Node.Transaction(context.TODO(), func(ctx context.Context, tx *db.NodeTx) error {
		return tx.ReplaceRaftNodes(raftNodes)
	})
	if err != nil {
		logger.Error("Error updating raft members", logger.Ctx{"err": err})
		http.Error(w, "500 failed updating raft nodes", http.StatusInternalServerError)
		return
	}

	localClusterAddress := s.LocalConfig.ClusterAddress()

	if hbData.FullStateList {
		// If there is an ongoing heartbeat round (and by implication this is the leader), then this could
		// be a problem because it could be broadcasting the stale member state information which in turn
		// could lead to incorrect decisions being made. So calling heartbeatRestart will request any
		// ongoing heartbeat round to cancel itself prematurely and restart another one. If there is no
		// ongoing heartbeat round or this member isn't the leader then this function call is a no-op and
		// will return false. If the heartbeat is restarted, then the heartbeat refresh task will be called
		// at the end of the heartbeat so no need to do it here.
		if !isLeader || !d.gateway.HeartbeatRestart() {
			// Run heartbeat refresh task async so heartbeat response is sent to leader straight away.
			// The heartbeat mode is only set by the leader running the operation, and not by other members receiving it.
			go d.nodeRefreshTask(hbData, isLeader, nil, -1)
		}
	} else {
		if isLeader {
			logger.Error("Partial heartbeat should not be sent to leader")
			http.Error(w, "400 Partial heartbeat should not be sent to leader", http.StatusBadRequest)
			return
		}

		logger.Info("Partial heartbeat received", logger.Ctx{"local": localClusterAddress})
	}
}

// nodeRefreshTask is run when a full state heartbeat is sent (on the leader) or received (by a non-leader member).
// Is is used to check for member state changes and trigger refreshes of the certificate cache and forkdns peers.
// It also triggers member role promotion when run on the isLeader is true.
// When run on the leader, it accepts a list of unavailableMembers that have not responded to the current heartbeat
// round (but may not be considered actually offline at this stage). These unavailable members will not be used for
// role rebalancing.
func (d *Daemon) nodeRefreshTask(heartbeatData *cluster.APIHeartbeat, isLeader bool, unavailableMembers []string, mode cluster.HeartbeatMode) {
	s := d.State()

	// Don't process the heartbeat until we're fully online.
	if d.db.Cluster == nil || d.db.Cluster.GetNodeID() == 0 {
		return
	}

	localClusterAddress := s.LocalConfig.ClusterAddress()

	if !heartbeatData.FullStateList || len(heartbeatData.Members) <= 0 {
		logger.Error("Heartbeat member refresh task called with partial state list", logger.Ctx{"local": localClusterAddress})
		return
	}

	// If the max version of the cluster has changed, check whether we need to upgrade.
	if d.lastNodeList == nil || d.lastNodeList.Version.APIExtensions != heartbeatData.Version.APIExtensions || d.lastNodeList.Version.Schema != heartbeatData.Version.Schema {
		err := cluster.MaybeUpdate(s)
		if err != nil {
			logger.Error("Error updating", logger.Ctx{"err": err})
			return
		}
	}

	stateChangeTaskFailure := false // Records whether any of the state change tasks failed.

	// Handle potential OVN chassis changes.
	err := networkUpdateOVNChassis(s, heartbeatData, localClusterAddress)
	if err != nil {
		stateChangeTaskFailure = true
		logger.Error("Error restarting OVN networks", logger.Ctx{"err": err})
	}

	if d.hasMemberStateChanged(heartbeatData) {
		logger.Info("Cluster member state has changed", logger.Ctx{"local": localClusterAddress})

		// Refresh the identity cache.
		updateIdentityCache(d)

		// Refresh forkdns peers.
		err := networkUpdateForkdnsServersTask(s, heartbeatData)
		if err != nil {
			stateChangeTaskFailure = true
			logger.Error("Error refreshing forkdns", logger.Ctx{"err": err, "local": localClusterAddress})
		}
	}

	// Refresh event listeners from heartbeat members (after certificates refreshed if needed).
	// Run asynchronously so that connecting to remote members doesn't delay other heartbeat tasks.
	wg := sync.WaitGroup{}

	wg.Go(func() {
		cluster.EventsUpdateListeners(d.endpoints, d.db.Cluster, d.serverCert, heartbeatData.Members, d.events.Inject)
	})

	// Only update the node list if there are no state change task failures.
	// If there are failures, then we leave the old state so that we can re-try the tasks again next heartbeat.
	if !stateChangeTaskFailure {
		d.lastNodeList = heartbeatData
	}

	// If we are leader and called from the leader heartbeat send function (unavailableMembers != nil) and there
	// are other members in the cluster, then check if we need to update roles. We do not want to do this if
	// we are called on the leader as part of a notification heartbeat being received from another member.
	if isLeader && unavailableMembers != nil && len(heartbeatData.Members) > 1 {
		offlineMemberIDs := d.handleHeartbeatClusterRoleChanges(heartbeatData, unavailableMembers, localClusterAddress)

		if len(offlineMemberIDs) > 0 {
			// On initial heartbeat, if there are offline nodes (whether part of raft or not) delete any orphaned operations
			// that may be present there. After the initial heartbeat, this is handled by the autoRemoveOrphanedOperationsTask.
			// It can't be performed at startup in case of stale member state, which can lead to operations being erroneously removed.
			if mode == cluster.HeartbeatInitial {
				err = d.db.Cluster.Transaction(d.shutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
					return dbCluster.ClearStaleOperationsFromNodes(ctx, tx.Tx(), offlineMemberIDs...)
				})
				if err != nil {
					logger.Warn("Could not remove orphaned operations from offline members after initial heartbeat round", logger.Ctx{"err": err, "local": localClusterAddress})
				}
			}

			// For any heartbeat, if there are offline cluster members running durable operations, we need to restart them here.
			err = operations.RestartDurableOperationsFromNodes(s.ShutdownCtx, s, offlineMemberIDs...)
			if err != nil {
				logger.Warn("Could not restart durable operations from offline members", logger.Ctx{"err": err, "offlineMemberIDs": offlineMemberIDs})
			}
		}
	}

	wg.Wait()
}

// handleHeartbeatClusterRoleChanges rebalances and upgrades raft roles during leader heartbeat processing and returns offline member IDs.
func (d *Daemon) handleHeartbeatClusterRoleChanges(heartbeatData *cluster.APIHeartbeat, unavailableMembers []string, localClusterAddress string) (offlineMemberIDs []int64) {
	s := d.State()
	isDegraded := false
	hasNodesNotPartOfRaft := false
	hasNonControlPlaneMemberWithDatabaseRole := false
	hasEvacuatedMemberWithDatabaseRole := false
	onlineVoters := int64(0)
	onlineStandbys := int64(0)
	offlineMemberIDs = make([]int64, 0, len(heartbeatData.Members))

	// Build member roles map from heartbeat data.
	memberRoles := make(map[string][]db.ClusterRole, len(heartbeatData.Members))
	var evacuatedMembers []string
	for _, member := range heartbeatData.Members {
		memberRoles[member.Address] = member.Roles
		if member.State == db.ClusterMemberStateEvacuated {
			evacuatedMembers = append(evacuatedMembers, member.Address)
		}
	}

	controlPlaneActive := cluster.IsControlPlaneActive(memberRoles)
	for id, node := range heartbeatData.Members {
		role := db.RaftRole(node.RaftRole)
		if node.Online {
			// Count online members that have voter or stand-by raft role.
			switch role {
			case db.RaftVoter:
				onlineVoters++
			case db.RaftStandBy:
				onlineStandbys++
			}

			if node.RaftID == 0 {
				hasNodesNotPartOfRaft = true
			}

			// Check if an online non-control-plane node currently has a raft role other than spare.
			if controlPlaneActive && !slices.Contains(node.Roles, db.ClusterRoleControlPlane) && role != db.RaftSpare {
				hasNonControlPlaneMemberWithDatabaseRole = true
				logger.Info("Detected non-control-plane member with database role", logger.Ctx{"address": node.Address, "role": role, "local": localClusterAddress})
			}

			if node.State == db.ClusterMemberStateEvacuated && role != db.RaftSpare {
				hasEvacuatedMemberWithDatabaseRole = true
				logger.Info("Detected evacuated member with database role", logger.Ctx{"address": node.Address, "role": role, "local": localClusterAddress})
			}
		} else {
			offlineMemberIDs = append(offlineMemberIDs, id)
			if role != db.RaftSpare {
				isDegraded = true // Offline member that has voter or stand-by raft role.
			}
		}
	}

	maxVoters := s.GlobalConfig.MaxVoters()
	maxStandBy := s.GlobalConfig.MaxStandBy()
	needsRebalance := isDegraded || onlineVoters != maxVoters || onlineStandbys != maxStandBy || hasNonControlPlaneMemberWithDatabaseRole || hasEvacuatedMemberWithDatabaseRole

	if !needsRebalance && !hasNodesNotPartOfRaft {
		return offlineMemberIDs
	}

	d.clusterMembershipMutex.Lock()
	defer d.clusterMembershipMutex.Unlock()

	// If there are offline members that have voter or stand-by database roles, let's see if we can replace them with spare ones.
	if needsRebalance {
		logger.Debug("Rebalancing member roles in heartbeat", logger.Ctx{"local": localClusterAddress})
		err := rebalanceMemberRoles(context.Background(), s, d.gateway, unavailableMembers, memberRoles, evacuatedMembers)
		if err != nil && !errors.Is(err, cluster.ErrNotLeader) {
			logger.Warn("Could not rebalance cluster member roles", logger.Ctx{"err": err, "local": localClusterAddress})
		}
	}

	// If we don't have enough voters or standbys, let's see if we can upgrade some member.
	if hasNodesNotPartOfRaft {
		logger.Debug("Upgrading members without raft role in heartbeat", logger.Ctx{"local": localClusterAddress})
		err := upgradeNodesWithoutRaftRole(s, d.gateway)
		if err != nil && !errors.Is(err, cluster.ErrNotLeader) {
			logger.Warn("Failed upgrading raft roles", logger.Ctx{"err": err, "local": localClusterAddress})
		}
	}

	return offlineMemberIDs
}

// runWithBackoff calls fn after progressively increasing delays (starting at start,
// incrementing by step each iteration, capped at maxDelay). It stops when fn returns true or
// ctx is done.
func runWithBackoff(ctx context.Context, start, step, maxDelay time.Duration, fn func() bool) {
	delay := start

	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !t.Stop() {
				<-t.C
			}

			return
		case <-t.C:
		}

		if fn() {
			return
		}

		delay += step
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}
