package main

import (
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
)

func TestAgentTLSKeyExchange(t *testing.T) {
	t.Chdir(t.TempDir())
	server, err := serverTLSConfig()
	require.NoError(t, err)
	agentCert, err := shared.ReadCert("agent.crt")
	require.NoError(t, err)
	client, err := shared.GetTLSConfig(agentCert)
	require.NoError(t, err)

	client.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}

	left, right := net.Pipe()
	defer func() { _ = left.Close() }()
	defer func() { _ = right.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, left.SetDeadline(deadline))
	require.NoError(t, right.SetDeadline(deadline))
	serverErr := make(chan error, 1)
	go func() { serverErr <- tls.Server(right, server).HandshakeContext(t.Context()) }()
	conn := tls.Client(left, client)
	require.NoError(t, conn.HandshakeContext(t.Context()))
	require.NoError(t, <-serverErr)
	require.Equal(t, tls.X25519MLKEM768, conn.ConnectionState().CurveID)
}
