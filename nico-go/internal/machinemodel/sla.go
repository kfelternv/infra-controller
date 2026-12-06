package machinemodel

import (
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// SLAs from crates/api-model/src/machine/slas.rs.
const (
	SLADpuDiscovering                 = 30 * time.Minute
	SLADpuInitNotInit                 = 30 * time.Minute
	SLAHostInit                       = 30 * time.Minute
	SLABootConfiguring                = 90 * time.Minute
	SLAConfigureAstra                 = 30 * time.Minute
	SLAWaitingForCleanup              = 30 * time.Minute
	SLACreated                        = 30 * time.Minute
	SLAForceDeletion                  = 30 * time.Minute
	SLADpuReprovision                 = 30 * time.Minute
	SLAReset                          = 30 * time.Minute
	SLAHostReprovision                = 90 * time.Minute
	SLAMeasurementWaitForMeasurement  = 30 * time.Minute
	SLASpdmAttestationTrigger         = 30 * time.Second
	SLASpdmAttestationResultPoll      = 10 * time.Minute
	SLAStartAssignmentCycle           = 60 * time.Second
	SLABomValidation                  = 5 * time.Minute
	SLAAssigned                       = 30 * time.Minute
	SLAAssignedHostPlatformConfig     = 90 * time.Minute
	SLAValidation                     = 30 * time.Minute
	SLAMaintenance                    = 5 * time.Minute
	SLARotatingBmc                    = 15 * time.Minute
	SLARotatingHostUefi               = 40 * time.Minute
	SLARotatingDpuUefi                = 40 * time.Minute
	SLARotatingNicLockdown            = 40 * time.Minute
	SLADecomSuppressingSiteExplorer   = 5 * time.Minute
	SLADecomDeconfiguringHost         = 40 * time.Minute
	SLADecomDeconfiguringDpus         = 40 * time.Minute
	SLADecomSuppressingOobDhcp        = 5 * time.Minute
	SLADecomPowerCyclingHost          = 5 * time.Minute
	SLADecomPoweringOnHost            = 5 * time.Minute
	SLADecomWaitingForOobDhcpAck      = 15 * time.Minute
	SLADecomSuppressingBmcDhcp        = 5 * time.Minute
	SLADecomFactoryResettingBmcs      = 5 * time.Minute
	SLADecomWaitingForBmcDhcpAck      = 15 * time.Minute
	SLADecomDeletingManagedCredential = 5 * time.Minute
)

// HealthAlertClassificationExcludeFromStateMachineSLA is
// HealthAlertClassification::exclude_from_state_machine_sla().
const HealthAlertClassificationExcludeFromStateMachineSLA = "ExcludeFromStateMachineSla"

// MachineSlaConfig is slas::MachineSlaConfig.
type MachineSlaConfig struct {
	AssignedBootingWithDiscoveryImage time.Duration
}

// NewMachineSlaConfig is MachineSlaConfig::new: the SLA is the failure retry
// time plus ten percent, and 90 minutes if that is negative.
func NewMachineSlaConfig(failureRetryTime time.Duration) MachineSlaConfig {
	d := failureRetryTime * 11 / 10
	if d < 0 {
		d = 90 * time.Minute
	}
	return MachineSlaConfig{AssignedBootingWithDiscoveryImage: d}
}

// DefaultMachineSlaConfig is MachineSlaConfig::default().
func DefaultMachineSlaConfig() MachineSlaConfig { return NewMachineSlaConfig(90 * time.Minute) }

// StateSLA is machine::state_sla (mod.rs:3658). aggregateHealth may be nil,
// which reads as a report without alerts; now is `Utc::now()`.
func StateSLA(state ManagedHostState, stateVersion configversion.ConfigVersion, aggregateHealth *HealthReport, cfg MachineSlaConfig, now time.Time) statecontroller.StateSLA {
	if aggregateHealth != nil {
		for _, a := range aggregateHealth.Alerts {
			for _, c := range a.Classifications {
				if c == HealthAlertClassificationExcludeFromStateMachineSLA {
					return statecontroller.NoSLA()
				}
			}
		}
	}

	timeInState := now.Sub(stateVersion.Timestamp())
	if timeInState < 0 {
		timeInState = 24 * time.Hour
	}
	with := func(sla time.Duration) statecontroller.StateSLA {
		return statecontroller.WithSLA(sla, timeInState)
	}
	none := statecontroller.NoSLA()
	spdm := func(s SpdmMeasuringState) statecontroller.StateSLA {
		if _, poll := s.(SpdmMeasuringStatePollResult); poll {
			return with(SLASpdmAttestationResultPoll)
		}
		return with(SLASpdmAttestationTrigger)
	}
	measuring := func(s MeasuringState) statecontroller.StateSLA {
		if s == MeasuringStateWaitingForMeasurements {
			return with(SLAMeasurementWaitForMeasurement)
		}
		return none
	}

	switch s := state.(type) {
	case ManagedHostStateConfigureAstra:
		return with(SLAConfigureAstra)
	case ManagedHostStateDpuDiscoveringState:
		if _, ok := minValue(s.DpuStates.States); !ok {
			return none
		}
		return with(SLADpuDiscovering)
	case ManagedHostStateDPUInit:
		v, ok := minValue(s.DpuStates.States)
		if !ok {
			return none
		}
		// Init has no SLA: starting discovery needs a manual action.
		if _, init := v.(DpuInitStateInit); init {
			return none
		}
		return with(SLADpuInitNotInit)
	case ManagedHostStateHostInit:
		if _, init := s.MachineState.(MachineStateInit); init {
			return none
		}
		return with(SLAHostInit)
	case ManagedHostStateReady:
		return none
	case ManagedHostStateDecommissioning:
		switch s.DecommissioningState.(type) {
		case DecommissioningStateSuppressingSiteExplorer:
			return with(SLADecomSuppressingSiteExplorer)
		case DecommissioningStateDeconfiguringHost:
			return with(SLADecomDeconfiguringHost)
		case DecommissioningStateDeconfiguringDpus:
			return with(SLADecomDeconfiguringDpus)
		case DecommissioningStateSuppressingOobDhcp:
			return with(SLADecomSuppressingOobDhcp)
		case DecommissioningStatePowerCyclingHost:
			return with(SLADecomPowerCyclingHost)
		case DecommissioningStatePoweringOnHost:
			return with(SLADecomPoweringOnHost)
		case DecommissioningStateWaitingForOobDhcpAcknowledgement:
			return with(SLADecomWaitingForOobDhcpAck)
		case DecommissioningStateSuppressingBmcDhcp:
			return with(SLADecomSuppressingBmcDhcp)
		case DecommissioningStateFactoryResettingBmcs:
			return with(SLADecomFactoryResettingBmcs)
		case DecommissioningStateWaitingForBmcDhcpAcknowledgement:
			return with(SLADecomWaitingForBmcDhcpAck)
		case DecommissioningStateDeletingManagedCredentials:
			return with(SLADecomDeletingManagedCredential)
		case DecommissioningStateDecommissioned:
			return none
		}
	case ManagedHostStateReset:
		return with(SLAReset)
	case ManagedHostStateBootConfiguring:
		if _, failed := s.BootConfigState.(ReadyBootConfigStateFailed); failed {
			return with(0)
		}
		return with(SLABootConfiguring)
	case ManagedHostStateMaintenance:
		return with(SLAMaintenance)
	case ManagedHostStateNicFirmwareUpdating:
		if _, failed := s.Operation.Phase.(NicFirmwarePhaseFailed); failed {
			return with(0)
		}
		return none
	case ManagedHostStateAssigned:
		switch i := s.InstanceState.(type) {
		case InstanceStateReady:
			return none
		case InstanceStateBootingWithDiscoveryImage:
			if i.Retry.Count > 1 {
				return with(0)
			}
			return with(cfg.AssignedBootingWithDiscoveryImage)
		case InstanceStateHostPlatformConfiguration:
			return with(SLAAssignedHostPlatformConfig)
		}
		return with(SLAAssigned)
	case ManagedHostStateWaitingForCleanup:
		return with(SLAWaitingForCleanup)
	case ManagedHostStateCreated:
		return with(SLACreated)
	case ManagedHostStateForceDeletion:
		return with(SLAForceDeletion)
	case ManagedHostStateFailed:
		return with(0)
	case ManagedHostStateDPUReprovision:
		return with(SLADpuReprovision)
	case ManagedHostStateHostReprovision:
		return with(SLAHostReprovision)
	case ManagedHostStateRotatingBmc:
		return with(SLARotatingBmc)
	case ManagedHostStateRotatingHostUefi:
		return with(SLARotatingHostUefi)
	case ManagedHostStateRotatingDpuUefi:
		return with(SLARotatingDpuUefi)
	case ManagedHostStateRotatingNicLockdown:
		return with(SLARotatingNicLockdown)
	case ManagedHostStateMeasuring:
		return measuring(s.MeasuringState)
	case ManagedHostStatePostAssignedMeasuring:
		switch m := s.AttestationMode.(type) {
		case AttestationModeMeasuredBoot:
			return measuring(m.MeasuringState)
		case AttestationModeSpdmAttestation:
			return spdm(m.SpdmMeasuringState)
		}
	case ManagedHostStatePreAssignedMeasuring:
		return spdm(s.SpdmMeasuringState)
	case ManagedHostStateStartAssignmentCycle:
		return with(SLAStartAssignmentCycle)
	case ManagedHostStateBomValidating:
		switch s.BomValidatingState.(type) {
		case BomValidatingSkuVerificationFailed, BomValidatingWaitingForSkuAssignment:
			return none
		}
		return with(SLABomValidation)
	case ManagedHostStateValidation:
		return with(SLAValidation)
	}
	panic("machinemodel: StateSLA of unset or unknown ManagedHostState")
}
