package powershelfcontroller

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// clearReprovisioningInTxn opens a transaction and clears
// power_shelf_reprovisioning_requested in it (the block ready.rs and
// reprovisioning.rs repeat before returning an outcome `.with_txn(txn)`).
func clearReprovisioningInTxn(ctx context.Context, id explorermodel.PowerShelfID, hctx *HandlerContext) (*sql.Tx, error) {
	tx, err := hctx.Services.begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := ClearReprovisioningRequested(ctx, tx, id); err != nil {
		rollback(tx)
		return nil, dbErr(err)
	}
	return tx, nil
}

// handleReady is handle_ready (ready.rs:48). In order: a shelf marked for
// deletion goes to Deleting; a decommission request starts Decommissioning;
// a maintenance request goes to Maintenance; a rack reprovisioning request
// is cleared, rejected or entered; a lagging or force-requested PMC
// credential enters RotatingBmc; otherwise the power state is polled and
// the shelf idles.
func handleReady(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	if state.IsMarkedAsDeleted() {
		return statecontroller.Transition(Deleting()), nil
	}

	if state.DecommissionRequested {
		tx, err := hctx.Services.begin(ctx)
		if err != nil {
			return Outcome{}, err
		}
		if err := ClearDecommissionRequested(ctx, tx, id); err != nil {
			rollback(tx)
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition(Decommissioning(DecommissioningSuppressingSiteExplorer)).WithTxn(tx), nil
	}

	if req := state.MaintenanceRequested; req != nil {
		slog.Info("PowerShelf maintenance requested; transitioning to Maintenance",
			"operation", req.Operation, "initiator", req.Initiator)
		request := *req
		return statecontroller.Transition(Maintenance(req.Operation, &request)), nil
	}

	if req := state.ReprovisioningRequested; req != nil {
		if !hctx.Services.RackFirmwareReprovisioningEnabled {
			slog.Info("Rack reprovision request ignored; rack_firmware_reprovisioning_enabled is false",
				"power_shelf_id", id.String(), "initiator", req.Initiator)
			tx, err := clearReprovisioningInTxn(ctx, id, hctx)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.DoNothing[ControllerState]().WithTxn(tx), nil
		}

		if !strings.HasPrefix(req.Initiator, "rack-") {
			slog.Warn("Unknown initiator for power shelf reprovisioning request", "initiator", req.Initiator)
			cause := fmt.Sprintf("unknown initiator for power shelf reprovisioning request: %s", req.Initiator)
			tx, err := clearReprovisioningInTxn(ctx, id, hctx)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition(ErrorState(cause)).WithTxn(tx), nil
		}

		reprovisioningState, ok := firstReprovisioningState(req)
		if !ok {
			slog.Warn("Rack reprovision request has no power-shelf-relevant activities; clearing request",
				"power_shelf_id", id.String(), "initiator", req.Initiator)
			tx, err := clearReprovisioningInTxn(ctx, id, hctx)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.DoNothing[ControllerState]().WithTxn(tx), nil
		}

		slog.Info("Rack-level reprovisioning requested — entering ReProvisioning", "reprovisioning_state", reprovisioningState)
		return statecontroller.Transition(ReProvisioning(reprovisioningState)), nil
	}

	// Lowest precedence: only converge the PMC credential once the power
	// shelf is otherwise idle in Ready, so rotation never contends with
	// maintenance or reprovisioning.
	enter, err := shouldEnterBmcRotation(ctx, hctx.Services, state)
	if err != nil {
		return Outcome{}, err
	}
	if enter {
		return statecontroller.Transition(RotatingBmc(0)), nil
	}

	tx := pollPowerState(ctx, id, state, hctx)

	return statecontroller.DoNothing[ControllerState]().WithTxnOpt(tx), nil
}

// pollPowerState is poll_power_state (ready.rs:189): a best-effort
// observation of the shelf's power state through the component manager. On
// a successful response the observed state is written to
// power_shelves.status in the returned transaction, which the caller
// attaches to the Ready outcome. Every failure leaves the shelf in Ready
// and returns nil.
func pollPowerState(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext) *sql.Tx {
	componentManager := hctx.Services.ComponentManager
	if componentManager == nil {
		slog.Debug("PowerShelf Ready: skipping power state poll; component manager not configured", "power_shelf_id", id.String())
		return nil
	}

	if state.RackID == nil {
		slog.Debug("PowerShelf Ready: skipping power state poll; power shelf has no rack association", "power_shelf_id", id.String())
		return nil
	}
	rackID := *state.RackID

	endpoint, cause := buildPowerShelfEndpoint(ctx, id, state, hctx.Services.Credentials)
	if cause != "" {
		slog.Debug("PowerShelf Ready: skipping power state poll; unable to build endpoint",
			"power_shelf_id", id.String(), "rack_id", rackID, "cause", cause)
		return nil
	}

	backend := componentManager.PowerShelf()
	results, err := backend.GetPowerState(ctx, []PowerShelfEndpoint{endpoint})
	if err != nil {
		slog.Warn("Power shelf get power state transport error",
			"power_shelf_id", id.String(), "rack_id", rackID, "backend", backend.Name(), "error", err)
		return nil
	}

	// interpret_power_state_poll (component_common.rs:129): only the first
	// entry is read.
	switch {
	case len(results) == 0:
		slog.Debug("Power shelf get power state returned no result", "power_shelf_id", id.String(), "backend", backend.Name())
		return nil
	case results[0].Err != nil:
		slog.Warn("Power shelf get power state returned an error result",
			"power_shelf_id", id.String(), "rack_id", rackID, "backend", backend.Name(), "error", *results[0].Err)
		return nil
	case results[0].PowerState == nil:
		slog.Debug("Power shelf get power state did not return a power state", "power_shelf_id", id.String(), "backend", backend.Name())
		return nil
	}
	var observed string
	switch *results[0].PowerState {
	case PowerStateOff:
		observed = "off"
	case PowerStateOn:
		observed = "on"
	case PowerStatePoweringOff:
		observed = "poweringoff"
	case PowerStatePoweringOn:
		observed = "poweringon"
	case PowerStatePaused:
		observed = "paused"
	case PowerStateReset:
		observed = "reset"
	default:
		observed = "unknown"
	}
	slog.Info("Power shelf get power state succeeded",
		"power_shelf_id", id.String(), "rack_id", rackID, "backend", backend.Name(), "power_state", observed)
	return persistObservedPowerState(ctx, id, state, hctx, observed)
}

// persistObservedPowerState is persist_observed_power_state (ready.rs:303):
// stamp the observed power state into state.Status and persist it with
// power_shelf::update. Best-effort: if the write fails the in-memory state
// is restored and nil is returned.
func persistObservedPowerState(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext, observed string) *sql.Tx {
	if state.Status != nil && state.Status.PowerState == observed {
		slog.Debug("PowerShelf status power_state unchanged; skipping DB write", "power_shelf_id", id.String(), "power_state", observed)
		return nil
	}

	var newStatus PowerShelfStatus
	if existing := state.Status; existing != nil {
		newStatus = PowerShelfStatus{ShelfName: existing.ShelfName, PowerState: observed, HealthStatus: existing.HealthStatus}
	} else {
		newStatus = PowerShelfStatus{ShelfName: state.Config.Name, PowerState: observed, HealthStatus: ""}
	}

	previous := state.Status
	state.Status = &newStatus

	tx, err := hctx.Services.DB.BeginTx(ctx, nil)
	if err != nil {
		state.Status = previous
		slog.Warn("PowerShelf Ready: failed to begin txn while persisting observed power state", "power_shelf_id", id.String(), "error", err)
		return nil
	}

	if err := Update(ctx, tx, state); err != nil {
		rollback(tx)
		state.Status = previous
		slog.Warn("PowerShelf Ready: failed to persist observed power state to DB", "power_shelf_id", id.String(), "error", err)
		return nil
	}

	slog.Info("PowerShelf Ready: persisted observed power state", "power_shelf_id", id.String(), "power_state", observed)

	return tx
}
