package events

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/logger"
)

// eventQueueSize is how many events may be pending delivery to a listener before it gets dropped.
const eventQueueSize = 1000

// eventQueueMaxBytes is how much event data may be pending delivery to a listener before it gets dropped.
const eventQueueMaxBytes = 64 * 1024 * 1024

// EventHandler called when the connection receives an event from the client.
type EventHandler func(event api.Event)

// serverCommon represents an instance of a comon event server.
type serverCommon struct {
	debug   bool
	verbose bool
	lock    sync.Mutex
}

// listenerCommon describes a common event listener.
type listenerCommon struct {
	EventListenerConnection

	messageTypes []string
	done         *cancel.Canceller
	id           string
	lock         sync.Mutex
	recvFunc     EventHandler
	pendingCount atomic.Int64
	pendingBytes atomic.Int64
}

func (e *listenerCommon) start() {
	logger.Debug("Event listener server handler started", logger.Ctx{"id": e.id, "local": e.LocalAddr(), "remote": e.RemoteAddr()})

	e.Reader(e.done.Context, e.recvFunc)
	e.Close()
}

// enqueue accounts for an event about to be delivered, failing if the listener is too far behind.
func (e *listenerCommon) enqueue(event api.Event) error {
	size := int64(len(event.Metadata))
	count := e.pendingCount.Add(1)
	pending := e.pendingBytes.Add(size)

	// The internal listener is read by the daemon itself and does not reconnect.
	_, internal := e.EventListenerConnection.(*simpleListenerConnection)

	// A listener with nothing else pending always gets the event, whatever its size.
	if !internal && (count > eventQueueSize || (pending > eventQueueMaxBytes && pending > size)) {
		e.dequeue(event)
		return errors.New("Event queue is full")
	}

	return nil
}

// dequeue releases the accounting of an event taken by enqueue.
func (e *listenerCommon) dequeue(event api.Event) {
	e.pendingCount.Add(-1)
	e.pendingBytes.Add(-int64(len(event.Metadata)))
}

// IsClosed returns true if the listener is closed.
func (e *listenerCommon) IsClosed() bool {
	return e.done.Err() != nil
}

// ID returns the listener ID.
func (e *listenerCommon) ID() string {
	return e.id
}

// Wait waits for a message on its active channel or the context is cancelled, then returns.
func (e *listenerCommon) Wait(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-e.done.Done():
	}
}

// Close Disconnects the listener.
func (e *listenerCommon) Close() {
	e.lock.Lock()
	defer e.lock.Unlock()

	if e.IsClosed() {
		return
	}

	logger.Debug("Event listener server handler stopped", logger.Ctx{"listener": e.ID(), "local": e.LocalAddr(), "remote": e.RemoteAddr()})

	_ = e.EventListenerConnection.Close()
	e.done.Cancel()
}
