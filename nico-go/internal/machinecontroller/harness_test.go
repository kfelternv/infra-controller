package machinecontroller

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The tests run the real controller framework against a real Postgres with
// Core's migrated schema (NICO_GO_TEST_DATABASE_URL, NICO_GO_MIGRATIONS_DIR)
// and, for states that talk Redfish, against machine-a-tron's bmc-mock:
//
//	MC_MOCK_ADDR       host:port of the bmc-mock listener (used as bmc_proxy)
//	MC_MOCK_ENDPOINTS  comma-separated <bmc ip>=<bmc mac> pairs of the mock's BMCs
//
// A mock BMC is rotated to the site-wide password below on first use, as
// site explorer does; the other nico-go mock tests use the same password.

const (
	mockSitePassword    = "Bmcx-Site-Passw0rd!"
	mockFactoryUsername = "root"
	mockFactoryPassword = "factory_password"
)

var (
	dbOnce  sync.Once
	dbPool  *sql.DB
	dbURL   string
	dbError error
)

// testDatabase returns a pool on a fresh database migrated with Core's
// migrations, shared by the package's tests, and its URL.
func testDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	dbOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			dbError = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_machinecontroller_" + hex.EncodeToString(suffix[:])
		if _, dbError = admin.ExecContext(ctx, "CREATE DATABASE "+name); dbError != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			dbError = err
			return
		}
		u.Path = "/" + name
		pool, err := db.Open(ctx, u.String(), 16)
		if err != nil {
			dbError = err
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		if _, dbError = db.Migrate(ctx, pool, dir); dbError != nil {
			return
		}
		dbPool, dbURL = pool, u.String()
	})
	if dbError != nil {
		t.Fatal(dbError)
	}
	return dbPool, dbURL
}

var bg = context.Background()

func ptr[T any](v T) *T { return &v }

// fixture is one test's database, services and site configuration. Change
// f.site before the first f.run to test with other settings.
type fixture struct {
	t     *testing.T
	pool  *sql.DB
	locks *worklock.Handle
	store secrets.CredentialManager
	bmc   *bmcexplorer.ActionsPool
	site  SiteConfig
	dpf   DpfOperations

	ctrl     *Controller
	enqueuer *statecontroller.Enqueuer[machinemodel.HostMachineID]
}

// newFixture returns a fixture whose BMC pool points at a closed local
// port: a state that calls Redfish fails fast with a connection error. Use
// newMockFixture for tests that need the simulated BMCs.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	proxy, err := bmcexplorer.ParseHostPortPair("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	return newFixtureWithProxy(t, proxy, secrets.NewMemoryStore())
}

func newFixtureWithProxy(t *testing.T, proxy *bmcexplorer.HostPortPair, store secrets.CredentialManager) *fixture {
	t.Helper()
	pool, dbURL := testDatabase(t)
	locks, err := worklock.Start(bg, dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(locks.Shutdown)
	f := &fixture{
		t:        t,
		pool:     pool,
		locks:    locks,
		store:    store,
		bmc:      bmcexplorer.NewActionsPool(store, proxy),
		site:     DefaultSiteConfig(),
		enqueuer: statecontroller.NewEnqueuer[machinemodel.HostMachineID](pool, QueuedObjectsTableName),
	}
	return f
}

// controller builds the controller on first use, through the exported
// constructor and the framework's BuildForManualIterations.
func (f *fixture) controller() *Controller {
	f.t.Helper()
	if f.ctrl == nil {
		var suffix [4]byte
		_, _ = rand.Read(suffix[:])
		ctrl, err := NewBuilder(Options{
			Pool:        f.pool,
			Locks:       f.locks,
			ProcessorID: "mc-test-" + hex.EncodeToString(suffix[:]),
			Services:    Services{BMC: f.bmc, Credentials: f.store, Dpf: f.dpf},
			Site:        f.site,
		}).BuildForManualIterations()
		if err != nil {
			f.t.Fatal(err)
		}
		f.ctrl = ctrl
	}
	return f.ctrl
}

// run runs one controller iteration for the host through the real
// framework: the host is queued the way an RPC handler wakes the controller
// (Enqueuer.EnqueueObject), and the processor handles the queue. Only this
// host is queued, so hosts other tests left in the shared database are not
// handled.
func (f *fixture) run(h *testHost) {
	f.t.Helper()
	ctrl := f.controller()
	if _, err := f.enqueuer.EnqueueObject(bg, h.id()); err != nil {
		f.t.Fatal(err)
	}
	ctrl.RunQueuedIterations()
	// A transition queues the host again for the next pass; take that
	// entry out so the next run is exactly one iteration.
	if _, err := f.pool.ExecContext(bg, "DELETE FROM "+QueuedObjectsTableName+" WHERE object_id = $1", h.id().String()); err != nil {
		f.t.Fatal(err)
	}
}

// testHost is a managed host created for a test.
type testHost struct {
	f    *fixture
	host machinemodel.HostMachineID
	dpus []machinemodel.DpuMachineID
	// hostBMC and dpuBMCs are the BMC addresses and MACs of the machines.
	hostBMC bmcEndpoint
	dpuBMCs []bmcEndpoint
}

type bmcEndpoint struct {
	ip  netip.Addr
	mac nettype.MAC
}

func (h *testHost) id() machinemodel.HostMachineID { return h.host }

func newMachineID(t *testing.T, ty machinemodel.MachineType) machinemodel.MachineID {
	t.Helper()
	var hash [32]byte
	_, _ = rand.Read(hash[:])
	return machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, ty)
}

func randomMAC() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	b[0] = b[0]&^1 | 2 // unicast, locally administered
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", b[0], b[1], b[2], b[3], b[4], b[5])
}

var fakeIPCounter struct {
	sync.Mutex
	n uint32
}

// fakeBMC returns a BMC endpoint nothing listens on (TEST-NET-3 with a
// random second half so tests sharing the database do not collide).
func fakeBMC(t *testing.T) bmcEndpoint {
	t.Helper()
	var b [3]byte
	_, _ = rand.Read(b[:])
	ip := netip.AddrFrom4([4]byte{10, 200 + b[0]%50, b[1], b[2]})
	mac, err := nettype.ParseMAC(randomMAC())
	if err != nil {
		t.Fatal(err)
	}
	return bmcEndpoint{ip: ip, mac: mac}
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.ExecContext(bg, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func scalar[T any](f *fixture, query string, args ...any) T {
	f.t.Helper()
	var v T
	if err := f.pool.QueryRowContext(bg, query, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return v
}

func (f *fixture) newSegment() string {
	return scalar[string](f,
		"INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'admin') RETURNING id::text",
		"seg-"+randomMAC(), configversion.Initial())
}

func (f *fixture) addInterface(segment string, machine, attachedDpu any, mac string, primary bool, kind string) string {
	f.t.Helper()
	association := "Machine"
	if machine == nil {
		association = "None"
	}
	return scalar[string](f, `INSERT INTO machine_interfaces
		(machine_id, attached_dpu_machine_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
		VALUES ($1, $2, $3::uuid, $4::macaddr, $5, $6, $7::association_type, $8::interface_type) RETURNING id::text`,
		machine, attachedDpu, segment, mac, primary, "h-"+strings.ToLower(strings.ReplaceAll(mac, ":", "")), association, kind)
}

// addBMC records a BMC the way Core knows one: its machine interface with
// the BMC address (what lookup_bmc_access_info resolves), and, when a
// report is given, its explored endpoint.
func (f *fixture) addBMC(segment string, machine string, ep bmcEndpoint, report *explorermodel.EndpointExplorationReport) {
	f.t.Helper()
	// A simulated BMC is used by one managed host at a time: a later test
	// on the same BMC takes its interface over.
	if n := scalar[int](f, "SELECT count(*) FROM machine_interface_addresses WHERE address = $1::inet", ep.ip.String()); n == 0 {
		iface := f.addInterface(segment, machine, nil, ep.mac.String(), false, "Bmc")
		f.exec("INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1::uuid, $2::inet)", iface, ep.ip.String())
	} else {
		f.exec("UPDATE machine_interfaces SET machine_id = $1 WHERE id = (SELECT interface_id FROM machine_interface_addresses WHERE address = $2::inet)", machine, ep.ip.String())
	}
	if report != nil {
		if n := scalar[int](f, "SELECT count(*) FROM explored_endpoints WHERE address = $1::inet", ep.ip.String()); n == 0 {
			if err := exploredb.Insert(bg, f.pool, ep.ip, report, false); err != nil {
				f.t.Fatal(err)
			}
		}
	}
}

func (f *fixture) addTopology(machine fmt.Stringer, info string, ep bmcEndpoint, firmwareVersion string) {
	f.t.Helper()
	f.exec("INSERT INTO machine_topologies (machine_id, topology) VALUES ($1, $2)", machine.String(),
		fmt.Sprintf(`{"discovery_data":{"Info":%s},"bmc_info":{"ip":%q,"mac":%q,"version":"1","firmware_version":%q}}`,
			info, ep.ip.String(), ep.mac.String(), firmwareVersion))
}

// hostSpec describes the managed host newHost creates.
type hostSpec struct {
	state   machinemodel.ManagedHostState
	hostBMC bmcEndpoint
	dpuBMCs []bmcEndpoint
	// reports are the exploration reports of hostBMC and dpuBMCs, by
	// address; a BMC without one gets a minimal report.
	reports map[netip.Addr]*explorermodel.EndpointExplorationReport
	// dpuFirmware is the DPU BMC firmware version in bmc_info
	// (BmcInfo::supports_bfb_install compares it with 24.10).
	dpuFirmware string
}

func minimalReport() *explorermodel.EndpointExplorationReport {
	return &explorermodel.EndpointExplorationReport{EndpointType: explorermodel.EndpointTypeBmc}
}

// newHost creates a managed host in spec.state with one DPU per
// spec.dpuBMCs through machinedb.Create, wired the way site explorer and
// the machine creator leave it: one host interface per DPU (the first DPU's
// is the primary interface), each DPU's own interface, a topology per
// machine carrying bmc_info, the BMC interfaces with their addresses, and
// the explored endpoints.
func (f *fixture) newHost(spec hostSpec) *testHost {
	f.t.Helper()
	t := f.t
	if spec.dpuFirmware == "" {
		spec.dpuFirmware = "BF-24.07-14"
	}
	h := &testHost{f: f, hostBMC: spec.hostBMC, dpuBMCs: spec.dpuBMCs}
	hostID := newMachineID(t, machinemodel.MachineTypeHost)
	h.host = machinemodel.HostMachineID{MachineID: hostID}
	if _, err := machinedb.Create(bg, f.pool, nil, hostID, spec.state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	segment := f.newSegment()
	report := func(ep bmcEndpoint) *explorermodel.EndpointExplorationReport {
		if r := spec.reports[ep.ip]; r != nil {
			return r
		}
		return minimalReport()
	}
	var hostNics []string
	for i, ep := range spec.dpuBMCs {
		dpuID := newMachineID(t, machinemodel.MachineTypeDpu)
		h.dpus = append(h.dpus, machinemodel.DpuMachineID{MachineID: dpuID})
		if _, err := machinedb.Create(bg, f.pool, nil, dpuID, spec.state, nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatal(err)
		}
		factoryMAC := randomMAC()
		f.addInterface(segment, hostID.String(), dpuID.String(), factoryMAC, i == 0, "Data")
		f.addInterface(segment, dpuID.String(), dpuID.String(), randomMAC(), true, "Data")
		f.addTopology(dpuID, `{"machine_type":"aarch64","tpm_ek_certificate":null,"dpu_info":{"part_number":"900-9D3B6-00CV-AA0","part_description":"BlueField-3","product_version":"1","factory_mac_address":"`+factoryMAC+`","firmware_version":"32.42.1000","firmware_date":"1.1.2026","switches":[]}}`, ep, spec.dpuFirmware)
		f.addBMC(segment, dpuID.String(), ep, report(ep))
		hostNics = append(hostNics, fmt.Sprintf(`{"mac_address":%q,"pci_properties":{"slot":"0000:%02d:00.0"}}`, factoryMAC, i+1))
	}
	if len(spec.dpuBMCs) == 0 {
		f.addInterface(segment, hostID.String(), nil, randomMAC(), true, "Data")
	}
	f.addTopology(hostID, `{"machine_type":"x86_64","tpm_ek_certificate":null,"gpus":[],"network_interfaces":[`+strings.Join(hostNics, ",")+`]}`, spec.hostBMC, "1.0")
	f.addBMC(segment, hostID.String(), spec.hostBMC, report(spec.hostBMC))
	return h
}

// newFakeHost creates a managed host with nDpus DPUs whose BMCs are not
// reachable.
func (f *fixture) newFakeHost(nDpus int, state machinemodel.ManagedHostState) *testHost {
	f.t.Helper()
	spec := hostSpec{state: state, hostBMC: fakeBMC(f.t)}
	for i := 0; i < nDpus; i++ {
		spec.dpuBMCs = append(spec.dpuBMCs, fakeBMC(f.t))
	}
	return f.newHost(spec)
}

// machineIDs returns the host's id and its DPUs' ids.
func (h *testHost) machineIDs() []machinemodel.MachineID {
	out := []machinemodel.MachineID{h.host.MachineID}
	for _, d := range h.dpus {
		out = append(out, d.MachineID)
	}
	return out
}

// setState stores a controller state on the host and its DPUs as entered
// at enteredAt, at the next version number. It is how tests place a host in
// the state under test and how they make a state old enough for a
// configured wait to have passed.
func (h *testHost) setState(state machinemodel.ManagedHostState, enteredAt time.Time) configversion.ConfigVersion {
	h.f.t.Helper()
	current := h.snapshot().HostSnapshot.State.Version
	version := configversion.FromParts(current.VersionNr()+1, enteredAt.UnixMicro())
	stateJSON, err := machinemodel.Marshal(state)
	if err != nil {
		h.f.t.Fatal(err)
	}
	for _, id := range h.machineIDs() {
		h.f.exec("UPDATE machines SET controller_state = $1::jsonb, controller_state_version = $2 WHERE id = $3", string(stateJSON), version.String(), id.String())
	}
	return version
}

// snapshot reloads the managed host the way the controller loads it.
func (h *testHost) snapshot() *Snapshot {
	h.f.t.Helper()
	snap, err := loadSnapshot(bg, h.f.pool, h.host, h.f.site.HostHealth)
	if err != nil {
		h.f.t.Fatal(err)
	}
	if snap == nil {
		h.f.t.Fatalf("host %s has no snapshot", h.host)
	}
	return snap
}

// state returns the persisted controller state and its version.
func (h *testHost) state() (machinemodel.ManagedHostState, configversion.ConfigVersion) {
	s := h.snapshot().HostSnapshot.State
	return s.Value, s.Version
}

func stateJSON(t *testing.T, state machinemodel.ManagedHostState) string {
	t.Helper()
	b, err := machinemodel.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sameJSON(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

// wantState asserts the persisted controller state of the host and of every
// DPU row (try_update_controller_state advances the DPUs with the host).
func (h *testHost) wantState(want machinemodel.ManagedHostState) {
	h.f.t.Helper()
	wantJSON := stateJSON(h.f.t, want)
	for _, id := range h.machineIDs() {
		got := scalar[string](h.f, "SELECT controller_state::text FROM machines WHERE id = $1", id.String())
		if !sameJSON(got, wantJSON) {
			h.f.t.Fatalf("machine %s controller_state = %s, want %s", id, got, wantJSON)
		}
	}
}

// outcome returns the host's persisted controller_state_outcome.
func (h *testHost) outcome() statecontroller.PersistentStateHandlerOutcome {
	h.f.t.Helper()
	var o statecontroller.PersistentStateHandlerOutcome
	if err := h.f.pool.QueryRowContext(bg, "SELECT controller_state_outcome FROM machines WHERE id = $1", h.host.String()).Scan(&o); err != nil {
		h.f.t.Fatalf("controller_state_outcome: %v", err)
	}
	return o
}

// wantOutcome asserts the kind of the persisted outcome and that its
// reason (wait) or error text contains each of contains.
func (h *testHost) wantOutcome(kind string, contains ...string) {
	h.f.t.Helper()
	o := h.outcome()
	text := o.Reason
	if o.Outcome == statecontroller.OutcomeError {
		text = o.Err
	}
	if o.Outcome != kind {
		h.f.t.Fatalf("outcome = %s (%q), want %s", o.Outcome, text, kind)
	}
	for _, c := range contains {
		if !strings.Contains(text, c) {
			h.f.t.Fatalf("outcome %s text = %q, want it to contain %q", kind, text, c)
		}
	}
	if o.SourceRef == nil || o.SourceRef.File == "" {
		h.f.t.Fatalf("outcome %s has no source_ref", kind)
	}
}

// historyStates returns the state JSON of the host's machine_state_history
// rows, oldest first.
func (h *testHost) historyStates() []string {
	h.f.t.Helper()
	rows, err := h.f.pool.QueryContext(bg, "SELECT state::text FROM machine_state_history WHERE object_id = $1 ORDER BY id", h.host.String())
	if err != nil {
		h.f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			h.f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// wantLastHistory asserts the newest history row of the host is want.
func (h *testHost) wantLastHistory(want machinemodel.ManagedHostState) {
	h.f.t.Helper()
	hist := h.historyStates()
	if len(hist) == 0 || !sameJSON(hist[len(hist)-1], stateJSON(h.f.t, want)) {
		h.f.t.Fatalf("history = %v, want the last row to be %s", hist, stateJSON(h.f.t, want))
	}
}

// machine reloads one machine of the managed host from the snapshot.
func (h *testHost) machine(id machinemodel.MachineID) *machinemodel.Machine {
	h.f.t.Helper()
	snap := h.snapshot()
	if snap.HostSnapshot.ID == id {
		return snap.HostSnapshot
	}
	for _, d := range snap.DpuSnapshots {
		if d.ID == id {
			return d
		}
	}
	h.f.t.Fatalf("machine %s is not part of host %s", id, h.host)
	return nil
}

// --- the simulated BMCs -----------------------------------------------------

type mockSite struct {
	proxy   *bmcexplorer.HostPortPair
	store   secrets.CredentialManager
	reports map[netip.Addr]*explorermodel.EndpointExplorationReport
	// hosts are the host BMCs that have DPUs, with their DPU BMCs, paired
	// by the DPU serial numbers the host reports.
	hosts []mockHost
	// skipped are the endpoints that did not explore, with the reason.
	skipped []string
}

type mockHost struct {
	model string
	host  bmcEndpoint
	dpus  []bmcEndpoint
}

var (
	mockOnce sync.Once
	mockData *mockSite
	mockErr  error
)

func rootKey(mac nettype.MAC) secrets.CredentialKey {
	return secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: mac}}
}

// exploreMock explores one mock BMC with the real explorer and leaves its
// root credentials in store. A BMC another test run already rotated
// answers to the site-wide password; a factory-fresh one is ingested and
// rotated by the explorer.
func exploreMock(proxy *bmcexplorer.HostPortPair, store secrets.CredentialManager, ep bmcEndpoint) (*explorermodel.EndpointExplorationReport, error) {
	addr := netip.AddrPortFrom(ep.ip, 443)
	expected := &bmcexplorer.ExpectedEntity{Kind: bmcexplorer.ExpectedMachine, BMCUsername: mockFactoryUsername, BMCPassword: mockFactoryPassword}
	siteKey := secrets.BmcCredentials{CredentialType: secrets.SiteWideRootForVersion(0)}

	// Already rotated?
	rotated := secrets.NewMemoryStore()
	_ = rotated.SetCredentials(bg, siteKey, secrets.NewCredentials("root", mockSitePassword))
	_ = rotated.SetCredentials(bg, rootKey(ep.mac), secrets.NewCredentials("root", mockSitePassword))
	explorer, err := bmcexplorer.New(bmcexplorer.Config{Credentials: rotated, BMCProxy: proxy})
	if err != nil {
		return nil, err
	}
	report, xerr := explorer.ExploreEndpoint(bg, bmcexplorer.Request{BMCAddress: addr, BMCMAC: ep.mac, Expected: expected})
	if xerr == nil {
		return report, store.SetCredentials(bg, rootKey(ep.mac), secrets.NewCredentials("root", mockSitePassword))
	}

	// Factory state: ingest and rotate.
	fresh := secrets.NewMemoryStore()
	_ = fresh.SetCredentials(bg, siteKey, secrets.NewCredentials("root", mockSitePassword))
	explorer, err = bmcexplorer.New(bmcexplorer.Config{Credentials: fresh, BMCProxy: proxy})
	if err != nil {
		return nil, err
	}
	var ferr *explorermodel.EndpointExplorationError
	// A host is ingested with its expected-machine factory credentials; a
	// DPU has no expected entity and is ingested with its hardware default
	// (bmcexplorer's mock test classifies them the same way).
attempts:
	for _, want := range []*bmcexplorer.ExpectedEntity{expected, nil} {
		for attempt := 0; attempt < 2; attempt++ {
			// A BlueField-4 needs a second pass (the mock has no `service`
			// account); see bmcexplorer's mock test.
			report, ferr = explorer.ExploreEndpoint(bg, bmcexplorer.Request{BMCAddress: addr, BMCMAC: ep.mac, Expected: want})
			if ferr == nil {
				break attempts
			}
		}
	}
	if ferr != nil {
		return nil, fmt.Errorf("%s: rotated: %v; factory: %v", ep.ip, xerr, ferr)
	}
	creds, err := fresh.GetCredentials(bg, rootKey(ep.mac))
	if err != nil || creds == nil {
		return nil, fmt.Errorf("%s: no root credentials after ingestion: %v", ep.ip, err)
	}
	return report, store.SetCredentials(bg, rootKey(ep.mac), *creds)
}

// mock explores the simulated BMCs once per test process and pairs hosts
// with their DPUs.
func mock(t *testing.T) *mockSite {
	t.Helper()
	addr, list := os.Getenv("MC_MOCK_ADDR"), os.Getenv("MC_MOCK_ENDPOINTS")
	if addr == "" || list == "" {
		t.Skip("MC_MOCK_ADDR and MC_MOCK_ENDPOINTS are not set; skipping the bmc-mock test")
	}
	mockOnce.Do(func() {
		proxy, err := bmcexplorer.ParseHostPortPair(addr)
		if err != nil {
			mockErr = err
			return
		}
		site := &mockSite{proxy: proxy, store: secrets.NewMemoryStore(), reports: map[netip.Addr]*explorermodel.EndpointExplorationReport{}}
		bySerial := map[string]bmcEndpoint{}
		var endpoints []bmcEndpoint
		for _, pair := range strings.Split(list, ",") {
			ipText, macText, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok {
				mockErr = fmt.Errorf("MC_MOCK_ENDPOINTS entry %q is not <ip>=<mac>", pair)
				return
			}
			ip, err := netip.ParseAddr(ipText)
			if err != nil {
				mockErr = err
				return
			}
			mac, err := nettype.ParseMAC(macText)
			if err != nil {
				mockErr = err
				return
			}
			ep := bmcEndpoint{ip: ip, mac: mac}
			report, err := exploreMock(proxy, site.store, ep)
			if err != nil {
				// Not every simulated BMC explores cleanly (switches, power
				// shelves, re-leased addresses); those are not used.
				site.skipped = append(site.skipped, err.Error())
				continue
			}
			site.reports[ip] = report
			endpoints = append(endpoints, ep)
			if serial, ok := report.DpuPairingSerialNumber(); ok {
				bySerial[serial] = ep
			}
		}
		for _, ep := range endpoints {
			report := site.reports[ep.ip]
			if report.IsDpu() {
				continue
			}
			h := mockHost{host: ep}
			if len(report.Systems) > 0 && report.Systems[0].Model != nil {
				h.model = *report.Systems[0].Model
			}
			seen := map[netip.Addr]bool{}
			var serials []*string
			for _, s := range report.Systems {
				for _, dev := range s.PCIeDevices {
					serials = append(serials, dev.SerialNumber)
				}
			}
			for _, c := range report.Chassis {
				for _, a := range c.NetworkAdapters {
					serials = append(serials, a.SerialNumber)
				}
			}
			for _, serial := range serials {
				if serial == nil {
					continue
				}
				if dpu, ok := bySerial[strings.TrimSpace(*serial)]; ok && !seen[dpu.ip] {
					seen[dpu.ip] = true
					h.dpus = append(h.dpus, dpu)
				}
			}
			if len(h.dpus) > 0 {
				site.hosts = append(site.hosts, h)
			}
		}
		mockData = site
	})
	if mockErr != nil {
		t.Fatal(mockErr)
	}
	return mockData
}

// newMockFixture returns a fixture whose BMC pool reaches the simulated
// BMCs with the credentials the exploration stored.
func newMockFixture(t *testing.T) (*fixture, *mockSite) {
	t.Helper()
	site := mock(t)
	return newFixtureWithProxy(t, site.proxy, site.store), site
}

// mockHostWithDpus returns a simulated host with exactly nDpus DPUs whose
// system model contains model ("" for any). index picks among the matches,
// so tests that change BMC state can use different hosts.
func (s *mockSite) mockHostWithDpus(t *testing.T, model string, nDpus, index int) mockHost {
	t.Helper()
	var matches []mockHost
	for _, h := range s.hosts {
		if len(h.dpus) == nDpus && strings.Contains(h.model, model) {
			matches = append(matches, h)
		}
	}
	if len(matches) == 0 {
		t.Skipf("the bmc-mock has no host with %d DPUs and model %q (hosts: %+v)", nDpus, model, s.hosts)
	}
	return matches[index%len(matches)]
}

// newMockHost creates a managed host in state on a simulated host and its
// DPUs, with their real exploration reports as explored endpoints.
func (f *fixture) newMockHost(site *mockSite, mh mockHost, state machinemodel.ManagedHostState) *testHost {
	f.t.Helper()
	return f.newHost(hostSpec{state: state, hostBMC: mh.host, dpuBMCs: mh.dpus, reports: site.reports})
}

// bmcClient returns a Redfish client for a simulated BMC, for a test to
// set up or read back BMC state.
func (f *fixture) bmcClient(ep bmcEndpoint) *bmcexplorer.Actions {
	f.t.Helper()
	client, err := f.bmc.ClientByMAC(bg, netip.AddrPortFrom(ep.ip, 443), ep.mac)
	if err != nil {
		f.t.Fatalf("BMC client for %s: %v", ep.ip, err)
	}
	return client
}
