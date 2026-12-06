package machinecreator

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/resourcepool"
)

// testIndex is the ExpectedIndex of a site: one expected machine per host BMC.
type testIndex struct {
	machines   map[netip.Addr]*ExpectedMachine
	bmcMacs    map[netip.Addr]nettype.MAC
	hasMachine func(netip.Addr) bool
	switches   map[netip.Addr]*ExpectedSwitch
	shelves    map[netip.Addr]*ExpectedPowerShelf
}

func (i *testIndex) MatchedExpectedMachine(ip netip.Addr) *ExpectedMachine { return i.machines[ip] }
func (i *testIndex) MatchedExpectedSwitch(ip netip.Addr) *ExpectedSwitch   { return i.switches[ip] }
func (i *testIndex) MatchedExpectedPowerShelf(ip netip.Addr) *ExpectedPowerShelf {
	return i.shelves[ip]
}
func (i *testIndex) UnderlayInterfaceMac(ip netip.Addr) (nettype.MAC, bool) {
	mac, ok := i.bmcMacs[ip]
	return mac, ok
}
func (i *testIndex) UnderlayInterfaceHasMachine(ip netip.Addr) bool {
	return i.hasMachine != nil && i.hasMachine(ip)
}
func (i *testIndex) ExpectedHostsPerRack() map[string]int {
	out := map[string]int{}
	for _, m := range i.machines {
		if m.Data.RackID != nil {
			out[*m.Data.RackID]++
		}
	}
	return out
}

// recordingReconciler stands in for Core's after-commit admin address repair
// (unexported in internal/core): it records the hosts it was called for.
type recordingReconciler struct {
	mu    sync.Mutex
	hosts []string
	err   error
}

func (r *recordingReconciler) ReconcileAdminAddressesAfterCommit(_ context.Context, host machinemodel.HostMachineID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts = append(r.hosts, host.String())
	return r.err
}

type failingProfiles struct{ err error }

func (f failingProfiles) ValidateProfile(string) error { return f.err }

// identifySite runs matching and identify_managed_hosts over the site's real
// reports, as explore_site does, under the Manage policy.
func identifySite(t *testing.T, site *testSite) []IdentifiedManagedHost {
	t.Helper()
	rules, _ := NewHostBlueFieldRules(nil)
	index := DpuSerialIndex(site.dpus)
	var candidates []ConfiguredIngestionCandidate
	for _, a := range sortedAddrs(site.hosts) {
		ep := site.hosts[a]
		m := NewHostDpuMatches(ep, index, nil, PolicyManage, rules)
		if len(m.MatchedDpus) == 0 {
			continue
		}
		var dpus []explorermodel.ExploredDpu
		for i := range m.MatchedDpus {
			d := m.MatchedDpus[i].Endpoint
			dpus = append(dpus, explorermodel.ExploredDpu{BmcIP: d.Address, HostPfMacAddress: d.HostPfMacAddress, Report: d.Report})
		}
		candidates = append(candidates, ConfiguredIngestionCandidate{Endpoint: ep, Dpus: dpus, HostDpuPolicy: PolicyManage})
	}
	hosts, _, _ := IdentifyManagedHosts(candidates, NewMetrics(), nil)
	return hosts
}

type creatorEnv struct {
	*testEnv
	site       *testSite
	hosts      []IdentifiedManagedHost
	index      *testIndex
	creator    *Creator
	reconciler *recordingReconciler
	finished   []CreationFinished
}

// newCreatorEnv is a seeded site with the lo-ip pool defined and a Creator
// over it. Every host is expected, in rack "rack-a", with DPF enabled.
func newCreatorEnv(t *testing.T) *creatorEnv {
	t.Helper()
	env := newIsolatedEnv(t)
	ctx := context.Background()
	site := loadSite(t)
	env.seedSite(t, site)
	// Core's DefineResourcePools port refuses ipv4 pools; define lo-ip with
	// the port of define_by_prefix in internal/resourcepool.
	if err := resourcepool.DefineIPv4Prefix(ctx, env.pool, resourcepool.PoolLoopbackIP, "10.2.0.0/26"); err != nil {
		t.Fatal(err)
	}
	registry, err := resourcepool.LoadRegistry(ctx, env.pool)
	if err != nil {
		t.Fatal(err)
	}
	ce := &creatorEnv{testEnv: env, site: site, hosts: identifySite(t, site), reconciler: &recordingReconciler{}}
	ce.index = &testIndex{machines: map[netip.Addr]*ExpectedMachine{}, bmcMacs: site.bmcMacs}
	for a := range site.hosts {
		ce.index.machines[a] = &ExpectedMachine{
			BmcMacAddress: site.bmcMacs[a],
			DpuPolicy:     PolicyManage,
			Data:          machinedb.ExpectedMachineData{RackID: ptr("rack-a"), DpfEnabled: ptr(true)},
		}
	}
	// The underlay interface snapshot the explorer loads: is the BMC's
	// machine interface owned by a machine.
	ce.index.hasMachine = func(ip netip.Addr) bool {
		return ce.queryInt(t, "SELECT count(*) FROM machine_interfaces WHERE mac_address = $1 AND machine_id IS NOT NULL", site.bmcMacs[ip].HW()) == 1
	}
	ce.creator = &Creator{
		Pool: env.pool,
		Config: Config{
			MachinesCreatedPerRun:      100,
			MachineCreationConcurrency: 1,
			MachineCreationTimeout:     time.Minute,
			DpfEnabledAtSite:           true,
		},
		Registry:       registry,
		Pools:          &resourcepool.DpuPools{},
		Admission:      NewAdmissionGate(16),
		AdminAddresses: ce.reconciler,
	}
	ce.creator.Events.CreationFinished = func(f CreationFinished) { ce.finished = append(ce.finished, f) }
	return ce
}

func (ce *creatorEnv) host(t *testing.T, bmcIP string) *IdentifiedManagedHost {
	t.Helper()
	for i := range ce.hosts {
		if ce.hosts[i].ExploredHost.HostBmcIP == addr(bmcIP) {
			return &ce.hosts[i]
		}
	}
	t.Fatalf("host %s was not identified", bmcIP)
	return nil
}

// tableCounts are the row counts creation writes to.
func (ce *creatorEnv) tableCounts(t *testing.T) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{"machines", "machine_topologies", "machine_interfaces", "machine_interface_addresses", "machine_state_history",
		"predicted_machine_interfaces", "racks"} {
		out[table] = ce.queryInt(t, "SELECT count(*) FROM "+table)
	}
	out["allocated pool values"] = ce.queryInt(t, "SELECT count(*) FROM resource_pool WHERE allocated IS NOT NULL")
	out["owned interfaces"] = ce.queryInt(t, "SELECT count(*) FROM machine_interfaces WHERE machine_id IS NOT NULL")
	return out
}

func (ce *creatorEnv) dump(t *testing.T, query string, args ...any) {
	t.Helper()
	rows, err := ce.pool.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		t.Log(s)
	}
}

// setDpuBmcFirmware gives the DPU reports of a host a BMC firmware version.
// The simulator reports an empty BMC_Firmware version, which never supports
// BFB install; the DPF test needs one that does.
func setDpuBmcFirmware(h *IdentifiedManagedHost, version string) {
	for i := range h.ExploredHost.Dpus {
		report := h.ExploredHost.Dpus[i].Report
		for s := range report.Service {
			for j := range report.Service[s].Inventories {
				if report.Service[s].Inventories[j].ID == "BMC_Firmware" {
					report.Service[s].Inventories[j].Version = ptr(version)
				}
			}
		}
	}
}

func (ce *creatorEnv) seedExpectedRack(t *testing.T, rackID, profileID string) {
	t.Helper()
	if _, err := ce.pool.ExecContext(context.Background(),
		`INSERT INTO expected_racks (rack_id, rack_profile_id, metadata_name) VALUES ($1, $2, $1)`, rackID, profileID); err != nil {
		t.Fatal(err)
	}
}

// Step 4: one managed host with two DPUs, read back row by row.
func TestCreateManagedHostWritesCoreRows(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	ce.seedExpectedRack(t, "rack-a", "profile-a")
	h := ce.host(t, "10.0.0.20")
	setDpuBmcFirmware(h, "BF-24.10-17")
	expected := ce.index.machines[addr("10.0.0.20")]

	created, err := ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected)
	if err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}

	// DPU machine ids are the ids the explorer minted into the reports; the
	// host is the predicted host derived from the first DPU's hardware info.
	var dpuIDs []string
	for i := range h.ExploredHost.Dpus {
		id, err := h.ExploredHost.Dpus[i].MachineIDIfValidReport()
		if err != nil {
			t.Fatal(err)
		}
		dpuIDs = append(dpuIDs, id.String())
	}
	if len(dpuIDs) != 2 || !strings.HasPrefix(dpuIDs[0], "fm100d") {
		t.Fatalf("dpu ids %v", dpuIDs)
	}
	hostID := "fm100p" + dpuIDs[0][len("fm100d"):]
	if n := ce.queryInt(t, "SELECT count(*) FROM machines"); n != 3 {
		t.Fatalf("%d machines, want 3", n)
	}
	const wantState = `{"state": "configureastra", "configure_astra_state": {"state": "enablenics"}}`
	for _, id := range append([]string{hostID}, dpuIDs...) {
		if got := ce.queryString(t, "SELECT controller_state::text FROM machines WHERE id = $1", id); got != wantState {
			t.Errorf("controller_state of %s = %s", id, got)
		}
		history := ce.queryString(t, "SELECT string_agg(state->>'state', ',' ORDER BY id) FROM machine_state_history WHERE object_id = $1", id)
		if history != "created,configureastra" {
			t.Errorf("state history of %s = %s", id, history)
		}
		if got := ce.queryString(t, "SELECT topology_update_needed::text FROM machine_topologies WHERE machine_id = $1", id); got != "true" {
			t.Errorf("topology_update_needed of %s = %q", id, got)
		}
		if v := ce.queryInt(t, "SELECT machine_state_model_version FROM machines WHERE id = $1", id); v != int(machinemodel.CurrentStateModelVersion) {
			t.Errorf("state model version of %s = %d", id, v)
		}
	}
	// One state version for the whole managed host.
	if n := ce.queryInt(t, "SELECT count(DISTINCT controller_state_version) FROM machines"); n != 1 {
		t.Errorf("%d controller state versions, want 1", n)
	}

	// The DPUs: loopback and ASN from the pools, owned by the DPU; topology
	// from the report; the BMC interface owned by the DPU; the OOB NIC
	// predicted on the underlay.
	for i, id := range dpuIDs {
		dpu := &h.ExploredHost.Dpus[i]
		loopback := ce.queryString(t, "SELECT network_config->>'loopback_ip' FROM machines WHERE id = $1", id)
		if !netip.MustParsePrefix("10.2.0.0/26").Contains(netip.MustParseAddr(loopback)) {
			t.Errorf("loopback of %s = %s", id, loopback)
		}
		if owner := ce.queryString(t, "SELECT state->>'owner' FROM resource_pool WHERE name = 'lo-ip' AND value = $1 AND state->>'owner_type' = 'machine'", loopback); owner != id {
			t.Errorf("lo-ip %s owner = %q, want %s", loopback, owner, id)
		}
		asn := ce.queryString(t, "SELECT asn::text FROM machines WHERE id = $1", id)
		if owner := ce.queryString(t, "SELECT state->>'owner' FROM resource_pool WHERE name = 'fnn-asn' AND value = $1", asn); owner != id {
			t.Errorf("fnn-asn %s owner = %q, want %s", asn, owner, id)
		}
		if got := ce.queryString(t, "SELECT topology->'discovery_data'->'Info'->'dpu_info'->>'factory_mac_address' FROM machine_topologies WHERE machine_id = $1", id); !strings.EqualFold(got, dpu.HostPfMacAddress.String()) {
			t.Errorf("topology factory mac of %s = %q", id, got)
		}
		if got := ce.queryString(t, "SELECT topology->'bmc_info'->>'ip' FROM machine_topologies WHERE machine_id = $1", id); got != dpu.BmcIP.String() {
			t.Errorf("topology bmc ip of %s = %q", id, got)
		}
		if got := ce.queryString(t, "SELECT machine_id FROM machine_interfaces WHERE mac_address = $1", ce.site.bmcMacs[dpu.BmcIP].HW()); got != id {
			t.Errorf("BMC interface of %s is owned by %q", id, got)
		}
		oob := dpuOobMacAddress(dpu.Report)
		if got := ce.queryString(t, "SELECT machine_id || ' ' || expected_network_segment_type::text FROM predicted_machine_interfaces WHERE mac_address = $1", oob.HW()); got != id+" underlay" {
			t.Errorf("OOB prediction of %s = %q", id, got)
		}
		// The host's admin interface behind this DPU.
		got := ce.queryString(t, `SELECT mi.machine_id || ' ' || mi.primary_interface::text || ' ' || ns.network_segment_type::text
			FROM machine_interfaces mi JOIN network_segments ns ON ns.id = mi.segment_id WHERE mi.attached_dpu_machine_id = $1`, id)
		want := hostID + map[bool]string{true: " true admin", false: " false admin"}[i == 0]
		if got != want {
			t.Errorf("host interface behind %s = %q, want %q", id, got, want)
		}
		if got := ce.queryString(t, "SELECT mac_address::text FROM machine_interfaces WHERE attached_dpu_machine_id = $1", id); !strings.EqualFold(got, dpu.HostPfMacAddress.String()) {
			t.Errorf("host interface MAC behind %s = %q", id, got)
		}
		if n := ce.queryInt(t, `SELECT count(*) FROM machine_interface_addresses a JOIN machine_interfaces mi ON mi.id = a.interface_id
			WHERE mi.attached_dpu_machine_id = $1 AND a.address << '10.1.0.0/24'`, id); n != 1 {
			t.Errorf("host interface behind %s has %d admin addresses", id, n)
		}
	}

	// The host.
	if got := ce.queryString(t, "SELECT coalesce(network_config->>'loopback_ip', 'none') || ' ' || coalesce(asn::text, 'none') || ' ' || rack_id || ' ' || dpf::text FROM machines WHERE id = $1", hostID); got != `none none rack-a {"enabled": true, "used_for_ingestion": true}` {
		t.Errorf("host row = %s", got)
	}
	if got := ce.queryString(t, "SELECT dpf::text FROM machines WHERE id = $1", dpuIDs[0]); got != `{"enabled": true, "used_for_ingestion": false}` {
		t.Errorf("dpu dpf = %s", got)
	}
	if got := ce.queryString(t, "SELECT machine_id FROM machine_interfaces WHERE mac_address = $1", ce.site.bmcMacs[addr("10.0.0.20")].HW()); got != hostID {
		t.Errorf("host BMC interface is owned by %q", got)
	}
	if got := ce.queryString(t, "SELECT topology->'bmc_info'->>'ip' FROM machine_topologies WHERE machine_id = $1", hostID); got != "10.0.0.20" {
		t.Errorf("host topology bmc ip = %q", got)
	}
	if n := ce.queryInt(t, "SELECT count(*) FROM machine_interfaces WHERE machine_id = $1 AND primary_interface", hostID); n != 1 {
		t.Errorf("host has %d primary interfaces", n)
	}
	// The rack row, from the expected rack.
	if got := ce.queryString(t, "SELECT rack_profile_id FROM racks WHERE id = 'rack-a'"); got != "profile-a" {
		t.Errorf("rack profile = %q", got)
	}
	// The desired boot interface: the primary host interface.
	primaryMac := h.ExploredHost.Dpus[0].HostPfMacAddress.String()
	if got := ce.queryString(t, "SELECT desired_mac_address::text || ' ' || selection_source::text FROM machine_boot_interfaces WHERE machine_id = $1", hostID); !strings.EqualFold(got, primaryMac+" legacy_unknown") {
		t.Errorf("desired boot interface = %q, want %s legacy_unknown", got, primaryMac)
	}
	if len(ce.reconciler.hosts) != 1 || ce.reconciler.hosts[0] != hostID {
		t.Errorf("after-commit repair ran for %v", ce.reconciler.hosts)
	}

	// A second attempt creates nothing and changes nothing.
	before := ce.tableCounts(t)
	created, err = ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected)
	if err != nil || created {
		t.Fatalf("second create = %v, %v", created, err)
	}
	if after := ce.tableCounts(t); !reflect.DeepEqual(before, after) {
		t.Errorf("second create changed rows: %v -> %v", before, after)
	}
	if len(ce.reconciler.hosts) != 1 {
		t.Errorf("after-commit repair ran again: %v", ce.reconciler.hosts)
	}
}

// DPF is not marked when the site has it off, and the default simulator
// firmware (empty version) does not support BFB install.
func TestCreateManagedHostDpfNotPossible(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	h := ce.host(t, "10.0.0.28")
	if created, err := ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, ce.index.machines[addr("10.0.0.28")]); err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	if got := ce.queryString(t, "SELECT dpf::text FROM machines WHERE id LIKE 'fm100p%'"); got != `{"enabled": true, "used_for_ingestion": false}` {
		t.Errorf("empty firmware: dpf = %s", got)
	}
	// No expected rack: the host keeps its rack id, no rack row is made.
	if n := ce.queryInt(t, "SELECT count(*) FROM racks"); n != 0 {
		t.Errorf("%d racks", n)
	}

	ce.creator.Config.DpfEnabledAtSite = false
	h = ce.host(t, "10.0.0.20")
	setDpuBmcFirmware(h, "BF-24.10-17")
	if created, err := ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, ce.index.machines[addr("10.0.0.20")]); err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	if n := ce.queryInt(t, "SELECT count(*) FROM machines WHERE (dpf->>'used_for_ingestion')::bool"); n != 0 {
		t.Errorf("%d machines marked ingested with DPF", n)
	}
}

// Step 4: creation_run and create_hosts — the per-run cap, skipped hosts,
// and a later run that creates nothing.
func TestCreateHostsPerRunLimitAndRerun(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	ce.seedExpectedRack(t, "rack-a", "profile-a")
	if len(ce.hosts) != 9 {
		t.Fatalf("identified %d hosts, want 9", len(ce.hosts))
	}
	// One host is not expected.
	delete(ce.index.machines, addr("10.0.0.31"))
	predictedHosts := func() int { return ce.queryInt(t, "SELECT count(*) FROM machines WHERE id LIKE 'fm100p%'") }
	outcomes := func() map[string]int {
		out := map[string]int{}
		for _, f := range ce.finished {
			out[f.Outcome]++
		}
		ce.finished = nil
		return out
	}

	// Run 1: machines_created_per_run = 2.
	ce.creator.Config.MachinesCreatedPerRun = 2
	metrics := NewMetrics()
	if progress := ce.creator.NewCreationRun(ce.hosts, ce.index, nil).CreateHosts(ctx, metrics); progress != CreationDone {
		t.Errorf("progress = %v", progress)
	}
	if metrics.CreatedMachines != 2 || predictedHosts() != 2 {
		t.Fatalf("run 1 created %d, %d hosts in the database", metrics.CreatedMachines, predictedHosts())
	}
	if got := outcomes(); got[OutcomeCreated] != 2 || len(got) != 1 {
		t.Errorf("run 1 outcomes %v", got)
	}
	// The racks are ensured before dispatch.
	if n := ce.queryInt(t, "SELECT count(*) FROM racks WHERE id = 'rack-a'"); n != 1 {
		t.Errorf("%d rack rows", n)
	}

	// Run 2: no cap in the way, four at a time. The two existing hosts are
	// skipped, the unexpected host is refused, the other six are created.
	ce.creator.Config.MachinesCreatedPerRun = 100
	ce.creator.Config.MachineCreationConcurrency = 4
	metrics = NewMetrics()
	ce.creator.NewCreationRun(ce.hosts, ce.index, nil).CreateHosts(ctx, metrics)
	if metrics.CreatedMachines != 6 || predictedHosts() != 8 {
		t.Fatalf("run 2 created %d, %d hosts in the database", metrics.CreatedMachines, predictedHosts())
	}
	if got := outcomes(); got[OutcomeCreated] != 6 || got[OutcomeSkippedExisting] != 2 || got[OutcomeSkippedUnexpected] != 1 || got[OutcomeFailed] != 0 {
		t.Errorf("run 2 outcomes %v", got)
	}
	// Every DPU has its own loopback and ASN; every host one primary.
	dpus := ce.queryInt(t, "SELECT count(*) FROM machines WHERE id LIKE 'fm100d%'")
	if n := ce.queryInt(t, "SELECT count(DISTINCT network_config->>'loopback_ip') FROM machines WHERE id LIKE 'fm100d%'"); n != dpus {
		t.Errorf("%d distinct loopbacks for %d DPUs", n, dpus)
	}
	if n := ce.queryInt(t, "SELECT count(DISTINCT asn) FROM machines WHERE id LIKE 'fm100d%'"); n != dpus {
		t.Errorf("%d distinct ASNs for %d DPUs", n, dpus)
	}
	if n := ce.queryInt(t, "SELECT count(*) FROM machine_interfaces WHERE machine_id LIKE 'fm100p%' AND primary_interface"); n != 8 {
		t.Errorf("%d primary host interfaces, want 8", n)
	}
	if n := ce.queryInt(t, "SELECT count(*) FROM machine_boot_interfaces"); n != 8 {
		t.Errorf("%d desired boot interfaces, want 8", n)
	}
	// create_hosts passes the report's selection: the source is recorded.
	if n := ce.queryInt(t, "SELECT count(*) FROM machine_boot_interfaces WHERE selection_source::text = 'legacy_unknown'"); n != 0 {
		t.Errorf("%d boot interfaces without a selection source", n)
	}

	// Run 3: nothing new.
	before := ce.tableCounts(t)
	metrics = NewMetrics()
	ce.creator.NewCreationRun(ce.hosts, ce.index, nil).CreateHosts(ctx, metrics)
	if after := ce.tableCounts(t); metrics.CreatedMachines != 0 || !reflect.DeepEqual(before, after) {
		t.Errorf("run 3 created %d: %v -> %v", metrics.CreatedMachines, before, after)
	}
	if got := outcomes(); got[OutcomeSkippedExisting] != 8 || got[OutcomeSkippedUnexpected] != 1 || len(got) != 2 {
		t.Errorf("run 3 outcomes %v", got)
	}

	// Run 4: hosts whose BMCs are all ingested are not attempted at all.
	ingested := map[netip.Addr]struct{}{}
	for i := range ce.hosts {
		for _, ip := range hostBmcIPs(&ce.hosts[i].ExploredHost) {
			ingested[ip] = struct{}{}
		}
	}
	ce.creator.NewCreationRun(ce.hosts, ce.index, ingested).CreateHosts(ctx, NewMetrics())
	if got := outcomes(); len(got) != 0 {
		t.Errorf("run 4 outcomes %v", got)
	}
}

// A zero cap dispatches nothing; the pass interval hands control back between
// hosts.
func TestCreateHostsBudgetAndPassInterval(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	ce.creator.Config.MachinesCreatedPerRun = 0
	metrics := NewMetrics()
	if progress := ce.creator.NewCreationRun(ce.hosts, ce.index, nil).CreateHosts(ctx, metrics); progress != CreationDone || metrics.CreatedMachines != 0 {
		t.Errorf("zero cap: progress %v created %d", progress, metrics.CreatedMachines)
	}
	if n := ce.queryInt(t, "SELECT count(*) FROM machines"); n != 0 {
		t.Errorf("zero cap: %d machines", n)
	}

	ce.creator.Config.MachinesCreatedPerRun = 100
	ce.creator.Config.SwitchAndPowerShelfPassInterval = time.Nanosecond
	run := ce.creator.NewCreationRun(ce.hosts, ce.index, nil)
	passes := 0
	for run.CreateHosts(ctx, metrics) == CreationPassDue {
		passes++
		if passes > 20 {
			t.Fatal("create_hosts never finished")
		}
	}
	if passes != 8 || metrics.CreatedMachines != 9 {
		t.Errorf("%d passes, %d created; want 8 and 9", passes, metrics.CreatedMachines)
	}

	for name, c := range map[string][3]int{"one": {1, 16, 1}, "zero": {0, 16, 1}, "ceiling": {32, 16, 15}, "one permit": {4, 1, 1}} {
		if got := creationConcurrency(uint64(c[0]), c[1]); got != c[2] {
			t.Errorf("creation_concurrency %s = %d, want %d", name, got, c[2])
		}
	}
}

// A failure inside the creation transaction leaves nothing behind.
func TestCreateManagedHostFailureLeavesNothing(t *testing.T) {
	ce := newCreatorEnv(t)
	ctx := context.Background()
	ce.seedExpectedRack(t, "rack-a", "profile-a")
	h := ce.host(t, "10.0.0.20")
	expected := ce.index.machines[addr("10.0.0.20")]
	before := ce.tableCounts(t)
	unchanged := func(name string) {
		t.Helper()
		if after := ce.tableCounts(t); !reflect.DeepEqual(before, after) {
			t.Errorf("%s left rows behind: %v -> %v", name, before, after)
		}
		if len(ce.reconciler.hosts) != 0 {
			t.Errorf("%s: after-commit repair ran for %v", name, ce.reconciler.hosts)
		}
	}

	// The rack profile check is the last step before commit: by then the
	// machines, interfaces, pool allocations, state and rack are written.
	ce.creator.MachineInfo = failingProfiles{}
	created, err := ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected)
	var invalid *InvalidArgumentError
	if created || !errors.As(err, &invalid) || !strings.Contains(err.Error(), "rack profile profile-a is not configured for RMS slot and tray lookup for host machine fm100p") {
		t.Fatalf("unconfigured profile: %v, %v", created, err)
	}
	unchanged("unconfigured rack profile")

	ce.creator.RackProfiles = map[string]struct{}{"profile-a": {}}
	ce.creator.MachineInfo = failingProfiles{err: errors.New("profile-a has no slots")}
	if created, err = ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected); created || err == nil || !strings.Contains(err.Error(), "profile-a has no slots") {
		t.Fatalf("invalid profile: %v, %v", created, err)
	}
	unchanged("invalid rack profile")
	ce.creator.MachineInfo = nil

	// The transaction is abandoned at machine_creation_timeout.
	ce.creator.Config.MachineCreationTimeout = time.Nanosecond
	if created, err = ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected); created || err == nil ||
		!strings.Contains(err.Error(), "managed host creation transaction exceeded machine_creation_timeout and was abandoned") {
		t.Fatalf("timeout: %v, %v", created, err)
	}
	unchanged("timeout")
	ce.creator.Config.MachineCreationTimeout = time.Minute

	// A declared loopback whose DPU MAC discovery cannot resolve defers
	// creation before the transaction.
	if _, err := ce.pool.ExecContext(ctx, `INSERT INTO expected_machines (serial_number, bmc_mac_address, bmc_username, bmc_password) VALUES ('SN20', $1, 'u', 'p')`, expected.BmcMacAddress.HW()); err != nil {
		t.Fatal(err)
	}
	if _, err := ce.pool.ExecContext(ctx, `INSERT INTO expected_dpu_loopback_reservations (host_bmc_mac_address, dpu_oob_net0_mac_address, loopback_ipv4) VALUES ($1, '02:00:00:00:ff:ff', '10.2.0.9')`, expected.BmcMacAddress.HW()); err != nil {
		t.Fatal(err)
	}
	if created, err = ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected); created || err == nil ||
		!strings.Contains(err.Error(), "cannot resolve DPU loopback MAC 02:00:00:00:FF:FF unambiguously from discovery (0 matching DPUs") {
		t.Fatalf("unresolvable reservation: %v, %v", created, err)
	}
	unchanged("unresolvable reservation")

	// With the declaration naming the DPU's OOB MAC, the DPU gets the
	// declared loopback.
	oob := dpuOobMacAddress(h.ExploredHost.Dpus[0].Report)
	if _, err := ce.pool.ExecContext(ctx, `UPDATE expected_dpu_loopback_reservations SET dpu_oob_net0_mac_address = $1`, oob.HW()); err != nil {
		t.Fatal(err)
	}
	// 10.2.0.9 is in the pool's auto-assign range; Core only hands out a
	// requested value from an explicit (non auto-assign) range.
	if created, err = ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected); created || err == nil ||
		!strings.Contains(err.Error(), "resource-pool `lo-ip` has no explicit allocation range") {
		t.Fatalf("declared loopback outside an explicit range: %v, %v", created, err)
	}
	unchanged("declared loopback outside an explicit range")
	if err := resourcepool.Populate(ctx, ce.pool, resourcepool.PoolLoopbackIP, "ipv4", []string{"10.2.1.9"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ce.pool.ExecContext(ctx, `UPDATE expected_dpu_loopback_reservations SET loopback_ipv4 = '10.2.1.9'`); err != nil {
		t.Fatal(err)
	}
	if created, err = ce.creator.CreateManagedHost(ctx, &h.ExploredHost, h.Report, expected); err != nil || !created {
		t.Fatalf("create with a declared loopback: %v, %v", created, err)
	}
	dpuID, _ := h.ExploredHost.Dpus[0].MachineIDIfValidReport()
	if got := ce.queryString(t, "SELECT network_config->>'loopback_ip' FROM machines WHERE id = $1", dpuID.String()); got != "10.2.1.9" {
		t.Errorf("declared loopback: DPU has %q", got)
	}
	if owner := ce.queryString(t, "SELECT state->>'owner' FROM resource_pool WHERE name = 'lo-ip' AND value = '10.2.1.9'"); owner != dpuID.String() {
		t.Errorf("declared loopback owner = %q", owner)
	}
}

// Step 4: a host with no DPUs (create_zero_dpu_host).
func TestCreateZeroDpuHost(t *testing.T) {
	const nic = "02:00:00:00:00:0f"
	zeroHost := func(ce *creatorEnv) (*explorermodel.ExploredManagedHost, *explorermodel.EndpointExplorationReport, *ExpectedMachine) {
		ep := ce.site.hosts[addr("10.0.0.15")]
		expected := ce.index.machines[addr("10.0.0.15")]
		expected.DpuPolicy = PolicyNic
		return &explorermodel.ExploredManagedHost{HostBmcIP: ep.Address}, ep.Report, expected
	}
	const wantState = `{"state": "configureastra", "configure_astra_state": {"state": "enablenics"}}`

	t.Run("NIC not leased yet", func(t *testing.T) {
		ce := newCreatorEnv(t)
		ctx := context.Background()
		host, report, expected := zeroHost(ce)
		created, err := ce.creator.CreateManagedHost(ctx, host, report, expected)
		if err != nil || !created {
			t.Fatalf("create = %v, %v", created, err)
		}
		hostID := ce.queryString(t, "SELECT id FROM machines")
		if n := ce.queryInt(t, "SELECT count(*) FROM machines"); n != 1 || !strings.HasPrefix(hostID, "fm100p") || hostID != report.MachineID.String() {
			t.Fatalf("%d machines, host %q, report id %v", n, hostID, report.MachineID)
		}
		if got := ce.queryString(t, "SELECT controller_state::text FROM machines"); got != wantState {
			t.Errorf("controller_state = %s", got)
		}
		if got := ce.queryString(t, "SELECT string_agg(state->>'state', ',' ORDER BY id) FROM machine_state_history"); got != "created,configureastra" {
			t.Errorf("history = %s", got)
		}
		if got := ce.queryString(t, "SELECT dpf::text || ' ' || rack_id FROM machines"); got != `{"enabled": true, "used_for_ingestion": false} rack-a` {
			t.Errorf("host row = %s", got)
		}
		if got := ce.queryString(t, "SELECT machine_id FROM machine_interfaces WHERE mac_address = $1", ce.site.bmcMacs[addr("10.0.0.15")].HW()); got != hostID {
			t.Errorf("BMC interface owner = %q", got)
		}
		if got := ce.queryString(t, "SELECT topology->'bmc_info'->>'ip' FROM machine_topologies WHERE machine_id = $1", hostID); got != "10.0.0.15" {
			t.Errorf("topology bmc ip = %q", got)
		}
		// The host NIC is a HostInband prediction carrying its Redfish id.
		if got := ce.queryString(t, "SELECT string_agg(machine_id || ' ' || mac_address::text || ' ' || expected_network_segment_type::text || ' ' || boot_interface_id || ' ' || primary_interface::text, ';') FROM predicted_machine_interfaces"); got != hostID+" "+nic+" host_inband DA000000 false" {
			t.Errorf("predictions = %q", got)
		}
		if got := ce.queryString(t, "SELECT desired_mac_address::text || ' ' || desired_interface_id || ' ' || selection_source::text FROM machine_boot_interfaces WHERE machine_id = $1", hostID); got != nic+" DA000000 legacy_unknown" {
			t.Errorf("desired boot interface = %q", got)
		}
		if n := ce.queryInt(t, "SELECT count(*) FROM resource_pool WHERE state->>'owner_type' = 'machine'"); n != 0 {
			t.Errorf("%d pool values allocated to machines", n)
		}

		before := ce.tableCounts(t)
		if created, err = ce.creator.CreateManagedHost(ctx, host, report, expected); err != nil || created {
			t.Fatalf("second create = %v, %v", created, err)
		}
		if after := ce.tableCounts(t); !reflect.DeepEqual(before, after) {
			t.Errorf("second create changed rows: %v -> %v", before, after)
		}
	})

	t.Run("declared primary NIC already leased", func(t *testing.T) {
		ce := newCreatorEnv(t)
		ctx := context.Background()
		host, report, expected := zeroHost(ce)
		mac := mustMAC(t, nic)
		if _, err := ce.core.DiscoverDhcp(ctx, dhcpDiscovery(mac, "10.1.0.1")); err != nil {
			t.Fatal(err)
		}
		expected.Interfaces = []ExpectedInterface{{MacAddress: &mac, IsHost: true, Primary: ptr(true)}}
		created, err := ce.creator.CreateManagedHost(ctx, host, report, expected)
		if err != nil || !created {
			t.Fatalf("create = %v, %v", created, err)
		}
		hostID := ce.queryString(t, "SELECT id FROM machines")
		// The leased interface is adopted as the host's primary; no prediction.
		if got := ce.queryString(t, "SELECT machine_id || ' ' || primary_interface::text || ' ' || association_type::text FROM machine_interfaces WHERE mac_address = $1", mac.HW()); got != hostID+" true Machine" {
			t.Errorf("leased NIC = %q", got)
		}
		if n := ce.queryInt(t, "SELECT count(*) FROM predicted_machine_interfaces"); n != 0 {
			t.Errorf("%d predictions", n)
		}
		if got := ce.queryString(t, "SELECT desired_mac_address::text || ' ' || coalesce(desired_interface_id, 'none') || ' ' || selection_source::text FROM machine_boot_interfaces WHERE machine_id = $1", hostID); got != nic+" none expected_machine" {
			t.Errorf("desired boot interface = %q", got)
		}
		if created, err = ce.creator.CreateManagedHost(ctx, host, report, expected); err != nil || created {
			t.Fatalf("second create = %v, %v", created, err)
		}
	})
}
