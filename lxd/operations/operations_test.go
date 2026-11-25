package operations

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db/operationtype"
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

// TestRenderImageDownloadSecret checks that Render removes the "secret" from image download task metadata and that
// RenderWithSecrets keeps it.
func TestRenderImageDownloadSecret(t *testing.T) {
	metadata := map[string]any{
		"secret":      "image-upload-secret",
		"fingerprint": "abcdef",
	}

	op := newTestOp(OperationClassTask, metadata)
	op.dbOpType = operationtype.ImageDownload

	_, rendered, err := op.Render()
	require.NoError(t, err)
	require.Equal(t, map[string]any{"fingerprint": "abcdef"}, rendered.Metadata)

	_, rendered, err = op.RenderWithSecrets()
	require.NoError(t, err)
	require.Equal(t, metadata, rendered.Metadata)
}

// TestRenderForCaller checks that RenderForCaller only includes the secrets of cluster join and certificate add token
// operations, and only when the caller can view operation secrets.
func TestRenderForCaller(t *testing.T) {
	tests := []struct {
		name                    string
		class                   OperationClass
		opType                  operationtype.Type
		canViewOperationSecrets bool
		wantSecret              bool
	}{
		{name: "Cluster join token, privileged", class: OperationClassToken, opType: operationtype.ClusterJoinToken, canViewOperationSecrets: true, wantSecret: true},
		{name: "Cluster join token, unprivileged", class: OperationClassToken, opType: operationtype.ClusterJoinToken},
		{name: "Certificate add token, privileged", class: OperationClassToken, opType: operationtype.CertificateAddToken, canViewOperationSecrets: true, wantSecret: true},
		{name: "Certificate add token, unprivileged", class: OperationClassToken, opType: operationtype.CertificateAddToken},
		{name: "Image token, privileged", class: OperationClassToken, opType: operationtype.ImageToken, canViewOperationSecrets: true},
		{name: "Image token, unprivileged", class: OperationClassToken, opType: operationtype.ImageToken},
		{name: "Image download, privileged", class: OperationClassTask, opType: operationtype.ImageDownload, canViewOperationSecrets: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := newTestOp(tt.class, map[string]any{"secret": "token-secret", "serverName": "member"})
			op.dbOpType = tt.opType

			_, rendered, err := op.RenderForCaller(tt.canViewOperationSecrets)
			require.NoError(t, err)
			require.Equal(t, "member", rendered.Metadata["serverName"])
			if tt.wantSecret {
				require.Equal(t, "token-secret", rendered.Metadata["secret"])
			} else {
				require.NotContains(t, rendered.Metadata, "secret")
			}
		})
	}

	// Websocket secrets are never included.
	op := newTestOp(OperationClassWebsocket, map[string]any{api.MetadataFDs: map[string]string{"0": "fd-secret"}})
	_, rendered, err := op.RenderForCaller(true)
	require.NoError(t, err)
	require.NotContains(t, rendered.Metadata, api.MetadataFDs)
}

// TestRenderWithTokenSecrets checks that RenderWithTokenSecrets keeps the secrets of token operations only.
func TestRenderWithTokenSecrets(t *testing.T) {
	op := newTestOp(OperationClassToken, map[string]any{"secret": "token-secret"})
	op.dbOpType = operationtype.ImageToken
	_, rendered, err := op.RenderWithTokenSecrets()
	require.NoError(t, err)
	require.Equal(t, "token-secret", rendered.Metadata["secret"])

	op = newTestOp(OperationClassTask, map[string]any{"secret": "image-upload-secret"})
	op.dbOpType = operationtype.ImageDownload
	_, rendered, err = op.RenderWithTokenSecrets()
	require.NoError(t, err)
	require.NotContains(t, rendered.Metadata, "secret")

	op = newTestOp(OperationClassWebsocket, map[string]any{api.MetadataFDs: map[string]string{"0": "fd-secret"}})
	_, rendered, err = op.RenderWithTokenSecrets()
	require.NoError(t, err)
	require.NotContains(t, rendered.Metadata, api.MetadataFDs)
}

// TestRedactSecrets checks that RedactSecrets applies the same rules as RenderForCaller to operations rendered by
// other cluster members, and that the "secret" is removed if the operation type is unknown.
func TestRedactSecrets(t *testing.T) {
	tests := []struct {
		name                    string
		class                   string
		opType                  operationtype.Type
		canViewOperationSecrets bool
		wantSecret              bool
	}{
		{name: "Cluster join token, privileged", class: api.OperationClassToken, opType: operationtype.ClusterJoinToken, canViewOperationSecrets: true, wantSecret: true},
		{name: "Cluster join token, unprivileged", class: api.OperationClassToken, opType: operationtype.ClusterJoinToken},
		{name: "Certificate add token, privileged", class: api.OperationClassToken, opType: operationtype.CertificateAddToken, canViewOperationSecrets: true, wantSecret: true},
		{name: "Certificate add token, unprivileged", class: api.OperationClassToken, opType: operationtype.CertificateAddToken},
		{name: "Image token, privileged", class: api.OperationClassToken, opType: operationtype.ImageToken, canViewOperationSecrets: true},
		{name: "Image download, privileged", class: api.OperationClassTask, opType: operationtype.ImageDownload, canViewOperationSecrets: true},
		{name: "Unknown token, privileged", class: api.OperationClassToken, opType: operationtype.Unknown, canViewOperationSecrets: true},
		{name: "Unknown task, privileged", class: api.OperationClassTask, opType: operationtype.Unknown, canViewOperationSecrets: true},
		{name: "Other task, unprivileged", class: api.OperationClassTask, opType: operationtype.InstanceCreate, wantSecret: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := &api.Operation{
				Class:    tt.class,
				Metadata: map[string]any{"secret": "token-secret", "serverName": "member"},
			}

			RedactSecrets(op, tt.opType, tt.canViewOperationSecrets)
			require.Equal(t, "member", op.Metadata["serverName"])
			if tt.wantSecret {
				require.Equal(t, "token-secret", op.Metadata["secret"])
			} else {
				require.NotContains(t, op.Metadata, "secret")
			}
		})
	}

	// Websocket secrets are always removed.
	op := &api.Operation{
		Class:    api.OperationClassWebsocket,
		Metadata: map[string]any{api.MetadataFDs: map[string]string{"0": "fd-secret"}, "command": []string{"bash"}},
	}

	RedactSecrets(op, operationtype.CommandExec, true)
	require.NotContains(t, op.Metadata, api.MetadataFDs)
	require.Equal(t, []string{"bash"}, op.Metadata["command"])

	// Operations without metadata are left untouched.
	RedactSecrets(&api.Operation{Class: api.OperationClassToken}, operationtype.Unknown, false)
	RedactSecrets(nil, operationtype.Unknown, false)
}
