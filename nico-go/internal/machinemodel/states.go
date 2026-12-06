package machinemodel

import (
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// This file ports ManagedHostState and every enum and struct nested in it
// from crates/api-model/src/machine/mod.rs (:1576-:3175, :3919-:4058).
//
// Naming: a Rust enum `Foo` with data is the Go interface `Foo`, and its
// variant `Bar` is the Go struct `FooBar`. Field order follows the Rust
// declaration order, which serde's key order and the derived Ord depend on.
// The marker methods and the encoding/json methods are in states_gen.go.

// ---------------------------------------------------------------------------
// ManagedHostState (mod.rs:1597), `#[serde(tag = "state", rename_all = "lowercase")]`

type ManagedHostState interface{ isManagedHostState() }

type DpuDiscoveringStates struct {
	States map[DpuMachineID]DpuDiscoveringState `serde:"states"`
}

type DpuInitStates struct {
	States map[DpuMachineID]DpuInitState `serde:"states"`
}

type DpuReprovisionStates struct {
	States map[DpuMachineID]ReprovisionState `serde:"states"`
}

type (
	ManagedHostStateDpuDiscoveringState struct {
		DpuStates DpuDiscoveringStates `serde:"dpu_states"`
	}
	ManagedHostStateDPUInit struct {
		DpuStates DpuInitStates `serde:"dpu_states"`
	}
	ManagedHostStateHostInit struct {
		MachineState MachineState `serde:"machine_state"`
	}
	ManagedHostStateValidation struct {
		ValidationState ValidationState `serde:"validation_state"`
	}
	ManagedHostStateReady           struct{}
	ManagedHostStateDecommissioning struct {
		DecommissioningState DecommissioningState `serde:"decommissioning_state"`
	}
	ManagedHostStateReset struct {
		ResetState ResetState `serde:"reset_state"`
	}
	ManagedHostStateBootConfiguring struct {
		DesiredVersion                 configversion.ConfigVersion `serde:"desired_version"`
		DesiredBootInterface           MachineBootInterfaceTarget  `serde:"desired_boot_interface"`
		PostLockVerificationRetryCount uint32                      `serde:"post_lock_verification_retry_count,default"`
		BootConfigState                ReadyBootConfigState        `serde:"boot_config_state"`
	}
	ManagedHostStateMaintenance struct {
		Operation MachineMaintenanceOperation `serde:"operation"`
		Request   *MachineMaintenanceRequest  `serde:"request,default,skipnone"`
	}
	ManagedHostStateNicFirmwareUpdating struct {
		Operation NicFirmwareOperation `serde:"operation"`
	}
	ManagedHostStateAssigned struct {
		InstanceState InstanceState `serde:"instance_state"`
	}
	ManagedHostStateWaitingForCleanup struct {
		CleanupState   CleanupState   `serde:"cleanup_state"`
		CleanupContext CleanupContext `serde:"cleanup_context,default"`
	}
	ManagedHostStateForceDeletion  struct{}
	ManagedHostStateCreated        struct{}
	ManagedHostStateConfigureAstra struct {
		ConfigureAstraState ConfigureAstraState `serde:"configure_astra_state,default"`
	}
	ManagedHostStateFailed struct {
		Details    FailureDetails `serde:"details"`
		MachineID  MachineID      `serde:"machine_id"`
		RetryCount uint32         `serde:"retry_count,default"`
	}
	ManagedHostStateDPUReprovision struct {
		DpuStates DpuReprovisionStates `serde:"dpu_states"`
	}
	ManagedHostStateHostReprovision struct {
		ReprovisionState HostReprovisionState `serde:"reprovision_state"`
		RetryCount       uint32               `serde:"retry_count,default"`
	}
	ManagedHostStateRotatingBmc struct {
		RetryCount  uint32          `serde:"retry_count,default"`
		DpfRotation *DpfBmcRotation `serde:"dpf_rotation,default,skipnone"`
	}
	ManagedHostStateRotatingHostUefi struct {
		UefiSetupInfo UefiSetupInfo `serde:"uefi_setup_info"`
	}
	ManagedHostStateRotatingDpuUefi struct {
		DpuMachineID DpuMachineID `serde:"dpu_machine_id"`
	}
	ManagedHostStateRotatingNicLockdown struct{}
	ManagedHostStateMeasuring           struct {
		MeasuringState MeasuringState `serde:"measuring_state"`
	}
	ManagedHostStatePostAssignedMeasuring struct {
		AttestationMode AttestationMode `serde:"attestation_mode"`
	}
	ManagedHostStatePreAssignedMeasuring struct {
		SpdmMeasuringState SpdmMeasuringState `serde:"spdm_measuring_state"`
	}
	ManagedHostStateStartAssignmentCycle struct{}
	ManagedHostStateBomValidating        struct {
		BomValidatingState BomValidating `serde:"bom_validating_state"`
	}
)

var managedHostStateSpec = registerEnum[ManagedHostState]("ManagedHostState", "state", renameLower,
	v("DpuDiscoveringState", ManagedHostStateDpuDiscoveringState{}),
	v("DPUInit", ManagedHostStateDPUInit{}),
	v("HostInit", ManagedHostStateHostInit{}),
	v("Validation", ManagedHostStateValidation{}),
	v("Ready", ManagedHostStateReady{}),
	v("Decommissioning", ManagedHostStateDecommissioning{}),
	v("Reset", ManagedHostStateReset{}),
	v("BootConfiguring", ManagedHostStateBootConfiguring{}),
	v("Maintenance", ManagedHostStateMaintenance{}),
	v("NicFirmwareUpdating", ManagedHostStateNicFirmwareUpdating{}),
	v("Assigned", ManagedHostStateAssigned{}),
	v("WaitingForCleanup", ManagedHostStateWaitingForCleanup{}),
	v("ForceDeletion", ManagedHostStateForceDeletion{}),
	v("Created", ManagedHostStateCreated{}),
	v("ConfigureAstra", ManagedHostStateConfigureAstra{}),
	v("Failed", ManagedHostStateFailed{}),
	v("DPUReprovision", ManagedHostStateDPUReprovision{}),
	v("HostReprovision", ManagedHostStateHostReprovision{}),
	v("RotatingBmc", ManagedHostStateRotatingBmc{}),
	v("RotatingHostUefi", ManagedHostStateRotatingHostUefi{}),
	v("RotatingDpuUefi", ManagedHostStateRotatingDpuUefi{}),
	v("RotatingNicLockdown", ManagedHostStateRotatingNicLockdown{}),
	v("Measuring", ManagedHostStateMeasuring{}),
	v("PostAssignedMeasuring", ManagedHostStatePostAssignedMeasuring{}),
	v("PreAssignedMeasuring", ManagedHostStatePreAssignedMeasuring{}),
	v("StartAssignmentCycle", ManagedHostStateStartAssignmentCycle{}),
	v("BomValidating", ManagedHostStateBomValidating{}),
)

// ---------------------------------------------------------------------------
// DecommissioningState (:1796), tag "state"

type DecommissioningState interface{ isDecommissioningState() }

type (
	DecommissioningStateSuppressingSiteExplorer struct{}
	DecommissioningStateDeconfiguringHost       struct {
		DeconfiguringState DeconfiguringHostState `serde:"deconfiguring_state"`
	}
	DecommissioningStateDeconfiguringDpus struct {
		DpuStates map[DpuMachineID]DeconfiguringDpuState `serde:"dpu_states"`
	}
	DecommissioningStateSuppressingOobDhcp               struct{}
	DecommissioningStatePowerCyclingHost                 struct{}
	DecommissioningStatePoweringOnHost                   struct{}
	DecommissioningStateWaitingForOobDhcpAcknowledgement struct{}
	DecommissioningStateSuppressingBmcDhcp               struct{}
	DecommissioningStateFactoryResettingBmcs             struct {
		// Completed is a HashSet<MachineId>; serde writes it as an array
		// in an unspecified order.
		Completed []MachineID `serde:"completed"`
	}
	DecommissioningStateWaitingForBmcDhcpAcknowledgement struct{}
	DecommissioningStateDeletingManagedCredentials       struct{}
	DecommissioningStateDecommissioned                   struct{}
)

var _ = registerEnum[DecommissioningState]("DecommissioningState", "state", renameLower,
	v("SuppressingSiteExplorer", DecommissioningStateSuppressingSiteExplorer{}),
	v("DeconfiguringHost", DecommissioningStateDeconfiguringHost{}),
	v("DeconfiguringDpus", DecommissioningStateDeconfiguringDpus{}),
	v("SuppressingOobDhcp", DecommissioningStateSuppressingOobDhcp{}),
	v("PowerCyclingHost", DecommissioningStatePowerCyclingHost{}),
	v("PoweringOnHost", DecommissioningStatePoweringOnHost{}),
	v("WaitingForOobDhcpAcknowledgement", DecommissioningStateWaitingForOobDhcpAcknowledgement{}),
	v("SuppressingBmcDhcp", DecommissioningStateSuppressingBmcDhcp{}),
	v("FactoryResettingBmcs", DecommissioningStateFactoryResettingBmcs{}),
	v("WaitingForBmcDhcpAcknowledgement", DecommissioningStateWaitingForBmcDhcpAcknowledgement{}),
	v("DeletingManagedCredentials", DecommissioningStateDeletingManagedCredentials{}),
	v("Decommissioned", DecommissioningStateDecommissioned{}),
)

// DeconfiguringHostState (:1836), tag "state"
type DeconfiguringHostState interface{ isDeconfiguringHostState() }

type (
	DeconfiguringHostStateDisableLockdown                 struct{}
	DeconfiguringHostStateRebootAfterLockdown             struct{}
	DeconfiguringHostStateClearSuperNicLockdown           struct{}
	DeconfiguringHostStateWaitForSuperNicLockdown         struct{}
	DeconfiguringHostStateClearUefiPassword               struct{}
	DeconfiguringHostStateWaitForUefiPasswordJobScheduled struct {
		JobID string `serde:"job_id"`
	}
	DeconfiguringHostStateRebootAfterUefiPassword struct {
		JobID string `serde:"job_id"`
	}
	DeconfiguringHostStateWaitForUefiPasswordJobCompletion struct {
		JobID string `serde:"job_id"`
	}
	DeconfiguringHostStateResetUefiSettings struct{}
)

var _ = registerEnum[DeconfiguringHostState]("DeconfiguringHostState", "state", renameLower,
	v("DisableLockdown", DeconfiguringHostStateDisableLockdown{}),
	v("RebootAfterLockdown", DeconfiguringHostStateRebootAfterLockdown{}),
	v("ClearSuperNicLockdown", DeconfiguringHostStateClearSuperNicLockdown{}),
	v("WaitForSuperNicLockdown", DeconfiguringHostStateWaitForSuperNicLockdown{}),
	v("ClearUefiPassword", DeconfiguringHostStateClearUefiPassword{}),
	v("WaitForUefiPasswordJobScheduled", DeconfiguringHostStateWaitForUefiPasswordJobScheduled{}),
	v("RebootAfterUefiPassword", DeconfiguringHostStateRebootAfterUefiPassword{}),
	v("WaitForUefiPasswordJobCompletion", DeconfiguringHostStateWaitForUefiPasswordJobCompletion{}),
	v("ResetUefiSettings", DeconfiguringHostStateResetUefiSettings{}),
)

// DeconfiguringDpuState (:1850), tag "state"
type DeconfiguringDpuState interface{ isDeconfiguringDpuState() }

type (
	DeconfiguringDpuStateDeletingFromDpf        struct{}
	DeconfiguringDpuStateInstallingBfb          struct{}
	DeconfiguringDpuStateWaitForInstallComplete struct {
		TaskID string `serde:"task_id"`
	}
	DeconfiguringDpuStateWaitingForBootAfterBfbInstall struct{}
	DeconfiguringDpuStateComplete                      struct{}
)

var _ = registerEnum[DeconfiguringDpuState]("DeconfiguringDpuState", "state", renameLower,
	v("DeletingFromDpf", DeconfiguringDpuStateDeletingFromDpf{}),
	v("InstallingBfb", DeconfiguringDpuStateInstallingBfb{}),
	v("WaitForInstallComplete", DeconfiguringDpuStateWaitForInstallComplete{}),
	v("WaitingForBootAfterBfbInstall", DeconfiguringDpuStateWaitingForBootAfterBfbInstall{}),
	v("Complete", DeconfiguringDpuStateComplete{}),
)

// ResetState (:1863), lowercase, unit variants only.
type ResetState string

const (
	ResetStateDeletingInstance             ResetState = "DeletingInstance"
	ResetStateDeletingCrs                  ResetState = "DeletingCrs"
	ResetStateDeletingBmcCredentialSecrets ResetState = "DeletingBmcCredentialSecrets"
)

var _ = registerUnitEnum("ResetState", renameLower,
	ResetStateDeletingInstance, ResetStateDeletingCrs, ResetStateDeletingBmcCredentialSecrets)

// AttestationMode (:1879), externally tagged, lowercase
type AttestationMode interface{ isAttestationMode() }

type (
	AttestationModeMeasuredBoot struct {
		MeasuringState MeasuringState `serde:"measuring_state"`
	}
	AttestationModeSpdmAttestation struct {
		SpdmMeasuringState SpdmMeasuringState `serde:"spdm_measuring_state"`
	}
)

var _ = registerEnum[AttestationMode]("AttestationMode", "", renameLower,
	v("MeasuredBoot", AttestationModeMeasuredBoot{}),
	v("SpdmAttestation", AttestationModeSpdmAttestation{}),
)

// MachineValidatingState (:1889), externally tagged, lowercase
type MachineValidatingState interface{ isMachineValidatingState() }

type (
	MachineValidatingStateRebootHost struct {
		ValidationID MachineValidationID `serde:"validation_id"`
	}
	MachineValidatingStateMachineValidating struct {
		Context   string              `serde:"context"`
		ID        MachineValidationID `serde:"id"`
		Completed uint64              `serde:"completed"`
		Total     uint64              `serde:"total"`
		// IsEnabled defaults to true when the field is absent.
		IsEnabled bool `serde:"is_enabled,deftrue"`
	}
	MachineValidatingStatePrepareBootRepair struct {
		ValidationID MachineValidationID `serde:"validation_id"`
	}
	MachineValidatingStateUnlockForBootRepair struct {
		ValidationID    MachineValidationID `serde:"validation_id"`
		UnlockHostState UnlockHostState     `serde:"unlock_host_state"`
	}
	MachineValidatingStateCheckBootConfigForRepair struct {
		ValidationID MachineValidationID `serde:"validation_id"`
	}
	MachineValidatingStateConfigureBootBios struct {
		ValidationID MachineValidationID `serde:"validation_id"`
		RetryCount   uint32              `serde:"retry_count,default"`
	}
	MachineValidatingStateWaitingForBootBiosJob struct {
		ValidationID   MachineValidationID `serde:"validation_id"`
		BiosConfigInfo BiosConfigInfo      `serde:"bios_config_info"`
	}
	MachineValidatingStatePollingBootBiosSetup struct {
		ValidationID MachineValidationID `serde:"validation_id"`
		RetryCount   uint32              `serde:"retry_count,default"`
	}
	MachineValidatingStateRepairBootConfig struct {
		ValidationID     MachineValidationID `serde:"validation_id"`
		SetBootOrderInfo SetBootOrderInfo    `serde:"set_boot_order_info"`
	}
	MachineValidatingStateLockAfterBootRepair struct {
		ValidationID MachineValidationID `serde:"validation_id"`
	}
)

var _ = registerEnum[MachineValidatingState]("MachineValidatingState", "", renameLower,
	v("RebootHost", MachineValidatingStateRebootHost{}),
	v("MachineValidating", MachineValidatingStateMachineValidating{}),
	v("PrepareBootRepair", MachineValidatingStatePrepareBootRepair{}),
	v("UnlockForBootRepair", MachineValidatingStateUnlockForBootRepair{}),
	v("CheckBootConfigForRepair", MachineValidatingStateCheckBootConfigForRepair{}),
	v("ConfigureBootBios", MachineValidatingStateConfigureBootBios{}),
	v("WaitingForBootBiosJob", MachineValidatingStateWaitingForBootBiosJob{}),
	v("PollingBootBiosSetup", MachineValidatingStatePollingBootBiosSetup{}),
	v("RepairBootConfig", MachineValidatingStateRepairBootConfig{}),
	v("LockAfterBootRepair", MachineValidatingStateLockAfterBootRepair{}),
)

// ReadyBootConfigPostLockAction (:1942), tag "kind", lowercase
type ReadyBootConfigPostLockAction interface{ isReadyBootConfigPostLockAction() }

type (
	ReadyBootConfigPostLockActionReturnToPrepare struct{}
	ReadyBootConfigPostLockActionConvergence     struct {
		Failure string `serde:"failure"`
	}
	ReadyBootConfigPostLockActionMachine struct {
		MachineID MachineID      `serde:"machine_id"`
		Details   FailureDetails `serde:"details"`
	}
)

var _ = registerEnum[ReadyBootConfigPostLockAction]("ReadyBootConfigPostLockAction", "kind", renameLower,
	v("ReturnToPrepare", ReadyBootConfigPostLockActionReturnToPrepare{}).renamed("return_to_prepare"),
	v("Convergence", ReadyBootConfigPostLockActionConvergence{}),
	v("Machine", ReadyBootConfigPostLockActionMachine{}),
)

// ConfigureAstraState (:1961), tag "state", lowercase, default EnableNics
type ConfigureAstraState interface{ isConfigureAstraState() }

type (
	ConfigureAstraStateEnableNics           struct{}
	ConfigureAstraStateWaitingForPowercycle struct{}
)

var _ = registerEnum[ConfigureAstraState]("ConfigureAstraState", "state", renameLower,
	v("EnableNics", ConfigureAstraStateEnableNics{}),
	v("WaitingForPowercycle", ConfigureAstraStateWaitingForPowercycle{}),
).withDefault(ConfigureAstraStateEnableNics{})

// ReadyBootConfigState (:1986), tag "state", lowercase
type ReadyBootConfigState interface{ isReadyBootConfigState() }

type (
	ReadyBootConfigStatePrepare    struct{}
	ReadyBootConfigStateUnlockHost struct {
		UnlockHostState UnlockHostState `serde:"unlock_host_state,default"`
	}
	ReadyBootConfigStateCheckHostConfig struct{}
	ReadyBootConfigStateConfigureBios   struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	ReadyBootConfigStateWaitingForBiosJob struct {
		BiosConfigInfo BiosConfigInfo `serde:"bios_config_info"`
	}
	ReadyBootConfigStatePollingBiosSetup struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	ReadyBootConfigStateSetBootOrder struct {
		SetBootOrderInfo SetBootOrderInfo `serde:"set_boot_order_info"`
	}
	ReadyBootConfigStateLockHost struct {
		// PostLockAction keeps its original persisted name.
		PostLockAction ReadyBootConfigPostLockAction `serde:"terminal_failure,default,skipnone,option" rust:"post_lock_action"`
		Recovery       *ReadyBootLockdownRecovery    `serde:"recovery,default,skipnone"`
	}
	ReadyBootConfigStateRestoreFullLockdown struct {
		PostLockAction ReadyBootConfigPostLockAction `serde:"post_lock_action,option"`
		Stage          ReadyBootLockdownStage        `serde:"stage"`
		Recovery       *ReadyBootLockdownRecovery    `serde:"recovery,default,skipnone"`
	}
	ReadyBootConfigStateFailed struct {
		Failure string `serde:"failure"`
	}
)

var _ = registerEnum[ReadyBootConfigState]("ReadyBootConfigState", "state", renameLower,
	v("Prepare", ReadyBootConfigStatePrepare{}),
	v("UnlockHost", ReadyBootConfigStateUnlockHost{}),
	v("CheckHostConfig", ReadyBootConfigStateCheckHostConfig{}),
	v("ConfigureBios", ReadyBootConfigStateConfigureBios{}),
	v("WaitingForBiosJob", ReadyBootConfigStateWaitingForBiosJob{}),
	v("PollingBiosSetup", ReadyBootConfigStatePollingBiosSetup{}),
	v("SetBootOrder", ReadyBootConfigStateSetBootOrder{}),
	v("LockHost", ReadyBootConfigStateLockHost{}),
	v("RestoreFullLockdown", ReadyBootConfigStateRestoreFullLockdown{}),
	v("Failed", ReadyBootConfigStateFailed{}),
)

// ReadyBootLockdownRecovery (:2060)
type ReadyBootLockdownRecovery struct {
	StartedAt          time.Time `serde:"started_at"`
	FullPolicyRequired bool      `serde:"full_policy_required,default"`
}

// ReadyBootLockdownStage (:2070), snake_case
type ReadyBootLockdownStage string

const (
	ReadyBootLockdownStageSetPolicy       ReadyBootLockdownStage = "SetPolicy"
	ReadyBootLockdownStageReboot          ReadyBootLockdownStage = "Reboot"
	ReadyBootLockdownStageWaitForUefiBoot ReadyBootLockdownStage = "WaitForUefiBoot"
	ReadyBootLockdownStagePollStatus      ReadyBootLockdownStage = "PollStatus"
)

var _ = registerUnitEnum("ReadyBootLockdownStage", renameSnake,
	ReadyBootLockdownStageSetPolicy, ReadyBootLockdownStageReboot,
	ReadyBootLockdownStageWaitForUefiBoot, ReadyBootLockdownStagePollStatus)

// ValidationState (:2083), tag "validation_type", lowercase
type ValidationState interface{ isValidationState() }

type ValidationStateMachineValidation struct {
	MachineValidation MachineValidatingState `serde:"machine_validation"`
}

var _ = registerEnum[ValidationState]("ValidationState", "validation_type", renameLower,
	v("MachineValidation", ValidationStateMachineValidation{}),
)

// ---------------------------------------------------------------------------
// ReprovisionState (:2199), externally tagged, lowercase, derives Ord

type ReprovisionState interface{ isReprovisionState() }

type (
	ReprovisionStateBmcFirmwareUpgrade struct {
		Substate BmcFirmwareUpgradeSubstate `serde:"substate"`
	}
	ReprovisionStateFirmwareUpgrade struct{}
	ReprovisionStateDpfStates       struct {
		Substate DpfState `serde:"substate"`
	}
	ReprovisionStateInstallDpuOs struct {
		Substate InstallDpuOsState `serde:"substate"`
	}
	ReprovisionStateWaitingForNetworkInstall struct{}
	ReprovisionStatePoweringOffHost          struct{}
	ReprovisionStatePowerDown                struct{}
	ReprovisionStateBufferTime               struct{}
	ReprovisionStateVerifyFirmareVersions    struct{}
	ReprovisionStateWaitingForNetworkConfig  struct{}
	ReprovisionStatePrepareHostBootRepair    struct{}
	ReprovisionStateUnlockHostForBootRepair  struct {
		UnlockHostState UnlockHostState `serde:"unlock_host_state,default"`
	}
	ReprovisionStateCheckHostBootConfig                struct{}
	ReprovisionStateCheckHostBootConfigAfterHostReboot struct{}
	ReprovisionStateConfigureHostBoot                  struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	ReprovisionStateWaitingForHostBiosJob struct {
		BiosConfigInfo BiosConfigInfo `serde:"bios_config_info"`
	}
	ReprovisionStatePollingHostBiosSetup struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	ReprovisionStateSetHostBootOrder struct {
		SetBootOrderInfo SetBootOrderInfo `serde:"set_boot_order_info"`
	}
	ReprovisionStateLockHostAfterBootRepair struct{}
	ReprovisionStateRebootHostBmc           struct{}
	ReprovisionStateRebootHost              struct{}
	ReprovisionStateNotUnderReprovision     struct{}
)

var _ = registerEnum[ReprovisionState]("ReprovisionState", "", renameLower,
	v("BmcFirmwareUpgrade", ReprovisionStateBmcFirmwareUpgrade{}),
	v("FirmwareUpgrade", ReprovisionStateFirmwareUpgrade{}),
	v("DpfStates", ReprovisionStateDpfStates{}),
	v("InstallDpuOs", ReprovisionStateInstallDpuOs{}),
	v("WaitingForNetworkInstall", ReprovisionStateWaitingForNetworkInstall{}),
	v("PoweringOffHost", ReprovisionStatePoweringOffHost{}),
	v("PowerDown", ReprovisionStatePowerDown{}),
	v("BufferTime", ReprovisionStateBufferTime{}),
	v("VerifyFirmareVersions", ReprovisionStateVerifyFirmareVersions{}),
	v("WaitingForNetworkConfig", ReprovisionStateWaitingForNetworkConfig{}),
	v("PrepareHostBootRepair", ReprovisionStatePrepareHostBootRepair{}),
	v("UnlockHostForBootRepair", ReprovisionStateUnlockHostForBootRepair{}),
	v("CheckHostBootConfig", ReprovisionStateCheckHostBootConfig{}),
	v("CheckHostBootConfigAfterHostReboot", ReprovisionStateCheckHostBootConfigAfterHostReboot{}),
	v("ConfigureHostBoot", ReprovisionStateConfigureHostBoot{}),
	v("WaitingForHostBiosJob", ReprovisionStateWaitingForHostBiosJob{}),
	v("PollingHostBiosSetup", ReprovisionStatePollingHostBiosSetup{}),
	v("SetHostBootOrder", ReprovisionStateSetHostBootOrder{}),
	v("LockHostAfterBootRepair", ReprovisionStateLockHostAfterBootRepair{}),
	v("RebootHostBmc", ReprovisionStateRebootHostBmc{}),
	v("RebootHost", ReprovisionStateRebootHost{}),
	v("NotUnderReprovision", ReprovisionStateNotUnderReprovision{}),
)

// MeasuringState (:2315), lowercase, unit variants only.
type MeasuringState string

const (
	MeasuringStateWaitingForMeasurements MeasuringState = "WaitingForMeasurements"
	MeasuringStatePendingBundle          MeasuringState = "PendingBundle"
)

var _ = registerUnitEnum("MeasuringState", renameLower,
	MeasuringStateWaitingForMeasurements, MeasuringStatePendingBundle)

// SpdmMeasuringState (:2334), externally tagged, lowercase
type SpdmMeasuringState interface{ isSpdmMeasuringState() }

type (
	SpdmMeasuringStateTriggerMeasurements struct{}
	// SpdmMeasuringStatePollResult carries the job id to poll.
	SpdmMeasuringStatePollResult struct {
		JobID UUID `serde:"0,newtype"`
	}
)

var _ = registerEnum[SpdmMeasuringState]("SpdmMeasuringState", "", renameLower,
	v("TriggerMeasurements", SpdmMeasuringStateTriggerMeasurements{}),
	v("PollResult", SpdmMeasuringStatePollResult{}),
)

// NetworkConfigUpdateState (:2343), lowercase, unit variants only.
type NetworkConfigUpdateState string

const (
	NetworkConfigUpdateStateWaitingForNetworkSegmentToBeReady NetworkConfigUpdateState = "WaitingForNetworkSegmentToBeReady"
	NetworkConfigUpdateStateWaitingForConfigSynced            NetworkConfigUpdateState = "WaitingForConfigSynced"
	NetworkConfigUpdateStateReleaseOldResources               NetworkConfigUpdateState = "ReleaseOldResources"
)

var _ = registerUnitEnum("NetworkConfigUpdateState", renameLower,
	NetworkConfigUpdateStateWaitingForNetworkSegmentToBeReady,
	NetworkConfigUpdateStateWaitingForConfigSynced,
	NetworkConfigUpdateStateReleaseOldResources)

// ---------------------------------------------------------------------------
// HostReprovisionState (:2352), externally tagged, lowercase, derive_more Debug

type HostReprovisionState interface{ isHostReprovisionState() }

type (
	HostReprovisionStateCheckingFirmware       struct{}
	HostReprovisionStateCheckingFirmwareRepeat struct{}
	HostReprovisionStateCheckingFirmwareV2     struct {
		FirmwareType   *FirmwareComponentType `serde:"firmware_type"`
		FirmwareNumber *uint32                `serde:"firmware_number"`
	}
	HostReprovisionStateCheckingFirmwareRepeatV2 struct {
		FirmwareType   *FirmwareComponentType `serde:"firmware_type"`
		FirmwareNumber *uint32                `serde:"firmware_number"`
	}
	HostReprovisionStateInitialReset struct {
		Phase    InitialResetPhase `serde:"phase"`
		LastTime time.Time         `serde:"last_time"`
	}
	HostReprovisionStateWaitingForManualUpgrade struct {
		ManualUpgradeStarted time.Time `serde:"manual_upgrade_started"`
	}
	// HostReprovisionStateWaitingForScript is `WaitingForScript {}`, an
	// empty struct variant: serde writes {"waitingforscript":{}}.
	HostReprovisionStateWaitingForScript struct{}
	HostReprovisionStateWaitingForUpload struct {
		FinalVersion      string                `serde:"final_version"`
		FirmwareType      FirmwareComponentType `serde:"firmware_type"`
		PowerDrainsNeeded *uint32               `serde:"power_drains_needed"`
		FirmwareNumber    *uint32               `serde:"firmware_number"`
	}
	HostReprovisionStateWaitingForFirmwareUpgrade struct {
		TaskID            string                `serde:"task_id"`
		FinalVersion      string                `serde:"final_version"`
		FirmwareType      FirmwareComponentType `serde:"firmware_type"`
		PowerDrainsNeeded *uint32               `serde:"power_drains_needed"`
		FirmwareNumber    *uint32               `serde:"firmware_number"`
		StartedWaiting    *time.Time            `serde:"started_waiting"`
	}
	HostReprovisionStateResetForNewFirmware struct {
		FinalVersion            string                `serde:"final_version"`
		FirmwareType            FirmwareComponentType `serde:"firmware_type"`
		FirmwareNumber          *uint32               `serde:"firmware_number"`
		PowerDrainsNeeded       *uint32               `serde:"power_drains_needed"`
		DelayUntil              *int64                `serde:"delay_until"`
		LastPowerDrainOperation *PowerDrainState      `serde:"last_power_drain_operation"`
		ResetRetryCount         uint32                `serde:"reset_retry_count,default"`
	}
	HostReprovisionStateNewFirmwareReportedWait struct {
		FinalVersion      string                `serde:"final_version"`
		FirmwareType      FirmwareComponentType `serde:"firmware_type"`
		FirmwareNumber    *uint32               `serde:"firmware_number"`
		PreviousResetTime *int64                `serde:"previous_reset_time"`
		ResetRetryCount   uint32                `serde:"reset_retry_count,default"`
	}
	HostReprovisionStateFailedFirmwareUpgrade struct {
		FirmwareType FirmwareComponentType `serde:"firmware_type"`
		ReportTime   *time.Time            `serde:"report_time"`
		Reason       *string               `serde:"reason"`
	}
	HostReprovisionStateWaitingForRackFirmwareUpgrade struct{}
	HostReprovisionStateWaitingForScoutUpgrade        struct {
		UpgradeTaskID     string                `serde:"upgrade_task_id"`
		FirmwareType      FirmwareComponentType `serde:"firmware_type"`
		FinalVersion      string                `serde:"final_version"`
		PowerDrainsNeeded *uint32               `serde:"power_drains_needed"`
		StartedAt         time.Time             `serde:"started_at"`
		Deadline          time.Time             `serde:"deadline"`
		DeliveredAt       *time.Time            `serde:"delivered_at"`
		// TaskJSON may carry credentials; Rust's Debug skips it.
		TaskJSON string              `serde:"task_json" debug:"skip"`
		Result   *ScoutUpgradeResult `serde:"result"`
	}
)

var _ = registerEnum[HostReprovisionState]("HostReprovisionState", "", renameLower,
	v("CheckingFirmware", HostReprovisionStateCheckingFirmware{}),
	v("CheckingFirmwareRepeat", HostReprovisionStateCheckingFirmwareRepeat{}),
	v("CheckingFirmwareV2", HostReprovisionStateCheckingFirmwareV2{}),
	v("CheckingFirmwareRepeatV2", HostReprovisionStateCheckingFirmwareRepeatV2{}),
	v("InitialReset", HostReprovisionStateInitialReset{}),
	v("WaitingForManualUpgrade", HostReprovisionStateWaitingForManualUpgrade{}),
	vEmptyStruct("WaitingForScript", HostReprovisionStateWaitingForScript{}),
	v("WaitingForUpload", HostReprovisionStateWaitingForUpload{}),
	v("WaitingForFirmwareUpgrade", HostReprovisionStateWaitingForFirmwareUpgrade{}),
	v("ResetForNewFirmware", HostReprovisionStateResetForNewFirmware{}),
	v("NewFirmwareReportedWait", HostReprovisionStateNewFirmwareReportedWait{}),
	v("FailedFirmwareUpgrade", HostReprovisionStateFailedFirmwareUpgrade{}),
	v("WaitingForRackFirmwareUpgrade", HostReprovisionStateWaitingForRackFirmwareUpgrade{}),
	v("WaitingForScoutUpgrade", HostReprovisionStateWaitingForScoutUpgrade{}),
)

// ScoutUpgradeResult (:2433)
type ScoutUpgradeResult struct {
	Success  bool   `serde:"success"`
	ExitCode int32  `serde:"exit_code"`
	Stdout   string `serde:"stdout" debug:"skip"`
	Stderr   string `serde:"stderr" debug:"skip"`
	Error    string `serde:"error" debug:"skip"`
}

// InitialResetPhase (:2446), lowercase
type InitialResetPhase string

const (
	InitialResetPhaseStart            InitialResetPhase = "Start"
	InitialResetPhasePowerOffObserved InitialResetPhase = "PowerOffObserved"
	InitialResetPhaseBMCWasReset      InitialResetPhase = "BMCWasReset"
	InitialResetPhaseWaitHostBoot     InitialResetPhase = "WaitHostBoot"
)

var _ = registerUnitEnum("InitialResetPhase", renameLower,
	InitialResetPhaseStart, InitialResetPhasePowerOffObserved,
	InitialResetPhaseBMCWasReset, InitialResetPhaseWaitHostBoot)

// PowerDrainState (:2457), lowercase
type PowerDrainState string

const (
	PowerDrainStateOff        PowerDrainState = "Off"
	PowerDrainStatePowercycle PowerDrainState = "Powercycle"
	PowerDrainStateOn         PowerDrainState = "On"
)

var _ = registerUnitEnum("PowerDrainState", renameLower,
	PowerDrainStateOff, PowerDrainStatePowercycle, PowerDrainStateOn)

// ---------------------------------------------------------------------------
// FailureCause (:2465), externally tagged, lowercase

type FailureCause interface{ isFailureCause() }

type (
	FailureCauseNoError         struct{}
	FailureCauseNVMECleanFailed struct {
		Err string `serde:"err"`
	}
	FailureCauseDiscovery struct {
		Err string `serde:"err"`
	}
	FailureCauseReprovisioning struct {
		Err string `serde:"err"`
	}
	FailureCauseMachineValidation struct {
		Err string `serde:"err"`
	}
	FailureCauseUnhandledState struct {
		Err string `serde:"err"`
	}
	FailureCauseMeasurementsFailedSignatureCheck struct {
		Err string `serde:"err"`
	}
	FailureCauseMeasurementsRetired struct {
		Err string `serde:"err"`
	}
	FailureCauseMeasurementsRevoked struct {
		Err string `serde:"err"`
	}
	FailureCauseMeasurementsCAValidationFailed struct {
		Err string `serde:"err"`
	}
	FailureCauseMeasurementsNotReceived struct {
		Err string `serde:"err"`
	}
	FailureCauseDpfProvisioning struct {
		Err string `serde:"err"`
	}
	FailureCauseSpdmAttestationFailed struct {
		Err string `serde:"err"`
	}
	FailureCauseBiosSetupFailed struct {
		Err string `serde:"err"`
	}
)

var _ = registerEnum[FailureCause]("FailureCause", "", renameLower,
	v("NoError", FailureCauseNoError{}),
	v("NVMECleanFailed", FailureCauseNVMECleanFailed{}),
	v("Discovery", FailureCauseDiscovery{}),
	v("Reprovisioning", FailureCauseReprovisioning{}),
	v("MachineValidation", FailureCauseMachineValidation{}),
	v("UnhandledState", FailureCauseUnhandledState{}),
	v("MeasurementsFailedSignatureCheck", FailureCauseMeasurementsFailedSignatureCheck{}),
	v("MeasurementsRetired", FailureCauseMeasurementsRetired{}),
	v("MeasurementsRevoked", FailureCauseMeasurementsRevoked{}),
	v("MeasurementsCAValidationFailed", FailureCauseMeasurementsCAValidationFailed{}),
	v("MeasurementsNotReceived", FailureCauseMeasurementsNotReceived{}),
	v("DpfProvisioning", FailureCauseDpfProvisioning{}),
	v("SpdmAttestationFailed", FailureCauseSpdmAttestationFailed{}),
	v("BiosSetupFailed", FailureCauseBiosSetupFailed{}),
)

// StateMachineArea (:2516), lowercase
type StateMachineArea string

const (
	StateMachineAreaDefault          StateMachineArea = "Default"
	StateMachineAreaHostInit         StateMachineArea = "HostInit"
	StateMachineAreaMainFlow         StateMachineArea = "MainFlow"
	StateMachineAreaAssignedInstance StateMachineArea = "AssignedInstance"
)

var _ = registerUnitEnum("StateMachineArea", renameLower,
	StateMachineAreaDefault, StateMachineAreaHostInit,
	StateMachineAreaMainFlow, StateMachineAreaAssignedInstance)

// FailureSource (:2525), externally tagged, lowercase
type FailureSource interface{ isFailureSource() }

type (
	FailureSourceNoError          struct{}
	FailureSourceScout            struct{}
	FailureSourceStateMachine     struct{}
	FailureSourceStateMachineArea struct {
		Area StateMachineArea `serde:"0,newtype"`
	}
)

var _ = registerEnum[FailureSource]("FailureSource", "", renameLower,
	v("NoError", FailureSourceNoError{}),
	v("Scout", FailureSourceScout{}),
	v("StateMachine", FailureSourceStateMachine{}),
	v("StateMachineArea", FailureSourceStateMachineArea{}),
)

// FailureDetails (:2534)
type FailureDetails struct {
	Cause    FailureCause  `serde:"cause"`
	FailedAt time.Time     `serde:"failed_at"`
	Source   FailureSource `serde:"source"`
}

// BmcFirmwareUpgradeSubstate (:2543), tag "bmcfirmwareupdatesubstate", Ord
type BmcFirmwareUpgradeSubstate interface{ isBmcFirmwareUpgradeSubstate() }

type (
	BmcFirmwareUpgradeSubstateCheckFwVersion          struct{}
	BmcFirmwareUpgradeSubstateWaitForUpdateCompletion struct {
		FirmwareType FirmwareComponentType `serde:"firmware_type"`
		TaskID       string                `serde:"task_id"`
	}
	BmcFirmwareUpgradeSubstateReboot struct {
		Count uint32 `serde:"count"`
	}
	BmcFirmwareUpgradeSubstateWaitForERoTBackgroundCopyToComplete struct{}
	BmcFirmwareUpgradeSubstateHostPowerCycle                      struct{}
	BmcFirmwareUpgradeSubstateFailed                              struct {
		FailureDetails string `serde:"failure_details"`
	}
	BmcFirmwareUpgradeSubstateFwUpdateCompleted struct{}
)

var _ = registerEnum[BmcFirmwareUpgradeSubstate]("BmcFirmwareUpgradeSubstate", "bmcfirmwareupdatesubstate", renameLower,
	v("CheckFwVersion", BmcFirmwareUpgradeSubstateCheckFwVersion{}),
	v("WaitForUpdateCompletion", BmcFirmwareUpgradeSubstateWaitForUpdateCompletion{}),
	v("Reboot", BmcFirmwareUpgradeSubstateReboot{}),
	v("WaitForERoTBackgroundCopyToComplete", BmcFirmwareUpgradeSubstateWaitForERoTBackgroundCopyToComplete{}),
	v("HostPowerCycle", BmcFirmwareUpgradeSubstateHostPowerCycle{}),
	v("Failed", BmcFirmwareUpgradeSubstateFailed{}),
	v("FwUpdateCompleted", BmcFirmwareUpgradeSubstateFwUpdateCompleted{}),
)

// DpuDiscoveringState (:2563), tag "dpudiscoverystate", Ord
type DpuDiscoveringState interface{ isDpuDiscoveringState() }

type (
	DpuDiscoveringStateInitializing     struct{}
	DpuDiscoveringStateConfiguring      struct{}
	DpuDiscoveringStateRebootAllDPUS    struct{}
	DpuDiscoveringStateEnableSecureBoot struct {
		Count                 uint32             `serde:"count"`
		EnableSecureBootState SetSecureBootState `serde:"enable_secure_boot_state"`
	}
	DpuDiscoveringStateDisableSecureBoot struct {
		DisableSecureBootState SetSecureBootState `serde:"disable_secure_boot_state,option"`
		Count                  uint32             `serde:"count"`
	}
	DpuDiscoveringStateSetUefiHttpBoot struct{}
	DpuDiscoveringStateEnableRshim     struct{}
)

var _ = registerEnum[DpuDiscoveringState]("DpuDiscoveringState", "dpudiscoverystate", renameLower,
	v("Initializing", DpuDiscoveringStateInitializing{}),
	v("Configuring", DpuDiscoveringStateConfiguring{}),
	v("RebootAllDPUS", DpuDiscoveringStateRebootAllDPUS{}),
	v("EnableSecureBoot", DpuDiscoveringStateEnableSecureBoot{}),
	v("DisableSecureBoot", DpuDiscoveringStateDisableSecureBoot{}),
	v("SetUefiHttpBoot", DpuDiscoveringStateSetUefiHttpBoot{}),
	v("EnableRshim", DpuDiscoveringStateEnableRshim{}),
)

// InstallDpuOsState (:2583), tag "installdpuosstate", Ord
type InstallDpuOsState interface{ isInstallDpuOsState() }

type (
	InstallDpuOsStateInstallingBFB          struct{}
	InstallDpuOsStateWaitForInstallComplete struct {
		TaskID   string `serde:"task_id"`
		Progress string `serde:"progress"`
	}
	InstallDpuOsStateCompleted         struct{}
	InstallDpuOsStateInstallationError struct {
		Msg string `serde:"msg"`
	}
)

var _ = registerEnum[InstallDpuOsState]("InstallDpuOsState", "installdpuosstate", renameLower,
	v("InstallingBFB", InstallDpuOsStateInstallingBFB{}),
	v("WaitForInstallComplete", InstallDpuOsStateWaitForInstallComplete{}),
	v("Completed", InstallDpuOsStateCompleted{}),
	v("InstallationError", InstallDpuOsStateInstallationError{}),
)

// SetSecureBootState (:2592), tag "disablesecurebootstate", Ord
type SetSecureBootState interface{ isSetSecureBootState() }

type (
	SetSecureBootStateCheckSecureBootStatus struct{}
	SetSecureBootStateDisableSecureBoot     struct{} // Deprecated
	SetSecureBootStateSetSecureBoot         struct{}
	SetSecureBootStateRebootDPU             struct {
		RebootCount uint32 `serde:"reboot_count"`
	}
	SetSecureBootStateWaitCertificateUpload struct {
		TaskID string `serde:"task_id"`
	}
)

var _ = registerEnum[SetSecureBootState]("SetSecureBootState", "disablesecurebootstate", renameLower,
	v("CheckSecureBootStatus", SetSecureBootStateCheckSecureBootStatus{}),
	v("DisableSecureBoot", SetSecureBootStateDisableSecureBoot{}),
	v("SetSecureBoot", SetSecureBootStateSetSecureBoot{}),
	v("RebootDPU", SetSecureBootStateRebootDPU{}),
	v("WaitCertificateUpload", SetSecureBootStateWaitCertificateUpload{}),
)

// DpuInitState (:2605), tag "dpustate", Ord
type DpuInitState interface{ isDpuInitState() }

type (
	DpuInitStateInstallDpuOs struct {
		Substate InstallDpuOsState `serde:"substate"`
	}
	DpuInitStateDpfStates struct {
		State DpfState `serde:"state"`
	}
	DpuInitStateInit                         struct{}
	DpuInitStateWaitingForPlatformPowercycle struct {
		Substate PerformPowerOperation `serde:"substate"`
	}
	DpuInitStateWaitingForPlatformPowerOff      struct{}
	DpuInitStateWaitingForPlatformConfiguration struct{}
	DpuInitStateWaitingForUefiRestart           struct{}
	DpuInitStatePollingBiosSetup                struct{}
	DpuInitStateWaitingForNetworkConfig         struct{}
	DpuInitStateWaitingForNetworkInstall        struct{} // Deprecated
)

var _ = registerEnum[DpuInitState]("DpuInitState", "dpustate", renameLower,
	v("InstallDpuOs", DpuInitStateInstallDpuOs{}),
	v("DpfStates", DpuInitStateDpfStates{}),
	v("Init", DpuInitStateInit{}),
	v("WaitingForPlatformPowercycle", DpuInitStateWaitingForPlatformPowercycle{}),
	v("WaitingForPlatformPowerOff", DpuInitStateWaitingForPlatformPowerOff{}),
	v("WaitingForPlatformConfiguration", DpuInitStateWaitingForPlatformConfiguration{}),
	v("WaitingForUefiRestart", DpuInitStateWaitingForUefiRestart{}),
	v("PollingBiosSetup", DpuInitStatePollingBiosSetup{}),
	v("WaitingForNetworkConfig", DpuInitStateWaitingForNetworkConfig{}),
	v("WaitingForNetworkInstall", DpuInitStateWaitingForNetworkInstall{}),
)

// DpfState (:2634), tag "dpfstate", Ord. An unrecognised tag reads as
// Unknown (`#[serde(other)]`).
type DpfState interface{ isDpfState() }

type (
	DpfStateProvisioning    struct{}
	DpfStateWaitingForReady struct {
		PhaseDetail *string `serde:"phase_detail,default"`
	}
	DpfStateHandleReboot struct {
		Op         PerformPowerOperation `serde:"op"`
		RetryCount uint32                `serde:"retry_count,default"`
	}
	DpfStateDeviceReady    struct{}
	DpfStateReprovisioning struct{}
	DpfStateUnknown        struct{}
)

var _ = registerEnum[DpfState]("DpfState", "dpfstate", renameLower,
	v("Provisioning", DpfStateProvisioning{}),
	v("WaitingForReady", DpfStateWaitingForReady{}),
	v("HandleReboot", DpfStateHandleReboot{}),
	v("DeviceReady", DpfStateDeviceReady{}),
	v("Reprovisioning", DpfStateReprovisioning{}),
	v("Unknown", DpfStateUnknown{}).asOther(),
)

// PerformPowerOperation (:2666), tag "state", Ord
type PerformPowerOperation interface{ isPerformPowerOperation() }

type (
	PerformPowerOperationOff struct{}
	PerformPowerOperationOn  struct{}
)

var _ = registerEnum[PerformPowerOperation]("PerformPowerOperation", "state", renameLower,
	v("Off", PerformPowerOperationOff{}),
	v("On", PerformPowerOperationOn{}),
)

// ---------------------------------------------------------------------------
// MachineState (:2673), tag "state"

type MachineState interface{ isMachineState() }

type (
	MachineStateInit               struct{}
	MachineStateEnableIpmiOverLan  struct{}
	MachineStateDisableOnboardNics struct {
		DisableOnboardNicsState DisableOnboardNicsState `serde:"disable_onboard_nics_state"`
	}
	MachineStateWaitingForPlatformConfiguration struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	MachineStateWaitingForBiosJob struct {
		BiosConfigInfo BiosConfigInfo `serde:"bios_config_info"`
	}
	MachineStatePollingBiosSetup struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	MachineStateSetBootOrder struct {
		SetBootOrderInfo *SetBootOrderInfo `serde:"set_boot_order_info"`
	}
	MachineStateUefiSetup struct {
		UefiSetupInfo UefiSetupInfo `serde:"uefi_setup_info"`
	}
	MachineStateMeasuring struct {
		MeasuringState MeasuringState `serde:"measuring_state"`
	}
	MachineStateSpdmMeasuring struct {
		SpdmMeasuringState SpdmMeasuringState `serde:"spdm_measuring_state"`
	}
	MachineStateWaitingForDiscovery struct{}
	MachineStateDiscovered          struct {
		SkipRebootWait bool `serde:"skip_reboot_wait,default"`
	}
	MachineStateWaitingForLockdown struct {
		LockdownInfo LockdownInfo `serde:"lockdown_info"`
	}
)

var _ = registerEnum[MachineState]("MachineState", "state", renameLower,
	v("Init", MachineStateInit{}),
	v("EnableIpmiOverLan", MachineStateEnableIpmiOverLan{}),
	v("DisableOnboardNics", MachineStateDisableOnboardNics{}),
	v("WaitingForPlatformConfiguration", MachineStateWaitingForPlatformConfiguration{}),
	v("WaitingForBiosJob", MachineStateWaitingForBiosJob{}),
	v("PollingBiosSetup", MachineStatePollingBiosSetup{}),
	v("SetBootOrder", MachineStateSetBootOrder{}),
	v("UefiSetup", MachineStateUefiSetup{}),
	v("Measuring", MachineStateMeasuring{}),
	v("SpdmMeasuring", MachineStateSpdmMeasuring{}),
	v("WaitingForDiscovery", MachineStateWaitingForDiscovery{}),
	v("Discovered", MachineStateDiscovered{}),
	v("WaitingForLockdown", MachineStateWaitingForLockdown{}),
)

// DisableOnboardNicsState (:2724), tag "state"
type DisableOnboardNicsState interface{ isDisableOnboardNicsState() }

type (
	DisableOnboardNicsStateConfigureOnboardNics struct {
		Enable bool `serde:"enable"`
	}
	DisableOnboardNicsStateWaitForConfigToBeApplied struct {
		OnboardNicsDisabled bool `serde:"onboard_nics_disabled"`
	}
)

var _ = registerEnum[DisableOnboardNicsState]("DisableOnboardNicsState", "state", renameLower,
	v("ConfigureOnboardNics", DisableOnboardNicsStateConfigureOnboardNics{}),
	v("WaitForConfigToBeApplied", DisableOnboardNicsStateWaitForConfigToBeApplied{}),
)

// LockdownInfo (:2739)
type LockdownInfo struct {
	State LockdownState `serde:"state"`
	Mode  LockdownMode  `serde:"mode"`
}

// UefiSetupInfo (:2746)
type UefiSetupInfo struct {
	UefiPasswordJid   *string        `serde:"uefi_password_jid,default,skipnone"`
	CredentialVersion *uint32        `serde:"credential_version,default,skipnone"`
	UefiSetupState    UefiSetupState `serde:"uefi_setup_state"`
}

// UefiSetupState (:2760), tag "state"
type UefiSetupState interface{ isUefiSetupState() }

type (
	UefiSetupStateUnlockHost                   struct{}
	UefiSetupStateSetUefiPassword              struct{}
	UefiSetupStateWaitForPasswordJobScheduled  struct{}
	UefiSetupStatePowercycleHost               struct{}
	UefiSetupStateWaitForPasswordJobCompletion struct{}
	UefiSetupStateLockdownHost                 struct{}
)

var _ = registerEnum[UefiSetupState]("UefiSetupState", "state", renameLower,
	v("UnlockHost", UefiSetupStateUnlockHost{}),
	v("SetUefiPassword", UefiSetupStateSetUefiPassword{}),
	v("WaitForPasswordJobScheduled", UefiSetupStateWaitForPasswordJobScheduled{}),
	v("PowercycleHost", UefiSetupStatePowercycleHost{}),
	v("WaitForPasswordJobCompletion", UefiSetupStateWaitForPasswordJobCompletion{}),
	v("LockdownHost", UefiSetupStateLockdownHost{}),
)

// BiosConfigInfo (:2781), Ord
type BiosConfigInfo struct {
	BiosJobID       *string         `serde:"bios_job_id,default,skipnone"`
	BiosConfigState BiosConfigState `serde:"bios_config_state"`
	RetryCount      uint32          `serde:"retry_count,default"`
}

// BiosConfigState (:2794), tag "state", Ord
type BiosConfigState interface{ isBiosConfigState() }

type (
	BiosConfigStateWaitForBiosJobScheduled  struct{}
	BiosConfigStateRebootHost               struct{}
	BiosConfigStateWaitForBiosJobCompletion struct{}
	BiosConfigStateHandleBiosJobFailure     struct {
		Failure    string     `serde:"failure"`
		PowerState PowerState `serde:"power_state"`
	}
)

var _ = registerEnum[BiosConfigState]("BiosConfigState", "state", renameLower,
	v("WaitForBiosJobScheduled", BiosConfigStateWaitForBiosJobScheduled{}),
	v("RebootHost", BiosConfigStateRebootHost{}),
	v("WaitForBiosJobCompletion", BiosConfigStateWaitForBiosJobCompletion{}),
	v("HandleBiosJobFailure", BiosConfigStateHandleBiosJobFailure{}),
)

// SetBootOrderInfo (:2808), Ord
type SetBootOrderInfo struct {
	SetBootOrderJid   *string           `serde:"set_boot_order_jid,default,skipnone"`
	SetBootOrderState SetBootOrderState `serde:"set_boot_order_state"`
	RetryCount        uint32            `serde:"retry_count,default"`
}

// SetBootOrderState (:2821), tag "state", Ord
type SetBootOrderState interface{ isSetBootOrderState() }

type (
	SetBootOrderStateSetBootOrder                     struct{}
	SetBootOrderStateWaitForHttpBootDeviceApplied     struct{}
	SetBootOrderStateWaitForSetBootOrderJobScheduled  struct{}
	SetBootOrderStateRebootHost                       struct{}
	SetBootOrderStateWaitForSetBootOrderJobCompletion struct{}
	SetBootOrderStateHandleJobFailure                 struct {
		Failure    string     `serde:"failure"`
		PowerState PowerState `serde:"power_state"`
	}
	SetBootOrderStateCheckBootOrder struct{}
)

var _ = registerEnum[SetBootOrderState]("SetBootOrderState", "state", renameLower,
	v("SetBootOrder", SetBootOrderStateSetBootOrder{}),
	v("WaitForHttpBootDeviceApplied", SetBootOrderStateWaitForHttpBootDeviceApplied{}),
	v("WaitForSetBootOrderJobScheduled", SetBootOrderStateWaitForSetBootOrderJobScheduled{}),
	v("RebootHost", SetBootOrderStateRebootHost{}),
	v("WaitForSetBootOrderJobCompletion", SetBootOrderStateWaitForSetBootOrderJobCompletion{}),
	v("HandleJobFailure", SetBootOrderStateHandleJobFailure{}),
	v("CheckBootOrder", SetBootOrderStateCheckBootOrder{}),
)

// SecureEraseBossContext (:2839)
type SecureEraseBossContext struct {
	BossControllerID     string               `serde:"boss_controller_id"`
	SecureEraseJid       *string              `serde:"secure_erase_jid,default,skipnone"`
	Iteration            *uint32              `serde:"iteration,default,skipnone"`
	SecureEraseBossState SecureEraseBossState `serde:"secure_erase_boss_state"`
}

// SecureEraseBossState (:2850), tag "state"
type SecureEraseBossState interface{ isSecureEraseBossState() }

type (
	SecureEraseBossStateUnlockHost           struct{}
	SecureEraseBossStateSecureEraseBoss      struct{}
	SecureEraseBossStateWaitForJobCompletion struct{}
	SecureEraseBossStateHandleJobFailure     struct {
		Failure    string     `serde:"failure"`
		PowerState PowerState `serde:"power_state"`
	}
)

var _ = registerEnum[SecureEraseBossState]("SecureEraseBossState", "state", renameLower,
	v("UnlockHost", SecureEraseBossStateUnlockHost{}),
	v("SecureEraseBoss", SecureEraseBossStateSecureEraseBoss{}),
	v("WaitForJobCompletion", SecureEraseBossStateWaitForJobCompletion{}),
	v("HandleJobFailure", SecureEraseBossStateHandleJobFailure{}),
)

// CreateBossVolumeContext (:2862)
type CreateBossVolumeContext struct {
	BossControllerID      string                `serde:"boss_controller_id"`
	CreateBossVolumeJid   *string               `serde:"create_boss_volume_jid,default,skipnone"`
	Iteration             *uint32               `serde:"iteration,default,skipnone"`
	CreateBossVolumeState CreateBossVolumeState `serde:"create_boss_volume_state"`
}

// CreateBossVolumeState (:2873), tag "state"
type CreateBossVolumeState interface{ isCreateBossVolumeState() }

type (
	CreateBossVolumeStateCreateBossVolume     struct{}
	CreateBossVolumeStateWaitForJobScheduled  struct{}
	CreateBossVolumeStateRebootHost           struct{}
	CreateBossVolumeStateWaitForJobCompletion struct{}
	CreateBossVolumeStateHandleJobFailure     struct {
		Failure    string     `serde:"failure"`
		PowerState PowerState `serde:"power_state"`
	}
	CreateBossVolumeStateLockHost struct{}
)

var _ = registerEnum[CreateBossVolumeState]("CreateBossVolumeState", "state", renameLower,
	v("CreateBossVolume", CreateBossVolumeStateCreateBossVolume{}),
	v("WaitForJobScheduled", CreateBossVolumeStateWaitForJobScheduled{}),
	v("RebootHost", CreateBossVolumeStateRebootHost{}),
	v("WaitForJobCompletion", CreateBossVolumeStateWaitForJobCompletion{}),
	v("HandleJobFailure", CreateBossVolumeStateHandleJobFailure{}),
	v("LockHost", CreateBossVolumeStateLockHost{}),
)

// CleanupState (:2887), tag "state"
type CleanupState interface{ isCleanupState() }

type (
	CleanupStateInit            struct{}
	CleanupStateSecureEraseBoss struct {
		SecureEraseBossContext SecureEraseBossContext `serde:"secure_erase_boss_context"`
	}
	CleanupStateHostCleanup struct {
		BossControllerID *string `serde:"boss_controller_id,default,skipnone"`
	}
	CleanupStateCreateBossVolume struct {
		CreateBossVolumeContext CreateBossVolumeContext `serde:"create_boss_volume_context"`
	}
	CleanupStateDisableBIOSBMCLockdown struct{} // Unused
)

var _ = registerEnum[CleanupState]("CleanupState", "state", renameLower,
	v("Init", CleanupStateInit{}),
	v("SecureEraseBoss", CleanupStateSecureEraseBoss{}),
	v("HostCleanup", CleanupStateHostCleanup{}),
	v("CreateBossVolume", CleanupStateCreateBossVolume{}),
	v("DisableBIOSBMCLockdown", CleanupStateDisableBIOSBMCLockdown{}),
)

// CleanupContext (:2907), lowercase, default Deprovision
type CleanupContext string

const (
	CleanupContextDeprovision      CleanupContext = "Deprovision"
	CleanupContextInitialDiscovery CleanupContext = "InitialDiscovery"
	CleanupContextReset            CleanupContext = "Reset"
)

var cleanupContextSpec = registerUnitEnum("CleanupContext", renameLower,
	CleanupContextDeprovision, CleanupContextInitialDiscovery, CleanupContextReset)

// LockdownState (:2915), lowercase
type LockdownState string

const (
	LockdownStateSetLockdown           LockdownState = "SetLockdown"
	LockdownStateTimeWaitForDPUDown    LockdownState = "TimeWaitForDPUDown"
	LockdownStateWaitForDPUUp          LockdownState = "WaitForDPUUp"
	LockdownStatePollingLockdownStatus LockdownState = "PollingLockdownStatus"
)

var _ = registerUnitEnum("LockdownState", renameLower,
	LockdownStateSetLockdown, LockdownStateTimeWaitForDPUDown,
	LockdownStateWaitForDPUUp, LockdownStatePollingLockdownStatus)

// LockdownMode (:2925), lowercase
type LockdownMode string

const (
	LockdownModeEnable  LockdownMode = "Enable"
	LockdownModeDisable LockdownMode = "Disable"
)

var _ = registerUnitEnum("LockdownMode", renameLower, LockdownModeEnable, LockdownModeDisable)

// RetryInfo (:2932)
type RetryInfo struct {
	Count uint64 `serde:"count"`
}

// ---------------------------------------------------------------------------
// InstanceState (:2939), tag "state"

type InstanceState interface{ isInstanceState() }

type (
	InstanceStateInit                              struct{}
	InstanceStateWaitingForNetworkSegmentToBeReady struct{}
	InstanceStateWaitingForNetworkConfig           struct{}
	InstanceStateWaitingForStorageConfig           struct{}
	InstanceStateDpaProvisioning                   struct{}
	InstanceStateWaitingForDpaToBeReady            struct{}
	InstanceStateWaitingForExtensionServicesConfig struct{}
	InstanceStateWaitingForRebootToReady           struct{}
	InstanceStateReady                             struct{}
	InstanceStateHostPlatformConfiguration         struct {
		PlatformConfigState HostPlatformConfigurationState `serde:"platform_config_state"`
	}
	InstanceStateWaitingForDpusToUp        struct{}
	InstanceStateBootingWithDiscoveryImage struct {
		Retry RetryInfo `serde:"retry,default"`
	}
	InstanceStateSwitchToAdminNetwork      struct{}
	InstanceStateWaitingForNetworkReconfig struct{}
	InstanceStateDPUReprovision            struct {
		DpuStates DpuReprovisionStates `serde:"dpu_states"`
	}
	InstanceStateFailed struct {
		Details   FailureDetails `serde:"details"`
		MachineID MachineID      `serde:"machine_id"`
	}
	InstanceStateHostReprovision struct {
		ReprovisionState HostReprovisionState `serde:"reprovision_state"`
	}
	InstanceStateNetworkConfigUpdate struct {
		NetworkConfigUpdateState NetworkConfigUpdateState `serde:"network_config_update_state"`
	}
)

var _ = registerEnum[InstanceState]("InstanceState", "state", renameLower,
	v("Init", InstanceStateInit{}),
	v("WaitingForNetworkSegmentToBeReady", InstanceStateWaitingForNetworkSegmentToBeReady{}),
	v("WaitingForNetworkConfig", InstanceStateWaitingForNetworkConfig{}),
	v("WaitingForStorageConfig", InstanceStateWaitingForStorageConfig{}),
	v("DpaProvisioning", InstanceStateDpaProvisioning{}),
	v("WaitingForDpaToBeReady", InstanceStateWaitingForDpaToBeReady{}),
	v("WaitingForExtensionServicesConfig", InstanceStateWaitingForExtensionServicesConfig{}),
	v("WaitingForRebootToReady", InstanceStateWaitingForRebootToReady{}),
	v("Ready", InstanceStateReady{}),
	v("HostPlatformConfiguration", InstanceStateHostPlatformConfiguration{}),
	v("WaitingForDpusToUp", InstanceStateWaitingForDpusToUp{}),
	v("BootingWithDiscoveryImage", InstanceStateBootingWithDiscoveryImage{}),
	v("SwitchToAdminNetwork", InstanceStateSwitchToAdminNetwork{}),
	v("WaitingForNetworkReconfig", InstanceStateWaitingForNetworkReconfig{}),
	v("DPUReprovision", InstanceStateDPUReprovision{}),
	v("Failed", InstanceStateFailed{}),
	v("HostReprovision", InstanceStateHostReprovision{}),
	v("NetworkConfigUpdate", InstanceStateNetworkConfigUpdate{}),
)

// HostPlatformConfigurationState (:2978), tag "state"
type HostPlatformConfigurationState interface{ isHostPlatformConfigurationState() }

type (
	HostPlatformConfigurationStatePowerCycle struct {
		PowerOn           bool   `serde:"power_on"`
		PowerOnRetryCount uint32 `serde:"power_on_retry_count,default"`
	}
	HostPlatformConfigurationStateUnlockHost struct {
		UnlockHostState UnlockHostState `serde:"unlock_host_state,default"`
	}
	HostPlatformConfigurationStateCheckHostConfig struct{}
	HostPlatformConfigurationStateConfigureBios   struct {
		BiosConfigInfo *BiosConfigInfo `serde:"bios_config_info,default,skipnone"`
		RetryCount     uint32          `serde:"retry_count,default"`
	}
	HostPlatformConfigurationStateWaitingForBiosJob struct {
		BiosConfigInfo BiosConfigInfo `serde:"bios_config_info"`
	}
	HostPlatformConfigurationStatePollingBiosSetup struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	HostPlatformConfigurationStateSetBootOrder struct {
		SetBootOrderInfo SetBootOrderInfo `serde:"set_boot_order_info"`
	}
	HostPlatformConfigurationStateLockHost        struct{}
	HostPlatformConfigurationStateFactoryResetBmc struct {
		ResetState FactoryResetBmcState `serde:"reset_state,default"`
	}
)

var _ = registerEnum[HostPlatformConfigurationState]("HostPlatformConfigurationState", "state", renameLower,
	v("PowerCycle", HostPlatformConfigurationStatePowerCycle{}),
	v("UnlockHost", HostPlatformConfigurationStateUnlockHost{}),
	v("CheckHostConfig", HostPlatformConfigurationStateCheckHostConfig{}),
	v("ConfigureBios", HostPlatformConfigurationStateConfigureBios{}),
	v("WaitingForBiosJob", HostPlatformConfigurationStateWaitingForBiosJob{}),
	v("PollingBiosSetup", HostPlatformConfigurationStatePollingBiosSetup{}),
	v("SetBootOrder", HostPlatformConfigurationStateSetBootOrder{}),
	v("LockHost", HostPlatformConfigurationStateLockHost{}),
	v("FactoryResetBmc", HostPlatformConfigurationStateFactoryResetBmc{}),
)

// UnlockHostState (:3026), tag "state", Ord, default DisableLockdown
type UnlockHostState interface{ isUnlockHostState() }

type (
	UnlockHostStateDisableLockdown struct{}
	UnlockHostStateRebootHost      struct{}
	UnlockHostStateWaitForUefiBoot struct{}
)

var _ = registerEnum[UnlockHostState]("UnlockHostState", "state", renameLower,
	v("DisableLockdown", UnlockHostStateDisableLockdown{}),
	v("RebootHost", UnlockHostStateRebootHost{}),
	v("WaitForUefiBoot", UnlockHostStateWaitForUefiBoot{}),
).withDefault(UnlockHostStateDisableLockdown{})

// FactoryResetBmcState (:3043), tag "state", default CheckPreconditions
type FactoryResetBmcState interface{ isFactoryResetBmcState() }

type (
	FactoryResetBmcStateCheckPreconditions  struct{}
	FactoryResetBmcStateSuppressExploration struct{}
	FactoryResetBmcStateResetToDefaults     struct{}
	FactoryResetBmcStateWaitForBmc          struct{}
	FactoryResetBmcStateRestoreCredentials  struct {
		RetryCount uint32 `serde:"retry_count,default"`
	}
	FactoryResetBmcStateRemoveSuppression struct{}
)

var _ = registerEnum[FactoryResetBmcState]("FactoryResetBmcState", "state", renameLower,
	v("CheckPreconditions", FactoryResetBmcStateCheckPreconditions{}),
	v("SuppressExploration", FactoryResetBmcStateSuppressExploration{}),
	v("ResetToDefaults", FactoryResetBmcStateResetToDefaults{}),
	v("WaitForBmc", FactoryResetBmcStateWaitForBmc{}),
	v("RestoreCredentials", FactoryResetBmcStateRestoreCredentials{}),
	v("RemoveSuppression", FactoryResetBmcStateRemoveSuppression{}),
).withDefault(FactoryResetBmcStateCheckPreconditions{})

// ---------------------------------------------------------------------------
// Maintenance (:3102)

// MachineMaintenanceOperation, tag "operation", lowercase
type MachineMaintenanceOperation interface{ isMachineMaintenanceOperation() }

type (
	MachineMaintenanceOperationPowerOn  struct{}
	MachineMaintenanceOperationPowerOff struct {
		Graceful bool `serde:"graceful,default"`
	}
	MachineMaintenanceOperationReset struct {
		Graceful bool `serde:"graceful,default,skipfalse"`
	}
	MachineMaintenanceOperationReboot       struct{}
	MachineMaintenanceOperationAcPowercycle struct {
		State AcPowercycleState `serde:"state,default"`
	}
	MachineMaintenanceOperationChassisReset struct {
		ChassisID string `serde:"chassis_id"`
	}
)

var _ = registerEnum[MachineMaintenanceOperation]("MachineMaintenanceOperation", "operation", renameLower,
	v("PowerOn", MachineMaintenanceOperationPowerOn{}),
	v("PowerOff", MachineMaintenanceOperationPowerOff{}),
	v("Reset", MachineMaintenanceOperationReset{}),
	v("Reboot", MachineMaintenanceOperationReboot{}),
	v("AcPowercycle", MachineMaintenanceOperationAcPowercycle{}),
	v("ChassisReset", MachineMaintenanceOperationChassisReset{}),
)

// AcPowercycleState (:3130), tag "phase", lowercase, default PowerCycle
type AcPowercycleState interface{ isAcPowercycleState() }

type (
	AcPowercycleStatePowerCycle         struct{}
	AcPowercycleStateDisableOnboardNics struct {
		State DisableOnboardNicsState `serde:"state"`
	}
)

var _ = registerEnum[AcPowercycleState]("AcPowercycleState", "phase", renameLower,
	v("PowerCycle", AcPowercycleStatePowerCycle{}),
	v("DisableOnboardNics", AcPowercycleStateDisableOnboardNics{}),
).withDefault(AcPowercycleStatePowerCycle{})

// MachineMaintenanceRequest (:3139)
type MachineMaintenanceRequest struct {
	ActionID    *UUID                       `serde:"action_id,default,skipnone"`
	RequestedAt time.Time                   `serde:"requested_at"`
	Initiator   string                      `serde:"initiator"`
	Operation   MachineMaintenanceOperation `serde:"operation"`
}

// Equal is the Rust PartialEq: action_id is log correlation, not identity.
func (r MachineMaintenanceRequest) Equal(o MachineMaintenanceRequest) bool {
	return r.RequestedAt.Equal(o.RequestedAt) && r.Initiator == o.Initiator && Equal(r.Operation, o.Operation)
}

// ReprovisionRequest (:3086)
type ReprovisionRequest struct {
	RequestedAt time.Time `serde:"requested_at"`
	Initiator   string    `serde:"initiator"`
	// Deprecated in Core; still required in the JSON.
	UpdateFirmware                bool       `serde:"update_firmware"`
	StartedAt                     *time.Time `serde:"started_at,default"`
	UserApprovalReceived          bool       `serde:"user_approval_received,default"`
	RestartReprovisionRequestedAt time.Time  `serde:"restart_reprovision_requested_at,default"`
}

// HostReprovisionRequest (:3159)
type HostReprovisionRequest struct {
	RequestedAt          time.Time  `serde:"requested_at"`
	Initiator            string     `serde:"initiator"`
	StartedAt            *time.Time `serde:"started_at"`
	UserApprovalReceived bool       `serde:"user_approval_received"`
	RequestReset         *bool      `serde:"request_reset"`
}

// ResetRequest (:3169)
type ResetRequest struct {
	RequestedAt   time.Time  `serde:"requested_at"`
	Initiator     string     `serde:"initiator"`
	StartedAt     *time.Time `serde:"started_at"`
	IgnoreCleanup bool       `serde:"ignore_cleanup,default"`
}

// UpgradeDecision (:3181)
type UpgradeDecision struct {
	ShouldUpgrade bool      `serde:"should_upgrade"`
	ToVersion     string    `serde:"to_version"`
	LastUpdated   time.Time `serde:"last_updated"`
}

// ---------------------------------------------------------------------------
// BOM validation (:3920)

type BomValidatingContext struct {
	MachineValidationContext *MachineValidationContext `serde:"machine_validation_context"`
	RebootRetryCount         *int64                    `serde:"reboot_retry_count"`
}

// MachineValidationContext (:3931), no rename
type MachineValidationContext string

const (
	MachineValidationContextDiscovery MachineValidationContext = "Discovery"
	MachineValidationContextCleanup   MachineValidationContext = "Cleanup"
	MachineValidationContextOnDemand  MachineValidationContext = "OnDemand"
)

var _ = registerUnitEnum("MachineValidationContext", renameNone,
	MachineValidationContextDiscovery, MachineValidationContextCleanup, MachineValidationContextOnDemand)

// BomValidating (:3954), externally tagged, no rename, newtype variants
type BomValidating interface{ isBomValidating() }

type (
	BomValidatingMatchingSku struct {
		Context BomValidatingContext `serde:"0,newtype"`
	}
	BomValidatingUpdatingInventory struct {
		Context BomValidatingContext `serde:"0,newtype"`
	}
	BomValidatingVerifyingSku struct {
		Context BomValidatingContext `serde:"0,newtype"`
	}
	BomValidatingSkuVerificationFailed struct {
		Context BomValidatingContext `serde:"0,newtype"`
	}
	BomValidatingWaitingForSkuAssignment struct {
		Context BomValidatingContext `serde:"0,newtype"`
	}
	BomValidatingSkuMissing struct {
		Context BomValidatingContext `serde:"0,newtype"`
	}
)

var _ = registerEnum[BomValidating]("BomValidating", "", renameNone,
	v("MatchingSku", BomValidatingMatchingSku{}),
	v("UpdatingInventory", BomValidatingUpdatingInventory{}),
	v("VerifyingSku", BomValidatingVerifyingSku{}),
	v("SkuVerificationFailed", BomValidatingSkuVerificationFailed{}),
	v("WaitingForSkuAssignment", BomValidatingWaitingForSkuAssignment{}),
	v("SkuMissing", BomValidatingSkuMissing{}),
)

// PowerState (:4050), no rename, Ord
type PowerState string

const (
	PowerStateOff         PowerState = "Off"
	PowerStateOn          PowerState = "On"
	PowerStatePoweringOff PowerState = "PoweringOff"
	PowerStatePoweringOn  PowerState = "PoweringOn"
	PowerStatePaused      PowerState = "Paused"
	PowerStateReset       PowerState = "Reset"
	PowerStateUnknown     PowerState = "Unknown"
)

var _ = registerUnitEnum("PowerState", renameNone,
	PowerStateOff, PowerStateOn, PowerStatePoweringOff, PowerStatePoweringOn,
	PowerStatePaused, PowerStateReset, PowerStateUnknown)

// ---------------------------------------------------------------------------
// Boot interface target (crates/api-model/src/machine_boot_interface.rs)

// MachineBootInterface (:108), `rename_all = "PascalCase"`
type MachineBootInterface struct {
	MacAddress  MAC    `serde:"MacAddress" rust:"mac_address"`
	InterfaceID string `serde:"InterfaceId" rust:"interface_id"`
}

// MachineBootInterfaceTarget (:154), externally tagged, PascalCase
type MachineBootInterfaceTarget interface{ isMachineBootInterfaceTarget() }

type (
	MachineBootInterfaceTargetPair struct {
		Interface MachineBootInterface `serde:"0,newtype"`
	}
	MachineBootInterfaceTargetMacOnly struct {
		MacAddress MAC `serde:"0,newtype"`
	}
)

var _ = registerEnum[MachineBootInterfaceTarget]("MachineBootInterfaceTarget", "", renameNone,
	v("Pair", MachineBootInterfaceTargetPair{}),
	v("MacOnly", MachineBootInterfaceTargetMacOnly{}),
)

// ---------------------------------------------------------------------------
// DPF BMC rotation (crates/api-model/src/machine/dpf_bmc_rotation.rs)

// DpfBmcRotation (:12)
type DpfBmcRotation struct {
	BmcMacs []MAC               `serde:"bmc_macs"`
	Phase   DpfBmcRotationPhase `serde:"phase"`
}

// DpfBmcRotationPhase (:18), tag "step", snake_case
type DpfBmcRotationPhase interface{ isDpfBmcRotationPhase() }

type (
	DpfBmcRotationPhaseSuppressExploration         struct{}
	DpfBmcRotationPhaseAwaitExplorationSuppression struct{}
	DpfBmcRotationPhaseRotateHost                  struct{}
	DpfBmcRotationPhaseRotateDpus                  struct {
		Completed []DpuMachineID     `serde:"completed"`
		Current   *DpfDpuBmcRotation `serde:"current"`
	}
	DpfBmcRotationPhaseResumeExploration struct{}
)

var _ = registerEnum[DpfBmcRotationPhase]("DpfBmcRotationPhase", "step", renameSnake,
	v("SuppressExploration", DpfBmcRotationPhaseSuppressExploration{}),
	v("AwaitExplorationSuppression", DpfBmcRotationPhaseAwaitExplorationSuppression{}),
	v("RotateHost", DpfBmcRotationPhaseRotateHost{}),
	v("RotateDpus", DpfBmcRotationPhaseRotateDpus{}),
	v("ResumeExploration", DpfBmcRotationPhaseResumeExploration{}),
)

// DpfDpuBmcRotation (:32)
type DpfDpuBmcRotation struct {
	OperationID     UUID                  `serde:"operation_id"`
	DpuMachineID    DpuMachineID          `serde:"dpu_machine_id"`
	DeviceMac       MAC                   `serde:"device_mac"`
	DeviceUID       string                `serde:"device_uid"`
	PreviousSecret  *string               `serde:"previous_secret"`
	TargetSecret    string                `serde:"target_secret"`
	PreviousVersion *int32                `serde:"previous_version"`
	TargetVersion   int32                 `serde:"target_version"`
	Forced          bool                  `serde:"forced"`
	Step            DpfDpuBmcRotationStep `serde:"step"`
}

// DpfDpuBmcRotationStep (:46), tag "step", snake_case
type DpfDpuBmcRotationStep interface{ isDpfDpuBmcRotationStep() }

type (
	DpfDpuBmcRotationStepSaveRecoveryCredentials struct{}
	DpfDpuBmcRotationStepEnsureTargetSecret      struct{}
	DpfDpuBmcRotationStepUpdateReference         struct{}
	DpfDpuBmcRotationStepAwaitAdoption           struct{}
	DpfDpuBmcRotationStepRecover                 struct {
		Reason  string             `serde:"reason"`
		Next    DpfBmcRecoveryStep `serde:"next"`
		RetryAt *time.Time         `serde:"retry_at,default,skipnone"`
	}
	DpfDpuBmcRotationStepReconcileCredential       struct{}
	DpfDpuBmcRotationStepInvalidateSessions        struct{}
	DpfDpuBmcRotationStepRecordVersion             struct{}
	DpfDpuBmcRotationStepDeletePreviousSecret      struct{}
	DpfDpuBmcRotationStepForgetRecoveryCredentials struct{}
)

var _ = registerEnum[DpfDpuBmcRotationStep]("DpfDpuBmcRotationStep", "step", renameSnake,
	v("SaveRecoveryCredentials", DpfDpuBmcRotationStepSaveRecoveryCredentials{}),
	v("EnsureTargetSecret", DpfDpuBmcRotationStepEnsureTargetSecret{}),
	v("UpdateReference", DpfDpuBmcRotationStepUpdateReference{}),
	v("AwaitAdoption", DpfDpuBmcRotationStepAwaitAdoption{}),
	v("Recover", DpfDpuBmcRotationStepRecover{}),
	v("ReconcileCredential", DpfDpuBmcRotationStepReconcileCredential{}),
	v("InvalidateSessions", DpfDpuBmcRotationStepInvalidateSessions{}),
	v("RecordVersion", DpfDpuBmcRotationStepRecordVersion{}),
	v("DeletePreviousSecret", DpfDpuBmcRotationStepDeletePreviousSecret{}),
	v("ForgetRecoveryCredentials", DpfDpuBmcRotationStepForgetRecoveryCredentials{}),
)

// DpfBmcRecoveryStep (:66), snake_case
type DpfBmcRecoveryStep string

const (
	DpfBmcRecoveryStepObserveReference    DpfBmcRecoveryStep = "ObserveReference"
	DpfBmcRecoveryStepObserveAdoption     DpfBmcRecoveryStep = "ObserveAdoption"
	DpfBmcRecoveryStepRestoreTargetSecret DpfBmcRecoveryStep = "RestoreTargetSecret"
)

var _ = registerUnitEnum("DpfBmcRecoveryStep", renameSnake,
	DpfBmcRecoveryStepObserveReference, DpfBmcRecoveryStepObserveAdoption,
	DpfBmcRecoveryStepRestoreTargetSecret)

// ---------------------------------------------------------------------------
// NIC firmware (crates/api-model/src/machine/nic_firmware.rs)

// NicFirmwareOperation is the payload of NicFirmwareUpdating. Only `phase`
// is decoded (Display, SLA and metric names need it); the whole operation
// is kept as raw JSON and written back unchanged. Core validates the other
// fields (`deny_unknown_fields`); this port does not. See NOT PORTED.
type NicFirmwareOperation struct {
	Phase NicFirmwarePhase
	Raw   json.RawMessage
}

func (o NicFirmwareOperation) serdeEncode() ([]byte, error) {
	if len(o.Raw) == 0 {
		return nil, errUnported("NicFirmwareOperation without stored JSON (building one in Go)")
	}
	return o.Raw, nil
}

func (o *NicFirmwareOperation) serdeDecode(raw []byte) error {
	fields, err := splitObject(raw, "", "struct NicFirmwareOperation")
	if err != nil {
		return err
	}
	phase, ok := fields["phase"]
	if !ok {
		return derr("", "missing field `phase`")
	}
	if err := decodeValue(phase, reflect.ValueOf(&o.Phase).Elem(), "phase", false); err != nil {
		return err
	}
	o.Raw = append(json.RawMessage(nil), raw...)
	return nil
}

func (o NicFirmwareOperation) rustDebug() (string, error) {
	return "", errUnported("Debug text of NicFirmwareOperation")
}
func (o NicFirmwareOperation) rustCompare(any) int {
	panic("machinemodel: NicFirmwareOperation has no ordering")
}

// NicFirmwarePhase (nic_firmware.rs:281), externally tagged, no rename,
// deny_unknown_fields
type NicFirmwarePhase interface{ isNicFirmwarePhase() }

type (
	NicFirmwarePhaseObservingSupervisor struct {
		TargetIndex uint64 `serde:"target_index"`
	}
	NicFirmwarePhaseUnlocking struct {
		TargetIndex uint64 `serde:"target_index"`
	}
	NicFirmwarePhaseUpdatingFirmware struct {
		TargetIndex uint64 `serde:"target_index"`
	}
	NicFirmwarePhaseRebooting struct {
		StartedAt     time.Time  `serde:"started_at"`
		LastAttemptAt *time.Time `serde:"last_attempt_at"`
	}
	NicFirmwarePhaseReobserving struct {
		NotBefore time.Time `serde:"not_before"`
	}
	NicFirmwarePhaseRestoringLockdown struct {
		TargetIndex uint64  `serde:"target_index"`
		Failure     *string `serde:"failure"`
	}
	NicFirmwarePhaseFailed struct {
		Reason string `serde:"reason"`
	}
)

var _ = registerEnum[NicFirmwarePhase]("NicFirmwarePhase", "", renameNone,
	v("ObservingSupervisor", NicFirmwarePhaseObservingSupervisor{}),
	v("Unlocking", NicFirmwarePhaseUnlocking{}),
	v("UpdatingFirmware", NicFirmwarePhaseUpdatingFirmware{}),
	v("Rebooting", NicFirmwarePhaseRebooting{}),
	v("Reobserving", NicFirmwarePhaseReobserving{}),
	v("RestoringLockdown", NicFirmwarePhaseRestoringLockdown{}),
	v("Failed", NicFirmwarePhaseFailed{}),
).denyUnknown()

func init() {
	unitEnumDefaults[cleanupContextSpec.typ] = string(CleanupContextDeprovision)
}

// UnportedError names a Core code path this port does not implement.
type UnportedError struct{ What string }

func (e *UnportedError) Error() string { return "machinemodel: not ported: " + e.What }

func errUnported(what string) error { return &UnportedError{What: what} }

var _ = fmt.Sprintf
