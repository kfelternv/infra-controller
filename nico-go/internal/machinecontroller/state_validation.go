package machinecontroller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// BomValidationConfig is `[bom_validation]`
// (machine-controller/src/config/bom_validation.rs:23). The site config
// field is `#[serde(default)]` (api-core/src/cfg/file.rs:790) and the struct
// derives Default, so a site file without the section has every field at
// its zero value: validation disabled and both intervals zero. (A file that
// has the section but omits an interval gets 300 s for it,
// default_bom_validation_interval.)
type BomValidationConfig struct {
	// Enabled is `enabled`.
	Enabled bool
	// IgnoreUnassignedMachines is `ignore_unassigned_machines`.
	IgnoreUnassignedMachines bool
	// AllowAllocationOnValidationFailure is
	// `allow_allocation_on_validation_failure`.
	AllowAllocationOnValidationFailure bool
	// FindMatchInterval is `find_match_interval`.
	FindMatchInterval time.Duration
	// AutoGenerateMissingSku is `auto_generate_missing_sku`.
	AutoGenerateMissingSku bool
	// AutoGenerateMissingSkuInterval is `auto_generate_missing_sku_interval`.
	AutoGenerateMissingSkuInterval time.Duration
}

// MachineValidationConfig is `[machine_validation_config]`
// (machine-controller/src/config/machine_validation.rs). Its Default impl
// is disabled, a 60 s run interval and a 24 h stale run timeout; the site
// config field is `#[serde(default)]` (api-core/src/cfg/file.rs:748). The
// states read only Enabled.
type MachineValidationConfig struct {
	Enabled         bool
	RunInterval     time.Duration
	StaleRunTimeout time.Duration
}

// ValidationConfig is the site configuration the BomValidating, Validation
// and Failed states read.
type ValidationConfig struct {
	BomValidation     BomValidationConfig
	MachineValidation MachineValidationConfig
}

func defaultValidationConfig() ValidationConfig {
	return ValidationConfig{
		BomValidation: BomValidationConfig{},
		MachineValidation: MachineValidationConfig{
			Enabled:         false,
			RunInterval:     60 * time.Second,
			StaleRunTimeout: 24 * time.Hour,
		},
	}
}

// handleValidation is the Validation arm (handler.rs:2783).
func (h *Handler) handleValidation(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, state machinemodel.ManagedHostStateValidation, hctx *HandlerContext) (Outcome, error) {
	switch vs := state.ValidationState.(type) {
	case machinemodel.ValidationStateMachineValidation:
		return h.validationHandleMachineValidationState(ctx, vs.MachineValidation, snap, hctx)
	}
	return Outcome{}, statecontroller.InvalidState(fmt.Sprintf("unknown validation state %T", state.ValidationState))
}

// ---------------------------------------------------------------------------
// Boot interface resolution (boot_interface.rs, handler.rs:5313-5346,
// handler.rs:6758)

type validationBootResolution int

const (
	// validationBootReady is BootInterfaceResolution::Ready.
	validationBootReady validationBootResolution = iota
	// validationBootAwaitingNic is BootInterfaceResolution::AwaitingNic.
	validationBootAwaitingNic
	// validationBootMissing is BootInterfaceResolution::Missing.
	validationBootMissing
)

// validationPickBootPrediction is pick_boot_prediction
// (api-model/src/machine/mod.rs:434): the declared primary, else the sole
// non-underlay prediction.
func validationPickBootPrediction(predictions []machinedb.PredictedBootInterface) (machinedb.PredictedBootInterface, bool) {
	for _, p := range predictions {
		if p.PrimaryInterface {
			return p, true
		}
	}
	var only machinedb.PredictedBootInterface
	count := 0
	for _, p := range predictions {
		if p.ExpectedNetworkSegmentType != machinemodel.NetworkSegmentTypeUnderlay {
			if count == 0 {
				only = p
			}
			count++
		}
	}
	return only, count == 1
}

// validationBootInterfaceTarget is boot_interface_target
// (boot_interface.rs:44): the host's own interface row wins (its captured
// pair, else its MAC alone); without a row the predicted boot interface
// answers.
func validationBootInterfaceTarget(snap *Snapshot, predictions []machinedb.PredictedBootInterface) *explorermodel.MachineBootInterfaceTarget {
	if pair, ok := snap.BootInterface(); ok {
		return &explorermodel.MachineBootInterfaceTarget{
			MacAddress:     nettype.MAC(pair.MacAddress),
			InterfaceID:    pair.InterfaceID,
			HasInterfaceID: true,
		}
	}
	if mac, ok := snap.BootInterfaceMac(); ok {
		return &explorermodel.MachineBootInterfaceTarget{MacAddress: nettype.MAC(mac)}
	}
	prediction, ok := validationPickBootPrediction(predictions)
	if !ok {
		return nil
	}
	// PredictedMachineInterface::boot_interface: the pair when the
	// prediction carries a non-empty Redfish id.
	if prediction.BootInterfaceID != nil && *prediction.BootInterfaceID != "" {
		return &explorermodel.MachineBootInterfaceTarget{
			MacAddress:     nettype.MAC(prediction.MacAddress),
			InterfaceID:    *prediction.BootInterfaceID,
			HasInterfaceID: true,
		}
	}
	return &explorermodel.MachineBootInterfaceTarget{MacAddress: nettype.MAC(prediction.MacAddress)}
}

// validationResolveBootInterfaceForStep is resolve_boot_interface_for_step
// (handler.rs:5334) without an explicit target: load_boot_predictions, then
// resolve_boot_interface / classify_boot_interface (boot_interface.rs:122).
func validationResolveBootInterfaceForStep(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (validationBootResolution, *explorermodel.MachineBootInterfaceTarget, error) {
	predictions, err := machinedb.PredictedBootInterfacesByMachineID(ctx, hctx.Services.DB, snap.HostSnapshot.ID)
	if err != nil {
		return validationBootMissing, nil, dbErr(err)
	}
	target := validationBootInterfaceTarget(snap, predictions)
	switch {
	case target != nil:
		return validationBootReady, target, nil
	case !snap.HasManagedDpus():
		return validationBootAwaitingNic, nil, nil
	}
	return validationBootMissing, nil, nil
}

// validationRequireBootInterface is require_boot_interface (handler.rs:6758).
// A nil target with a nil error is RequiredBootInterface::Wait; waitMessage
// is then the shared wait text.
func validationRequireBootInterface(hostID machinemodel.MachineID, resolution validationBootResolution, target *explorermodel.MachineBootInterfaceTarget, activity string) (ready *explorermodel.MachineBootInterfaceTarget, waitMessage string, err error) {
	switch resolution {
	case validationBootReady:
		return target, "", nil
	case validationBootAwaitingNic:
		return nil, fmt.Sprintf("Waiting for zero-DPU host %s to discover its boot NIC before %s.", hostID, activity), nil
	}
	return nil, "", statecontroller.GenericError(fmt.Errorf("missing boot interface for host: %s", hostID))
}

// ---------------------------------------------------------------------------
// Host boot config inspection (handler/host_boot_config.rs:84-250)

type validationBootConfigDecision int

const (
	// validationDecisionConfigureBios is HostBootConfigDecision::ConfigureBios.
	validationDecisionConfigureBios validationBootConfigDecision = iota
	// validationDecisionSetBootOrder is HostBootConfigDecision::SetBootOrder.
	validationDecisionSetBootOrder
	// validationDecisionComplete is HostBootConfigDecision::Complete.
	validationDecisionComplete
)

// validationBootConfigInspection is HostBootConfigInspection.
type validationBootConfigInspection struct {
	isBiosSetup      bool
	isBootOrderSetup *bool
}

// validationDecideHostBootConfig is decide_host_boot_config
// (host_boot_config.rs:130).
func validationDecideHostBootConfig(inspection validationBootConfigInspection) validationBootConfigDecision {
	switch {
	case !inspection.isBiosSetup:
		return validationDecisionConfigureBios
	case inspection.isBootOrderSetup != nil && !*inspection.isBootOrderSetup:
		return validationDecisionSetBootOrder
	}
	return validationDecisionComplete
}

// validationShouldSkipBootOrderRemediation is
// should_skip_boot_order_remediation (host_boot_config.rs:409).
func validationShouldSkipBootOrderRemediation(snap *Snapshot) (bool, error) {
	hw, err := snap.HostSnapshot.SkuHardwareInfo()
	if err != nil {
		return false, statecontroller.GenericError(fmt.Errorf("hardware info of %s: %w", snap.HostSnapshot.ID, err))
	}
	return hw != nil && hw.IsDgxH100(), nil
}

// validationInspectHostBootConfig is inspect_host_boot_config
// (host_boot_config.rs:147).
func validationInspectHostBootConfig(ctx context.Context, bmc *bmcexplorer.Actions, snap *Snapshot, bootInterface *explorermodel.MachineBootInterfaceTarget) (validationBootConfigInspection, error) {
	// platform_settings_in_effect (bios_config.rs:186)
	isBiosSetup, err := bmc.InEffect(ctx, bootInterface)
	if err != nil {
		return validationBootConfigInspection{}, platformError("is_bios_setup", err)
	}
	skip, err := validationShouldSkipBootOrderRemediation(snap)
	if err != nil {
		return validationBootConfigInspection{}, err
	}
	if !isBiosSetup || skip {
		return validationBootConfigInspection{isBiosSetup: isBiosSetup}, nil
	}
	isBootOrderSetup, err := bmc.BootOrderInEffect(ctx, *bootInterface)
	if err != nil {
		return validationBootConfigInspection{}, platformError("is_boot_order_setup", err)
	}
	return validationBootConfigInspection{isBiosSetup: isBiosSetup, isBootOrderSetup: &isBootOrderSetup}, nil
}

// validationCheckHostBootConfig is check_host_boot_config
// (host_boot_config.rs:173) with HostBootConfigDpuFreshness::CurrentHostState
// and no explicit target. A non-empty waitReason is
// HostBootConfigCheckOutcome::Wait. log_host_config (diagnostic logging of
// the BIOS attributes) is not ported.
func (h *Handler) validationCheckHostBootConfig(ctx context.Context, bmc *bmcexplorer.Actions, snap *Snapshot, hctx *HandlerContext) (decision validationBootConfigDecision, waitReason string, err error) {
	// should_wait_for_dpus_before_host_boot_config (host_boot_config.rs:418)
	if snap.HasManagedDpus() && !h.areDpusUpTriggerRebootIfNeeded(ctx, snap, hctx) {
		return 0, "Waiting for DPUs to come up.", nil
	}
	resolution, target, err := validationResolveBootInterfaceForStep(ctx, snap, hctx)
	if err != nil {
		return 0, "", err
	}
	bootInterface, waitMessage, err := validationRequireBootInterface(snap.HostSnapshot.ID, resolution, target, "configuring boot")
	if err != nil {
		return 0, "", err
	}
	if bootInterface == nil {
		return 0, waitMessage, nil
	}
	inspection, err := validationInspectHostBootConfig(ctx, bmc, snap, bootInterface)
	if err != nil {
		return 0, "", err
	}
	return validationDecideHostBootConfig(inspection), "", nil
}

// validationInitialSetBootOrderInfo is initial_set_boot_order_info
// (host_boot_config.rs:388).
func validationInitialSetBootOrderInfo() machinemodel.SetBootOrderInfo {
	return machinemodel.SetBootOrderInfo{
		SetBootOrderJid:   nil,
		SetBootOrderState: machinemodel.SetBootOrderStateSetBootOrder{},
		RetryCount:        0,
	}
}

// validationPlatformErrorText is the Display of the PlatformError a BMC
// capability call returned.
func validationPlatformErrorText(err error) string {
	var action *bmcexplorer.ActionError
	if errors.As(err, &action) {
		return action.ControllerPlatformError()
	}
	return err.Error()
}

// validationUnportedBMC returns the error to stop with when err is a BMC
// capability this port does not implement for the host's vendor
// (bmcexplorer.ActionErrUnported). Core would have received a real answer
// from the BMC there, so the branches that tolerate a Redfish error (retry,
// wait, do nothing) must not swallow it.
func validationUnportedBMC(err error) error {
	var action *bmcexplorer.ActionError
	if errors.As(err, &action) && action.Kind == bmcexplorer.ActionErrUnported {
		return statecontroller.GenericError(err)
	}
	return nil
}
