package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
