package rsync

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test that the transfer socket's directory is private and that only root's connections are accepted.
func TestTransferSocket(t *testing.T) {
	l, closeListener, err := listenPrivate(t.TempDir())
	require.NoError(t, err)

	defer closeListener()

	socketDir := filepath.Dir(l.Addr().String())
	info, err := os.Stat(socketDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())

	client, err := net.Dial("unix", l.Addr().String())
	require.NoError(t, err)

	defer func() { _ = client.Close() }()

	accepted := make(chan error, 1)
	go func() {
		conn, err := acceptRoot(l)
		if err == nil {
			_ = conn.Close()
		}

		accepted <- err
	}()

	// The peer is this test, so its connection is only accepted when run as root.
	if os.Geteuid() == 0 {
		require.NoError(t, <-accepted)
		return
	}

	// A refused connection is closed and the listener keeps waiting for root.
	_, err = client.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF)

	closeListener()
	assert.Error(t, <-accepted)
	assert.NoDirExists(t, socketDir)
}
