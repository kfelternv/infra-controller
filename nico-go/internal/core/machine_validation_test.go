package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// These tests run the machine-validation handlers on Core's schema. Hosts
// are created the way Core's machine creator does (machinedb.Create plus an
// interface row), runs the way the machine state controller does
// (machine_validation::create_new_run), and the host is then put in
// Validation{MachineValidation{MachineValidating}} for that run. Test
// interfaces use MACs under 02:5D.

var (
	mvTestSegmentOnce sync.Once
	mvTestSegment     dhcpTestSegment
	mvTestMACCounter  atomic.Uint32
)

type mvTestHost struct {
	ID  machinemodel.MachineID
	Run machinemodel.MachineValidationID
}

func (h mvTestHost) pbID() *pb.MachineId { return &pb.MachineId{Id: h.ID.String()} }
func (h mvTestHost) pbRun() *pb.MachineValidationId {
	return &pb.MachineValidationId{Value: h.Run.String()}
}

// ctx is a request context carrying the host's own machine certificate identity.
func (h mvTestHost) ctx() context.Context {
	return WithCaller(context.Background(), Caller{SpiffeMachineID: h.ID.String(), HasAuthContext: true})
}

func mvTestExec(t *testing.T, s *Server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// mvTestRow reads one row back as its JSON object.
func mvTestRow(t *testing.T, s *Server, query string, args ...any) map[string]any {
	t.Helper()
	var raw []byte
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&raw); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	return row
}

// mvTestRows reads rows back as JSON objects.
func mvTestRows(t *testing.T, s *Server, query string, args ...any) []map[string]any {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	return out
}

func mvTestMachineRow(t *testing.T, s *Server, id machinemodel.MachineID) map[string]any {
	return mvTestRow(t, s, "SELECT to_jsonb(m) FROM machines m WHERE id = $1", id.String())
}

func mvTestRunRow(t *testing.T, s *Server, id machinemodel.MachineValidationID) map[string]any {
	return mvTestRow(t, s, "SELECT to_jsonb(v) FROM machine_validation v WHERE id = $1", id.String())
}

// mvTestChanged names the columns that differ between two reads of a row,
// leaving out `updated`, which a trigger sets on every update.
func mvTestChanged(before, after map[string]any) []string {
	out := []string{}
	for k, v := range after {
		if k != "updated" && !reflect.DeepEqual(before[k], v) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func mvTestWantChanged(t *testing.T, what string, before, after map[string]any, want ...string) {
	t.Helper()
	sort.Strings(want)
	if got := mvTestChanged(before, after); !reflect.DeepEqual(got, append([]string{}, want...)) {
		t.Fatalf("%s: changed columns %v, want %v", what, got, want)
	}
}

func mvTestQueued(t *testing.T, s *Server, id machinemodel.MachineID) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), "SELECT count(*) FROM "+machineQueuedObjectsTable+" WHERE object_id = $1", id.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mvTestStateJSON(t *testing.T, state machinemodel.ManagedHostState) string {
	t.Helper()
	raw, err := machinemodel.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mvTestSetState(t *testing.T, s *Server, id machinemodel.MachineID, state machinemodel.ManagedHostState) {
	t.Helper()
	mvTestExec(t, s, "UPDATE machines SET controller_state = $2::jsonb WHERE id = $1", id.String(), mvTestStateJSON(t, state))
}

// mvTestNewMachine creates a host in `state` with its primary interface.
func mvTestNewMachine(t *testing.T, s *Server, state machinemodel.ManagedHostState) machinemodel.MachineID {
	t.Helper()
	mvTestSegmentOnce.Do(func() {
		mvTestSegment = newDhcpTestSegment(t, s, "mvtest-underlay", "underlay", "10.93.0.0/16", "10.93.0.1", "dynamic")
	})
	var hash [32]byte
	_, _ = rand.Read(hash[:])
	id := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, machinemodel.MachineTypeHost)
	if _, err := machinedb.Create(context.Background(), s.db, nil, id, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	n := mvTestMACCounter.Add(1)
	mac := fmt.Sprintf("02:5D:%02X:%02X:%02X:%02X", hash[0], hash[1], byte(n>>8), byte(n))
	pxeTestInterface(t, s, mvTestSegment, mac, fmt.Sprintf("10.93.%d.%d", 1+n/250, 2+n%250), id.String())
	return id
}

// mvTestNewRun creates a run for the machine as the state controller does.
func mvTestNewRun(t *testing.T, s *Server, id machinemodel.MachineID, runContext machinedb.MachineValidationContext) *machinedb.MachineValidationRun {
	t.Helper()
	var run *machinedb.MachineValidationRun
	if err := s.inTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		run, err = machinedb.MachineValidationCreateNewRun(context.Background(), tx, id, runContext, machinedb.MachineValidationFilter{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return run
}

func mvTestValidatingState(run machinemodel.MachineValidationID) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateValidation{ValidationState: machinemodel.ValidationStateMachineValidation{
		MachineValidation: machinemodel.MachineValidatingStateMachineValidating{Context: "Discovery", ID: run, IsEnabled: true},
	}}
}

// mvTestValidatingHost is a host in
// Validation{MachineValidation{MachineValidating}} with its Discovery run.
func mvTestValidatingHost(t *testing.T, s *Server) mvTestHost {
	t.Helper()
	id := mvTestNewMachine(t, s, machinemodel.ManagedHostStateReady{})
	run := mvTestNewRun(t, s, id, machinedb.MachineValidationDiscovery)
	mvTestSetState(t, s, id, mvTestValidatingState(run.ID))
	return mvTestHost{ID: id, Run: run.ID}
}

func mvTestWant(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %#v, want %#v", what, got, want)
	}
}

func mvTestTime(t *testing.T, v any) time.Time {
	t.Helper()
	str, ok := v.(string)
	if !ok {
		t.Fatalf("not a timestamp: %#v", v)
	}
	parsed, err := time.Parse(time.RFC3339Nano, str)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mvTestRecent(t *testing.T, what string, v any) {
	t.Helper()
	if d := time.Since(mvTestTime(t, v)); d < -time.Minute || d > 5*time.Minute {
		t.Fatalf("%s: %v is not a recent time", what, v)
	}
}

func mvTestHealthAlerts(t *testing.T, row map[string]any) []any {
	t.Helper()
	reports, _ := row["health_reports"].(map[string]any)
	merges, _ := reports["merges"].(map[string]any)
	report, ok := merges["machine-validation"].(map[string]any)
	if !ok {
		return nil
	}
	mvTestWant(t, "health report source", report["source"], "machine-validation")
	mvTestRecent(t, "health report observed_at", report["observed_at"])
	alerts, _ := report["alerts"].([]any)
	return alerts
}

// --- create_new_run / mark_in_progress_if_active ---------------------------------

func TestMVCreateNewRunAndMarkInProgress(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	id := mvTestNewMachine(t, s, machinemodel.ManagedHostStateReady{})
	// A stale machine-validation report, which a new run resets.
	mvTestExec(t, s, `UPDATE machines SET health_reports = '{"merges":{"machine-validation":{"source":"machine-validation","observed_at":null,"successes":[],"alerts":[{"id":"FailedValidationTest","message":"old","classifications":[]}]}}}'::jsonb WHERE id = $1`, id.String())
	before := mvTestMachineRow(t, s, id)

	contexts := []string{"Discovery"}
	var run *machinedb.MachineValidationRun
	if err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		run, err = machinedb.MachineValidationCreateNewRun(ctx, tx, id, machinedb.MachineValidationCleanup,
			machinedb.MachineValidationFilter{Tags: []string{"gpu"}, AllowedTests: []string{"forge_x"}, Contexts: &contexts})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after := mvTestMachineRow(t, s, id)
	mvTestWantChanged(t, "machine", before, after, "cleanup_machine_validation_id", "health_reports")
	mvTestWant(t, "cleanup id", after["cleanup_machine_validation_id"], run.ID.String())
	mvTestWant(t, "health_reports", after["health_reports"], map[string]any{"merges": map[string]any{}})

	row := mvTestRunRow(t, s, run.ID)
	mvTestRecent(t, "start_time", row["start_time"])
	delete(row, "start_time")
	mvTestWant(t, "run row", row, map[string]any{
		"id": run.ID.String(), "machine_id": id.String(), "name": "Test_" + id.String(), "end_time": nil,
		"filter":  map[string]any{"tags": []any{"gpu"}, "allowed_tests": []any{"forge_x"}, "run_unverfied_tests": nil, "contexts": []any{"Discovery"}},
		"context": "Cleanup", "description": "Running validation on " + id.String(), "total": float64(0), "completed": float64(0),
		"state": "Started", "duration_to_complete": float64(0), "last_heartbeat_at": nil,
	})
	if run.State != machinedb.MachineValidationStateStarted || run.MachineID != id || run.EndTime != nil || *run.Context != "Cleanup" ||
		!reflect.DeepEqual(run.Filter.Tags, []string{"gpu"}) || run.Filter.RunUnverfiedTests != nil || !reflect.DeepEqual(*run.Filter.Contexts, contexts) {
		t.Fatalf("returned run: %+v", run)
	}

	// mark_in_progress_if_active: Started -> InProgress, nothing else.
	started := mvTestRunRow(t, s, run.ID)
	marked, err := machinedb.MachineValidationMarkInProgressIfActive(ctx, s.db, run.ID)
	if err != nil || marked == nil || marked.State != machinedb.MachineValidationStateInProgress {
		t.Fatalf("mark in progress: %+v %v", marked, err)
	}
	inProgress := mvTestRunRow(t, s, run.ID)
	mvTestWantChanged(t, "run", started, inProgress, "state")
	mvTestWant(t, "state", inProgress["state"], "InProgress")
	if !machinedb.MachineValidationIsActive(marked) {
		t.Fatal("an InProgress run without end time is active")
	}

	// A terminal run is not dispatched again; an unknown one is nil.
	done, err := machinedb.MachineValidationUpdateEndTimeIfActive(ctx, s.db, run.ID, machinedb.MachineValidationStateSkipped)
	if err != nil || done == nil || done.EndTime == nil || machinedb.MachineValidationIsActive(done) {
		t.Fatalf("complete: %+v %v", done, err)
	}
	terminal := mvTestRunRow(t, s, run.ID)
	for _, runID := range []machinemodel.MachineValidationID{run.ID, "5f0c5c3e-0000-4000-8000-00000000aaaa"} {
		marked, err = machinedb.MachineValidationMarkInProgressIfActive(ctx, s.db, runID)
		if err != nil || marked != nil {
			t.Fatalf("mark in progress on %s: %+v %v", runID, marked, err)
		}
	}
	mvTestWantChanged(t, "terminal run", terminal, mvTestRunRow(t, s, run.ID))

	// A run for a machine that does not exist fails on the machine update.
	missing := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, [32]byte{0x5d, 1}, machinemodel.MachineTypeHost)
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := machinedb.MachineValidationCreateNewRun(ctx, tx, missing, machinedb.MachineValidationDiscovery, machinedb.MachineValidationFilter{})
		return err
	})
	if err == nil {
		t.Fatal("create_new_run for a missing machine succeeded")
	}
	var n int
	_ = s.db.QueryRow("SELECT count(*) FROM machine_validation WHERE machine_id = $1", missing.String()).Scan(&n)
	mvTestWant(t, "runs of the missing machine", n, 0)
}

// --- MachineValidationCompleted ----------------------------------------------------

func TestMVCompletedSuccess(t *testing.T) {
	s := newTestServer(t)
	h := mvTestValidatingHost(t, s)
	mvTestExec(t, s, "UPDATE machines SET on_demand_machine_validation_request = true WHERE id = $1", h.ID.String())
	machineBefore, runBefore := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)
	mvTestWant(t, "state before", runBefore["state"], "Started")

	// The request machine-a-tron sends (api_client.rs:467).
	resp, err := s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: h.pbRun()})
	if err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "response", resp.String(), (&pb.MachineValidationCompletedResponse{}).String())

	machineAfter, runAfter := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)
	mvTestWantChanged(t, "run", runBefore, runAfter, "end_time", "state")
	mvTestWant(t, "state", runAfter["state"], "Success")
	mvTestRecent(t, "end_time", runAfter["end_time"])
	mvTestWantChanged(t, "machine", machineBefore, machineAfter, "last_machine_validation_time", "on_demand_machine_validation_request")
	mvTestRecent(t, "last_machine_validation_time", machineAfter["last_machine_validation_time"])
	mvTestWant(t, "request", machineAfter["on_demand_machine_validation_request"], false)
	mvTestWant(t, "queued", mvTestQueued(t, s, h.ID), 0)

	// A second completion of the same run is accepted and changes nothing.
	if _, err := s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: h.pbRun(), MachineValidationError: ptr("late")}); err != nil {
		t.Fatal(err)
	}
	mvTestWantChanged(t, "run after replay", runAfter, mvTestRunRow(t, s, h.Run))
	mvTestWantChanged(t, "machine after replay", machineAfter, mvTestMachineRow(t, s, h.ID))
}

func TestMVCompletedWithError(t *testing.T) {
	s := newTestServer(t)
	h := mvTestValidatingHost(t, s)
	mvTestExec(t, s, "UPDATE machines SET on_demand_machine_validation_request = true WHERE id = $1", h.ID.String())
	machineBefore, runBefore := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)

	// No caller identity: Core then skips the identity check.
	if _, err := s.MachineValidationCompleted(context.Background(), &pb.MachineValidationCompletedRequest{
		MachineId: h.pbID(), ValidationId: h.pbRun(), MachineValidationError: ptr("scout died"),
	}); err != nil {
		t.Fatal(err)
	}
	machineAfter, runAfter := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)
	mvTestWantChanged(t, "run", runBefore, runAfter, "end_time", "state")
	mvTestWant(t, "state", runAfter["state"], "Failed")
	mvTestWantChanged(t, "machine", machineBefore, machineAfter,
		"failure_details", "health_reports", "last_machine_validation_time", "on_demand_machine_validation_request")

	failure := machineAfter["failure_details"].(map[string]any)
	mvTestRecent(t, "failed_at", failure["failed_at"])
	delete(failure, "failed_at")
	mvTestWant(t, "failure_details", failure, map[string]any{
		"cause": map[string]any{"machinevalidation": map[string]any{"err": "scout died"}}, "source": "scout",
	})

	alerts := mvTestHealthAlerts(t, machineAfter)
	if len(alerts) != 1 {
		t.Fatalf("alerts: %v", alerts)
	}
	alert := alerts[0].(map[string]any)
	mvTestRecent(t, "in_alert_since", alert["in_alert_since"])
	delete(alert, "in_alert_since")
	mvTestWant(t, "alert", alert, map[string]any{
		"id": "FailedValidationTestCompletion", "message": "Validation test failed to run to completion:\nscout died",
		"classifications": []any{"PreventAllocations"},
	})
	mvTestWant(t, "queued", mvTestQueued(t, s, h.ID), 0)
}

func TestMVCompletedWithFailedResult(t *testing.T) {
	s := newTestServer(t)
	h := mvTestValidatingHost(t, s)
	start := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	if _, err := s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: "MvFailing", Description: "d", Command: "/bin/false", Args: "-x", StdErr: "bad", Context: "Discovery", ExitCode: 3,
		StartTime: timestamppb.New(start), EndTime: timestamppb.New(start.Add(time.Second)), ValidationId: h.pbRun(),
	}}); err != nil {
		t.Fatal(err)
	}
	machineBefore, runBefore := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)

	if _, err := s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: h.pbRun()}); err != nil {
		t.Fatal(err)
	}
	machineAfter, runAfter := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)
	mvTestWantChanged(t, "run", runBefore, runAfter, "end_time", "state")
	mvTestWant(t, "state", runAfter["state"], "Failed")
	// The failed result sets failure_details; the health report keeps the
	// alert the result wrote and gets no completion alert.
	// (The request column was NULL and is written false.)
	mvTestWantChanged(t, "machine", machineBefore, machineAfter, "failure_details", "last_machine_validation_time", "on_demand_machine_validation_request")
	mvTestWant(t, "request", []any{machineBefore["on_demand_machine_validation_request"], machineAfter["on_demand_machine_validation_request"]}, []any{nil, false})
	failure := machineAfter["failure_details"].(map[string]any)
	mvTestWant(t, "cause", failure["cause"], map[string]any{"machinevalidation": map[string]any{"err": "MvFailing is failed"}})
	mvTestWant(t, "source", failure["source"], "scout")
	alerts := mvTestHealthAlerts(t, machineAfter)
	if len(alerts) != 1 || alerts[0].(map[string]any)["id"] != "FailedValidationTest" {
		t.Fatalf("alerts: %v", alerts)
	}

	// Both failure channels: the run error writes its alert as well, and the
	// result error is the failure_details written last.
	h2 := mvTestValidatingHost(t, s)
	if _, err := s.PersistValidationResult(h2.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: "MvFailing", Command: "/bin/false", Context: "Discovery", ExitCode: 1, ValidationId: h2.pbRun(),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MachineValidationCompleted(h2.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h2.pbID(), ValidationId: h2.pbRun(), MachineValidationError: ptr("timeout")}); err != nil {
		t.Fatal(err)
	}
	row := mvTestMachineRow(t, s, h2.ID)
	mvTestWant(t, "cause", row["failure_details"].(map[string]any)["cause"], map[string]any{"machinevalidation": map[string]any{"err": "MvFailing is failed"}})
	alerts = mvTestHealthAlerts(t, row)
	if len(alerts) != 2 || alerts[0].(map[string]any)["id"] != "FailedValidationTest" || alerts[1].(map[string]any)["id"] != "FailedValidationTestCompletion" {
		t.Fatalf("alerts: %v", alerts)
	}
}

func TestMVCompletedRejections(t *testing.T) {
	s := newTestServer(t)
	h, other := mvTestValidatingHost(t, s), mvTestValidatingHost(t, s)
	machineBefore, runBefore := mvTestMachineRow(t, s, h.ID), mvTestRunRow(t, s, h.Run)
	otherBefore := mvTestMachineRow(t, s, other.ID)

	_, err := s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{ValidationId: h.pbRun()})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	_, err = s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID()})
	wantStatus(t, err, codes.InvalidArgument, "validation id")
	// The caller's certificate names another machine.
	_, err = s.MachineValidationCompleted(other.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: h.pbRun()})
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not match the requested machine")
	// Unknown validation id.
	_, err = s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{
		MachineId: h.pbID(), ValidationId: &pb.MachineValidationId{Value: "5f0c5c3e-0000-4000-8000-00000000bbbb"}})
	wantStatus(t, err, codes.InvalidArgument, "wrong validation ID")
	// A validation id of another machine.
	_, err = s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: other.pbRun()})
	wantStatus(t, err, codes.InvalidArgument, "validation ID does not belong to provided machine ID")
	// A machine id that does not exist, with a real validation id.
	missing := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, [32]byte{0x5d, 2}, machinemodel.MachineTypeHost)
	_, err = s.MachineValidationCompleted(context.Background(), &pb.MachineValidationCompletedRequest{MachineId: &pb.MachineId{Id: missing.String()}, ValidationId: h.pbRun()})
	wantStatus(t, err, codes.InvalidArgument, "validation ID does not belong to provided machine ID")

	mvTestWantChanged(t, "machine", machineBefore, mvTestMachineRow(t, s, h.ID))
	mvTestWantChanged(t, "run", runBefore, mvTestRunRow(t, s, h.Run))
	mvTestWantChanged(t, "other machine", otherBefore, mvTestMachineRow(t, s, other.ID))

	// A run that already ended (here: the controller skipped it) is left alone
	// and the call still succeeds, without touching the machine.
	if run, err := machinedb.MachineValidationUpdateEndTimeIfActive(context.Background(), s.db, h.Run, machinedb.MachineValidationStateSkipped); err != nil || run == nil {
		t.Fatal(run, err)
	}
	runBefore = mvTestRunRow(t, s, h.Run)
	if _, err := s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: h.pbRun(), MachineValidationError: ptr("x")}); err != nil {
		t.Fatal(err)
	}
	mvTestWantChanged(t, "machine", machineBefore, mvTestMachineRow(t, s, h.ID))
	mvTestWantChanged(t, "run", runBefore, mvTestRunRow(t, s, h.Run))
	mvTestWant(t, "state", runBefore["state"], "Skipped")
}

// --- the RPCs of a scout validation run -------------------------------------------

// mvTestSaveTest stores a legacy test definition as Core's save does.
func mvTestSaveTest(t *testing.T, s *Server, req machinedb.MachineValidationTestAddRequest) *pb.MachineValidationTest {
	t.Helper()
	testID, err := machinedb.MachineValidationSaveTest(context.Background(), s.db, req, configversion.Initial())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.GetMachineValidationTests(context.Background(), &pb.MachineValidationTestsGetRequest{TestId: &testID})
	if err != nil || len(resp.GetTests()) != 1 {
		t.Fatalf("get %s: %v %v", testID, resp, err)
	}
	return resp.GetTests()[0]
}

func mvTestName(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s%x", prefix, b)
}

func TestMVScoutRun(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h, other := mvTestValidatingHost(t, s), mvTestValidatingHost(t, s)

	nameA, nameB := mvTestName("MvRunA"), mvTestName("MvRunB")
	testA := mvTestSaveTest(t, s, machinedb.MachineValidationTestAddRequest{
		Name: nameA, Command: "/bin/a", Args: "--a", Contexts: []string{"Discovery"}, SupportedPlatforms: []string{"mv-platform x"},
		ImgName: ptr("img@sha256:aa"), ExecuteInHost: ptr(true), Timeout: ptr(int64(30)), Components: []string{"Memory", "Compute"},
	})
	testB := mvTestSaveTest(t, s, machinedb.MachineValidationTestAddRequest{Name: nameB, Command: "/bin/b", Args: "", Contexts: []string{"Discovery"}})

	// UpdateMachineValidationRun: what scout sends after selecting tests.
	runBefore := mvTestRunRow(t, s, h.Run)
	_, err := s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{
		ValidationId: h.pbRun(), Total: 3, SelectedTests: []*pb.MachineValidationTest{testA, testB}})
	wantStatus(t, err, codes.InvalidArgument, "total must match selected_tests length")
	_, err = s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{Total: 2})
	wantStatus(t, err, codes.InvalidArgument, "validation id")
	_, err = s.UpdateMachineValidationRun(other.ctx(), &pb.MachineValidationRunRequest{ValidationId: h.pbRun(), Total: 2})
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation run")
	bad := &pb.MachineValidationTest{TestId: "x", Version: "nonsense"}
	_, err = s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{ValidationId: h.pbRun(), Total: 1, SelectedTests: []*pb.MachineValidationTest{bad}})
	wantStatus(t, err, codes.InvalidArgument, "version string nonsense is not valid")
	_, err = s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{ValidationId: h.pbRun(), Total: 1 << 31})
	wantStatus(t, err, codes.InvalidArgument, "total")
	mvTestWantChanged(t, "run after rejections", runBefore, mvTestRunRow(t, s, h.Run))
	mvTestWant(t, "run items after rejections", len(mvTestRows(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE run_id = $1", h.Run.String())), 0)

	resp, err := s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{
		ValidationId: h.pbRun(), Total: 2, DurationToComplete: &durationpb.Duration{Seconds: 90},
		SelectedTests: []*pb.MachineValidationTest{testA, testB}})
	if err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "message", resp.GetMessage(), "Success")
	runAfter := mvTestRunRow(t, s, h.Run)
	mvTestWantChanged(t, "run", runBefore, runAfter, "duration_to_complete", "state", "total")
	mvTestWant(t, "run", []any{runAfter["duration_to_complete"], runAfter["state"], runAfter["total"], runAfter["completed"]},
		[]any{float64(90), "InProgress", float64(2), float64(0)})

	items := mvTestRows(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE run_id = $1 ORDER BY order_index", h.Run.String())
	if len(items) != 2 {
		t.Fatalf("run items: %v", items)
	}
	itemA, itemB := items[0]["id"].(string), items[1]["id"].(string)
	mvTestWant(t, "item A", items[0], map[string]any{
		"id": itemA, "run_id": h.Run.String(), "test_id": testA.GetTestId(), "test_version": testA.GetVersion(), "display_name": nameA,
		"context": "Discovery", "component": "Memory", "state": "Pending", "order_index": float64(0), "attempt": float64(0), "max_attempts": float64(1),
		"timeout_seconds": float64(30), "started_at": nil, "ended_at": nil, "last_heartbeat_at": nil, "skip_reason": nil, "failure_reason": nil,
		"plugin": nil, "plugin_full_host_approved": false,
	})
	mvTestWant(t, "item B", []any{items[1]["test_id"], items[1]["component"], items[1]["order_index"], items[1]["timeout_seconds"], items[1]["display_name"]},
		[]any{testB.GetTestId(), "Compute", float64(1), float64(7200), nameB})
	attempts := mvTestRows(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE run_item_id = ANY($1::uuid[]) ORDER BY command", []string{itemA, itemB})
	if len(attempts) != 2 {
		t.Fatalf("attempts: %v", attempts)
	}
	attemptA := attempts[0]["id"].(string)
	mvTestWant(t, "attempt A", attempts[0], map[string]any{
		"id": attemptA, "run_item_id": itemA, "attempt_number": float64(1), "state": "Pending", "command": "/bin/a", "args": "--a",
		"container_image": "img@sha256:aa", "execute_in_host": true, "exit_code": nil, "failure_classification": nil, "started_at": nil,
		"ended_at": nil, "last_heartbeat_at": nil, "stdout_summary": nil, "stderr_summary": nil,
	})
	mvTestWant(t, "attempt B", []any{attempts[1]["run_item_id"], attempts[1]["command"], attempts[1]["container_image"], attempts[1]["execute_in_host"]},
		[]any{itemB, "/bin/b", nil, false})

	// FindMachineValidationRunItemIds / FindMachineValidationRunItemsByIds.
	ids, err := s.FindMachineValidationRunItemIds(h.ctx(), &pb.MachineValidationRunItemSearchFilter{ValidationId: h.pbRun()})
	if err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "run item ids", []string{ids.GetRunItemIds()[0].GetValue(), ids.GetRunItemIds()[1].GetValue()}, []string{itemA, itemB})
	_, err = s.FindMachineValidationRunItemIds(h.ctx(), &pb.MachineValidationRunItemSearchFilter{})
	wantStatus(t, err, codes.InvalidArgument, "validation id")
	_, err = s.FindMachineValidationRunItemIds(other.ctx(), &pb.MachineValidationRunItemSearchFilter{ValidationId: h.pbRun()})
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation run")
	none, err := s.FindMachineValidationRunItemIds(ctx, &pb.MachineValidationRunItemSearchFilter{ValidationId: &pb.MachineValidationId{Value: "5f0c5c3e-0000-4000-8000-00000000cccc"}})
	if err != nil || len(none.GetRunItemIds()) != 0 {
		t.Fatal(none, err)
	}

	got, err := s.FindMachineValidationRunItemsByIds(h.ctx(), &pb.MachineValidationRunItemsByIdsRequest{RunItemIds: []*pb.UUID{{Value: itemB}, {Value: itemA}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetRunItems()) != 2 {
		t.Fatalf("run items: %v", got)
	}
	mvTestWant(t, "run item A", got.GetRunItems()[0].String(), (&pb.MachineValidationRunItem{
		RunItemId: &pb.UUID{Value: itemA}, ValidationId: h.pbRun(), TestId: testA.GetTestId(), TestVersion: ptr(testA.GetVersion()), DisplayName: nameA,
		Context: "Discovery", Component: ptr("Memory"), State: "Pending", OrderIndex: 0, Attempt: 0, MaxAttempts: 1,
		Timeout: &durationpb.Duration{Seconds: 30}, CurrentAttemptId: &pb.UUID{Value: attemptA},
	}).String())
	mvTestWant(t, "run item B id", got.GetRunItems()[1].GetRunItemId().GetValue(), itemB)
	_, err = s.FindMachineValidationRunItemsByIds(h.ctx(), &pb.MachineValidationRunItemsByIdsRequest{})
	wantStatus(t, err, codes.InvalidArgument, "at least one run_item_id must be provided")
	_, err = s.FindMachineValidationRunItemsByIds(h.ctx(), &pb.MachineValidationRunItemsByIdsRequest{RunItemIds: make([]*pb.UUID, 101)})
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 run_item_ids can be accepted")
	_, err = s.FindMachineValidationRunItemsByIds(other.ctx(), &pb.MachineValidationRunItemsByIdsRequest{RunItemIds: []*pb.UUID{{Value: itemA}}})
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation run")
	_, err = s.FindMachineValidationRunItemsByIds(h.ctx(), &pb.MachineValidationRunItemsByIdsRequest{RunItemIds: []*pb.UUID{{Value: "zz"}}})
	wantStatus(t, err, codes.InvalidArgument, `uuid type conversion error: invalid UUID "zz"`)

	// HeartbeatMachineValidationRun with the test id, as scout sends it.
	hb, err := s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_TestId{TestId: testA.GetTestId()}})
	if err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "heartbeat", []bool{hb.GetAccepted(), hb.GetPluginLaunchAuthorized()}, []bool{true, false})
	runBeat := mvTestRunRow(t, s, h.Run)
	mvTestWantChanged(t, "run", runAfter, runBeat, "last_heartbeat_at")
	mvTestRecent(t, "run heartbeat", runBeat["last_heartbeat_at"])
	itemBeat := mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE id = $1", itemA)
	mvTestWantChanged(t, "item A", items[0], itemBeat, "attempt", "last_heartbeat_at", "started_at", "state")
	mvTestWant(t, "item A", []any{itemBeat["attempt"], itemBeat["state"], itemBeat["started_at"]}, []any{float64(1), "Running", itemBeat["last_heartbeat_at"]})
	attemptBeat := mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE id = $1", attemptA)
	mvTestWantChanged(t, "attempt A", attempts[0], attemptBeat, "last_heartbeat_at", "started_at", "state")
	mvTestWant(t, "attempt A", []any{attemptBeat["state"], attemptBeat["started_at"]}, []any{"Running", runBeat["last_heartbeat_at"]})
	mvTestWantChanged(t, "item B", items[1], mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE id = $1", itemB))

	// A heartbeat for a test that is not in the plan is refused and rolled back.
	hb, err = s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_TestId{TestId: "forge_nope"}})
	if err != nil || hb.GetAccepted() {
		t.Fatal(hb, err)
	}
	mvTestWantChanged(t, "run after refused heartbeat", runBeat, mvTestRunRow(t, s, h.Run))

	// PersistValidationResult for test A, as scout sends it.
	machineBefore := mvTestMachineRow(t, s, h.ID)
	start := time.Now().Add(-10 * time.Second).UTC().Truncate(time.Microsecond)
	end := start.Add(4 * time.Second)
	result := &pb.MachineValidationResult{
		Name: nameA, Description: "desc", Command: "/bin/a2", Args: "--b", StdOut: "all good", StdErr: "", Context: "Discovery", ExitCode: 0,
		StartTime: timestamppb.New(start), EndTime: timestamppb.New(end), ValidationId: h.pbRun(), TestId: ptr(testA.GetTestId()),
	}
	_, err = s.PersistValidationResult(other.ctx(), &pb.MachineValidationResultPostRequest{Result: result})
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation run")
	if _, err := s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: result}); err != nil {
		t.Fatal(err)
	}
	stamp := func(at time.Time) string { return at.Format("2006-01-02T15:04:05.999999-07:00") }
	stampOf := func(v any) string { return stamp(mvTestTime(t, v).UTC()) }
	itemDone := mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE id = $1", itemA)
	mvTestWantChanged(t, "item A", itemBeat, itemDone, "ended_at", "last_heartbeat_at", "started_at", "state")
	mvTestWant(t, "item A", []any{itemDone["state"], stampOf(itemDone["started_at"]), stampOf(itemDone["ended_at"]), stampOf(itemDone["last_heartbeat_at"]), itemDone["attempt"]},
		[]any{"Success", stamp(start), stamp(end), stamp(end), float64(1)})
	attemptDone := mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE id = $1", attemptA)
	mvTestWantChanged(t, "attempt A", attemptBeat, attemptDone, "args", "command", "ended_at", "exit_code", "last_heartbeat_at", "started_at", "state", "stdout_summary")
	mvTestWant(t, "attempt A", []any{attemptDone["state"], attemptDone["command"], attemptDone["args"], attemptDone["exit_code"], attemptDone["stdout_summary"],
		attemptDone["stderr_summary"], attemptDone["failure_classification"], stampOf(attemptDone["started_at"]), stampOf(attemptDone["ended_at"])},
		[]any{"Success", "/bin/a2", "--b", float64(0), "all good", nil, nil, stamp(start), stamp(end)})
	results := mvTestRows(t, s, "SELECT to_jsonb(r) FROM machine_validation_results r WHERE machine_validation_id = $1", h.Run.String())
	if len(results) != 1 {
		t.Fatalf("results: %v", results)
	}
	mvTestWant(t, "result times", []string{stampOf(results[0]["start_time"]), stampOf(results[0]["end_time"])}, []string{stamp(start), stamp(end)})
	delete(results[0], "start_time")
	delete(results[0], "end_time")
	mvTestWant(t, "result row", results[0], map[string]any{
		"machine_validation_id": h.Run.String(), "name": nameA, "description": "desc", "command": "/bin/a2", "args": "--b", "stdout": "all good",
		"stderr": "", "context": "Discovery", "exit_code": float64(0), "test_id": testA.GetTestId(),
	})
	// The results trigger counts the completed test on the run.
	runDone := mvTestRunRow(t, s, h.Run)
	mvTestWantChanged(t, "run", runBeat, runDone, "completed")
	mvTestWant(t, "completed", runDone["completed"], float64(1))
	// A passing result leaves no alert: the machine row is unchanged.
	mvTestWantChanged(t, "machine", machineBefore, mvTestMachineRow(t, s, h.ID))

	// A replay of the same terminal report is ignored.
	if _, err := s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: result}); err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "results after replay", len(mvTestRows(t, s, "SELECT to_jsonb(r) FROM machine_validation_results r WHERE machine_validation_id = $1", h.Run.String())), 1)
	mvTestWantChanged(t, "run after replay", runDone, mvTestRunRow(t, s, h.Run))

	// A failing result for test B without a test id: the id is derived from
	// the name, the attempt is classified and the health report gets an alert.
	if _, err := s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: nameB, Command: "/bin/b", Args: "-q", StdOut: "out", StdErr: "kaput", Context: "Discovery", ExitCode: -1,
		StartTime: timestamppb.New(start), EndTime: timestamppb.New(end), ValidationId: h.pbRun(),
	}}); err != nil {
		t.Fatal(err)
	}
	itemBDone := mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE id = $1", itemB)
	mvTestWant(t, "item B", []any{itemBDone["state"], itemBDone["failure_reason"], itemBDone["skip_reason"], itemBDone["attempt"]}, []any{"Failed", "kaput", nil, float64(1)})
	attemptB := mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE run_item_id = $1", itemB)
	mvTestWant(t, "attempt B", []any{attemptB["state"], attemptB["exit_code"], attemptB["failure_classification"], attemptB["stdout_summary"], attemptB["stderr_summary"]},
		[]any{"Failed", float64(-1), "FrameworkError", "out", "kaput"})
	machineAfter := mvTestMachineRow(t, s, h.ID)
	mvTestWantChanged(t, "machine", machineBefore, machineAfter, "health_reports")
	alerts := mvTestHealthAlerts(t, machineAfter)
	if len(alerts) != 1 {
		t.Fatalf("alerts: %v", alerts)
	}
	alert := alerts[0].(map[string]any)
	mvTestRecent(t, "in_alert_since", alert["in_alert_since"])
	delete(alert, "in_alert_since")
	mvTestWant(t, "alert", alert, map[string]any{
		"id": "FailedValidationTest", "target": nameB, "message": "Failed validation test:\nName:" + nameB + "\nCommand:/bin/b\nArgs:-q",
		"classifications": []any{"PreventAllocations"},
	})
	rowB := mvTestRow(t, s, "SELECT to_jsonb(r) FROM machine_validation_results r WHERE machine_validation_id = $1 AND name = $2", h.Run.String(), nameB)
	mvTestWant(t, "result B test id", rowB["test_id"], "forge_"+strings.ToLower(nameB))
	// The results trigger counts only results with exit code 0.
	mvTestWant(t, "completed", mvTestRunRow(t, s, h.Run)["completed"], float64(1))

	// A test that was not in the plan gets its own run item after the others.
	if _, err := s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: "MvExtra", Command: "/bin/c", StdOut: "  Skipped: no gpu", Context: "Discovery", ValidationId: h.pbRun(),
	}}); err != nil {
		t.Fatal(err)
	}
	extra := mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE run_id = $1 AND test_id = 'forge_mvextra'", h.Run.String())
	mvTestWant(t, "extra item", []any{extra["state"], extra["order_index"], extra["skip_reason"], extra["display_name"], extra["timeout_seconds"], extra["test_version"]},
		[]any{"Skipped", float64(2), "  Skipped: no gpu", "MvExtra", float64(7200), nil})

	// Rejections.
	_, err = s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{})
	wantStatus(t, err, codes.InvalidArgument, "validation result")
	_, err = s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{Name: "x"}})
	wantStatus(t, err, codes.InvalidArgument, "argument validation_id is missing")
	_, err = s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: "x", ValidationId: &pb.MachineValidationId{Value: "5f0c5c3e-0000-4000-8000-00000000dddd"}}})
	wantStatus(t, err, codes.InvalidArgument, "wrong validation ID")
	// The host left the validation state while the run is still active.
	mvTestSetState(t, s, h.ID, machinemodel.ManagedHostStateReady{})
	_, err = s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: "MvWrongState", Command: "c", ValidationId: h.pbRun()}})
	wantStatus(t, err, codes.InvalidArgument, "wrong host machine state")
	mvTestSetState(t, s, h.ID, mvTestValidatingState(h.Run))

	// Completion: a failed result makes the run Failed.
	if _, err := s.MachineValidationCompleted(h.ctx(), &pb.MachineValidationCompletedRequest{MachineId: h.pbID(), ValidationId: h.pbRun()}); err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "final state", mvTestRunRow(t, s, h.Run)["state"], "Failed")

	// After completion: results and run updates are refused or ignored, heartbeats are not accepted.
	count := func() int {
		return len(mvTestRows(t, s, "SELECT to_jsonb(r) FROM machine_validation_results r WHERE machine_validation_id = $1", h.Run.String()))
	}
	n := count()
	if _, err := s.PersistValidationResult(h.ctx(), &pb.MachineValidationResultPostRequest{Result: &pb.MachineValidationResult{
		Name: "MvLate", Command: "c", ValidationId: h.pbRun()}}); err != nil {
		t.Fatal(err)
	}
	mvTestWant(t, "results after completion", count(), n)
	_, err = s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{ValidationId: h.pbRun(), Total: 1})
	wantStatus(t, err, codes.InvalidArgument, "Machine validation run "+h.Run.String()+" is not active")
	hb, err = s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{ValidationId: h.pbRun()})
	if err != nil || hb.GetAccepted() {
		t.Fatal(hb, err)
	}
}

func TestMVHeartbeatTargets(t *testing.T) {
	s := newTestServer(t)
	h, other := mvTestValidatingHost(t, s), mvTestValidatingHost(t, s)
	test := mvTestSaveTest(t, s, machinedb.MachineValidationTestAddRequest{Name: mvTestName("MvBeat"), Command: "/bin/a", Contexts: []string{"Discovery"}})
	if _, err := s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{ValidationId: h.pbRun(), Total: 1, SelectedTests: []*pb.MachineValidationTest{test}}); err != nil {
		t.Fatal(err)
	}
	item := mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE run_id = $1", h.Run.String())
	attempt := mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE run_item_id = $1", item["id"])
	itemID, attemptID := item["id"].(string), attempt["id"].(string)

	_, err := s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{})
	wantStatus(t, err, codes.InvalidArgument, "validation id")
	_, err = s.HeartbeatMachineValidationRun(other.ctx(), &pb.MachineValidationHeartbeatRequest{ValidationId: h.pbRun()})
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation run")

	// No target: only the run is touched. A Started run becomes InProgress.
	fresh := mvTestValidatingHost(t, s)
	freshBefore := mvTestRunRow(t, s, fresh.Run)
	hb, err := s.HeartbeatMachineValidationRun(fresh.ctx(), &pb.MachineValidationHeartbeatRequest{ValidationId: fresh.pbRun()})
	if err != nil || !hb.GetAccepted() || hb.GetPluginLaunchAuthorized() {
		t.Fatal(hb, err)
	}
	freshAfter := mvTestRunRow(t, s, fresh.Run)
	mvTestWantChanged(t, "run", freshBefore, freshAfter, "last_heartbeat_at", "state")
	mvTestWant(t, "state", freshAfter["state"], "InProgress")

	// Run item id target.
	hb, err = s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_RunItemId{RunItemId: &pb.UUID{Value: itemID}}})
	if err != nil || !hb.GetAccepted() {
		t.Fatal(hb, err)
	}
	mvTestWant(t, "item state", mvTestRow(t, s, "SELECT to_jsonb(i) FROM machine_validation_run_items i WHERE id = $1", itemID)["state"], "Running")
	mvTestWant(t, "attempt state", mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE id = $1", attemptID)["state"], "Running")
	// Attempt id target.
	started := mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE id = $1", attemptID)
	hb, err = s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_AttemptId{AttemptId: &pb.UUID{Value: attemptID}}})
	if err != nil || !hb.GetAccepted() {
		t.Fatal(hb, err)
	}
	mvTestWantChanged(t, "attempt", started, mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE id = $1", attemptID), "last_heartbeat_at")

	// A target of another run is not accepted and leaves that run untouched.
	runBefore := mvTestRunRow(t, s, fresh.Run)
	hb, err = s.HeartbeatMachineValidationRun(fresh.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: fresh.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_AttemptId{AttemptId: &pb.UUID{Value: attemptID}}})
	if err != nil || hb.GetAccepted() {
		t.Fatal(hb, err)
	}
	mvTestWantChanged(t, "other run", runBefore, mvTestRunRow(t, s, fresh.Run))
	_, err = s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_RunItemId{RunItemId: &pb.UUID{Value: "nope"}}})
	wantStatus(t, err, codes.InvalidArgument, `uuid type conversion error: invalid UUID "nope"`)

	// A terminal item refuses the heartbeat; the run heartbeat written before
	// the item check is rolled back.
	mvTestExec(t, s, "UPDATE machine_validation_run_items SET state = 'Success' WHERE id = $1", itemID)
	runBefore = mvTestRunRow(t, s, h.Run)
	hb, err = s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
		ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_TestId{TestId: test.GetTestId()}})
	if err != nil || hb.GetAccepted() {
		t.Fatal(hb, err)
	}
	mvTestWantChanged(t, "run", runBefore, mvTestRunRow(t, s, h.Run))

	// Plugin launch authorisation. No active plugin item: not accepted.
	launch := func(testID string) (*pb.MachineValidationHeartbeatResponse, error) {
		return s.HeartbeatMachineValidationRun(h.ctx(), &pb.MachineValidationHeartbeatRequest{
			ValidationId: h.pbRun(), Target: &pb.MachineValidationHeartbeatRequest_PluginLaunchTestId{PluginLaunchTestId: testID}})
	}
	hb, err = launch(test.GetTestId())
	if err != nil || hb.GetAccepted() || hb.GetPluginLaunchAuthorized() {
		t.Fatal(hb, err)
	}
	// An active plugin item with unapproved full-host access is refused as
	// Core does; past that point the site policy check is not ported.
	mvTestExec(t, s, `UPDATE machine_validation_run_items SET state = 'Running',
		plugin = '{"type":"container","image":"r.example.com/p@sha256:00","entrypoint":["/p"],"parameters_json":"{}","privileged":true,"host_access_full":true}'::jsonb WHERE id = $1`, itemID)
	_, err = launch(test.GetTestId())
	wantStatus(t, err, codes.FailedPrecondition, "plugin full-host access is not approved for this revision")
	mvTestExec(t, s, "UPDATE machine_validation_run_items SET plugin_full_host_approved = true WHERE id = $1", itemID)
	_, err = launch(test.GetTestId())
	wantStatus(t, err, codes.Unimplemented, "HeartbeatMachineValidationRun with plugin_launch_test_id: machine validation plugin policy validation (validate_machine_validation_plugin, machine-validation-adapters) is not ported")
	mvTestWantChanged(t, "run", runBefore, mvTestRunRow(t, s, h.Run))
}

func TestMVAttemptLogs(t *testing.T) {
	s := newTestServer(t)
	h, other := mvTestValidatingHost(t, s), mvTestValidatingHost(t, s)
	test := mvTestSaveTest(t, s, machinedb.MachineValidationTestAddRequest{Name: mvTestName("MvLog"), Command: "/bin/a", Contexts: []string{"Discovery"}})
	if _, err := s.UpdateMachineValidationRun(h.ctx(), &pb.MachineValidationRunRequest{ValidationId: h.pbRun(), Total: 1, SelectedTests: []*pb.MachineValidationTest{test}}); err != nil {
		t.Fatal(err)
	}
	var attemptID string
	if err := s.db.QueryRow(`SELECT a.id FROM machine_validation_attempts a JOIN machine_validation_run_items i ON i.id = a.run_item_id WHERE i.run_id = $1`, h.Run.String()).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	const (
		stdout = pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_STDOUT
		stderr = pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_STDERR
	)
	appendLog := func(srv *Server, ctx context.Context, seq uint32, stream pb.MachineValidationAttemptLogStream, content string) (*pb.MachineValidationAttemptLogAppendResponse, error) {
		return srv.AppendMachineValidationAttemptLog(ctx, &pb.MachineValidationAttemptLogAppendRequest{AttemptId: &pb.UUID{Value: attemptID}, Sequence: seq, Stream: stream, Content: content})
	}
	logs := func() []map[string]any {
		return mvTestRows(t, s, "SELECT to_jsonb(l) - 'created_at' FROM machine_validation_attempt_logs l WHERE attempt_id = $1 ORDER BY sequence", attemptID)
	}
	accepted := func(resp *pb.MachineValidationAttemptLogAppendResponse, err error, wantAccepted, wantTruncated bool) {
		t.Helper()
		if err != nil || resp.GetAccepted() != wantAccepted || resp.GetTruncated() != wantTruncated {
			t.Fatalf("append: %v %v, want accepted=%v truncated=%v", resp, err, wantAccepted, wantTruncated)
		}
	}

	// Identity and argument checks, in Core's order.
	_, err := appendLog(s, context.Background(), 1, stdout, "x")
	wantStatus(t, err, codes.Unauthenticated, "machine identity is required to append attempt logs")
	_, err = s.AppendMachineValidationAttemptLog(h.ctx(), &pb.MachineValidationAttemptLogAppendRequest{Sequence: 1, Stream: stdout, Content: "x"})
	wantStatus(t, err, codes.InvalidArgument, "attempt id")
	_, err = appendLog(s, h.ctx(), 1<<31, stdout, "x")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log sequence is too large")
	_, err = appendLog(s, h.ctx(), 1, 0, "x")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log stream must be stdout or stderr")
	_, err = appendLog(s, h.ctx(), 1, 7, "x")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log stream is invalid")
	_, err = s.AppendMachineValidationAttemptLog(h.ctx(), &pb.MachineValidationAttemptLogAppendRequest{
		AttemptId: &pb.UUID{Value: "5f0c5c3e-0000-4000-8000-00000000eeee"}, Sequence: 1, Stream: stdout, Content: "x"})
	wantStatus(t, err, codes.NotFound, "machine validation attempt not found")
	_, err = appendLog(s, other.ctx(), 1, stdout, "x")
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation attempt")
	_, err = appendLog(s, h.ctx(), 0, stdout, "x")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log sequence must be greater than zero")
	_, err = appendLog(s, h.ctx(), 1, stdout, "")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log content must not be empty")
	_, err = appendLog(s, h.ctx(), 1, stdout, strings.Repeat("a", 16*1024+1))
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log chunk exceeds 16384 bytes")
	_, err = appendLog(s, h.ctx(), 2, stdout, "x")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log sequence must follow 0")
	mvTestWant(t, "logs after rejections", len(logs()), 0)

	// Appends, an idempotent retry and a conflicting reuse of a sequence.
	resp, err := appendLog(s, h.ctx(), 1, stdout, "first\n")
	accepted(resp, err, true, false)
	resp, err = appendLog(s, h.ctx(), 2, stderr, "second\n")
	accepted(resp, err, true, false)
	resp, err = appendLog(s, h.ctx(), 2, stderr, "second\n")
	accepted(resp, err, true, false)
	_, err = appendLog(s, h.ctx(), 2, stdout, "second\n")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log sequence was already used by a different chunk")
	mvTestWant(t, "logs", logs(), []map[string]any{
		{"attempt_id": attemptID, "sequence": float64(1), "stream": "stdout", "content": "first\n"},
		{"attempt_id": attemptID, "sequence": float64(2), "stream": "stderr", "content": "second\n"},
	})

	// Site limits: a per-attempt limit truncates, disabled storage discards,
	// an unsafe config is a failed precondition.
	small := New(s.db, Config{MachineValidation: MachineValidationConfig{AttemptLogs: &MachineValidationAttemptLogConfig{Enabled: true, MaxChunkBytes: 8, MaxAttemptBytes: 16}}})
	resp, err = appendLog(small, h.ctx(), 3, stdout, "1234")
	accepted(resp, err, false, true)
	_, err = appendLog(small, h.ctx(), 3, stdout, "123456789")
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log chunk exceeds 8 bytes")
	resp, err = appendLog(small, h.ctx(), 3, stdout, "123")
	accepted(resp, err, true, false)
	disabled := New(s.db, Config{MachineValidation: MachineValidationConfig{AttemptLogs: &MachineValidationAttemptLogConfig{}}})
	resp, err = appendLog(disabled, h.ctx(), 4, stdout, "x")
	accepted(resp, err, false, false)
	unsafe := New(s.db, Config{MachineValidation: MachineValidationConfig{AttemptLogs: &MachineValidationAttemptLogConfig{Enabled: true, MaxChunkBytes: 32, MaxAttemptBytes: 16}}})
	_, err = appendLog(unsafe, h.ctx(), 4, stdout, "x")
	wantStatus(t, err, codes.FailedPrecondition, "attempt-log max_chunk_bytes must not exceed max_attempt_bytes")
	mvTestWant(t, "log count", len(logs()), 3)

	// GetMachineValidationAttemptLogs.
	admin := WithCaller(context.Background(), Caller{HasAuthContext: true, ExternalUser: true})
	get := func(ctx context.Context, after, limit uint32) (*pb.MachineValidationAttemptLogList, error) {
		return s.GetMachineValidationAttemptLogs(ctx, &pb.MachineValidationAttemptLogGetRequest{AttemptId: &pb.UUID{Value: attemptID}, AfterSequence: after, Limit: limit})
	}
	_, err = get(context.Background(), 0, 0)
	wantStatus(t, err, codes.Unauthenticated, "authentication is required to read attempt logs")
	_, err = get(WithCaller(context.Background(), Caller{HasAuthContext: true}), 0, 0)
	wantStatus(t, err, codes.PermissionDenied, "only a site admin or machine identity may read attempt logs")
	_, err = get(admin, 0, 101)
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log limit must not exceed 100")
	_, err = s.GetMachineValidationAttemptLogs(admin, &pb.MachineValidationAttemptLogGetRequest{})
	wantStatus(t, err, codes.InvalidArgument, "attempt id")
	_, err = get(admin, 1<<31, 0)
	wantStatus(t, err, codes.InvalidArgument, "machine validation attempt log after_sequence is too large")
	_, err = get(other.ctx(), 0, 0)
	wantStatus(t, err, codes.PermissionDenied, "machine identity does not own this machine validation attempt")
	_, err = s.GetMachineValidationAttemptLogs(admin, &pb.MachineValidationAttemptLogGetRequest{AttemptId: &pb.UUID{Value: "5f0c5c3e-0000-4000-8000-00000000eeee"}})
	wantStatus(t, err, codes.NotFound, "machine validation attempt not found")

	page, err := get(h.ctx(), 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.GetChunks()) != 2 || !page.GetHasMore() {
		t.Fatalf("page: %v", page)
	}
	first := page.GetChunks()[0]
	if d := time.Since(first.GetCreatedAt().AsTime()); d < -time.Minute || d > 5*time.Minute {
		t.Fatalf("created_at: %v", first.GetCreatedAt())
	}
	first.CreatedAt = nil
	mvTestWant(t, "chunk 1", first.String(), (&pb.MachineValidationAttemptLogChunk{AttemptId: &pb.UUID{Value: attemptID}, Sequence: 1, Stream: stdout, Content: "first\n"}).String())
	mvTestWant(t, "chunk 2", []any{page.GetChunks()[1].GetSequence(), page.GetChunks()[1].GetStream(), page.GetChunks()[1].GetContent()}, []any{uint32(2), stderr, "second\n"})
	page, err = get(admin, 2, 0)
	if err != nil || len(page.GetChunks()) != 1 || page.GetHasMore() || page.GetChunks()[0].GetContent() != "123" {
		t.Fatalf("page: %v %v", page, err)
	}
	page, err = disabled.GetMachineValidationAttemptLogs(admin, &pb.MachineValidationAttemptLogGetRequest{})
	if err != nil || len(page.GetChunks()) != 0 || page.GetHasMore() {
		t.Fatalf("page: %v %v", page, err)
	}

	// A terminal attempt takes no more chunks; a retry of a stored chunk is still accepted.
	mvTestExec(t, s, "UPDATE machine_validation_attempts SET state = 'Success' WHERE id = $1", attemptID)
	resp, err = appendLog(s, h.ctx(), 4, stdout, "late")
	accepted(resp, err, false, false)
	resp, err = appendLog(s, h.ctx(), 1, stdout, "first\n")
	accepted(resp, err, true, false)
	mvTestWant(t, "log count", len(logs()), 3)

	// GetMachineValidationAttempt / FindMachineValidationAttempts.
	attempt, err := s.GetMachineValidationAttempt(context.Background(), &pb.MachineValidationAttemptGetRequest{AttemptId: &pb.UUID{Value: attemptID}})
	if err != nil {
		t.Fatal(err)
	}
	row := mvTestRow(t, s, "SELECT to_jsonb(a) FROM machine_validation_attempts a WHERE id = $1", attemptID)
	mvTestWant(t, "attempt", attempt.String(), (&pb.MachineValidationAttempt{
		AttemptId: &pb.UUID{Value: attemptID}, RunItemId: &pb.UUID{Value: row["run_item_id"].(string)}, AttemptNumber: 1, State: "Success",
		Command: ptr("/bin/a"), Args: ptr(""), ExecuteInHost: ptr(false),
	}).String())
	_, err = s.GetMachineValidationAttempt(context.Background(), &pb.MachineValidationAttemptGetRequest{})
	wantStatus(t, err, codes.InvalidArgument, "attempt id")
	_, err = s.GetMachineValidationAttempt(context.Background(), &pb.MachineValidationAttemptGetRequest{AttemptId: &pb.UUID{Value: "5f0c5c3e-0000-4000-8000-00000000eeee"}})
	wantStatus(t, err, codes.NotFound, "machine_validation_attempt not found: 5f0c5c3e-0000-4000-8000-00000000eeee")
	found, err := s.FindMachineValidationAttempts(context.Background(), &pb.MachineValidationAttemptSearchFilter{RunItemId: &pb.UUID{Value: row["run_item_id"].(string)}})
	if err != nil || len(found.GetAttempts()) != 1 || found.GetAttempts()[0].String() != attempt.String() {
		t.Fatalf("attempts: %v %v", found, err)
	}
	_, err = s.FindMachineValidationAttempts(context.Background(), &pb.MachineValidationAttemptSearchFilter{})
	wantStatus(t, err, codes.InvalidArgument, "run item id")
}

// --- external configs ---------------------------------------------------------------

func TestMVExternalConfig(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	nameA, nameB := mvTestName("mvcfg-a-"), mvTestName("mvcfg-b-")
	mvTestExec(t, s, "INSERT INTO machine_validation_external_config (name, description, config, version) VALUES ($1, 'first', $2, 'V3-T1700000000123456')", nameA, []byte("a: 1\n"))
	mvTestExec(t, s, "INSERT INTO machine_validation_external_config (name, description, config, version) VALUES ($1, '', $2, 'V1-T1700000001000000')", nameB, []byte{0, 1, 2})

	// What scout asks for (machine-validation/src/machine_validation.rs:518).
	got, err := s.GetMachineValidationExternalConfig(ctx, &pb.GetMachineValidationExternalConfigRequest{Name: nameA})
	if err != nil {
		t.Fatal(err)
	}
	wantA := &pb.MachineValidationExternalConfig{Name: nameA, Description: ptr("first"), Config: []byte("a: 1\n"), Version: "3",
		Timestamp: timestamppb.New(time.UnixMicro(1700000000123456))}
	mvTestWant(t, "config", got.GetConfig().String(), wantA.String())
	_, err = s.GetMachineValidationExternalConfig(ctx, &pb.GetMachineValidationExternalConfigRequest{Name: "mvcfg-missing"})
	wantStatus(t, err, codes.NotFound, "machine_validation_external_config not found: mvcfg-missing")

	list, err := s.GetMachineValidationExternalConfigs(ctx, &pb.GetMachineValidationExternalConfigsRequest{Names: []string{nameB, "mvcfg-missing", nameA}})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, c := range list.GetConfigs() {
		names = append(names, c.GetName())
	}
	sort.Strings(names)
	mvTestWant(t, "named configs", names, []string{nameA, nameB})
	// No names lists every config.
	list, err = s.GetMachineValidationExternalConfigs(ctx, &pb.GetMachineValidationExternalConfigsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var total int
	_ = s.db.QueryRow("SELECT count(*) FROM machine_validation_external_config").Scan(&total)
	seen := map[string]string{}
	for _, c := range list.GetConfigs() {
		seen[c.GetName()] = c.String()
	}
	if len(list.GetConfigs()) < 2 || len(list.GetConfigs()) > total+2 || seen[nameA] != wantA.String() || seen[nameB] == "" {
		t.Fatalf("all configs: %d of %d, %v", len(list.GetConfigs()), total, seen)
	}

	_, err = s.AddUpdateMachineValidationExternalConfig(ctx, &pb.AddUpdateMachineValidationExternalConfigRequest{Name: nameA, Config: []byte("changed")})
	wantStatus(t, err, codes.FailedPrecondition, "machine validation definition mutations are disabled until add/update paths are hardened")
	mvTestWant(t, "config after rejected update", mvTestRow(t, s, "SELECT to_jsonb(c) FROM machine_validation_external_config c WHERE name = $1", nameA)["version"], "V3-T1700000000123456")

	if _, err := s.RemoveMachineValidationExternalConfig(ctx, &pb.RemoveMachineValidationExternalConfigRequest{Name: nameA}); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = s.db.QueryRow("SELECT count(*) FROM machine_validation_external_config WHERE name = ANY($1)", []string{nameA, nameB}).Scan(&n)
	mvTestWant(t, "configs left", n, 1)
	_, err = s.RemoveMachineValidationExternalConfig(ctx, &pb.RemoveMachineValidationExternalConfigRequest{Name: nameA})
	wantStatus(t, err, codes.NotFound, "machine_validation_external_config not found: "+nameA)
}

// --- test definitions ---------------------------------------------------------------

func TestMVTests(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := mvTestName("MvDef")
	testID := "forge_" + strings.ToLower(name)
	v1 := configversion.Initial()
	if _, err := machinedb.MachineValidationSaveTest(ctx, s.db, machinedb.MachineValidationTestAddRequest{
		Name: name, Description: ptr("a test"), Command: "/bin/t", Args: "-v", Contexts: []string{"Discovery", "OnDemand"},
		SupportedPlatforms: []string{"Dell R750:x", "sku-1"}, CustomTags: []string{"mvtag-" + name}, PreCondition: ptr("true"), ContainerArg: ptr("--rm"),
		ExtraOutputFile: ptr("/o"), ExtraErrFile: ptr("/e"), ExternalConfigFile: ptr("/c"), ReadOnly: ptr(true),
	}, v1); err != nil {
		t.Fatal(err)
	}
	row := mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1", testID)

	// GetMachineValidationTests: what scout asks for is the tests of its
	// platform and contexts; the filters are Core's.
	get := func(req *pb.MachineValidationTestsGetRequest) []*pb.MachineValidationTest {
		t.Helper()
		resp, err := s.GetMachineValidationTests(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetTests()
	}
	tests := get(&pb.MachineValidationTestsGetRequest{TestId: ptr(strings.ToUpper(testID))})
	if len(tests) != 1 {
		t.Fatalf("tests: %v", tests)
	}
	modified := mvTestTime(t, row["last_modified_at"]).UTC()
	want := &pb.MachineValidationTest{
		TestId: testID, Name: name, Description: ptr("a test"), Contexts: []string{"Discovery", "OnDemand"}, ExecuteInHost: ptr(false),
		ContainerArg: ptr("--rm"), Command: "/bin/t", Args: "-v", ExtraErrFile: ptr("/e"), ExternalConfigFile: ptr("/c"), PreCondition: ptr("true"),
		Timeout: ptr(int64(7200)), ExtraOutputFile: ptr("/o"), Version: v1.VersionString(), SupportedPlatforms: []string{"dell_r750_x", "sku_1"},
		ModifiedBy: "User", Verified: false, ReadOnly: true, CustomTags: []string{"mvtag-" + name}, Components: []string{"Compute"},
		LastModifiedAt: mvDisplayTime(modified), IsEnabled: true,
	}
	mvTestWant(t, "test", tests[0].String(), want.String())
	if !strings.HasSuffix(want.GetLastModifiedAt(), " UTC") || !strings.HasPrefix(want.GetLastModifiedAt(), modified.Format("2006-01-02 15:04:05")) {
		t.Fatalf("last_modified_at %q", want.GetLastModifiedAt())
	}
	one := func(req *pb.MachineValidationTestsGetRequest) int {
		n := 0
		for _, x := range get(req) {
			if x.GetTestId() == testID {
				n++
			}
		}
		return n
	}
	mvTestWant(t, "by platform and context", one(&pb.MachineValidationTestsGetRequest{SupportedPlatforms: []string{"sku_1", "other"}, Contexts: []string{"OnDemand"}}), 1)
	mvTestWant(t, "by other platform", one(&pb.MachineValidationTestsGetRequest{SupportedPlatforms: []string{"other"}}), 0)
	mvTestWant(t, "by other context", one(&pb.MachineValidationTestsGetRequest{TestId: &testID, Contexts: []string{"Cleanup"}}), 0)
	mvTestWant(t, "by tag", len(get(&pb.MachineValidationTestsGetRequest{CustomTags: []string{"mvtag-" + name}})), 1)
	mvTestWant(t, "by read_only", one(&pb.MachineValidationTestsGetRequest{TestId: &testID, ReadOnly: ptr(false)}), 0)
	mvTestWant(t, "by version", one(&pb.MachineValidationTestsGetRequest{TestId: &testID, Version: ptr(v1.VersionString())}), 1)
	mvTestWant(t, "by other version", one(&pb.MachineValidationTestsGetRequest{TestId: &testID, Version: ptr("V9-T1")}), 0)
	mvTestWant(t, "by enabled and verified", one(&pb.MachineValidationTestsGetRequest{TestId: &testID, IsEnabled: ptr(true), Verified: ptr(false)}), 1)
	mvTestWant(t, "by verified", one(&pb.MachineValidationTestsGetRequest{TestId: &testID, Verified: ptr(true)}), 0)
	// Without filters every revision is listed, newest version first.
	all := get(&pb.MachineValidationTestsGetRequest{})
	var total int
	_ = s.db.QueryRow("SELECT count(*) FROM machine_validation_tests").Scan(&total)
	if len(all) < 2 || len(all) > total || one(&pb.MachineValidationTestsGetRequest{}) != 1 {
		t.Fatalf("all tests: %d of %d", len(all), total)
	}

	// MachineValidationTestVerfied.
	_, err := s.MachineValidationTestVerfied(ctx, &pb.MachineValidationTestVerfiedRequest{TestId: testID, Version: "V9-T1"})
	wantStatus(t, err, codes.NotFound, "machine validation test "+testID+" revision V9-T1 was not found")
	verified, err := s.MachineValidationTestVerfied(ctx, &pb.MachineValidationTestVerfiedRequest{TestId: testID, Version: v1.VersionString()})
	if err != nil || verified.GetMessage() != "Success" {
		t.Fatal(verified, err)
	}
	after := mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1", testID)
	mvTestWantChanged(t, "verified", row, after, "last_modified_at", "verified")
	mvTestWant(t, "verified", after["verified"], true)

	// MachineValidationTestEnableDisableTest keeps the verified flag.
	_, err = s.MachineValidationTestEnableDisableTest(ctx, &pb.MachineValidationTestEnableDisableTestRequest{TestId: "forge_mvnone", Version: "V1-T1"})
	wantStatus(t, err, codes.NotFound, "machine validation test forge_mvnone revision V1-T1 was not found")
	toggled, err := s.MachineValidationTestEnableDisableTest(ctx, &pb.MachineValidationTestEnableDisableTestRequest{TestId: testID, Version: v1.VersionString(), IsEnabled: false})
	if err != nil || toggled.GetMessage() != "Success" {
		t.Fatal(toggled, err)
	}
	disabled := mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1", testID)
	mvTestWantChanged(t, "disabled", after, disabled, "is_enabled", "last_modified_at")
	mvTestWant(t, "is_enabled", disabled["is_enabled"], false)

	// MachineValidationTestNextVersion clones the latest revision.
	_, err = s.MachineValidationTestNextVersion(ctx, &pb.MachineValidationTestNextVersionRequest{TestId: "forge_mvnone"})
	wantStatus(t, err, codes.NotFound, "machine validation test forge_mvnone was not found")
	next, err := s.MachineValidationTestNextVersion(ctx, &pb.MachineValidationTestNextVersionRequest{TestId: testID})
	if err != nil {
		t.Fatal(err)
	}
	nextVersion, err := configversion.Parse(next.GetVersion())
	if err != nil || nextVersion.VersionNr() != 2 || next.GetTestId() != testID {
		t.Fatalf("next version: %v %v", next, err)
	}
	clone := mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1 AND version = $2", testID, next.GetVersion())
	// The clone is unverified and not read-only; everything else carries over.
	mvTestWantChanged(t, "clone", disabled, clone, "last_modified_at", "read_only", "verified", "version")
	mvTestWant(t, "clone flags", []any{clone["read_only"], clone["verified"], clone["is_enabled"], clone["modified_by"]}, []any{false, false, false, "User"})
	revisions := get(&pb.MachineValidationTestsGetRequest{TestId: &testID})
	mvTestWant(t, "revision order", []string{revisions[0].GetVersion(), revisions[1].GetVersion()}, []string{next.GetVersion(), v1.VersionString()})

	// Definition mutations are disabled in Core.
	const disabledMsg = "machine validation definition mutations are disabled until add/update paths are hardened"
	_, err = s.AddMachineValidationTest(ctx, &pb.MachineValidationTestAddRequest{Name: "MvNew", Command: "/bin/x"})
	wantStatus(t, err, codes.FailedPrecondition, disabledMsg)
	_, err = s.UpdateMachineValidationTest(ctx, &pb.MachineValidationTestUpdateRequest{TestId: testID, Version: v1.VersionString(),
		Payload: &pb.MachineValidationTestUpdateRequest_Payload{Command: ptr("/bin/y")}})
	wantStatus(t, err, codes.FailedPrecondition, disabledMsg)
	_, err = s.UpdateMachineValidationTest(ctx, &pb.MachineValidationTestUpdateRequest{TestId: testID, Version: v1.VersionString()})
	wantStatus(t, err, codes.FailedPrecondition, disabledMsg)
	plugin := &pb.MachineValidationPlugin{Image: "r.example.com/p@sha256:00", Entrypoint: []string{"/p"}}
	_, err = s.UpdateMachineValidationTest(ctx, &pb.MachineValidationTestUpdateRequest{TestId: testID, Version: v1.VersionString(),
		Payload: &pb.MachineValidationTestUpdateRequest_Payload{Plugin: plugin}})
	wantStatus(t, err, codes.InvalidArgument, "plugin revisions are immutable; create the next revision before changing a plugin")
	_, err = s.AddMachineValidationTest(ctx, &pb.MachineValidationTestAddRequest{Name: "MvNew", Plugin: plugin, Timeout: ptr(int64(0))})
	wantStatus(t, err, codes.InvalidArgument, "plugin timeout must be between 1 and 86400 seconds")
	_, err = s.AddMachineValidationTest(ctx, &pb.MachineValidationTestAddRequest{Name: "MvNew", Plugin: plugin})
	wantStatus(t, err, codes.Unimplemented, "AddMachineValidationTest with a plugin: machine validation plugin policy validation (validate_machine_validation_plugin, machine-validation-adapters) is not ported")
	var n int
	_ = s.db.QueryRow("SELECT count(*) FROM machine_validation_tests WHERE test_id = 'forge_mvnew'").Scan(&n)
	mvTestWant(t, "rejected adds", n, 0)
	mvTestWant(t, "command after rejected update", mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1 AND version = $2", testID, v1.VersionString())["command"], "/bin/t")

	// MachineValidationTestApproveFullHost.
	_, err = s.MachineValidationTestApproveFullHost(ctx, &pb.MachineValidationTestFullHostApprovalRequest{TestId: testID, Version: "V9-T1"})
	wantStatus(t, err, codes.NotFound, "machine validation test "+testID+" revision V9-T1 was not found")
	_, err = s.MachineValidationTestApproveFullHost(ctx, &pb.MachineValidationTestFullHostApprovalRequest{TestId: testID, Version: v1.VersionString()})
	wantStatus(t, err, codes.InvalidArgument, "full host approval is only valid for plugin revisions")

	// A stored plugin revision: read back with its plugin; the paths that
	// need the plugin policy check answer Unimplemented and write nothing.
	pluginName := mvTestName("MvPlugin")
	pluginID := "forge_" + strings.ToLower(pluginName)
	if _, err := machinedb.MachineValidationSaveTest(ctx, s.db, machinedb.MachineValidationTestAddRequest{
		Name: pluginName, Contexts: []string{"OnDemand"}, IsEnabled: ptr(true),
		Plugin: &machinedb.MachineValidationPlugin{PluginType: "container", Image: "r.example.com/p@sha256:00", Entrypoint: []string{"/p", "-x"}, ParametersJSON: "{}", Privileged: true},
	}, v1); err != nil {
		t.Fatal(err)
	}
	pluginRow := mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1", pluginID)
	mvTestWant(t, "plugin column", pluginRow["plugin"], map[string]any{
		"type": "container", "image": "r.example.com/p@sha256:00", "entrypoint": []any{"/p", "-x"}, "parameters_json": "{}", "privileged": true, "host_access_full": false,
	})
	mvTestWant(t, "plugin is stored disabled", pluginRow["is_enabled"], false)
	stored := get(&pb.MachineValidationTestsGetRequest{TestId: &pluginID})
	mvTestWant(t, "plugin", stored[0].GetPlugin().String(), (&pb.MachineValidationPlugin{
		Type: "container", Image: "r.example.com/p@sha256:00", Entrypoint: []string{"/p", "-x"}, ParametersJson: "{}", Privileged: true}).String())
	_, err = s.MachineValidationTestApproveFullHost(ctx, &pb.MachineValidationTestFullHostApprovalRequest{TestId: pluginID, Version: v1.VersionString()})
	wantStatus(t, err, codes.InvalidArgument, "only full host plugin revisions can receive full host approval")
	_, err = s.MachineValidationTestEnableDisableTest(ctx, &pb.MachineValidationTestEnableDisableTestRequest{TestId: pluginID, Version: v1.VersionString(), IsEnabled: true})
	wantStatus(t, err, codes.Unimplemented, "MachineValidationTestEnableDisableTest enabling a plugin revision: machine validation plugin policy validation (validate_machine_validation_plugin, machine-validation-adapters) is not ported")
	mvTestExec(t, s, `UPDATE machine_validation_tests SET plugin = jsonb_set(plugin, '{host_access_full}', 'true') WHERE test_id = $1`, pluginID)
	pluginRow = mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1", pluginID)
	_, err = s.MachineValidationTestApproveFullHost(ctx, &pb.MachineValidationTestFullHostApprovalRequest{TestId: pluginID, Version: v1.VersionString()})
	wantStatus(t, err, codes.Unimplemented, "MachineValidationTestApproveFullHost: machine validation plugin policy validation (validate_machine_validation_plugin, machine-validation-adapters) is not ported")
	mvTestWantChanged(t, "plugin row", pluginRow, mvTestRow(t, s, "SELECT to_jsonb(x) FROM machine_validation_tests x WHERE test_id = $1", pluginID))
	// Disabling a plugin revision needs no policy check.
	if _, err := s.MachineValidationTestEnableDisableTest(ctx, &pb.MachineValidationTestEnableDisableTestRequest{TestId: pluginID, Version: v1.VersionString(), IsEnabled: false}); err != nil {
		t.Fatal(err)
	}
}

// --- on-demand runs, run and result listings ----------------------------------------

func TestMVOnDemandRunsAndResults(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	id := mvTestNewMachine(t, s, machinemodel.ManagedHostStateReady{})
	pbID := &pb.MachineId{Id: id.String()}
	before := mvTestMachineRow(t, s, id)

	_, err := s.OnDemandMachineValidation(ctx, &pb.MachineValidationOnDemandRequest{})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	_, err = s.OnDemandMachineValidation(ctx, &pb.MachineValidationOnDemandRequest{MachineId: pbID, Action: pb.MachineValidationOnDemandRequest_Stop})
	wantStatus(t, err, codes.InvalidArgument, "cannot stop an on-demand validation request")
	missing := machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, [32]byte{0x5d, 3}, machinemodel.MachineTypeHost)
	_, err = s.OnDemandMachineValidation(ctx, &pb.MachineValidationOnDemandRequest{MachineId: &pb.MachineId{Id: missing.String()}})
	wantStatus(t, err, codes.InvalidArgument, "machine id "+missing.String()+" not found")
	busy := mvTestValidatingHost(t, s)
	_, err = s.OnDemandMachineValidation(ctx, &pb.MachineValidationOnDemandRequest{MachineId: busy.pbID()})
	wantStatus(t, err, codes.InvalidArgument, "On demand machine validation requires the machine to be in the Ready state.  It is currently in state: "+
		machinemodel.Display(mvTestValidatingState(busy.Run)))
	mvTestWantChanged(t, "machine after rejections", before, mvTestMachineRow(t, s, id))

	resp, err := s.OnDemandMachineValidation(ctx, &pb.MachineValidationOnDemandRequest{
		MachineId: pbID, Tags: []string{"T1"}, AllowedTests: []string{"Forge_ABC"}, RunUnverfiedTests: true, Contexts: []string{"OnDemand"}})
	if err != nil {
		t.Fatal(err)
	}
	runID := machinemodel.MachineValidationID(resp.GetValidationId().GetValue())
	after := mvTestMachineRow(t, s, id)
	mvTestWantChanged(t, "machine", before, after, "on_demand_machine_validation_id", "on_demand_machine_validation_request")
	mvTestWant(t, "machine", []any{after["on_demand_machine_validation_id"], after["on_demand_machine_validation_request"]}, []any{runID.String(), true})
	row := mvTestRunRow(t, s, runID)
	mvTestWant(t, "run row", []any{row["machine_id"], row["context"], row["state"], row["name"], row["filter"]}, []any{id.String(), "OnDemand", "Started", "Test_" + id.String(),
		map[string]any{"tags": []any{"T1"}, "allowed_tests": []any{"forge_abc"}, "run_unverfied_tests": true, "contexts": []any{"OnDemand"}}})
	start := mvTestTime(t, row["start_time"])
	wantRun := &pb.MachineValidationRun{
		ValidationId: resp.GetValidationId(), MachineId: pbID, StartTime: timestamppb.New(start), Name: "Test_" + id.String(), Context: ptr("OnDemand"),
		Status:             &pb.MachineValidationStatus{MachineValidationState: &pb.MachineValidationStatus_Started{Started: pb.MachineValidationStarted_Started}},
		DurationToComplete: &durationpb.Duration{},
	}
	mvTestWant(t, "response run", resp.GetRun().String(), wantRun.String())
	mvTestWant(t, "queued", mvTestQueued(t, s, id), 0)

	_, err = s.OnDemandMachineValidation(ctx, &pb.MachineValidationOnDemandRequest{MachineId: pbID})
	wantStatus(t, err, codes.InvalidArgument, "On demand machine validation for "+id.String()+" is already scheduled.")

	// GetMachineValidationRuns: the machine's current runs, or its history.
	older := mvTestNewRun(t, s, id, machinedb.MachineValidationDiscovery)
	// A result of the run while it is the machine's Discovery run; once the
	// run is replaced its id no longer resolves to the machine.
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	mvTestSetState(t, s, id, mvTestValidatingState(older.ID))
	oldResult := &pb.MachineValidationResult{Name: "MvOld", Command: "/o", Context: "Discovery", ValidationId: &pb.MachineValidationId{Value: older.ID.String()}, StartTime: timestamppb.New(at), EndTime: timestamppb.New(at)}
	if _, err := s.PersistValidationResult(ctx, &pb.MachineValidationResultPostRequest{Result: oldResult}); err != nil {
		t.Fatal(err)
	}
	replaced := mvTestNewRun(t, s, id, machinedb.MachineValidationDiscovery)
	runIDs := func(list *pb.MachineValidationRunList, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range list.GetRuns() {
			out = append(out, r.GetValidationId().GetValue())
		}
		return out
	}
	current, err := s.GetMachineValidationRuns(ctx, &pb.MachineValidationRunListGetRequest{MachineId: pbID})
	mvTestWant(t, "current runs", runIDs(current, err), []string{runID.String(), replaced.ID.String()})
	mvTestWant(t, "current run", current.GetRuns()[0].String(), wantRun.String())
	history, err := s.GetMachineValidationRuns(ctx, &pb.MachineValidationRunListGetRequest{MachineId: pbID, IncludeHistory: true})
	mvTestWant(t, "history", runIDs(history, err), []string{runID.String(), older.ID.String(), replaced.ID.String()})
	_, err = s.GetMachineValidationRuns(ctx, &pb.MachineValidationRunListGetRequest{MachineId: &pb.MachineId{Id: missing.String()}})
	wantStatus(t, err, codes.NotFound, "machine not found: "+missing.String())
	none, err := s.GetMachineValidationRuns(ctx, &pb.MachineValidationRunListGetRequest{MachineId: &pb.MachineId{Id: missing.String()}, IncludeHistory: true})
	mvTestWant(t, "history of a missing machine", runIDs(none, err), []string{})
	everything, err := s.GetMachineValidationRuns(ctx, &pb.MachineValidationRunListGetRequest{})
	mine := 0
	for _, r := range runIDs(everything, err) {
		if r == runID.String() || r == older.ID.String() || r == replaced.ID.String() {
			mine++
		}
	}
	mvTestWant(t, "runs of this machine among all runs", mine, 3)

	// A completed run reports its end time, state and counters.
	mvTestSetState(t, s, id, mvTestValidatingState(replaced.ID))
	_, err = s.PersistValidationResult(ctx, &pb.MachineValidationResultPostRequest{Result: oldResult})
	wantStatus(t, err, codes.InvalidArgument, "wrong validation ID")
	for _, r := range []*pb.MachineValidationResult{
		{Name: "MvNew1", Description: "d1", Command: "/n1", Args: "a", StdOut: "o", StdErr: "e", Context: "Discovery", TestId: ptr("forge_custom"),
			ValidationId: &pb.MachineValidationId{Value: replaced.ID.String()}, StartTime: timestamppb.New(at.Add(time.Second)), EndTime: timestamppb.New(at.Add(2 * time.Second))},
		{Name: "MvOnDemand", Command: "/d", Context: "OnDemand", ValidationId: resp.GetValidationId(), StartTime: timestamppb.New(at.Add(3 * time.Second)), EndTime: timestamppb.New(at.Add(3 * time.Second))},
	} {
		if _, err := s.PersistValidationResult(ctx, &pb.MachineValidationResultPostRequest{Result: r}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MachineValidationCompleted(ctx, &pb.MachineValidationCompletedRequest{MachineId: pbID, ValidationId: &pb.MachineValidationId{Value: replaced.ID.String()}}); err != nil {
		t.Fatal(err)
	}
	current, err = s.GetMachineValidationRuns(ctx, &pb.MachineValidationRunListGetRequest{MachineId: pbID})
	if err != nil {
		t.Fatal(err)
	}
	done := current.GetRuns()[1]
	if done.GetEndTime() == nil || done.GetStatus().GetCompleted() != pb.MachineValidationCompleted_Success || done.GetStatus().GetCompletedTests() != 1 || done.GetContext() != "Discovery" {
		t.Fatalf("completed run: %v", done)
	}
	if _, ok := done.GetStatus().GetMachineValidationState().(*pb.MachineValidationStatus_Completed); !ok {
		t.Fatalf("completed run state: %v", done.GetStatus())
	}

	// GetMachineValidationResults.
	names := func(list *pb.MachineValidationResultList, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range list.GetResults() {
			out = append(out, r.GetName())
		}
		return out
	}
	_, err = s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{})
	wantStatus(t, err, codes.InvalidArgument, "validation id or machine id is required")
	_, err = s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{MachineId: &pb.MachineId{Id: missing.String()}})
	wantStatus(t, err, codes.NotFound, "machine not found: "+missing.String())
	results, err := s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{MachineId: pbID})
	mvTestWant(t, "current results", names(results, err), []string{"MvNew1", "MvOnDemand"})
	mvTestWant(t, "result", results.GetResults()[0].String(), (&pb.MachineValidationResult{
		Name: "MvNew1", Description: "d1", Command: "/n1", Args: "a", StdOut: "o", StdErr: "e", Context: "Discovery", TestId: ptr("forge_custom"),
		ValidationId: &pb.MachineValidationId{Value: replaced.ID.String()}, StartTime: timestamppb.New(at.Add(time.Second)), EndTime: timestamppb.New(at.Add(2 * time.Second)),
	}).String())
	results, err = s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{MachineId: pbID, IncludeHistory: true})
	mvTestWant(t, "history results", names(results, err), []string{"MvOld", "MvNew1", "MvOnDemand"})
	results, err = s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{MachineId: pbID, IncludeHistory: true, ValidationId: &pb.MachineValidationId{Value: older.ID.String()}})
	mvTestWant(t, "history results of one run", names(results, err), []string{"MvOld"})
	results, err = s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{MachineId: pbID, ValidationId: &pb.MachineValidationId{Value: older.ID.String()}})
	mvTestWant(t, "replaced run is not current", names(results, err), []string{})
	results, err = s.GetMachineValidationResults(ctx, &pb.MachineValidationGetRequest{ValidationId: resp.GetValidationId()})
	mvTestWant(t, "results by validation id", names(results, err), []string{"MvOnDemand"})
}
