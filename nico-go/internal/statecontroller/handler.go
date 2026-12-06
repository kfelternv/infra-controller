package statecontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"time"
)

// SourceRef is the code location that produced an outcome (Core:
// std::panic::Location). It records the file as the Go runtime reports it;
// Core records a path relative to its workspace.
type SourceRef struct {
	File string
	Line uint32
}

func (r SourceRef) String() string { return fmt.Sprintf("%s:%d", r.File, r.Line) }

// callerRef returns the location skip frames above its caller.
func callerRef(skip int) SourceRef {
	_, file, line, _ := runtime.Caller(skip + 1)
	return SourceRef{File: file, Line: uint32(line)}
}

// OutcomeKind is the variant of a StateHandlerOutcome.
type OutcomeKind int

const (
	// KindWait: the handler is waiting for something.
	KindWait OutcomeKind = iota
	// KindTransition: the handler moves the object to NextState.
	KindTransition
	// KindDoNothing: nothing to do.
	KindDoNothing
	// KindDeleted: the object was removed from the database.
	KindDeleted
)

// StateHandlerOutcome is what a state handler returns when it did not fail
// (Core: StateHandlerOutcome<S>).
type StateHandlerOutcome[CS any] struct {
	Kind OutcomeKind
	// Reason is why a Wait is waiting.
	Reason string
	// RequeueImmediately schedules a committed Wait again without waiting
	// for a periodic scan.
	RequeueImmediately bool
	// NextState is the state a Transition moves to.
	NextState CS
	SourceRef SourceRef
	// Txn, when set, is a transaction the handler opened and wrote in. The
	// processor takes ownership: it applies the pending writes, the state
	// transition and the outcome in it and commits it, or rolls it back.
	Txn *sql.Tx
}

// DoNothing reports there is nothing to do.
func DoNothing[CS any]() StateHandlerOutcome[CS] {
	return StateHandlerOutcome[CS]{Kind: KindDoNothing, SourceRef: callerRef(1)}
}

// Transition moves the object to nextState.
func Transition[CS any](nextState CS) StateHandlerOutcome[CS] {
	return StateHandlerOutcome[CS]{Kind: KindTransition, NextState: nextState, SourceRef: callerRef(1)}
}

// Wait reports the handler is waiting for reason.
func Wait[CS any](reason string) StateHandlerOutcome[CS] {
	return StateHandlerOutcome[CS]{Kind: KindWait, Reason: reason, SourceRef: callerRef(1)}
}

// WaitAndRequeue is a Wait that schedules another iteration after its
// outcome transaction commits.
func WaitAndRequeue[CS any](reason string) StateHandlerOutcome[CS] {
	return StateHandlerOutcome[CS]{Kind: KindWait, Reason: reason, RequeueImmediately: true, SourceRef: callerRef(1)}
}

// Deleted reports the object was removed from the database.
func Deleted[CS any]() StateHandlerOutcome[CS] {
	return StateHandlerOutcome[CS]{Kind: KindDeleted, SourceRef: callerRef(1)}
}

// WithTxn attaches the handler's transaction to the outcome.
func (o StateHandlerOutcome[CS]) WithTxn(tx *sql.Tx) StateHandlerOutcome[CS] {
	return o.WithTxnOpt(tx)
}

// WithTxnOpt attaches tx, which may be nil.
func (o StateHandlerOutcome[CS]) WithTxnOpt(tx *sql.Tx) StateHandlerOutcome[CS] {
	o.Txn = tx
	return o
}

// RequeueIfWaiting marks a Wait for immediate scheduling when condition is
// true and leaves every other outcome unchanged.
func (o StateHandlerOutcome[CS]) RequeueIfWaiting(condition bool) StateHandlerOutcome[CS] {
	if condition && o.Kind == KindWait {
		o.RequeueImmediately = true
	}
	return o
}

// TakeTransaction returns the outcome's transaction and clears it.
func (o *StateHandlerOutcome[CS]) TakeTransaction() *sql.Tx {
	tx := o.Txn
	o.Txn = nil
	return tx
}

// InTransaction makes sure the outcome carries a transaction, starting one
// on pool if it does not, and calls f with it. An error starting the
// transaction is returned as err; the result of f is returned as fErr, and
// the outcome keeps the transaction either way.
func (o StateHandlerOutcome[CS]) InTransaction(ctx context.Context, pool *sql.DB, f func(tx *sql.Tx) error) (out StateHandlerOutcome[CS], fErr error, err error) {
	if o.Txn == nil {
		tx, beginErr := pool.BeginTx(ctx, nil)
		if beginErr != nil {
			return o, nil, TransactionError(beginErr)
		}
		o.Txn = tx
	}
	return o, f(o.Txn), nil
}

func (o StateHandlerOutcome[CS]) String() string {
	switch o.Kind {
	case KindWait:
		return o.Reason
	case KindTransition:
		return "Transition to next state"
	case KindDoNothing:
		return "Do nothing"
	default:
		return "Deleted"
	}
}

// ErrorKind is the variant of a StateHandlerError.
type ErrorKind int

const (
	ErrIterationInvalidated ErrorKind = iota
	ErrTransaction
	ErrGeneric
	ErrMissingData
	ErrDB
	ErrPoolRelease
	ErrInvalidHostState
	ErrExternalService
	ErrTimeout
	ErrFirmwareUpdate
	ErrManualInterventionRequired
	ErrInvalidState
	ErrHealthProbeAlert
	ErrTimeInStateAboveSLA
	ErrResourceCleanup
	ErrSpdm
	ErrInvalidHostMachineID
)

// StateHandlerError is the error of handling an object's state (Core:
// StateHandlerError). Build one with the constructor of its kind. Its
// message is the text Core stores in the object's outcome, and MetricLabel
// is the label Core uses for it in metrics.
type StateHandlerError struct {
	Kind ErrorKind
	// Err is the wrapped cause, where the kind has one.
	Err error
	// SourceRef is set for ErrIterationInvalidated and
	// ErrInvalidHostMachineID.
	SourceRef SourceRef
	// ObjectID is set for ErrMissingData, ErrTimeout and
	// ErrInvalidHostState (the machine id).
	ObjectID string
	// Missing is set for ErrMissingData.
	Missing string
	// State is set for ErrTimeout and ErrInvalidHostState.
	State string
	// Message is set for ErrManualInterventionRequired, ErrInvalidState,
	// ErrTimeInStateAboveSLA (the handler outcome) and ErrResourceCleanup
	// (the error).
	Message string
	// Resource is set for ErrResourceCleanup.
	Resource string
	// External is set for ErrExternalService.
	External *ExternalServiceError
}

func (e *StateHandlerError) Error() string {
	switch e.Kind {
	case ErrIterationInvalidated:
		return fmt.Sprintf("controller iteration invalidated at %s", e.SourceRef)
	case ErrTransaction:
		return fmt.Sprintf("unable to perform database transaction: %s", e.Err)
	case ErrGeneric:
		return fmt.Sprintf("failed to advance state: %s", e.Err)
	case ErrMissingData:
		return fmt.Sprintf("state for object %s can not be advanced. missing data: %s", e.ObjectID, e.Missing)
	case ErrDB:
		return e.Err.Error()
	case ErrPoolRelease:
		return fmt.Sprintf("error releasing from resource pool: %s", e.Err)
	case ErrInvalidHostState:
		return fmt.Sprintf("invalid host state %s for machine %s", e.State, e.ObjectID)
	case ErrExternalService:
		return e.External.Error()
	case ErrTimeout:
		return fmt.Sprintf("the state handler for object %s in state \"%s\" timed out", e.ObjectID, e.State)
	case ErrFirmwareUpdate:
		return fmt.Sprintf("failed to update firmware: %s", e.Err)
	case ErrManualInterventionRequired:
		return fmt.Sprintf("manual intervention required. cannot make progress. %s", e.Message)
	case ErrInvalidState:
		return fmt.Sprintf("invalid state: %s", e.Message)
	case ErrHealthProbeAlert:
		return "state will not be advanced due to health probe alert"
	case ErrTimeInStateAboveSLA:
		return fmt.Sprintf("the object is in the state for longer than defined by the SLA. handler outcome: %s", e.Message)
	case ErrResourceCleanup:
		return fmt.Sprintf("resource %s cleanup error: %s", e.Resource, e.Message)
	case ErrSpdm:
		return fmt.Sprintf("spdm error: %s", e.Err)
	case ErrInvalidHostMachineID:
		return fmt.Sprintf("bug: invalid machine ID at %s: %s", e.SourceRef, e.Err)
	default:
		return "unknown state handler error"
	}
}

// Unwrap returns the wrapped cause, if the kind has one.
func (e *StateHandlerError) Unwrap() error {
	if e.Kind == ErrExternalService && e.External != nil {
		return e.External
	}
	return e.Err
}

// MetricLabel is the label that identifies the error in metrics.
func (e *StateHandlerError) MetricLabel() string {
	switch e.Kind {
	case ErrIterationInvalidated:
		return "iteration_invalidated"
	case ErrTransaction:
		return "transaction_error"
	case ErrGeneric:
		return "generic_error"
	case ErrFirmwareUpdate:
		return "firware_update_error" // Core's spelling
	case ErrMissingData:
		return "missing_data"
	case ErrDB:
		return "db_error"
	case ErrTimeout:
		return "timeout"
	case ErrPoolRelease:
		return "pool_release_error"
	case ErrInvalidHostState:
		return "invalid_host_state"
	case ErrInvalidState:
		return "invalid_state"
	case ErrExternalService:
		return e.External.MetricLabel()
	case ErrManualInterventionRequired:
		return "manual_intervention_required"
	case ErrHealthProbeAlert:
		return "health_probe_alert"
	case ErrTimeInStateAboveSLA:
		return "time_in_state_above_sla"
	case ErrResourceCleanup:
		switch e.Resource {
		case "VpcLoopbackIp":
			return "vpcloopback_release_failed"
		case "network_segment":
			return "network_segment_cleanup_failed"
		default:
			return "resource_cleanup_failed"
		}
	case ErrSpdm:
		return "spdm_attestation_error"
	case ErrInvalidHostMachineID:
		return "invalid_host_machine_id"
	default:
		return "unknown"
	}
}

// IterationInvalidated says a conditional write rejected the snapshot this
// iteration used. The processor discards the iteration's uncommitted writes
// and queues a fresh pass, without recording a transition or an error.
func IterationInvalidated() *StateHandlerError {
	return &StateHandlerError{Kind: ErrIterationInvalidated, SourceRef: callerRef(1)}
}

// TransactionError wraps a failure to begin, commit or roll back.
func TransactionError(err error) *StateHandlerError {
	return &StateHandlerError{Kind: ErrTransaction, Err: err}
}

// GenericError wraps any other failure to advance the state.
func GenericError(err error) *StateHandlerError {
	return &StateHandlerError{Kind: ErrGeneric, Err: err}
}

// MissingData says data needed to advance objectID is missing.
func MissingData(objectID, missing string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrMissingData, ObjectID: objectID, Missing: missing}
}

// DBError wraps a database error; its message is the database error's.
func DBError(err error) *StateHandlerError { return &StateHandlerError{Kind: ErrDB, Err: err} }

// PoolReleaseError wraps a resource pool release failure.
func PoolReleaseError(err error) *StateHandlerError {
	return &StateHandlerError{Kind: ErrPoolRelease, Err: err}
}

// InvalidHostState says the machine is in a state the handler cannot act on.
func InvalidHostState(machineID, state string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrInvalidHostState, ObjectID: machineID, State: state}
}

// ExternalService wraps a failed call to an external service.
func ExternalService(err *ExternalServiceError) *StateHandlerError {
	return &StateHandlerError{Kind: ErrExternalService, External: err}
}

// Timeout says the handler for objectID exceeded the object handling time.
func Timeout(objectID, state string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrTimeout, ObjectID: objectID, State: state}
}

// FirmwareUpdateError wraps a firmware update failure.
func FirmwareUpdateError(err error) *StateHandlerError {
	return &StateHandlerError{Kind: ErrFirmwareUpdate, Err: err}
}

// ManualInterventionRequired says the object cannot make progress without
// an operator.
func ManualInterventionRequired(message string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrManualInterventionRequired, Message: message}
}

// InvalidState says the object's state is invalid.
func InvalidState(message string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrInvalidState, Message: message}
}

// HealthProbeAlert says a health probe alert blocks the state advance.
func HealthProbeAlert() *StateHandlerError { return &StateHandlerError{Kind: ErrHealthProbeAlert} }

// TimeInStateAboveSLA says the object stayed in its state beyond the SLA.
func TimeInStateAboveSLA(handlerOutcome string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrTimeInStateAboveSLA, Message: handlerOutcome}
}

// ResourceCleanupError says cleaning up resource failed.
func ResourceCleanupError(resource, errText string) *StateHandlerError {
	return &StateHandlerError{Kind: ErrResourceCleanup, Resource: resource, Message: errText}
}

// SpdmError wraps an SPDM attestation failure.
func SpdmError(err error) *StateHandlerError { return &StateHandlerError{Kind: ErrSpdm, Err: err} }

// InvalidHostMachineID reports a machine id of the wrong type at the
// caller's location.
func InvalidHostMachineID(err error) *StateHandlerError {
	return &StateHandlerError{Kind: ErrInvalidHostMachineID, Err: err, SourceRef: callerRef(1)}
}

// asHandlerError returns err as a *StateHandlerError. An error of another
// type is wrapped with wrap, which stands for the conversion Rust's `?`
// applies at that call site.
func asHandlerError(err error, wrap func(error) *StateHandlerError) *StateHandlerError {
	var she *StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return wrap(err)
}

// ExternalServiceError is a failed operation on an external service.
type ExternalServiceError struct {
	service     string
	operation   string
	details     string
	metricLabel string
	source      error
}

// NewExternalServiceError describes a failed operation.
func NewExternalServiceError(service, operation, details, metricLabel string) *ExternalServiceError {
	return &ExternalServiceError{service: service, operation: operation, details: details, metricLabel: metricLabel}
}

// NewExternalServiceErrorWithSource is NewExternalServiceError with a cause.
func NewExternalServiceErrorWithSource(service, operation, details, metricLabel string, source error) *ExternalServiceError {
	return &ExternalServiceError{service: service, operation: operation, details: details, metricLabel: metricLabel, source: source}
}

func (e *ExternalServiceError) Service() string     { return e.service }
func (e *ExternalServiceError) Operation() string   { return e.operation }
func (e *ExternalServiceError) MetricLabel() string { return e.metricLabel }
func (e *ExternalServiceError) Unwrap() error       { return e.source }

func (e *ExternalServiceError) Error() string {
	if e.operation == "" {
		return fmt.Sprintf("Failed %s operation. Details: %s.", e.service, e.details)
	}
	return fmt.Sprintf("Failed %s operation: %s. Details: %s.", e.service, e.operation, e.details)
}

// CheckApplied requires a conditional write to have applied before a
// handler continues. For a rejected write it returns IterationInvalidated
// with the caller's location; return that error unchanged. The processor
// then discards the iteration's uncommitted writes and queues another pass
// to read fresh state. It does not retry the write or undo external
// effects.
func CheckApplied(applied bool) error {
	if applied {
		return nil
	}
	return &StateHandlerError{Kind: ErrIterationInvalidated, SourceRef: callerRef(1)}
}

// WriteOp is one deferred database write.
type WriteOp func(ctx context.Context, tx *sql.Tx) error

// DBWriteBatch lets a handler queue write operations until the end of
// processing, so it does not hold a database connection across long-running
// work. If the handler returns an error the writes are discarded. If it
// succeeds they are all applied, in order, in the transaction the outcome
// is committed in.
type DBWriteBatch struct {
	writes []WriteOp
}

// Push queues op.
func (b *DBWriteBatch) Push(op WriteOp) { b.writes = append(b.writes, op) }

// Len returns how many writes are queued.
func (b *DBWriteBatch) Len() int { return len(b.writes) }

// ApplyAll runs the queued writes in order and stops at the first error.
func (b *DBWriteBatch) ApplyAll(ctx context.Context, tx *sql.Tx) error {
	writes := b.writes
	b.writes = nil
	for _, w := range writes {
		if err := w(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// StateHandlerContext is the context passed to a StateHandler.
type StateHandlerContext[SV, OM any] struct {
	// Deadline is the original queue-claim deadline. It covers snapshot
	// loading, handler work and final persistence. The context passed to
	// the handler ends at this deadline.
	Deadline time.Time
	// Services are the services available to the handler. Each handler
	// invocation gets its own copy of the configured value.
	Services *SV
	// Metrics are the metrics produced by acting on this object.
	Metrics *OM
	// PendingDBWrites are applied in the outcome's transaction if the
	// handler succeeds.
	PendingDBWrites *DBWriteBatch
}

// StateHandler decides the next step in an object's lifecycle. It gets the
// full object state as loaded from the database and returns an outcome or
// an error.
//
// ctx ends at the object handling deadline; a handler must stop when it
// does. Core aborts a handler at the deadline; Go cannot, so a handler that
// ignores ctx keeps running after the processor has recorded a timeout.
// Transactions a handler opens must be begun with ctx so they are rolled
// back at the deadline.
//
// An error that is not a *StateHandlerError is recorded as GenericError.
type StateHandler[ID ObjectID, S, CS, SV, OM any] interface {
	HandleObjectState(ctx context.Context, objectID ID, state *S, controllerState CS, hctx *StateHandlerContext[SV, OM]) (StateHandlerOutcome[CS], error)
}

// NoopStateHandler is a StateHandler that does nothing.
type NoopStateHandler[ID ObjectID, S, CS, SV, OM any] struct{}

func (NoopStateHandler[ID, S, CS, SV, OM]) HandleObjectState(context.Context, ID, *S, CS, *StateHandlerContext[SV, OM]) (StateHandlerOutcome[CS], error) {
	return DoNothing[CS](), nil
}

// persistentOutcome converts a handler result into what is stored in the
// database (Core: FromStateHandlerResult). It must not be called for a
// Deleted outcome.
func persistentOutcome[CS any](outcome *StateHandlerOutcome[CS], err *StateHandlerError) PersistentStateHandlerOutcome {
	if err != nil {
		// Core does not record where errors are generated.
		return PersistentStateHandlerOutcome{Outcome: OutcomeError, Err: err.Error()}
	}
	ref := &PersistentSourceReference{File: outcome.SourceRef.File, Line: outcome.SourceRef.Line}
	switch outcome.Kind {
	case KindWait:
		return PersistentStateHandlerOutcome{Outcome: OutcomeWait, Reason: outcome.Reason, SourceRef: ref}
	case KindTransition:
		return PersistentStateHandlerOutcome{Outcome: OutcomeTransition, SourceRef: ref}
	case KindDoNothing:
		return PersistentStateHandlerOutcome{Outcome: OutcomeDoNothing, SourceRef: ref}
	default:
		panic("statecontroller: a Deleted outcome is never persisted")
	}
}
