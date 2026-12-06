package siteexplorer

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func mac(t *testing.T, s string) nettype.MAC {
	t.Helper()
	m, err := nettype.ParseMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// fakeExplorer is the EndpointExplorer seam (Rust's tests use a mock
// `EndpointExplorer` the same way): each address answers with its handler.
type fakeExplorer struct {
	mu       sync.Mutex
	handlers map[netip.Addr]func(req bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError)
	calls    []netip.Addr
}

func (f *fakeExplorer) LoadSiteWideBmcPassword(context.Context) (bmcexplorer.SiteWideBmcPassword, *explorermodel.EndpointExplorationError) {
	return bmcexplorer.SiteWideBmcPassword{Version: 1, Password: "sitewide"}, nil
}

func (f *fakeExplorer) ExploreEndpoint(_ context.Context, req bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
	f.mu.Lock()
	f.calls = append(f.calls, req.BMCAddress.Addr())
	handler := f.handlers[req.BMCAddress.Addr()]
	f.mu.Unlock()
	if handler == nil {
		return nil, explorermodel.ErrConnectionRefused("no handler")
	}
	return handler(req)
}

func (f *fakeExplorer) takeCalls() map[netip.Addr]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[netip.Addr]int{}
	for _, a := range f.calls {
		out[a]++
	}
	f.calls = nil
	return out
}

type bmcCall struct {
	op     string
	addr   netip.Addr
	mac    nettype.MAC
	action ResetType
}

// fakeBmc is the BmcClient seam: it records the actions and answers power
// state reads from powerStates.
type fakeBmc struct {
	mu          sync.Mutex
	powerStates map[netip.Addr]explorermodel.PowerState
	calls       []bmcCall
}

func (f *fakeBmc) record(op string, target netip.AddrPort, iface *MachineInterface, action ResetType) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := bmcCall{op: op, addr: target.Addr(), action: action}
	if iface != nil {
		c.mac = iface.MacAddress
	}
	f.calls = append(f.calls, c)
}

func (f *fakeBmc) ops(addr netip.Addr) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c.addr == addr {
			out = append(out, c.op+string(c.action))
		}
	}
	return out
}

func (f *fakeBmc) HaveCredentials(context.Context, *MachineInterface) bool { return true }
func (f *fakeBmc) RedfishResetBmc(_ context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError {
	f.record("redfish_reset_bmc", target, iface, "")
	return nil
}
func (f *fakeBmc) IpmitoolResetBmc(_ context.Context, target netip.AddrPort, iface *MachineInterface) *explorermodel.EndpointExplorationError {
	f.record("ipmitool_reset_bmc", target, iface, "")
	return nil
}
func (f *fakeBmc) RedfishGetPowerState(_ context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport) (*explorermodel.PowerState, *explorermodel.EndpointExplorationError) {
	f.record("get_power_state", target, iface, "")
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.powerStates[target.Addr()]
	if !ok {
		return nil, explorermodel.ErrConnectionRefused("no power state")
	}
	return &state, nil
}
func (f *fakeBmc) RedfishPowerControl(_ context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport, action ResetType) *explorermodel.EndpointExplorationError {
	f.record("power_control:", target, iface, action)
	return nil
}
func (f *fakeBmc) IsViking(context.Context, netip.AddrPort, *MachineInterface) (bool, *explorermodel.EndpointExplorationError) {
	return false, nil
}
func (f *fakeBmc) ClearNvram(_ context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError {
	f.record("clear_nvram", target, iface, "")
	return nil
}
func (f *fakeBmc) MachineSetup(_ context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError {
	f.record("machine_setup", target, iface, "")
	return nil
}

func hostReport(power explorermodel.PowerState) *explorermodel.EndpointExplorationReport {
	return &explorermodel.EndpointExplorationReport{
		EndpointType: explorermodel.EndpointTypeBmc,
		Systems:      []explorermodel.ComputerSystem{{ID: "System.Embedded.1", PowerState: power}},
	}
}

func dpuReport(mode *explorermodel.BlueFieldOperatingMode) *explorermodel.EndpointExplorationReport {
	return &explorermodel.EndpointExplorationReport{
		EndpointType: explorermodel.EndpointTypeBmc,
		Systems: []explorermodel.ComputerSystem{{
			ID:         "Bluefield",
			PowerState: explorermodel.PowerStateOn,
			Attributes: explorermodel.ComputerSystemAttributes{NicMode: mode},
		}},
	}
}

func TestAllocate(t *testing.T) {
	cases := []struct {
		name       string
		budget     int
		candidates tierCounts
		want       tierCounts
	}{
		{"shares 70/20/10", 10, tierCounts{100, 100, 100}, tierCounts{7, 2, 1}},
		{"rounding remainder goes to unexplored", 3, tierCounts{100, 100, 100}, tierCounts{3, 0, 0}},
		{"unused unexplored share passes to refresh waits first", 10, tierCounts{0, 100, 100}, tierCounts{0, 9, 1}},
		{"spare reaches routine last", 10, tierCounts{0, 1, 100}, tierCounts{0, 1, 9}},
		{"budget above the candidates takes all", 50, tierCounts{3, 2, 1}, tierCounts{3, 2, 1}},
		{"zero budget", 0, tierCounts{3, 2, 1}, tierCounts{}},
	}
	for _, c := range cases {
		if got := allocate(c.budget, c.candidates); got != c.want {
			t.Errorf("%s: allocate(%d, %+v) = %+v, want %+v", c.name, c.budget, c.candidates, got, c.want)
		}
	}
}

func TestExplorationConcurrencyIsAtLeastOne(t *testing.T) {
	if got := explorationConcurrency(0); got != 1 {
		t.Fatalf("explorationConcurrency(0) = %d", got)
	}
	if got := explorationConcurrency(7); got != 7 {
		t.Fatalf("explorationConcurrency(7) = %d", got)
	}
}

func TestPlanExplorationsTiersAndBudget(t *testing.T) {
	expectedMac := mac(t, "02:00:00:00:00:01")
	otherMac := mac(t, "02:00:00:00:00:02")
	at := func(nr uint64, micros int64) configversion.ConfigVersion { return configversion.FromParts(nr, micros) }
	bmc := explorermodel.EndpointExplorationReport{EndpointType: explorermodel.EndpointTypeBmc}
	timedOut := bmc
	timedOut.LastExplorationError = explorermodel.ErrConnectionTimeout("timeout", 1)
	exhausted := bmc
	exhausted.LastExplorationError = explorermodel.ErrConnectionTimeout("timeout", 3)

	mk := func(addr string, m nettype.MAC, ep explorermodel.ExploredEndpoint) candidate {
		ep.Address = ip(addr)
		return candidate{address: ep.Address, iface: &MachineInterface{MacAddress: m}, endpoint: &ep}
	}
	candidates := []candidate{
		// Priority is not budgeted and is ordered by address.
		mk("10.0.0.9", otherMac, explorermodel.ExploredEndpoint{Report: bmc, ReportVersion: at(5, 50), ExplorationRequested: true}),
		mk("10.0.0.2", otherMac, explorermodel.ExploredEndpoint{Report: bmc, ReportVersion: at(5, 60), ExplorationRequested: true}),
		// Refresh waits: an expected endpoint never explored, and a
		// transient timeout. Oldest report first.
		mk("10.0.0.3", expectedMac, explorermodel.ExploredEndpoint{ReportVersion: at(1, 30)}),
		mk("10.0.0.4", otherMac, explorermodel.ExploredEndpoint{Report: timedOut, ReportVersion: at(4, 20)}),
		// Routine: a timeout past the threshold, an unexpected never
		// explored endpoint, and plain refreshes.
		mk("10.0.0.5", otherMac, explorermodel.ExploredEndpoint{Report: exhausted, ReportVersion: at(4, 40)}),
		mk("10.0.0.6", otherMac, explorermodel.ExploredEndpoint{ReportVersion: at(1, 10)}),
		mk("10.0.0.7", otherMac, explorermodel.ExploredEndpoint{Report: bmc, ReportVersion: at(2, 10)}),
	}
	created := time.Unix(1000, 0)
	unexplored := []UnexploredEndpoint{
		{Address: ip("10.0.1.3"), Interface: &MachineInterface{Created: created.Add(2 * time.Second)}},
		{Address: ip("10.0.1.2"), Interface: &MachineInterface{Created: created}},
		{Address: ip("10.0.1.1"), Interface: &MachineInterface{Created: created}},
	}

	plan := planExplorations(candidates, unexplored, 4, map[nettype.MAC]struct{}{expectedMac: {}}, 3)

	addrs := func(list []candidate) []string {
		out := []string{}
		for _, c := range list {
			out = append(out, c.address.String())
		}
		return out
	}
	if got := addrs(plan.priority); !reflect.DeepEqual(got, []string{"10.0.0.2", "10.0.0.9"}) {
		t.Errorf("priority = %v", got)
	}
	// Budget 4: quotas 2/0/0 plus the remainder 2 for unexplored, capped at
	// its 3 candidates; the spare slot goes to the oldest refresh wait.
	var gotUnexplored []string
	for _, u := range plan.unexplored {
		gotUnexplored = append(gotUnexplored, u.Address.String())
	}
	if !reflect.DeepEqual(gotUnexplored, []string{"10.0.1.1", "10.0.1.2", "10.0.1.3"}) {
		t.Errorf("unexplored = %v", gotUnexplored)
	}
	if got := addrs(plan.refreshWaits); !reflect.DeepEqual(got, []string{"10.0.0.4"}) {
		t.Errorf("refresh waits = %v", got)
	}
	if got := addrs(plan.routine); len(got) != 0 {
		t.Errorf("routine = %v", got)
	}
	want := map[string]int{
		"priority_update_candidates": 2, "unexplored_candidates": 3, "refresh_wait_candidates": 2,
		"routine_update_candidates": 3, "selected_priority_updates": 2, "selected_unexplored": 3,
		"selected_refresh_waits": 1, "selected_routine_updates": 0, "selected_total": 6,
	}
	for _, c := range plan.counts() {
		if want[c.kind] != c.count {
			t.Errorf("count %s = %d, want %d", c.kind, c.count, want[c.kind])
		}
	}

	// With room for everything, routine is ordered oldest report first,
	// ties by address.
	plan = planExplorations(candidates, unexplored, 100, map[nettype.MAC]struct{}{expectedMac: {}}, 3)
	if got := addrs(plan.routine); !reflect.DeepEqual(got, []string{"10.0.0.6", "10.0.0.7", "10.0.0.5"}) {
		t.Errorf("routine = %v", got)
	}
	if got := addrs(plan.refreshWaits); !reflect.DeepEqual(got, []string{"10.0.0.4", "10.0.0.3"}) {
		t.Errorf("refresh waits = %v", got)
	}
}

func TestRedfishScanFilters(t *testing.T) {
	hostBmc := mac(t, "02:00:00:00:01:01")
	dpuOs := mac(t, "02:00:00:00:01:02")
	plain := mac(t, "02:00:00:00:01:03")
	machineID := "fm100ht0000000000000000000000000000000000000000000000000001"
	expectedHostBmcMacs := map[nettype.MAC]struct{}{hostBmc: {}}
	nonRedfish := map[nettype.MAC]struct{}{dpuOs: {}}
	cases := []struct {
		name                 string
		iface                MachineInterface
		underlay, hostInband bool
	}{
		{"BMC row", MachineInterface{InterfaceType: InterfaceTypeBmc, MacAddress: plain, MachineID: &machineID}, true, true},
		{"anonymous data row", MachineInterface{InterfaceType: InterfaceTypeData, MacAddress: plain}, true, false},
		{"anonymous data row at an expected host BMC MAC", MachineInterface{InterfaceType: InterfaceTypeData, MacAddress: hostBmc}, true, true},
		{"owned data row", MachineInterface{InterfaceType: InterfaceTypeData, MacAddress: hostBmc, MachineID: &machineID}, false, false},
		{"declared DPU OS MAC", MachineInterface{InterfaceType: InterfaceTypeBmc, MacAddress: dpuOs}, false, true},
	}
	for _, c := range cases {
		if got := shouldScanUnderlayInterfaceForRedfish(&c.iface, nonRedfish); got != c.underlay {
			t.Errorf("%s: underlay scan = %v, want %v", c.name, got, c.underlay)
		}
		if got := shouldScanHostInbandInterfaceForRedfish(&c.iface, expectedHostBmcMacs); got != c.hostInband {
			t.Errorf("%s: host inband scan = %v, want %v", c.name, got, c.hostInband)
		}
	}
}

func TestVersionsEqual(t *testing.T) {
	cases := []struct {
		a, b      string
		equal, ok bool
	}{
		{"0.2.1.9", "0.2.1.9", true, true},
		{"0.2.1.8", "0.2.1.9", false, true},
		{"0.2.1.10", "0.2.1.9", false, true},
	}
	for _, c := range cases {
		equal, ok := versionsEqual(c.a, c.b)
		if equal != c.equal || ok != c.ok {
			t.Errorf("versionsEqual(%q, %q) = %v, %v; want %v, %v", c.a, c.b, equal, ok, c.equal, c.ok)
		}
	}
}

func TestHealthReportInAlertSinceAndNeedsUpdate(t *testing.T) {
	target := "10.0.0.1"
	alert := func() HealthProbeAlert {
		return HealthProbeAlert{ID: "BmcExplorationFailure", Target: &target, Message: "m",
			Classifications: []string{classificationPreventAllocations}}
	}
	empty := emptyHealthReport(siteExplorerSource)
	if siteExplorerHealthReportNeedsUpdate(nil, &empty) {
		t.Error("no previous report and no alerts must not write")
	}

	first := emptyHealthReport(siteExplorerSource)
	first.Alerts = []HealthProbeAlert{alert()}
	first.updateInAlertSince(nil)
	if first.Alerts[0].InAlertSince == nil {
		t.Fatal("a new alert gets in_alert_since")
	}
	if !siteExplorerHealthReportNeedsUpdate(nil, &first) {
		t.Error("a first alert must be written")
	}

	// The same alert again keeps its timestamp and needs no write.
	again := emptyHealthReport(siteExplorerSource)
	again.Alerts = []HealthProbeAlert{alert()}
	again.updateInAlertSince(&first)
	if !again.Alerts[0].InAlertSince.Equal(*first.Alerts[0].InAlertSince) {
		t.Error("an unchanged alert keeps in_alert_since")
	}
	if siteExplorerHealthReportNeedsUpdate(&first, &again) {
		t.Error("an unchanged report must not be rewritten")
	}

	// A changed message is a write; a cleared report is a write.
	changed := again
	changed.Alerts = []HealthProbeAlert{again.Alerts[0]}
	changed.Alerts[0].Message = "other"
	if !siteExplorerHealthReportNeedsUpdate(&first, &changed) {
		t.Error("a changed alert must be written")
	}
	if !siteExplorerHealthReportNeedsUpdate(&first, &empty) {
		t.Error("clearing the alerts must be written")
	}

	// The JSON form round-trips.
	encoded, err := first.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var decoded HealthReport
	if err := decoded.UnmarshalJSON(encoded); err != nil {
		t.Fatal(err)
	}
	if !healthReportsEqualIgnoringObservedAt(&first, &decoded) {
		t.Errorf("round trip changed the report: %s", encoded)
	}
}

func TestHealthReportMergeKeepsAliasFailure(t *testing.T) {
	failing, healthy := "10.0.0.1", "10.0.0.2"
	a := emptyHealthReport(siteExplorerSource)
	a.Alerts = []HealthProbeAlert{{ID: "BmcExplorationFailure", Target: &failing, Message: "m"}}
	b := emptyHealthReport(siteExplorerSource)
	b.Alerts = []HealthProbeAlert{{ID: "PoweredOff", Target: &healthy, Message: "off"}}
	a.merge(&b)
	ids := map[string]string{}
	for _, alert := range a.Alerts {
		ids[alert.ID] = *alert.Target
	}
	if !reflect.DeepEqual(ids, map[string]string{"BmcExplorationFailure": failing, "PoweredOff": healthy}) {
		t.Fatalf("merged alerts = %v", ids)
	}
}

func TestMergeHostExpectations(t *testing.T) {
	e, u, n := explorermodel.MachineExpectationExpected, explorermodel.MachineExpectationUnexpected, explorermodel.MachineExpectationNotApplicable
	cases := []struct {
		previous, observed, want explorermodel.MachineExpectation
	}{
		{u, e, e}, {e, u, e}, {n, u, u}, {u, n, u}, {n, n, n},
	}
	for _, c := range cases {
		if got := mergeHostExpectations(c.previous, c.observed); got != c.want {
			t.Errorf("mergeHostExpectations(%v, %v) = %v, want %v", c.previous, c.observed, got, c.want)
		}
	}
}

func TestCanIngestDpuEndpoint(t *testing.T) {
	s := &SiteExplorer{config: DefaultConfig()}
	nic, dpu := explorermodel.BlueFieldModeNic, explorermodel.BlueFieldModeDpu
	cases := []struct {
		name     string
		report   *explorermodel.EndpointExplorationReport
		ingested bool
		want     bool
		blocker  PairingBlockerReason
	}{
		{"already ingested", dpuReport(nil), true, true, ""},
		{"NIC mode skips the pf0 check", dpuReport(&nic), false, true, ""},
		{"DPU mode without a pf0 MAC", dpuReport(&dpu), false, false, BlockerDpuPf0MacMissing},
		{"no mode and no pairing serial", dpuReport(nil), false, false, BlockerDpuNicModeUnknown},
	}
	for _, c := range cases {
		metrics := NewMetrics()
		ep := &explorermodel.ExploredEndpoint{Address: ip("10.0.2.1"), Report: *c.report}
		ingested := map[netip.Addr]struct{}{}
		if c.ingested {
			ingested[ep.Address] = struct{}{}
		}
		if got := s.canIngestDpuEndpoint(metrics, ep, ingested); got != c.want {
			t.Errorf("%s: canIngestDpuEndpoint = %v, want %v", c.name, got, c.want)
		}
		wantBlockers := map[string]int{}
		if c.blocker != "" {
			wantBlockers[string(c.blocker)] = 1
		}
		if !reflect.DeepEqual(metrics.HostDpuPairingBlockers, wantBlockers) {
			t.Errorf("%s: blockers = %v, want %v", c.name, metrics.HostDpuPairingBlockers, wantBlockers)
		}
	}

	// No mode but a pairing serial continues to the pf0 check, which fails.
	withSerial := dpuReport(nil)
	withSerial.Systems[0].SerialNumber = explorermodel.Ptr("MT1234")
	metrics := NewMetrics()
	ep := &explorermodel.ExploredEndpoint{Address: ip("10.0.2.2"), Report: *withSerial}
	if s.canIngestDpuEndpoint(metrics, ep, map[netip.Addr]struct{}{}) {
		t.Error("a DPU without a pf0 MAC must not be ingested")
	}
	if metrics.HostDpuPairingBlockers[string(BlockerDpuPf0MacMissing)] != 1 {
		t.Errorf("blockers = %v", metrics.HostDpuPairingBlockers)
	}
}

func TestCanIngestHostEndpoint(t *testing.T) {
	addr := ip("10.0.3.1")
	iface := &MachineInterface{MacAddress: mac(t, "02:00:00:00:03:01")}
	nvidia, lenovo := explorermodel.BMCVendorNvidia, explorermodel.BMCVendorLenovo
	on, off := explorermodel.PowerStateOn, explorermodel.PowerStateOff

	viking := func(cpld *string) *explorermodel.EndpointExplorationReport {
		r := hostReport(on)
		r.Vendor = &nvidia
		r.Systems[0].ID = "DGX"
		r.Managers = []explorermodel.Manager{{ID: "BMC"}}
		inventories := []explorermodel.Inventory{{ID: "Other"}}
		if cpld != nil {
			inventories = append(inventories, explorermodel.Inventory{ID: "CPLDMB_0", Version: cpld})
		}
		r.Service = []explorermodel.Service{{ID: "FirmwareInventory", Inventories: inventories}}
		return r
	}
	lenovoReport := func(infiniteBoot bool) *explorermodel.EndpointExplorationReport {
		r := hostReport(on)
		r.Vendor = &lenovo
		r.Systems[0].Attributes.IsInfiniteBootEnabled = &infiniteBoot
		return r
	}
	unauthorized := hostReport(on)
	unauthorized.LastExplorationError = explorermodel.ErrUnauthorized("denied", nil, nil)
	nvidiaNoManager := hostReport(on)
	nvidiaNoManager.Vendor = &nvidia

	type tc struct {
		name      string
		report    *explorermodel.EndpointExplorationReport
		endpoint  func(ep *explorermodel.ExploredEndpoint)
		ingested  bool
		refreshed bool
		noIface   bool
		live      *explorermodel.PowerState
		want      hostIngestDecision
		wantOps   []string
	}
	cases := []tc{
		{name: "already ingested ignores the report", report: hostReport(off), ingested: true, want: hostIngestDecision{ingest: true}},
		{name: "no system report", report: &explorermodel.EndpointExplorationReport{EndpointType: explorermodel.EndpointTypeBmc},
			refreshed: true, want: skipHost(BlockerHostSystemReportMissing)},
		{name: "pause ingestion", report: hostReport(on), refreshed: true,
			endpoint: func(ep *explorermodel.ExploredEndpoint) { ep.PauseIngestionAndPoweron = true }, want: skipHost("")},
		{name: "refreshed and on", report: hostReport(on), refreshed: true, want: hostIngestDecision{ingest: true}},
		{name: "refreshed and off powers on", report: hostReport(off), refreshed: true, want: skipHost(""),
			wantOps: []string{"power_control:On"}},
		{name: "refreshed and off with remediation paused", report: hostReport(off), refreshed: true,
			endpoint: func(ep *explorermodel.ExploredEndpoint) { ep.PauseRemediation = true }, want: skipHost("")},
		{name: "stale report, live read on", report: hostReport(off), live: &on, want: hostIngestDecision{ingest: true},
			wantOps: []string{"get_power_state"}},
		{name: "stale report, live read off powers on", report: hostReport(on), live: &off, want: skipHost(""),
			wantOps: []string{"get_power_state", "power_control:On"}},
		{name: "stale report, live read fails", report: hostReport(on), want: skipHost(""),
			wantOps: []string{"get_power_state"}},
		{name: "stale report after an unauthorized error skips the live read", report: unauthorized, live: &on, want: skipHost("")},
		{name: "stale report without an interface", report: hostReport(on), noIface: true, live: &on, want: skipHost("")},
		{name: "NVIDIA host without a manager", report: nvidiaNoManager, refreshed: true, want: skipHost("")},
		{name: "Viking with the expected CPLD", report: viking(explorermodel.Ptr("0.2.1.9")), refreshed: true,
			want: hostIngestDecision{ingest: true}},
		{name: "Viking with another CPLD", report: viking(explorermodel.Ptr("0.2.1.8")), refreshed: true,
			want: skipHost(BlockerVikingCpldVersionIssue)},
		{name: "Viking without the CPLD inventory", report: viking(nil), refreshed: true,
			want: skipHost(BlockerVikingCpldVersionIssue)},
		{name: "Lenovo with infinite boot", report: lenovoReport(true), refreshed: true, want: hostIngestDecision{ingest: true}},
		{name: "Lenovo without infinite boot is set up and restarted", report: lenovoReport(false), refreshed: true,
			want: skipHost(""), wantOps: []string{"machine_setup", "power_control:ForceRestart"}},
	}
	for _, c := range cases {
		bmc := &fakeBmc{powerStates: map[netip.Addr]explorermodel.PowerState{}}
		if c.live != nil {
			bmc.powerStates[addr] = *c.live
		}
		s := &SiteExplorer{config: DefaultConfig(), bmcClient: bmc}
		ep := &explorermodel.ExploredEndpoint{Address: addr, Report: *c.report}
		if c.endpoint != nil {
			c.endpoint(ep)
		}
		ingested, refreshed := map[netip.Addr]struct{}{}, map[netip.Addr]struct{}{}
		if c.ingested {
			ingested[addr] = struct{}{}
		}
		if c.refreshed {
			refreshed[addr] = struct{}{}
		}
		in := iface
		if c.noIface {
			in = nil
		}
		got, err := s.canIngestHostEndpoint(context.Background(), ep, ingested, in, refreshed)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: decision = %+v, want %+v", c.name, got, c.want)
		}
		if ops := bmc.ops(addr); !reflect.DeepEqual(ops, c.wantOps) {
			t.Errorf("%s: BMC calls = %v, want %v", c.name, ops, c.wantOps)
		}
	}

	// A Lenovo without infinite boot and without a machine interface is the
	// one error the gate returns.
	s := &SiteExplorer{config: DefaultConfig(), bmcClient: &fakeBmc{}}
	ep := &explorermodel.ExploredEndpoint{Address: addr, Report: *lenovoReport(false)}
	_, err := s.canIngestHostEndpoint(context.Background(), ep, map[netip.Addr]struct{}{}, nil, map[netip.Addr]struct{}{addr: {}})
	var siteErr *Error
	if !errors.As(err, &siteErr) || siteErr.Kind != KindNotFound {
		t.Fatalf("error = %v, want a not found error", err)
	}
}
