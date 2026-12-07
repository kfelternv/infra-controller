package machinecontroller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// HostConfig is the site configuration the HostInit states read.
type HostConfig struct {
	// Platform is `selected_profile`, `bios_profiles` and
	// `oem_manager_profiles` of the site config (api-core cfg/file.rs:796-821),
	// which platform_config::apply hands to libredfish's machine_setup.
	Platform bmcexplorer.PlatformSiteConfig
}

// defaultHostConfig: the three settings are `#[serde(default)]` in Core's
// site config; the default BiosProfileType is Performance and the profile
// maps are empty.
func defaultHostConfig() HostConfig {
	return HostConfig{Platform: bmcexplorer.PlatformSiteConfig{SelectedProfile: bmcexplorer.BiosProfilePerformance}}
}

// hostInitPlatformErrorText is the Display of the PlatformError a BMC
// action failed with, which Core prints in wait reasons.
func hostInitPlatformErrorText(err error) string {
	var ae *bmcexplorer.ActionError
	if errors.As(err, &ae) {
		return ae.ControllerPlatformError()
	}
	return err.Error()
}

// hostInitRustDebugStr is Rust's `{:?}` of a str.
func hostInitRustDebugStr(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// hostInitRebootStatusDebug is `{reboot_status:#?}` of a RebootStatus.
func hostInitRebootStatusDebug(status RebootStatus) string {
	return fmt.Sprintf("RebootStatus {\n    increase_retry_count: %t,\n    status: %s,\n}", status.IncreaseRetryCount, hostInitRustDebugStr(status.Status))
}

// hostInitOperationStatusDebug is `{status:?}` (or `{status:#?}` when
// pretty) of a bmc_platform::OperationStatus. The libredfish backend never
// builds NeedsIntervention.
func hostInitOperationStatusDebug(status bmcexplorer.OperationStatus, pretty bool) string {
	switch status.Kind {
	case bmcexplorer.OperationAwaitingReset:
		return "AwaitingReset"
	case bmcexplorer.OperationCompleted:
		return "Completed"
	case bmcexplorer.OperationFailed:
		if pretty {
			message := "None"
			if status.Message != nil {
				message = "Some(\n        " + hostInitRustDebugStr(*status.Message) + ",\n    )"
			}
			return fmt.Sprintf("Failed {\n    state: %s,\n    message: %s,\n}", hostInitRustDebugStr(status.State), message)
		}
		message := "None"
		if status.Message != nil {
			message = "Some(" + hostInitRustDebugStr(*status.Message) + ")"
		}
		return fmt.Sprintf("Failed { state: %s, message: %s }", hostInitRustDebugStr(status.State), message)
	}
	if pretty {
		percent := "None"
		if status.PercentComplete != nil {
			percent = fmt.Sprintf("Some(\n        %d,\n    )", *status.PercentComplete)
		}
		return fmt.Sprintf("Running {\n    percent_complete: %s,\n}", percent)
	}
	percent := "None"
	if status.PercentComplete != nil {
		percent = fmt.Sprintf("Some(%d)", *status.PercentComplete)
	}
	return fmt.Sprintf("Running { percent_complete: %s }", percent)
}

// hostInitState wraps a MachineState in ManagedHostState::HostInit.
func hostInitState(machineState machinemodel.MachineState) State {
	return machinemodel.ManagedHostStateHostInit{MachineState: machineState}
}

// hostInitLockdownState is HostInit/WaitingForLockdown with the given
// lockdown state and mode.
func hostInitLockdownState(state machinemodel.LockdownState, mode machinemodel.LockdownMode) State {
	return hostInitState(machinemodel.MachineStateWaitingForLockdown{
		LockdownInfo: machinemodel.LockdownInfo{State: state, Mode: mode},
	})
}

// hostInitBomValidatingState is the state HostInit lockdown completes into:
// BomValidating::MatchingSku with the Discovery validation context.
func hostInitBomValidatingState() State {
	discovery := machinemodel.MachineValidationContextDiscovery
	return machinemodel.ManagedHostStateBomValidating{
		BomValidatingState: machinemodel.BomValidatingMatchingSku{
			Context: machinemodel.BomValidatingContext{MachineValidationContext: &discovery},
		},
	}
}

// hostInitInvalidHostState is StateHandlerError::InvalidHostState for the
// snapshot's managed state.
func hostInitInvalidHostState(hostMachineID machinemodel.HostMachineID, snap *Snapshot) error {
	return statecontroller.InvalidHostState(hostMachineID.String(), machinemodel.Display(snap.ManagedState))
}

// handleHostInit is `impl StateHandler for HostMachineStateHandler`
// (handler.rs:9235).
func (h *Handler) handleHostInit(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, state machinemodel.ManagedHostStateHostInit, hctx *HandlerContext) (Outcome, error) {
	switch machineState := state.MachineState.(type) {
	case machinemodel.MachineStateInit:
		return Outcome{}, hostInitInvalidHostState(hostMachineID, snap)

	case machinemodel.MachineStateEnableIpmiOverLan:
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return Outcome{}, err
		}
		// bmc.bmc_control() cannot fail with the libredfish backend.
		enabled, err := bmc.IpmiOverLanEnabled(ctx)
		if err != nil {
			return Outcome{}, platformError("enable_ipmi_over_lan", err)
		}
		if !enabled {
			// IPMI over LAN is currently disabled on this host: enable it.
			if err := bmc.SetIpmiOverLan(ctx, true); err != nil {
				return Outcome{}, platformError("enable_ipmi_over_lan", err)
			}
		}
		isolate, err := hostInitOnboardNicsIsolate(ctx, bmc, snap)
		if err != nil {
			return Outcome{}, err
		}
		var next machinemodel.MachineState
		if isolate {
			next = machinemodel.MachineStateDisableOnboardNics{
				DisableOnboardNicsState: machinemodel.DisableOnboardNicsStateConfigureOnboardNics{Enable: true},
			}
		} else {
			next = machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0}
		}
		return statecontroller.Transition[State](hostInitState(next)), nil

	case machinemodel.MachineStateDisableOnboardNics:
		progress, nextNics, err := hostInitOnboardNicsAdvance(ctx, machineState.DisableOnboardNicsState, snap, hctx)
		if err != nil {
			return Outcome{}, err
		}
		var next machinemodel.MachineState
		switch progress {
		case hostInitOnboardNicsWait:
			return statecontroller.Wait[State](hostInitOnboardNicsWaitReason), nil
		case hostInitOnboardNicsNext:
			next = machinemodel.MachineStateDisableOnboardNics{DisableOnboardNicsState: nextNics}
		default:
			next = machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0}
		}
		return statecontroller.Transition[State](hostInitState(next)), nil

	case machinemodel.MachineStateWaitingForPlatformConfiguration:
		// Starting UEFI / BMC setup.
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return Outcome{}, err
		}
		lockdownStatus, err := bmc.LockdownStatus(ctx)
		switch {
		case err != nil:
			return statecontroller.Wait[State](fmt.Sprintf("Failed to fetch lockdown status: %s", hostInitPlatformErrorText(err))), nil
		case lockdownStatus == nil:
			// BMC vendor does not support checking lockdown status.
		case lockdownStatus.Aggregate != bmcexplorer.LockdownStateDisabled:
			// Lockdown is enabled during machine_setup, disabling now.
			next := hostInitLockdownState(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeDisable)
			return statecontroller.Transition[State](next), nil
		default:
			// Lockdown is disabled, proceed with machine_setup.
		}

		// GB200 SBIOS can rebuild a stale UEFI HTTP option only when
		// `hostusb0` is configured before the platform setup reboot.
		if err := hostInitRepairGb200HostInterfaceIfNeeded(ctx, snap, hctx); err != nil {
			return Outcome{}, err
		}

		return h.hostInitBootConfigStage(ctx, snap, bmc, hostBootConfigStage{
			kind: hostBootConfigStageConfigureBios, retryCount: machineState.RetryCount,
		}, hctx)

	case machinemodel.MachineStateWaitingForBiosJob:
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return Outcome{}, err
		}
		return h.hostInitBootConfigStage(ctx, snap, bmc, hostBootConfigStage{
			kind: hostBootConfigStageWaitingForBiosJob, biosConfigInfo: machineState.BiosConfigInfo,
		}, hctx)

	case machinemodel.MachineStatePollingBiosSetup:
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return Outcome{}, err
		}
		return h.hostInitBootConfigStage(ctx, snap, bmc, hostBootConfigStage{
			kind: hostBootConfigStagePollingBiosSetup, retryCount: machineState.RetryCount,
		}, hctx)

	case machinemodel.MachineStateSetBootOrder:
		if machineState.SetBootOrderInfo == nil {
			initial := hostBootConfigSetBootOrderInfo(0)
			return statecontroller.Transition[State](hostInitState(machinemodel.MachineStateSetBootOrder{
				SetBootOrderInfo: &initial,
			})), nil
		}
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return Outcome{}, err
		}
		return h.hostInitBootConfigStage(ctx, snap, bmc, hostBootConfigStage{
			kind: hostBootConfigStageSetBootOrder, setBootOrderInfo: *machineState.SetBootOrderInfo,
		}, hctx)

	case machinemodel.MachineStateMeasuring:
		if !h.site.AttestationEnabled {
			return statecontroller.Transition[State](hostInitState(machinemodel.MachineStateSpdmMeasuring{
				SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{},
			})), nil
		}
		return Outcome{}, notPorted("state HostInit/Measuring with attestation_enabled (handle_measuring_state, lib.rs:181, and the measured boot subsystem)")

	case machinemodel.MachineStateSpdmMeasuring:
		nextSkipState := hostInitState(machinemodel.MachineStateWaitingForDiscovery{})
		if !hctx.Services.Site.SpdmEnabled {
			return statecontroller.Transition[State](nextSkipState), nil
		}
		return Outcome{}, notPorted("state HostInit/SpdmMeasuring with spdm_enabled (handle_spdm_trigger_state / handle_spdm_poll_state)")

	case machinemodel.MachineStateWaitingForDiscovery:
		return h.hostInitWaitingForDiscovery(ctx, hostMachineID, snap, hctx)

	case machinemodel.MachineStateUefiSetup:
		return h.hostInitUefiSetup(ctx, snap, machineState.UefiSetupInfo, hctx)

	case machinemodel.MachineStateWaitingForLockdown:
		return h.hostInitWaitingForLockdown(ctx, snap, machineState.LockdownInfo, hctx)

	case machinemodel.MachineStateDiscovered:
		// Check if machine is rebooted. If yes, move to Ready state, or to
		// boot-config convergence when the desired boot interface has not
		// been verified.
		if rebooted(snap.HostSnapshot) || machineState.SkipRebootWait {
			next, ok := hostInitPendingReadyBootConfigState(snap.HostSnapshot)
			if !ok {
				next = machinemodel.ManagedHostStateReady{}
			}
			return statecontroller.Transition[State](next), nil
		}
		status, err := h.triggerRebootIfNeeded(ctx, snap.HostSnapshot, snap, nil, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Wait[State](fmt.Sprintf("Waiting for scout to call RebootCompleted grpc. %s", status.Status)), nil
	}
	return Outcome{}, hostInitInvalidHostState(hostMachineID, snap)
}

// hostInitPendingReadyBootConfigState is pending_ready_boot_config_state
// (handler.rs:7746): the convergence state for a machine whose desired
// boot-interface version has not yet been verified.
func hostInitPendingReadyBootConfigState(machine *machinemodel.Machine) (State, bool) {
	desired := machine.DesiredBootInterface
	if desired == nil {
		return nil, false
	}
	if _, pending := machine.PendingBootInterfaceConfigVersion(); !pending {
		return nil, false
	}
	// ready_boot_configuring (handler.rs:7732)
	return machinemodel.ManagedHostStateBootConfiguring{
		DesiredVersion:                 desired.Version,
		DesiredBootInterface:           desired.Value,
		PostLockVerificationRetryCount: 0,
		BootConfigState:                machinemodel.ReadyBootConfigStatePrepare{},
	}, true
}

// hostInitWaitingForDiscovery is the MachineState::WaitingForDiscovery arm
// (handler.rs:9529).
func (h *Handler) hostInitWaitingForDiscovery(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	host := snap.HostSnapshot
	discoveryPending := !discoveredAfterStateTransition(host.State.Version, host.Row.LastDiscoveryTime)
	if discoveryPending {
		missing, err := hostInitGb200HostInterfaceAddressIsMissing(ctx, snap, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if missing {
			// Persist the rewind first. The next iteration repairs the BMC
			// from the state that already owns platform setup.
			return statecontroller.Transition[State](hostInitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0})), nil
		}
	}

	// Storage cleanup is a destructive disk wipe (NVMe/HDD) that scout runs
	// after a reset, so only a real, discovered host enters it. A predicted
	// host waits for discovery to promote it; the promoted host then does
	// the cleanup.
	if host.Row.LastCleanupTime == nil && hostMachineID.MachineType() == machinemodel.MachineTypeHost {
		return statecontroller.Transition[State](machinemodel.ManagedHostStateWaitingForCleanup{
			CleanupState:   machinemodel.CleanupStateInit{},
			CleanupContext: machinemodel.CleanupContextInitialDiscovery,
		}), nil
	}

	if discoveryPending {
		// Waiting for forge-scout to report host online; host discovery
		// predates the current state transition.
		status, err := h.triggerRebootIfNeeded(ctx, host, snap, nil, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Wait[State](status.Status), nil
	}

	return statecontroller.Transition[State](hostInitState(machinemodel.MachineStateUefiSetup{
		UefiSetupInfo: machinemodel.UefiSetupInfo{UefiSetupState: machinemodel.UefiSetupStateSetUefiPassword{}},
	})), nil
}
