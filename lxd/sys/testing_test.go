//go:build linux && cgo && !agent

package sys_test

import (
	"crypto/tls"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/sys"
)

func TestSetupTestCerts(t *testing.T) {
	dir := t.TempDir()
	err := sys.SetupTestCerts(dir)
	require.NoError(t, err)

	_, err = tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	require.NoError(t, err)
}
