package bmcexplorer

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// These tables are the unit tests of crates/bmc-explorer, case for case.

func mustMap(t *testing.T, doc string) jmap {
	t.Helper()
	var m jmap
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatalf("%s: %v", doc, err)
	}
	return m
}

// uefi_mac_needle_preserves_padding_uppercase_and_path_delimiters
func TestUefiMACNeedle(t *testing.T) {
	mac := nettype.MAC{0, 1, 10, 16, 160, 255}
	if got := uefiMACNeedle(mac); got != "/MAC(00010A10A0FF," {
		t.Errorf("uefiMACNeedle = %q", got)
	}
}

// lenovo_ami_lockdown_requires_config_and_host_interface_to_agree
func TestLenovoAmiLockdownStatus(t *testing.T) {
	cases := []struct {
		value string
		iface *bool
		want  explorermodel.InternalLockdownStatus
		debug string
	}{
		{"Enable", ptr(false), explorermodel.LockdownEnabled, "Some(false)"},
		{"Disable", ptr(true), explorermodel.LockdownDisabled, "Some(true)"},
		{"Enable", ptr(true), explorermodel.LockdownPartial, "Some(true)"},
		{"Disable", ptr(false), explorermodel.LockdownPartial, "Some(false)"},
		{"Disable", nil, explorermodel.LockdownPartial, "None"},
	}
	for _, c := range cases {
		writeMode := "Enable"
		if c.value == "Enable" {
			writeMode = "Disable"
		}
		attrs := jmap{
			"@odata.id":                    "/redfish/v1/Managers/Self/Oem/ConfigBMC",
			"LockoutHostControl":           c.value,
			"LockoutBiosVariableWriteMode": writeMode,
			"LockdownBiosSettingsChange":   c.value,
			"LockdownBiosUpgradeDowngrade": c.value,
		}
		status := lenovoAmiLockdownStatus(attrs, c.iface)
		if status.Status != c.want {
			t.Errorf("%s, %s: status = %v, want %v", c.value, c.debug, status.Status, c.want)
		}
		if !strings.Contains(status.Message, "host_interface="+c.debug) {
			t.Errorf("%s, %s: message %q lacks host_interface", c.value, c.debug, status.Message)
		}
	}
}

// giga_computing_ami_lockdown_status_requires_every_redfish_path_closed
func TestGigaComputingAmiLockdownStatus(t *testing.T) {
	cases := []struct {
		name       string
		interfaces []string
		want       explorermodel.InternalLockdownStatus
	}{
		{"interface disabled, AuthNone dropped, bootstrapping off",
			[]string{`{"InterfaceEnabled":false,"AuthenticationModes":["RedfishSessionAuth"],"CredentialBootstrapping":{"Enabled":false}}`},
			explorermodel.LockdownEnabled},
		{"factory state: everything open",
			[]string{`{"InterfaceEnabled":true,"AuthenticationModes":["AuthNone","BasicAuth","RedfishSessionAuth"],"CredentialBootstrapping":{"Enabled":true}}`},
			explorermodel.LockdownDisabled},
		{"interface disabled but bootstrapping still on (older lockdown)",
			[]string{`{"InterfaceEnabled":false,"AuthenticationModes":["RedfishSessionAuth"],"CredentialBootstrapping":{"Enabled":true}}`},
			explorermodel.LockdownPartial},
		{"interface disabled but AuthNone still allowed",
			[]string{`{"InterfaceEnabled":false,"AuthenticationModes":["AuthNone"],"CredentialBootstrapping":{"Enabled":false}}`},
			explorermodel.LockdownPartial},
		{"absent properties read as open", []string{`{}`}, explorermodel.LockdownDisabled},
		{"absent bootstrapping block reads as open even when the rest is shut",
			[]string{`{"InterfaceEnabled":false,"AuthenticationModes":["RedfishSessionAuth"]}`},
			explorermodel.LockdownPartial},
		{"no host interfaces at all is not lockdown", nil, explorermodel.LockdownPartial},
	}
	for _, c := range cases {
		var interfaces []jmap
		for _, doc := range c.interfaces {
			interfaces = append(interfaces, mustMap(t, doc))
		}
		if got := gigaComputingAmiLockdownStatus(interfaces).Status; got != c.want {
			t.Errorf("%s: status = %v, want %v", c.name, got, c.want)
		}
	}
}

// is_bf4_product_matches_bf4_service_root_products
func TestIsBf4Product(t *testing.T) {
	for product, want := range map[string]bool{"B4240V": true, "BlueField-4": true, "BlueField-3 DPU": false} {
		root := &nvServiceRoot{root: jmap{"Product": product}}
		if got := root.isBf4Product(); got != want {
			t.Errorf("isBf4Product(%q) = %t", product, got)
		}
	}
	if (&nvServiceRoot{root: jmap{}}).isBf4Product() {
		t.Errorf("isBf4Product without a product = true")
	}
}

// hw::supermicro firmware_version_keeps_only_the_bios_version
func TestSupermicroFirmwareVersion(t *testing.T) {
	for in, want := range map[string]string{
		"BIOS Date: 12/13/2024 Ver 2.0b":   "2.0b",
		"BIOS Date: 01/01/2025 Ver 2.4.V1": "2.4.V1",
		"01.03.41":                         "01.03.41",
		"CPLD_ID: 03E0 Rev: 0F":            "CPLD_ID: 03E0 Rev: 0F",
		"Not Present":                      "Not Present",
	} {
		if got := supermicroFirmwareVersion(in); got != want {
			t.Errorf("supermicroFirmwareVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// extracts_only_enabled_valid_ssh_and_ipmi_serial_console_ports. Where Rust
// returns Err the caller logs and uses None, so nil is the expected value.
func TestEnabledSerialConsolePort(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		want     *uint16
	}{
		{"enabled", `{"ServiceEnabled":true,"Port":2200}`, ptr(uint16(2200))},
		{"disabled", `{"ServiceEnabled":false,"Port":2200}`, nil},
		{"enabled state absent", `{"Port":2200}`, nil},
		{"port absent", `{"ServiceEnabled":true}`, nil},
		{"port null", `{"ServiceEnabled":true,"Port":null}`, nil},
		{"zero port", `{"ServiceEnabled":true,"Port":0}`, nil},
		{"negative port", `{"ServiceEnabled":true,"Port":-1}`, nil},
		{"maximum port", `{"ServiceEnabled":true,"Port":65535}`, ptr(uint16(65535))},
		{"port above u16 range", `{"ServiceEnabled":true,"Port":65536}`, nil},
	}
	for _, c := range cases {
		got := enabledSerialConsolePort(mustMap(t, c.protocol))
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// extracts_only_enabled_valid_ipmi_ports
func TestEnabledIPMIPort(t *testing.T) {
	cases := []struct {
		name string
		ipmi string
		want *uint16
	}{
		{"enabled", `{"ProtocolEnabled":true,"Port":1623}`, ptr(uint16(1623))},
		{"disabled", `{"ProtocolEnabled":false,"Port":1623}`, nil},
		{"enabled state absent", `{"Port":1623}`, nil},
		{"port absent", `{"ProtocolEnabled":true}`, nil},
		{"port null", `{"ProtocolEnabled":true,"Port":null}`, nil},
		{"negative port", `{"ProtocolEnabled":true,"Port":-1}`, nil},
		{"port above u16 range", `{"ProtocolEnabled":true,"Port":65536}`, nil},
	}
	for _, c := range cases {
		got := enabledIPMIPort(mustMap(t, c.ipmi))
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// usable_ethernet_mac_address_cases
func TestIsUsableEthernetMACAddress(t *testing.T) {
	cases := []struct {
		name    string
		enabled *bool
		mac     *string
		want    bool
	}{
		{"enabled interface with a valid MAC", ptr(true), ptr("94:6d:ae:53:cb:9b"), true},
		{"interface without an enabled state and with a valid MAC", nil, ptr("94:6d:ae:53:cb:9b"), true},
		{"disabled interface with a placeholder MAC", ptr(false), ptr("00:00:00:00:00:00"), false},
		{"enabled interface with an invalid MAC", ptr(true), ptr("not-a-mac"), false},
		{"enabled interface without a MAC", ptr(true), nil, false},
	}
	for _, c := range cases {
		if got := isUsableEthernetMACAddress(c.enabled, c.mac); got != c.want {
			t.Errorf("%s: got %t", c.name, got)
		}
	}
}

const dellHddPath = "/redfish/v1/Systems/System.Embedded.1/Storage/NonRAID.Slot.5-1/Drives/Disk.Bay.0:Enclosure.Internal.0-3:NonRAID.Slot.5-1"

// dellHdd is a Dell iDRAC SATA HDD as captured from an R760xd2, reduced to
// the properties the conversion reads, with changes applied.
func dellHdd(t *testing.T, changes string) jmap {
	drive := mustMap(t, `{"@odata.id":"`+dellHddPath+`","Id":"Disk.Bay.0:Enclosure.Internal.0-3:NonRAID.Slot.5-1",
		"Name":"Physical Disk 0:3:0","MediaType":"HDD","Model":"TOSHIBA MG11ACA2","Revision":"GR02",
		"FailurePredicted":false,"Status":{"Health":"OK","State":"Enabled"}}`)
	for k, v := range mustMap(t, changes) {
		drive[k] = v
	}
	return drive
}

// drives.rs drive_firmware_inventory_entry. An empty want means no entry.
func TestDriveFirmwareInventoryEntry(t *testing.T) {
	hdd, ssd, smr, none := ptr("HDD"), ptr("SSD"), ptr("SMR"), (*string)(nil)
	cases := []struct {
		changes string
		want    string
		media   *string
	}{
		{`{}`, "GR02", hdd},
		{`{"Revision":null,"FirmwareVersion":"1XET7106"}`, "1XET7106", hdd},
		{`{"FirmwareVersion":"LDDD2U2Q"}`, "LDDD2U2Q", hdd},
		{`{"FirmwareVersion":"  ","Revision":"GR02"}`, "GR02", hdd},
		{`{"Revision":" EIED51.C "}`, "EIED51.C", hdd},
		{`{"Revision":"EIED51.CX"}`, "", nil},
		{`{"Revision":"NVMe Spec v1.4"}`, "", nil},
		{`{"Revision":null}`, "", nil},
		{`{"FirmwareVersion":"NVMe Spec v1.4"}`, "GR02", hdd},
		{`{"MediaType":"SSD"}`, "GR02", ssd},
		{`{"MediaType":"SMR"}`, "GR02", smr},
		{`{"MediaType":null}`, "GR02", none},
		{`{"Model":"TOSHIBA MG11ACA2 "}`, "GR02", hdd},
		{`{"Model":""}`, "", nil},
		{`{"Status":{"State":"Absent"}}`, "", nil},
		{`{"Status":null}`, "", nil},
		{`{"FailurePredicted":true}`, "GR02", hdd},
	}
	for _, c := range cases {
		entry, ok := driveToFirmwareInventory(exploredDrive{drive: dellHdd(t, c.changes)})
		if !ok {
			if c.want != "" {
				t.Errorf("%s: no entry, want version %s", c.changes, c.want)
			}
			continue
		}
		if c.want == "" {
			t.Errorf("%s: got entry %+v, want none", c.changes, entry)
			continue
		}
		got, _ := json.Marshal(entry)
		want, _ := json.Marshal(explorermodel.Inventory{
			ID:          "Drive_TOSHIBA MG11ACA2_Disk.Bay.0:Enclosure.Internal.0-3:NonRAID.Slot.5-1",
			Description: ptr(dellHddPath),
			Version:     ptr(c.want),
			Drive:       &explorermodel.DriveIdentity{Model: "TOSHIBA MG11ACA2", MediaType: c.media},
		})
		if string(got) != string(want) {
			t.Errorf("%s:\n got %s\nwant %s", c.changes, got, want)
		}
	}
}

// drives.rs drive_version_from_storage_controller
func TestDriveVersionFromStorageController(t *testing.T) {
	const micron, intel = "Micron_7450_MTFDKBG960TFR", "INTEL SSDPF2KE016T1O"
	type ctl struct{ model, version string }
	cases := []struct {
		changes     string
		controllers []ctl
		want        string
	}{
		{`{}`, []ctl{{intel, "9CV10420"}, {micron, "E2MU116"}}, "E2MU116"},
		{`{}`, []ctl{{" Micron_7450_MTFDKBG960TFR ", " E2MU116 "}}, "E2MU116"},
		{`{}`, []ctl{{micron, "E2MU116"}, {micron, "E2MU116"}}, "E2MU116"},
		{`{}`, nil, ""},
		{`{}`, []ctl{{intel, "9CV10420"}}, ""},
		{`{}`, []ctl{{micron, "NVMe Spec v1.4"}}, ""},
		{`{}`, []ctl{{micron, "E2MU116"}, {micron, "E2MU300"}}, ""},
		{`{"FirmwareVersion":"E2MU300"}`, []ctl{{micron, "E2MU116"}}, "E2MU300"},
	}
	for i, c := range cases {
		// An NVMe drive as a Lenovo HS350X V3 reports it: Revision holds the
		// NVMe specification version.
		drive := mustMap(t, `{"@odata.id":"/redfish/v1/Systems/Self/Storage/1/Drives/0","Id":"0","Name":"Drive 0",
			"MediaType":"SSD","Model":"Micron_7450_MTFDKBG960TFR","Revision":"NVMe Spec v1.4","Status":{"State":"Enabled"}}`)
		for k, v := range mustMap(t, c.changes) {
			drive[k] = v
		}
		var controllers []jmap
		for _, ct := range c.controllers {
			controllers = append(controllers, jmap{"Model": ct.model, "FirmwareVersion": ct.version})
		}
		entry, ok := driveToFirmwareInventory(exploredDrive{drive: drive, controllers: controllers})
		got := ""
		if ok && entry.Version != nil {
			got = *entry.Version
		}
		if got != c.want {
			t.Errorf("case %d: version %q, want %q", i, got, c.want)
		}
	}
}
