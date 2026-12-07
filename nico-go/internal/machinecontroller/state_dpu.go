package machinecontroller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// DpuConfig is the site configuration the DPU states read.
type DpuConfig struct {
	// EwethersEnabled is MachineStateHandlerSiteConfig::ewethers_enabled
	// (`[ewethers_config] enabled`).
	EwethersEnabled bool
	// HardwareModels is the handler's `hardware_models`
	// (CarbideConfig::get_firmware_config): the firmware the DPU BMC, CEC
	// and NIC are expected to run after ingestion.
	HardwareModels *preingestion.FirmwareConfig
	// Platform is the BIOS profile part of the site config that
	// platform_config::apply_dpu passes to libredfish's machine_setup. The
	// BlueField implementation does not read it.
	Platform bmcexplorer.PlatformSiteConfig
}

// defaultDpuConfig returns Core's defaults: ewethers off
// (CarbideConfig::is_ewethers_enabled with no `[ewethers_config]`), and the
// BlueField-2/3 firmware of `impl Default for DpuConfig`
// (api-core cfg/file.rs:4826) with no firmware directory.
func defaultDpuConfig() DpuConfig {
	return DpuConfig{
		EwethersEnabled: false,
		HardwareModels:  preingestion.NewFirmwareConfig("", nil, dpuDefaultModels()),
		Platform:        bmcexplorer.PlatformSiteConfig{SelectedProfile: bmcexplorer.BiosProfilePerformance},
	}
}

// handleConfigureAstra is the ConfigureAstra arm (handler.rs:1214).
func (h *Handler) handleConfigureAstra(ctx context.Context, snap *Snapshot, state machinemodel.ManagedHostStateConfigureAstra, hctx *HandlerContext) (Outcome, error) {
	switch state.ConfigureAstraState.(type) {
	case machinemodel.ConfigureAstraStateEnableNics:
		powercycleNeeded, err := h.dpuEnableAstraAllNics(ctx, snap, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if powercycleNeeded {
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetFullPowerCycle); err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition[State](machinemodel.ManagedHostStateConfigureAstra{
				ConfigureAstraState: machinemodel.ConfigureAstraStateWaitingForPowercycle{},
			}), nil
		}
		return statecontroller.Transition[State](dpuInitialDiscoveringState(snap)), nil

	case machinemodel.ConfigureAstraStateWaitingForPowercycle:
		basetime := snap.HostSnapshot.State.Version.Timestamp()
		if last := snap.HostSnapshot.Row.LastRebootRequested; last != nil {
			basetime = last.Time
		}
		if wait(basetime, h.reachability().PowerDownWait) {
			return statecontroller.Wait[State](fmt.Sprintf("Waiting for host %s AC power cycle grace period", snap.HostSnapshot.ID)), nil
		}

		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return Outcome{}, err
		}
		power, err := powerState(ctx, bmc)
		if err != nil {
			return Outcome{}, dpuPlatformError("get_power_state", err)
		}

		// ACPowercycle can fall back to ForceOff when unsupported; ensure On.
		if !powerIs(power, bmcexplorer.PowerStateOn) && !powerIs(power, bmcexplorer.PowerStatePoweringOn) {
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetOn); err != nil {
				return Outcome{}, err
			}
			return statecontroller.Wait[State](fmt.Sprintf("Waiting for host %s to power on after Astra AC power cycle", snap.HostSnapshot.ID)), nil
		}
		return statecontroller.Transition[State](dpuInitialDiscoveringState(snap)), nil
	}
	return Outcome{}, notPorted(fmt.Sprintf("state ConfigureAstra/%T", state.ConfigureAstraState))
}

// dpuEnableAstraAllNics is enable_astra_all_nics (handler.rs:2960): whether
// at least one CX9 NIC was enabled, so the caller should AC-power-cycle the
// host.
//
// Only the site-level decision is ported. With Astra and ewethers both
// enabled Core reads the host's expected machine
// (dpf::deployment::expected_machine_for_host), validates the declared CX9
// lanes (astra_nic_indices), sets EastWestControlEnabled through the
// SuperNIC Redfish capability and registers each card in dpa_interfaces
// (enable_astra_nic, db::dpa_interface::ensure / update_ip). None of that is
// ported.
func (h *Handler) dpuEnableAstraAllNics(_ context.Context, _ *Snapshot, _ *HandlerContext) (bool, error) {
	// Skip Astra enablement entirely when the site has not opted in.
	if !h.site.AstraEnabled || !h.site.Dpu.EwethersEnabled {
		return false, nil
	}
	return false, notPorted("state ConfigureAstra/EnableNics with astra_enabled and ewethers_enabled (enable_astra_all_nics, enable_astra_nic: expected machine host NICs, SuperNIC Redfish, dpa_interfaces)")
}

// handleDpuDiscoveringState is handle_dpu_discovering_state (handler.rs:5688).
func (h *Handler) handleDpuDiscoveringState(ctx context.Context, snap *Snapshot, dpu *machinemodel.Machine, hctx *HandlerContext) (Outcome, error) {
	dpuID, err := dpu.ID.AsDpu()
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	discovering, ok := snap.ManagedState.(machinemodel.ManagedHostStateDpuDiscoveringState)
	if !ok {
		return Outcome{}, statecontroller.InvalidState("Unexpected state.")
	}
	current, ok := discovering.DpuStates.States[dpuID]
	if !ok {
		return Outcome{}, statecontroller.MissingData(dpuID.String(), "dpu_state")
	}

	switch state := current.(type) {
	case machinemodel.DpuDiscoveringStateInitializing:
		next, err := dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateConfiguring{}, snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.DpuDiscoveringStateConfiguring:
		next, err := dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateEnableRshim{}, snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.DpuDiscoveringStateEnableRshim:
		bmc, reason := dpuConnectBmc(ctx, hctx, dpu)
		if bmc == nil {
			return statecontroller.Wait[State](reason), nil
		}
		// A failure to enable rshim on the DPU is logged and ignored by Core.
		_ = bmc.EnableBmcRshim(ctx)

		nextSubstate, err := dpuNextSubstateBasedOnBfbSupport(h.site.DpuEnableSecureBoot, snap)
		if err != nil {
			return Outcome{}, err
		}
		next, err := dpuDiscoveringNextState(nextSubstate, snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.DpuDiscoveringStateEnableSecureBoot:
		return h.dpuSetSecureBoot(ctx, state.Count, snap, state.EnableSecureBootState, true, dpu, dpuID, hctx)

	// The proceure to disable secure boot is documented on page 58-59 here:
	// https://docs.nvidia.com/networking/display/nvidia-bluefield-management-and-initial-provisioning.pdf
	case machinemodel.DpuDiscoveringStateDisableSecureBoot:
		substate := state.DisableSecureBootState
		if substate == nil {
			substate = machinemodel.SetSecureBootStateCheckSecureBootStatus{}
		}
		return h.dpuSetSecureBoot(ctx, state.Count, snap, substate, false, dpu, dpuID, hctx)

	case machinemodel.DpuDiscoveringStateSetUefiHttpBoot:
		// This configures the DPU to boot once from UEFI HTTP.
		bmc, reason := dpuConnectBmc(ctx, hctx, dpu)
		if bmc == nil {
			return statecontroller.Wait[State](reason), nil
		}
		if err := bootHTTPOnce(ctx, bmc); err != nil {
			return Outcome{}, dpuPlatformError("boot_once", err)
		}
		next, err := dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateRebootAllDPUS{}, snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.DpuDiscoveringStateRebootAllDPUS:
		inSync, err := dpuAllStatesInSync(snap.ManagedState)
		if err != nil {
			return Outcome{}, err
		}
		if !inSync {
			return statecontroller.Wait[State]("Waiting for all dpus to finish configuring."), nil
		}

		if snap.HostSnapshot.Row.Dpf.UsedForIngestion {
			next, err := dpuInitNextStateAllDpus(machinemodel.DpuInitStateDpfStates{
				State: machinemodel.DpfStateProvisioning{},
			}, snap.ManagedState)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition[State](next), nil
		}

		for _, d := range snap.DpuSnapshots {
			if err := handlerRestartDpu(ctx, d, hctx, snap.HostSnapshot.Row.Dpf.UsedForIngestion); err != nil {
				return Outcome{}, err
			}
		}
		next, err := dpuInitNextStateAllDpus(machinemodel.DpuInitStateInit{}, snap.ManagedState)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil
	}
	return Outcome{}, notPorted(fmt.Sprintf("state DpuDiscoveringState/%T", current))
}

// dpuSetSecureBoot is set_secure_boot (handler.rs:6323).
func (h *Handler) dpuSetSecureBoot(ctx context.Context, count uint32, snap *Snapshot, setSecureBootState machinemodel.SetSecureBootState, enableSecureBoot bool, dpu *machinemodel.Machine, dpuID machinemodel.DpuMachineID, hctx *HandlerContext) (Outcome, error) {
	// secureBootState builds the EnableSecureBoot or DisableSecureBoot
	// state of the direction this call drives.
	secureBootState := func(substate machinemodel.SetSecureBootState, count uint32) machinemodel.DpuDiscoveringState {
		if enableSecureBoot {
			return machinemodel.DpuDiscoveringStateEnableSecureBoot{EnableSecureBootState: substate, Count: count}
		}
		return machinemodel.DpuDiscoveringStateDisableSecureBoot{DisableSecureBootState: substate, Count: count}
	}

	// Use the host snapshot instead of the DPU snapshot because the
	// state.host_snapshot.current.version might be a bit more correct: the
	// state machine is driven by the host state
	timeSinceStateChange := snap.HostSnapshot.State.Version.SinceStateChange()

	bmc, reason := dpuConnectBmc(ctx, hctx, dpu)
	if bmc == nil {
		return statecontroller.Wait[State](reason), nil
	}
	waitForDpuToComeUp := false
	if chronoMinutes(timeSinceStateChange) <= 5 {
		finishedBooting, _, err := bmc.DidDpuFinishBooting(ctx)
		if err != nil {
			return Outcome{}, dpuPlatformError("did_dpu_finish_booting", err)
		}
		waitForDpuToComeUp = !finishedBooting
	}

	var nextState State
	var err error
	switch substate := setSecureBootState.(type) {
	case machinemodel.SetSecureBootStateWaitCertificateUpload:
		taskID := substate.TaskID
		status, err := bmc.OperationStatus(ctx, bmcexplorer.RedfishTask(taskID))
		if err != nil {
			return Outcome{}, dpuPlatformError("certificate_upload_status", err)
		}
		switch status.Kind {
		case bmcexplorer.OperationRunning:
			return statecontroller.Wait[State](fmt.Sprintf("Waiting for certificate upload task %s to complete%s",
				taskID, dpuTaskProgress(status.PercentComplete))), nil
		case bmcexplorer.OperationAwaitingReset:
			return statecontroller.Wait[State](fmt.Sprintf("Waiting for certificate upload task %s to complete", taskID)), nil
		case bmcexplorer.OperationCompleted:
			nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateEnableSecureBoot{
				EnableSecureBootState: machinemodel.SetSecureBootStateSetSecureBoot{},
				Count:                 0,
			}, snap.ManagedState, dpuID)
			if err != nil {
				return Outcome{}, err
			}
		default:
			return Outcome{}, dpuPlatformError("certificate_upload_status", dpuInvalidResponse(
				fmt.Sprintf("certificate upload task %s ended %s", taskID, dpuOperationStatusDebug(status))))
		}

	case machinemodel.SetSecureBootStateCheckSecureBootStatus:
		// This is the logic:
		// CheckSecureBootStatus -> DisableSecureBoot -> DisableSecureBootState::RebootDPU{0} -> DisableSecureBootState::RebootDPU{1}
		// The first time we check to see if secure boot is disabled, we do
		// not need to wait. The DPU should already be up. However, we need
		// to give time in between the second reboot and checking the status
		// again.
		if count > 0 && waitForDpuToComeUp {
			return statecontroller.Wait[State](fmt.Sprintf(
				"Waiting for DPU %s to come back up from last reboot; time since last reboot: %s; DisableSecureBoot cycle: %d",
				dpuID, chronoDurationString(timeSinceStateChange), count)), nil
		}

		status, statusErr := bmc.SecureBootStatus(ctx)
		switch {
		case statusErr == nil && !enableSecureBoot:
			if status == bmcexplorer.SecureBootDisabled {
				nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateSetUefiHttpBoot{}, snap.ManagedState, dpuID)
			} else {
				nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateDisableSecureBoot{
					DisableSecureBootState: machinemodel.SetSecureBootStateSetSecureBoot{},
					Count:                  count,
				}, snap.ManagedState, dpuID)
			}
			if err != nil {
				return Outcome{}, err
			}

		case statusErr == nil:
			if status == bmcexplorer.SecureBootDisabled {
				hasPlatformKey, err := bmc.HasPlatformKey(ctx)
				if err != nil {
					return Outcome{}, dpuPlatformError("has_platform_key", err)
				}
				if !hasPlatformKey {
					certificate, err := dpuReadSecureBootPk()
					if err != nil {
						return Outcome{}, err
					}
					upload, err := bmc.AddPlatformKey(ctx, certificate)
					if err != nil {
						return Outcome{}, dpuPlatformError("add_platform_key", err)
					}
					var enableState machinemodel.SetSecureBootState = machinemodel.SetSecureBootStateSetSecureBoot{}
					if len(upload.References) > 0 {
						reference := upload.References[0]
						taskID, ok := bmcexplorer.RedfishTaskID(reference)
						if !ok {
							return Outcome{}, dpuPlatformError("add_platform_key", dpuInvalidResponse(
								fmt.Sprintf("the certificate upload started work that is not a Task: %+v", reference)))
						}
						enableState = machinemodel.SetSecureBootStateWaitCertificateUpload{TaskID: taskID}
					}
					nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateEnableSecureBoot{
						EnableSecureBootState: enableState,
						Count:                 0,
					}, snap.ManagedState, dpuID)
					if err != nil {
						return Outcome{}, err
					}
					if err := setPower(ctx, bmc, ResetForceRestart); err != nil {
						return Outcome{}, dpuPlatformError("force_restart", err)
					}
				} else {
					nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateEnableSecureBoot{
						EnableSecureBootState: machinemodel.SetSecureBootStateSetSecureBoot{},
						Count:                 count,
					}, snap.ManagedState, dpuID)
					if err != nil {
						return Outcome{}, err
					}
				}
			} else {
				nextState, err = dpuInitNextState(machinemodel.DpuInitStateInstallDpuOs{
					Substate: machinemodel.InstallDpuOsStateInstallingBFB{},
				}, snap.ManagedState, dpuID)
				if err != nil {
					return Outcome{}, err
				}
			}

		case dpuIsNotReady(statusErr):
			// If the DPU's BMC comes up after UEFI client was run on an ARM
			// there is a known issue where the redfish query for the secure
			// boot status comes back incomplete (missing the
			// SecureBootEnable and SecureBootCurrentBoot fields). The known
			// work around for this issue is to reboot the DPU's ARM.
			//
			// Do not reboot the DPU indefinitely, something else might be
			// wrong (DPU might be bust).
			if count >= 10 {
				return Outcome{}, dpuPlatformError("secure_boot_status", statusErr)
			}
			if err := setPower(ctx, bmc, ResetForceRestart); err != nil {
				return Outcome{}, dpuPlatformError("force_restart", err)
			}
			if enableSecureBoot {
				nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateEnableSecureBoot{
					EnableSecureBootState: machinemodel.SetSecureBootStateRebootDPU{RebootCount: 0},
					Count:                 count + 1,
				}, snap.ManagedState, dpuID)
			} else {
				nextState, err = dpuDiscoveringNextState(machinemodel.DpuDiscoveringStateDisableSecureBoot{
					DisableSecureBootState: machinemodel.SetSecureBootStateCheckSecureBootStatus{},
					Count:                  count + 1,
				}, snap.ManagedState, dpuID)
			}
			if err != nil {
				return Outcome{}, err
			}

		default:
			return Outcome{}, dpuPlatformError("secure_boot_status", statusErr)
		}

	case machinemodel.SetSecureBootStateDisableSecureBoot, machinemodel.SetSecureBootStateSetSecureBoot:
		if err := bmc.SetSecureBoot(ctx, enableSecureBoot); err != nil {
			return Outcome{}, dpuPlatformError("set_secure_boot", err)
		}
		nextState, err = dpuDiscoveringNextState(secureBootState(machinemodel.SetSecureBootStateRebootDPU{RebootCount: 0}, count), snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}

	// DPUs requires two reboots after the previous step in order to disable
	// secure boot. From the doc linked above: "the BlueField Arm OS must be
	// rebooted twice. The first reboot is for the UEFI redfish client to
	// read the request from the BMC and apply it; the second reboot is for
	// the setting to take effect." We do not need to wait between disabling
	// secure boot and the first reboot. But, we need to give the DPU time to
	// come up after the initial reboot, before we reboot it again.
	case machinemodel.SetSecureBootStateRebootDPU:
		if substate.RebootCount == 0 {
			nextState, err = dpuDiscoveringNextState(secureBootState(machinemodel.SetSecureBootStateRebootDPU{RebootCount: substate.RebootCount + 1}, count), snap.ManagedState, dpuID)
			if err != nil {
				return Outcome{}, err
			}
		} else {
			if waitForDpuToComeUp {
				return statecontroller.Wait[State](fmt.Sprintf(
					"Waiting for DPU %s to come back up from last reboot; time since last reboot: %s",
					dpuID, chronoDurationString(timeSinceStateChange))), nil
			}
			nextState, err = dpuDiscoveringNextState(secureBootState(machinemodel.SetSecureBootStateCheckSecureBootStatus{}, count+1), snap.ManagedState, dpuID)
			if err != nil {
				return Outcome{}, err
			}
		}
		if err := setPower(ctx, bmc, ResetForceRestart); err != nil {
			return Outcome{}, dpuPlatformError("force_restart", err)
		}

	default:
		return Outcome{}, notPorted(fmt.Sprintf("SetSecureBootState %T", setSecureBootState))
	}

	return statecontroller.Transition[State](nextState), nil
}

// handleDpuInitState is handle_dpuinit_state (handler.rs:5843).
func (h *Handler) handleDpuInitState(ctx context.Context, snap *Snapshot, dpu *machinemodel.Machine, hctx *HandlerContext) (Outcome, error) {
	dpuID, err := dpu.ID.AsDpu()
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	dpuInit, ok := snap.ManagedState.(machinemodel.ManagedHostStateDPUInit)
	if !ok {
		return Outcome{}, statecontroller.InvalidState("Unexpected state.")
	}
	current, ok := dpuInit.DpuStates.States[dpuID]
	if !ok {
		return Outcome{}, statecontroller.MissingData(dpuID.String(), "dpu_state")
	}
	params := h.reachability()
	dpfUsedForIngestion := snap.HostSnapshot.Row.Dpf.UsedForIngestion

	switch state := current.(type) {
	case machinemodel.DpuInitStateInstallDpuOs:
		return h.dpuHandleBfbInstallState(ctx, snap, state.Substate, dpu, dpuID, hctx)

	case machinemodel.DpuInitStateInit:
		// initial restart, firmware update and scout is run, first reboot
		// of dpu discovery
		waitingFor, err := h.tryWaitForDpuDiscovery(ctx, snap, hctx, false, dpu.ID)
		if err != nil {
			return Outcome{}, err
		}
		if waitingFor != nil {
			return statecontroller.Wait[State](fmt.Sprintf("Waiting for DPU %s discovery and reboot", *waitingFor)), nil
		}

		// All DPUs are discovered. Reboot them to proceed.
		for _, d := range snap.DpuSnapshots {
			if err := handlerRestartDpu(ctx, d, hctx, dpfUsedForIngestion); err != nil {
				return Outcome{}, err
			}
		}
		next, err := dpuInitNextStateAllDpus(machinemodel.DpuInitStateWaitingForPlatformPowercycle{
			Substate: machinemodel.PerformPowerOperationOff{},
		}, snap.ManagedState)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.DpuInitStateDpfStates:
		if hctx.Services.Dpf == nil {
			return Outcome{}, statecontroller.GenericError(errors.New("DPF state reached but DPF is not configured"))
		}
		return h.handleDpfState(ctx, snap, dpu, dpuID, state.State, hctx, hctx.Services.Dpf, params.PowerDownWait)

	case machinemodel.DpuInitStateWaitingForPlatformPowercycle:
		switch state.Substate.(type) {
		case machinemodel.PerformPowerOperationOff:
			// Wait until all DPUs arrive in Off state.
			inSync, err := dpuAllStatesInSync(snap.ManagedState)
			if err != nil {
				return Outcome{}, err
			}
			if !inSync {
				return statecontroller.Wait[State]("Waiting for all dpus to move to off state."), nil
			}
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceOff); err != nil {
				return Outcome{}, err
			}
			next, err := dpuInitNextStateAllDpus(machinemodel.DpuInitStateWaitingForPlatformPowerOff{}, snap.ManagedState)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition[State](next), nil

		case machinemodel.PerformPowerOperationOn:
			basetime := snap.HostSnapshot.State.Version.Timestamp()
			if last := snap.HostSnapshot.Row.LastRebootRequested; last != nil {
				basetime = last.Time
			}
			if wait(basetime, params.PowerDownWait) {
				return statecontroller.Wait[State](fmt.Sprintf("Waiting for power_down_wait (%dm) to elapse before powering on host",
					chronoMinutes(params.PowerDownWait))), nil
			}
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetOn); err != nil {
				return Outcome{}, err
			}
			next, err := dpuInitNextStateAllDpus(machinemodel.DpuInitStateWaitingForPlatformConfiguration{}, snap.ManagedState)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Transition[State](next), nil
		}
		return Outcome{}, notPorted(fmt.Sprintf("state DPUInit/WaitingForPlatformPowercycle/%T", state.Substate))

	case machinemodel.DpuInitStateWaitingForPlatformPowerOff:
		return h.handleWaitingForPlatformPowerOff(ctx, snap, hctx)

	case machinemodel.DpuInitStateWaitingForPlatformConfiguration:
		return h.dpuWaitingForPlatformConfiguration(ctx, snap, dpu, dpuID, hctx)

	case machinemodel.DpuInitStateWaitingForUefiRestart:
		restart := dpu.Row.LastRebootRequested
		if restart == nil {
			return Outcome{}, statecontroller.MissingData(dpu.ID.String(), "last_reboot_requested")
		}
		networkIsFresh := dpu.Row.NetworkStatusObservation != nil && dpu.Row.NetworkStatusObservation.ObservedAt.After(restart.Time)
		healthIsFresh := false
		if report, ok := dpu.DpuAgentHealthReport(); ok && report.ObservedAt != nil {
			healthIsFresh = report.ObservedAt.After(restart.Time)
		}
		if !networkIsFresh || !healthIsFresh {
			return statecontroller.Wait[State](fmt.Sprintf(
				"Waiting for DPU %s network and health reports after the UEFI restart request", dpu.ID)), nil
		}
		next, err := dpuInitNextState(machinemodel.DpuInitStateWaitingForNetworkConfig{}, snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.DpuInitStatePollingBiosSetup:
		next, err := dpuInitNextState(machinemodel.DpuInitStateWaitingForNetworkConfig{}, snap.ManagedState, dpuID)
		if err != nil {
			return Outcome{}, err
		}

		// Handle BF4 machines already persisted in this state when the
		// controller is upgraded: do not issue even one more BIOS query.
		dpfBf4, err := dpuIsDpfManagedBf4(snap, dpu)
		if err != nil {
			return Outcome{}, err
		}
		if dpfBf4 {
			return statecontroller.Transition[State](next), nil
		}

		bmc, err := hctx.Services.ConnectBMC(ctx, dpu)
		if err != nil {
			return Outcome{}, err
		}
		settings, err := bmc.DpuSettings(ctx)
		switch {
		case err != nil:
			return statecontroller.Wait[State](fmt.Sprintf("Failed to check BIOS setup status for DPU %s: %s. Will retry.",
				dpu.ID, dpuPlatformErrText(err))), nil
		case settings == bmcexplorer.DpuSettingsInEffect:
			return statecontroller.Transition[State](next), nil
		case settings == bmcexplorer.DpuSettingsPending:
			return statecontroller.Wait[State](fmt.Sprintf(
				"Polling BIOS setup status, waiting for settings to be applied on DPU %s", dpu.ID)), nil
		}
		// DpuSettings::Unreported
		msg := fmt.Sprintf("DPU %s BIOS attributes not ready; issuing a force-restart to mitigate the known UEFI POST/BMC race", dpu.ID)
		rebootStatus, err := h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Wait[State](fmt.Sprintf("%s;\nWaiting for DPU %s to reboot: %s",
			msg, dpu.ID, dpuRebootStatusPretty(rebootStatus))), nil

	case machinemodel.DpuInitStateWaitingForNetworkConfig:
		inSync, err := dpuAllStatesInSync(snap.ManagedState)
		if err != nil {
			return Outcome{}, err
		}
		if !inSync {
			return statecontroller.Wait[State]("Waiting for all DPUs to finish platform configuration and UEFI restart"), nil
		}

		// is_network_ready is syncing over all DPUs. The code will move
		// only when all DPUs returns network_ready signal.
		for _, d := range snap.DpuSnapshots {
			notReadyReason := dpuNetworkNotReadyReason(d, snap.HostSnapshot.NetworkConfig.Version)
			if notReadyReason == "" {
				continue
			}
			var rebootStatus *RebootStatus
			// Only reboot the DPU which is targeted in this event loop.
			if d.ID == dpu.ID {
				// we requested a DPU reboot in DpuInitState::Init. let the
				// trigger_reboot_if_needed determine if we are stuck here
				// (based on how long it has been since the last requested
				// reboot)
				status, err := h.triggerRebootIfNeeded(ctx, d, snap, nil, hctx)
				if err != nil {
					return Outcome{}, dpuNetworkNotReadyError(err, d.ID, notReadyReason)
				}
				rebootStatus = &status
			}
			return statecontroller.Wait[State](dpuNetworkNotReadyWaitMessage(d.ID, notReadyReason, rebootStatus)), nil
		}

		return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
			MachineState: machinemodel.MachineStateEnableIpmiOverLan{},
		}), nil

	case machinemodel.DpuInitStateWaitingForNetworkInstall:
		return Outcome{}, statecontroller.InvalidHostState(dpu.ID.String(), machinemodel.Display(snap.ManagedState))
	}
	return Outcome{}, notPorted(fmt.Sprintf("state DPUInit/%T", current))
}

// dpuWaitingForPlatformConfiguration is the
// DpuInitState::WaitingForPlatformConfiguration arm of handle_dpuinit_state
// (handler.rs:5975).
func (h *Handler) dpuWaitingForPlatformConfiguration(ctx context.Context, snap *Snapshot, dpu *machinemodel.Machine, dpuID machinemodel.DpuMachineID, hctx *HandlerContext) (Outcome, error) {
	// A known BMC MAC is a hard precondition for setting the DPU UEFI
	// password: it keys the dpu_uefi rotation bookkeeping recorded once the
	// password is staged below, so refuse to drive the device without it
	// rather than discovering afterward that we cannot track it.
	if dpu.Row.BmcInfo.Mac == nil {
		return Outcome{}, statecontroller.MissingData(dpu.ID.String(), "bmc_mac")
	}
	dpuBmcMac := *dpu.Row.BmcInfo.Mac

	dpfUsedForIngestion := snap.HostSnapshot.Row.Dpf.UsedForIngestion

	bmc, err := hctx.Services.ConnectBMC(ctx, dpu)
	if err != nil {
		msg := fmt.Sprintf("failed to connect to the BMC of DPU %s, potentially because we turned the host off as part of error handling in this state. err: %s",
			dpu.ID, err)
		// If we cannot connect to the DPU's BMC, this function call will
		// never result in an actual DPU reboot. The only side effect is
		// turning the DPU's host back on if we turned it off earlier.
		rebootStatus, err := h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Wait[State](fmt.Sprintf("%s;\nDPU reboot status: %s", msg, dpuRebootStatusPretty(rebootStatus))), nil
	}

	// fixme: in case of DPF ingested machine, the fw version compare should
	// be done with the image with which the ingestion is done.
	if !dpfUsedForIngestion {
		outcome, err := h.dpuCheckFwComponentVersion(ctx, hctx, dpu, h.site.Dpu.HardwareModels.CreateSnapshot())
		if err != nil {
			return Outcome{}, err
		}
		if outcome != nil {
			return *outcome, nil
		}
	}

	// DPF owns platform configuration for DPUs it ingested. NICo still owns
	// the UEFI credential change performed below until DPF credential
	// management is available.
	if !dpfUsedForIngestion {
		if h.site.DpuEnableSecureBoot {
			if err := bmc.SetHostRshim(ctx, false); err != nil {
				return Outcome{}, dpuPlatformError("set_host_rshim", err)
			}
			if err := bmc.SetHostPrivilegeLevel(ctx, bmcexplorer.HostPrivilegeRestricted); err != nil {
				return Outcome{}, dpuPlatformError("set_host_privilege_level", err)
			}
		} else if err := bmc.ApplyDpu(ctx, h.site.Dpu.Platform); err != nil {
			msg := fmt.Sprintf("applying the platform settings failed for DPU %s, potentially due to known race condition between UEFI POST and BMC. issuing a force-restart. err: %s",
				dpu.ID, dpuPlatformErrText(err))
			rebootStatus, err := h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx)
			if err != nil {
				return Outcome{}, err
			}
			return statecontroller.Wait[State](fmt.Sprintf("%s;\nWaiting for DPU %s to reboot: %s",
				msg, dpu.ID, dpuRebootStatusPretty(rebootStatus))), nil
		}
	}

	dpuUefiVersion, err := dpuCurrentSiteUefiTarget(ctx, hctx.Services.DB)
	if err != nil {
		return Outcome{}, err
	}
	credentials, err := dpuReadSiteUefiCredentials(ctx, hctx.Services.Credentials, dpuUefiVersion)
	if err != nil {
		return Outcome{}, err
	}
	credentialsUpdated, err := dpuSetUefiPassword(ctx, bmc, hctx.Services.Credentials, credentials.Password)
	if err != nil {
		msg := fmt.Sprintf("Failed to set the UEFI password for DPU %s: %s", dpu.ID, err)
		rebootStatus, err := h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Wait[State](fmt.Sprintf("%s;\nWaiting for DPU %s to reboot: %s",
			msg, dpu.ID, dpuRebootStatusPretty(rebootStatus))), nil
	}
	// `false`: the BIOS exposes no UEFI password (e.g. BF4), so nothing was
	// staged to restart for or record.

	if credentialsUpdated {
		if err := handlerRestartDpu(ctx, dpu, hctx, dpfUsedForIngestion); err != nil {
			return Outcome{}, err
		}
	}

	var nextSubstate machinemodel.DpuInitState
	switch {
	case !dpfUsedForIngestion:
		nextSubstate = machinemodel.DpuInitStatePollingBiosSetup{}
	case credentialsUpdated:
		nextSubstate = machinemodel.DpuInitStateWaitingForUefiRestart{}
	default:
		nextSubstate = machinemodel.DpuInitStateWaitingForNetworkConfig{}
	}
	next, err := dpuInitNextState(nextSubstate, snap.ManagedState, dpuID)
	if err != nil {
		return Outcome{}, err
	}

	if credentialsUpdated {
		// Record the version staged on the DPU, not a target published
		// while the DPU was restarting.
		tx, err := dpuRecordUefiEnrolled(ctx, hctx, dpuBmcMac, dpuUefiVersion)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next).WithTxn(tx), nil
	}
	return statecontroller.Transition[State](next), nil
}

// dpuHandleBfbInstallState is handle_bfb_install_state (handler.rs:4306)
// with DpuInitNextStateResolver.
func (h *Handler) dpuHandleBfbInstallState(ctx context.Context, snap *Snapshot, substate machinemodel.InstallDpuOsState, dpu *machinemodel.Machine, dpuID machinemodel.DpuMachineID, hctx *HandlerContext) (Outcome, error) {
	switch s := substate.(type) {
	case machinemodel.InstallDpuOsStateCompleted:
		next, err := dpuBfbNextState(snap.ManagedState, machinemodel.InstallDpuOsStateCompleted{}, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.InstallDpuOsStateInstallationError:
		return statecontroller.DoNothing[State](), nil

	case machinemodel.InstallDpuOsStateInstallingBFB:
		client, reason := dpuConnectBmc(ctx, hctx, dpu)
		if client == nil {
			return statecontroller.Wait[State](reason), nil
		}
		task, err := client.UpdateFirmwareSimpleUpdate(ctx,
			"carbide-pxe.forge//public/blobs/internal/aarch64/forge.bfb",
			[]string{"redfish/v1/UpdateService/FirmwareInventory/DPU_OS"},
			"HTTP")
		if err != nil {
			return Outcome{}, dpuRedfishError("update_firmware_simple_update", err)
		}
		next, err := dpuBfbNextState(snap.ManagedState, machinemodel.InstallDpuOsStateWaitForInstallComplete{
			TaskID:   task.ID,
			Progress: "0",
		}, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil

	case machinemodel.InstallDpuOsStateWaitForInstallComplete:
		client, reason := dpuConnectBmc(ctx, hctx, dpu)
		if client == nil {
			return statecontroller.Wait[State](reason), nil
		}
		task, err := client.GetTask(ctx, s.TaskID)
		if err != nil {
			return Outcome{}, dpuRedfishError("get_task", err)
		}
		messages := make([]string, len(task.Messages))
		for i, m := range task.Messages {
			messages[i] = m.Message
		}

		taskState := "None"
		if task.TaskState != nil {
			taskState = dpuPrettySome(string(*task.TaskState))
			switch *task.TaskState {
			case bmcexplorer.TaskCompleted:
				next, err := dpuBfbNextState(snap.ManagedState, machinemodel.InstallDpuOsStateCompleted{}, dpuID)
				if err != nil {
					return Outcome{}, err
				}
				return statecontroller.Transition[State](next), nil
			case bmcexplorer.TaskException:
				msg := fmt.Sprintf("BFB install task %s on %s failed: %s.", s.TaskID, dpuBmcAddrPretty(dpu), strings.Join(messages, "\n"))
				next, err := dpuBfbNextState(snap.ManagedState, machinemodel.InstallDpuOsStateInstallationError{Msg: msg}, dpuID)
				if err != nil {
					return Outcome{}, err
				}
				return statecontroller.Transition[State](next), nil
			case bmcexplorer.TaskRunning, bmcexplorer.TaskNew, bmcexplorer.TaskStarting:
				percentComplete := uint32(0)
				if task.PercentComplete != nil {
					percentComplete = *task.PercentComplete
				}
				return statecontroller.Wait[State](fmt.Sprintf("Waiting for BFB install to complete: %d%%", percentComplete)), nil
			}
		}
		msg := fmt.Sprintf("BFB install task %s on %s failed (%s): %s", s.TaskID, dpuBmcAddrPretty(dpu), taskState, strings.Join(messages, "\n"))
		next, err := dpuBfbNextState(snap.ManagedState, machinemodel.InstallDpuOsStateInstallationError{Msg: msg}, dpuID)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil
	}
	return Outcome{}, notPorted(fmt.Sprintf("state DPUInit/InstallDpuOs/%T", substate))
}

// handleWaitingForPlatformPowerOff is handle_waiting_for_platform_power_off
// (handler.rs:6635): waits for the one host-wide ForceOff to become visible
// through Redfish.
func (h *Handler) handleWaitingForPlatformPowerOff(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	// Redfish power actions are asynchronous. Persist this wait before
	// trusting a new reading so stale `On` cannot skip the power cycle.
	off, err := isHostPoweredOff(ctx, snap, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if !off {
		return statecontroller.Wait[State](fmt.Sprintf("Waiting for host %s to power off before powering it on", snap.HostSnapshot.ID)), nil
	}
	next, err := dpuInitNextStateAllDpus(machinemodel.DpuInitStateWaitingForPlatformPowercycle{
		Substate: machinemodel.PerformPowerOperationOn{},
	}, snap.ManagedState)
	if err != nil {
		return Outcome{}, err
	}
	return statecontroller.Transition[State](next), nil
}
