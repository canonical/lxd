package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/rsync"
	"github.com/canonical/lxd/shared/ws"
)

// Send an rsync stream of a path over a websocket.
func rsyncSend(conn *websocket.Conn, path string, rsyncArgs string) error {
	cmd, dataSocket, stderr, err := rsyncSendSetup(path, rsyncArgs)
	if err != nil {
		return err
	}

	if dataSocket != nil {
		defer func() { _ = dataSocket.Close() }()
	}

	readDone, writeDone := ws.Mirror(conn, dataSocket)
	<-writeDone
	_ = dataSocket.Close()

	output, err := io.ReadAll(stderr)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("Failed to rsync: %v\n%s", err, output)
	}

	err = cmd.Wait()
	<-readDone

	if err != nil {
		return fmt.Errorf("Failed to rsync: %v\n%s", err, output)
	}

	return nil
}

// buildRsyncSendArgs returns the rsync arguments to send path through the remote shell command rsyncCmd.
func buildRsyncSendArgs(path string, rsyncCmd string, rsyncArgs string) []string {
	args := []string{
		"-ar",
		"--devices",
		"--numeric-ids",
		"--partial",
		"--sparse",
		// Exclude static /dev contents from the source rootfs: LXD populates standard
		// /dev devices at container start and rejects untrusted device nodes on receive.
		"--exclude=/rootfs/dev/*",
		"--xattrs",
		"--delete",
		"--compress",
		"--compress-level=2",
	}

	if rsync.AtLeast("3.1.3") {
		args = append(args, "--filter=-x security.selinux")
	}

	if rsync.AtLeast("3.1.0") {
		args = append(args, "--ignore-missing-args")
	}

	if rsyncArgs != "" {
		args = append(args, strings.Split(rsyncArgs, " ")...)
	}

	args = append(args, []string{path, "localhost:/tmp/foo"}...)
	args = append(args, []string{"-e", rsyncCmd}...)

	return args
}

// Spawn the rsync process.
func rsyncSendSetup(path string, rsyncArgs string) (*exec.Cmd, net.Conn, io.ReadCloser, error) {
	// Any local user can connect to an abstract socket, so use one in /run that only root can reach.
	l, closeListener, err := rsync.ListenPrivate("/run")
	if err != nil {
		return nil, nil, nil, err
	}

	defer closeListener()

	socketPath := l.Addr().String()

	execPath, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return nil, nil, nil, err
	}

	rsyncCmd := fmt.Sprintf("sh -c \"%s netcat %s\"", execPath, socketPath)

	args := buildRsyncSendArgs(path, rsyncCmd, rsyncArgs)

	cmd := exec.Command("rsync", args...)
	cmd.Env = rsync.CleanEnv(os.Environ())
	cmd.Stdout = os.Stderr

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, nil, err
	}

	err = cmd.Start()
	if err != nil {
		return nil, nil, nil, err
	}

	chConn := make(chan net.Conn, 1)
	chErr := make(chan error, 1)
	go func() {
		conn, acceptErr := rsync.AcceptRoot(l)
		if acceptErr != nil {
			chErr <- acceptErr
			return
		}

		chConn <- conn
	}()

	select {
	case conn := <-chConn:
		return cmd, conn, stderr, nil
	case acceptErr := <-chErr:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, nil, nil, acceptErr
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, nil, nil, errors.New("Timed out waiting for rsync socket connection")
	}
}

func protoSendError(ws *websocket.Conn, err error) {
	migration.ProtoSendControl(ws, err)

	if err != nil {
		closeMsg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		_ = ws.WriteMessage(websocket.CloseMessage, closeMsg)
		_ = ws.Close()
	}
}
