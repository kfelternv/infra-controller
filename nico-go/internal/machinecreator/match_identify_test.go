package machinecreator

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// Step 1: HostDpuMatches::new on the real reports.

func TestHostDpuMatchesPairsRealReports(t *testing.T) {
	site := loadSite(t)
	rules, err := NewHostBlueFieldRules(nil)
	if err != nil {
		t.Fatal(err)
	}
	index := DpuSerialIndex(site.dpus)
	if len(site.dpus) != 11 || len(site.hosts) != 11 || len(site.others) != 3 {
		t.Fatalf("site = %d dpus, %d hosts, %d others", len(site.dpus), len(site.hosts), len(site.others))
	}
	// host BMC -> its DPU BMCs, and the Manage target mode (BlueField-3 DPU
	// part numbers target DPU mode; BlueField-4 has no target).
	cases := []struct {
		host   string
		dpus   []string
		manage string
	}{
		{"10.0.0.28", []string{"10.0.0.24"}, "Dpu"},
		{"10.0.0.26", []string{"10.0.0.16"}, "none"},
		{"10.0.0.30", []string{"10.0.0.29"}, "Dpu"},
		{"10.0.0.32", []string{"10.0.0.12"}, "none"},
		{"10.0.0.20", []string{"10.0.0.17", "10.0.0.22"}, "Dpu"},
		{"10.0.0.31", []string{"10.0.0.25", "10.0.0.27"}, "Dpu"},
		{"10.0.0.10", []string{"10.0.0.36"}, "Dpu"},
		{"10.0.0.18", []string{"10.0.0.21"}, "Dpu"},
		{"10.0.0.35", []string{"10.0.0.14"}, "Dpu"},
		{"10.0.0.15", []string{}, ""},
		{"10.0.0.23", []string{}, ""},
	}
	for _, c := range cases {
		ep := site.hosts[addr(c.host)]
		if ep == nil {
			t.Fatalf("no host report %s", c.host)
		}
		for policy, want := range map[HostDpuPolicy]string{PolicyManage: c.manage, PolicyNic: "Nic", PolicyIgnore: "none"} {
			m := NewHostDpuMatches(ep, index, nil, policy, rules)
			if got := matchedAddrs(m); !reflect.DeepEqual(got, c.dpus) || m.ExpectedTotal != len(c.dpus) {
				t.Errorf("%s %s: matched %v total %d, want %v", c.host, policy, got, m.ExpectedTotal, c.dpus)
			}
			for i := range m.MatchedDpus {
				if got := modeString(m.MatchedDpus[i].TargetOperatingMode); got != want {
					t.Errorf("%s %s: target mode %s, want %s", c.host, policy, got, want)
				}
			}
		}
	}
}

func TestHostDpuMatchesFallbackSerialsAndCountRule(t *testing.T) {
	site := loadSite(t)
	rules, _ := NewHostBlueFieldRules(nil)
	index := DpuSerialIndex(site.dpus)
	zeroDpuHost := site.hosts[addr("10.0.0.15")]
	pairedHost := site.hosts[addr("10.0.0.28")] // reports MT020000000003

	cases := []struct {
		name     string
		host     *Endpoint
		serials  []string
		matched  []string
		total    int
		fallback []bool
	}{
		// Trimmed, blank dropped, duplicate dropped: one fallback match.
		{"fallback finds explored DPU", zeroDpuHost, []string{" MT020000000003 ", "", "MT020000000003"}, []string{"10.0.0.24"}, 1, []bool{true}},
		// A configured serial with no explored DPU still counts.
		{"unexplored configured serial counts", zeroDpuHost, []string{"MT020000000003", "MT0NOTEXPLORED"}, []string{"10.0.0.24"}, 2, []bool{true}},
		{"only unexplored serial", zeroDpuHost, []string{"MT0NOTEXPLORED"}, []string{}, 1, nil},
		// A configured serial the host inventory already reports uses the
		// inventory path: one match, not two.
		{"configured serial also in inventory", pairedHost, []string{"MT020000000003"}, []string{"10.0.0.24"}, 1, []bool{false}},
		// Inventory match plus a second explored DPU by fallback serial.
		{"inventory plus fallback", pairedHost, []string{"MT020000000012"}, []string{"10.0.0.21", "10.0.0.24"}, 2, []bool{false, true}},
	}
	for _, c := range cases {
		m := NewHostDpuMatches(c.host, index, &ExpectedMachine{FallbackDpuSerialNumbers: c.serials}, PolicyManage, rules)
		if got := matchedAddrs(m); !reflect.DeepEqual(got, c.matched) || m.ExpectedTotal != c.total {
			t.Errorf("%s: matched %v total %d, want %v total %d", c.name, got, m.ExpectedTotal, c.matched, c.total)
			continue
		}
		for i := range m.MatchedDpus {
			if got := m.MatchedDpus[i].source.expectedSerial != ""; got != c.fallback[i] {
				t.Errorf("%s: match %d fallback=%v, want %v", c.name, i, got, c.fallback[i])
			}
			// Fallback matches take the product from the DPU's own BMC.
			if got := modeString(m.MatchedDpus[i].TargetOperatingMode); got != "Dpu" {
				t.Errorf("%s: match %d target %s, want Dpu", c.name, i, got)
			}
		}
	}

	// A DPU missing from the explored set: the host still reports two.
	delete(index, "MT020000000033")
	m := NewHostDpuMatches(site.hosts[addr("10.0.0.20")], index, nil, PolicyManage, rules)
	if got := matchedAddrs(m); !reflect.DeepEqual(got, []string{"10.0.0.22"}) || m.ExpectedTotal != 2 {
		t.Errorf("one of two DPUs explored: matched %v total %d, want [10.0.0.22] total 2", got, m.ExpectedTotal)
	}
}

// Step 3: identify_managed_hosts on the real reports.

func identifyAll(t *testing.T, site *testSite, policy HostDpuPolicy) ([]IdentifiedManagedHost, *HostBootInterfaces, []*Endpoint, *Metrics, []BootInterfaceSelected) {
	t.Helper()
	rules, _ := NewHostBlueFieldRules(nil)
	index := DpuSerialIndex(site.dpus)
	var candidates []ConfiguredIngestionCandidate
	for _, a := range sortedAddrs(site.hosts) {
		ep := site.hosts[a]
		m := NewHostDpuMatches(ep, index, nil, policy, rules)
		var dpus []explorermodel.ExploredDpu
		for i := range m.MatchedDpus {
			d := m.MatchedDpus[i].Endpoint
			dpus = append(dpus, explorermodel.ExploredDpu{BmcIP: d.Address, HostPfMacAddress: d.HostPfMacAddress, Report: d.Report})
		}
		if policy == PolicyManage && len(dpus) == 0 {
			continue // configure_host_dpus blocks these
		}
		candidates = append(candidates, ConfiguredIngestionCandidate{Endpoint: ep, Dpus: dpus, HostDpuPolicy: policy})
	}
	metrics := NewMetrics()
	var events []BootInterfaceSelected
	hosts, boot, unmatched := IdentifyManagedHosts(candidates, metrics, func(e BootInterfaceSelected) { events = append(events, e) })
	return hosts, boot, unmatched, metrics, events
}

func TestIdentifyManagedHostsRealReports(t *testing.T) {
	site := loadSite(t)
	hosts, boot, unmatched, metrics, events := identifyAll(t, site, PolicyManage)
	for _, u := range unmatched {
		t.Errorf("unmatched host %s", u.Address)
	}
	if len(hosts) != 9 || metrics.ExplorationIdentifiedManagedHosts != 9 {
		t.Fatalf("identified %d hosts (metric %d), want 9", len(hosts), metrics.ExplorationIdentifiedManagedHosts)
	}
	byHost := map[string]IdentifiedManagedHost{}
	for _, h := range hosts {
		byHost[h.ExploredHost.HostBmcIP.String()] = h
	}
	for _, h := range hosts {
		sel := "none"
		if h.PrimaryInterfaceSelection != nil {
			sel = h.PrimaryInterfaceSelection.MacAddress.String() + "/" + fmt.Sprint(h.PrimaryInterfaceSelection.Source)
		}
		ips := []string{}
		for _, d := range h.ExploredHost.Dpus {
			chassis := "-"
			if d.HostChassisID != nil {
				chassis = *d.HostChassisID
			}
			ips = append(ips, d.BmcIP.String()+"@"+chassis)
		}
		t.Logf("host %s dpus=%v selection=%s", h.ExploredHost.HostBmcIP, ips, sel)
	}
	if len(boot.interfaces) != 0 {
		t.Errorf("boot interfaces without declared or UEFI evidence: %+v", boot.interfaces)
	}
	order := func(host string) []string {
		out := []string{}
		for _, d := range byHost[host].ExploredHost.Dpus {
			out = append(out, d.BmcIP.String())
		}
		return out
	}
	// Two DPUs: ordered by the host chassis id each pairs to (Riser_Slot1
	// before Riser_Slot2), the first one's PF MAC is the primary.
	for host, want := range map[string]struct {
		dpus []string
		mac  string
		src  explorermodel.BootInterfaceSelectionSource
	}{
		"10.0.0.20": {[]string{"10.0.0.22", "10.0.0.17"}, "02:00:00:00:00:2F", explorermodel.BootSourceRedfishChassisID},
		"10.0.0.31": {[]string{"10.0.0.25", "10.0.0.27"}, "02:00:00:00:00:28", explorermodel.BootSourceRedfishChassisID},
		"10.0.0.28": {[]string{"10.0.0.24"}, "02:00:00:00:00:02", explorermodel.BootSourceRedfishSerialNumber},
		"10.0.0.32": {[]string{"10.0.0.12"}, "02:00:00:00:00:1E", explorermodel.BootSourceRedfishSerialNumber},
	} {
		sel := byHost[host].PrimaryInterfaceSelection
		if got := order(host); !reflect.DeepEqual(got, want.dpus) || sel == nil || sel.MacAddress != mustMAC(t, want.mac) || sel.Source != want.src {
			t.Errorf("host %s: dpus %v selection %+v, want %v %s", host, got, sel, want.dpus, want.mac)
		}
	}
	if id := byHost["10.0.0.20"].ExploredHost.Dpus[1].HostChassisID; id == nil || *id != "Riser_Slot2_BlueField_3_Card" {
		t.Errorf("host chassis id of second DPU = %v", id)
	}
	// One selection event per multi-DPU managed host.
	if len(events) != 2 || events[0].HostBmcIP != "10.0.0.20" || events[0].DpuCount != 2 || events[0].Source != explorermodel.BootSourceRedfishChassisID ||
		events[0].PrimarySerial == nil || events[1].HostBmcIP != "10.0.0.31" {
		t.Errorf("events = %+v", events)
	}
}

// A declared primary MAC the host report carries with a Redfish interface id
// is the selection and the stored boot interface; if it is not a DPU PF of a
// managed host, the host is blocked.
func TestIdentifyManagedHostsDeclaredPrimary(t *testing.T) {
	site := loadSite(t)
	host := site.hosts[addr("10.0.0.28")]
	dpus := func() []explorermodel.ExploredDpu {
		d := site.dpus[addr("10.0.0.24")]
		return []explorermodel.ExploredDpu{{BmcIP: d.Address, HostPfMacAddress: d.HostPfMacAddress, Report: d.Report}}
	}
	pf := mustMAC(t, "02:00:00:00:00:02") // NIC.Slot.1-1 on the host, PF of 10.0.0.24
	metrics := NewMetrics()
	hosts, boot, unmatched := IdentifyManagedHosts([]ConfiguredIngestionCandidate{{Endpoint: host, Dpus: dpus(), HostDpuPolicy: PolicyManage, DeclaredPrimary: &pf}}, metrics, nil)
	if len(hosts) != 1 || len(unmatched) != 0 {
		t.Fatalf("declared DPU PF: %d hosts %d unmatched", len(hosts), len(unmatched))
	}
	sel := hosts[0].PrimaryInterfaceSelection
	if sel == nil || sel.MacAddress != pf || sel.Source != explorermodel.BootSourceExpectedMachine {
		t.Errorf("declared DPU PF: selection %+v", sel)
	}
	if len(boot.interfaces) != 1 || boot.interfaces[0].address != host.Address ||
		boot.interfaces[0].bootInterface != (explorermodel.MachineBootInterface{MacAddress: pf, InterfaceID: "NIC.Slot.1-1"}) {
		t.Errorf("declared DPU PF: boot interfaces %+v", boot.interfaces)
	}

	embedded := mustMAC(t, "06:00:00:00:01:01") // a host NIC that is not a DPU PF
	metrics = NewMetrics()
	hosts, boot, unmatched = IdentifyManagedHosts([]ConfiguredIngestionCandidate{{Endpoint: host, Dpus: dpus(), HostDpuPolicy: PolicyManage, DeclaredPrimary: &embedded}}, metrics, nil)
	if len(hosts) != 0 || len(unmatched) != 1 || metrics.HostDpuPairingBlockers[BlockerBootInterfaceMacMismatch] != 1 || metrics.ExplorationIdentifiedManagedHosts != 0 {
		t.Errorf("declared non-DPU MAC: %d hosts %d unmatched blockers %v", len(hosts), len(unmatched), metrics.HostDpuPairingBlockers)
	}
	// Rust adds the boot interface before the mismatch is found.
	if len(boot.interfaces) != 1 || boot.interfaces[0].bootInterface.InterfaceID != "NIC.Embedded.1-1-1" {
		t.Errorf("declared non-DPU MAC: boot interfaces %+v", boot.interfaces)
	}

	// Ignore policy: the declared host NIC is the boot interface, no DPUs.
	hosts, boot, _ = IdentifyManagedHosts([]ConfiguredIngestionCandidate{{Endpoint: host, HostDpuPolicy: PolicyIgnore, DeclaredPrimary: &embedded}}, NewMetrics(), nil)
	if len(hosts) != 1 || len(hosts[0].ExploredHost.Dpus) != 0 || hosts[0].PrimaryInterfaceSelection == nil ||
		hosts[0].PrimaryInterfaceSelection.MacAddress != embedded || len(boot.interfaces) != 1 {
		t.Errorf("Ignore with declared NIC: %+v boot %+v", hosts, boot.interfaces)
	}
}

func TestIdentifyManagedHostsPolicies(t *testing.T) {
	// Nic: hosts are registered with no DPUs, with the migration signal.
	hosts, _, unmatched, metrics, _ := identifyAll(t, loadSite(t), PolicyNic)
	if len(hosts) != 11 || len(unmatched) != 0 {
		t.Fatalf("Nic: %d hosts, %d unmatched", len(hosts), len(unmatched))
	}
	for _, h := range hosts {
		if h.ExploredHost.Dpus == nil || len(h.ExploredHost.Dpus) != 0 {
			t.Errorf("Nic: host %s has dpus %v", h.ExploredHost.HostBmcIP, h.ExploredHost.Dpus)
		}
	}
	if got := metrics.DpuMigrationSignals[SignalRegisteredZeroDpuForNic]; got != 11 {
		t.Errorf("Nic: registered_zero_dpu signal = %d, want 11", got)
	}
	// Ignore: no DPUs, no signal.
	hosts, _, _, metrics, _ = identifyAll(t, loadSite(t), PolicyIgnore)
	if len(hosts) != 11 || len(metrics.DpuMigrationSignals) != 0 {
		t.Fatalf("Ignore: %d hosts, signals %v", len(hosts), metrics.DpuMigrationSignals)
	}
	for _, h := range hosts {
		if len(h.ExploredHost.Dpus) != 0 {
			t.Errorf("Ignore: host %s has dpus", h.ExploredHost.HostBmcIP)
		}
	}
}

// The cases of Rust's `supports_bfb_install_firmware_matrix`, and version
// texts machinemodel's port refuses.
func TestSupportsBfbInstall(t *testing.T) {
	for version, want := range map[string]bool{
		"26.04-8": true, "BF4-26.04-8": true, "BF-25.10-9": true, "BF-24.10-0": true, "25.10-9": true, "BF-24.04-1": false,
		"": false, "24.10": true, "24.9": false, "24": false, "25": true, "24.10.0": true, "24.10rc1": false, "24.10-rc": false, "garbage": false, "24.10.1a": true,
	} {
		if got := supportsBfbInstall(&version); got != want {
			t.Errorf("supports_bfb_install(%q) = %v, want %v", version, got, want)
		}
	}
	if supportsBfbInstall(nil) {
		t.Error("absent firmware is supported")
	}
}
