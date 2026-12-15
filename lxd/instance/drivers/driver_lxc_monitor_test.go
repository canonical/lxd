package drivers

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLxcCommandSocket(t *testing.T) {
	lxcPath := "/var/snap/lxd/common/lxd/containers"
	longName := strings.Repeat("p", 30) + "_" + strings.Repeat("c", 40)

	tests := []struct {
		name     string
		instance string
		expected string
	}{
		{
			name:     "short name uses the path",
			instance: "proj_c1",
			expected: "@" + lxcPath + "/proj_c1/command",
		},
		{
			name:     "longest name using the path",
			instance: strings.Repeat("a", 105-len(lxcPath+"//command")),
			expected: "@" + lxcPath + "/" + strings.Repeat("a", 105-len(lxcPath+"//command")) + "/command",
		},
		{
			name:     "long name uses the hash",
			instance: longName,
			expected: "@lxc/2f55f1171ff19fcd/command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, lxcCommandSocket(lxcPath, tt.instance))
		})
	}
}

func TestLxcCommandSocketConflict(t *testing.T) {
	lxcPath := "/var/snap/lxd/common/lxd/containers"
	longName := strings.Repeat("p", 30) + "_" + strings.Repeat("c", 40)

	tests := []struct {
		name     string
		instance string
		others   []string
		conflict string
	}{
		{
			name:     "short names are never shared",
			instance: "proj_c1",
			others:   []string{"proj_c1"},
		},
		{
			name:     "different long names",
			instance: longName,
			others:   []string{"proj_c1", longName + "x"},
		},
		{
			name:     "long name with the same hash",
			instance: longName,
			others:   []string{"proj_c1", longName},
			conflict: longName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			other, conflict := lxcCommandSocketConflict(lxcPath, tt.instance, tt.others)
			assert.Equal(t, tt.conflict != "", conflict)
			assert.Equal(t, tt.conflict, other)
		})
	}
}

func TestLxcSocketHolder(t *testing.T) {
	addr := fmt.Sprintf("@lxd-test/%d/%s/command", os.Getpid(), t.Name())

	// Nothing listens yet.
	cred, err := lxcSocketHolder(addr, os.Geteuid())
	require.NoError(t, err)
	assert.Nil(t, cred)

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(fd) }()

	require.NoError(t, unix.Bind(fd, &unix.SockaddrUnix{Name: addr}))
	require.NoError(t, unix.Listen(fd, 16))

	// A listener of the expected user is accepted.
	cred, err = lxcSocketHolder(addr, os.Geteuid())
	require.NoError(t, err)
	require.NotNil(t, cred)
	assert.Equal(t, int32(os.Getpid()), cred.Pid)

	// A listener of any other user is refused.
	cred, err = lxcSocketHolder(addr, os.Geteuid()+1)
	assert.Error(t, err)
	assert.Nil(t, cred)
}

func TestLxcMonitorQuery(t *testing.T) {
	lxcPath := fmt.Sprintf("/lxd-test/%d", os.Getpid())
	name := "c1"

	queried := false
	query := func() error {
		queried = true
		return nil
	}

	// A container with no LXC monitor is not running, and is not queried.
	running, err := lxcMonitorQuery(lxcPath, name, query)
	require.NoError(t, err)
	assert.False(t, running)
	assert.False(t, queried)

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(fd) }()

	require.NoError(t, unix.Bind(fd, &unix.SockaddrUnix{Name: lxcCommandSocket(lxcPath, name)}))
	require.NoError(t, unix.Listen(fd, 16))

	running, err = lxcMonitorQuery(lxcPath, name, query)
	require.NoError(t, err)
	assert.True(t, running)
	assert.True(t, queried)

	// The monitor going away during the query means the container is not running.
	running, err = lxcMonitorQuery(lxcPath, name, func() error {
		return unix.Close(fd)
	})
	require.NoError(t, err)
	assert.False(t, running)
}
