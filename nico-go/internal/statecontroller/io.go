package statecontroller

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// ObjectID uniquely identifies a controlled object. Its String form is what
// is stored in the queued objects table; IO.ParseObjectID reads it back.
type ObjectID interface {
	comparable
	fmt.Stringer
}

// IO defines on what objects a state controller acts and how it loads and
// stores their state (Core: the StateControllerIO trait). Core's associated
// constants and static functions are methods here.
type IO[ID ObjectID, S, CS any] interface {
	// IterationIDTableName is the table used to generate iteration ids
	// (Core: DB_ITERATION_ID_TABLE_NAME). It also names the work lock that
	// lets only one controller instance enqueue at a time.
	IterationIDTableName() string
	// QueuedObjectsTableName is the table objects are queued in (Core:
	// DB_QUEUED_OBJECTS_TABLE_NAME).
	QueuedObjectsTableName() string
	// LogSpanControllerName names the controller in logs (Core:
	// LOG_SPAN_CONTROLLER_NAME).
	LogSpanControllerName() string

	// ParseObjectID reads an id from its String form (Core: FromStr).
	ParseObjectID(s string) (ID, error)

	// ListObjects resolves the objects the controller should act upon.
	ListObjects(ctx context.Context, pool *sql.DB) ([]ID, error)
	// LoadObjectState loads an object snapshot. It returns nil, nil when
	// the object does not exist.
	LoadObjectState(ctx context.Context, pool *sql.DB, objectID ID) (*S, error)
	// LoadControllerState extracts the controller-owned state and its
	// version from the snapshot.
	LoadControllerState(ctx context.Context, objectID ID, state *S) (configversion.Versioned[CS], error)
	// PersistControllerState stores a state transition in tx. oldVersion is
	// the version the snapshot had (for the optimistic WHERE clause);
	// newVersion is the incremented version to store. It returns applied =
	// false when the object is gone, its version changed or a persistence
	// condition is unmet; the processor then rolls the iteration's writes
	// back and queues a fresh pass. Database failures are errors.
	PersistControllerState(ctx context.Context, tx *sql.Tx, objectID ID, oldVersion, newVersion configversion.ConfigVersion, newState CS) (applied bool, err error)
	// PersistStateHistory stores a history record for an applied
	// transition, in the same transaction. PersistStateHistoryRecord is the
	// helper for it.
	PersistStateHistory(ctx context.Context, tx *sql.Tx, objectID ID, newVersion configversion.ConfigVersion, newState CS) error
	// PersistOutcome saves the result of the most recent iteration.
	PersistOutcome(ctx context.Context, tx *sql.Tx, objectID ID, outcome PersistentStateHandlerOutcome) error

	// MetricStateNames returns the names used in metrics for a state: the
	// value of the `state` label, and of the `substate` label (may be "").
	MetricStateNames(state CS) (stateName, substateName string)
	// IsTerminalDeleted says the state represents completed deletion, so
	// per-object metric series are cleared even while the row remains.
	// Core's default is false.
	IsTerminalDeleted(state CS) bool
	// ManualInterventionReason returns a stable reason token when the state
	// itself signals that manual operator action is required. Core's
	// default is none.
	ManualInterventionReason(state CS) (reason string, required bool)
	// StateSLA says whether the object is in the state for longer than the
	// SLA allows, and the SLA.
	StateSLA(state configversion.Versioned[CS], objectState *S) StateSLA
}

// IODefaults supplies Core's default implementations of the optional IO
// methods. Embed it in an IO implementation.
type IODefaults[CS any] struct{}

func (IODefaults[CS]) IsTerminalDeleted(CS) bool                  { return false }
func (IODefaults[CS]) ManualInterventionReason(CS) (string, bool) { return "", false }
