package main

import (
	"maps"
	"sync"
)

// authConnTracker tracks active streaming connections (event streams and SFTP sessions) that were authenticated with a
// TLS certificate. It lets the daemon close a connection when its certificate no longer authenticates the caller, so a
// removed or revoked certificate cannot keep an already established stream alive. Connections that were not
// authenticated with a TLS certificate (for example Unix socket, OIDC or bearer token connections) are not tracked.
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

		t.mu.Lock()
		delete(t.conns, id)
		t.mu.Unlock()

		conn.close()
	}
}
