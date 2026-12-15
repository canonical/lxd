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
		ctx, cancel = context.WithTimeout(ctx, time.Duration(30*time.Second))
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

// GetClusterLinkConnectionArgs builds connection args for cluster-to-cluster communication.
func GetClusterLinkConnectionArgs(clusterCert *shared.CertInfo, targetCert *x509.Certificate) *lxd.ConnectionArgs {
	targetCertStr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: targetCert.Raw}))

	return &lxd.ConnectionArgs{
		TLSClientCert: string(clusterCert.PublicKey()),
		TLSClientKey:  string(clusterCert.PrivateKey()),
		TLSServerCert: targetCertStr,
		UserAgent:     version.UserAgent,
	}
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

// ConnectCluster connects to a linked cluster using the provided connection args, trying each address until one succeeds.
func ConnectCluster(ctx context.Context, clusterLink api.ClusterLink, args *lxd.ConnectionArgs) (lxd.InstanceServer, error) {
	// Pending or otherwise incomplete cluster links have no bootstrap addresses yet. Report that
	// distinctly rather than as ErrClusterLinkUnreachable, so callers that tolerate an offline
	// linked cluster do not silently accept a misconfigured link as one that has gone away.
	addresses := shared.SplitNTrimSpace(clusterLink.Config["volatile.addresses"], ",", -1, true)
	if len(addresses) == 0 {
		return nil, fmt.Errorf("Cluster link %q has no known addresses", clusterLink.Name)
	}

	var errs []error
	for _, address := range addresses {
		client, err := lxd.ConnectLXDWithContext(ctx, "https://"+address, args)
		if err != nil {
			errs = append(errs, fmt.Errorf("Failed connecting to %q: %w", address, err))
			continue
		}

		return client, nil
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

	var opErr *net.OpError
	if errors.As(err, &opErr) {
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
		args = GetClusterLinkConnectionArgs(s.Endpoints.NetworkCert(), targetCert)
	}

	return ConnectCluster(ctx, *clusterLink, args)
}

// RefreshClusterLinkVolatileAddresses refreshes the volatile addresses of a cluster link.
// It connects to the linked cluster and retrieves its current cluster members. If the addresses
// have changed, [CheckClusterLinkCertificate] is called to ensure the cluster certificate remains valid.
func RefreshClusterLinkVolatileAddresses(ctx context.Context, s *state.State, name string) error {
	// Fetch the cluster link and identity cert in a single transaction so we have everything needed
	// for connecting and cert validation without any further DB queries.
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
	if len(addresses) == 0 {
		// Pending or otherwise incomplete cluster links do not have bootstrap addresses yet,
		// so there is nothing to refresh and we should avoid logging connection failures.
		return nil
	}

	var args *lxd.ConnectionArgs
	clusterLinkTypePresentsClientCertificate := api.ClusterLinkTypePresentsClientCertificate(clusterLink.Type)
	if clusterLinkTypePresentsClientCertificate {
		clusterCert := s.Endpoints.NetworkCert()
		args = GetClusterLinkConnectionArgs(clusterCert, targetCert)
	} else {
		args = GetPublicClusterLinkConnectionArgs(targetCert)
	}

	targetClient, err := ConnectCluster(ctx, *clusterLink, args)
	if err != nil {
		return fmt.Errorf("Failed connecting to target cluster link: %w", err)
	}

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
