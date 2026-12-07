package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
)

// errPushTargetNotClusterLink is the only reason a client gets when the push target does not match a cluster link,
// so the response does not tell which links exist or where their members are.
var errPushTargetNotClusterLink = errors.New("Target is not a member of a configured cluster link")

// AllowRestrictedPushMigration allows a push mode migration from a restricted project only when the target is a
// member of a configured cluster link, so this server connects only to a destination that the server admin set up.
func AllowRestrictedPushMigration(ctx context.Context, s *state.State, operationURL string, certificatePEM string) error {
	address, fingerprint, err := parsePushTarget(operationURL, certificatePEM)
	if err != nil {
		return err
	}

	linkName, addressKnown, err := findPushTargetLink(ctx, s, address, fingerprint)
	if err != nil {
		return err
	}

	if linkName == "" {
		return errPushTargetNotClusterLink
	}

	if addressKnown {
		return nil
	}

	// The target can be a member that joined the linked cluster after the last refresh of the link addresses.
	err = refreshClusterLinkAddresses(ctx, s, linkName)
	if err != nil {
		logger.Debug("Failed refreshing cluster link addresses for a push migration target", logger.Ctx{"clusterLink": linkName, "err": err})
		return errPushTargetNotClusterLink
	}

	_, addressKnown, err = findPushTargetLink(ctx, s, address, fingerprint)
	if err != nil {
		return err
	}

	if !addressKnown {
		return errPushTargetNotClusterLink
	}

	return nil
}

// findPushTargetLink loads the configured cluster links in one transaction and matches the push target against them.
func findPushTargetLink(ctx context.Context, s *state.State, address string, fingerprint string) (string, bool, error) {
	var linkName string
	var addressKnown bool
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		links, err := dbCluster.GetClusterLinks(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading cluster links: %w", err)
		}

		linkConfigs, err := dbCluster.ClusterLinksConfigStore().GetAll(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading cluster link config: %w", err)
		}

		linkFingerprints, err := dbCluster.GetClusterLinkCertificateFingerprints(ctx, tx.Tx())
		if err != nil {
			return err
		}

		linkName, addressKnown = matchPushTargetLink(links, linkConfigs, linkFingerprints, address, fingerprint)

		return nil
	})
	if err != nil {
		return "", false, err
	}

	return linkName, addressKnown, nil
}

// pushTargetRefreshTimeout limits the time a push migration request spends on a refresh of the member addresses
// of a cluster link.
const pushTargetRefreshTimeout = 30 * time.Second

// refreshClusterLinkAddresses refreshes the known member addresses of a cluster link from the linked cluster.
func refreshClusterLinkAddresses(ctx context.Context, s *state.State, name string) error {
	ctx, cancel := context.WithTimeout(ctx, pushTargetRefreshTimeout)
	defer cancel()

	client, err := ConnectClusterLink(ctx, s, name)
	if err != nil {
		return err
	}

	if client == nil {
		return nil
	}

	defer client.Disconnect()

	return RefreshClusterLinkVolatileAddresses(ctx, s, name, client)
}

// parsePushTarget returns the host and port of the target operation URL and the fingerprint of the target
// certificate of a push migration request.
func parsePushTarget(operationURL string, certificatePEM string) (address string, fingerprint string, err error) {
	// The migration source removes the literal "https://" prefix from the URL, so the scheme check is case-sensitive.
	if !strings.HasPrefix(operationURL, "https://") {
		return "", "", errors.New("Target operation URL must be an https URL with a host")
	}

	u, err := url.Parse(operationURL)
	if err != nil {
		return "", "", fmt.Errorf("Invalid target operation URL: %w", err)
	}

	if u.Host == "" {
		return "", "", errors.New("Target operation URL must be an https URL with a host")
	}

	fingerprint, err = shared.CertFingerprintStr(certificatePEM)
	if err != nil {
		return "", "", fmt.Errorf("Invalid target certificate: %w", err)
	}

	return u.Host, fingerprint, nil
}

// matchPushTargetLink returns the name of the cluster link whose certificate has the fingerprint and whether the
// address is a known member address of that link. The name is empty when no link has the certificate.
func matchPushTargetLink(links []dbCluster.ClusterLinkRow, linkConfigs map[int64]map[string]string, linkFingerprints map[int64][]string, address string, fingerprint string) (string, bool) {
	for _, link := range links {
		if !slices.Contains(linkFingerprints[link.ID], fingerprint) {
			continue
		}

		addresses := shared.SplitNTrimSpace(linkConfigs[link.ID]["volatile.addresses"], ",", -1, true)

		return link.Name, slices.Contains(addresses, address)
	}

	return "", false
}
