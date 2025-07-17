package main

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/mux"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/events"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/linux"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/ucred"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/version"
	"github.com/canonical/lxd/shared/ws"
)

type hoistFunc func(f func(*Daemon, instance.Instance, http.ResponseWriter, *http.Request) response.Response, d *Daemon) func(http.ResponseWriter, *http.Request)

// DevLxdServer creates an http.Server capable of handling requests against the
// /dev/lxd Unix socket endpoint created inside containers.
func devLxdServer(d *Daemon) *http.Server {
	return &http.Server{
		Handler:        devLxdAPI(d, hoistReq),
		ConnState:      pidMapper.ConnStateHandler,
		ConnContext:    request.SaveConnectionInContext,
		MaxHeaderBytes: util.HTTPServerMaxHeaderBytes,
	}
}

type devLxdHandler struct {
	path string

	/*
	 * This API will have to be changed slightly when we decide to support
	 * websocket events upgrading, but since we don't have events on the
	 * server side right now either, I went the simple route to avoid
	 * needless noise.
	 */
	f func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response
}

var devlxdConfigGet = devLxdHandler{"/1.0/config", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if shared.IsFalse(c.ExpandedConfig()["security.devlxd"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	filtered := []string{}
	for k := range c.ExpandedConfig() {
		if strings.HasPrefix(k, "user.") || strings.HasPrefix(k, "cloud-init.") {
			filtered = append(filtered, fmt.Sprintf("/1.0/config/%s", k))
		}
	}

	return response.DevLxdResponse(http.StatusOK, filtered, "json", c.Type() == instancetype.VM)
}}

var devlxdConfigKeyGet = devLxdHandler{"/1.0/config/{key}", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if shared.IsFalse(c.ExpandedConfig()["security.devlxd"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	key, err := url.PathUnescape(mux.Vars(r)["key"])
	if err != nil {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusBadRequest, "bad request"), c.Type() == instancetype.VM)
	}

	if !strings.HasPrefix(key, "user.") && !strings.HasPrefix(key, "cloud-init.") {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	value, ok := c.ExpandedConfig()[key]
	if !ok {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusNotFound, "not found"), c.Type() == instancetype.VM)
	}

	return response.DevLxdResponse(http.StatusOK, value, "raw", c.Type() == instancetype.VM)
}}

var devlxdImageExport = devLxdHandler{"/1.0/images/{fingerprint}/export", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if shared.IsFalse(c.ExpandedConfig()["security.devlxd"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	if shared.IsFalseOrEmpty(c.ExpandedConfig()["security.devlxd.images"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	// Use by security checks to distinguish devlxd vs lxd APIs
	r.RemoteAddr = "@devlxd"

	resp := imageExport(d, r)

	err := resp.Render(w)
	if err != nil {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
	}

	return response.DevLxdResponse(http.StatusOK, "", "raw", c.Type() == instancetype.VM)
}}

var devlxdMetadataGet = devLxdHandler{"/1.0/meta-data", func(d *Daemon, inst instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if shared.IsFalse(inst.ExpandedConfig()["security.devlxd"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), inst.Type() == instancetype.VM)
	}

	value := inst.ExpandedConfig()["user.meta-data"]

	return response.DevLxdResponse(http.StatusOK, fmt.Sprintf("#cloud-config\ninstance-id: %s\nlocal-hostname: %s\n%s", inst.CloudInitID(), inst.Name(), value), "raw", inst.Type() == instancetype.VM)
}}

var devlxdEventsGet = devLxdHandler{"/1.0/events", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if shared.IsFalse(c.ExpandedConfig()["security.devlxd"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	typeStr := r.FormValue("type")
	if typeStr == "" {
		typeStr = "config,device"
	}

	// Keep each known event type once, as every event is matched against the whole list.
	requestedTypes := strings.Split(typeStr, ",")
	types := []string{}
	for _, entry := range []string{"config", "device"} {
		if shared.StringInSlice(entry, requestedTypes) {
			types = append(types, entry)
		}
	}

	var listenerConnection events.EventListenerConnection
	var resp response.Response

	// If the client has not requested a websocket connection then fallback to long polling event stream mode.
	if r.Header.Get("Upgrade") == "websocket" {
		conn, err := ws.Upgrader.Upgrade(w, r, nil)
		if err != nil {
			return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		defer func() { _ = conn.Close() }() // Ensure listener below ends when this function ends.

		listenerConnection = events.NewWebsocketListenerConnection(conn)

		resp = response.DevLxdResponse(http.StatusOK, "websocket", "websocket", c.Type() == instancetype.VM)
	} else {
		h, ok := w.(http.Hijacker)
		if !ok {
			return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		conn, _, err := h.Hijack()
		if err != nil {
			return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		defer func() { _ = conn.Close() }() // Ensure listener below ends when this function ends.

		listenerConnection, err = events.NewStreamListenerConnection(conn)
		if err != nil {
			return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		resp = response.DevLxdResponse(http.StatusOK, "", "raw", c.Type() == instancetype.VM)
	}

	listener, err := d.devlxdEvents.AddListener(c.ID(), listenerConnection, types)
	if err != nil {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
	}

	logger.Debug("New container event listener", logger.Ctx{"instance": c.Name(), "project": c.Project().Name, "listener_id": listener.ID})
	listener.Wait(r.Context())

	return resp
}}

var devlxdAPIGet = devLxdHandler{"/1.0", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	location := "none"

	if d.serverClustered {
		location = c.Location()
	}

	return response.DevLxdResponse(http.StatusOK, api.DevLXDGet{APIVersion: version.APIVersion, Location: location, InstanceType: c.Type().String()}, "json", c.Type() == instancetype.VM)
}}

var devlxdDevicesGet = devLxdHandler{"/1.0/devices", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if shared.IsFalse(c.ExpandedConfig()["security.devlxd"]) {
		return response.DevLxdErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	// Populate NIC hwaddr from volatile if not explicitly specified.
	// This is so cloud-init running inside the instance can identify the NIC when the interface name is
	// different than the LXD device name (such as when run inside a VM).
	localConfig := c.LocalConfig()
	devices := c.ExpandedDevices()
	for devName, devConfig := range devices {
		if devConfig["type"] == "nic" && devConfig["hwaddr"] == "" && localConfig[fmt.Sprintf("volatile.%s.hwaddr", devName)] != "" {
			devices[devName]["hwaddr"] = localConfig[fmt.Sprintf("volatile.%s.hwaddr", devName)]
		}
	}

	return response.DevLxdResponse(http.StatusOK, c.ExpandedDevices(), "json", c.Type() == instancetype.VM)
}}

var handlers = []devLxdHandler{
	{"/", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
		return response.DevLxdResponse(http.StatusOK, []string{"/1.0"}, "json", c.Type() == instancetype.VM)
	}},
	devlxdAPIGet,
	devlxdConfigGet,
	devlxdConfigKeyGet,
	devlxdMetadataGet,
	devlxdEventsGet,
	devlxdImageExport,
	devlxdDevicesGet,
}

func hoistReq(f func(*Daemon, instance.Instance, http.ResponseWriter, *http.Request) response.Response, d *Daemon) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		conn := ucred.GetConnFromContext(r.Context())
		unixConn := conn.(*net.UnixConn)
		cred := pidMapper.GetConnUcred(unixConn)
		if cred == nil {
			http.Error(w, pidNotInContainerErr.Error(), http.StatusInternalServerError)
			return
		}

		s := d.State()

		c, err := devlxdFindContainerForPID(s, cred.Pid)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// The lookup only describes the caller if it still held its PID afterwards.
		if !pidMapper.PeerAlive(unixConn) {
			http.Error(w, pidNotInContainerErr.Error(), http.StatusInternalServerError)
			return
		}

		// Access control
		rootUID := uint32(0)

		idmapset, err := c.CurrentIdmap()
		if err == nil && idmapset != nil {
			uid, _ := idmapset.ShiftIntoNs(0, 0)
			rootUID = uint32(uid)
		}

		if rootUID != cred.Uid {
			http.Error(w, "Access denied for non-root user", http.StatusUnauthorized)
			return
		}

		resp := f(d, c, w, r)
		_ = resp.Render(w)
	}
}

func devLxdAPI(d *Daemon, f hoistFunc) http.Handler {
	m := mux.NewRouter()
	m.UseEncodedPath() // Allow encoded values in path segments.

	for _, handler := range handlers {
		m.HandleFunc(handler.path, f(handler.f, d))
	}

	return m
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
// Either pidFd or startTime tells the process apart from a later one that reuses its PID.
type connPeer struct {
	cred      *unix.Ucred
	pidFd     *os.File
	startTime uint64 // Only set on kernels without pidfds.
}

// ConnPidMapper is threadsafe cache of unix connections to process IDs. We use this in hoistReq to determine
// the instance that the connection has been made from.
type ConnPidMapper struct {
	m     map[*net.UnixConn]connPeer
	mLock sync.Mutex
}

// ConnStateHandler is used in the `ConnState` field of the devlxd http.Server so that we can cache the process ID of the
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

		// Without a way to pin the peer the connection gets no identity and its requests are refused.
		peer, err := newConnPeer(unixConn, cred)
		if errors.Is(err, unix.ESRCH) || errors.Is(err, os.ErrNotExist) {
			logger.Debug("Peer of devlxd connection already exited", logger.Ctx{"pid": cred.Pid})
			return
		}

		if err != nil {
			logger.Warn("Failed pinning peer of devlxd connection", logger.Ctx{"pid": cred.Pid, "err": err})
			return
		}

		m.mLock.Lock()
		m.m[unixConn] = peer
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

// newConnPeer pins the process that opened a devLXD connection.
func newConnPeer(conn *net.UnixConn, cred *unix.Ucred) (connPeer, error) {
	pidFd, err := ucred.GetPeerPidFd(conn)
	if err == nil {
		return connPeer{cred: cred, pidFd: pidFd}, nil
	}

	if !errors.Is(err, unix.ENOPROTOOPT) {
		return connPeer{}, err
	}

	// Kernels older than 6.5 cannot tell, so pin the process that holds the PID now.
	// That can only be wrong if the PID was reused before the connection was accepted.
	pidFd, err = pidFdOpen(cred.Pid)
	if err == nil {
		return connPeer{cred: cred, pidFd: pidFd}, nil
	}

	if !errors.Is(err, unix.ENOSYS) {
		return connPeer{}, err
	}

	// Kernels older than 5.3 have no pidfds, so record when the process holding the PID started.
	startTime, err := procStartTime(cred.Pid)
	if err != nil {
		return connPeer{}, err
	}

	return connPeer{cred: cred, startTime: startTime}, nil
}

// pidFdOpen returns a pidfd for the process that currently has the given PID.
func pidFdOpen(pid int32) (*os.File, error) {
	fd, err := unix.PidfdOpen(int(pid), 0)
	if err != nil {
		return nil, err
	}

	return os.NewFile(uintptr(fd), "pidfd"), nil
}

// procStartTime returns the start time, in clock ticks after boot, of the process that has the given PID.
// A process that later reuses the PID starts at a different time.
func procStartTime(pid int32) (uint64, error) {
	content, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}

	// The command name can contain spaces and parentheses, so the fields start after its last ")".
	end := strings.LastIndexByte(string(content), ')')
	if end < 0 {
		return 0, fmt.Errorf("Failed parsing /proc/%d/stat", pid)
	}

	// starttime is field 22, and the fields after the command name start at field 3.
	fields := strings.Fields(string(content[end+1:]))
	if len(fields) < 20 {
		return 0, fmt.Errorf("Failed parsing /proc/%d/stat", pid)
	}

	return strconv.ParseUint(fields[19], 10, 64)
}

// forget drops the stored peer of a connection and closes its pidfd.
func (m *ConnPidMapper) forget(conn *net.UnixConn) {
	m.mLock.Lock()
	defer m.mLock.Unlock()

	peer, ok := m.m[conn]
	if !ok {
		return
	}

	if peer.pidFd != nil {
		_ = peer.pidFd.Close()
	}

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

	if peer.pidFd != nil {
		// The lock keeps forget from closing the pidfd while it is in use.
		return linux.PidfdSendSignal(int(peer.pidFd.Fd()), 0, 0) == nil
	}

	startTime, err := procStartTime(peer.cred.Pid)
	return err == nil && startTime == peer.startTime
}

var pidNotInContainerErr = fmt.Errorf("pid not in container?")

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
			return nil, -1, fmt.Errorf("Failed to read status for PID %d: %w", candidateMonitorPID, err)
		}

		// Parse status file to find the parent PID and check if the NSpid matches the PID.
		nsPIDMatchesPID := false
		for line := range strings.SplitSeq(string(statusBytes), "\n") {
			ppidStr, found := strings.CutPrefix(line, "PPid:")
			if found {
				// ParseUint to avoid scanning for `-` sign.
				ppid, err := strconv.ParseUint(strings.TrimSpace(ppidStr), 10, 32)
				if err != nil {
					return nil, -1, fmt.Errorf("Failed to parse parent PID from status for PID %d: %w", candidateMonitorPID, err)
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
			return nil, -1, fmt.Errorf("Failed to read command line for PID %d: %w", candidateMonitorPID, err)
		}

		cmdLine := strings.TrimSuffix(string(cmdLineBytes), "\x00")

		// Check if command line starts with "[lxc monitor]".
		if !strings.HasPrefix(cmdLine, "[lxc monitor]") {
			return nil, parentPID, nil
		}

		// Extract the container name from the command line.
		parts := strings.Split(cmdLine, " ") // Container names can't have spaces.
		name := parts[len(parts)-1]

		projectName := api.ProjectDefaultName
		if strings.Contains(name, "_") {
			projectName, name, _ = strings.Cut(name, "_")
		}

		// Load the container instance by project and name.
		inst, err := instance.LoadByProjectAndName(s, projectName, name)
		if err != nil {
			return nil, -1, fmt.Errorf("Failed to load instance %q in project %q: %w", name, projectName, err)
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

// loadContainerFromLXCMonitorPID loads a container instance based on the name of its LXC monitor process PID.
// This function trusts that the lxcMonitorPID is the PID of the LXC monitor process for the container.
// It does not check the PID namespace, so it should only be used when the caller is sure that the PID is correct.
func loadContainerFromLXCMonitorPID(s *state.State, lxcMonitorPID int32) (instance.Container, error) {
	procPID := "/proc/" + strconv.Itoa(int(lxcMonitorPID))
	cmdLine, err := os.ReadFile(procPID + "/cmdline")
	if err != nil {
		return nil, err
	}

	// Container names can't have spaces.
	parts := strings.Split(string(cmdLine), " ")
	name := strings.TrimSuffix(parts[len(parts)-1], "\x00")

	projectName := api.ProjectDefaultName
	if strings.Contains(name, "_") {
		projectName, name, _ = strings.Cut(name, "_")
	}

	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return nil, err
	}

	if inst.Type() != instancetype.Container {
		return nil, api.StatusErrorf(http.StatusNotFound, "Instance %q in project %q is not a container", inst.Name(), inst.Project().Name)
	}

	c, ok := inst.(instance.Container)
	if !ok {
		return nil, fmt.Errorf("Invalid container type %T for %q in project %q", inst, inst.Name(), inst.Project().Name)
	}

	return c, nil
}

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
			return nil, pidNotInContainerErr // Don't return error to avoid leaking details about the process.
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
		logger.Warn("Failed to read devlxd origin PID namespace", logger.Ctx{"pid": originPID, "err": err})

		// Don't return error to avoid leaking details about the process.
		return nil, pidNotInContainerErr
	}

	// Fallback to loading all containers and checking their PID namespaces.
	// This is the approach used when the process isn't actually a descendant of the container's init process,
	// such as when using `lxc exec`.
	instances, err := instance.LoadNodeAll(s, instancetype.Container)
	if err != nil {
		logger.Warn("Failed loading instances for devlxd", logger.Ctx{"pid": originPID, "err": err})

		// Don't return error to avoid leaking details about the process.
		return nil, pidNotInContainerErr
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
			logger.Warn("Failed to read process init PID namespace", logger.Ctx{"project": c.Project().Name, "instance": c.Name(), "pid": initPID, "err": err})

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

	return nil, pidNotInContainerErr
}
