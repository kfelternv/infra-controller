package machinecontroller

import (
	"context"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// validationValidating is `validating` (machine_validation.rs:45).
func validationValidating(machineValidation machinemodel.MachineValidatingState) State {
	return machinemodel.ManagedHostStateValidation{
		ValidationState: machinemodel.ValidationStateMachineValidation{MachineValidation: machineValidation},
	}
}

// validationFindByID is `db::machine_validation::find_by_id(..).map_err(|err|
// StateHandlerError::GenericError(err.into()))`.
func validationFindByID(ctx context.Context, q machinedb.Querier, id machinemodel.MachineValidationID) (*machinedb.MachineValidationRun, error) {
	run, err := machinedb.MachineValidationFindByID(ctx, q, id)
	if err != nil {
		return nil, statecontroller.GenericError(machinedb.ValidationCoreError(err))
	}
	return run, nil
}

// validationSkipMachineValidation is skip_machine_validation
// (machine_validation.rs:154). The last_machine_validation_list metric is
// not ported.
func validationSkipMachineValidation(ctx context.Context, validationID machinemodel.MachineValidationID, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	machineID := snap.HostSnapshot.ID
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	applied, err := machinedb.MachineValidationMarkComplete(ctx, tx, machineID, validationID, machinedb.MachineValidationStateSkipped)
	if err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	if !applied {
		// machine validation completion ignored because run is no longer
		// active
		return statecontroller.DoNothing[State]().WithTxn(tx), nil
	}
	if _, err := validationFindByID(ctx, tx, validationID); err != nil {
		_ = tx.Rollback()
		return Outcome{}, err
	}
	return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
		MachineState: machinemodel.MachineStateDiscovered{SkipRebootWait: true},
	}).WithTxn(tx), nil
}

// validationHandleMachineValidationState is handle_machine_validation_state
// (machine_validation.rs:205).
func (h *Handler) validationHandleMachineValidationState(ctx context.Context, machineValidation machinemodel.MachineValidatingState, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	enabled := h.site.Validation.MachineValidation.Enabled
	host := snap.HostSnapshot

	switch s := machineValidation.(type) {
	case machinemodel.MachineValidatingStateRebootHost:
		if !enabled {
			return validationSkipMachineValidation(ctx, s.ValidationID, snap, hctx)
		}
		// A failed read leaves us in `RebootHost`, so load the run before
		// rebooting.
		run, err := validationFindByID(ctx, hctx.Services.DB, s.ValidationID)
		if err != nil {
			return Outcome{}, err
		}
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return Outcome{}, err
		}
		runContext := ""
		if run.Context != nil {
			runContext = *run.Context
		}
		return statecontroller.Transition[State](validationValidating(machinemodel.MachineValidatingStateMachineValidating{
			Context:   runContext,
			ID:        s.ValidationID,
			Completed: 1,
			Total:     1,
			IsEnabled: enabled,
		})), nil

	case machinemodel.MachineValidatingStateMachineValidating:
		if !rebooted(host) {
			// Ensure the boot config is still what it should be while
			// waiting. If it reads reverted the host can't boot into the
			// validation environment, and further reboots can't restore a
			// setting that is gone. Correct it instead of pacing forever.
			resolution, target, err := validationResolveBootInterfaceForStep(ctx, snap, hctx)
			if err != nil {
				return Outcome{}, err
			}
			bootInterface, _, err := validationRequireBootInterface(host.ID, resolution, target, "verifying the boot config during validation")
			if err != nil {
				return Outcome{}, err
			}
			if bootInterface != nil {
				bmc, err := hctx.Services.ConnectBMC(ctx, host)
				if err != nil {
					return Outcome{}, err
				}
				// A failed inspection is logged by Core and retried.
				inspection, err := validationInspectHostBootConfig(ctx, bmc, snap, bootInterface)
				if unported := validationUnportedBMC(err); unported != nil {
					return Outcome{}, unported
				}
				if err == nil {
					switch validationDecideHostBootConfig(inspection) {
					case validationDecisionConfigureBios, validationDecisionSetBootOrder:
						// Boot config reads reverted while waiting for the
						// validation reboot; correcting it via boot repair
						return statecontroller.Transition[State](validationValidating(
							machinemodel.MachineValidatingStatePrepareBootRepair{ValidationID: s.ID})), nil
					}
				}
			}
			status, err := h.triggerRebootIfNeeded(ctx, host, snap, nil, hctx)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Wait[State](status.Status), nil
		}
		if !enabled {
			return validationSkipMachineValidation(ctx, s.ID, snap, hctx)
		}
		// Host validation completed
		if machineValidationCompleted(host) {
			if isNoError(host.Row.FailureDetails.Cause) {
				// machine validation completed. The
				// last_machine_validation_list metric is not ported.
				if _, err := validationFindByID(ctx, hctx.Services.DB, s.ID); err != nil {
					return Outcome{}, err
				}
				if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
					return Outcome{}, err
				}
				return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
					MachineState: machinemodel.MachineStateDiscovered{SkipRebootWait: false},
				}), nil
			}
			// machine validation failed
			return statecontroller.Transition[State](machinemodel.ManagedHostStateFailed{
				Details:    host.Row.FailureDetails,
				MachineID:  host.ID,
				RetryCount: 0,
			}), nil
		}
		return statecontroller.DoNothing[State](), nil

	case machinemodel.MachineValidatingStatePrepareBootRepair:
		// Boot repair writes BIOS settings, and lockdown was enabled earlier
		// in HostInit -- writes bounce off a locked BMC. Check and unlock
		// first, mirroring host boot repair.
		bmc, err := hctx.Services.ConnectBMC(ctx, host)
		if err != nil {
			return Outcome{}, err
		}
		lockdown, err := bmc.LockdownStatus(ctx)
		var next machinemodel.MachineValidatingState
		switch {
		case err != nil:
			if unported := validationUnportedBMC(err); unported != nil {
				return Outcome{}, unported
			}
			return statecontroller.Wait[State](fmt.Sprintf("Failed to fetch lockdown status: %s", validationPlatformErrorText(err))), nil
		case lockdown == nil:
			// BMC vendor does not support checking lockdown status during
			// validation boot repair
			next = machinemodel.MachineValidatingStateCheckBootConfigForRepair{ValidationID: s.ValidationID}
		case lockdown.Aggregate != bmcexplorer.LockdownStateDisabled:
			// Lockdown is enabled during validation boot repair; disabling
			// before boot config writes
			next = machinemodel.MachineValidatingStateUnlockForBootRepair{
				ValidationID:    s.ValidationID,
				UnlockHostState: machinemodel.UnlockHostStateDisableLockdown{},
			}
		default:
			next = machinemodel.MachineValidatingStateCheckBootConfigForRepair{ValidationID: s.ValidationID}
		}
		return statecontroller.Transition[State](validationValidating(next)), nil

	case machinemodel.MachineValidatingStateUnlockForBootRepair:
		// Mirror host boot repair's unlock choreography.
		var next machinemodel.MachineValidatingState
		switch s.UnlockHostState.(type) {
		case machinemodel.UnlockHostStateDisableLockdown:
			// Tolerate a vendor that reports lockdown status but does not
			// support setting it, symmetric with the re-lock step.
			bmc, err := hctx.Services.ConnectBMC(ctx, host)
			if err != nil {
				return Outcome{}, err
			}
			if _, err := bmc.SetLockdown(ctx, bmcexplorer.LockdownScopeBmc, bmcexplorer.LockdownDesiredDisabled); err != nil {
				return Outcome{}, platformError("lockdown_bmc", err)
			}
			vendor, err := host.BmcVendor()
			if err != nil {
				return Outcome{}, statecontroller.GenericError(err)
			}
			if vendor.IsSupermicro() {
				// BMC lockdown disabled; rebooting host so Redfish reflects
				// actual boot state
				next = machinemodel.MachineValidatingStateUnlockForBootRepair{
					ValidationID:    s.ValidationID,
					UnlockHostState: machinemodel.UnlockHostStateRebootHost{},
				}
			} else {
				next = machinemodel.MachineValidatingStateCheckBootConfigForRepair{ValidationID: s.ValidationID}
			}
		case machinemodel.UnlockHostStateRebootHost:
			bmc, err := hctx.Services.ConnectBMC(ctx, host)
			if err != nil {
				return Outcome{}, err
			}
			if _, err := hostPowerControl(ctx, bmc, host, ResetForceRestart, hctx); err != nil {
				return Outcome{}, statecontroller.GenericError(fmt.Errorf("failed to ForceRestart host after disabling BMC lockdown: %s", err))
			}
			next = machinemodel.MachineValidatingStateUnlockForBootRepair{
				ValidationID:    s.ValidationID,
				UnlockHostState: machinemodel.UnlockHostStateWaitForUefiBoot{},
			}
		case machinemodel.UnlockHostStateWaitForUefiBoot:
			enteredAt := host.State.Version.Timestamp()
			if wait(enteredAt, h.reachability().UefiBootWait) {
				return statecontroller.Wait[State](fmt.Sprintf("Waiting for UEFI boot to complete on %s after post-unlock reboot", host.ID)), nil
			}
			next = machinemodel.MachineValidatingStateCheckBootConfigForRepair{ValidationID: s.ValidationID}
		default:
			return Outcome{}, statecontroller.InvalidState(fmt.Sprintf("unknown unlock host state %T", s.UnlockHostState))
		}
		return statecontroller.Transition[State](validationValidating(next)), nil

	case machinemodel.MachineValidatingStateCheckBootConfigForRepair:
		bmc, err := hctx.Services.ConnectBMC(ctx, host)
		if err != nil {
			return Outcome{}, err
		}
		decision, waitReason, err := h.validationCheckHostBootConfig(ctx, bmc, snap, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if waitReason != "" {
			return statecontroller.Wait[State](waitReason), nil
		}
		var next machinemodel.MachineValidatingState
		switch decision {
		case validationDecisionConfigureBios:
			next = machinemodel.MachineValidatingStateConfigureBootBios{ValidationID: s.ValidationID, RetryCount: 0}
		case validationDecisionSetBootOrder:
			next = machinemodel.MachineValidatingStateRepairBootConfig{
				ValidationID:     s.ValidationID,
				SetBootOrderInfo: validationInitialSetBootOrderInfo(),
			}
		default:
			next = machinemodel.MachineValidatingStateLockAfterBootRepair{ValidationID: s.ValidationID}
		}
		return statecontroller.Transition[State](validationValidating(next)), nil

	// The four states below run the shared host boot-configuration stage
	// (handle_validation_boot_config_stage -> run_host_boot_config_stage,
	// host_boot_config.rs:250). That stage machine belongs to the host-init
	// area and is not part of this port.
	case machinemodel.MachineValidatingStateConfigureBootBios:
		return Outcome{}, notPorted("Validation/MachineValidation/ConfigureBootBios (handle_validation_boot_config_stage -> run_host_boot_config_stage, HostBootConfigStage::ConfigureBios)")
	case machinemodel.MachineValidatingStateWaitingForBootBiosJob:
		return Outcome{}, notPorted("Validation/MachineValidation/WaitingForBootBiosJob (handle_validation_boot_config_stage -> run_host_boot_config_stage, HostBootConfigStage::WaitingForBiosJob)")
	case machinemodel.MachineValidatingStatePollingBootBiosSetup:
		return Outcome{}, notPorted("Validation/MachineValidation/PollingBootBiosSetup (handle_validation_boot_config_stage -> run_host_boot_config_stage, HostBootConfigStage::PollingBiosSetup)")
	case machinemodel.MachineValidatingStateRepairBootConfig:
		return Outcome{}, notPorted("Validation/MachineValidation/RepairBootConfig (handle_validation_boot_config_stage -> run_host_boot_config_stage, HostBootConfigStage::SetBootOrder)")

	case machinemodel.MachineValidatingStateLockAfterBootRepair:
		// Restore the lockdown that boot repair temporarily opened, then
		// resume validation from its reboot step.
		if !host.Row.HostProfile.DisableLockdown {
			bmc, err := hctx.Services.ConnectBMC(ctx, host)
			if err != nil {
				return Outcome{}, err
			}
			if _, err := bmc.SetLockdown(ctx, bmcexplorer.LockdownScopeBmc, bmcexplorer.LockdownDesiredEnabled); err != nil {
				return Outcome{}, platformError("lockdown_bmc", err)
			}
		}
		return statecontroller.Transition[State](validationValidating(
			machinemodel.MachineValidatingStateRebootHost{ValidationID: s.ValidationID})), nil
	}
	return Outcome{}, statecontroller.InvalidState(fmt.Sprintf("unknown machine validating state %T", machineValidation))
}

// validationHandleMachineValidationRequested is
// handle_machine_validation_requested (machine_validation.rs:603). A nil
// outcome is Core's `Ok(None)`.
func validationHandleMachineValidationRequested(ctx context.Context, snap *Snapshot, clearFailureDetails bool, hctx *HandlerContext) (*Outcome, error) {
	host := snap.HostSnapshot
	// is_machine_validation_requested (handler.rs:15191)
	if host.Row.OnDemandMachineValidationRequest == nil || !*host.Row.OnDemandMachineValidationRequest {
		return nil, nil
	}
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return nil, err
	}
	if clearFailureDetails {
		// Clear the error so that state machine doesnt get into loop
		if err := machinedb.ClearFailureDetails(ctx, tx, host.ID); err != nil {
			_ = tx.Rollback()
			return nil, dbErr(err)
		}
	}
	var run *machinedb.MachineValidationRun
	if validationID := host.Row.OnDemandMachineValidationID; validationID != nil {
		run, err = machinedb.MachineValidationFindActiveOnDemandByIDAndMachineID(ctx, tx, *validationID, host.ID)
	} else {
		err = &machinedb.ValidationInvalidArgumentError{Message: "on-demand validation request has no current run ID"}
	}
	if err != nil {
		// failed to retrieve current active on-demand machine validation;
		// retaining request for retry
		if err := machinedb.SetMachineValidationRequest(ctx, tx, host.ID, true); err != nil {
			_ = tx.Rollback()
			return nil, dbErr(err)
		}
		outcome := statecontroller.DoNothing[State]().WithTxn(tx)
		return &outcome, nil
	}
	outcome := statecontroller.Transition[State](validationValidating(
		machinemodel.MachineValidatingStateRebootHost{ValidationID: run.ID})).WithTxn(tx)
	return &outcome, nil
}
