package rackcontroller

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

const testHostID = "fm100htjtiaehv1n5vh67tbmqq4eabcjdng40f7jupsadbedhruh6rag1l0"

// TestStateJSONRoundTrip checks the serde form of every RackState variant
// and sub-state: the JSON written is the JSON serde writes, and reading it
// back gives the same state.
func TestStateJSONRoundTrip(t *testing.T) {
	host, err := machinemodel.ParseHostMachineID(testHostID)
	if err != nil {
		t.Fatal(err)
	}
	nmx := func(c ConfigureNmxClusterState) State {
		return StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceConfigureNmxCluster, ConfigureNmxCluster: c}}
	}
	validating := func(kind ValidationKind) State {
		return StateValidating{ValidatingState: ValidationState{Kind: kind, RunID: "run-1"}}
	}
	cases := []struct {
		state   State
		json    string
		display string
	}{
		{StateCreated{}, `{"state":"created"}`, "Created"},
		{StateDiscovering{}, `{"state":"discovering"}`, "Discovering"},
		{StateReady{}, `{"state":"ready"}`, "Ready"},
		{StateDeleting{}, `{"state":"deleting"}`, "Deleting"},
		{StateValidating{ValidatingState: ValidationState{Kind: ValidationPending}}, `{"state":"validating","validating_state":"Pending"}`, "Validating(Pending)"},
		{validating(ValidationInProgress), `{"state":"validating","validating_state":{"InProgress":{"run_id":"run-1"}}}`, "Validating(InProgress)"},
		{validating(ValidationPartial), `{"state":"validating","validating_state":{"Partial":{"run_id":"run-1"}}}`, "Validating(Partial)"},
		{validating(ValidationFailedPartial), `{"state":"validating","validating_state":{"FailedPartial":{"run_id":"run-1"}}}`, "Validating(FailedPartial)"},
		{validating(ValidationValidated), `{"state":"validating","validating_state":{"Validated":{"run_id":"run-1"}}}`, "Validating(Validated)"},
		{validating(ValidationFailed), `{"state":"validating","validating_state":{"Failed":{"run_id":"run-1"}}}`, "Validating(Failed)"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeStart}},
			`{"state":"maintenance","maintenance_state":{"FirmwareUpgrade":{"rack_firmware_upgrade":"Start"}}}`, "Maintenance(FirmwareUpgrade(Start))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeWaitForComplete}},
			`{"state":"maintenance","maintenance_state":{"FirmwareUpgrade":{"rack_firmware_upgrade":"WaitForComplete"}}}`, "Maintenance(FirmwareUpgrade(WaitForComplete))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateStart}},
			`{"state":"maintenance","maintenance_state":{"NVOSUpdate":{"nvos_update":"Start"}}}`, "Maintenance(NVOSUpdate(Start))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateWaitForComplete}},
			`{"state":"maintenance","maintenance_state":{"NVOSUpdate":{"nvos_update":"WaitForComplete"}}}`, "Maintenance(NVOSUpdate(WaitForComplete))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxStart}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":"Start"}}}`, "Maintenance(ConfigureNmxCluster(Start))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxWaitForSwitchCertificateJob, JobID: "job-1"}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"WaitForSwitchCertificateJob":{"job_id":"job-1"}}}}}`,
			"Maintenance(ConfigureNmxCluster(WaitForSwitchCertificateJob(job-1)))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxWaitForScaleUpFabricManagerJob, JobID: "job-2"}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"WaitForScaleUpFabricManagerJob":{"job_id":"job-2"}}}}}`,
			"Maintenance(ConfigureNmxCluster(WaitForScaleUpFabricManagerJob(job-2)))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxWaitForPrimarySwitchCertificateJob, JobID: "job-3"}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"WaitForPrimarySwitchCertificateJob":{"job_id":"job-3"}}}}}`,
			"Maintenance(ConfigureNmxCluster(WaitForPrimarySwitchCertificateJob(job-3)))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxConfigureCertificates}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"ConfigureCertificates":{}}}}}`,
			"Maintenance(ConfigureNmxCluster(ConfigureCertificates))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxDisableScaleUpFabricState}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":"DisableScaleUpFabricState"}}}`,
			"Maintenance(ConfigureNmxCluster(DisableScaleUpFabricState))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxConfigureScaleUpFabricManager}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":"ConfigureScaleUpFabricManager"}}}`,
			"Maintenance(ConfigureNmxCluster(ConfigureScaleUpFabricManager))"},
		{nmx(ConfigureNmxClusterState{Kind: NmxWaitForFabricStatus}),
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":"WaitForFabricStatus"}}}`,
			"Maintenance(ConfigureNmxCluster(WaitForFabricStatus))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPoweringOn}},
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PoweringOn"}}}`, "Maintenance(PowerSequence(PoweringOn))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPoweringOff}},
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PoweringOff"}}}`, "Maintenance(PowerSequence(PoweringOff))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPowerReset}},
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PowerReset"}}}`, "Maintenance(PowerSequence(PowerReset))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPowerReset, RestartMachineIDs: &[]machinemodel.HostMachineID{host}}},
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PowerReset","restart_machine_ids":["` + testHostID + `"]}}}`,
			"Maintenance(PowerSequence(PowerReset))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPowerReset, RestartMachineIDs: &[]machinemodel.HostMachineID{}}},
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PowerReset","restart_machine_ids":[]}}}`,
			"Maintenance(PowerSequence(PowerReset))"},
		{StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceCompleted}},
			`{"state":"maintenance","maintenance_state":"Completed"}`, "Maintenance(Completed)"},
		{StateError{Cause: "boom <&>", RecoveryPolicy: RecoveryComponentsReady},
			`{"state":"error","cause":"boom <&>","recovery_policy":"components_ready"}`, "Error(boom <&>)"},
		{StateError{Cause: "component manager not configured", RecoveryPolicy: RecoveryMaintenanceRequestRequired},
			`{"state":"error","cause":"component manager not configured","recovery_policy":"maintenance_request_required"}`,
			"Error(component manager not configured)"},
	}
	for _, c := range cases {
		got, err := MarshalState(c.state)
		if err != nil {
			t.Errorf("%s: marshal: %v", c.display, err)
			continue
		}
		if string(got) != c.json {
			t.Errorf("%s: marshal\n got %s\nwant %s", c.display, got, c.json)
		}
		// json.Marshal (what the state history write uses) escapes <, > and
		// & on top of MarshalJSON; the JSON value is the same.
		viaJSON, err := json.Marshal(c.state)
		var x, y any
		if err != nil || json.Unmarshal(viaJSON, &x) != nil || json.Unmarshal([]byte(c.json), &y) != nil || !reflect.DeepEqual(x, y) {
			t.Errorf("%s: json.Marshal gave %s, %v", c.display, viaJSON, err)
		}
		back, err := UnmarshalState([]byte(c.json))
		if err != nil {
			t.Errorf("%s: unmarshal: %v", c.display, err)
			continue
		}
		if !reflect.DeepEqual(back, c.state) {
			t.Errorf("%s: round trip gave %#v, want %#v", c.display, back, c.state)
		}
		if back.String() != c.display {
			t.Errorf("display %q, want %q", back.String(), c.display)
		}
	}
}

// TestStateJSONCertificateFailure checks an Error state that carries a
// switch certificate failure round-trips unchanged.
func TestStateJSONCertificateFailure(t *testing.T) {
	state := StateError{Cause: "certificates", RecoveryPolicy: RecoveryMaintenanceRequestRequired,
		CertificateFailure: &SwitchCertificateFailure{}}
	raw, err := MarshalState(state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"certificate_failure":`) {
		t.Fatalf("certificate_failure missing: %s", raw)
	}
	back, err := UnmarshalState(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := MarshalState(back)
	if err != nil || string(again) != string(raw) {
		t.Fatalf("round trip gave %s, %v; want %s", again, err, raw)
	}
}

// TestStateJSONAliasesAndDefaults checks the serde aliases and defaults of
// RackState.
func TestStateJSONAliasesAndDefaults(t *testing.T) {
	cases := []struct {
		json string
		want State
	}{
		{`{"state":"expected"}`, StateCreated{}},
		{`{"state":"unknown"}`, StateCreated{}},
		{`{"state": "created"}`, StateCreated{}},
		{`{"state":"validation","rack_validation":"Pending"}`, StateValidating{ValidatingState: ValidationState{Kind: ValidationPending}}},
		{`{"state":"maintenance","rack_maintenance":"Completed"}`, StateMaintenance{MaintenanceState: MaintenanceState{Kind: MaintenanceCompleted}}},
		// recovery_policy defaults to components_ready.
		{`{"state":"error","cause":"old"}`, StateError{Cause: "old", RecoveryPolicy: RecoveryComponentsReady}},
		{`{"state":"error","cause":"old","certificate_failure":null}`, StateError{Cause: "old", RecoveryPolicy: RecoveryComponentsReady}},
	}
	for _, c := range cases {
		got, err := UnmarshalState([]byte(c.json))
		if err != nil {
			t.Errorf("%s: %v", c.json, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.json, got, c.want)
		}
	}
}

// TestStateJSONRejectsUnknownShapes checks that a state this port does not
// know is an error and never read as some other state.
func TestStateJSONRejectsUnknownShapes(t *testing.T) {
	for _, raw := range []string{
		``,
		`null`,
		`"created"`,
		`[]`,
		`{}`,
		`{"state":"Created"}`,
		`{"state":"retired"}`,
		`{"state":7}`,
		`{"state":"validating"}`,
		`{"state":"validating","validating_state":"Running"}`,
		`{"state":"validating","validating_state":"InProgress"}`,
		`{"state":"validating","validating_state":{"InProgress":{}}}`,
		`{"state":"validating","validating_state":{"Pending":{"run_id":"x"}}}`,
		`{"state":"maintenance"}`,
		`{"state":"maintenance","maintenance_state":"Done"}`,
		`{"state":"maintenance","maintenance_state":{"FirmwareUpgrade":{"rack_firmware_upgrade":"Paused"}}}`,
		`{"state":"maintenance","maintenance_state":{"FirmwareUpgrade":{}}}`,
		`{"state":"maintenance","maintenance_state":{"NVOSUpdate":{"nvos_update":"start"}}}`,
		`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":"Later"}}}`,
		`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"WaitForSwitchCertificateJob":{}}}}}`,
		`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"Cycling"}}}`,
		`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PowerReset","restart_machine_ids":["not-a-machine"]}}}`,
		`{"state":"maintenance","maintenance_state":{"FirmwareUpgrade":{"rack_firmware_upgrade":"Start"},"NVOSUpdate":{"nvos_update":"Start"}}}`,
		`{"state":"error"}`,
		`{"state":"error","cause":"x","recovery_policy":"never"}`,
	} {
		if got, err := UnmarshalState([]byte(raw)); err == nil {
			t.Errorf("%s: read as %#v, want an error", raw, got)
		}
	}
}

// TestRackConfigJSON checks the `config` column form, with and without a
// maintenance request.
func TestRackConfigJSON(t *testing.T) {
	var empty RackConfig
	if err := empty.UnmarshalJSON([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	raw, _ := empty.MarshalJSON()
	const want = `{"ingestion_in_progress":false,"reprovision_requested":false,"topology_changed":false,"maintenance_requested":null,"maintenance_termination_requested":false}`
	if string(raw) != want {
		t.Fatalf("default config\n got %s\nwant %s", raw, want)
	}

	const withScope = `{"ingestion_in_progress":true,"reprovision_requested":false,"topology_changed":false,"maintenance_requested":{"machine_ids":[],"switch_ids":["sw-1"],"power_shelf_ids":[],"activities":[{"FirmwareUpgrade":{"firmware_version":null,"components":[],"force_update":false}},{"NvosUpdate":{"config_json":"{}"}},"ConfigureNmxCluster","PowerSequence"],"requested_at":"2026-12-06T13:41:13.123456Z"},"maintenance_termination_requested":false}`
	var config RackConfig
	if err := config.UnmarshalJSON([]byte(withScope)); err != nil {
		t.Fatal(err)
	}
	scope := config.MaintenanceRequested
	if scope == nil || len(scope.Activities) != 4 || scope.isFullRack() || scope.RequestedAt == nil {
		t.Fatalf("scope read as %#v", scope)
	}
	again, err := config.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal(again, &a); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(withScope), &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("config round trip\n got %s\nwant %s", again, withScope)
	}
	if err := config.UnmarshalJSON([]byte(`{"maintenance_requested":{"activities":["Reboot"]}}`)); err == nil {
		t.Fatal("unknown activity was accepted")
	}
}

// TestMaintenanceScopeStates mirrors the scope tests of
// crates/api-model/src/rack.rs and the state selection of maintenance.rs.
func TestMaintenanceScopeStates(t *testing.T) {
	activity := func(kind ActivityKind) MaintenanceActivity { return MaintenanceActivity{Kind: kind} }
	firmwareStart := MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeStart}
	nvosStart := MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateStart}
	nmxStart := MaintenanceState{Kind: MaintenanceConfigureNmxCluster, ConfigureNmxCluster: ConfigureNmxClusterState{Kind: NmxStart}}
	powerReset := MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPowerReset}
	completed := MaintenanceState{Kind: MaintenanceCompleted}

	empty := &MaintenanceScope{}
	for _, kind := range []ActivityKind{ActivityFirmwareUpgrade, ActivityNvosUpdate, ActivityConfigureNmxCluster} {
		if !empty.shouldRun(activity(kind)) {
			t.Errorf("empty scope should run %s", kind)
		}
	}
	if empty.shouldRun(activity(ActivityPowerSequence)) {
		t.Error("empty scope must not run PowerSequence")
	}

	cases := []struct {
		name       string
		activities []ActivityKind
		first      MaintenanceState
		afterFw    MaintenanceState
		afterNvos  MaintenanceState
		afterPower MaintenanceState
	}{
		{"all non-power", nil, firmwareStart, nvosStart, nmxStart, nmxStart},
		{"firmware only", []ActivityKind{ActivityFirmwareUpgrade}, firmwareStart, completed, completed, completed},
		{"nvos only", []ActivityKind{ActivityNvosUpdate}, nvosStart, nvosStart, completed, completed},
		{"nmx only", []ActivityKind{ActivityConfigureNmxCluster}, nmxStart, nmxStart, nmxStart, nmxStart},
		{"power only", []ActivityKind{ActivityPowerSequence}, powerReset, powerReset, powerReset, completed},
		{"power and nmx", []ActivityKind{ActivityPowerSequence, ActivityConfigureNmxCluster}, powerReset, powerReset, powerReset, nmxStart},
	}
	for _, c := range cases {
		scope := &MaintenanceScope{}
		for _, kind := range c.activities {
			scope.Activities = append(scope.Activities, activity(kind))
		}
		if got := firstMaintenanceState(scope); !reflect.DeepEqual(got, c.first) {
			t.Errorf("%s: first state %s, want %s", c.name, got, c.first)
		}
		if got := nextStateAfterFirmware(scope); !reflect.DeepEqual(got, c.afterFw) {
			t.Errorf("%s: after firmware %s, want %s", c.name, got, c.afterFw)
		}
		if got := nextStateAfterNvos(scope); !reflect.DeepEqual(got, c.afterNvos) {
			t.Errorf("%s: after nvos %s, want %s", c.name, got, c.afterNvos)
		}
		if got := nextStateAfterPower(scope); !reflect.DeepEqual(got, c.afterPower) {
			t.Errorf("%s: after power %s, want %s", c.name, got, c.afterPower)
		}
	}

	// next_state_if_activity_not_requested
	nmxOnly := &MaintenanceScope{Activities: []MaintenanceActivity{activity(ActivityConfigureNmxCluster)}}
	if got := nextStateIfActivityNotRequested(firmwareStart, nmxOnly); got == nil || !reflect.DeepEqual(*got, nmxStart) {
		t.Errorf("firmware not requested: got %v", got)
	}
	if got := nextStateIfActivityNotRequested(firmwareStart, empty); got != nil {
		t.Errorf("firmware requested by the empty scope: got %v", got)
	}
	if got := nextStateIfActivityNotRequested(powerReset, empty); got != nil {
		t.Errorf("PowerReset must run whatever the scope says: got %v", got)
	}
	poweringOn := MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPoweringOn}
	if got := nextStateIfActivityNotRequested(poweringOn, empty); got == nil || !reflect.DeepEqual(*got, completed) {
		t.Errorf("PoweringOn outside the scope: got %v", got)
	}
	firmwareOnly := &MaintenanceScope{Activities: []MaintenanceActivity{activity(ActivityFirmwareUpgrade)}}
	if got := nextStateIfActivityNotRequested(nmxStart, firmwareOnly); got == nil || !reflect.DeepEqual(*got, completed) {
		t.Errorf("nmx not requested: got %v", got)
	}
	if got := nextStateIfActivityNotRequested(completed, firmwareOnly); got != nil {
		t.Errorf("Completed: got %v", got)
	}
}

// TestValidationTransitions mirrors the compute_validation_transition and
// partition summary tests of validating.rs.
func TestValidationTransitions(t *testing.T) {
	vs := func(kind ValidationKind) ValidationState {
		if kind == ValidationPending {
			return ValidationState{Kind: kind}
		}
		return ValidationState{Kind: kind, RunID: "run"}
	}
	sum := func(total, pending, inProgress, validated, failed int) rackPartitionSummary {
		return rackPartitionSummary{totalPartitions: total, pending: pending, inProgress: inProgress, validated: validated, failed: failed}
	}
	none := ValidationKind("")
	cases := []struct {
		name    string
		current ValidationKind
		summary rackPartitionSummary
		want    ValidationKind
	}{
		{"in progress, nothing done", ValidationInProgress, sum(4, 2, 2, 0, 0), none},
		{"in progress, one validated", ValidationInProgress, sum(4, 0, 3, 1, 0), ValidationPartial},
		{"in progress, failure wins", ValidationInProgress, sum(4, 0, 2, 1, 1), ValidationFailedPartial},
		{"partial, all validated", ValidationPartial, sum(4, 0, 0, 4, 0), ValidationValidated},
		{"partial, a failure", ValidationPartial, sum(4, 0, 1, 2, 1), ValidationFailedPartial},
		{"partial, still running", ValidationPartial, sum(4, 0, 2, 2, 0), none},
		{"failed partial, no partitions", ValidationFailedPartial, sum(0, 0, 0, 0, 0), ValidationPending},
		{"failed partial, all failed", ValidationFailedPartial, sum(4, 0, 0, 0, 4), ValidationFailed},
		{"failed partial, recovered to validated", ValidationFailedPartial, sum(4, 0, 2, 2, 0), ValidationPartial},
		{"failed partial, recovered to running", ValidationFailedPartial, sum(4, 2, 2, 0, 0), ValidationInProgress},
		{"failed partial, recovered to idle", ValidationFailedPartial, sum(4, 4, 0, 0, 0), ValidationPending},
		{"failed partial, still failing", ValidationFailedPartial, sum(4, 0, 1, 2, 1), none},
		{"failed, all failed", ValidationFailed, sum(4, 0, 0, 0, 4), none},
		{"failed, one recovered", ValidationFailed, sum(4, 0, 1, 0, 3), ValidationFailedPartial},
		{"validated stays", ValidationValidated, sum(4, 0, 0, 4, 0), none},
		{"pending has no transition", ValidationPending, sum(4, 0, 0, 4, 0), none},
	}
	for _, c := range cases {
		got := computeValidationTransition(vs(c.current), c.summary)
		switch {
		case c.want == none && got != nil:
			t.Errorf("%s: got %v, want no transition", c.name, *got)
		case c.want != none && (got == nil || !reflect.DeepEqual(*got, vs(c.want))):
			t.Errorf("%s: got %v, want %v", c.name, got, vs(c.want))
		}
	}

	labels := func(part, run, st string) map[string]string {
		m := map[string]string{}
		if part != "" {
			m["rv.part-id"] = part
		}
		if run != "" {
			m["rv.run-id"] = run
		}
		if st != "" {
			m["rv.st"] = st
		}
		return m
	}
	partitions, err := rvPartitionsFromLabels([]map[string]string{
		labels("p1", "run", "pass"), labels("p1", "run", "pass"),
		labels("p2", "run", "pass"), labels("p2", "run", "fail"),
		labels("p3", "run", "inp"), labels("p3", "run", "idle"),
		labels("p4", "run", "idle"), labels("p4", "run", "pass"),
		labels("", "run", "pass"),      // not a participant
		labels("p5", "", "pass"),       // no run id
		labels("p6", "old-run", "bad"), // another run: skipped before its state is read
	}, "run")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := partitions.summarize(), sum(4, 1, 1, 1, 1); got != want {
		t.Errorf("summary %+v, want %+v", got, want)
	}
	if _, err := rvPartitionsFromLabels([]map[string]string{labels("p1", "run", "")}, "run"); err == nil ||
		err.Error() != "invalid state: missing required label 'rv.st'" {
		t.Errorf("missing rv.st: %v", err)
	}
	if _, err := rvPartitionsFromLabels([]map[string]string{labels("p1", "run", "done")}, "run"); err == nil ||
		err.Error() != "invalid state: unknown 'rv.st' value: 'done'" {
		t.Errorf("unknown rv.st: %v", err)
	}

	metadata := machinemodel.Metadata{Labels: map[string]string{"rv.st": "pass", "rv.run-id": "r", "rvx": "keep", "site": "a"}}
	if !stripRvLabels(&metadata) || !reflect.DeepEqual(metadata.Labels, map[string]string{"rvx": "keep", "site": "a"}) {
		t.Errorf("strip left %v", metadata.Labels)
	}
	if stripRvLabels(&metadata) {
		t.Error("second strip reported a change")
	}
}

// TestMissingComponentReport mirrors the table of component_inventory.rs.
func TestMissingComponentReport(t *testing.T) {
	caps := &RackCapabilitiesSet{Compute: RackCapability{Count: 2}, Switch: RackCapability{Count: 1}, PowerShelf: RackCapability{Count: 3}}
	if report := (rackComponentCounts{compute: 2, switches: 1, powerShelf: 3}).missingComponentReport(caps); report != nil {
		t.Errorf("complete rack: %+v", report)
	}
	if report := (rackComponentCounts{compute: 5, switches: 4, powerShelf: 9}).missingComponentReport(caps); report != nil {
		t.Errorf("more than expected: %+v", report)
	}
	report := (rackComponentCounts{compute: 0, switches: 1, powerShelf: 1}).missingComponentReport(caps)
	if report == nil || report.Source != "rack-component-inventory" || len(report.Alerts) != 2 {
		t.Fatalf("report %+v", report)
	}
	want := []struct{ target, message string }{
		{"compute", "Rack component count is below the rack profile: expected 2, found 0, missing 2"},
		{"power_shelf", "Rack component count is below the rack profile: expected 3, found 1, missing 2"},
	}
	for i, w := range want {
		alert := report.Alerts[i]
		if alert.ID != "MissingRackComponent" || alert.Target == nil || *alert.Target != w.target || alert.Message != w.message ||
			alert.InAlertSince != nil || !reflect.DeepEqual(alert.Classifications, []string{"Hardware"}) {
			t.Errorf("alert %d: %+v", i, alert)
		}
	}
}

func firmwareReport(versions map[string]string) *explorermodel.EndpointExplorationReport {
	var inventories []explorermodel.Inventory
	for id, version := range versions {
		v := version
		inventories = append(inventories, explorermodel.Inventory{ID: id, Version: &v})
	}
	return &explorermodel.EndpointExplorationReport{
		EndpointType: explorermodel.EndpointTypeBmc,
		Service:      []explorermodel.Service{{ID: "FirmwareInventory", Inventories: inventories}},
	}
}

// TestCompareTrayFirmware mirrors the compare tests of firmware_health.rs.
func TestCompareTrayFirmware(t *testing.T) {
	addr := netip.MustParseAddr("10.0.0.7")
	a := trayFirmware{deviceID: "tray-a", report: firmwareReport(map[string]string{"BMC": "1.0", "BIOS": "7"})}
	b := trayFirmware{deviceID: "tray-b", address: &addr, report: firmwareReport(map[string]string{"BMC": "1.1", "BIOS": "7"})}
	c := trayFirmware{deviceID: "tray-c", report: firmwareReport(map[string]string{"BMC": "1.0", "BIOS": "7"})}

	if got := compareTrayFirmware("switch", []trayFirmware{a}, nil); got != nil {
		t.Errorf("one tray: %+v", got)
	}
	if got := compareTrayFirmware("switch", []trayFirmware{a, c}, nil); got != nil {
		t.Errorf("equal trays: %+v", got)
	}
	got := compareTrayFirmware("switch", []trayFirmware{c, b, a}, nil)
	if len(got) != 1 {
		t.Fatalf("mismatch: %+v", got)
	}
	const message = "switch trays report different firmware for BMC: 1.0: [tray-a, tray-c]; 1.1: [tray-b (bmc ip: 10.0.0.7)]"
	if got[0].ID != "RackFirmwareMismatch" || *got[0].Target != "switch/BMC" || got[0].Message != message ||
		!reflect.DeepEqual(got[0].Classifications, []string{"Hardware"}) || got[0].InAlertSince != nil {
		t.Errorf("alert %+v", got[0])
	}

	previous := &machinemodel.HealthReport{Source: "rack-firmware", Alerts: got}
	// A tray without a report cannot prove recovery: the alert is kept.
	noReport := trayFirmware{deviceID: "tray-b"}
	kept := compareTrayFirmware("switch", []trayFirmware{a, noReport, c}, previous)
	if len(kept) != 1 || kept[0].Message != message {
		t.Errorf("kept alert: %+v", kept)
	}
	// A report with an exploration error is no evidence either.
	failed := firmwareReport(map[string]string{"BMC": "1.0", "BIOS": "7"})
	failed.LastExplorationError = &explorermodel.EndpointExplorationError{}
	kept = compareTrayFirmware("switch", []trayFirmware{a, {deviceID: "tray-b", report: failed}}, previous)
	if len(kept) != 1 {
		t.Errorf("exploration error: %+v", kept)
	}
	// Blank versions are not versions.
	blank := trayFirmware{deviceID: "tray-b", report: firmwareReport(map[string]string{"BMC": "  ", "BIOS": "7"})}
	if got := compareTrayFirmware("switch", []trayFirmware{a, blank}, nil); got != nil {
		t.Errorf("blank version: %+v", got)
	}
	// All trays report the same version again: recovered.
	fixed := trayFirmware{deviceID: "tray-b", report: firmwareReport(map[string]string{"BMC": "1.0", "BIOS": "7"})}
	if got := compareTrayFirmware("switch", []trayFirmware{a, fixed, c}, previous); got != nil {
		t.Errorf("recovered: %+v", got)
	}
	// Alerts of another tray type are not this type's.
	if got := compareTrayFirmware("compute", []trayFirmware{a, noReport}, previous); got != nil {
		t.Errorf("other type: %+v", got)
	}
}

// TestRackAggregateHealth checks derive_rack_aggregate_health and the
// firmware mismatch summary.
func TestRackAggregateHealth(t *testing.T) {
	target := func(s string) *string { return &s }
	sources := machinemodel.HealthReportSources{Merges: map[string]machinemodel.HealthReport{
		"rack-firmware": {Source: "rack-firmware", Alerts: []machinemodel.HealthProbeAlert{
			{ID: "RackFirmwareMismatch", Target: target("switch/BMC"), Message: "m2", Classifications: []string{"Hardware"}},
			{ID: "RackFirmwareMismatch", Target: target("compute/BIOS"), Message: "m1", Classifications: []string{"Hardware"}},
		}},
		"rack-component-inventory": {Source: "rack-component-inventory", Alerts: []machinemodel.HealthProbeAlert{
			{ID: "MissingRackComponent", Target: target("compute"), Message: "short", Classifications: []string{"Hardware"}},
		}},
	}}
	aggregate := deriveRackAggregateHealth(sources)
	if aggregate.Source != "rack-aggregate-health" || aggregate.ObservedAt == nil || len(aggregate.Alerts) != 2 {
		t.Fatalf("aggregate %+v", aggregate)
	}
	missing, mismatch := aggregate.Alerts[0], aggregate.Alerts[1]
	if missing.ID != "MissingRackComponent" || *missing.Target != "compute" {
		t.Errorf("first alert %+v", missing)
	}
	if mismatch.ID != "RackFirmwareMismatch" || mismatch.Target != nil ||
		mismatch.Message != "Firmware version mismatch in 2 rack component(s):\nm1\nm2" ||
		!reflect.DeepEqual(mismatch.Classifications, []string{"Hardware"}) {
		t.Errorf("summary alert %+v", mismatch)
	}

	replace := machinemodel.HealthReport{Source: "override"}
	sources.Replace = &replace
	if got := deriveRackAggregateHealth(sources); got.Source != "override" || len(got.Alerts) != 0 {
		t.Errorf("replace: %+v", got)
	}
}

// TestRackProfiles checks the shipped profiles and the profile decoder.
func TestRackProfiles(t *testing.T) {
	profiles := DefaultRackProfiles()
	if len(profiles) != 14 {
		t.Fatalf("%d shipped profiles, want 14", len(profiles))
	}
	for id, profile := range profiles {
		caps := profile.RackCapabilities
		if caps.Compute.Count != 16 || caps.Switch.Count != 9 || profile.FirmwareObject != nil {
			t.Errorf("%s: %+v", id, caps)
		}
	}
	if got := profiles["NVL72"].RackCapabilities.PowerShelf.Count; got != 8 {
		t.Errorf("NVL72 power shelves: %d", got)
	}

	profile, err := ParseRackProfile(json.RawMessage(`{"rack_capabilities":{"compute":{"count":2},"switch":{"count":1},"power_shelf":{"count":0}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if caps := profile.RackCapabilities; caps.Compute.Count != 2 || caps.Switch.Count != 1 || caps.PowerShelf.Count != 0 {
		t.Errorf("parsed %+v", caps)
	}
	for _, bad := range []string{
		`{}`,
		`{"rack_capabilities":{"compute":{"count":2},"switch":{"count":1}}}`,
		`{"rack_capabilities":{"compute":{"count":2},"switch":{"count":1},"power_shelf":{"count":0}},"surprise":1}`,
		`{"rack_capabilities":{"compute":{"count":-1},"switch":{"count":1},"power_shelf":{"count":0}}}`,
	} {
		if _, err := ParseRackProfile(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// TestDefaultConfig checks the defaults a site without the sections gets.
func TestDefaultConfig(t *testing.T) {
	site := DefaultSiteConfig()
	if site.RackValidationConfig.Enabled || site.Rms.APIURL != nil || !site.Rms.EnforceTLS || site.Rms.ScaleUpFabricManagerAPIVersion != "v2" {
		t.Errorf("site defaults %+v", site)
	}
	if got := DefaultConfig().Controller.MaxConcurrency; got != 10 {
		t.Errorf("max concurrency %d", got)
	}
	if ObjectTypeForMetrics != "carbide_racks" || IterationIDTableName != "rack_controller_iteration_ids" ||
		QueuedObjectsTableName != "rack_controller_queued_objects" || LogSpanControllerName != "rack_controller" {
		t.Error("controller names differ from Core's")
	}
}
