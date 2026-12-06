package siteexplorer

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// These tests run the loop against Core's migrated schema on a real Postgres
// server (NICO_GO_TEST_DATABASE_URL). The loop reads the whole site, so each
// test gets its own database.
func newDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_siteexplorer_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	return pool, u.String()
}

func exec(t *testing.T, pool *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := pool.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func seedSegment(t *testing.T, pool *sql.DB, name, segmentType string) string {
	t.Helper()
	var id string
	if err := pool.QueryRowContext(context.Background(),
		`INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, 'V1-T1', $2::network_segment_type_t) RETURNING id`,
		name, segmentType).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func testMachineID(tag string) string {
	return "fm100ht" + strings.Repeat("0", 52-len(tag)) + tag
}

func seedMachine(t *testing.T, pool *sql.DB, id string) {
	t.Helper()
	exec(t, pool, `INSERT INTO machines (id, dpf) VALUES ($1, '{}'::jsonb)`, id)
}

// seedInterface inserts a machine interface with one address. machineID nil
// is an anonymous interface, as DHCP leaves it before ingestion.
func seedInterface(t *testing.T, pool *sql.DB, segmentID string, m nettype.MAC, address netip.Addr, interfaceType string, machineID *string) {
	t.Helper()
	association := "None"
	if machineID != nil {
		association = "Machine"
	}
	var id string
	if err := pool.QueryRowContext(context.Background(), `INSERT INTO machine_interfaces
            (machine_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
        VALUES ($1, $2, $3, false, $4, $5, $6) RETURNING id`,
		machineID, segmentID, m.HW(), "h"+hex.EncodeToString(m[:]), association, interfaceType).Scan(&id); err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2)`, id, address)
}

func endpointAt(t *testing.T, pool *sql.DB, address netip.Addr) *explorermodel.ExploredEndpoint {
	t.Helper()
	all, err := exploredb.FindAll(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	for i := range all {
		if all[i].Address == address {
			return &all[i]
		}
	}
	return nil
}

func addrSet(addrs ...string) map[netip.Addr]struct{} {
	out := map[netip.Addr]struct{}{}
	for _, a := range addrs {
		out[ip(a)] = struct{}{}
	}
	return out
}

func keys[V any](m map[netip.Addr]V) []string {
	out := []string{}
	for a := range m {
		out = append(out, a.String())
	}
	sort.Strings(out)
	return out
}

// lockedOut is a WorkLocker for the tests that call the loop's steps without
// an iteration.
type noLock struct{}

func (noLock) TryAcquireLock(context.Context, string) (*worklock.WorkLock, error) {
	return nil, errors.New("not used")
}

func newExplorer(t *testing.T, pool *sql.DB, explorer *fakeExplorer, bmc *fakeBmc, locks WorkLocker, creator MachineCreator) *SiteExplorer {
	t.Helper()
	s, err := New(Options{
		DB:               pool,
		Config:           DefaultConfig(),
		EndpointExplorer: explorer,
		BmcClient:        bmc,
		FirmwareConfig:   NoFirmwareConfig{},
		WorkLocks:        locks,
		MachineCreator:   creator,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func answer(report *explorermodel.EndpointExplorationReport) func(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
	return func(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
		copied := *report
		return &copied, nil
	}
}

func refuse(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
	return nil, explorermodel.ErrConnectionRefused("refused")
}

func TestUpdateExploredEndpointsPersistence(t *testing.T) {
	pool, _ := newDB(t)
	ctx := context.Background()
	underlay := seedSegment(t, pool, "underlay", "underlay")
	tenant := seedSegment(t, pool, "tenant", "tenant")

	good, failing, suppressed, stale, offUnderlay := ip("10.0.0.11"), ip("10.0.0.12"), ip("10.0.0.13"), ip("10.0.0.99"), ip("10.9.0.1")
	goodMac, failingMac, suppressedMac := mac(t, "02:00:00:00:00:11"), mac(t, "02:00:00:00:00:12"), mac(t, "02:00:00:00:00:13")
	seedInterface(t, pool, underlay, goodMac, good, InterfaceTypeData, nil)
	seedInterface(t, pool, underlay, failingMac, failing, InterfaceTypeData, nil)
	seedInterface(t, pool, underlay, suppressedMac, suppressed, InterfaceTypeData, nil)
	// A tenant segment is never a Redfish discovery network.
	seedInterface(t, pool, tenant, mac(t, "02:00:00:00:00:14"), offUnderlay, InterfaceTypeData, nil)
	exec(t, pool, `INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, 'site_explorer', 'test', 'decommissioning')`,
		suppressedMac.String())
	// An explored endpoint whose interface is gone is forgotten.
	if err := exploredb.Insert(ctx, pool, stale, hostReport(explorermodel.PowerStateOn), false); err != nil {
		t.Fatal(err)
	}

	explorer := &fakeExplorer{handlers: map[netip.Addr]func(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError){
		good:    answer(hostReport(explorermodel.PowerStateOn)),
		failing: refuse,
	}}
	s := newExplorer(t, pool, explorer, &fakeBmc{}, noLock{}, nil)

	run := func() (*Metrics, *exploredThisRun) {
		t.Helper()
		runCtx, err := s.acknowledgeSiteExplorerSuppressions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		metrics := NewMetrics()
		_, explored, err := s.updateExploredEndpoints(ctx, metrics, runCtx, bmcexplorer.SiteWideBmcPassword{})
		if err != nil {
			t.Fatal(err)
		}
		return metrics, explored
	}

	// First pass: both unexplored endpoints are probed and inserted.
	metrics, explored := run()
	if got := explorer.takeCalls(); !reflect.DeepEqual(got, map[netip.Addr]int{good: 1, failing: 1}) {
		t.Fatalf("probed %v", got)
	}
	if got := keys(explored.endpoints); !reflect.DeepEqual(got, []string{"10.0.0.11", "10.0.0.12"}) {
		t.Errorf("explored this run = %v", got)
	}
	if got := keys(explored.refreshed); !reflect.DeepEqual(got, []string{"10.0.0.11"}) {
		t.Errorf("refreshed this run = %v", got)
	}
	if metrics.EndpointExplorations != 2 || metrics.EndpointExplorationsSuccess != 1 ||
		metrics.EndpointExplorationsFailuresByType["connection_refused"] != 1 {
		t.Errorf("metrics: %d explorations, %d successes, failures %v",
			metrics.EndpointExplorations, metrics.EndpointExplorationsSuccess, metrics.EndpointExplorationsFailuresByType)
	}
	for kind, want := range map[string]int{"stale_delete_candidates": 1, "scannable_interfaces": 3,
		"insert_endpoint_attempts": 2, "selected_unexplored": 2, "explored_endpoints_loaded": 1} {
		if metrics.UpdateExploredEndpointsCounts[kind] != want {
			t.Errorf("count %s = %d, want %d", kind, metrics.UpdateExploredEndpointsCounts[kind], want)
		}
	}
	goodRow := endpointAt(t, pool, good)
	if goodRow == nil || goodRow.ReportVersion.VersionNr() != 1 || goodRow.Report.EndpointType != explorermodel.EndpointTypeBmc ||
		goodRow.Report.LastExplorationError != nil || goodRow.Report.LastExplorationLatency == nil ||
		goodRow.PreingestionState.State != explorermodel.PreingestionInitial {
		t.Fatalf("explored row: %+v", goodRow)
	}
	failingRow := endpointAt(t, pool, failing)
	if failingRow == nil || failingRow.Report.EndpointType != explorermodel.EndpointTypeUnknown ||
		failingRow.Report.LastExplorationError == nil ||
		failingRow.Report.LastExplorationError.Type != explorermodel.ErrTypeConnectionRefused {
		t.Fatalf("failed row: %+v", failingRow)
	}
	for _, gone := range []netip.Addr{stale, suppressed, offUnderlay} {
		if row := endpointAt(t, pool, gone); row != nil {
			t.Errorf("%s must have no explored endpoint, has %+v", gone, row)
		}
	}
	var acknowledged bool
	if err := pool.QueryRowContext(ctx, `SELECT acknowledged_at IS NOT NULL FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr`,
		suppressedMac.String()).Scan(&acknowledged); err != nil || !acknowledged {
		t.Errorf("suppression acknowledged = %v, %v", acknowledged, err)
	}

	// Second pass: a new report replaces the old one under its version, and
	// a failure after a report keeps the report and records the error.
	changed := hostReport(explorermodel.PowerStateOff)
	changed.HardwareClass = explorermodel.Ptr("second")
	explorer.handlers[good] = answer(changed)
	explorer.handlers[failing] = answer(hostReport(explorermodel.PowerStateOn))
	run()
	explorer.handlers[failing] = refuse
	_, explored = run()
	explorer.takeCalls()
	goodRow = endpointAt(t, pool, good)
	if goodRow.ReportVersion.VersionNr() != 3 || goodRow.Report.HardwareClass == nil || *goodRow.Report.HardwareClass != "second" {
		t.Fatalf("updated row: version %d, class %v", goodRow.ReportVersion.VersionNr(), goodRow.Report.HardwareClass)
	}
	failingRow = endpointAt(t, pool, failing)
	if failingRow.Report.EndpointType != explorermodel.EndpointTypeBmc || len(failingRow.Report.Systems) != 1 ||
		failingRow.Report.LastExplorationError == nil ||
		failingRow.Report.LastExplorationError.Type != explorermodel.ErrTypeConnectionRefused {
		t.Fatalf("row after a failed refresh: %+v", failingRow.Report)
	}
	if got := keys(explored.refreshed); !reflect.DeepEqual(got, []string{"10.0.0.11"}) {
		t.Errorf("refreshed this run = %v", got)
	}

	// Third pass: the row changes while its probe is in flight. The stale
	// report loses the version compare-and-swap, the other writer's report
	// stays, and the endpoint does not count as refreshed.
	concurrent := hostReport(explorermodel.PowerStateOn)
	concurrent.HardwareClass = explorermodel.Ptr("concurrent")
	explorer.handlers[good] = func(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
		applied, err := exploredb.TryUpdate(ctx, pool, good, goodRow.ReportVersion, concurrent, false)
		if err != nil || !applied {
			t.Errorf("concurrent update: applied %v, %v", applied, err)
		}
		loser := hostReport(explorermodel.PowerStateOn)
		loser.HardwareClass = explorermodel.Ptr("loser")
		return loser, nil
	}
	explorer.handlers[failing] = answer(hostReport(explorermodel.PowerStateOn))
	metrics, explored = run()
	goodRow = endpointAt(t, pool, good)
	if goodRow.ReportVersion.VersionNr() != 4 || *goodRow.Report.HardwareClass != "concurrent" {
		t.Fatalf("row after a lost compare-and-swap: version %d, class %s", goodRow.ReportVersion.VersionNr(), *goodRow.Report.HardwareClass)
	}
	if got := keys(explored.refreshed); !reflect.DeepEqual(got, []string{"10.0.0.12"}) {
		t.Errorf("refreshed this run = %v", got)
	}
	if got := keys(explored.endpoints); !reflect.DeepEqual(got, []string{"10.0.0.11", "10.0.0.12"}) {
		t.Errorf("explored this run = %v", got)
	}
	if metrics.UpdateExploredEndpointsCounts["endpoint_report_update_attempts"] != 2 {
		t.Errorf("report update attempts = %d", metrics.UpdateExploredEndpointsCounts["endpoint_report_update_attempts"])
	}
	// The recovered endpoint's error is cleared by its accepted report.
	if failingRow = endpointAt(t, pool, failing); failingRow.Report.LastExplorationError != nil {
		t.Errorf("error after a successful refresh: %v", failingRow.Report.LastExplorationError)
	}
}

func TestIdentifyMachinesToIngest(t *testing.T) {
	pool, _ := newDB(t)
	ctx := context.Background()
	underlay := seedSegment(t, pool, "underlay", "underlay")
	on, off := explorermodel.PowerStateOn, explorermodel.PowerStateOff
	nic, dpuMode := explorermodel.BlueFieldModeNic, explorermodel.BlueFieldModeDpu

	type seed struct {
		addr       string
		mac        string
		report     *explorermodel.EndpointExplorationReport
		incomplete bool
		machine    string
	}
	seeds := []seed{
		{addr: "10.1.0.1", mac: "02:00:00:01:00:01", report: hostReport(on)},
		{addr: "10.1.0.2", mac: "02:00:00:01:00:02", report: hostReport(on), incomplete: true},
		{addr: "10.1.0.3", mac: "02:00:00:01:00:03", report: hostReport(on)},
		{addr: "10.1.0.4", mac: "02:00:00:01:00:04", report: hostReport(off), machine: testMachineID("4")},
		{addr: "10.1.0.5", mac: "02:00:00:01:00:05", report: hostReport(on)},
		{addr: "10.1.0.6", mac: "02:00:00:01:00:06", report: &explorermodel.EndpointExplorationReport{EndpointType: explorermodel.EndpointTypeBmc}},
		{addr: "10.1.0.7", mac: "02:00:00:01:00:07", report: dpuReport(&nic)},
		{addr: "10.1.0.8", mac: "02:00:00:01:00:08", report: dpuReport(&dpuMode)},
		{addr: "10.1.0.9", mac: "02:00:00:01:00:09", report: &explorermodel.EndpointExplorationReport{EndpointType: explorermodel.EndpointTypeUnknown}},
	}
	for _, sd := range seeds {
		var machineID *string
		interfaceType := InterfaceTypeData
		if sd.machine != "" {
			seedMachine(t, pool, sd.machine)
			machineID, interfaceType = &sd.machine, InterfaceTypeBmc
		}
		seedInterface(t, pool, underlay, mac(t, sd.mac), ip(sd.addr), interfaceType, machineID)
		if err := exploredb.Insert(ctx, pool, ip(sd.addr), sd.report, false); err != nil {
			t.Fatal(err)
		}
		if !sd.incomplete {
			if err := exploredb.SetPreingestionComplete(ctx, pool, ip(sd.addr)); err != nil {
				t.Fatal(err)
			}
		}
	}

	endpoints, err := exploredb.FindAll(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	interfaces, err := findAllMachineInterfaces(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	index := NewExploredEndpointIndex(endpoints, interfaces, nil, nil, nil)

	// 10.1.0.3 was not refreshed this run: its power state is read live.
	bmc := &fakeBmc{powerStates: map[netip.Addr]explorermodel.PowerState{ip("10.1.0.3"): off}}
	s := newExplorer(t, pool, &fakeExplorer{}, bmc, noLock{}, nil)
	runCtx := &runContext{
		suppressedBmcMacs:      map[nettype.MAC]struct{}{mac(t, "02:00:00:01:00:05"): {}},
		dpfProvisioningBmcMacs: map[nettype.MAC]struct{}{},
	}
	metrics := NewMetrics()
	refreshed := addrSet("10.1.0.1", "10.1.0.2", "10.1.0.5", "10.1.0.6")
	dpus, hosts, ingested, err := s.identifyMachinesToIngest(ctx, metrics, index, runCtx, refreshed)
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(hosts); !reflect.DeepEqual(got, []string{"10.1.0.1", "10.1.0.4"}) {
		t.Errorf("hosts to ingest = %v", got)
	}
	if got := keys(dpus); !reflect.DeepEqual(got, []string{"10.1.0.7"}) {
		t.Errorf("DPUs to ingest = %v", got)
	}
	if got := keys(ingested); !reflect.DeepEqual(got, []string{"10.1.0.4"}) {
		t.Errorf("already ingested = %v", got)
	}
	wantBlockers := map[string]int{string(BlockerHostSystemReportMissing): 1, string(BlockerDpuPf0MacMissing): 1}
	if !reflect.DeepEqual(metrics.HostDpuPairingBlockers, wantBlockers) {
		t.Errorf("blockers = %v, want %v", metrics.HostDpuPairingBlockers, wantBlockers)
	}
	// The live read and the power-on went to the host's own interface, and
	// no other host was touched.
	bmc.mu.Lock()
	calls := append([]bmcCall{}, bmc.calls...)
	bmc.mu.Unlock()
	want := []bmcCall{
		{op: "get_power_state", addr: ip("10.1.0.3"), mac: mac(t, "02:00:00:01:00:03")},
		{op: "power_control:", addr: ip("10.1.0.3"), mac: mac(t, "02:00:00:01:00:03"), action: ResetOn},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("BMC calls = %+v, want %+v", calls, want)
	}
}

type captureCreator struct {
	inputs []*MachineCreatorInput
}

func (c *captureCreator) IdentifyAndCreate(_ context.Context, in *MachineCreatorInput) ([]IdentifiedHost, error) {
	c.inputs = append(c.inputs, in)
	var out []IdentifiedHost
	for addr, ep := range in.ExploredHosts {
		if _, ingested := in.AlreadyIngestedBmcIPs[addr]; !ingested {
			out = append(out, IdentifiedHost{ExploredHost: explorermodel.ExploredManagedHost{HostBmcIP: addr}, Report: ep.Report})
		}
	}
	return out, nil
}

type storedAlert struct {
	ID              string   `json:"id"`
	Target          *string  `json:"target"`
	InAlertSince    *string  `json:"in_alert_since"`
	Message         string   `json:"message"`
	Classifications []string `json:"classifications"`
}

func storedAlerts(t *testing.T, pool *sql.DB, machineID string) map[string]storedAlert {
	t.Helper()
	var raw []byte
	if err := pool.QueryRowContext(context.Background(),
		`SELECT health_reports->'merges'->'site-explorer' FROM machines WHERE id = $1`, machineID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	out := map[string]storedAlert{}
	if raw == nil {
		return out
	}
	var report struct {
		Source string        `json:"source"`
		Alerts []storedAlert `json:"alerts"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	if report.Source != "site-explorer" {
		t.Errorf("stored source = %q", report.Source)
	}
	for _, a := range report.Alerts {
		out[a.ID] = a
	}
	return out
}

type runStatus struct {
	success                    bool
	explorations, ok, failed   int64
	category                   sql.NullString
	lastSuccessful, lastFailed sql.NullTime
}

func loadRunStatus(t *testing.T, pool *sql.DB) runStatus {
	t.Helper()
	var r runStatus
	if err := pool.QueryRowContext(context.Background(), `SELECT success, endpoint_explorations, endpoint_explorations_success,
            endpoint_explorations_failed, failure_category, last_successful_finished_at, last_failed_finished_at
        FROM site_explorer_run_status`).Scan(&r.success, &r.explorations, &r.ok, &r.failed, &r.category, &r.lastSuccessful, &r.lastFailed); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunSingleIteration(t *testing.T) {
	pool, dbURL := newDB(t)
	ctx := context.Background()
	locks, err := worklock.Start(ctx, dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer locks.Shutdown()

	underlay := seedSegment(t, pool, "underlay", "underlay")
	fresh, owned := ip("10.2.0.1"), ip("10.2.0.2")
	machineID := testMachineID("owned")
	seedMachine(t, pool, machineID)
	seedInterface(t, pool, underlay, mac(t, "02:00:00:02:00:01"), fresh, InterfaceTypeData, nil)
	seedInterface(t, pool, underlay, mac(t, "02:00:00:02:00:02"), owned, InterfaceTypeBmc, &machineID)

	explorer := &fakeExplorer{handlers: map[netip.Addr]func(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError){
		fresh: answer(hostReport(explorermodel.PowerStateOn)),
		owned: answer(hostReport(explorermodel.PowerStateOn)),
	}}
	creator := &captureCreator{}
	s := newExplorer(t, pool, explorer, &fakeBmc{}, locks, creator)

	// First iteration: both endpoints are explored. The ingested machine's
	// endpoint completes preingestion on insert and is a host to ingest; the
	// new one still has preingestion ahead of it.
	hosts, err := s.RunSingleIteration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 0 {
		t.Errorf("identified hosts = %+v", hosts)
	}
	in := creator.inputs[0]
	if got := keys(in.ExploredHosts); !reflect.DeepEqual(got, []string{"10.2.0.2"}) {
		t.Errorf("hosts handed to the creator = %v", got)
	}
	if got := keys(in.AlreadyIngestedBmcIPs); !reflect.DeepEqual(got, []string{"10.2.0.2"}) {
		t.Errorf("already ingested handed to the creator = %v", got)
	}
	if got := keys(in.RefreshedThisRun); !reflect.DeepEqual(got, []string{"10.2.0.1", "10.2.0.2"}) {
		t.Errorf("refreshed handed to the creator = %v", got)
	}
	if in.Index.UnderlayInterface(fresh) == nil {
		t.Error("the index handed to the creator has no interface for the new endpoint")
	}
	if state := endpointAt(t, pool, owned).PreingestionState.State; state != explorermodel.PreingestionComplete {
		t.Errorf("ingested endpoint preingestion state = %v", state)
	}
	status := loadRunStatus(t, pool)
	if !status.success || status.explorations != 2 || status.ok != 2 || status.failed != 0 ||
		status.category.Valid || !status.lastSuccessful.Valid || status.lastFailed.Valid {
		t.Errorf("run status after a successful iteration: %+v", status)
	}
	// The ingested host is in no expected machine: the audit says so.
	alerts := storedAlerts(t, pool, machineID)
	orphan, ok := alerts["OrphanManagedHost"]
	if !ok || len(alerts) != 1 || orphan.Target != nil || orphan.InAlertSince == nil || len(orphan.Classifications) != 0 {
		t.Fatalf("alerts after the first iteration: %+v", alerts)
	}

	// Second iteration: preingestion completed for the new host, so it is
	// identified, and the ingested machine's BMC stops answering.
	if err := exploredb.SetPreingestionComplete(ctx, pool, fresh); err != nil {
		t.Fatal(err)
	}
	explorer.handlers[owned] = refuse
	hosts, err = s.RunSingleIteration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].ExploredHost.HostBmcIP != fresh {
		t.Errorf("identified hosts = %+v", hosts)
	}
	status = loadRunStatus(t, pool)
	if !status.success || status.explorations != 2 || status.ok != 1 || status.failed != 1 {
		t.Errorf("run status with one failed exploration: %+v", status)
	}
	alerts = storedAlerts(t, pool, machineID)
	failure, ok := alerts["BmcExplorationFailure"]
	if !ok || len(alerts) != 2 || failure.Target == nil || *failure.Target != "10.2.0.2" ||
		!reflect.DeepEqual(failure.Classifications, []string{"PreventAllocations"}) ||
		!strings.HasPrefix(failure.Message, "Endpoint exploration failed: ") {
		t.Fatalf("alerts after a failed exploration: %+v", alerts)
	}
	if *alerts["OrphanManagedHost"].InAlertSince != *orphan.InAlertSince {
		t.Errorf("OrphanManagedHost in_alert_since moved from %s to %s", *orphan.InAlertSince, *alerts["OrphanManagedHost"].InAlertSince)
	}

	// Third iteration: nothing changed, so the alert keeps its timestamp.
	if _, err = s.RunSingleIteration(ctx); err != nil {
		t.Fatal(err)
	}
	if again := storedAlerts(t, pool, machineID)["BmcExplorationFailure"]; again.InAlertSince == nil || *again.InAlertSince != *failure.InAlertSince {
		t.Errorf("BmcExplorationFailure in_alert_since moved: %+v, was %s", again, *failure.InAlertSince)
	}

	// The BMC answers again: its alert is removed.
	explorer.handlers[owned] = answer(hostReport(explorermodel.PowerStateOn))
	if _, err = s.RunSingleIteration(ctx); err != nil {
		t.Fatal(err)
	}
	if alerts = storedAlerts(t, pool, machineID); len(alerts) != 1 || alerts["OrphanManagedHost"].ID == "" {
		t.Errorf("alerts after recovery: %+v", alerts)
	}

	// While another worker holds the iteration lock the iteration fails
	// without exploring, and the failure is recorded.
	held, err := locks.TryAcquireLock(ctx, IterationWorkKey)
	if err != nil {
		t.Fatal(err)
	}
	explorer.takeCalls()
	before := loadRunStatus(t, pool)
	if _, err = s.RunSingleIteration(ctx); err == nil {
		t.Fatal("an iteration ran while the work lock was held")
	}
	held.Drop()
	if calls := explorer.takeCalls(); len(calls) != 0 {
		t.Errorf("explored without the work lock: %v", calls)
	}
	status = loadRunStatus(t, pool)
	if status.success || !status.category.Valid || !status.lastFailed.Valid ||
		!status.lastSuccessful.Valid || !status.lastSuccessful.Time.Equal(before.lastSuccessful.Time) {
		t.Errorf("run status after a failed iteration: %+v (before %+v)", status, before)
	}
}

// TestExpectedInventoryAndSweeps runs the loop over rows written with Core's
// own insert columns: expected machines, switches, power shelves and SKUs
// are read, matched to the endpoint and audited, and the remaining lookups
// of the loop run against real rows.
func TestExpectedInventoryAndSweeps(t *testing.T) {
	pool, _ := newDB(t)
	ctx := context.Background()
	underlay := seedSegment(t, pool, "underlay", "underlay")
	hostMac, addr := mac(t, "02:00:00:03:00:01"), ip("10.3.0.1")
	seedInterface(t, pool, underlay, hostMac, addr, InterfaceTypeData, nil)

	exec(t, pool, `INSERT INTO machine_skus (id, description, components, schema_version, device_type) values ($1, $2, $3::jsonb, $4, $5)`,
		"sku-1", "test sku", "{}", 1, "gpu")
	exec(t, pool, `INSERT INTO expected_machines
            (id, bmc_mac_address, bmc_username, bmc_password, serial_number, fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, sku_id, host_nics, default_pause_ingestion_and_poweron)
            VALUES
            (gen_random_uuid(), $1::macaddr, 'root', 'password', 'EXPECTED-SN', '{}'::text[], 'host-1', '', '{}'::jsonb, 'sku-1', '[]'::jsonb, true)`,
		hostMac.String())
	exec(t, pool, `INSERT INTO expected_switches
             (expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number, metadata_name, metadata_description, metadata_labels)
             VALUES
             (gen_random_uuid(), '02:00:00:03:00:02'::macaddr, 'root', 'password', 'SW-SN', 'switch-1', '', '{}'::jsonb)`)
	exec(t, pool, `INSERT INTO expected_power_shelves
            (expected_power_shelf_id, bmc_mac_address, bmc_username, bmc_password, serial_number, metadata_name, metadata_description, metadata_labels)
            VALUES
            (gen_random_uuid(), '02:00:00:03:00:03'::macaddr, 'root', 'password', 'PS-SN', 'shelf-1', '', '{}'::jsonb)`)

	var seen bmcexplorer.Request
	explorer := &fakeExplorer{handlers: map[netip.Addr]func(bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError){
		addr: func(req bmcexplorer.Request) (*explorermodel.EndpointExplorationReport, *explorermodel.EndpointExplorationError) {
			seen = req
			report := hostReport(explorermodel.PowerStateOn)
			report.Systems[0].SerialNumber = explorermodel.Ptr("OTHER-SN")
			return report, nil
		},
	}}
	s := newExplorer(t, pool, explorer, &fakeBmc{}, noLock{}, nil)
	metrics := NewMetrics()
	runCtx := &runContext{suppressedBmcMacs: map[nettype.MAC]struct{}{}, dpfProvisioningBmcMacs: map[nettype.MAC]struct{}{}}
	index, _, err := s.updateExploredEndpoints(ctx, metrics, runCtx, bmcexplorer.SiteWideBmcPassword{})
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]int{"expected_machines": 1, "expected_switches": 1, "expected_power_shelves": 1} {
		if metrics.UpdateExploredEndpointsCounts[kind] != want {
			t.Errorf("count %s = %d, want %d", kind, metrics.UpdateExploredEndpointsCounts[kind], want)
		}
	}
	if got := metrics.ExpectedMachinesSkuCount[SkuAndDeviceType{SkuID: "sku-1", DeviceType: "gpu"}]; got != 1 {
		t.Errorf("expected machines by SKU = %v", metrics.ExpectedMachinesSkuCount)
	}
	if metrics.EndpointExplorationsExpectedMachinesMissingOverallCount != 0 {
		t.Errorf("expected machines missing = %d", metrics.EndpointExplorationsExpectedMachinesMissingOverallCount)
	}
	if seen.Expected == nil || seen.Expected.Kind != bmcexplorer.ExpectedMachine ||
		seen.Expected.BMCUsername != "root" || seen.Expected.BMCPassword != "password" || seen.BMCMAC != hostMac {
		t.Errorf("request handed to the explorer: %+v (expected %+v)", seen, seen.Expected)
	}
	expected := index.MatchedExpectedMachine(addr)
	if expected == nil || expected.SerialNumber != "EXPECTED-SN" || expected.SkuID == nil || *expected.SkuID != "sku-1" {
		t.Fatalf("matched expected machine: %+v", expected)
	}
	// The expected machine pauses ingestion: the new row carries it and the
	// host is not ingested even with preingestion complete.
	if row := endpointAt(t, pool, addr); row == nil || !row.PauseIngestionAndPoweron {
		t.Fatalf("explored row: %+v", row)
	}
	if err := exploredb.SetPreingestionComplete(ctx, pool, addr); err != nil {
		t.Fatal(err)
	}
	_, hosts, _, err := s.identifyMachinesToIngest(ctx, metrics, index, runCtx, addrSet("10.3.0.1"))
	if err != nil || len(hosts) != 0 {
		t.Errorf("hosts to ingest = %v, %v", keys(hosts), err)
	}

	if err := s.auditExplorationResults(ctx, metrics, index, nil); err != nil {
		t.Fatal(err)
	}
	host := ExpectationAndType{Expectation: explorermodel.MachineExpectationExpected, MachineType: explorermodel.MachineTypeHost}
	if metrics.EndpointExplorationsMachinesExploredOverallCount[host] != 1 ||
		metrics.EndpointExplorationsExpectedSerialNumberMismatchesOverallCount[explorermodel.MachineTypeHost] != 1 {
		t.Errorf("audit counts: explored %v, mismatches %v", metrics.EndpointExplorationsMachinesExploredOverallCount,
			metrics.EndpointExplorationsExpectedSerialNumberMismatchesOverallCount)
	}

	iface, err := findMachineInterfaceByIP(ctx, pool, addr)
	if err != nil || iface == nil || iface.MacAddress != hostMac || iface.SegmentID != underlay {
		t.Errorf("interface by IP: %+v, %v", iface, err)
	}
	if missing, err := findMachineInterfaceByIP(ctx, pool, ip("10.3.0.200")); err != nil || missing != nil {
		t.Errorf("interface for an unknown IP: %+v, %v", missing, err)
	}
	if ips, err := lookupBmcIPByMacAddress(ctx, pool, hostMac); err != nil {
		t.Errorf("BMC IPs by MAC: %v, %v", ips, err)
	}
	if _, err := detachedMacs(ctx, pool, []nettype.MAC{hostMac}); err != nil {
		t.Errorf("detached MACs: %v", err)
	}

	// The retained boot interface sweep removes only records past the window.
	exec(t, pool, `INSERT INTO retained_boot_interfaces (mac_address, boot_interface_id) VALUES ('02:00:00:03:00:10'::macaddr, 'NIC.1')`)
	exec(t, pool, `INSERT INTO retained_boot_interfaces (mac_address, boot_interface_id, recorded_at) VALUES ('02:00:00:03:00:11'::macaddr, 'NIC.2', NOW() - INTERVAL '2 hours')`)
	swept, err := deleteExpiredRetainedBootInterfaces(ctx, pool, time.Hour)
	if err != nil || swept != 1 {
		t.Fatalf("swept %d retained boot interfaces, %v", swept, err)
	}
	var left string
	if err := pool.QueryRowContext(ctx, `SELECT mac_address::text FROM retained_boot_interfaces`).Scan(&left); err != nil || left != "02:00:00:03:00:10" {
		t.Errorf("retained boot interface left = %q, %v", left, err)
	}
}
