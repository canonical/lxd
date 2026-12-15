package drivers

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// lxcCommandSocket returns the abstract address of the command socket of a container's LXC monitor.
func lxcCommandSocket(lxcPath string, name string) string {
	path := lxcPath + "/" + name
	addr := "@" + path + "/command"

	// liblxc uses a hash of the path instead when the address does not fit in sun_path.
	if len(addr) < 107 {
		return addr
	}

	hash := fnv.New64a()
	_, _ = hash.Write([]byte(path))

	return fmt.Sprintf("@lxc/%016x/command", hash.Sum64())
}

// lxcCommandSocketConflict returns the first of the other liblxc names sharing the command socket of name, if any.
func lxcCommandSocketConflict(lxcPath string, name string, others []string) (string, bool) {
	addr := lxcCommandSocket(lxcPath, name)

	// Only the hashed form used for long names can be shared.
	if addr == "@"+lxcPath+"/"+name+"/command" {
		return "", false
	}

	for _, other := range others {
		if lxcCommandSocket(lxcPath, other) == addr {
			return other, true
		}
	}

	return "", false
}

// lxcMonitor returns the credentials of the process holding the command socket of a container's LXC monitor.
// It returns nil if nothing listens, and an error if another user holds the socket.
func lxcMonitor(lxcPath string, name string) (*unix.Ucred, error) {
	return lxcSocketHolder(lxcCommandSocket(lxcPath, name), os.Geteuid())
}

// lxcSocketHolder returns the credentials of the process listening on an abstract socket address.
// It returns nil if nothing listens, and an error if the listener does not belong to the expected user.
func lxcSocketHolder(addr string, uid int) (*unix.Ucred, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}

	defer func() { _ = unix.Close(fd) }()

	// Give a busy monitor up to 5 seconds to make room in its backlog, but never block on the listener.
	for i := 0; ; i++ {
		err = unix.Connect(fd, &unix.SockaddrUnix{Name: addr})
		if !errors.Is(err, unix.EAGAIN) || i >= 500 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if err != nil {
		if errors.Is(err, unix.ECONNREFUSED) {
			return nil, nil
		}

		return nil, fmt.Errorf("Failed connecting to LXC command socket %q: %w", addr, err)
	}

	// Anyone can bind an abstract socket, the peer credentials are those of the process that called listen().
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return nil, fmt.Errorf("Failed getting the owner of LXC command socket %q: %w", addr, err)
	}

	if int(cred.Uid) != uid {
		return nil, fmt.Errorf("LXC command socket %q is held by PID %d of user %d rather than by the LXC monitor", addr, cred.Pid, cred.Uid)
	}

	return cred, nil
}

// lxcMonitorQuery runs a liblxc query of a container's LXC monitor.
// It returns false unless the same monitor holds the command socket before and after the query.
func lxcMonitorQuery(lxcPath string, name string, query func() error) (bool, error) {
	before, err := lxcMonitor(lxcPath, name)
	if err != nil || before == nil {
		return false, err
	}

	err = query()
	if err != nil {
		return false, err
	}

	// liblxc opens its own connection, so check that it reached the same monitor.
	after, err := lxcMonitor(lxcPath, name)
	if err != nil {
		return false, err
	}

	// If the monitor went away, so did the container.
	return after != nil && *after == *before, nil
}
