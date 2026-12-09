//go:build linux && cgo && !agent

package sys

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
)

// NewTestOS returns a new OS instance initialized with test values.
func NewTestOS(t *testing.T) (*OS, func()) {
	dir, err := os.MkdirTemp("", "lxd-sys-os-test-")
	require.NoError(t, err)
	require.NoError(t, SetupTestCerts(dir))

	cleanup := func() {
		require.NoError(t, os.RemoveAll(dir))
	}

	os := &OS{
		// FIXME: setting mock mode can be avoided once daemon tasks
		// are fixed to exit gracefully. See daemon.go.
		MockMode: true,

		VarDir:   dir,
		CacheDir: filepath.Join(dir, "cache"),
		LogDir:   filepath.Join(dir, "log"),
	}

	_, err = os.Init()
	require.NoError(t, err)

	return os, cleanup
}

// SetupTestCerts populates the given test LXD directory with server
// certificates.
//
// Since generating certificates is CPU intensive, they will be simply
// symlink'ed from the test/deps/ directory.
//
//	FIXME: this function is exported because some tests use it
//		directly. Eventually we should rework those tests to use NewTestOS
//		instead.
func SetupTestCerts(dir string) error {
	root, err := shared.RunCommand(context.TODO(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/canonical/lxd")
	if err != nil {
		return err
	}

	deps := filepath.Join(strings.TrimSpace(root), "test", "deps")
	for _, f := range []string{"server.crt", "server.key"} {
		err := os.Symlink(filepath.Join(deps, f), filepath.Join(dir, f))
		if err != nil {
			return err
		}
	}
	return nil
}
