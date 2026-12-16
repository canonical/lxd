package events

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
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
