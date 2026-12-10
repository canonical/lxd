package qmp

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
)

func TestMonitorConcurrentStateAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	release := make(chan struct{})
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- func() error {
			c, err := l.Accept()
			if err != nil {
				return err
			}

			defer func() { _ = c.Close() }()

			// Fail later dials fast once the monitor is gone, rather than waiting for a greeting.
			_ = l.Close()

			enc := json.NewEncoder(c)
			dec := json.NewDecoder(c)
			err = enc.Encode(testingGreeting)
			if err != nil {
				return err
			}

			var cmd qmpCommand
			err = dec.Decode(&cmd)
			if err != nil {
				return err
			}

			err = enc.Encode(qmpResponse{ID: cmd.ID})
			if err != nil {
				return err
			}

			<-release

			// Closing the connection afterwards makes the event goroutine disconnect the monitor.
			for range 10 {
				err = enc.Encode(qmpEvent{Event: EventVMShutdown})
				if err != nil {
					return err
				}
			}

			return nil
		}()
	}()

	handler := func(string, map[string]any) {}
	m, err := Connect(path, "serial", handler)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(m.Disconnect)

	chDisconnect, err := m.Wait()
	if err != nil {
		t.Fatal(err)
	}

	wg := sync.WaitGroup{}
	for range 4 {
		wg.Go(func() {
			for range 100 {
				m.SetOnDisconnectEvent(true)
				_, _ = m.Wait()
				_, _ = Connect(path, "serial", handler)
			}
		})
	}

	close(release)
	wg.Wait()

	select {
	case <-chDisconnect:
	case <-time.After(5 * time.Second):
		t.Fatal("monitor did not disconnect after the connection closed")
	}

	err = <-serverErr
	if err != nil {
		t.Fatal(err)
	}

	_, err = m.Wait()
	if !errors.Is(err, ErrMonitorDisconnect) {
		t.Fatalf("unexpected error:\n- want: %v\n-  got: %v", ErrMonitorDisconnect, err)
	}
}

// A command can see a broken pipe before the event reader sees EOF.
func TestMonitorShutdownAfterFailedPing(t *testing.T) {
	var server errgroup.Group
	var protocol qemuMachineProtocol
	var conn net.Conn
	mockMonitorServer(t, &server, &protocol, func(peer net.Conn) error {
		conn = peer
		return nil
	})

	err := protocol.connect()
	if err != nil {
		t.Fatal(err)
	}

	err = server.Wait()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })
	err = protocol.uc.CloseWrite()
	if err != nil {
		t.Fatal(err)
	}

	events := make(chan qmpEvent, 1)
	m := &Monitor{
		qmp:          &protocol,
		chDisconnect: make(chan struct{}),
		eventHandler: func(name string, data map[string]any) {
			events <- qmpEvent{Event: name, Data: data}
		},
	}

	m.SetOnDisconnectEvent(true)
	err = m.start()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(m.Disconnect)
	_, err = m.Status()
	if !errors.Is(err, ErrMonitorDisconnect) {
		t.Fatalf("Expected a disconnected monitor, got %v", err)
	}

	// The peer can still send events, including the reason for a clean shutdown.
	select {
	case <-m.chDisconnect:
		t.Fatal("Failed ping disconnected the monitor before the event stream closed")
	default:
	}

	err = conn.Close()
	if err != nil {
		t.Fatal(err)
	}

	select {
	case event := <-events:
		if event.Event != EventVMShutdown || event.Data["reason"] != EventVMShutdownReasonDisconnect {
			t.Fatalf("Unexpected event: %+v", event)
		}

	case <-time.After(2 * time.Second):
		t.Fatal("Missing shutdown event after the QMP connection closed")
	}
}
