package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/client"
)

func TestCertificatesGetEmpty(t *testing.T) {
	daemon, cleanup := newTestDaemon(t)
	t.Cleanup(cleanup)

	client, err := lxd.ConnectLXDUnix(daemon.os.GetUnixSocket(), nil)
	require.NoError(t, err)

	resp, _, err := client.RawQuery(http.MethodGet, "/1.0/certificates", nil, "")
	require.NoError(t, err)
	require.JSONEq(t, "[]", string(resp.Metadata))
}
