package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
)

func TestAuthConnTracker_closeUntrustedClosesUntrusted(t *testing.T) {
	tracker := newAuthConnTracker()

	trusted := true
	trustedClosed := false
	staleClosed := false

	tracker.add(func() { trustedClosed = true }, func() bool { return true })
	tracker.add(func() { staleClosed = true }, func() bool { return trusted })

	trusted = false
	tracker.closeUntrusted()

	assert.False(t, trustedClosed, "a connection that is still trusted must not be closed")
	assert.True(t, staleClosed, "a connection that is no longer trusted must be closed")
}

func TestAuthConnTracker_closeUntrustedClosesOnce(t *testing.T) {
	tracker := newAuthConnTracker()

	trusted := true
	closedCount := 0
	tracker.add(func() { closedCount++ }, func() bool { return trusted })

	trusted = false
	tracker.closeUntrusted()
	tracker.closeUntrusted()

	assert.Equal(t, 1, closedCount, "a connection must be closed once and then unregistered")
}

func TestAuthConnTracker_unregisterPreventsClose(t *testing.T) {
	tracker := newAuthConnTracker()

	trusted := true
	closed := false
	unregister := tracker.add(func() { closed = true }, func() bool { return trusted })
	unregister()

	trusted = false
	tracker.closeUntrusted()

	assert.False(t, closed, "an unregistered connection must not be closed")
}

func TestAuthConnTracker_unregisterDuringCloseUntrustedPreventsClose(t *testing.T) {
	tracker := newAuthConnTracker()

	closed := false
	var unregister func()
	unregister = tracker.add(func() { closed = true }, func() bool {
		if unregister == nil {
			return true
		}

		// The handler releases the connection and then removes its own certificate while closeUntrusted is checking it.
		unregister()
		return false
	})

	tracker.closeUntrusted()

	assert.False(t, closed, "a connection unregistered while closeUntrusted is checking it must not be closed")
}

func TestAuthConnTracker_unregisterIsIdempotent(t *testing.T) {
	tracker := newAuthConnTracker()

	unregister := tracker.add(func() {}, func() bool { return true })

	assert.NotPanics(t, func() {
		unregister()
		unregister()
	}, "calling unregister twice must be safe")
}

func TestAuthConnTracker_addClosesWhenAlreadyUntrusted(t *testing.T) {
	tracker := newAuthConnTracker()

	closedCount := 0
	unregister := tracker.add(func() { closedCount++ }, func() bool { return false })

	assert.Equal(t, 1, closedCount, "a connection whose certificate stopped being trusted before registration must be closed immediately")

	tracker.closeUntrusted()
	assert.Equal(t, 1, closedCount, "a connection closed by the trust check in add must not be closed again by closeUntrusted")

	assert.NotPanics(t, unregister, "the unregister returned for an already closed connection must be safe to call")
}

func TestAuthConnTracker_addKeepsTrustedConn(t *testing.T) {
	tracker := newAuthConnTracker()

	closed := false
	tracker.add(func() { closed = true }, func() bool { return true })

	assert.False(t, closed, "a connection whose certificate is still trusted must stay open after registration")
}

func TestAuthConnRelease(t *testing.T) {
	tracker := newAuthConnTracker()

	trusted := true
	closed := false
	unregister := tracker.add(func() { closed = true }, func() bool { return trusted })
	ctx := context.WithValue(context.Background(), request.CtxAuthConnUnregister, unregister)

	authConnRelease(ctx)
	trusted = false
	tracker.closeUntrusted()

	assert.False(t, closed, "a released request connection must not be closed when its certificate stops being trusted")
	assert.NotPanics(t, func() { authConnRelease(context.Background()) }, "releasing an untracked request must be safe")
}

// newTestCertificate returns a certificate valid for an hour either side of now. It is self-signed if issuer is nil.
func newTestCertificate(t *testing.T, serial int64, isCA bool, issuer *x509.Certificate, issuerKey ed25519.PrivateKey) (*x509.Certificate, ed25519.PrivateKey) {
	t.Helper()

	publicKey, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}

	if isCA {
		template.IsCA = true
		template.BasicConstraintsValid = true
		template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
		template.ExtKeyUsage = nil
	}

	if issuer == nil {
		issuer, issuerKey = template, key
	}

	der, err := x509.CreateCertificate(rand.Reader, template, issuer, publicKey, issuerKey)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert, key
}

// newTestRequest returns a request with a requestor authenticated as protocol and username in its context. If
// forwardedProtocol is set, the request carries the forwarding headers that a cluster member sends.
func newTestRequest(t *testing.T, protocol string, username string, forwardedProtocol string, forwardedUsername string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/1.0/events", nil)
	if forwardedProtocol != "" {
		req.Header.Set("X-LXD-forwarded-address", "198.51.100.1:8443")
		req.Header.Set("X-LXD-forwarded-protocol", forwardedProtocol)
		req.Header.Set("X-LXD-forwarded-username", forwardedUsername)
	}

	identityCache := &identity.Cache{}
	callerProtocol := protocol
	callerUsername := username
	if forwardedProtocol != "" {
		callerProtocol = forwardedProtocol
		callerUsername = forwardedUsername
	}

	if callerProtocol == api.AuthenticationMethodTLS || callerProtocol == request.ProtocolCluster || callerProtocol == api.AuthenticationMethodOIDC {
		entry := identity.CacheEntry{
			Identifier:           callerUsername,
			AuthenticationMethod: callerProtocol,
			IdentityType:         api.IdentityTypeOIDCClient,
		}

		if callerProtocol == api.AuthenticationMethodTLS || callerProtocol == request.ProtocolCluster {
			entry.AuthenticationMethod = api.AuthenticationMethodTLS
			entry.IdentityType = api.IdentityTypeCertificateClient
			if callerProtocol == request.ProtocolCluster {
				entry.IdentityType = api.IdentityTypeCertificateServer
			}

			entry.Certificate = &x509.Certificate{}
		}

		require.NoError(t, identityCache.ReplaceAll([]identity.CacheEntry{entry}, nil))
	}

	err := request.SetRequestor(req, identityCache, request.RequestorArgs{Trusted: true, Protocol: protocol, Username: username})
	require.NoError(t, err)

	return req
}

func TestAuthConnTrusted(t *testing.T) {
	ca, caKey := newTestCertificate(t, 1, true, nil, nil)
	caClient, _ := newTestCertificate(t, 2, false, ca, caKey)
	client, _ := newTestCertificate(t, 3, false, nil, nil)
	member, _ := newTestCertificate(t, 4, false, nil, nil)

	crlDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:                    big.NewInt(1),
		ThisUpdate:                time.Now().Add(-time.Hour),
		NextUpdate:                time.Now().Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{SerialNumber: caClient.SerialNumber, RevocationTime: time.Now()}},
	}, ca, caKey)
	require.NoError(t, err)

	crl, err := x509.ParseRevocationList(crlDER)
	require.NoError(t, err)

	noCA := shared.NewCertInfo(tls.Certificate{}, nil, nil)
	withCA := shared.NewCertInfo(tls.Certificate{}, ca, nil)
	withCRL := shared.NewCertInfo(tls.Certificate{}, ca, crl)

	fingerprint := shared.CertFingerprint

	tests := []struct {
		name                string
		protocol            string // Protocol the peer certificate authenticated as when the connection was made.
		peer                *x509.Certificate
		path                string // Request path, /1.0/events if empty.
		forwardedProtocol   string
		forwardedUsername   string
		serverCerts         []*x509.Certificate
		clientCerts         []*x509.Certificate
		metricsCerts        []*x509.Certificate
		networkCert         *shared.CertInfo
		trustCACertificates bool
		expectTrusted       bool
	}{
		{
			name:          "TLS client in the trust store",
			protocol:      api.AuthenticationMethodTLS,
			peer:          client,
			clientCerts:   []*x509.Certificate{client},
			networkCert:   noCA,
			expectTrusted: true,
		},
		{
			name:        "TLS client removed from the trust store",
			protocol:    api.AuthenticationMethodTLS,
			peer:        client,
			networkCert: noCA,
		},
		{
			name:          "CA-signed TLS client in the trust store",
			protocol:      api.AuthenticationMethodTLS,
			peer:          caClient,
			clientCerts:   []*x509.Certificate{caClient},
			networkCert:   withCA,
			expectTrusted: true,
		},
		{
			name:        "TLS client revoked through the CRL",
			protocol:    api.AuthenticationMethodTLS,
			peer:        caClient,
			clientCerts: []*x509.Certificate{caClient},
			networkCert: withCRL,
		},
		{
			name:          "Cluster member in the trust store",
			protocol:      request.ProtocolCluster,
			peer:          member,
			serverCerts:   []*x509.Certificate{member},
			networkCert:   noCA,
			expectTrusted: true,
		},
		{
			name:        "Cluster member removed",
			protocol:    request.ProtocolCluster,
			peer:        member,
			networkCert: noCA,
		},
		{
			name:              "TLS client forwarded by a cluster member",
			protocol:          request.ProtocolCluster,
			peer:              member,
			forwardedProtocol: api.AuthenticationMethodTLS,
			forwardedUsername: fingerprint(client),
			serverCerts:       []*x509.Certificate{member},
			clientCerts:       []*x509.Certificate{client},
			networkCert:       noCA,
			expectTrusted:     true,
		},
		{
			name:              "Forwarded TLS client removed from the trust store",
			protocol:          request.ProtocolCluster,
			peer:              member,
			forwardedProtocol: api.AuthenticationMethodTLS,
			forwardedUsername: fingerprint(client),
			serverCerts:       []*x509.Certificate{member},
			networkCert:       noCA,
		},
		{
			name:              "TLS client forwarded by a removed cluster member",
			protocol:          request.ProtocolCluster,
			peer:              member,
			forwardedProtocol: api.AuthenticationMethodTLS,
			forwardedUsername: fingerprint(client),
			clientCerts:       []*x509.Certificate{client},
			networkCert:       noCA,
		},
		{
			name:              "Metrics client forwarded by a cluster member on a metrics route",
			protocol:          request.ProtocolCluster,
			peer:              member,
			path:              "/1.0/metrics",
			forwardedProtocol: api.AuthenticationMethodTLS,
			forwardedUsername: fingerprint(client),
			serverCerts:       []*x509.Certificate{member},
			metricsCerts:      []*x509.Certificate{client},
			networkCert:       noCA,
			expectTrusted:     true,
		},
		{
			name:              "Metrics client forwarded by a cluster member on another route",
			protocol:          request.ProtocolCluster,
			peer:              member,
			forwardedProtocol: api.AuthenticationMethodTLS,
			forwardedUsername: fingerprint(client),
			serverCerts:       []*x509.Certificate{member},
			metricsCerts:      []*x509.Certificate{client},
			networkCert:       noCA,
		},
		{
			name:              "Unix caller forwarded by a cluster member",
			protocol:          request.ProtocolCluster,
			peer:              member,
			forwardedProtocol: request.ProtocolUnix,
			forwardedUsername: "root",
			serverCerts:       []*x509.Certificate{member},
			networkCert:       noCA,
			expectTrusted:     true,
		},
		{
			name:              "Unix caller forwarded by a removed cluster member",
			protocol:          request.ProtocolCluster,
			peer:              member,
			forwardedProtocol: request.ProtocolUnix,
			forwardedUsername: "root",
			networkCert:       noCA,
		},
		{
			name:                "PKI client",
			protocol:            request.ProtocolPKI,
			peer:                caClient,
			networkCert:         withCA,
			trustCACertificates: true,
			expectTrusted:       true,
		},
		{
			name:        "PKI client after core.trust_ca_certificates is disabled",
			protocol:    request.ProtocolPKI,
			peer:        caClient,
			networkCert: withCA,
		},
		{
			name:                "PKI client after its certificate is added to the trust store",
			protocol:            request.ProtocolPKI,
			peer:                caClient,
			clientCerts:         []*x509.Certificate{caClient},
			networkCert:         withCA,
			trustCACertificates: true,
		},
		{
			name:                "PKI client revoked through the CRL",
			protocol:            request.ProtocolPKI,
			peer:                caClient,
			networkCert:         withCRL,
			trustCACertificates: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newTestRequest(t, tt.protocol, fingerprint(tt.peer), tt.forwardedProtocol, tt.forwardedUsername)
			requestor, err := request.GetRequestor(req.Context())
			require.NoError(t, err)

			var entries []identity.CacheEntry
			for _, cert := range tt.serverCerts {
				entries = append(entries, identity.CacheEntry{
					Identifier:           fingerprint(cert),
					AuthenticationMethod: api.AuthenticationMethodTLS,
					IdentityType:         api.IdentityTypeCertificateServer,
					Certificate:          cert,
				})
			}

			for _, cert := range tt.clientCerts {
				entries = append(entries, identity.CacheEntry{
					Identifier:           fingerprint(cert),
					AuthenticationMethod: api.AuthenticationMethodTLS,
					IdentityType:         api.IdentityTypeCertificateClient,
					Certificate:          cert,
				})
			}

			for _, cert := range tt.metricsCerts {
				entries = append(entries, identity.CacheEntry{
					Identifier:           fingerprint(cert),
					AuthenticationMethod: api.AuthenticationMethodTLS,
					IdentityType:         api.IdentityTypeCertificateMetricsUnrestricted,
					Certificate:          cert,
				})
			}

			identityCache := &identity.Cache{}
			require.NoError(t, identityCache.ReplaceAll(entries, nil))

			path := tt.path
			if path == "" {
				path = req.URL.Path
			}

			trusted := authConnTrusted(requestor, tt.peer, path, tt.networkCert, tt.trustCACertificates, identityCache)
			assert.Equal(t, tt.expectTrusted, trusted)
		})
	}
}

func TestDaemon_authConnCheck(t *testing.T) {
	peer, _ := newTestCertificate(t, 1, false, nil, nil)
	peerState := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{peer}}

	tests := []struct {
		name              string
		protocol          string
		forwardedProtocol string
		tlsState          *tls.ConnectionState
		expectTracked     bool
	}{
		{
			name:          "TLS client",
			protocol:      api.AuthenticationMethodTLS,
			tlsState:      peerState,
			expectTracked: true,
		},
		{
			name:          "PKI client",
			protocol:      request.ProtocolPKI,
			tlsState:      peerState,
			expectTracked: true,
		},
		{
			name:          "Cluster member",
			protocol:      request.ProtocolCluster,
			tlsState:      peerState,
			expectTracked: true,
		},
		{
			name:              "Unix caller forwarded by a cluster member",
			protocol:          request.ProtocolCluster,
			forwardedProtocol: request.ProtocolUnix,
			tlsState:          peerState,
			expectTracked:     true,
		},
		{
			name:              "OIDC caller forwarded by a cluster member",
			protocol:          request.ProtocolCluster,
			forwardedProtocol: api.AuthenticationMethodOIDC,
			tlsState:          peerState,
			expectTracked:     true,
		},
		{
			name:     "Unix caller",
			protocol: request.ProtocolUnix,
		},
		{
			name:     "OIDC caller",
			protocol: api.AuthenticationMethodOIDC,
			tlsState: &tls.ConnectionState{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newTestRequest(t, tt.protocol, shared.CertFingerprint(peer), tt.forwardedProtocol, "caller")
			req.TLS = tt.tlsState

			// authConnCheck only reads the daemon when the returned function is called.
			d := &Daemon{}
			assert.Equal(t, tt.expectTracked, d.authConnCheck(req) != nil)
		})
	}
}
