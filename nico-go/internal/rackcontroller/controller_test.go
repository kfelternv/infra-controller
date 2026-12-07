package rackcontroller

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

const (
	switchCreated = `{"state":"created"}`
	switchReady   = `{"state":"ready"}`
	switchError   = `{"state":"error","cause":"broken"}`
	shelfReady    = `{"state":"ready"}`
	shelfError    = `{"state":"error","cause":"broken"}`
)

func maintenanceState(m MaintenanceState) State { return StateMaintenance{MaintenanceState: m} }

var (
	firmwareStartState = maintenanceState(MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeStart})
	nvosStartState     = maintenanceState(MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateStart})
	nmxStartState      = maintenanceState(MaintenanceState{Kind: MaintenanceConfigureNmxCluster, ConfigureNmxCluster: ConfigureNmxClusterState{Kind: NmxStart}})
	completedState     = maintenanceState(MaintenanceState{Kind: MaintenanceCompleted})
	pendingState       = StateValidating{ValidatingState: ValidationState{Kind: ValidationPending}}
)

const notPortedPrefix = "failed to advance state: not ported to nico-go: crates/rack-controller/src/maintenance.rs::"

// alertTargets returns the targets of the rack's stored report of source.
func alertTargets(rack *Rack, source string) []string {
	report, ok := rack.HealthReports.Merges[source]
	if !ok {
		return nil
	}
	out := []string{}
	for _, alert := range report.Alerts {
		out = append(out, *alert.Target)
	}
	return out
}

// Mirrors test_expected_no_definition_stays_parked and
// test_component_health_preserves_unresolved_profile: a rack without a known
// profile waits in Created and its component health is left alone.
func TestCreatedWithoutProfileWaits(t *testing.T) {
	f := newFixture(t)
	for _, profile := range []string{"", "RK_NO_SUCH_PROFILE"} {
		r := f.newRack(profile, StateCreated{}, "")
		f.exec(`UPDATE racks SET health_reports = '{"merges":{"rack-component-inventory":{"source":"rack-component-inventory","observed_at":null,"successes":[],"alerts":[{"id":"MissingRackComponent","target":"switch","in_alert_since":"2026-01-01T00:00:00Z","message":"old","classifications":["Hardware"]}]}}}'::jsonb WHERE id = $1`, r.id.String())
		got := r.run()
		r.wantState(got, StateCreated{})
		r.wantWait(got, "no or unknown rack_profile_id")
		if targets := alertTargets(got, componentInventoryHealthSource); !reflect.DeepEqual(targets, []string{"switch"}) {
			t.Errorf("profile %q: stored component health changed: %v", profile, targets)
		}
		if n := scalar[int](f, "SELECT count(*) FROM rack_health_history WHERE object_id = $1", r.id.String()); n != 1 {
			t.Errorf("profile %q: %d health history rows, want 1", profile, n)
		}
	}
}

// Mirrors test_created_waits_for_missing_switches,
// test_missing_component_health_is_persisted_only_on_rack,
// test_missing_component_health_clears_after_recovery and
// test_ingestion_ignores_compute_and_power_shelf_counts.
func TestCreatedWaitsForSwitches(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateCreated{}, "")

	got := r.run()
	r.wantState(got, StateCreated{})
	r.wantWait(got, "waiting for switches: switch=0/2")
	if targets := alertTargets(got, componentInventoryHealthSource); !reflect.DeepEqual(targets, []string{"compute", "switch", "power_shelf"}) {
		t.Fatalf("component health targets %v", targets)
	}
	report := got.HealthReports.Merges[componentInventoryHealthSource]
	since := report.Alerts[1].InAlertSince
	if since == nil || report.Alerts[1].Message != "Rack component count is below the rack profile: expected 2, found 0, missing 2" {
		t.Fatalf("switch alert %+v", report.Alerts[1])
	}

	// One switch, and one that is marked deleted and does not count.
	r.addSwitch(switchCreated)
	deleted := r.addSwitch(switchCreated)
	f.exec("UPDATE switches SET deleted = now() WHERE id = $1", deleted)
	got = r.run()
	r.wantState(got, StateCreated{})
	r.wantWait(got, "waiting for switches: switch=1/2")
	report = got.HealthReports.Merges[componentInventoryHealthSource]
	if report.Alerts[1].Message != "Rack component count is below the rack profile: expected 2, found 1, missing 1" ||
		report.Alerts[1].InAlertSince == nil || !report.Alerts[1].InAlertSince.Equal(*since) {
		t.Fatalf("switch alert after one switch %+v (first raised %v)", report.Alerts[1], since)
	}

	// The second switch: enough switches whatever the compute and power
	// shelf counts are.
	r.addSwitch(switchCreated)
	got = r.run()
	r.wantState(got, StateDiscovering{})
	r.wantOutcome(got, statecontroller.OutcomeTransition)
	if targets := alertTargets(got, componentInventoryHealthSource); !reflect.DeepEqual(targets, []string{"compute", "power_shelf"}) {
		t.Fatalf("component health targets after switches arrived %v", targets)
	}

	// Compute and power shelf arrive: the stored report is removed.
	r.addMachine()
	r.addMachine()
	r.addPowerShelf(shelfReady)
	got = r.run()
	if _, ok := got.HealthReports.Merges[componentInventoryHealthSource]; ok {
		t.Fatalf("component health not cleared: %+v", got.HealthReports)
	}
	history := scalar[string](f, "SELECT health::text FROM rack_health_history WHERE object_id = $1 ORDER BY id DESC LIMIT 1", r.id.String())
	if !strings.Contains(history, `"alerts": []`) || !strings.Contains(history, "rack-aggregate-health") {
		t.Errorf("last health history row %s", history)
	}
}

// Mirrors test_expected_more_discovered_than_expected_transitions.
func TestCreatedWithMoreSwitchesThanExpected(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateCreated{}, "")
	for i := 0; i < 3; i++ {
		r.addSwitch(switchCreated)
	}
	r.wantState(r.run(), StateDiscovering{})
}

// Mirrors test_discovering_waits_for_missing_switches and
// test_discovering_empty_rack_transitions_to_maintenance.
func TestDiscovering(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateDiscovering{}, "")
	f.exec(`UPDATE racks SET firmware_upgrade_job = '{"job_id":"old","firmware_id":null,"status":null,"started_at":null,"completed_at":null}'::jsonb WHERE id = $1`, r.id.String())
	a := r.addSwitch(switchCreated)
	b := r.addSwitch(switchReady)

	got := r.run()
	r.wantState(got, StateDiscovering{})
	r.wantWait(got, "waiting for switches ready: switch=1/2")
	if got.Config.IngestionInProgress || got.FirmwareUpgradeJob == nil {
		t.Fatalf("a waiting rack was changed: %+v job %v", got.Config, got.FirmwareUpgradeJob)
	}

	r.setSwitchState(a, switchReady)
	_ = b
	before := got.ControllerState.Version
	got = r.run()
	r.wantState(got, firmwareStartState)
	if !got.Config.IngestionInProgress {
		t.Error("ingestion_in_progress not set")
	}
	if got.FirmwareUpgradeJob != nil {
		t.Errorf("previous firmware job kept: %+v", got.FirmwareUpgradeJob)
	}
	if !strings.HasPrefix(before.String(), "V1-") || !strings.HasPrefix(got.ControllerState.Version.String(), "V2-") {
		t.Errorf("state version %s after %s", got.ControllerState.Version, before)
	}

	// A profile without switches needs none.
	f2 := newFixture(t)
	f2.site.RackProfiles["RK_EMPTY"] = RackProfile{}
	empty := f2.newRack("RK_EMPTY", StateDiscovering{}, "")
	empty.wantState(empty.run(), firmwareStartState)
}

// The path of a rack on a site without RMS and without a component manager,
// from Created on: it ends in Error and waits there.
func TestIngestionWithoutBackendsEndsInError(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateCreated{}, "")
	a, b := r.addSwitch(switchCreated), r.addSwitch(switchCreated)

	r.wantState(r.run(), StateDiscovering{})
	r.wantWait(r.run(), "waiting for switches ready: switch=0/2")
	r.setSwitchState(a, switchReady)
	r.setSwitchState(b, switchReady)
	r.wantState(r.run(), firmwareStartState)
	r.wantState(r.run(), nvosStartState)
	r.wantState(r.run(), nmxStartState)

	want := StateError{Cause: "component manager not configured", RecoveryPolicy: RecoveryMaintenanceRequestRequired}
	got := r.run()
	r.wantState(got, want)
	if !got.Config.IngestionInProgress {
		t.Error("ingestion_in_progress was cleared")
	}
	for i := 0; i < 2; i++ {
		got = r.run()
		r.wantState(got, want)
		r.wantWait(got, "rack maintenance failed: component manager not configured")
	}
	if got.ControllerState.Version.String()[:3] != "V6-" {
		t.Errorf("state version %s, want the sixth", got.ControllerState.Version)
	}

	wantHistory := []string{
		`{"state": "discovering"}`,
		`{"state": "maintenance", "maintenance_state": {"FirmwareUpgrade": {"rack_firmware_upgrade": "Start"}}}`,
		`{"state": "maintenance", "maintenance_state": {"NVOSUpdate": {"nvos_update": "Start"}}}`,
		`{"state": "maintenance", "maintenance_state": {"ConfigureNmxCluster": {"configure_nmx_cluster": "Start"}}}`,
		`{"cause": "component manager not configured", "state": "error", "recovery_policy": "maintenance_request_required"}`,
	}
	if history := r.history(); !reflect.DeepEqual(history, wantHistory) {
		t.Errorf("history\n got %q\nwant %q", history, wantHistory)
	}

	// An operator maintenance request is the only way out of this Error.
	r.setConfig(`{"ingestion_in_progress":true,"maintenance_requested":{"activities":["ConfigureNmxCluster"]}}`)
	r.wantState(r.run(), nmxStartState)
	got = r.run()
	r.wantState(got, want)
	if got.Config.MaintenanceRequested != nil {
		t.Errorf("maintenance_requested kept after the failure: %+v", got.Config.MaintenanceRequested)
	}
}

// Mirrors test_firmware_upgrade_start_skips_without_json and
// test_profile_sot_removal_errors_when_switch_waits_for_nvos.
func TestNvosStartWithSwitchWaitingForNvos(t *testing.T) {
	f := newFixture(t)
	const waiting = `{"state":"reprovisioning","reprovisioning_state":"WaitingForNVOSUpgrade"}`

	// A switch waiting on another initiator's request does not count.
	other := f.newRack(testProfile, nvosStartState, "")
	sw := other.addSwitch(waiting)
	f.exec(`UPDATE switches SET switch_reprovisioning_requested = '{"requested_at":"2026-12-06T00:00:00Z","initiator":"operator","activities":[]}'::jsonb WHERE id = $1`, sw)
	other.wantState(other.run(), nmxStartState)

	r := f.newRack(testProfile, nvosStartState, "")
	sw = r.addSwitch(waiting)
	f.exec(`UPDATE switches SET switch_reprovisioning_requested = $1::jsonb WHERE id = $2`,
		`{"requested_at":"2026-12-06T00:00:00Z","initiator":"rack-`+r.id.String()+`","activities":[]}`, sw)
	r.wantState(r.run(), StateError{
		Cause:          "rack profile firmware object is unavailable while a selected switch is waiting for NVOS update",
		RecoveryPolicy: RecoveryMaintenanceRequestRequired,
	})
}

// Mirrors test_maintenance_completed_transitions_to_validation, with rack
// validation disabled as it is by default: the rack goes on to Ready.
func TestMaintenanceCompletedToReady(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, completedState, `{"ingestion_in_progress":true}`)
	m1, m2 := r.addMachine(), r.addMachine()
	f.setLabels(m1, map[string]string{"rv.run-id": "old", "rv.st": "pass", "site": "keep"})
	f.setLabels(m2, map[string]string{"owner": "x"})
	v2 := scalar[string](f, "SELECT version FROM machines WHERE id = $1", m2.String())

	got := r.run()
	r.wantState(got, pendingState)
	if got.Config.IngestionInProgress || got.Config.MaintenanceRequested != nil {
		t.Errorf("config after Completed: %+v", got.Config)
	}
	if labels := f.labels(m1); !reflect.DeepEqual(labels, map[string]string{"site": "keep"}) {
		t.Errorf("labels of m1: %v", labels)
	}
	if got := scalar[string](f, "SELECT version FROM machines WHERE id = $1", m2.String()); got != v2 {
		t.Errorf("machine without rv labels was rewritten: version %s, was %s", got, v2)
	}

	got = r.run()
	r.wantState(got, StateReady{})
	got = r.run()
	r.wantState(got, StateReady{})
	r.wantWait(got, "rack is ready, no maintenance requested")
}

// The rack validation path with validation enabled: the rv.* labels the
// validation service writes drive Validating to Ready.
func TestValidatingWithLabels(t *testing.T) {
	f := newFixture(t)
	f.site.RackValidationConfig.Enabled = true
	r := f.newRack(testProfile, pendingState, "")
	m1, m2 := r.addMachine(), r.addMachine()
	vs := func(kind ValidationKind) State {
		return StateValidating{ValidatingState: ValidationState{Kind: kind, RunID: "run-7"}}
	}
	set := func(st1, st2 string) {
		f.setLabels(m1, map[string]string{"rv.part-id": "p1", "rv.run-id": "run-7", "rv.st": st1})
		f.setLabels(m2, map[string]string{"rv.part-id": "p2", "rv.run-id": "run-7", "rv.st": st2})
	}

	got := r.run()
	r.wantState(got, pendingState)
	r.wantOutcome(got, statecontroller.OutcomeDoNothing)

	set("inp", "idle")
	r.wantState(r.run(), vs(ValidationInProgress))
	got = r.run()
	r.wantState(got, vs(ValidationInProgress))
	r.wantOutcome(got, statecontroller.OutcomeDoNothing)

	set("pass", "inp")
	r.wantState(r.run(), vs(ValidationPartial))
	set("pass", "fail")
	r.wantState(r.run(), vs(ValidationFailedPartial))
	set("fail", "fail")
	r.wantState(r.run(), vs(ValidationFailed))
	got = r.run()
	r.wantState(got, vs(ValidationFailed))
	r.wantOutcome(got, statecontroller.OutcomeDoNothing)

	set("fail", "pass")
	r.wantState(r.run(), vs(ValidationFailedPartial))
	set("pass", "pass")
	r.wantState(r.run(), vs(ValidationPartial))
	r.wantState(r.run(), vs(ValidationValidated))
	r.wantState(r.run(), StateReady{})

	// A label value the handler does not know stops the rack with Core's
	// error.
	bad := f.newRack(testProfile, vs(ValidationInProgress), "")
	m := bad.addMachine()
	f.setLabels(m, map[string]string{"rv.part-id": "p1", "rv.run-id": "run-7", "rv.st": "done"})
	got = bad.run()
	bad.wantState(got, vs(ValidationInProgress))
	bad.wantError(got, "invalid state: unknown 'rv.st' value: 'done'")
}

// Mirrors test_ready_with_all_healthy_components_waits,
// test_ready_with_failed_switch_transitions_to_error,
// test_ready_with_failed_power_shelf_transitions_to_error,
// test_component_error_refreshes_machine_failures and
// test_error_recovers_to_ready_when_all_components_ready.
func TestReadyAndComponentErrors(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateReady{}, "")
	sw1, sw2 := r.addSwitch(switchReady), r.addSwitch(switchReady)
	ps := r.addPowerShelf(shelfReady)
	host := r.addMachine()

	got := r.run()
	r.wantState(got, StateReady{})
	r.wantWait(got, "rack is ready, no maintenance requested")

	r.setSwitchState(sw1, switchError)
	cause := "component(s) reported terminal failure: 1 switch(es) in Error: [" + sw1 + "]"
	r.wantState(r.run(), StateError{Cause: cause, RecoveryPolicy: RecoveryComponentsReady})
	got = r.run()
	r.wantWait(got, "rack in error state: "+cause)

	// The failure set changes: the cause is refreshed.
	r.setSwitchState(sw2, switchError)
	f.exec("UPDATE power_shelves SET controller_state = $1::jsonb WHERE id = $2", shelfError, ps)
	f.exec(`UPDATE machines SET controller_state = '{"state":"failed","details":{"cause":"noerror","failed_at":"2024-01-02T03:04:05Z","source":"scout"},"machine_id":"`+host.String()+`"}'::jsonb WHERE id = $1`, host.String())
	ids := []string{sw1, sw2}
	if ids[0] > ids[1] {
		ids[0], ids[1] = ids[1], ids[0]
	}
	cause = "component(s) reported terminal failure: 2 switch(es) in Error: [" + ids[0] + ", " + ids[1] +
		"]; 1 power shelf/shelves in Error: [" + ps + "]; 1 machine(s) in Failed: [" + host.String() + "]"
	r.wantState(r.run(), StateError{Cause: cause, RecoveryPolicy: RecoveryComponentsReady})

	// Everything recovers: back to Ready.
	r.setSwitchState(sw1, switchReady)
	r.setSwitchState(sw2, switchReady)
	f.exec("UPDATE power_shelves SET controller_state = $1::jsonb WHERE id = $2", shelfReady, ps)
	f.exec(`UPDATE machines SET controller_state = '{"state":"ready"}'::jsonb WHERE id = $1`, host.String())
	r.wantState(r.run(), StateReady{})
}

// Mirrors test_ready_topology_changed_transitions_to_discovering and
// test_ready_reprovision_requested_transitions_to_maintenance.
func TestReadyConfigFlags(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateReady{}, `{"topology_changed":true}`)
	got := r.run()
	r.wantState(got, StateDiscovering{})
	if got.Config.TopologyChanged {
		t.Error("topology_changed not cleared")
	}

	r = f.newRack(testProfile, StateReady{},
		`{"reprovision_requested":true,"ingestion_in_progress":true,"maintenance_requested":{"activities":["ConfigureNmxCluster"]}}`)
	got = r.run()
	r.wantState(got, firmwareStartState)
	if got.Config.ReprovisionRequested || got.Config.IngestionInProgress || got.Config.MaintenanceRequested != nil {
		t.Errorf("config after reprovision: %+v", got.Config)
	}

	// An on-demand request enters at the first requested activity and keeps
	// the request.
	r = f.newRack(testProfile, StateReady{}, `{"maintenance_requested":{"activities":["ConfigureNmxCluster"]}}`)
	got = r.run()
	r.wantState(got, nmxStartState)
	if got.Config.MaintenanceRequested == nil {
		t.Error("maintenance_requested cleared on entry")
	}
}

// Mirrors test_rack_deletion_with_state_controller.
func TestDeletion(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateReady{}, "")
	if _, err := MarkAsDeleted(bg, f.pool, r.id); err != nil {
		t.Fatal(err)
	}
	got := r.run()
	r.wantState(got, StateDeleting{})
	got = r.run()
	r.wantState(got, StateDeleting{})
	r.wantWait(got, "rack is being deleted")
	if got.Deleted == nil {
		t.Error("deleted not set")
	}
	ids, err := (&IO{}).ListObjects(bg, f.pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == r.id {
			t.Error("a deleted rack is listed for periodic handling")
		}
	}
	live := f.newRack(testProfile, StateReady{}, "")
	ids, _ = (&IO{}).ListObjects(bg, f.pool)
	found := false
	for _, id := range ids {
		found = found || id == live.id
	}
	if !found {
		t.Error("a live rack is not listed")
	}
}

// The None branches of the backends and the stubbed states, as Core has
// them. Mirrors test_configure_nmx_cluster_waits_when_component_manager_is_missing_while_polling
// and test_configure_nmx_cluster_retired_sub_state_transitions_to_error.
func TestMaintenanceWithoutBackends(t *testing.T) {
	f := newFixture(t)
	nmx := func(kind NmxKind, job string) State {
		return maintenanceState(MaintenanceState{Kind: MaintenanceConfigureNmxCluster, ConfigureNmxCluster: ConfigureNmxClusterState{Kind: kind, JobID: job}})
	}
	maintenanceError := func(cause string) State {
		return StateError{Cause: cause, RecoveryPolicy: RecoveryMaintenanceRequestRequired}
	}
	const powerScope = `{"maintenance_requested":{"activities":["PowerSequence"]}}`
	const nvosJob = `{"job_id":"j","firmware_id":"f","image_filename":"i","local_file_path":"p","version":null,"status":null,"started_at":null,"completed_at":null,"switches":[]}`
	cases := []struct {
		name    string
		state   State
		config  string
		nvosJob string
		want    State
		wait    string
	}{
		{"switch certificate job", nmx(NmxWaitForSwitchCertificateJob, "job-1"), "", "", nil,
			"Unable to poll switch certificate job job-1: component manager not configured"},
		{"primary switch certificate job", nmx(NmxWaitForPrimarySwitchCertificateJob, "job-2"), "", "", nil,
			"Unable to poll switch certificate job job-2: component manager not configured"},
		{"fabric manager job", nmx(NmxWaitForScaleUpFabricManagerJob, "job-3"), "", "", maintenanceError("component manager not configured"), ""},
		{"retired sub-state", nmx(NmxConfigureScaleUpFabricManager, ""), "", "",
			maintenanceError("rack is persisted in ConfigureNmxCluster(ConfigureScaleUpFabricManager), a sub-state this version does not run; maintenance cannot resume and the rack requires manual intervention"), ""},
		{"retired ConfigureCertificates", nmx(NmxConfigureCertificates, ""), "", "",
			maintenanceError("rack is persisted in ConfigureNmxCluster(ConfigureCertificates), a sub-state this version does not run; maintenance cannot resume and the rack requires manual intervention"), ""},
		{"nmx with a scope without switches", nmxStartState,
			`{"maintenance_requested":{"power_shelf_ids":["ps-1"],"activities":["ConfigureNmxCluster"]}}`, "", completedState, ""},
		{"powering on", maintenanceState(MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPoweringOn}), powerScope, "", completedState, ""},
		{"powering off", maintenanceState(MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPoweringOff}), powerScope, "", nil,
			"power sequence (off) in progress"},
		{"powering off outside the scope", maintenanceState(MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPoweringOff}), "", "", completedState, ""},
		{"firmware wait without a job", maintenanceState(MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeWaitForComplete}), "", "", nil,
			"firmware upgrade: no job recorded yet"},
		{"nvos wait without a job", maintenanceState(MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateWaitForComplete}), "", "", nil,
			"nvos update: no job recorded yet"},
		{"nvos wait with a job", maintenanceState(MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateWaitForComplete}), "", nvosJob,
			maintenanceError("RMS client not configured"), ""},
		{"firmware request without JSON", firmwareStartState,
			`{"maintenance_requested":{"activities":[{"FirmwareUpgrade":{"firmware_version":" ","components":[],"force_update":false}}]}}`, "",
			maintenanceError("firmware-upgrade rack maintenance requires SOT JSON and access token"), ""},
		{"firmware not requested", firmwareStartState, `{"maintenance_requested":{"activities":["ConfigureNmxCluster"]}}`, "", nmxStartState, ""},
		{"nvos with a scope without switches", nvosStartState,
			`{"maintenance_requested":{"power_shelf_ids":["ps-1"],"activities":[]}}`, "", nmxStartState, ""},
	}
	for _, c := range cases {
		r := f.newRack(testProfile, c.state, c.config)
		if c.nvosJob != "" {
			f.exec("UPDATE racks SET nvos_update_job = $1::jsonb WHERE id = $2", c.nvosJob, r.id.String())
		}
		got := r.run()
		if c.want == nil {
			if !reflect.DeepEqual(got.ControllerState.Value, c.state) {
				t.Errorf("%s: state %s, want unchanged", c.name, got.ControllerState.Value)
			}
			if o := got.ControllerStateOutcome; o == nil || o.Outcome != statecontroller.OutcomeWait || o.Reason != c.wait {
				t.Errorf("%s: outcome %+v, want wait %q", c.name, o, c.wait)
			}
			continue
		}
		if !reflect.DeepEqual(got.ControllerState.Value, c.want) {
			t.Errorf("%s: state %s, want %s (outcome %+v)", c.name, got.ControllerState.Value, c.want, got.ControllerStateOutcome)
		}
		if _, isError := c.want.(StateError); isError && got.Config.MaintenanceRequested != nil {
			t.Errorf("%s: maintenance_requested kept after the failure", c.name)
		}
	}
}

// Every branch that is not ported stops the rack in its state with an error
// that names the Rust function; nothing is written.
func TestNotPortedBranches(t *testing.T) {
	const firmwareJob = `{"job_id":"j","firmware_id":null,"status":null,"started_at":null,"completed_at":null}`
	const nvosJob = `{"job_id":"j","firmware_id":"f","image_filename":"i","local_file_path":"p","version":null,"status":null,"started_at":null,"completed_at":null,"switches":[]}`
	type backends struct{ nvos bool }
	cases := []struct {
		name        string
		profile     string
		state       State
		config      string
		firmwareJob string
		nvosJob     string
		backends    backends
		want        string
	}{
		{"termination latch", testProfile, firmwareStartState, `{"maintenance_termination_requested":true}`, "", "", backends{},
			"terminate_active_rack_maintenance"},
		{"profile firmware object", "RK_WITH_FIRMWARE", firmwareStartState, "", "", "", backends{},
			"configured_profile_firmware_object_json"},
		{"profile firmware object in nvos", "RK_WITH_FIRMWARE", nvosStartState, "", "", "", backends{},
			"configured_profile_firmware_object_json"},
		{"firmware request with JSON", testProfile, firmwareStartState,
			`{"maintenance_requested":{"activities":[{"FirmwareUpgrade":{"firmware_version":"{}","components":[],"force_update":false}}]}}`, "", "", backends{},
			"handle_maintenance_inner FirmwareUpgrade(Start)"},
		{"firmware wait with a job", testProfile, maintenanceState(MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeWaitForComplete}),
			"", firmwareJob, "", backends{}, "handle_maintenance_inner FirmwareUpgrade(WaitForComplete)"},
		{"explicit nvos request", testProfile, nvosStartState,
			`{"maintenance_requested":{"activities":[{"NvosUpdate":{"config_json":"{}"}}]}}`, "", "", backends{},
			"handle_maintenance_inner NVOSUpdate(Start)"},
		{"nvos wait with a manager", testProfile, maintenanceState(MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateWaitForComplete}),
			"", "", nvosJob, backends{nvos: true}, "handle_maintenance_inner NVOSUpdate(WaitForComplete)"},
		{"operator nvos request result", testProfile, nvosStartState,
			`{"maintenance_requested":{"activities":[],"requested_at":"2026-12-06T13:41:13Z"}}`, "", "", backends{},
			"handle_maintenance (recording the result of an operator NVOS update request"},
		{"completed during ingestion with a firmware job", testProfile, completedState, `{"ingestion_in_progress":true}`, firmwareJob, "", backends{},
			"reconcile_ingestion_firmware_machines"},
	}
	for _, c := range cases {
		f := newFixture(t)
		f.site.RackProfiles["RK_WITH_FIRMWARE"] = RackProfile{FirmwareObject: &RackFirmwareObjectConfig{URL: "http://127.0.0.1:1/sot.json"}}
		if c.backends.nvos {
			f.services.NvosUpdateManager = struct{}{}
		}
		r := f.newRack(c.profile, c.state, c.config)
		if c.firmwareJob != "" {
			f.exec("UPDATE racks SET firmware_upgrade_job = $1::jsonb WHERE id = $2", c.firmwareJob, r.id.String())
		}
		if c.nvosJob != "" {
			f.exec("UPDATE racks SET nvos_update_job = $1::jsonb WHERE id = $2", c.nvosJob, r.id.String())
		}
		before := r.load()
		got := r.run()
		o := got.ControllerStateOutcome
		if o == nil || o.Outcome != statecontroller.OutcomeError || !strings.HasPrefix(o.Err, notPortedPrefix+c.want) {
			t.Errorf("%s: outcome %+v, want an error starting %q", c.name, o, notPortedPrefix+c.want)
			continue
		}
		if !reflect.DeepEqual(got.ControllerState, before.ControllerState) {
			t.Errorf("%s: state changed to %s", c.name, got.ControllerState.Value)
		}
		a, _ := got.Config.MarshalJSON()
		b, _ := before.Config.MarshalJSON()
		if string(a) != string(b) {
			t.Errorf("%s: config changed to %s", c.name, a)
		}
		if len(r.history()) != 0 {
			t.Errorf("%s: a history row was written", c.name)
		}
	}
}

// Mirrors test_rack_firmware_health_lifecycle for switches: a firmware
// mismatch between the rack's switches is stored on the rack and cleared
// when the versions agree again.
func TestFirmwareHealthLifecycle(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, StateReady{}, "")
	sw1, sw2 := r.addSwitch(switchReady), r.addSwitch(switchReady)
	ip1 := f.addSwitchBMC(sw1, map[string]string{"BMC": "1.0"})
	ip2 := f.addSwitchBMC(sw2, map[string]string{"BMC": "2.0"})

	got := r.run()
	r.wantState(got, StateReady{})
	report, ok := got.HealthReports.Merges[firmwareHealthSource]
	if !ok || len(report.Alerts) != 1 {
		t.Fatalf("firmware health %+v", got.HealthReports)
	}
	devices := map[string]string{"1.0": sw1 + " (bmc ip: " + ip1.String() + ")", "2.0": sw2 + " (bmc ip: " + ip2.String() + ")"}
	wantMessage := "switch trays report different firmware for BMC: 1.0: [" + devices["1.0"] + "]; 2.0: [" + devices["2.0"] + "]"
	alert := report.Alerts[0]
	if alert.ID != "RackFirmwareMismatch" || *alert.Target != "switch/BMC" || alert.Message != wantMessage || alert.InAlertSince == nil {
		t.Fatalf("alert %+v\nwant message %s", alert, wantMessage)
	}
	var history struct {
		Source string `json:"source"`
		Alerts []struct {
			ID      string  `json:"id"`
			Target  *string `json:"target"`
			Message string  `json:"message"`
		} `json:"alerts"`
	}
	raw := scalar[string](f, "SELECT health::text FROM rack_health_history WHERE object_id = $1 ORDER BY id DESC LIMIT 1", r.id.String())
	if err := json.Unmarshal([]byte(raw), &history); err != nil {
		t.Fatal(err)
	}
	var summary string
	for _, a := range history.Alerts {
		if a.ID == "RackFirmwareMismatch" && a.Target == nil {
			summary = a.Message
		}
	}
	if history.Source != "rack-aggregate-health" || summary != "Firmware version mismatch in 1 rack component(s):\n"+wantMessage {
		t.Errorf("health history %s", raw)
	}

	// An endpoint waiting for an explorer refresh is no evidence: kept.
	f.exec("UPDATE explored_endpoints SET waiting_for_explorer_refresh = true WHERE address = $1::inet", ip2.String())
	f.setFirmware(ip2, map[string]string{"BMC": "1.0"}, false)
	got = r.run()
	kept := got.HealthReports.Merges[firmwareHealthSource]
	if len(kept.Alerts) != 1 || !kept.Alerts[0].InAlertSince.Equal(*alert.InAlertSince) {
		t.Fatalf("alert not kept: %+v", kept)
	}

	f.exec("UPDATE explored_endpoints SET waiting_for_explorer_refresh = false WHERE address = $1::inet", ip2.String())
	got = r.run()
	if _, ok := got.HealthReports.Merges[firmwareHealthSource]; ok {
		t.Fatalf("firmware health not cleared: %+v", got.HealthReports)
	}
}

// rack::update: the cm_actions record of an operator request, and the
// maintenance termination latch. Mirrors
// test_rack_maintenance_termination_latch_blocks_maintenance_transition_and_stale_config_write
// and test_stale_rack_maintenance_termination_latch_does_not_block_non_maintenance_transition.
func TestUpdateAndTerminationLatch(t *testing.T) {
	f := newFixture(t)
	update := func(r *testRack, config string) *Rack {
		t.Helper()
		var c RackConfig
		if err := c.UnmarshalJSON([]byte(config)); err != nil {
			t.Fatal(err)
		}
		tx, err := f.pool.BeginTx(bg, nil)
		if err != nil {
			t.Fatal(err)
		}
		rack, err := Update(bg, tx, r.id, c)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return rack
	}

	// A request with requested_at gets its action record.
	r := f.newRack(testProfile, StateReady{}, "")
	const request = `{"maintenance_requested":{"activities":["ConfigureNmxCluster"],"requested_at":"2026-12-06T13:41:13.5Z"}}`
	got := update(r, request)
	scope := got.Config.MaintenanceRequested
	if scope == nil || scope.ActionID == nil {
		t.Fatalf("no action id: %+v", scope)
	}
	action := scalar[string](f, "SELECT id::text FROM cm_actions WHERE rack_id = $1 AND completed_at IS NULL", r.id.String())
	if action != *scope.ActionID {
		t.Errorf("action %s, config says %s", action, *scope.ActionID)
	}
	if key := scalar[string](f, "SELECT request_key FROM cm_actions WHERE id = $1::uuid", action); key != "2026-12-06T13:41:13.500Z" {
		t.Errorf("request key %q", key)
	}
	if trace := scalar[string](f, "SELECT metadata->>'trace_id' FROM cm_actions WHERE id = $1::uuid", action); len(trace) != 32 {
		t.Errorf("trace id %q", trace)
	}
	// The same request again reuses the record.
	if again := update(r, request); *again.Config.MaintenanceRequested.ActionID != action {
		t.Errorf("second update made action %s", *again.Config.MaintenanceRequested.ActionID)
	}
	// The controller runs it: Ready -> Maintenance -> Error; the failure
	// clears the request and retires the action.
	r.wantState(r.run(), nmxStartState)
	r.wantState(r.run(), StateError{Cause: "component manager not configured", RecoveryPolicy: RecoveryMaintenanceRequestRequired})
	if n := scalar[int](f, "SELECT count(*) FROM cm_actions WHERE rack_id = $1 AND completed_at IS NOT NULL", r.id.String()); n != 1 {
		t.Errorf("%d completed actions, want 1", n)
	}

	// The latch: in Maintenance, neither the state nor the config changes.
	latched := f.newRack(testProfile, firmwareStartState, `{"ingestion_in_progress":true,"maintenance_termination_requested":true}`)
	before := latched.load()
	applied, err := TryUpdateControllerState(bg, f.pool, latched.id, before.ControllerState.Version, before.ControllerState.Version.Increment(), nvosStartState)
	if err != nil || applied {
		t.Errorf("latched transition applied=%v err=%v", applied, err)
	}
	after := update(latched, `{"ingestion_in_progress":false}`)
	if !after.Config.IngestionInProgress || !after.Config.MaintenanceTerminationRequested {
		t.Errorf("latched config was written: %+v", after.Config)
	}

	// A stale latch outside Maintenance blocks nothing and is cleared by
	// the next config write.
	stale := f.newRack(testProfile, StateReady{}, `{"maintenance_termination_requested":true}`)
	before = stale.load()
	applied, err = TryUpdateControllerState(bg, f.pool, stale.id, before.ControllerState.Version, before.ControllerState.Version.Increment(), StateDiscovering{})
	if err != nil || !applied {
		t.Errorf("stale latch: applied=%v err=%v", applied, err)
	}
	after = update(stale, `{"topology_changed":true,"maintenance_termination_requested":true}`)
	if !after.Config.TopologyChanged || after.Config.MaintenanceTerminationRequested {
		t.Errorf("stale latch config: %+v", after.Config)
	}
	// A version that is not current does not apply.
	applied, err = TryUpdateControllerState(bg, f.pool, stale.id, before.ControllerState.Version, before.ControllerState.Version.Increment(), StateReady{})
	if err != nil || applied {
		t.Errorf("stale version: applied=%v err=%v", applied, err)
	}

	// A rack that does not exist.
	tx, err := f.pool.BeginTx(bg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := Update(bg, tx, ID("rk-missing-"+tag()), RackConfig{}); err == nil {
		t.Error("update of a missing rack succeeded")
	}
}
