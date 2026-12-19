package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaitReadyAcrossShutdown(t *testing.T) {
	oldDaemon := defaultDaemon()
	oldDaemon.waitReady.Cancel()
	oldDaemon.shutdownCtx.Cancel()

	newDaemon := defaultDaemon()
	newDaemon.waitReady.Cancel()
	newDaemon.waitStorageReady.Cancel()

	socket := filepath.Join(t.TempDir(), "unix.socket")
	t.Setenv("LXD_SOCKET", socket)
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)

	var attempts atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/internal/ready", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("network"))
		assert.Equal(t, "1", r.URL.Query().Get("storage"))

		d := newDaemon
		if attempts.Add(1) == 1 {
			assert.Equal(t, "3", r.URL.Query().Get("timeout"))
			d = oldDaemon
		} else {
			assert.NotEqual(t, "3", r.URL.Query().Get("timeout"))
		}

		assert.NoError(t, internalWaitReady(d, r).Render(w, r))
	})

	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	defer server.Close()

	cmd := &cmdWaitready{flagTimeout: 3, flagNetwork: true, flagStorage: true}
	start := time.Now()
	err = cmd.Run(nil, nil)
	require.EqualError(t, err, "Networks not ready yet after 3s timeout")
	assert.GreaterOrEqual(t, time.Since(start), 3*time.Second)

	attempts.Store(0)
	newDaemon.waitNetworkReady.Cancel()
	require.NoError(t, cmd.Run(nil, nil))
	assert.EqualValues(t, 2, attempts.Load())
}

func TestWaitReadyShutdownWhileWaiting(t *testing.T) {
	for _, query := range []string{"timeout=0", "timeout=0&network=1", "timeout=0&storage=1"} {
		t.Run(query, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := defaultDaemon()
				req := httptest.NewRequest(http.MethodGet, "/internal/ready?"+query, nil)
				go func() {
					resp := internalWaitReady(d, req)
					assert.Equal(t, errDaemonShuttingDown.Error(), resp.String())
				}()

				synctest.Wait() // Let the handler block on the requested resource.
				d.shutdownCtx.Cancel()
			})
		})
	}
}
