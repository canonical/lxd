package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildRsyncSendArgs(t *testing.T) {
	tmpDir := t.TempDir()
	srcRootfs := filepath.Join(tmpDir, "rootfs")
	rsyncCmd := "sh -c \"/usr/bin/lxc-to-lxd netcat " + filepath.Join(tmpDir, "sock") + "\""

	args := buildRsyncSendArgs(srcRootfs, rsyncCmd, "")
	require.Contains(t, args, "--exclude=/rootfs/dev/*")
	require.NotContains(t, args, "--bwlimit=1000")

	// The remote shell command comes after the source and destination.
	srcIdx := slices.Index(args, srcRootfs)
	require.NotEqual(t, -1, srcIdx)
	require.Equal(t, []string{srcRootfs, "localhost:/tmp/foo", "-e", rsyncCmd}, args[srcIdx:])

	// Extra rsync arguments are passed through.
	args = buildRsyncSendArgs(srcRootfs, rsyncCmd, "--bwlimit=1000")
	require.Contains(t, args, "--bwlimit=1000")
}
