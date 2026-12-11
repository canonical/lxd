package rsync

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestCleanEnv(t *testing.T) {
	input := []string{
		"PATH=/usr/bin:/bin",
		"RSYNC_RSH=evil-rsh",
		"RSYNC_CONNECT_PROG=nc",
		"RSYNC_PROXY=127.0.0.1:1080",
		"RSYNC_OLD_ARGS=1",
		"RSYNC_MAX_ALLOC=0",
		"LD_LIBRARY_PATH=/snap/lxd/current/lib",
	}

	got := CleanEnv(input)
	want := []string{
		"PATH=/usr/bin:/bin",
		"LD_LIBRARY_PATH=/snap/lxd/current/lib",
	}

	assert.Equal(t, want, got)
}

func TestEntryPointsScrubEnv(t *testing.T) {
	t.Setenv("RSYNC_RSH", "evil-rsh")
	t.Setenv("RSYNC_OLD_ARGS", "1")

	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "src")
	dstDir := filepath.Join(tmpDir, "dst")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.MkdirAll(dstDir, 0o755))

	prevSocketDir := socketBaseDir
	socketBaseDir = tmpDir
	t.Cleanup(func() {
		socketBaseDir = prevSocketDir
	})

	errSkipExec := errors.New("skip external rsync execution")
	prevWrapper := RunWrapper
	var capturedEnvs [][]string
	var capturedXattrs []bool
	RunWrapper = func(cmd *exec.Cmd, source string, destination string, socket string, xattrs bool) (func(), error) {
		capturedEnvs = append(capturedEnvs, append([]string(nil), cmd.Env...))
		capturedXattrs = append(capturedXattrs, xattrs)
		return nil, errSkipExec
	}

	t.Cleanup(func() {
		RunWrapper = prevWrapper
	})

	_, err := LocalCopy(srcDir, dstDir, "", false)
	require.ErrorIs(t, err, errSkipExec)

	err = Send("vol", srcDir+"/", nil, nil, []string{"xattrs"}, "", "/usr/bin/lxd")
	require.ErrorIs(t, err, errSkipExec)

	err = Recv(dstDir+"/", nil, nil, nil)
	require.ErrorIs(t, err, errSkipExec)

	assert.Equal(t, []bool{false, true, false}, capturedXattrs)

	require.Len(t, capturedEnvs, 3)
	for _, env := range capturedEnvs {
		require.NotEmpty(t, env)
		for _, entry := range env {
			assert.False(t, strings.HasPrefix(entry, "RSYNC_"), "Unexpected RSYNC_ variable in env: %s", entry)
		}
	}
}

func TestHasConfineRootFlag(t *testing.T) {
	assert.True(t, hasConfineRootFlag("     --confine-root=DIR      confine daemon/server operations to DIR\n"))
	assert.False(t, hasConfineRootFlag("     --safe-links            ignore symlinks that point outside the tree\n"))
}

func TestRecvConfineRoot(t *testing.T) {
	dstPath := filepath.Join(t.TempDir(), "dst") + "/"
	errSkipExec := errors.New("skip external rsync execution")

	prevSupports := supportsConfineRoot
	prevWrapper := RunWrapper
	t.Cleanup(func() {
		supportsConfineRoot = prevSupports
		RunWrapper = prevWrapper
	})

	var capturedArgs []string
	var capturedXattrs bool
	RunWrapper = func(cmd *exec.Cmd, source string, destination string, socket string, xattrs bool) (func(), error) {
		capturedArgs = append([]string(nil), cmd.Args...)
		capturedXattrs = xattrs
		return nil, errSkipExec
	}

	indexOf := func(args []string, arg string) int {
		for i, a := range args {
			if a == arg {
				return i
			}
		}

		return -1
	}

	supportsConfineRoot = func() bool { return true }
	err := Recv(dstPath, nil, nil, nil)
	require.ErrorIs(t, err, errSkipExec)
	assert.False(t, capturedXattrs)

	confineIdx := indexOf(capturedArgs, "--confine-root="+dstPath)
	srcIdx := indexOf(capturedArgs, ".")
	require.NotEqual(t, -1, confineIdx)
	require.NotEqual(t, -1, srcIdx)
	assert.Less(t, confineIdx, srcIdx)

	supportsConfineRoot = func() bool { return false }
	err = Recv(dstPath, nil, nil, []string{"xattrs"})
	require.ErrorIs(t, err, errSkipExec)
	assert.True(t, capturedXattrs)
	assert.NotContains(t, capturedArgs, "--confine-root="+dstPath)
}
