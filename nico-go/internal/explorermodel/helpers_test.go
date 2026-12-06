package explorermodel

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The tests in this file are ports of the Rust unit tests named in each
// comment (crates/api-model/src/site_explorer/{mod,host_serial}.rs).

func optStr(s string, ok bool) *string {
	if !ok {
		return nil
	}
	return &s
}

// `hardware_class_derivation`
func TestDeriveHardwareClass(t *testing.T) {
	system := func(manufacturer, model, sku *string) *ComputerSystem {
		return &ComputerSystem{Manufacturer: manufacturer, Model: model, Sku: sku}
	}
	cases := []struct {
		name                    string
		system                  *ComputerSystem
		rootVendor, rootProduct *string
		want                    string
	}{
		{"reported fields lowercase and hyphenate into two", system(sp("Dell Inc."), sp("PowerEdge R750"), nil), nil, nil, "dell-inc_poweredge-r750"},
		{"the service root stands in for what the system omits", system(nil, nil, nil), sp("NVIDIA"), sp("GB200 NVL"), "nvidia_gb200-nvl"},
		{"a field with nothing to normalise falls through", system(sp("---"), nil, nil), nil, nil, "unknown_nomodel"},
		{"a reported SKU stays out of the key", system(sp("Dell Inc."), sp("PowerEdge R750"), sp("CKNTC2J")), nil, nil, "dell-inc_poweredge-r750"},
	}
	for _, c := range cases {
		if got := DeriveHardwareClass(c.system, c.rootVendor, c.rootProduct); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// `identify_dpu_recognizes_bluefield_model_variants`
func TestIdentifyDpuModelVariants(t *testing.T) {
	cases := []struct {
		systemID    string
		rootProduct *string
		model       string
		want        DpuModel
		isDpu       bool
	}{
		{"Bluefield", nil, "NVIDIA BlueField 2 DPU", DpuModelBlueField2, true},
		{"Bluefield", nil, "NVIDIA BlueField 3 DPU", DpuModelBlueField3, true},
		{"Bluefield", nil, "BlueField-3 DPU", DpuModelBlueField3, true},
		{"Bluefield", nil, "unrecognized DPU", DpuModelUnknown, true},
		{"BlueField_0", sp("B4240V"), "N/A", DpuModelBlueField4, true},
		{"Bluefield", sp("B4240"), "BlueField-3 DPU", DpuModelUnknown, true},
		{"System", sp("BlueField-4"), "BlueField-3 DPU", DpuModelUnknown, false},
	}
	for _, c := range cases {
		report := EndpointExplorationReport{
			Systems: []ComputerSystem{{ID: c.systemID}},
			Chassis: []Chassis{{ID: "Card1", Model: sp(c.model)}},
		}
		if c.rootProduct != nil {
			report.ServiceRoot = &ServiceRoot{Product: c.rootProduct}
		}
		got, ok := report.IdentifyDpu()
		if ok != c.isDpu || (ok && got != c.want) {
			t.Errorf("%s/%s: got %v %v", c.systemID, c.model, got, ok)
		}
		if ok {
			if name, has := report.ModelName(); !has || name != got.String() {
				t.Errorf("%s/%s: model name %q", c.systemID, c.model, name)
			}
		}
	}
}

// `identify_dpu_requires_agreeing_recognized_chassis_models`
func TestIdentifyDpuAgreeingChassisModels(t *testing.T) {
	type cm struct {
		id    string
		model *string
	}
	na := sp("N/A")
	bf3 := sp("BlueField-3 DPU")
	cases := []struct {
		models []cm
		want   DpuModel
	}{
		{[]cm{{"Card1", na}, {"Bluefield_BMC", bf3}}, DpuModelBlueField3},
		{[]cm{{"Card1", sp(" n/a ")}, {"BlueField_BMC_0", bf3}}, DpuModelBlueField3},
		{[]cm{{"Card1", nil}, {"Bluefield_BMC", bf3}}, DpuModelBlueField3},
		{[]cm{{"Card1", sp(" \t ")}, {"Bluefield_BMC", bf3}}, DpuModelBlueField3},
		{[]cm{{"Card1", bf3}, {"Bluefield_BMC", na}}, DpuModelBlueField3},
		{[]cm{{"Card1", na}, {"Bluefield_BMC", na}, {"BlueField_BMC_0", bf3}}, DpuModelBlueField3},
		{[]cm{{"Card1", sp("NVIDIA BlueField 3 DPU")}, {"Bluefield_BMC", bf3}}, DpuModelBlueField3},
		{[]cm{{"Card1", bf3}, {"Bluefield_BMC", sp("BlueField-2 DPU")}}, DpuModelUnknown},
		{[]cm{{"Card1", na}, {"Bluefield_BMC", bf3}, {"BlueField_BMC_0", sp("BlueField-2 DPU")}}, DpuModelUnknown},
		{[]cm{{"Card1", bf3}, {"Bluefield_BMC", sp("unrecognized DPU")}}, DpuModelBlueField3},
		{[]cm{{"Card1", sp("unrecognized DPU")}, {"Bluefield_BMC", bf3}}, DpuModelBlueField3},
		{nil, DpuModelUnknown},
		{[]cm{{"Card1", na}}, DpuModelUnknown},
		{[]cm{{"Card1", na}, {"unrelated", bf3}}, DpuModelUnknown},
	}
	for i, c := range cases {
		report := EndpointExplorationReport{Systems: []ComputerSystem{{ID: "Bluefield"}}}
		for _, m := range c.models {
			report.Chassis = append(report.Chassis, Chassis{ID: m.id, Model: m.model})
		}
		got, ok := report.IdentifyDpu()
		if !ok || got != c.want || !report.IsDpu() {
			t.Errorf("case %d: got %v %v, want %v", i, got, ok, c.want)
		}
		for l, r := 0, len(report.Chassis)-1; l < r; l, r = l+1, r-1 {
			report.Chassis[l], report.Chassis[r] = report.Chassis[r], report.Chassis[l]
		}
		if again, _ := report.IdentifyDpu(); again != got {
			t.Errorf("case %d: chassis order changed the result: %v vs %v", i, again, got)
		}
	}
}

func dpuReportWithCard1PartNumber(partNumber *string) EndpointExplorationReport {
	return EndpointExplorationReport{
		Systems: []ComputerSystem{{ID: "Bluefield"}},
		Chassis: []Chassis{{ID: "Card1", Model: sp("BlueField-3 DPU"), PartNumber: partNumber}},
	}
}

func dpuReportWithBf4BmcChassis(bmcChassisID, bmcPartNumber string) EndpointExplorationReport {
	systemID := "Bluefield"
	if bmcChassisID == "BlueField_BMC_0" {
		systemID = "BlueField_0"
	}
	return EndpointExplorationReport{
		Systems: []ComputerSystem{{ID: systemID}},
		Chassis: []Chassis{{ID: "Card1"}, {ID: bmcChassisID, PartNumber: sp(bmcPartNumber)}},
	}
}

// `dpu_part_number_reads_card1_part_number`,
// `dpu_part_number_falls_back_to_dpu_bmc_chassis_when_card1_empty`,
// `recognizes_legacy_and_new_bluefield_system_ids`,
// `new_bf4_ids_use_bmc_chassis_for_identity_and_pairing`.
func TestDpuPartNumberAndIdentity(t *testing.T) {
	const bf3Part, vrBf4Part = "900-9D3B6-00CV-AA0", "900-9D4A4-00CB-TS4"
	cases := []struct {
		name   string
		report EndpointExplorationReport
		want   string
		ok     bool
	}{
		{"card1", dpuReportWithCard1PartNumber(sp(bf3Part)), bf3Part, true},
		{"card1 trimmed", dpuReportWithCard1PartNumber(sp(bf3Part + "   ")), bf3Part, true},
		{"card1 absent", dpuReportWithCard1PartNumber(nil), "", false},
		{"card1 blank", dpuReportWithCard1PartNumber(sp("   ")), "", false},
		{"legacy BMC chassis", dpuReportWithBf4BmcChassis("Bluefield_BMC", vrBf4Part), vrBf4Part, true},
		{"new BMC chassis", dpuReportWithBf4BmcChassis("BlueField_BMC_0", vrBf4Part), vrBf4Part, true},
	}
	for _, c := range cases {
		if got, ok := c.report.DpuPartNumber(); ok != c.ok || got != c.want {
			t.Errorf("%s: got %q %v", c.name, got, ok)
		}
	}
	both := dpuReportWithCard1PartNumber(sp(bf3Part))
	both.Chassis = append(both.Chassis, Chassis{ID: "Bluefield_BMC", PartNumber: sp(vrBf4Part)})
	if got, _ := both.DpuPartNumber(); got != bf3Part {
		t.Errorf("Card1 part number must win when present: %q", got)
	}

	if !IsBluefieldSystem(&ComputerSystem{ID: "Bluefield"}) || !IsBluefieldSystem(&ComputerSystem{ID: "BlueField_0"}) ||
		IsBluefieldSystem(&ComputerSystem{ID: "Bluefield_0"}) {
		t.Error("bluefield system ids")
	}

	const serial = "MT2610604VN4"
	report := dpuReportWithBf4BmcChassis("BlueField_BMC_0", vrBf4Part)
	report.Chassis[1].SerialNumber = sp(serial)
	report.Chassis[1].Model = sp("B4240")
	if m, ok := report.IdentifyDpu(); !ok || m != DpuModelBlueField4 {
		t.Errorf("identify = %v %v", m, ok)
	}
	if s, ok := report.DpuPairingSerialNumber(); !ok || s != serial {
		t.Errorf("pairing serial = %q", s)
	}
	// Rust asserts machine_id_serial_number() == SERIAL; that method is not
	// exported here, so check its effect: the generated id is the one derived
	// from that serial with the placeholder board and chassis serials.
	id, err := report.GenerateMachineID(false)
	if err != nil || id == nil {
		t.Fatalf("generate: %v", err)
	}
	want, err := MachineIDFromHardwareInfoWithType(&HardwareInfo{DmiData: &DmiData{
		ProductSerial: serial, BoardSerial: DefaultDpuDmiBoardSerialNumber, ChassisSerial: DefaultDpuDmiChassisSerialNumber,
	}}, MachineTypeDpu)
	if err != nil || *id != want {
		t.Errorf("id = %s, want %s (%v)", id, want, err)
	}
}

// `is_bf4_dpu_part_number_matches_vera_rubin_sku`,
// `classifies_bluefield_kind_by_part_number`.
func TestBluefieldPartNumbers(t *testing.T) {
	if !IsBf4DpuPartNumber("900-9D4B4-CWAA-TSA") || !IsBf4DpuPartNumber("900-9D4A4-00CB-TS4") ||
		!IsBluefieldPartNumber("900-9D4A4-00CB-TS4") || IsBf4DpuPartNumber("900-9D3B6-00CV-AA0") {
		t.Error("bf4 part numbers")
	}
	cases := []struct {
		name       string
		partNumber *string
		want       MlxDeviceKind
	}{
		{"bf3 nic mode", sp("900-9D3B4-00EN-EA0"), MlxBf3NicMode},
		{"bf3 dpu mode", sp("900-9D3B6-00CV-AA0"), MlxBf3DpuMode},
		{"bf3 supernic", sp("900-9D3D4-00EN-HA0_Ax"), MlxBf3SuperNic},
		{"bf2 dpu", sp("MBF2H516A-CENOT"), MlxBf2Dpu},
		{"lenovo-branded bf3 dpu", sp("SN37B36732"), MlxBf3DpuMode},
		{"lenovo-branded bf3 dpu with trailing spaces", sp("SN37B36732   "), MlxBf3DpuMode},
		{"lenovo sr650 v4 bf3 dpu", sp("SN37C16116"), MlxBf3DpuMode},
		{"serial-like lenovo prefix", sp("SN37B36732XYZ"), MlxUnknown},
		{"bluefield without a known prefix", sp("NVIDIA BlueField mystery board"), MlxUnknown},
		{"absent part number", nil, MlxUnknown},
	}
	for _, c := range cases {
		if got := MlxDeviceKindFromPartNumber(c.partNumber); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	if !IsBf3DpuPartNumber(" SN37B36732 ") || IsBf3DpuPartNumber("SN37B36732XYZ") {
		t.Error("bf3 dpu part number trimming")
	}
}

// `test_uefi_device_path`
func TestUefiDevicePath(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"two Pci nodes", "PciRoot(0X2)/Pci(0x1,0X0)/Pci(0X0,0x1)", "2.1.0.0.1"},
		{"trailing MAC discarded", "PciRoot(0x11)/Pci(0x1,0x0)/Pci(0x0,0xa)/MAC(A088C20C87C6,0x1)", "17.1.0.0.10"},
		{"single Pci node on a root port", "PciRoot(0x7)/Pci(0x0,0x0)/MAC(525400A8282F,0x1)", "7.0.0"},
		{"three Pci nodes", "PciRoot(0x0)/Pci(0x1,0x0)/Pci(0x0,0x0)/Pci(0x0,0x0)", "0.1.0.0.0.0.0"},
		{"vendor and memory-mapped prefix", "VenHw(1E5A432C-0466-4D31-B009-D4D9239271D3)/MemoryMapped(0xB,0x14140000,0x14141FFF)/PciRoot(0x16)/Pci(0x0,0x0)/Pci(0x0,0x0)", "22.0.0.0.0"},
		{"PciRoot without any Pci node", "PciRoot(0x7)/MAC(525400A8282F,0x1)", ""},
		{"embedded hexadecimal prefix", "PciRoot(0x10x2)/Pci(0x0,0x0)", ""},
	}
	for _, c := range cases {
		got, err := ParseUefiDevicePath(c.in)
		if (c.want == "") != (err != nil) || string(got) != c.want {
			t.Errorf("%s: got %q (%v), want %q", c.name, got, err, c.want)
		}
	}
	const malformed = "PciRoot(0x7)/Pci(not-hex,0x0)"
	if _, err := ParseUefiDevicePath(malformed); err == nil || !strings.Contains(err.Error(), malformed) {
		t.Errorf("malformed path error = %v", err)
	}
}

// `rack_position_*`, `chassis_position_takes_precedence_...`
func TestRackPosition(t *testing.T) {
	i := func(v int32) *int32 { return &v }
	firstWins := EndpointExplorationReport{Chassis: []Chassis{
		{ID: "chassis_0", PhysicalSlotNumber: i(1), TopologyID: i(10)},
		{ID: "chassis_1", PhysicalSlotNumber: i(2), ComputeTrayIndex: i(5), TopologyID: i(20), RevisionID: i(3)},
	}}
	if got := firstWins.RackPosition(); !reflect.DeepEqual(got, RackPosition{i(1), i(5), i(10), i(3)}) {
		t.Errorf("first wins: %#v", got)
	}
	for _, r := range []EndpointExplorationReport{{Chassis: []Chassis{{ID: "chassis_0"}}}, {}} {
		if got := r.RackPosition(); got != (RackPosition{}) {
			t.Errorf("no position data: %#v", got)
		}
	}
	for _, c := range []struct {
		systemID, processorID string
		slot, tray            *int32
	}{
		{"HGX_Baseboard_0", "GPU_0", i(26), i(16)},
		{"System_0", "GPU_0", nil, nil},
		{"HGX_Baseboard_0", "GPU_1", nil, nil},
	} {
		report := processorPositionReport()
		report.Systems[0].ID = c.systemID
		report.Systems[0].Processors[0].ID = c.processorID
		got := report.RackPosition()
		if !reflect.DeepEqual(got.PhysicalSlotNumber, c.slot) || !reflect.DeepEqual(got.ComputeTrayIndex, c.tray) {
			t.Errorf("%s/%s: %#v", c.systemID, c.processorID, got)
		}
	}
	report := processorPositionReport()
	report.Chassis = []Chassis{{PhysicalSlotNumber: i(3), TopologyID: i(7), RevisionID: i(2)}}
	if got := report.RackPosition(); !reflect.DeepEqual(got, RackPosition{i(3), i(16), i(7), i(2)}) {
		t.Errorf("chassis precedence: %#v", got)
	}
}

// `component_power_state_does_not_create_host_power_alert`,
// `primary_power_state_alert`
func TestPowerStateAlert(t *testing.T) {
	address := netip.MustParseAddr("192.0.2.1")
	for _, component := range []PowerState{PowerStateOff, PowerStateUnknown} {
		report := EndpointExplorationReport{Systems: []ComputerSystem{
			{ID: "System_0", PowerState: PowerStateOn}, {ID: "HGX_Baseboard_0", PowerState: component},
		}}
		if report.PowerStateAlert(address) != nil {
			t.Errorf("component state %v raised an alert", component)
		}
	}
	off := EndpointExplorationReport{Systems: []ComputerSystem{{ID: "System_0", PowerState: PowerStateOff}}}
	alert := off.PowerStateAlert(address)
	if alert == nil || alert.ID != "PoweredOff" || alert.Target != "192.0.2.1" || !strings.Contains(alert.Message, "System_0") {
		t.Fatalf("alert = %#v", alert)
	}
	if (&EndpointExplorationReport{}).PowerStateAlert(address) != nil {
		t.Error("empty report raised an alert")
	}
	for state, want := range map[PowerState]bool{
		PowerStateOn: false, PowerStatePoweringOn: false, PowerStatePoweringOff: false, PowerStateOff: true,
		PowerStatePaused: true, PowerStateHibernating: true, PowerStateSleeping: true, PowerStateUnknown: true,
	} {
		report := EndpointExplorationReport{Systems: []ComputerSystem{{ID: "System_0", PowerState: state}}}
		if got := report.PowerStateAlert(address) != nil; got != want {
			t.Errorf("%v: alert %v", state, got)
		}
	}
}

// `additional_systems_do_not_change_host_identity_or_model`,
// `host_model_uses_primary_or_chassis_without_falling_back_to_component_systems`
func TestPrimarySystemIdentity(t *testing.T) {
	mac := mustMAC(t, "94:6d:ae:53:cb:9b")
	primary := ComputerSystem{
		ID: "System_0", Manufacturer: sp("NVIDIA"), Model: sp("host model"), SerialNumber: sp("host serial"),
		EthernetInterfaces: []EthernetInterface{{ID: sp("eth0"), MACAddress: &mac, InterfaceEnabled: Ptr(true)}},
	}
	single := EndpointExplorationReport{Systems: []ComputerSystem{primary}}
	if _, err := single.GenerateMachineID(true); err != nil || single.MachineID == nil {
		t.Fatalf("single: %v", err)
	}
	multiple := EndpointExplorationReport{Systems: []ComputerSystem{primary, {
		ID: "HGX_Baseboard_0", Manufacturer: sp("other vendor"), Model: sp("GPU model"), SerialNumber: sp("GPU serial"),
	}}}
	if _, err := multiple.GenerateMachineID(true); err != nil || multiple.MachineID == nil || *multiple.MachineID != *single.MachineID {
		t.Fatalf("multiple: %v", err)
	}
	sm, _ := single.ModelName()
	mm, _ := multiple.ModelName()
	if sm != mm || multiple.PrimarySystem().ID != "System_0" || !reflect.DeepEqual(multiple.AllMacAddresses(), single.AllMacAddresses()) {
		t.Error("additional system changed identity")
	}
	var back EndpointExplorationReport
	if err := json.Unmarshal([]byte(mustMarshal(t, multiple)), &back); err != nil || !reflect.DeepEqual(back, multiple) {
		t.Errorf("round trip: %v", err)
	}

	for _, c := range []struct {
		primaryModel *string
		want         string
	}{{sp("host model"), "host model"}, {nil, "host chassis"}} {
		report := EndpointExplorationReport{
			Systems: []ComputerSystem{{ID: "System_0", Model: c.primaryModel}, {ID: "HGX_Baseboard_0", Model: sp("GPU model")}},
			Chassis: []Chassis{{Model: sp("host chassis")}},
		}
		if got, ok := report.ModelName(); !ok || got != c.want {
			t.Errorf("model = %q, want %q", got, c.want)
		}
	}
}

// `dpu_hardware_info_skips_placeholder_part_descriptions`
func TestDpuHardwareInfoPartDescription(t *testing.T) {
	mac := mustMAC(t, "00:11:22:33:44:55")
	for _, c := range []struct {
		bmcModel *string
		want     string
	}{{sp(" BlueField-3 DPU "), "BlueField-3 DPU"}, {sp(" n/a "), ""}, {nil, ""}} {
		dpu := ExploredDpu{
			BmcIP: netip.MustParseAddr("192.0.2.1"), HostPfMacAddress: &mac,
			Report: &EndpointExplorationReport{
				Systems: []ComputerSystem{{ID: "Bluefield", SerialNumber: sp("test-dpu")}},
				Chassis: []Chassis{{ID: "Card1", Model: sp("N/A")}, {ID: "Bluefield_BMC", Model: c.bmcModel}},
			},
		}
		info, err := dpu.HardwareInfo()
		if err != nil || info.DpuInfo == nil || info.DpuInfo.PartDescription != c.want {
			t.Errorf("model %v: %v %#v", c.bmcModel, err, info)
		}
	}
}

// `all_mac_addresses_combines_system_and_adapter_inventory_without_duplicates`,
// `find_interface_id_for_mac`
func TestMacLookups(t *testing.T) {
	systemMac, adapterMac := mustMAC(t, "02:aa:bb:cc:dd:01"), mustMAC(t, "94:6d:ae:53:cb:9b")
	report := EndpointExplorationReport{
		Systems: []ComputerSystem{{EthernetInterfaces: []EthernetInterface{{MACAddress: &systemMac}, {MACAddress: &adapterMac}}}},
		Chassis: []Chassis{{NetworkAdapters: []NetworkAdapter{{PortMacAddresses: []nettype.MAC{systemMac, adapterMac}}}}},
	}
	if got := report.AllMacAddresses(); !reflect.DeepEqual(got, []nettype.MAC{systemMac, adapterMac}) {
		t.Errorf("all MACs = %v", got)
	}

	mac := nettype.MAC{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0x01}
	other := nettype.MAC{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}
	two := EndpointExplorationReport{Systems: []ComputerSystem{{EthernetInterfaces: []EthernetInterface{
		{ID: sp("NIC.Embedded.1"), MACAddress: &other}, {ID: sp("NIC.Slot.7-1-1"), MACAddress: &mac},
	}}}}
	single := func(id *string) EndpointExplorationReport {
		return EndpointExplorationReport{Systems: []ComputerSystem{{EthernetInterfaces: []EthernetInterface{{ID: id, MACAddress: &mac}}}}}
	}
	if got, ok := two.FindInterfaceIDForMac(mac); !ok || got != "NIC.Slot.7-1-1" {
		t.Errorf("matching MAC: %q %v", got, ok)
	}
	if _, ok := two.FindInterfaceIDForMac(nettype.MAC{}); ok {
		t.Error("unknown MAC matched")
	}
	for _, id := range []*string{nil, sp("")} {
		r := single(id)
		if _, ok := r.FindInterfaceIDForMac(mac); ok {
			t.Errorf("id %v must be treated as absent", id)
		}
	}
}

// `test_computer_system_base_mac_deserialization`
func TestComputerSystemBaseMacDecoding(t *testing.T) {
	const tmpl = `{"EthernetInterfaces": [], "Id": "Bluefield", "Manufacturer": "Nvidia", "Model": "Bluefield-3 DPU",
		"SerialNumber": "ABC1234", "Attributes": {}, "PcieDevices": [], %s "PowerState": "On"}`
	valid, err := ParseBaseMac("A088C208804C")
	if err != nil {
		t.Fatal(err)
	}
	if valid.String() != "A088C208804C" || valid.MAC().String() != "A0:88:C2:08:80:4C" {
		t.Fatalf("base mac rendering: %s %s", valid, valid.MAC())
	}
	for _, c := range []struct {
		name, field string
		want        *BaseMac
	}{
		{"invalid BaseMac -> None", `"BaseMac": "pe:",`, nil},
		{"valid BaseMac parses through", `"BaseMac": "A088C208804C",`, &valid},
		{"null BaseMac -> None", `"BaseMac": null,`, nil},
		{"missing BaseMac -> None", ``, nil},
	} {
		var system ComputerSystem
		if err := json.Unmarshal([]byte(fmt.Sprintf(tmpl, c.field)), &system); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !reflect.DeepEqual(system.BaseMac, c.want) {
			t.Errorf("%s: %v", c.name, system.BaseMac)
		}
	}
}

// `gpu_chassis_sku_for_gpu_serial`
func TestSkuForGpuSerial(t *testing.T) {
	chassis := func(serial, sku string) GpuChassisSku { return GpuChassisSku{SerialNumber: serial, SKU: sp(sku)} }
	cases := []struct {
		name    string
		chassis []GpuChassisSku
		serial  string
		want    string
		ok      bool
	}{
		{"single matching chassis", []GpuChassisSku{chassis("1653A", "0x6C070000"), chassis("1653B", "0x6D070000")}, "1653B", "0x6D070000", true},
		{"board serial shared by GPUs with the same SKU", []GpuChassisSku{chassis("1653A", "0x6C070000"), chassis("1653A", "0x6C070000")}, "1653A", "0x6C070000", true},
		{"board serial shared by GPUs with different SKUs", []GpuChassisSku{chassis("1653A", "0x6C070000"), chassis("1653A", "0x6D070000")}, "1653A", "", false},
		{"board serial shared with a GPU that reports no SKU", []GpuChassisSku{chassis("1653A", "0x6C070000"), {SerialNumber: "1653A"}}, "1653A", "", false},
		{"serials compare after trimming", []GpuChassisSku{chassis(" 1653A ", "0x6C070000")}, "1653A\n", "0x6C070000", true},
		{"no chassis with the GPU serial", []GpuChassisSku{chassis("1653A", "0x6C070000")}, "1653C", "", false},
		{"blank GPU serial does not match a blank chassis serial", []GpuChassisSku{chassis("", "0x6C070000")}, " ", "", false},
	}
	for _, c := range cases {
		if got, ok := SkuForGpuSerial(c.chassis, c.serial); ok != c.ok || got != c.want {
			t.Errorf("%s: got %q %v", c.name, got, ok)
		}
	}
}

// `is_power_shelf_by_chassis_id_or_manufacturer`,
// `generate_switch_id_falls_back_when_primary_serial_unusable`
func TestPowerShelfAndSwitch(t *testing.T) {
	for _, c := range []struct {
		id           string
		manufacturer *string
		want         bool
	}{
		{"powershelf", sp("doesnt-matter-in-this-case"), true},
		{"chassis", sp("LITE-ON TECHNOLOGY CORP."), true},
		{"chassis", sp("DELTA"), true},
		{"chassis", sp("Dell Inc."), false},
		{"chassis", nil, false},
	} {
		report := EndpointExplorationReport{Chassis: []Chassis{{ID: c.id, Manufacturer: c.manufacturer}}}
		if got := report.IsPowerShelf(); got != c.want {
			t.Errorf("%s/%v: %v", c.id, c.manufacturer, got)
		}
	}

	expected := func(serial string) SwitchID {
		id, err := SwitchIDFromHardwareInfo(serial, "NVIDIA", "Switch")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if expected("MGX0") == expected("CHASSIS0") || !strings.HasPrefix(expected("MGX0").String(), "sw100ns") || len(expected("MGX0").String()) != MachineIDLength {
		t.Fatalf("switch ids: %s %s", expected("MGX0"), expected("CHASSIS0"))
	}
	if _, err := SwitchIDFromHardwareInfo("NA", "NVIDIA", "Switch"); err == nil {
		t.Error("serial NA must be rejected")
	}
	for _, c := range []struct {
		name    string
		primary *string
		want    string
	}{
		{"valid primary serial is used", sp("MGX0"), "MGX0"},
		{"missing primary serial falls back to Chassis_0", nil, "CHASSIS0"},
		{"NA primary serial falls back to Chassis_0", sp("NA"), "CHASSIS0"},
		{"empty primary serial falls back to Chassis_0", sp(""), "CHASSIS0"},
		{"whitespace-only primary serial falls back to Chassis_0", sp("   "), "CHASSIS0"},
	} {
		report := EndpointExplorationReport{Chassis: []Chassis{
			{ID: "MGX_NVSwitch_0", SerialNumber: c.primary}, {ID: "Chassis_0", SerialNumber: sp("CHASSIS0")},
		}}
		id, err := report.GenerateSwitchID()
		if err != nil || id == nil || *id != expected(c.want) || report.SwitchID == nil || *report.SwitchID != *id {
			t.Errorf("%s: id %v err %v", c.name, id, err)
			continue
		}
		if chassis := report.SwitchChassis(); chassis == nil || chassis.SerialNumber == nil || *chassis.SerialNumber != c.want {
			t.Errorf("%s: switch chassis %#v", c.name, chassis)
		}
	}
}

// `the_attester_digest_follows_spdm_membership_alone`
func TestAttesterSet(t *testing.T) {
	member := func(id, ty string) ComponentIntegrityEntry {
		return ComponentIntegrityEntry{ID: id, ComponentIntegrityType: ty, ComponentIntegrityEnabled: true}
	}
	set := func(members ...ComponentIntegrityEntry) AttesterSet {
		if members == nil {
			members = []ComponentIntegrityEntry{}
		}
		s, ok := (&EndpointExplorationReport{ComponentIntegrities: members}).AttesterSet()
		if !ok {
			t.Fatal("a reported collection yields a set")
		}
		return s
	}
	twoGpus := set(member("HGX_ERoT_GPU_0", "SPDM"), member("HGX_ERoT_GPU_1", "SPDM"))
	if got := set(member("HGX_ERoT_GPU_1", "SPDM"), member("HGX_ERoT_GPU_0", "SPDM")); !reflect.DeepEqual(got, twoGpus) {
		t.Error("member order changed the set")
	}
	disabled := member("HGX_ERoT_GPU_1", "SPDM")
	disabled.ComponentIntegrityEnabled = false
	if got := set(member("HGX_ERoT_GPU_0", "SPDM"), disabled); !reflect.DeepEqual(got, twoGpus) {
		t.Error("disabling SPDM changed the set")
	}
	if got := set(member("HGX_ERoT_GPU_0", "SPDM"), member("HGX_ERoT_GPU_1", "SPDM"), member("TPM_0", "TPM")); !reflect.DeepEqual(got, twoGpus) {
		t.Error("a TPM member changed the set")
	}
	if set(member("HGX_ERoT_GPU_0", "SPDM")).Digest == twoGpus.Digest {
		t.Error("one member fewer must change the digest")
	}
	if _, ok := (&EndpointExplorationReport{}).AttesterSet(); ok {
		t.Error("no collection must yield no set")
	}
	if got, empty := set(member("TPM_0", "TPM")), set(); got.Digest != empty.Digest || len(got.IDs) != 0 || len(empty.IDs) != 0 {
		t.Error("a collection without SPDM members is an observed empty set")
	}
}

// `observed_host_bmc_version_requires_exact_non_blank_inventory`,
// `system_bios_version_selects_system_0_and_rejects_blank_values`,
// `observed_host_bios_version_prefers_system_and_falls_back_to_gb200_inventory`
func TestObservedHostVersions(t *testing.T) {
	withInventory := func(id, version string) EndpointExplorationReport {
		return EndpointExplorationReport{Service: []Service{{ID: "FirmwareInventory", Inventories: []Inventory{{ID: id, Version: sp(version)}}}}}
	}
	for _, c := range []struct {
		id, version, want string
		ok                bool
	}{{"BMC-Primary", "1.0.0", "", false}, {"BMC", " \t ", "", false}, {"BMC", " 1.0.0 ", "1.0.0", true}} {
		r := withInventory(c.id, c.version)
		if got, ok := r.ObservedHostBMCVersion(); ok != c.ok || got != c.want {
			t.Errorf("bmc %s/%q: %q %v", c.id, c.version, got, ok)
		}
	}

	report := EndpointExplorationReport{Systems: []ComputerSystem{
		{ID: "HGX_Baseboard_0", BiosVersion: sp("wrong-system-version")}, {ID: "System_0", BiosVersion: sp(" GBHC01A_01.05.0 ")},
	}}
	if got, ok := report.SystemBIOSVersion(); !ok || got != "GBHC01A_01.05.0" {
		t.Errorf("system bios = %q %v", got, ok)
	}
	blank := EndpointExplorationReport{Systems: []ComputerSystem{{ID: "System_0", BiosVersion: sp("  ")}}}
	if _, ok := blank.SystemBIOSVersion(); ok {
		t.Error("blank BIOS version must be absent")
	}

	// GB200_HOST_BIOS_INVENTORY_ID in Rust.
	const gb200BiosID = "HGX_FW_CPU_0"
	for _, c := range []struct {
		system, inventory *string
		want              string
		ok                bool
	}{
		{sp("system-version"), sp("inventory-version"), "system-version", true},
		{nil, sp(" inventory-version "), "inventory-version", true},
		{nil, nil, "", false},
		{sp(" \t "), sp("  "), "", false},
	} {
		r := EndpointExplorationReport{
			Systems: []ComputerSystem{{ID: "System_0", BiosVersion: c.system}},
			Service: []Service{{ID: "FirmwareInventory"}},
		}
		if c.inventory != nil {
			r.Service[0].Inventories = []Inventory{{ID: gb200BiosID, Version: c.inventory}}
		}
		if got, ok := r.ObservedHostBIOSVersion(); ok != c.ok || got != c.want {
			t.Errorf("bios %v/%v: %q %v", c.system, c.inventory, got, ok)
		}
	}
}

// ---- host_serial.rs ----

func hostSerialReport(t *testing.T, chassisID, assemblies string) EndpointExplorationReport {
	t.Helper()
	var chassis Chassis
	doc := fmt.Sprintf(`{"Id": %q, "SerialNumber": "BOARD", "Assemblies": %s}`, chassisID, assemblies)
	if err := json.Unmarshal([]byte(doc), &chassis); err != nil {
		t.Fatal(err)
	}
	return EndpointExplorationReport{
		HardwareClass: sp("acme_tray"),
		Systems:       []ComputerSystem{{SerialNumber: sp("SYSTEM"), Sku: sp("SKU")}},
		Chassis:       []Chassis{chassis},
	}
}

func pp(p Pattern) *Pattern { return &p }

func checkSerials(t *testing.T, name string, report *EndpointExplorationReport, rules HostSerialRules, want map[string]bool) {
	t.Helper()
	for serial, match := range want {
		if got := report.MatchesExpectedSerialNumber(serial, rules); got != match {
			t.Errorf("%s: %q matched = %v, want %v", name, serial, got, match)
		}
	}
}

func TestHostSerialBuiltInRules(t *testing.T) {
	// `chassis_fru_identifies_the_host_when_product_and_board_share_its_model`
	for _, model := range []string{"Titania-Bianca Compute Tray PDB", "GB200 NVL", "KINABALU PDB"} {
		report := hostSerialReport(t, "Chassis_0", fmt.Sprintf(`[
			{"MemberId":"2","Name":"PDB Product FRU Assembly2","Model":%[1]q,"SerialNumber":"163XXXXXXXXXX"},
			{"MemberId":"1","Name":"PDB Board FRU Assembly1","Model":%[1]q,"SerialNumber":"BOARD"},
			{"MemberId":"0","Name":"PDB Chassis FRU Assembly0","Model":%[1]q,"SerialNumber":" TRAY "}]`, model))
		checkSerials(t, model, &report, nil, map[string]bool{"TRAY": true, "163XXXXXXXXXX": false, "BOARD": false})
	}

	// `vera_rubin_firmware_variants_match_the_tray_serial_with_default_rules`
	for name, assemblies := range map[string]string{
		"VRB-2601-28.00": `[{"MemberId":"0","Name":"PDB Chassis FRU Assembly0","Model":"P4107","SerialNumber":"TRAY"}]`,
		"VRB-2605-16.00": `[{"MemberId":"1","Name":"PDB_0 Board FRU Assembly1","Model":"P4107","SerialNumber":"BOARD"},
			{"MemberId":"0","Name":"PDB_0 Chassis FRU Assembly0","Model":"P4107","SerialNumber":"TRAY"}]`,
	} {
		report := hostSerialReport(t, "Chassis_0", assemblies)
		checkSerials(t, name, &report, nil, map[string]bool{"TRAY": true})
	}

	// `an_unidentified_assembly_with_a_known_model_is_not_a_host_serial_source`
	report := hostSerialReport(t, "Chassis_0", `[
		{"MemberId":"2","Model":"Titania-Bianca Compute Tray PDB","SerialNumber":"PRODUCT"},
		{"MemberId":"0","Name":"PDB Chassis FRU Assembly0","Model":"Other","SerialNumber":"OTHER"}]`)
	checkSerials(t, "unidentified assembly", &report, nil, map[string]bool{"PRODUCT": false, "OTHER": false, "BOARD": true})
}

// `site_rules_choose_the_first_usable_source_for_the_hardware_class`. The Rust
// test builds the rules from JSON; rule deserialization is not ported, so the
// same rules are built directly.
func TestHostSerialSiteRules(t *testing.T) {
	rules := HostSerialRules{
		{ID: "other", HardwareClass: pp(Exact("other")), Source: HostSerialSource{Kind: HostSerialSystemSerial}},
		{ID: "missing", Source: HostSerialSource{Kind: HostSerialChassis, ChassisID: Exact("Missing")}},
		{ID: "assembly", HardwareClass: pp(Prefix("ACME_")), Source: HostSerialSource{
			Kind: HostSerialChassisAssembly, ChassisID: Exact("Chassis_0"), Name: pp(Prefix("tray")),
			Model: pp(Contains("beta")), MemberID: pp(Prefix("slot-")),
		}},
		{ID: "fallback", Source: HostSerialSource{Kind: HostSerialSystemSku}},
	}
	report := hostSerialReport(t, "Chassis_0", `[
		{"MemberId":"slot-1","Name":"board","Model":"beta","SerialNumber":"WRONG-NAME"},
		{"MemberId":"3","Name":"tray","Model":"beta","SerialNumber":"WRONG-ID"},
		{"MemberId":"slot-2","Name":"tray","Model":"alpha","SerialNumber":"WRONG-MODEL"},
		{"MemberId":"slot-3","Name":"Tray FRU","Model":"OEM BETA","SerialNumber":"  "},
		{"MemberId":"slot-4","Name":"Tray FRU","Model":"OEM BETA","SerialNumber":"SITE"},
		{"MemberId":"0","Name":"PDB Chassis FRU Assembly0","Model":"GB200 NVL","SerialNumber":"BUILT-IN"}]`)
	checkSerials(t, "class acme_tray", &report, rules, map[string]bool{"SITE": true, "BUILT-IN": false})
	report.HardwareClass = nil
	checkSerials(t, "no class", &report, rules, map[string]bool{"SKU": true, "SYSTEM": false})
	report.HardwareClass = sp("other")
	checkSerials(t, "class other", &report, rules, map[string]bool{"SYSTEM": true, "SKU": false})
	report.Systems[0].SerialNumber = nil
	report.Systems[0].Sku = sp("  ")
	checkSerials(t, "no usable site source", &report, rules, map[string]bool{"BUILT-IN": true})
}

// `chassis_patterns_use_the_first_usable_serial_across_matching_chassis`,
// `refresh_preserves_system_serial_sku_and_tray_matches_without_a_site_override`,
// `chassis_rule_selects_the_raw_serial_only_for_hosts`
func TestHostSerialChassisRules(t *testing.T) {
	var report EndpointExplorationReport
	if err := json.Unmarshal([]byte(`{"EndpointType":"Bmc","Chassis":[
		{"Id":"Board","SerialNumber":"WRONG","Assemblies":[{"MemberId":"0","Name":"Tray FRU","SerialNumber":"WRONG"}]},
		{"Id":"Tray_0","SerialNumber":" ","Assemblies":[{"MemberId":"0","Name":"Board FRU","SerialNumber":"BOARD"}]},
		{"Id":"Tray_1","SerialNumber":"CHASSIS-1","Assemblies":[{"MemberId":"0","Name":"Tray FRU","SerialNumber":"FRU-1"}]},
		{"Id":"Tray_2","SerialNumber":"CHASSIS-2","Assemblies":[{"MemberId":"0","Name":"Tray FRU","SerialNumber":"FRU-2"}]}]}`), &report); err != nil {
		t.Fatal(err)
	}
	checkSerials(t, "first matching chassis with a serial", &report,
		HostSerialRules{{ID: "site", Source: HostSerialSource{Kind: HostSerialChassis, ChassisID: Prefix("tray_")}}},
		map[string]bool{"CHASSIS-1": true})
	checkSerials(t, "first matching chassis with a usable FRU", &report,
		HostSerialRules{{ID: "site", Source: HostSerialSource{Kind: HostSerialChassisAssembly, ChassisID: Contains("RAY_"), Name: pp(Exact("Tray FRU"))}}},
		map[string]bool{"FRU-1": true})

	var legacy EndpointExplorationReport
	if err := json.Unmarshal([]byte(`{"EndpointType":"Bmc",
		"Systems":[{"Id":"System","SerialNumber":"SYSTEM","Sku":"SKU"}],
		"Chassis":[{"Id":"Chassis_0","SerialNumber":"TRAY"}]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	const gb200Tray = `[{"MemberId":"0","Name":"PDB Chassis FRU Assembly0","Model":"GB200 NVL","SerialNumber":"TRAY"}]`
	fresh := hostSerialReport(t, "Chassis_0", gb200Tray)
	missingSource := HostSerialRules{{ID: "site-other-tray", Source: HostSerialSource{Kind: HostSerialChassis, ChassisID: Exact("OtherTray")}}}
	for i, rules := range []HostSerialRules{nil, missingSource} {
		for j, r := range []*EndpointExplorationReport{&legacy, &fresh} {
			checkSerials(t, fmt.Sprintf("refresh rules %d report %d", i, j), r, rules,
				map[string]bool{"SYSTEM": true, "SKU": true, "TRAY": true, "BOARD": false, "OTHER": false})
		}
	}

	rules := HostSerialRules{{ID: "site", Source: HostSerialSource{Kind: HostSerialChassis, ChassisID: Exact("Chassis_0")}}}
	host := hostSerialReport(t, "Chassis_0", gb200Tray)
	checkSerials(t, "host", &host, rules, map[string]bool{"BOARD": true, "TRAY": false, "SYSTEM": false, "SKU": false})
	host.Chassis = append(host.Chassis, Chassis{ID: "MGX_NVSwitch_0"})
	checkSerials(t, "switch", &host, rules, map[string]bool{"TRAY": true})
}

// crates/network `sanitized_mac` and the report's MAC input parsing; the
// expectations are the documented behaviours of those two Rust functions.
func TestMacInputParsing(t *testing.T) {
	if got, err := ParseInputMAC("ch:64"); err != nil || got.String() != "00:00:00:00:00:64" {
		t.Errorf("placeholder: %s %v", got, err)
	}
	if got, err := ParseInputMAC(""); err != nil || got != (nettype.MAC{}) {
		t.Errorf("empty: %s %v", got, err)
	}
	if got, err := ParseInputMAC("a0:88:c2:08:80:4c"); err != nil || got.String() != "A0:88:C2:08:80:4C" {
		t.Errorf("plain: %s %v", got, err)
	}
	for _, in := range []string{"A088C208804C", "a0-88-c2-08-80-4c", " a088.c208.804c "} {
		if got, err := SanitizedMAC(in); err != nil || got.String() != "A0:88:C2:08:80:4C" {
			t.Errorf("sanitized %q: %s %v", in, got, err)
		}
	}
	if _, err := SanitizedMAC("A088C20880"); err == nil {
		t.Error("short MAC must fail")
	}
}
