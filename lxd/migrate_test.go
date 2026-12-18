package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ws"
)

// newPushMigrationFields returns migrationFields with a control connection that dials the given server, and a counter
// of the connections that the server accepted.
func newPushMigrationFields(t *testing.T) (*migrationFields, *atomic.Int32) {
	var accepted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		accepted.Add(1)
		_ = conn.Close()
	}))
	t.Cleanup(server.Close)

	target, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	fields := &migrationFields{
		conns: map[string]*migrationConn{
			api.SecretNameControl: newMigrationConn("secret", &websocket.Dialer{}, target, false),
		},
	}

	return fields, &accepted
}

func TestMigrationFieldsAbort(t *testing.T) {
	t.Run("disconnect dials a push connection that is not connected", func(t *testing.T) {
		fields, accepted := newPushMigrationFields(t)

		fields.disconnect()
		require.Equal(t, int32(1), accepted.Load())
	})

	t.Run("abort closes the connections without dialing", func(t *testing.T) {
		fields, accepted := newPushMigrationFields(t)

		fields.abort()
		require.Equal(t, int32(0), accepted.Load())

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, err := fields.conns[api.SecretNameControl].WebSocket(ctx)
		require.ErrorContains(t, err, "Connection already disconnected")
		require.Equal(t, int32(0), accepted.Load())
	})
}
