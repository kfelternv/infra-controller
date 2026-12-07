package core

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindSwitchesByIds, FindPowerShelvesByIds, FindRackIds and FindRacksByIds
// tests. They share the migrated database of core_test.go: every test has its
// own rack ids, serials, MACs under 02:7A-02:7D and segments inside
// 10.215.0.0/16 named swf-*.

// TestSwfReshape checks the serde re-encoding of controller states. The
// expected texts of the first group are the ones Core's own tests pin
// (api-model switch/mod.rs, power_shelf/mod.rs test modules); they must come
// back unchanged. The second group is what Postgres returns for a jsonb
// column (keys by length, then bytes) against what serde writes.
func TestSwfReshape(t *testing.T) {
	type c struct {
		shape    swfShape
		in, want string
	}
	var cases []c
	for _, text := range []string{
		`{"state":"created"}`,
		`{"state":"initializing","initializing_state":"WaitForOsMachineInterface"}`,
		`{"state":"configuring","config_state":"RotateOsPassword"}`,
		`{"state":"configuring","config_state":{"DisableMtls":{"disable_mtls":{"WaitForComplete":{"job_id":"job-1"}}}}}`,
		`{"state":"fetchinfo"}`,
		`{"state":"validating","validating_state":"ValidationComplete"}`,
		`{"state":"bomvalidating","bom_validating_state":"BomValidationComplete"}`,
		`{"state":"ready"}`,
		`{"state":"decommissioning","decommissioning_state":{"state":"waitingfornvosdhcpacknowledgement"}}`,
		`{"state":"decommissioning","decommissioning_state":{"state":"decommissioned"}}`,
		`{"state":"rotatingbmc","retry_count":4}`,
		`{"state":"maintenance","operation":{"operation":"poweron"}}`,
		`{"state":"maintenance","operation":{"operation":"poweroff","graceful":false}}`,
		`{"state":"maintenance","operation":{"operation":"reset"}}`,
		`{"state":"maintenance","operation":{"operation":"reconfigurecertificate"},"configure_certificate":"Start"}`,
		`{"state":"reprovisioning","reprovisioning_state":"WaitingForNVOSUpgrade"}`,
		`{"state":"error","cause":"cause goes here"}`,
		`{"state":"deleting"}`,
	} {
		cases = append(cases, c{swfSwitchStateShape, text, text})
	}
	for _, text := range []string{
		`{"state":"initializing"}`,
		`{"state":"fetchingdata"}`,
		`{"state":"rotatingbmc","retry_count":4}`,
		`{"state":"error","cause":"cause goes here"}`,
		`{"state":"maintenance","operation":{"operation":"poweron"}}`,
		`{"state":"maintenance","operation":{"operation":"poweroff","graceful":true}}`,
		`{"state":"reprovisioning","reprovisioning_state":"WaitingForRackFirmwareUpgrade"}`,
		`{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}`,
	} {
		cases = append(cases, c{psfStateShape, text, text})
	}
	cases = append(cases,
		// jsonb key order, defaults, skipped fields, unknown keys.
		c{swfSwitchStateShape, `{"state": "ready", "ready_state": "poweroff"}`, `{"state":"ready"}`},
		c{swfSwitchStateShape, `{"state": "rotatingbmc"}`, `{"state":"rotatingbmc","retry_count":0}`},
		c{swfSwitchStateShape, `{"cause": "a \"b\" <c>\n", "state": "error"}`, `{"state":"error","cause":"a \"b\" <c>\n"}`},
		c{swfSwitchStateShape,
			`{"state": "maintenance", "request": {"initiator": "kf", "operation": {"graceful": false, "operation": "reset"}, "action_id": null, "requested_at": "2026-01-02T03:04:05.123456+00:00"}, "operation": {"graceful": true, "operation": "reset"}, "configure_certificate": null}`,
			`{"state":"maintenance","operation":{"operation":"reset","graceful":true},"request":{"requested_at":"2026-01-02T03:04:05.123456Z","initiator":"kf","operation":{"operation":"reset"}}}`},
		c{swfSwitchStateShape,
			`{"state": "maintenance", "request": {"initiator": "kf", "operation": {"operation": "poweroff"}, "action_id": "0B0E4F5C-1111-2222-3333-444455556666", "requested_at": "2026-01-02T03:04:05Z"}, "operation": {"operation": "poweroff"}}`,
			`{"state":"maintenance","operation":{"operation":"poweroff","graceful":false},"request":{"action_id":"0b0e4f5c-1111-2222-3333-444455556666","requested_at":"2026-01-02T03:04:05Z","initiator":"kf","operation":{"operation":"poweroff","graceful":false}}}`},
		c{swfSwitchStateShape, `{"state": "decommissioning", "decommissioning_state": {"error": "x", "state": "nvosfactoryresetoutcomeunknown"}}`,
			`{"state":"decommissioning","decommissioning_state":{"state":"nvosfactoryresetoutcomeunknown","error":"x"}}`},
		// Rack states: aliases, defaults and nesting.
		c{rkfStateShape, `{"state": "expected"}`, `{"state":"created"}`},
		c{rkfStateShape, `{"state": "unknown"}`, `{"state":"created"}`},
		c{rkfStateShape, `{"state": "validation", "rack_validation": "Pending"}`, `{"state":"validating","validating_state":"Pending"}`},
		c{rkfStateShape, `{"state": "validating", "validating_state": {"Partial": {"run_id": "r1"}}}`, `{"state":"validating","validating_state":{"Partial":{"run_id":"r1"}}}`},
		c{rkfStateShape, `{"state": "maintenance", "rack_maintenance": "Completed"}`, `{"state":"maintenance","maintenance_state":"Completed"}`},
		c{rkfStateShape, `{"state": "maintenance", "maintenance_state": {"PowerSequence": {"rack_power": "PowerReset", "restart_machine_ids": ["fm100h"]}}}`,
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PowerReset","restart_machine_ids":["fm100h"]}}}`},
		c{rkfStateShape, `{"state": "maintenance", "maintenance_state": {"PowerSequence": {"rack_power": "PoweringOn"}}}`,
			`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PoweringOn"}}}`},
		c{rkfStateShape, `{"state": "maintenance", "maintenance_state": {"ConfigureNmxCluster": {"configure_nmx_cluster": {"ConfigureCertificates": {"old": 1}}}}}`,
			`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"ConfigureCertificates":{}}}}}`},
		c{rkfStateShape, `{"cause": "boom", "state": "error"}`, `{"state":"error","cause":"boom","recovery_policy":"components_ready"}`},
		c{rkfStateShape,
			`{"cause": "boom", "state": "error", "recovery_policy": "maintenance_request_required", "certificate_failure": {"job_id": null, "node_failures": [{"job_id": "j", "message": "m", "node_id": "n", "error_code": 7}]}}`,
			`{"state":"error","cause":"boom","certificate_failure":{"job_id":null,"node_failures":[{"node_id":"n","job_id":"j","error_code":7,"message":"m"}]},"recovery_policy":"maintenance_request_required"}`},
	)
	for _, c := range cases {
		got, err := c.shape.reshape([]byte(c.in))
		if err != nil || string(got) != c.want {
			t.Errorf("reshape(%s)\n got  %s, %v\n want %s", c.in, got, err, c.want)
		}
	}
	// What serde rejects (the Fails rows of Core's deserialize tests).
	for _, bad := range []c{
		{swfSwitchStateShape, `{"state":"frobnicating"}`, ""},
		{swfSwitchStateShape, `{"state":"error"}`, ""},
		{swfSwitchStateShape, `{}`, ""},
		{swfSwitchStateShape, `{"state":"initializing","initializing_state":"Nope"}`, ""},
		{psfStateShape, `{"state":"created"}`, ""},
		{rkfStateShape, `{"state":"validating"}`, ""},
		{rkfStateShape, `null`, ""},
	} {
		if got, err := bad.shape.reshape([]byte(bad.in)); err == nil {
			t.Errorf("reshape(%s) = %s, want an error", bad.in, got)
		}
	}
}

func TestRkfStateDisplay(t *testing.T) {
	for in, want := range map[string]string{
		`{"state":"created"}`:                                 "Created",
		`{"state":"discovering"}`:                             "Discovering",
		`{"state":"ready"}`:                                   "Ready",
		`{"state":"deleting"}`:                                "Deleting",
		`{"state":"validating","validating_state":"Pending"}`: "Validating(Pending)",
		`{"state":"validating","validating_state":{"FailedPartial":{"run_id":"r1"}}}`:                                                                   "Validating(FailedPartial)",
		`{"state":"maintenance","maintenance_state":"Completed"}`:                                                                                       "Maintenance(Completed)",
		`{"state":"maintenance","maintenance_state":{"FirmwareUpgrade":{"rack_firmware_upgrade":"WaitForComplete"}}}`:                                   "Maintenance(FirmwareUpgrade(WaitForComplete))",
		`{"state":"maintenance","maintenance_state":{"NVOSUpdate":{"nvos_update":"Start"}}}`:                                                            "Maintenance(NVOSUpdate(Start))",
		`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":"Start"}}}`:                                         "Maintenance(ConfigureNmxCluster(Start))",
		`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"WaitForSwitchCertificateJob":{"job_id":"j9"}}}}}`: "Maintenance(ConfigureNmxCluster(WaitForSwitchCertificateJob(j9)))",
		`{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"ConfigureCertificates":{}}}}}`:                    "Maintenance(ConfigureNmxCluster(ConfigureCertificates))",
		`{"state":"maintenance","maintenance_state":{"PowerSequence":{"rack_power":"PowerReset","restart_machine_ids":[]}}}`:                            "Maintenance(PowerSequence(PowerReset))",
		`{"state":"error","cause":"boom","recovery_policy":"components_ready"}`:                                                                         "Error(boom)",
	} {
		shaped, err := rkfStateShape.reshape([]byte(in))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got := rkfStateDisplay(shaped); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestSwfSwitchStateSLA(t *testing.T) {
	now := time.Now().UTC()
	version := func(age time.Duration) string {
		return "V3-T" + swfItoa(now.Add(-age).UnixMicro())
	}
	for _, c := range []struct {
		state   string
		age     time.Duration
		sla     time.Duration // 0: no SLA
		aboveIt bool
	}{
		{`{"state":"created"}`, time.Minute, 5 * time.Minute, false},
		{`{"state":"created"}`, 6 * time.Minute, 5 * time.Minute, true},
		{`{"state":"ready"}`, 100 * time.Hour, 0, false},
		{`{"state":"error","cause":"x"}`, 100 * time.Hour, 0, false},
		{`{"state":"rotatingbmc","retry_count":0}`, 6 * time.Minute, 15 * time.Minute, false},
		{`{"state":"decommissioning","decommissioning_state":{"state":"decommissioned"}}`, time.Hour, 0, false},
		{`{"state":"decommissioning","decommissioning_state":{"state":"waitingfornvosfactoryreset","job_id":"j"}}`, 16 * time.Minute, 15 * time.Minute, true},
		{`{"state":"decommissioning","decommissioning_state":{"state":"factoryresetbmc"}}`, 6 * time.Minute, 5 * time.Minute, true},
		// A version from the future counts as a day in the state.
		{`{"state":"deleting"}`, -time.Hour, 5 * time.Minute, true},
	} {
		v, err := configversion.Parse(version(c.age))
		if err != nil {
			t.Fatal(err)
		}
		got := swfSwitchStateSLA([]byte(c.state), v, now)
		if (got.SLA == nil) != (c.sla == 0) || got.SLA != nil && *got.SLA != c.sla || got.TimeInStateAboveSLA != c.aboveIt {
			t.Errorf("%s after %s: got %+v", c.state, c.age, got)
		}
	}
}

func TestRkfSummarizeFirmwareMismatches(t *testing.T) {
	t1 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	t0 := t1.Add(-time.Hour)
	report := machinemodel.HealthReport{
		Source: "rack-firmware",
		Alerts: []machinemodel.HealthProbeAlert{
			{ID: "RackFirmwareMismatch", Target: ptr("switch-b"), InAlertSince: &t1, Message: "b is old", Classifications: []string{"PreventAllocations", "Hardware"}},
			{ID: "Other", Message: "kept", Classifications: []string{}},
			{ID: "RackFirmwareMismatch", Target: ptr("switch-a"), InAlertSince: &t0, Message: "a is old", Classifications: []string{"Hardware"}},
		},
	}
	got := rkfSummarizeFirmwareMismatches(report)
	if len(got.Alerts) != 2 || got.Alerts[0].ID != "Other" {
		t.Fatalf("alerts: %+v", got.Alerts)
	}
	s := got.Alerts[1]
	if s.ID != "RackFirmwareMismatch" || s.Target != nil || s.InAlertSince == nil || !s.InAlertSince.Equal(t0) ||
		s.Message != "Firmware version mismatch in 2 rack component(s):\na is old\nb is old" ||
		strings.Join(s.Classifications, ",") != "Hardware,PreventAllocations" {
		t.Fatalf("summary: %+v", s)
	}
	if len(report.Alerts) != 3 {
		t.Fatal("the stored report was changed")
	}
	// No mismatch alert: the report as is.
	plain := machinemodel.HealthReport{Source: "rack-firmware", Alerts: []machinemodel.HealthProbeAlert{{ID: "Other", Message: "kept"}}}
	if got := rkfSummarizeFirmwareMismatches(plain); len(got.Alerts) != 1 || got.Alerts[0].ID != "Other" {
		t.Fatalf("plain: %+v", got.Alerts)
	}
}

// TestSwfSQLMatchesCore pins the SQL of the find handlers to Core's sources.
func TestSwfSQLMatchesCore(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../../../crates/api-db/src/" + name)
		if err != nil {
			t.Skip("crates tree not present: ", err)
		}
		return string(b)
	}
	lib, sw, shelf, rack := read("lib.rs"), read("switch.rs"), read("power_shelf.rs"), read("rack.rs")
	for _, c := range []struct{ what, source, text string }{
		{"SWITCHES_WITH_BMC_INFO", sw, `const SWITCHES_WITH_BMC_INFO: &str = r#"` + switchesWithBmcInfoSQL + `"#;`},
		{"find_switch_nvos_endpoints_by_ids", sw, `let sql = r#"` + swfNvosEndpointsSQL + `"#;`},
		{"POWER_SHELVES_WITH_BMC_INFO", shelf, `const POWER_SHELVES_WITH_BMC_INFO: &str = r#"` + powerShelvesWithBmcInfoSQL + `"#;`},
		{"rack::find_by", rack, `"` + rkfFindBySQL + `",`},
		{"rack::find_ids select", rack, `"SELECT id FROM racks WHERE TRUE "`},
		{"rack::find_ids value-only label", rack, `" AND EXISTS (
                        SELECT 1
                        FROM jsonb_each_text(labels) AS kv
                        WHERE kv.value = ",`},
		{"rack::find_ids label key", rack, `" AND labels ->> "`},
		{"rack::find_ids label present", rack, `" IS NOT NULL"`},
		{"rack::find_ids deleted exclude", rack, `" AND deleted IS NULL"`},
		{"rack::find_ids deleted only", rack, `" AND deleted IS NOT NULL"`},
		// FilterableQueryBuilder's List filter: ` WHERE {column}=ANY(` bind `)`.
		{"ObjectColumnFilter::List", lib, `.push(format!(" WHERE {}=ANY(", column.column_name()))`},
	} {
		if !strings.Contains(c.source, c.text) {
			t.Errorf("%s: not in Core's source:\n%s", c.what, c.text)
		}
	}
}

func swfItoa(v int64) string { return strconv.FormatInt(v, 10) }

func swfTestCode(err error) codes.Code {
	st, _ := status.FromError(err)
	return st.Code()
}

func swfTestIDs[T any](n int, f func(i int) T) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = f(i)
	}
	return out
}

func TestFindSwitchesByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	rackID := "swf-rack-" + tag
	seg := newDhcpTestSegment(t, s, "swf-sw-"+tag, "underlay", "10.215.1.0/24", "", "dynamic")

	bmcA, nvosA1, nvosA2 := swpsTestMAC("02:7A"), swpsTestMAC("02:7C"), swpsTestMAC("02:7D")
	a := swpsTestSwitch(t, s, "swf-a-"+tag, bmcA, rackID, nvosA1)
	// A second, non-primary declared NVOS port.
	swpsTestExec(t, s, `INSERT INTO expected_switch_nvos_interfaces (bmc_mac_address, mac_address, is_primary) VALUES ($1::macaddr, $2::macaddr, false)`, bmcA, nvosA2)
	bare := swpsTestSwitch(t, s, "swf-bare-"+tag, nil, nil)

	bmcIface := swpsTestInterface(t, s, seg, "switch", a, bmcA, "10.215.1.10", "Bmc")
	// The first declared NVOS port is the primary; it has an IPv6 and an IPv4
	// address. The second has no address.
	nvosIface := swpsTestInterface(t, s, seg, "", "", nvosA1, "fd00:215::5", "Data")
	swpsTestExec(t, s, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, '10.215.1.20'::inet)`, nvosIface)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, association_type, interface_type)
		VALUES ($1, $2::macaddr, $3, $4, true, 'None'::association_type, 'Data'::interface_type)`, seg.ID, nvosA2, "swf-"+swpsTestTag(), seg.DomainID); err != nil {
		t.Fatal(err)
	}
	swpsTestExec(t, s, `INSERT INTO explored_endpoints (address, exploration_report, version) VALUES ('10.215.1.10'::inet, $1::jsonb, 'V1-T1666644937952268')`,
		`{"EndpointType":"Bmc","Systems":[{"Id":"System_0","PowerState":"PoweringOn"}],"Chassis":[{"Id":"MGX_NVSwitch_0","SerialNumber":" SWSN-1 "}]}`)

	stateVersion := "V7-T" + swfItoa(time.Now().Add(-10*time.Minute).UnixMicro())
	swpsTestExec(t, s, `UPDATE switches SET
			controller_state = $2::jsonb, controller_state_version = $3,
			controller_state_outcome = '{"outcome":"wait","reason":"waiting for nvos","source_ref":{"file":"handler.rs","line":42}}'::jsonb,
			status = '{"switch_name":"sw-a","power_state":"on","health_status":"ok"}'::jsonb,
			fabric_manager_status = '{"fabric_manager_state":"ok","addition_info":"CONTROL_PLANE_STATE_CONFIGURED","reason":null,"error_message":null}'::jsonb,
			health_reports = $4::jsonb, labels = '{"zone":"z1","empty":""}'::jsonb, description = 'the a switch',
			version = 'V4-T1700000000000000', is_primary = true, slot_number = 12, tray_index = 3,
			config = '{"name":"cfg-a","enable_nmxc":true,"fabric_manager_config":{"config_map":{"k":"v"}}}'::jsonb,
			nvlink_domain_uuid = '0b0e4f5c-1111-2222-3333-444455556666'
		WHERE id = $1`, a,
		`{"state":"maintenance","operation":{"operation":"reset","graceful":false},"request":{"requested_at":"2026-01-02T03:04:05Z","initiator":"kf","operation":{"operation":"reset"}}}`,
		stateVersion,
		`{"replace":null,"merges":{"zeta":{"source":"zeta","observed_at":"2026-01-01T00:00:00Z","successes":[{"id":"Ping"}],"alerts":[]},
		  "alpha":{"source":"alpha","observed_at":"2026-01-02T00:00:00Z","successes":[],"alerts":[{"id":"Fan","target":"fan1","message":"slow","classifications":["Hardware"]}]}}}`)

	got, err := s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{SwitchIds: []*pb.SwitchId{{Id: a}, {Id: bare}}})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*pb.Switch{}
	for _, sw := range got.Switches {
		byID[sw.GetId().GetId()] = sw
	}
	if len(got.Switches) != 2 || byID[a] == nil || byID[bare] == nil {
		t.Fatalf("switches: %v", got.Switches)
	}

	sw := byID[a]
	wantState := `{"state":"maintenance","operation":{"operation":"reset"},"request":{"requested_at":"2026-01-02T03:04:05Z","initiator":"kf","operation":{"operation":"reset"}}}`
	st := sw.Status
	if sw.ControllerState != wantState || st.GetControllerState() != wantState || st.Lifecycle.GetState() != wantState {
		t.Errorf("state: %q / %q / %q", sw.ControllerState, st.GetControllerState(), st.Lifecycle.GetState())
	}
	if sw.StateVersion != stateVersion || st.Lifecycle.Version != stateVersion || sw.Version != "V4-T1700000000000000" {
		t.Errorf("versions: %q %q %q", sw.StateVersion, st.Lifecycle.Version, sw.Version)
	}
	for what, reason := range map[string]*pb.ControllerStateReason{"status": st.StateReason, "lifecycle": st.Lifecycle.StateReason} {
		if reason.GetOutcome() != pb.ControllerStateOutcome_WAIT || reason.GetOutcomeMsg() != "waiting for nvos" ||
			reason.GetSourceRef().GetFile() != "handler.rs" || reason.GetSourceRef().GetLine() != 42 {
			t.Errorf("%s state_reason: %v", what, reason)
		}
	}
	// Maintenance has a 5 minute SLA and the switch entered it 10 minutes ago.
	for what, sla := range map[string]*pb.StateSla{"status": st.StateSla, "lifecycle": st.Lifecycle.Sla} {
		if sla.GetSla().AsDuration() != 5*time.Minute || !sla.GetTimeInStateAboveSla() {
			t.Errorf("%s sla: %v", what, sla)
		}
	}
	// The cached exploration report supplies the serial and replaces the
	// stored power state.
	if st.GetSwitchName() != "sw-a" || st.GetHealthStatus() != "ok" || st.GetPowerState() != "poweringon" || st.GetSerialNumber() != "SWSN-1" {
		t.Errorf("status: name %q health %q power %q serial %q", st.GetSwitchName(), st.GetHealthStatus(), st.GetPowerState(), st.GetSerialNumber())
	}
	if st.GetFabricManagerStatus() != "running" || st.FabricManagerStatusDetails.GetFabricManagerState() != pb.FabricManagerState_FABRIC_MANAGER_STATE_OK ||
		st.FabricManagerStatusDetails.GetAdditionInfo() != "CONTROL_PLANE_STATE_CONFIGURED" || st.FabricManagerStatusDetails.Reason != nil {
		t.Errorf("fabric manager: %q %v", st.GetFabricManagerStatus(), st.FabricManagerStatusDetails)
	}
	// Aggregate health: the merges combined, observed now.
	h := st.Health
	if h.GetSource() != "switch-aggregate-health" || len(h.Successes) != 1 || h.Successes[0].Id != "Ping" || len(h.Alerts) != 1 ||
		h.Alerts[0].Id != "Fan" || h.Alerts[0].GetTarget() != "fan1" || h.Alerts[0].Message != "slow" || len(h.Alerts[0].Classifications) != 1 ||
		time.Since(h.ObservedAt.AsTime()) > time.Minute {
		t.Errorf("health: %v", h)
	}
	if len(st.HealthSources) != 2 || st.HealthSources[0].Source != "alpha" || st.HealthSources[1].Source != "zeta" ||
		st.HealthSources[0].Mode != pb.HealthReportApplyMode_Merge {
		t.Errorf("health sources: %v", st.HealthSources)
	}
	if sw.Config.Name != "cfg-a" || !sw.Config.EnableNmxc || sw.Config.FabricManagerConfig.ConfigMap["k"] != "v" {
		t.Errorf("config: %v", sw.Config)
	}
	if b := sw.BmcInfo; b.GetIp() != "10.215.1.10" || b.GetMac() != bmcA || b.GetMachineInterfaceId().GetValue() != bmcIface || b.Port != nil || b.Version != nil {
		t.Errorf("bmc_info: %v (want mac %s, interface %s)", b, bmcA, bmcIface)
	}
	md := sw.Metadata
	if md.Name != "swf-a-"+tag || md.Description != "the a switch" || len(md.Labels) != 2 ||
		md.Labels[0].Key != "empty" || md.Labels[0].Value != nil || md.Labels[1].Key != "zone" || md.Labels[1].GetValue() != "z1" {
		t.Errorf("metadata: %v", md)
	}
	if sw.GetRackId().GetId() != rackID || !sw.IsPrimary || sw.PlacementInRack.GetSlotNumber() != 12 || sw.PlacementInRack.GetTrayIndex() != 3 ||
		sw.GetNvlinkDomainUuid().GetValue() != "0b0e4f5c-1111-2222-3333-444455556666" || sw.Deleted != nil {
		t.Errorf("rack %v primary %v placement %v nvlink %v deleted %v", sw.RackId, sw.IsPrimary, sw.PlacementInRack, sw.NvlinkDomainUuid, sw.Deleted)
	}
	// NVOS ports by MAC; the primary's addresses IPv4 first.
	ports := st.NvosPorts
	if len(ports) != 2 || ports[0].GetMac() != nvosA1 || !ports[0].IsPrimary || len(ports[0].Addresses) != 2 ||
		ports[0].Addresses[0].Address != "10.215.1.20" || ports[0].Addresses[0].AddressFamily != pb.AddressFamily_ADDRESS_FAMILY_V4 ||
		ports[0].Addresses[1].Address != "fd00:215::5" || ports[0].Addresses[1].AddressFamily != pb.AddressFamily_ADDRESS_FAMILY_V6 ||
		ports[1].GetMac() != nvosA2 || ports[1].IsPrimary || len(ports[1].Addresses) != 0 || ports[0].ServicePort != nil {
		t.Errorf("nvos ports: %v (want %s then %s)", ports, nvosA1, nvosA2)
	}
	if n := sw.NvosInfo; n.GetIp() != "10.215.1.20" || n.GetMac() != nvosA1 || n.Port != nil {
		t.Errorf("nvos_info: %v", n)
	}

	// A switch as switch::create leaves it: no status row, no BMC, no health.
	sw = byID[bare]
	st = sw.Status
	if sw.ControllerState != `{"state":"created"}` || st.GetControllerState() != `{"state":"created"}` || st.Lifecycle.State != `{"state":"created"}` {
		t.Errorf("bare state: %q", sw.ControllerState)
	}
	if st.SwitchName != nil || st.PowerState != nil || st.HealthStatus != nil || st.SerialNumber != nil || st.StateReason != nil ||
		st.Lifecycle.StateReason != nil || st.FabricManagerStatus != nil || st.FabricManagerStatusDetails != nil || len(st.NvosPorts) != 0 {
		t.Errorf("bare status: %v", st)
	}
	if st.StateSla.GetSla().AsDuration() != 5*time.Minute || st.Lifecycle.Sla.GetSla().AsDuration() != 5*time.Minute {
		t.Errorf("bare sla: %v", st.StateSla)
	}
	if st.Health.GetSource() != "switch-aggregate-health" || len(st.Health.Alerts) != 0 || st.Health.ObservedAt == nil || len(st.HealthSources) != 0 {
		t.Errorf("bare health: %v %v", st.Health, st.HealthSources)
	}
	if sw.BmcInfo != nil || sw.NvosInfo != nil || sw.RackId != nil || sw.NvlinkDomainUuid != nil || sw.IsPrimary ||
		sw.PlacementInRack == nil || sw.PlacementInRack.SlotNumber != nil || sw.PlacementInRack.TrayIndex != nil {
		t.Errorf("bare: %v", sw)
	}
	if sw.Config.Name != "swf-bare-"+tag || sw.Config.EnableNmxc || sw.Config.FabricManagerConfig == nil || len(sw.Config.FabricManagerConfig.ConfigMap) != 0 {
		t.Errorf("bare config: %v", sw.Config)
	}
	if sw.Metadata.Name != "swf-bare-"+tag || sw.Version == "" || sw.StateVersion == "" {
		t.Errorf("bare metadata/version: %v %q %q", sw.Metadata, sw.Version, sw.StateVersion)
	}

	// A replace report is the health; a deleted switch is still found.
	swpsTestExec(t, s, `UPDATE switches SET deleted = '2026-03-04T05:06:07Z', status = 'null'::jsonb,
			controller_state = '{"state": "ready"}'::jsonb,
			controller_state_outcome = '{"outcome":"donothingwithdetails"}'::jsonb,
			fabric_manager_status = '{"fabric_manager_state":"not_ok","addition_info":null,"reason":"down","error_message":"e"}'::jsonb,
			health_reports = '{"replace":{"source":"override","observed_at":"2026-01-05T00:00:00Z","successes":[],"alerts":[{"id":"Manual","message":"m","classifications":[]}]},"merges":{"alpha":{"source":"alpha","observed_at":null,"successes":[],"alerts":[]}}}'::jsonb
		WHERE id = $1`, bare)
	got, err = s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{SwitchIds: []*pb.SwitchId{{Id: bare}}})
	if err != nil || len(got.Switches) != 1 {
		t.Fatalf("%v, %v", got, err)
	}
	sw = got.Switches[0]
	st = sw.Status
	if !sw.Deleted.AsTime().Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) || st.SwitchName != nil {
		t.Errorf("deleted %v, name %v", sw.Deleted, st.SwitchName)
	}
	if st.StateSla.Sla != nil || st.StateSla.TimeInStateAboveSla || st.Lifecycle.Sla.Sla != nil {
		t.Errorf("ready sla: %v", st.StateSla)
	}
	if st.StateReason.GetOutcome() != pb.ControllerStateOutcome_DO_NOTHING || st.StateReason.OutcomeMsg != nil || st.StateReason.SourceRef != nil {
		t.Errorf("state_reason: %v", st.StateReason)
	}
	if st.Health.Source != "override" || len(st.Health.Alerts) != 1 || !st.Health.ObservedAt.AsTime().Equal(time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("replace health: %v", st.Health)
	}
	if len(st.HealthSources) != 2 || st.HealthSources[0].Source != "alpha" || st.HealthSources[1].Source != "override" ||
		st.HealthSources[1].Mode != pb.HealthReportApplyMode_Replace {
		t.Errorf("health sources: %v", st.HealthSources)
	}
	if st.GetFabricManagerStatus() != "not_running" || st.FabricManagerStatusDetails.FabricManagerState != pb.FabricManagerState_FABRIC_MANAGER_STATE_NOT_OK ||
		st.FabricManagerStatusDetails.GetReason() != "down" || st.FabricManagerStatusDetails.GetErrorMessage() != "e" {
		t.Errorf("fabric manager: %v", st.FabricManagerStatusDetails)
	}

	// Errors and misses.
	_, err = s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{})
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	_, err = s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{SwitchIds: swfTestIDs(101, func(int) *pb.SwitchId { return &pb.SwitchId{Id: a} })})
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")
	if _, err = s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{SwitchIds: []*pb.SwitchId{{Id: "not-a-switch-id"}}}); swfTestCode(err) != codes.InvalidArgument {
		t.Errorf("bad id: %v", err)
	}
	unknown, err := explorermodel.SwitchIDFromHardwareInfo("swf-unknown-"+tag, "NVIDIA", "swps-test")
	if err != nil {
		t.Fatal(err)
	}
	got, err = s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{SwitchIds: []*pb.SwitchId{{Id: unknown.String()}}})
	if err != nil || len(got.Switches) != 0 {
		t.Errorf("unknown id: %v, %v", got, err)
	}
	// A controller state Core's model does not know fails the query.
	swpsTestExec(t, s, `UPDATE switches SET controller_state = '{"state":"frobnicating"}'::jsonb WHERE id = $1`, bare)
	if _, err = s.FindSwitchesByIds(ctx, &pb.SwitchesByIdsRequest{SwitchIds: []*pb.SwitchId{{Id: bare}}}); swfTestCode(err) != codes.Internal {
		t.Errorf("bad state: %v", err)
	}
	swpsTestExec(t, s, `UPDATE switches SET controller_state = '{"state":"ready"}'::jsonb WHERE id = $1`, bare)
}

func TestFindPowerShelvesByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tag := swpsTestTag()
	rackID := "swf-ps-rack-" + tag
	seg := newDhcpTestSegment(t, s, "swf-ps-"+tag, "underlay", "10.215.2.0/24", "", "dynamic")

	bmcA := swpsTestMAC("02:7B")
	a := swpsTestPowerShelf(t, s, "psf-a-"+tag, bmcA, rackID)
	bare := swpsTestPowerShelf(t, s, "psf-bare-"+tag, nil, nil)
	bmcIface := swpsTestInterface(t, s, seg, "power_shelf", a, bmcA, "10.215.2.10", "Bmc")

	stateVersion := "V5-T" + swfItoa(time.Now().Add(-time.Hour).UnixMicro())
	swpsTestExec(t, s, `UPDATE power_shelves SET
			controller_state = '{"state": "maintenance", "request": {"initiator": "kf", "operation": {"operation": "poweroff"}, "requested_at": "2026-01-02T03:04:05.5Z"}, "operation": {"operation": "poweroff"}}'::jsonb,
			controller_state_version = $2,
			controller_state_outcome = '{"outcome":"error","err":"bmc unreachable"}'::jsonb,
			status = '{"shelf_name":"shelf-a","power_state":"poweringoff","health_status":"warning"}'::jsonb,
			health_reports = '{"replace":null,"merges":{"hw":{"source":"hw","observed_at":"2026-01-01T00:00:00Z","successes":[],"alerts":[{"id":"Psu","message":"psu2 failed","classifications":["Hardware"]}]}}}'::jsonb,
			labels = '{"row":"7"}'::jsonb, description = 'shelf a', version = 'V2-T1700000000000001',
			nvlink_domain_uuid = '0b0e4f5c-aaaa-bbbb-cccc-444455556666'
		WHERE id = $1`, a, stateVersion)

	got, err := s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{PowerShelfIds: []*pb.PowerShelfId{{Id: a}, {Id: bare}}})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*pb.PowerShelf{}
	for _, ps := range got.PowerShelves {
		byID[ps.GetId().GetId()] = ps
	}
	if len(got.PowerShelves) != 2 || byID[a] == nil || byID[bare] == nil {
		t.Fatalf("power shelves: %v", got.PowerShelves)
	}

	ps := byID[a]
	st := ps.Status
	wantState := `{"state":"maintenance","operation":{"operation":"poweroff","graceful":false},"request":{"requested_at":"2026-01-02T03:04:05.500Z","initiator":"kf","operation":{"operation":"poweroff","graceful":false}}}`
	if ps.ControllerState != wantState || st.GetControllerState() != wantState || st.Lifecycle.State != wantState {
		t.Errorf("state: %q", ps.ControllerState)
	}
	if ps.StateVersion != stateVersion || st.Lifecycle.Version != stateVersion || ps.Version != "V2-T1700000000000001" {
		t.Errorf("versions: %q %q %q", ps.StateVersion, st.Lifecycle.Version, ps.Version)
	}
	// Core gives the status no state_reason and no SLA; the lifecycle carries
	// the stored outcome.
	if st.StateReason != nil || st.StateSla == nil || st.StateSla.Sla != nil || st.StateSla.TimeInStateAboveSla ||
		st.Lifecycle.Sla == nil || st.Lifecycle.Sla.Sla != nil || st.Lifecycle.Sla.TimeInStateAboveSla {
		t.Errorf("status reason/sla: %v %v %v", st.StateReason, st.StateSla, st.Lifecycle.Sla)
	}
	if r := st.Lifecycle.StateReason; r.GetOutcome() != pb.ControllerStateOutcome_ERROR || r.GetOutcomeMsg() != "bmc unreachable" || r.SourceRef != nil {
		t.Errorf("lifecycle state_reason: %v", r)
	}
	if st.GetShelfName() != "shelf-a" || st.GetPowerState() != "poweringoff" || st.GetHealthStatus() != "warning" {
		t.Errorf("status: %v", st)
	}
	if h := st.Health; h.GetSource() != "power-shelf-aggregate-health" || len(h.Alerts) != 1 || h.Alerts[0].Id != "Psu" || h.Alerts[0].Message != "psu2 failed" ||
		time.Since(h.ObservedAt.AsTime()) > time.Minute {
		t.Errorf("health: %v", h)
	}
	if len(st.HealthSources) != 1 || st.HealthSources[0].Source != "hw" || st.HealthSources[0].Mode != pb.HealthReportApplyMode_Merge {
		t.Errorf("health sources: %v", st.HealthSources)
	}
	if ps.Config.Name != "psf-a-"+tag || ps.Config.GetCapacity() != 100 || ps.Config.GetVoltage() != 240 {
		t.Errorf("config: %v", ps.Config)
	}
	if b := ps.BmcInfo; b.GetIp() != "10.215.2.10" || b.GetMac() != bmcA || b.GetMachineInterfaceId().GetValue() != bmcIface {
		t.Errorf("bmc_info: %v", b)
	}
	if md := ps.Metadata; md.Name != "psf-a-"+tag || md.Description != "shelf a" || len(md.Labels) != 1 || md.Labels[0].Key != "row" || md.Labels[0].GetValue() != "7" {
		t.Errorf("metadata: %v", md)
	}
	if ps.GetRackId().GetId() != rackID || ps.GetNvlinkDomainUuid().GetValue() != "0b0e4f5c-aaaa-bbbb-cccc-444455556666" || ps.Deleted != nil {
		t.Errorf("rack %v nvlink %v deleted %v", ps.RackId, ps.NvlinkDomainUuid, ps.Deleted)
	}

	ps = byID[bare]
	st = ps.Status
	if ps.ControllerState != `{"state":"initializing"}` || st.Lifecycle.State != `{"state":"initializing"}` || st.ShelfName != nil || st.PowerState != nil ||
		st.HealthStatus != nil || st.Lifecycle.StateReason != nil || ps.BmcInfo != nil || ps.RackId != nil || ps.NvlinkDomainUuid != nil ||
		st.Health.GetSource() != "power-shelf-aggregate-health" || len(st.HealthSources) != 0 {
		t.Errorf("bare: %v", ps)
	}

	swpsTestExec(t, s, `UPDATE power_shelves SET deleted = '2026-03-04T05:06:07Z', status = 'null'::jsonb WHERE id = $1`, bare)
	got, err = s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{PowerShelfIds: []*pb.PowerShelfId{{Id: bare}}})
	if err != nil || len(got.PowerShelves) != 1 || !got.PowerShelves[0].Deleted.AsTime().Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) ||
		got.PowerShelves[0].Status.ShelfName != nil {
		t.Errorf("deleted shelf: %v, %v", got, err)
	}

	_, err = s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{})
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	_, err = s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{PowerShelfIds: swfTestIDs(101, func(int) *pb.PowerShelfId { return &pb.PowerShelfId{Id: a} })})
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")
	if _, err = s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{PowerShelfIds: []*pb.PowerShelfId{{Id: "nope"}}}); swfTestCode(err) != codes.InvalidArgument {
		t.Errorf("bad id: %v", err)
	}
	unknown := explorermodel.PowerShelfIDFromHardwareInfo("psf-unknown-"+tag, "NVIDIA", "swps-test").String()
	got, err = s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{PowerShelfIds: []*pb.PowerShelfId{{Id: unknown}}})
	if err != nil || len(got.PowerShelves) != 0 {
		t.Errorf("unknown id: %v, %v", got, err)
	}
	swpsTestExec(t, s, `UPDATE power_shelves SET controller_state = '{"state":"created"}'::jsonb WHERE id = $1`, bare)
	if _, err = s.FindPowerShelvesByIds(ctx, &pb.PowerShelvesByIdsRequest{PowerShelfIds: []*pb.PowerShelfId{{Id: bare}}}); swfTestCode(err) != codes.Internal {
		t.Errorf("bad state: %v", err)
	}
	swpsTestExec(t, s, `UPDATE power_shelves SET controller_state = '{"state":"ready"}'::jsonb WHERE id = $1`, bare)
}

// rkfTestRack inserts a rack as db::rack::create does.
func rkfTestRack(t *testing.T, s *Server, id, labels string) {
	t.Helper()
	swpsTestExec(t, s, `INSERT INTO racks (id, config, controller_state, controller_state_version, name, description, labels, version)
		VALUES ($1, '{}'::jsonb, '{"state":"created"}'::jsonb, 'V1-T1700000000000000', $1, '', $2::jsonb, 'V1-T1700000000000000')`, id, labels)
}

func rkfTestIDs(list *pb.RackIdList, prefix string) []string {
	var out []string
	for _, id := range list.GetRackIds() {
		if strings.HasPrefix(id.Id, prefix) {
			out = append(out, id.Id)
		}
	}
	return out
}

func TestFindRackIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	prefix := "rkf-ids-" + swpsTestTag() + "-"
	a, b, gone := prefix+"a", prefix+"b", prefix+"gone"
	rkfTestRack(t, s, a, `{"location.room":"r1","tier":"gold"}`)
	rkfTestRack(t, s, b, `{"location.room":"r2"}`)
	rkfTestRack(t, s, gone, `{"location.room":"r1"}`)
	swpsTestExec(t, s, `UPDATE racks SET deleted = now() WHERE id = $1`, gone)
	// A label value unique to this test, for the value-only search.
	unique := "v-" + prefix
	swpsTestExec(t, s, `UPDATE racks SET labels = labels || jsonb_build_object('u', $2::text) WHERE id = $1`, b, unique)

	find := func(f *pb.RackSearchFilter) []string {
		t.Helper()
		got, err := s.FindRackIds(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return rkfTestIDs(got, prefix)
	}
	swpsTestWantIDs(t, "default", find(&pb.RackSearchFilter{}), a, b)
	swpsTestWantIDs(t, "deleted only", find(&pb.RackSearchFilter{Deleted: 1}), gone)
	swpsTestWantIDs(t, "deleted include", find(&pb.RackSearchFilter{Deleted: 2}), a, b, gone)
	swpsTestWantIDs(t, "label key", find(&pb.RackSearchFilter{Label: &pb.Label{Key: "tier"}}), a)
	swpsTestWantIDs(t, "label key and value", find(&pb.RackSearchFilter{Label: &pb.Label{Key: "location.room", Value: ptr("r2")}}), b)
	swpsTestWantIDs(t, "label key and other value", find(&pb.RackSearchFilter{Label: &pb.Label{Key: "tier", Value: ptr("silver")}}))
	swpsTestWantIDs(t, "label value only", find(&pb.RackSearchFilter{Label: &pb.Label{Value: &unique}}), b)
	swpsTestWantIDs(t, "label key, deleted only", find(&pb.RackSearchFilter{Label: &pb.Label{Key: "location.room"}, Deleted: 1}), gone)

	_, err := s.FindRackIds(ctx, &pb.RackSearchFilter{Label: &pb.Label{}})
	wantStatus(t, err, codes.InvalidArgument, "finding racks based on label needs either key or a value.")
}

func TestFindRacksByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	prefix := "rkf-by-" + swpsTestTag() + "-"
	a, bare := prefix+"a", prefix+"bare"
	rkfTestRack(t, s, a, `{"location.room":"r1"}`)
	rkfTestRack(t, s, bare, `{}`)

	stateVersion := "V9-T" + swfItoa(time.Now().Add(-time.Hour).UnixMicro())
	swpsTestExec(t, s, `UPDATE racks SET
			controller_state = '{"state": "maintenance", "rack_maintenance": {"ConfigureNmxCluster": {"configure_nmx_cluster": {"WaitForSwitchCertificateJob": {"job_id": "job-7"}}}}}'::jsonb,
			controller_state_version = $2,
			controller_state_outcome = '{"outcome":"transition","source_ref":{"file":"rack.rs","line":7}}'::jsonb,
			health_reports = $3::jsonb, description = 'rack a', version = 'V3-T1700000000000002',
			rack_group_id = $4, config = '{"reprovision_requested":true}'::jsonb
		WHERE id = $1`, a, stateVersion,
		`{"replace":null,"merges":{
		   "rack-firmware":{"source":"rack-firmware","observed_at":"2026-01-01T00:00:00Z","successes":[],"alerts":[
		     {"id":"RackFirmwareMismatch","target":"sw-2","in_alert_since":"2026-01-01T02:00:00Z","message":"sw-2 at 1.0","classifications":["Hardware"]},
		     {"id":"RackFirmwareMismatch","target":"sw-1","in_alert_since":"2026-01-01T01:00:00Z","message":"sw-1 at 1.1","classifications":["PreventAllocations"]}]},
		   "leak":{"source":"leak","observed_at":"2026-01-02T00:00:00Z","successes":[{"id":"LeakSensor"}],"alerts":[]}}}`,
		"group-"+prefix)

	got, err := s.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: []*pb.RackId{{Id: a}, {Id: bare}, {Id: prefix + "missing"}}})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*pb.Rack{}
	for _, r := range got.Racks {
		byID[r.GetId().GetId()] = r
	}
	if len(got.Racks) != 2 || byID[a] == nil || byID[bare] == nil {
		t.Fatalf("racks: %v", got.Racks)
	}

	r := byID[a]
	lc := r.Status.Lifecycle
	wantState := `{"state":"maintenance","maintenance_state":{"ConfigureNmxCluster":{"configure_nmx_cluster":{"WaitForSwitchCertificateJob":{"job_id":"job-7"}}}}}`
	if lc.State != wantState || r.RackState != "Maintenance(ConfigureNmxCluster(WaitForSwitchCertificateJob(job-7)))" {
		t.Errorf("state: %q / %q", lc.State, r.RackState)
	}
	if lc.Version != stateVersion || r.Version != "V3-T1700000000000002" {
		t.Errorf("versions: %q %q", lc.Version, r.Version)
	}
	if lc.StateReason.GetOutcome() != pb.ControllerStateOutcome_TRANSITION || lc.StateReason.OutcomeMsg != nil ||
		lc.StateReason.GetSourceRef().GetFile() != "rack.rs" || lc.StateReason.GetSourceRef().GetLine() != 7 {
		t.Errorf("state_reason: %v", lc.StateReason)
	}
	if lc.Sla == nil || lc.Sla.Sla != nil || lc.Sla.TimeInStateAboveSla {
		t.Errorf("sla: %v", lc.Sla)
	}
	// The firmware mismatches are summarized into one alert on the rack.
	h := r.Status.Health
	if h.GetSource() != "rack-aggregate-health" || len(h.Successes) != 1 || h.Successes[0].Id != "LeakSensor" || len(h.Alerts) != 1 ||
		time.Since(h.ObservedAt.AsTime()) > time.Minute {
		t.Fatalf("health: %v", h)
	}
	if al := h.Alerts[0]; al.Id != "RackFirmwareMismatch" || al.Target != nil ||
		al.Message != "Firmware version mismatch in 2 rack component(s):\nsw-1 at 1.1\nsw-2 at 1.0" ||
		!al.InAlertSince.AsTime().Equal(time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)) ||
		strings.Join(al.Classifications, ",") != "Hardware,PreventAllocations" {
		t.Errorf("mismatch summary: %v", al)
	}
	if hs := r.Status.HealthSources; len(hs) != 2 || hs[0].Source != "leak" || hs[1].Source != "rack-firmware" || hs[1].Mode != pb.HealthReportApplyMode_Merge {
		t.Errorf("health sources: %v", hs)
	}
	if r.GetRackGroupId().GetId() != "group-"+prefix || r.Config == nil || r.Deleted != nil || r.Created == nil || r.Updated == nil {
		t.Errorf("group %v config %v deleted %v created %v updated %v", r.RackGroupId, r.Config, r.Deleted, r.Created, r.Updated)
	}
	if md := r.Metadata; md.Name != a || md.Description != "rack a" || len(md.Labels) != 1 || md.Labels[0].Key != "location.room" || md.Labels[0].GetValue() != "r1" {
		t.Errorf("metadata: %v", md)
	}

	r = byID[bare]
	lc = r.Status.Lifecycle
	if r.RackState != "Created" || lc.State != `{"state":"created"}` || lc.StateReason != nil || lc.Version != "V1-T1700000000000000" ||
		r.RackGroupId != nil || r.Status.Health.GetSource() != "rack-aggregate-health" || len(r.Status.Health.Alerts) != 0 || len(r.Status.HealthSources) != 0 {
		t.Errorf("bare: %v", r)
	}
	var created, updated time.Time
	if err := s.db.QueryRowContext(ctx, `SELECT created, updated FROM racks WHERE id = $1`, bare).Scan(&created, &updated); err != nil {
		t.Fatal(err)
	}
	if !r.Created.AsTime().Equal(created) || !r.Updated.AsTime().Equal(updated) {
		t.Errorf("created %v (want %v), updated %v (want %v)", r.Created.AsTime(), created, r.Updated.AsTime(), updated)
	}

	// The states the probe reads as ready and failed; a legacy `{}` outcome is
	// no outcome; a deleted rack is still found.
	swpsTestExec(t, s, `UPDATE racks SET controller_state = '{"state":"ready"}'::jsonb, controller_state_outcome = '{}'::jsonb, deleted = '2026-03-04T05:06:07Z' WHERE id = $1`, bare)
	swpsTestExec(t, s, `UPDATE racks SET controller_state = '{"cause": "2 switches failed", "state": "error"}'::jsonb WHERE id = $1`, a)
	got, err = s.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: []*pb.RackId{{Id: a}, {Id: bare}}})
	if err != nil || len(got.Racks) != 2 {
		t.Fatalf("%v, %v", got, err)
	}
	for _, r := range got.Racks {
		switch r.Id.Id {
		case bare:
			if r.RackState != "Ready" || r.Status.Lifecycle.State != `{"state":"ready"}` || r.Status.Lifecycle.StateReason != nil ||
				!r.Deleted.AsTime().Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) {
				t.Errorf("ready rack: %v", r)
			}
		case a:
			if r.RackState != "Error(2 switches failed)" ||
				r.Status.Lifecycle.State != `{"state":"error","cause":"2 switches failed","recovery_policy":"components_ready"}` {
				t.Errorf("error rack: %q %q", r.RackState, r.Status.Lifecycle.State)
			}
		}
	}

	_, err = s.FindRacksByIds(ctx, &pb.RacksByIdsRequest{})
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	_, err = s.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: swfTestIDs(101, func(int) *pb.RackId { return &pb.RackId{Id: a} })})
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")
	if got, err = s.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: swfTestIDs(100, func(int) *pb.RackId { return &pb.RackId{Id: a} })}); err != nil || len(got.Racks) != 1 {
		t.Errorf("100 ids: %v, %v", got, err)
	}
	swpsTestExec(t, s, `UPDATE racks SET controller_state = '{"state":"validating"}'::jsonb WHERE id = $1`, bare)
	if _, err = s.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: []*pb.RackId{{Id: bare}}}); swfTestCode(err) != codes.Internal {
		t.Errorf("bad state: %v", err)
	}
	swpsTestExec(t, s, `UPDATE racks SET controller_state = '{"state":"ready"}'::jsonb WHERE id = $1`, bare)
}
