package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/lxd/ucred"
)

var testDir string

type DevLxdDialer struct {
	Path string
}

func (d DevLxdDialer) DevLxdDial(ctx context.Context, network, path string) (net.Conn, error) {
	addr, err := net.ResolveUnixAddr("unix", d.Path)
	if err != nil {
		return nil, err
	}

	conn, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return nil, err
	}

	return conn, err
}

func setupDir() error {
	var err error

	testDir, err = os.MkdirTemp("", "lxd_test_devlxd_")
	if err != nil {
		return err
	}

	err = sys.SetupTestCerts(testDir)
	if err != nil {
		return err
	}

	err = os.Chmod(testDir, 0700)
	if err != nil {
		return err
	}

	_ = os.MkdirAll(fmt.Sprintf("%s/devlxd", testDir), 0755)

	return os.Setenv("LXD_DIR", testDir)
}

func setupSocket() (*net.UnixListener, error) {
	_ = setupDir()
	path := filepath.Join(testDir, "test-devlxd-sock")
	addr, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		return nil, err
	}

	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, err
	}

	return listener, nil
}

func connect(path string) (*net.UnixConn, error) {
	addr, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		return nil, err
	}

	conn, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return nil, err
	}

	return conn, nil
}

func TestCredsSendRecv(t *testing.T) {
	result := make(chan int32, 1)

	listener, err := setupSocket()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = listener.Close() }()
	defer func() { _ = os.RemoveAll(testDir) }()

	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			t.Log(err)
			result <- -1
			return
		}

		defer func() { _ = conn.Close() }()

		cred, err := ucred.GetCred(conn)
		if err != nil {
			t.Log(err)
			result <- -1
			return
		}

		result <- cred.Pid
	}()

	conn, err := connect(fmt.Sprintf("%s/test-devlxd-sock", testDir))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	pid := <-result
	if pid != int32(os.Getpid()) {
		t.Fatal("pid mismatch: ", pid, os.Getpid())
	}
}

/*
 * Here we're not really testing the API functionality (we can't, since it
 * expects us to be inside a container to work), but it is useful to test that
 * all the grotty connection extracting stuff works (that is, it gets to the
 * point where it realizes the pid isn't in a container without crashing).
 */
func TestHttpRequest(t *testing.T) {
	_ = setupDir()
	defer func() { _ = os.RemoveAll(testDir) }()

	d := defaultDaemon()
	d.os.MockMode = true
	err := d.Init()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = d.Stop(context.Background(), unix.SIGQUIT) }()

	c := http.Client{Transport: &http.Transport{DialContext: DevLxdDialer{Path: fmt.Sprintf("%s/devlxd/sock", testDir)}.DevLxdDial}}

	raw, err := c.Get("http://1.0")
	if err != nil {
		t.Fatal(err)
	}

	if raw.StatusCode != 500 {
		t.Fatal(err)
	}

	resp, err := io.ReadAll(raw.Body)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(resp), pidNotInContainerErr.Error()) {
		t.Fatal("resp error not expected: ", string(resp))
	}
}

// TestDevLXDPeerHelper is run in a child process by TestConnPidMapperPeerAlive to act as the connecting peer.
func TestDevLXDPeerHelper(t *testing.T) {
	path := os.Getenv("LXD_TEST_DEVLXD_PEER_SOCKET")
	if path == "" {
		t.Skip("Only runs as the child process of TestConnPidMapperPeerAlive")
	}

	conn, err := connect(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	// Stay connected until the parent test kills this process or exits.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// TestConnPidMapperPeerAlive checks that a connection loses its identity once the process that opened it is gone.
func TestConnPidMapperPeerAlive(t *testing.T) {
	tests := []struct {
		name string

		// register stores the peer of a new connection in pidMapper.
		register func(t *testing.T, conn *net.UnixConn)
	}{
		{
			name: "Peer pidfd from the socket",
			register: func(_ *testing.T, conn *net.UnixConn) {
				pidMapper.ConnStateHandler(conn, http.StateNew)
			},
		},
		{
			// What ConnStateHandler does on kernels that cannot return the peer pidfd.
			name: "Pidfd opened from the peer PID",
			register: func(t *testing.T, conn *net.UnixConn) {
				cred, err := ucred.GetCred(conn)
				if err != nil {
					t.Fatal(err)
				}

				pidFd, err := pidFdOpen(cred.Pid)
				if errors.Is(err, unix.ENOSYS) {
					t.Skip("pidfd_open is unavailable")
				}

				if err != nil {
					t.Fatal(err)
				}

				pidMapper.mLock.Lock()
				pidMapper.m[conn] = connPeer{cred: cred, pidFd: pidFd}
				pidMapper.mLock.Unlock()
			},
		},
		{
			// What ConnStateHandler does on kernels without pidfds.
			name: "Start time of the peer PID",
			register: func(t *testing.T, conn *net.UnixConn) {
				cred, err := ucred.GetCred(conn)
				if err != nil {
					t.Fatal(err)
				}

				startTime, err := procStartTime(cred.Pid)
				if err != nil {
					t.Fatal(err)
				}

				pidMapper.mLock.Lock()
				pidMapper.m[conn] = connPeer{cred: cred, startTime: startTime}
				pidMapper.mLock.Unlock()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, err := setupSocket()
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = listener.Close() }()
			defer func() { _ = os.RemoveAll(testDir) }()

			peer := exec.Command(os.Args[0], "-test.run=^TestDevLXDPeerHelper$")
			peer.Env = append(os.Environ(), "LXD_TEST_DEVLXD_PEER_SOCKET="+filepath.Join(testDir, "test-devlxd-sock"))

			// The peer runs for as long as its stdin stays open.
			_, err = peer.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}

			err = peer.Start()
			if err != nil {
				t.Fatal(err)
			}

			defer func() {
				if peer.ProcessState == nil {
					_ = peer.Process.Kill()
					_ = peer.Wait()
				}
			}()

			// Do not hang if the peer fails to connect.
			err = listener.SetDeadline(time.Now().Add(30 * time.Second))
			if err != nil {
				t.Fatal(err)
			}

			conn, err := listener.AcceptUnix()
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = conn.Close() }()

			tt.register(t, conn)

			cred := pidMapper.GetConnUcred(conn)
			if cred == nil || cred.Pid != int32(peer.Process.Pid) {
				t.Fatalf("Expected credentials of PID %d, got %v", peer.Process.Pid, cred)
			}

			if !pidMapper.PeerAlive(conn) {
				t.Fatal("Running peer reported as gone")
			}

			// Reaping the peer frees its PID for another process.
			_ = peer.Process.Kill()
			_ = peer.Wait()

			if pidMapper.PeerAlive(conn) {
				t.Fatal("Exited peer reported as alive")
			}

			pidMapper.ConnStateHandler(conn, http.StateClosed)

			if pidMapper.GetConnUcred(conn) != nil || pidMapper.PeerAlive(conn) {
				t.Fatal("Closed connection still has an identity")
			}
		})
	}
}

// TestProcStartTime checks that the start time is read past a command name containing spaces and parentheses.
func TestProcStartTime(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("Missing sleep binary")
	}

	// The command name of a process comes from the name of the file it executes.
	name := ") 1 2 ("
	link := filepath.Join(t.TempDir(), name)
	err = os.Symlink(sleep, link)
	if err != nil {
		t.Fatal(err)
	}

	peer := exec.Command(link, "30")
	err = peer.Start()
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		_ = peer.Process.Kill()
		_ = peer.Wait()
	}()

	// Start can return before the kernel sets the new command name.
	var comm []byte
	for range 100 {
		comm, err = os.ReadFile(fmt.Sprintf("/proc/%d/comm", peer.Process.Pid))
		if err != nil || strings.TrimSuffix(string(comm), "\n") == name {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if err != nil || strings.TrimSuffix(string(comm), "\n") != name {
		t.Fatalf("Unexpected command name %q (%v)", comm, err)
	}

	selfStart, err := procStartTime(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}

	peerStart, err := procStartTime(int32(peer.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}

	if peerStart < selfStart {
		t.Fatalf("Child start time %d is before the parent's %d", peerStart, selfStart)
	}

	_ = peer.Process.Kill()
	_ = peer.Wait()

	_, err = procStartTime(int32(peer.Process.Pid))
	if err == nil {
		t.Fatal("Expected an error for an exited process")
	}
}
