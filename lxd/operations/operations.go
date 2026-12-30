package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/events"
	"github.com/canonical/lxd/lxd/metrics"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/validate"
	"github.com/canonical/lxd/shared/version"
)

var operationsLock sync.Mutex
var operations = make(map[string]*Operation)

// Clone returns a clone of the internal operations map containing references to the actual operations.
func Clone() map[string]*Operation {
	operationsLock.Lock()
	defer operationsLock.Unlock()

	localOperations := make(map[string]*Operation, len(operations))
	maps.Copy(localOperations, operations)

	return localOperations
}

// OperationGetInternal returns the operation with the given id. It returns an
// error if it doesn't exist.
func OperationGetInternal(id string) (*Operation, error) {
	operationsLock.Lock()
	op, ok := operations[id]
	operationsLock.Unlock()

	if !ok {
		return nil, fmt.Errorf("Operation %q does not exist", id)
	}

	return op, nil
}

// deleteInternal deletes the operations with the given IDs from the operations map.
// If a given operation UUID is a parent operation, the children are also deleted. This is to match database behaviour,
// where child operations are deleted via foreign key on the parent.
func deleteInternal(operationUUIDs ...string) {
	if len(operationUUIDs) == 0 {
		return
	}

	// Get a list of operations to call "done" on. This is so that we hold operationsLock for as little time as possible.
	// Can't pre-allocate here, as we don't know how many child operations there are.
	var doneOps []*Operation

	// Iterate over given IDs and check the local map.
	operationsLock.Lock()
	for _, id := range operationUUIDs {
		op, ok := operations[id]
		if !ok {
			continue
		}

		// Skip child operations. These are only deleted when the parent is deleted.
		if op.parent != nil {
			continue
		}

		// Append the parent operation to our list and delete from the map.
		doneOps = append(doneOps, op)
		delete(operations, id)

		// Do the same for all the children.
		for _, child := range op.children {
			doneOps = append(doneOps, child)
			delete(operations, child.id)
		}
	}

	operationsLock.Unlock()

	// Call done on all operations we collected.
	for _, op := range doneOps {
		op.done()
	}
}

// RunHook is the function signature of an operation run hook.
// This is a convenience for passing run hooks as arguments.
type RunHook func(context.Context, *Operation) error

// Operation represents an operation.
type Operation struct {
	dbID            int64
	projectName     string
	id              string
	class           operationtype.Class
	createdAt       time.Time
	updatedAt       atomic.Pointer[time.Time]
	status          atomic.Int64
	url             string
	resources       map[entity.Type][]api.URL
	entityURL       *api.URL
	metadata        atomic.Pointer[map[string]any]
	inputs          map[InputKey]json.RawMessage
	err             atomic.Value
	errCode         atomic.Int64
	readonly        atomic.Bool
	description     string
	dbOpType        operationtype.Type
	requestor       *request.RequestorAuditor
	accessChecks    []auth.AccessCheck
	metricsCallback func(metrics.RequestResult)
	logger          logger.Logger
	location        string
	stage           uint16

	// credentialExpiresAt is when the credential that authenticated the requestor expires, if it expires.
	credentialExpiresAt *time.Time

	// requestorAuthenticatedAt is when the request that started the operation was authenticated.
	requestorAuthenticatedAt time.Time

	// Those functions are called at various points in the Operation lifecycle
	onRun     RunHook
	hooksMu   sync.Mutex // Protects onRun and onConnect, which are cleared when the operation finishes.
	onConnect func(*Operation, *http.Request, http.ResponseWriter) error

	// Operations which conflict with each other share the same conflict reference.
	conflictReference string

	// If this operation is part of a bulk operation, parent will point to the parent operation.
	parent   *Operation
	children []*Operation

	// finished is cancelled when the operation has finished executing all configured hooks.
	// It is used by Wait, to wait on the operation to be fully completed.
	finished cancel.Canceller

	// running is the basis of the [context.Context] passed into the onRun hook.
	// It is cancelled when the onRun hook completes or when Cancel is called (on operation deletion).
	running cancel.Canceller

	// internallyCancelled can only be set to true for durable operations. It is set when a heartbeat is not received on
	// this node within the offline threshold, or when the operation is updated by a member that is no longer assigned
	// to the operation in the database.
	//
	// When this is true, we skip deleting the database record and instead just remove the operation from the in-memory map.
	internallyCancelled atomic.Bool
	cancelMu            sync.Mutex // Leaf-only in-memory lock serializing internal cancellation with Cancel and status updates.

	// persistenceFailed is set to true if the Operation fails to persist. This is used for background synchronization.
	persistenceFailed atomic.Bool

	state  *state.State
	events *events.Server

	// done is a sync.OnceFunc that is instantiated when the operation is scheduled.
	done func()
}

// OperationScheduler is a signature used in function arguments where the function is used to deduplicate operation
// argument initialisation logic where the operation can be scheduled within an HTTP request or within an operation.
type OperationScheduler func(s *state.State, args OperationArgs) (*Operation, error)

// ScheduleUserOperationFromRequest schedules a new [Operation] from the given HTTP request.
// The request context must contain the requestor as that is used for auditing.
// The operation will keep a reference to the parent HTTP request until it completes so that it can report success or
// failure for API metrics.
func ScheduleUserOperationFromRequest(s *state.State, r *http.Request, args OperationArgs) (*Operation, error) {
	var err error
	args.requestor, err = request.GetRequestorAuditor(r.Context())
	if err != nil {
		return nil, fmt.Errorf("Cannot create user operation: %w", err)
	}

	args.metricsCallback, err = request.GetContextValue[func(metrics.RequestResult)](r.Context(), request.CtxMetricsCallbackFunc)
	if err != nil {
		return nil, fmt.Errorf("Cannot create user operation: %w", err)
	}

	// Keep the access checks of the request.
	args.accessChecks, _ = request.GetContextValue[[]auth.AccessCheck](r.Context(), request.CtxAccessChecks)

	// Keep the expiry of the credential that authenticated the requestor, and the time of the authentication.
	requestor, err := request.GetRequestor(r.Context())
	if err == nil {
		args.credentialExpiresAt = requestor.ExpiresAt()
		args.requestorAuthenticatedAt = requestor.AuthenticatedAt()
	}

	return scheduleOperation(s, args)
}

// ScheduleUserOperationFromOperation schedules a new [Operation] from the given operation.
// The operation must have a requestor as that is used for auditing.
func ScheduleUserOperationFromOperation(s *state.State, op *Operation, args OperationArgs) (*Operation, error) {
	requestor := op.Requestor()
	if requestor == nil {
		return nil, errors.New("Cannot create user operation: No requestor present in parent operation")
	}

	args.requestor = requestor
	args.accessChecks = op.accessChecks
	args.credentialExpiresAt = op.credentialExpiresAt
	args.requestorAuthenticatedAt = op.requestorAuthenticatedAt
	return scheduleOperation(s, args)
}

// ScheduleServerOperation schedules a new [Operation] that runs as a server background task.
func ScheduleServerOperation(s *state.State, args OperationArgs) (*Operation, error) {
	return scheduleOperation(s, args)
}

// scheduleOperation schedules a new operation and returns it. If it cannot be created, it returns an error.
func scheduleOperation(s *state.State, args OperationArgs) (*Operation, error) {
	if s == nil {
		return nil, errors.New("State must be provided")
	}

	err := args.validate(false)
	if err != nil {
		return nil, fmt.Errorf("Failed validating operation arguments: %w", err)
	}

	// initOperation initializes a single operation structure.
	initOperation := func(s *state.State, args OperationArgs) (*Operation, error) {
		// Don't allow new operations when LXD is shutting down.
		if s.ShutdownCtx.Err() != nil {
			return nil, errors.New("LXD is shutting down")
		}

		// Use a v7 UUID for the operation ID.
		uuid, err := uuid.NewV7()
		if err != nil {
			return nil, fmt.Errorf("Failed generating operation UUID: %w", err)
		}

		// Main attributes
		op := Operation{}
		op.projectName = args.ProjectName
		op.id = uuid.String()
		op.description = args.Type.Description()
		op.dbOpType = args.Type
		op.class = args.Class
		op.createdAt = time.Now()
		op.updatedAt.Store(&op.createdAt)
		op.url = api.NewURL().Path(version.APIVersion, "operations", op.id).String()
		op.entityURL = args.EntityURL
		op.resources = args.Resources
		op.finished = cancel.New()
		op.running = cancel.New()
		op.state = s
		op.requestor = args.requestor
		op.accessChecks = args.accessChecks
		op.credentialExpiresAt = args.credentialExpiresAt
		op.requestorAuthenticatedAt = args.requestorAuthenticatedAt
		op.metricsCallback = args.metricsCallback
		op.logger = logger.AddContext(logger.Ctx{"operation": op.id, "project": op.projectName, "class": op.class.String(), "description": op.description})
		op.conflictReference = args.ConflictReference
		op.events = s.Events
		op.location = s.ServerName
		op.stage = args.Stage

		// The call to args.validate already validated the entity URL. If it is nil, then it should be set to the
		// server URL (/1.0).
		entityURL := args.EntityURL
		if entityURL == nil {
			entityURL = entity.ServerURL()
		}

		op.entityURL = entityURL

		metadata := args.Metadata
		if metadata == nil {
			metadata = make(map[string]any)
		}

		// If the entity_url field is not already populated, populate it with the entity url of the operation.
		// This allows the caller to override the entity URL if e.g. creating a new entity but ensures the field is populated.
		// Skip if the entity type is "server". This doesn't give any useful information to the requestor (since the url will just be "/1.0").
		operationEntityType := args.Type.EntityType()
		_, ok := metadata[api.MetadataEntityURL]
		if !ok && operationEntityType != entity.TypeServer {
			// The project that is present in the operation entity URL is always the effective project (e.g. the actual
			// project where the resource lives in the database). This means that if a user is updating a network within
			// a project that has `features.networks=false`, the auto-generated metadata entity URL would incorrectly have
			// `project=default`. For this reason, we always overwrite the project to be the project that the operation
			// is contained within, which should always be the requested project.
			requiresProject, _ := operationEntityType.RequiresProject()
			metadataURL := *op.entityURL
			if requiresProject {
				metadataURL.Project(args.ProjectName)
			}

			metadata[api.MetadataEntityURL] = metadataURL.String()
		}

		err = validateMetadata(metadata)
		if err != nil {
			return nil, fmt.Errorf("Failed validating operation metadata: %w", err)
		}

		op.metadata.Store(&metadata)

		// Only operations in stage zero are initially running.
		// OperationArgs validation ensures that parent operations are in stage zero.
		// If all children have stage zero, then they are all spawned at once.
		if op.stage == 0 {
			op.status.Store(int64(api.Running))
		} else {
			op.status.Store(int64(api.Pending))
		}

		// Ensure inputs are non-nil if empty.
		inputs := args.inputs
		if inputs == nil {
			inputs = make(map[InputKey]json.RawMessage)
		}

		op.inputs = inputs

		// Callback functions
		op.onRun = args.RunHook
		op.onConnect = args.ConnectHook

		// Set the finalization function.
		setDoneFunc(&op)

		return &op, nil
	}

	// Create the parent operation
	op, err := initOperation(s, args)
	if err != nil {
		return nil, err
	}

	// Create the child operations, if any. Note that we only initialize Operation.children if args.Children is non-nil.
	// This differentiates a non-bulk operation from a bulk operations with zero children.
	if args.Children != nil {
		op.children = make([]*Operation, 0, len(args.Children))
		for _, childArgs := range args.Children {
			// Child operations inherit the requestor from the parent operation.
			// metricsCallback is set only on the parent operation, so that it's called only once for the whole bulk operation.
			childArgs.requestor = args.requestor
			childArgs.accessChecks = args.accessChecks
			childArgs.credentialExpiresAt = args.credentialExpiresAt
			childArgs.requestorAuthenticatedAt = args.requestorAuthenticatedAt
			childOp, err := initOperation(s, *childArgs)
			if err != nil {
				return nil, fmt.Errorf("Failed creating child operation: %w", err)
			}

			op.addChild(childOp)
		}
	}

	shutdownCtx := context.TODO()
	if op.state != nil {
		shutdownCtx = op.state.ShutdownCtx
	}

	err = registerDBOperation(shutdownCtx, op)
	if err != nil {
		return nil, err
	}

	// Durable operations need to be able to be reloaded from the database.
	// To ease debugging in case of issues, we want to ensure the reloaded operation will be identical to the one originally created.
	// Therefore, reload the operation from the database here to ensure everything is properly persisted and can be reloaded correctly.
	// Notably, when unix socket is used for auth, the op.requestor.OriginAddress is set to '@'. This is not persisted in the database,
	// so reloading the operation ensures we work with empty ("") OriginAddress instead of "@".
	if op.class == operationtype.OperationClassDurable {
		op.logger.Debug("Reloading durable operation from database")
		reconstructedOp, err := loadAndConstructOperationFromDB(shutdownCtx, s, op.id)
		if err != nil {
			return nil, fmt.Errorf("Failed reconstructing durable operation: %w", err)
		}

		// The access checks and the credential expiry are not stored in the database, so keep them on the reloaded
		// operation and its children.
		reconstructedOp.accessChecks = op.accessChecks
		reconstructedOp.credentialExpiresAt = op.credentialExpiresAt
		reconstructedOp.requestorAuthenticatedAt = op.requestorAuthenticatedAt
		for _, childOp := range reconstructedOp.children {
			childOp.accessChecks = op.accessChecks
			childOp.credentialExpiresAt = op.credentialExpiresAt
			childOp.requestorAuthenticatedAt = op.requestorAuthenticatedAt
		}

		op = reconstructedOp
	}

	op.logger.Debug("New operation")

	operationsLock.Lock()
	operations[op.id] = op
	for _, childOp := range op.children {
		operations[childOp.id] = childOp
	}

	operationsLock.Unlock()

	op.start()
	return op, nil
}

// hooks returns the run and connect hooks of the operation. They are nil after the operation finishes.
func (op *Operation) hooks() (RunHook, func(*Operation, *http.Request, http.ResponseWriter) error) {
	op.hooksMu.Lock()
	defer op.hooksMu.Unlock()

	return op.onRun, op.onConnect
}

// setDoneFunc is used to set a [sync.OnceFunc] finalizer on the operation. This is used both when the operation is
// initially scheduled and when an operation is reconstructed from the database.
func setDoneFunc(op *Operation) {
	op.done = sync.OnceFunc(func() {
		finalStatus := op.Status()
		op.readonly.Store(true)
		op.hooksMu.Lock()
		op.onRun = nil
		op.onConnect = nil
		op.hooksMu.Unlock()
		op.finished.Cancel()

		if op.metricsCallback != nil {
			op.metricsCallback(statusToMetricsResult(finalStatus))
		}
	})
}

// addChild adds a child operation to the parent operation. It also sets the parent of the child operation to the parent operation.
func (op *Operation) addChild(child *Operation) {
	op.children = append(op.children, child)
	child.parent = op
}

// CheckRequestor checks that the requestor of a given HTTP request is equal to the requestor of the operation.
func (op *Operation) CheckRequestor(r *http.Request) error {
	opRequestor := op.Requestor()
	if opRequestor == nil {
		return errors.New("Operation does not contain a requestor")
	}

	requestor, err := request.GetRequestor(r.Context())
	if err != nil {
		return fmt.Errorf("Failed verifying operation requestor: %w", err)
	}

	if !requestor.CallerIsEqual(opRequestor) {
		return api.StatusErrorf(http.StatusForbidden, "Operation requestor mismatch")
	}

	return nil
}

// Requestor returns the initial requestor for this operation.
func (op *Operation) Requestor() *request.RequestorAuditor {
	return op.requestor
}

// AccessChecks returns the entitlements on entities that the requestor must keep while the operation runs.
func (op *Operation) AccessChecks() []auth.AccessCheck {
	return op.accessChecks
}

// CredentialExpiresAt returns when the credential that authenticated the requestor expires, or nil if it does not
// expire or the operation has no requestor.
func (op *Operation) CredentialExpiresAt() *time.Time {
	return op.credentialExpiresAt
}

// RequestorAuthenticatedAt returns when the request that started the operation was authenticated, or the zero time if
// the operation has no requestor.
func (op *Operation) RequestorAuthenticatedAt() time.Time {
	return op.requestorAuthenticatedAt
}

// EventLifecycleRequestor returns the [api.EventLifecycleRequestor] for the operation.
func (op *Operation) EventLifecycleRequestor() *api.EventLifecycleRequestor {
	if op.requestor == nil {
		return &api.EventLifecycleRequestor{}
	}

	return op.requestor.EventLifecycleRequestor()
}

// statusToMetricsResult converts the operation status to a [metrics.RequestResult].
func statusToMetricsResult(status api.StatusCode) metrics.RequestResult {
	switch status {
	case api.Success, api.Cancelled:
		return metrics.Success
	default:
		return metrics.ErrorServer
	}
}

// isInternallyCancelled reports whether this operation or its parent has been internally cancelled.
func (op *Operation) isInternallyCancelled() bool {
	if op.internallyCancelled.Load() {
		return true
	}

	return op.parent != nil && op.parent.internallyCancelled.Load()
}

// finalizeInternallyCancelled finalizes an internally cancelled operation in memory without persisting
// a final status to the database or emitting completion events.
func (op *Operation) finalizeInternallyCancelled() {
	if op.Err() == "" {
		op.err.Store(context.Canceled.Error())
		op.errCode.Store(int64(http.StatusInternalServerError))
	}

	op.running.Cancel()
	op.done()
}

// finalizeInternallyCancelledTree finalizes unstarted children first and then the operation itself
// in memory so child waiters never block when runBulkOperation is skipped.
func (op *Operation) finalizeInternallyCancelledTree() {
	for _, child := range op.children {
		if !child.IsFinished() {
			child.finalizeInternallyCancelled()
		}
	}

	if !op.IsFinished() {
		op.finalizeInternallyCancelled()
	}
}

// start a pending operation.
func (op *Operation) start() {
	op.cancelMu.Lock()
	internallyCancelled := op.isInternallyCancelled()
	alreadyCancelled := op.running.Err() != nil
	op.cancelMu.Unlock()

	if internallyCancelled {
		op.finalizeInternallyCancelledTree()
		return
	}

	// Operations that have already been cancelled should not be started.
	if alreadyCancelled {
		// Ensure the operation is finalized.
		if !op.Status().IsFinal() {
			op.cancelImmediate()
			if op.isInternallyCancelled() {
				op.finalizeInternallyCancelledTree()
			} else {
				op.done()
			}

			return
		}

		return
	}

	// Pending operations have their status set to [api.Running] before invoking the run hook.
	if op.Status() == api.Pending {
		if !op.persistWithNewStatus(api.Running) {
			op.finalizeInternallyCancelledTree()
			return
		}
	}

	// If there's a run hook, we need to run it and get the final status from it.
	// If there are child operations, we need to start and wait for them to finish before we can get the final status of the parent operation.
	onRun, _ := op.hooks()
	if onRun != nil || op.children != nil {
		// The operation context is the "running" context plus the requestor.
		// The requestor is available directly on the operation, but we should still put it in the context.
		// This is so that, if an operation queries another cluster member, the requestor information will be set
		// in the request headers.
		runCtx := context.Context(op.running)
		if op.requestor != nil {
			runCtx = request.WithRequestorAuditor(runCtx, op.requestor)
		}

		go func(ctx context.Context, op *Operation) {
			if op.isInternallyCancelled() {
				op.finalizeInternallyCancelledTree()
				return
			}

			var err error
			if op.parent == nil && op.children != nil {
				err = runBulkOperation(op)
			} else if onRun != nil {
				// Single-task operation: just run the hook.
				err = onRun(ctx, op)
			}

			finalStatus := api.Success
			if err != nil {
				// Set the error and error code. We use either the error code from the error, or default to internal server error.
				op.err.Store(err.Error())
				statusCode, found := api.StatusErrorMatch(err)
				if found {
					op.errCode.Store(int64(statusCode))
				} else {
					op.errCode.Store(http.StatusInternalServerError)
				}

				if errors.Is(err, context.Canceled) {
					finalStatus = api.Cancelled
				} else {
					finalStatus = api.Failure
				}
			}

			if op.isInternallyCancelled() || !op.persistWithNewStatus(finalStatus) {
				op.finalizeInternallyCancelled()
				return
			}

			op.running.Cancel()
			op.done()

			if err != nil {
				op.logger.Warn("Failure for operation", logger.Ctx{"err": err})
			} else {
				op.logger.Debug("Success for operation")
			}

			_, md := op.Render()
			op.sendEvent(md)
		}(runCtx, op)
	}

	op.logger.Debug("Started operation")
	_, md := op.Render()

	op.sendEvent(md)
}

// runBulkOperation runs a bulk operation. It sorts child operations into stages and runs each stage, waiting for it to
// complete before starting the next stage. If a stage fails, operations in subsequent stages are cancelled unless their
// type requires running regardless of previous failures (see [operationtype.Type.MustRun]). The run context is not
// passed in here because there is no run hook on the parent to pass it to. Cancellation of the parent is propagated to
// children via [Operation.Cancel].
func runBulkOperation(op *Operation) error {
	// Get a shallow clone of the child operations.
	children := slices.Clone(op.children)

	// Sort the list of children
	slices.SortFunc(children, func(a, b *Operation) int {
		return int(a.stage) - int(b.stage)
	})

	// Categorize into batches. There will just be one batch if no stages are set.
	var batches [][]*Operation
	var stage uint16
	for i, childOp := range children {
		// On the first iteration we always create the first batch.
		// Subsequently, we only change batch if the stage changes.
		if i == 0 || childOp.stage != stage {
			batches = append(batches, []*Operation{childOp})
			stage = childOp.stage
			continue
		}

		batches[len(batches)-1] = append(batches[len(batches)-1], childOp)
	}

	// Track the first error returned by one of the children
	var firstChildError error

	// Function to run or cancel a child operation.
	handleChildOp := func(childOp *Operation) {
		// Start if the parent was internally cancelled (so childOp.start finalizes it in memory),
		// if there are no previous errors, or if the operation type must run regardless of failures.
		if op.isInternallyCancelled() || firstChildError == nil || childOp.dbOpType.MustRun() {
			childOp.start()
			return
		}

		// Otherwise cancel.
		_ = childOp.Cancel()
		if childOp.isInternallyCancelled() && !childOp.IsFinished() {
			childOp.finalizeInternallyCancelled()
		}
	}

	// Process each batch.
	for _, batch := range batches {
		for _, childOp := range batch {
			handleChildOp(childOp)
		}

		// Wait on any operations that have been started or cancelled in this batch.
		for _, childOp := range batch {
			// Use the parents' finished context so that the parent waits for every child
			// to finish even if the parent's context has been cancelled. The
			// parent must observe all child outcomes before reporting its own result.
			err := childOp.Wait(op.finished)
			if err != nil && firstChildError == nil {
				// Capture the first child error.
				firstChildError = err
			}
		}
	}

	if op.isInternallyCancelled() {
		return context.Canceled
	}

	if firstChildError != nil {
		if errors.Is(firstChildError, context.Canceled) {
			return context.Canceled
		}

		return errors.New("One or more child operations failed")
	}

	return nil
}

// IsRunning returns true if the operation run hook is still in progress.
func (op *Operation) IsRunning() bool {
	return op.running.Err() == nil
}

// IsFinished returns true if the operation is finalized.
func (op *Operation) IsFinished() bool {
	return op.finished.Err() != nil
}

// Cancel cancels an operation.
//   - All operations whose run context has not yet been cancelled have their run context cancelled.
//   - Operations with the [api.Pending] status are set to [api.Cancelled] immediately.
//   - Operations without a run hook or any children (e.g. tokens) are set to [api.Cancelled] immediately.
//   - Operations with a run hook or children have their status set to [api.Cancelling] (including all children).
//     The go routine that is running the run hook will detect a [context.Canceled] error when the run hook exits and set
//     the status to [api.Cancelled].
func (op *Operation) Cancel() error {
	op.cancelMu.Lock()
	if op.isInternallyCancelled() || op.running.Err() != nil {
		op.cancelMu.Unlock()
		// Already cancelled, nothing to do.
		return nil
	}

	// If this is a pending child operation whose operation type dictates that it must run, then it cannot be cancelled.
	if !op.isCancellable() {
		op.cancelMu.Unlock()
		return api.StatusErrorf(http.StatusBadRequest, "This operation cannot be cancelled")
	}

	// Signal the operation to stop.
	op.running.Cancel()
	op.cancelMu.Unlock()

	// Determine if the operation run hook is in progress. If it is, set the status to cancelling and let the operation
	// clean itself up when the run hook exits. Otherwise, immediately set the status to cancelled with an error.
	// If an operation is not in stage zero, it's initial status is pending (which is then updated to running when it is
	// started). While it is pending, the run hook has not yet been executed, and will never be executed because we have
	// just cancelled the running context, so we need to cancel immediately.
	onRun, _ := op.hooks()
	isInProgress := (onRun != nil || len(op.children) > 0) && op.Status() != api.Pending

	if isInProgress {
		// If the operation has a run hook, or this is a parent operation waiting for children, set the status to cancelling.
		// If there's a run hook, the status, error and error code will be set to cancelled by the start routine because the run context is cancelled.
		// The allows an operation to emit a cancelling status if it is in the middle of something that could take a while to clean up.
		// If we're a parent operation with children, the start routine is waiting for the children to finish,
		// and will set the final status, error and error code to cancelled.
		// The run hook can end and store the final status at the same time, so only replace a running status.
		op.persistWithStatusTransition(api.Running, api.Cancelling, nil)

		// Signal the child operations to stop as well.
		for _, childOp := range op.children {
			// Ignore errors here, if a child operation cannot be cancelled then the parent will still run it.
			_ = childOp.Cancel()
		}
	} else {
		// If the operation does not have any children or a run hook, cancel immediately.
		op.cancelImmediate()
	}

	// If the operation was immediately cancelled, either its run hook was never executed or it doesn't have a run hook.
	// In this case we need to call op.done to clean it up. Other operations will be cleaned up when their run hook exits.
	if !isInProgress {
		if op.isInternallyCancelled() {
			op.finalizeInternallyCancelled()
		} else {
			op.done()
		}
	}

	if op.isInternallyCancelled() {
		return nil
	}

	op.logger.Debug("Cancelling operation")
	_, md := op.Render()

	op.sendEvent(md)

	return nil
}

// cancelImmediate sets the operation statuses to cancelled and persists the cancellation to the database.
// This function should only be called under lock when the running context is cancelled and the run hook is not executing.
func (op *Operation) cancelImmediate() {
	setCancelError := func() {
		op.err.Store(context.Canceled.Error())
		op.errCode.Store(int64(http.StatusInternalServerError))
	}

	// The operation can finish at the same time, so never replace a final status.
	for {
		if op.isInternallyCancelled() {
			return
		}

		status := api.StatusCode(op.status.Load())
		if status.IsFinal() || op.persistWithStatusTransition(status, api.Cancelled, setCancelError) {
			return
		}
	}
}

// cancelInternal sets the Operation.internallyCancelled flag to true and cancels the run context for the operation and
// all of its children. The result is that the operation should stop running via context cancellation but will not be
// marked as cancelled in the database.
func cancelInternal(op *Operation) {
	markInternal := func(target *Operation) {
		target.cancelMu.Lock()
		target.internallyCancelled.Store(true)
		target.cancelMu.Unlock()
	}

	// Note that on purpose we don't wait on database operations here.
	// This is because internal cancellation only occurs when heartbeats fail, or when the operation has already been
	// relocated to the leader. We don't want to wait for e.g. a database connection if the cluster is unhealthy.
	// Mark parent and all children as internally cancelled before cancelling their running contexts so
	// children observe internal cancellation immediately even if an active stage completes before propagation finishes.
	markInternal(op)
	for _, child := range op.children {
		markInternal(child)
	}

	op.running.Cancel()
	for _, child := range op.children {
		child.running.Cancel()
	}
}

// CancelLocalDurableOperations stops all durable operations running on this node.
// These operations are only removed from the local operations map, the database records are left intact.
// The cluster leader will later restart these operations.
func CancelLocalDurableOperations() {
	operationsLock.Lock()
	for _, op := range operations {
		if op.class != operationtype.OperationClassDurable {
			continue
		}

		// Child operations are cancelled when the parent is cancelled.
		if op.parent != nil {
			continue
		}

		cancelInternal(op)
	}

	operationsLock.Unlock()
}

// Connect connects a websocket operation. If the operation is not a websocket
// operation or the operation is not running, it returns an error.
func (op *Operation) Connect(r *http.Request, w http.ResponseWriter) (chan error, error) {
	if op.class != operationtype.OperationClassWebsocket {
		return nil, errors.New("Only websocket operations can be connected")
	}

	// Take the hook first, because it is cleared when the operation finishes.
	_, onConnect := op.hooks()

	if op.running.Err() != nil || onConnect == nil {
		opErr := op.Err()
		if opErr != "" {
			return nil, api.NewStatusError(int(op.errCode.Load()), "Failed connecting to operation: "+opErr)
		}

		return nil, api.NewStatusError(http.StatusBadRequest, "Only running operations can be connected")
	}

	chanConnect := make(chan error, 1)

	go func(op *Operation, chanConnect chan error) {
		err := onConnect(op, r, w)
		if err != nil {
			chanConnect <- err

			op.logger.Debug("Failed connecting to operation", logger.Ctx{"err": err})
			return
		}

		chanConnect <- nil

		op.logger.Debug("Connected to operation")
	}(op, chanConnect)

	op.logger.Debug("Connecting to operation")

	return chanConnect, nil
}

// Render renders the operation structure for events and operation queries.
// Websocket connection secrets are removed from the rendered metadata.
// Returns URL of operation and operation info.
func (op *Operation) Render() (string, *api.Operation) {
	return op.render(false)
}

// RenderWithSecrets renders the operation structure without redacting secrets.
// The synchronous response to the request that created the operation uses it to return them to the caller.
// Otherwise, this is used to return certificate add and cluster join tokens to sufficiently privileged callers when listing operations.
// Returns URL of operation and operation info.
func (op *Operation) RenderWithSecrets() (string, *api.Operation) {
	return op.render(true)
}

// render renders the operation structure. Websocket connection secrets are kept only when withSecrets is true.
func (op *Operation) render(withSecrets bool) (string, *api.Operation) {
	metadata := op.Metadata()
	if !withSecrets {
		switch op.class {
		case operationtype.OperationClassWebsocket:
			for _, key := range api.WebsocketSecretKeys {
				delete(metadata, key)
			}

		case operationtype.OperationClassToken:
			delete(metadata, "secret")
		}

		// Image upload/download tokens are copied verbatim into image download tasks.
		if op.dbOpType == operationtype.ImageDownload {
			delete(metadata, "secret")
		}
	}

	// Setup the resource URLs
	renderedResources := make(map[string][]string)
	resources := op.resources
	if resources != nil {
		tmpResources := make(map[string][]string)
		for key, value := range resources {
			var values = make([]string, 0, len(value))
			for _, c := range value {
				values = append(values, c.String())
			}

			tmpResources[string(key)] = values
		}

		renderedResources = tmpResources
	}

	// Put together the response struct.
	retOp := &api.Operation{
		ID:          op.id,
		Class:       op.class.String(),
		Description: op.description,
		CreatedAt:   op.createdAt,
		UpdatedAt:   op.UpdatedAt(),
		Status:      op.Status().String(),
		StatusCode:  op.Status(),
		Resources:   renderedResources,
		Metadata:    metadata,
		MayCancel:   op.isCancellable(),
		Location:    op.location,
		Err:         op.Err(),
		ErrCode:     op.errCode.Load(),
		ChildCount:  int64(len(op.children)),
	}

	requestor := op.Requestor()
	if requestor != nil {
		retOp.Requestor = requestor.OperationRequestor()
	}

	return op.url, retOp
}

// isCancellable returns true if the operation can be cancelled. Most operations can be cancelled.
// The exception is a pending child operation whose operation type specifies that it must run.
// This private function should only be called under lock.
func (op *Operation) isCancellable() bool {
	return op.parent == nil || op.Status() != api.Pending || !op.dbOpType.MustRun()
}

// RenderWithoutProgress renders the operation structure without progress metadata.
// This is used when operation constructed from the database is returned via API, as database likely contains stale progress metadata.
// Progress should be consumed from the websocket events, so it doesn't need to be returned in the API response.
func (op *Operation) RenderWithoutProgress(canViewOperationSecrets bool) (string, *api.Operation) {
	// Secrets are only included in the response to allow for listing cluster join and certificate add tokens.
	includeSecrets := canViewOperationSecrets && slices.Contains([]operationtype.Type{operationtype.ClusterJoinToken, operationtype.CertificateAddToken}, op.dbOpType)

	url, retOp := op.render(includeSecrets)

	for key := range retOp.Metadata {
		if strings.HasSuffix(key, "progress") {
			delete(retOp.Metadata, key)
		}
	}

	return url, retOp
}

// RenderFullWithoutProgress renders the operation structure, including child operations, without progress metadata.
func (op *Operation) RenderFullWithoutProgress(canViewOperationSecrets bool) (string, *api.OperationFull) {
	url, baseOp := op.RenderWithoutProgress(canViewOperationSecrets)

	retOp := &api.OperationFull{
		Operation: *baseOp,
	}

	retOp.Children = make([]api.Operation, 0, len(op.children))
	for _, childOp := range op.children {
		_, child := childOp.RenderWithoutProgress(canViewOperationSecrets)
		retOp.Children = append(retOp.Children, *child)
	}

	// Sort operations by UUID. Since we use UUIDv7, this will also sort operations by creation time.
	slices.SortFunc(retOp.Children, func(a, b api.Operation) int {
		return strings.Compare(a.ID, b.ID)
	})

	return url, retOp
}

// Err returns the current operation error as a string. It should not be inspected.
func (op *Operation) Err() string {
	errAny := op.err.Load()
	if errAny == nil {
		return ""
	}

	errStr, ok := errAny.(string)
	if !ok {
		return ""
	}

	return errStr
}

// Wait for the operation to be done.
// Returns non-nil error if operation failed or context was cancelled.
func (op *Operation) Wait(ctx context.Context) error {
	select {
	case <-op.finished.Done():
		opErr := op.Err()
		if opErr != "" {
			// Custom error types can contain additional information about the failure.
			// To ensure the error returned from the database is the same as error returned
			// directly from the operation code, we return a new error object consisting
			// only of the error message and error code.

			// If the operation was cancelled, return fresh context.Cancelled error.
			if op.Status() == api.Cancelled {
				return context.Canceled
			}

			// For other errors, return a new error with the same message and code.
			return api.NewStatusError(int(op.errCode.Load()), opErr)
		}

		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EntityURL returns the primary entity URL for the Operation.
// This is used by the LXD shutdown process to determine if it should wait for any operations to complete.
func (op *Operation) EntityURL() *api.URL {
	return op.entityURL
}

// persistStatusChange persists the operation status to the database and reports whether
// the operation remained free of internal cancellation.
func (op *Operation) persistStatusChange(oldStatus api.StatusCode, newStatus api.StatusCode) bool {
	err := persistOperation(op.finished, op)
	if err != nil && !op.isInternallyCancelled() {
		op.logger.Warn("Failed updating operation status", logger.Ctx{
			"operation": op.id,
			"err":       err,
			"oldStatus": oldStatus,
			"newStatus": newStatus,
		})
	}

	return !op.isInternallyCancelled()
}

// persistWithNewStatus updates the Operation.status in-memory and sets the Operation.updatedAt to the current time,
// then it persists the operation to the database. It reports whether the status transition was applied without internal
// cancellation.
func (op *Operation) persistWithNewStatus(newStatus api.StatusCode) bool {
	op.cancelMu.Lock()
	if op.isInternallyCancelled() {
		op.cancelMu.Unlock()
		return false
	}

	oldStatus := api.StatusCode(op.status.Swap(int64(newStatus)))
	now := time.Now()
	op.updatedAt.Store(&now)
	op.cancelMu.Unlock()

	return op.persistStatusChange(oldStatus, newStatus)
}

// persistWithStatusTransition sets and persists newStatus if the status is still oldStatus, calling onTransition (if
// set) before it persists. It reports whether it did, so that a status that another goroutine changed in the meantime is
// never replaced.
func (op *Operation) persistWithStatusTransition(oldStatus api.StatusCode, newStatus api.StatusCode, onTransition func()) bool {
	op.cancelMu.Lock()
	if op.isInternallyCancelled() {
		op.cancelMu.Unlock()
		return false
	}

	if !op.status.CompareAndSwap(int64(oldStatus), int64(newStatus)) {
		op.cancelMu.Unlock()
		return false
	}

	if onTransition != nil {
		onTransition()
	}

	now := time.Now()
	op.updatedAt.Store(&now)
	op.cancelMu.Unlock()

	return op.persistStatusChange(oldStatus, newStatus)
}

// UpdateMetadata updates the metadata of the operation. It returns an error if the operation has completed.
// The api.MetadataEntityURL field is retained unless the caller sets api.MetadataEntityURL in the input map.
// If a nil map is passed in, metadata is set to an empty map.
func (op *Operation) UpdateMetadata(opMetadata map[string]any) error {
	err := validateMetadata(opMetadata)
	if err != nil {
		return fmt.Errorf("Failed updating operation metadata: %w", err)
	}

	if op.finished.Err() != nil {
		return api.NewStatusError(http.StatusBadRequest, "Operations cannot be updated after they have completed")
	}

	if op.readonly.Load() {
		return errors.New("Read-only operations cannot be updated")
	}

	if opMetadata == nil {
		opMetadata = make(map[string]any)
	}

	// Retain entity URL unless it is set in the input map.
	// This is to prevent the caller inadvertently overwriting it.
	opMeta := op.Metadata()
	oldEntityURL, ok := opMeta[api.MetadataEntityURL]
	if ok {
		_, ok := opMetadata[api.MetadataEntityURL]
		if !ok {
			opMetadata[api.MetadataEntityURL] = oldEntityURL
		}
	}

	now := time.Now()
	op.updatedAt.Store(&now)
	op.metadata.Store(&opMetadata)

	op.logger.Debug("Updated metadata for operation")
	_, md := op.Render()

	op.sendEvent(md)

	return nil
}

// Persist saves the current operation state to the database. The operation is locked while it is being saved.
func (op *Operation) Persist() error {
	if op.readonly.Load() {
		return errors.New("Read-only operations cannot be updated")
	}

	// Use the operations running context for the database update, so that if the operation is cancelled, the database update will be cancelled as well.
	return persistOperation(context.Context(op.running), op)
}

// ExtendMetadata updates the metadata of the operation with the additional data provided.
// It returns an error if the operation is not pending or running, or the operation is read-only.
func (op *Operation) ExtendMetadata(metadata map[string]any) error {
	// Quick checks.
	if op.finished.Err() != nil {
		return api.NewStatusError(http.StatusBadRequest, "Operations cannot be updated after they have completed")
	}

	if op.readonly.Load() {
		return errors.New("Read-only operations cannot be updated")
	}

	// Nothing to do.
	if len(metadata) == 0 {
		return nil
	}

	// Get current metadata.
	newMetadata := op.Metadata()

	// Merge with current one.
	maps.Copy(newMetadata, metadata)

	err := validateMetadata(newMetadata)
	if err != nil {
		return fmt.Errorf("Failed extending operation metadata: %w", err)
	}

	// Update the operation.
	now := time.Now()
	op.updatedAt.Store(&now)
	op.metadata.Store(&newMetadata)

	op.logger.Debug("Updated metadata for operation")
	_, md := op.Render()

	op.sendEvent(md)

	return nil
}

// State returns the operation's [state.State]. The state is usually in the operation run hook scope via the Daemon for
// server or user requested operations, but durable operations must be statically defined. This function makes state
// available for those operations.
func (op *Operation) State() *state.State {
	return op.state
}

// ID returns the operation ID.
func (op *Operation) ID() string {
	return op.id
}

// Metadata returns a copy of the operation Metadata.
func (op *Operation) Metadata() map[string]any {
	opMetaPtr := op.metadata.Load()
	if opMetaPtr == nil {
		return map[string]any{}
	}

	return maps.Clone(*opMetaPtr)
}

// URL returns the operation URL.
func (op *Operation) URL() string {
	return op.url
}

// Resources returns the operation resources.
func (op *Operation) Resources() map[entity.Type][]api.URL {
	return op.resources
}

// Project returns the operation project.
func (op *Operation) Project() string {
	return op.projectName
}

// Status returns the operation status.
func (op *Operation) Status() api.StatusCode {
	return api.StatusCode(op.status.Load())
}

// UpdatedAt returns the last update time of the operation.
func (op *Operation) UpdatedAt() time.Time {
	t := op.updatedAt.Load()
	if t == nil {
		return op.createdAt
	}

	return *t
}

// Class returns the operation class.
func (op *Operation) Class() operationtype.Class {
	return op.class
}

// Type returns the db operation type.
func (op *Operation) Type() operationtype.Type {
	return op.dbOpType
}

// Parent returns the parent operation if this operation is a child operation, or nil if this operation is not a child operation.
func (op *Operation) Parent() *Operation {
	return op.parent
}

// Children returns the child operations if this operation is a parent operation, or an empty slice if this operation is not a parent operation.
func (op *Operation) Children() []*Operation {
	return op.children
}

// IsChild returns true if the Operation is a child operation.
func (op *Operation) IsChild() bool {
	return op.parent != nil
}

// validateMetadata returns an error if the metadata contains a known key with an invalid value (such as
// [api.MetadataEntityURL] with a non-url value).
func validateMetadata(metadata map[string]any) error {
	if metadata == nil {
		return nil
	}

	// If any url fields are used, they must always be a string and must always be a valid URL.
	urlFields := []string{api.MetadataEntityURL, api.MetadataOriginalEntityURL}
	for _, urlField := range urlFields {
		urlAny, ok := metadata[urlField]
		if ok {
			urlString, ok := urlAny.(string)
			if !ok {
				return fmt.Errorf("Operation metadata field %q must be a string (got %T)", urlField, urlAny)
			}

			err := validate.IsRequestURL(urlString)
			if err != nil {
				return fmt.Errorf("Operation metadata field %q must be a valid request URL: %w", urlField, err)
			}
		}
	}

	return nil
}

// ProgressHandler implements [ioprogress.ProgressReporter]. This is used by instance and storage drivers to
// report I/O progress as they perform different actions (migration, download, image unpack, etc.).
func (op *Operation) ProgressHandler(action string) ioprogress.ProgressHandler {
	return func(data ioprogress.ProgressData) {
		_ = op.updateProgress(action, data)
	}
}

// updateProgress updates the operation metadata with progress information for a specific action.
func (op *Operation) updateProgress(action string, data ioprogress.ProgressData) error {
	// Copy current metadata and ensure it is non-nil.
	metadata := op.Metadata()
	if metadata == nil {
		metadata = make(map[string]any)
	}

	// Delete any keys that end in "_progress", we rely on there only being one.
	for k := range metadata {
		if strings.HasSuffix(k, "_progress") {
			delete(metadata, k)
		}
	}

	progress := make(map[string]string)
	progress["stage"] = action

	if data.TransferredBytes > 0 {
		progress["processed"] = strconv.FormatInt(data.TransferredBytes, 10)
	}

	if data.Percentage > 0 {
		progress["percent"] = strconv.Itoa(data.Percentage)
	}

	if data.BytesPerSecond > 0 {
		progress["speed"] = strconv.FormatInt(data.BytesPerSecond, 10)
	}

	metadata[action+"_progress"] = data.Text
	metadata["progress"] = progress

	// Write the updated metadata.
	return op.UpdateMetadata(metadata)
}

func (op *Operation) sendEvent(eventMessage any) {
	if op.events == nil {
		logger.Error("No event server configured for operation", logger.Ctx{"id": op.id, "type": op.dbOpType.Description(), "class": op.class.String()})
		return
	}

	_ = op.events.Send(op.projectName, api.EventTypeOperation, eventMessage)
}

// GetOperationInputValue returns the input value associated with the given key. It returns an [http.StatusNotFound]
// error if not present, or an error if value cannot be unmarshalled into the given type.
func GetOperationInputValue[T any](op *Operation, key InputKey) (T, error) {
	var t T
	rawJSON, ok := op.inputs[key]
	if !ok {
		return t, api.StatusErrorf(http.StatusNotFound, "No value for input key %q", key)
	}

	err := json.Unmarshal(rawJSON, &t)
	if err != nil {
		return t, fmt.Errorf("Failed unmarshalling input value: %w", err)
	}

	return t, nil
}
