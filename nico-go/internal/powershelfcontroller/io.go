package powershelfcontroller

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Table and span names of PowerShelfStateControllerIO (io.rs:50-53).
const (
	IterationIDTableName   = "power_shelf_controller_iteration_ids"
	QueuedObjectsTableName = "power_shelf_controller_queued_objects"
	LogSpanControllerName  = "power_shelf_controller"
)

// IO is PowerShelfStateControllerIO (io.rs:40): the state controller IO
// implementation for power shelves.
type IO struct {
	statecontroller.IODefaults[ControllerState]
}

var _ statecontroller.IO[explorermodel.PowerShelfID, PowerShelf, ControllerState] = (*IO)(nil)

func (*IO) IterationIDTableName() string   { return IterationIDTableName }
func (*IO) QueuedObjectsTableName() string { return QueuedObjectsTableName }
func (*IO) LogSpanControllerName() string  { return LogSpanControllerName }

// ParseObjectID is PowerShelfId::from_str.
func (*IO) ParseObjectID(s string) (explorermodel.PowerShelfID, error) {
	return explorermodel.ParsePowerShelfID(s)
}

// ListObjects is list_objects (io.rs:55): power_shelf::find_ids including
// shelves marked as deleted.
func (*IO) ListObjects(ctx context.Context, pool *sql.DB) ([]explorermodel.PowerShelfID, error) {
	return FindIDs(ctx, pool)
}

// LoadObjectState is load_object_state (io.rs:69).
func (*IO) LoadObjectState(ctx context.Context, pool *sql.DB, id explorermodel.PowerShelfID) (*PowerShelf, error) {
	shelves, err := FindByID(ctx, pool, id)
	if err != nil {
		return nil, err
	}
	if len(shelves) == 0 {
		return nil, nil
	}
	if len(shelves) != 1 {
		return nil, queryErr("PowerShelf::find()", fmt.Errorf("searching for PowerShelf %s returned multiple results", id))
	}
	return shelves[0], nil
}

// LoadControllerState is load_controller_state (io.rs:101).
func (*IO) LoadControllerState(_ context.Context, _ explorermodel.PowerShelfID, state *PowerShelf) (configversion.Versioned[ControllerState], error) {
	return state.ControllerState, nil
}

// PersistControllerState is persist_controller_state (io.rs:109).
func (*IO) PersistControllerState(ctx context.Context, tx *sql.Tx, id explorermodel.PowerShelfID, oldVersion, newVersion configversion.ConfigVersion, newState ControllerState) (bool, error) {
	return TryUpdateControllerState(ctx, tx, id, oldVersion, newVersion, newState)
}

// PersistStateHistory is persist_state_history (io.rs:127):
// state_history::persist on power_shelf_state_history.
func (*IO) PersistStateHistory(ctx context.Context, tx *sql.Tx, id explorermodel.PowerShelfID, newVersion configversion.ConfigVersion, newState ControllerState) error {
	_, err := statecontroller.PersistStateHistoryRecord(ctx, tx, statecontroller.PowerShelfStateHistory, id.String(), newState, newVersion)
	return err
}

// PersistOutcome is persist_outcome (io.rs:145).
func (*IO) PersistOutcome(ctx context.Context, tx *sql.Tx, id explorermodel.PowerShelfID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	return UpdateControllerStateOutcome(ctx, tx, id, outcome)
}

// MetricStateNames is metric_state_names (io.rs:154).
func (*IO) MetricStateNames(state ControllerState) (string, string) {
	return MetricStateNames(state)
}

// ManualInterventionReason is manual_intervention_reason (io.rs:210): the
// stored cause is free text, so the reason is a fixed token.
func (*IO) ManualInterventionReason(state ControllerState) (string, bool) {
	if state.State == StateError {
		return "error", true
	}
	return "", false
}

// StateSLA is state_sla (io.rs:215).
func (*IO) StateSLA(state configversion.Versioned[ControllerState], _ *PowerShelf) statecontroller.StateSLA {
	return StateSLA(state.Value, state.Version, time.Now())
}
