package machinecontroller

import (
	"context"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// hostInitUefiState is HostInit/UefiSetup with the given info.
func hostInitUefiState(jid *string, version *uint32, state machinemodel.UefiSetupState) State {
	return hostInitState(machinemodel.MachineStateUefiSetup{UefiSetupInfo: machinemodel.UefiSetupInfo{
		UefiPasswordJid: jid, CredentialVersion: version, UefiSetupState: state,
	}})
}

// hostInitCurrentSiteUefiTarget is current_site_uefi_target
// (handler.rs:8959) for HostUefi.
func hostInitCurrentSiteUefiTarget(ctx context.Context, hctx *HandlerContext) (uint32, error) {
	version, found, err := exploredb.CurrentTargetVersion(ctx, hctx.Services.DB, exploredb.RotationTypeHostUefi)
	if err != nil {
		return 0, statecontroller.GenericError(fmt.Errorf("read uefi rotation target: %s", err))
	}
	if !found {
		return 0, statecontroller.GenericError(fmt.Errorf(
			"no site-wide HostUefi rotation target row exists; the backfill migration seeds one for every active credential type, so a missing row indicates a broken or unmigrated database"))
	}
	if version < 0 {
		return 0, statecontroller.GenericError(fmt.Errorf(
			"uefi rotation target_version %d is out of range for u32: out of range integral type conversion attempted", version))
	}
	return uint32(version), nil
}

// hostInitPollIdracJob is redfish::poll_idrac_job (redfish.rs:278).
func hostInitPollIdracJob(ctx context.Context, snap *Snapshot, jobID string, hctx *HandlerContext) (bmcexplorer.OperationStatus, error) {
	bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
	if err != nil {
		return bmcexplorer.OperationStatus{}, err
	}
	if _, ok := hostVendorJobID(&jobID); !ok {
		return bmcexplorer.OperationStatus{}, statecontroller.GenericError(fmt.Errorf("invalid job id: vendor job id is empty"))
	}
	status, err := bmc.OperationStatus(ctx, bmcexplorer.IdracJob(jobID))
	if err != nil {
		return bmcexplorer.OperationStatus{}, platformError("operation_status", err)
	}
	return status, nil
}

// hostInitUefiSetup is handle_host_uefi_setup (handler.rs:9019).
func (h *Handler) hostInitUefiSetup(ctx context.Context, snap *Snapshot, info machinemodel.UefiSetupInfo, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	// A known BMC MAC is a hard precondition: it keys the host_uefi
	// rotation bookkeeping recorded once the password job completes.
	if host.Row.BmcInfo.Mac == nil {
		return Outcome{}, statecontroller.MissingData(host.ID.String(), "bmc_mac")
	}
	hostBmcMac := *host.Row.BmcInfo.Mac

	switch info.UefiSetupState.(type) {
	case machinemodel.UefiSetupStateUnlockHost:
		needsUnlock, err := host.NeedsBmcUnlockForUefiSetup()
		if err != nil {
			return Outcome{}, statecontroller.GenericError(err)
		}
		if needsUnlock {
			bmc, err := hctx.Services.ConnectBMC(ctx, host)
			if err != nil {
				return Outcome{}, err
			}
			if _, err := bmc.SetLockdown(ctx, bmcexplorer.LockdownScopeBmc, bmcexplorer.LockdownDesiredDisabled); err != nil {
				return Outcome{}, platformError("lockdown", err)
			}
		}
		return statecontroller.Transition[State](hostInitUefiState(nil, nil, machinemodel.UefiSetupStateSetUefiPassword{})), nil

	case machinemodel.UefiSetupStateSetUefiPassword:
		version, err := hostInitCurrentSiteUefiTarget(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		// read_site_uefi_credentials (handler.rs:8984)
		key := secrets.HostUefiSiteDefault(version)
		credentials, err := hctx.Services.Credentials.GetCredentials(ctx, key)
		if err != nil {
			return Outcome{}, statecontroller.GenericError(fmt.Errorf("read site UEFI credential %s: %s", key.ToKeyStr(), err))
		}
		if credentials == nil {
			return Outcome{}, statecontroller.GenericError(fmt.Errorf("site UEFI credential %s is not set", key.ToKeyStr()))
		}
		// A failed connection returns an error so the framework retries.
		bmc, err := hctx.Services.ConnectBMC(ctx, host)
		if err != nil {
			return Outcome{}, err
		}
		jobID, err := bmc.SetHostUefiPassword(ctx, credentials.Password)
		if err != nil {
			vendor, vendorErr := host.BmcVendor()
			if vendorErr != nil {
				return Outcome{}, statecontroller.GenericError(vendorErr)
			}
			msg := fmt.Sprintf("failed to set the BIOS password on %s (%s): %s", host.ID, vendor, hostInitPlatformErrorText(err))
			// Only tested thoroughly on Dells, Lenovos, and Vikings.
			if vendor.IsDell() || vendor.IsLenovo() || vendor.IsNvidia() {
				return Outcome{}, statecontroller.GenericError(fmt.Errorf("%s", msg))
			}
			// For all other vendors, allow ingestion even though the BIOS
			// password could not be set; an operator sets it manually.
			return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable)), nil
		}
		return statecontroller.Transition[State](hostInitUefiState(jobID, &version, machinemodel.UefiSetupStateWaitForPasswordJobScheduled{})), nil

	case machinemodel.UefiSetupStateWaitForPasswordJobScheduled:
		if info.UefiPasswordJid != nil {
			jobID := *info.UefiPasswordJid
			status, err := hostInitPollIdracJob(ctx, snap, jobID, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if status.Kind != bmcexplorer.OperationAwaitingReset {
				return statecontroller.Wait[State](fmt.Sprintf("waiting for job %s to be scheduled; current state: %s",
					jobID, hostInitOperationStatusDebug(status, false))), nil
			}
		}
		return statecontroller.Transition[State](hostInitUefiState(info.UefiPasswordJid, info.CredentialVersion, machinemodel.UefiSetupStatePowercycleHost{})), nil

	case machinemodel.UefiSetupStatePowercycleHost:
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](hostInitUefiState(info.UefiPasswordJid, info.CredentialVersion, machinemodel.UefiSetupStateWaitForPasswordJobCompletion{})), nil

	case machinemodel.UefiSetupStateWaitForPasswordJobCompletion:
		if info.UefiPasswordJid != nil {
			jobID := *info.UefiPasswordJid
			status, err := hostInitPollIdracJob(ctx, snap, jobID, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if status.Kind != bmcexplorer.OperationCompleted {
				return statecontroller.Wait[State](fmt.Sprintf("waiting for job %s to complete; current state: %s",
					jobID, hostInitOperationStatusDebug(status, false))), nil
			}
		}
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if err := machinedb.UpdateBiosPasswordSetTime(ctx, tx, host.ID); err != nil {
			_ = tx.Rollback()
			return Outcome{}, statecontroller.GenericError(fmt.Errorf("update_host_bios_password_set failed: %s", err))
		}
		// Completion proves the password was set, but older saved jobs did
		// not record its version. Keep that version unknown.
		var applied *int32
		if info.CredentialVersion != nil {
			v := int32(*info.CredentialVersion)
			applied = &v
		}
		if err := exploredb.RecordDeviceEnrolled(ctx, tx, nettype.MAC(hostBmcMac), exploredb.RotationTypeHostUefi, applied); err != nil {
			_ = tx.Rollback()
			return Outcome{}, statecontroller.GenericError(fmt.Errorf("record host_uefi credential rotation convergence failed: %s", err))
		}
		return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable)).WithTxn(tx), nil

	case machinemodel.UefiSetupStateLockdownHost:
		// Deprecated: kept for hosts that may be in this state.
		return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable)), nil
	}
	return Outcome{}, statecontroller.GenericError(fmt.Errorf("unknown UefiSetupState %T", info.UefiSetupState))
}

// hostInitLockdownStatusDebug is `{:?}` of bmc_platform::LockdownStatus.
func hostInitLockdownStatusDebug(status bmcexplorer.LockdownStatus) string {
	return fmt.Sprintf("LockdownStatus { aggregate: %s, message: %s, host: %s, bmc: %s }",
		status.Aggregate, hostInitRustDebugStr(status.Message), status.Host, status.Bmc)
}

// hostInitWaitingForLockdown is the MachineState::WaitingForLockdown arm
// (handler.rs:9602).
func (h *Handler) hostInitWaitingForLockdown(ctx context.Context, snap *Snapshot, info machinemodel.LockdownInfo, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	switch info.State {
	case machinemodel.LockdownStateSetLockdown:
		if info.Mode == machinemodel.LockdownModeEnable && host.Row.HostProfile.DisableLockdown {
			// Lockdown disabled per expected-machine config.
			return h.hostInitCompleteLockdown(ctx, snap, hostInitBomValidatingState(), hctx)
		}
		desired := bmcexplorer.LockdownDesiredEnabled
		if info.Mode == machinemodel.LockdownModeDisable {
			desired = bmcexplorer.LockdownDesiredDisabled
		}
		// A platform without lockdown still restarts: the states that
		// follow wait for its DPUs to restart.
		bmc, err := hctx.Services.ConnectBMC(ctx, host)
		if err != nil {
			return Outcome{}, err
		}
		if _, err := bmc.SetLockdown(ctx, bmcexplorer.LockdownScopeAll, desired); err != nil {
			return Outcome{}, platformError("lockdown", err)
		}
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStateTimeWaitForDPUDown, info.Mode)), nil

	case machinemodel.LockdownStateTimeWaitForDPUDown:
		if !snap.HasManagedDpus() {
			// There is no DPU power cycle to observe. Disable still needs
			// the shared status poll to reach platform configuration.
			if info.Mode == machinemodel.LockdownModeEnable {
				return h.hostInitCompleteLockdown(ctx, snap, hostInitBomValidatingState(), hctx)
			}
			return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStatePollingLockdownStatus, info.Mode)), nil
		}
		// Wait before checking whether the DPU is up: it takes some time
		// to go down.
		dpuWaitTime := h.site.MachineStateController.DpuWaitTime
		if wait(host.State.Version.Timestamp(), dpuWaitTime) {
			return statecontroller.Wait[State](fmt.Sprintf("Forced wait of %s for DPU to power down", chronoDurationString(dpuWaitTime))), nil
		}
		return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStateWaitForDPUUp, info.Mode)), nil

	case machinemodel.LockdownStateWaitForDPUUp:
		// Has forge-dpu-agent reported state? That means the DPU is up.
		if h.areDpusUpTriggerRebootIfNeeded(ctx, snap, hctx) {
			// A second reboot starts the host's DHCP cycle again now that
			// the DPU is up.
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition[State](hostInitLockdownState(machinemodel.LockdownStatePollingLockdownStatus, info.Mode)), nil
		}
		// The DPU can only come up while the host is powered on.
		off, err := isHostPoweredOff(ctx, snap, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if off {
			return Outcome{}, statecontroller.GenericError(fmt.Errorf("host %s is powered off while waiting for DPU to report UP", host.ID))
		}
		return statecontroller.Wait[State]("Waiting for DPU to report UP. This requires forge-dpu-agent to call the RecordDpuNetworkStatus API"), nil

	case machinemodel.LockdownStatePollingLockdownStatus:
		var next State
		expected := bmcexplorer.LockdownStateDisabled
		if info.Mode == machinemodel.LockdownModeEnable {
			next = hostInitBomValidatingState()
			expected = bmcexplorer.LockdownStateEnabled
		} else {
			next = hostInitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0})
		}
		bmc, err := hctx.Services.ConnectBMC(ctx, host)
		if err != nil {
			return Outcome{}, err
		}
		status, err := bmc.LockdownStatus(ctx)
		if err != nil {
			return statecontroller.Wait[State](fmt.Sprintf("Failed to check lockdown status: %s. Will retry.", hostInitPlatformErrorText(err))), nil
		}
		if status != nil && status.Aggregate != expected {
			return statecontroller.Wait[State](fmt.Sprintf(
				"Polling lockdown status, waiting for %s to be applied. Current status: %s",
				info.Mode, hostInitLockdownStatusDebug(*status))), nil
		}
		// Verified, or the BMC vendor does not support checking it.
		if info.Mode == machinemodel.LockdownModeEnable {
			return h.hostInitCompleteLockdown(ctx, snap, next, hctx)
		}
		return statecontroller.Transition[State](next), nil
	}
	return Outcome{}, statecontroller.GenericError(fmt.Errorf("unknown LockdownState %q", info.State))
}

// hostInitCompleteLockdown is complete_host_init_lockdown (handler.rs:8857):
// it finishes HostInit lockdown and records a fresh target-specific
// verification in the same state-transition transaction when the final
// Redfish read agrees. A failed or mismatched read does not block
// ingestion; the desired version stays pending for Ready reconciliation.
func (h *Handler) hostInitCompleteLockdown(ctx context.Context, snap *Snapshot, next State, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	outcome := statecontroller.Transition[State](next)
	desired := host.DesiredBootInterface
	if desired == nil {
		return outcome, nil
	}
	vendor, err := host.BmcVendor()
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	if vendor.IsSupermicro() && !host.Row.HostProfile.DisableLockdown {
		// Supermicro boot-order reads can become stale after lockdown;
		// leave this generation pending for the Ready convergence flow.
		return outcome, nil
	}
	bmc, err := hctx.Services.ConnectBMC(ctx, host)
	if err != nil {
		return outcome, nil
	}
	bootInterface, err := hostBootInterfaceFromDesired(desired.Value)
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	inspection, err := inspectHostBootConfig(ctx, bmc, snap, bootInterface)
	if err != nil {
		return outcome, nil
	}
	if decideHostBootConfig(inspection) != hostBootConfigDecisionComplete {
		return outcome, nil
	}
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	// A NotApplied reason is only logged by Core: the observation is
	// discarded and the transition still commits.
	if _, err := machinedb.MarkDesiredBootInterfaceVerified(ctx, tx, machinemodel.HostMachineID{MachineID: host.ID}, desired.Version, time.Now().UTC()); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	return outcome.WithTxn(tx), nil
}
