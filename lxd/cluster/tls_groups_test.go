package cluster_test

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
)

func TestTLSKeyExchange(t *testing.T) {
	certPEM, keyPEM, err := shared.GenerateMemCert(false, shared.CertOptions{})
	require.NoError(t, err)
	info, err := shared.KeyPairFromRaw(certPEM, keyPEM)
	require.NoError(t, err)

	apiClient, err := shared.GetTLSConfigMem("", "", "", string(certPEM), false)
	require.NoError(t, err)
	clusterClient, err := cluster.TLSClientConfig(info, info)
	require.NoError(t, err)

	for _, tc := range []struct {
		name            string
		client          *tls.Config
		group           tls.CurveID
		constrainClient bool
	}{
		{"API client with hybrid-only server", apiClient, tls.X25519MLKEM768, false},
		{"API client with P-384 hybrid-only server", apiClient, tls.SecP384r1MLKEM1024, false},
		{"cluster client with hybrid-only server", clusterClient, tls.X25519MLKEM768, false},
		{"API server with hybrid-only client", apiClient, tls.X25519MLKEM768, true},
		{"API client with classical-only server", apiClient, tls.X25519, false},
		{"API client with P-384 classical-only server", apiClient, tls.CurveP384, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client.Clone()
			server := util.ServerTLSConfig(info)
			if tc.constrainClient {
				client.CurvePreferences = []tls.CurveID{tc.group}
			} else {
				server.CurvePreferences = []tls.CurveID{tc.group}
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			serverErr := make(chan error, 1)
			go func() {
				right, err := ln.Accept()
				if err != nil {
					serverErr <- err
					return
				}

				defer func() { _ = right.Close() }()

				serverErr <- tls.Server(right, server).HandshakeContext(ctx)
			}()

			var dialer net.Dialer
			left, err := dialer.DialContext(ctx, "tcp", ln.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = left.Close() })

			conn := tls.Client(left, client)
			require.NoError(t, conn.HandshakeContext(ctx))
			require.NoError(t, <-serverErr)
			require.Equal(t, uint16(tls.VersionTLS13), conn.ConnectionState().Version)
			require.Equal(t, tc.group, conn.ConnectionState().CurveID)
		})
	}
}
