package lxd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
)

// TestOperation_applyUpdate checks that an operation update keeps the websocket connection secrets that only the
// response that created the operation carries.
func TestOperation_applyUpdate(t *testing.T) {
	op := &operation{
		Operation: api.Operation{
			ID:         "op",
			Class:      api.OperationClassWebsocket,
			StatusCode: api.Pending,
			Metadata: map[string]any{
				api.SecretNameControl:    "control-secret",
				api.SecretNameFilesystem: "fs-secret",
				api.SecretNameState:      "state-secret",
				api.MetadataFDs:          map[string]any{"0": "fd-secret"},
				api.MetadataEntityURL:    "/1.0/instances/c1",
			},
		},
	}

	// A render without secrets keeps the secrets of the create response.
	op.applyUpdate(api.Operation{
		ID:         "op",
		Class:      api.OperationClassWebsocket,
		StatusCode: api.Running,
		Metadata: map[string]any{
			api.MetadataEntityURL: "/1.0/instances/c1",
			"fs_progress":         "rootfs: 10% (1.00MB/s)",
		},
	})

	require.Equal(t, api.Running, op.StatusCode)
	require.Equal(t, "control-secret", op.Metadata[api.SecretNameControl])
	require.Equal(t, "fs-secret", op.Metadata[api.SecretNameFilesystem])
	require.Equal(t, "state-secret", op.Metadata[api.SecretNameState])
	require.Equal(t, map[string]any{"0": "fd-secret"}, op.Metadata[api.MetadataFDs])
	require.Equal(t, "/1.0/instances/c1", op.Metadata[api.MetadataEntityURL])
	require.Equal(t, "rootfs: 10% (1.00MB/s)", op.Metadata["fs_progress"])

	// A render without metadata keeps the secrets of the create response.
	op.applyUpdate(api.Operation{
		ID:         "op",
		Class:      api.OperationClassWebsocket,
		StatusCode: api.Success,
	})

	require.Equal(t, api.Success, op.StatusCode)
	require.Equal(t, "control-secret", op.Metadata[api.SecretNameControl])
	require.Equal(t, "state-secret", op.Metadata[api.SecretNameState])
	require.NotContains(t, op.Metadata, "fs_progress")

	// A render that carries a secret key keeps the value from the render.
	op.applyUpdate(api.Operation{
		ID:       "op",
		Class:    api.OperationClassWebsocket,
		Metadata: map[string]any{api.SecretNameControl: "new-control-secret"},
	})

	require.Equal(t, "new-control-secret", op.Metadata[api.SecretNameControl])
	require.Equal(t, "fs-secret", op.Metadata[api.SecretNameFilesystem])

	// An operation without secrets does not get a metadata map.
	taskOp := &operation{
		Operation: api.Operation{
			ID:         "task",
			Class:      api.OperationClassTask,
			StatusCode: api.Pending,
		},
	}

	taskOp.applyUpdate(api.Operation{
		ID:         "task",
		Class:      api.OperationClassTask,
		StatusCode: api.Success,
	})

	require.Equal(t, api.Success, taskOp.StatusCode)
	require.Nil(t, taskOp.Metadata)
}
