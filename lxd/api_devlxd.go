package main

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/linux"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/ucred"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
)

// devLXDServer creates an http.Server capable of handling requests against the
// /dev/lxd Unix socket endpoint created inside containers.
func devLXDServer(d *Daemon) *http.Server {
	return &http.Server{
		Handler:           devLXDAPI(d, containerAuthenticator{}),
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: util.HTTPServerReadTimeout,
		ReadTimeout:       util.HTTPServerReadTimeout,
		MaxHeaderBytes:    util.HTTPServerMaxHeaderBytes,
		ConnState:         pidMapper.ConnStateHandler,
		ConnContext:       request.SaveConnectionInContext,
	}
}

// containerAuthenticator implements DevLXDAuthenticator for Unix socket connections.
type containerAuthenticator struct{}

// IsVsock returns false indicating that this authenticator is not used for vsock connections.
func (containerAuthenticator) IsVsock() bool {
	return false
}

// hoistReqContainer identifies the calling container based on the Unix socket credentials,
// verifies it's the container's root user, and returns the container instance.
func (containerAuthenticator) AuthenticateInstance(d *Daemon, r *http.Request) (instance.Instance, error) {
	conn := ucred.GetConnFromContext(r.Context())

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, api.NewStatusError(http.StatusInternalServerError, "Not a unix connection")
	}

	cred := pidMapper.GetConnUcred(unixConn)
	if cred == nil {
		return nil, api.NewStatusError(http.StatusInternalServerError, errPIDNotInContainer.Error())
	}

	s := d.State()

	c, err := devlxdFindContainerForPID(s, cred.Pid)
	if err != nil {
		return nil, api.NewStatusError(http.StatusInternalServerError, err.Error())
	}

	// The lookup only describes the caller if it still held its PID afterwards.
	if !pidMapper.PeerAlive(unixConn) {
		return nil, api.NewStatusError(http.StatusInternalServerError, errPIDNotInContainer.Error())
	}

	// Access control
	rootUID := uint32(0)

	idmapset, err := c.CurrentIdmap()
	if err == nil && idmapset != nil {
		uid, _ := idmapset.ShiftIntoNs(0, 0)
		rootUID = uint32(uid)
	}

	if rootUID != cred.Uid {
		return nil, api.NewStatusError(http.StatusUnauthorized, "Access denied for non-root user")
	}

	return c, nil
}

/*
 * Everything below here is the guts of the unix socket bits. Unfortunately,
 * golang's API does not make this easy. What happens is:
 *
 * 1. We install a ConnState listener on the http.Server, which does the
 *    initial unix socket credential exchange. When we get a connection started
 *    event, we use SO_PEERCRED to extract the creds for the socket.
 *
 * 2. We store a map from the connection pointer to the pid for that
 *    connection, so that once the HTTP negotiation occurrs and we get a
 *    ResponseWriter, we know (because we negotiated on the first byte) which
 *    pid the connection belogs to.
 *
 * 3. Regular HTTP negotiation and dispatch occurs via net/http.
 *
 * 4. When rendering the response via ResponseWriter, we match its underlying
 *    connection against what we stored in step (2) to figure out which container
 *    it came from.
 */

/*
 * We keep this in a global so that we can reference it from the server and
 * from our http handlers, since there appears to be no way to pass information
 * around here.
 */
var pidMapper = ConnPidMapper{m: map[*net.UnixConn]connPeer{}}

// connPeer identifies the process that opened a devLXD connection.
type connPeer struct {
	cred  *unix.Ucred
	pidFd *os.File // Tells the process apart from a later one that reuses its PID.
}

// ConnPidMapper is threadsafe cache of unix connections to process IDs. We use this in hoistReq to determine
// the instance that the connection has been made from.
type ConnPidMapper struct {
	m     map[*net.UnixConn]connPeer
	mLock sync.Mutex
}

// ConnStateHandler is used in the `ConnState` field of the devLXD http.Server so that we can cache the process ID of the
// caller when a new connection is made and delete it when the connection is closed.
func (m *ConnPidMapper) ConnStateHandler(conn net.Conn, state http.ConnState) {
	unixConn, _ := conn.(*net.UnixConn)
	if unixConn == nil {
		logger.Error("Invalid type for devlxd connection", logger.Ctx{"conn_type": fmt.Sprintf("%T", conn)})
		return
	}

	switch state {
	case http.StateNew:
		cred, err := ucred.GetCred(unixConn)
		if err != nil {
			logger.Debug("Error getting ucred for devlxd connection", logger.Ctx{"err": err})
			return
		}

		// Without a pidfd the connection gets no identity and its requests are refused.
		pidFd, err := peerPidFd(unixConn, cred.Pid)
		if errors.Is(err, unix.ESRCH) {
			logger.Debug("Peer of devlxd connection already exited", logger.Ctx{"pid": cred.Pid})
			return
		}

		if err != nil {
			logger.Warn("Failed getting pidfd for devlxd connection", logger.Ctx{"pid": cred.Pid, "err": err})
			return
		}

		m.mLock.Lock()
		m.m[unixConn] = connPeer{cred: cred, pidFd: pidFd}
		m.mLock.Unlock()
	case http.StateActive:
		return
	case http.StateIdle:
		return
	case http.StateHijacked:
		/*
		 * The "Hijacked" state indicates that the connection has been
		 * taken over from net/http. This is useful for things like
		 * developing websocket libraries, who want to upgrade the
		 * connection to a websocket one, and not use net/http any
		 * more. Whatever the case, we want to forget about it since we
		 * won't see it either.
		 */
		m.forget(unixConn)
	case http.StateClosed:
		m.forget(unixConn)
	default:
		logger.Debug("Unknown state for devlxd connection", logger.Ctx{"state": state.String()})
	}
}

// peerPidFd returns a pidfd for the process that opened a devLXD connection.
func peerPidFd(conn *net.UnixConn, pid int32) (*os.File, error) {
	pidFd, err := ucred.GetPeerPidFd(conn)
	if !errors.Is(err, unix.ENOPROTOOPT) {
		return pidFd, err
	}

	// Kernels older than 6.5 cannot tell, so pin the process that holds the PID now.
	// That can only be wrong if the PID was reused before the connection was accepted.
	return pidFdOpen(pid)
}

// pidFdOpen returns a pidfd for the process that currently has the given PID.
func pidFdOpen(pid int32) (*os.File, error) {
	fd, err := unix.PidfdOpen(int(pid), 0)
	if err != nil {
		return nil, err
	}

	return os.NewFile(uintptr(fd), "pidfd"), nil
}

// forget drops the stored peer of a connection and closes its pidfd.
func (m *ConnPidMapper) forget(conn *net.UnixConn) {
	m.mLock.Lock()
	defer m.mLock.Unlock()

	peer, ok := m.m[conn]
	if !ok {
		return
	}

	_ = peer.pidFd.Close()
	delete(m.m, conn)
}

// GetConnUcred returns a previously stored ucred associated to a connection.
// Returns nil if no ucred found for the connection.
func (m *ConnPidMapper) GetConnUcred(conn *net.UnixConn) *unix.Ucred {
	m.mLock.Lock()
	defer m.mLock.Unlock()
	return m.m[conn].cred
}

// PeerAlive reports whether the process that opened the connection still exists.
// Until it is gone, its PID cannot belong to another process.
func (m *ConnPidMapper) PeerAlive(conn *net.UnixConn) bool {
	m.mLock.Lock()
	defer m.mLock.Unlock()

	peer, ok := m.m[conn]
	if !ok {
		return false
	}

	// The lock keeps forget from closing the pidfd while it is in use.
	return linux.PidfdSendSignal(int(peer.pidFd.Fd()), 0, 0) == nil
}

// getLXCMonitorContainer returns the container instance for the candidateMonitorPID, but only if:
// 1. The process is a LXC monitor process (identified by the command line starting with "[lxc monitor]").
// 2. The process does not have a PID in another PID namespace (checked via the NSpid in /proc/<pid>/status).
// 3. The process name contains the container's name (extracted from /proc/<pid>/cmdline).
// If the process is not a LXC monitor process or has a PID in another PID namespace, it returns nil and the parent PID.
func getLXCMonitorContainer(s *state.State, candidateMonitorPID int32) (c instance.Container, parentPID int32, err error) {
	candidateMonitorPIDStr := strconv.FormatInt(int64(candidateMonitorPID), 10)

	// Extract the parent process ID and whether the NSpid matches the PID.
	{
		statusBytes, err := os.ReadFile("/proc/" + candidateMonitorPIDStr + "/status")
		if err != nil {
			return nil, -1, fmt.Errorf("Failed reading status for PID %d: %w", candidateMonitorPID, err)
		}

		// Parse status file to find the parent PID and check if the NSpid matches the PID.
		nsPIDMatchesPID := false
		for line := range strings.SplitSeq(string(statusBytes), "\n") {
			ppidStr, found := strings.CutPrefix(line, "PPid:")
			if found {
				// ParseUint to avoid scanning for `-` sign.
				ppid, err := strconv.ParseUint(strings.TrimSpace(ppidStr), 10, 32)
				if err != nil {
					return nil, -1, fmt.Errorf("Failed parsing parent PID from status for PID %d: %w", candidateMonitorPID, err)
				}

				if ppid > math.MaxInt32 {
					return nil, -1, fmt.Errorf("PPid value too large for PID %d: Upper bound exceeded", candidateMonitorPID)
				}

				parentPID = int32(ppid)
			}

			nspidStr, found := strings.CutPrefix(line, "NSpid:")
			if found {
				nsPIDMatchesPID = strings.TrimSpace(nspidStr) == candidateMonitorPIDStr
			}
		}

		if !nsPIDMatchesPID {
			// Process is not monitor as has a PID in another PID namespace.
			return nil, parentPID, nil
		}
	}

	// Read command line of the monitor process, extract the container name and load the container instance.
	{
		cmdLineBytes, err := os.ReadFile("/proc/" + candidateMonitorPIDStr + "/cmdline")
		if err != nil {
			return nil, -1, fmt.Errorf("Failed reading command line for PID %d: %w", candidateMonitorPID, err)
		}

		cmdLine := strings.TrimSuffix(string(cmdLineBytes), "\x00")

		// Check if command line starts with "[lxc monitor]".
		if !strings.HasPrefix(cmdLine, "[lxc monitor]") {
			return nil, parentPID, nil
		}

		// Extract the container name from the command line.
		name := cmdLine[strings.LastIndex(cmdLine, " ")+1:] // Container names can't have spaces.

		projectName := api.ProjectDefaultName
		p, n, found := strings.Cut(name, "_")
		if found {
			projectName = p
			name = n
		}

		// Load the container instance by project and name.
		inst, err := instance.LoadByProjectAndName(s, projectName, name)
		if err != nil {
			return nil, -1, fmt.Errorf("Failed loading instance %q in project %q: %w", name, projectName, err)
		}

		if inst.Type() != instancetype.Container {
			return nil, -1, api.StatusErrorf(http.StatusNotFound, "Instance %q in project %q is not a container", inst.Name(), inst.Project().Name)
		}

		c, ok := inst.(instance.Container)
		if !ok {
			return nil, -1, fmt.Errorf("Invalid container type %T for %q in project %q", inst, inst.Name(), inst.Project().Name)
		}

		return c, parentPID, nil // Successfully loaded the container instance.
	}
}

var errPIDNotInContainer = errors.New("Process ID not found in container")

// devlxdFindContainerForPID finds the container for a given devlxd origin process ID (originPID).
// The originPID does not need to be the LXC monitor process, but it should be in the same PID namespace as the
// container (this is enforced by the function).
func devlxdFindContainerForPID(s *state.State, originPID int32) (instance.Container, error) {
	/*
	 * Try and figure out which container a pid is in. There is probably a
	 * better way to do this. Based on rharper's initial performance
	 * metrics, looping over every container and calling newLxdContainer is
	 * expensive, so I wanted to avoid that if possible, so this happens in
	 * a two step process:
	 *
	 * 1. Walk up the process tree until you see something that looks like
	 *    an lxc monitor process and extract its name from there.
	 *    This approach is used when a process is started within the container.
	 *
	 * 2. If this fails, it may be that someone did an `lxc exec foo -- bash`,
	 *    so the process isn't actually a descendant of the container's
	 *    init. In this case we just look through all the containers until
	 *    we find an init with a matching pid namespace. This is probably
	 *    uncommon, so hopefully the slowness won't hurt us.
	 */
	pid := originPID
	for pid > 1 {
		c, ppid, err := getLXCMonitorContainer(s, pid)
		if err != nil {
			logger.Warn("Failed matching PID to container for devlxd", logger.Ctx{"pid": pid, "err": err})
			return nil, errPIDNotInContainer // Don't return error to avoid leaking details about the process.
		}

		if c != nil {
			return c, nil // Matched to a container, stop the search.
		}

		// Continue walking up the process tree looking for LXC monitor processes.
		pid = ppid
	}

	// Get origin PID namespace.
	// This is used to check if the origin is in the same PID namespace as the container we are trying to find.
	originPIDNamespace, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", originPID))
	if err != nil {
		logger.Warn("Failed reading devlxd origin PID namespace", logger.Ctx{"pid": originPID, "err": err})

		// Don't return error to avoid leaking details about the process.
		return nil, errPIDNotInContainer
	}

	// Fallback to loading all containers and checking their PID namespaces.
	// This is the approach used when the process isn't actually a descendant of the container's init process,
	// such as when using `lxc exec`.
	instances, err := instance.LoadNodeAll(s, instancetype.Container)
	if err != nil {
		logger.Warn("Failed loading instances for devlxd", logger.Ctx{"pid": originPID, "err": err})

		// Don't return error to avoid leaking details about the process.
		return nil, errPIDNotInContainer
	}

	// Check if the container's PID namespace matches the originPIDNamespace.
	// Doesn't return an error to avoid leaking details about the process.
	checkPIDNamespace := func(c instance.Container, originPIDNamespace string) bool {
		initPID := c.InitPID()
		if initPID <= 0 {
			return false
		}

		pidNs, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", initPID))
		if err != nil {
			logger.Warn("Failed reading process init PID namespace", logger.Ctx{"project": c.Project().Name, "instance": c.Name(), "pid": initPID, "err": err})

			return false
		}

		if originPIDNamespace != pidNs {
			return false
		}

		return true
	}

	for _, inst := range instances {
		if inst.Type() != instancetype.Container {
			continue
		}

		c, ok := inst.(instance.Container)
		if !ok {
			continue
		}

		if !c.IsRunning() {
			continue
		}

		ok = checkPIDNamespace(c, originPIDNamespace)
		if !ok {
			continue
		}

		return c, nil
	}

	return nil, errPIDNotInContainer
}
