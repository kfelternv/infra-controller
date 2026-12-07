package machinecontroller

import (
	"context"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// hostInitWaitingForCleanupState is waiting_for_cleanup_state
// (handler.rs:7190).
func hostInitWaitingForCleanupState(cleanupState machinemodel.CleanupState, cleanupContext machinemodel.CleanupContext) State {
	return machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: cleanupState, CleanupContext: cleanupContext}
}

// hostInitPostCleanupState is post_cleanup_state (handler.rs:7206).
func hostInitPostCleanupState(cleanupContext machinemodel.CleanupContext) State {
	switch cleanupContext {
	case machinemodel.CleanupContextInitialDiscovery:
		// initial_discovery_waiting_state
		return hostInitState(machinemodel.MachineStateWaitingForDiscovery{})
	case machinemodel.CleanupContextReset:
		return machinemodel.ManagedHostStateReset{ResetState: machinemodel.ResetStateDeletingCrs}
	}
	cleanup := machinemodel.MachineValidationContextCleanup
	return machinemodel.ManagedHostStateBomValidating{
		BomValidatingState: machinemodel.BomValidatingUpdatingInventory{
			Context: machinemodel.BomValidatingContext{MachineValidationContext: &cleanup},
		},
	}
}

// handleWaitingForCleanup is the ManagedHostState::WaitingForCleanup arm
// (handler.rs:1943).
func (h *Handler) handleWaitingForCleanup(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, state machinemodel.ManagedHostStateWaitingForCleanup, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	bmc, err := hctx.Services.ConnectBMC(ctx, host)
	if err != nil {
		return Outcome{}, err
	}
	cleanupContext := state.CleanupContext

	switch cleanupState := state.CleanupState.(type) {
	case machinemodel.CleanupStateInit:
		vendor, err := host.BmcVendor()
		if err != nil {
			return Outcome{}, statecontroller.GenericError(err)
		}
		var bossControllerID *string
		if vendor.IsDell() {
			controller, err := bmc.BootController(ctx)
			if err != nil {
				return Outcome{}, platformError("boot_controller", err)
			}
			// boss_controller_reports_no_drives: skip BOSS cleanup when
			// the controller reports no drives.
			if controller != nil && !(controller.DriveCount != nil && *controller.DriveCount == 0) {
				bossControllerID = &controller.ID
			}
		}
		if bossControllerID != nil {
			var bossState machinemodel.SecureEraseBossState = machinemodel.SecureEraseBossStateUnlockHost{}
			if cleanupContext == machinemodel.CleanupContextInitialDiscovery {
				bossState = machinemodel.SecureEraseBossStateSecureEraseBoss{}
			}
			iteration := uint32(0)
			return statecontroller.Transition[State](hostInitWaitingForCleanupState(machinemodel.CleanupStateSecureEraseBoss{
				SecureEraseBossContext: machinemodel.SecureEraseBossContext{
					BossControllerID:     *bossControllerID,
					SecureEraseJid:       nil,
					SecureEraseBossState: bossState,
					Iteration:            &iteration,
				},
			}, cleanupContext)), nil
		}
		return statecontroller.Transition[State](hostInitWaitingForCleanupState(machinemodel.CleanupStateHostCleanup{}, cleanupContext)), nil

	case machinemodel.CleanupStateSecureEraseBoss:
		return Outcome{}, notPorted("state WaitingForCleanup/SecureEraseBoss (Dell BOSS secure erase: decommission_controller, wait_for_boss_controller_job_to_complete, handle_boss_job_failure)")

	case machinemodel.CleanupStateHostCleanup:
		if !cleanedupAfterStateTransition(host.State.Version, host.Row.LastCleanupTime) {
			status, err := h.triggerRebootIfNeeded(ctx, host, snap, nil, hctx)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Wait[State](status.Status), nil
		}
		// Reboot host
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return Outcome{}, err
		}
		if cleanupState.BossControllerID != nil {
			iteration := uint32(0)
			return statecontroller.Transition[State](hostInitWaitingForCleanupState(machinemodel.CleanupStateCreateBossVolume{
				CreateBossVolumeContext: machinemodel.CreateBossVolumeContext{
					BossControllerID:      *cleanupState.BossControllerID,
					CreateBossVolumeJid:   nil,
					CreateBossVolumeState: machinemodel.CreateBossVolumeStateCreateBossVolume{},
					Iteration:             &iteration,
				},
			}, cleanupContext)), nil
		}
		return statecontroller.Transition[State](hostInitPostCleanupState(cleanupContext)), nil

	case machinemodel.CleanupStateCreateBossVolume:
		return Outcome{}, notPorted("state WaitingForCleanup/CreateBossVolume (Dell BOSS volume: create_volume, wait_for_boss_controller_job_to_scheduled, wait_for_boss_controller_job_to_complete, handle_boss_job_failure)")

	case machinemodel.CleanupStateDisableBIOSBMCLockdown:
		// DisableBIOSBMCLockdown is not implemented in Core either.
		return Outcome{}, hostInitInvalidHostState(hostMachineID, snap)
	}
	return Outcome{}, hostInitInvalidHostState(hostMachineID, snap)
}
