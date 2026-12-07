package rackcontroller

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Table and span names of RackStateControllerIO (io.rs:44-46).
const (
	IterationIDTableName   = "rack_controller_iteration_ids"
	QueuedObjectsTableName = "rack_controller_queued_objects"
	LogSpanControllerName  = "rack_controller"
)

// IO is RackStateControllerIO (io.rs:34): the state controller IO
// implementation for racks.
type IO struct {
	statecontroller.IODefaults[State]
}

var _ statecontroller.IO[ID, Rack, State] = (*IO)(nil)

func (*IO) IterationIDTableName() string   { return IterationIDTableName }
func (*IO) QueuedObjectsTableName() string { return QueuedObjectsTableName }
func (*IO) LogSpanControllerName() string  { return LogSpanControllerName }

// ParseObjectID is RackId::from_str: any text is a rack id.
func (*IO) ParseObjectID(s string) (ID, error) { return ID(s), nil }

// ListObjects is list_objects (io.rs:48): the ids of the racks that are not
// marked deleted.
func (*IO) ListObjects(ctx context.Context, pool *sql.DB) ([]ID, error) {
	return FindIDs(ctx, pool)
}

// LoadObjectState is load_object_state (io.rs:58). A rack that does not
// exist is nil; more than one row is an error.
func (*IO) LoadObjectState(ctx context.Context, pool *sql.DB, objectID ID) (*Rack, error) {
	racks, err := FindByID(ctx, pool, objectID)
	if err != nil {
		return nil, err
	}
	switch len(racks) {
	case 0:
		return nil, nil
	case 1:
		return racks[0], nil
	}
	return nil, queryErr("Rack::find()", fmt.Errorf("searching for rack %s returned multiple results", objectID))
}

// LoadControllerState is load_controller_state (io.rs:78).
func (*IO) LoadControllerState(_ context.Context, _ ID, state *Rack) (configversion.Versioned[State], error) {
	return state.ControllerState, nil
}

// PersistControllerState is persist_controller_state (io.rs:87).
func (*IO) PersistControllerState(ctx context.Context, tx *sql.Tx, objectID ID, oldVersion, newVersion configversion.ConfigVersion, newState State) (bool, error) {
	return TryUpdateControllerState(ctx, tx, objectID, oldVersion, newVersion, newState)
}

// PersistStateHistory is persist_state_history (io.rs:104):
// db::state_history::persist on rack_state_history.
func (*IO) PersistStateHistory(ctx context.Context, tx *sql.Tx, objectID ID, newVersion configversion.ConfigVersion, newState State) error {
	_, err := statecontroller.PersistStateHistoryRecord(ctx, tx, statecontroller.RackStateHistory, objectID.String(), newState, newVersion)
	return err
}

// PersistOutcome is persist_outcome (io.rs:121).
func (*IO) PersistOutcome(ctx context.Context, tx *sql.Tx, objectID ID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	return UpdateControllerStateOutcome(ctx, tx, objectID, outcome)
}

// MetricStateNames is metric_state_names (io.rs:130).
func (*IO) MetricStateNames(state State) (string, string) {
	switch s := state.(type) {
	case StateCreated:
		return "created", ""
	case StateDiscovering:
		return "discovering", ""
	case StateValidating:
		switch s.ValidatingState.Kind {
		case ValidationPending:
			return "validation", "pending"
		case ValidationInProgress:
			return "validation", "in_progress"
		case ValidationPartial:
			return "validation", "partial"
		case ValidationFailedPartial:
			return "validation", "failed_partial"
		case ValidationValidated:
			return "validation", "validated"
		}
		return "validation", "failed"
	case StateReady:
		return "ready", ""
	case StateMaintenance:
		switch s.MaintenanceState.Kind {
		case MaintenanceFirmwareUpgrade:
			return "maintenance", "firmware_upgrade"
		case MaintenanceNVOSUpdate:
			return "maintenance", "nvos_update"
		case MaintenanceConfigureNmxCluster:
			return "maintenance", "configure_nmx_cluster"
		case MaintenancePowerSequence:
			return "maintenance", "power_sequence"
		}
		return "maintenance", "completed"
	case StateError:
		return "error", ""
	}
	return "deleting", ""
}

// ManualInterventionReason is manual_intervention_reason (io.rs:164).
func (*IO) ManualInterventionReason(state State) (string, bool) {
	if _, ok := state.(StateError); ok {
		return "error", true
	}
	return "", false
}

// StateSLA is state_sla (io.rs:160): racks have no SLA.
func (*IO) StateSLA(configversion.Versioned[State], *Rack) statecontroller.StateSLA {
	return statecontroller.NoSLA()
}
