// Code generated from states.go by gen.py (see states.go header); DO NOT EDIT.

package machinemodel

// ManagedHostState variants
func (ManagedHostStateDpuDiscoveringState) isManagedHostState()              {}
func (x ManagedHostStateDpuDiscoveringState) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (ManagedHostStateDPUInit) isManagedHostState()                          {}
func (x ManagedHostStateDPUInit) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (ManagedHostStateHostInit) isManagedHostState()                         {}
func (x ManagedHostStateHostInit) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (ManagedHostStateValidation) isManagedHostState()                       {}
func (x ManagedHostStateValidation) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (ManagedHostStateReady) isManagedHostState()                            {}
func (x ManagedHostStateReady) MarshalJSON() ([]byte, error)                 { return Marshal(x) }
func (ManagedHostStateDecommissioning) isManagedHostState()                  {}
func (x ManagedHostStateDecommissioning) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ManagedHostStateReset) isManagedHostState()                            {}
func (x ManagedHostStateReset) MarshalJSON() ([]byte, error)                 { return Marshal(x) }
func (ManagedHostStateBootConfiguring) isManagedHostState()                  {}
func (x ManagedHostStateBootConfiguring) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ManagedHostStateMaintenance) isManagedHostState()                      {}
func (x ManagedHostStateMaintenance) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (ManagedHostStateNicFirmwareUpdating) isManagedHostState()              {}
func (x ManagedHostStateNicFirmwareUpdating) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (ManagedHostStateAssigned) isManagedHostState()                         {}
func (x ManagedHostStateAssigned) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (ManagedHostStateWaitingForCleanup) isManagedHostState()                {}
func (x ManagedHostStateWaitingForCleanup) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (ManagedHostStateForceDeletion) isManagedHostState()                    {}
func (x ManagedHostStateForceDeletion) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (ManagedHostStateCreated) isManagedHostState()                          {}
func (x ManagedHostStateCreated) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (ManagedHostStateConfigureAstra) isManagedHostState()                   {}
func (x ManagedHostStateConfigureAstra) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (ManagedHostStateFailed) isManagedHostState()                           {}
func (x ManagedHostStateFailed) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (ManagedHostStateDPUReprovision) isManagedHostState()                   {}
func (x ManagedHostStateDPUReprovision) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (ManagedHostStateHostReprovision) isManagedHostState()                  {}
func (x ManagedHostStateHostReprovision) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ManagedHostStateRotatingBmc) isManagedHostState()                      {}
func (x ManagedHostStateRotatingBmc) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (ManagedHostStateRotatingHostUefi) isManagedHostState()                 {}
func (x ManagedHostStateRotatingHostUefi) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (ManagedHostStateRotatingDpuUefi) isManagedHostState()                  {}
func (x ManagedHostStateRotatingDpuUefi) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ManagedHostStateRotatingNicLockdown) isManagedHostState()              {}
func (x ManagedHostStateRotatingNicLockdown) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (ManagedHostStateMeasuring) isManagedHostState()                        {}
func (x ManagedHostStateMeasuring) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (ManagedHostStatePostAssignedMeasuring) isManagedHostState()            {}
func (x ManagedHostStatePostAssignedMeasuring) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (ManagedHostStatePreAssignedMeasuring) isManagedHostState()             {}
func (x ManagedHostStatePreAssignedMeasuring) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (ManagedHostStateStartAssignmentCycle) isManagedHostState()             {}
func (x ManagedHostStateStartAssignmentCycle) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (ManagedHostStateBomValidating) isManagedHostState()                    {}
func (x ManagedHostStateBomValidating) MarshalJSON() ([]byte, error)         { return Marshal(x) }

// DecodeManagedHostState decodes one ManagedHostState the way Core's serde does.
func DecodeManagedHostState(data []byte) (ManagedHostState, error) {
	var x ManagedHostState
	err := Unmarshal(data, &x)
	return x, err
}

// DecommissioningState variants
func (DecommissioningStateSuppressingSiteExplorer) isDecommissioningState()          {}
func (x DecommissioningStateSuppressingSiteExplorer) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (DecommissioningStateDeconfiguringHost) isDecommissioningState()                {}
func (x DecommissioningStateDeconfiguringHost) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (DecommissioningStateDeconfiguringDpus) isDecommissioningState()                {}
func (x DecommissioningStateDeconfiguringDpus) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (DecommissioningStateSuppressingOobDhcp) isDecommissioningState()               {}
func (x DecommissioningStateSuppressingOobDhcp) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (DecommissioningStatePowerCyclingHost) isDecommissioningState()                 {}
func (x DecommissioningStatePowerCyclingHost) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (DecommissioningStatePoweringOnHost) isDecommissioningState()                   {}
func (x DecommissioningStatePoweringOnHost) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (DecommissioningStateWaitingForOobDhcpAcknowledgement) isDecommissioningState() {}
func (x DecommissioningStateWaitingForOobDhcpAcknowledgement) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DecommissioningStateSuppressingBmcDhcp) isDecommissioningState()               {}
func (x DecommissioningStateSuppressingBmcDhcp) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (DecommissioningStateFactoryResettingBmcs) isDecommissioningState()             {}
func (x DecommissioningStateFactoryResettingBmcs) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (DecommissioningStateWaitingForBmcDhcpAcknowledgement) isDecommissioningState() {}
func (x DecommissioningStateWaitingForBmcDhcpAcknowledgement) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DecommissioningStateDeletingManagedCredentials) isDecommissioningState() {}
func (x DecommissioningStateDeletingManagedCredentials) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DecommissioningStateDecommissioned) isDecommissioningState()        {}
func (x DecommissioningStateDecommissioned) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeDecommissioningState decodes one DecommissioningState the way Core's serde does.
func DecodeDecommissioningState(data []byte) (DecommissioningState, error) {
	var x DecommissioningState
	err := Unmarshal(data, &x)
	return x, err
}

// DeconfiguringHostState variants
func (DeconfiguringHostStateDisableLockdown) isDeconfiguringHostState()            {}
func (x DeconfiguringHostStateDisableLockdown) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (DeconfiguringHostStateRebootAfterLockdown) isDeconfiguringHostState()        {}
func (x DeconfiguringHostStateRebootAfterLockdown) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (DeconfiguringHostStateClearSuperNicLockdown) isDeconfiguringHostState()      {}
func (x DeconfiguringHostStateClearSuperNicLockdown) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DeconfiguringHostStateWaitForSuperNicLockdown) isDeconfiguringHostState()    {}
func (x DeconfiguringHostStateWaitForSuperNicLockdown) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DeconfiguringHostStateClearUefiPassword) isDeconfiguringHostState()               {}
func (x DeconfiguringHostStateClearUefiPassword) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (DeconfiguringHostStateWaitForUefiPasswordJobScheduled) isDeconfiguringHostState() {}
func (x DeconfiguringHostStateWaitForUefiPasswordJobScheduled) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DeconfiguringHostStateRebootAfterUefiPassword) isDeconfiguringHostState() {}
func (x DeconfiguringHostStateRebootAfterUefiPassword) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DeconfiguringHostStateWaitForUefiPasswordJobCompletion) isDeconfiguringHostState() {}
func (x DeconfiguringHostStateWaitForUefiPasswordJobCompletion) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DeconfiguringHostStateResetUefiSettings) isDeconfiguringHostState()      {}
func (x DeconfiguringHostStateResetUefiSettings) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeDeconfiguringHostState decodes one DeconfiguringHostState the way Core's serde does.
func DecodeDeconfiguringHostState(data []byte) (DeconfiguringHostState, error) {
	var x DeconfiguringHostState
	err := Unmarshal(data, &x)
	return x, err
}

// DeconfiguringDpuState variants
func (DeconfiguringDpuStateDeletingFromDpf) isDeconfiguringDpuState()               {}
func (x DeconfiguringDpuStateDeletingFromDpf) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (DeconfiguringDpuStateInstallingBfb) isDeconfiguringDpuState()                 {}
func (x DeconfiguringDpuStateInstallingBfb) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (DeconfiguringDpuStateWaitForInstallComplete) isDeconfiguringDpuState()        {}
func (x DeconfiguringDpuStateWaitForInstallComplete) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (DeconfiguringDpuStateWaitingForBootAfterBfbInstall) isDeconfiguringDpuState() {}
func (x DeconfiguringDpuStateWaitingForBootAfterBfbInstall) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DeconfiguringDpuStateComplete) isDeconfiguringDpuState()       {}
func (x DeconfiguringDpuStateComplete) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeDeconfiguringDpuState decodes one DeconfiguringDpuState the way Core's serde does.
func DecodeDeconfiguringDpuState(data []byte) (DeconfiguringDpuState, error) {
	var x DeconfiguringDpuState
	err := Unmarshal(data, &x)
	return x, err
}

// AttestationMode variants
func (AttestationModeMeasuredBoot) isAttestationMode()                {}
func (x AttestationModeMeasuredBoot) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (AttestationModeSpdmAttestation) isAttestationMode()             {}
func (x AttestationModeSpdmAttestation) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeAttestationMode decodes one AttestationMode the way Core's serde does.
func DecodeAttestationMode(data []byte) (AttestationMode, error) {
	var x AttestationMode
	err := Unmarshal(data, &x)
	return x, err
}

// MachineValidatingState variants
func (MachineValidatingStateRebootHost) isMachineValidatingState()               {}
func (x MachineValidatingStateRebootHost) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (MachineValidatingStateMachineValidating) isMachineValidatingState()        {}
func (x MachineValidatingStateMachineValidating) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (MachineValidatingStatePrepareBootRepair) isMachineValidatingState()        {}
func (x MachineValidatingStatePrepareBootRepair) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (MachineValidatingStateUnlockForBootRepair) isMachineValidatingState()      {}
func (x MachineValidatingStateUnlockForBootRepair) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (MachineValidatingStateCheckBootConfigForRepair) isMachineValidatingState() {}
func (x MachineValidatingStateCheckBootConfigForRepair) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (MachineValidatingStateConfigureBootBios) isMachineValidatingState()          {}
func (x MachineValidatingStateConfigureBootBios) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (MachineValidatingStateWaitingForBootBiosJob) isMachineValidatingState()      {}
func (x MachineValidatingStateWaitingForBootBiosJob) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (MachineValidatingStatePollingBootBiosSetup) isMachineValidatingState()       {}
func (x MachineValidatingStatePollingBootBiosSetup) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (MachineValidatingStateRepairBootConfig) isMachineValidatingState()           {}
func (x MachineValidatingStateRepairBootConfig) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (MachineValidatingStateLockAfterBootRepair) isMachineValidatingState()        {}
func (x MachineValidatingStateLockAfterBootRepair) MarshalJSON() ([]byte, error)   { return Marshal(x) }

// DecodeMachineValidatingState decodes one MachineValidatingState the way Core's serde does.
func DecodeMachineValidatingState(data []byte) (MachineValidatingState, error) {
	var x MachineValidatingState
	err := Unmarshal(data, &x)
	return x, err
}

// ReadyBootConfigPostLockAction variants
func (ReadyBootConfigPostLockActionReturnToPrepare) isReadyBootConfigPostLockAction() {}
func (x ReadyBootConfigPostLockActionReturnToPrepare) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (ReadyBootConfigPostLockActionConvergence) isReadyBootConfigPostLockAction() {}
func (x ReadyBootConfigPostLockActionConvergence) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (ReadyBootConfigPostLockActionMachine) isReadyBootConfigPostLockAction()     {}
func (x ReadyBootConfigPostLockActionMachine) MarshalJSON() ([]byte, error)       { return Marshal(x) }

// DecodeReadyBootConfigPostLockAction decodes one ReadyBootConfigPostLockAction the way Core's serde does.
func DecodeReadyBootConfigPostLockAction(data []byte) (ReadyBootConfigPostLockAction, error) {
	var x ReadyBootConfigPostLockAction
	err := Unmarshal(data, &x)
	return x, err
}

// ConfigureAstraState variants
func (ConfigureAstraStateEnableNics) isConfigureAstraState()                   {}
func (x ConfigureAstraStateEnableNics) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (ConfigureAstraStateWaitingForPowercycle) isConfigureAstraState()         {}
func (x ConfigureAstraStateWaitingForPowercycle) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeConfigureAstraState decodes one ConfigureAstraState the way Core's serde does.
func DecodeConfigureAstraState(data []byte) (ConfigureAstraState, error) {
	var x ConfigureAstraState
	err := Unmarshal(data, &x)
	return x, err
}

// ReadyBootConfigState variants
func (ReadyBootConfigStatePrepare) isReadyBootConfigState()                    {}
func (x ReadyBootConfigStatePrepare) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (ReadyBootConfigStateUnlockHost) isReadyBootConfigState()                 {}
func (x ReadyBootConfigStateUnlockHost) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (ReadyBootConfigStateCheckHostConfig) isReadyBootConfigState()            {}
func (x ReadyBootConfigStateCheckHostConfig) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (ReadyBootConfigStateConfigureBios) isReadyBootConfigState()              {}
func (x ReadyBootConfigStateConfigureBios) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ReadyBootConfigStateWaitingForBiosJob) isReadyBootConfigState()          {}
func (x ReadyBootConfigStateWaitingForBiosJob) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (ReadyBootConfigStatePollingBiosSetup) isReadyBootConfigState()           {}
func (x ReadyBootConfigStatePollingBiosSetup) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (ReadyBootConfigStateSetBootOrder) isReadyBootConfigState()               {}
func (x ReadyBootConfigStateSetBootOrder) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (ReadyBootConfigStateLockHost) isReadyBootConfigState()                   {}
func (x ReadyBootConfigStateLockHost) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (ReadyBootConfigStateRestoreFullLockdown) isReadyBootConfigState()        {}
func (x ReadyBootConfigStateRestoreFullLockdown) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (ReadyBootConfigStateFailed) isReadyBootConfigState()                     {}
func (x ReadyBootConfigStateFailed) MarshalJSON() ([]byte, error)              { return Marshal(x) }

// DecodeReadyBootConfigState decodes one ReadyBootConfigState the way Core's serde does.
func DecodeReadyBootConfigState(data []byte) (ReadyBootConfigState, error) {
	var x ReadyBootConfigState
	err := Unmarshal(data, &x)
	return x, err
}

// ValidationState variants
func (ValidationStateMachineValidation) isValidationState()             {}
func (x ValidationStateMachineValidation) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeValidationState decodes one ValidationState the way Core's serde does.
func DecodeValidationState(data []byte) (ValidationState, error) {
	var x ValidationState
	err := Unmarshal(data, &x)
	return x, err
}

// ReprovisionState variants
func (ReprovisionStateBmcFirmwareUpgrade) isReprovisionState()                  {}
func (x ReprovisionStateBmcFirmwareUpgrade) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ReprovisionStateFirmwareUpgrade) isReprovisionState()                     {}
func (x ReprovisionStateFirmwareUpgrade) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (ReprovisionStateDpfStates) isReprovisionState()                           {}
func (x ReprovisionStateDpfStates) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (ReprovisionStateInstallDpuOs) isReprovisionState()                        {}
func (x ReprovisionStateInstallDpuOs) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (ReprovisionStateWaitingForNetworkInstall) isReprovisionState()            {}
func (x ReprovisionStateWaitingForNetworkInstall) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (ReprovisionStatePoweringOffHost) isReprovisionState()                     {}
func (x ReprovisionStatePoweringOffHost) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (ReprovisionStatePowerDown) isReprovisionState()                           {}
func (x ReprovisionStatePowerDown) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (ReprovisionStateBufferTime) isReprovisionState()                          {}
func (x ReprovisionStateBufferTime) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (ReprovisionStateVerifyFirmareVersions) isReprovisionState()               {}
func (x ReprovisionStateVerifyFirmareVersions) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (ReprovisionStateWaitingForNetworkConfig) isReprovisionState()             {}
func (x ReprovisionStateWaitingForNetworkConfig) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (ReprovisionStatePrepareHostBootRepair) isReprovisionState()               {}
func (x ReprovisionStatePrepareHostBootRepair) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (ReprovisionStateUnlockHostForBootRepair) isReprovisionState()             {}
func (x ReprovisionStateUnlockHostForBootRepair) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (ReprovisionStateCheckHostBootConfig) isReprovisionState()                 {}
func (x ReprovisionStateCheckHostBootConfig) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (ReprovisionStateCheckHostBootConfigAfterHostReboot) isReprovisionState()  {}
func (x ReprovisionStateCheckHostBootConfigAfterHostReboot) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (ReprovisionStateConfigureHostBoot) isReprovisionState()                  {}
func (x ReprovisionStateConfigureHostBoot) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (ReprovisionStateWaitingForHostBiosJob) isReprovisionState()              {}
func (x ReprovisionStateWaitingForHostBiosJob) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (ReprovisionStatePollingHostBiosSetup) isReprovisionState()               {}
func (x ReprovisionStatePollingHostBiosSetup) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (ReprovisionStateSetHostBootOrder) isReprovisionState()                   {}
func (x ReprovisionStateSetHostBootOrder) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (ReprovisionStateLockHostAfterBootRepair) isReprovisionState()            {}
func (x ReprovisionStateLockHostAfterBootRepair) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (ReprovisionStateRebootHostBmc) isReprovisionState()                      {}
func (x ReprovisionStateRebootHostBmc) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (ReprovisionStateRebootHost) isReprovisionState()                         {}
func (x ReprovisionStateRebootHost) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (ReprovisionStateNotUnderReprovision) isReprovisionState()                {}
func (x ReprovisionStateNotUnderReprovision) MarshalJSON() ([]byte, error)     { return Marshal(x) }

// DecodeReprovisionState decodes one ReprovisionState the way Core's serde does.
func DecodeReprovisionState(data []byte) (ReprovisionState, error) {
	var x ReprovisionState
	err := Unmarshal(data, &x)
	return x, err
}

// SpdmMeasuringState variants
func (SpdmMeasuringStateTriggerMeasurements) isSpdmMeasuringState()          {}
func (x SpdmMeasuringStateTriggerMeasurements) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (SpdmMeasuringStatePollResult) isSpdmMeasuringState()                   {}
func (x SpdmMeasuringStatePollResult) MarshalJSON() ([]byte, error)          { return Marshal(x) }

// DecodeSpdmMeasuringState decodes one SpdmMeasuringState the way Core's serde does.
func DecodeSpdmMeasuringState(data []byte) (SpdmMeasuringState, error) {
	var x SpdmMeasuringState
	err := Unmarshal(data, &x)
	return x, err
}

// HostReprovisionState variants
func (HostReprovisionStateCheckingFirmware) isHostReprovisionState()              {}
func (x HostReprovisionStateCheckingFirmware) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (HostReprovisionStateCheckingFirmwareRepeat) isHostReprovisionState()        {}
func (x HostReprovisionStateCheckingFirmwareRepeat) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (HostReprovisionStateCheckingFirmwareV2) isHostReprovisionState()            {}
func (x HostReprovisionStateCheckingFirmwareV2) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (HostReprovisionStateCheckingFirmwareRepeatV2) isHostReprovisionState()      {}
func (x HostReprovisionStateCheckingFirmwareRepeatV2) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (HostReprovisionStateInitialReset) isHostReprovisionState()                   {}
func (x HostReprovisionStateInitialReset) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (HostReprovisionStateWaitingForManualUpgrade) isHostReprovisionState()        {}
func (x HostReprovisionStateWaitingForManualUpgrade) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (HostReprovisionStateWaitingForScript) isHostReprovisionState()               {}
func (x HostReprovisionStateWaitingForScript) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (HostReprovisionStateWaitingForUpload) isHostReprovisionState()               {}
func (x HostReprovisionStateWaitingForUpload) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (HostReprovisionStateWaitingForFirmwareUpgrade) isHostReprovisionState()      {}
func (x HostReprovisionStateWaitingForFirmwareUpgrade) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (HostReprovisionStateResetForNewFirmware) isHostReprovisionState()            {}
func (x HostReprovisionStateResetForNewFirmware) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (HostReprovisionStateNewFirmwareReportedWait) isHostReprovisionState()        {}
func (x HostReprovisionStateNewFirmwareReportedWait) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (HostReprovisionStateFailedFirmwareUpgrade) isHostReprovisionState()          {}
func (x HostReprovisionStateFailedFirmwareUpgrade) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (HostReprovisionStateWaitingForRackFirmwareUpgrade) isHostReprovisionState()  {}
func (x HostReprovisionStateWaitingForRackFirmwareUpgrade) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (HostReprovisionStateWaitingForScoutUpgrade) isHostReprovisionState()        {}
func (x HostReprovisionStateWaitingForScoutUpgrade) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeHostReprovisionState decodes one HostReprovisionState the way Core's serde does.
func DecodeHostReprovisionState(data []byte) (HostReprovisionState, error) {
	var x HostReprovisionState
	err := Unmarshal(data, &x)
	return x, err
}

// FailureCause variants
func (FailureCauseNoError) isFailureCause()                          {}
func (x FailureCauseNoError) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (FailureCauseNVMECleanFailed) isFailureCause()                  {}
func (x FailureCauseNVMECleanFailed) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (FailureCauseDiscovery) isFailureCause()                        {}
func (x FailureCauseDiscovery) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (FailureCauseReprovisioning) isFailureCause()                   {}
func (x FailureCauseReprovisioning) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (FailureCauseMachineValidation) isFailureCause()                {}
func (x FailureCauseMachineValidation) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (FailureCauseUnhandledState) isFailureCause()                   {}
func (x FailureCauseUnhandledState) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (FailureCauseMeasurementsFailedSignatureCheck) isFailureCause() {}
func (x FailureCauseMeasurementsFailedSignatureCheck) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (FailureCauseMeasurementsRetired) isFailureCause()                           {}
func (x FailureCauseMeasurementsRetired) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (FailureCauseMeasurementsRevoked) isFailureCause()                           {}
func (x FailureCauseMeasurementsRevoked) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (FailureCauseMeasurementsCAValidationFailed) isFailureCause()                {}
func (x FailureCauseMeasurementsCAValidationFailed) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (FailureCauseMeasurementsNotReceived) isFailureCause()                       {}
func (x FailureCauseMeasurementsNotReceived) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (FailureCauseDpfProvisioning) isFailureCause()                               {}
func (x FailureCauseDpfProvisioning) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (FailureCauseSpdmAttestationFailed) isFailureCause()                         {}
func (x FailureCauseSpdmAttestationFailed) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (FailureCauseBiosSetupFailed) isFailureCause()                               {}
func (x FailureCauseBiosSetupFailed) MarshalJSON() ([]byte, error)                { return Marshal(x) }

// DecodeFailureCause decodes one FailureCause the way Core's serde does.
func DecodeFailureCause(data []byte) (FailureCause, error) {
	var x FailureCause
	err := Unmarshal(data, &x)
	return x, err
}

// FailureSource variants
func (FailureSourceNoError) isFailureSource()                        {}
func (x FailureSourceNoError) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (FailureSourceScout) isFailureSource()                          {}
func (x FailureSourceScout) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (FailureSourceStateMachine) isFailureSource()                   {}
func (x FailureSourceStateMachine) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (FailureSourceStateMachineArea) isFailureSource()               {}
func (x FailureSourceStateMachineArea) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeFailureSource decodes one FailureSource the way Core's serde does.
func DecodeFailureSource(data []byte) (FailureSource, error) {
	var x FailureSource
	err := Unmarshal(data, &x)
	return x, err
}

// BmcFirmwareUpgradeSubstate variants
func (BmcFirmwareUpgradeSubstateCheckFwVersion) isBmcFirmwareUpgradeSubstate()          {}
func (x BmcFirmwareUpgradeSubstateCheckFwVersion) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (BmcFirmwareUpgradeSubstateWaitForUpdateCompletion) isBmcFirmwareUpgradeSubstate() {}
func (x BmcFirmwareUpgradeSubstateWaitForUpdateCompletion) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (BmcFirmwareUpgradeSubstateReboot) isBmcFirmwareUpgradeSubstate()                              {}
func (x BmcFirmwareUpgradeSubstateReboot) MarshalJSON() ([]byte, error)                             { return Marshal(x) }
func (BmcFirmwareUpgradeSubstateWaitForERoTBackgroundCopyToComplete) isBmcFirmwareUpgradeSubstate() {}
func (x BmcFirmwareUpgradeSubstateWaitForERoTBackgroundCopyToComplete) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (BmcFirmwareUpgradeSubstateHostPowerCycle) isBmcFirmwareUpgradeSubstate()     {}
func (x BmcFirmwareUpgradeSubstateHostPowerCycle) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (BmcFirmwareUpgradeSubstateFailed) isBmcFirmwareUpgradeSubstate()             {}
func (x BmcFirmwareUpgradeSubstateFailed) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (BmcFirmwareUpgradeSubstateFwUpdateCompleted) isBmcFirmwareUpgradeSubstate()  {}
func (x BmcFirmwareUpgradeSubstateFwUpdateCompleted) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeBmcFirmwareUpgradeSubstate decodes one BmcFirmwareUpgradeSubstate the way Core's serde does.
func DecodeBmcFirmwareUpgradeSubstate(data []byte) (BmcFirmwareUpgradeSubstate, error) {
	var x BmcFirmwareUpgradeSubstate
	err := Unmarshal(data, &x)
	return x, err
}

// DpuDiscoveringState variants
func (DpuDiscoveringStateInitializing) isDpuDiscoveringState()              {}
func (x DpuDiscoveringStateInitializing) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (DpuDiscoveringStateConfiguring) isDpuDiscoveringState()               {}
func (x DpuDiscoveringStateConfiguring) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (DpuDiscoveringStateRebootAllDPUS) isDpuDiscoveringState()             {}
func (x DpuDiscoveringStateRebootAllDPUS) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (DpuDiscoveringStateEnableSecureBoot) isDpuDiscoveringState()          {}
func (x DpuDiscoveringStateEnableSecureBoot) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (DpuDiscoveringStateDisableSecureBoot) isDpuDiscoveringState()         {}
func (x DpuDiscoveringStateDisableSecureBoot) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DpuDiscoveringStateSetUefiHttpBoot) isDpuDiscoveringState()           {}
func (x DpuDiscoveringStateSetUefiHttpBoot) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (DpuDiscoveringStateEnableRshim) isDpuDiscoveringState()               {}
func (x DpuDiscoveringStateEnableRshim) MarshalJSON() ([]byte, error)       { return Marshal(x) }

// DecodeDpuDiscoveringState decodes one DpuDiscoveringState the way Core's serde does.
func DecodeDpuDiscoveringState(data []byte) (DpuDiscoveringState, error) {
	var x DpuDiscoveringState
	err := Unmarshal(data, &x)
	return x, err
}

// InstallDpuOsState variants
func (InstallDpuOsStateInstallingBFB) isInstallDpuOsState()                    {}
func (x InstallDpuOsStateInstallingBFB) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (InstallDpuOsStateWaitForInstallComplete) isInstallDpuOsState()           {}
func (x InstallDpuOsStateWaitForInstallComplete) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (InstallDpuOsStateCompleted) isInstallDpuOsState()                        {}
func (x InstallDpuOsStateCompleted) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (InstallDpuOsStateInstallationError) isInstallDpuOsState()                {}
func (x InstallDpuOsStateInstallationError) MarshalJSON() ([]byte, error)      { return Marshal(x) }

// DecodeInstallDpuOsState decodes one InstallDpuOsState the way Core's serde does.
func DecodeInstallDpuOsState(data []byte) (InstallDpuOsState, error) {
	var x InstallDpuOsState
	err := Unmarshal(data, &x)
	return x, err
}

// SetSecureBootState variants
func (SetSecureBootStateCheckSecureBootStatus) isSetSecureBootState()          {}
func (x SetSecureBootStateCheckSecureBootStatus) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (SetSecureBootStateDisableSecureBoot) isSetSecureBootState()              {}
func (x SetSecureBootStateDisableSecureBoot) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (SetSecureBootStateSetSecureBoot) isSetSecureBootState()                  {}
func (x SetSecureBootStateSetSecureBoot) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (SetSecureBootStateRebootDPU) isSetSecureBootState()                      {}
func (x SetSecureBootStateRebootDPU) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (SetSecureBootStateWaitCertificateUpload) isSetSecureBootState()          {}
func (x SetSecureBootStateWaitCertificateUpload) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeSetSecureBootState decodes one SetSecureBootState the way Core's serde does.
func DecodeSetSecureBootState(data []byte) (SetSecureBootState, error) {
	var x SetSecureBootState
	err := Unmarshal(data, &x)
	return x, err
}

// DpuInitState variants
func (DpuInitStateInstallDpuOs) isDpuInitState()                                   {}
func (x DpuInitStateInstallDpuOs) MarshalJSON() ([]byte, error)                    { return Marshal(x) }
func (DpuInitStateDpfStates) isDpuInitState()                                      {}
func (x DpuInitStateDpfStates) MarshalJSON() ([]byte, error)                       { return Marshal(x) }
func (DpuInitStateInit) isDpuInitState()                                           {}
func (x DpuInitStateInit) MarshalJSON() ([]byte, error)                            { return Marshal(x) }
func (DpuInitStateWaitingForPlatformPowercycle) isDpuInitState()                   {}
func (x DpuInitStateWaitingForPlatformPowercycle) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (DpuInitStateWaitingForPlatformPowerOff) isDpuInitState()                     {}
func (x DpuInitStateWaitingForPlatformPowerOff) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (DpuInitStateWaitingForPlatformConfiguration) isDpuInitState()                {}
func (x DpuInitStateWaitingForPlatformConfiguration) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DpuInitStateWaitingForUefiRestart) isDpuInitState()                          {}
func (x DpuInitStateWaitingForUefiRestart) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (DpuInitStatePollingBiosSetup) isDpuInitState()                               {}
func (x DpuInitStatePollingBiosSetup) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (DpuInitStateWaitingForNetworkConfig) isDpuInitState()                        {}
func (x DpuInitStateWaitingForNetworkConfig) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (DpuInitStateWaitingForNetworkInstall) isDpuInitState()                       {}
func (x DpuInitStateWaitingForNetworkInstall) MarshalJSON() ([]byte, error)        { return Marshal(x) }

// DecodeDpuInitState decodes one DpuInitState the way Core's serde does.
func DecodeDpuInitState(data []byte) (DpuInitState, error) {
	var x DpuInitState
	err := Unmarshal(data, &x)
	return x, err
}

// DpfState variants
func (DpfStateProvisioning) isDpfState()                       {}
func (x DpfStateProvisioning) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (DpfStateWaitingForReady) isDpfState()                    {}
func (x DpfStateWaitingForReady) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DpfStateHandleReboot) isDpfState()                       {}
func (x DpfStateHandleReboot) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (DpfStateDeviceReady) isDpfState()                        {}
func (x DpfStateDeviceReady) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (DpfStateReprovisioning) isDpfState()                     {}
func (x DpfStateReprovisioning) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (DpfStateUnknown) isDpfState()                            {}
func (x DpfStateUnknown) MarshalJSON() ([]byte, error)         { return Marshal(x) }

// DecodeDpfState decodes one DpfState the way Core's serde does.
func DecodeDpfState(data []byte) (DpfState, error) {
	var x DpfState
	err := Unmarshal(data, &x)
	return x, err
}

// PerformPowerOperation variants
func (PerformPowerOperationOff) isPerformPowerOperation()       {}
func (x PerformPowerOperationOff) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (PerformPowerOperationOn) isPerformPowerOperation()        {}
func (x PerformPowerOperationOn) MarshalJSON() ([]byte, error)  { return Marshal(x) }

// DecodePerformPowerOperation decodes one PerformPowerOperation the way Core's serde does.
func DecodePerformPowerOperation(data []byte) (PerformPowerOperation, error) {
	var x PerformPowerOperation
	err := Unmarshal(data, &x)
	return x, err
}

// MachineState variants
func (MachineStateInit) isMachineState()                                           {}
func (x MachineStateInit) MarshalJSON() ([]byte, error)                            { return Marshal(x) }
func (MachineStateEnableIpmiOverLan) isMachineState()                              {}
func (x MachineStateEnableIpmiOverLan) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (MachineStateDisableOnboardNics) isMachineState()                             {}
func (x MachineStateDisableOnboardNics) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (MachineStateWaitingForPlatformConfiguration) isMachineState()                {}
func (x MachineStateWaitingForPlatformConfiguration) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (MachineStateWaitingForBiosJob) isMachineState()                              {}
func (x MachineStateWaitingForBiosJob) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (MachineStatePollingBiosSetup) isMachineState()                               {}
func (x MachineStatePollingBiosSetup) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (MachineStateSetBootOrder) isMachineState()                                   {}
func (x MachineStateSetBootOrder) MarshalJSON() ([]byte, error)                    { return Marshal(x) }
func (MachineStateUefiSetup) isMachineState()                                      {}
func (x MachineStateUefiSetup) MarshalJSON() ([]byte, error)                       { return Marshal(x) }
func (MachineStateMeasuring) isMachineState()                                      {}
func (x MachineStateMeasuring) MarshalJSON() ([]byte, error)                       { return Marshal(x) }
func (MachineStateSpdmMeasuring) isMachineState()                                  {}
func (x MachineStateSpdmMeasuring) MarshalJSON() ([]byte, error)                   { return Marshal(x) }
func (MachineStateWaitingForDiscovery) isMachineState()                            {}
func (x MachineStateWaitingForDiscovery) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (MachineStateDiscovered) isMachineState()                                     {}
func (x MachineStateDiscovered) MarshalJSON() ([]byte, error)                      { return Marshal(x) }
func (MachineStateWaitingForLockdown) isMachineState()                             {}
func (x MachineStateWaitingForLockdown) MarshalJSON() ([]byte, error)              { return Marshal(x) }

// DecodeMachineState decodes one MachineState the way Core's serde does.
func DecodeMachineState(data []byte) (MachineState, error) {
	var x MachineState
	err := Unmarshal(data, &x)
	return x, err
}

// DisableOnboardNicsState variants
func (DisableOnboardNicsStateConfigureOnboardNics) isDisableOnboardNicsState()     {}
func (x DisableOnboardNicsStateConfigureOnboardNics) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DisableOnboardNicsStateWaitForConfigToBeApplied) isDisableOnboardNicsState() {}
func (x DisableOnboardNicsStateWaitForConfigToBeApplied) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}

// DecodeDisableOnboardNicsState decodes one DisableOnboardNicsState the way Core's serde does.
func DecodeDisableOnboardNicsState(data []byte) (DisableOnboardNicsState, error) {
	var x DisableOnboardNicsState
	err := Unmarshal(data, &x)
	return x, err
}

// UefiSetupState variants
func (UefiSetupStateUnlockHost) isUefiSetupState()                                {}
func (x UefiSetupStateUnlockHost) MarshalJSON() ([]byte, error)                   { return Marshal(x) }
func (UefiSetupStateSetUefiPassword) isUefiSetupState()                           {}
func (x UefiSetupStateSetUefiPassword) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (UefiSetupStateWaitForPasswordJobScheduled) isUefiSetupState()               {}
func (x UefiSetupStateWaitForPasswordJobScheduled) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (UefiSetupStatePowercycleHost) isUefiSetupState()                            {}
func (x UefiSetupStatePowercycleHost) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (UefiSetupStateWaitForPasswordJobCompletion) isUefiSetupState()              {}
func (x UefiSetupStateWaitForPasswordJobCompletion) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (UefiSetupStateLockdownHost) isUefiSetupState()                              {}
func (x UefiSetupStateLockdownHost) MarshalJSON() ([]byte, error)                 { return Marshal(x) }

// DecodeUefiSetupState decodes one UefiSetupState the way Core's serde does.
func DecodeUefiSetupState(data []byte) (UefiSetupState, error) {
	var x UefiSetupState
	err := Unmarshal(data, &x)
	return x, err
}

// BiosConfigState variants
func (BiosConfigStateWaitForBiosJobScheduled) isBiosConfigState()              {}
func (x BiosConfigStateWaitForBiosJobScheduled) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (BiosConfigStateRebootHost) isBiosConfigState()                           {}
func (x BiosConfigStateRebootHost) MarshalJSON() ([]byte, error)               { return Marshal(x) }
func (BiosConfigStateWaitForBiosJobCompletion) isBiosConfigState()             {}
func (x BiosConfigStateWaitForBiosJobCompletion) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (BiosConfigStateHandleBiosJobFailure) isBiosConfigState()                 {}
func (x BiosConfigStateHandleBiosJobFailure) MarshalJSON() ([]byte, error)     { return Marshal(x) }

// DecodeBiosConfigState decodes one BiosConfigState the way Core's serde does.
func DecodeBiosConfigState(data []byte) (BiosConfigState, error) {
	var x BiosConfigState
	err := Unmarshal(data, &x)
	return x, err
}

// SetBootOrderState variants
func (SetBootOrderStateSetBootOrder) isSetBootOrderState()                 {}
func (x SetBootOrderStateSetBootOrder) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (SetBootOrderStateWaitForHttpBootDeviceApplied) isSetBootOrderState() {}
func (x SetBootOrderStateWaitForHttpBootDeviceApplied) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (SetBootOrderStateWaitForSetBootOrderJobScheduled) isSetBootOrderState() {}
func (x SetBootOrderStateWaitForSetBootOrderJobScheduled) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (SetBootOrderStateRebootHost) isSetBootOrderState()                       {}
func (x SetBootOrderStateRebootHost) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (SetBootOrderStateWaitForSetBootOrderJobCompletion) isSetBootOrderState() {}
func (x SetBootOrderStateWaitForSetBootOrderJobCompletion) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (SetBootOrderStateHandleJobFailure) isSetBootOrderState()           {}
func (x SetBootOrderStateHandleJobFailure) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (SetBootOrderStateCheckBootOrder) isSetBootOrderState()             {}
func (x SetBootOrderStateCheckBootOrder) MarshalJSON() ([]byte, error)   { return Marshal(x) }

// DecodeSetBootOrderState decodes one SetBootOrderState the way Core's serde does.
func DecodeSetBootOrderState(data []byte) (SetBootOrderState, error) {
	var x SetBootOrderState
	err := Unmarshal(data, &x)
	return x, err
}

// SecureEraseBossState variants
func (SecureEraseBossStateUnlockHost) isSecureEraseBossState()                  {}
func (x SecureEraseBossStateUnlockHost) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (SecureEraseBossStateSecureEraseBoss) isSecureEraseBossState()             {}
func (x SecureEraseBossStateSecureEraseBoss) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (SecureEraseBossStateWaitForJobCompletion) isSecureEraseBossState()        {}
func (x SecureEraseBossStateWaitForJobCompletion) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (SecureEraseBossStateHandleJobFailure) isSecureEraseBossState()            {}
func (x SecureEraseBossStateHandleJobFailure) MarshalJSON() ([]byte, error)     { return Marshal(x) }

// DecodeSecureEraseBossState decodes one SecureEraseBossState the way Core's serde does.
func DecodeSecureEraseBossState(data []byte) (SecureEraseBossState, error) {
	var x SecureEraseBossState
	err := Unmarshal(data, &x)
	return x, err
}

// CreateBossVolumeState variants
func (CreateBossVolumeStateCreateBossVolume) isCreateBossVolumeState()           {}
func (x CreateBossVolumeStateCreateBossVolume) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (CreateBossVolumeStateWaitForJobScheduled) isCreateBossVolumeState()        {}
func (x CreateBossVolumeStateWaitForJobScheduled) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (CreateBossVolumeStateRebootHost) isCreateBossVolumeState()                 {}
func (x CreateBossVolumeStateRebootHost) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (CreateBossVolumeStateWaitForJobCompletion) isCreateBossVolumeState()       {}
func (x CreateBossVolumeStateWaitForJobCompletion) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (CreateBossVolumeStateHandleJobFailure) isCreateBossVolumeState()           {}
func (x CreateBossVolumeStateHandleJobFailure) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (CreateBossVolumeStateLockHost) isCreateBossVolumeState()                   {}
func (x CreateBossVolumeStateLockHost) MarshalJSON() ([]byte, error)             { return Marshal(x) }

// DecodeCreateBossVolumeState decodes one CreateBossVolumeState the way Core's serde does.
func DecodeCreateBossVolumeState(data []byte) (CreateBossVolumeState, error) {
	var x CreateBossVolumeState
	err := Unmarshal(data, &x)
	return x, err
}

// CleanupState variants
func (CleanupStateInit) isCleanupState()                                  {}
func (x CleanupStateInit) MarshalJSON() ([]byte, error)                   { return Marshal(x) }
func (CleanupStateSecureEraseBoss) isCleanupState()                       {}
func (x CleanupStateSecureEraseBoss) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (CleanupStateHostCleanup) isCleanupState()                           {}
func (x CleanupStateHostCleanup) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (CleanupStateCreateBossVolume) isCleanupState()                      {}
func (x CleanupStateCreateBossVolume) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (CleanupStateDisableBIOSBMCLockdown) isCleanupState()                {}
func (x CleanupStateDisableBIOSBMCLockdown) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeCleanupState decodes one CleanupState the way Core's serde does.
func DecodeCleanupState(data []byte) (CleanupState, error) {
	var x CleanupState
	err := Unmarshal(data, &x)
	return x, err
}

// InstanceState variants
func (InstanceStateInit) isInstanceState()                              {}
func (x InstanceStateInit) MarshalJSON() ([]byte, error)                { return Marshal(x) }
func (InstanceStateWaitingForNetworkSegmentToBeReady) isInstanceState() {}
func (x InstanceStateWaitingForNetworkSegmentToBeReady) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (InstanceStateWaitingForNetworkConfig) isInstanceState()               {}
func (x InstanceStateWaitingForNetworkConfig) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (InstanceStateWaitingForStorageConfig) isInstanceState()               {}
func (x InstanceStateWaitingForStorageConfig) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (InstanceStateDpaProvisioning) isInstanceState()                       {}
func (x InstanceStateDpaProvisioning) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (InstanceStateWaitingForDpaToBeReady) isInstanceState()                {}
func (x InstanceStateWaitingForDpaToBeReady) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (InstanceStateWaitingForExtensionServicesConfig) isInstanceState()     {}
func (x InstanceStateWaitingForExtensionServicesConfig) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (InstanceStateWaitingForRebootToReady) isInstanceState()                 {}
func (x InstanceStateWaitingForRebootToReady) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (InstanceStateReady) isInstanceState()                                   {}
func (x InstanceStateReady) MarshalJSON() ([]byte, error)                     { return Marshal(x) }
func (InstanceStateHostPlatformConfiguration) isInstanceState()               {}
func (x InstanceStateHostPlatformConfiguration) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (InstanceStateWaitingForDpusToUp) isInstanceState()                      {}
func (x InstanceStateWaitingForDpusToUp) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (InstanceStateBootingWithDiscoveryImage) isInstanceState()               {}
func (x InstanceStateBootingWithDiscoveryImage) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (InstanceStateSwitchToAdminNetwork) isInstanceState()                    {}
func (x InstanceStateSwitchToAdminNetwork) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (InstanceStateWaitingForNetworkReconfig) isInstanceState()               {}
func (x InstanceStateWaitingForNetworkReconfig) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (InstanceStateDPUReprovision) isInstanceState()                          {}
func (x InstanceStateDPUReprovision) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (InstanceStateFailed) isInstanceState()                                  {}
func (x InstanceStateFailed) MarshalJSON() ([]byte, error)                    { return Marshal(x) }
func (InstanceStateHostReprovision) isInstanceState()                         {}
func (x InstanceStateHostReprovision) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (InstanceStateNetworkConfigUpdate) isInstanceState()                     {}
func (x InstanceStateNetworkConfigUpdate) MarshalJSON() ([]byte, error)       { return Marshal(x) }

// DecodeInstanceState decodes one InstanceState the way Core's serde does.
func DecodeInstanceState(data []byte) (InstanceState, error) {
	var x InstanceState
	err := Unmarshal(data, &x)
	return x, err
}

// HostPlatformConfigurationState variants
func (HostPlatformConfigurationStatePowerCycle) isHostPlatformConfigurationState()      {}
func (x HostPlatformConfigurationStatePowerCycle) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (HostPlatformConfigurationStateUnlockHost) isHostPlatformConfigurationState()      {}
func (x HostPlatformConfigurationStateUnlockHost) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (HostPlatformConfigurationStateCheckHostConfig) isHostPlatformConfigurationState() {}
func (x HostPlatformConfigurationStateCheckHostConfig) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (HostPlatformConfigurationStateConfigureBios) isHostPlatformConfigurationState()     {}
func (x HostPlatformConfigurationStateConfigureBios) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (HostPlatformConfigurationStateWaitingForBiosJob) isHostPlatformConfigurationState() {}
func (x HostPlatformConfigurationStateWaitingForBiosJob) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (HostPlatformConfigurationStatePollingBiosSetup) isHostPlatformConfigurationState() {}
func (x HostPlatformConfigurationStatePollingBiosSetup) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (HostPlatformConfigurationStateSetBootOrder) isHostPlatformConfigurationState()    {}
func (x HostPlatformConfigurationStateSetBootOrder) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (HostPlatformConfigurationStateLockHost) isHostPlatformConfigurationState()        {}
func (x HostPlatformConfigurationStateLockHost) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (HostPlatformConfigurationStateFactoryResetBmc) isHostPlatformConfigurationState() {}
func (x HostPlatformConfigurationStateFactoryResetBmc) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}

// DecodeHostPlatformConfigurationState decodes one HostPlatformConfigurationState the way Core's serde does.
func DecodeHostPlatformConfigurationState(data []byte) (HostPlatformConfigurationState, error) {
	var x HostPlatformConfigurationState
	err := Unmarshal(data, &x)
	return x, err
}

// UnlockHostState variants
func (UnlockHostStateDisableLockdown) isUnlockHostState()             {}
func (x UnlockHostStateDisableLockdown) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (UnlockHostStateRebootHost) isUnlockHostState()                  {}
func (x UnlockHostStateRebootHost) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (UnlockHostStateWaitForUefiBoot) isUnlockHostState()             {}
func (x UnlockHostStateWaitForUefiBoot) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeUnlockHostState decodes one UnlockHostState the way Core's serde does.
func DecodeUnlockHostState(data []byte) (UnlockHostState, error) {
	var x UnlockHostState
	err := Unmarshal(data, &x)
	return x, err
}

// FactoryResetBmcState variants
func (FactoryResetBmcStateCheckPreconditions) isFactoryResetBmcState()         {}
func (x FactoryResetBmcStateCheckPreconditions) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (FactoryResetBmcStateSuppressExploration) isFactoryResetBmcState()        {}
func (x FactoryResetBmcStateSuppressExploration) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (FactoryResetBmcStateResetToDefaults) isFactoryResetBmcState()            {}
func (x FactoryResetBmcStateResetToDefaults) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (FactoryResetBmcStateWaitForBmc) isFactoryResetBmcState()                 {}
func (x FactoryResetBmcStateWaitForBmc) MarshalJSON() ([]byte, error)          { return Marshal(x) }
func (FactoryResetBmcStateRestoreCredentials) isFactoryResetBmcState()         {}
func (x FactoryResetBmcStateRestoreCredentials) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (FactoryResetBmcStateRemoveSuppression) isFactoryResetBmcState()          {}
func (x FactoryResetBmcStateRemoveSuppression) MarshalJSON() ([]byte, error)   { return Marshal(x) }

// DecodeFactoryResetBmcState decodes one FactoryResetBmcState the way Core's serde does.
func DecodeFactoryResetBmcState(data []byte) (FactoryResetBmcState, error) {
	var x FactoryResetBmcState
	err := Unmarshal(data, &x)
	return x, err
}

// MachineMaintenanceOperation variants
func (MachineMaintenanceOperationPowerOn) isMachineMaintenanceOperation()      {}
func (x MachineMaintenanceOperationPowerOn) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (MachineMaintenanceOperationPowerOff) isMachineMaintenanceOperation()     {}
func (x MachineMaintenanceOperationPowerOff) MarshalJSON() ([]byte, error)     { return Marshal(x) }
func (MachineMaintenanceOperationReset) isMachineMaintenanceOperation()        {}
func (x MachineMaintenanceOperationReset) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (MachineMaintenanceOperationReboot) isMachineMaintenanceOperation()       {}
func (x MachineMaintenanceOperationReboot) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (MachineMaintenanceOperationAcPowercycle) isMachineMaintenanceOperation() {}
func (x MachineMaintenanceOperationAcPowercycle) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (MachineMaintenanceOperationChassisReset) isMachineMaintenanceOperation() {}
func (x MachineMaintenanceOperationChassisReset) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeMachineMaintenanceOperation decodes one MachineMaintenanceOperation the way Core's serde does.
func DecodeMachineMaintenanceOperation(data []byte) (MachineMaintenanceOperation, error) {
	var x MachineMaintenanceOperation
	err := Unmarshal(data, &x)
	return x, err
}

// AcPowercycleState variants
func (AcPowercycleStatePowerCycle) isAcPowercycleState()                   {}
func (x AcPowercycleStatePowerCycle) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (AcPowercycleStateDisableOnboardNics) isAcPowercycleState()           {}
func (x AcPowercycleStateDisableOnboardNics) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeAcPowercycleState decodes one AcPowercycleState the way Core's serde does.
func DecodeAcPowercycleState(data []byte) (AcPowercycleState, error) {
	var x AcPowercycleState
	err := Unmarshal(data, &x)
	return x, err
}

// BomValidating variants
func (BomValidatingMatchingSku) isBomValidating()                           {}
func (x BomValidatingMatchingSku) MarshalJSON() ([]byte, error)             { return Marshal(x) }
func (BomValidatingUpdatingInventory) isBomValidating()                     {}
func (x BomValidatingUpdatingInventory) MarshalJSON() ([]byte, error)       { return Marshal(x) }
func (BomValidatingVerifyingSku) isBomValidating()                          {}
func (x BomValidatingVerifyingSku) MarshalJSON() ([]byte, error)            { return Marshal(x) }
func (BomValidatingSkuVerificationFailed) isBomValidating()                 {}
func (x BomValidatingSkuVerificationFailed) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (BomValidatingWaitingForSkuAssignment) isBomValidating()               {}
func (x BomValidatingWaitingForSkuAssignment) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (BomValidatingSkuMissing) isBomValidating()                            {}
func (x BomValidatingSkuMissing) MarshalJSON() ([]byte, error)              { return Marshal(x) }

// DecodeBomValidating decodes one BomValidating the way Core's serde does.
func DecodeBomValidating(data []byte) (BomValidating, error) {
	var x BomValidating
	err := Unmarshal(data, &x)
	return x, err
}

// MachineBootInterfaceTarget variants
func (MachineBootInterfaceTargetPair) isMachineBootInterfaceTarget()     {}
func (x MachineBootInterfaceTargetPair) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (MachineBootInterfaceTargetMacOnly) isMachineBootInterfaceTarget()  {}
func (x MachineBootInterfaceTargetMacOnly) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeMachineBootInterfaceTarget decodes one MachineBootInterfaceTarget the way Core's serde does.
func DecodeMachineBootInterfaceTarget(data []byte) (MachineBootInterfaceTarget, error) {
	var x MachineBootInterfaceTarget
	err := Unmarshal(data, &x)
	return x, err
}

// DpfBmcRotationPhase variants
func (DpfBmcRotationPhaseSuppressExploration) isDpfBmcRotationPhase()         {}
func (x DpfBmcRotationPhaseSuppressExploration) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DpfBmcRotationPhaseAwaitExplorationSuppression) isDpfBmcRotationPhase() {}
func (x DpfBmcRotationPhaseAwaitExplorationSuppression) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DpfBmcRotationPhaseRotateHost) isDpfBmcRotationPhase()                {}
func (x DpfBmcRotationPhaseRotateHost) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (DpfBmcRotationPhaseRotateDpus) isDpfBmcRotationPhase()                {}
func (x DpfBmcRotationPhaseRotateDpus) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (DpfBmcRotationPhaseResumeExploration) isDpfBmcRotationPhase()         {}
func (x DpfBmcRotationPhaseResumeExploration) MarshalJSON() ([]byte, error) { return Marshal(x) }

// DecodeDpfBmcRotationPhase decodes one DpfBmcRotationPhase the way Core's serde does.
func DecodeDpfBmcRotationPhase(data []byte) (DpfBmcRotationPhase, error) {
	var x DpfBmcRotationPhase
	err := Unmarshal(data, &x)
	return x, err
}

// DpfDpuBmcRotationStep variants
func (DpfDpuBmcRotationStepSaveRecoveryCredentials) isDpfDpuBmcRotationStep() {}
func (x DpfDpuBmcRotationStepSaveRecoveryCredentials) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}
func (DpfDpuBmcRotationStepEnsureTargetSecret) isDpfDpuBmcRotationStep()         {}
func (x DpfDpuBmcRotationStepEnsureTargetSecret) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (DpfDpuBmcRotationStepUpdateReference) isDpfDpuBmcRotationStep()            {}
func (x DpfDpuBmcRotationStepUpdateReference) MarshalJSON() ([]byte, error)      { return Marshal(x) }
func (DpfDpuBmcRotationStepAwaitAdoption) isDpfDpuBmcRotationStep()              {}
func (x DpfDpuBmcRotationStepAwaitAdoption) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (DpfDpuBmcRotationStepRecover) isDpfDpuBmcRotationStep()                    {}
func (x DpfDpuBmcRotationStepRecover) MarshalJSON() ([]byte, error)              { return Marshal(x) }
func (DpfDpuBmcRotationStepReconcileCredential) isDpfDpuBmcRotationStep()        {}
func (x DpfDpuBmcRotationStepReconcileCredential) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (DpfDpuBmcRotationStepInvalidateSessions) isDpfDpuBmcRotationStep()         {}
func (x DpfDpuBmcRotationStepInvalidateSessions) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (DpfDpuBmcRotationStepRecordVersion) isDpfDpuBmcRotationStep()              {}
func (x DpfDpuBmcRotationStepRecordVersion) MarshalJSON() ([]byte, error)        { return Marshal(x) }
func (DpfDpuBmcRotationStepDeletePreviousSecret) isDpfDpuBmcRotationStep()       {}
func (x DpfDpuBmcRotationStepDeletePreviousSecret) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (DpfDpuBmcRotationStepForgetRecoveryCredentials) isDpfDpuBmcRotationStep()  {}
func (x DpfDpuBmcRotationStepForgetRecoveryCredentials) MarshalJSON() ([]byte, error) {
	return Marshal(x)
}

// DecodeDpfDpuBmcRotationStep decodes one DpfDpuBmcRotationStep the way Core's serde does.
func DecodeDpfDpuBmcRotationStep(data []byte) (DpfDpuBmcRotationStep, error) {
	var x DpfDpuBmcRotationStep
	err := Unmarshal(data, &x)
	return x, err
}

// NicFirmwarePhase variants
func (NicFirmwarePhaseObservingSupervisor) isNicFirmwarePhase()            {}
func (x NicFirmwarePhaseObservingSupervisor) MarshalJSON() ([]byte, error) { return Marshal(x) }
func (NicFirmwarePhaseUnlocking) isNicFirmwarePhase()                      {}
func (x NicFirmwarePhaseUnlocking) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (NicFirmwarePhaseUpdatingFirmware) isNicFirmwarePhase()               {}
func (x NicFirmwarePhaseUpdatingFirmware) MarshalJSON() ([]byte, error)    { return Marshal(x) }
func (NicFirmwarePhaseRebooting) isNicFirmwarePhase()                      {}
func (x NicFirmwarePhaseRebooting) MarshalJSON() ([]byte, error)           { return Marshal(x) }
func (NicFirmwarePhaseReobserving) isNicFirmwarePhase()                    {}
func (x NicFirmwarePhaseReobserving) MarshalJSON() ([]byte, error)         { return Marshal(x) }
func (NicFirmwarePhaseRestoringLockdown) isNicFirmwarePhase()              {}
func (x NicFirmwarePhaseRestoringLockdown) MarshalJSON() ([]byte, error)   { return Marshal(x) }
func (NicFirmwarePhaseFailed) isNicFirmwarePhase()                         {}
func (x NicFirmwarePhaseFailed) MarshalJSON() ([]byte, error)              { return Marshal(x) }

// DecodeNicFirmwarePhase decodes one NicFirmwarePhase the way Core's serde does.
func DecodeNicFirmwarePhase(data []byte) (NicFirmwarePhase, error) {
	var x NicFirmwarePhase
	err := Unmarshal(data, &x)
	return x, err
}

func (x ResetState) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *ResetState) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x ReadyBootLockdownStage) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *ReadyBootLockdownStage) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x MeasuringState) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *MeasuringState) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x NetworkConfigUpdateState) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *NetworkConfigUpdateState) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x InitialResetPhase) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *InitialResetPhase) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x PowerDrainState) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *PowerDrainState) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x StateMachineArea) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *StateMachineArea) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x CleanupContext) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *CleanupContext) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x LockdownState) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *LockdownState) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x LockdownMode) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *LockdownMode) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x MachineValidationContext) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *MachineValidationContext) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x PowerState) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *PowerState) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x DpfBmcRecoveryStep) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *DpfBmcRecoveryStep) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x DpuDiscoveringStates) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *DpuDiscoveringStates) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x DpuInitStates) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *DpuInitStates) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x DpuReprovisionStates) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *DpuReprovisionStates) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x ReadyBootLockdownRecovery) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *ReadyBootLockdownRecovery) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x ScoutUpgradeResult) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *ScoutUpgradeResult) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x FailureDetails) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *FailureDetails) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x LockdownInfo) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *LockdownInfo) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x UefiSetupInfo) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *UefiSetupInfo) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x BiosConfigInfo) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *BiosConfigInfo) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x SetBootOrderInfo) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *SetBootOrderInfo) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x SecureEraseBossContext) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *SecureEraseBossContext) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x CreateBossVolumeContext) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *CreateBossVolumeContext) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x RetryInfo) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *RetryInfo) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x MachineMaintenanceRequest) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *MachineMaintenanceRequest) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x ReprovisionRequest) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *ReprovisionRequest) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x HostReprovisionRequest) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *HostReprovisionRequest) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x ResetRequest) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *ResetRequest) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x UpgradeDecision) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *UpgradeDecision) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x BomValidatingContext) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *BomValidatingContext) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x MachineBootInterface) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *MachineBootInterface) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x DpfBmcRotation) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *DpfBmcRotation) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }

func (x DpfDpuBmcRotation) MarshalJSON() ([]byte, error)  { return Marshal(x) }
func (x *DpfDpuBmcRotation) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }
