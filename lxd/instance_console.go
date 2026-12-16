package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	liblxc "github.com/lxc/go-lxc"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/version"
	"github.com/canonical/lxd/shared/ws"
)

type consoleWs struct {
	// instance currently worked on
	instance instance.Instance

	// websocket connections to bridge pty fds to
	conns map[int]*websocket.Conn

	// map dynamic websocket connections to their associated console file
	dynamic map[*websocket.Conn]*os.File

	// set when the session ends, after which no websocket can connect
	closed bool

	// locks needed to access the "conns", "dynamic" and "closed" members
	connsLock sync.Mutex

	// channel to wait until all websockets are properly connected
	allConnected chan bool

	// channel to wait until the control socket is connected
	controlConnected chan bool

	// map file descriptors to secret
	fds map[int]string

	// terminal width
	width int

	// terminal height
	height int

	// channel type (either console or vga)
	protocol string

	// track either server or client disconnected
	consoleDone cancel.Canceller
}

// errConsoleEnded is returned to a websocket that connects after its console session ended.
var errConsoleEnded = errors.New("Console session has ended")

// errConsoleConnected is returned to a websocket that connects again for a channel that is already connected.
var errConsoleConnected = errors.New("Console channel is already connected")

// Metadata returns a map of metadata.
func (s *consoleWs) Metadata() map[string]any {
	fds := make(map[string]string, len(s.fds))
	for fd, secret := range s.fds {
		if fd == -1 {
			fds[api.SecretNameControl] = secret
		} else {
			fds[strconv.Itoa(fd)] = secret
		}
	}

	return map[string]any{"fds": fds}
}

// Connect connects to the websocket.
func (s *consoleWs) Connect(op *operations.Operation, r *http.Request, w http.ResponseWriter) error {
	err := op.CheckRequestor(r)
	if err != nil {
		return err
	}

	switch s.protocol {
	case instance.ConsoleTypeConsole:
		return s.connectConsole(r, w)
	case instance.ConsoleTypeVGA:
		return s.connectVGA(r, w)
	default:
		return fmt.Errorf("Unknown protocol %q", s.protocol)
	}
}

func (s *consoleWs) connectConsole(r *http.Request, w http.ResponseWriter) error {
	secret := r.FormValue("secret")
	if secret == "" {
		return errors.New("missing secret")
	}

	secretBytes := []byte(secret)

	for fd, fdSecret := range s.fds {
		if subtle.ConstantTimeCompare(secretBytes, []byte(fdSecret)) == 1 {
			conn, err := ws.Upgrader.Upgrade(w, r, nil)
			if err != nil {
				return err
			}

			ws.StartKeepAlive(conn)

			s.connsLock.Lock()
			if s.closed {
				s.connsLock.Unlock()
				_ = conn.Close()
				return errConsoleEnded
			}

			if s.conns[fd] != nil {
				s.connsLock.Unlock()
				_ = conn.Close()
				return errConsoleConnected
			}

			s.conns[fd] = conn

			if fd == -1 {
				s.signalControlConnected()
				s.connsLock.Unlock()
				return nil
			}

			for i, c := range s.conns {
				if i != -1 && c == nil {
					s.connsLock.Unlock()
					return nil
				}
			}
			s.connsLock.Unlock()

			s.allConnected <- true
			return nil
		}
	}

	/* If we didn't find the right secret, the user provided a bad one,
	 * which 403, not 404, since this operation actually exists */
	return os.ErrPermission
}

func (s *consoleWs) connectVGA(r *http.Request, w http.ResponseWriter) error {
	secret := r.FormValue("secret")
	if secret == "" {
		return errors.New("missing secret")
	}

	secretBytes := []byte(secret)

	for fd, fdSecret := range s.fds {
		if subtle.ConstantTimeCompare(secretBytes, []byte(fdSecret)) != 1 {
			continue
		}

		conn, err := ws.Upgrader.Upgrade(w, r, nil)
		if err != nil {
			return err
		}

		ws.StartKeepAlive(conn)

		if fd == -1 {
			logger.Debug("VGA control websocket connected")

			s.connsLock.Lock()
			if s.closed {
				s.connsLock.Unlock()
				_ = conn.Close()
				return errConsoleEnded
			}

			if s.conns[fd] != nil {
				s.connsLock.Unlock()
				_ = conn.Close()
				return errConsoleConnected
			}

			s.conns[fd] = conn
			s.signalControlConnected()
			s.connsLock.Unlock()

			return nil
		}

		logger.Debug("VGA dynamic websocket connected")

		console, _, err := s.instance.Console(r.Context(), "vga")
		if err != nil {
			_ = conn.Close()
			return err
		}

		// Record the channel before the mirror starts, so that the session teardown closes it.
		s.connsLock.Lock()
		if s.closed {
			s.connsLock.Unlock()
			_ = conn.Close()
			_ = console.Close()
			return errConsoleEnded
		}

		s.dynamic[conn] = console
		s.connsLock.Unlock()

		// Mirror the console and websocket.
		go func() {
			l := logger.AddContext(logger.Ctx{"address": conn.RemoteAddr().String()})

			defer l.Debug("Finished mirroring websocket")

			l.Debug("Started mirroring websocket")
			readDone, writeDone := ws.Mirror(conn, console)

			for readDone != nil && writeDone != nil {
				select {
				case <-readDone: //nolint:errcheck
					l.Debug("Finished mirroring console to websocket")
					readDone = nil
					s.consoleDone.Cancel()
				case <-writeDone: //nolint:errcheck
					l.Debug("Finished mirroring websocket to console")
					writeDone = nil
					s.consoleDone.Cancel()
				}
			}
		}()

		return nil
	}

	// If we didn't find the right secret, the user provided a bad one,
	// which 403, not 404, since this operation actually exists.
	return os.ErrPermission
}

// Do connects to the websocket and executes the operation.
func (s *consoleWs) Do(ctx context.Context, _ *operations.Operation) error {
	switch s.protocol {
	case instance.ConsoleTypeConsole:
		return s.doConsole(ctx)
	case instance.ConsoleTypeVGA:
		return s.doVGA(ctx)
	default:
		return fmt.Errorf("Unknown protocol %q", s.protocol)
	}
}

func (s *consoleWs) doConsole(ctx context.Context) error {
	defer logger.Debug("Console websocket finished")

	// Wait for the websockets, or end the session when the operation is cancelled first.
	select {
	case <-s.allConnected:
	case <-ctx.Done():
		conns, _ := s.endSession()
		closeConsoleWebsockets(conns)

		return ctx.Err()
	}

	// Get console from instance.
	console, consoleDisconnectCh, err := s.instance.Console(ctx, s.protocol)
	if err != nil {
		conns, _ := s.endSession()
		closeConsoleWebsockets(conns)

		return err
	}

	defer func() { _ = console.Close() }()

	// Detect size of window and set it into console.
	if s.width > 0 && s.height > 0 {
		_ = shared.SetSize(int(console.Fd()), s.width, s.height)
	}

	// Wait for control socket to connect and then read messages from the remote side in a loop.
	go func() {
		defer logger.Debug("Console control websocket finished")
		res := <-s.controlConnected
		if !res {
			return
		}

		for {
			s.connsLock.Lock()
			conn := s.conns[-1]
			s.connsLock.Unlock()

			_, r, err := conn.NextReader()
			if err != nil {
				logger.Debugf("Got error getting next reader: %v", err)
				s.consoleDone.Cancel()
				return
			}

			buf, err := io.ReadAll(r)
			if err != nil {
				logger.Debugf("Failed reading message: %v", err)
				break
			}

			command := api.InstanceConsoleControl{}

			err = json.Unmarshal(buf, &command)
			if err != nil {
				logger.Debugf("Failed unmarshaling control socket command: %s", err)
				continue
			}

			if command.Command == "window-resize" {
				winchWidth, err := strconv.Atoi(command.Args["width"])
				if err != nil {
					logger.Debugf("Cannot extract window width: %s", err)
					continue
				}

				winchHeight, err := strconv.Atoi(command.Args["height"])
				if err != nil {
					logger.Debugf("Cannot extract window height: %s", err)
					continue
				}

				err = shared.SetSize(int(console.Fd()), winchWidth, winchHeight)
				if err != nil {
					logger.Debugf("Failed setting window size to: %dx%d", winchWidth, winchHeight)
					continue
				}

				logger.Debugf("Set window size to: %dx%d", winchWidth, winchHeight)
			}
		}
	}()

	// Mirror the console and websocket.
	mirrorDoneCh := make(chan struct{})
	go func() {
		s.connsLock.Lock()
		conn := s.conns[0]
		s.connsLock.Unlock()

		l := logger.AddContext(logger.Ctx{"address": conn.RemoteAddr().String()})
		defer l.Debug("Finished mirroring websocket to console")

		l.Debug("Started mirroring websocket")
		readDone, writeDone := ws.Mirror(conn, console)

		<-readDone //nolint:errcheck
		l.Debug("Finished mirroring console to websocket")
		<-writeDone //nolint:errcheck
		close(mirrorDoneCh)
	}()

	// Wait until either the console, the websocket, or the operation context is done.
	select {
	case <-mirrorDoneCh:
	case <-s.consoleDone.Done():
	case <-ctx.Done():
	}

	close(consoleDisconnectCh)

	// Get the console and control websockets, and refuse the websockets that connect after this point.
	conns, _ := s.endSession()
	defer closeConsoleWebsockets(conns)

	// Write a reset escape sequence to the console to cancel any ongoing reads to the handle
	// and then close it. This ordering is important, close the console before closing the
	// websocket to ensure console doesn't get stuck reading.
	_, err = console.Write([]byte("\x1bc"))
	if err != nil {
		_ = console.Close()
		return err
	}

	err = console.Close()
	if err != nil {
		return err
	}

	// Report the cancel when the session ended because the operation was cancelled.
	return ctx.Err()
}

func (s *consoleWs) doVGA(ctx context.Context) error {
	defer logger.Debug("VGA websocket finished")

	// The control socket is used to terminate the operation.
	go func() {
		defer logger.Debug("VGA control websocket finished")
		res := <-s.controlConnected
		if !res {
			return
		}

		for {
			s.connsLock.Lock()
			conn := s.conns[-1]
			s.connsLock.Unlock()

			_, _, err := conn.NextReader()
			if err != nil {
				logger.Debugf("Got error getting next reader: %v", err)
				s.consoleDone.Cancel()
				return
			}
		}
	}()

	// Wait until the control channel is done or the context is cancelled.
	select {
	case <-s.consoleDone.Done():
	case <-ctx.Done():
	}

	// Get the control websocket and the dynamic channels, and refuse the websockets that connect after this point.
	conns, dynamic := s.endSession()

	var err error
	control := conns[-1]
	if control != nil {
		err = control.Close()
	}

	// Close all dynamic connections.
	for conn, console := range dynamic {
		_ = conn.Close()
		_ = console.Close()
	}

	// Report the cancel when the session ended because the operation was cancelled.
	if err == nil {
		err = ctx.Err()
	}

	return err
}

// signalControlConnected tells the control handler that the control websocket connected. The caller must hold
// connsLock and must have checked that the session has not ended.
func (s *consoleWs) signalControlConnected() {
	select {
	case s.controlConnected <- true:
	default:
		// The control handler was already told.
	}
}

// endSession marks the session as ended, so that no websocket can connect anymore, tells the control handler to end,
// and returns the websockets and the dynamic channels of the session.
func (s *consoleWs) endSession() (map[int]*websocket.Conn, map[*websocket.Conn]*os.File) {
	s.connsLock.Lock()
	defer s.connsLock.Unlock()

	if !s.closed {
		s.closed = true
		close(s.controlConnected)
	}

	return maps.Clone(s.conns), maps.Clone(s.dynamic)
}

// closeConsoleWebsockets closes each websocket that connected.
func closeConsoleWebsockets(conns map[int]*websocket.Conn) {
	for _, conn := range conns {
		if conn != nil {
			_ = conn.Close()
		}
	}
}

// swagger:operation POST /1.0/instances/{name}/console instances instance_console_post
//
//	Connect to console
//
//	Connects to the console of an instance.
//
//	The returned operation metadata will contain two websockets, one for data and one for control.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: body
//	    name: console
//	    description: Console request
//	    schema:
//	      $ref: "#/definitions/InstanceConsolePost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceConsolePost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	instanceType, err := urlInstanceTypeDetect(r)
	if err != nil {
		return response.SmartError(err)
	}

	projectName := request.ProjectParam(r)
	name := r.PathValue("name")
	if shared.IsSnapshot(name) {
		return response.BadRequest(errors.New("Invalid instance name"))
	}

	post := api.InstanceConsolePost{}
	buf, err := io.ReadAll(r.Body)
	if err != nil {
		return response.BadRequest(err)
	}

	err = json.Unmarshal(buf, &post)
	if err != nil {
		return response.BadRequest(err)
	}

	// Forward the request if the container is remote.
	client, err := cluster.ConnectIfInstanceIsRemote(r.Context(), s, projectName, name, instanceType)
	if err != nil {
		return response.SmartError(err)
	}

	if client != nil {
		url := api.NewURL().Path(version.APIVersion, "instances", name, "console").Project(projectName)
		opAPI, err := requestOperation(client, url, post)
		if err != nil {
			return response.SmartError(err)
		}

		return response.ForwardedOperationResponse(opAPI)
	}

	if post.Type == "" {
		post.Type = instance.ConsoleTypeConsole
	}

	// Basic parameter validation.
	if !slices.Contains([]string{instance.ConsoleTypeConsole, instance.ConsoleTypeVGA}, post.Type) {
		return response.BadRequest(fmt.Errorf("Unknown console type %q", post.Type))
	}

	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	if post.Type == instance.ConsoleTypeVGA && inst.Type() != instancetype.VM {
		return response.BadRequest(errors.New("VGA console is only supported by virtual machines"))
	}

	if !inst.IsRunning() {
		return response.BadRequest(errors.New("Instance is not running"))
	}

	if inst.IsFrozen() {
		return response.BadRequest(errors.New("Instance is frozen"))
	}

	ws := &consoleWs{}
	ws.fds = map[int]string{}
	ws.conns = map[int]*websocket.Conn{}
	ws.conns[-1] = nil
	ws.conns[0] = nil
	ws.consoleDone = cancel.New()
	ws.dynamic = map[*websocket.Conn]*os.File{}
	for i := -1; i < len(ws.conns)-1; i++ {
		ws.fds[i], err = shared.RandomCryptoString()
		if err != nil {
			return response.InternalError(err)
		}
	}

	ws.allConnected = make(chan bool, 1)
	ws.controlConnected = make(chan bool, 1)
	ws.instance = inst
	ws.width = post.Width
	ws.height = post.Height
	ws.protocol = post.Type

	instanceURL := api.NewURL().Path(version.APIVersion, "instances", ws.instance.Name()).Project(projectName)
	args := operations.OperationArgs{
		ProjectName: projectName,
		EntityURL:   instanceURL,
		Type:        operationtype.ConsoleShow,
		Class:       operationtype.OperationClassWebsocket,
		Metadata:    ws.Metadata(),
		RunHook:     ws.Do,
		ConnectHook: ws.Connect,
	}

	op, err := operations.ScheduleUserOperationFromRequest(s, r, args)
	if err != nil {
		return response.InternalError(err)
	}

	return response.OperationResponse(op)
}

// swagger:operation GET /1.0/instances/{name}/console instances instance_console_get
//
//	Get console log
//
//	Gets the console log for the instance.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	responses:
//	  "200":
//	     description: Raw console log
//	     content:
//	       application/octet-stream:
//	         schema:
//	           type: string
//	           example: some-text
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceConsoleLogGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	inst, _, _, resp := forwardedInstanceResponseWithInstance(s, r)
	if resp != nil {
		return resp
	}

	if inst.Type() != instancetype.Container {
		return response.SmartError(errors.New("Instance is not container type"))
	}

	c, ok := inst.(instance.Container)
	if !ok {
		return response.SmartError(errors.New("Invalid instance type"))
	}

	ent := response.FileResponseEntry{}
	if !c.IsRunning() {
		// Hand back the contents of the console ringbuffer logfile.
		consoleBufferLogPath := c.ConsoleBufferLogPath()
		ent.Path = consoleBufferLogPath
		ent.Filename = consoleBufferLogPath
		return response.FileResponse([]response.FileResponseEntry{ent}, nil)
	}

	// Query the container's console ringbuffer.
	console := liblxc.ConsoleLogOptions{
		ClearLog:       false,
		ReadLog:        true,
		ReadMax:        0,
		WriteToLogFile: true,
	}

	// Send a ringbuffer request to the container.
	logContents, err := c.ConsoleLog(r.Context(), console)
	if err != nil {
		errno, isErrno := shared.GetErrno(err)
		if !isErrno {
			return response.SmartError(err)
		}

		if errno == unix.ENODATA {
			return response.FileResponse([]response.FileResponseEntry{}, nil)
		}

		return response.SmartError(err)
	}

	ent.File = bytes.NewReader([]byte(logContents))
	ent.FileModified = time.Now()
	ent.FileSize = int64(len(logContents))

	return response.FileResponse([]response.FileResponseEntry{ent}, nil)
}

// swagger:operation DELETE /1.0/instances/{name}/console instances instance_console_delete
//
//	Clear the console log
//
//	Clears the console log buffer.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceConsoleLogDelete(d *Daemon, r *http.Request) response.Response {
	name := r.PathValue("name")
	if shared.IsSnapshot(name) {
		return response.BadRequest(errors.New("Invalid instance name"))
	}

	projectName := request.ProjectParam(r)

	inst, err := instance.LoadByProjectAndName(d.State(), projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	if inst.Type() != instancetype.Container {
		return response.SmartError(errors.New("Instance is not container type"))
	}

	c, ok := inst.(instance.Container)
	if !ok {
		return response.SmartError(errors.New("Invalid instance type"))
	}

	if !inst.IsRunning() {
		consoleLogpath := c.ConsoleBufferLogPath()
		if consoleLogpath == "" {
			return response.SmartError(errors.New("Container does not keep a console logfile"))
		}

		// Check that this is a regular file. We don't want to try and unlink
		// /dev/stderr or /dev/null or something.
		st, err := os.Stat(consoleLogpath)
		if err != nil {
			return response.SmartError(err)
		}

		if !st.Mode().IsRegular() {
			return response.SmartError(errors.New("The console log is not a regular file"))
		}

		return response.SmartError(os.Truncate(consoleLogpath, 0))
	}

	// Send a ringbuffer request to the container.
	console := liblxc.ConsoleLogOptions{
		ClearLog:       true,
		ReadLog:        false,
		ReadMax:        0,
		WriteToLogFile: false,
	}

	_, err = c.ConsoleLog(r.Context(), console)
	if err != nil {
		errno, isErrno := shared.GetErrno(err)
		if !isErrno {
			return response.SmartError(err)
		}

		if errno == unix.ENODATA {
			return response.SmartError(nil)
		}

		return response.SmartError(err)
	}

	return response.SmartError(nil)
}
