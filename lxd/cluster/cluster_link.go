package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/version"
)

// CheckClusterLinkCertificate checks the cluster certificate at each address and ensures every reachable address matches the provided fingerprint.
// If a valid, consistent cluster certificate is found, it is returned with the first address at which it was found. Unreachable addresses are tolerated
// so long as at least one address is reachable and no reachable address presents a different certificate.
func CheckClusterLinkCertificate(ctx context.Context, addresses []string, fingerprint string, userAgent string) (*x509.Certificate, string, error) {
	type result struct {
		cert    *x509.Certificate
		address string
	}

	if len(addresses) == 0 {
		return nil, "", errors.New("Failed checking cluster link certificate: no addresses provided")
	}

	_, ok := ctx.Deadline()
	if !ok {
		// Set default timeout of 30s if no deadline context provided.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}

	// Pass context to the goroutines.
	g, ctx := errgroup.WithContext(ctx)

	var mu sync.Mutex
	var once sync.Once
	var firstResult result
	var errs []error
	for _, address := range addresses {
		networkAddress := util.CanonicalNetworkAddress(address, shared.HTTPSDefaultPort)
		u, err := url.Parse("https://" + networkAddress)
		if err != nil {
			return nil, "", fmt.Errorf("Invalid URL for address %q: %w", address, err)
		}

		if u.Host == "" {
			return nil, "", fmt.Errorf("Invalid URL for address %q: empty host", address)
		}

		// Launch a goroutine for each address.
		g.Go(func() error {
			// Try to retrieve the remote certificate.
			cert, err := shared.GetRemoteCertificate(ctx, u.String(), userAgent)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("Failed retrieving certificate from %q: %w", address, err))
				mu.Unlock()
				return nil
			}

			// Check that the certificate fingerprint matches the provided fingerprint.
			certDigest := shared.CertFingerprint(cert)
			if fingerprint != certDigest {
				mu.Lock()
				errs = append(errs, fmt.Errorf("Certificate fingerprint mismatch for address %q", address))
				mu.Unlock()
				return nil
			}

			// Confirm the address is actually serving the LXD API before trusting its certificate.
			err = VerifyClusterLinkServer(ctx, networkAddress, cert, userAgent)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("Failed verifying %q is a LXD server: %w", address, err))
				mu.Unlock()
				return nil
			}

			once.Do(func() {
				firstResult = result{cert: cert, address: address}
			})
			return nil
		})
	}

	err := g.Wait()
	if err != nil {
		return nil, "", err
	}

	if firstResult.cert != nil {
		return firstResult.cert, firstResult.address, nil
	}

	return nil, "", fmt.Errorf("Failed retrieving cluster certificate from any address: %w", errors.Join(errs...))
}

// VerifyClusterLinkServer confirms that the given address is actually serving the LXD API by connecting
// with the pinned certificate (without presenting a client certificate) and querying the /1.0 endpoint.
// This guards against pinning the certificate of an arbitrary HTTPS server that isn't a LXD server.
func VerifyClusterLinkServer(ctx context.Context, address string, cert *x509.Certificate, userAgent string) error {
	certStr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))

	// SkipGetServer avoids the implicit /1.0 request ConnectLXDWithContext would otherwise make, so
	// the explicit query below is the only round trip and its error message is the one reported.
	client, err := lxd.ConnectLXDWithContext(ctx, "https://"+address, &lxd.ConnectionArgs{
		TLSServerCert: certStr,
		UserAgent:     userAgent,
		SkipGetServer: true,
	})
	if err != nil {
		return fmt.Errorf("Failed connecting to %q: %w", address, err)
	}

	// CheckClusterLinkCertificate calls this once per address, so leaving the transport open would
	// accumulate idle connections on every address refresh cycle.
	defer client.Disconnect()

	_, _, err = client.GetServer()
	if err != nil {
		return fmt.Errorf("Failed retrieving server information from %q: %w", address, err)
	}

	return nil
}

// memberDialTarget describes a single cluster member address to dial as part of a parallel
// connection attempt. The ctx governs the attempt's lifetime, url is the full https URL to connect
// to, and address is the original address used to identify the attempt and to wrap its error.
type memberDialTarget struct {
	ctx     context.Context
	url     string
	address string
}

// memberConnection is the outcome of a single parallel connection attempt started by
// dialClusterMembers. index is the position of the target in the input slice, address is its
// original address, and err carries the raw connection error (nil on success) for the caller to
// wrap with its own message.
type memberConnection struct {
	index   int
	client  lxd.InstanceServer
	address string
	err     error
}

// dialClusterMembers starts a connection attempt for every given target in parallel and returns a
// buffered channel that receives one memberConnection per target as the attempts complete. Each
// target is dialed using its own context, so callers control the lifetime of every attempt (for
// example by sharing a single context across all of them or by cancelling the losing attempts once
// one has succeeded). The channel is buffered to hold every result, so the goroutines never block
// and callers may stop reading early without leaking them.
func dialClusterMembers(targets []memberDialTarget, args *lxd.ConnectionArgs) <-chan memberConnection {
	resultCh := make(chan memberConnection, len(targets))
	for i, target := range targets {
		go func() {
			client, err := lxd.ConnectLXDWithContext(target.ctx, target.url, args)
			resultCh <- memberConnection{index: i, client: client, address: target.address, err: err}
		}()
	}

	return resultCh
}

// GetNextMemberClient starts a connection attempt against every given address in parallel and returns
// a generator handing out the connected clients in the order in which they became available.
//
// The first call to the generator returns as soon as any address connects, without waiting for the
// slower attempts. Those attempts are kept running, so a subsequent call (used to retry an operation
// against another cluster member) hands out the next client without opening any new connection. Each
// client is returned at most once. Once no client is left the generator returns an error which wraps
// the failures of all addresses that could not be connected to.
//
// The returned cleanup function must be called once the caller is done with every handed out client.
// It aborts the outstanding attempts and disconnects all clients, including the ones already returned.
func GetNextMemberClient(ctx context.Context, addresses []string, args *lxd.ConnectionArgs) (next func() (lxd.InstanceServer, string, error), cleanup func()) {
	// Each attempt shares one cancelable context which is only canceled by the cleanup function, as the
	// clients handed out by the generator keep using it for their subsequent requests.
	connCtx, cancel := context.WithCancel(ctx)

	targets := make([]memberDialTarget, 0, len(addresses))
	for _, address := range addresses {
		fullAddress := "https://" + util.CanonicalNetworkAddress(address, shared.HTTPSDefaultPort)
		targets = append(targets, memberDialTarget{ctx: connCtx, url: fullAddress, address: address})
	}

	resultCh := dialClusterMembers(targets, args)

	var mu sync.Mutex
	var handedOut []lxd.InstanceServer
	var errs []error
	pending := len(addresses)

	next = func() (lxd.InstanceServer, string, error) {
		mu.Lock()
		defer mu.Unlock()

		for pending > 0 {
			result := <-resultCh
			pending--

			if result.err != nil {
				errs = append(errs, fmt.Errorf("Failed connecting to remote cluster address %q: %w", result.address, result.err))
				continue
			}

			handedOut = append(handedOut, result.client)

			return result.client, result.address, nil
		}

		var zero lxd.InstanceServer
		err := errors.New("Failed connecting to any remaining cluster member")
		if len(errs) > 0 {
			err = fmt.Errorf("%w: %w", err, errors.Join(errs...))
		}

		return zero, "", err
	}

	cleanup = func() {
		cancel()

		mu.Lock()
		defer mu.Unlock()

		for _, client := range handedOut {
			client.Disconnect()
		}

		handedOut = nil

		remaining := pending
		pending = 0

		// Drain the attempts that were never handed out so that any client which connected in the
		// meantime gets disconnected instead of being leaked. This runs in the background because an
		// attempt may still take a moment to notice its canceled context.
		go func() {
			for range remaining {
				result := <-resultCh
				if result.err == nil {
					result.client.Disconnect()
				}
			}
		}()
	}

	return next, cleanup
}

// GetClusterLinkConnectionArgs builds connection args for cluster-to-cluster communication.
func GetClusterLinkConnectionArgs(clusterCert *shared.CertInfo, targetCert *x509.Certificate) (*lxd.ConnectionArgs, error) {
	privateKey, err := clusterCert.PrivateKeyPEM()
	if err != nil {
		return nil, err
	}

	targetCertStr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: targetCert.Raw}))

	return &lxd.ConnectionArgs{
		TLSClientCert: string(clusterCert.PublicKey()),
		TLSClientKey:  string(privateKey),
		TLSServerCert: targetCertStr,
		UserAgent:     version.UserAgent,
	}, nil
}

// GetPublicClusterLinkConnectionArgs builds connection args for public cluster links.
// No client certificate is presented; only the server certificate is pinned.
func GetPublicClusterLinkConnectionArgs(targetCert *x509.Certificate) *lxd.ConnectionArgs {
	targetCertStr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: targetCert.Raw}))

	return &lxd.ConnectionArgs{
		TLSServerCert: targetCertStr,
		UserAgent:     version.UserAgent,
	}
}

// LoadClusterLinkAndCert loads a cluster link by name and returns its database ID, API representation, and the parsed TLS certificate.
// For bidirectional links the certificate is loaded via the associated identity; for links with no associated identity
// (unidirectional and public) it is loaded from cluster_links_certificates.
func LoadClusterLinkAndCert(ctx context.Context, tx *sql.Tx, name string) (id int64, clusterLink *api.ClusterLink, cert *x509.Certificate, err error) {
	dbLink, err := dbCluster.GetClusterLink(ctx, tx, name)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("Failed loading cluster link %q: %w", name, err)
	}

	config, err := dbCluster.ClusterLinksConfigStore().GetByEntityIDs(ctx, tx, dbLink.ID)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("Failed loading cluster link config: %w", err)
	}

	clusterLink = dbLink.ToAPI(config)

	var pemCert string
	if dbLink.IdentityID != nil {
		// Bidirectional: cert is stored via the identity.
		identity, err := dbCluster.GetIdentityByID(ctx, tx, *dbLink.IdentityID)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("Failed loading cluster link identity: %w", err)
		}

		certs, err := dbCluster.GetIdentitiesPEMCertificates(ctx, tx, &identity.ID)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("Failed loading cluster link certificate: %w", err)
		}

		if len(certs[identity.ID]) == 0 {
			return 0, nil, nil, fmt.Errorf("No certificate found for cluster link identity %q", identity.Name)
		}

		pemCert = certs[identity.ID][0]
	} else {
		// No associated identity (unidirectional or public): cert is stored directly in cluster_links_certificates.
		pemCert, err = dbCluster.GetClusterLinkPEMCertificate(ctx, tx, dbLink.ID)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("Failed loading cluster link certificate: %w", err)
		}
	}

	cert, err = shared.ParseCert([]byte(pemCert))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("Failed parsing certificate for cluster link %q: %w", dbLink.Name, err)
	}

	return dbLink.ID, clusterLink, cert, nil
}

// ConnectCluster connects to a linked cluster using the provided connection args, trying all addresses in parallel and returning the first successful connection.
func ConnectCluster(ctx context.Context, clusterLink api.ClusterLink, args *lxd.ConnectionArgs) (lxd.InstanceServer, error) {
	// Pending or otherwise incomplete cluster links have no bootstrap addresses yet. Report that
	// distinctly rather than as ErrClusterLinkUnreachable, so callers that tolerate an offline
	// linked cluster do not silently accept a misconfigured link as one that has gone away.
	addresses := shared.SplitNTrimSpace(clusterLink.Config["volatile.addresses"], ",", -1, true)
	if len(addresses) == 0 {
		return nil, fmt.Errorf("Cluster link %q has no known addresses", clusterLink.Name)
	}

	// Start a connection attempt to every address concurrently. Each attempt gets its own
	// cancelable context so the losing attempts can be aborted once one of them succeeds.
	// The winning client keeps its context as it is used for all of its subsequent requests.
	targets := make([]memberDialTarget, len(addresses))
	cancels := make([]context.CancelFunc, len(addresses))
	for i, address := range addresses {
		connCtx, cancel := context.WithCancel(ctx)
		cancels[i] = cancel
		targets[i] = memberDialTarget{ctx: connCtx, url: "https://" + address, address: address}
	}

	resultCh := dialClusterMembers(targets, args)

	// Return the first successful connection. The losing attempts are canceled and their
	// results drained in the background so that any client which connected in the meantime
	// gets disconnected instead of being leaked.
	var errs []error
	for i := range addresses {
		r := <-resultCh
		if r.err != nil {
			cancels[r.index]()
			errs = append(errs, fmt.Errorf("Failed connecting to %q: %w", r.address, r.err))
			continue
		}

		for j, cancel := range cancels {
			if j != r.index {
				cancel()
			}
		}

		remaining := len(addresses) - i - 1
		if remaining > 0 {
			go func() {
				for range remaining {
					extra := <-resultCh
					if extra.err == nil {
						extra.client.Disconnect()
					}
				}
			}()
		}

		return r.client, nil
	}

	// Only report the cluster as unreachable when every address failed for a reachability reason.
	// If any address answered and rejected us, the cluster is up and the caller must not treat it
	// as having gone away.
	joined := errors.Join(errs...)
	for _, e := range errs {
		if !isUnreachableError(e) {
			return nil, fmt.Errorf("Failed connecting to any address of cluster link %q: %w", clusterLink.Name, joined)
		}
	}

	return nil, fmt.Errorf("%w: Failed connecting to any address of cluster link %q: %w", ErrClusterLinkUnreachable, clusterLink.Name, joined)
}

// isUnreachableError reports whether err means the cluster could not be contacted at all, as
// opposed to one that answered and rejected us. ConnectLXD requests GET /1.0 before returning, so
// its errors cover the whole exchange rather than just the dial.
//
// It is deliberately conservative: only recognized dial-level failures qualify, so an unrecognized
// error fails a promotion rather than silently allowing one against a cluster that is still
// running as leader.
func isUnreachableError(err error) bool {
	// Check certificate failures first. A TLS error arrives wrapped in *url.Error, which itself
	// satisfies net.Error, so a looser check would misclassify a cluster that answered with a bad
	// certificate as unreachable.
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &authErr) || errors.As(err, &invalidErr) {
		return false
	}

	opErr, ok := errors.AsType[*net.OpError](err)
	if ok {
		// A TLS alert means the remote end answered, so the cluster has not gone away.
		return opErr.Op != "remote error"
	}

	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) || errors.Is(err, context.DeadlineExceeded)
}

// ErrClusterLinkUnreachable is returned by [ConnectCluster] when none of the cluster link's
// addresses could be reached. Callers that tolerate offline clusters (such as disaster recovery
// paths) can check for it with [errors.Is].
var ErrClusterLinkUnreachable = errors.New("Cluster link is unreachable")

// ConnectClusterLinkByName loads the cluster link with the given name and connects to it.
// If the link cannot be loaded the returned error describes the failure; if the link is loaded but
// no address responds, the returned error wraps [ErrClusterLinkUnreachable].
func ConnectClusterLinkByName(ctx context.Context, s *state.State, name string) (lxd.InstanceServer, error) {
	var clusterLink *api.ClusterLink
	var targetCert *x509.Certificate
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		_, clusterLink, targetCert, err = LoadClusterLinkAndCert(ctx, tx.Tx(), name)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("Failed loading cluster link %q: %w", name, err)
	}

	var args *lxd.ConnectionArgs
	if clusterLink.Type == api.ClusterLinkTypePublic {
		args = GetPublicClusterLinkConnectionArgs(targetCert)
	} else {
		args, err = GetClusterLinkConnectionArgs(s.Endpoints.NetworkCert(), targetCert)
		if err != nil {
			return nil, err
		}
	}

	return ConnectCluster(ctx, *clusterLink, args)
}

// ConnectClusterLink establishes a connection to the linked cluster identified by name.
// It returns a nil client when the link has no bootstrap addresses yet (e.g. a pending or
// otherwise incomplete link), in which case there is nothing to connect to.
// The caller owns the returned client and is responsible for disconnecting it.
func ConnectClusterLink(ctx context.Context, s *state.State, name string) (lxd.InstanceServer, error) {
	var clusterLink *api.ClusterLink
	var targetCert *x509.Certificate
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		_, clusterLink, targetCert, err = LoadClusterLinkAndCert(ctx, tx.Tx(), name)
		return err
	})
	if err != nil {
		return nil, err
	}

	addresses := shared.SplitNTrimSpace(clusterLink.Config["volatile.addresses"], ",", -1, true)
	if len(addresses) == 0 {
		// Pending or otherwise incomplete cluster links do not have bootstrap addresses yet,
		// so there is nothing to connect to and we should avoid logging connection failures.
		return nil, nil
	}

	var args *lxd.ConnectionArgs
	if api.ClusterLinkTypePresentsClientCertificate(clusterLink.Type) {
		clusterCert := s.Endpoints.NetworkCert()
		args, err = GetClusterLinkConnectionArgs(clusterCert, targetCert)
		if err != nil {
			return nil, err
		}
	} else {
		args = GetPublicClusterLinkConnectionArgs(targetCert)
	}

	targetClient, err := ConnectCluster(ctx, *clusterLink, args)
	if err != nil {
		return nil, fmt.Errorf("Failed connecting to target cluster link: %w", err)
	}

	return targetClient, nil
}

// RefreshClusterLinkVolatileAddresses refreshes the volatile addresses of a cluster link.
// It uses the provided targetClient to retrieve the linked cluster's current cluster members.
// If the addresses have changed, [CheckClusterLinkCertificate] is called to ensure the cluster
// certificate remains valid. The caller must supply a connected targetClient (see
// [ConnectClusterLink]), retains ownership of it, and remains responsible for disconnecting it.
func RefreshClusterLinkVolatileAddresses(ctx context.Context, s *state.State, name string, targetClient lxd.InstanceServer) error {
	// Fetch the cluster link and identity cert in a single transaction so we have everything needed
	// for cert validation without any further DB queries.
	var clusterLink *api.ClusterLink
	var clusterLinkID int64
	var targetCert *x509.Certificate
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		clusterLinkID, clusterLink, targetCert, err = LoadClusterLinkAndCert(ctx, tx.Tx(), name)
		return err
	})
	if err != nil {
		return err
	}

	addresses := shared.SplitNTrimSpace(clusterLink.Config["volatile.addresses"], ",", -1, true)
	clusterLinkTypePresentsClientCertificate := api.ClusterLinkTypePresentsClientCertificate(clusterLink.Type)

	// Get cluster UUID.
	UUIDChanged := false
	currentClusterUUID := clusterLink.Config["volatile.uuid"]
	serverInfo, _, err := targetClient.GetServer()
	if err != nil {
		return fmt.Errorf("Failed getting server information from target cluster: %w", err)
	}

	targetClusterUUID, ok := serverInfo.Config["volatile.uuid"].(string)
	if ok && currentClusterUUID != targetClusterUUID {
		if currentClusterUUID != "" {
			logger.Warn("Cluster link UUID changed", logger.Ctx{"clusterLink": name, "oldUUID": currentClusterUUID, "newUUID": targetClusterUUID})
		}

		clusterLink.Config["volatile.uuid"] = targetClusterUUID
		UUIDChanged = true
	}

	// We are not presenting a certificate so we cannot authenticate to the linked cluster to get any more details.
	if !clusterLinkTypePresentsClientCertificate {
		return nil
	}

	// Get cluster members from the target cluster.
	targetClusterMembers, err := targetClient.GetClusterMembers()
	if err != nil {
		return fmt.Errorf("Failed getting cluster members from target cluster: %w", err)
	}

	newAddresses := make([]string, 0, len(targetClusterMembers))
	for _, clusterMember := range targetClusterMembers {
		if clusterMember.URL == "" {
			continue
		}

		newAddresses = append(newAddresses, strings.TrimPrefix(clusterMember.URL, "https://"))
	}

	if !addressSetChanged(addresses, newAddresses) && !UUIDChanged {
		return nil
	}

	// Validate the cluster link certificate against the new addresses using the cert we already hold.
	_, _, err = CheckClusterLinkCertificate(ctx, newAddresses, shared.CertFingerprint(targetCert), version.UserAgent)
	if err != nil {
		return fmt.Errorf("Failed validating cluster link certificate: %w", err)
	}

	clusterLink.Config["volatile.addresses"] = strings.Join(newAddresses, ",")

	// Update the cluster link config in the database.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return dbCluster.ClusterLinksConfigStore().Set(ctx, tx.Tx(), clusterLinkID, clusterLink.Config)
	})
	if err != nil {
		return fmt.Errorf("Failed updating cluster link config: %w", err)
	}

	return nil
}

// addressSetChanged returns true if the two address slices differ in their set of values, regardless of order.
func addressSetChanged(current []string, updated []string) bool {
	if len(current) != len(updated) {
		return true
	}

	currentSet := make(map[string]struct{}, len(current))
	for _, addr := range current {
		currentSet[addr] = struct{}{}
	}

	for _, addr := range updated {
		_, ok := currentSet[addr]
		if !ok {
			return true
		}
	}

	return false
}
