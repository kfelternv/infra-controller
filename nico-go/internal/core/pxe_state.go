package core

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ManagedHostState as GetPxeInstructions reads it
// (crates/api-model/src/machine/mod.rs:1597): the serde tag that selects the
// script, the per-DPU sub-states, and `Display for ManagedHostState` (:3374),
// which the exit and error scripts print.
//
// Many sub-states print through Rust's derived Debug. Unit variants and the
// struct variants listed in this file are ported. For every other variant
// display() returns Unimplemented naming the state instead of guessing the
// Debug text.

// stateVariant is one enum variant: its serde name (the Rust name lowercased)
// and whether it carries no fields, so that Debug prints the bare name.
type stateVariant struct {
	name string
	unit bool
}

func (v stateVariant) tag() string { return strings.ToLower(v.name) }

func unitVariants(names ...string) []stateVariant {
	out := make([]stateVariant, len(names))
	for i, n := range names {
		out[i] = stateVariant{n, true}
	}
	return out
}

// Variant lists in declaration order; the derived Ord of the per-DPU states
// compares the variant index first.
var (
	managedHostStateTags = []string{
		"dpudiscoveringstate", "dpuinit", "hostinit", "validation", "ready", "decommissioning", "reset",
		"bootconfiguring", "maintenance", "nicfirmwareupdating", "assigned", "waitingforcleanup",
		"forcedeletion", "created", "configureastra", "failed", "dpureprovision", "hostreprovision",
		"rotatingbmc", "rotatinghostuefi", "rotatingdpuuefi", "rotatingniclockdown", "measuring",
		"postassignedmeasuring", "preassignedmeasuring", "startassignmentcycle", "bomvalidating",
	}

	dpuDiscoveringVariants = []stateVariant{
		{"Initializing", true}, {"Configuring", true}, {"RebootAllDPUS", true}, {"EnableSecureBoot", false},
		{"DisableSecureBoot", false}, {"SetUefiHttpBoot", true}, {"EnableRshim", true},
	}
	dpuInitVariants = []stateVariant{
		{"InstallDpuOs", false}, {"DpfStates", false}, {"Init", true}, {"WaitingForPlatformPowercycle", false},
		{"WaitingForPlatformPowerOff", true}, {"WaitingForPlatformConfiguration", true}, {"WaitingForUefiRestart", true},
		{"PollingBiosSetup", true}, {"WaitingForNetworkConfig", true}, {"WaitingForNetworkInstall", true},
	}
	reprovisionVariants = []stateVariant{
		{"BmcFirmwareUpgrade", false}, {"FirmwareUpgrade", true}, {"DpfStates", false}, {"InstallDpuOs", false},
		{"WaitingForNetworkInstall", true}, {"PoweringOffHost", true}, {"PowerDown", true}, {"BufferTime", true},
		{"VerifyFirmareVersions", true}, {"WaitingForNetworkConfig", true}, {"PrepareHostBootRepair", true},
		{"UnlockHostForBootRepair", false}, {"CheckHostBootConfig", true}, {"CheckHostBootConfigAfterHostReboot", true},
		{"ConfigureHostBoot", false}, {"WaitingForHostBiosJob", false}, {"PollingHostBiosSetup", false},
		{"SetHostBootOrder", false}, {"LockHostAfterBootRepair", true}, {"RebootHostBmc", true}, {"RebootHost", true},
		{"NotUnderReprovision", true},
	}
	machineStateVariants = []stateVariant{
		{"Init", true}, {"EnableIpmiOverLan", true}, {"DisableOnboardNics", false},
		{"WaitingForPlatformConfiguration", false}, {"WaitingForBiosJob", false}, {"PollingBiosSetup", false},
		{"SetBootOrder", false}, {"UefiSetup", false}, {"Measuring", false}, {"SpdmMeasuring", false},
		{"WaitingForDiscovery", true}, {"Discovered", false}, {"WaitingForLockdown", false},
	}
	instanceStateVariants = []stateVariant{
		{"Init", true}, {"WaitingForNetworkSegmentToBeReady", true}, {"WaitingForNetworkConfig", true},
		{"WaitingForStorageConfig", true}, {"DpaProvisioning", true}, {"WaitingForDpaToBeReady", true},
		{"WaitingForExtensionServicesConfig", true}, {"WaitingForRebootToReady", true}, {"Ready", true},
		{"HostPlatformConfiguration", false}, {"WaitingForDpusToUp", true}, {"BootingWithDiscoveryImage", false},
		{"SwitchToAdminNetwork", true}, {"WaitingForNetworkReconfig", true}, {"DPUReprovision", false},
		{"Failed", false}, {"HostReprovision", false}, {"NetworkConfigUpdate", false},
	}
	cleanupStateVariants = []stateVariant{
		{"Init", true}, {"SecureEraseBoss", false}, {"HostCleanup", false}, {"CreateBossVolume", false},
		{"DisableBIOSBMCLockdown", true},
	}
	// `Display for DecommissioningState` (:3347) prints the bare name for
	// every variant but DeconfiguringHost.
	decommissioningVariants = []stateVariant{
		{"SuppressingSiteExplorer", true}, {"DeconfiguringHost", false}, {"DeconfiguringDpus", true},
		{"SuppressingOobDhcp", true}, {"PowerCyclingHost", true}, {"PoweringOnHost", true},
		{"WaitingForOobDhcpAcknowledgement", true}, {"SuppressingBmcDhcp", true}, {"FactoryResettingBmcs", true},
		{"WaitingForBmcDhcpAcknowledgement", true}, {"DeletingManagedCredentials", true}, {"Decommissioned", true},
	}
	// `Display for ReadyBootConfigState` (:3329) prints the bare name.
	readyBootConfigVariants = unitVariants("Prepare", "UnlockHost", "CheckHostConfig", "ConfigureBios",
		"WaitingForBiosJob", "PollingBiosSetup", "SetBootOrder", "LockHost", "RestoreFullLockdown", "Failed")
	// `Display for NicFirmwarePhase` (nic_firmware.rs:686) prints the bare
	// name. The enum has no serde rename.
	nicFirmwarePhaseNames = []string{"ObservingSupervisor", "Unlocking", "UpdatingFirmware", "Rebooting",
		"Reobserving", "RestoringLockdown", "Failed"}
	hostReprovisionVariants = []stateVariant{
		{"CheckingFirmware", true}, {"CheckingFirmwareRepeat", true}, {"CheckingFirmwareV2", false},
		{"CheckingFirmwareRepeatV2", false}, {"InitialReset", false}, {"WaitingForManualUpgrade", false},
		{"WaitingForScript", false}, {"WaitingForUpload", false}, {"WaitingForFirmwareUpgrade", false},
		{"ResetForNewFirmware", false}, {"NewFirmwareReportedWait", false}, {"FailedFirmwareUpgrade", false},
		{"WaitingForRackFirmwareUpgrade", true}, {"WaitingForScoutUpgrade", false},
	}
	measuringVariants      = unitVariants("WaitingForMeasurements", "PendingBundle")
	resetStateVariants     = unitVariants("DeletingInstance", "DeletingCrs", "DeletingBmcCredentialSecrets")
	configureAstraVariants = unitVariants("EnableNics", "WaitingForPowercycle")
	uefiSetupStateVariants = unitVariants("UnlockHost", "SetUefiPassword", "WaitForPasswordJobScheduled",
		"PowercycleHost", "WaitForPasswordJobCompletion", "LockdownHost")
	// `Display for FailureCause` (:3270); UnhandledState prints UnknownState.
	failureCauseVariants = unitVariants("NoError", "NVMECleanFailed", "Discovery", "Reprovisioning",
		"MachineValidation", "UnhandledState", "MeasurementsFailedSignatureCheck", "MeasurementsRetired",
		"MeasurementsRevoked", "MeasurementsCAValidationFailed", "MeasurementsNotReceived", "DpfProvisioning",
		"SpdmAttestationFailed", "BiosSetupFailed")
)

// subState is one decoded enum value: its variant and the variant's fields.
type subState struct {
	index  int
	v      stateVariant
	fields map[string]json.RawMessage
}

func findVariant(enum string, variants []stateVariant, tag string) (int, error) {
	for i, v := range variants {
		if v.tag() == tag {
			return i, nil
		}
	}
	return 0, fmt.Errorf("unknown variant `%s` of %s", tag, enum)
}

// decodeTagged decodes an internally tagged enum (`#[serde(tag = "...")]`).
func decodeTagged(enum, tagKey string, variants []stateVariant, raw json.RawMessage) (*subState, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("invalid %s: expected an object", enum)
	}
	var tag string
	if t, ok := fields[tagKey]; !ok {
		return nil, fmt.Errorf("invalid %s: missing field `%s`", enum, tagKey)
	} else if err := json.Unmarshal(t, &tag); err != nil {
		return nil, fmt.Errorf("invalid %s: `%s` is not a string", enum, tagKey)
	}
	i, err := findVariant(enum, variants, tag)
	if err != nil {
		return nil, err
	}
	delete(fields, tagKey)
	return &subState{i, variants[i], fields}, nil
}

// decodeExternal decodes an externally tagged enum: a string for a unit
// variant, a single-key object otherwise.
func decodeExternal(enum string, variants []stateVariant, raw json.RawMessage) (*subState, error) {
	var tag string
	if json.Unmarshal(raw, &tag) == nil {
		i, err := findVariant(enum, variants, tag)
		if err != nil {
			return nil, err
		}
		return &subState{i, variants[i], nil}, nil
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper) != 1 {
		return nil, fmt.Errorf("invalid %s: expected a string or a single-key object", enum)
	}
	for tag, body := range wrapper {
		i, err := findVariant(enum, variants, tag)
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(body, &fields)
		return &subState{i, variants[i], fields}, nil
	}
	panic("unreachable")
}

// managedHostState is a decoded ManagedHostState.
type managedHostState struct {
	tag    string
	fields map[string]json.RawMessage

	// dpuStates is `dpu_states.states` of DpuDiscoveringState, DPUInit,
	// DPUReprovision and Assigned{DPUReprovision}, keyed by DPU machine id.
	dpuStates map[string]*subState
	// instance is `instance_state` of Assigned.
	instance *subState
}

func decodeDpuStates(enum string, raw json.RawMessage, decode func(json.RawMessage) (*subState, error)) (map[string]*subState, error) {
	var wrapper struct {
		States map[string]json.RawMessage `json:"states"`
	}
	if raw == nil {
		return nil, fmt.Errorf("missing field `dpu_states`")
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || wrapper.States == nil {
		return nil, fmt.Errorf("invalid dpu_states of %s", enum)
	}
	out := make(map[string]*subState, len(wrapper.States))
	for id, state := range wrapper.States {
		s, err := decode(state)
		if err != nil {
			return nil, err
		}
		out[id] = s
	}
	return out, nil
}

func decodeReprovisionStates(raw json.RawMessage) (map[string]*subState, error) {
	return decodeDpuStates("DpuReprovisionStates", raw, func(r json.RawMessage) (*subState, error) {
		return decodeExternal("ReprovisionState", reprovisionVariants, r)
	})
}

// decodeManagedHostState decodes machines.controller_state as far as the PXE
// path reads it. Core decodes every field of every variant; a field this
// function does not read is not validated here.
func decodeManagedHostState(raw []byte) (*managedHostState, error) {
	st := &managedHostState{}
	if err := json.Unmarshal(raw, &st.fields); err != nil || st.fields == nil {
		return nil, fmt.Errorf("invalid ManagedHostState: expected an object")
	}
	if t, ok := st.fields["state"]; !ok {
		return nil, fmt.Errorf("missing field `state`")
	} else if err := json.Unmarshal(t, &st.tag); err != nil {
		return nil, fmt.Errorf("invalid ManagedHostState: `state` is not a string")
	}
	if !contains(managedHostStateTags, st.tag) {
		return nil, fmt.Errorf("unknown variant `%s` of ManagedHostState", st.tag)
	}
	var err error
	switch st.tag {
	case "dpudiscoveringstate":
		st.dpuStates, err = decodeDpuStates("DpuDiscoveringStates", st.fields["dpu_states"], func(r json.RawMessage) (*subState, error) {
			return decodeTagged("DpuDiscoveringState", "dpudiscoverystate", dpuDiscoveringVariants, r)
		})
	case "dpuinit":
		st.dpuStates, err = decodeDpuStates("DpuInitStates", st.fields["dpu_states"], func(r json.RawMessage) (*subState, error) {
			return decodeTagged("DpuInitState", "dpustate", dpuInitVariants, r)
		})
	case "dpureprovision":
		st.dpuStates, err = decodeReprovisionStates(st.fields["dpu_states"])
	case "assigned":
		raw, ok := st.fields["instance_state"]
		if !ok {
			return nil, fmt.Errorf("missing field `instance_state`")
		}
		if st.instance, err = decodeTagged("InstanceState", "state", instanceStateVariants, raw); err != nil {
			return nil, err
		}
		if st.instance.v.name == "DPUReprovision" {
			st.dpuStates, err = decodeReprovisionStates(st.instance.fields["dpu_states"])
		}
	}
	if err != nil {
		return nil, err
	}
	return st, nil
}

// reprovisionState is as_reprovision_state (:2164): the DPU's ReprovisionState
// when the host is in DPUReprovision or Assigned{DPUReprovision}.
func (st *managedHostState) reprovisionState(dpuID string) *subState {
	if st.tag == "dpureprovision" || (st.tag == "assigned" && st.instance.v.name == "DPUReprovision") {
		return st.dpuStates[dpuID]
	}
	return nil
}

func (st *managedHostState) field(name string) (json.RawMessage, error) {
	raw, ok := st.fields[name]
	if !ok {
		return nil, internalf("machine state %q has no field %q", st.tag, name)
	}
	return raw, nil
}

func stateDecodeErr(err error) error {
	return internalf("machine state cannot be decoded: %v", err)
}

// debugName is the derived Debug of a value whose variant is a unit variant.
func debugName(enum string, s *subState) (string, error) {
	if enum == "DpuInitState" {
		if text, ok, err := debugDpuInitState(s); ok || err != nil {
			return text, err
		}
	}
	if !s.v.unit {
		return "", unimplemented("GetPxeInstructions: Rust Debug text of %s::%s is not ported", enum, s.v.name)
	}
	return s.v.name, nil
}

// debugDpuInitState is the derived Debug of the DpuInitState struct variants
// a host without DPF passes through (api-model machine/mod.rs:2605):
// `WaitingForPlatformPowercycle { substate: On }` and
// `InstallDpuOs { substate: <InstallDpuOsState> }`. ok is false for every
// other variant.
func debugDpuInitState(s *subState) (text string, ok bool, err error) {
	switch s.v.name {
	case "WaitingForPlatformPowercycle":
		// PerformPowerOperation (:2666), `#[serde(tag = "state")]`.
		var op struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(s.fields["substate"], &op); err != nil {
			return "", false, stateDecodeErr(fmt.Errorf("invalid PerformPowerOperation"))
		}
		switch op.State {
		case "off":
			return "WaitingForPlatformPowercycle { substate: Off }", true, nil
		case "on":
			return "WaitingForPlatformPowercycle { substate: On }", true, nil
		}
		return "", false, stateDecodeErr(fmt.Errorf("unknown variant `%s` of PerformPowerOperation", op.State))
	case "InstallDpuOs":
		// InstallDpuOsState (:2583), `#[serde(tag = "installdpuosstate")]`.
		var sub struct {
			State    string `json:"installdpuosstate"`
			TaskID   string `json:"task_id"`
			Progress string `json:"progress"`
			Msg      string `json:"msg"`
		}
		if err := json.Unmarshal(s.fields["substate"], &sub); err != nil {
			return "", false, stateDecodeErr(fmt.Errorf("invalid InstallDpuOsState"))
		}
		var inner string
		switch sub.State {
		case "installingbfb":
			inner = "InstallingBFB"
		case "waitforinstallcomplete":
			inner = "WaitForInstallComplete { task_id: " + rustDebugString(sub.TaskID) + ", progress: " + rustDebugString(sub.Progress) + " }"
		case "completed":
			inner = "Completed"
		case "installationerror":
			inner = "InstallationError { msg: " + rustDebugString(sub.Msg) + " }"
		default:
			return "", false, stateDecodeErr(fmt.Errorf("unknown variant `%s` of InstallDpuOsState", sub.State))
		}
		return "InstallDpuOs { substate: " + inner + " }", true, nil
	}
	return "", false, nil
}

// dpuInitSubstateRank orders two DpuInitState values of the same variant
// the way the derived Ord does, as far as minDpuState needs it: by the
// PerformPowerOperation of WaitingForPlatformPowercycle (Off < On) and by
// the InstallDpuOsState variant of InstallDpuOs. Other fields do not order
// the values here.
func dpuInitSubstateRank(s *subState) int {
	var sub struct {
		State   string `json:"state"`
		Install string `json:"installdpuosstate"`
	}
	_ = json.Unmarshal(s.fields["substate"], &sub)
	switch s.v.name {
	case "WaitingForPlatformPowercycle":
		if sub.State == "on" {
			return 1
		}
	case "InstallDpuOs":
		for i, name := range []string{"installingbfb", "waitforinstallcomplete", "completed", "installationerror"} {
			if sub.Install == name {
				return i
			}
		}
	}
	return 0
}

// rustDebugString is `<str as Debug>::fmt` for the characters a task id, a
// progress text or an error message holds.
func rustDebugString(v string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range v {
		switch c {
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case 0:
			b.WriteString(`\0`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\u{%x}`, c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// minDpuState is `dpu_states.states.values().min()` printed with Display,
// "Unknown" for an empty map.
func minDpuState(enum string, states map[string]*subState) (string, error) {
	// Equal variants differ only in their fields, which unit variants lack.
	var min *subState
	for _, s := range states {
		if min == nil || s.index < min.index ||
			(enum == "DpuInitState" && s.index == min.index && dpuInitSubstateRank(s) < dpuInitSubstateRank(min)) {
			min = s
		}
	}
	if min == nil {
		return "Unknown", nil
	}
	return debugName(enum, min)
}

func debugU32(fields map[string]json.RawMessage, name string) string {
	var n uint32
	_ = json.Unmarshal(fields[name], &n) // #[serde(default)]
	return fmt.Sprint(n)
}

func debugBool(fields map[string]json.RawMessage, name string) string {
	var b bool
	_ = json.Unmarshal(fields[name], &b) // #[serde(default)]
	return fmt.Sprint(b)
}

// debugSpdmMeasuring is the Debug of SpdmMeasuringState: TriggerMeasurements
// or PollResult(<uuid>).
func debugSpdmMeasuring(raw json.RawMessage) (string, error) {
	var unit string
	if json.Unmarshal(raw, &unit) == nil {
		if unit == "triggermeasurements" {
			return "TriggerMeasurements", nil
		}
		return "", stateDecodeErr(fmt.Errorf("unknown variant `%s` of SpdmMeasuringState", unit))
	}
	var poll struct {
		ID *string `json:"pollresult"`
	}
	if err := json.Unmarshal(raw, &poll); err != nil || poll.ID == nil {
		return "", stateDecodeErr(fmt.Errorf("invalid SpdmMeasuringState"))
	}
	id, ok := parseUUID(*poll.ID)
	if !ok {
		return "", stateDecodeErr(fmt.Errorf("invalid SpdmMeasuringState job id"))
	}
	return "PollResult(" + id + ")", nil
}

func debugMeasuring(raw json.RawMessage) (string, error) {
	s, err := decodeExternal("MeasuringState", measuringVariants, raw)
	if err != nil {
		return "", stateDecodeErr(err)
	}
	return s.v.name, nil
}

// debugMachineState is the Debug of MachineState (HostInit's sub-state).
func debugMachineState(s *subState) (string, error) {
	switch s.v.name {
	case "WaitingForPlatformConfiguration", "PollingBiosSetup":
		return s.v.name + " { retry_count: " + debugU32(s.fields, "retry_count") + " }", nil
	case "Discovered":
		return "Discovered { skip_reboot_wait: " + debugBool(s.fields, "skip_reboot_wait") + " }", nil
	case "Measuring":
		inner, err := debugMeasuring(s.fields["measuring_state"])
		if err != nil {
			return "", err
		}
		return "Measuring { measuring_state: " + inner + " }", nil
	case "SpdmMeasuring":
		inner, err := debugSpdmMeasuring(s.fields["spdm_measuring_state"])
		if err != nil {
			return "", err
		}
		return "SpdmMeasuring { spdm_measuring_state: " + inner + " }", nil
	}
	return debugName("MachineState", s)
}

// failureCauseDisplay is `Display for FailureCause` (:3270).
func failureCauseDisplay(raw json.RawMessage) (string, error) {
	s, err := decodeExternal("FailureCause", failureCauseVariants, raw)
	if err != nil {
		return "", stateDecodeErr(err)
	}
	switch s.v.name {
	case "UnhandledState":
		return "UnknownState", nil
	case "DpfProvisioning":
		var e string
		if err := json.Unmarshal(s.fields["err"], &e); err != nil {
			return "", stateDecodeErr(fmt.Errorf("invalid FailureCause::DpfProvisioning"))
		}
		return "DpfProvisioning " + e, nil
	}
	return s.v.name, nil
}

// failureCause returns the lowercase serde name of Failed's details.cause.
func (st *managedHostState) failureCause() (string, json.RawMessage, error) {
	raw, err := st.field("details")
	if err != nil {
		return "", nil, err
	}
	var details struct {
		Cause json.RawMessage `json:"cause"`
	}
	if err := json.Unmarshal(raw, &details); err != nil || details.Cause == nil {
		return "", nil, stateDecodeErr(fmt.Errorf("invalid FailureDetails"))
	}
	s, err := decodeExternal("FailureCause", failureCauseVariants, details.Cause)
	if err != nil {
		return "", nil, stateDecodeErr(err)
	}
	return s.v.name, details.Cause, nil
}

// display is `Display for ManagedHostState` (:3374).
func (st *managedHostState) display() (string, error) {
	tagged := func(prefix, enum, fieldName, tagKey string, variants []stateVariant, debug func(*subState) (string, error)) (string, error) {
		raw, err := st.field(fieldName)
		if err != nil {
			return "", err
		}
		s, err := decodeTagged(enum, tagKey, variants, raw)
		if err != nil {
			return "", stateDecodeErr(err)
		}
		if debug == nil {
			debug = func(s *subState) (string, error) { return debugName(enum, s) }
		}
		text, err := debug(s)
		if err != nil {
			return "", err
		}
		return prefix + text, nil
	}
	withPrefix := func(prefix string, text string, err error) (string, error) {
		if err != nil {
			return "", err
		}
		return prefix + text, nil
	}

	switch st.tag {
	case "ready":
		return "Ready", nil
	case "created":
		return "Created", nil
	case "forcedeletion":
		return "ForceDeletion", nil
	case "rotatingbmc":
		return "RotatingBmc", nil
	case "rotatingniclockdown":
		return "RotatingNicLockdown", nil
	case "startassignmentcycle":
		return "StartAssignmentCycle", nil
	case "dpudiscoveringstate":
		return withPrefix2("DPUDiscovering/", "DpuDiscoveringState", st.dpuStates)
	case "dpuinit":
		return withPrefix2("DPUInitializing/", "DpuInitState", st.dpuStates)
	case "dpureprovision":
		return withPrefix2("Reprovisioning/", "ReprovisionState", st.dpuStates)
	case "assigned":
		if st.instance.v.name == "DPUReprovision" {
			return withPrefix2("Assigned/Reprovision/", "ReprovisionState", st.dpuStates)
		}
		text, err := debugName("InstanceState", st.instance)
		return withPrefix("Assigned/", text, err)
	case "hostinit":
		return tagged("HostInitializing/", "MachineState", "machine_state", "state", machineStateVariants, debugMachineState)
	case "decommissioning":
		return tagged("Decommissioning/", "DecommissioningState", "decommissioning_state", "state", decommissioningVariants, nil)
	case "bootconfiguring":
		return tagged("BootConfiguring/", "ReadyBootConfigState", "boot_config_state", "state", readyBootConfigVariants, nil)
	case "waitingforcleanup":
		return tagged("WaitingForCleanup/", "CleanupState", "cleanup_state", "state", cleanupStateVariants, nil)
	case "configureastra":
		// #[serde(default)]: an absent field is EnableNics.
		if _, ok := st.fields["configure_astra_state"]; !ok {
			return "ConfigureAstra/EnableNics", nil
		}
		return tagged("ConfigureAstra/", "ConfigureAstraState", "configure_astra_state", "state", configureAstraVariants, nil)
	case "failed":
		_, cause, err := st.failureCause()
		if err != nil {
			return "", err
		}
		text, err := failureCauseDisplay(cause)
		return withPrefix("Failed/", text, err)
	case "hostreprovision":
		raw, err := st.field("reprovision_state")
		if err != nil {
			return "", err
		}
		s, err := decodeExternal("HostReprovisionState", hostReprovisionVariants, raw)
		if err != nil {
			return "", stateDecodeErr(err)
		}
		text, err := debugName("HostReprovisionState", s)
		return withPrefix("HostReprovisioning/", text, err)
	case "measuring":
		raw, err := st.field("measuring_state")
		if err != nil {
			return "", err
		}
		text, err := debugMeasuring(raw)
		return withPrefix("Measuring/", text, err)
	case "preassignedmeasuring":
		raw, err := st.field("spdm_measuring_state")
		if err != nil {
			return "", err
		}
		text, err := debugSpdmMeasuring(raw)
		return withPrefix("PreAssignedMeasuring/", text, err)
	case "postassignedmeasuring":
		raw, err := st.field("attestation_mode")
		if err != nil {
			return "", err
		}
		var mode struct {
			MeasuredBoot *struct {
				State json.RawMessage `json:"measuring_state"`
			} `json:"measuredboot"`
			Spdm *struct {
				State json.RawMessage `json:"spdm_measuring_state"`
			} `json:"spdmattestation"`
		}
		if err := json.Unmarshal(raw, &mode); err != nil {
			return "", stateDecodeErr(fmt.Errorf("invalid AttestationMode"))
		}
		switch {
		case mode.MeasuredBoot != nil:
			text, err := debugMeasuring(mode.MeasuredBoot.State)
			return withPrefix("PostAssignedMeasuring/MeasuredBoot/", text, err)
		case mode.Spdm != nil:
			text, err := debugSpdmMeasuring(mode.Spdm.State)
			return withPrefix("PostAssignedMeasuring/SpdmAttestation/", text, err)
		}
		return "", stateDecodeErr(fmt.Errorf("invalid AttestationMode"))
	case "reset":
		raw, err := st.field("reset_state")
		if err != nil {
			return "", err
		}
		s, err := decodeExternal("ResetState", resetStateVariants, raw)
		if err != nil {
			return "", stateDecodeErr(err)
		}
		return "Reset/" + s.v.name, nil
	case "rotatinghostuefi":
		raw, err := st.field("uefi_setup_info")
		if err != nil {
			return "", err
		}
		var info struct {
			State json.RawMessage `json:"uefi_setup_state"`
		}
		if err := json.Unmarshal(raw, &info); err != nil || info.State == nil {
			return "", stateDecodeErr(fmt.Errorf("invalid UefiSetupInfo"))
		}
		s, err := decodeTagged("UefiSetupState", "state", uefiSetupStateVariants, info.State)
		if err != nil {
			return "", stateDecodeErr(err)
		}
		return "RotatingHostUefi/" + s.v.name, nil
	case "rotatingdpuuefi":
		raw, err := st.field("dpu_machine_id")
		if err != nil {
			return "", err
		}
		var id string
		if err := json.Unmarshal(raw, &id); err != nil {
			return "", stateDecodeErr(fmt.Errorf("invalid dpu_machine_id"))
		}
		return "RotatingDpuUefi/" + id, nil
	case "nicfirmwareupdating":
		raw, err := st.field("operation")
		if err != nil {
			return "", err
		}
		var op struct {
			Phase json.RawMessage `json:"phase"`
		}
		if err := json.Unmarshal(raw, &op); err != nil || op.Phase == nil {
			return "", stateDecodeErr(fmt.Errorf("invalid NicFirmwareOperation"))
		}
		var phase map[string]json.RawMessage
		if err := json.Unmarshal(op.Phase, &phase); err != nil || len(phase) != 1 {
			return "", stateDecodeErr(fmt.Errorf("invalid NicFirmwarePhase"))
		}
		for name := range phase {
			if contains(nicFirmwarePhaseNames, name) {
				return "NicFirmwareUpdating/" + name, nil
			}
		}
		return "", stateDecodeErr(fmt.Errorf("unknown NicFirmwarePhase"))
	case "maintenance":
		raw, err := st.field("operation")
		if err != nil {
			return "", err
		}
		s, err := decodeTagged("MachineMaintenanceOperation", "operation", []stateVariant{
			{"PowerOn", true}, {"PowerOff", false}, {"Reset", false}, {"Reboot", true}, {"AcPowercycle", false},
			{"ChassisReset", false},
		}, raw)
		if err != nil {
			return "", stateDecodeErr(err)
		}
		switch s.v.name {
		case "PowerOff", "Reset":
			return "Maintenance(" + s.v.name + " { graceful: " + debugBool(s.fields, "graceful") + " })", nil
		}
		text, err := debugName("MachineMaintenanceOperation", s)
		if err != nil {
			return "", err
		}
		return "Maintenance(" + text + ")", nil
	case "bomvalidating":
		raw, err := st.field("bom_validating_state")
		if err != nil {
			return "", err
		}
		text, err := debugBomValidating(raw)
		if err != nil {
			return "", err
		}
		return "BomValidating/" + text, nil
	case "validation":
		raw, err := st.field("validation_state")
		if err != nil {
			return "", err
		}
		return debugValidationState(raw)
	}
	return "", internalf("machine state %q has no display", st.tag)
}

// debugBomValidating is the derived Debug of BomValidating
// (api-model machine/mod.rs:3954): a tuple variant around
// BomValidatingContext (:3920).
func debugBomValidating(raw json.RawMessage) (string, error) {
	// BomValidating has no serde rename: an externally tagged newtype
	// variant whose tag keeps its case.
	var wrapper map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper) != 1 {
		return "", stateDecodeErr(fmt.Errorf("invalid BomValidating: expected a single-key object"))
	}
	var s struct {
		v      struct{ name string }
		fields map[string]json.RawMessage
	}
	for name, fields := range wrapper {
		if !contains([]string{"MatchingSku", "UpdatingInventory", "VerifyingSku", "SkuVerificationFailed",
			"WaitingForSkuAssignment", "SkuMissing"}, name) {
			return "", stateDecodeErr(fmt.Errorf("unknown variant `%s` of BomValidating", name))
		}
		s.v.name, s.fields = name, fields
	}
	context := "None"
	if c, ok := s.fields["machine_validation_context"]; ok && string(c) != "null" {
		var name string
		if json.Unmarshal(c, &name) != nil || !contains([]string{"Discovery", "Cleanup", "OnDemand"}, name) {
			return "", stateDecodeErr(fmt.Errorf("invalid MachineValidationContext"))
		}
		context = "Some(" + name + ")"
	}
	retry := "None"
	if c, ok := s.fields["reboot_retry_count"]; ok && string(c) != "null" {
		var n int64
		if json.Unmarshal(c, &n) != nil {
			return "", stateDecodeErr(fmt.Errorf("invalid reboot_retry_count"))
		}
		retry = fmt.Sprintf("Some(%d)", n)
	}
	return s.v.name + "(BomValidatingContext { machine_validation_context: " + context +
		", reboot_retry_count: " + retry + " })", nil
}

// debugValidationState is `Display for ValidationState` (:2093), its derived
// Debug: the single variant MachineValidation around MachineValidatingState
// (:1889). A MachineValidationId prints as TypedUuid's Debug
// (crates/uuid/src/typed_uuids.rs:192): `MachineValidationId { uuid: <id> }`.
//
// WaitingForBootBiosJob and RepairBootConfig carry BiosConfigInfo and
// SetBootOrderInfo, whose Debug text is not ported.
func debugValidationState(raw json.RawMessage) (string, error) {
	outer, err := decodeTagged("ValidationState", "validation_type", []stateVariant{{"MachineValidation", false}}, raw)
	if err != nil {
		return "", stateDecodeErr(err)
	}
	s, err := decodeExternal("MachineValidatingState", []stateVariant{
		{"RebootHost", false}, {"MachineValidating", false}, {"PrepareBootRepair", false},
		{"UnlockForBootRepair", false}, {"CheckBootConfigForRepair", false}, {"ConfigureBootBios", false},
		{"WaitingForBootBiosJob", false}, {"PollingBootBiosSetup", false}, {"RepairBootConfig", false},
		{"LockAfterBootRepair", false},
	}, outer.fields["machine_validation"])
	if err != nil {
		return "", stateDecodeErr(err)
	}
	id := func(name string) (string, error) {
		var v string
		if json.Unmarshal(s.fields[name], &v) != nil || v == "" {
			return "", stateDecodeErr(fmt.Errorf("invalid MachineValidatingState: missing field `%s`", name))
		}
		return "MachineValidationId { uuid: " + strings.ToLower(v) + " }", nil
	}
	var inner string
	switch s.v.name {
	case "RebootHost", "PrepareBootRepair", "CheckBootConfigForRepair", "LockAfterBootRepair":
		v, err := id("validation_id")
		if err != nil {
			return "", err
		}
		inner = s.v.name + " { validation_id: " + v + " }"
	case "ConfigureBootBios", "PollingBootBiosSetup":
		v, err := id("validation_id")
		if err != nil {
			return "", err
		}
		inner = s.v.name + " { validation_id: " + v + ", retry_count: " + debugU32(s.fields, "retry_count") + " }"
	case "UnlockForBootRepair":
		v, err := id("validation_id")
		if err != nil {
			return "", err
		}
		unlock, err := decodeTagged("UnlockHostState", "state", unitVariants("DisableLockdown", "RebootHost", "WaitForUefiBoot"),
			s.fields["unlock_host_state"])
		if err != nil {
			return "", stateDecodeErr(err)
		}
		inner = "UnlockForBootRepair { validation_id: " + v + ", unlock_host_state: " + unlock.v.name + " }"
	case "MachineValidating":
		v, err := id("id")
		if err != nil {
			return "", err
		}
		var context string
		var completed, total uint64
		if json.Unmarshal(s.fields["context"], &context) != nil || json.Unmarshal(s.fields["completed"], &completed) != nil ||
			json.Unmarshal(s.fields["total"], &total) != nil {
			return "", stateDecodeErr(fmt.Errorf("invalid MachineValidatingState::MachineValidating"))
		}
		// #[serde(default = "default_true")]
		enabled := true
		if raw, ok := s.fields["is_enabled"]; ok {
			if json.Unmarshal(raw, &enabled) != nil {
				return "", stateDecodeErr(fmt.Errorf("invalid is_enabled"))
			}
		}
		inner = fmt.Sprintf("MachineValidating { context: %s, id: %s, completed: %d, total: %d, is_enabled: %t }",
			rustDebugString(context), v, completed, total, enabled)
	default:
		return "", unimplemented("GetPxeInstructions: Rust Debug text of MachineValidatingState::%s is not ported", s.v.name)
	}
	return "MachineValidation { machine_validation: " + inner + " }", nil
}

func withPrefix2(prefix, enum string, states map[string]*subState) (string, error) {
	text, err := minDpuState(enum, states)
	if err != nil {
		return "", err
	}
	return prefix + text, nil
}
