package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildRsyncSendArgs(t *testing.T) {
	rsyncCmd := `sh -c "/usr/bin/lxc-to-lxd netcat /run/lxd_rsync_1/sock"`

	args := buildRsyncSendArgs("/var/lib/lxc/c1/rootfs", rsyncCmd, "--bwlimit=100")

	require.Contains(t, args, "--exclude=/rootfs/dev/*")
	require.Contains(t, args, "--bwlimit=100")
	require.Equal(t, []string{"/var/lib/lxc/c1/rootfs", "localhost:/tmp/foo", "-e", rsyncCmd}, args[len(args)-4:])
}
