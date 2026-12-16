package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
)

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
