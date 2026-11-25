package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
)

// certWithKey issues a self-signed certificate for the given key. Two certificates issued for the same key share the
// same DER-encoded SubjectPublicKeyInfo while differing in their overall encoding and fingerprint.
func certWithKey(t *testing.T, key *ecdsa.PrivateKey, serial int64) *x509.Certificate {
	t.Helper()

	template := x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert
}

func TestHasClientOrMetricsCertWithKey(t *testing.T) {
	keyA, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	keyB, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	keyC, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	keyD, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	clientCert := certWithKey(t, keyA, 1)
	// A second certificate for the same key, standing in for a re-encoded certificate: different fingerprint, same
	// public key.
	clientCertReEncoded := certWithKey(t, keyA, 2)
	metricsCert := certWithKey(t, keyB, 3)
	serverCert := certWithKey(t, keyC, 4)
	unknownCert := certWithKey(t, keyD, 5)

	entry := func(identityType string, cert *x509.Certificate) CacheEntry {
		return CacheEntry{
			Identifier:           shared.CertFingerprint(cert),
			Name:                 identityType,
			AuthenticationMethod: api.AuthenticationMethodTLS,
			IdentityType:         identityType,
			Certificate:          cert,
		}
	}

	cache := &Cache{}
	err = cache.ReplaceAll([]CacheEntry{
		entry(api.IdentityTypeCertificateClientRestricted, clientCert),
		entry(api.IdentityTypeCertificateMetricsRestricted, metricsCert),
		entry(api.IdentityTypeCertificateServer, serverCert),
	}, nil)
	require.NoError(t, err)

	tests := []struct {
		name string
		spki []byte
		want bool
	}{
		{
			name: "exact client certificate key matches",
			spki: clientCert.RawSubjectPublicKeyInfo,
			want: true,
		},
		{
			name: "re-encoded client certificate key matches",
			spki: clientCertReEncoded.RawSubjectPublicKeyInfo,
			want: true,
		},
		{
			name: "metrics certificate key matches",
			spki: metricsCert.RawSubjectPublicKeyInfo,
			want: true,
		},
		{
			name: "server certificate key does not match",
			spki: serverCert.RawSubjectPublicKeyInfo,
			want: false,
		},
		{
			name: "unknown key does not match",
			spki: unknownCert.RawSubjectPublicKeyInfo,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, cache.HasClientOrMetricsCertWithKey(tc.spki))
		})
	}

	// An empty cache never matches.
	empty := &Cache{}
	require.False(t, empty.HasClientOrMetricsCertWithKey(clientCert.RawSubjectPublicKeyInfo))
}
