package operations

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
)

// newTestOp returns an operation of the given class with the given metadata that is not tracked or started.
func newTestOp(class OperationClass, metadata map[string]any) *Operation {
	return &Operation{
		id:       "op",
		class:    class,
		status:   api.Running,
		url:      "/1.0/operations/op",
		metadata: metadata,
	}
}

// TestRenderWebsocketSecrets checks that Render removes the websocket connection secrets of a websocket operation
// and that RenderWithSecrets keeps them.
func TestRenderWebsocketSecrets(t *testing.T) {
	metadata := map[string]any{
		api.SecretNameControl:    "control-secret",
		api.SecretNameFilesystem: "fs-secret",
		api.SecretNameState:      "state-secret",
		api.MetadataFDs:          map[string]string{"0": "fd-secret"},
		"command":                []string{"bash"},
		"fs_progress":            "rootfs: 10% (1.00MB/s)",
	}

	op := newTestOp(OperationClassWebsocket, metadata)

	_, rendered, err := op.Render()
	require.NoError(t, err)
	for _, key := range api.WebsocketSecretKeys {
		require.NotContains(t, rendered.Metadata, key)
	}

	require.Equal(t, []string{"bash"}, rendered.Metadata["command"])
	require.Equal(t, "rootfs: 10% (1.00MB/s)", rendered.Metadata["fs_progress"])

	_, rendered, err = op.RenderWithSecrets()
	require.NoError(t, err)
	require.Equal(t, metadata, rendered.Metadata)

	// The operation keeps its secrets for the connect hook.
	require.Equal(t, metadata, op.Metadata())
}

// TestRenderTaskOperationMetadata checks that Render keeps the metadata of a task operation regardless of metadata keys.
func TestRenderTaskOperationMetadata(t *testing.T) {
	metadata := map[string]any{
		"secret":              "token-secret",
		api.SecretNameControl: "not-a-connection-secret",
	}

	op := newTestOp(OperationClassTask, metadata)

	_, rendered, err := op.Render()
	require.NoError(t, err)
	require.Equal(t, metadata, rendered.Metadata)
}

// TestRenderTokenSecret checks that Render removes the "secret" from token operation metadata and that RenderWithSecrets keeps it.
func TestRenderTokenSecret(t *testing.T) {
	secret, err := shared.RandomCryptoString()
	require.NoError(t, err)

	metadata := map[string]any{
		"secret": secret,
	}

	op := newTestOp(OperationClassToken, metadata)

	_, rendered, err := op.Render()
	require.NoError(t, err)
	require.NotContains(t, rendered.Metadata, "secret")

	_, rendered, err = op.RenderWithSecrets()
	require.NoError(t, err)
	require.Equal(t, metadata, rendered.Metadata)

	// The operation keeps its secrets for token validation.
	require.Equal(t, metadata, op.Metadata())
}
