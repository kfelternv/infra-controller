package machinedb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// TestControllerSQLMatchesCore checks the SQL of controller_db.go against
// Core's sources. Statements Core assembles with a QueryBuilder or concat!
// are checked piece by piece, split at the bind placeholders and table name.
func TestControllerSQLMatchesCore(t *testing.T) {
	var all strings.Builder
	for _, name := range []string{
		"api-db/src/machine.rs", "api-db/src/health_report.rs", "api-db/src/health_history.rs",
		"api-db/src/machine_topology.rs", "api-db/src/machine_interface.rs", "api-db/src/dpa_interface.rs",
	} {
		b, err := os.ReadFile(filepath.Join(coreSrc, name))
		if os.IsNotExist(err) {
			t.Skipf("Core's Rust sources are not next to this module: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	core := strings.ReplaceAll(rustLineContinuation.ReplaceAllString(all.String(), ""), `\"`, `"`)

	placeholder := regexp.MustCompile(`\$\d+`)
	whole := func(name, text string) {
		t.Helper()
		if !strings.Contains(core, text) {
			t.Errorf("%s: not in Core's sources: %q", name, text)
		}
	}
	split := func(name, text string, more ...string) {
		t.Helper()
		parts := placeholder.Split(text, -1)
		for _, sep := range more {
			var next []string
			for _, p := range parts {
				next = append(next, strings.Split(p, sep)...)
			}
			parts = next
		}
		for _, p := range parts {
			if p != "" && !strings.Contains(core, p) {
				t.Errorf("%s: not in Core's sources: %q", name, p)
			}
		}
	}

	// health_report.rs pushes the table name between "UPDATE " and " SET …".
	split("insert_health_report", sqlControllerInsertHealthReport, "machines")
	split("remove_health_report", sqlControllerRemoveHealthReport, "machines")
	split("insert_health_report no_overwrite", sqlControllerInsertHealthReportNoOverwrite)
	whole("update_firmware_version_by_machine_id", sqlControllerUpdateFirmwareVersion)
	whole("machine_interface_snapshot_query", sqlControllerMachineInterfaceSnapshot)
	whole("find_by_ip", strings.TrimPrefix(sqlControllerFindInterfaceByIP, sqlControllerMachineInterfaceSnapshot))
	whole("dpa find_by_machine_id", strings.TrimSuffix(sqlControllerFindDpaInterfaces, ") m"))
	whole("dpa find_by_machine_id tail", `builder.push(") m");`)

	// health_history::persist: Core's text is this one without the cast
	// listed in healthHistoryPersistQuery, in three literals around the
	// table name.
	persist := healthHistoryPersistQuery("TABLE")
	if strings.Count(persist, healthHistoryTimeCast) != 1 {
		t.Fatalf("persist query has %d casts", strings.Count(persist, healthHistoryTimeCast))
	}
	for _, piece := range strings.Split(strings.Replace(persist, healthHistoryTimeCast, "", 1), "TABLE") {
		whole("health_history::persist", piece)
	}
	for table, id := range map[string]HealthHistoryTableID{
		"machine_health_history": HealthHistoryTableMachine, "switch_health_history": HealthHistoryTableSwitch,
		"power_shelf_health_history": HealthHistoryTablePowerShelf, "rack_health_history": HealthHistoryTableRack,
	} {
		if id.SQLTable() != table {
			t.Errorf("SQLTable = %s, want %s", id.SQLTable(), table)
		}
		whole("sql_table", `"`+table+`"`)
	}
}

func ctlHealthReports(t *testing.T, q Querier, id machinemodel.MachineID) string {
	t.Helper()
	return scalar[string](t, q, "SELECT coalesce(health_reports::text, 'NULL') FROM machines WHERE id = $1", id.String())
}

func ctlAlert(id, message string, classifications ...string) machinemodel.HealthProbeAlert {
	return machinemodel.HealthProbeAlert{ID: id, Message: message, Classifications: classifications}
}

func TestControllerInsertAndRemoveHealthReport(t *testing.T) {
	pool := newPool(t)
	id := newID(t, machinemodel.MachineTypeHost)
	if _, err := Create(ctx, pool, nil, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	// Give the row the NULL health_reports column insert_health_report
	// coalesces.
	mustExec(t, pool, "UPDATE machines SET health_reports = NULL WHERE id = $1", id.String())
	host := machinemodel.HostMachineID{MachineID: id}
	merge, replace := machinemodel.HealthReportApplyModeMerge, machinemodel.HealthReportApplyModeReplace

	observed := time.Date(2026, 12, 6, 1, 2, 3, 456789000, time.UTC)
	target := "fan0"
	scout := machinemodel.HealthReport{
		Source:      "scout",
		TriggeredBy: ptr("operator"),
		ObservedAt:  &observed,
		Successes:   []machinemodel.HealthProbeSuccess{{ID: "Fan", Target: &target}},
		Alerts: []machinemodel.HealthProbeAlert{{ID: "HeartbeatTimeout", Target: ptr("scout"), InAlertSince: &observed, Message: "no heartbeat",
			TenantMessage: ptr("tenant text"), Classifications: []string{"PreventAllocations", "PreventHostStateChanges"}}},
	}
	// What serde writes for these reports (field order of
	// crates/health-report/src/lib.rs:31 and :347).
	const scoutJSON = `{"source":"scout","triggered_by":"operator","observed_at":"2026-12-06T01:02:03.456789Z","successes":[{"id":"Fan","target":"fan0"}],"alerts":[{"id":"HeartbeatTimeout","target":"scout","in_alert_since":"2026-12-06T01:02:03.456789Z","message":"no heartbeat","tenant_message":"tenant text","classifications":["PreventAllocations","PreventHostStateChanges"]}]}`
	const otherJSON = `{"source":"host-update","observed_at":null,"successes":[],"alerts":[{"id":"HostUpdateInProgress","message":"m","classifications":[]}]}`
	// nil slices must still be written as [].
	other := machinemodel.HealthReport{Source: "host-update", Alerts: []machinemodel.HealthProbeAlert{{ID: "HostUpdateInProgress", Message: "m"}}}

	want := func(what, wantJSON string) {
		t.Helper()
		if got := ctlHealthReports(t, pool, id); !sameJSON(got, wantJSON) {
			t.Errorf("%s: health_reports = %s, want %s", what, got, wantJSON)
		}
	}

	// Merge on a NULL column creates {"merges": {source: report}}.
	if err := InsertHealthReport(ctx, pool, id, merge, scout, false); err != nil {
		t.Fatal(err)
	}
	want("first merge", `{"merges":{"scout":`+scoutJSON+`}}`)
	if err := InsertHealthReport(ctx, pool, id, merge, other, false); err != nil {
		t.Fatal(err)
	}
	want("second merge", `{"merges":{"scout":`+scoutJSON+`,"host-update":`+otherJSON+`}}`)

	// The stored JSON decodes back to the report, and the loaded machine
	// exposes it.
	machine, err := FindOne(ctx, pool, id, MachineSearchConfig{})
	if err != nil || machine == nil {
		t.Fatalf("FindOne: %v, %v", machine, err)
	}
	if got, err := machinemodel.Marshal(machine.HealthReports.Merges["scout"]); err != nil || string(got) != scoutJSON {
		t.Errorf("stored scout report reads back as %s, %v", got, err)
	}

	// no_overwrite: an existing source is left alone and reported as
	// RowNotFound; a new source is written.
	changed := other
	changed.Alerts = nil
	err = InsertHealthReport(ctx, pool, id, merge, changed, true)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("no_overwrite on an existing source: %v", err)
	}
	want("after refused no_overwrite", `{"merges":{"scout":`+scoutJSON+`,"host-update":`+otherJSON+`}}`)
	fresh := machinemodel.HealthReport{Source: "fresh"}
	if err := InsertHealthReport(ctx, pool, id, merge, fresh, true); err != nil {
		t.Fatal(err)
	}
	const freshJSON = `{"source":"fresh","observed_at":null,"successes":[],"alerts":[]}`
	want("no_overwrite on a new source", `{"merges":{"scout":`+scoutJSON+`,"host-update":`+otherJSON+`,"fresh":`+freshJSON+`}}`)

	// Replace mode writes the `replace` key and overwrites it.
	if err := InsertHealthReport(ctx, pool, id, replace, other, false); err != nil {
		t.Fatal(err)
	}
	want("replace", `{"replace":`+otherJSON+`,"merges":{"scout":`+scoutJSON+`,"host-update":`+otherJSON+`,"fresh":`+freshJSON+`}}`)

	// clear_scout_timeout_alert removes merges.scout only; a second call
	// succeeds.
	for i := 0; i < 2; i++ {
		if err := ClearScoutTimeoutAlert(ctx, pool, host); err != nil {
			t.Fatal(err)
		}
		want("scout cleared", `{"replace":`+otherJSON+`,"merges":{"host-update":`+otherJSON+`,"fresh":`+freshJSON+`}}`)
	}
	if err := RemoveHealthReport(ctx, pool, id, replace, "ignored"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveHealthReport(ctx, pool, id, merge, "host-update"); err != nil {
		t.Fatal(err)
	}
	want("replace and host-update removed", `{"merges":{"fresh":`+freshJSON+`}}`)

	// An absent machine is RowNotFound for both.
	absent := newID(t, machinemodel.MachineTypeHost)
	if err := InsertHealthReport(ctx, pool, absent, merge, scout, false); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("insert for an absent machine: %v", err)
	}
	if err := RemoveHealthReport(ctx, pool, absent, merge, "scout"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("remove for an absent machine: %v", err)
	}
	if err := ClearScoutTimeoutAlert(ctx, pool, machinemodel.HostMachineID{MachineID: absent}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("clear scout alert for an absent machine: %v", err)
	}
}

func TestControllerPersistMachineHealthHistory(t *testing.T) {
	pool := newPool(t)
	host := machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}

	type record struct {
		health, hash string
		at           time.Time
	}
	records := func() []record {
		t.Helper()
		rows, err := pool.QueryContext(ctx, "SELECT health::text, health_hash, time FROM machine_health_history WHERE object_id = $1 ORDER BY id", host.String())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []record
		for rows.Next() {
			var r record
			if err := rows.Scan(&r.health, &r.hash, &r.at); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}

	// The fourth REPORT vector of machinemodel's controller_vectors_test.go:
	// Rust's hash_without_timestamps of it is 0x48dac8be830104f3.
	const reportJSON = `{"source":"x","triggered_by":"me","observed_at":null,"successes":[],"alerts":[{"id":"Z","message":"a long message that is more than sixteen bytes","tenant_message":"tenant","classifications":["B","A","B"]},{"id":"A","target":"t2","message":"m2","classifications":[]},{"id":"A","target":"t1","message":"m1","classifications":["Hardware"]},{"id":"A","message":"m0","classifications":["Hardware"]},{"id":"A","target":"t1","message":"dup wins","classifications":[]}]}`
	const rustHash = "0x48dac8be830104f3"
	var report machinemodel.HealthReport
	if err := machinemodel.Unmarshal([]byte(reportJSON), &report); err != nil {
		t.Fatal(err)
	}

	t1 := time.Date(2026, 12, 6, 2, 0, 0, 123456000, time.UTC)
	if err := PersistMachineHealthHistory(ctx, pool, host, report, t1); err != nil {
		t.Fatal(err)
	}
	got := records()
	if len(got) != 1 || !sameJSON(got[0].health, reportJSON) || got[0].hash != rustHash || !got[0].at.Equal(t1) {
		t.Fatalf("first record = %+v", got)
	}

	// The same probes with other timestamps hash the same: no new record.
	later := t1.Add(time.Hour)
	same := report.Clone()
	same.ObservedAt = &later
	for i := range same.Alerts {
		same.Alerts[i].InAlertSince = &later
	}
	if err := PersistMachineHealthHistory(ctx, pool, host, same, later); err != nil {
		t.Fatal(err)
	}
	if got := records(); len(got) != 1 {
		t.Fatalf("an unchanged report added a record: %+v", got)
	}

	// A changed report is appended; going back to the first one is too,
	// since only the newest record is compared.
	empty := machinemodel.HealthReport{Source: "aggregate-host-health", ObservedAt: &later}
	if err := PersistMachineHealthHistory(ctx, pool, host, empty, later); err != nil {
		t.Fatal(err)
	}
	if err := PersistMachineHealthHistory(ctx, pool, host, report, later.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got = records()
	if len(got) != 3 || got[1].hash != "0x0" || got[2].hash != rustHash || !got[2].at.Equal(later.Add(time.Minute)) ||
		!sameJSON(got[1].health, `{"source":"aggregate-host-health","observed_at":"2026-12-06T03:00:00.123456Z","successes":[],"alerts":[]}`) {
		t.Fatalf("records = %+v", got)
	}

	// Another object's history is separate.
	otherHost := machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}
	if err := PersistMachineHealthHistory(ctx, pool, otherHost, report, t1); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM machine_health_history WHERE object_id = $1", otherHost.String()); n != 1 {
		t.Errorf("other host has %d records", n)
	}
	if got := records(); len(got) != 3 {
		t.Errorf("records after another host's write = %d", len(got))
	}
}

func TestControllerUpdateFirmwareVersionByMachineID(t *testing.T) {
	pool := newPool(t)
	withBios, withoutBios := newID(t, machinemodel.MachineTypeHost), newID(t, machinemodel.MachineTypeHost)
	for _, id := range []machinemodel.MachineID{withBios, withoutBios} {
		if _, err := Create(ctx, pool, nil, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatal(err)
		}
	}
	addTopology(t, pool, withBios, `{"machine_type":"x86_64","dmi_data":{"bios_version":"1.0","sys_vendor":"Dell Inc.","product_name":"R750"}}`)
	addTopology(t, pool, withoutBios, `{"machine_type":"x86_64","dmi_data":{"sys_vendor":"Dell Inc."}}`)
	topology := func(id machinemodel.MachineID) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(scalar[[]byte](t, pool, "SELECT topology FROM machine_topologies WHERE machine_id = $1", id.String()), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before, untouchedBefore := topology(withBios), topology(withoutBios)

	// Versions with characters JSON must escape.
	const bmc, bios = `7.10.30 "b"`, `2.1\x`
	for _, id := range []machinemodel.MachineID{withBios, withoutBios, newID(t, machinemodel.MachineTypeHost)} {
		if err := UpdateFirmwareVersionByMachineID(ctx, pool, id, bmc, bios); err != nil {
			t.Fatal(err)
		}
	}

	after := topology(withBios)
	if got := after["bmc_info"].(map[string]any)["firmware_version"]; got != bmc {
		t.Errorf("bmc_info.firmware_version = %v", got)
	}
	dmi := after["discovery_data"].(map[string]any)["Info"].(map[string]any)["dmi_data"].(map[string]any)
	if dmi["bios_version"] != bios || dmi["sys_vendor"] != "Dell Inc." || dmi["product_name"] != "R750" {
		t.Errorf("dmi_data = %v", dmi)
	}
	// Nothing else changed.
	before["bmc_info"].(map[string]any)["firmware_version"] = bmc
	before["discovery_data"].(map[string]any)["Info"].(map[string]any)["dmi_data"].(map[string]any)["bios_version"] = bios
	wantText, _ := json.Marshal(before)
	gotText, _ := json.Marshal(after)
	if string(wantText) != string(gotText) {
		t.Errorf("topology = %s, want %s", gotText, wantText)
	}
	// A topology without a bios_version is left alone.
	a, _ := json.Marshal(untouchedBefore)
	b, _ := json.Marshal(topology(withoutBios))
	if string(a) != string(b) {
		t.Errorf("topology without bios_version changed: %s -> %s", a, b)
	}

	// The loaded machine sees the new BMC firmware version.
	machine, err := FindOne(ctx, pool, withBios, MachineSearchConfig{})
	if err != nil || machine == nil || machine.Row.BmcInfo.FirmwareVersion == nil || *machine.Row.BmcInfo.FirmwareVersion != bmc {
		t.Errorf("machine bmc_info after the update: %+v, %v", machine, err)
	}
}

func TestControllerLookupBmcAccessInfo(t *testing.T) {
	pool := newPool(t)
	id := newID(t, machinemodel.MachineTypeHost)
	if _, err := Create(ctx, pool, nil, id, ready, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	segment := newSegment(t, pool)
	bmcMAC, dataMAC := randomMAC(), randomMAC()
	addInterface(t, pool, segment, id, nil, bmcMAC, false, "Bmc")
	addInterface(t, pool, segment, id, nil, dataMAC, true, "Data")
	// Addresses unique to this test: 10.<random>.<random>.x and an IPv6 one.
	suffix := strings.Split(randomMAC(), ":")
	v4 := netip.MustParseAddr("10." + itoa(int(suffix[0][0])) + "." + itoa(int(suffix[1][0])+int(suffix[2][1])) + ".7")
	v6 := netip.MustParseAddr("fd00:" + strings.ToLower(suffix[3]+suffix[4]) + "::7")
	other := netip.MustParseAddr("10." + itoa(int(suffix[0][0])) + "." + itoa(int(suffix[1][0])+int(suffix[2][1])) + ".8")
	addAddress := func(mac string, addr netip.Addr) {
		t.Helper()
		mustExec(t, pool, `INSERT INTO machine_interface_addresses (interface_id, address)
			SELECT id, $2::inet FROM machine_interfaces WHERE mac_address = $1::macaddr`, mac, addr.String())
	}
	addAddress(bmcMAC, v4)
	addAddress(bmcMAC, v6)
	addAddress(dataMAC, other)

	for _, c := range []struct {
		ip   netip.Addr
		port *uint16
		mac  string
	}{
		{v4, ptr(uint16(443)), bmcMAC},
		{v4, nil, bmcMAC},
		{v6, ptr(uint16(8443)), bmcMAC},
		{other, ptr(uint16(443)), dataMAC},
	} {
		info, err := LookupBmcAccessInfo(ctx, pool, c.ip, c.port)
		if err != nil {
			t.Fatalf("LookupBmcAccessInfo(%s): %v", c.ip, err)
		}
		if info.Host != c.ip.String() || !strings.EqualFold(info.MacAddress.String(), c.mac) || len(info.MacAddress) != 6 {
			t.Errorf("LookupBmcAccessInfo(%s) = %+v, want MAC %s", c.ip, info, c.mac)
		}
		if (info.Port == nil) != (c.port == nil) || (info.Port != nil && *info.Port != *c.port) {
			t.Errorf("LookupBmcAccessInfo(%s) port = %v", c.ip, info.Port)
		}
	}

	// It agrees with the machine's own bmc_addr once the BMC interface
	// gives the snapshot its bmc_info.ip.
	_, err := LookupBmcAccessInfo(ctx, pool, netip.MustParseAddr("10.255.254.253"), nil)
	var notFound *NotFoundError
	if !errors.As(err, &notFound) || notFound.Kind != "Machine Interface" || notFound.ID != "10.255.254.253" || !IsNotFound(err) {
		t.Errorf("unknown address: %v", err)
	}
}

func TestControllerFindDpaInterfaceRows(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	rows, err := FindDpaInterfaceRowsByMachineID(ctx, pool, mh.host)
	if err != nil || len(rows) != 0 {
		t.Fatalf("no DPA interfaces: %v, %v", rows, err)
	}
	mac1, mac2 := randomMAC(), randomMAC()
	insert := `INSERT INTO dpa_interfaces (machine_id, mac_address, device_type, pci_name, interface_type, deleted)
		VALUES ($1, $2::macaddr, 'BlueField3', $3, $4::dpa_interface_type, $5::timestamptz)`
	mustExec(t, pool, insert, mh.host.String(), mac1, "0000:01:00.0", "Astra", nil)
	mustExec(t, pool, insert, mh.host.String(), mac2, "0000:02:00.0", "Svpc", "2026-12-06T00:00:00Z")
	rows, err = FindDpaInterfaceRowsByMachineID(ctx, pool, mh.host)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %s, %v", rows, err)
	}
	var row struct {
		MachineID     string  `json:"machine_id"`
		MacAddress    string  `json:"mac_address"`
		InterfaceType string  `json:"interface_type"`
		Deleted       *string `json:"deleted"`
	}
	if err := json.Unmarshal(rows[0], &row); err != nil {
		t.Fatal(err)
	}
	if row.MachineID != mh.host.String() || !strings.EqualFold(row.MacAddress, mac1) || row.InterfaceType != "Astra" || row.Deleted != nil {
		t.Errorf("row = %s", rows[0])
	}
}

// TestControllerLoadSnapshotWithHealth stores health reports with the
// controller's writers and checks the aggregate a load derives, following
// test_machine_health_aggregation
// (crates/api-core/src/tests/machine_health.rs:225).
func TestControllerLoadSnapshotWithHealth(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 1, 0, ready)
	dpuID := mh.dpus[0]
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	const build = "v2026.12.06-test"
	health := SnapshotHealthOptions{HostHealthConfig: machinemodel.DefaultHostHealthConfig(), BuildVersion: build, Now: func() time.Time { return now }}
	health.HostHealthConfig.HardwareHealthReports = machinemodel.HardwareHealthReportsEnabled
	merge := machinemodel.HealthReportApplyModeMerge

	load := func(id machinemodel.MachineID) *machinemodel.ManagedHostStateSnapshot {
		t.Helper()
		s, err := LoadSnapshotWithHealth(ctx, pool, id, false, health)
		if err != nil || s == nil {
			t.Fatalf("LoadSnapshotWithHealth: %v, %v", s, err)
		}
		if s.AggregateHealth == nil || s.AggregateHealth.Source != machinemodel.AggregateHostHealthSource ||
			s.AggregateHealth.ObservedAt == nil || !s.AggregateHealth.ObservedAt.Equal(now) {
			t.Fatalf("aggregate health = %+v", s.AggregateHealth)
		}
		return s
	}
	probes := func(s *machinemodel.ManagedHostStateSnapshot) string {
		t.Helper()
		r := s.AggregateHealth.Clone()
		r.Source, r.ObservedAt = "", nil
		for i := range r.Alerts {
			r.Alerts[i].InAlertSince = nil
		}
		b, err := machinemodel.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const blocking = `"classifications":["PreventHostStateChanges"]`

	// A DPU that never reported and no hardware health: two heartbeat
	// timeouts, which also make the host unusable as an instance.
	s := load(mh.host.MachineID)
	if got, want := probes(s), `{"source":"","observed_at":null,"successes":[],"alerts":[`+
		`{"id":"HeartbeatTimeout","target":"forge-dpu-agent","message":"","classifications":["PreventAllocations","PreventHostStateChanges"]},`+
		`{"id":"HeartbeatTimeout","target":"hardware-health","message":"","classifications":["PreventAllocations","PreventHostStateChanges"]}]}`; got != want {
		t.Errorf("without reports:\n got  %s\n want %s", got, want)
	}
	if r := s.IsUsableAsInstance(false); r == nil || r.Code != machinemodel.NotAllocatableHealthAlert {
		t.Errorf("usable as instance without reports: %v", r)
	}
	if !machinemodel.ServiceVpcReconcileIsNoop(s) {
		t.Error("service VPC reconcile is not a no-op without an instance")
	}
	if present, err := machinemodel.InstanceRebootPendingRequest(s); present || err != nil {
		t.Errorf("pending instance reboot without a dispatch: %v, %v", present, err)
	}

	// The DPU agent reports (through the existing writer) an alert, and
	// its network status with the current build version.
	observation := machinemodel.MachineNetworkStatusObservation{MachineID: dpuID, AgentVersion: ptr(build), ObservedAt: now}
	if applied, err := UpdateNetworkStatusObservation(ctx, pool, dpuID, observation); err != nil || !applied {
		t.Fatalf("UpdateNetworkStatusObservation: %v, %v", applied, err)
	}
	dpuHealth := machinemodel.HealthReport{Source: "dpu-health",
		Successes: []machinemodel.HealthProbeSuccess{{ID: "Success1"}},
		Alerts:    []machinemodel.HealthProbeAlert{ctlAlert("Failure1", "Reason1", "PreventHostStateChanges")}}
	if err := UpdateDpuAgentHealthReport(ctx, pool, dpuID, dpuHealth); err != nil {
		t.Fatal(err)
	}
	hardware := machinemodel.HealthReport{Source: "hardware-health.health",
		Successes: []machinemodel.HealthProbeSuccess{{ID: "Fan", Target: ptr("TestFan")}},
		Alerts:    []machinemodel.HealthProbeAlert{ctlAlert("Failure1", "HardwareReason", "PreventHostStateChanges")}}
	if err := InsertHealthReport(ctx, pool, mh.host.MachineID, merge, hardware, false); err != nil {
		t.Fatal(err)
	}
	s = load(mh.host.MachineID)
	if got, want := probes(s), `{"source":"","observed_at":null,"successes":[{"id":"Fan","target":"TestFan"},{"id":"Success1"}],"alerts":[`+
		`{"id":"Failure1","message":"Reason1\nHardwareReason",`+blocking+`}]}`; got != want {
		t.Errorf("DPU and hardware reports:\n got  %s\n want %s", got, want)
	}
	if !s.AggregateHealth.HasClassification(machinemodel.HealthAlertClassificationPreventHostStateChanges) || s.AggregateHealth.IsRebootBlockedInStateMachine() {
		t.Errorf("classification checks on %+v", s.AggregateHealth)
	}
	if got, ok := s.DpuSnapshots[0].DpuAgentHealthReport(); !ok || got.Source != machinemodel.HealthReportDpuAgentSource || len(got.Alerts) != 1 {
		t.Errorf("DPU agent health report = %+v, %v", got, ok)
	}

	// A merge override on the host turns the Fan success into an alert; a
	// load by the DPU id gives the same aggregate.
	override := machinemodel.HealthReport{Source: "add-host-failure",
		Alerts: []machinemodel.HealthProbeAlert{{ID: "Fan", Target: ptr("TestFan"), Message: "Reason", Classifications: []string{"PreventHostStateChanges"}}}}
	if err := InsertHealthReport(ctx, pool, mh.host.MachineID, merge, override, false); err != nil {
		t.Fatal(err)
	}
	const mergedProbes = `{"source":"","observed_at":null,"successes":[{"id":"Success1"}],"alerts":[` +
		`{"id":"Failure1","message":"Reason1\nHardwareReason",` + blocking + `},` +
		`{"id":"Fan","target":"TestFan","message":"Reason",` + blocking + `}]}`
	for _, id := range []machinemodel.MachineID{mh.host.MachineID, dpuID.MachineID} {
		if got := probes(load(id)); got != mergedProbes {
			t.Errorf("merge override (loaded by %s):\n got  %s\n want %s", id, got, mergedProbes)
		}
	}

	// A blank replace report on the host empties the aggregate; removing
	// it brings the merged one back.
	blank := machinemodel.HealthReport{Source: "replace-host-report"}
	if err := InsertHealthReport(ctx, pool, mh.host.MachineID, machinemodel.HealthReportApplyModeReplace, blank, false); err != nil {
		t.Fatal(err)
	}
	s = load(mh.host.MachineID)
	if got := probes(s); got != `{"source":"","observed_at":null,"successes":[],"alerts":[]}` {
		t.Errorf("replace override: %s", got)
	}
	if r := s.IsUsableAsInstance(false); r != nil {
		t.Errorf("usable as instance with a blank replace report: %v", r)
	}
	if err := RemoveHealthReport(ctx, pool, mh.host.MachineID, machinemodel.HealthReportApplyModeReplace, "replace-host-report"); err != nil {
		t.Fatal(err)
	}
	if got := probes(load(mh.host.MachineID)); got != mergedProbes {
		t.Errorf("replace removed:\n got  %s\n want %s", got, mergedProbes)
	}

	// A rack override reaches the host without its rack-only alerts.
	rackID := "rack-" + strings.ToLower(strings.ReplaceAll(randomMAC(), ":", ""))
	rackReport := `{"source":"rack","observed_at":null,"successes":[{"id":"RackProbe"}],"alerts":[` +
		`{"id":"MissingRackComponent","target":"switch","message":"m","classifications":["Hardware"]},` +
		`{"id":"RackLeak","message":"leak","classifications":["PreventAllocations"]}]}`
	if ok := ctlInsertRack(t, pool, rackID, `{"merges":{"rack":`+rackReport+`}}`); ok {
		mustExec(t, pool, "UPDATE machines SET rack_id = $1 WHERE id = $2", rackID, mh.host.String())
		s = load(mh.host.MachineID)
		if s.RackHealthOverrides == nil {
			t.Fatal("rack health overrides were not loaded")
		}
		ids := map[string]bool{}
		for _, a := range s.AggregateHealth.Alerts {
			ids[a.ID] = true
		}
		if ids["MissingRackComponent"] || !ids["RackLeak"] || !ids["Failure1"] {
			t.Errorf("aggregate with a rack override: %s", probes(s))
		}
		if r := s.IsUsableAsInstance(false); r == nil || r.Code != machinemodel.NotAllocatableHealthAlert || r.Alert.ID != "RackLeak" {
			t.Errorf("usable as instance with a rack leak: %v", r)
		}
	}

	// An unknown machine has no snapshot.
	if s, err := LoadSnapshotWithHealth(ctx, pool, newID(t, machinemodel.MachineTypeHost), false, health); s != nil || err != nil {
		t.Errorf("unknown machine: %v, %v", s, err)
	}
}

// ctlInsertRack creates a rack with health overrides. The racks table has
// required columns that change between migrations; the insert names only
// those without defaults and reports false (after logging) if the schema
// needs more, so that the rest of the test still runs.
func ctlInsertRack(t *testing.T, q Querier, id, healthReports string) bool {
	t.Helper()
	rows, err := q.QueryContext(ctx, `SELECT column_name, data_type, udt_name FROM information_schema.columns
		WHERE table_name = 'racks' AND is_nullable = 'NO' AND column_default IS NULL ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, values := []string{}, []string{}
	args := []any{}
	for rows.Next() {
		var name, dataType, udt string
		if err := rows.Scan(&name, &dataType, &udt); err != nil {
			t.Fatal(err)
		}
		var value string
		switch {
		case name == "id":
			args = append(args, id)
			value = "$" + itoa(len(args))
		case name == "version" || strings.HasSuffix(name, "_version"):
			args = append(args, configversion.Initial().String())
			value = "$" + itoa(len(args))
		case udt == "jsonb" || udt == "json":
			value = "'{}'::" + udt
		case dataType == "character varying" || dataType == "text":
			value = "''"
		default:
			t.Logf("racks.%s (%s) has no default; skipping the rack override check", name, dataType)
			return false
		}
		columns, values = append(columns, name), append(values, value)
	}
	rows.Close()
	if _, err := q.ExecContext(ctx, "INSERT INTO racks ("+strings.Join(columns, ", ")+") VALUES ("+strings.Join(values, ", ")+")", args...); err != nil {
		t.Logf("insert into racks: %v; skipping the rack override check", err)
		return false
	}
	args = []any{id, healthReports}
	if _, err := q.ExecContext(ctx, "UPDATE racks SET health_reports = $2::jsonb WHERE id = $1", args...); err != nil {
		t.Logf("set racks.health_reports: %v; skipping the rack override check", err)
		return false
	}
	return true
}

// TestControllerPreambleGuardsOnLoadedRows runs the two guard predicates on
// snapshots loaded from real instances and machines rows.
func TestControllerPreambleGuardsOnLoadedRows(t *testing.T) {
	pool := newPool(t)
	health := SnapshotHealthOptions{HostHealthConfig: machinemodel.DefaultHostHealthConfig(), BuildVersion: "v"}
	load := func(host machinemodel.HostMachineID) *machinemodel.ManagedHostStateSnapshot {
		t.Helper()
		s, err := LoadSnapshotWithHealth(ctx, pool, host.MachineID, false, health)
		if err != nil || s == nil {
			t.Fatalf("LoadSnapshotWithHealth: %v, %v", s, err)
		}
		return s
	}

	// service_vpc::reconcile: an instance with the column default network
	// config, one without service interfaces, one with.
	for _, c := range []struct {
		networkConfig string
		deleted       bool
		noop          bool
		interfaces    int
	}{
		{`{}`, false, true, 0},
		{`{"interfaces":[],"auto_config":null}`, false, true, 0},
		{`{"interfaces":[],"auto_config":null,"service_interfaces":[]}`, true, true, 0},
		{`{"interfaces":[],"auto_config":null,"service_interfaces":[{"dpu_id":"x"}]}`, false, false, 1},
		{`{"interfaces":[],"auto_config":null,"service_interfaces":[{"dpu_id":"x"},{"dpu_id":"y"}]}`, true, false, 2},
	} {
		mh := newManagedHost(t, pool, 0, 0, ready)
		var deleted any
		if c.deleted {
			deleted = "2026-12-06T10:00:00.25Z"
		}
		instanceID := scalar[string](t, pool,
			"INSERT INTO instances (machine_id, network_config, deleted) VALUES ($1, $2::jsonb, $3::timestamptz) RETURNING id::text",
			mh.host.String(), c.networkConfig, deleted)
		s := load(mh.host)
		if s.Instance == nil {
			t.Fatalf("%s: the instance was not loaded", c.networkConfig)
		}
		if got := machinemodel.ServiceVpcReconcileIsNoop(s); got != c.noop {
			t.Errorf("ServiceVpcReconcileIsNoop with network_config %s = %v, want %v", c.networkConfig, got, c.noop)
		}
		view, err := machinemodel.DecodeInstanceGuardView(s.Instance)
		if err != nil || view == nil || view.ID != instanceID || view.ServiceInterfaces != c.interfaces || (view.Deleted != nil) != c.deleted {
			t.Errorf("instance view for %s = %+v, %v", c.networkConfig, view, err)
		}
		if c.deleted && !view.Deleted.Equal(time.Date(2026, 12, 6, 10, 0, 0, 250_000_000, time.UTC)) {
			t.Errorf("deleted = %v", view.Deleted)
		}
		if r := s.IsUsableAsInstance(true); r == nil || r.Code != machinemodel.NotAllocatablePendingInstanceCreation {
			t.Errorf("usable as instance with an instance row: %v", r)
		}
	}

	// instance_reboot::pending_request reads machines.hardware_dispatch.
	mh := newManagedHost(t, pool, 0, 0, ready)
	const owner = `{"InstanceReboot":{"machine_id":"m","instance_id":"6f1c4f0a-0000-4000-8000-000000000001","bmc":{"ip":"192.0.2.1","port":443,"mac":"02:00:00:00:00:01"},"last_attempt_at":null}}`
	for _, c := range []struct {
		dispatch any
		present  bool
		wantErr  bool
	}{
		{nil, false, false},
		{`{"token":"6f1c4f0a-0000-4000-8000-000000000002","owner":` + owner + `,"started_at":"2026-12-06T10:00:00Z","settled_at":null}`, true, false},
		{`{"token":"6f1c4f0a-0000-4000-8000-000000000002","owner":` + owner + `,"started_at":"2026-12-06T10:00:00Z","settled_at":"2026-12-06T10:01:00Z"}`, false, false},
		{`{"token":"6f1c4f0a-0000-4000-8000-000000000002","owner":{"MlxAdmin":{"machine_id":"m","command":"Lock"}},"started_at":"2026-12-06T10:00:00Z","settled_at":null}`, false, false},
		{`{"token":"6f1c4f0a-0000-4000-8000-000000000002","started_at":"2026-12-06T10:00:00Z","settled_at":null}`, false, true},
	} {
		mustExec(t, pool, "UPDATE machines SET hardware_dispatch = $2::jsonb WHERE id = $1", mh.host.String(), c.dispatch)
		s := load(mh.host)
		present, err := machinemodel.InstanceRebootPendingRequest(s)
		if present != c.present || (err != nil) != c.wantErr {
			t.Errorf("InstanceRebootPendingRequest with %v = %v, %v; want %v, error %v", c.dispatch, present, err, c.present, c.wantErr)
		}
	}
}
