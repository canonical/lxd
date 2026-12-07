package cluster

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/shared"
)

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
