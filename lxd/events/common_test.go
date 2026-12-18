package events

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
)

func TestListenerEnqueue(t *testing.T) {
	small := api.Event{Metadata: json.RawMessage(`{}`)}
	large := api.Event{Metadata: make(json.RawMessage, eventQueueMaxBytes)}

	t.Run("Event count", func(t *testing.T) {
		l := &listenerCommon{}
		for range eventQueueSize {
			require.NoError(t, l.enqueue(small))
		}

		assert.Error(t, l.enqueue(small))

		l.dequeue(small)
		assert.NoError(t, l.enqueue(small))
	})

	t.Run("Event bytes", func(t *testing.T) {
		l := &listenerCommon{}

		// A listener with nothing else pending gets an event of any size.
		require.NoError(t, l.enqueue(large))
		assert.Error(t, l.enqueue(small))

		l.dequeue(large)
		assert.NoError(t, l.enqueue(small))
	})

	t.Run("Internal listener", func(t *testing.T) {
		l := &listenerCommon{EventListenerConnection: &simpleListenerConnection{}}
		for range eventQueueSize + 1 {
			require.NoError(t, l.enqueue(small))
		}

		assert.NoError(t, l.enqueue(large))
	})
}

// blockedConnection is a listener connection that never reads or writes until it is closed.
type blockedConnection struct {
	closed     chan struct{}
	readerDone chan struct{}
}

func (c *blockedConnection) Reader(ctx context.Context, _ EventHandler) {
	defer close(c.readerDone)

	select {
	case <-ctx.Done():
	case <-c.closed:
	}
}

func (c *blockedConnection) WriteJSON(_ any) error {
	<-c.closed
	return net.ErrClosed
}

func (c *blockedConnection) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}

	return nil
}

func (c *blockedConnection) LocalAddr() net.Addr  { return nil }
func (c *blockedConnection) RemoteAddr() net.Addr { return nil }

func TestBroadcastDropsLoggingListener(t *testing.T) {
	server, err := NewServer(true, true, nil)
	require.NoError(t, err)

	// Closing a dropped listener logs a message, which the hook sends back to the logging server.
	oldLog := logger.Log
	oldServer := LoggingServer
	t.Cleanup(func() {
		logger.Log = oldLog
		LoggingServer = oldServer
	})

	require.NoError(t, logger.InitLogger("", "", true, true, NewEventHandler()))
	LoggingServer = server

	conn := &blockedConnection{closed: make(chan struct{}), readerDone: make(chan struct{})}
	listener, err := server.AddListener("", true, nil, conn, []string{api.EventTypeLogging}, nil, nil, nil)
	require.NoError(t, err)

	listener.pendingCount.Store(eventQueueSize)

	done := make(chan error, 1)
	go func() {
		done <- server.Send("", api.EventTypeLogging, api.EventLogging{Message: "test", Level: "info"})
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Broadcast did not return after dropping a listener")
	}

	// The listener handler also logs, so it may be the one dropping the listener. Wait for it to stop
	// before checking the listener and restoring the logging globals.
	select {
	case <-conn.readerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Listener handler did not stop")
	}

	assert.Eventually(t, listener.IsClosed, 10*time.Second, 10*time.Millisecond)
}
