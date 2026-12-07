package rackcontroller

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleCreated is handle_created (created.rs:31): wait until the rack has
// as many switches as its profile says.
func handleCreated(id ID, capabilities *RackCapabilitiesSet, counts rackComponentCounts) (Outcome, error) {
	if capabilities == nil {
		return statecontroller.Wait[State]("no or unknown rack_profile_id"), nil
	}

	if counts.switches < capabilities.Switch.Count {
		return statecontroller.Wait[State](fmt.Sprintf("waiting for switches: switch=%d/%d",
			counts.switches, capabilities.Switch.Count)), nil
	}

	slog.Info("Rack has enough switches. Transitioning to Discovering.",
		"rack_id", id,
		"compute_count", counts.compute,
		"switch_count", counts.switches,
		"power_shelf_count", counts.powerShelf)
	return statecontroller.Transition[State](StateDiscovering{}), nil
}

// componentReadyState is COMPONENT_READY_STATE (discovering.rs:33).
const componentReadyState = "ready"

// handleDiscovering is handle_discovering (discovering.rs:37): wait until
// the profile's number of switches is in the switch state "ready", then mark
// the ingestion cycle and enter maintenance in one transaction.
func handleDiscovering(ctx context.Context, id ID, state *Rack, rackProfileID *string, hctx *HandlerContext) (Outcome, error) {
	capabilities := resolveCapabilities(id, rackProfileID, hctx)
	if capabilities == nil {
		return statecontroller.Wait[State]("no or unknown rack_profile_id"), nil
	}

	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}

	ready := componentReadyState
	readyIDs, err := findSwitchIDs(ctx, tx, componentSearchFilter{rackID: &id, controllerState: &ready})
	if err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	readySwitches := uint32(len(readyIDs))
	if readySwitches < capabilities.Switch.Count {
		return statecontroller.Wait[State](fmt.Sprintf("waiting for switches ready: switch=%d/%d",
			readySwitches, capabilities.Switch.Count)).WithTxn(tx), nil
	}

	slog.Info("Rack has enough ready switches, transitioning to Maintenance", "rack_id", id)
	// A new ingestion cycle must not reconcile against a previous cycle's job.
	state.FirmwareUpgradeJob = nil
	if err := clearFirmwareUpgradeJob(ctx, tx, id); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	state.Config.IngestionInProgress = true
	if _, err := Update(ctx, tx, id, state.Config); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	return statecontroller.Transition[State](StateMaintenance{MaintenanceState: MaintenanceState{
		Kind:            MaintenanceFirmwareUpgrade,
		FirmwareUpgrade: FirmwareUpgradeStart,
	}}).WithTxn(tx), nil
}

// handleDeleting is handle_deleting (deleting.rs:22).
func handleDeleting() (Outcome, error) {
	return statecontroller.Wait[State]("rack is being deleted"), nil
}

// activitiesDescription is the activities_desc of handle_ready (ready.rs:93)
// and handle_error (error_state.rs:39).
func activitiesDescription(scope *MaintenanceScope) string {
	if len(scope.Activities) == 0 {
		return "all non-power activities"
	}
	names := make([]string, len(scope.Activities))
	for i, activity := range scope.Activities {
		names[i] = activity.String()
	}
	return strings.Join(names, ", ")
}

// handleReady is handle_ready (ready.rs:47).
func handleReady(ctx context.Context, id ID, state *Rack, config *RackConfig, hctx *HandlerContext) (Outcome, error) {
	if config.TopologyChanged {
		slog.Info("Rack topology changed, transitioning from Ready to Discovering", "rack_id", id)
		state.Config.TopologyChanged = false
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if _, err := Update(ctx, tx, id, state.Config); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition[State](StateDiscovering{}).WithTxn(tx), nil
	}

	if config.ReprovisionRequested {
		slog.Info("Rack reprovision requested, transitioning from Ready to Maintenance", "rack_id", id)
		state.Config.ReprovisionRequested = false
		state.Config.IngestionInProgress = false
		state.Config.MaintenanceRequested = nil
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if _, err := Update(ctx, tx, id, state.Config); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition[State](StateMaintenance{MaintenanceState: MaintenanceState{
			Kind:            MaintenanceFirmwareUpgrade,
			FirmwareUpgrade: FirmwareUpgradeStart,
		}}).WithTxn(tx), nil
	}

	if scope := config.MaintenanceRequested; scope != nil {
		description := activitiesDescription(scope)
		if scope.isFullRack() {
			slog.Info("Rack on-demand maintenance requested (full rack, activities), transitioning to Maintenance",
				"rack_id", id, "activity_description", description)
		} else {
			slog.Info("Rack on-demand maintenance requested (partial: machines, switches, power shelves, activities), transitioning to Maintenance",
				"rack_id", id,
				"requested_machine_count", len(scope.MachineIDs),
				"requested_switch_count", len(scope.SwitchIDs),
				"requested_power_shelf_count", len(scope.PowerShelfIDs),
				"activity_description", description)
		}
		// Leave maintenance_requested set; the maintenance handler reads the
		// scope to decide which activities to run and clears it on Completed.
		return statecontroller.Transition[State](StateMaintenance{MaintenanceState: firstMaintenanceState(scope)}), nil
	}

	cause, err := detectComponentFailure(ctx, id, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if cause != nil {
		slog.Warn("Rack transitioning from Ready to Error", "rack_id", id, "cause", *cause)
		return statecontroller.Transition[State](StateError{Cause: *cause, RecoveryPolicy: RecoveryComponentsReady}), nil
	}

	return statecontroller.Wait[State]("rack is ready, no maintenance requested"), nil
}

// Component states of ready.rs:44-45.
const (
	componentErrorState = "error"
	machineFailedState  = "failed"
)

// detectComponentFailure is detect_component_failure (ready.rs:147): a cause
// text if any switch, power shelf or machine of the rack is in its terminal
// failure state, nil if none is.
//
// Core sorts the ids with the Ord of SwitchId, PowerShelfId and MachineId;
// here the ids are sorted as text.
func detectComponentFailure(ctx context.Context, rackID ID, hctx *HandlerContext) (*string, error) {
	pool := hctx.Services.DB
	errorState := componentErrorState
	failedSwitches, err := findSwitchIDs(ctx, pool, componentSearchFilter{rackID: &rackID, deleted: deletedExclude, controllerState: &errorState})
	if err != nil {
		return nil, dbErr(err)
	}
	failedPowerShelves, err := findPowerShelfIDs(ctx, pool, componentSearchFilter{rackID: &rackID, deleted: deletedExclude, controllerState: &errorState})
	if err != nil {
		return nil, dbErr(err)
	}
	rack, failedState := rackID.String(), machineFailedState
	failedMachineIDs, err := machinedb.FindMachineIDs(ctx, pool, machinedb.MachineSearchConfig{RackID: &rack, ControllerState: &failedState})
	if err != nil {
		return nil, dbErr(err)
	}
	if len(failedSwitches) == 0 && len(failedPowerShelves) == 0 && len(failedMachineIDs) == 0 {
		return nil, nil
	}
	failedMachines := make([]string, len(failedMachineIDs))
	for i, id := range failedMachineIDs {
		failedMachines[i] = id.String()
	}

	// Database lookup order is unspecified; keep unchanged failure sets stable.
	sort.Strings(failedSwitches)
	sort.Strings(failedPowerShelves)
	sort.Strings(failedMachines)

	cause := "component(s) reported terminal failure: "
	if len(failedSwitches) > 0 {
		cause += fmt.Sprintf("%d switch(es) in Error: [%s]", len(failedSwitches), strings.Join(failedSwitches, ", "))
	}
	if len(failedPowerShelves) > 0 {
		if len(failedSwitches) > 0 {
			cause += "; "
		}
		cause += fmt.Sprintf("%d power shelf/shelves in Error: [%s]", len(failedPowerShelves), strings.Join(failedPowerShelves, ", "))
	}
	if len(failedMachines) > 0 {
		if len(failedSwitches) > 0 || len(failedPowerShelves) > 0 {
			cause += "; "
		}
		cause += fmt.Sprintf("%d machine(s) in Failed: [%s]", len(failedMachines), strings.Join(failedMachines, ", "))
	}
	return &cause, nil
}

// handleError is handle_error (error_state.rs:32).
func handleError(ctx context.Context, id ID, _ *Rack, config *RackConfig, cause string, recoveryPolicy ErrorRecoveryPolicy, hctx *HandlerContext) (Outcome, error) {
	if scope := config.MaintenanceRequested; scope != nil {
		description := activitiesDescription(scope)
		if scope.isFullRack() {
			slog.Info("Rack on-demand maintenance requested from Error state (full rack, activities), transitioning to Maintenance",
				"rack_id", id, "activity_description", description)
		} else {
			slog.Info("Rack on-demand maintenance requested from Error state (partial: machines, switches, power shelves, activities), transitioning to Maintenance",
				"rack_id", id,
				"requested_machine_count", len(scope.MachineIDs),
				"requested_switch_count", len(scope.SwitchIDs),
				"requested_power_shelf_count", len(scope.PowerShelfIDs),
				"activity_description", description)
		}
		return statecontroller.Transition[State](StateMaintenance{MaintenanceState: firstMaintenanceState(scope)}), nil
	}

	if recoveryPolicy == RecoveryMaintenanceRequestRequired {
		return statecontroller.Wait[State](fmt.Sprintf("rack maintenance failed: %s", cause)), nil
	}

	currentCause, err := detectComponentFailure(ctx, id, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if currentCause == nil {
		slog.Info("No terminal component failure remains, transitioning rack from Error back to Ready", "rack_id", id)
		return statecontroller.Transition[State](StateReady{}), nil
	}

	if *currentCause != cause {
		return statecontroller.Transition[State](StateError{Cause: *currentCause, RecoveryPolicy: recoveryPolicy}), nil
	}

	return statecontroller.Wait[State](fmt.Sprintf("rack in error state: %s", cause)), nil
}
