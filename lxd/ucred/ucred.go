package ucred

import (
	"context"
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/endpoints/listeners"
	"github.com/canonical/lxd/lxd/request"
)

// ErrNotUnixSocket is returned when the underlying connection isn't a unix socket.
var ErrNotUnixSocket = errors.New("Connection is not a unix socket")

// GetCred returns the credentials from the remote end of a unix socket.
func GetCred(conn *net.UnixConn) (*unix.Ucred, error) {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}

	var ucred *unix.Ucred
	var ucredErr error
	err = rawConn.Control(func(fd uintptr) {
		ucred, ucredErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil {
		return nil, err
	}

	if ucredErr != nil {
		return nil, ucredErr
	}

	return ucred, nil
}

// GetPeerPidFd returns a pidfd for the process that connected the remote end of a unix socket.
// Unlike the PID from GetCred, it keeps referring to that process once the PID is reused.
func GetPeerPidFd(conn *net.UnixConn) (*os.File, error) {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}

	var pidFd int
	var pidFdErr error
	err = rawConn.Control(func(fd uintptr) {
		pidFd, pidFdErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
	})
	if err != nil {
		return nil, err
	}

	if pidFdErr != nil {
		return nil, pidFdErr
	}

	return os.NewFile(uintptr(pidFd), "pidfd"), nil
}

// GetConnFromContext extracts the connection from the request context on a HTTP listener.
func GetConnFromContext(ctx context.Context) net.Conn {
	// Type assertion check prevents panic. If the context doesn't contain a value,
	// or if the value is not of type net.Conn, a nil is returned.
	conn, _ := ctx.Value(request.CtxConn).(net.Conn)
	return conn
}

// GetCredFromContext extracts the unix credentials from the request context on a HTTP listener.
func GetCredFromContext(ctx context.Context) (*unix.Ucred, error) {
	conn := GetConnFromContext(ctx)
	unixConnPtr, ok := conn.(*net.UnixConn)
	if !ok {
		bufferedUnixConnPtr, ok := conn.(listeners.BufferedUnixConn)
		if !ok {
			return nil, ErrNotUnixSocket
		}

		unixConnPtr = bufferedUnixConnPtr.Unix()
	}

	return GetCred(unixConnPtr)
}
