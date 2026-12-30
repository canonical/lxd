package operations

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/events"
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

func (s *operationsSuite) awaitSignal(ch <-chan struct{}) {
	s.T().Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		s.Require().FailNow("Timed out waiting for signal")
	}
}

func (s *operationsSuite) assertInternallyCancelledWait(op *Operation) {
	s.T().Helper()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()

	err := op.Wait(waitCtx)
	s.Require().Error(err)
	s.NotErrorIs(err, context.DeadlineExceeded)
	s.EqualError(err, context.Canceled.Error())
	s.True(op.IsFinished())
}

func (s *operationsSuite) newTestBulkOp(class operationtype.Class, stage0Hook RunHook, stage1Type operationtype.Type, stage1Hook RunHook) (parent *Operation, child0 *Operation, child1 *Operation) {
	parent = newTestOp(s.Require())
	parent.class = class
	parent.dbOpType = operationtype.ReplicatorRun

	child0 = newTestOp(s.Require())
	child0.class = class
	child0.dbOpType = operationtype.ReplicatorSnapshotInstance
	child0.stage = 0
	child0.onRun = stage0Hook

	child1 = newTestOp(s.Require())
	child1.class = class
	child1.dbOpType = stage1Type
	child1.stage = 1
	child1.onRun = stage1Hook
	child1.status.Store(int64(api.Pending))

	parent.addChild(child0)
	parent.addChild(child1)
	return parent, child0, child1
}

func (s *operationsSuite) Test_CancelInternalDurableBulk() {
	tests := []struct {
		name        string
		stage1Type  operationtype.Type
		beforeStart bool
		stage0Nil   bool
	}{
		{name: "pending non-MustRun child", stage1Type: operationtype.ReplicatorRunMirror},
		{name: "pending MustRun child", stage1Type: operationtype.ReplicatorFinalize},
		{name: "between stages", stage1Type: operationtype.ReplicatorRunMirror, stage0Nil: true},
		{name: "before parent start", stage1Type: operationtype.ReplicatorRunMirror, beforeStart: true},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			stage0Entered, releaseStage0 := make(chan struct{}), make(chan struct{})
			var stage0Ran, stage1Ran atomic.Bool
			parent, child0, child1 := s.newTestBulkOp(
				operationtype.OperationClassDurable,
				func(ctx context.Context, op *Operation) error {
					stage0Ran.Store(true)
					close(stage0Entered)
					if tt.stage0Nil {
						<-releaseStage0
						return nil
					}
					<-ctx.Done()
					return ctx.Err()
				},
				tt.stage1Type,
				func(ctx context.Context, op *Operation) error {
					stage1Ran.Store(true)
					return nil
				},
			)

			if tt.beforeStart {
				cancelInternal(parent)
				parent.start()
				s.False(stage0Ran.Load())
			} else {
				parent.start()
				s.awaitSignal(stage0Entered)
				cancelInternal(parent)
				close(releaseStage0)
			}

			s.assertInternallyCancelledWait(parent)
			s.True(child0.IsFinished())
			s.True(child1.IsFinished())
			s.False(stage1Ran.Load())
			s.Equal(api.Running, parent.Status())
			s.Equal(api.Pending, child1.Status())
		})
	}
}

func (s *operationsSuite) Test_CancelInternalHookReturningNilSuppressesEvents() {
	var evMu sync.Mutex
	var received []api.Operation
	evServer, err := events.NewServer(false, false, func(event api.Event) {
		var opEvent api.Operation
		if event.Type == api.EventTypeOperation && json.Unmarshal(event.Metadata, &opEvent) == nil {
			evMu.Lock()
			received = append(received, opEvent)
			evMu.Unlock()
		}
	})
	s.Require().NoError(err)

	op := newTestOp(s.Require())
	op.class = operationtype.OperationClassDurable
	op.dbOpType = operationtype.Wait
	op.events = evServer

	started := make(chan struct{})
	release := make(chan struct{})
	op.onRun = func(ctx context.Context, op *Operation) error {
		close(started)
		<-release
		return nil
	}

	op.start()
	s.awaitSignal(started)
	cancelInternal(op)
	close(release)

	s.assertInternallyCancelledWait(op)
	s.Equal(api.Running, op.Status())

	evMu.Lock()
	defer evMu.Unlock()
	var sawRunning bool
	for _, evOp := range received {
		if evOp.ID == op.ID() {
			sawRunning = sawRunning || evOp.StatusCode == api.Running
			s.False(evOp.StatusCode.IsFinal())
			s.NotEqual(api.Cancelling, evOp.StatusCode)
		}
	}

	s.True(sawRunning)
}

func (s *operationsSuite) Test_CancelInternalBulkConcurrentCancelPendingChild() {
	for range 50 {
		stage0Started := make(chan struct{})
		parent, child0, child1 := s.newTestBulkOp(
			operationtype.OperationClassDurable,
			func(ctx context.Context, op *Operation) error {
				close(stage0Started)
				<-ctx.Done()
				return ctx.Err()
			},
			operationtype.ReplicatorRunMirror,
			func(ctx context.Context, op *Operation) error {
				return nil
			},
		)
		parent.start()
		s.awaitSignal(stage0Started)

		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			cancelInternal(parent)
		}()

		go func() {
			defer wg.Done()
			_ = child1.Cancel()
		}()

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		s.awaitSignal(done)

		s.assertInternallyCancelledWait(parent)
		s.True(child0.IsFinished())
		s.assertInternallyCancelledWait(child1)
	}
}

func (s *operationsSuite) Test_OrdinaryBulkCancelWithMustRunPreserved() {
	stage0Started := make(chan struct{})
	var mirrorRan, finalizeRan atomic.Bool
	parent, child0, child1 := s.newTestBulkOp(
		operationtype.OperationClassTask,
		func(ctx context.Context, op *Operation) error {
			close(stage0Started)
			<-ctx.Done()
			return ctx.Err()
		},
		operationtype.ReplicatorRunMirror,
		func(ctx context.Context, op *Operation) error {
			mirrorRan.Store(true)
			return nil
		},
	)

	child2 := newTestOp(s.Require())
	child2.class = operationtype.OperationClassTask
	child2.dbOpType = operationtype.ReplicatorFinalize
	child2.stage = 2
	child2.status.Store(int64(api.Pending))
	child2.onRun = func(ctx context.Context, op *Operation) error {
		finalizeRan.Store(true)
		return nil
	}

	parent.addChild(child2)

	parent.start()
	s.awaitSignal(stage0Started)
	s.NoError(parent.Cancel())

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	s.ErrorIs(parent.Wait(waitCtx), context.Canceled)
	s.False(mirrorRan.Load())
	s.True(finalizeRan.Load())
	s.Equal(api.Cancelled, parent.Status())
	s.Equal(api.Cancelled, child0.Status())
	s.Equal(api.Cancelled, child1.Status())
	s.Equal(api.Success, child2.Status())
}
