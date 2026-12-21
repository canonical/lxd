package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/network"
)

func TestParseAddr(t *testing.T) {
	tests := []struct {
		name       string
		address    string
		expected   *deviceConfig.ProxyAddress
		shouldFail bool
	}{
		// Port testing
		{
			"Single port",
			"tcp:127.0.0.1:2000",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "127.0.0.1",
				Ports:    []uint64{2000},
				Abstract: false,
			},
			false,
		},
		{
			"Multiple ports",
			"tcp:127.0.0.1:2000,2002",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "127.0.0.1",
				Ports: []uint64{
					2000,
					2002,
				},
				Abstract: false,
			},
			false,
		},
		{
			"Port range",
			"tcp:127.0.0.1:2000-2002",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "127.0.0.1",
				Ports: []uint64{
					2000,
					2001,
					2002,
				},
				Abstract: false,
			},
			false,
		},
		{
			"Mixed ports and port ranges",
			"tcp:127.0.0.1:2000,2002,3000-3003,4000-4003",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "127.0.0.1",
				Ports: []uint64{
					2000,
					2002,
					3000,
					3001,
					3002,
					3003,
					4000,
					4001,
					4002,
					4003,
				},
				Abstract: false,
			},
			false,
		},
		// connType testing
		{
			"UDP",
			"udp:127.0.0.1:2000",
			&deviceConfig.ProxyAddress{
				ConnType: "udp",
				Address:  "127.0.0.1",
				Ports:    []uint64{2000},
				Abstract: false,
			},
			false,
		},
		{
			"Unix socket",
			"unix:/foobar",
			&deviceConfig.ProxyAddress{
				ConnType: "unix",
				Address:  "/foobar",
				Abstract: false,
			},
			false,
		},
		{
			"Abstract unix socket",
			"unix:@/foobar",
			&deviceConfig.ProxyAddress{
				ConnType: "unix",
				Address:  "@/foobar",
				Abstract: true,
			},
			false,
		},
		{
			"Unknown connection type",
			"bla:blub",
			nil,
			true,
		},
		// Address testing
		{
			"Valid IPv6 address (1)",
			"tcp:[fd39:2561:7238:91b5:0:0:0:0]:2000",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "fd39:2561:7238:91b5:0:0:0:0",
				Ports:    []uint64{2000},
				Abstract: false,
			},
			false,
		},
		{
			"Valid IPv6 address (2)",
			"tcp:[fd39:2561:7238:91b5::0]:2000",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "fd39:2561:7238:91b5::0",
				Ports:    []uint64{2000},
				Abstract: false,
			},
			false,
		},
		{
			"Valid IPv6 address (3)",
			"tcp:[::1]:2000",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "::1",
				Ports:    []uint64{2000},
				Abstract: false,
			},
			false,
		},
		{
			"Valid IPv6 address (4)",
			"tcp:[::]:2000",
			&deviceConfig.ProxyAddress{
				ConnType: "tcp",
				Address:  "::",
				Ports:    []uint64{2000},
				Abstract: false,
			},
			false,
		},
		{
			"Invalid IPv6 address (1)",
			"tcp:fd39:2561:7238:91b5:0:0:0:0:2000",
			nil,
			true,
		},
		{
			"Invalid IPv6 address (2)",
			"tcp:fd39:2561:7238:91b5::0:2000",
			nil,
			true,
		},
	}

	for i, tt := range tests {
		log.Printf("Running test #%d: %s", i, tt.name)
		addr, err := network.ProxyParseAddr(tt.address)
		if tt.shouldFail {
			require.Error(t, err)
			require.Nil(t, addr)
			continue
		}

		require.NoError(t, err)
		require.Equal(t, tt.expected, addr)
	}
}

func hasEffectiveCaps(t *testing.T, caps ...int) bool {
	t.Helper()

	data, err := os.ReadFile("/proc/self/status")
	require.NoError(t, err)

	for _, line := range strings.Split(string(data), "\n") {
		value, ok := strings.CutPrefix(line, "CapEff:")
		if !ok {
			continue
		}

		capEff, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		require.NoError(t, err)

		for _, capBit := range caps {
			if capEff&(uint64(1)<<capBit) == 0 {
				return false
			}
		}

		return true
	}

	t.Fatal("CapEff not found in /proc/self/status")
	return false
}

func TestSetUnixSocketOwnerAndMode(t *testing.T) {
	if !hasEffectiveCaps(t, unix.CAP_NET_ADMIN, unix.CAP_CHOWN, unix.CAP_DAC_OVERRIDE, unix.CAP_FOWNER) {
		t.Skip("Testing unix socket owner and mode requires CAP_NET_ADMIN, CAP_CHOWN, CAP_DAC_OVERRIDE, and CAP_FOWNER")
	}

	procSelfFd, err := unix.Open("/proc/self/fd", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(procSelfFd) })

	cwdFd, err := unix.Open(".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(cwdFd) })

	t.Run("path replaced by symlink", func(t *testing.T) {
		dir := t.TempDir()
		socket := filepath.Join(dir, "socket")
		moved := filepath.Join(dir, "moved")
		other := filepath.Join(dir, "other")

		require.NoError(t, os.WriteFile(other, nil, 0600))

		var otherBefore unix.Stat_t
		require.NoError(t, unix.Lstat(other, &otherBefore))

		listener, err := bindUnixSocket(socket, 0777)
		require.NoError(t, err)

		defer func() { _ = listener.Close() }()

		// Before listen(), no client can connect even before owner and mode are applied.
		connFd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		require.NoError(t, err)
		defer func() { _ = unix.Close(connFd) }()
		require.ErrorIs(t, unix.Connect(connFd, &unix.SockaddrUnix{Name: socket}), unix.ECONNREFUSED)

		// Replace the socket path with a link to another file.
		require.NoError(t, os.Rename(socket, moved))
		require.NoError(t, os.Symlink(other, socket))

		require.NoError(t, setUnixSocketOwnerAndMode(listener, 1234, 5678, 0660, procSelfFd, cwdFd))

		var st unix.Stat_t

		require.NoError(t, unix.Lstat(moved, &st))
		require.Equal(t, []uint32{1234, 5678}, []uint32{st.Uid, st.Gid})
		require.Equal(t, uint32(0660), st.Mode&0777)

		require.NoError(t, unix.Lstat(other, &st))
		require.Equal(t, []uint32{otherBefore.Uid, otherBefore.Gid}, []uint32{st.Uid, st.Gid})
		require.Equal(t, otherBefore.Mode&0777, st.Mode&0777)
	})

	t.Run("default ACL preserves requested mode", func(t *testing.T) {
		setfacl, err := exec.LookPath("setfacl")
		if err != nil {
			t.Skip("setfacl is not installed")
		}

		dir := t.TempDir()
		err = exec.Command(setfacl, "-d", "-m", "u::rwx,g::---,o::---", dir).Run()
		if err != nil {
			t.Skipf("Filesystem does not support default ACLs: %v", err)
		}

		socket := filepath.Join(dir, "socket")
		listener, err := listenUnixSocket(socket, 1234, 5678, 0660, procSelfFd, cwdFd)
		require.NoError(t, err)

		defer func() { _ = listener.Close() }()

		var st unix.Stat_t
		require.NoError(t, unix.Lstat(socket, &st))
		require.Equal(t, []uint32{1234, 5678}, []uint32{st.Uid, st.Gid})
		require.Equal(t, uint32(0660), st.Mode&0777)
	})

	t.Run("extended default ACL is cleared", func(t *testing.T) {
		setfacl, err := exec.LookPath("setfacl")
		if err != nil {
			t.Skip("setfacl is not installed")
		}

		dir := t.TempDir()
		err = exec.Command(setfacl, "-d", "-m", "u::rwx,u:60000:rw-,g::---,m::---,o::---", dir).Run()
		if err != nil {
			t.Skipf("Filesystem does not support default ACLs: %v", err)
		}

		socket := filepath.Join(dir, "socket")
		listener, err := listenUnixSocket(socket, 1234, 5678, 0660, procSelfFd, cwdFd)
		require.NoError(t, err)

		defer func() { _ = listener.Close() }()

		var st unix.Stat_t
		require.NoError(t, unix.Lstat(socket, &st))
		require.Equal(t, []uint32{1234, 5678}, []uint32{st.Uid, st.Gid})
		require.Equal(t, uint32(0660), st.Mode&0777)

		_, err = unix.Getxattr(socket, "system.posix_acl_access", nil)
		require.ErrorIs(t, err, unix.ENODATA)
	})
}

func TestGetListenerFileFamily(t *testing.T) {
	tests := []struct {
		protocol string
		addr     string
		family   int
	}{
		{"tcp", "0.0.0.0:0", unix.AF_INET},
		{"tcp", "[::ffff:0.0.0.0]:0", unix.AF_INET},
		{"tcp", "127.0.0.1:0", unix.AF_INET},
		{"tcp", "[::]:0", unix.AF_INET6},
		{"udp", "0.0.0.0:0", unix.AF_INET},
		{"udp", "[::]:0", unix.AF_INET6},
	}

	for _, tt := range tests {
		file, err := getListenerFile(tt.protocol, tt.addr)
		require.NoError(t, err)

		family, err := unix.GetsockoptInt(int(file.Fd()), unix.SOL_SOCKET, unix.SO_DOMAIN)
		require.NoError(t, err)
		require.NoError(t, file.Close())

		// The IPv4 wildcard address must not listen on IPv6 too.
		require.Equal(t, tt.family, family, "%s:%s", tt.protocol, tt.addr)
	}
}

func TestOpenListenDir(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	require.NoError(t, os.Mkdir(realDir, 0700))

	sameDir := func(t *testing.T, f *os.File, path string) {
		t.Helper()

		var got unix.Stat_t
		require.NoError(t, unix.Fstat(int(f.Fd()), &got))

		var want unix.Stat_t
		require.NoError(t, unix.Stat(path, &want))
		require.Equal(t, want.Dev, got.Dev)
		require.Equal(t, want.Ino, got.Ino)
	}

	t.Run("plain directory", func(t *testing.T) {
		f, name, err := openListenDir(filepath.Join(realDir, "sock"))
		require.NoError(t, err)
		defer func() { _ = f.Close() }()

		require.Equal(t, "sock", name)
		sameDir(t, f, realDir)
	})

	t.Run("symlink not owned by root", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		require.NoError(t, os.Symlink(realDir, link))
		if os.Geteuid() == 0 {
			require.NoError(t, os.Lchown(link, 1000, 1000))
		}

		_, _, err := openListenDir(filepath.Join(link, "sock"))
		require.Error(t, err)
	})

	t.Run("symlink owned by root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Needs root to create a symlink owned by root")
		}

		link := filepath.Join(dir, "rootlink")
		require.NoError(t, os.Symlink(realDir, link))

		f, name, err := openListenDir(filepath.Join(link, "sock"))
		require.NoError(t, err)
		defer func() { _ = f.Close() }()

		require.Equal(t, "sock", name)
		sameDir(t, f, realDir)
	})
}
