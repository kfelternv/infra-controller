package machinecreator

import (
	"context"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// inventoryEnv adds the site's switches and power shelves, all expected in
// rack "rack-a", to a creatorEnv.
type inventoryEnv struct {
	*creatorEnv
	inventory  *InventoryCreator
	switchIPs  []netip.Addr
	shelfIPs   []netip.Addr
	suppressed map[nettype.MAC]struct{}
}

func newInventoryEnv(t *testing.T) *inventoryEnv {
	t.Helper()
	ce := newCreatorEnv(t)
	ce.seedExpectedRack(t, "rack-a", "profile-a")
	ie := &inventoryEnv{creatorEnv: ce, suppressed: map[nettype.MAC]struct{}{}}
	ce.index.switches = map[netip.Addr]*ExpectedSwitch{}
	ce.index.shelves = map[netip.Addr]*ExpectedPowerShelf{}
	for _, a := range sortedAddrs(ce.site.others) {
		report := ce.site.others[a].Report
		name := "dev-" + strings.ReplaceAll(a.String(), ".", "-")
		switch {
		case report.IsSwitch():
			ie.switchIPs = append(ie.switchIPs, a)
			ce.index.switches[a] = &ExpectedSwitch{BmcMacAddress: ce.site.bmcMacs[a], SerialNumber: "SN-" + name,
				Metadata: Metadata{Name: name, Description: "a switch", Labels: map[string]string{"k": "v"}}, RackID: ptr("rack-a")}
		case report.IsPowerShelf():
			ie.shelfIPs = append(ie.shelfIPs, a)
			ce.index.shelves[a] = &ExpectedPowerShelf{BmcMacAddress: ce.site.bmcMacs[a], SerialNumber: "SN-" + name,
				Metadata: Metadata{Name: name, Labels: map[string]string{"k": "v"}}, RackID: ptr("rack-a")}
		}
	}
	// switches and power_shelves reference their expected rows by BMC MAC.
	for table, ips := range map[string][]netip.Addr{"expected_switches": ie.switchIPs, "expected_power_shelves": ie.shelfIPs} {
		for _, a := range ips {
			if _, err := ce.pool.ExecContext(context.Background(),
				"INSERT INTO "+table+" (serial_number, bmc_mac_address, bmc_username, bmc_password) VALUES ($1, $2, 'u', 'p')", "SN-"+a.String(), ce.site.bmcMacs[a].HW()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(ie.switchIPs) < 1 || len(ie.shelfIPs) < 2 {
		t.Fatalf("site has %d switches and %d power shelves", len(ie.switchIPs), len(ie.shelfIPs))
	}
	ie.inventory = &InventoryCreator{Machines: ce.creator, Config: InventoryConfig{
		CreateMachines: true, CreatePowerShelves: true, PowerShelvesCreatedPerRun: 100, CreateSwitches: true, SwitchesCreatedPerRun: 100}}
	return ie
}

func (ie *inventoryEnv) pass(t *testing.T) *Metrics {
	t.Helper()
	metrics := NewMetrics()
	if err := ie.inventory.CreateSwitchesAndPowerShelves(context.Background(), metrics, ie.index, ie.suppressed); err != nil {
		t.Fatal(err)
	}
	return metrics
}

func (ie *inventoryEnv) counts(t *testing.T) [4]int {
	t.Helper()
	return [4]int{
		ie.queryInt(t, "SELECT count(*) FROM switches"),
		ie.queryInt(t, "SELECT count(*) FROM power_shelves"),
		ie.queryInt(t, "SELECT count(*) FROM machine_interfaces WHERE switch_id IS NOT NULL OR power_shelf_id IS NOT NULL"),
		ie.queryInt(t, "SELECT count(*) FROM racks"),
	}
}

// Step 6: switch and power shelf rows, their interface links and the rack
// row, with the per-run caps and a second run.
func TestCreateSwitchesAndPowerShelves(t *testing.T) {
	ie := newInventoryEnv(t)
	nSwitches, nShelves := len(ie.switchIPs), len(ie.shelfIPs)

	// The create flags off: identified, nothing created.
	ie.inventory.Config.CreateSwitches, ie.inventory.Config.CreatePowerShelves = false, false
	if m := ie.pass(t); m.CreatedSwitchesCount != 0 || m.CreatedPowerShelvesCount != 0 || ie.counts(t) != [4]int{} {
		t.Fatalf("create flags off: %+v, rows %v", m, ie.counts(t))
	}
	ie.inventory.Config.CreateSwitches, ie.inventory.Config.CreatePowerShelves = true, true

	// power_shelves_created_per_run = 1; the switch is suppressed.
	ie.inventory.Config.PowerShelvesCreatedPerRun = 1
	suppressedMac := ie.index.switches[ie.switchIPs[nSwitches-1]].BmcMacAddress
	ie.suppressed[suppressedMac] = struct{}{}
	m := ie.pass(t)
	if m.CreatedSwitchesCount != nSwitches-1 || m.CreatedPowerShelvesCount != 1 {
		t.Fatalf("pass 1 created %d switches, %d power shelves", m.CreatedSwitchesCount, m.CreatedPowerShelvesCount)
	}
	if got := ie.counts(t); got != [4]int{nSwitches - 1, 1, nSwitches, 1} {
		t.Fatalf("pass 1 rows %v", got)
	}
	if m.CreateSwitchesLatency == nil || m.CreatePowerShelvesLatency == nil || len(m.PhaseLatency) != 4 {
		t.Errorf("pass 1 latencies %+v", m)
	}

	// Without the cap every power shelf exists; the switch stays suppressed.
	ie.inventory.Config.PowerShelvesCreatedPerRun = 100
	if m = ie.pass(t); m.CreatedSwitchesCount != 0 || m.CreatedPowerShelvesCount != nShelves-1 {
		t.Fatalf("pass 2 created %d switches, %d power shelves", m.CreatedSwitchesCount, m.CreatedPowerShelvesCount)
	}
	if n := ie.queryInt(t, "SELECT count(*) FROM switches WHERE bmc_mac_address = $1", suppressedMac.HW()); n != 0 {
		t.Errorf("the suppressed switch was created")
	}
	delete(ie.suppressed, suppressedMac)
	if m = ie.pass(t); m.CreatedSwitchesCount != 1 {
		t.Fatalf("pass 3 created %d switches", m.CreatedSwitchesCount)
	}

	// Every switch: the row and its BMC interface link.
	for _, a := range ie.switchIPs {
		expected := ie.index.switches[a]
		id, err := ie.site.others[a].Report.GenerateSwitchID()
		if err != nil {
			t.Fatal(err)
		}
		got := ie.queryString(t, `SELECT id || '|' || name || '|' || config::text || '|' || controller_state::text || '|' || description || '|' || labels::text || '|' || rack_id || '|' || controller_state_version || '|' || version
			FROM switches WHERE bmc_mac_address = $1`, expected.BmcMacAddress.HW())
		want := id.String() + "|" + expected.Metadata.Name + `|{"name": "` + expected.Metadata.Name + `", "enable_nmxc": false, "fabric_manager_config": null}|{"state": "created"}|a switch|{"k": "v"}|rack-a|`
		if !strings.HasPrefix(got, want) || !strings.HasPrefix(id.String(), "sw100") || strings.Count(got, "|V1-T") != 2 {
			t.Errorf("switch %s row = %s\nwant prefix %s", a, got, want)
		}
		link := ie.queryString(t, `SELECT switch_id || ' ' || association_type::text || ' ' || interface_type::text || ' ' || primary_interface::text || ' ' || coalesce(machine_id, 'none')
			FROM machine_interfaces WHERE mac_address = $1`, expected.BmcMacAddress.HW())
		if link != id.String()+" Switch Bmc false none" {
			t.Errorf("switch %s BMC interface = %q", a, link)
		}
	}
	// Every power shelf.
	for _, a := range ie.shelfIPs {
		expected := ie.index.shelves[a]
		got := ie.queryString(t, `SELECT name || '|' || config::text || '|' || controller_state::text || '|' || labels::text || '|' || rack_id
			FROM power_shelves WHERE bmc_mac_address = $1`, expected.BmcMacAddress.HW())
		want := expected.Metadata.Name + `|{"name": "` + expected.Metadata.Name + `", "voltage": 240, "capacity": 100}|{"state": "initializing"}|{"k": "v"}|rack-a`
		if got != want {
			t.Errorf("power shelf %s row = %s\nwant %s", a, got, want)
		}
		id := ie.queryString(t, "SELECT id FROM power_shelves WHERE bmc_mac_address = $1", expected.BmcMacAddress.HW())
		if !strings.HasPrefix(id, "ps100") {
			t.Errorf("power shelf id %q", id)
		}
		link := ie.queryString(t, `SELECT power_shelf_id || ' ' || association_type::text || ' ' || interface_type::text || ' ' || primary_interface::text
			FROM machine_interfaces WHERE mac_address = $1`, expected.BmcMacAddress.HW())
		if link != id+" PowerShelf Bmc false" {
			t.Errorf("power shelf %s BMC interface = %q", a, link)
		}
	}
	if got := ie.queryString(t, "SELECT rack_profile_id FROM racks WHERE id = 'rack-a'"); got != "profile-a" {
		t.Errorf("rack profile = %q", got)
	}

	// Another pass creates nothing.
	before := ie.counts(t)
	if m = ie.pass(t); m.CreatedSwitchesCount != 0 || m.CreatedPowerShelvesCount != 0 || ie.counts(t) != before {
		t.Errorf("rerun created %d switches, %d power shelves; rows %v -> %v", m.CreatedSwitchesCount, m.CreatedPowerShelvesCount, before, ie.counts(t))
	}
	if before != [4]int{nSwitches, nShelves, nSwitches + nShelves, 1} {
		t.Errorf("rows %v", before)
	}
}

// Step 6: the per-device checks and a failure inside the transaction.
func TestCreateSwitchChecksAndRollback(t *testing.T) {
	ie := newInventoryEnv(t)
	ctx := context.Background()
	a := ie.switchIPs[0]
	explored := &ExploredManagedSwitch{BmcIP: a, Report: ie.site.others[a].Report}
	expected := ie.index.switches[a]

	// Not expected: skipped by the pass.
	ie.index.switches = map[netip.Addr]*ExpectedSwitch{}
	ie.index.shelves = map[netip.Addr]*ExpectedPowerShelf{}
	if m := ie.pass(t); m.CreatedSwitchesCount != 0 || m.CreatedPowerShelvesCount != 0 || ie.counts(t) != [4]int{} {
		t.Fatalf("unexpected devices were created: %v", ie.counts(t))
	}

	// The BMC endpoint has not completed preingestion.
	if _, err := ie.pool.ExecContext(ctx, `UPDATE explored_endpoints SET preingestion_state = '{"state":"initial"}' WHERE address = $1`, a); err != nil {
		t.Fatal(err)
	}
	if created, err := ie.inventory.CreateManagedSwitch(ctx, explored, expected); err != nil || created || ie.counts(t) != [4]int{} {
		t.Fatalf("preingestion incomplete: %v, %v, rows %v", created, err, ie.counts(t))
	}
	if _, err := ie.pool.ExecContext(ctx, `UPDATE explored_endpoints SET preingestion_state = '{"state":"complete"}' WHERE address = $1`, a); err != nil {
		t.Fatal(err)
	}

	// A power shelf first; then a switch declared with the shelf's BMC MAC:
	// the switch row is inserted, linking the interface a second time
	// violates Core's one-association constraint, and nothing is left.
	shelfIP := ie.shelfIPs[0]
	shelf := &ExpectedPowerShelf{BmcMacAddress: ie.site.bmcMacs[shelfIP], Metadata: Metadata{Name: "shelf-1"}}
	if created, err := ie.inventory.CreatePowerShelf(ctx, shelfIP, ie.site.others[shelfIP].Report, shelf); err != nil || !created {
		t.Fatalf("create power shelf = %v, %v", created, err)
	}
	// No rack declared: no rack row.
	if got := ie.counts(t); got != [4]int{0, 1, 1, 0} {
		t.Fatalf("rows %v", got)
	}
	clash := *expected
	clash.BmcMacAddress = shelf.BmcMacAddress
	if _, err := ie.pool.ExecContext(ctx, "INSERT INTO expected_switches (serial_number, bmc_mac_address, bmc_username, bmc_password) VALUES ('SN-clash', $1, 'u', 'p')", clash.BmcMacAddress.HW()); err != nil {
		t.Fatal(err)
	}
	created, err := ie.inventory.CreateManagedSwitch(ctx, explored, &clash)
	if created || err != ErrMaxOneInterfaceAssociation {
		t.Fatalf("switch on an associated interface: %v, %v", created, err)
	}
	if got := ie.counts(t); got != [4]int{0, 1, 1, 0} {
		t.Errorf("failed switch creation left rows: %v", got)
	}

	// A second shelf with the same name, or the same BMC MAC, is not created.
	secondIP := ie.shelfIPs[1]
	other := &ExpectedPowerShelf{BmcMacAddress: ie.site.bmcMacs[secondIP], Metadata: Metadata{Name: "shelf-1"}}
	if created, err := ie.inventory.CreatePowerShelf(ctx, secondIP, ie.site.others[secondIP].Report, other); err != nil || created {
		t.Errorf("power shelf with a taken name: %v, %v", created, err)
	}
	if created, err := ie.inventory.CreatePowerShelf(ctx, shelfIP, ie.site.others[shelfIP].Report, &ExpectedPowerShelf{BmcMacAddress: shelf.BmcMacAddress}); err != nil || created {
		t.Errorf("power shelf with a taken BMC MAC: %v, %v", created, err)
	}

	// The switch itself, then again.
	if created, err := ie.inventory.CreateManagedSwitch(ctx, explored, expected); err != nil || !created {
		t.Fatalf("create switch = %v, %v", created, err)
	}
	if created, err := ie.inventory.CreateManagedSwitch(ctx, explored, expected); err != nil || created {
		t.Errorf("second create switch = %v, %v", created, err)
	}
	if got := ie.counts(t); got != [4]int{1, 1, 2, 1} {
		t.Errorf("rows %v", got)
	}
}

// Steps 4 and 6 together: InventoryCreator.create_hosts orders the hosts by
// rack and runs the switch and power shelf pass between host creations.
func TestInventoryCreateHosts(t *testing.T) {
	ie := newInventoryEnv(t)
	ctx := context.Background()
	// Two racks: rack-b expects two hosts, both identified; rack-a expects
	// the rest plus a host that is not identified, so rack-b completes first.
	for _, ip := range []string{"10.0.0.31", "10.0.0.28"} {
		ie.index.machines[addr(ip)].Data.RackID = ptr("rack-b")
	}
	var order []string
	ie.creator.Events.CreationFinished = func(f CreationFinished) {
		if f.Outcome == OutcomeCreated {
			order = append(order, f.HostBmcIP.String())
		}
	}

	ie.inventory.Config.CreateMachines = false
	metrics := NewMetrics()
	ie.inventory.CreateHosts(ctx, metrics, ie.hosts, ie.index, nil, ie.suppressed)
	if metrics.CreatedMachines != 0 || metrics.RackHostFill != nil || ie.queryInt(t, "SELECT count(*) FROM machines") != 0 {
		t.Fatalf("create_machines off: %+v", metrics)
	}

	ie.inventory.Config.CreateMachines = true
	ie.creator.Config.SwitchAndPowerShelfPassInterval = time.Nanosecond
	ie.inventory.CreateHosts(ctx, metrics, ie.hosts, ie.index, nil, ie.suppressed)
	if metrics.CreatedMachines != 9 || len(order) != 9 {
		t.Fatalf("created %d hosts (%v)", metrics.CreatedMachines, order)
	}
	if !reflect.DeepEqual(order[:2], []string{"10.0.0.28", "10.0.0.31"}) {
		t.Errorf("creation order %v: rack-b's hosts are not first", order)
	}
	rest := append([]string(nil), order[2:]...)
	sorted := append([]string(nil), rest...)
	sortAddrStrings(sorted)
	if !reflect.DeepEqual(rest, sorted) {
		t.Errorf("rack-a hosts are not in BMC address order: %v", rest)
	}
	// rack-a expects 10.0.0.15 too, which was not identified.
	if metrics.RackHostFill == nil || *metrics.RackHostFill != (RackHostFill{Expected: 2, CompletableThisRun: 1}) {
		t.Errorf("rack host fill %+v", metrics.RackHostFill)
	}
	if metrics.CreateMachinesLatency == nil {
		t.Error("no create_machines latency")
	}
	// The pass between host creations created the switches and shelves.
	if got := ie.counts(t); got != [4]int{len(ie.switchIPs), len(ie.shelfIPs), len(ie.switchIPs) + len(ie.shelfIPs), 1} || metrics.CreatedSwitchesCount != len(ie.switchIPs) {
		t.Errorf("switch and power shelf rows after create_hosts: %v (%d counted)", got, metrics.CreatedSwitchesCount)
	}
}

func sortAddrStrings(list []string) {
	addrs := map[netip.Addr]struct{}{}
	for _, s := range list {
		addrs[addr(s)] = struct{}{}
	}
	for i, a := range sortedAddrs(addrs) {
		list[i] = a.String()
	}
}

// rack_order: racks the run completes first, then by hosts missing now, then
// rack id; unracked hosts next; ingested hosts last.
func TestOrderHostsByRackCompletion(t *testing.T) {
	host := func(ip string) IdentifiedManagedHost {
		return IdentifiedManagedHost{ExploredHost: explorermodel.ExploredManagedHost{HostBmcIP: addr(ip)}}
	}
	index := &testIndex{machines: map[netip.Addr]*ExpectedMachine{}}
	expect := func(ip, mac string, rack *string) {
		index.machines[addr(ip)] = &ExpectedMachine{BmcMacAddress: mustMAC(t, mac)}
		index.machines[addr(ip)].Data.RackID = rack
	}
	// rack-a: 3 expected, 1 ingested, 1 candidate -> 1 missing after the run.
	expect("10.0.0.1", "02:00:00:00:01:01", ptr("rack-a"))
	expect("10.0.0.2", "02:00:00:00:01:02", ptr("rack-a"))
	expect("10.0.0.3", "02:00:00:00:01:03", ptr("rack-a"))
	// rack-b: 2 expected, both candidates -> completes this run.
	expect("10.0.0.4", "02:00:00:00:01:04", ptr("rack-b"))
	expect("10.0.0.5", "02:00:00:00:01:05", ptr("rack-b"))
	// rack-c: 1 expected, ingested.
	expect("10.0.0.6", "02:00:00:00:01:06", ptr("rack-c"))
	expect("10.0.0.7", "02:00:00:00:01:07", nil)
	hosts := []IdentifiedManagedHost{host("10.0.0.7"), host("10.0.0.6"), host("10.0.0.2"), host("10.0.0.5"), host("10.0.0.9"), host("10.0.0.4"), host("10.0.0.1")}
	ingested := map[netip.Addr]struct{}{addr("10.0.0.1"): {}, addr("10.0.0.6"): {}}
	fill := OrderHostsByRackCompletion(hosts, index, ingested)
	var got []string
	for i := range hosts {
		got = append(got, hosts[i].ExploredHost.HostBmcIP.String())
	}
	want := []string{"10.0.0.4", "10.0.0.5", "10.0.0.2", "10.0.0.7", "10.0.0.9", "10.0.0.6", "10.0.0.1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
	if fill != (RackHostFill{Expected: 3, AllHostsIngested: 1, CompletableThisRun: 1}) {
		t.Errorf("fill %+v", fill)
	}
}
