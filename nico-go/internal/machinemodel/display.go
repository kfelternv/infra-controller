package machinemodel

import (
	"fmt"
	"reflect"
	"strings"
)

// CurrentStateModelVersion is CURRENT_STATE_MODEL_VERSION (mod.rs).
const CurrentStateModelVersion = 3

// MaxFirmwareUpgradeRetries is MAX_FIRMWARE_UPGRADE_RETRIES (mod.rs:2102).
const MaxFirmwareUpgradeRetries = 5

// minValue is `map.values().min()` under the derived Ord. ok is false for
// an empty map.
func minValue[K comparable, V any](m map[K]V) (min V, ok bool) {
	for _, v := range m {
		if !ok || Compare(v, min) < 0 {
			min, ok = v, true
		}
	}
	return min, ok
}

func debugOr[V any](v V, ok bool, missing string) string {
	if !ok {
		return missing
	}
	return mustDebug(v)
}

// FailureCauseDisplay is `impl Display for FailureCause` (mod.rs:3270).
func FailureCauseDisplay(c FailureCause) string {
	switch c := c.(type) {
	case FailureCauseUnhandledState:
		return "UnknownState"
	case FailureCauseDpfProvisioning:
		return "DpfProvisioning " + c.Err
	}
	return variantRustName(c)
}

// FailureCauseMetricLabel is FailureCause::metric_label (mod.rs:3246).
func FailureCauseMetricLabel(c FailureCause) string {
	switch c.(type) {
	case FailureCauseNoError:
		return "no_error"
	case FailureCauseNVMECleanFailed:
		return "nvme_clean_failed"
	case FailureCauseDiscovery:
		return "discovery"
	case FailureCauseReprovisioning:
		return "reprovisioning"
	case FailureCauseMachineValidation:
		return "machine_validation"
	case FailureCauseUnhandledState:
		return "unhandled_state"
	case FailureCauseMeasurementsFailedSignatureCheck:
		return "measurements_failed_signature_check"
	case FailureCauseMeasurementsRetired:
		return "measurements_retired"
	case FailureCauseMeasurementsRevoked:
		return "measurements_revoked"
	case FailureCauseMeasurementsCAValidationFailed:
		return "measurements_ca_validation_failed"
	case FailureCauseMeasurementsNotReceived:
		return "measurements_not_received"
	case FailureCauseDpfProvisioning:
		return "dpf_provisioning"
	case FailureCauseSpdmAttestationFailed:
		return "spdm_attestation_failed"
	case FailureCauseBiosSetupFailed:
		return "bios_setup_failed"
	}
	panic(fmt.Sprintf("machinemodel: unknown FailureCause %T", c))
}

// String is `impl Display for FailureDetails`: "{source}/{cause}".
func (d FailureDetails) String() string {
	return mustDebug(d.Source) + "/" + FailureCauseDisplay(d.Cause)
}

// DecommissioningStateDisplay is `impl Display for DecommissioningState`
// (mod.rs:3347).
func DecommissioningStateDisplay(s DecommissioningState) string {
	if h, ok := s.(DecommissioningStateDeconfiguringHost); ok {
		return "DeconfiguringHost/" + mustDebug(h.DeconfiguringState)
	}
	return variantRustName(s)
}

// Display is `impl Display for ManagedHostState` (mod.rs:3374).
func Display(s ManagedHostState) string {
	switch s := s.(type) {
	case ManagedHostStateConfigureAstra:
		return "ConfigureAstra/" + variantRustName(s.ConfigureAstraState)
	case ManagedHostStateDpuDiscoveringState:
		// The min state is the least processed DPU, which is what blocks
		// the state machine.
		v, ok := minValue(s.DpuStates.States)
		return "DPUDiscovering/" + debugOr(v, ok, "Unknown")
	case ManagedHostStateDPUInit:
		v, ok := minValue(s.DpuStates.States)
		return "DPUInitializing/" + debugOr(v, ok, "Unknown")
	case ManagedHostStateHostInit:
		return "HostInitializing/" + mustDebug(s.MachineState)
	case ManagedHostStateReady:
		return "Ready"
	case ManagedHostStateDecommissioning:
		return "Decommissioning/" + DecommissioningStateDisplay(s.DecommissioningState)
	case ManagedHostStateReset:
		return "Reset/" + mustDebug(s.ResetState)
	case ManagedHostStateBootConfiguring:
		return "BootConfiguring/" + variantRustName(s.BootConfigState)
	case ManagedHostStateMaintenance:
		return "Maintenance(" + mustDebug(s.Operation) + ")"
	case ManagedHostStateNicFirmwareUpdating:
		return "NicFirmwareUpdating/" + variantRustName(s.Operation.Phase)
	case ManagedHostStateAssigned:
		if r, ok := s.InstanceState.(InstanceStateDPUReprovision); ok {
			v, ok := minValue(r.DpuStates.States)
			return "Assigned/Reprovision/" + debugOr(v, ok, "Unknown")
		}
		return "Assigned/" + mustDebug(s.InstanceState)
	case ManagedHostStateWaitingForCleanup:
		return "WaitingForCleanup/" + mustDebug(s.CleanupState)
	case ManagedHostStateForceDeletion:
		return "ForceDeletion"
	case ManagedHostStateFailed:
		return "Failed/" + FailureCauseDisplay(s.Details.Cause)
	case ManagedHostStateDPUReprovision:
		v, ok := minValue(s.DpuStates.States)
		return "Reprovisioning/" + debugOr(v, ok, "Unknown")
	case ManagedHostStateHostReprovision:
		return "HostReprovisioning/" + mustDebug(s.ReprovisionState)
	case ManagedHostStateRotatingBmc:
		return "RotatingBmc"
	case ManagedHostStateRotatingHostUefi:
		return "RotatingHostUefi/" + mustDebug(s.UefiSetupInfo.UefiSetupState)
	case ManagedHostStateRotatingDpuUefi:
		return "RotatingDpuUefi/" + s.DpuMachineID.String()
	case ManagedHostStateRotatingNicLockdown:
		return "RotatingNicLockdown"
	case ManagedHostStateMeasuring:
		return "Measuring/" + mustDebug(s.MeasuringState)
	case ManagedHostStatePostAssignedMeasuring:
		switch m := s.AttestationMode.(type) {
		case AttestationModeMeasuredBoot:
			return "PostAssignedMeasuring/MeasuredBoot/" + mustDebug(m.MeasuringState)
		case AttestationModeSpdmAttestation:
			return "PostAssignedMeasuring/SpdmAttestation/" + mustDebug(m.SpdmMeasuringState)
		}
	case ManagedHostStatePreAssignedMeasuring:
		return "PreAssignedMeasuring/" + mustDebug(s.SpdmMeasuringState)
	case ManagedHostStateCreated:
		return "Created"
	case ManagedHostStateBomValidating:
		return "BomValidating/" + mustDebug(s.BomValidatingState)
	case ManagedHostStateValidation:
		return mustDebug(s.ValidationState)
	case ManagedHostStateStartAssignmentCycle:
		return "StartAssignmentCycle"
	}
	panic(fmt.Sprintf("machinemodel: Display of unset or unknown ManagedHostState %T", s))
}

// DpuStateString is ManagedHostState::dpu_state_string (mod.rs:3494): the
// host state as seen from one DPU.
func DpuStateString(s ManagedHostState, dpuID DpuMachineID) string {
	switch s := s.(type) {
	case ManagedHostStateDpuDiscoveringState:
		v, ok := s.DpuStates.States[dpuID]
		return debugOr(v, ok, "Unknown DPU")
	case ManagedHostStateDPUInit:
		v, ok := s.DpuStates.States[dpuID]
		return "DPUInitializing/" + debugOr(v, ok, "Unknown DPU")
	case ManagedHostStateAssigned:
		if r, ok := s.InstanceState.(InstanceStateDPUReprovision); ok {
			v, ok := r.DpuStates.States[dpuID]
			return "Assigned/Reprovision/" + debugOr(v, ok, "Unknown DPU")
		}
	case ManagedHostStateDPUReprovision:
		v, ok := s.DpuStates.States[dpuID]
		return "Reprovisioning/" + debugOr(v, ok, "Unknown DPU")
	case ManagedHostStateRotatingHostUefi:
		return "RotatingHostUefi"
	case ManagedHostStateRotatingDpuUefi:
		return "RotatingDpuUefi"
	}
	return Display(s)
}

// ---------------------------------------------------------------------------
// Predicates (mod.rs:2104-2196)

func dpfStateActive(s DpfState) bool {
	switch s.(type) {
	case DpfStateWaitingForReady, DpfStateHandleReboot:
		return true
	}
	return false
}

// DpuReprovisionStatesOf is ManagedHostState::dpu_reprovision_states.
func DpuReprovisionStatesOf(s ManagedHostState) (DpuReprovisionStates, bool) {
	switch s := s.(type) {
	case ManagedHostStateDPUReprovision:
		return s.DpuStates, true
	case ManagedHostStateAssigned:
		if r, ok := s.InstanceState.(InstanceStateDPUReprovision); ok {
			return r.DpuStates, true
		}
	}
	return DpuReprovisionStates{}, false
}

// AsReprovisionState is ManagedHostState::as_reprovision_state.
func AsReprovisionState(s ManagedHostState, dpuID DpuMachineID) (ReprovisionState, bool) {
	states, ok := DpuReprovisionStatesOf(s)
	if !ok {
		return nil, false
	}
	r, ok := states.States[dpuID]
	return r, ok
}

// SuppressesExplorationForDpf is ManagedHostState::suppresses_exploration_for_dpf.
func SuppressesExplorationForDpf(s ManagedHostState) bool {
	if init, ok := s.(ManagedHostStateDPUInit); ok {
		for _, st := range init.DpuStates.States {
			if d, ok := st.(DpuInitStateDpfStates); ok && dpfStateActive(d.State) {
				return true
			}
		}
		return false
	}
	states, ok := DpuReprovisionStatesOf(s)
	if !ok {
		return false
	}
	for _, st := range states.States {
		if d, ok := st.(ReprovisionStateDpfStates); ok && dpfStateActive(d.Substate) {
			return true
		}
	}
	return false
}

// AcceptsMaintenanceRequest is ManagedHostState::accepts_maintenance_request.
func AcceptsMaintenanceRequest(s ManagedHostState) bool {
	switch s := s.(type) {
	case ManagedHostStateReady, ManagedHostStateFailed:
		return true
	case ManagedHostStateBootConfiguring:
		switch s.BootConfigState.(type) {
		case ReadyBootConfigStatePrepare, ReadyBootConfigStateFailed:
			return true
		}
	}
	return false
}

// MaintenanceForRequest is ManagedHostState::maintenance_for_request.
func MaintenanceForRequest(request MachineMaintenanceRequest) ManagedHostState {
	return ManagedHostStateMaintenance{Operation: request.Operation, Request: &request}
}

// SuppressDpuAlerts is ManagedHostState::suppress_dpu_alerts.
func SuppressDpuAlerts(s ManagedHostState) bool {
	switch s.(type) {
	case ManagedHostStateDpuDiscoveringState, ManagedHostStateDPUInit, ManagedHostStateDPUReprovision:
		return true
	}
	return false
}

// HostReproRetryCount is ManagedHostState::get_host_repro_retry_count.
func HostReproRetryCount(s ManagedHostState) uint32 {
	if h, ok := s.(ManagedHostStateHostReprovision); ok {
		return h.RetryCount
	}
	return 0
}

// HostReproRetriesExhausted is ManagedHostState::host_repro_retries_exhausted.
func HostReproRetriesExhausted(s ManagedHostState) bool {
	h, ok := s.(ManagedHostStateHostReprovision)
	return ok && h.RetryCount >= MaxFirmwareUpgradeRetries
}

// ---------------------------------------------------------------------------
// Metric names (crates/machine-controller/src/io.rs:149)

func lowerVariant(v any) string { return strings.ToLower(variantRustName(v)) }

// MetricStateNames is MachineStateControllerIO::metric_state_names.
func MetricStateNames(state ManagedHostState) (stateName, substateName string) {
	switch s := state.(type) {
	case ManagedHostStateConfigureAstra:
		return "configureastra", lowerVariant(s.ConfigureAstraState)
	case ManagedHostStateDpuDiscoveringState:
		v, ok := minValue(s.DpuStates.States)
		if !ok {
			return "unknown", "dpu"
		}
		switch v.(type) {
		case DpuDiscoveringStateInitializing:
			return "dpudiscovering", "dpuinitializing"
		case DpuDiscoveringStateConfiguring:
			return "dpudiscovering", "dpuconfiguring"
		}
		return "dpudiscovering", lowerVariant(v)
	case ManagedHostStateDPUInit:
		v, ok := minValue(s.DpuStates.States)
		if !ok {
			return "unknown", "dpu"
		}
		if _, off := v.(DpuInitStateWaitingForPlatformPowerOff); off {
			// The observed-Off wait stays part of the power-cycle metric.
			return "dpunotready", "waitingforplatformpowercycle"
		}
		return "dpunotready", lowerVariant(v)
	case ManagedHostStateHostInit:
		switch s.MachineState.(type) {
		case MachineStateMeasuring:
			return "hostnotready", "machinestatemeasuring"
		case MachineStateSpdmMeasuring:
			return "hostnotready", "machinestatespdmmeasuring"
		}
		return "hostnotready", lowerVariant(s.MachineState)
	case ManagedHostStateReady:
		return "ready", ""
	case ManagedHostStateNicFirmwareUpdating:
		return "nicfirmwareupdating", lowerVariant(s.Operation.Phase)
	case ManagedHostStateDecommissioning:
		return "decommissioning", lowerVariant(s.DecommissioningState)
	case ManagedHostStateBootConfiguring:
		return "bootconfiguring", lowerVariant(s.BootConfigState)
	case ManagedHostStateMaintenance:
		switch s.Operation.(type) {
		case MachineMaintenanceOperationPowerOn:
			return "maintenance", "power_on"
		case MachineMaintenanceOperationPowerOff:
			return "maintenance", "power_off"
		case MachineMaintenanceOperationReset:
			return "maintenance", "reset"
		case MachineMaintenanceOperationReboot:
			return "maintenance", "reboot"
		case MachineMaintenanceOperationAcPowercycle:
			return "maintenance", "ac_powercycle"
		case MachineMaintenanceOperationChassisReset:
			return "maintenance", "chassis_reset"
		}
	case ManagedHostStateAssigned:
		switch s.InstanceState.(type) {
		case InstanceStateDPUReprovision:
			return "assigned", "dpureprovisioning"
		case InstanceStateHostReprovision:
			return "assigned", "hostreprovisioning"
		}
		return "assigned", lowerVariant(s.InstanceState)
	case ManagedHostStateWaitingForCleanup:
		if _, ok := s.CleanupState.(CleanupStateDisableBIOSBMCLockdown); ok {
			return "waitingforcleanup", "disablebmclockdown"
		}
		return "waitingforcleanup", lowerVariant(s.CleanupState)
	case ManagedHostStateCreated:
		return "created", ""
	case ManagedHostStateForceDeletion:
		return "forcedeletion", ""
	case ManagedHostStateFailed:
		return "failed", ""
	case ManagedHostStateDPUReprovision:
		return "reprovisioning", ""
	case ManagedHostStateReset:
		return "reset", ""
	case ManagedHostStateHostReprovision:
		return "hostreprovisioning", ""
	case ManagedHostStateRotatingBmc:
		return "rotatingbmc", ""
	case ManagedHostStateRotatingHostUefi:
		return "rotatinghostuefi", ""
	case ManagedHostStateRotatingDpuUefi:
		return "rotatingdpuuefi", ""
	case ManagedHostStateRotatingNicLockdown:
		return "rotatingniclockdown", ""
	case ManagedHostStateMeasuring:
		return "measuring", strings.ToLower(string(s.MeasuringState))
	case ManagedHostStatePreAssignedMeasuring:
		return "preassignedmeasuringspdm", lowerVariant(s.SpdmMeasuringState)
	case ManagedHostStatePostAssignedMeasuring:
		switch m := s.AttestationMode.(type) {
		case AttestationModeMeasuredBoot:
			return "postassignedmeasuringmeasuredboot", strings.ToLower(string(m.MeasuringState))
		case AttestationModeSpdmAttestation:
			return "postassignedmeasuringspdm", lowerVariant(m.SpdmMeasuringState)
		}
	case ManagedHostStateStartAssignmentCycle:
		return "startassignmentcycle", ""
	case ManagedHostStateBomValidating:
		return "bomvalidating", lowerVariant(s.BomValidatingState)
	case ManagedHostStateValidation:
		if mv, ok := s.ValidationState.(ValidationStateMachineValidation); ok {
			return "validation", lowerVariant(mv.MachineValidation)
		}
	}
	panic(fmt.Sprintf("machinemodel: MetricStateNames of unset or unknown state %s", reflect.TypeOf(state)))
}

// ManualInterventionReason is
// MachineStateControllerIO::manual_intervention_reason (io.rs).
func ManualInterventionReason(state ManagedHostState) (string, bool) {
	switch s := state.(type) {
	case ManagedHostStateFailed:
		if _, none := s.Details.Cause.(FailureCauseNoError); !none {
			return FailureCauseMetricLabel(s.Details.Cause), true
		}
	case ManagedHostStateBootConfiguring:
		if _, failed := s.BootConfigState.(ReadyBootConfigStateFailed); failed {
			return "boot_config_convergence_failed", true
		}
	case ManagedHostStateNicFirmwareUpdating:
		if _, failed := s.Operation.Phase.(NicFirmwarePhaseFailed); failed {
			return "nic_firmware_convergence_failed", true
		}
	}
	return "", false
}
