package switchcontroller

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The tests run the real controller framework against a real Postgres with
// Core's migrated schema (NICO_GO_TEST_DATABASE_URL, NICO_GO_MIGRATIONS_DIR).
// The component manager is a scripted fake: no backend is ported.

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
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_switchcontroller_" + hex.EncodeToString(suffix[:])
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

// fakeManager is a scripted componentmanager.Manager that records calls.
type fakeManager struct {
	supportsRotation bool
	calls            []string

	slotAndTray   []componentmanager.SwitchSlotAndTrayResult
	disableErr    error
	disableStatus componentmanager.SwitchMtlsDisableJobStatus
	certStatus    componentmanager.ConfigureSwitchCertificateJobStatus
	rotationErr   error
	rotationState componentmanager.SwitchPasswordRotationState
	rotationPollE error
	// lastEndpoint and lastPassword are EnsureSwitchPasswordRotation's.
	lastEndpoint componentmanager.SwitchEndpoint
	lastPassword string
	lastServices []int32
	jobs         int
}

func (m *fakeManager) job(prefix string) string {
	m.jobs++
	return fmt.Sprintf("%s-%d", prefix, m.jobs)
}
func (m *fakeManager) NvSwitchName() string           { return "fake" }
func (m *fakeManager) SupportsPasswordRotation() bool { return m.supportsRotation }
func (m *fakeManager) GetSlotAndTray(_ context.Context, e []componentmanager.SwitchEndpoint) ([]componentmanager.SwitchSlotAndTrayResult, error) {
	m.calls = append(m.calls, "GetSlotAndTray")
	return m.slotAndTray, nil
}
func (m *fakeManager) ConfigureSwitchCertificate(_ context.Context, _ componentmanager.SwitchEndpoint, _ *string, services []int32) (string, error) {
	m.calls = append(m.calls, "ConfigureSwitchCertificate")
	m.lastServices = services
	return m.job("cert"), nil
}
func (m *fakeManager) GetConfigureSwitchCertificateJobStatus(_ context.Context, jobID string) (componentmanager.ConfigureSwitchCertificateJobStatus, error) {
	m.calls = append(m.calls, "GetConfigureSwitchCertificateJobStatus "+jobID)
	return m.certStatus, nil
}
func (m *fakeManager) BatchDisableSwitchMtls(_ context.Context, _ []componentmanager.SwitchEndpoint, _ []int32) (string, error) {
	m.calls = append(m.calls, "BatchDisableSwitchMtls")
	if m.disableErr != nil {
		return "", m.disableErr
	}
	return m.job("disable"), nil
}
func (m *fakeManager) GetDisableSwitchMtlsJobStatus(_ context.Context, jobID string) (componentmanager.SwitchMtlsDisableJobStatus, error) {
	m.calls = append(m.calls, "GetDisableSwitchMtlsJobStatus "+jobID)
	return m.disableStatus, nil
}
func (m *fakeManager) EnsureSwitchPasswordRotation(_ context.Context, e componentmanager.SwitchEndpoint, password string) (string, error) {
	m.calls = append(m.calls, "EnsureSwitchPasswordRotation")
	m.lastEndpoint, m.lastPassword = e, password
	if m.rotationErr != nil {
		return "", m.rotationErr
	}
	return m.job("rotate"), nil
}
func (m *fakeManager) GetSwitchPasswordRotationJobStatus(_ context.Context, jobID string) (componentmanager.SwitchPasswordRotationState, error) {
	m.calls = append(m.calls, "GetSwitchPasswordRotationJobStatus "+jobID)
	return m.rotationState, m.rotationPollE
}

type fixture struct {
	t        *testing.T
	pool     *sql.DB
	locks    *worklock.Handle
	store    *secrets.MemoryCredentialStore
	manager  *fakeManager // nil is Core without a component manager
	ctrl     *Controller
	enqueuer *statecontroller.Enqueuer[ID]
}

func newFixture(t *testing.T, manager *fakeManager) *fixture {
	t.Helper()
	pool, dbURL := testDatabase(t)
	locks, err := worklock.Start(bg, dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(locks.Shutdown)
	return &fixture{t: t, pool: pool, locks: locks, store: secrets.NewMemoryStore(), manager: manager,
		enqueuer: statecontroller.NewEnqueuer[ID](pool, QueuedObjectsTableName)}
}

func (f *fixture) controller() *Controller {
	f.t.Helper()
	if f.ctrl == nil {
		services := Services{Credentials: f.store}
		if f.manager != nil {
			services.ComponentManager = f.manager
		}
		ctrl, err := NewBuilder(Options{
			Pool: f.pool, Locks: f.locks, ProcessorID: "sw-test-" + tag(),
			Services: services, Config: DefaultConfig(),
		}).BuildForManualIterations()
		if err != nil {
			f.t.Fatal(err)
		}
		f.ctrl = ctrl
	}
	return f.ctrl
}

// run runs one controller iteration for the switch through the framework.
func (f *fixture) run(id ID) {
	f.t.Helper()
	ctrl := f.controller()
	if _, err := f.enqueuer.EnqueueObject(bg, id); err != nil {
		f.t.Fatal(err)
	}
	ctrl.RunQueuedIterations()
	f.exec("DELETE FROM "+QueuedObjectsTableName+" WHERE object_id = $1", id.String())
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

func tag() string {
	var b [5]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func randomMAC() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	b[0] = b[0]&^1 | 2
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", b[0], b[1], b[2], b[3], b[4], b[5])
}

func randomIP() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("10.%d.%d.%d", 100+b[0]%100, b[1], b[2])
}

// testSwitch is a switch row with its expected switch.
type testSwitch struct {
	f       *fixture
	id      ID
	bmcMac  string
	nvosMac string
	nvosIP  string
	// nvosIface is the NVOS machine interface, "" until addInterfaces.
	nvosIface string
}

type switchOptions struct {
	state        State
	rackID       *string
	nvosUsername *string
	nvosPassword *string
	// noBmcMac creates a switch without bmc_mac_address (and no expected
	// switch).
	noBmcMac bool
}

func (f *fixture) newSwitch(o switchOptions) *testSwitch {
	f.t.Helper()
	s := &testSwitch{f: f, id: ID("sw-" + tag()), bmcMac: randomMAC(), nvosMac: randomMAC(), nvosIP: randomIP()}
	var bmcMac any
	if !o.noBmcMac {
		bmcMac = s.bmcMac
		f.exec(`INSERT INTO expected_switches (serial_number, bmc_mac_address, bmc_username, bmc_password, nvos_username, nvos_password, rack_id)
			VALUES ($1, $2::macaddr, 'admin', 'pw', $3, $4, $5)`, "SN"+tag(), s.bmcMac, o.nvosUsername, o.nvosPassword, o.rackID)
		f.exec(`INSERT INTO expected_switch_nvos_interfaces (mac_address, bmc_mac_address, is_primary) VALUES ($1::macaddr, $2::macaddr, true)`,
			s.nvosMac, s.bmcMac)
	}
	if o.state.Kind == "" {
		o.state = State{Kind: StateCreated}
	}
	raw, err := json.Marshal(o.state)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO switches (id, name, config, controller_state, bmc_mac_address, rack_id)
		VALUES ($1, $1, $2::jsonb, $3::jsonb, $4::macaddr, $5)`,
		s.id.String(), `{"name":"`+s.id.String()+`","enable_nmxc":false,"fabric_manager_config":null}`, string(raw), bmcMac, o.rackID)
	return s
}

// addInterfaces adds the BMC interface (underlay segment, with address) and
// the unassociated NVOS interface DHCP would have created.
func (s *testSwitch) addInterfaces() {
	f := s.f
	f.t.Helper()
	segment := scalar[string](f,
		"INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'underlay') RETURNING id::text",
		"seg-"+tag(), configversion.Initial())
	add := func(mac, ip, kind string) string {
		id := scalar[string](f, `INSERT INTO machine_interfaces
			(segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
			VALUES ($1::uuid, $2::macaddr, true, $3, 'None'::association_type, $4::interface_type) RETURNING id::text`,
			segment, mac, "h-"+tag(), kind)
		f.exec("INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1::uuid, $2::inet)", id, ip)
		return id
	}
	add(s.bmcMac, randomIP(), "Bmc")
	s.nvosIface = add(s.nvosMac, s.nvosIP, "Data")
}

func (s *testSwitch) setState(state State) {
	raw, err := json.Marshal(state)
	if err != nil {
		s.f.t.Fatal(err)
	}
	s.f.exec("UPDATE switches SET controller_state = $1::jsonb WHERE id = $2", string(raw), s.id.String())
}

// state is the persisted controller_state as JSON text.
func (s *testSwitch) state() string {
	return scalar[string](s.f, "SELECT controller_state::text FROM switches WHERE id = $1", s.id.String())
}

// outcome is the persisted controller_state_outcome as JSON text.
func (s *testSwitch) outcome() string {
	return scalar[sql.NullString](s.f, "SELECT controller_state_outcome::text FROM switches WHERE id = $1", s.id.String()).String
}

// step runs one iteration and requires the persisted state to equal want
// (compared as JSON).
func (s *testSwitch) step(want string) {
	s.f.t.Helper()
	s.f.run(s.id)
	s.requireState(want)
}

func (s *testSwitch) requireState(want string) {
	s.f.t.Helper()
	if !scalar[bool](s.f, "SELECT controller_state = $1::jsonb FROM switches WHERE id = $2", want, s.id.String()) {
		s.f.t.Fatalf("controller_state = %s, want %s (outcome %s)", s.state(), want, s.outcome())
	}
}

func (s *testSwitch) requireOutcomeContains(want string) {
	s.f.t.Helper()
	if got := s.outcome(); !strings.Contains(got, want) {
		s.f.t.Fatalf("controller_state_outcome = %s, want it to contain %q", got, want)
	}
}

// rotation is the switch's NVOS device_credential_rotation row as text.
func (s *testSwitch) rotation() string {
	var out sql.NullString
	err := s.f.pool.QueryRowContext(bg, `SELECT format('current=%s rotating=%s job=%s attempts=%s error=%s',
		current_version, rotating_to_version, rotate_job_id, rotate_attempts, rotate_last_error_redacted)
		FROM device_credential_rotation WHERE credential_type = 'nvos' AND device_mac = $1::macaddr`, s.bmcMac).Scan(&out)
	if err == sql.ErrNoRows {
		return "none"
	}
	if err != nil {
		s.f.t.Fatal(err)
	}
	return out.String
}
