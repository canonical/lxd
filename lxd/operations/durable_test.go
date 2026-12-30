//go:build linux && cgo && !agent

package operations

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
)

func registerTestDurableHook(t *testing.T, opType operationtype.Type, hook RunHook) {
	t.Helper()

	durableOperationRunHooksMu.Lock()
	prev, hadPrev := durableOperationRunHooks[opType]
	durableOperationRunHooks[opType] = hook
	durableOperationRunHooksMu.Unlock()

	t.Cleanup(func() {
		durableOperationRunHooksMu.Lock()
		if hadPrev {
			durableOperationRunHooks[opType] = prev
		} else {
			delete(durableOperationRunHooks, opType)
		}

		durableOperationRunHooksMu.Unlock()
	})
}

func loadTestDBOps(t *testing.T, s *state.State, opID string) []cluster.Operation {
	t.Helper()

	var dbOps []cluster.Operation
	err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		dbOps, err = cluster.GetOperationWithChildren(ctx, tx.Tx(), opID)
		return err
	})
	require.NoError(t, err)

	return dbOps
}

func TestDurableBulkInternalCancelPreservesNonFinalDBStatusAndAllowsRestart(t *testing.T) {
	req := require.New(t)
	operationsLock.Lock()
	prevOps := operations
	operations = make(map[string]*Operation)
	operationsLock.Unlock()
	t.Cleanup(func() {
		operationsLock.Lock()
		operations = prevOps
		operationsLock.Unlock()
	})

	s, cleanup := state.NewTestState(t)
	defer cleanup()

	err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectID, err := cluster.GetProjectID(ctx, tx.Tx(), api.ProjectDefaultName)
		if err != nil {
			return err
		}

		_, err = cluster.CreateReplicator(ctx, tx.Tx(), cluster.ReplicatorRow{Name: "test-rep", ProjectID: projectID})
		return err
	})
	req.NoError(err)

	replicatorURL := entity.ReplicatorURL(api.ProjectDefaultName, "test-rep")
	stage0Started := make(chan struct{})
	var failStage0 atomic.Bool
	failStage0.Store(true)
	var stage1Ran, stage2Ran atomic.Bool

	registerTestDurableHook(t, operationtype.ReplicatorRunInstanceRestore, func(ctx context.Context, op *Operation) error {
		if failStage0.Load() {
			close(stage0Started)
			<-ctx.Done()
			return ctx.Err()
		}

		return nil
	})
	registerTestDurableHook(t, operationtype.ReplicatorRunMirror, func(ctx context.Context, op *Operation) error {
		stage1Ran.Store(true)
		return nil
	})
	registerTestDurableHook(t, operationtype.ReplicatorFinalize, func(ctx context.Context, op *Operation) error {
		stage2Ran.Store(true)
		return nil
	})

	builder := NewBulkArgBuilder(OperationArgs{
		ProjectName: api.ProjectDefaultName,
		EntityURL:   replicatorURL,
		Type:        operationtype.ReplicatorRun,
		Class:       operationtype.OperationClassDurable,
	})
	req.NoError(builder.AddChildArgs(OperationArgs{
		ProjectName: api.ProjectDefaultName,
		EntityURL:   entity.ProjectURL(api.ProjectDefaultName),
		Type:        operationtype.ReplicatorRunInstanceRestore,
		Class:       operationtype.OperationClassDurable,
	}, nil))
	builder.IncrementStage()
	req.NoError(builder.AddChildArgs(OperationArgs{
		ProjectName: api.ProjectDefaultName,
		EntityURL:   replicatorURL,
		Type:        operationtype.ReplicatorRunMirror,
		Class:       operationtype.OperationClassDurable,
	}, nil))
	builder.IncrementStage()
	req.NoError(builder.AddChildArgs(OperationArgs{
		ProjectName: api.ProjectDefaultName,
		EntityURL:   replicatorURL,
		Type:        operationtype.ReplicatorFinalize,
		Class:       operationtype.OperationClassDurable,
	}, nil))

	op, err := ScheduleServerOperation(s, builder.Args())
	req.NoError(err)

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-stage0Started:
	case <-timer.C:
		req.FailNow("Timed out waiting for Stage 0 start")
	}

	CancelLocalDurableOperations()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()

	err = op.Wait(waitCtx)
	req.Error(err)
	req.NotErrorIs(err, context.DeadlineExceeded)
	req.EqualError(err, context.Canceled.Error())
	req.True(op.IsFinished())
	req.False(stage1Ran.Load())
	req.False(stage2Ran.Load())

	dbOps := loadTestDBOps(t, s, op.ID())
	req.Len(dbOps, 4)
	for _, dbOp := range dbOps {
		req.False(api.StatusCode(dbOp.Row.StatusCode).IsFinal())
	}

	// Simulate reload and restart on the same database: clear local map, reload from DB, and restart.
	operationsLock.Lock()
	operations = make(map[string]*Operation)
	operationsLock.Unlock()

	failStage0.Store(false)
	reloadedOp, err := loadAndConstructOperationFromDB(context.Background(), s, op.ID())
	req.NoError(err)

	restartOperation(reloadedOp)

	restartCtx, cancelRestart := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRestart()

	req.NoError(reloadedOp.Wait(restartCtx))
	req.True(stage1Ran.Load())
	req.True(stage2Ran.Load())

	dbOps = loadTestDBOps(t, s, op.ID())
	req.Len(dbOps, 4)
	for _, dbOp := range dbOps {
		req.Equal(int64(api.Success), dbOp.Row.StatusCode)
	}
}
