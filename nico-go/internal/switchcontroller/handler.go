package switchcontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Handler is SwitchStateHandler (handler.rs:45).
type Handler struct{}

var _ statecontroller.StateHandler[ID, Switch, State, Services, ObjectMetrics] = (*Handler)(nil)

// notPorted is the error of a state or branch this port does not implement.
func notPorted(what string) *statecontroller.StateHandlerError {
	return statecontroller.GenericError(fmt.Errorf("not ported to nico-go: %s", what))
}

// generic is StateHandlerError::GenericError(eyre!(...)).
func generic(format string, args ...any) *statecontroller.StateHandlerError {
	return statecontroller.GenericError(fmt.Errorf(format, args...))
}

// dbErr is the `?` conversion of a DatabaseError to StateHandlerError.
func dbErr(err error) error {
	if err == nil {
		return nil
	}
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.DBError(err)
}

// beginTxn is `db_pool.txn_begin().map_err(StateHandlerError::from_transaction)`.
func beginTxn(ctx context.Context, hctx *HandlerContext) (*sql.Tx, error) {
	tx, err := hctx.Services.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, statecontroller.TransactionError(err)
	}
	return tx, nil
}

// HandleObjectState is handle_object_state (handler.rs:133).
//
// Not ported: record_metrics (the health metrics of metrics.rs and the
// per-object metrics registry).
func (h *Handler) HandleObjectState(ctx context.Context, id ID, state *Switch, _ State, hctx *HandlerContext) (Outcome, error) {
	aggregateHealth := DeriveAggregateHealth(state.HealthReports, time.Now())
	// record_health_history (handler.rs:70): PersistSwitchHealthHistory
	// (write_ops.rs:31), applied with the outcome.
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		return dbErr(machinedb.PersistHealthHistory(ctx, tx, machinedb.HealthHistoryTableSwitch, id.String(), aggregateHealth, time.Now()))
	})
	return h.attemptStateTransition(ctx, id, state, hctx)
}

// attemptStateTransition is attempt_state_transition (handler.rs:83).
func (h *Handler) attemptStateTransition(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	switch state.ControllerState.Value.Kind {
	case StateCreated:
		return handleCreated(id)
	case StateInitializing:
		return handleInitializing(ctx, id, state, hctx)
	case StateConfiguring:
		return handleConfiguring(ctx, id, state, hctx)
	case StateFetchInfo:
		return handleFetchInfo(ctx, id, state, hctx)
	case StateValidating:
		return handleValidating(id, state)
	case StateBomValidating:
		return handleBomValidating(state)
	case StateReProvisioning:
		return Outcome{}, notPorted("switch-controller reprovisioning.rs::handle_reprovisioning (waits on rack firmware / NVOS / NMX-C work the rack controller runs through RMS)")
	case StateMaintenance:
		return Outcome{}, notPorted("switch-controller maintenance.rs::handle_maintenance (power control and certificate reconfiguration through the component manager)")
	case StateReady:
		return handleReady(ctx, id, state, hctx)
	case StateDecommissioning:
		return Outcome{}, notPorted("switch-controller decommissioning.rs::handle_decommissioning (site explorer and DHCP suppression, NVOS and BMC factory reset)")
	case StateRotatingBmc:
		return Outcome{}, notPorted("switch-controller rotating_bmc.rs::handle_rotating_bmc (carbide_credential_rotation::rotate_bmc)")
	case StateDeleting:
		return handleDeleting(ctx, id, hctx)
	case StateError:
		return handleError(id, state)
	}
	return Outcome{}, generic("unknown switch controller state %q", state.ControllerState.Value.Kind)
}

// handleCreated is created.rs::handle_created.
func handleCreated(id ID) (Outcome, error) {
	slog.Info("Switch created, transitioning to Initializing", "switch_id", id.String())
	return statecontroller.Transition(initializingState()), nil
}

// handleValidating is validating.rs::handle_validating.
func handleValidating(id ID, state *Switch) (Outcome, error) {
	slog.Info("Validating switch", "switch_id", id.String())
	// The only ValidatingState is ValidationComplete.
	_ = state
	slog.Info("Validating Switch: ValidationComplete")
	return statecontroller.Transition(State{Kind: StateBomValidating, BomValidating: BomValidatingBomValidationComplete}), nil
}

// handleBomValidating is bom_validating.rs::handle_bom_validating.
func handleBomValidating(state *Switch) (Outcome, error) {
	_ = state
	slog.Info("BOM Validating Switch: BomValidationComplete, moving to Ready")
	return statecontroller.Transition(State{Kind: StateReady}), nil
}

// handleDeleting is deleting.rs::handle_deleting.
func handleDeleting(ctx context.Context, id ID, hctx *HandlerContext) (Outcome, error) {
	slog.Info("Deleting switch", "switch_id", id.String())
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if err := finalDelete(ctx, tx, id); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	return statecontroller.Deleted[State]().WithTxn(tx), nil
}

// handleError is error_state.rs::handle_error.
func handleError(id ID, state *Switch) (Outcome, error) {
	slog.Info("Switch is in error state", "switch_id", id.String())
	if state.IsMarkedAsDeleted() {
		return statecontroller.Transition(State{Kind: StateDeleting}), nil
	}
	if req := state.MaintenanceRequested; req != nil {
		slog.Info("Switch maintenance requested from Error; transitioning to Maintenance",
			"operation", req.Operation.Operation, "initiator", req.Initiator)
		return statecontroller.Transition(maintenanceForRequest(*req)), nil
	}
	return statecontroller.DoNothing[State](), nil
}
