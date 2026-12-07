package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"

	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/shared"
)

// A push target is the host of an https operation URL and the fingerprint of a valid certificate.
func TestParsePushTarget(t *testing.T) {
	cert := shared.TestingKeyPair()
	certPEM := string(cert.PublicKey())

	address, fingerprint, err := parsePushTarget("https://10.0.0.1:8443/1.0/operations/abc", certPEM)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1:8443", address)
	require.Equal(t, cert.Fingerprint(), fingerprint)

	_, _, err = parsePushTarget("http://10.0.0.1:8443/1.0/operations/abc", certPEM)
	require.ErrorContains(t, err, "https")

	// The scheme must match the literal prefix that the migration source removes.
	_, _, err = parsePushTarget("HTTPS://10.0.0.1:8443/1.0/operations/abc", certPEM)
	require.ErrorContains(t, err, "https")

	_, _, err = parsePushTarget("https:///1.0/operations/abc", certPEM)
	require.ErrorContains(t, err, "host")

	_, _, err = parsePushTarget("https://10.0.0.1:8443/1.0/operations/abc", "not a certificate")
	require.ErrorContains(t, err, "Invalid target certificate")
}

// A target matches a cluster link by certificate fingerprint, and its address must be one of the link addresses.
func TestMatchPushTargetLink(t *testing.T) {
	links := []dbCluster.ClusterLinkRow{
		{ID: 1, Name: "lxd2"},
		{ID: 2, Name: "pending"},
	}

	linkConfigs := map[int64]map[string]string{
		1: {"volatile.addresses": "10.0.0.1:8443, 10.0.0.2:8443"},
	}

	linkFingerprints := map[int64][]string{
		1: {"aaa", "bbb"},
		2: {"ccc"},
	}

	name, known := matchPushTargetLink(links, linkConfigs, linkFingerprints, "10.0.0.2:8443", "bbb")
	require.Equal(t, "lxd2", name)
	require.True(t, known)

	name, known = matchPushTargetLink(links, linkConfigs, linkFingerprints, "10.0.0.9:8443", "aaa")
	require.Equal(t, "lxd2", name)
	require.False(t, known)

	// A link without addresses matches by certificate but has no known address.
	name, known = matchPushTargetLink(links, linkConfigs, linkFingerprints, "10.0.0.1:8443", "ccc")
	require.Equal(t, "pending", name)
	require.False(t, known)

	name, known = matchPushTargetLink(links, linkConfigs, linkFingerprints, "10.0.0.1:8443", "zzz")
	require.Empty(t, name)
	require.False(t, known)

	name, known = matchPushTargetLink(nil, nil, nil, "10.0.0.1:8443", "aaa")
	require.Empty(t, name)
	require.False(t, known)
}
