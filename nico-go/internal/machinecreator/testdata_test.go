package machinecreator

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The reports under testdata/reports are real exploration reports nico-go's
// BMC explorer wrote for the simulated site (one file per BMC address);
// testdata/endpoints.txt maps each BMC address to its BMC MAC.

type testSite struct {
	dpus, hosts, others map[netip.Addr]*Endpoint
	bmcMacs             map[netip.Addr]nettype.MAC
}

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

func mustMAC(t testing.TB, s string) nettype.MAC {
	t.Helper()
	m, err := nettype.ParseMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// testHostPfMac derives a DPU's host PF MAC from the DPU_SYS_IMAGE firmware
// inventory version, as `get_host_pf_mac_address` does for BlueField-3
// (`xxxx:xxxx:xxxx:xxxx` with the middle four hex digits dropped).
func testHostPfMac(r *explorermodel.EndpointExplorationReport) *nettype.MAC {
	if len(r.Systems) > 0 && r.Systems[0].BaseMac != nil {
		mac := r.Systems[0].BaseMac.MAC()
		return &mac
	}
	for i := range r.Service {
		if r.Service[i].ID != "FirmwareInventory" {
			continue
		}
		for j := range r.Service[i].Inventories {
			inv := &r.Service[i].Inventories[j]
			if inv.ID != "DPU_SYS_IMAGE" || inv.Version == nil || len(*inv.Version) != 19 {
				continue
			}
			base := strings.ReplaceAll(*inv.Version, ":", "")
			mac, err := explorermodel.SanitizedMAC(base[:6] + base[10:])
			if err != nil {
				return nil
			}
			return &mac
		}
	}
	return nil
}

// loadSite reads fresh copies of the reports, so tests can change them.
func loadSite(t testing.TB) *testSite {
	t.Helper()
	site := &testSite{dpus: map[netip.Addr]*Endpoint{}, hosts: map[netip.Addr]*Endpoint{}, others: map[netip.Addr]*Endpoint{}, bmcMacs: map[netip.Addr]nettype.MAC{}}
	list, err := os.ReadFile(filepath.Join("testdata", "endpoints.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range strings.Split(strings.TrimSpace(string(list)), ",") {
		ip, mac, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			t.Fatalf("bad endpoints.txt entry %q", pair)
		}
		site.bmcMacs[addr(ip)] = mustMAC(t, mac)
	}
	files, err := filepath.Glob(filepath.Join("testdata", "reports", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no reports: %v", err)
	}
	sort.Strings(files)
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		report := &explorermodel.EndpointExplorationReport{}
		if err := json.Unmarshal(raw, report); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		ep := &Endpoint{Address: addr(strings.TrimSuffix(filepath.Base(file), ".json")), Report: report}
		switch {
		case report.IsDpu():
			// `enrich_endpoint_exploration_report`: the explorer mints the
			// DPU machine id before the report is stored.
			if _, err := report.GenerateMachineID(false); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			ep.HostPfMacAddress = testHostPfMac(report)
			site.dpus[ep.Address] = ep
		case report.IsSwitch(), report.IsPowerShelf():
			site.others[ep.Address] = ep
		default:
			site.hosts[ep.Address] = ep
		}
	}
	return site
}

func matchedAddrs(m HostDpuMatches) []string {
	out := []string{}
	for i := range m.MatchedDpus {
		out = append(out, m.MatchedDpus[i].Endpoint.Address.String())
	}
	sort.Strings(out)
	return out
}

func modeString(m *explorermodel.BlueFieldOperatingMode) string {
	if m == nil {
		return "none"
	}
	return m.String()
}
