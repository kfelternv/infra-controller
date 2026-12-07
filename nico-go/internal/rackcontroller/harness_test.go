package rackcontroller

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

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The database tests run the real controller framework against a real
// Postgres with Core's migrated schema (NICO_GO_TEST_DATABASE_URL,
// NICO_GO_MIGRATIONS_DIR). They create one database named rk_<random> per
// test binary run and leave it in place.

var (
	dbOnce  sync.Once
	dbPool  *sql.DB
	dbURL   string
	dbError error
)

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
		name := "rk_rackcontroller_" + tag()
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

func tag() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func randomMAC() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	b[0] = b[0]&^1 | 2
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", b[0], b[1], b[2], b[3], b[4], b[5])
}

func randomIP() netip.Addr {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return netip.AddrFrom4([4]byte{10, 100 + b[0]%100, b[1], b[2]})
}

// testProfile is the rack profile the tests use: 2 compute trays, 2
// switches, 1 power shelf.
const testProfile = "RK_TEST"

// fixture is one test's database, services and site configuration. Change
// f.site or f.services before the first f.run to test with other settings.
type fixture struct {
	t        *testing.T
	pool     *sql.DB
	locks    *worklock.Handle
	site     SiteConfig
	services Services

	ctrl     *Controller
	enqueuer *statecontroller.Enqueuer[ID]
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool, dbURL := testDatabase(t)
	locks, err := worklock.Start(bg, dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(locks.Shutdown)
	site := DefaultSiteConfig()
	site.RackProfiles[testProfile] = RackProfile{RackCapabilities: RackCapabilitiesSet{
		Compute:    RackCapability{Count: 2},
		Switch:     RackCapability{Count: 2},
		PowerShelf: RackCapability{Count: 1},
	}}
	return &fixture{
		t:        t,
		pool:     pool,
		locks:    locks,
		site:     site,
		enqueuer: statecontroller.NewEnqueuer[ID](pool, QueuedObjectsTableName),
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
			ProcessorID: "rk-test-" + tag(),
			Services:    f.services,
			Config:      DefaultConfig(),
			Site:        f.site,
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

// testRack is a rack row created for a test.
type testRack struct {
	f  *fixture
	id ID
}

const defaultRackConfig = `{"ingestion_in_progress":false,"reprovision_requested":false,"topology_changed":false,"maintenance_requested":null,"maintenance_termination_requested":false}`

// newRack inserts a rack in state with the test profile (profile "" is no
// rack_profile_id) and the given config JSON ("" is the default config).
func (f *fixture) newRack(profile string, state State, config string) *testRack {
	f.t.Helper()
	r := &testRack{f: f, id: ID("rk-" + tag())}
	var profileID any
	if profile != "" {
		profileID = profile
	}
	if config == "" {
		config = defaultRackConfig
	}
	raw, err := MarshalState(state)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO racks (id, rack_profile_id, config, controller_state, controller_state_version, version)
		VALUES ($1, $2, $3::jsonb, $4::jsonb, $5, $6)`,
		r.id.String(), profileID, config, string(raw), configversion.Initial(), configversion.Initial())
	return r
}

// run runs one controller iteration for the rack through the real
// framework: the rack is queued the way an RPC handler wakes the controller
// and the processor handles the queue. Only this rack is queued, so racks
// other tests left in the shared database are not handled.
func (r *testRack) run() *Rack {
	f := r.f
	f.t.Helper()
	ctrl := f.controller()
	if _, err := f.enqueuer.EnqueueObject(bg, r.id); err != nil {
		f.t.Fatal(err)
	}
	ctrl.RunQueuedIterations()
	// A transition queues the rack again for the next pass; take that entry
	// out so the next run is exactly one iteration.
	f.exec("DELETE FROM "+QueuedObjectsTableName+" WHERE object_id = $1", r.id.String())
	return r.load()
}

// load reads the persisted rack row.
func (r *testRack) load() *Rack {
	r.f.t.Helper()
	racks, err := FindByID(bg, r.f.pool, r.id)
	if err != nil {
		r.f.t.Fatal(err)
	}
	if len(racks) != 1 {
		r.f.t.Fatalf("rack %s: %d rows", r.id, len(racks))
	}
	return racks[0]
}

func (r *testRack) setState(state State) {
	r.f.t.Helper()
	raw, err := MarshalState(state)
	if err != nil {
		r.f.t.Fatal(err)
	}
	r.f.exec("UPDATE racks SET controller_state = $1::jsonb WHERE id = $2", string(raw), r.id.String())
}

func (r *testRack) setConfig(config string) {
	r.f.t.Helper()
	r.f.exec("UPDATE racks SET config = $1::jsonb WHERE id = $2", config, r.id.String())
}

// wantState checks the persisted state.
func (r *testRack) wantState(got *Rack, want State) {
	r.f.t.Helper()
	if !reflect.DeepEqual(got.ControllerState.Value, want) {
		r.f.t.Fatalf("rack state %s, want %s (outcome %+v)", got.ControllerState.Value, want, got.ControllerStateOutcome)
	}
}

// wantWait checks the persisted outcome is a wait with reason.
func (r *testRack) wantWait(got *Rack, reason string) {
	r.f.t.Helper()
	o := got.ControllerStateOutcome
	if o == nil || o.Outcome != statecontroller.OutcomeWait || o.Reason != reason {
		r.f.t.Fatalf("outcome %+v, want wait %q", o, reason)
	}
}

// wantOutcome checks the kind of the persisted outcome.
func (r *testRack) wantOutcome(got *Rack, kind string) {
	r.f.t.Helper()
	if o := got.ControllerStateOutcome; o == nil || o.Outcome != kind {
		r.f.t.Fatalf("outcome %+v, want %s", o, kind)
	}
}

// wantError checks the persisted outcome is exactly the error text.
func (r *testRack) wantError(got *Rack, text string) {
	r.f.t.Helper()
	o := got.ControllerStateOutcome
	if o == nil || o.Outcome != statecontroller.OutcomeError || o.Err != text {
		r.f.t.Fatalf("outcome %+v, want error %q", o, text)
	}
}

// history returns the rack's state history as JSON values.
func (r *testRack) history() []string {
	r.f.t.Helper()
	records, err := statecontroller.StateHistoryForObject(bg, r.f.pool, statecontroller.RackStateHistory, r.id.String())
	if err != nil {
		r.f.t.Fatal(err)
	}
	out := make([]string, len(records))
	for i, rec := range records {
		out[i] = rec.State
	}
	return out
}

// addSwitch inserts a switch of the rack with the controller state JSON.
func (r *testRack) addSwitch(controllerState string) string {
	r.f.t.Helper()
	id := "rk-sw-" + tag()
	r.f.exec(`INSERT INTO switches (id, name, config, controller_state, rack_id)
		VALUES ($1, $1, $2::jsonb, $3::jsonb, $4)`,
		id, `{"name":"`+id+`","enable_nmxc":false,"fabric_manager_config":null}`, controllerState, r.id.String())
	return id
}

func (r *testRack) setSwitchState(id, controllerState string) {
	r.f.t.Helper()
	r.f.exec("UPDATE switches SET controller_state = $1::jsonb WHERE id = $2", controllerState, id)
}

// addPowerShelf inserts a power shelf of the rack with the controller state
// JSON.
func (r *testRack) addPowerShelf(controllerState string) string {
	r.f.t.Helper()
	id := "rk-ps-" + tag()
	r.f.exec(`INSERT INTO power_shelves (id, name, config, controller_state, rack_id)
		VALUES ($1, $1, $2::jsonb, $3::jsonb, $4)`,
		id, `{"name":"`+id+`","capacity":100,"voltage":240}`, controllerState, r.id.String())
	return id
}

// addMachine creates a host machine through machinedb.Create and puts it in
// the rack.
func (r *testRack) addMachine() machinemodel.MachineID {
	f := r.f
	f.t.Helper()
	var hash [32]byte
	_, _ = rand.Read(hash[:])
	id := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, machinemodel.MachineTypeHost)
	if _, err := machinedb.Create(bg, f.pool, nil, id, machinemodel.ManagedHostStateReady{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		f.t.Fatal(err)
	}
	f.exec("UPDATE machines SET rack_id = $1 WHERE id = $2", r.id.String(), id.String())
	return id
}

func (f *fixture) setLabels(machine machinemodel.MachineID, labels map[string]string) {
	f.t.Helper()
	raw, _ := json.Marshal(labels)
	f.exec("UPDATE machines SET labels = $1::jsonb WHERE id = $2", string(raw), machine.String())
}

func (f *fixture) labels(machine machinemodel.MachineID) map[string]string {
	f.t.Helper()
	raw := scalar[string](f, "SELECT labels::text FROM machines WHERE id = $1", machine.String())
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// addSwitchBMC gives a switch a BMC interface with an address and an
// explored endpoint that reports the firmware versions.
func (f *fixture) addSwitchBMC(switchID string, versions map[string]string) netip.Addr {
	f.t.Helper()
	segment := scalar[string](f,
		"INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'underlay') RETURNING id::text",
		"rk-seg-"+tag(), configversion.Initial())
	mac := randomMAC()
	iface := scalar[string](f, `INSERT INTO machine_interfaces
		(switch_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
		VALUES ($1, $2::uuid, $3::macaddr, true, $4, 'Switch'::association_type, 'Bmc'::interface_type) RETURNING id::text`,
		switchID, segment, mac, "rk-"+strings.ToLower(strings.ReplaceAll(mac, ":", "")))
	ip := randomIP()
	f.exec("INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1::uuid, $2::inet)", iface, ip.String())
	f.setFirmware(ip, versions, true)
	return ip
}

// setFirmware writes the explored endpoint of a BMC address.
func (f *fixture) setFirmware(ip netip.Addr, versions map[string]string, insert bool) {
	f.t.Helper()
	report := firmwareReport(versions)
	if insert {
		if err := exploredb.Insert(bg, f.pool, ip, report, false); err != nil {
			f.t.Fatal(err)
		}
		return
	}
	raw, err := json.Marshal(report)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec("UPDATE explored_endpoints SET exploration_report = $1::json WHERE address = $2::inet", string(raw), ip.String())
}
