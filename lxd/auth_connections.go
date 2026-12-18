package main

import (
	"context"
	"crypto/x509"
	"maps"
	"net/http"
	"sync"

	"github.com/canonical/lxd/lxd/certificate"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/shared"
)

// authConnTracker tracks active connections that were authenticated with a TLS certificate: API requests while they
// are handled, including event streams and SFTP sessions. It lets the daemon close a connection when its certificate no
// longer authenticates the caller, so a removed or revoked certificate cannot keep sending a request body, receiving a
// response, or keep an already established stream alive. Connections that were not authenticated with a TLS
// certificate (for example Unix socket or Candid connections) are not tracked.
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
// It must be called after any change to what authenticateTLS accepts: the certificate cache, the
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

// authConnCaller describes how the caller of a request was authenticated with a TLS certificate.
type authConnCaller struct {
	protocol string // Type of client returned by authenticateTLS (cluster, tls, or pki).
	username string // Fingerprint of the peer certificate.

	// forwardedFingerprint is the fingerprint of the trust store client that a cluster member forwarded the request for.
	// It is empty if the request was not forwarded for a trust store client.
	forwardedFingerprint string
}

// newAuthConnCaller returns the caller of request r. It returns nil if r was not authenticated with a TLS certificate.
func newAuthConnCaller(r *http.Request, trustedCerts map[certificate.Type]map[string]x509.Certificate) *authConnCaller {
	ctx := r.Context()

	caller := &authConnCaller{}
	caller.protocol, _ = ctx.Value(request.CtxProtocol).(string)
	caller.username, _ = ctx.Value(request.CtxUsername).(string)

	switch caller.protocol {
	case "tls":
		implicitCATrust, _ := ctx.Value(request.CtxImplicitCATrust).(bool)
		if implicitCATrust {
			caller.protocol = authProtocolPKI
		}

	case "cluster":
		forwardedProtocol, _ := ctx.Value(request.CtxForwardedProtocol).(string)
		forwardedUsername, _ := ctx.Value(request.CtxForwardedUsername).(string)

		// PKI clients are also forwarded with protocol "tls", but their certificate is not in the trust store and is not
		// sent to this member. The member that the client connected to checks it, and closes the forwarded connection
		// together with the client's.
		_, isClient := trustedCerts[certificate.TypeClient][forwardedUsername]
		_, isMetrics := trustedCerts[certificate.TypeMetrics][forwardedUsername]
		if forwardedProtocol == "tls" && (isClient || isMetrics) {
			caller.forwardedFingerprint = forwardedUsername
		}

	default:
		return nil
	}

	return caller
}

// authConnCheck returns the isTrusted function for authConnTracker.add for a connection made with request r. It returns
// nil if r was not authenticated with a TLS certificate.
func (d *Daemon) authConnCheck(r *http.Request) func() bool {
	peerCertificate, err := request.GetPeerCertificate(r)
	if err != nil {
		return nil
	}

	caller := newAuthConnCaller(r, d.getTrustedCertificates())
	if caller == nil {
		return nil
	}

	path := r.URL.Path

	return func() bool {
		d.globalConfigMu.Lock()
		trustCACertificates := d.globalConfig.TrustCACertificates()
		d.globalConfigMu.Unlock()

		return authConnTrusted(caller, peerCertificate, path, d.endpoints.NetworkCert(), trustCACertificates, d.getTrustedCertificates())
	}
}

// authConnTrusted reports whether peerCertificate, which authenticated the request of caller, still authenticates the
// same caller. A request sent by another cluster member was authenticated with the certificate of that member. If that
// member forwarded the request for a trust store client, the client must also still be in the trust store.
func authConnTrusted(caller *authConnCaller, peerCertificate *x509.Certificate, path string, networkCert *shared.CertInfo, trustCACertificates bool, trustedCerts map[certificate.Type]map[string]x509.Certificate) bool {
	if caller.forwardedFingerprint != "" {
		found := false
		for _, certType := range tlsClientCertificateTypes(path) {
			_, ok := trustedCerts[certType][caller.forwardedFingerprint]
			if ok {
				found = true
				break
			}
		}

		if !found {
			return false
		}
	}

	trusted, username, protocol := authenticateTLS(peerCertificate, path, networkCert, trustCACertificates, trustedCerts)

	return trusted && protocol == caller.protocol && username == caller.username
}
