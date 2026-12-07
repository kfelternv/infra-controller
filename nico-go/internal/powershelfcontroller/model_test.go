package powershelfcontroller

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The JSON in these tests is the text Core's serde writes and reads: the
// scenarios of crates/api-model/src/power_shelf/mod.rs
// (serialize_controller_state, controller_state_deserializes_from_tagged_json,
// serialize_maintenance_operation, maintenance_operation_deserializes_from_tagged_json).

func ptr[T any](v T) *T { return &v }

func TestControllerStateSerializesAsCore(t *testing.T) {
	for _, c := range []struct {
		state ControllerState
		want  string
	}{
		{Initializing(), `{"state":"initializing"}`},
		{FetchingData(), `{"state":"fetchingdata"}`},
		{Configuring(), `{"state":"configuring"}`},
		{Ready(), `{"state":"ready"}`},
		{RotatingBmc(4), `{"state":"rotatingbmc","retry_count":4}`},
		{ErrorState("cause goes here"), `{"state":"error","cause":"cause goes here"}`},
		{ErrorState("a < b & c"), `{"state":"error","cause":"a < b & c"}`},
		{Deleting(), `{"state":"deleting"}`},
		{Maintenance(PowerOn(), nil), `{"state":"maintenance","operation":{"operation":"poweron"}}`},
		{Maintenance(PowerOff(false), nil), `{"state":"maintenance","operation":{"operation":"poweroff","graceful":false}}`},
		{Maintenance(PowerOff(true), nil), `{"state":"maintenance","operation":{"operation":"poweroff","graceful":true}}`},
		{ReProvisioning(ReProvisioningWaitingForRackFirmwareUpgrade), `{"state":"reprovisioning","reprovisioning_state":"WaitingForRackFirmwareUpgrade"}`},
		{Decommissioning(DecommissioningSuppressingSiteExplorer), `{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}`},
		{Decommissioning(DecommissioningSuppressingBmcDhcp), `{"state":"decommissioning","decommissioning_state":{"state":"suppressingbmcdhcp"}}`},
		{Decommissioning(DecommissioningFactoryResetBmc), `{"state":"decommissioning","decommissioning_state":{"state":"factoryresetbmc"}}`},
		{Decommissioning(DecommissioningWaitingForBmcDhcpAcknowledgement), `{"state":"decommissioning","decommissioning_state":{"state":"waitingforbmcdhcpacknowledgement"}}`},
		{Decommissioning(DecommissioningDeletingManagedCredentials), `{"state":"decommissioning","decommissioning_state":{"state":"deletingmanagedcredentials"}}`},
		{Decommissioning(DecommissioningDecommissioned), `{"state":"decommissioning","decommissioning_state":{"state":"decommissioned"}}`},
	} {
		got, err := c.state.MarshalJSON()
		if err != nil {
			t.Errorf("%+v: %v", c.state, err)
			continue
		}
		if string(got) != c.want {
			t.Errorf("serialized %+v\n got %s\nwant %s", c.state, got, c.want)
		}
		var back ControllerState
		if err := json.Unmarshal(got, &back); err != nil {
			t.Errorf("%s: %v", got, err)
		} else if !reflect.DeepEqual(back, c.state) {
			t.Errorf("%s round-tripped to %+v, want %+v", got, back, c.state)
		}
	}
}

func TestControllerStateMaintenanceRequestJSON(t *testing.T) {
	at := time.Date(2026, 5, 13, 12, 0, 0, 123456000, time.UTC)
	request := &MaintenanceRequest{RequestedAt: at, Initiator: "operator (TICKET-1)", Operation: PowerOff(true)}
	state := Maintenance(PowerOff(true), request)
	got, err := state.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"state":"maintenance","operation":{"operation":"poweroff","graceful":true},"request":{"requested_at":"2026-05-13T12:00:00.123456Z","initiator":"operator (TICKET-1)","operation":{"operation":"poweroff","graceful":true}}}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	// With an action id (skip_serializing_if = "Option::is_none"): first.
	request.ActionID = ptr("0b5c3a52-7d0e-4c1b-9a53-1f6a3b1c2d3e")
	got, err = request.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	want = `{"action_id":"0b5c3a52-7d0e-4c1b-9a53-1f6a3b1c2d3e","requested_at":"2026-05-13T12:00:00.123456Z","initiator":"operator (TICKET-1)","operation":{"operation":"poweroff","graceful":true}}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	// The load query appends `"action_id": null` when there is no action.
	var loaded MaintenanceRequest
	if err := json.Unmarshal([]byte(`{"operation":{"operation":"poweron"},"initiator":"x","requested_at":"2026-05-13T12:00:00Z","action_id":null}`), &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded.ActionID != nil || loaded.Initiator != "x" || loaded.Operation != PowerOn() || !loaded.RequestedAt.Equal(time.Date(2026, 5, 13, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("loaded %+v", loaded)
	}
	// Equality ignores the action id.
	other := loaded
	other.ActionID = ptr("0b5c3a52-7d0e-4c1b-9a53-1f6a3b1c2d3e")
	if !loaded.Equal(other) {
		t.Error("requests differing only in action_id are not equal")
	}
	other.Operation = PowerOff(false)
	if loaded.Equal(other) {
		t.Error("requests with different operations are equal")
	}
}

func TestControllerStateDeserializesAsCore(t *testing.T) {
	for _, c := range []struct {
		json string
		want ControllerState
	}{
		{`{"state":"initializing"}`, Initializing()},
		// The spacing Postgres prints for the column default.
		{`{"state": "initializing"}`, Initializing()},
		{`{"state":"fetchingdata"}`, FetchingData()},
		{`{"state":"configuring"}`, Configuring()},
		{`{"state":"ready"}`, Ready()},
		{`{"state":"rotatingbmc","retry_count":4}`, RotatingBmc(4)},
		{`{"state":"rotatingbmc"}`, RotatingBmc(0)},
		{`{"state":"deleting"}`, Deleting()},
		{`{"state":"error","cause":"boom"}`, ErrorState("boom")},
		{`{"state":"error","cause":""}`, ErrorState("")},
		{`{"state":"maintenance","operation":{"operation":"poweron"}}`, Maintenance(PowerOn(), nil)},
		{`{"state":"maintenance","operation":{"operation":"poweroff"}}`, Maintenance(PowerOff(false), nil)},
		{`{"state":"maintenance","operation":{"operation":"poweroff"},"request":null}`, Maintenance(PowerOff(false), nil)},
		{`{"state":"reprovisioning","reprovisioning_state":"WaitingForRackFirmwareUpgrade"}`, ReProvisioning(ReProvisioningWaitingForRackFirmwareUpgrade)},
		{`{"state":"ready","unknown_field":1}`, Ready()},
	} {
		var got ControllerState
		if err := json.Unmarshal([]byte(c.json), &got); err != nil {
			t.Errorf("%s: %v", c.json, err)
		} else if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s parsed to %+v, want %+v", c.json, got, c.want)
		}
	}
	for _, rejected := range []string{
		`{"state":"running"}`,
		`{"state":"Initializing"}`,
		`{"state":"error"}`,
		`{"state":"maintenance"}`,
		`{}`,
		`"initializing"`,
		`{"state":`,
		`{"state":"reprovisioning","reprovisioning_state":"waitingforrackfirmwareupgrade"}`,
		`{"state":"decommissioning","decommissioning_state":"decommissioned"}`,
		`{"state":"decommissioning","decommissioning_state":{"state":"Decommissioned"}}`,
	} {
		var got ControllerState
		if err := json.Unmarshal([]byte(rejected), &got); err == nil {
			t.Errorf("%s was accepted as %+v", rejected, got)
		}
	}
}

func TestMaintenanceOperationJSON(t *testing.T) {
	for _, c := range []struct {
		op   MaintenanceOperation
		want string
	}{
		{PowerOn(), `{"operation":"poweron"}`},
		{PowerOff(false), `{"operation":"poweroff","graceful":false}`},
		{PowerOff(true), `{"operation":"poweroff","graceful":true}`},
	} {
		got, err := c.op.MarshalJSON()
		if err != nil || string(got) != c.want {
			t.Errorf("%+v serialized to %s, %v; want %s", c.op, got, err, c.want)
		}
	}
	var op MaintenanceOperation
	if err := json.Unmarshal([]byte(`{"operation":"poweroff"}`), &op); err != nil || op != PowerOff(false) {
		t.Errorf("poweroff without graceful: %+v, %v", op, err)
	}
	for _, rejected := range []string{`{"operation":"reset"}`, `{"operation":"PowerOn"}`, `{}`} {
		if err := json.Unmarshal([]byte(rejected), &op); err == nil {
			t.Errorf("%s was accepted", rejected)
		}
	}
}

func TestConfigAndStatusJSON(t *testing.T) {
	// The config machinecreator stores (PowerShelfConfig { name,
	// capacity: Some(100), voltage: Some(240) }).
	var config PowerShelfConfig
	if err := json.Unmarshal([]byte(`{"name":"shelf-1","capacity":100,"voltage":240}`), &config); err != nil {
		t.Fatal(err)
	}
	if config.Name != "shelf-1" || *config.Capacity != 100 || *config.Voltage != 240 {
		t.Errorf("config %+v", config)
	}
	got, _ := PowerShelfConfig{Name: "shelf-2"}.MarshalJSON()
	if string(got) != `{"name":"shelf-2","capacity":null,"voltage":null}` {
		t.Errorf("config without optionals: %s", got)
	}
	if err := json.Unmarshal([]byte(`{"capacity":1}`), &config); err == nil {
		t.Error("config without a name was accepted")
	}

	status := PowerShelfStatus{ShelfName: "psu-a", PowerState: "on", HealthStatus: "ok"}
	got, _ = status.MarshalJSON()
	if string(got) != `{"shelf_name":"psu-a","power_state":"on","health_status":"ok"}` {
		t.Errorf("status: %s", got)
	}
	var back PowerShelfStatus
	if err := json.Unmarshal(got, &back); err != nil || back != status {
		t.Errorf("status round trip: %+v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`{"shelf_name":"a","power_state":"on"}`), &back); err == nil {
		t.Error("status without health_status was accepted")
	}
}

func TestReprovisionRequestAndFirmwareStatusJSON(t *testing.T) {
	// Externally tagged MaintenanceActivity variants (rack.rs:907).
	text := `{"requested_at":"2026-05-13T12:00:00Z","initiator":"rack-controller","activities":[{"FirmwareUpgrade":{"firmware_version":"v1","components":["BMC"],"force_update":false}},"ConfigureNmxCluster",{"NvosUpdate":{"config_json":"{}"}}]}`
	var request ReprovisionRequest
	if err := json.Unmarshal([]byte(text), &request); err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, a := range request.Activities {
		kinds = append(kinds, a.Kind)
	}
	if !reflect.DeepEqual(kinds, []string{ActivityFirmwareUpgrade, ActivityConfigureNmxCluster, ActivityNvosUpdate}) {
		t.Errorf("activities %v", kinds)
	}
	got, err := request.MarshalJSON()
	if err != nil || string(got) != text {
		t.Errorf("request round trip:\n got %s, %v\nwant %s", got, err, text)
	}
	// `#[serde(default)] activities`.
	if err := json.Unmarshal([]byte(`{"requested_at":"2026-05-13T12:00:00Z","initiator":"rack-1"}`), &request); err != nil || len(request.Activities) != 0 {
		t.Errorf("request without activities: %+v, %v", request, err)
	}
	for _, rejected := range []string{
		`{"requested_at":"2026-05-13T12:00:00Z","initiator":"r","activities":["Reboot"]}`,
		`{"requested_at":"2026-05-13T12:00:00Z","initiator":"r","activities":["FirmwareUpgrade"]}`,
		`{"initiator":"r"}`,
	} {
		if err := json.Unmarshal([]byte(rejected), &request); err == nil {
			t.Errorf("%s was accepted", rejected)
		}
	}

	// RackFirmwareUpgradeState is `rename_all = "lowercase"`, externally
	// tagged.
	for text, want := range map[string]FirmwareUpgradeState{
		`"started"`:                  {State: FirmwareUpgradeStarted},
		`"inprogress"`:               {State: FirmwareUpgradeInProgress},
		`"completed"`:                {State: FirmwareUpgradeCompleted},
		`{"failed":{"cause":"bad"}}`: {State: FirmwareUpgradeFailed, Cause: "bad"},
	} {
		var state FirmwareUpgradeState
		if err := json.Unmarshal([]byte(text), &state); err != nil || state != want {
			t.Errorf("%s parsed to %+v, %v", text, state, err)
		}
		got, err := want.MarshalJSON()
		if err != nil || string(got) != text {
			t.Errorf("%+v serialized to %s, %v", want, got, err)
		}
	}
	var state FirmwareUpgradeState
	for _, rejected := range []string{`"Completed"`, `"failed"`, `{"failed":{}}`, `"done"`} {
		if err := json.Unmarshal([]byte(rejected), &state); err == nil {
			t.Errorf("%s was accepted", rejected)
		}
	}

	requestedAt := time.Date(2026, 5, 13, 12, 0, 0, 0, time.UTC)
	before, after := requestedAt.Add(-time.Minute), requestedAt.Add(time.Minute)
	for _, c := range []struct {
		name     string
		status   FirmwareUpgradeStatus
		current  bool
		terminal bool
	}{
		{"no timestamps", FirmwareUpgradeStatus{Status: FirmwareUpgradeState{State: FirmwareUpgradeStarted}}, false, false},
		{"started before the request", FirmwareUpgradeStatus{Status: FirmwareUpgradeState{State: FirmwareUpgradeInProgress}, StartedAt: &before}, false, false},
		{"started at the request", FirmwareUpgradeStatus{Status: FirmwareUpgradeState{State: FirmwareUpgradeInProgress}, StartedAt: &requestedAt}, true, false},
		{"ended after the request", FirmwareUpgradeStatus{Status: FirmwareUpgradeState{State: FirmwareUpgradeCompleted}, StartedAt: &before, EndedAt: &after}, true, true},
		{"failed before the request", FirmwareUpgradeStatus{Status: FirmwareUpgradeState{State: FirmwareUpgradeFailed}, StartedAt: &before, EndedAt: &before}, false, true},
	} {
		if got := c.status.IsCurrentFor(requestedAt); got != c.current {
			t.Errorf("%s: IsCurrentFor = %v", c.name, got)
		}
		if got := c.status.IsTerminal(); got != c.terminal {
			t.Errorf("%s: IsTerminal = %v", c.name, got)
		}
	}
	status := FirmwareUpgradeStatus{TaskID: "t1", Status: FirmwareUpgradeState{State: FirmwareUpgradeCompleted}, StartedAt: &before}
	got, _ = status.MarshalJSON()
	if string(got) != `{"task_id":"t1","status":"completed","started_at":"2026-05-13T11:59:00Z","ended_at":null}` {
		t.Errorf("status: %s", got)
	}
	var back FirmwareUpgradeStatus
	if err := json.Unmarshal(got, &back); err != nil || !reflect.DeepEqual(back, status) {
		t.Errorf("status round trip: %+v, %v", back, err)
	}
}

// TestStateSLA is state_sla_reports_whether_an_sla_applies (mod.rs:945): an
// epoch-old version is far past every finite SLA.
func TestStateSLA(t *testing.T) {
	stale := configversion.Invalid()
	now := time.Now()
	for _, c := range []struct {
		state ControllerState
		sla   time.Duration // 0: no SLA
	}{
		{Initializing(), 300 * time.Second},
		{FetchingData(), 300 * time.Second},
		{Configuring(), 300 * time.Second},
		{Deleting(), 300 * time.Second},
		{Maintenance(PowerOn(), nil), 300 * time.Second},
		{Maintenance(PowerOff(true), nil), 300 * time.Second},
		{ReProvisioning(ReProvisioningWaitingForRackFirmwareUpgrade), time.Hour},
		{RotatingBmc(0), 15 * time.Minute},
		{Decommissioning(DecommissioningSuppressingSiteExplorer), 300 * time.Second},
		{Decommissioning(DecommissioningSuppressingBmcDhcp), 300 * time.Second},
		{Decommissioning(DecommissioningFactoryResetBmc), 300 * time.Second},
		{Decommissioning(DecommissioningWaitingForBmcDhcpAcknowledgement), 15 * time.Minute},
		{Decommissioning(DecommissioningDeletingManagedCredentials), 300 * time.Second},
		{Decommissioning(DecommissioningDecommissioned), 0},
		{Ready(), 0},
		{ErrorState("boom"), 0},
	} {
		got := StateSLA(c.state, stale, now)
		if c.sla == 0 {
			if got.SLA != nil || got.TimeInStateAboveSLA {
				t.Errorf("%+v: SLA %v above %v, want none", c.state, got.SLA, got.TimeInStateAboveSLA)
			}
			continue
		}
		if got.SLA == nil || *got.SLA != c.sla || !got.TimeInStateAboveSLA {
			t.Errorf("%+v: SLA %v above %v, want %v above", c.state, got.SLA, got.TimeInStateAboveSLA, c.sla)
		}
	}
	// A state entered just now is within its SLA.
	if got := StateSLA(Initializing(), configversion.Initial(), time.Now()); got.TimeInStateAboveSLA {
		t.Error("a fresh Initializing is above its SLA")
	}
}

func TestMetricStateNames(t *testing.T) {
	for _, c := range []struct {
		state        ControllerState
		name, substr string
	}{
		{FetchingData(), "fetching_data", ""},
		{RotatingBmc(1), "rotatingbmc", ""},
		{Maintenance(PowerOn(), nil), "maintenance", "power_on"},
		{Maintenance(PowerOff(true), nil), "maintenance", "power_off"},
		{ReProvisioning(ReProvisioningWaitingForRackFirmwareUpgrade), "reprovisioning", "waiting_for_rack_firmware_upgrade"},
		{Decommissioning(DecommissioningWaitingForBmcDhcpAcknowledgement), "decommissioning", "waitingforbmcdhcpacknowledgement"},
		{ErrorState("x"), "error", ""},
		{Deleting(), "deleting", ""},
	} {
		name, sub := MetricStateNames(c.state)
		if name != c.name || sub != c.substr {
			t.Errorf("%+v: (%q, %q), want (%q, %q)", c.state, name, sub, c.name, c.substr)
		}
	}
	io := &IO{}
	if reason, required := io.ManualInterventionReason(ErrorState("x")); reason != "error" || !required {
		t.Errorf("manual intervention of Error: %q, %v", reason, required)
	}
	if _, required := io.ManualInterventionReason(Ready()); required {
		t.Error("Ready requires manual intervention")
	}
}

// TestDeriveAggregateHealth is aggregate_health_prefers_the_replace_source
// (mod.rs:1049) plus the merge path.
func TestDeriveAggregateHealth(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	observed := now.Add(-time.Hour)
	replace := machinemodel.EmptyHealthReport("override.sre", observed)
	got := DeriveAggregateHealth(machinemodel.HealthReportSources{Replace: &replace}, now)
	if got.Source != "override.sre" || !got.ObservedAt.Equal(observed) {
		t.Errorf("replace source: %+v", got)
	}

	got = DeriveAggregateHealth(machinemodel.HealthReportSources{}, now)
	if got.Source != "power-shelf-aggregate-health" || !got.ObservedAt.Equal(now) || len(got.Alerts) != 0 {
		t.Errorf("no sources: %+v", got)
	}

	alert := machinemodel.EmptyHealthReport("external-monitor", observed)
	alert.Alerts = []machinemodel.HealthProbeAlert{{ID: "PsuFault", Message: "psu 2 failed", Classifications: []string{"PreventAllocations"}}}
	success := machinemodel.EmptyHealthReport("other", observed)
	success.Successes = []machinemodel.HealthProbeSuccess{{ID: "Fans"}}
	got = DeriveAggregateHealth(machinemodel.HealthReportSources{Merges: map[string]machinemodel.HealthReport{
		"external-monitor": alert, "other": success,
	}}, now)
	if got.Source != "power-shelf-aggregate-health" || len(got.Alerts) != 1 || got.Alerts[0].ID != "PsuFault" ||
		len(got.Successes) != 1 || got.Successes[0].ID != "Fans" || !got.ObservedAt.Equal(now) {
		t.Errorf("merged: %+v", got)
	}
}

func TestAdvance(t *testing.T) {
	shelf := testShelfID("advance")
	for _, c := range []struct {
		tick      bmcRotationTick
		retry     uint32
		step      rotationStep
		nextRetry uint32
	}{
		{tickSettled, 0, stepSettled, 0},
		{tickSettled, 2, stepSettled, 0},
		{tickWaitForCredentialStoreReconcile, 2, stepWaitForCredentialStoreReconcile, 0},
		{tickRetry, 0, stepRetry, 1},
		{tickRetry, 1, stepRetry, 2},
		{tickRetry, 2, stepGaveUp, 0},
	} {
		step, next := advance(c.tick, c.retry, shelf)
		if step != c.step || next != c.nextRetry {
			t.Errorf("advance(%v, %d) = (%v, %d), want (%v, %d)", c.tick, c.retry, step, next, c.step, c.nextRetry)
		}
	}
}

func TestFirstReprovisioningState(t *testing.T) {
	for _, c := range []struct {
		name       string
		activities []MaintenanceActivity
		ok         bool
	}{
		{"empty means all phases", nil, true},
		{"firmware upgrade", []MaintenanceActivity{{Kind: ActivityFirmwareUpgrade}}, true},
		{"firmware upgrade among others", []MaintenanceActivity{{Kind: ActivityPowerSequence}, {Kind: ActivityFirmwareUpgrade}}, true},
		{"no power-shelf-relevant activity", []MaintenanceActivity{{Kind: ActivityConfigureNmxCluster}, {Kind: ActivityNvosUpdate}}, false},
	} {
		state, ok := firstReprovisioningState(&ReprovisionRequest{Activities: c.activities})
		if ok != c.ok || (ok && state != ReProvisioningWaitingForRackFirmwareUpgrade) {
			t.Errorf("%s: (%q, %v)", c.name, state, ok)
		}
	}
}

func TestDefaultConfigMatchesCore(t *testing.T) {
	c := DefaultConfig()
	if c.RackFirmwareReprovisioningEnabled {
		t.Error("rack_firmware_reprovisioning_enabled defaults to true")
	}
	if c.Controller.IterationTime != 30*time.Second || c.Controller.MaxObjectHandlingTime != 3*time.Minute || c.Controller.MaxConcurrency != 10 {
		t.Errorf("controller defaults: %+v", c.Controller)
	}
	if IterationIDTableName != "power_shelf_controller_iteration_ids" || QueuedObjectsTableName != "power_shelf_controller_queued_objects" ||
		LogSpanControllerName != "power_shelf_controller" || ObjectTypeForMetrics != "carbide_power_shelves" {
		t.Error("IO names differ from Core's")
	}
}
