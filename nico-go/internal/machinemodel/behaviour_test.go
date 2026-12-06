package machinemodel

import (
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// TestStrictDecoding: rows serde rejects are rejected.
func TestStrictDecoding(t *testing.T) {
	for _, in := range []string{
		`{"state":"nosuchstate"}`,
		`{"state":"Ready"}`,
		`{}`,
		`"ready"`,
		`{"state":"hostinit"}`,
		`{"state":"hostinit","machine_state":{"state":"nolongerarealstate"}}`,
		`{"state":"hostinit","machine_state":{"state":"waitingforplatformconfiguration","retry_count":-1}}`,
		`{"state":"hostinit","machine_state":{"state":"waitingforplatformconfiguration","retry_count":1.5}}`,
		`{"state":"hostinit","machine_state":{"state":"waitingforplatformconfiguration","retry_count":"1"}}`,
		`{"state":"hostinit","machine_state":{"state":"discovered","skip_reboot_wait":1}}`,
		`{"state":"reset","reset_state":"DeletingCrs"}`,
		`{"state":"reset","reset_state":{"deletingcrs":{}}}`,
		`{"state":"failed","details":{"cause":"discovery","failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"` + testHost + `"}`,
		`{"state":"failed","details":{"cause":"noerror","failed_at":"yesterday","source":"scout"},"machine_id":"` + testHost + `"}`,
		`{"state":"failed","details":{"cause":"noerror","failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"fm100xyz"}`,
		`{"state":"rotatingdpuuefi","dpu_machine_id":"` + testHost + `"}`,
		`{"state":"preassignedmeasuring","spdm_measuring_state":"pollresult"}`,
		`{"state":"preassignedmeasuring","spdm_measuring_state":{"pollresult":"not-a-uuid"}}`,
		`{"state":"bomvalidating","bom_validating_state":{"matchingsku":{}}}`,
		`{"state":"dpudiscoveringstate","dpu_states":{"states":{"` + testHost + `":{"dpudiscoverystate":"initializing"}}}}`,
		`{"state":"nicfirmwareupdating","operation":{"phase":{"Failed":{"reason":"r","extra":1}}}}`,
		`{"state":"nicfirmwareupdating","operation":{}}`,
		`{"state":"bootconfiguring","desired_version":"1","desired_boot_interface":{"MacOnly":"02:00:00:00:00:01"},"boot_config_state":{"state":"prepare"}}`,
	} {
		if s, err := DecodeManagedHostState([]byte(in)); err == nil {
			t.Errorf("decoded %s as %#v, want an error", in, s)
		}
	}
	// Accepted: unknown fields are ignored, unit variants as {"x":null}.
	for _, in := range []string{
		`{"state":"ready","unknown_field":1}`,
		`{"state":"reset","reset_state":{"deletingcrs":null}}`,
		`{"state":"dpureprovision","dpu_states":{"states":{"` + testDPU + `":{"firmwareupgrade":null}}}}`,
		`{"state":"dpuinit","dpu_states":{"states":{"` + testDPU + `":{"dpustate":"dpfstates","state":{"dpfstate":"somefuturestate","x":1}}}}}`,
	} {
		if _, err := DecodeManagedHostState([]byte(in)); err != nil {
			t.Errorf("decode %s: %v", in, err)
		}
	}
}

func dpu(t *testing.T, n byte) DpuMachineID {
	t.Helper()
	id, err := NewMachineID(MachineIDSourceTpm, [32]byte{n}, MachineTypeDpu).AsDpu()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestLeastProcessedDpu: Display, SLA and metric names use the minimum DPU
// state under Rust's derived Ord (declaration order, then fields).
func TestLeastProcessedDpu(t *testing.T) {
	a, b, c := dpu(t, 1), dpu(t, 2), dpu(t, 3)
	s := ManagedHostStateDPUInit{DpuStates: DpuInitStates{States: map[DpuMachineID]DpuInitState{
		a: DpuInitStateWaitingForNetworkConfig{},
		b: DpuInitStateInit{},
		c: DpuInitStateWaitingForPlatformPowerOff{},
	}}}
	if got := Display(s); got != "DPUInitializing/Init" {
		t.Errorf("Display = %q", got)
	}
	if got := DpuStateString(s, a); got != "DPUInitializing/WaitingForNetworkConfig" {
		t.Errorf("DpuStateString = %q", got)
	}
	if got := DpuStateString(s, dpu(t, 9)); got != "DPUInitializing/Unknown DPU" {
		t.Errorf("DpuStateString(unknown) = %q", got)
	}
	if st, sub := MetricStateNames(s); st != "dpunotready" || sub != "init" {
		t.Errorf("metric names = %q %q", st, sub)
	}
	if sla := StateSLA(s, configversion.Initial(), nil, DefaultMachineSlaConfig(), time.Now()); sla.SLA != nil {
		t.Errorf("DPUInit/Init has SLA %v, want none", *sla.SLA)
	}
	delete(s.DpuStates.States, b)
	if st, sub := MetricStateNames(s); st != "dpunotready" || sub != "waitingforplatformpowercycle" {
		t.Errorf("metric names = %q %q", st, sub)
	}

	// Same variant: fields decide. count 1 < count 2; None < Some.
	d := ManagedHostStateDpuDiscoveringState{DpuStates: DpuDiscoveringStates{States: map[DpuMachineID]DpuDiscoveringState{
		a: DpuDiscoveringStateEnableSecureBoot{Count: 2, EnableSecureBootState: SetSecureBootStateCheckSecureBootStatus{}},
		b: DpuDiscoveringStateEnableSecureBoot{Count: 1, EnableSecureBootState: SetSecureBootStateRebootDPU{RebootCount: 5}},
	}}}
	if got := Display(d); got != "DPUDiscovering/EnableSecureBoot { count: 1, enable_secure_boot_state: RebootDPU { reboot_count: 5 } }" {
		t.Errorf("Display = %q", got)
	}
	if DpuStateString(d, a) != "EnableSecureBoot { count: 2, enable_secure_boot_state: CheckSecureBootStatus }" {
		t.Errorf("DpuStateString = %q", DpuStateString(d, a))
	}
	if Compare(DpuDiscoveringStateDisableSecureBoot{}, DpuDiscoveringStateDisableSecureBoot{DisableSecureBootState: SetSecureBootStateCheckSecureBootStatus{}}) >= 0 {
		t.Error("None must sort before Some")
	}
}

func TestStateSLA(t *testing.T) {
	now := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	at := func(age time.Duration) configversion.ConfigVersion {
		return configversion.FromParts(1, now.Add(-age).UnixMicro())
	}
	cfg := DefaultMachineSlaConfig()
	if cfg.AssignedBootingWithDiscoveryImage != 99*time.Minute {
		t.Fatalf("default booting SLA = %v", cfg.AssignedBootingWithDiscoveryImage)
	}
	cases := []struct {
		name  string
		state ManagedHostState
		age   time.Duration
		sla   time.Duration // -1: none
		above bool
	}{
		{"ready", ManagedHostStateReady{}, time.Hour, -1, false},
		{"created under", ManagedHostStateCreated{}, 29 * time.Minute, 30 * time.Minute, false},
		{"created over", ManagedHostStateCreated{}, 31 * time.Minute, 30 * time.Minute, true},
		{"failed", ManagedHostStateFailed{}, time.Second, 0, true},
		{"hostinit init", ManagedHostStateHostInit{MachineState: MachineStateInit{}}, time.Hour, -1, false},
		{"hostinit other", ManagedHostStateHostInit{MachineState: MachineStateWaitingForDiscovery{}}, time.Hour, 30 * time.Minute, true},
		{"empty dpus", ManagedHostStateDpuDiscoveringState{}, time.Hour, -1, false},
		{"boot failed", ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStateFailed{}}, time.Second, 0, true},
		{"boot", ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStatePrepare{}}, time.Hour, 90 * time.Minute, false},
		{"nic", ManagedHostStateNicFirmwareUpdating{Operation: NicFirmwareOperation{Phase: NicFirmwarePhaseUnlocking{}}}, time.Hour, -1, false},
		{"nic failed", ManagedHostStateNicFirmwareUpdating{Operation: NicFirmwareOperation{Phase: NicFirmwarePhaseFailed{}}}, time.Second, 0, true},
		{"assigned ready", ManagedHostStateAssigned{InstanceState: InstanceStateReady{}}, time.Hour, -1, false},
		{"assigned booting", ManagedHostStateAssigned{InstanceState: InstanceStateBootingWithDiscoveryImage{Retry: RetryInfo{Count: 1}}}, time.Hour, 99 * time.Minute, false},
		{"assigned booting retried", ManagedHostStateAssigned{InstanceState: InstanceStateBootingWithDiscoveryImage{Retry: RetryInfo{Count: 2}}}, time.Second, 0, true},
		{"assigned platform", ManagedHostStateAssigned{InstanceState: InstanceStateHostPlatformConfiguration{}}, time.Hour, 90 * time.Minute, false},
		{"assigned other", ManagedHostStateAssigned{InstanceState: InstanceStateInit{}}, time.Hour, 30 * time.Minute, true},
		{"measuring pending", ManagedHostStateMeasuring{MeasuringState: MeasuringStatePendingBundle}, time.Hour, -1, false},
		{"spdm trigger", ManagedHostStatePreAssignedMeasuring{SpdmMeasuringState: SpdmMeasuringStateTriggerMeasurements{}}, time.Minute, 30 * time.Second, true},
		{"spdm poll", ManagedHostStatePreAssignedMeasuring{SpdmMeasuringState: SpdmMeasuringStatePollResult{}}, time.Minute, 10 * time.Minute, false},
		{"bom failed", ManagedHostStateBomValidating{BomValidatingState: BomValidatingSkuVerificationFailed{}}, time.Hour, -1, false},
		{"bom", ManagedHostStateBomValidating{BomValidatingState: BomValidatingMatchingSku{}}, time.Hour, 5 * time.Minute, true},
		{"decommissioned", ManagedHostStateDecommissioning{DecommissioningState: DecommissioningStateDecommissioned{}}, time.Hour, -1, false},
		{"decom ack", ManagedHostStateDecommissioning{DecommissioningState: DecommissioningStateWaitingForOobDhcpAcknowledgement{}}, time.Minute, 15 * time.Minute, false},
		{"future version", ManagedHostStateCreated{}, -time.Hour, 30 * time.Minute, true},
	}
	for _, c := range cases {
		got := StateSLA(c.state, at(c.age), nil, cfg, now)
		switch {
		case c.sla < 0 && got.SLA != nil:
			t.Errorf("%s: SLA %v, want none", c.name, *got.SLA)
		case c.sla >= 0 && (got.SLA == nil || *got.SLA != c.sla):
			t.Errorf("%s: SLA %v, want %v", c.name, got.SLA, c.sla)
		}
		if got.TimeInStateAboveSLA != c.above {
			t.Errorf("%s: above = %v, want %v", c.name, got.TimeInStateAboveSLA, c.above)
		}
	}
	// A health alert classified ExcludeFromStateMachineSla waives the SLA.
	health := &HealthReport{Alerts: []HealthProbeAlert{{ID: "x", Classifications: []string{"Other", "ExcludeFromStateMachineSla"}}}}
	if got := StateSLA(ManagedHostStateFailed{}, at(time.Hour), health, cfg, now); got.SLA != nil || got.TimeInStateAboveSLA {
		t.Errorf("excluded health: %+v", got)
	}
}

func TestMetricNamesAndIntervention(t *testing.T) {
	cases := []struct {
		state   ManagedHostState
		st, sub string
		reason  string
	}{
		{ManagedHostStateDpuDiscoveringState{}, "unknown", "dpu", ""},
		{ManagedHostStateDpuDiscoveringState{DpuStates: DpuDiscoveringStates{States: map[DpuMachineID]DpuDiscoveringState{{}: DpuDiscoveringStateInitializing{}}}}, "dpudiscovering", "dpuinitializing", ""},
		{ManagedHostStateDpuDiscoveringState{DpuStates: DpuDiscoveringStates{States: map[DpuMachineID]DpuDiscoveringState{{}: DpuDiscoveringStateConfiguring{}}}}, "dpudiscovering", "dpuconfiguring", ""},
		{ManagedHostStateDpuDiscoveringState{DpuStates: DpuDiscoveringStates{States: map[DpuMachineID]DpuDiscoveringState{{}: DpuDiscoveringStateRebootAllDPUS{}}}}, "dpudiscovering", "rebootalldpus", ""},
		{ManagedHostStateHostInit{MachineState: MachineStateMeasuring{}}, "hostnotready", "machinestatemeasuring", ""},
		{ManagedHostStateHostInit{MachineState: MachineStateSpdmMeasuring{}}, "hostnotready", "machinestatespdmmeasuring", ""},
		{ManagedHostStateHostInit{MachineState: MachineStateEnableIpmiOverLan{}}, "hostnotready", "enableipmioverlan", ""},
		{ManagedHostStateMaintenance{Operation: MachineMaintenanceOperationAcPowercycle{}}, "maintenance", "ac_powercycle", ""},
		{ManagedHostStateMaintenance{Operation: MachineMaintenanceOperationPowerOff{}}, "maintenance", "power_off", ""},
		{ManagedHostStateMaintenance{Operation: MachineMaintenanceOperationChassisReset{}}, "maintenance", "chassis_reset", ""},
		{ManagedHostStateAssigned{InstanceState: InstanceStateDPUReprovision{}}, "assigned", "dpureprovisioning", ""},
		{ManagedHostStateAssigned{InstanceState: InstanceStateHostReprovision{}}, "assigned", "hostreprovisioning", ""},
		{ManagedHostStateAssigned{InstanceState: InstanceStateWaitingForDpaToBeReady{}}, "assigned", "waitingfordpatobeready", ""},
		{ManagedHostStateWaitingForCleanup{CleanupState: CleanupStateDisableBIOSBMCLockdown{}}, "waitingforcleanup", "disablebmclockdown", ""},
		{ManagedHostStateWaitingForCleanup{CleanupState: CleanupStateHostCleanup{}}, "waitingforcleanup", "hostcleanup", ""},
		{ManagedHostStateDPUReprovision{}, "reprovisioning", "", ""},
		{ManagedHostStateHostReprovision{}, "hostreprovisioning", "", ""},
		{ManagedHostStatePreAssignedMeasuring{SpdmMeasuringState: SpdmMeasuringStatePollResult{}}, "preassignedmeasuringspdm", "pollresult", ""},
		{ManagedHostStatePostAssignedMeasuring{AttestationMode: AttestationModeMeasuredBoot{MeasuringState: MeasuringStatePendingBundle}}, "postassignedmeasuringmeasuredboot", "pendingbundle", ""},
		{ManagedHostStatePostAssignedMeasuring{AttestationMode: AttestationModeSpdmAttestation{SpdmMeasuringState: SpdmMeasuringStateTriggerMeasurements{}}}, "postassignedmeasuringspdm", "triggermeasurements", ""},
		{ManagedHostStateBomValidating{BomValidatingState: BomValidatingWaitingForSkuAssignment{}}, "bomvalidating", "waitingforskuassignment", ""},
		{ManagedHostStateValidation{ValidationState: ValidationStateMachineValidation{MachineValidation: MachineValidatingStateWaitingForBootBiosJob{}}}, "validation", "waitingforbootbiosjob", ""},
		{ManagedHostStateDecommissioning{DecommissioningState: DecommissioningStateFactoryResettingBmcs{}}, "decommissioning", "factoryresettingbmcs", ""},
		{ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStateFailed{}}, "bootconfiguring", "failed", "boot_config_convergence_failed"},
		{ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStateRestoreFullLockdown{}}, "bootconfiguring", "restorefulllockdown", ""},
		{ManagedHostStateNicFirmwareUpdating{Operation: NicFirmwareOperation{Phase: NicFirmwarePhaseFailed{}}}, "nicfirmwareupdating", "failed", "nic_firmware_convergence_failed"},
		{ManagedHostStateNicFirmwareUpdating{Operation: NicFirmwareOperation{Phase: NicFirmwarePhaseObservingSupervisor{}}}, "nicfirmwareupdating", "observingsupervisor", ""},
		{ManagedHostStateFailed{Details: FailureDetails{Cause: FailureCauseNoError{}}}, "failed", "", ""},
		{ManagedHostStateFailed{Details: FailureDetails{Cause: FailureCauseNVMECleanFailed{Err: "x"}}}, "failed", "", "nvme_clean_failed"},
		{ManagedHostStateFailed{Details: FailureDetails{Cause: FailureCauseMeasurementsCAValidationFailed{}}}, "failed", "", "measurements_ca_validation_failed"},
		{ManagedHostStateFailed{Details: FailureDetails{Cause: FailureCauseUnhandledState{}}}, "failed", "", "unhandled_state"},
	}
	for _, c := range cases {
		st, sub := MetricStateNames(c.state)
		if st != c.st || sub != c.sub {
			t.Errorf("%T: names %q %q, want %q %q", c.state, st, sub, c.st, c.sub)
		}
		reason, ok := ManualInterventionReason(c.state)
		if reason != c.reason || ok != (c.reason != "") {
			t.Errorf("%T: reason %q %v, want %q", c.state, reason, ok, c.reason)
		}
	}
}

func TestPredicates(t *testing.T) {
	d := dpu(t, 1)
	dpf := ManagedHostStateDPUInit{DpuStates: DpuInitStates{States: map[DpuMachineID]DpuInitState{d: DpuInitStateDpfStates{State: DpfStateWaitingForReady{}}}}}
	if !SuppressesExplorationForDpf(dpf) || !SuppressDpuAlerts(dpf) {
		t.Error("DPUInit/DpfStates/WaitingForReady must suppress exploration and DPU alerts")
	}
	re := ManagedHostStateAssigned{InstanceState: InstanceStateDPUReprovision{DpuStates: DpuReprovisionStates{States: map[DpuMachineID]ReprovisionState{d: ReprovisionStateDpfStates{Substate: DpfStateHandleReboot{Op: PerformPowerOperationOn{}}}}}}}
	if !SuppressesExplorationForDpf(re) || SuppressDpuAlerts(re) {
		t.Error("Assigned DPU reprovision HandleReboot must suppress exploration only")
	}
	if r, ok := AsReprovisionState(re, d); !ok || !Equal(r, ReprovisionStateDpfStates{Substate: DpfStateHandleReboot{Op: PerformPowerOperationOn{}}}) {
		t.Errorf("AsReprovisionState = %v %v", r, ok)
	}
	if SuppressesExplorationForDpf(ManagedHostStateReady{}) {
		t.Error("Ready suppresses exploration")
	}
	for s, want := range map[ManagedHostState]bool{
		ManagedHostStateReady{}:  true,
		ManagedHostStateFailed{}: true,
		ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStatePrepare{}}:  true,
		ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStateFailed{}}:   true,
		ManagedHostStateBootConfiguring{BootConfigState: ReadyBootConfigStateLockHost{}}: false,
		ManagedHostStateCreated{}: false,
	} {
		if AcceptsMaintenanceRequest(s) != want {
			t.Errorf("AcceptsMaintenanceRequest(%T) != %v", s, want)
		}
	}
	if !HostReproRetriesExhausted(ManagedHostStateHostReprovision{RetryCount: 5}) || HostReproRetriesExhausted(ManagedHostStateHostReprovision{RetryCount: 4}) || HostReproRetryCount(ManagedHostStateReady{}) != 0 {
		t.Error("host reprovision retry helpers")
	}
	req := MachineMaintenanceRequest{Initiator: "op", Operation: MachineMaintenanceOperationReboot{}}
	m := MaintenanceForRequest(req).(ManagedHostStateMaintenance)
	id := UUID(testUUID)
	other := req
	other.ActionID = &id
	if !Equal(m.Operation, req.Operation) || !m.Request.Equal(other) {
		t.Error("MaintenanceForRequest / request equality ignoring action_id")
	}
}

func TestMachineID(t *testing.T) {
	id, err := ParseMachineID(testDPU)
	if err != nil || !id.IsDpu() || id.MachineType() != MachineTypeDpu {
		t.Fatalf("parse %s: %v", testDPU, err)
	}
	if up, err := ParseMachineID("FM100DS7BLQJSADM2UUH3QQBF1H7K8PMF47UM6V9UCKRG7L03PO8MHQGVNG"); err == nil && up != id {
		t.Errorf("uppercase id parsed to a different id %s", up)
	}
	for _, bad := range []string{"", "fm100", testDPU[:58], testDPU + "0", "fm100x" + testDPU[6:], "fm200" + testDPU[5:], "fm100dx" + testDPU[7:]} {
		if _, err := ParseMachineID(bad); err == nil {
			t.Errorf("parsed bad id %q", bad)
		}
	}
	if _, err := ParseDpuMachineID(testHost); err == nil {
		t.Error("host id parsed as DPU id")
	}
	h, err := ParseHostMachineID(testHost)
	if err != nil || !h.IsStable() || h.IsPredicted() {
		t.Errorf("host id: %v", err)
	}
	p := NewMachineID(MachineIDSourceProductBoardChassisSerial, [32]byte{7}, MachineTypePredictedHost)
	if !strings_HasPrefix(p.String(), "fm100ps") || len(p.String()) != 59 {
		t.Errorf("predicted host id %s", p)
	}
}

func strings_HasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }
