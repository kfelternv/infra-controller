package machinemodel

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

func ctlVectors(t *testing.T, kind string) [][]string {
	t.Helper()
	var out [][]string
	for _, line := range strings.Split(strings.TrimRight(controllerRustVectors, "\n"), "\n") {
		fields := strings.Split(line, "\t")
		if fields[0] == kind {
			out = append(out, fields[1:])
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s vectors", kind)
	}
	return out
}

func ctlReport(t *testing.T, text string) HealthReport {
	t.Helper()
	var r HealthReport
	if err := Unmarshal([]byte(text), &r); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return r
}

func ctlJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestFxHasherMatchesRust: FxHasher.Write against rustc-hash 2.1.2 for every
// length class of hash_bytes.
func TestFxHasherMatchesRust(t *testing.T) {
	for _, v := range ctlVectors(t, "BYTES") {
		var h FxHasher
		h.Write([]byte(v[0]))
		if got := fmt.Sprintf("%#x", h.Finish()); got != v[1] {
			t.Errorf("hash of %q = %s, Rust %s", v[0], got, v[1])
		}
	}
}

// TestHealthReportHashAndSerdeMatchRust: hash_without_timestamps and the
// serde encoding of reports with repeated probes, targets, tenant messages
// and unsorted classifications.
func TestHealthReportHashAndSerdeMatchRust(t *testing.T) {
	for _, v := range ctlVectors(t, "REPORT") {
		r := ctlReport(t, v[0])
		if got := r.HealthHistoryHash(); got != v[1] {
			t.Errorf("hash of %s = %s, Rust %s", v[0], got, v[1])
		}
		if got := ctlJSON(t, r.NormalizedForSerde()); got != v[2] {
			t.Errorf("encoding = %s, Rust %s", got, v[2])
		}
	}
}

// TestHealthReportMergeMatchesRust: HealthReport::merge, including an alert
// replacing a success, repeated probes on either side, classification
// union, message and tenant message joining and the earlier timestamps.
func TestHealthReportMergeMatchesRust(t *testing.T) {
	for _, v := range ctlVectors(t, "MERGE") {
		a, b := ctlReport(t, v[0]), ctlReport(t, v[1])
		bBefore := ctlJSON(t, b)
		a.Merge(b)
		if got := ctlJSON(t, a); got != v[2] {
			t.Errorf("merge\n a %s\n b %s\n = %s\n Rust %s", v[0], v[1], got, v[2])
		}
		if got := a.HealthHistoryHash(); got != v[3] {
			t.Errorf("hash of merge = %s, Rust %s", got, v[3])
		}
		if after := ctlJSON(t, b); after != bBefore {
			t.Errorf("merge changed its argument: %s -> %s", bBefore, after)
		}
	}
}

func TestHeartbeatAndStaleReportsMatchRust(t *testing.T) {
	now := time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)
	clear := func(r HealthReport) HealthReport {
		if r.ObservedAt == nil || !r.ObservedAt.Equal(now) || r.Alerts[0].InAlertSince == nil || !r.Alerts[0].InAlertSince.Equal(now) {
			t.Errorf("timestamps are not now: %+v", r)
		}
		r.ObservedAt = nil
		r.Alerts[0].InAlertSince = nil
		return r
	}
	heartbeats := ctlVectors(t, "HEARTBEAT")
	stale := ctlVectors(t, "STALE")
	for _, c := range []struct {
		report HealthReport
		want   []string
	}{
		{HeartbeatTimeoutHealthReport("forge-dpu-agent", "forge-dpu-agent", "Last seen over PT300S ago", true, false, now), heartbeats[0]},
		{HeartbeatTimeoutHealthReport("", "hardware-health", "", false, true, now), heartbeats[1]},
		{StaleAgentVersionHealthReport("forge-dpu-agent", "dpu1", "Agent version is not known", true, now), stale[0]},
	} {
		r := clear(c.report)
		if got := ctlJSON(t, r); got != c.want[0] {
			t.Errorf("report = %s, Rust %s", got, c.want[0])
		}
		if got := r.HealthHistoryHash(); got != c.want[1] {
			t.Errorf("hash = %s, Rust %s", got, c.want[1])
		}
	}
}

func TestHealthReportClassificationChecks(t *testing.T) {
	r := ctlReport(t, `{"source":"s","observed_at":null,"successes":[],"alerts":[
		{"id":"A","message":"a","classifications":["Hardware"]},
		{"id":"B","message":"b","classifications":["PreventAllocations","StopRebootForAutomaticRecoveryFromStateMachine"]},
		{"id":"C","message":"c","classifications":["PreventAllocations"]}]}`)
	if !r.IsRebootBlockedInStateMachine() || !r.HasClassification(HealthAlertClassificationPreventAllocations) || r.HasClassification(HealthAlertClassificationPreventHostStateChanges) {
		t.Errorf("classification checks on %+v", r)
	}
	if a, ok := r.FindAlertByClassification(HealthAlertClassificationPreventAllocations); !ok || a.ID != "B" {
		t.Errorf("first PreventAllocations alert = %+v, %v", a, ok)
	}
	r.Alerts = r.Alerts[:1]
	if r.IsRebootBlockedInStateMachine() {
		t.Error("reboot blocked without the classification")
	}
	var none *HealthReport
	if none.HasClassification("Hardware") || none.IsRebootBlockedInStateMachine() {
		t.Error("nil report has classifications")
	}
}

// --- aggregate health ---------------------------------------------------------

func ctlHost(t *testing.T, n byte) *Machine {
	t.Helper()
	id := NewMachineID(MachineIDSourceTpm, [32]byte{n}, MachineTypeHost)
	m := &Machine{ID: id, HealthReports: HealthReportSources{Merges: map[string]HealthReport{}}}
	m.Row.ID = id
	m.State.Value = ManagedHostStateReady{}
	return m
}

func ctlDpu(t *testing.T, n byte) *Machine {
	t.Helper()
	id := dpu(t, n)
	m := &Machine{ID: id.MachineID, HealthReports: HealthReportSources{Merges: map[string]HealthReport{}}}
	m.Row.ID = id.MachineID
	return m
}

// ctlHR is the Rust tests' `hr` helper (crates/api-core/src/tests/machine_health.rs:924):
// every alert carries PreventHostStateChanges.
func ctlHR(source string, successes [][2]string, alerts [][3]string) HealthReport {
	r := HealthReport{Source: source, Successes: []HealthProbeSuccess{}, Alerts: []HealthProbeAlert{}}
	target := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	for _, s := range successes {
		r.Successes = append(r.Successes, HealthProbeSuccess{ID: s[0], Target: target(s[1])})
	}
	for _, a := range alerts {
		r.Alerts = append(r.Alerts, HealthProbeAlert{ID: a[0], Target: target(a[1]), Message: a[2],
			Classifications: []string{HealthAlertClassificationPreventHostStateChanges}})
	}
	return r
}

// ctlSameProbes is the Rust tests' check_reports_equal: source, successes
// and alerts, leaving timestamps out.
func ctlSameProbes(t *testing.T, what string, got *HealthReport, want HealthReport) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: no aggregate health", what)
	}
	strip := func(r HealthReport) string {
		r = r.Clone()
		r.Source, r.ObservedAt = "", nil
		for i := range r.Alerts {
			r.Alerts[i].InAlertSince = nil
		}
		b, err := Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got.Source != AggregateHostHealthSource {
		t.Errorf("%s: source = %q", what, got.Source)
	}
	if g, w := strip(*got), strip(want); g != w {
		t.Errorf("%s:\n got  %s\n want %s", what, g, w)
	}
}

var ctlNow = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

const ctlBuild = "v2026.12.06-test"

// TestDeriveAggregateHealthAggregation follows
// test_machine_health_aggregation
// (crates/api-core/src/tests/machine_health.rs:225), whose environment
// enables hardware health reports.
func TestDeriveAggregateHealthAggregation(t *testing.T) {
	cfg := DefaultHostHealthConfig()
	cfg.HardwareHealthReports = HardwareHealthReportsEnabled
	host, d := ctlHost(t, 1), ctlDpu(t, 2)
	d.Row.NetworkStatusObservation = &MachineNetworkStatusObservation{MachineID: DpuMachineID{d.ID}, AgentVersion: ptrTo(ctlBuild), ObservedAt: ctlNow}
	s := &ManagedHostStateSnapshot{HostSnapshot: host, DpuSnapshots: []*Machine{d}, ManagedState: ManagedHostStateReady{}}

	// A healthy DPU agent report and a hardware health report without
	// alerts: no alerts.
	d.HealthReports.Merges[HealthReportDpuAgentSource] = ctlHR(HealthReportDpuAgentSource, nil, nil)
	host.HealthReports.Merges["hardware-health.health"] = ctlHR("hardware-health.health", nil, nil)
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	ctlSameProbes(t, "healthy", s.AggregateHealth, ctlHR("", nil, nil))
	if s.AggregateHealth.ObservedAt == nil || !s.AggregateHealth.ObservedAt.Equal(ctlNow) {
		t.Errorf("observed_at = %v", s.AggregateHealth.ObservedAt)
	}

	// The DPU agent reports an alert.
	dpuHealth := ctlHR(HealthReportDpuAgentSource, [][2]string{{"Success1", ""}}, [][3]string{{"Failure1", "", "Reason1"}})
	d.HealthReports.Merges[HealthReportDpuAgentSource] = dpuHealth
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	ctlSameProbes(t, "dpu alert", s.AggregateHealth, dpuHealth)

	// The same alert from hardware health with another message.
	host.HealthReports.Merges["hardware-health.health"] = ctlHR("hardware-health.health",
		[][2]string{{"Fan", "TestFan"}}, [][3]string{{"Failure1", "", "HardwareReason"}})
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	ctlSameProbes(t, "hardware merge", s.AggregateHealth, ctlHR("",
		[][2]string{{"Fan", "TestFan"}, {"Success1", ""}}, [][3]string{{"Failure1", "", "Reason1\nHardwareReason"}}))

	// A merge override turns the Fan success into an alert.
	host.HealthReports.Merges["add-host-failure"] = ctlHR("add-host-failure", nil, [][3]string{{"Fan", "TestFan", "Reason"}})
	merged := ctlHR("", [][2]string{{"Success1", ""}},
		[][3]string{{"Failure1", "", "Reason1\nHardwareReason"}, {"Fan", "TestFan", "Reason"}})
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	ctlSameProbes(t, "merge override", s.AggregateHealth, merged)

	// A blank replace override on the host empties the aggregate.
	blank := ctlHR("replace-host-report", nil, nil)
	host.HealthReports.Replace = &blank
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	ctlSameProbes(t, "replace override", s.AggregateHealth, ctlHR("", nil, nil))
	if blank.Source != "replace-host-report" || blank.ObservedAt != nil {
		t.Errorf("the stored replace report was changed: %+v", blank)
	}

	// Removing it brings the merged report back.
	host.HealthReports.Replace = nil
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	ctlSameProbes(t, "replace removed", s.AggregateHealth, merged)
}

// TestDeriveAggregateHealthDpuReplace follows
// test_dpu_replace_override_replaces_dpu_health_contribution
// (machine_health.rs:521).
func TestDeriveAggregateHealthDpuReplace(t *testing.T) {
	cfg := DefaultHostHealthConfig()
	host, d := ctlHost(t, 1), ctlDpu(t, 2)
	d.Row.NetworkStatusObservation = &MachineNetworkStatusObservation{MachineID: DpuMachineID{d.ID}, AgentVersion: ptrTo(ctlBuild), ObservedAt: ctlNow}
	d.HealthReports.Merges[HealthReportDpuAgentSource] = ctlHR(HealthReportDpuAgentSource, nil, nil)
	d.HealthReports.Merges["manual-dpu-merge"] = ctlHR("manual-dpu-merge", nil, [][3]string{{"ManualDpuMerge", "DPU", "Manual DPU merge alert"}})
	s := &ManagedHostStateSnapshot{HostSnapshot: host, DpuSnapshots: []*Machine{d}, ManagedState: ManagedHostStateReady{}}

	ids := func() string {
		var out []string
		for _, a := range s.AggregateHealth.Alerts {
			out = append(out, a.ID)
		}
		return strings.Join(out, ",")
	}
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	if got := ids(); got != "ManualDpuMerge" {
		t.Errorf("alerts with a DPU merge report = %s", got)
	}
	replace := ctlHR("manual-dpu-replace", nil, [][3]string{{"ManualDpuReplace", "DPU", "Manual DPU replace alert"}})
	d.HealthReports.Replace = &replace
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	if got := ids(); got != "ManualDpuReplace" {
		t.Errorf("alerts with a DPU replace report = %s", got)
	}
	d.HealthReports.Replace = nil
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	if got := ids(); got != "ManualDpuMerge" {
		t.Errorf("alerts after removing the DPU replace report = %s", got)
	}
}

// TestDeriveAggregateHealthRackOnlyAlerts is
// rack_only_alerts_are_not_host_health
// (crates/api-model/src/machine/mod.rs:5956).
func TestDeriveAggregateHealthRackOnlyAlerts(t *testing.T) {
	alert := func(id, target string, classifications ...string) HealthProbeAlert {
		a := HealthProbeAlert{ID: id, InAlertSince: &ctlNow, Message: "test alert", Classifications: classifications}
		if target != "" {
			a.Target = &target
		}
		return a
	}
	contains := func(r *HealthReport, a HealthProbeAlert) bool {
		for _, have := range r.Alerts {
			if reflect.DeepEqual(have, a) {
				return true
			}
		}
		return false
	}
	missing := alert(HealthProbeIDMissingRackComponent, "switch", HealthAlertClassificationHardware)
	other := alert("RackLeak", "", HealthAlertClassificationPreventAllocations)
	firmware := alert(HealthProbeIDRackFirmwareMismatch, "compute/BMC", HealthAlertClassificationHardware)

	for _, replace := range []bool{false, true} {
		report := HealthReport{Source: "test", ObservedAt: &ctlNow,
			Successes: []HealthProbeSuccess{{ID: "RackProbe"}},
			Alerts:    []HealthProbeAlert{missing, firmware, other}}
		sources := HealthReportSources{Merges: map[string]HealthReport{}}
		if replace {
			r := report.Clone()
			sources.Replace = &r
		} else {
			sources.Merges[report.Source] = report.Clone()
		}
		before := ctlJSON(t, sources)

		// The Rust fixture is a host without DPU snapshots.
		s := &ManagedHostStateSnapshot{HostSnapshot: ctlHost(t, 1), ManagedState: ManagedHostStateReady{}, RackHealthOverrides: &sources}
		previous := report.Clone()
		s.AggregateHealth = &previous
		s.DeriveAggregateHealth(DefaultHostHealthConfig(), ctlBuild, ctlNow)
		if contains(s.AggregateHealth, missing) || contains(s.AggregateHealth, firmware) || !contains(s.AggregateHealth, other) {
			t.Errorf("replace=%v: aggregate alerts = %s", replace, ctlJSON(t, s.AggregateHealth.Alerts))
		}
		if len(s.AggregateHealth.Successes) != 1 || s.AggregateHealth.Successes[0].ID != "RackProbe" {
			t.Errorf("replace=%v: successes = %+v", replace, s.AggregateHealth.Successes)
		}
		if after := ctlJSON(t, sources); after != before {
			t.Errorf("replace=%v: rack overrides changed: %s", replace, after)
		}

		// A host-owned alert of the same name stays.
		s.HostSnapshot.HealthReports.Merges["test"] = HealthReport{Source: "test", ObservedAt: &ctlNow,
			Successes: []HealthProbeSuccess{}, Alerts: []HealthProbeAlert{missing, firmware}}
		s.DeriveAggregateHealth(DefaultHostHealthConfig(), ctlBuild, ctlNow)
		if !contains(s.AggregateHealth, missing) || !contains(s.AggregateHealth, firmware) {
			t.Errorf("replace=%v: host-owned alerts were filtered: %s", replace, ctlJSON(t, s.AggregateHealth.Alerts))
		}
	}
}

// TestDeriveAggregateHealthBranches covers the remaining branches of
// derive_aggregate_health (mod.rs:697-819) against the Rust text.
func TestDeriveAggregateHealthBranches(t *testing.T) {
	heartbeat := func(target string) HealthProbeAlert {
		return HeartbeatTimeoutAlert(target, "", true, false, ctlNow)
	}
	newSnapshot := func() (*ManagedHostStateSnapshot, *Machine) {
		host, d := ctlHost(t, 1), ctlDpu(t, 2)
		d.Row.NetworkStatusObservation = &MachineNetworkStatusObservation{MachineID: DpuMachineID{d.ID}, AgentVersion: ptrTo(ctlBuild), ObservedAt: ctlNow}
		return &ManagedHostStateSnapshot{HostSnapshot: host, DpuSnapshots: []*Machine{d}, ManagedState: ManagedHostStateReady{}}, d
	}
	alertsJSON := func(s *ManagedHostStateSnapshot) string { return ctlJSON(t, s.AggregateHealth.Alerts) }

	// A DPU without an agent report: HeartbeatTimeout targeting
	// forge-dpu-agent, with PreventAllocations and PreventHostStateChanges.
	s, d := newSnapshot()
	s.DeriveAggregateHealth(DefaultHostHealthConfig(), ctlBuild, ctlNow)
	if got, want := alertsJSON(s), ctlJSON(t, []HealthProbeAlert{heartbeat("forge-dpu-agent")}); got != want {
		t.Errorf("missing agent report: %s, want %s", got, want)
	}
	if s.IsUsableAsInstance(false) == nil || s.IsUsableAsInstance(false).Code != NotAllocatableHealthAlert || s.IsUsableAsInstance(true) != nil {
		t.Errorf("usable as instance with a heartbeat timeout: %v / %v", s.IsUsableAsInstance(false), s.IsUsableAsInstance(true))
	}

	// Hardware health Enabled without a host hardware health report: a
	// second HeartbeatTimeout targeting hardware-health.
	cfg := DefaultHostHealthConfig()
	cfg.HardwareHealthReports = HardwareHealthReportsEnabled
	s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
	if got, want := alertsJSON(s), ctlJSON(t, []HealthProbeAlert{heartbeat("forge-dpu-agent"), heartbeat("hardware-health")}); got != want {
		t.Errorf("missing hardware health: %s, want %s", got, want)
	}

	// Hardware health report modes.
	hw := func() HealthReport {
		return ctlHR("hardware-health.x", [][2]string{{"Fan", "f"}}, [][3]string{{"Temp", "", "hot"}})
	}
	for _, c := range []struct {
		mode        HardwareHealthReportsConfig
		wantAlerts  string
		storedClass int
	}{
		{HardwareHealthReportsDisabled, `[]`, 1},
		{HardwareHealthReportsMonitorOnly, `[{"id":"Temp","message":"hot","classifications":[]}]`, 0},
		{HardwareHealthReportsEnabled, `[{"id":"Temp","message":"hot","classifications":["PreventHostStateChanges"]}]`, 1},
	} {
		s, d := newSnapshot()
		d.HealthReports.Merges[HealthReportDpuAgentSource] = ctlHR(HealthReportDpuAgentSource, nil, nil)
		s.HostSnapshot.HealthReports.Merges["hardware-health.x"] = hw()
		cfg := DefaultHostHealthConfig()
		cfg.HardwareHealthReports = c.mode
		s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
		if got := alertsJSON(s); got != c.wantAlerts {
			t.Errorf("hardware health mode %d: alerts %s, want %s", c.mode, got, c.wantAlerts)
		}
		// MonitorOnly clears the classifications of the stored report too.
		if n := len(s.HostSnapshot.HealthReports.Merges["hardware-health.x"].Alerts[0].Classifications); n != c.storedClass {
			t.Errorf("hardware health mode %d: stored report has %d classifications, want %d", c.mode, n, c.storedClass)
		}
	}

	// DPU alerts are kept without classifications while the state
	// suppresses DPU alerts; the stored DPU report keeps them.
	s, d = newSnapshot()
	d.HealthReports.Merges[HealthReportDpuAgentSource] = ctlHR(HealthReportDpuAgentSource, nil, [][3]string{{"Bgp", "", "down"}})
	s.ManagedState = ManagedHostStateDPUInit{}
	s.DeriveAggregateHealth(DefaultHostHealthConfig(), ctlBuild, ctlNow)
	if got := alertsJSON(s); got != `[{"id":"Bgp","message":"down","classifications":[]}]` {
		t.Errorf("suppressed DPU alerts = %s", got)
	}
	if n := len(d.HealthReports.Merges[HealthReportDpuAgentSource].Alerts[0].Classifications); n != 1 {
		t.Errorf("stored DPU agent report has %d classifications", n)
	}

	// Stale agent versions (network.rs:122).
	superseded := ctlNow.Add(-25 * time.Hour)
	for _, c := range []struct {
		name       string
		version    *string
		superseded *time.Time
		prevent    bool
		want       string
	}{
		{"unknown version", nil, nil, true,
			`[{"id":"StaleAgentVersion","target":"` + d.ID.String() + `","in_alert_since":"2026-12-06T10:00:00Z","message":"Agent version is not known","classifications":["PreventAllocations"]}]`},
		{"current version", ptrTo(ctlBuild), &superseded, true, `[]`},
		{"stale beyond the threshold", ptrTo("v1"), &superseded, false,
			`[{"id":"StaleAgentVersion","target":"` + d.ID.String() + `","in_alert_since":"2026-12-06T10:00:00Z","message":"Agent version is v1, which is out of date since 2026-12-05T09:00:00Z","classifications":[]}]`},
		{"stale within the threshold", ptrTo("v1"), ptrTo(ctlNow.Add(-24 * time.Hour)), true, `[]`},
		{"stale since an unknown time", ptrTo("v1"), nil, true, `[]`},
	} {
		s, d := newSnapshot()
		d.HealthReports.Merges[HealthReportDpuAgentSource] = ctlHR(HealthReportDpuAgentSource, nil, nil)
		d.Row.NetworkStatusObservation.AgentVersion = c.version
		d.Row.NetworkStatusObservation.AgentVersionSupersededAt = c.superseded
		cfg := DefaultHostHealthConfig()
		cfg.PreventAllocationsOnStaleDpuAgentVersion = c.prevent
		s.DeriveAggregateHealth(cfg, ctlBuild, ctlNow)
		if got := alertsJSON(s); got != c.want {
			t.Errorf("%s: alerts %s, want %s", c.name, got, c.want)
		}
	}

	// A DPU replace report that is a hardware health source follows the
	// hardware health mode and replaces the DPU's whole contribution.
	s, d = newSnapshot()
	replace := ctlHR("hardware-health.dpu", nil, [][3]string{{"Temp", "", "hot"}})
	d.HealthReports.Replace = &replace
	s.DeriveAggregateHealth(DefaultHostHealthConfig(), ctlBuild, ctlNow)
	if got := alertsJSON(s); got != `[]` {
		t.Errorf("disabled hardware health DPU replace report: %s", got)
	}
}

// --- machine and snapshot methods ----------------------------------------------

func ptrTo[T any](v T) *T { return &v }

func TestMachineControllerMethods(t *testing.T) {
	host := ctlHost(t, 1)
	d1, d2 := dpu(t, 2), dpu(t, 3)
	mac := func(s string) MAC {
		var m MAC
		if err := m.serdeDecode([]byte(`"` + s + `"`)); err != nil {
			t.Fatal(err)
		}
		return m
	}
	underlay, admin := NetworkSegmentTypeUnderlay, NetworkSegmentTypeAdmin

	// bmc_addr
	if _, ok := host.BmcAddr(); ok {
		t.Error("BmcAddr without an IP")
	}
	host.Row.BmcInfo.IP = &IPAddr{netip.MustParseAddr("192.0.2.7")}
	if got, _ := host.BmcAddr(); got.String() != "192.0.2.7:443" {
		t.Errorf("BmcAddr = %s", got)
	}
	host.Row.BmcInfo.Port = ptrTo(uint16(8443))
	if got, _ := host.BmcAddr(); got.String() != "192.0.2.7:8443" {
		t.Errorf("BmcAddr = %s", got)
	}

	// dpf_id (dpf_id_uses_lowercase_mac_octets_and_hyphens, mod.rs:4382)
	if _, ok := host.DpfID(); ok {
		t.Error("DpfID without a BMC MAC")
	}
	host.Row.BmcInfo.Mac = ptrTo(mac("9C:63:C0:E6:B4:3D"))
	if got, _ := host.DpfID(); got != "9c-63-c0-e6-b4-3d" {
		t.Errorf("DpfID = %s", got)
	}

	// bmc_vendor (machine_bmc_vendor_delegates_to_hardware_info, mod.rs:5233;
	// uefi_password_changes_unlock_dell_and_lenovo_xcc, mod.rs:5264)
	for _, c := range []struct {
		info   string
		vendor BMCVendor
		unlock bool
	}{
		{``, BMCVendorUnknown, false},
		{`{"machine_type":"x86_64"}`, BMCVendorUnknown, false},
		{`{"dmi_data":null}`, BMCVendorUnknown, false},
		{`{"dmi_data":{"sys_vendor":"Dell Inc."}}`, BMCVendorDell, true},
		{`{"dmi_data":{"sys_vendor":"Lenovo"}}`, BMCVendorLenovo, true},
		{`{"dmi_data":{"sys_vendor":"https://www.mellanox.com"}}`, BMCVendorNvidia, false},
		{`{"dmi_data":{"sys_vendor":"NVIDIA"}}`, BMCVendorNvidia, false},
		{`{"dmi_data":{"sys_vendor":"Supermicro"}}`, BMCVendorSupermicro, false},
		{`{"dmi_data":{"sys_vendor":"Giga Computing"}}`, BMCVendorGigaComputing, false},
		{`{"dmi_data":{"sys_vendor":"HPE"}}`, BMCVendorHpe, false},
		{`{"dmi_data":{"sys_vendor":"dell inc."}}`, BMCVendorUnknown, false},
	} {
		host.HardwareInfo = json.RawMessage(c.info)
		vendor, err := host.BmcVendor()
		unlock, _ := host.NeedsBmcUnlockForUefiSetup()
		if err != nil || vendor != c.vendor || unlock != c.unlock {
			t.Errorf("BmcVendor(%s) = %s, unlock %v, %v", c.info, vendor, unlock, err)
		}
		if vendor.IsDell() != (c.vendor == BMCVendorDell) || vendor.IsLenovo() != (c.vendor == BMCVendorLenovo) || vendor.IsUnknown() != (c.vendor == BMCVendorUnknown) {
			t.Errorf("vendor predicates of %s", vendor)
		}
	}
	if BMCVendorLenovoAMI.String() != "lenovoami" || BMCVendorGigaComputing.ToPascalCase() != "GigaComputing" {
		t.Error("BMCVendor names")
	}
	host.HardwareInfo = json.RawMessage(`{"dmi_data":7}`)
	if _, err := host.BmcVendor(); err == nil {
		t.Error("BmcVendor accepted dmi_data that is not an object")
	}
	host.HardwareInfo = nil

	// associated_dpu_machine_ids, primary_attached_dpu_machine_id
	host.Row.Interfaces = []MachineInterfaceSnapshot{
		{MacAddress: mac("10:00:00:00:00:01"), AttachedDpuMachineID: &d2, NetworkSegmentType: &admin},
		{MacAddress: mac("01:00:00:00:00:01"), NetworkSegmentType: &underlay},
		{MacAddress: mac("20:00:00:00:00:01"), AttachedDpuMachineID: &d1, PrimaryInterface: true, BootInterfaceID: ptrTo("NIC.Slot.1-1")},
		{MacAddress: mac("30:00:00:00:00:01"), AttachedDpuMachineID: &d2},
	}
	if got := host.AssociatedDpuMachineIDs(); !reflect.DeepEqual(got, []DpuMachineID{d2, d1, d2}) {
		t.Errorf("AssociatedDpuMachineIDs = %v", got)
	}
	if got, ok := host.PrimaryAttachedDpuMachineID(); !ok || got != d1 {
		t.Errorf("PrimaryAttachedDpuMachineID = %v, %v", got, ok)
	}
	dpuMachine := ctlDpu(t, 2)
	dpuMachine.Row.Interfaces = host.Row.Interfaces
	if got := dpuMachine.AssociatedDpuMachineIDs(); len(got) != 0 {
		t.Errorf("a DPU has associated DPUs: %v", got)
	}

	// Boot interface: the primary wins; without one the lowest non-underlay
	// MAC (mod.rs:6721, 6740, 6797, 6820, 6901).
	s := &ManagedHostStateSnapshot{HostSnapshot: host, ManagedState: ManagedHostStateReady{}}
	if got, ok := s.BootInterfaceMac(); !ok || got.String() != "20:00:00:00:00:01" {
		t.Errorf("BootInterfaceMac = %s, %v", got, ok)
	}
	if got, ok := s.BootInterface(); !ok || got.InterfaceID != "NIC.Slot.1-1" || got.MacAddress.String() != "20:00:00:00:00:01" {
		t.Errorf("BootInterface = %+v, %v", got, ok)
	}
	host.Row.Interfaces[2].PrimaryInterface = false
	if got, ok := s.BootInterfaceMac(); !ok || got.String() != "10:00:00:00:00:01" {
		t.Errorf("BootInterfaceMac without a primary = %s, %v", got, ok)
	}
	if _, ok := s.BootInterface(); ok {
		t.Error("BootInterface without a captured interface id")
	}
	host.Row.Interfaces = host.Row.Interfaces[1:2]
	if _, ok := s.BootInterfaceMac(); ok {
		t.Error("BootInterfaceMac with only an underlay interface")
	}
	if _, ok := host.PrimaryAttachedDpuMachineID(); ok {
		t.Error("PrimaryAttachedDpuMachineID without a primary interface")
	}

	// loopback_ip, needs_agent_upgrade, health report accessors
	if _, ok := dpuMachine.LoopbackIP(); ok {
		t.Error("LoopbackIP unset")
	}
	dpuMachine.NetworkConfig.Value.LoopbackIP = &IPAddr{netip.MustParseAddr("10.0.0.9")}
	dpuMachine.NetworkConfig.Value.LoopbackIPv6 = &IPv6Addr{netip.MustParseAddr("fd00::9")}
	if ip, ok := dpuMachine.LoopbackIP(); !ok || ip.String() != "10.0.0.9" {
		t.Errorf("LoopbackIP = %s", ip)
	}
	if ip, ok := dpuMachine.LoopbackIPv6(); !ok || ip.String() != "fd00::9" {
		t.Errorf("LoopbackIPv6 = %s", ip)
	}
	if dpuMachine.NeedsAgentUpgrade() {
		t.Error("NeedsAgentUpgrade without a decision")
	}
	dpuMachine.Row.DpuAgentUpgradeRequested = &UpgradeDecision{ShouldUpgrade: true}
	if !dpuMachine.NeedsAgentUpgrade() {
		t.Error("NeedsAgentUpgrade with should_upgrade")
	}
	if _, ok := dpuMachine.DpuAgentHealthReport(); ok {
		t.Error("DpuAgentHealthReport without a report")
	}
	dpuMachine.HealthReports.Merges[HealthReportDpuAgentSource] = ctlHR("forge-dpu-agent", nil, nil)
	dpuMachine.HealthReports.Merges[HealthReportSkuValidationSource] = ctlHR("sku-validation", nil, nil)
	dpuMachine.HealthReports.Merges[HealthReportSiteExplorerSource] = ctlHR("site-explorer", nil, nil)
	for name, f := range map[string]func() (HealthReport, bool){
		"forge-dpu-agent": dpuMachine.DpuAgentHealthReport, "sku-validation": dpuMachine.SkuValidationHealthReport, "site-explorer": dpuMachine.SiteExplorerHealthReport,
	} {
		if r, ok := f(); !ok || r.Source != name {
			t.Errorf("%s report = %+v, %v", name, r, ok)
		}
	}
}

// TestManagedHostNetworkConfigVersionSynced is
// managed_host_network_config_sync_requires_every_expected_dpu
// (mod.rs:4444).
func TestManagedHostNetworkConfigVersionSynced(t *testing.T) {
	host := ctlHost(t, 1)
	hostVersion := configversion.FromParts(3, 1_700_000_000_000_000)
	host.NetworkConfig.Version = hostVersion
	s := &ManagedHostStateSnapshot{HostSnapshot: host, ManagedState: ManagedHostStateReady{}}
	if !s.ManagedHostNetworkConfigVersionSynced() {
		t.Error("a host without topology DPUs is not synced")
	}

	d1, d2 := ctlDpu(t, 2), ctlDpu(t, 3)
	id1, id2 := DpuMachineID{d1.ID}, DpuMachineID{d2.ID}
	host.Row.Interfaces = []MachineInterfaceSnapshot{{AttachedDpuMachineID: &id1, PrimaryInterface: true}, {AttachedDpuMachineID: &id2}}
	if s.ManagedHostNetworkConfigVersionSynced() {
		t.Error("synced without DPU snapshots")
	}
	observe := func(m *Machine, v *configversion.ConfigVersion) {
		m.Row.NetworkStatusObservation = &MachineNetworkStatusObservation{MachineID: DpuMachineID{m.ID}, ObservedAt: ctlNow, NetworkConfigVersion: v}
	}
	observe(d1, &hostVersion)
	s.DpuSnapshots = []*Machine{d1}
	if s.ManagedHostNetworkConfigVersionSynced() {
		t.Error("synced with one of two DPU snapshots")
	}
	s.DpuSnapshots = []*Machine{d1, d2}
	if s.ManagedHostNetworkConfigVersionSynced() || d2.ManagedHostNetworkConfigVersionSynced(hostVersion) {
		t.Error("synced with a DPU that has no observation")
	}
	observe(d2, nil)
	if s.ManagedHostNetworkConfigVersionSynced() {
		t.Error("synced with a DPU observation without a version")
	}
	observe(d2, ptrTo(hostVersion.Increment()))
	if s.ManagedHostNetworkConfigVersionSynced() {
		t.Error("synced with a DPU on another version")
	}
	observe(d2, &hostVersion)
	if !s.ManagedHostNetworkConfigVersionSynced() || !d2.ManagedHostNetworkConfigVersionSynced(hostVersion) {
		t.Error("not synced with every DPU on the host version")
	}
	if !s.HasManagedDpus() {
		t.Error("HasManagedDpus")
	}
}

// TestIsUsableAsInstance follows the allocation tests of mod.rs:4977-5080
// and 5187.
func TestIsUsableAsInstance(t *testing.T) {
	type edit func(s *ManagedHostStateSnapshot)
	d := dpu(t, 2)
	desired := &configversion.Versioned[MachineBootInterfaceTarget]{Version: configversion.FromParts(2, 1)}
	for _, c := range []struct {
		name string
		edit edit
		code string // "" means usable
		// allowUnhealthy does not lift the reason
		evenUnhealthy bool
	}{
		{"ready host", func(*ManagedHostStateSnapshot) {}, "", false},
		{"not ready", func(s *ManagedHostStateSnapshot) { s.ManagedState = ManagedHostStateForceDeletion{} }, NotAllocatableInvalidState, true},
		{"instance row", func(s *ManagedHostStateSnapshot) { s.Instance = json.RawMessage(`{"id":"x"}`) }, NotAllocatablePendingInstanceCreation, true},
		{"force delete", func(s *ManagedHostStateSnapshot) { s.HostSnapshot.Row.ForceDeleteRequiresAdminAck = ptrTo(false) }, NotAllocatablePendingForceDeletion, true},
		{"decommission", func(s *ManagedHostStateSnapshot) { s.HostSnapshot.Row.DecommissionRequested = true }, NotAllocatablePendingDecommission, true},
		{"force delete before decommission", func(s *ManagedHostStateSnapshot) {
			s.HostSnapshot.Row.DecommissionRequested = true
			s.HostSnapshot.Row.ForceDeleteRequiresAdminAck = ptrTo(true)
		}, NotAllocatablePendingForceDeletion, true},
		{"pending maintenance", func(s *ManagedHostStateSnapshot) {
			s.HostSnapshot.MachineMaintenanceRequested = &MachineMaintenanceRequest{}
		}, NotAllocatableMaintenanceMode, true},
		{"operator maintenance", func(s *ManagedHostStateSnapshot) {
			s.HostSnapshot.HealthReports.Merges["maintenance"] = HealthReport{Source: "maintenance",
				Alerts: []HealthProbeAlert{{ID: "Maintenance", Message: "ticket"}}}
		}, NotAllocatableMaintenanceMode, true},
		{"unverified boot interface", func(s *ManagedHostStateSnapshot) { s.HostSnapshot.DesiredBootInterface = desired }, NotAllocatablePendingBootConfiguration, true},
		{"verified boot interface", func(s *ManagedHostStateSnapshot) {
			s.HostSnapshot.DesiredBootInterface = desired
			s.HostSnapshot.BootInterfaceStatusObservation = &BootInterfaceStatusObservation{ConfigVersion: desired.Version}
		}, "", false},
		{"topology DPU without snapshot", func(s *ManagedHostStateSnapshot) {
			s.HostSnapshot.Row.Interfaces = []MachineInterfaceSnapshot{{AttachedDpuMachineID: &d}}
		}, NotAllocatableNoDpuSnapshots, true},
		{"started DPU reprovision", func(s *ManagedHostStateSnapshot) {
			m := ctlDpu(t, 2)
			m.Row.ReprovisioningRequested = &ReprovisionRequest{StartedAt: &ctlNow}
			s.DpuSnapshots = []*Machine{m}
		}, NotAllocatableDpuReprovisioningStarted, true},
		{"unstarted DPU reprovision", func(s *ManagedHostStateSnapshot) {
			m := ctlDpu(t, 2)
			m.Row.ReprovisioningRequested = &ReprovisionRequest{}
			s.DpuSnapshots = []*Machine{m}
		}, "", false},
		{"health alert", func(s *ManagedHostStateSnapshot) {
			r := ctlHR("x", nil, [][3]string{{"A", "", "a"}})
			r.Alerts[0].Classifications = []string{HealthAlertClassificationPreventAllocations}
			s.AggregateHealth = &r
		}, NotAllocatableHealthAlert, false},
		{"alert without PreventAllocations", func(s *ManagedHostStateSnapshot) {
			r := ctlHR("x", nil, [][3]string{{"A", "", "a"}})
			s.AggregateHealth = &r
		}, "", false},
	} {
		s := &ManagedHostStateSnapshot{HostSnapshot: ctlHost(t, 1), ManagedState: ManagedHostStateReady{}}
		c.edit(s)
		code := func(r *NotAllocatableReason) string {
			if r == nil {
				return ""
			}
			if r.Error() == "" {
				t.Errorf("%s: empty error text", c.name)
			}
			return r.Code
		}
		if got := code(s.IsUsableAsInstance(false)); got != c.code {
			t.Errorf("%s: %q, want %q", c.name, got, c.code)
		}
		want := ""
		if c.evenUnhealthy {
			want = c.code
		}
		if got := code(s.IsUsableAsInstance(true)); got != want {
			t.Errorf("%s with allow_unhealthy: %q, want %q", c.name, got, want)
		}
	}
	// Display texts (mod.rs:296-316).
	r := &NotAllocatableReason{Code: NotAllocatableInvalidState, State: ManagedHostStateReady{}}
	if got := r.Error(); got != "the machine is in a state other than `ready`: Ready" {
		t.Errorf("invalid_state text = %q", got)
	}
}

// --- preamble guards ------------------------------------------------------------

func TestServiceVpcReconcileIsNoop(t *testing.T) {
	for _, c := range []struct {
		instance string
		noop     bool
	}{
		{``, true},
		{`null`, true},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":null,"network_config":{"interfaces":[]}}`, true},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":null,"network_config":{"interfaces":[],"service_interfaces":[]}}`, true},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":"2026-12-06T10:00:00.5+00:00","network_config":{"interfaces":[{}],"service_interfaces":[]}}`, true},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":null,"network_config":{"interfaces":[],"service_interfaces":[{"dpu_id":"x"}]}}`, false},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":"2026-12-06T10:00:00+00:00","network_config":{"service_interfaces":[{},{}]}}`, false},
		// Undecodable: never a no-op.
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","network_config":{"service_interfaces":null}}`, false},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","network_config":{"service_interfaces":{}}}`, false},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","network_config":null}`, false},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001"}`, false},
		{`{"network_config":{}}`, false},
		{`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":"yesterday","network_config":{}}`, false},
		{`[]`, false},
	} {
		s := &ManagedHostStateSnapshot{HostSnapshot: ctlHost(t, 1), Instance: json.RawMessage(c.instance)}
		if got := ServiceVpcReconcileIsNoop(s); got != c.noop {
			t.Errorf("ServiceVpcReconcileIsNoop(%s) = %v, want %v", c.instance, got, c.noop)
		}
	}
	view, err := DecodeInstanceGuardView(json.RawMessage(`{"id":"6f1c4f0a-0000-4000-8000-000000000001","deleted":"2026-12-06T10:00:00.5+00:00","network_config":{"service_interfaces":[{},{}]}}`))
	if err != nil || view.ID != "6f1c4f0a-0000-4000-8000-000000000001" || view.ServiceInterfaces != 2 ||
		view.Deleted == nil || !view.Deleted.Equal(time.Date(2026, 12, 6, 10, 0, 0, 500_000_000, time.UTC)) {
		t.Errorf("DecodeInstanceGuardView = %+v, %v", view, err)
	}
}

func TestInstanceRebootPendingRequest(t *testing.T) {
	const reboot = `{"InstanceReboot":{"machine_id":"x","instance_id":"y","bmc":{},"last_attempt_at":null}}`
	for _, c := range []struct {
		dispatch string
		present  bool
		wantErr  bool
	}{
		{``, false, false},
		{`null`, false, false},
		{`{"token":"t","owner":` + reboot + `,"started_at":"2026-12-06T10:00:00Z","settled_at":null}`, true, false},
		{`{"token":"t","owner":` + reboot + `,"started_at":"2026-12-06T10:00:00Z"}`, true, false},
		{`{"token":"t","owner":` + reboot + `,"started_at":"2026-12-06T10:00:00Z","settled_at":"2026-12-06T10:05:00Z"}`, false, false},
		{`{"token":"t","owner":{"MlxAdmin":{"machine_id":"x","command":"Lock"}},"started_at":"2026-12-06T10:00:00Z","settled_at":null}`, false, false},
		{`{"token":"t","owner":{"MlxAdmin":{"machine_id":"x","command":"Lock"}},"started_at":"2026-12-06T10:00:00Z","settled_at":"2026-12-06T10:05:00Z"}`, false, false},
		// Not classifiable: an error, never "no request".
		{`{"token":"t","started_at":"2026-12-06T10:00:00Z","settled_at":null}`, false, true},
		{`{"token":"t","owner":"InstanceReboot","settled_at":null}`, false, true},
		{`{"token":"t","owner":{"SomethingNew":{}},"settled_at":null}`, false, true},
		{`{"token":"t","owner":{"SomethingNew":{}},"settled_at":"2026-12-06T10:05:00Z"}`, false, true},
		{`{"token":"t","owner":{"InstanceReboot":{},"MlxAdmin":{}},"settled_at":null}`, false, true},
		{`{"token":"t","owner":` + reboot + `,"settled_at":"soon"}`, false, true},
		{`{"token":"t","owner":` + reboot + `,"settled_at":5}`, false, true},
		{`"pending"`, false, true},
	} {
		host := ctlHost(t, 1)
		host.Row.HardwareDispatch = json.RawMessage(c.dispatch)
		present, err := InstanceRebootPendingRequest(&ManagedHostStateSnapshot{HostSnapshot: host})
		if present != c.present || (err != nil) != c.wantErr {
			t.Errorf("InstanceRebootPendingRequest(%s) = %v, %v; want %v, error %v", c.dispatch, present, err, c.present, c.wantErr)
		}
	}
}
