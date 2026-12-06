package preingestion

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// These tests drive RunSingleIteration against Core's migrated schema on a
// real Postgres server (NICO_GO_TEST_DATABASE_URL). The BMC is a Redfish
// server from net/http/httptest, reached through the real
// bmcexplorer.ActionsPool with its bmc_proxy override. All tests share one
// database created for this run; each uses its own address and MAC and
// deletes its explored endpoint when it ends, so a later test's iteration
// only sees its own endpoint.

var (
	poolOnce sync.Once
	testPool *sql.DB
	poolErr  error
)

func newPool(t *testing.T) *sql.DB {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	poolOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			poolErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_preingestion_" + hex.EncodeToString(suffix[:])
		if _, poolErr = admin.ExecContext(ctx, "CREATE DATABASE "+name); poolErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			poolErr = err
			return
		}
		u.Path = "/" + name
		pool, err := db.Open(ctx, u.String(), 8)
		if err != nil {
			poolErr = err
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		if _, poolErr = db.Migrate(ctx, pool, dir); poolErr != nil {
			return
		}
		testPool = pool
	})
	if poolErr != nil {
		t.Fatal(poolErr)
	}
	return testPool
}

// fakeBMC is a Redfish service with one manager ("bmc"), one system ("1")
// and one chassis ("1"). Its vendor is not one libredfish knows, so the
// client uses the standard implementation.
type fakeBMC struct {
	srv *httptest.Server

	mu sync.Mutex
	// writes are the non-GET requests: "METHOD path body".
	writes []string
	// requests counts every request.
	requests int
	power    string
	// clock is the BMC's clock.
	clock func() time.Time
	// status overrides the answer of "METHOD path" with an HTTP status.
	status map[string]int
	// tasks are the TaskService tasks: id -> TaskState.
	tasks map[string]string
	// uploads are the bodies POSTed to UpdateService.
	uploads []string
}

const (
	fakeUser     = "root"
	fakePassword = "Preingestion-Test-Passw0rd!"
)

func newFakeBMC(t *testing.T) *fakeBMC {
	t.Helper()
	b := &fakeBMC{power: "On", clock: time.Now, status: map[string]int{}, tasks: map[string]string{}}
	b.srv = httptest.NewTLSServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.srv.Close)
	return b
}

func members(prefix string, ids ...string) map[string]any {
	list := make([]any, 0, len(ids))
	for _, id := range ids {
		list = append(list, map[string]any{"@odata.id": prefix + "/" + id})
	}
	return map[string]any{"Members": list, "Members@odata.count": len(ids)}
}

func (b *fakeBMC) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/redfish/v1"), "/")
	key := r.Method + " " + path

	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests++
	if r.Method != http.MethodGet {
		b.writes = append(b.writes, strings.TrimSpace(key+" "+string(body)))
	}
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	if status, ok := b.status[key]; ok {
		reply(status, map[string]any{"error": map[string]any{"message": "injected"}})
		return
	}
	// The service root is readable anonymously; everything else needs the
	// stored root credentials.
	if path != "" {
		if user, pass, ok := r.BasicAuth(); !ok || user != fakeUser || pass != fakePassword {
			reply(http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "unauthorized"}})
			return
		}
	}

	switch key {
	case "GET ":
		reply(200, map[string]any{"@odata.id": "/redfish/v1", "Id": "RootService", "Name": "Root Service",
			"RedfishVersion": "1.17.0", "Vendor": "Acme", "Product": "Test BMC"})
	case "GET /Managers":
		reply(200, members("/redfish/v1/Managers", "bmc"))
	case "GET /Chassis":
		reply(200, members("/redfish/v1/Chassis", "1"))
	case "GET /Systems":
		reply(200, members("/redfish/v1/Systems", "1"))
	case "GET /Chassis/1":
		reply(200, map[string]any{"Id": "1", "Manufacturer": "Acme"})
	case "GET /Systems/1":
		reply(200, map[string]any{"Id": "1", "PowerState": b.power, "Bios": map[string]any{"@odata.id": "/redfish/v1/Systems/1/Bios"},
			"Links": map[string]any{"ManagedBy": []any{map[string]any{"@odata.id": "/redfish/v1/Managers/bmc"}}}})
	case "GET /Managers/bmc":
		reply(200, map[string]any{"Id": "bmc", "DateTime": b.clock().UTC().Format(time.RFC3339)})
	case "POST /Managers/bmc/Actions/Manager.Reset":
		reply(204, nil)
	case "POST /Systems/1/Actions/ComputerSystem.Reset":
		var req struct{ ResetType string }
		_ = json.Unmarshal(body, &req)
		switch req.ResetType {
		case "ForceOff", "GracefulShutdown":
			b.power = "Off"
		case "On", "ForceRestart", "GracefulRestart":
			b.power = "On"
		}
		reply(204, nil)
	case "PATCH /Managers/bmc/NetworkProtocol":
		reply(200, map[string]any{})
	case "GET /TaskService/Tasks":
		ids := make([]string, 0, len(b.tasks))
		for id := range b.tasks {
			ids = append(ids, id)
		}
		reply(200, members("/redfish/v1/TaskService/Tasks", ids...))
	case "POST /UpdateService":
		b.uploads = append(b.uploads, string(body))
		id := strconv.Itoa(len(b.tasks) + 7)
		b.tasks[id] = "Running"
		reply(202, map[string]any{"@odata.id": "/redfish/v1/TaskService/Tasks/" + id, "Id": id, "TaskState": "Running"})
	default:
		if id, ok := strings.CutPrefix(key, "GET /TaskService/Tasks/"); ok {
			if state, ok := b.tasks[id]; ok {
				reply(200, map[string]any{"@odata.id": "/redfish/v1/TaskService/Tasks/" + id, "Id": id, "TaskState": state,
					"Messages": []any{map[string]any{"MessageId": "Task.1.0", "Message": "task " + state}}})
				return
			}
		}
		reply(404, map[string]any{"error": map[string]any{"message": "no such resource"}})
	}
}

func (b *fakeBMC) set(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f()
}

// took returns the writes since the last call and the number of requests of
// any kind since the last call.
func (b *fakeBMC) took() (writes []string, requests int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	writes, requests = b.writes, b.requests
	b.writes, b.requests = nil, 0
	return writes, requests
}

type fixture struct {
	t     *testing.T
	pool  *sql.DB
	bmc   *fakeBMC
	m     *Manager
	meter *statecontroller.Meter
	addr  netip.Addr
	mac   nettype.MAC
	// ahead is how far the manager's clock runs ahead of the wall clock.
	ahead time.Duration
	// skew is the BMC's clock error against the manager's clock.
	skew time.Duration
}

type fixtureOptions struct {
	config    *Config
	ntp       []netip.Addr
	machineID *string
	report    *explorermodel.EndpointExplorationReport
	copier    BfbCopier
	// noInterface leaves the endpoint without a machine_interfaces row.
	noInterface bool
}

func hostReport(inventory ...explorermodel.Inventory) *explorermodel.EndpointExplorationReport {
	report := &explorermodel.EndpointExplorationReport{
		EndpointType: explorermodel.EndpointTypeBmc,
		Vendor:       explorermodel.Ptr(explorermodel.BMCVendorDell),
		Model:        explorermodel.Ptr("PowerEdge R750"),
	}
	if len(inventory) > 0 {
		report.Service = []explorermodel.Service{{ID: "FirmwareInventory", Inventories: inventory}}
	}
	return report
}

// newFixture seeds one explored endpoint (preingestion state Initial) with a
// BMC machine interface and stored root credentials, and builds a manager
// whose BMC connections all land on the fake BMC.
func newFixture(t *testing.T, address, macText string, opts fixtureOptions) *fixture {
	t.Helper()
	pool := newPool(t)
	ctx := context.Background()
	mac, err := nettype.ParseMAC(macText)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, pool: pool, bmc: newFakeBMC(t), meter: statecontroller.NewMeter(), addr: netip.MustParseAddr(address), mac: mac}
	f.bmc.clock = func() time.Time { return f.now().Add(f.skew) }

	if !opts.noInterface {
		seedBmcInterface(t, pool, mac, f.addr, opts.machineID)
	}
	report := opts.report
	if report == nil {
		report = hostReport()
	}
	if err := exploredb.Insert(ctx, pool, f.addr, report, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := exploredb.Delete(context.Background(), pool, f.addr); err != nil {
			t.Errorf("delete explored endpoint %s: %v", f.addr, err)
		}
	})

	store := secrets.NewMemoryStore()
	key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: mac}}
	if err := store.SetCredentials(ctx, key, secrets.NewCredentials(fakeUser, fakePassword)); err != nil {
		t.Fatal(err)
	}
	host, portText, err := net.SplitHostPort(f.bmc.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	config := DefaultConfig()
	if opts.config != nil {
		config = *opts.config
	}
	f.m = New(Options{
		DB:          pool,
		Config:      config,
		Connector:   PoolConnector{Pool: bmcexplorer.NewActionsPool(store, bmcexplorer.HostAndPort(host, uint16(port)))},
		Meter:       f.meter,
		NtpServers:  opts.ntp,
		BfbCopier:   opts.copier,
		Credentials: store,
	})
	f.m.now = f.now
	return f
}

func (f *fixture) now() time.Time { return time.Now().Add(f.ahead) }

// seedBmcInterface inserts a network segment and a BMC machine_interfaces row
// with one address. The interface insert runs with replication-role triggers
// off so the machine and domain rows it would reference need not exist; the
// segment is real because Core's find_by_ip joins it.
func seedBmcInterface(t *testing.T, pool *sql.DB, mac nettype.MAC, address netip.Addr, machineID *string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	var segmentID string
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, 'V1-T1', 'underlay') RETURNING id`,
		"preingest-"+hex.EncodeToString(mac[:])).Scan(&segmentID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		t.Fatal(err)
	}
	association := "None"
	if machineID != nil {
		association = "Machine"
	}
	var id string
	if err := tx.QueryRowContext(ctx, `INSERT INTO machine_interfaces
            (machine_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
        VALUES ($1, $2, $3, false, $4, $5, 'Bmc') RETURNING id`,
		machineID, segmentID, mac.HW(), "h"+hex.EncodeToString(mac[:]), association).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2)`, id, address); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// iterate runs one iteration and returns the BMC writes and request count it
// caused.
func (f *fixture) iterate() ([]string, int) {
	f.t.Helper()
	f.bmc.took()
	if err := f.m.RunSingleIteration(context.Background()); err != nil {
		f.t.Fatalf("RunSingleIteration: %v", err)
	}
	return f.bmc.took()
}

// reload reads the endpoint's persisted row.
func (f *fixture) reload() explorermodel.ExploredEndpoint {
	f.t.Helper()
	rows, err := exploredb.FindAllByIP(context.Background(), f.pool, f.addr)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(rows) != 1 {
		f.t.Fatalf("%s: %d explored endpoint rows, want 1", f.addr, len(rows))
	}
	return rows[0]
}

func (f *fixture) setState(state explorermodel.PreingestionState) {
	f.t.Helper()
	if err := exploredb.SetPreingestion(context.Background(), f.pool, f.addr, state); err != nil {
		f.t.Fatal(err)
	}
}

// explorerRefresh is what site explorer does when it re-reads the BMC: write
// the report with Core's version compare-and-swap, clearing the refresh flag.
func (f *fixture) explorerRefresh(report *explorermodel.EndpointExplorationReport) {
	f.t.Helper()
	row := f.reload()
	if report == nil {
		report = &row.Report
	}
	applied, err := exploredb.TryUpdate(context.Background(), f.pool, f.addr, row.ReportVersion, report, false)
	if err != nil || !applied {
		f.t.Fatalf("explorer refresh: applied=%v err=%v", applied, err)
	}
}

func (f *fixture) powerOps(operation, outcome string) uint64 {
	return f.meter.Counter("carbide_preingestion_power_control_total", "").Value(
		statecontroller.KV("operation", operation), statecontroller.KV("outcome", outcome))
}

func wantWrites(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BMC writes:\n got %q\nwant %q", got, want)
	}
}

const (
	bmcResetWrite = `POST /Managers/bmc/Actions/Manager.Reset {"ResetType":"GracefulRestart"}`
	forceOffWrite = `POST /Systems/1/Actions/ComputerSystem.Reset {"ResetType":"ForceOff"}`
	powerOnWrite  = `POST /Systems/1/Actions/ComputerSystem.Reset {"ResetType":"On"}`
)

func TestInitialToComplete(t *testing.T) {
	ntp := []netip.Addr{netip.MustParseAddr("10.92.200.1"), netip.MustParseAddr("10.92.200.2")}
	f := newFixture(t, "10.92.0.1", "02:92:00:00:00:01", fixtureOptions{ntp: ntp})

	if got := f.reload().PreingestionState.State; got != explorermodel.PreingestionInitial {
		t.Fatalf("seeded state %v", got)
	}

	// Initial -> InitialBMCReset(Start): no BMC contact yet.
	writes, requests := f.iterate()
	state := f.reload().PreingestionState
	if state.State != explorermodel.PreingestionInitialBMCReset || state.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetStart ||
		state.InitialBmcResetPhase.Attempts != 0 || requests != 0 {
		t.Fatalf("after Initial: %+v, %d BMC requests %q", state, requests, writes)
	}
	if got, ok := f.meter.ObservedValue("carbide_preingestion_total"); !ok || got != 1 {
		t.Fatalf("carbide_preingestion_total = %d (%v), want 1", got, ok)
	}

	// Start -> WaitForBmc: the BMC reset is sent.
	writes, _ = f.iterate()
	wantWrites(t, writes, bmcResetWrite)
	state = f.reload().PreingestionState
	if state.State != explorermodel.PreingestionInitialBMCReset || state.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetWaitForBmc {
		t.Fatalf("after the reset: %+v", state)
	}
	if got := f.powerOps("bmc_reset", "ok"); got != 1 {
		t.Fatalf("bmc_reset ok count %d, want 1", got)
	}

	// The BMC is not back yet: the phase stays.
	f.bmc.set(func() { f.bmc.status["GET "] = http.StatusServiceUnavailable })
	_, requests = f.iterate()
	row := f.reload()
	if row.PreingestionState.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetWaitForBmc || row.WaitingForExplorerRefresh || requests == 0 {
		t.Fatalf("while the BMC is down: %+v waiting=%v requests=%d", row.PreingestionState, row.WaitingForExplorerRefresh, requests)
	}
	f.bmc.set(func() { delete(f.bmc.status, "GET ") })

	// WaitForBmc -> WaitForExplorerRefresh, with the refresh flag set.
	writes, _ = f.iterate()
	wantWrites(t, writes)
	row = f.reload()
	if row.PreingestionState.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetWaitForExplorerRefresh || !row.WaitingForExplorerRefresh {
		t.Fatalf("after the BMC returned: %+v waiting=%v", row.PreingestionState, row.WaitingForExplorerRefresh)
	}

	// While the flag is set the endpoint is not in the work list.
	_, requests = f.iterate()
	row = f.reload()
	if row.PreingestionState.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetWaitForExplorerRefresh || !row.WaitingForExplorerRefresh || requests != 0 {
		t.Fatalf("while waiting for the explorer: %+v waiting=%v requests=%d", row.PreingestionState, row.WaitingForExplorerRefresh, requests)
	}
	if got, ok := f.meter.ObservedValue("carbide_preingestion_total"); !ok || got != 0 {
		t.Fatalf("carbide_preingestion_total while parked = %d (%v), want 0", got, ok)
	}

	// The explorer refreshes the report: -> SetNtpServers.
	f.explorerRefresh(nil)
	_, requests = f.iterate()
	state = f.reload().PreingestionState
	if state.State != explorermodel.PreingestionSetNtpServers || state.SetAt != nil || state.Attempts != 0 || requests != 0 {
		t.Fatalf("after the refresh: %+v requests=%d", state, requests)
	}

	// The NTP servers are set and the time recorded.
	before := f.now()
	writes, _ = f.iterate()
	wantWrites(t, writes, `PATCH /Managers/bmc/NetworkProtocol {"NTP":{"NTPServers":["10.92.200.1","10.92.200.2"],"ProtocolEnabled":true}}`)
	state = f.reload().PreingestionState
	if state.State != explorermodel.PreingestionSetNtpServers || state.SetAt == nil || state.Attempts != 0 ||
		state.SetAt.Before(before.Add(-time.Second)) || state.SetAt.After(f.now().Add(time.Second)) {
		t.Fatalf("after setting NTP: %+v", state)
	}

	// Inside the convergence wait nothing is asked of the BMC.
	_, requests = f.iterate()
	if got := f.reload().PreingestionState; got.State != explorermodel.PreingestionSetNtpServers || requests != 0 {
		t.Fatalf("inside the convergence wait: %+v requests=%d", got, requests)
	}

	// After it: the clock is in sync and no firmware is configured -> Complete.
	f.ahead = setNtpServersConvergenceWait + time.Second
	writes, requests = f.iterate()
	wantWrites(t, writes)
	row = f.reload()
	if row.PreingestionState.State != explorermodel.PreingestionComplete || row.WaitingForExplorerRefresh || requests == 0 {
		t.Fatalf("final: %+v waiting=%v requests=%d", row.PreingestionState, row.WaitingForExplorerRefresh, requests)
	}

	// Complete endpoints are not worked on.
	if _, requests = f.iterate(); requests != 0 {
		t.Fatalf("%d BMC requests for a complete endpoint", requests)
	}
}

func TestInitialBmcResetGivesUpAfterThreeFailedAttempts(t *testing.T) {
	f := newFixture(t, "10.92.0.2", "02:92:00:00:00:02", fixtureOptions{})
	f.bmc.set(func() { f.bmc.status["POST /Managers/bmc/Actions/Manager.Reset"] = http.StatusInternalServerError })
	f.iterate() // Initial -> InitialBMCReset(Start)

	for attempt := uint32(1); attempt <= 2; attempt++ {
		writes, _ := f.iterate()
		wantWrites(t, writes, bmcResetWrite)
		state := f.reload().PreingestionState
		if state.State != explorermodel.PreingestionInitialBMCReset || state.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetStart ||
			state.InitialBmcResetPhase.Attempts != attempt {
			t.Fatalf("after failed attempt %d: %+v", attempt, state)
		}
	}
	writes, _ := f.iterate()
	wantWrites(t, writes, bmcResetWrite)
	state := f.reload().PreingestionState
	if state.State != explorermodel.PreingestionSetNtpServers || state.SetAt != nil || state.Attempts != 0 {
		t.Fatalf("after the third failed attempt: %+v", state)
	}
	if got := f.powerOps("bmc_reset", "error"); got != 3 {
		t.Fatalf("bmc_reset error count %d, want 3", got)
	}
}

func TestInitialBmcResetWaitsForAnUnreachableBmc(t *testing.T) {
	// No machine interface: the BMC's MAC and credentials cannot be found, so
	// no client can be built. That is never counted as a reset attempt.
	f := newFixture(t, "10.92.0.3", "02:92:00:00:00:03", fixtureOptions{noInterface: true})
	f.iterate()
	for range 4 {
		_, requests := f.iterate()
		state := f.reload().PreingestionState
		if state.State != explorermodel.PreingestionInitialBMCReset || state.InitialBmcResetPhase.Kind != explorermodel.InitialBmcResetStart ||
			state.InitialBmcResetPhase.Attempts != 0 || requests != 0 {
			t.Fatalf("with no client: %+v requests=%d", state, requests)
		}
	}
}

func TestSetNtpServersFailureRetriesThenRunsChecks(t *testing.T) {
	f := newFixture(t, "10.92.0.4", "02:92:00:00:00:04", fixtureOptions{ntp: []netip.Addr{netip.MustParseAddr("10.92.200.1")}})
	f.bmc.set(func() { f.bmc.status["PATCH /Managers/bmc/NetworkProtocol"] = http.StatusInternalServerError })
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionSetNtpServers})

	for attempt := uint32(1); attempt <= 2; attempt++ {
		f.iterate()
		state := f.reload().PreingestionState
		if state.State != explorermodel.PreingestionSetNtpServers || state.SetAt != nil || state.Attempts != attempt {
			t.Fatalf("after failed attempt %d: %+v", attempt, state)
		}
	}
	// The third failure runs the initial checks in the same pass.
	f.iterate()
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionComplete {
		t.Fatalf("after the third failed attempt: %+v", state)
	}
}

func TestTimeSyncReset(t *testing.T) {
	f := newFixture(t, "10.92.0.5", "02:92:00:00:00:05", fixtureOptions{})
	f.skew = -time.Hour
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionSetNtpServers})

	check := func(step string, phase explorermodel.TimeSyncResetPhase, attempt uint32) {
		t.Helper()
		state := f.reload().PreingestionState
		if state.State != explorermodel.PreingestionTimeSyncReset || state.TimeSyncResetPhase != phase || state.Attempt != attempt {
			t.Fatalf("%s: %+v, want TimeSyncReset phase %v attempt %d", step, state, phase, attempt)
		}
	}

	// The clock is an hour off: power off the host and reset the BMC.
	writes, _ := f.iterate()
	wantWrites(t, writes, forceOffWrite, bmcResetWrite)
	check("after the reset", explorermodel.TimeSyncResetBMCWasReset, 0)

	// The BMC answers again: power the host on.
	writes, _ = f.iterate()
	wantWrites(t, writes, powerOnWrite)
	check("after power on", explorermodel.TimeSyncResetWaitHostBoot, 0)

	// The host gets 20 minutes to boot.
	_, requests := f.iterate()
	check("inside the boot wait", explorermodel.TimeSyncResetWaitHostBoot, 0)
	if requests == 0 {
		t.Fatal("the boot wait still builds a client; no BMC request was seen")
	}

	// Still out of sync after the wait: a second attempt starts.
	f.ahead += hostBootWait + time.Minute
	writes, _ = f.iterate()
	wantWrites(t, writes)
	check("still out of sync", explorermodel.TimeSyncResetStart, 1)

	// The second reset fixes the clock.
	writes, _ = f.iterate()
	wantWrites(t, writes, forceOffWrite, bmcResetWrite)
	check("after the second reset", explorermodel.TimeSyncResetBMCWasReset, 1)
	f.skew = 0
	writes, _ = f.iterate()
	wantWrites(t, writes, powerOnWrite)
	check("after the second power on", explorermodel.TimeSyncResetWaitHostBoot, 1)

	f.ahead += hostBootWait + time.Minute
	writes, _ = f.iterate()
	wantWrites(t, writes)
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionComplete {
		t.Fatalf("final: %+v", state)
	}
	for operation, want := range map[string]uint64{"force_off": 2, "bmc_reset": 2, "on": 2} {
		if got := f.powerOps(operation, "ok"); got != want {
			t.Fatalf("%s ok count %d, want %d", operation, got, want)
		}
	}
}

func TestTimeSyncResetFailsAfterThreeAttempts(t *testing.T) {
	f := newFixture(t, "10.92.0.6", "02:92:00:00:00:06", fixtureOptions{})
	f.skew = -time.Hour
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionSetNtpServers})

	for attempt := 1; attempt <= maxTimeSyncResetAttempts; attempt++ {
		f.iterate() // Start: power off, BMC reset
		f.iterate() // BMCWasReset: power on
		f.ahead += hostBootWait + time.Minute
		f.iterate() // WaitHostBoot: still out of sync
	}
	state := f.reload().PreingestionState
	want := "BMC time synchronization failed after 3 reset attempts. Time difference exceeds 5 minutes threshold."
	if state.State != explorermodel.PreingestionFailed || state.Reason != want {
		t.Fatalf("final: %+v", state)
	}
	// A failed endpoint is left alone.
	if _, requests := f.iterate(); requests != 0 {
		t.Fatalf("%d BMC requests for a failed endpoint", requests)
	}
}

func TestTimeSyncRemediationSkipsIngestedHost(t *testing.T) {
	machineID := "fm100hsag07peffp850l14kvmhrqjf9h6jslilfahaknhvb6sq786c0g3jg"
	f := newFixture(t, "10.92.0.7", "02:92:00:00:00:07", fixtureOptions{machineID: &machineID})
	f.skew = -time.Hour
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionSetNtpServers})

	writes, requests := f.iterate()
	wantWrites(t, writes)
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionComplete || requests == 0 {
		t.Fatalf("ingested host: %+v requests=%d", state, requests)
	}
	if got := f.powerOps("force_off", "ok") + f.powerOps("bmc_reset", "ok"); got != 0 {
		t.Fatalf("%d power operations on an ingested host", got)
	}
}

// firmwareFixtureConfig is a Dell PowerEdge R750 whose BMC must be at least
// 7.00.00.00 before ingestion; the desired version is 7.10.30.00.
func firmwareFixtureConfig(t *testing.T, autoupdate bool) (*Config, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "idrac.bin")
	if err := os.WriteFile(file, []byte("firmware image bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := DefaultConfig()
	config.Autoupdate = autoupdate
	config.Firmware = NewFirmwareConfig("", []*Firmware{{
		Vendor: explorermodel.BMCVendorDell,
		Model:  "PowerEdge R750",
		Components: map[explorermodel.FirmwareComponentType]*FirmwareComponent{
			explorermodel.FirmwareBmc: {
				CurrentVersionReportedAs:  regexp.MustCompile(`^Installed-.*__iDRAC\.`),
				PreingestUpgradeWhenBelow: explorermodel.Ptr("7.00.00.00"),
				KnownFirmware:             []FirmwareEntry{{Version: "7.10.30.00", Default: true, Filename: &file}},
			},
		},
	}}, nil)
	return &config, file
}

func idracInventory(version string) explorermodel.Inventory {
	return explorermodel.Inventory{ID: "Installed-25227-6.00__iDRAC.Embedded.1-1", Version: &version}
}

func TestFirmwareBelowMinimumWithAutoupdateOff(t *testing.T) {
	config, _ := firmwareFixtureConfig(t, false)
	f := newFixture(t, "10.92.0.8", "02:92:00:00:00:08", fixtureOptions{config: config, report: hostReport(idracInventory("6.00.00.00"))})
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionCheckFirmware})

	// Below the minimum, but automatic updates are off: nothing is uploaded
	// and preingestion completes.
	_, requests := f.iterate()
	row := f.reload()
	if row.PreingestionState.State != explorermodel.PreingestionComplete || row.WaitingForExplorerRefresh || requests != 0 {
		t.Fatalf("autoupdate off: %+v waiting=%v requests=%d", row.PreingestionState, row.WaitingForExplorerRefresh, requests)
	}
	if got := len(f.bmc.uploads); got != 0 {
		t.Fatalf("%d firmware uploads with autoupdate off", got)
	}
}

func TestFirmwareBelowMinimumUpgrades(t *testing.T) {
	config, _ := firmwareFixtureConfig(t, true)
	f := newFixture(t, "10.92.0.9", "02:92:00:00:00:09", fixtureOptions{config: config, report: hostReport(idracInventory("6.00.00.00"))})
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionCheckFirmware})

	// The same endpoint with automatic updates on: the firmware is pushed to
	// UpdateService (the standard client has no multipart update) and the
	// task is stored.
	writes, _ := f.iterate()
	wantWrites(t, writes, "POST /UpdateService firmware image bytes")
	state := f.reload().PreingestionState
	if state.State != explorermodel.PreingestionUpgradeFirmwareWait || state.TaskID != "7" || state.FinalVersion != "7.10.30.00" ||
		state.UpgradeType != explorermodel.FirmwareBmc || state.PowerDrainsNeeded != nil || state.FirmwareNumber == nil || *state.FirmwareNumber != 0 {
		t.Fatalf("after the upload: %+v", state)
	}
	uploads := f.meter.Counter("carbide_preingestion_firmware_upload_total", "")
	if got := uploads.Value(statecontroller.KV("outcome", "ok"), statecontroller.KV("method", "http_push")); got != 1 {
		t.Fatalf("http_push ok uploads %d, want 1", got)
	}
	if got, ok := f.meter.ObservedValue("carbide_preingestion_waiting_installation"); !ok || got != 1 {
		t.Fatalf("carbide_preingestion_waiting_installation = %d (%v), want 1", got, ok)
	}

	// The task is still running.
	writes, _ = f.iterate()
	wantWrites(t, writes)
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionUpgradeFirmwareWait {
		t.Fatalf("while the task runs: %+v", state)
	}

	// The task completes. A Dell BMC needs no reset; the report still shows
	// the old version, so the endpoint waits for a refreshed report.
	f.bmc.set(func() { f.bmc.tasks["7"] = "Completed" })
	writes, _ = f.iterate()
	wantWrites(t, writes)
	row := f.reload()
	if row.PreingestionState.State != explorermodel.PreingestionNewFirmwareReportedWait || row.PreingestionState.FinalVersion != "7.10.30.00" ||
		row.PreingestionState.UpgradeType != explorermodel.FirmwareBmc || !row.WaitingForExplorerRefresh {
		t.Fatalf("after the task completed: %+v waiting=%v", row.PreingestionState, row.WaitingForExplorerRefresh)
	}
	tasks := f.meter.Counter("carbide_preingestion_firmware_upgrade_tasks_total", "")
	if got := tasks.Value(statecontroller.KV("outcome", "ok"), statecontroller.KV("firmware", "bmc"), statecontroller.KV("final_state", "completed")); got != 1 {
		t.Fatalf("completed bmc upgrade tasks %d, want 1", got)
	}

	// The explorer reports the new version: recheck, then nothing is left.
	f.explorerRefresh(hostReport(idracInventory("7.10.30.00")))
	f.iterate()
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionRecheckVersions {
		t.Fatalf("after the new version was reported: %+v", state)
	}
	writes, _ = f.iterate()
	wantWrites(t, writes)
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionComplete {
		t.Fatalf("final: %+v", state)
	}
	if got := len(f.bmc.uploads); got != 1 {
		t.Fatalf("%d firmware uploads, want 1", got)
	}
}

func TestFirmwareTaskFailureWaitsForRefreshAndRetries(t *testing.T) {
	config, _ := firmwareFixtureConfig(t, true)
	f := newFixture(t, "10.92.0.10", "02:92:00:00:00:0a", fixtureOptions{config: config, report: hostReport(idracInventory("6.00.00.00"))})
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionCheckFirmware})
	f.iterate()
	f.bmc.set(func() { f.bmc.tasks["7"] = "Exception" })

	f.iterate()
	row := f.reload()
	wantReason := `Failure in firmware upgrade for 10.92.0.10: Exception "task Exception"`
	if row.PreingestionState.State != explorermodel.PreingestionRecheckVersionsAfterFailure || row.PreingestionState.Reason != wantReason ||
		!row.WaitingForExplorerRefresh || !row.ExplorationRequested {
		t.Fatalf("after the task failed: %+v waiting=%v requested=%v", row.PreingestionState, row.WaitingForExplorerRefresh, row.ExplorationRequested)
	}

	// After the refresh the upload is tried again.
	f.explorerRefresh(nil)
	writes, _ := f.iterate()
	wantWrites(t, writes, "POST /UpdateService firmware image bytes")
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionUpgradeFirmwareWait || state.TaskID != "8" {
		t.Fatalf("after the retry: %+v", state)
	}
}

func TestHostFirmwareConfigRowOverridesConfiguration(t *testing.T) {
	// No firmware in the configuration; the host_firmware_config row supplies
	// it, as an API-created config does in Core.
	config := DefaultConfig()
	f := newFixture(t, "10.92.0.11", "02:92:00:00:00:0b", fixtureOptions{config: &config, report: hostReport(idracInventory("6.00.00.00"))})
	row := `{"vendor":"Dell","model":"PowerEdge R750","components":{"bmc":{"current_version_reported_as":"^Installed-.*__iDRAC\\.","preingest_upgrade_when_below":"7.00.00.00","known_firmware":[{"version":"7.10.30.00","default":true,"filename":"/nonexistent/idrac.bin"}]}}}`
	ctx := context.Background()
	if _, err := f.pool.ExecContext(ctx, `INSERT INTO host_firmware_config (vendor, model, config) VALUES ('Dell', 'PowerEdge R750', $1::jsonb)`, row); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.pool.ExecContext(context.Background(), `DELETE FROM host_firmware_config WHERE vendor = 'Dell' AND lower(model) = lower('PowerEdge R750')`); err != nil {
			t.Error(err)
		}
	})

	fwInfo, err := f.m.findFwInfoForHost(ctx, &explorermodel.ExploredEndpoint{Address: f.addr, Report: *hostReport()})
	if err != nil || fwInfo == nil {
		t.Fatalf("firmware for the host: %+v, %v", fwInfo, err)
	}
	component := fwInfo.Components[explorermodel.FirmwareBmc]
	if component == nil || component.PreingestUpgradeWhenBelow == nil || *component.PreingestUpgradeWhenBelow != "7.00.00.00" ||
		len(component.KnownFirmware) != 1 || component.KnownFirmware[0].Version != "7.10.30.00" {
		t.Fatalf("merged component: %+v", component)
	}

	// Below the minimum with autoupdate off still completes.
	f.setState(explorermodel.PreingestionState{State: explorermodel.PreingestionCheckFirmware})
	f.iterate()
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionComplete {
		t.Fatalf("final: %+v", state)
	}
}

// stubCopier is a BfbCopier whose copy blocks until released.
type stubCopier struct {
	mu      sync.Mutex
	copies  []string
	release chan error
}

func (s *stubCopier) CopyBfbToDpuRshim(_ context.Context, bmcAddr netip.AddrPort, dpuBmcMac nettype.MAC) error {
	s.mu.Lock()
	s.copies = append(s.copies, fmt.Sprintf("%s %s", bmcAddr, dpuBmcMac))
	s.mu.Unlock()
	return <-s.release
}

func (s *stubCopier) CheckConsoleForMarkers(context.Context, netip.AddrPort, string, string, []string) (bool, error) {
	return false, errors.New("console not reachable")
}

func (s *stubCopier) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.copies...)
}

func TestBfbRecoveryCopy(t *testing.T) {
	copier := &stubCopier{release: make(chan error)}
	f := newFixture(t, "10.92.0.12", "02:92:00:00:00:0c", fixtureOptions{copier: copier})
	host := netip.MustParseAddr("10.92.1.12")
	ctx := context.Background()
	if err := exploredb.SetPreingestionBfbRecoveryNeeded(ctx, f.pool, f.addr, "operator request", host, false, &f.mac); err != nil {
		t.Fatal(err)
	}

	// BfbRecoveryNeeded -> BfbCopyInProgress; the copy runs in the background.
	f.iterate()
	state := f.reload().PreingestionState
	if state.State != explorermodel.PreingestionBfbCopyInProgress || state.HostBmcIP != host || state.DpuBmcMac == nil || *state.DpuBmcMac != f.mac {
		t.Fatalf("after starting the copy: %+v", state)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(copier.seen()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got, want := copier.seen(), []string{"10.92.0.12:22 " + f.mac.String()}; !reflect.DeepEqual(got, want) {
		t.Fatalf("copies %q, want %q", got, want)
	}

	// Still copying.
	f.iterate()
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionBfbCopyInProgress {
		t.Fatalf("while copying: %+v", state)
	}

	// The copy finishes -> BfbInstallationWait.
	copier.release <- nil
	for time.Now().Before(deadline) {
		f.iterate()
		if f.reload().PreingestionState.State != explorermodel.PreingestionBfbCopyInProgress {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	state = f.reload().PreingestionState
	if state.State != explorermodel.PreingestionBfbInstallationWait || state.HostBmcIP != host || state.DpuBmcMac == nil || *state.DpuBmcMac != f.mac {
		t.Fatalf("after the copy: %+v", state)
	}
	copies := f.meter.Histogram("carbide_preingestion_bfb_copy_duration_seconds", "", "s")
	if got := copies.Count(statecontroller.KV("outcome", "ok")); got != 1 {
		t.Fatalf("ok BFB copies recorded %d, want 1", got)
	}

	// Inside the 10 minute minimum the console is not checked; past the 45
	// minute limit the installation has failed.
	f.iterate()
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionBfbInstallationWait {
		t.Fatalf("inside the minimum wait: %+v", state)
	}
	f.ahead = 46 * time.Minute
	f.iterate()
	state = f.reload().PreingestionState
	if state.State != explorermodel.PreingestionFailed ||
		state.Reason != "BFB installation timed out after 46 minutes. Re-run `site-explorer copy-bfb-to-dpu-rshim` to retry." {
		t.Fatalf("after the installation timeout: %+v", state)
	}
}

func TestBfbRecoveryCopyFailure(t *testing.T) {
	copier := &stubCopier{release: make(chan error, 1)}
	copier.release <- errors.New("scp: connection refused")
	f := newFixture(t, "10.92.0.13", "02:92:00:00:00:0d", fixtureOptions{copier: copier})
	if err := exploredb.SetPreingestionBfbRecoveryNeeded(context.Background(), f.pool, f.addr, "operator request",
		netip.MustParseAddr("10.92.1.13"), false, &f.mac); err != nil {
		t.Fatal(err)
	}
	f.iterate()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.iterate()
		if f.reload().PreingestionState.State != explorermodel.PreingestionBfbCopyInProgress {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	state := f.reload().PreingestionState
	if state.State != explorermodel.PreingestionFailed ||
		state.Reason != "BFB copy failed: scp: connection refused. Re-run `site-explorer copy-bfb-to-dpu-rshim` to retry." {
		t.Fatalf("after the failed copy: %+v", state)
	}
}

func TestBfbRecoveryTargetChanged(t *testing.T) {
	copier := &stubCopier{release: make(chan error)}
	f := newFixture(t, "10.92.0.14", "02:92:00:00:00:0e", fixtureOptions{copier: copier})
	// The recovery was requested for another DPU BMC than the one that now
	// owns the address.
	other, err := nettype.ParseMAC("02:92:00:00:00:ff")
	if err != nil {
		t.Fatal(err)
	}
	if err := exploredb.SetPreingestionBfbRecoveryNeeded(context.Background(), f.pool, f.addr, "operator request",
		netip.MustParseAddr("10.92.1.14"), false, &other); err != nil {
		t.Fatal(err)
	}
	f.iterate()
	state := f.reload().PreingestionState
	want := "BFB recovery target identity is missing or changed: expected Some(MacAddress { bytes: [2, 146, 0, 0, 0, 255] }), " +
		"found Some(MacAddress { bytes: [2, 146, 0, 0, 0, 14] }). Re-run `site-explorer copy-bfb-to-dpu-rshim` to validate the target and retry."
	if state.State != explorermodel.PreingestionFailed || state.Reason != want {
		t.Fatalf("after target validation: %+v", state)
	}
	if got := copier.seen(); len(got) != 0 {
		t.Fatalf("copies started for a changed target: %q", got)
	}
}

func TestBfbPlatformPowercycle(t *testing.T) {
	// The host BMC is the fake BMC; the DPU BMC is the endpoint in recovery.
	copier := &stubCopier{release: make(chan error)}
	f := newFixture(t, "10.92.0.15", "02:92:00:00:00:0f", fixtureOptions{copier: copier})
	host := netip.MustParseAddr("10.92.1.15")
	hostMac, err := nettype.ParseMAC("02:92:00:00:01:0f")
	if err != nil {
		t.Fatal(err)
	}
	seedBmcInterface(t, f.pool, hostMac, host, nil)
	ctx := context.Background()
	// The manager's credential store needs the host BMC's root credentials.
	store := secrets.NewMemoryStore()
	for _, mac := range []nettype.MAC{f.mac, hostMac} {
		key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: mac}}
		if err := store.SetCredentials(ctx, key, secrets.NewCredentials(fakeUser, fakePassword)); err != nil {
			t.Fatal(err)
		}
	}
	hostPort := f.bmc.srv.Listener.Addr().(*net.TCPAddr)
	f.m.connector = PoolConnector{Pool: bmcexplorer.NewActionsPool(store, bmcexplorer.HostAndPort(hostPort.IP.String(), uint16(hostPort.Port)))}

	if err := exploredb.SetPreingestionBfbRecoveryNeeded(ctx, f.pool, f.addr, "operator request", host, true, &f.mac); err != nil {
		t.Fatal(err)
	}
	phase := func(step string, want explorermodel.BfbPlatformPowercyclePhase) {
		t.Helper()
		state := f.reload().PreingestionState
		if state.State != explorermodel.PreingestionBfbPlatformPowercycle || state.BfbPhase != want || state.PostInstall ||
			state.HostBmcIP != host || state.DpuBmcMac == nil || *state.DpuBmcMac != f.mac {
			t.Fatalf("%s: %+v", step, state)
		}
	}

	writes, _ := f.iterate()
	wantWrites(t, writes)
	phase("after BfbRecoveryNeeded", explorermodel.BfbPhasePowerOff)

	writes, _ = f.iterate()
	wantWrites(t, writes, forceOffWrite)
	phase("after power off", explorermodel.BfbPhasePowerOn)

	writes, _ = f.iterate()
	wantWrites(t, writes, powerOnWrite)
	phase("after power on", explorermodel.BfbPhaseWaitingForDpuBmc)

	// The DPU BMC does not answer yet.
	f.bmc.set(func() { f.bmc.status["GET "] = http.StatusServiceUnavailable })
	f.iterate()
	phase("while the DPU BMC is down", explorermodel.BfbPhaseWaitingForDpuBmc)
	f.bmc.set(func() { delete(f.bmc.status, "GET ") })

	// It answers: the copy starts.
	f.iterate()
	if state := f.reload().PreingestionState; state.State != explorermodel.PreingestionBfbCopyInProgress {
		t.Fatalf("after the DPU BMC returned: %+v", state)
	}
	close(copier.release)
}
