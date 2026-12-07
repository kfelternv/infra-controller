package powershelfcontroller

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
	"strings"
	"sync"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The tests run the real controller framework against a real Postgres with
// Core's migrated schema (NICO_GO_TEST_DATABASE_URL, NICO_GO_MIGRATIONS_DIR).
// The package creates its own database, named with a `ps_` prefix and a
// random suffix, so runs of other packages on the same server do not
// collide with it.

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
		name := "ps_nico_go_powershelfcontroller_" + hex.EncodeToString(suffix[:])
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

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomMAC() nettype.MAC {
	var b [6]byte
	_, _ = rand.Read(b[:])
	b[0] = b[0]&^1 | 2 // unicast, locally administered
	return nettype.MAC(b)
}

// testShelfID is the id machinecreator derives for a rack power shelf
// (PowerShelfIDFromHardwareInfo) from a serial.
func testShelfID(serial string) explorermodel.PowerShelfID {
	return explorermodel.PowerShelfIDFromHardwareInfo(serial, "NVIDIA", "PowerShelf")
}

// fixture is one test's database and services. Change f.services and
// f.config before the first f.run to test with other settings.
type fixture struct {
	t        *testing.T
	pool     *sql.DB
	locks    *worklock.Handle
	store    *secrets.MemoryCredentialStore
	services Services
	config   Config

	ctrl     *Controller
	enqueuer *statecontroller.Enqueuer[explorermodel.PowerShelfID]
}

// newFixture returns a fixture for a site without a component manager
// (Services.ComponentManager nil). Its BMC pool points at a closed local
// port: a state that calls Redfish fails fast with a connection error.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool, dbURL := testDatabase(t)
	locks, err := worklock.Start(bg, dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(locks.Shutdown)
	proxy, err := bmcexplorer.ParseHostPortPair("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	store := secrets.NewMemoryStore()
	return &fixture{
		t:        t,
		pool:     pool,
		locks:    locks,
		store:    store,
		services: Services{Credentials: store, BMC: bmcexplorer.NewActionsPool(store, proxy)},
		config:   DefaultConfig(),
		enqueuer: statecontroller.NewEnqueuer[explorermodel.PowerShelfID](pool, QueuedObjectsTableName),
	}
}

// controller builds the controller on first use, through the exported
// constructor and the framework's BuildForManualIterations.
func (f *fixture) controller() *Controller {
	f.t.Helper()
	if f.ctrl == nil {
		ctrl, err := NewBuilder(Options{
			Pool:        f.pool,
			Locks:       f.locks,
			ProcessorID: "ps-test-" + randomHex(4),
			Services:    f.services,
			Config:      f.config,
		}).BuildForManualIterations()
		if err != nil {
			f.t.Fatal(err)
		}
		f.ctrl = ctrl
	}
	return f.ctrl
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

// testShelf is a power shelf created for a test.
type testShelf struct {
	f      *fixture
	id     explorermodel.PowerShelfID
	bmcMac nettype.MAC
	bmcIP  netip.Addr
}

// shelfSpec describes the power shelf newShelf creates.
type shelfSpec struct {
	// state is the controller state to park the shelf in; the zero value
	// leaves the Initializing state power_shelf::create stores.
	state ControllerState
	// rack associates the shelf with a rack id (no racks row is created).
	rack string
	// bmc gives the shelf a Bmc machine interface with an address, which
	// the load query resolves into bmc_info.
	bmc bool
	// noBmcMac leaves power_shelves.bmc_mac_address NULL.
	noBmcMac bool
}

// newShelf creates a power shelf the way machinecreator does: the INSERT of
// power_shelf::create with `{"state":"initializing"}`, and, for spec.bmc,
// the BMC machine interface associated with the shelf.
func (f *fixture) newShelf(spec shelfSpec) *testShelf {
	f.t.Helper()
	serial := "ps-" + randomHex(8)
	s := &testShelf{f: f, id: testShelfID(serial), bmcMac: randomMAC()}
	var bmcMac, rack any
	if !spec.noBmcMac {
		bmcMac = s.bmcMac.HW()
	}
	if spec.rack != "" {
		rack = spec.rack
	}
	if !spec.noBmcMac {
		// power_shelves.bmc_mac_address references the expected power
		// shelf (expected_power_shelf::create's columns).
		f.exec(`INSERT INTO expected_power_shelves (bmc_mac_address, bmc_username, bmc_password, serial_number)
			VALUES ($1::macaddr, 'root', 'factory', $2)`, s.bmcMac.String(), serial)
	}
	query := "INSERT INTO power_shelves (id, name, config, controller_state, controller_state_version, bmc_mac_address, description, labels, version, rack_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id"
	scalar[string](f, query, s.id.String(), serial, `{"name":"`+serial+`","capacity":100,"voltage":240}`, `{"state":"initializing"}`,
		configversion.Initial(), bmcMac, "", "{}", configversion.Initial(), rack)
	if spec.bmc {
		var b [3]byte
		_, _ = rand.Read(b[:])
		s.bmcIP = netip.AddrFrom4([4]byte{10, 200 + b[0]%50, b[1], b[2]})
		segment := scalar[string](f,
			"INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'admin') RETURNING id::text",
			"seg-"+randomHex(6), configversion.Initial())
		iface := scalar[string](f, `INSERT INTO machine_interfaces
			(power_shelf_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
			VALUES ($1, $2::uuid, $3::macaddr, false, $4, 'PowerShelf'::association_type, 'Bmc'::interface_type) RETURNING id::text`,
			s.id.String(), segment, s.bmcMac.String(), "h-"+strings.ReplaceAll(s.bmcMac.String(), ":", ""))
		f.exec("INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1::uuid, $2::inet)", iface, s.bmcIP.String())
	}
	if spec.state.State != "" {
		s.park(spec.state)
	}
	return s
}

// park stores a controller state directly, as the Rust tests do with
// try_update_controller_state.
func (s *testShelf) park(state ControllerState) {
	s.f.t.Helper()
	b, err := state.MarshalJSON()
	if err != nil {
		s.f.t.Fatal(err)
	}
	s.f.exec("UPDATE power_shelves SET controller_state = $1, controller_state_version = $2 WHERE id = $3", string(b), configversion.Initial(), s.id.String())
}

// run runs one controller iteration for the shelf through the real
// framework: the shelf is queued the way an RPC handler wakes the
// controller (Enqueuer.EnqueueObject) and the processor handles the queue.
// Only this shelf is queued, so shelves other tests left in the shared
// database are not handled.
func (s *testShelf) run() {
	s.f.t.Helper()
	ctrl := s.f.controller()
	if _, err := s.f.enqueuer.EnqueueObject(bg, s.id); err != nil {
		s.f.t.Fatal(err)
	}
	ctrl.RunQueuedIterations()
	// A transition queues the shelf again for the next pass; take that
	// entry out so the next run is exactly one iteration.
	s.f.exec("DELETE FROM "+QueuedObjectsTableName+" WHERE object_id = $1", s.id.String())
}

// load reloads the persisted shelf through the controller's IO. nil means
// the row is gone.
func (s *testShelf) load() *PowerShelf {
	s.f.t.Helper()
	shelf, err := (&IO{}).LoadObjectState(bg, s.f.pool, s.id)
	if err != nil {
		s.f.t.Fatal(err)
	}
	return shelf
}

// state is the persisted controller state as JSON text.
func (s *testShelf) state() string {
	s.f.t.Helper()
	shelf := s.load()
	if shelf == nil {
		s.f.t.Fatalf("power shelf %s does not exist", s.id)
	}
	b, err := shelf.ControllerState.Value.MarshalJSON()
	if err != nil {
		s.f.t.Fatal(err)
	}
	return string(b)
}

// expectState runs one iteration and requires the persisted state after it.
func (s *testShelf) expectState(want ControllerState) *PowerShelf {
	s.f.t.Helper()
	s.run()
	b, err := want.MarshalJSON()
	if err != nil {
		s.f.t.Fatal(err)
	}
	if got := s.state(); got != string(b) {
		shelf := s.load()
		s.f.t.Fatalf("state after the iteration is %s, want %s (outcome %v)", got, b, shelf.ControllerStateOutcome)
	}
	return s.load()
}

// outcome is the persisted outcome of the last iteration.
func (s *testShelf) outcome() statecontroller.PersistentStateHandlerOutcome {
	s.f.t.Helper()
	shelf := s.load()
	if shelf == nil || shelf.ControllerStateOutcome == nil {
		s.f.t.Fatalf("power shelf %s has no outcome", s.id)
	}
	return *shelf.ControllerStateOutcome
}

func (s *testShelf) expectOutcome(kind string) statecontroller.PersistentStateHandlerOutcome {
	s.f.t.Helper()
	o := s.outcome()
	if o.Outcome != kind {
		s.f.t.Fatalf("outcome is %v, want %s", o, kind)
	}
	return o
}

func (s *testShelf) expectWait(reason string) {
	s.f.t.Helper()
	if o := s.expectOutcome(statecontroller.OutcomeWait); o.Reason != reason {
		s.f.t.Fatalf("wait reason is %q, want %q", o.Reason, reason)
	}
}

func (s *testShelf) expectError(text string) {
	s.f.t.Helper()
	if o := s.expectOutcome(statecontroller.OutcomeError); o.Err != text {
		s.f.t.Fatalf("error is %q, want %q", o.Err, text)
	}
}

// history is the states recorded in power_shelf_state_history, oldest first.
func (s *testShelf) history() []string {
	s.f.t.Helper()
	records, err := statecontroller.StateHistoryForObject(bg, s.f.pool, statecontroller.PowerShelfStateHistory, s.id.String())
	if err != nil {
		s.f.t.Fatal(err)
	}
	out := []string{}
	for _, r := range records {
		var state ControllerState
		if err := json.Unmarshal([]byte(r.State), &state); err != nil {
			s.f.t.Fatal(err)
		}
		b, _ := state.MarshalJSON()
		out = append(out, string(b))
	}
	return out
}

func (s *testShelf) markDeleted() {
	s.f.t.Helper()
	// power_shelf::mark_as_deleted
	s.f.exec("UPDATE power_shelves SET deleted = now() WHERE id = $1", s.id.String())
}

// requestMaintenance publishes a maintenance request as
// power_shelf::set_power_shelf_maintenance_requested does through
// cm_action::set_maintenance: a cm_actions row keyed by the request's
// requested_at text, and the request on the shelf. It returns the action id.
func (s *testShelf) requestMaintenance(initiator string, operation MaintenanceOperation, requestedAt string) string {
	s.f.t.Helper()
	op, err := operation.MarshalJSON()
	if err != nil {
		s.f.t.Fatal(err)
	}
	actionID := scalar[string](s.f,
		"INSERT INTO cm_actions (id, power_shelf_id, request_key, metadata) VALUES (gen_random_uuid(), $1, $2, $3) RETURNING id::text",
		s.id.String(), requestedAt, `{"trace_id":"0af7651916cd43dd8448eb211c80319c"}`)
	s.f.exec("UPDATE power_shelves SET power_shelf_maintenance_requested = $2 WHERE id = $1", s.id.String(),
		fmt.Sprintf(`{"requested_at":%q,"initiator":%q,"operation":%s}`, requestedAt, initiator, op))
	return actionID
}

// requestReprovisioning is power_shelf::set_power_shelf_reprovisioning_requested.
func (s *testShelf) requestReprovisioning(initiator, requestedAt, activities string) {
	s.f.t.Helper()
	s.f.exec("UPDATE power_shelves SET power_shelf_reprovisioning_requested = $1 WHERE id = $2",
		fmt.Sprintf(`{"requested_at":%q,"initiator":%q,"activities":%s}`, requestedAt, initiator, activities), s.id.String())
}

// fakePowerShelfManager is a component manager backend for the branches
// that run with one configured.
type fakePowerShelfManager struct {
	mu            sync.Mutex
	controlCalls  []PowerAction
	controlResult []PowerShelfComponentResult
	controlErr    error
	stateCalls    int
	stateResult   []ComponentPowerStateResult
	stateErr      error
	endpoints     []PowerShelfEndpoint
}

func (m *fakePowerShelfManager) Name() string { return "fake" }

func (m *fakePowerShelfManager) PowerControl(_ context.Context, endpoints []PowerShelfEndpoint, action PowerAction) ([]PowerShelfComponentResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.controlCalls = append(m.controlCalls, action)
	m.endpoints = append(m.endpoints, endpoints...)
	return m.controlResult, m.controlErr
}

func (m *fakePowerShelfManager) GetPowerState(_ context.Context, endpoints []PowerShelfEndpoint) ([]ComponentPowerStateResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateCalls++
	m.endpoints = append(m.endpoints, endpoints...)
	return m.stateResult, m.stateErr
}

type fakeComponentManager struct{ shelf *fakePowerShelfManager }

func (m fakeComponentManager) PowerShelf() PowerShelfManager { return m.shelf }
