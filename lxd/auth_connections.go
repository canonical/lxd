package main

import (
	"context"
	"crypto/x509"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
)

// authConnTracker tracks active connections that were authenticated with a TLS certificate: API requests while they
// are handled, including event streams and SFTP sessions. It lets the daemon close a connection when its certificate no
// longer authenticates the caller, so a removed or revoked certificate cannot keep sending a request body, receiving a
// response, or keep an already established stream alive. Connections that were not authenticated with a TLS
// certificate (for example Unix socket, OIDC or bearer token connections) are not tracked.
type authConnTracker struct {
	mu    sync.Mutex
	conns map[uint64]authConn
	next  uint64
}

type authConn struct {
	close     func()
	isTrusted func() bool
}

// newAuthConnTracker returns an initialized authConnTracker.
func newAuthConnTracker() *authConnTracker {
	return &authConnTracker{
		conns: make(map[uint64]authConn),
	}
}

// add registers a connection and returns a function that unregisters it. The returned function must be called when the
// connection ends. closeFn closes the connection, and isTrusted reports whether its certificate still authenticates the
// caller.
//
// isTrusted is consulted after the connection is registered: if it reports false, the connection is closed and
// unregistered immediately. Registering before the check closes the window between request authentication and
// registration during which a concurrent closeUntrusted would otherwise miss the connection and leave it open until the
// next check. A concurrent closeUntrusted therefore either observes the registration (and closes it) or completed
// before the trust change (so isTrusted reports the change here).
func (t *authConnTracker) add(closeFn func(), isTrusted func() bool) func() {
	// Wrap closeFn so it runs at most once even if both closeUntrusted and the trust check below invoke it.
	var once sync.Once
	closeOnce := func() { once.Do(closeFn) }

	t.mu.Lock()

	id := t.next
	t.next++
	t.conns[id] = authConn{close: closeOnce, isTrusted: isTrusted}

	t.mu.Unlock()

	unregister := func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		delete(t.conns, id)
	}

	if !isTrusted() {
		unregister()
		closeOnce()

		return func() {}
	}

	return unregister
}

// closeUntrusted closes and unregisters every tracked connection whose certificate no longer authenticates the caller.
// It must be called after any change to what authenticateTLS accepts: the identity cache, the
// core.trust_ca_certificates setting, or the CA and revocation list of the network certificate.
func (t *authConnTracker) closeUntrusted() {
	// Run the checks on a copy, so that registering and unregistering connections does not wait for them.
	t.mu.Lock()
	conns := maps.Clone(t.conns)
	t.mu.Unlock()

	for id, conn := range conns {
		if conn.isTrusted() {
			continue
		}

		// Skip a connection that was unregistered after the copy was made, for example by authConnRelease before the
		// handler removed its own certificate.
		t.mu.Lock()
		_, registered := t.conns[id]
		delete(t.conns, id)
		t.mu.Unlock()

		if !registered {
			continue
		}

		conn.close()
	}
}

// authConnRelease stops closing the connection of the request with context ctx when its certificate no longer
// authenticates the caller. A handler calls it after reading the request body and before it changes what
// authenticateTLS accepts, so that a client removing or replacing its own certificate, or a cluster member removing
// itself, still receives the response.
func authConnRelease(ctx context.Context) {
	unregister, ok := ctx.Value(request.CtxAuthConnUnregister).(func())
	if ok {
		unregister()
	}
}

// authConnCheck returns the isTrusted function for authConnTracker.add for a connection made with request r. It returns
// nil if r was not authenticated with a TLS certificate.
func (d *Daemon) authConnCheck(r *http.Request) func() bool {
	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return nil
	}

	_, err = requestor.ClusterMemberTLSCertificateFingerprint()
	if err != nil && !slices.Contains([]string{api.AuthenticationMethodTLS, request.ProtocolPKI}, requestor.CallerProtocol()) {
		return nil
	}

	peerCertificate, err := request.GetPeerCertificate(r)
	if err != nil {
		return nil
	}

	path := r.URL.Path

	return func() bool {
		d.globalConfigMu.Lock()
		trustCACertificates := d.globalConfig.TrustCACertificates()
		d.globalConfigMu.Unlock()

		return authConnTrusted(requestor, peerCertificate, path, d.endpoints.NetworkCert(), trustCACertificates, d.identityCache)
	}
}

// authConnTrusted reports whether peerCertificate, which authenticated the request of requestor, still authenticates
// the same caller. A request sent by another cluster member was authenticated with the certificate of that member. If
// that member forwarded the request for a trust store client, the client must also still be in the trust store.
func authConnTrusted(requestor *request.Requestor, peerCertificate *x509.Certificate, path string, networkCert *shared.CertInfo, trustCACertificates bool, identityCache *identity.Cache) bool {
	protocol := requestor.CallerProtocol()
	username := requestor.CallerUsername()

	memberFingerprint, err := requestor.ClusterMemberTLSCertificateFingerprint()
	if err == nil {
		// The certificate of a forwarded PKI client is not sent to this member. The member that the client connected to
		// checks it, and closes the forwarded connection together with the client's.
		if requestor.CallerProtocol() == api.AuthenticationMethodTLS {
			// Match the identity types that authenticateTLS accepts for the path.
			identityTypes := []string{api.IdentityTypeCertificateClientUnrestricted, api.IdentityTypeCertificateClientRestricted, api.IdentityTypeCertificateClient}
			if strings.HasPrefix(path, "/1.0/metrics") {
				identityTypes = append(identityTypes, api.IdentityTypeCertificateMetricsUnrestricted, api.IdentityTypeCertificateMetricsRestricted)
			}

			_, ok := identityCache.X509Certificates(identityTypes...)[requestor.CallerUsername()]
			if !ok {
				return false
			}
		}

		protocol = request.ProtocolCluster
		username = memberFingerprint
	}

	args, err := authenticateTLS(peerCertificate, path, networkCert, trustCACertificates, identityCache)
	if err != nil || args == nil {
		return false
	}

	return args.Protocol == protocol && args.Username == username
}
