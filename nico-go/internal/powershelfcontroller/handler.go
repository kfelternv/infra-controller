package powershelfcontroller

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Handler is PowerShelfStateHandler (handler.rs:44): the state handler for
// power shelves.
type Handler struct{}

var _ statecontroller.StateHandler[explorermodel.PowerShelfID, PowerShelf, ControllerState, Services, ObjectMetrics] = (*Handler)(nil)

// handlerErr turns an error into the *StateHandlerError the processor
// records; a plain error is a GenericError, as in the framework.
func handlerErr(err error) error {
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.GenericError(err)
}

// rollback ends a transaction the handler opened and will not hand to the
// processor (Rust drops the transaction, which rolls it back).
func rollback(tx *sql.Tx) {
	if tx != nil {
		_ = tx.Rollback()
	}
}

// HandleObjectState is `impl StateHandler for PowerShelfStateHandler`
// (handler.rs:131).
func (h *Handler) HandleObjectState(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, _ ControllerState, hctx *HandlerContext) (Outcome, error) {
	aggregateHealth := DeriveAggregateHealth(state.HealthReports, time.Now())
	// record_metrics (handler.rs:47) is not ported: the health gauges and
	// the per-object health classification metric.
	h.recordHealthHistory(state, aggregateHealth, hctx)
	outcome, err := h.attemptStateTransition(ctx, id, state, hctx)
	if err != nil {
		return Outcome{}, handlerErr(err)
	}
	return outcome, nil
}

// recordHealthHistory is record_health_history (handler.rs:69) with
// PersistPowerShelfHealthHistory (write_ops.rs:27): it queues a snapshot of
// the aggregate health for the health history timeline. Unchanged
// observations are deduplicated in the database layer.
func (h *Handler) recordHealthHistory(state *PowerShelf, aggregateHealth machinemodel.HealthReport, hctx *HandlerContext) {
	id := state.ID
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		// health_history::persist on power_shelf_health_history.
		return dbErr(machinedb.PersistHealthHistory(ctx, tx, machinedb.HealthHistoryTablePowerShelf, id.String(), aggregateHealth, time.Now()))
	})
}

// attemptStateTransition is attempt_state_transition (handler.rs:82): it
// delegates to the handler of the shelf's controller state.
func (h *Handler) attemptStateTransition(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	controllerState := state.ControllerState.Value
	switch controllerState.State {
	case StateInitializing:
		return handleInitializing(id)
	case StateFetchingData:
		return handleFetchingData(id)
	case StateConfiguring:
		return handleConfiguring(id)
	case StateReady:
		return handleReady(ctx, id, state, hctx)
	case StateRotatingBmc:
		return handleRotatingBmc(ctx, id, state, controllerState.RetryCount, hctx)
	case StateMaintenance:
		return handleMaintenance(ctx, id, state, hctx)
	case StateReProvisioning:
		return handleReprovisioning(ctx, id, state, hctx)
	case StateDecommissioning:
		return handleDecommissioning(ctx, id, state, controllerState.DecommissioningState, hctx)
	case StateDeleting:
		return handleDeleting(ctx, id, hctx)
	case StateError:
		return handleError(id, state)
	default:
		// Not reachable: scanPowerShelf rejects an unknown state tag.
		return Outcome{}, statecontroller.InvalidState("unknown power shelf controller state " + string(controllerState.State))
	}
}

// handleInitializing is handle_initializing (initializing.rs:34). Core does
// no initialization work yet.
func handleInitializing(id explorermodel.PowerShelfID) (Outcome, error) {
	slog.Info("PowerShelf initializing; transitioning to FetchingData", "power_shelf_id", id.String())
	return statecontroller.Transition(FetchingData()), nil
}

// handleFetchingData is handle_fetching_data (fetching_data.rs:33). Core
// fetches nothing yet.
func handleFetchingData(id explorermodel.PowerShelfID) (Outcome, error) {
	slog.Info("Fetching PowerShelf data; transitioning to Configuring", "power_shelf_id", id.String())
	return statecontroller.Transition(Configuring()), nil
}

// handleConfiguring is handle_configuring (configuring.rs:33). Core
// configures nothing yet.
func handleConfiguring(id explorermodel.PowerShelfID) (Outcome, error) {
	slog.Info("Configuring PowerShelf; transitioning to Ready", "power_shelf_id", id.String())
	return statecontroller.Transition(Ready()), nil
}

// handleError is handle_error (error_state.rs:32). Deletion takes
// precedence over a pending maintenance request so a stale request cannot
// block deletion.
func handleError(id explorermodel.PowerShelfID, state *PowerShelf) (Outcome, error) {
	if state.IsMarkedAsDeleted() {
		slog.Info("PowerShelf in Error is marked for deletion; transitioning to Deleting", "power_shelf_id", id.String())
		return statecontroller.Transition(Deleting()), nil
	}

	if req := state.MaintenanceRequested; req != nil {
		slog.Info("PowerShelf maintenance requested from Error; transitioning to Maintenance",
			"operation", req.Operation, "initiator", req.Initiator)
		request := *req
		return statecontroller.Transition(Maintenance(req.Operation, &request)), nil
	}

	return statecontroller.DoNothing[ControllerState](), nil
}

// handleDeleting is handle_deleting (deleting.rs:34): it deletes the row.
func handleDeleting(ctx context.Context, id explorermodel.PowerShelfID, hctx *HandlerContext) (Outcome, error) {
	slog.Info("Deleting PowerShelf", "power_shelf_id", id.String())
	tx, err := hctx.Services.begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if err := FinalDelete(ctx, tx, id); err != nil {
		rollback(tx)
		return Outcome{}, dbErr(err)
	}
	return statecontroller.Deleted[ControllerState]().WithTxn(tx), nil
}
