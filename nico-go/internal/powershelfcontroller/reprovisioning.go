package powershelfcontroller

import (
	"context"
	"log/slog"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// rackStateErrorTag is the `state` tag of RackState::Error
// (`#[serde(tag = "state", rename_all = "snake_case")]`).
const rackStateErrorTag = "error"

// isRackLevelReprovisioning is is_rack_level_reprovisioning
// (reprovisioning.rs:34).
func isRackLevelReprovisioning(state *PowerShelf) bool {
	req := state.ReprovisioningRequested
	return req != nil && strings.HasPrefix(req.Initiator, "rack-")
}

// shouldRun is should_run (reprovisioning.rs:41).
func shouldRun(activities []MaintenanceActivity, activity MaintenanceActivity) bool {
	if len(activities) == 0 {
		return true
	}
	for _, a := range activities {
		if a.SameKind(activity) {
			return true
		}
	}
	return false
}

// firmwareUpgradeRequested is firmware_upgrade_requested
// (reprovisioning.rs:45).
func firmwareUpgradeRequested(activities []MaintenanceActivity) bool {
	return shouldRun(activities, MaintenanceActivity{Kind: ActivityFirmwareUpgrade})
}

// firstReprovisioningState is first_reprovisioning_state
// (reprovisioning.rs:59): the first ReProvisioning sub-state to enter from
// Ready. Empty activities means all phases. ok is false when the activities
// have no power-shelf-relevant wait phase.
func firstReprovisioningState(request *ReprovisionRequest) (ReProvisioningState, bool) {
	if firmwareUpgradeRequested(request.Activities) {
		return ReProvisioningWaitingForRackFirmwareUpgrade, true
	}
	return "", false
}

// rackFailedAbortOutcome is rack_failed_abort_outcome (reprovisioning.rs:70):
// if the parent rack is in RackState::Error, clear
// power_shelf_reprovisioning_requested and short-circuit to Ready. nil
// means no abort.
func rackFailedAbortOutcome(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext) (*Outcome, error) {
	if !isRackLevelReprovisioning(state) {
		return nil, nil
	}

	if state.RackID == nil {
		return nil, nil
	}
	rackID := *state.RackID

	tag, found, err := RackControllerStateTag(ctx, hctx.Services.DB, rackID)
	if err != nil {
		return nil, dbErr(err)
	}
	if !found {
		return nil, nil
	}
	if tag != rackStateErrorTag {
		return nil, nil
	}

	slog.Info("Rack is in Error; aborting power shelf ReProvisioning and returning to Ready",
		"power_shelf_id", id.String(), "rack_id", rackID)

	tx, err := clearReprovisioningInTxn(ctx, id, hctx)
	if err != nil {
		return nil, err
	}
	outcome := statecontroller.Transition(Ready()).WithTxn(tx)
	return &outcome, nil
}

// handleReprovisioning is handle_reprovisioning (reprovisioning.rs:115).
func handleReprovisioning(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	controllerState := state.ControllerState.Value
	if controllerState.State != StateReProvisioning {
		panic("handle_reprovisioning called with non-ReProvisioning state")
	}

	outcome, err := rackFailedAbortOutcome(ctx, id, state, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if outcome != nil {
		return *outcome, nil
	}

	// ReProvisioningState::WaitingForRackFirmwareUpgrade is the only
	// sub-state.
	request := state.ReprovisioningRequested
	if request == nil {
		// Core: `.expect("WaitingForRackFirmwareUpgrade requires a rack
		// reprovision request")`, a panic inside the handler task. Reported
		// here as an error with the same text.
		return Outcome{}, statecontroller.InvalidState("WaitingForRackFirmwareUpgrade requires a rack reprovision request")
	}
	requestedAt := request.RequestedAt
	status := state.FirmwareUpgradeStatus
	if status == nil {
		return statecontroller.Wait[ControllerState]("waiting for power shelf firmware upgrade status"), nil
	}
	if !status.IsCurrentFor(requestedAt) {
		return statecontroller.Wait[ControllerState]("waiting for current rack firmware cycle"), nil
	}
	if !status.IsTerminal() {
		return statecontroller.Wait[ControllerState]("waiting for power shelf firmware completion"), nil
	}

	switch status.Status.State {
	case FirmwareUpgradeCompleted:
		tx, err := clearReprovisioningInTxn(ctx, id, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition(Ready()).WithTxn(tx), nil
	case FirmwareUpgradeFailed:
		tx, err := clearReprovisioningInTxn(ctx, id, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition(ErrorState(status.Status.Cause)).WithTxn(tx), nil
	default:
		return statecontroller.Wait[ControllerState]("waiting for power shelf firmware completion"), nil
	}
}
