package rsync

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// Test assertSafePath.
func TestAssertSafePath(t *testing.T) {
	// Absolute paths without ".." segments are accepted.
	assert.NoError(t, assertSafePath("/"))
	assert.NoError(t, assertSafePath("/var/lib/lxd/storage-pools/default/custom/vol"))
	assert.NoError(t, assertSafePath("/var/lib/lxd/storage-pools/default/custom/vol/"))

	// A ".." that is part of a path component (not its own segment) is fine.
	assert.NoError(t, assertSafePath("/var/lib/lxd/vol..name"))

	// Non-absolute paths are rejected.
	assert.Error(t, assertSafePath(""))
	assert.Error(t, assertSafePath("."))
	assert.Error(t, assertSafePath("relative/path"))

	// Option-like paths, which rsync could otherwise interpret as flags, are
	// rejected because they are not absolute.
	assert.Error(t, assertSafePath("-e/tmp/x"))
	assert.Error(t, assertSafePath("--rsh=/tmp/x"))
	assert.Error(t, assertSafePath("--rsync-path=touch /tmp/pwn"))

	// Paths containing a ".." segment, which could traverse outside of the
	// intended directory, are rejected.
	assert.Error(t, assertSafePath("/foo/bar/baz/../../../etc/passwd"))
	assert.Error(t, assertSafePath("/var/lib/lxd/storage-pools/default/custom/../../../../etc"))
	assert.Error(t, assertSafePath("/.."))
}

// Test assertSafeName.
func TestAssertSafeName(t *testing.T) {
	// Names without whitespace or control characters are accepted, including
	// the project separator, snapshot delimiter, and characters that are valid
	// in storage volume names but harmless in the non-shell rsync "-e" command.
	assert.NoError(t, assertSafeName("vol"))
	assert.NoError(t, assertSafeName("default_vol"))
	assert.NoError(t, assertSafeName("default_vol/snap0"))
	assert.NoError(t, assertSafeName("valid@volume"))
	assert.NoError(t, assertSafeName("valid#volume"))
	assert.NoError(t, assertSafeName("valid;volume"))
	assert.NoError(t, assertSafeName("valid&volume"))

	// A ".." within a segment (not a whole segment) is fine.
	assert.NoError(t, assertSafeName("valid..volume"))

	// Empty names are rejected.
	assert.Error(t, assertSafeName(""))

	// Names containing whitespace, which rsync would split into additional
	// arguments to the remote command, are rejected.
	assert.Error(t, assertSafeName("invalid volume"))
	assert.Error(t, assertSafeName("invalid\tvolume"))
	assert.Error(t, assertSafeName("invalid\nvolume"))
	assert.Error(t, assertSafeName("trailing "))

	// Names containing control characters are rejected.
	assert.Error(t, assertSafeName("invalid\x00volume"))

	// Non-ASCII whitespace, separator, control and format characters are
	// rejected too (the check is Unicode-aware, not ASCII-only), while
	// legitimate non-ASCII letters are accepted.
	assert.NoError(t, assertSafeName("v\u00f6lume"))       // o with diaeresis.
	assert.Error(t, assertSafeName("invalid\u00a0volume")) // No-break space.
	assert.Error(t, assertSafeName("invalid\u2028volume")) // Line separator.
	assert.Error(t, assertSafeName("invalid\u202evolume")) // Right-to-left override.
	assert.Error(t, assertSafeName("invalid\u200bvolume")) // Zero-width space.

	// Names beginning with "-" are allowed: Send passes "--" to "lxd netcat"
	// before the positional arguments, so cobra never parses the name as a flag.
	// ValidVolumeName permits leading hyphens, so rejecting them here would
	// break migration of such volumes.
	assert.NoError(t, assertSafeName("-vol"))
	assert.NoError(t, assertSafeName("-valid-volume"))

	// Absolute names, which could escape the log directory used by
	// "lxd netcat", are rejected.
	assert.Error(t, assertSafeName("/vol"))
	assert.Error(t, assertSafeName("/etc/passwd"))

	// Names that traverse outside of the intended log directory used by
	// "lxd netcat" are rejected.
	assert.Error(t, assertSafeName(".."))
	assert.Error(t, assertSafeName("../etc"))
	assert.Error(t, assertSafeName("vol/../../etc"))
}

// Test that the rsync entry points reject option-like paths before invoking
// rsync, so that a path beginning with "-" can never be treated as an option.
func TestRsyncRejectsOptionLikePaths(t *testing.T) {
	// A path beginning with "-" looks like an rsync option such as --rsh.
	const optionLikePath = "--rsh=/tmp/x"

	_, err := LocalCopy(optionLikePath, "/tmp/dest", "", false)
	assert.ErrorContains(t, err, "must be absolute")

	_, err = CopyFile(optionLikePath, "/tmp/dest", "", false)
	assert.ErrorContains(t, err, "must be absolute")

	_, err = LocalCopy("/tmp/src", optionLikePath, "", false)
	assert.ErrorContains(t, err, "must be absolute")

	_, err = CopyFile("/tmp/src", optionLikePath, "", false)
	assert.ErrorContains(t, err, "must be absolute")

	err = Send("vol", optionLikePath, nil, nil, nil, "", "")
	assert.ErrorContains(t, err, "must be absolute")

	err = Recv(optionLikePath, nil, nil, nil)
	assert.ErrorContains(t, err, "must be absolute")
}

// Test that the rsync entry points reject paths containing ".." segments before
// invoking rsync, so that a crafted path cannot traverse outside of its
// intended directory.
func TestRsyncRejectsTraversalPaths(t *testing.T) {
	// A path with ".." segments could otherwise escape the source or
	// destination directory.
	const traversalPath = "/var/lib/lxd/storage-pools/default/custom/../../../../etc"

	_, err := LocalCopy(traversalPath, "/tmp/dest", "", false)
	assert.ErrorContains(t, err, "must not contain")

	_, err = CopyFile(traversalPath, "/tmp/dest", "", false)
	assert.ErrorContains(t, err, "must not contain")

	_, err = LocalCopy("/tmp/src", traversalPath, "", false)
	assert.ErrorContains(t, err, "must not contain")

	_, err = CopyFile("/tmp/src", traversalPath, "", false)
	assert.ErrorContains(t, err, "must not contain")

	err = Send("vol", traversalPath, nil, nil, nil, "", "")
	assert.ErrorContains(t, err, "must not contain")

	err = Recv(traversalPath, nil, nil, nil)
	assert.ErrorContains(t, err, "must not contain")
}

// Test that Send rejects a name containing whitespace or control characters
// before invoking rsync, so that a crafted name can never inject additional
// arguments into the rsync "-e" remote shell command.
func TestSendRejectsUnsafeNames(t *testing.T) {
	// A name containing whitespace would be split by rsync into extra arguments
	// to the remote command.
	err := Send("vol name", "/tmp/src", nil, nil, nil, "", "")
	assert.ErrorContains(t, err, "whitespace or control characters")

	// An empty name is rejected too.
	err = Send("", "/tmp/src", nil, nil, nil, "", "")
	assert.ErrorContains(t, err, "whitespace or control characters")

	// A name with ".." segments could escape the log directory used by
	// "lxd netcat".
	err = Send("vol/../../etc", "/tmp/src", nil, nil, nil, "", "")
	assert.ErrorContains(t, err, "local path")

	// Absolute names are not local paths and must be rejected.
	err = Send("/etc/passwd", "/tmp/src", nil, nil, nil, "", "")
	assert.ErrorContains(t, err, "local path")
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
		capturedEnvs = append(capturedEnvs, slices.Clone(cmd.Env))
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
		capturedArgs = slices.Clone(cmd.Args)
		capturedXattrs = xattrs
		return nil, errSkipExec
	}

	supportsConfineRoot = func() bool { return true }
	err := Recv(dstPath, nil, nil, nil)
	require.ErrorIs(t, err, errSkipExec)
	assert.False(t, capturedXattrs)

	confineIdx := slices.Index(capturedArgs, "--confine-root="+dstPath)
	sepIdx := slices.Index(capturedArgs, "--")
	require.NotEqual(t, -1, confineIdx)
	require.NotEqual(t, -1, sepIdx)
	assert.Less(t, confineIdx, sepIdx)

	supportsConfineRoot = func() bool { return false }
	err = Recv(dstPath, nil, nil, []string{"xattrs"})
	require.ErrorIs(t, err, errSkipExec)
	assert.True(t, capturedXattrs)
	assert.NotContains(t, capturedArgs, "--confine-root="+dstPath)
}
