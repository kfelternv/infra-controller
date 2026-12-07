package rackcontroller

import (
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// These mirror the unit tests of fabric_manager.rs; they need no database.

func testSwitchID(t *testing.T, serial string) string {
	t.Helper()
	id, err := explorermodel.SwitchIDFromHardwareInfo(serial, "nvidia", "nmx")
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

func testDevice(nodeID string) firmwareUpgradeDeviceInfo {
	s := func(v string) *string { return &v }
	return firmwareUpgradeDeviceInfo{
		NodeID: nodeID, Mac: "00:11:22:33:44:55", BmcIP: "192.0.2.10",
		BmcUsername: "admin", BmcPassword: "password",
		OsMac: s("aa:bb:cc:dd:ee:ff"), OsIP: s("198.51.100.10"),
		OsUsername: s("nvos"), OsPassword: s("password"), OsHostname: s("sw.example.com"),
	}
}

func TestValidateSwitchInventoryForNmxCluster(t *testing.T) {
	ok := testDevice("sw-1")
	noIP := testDevice("sw-2")
	noIP.OsIP = nil
	emptyUser := testDevice("sw-3")
	empty := ""
	emptyUser.OsUsername = &empty
	noPassword := testDevice("sw-4")
	noPassword.OsPassword = nil
	cases := []struct {
		switches []firmwareUpgradeDeviceInfo
		want     string
	}{
		{[]firmwareUpgradeDeviceInfo{ok}, ""},
		{nil, ""},
		{[]firmwareUpgradeDeviceInfo{ok, noIP}, "switch sw-2 is missing an NVOS IP address for ConfigureNmxCluster"},
		{[]firmwareUpgradeDeviceInfo{emptyUser}, "switch sw-3 is missing NVOS credentials for ConfigureNmxCluster"},
		{[]firmwareUpgradeDeviceInfo{noPassword}, "switch sw-4 is missing NVOS credentials for ConfigureNmxCluster"},
	}
	for _, c := range cases {
		cause, ok := validateSwitchInventoryForNmxCluster(c.switches)
		if cause != c.want || ok != (c.want == "") {
			t.Errorf("got (%q, %v), want %q", cause, ok, c.want)
		}
	}
}

func TestObservedPrimarySwitch(t *testing.T) {
	a, b, other := testSwitchID(t, "A"), testSwitchID(t, "B"), testSwitchID(t, "C")
	switches := []firmwareUpgradeDeviceInfo{testDevice(a), testDevice(b)}
	statuses := func(s ...componentmanager.ScaleUpFabricSwitchStatus) *[]componentmanager.ScaleUpFabricSwitchStatus {
		return &s
	}
	enabled := func(id string) componentmanager.ScaleUpFabricSwitchStatus {
		return componentmanager.ScaleUpFabricSwitchStatus{NodeID: id, Enabled: true}
	}
	failure := componentmanager.ScaleUpFabricResponseStatus{Kind: componentmanager.FabricResponseFailure}
	cases := []struct {
		name     string
		response componentmanager.ScaleUpFabricStatus
		primary  string
		cause    string
	}{
		{"one primary", componentmanager.ScaleUpFabricStatus{Switches: statuses(componentmanager.ScaleUpFabricSwitchStatus{NodeID: a}, enabled(b))}, b, ""},
		{"failure without details", componentmanager.ScaleUpFabricStatus{Status: failure, ErrorMessage: "  "}, "",
			"RMS GetScaleUpFabricStatus failed: no error details provided"},
		{"failure with details", componentmanager.ScaleUpFabricStatus{Status: failure, ErrorMessage: "boom"}, "",
			"RMS GetScaleUpFabricStatus failed: boom"},
		{"unknown status", componentmanager.ScaleUpFabricStatus{Status: componentmanager.ScaleUpFabricResponseStatus{Kind: componentmanager.FabricResponseUnknown, Raw: 9}}, "",
			"RMS GetScaleUpFabricStatus returned invalid status 9"},
		{"no fabric status", componentmanager.ScaleUpFabricStatus{}, "", "RMS GetScaleUpFabricStatus returned no fabric status"},
		{"no primary", componentmanager.ScaleUpFabricStatus{Switches: statuses(componentmanager.ScaleUpFabricSwitchStatus{NodeID: a})}, "",
			"RMS GetScaleUpFabricStatus reported no primary switch"},
		{"two primaries", componentmanager.ScaleUpFabricStatus{Switches: statuses(enabled(a), enabled(b))}, "",
			"RMS GetScaleUpFabricStatus reported multiple primary switches"},
		{"outside the rack", componentmanager.ScaleUpFabricStatus{Switches: statuses(enabled(other))}, "",
			"RMS returned primary switch " + other + " outside the submitted rack"},
		{"primary with an error", componentmanager.ScaleUpFabricStatus{Switches: statuses(componentmanager.ScaleUpFabricSwitchStatus{NodeID: a, Enabled: true, ErrorMessage: "ssh failed"})}, "",
			"RMS failed to inspect primary switch " + a + ": ssh failed"},
	}
	for _, c := range cases {
		primary, cause, ok := observedPrimarySwitch(switches, c.response)
		if primary != c.primary || cause != c.cause || ok != (c.cause == "") {
			t.Errorf("%s: got (%q, %q, %v), want (%q, %q)", c.name, primary, cause, ok, c.primary, c.cause)
		}
	}

	// An id that is not a SwitchId is rejected before the rack check.
	bad := componentmanager.ScaleUpFabricStatus{Switches: statuses(enabled("not-a-switch"))}
	if _, cause, ok := observedPrimarySwitch(switches, bad); ok || len(cause) < len("RMS returned invalid primary switch ID 'not-a-switch': ") ||
		cause[:len("RMS returned invalid primary switch ID 'not-a-switch': ")] != "RMS returned invalid primary switch ID 'not-a-switch': " {
		t.Errorf("invalid id: got (%q, %v)", cause, ok)
	}
}

func TestSwitchEndpointFromFirmwareDevice(t *testing.T) {
	device := testDevice("sw-1")
	endpoint, cause, ok := switchEndpointFromFirmwareDevice(device)
	if !ok {
		t.Fatal(cause)
	}
	if endpoint.BmcIP.String() != "192.0.2.10" || endpoint.NvosIP.String() != "198.51.100.10" ||
		endpoint.BmcMac.String() != "00:11:22:33:44:55" || endpoint.NvosMac.String() != "AA:BB:CC:DD:EE:FF" ||
		endpoint.BmcCredentials != secrets.NewCredentials("admin", "password") ||
		endpoint.NvosCredentials != secrets.NewCredentials("nvos", "password") ||
		endpoint.NvosHostName == nil || *endpoint.NvosHostName != "sw.example.com" {
		t.Errorf("endpoint %+v", endpoint)
	}

	// NVOS credentials fall back to the BMC's; an empty hostname is None.
	device.OsUsername, device.OsPassword = nil, nil
	empty := ""
	device.OsHostname = &empty
	endpoint, _, ok = switchEndpointFromFirmwareDevice(device)
	if !ok || endpoint.NvosCredentials != secrets.NewCredentials("admin", "password") || endpoint.NvosHostName != nil {
		t.Errorf("fallback endpoint %+v", endpoint)
	}

	prefix := func(got, want string) bool { return len(got) >= len(want) && got[:len(want)] == want }
	noMac := testDevice("sw-2")
	noMac.OsMac = nil
	if _, cause, ok := switchEndpointFromFirmwareDevice(noMac); ok || !prefix(cause, "switch sw-2 has invalid NVOS MAC: ") {
		t.Errorf("missing NVOS MAC: (%q, %v)", cause, ok)
	}
	badIP := testDevice("sw-3")
	badIP.BmcIP = "nope"
	if _, cause, ok := switchEndpointFromFirmwareDevice(badIP); ok || !prefix(cause, "switch sw-3 has invalid BMC IP: ") {
		t.Errorf("bad BMC IP: (%q, %v)", cause, ok)
	}
}

func TestValidateCompleteNmxFabricInventory(t *testing.T) {
	inventory := rackSwitchFirmwareInventory{
		SwitchIDs: []string{"sw-1", "sw-2", "sw-3"},
		Switches:  []firmwareUpgradeDeviceInfo{testDevice("sw-2")},
	}
	if cause, ok := validateCompleteNmxFabricInventory(inventory); ok || cause != "missing endpoint info for switches: sw-1, sw-3" {
		t.Errorf("got (%q, %v)", cause, ok)
	}
	inventory.SwitchIDs = []string{"sw-2"}
	if cause, ok := validateCompleteNmxFabricInventory(inventory); !ok {
		t.Errorf("complete inventory rejected: %q", cause)
	}
}

func TestFabricManagerStatusJSON(t *testing.T) {
	info := componentmanager.ControlPlaneStateConfigured
	status := componentmanager.FabricManagerStatus{FabricManagerState: componentmanager.FabricManagerOk, AdditionInfo: &info}
	want := `{"fabric_manager_state":"ok","addition_info":"CONTROL_PLANE_STATE_CONFIGURED","reason":null,"error_message":null}`
	if got := fabricManagerStatusJSON(status); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if fabricManagerDisplayStatus(status) != "running" || fabricManagerDisplayStatus(componentmanager.FabricManagerStatus{}) != "not_running" {
		t.Error("display status")
	}
}
