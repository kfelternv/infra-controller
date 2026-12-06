package explorermodel

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

func sp(s string) *string { return &s }

func mustMAC(t *testing.T, s string) nettype.MAC {
	t.Helper()
	m, err := nettype.ParseMAC(s)
	if err != nil {
		t.Fatalf("ParseMAC(%q): %v", s, err)
	}
	return m
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(b)
}

func decodeAny(t *testing.T, s string) any {
	t.Helper()
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

// assertJSONEqual compares two JSON documents structurally.
func assertJSONEqual(t *testing.T, got, want string) {
	t.Helper()
	if !reflect.DeepEqual(decodeAny(t, got), decodeAny(t, want)) {
		t.Fatalf("JSON differs\n got: %s\nwant: %s", got, want)
	}
}

// The strings below are the exact serde_json outputs asserted by the Rust
// test `serialize_endpoint_exploration_error` (site_explorer/mod.rs).
func TestReportWithErrorMatchesRustBytes(t *testing.T) {
	redfish := NewReportWithError(ErrRedfish("test", nil, nil))
	withLatency := redfish
	withLatency.LastExplorationLatency = &Duration{Secs: 1, Nanos: 111000000}

	cases := []struct {
		name   string
		report EndpointExplorationReport
		want   string
	}{
		{"unreachable without details", NewReportWithError(ErrUnreachable(nil)),
			`{"EndpointType":"Unknown","LastExplorationError":{"Type":"Unreachable","Details":null}}`},
		{"unreachable with details", NewReportWithError(ErrUnreachable(sp("test_details"))),
			`{"EndpointType":"Unknown","LastExplorationError":{"Type":"Unreachable","Details":"test_details"}}`},
		{"redfish error", redfish,
			`{"EndpointType":"Unknown","LastExplorationError":{"Type":"RedfishError","Details":"test","ResponseBody":null,"ResponseCode":null}}`},
		{"redfish error with latency", withLatency,
			`{"EndpointType":"Unknown","LastExplorationError":{"Type":"RedfishError","Details":"test","ResponseBody":null,"ResponseCode":null},"LastExplorationLatency":{"secs":1,"nanos":111000000}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mustMarshal(t, c.report); got != c.want {
				t.Fatalf("encode\n got: %s\nwant: %s", got, c.want)
			}
			// json.Marshal must agree for content without HTML characters.
			std, err := json.Marshal(c.report)
			if err != nil || string(std) != c.want {
				t.Fatalf("json.Marshal\n got: %s (%v)\nwant: %s", std, err, c.want)
			}
			var back EndpointExplorationReport
			if err := json.Unmarshal([]byte(c.want), &back); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !reflect.DeepEqual(back, c.report) {
				t.Fatalf("decode\n got: %#v\nwant: %#v", back, c.report)
			}
		})
	}

	// The legacy form without ResponseBody/ResponseCode still reads.
	var legacy EndpointExplorationReport
	nobody := `{"EndpointType":"Unknown","LastExplorationError":{"Type":"RedfishError","Details":"test"}}`
	if err := json.Unmarshal([]byte(nobody), &legacy); err != nil {
		t.Fatalf("decode legacy: %v", err)
	}
	if !reflect.DeepEqual(legacy, redfish) {
		t.Fatalf("legacy decode = %#v", legacy)
	}
	if got := DurationFrom(1111 * 1e6); got != (Duration{1, 111000000}) {
		t.Fatalf("DurationFrom(1111ms) = %+v", got)
	}
}

// Exact outputs asserted by the Rust test `serialize_explored_managed_host`.
func TestExploredManagedHostMatchesRustBytes(t *testing.T) {
	mac := mustMAC(t, "11:22:33:44:55:66")
	host := ExploredManagedHost{
		HostBmcIP: netip.MustParseAddr("1.2.3.4"),
		Dpus: []ExploredDpu{{
			BmcIP:            netip.MustParseAddr("1.2.3.5"),
			HostPfMacAddress: &mac,
			HostChassisID:    sp("Riser_Slot2_BlueField_3_Card"),
			Report:           &EndpointExplorationReport{},
		}},
	}
	want := `{"HostBmcIp":"1.2.3.4","Dpus":[{"BmcIp":"1.2.3.5","HostPfMacAddress":"11:22:33:44:55:66","HostChassisId":"Riser_Slot2_BlueField_3_Card"}]}`
	if got := mustMarshal(t, host); got != want {
		t.Fatalf("got %s", got)
	}
	var back ExploredManagedHost
	if err := json.Unmarshal([]byte(want), &back); err != nil || !reflect.DeepEqual(back, host) {
		t.Fatalf("decode: %v %#v", err, back)
	}

	host.Dpus[0].HostPfMacAddress, host.Dpus[0].HostChassisID = nil, nil
	want = `{"HostBmcIp":"1.2.3.4","Dpus":[{"BmcIp":"1.2.3.5","HostPfMacAddress":null}]}`
	if got := mustMarshal(t, host); got != want {
		t.Fatalf("got %s", got)
	}
	for _, in := range []string{want, `{"HostBmcIp":"1.2.3.4","Dpus":[{"BmcIp":"1.2.3.5"}]}`} {
		var back ExploredManagedHost
		if err := json.Unmarshal([]byte(in), &back); err != nil || !reflect.DeepEqual(back, host) {
			t.Fatalf("decode %s: %v %#v", in, err, back)
		}
	}
	if got := mustMarshal(t, ExploredManagedHost{HostBmcIP: netip.MustParseAddr("1.2.3.4")}); got != `{"HostBmcIp":"1.2.3.4","Dpus":[]}` {
		t.Fatalf("nil Dpus must encode as []: %s", got)
	}
}

// Rust test `machine_setup_status_json_correlates_the_evaluated_target`.
func TestMachineSetupStatusJSON(t *testing.T) {
	mac := nettype.MAC{0x02, 0, 0, 0, 0, 1}
	cases := []struct {
		name   string
		status MachineSetupStatus
		want   string
	}{
		{"no target", MachineSetupStatus{IsDone: true}, `{"IsDone":true,"Diffs":[]}`},
		{"paired target",
			MachineSetupStatus{EvaluatedBootInterface: MachineBootInterfaceTargetFromParts(&mac, sp("NIC.Slot.7-1-1"))},
			`{"IsDone":false,"Diffs":[],"EvaluatedBootInterface":{"Pair":{"MacAddress":"02:00:00:00:00:01","InterfaceId":"NIC.Slot.7-1-1"}}}`},
		{"MAC-only target",
			MachineSetupStatus{IsDone: true, EvaluatedBootInterface: MachineBootInterfaceTargetFromParts(&mac, nil)},
			`{"IsDone":true,"Diffs":[],"EvaluatedBootInterface":{"MacOnly":"02:00:00:00:00:01"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mustMarshal(t, c.status)
			if got != c.want {
				t.Fatalf("got %s want %s", got, c.want)
			}
			var back MachineSetupStatus
			if err := json.Unmarshal([]byte(got), &back); err != nil {
				t.Fatal(err)
			}
			if mustMarshal(t, back) != c.want || back.IsDone != c.status.IsDone ||
				!reflect.DeepEqual(back.EvaluatedBootInterface, c.status.EvaluatedBootInterface) {
				t.Fatalf("round trip = %#v", back)
			}
		})
	}
	if MachineBootInterfaceTargetFromParts(&mac, sp("")).HasInterfaceID {
		t.Fatal("empty interface id must be MAC only")
	}
	if MachineBootInterfaceTargetFromParts(nil, sp("NIC.Slot.7-1-1")) != nil {
		t.Fatal("interface id without MAC must yield nil")
	}
	// `Diffs` has no serde default, so it is required.
	var s MachineSetupStatus
	if err := json.Unmarshal([]byte(`{"IsDone":true}`), &s); err == nil {
		t.Fatal("missing Diffs must fail as in Rust")
	}
}

// Rust tests `component_integrities_keep_unreported_apart_from_empty`,
// `processor_inventory_survives_serialization...`, `chassis_sku_...`,
// `inventory_drive_identity_is_optional_in_stored_reports`,
// `stored_system_sol_ipmi_port_is_optional`, `uefi_device_path_json_...`,
// `bluefield_operating_mode_preserves_legacy_serialized_values`.
func TestOptionalAndEmptyCollections(t *testing.T) {
	if got := mustMarshal(t, EndpointExplorationReport{}); got != `{"EndpointType":"Unknown","LastExplorationError":null}` {
		t.Fatalf("default report = %s", got)
	}
	empty := EndpointExplorationReport{ComponentIntegrities: []ComponentIntegrityEntry{}}
	got := mustMarshal(t, empty)
	if got != `{"EndpointType":"Unknown","LastExplorationError":null,"ComponentIntegrities":[]}` {
		t.Fatalf("empty collection = %s", got)
	}
	var back EndpointExplorationReport
	if err := json.Unmarshal([]byte(got), &back); err != nil || back.ComponentIntegrities == nil || len(back.ComponentIntegrities) != 0 {
		t.Fatalf("empty collection round trip: %v %#v", err, back.ComponentIntegrities)
	}
	listed := EndpointExplorationReport{ComponentIntegrities: []ComponentIntegrityEntry{{ID: "ERoT_BMC_0", ComponentIntegrityType: "SPDM"}}}
	assertJSONEqual(t, mustMarshal(t, listed),
		`{"EndpointType":"Unknown","LastExplorationError":null,"ComponentIntegrities":[{"Id":"ERoT_BMC_0","ComponentIntegrityType":"SPDM","ComponentIntegrityEnabled":false}]}`)
	unavailable := EndpointExplorationReport{ComponentIntegrityUnavailable: true}
	if got := mustMarshal(t, unavailable); got != `{"EndpointType":"Unknown","LastExplorationError":null,"ComponentIntegrityUnavailable":true}` {
		t.Fatalf("unavailable = %s", got)
	}

	// A default ComputerSystem, as serde writes it.
	if got := mustMarshal(t, ComputerSystem{}); got != `{"Id":"","Manufacturer":null,"Model":null,"SerialNumber":null,"Attributes":{"NicMode":null,"IsInfiniteBootEnabled":null},"BaseMac":null,"PowerState":"On","Sku":null}` {
		t.Fatalf("default system = %s", got)
	}
	var old ComputerSystem
	if err := json.Unmarshal([]byte(`{"Id":"System_0"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Processors != nil || old.BiosVersion != nil || old.SerialConsoleIPMIPort != nil || old.PowerState != PowerStateOn {
		t.Fatalf("old system = %#v", old)
	}
	if strings.Contains(mustMarshal(t, old), "SerialConsoleIpmiPort") {
		t.Fatal("absent port must not be written")
	}
	withProcessors := ComputerSystem{Processors: []Processor{}}
	var v map[string]any
	if err := json.Unmarshal([]byte(mustMarshal(t, withProcessors)), &v); err != nil {
		t.Fatal(err)
	}
	if p, ok := v["Processors"].([]any); !ok || len(p) != 0 {
		t.Fatalf("Processors = %#v", v["Processors"])
	}
	var restored ComputerSystem
	if err := json.Unmarshal([]byte(mustMarshal(t, withProcessors)), &restored); err != nil || restored.Processors == nil {
		t.Fatalf("Some(vec![]) must survive: %v %#v", err, restored.Processors)
	}
	if err := json.Unmarshal([]byte(`{"Manufacturer":"x"}`), &old); err == nil {
		t.Fatal("ComputerSystem without Id must fail as in Rust")
	}

	bios := ComputerSystem{ID: "System_0", BiosVersion: sp("GBHC01A_01.05.0")}
	var biosBack ComputerSystem
	if err := json.Unmarshal([]byte(mustMarshal(t, bios)), &biosBack); err != nil || !reflect.DeepEqual(biosBack, bios) {
		t.Fatalf("bios round trip: %v %#v", err, biosBack)
	}

	chassis := Chassis{ID: "HGX_GPU_0", SKU: sp("0x6C070000")}
	if got := mustMarshal(t, chassis); got != `{"Id":"HGX_GPU_0","Manufacturer":null,"Model":null,"PartNumber":null,"SerialNumber":null,"SKU":"0x6C070000"}` {
		t.Fatalf("chassis = %s", got)
	}
	var older Chassis
	if err := json.Unmarshal([]byte(`{ "Id": "HGX_GPU_0", "SerialNumber": "1653" }`), &older); err != nil || older.SKU != nil {
		t.Fatalf("older chassis: %v %#v", err, older)
	}
	if strings.Contains(mustMarshal(t, older), "SKU") {
		t.Fatal("absent SKU must not be written")
	}

	var legacy Inventory
	if err := json.Unmarshal([]byte(`{"Id": "BMC-Primary", "Version": "1.0"}`), &legacy); err != nil || legacy.Drive != nil {
		t.Fatalf("legacy inventory: %v", err)
	}
	if got := mustMarshal(t, legacy); got != `{"Id":"BMC-Primary","Description":null,"Version":"1.0","ReleaseDate":null}` {
		t.Fatalf("inventory = %s", got)
	}
	drive := Inventory{ID: "Drive_KCD8DPUG15T3_drive_bay_0", Version: sp("1XET7106"), Drive: &DriveIdentity{Model: "KCD8DPUG15T3", MediaType: sp("SSD")}}
	var driveBack Inventory
	if err := json.Unmarshal([]byte(mustMarshal(t, drive)), &driveBack); err != nil || !reflect.DeepEqual(driveBack, drive) {
		t.Fatalf("drive round trip: %v", err)
	}

	path, err := ParseUefiDevicePath("PciRoot(0x11)/Pci(0x1,0x0)/Pci(0x0,0xa)/MAC(A088C20C87C6,0x1)")
	if err != nil || mustMarshal(t, path) != `"17.1.0.0.10"` {
		t.Fatalf("uefi path: %v %s", err, mustMarshal(t, path))
	}

	for in, want := range map[string]BlueFieldOperatingMode{
		`"DpuMode"`: BlueFieldModeDpu, `"Dpu"`: BlueFieldModeDpu, `"NicMode"`: BlueFieldModeNic, `"Nic"`: BlueFieldModeNic,
	} {
		var m BlueFieldOperatingMode
		if err := json.Unmarshal([]byte(in), &m); err != nil || m != want {
			t.Fatalf("%s: %v %v", in, err, m)
		}
	}
	if mustMarshal(t, BlueFieldModeDpu) != `"DpuMode"` || mustMarshal(t, BlueFieldModeNic) != `"NicMode"` {
		t.Fatal("operating mode encoding")
	}
	if BlueFieldModeDpu.String() != "Dpu" || BlueFieldModeNic.String() != "Nic" {
		t.Fatal("operating mode display")
	}
}

// Rust tests `legacy_position_survives_a_report_round_trip`,
// `rack_position_uses_legacy_values_only_when_inventory_has_no_value` and
// `parse_position_info_preserves_existing_values_and_serializes_position`.
func TestLegacyPositionFields(t *testing.T) {
	var report EndpointExplorationReport
	in := `{"EndpointType": "Bmc", "PhysicalSlotNumber": 26, "ComputeTrayIndex": 16, "TopologyId": 7, "RevisionId": 2}`
	if err := json.Unmarshal([]byte(in), &report); err != nil {
		t.Fatal(err)
	}
	var restored EndpointExplorationReport
	if err := json.Unmarshal([]byte(mustMarshal(t, report)), &restored); err != nil {
		t.Fatal(err)
	}
	want := RackPosition{Ptr(int32(26)), Ptr(int32(16)), Ptr(int32(7)), Ptr(int32(2))}
	if got := restored.RackPosition(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rack position = %#v", got)
	}

	withInventory := processorPositionReport()
	withInventory.PhysicalSlotNumber, withInventory.ComputeTrayIndex = Ptr(int32(9)), Ptr(int32(8))
	withInventory.TopologyID, withInventory.RevisionID = Ptr(int32(7)), Ptr(int32(2))
	if got := withInventory.RackPosition(); !reflect.DeepEqual(got, want) {
		t.Fatalf("inventory must win over legacy fields: %#v", got)
	}

	r := processorPositionReport()
	r.ComputeTrayIndex = Ptr(int32(9))
	r.Chassis = []Chassis{{TopologyID: Ptr(int32(7)), RevisionID: Ptr(int32(2))}}
	r.ParsePositionInfo()
	var v map[string]any
	if err := json.Unmarshal([]byte(mustMarshal(t, r)), &v); err != nil {
		t.Fatal(err)
	}
	for key, n := range map[string]float64{"PhysicalSlotNumber": 26, "ComputeTrayIndex": 9, "TopologyId": 7, "RevisionId": 2} {
		if v[key] != n {
			t.Fatalf("%s = %v, want %v", key, v[key], n)
		}
	}
}

func processorPositionReport() EndpointExplorationReport {
	return EndpointExplorationReport{Systems: []ComputerSystem{{
		ID: "HGX_Baseboard_0",
		Processors: []Processor{{
			ID: "GPU_0", Model: sp("Test GPU"), PhysicalSlotNumber: Ptr(int32(26)), ComputeTrayIndex: Ptr(int32(16)),
		}},
	}}}
}

// normalizeLikeRust rewrites a stored report the way a Rust
// deserialize + serialize cycle does, so that a fixture written by an older
// Core can be compared with this package's output. Every rule is a serde
// attribute of the Rust model:
//
//   - a key the model does not declare is dropped (serde ignores unknown
//     fields; keys are case-sensitive, so `service` and `network_adapters`
//     in the fixtures are unknown),
//   - `EthernetInterface.MacAddress` (alias) is written back as `MACAddress`,
//     and every MAC is rendered uppercase by the mac_address crate,
//   - `Option` fields without `skip_serializing_if` are written as null when
//     absent, and fields with `#[serde(default)]` and no skip get their
//     default (`Attributes`, `PowerState`),
//   - `Option`/`Vec` fields with `skip_serializing_if` are dropped when
//     null/empty.
func normalizeLikeRust(t *testing.T, report map[string]any) map[string]any {
	t.Helper()
	only := func(m map[string]any, keys ...string) map[string]any {
		out := map[string]any{}
		for _, k := range keys {
			if v, ok := m[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	nullIfAbsent := func(m map[string]any, keys ...string) {
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				m[k] = nil
			}
		}
	}
	dropIfEmpty := func(m map[string]any, keys ...string) {
		for _, k := range keys {
			switch v := m[k].(type) {
			case nil:
				delete(m, k)
			case []any:
				if len(v) == 0 {
					delete(m, k)
				}
			}
		}
	}
	list := func(v any) []any { l, _ := v.([]any); return l }
	ethernet := func(in any) any {
		src := in.(map[string]any)
		e := only(src, "Description", "Id", "InterfaceEnabled", "MACAddress", "LinkStatus", "UefiDevicePath")
		if alias, ok := src["MacAddress"]; ok {
			e["MACAddress"] = alias
		}
		if s, ok := e["MACAddress"].(string); ok {
			e["MACAddress"] = strings.ToUpper(s)
		}
		nullIfAbsent(e, "Description", "Id", "InterfaceEnabled", "UefiDevicePath")
		dropIfEmpty(e, "LinkStatus")
		return e
	}
	mapList := func(m map[string]any, key string, f func(any) any) {
		if l := list(m[key]); l != nil {
			out := make([]any, len(l))
			for i, v := range l {
				out[i] = f(v)
			}
			m[key] = out
		}
	}

	out := only(report, "EndpointType", "LastExplorationError", "Vendor", "Managers", "Systems", "Chassis", "Service", "MachineId")
	nullIfAbsent(out, "LastExplorationError")
	mapList(out, "Managers", func(in any) any {
		m := only(in.(map[string]any), "EthernetInterfaces", "Id", "IpmiPort", "Model", "FirmwareVersion")
		mapList(m, "EthernetInterfaces", ethernet)
		dropIfEmpty(m, "EthernetInterfaces", "IpmiPort", "Model", "FirmwareVersion")
		return m
	})
	mapList(out, "Systems", func(in any) any {
		s := only(in.(map[string]any), "EthernetInterfaces", "Id", "Manufacturer", "Model", "SerialNumber", "PcieDevices")
		mapList(s, "EthernetInterfaces", ethernet)
		mapList(s, "PcieDevices", func(in any) any {
			d := only(in.(map[string]any), "Description", "FirmwareVersion", "GpuVendor", "Id", "Manufacturer", "Name", "PartNumber", "SerialNumber", "Status")
			nullIfAbsent(d, "Description", "FirmwareVersion", "GpuVendor", "Id", "Manufacturer", "Name", "PartNumber", "SerialNumber", "Status")
			return d
		})
		nullIfAbsent(s, "Manufacturer", "Model", "SerialNumber", "BaseMac", "Sku")
		s["Attributes"] = map[string]any{"NicMode": nil, "IsInfiniteBootEnabled": nil}
		s["PowerState"] = "On"
		dropIfEmpty(s, "EthernetInterfaces", "PcieDevices")
		return s
	})
	mapList(out, "Chassis", func(in any) any {
		c := only(in.(map[string]any), "Id", "Manufacturer", "Model", "PartNumber", "SerialNumber", "NetworkAdapters")
		nullIfAbsent(c, "Manufacturer", "Model", "PartNumber", "SerialNumber")
		dropIfEmpty(c, "NetworkAdapters")
		return c
	})
	dropIfEmpty(out, "Managers", "Systems", "Chassis", "Service", "MachineId", "Vendor")
	return out
}

// The two stored reports Core's own tests load
// (crates/site-explorer/src/test_data): decode, encode, and compare with the
// input as Rust would re-serialize it.
func TestStoredReportFixturesRoundTrip(t *testing.T) {
	for _, name := range []string{"bf2_report.json", "dell_report.json"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("testdata/" + name)
			if err != nil {
				t.Fatal(err)
			}
			var report EndpointExplorationReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatalf("decode: %v", err)
			}
			encoded := mustMarshal(t, report)

			var original map[string]any
			if err := json.Unmarshal(data, &original); err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(normalizeLikeRust(t, original))
			if err != nil {
				t.Fatal(err)
			}
			assertJSONEqual(t, encoded, string(want))

			// A second cycle is a fixed point, byte for byte.
			var again EndpointExplorationReport
			if err := json.Unmarshal([]byte(encoded), &again); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(again, report) || mustMarshal(t, again) != encoded {
				t.Fatal("second round trip changed the report")
			}
		})
	}
}

func loadReport(t *testing.T, name string) EndpointExplorationReport {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var report EndpointExplorationReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return report
}

func TestStoredReportFixtureContent(t *testing.T) {
	// Rust `load_dell_ep_report` asserts these.
	dell := loadReport(t, "dell_report.json")
	if len(dell.Systems) == 0 || len(dell.Managers) == 0 || len(dell.Chassis) == 0 || len(dell.Service) != 0 {
		t.Fatalf("dell report shape: %d systems %d managers %d chassis %d services",
			len(dell.Systems), len(dell.Managers), len(dell.Chassis), len(dell.Service))
	}
	if dell.MachineID != nil || dell.Vendor == nil || *dell.Vendor != BMCVendorDell || dell.EndpointType != EndpointTypeBmc {
		t.Fatalf("dell identity: %v %v %v", dell.MachineID, dell.Vendor, dell.EndpointType)
	}
	if got := *dell.Managers[0].EthernetInterfaces[0].MACAddress; got.String() != "C8:4B:D6:7A:A7:64" {
		t.Fatalf("manager MAC = %s", got)
	}
	if dell.IsDpu() || !dell.HasBluefieldDevices() == (len(dell.BluefieldDeviceSerials()) > 0) {
		t.Fatalf("dell DPU classification")
	}
	if class := DeriveHardwareClass(dell.PrimarySystem(), nil, nil); class != "dell-inc_poweredge-r750" {
		t.Fatalf("hardware class = %s", class)
	}

	bf2 := loadReport(t, "bf2_report.json")
	if !bf2.IsDpu() || bf2.MachineID == nil {
		t.Fatal("bf2 report must be a DPU with a machine id")
	}
	if got := bf2.MachineID.String(); got != "fm100dskla0ihp0pn4tv7v1js2k2mo37sl0jjr8141okqg8pjpdpfihaa80" {
		t.Fatalf("machine id = %s", got)
	}
	if m, ok := bf2.IdentifyDpu(); !ok || m != DpuModelBlueField2 {
		t.Fatalf("identify = %v %v", m, ok)
	}
	if p, ok := bf2.DpuPartNumber(); !ok || p != "MBF2H536C-CECOT" {
		t.Fatalf("part number = %q", p)
	}
	if s, ok := bf2.DpuPairingSerialNumber(); !ok || s != "MT2242XZ00PE" {
		t.Fatalf("pairing serial = %q", s)
	}
	if v := bf2.DpuBMCVersion(); v != "23.10-5-0-g87a8acd1708.1701259870.8631477" {
		t.Fatalf("bmc version = %q", v)
	}
	if v, ok := bf2.DpuUEFIVersion(); !ok || v != "4.5.0-46-gf57517d" {
		t.Fatalf("uefi version = %q", v)
	}
	// Regenerating the id from the report gives the id stored in the
	// fixture, which Core wrote.
	stored := *bf2.MachineID
	bf2.MachineID = nil
	id, err := bf2.GenerateMachineID(false)
	if err != nil || id == nil || *id != stored {
		t.Fatalf("regenerated id = %v (%v), stored %s", id, err, stored)
	}
}

// serde ignores unknown keys and matches known ones exactly.
func TestKeysAreCaseSensitive(t *testing.T) {
	var report EndpointExplorationReport
	in := `{"EndpointType":"Bmc","systems":[{"Id":"x"}],"Systems":[{"Id":"System_0","manufacturer":"lower","Unknown":1}]}`
	if err := json.Unmarshal([]byte(in), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Systems) != 1 || report.Systems[0].ID != "System_0" || report.Systems[0].Manufacturer != nil {
		t.Fatalf("systems = %#v", report.Systems)
	}
	if err := json.Unmarshal([]byte(`{"endpointtype":"Bmc"}`), &report); err == nil {
		t.Fatal("a lowercase EndpointType key must not satisfy the required field")
	}
	if err := json.Unmarshal([]byte(`{"EndpointType":"Switch"}`), &report); err == nil {
		t.Fatal("an unknown EndpointType must fail")
	}
	var vendor BMCVendor
	if err := json.Unmarshal([]byte(`"SomeNewVendor"`), &vendor); err != nil || vendor != BMCVendorUnknown {
		t.Fatalf("unknown vendor must read as Unknown (serde other): %v %v", err, vendor)
	}
	// The pre-rename key is still accepted.
	legacy := `{"EndpointType":"Bmc","ForgeSetupStatus":{"IsDone":true,"Diffs":[]}}`
	if err := json.Unmarshal([]byte(legacy), &report); err != nil || report.MachineSetupStatus == nil || !report.MachineSetupStatus.IsDone {
		t.Fatalf("ForgeSetupStatus alias: %v", err)
	}
	if got := mustMarshal(t, report); got != `{"EndpointType":"Bmc","LastExplorationError":null,"MachineSetupStatus":{"IsDone":true,"Diffs":[]}}` {
		t.Fatalf("alias re-encode = %s", got)
	}
}

// A report with every field set: the key set, order and null/omit rules are
// written out from the Rust struct definitions (not produced by Rust), and
// the value must survive a decode.
func TestFullReportEncoding(t *testing.T) {
	mac := mustMAC(t, "94:6d:ae:53:cb:9b")
	base, err := ParseBaseMac("A088C208804C")
	if err != nil {
		t.Fatal(err)
	}
	uefi := UefiDevicePath("17.1.0.0.10")
	vendor := BMCVendorNvidia
	mode := BlueFieldModeDpu
	drive, err := FirmwareDrive("KCD8DPUG15T3")
	if err != nil {
		t.Fatal(err)
	}
	machineID, err := ParseMachineID("fm100dsbiu5ckus880v8407u0mkcensa39cule26im5gnpvmuufckacguc0")
	if err != nil {
		t.Fatal(err)
	}
	report := EndpointExplorationReport{
		EndpointType:           EndpointTypeBmc,
		LastExplorationLatency: &Duration{Secs: 2, Nanos: 5},
		Vendor:                 &vendor,
		ServiceRoot:            &ServiceRoot{Vendor: sp("Nvidia"), Product: sp("BlueField-3 DPU"), OemKeys: []string{"Nvidia"}},
		HardwareClass:          sp("nvidia_bluefield-3-dpu"),
		Managers: []Manager{{
			EthernetInterfaces: []EthernetInterface{{ID: sp("eth0"), MACAddress: &mac, LinkStatus: sp("LinkUp")}},
			ID:                 "Bluefield_BMC", IPMIPort: Ptr(uint16(623)), Model: sp("m"), FirmwareVersion: sp("fw"),
		}},
		Systems: []ComputerSystem{{
			EthernetInterfaces: []EthernetInterface{{Description: sp("d"), ID: sp("oob_net0"), InterfaceEnabled: Ptr(true), MACAddress: &mac, UefiDevicePath: &uefi}},
			ID:                 "Bluefield", Manufacturer: sp("Nvidia"), Model: sp("BlueField-3 DPU"), SerialNumber: sp("MT2242XZ00NX"),
			Attributes:  ComputerSystemAttributes{NicMode: &mode, IsInfiniteBootEnabled: Ptr(true)},
			PCIeDevices: []PCIeDevice{{ID: sp("1"), Status: &SystemStatus{Health: sp("OK"), State: "Enabled"}}},
			Processors:  []Processor{{ID: "GPU_0", Model: sp("gpu"), PhysicalSlotNumber: Ptr(int32(1)), ComputeTrayIndex: Ptr(int32(2))}},
			BaseMac:     &base, PowerState: PowerStatePoweringOn, Sku: sp("sku"),
			BootOrder:   &BootOrder{BootOrder: []BootOption{{DisplayName: "n", ID: "Boot0001", BootOptionEnabled: Ptr(true), UefiDevicePath: sp("p")}}},
			BiosVersion: sp("b"), SerialConsoleSSHPort: Ptr(uint16(2200)), SerialConsoleIPMIPort: Ptr(uint16(623)), PartNumber: sp("pn"),
		}},
		Chassis: []Chassis{{
			ID: "Card1", Manufacturer: sp("Nvidia"), Model: sp("BlueField-3 DPU"), PartNumber: sp("900-9D3B6-00CV-AA0"), SerialNumber: sp("MT2242XZ00NX"),
			SKU:                sp("s"),
			Assemblies:         []ChassisAssembly{{MemberID: "0", Name: sp("n"), Model: sp("m"), SerialNumber: sp("s")}},
			NetworkAdapters:    []NetworkAdapter{{ID: "a", Manufacturer: sp("Nvidia"), PortMacAddresses: []nettype.MAC{mac}}},
			PhysicalSlotNumber: Ptr(int32(1)), ComputeTrayIndex: Ptr(int32(2)), TopologyID: Ptr(int32(3)), RevisionID: Ptr(int32(4)),
		}},
		Service: []Service{{ID: "FirmwareInventory", Inventories: []Inventory{{
			ID: "DPU_UEFI", Description: sp("Host image"), Version: sp("4.5.0"), ReleaseDate: sp("2026"),
			Drive: &DriveIdentity{Model: "KCD8DPUG15T3", MediaType: sp("SSD")},
		}}}},
		ComponentIntegrities:          []ComponentIntegrityEntry{{ID: "x", ComponentIntegrityType: "SPDM", ComponentIntegrityEnabled: true}},
		ComponentIntegrityUnavailable: true,
		MachineID:                     &machineID,
		Versions:                      map[FirmwareComponentType]string{FirmwareBmc: "1", FirmwareUefi: "2", drive: "3"},
		Model:                         sp("model"),
		MachineSetupStatus:            &MachineSetupStatus{Diffs: []MachineSetupDiff{{Key: "k", Expected: "e", Actual: "a"}}},
		SecureBootStatus:              &SecureBootStatus{IsEnabled: true},
		LockdownStatus:                &LockdownStatus{Status: LockdownPartial, Message: "m"},
		PhysicalSlotNumber:            Ptr(int32(1)), ComputeTrayIndex: Ptr(int32(2)), TopologyID: Ptr(int32(3)), RevisionID: Ptr(int32(4)),
	}
	want := `{"EndpointType":"Bmc","LastExplorationError":null,"LastExplorationLatency":{"secs":2,"nanos":5},"Vendor":"Nvidia",` +
		`"ServiceRoot":{"Vendor":"Nvidia","Product":"BlueField-3 DPU","OemKeys":["Nvidia"]},"HardwareClass":"nvidia_bluefield-3-dpu",` +
		`"Managers":[{"EthernetInterfaces":[{"Description":null,"Id":"eth0","InterfaceEnabled":null,"MACAddress":"94:6D:AE:53:CB:9B","LinkStatus":"LinkUp","UefiDevicePath":null}],"Id":"Bluefield_BMC","IpmiPort":623,"Model":"m","FirmwareVersion":"fw"}],` +
		`"Systems":[{"EthernetInterfaces":[{"Description":"d","Id":"oob_net0","InterfaceEnabled":true,"MACAddress":"94:6D:AE:53:CB:9B","UefiDevicePath":"17.1.0.0.10"}],` +
		`"Id":"Bluefield","Manufacturer":"Nvidia","Model":"BlueField-3 DPU","SerialNumber":"MT2242XZ00NX","Attributes":{"NicMode":"DpuMode","IsInfiniteBootEnabled":true},` +
		`"PcieDevices":[{"Description":null,"FirmwareVersion":null,"GpuVendor":null,"Id":"1","Manufacturer":null,"Name":null,"PartNumber":null,"SerialNumber":null,"Status":{"Health":"OK","HealthRollup":null,"State":"Enabled"}}],` +
		`"Processors":[{"Id":"GPU_0","Model":"gpu","PhysicalSlotNumber":1,"ComputeTrayIndex":2}],"BaseMac":"A088C208804C","PowerState":"PoweringOn","Sku":"sku",` +
		`"BootOrder":{"BootOrder":[{"DisplayName":"n","Id":"Boot0001","BootOptionEnabled":true,"UefiDevicePath":"p"}]},"BiosVersion":"b","SerialConsoleSshPort":2200,"SerialConsoleIpmiPort":623,"PartNumber":"pn"}],` +
		`"Chassis":[{"Id":"Card1","Manufacturer":"Nvidia","Model":"BlueField-3 DPU","PartNumber":"900-9D3B6-00CV-AA0","SerialNumber":"MT2242XZ00NX","SKU":"s",` +
		`"Assemblies":[{"MemberId":"0","Name":"n","Model":"m","SerialNumber":"s"}],` +
		`"NetworkAdapters":[{"Id":"a","Manufacturer":"Nvidia","Model":null,"PartNumber":null,"SerialNumber":null,"PortMacAddresses":["94:6D:AE:53:CB:9B"]}],` +
		`"PhysicalSlotNumber":1,"ComputeTrayIndex":2,"TopologyId":3,"RevisionId":4}],` +
		`"Service":[{"Id":"FirmwareInventory","Inventories":[{"Id":"DPU_UEFI","Description":"Host image","Version":"4.5.0","ReleaseDate":"2026","Drive":{"Model":"KCD8DPUG15T3","MediaType":"SSD"}}]}],` +
		`"ComponentIntegrities":[{"Id":"x","ComponentIntegrityType":"SPDM","ComponentIntegrityEnabled":true}],"ComponentIntegrityUnavailable":true,` +
		`"MachineId":"fm100dsbiu5ckus880v8407u0mkcensa39cule26im5gnpvmuufckacguc0",` +
		`"Versions":{"bmc":"1","drive-KCD8DPUG15T3":"3","uefi":"2"},"Model":"model",` +
		`"MachineSetupStatus":{"IsDone":false,"Diffs":[{"Key":"k","Expected":"e","Actual":"a"}]},"SecureBootStatus":{"IsEnabled":true},"LockdownStatus":{"Status":"Partial","Message":"m"},` +
		`"PhysicalSlotNumber":1,"ComputeTrayIndex":2,"TopologyId":3,"RevisionId":4}`
	got := mustMarshal(t, report)
	if got != want {
		t.Fatalf("encode\n got: %s\nwant: %s", got, want)
	}
	var back EndpointExplorationReport
	if err := json.Unmarshal([]byte(got), &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, report) {
		t.Fatalf("round trip\n got: %#v\nwant: %#v", back, report)
	}

	// Switch and power shelf ids are plain strings too.
	ids := EndpointExplorationReport{EndpointType: EndpointTypeBmc, Chassis: []Chassis{{ID: "MGX_NVSwitch_0", SerialNumber: sp("MGX0"), Manufacturer: sp("NVIDIA"), Model: sp("m")}}}
	sw, err := ids.GenerateSwitchID()
	if err != nil {
		t.Fatal(err)
	}
	ps, err := ids.GeneratePowerShelfID()
	if err != nil {
		t.Fatal(err)
	}
	encoded := mustMarshal(t, ids)
	if !strings.Contains(encoded, `"PowerShelfId":"`+ps.String()+`","SwitchId":"`+sw.String()+`"`) {
		t.Fatalf("ids = %s", encoded)
	}
	var idsBack EndpointExplorationReport
	if err := json.Unmarshal([]byte(encoded), &idsBack); err != nil || *idsBack.SwitchID != *sw || *idsBack.PowerShelfID != *ps {
		t.Fatalf("ids round trip: %v", err)
	}
}

// No Go caller can emit `null` where Rust emits `[]`, and strings are not
// HTML-escaped.
func TestNilSlicesAndEscaping(t *testing.T) {
	for _, v := range []any{MachineSetupStatus{}, BootOrder{}, ExploredManagedHost{HostBmcIP: netip.MustParseAddr("::1")}, HardwareInfo{}} {
		got := mustMarshal(t, v)
		if strings.Contains(got, `"Diffs":null`) || strings.Contains(got, `"BootOrder":null`) || strings.Contains(got, `"Dpus":null`) || strings.Contains(got, `s":null`) {
			t.Fatalf("null list in %s", got)
		}
	}
	if got := mustMarshal(t, HardwareInfo{}); got != `{"network_interfaces":[],"infiniband_interfaces":[],"cpu_info":[],"block_devices":[],"machine_type":"","nvme_devices":[],"dmi_data":null,"tpm_ek_certificate":null,"dpu_info":null,"gpus":[],"memory_devices":[],"tpm_description":null}` {
		t.Fatalf("default HardwareInfo = %s", got)
	}
	r := NewReportWithError(ErrOther("<a href=\"x\">&</a>"))
	got := mustMarshal(t, r)
	if !strings.Contains(got, `"Details":"<a href=\"x\">&</a>"`) {
		t.Fatalf("escaping = %s", got)
	}
	std, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, string(std), got)
	if bytes.Contains(std, []byte("<a")) {
		t.Fatal("expected json.Marshal to HTML-escape; update the Marshal doc if this changes")
	}
}
