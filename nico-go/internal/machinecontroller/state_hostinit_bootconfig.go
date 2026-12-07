package machinecontroller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// --- handler/onboard_nics.rs --------------------------------------------------

// hostInitOnboardNicsWaitReason is onboard_nics::WAIT_REASON.
const hostInitOnboardNicsWaitReason = "Waiting for onboard NIC configuration to be applied"

// hostInitOnboardNicsProgress is onboard_nics::Progress.
type hostInitOnboardNicsProgress int

const (
	hostInitOnboardNicsWait hostInitOnboardNicsProgress = iota
	hostInitOnboardNicsNext
	hostInitOnboardNicsComplete
)

// hostInitOnboardNicsIsolate is onboard_nics::isolate: whether the host's
// onboard NICs must be cut off the management network. Hosts without
// managed DPUs keep their onboard NICs.
func hostInitOnboardNicsIsolate(ctx context.Context, bmc *bmcexplorer.Actions, snap *Snapshot) (bool, error) {
	if !snap.HasManagedDpus() {
		return false, nil
	}
	controls, err := bmc.ControlsHostManagementNetworkAccess(ctx)
	if err != nil {
		return false, platformError("controls_host_management_network_access", err)
	}
	return controls, nil
}

// hostInitOnboardNicsAdvance is onboard_nics::advance: enable, wait,
// disable, wait.
func hostInitOnboardNicsAdvance(ctx context.Context, state machinemodel.DisableOnboardNicsState, snap *Snapshot, hctx *HandlerContext) (hostInitOnboardNicsProgress, machinemodel.DisableOnboardNicsState, error) {
	switch s := state.(type) {
	case machinemodel.DisableOnboardNicsStateConfigureOnboardNics:
		operation := "disable_onboard_nics"
		if s.Enable {
			operation = "enable_onboard_nics"
		}
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return 0, nil, err
		}
		if err := bmc.SetHostManagementNetworkAccess(ctx, s.Enable); err != nil {
			return 0, nil, platformError(operation, err)
		}
		return hostInitOnboardNicsNext, machinemodel.DisableOnboardNicsStateWaitForConfigToBeApplied{OnboardNicsDisabled: !s.Enable}, nil
	case machinemodel.DisableOnboardNicsStateWaitForConfigToBeApplied:
		switch {
		case snap.HostSnapshot.State.Version.SinceStateChange() < 10*time.Second:
			return hostInitOnboardNicsWait, nil, nil
		case s.OnboardNicsDisabled:
			return hostInitOnboardNicsComplete, nil, nil
		}
		return hostInitOnboardNicsNext, machinemodel.DisableOnboardNicsStateConfigureOnboardNics{Enable: false}, nil
	}
	return 0, nil, statecontroller.GenericError(fmt.Errorf("unknown DisableOnboardNicsState %T", state))
}

// --- handler/gb200_host_interface.rs ------------------------------------------

// hostInitIsReportedGb200 is is_reported_gb200: only the persisted Redfish
// report decides, so stale or missing rack association data cannot enable
// the BMC write on other hardware.
func hostInitIsReportedGb200(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	ip := snap.HostSnapshot.Row.BmcInfo.IP
	if ip == nil {
		return false, nil
	}
	endpoints, err := exploredb.FindByIPs(ctx, hctx.Services.DB, []netip.Addr{ip.Addr})
	if err != nil {
		return false, dbErr(err)
	}
	if len(endpoints) == 0 {
		return false, nil
	}
	model, ok := endpoints[0].Report.ModelName()
	if !ok {
		return false, nil
	}
	family, ok := machinemodel.RackProductFamilyFromHardwareModel(model)
	return ok && family == machinemodel.RackProductFamilyGb200, nil
}

// hostInitAddressIsMissing is address_is_missing: `hostusb0` reports no
// static IPv4 address at all, as opposed to a different one.
func hostInitAddressIsMissing(status bmcexplorer.ManagerSettingsStatus) bool {
	if status.IsApplied || len(status.Differences) == 0 {
		return false
	}
	for _, diff := range status.Differences {
		list, isList := diff.Actual.([]any)
		if !diff.HasActual || !isList || len(list) != 0 {
			return false
		}
	}
	return true
}

// hostInitGb200HostInterfaceAddressIsMissing is
// gb200_host_interface_address_is_missing: whether a GB200 waiting for
// scout needs its BMC host interface restored before another boot can
// refresh the UEFI HTTP option.
func hostInitGb200HostInterfaceAddressIsMissing(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (bool, error) {
	gb200, err := hostInitIsReportedGb200(ctx, snap, hctx)
	if err != nil || !gb200 {
		return false, err
	}
	bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
	if err != nil {
		return false, err
	}
	status, err := bmc.SettingsStatus(ctx)
	if err != nil {
		return false, platformError("bmc_control.settings_status", err)
	}
	return hostInitAddressIsMissing(status), nil
}

// hostInitRepairGb200HostInterfaceIfNeeded is
// repair_gb200_host_interface_if_needed: it restores the expected hostusb0
// address only for hosts identified as GB200 by their persisted report.
func hostInitRepairGb200HostInterfaceIfNeeded(ctx context.Context, snap *Snapshot, hctx *HandlerContext) error {
	gb200, err := hostInitIsReportedGb200(ctx, snap, hctx)
	if err != nil || !gb200 {
		return err
	}
	bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
	if err != nil {
		return err
	}
	status, err := bmc.SettingsStatus(ctx)
	if err != nil {
		return platformError("bmc_control.settings_status", err)
	}
	if status.IsApplied {
		return nil
	}
	// Applying is a no-op for the expected address, which a status that
	// cannot read address values does not report as applied.
	if err := bmc.ApplySettings(ctx, nil); err != nil {
		var ae *bmcexplorer.ActionError
		if errors.As(err, &ae) && ae.IsManualInterventionRequired() {
			return statecontroller.ManualInterventionRequired(fmt.Sprintf(
				"GB200 host %s has unexpected static IPv4 configuration on hostusb0; refusing to overwrite it",
				snap.HostSnapshot.ID))
		}
		return platformError("bmc_control.apply_settings", err)
	}
	return nil
}

// --- boot_interface.rs ---------------------------------------------------------

// hostBootInterfaceTarget is carbide_redfish's BootInterfaceTarget as the
// BMC actions take it.
type hostBootInterfaceTarget = explorermodel.MachineBootInterfaceTarget

// hostBootInterfaceResolutionKind is BootInterfaceResolution
// (boot_interface.rs:88).
type hostBootInterfaceResolutionKind int

const (
	// hostBootInterfaceReady: the boot interface resolved; target it.
	hostBootInterfaceReady hostBootInterfaceResolutionKind = iota
	// hostBootInterfaceAwaitingNic: a zero-DPU host with no boot interface
	// yet, so wait for its boot NIC to appear.
	hostBootInterfaceAwaitingNic
	// hostBootInterfaceMissing: a host that should already have a boot
	// interface is missing one.
	hostBootInterfaceMissing
)

type hostBootInterfaceResolution struct {
	kind   hostBootInterfaceResolutionKind
	target hostBootInterfaceTarget
}

// intoTarget is BootInterfaceResolution::into_target.
func (r hostBootInterfaceResolution) intoTarget() *hostBootInterfaceTarget {
	if r.kind != hostBootInterfaceReady {
		return nil
	}
	target := r.target
	return &target
}

func hostBootInterfacePair(pair machinemodel.MachineBootInterface) hostBootInterfaceTarget {
	return hostBootInterfaceTarget{MacAddress: nettype.MAC(pair.MacAddress), InterfaceID: pair.InterfaceID, HasInterfaceID: true}
}

func hostBootInterfaceMacOnly(mac machinemodel.MAC) hostBootInterfaceTarget {
	return hostBootInterfaceTarget{MacAddress: nettype.MAC(mac)}
}

// hostBootInterfaceFromDesired is `BootInterfaceTarget::from(
// MachineBootInterfaceTarget)` (redfish boot_interface.rs:75).
func hostBootInterfaceFromDesired(target machinemodel.MachineBootInterfaceTarget) (hostBootInterfaceTarget, error) {
	switch t := target.(type) {
	case machinemodel.MachineBootInterfaceTargetPair:
		return hostBootInterfacePair(t.Interface), nil
	case machinemodel.MachineBootInterfaceTargetMacOnly:
		return hostBootInterfaceMacOnly(t.MacAddress), nil
	}
	return hostBootInterfaceTarget{}, fmt.Errorf("unknown MachineBootInterfaceTarget %T", target)
}

// resolveHostBootInterface is resolve_boot_interface (boot_interface.rs:113)
// over boot_interface_target (:43): the host's own interface row wins (its
// captured pair, else its MAC alone); only when it owns no boot row does
// the predicted boot interface answer.
func resolveHostBootInterface(snap *Snapshot, predictions []machinemodel.PredictedMachineInterface) hostBootInterfaceResolution {
	if pair, ok := snap.BootInterface(); ok {
		return hostBootInterfaceResolution{kind: hostBootInterfaceReady, target: hostBootInterfacePair(pair)}
	}
	if mac, ok := snap.BootInterfaceMac(); ok {
		return hostBootInterfaceResolution{kind: hostBootInterfaceReady, target: hostBootInterfaceMacOnly(mac)}
	}
	// No real row yet: fall back to the host's predicted boot interface.
	if prediction, ok := machinemodel.PickBootPrediction(predictions); ok {
		if pair, ok := prediction.BootInterface(); ok {
			return hostBootInterfaceResolution{kind: hostBootInterfaceReady, target: hostBootInterfacePair(pair)}
		}
		return hostBootInterfaceResolution{kind: hostBootInterfaceReady, target: hostBootInterfaceMacOnly(prediction.MacAddress)}
	}
	// classify_boot_interface
	if !snap.HasManagedDpus() {
		return hostBootInterfaceResolution{kind: hostBootInterfaceAwaitingNic}
	}
	return hostBootInterfaceResolution{kind: hostBootInterfaceMissing}
}

// resolveHostBootInterfaceForStep is resolve_boot_interface_for_step
// (handler.rs:5334). An explicit target is complete input, so resolving it
// does not read the prediction rows.
func resolveHostBootInterfaceForStep(ctx context.Context, snap *Snapshot, explicitTarget *hostBootInterfaceTarget, hctx *HandlerContext) (hostBootInterfaceResolution, error) {
	if explicitTarget != nil {
		return hostBootInterfaceResolution{kind: hostBootInterfaceReady, target: *explicitTarget}, nil
	}
	// load_boot_predictions (handler.rs:5318)
	predictions, err := machinedb.FindPredictedMachineInterfacesByMachineID(ctx, hctx.Services.DB, snap.HostSnapshot.ID)
	if err != nil {
		return hostBootInterfaceResolution{}, dbErr(err)
	}
	return resolveHostBootInterface(snap, predictions), nil
}

// requireHostBootInterface is require_boot_interface (handler.rs:6758). A
// non-empty wait reason is the zero-DPU host that has not discovered its
// boot NIC; a host that should already have an interface is an error.
func requireHostBootInterface(hostID machinemodel.MachineID, resolution hostBootInterfaceResolution, activity string) (target hostBootInterfaceTarget, waitReason string, err error) {
	switch resolution.kind {
	case hostBootInterfaceReady:
		return resolution.target, "", nil
	case hostBootInterfaceAwaitingNic:
		return hostBootInterfaceTarget{}, fmt.Sprintf("Waiting for zero-DPU host %s to discover its boot NIC before %s.", hostID, activity), nil
	}
	return hostBootInterfaceTarget{}, "", statecontroller.GenericError(fmt.Errorf("missing boot interface for host: %s", hostID))
}

// --- handler/host_boot_config.rs ----------------------------------------------

// hostBootConfigStageKind tells the HostBootConfigStage variants apart.
type hostBootConfigStageKind int

const (
	hostBootConfigStageConfigureBios hostBootConfigStageKind = iota
	hostBootConfigStageWaitingForBiosJob
	hostBootConfigStagePollingBiosSetup
	hostBootConfigStageSetBootOrder
)

// hostBootConfigStage is HostBootConfigStage (host_boot_config.rs:60): the
// runtime projection of the persisted BIOS and boot-order states.
type hostBootConfigStage struct {
	kind hostBootConfigStageKind
	// retryCount belongs to ConfigureBios and PollingBiosSetup.
	retryCount       uint32
	biosConfigInfo   machinemodel.BiosConfigInfo
	setBootOrderInfo machinemodel.SetBootOrderInfo
}

// hostBootConfigOutcomeKind tells the HostBootConfigOutcome variants apart.
type hostBootConfigOutcomeKind int

const (
	hostBootConfigContinue hostBootConfigOutcomeKind = iota
	hostBootConfigComplete
	hostBootConfigWait
	hostBootConfigFailed
)

// hostBootConfigOutcome is HostBootConfigOutcome (host_boot_config.rs:77).
type hostBootConfigOutcome struct {
	kind  hostBootConfigOutcomeKind
	stage hostBootConfigStage
	// text is the wait reason or the failure.
	text string
}

func hostBootConfigContinueWith(stage hostBootConfigStage) hostBootConfigOutcome {
	return hostBootConfigOutcome{kind: hostBootConfigContinue, stage: stage}
}

// hostBootConfigInspection is HostBootConfigInspection
// (host_boot_config.rs:121). isBootOrderSetup is nil when BIOS drift
// already determines the next action, or when boot order is intentionally
// not managed on this hardware.
type hostBootConfigInspection struct {
	isBiosSetup      bool
	isBootOrderSetup *bool
}

// hostBootConfigDecision is HostBootConfigDecision (host_boot_config.rs:87).
type hostBootConfigDecision int

const (
	hostBootConfigDecisionConfigureBios hostBootConfigDecision = iota
	hostBootConfigDecisionSetBootOrder
	hostBootConfigDecisionComplete
)

// decideHostBootConfig is decide_host_boot_config (host_boot_config.rs:129):
// BIOS repair takes precedence because it may recreate the boot option whose
// order would otherwise be inspected or changed.
func decideHostBootConfig(inspection hostBootConfigInspection) hostBootConfigDecision {
	switch {
	case !inspection.isBiosSetup:
		return hostBootConfigDecisionConfigureBios
	case inspection.isBootOrderSetup != nil && !*inspection.isBootOrderSetup:
		return hostBootConfigDecisionSetBootOrder
	}
	return hostBootConfigDecisionComplete
}

// shouldSkipBootOrderRemediation is should_skip_boot_order_remediation
// (host_boot_config.rs:409): Viking BMC firmware cannot safely run
// boot-order remediation; BIOS repair still applies.
func shouldSkipBootOrderRemediation(snap *Snapshot) (bool, error) {
	skip, err := snap.HostSnapshot.IsDgxH100()
	if err != nil {
		return false, statecontroller.GenericError(err)
	}
	return skip, nil
}

// platformSettingsInEffect is bios_config::platform_settings_in_effect.
func platformSettingsInEffect(ctx context.Context, bmc *bmcexplorer.Actions, bootInterface *hostBootInterfaceTarget) (bool, error) {
	ok, err := bmc.InEffect(ctx, bootInterface)
	if err != nil {
		return false, platformError("is_bios_setup", err)
	}
	return ok, nil
}

// inspectHostBootConfig is inspect_host_boot_config (host_boot_config.rs:147).
func inspectHostBootConfig(ctx context.Context, bmc *bmcexplorer.Actions, snap *Snapshot, bootInterface hostBootInterfaceTarget) (hostBootConfigInspection, error) {
	isBiosSetup, err := platformSettingsInEffect(ctx, bmc, &bootInterface)
	if err != nil {
		return hostBootConfigInspection{}, err
	}
	skip, err := shouldSkipBootOrderRemediation(snap)
	if err != nil {
		return hostBootConfigInspection{}, err
	}
	if !isBiosSetup || skip {
		return hostBootConfigInspection{isBiosSetup: isBiosSetup}, nil
	}
	isBootOrderSetup, err := bmc.BootOrderInEffect(ctx, bootInterface)
	if err != nil {
		return hostBootConfigInspection{}, platformError("is_boot_order_setup", err)
	}
	return hostBootConfigInspection{isBiosSetup: isBiosSetup, isBootOrderSetup: &isBootOrderSetup}, nil
}

// hostBootConfigSetBootOrderInfo is set_boot_order_info
// (host_boot_config.rs:392); initial_set_boot_order_info is the value for
// retry count 0.
func hostBootConfigSetBootOrderInfo(retryCount uint32) machinemodel.SetBootOrderInfo {
	return machinemodel.SetBootOrderInfo{
		SetBootOrderState: machinemodel.SetBootOrderStateSetBootOrder{},
		RetryCount:        retryCount,
	}
}

// runHostBootConfigStage is run_host_boot_config_stage
// (host_boot_config.rs:249): the Redfish BIOS, vendor-job, polling or
// boot-order work for one stage. The caller owns the persisted lifecycle
// state and maps the outcome back into it.
func (h *Handler) runHostBootConfigStage(ctx context.Context, snap *Snapshot, bmc *bmcexplorer.Actions, explicitTarget *hostBootInterfaceTarget, stage hostBootConfigStage, hctx *HandlerContext) (hostBootConfigOutcome, error) {
	switch stage.kind {
	case hostBootConfigStageConfigureBios:
		resolution, err := resolveHostBootInterfaceForStep(ctx, snap, explicitTarget, hctx)
		if err != nil {
			return hostBootConfigOutcome{}, err
		}
		applied, waitReason, err := h.configureHostBios(ctx, snap, bmc, resolution.intoTarget(), stage.retryCount, hctx)
		if err != nil {
			return hostBootConfigOutcome{}, err
		}
		if applied == nil {
			return hostBootConfigOutcome{kind: hostBootConfigWait, text: waitReason}, nil
		}
		return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStageWaitingForBiosJob, biosConfigInfo: *applied}), nil

	case hostBootConfigStageWaitingForBiosJob:
		retryCount := stage.biosConfigInfo.RetryCount
		advance, err := h.advanceBiosConfigJob(ctx, snap, bmc, stage.biosConfigInfo, hctx)
		if err != nil {
			return hostBootConfigOutcome{}, err
		}
		switch advance.kind {
		case biosConfigJobContinue:
			return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStageWaitingForBiosJob, biosConfigInfo: advance.info}), nil
		case biosConfigJobDone:
			return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStagePollingBiosSetup, retryCount: retryCount}), nil
		case biosConfigJobFailed:
			return hostBootConfigOutcome{kind: hostBootConfigFailed, text: advance.text}, nil
		case biosConfigJobWait:
			return hostBootConfigOutcome{kind: hostBootConfigWait, text: advance.text}, nil
		}
		// RetryPlatformConfiguration
		return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStageConfigureBios, retryCount: advance.retryCount}), nil

	case hostBootConfigStagePollingBiosSetup:
		resolution, err := resolveHostBootInterfaceForStep(ctx, snap, explicitTarget, hctx)
		if err != nil {
			return hostBootConfigOutcome{}, err
		}
		polling, err := h.advancePollingBiosSetup(ctx, snap, bmc, stage.retryCount, resolution.intoTarget())
		if err != nil {
			return hostBootConfigOutcome{}, err
		}
		switch polling.kind {
		case pollingBiosSetupVerified:
			skip, err := shouldSkipBootOrderRemediation(snap)
			if err != nil {
				return hostBootConfigOutcome{}, err
			}
			if skip {
				return hostBootConfigOutcome{kind: hostBootConfigComplete}, nil
			}
			return hostBootConfigContinueWith(hostBootConfigStage{
				kind: hostBootConfigStageSetBootOrder, setBootOrderInfo: hostBootConfigSetBootOrderInfo(stage.retryCount),
			}), nil
		case pollingBiosSetupWait:
			return hostBootConfigOutcome{kind: hostBootConfigWait, text: polling.text}, nil
		case pollingBiosSetupEnterRecovery:
			return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStageWaitingForBiosJob, biosConfigInfo: polling.info}), nil
		}
		return hostBootConfigOutcome{kind: hostBootConfigFailed, text: polling.text}, nil

	case hostBootConfigStageSetBootOrder:
		retryCount := stage.setBootOrderInfo.RetryCount
		order, err := h.setHostBootOrder(ctx, snap, bmc, explicitTarget, stage.setBootOrderInfo, hctx)
		if err != nil {
			return hostBootConfigOutcome{}, err
		}
		switch order.kind {
		case setBootOrderContinue:
			return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStageSetBootOrder, setBootOrderInfo: order.info}), nil
		case setBootOrderConfigureBios:
			maxRetries := hctx.Services.Site.MachineStateController.MaxBiosConfigRetries
			// next_boot_config_retry_count (host_boot_config.rs:403)
			if retryCount >= maxRetries {
				return hostBootConfigOutcome{kind: hostBootConfigFailed, text: fmt.Sprintf(
					"BIOS settings repeatedly drifted during boot-order repair; automated boot-config convergence exhausted after %d retries", maxRetries)}, nil
			}
			return hostBootConfigContinueWith(hostBootConfigStage{kind: hostBootConfigStageConfigureBios, retryCount: retryCount + 1}), nil
		case setBootOrderDone:
			return hostBootConfigOutcome{kind: hostBootConfigComplete}, nil
		}
		// WaitingForReboot | Wait
		return hostBootConfigOutcome{kind: hostBootConfigWait, text: order.text}, nil
	}
	return hostBootConfigOutcome{}, statecontroller.GenericError(fmt.Errorf("unknown host boot config stage %d", stage.kind))
}

// hostInitBootConfigStage is handle_host_init_boot_config_stage
// (handler.rs:8797): it maps continued stages back into MachineState,
// proceeds to measurements on completion, and reports terminal failure as a
// host-init BIOS setup failure.
func (h *Handler) hostInitBootConfigStage(ctx context.Context, snap *Snapshot, bmc *bmcexplorer.Actions, stage hostBootConfigStage, hctx *HandlerContext) (Outcome, error) {
	outcome, err := h.runHostBootConfigStage(ctx, snap, bmc, nil, stage, hctx)
	if err != nil {
		return Outcome{}, err
	}
	switch outcome.kind {
	case hostBootConfigContinue:
		var machineState machinemodel.MachineState
		switch outcome.stage.kind {
		case hostBootConfigStageConfigureBios:
			machineState = machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: outcome.stage.retryCount}
		case hostBootConfigStageWaitingForBiosJob:
			machineState = machinemodel.MachineStateWaitingForBiosJob{BiosConfigInfo: outcome.stage.biosConfigInfo}
		case hostBootConfigStagePollingBiosSetup:
			machineState = machinemodel.MachineStatePollingBiosSetup{RetryCount: outcome.stage.retryCount}
		default:
			info := outcome.stage.setBootOrderInfo
			machineState = machinemodel.MachineStateSetBootOrder{SetBootOrderInfo: &info}
		}
		return statecontroller.Transition[State](hostInitState(machineState)), nil
	case hostBootConfigComplete:
		return statecontroller.Transition[State](hostInitState(machinemodel.MachineStateMeasuring{
			MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements,
		})), nil
	case hostBootConfigWait:
		return statecontroller.Wait[State](outcome.text), nil
	}
	return statecontroller.Transition[State](machinemodel.ManagedHostStateFailed{
		Details: machinemodel.FailureDetails{
			Cause:    machinemodel.FailureCauseBiosSetupFailed{Err: outcome.text},
			FailedAt: time.Now().UTC(),
			Source:   machinemodel.FailureSourceStateMachineArea{Area: machinemodel.StateMachineAreaHostInit},
		},
		MachineID:  snap.HostSnapshot.ID,
		RetryCount: 0,
	}), nil
}

// --- handler/bios_config.rs -----------------------------------------------------

// hostBmcUnavailable is bmc_unavailable (bios_config.rs:91): the BMC did
// not answer, or answered 503.
func hostBmcUnavailable(err error) bool {
	var ae *bmcexplorer.ActionError
	if !errors.As(err, &ae) {
		return false
	}
	if ae.IsUnreachable() {
		return true
	}
	status, ok := ae.BmcStatus()
	return ok && status == 503
}

// hostRebootAfterFailedBmcWrite is the reboot both configure_host_bios and
// set_host_boot_order trigger after a failed write: a restart when no
// reboot was ever requested, else trigger_reboot_if_needed.
func (h *Handler) hostRebootAfterFailedBmcWrite(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (RebootStatus, error) {
	if snap.HostSnapshot.Row.LastRebootRequested == nil {
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return RebootStatus{}, err
		}
		return RebootStatus{IncreaseRetryCount: true, Status: "Restarted host"}, nil
	}
	return h.triggerRebootIfNeeded(ctx, snap.HostSnapshot, snap, nil, hctx)
}

// configureHostBios is configure_host_bios (bios_config.rs:102). A nil
// BiosConfigInfo is WaitingForBmc or WaitingForReboot with the reason.
func (h *Handler) configureHostBios(ctx context.Context, snap *Snapshot, bmc *bmcexplorer.Actions, bootInterface *hostBootInterfaceTarget, retryCount uint32, hctx *HandlerContext) (*machinemodel.BiosConfigInfo, string, error) {
	outcome, err := bmc.Apply(ctx, hctx.Services.Site.Host.Platform, bootInterface, len(snap.HostSnapshot.AssociatedDpuMachineIDs()))
	if err != nil {
		if hostBmcUnavailable(err) {
			// The BMC did not answer: retry without restarting the host.
			return nil, fmt.Sprintf("applying the platform settings failed: %s; waiting for the BMC to answer", hostInitPlatformErrorText(err)), nil
		}
		// If machine_setup failed, reboot to potentially work around a
		// known race between the DPU UEFI and the BMC, where if the BMC is
		// not up when DPU UEFI runs, then Attributes might not come through.
		rebootStatus, rebootErr := h.hostRebootAfterFailedBmcWrite(ctx, snap, hctx)
		if rebootErr != nil {
			return nil, "", rebootErr
		}
		return nil, fmt.Sprintf("applying the platform settings failed: %s; triggered host reboot: %s",
			hostInitPlatformErrorText(err), hostInitRebootStatusDebug(rebootStatus)), nil
	}
	info := machinemodel.BiosConfigInfo{BiosJobID: outcome.VendorJobID(), RetryCount: retryCount}
	if info.BiosJobID != nil {
		info.BiosConfigState = machinemodel.BiosConfigStateWaitForBiosJobScheduled{}
	} else {
		info.BiosConfigState = machinemodel.BiosConfigStateRebootHost{}
	}
	return &info, "", nil
}

// biosConfigJobAdvanceKind tells the BiosConfigJobAdvanceOutcome variants
// apart (bios_config.rs:51).
type biosConfigJobAdvanceKind int

const (
	biosConfigJobContinue biosConfigJobAdvanceKind = iota
	// biosConfigJobDone: the BIOS job completed; verify the settings.
	biosConfigJobDone
	biosConfigJobFailed
	// biosConfigJobWait: same state, but wait.
	biosConfigJobWait
	// biosConfigJobRetryPlatformConfiguration: re-run machine_setup after
	// successful power/BMC recovery from a failed BIOS job.
	biosConfigJobRetryPlatformConfiguration
)

type biosConfigJobAdvance struct {
	kind       biosConfigJobAdvanceKind
	info       machinemodel.BiosConfigInfo
	text       string
	retryCount uint32
}

// tryBiosRecoveryAttempt is try_bios_recovery_attempt (bios_config.rs:385):
// enter HandleBiosJobFailure recovery, or fail when the budget is
// exhausted. ok is false for the Failed outcome, whose text is failure.
func tryBiosRecoveryAttempt(cfg Config, retryCount uint32, biosJobID *string, failure string) (info machinemodel.BiosConfigInfo, failed string, ok bool) {
	if retryCount >= cfg.MaxBiosConfigRetries {
		return machinemodel.BiosConfigInfo{}, fmt.Sprintf("%s (automated BIOS recovery exhausted after %d retries)", failure, cfg.MaxBiosConfigRetries), false
	}
	return machinemodel.BiosConfigInfo{
		BiosJobID: biosJobID,
		BiosConfigState: machinemodel.BiosConfigStateHandleBiosJobFailure{
			Failure:    failure,
			PowerState: machinemodel.PowerStateOff,
		},
		RetryCount: retryCount + 1,
	}, "", true
}

func biosRecoveryAdvance(cfg Config, retryCount uint32, biosJobID *string, failure string) biosConfigJobAdvance {
	info, failed, ok := tryBiosRecoveryAttempt(cfg, retryCount, biosJobID, failure)
	if !ok {
		return biosConfigJobAdvance{kind: biosConfigJobFailed, text: failed}
	}
	return biosConfigJobAdvance{kind: biosConfigJobContinue, info: info}
}

// hostVendorJobID is `VendorJobId::new(job_id).ok()`: an id that is empty
// after trimming is rejected.
func hostVendorJobID(jobID *string) (string, bool) {
	if jobID == nil || strings.TrimSpace(*jobID) == "" {
		return "", false
	}
	return *jobID, true
}

// readBiosJob is read_bios_job (bios_config.rs:416): the job a job-polling
// substate waits for, and where it stands. statusErr is the failed status
// read, which the caller judges.
func readBiosJob(ctx context.Context, bmc *bmcexplorer.Actions, snap *Snapshot, info machinemodel.BiosConfigInfo) (jobID string, status bmcexplorer.OperationStatus, statusErr error, err error) {
	jobID, ok := hostVendorJobID(info.BiosJobID)
	if !ok {
		state, debugErr := machinemodel.DebugString(info.BiosConfigState)
		if debugErr != nil {
			return "", status, nil, statecontroller.GenericError(debugErr)
		}
		return "", status, nil, statecontroller.GenericError(fmt.Errorf("%s requires bios_job_id for host %s", state, snap.HostSnapshot.ID))
	}
	// vendor_job_status (bios_config.rs:437)
	status, statusErr = bmc.OperationStatus(ctx, bmcexplorer.IdracJob(jobID))
	return jobID, status, statusErr, nil
}

// advanceBiosConfigJob is advance_bios_config_job (bios_config.rs:197): one
// step of the BIOS config job wait state machine.
func (h *Handler) advanceBiosConfigJob(ctx context.Context, snap *Snapshot, bmc *bmcexplorer.Actions, info machinemodel.BiosConfigInfo, hctx *HandlerContext) (biosConfigJobAdvance, error) {
	cfg := hctx.Services.Site.MachineStateController
	switch state := info.BiosConfigState.(type) {
	case machinemodel.BiosConfigStateWaitForBiosJobScheduled:
		jobID, status, statusErr, err := readBiosJob(ctx, bmc, snap, info)
		if err != nil {
			return biosConfigJobAdvance{}, err
		}
		if statusErr != nil {
			return biosConfigJobAdvance{}, platformError("get_job_state", statusErr)
		}
		switch status.Kind {
		case bmcexplorer.OperationFailed:
			failure := fmt.Sprintf("BIOS job %s failed with state %s", jobID, hostInitOperationStatusDebug(status, false))
			// Transitioning to HandleBiosJobFailure (power cycle + BMC reset).
			return biosRecoveryAdvance(cfg, info.RetryCount, info.BiosJobID, failure), nil
		case bmcexplorer.OperationCompleted:
			// The BIOS job completed before scheduling was observed;
			// skipping reboot.
			return biosConfigJobAdvance{kind: biosConfigJobDone}, nil
		case bmcexplorer.OperationAwaitingReset:
			return biosConfigJobAdvance{kind: biosConfigJobContinue, info: machinemodel.BiosConfigInfo{
				BiosJobID:       info.BiosJobID,
				BiosConfigState: machinemodel.BiosConfigStateRebootHost{},
				RetryCount:      info.RetryCount,
			}}, nil
		}
		return biosConfigJobAdvance{}, statecontroller.GenericError(fmt.Errorf(
			"waiting for BIOS job %s to be scheduled; current state: %s", jobID, hostInitOperationStatusDebug(status, false)))

	case machinemodel.BiosConfigStateRebootHost:
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return biosConfigJobAdvance{}, err
		}
		if info.BiosJobID == nil {
			return biosConfigJobAdvance{kind: biosConfigJobDone}, nil
		}
		return biosConfigJobAdvance{kind: biosConfigJobContinue, info: machinemodel.BiosConfigInfo{
			BiosJobID:       info.BiosJobID,
			BiosConfigState: machinemodel.BiosConfigStateWaitForBiosJobCompletion{},
			RetryCount:      info.RetryCount,
		}}, nil

	case machinemodel.BiosConfigStateWaitForBiosJobCompletion:
		const jobQueryWaitMinutes = 5
		jobID, status, statusErr, err := readBiosJob(ctx, bmc, snap, info)
		if err != nil {
			return biosConfigJobAdvance{}, err
		}
		if statusErr != nil {
			minutesSinceStateChange := chronoMinutes(snap.HostSnapshot.State.Version.SinceStateChange())
			if minutesSinceStateChange < jobQueryWaitMinutes {
				return biosConfigJobAdvance{}, platformError("get_job_state", statusErr)
			}
			failure := fmt.Sprintf("BIOS config job %s lookup failed after %d min: %s", jobID, minutesSinceStateChange, hostInitPlatformErrorText(statusErr))
			return biosRecoveryAdvance(cfg, info.RetryCount, info.BiosJobID, failure), nil
		}
		switch status.Kind {
		case bmcexplorer.OperationCompleted:
			return biosConfigJobAdvance{kind: biosConfigJobDone}, nil
		case bmcexplorer.OperationFailed:
			failure := fmt.Sprintf("BIOS config job %s failed with state %s", jobID, hostInitOperationStatusDebug(status, false))
			return biosRecoveryAdvance(cfg, info.RetryCount, info.BiosJobID, failure), nil
		}
		return biosConfigJobAdvance{}, statecontroller.GenericError(fmt.Errorf(
			"waiting for BIOS job %s to complete; current state: %s", jobID, hostInitOperationStatusDebug(status, false)))

	case machinemodel.BiosConfigStateHandleBiosJobFailure:
		// Core connects again here instead of using the caller's client.
		bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			return biosConfigJobAdvance{}, err
		}
		current, err := powerState(ctx, bmc)
		if err != nil {
			return biosConfigJobAdvance{}, platformError("get_power_state", err)
		}
		switch state.PowerState {
		case machinemodel.PowerStateOff:
			if !powerIs(current, bmcexplorer.PowerStateOff) {
				if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceOff); err != nil {
					return biosConfigJobAdvance{}, err
				}
				return biosConfigJobAdvance{kind: biosConfigJobWait, text: fmt.Sprintf(
					"HandleBiosJobFailure: waiting for power down; current power state: %s; failure: %s",
					powerStateName(current), state.Failure)}, nil
			}
			// Resetting BMC after BIOS job failure.
			if err := bmc.BmcReset(ctx); err != nil {
				return biosConfigJobAdvance{}, platformError("bmc_reset", err)
			}
			return biosConfigJobAdvance{kind: biosConfigJobContinue, info: machinemodel.BiosConfigInfo{
				BiosJobID: info.BiosJobID,
				BiosConfigState: machinemodel.BiosConfigStateHandleBiosJobFailure{
					Failure:    state.Failure,
					PowerState: machinemodel.PowerStateOn,
				},
				RetryCount: info.RetryCount,
			}}, nil
		case machinemodel.PowerStateOn:
			if !powerIs(current, bmcexplorer.PowerStateOn) {
				if time.Since(hostLastRebootRequestedOrStateTime(snap)) < cfg.PowerDownWait {
					return biosConfigJobAdvance{kind: biosConfigJobWait, text: fmt.Sprintf(
						"HandleBiosJobFailure: waiting for BMC to come back online; failure: %s", state.Failure)}, nil
				}
				if err := handlerHostPowerControl(ctx, snap, hctx, ResetOn); err != nil {
					return biosConfigJobAdvance{}, err
				}
				return biosConfigJobAdvance{kind: biosConfigJobWait, text: fmt.Sprintf(
					"HandleBiosJobFailure: powering on after BMC reset; failure: %s", state.Failure)}, nil
			}
			// BMC reset complete; re-running platform configuration
			// (machine_setup): a power cycle does not apply BIOS attributes.
			return biosConfigJobAdvance{kind: biosConfigJobRetryPlatformConfiguration, retryCount: info.RetryCount}, nil
		}
		return biosConfigJobAdvance{}, statecontroller.GenericError(fmt.Errorf(
			"HandleBiosJobFailure: unexpected power state %s for %s", state.PowerState, snap.HostSnapshot.ID))
	}
	return biosConfigJobAdvance{}, statecontroller.GenericError(fmt.Errorf("unknown BiosConfigState %T", info.BiosConfigState))
}

// hostLastRebootRequestedOrStateTime is the base time the job-failure
// recoveries wait from: the last reboot request, else the state's entry.
func hostLastRebootRequestedOrStateTime(snap *Snapshot) time.Time {
	if last := snap.HostSnapshot.Row.LastRebootRequested; last != nil {
		return last.Time
	}
	return snap.HostSnapshot.State.Version.Timestamp()
}

// pollingBiosSetupKind tells the PollingBiosSetupOutcome variants apart
// (bios_config.rs:67).
type pollingBiosSetupKind int

const (
	pollingBiosSetupVerified pollingBiosSetupKind = iota
	pollingBiosSetupWait
	pollingBiosSetupEnterRecovery
	pollingBiosSetupFailed
)

type pollingBiosSetup struct {
	kind pollingBiosSetupKind
	text string
	info machinemodel.BiosConfigInfo
}

// advancePollingBiosSetup is advance_polling_bios_setup (bios_config.rs:444).
func (h *Handler) advancePollingBiosSetup(ctx context.Context, snap *Snapshot, bmc *bmcexplorer.Actions, retryCount uint32, bootInterface *hostBootInterfaceTarget) (pollingBiosSetup, error) {
	cfg := h.site.MachineStateController
	stuckFor := snap.HostSnapshot.State.Version.SinceStateChange()

	inEffect, err := bmc.InEffect(ctx, bootInterface)
	switch {
	case err != nil:
		// Failed to check BIOS setup status, will retry.
		return pollingBiosSetup{kind: pollingBiosSetupWait, text: fmt.Sprintf(
			"Failed to check BIOS setup status: %s. Will retry.", hostInitPlatformErrorText(err))}, nil
	case inEffect:
		return pollingBiosSetup{kind: pollingBiosSetupVerified}, nil
	}
	// escalate_stuck_polling_bios_setup (bios_config.rs:483)
	if stuckFor > cfg.PollingBiosSetupStuckThreshold {
		// PollingBiosSetup stuck; attempting HandleBiosJobFailure recovery
		// (power-off + BMC reset + power-on + re-run machine_setup).
		failure := fmt.Sprintf("PollingBiosSetup stuck for %d minutes (is_bios_setup returned false)", chronoMinutes(stuckFor))
		info, failed, ok := tryBiosRecoveryAttempt(cfg, retryCount, nil, failure)
		if !ok {
			return pollingBiosSetup{kind: pollingBiosSetupFailed, text: failed}, nil
		}
		return pollingBiosSetup{kind: pollingBiosSetupEnterRecovery, info: info}, nil
	}
	return pollingBiosSetup{kind: pollingBiosSetupWait, text: fmt.Sprintf(
		"Polling BIOS setup status, waiting for settings to be applied (retry_count=%d)", retryCount)}, nil
}
