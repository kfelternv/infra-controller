package machinecontroller

import (
	"context"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleFailed is the Failed arm (handler.rs:2312).
func (h *Handler) handleFailed(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, state machinemodel.ManagedHostStateFailed, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	details := state.Details
	machineID := state.MachineID
	retryCount := state.RetryCount

	// maintenance::maintenance_transition_if_requested (maintenance.rs:456)
	if req := host.MachineMaintenanceRequested; req != nil {
		// Clear stale host failure details before accepting maintenance,
		// matching other Failed recovery branches that exit with a txn.
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if err := machinedb.ClearFailureDetails(ctx, tx, hostMachineID.MachineID); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition[State](machinemodel.MaintenanceForRequest(*req)).WithTxn(tx), nil
	}

	failedAgain := machinemodel.ManagedHostStateFailed{
		Details:    details,
		MachineID:  machineID,
		RetryCount: retryCount + 1,
	}
	isHost := machineID.MachineType().IsHost()

	switch details.Cause.(type) {
	case machinemodel.FailureCauseDiscovery:
		if !isHost {
			break
		}
		// If user manually reboots host, and discovery is successful then
		// also it will come out of failed state.
		if discoveredAfterStateTransition(host.State.Version, host.Row.LastDiscoveryTime) {
			// The machine_reboot_attempts_in_failed_during_discovery metric
			// is not ported.
			// Anytime host discovery is successful, move to next state.
			tx, err := beginTxn(ctx, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if err := machinedb.ClearFailureDetails(ctx, tx, machineID); err != nil {
				_ = tx.Rollback()
				return Outcome{}, dbErr(err)
			}
			return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
				MachineState: machinemodel.MachineStateWaitingForLockdown{
					LockdownInfo: machinemodel.LockdownInfo{
						State: machinemodel.LockdownStateSetLockdown,
						Mode:  machinemodel.LockdownModeEnable,
					},
				},
			}).WithTxn(tx), nil
		}

		// Wait till failure_retry_time is over except first time. First
		// time, host is already up and reported that discovery is failed.
		// Let's reboot now immediately.
		if retryCount == 0 {
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition[State](failedAgain), nil
		}

		retries := int64(retryCount)
		status, err := h.triggerRebootIfNeeded(ctx, host, snap, &retries, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if status.IncreaseRetryCount {
			return statecontroller.Transition[State](failedAgain), nil
		}
		return statecontroller.DoNothing[State](), nil

	case machinemodel.FailureCauseNVMECleanFailed:
		if !isHost {
			break
		}
		if cleanedupAfterStateTransition(host.State.Version, host.Row.LastCleanupTime) &&
			host.Row.FailureDetails.FailedAt.Before(timeOrDefault(host.Row.LastCleanupTime)) {
			// Cleaned up successfully after a failure.
			var next State
			source, isArea := details.Source.(machinemodel.FailureSourceStateMachineArea)
			switch {
			case isArea && source.Area == machinemodel.StateMachineAreaHostInit:
				// initial_discovery_waiting_state (handler.rs:7200)
				next = machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForDiscovery{}}
			// A started reset must resume, not fall back to the deprovision
			// flow.
			case host.Row.ResetRequested != nil && host.Row.ResetRequested.StartedAt != nil:
				next = machinemodel.ManagedHostStateWaitingForCleanup{
					CleanupState:   machinemodel.CleanupStateInit{},
					CleanupContext: machinemodel.CleanupContextReset,
				}
			default:
				next = machinemodel.ManagedHostStateWaitingForCleanup{
					CleanupState:   machinemodel.CleanupStateInit{},
					CleanupContext: machinemodel.CleanupContextDeprovision,
				}
			}
			tx, err := beginTxn(ctx, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if err := machinedb.ClearFailureDetails(ctx, tx, machineID); err != nil {
				_ = tx.Rollback()
				return Outcome{}, dbErr(err)
			}
			return statecontroller.Transition[State](next).WithTxn(tx), nil
		}

		retries := int64(retryCount)
		status, err := h.triggerRebootIfNeeded(ctx, host, snap, &retries, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if status.IncreaseRetryCount {
			return statecontroller.Transition[State](failedAgain), nil
		}
		return statecontroller.DoNothing[State](), nil

	case machinemodel.FailureCauseMeasurementsRetired,
		machinemodel.FailureCauseMeasurementsRevoked,
		machinemodel.FailureCauseMeasurementsCAValidationFailed:
		// check_if_not_in_original_failure_cause_anymore (handler.rs:4493):
		// true without reading anything when attestation is disabled. With
		// attestation enabled it reads the measured-boot tables
		// (get_measuring_prerequisites), which are not ported.
		if h.site.AttestationEnabled {
			return Outcome{}, notPorted("Failed with a Measurements* cause while attestation_enabled (check_if_not_in_original_failure_cause_anymore -> get_measuring_prerequisites)")
		}
		// depending on the source of the failure, move it to the correct
		// measuring state
		source, isArea := details.Source.(machinemodel.FailureSourceStateMachineArea)
		if !isArea {
			return Outcome{}, statecontroller.InvalidState("The source of MeasurementsRetired, MeasurementsRevoked, MeasurementsCAValidationFailed can only be StateMachine")
		}
		switch source.Area {
		case machinemodel.StateMachineAreaMainFlow:
			return statecontroller.Transition[State](machinemodel.ManagedHostStateMeasuring{
				MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements,
			}), nil
		case machinemodel.StateMachineAreaHostInit:
			return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
				MachineState: machinemodel.MachineStateMeasuring{
					MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements,
				},
			}), nil
		case machinemodel.StateMachineAreaAssignedInstance:
			return statecontroller.Transition[State](machinemodel.ManagedHostStatePostAssignedMeasuring{
				AttestationMode: machinemodel.AttestationModeMeasuredBoot{
					MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements,
				},
			}), nil
		}
		return Outcome{}, statecontroller.InvalidState("Unimplemented StateMachineArea for FailureSource of  MeasurementsRetired, MeasurementsRevoked, MeasurementsCAValidationFailed")

	case machinemodel.FailureCauseSpdmAttestationFailed:
		return h.failedSpdmAttestationFailedRecovery(ctx, hostMachineID, details, hctx)

	case machinemodel.FailureCauseMachineValidation:
		if !isHost {
			break
		}
		outcome, err := validationHandleMachineValidationRequested(ctx, snap, true, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if outcome != nil {
			return *outcome, nil
		}
		return statecontroller.DoNothing[State](), nil

	case machinemodel.FailureCauseBiosSetupFailed:
		if machineID != hostMachineID.MachineID {
			break
		}
		info := validationInitialSetBootOrderInfo()
		recovered := machinemodel.ManagedHostStateHostInit{
			MachineState: machinemodel.MachineStateSetBootOrder{SetBootOrderInfo: &info},
		}
		return failedBiosSetupFailedRecovery(ctx, snap, recovered, hctx)
	}

	// Do nothing.
	// Handle error cause and decide how to recover if possible.
	// TODO (Core): Should this be StateHandlerError::ManualInterventionRequired ?
	return statecontroller.DoNothing[State](), nil
}

// failedSpdmAttestationFailedRecovery is
// handle_spdm_attestation_failed_recovery (attestation.rs:475) for a site
// with spdm_enabled = false, where no attesters are selected. With SPDM
// enabled Core selects the host's attesters (which may contact the BMC) and
// reads their attestation status; that part is not ported.
func (h *Handler) failedSpdmAttestationFailedRecovery(ctx context.Context, hostMachineID machinemodel.HostMachineID, details machinemodel.FailureDetails, hctx *HandlerContext) (Outcome, error) {
	if h.site.SpdmEnabled {
		return Outcome{}, notPorted("Failed with SpdmAttestationFailed while spdm_enabled (handle_spdm_attestation_failed_recovery -> select_managed_host_attesters, list_single_machine_attestation_status)")
	}
	selectedDeviceIDs := []string{}

	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	// Keep a terminal override stable until the recovery transition commits.
	if err := machinedb.SpdmLockMachineAttestations(ctx, tx, hostMachineID.MachineID, selectedDeviceIDs); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	// Disabled attestation and an empty selection follow scheduling's skip
	// path: should_advance is true.

	// Use the same destinations as successful polling in the original
	// lifecycle stage.
	var next State
	source, _ := details.Source.(machinemodel.FailureSourceStateMachineArea)
	switch source.Area {
	case machinemodel.StateMachineAreaHostInit:
		next = machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForDiscovery{}}
	case machinemodel.StateMachineAreaAssignedInstance:
		next = machinemodel.ManagedHostStateWaitingForCleanup{
			CleanupState:   machinemodel.CleanupStateInit{},
			CleanupContext: machinemodel.CleanupContextDeprovision,
		}
	case machinemodel.StateMachineAreaMainFlow:
		next = machinemodel.ManagedHostStateStartAssignmentCycle{}
	default:
		// Core returns without the transaction, which rolls it back.
		_ = tx.Rollback()
		return statecontroller.DoNothing[State](), nil
	}
	return statecontroller.Transition[State](next).WithTxn(tx), nil
}

// failedBiosSetupFailedRecovery is handle_bios_setup_failed_recovery
// (bios_config.rs:515) without an explicit target.
func failedBiosSetupFailedRecovery(ctx context.Context, snap *Snapshot, recovered State, hctx *HandlerContext) (Outcome, error) {
	// resolve_boot_interface_for_step(..).into_target(): nil for
	// AwaitingNic and Missing.
	_, bootInterface, err := validationResolveBootInterfaceForStep(ctx, snap, hctx)
	if err != nil {
		return Outcome{}, err
	}
	bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
	if err != nil {
		return Outcome{}, err
	}
	inEffect, err := bmc.InEffect(ctx, bootInterface)
	switch {
	case err != nil:
		if unported := validationUnportedBMC(err); unported != nil {
			return Outcome{}, unported
		}
		// Failed to check BIOS setup status, will retry
		return statecontroller.DoNothing[State](), nil
	case inEffect:
		// BIOS setup verified after manual remediation; resuming state
		// machine
		return statecontroller.Transition[State](recovered), nil
	}
	return statecontroller.DoNothing[State](), nil
}
