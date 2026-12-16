package operations

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
)

type operationsSuite struct {
	suite.Suite
}

func newTestOp(require *require.Assertions) *Operation {
	v7UUID, err := uuid.NewV7()
	require.NoError(err)
	opUUID := v7UUID.String()
	sec, nsec := v7UUID.Time().UnixTime()
	now := time.Unix(sec, nsec)

	op := &Operation{
		id:        opUUID,
		class:     1,
		createdAt: now,
		url:       "/1.0",
		entityURL: entity.ServerURL(),
		dbOpType:  1000,
		logger:    logger.AddContext(logger.Ctx{"uuid": opUUID}),
		finished:  cancel.New(),
		running:   cancel.New(),
	}

	op.updatedAt.Store(&now)
	op.status.Store(int64(api.Running))
	op.readonly.Store(false)

	setDoneFunc(op)

	return op
}

func TestOperationsSuite(t *testing.T) {
	suite.Run(t, new(operationsSuite))
}

// withLock wraps operation map locking for testing so that it fails immediately if locked
// (rather than waiting for the test deadline).
func (s *operationsSuite) withLock(f func()) {
	wasUnlocked := operationsLock.TryLock()
	if !wasUnlocked {
		s.Require().FailNow("Operations map is locked")
	}

	f()

	operationsLock.Unlock()
}

func (s *operationsSuite) SetupTest() {
	// Ensures a blank operations map for each test.
	s.withLock(func() {
		operations = make(map[string]*Operation)
	})
}

func (s *operationsSuite) TearDownTest() {
	// Ensures operationsLock is not locked when the test is torn down.
	s.withLock(func() {})
}

func (s *operationsSuite) Test_deleteInternalNoChildren() {
	op1 := newTestOp(s.Require())
	op2 := newTestOp(s.Require())
	op3 := newTestOp(s.Require())

	s.withLock(func() {
		operations[op1.id] = op1
		operations[op2.id] = op2
		operations[op3.id] = op3
	})

	notFoundUUIDv7, err := uuid.NewV7()
	s.Require().NoError(err)
	deleteInternal(op1.id, op3.id, notFoundUUIDv7.String())

	s.withLock(func() {
		s.Len(operations, 1)
		_, ok := operations[op2.id]
		s.True(ok)
	})

	s.True(op1.readonly.Load())
	s.ErrorIs(op1.finished.Err(), context.Canceled)
	s.True(op3.readonly.Load())
	s.ErrorIs(op3.finished.Err(), context.Canceled)
	s.False(op2.readonly.Load())
	s.NoError(op2.finished.Err())
}

func (s *operationsSuite) Test_deleteInternalParentWithChildren() {
	op1 := newTestOp(s.Require())
	op2 := newTestOp(s.Require())
	op1Child := newTestOp(s.Require())
	op1Child.parent = op1
	op1.children = []*Operation{op1Child}

	s.withLock(func() {
		operations[op1.id] = op1
		operations[op2.id] = op2
		operations[op1Child.id] = op1Child
	})

	// Deleting the child operation is a no-op.
	deleteInternal(op1Child.id)

	s.withLock(func() {
		s.Len(operations, 3)
	})

	s.False(op1.readonly.Load())
	s.NoError(op1.finished.Err())
	s.False(op1Child.readonly.Load())
	s.NoError(op1Child.finished.Err())
	s.False(op2.readonly.Load())
	s.NoError(op2.finished.Err())

	deleteInternal(op1.id)

	s.withLock(func() {
		s.Len(operations, 1)
		_, ok := operations[op2.id]
		s.True(ok)
	})

	s.True(op1.readonly.Load())
	s.ErrorIs(op1.finished.Err(), context.Canceled)
	s.True(op1Child.readonly.Load())
	s.ErrorIs(op1Child.finished.Err(), context.Canceled)
	s.False(op2.readonly.Load())
	s.NoError(op2.finished.Err())
}

// Test_RenderWebsocketSecrets checks that Render removes the websocket connection secrets of a websocket operation
// and that RenderWithSecrets keeps them.
func (s *operationsSuite) Test_RenderWebsocketSecrets() {
	metadata := map[string]any{
		api.SecretNameControl:    "control-secret",
		api.SecretNameFilesystem: "fs-secret",
		api.SecretNameState:      "state-secret",
		api.MetadataFDs:          map[string]string{"0": "fd-secret"},
		api.MetadataEntityURL:    "/1.0/instances/c1",
		"fs_progress":            "rootfs: 10% (1.00MB/s)",
	}

	op := newTestOp(s.Require())
	op.class = operationtype.OperationClassWebsocket
	op.metadata.Store(&metadata)

	_, rendered := op.Render()
	for _, key := range api.WebsocketSecretKeys {
		s.NotContains(rendered.Metadata, key)
	}

	s.Equal("/1.0/instances/c1", rendered.Metadata[api.MetadataEntityURL])
	s.Equal("rootfs: 10% (1.00MB/s)", rendered.Metadata["fs_progress"])

	_, rendered = op.RenderWithSecrets()
	s.Equal(metadata, rendered.Metadata)

	// The operation keeps its secrets for the connect hook.
	s.Equal(metadata, op.Metadata())
}

// Test_RenderTaskOperationMetadata checks that Render keeps the metadata of a task operation regardless of metadata keys.
func (s *operationsSuite) Test_RenderTaskOperationMetadata() {
	metadata := map[string]any{
		"secret":              "token-secret",
		api.SecretNameControl: "not-a-connection-secret",
	}

	op := newTestOp(s.Require())
	op.class = operationtype.OperationClassTask
	op.metadata.Store(&metadata)

	_, rendered := op.Render()
	s.Equal(metadata, rendered.Metadata)
}

// Test_RenderTokenSecret checks that Render removes the "secret" from token operation metadata and that RenderWithSecrets keeps it.
func (s *operationsSuite) Test_RenderTokenSecret() {
	secret, err := shared.RandomCryptoString()
	s.Require().NoError(err)

	metadata := map[string]any{
		"secret": secret,
	}

	op := newTestOp(s.Require())
	op.class = operationtype.OperationClassToken
	op.metadata.Store(&metadata)

	_, rendered := op.Render()
	s.NotContains(rendered.Metadata, "secret")

	_, rendered = op.RenderWithSecrets()
	s.Equal(metadata, rendered.Metadata)

	// The operation keeps its secrets for token validation.
	s.Equal(metadata, op.Metadata())
}

func (s *operationsSuite) Test_CancelKeepsFinalStatus() {
	op := newTestOp(s.Require())
	op.onRun = func(ctx context.Context, op *Operation) error { return nil }

	// The run hook already ended and stored its final status, but has not cancelled the running context yet.
	op.status.Store(int64(api.Success))

	s.NoError(op.Cancel())
	s.Equal(api.Success, op.Status())
}

func (s *operationsSuite) Test_CancelMarksRunningOperationCancelling() {
	op := newTestOp(s.Require())
	op.onRun = func(ctx context.Context, op *Operation) error { return nil }

	s.NoError(op.Cancel())
	s.Equal(api.Cancelling, op.Status())
	s.ErrorIs(op.running.Err(), context.Canceled)
}

func (s *operationsSuite) Test_CancelImmediateKeepsFinalStatus() {
	op := newTestOp(s.Require())

	// The operation finished and its finalizer cleared the run hook, but the running context is not cancelled yet.
	op.status.Store(int64(api.Success))

	s.NoError(op.Cancel())
	s.Equal(api.Success, op.Status())
	s.Empty(op.Err())
}

func (s *operationsSuite) Test_CancelImmediateCancelsPendingOperation() {
	op := newTestOp(s.Require())
	op.status.Store(int64(api.Pending))

	s.NoError(op.Cancel())
	s.Equal(api.Cancelled, op.Status())
	s.Equal(context.Canceled.Error(), op.Err())
}

func (s *operationsSuite) Test_ConnectAfterFinishReturnsError() {
	op := newTestOp(s.Require())
	op.class = operationtype.OperationClassWebsocket

	// The finalizer cleared the connect hook, but the running context is not cancelled yet.
	op.onConnect = nil

	_, err := op.Connect(nil, nil)
	s.ErrorContains(err, "Only running operations can be connected")
}
