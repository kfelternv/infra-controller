package statecontroller

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The tests run the framework against Core's migrated schema. The fake IO
// below controls rows of Core's machines table and uses Core's
// machine_state_controller_iteration_ids,
// machine_state_controller_queued_objects, machine_state_history and
// work_locks tables.

const (
	iterationTable = "machine_state_controller_iteration_ids"
	queueTable     = "machine_state_controller_queued_objects"
)

var (
	dbOnce  sync.Once
	testURL string
	testDB  *sql.DB
	dbErr   error
)

func testDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set")
	}
	dbOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			dbErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_statecontroller_" + hex.EncodeToString(suffix[:])
		if _, dbErr = admin.ExecContext(ctx, "CREATE DATABASE "+name); dbErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			dbErr = err
			return
		}
		u.Path = "/" + name
		testURL = u.String()
		if testDB, dbErr = db.Open(ctx, testURL, 24); dbErr != nil {
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		_, dbErr = db.Migrate(ctx, testDB, dir)
	})
	if dbErr != nil {
		t.Fatal(dbErr)
	}
	return testDB, testURL
}

// machineID is the test's object id type.
type machineID string

func (m machineID) String() string { return string(m) }

// testState is the controller state the fake handler acts on.
type testState struct {
	State string `json:"state"`
}

// snapshot is the full object state the fake IO loads.
type snapshot struct {
	state   testState
	version configversion.ConfigVersion
	name    string
}

type testServices struct{ pool *sql.DB }

type objMetrics struct{ Calls int }
type iterMetrics struct{ Calls int }

// testEmitter is a MetricsEmitter that sums the handler's Calls.
type testEmitter struct {
	holder  *SharedMetricsHolder[iterMetrics]
	emitted *Counter
}

func (e *testEmitter) Register(objectType string, meter *Meter, holder *SharedMetricsHolder[iterMetrics]) {
	e.holder = holder
	e.emitted = meter.Counter(objectType+"_test_handler_calls", "test")
}
func (e *testEmitter) MergeObjectHandlingMetrics(iteration *iterMetrics, object *objMetrics) {
	iteration.Calls += object.Calls
}
func (e *testEmitter) EmitObjectCountersAndHistograms(object *objMetrics) {
	e.emitted.Add(uint64(object.Calls))
}

// testIO is the fake IO. It manages the machines rows whose id starts with
// prefix.
type testIO struct {
	IODefaults[testState]
	prefix string
	// slaZero lists states whose SLA is zero, i.e. always breached.
	slaZero map[string]bool
}

func (io *testIO) IterationIDTableName() string   { return iterationTable }
func (io *testIO) QueuedObjectsTableName() string { return queueTable }
func (io *testIO) LogSpanControllerName() string  { return "machine_state_controller" }

func (io *testIO) ParseObjectID(s string) (machineID, error) { return machineID(s), nil }

func (io *testIO) ListObjects(ctx context.Context, pool *sql.DB) ([]machineID, error) {
	rows, err := pool.QueryContext(ctx, "SELECT id FROM machines WHERE id LIKE $1 ORDER BY id", io.prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []machineID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, machineID(id))
	}
	return ids, rows.Err()
}

func (io *testIO) LoadObjectState(ctx context.Context, pool *sql.DB, id machineID) (*snapshot, error) {
	var s snapshot
	var stateJSON string
	err := pool.QueryRowContext(ctx, "SELECT controller_state::text, controller_state_version, name FROM machines WHERE id = $1", string(id)).
		Scan(&stateJSON, &s.version, &s.name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(stateJSON), &s.state); err != nil {
		return nil, err
	}
	return &s, nil
}

func (io *testIO) LoadControllerState(_ context.Context, _ machineID, s *snapshot) (configversion.Versioned[testState], error) {
	return configversion.NewVersioned(s.state, s.version), nil
}

func (io *testIO) PersistControllerState(ctx context.Context, tx *sql.Tx, id machineID, oldVersion, newVersion configversion.ConfigVersion, newState testState) (bool, error) {
	stateJSON, err := json.Marshal(newState)
	if err != nil {
		return false, err
	}
	var updated string
	err = tx.QueryRowContext(ctx,
		"UPDATE machines SET controller_state_version = $1, controller_state = $2 WHERE id = $3 AND controller_state_version = $4 RETURNING id",
		newVersion, string(stateJSON), string(id), oldVersion).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (io *testIO) PersistStateHistory(ctx context.Context, tx *sql.Tx, id machineID, newVersion configversion.ConfigVersion, newState testState) error {
	_, err := PersistStateHistoryRecord(ctx, tx, MachineStateHistory, string(id), newState, newVersion)
	return err
}

func (io *testIO) PersistOutcome(ctx context.Context, tx *sql.Tx, id machineID, outcome PersistentStateHandlerOutcome) error {
	// Core's db::machine::update_controller_state_outcome.
	_, err := tx.ExecContext(ctx, "UPDATE machines SET controller_state_outcome=$1 WHERE id=$2", outcome, string(id))
	return err
}

func (io *testIO) MetricStateNames(s testState) (string, string) { return s.State, "" }

func (io *testIO) StateSLA(s configversion.Versioned[testState], _ *snapshot) StateSLA {
	if io.slaZero[s.Value.State] {
		return WithSLA(0, time.Since(s.Version.Timestamp()))
	}
	return NoSLA()
}

type handlerFunc func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error)

// testHandler dispatches to a function and counts calls per object.
type testHandler struct {
	fn    handlerFunc
	mu    sync.Mutex
	calls map[machineID]int
}

func (h *testHandler) HandleObjectState(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
	h.mu.Lock()
	if h.calls == nil {
		h.calls = map[machineID]int{}
	}
	h.calls[id]++
	h.mu.Unlock()
	hctx.Metrics.Calls++
	return h.fn(ctx, id, s, cs, hctx)
}

func (h *testHandler) count(id machineID) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[id]
}

type testController = StateController[machineID, snapshot, testState, testServices, objMetrics, iterMetrics]

// fixture is one test's objects, IO, handler and metrics.
type fixture struct {
	t       *testing.T
	pool    *sql.DB
	url     string
	prefix  string
	io      *testIO
	handler *testHandler
	meter   *Meter
	emitter *testEmitter
	locks   *worklock.Handle
}

func newFixture(t *testing.T, fn handlerFunc) *fixture {
	t.Helper()
	pool, dbURL := testDatabase(t)
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	f := &fixture{
		t:       t,
		pool:    pool,
		url:     dbURL,
		prefix:  "t" + hex.EncodeToString(suffix[:]) + "-",
		handler: &testHandler{fn: fn},
		meter:   NewMeter(),
		emitter: &testEmitter{},
	}
	f.io = &testIO{prefix: f.prefix, slaZero: map[string]bool{}}
	locks, err := worklock.Start(context.Background(), dbURL, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.locks = locks
	t.Cleanup(locks.Shutdown)
	// Tests share the queue table and run one after another; each must
	// start and end with it empty.
	if rows := f.queueRows(); len(rows) != 0 {
		t.Fatalf("queue is not empty at the start of the test: %+v", rows)
	}
	return f
}

func (f *fixture) builder(processorID string, cfg IterationConfig) *Builder[machineID, snapshot, testState, testServices, objMetrics, iterMetrics] {
	return NewBuilder[machineID, snapshot, testState, testServices, objMetrics, iterMetrics]().
		Database(f.pool, f.locks).
		ProcessorID(processorID).
		Services(testServices{pool: f.pool}).
		IO(f.io).
		StateHandler(f.handler).
		MetricsEmitter(f.emitter).
		Meter("carbide_machines", f.meter).
		IterationConfig(cfg)
}

func (f *fixture) controller(processorID string, cfg IterationConfig) *testController {
	f.t.Helper()
	c, err := f.builder(processorID, cfg).BuildForManualIterations()
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

// addMachine inserts a machines row in the given controller state and
// returns its id and version.
func (f *fixture) addMachine(name, state string, version configversion.ConfigVersion) machineID {
	f.t.Helper()
	id := machineID(f.prefix + name)
	_, err := f.pool.Exec(
		"INSERT INTO machines (id, dpf, controller_state, controller_state_version) VALUES ($1, '{}', $2, $3)",
		string(id), fmt.Sprintf(`{"state":%q}`, state), version)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

type machineRow struct {
	state       string
	version     configversion.ConfigVersion
	outcome     sql.NullString
	name        string
	description string
}

func (f *fixture) machine(id machineID) machineRow {
	f.t.Helper()
	var r machineRow
	err := f.pool.QueryRow(
		"SELECT controller_state->>'state', controller_state_version, controller_state_outcome::text, name, description FROM machines WHERE id = $1", string(id)).
		Scan(&r.state, &r.version, &r.outcome, &r.name, &r.description)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// outcomeIs checks the stored outcome column against the exact JSON Core
// would write.
func (f *fixture) outcomeIs(id machineID, wantJSON string) {
	f.t.Helper()
	var equal bool
	var stored sql.NullString
	err := f.pool.QueryRow(
		"SELECT controller_state_outcome = $2::jsonb, controller_state_outcome::text FROM machines WHERE id = $1", string(id), wantJSON).
		Scan(&equal, &stored)
	if err != nil {
		f.t.Fatal(err)
	}
	if !equal {
		f.t.Fatalf("stored outcome of %s = %s\nwant %s", id, stored.String, wantJSON)
	}
	// It also reads back into the same value.
	var got, want PersistentStateHandlerOutcome
	if err := json.Unmarshal([]byte(stored.String), &got); err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		f.t.Fatal(err)
	}
	gotJSON, _ := got.JSON()
	if gotJSON != wantJSON {
		f.t.Fatalf("outcome re-serialized = %s\nwant %s", gotJSON, wantJSON)
	}
}

func (f *fixture) queueRows() []QueuedObject {
	f.t.Helper()
	rows, err := FetchQueuedObjects(context.Background(), f.pool, queueTable)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *fixture) queueRow(id machineID) *QueuedObject {
	for _, r := range f.queueRows() {
		if r.ObjectID == string(id) {
			return &r
		}
	}
	return nil
}

func (f *fixture) queueEmpty() {
	f.t.Helper()
	if rows := f.queueRows(); len(rows) != 0 {
		f.t.Fatalf("queue is not empty: %+v", rows)
	}
}

func (f *fixture) history(id machineID) []StateHistoryRecord {
	f.t.Helper()
	h, err := StateHistoryForObject(context.Background(), f.pool, MachineStateHistory, string(id))
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *fixture) metricsText() string {
	var b bytes.Buffer
	f.meter.WritePrometheus(&b)
	return b.String()
}

func (f *fixture) wantMetricLine(line string) {
	f.t.Helper()
	if text := f.metricsText(); !strings.Contains("\n"+text, "\n"+line+"\n") {
		f.t.Fatalf("metrics lack the line %q:\n%s", line, text)
	}
}

// here returns the file and line of its caller.
func here() (string, int) {
	_, file, line, _ := runtime.Caller(1)
	return file, line
}

func fastConfig() IterationConfig {
	cfg := DefaultIterationConfig()
	cfg.MaxObjectHandlingTime = 20 * time.Second
	return cfg
}

func v1() configversion.ConfigVersion {
	return configversion.FromParts(1, time.Now().Add(-time.Minute).UnixMicro())
}

func TestDefaultIterationConfig(t *testing.T) {
	want := IterationConfig{
		IterationTime:             30 * time.Second,
		MaxObjectHandlingTime:     180 * time.Second,
		MaxConcurrency:            10,
		ProcessorDispatchInterval: 2 * time.Second,
		ProcessorLogInterval:      60 * time.Second,
		MetricEmissionInterval:    60 * time.Second,
		MetricHoldTime:            5 * time.Minute,
	}
	if got := DefaultIterationConfig(); got != want {
		t.Fatalf("defaults = %+v", got)
	}
	if objectsPerQuery != 1024 || numRetainedIterations != 10 {
		t.Fatalf("objectsPerQuery = %d, numRetainedIterations = %d", objectsPerQuery, numRetainedIterations)
	}
}

// The serialize and deserialize cases of Core's controller_outcome.rs.
func TestPersistentOutcomeJSON(t *testing.T) {
	ref := &PersistentSourceReference{File: "a.rs", Line: 100}
	for _, c := range []struct {
		outcome PersistentStateHandlerOutcome
		want    string
	}{
		{PersistentStateHandlerOutcome{Outcome: OutcomeWait, Reason: "Reason goes here"}, `{"outcome":"wait","reason":"Reason goes here"}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeWait}, `{"outcome":"wait","reason":""}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeWait, Reason: "waiting", SourceRef: ref}, `{"outcome":"wait","reason":"waiting","source_ref":{"file":"a.rs","line":100}}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeError, Err: "boom"}, `{"outcome":"error","err":"boom"}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeError, Err: "boom", SourceRef: ref}, `{"outcome":"error","err":"boom","source_ref":{"file":"a.rs","line":100}}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeTransition}, `{"outcome":"transition"}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeTransition, SourceRef: ref}, `{"outcome":"transition","source_ref":{"file":"a.rs","line":100}}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeDoNothing}, `{"outcome":"donothing"}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeDoNothing, SourceRef: ref}, `{"outcome":"donothing","source_ref":{"file":"a.rs","line":100}}`},
		{PersistentStateHandlerOutcome{Outcome: OutcomeDoNothingWithDetails}, `{"outcome":"donothingwithdetails"}`},
		// serde_json does not escape <, > or &.
		{PersistentStateHandlerOutcome{Outcome: OutcomeError, Err: `a<b & "c"` + "\n"}, `{"outcome":"error","err":"a<b & \"c\"\n"}`},
	} {
		got, err := c.outcome.JSON()
		if err != nil || got != c.want {
			t.Errorf("JSON() = %s, %v; want %s", got, err, c.want)
		}
		if val, err := c.outcome.Value(); err != nil || val != c.want {
			t.Errorf("Value() = %v, %v; want %s", val, err, c.want)
		}
		var back PersistentStateHandlerOutcome
		if err := json.Unmarshal([]byte(c.want), &back); err != nil {
			t.Errorf("unmarshal %s: %v", c.want, err)
		} else if again, _ := back.JSON(); again != c.want {
			t.Errorf("round trip of %s = %s", c.want, again)
		}
	}
	var o PersistentStateHandlerOutcome
	if err := json.Unmarshal([]byte(`{"outcome":"transition","source_ref":null}`), &o); err != nil || o.SourceRef != nil || o.Outcome != OutcomeTransition {
		t.Errorf("null source_ref: %+v, %v", o, err)
	}
	for _, bad := range []string{
		`{"outcome":"bogus"}`, `{"outcome":"wait"}`, `{"outcome":"error"}`, `{"reason":"r"}`,
		`{"outcome":"Transition"}`, `{"outcome":"transition"`, ``,
	} {
		if err := json.Unmarshal([]byte(bad), &o); err == nil {
			t.Errorf("unmarshal %q: want an error", bad)
		}
	}
	if got := (PersistentStateHandlerOutcome{Outcome: OutcomeWait, Reason: "r", SourceRef: ref}).String(); got != `Wait { reason: "r", source_ref: Some(PersistentSourceReference { file: "a.rs", line: 100 }) }` {
		t.Errorf("String() = %s", got)
	}
}

func TestStateHandlerErrorMessagesAndLabels(t *testing.T) {
	for _, c := range []struct {
		err   *StateHandlerError
		msg   string
		label string
	}{
		{TransactionError(errors.New("x")), "unable to perform database transaction: x", "transaction_error"},
		{GenericError(errors.New("x")), "failed to advance state: x", "generic_error"},
		{MissingData("m1", "object_state"), "state for object m1 can not be advanced. missing data: object_state", "missing_data"},
		{DBError(errors.New("db down")), "db down", "db_error"},
		{PoolReleaseError(errors.New("x")), "error releasing from resource pool: x", "pool_release_error"},
		{InvalidHostState("m1", "Ready"), "invalid host state Ready for machine m1", "invalid_host_state"},
		{ExternalService(NewExternalServiceError("redfish", "power", "no route", "redfish_error")), "Failed redfish operation: power. Details: no route.", "redfish_error"},
		{ExternalService(NewExternalServiceError("redfish", "", "no route", "redfish_error")), "Failed redfish operation. Details: no route.", "redfish_error"},
		{Timeout("m1", "{State:a}"), `the state handler for object m1 in state "{State:a}" timed out`, "timeout"},
		{FirmwareUpdateError(errors.New("x")), "failed to update firmware: x", "firware_update_error"},
		{ManualInterventionRequired("x"), "manual intervention required. cannot make progress. x", "manual_intervention_required"},
		{InvalidState("x"), "invalid state: x", "invalid_state"},
		{HealthProbeAlert(), "state will not be advanced due to health probe alert", "health_probe_alert"},
		{TimeInStateAboveSLA("DoNothing"), "the object is in the state for longer than defined by the SLA. handler outcome: DoNothing", "time_in_state_above_sla"},
		{ResourceCleanupError("VpcLoopbackIp", "x"), "resource VpcLoopbackIp cleanup error: x", "vpcloopback_release_failed"},
		{ResourceCleanupError("network_segment", "x"), "resource network_segment cleanup error: x", "network_segment_cleanup_failed"},
		{ResourceCleanupError("other", "x"), "resource other cleanup error: x", "resource_cleanup_failed"},
		{SpdmError(errors.New("x")), "spdm error: x", "spdm_attestation_error"},
	} {
		if c.err.Error() != c.msg || c.err.MetricLabel() != c.label {
			t.Errorf("got %q / %q, want %q / %q", c.err.Error(), c.err.MetricLabel(), c.msg, c.label)
		}
	}
	file, line := here()
	err := CheckApplied(false)
	var she *StateHandlerError
	if !errors.As(err, &she) || she.Kind != ErrIterationInvalidated || she.SourceRef.File != file || int(she.SourceRef.Line) != line+1 || she.MetricLabel() != "iteration_invalidated" {
		t.Errorf("CheckApplied(false) = %+v, want an invalidation at %s:%d", err, file, line+1)
	}
	if CheckApplied(true) != nil {
		t.Error("CheckApplied(true) != nil")
	}
}

func TestOutcomeConstructorsRecordTheCaller(t *testing.T) {
	file, line := here()
	outcomes := []StateHandlerOutcome[testState]{
		DoNothing[testState](),
		Wait[testState]("r"),
		WaitAndRequeue[testState]("r"),
		Transition(testState{State: "b"}),
		Deleted[testState](),
	}
	for i, o := range outcomes {
		if o.SourceRef.File != file || int(o.SourceRef.Line) != line+2+i {
			t.Errorf("outcome %d source ref = %s, want %s:%d", i, o.SourceRef, file, line+2+i)
		}
	}
	if !outcomes[2].RequeueImmediately || outcomes[1].RequeueImmediately {
		t.Error("RequeueImmediately is wrong")
	}
	if !outcomes[1].RequeueIfWaiting(true).RequeueImmediately || outcomes[1].RequeueIfWaiting(false).RequeueImmediately || outcomes[3].RequeueIfWaiting(true).RequeueImmediately {
		t.Error("RequeueIfWaiting is wrong")
	}
	if outcomes[1].String() != "r" || outcomes[3].String() != "Transition to next state" || outcomes[0].String() != "Do nothing" || outcomes[4].String() != "Deleted" {
		t.Error("String() is wrong")
	}
}

// TestQueueStatements runs the queue and iteration statements directly.
func TestQueueStatements(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()

	// 2500 ids need three inserts of at most 1024. Offered unsorted and
	// with a duplicate, every id is queued exactly once.
	ids := make([]string, 0, 2501)
	for i := 2499; i >= 0; i-- {
		ids = append(ids, fmt.Sprintf("%sq%04d", f.prefix, i))
	}
	ids = append(ids, ids[0])
	n, err := queueObjects(ctx, f.pool, queueTable, ids)
	if err != nil || n != 2500 {
		t.Fatalf("queueObjects = %d, %v; want 2500", n, err)
	}
	if rows := f.queueRows(); len(rows) != 2500 {
		t.Fatalf("queued rows = %d", len(rows))
	}
	// Queueing again keeps the existing entries.
	if n, err := queueObjects(ctx, f.pool, queueTable, ids[:1500]); err != nil || n != 0 {
		t.Fatalf("second queueObjects = %d, %v; want 0", n, err)
	}
	if n, err := queueObjects(ctx, f.pool, queueTable, nil); err != nil || n != 0 {
		t.Fatalf("queueObjects(nil) = %d, %v", n, err)
	}

	// A claim marks the rows and returns them; a second claimant gets the
	// rest and none twice.
	first, err := acquireQueuedObjects(ctx, f.pool, queueTable, 1500, "proc-a", time.Hour)
	if err != nil || len(first) != 1500 {
		t.Fatalf("first claim = %d, %v", len(first), err)
	}
	second, err := acquireQueuedObjects(ctx, f.pool, queueTable, 5000, "proc-b", time.Hour)
	if err != nil || len(second) != 1000 {
		t.Fatalf("second claim = %d, %v", len(second), err)
	}
	seen := map[string]string{}
	for _, o := range append(first, second...) {
		if _, dup := seen[o.ObjectID]; dup {
			t.Fatalf("%s claimed twice", o.ObjectID)
		}
		seen[o.ObjectID] = *o.ProcessedBy
	}
	if third, err := acquireQueuedObjects(ctx, f.pool, queueTable, 10, "proc-c", time.Hour); err != nil || len(third) != 0 {
		t.Fatalf("third claim = %d, %v", len(third), err)
	}
	var byA, byB int
	if err := f.pool.QueryRow("SELECT count(*) FILTER (WHERE processed_by = 'proc-a'), count(*) FILTER (WHERE processed_by = 'proc-b') FROM "+queueTable).Scan(&byA, &byB); err != nil {
		t.Fatal(err)
	}
	if byA != 1500 || byB != 1000 {
		t.Fatalf("processed_by counts = %d / %d", byA, byB)
	}

	// A processor can only delete its own claims.
	all := make([]string, 0, len(seen))
	for id := range seen {
		all = append(all, id)
	}
	if n, err := deleteQueuedObjects(ctx, f.pool, queueTable, all, "proc-a"); err != nil || n != 1500 {
		t.Fatalf("delete by proc-a = %d, %v", n, err)
	}
	if rows := f.queueRows(); len(rows) != 1000 {
		t.Fatalf("rows left = %d", len(rows))
	}
	if n, err := deleteQueuedObjects(ctx, f.pool, queueTable, all, "proc-b"); err != nil || n != 1000 {
		t.Fatalf("delete by proc-b = %d, %v", n, err)
	}
	f.queueEmpty()

	// Iteration ids: only the newest 10 rows are retained.
	var last ControllerIteration
	for i := 0; i < 13; i++ {
		locked, err := lockAndStartIteration(ctx, f.pool, f.locks, iterationTable)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && locked.Iteration.ID != last.ID+1 {
			t.Fatalf("iteration id = %d after %d", locked.Iteration.ID, last.ID)
		}
		if time.Since(locked.Iteration.StartedAt) > time.Minute {
			t.Fatalf("started_at = %s", locked.Iteration.StartedAt)
		}
		last = locked.Iteration
		if err := locked.WorkLock.Release(); err != nil {
			t.Fatal(err)
		}
	}
	iterations, err := FetchIterations(ctx, f.pool, iterationTable, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(iterations) != 10 || iterations[0].ID != last.ID || iterations[9].ID != last.ID-9 {
		t.Fatalf("retained iterations = %+v, last id %d", iterations, last.ID)
	}
	if two, err := FetchIterations(ctx, f.pool, iterationTable, 2); err != nil || len(two) != 2 || two[0].ID != last.ID {
		t.Fatalf("FetchIterations(2) = %+v, %v", two, err)
	}
}

// A transition bumps the version, writes history, commits the handler's
// writes with it and requeues the object.
func TestTransitionPersistsVersionHistoryAndRequeues(t *testing.T) {
	var transitionFile string
	var transitionLine int
	f := newFixture(t, nil)
	f.handler.fn = func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		if cs.State != "a" {
			return DoNothing[testState](), nil
		}
		// One write in a transaction the handler hands over, one queued.
		tx, err := hctx.Services.pool.BeginTx(ctx, nil)
		if err != nil {
			return StateHandlerOutcome[testState]{}, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE machines SET name = 'from-txn' WHERE id = $1", string(id)); err != nil {
			_ = tx.Rollback()
			return StateHandlerOutcome[testState]{}, err
		}
		hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE machines SET description = 'from-pending' WHERE id = $1", string(id))
			return err
		})
		transitionFile, transitionLine = here()
		return Transition(testState{State: "b"}).WithTxn(tx), nil
	}
	perObject := NewPerObjectStateMetrics(time.Minute)
	var events []StateChangeEvent[machineID, testState]
	hook := hookFunc(func(e *StateChangeEvent[machineID, testState]) { events = append(events, *e) })
	c, err := f.builder("proc-1", fastConfig()).
		PerObjectStateMetrics(NewPerObjectStateRecorder("machine", perObject)).
		StateChangeEmitter(NewStateChangeEmitter[machineID, testState](hook)).
		BuildForManualIterations()
	if err != nil {
		t.Fatal(err)
	}

	old := v1()
	id := f.addMachine("m1", "a", old)
	before := time.Now().UnixMicro()

	if skipped, it := c.RunEnqueuerIteration(); skipped || it == nil {
		t.Fatalf("enqueuer iteration skipped = %v, iteration = %v", skipped, it)
	}
	if row := f.queueRow(id); row == nil || row.ProcessedBy != nil {
		t.Fatalf("queue row after enqueue = %+v", row)
	}
	dispatched, completed, err := c.RunProcessorIteration(30*time.Second, true)
	if err != nil || dispatched != 1 || completed != 1 {
		t.Fatalf("processor iteration = %d dispatched, %d completed, %v", dispatched, completed, err)
	}

	m := f.machine(id)
	if m.state != "b" {
		t.Fatalf("state = %q, want b", m.state)
	}
	if m.version.VersionNr() != 2 || m.version.TimestampMicros() < before {
		t.Fatalf("version = %s, want V2 with a new timestamp (old %s)", m.version, old)
	}
	if m.name != "from-txn" || m.description != "from-pending" {
		t.Fatalf("handler writes: name = %q, description = %q", m.name, m.description)
	}
	f.outcomeIs(id, fmt.Sprintf(`{"outcome":"transition","source_ref":{"file":%q,"line":%d}}`, transitionFile, transitionLine+1))

	h := f.history(id)
	if len(h) != 1 || h[0].StateVersion != m.version || h[0].State != `{"state": "b"}` {
		t.Fatalf("history = %+v, want one record of state b at %s", h, m.version)
	}
	if time.Since(h[0].Time) > time.Minute {
		t.Fatalf("history timestamp = %s", h[0].Time)
	}

	// The claim was replaced by a fresh, unclaimed entry.
	if row := f.queueRow(id); row == nil || row.ProcessedBy != nil {
		t.Fatalf("queue row after the transition = %+v, want an unclaimed entry", row)
	}
	if f.handler.count(id) != 1 {
		t.Fatalf("handler calls = %d", f.handler.count(id))
	}
	if len(events) != 1 || events[0].ObjectID != id || events[0].NewState.State != "b" || events[0].PreviousState == nil || events[0].PreviousState.State != "a" {
		t.Fatalf("state change events = %+v", events)
	}

	// The requeued entry is handled without another enqueuer run.
	c.RunQueuedIterations()
	if f.handler.count(id) != 2 {
		t.Fatalf("handler calls after the requeue = %d", f.handler.count(id))
	}
	after := f.machine(id)
	if after.state != "b" || after.version != m.version {
		t.Fatalf("second pass changed the state: %+v", after)
	}
	if len(f.history(id)) != 1 {
		t.Fatalf("history = %+v", f.history(id))
	}
	f.queueEmpty()

	f.wantMetricLine(`carbide_machines_state_exited_total{state="a",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_state_entered_total{state="b",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_object_tasks_enqueued_total 1`)
	f.wantMetricLine(`carbide_machines_object_tasks_dispatched_total 2`)
	f.wantMetricLine(`carbide_machines_object_tasks_completed_total 2`)
	f.wantMetricLine(`carbide_machines_object_tasks_requeued_total 1`)
	f.wantMetricLine(`carbide_machines_object_tasks_running 0`)
	f.wantMetricLine(`carbide_machines_time_in_state_seconds_count{next_state="b",next_substate="",state="a",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_handler_latency_in_state_milliseconds_count{state="a",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_handler_latency_in_state_milliseconds_count{state="b",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_per_state{fresh="true",state="b",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_total{fresh="true"} 1`)
	f.wantMetricLine(`carbide_machines_count{fresh="true"} 1`)
	f.wantMetricLine(`carbide_machines_test_handler_calls_total 2`)
	text := f.metricsText()
	for _, name := range []string{
		"# TYPE carbide_machines_iteration_latency_milliseconds histogram",
		"# TYPE carbide_machines_enqueuer_iteration_latency_milliseconds histogram",
		"# TYPE carbide_machines_per_state_above_sla gauge",
		"# TYPE carbide_machines_object_tasks_running gauge",
		"# TYPE carbide_machines_state_entered_total counter",
	} {
		if !strings.Contains(text, name+"\n") {
			t.Errorf("metrics lack %q", name)
		}
	}
	// The specific metrics were merged over the retained objects.
	calls := -1
	f.emitter.holder.IfAvailable(func(m *iterMetrics, _ []KeyValue) { calls = m.Calls })
	if calls != 1 {
		t.Errorf("merged specific metrics Calls = %d, want 1 (the latest run of the one object)", calls)
	}

	var po bytes.Buffer
	perObject.WritePrometheus(&po)
	wantSeries := fmt.Sprintf(`carbide_object_state_entered_timestamp_seconds{object_type="machine",object_id=%q,state="b",substate=""} %d`, string(id), m.version.Timestamp().Unix())
	if !strings.Contains(po.String(), wantSeries+"\n") {
		t.Errorf("per-object metrics lack %q:\n%s", wantSeries, po.String())
	}
}

type hookFunc func(e *StateChangeEvent[machineID, testState])

func (h hookFunc) OnStateChanged(e *StateChangeEvent[machineID, testState]) { h(e) }

// Wait leaves the state unchanged and records the outcome exactly.
func TestWaitLeavesStateAndRecordsOutcome(t *testing.T) {
	var waitFile string
	var waitLine int
	f := newFixture(t, nil)
	f.handler.fn = func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		if cs.State == "requeue" {
			return WaitAndRequeue[testState]("retry soon"), nil
		}
		waitFile, waitLine = here()
		return Wait[testState](`waiting for "x" <now>`), nil
	}
	c := f.controller("proc-1", fastConfig())
	version := v1()
	id := f.addMachine("m1", "a", version)

	c.RunSingleIteration()

	m := f.machine(id)
	if m.state != "a" || m.version != version {
		t.Fatalf("state/version changed: %+v", m)
	}
	if len(f.history(id)) != 0 {
		t.Fatalf("history = %+v", f.history(id))
	}
	want := PersistentStateHandlerOutcome{Outcome: OutcomeWait, Reason: `waiting for "x" <now>`,
		SourceRef: &PersistentSourceReference{File: waitFile, Line: uint32(waitLine + 1)}}
	wantJSON, _ := want.JSON()
	if wantJSON != fmt.Sprintf(`{"outcome":"wait","reason":"waiting for \"x\" <now>","source_ref":{"file":%q,"line":%d}}`, waitFile, waitLine+1) {
		t.Fatalf("outcome JSON = %s", wantJSON)
	}
	f.outcomeIs(id, wantJSON)
	// A plain Wait is not requeued: one call, queue empty.
	if f.handler.count(id) != 1 {
		t.Fatalf("handler calls = %d", f.handler.count(id))
	}
	f.queueEmpty()
	f.wantMetricLine(`carbide_machines_object_tasks_requeued_total 0`)
	f.wantMetricLine(`carbide_machines_per_state{fresh="true",state="a",substate=""} 1`)

	// A Wait that asks for it is requeued after its outcome is committed.
	id2 := f.addMachine("m2", "requeue", version)
	enq := NewEnqueuer[machineID](f.pool, queueTable)
	if queued, err := enq.EnqueueObject(context.Background(), id2); err != nil || !queued {
		t.Fatalf("EnqueueObject = %v, %v", queued, err)
	}
	if queued, err := enq.EnqueueObject(context.Background(), id2); err != nil || queued {
		t.Fatalf("second EnqueueObject = %v, %v; want false", queued, err)
	}
	if _, completed, err := c.RunProcessorIteration(30*time.Second, true); err != nil || completed != 1 {
		t.Fatalf("processor iteration: %d completed, %v", completed, err)
	}
	if row := f.queueRow(id2); row == nil || row.ProcessedBy != nil {
		t.Fatalf("queue row after WaitAndRequeue = %+v", row)
	}
	if m2 := f.machine(id2); m2.state != "requeue" || m2.version != version || !strings.Contains(m2.outcome.String, `"retry soon"`) {
		t.Fatalf("machine 2 = %+v", m2)
	}
	// Without requeueing allowed the entry is consumed.
	if _, completed, err := c.RunProcessorIteration(30*time.Second, false); err != nil || completed != 1 {
		t.Fatalf("processor iteration: %d completed, %v", completed, err)
	}
	f.queueEmpty()
	if f.handler.count(id2) != 2 {
		t.Fatalf("handler calls for m2 = %d", f.handler.count(id2))
	}
}

// A handler error rolls back the handler's writes and records the error.
func TestHandlerErrorRollsBackWritesAndRecordsOutcome(t *testing.T) {
	f := newFixture(t, nil)
	f.handler.fn = func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		switch cs.State {
		case "plain-error":
			// The queued write is discarded when the handler fails.
			hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE machines SET description = 'from-pending' WHERE id = $1", string(id))
				return err
			})
			return StateHandlerOutcome[testState]{}, errors.New("kaboom")
		case "typed-error":
			return StateHandlerOutcome[testState]{}, ManualInterventionRequired("replace the disk")
		default: // "write-error": the handler succeeds, a queued write fails
			tx, err := hctx.Services.pool.BeginTx(ctx, nil)
			if err != nil {
				return StateHandlerOutcome[testState]{}, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE machines SET name = 'from-txn' WHERE id = $1", string(id)); err != nil {
				_ = tx.Rollback()
				return StateHandlerOutcome[testState]{}, err
			}
			hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE machines SET description = 'from-pending' WHERE id = $1", string(id))
				return err
			})
			hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE machines SET no_such_column = 1 WHERE id = $1", string(id))
				return err
			})
			return Transition(testState{State: "b"}).WithTxn(tx), nil
		}
	}
	c := f.controller("proc-1", fastConfig())
	version := v1()
	plain := f.addMachine("m1", "plain-error", version)
	typed := f.addMachine("m2", "typed-error", version)
	write := f.addMachine("m3", "write-error", version)

	c.RunSingleIteration()

	for _, id := range []machineID{plain, typed, write} {
		m := f.machine(id)
		if m.version != version || m.name != "" || m.description != "" {
			t.Errorf("%s: handler writes were not rolled back: %+v", id, m)
		}
		if len(f.history(id)) != 0 {
			t.Errorf("%s: history = %+v", id, f.history(id))
		}
		if f.handler.count(id) != 1 {
			t.Errorf("%s: handler calls = %d, want 1 (errors are not requeued)", id, f.handler.count(id))
		}
	}
	if m := f.machine(write); m.state != "write-error" {
		t.Errorf("transition was applied despite the failed write: %+v", m)
	}
	f.outcomeIs(plain, `{"outcome":"error","err":"failed to advance state: kaboom"}`)
	f.outcomeIs(typed, `{"outcome":"error","err":"manual intervention required. cannot make progress. replace the disk"}`)
	var writeOutcome PersistentStateHandlerOutcome
	if err := json.Unmarshal([]byte(f.machine(write).outcome.String), &writeOutcome); err != nil {
		t.Fatal(err)
	}
	if writeOutcome.Outcome != OutcomeError || !strings.Contains(writeOutcome.Err, "no_such_column") || writeOutcome.SourceRef != nil {
		t.Errorf("outcome of the failed write = %+v", writeOutcome)
	}
	f.queueEmpty()
	f.wantMetricLine(`carbide_machines_object_tasks_errored_total 3`)
	f.wantMetricLine(`carbide_machines_object_tasks_requeued_total 0`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="generic_error",fresh="true",state="plain-error",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="manual_intervention_required",fresh="true",state="typed-error",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="db_error",fresh="true",state="write-error",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="any",fresh="true",state="write-error",substate=""} 1`)
}

// Queued objects are processed once across two concurrent processors.
func TestTwoProcessorsHandleEachObjectOnce(t *testing.T) {
	f := newFixture(t, nil)
	f.handler.fn = func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		time.Sleep(20 * time.Millisecond)
		// Record which processor's claim this run happened under.
		var by sql.NullString
		if err := hctx.Services.pool.QueryRowContext(ctx, "SELECT processed_by FROM "+queueTable+" WHERE object_id = $1", string(id)).Scan(&by); err != nil {
			return StateHandlerOutcome[testState]{}, err
		}
		hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE machines SET name = name || $2 || ';' WHERE id = $1", string(id), by.String)
			return err
		})
		return DoNothing[testState](), nil
	}
	cfg := fastConfig()
	cfg.MaxConcurrency = 4
	a := f.controller("proc-a", cfg)
	b := f.controller("proc-b", cfg)

	const n = 60
	ids := make([]machineID, n)
	for i := range ids {
		ids[i] = f.addMachine(fmt.Sprintf("m%02d", i), "a", v1())
	}
	if skipped, _ := a.RunEnqueuerIteration(); skipped {
		t.Fatal("enqueuer iteration was skipped")
	}
	if rows := f.queueRows(); len(rows) != n {
		t.Fatalf("queued rows = %d", len(rows))
	}

	var wg sync.WaitGroup
	for _, c := range []*testController{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Keep going until the shared queue is drained.
			for {
				c.RunQueuedIterations()
				var left int
				if err := f.pool.QueryRow("SELECT count(*) FROM " + queueTable).Scan(&left); err != nil || left == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()

	byProcessor := map[string]int{}
	for _, id := range ids {
		if got := f.handler.count(id); got != 1 {
			t.Errorf("%s handled %d times", id, got)
		}
		m := f.machine(id)
		if m.name != "proc-a;" && m.name != "proc-b;" {
			t.Errorf("%s: claims seen by the handler = %q, want exactly one", id, m.name)
		}
		byProcessor[m.name]++
		if !strings.Contains(m.outcome.String, `"donothing"`) {
			t.Errorf("%s: outcome = %s", id, m.outcome.String)
		}
	}
	if byProcessor["proc-a;"]+byProcessor["proc-b;"] != n || byProcessor["proc-a;"] == 0 || byProcessor["proc-b;"] == 0 {
		t.Errorf("objects per processor = %v, want both to have handled some and %d in total", byProcessor, n)
	}
	f.queueEmpty()
	f.wantMetricLine(fmt.Sprintf(`carbide_machines_object_tasks_completed_total %d`, n))
}

// Only one controller instance enqueues at a time.
func TestEnqueuerSkipsIterationWhileLockIsHeld(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		return DoNothing[testState](), nil
	})
	c := f.controller("proc-1", fastConfig())
	id := f.addMachine("m1", "a", v1())
	ctx := context.Background()

	// Another instance (its own lock manager) holds the iteration lock.
	other, err := worklock.Start(ctx, f.url, worklock.DefaultKeepaliveConfig(), worklock.PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Shutdown()
	held, err := other.TryAcquireLock(ctx, "lock_iteration::"+iterationTable)
	if err != nil {
		t.Fatal(err)
	}
	before, err := FetchIterations(ctx, f.pool, iterationTable, 1)
	if err != nil {
		t.Fatal(err)
	}

	skipped, iteration := c.RunEnqueuerIteration()
	if !skipped || iteration != nil {
		t.Fatalf("skipped = %v, iteration = %+v; want a skipped iteration", skipped, iteration)
	}
	f.queueEmpty()
	after, err := FetchIterations(ctx, f.pool, iterationTable, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != len(after) || (len(after) == 1 && after[0].ID != before[0].ID) {
		t.Fatalf("an iteration row was written without the lock: before %+v after %+v", before, after)
	}

	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	skipped, iteration = c.RunEnqueuerIteration()
	if skipped || iteration == nil {
		t.Fatalf("after the release: skipped = %v, iteration = %+v", skipped, iteration)
	}
	latest, err := FetchIterations(ctx, f.pool, iterationTable, 1)
	if err != nil || len(latest) != 1 || latest[0].ID != iteration.ID {
		t.Fatalf("latest iteration row = %+v, %v; want id %d", latest, err, iteration.ID)
	}
	if row := f.queueRow(id); row == nil {
		t.Fatal("object was not queued")
	}
	// The iteration lock is released at the end of the iteration.
	// The release is queued on the controller's lock manager, so another
	// manager sees it shortly after.
	var relock *worklock.WorkLock
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if relock, err = other.TryAcquireLock(ctx, "lock_iteration::"+iterationTable); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("iteration lock still held after the iteration: %v", err)
		}
	}
	_ = relock.Release()
	c.RunQueuedIterations()
	f.queueEmpty()
}

// A stuck processed_by row is taken over only after the outdated interval
// (3 x MaxObjectHandlingTime).
func TestStuckClaimIsTakenOverAfterOutdatedInterval(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		return DoNothing[testState](), nil
	})
	cfg := fastConfig()
	cfg.MaxObjectHandlingTime = 1 * time.Second // outdated after 3s
	c := f.controller("proc-live", cfg)
	id := f.addMachine("m1", "a", v1())

	// A processor claimed the object and died.
	if _, err := f.pool.Exec("INSERT INTO "+queueTable+" (object_id, processed_by, processing_started_at) VALUES ($1, 'proc-dead', now())", string(id)); err != nil {
		t.Fatal(err)
	}
	claimedAt := time.Now()

	for _, wait := range []time.Duration{0, 1500 * time.Millisecond, 2500 * time.Millisecond} {
		time.Sleep(time.Until(claimedAt.Add(wait)))
		dispatched, _, err := c.RunProcessorIteration(time.Second, true)
		if err != nil || dispatched != 0 {
			t.Fatalf("%s after the claim: dispatched %d, %v; want nothing taken over", wait, dispatched, err)
		}
		if row := f.queueRow(id); row == nil || row.ProcessedBy == nil || *row.ProcessedBy != "proc-dead" {
			t.Fatalf("%s after the claim: queue row = %+v", wait, row)
		}
	}
	if f.handler.count(id) != 0 {
		t.Fatalf("handler ran %d times before the takeover", f.handler.count(id))
	}

	time.Sleep(time.Until(claimedAt.Add(3300 * time.Millisecond)))
	dispatched, completed, err := c.RunProcessorIteration(10*time.Second, true)
	if err != nil || dispatched != 1 || completed != 1 {
		t.Fatalf("after the outdated interval: dispatched %d, completed %d, %v", dispatched, completed, err)
	}
	if f.handler.count(id) != 1 {
		t.Fatalf("handler calls = %d", f.handler.count(id))
	}
	if !strings.Contains(f.machine(id).outcome.String, `"donothing"`) {
		t.Fatalf("outcome = %s", f.machine(id).outcome.String)
	}
	f.queueEmpty()
}

// A handler that exceeds the object handling time is recorded as a timeout;
// its uncommitted writes are rolled back and no outcome is stored.
func TestHandlerTimeout(t *testing.T) {
	released := make(chan struct{})
	f := newFixture(t, func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		defer close(released)
		tx, err := hctx.Services.pool.BeginTx(ctx, nil)
		if err != nil {
			return StateHandlerOutcome[testState]{}, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE machines SET name = 'from-txn' WHERE id = $1", string(id)); err != nil {
			return StateHandlerOutcome[testState]{}, err
		}
		<-ctx.Done()
		return Transition(testState{State: "b"}).WithTxn(tx), nil
	})
	cfg := fastConfig()
	cfg.MaxObjectHandlingTime = 700 * time.Millisecond
	c := f.controller("proc-1", cfg)
	version := v1()
	id := f.addMachine("m1", "a", version)

	start := time.Now()
	c.RunSingleIteration()
	if took := time.Since(start); took < 600*time.Millisecond || took > 5*time.Second {
		t.Fatalf("iteration took %s", took)
	}
	<-released

	m := f.machine(id)
	if m.state != "a" || m.version != version || m.name != "" {
		t.Fatalf("writes of the timed out handler are visible: %+v", m)
	}
	if m.outcome.Valid {
		t.Fatalf("an outcome was stored for a timed out handler: %s", m.outcome.String)
	}
	if len(f.history(id)) != 0 {
		t.Fatalf("history = %+v", f.history(id))
	}
	f.queueEmpty()
	f.wantMetricLine(`carbide_machines_object_tasks_errored_total 1`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="timeout",fresh="true",state="a",substate=""} 1`)
}

// Wait and DoNothing beyond the SLA become a TimeInStateAboveSla error
// outcome; the handler's writes are still committed.
func TestTimeInStateAboveSLA(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE machines SET description = 'from-pending' WHERE id = $1", string(id))
			return err
		})
		switch cs.State {
		case "stuck-wait":
			return WaitAndRequeue[testState]("still waiting"), nil
		case "stuck-idle":
			return DoNothing[testState](), nil
		default:
			return Transition(testState{State: "done"}), nil
		}
	})
	f.io.slaZero = map[string]bool{"stuck-wait": true, "stuck-idle": true, "stuck-moving": true}
	c := f.controller("proc-1", fastConfig())
	version := v1()
	wait := f.addMachine("m1", "stuck-wait", version)
	idle := f.addMachine("m2", "stuck-idle", version)
	moving := f.addMachine("m3", "stuck-moving", version)

	c.RunSingleIterationExt(false)

	f.outcomeIs(wait, `{"outcome":"error","err":"the object is in the state for longer than defined by the SLA. handler outcome: Wait(\"still waiting\")"}`)
	f.outcomeIs(idle, `{"outcome":"error","err":"the object is in the state for longer than defined by the SLA. handler outcome: DoNothing"}`)
	for _, id := range []machineID{wait, idle} {
		m := f.machine(id)
		if m.version != version || m.description != "from-pending" {
			t.Errorf("%s = %+v, want unchanged state with the handler's write committed", id, m)
		}
	}
	// A transition out of the breached state is not an error.
	if m := f.machine(moving); m.state != "done" || m.version.VersionNr() != 2 || !strings.Contains(m.outcome.String, `"transition"`) {
		t.Errorf("moving machine = %+v", m)
	}
	f.queueEmpty()
	f.wantMetricLine(`carbide_machines_per_state_above_sla{fresh="true",state="stuck-wait",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_per_state_above_sla{fresh="true",state="stuck-idle",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_per_state_above_sla{fresh="true",state="stuck-moving",substate=""} 0`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="time_in_state_above_sla",fresh="true",state="stuck-wait",substate=""} 1`)
	f.wantMetricLine(`carbide_machines_object_tasks_errored_total 2`)
}

// A transition whose state write does not apply invalidates the iteration:
// everything is rolled back, nothing is recorded, and the object is queued
// again.
func TestRejectedTransitionInvalidatesIteration(t *testing.T) {
	var concurrent configversion.ConfigVersion
	f := newFixture(t, nil)
	f.handler.fn = func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		if cs.State != "a" {
			return DoNothing[testState](), nil
		}
		if f.handler.count(id) == 1 {
			// Someone else changes the controller state after the snapshot
			// was loaded.
			concurrent = s.version.Increment()
			if _, err := hctx.Services.pool.ExecContext(ctx, "UPDATE machines SET controller_state_version = $2 WHERE id = $1", string(id), concurrent); err != nil {
				return StateHandlerOutcome[testState]{}, err
			}
		}
		hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE machines SET description = description || 'w' WHERE id = $1", string(id))
			return err
		})
		return Transition(testState{State: "b"}), nil
	}
	c := f.controller("proc-1", fastConfig())
	id := f.addMachine("m1", "a", v1())

	if skipped, _ := c.RunEnqueuerIteration(); skipped {
		t.Fatal("enqueuer iteration was skipped")
	}
	if _, completed, err := c.RunProcessorIteration(30*time.Second, true); err != nil || completed != 1 {
		t.Fatalf("processor iteration: %d completed, %v", completed, err)
	}
	m := f.machine(id)
	if m.state != "a" || m.version != concurrent || m.description != "" || m.outcome.Valid {
		t.Fatalf("after the rejected transition: %+v (concurrent version %s)", m, concurrent)
	}
	if len(f.history(id)) != 0 {
		t.Fatalf("history = %+v", f.history(id))
	}
	if row := f.queueRow(id); row == nil || row.ProcessedBy != nil {
		t.Fatalf("queue row = %+v, want a fresh entry", row)
	}
	f.wantMetricLine(`carbide_machines_object_tasks_requeued_total 1`)
	if strings.Contains(f.metricsText(), "carbide_machines_object_tasks_errored_total 1") {
		t.Fatal("an invalidated iteration was counted as an error")
	}

	// The fresh pass reads the new version and the transition applies.
	c.RunQueuedIterations()
	m = f.machine(id)
	if m.state != "b" || m.version.VersionNr() != concurrent.VersionNr()+1 || m.description != "w" {
		t.Fatalf("after the fresh pass: %+v", m)
	}
	if h := f.history(id); len(h) != 1 || h[0].StateVersion != m.version {
		t.Fatalf("history = %+v", h)
	}
	// The applied transition queued the object once more.
	if row := f.queueRow(id); row == nil || row.ProcessedBy != nil {
		t.Fatalf("queue row after the applied transition = %+v", row)
	}
	c.RunQueuedIterations()
	if f.handler.count(id) != 3 || !strings.Contains(f.machine(id).outcome.String, `"donothing"`) {
		t.Fatalf("handler calls = %d, outcome = %s", f.handler.count(id), f.machine(id).outcome.String)
	}
	f.queueEmpty()
}

// An object whose row is gone is reported as missing data and its queue
// entry is consumed. A Deleted outcome stores no outcome.
func TestMissingAndDeletedObjects(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		return Deleted[testState](), nil
	})
	c := f.controller("proc-1", fastConfig())
	gone := machineID(f.prefix + "gone")
	deleted := f.addMachine("m1", "a", v1())
	enq := NewEnqueuer[machineID](f.pool, queueTable)
	for _, id := range []machineID{gone, deleted} {
		if _, err := enq.EnqueueObject(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	c.RunQueuedIterations()
	f.queueEmpty()
	if f.handler.count(gone) != 0 || f.handler.count(deleted) != 1 {
		t.Fatalf("handler calls: gone %d, deleted %d", f.handler.count(gone), f.handler.count(deleted))
	}
	if m := f.machine(deleted); m.outcome.Valid {
		t.Fatalf("an outcome was stored for a Deleted outcome: %s", m.outcome.String)
	}
	f.wantMetricLine(`carbide_machines_object_tasks_errored_total 1`)
	f.wantMetricLine(`carbide_machines_with_state_handling_errors_per_state{error="missing_data",fresh="true",state="unknown",substate=""} 1`)
}

// The background controller enqueues and processes on its own until its
// context ends, and then drains.
func TestBuildAndSpawn(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, id machineID, s *snapshot, cs testState, hctx *StateHandlerContext[testServices, objMetrics]) (StateHandlerOutcome[testState], error) {
		switch cs.State {
		case "a":
			return Transition(testState{State: "b"}), nil
		case "b":
			return Transition(testState{State: "c"}), nil
		default:
			return DoNothing[testState](), nil
		}
	})
	cfg := fastConfig()
	cfg.IterationTime = 300 * time.Millisecond
	cfg.ProcessorDispatchInterval = 50 * time.Millisecond
	id := f.addMachine("m1", "a", v1())

	ctx, cancel := context.WithCancel(context.Background())
	running, err := f.builder("proc-bg", cfg).BuildAndSpawn(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if m := f.machine(id); m.state == "c" && strings.Contains(m.outcome.String, `"donothing"`) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	stopped := make(chan struct{})
	go func() { running.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatal("the controller did not stop")
	}

	m := f.machine(id)
	if m.state != "c" || m.version.VersionNr() != 3 {
		t.Fatalf("machine = %+v, want state c at version 3", m)
	}
	h := f.history(id)
	if len(h) != 2 || h[0].State != `{"state": "b"}` || h[1].State != `{"state": "c"}` || h[0].StateVersion.VersionNr() != 2 || h[1].StateVersion != m.version {
		t.Fatalf("history = %+v", h)
	}
	// The enqueuer may have queued the object once more after the processor
	// stopped; nothing else may be left, and that entry is still valid work.
	if rows := f.queueRows(); len(rows) > 1 || (len(rows) == 1 && (rows[0].ObjectID != string(id) || rows[0].ProcessedBy != nil)) {
		t.Fatalf("queue after the controller stopped = %+v", rows)
	}
	f.controller("proc-after", fastConfig()).RunQueuedIterations()
	f.queueEmpty()

	if _, err := NewBuilder[machineID, snapshot, testState, testServices, objMetrics, iterMetrics]().BuildForManualIterations(); err == nil || err.Error() != "missing parameter database" {
		t.Fatalf("empty builder: %v", err)
	}
	cfg.MaxConcurrency = 0
	if _, err := f.builder("p", cfg).BuildForManualIterations(); err == nil || err.Error() != "missing parameter max_concurrency" {
		t.Fatalf("zero concurrency: %v", err)
	}
}

// State history helpers against machine_state_history and its keep-limit
// trigger.
func TestStateHistory(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	a, b := f.prefix+"hist-a", f.prefix+"hist-b"

	first := configversion.FromParts(1, 1700000000000001)
	rec, err := PersistStateHistoryRecord(ctx, f.pool, MachineStateHistory, a, testState{State: "s0"}, first)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != `{"state": "s0"}` || rec.StateVersion != first || time.Since(rec.Time) > time.Minute {
		t.Fatalf("returned record = %+v", rec)
	}
	// 254 more: the trigger keeps the newest 250 per object.
	tx, err := f.pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 255; i++ {
		if _, err := PersistStateHistoryRecord(ctx, tx, MachineStateHistory, a, testState{State: fmt.Sprintf("s%d", i)}, configversion.FromParts(uint64(i+1), 1700000000000001)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := PersistStateHistoryRecord(ctx, tx, MachineStateHistory, b, testState{State: "other"}, first); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	h, err := StateHistoryForObject(ctx, f.pool, MachineStateHistory, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 250 || h[0].State != `{"state": "s5"}` || h[0].StateVersion.VersionNr() != 6 || h[249].State != `{"state": "s254"}` {
		t.Fatalf("history: %d records, first %+v, last %+v", len(h), h[0], h[len(h)-1])
	}
	both, err := StateHistoryByObjectIDs(ctx, f.pool, MachineStateHistory, []string{a, b, f.prefix + "none"})
	if err != nil {
		t.Fatal(err)
	}
	if len(both) != 2 || len(both[a]) != 250 || len(both[b]) != 1 || both[b][0].State != `{"state": "other"}` {
		t.Fatalf("by object ids: %d keys, %d / %d records", len(both), len(both[a]), len(both[b]))
	}
	if none, err := StateHistoryByObjectIDs(ctx, f.pool, MachineStateHistory, nil); err != nil || len(none) != 0 {
		t.Fatalf("no ids: %v, %v", none, err)
	}

	renamed := f.prefix + "hist-renamed"
	if err := UpdateStateHistoryObjectIDs(ctx, f.pool, MachineStateHistory, b, renamed); err != nil {
		t.Fatal(err)
	}
	if h, _ := StateHistoryForObject(ctx, f.pool, MachineStateHistory, b); len(h) != 0 {
		t.Fatalf("old id still has %d records", len(h))
	}
	if h, _ := StateHistoryForObject(ctx, f.pool, MachineStateHistory, renamed); len(h) != 1 {
		t.Fatalf("new id has %d records", len(h))
	}
}

// Per-object series follow the state, are cleared for vanished objects and
// keep a manual-intervention series only while it is true.
func TestPerObjectStateRecorder(t *testing.T) {
	m := NewPerObjectStateMetrics(time.Minute)
	r := NewPerObjectStateRecorder("machine", m)
	render := func() string {
		var b bytes.Buffer
		m.WritePrometheus(&b)
		return b.String()
	}
	entered := time.Unix(1700000000, 0)
	sla := 90 * time.Second
	r.Record("m1", "ready", "", entered, &sla, ManualInterventionRequiredFor("failed"))
	out := render()
	for _, want := range []string{
		`carbide_object_state_entered_timestamp_seconds{object_type="machine",object_id="m1",state="ready",substate=""} 1700000000`,
		`carbide_object_state_sla_seconds{object_type="machine",object_id="m1",state="ready",substate=""} 90`,
		`carbide_object_manual_intervention_required{object_type="machine",object_id="m1",state="ready",substate="",reason="failed"} 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	// Unknown keeps the series in the same state, drops it after a change.
	r.Record("m1", "ready", "", entered, &sla, ManualInterventionUnknown())
	if !strings.Contains(render(), "carbide_object_manual_intervention_required{") {
		t.Error("Unknown cleared the manual intervention series")
	}
	r.Record("m1", "ready", "", entered, nil, ManualInterventionNotRequired())
	if out := render(); strings.Contains(out, "manual_intervention_required{") || strings.Contains(out, "sla_seconds{") {
		t.Errorf("series not cleared:\n%s", out)
	}
	r.Clear("m1")
	if out := render(); out != "" {
		t.Errorf("after Clear:\n%s", out)
	}
	// Series are evicted after the hold period unless touched.
	short := NewPerObjectStateMetrics(150 * time.Millisecond)
	rs := NewPerObjectStateRecorder("machine", short)
	rs.Record("kept", "a", "", entered, nil, ManualInterventionNotRequired())
	rs.Record("evicted", "a", "", entered, nil, ManualInterventionNotRequired())
	time.Sleep(100 * time.Millisecond)
	rs.Touch("kept")
	time.Sleep(100 * time.Millisecond)
	var b bytes.Buffer
	short.WritePrometheus(&b)
	if !strings.Contains(b.String(), `object_id="kept"`) || strings.Contains(b.String(), `object_id="evicted"`) {
		t.Errorf("hold period:\n%s", b.String())
	}
}
