package util

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
)

func TestCheckCASignatureCRL(t *testing.T) {
	now := time.Now()

	newCA := func(name string) (*x509.Certificate, ed25519.PrivateKey) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		template := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: name},
			NotBefore:             now.Add(-24 * time.Hour),
			NotAfter:              now.Add(24 * time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}

		der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
		require.NoError(t, err)

		cert, err := x509.ParseCertificate(der)
		require.NoError(t, err)

		return cert, key
	}

	ca, caKey := newCA("Test CA")

	clientPublicKey, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	clientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "Test client"},
		NotBefore:    now.Add(-24 * time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, ca, clientPublicKey, caKey)
	require.NoError(t, err)

	client, err := x509.ParseCertificate(clientDER)
	require.NoError(t, err)

	tests := []struct {
		name          string
		thisUpdate    time.Time
		nextUpdate    time.Time // Zero means the CRL has no next update.
		listed        bool      // Whether the CRL lists the client certificate.
		expectTrusted bool
		expectRevoked bool
	}{
		{
			name:          "Current CRL not listing the certificate",
			thisUpdate:    now.Add(-time.Hour),
			nextUpdate:    now.Add(time.Hour),
			expectTrusted: true,
		},
		{
			name:          "Current CRL listing the certificate",
			thisUpdate:    now.Add(-time.Hour),
			nextUpdate:    now.Add(time.Hour),
			listed:        true,
			expectRevoked: true,
		},
		{
			name:       "Expired CRL not listing the certificate",
			thisUpdate: now.Add(-2 * time.Hour),
			nextUpdate: now.Add(-time.Hour),
		},
		{
			name:          "Expired CRL listing the certificate",
			thisUpdate:    now.Add(-2 * time.Hour),
			nextUpdate:    now.Add(-time.Hour),
			listed:        true,
			expectRevoked: true,
		},
		{
			name:       "CRL expired a second ago",
			thisUpdate: now.Add(-time.Hour),
			nextUpdate: now.Add(-time.Second),
		},
		{
			name:       "CRL not yet valid",
			thisUpdate: now.Add(time.Hour),
			nextUpdate: now.Add(2 * time.Hour),
		},
		{
			name:          "CRL issued just ahead of the local clock",
			thisUpdate:    now.Add(30 * time.Second),
			nextUpdate:    now.Add(time.Hour),
			expectTrusted: true,
		},
		{
			name:          "CRL without next update not listing the certificate",
			thisUpdate:    now.Add(-time.Hour),
			expectTrusted: true,
		},
		{
			name:          "CRL without next update listing the certificate",
			thisUpdate:    now.Add(-time.Hour),
			listed:        true,
			expectRevoked: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crlTemplate := &x509.RevocationList{
				Number:     big.NewInt(1),
				ThisUpdate: tt.thisUpdate,
				NextUpdate: tt.nextUpdate,
			}

			if tt.nextUpdate.IsZero() {
				// CreateRevocationList always encodes a next update, so it is cleared after loading.
				crlTemplate.NextUpdate = tt.thisUpdate
			}

			if tt.listed {
				crlTemplate.RevokedCertificates = []pkix.RevokedCertificate{
					{SerialNumber: client.SerialNumber, RevocationTime: tt.thisUpdate},
				}
			}

			crlDER, err := x509.CreateRevocationList(rand.Reader, crlTemplate, ca, caKey)
			require.NoError(t, err)

			// Load the CA and CRL the same way as the daemon does.
			dir := t.TempDir()
			caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
			require.NoError(t, os.WriteFile(filepath.Join(dir, "server.ca"), caPEM, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crl"), crlDER, 0600))

			networkCert, err := shared.KeyPairAndCA(dir, "server", shared.CertServer, false)
			require.NoError(t, err)
			require.NotNil(t, networkCert.CRL())

			if tt.nextUpdate.IsZero() {
				networkCert.CRL().TBSCertList.NextUpdate = time.Time{}
			}

			trusted, revoked, fingerprint := CheckCASignature(*client, networkCert)
			assert.Equal(t, tt.expectTrusted, trusted)
			assert.Equal(t, tt.expectRevoked, revoked)
			assert.Equal(t, tt.expectTrusted, fingerprint != "")
		})
	}
}

func ExampleListenAddresses() {
	listenAddressConfigs := []string{
		"",
		"127.0.0.1:8000",           // Valid IPv4 address with port.
		"127.0.0.1",                // Valid IPv4 address without port.
		"[127.0.0.1]",              // Valid wrapped IPv4 address without port.
		"[::1]:8000",               // Valid IPv6 address with port.
		"::1:8000",                 // Valid IPv6 address without port (that might look like a port).
		"::1",                      // Valid IPv6 address without port.
		"[::1]",                    // Valid wrapped IPv6 address without port.
		"linuxcontainers.org",      // Valid hostname without port.
		"linuxcontainers.org:8000", // Valid hostname with port.
		"foo:8000:9000",            // Invalid host and port combination.
		":::8000",                  // Invalid host and port combination.
	}

	for _, listlistenAddressConfig := range listenAddressConfigs {
		listenAddress, err := ListenAddresses(listlistenAddressConfig)
		fmt.Printf("%q: %v %v\n", listlistenAddressConfig, listenAddress, err)
	}

	// Output: "": [] <nil>
	// "127.0.0.1:8000": [127.0.0.1:8000] <nil>
	// "127.0.0.1": [127.0.0.1:8443] <nil>
	// "[127.0.0.1]": [127.0.0.1:8443] <nil>
	// "[::1]:8000": [[::1]:8000] <nil>
	// "::1:8000": [[::1:8000]:8443] <nil>
	// "::1": [[::1]:8443] <nil>
	// "[::1]": [[::1]:8443] <nil>
	// "linuxcontainers.org": [linuxcontainers.org:8443] <nil>
	// "linuxcontainers.org:8000": [linuxcontainers.org:8000] <nil>
	// "foo:8000:9000": [] address foo:8000:9000: too many colons in address
	// ":::8000": [] address :::8000: too many colons in address
}
