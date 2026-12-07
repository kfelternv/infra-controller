package machinecontroller

import (
	"context"
	"database/sql"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Table and span names of MachineStateControllerIO (io.rs:59-62).
const (
	IterationIDTableName   = "machine_state_controller_iteration_ids"
	QueuedObjectsTableName = "machine_state_controller_queued_objects"
	LogSpanControllerName  = "machine_state_controller"
)

// IO is MachineStateControllerIO (io.rs:48): the state controller IO
// implementation for machines.
type IO struct {
	statecontroller.IODefaults[State]
	HostHealth machinemodel.HostHealthConfig
	SLAConfig  machinemodel.MachineSlaConfig
}

var _ statecontroller.IO[machinemodel.HostMachineID, Snapshot, State] = (*IO)(nil)

func (*IO) IterationIDTableName() string   { return IterationIDTableName }
func (*IO) QueuedObjectsTableName() string { return QueuedObjectsTableName }
func (*IO) LogSpanControllerName() string  { return LogSpanControllerName }

// ParseObjectID is HostMachineId::from_str.
func (*IO) ParseObjectID(s string) (machinemodel.HostMachineID, error) {
	return machinemodel.ParseHostMachineID(s)
}

// ListObjects is list_objects (io.rs:64): db::managed_host::load_host_ids.
func (*IO) ListObjects(ctx context.Context, pool *sql.DB) ([]machinemodel.HostMachineID, error) {
	return machinedb.LoadHostIDs(ctx, pool)
}

// LoadObjectState is load_object_state (io.rs:69): the managed host
// snapshot without history, with instance data, and with the aggregate
// health derived from the host health config.
//
// Not ported: the DPA interface snapshots Core attaches afterwards
// (db::dpa_interface::find_by_machine_id). No ported state reads them.
func (io *IO) LoadObjectState(ctx context.Context, pool *sql.DB, objectID machinemodel.HostMachineID) (*Snapshot, error) {
	return loadSnapshot(ctx, pool, objectID, io.HostHealth)
}

// LoadControllerState is load_controller_state (io.rs:100).
func (*IO) LoadControllerState(_ context.Context, _ machinemodel.HostMachineID, state *Snapshot) (configversion.Versioned[State], error) {
	current := state.HostSnapshot.State
	return configversion.NewVersioned(current.Value, current.Version), nil
}

// PersistControllerState is persist_controller_state (io.rs:110):
// db::machine::try_update_controller_state, which also writes the history
// row and advances the DPU rows.
func (*IO) PersistControllerState(ctx context.Context, tx *sql.Tx, objectID machinemodel.HostMachineID, oldVersion, newVersion configversion.ConfigVersion, newState State) (bool, error) {
	return machinedb.TryUpdateControllerState(ctx, tx, objectID, oldVersion, newVersion, newState)
}

// PersistStateHistory is a no-op as in Core (io.rs:129): the history row is
// written by try_update_controller_state before each machine is updated,
// matching the lock order of `advance`.
func (*IO) PersistStateHistory(context.Context, *sql.Tx, machinemodel.HostMachineID, configversion.ConfigVersion, State) error {
	return nil
}

// PersistOutcome is persist_outcome (io.rs:139).
func (*IO) PersistOutcome(ctx context.Context, tx *sql.Tx, objectID machinemodel.HostMachineID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	return machinedb.UpdateControllerStateOutcome(ctx, tx, objectID.MachineID, outcome)
}

// MetricStateNames is metric_state_names (io.rs:148).
func (*IO) MetricStateNames(state State) (string, string) {
	return machinemodel.MetricStateNames(state)
}

// ManualInterventionReason is manual_intervention_reason.
func (*IO) ManualInterventionReason(state State) (string, bool) {
	return machinemodel.ManualInterventionReason(state)
}

// StateSLA is state_sla.
func (io *IO) StateSLA(state configversion.Versioned[State], objectState *Snapshot) statecontroller.StateSLA {
	return machinemodel.StateSLA(state.Value, state.Version, objectState.AggregateHealth, io.SLAConfig, time.Now())
}
