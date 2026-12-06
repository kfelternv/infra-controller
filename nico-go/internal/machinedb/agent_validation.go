package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Machine validation runs and their legacy result rows:
// crates/api-db/src/machine_validation.rs, machine_validation_result.rs and
// the health report writer of crates/api-db/src/health_report.rs, with the
// models of crates/api-model/src/machine_validation.rs.

// MachineValidationInvalidArgumentError is DatabaseError::InvalidArgument as
// the machine validation functions return it.
type MachineValidationInvalidArgumentError struct{ Message string }

func (e *MachineValidationInvalidArgumentError) Error() string {
	return "Invalid argument: " + e.Message
}

// mvNewUUID is uuid::Uuid::new_v4.
func mvNewUUID() string {
	return nettype.NewUUID()
}

// --- model ----------------------------------------------------------------------

// MachineValidationState is model's MachineValidationState.
type MachineValidationState string

const (
	MachineValidationStateStarted    MachineValidationState = "Started"
	MachineValidationStateInProgress MachineValidationState = "InProgress"
	MachineValidationStateSuccess    MachineValidationState = "Success"
	MachineValidationStateSkipped    MachineValidationState = "Skipped"
	MachineValidationStateFailed     MachineValidationState = "Failed"
)

// mvDecodeErr is model's decode_state failure.
func mvDecodeErr(column, raw string) error {
	return fmt.Errorf("invalid %s: %s (Matching variant not found)", column, raw)
}

// mvDecodeRunState is `MachineValidationState::from_str`: legacy rows stored
// as `Completed` are `Success`.
func mvDecodeRunState(raw string) (MachineValidationState, error) {
	switch raw {
	case "Started", "InProgress", "Success", "Skipped", "Failed":
		return MachineValidationState(raw), nil
	case "Completed":
		return MachineValidationStateSuccess, nil
	}
	return "", mvDecodeErr("machine_validation.state", raw)
}

// MachineValidationFilter is model::machine::MachineValidationFilter, the
// `filter` JSON of a run.
type MachineValidationFilter struct {
	Tags              []string
	AllowedTests      []string
	RunUnverfiedTests *bool
	Contexts          *[]string
}

type mvFilterJSON struct {
	Tags              []string  `json:"tags"`
	AllowedTests      []string  `json:"allowed_tests"`
	RunUnverfiedTests *bool     `json:"run_unverfied_tests"`
	Contexts          *[]string `json:"contexts"`
}

func mvStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func (f MachineValidationFilter) MarshalJSON() ([]byte, error) {
	out := mvFilterJSON{Tags: mvStrings(f.Tags), AllowedTests: mvStrings(f.AllowedTests), RunUnverfiedTests: f.RunUnverfiedTests}
	if f.Contexts != nil {
		c := mvStrings(*f.Contexts)
		out.Contexts = &c
	}
	return json.Marshal(out)
}

func (f *MachineValidationFilter) UnmarshalJSON(b []byte) error {
	var in mvFilterJSON
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	*f = MachineValidationFilter{Tags: mvStrings(in.Tags), AllowedTests: mvStrings(in.AllowedTests), RunUnverfiedTests: in.RunUnverfiedTests, Contexts: in.Contexts}
	return nil
}

// MachineValidationRun is model's MachineValidation: one row of
// machine_validation. State, Total and Completed are its
// MachineValidationStatus.
type MachineValidationRun struct {
	ID                 machinemodel.MachineValidationID
	MachineID          machinemodel.MachineID
	Name               string
	StartTime          *time.Time
	EndTime            *time.Time
	Filter             *MachineValidationFilter
	Context            *string
	State              MachineValidationState
	Total              int32
	Completed          int32
	DurationToComplete int64
	LastHeartbeatAt    *time.Time
}

// MachineValidationResult is model's MachineValidationResult: one row of
// machine_validation_results.
type MachineValidationResult struct {
	ValidationID machinemodel.MachineValidationID
	Name         string
	Description  string
	Stdout       string
	Stderr       string
	Command      string
	Args         string
	Context      string
	ExitCode     int32
	StartTime    time.Time
	EndTime      time.Time
	TestID       *string
}

// MachineValidationContextName is `MachineValidationContext::as_ref`.
func MachineValidationContextName(c MachineValidationContext) string {
	switch c {
	case MachineValidationDiscovery:
		return "Discovery"
	case MachineValidationCleanup:
		return "Cleanup"
	default:
		return "OnDemand"
	}
}

// --- row decoding ---------------------------------------------------------------

type mvScanner interface{ Scan(dest ...any) error }

func mvTime(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()
	return &u
}

func mvString(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

func mvNullable[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

const mvRunColumns = `
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at`

func mvScanRun(row mvScanner) (*MachineValidationRun, error) {
	var (
		id, machineID, name, state string
		start, end, heartbeat      sql.NullTime
		filter                     []byte
		runContext                 sql.NullString
		run                        MachineValidationRun
	)
	if err := row.Scan(&id, &machineID, &name, &start, &end, &filter, &runContext, &state, &run.Total, &run.Completed, &run.DurationToComplete, &heartbeat); err != nil {
		return nil, err
	}
	var err error
	if run.State, err = mvDecodeRunState(state); err != nil {
		return nil, err
	}
	if run.MachineID, err = machinemodel.ParseMachineID(machineID); err != nil {
		return nil, err
	}
	run.ID = machinemodel.MachineValidationID(id)
	run.Name = name
	run.StartTime, run.EndTime, run.LastHeartbeatAt = mvTime(start), mvTime(end), mvTime(heartbeat)
	run.Context = mvString(runContext)
	if filter != nil {
		run.Filter = &MachineValidationFilter{}
		if err := json.Unmarshal(filter, run.Filter); err != nil {
			return nil, err
		}
	}
	return &run, nil
}

// mvRunOptional is sqlx fetch_optional of one run.
func mvRunOptional(ctx context.Context, q Querier, query string, args ...any) (*MachineValidationRun, error) {
	run, err := mvScanRun(q.QueryRowContext(ctx, query, args...))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(query, err)
	}
	return run, nil
}

func mvRuns(ctx context.Context, q Querier, op, query string, args ...any) ([]*MachineValidationRun, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	out := []*MachineValidationRun{}
	for rows.Next() {
		run, err := mvScanRun(rows)
		if err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// --- machine_validation.rs --------------------------------------------------------

const mvFindRunsSQL = `SELECT
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at
        FROM machine_validation`

// mvFindRunsBy is machine_validation::find_by: column "" is
// ObjectColumnFilter::All, a []string value is ::List, a string is ::One.
func mvFindRunsBy(ctx context.Context, q Querier, column string, value any) ([]*MachineValidationRun, error) {
	const op = "machine_validation find_by"
	query := mvFindRunsSQL
	var args []any
	switch v := value.(type) {
	case nil:
		query += " WHERE true"
	case []string:
		query += " WHERE " + column + "=ANY($1)"
		args = append(args, mvStrings(v))
	default:
		query += " WHERE " + column + "=$1"
		args = append(args, v)
	}
	query += " ORDER BY start_time"
	return mvRuns(ctx, q, op, query, args...)
}

// MachineValidationFindByIDs is machine_validation::find_by with
// ObjectColumnFilter::List(IdColumn, ids).
func MachineValidationFindByIDs(ctx context.Context, q Querier, ids []machinemodel.MachineValidationID) ([]*MachineValidationRun, error) {
	return mvFindRunsBy(ctx, q, "id", idStrings(ids))
}

const mvMarkInProgressIfActiveSQL = `
        UPDATE machine_validation
        SET state=$2
        WHERE id=$1
        AND end_time IS NULL
        AND state IN ('Started', 'InProgress')
        RETURNING
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at`

// MachineValidationMarkInProgressIfActive is
// machine_validation::mark_in_progress_if_active (machine_validation.rs:103):
// nil when the run is missing or no longer active.
func MachineValidationMarkInProgressIfActive(ctx context.Context, q Querier, id machinemodel.MachineValidationID) (*MachineValidationRun, error) {
	return mvRunOptional(ctx, q, mvMarkInProgressIfActiveSQL, id.String(), string(MachineValidationStateInProgress))
}

// MachineValidationIsActive is machine_validation::is_active.
func MachineValidationIsActive(run *MachineValidationRun) bool {
	return run.EndTime == nil && (run.State == MachineValidationStateStarted || run.State == MachineValidationStateInProgress)
}

const mvUpdateEndTimeIfActiveSQL = `
        UPDATE machine_validation
        SET end_time=NOW(),state=$2
        WHERE id=$1
        AND end_time IS NULL
        AND state IN ('Started', 'InProgress')
        RETURNING
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at`

// MachineValidationUpdateEndTimeIfActive is
// machine_validation::update_end_time_if_active (:158): the completed run,
// or nil for NotApplied(ValidationNotActive).
func MachineValidationUpdateEndTimeIfActive(ctx context.Context, q Querier, id machinemodel.MachineValidationID, state MachineValidationState) (*MachineValidationRun, error) {
	return mvRunOptional(ctx, q, mvUpdateEndTimeIfActiveSQL, id.String(), string(state))
}

const mvUpdateRunSQL = `UPDATE machine_validation SET duration_to_complete=$2,total=$3,completed=0,state=$4 WHERE id=$1 AND end_time IS NULL AND state IN ('Started', 'InProgress')
        RETURNING
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at`

// MachineValidationUpdateRun is machine_validation::update_run (:223).
func MachineValidationUpdateRun(ctx context.Context, q Querier, id machinemodel.MachineValidationID, total int32, durationToComplete int64) error {
	run, err := mvRunOptional(ctx, q, mvUpdateRunSQL, id.String(), durationToComplete, total, string(MachineValidationStateInProgress))
	if err != nil {
		return err
	}
	if run == nil {
		return &MachineValidationInvalidArgumentError{Message: fmt.Sprintf("Machine validation run %s is not active", id)}
	}
	return nil
}

const mvCreateNewRunSQL = `
        INSERT INTO machine_validation (
            id,
            name,
            machine_id,
            filter,
            context,
            end_time,
            description,
            state
        )
        VALUES ($1, $2, $3, $4, $5, NULL, $6, $7)
        ON CONFLICT DO NOTHING
        RETURNING
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at`

// MachineValidationCreateNewRun is machine_validation::create_new_run
// (:249): insert the run as Started, point the machine's validation id
// column for the context at it, and reset the machine validation health
// report.
func MachineValidationCreateNewRun(ctx context.Context, q Querier, machineID machinemodel.MachineID, runContext MachineValidationContext, filter MachineValidationFilter) (*MachineValidationRun, error) {
	id := machinemodel.MachineValidationID(mvNewUUID())
	filterJSON, err := json.Marshal(filter)
	if err != nil {
		return nil, err
	}
	run, err := mvScanRun(q.QueryRowContext(ctx, mvCreateNewRunSQL,
		id.String(),
		"Test_"+machineID.String(),
		machineID.String(),
		string(filterJSON),
		MachineValidationContextName(runContext),
		"Running validation on "+machineID.String(),
		string(MachineValidationStateStarted)))
	if err != nil {
		return nil, queryErr(mvCreateNewRunSQL, err)
	}
	if err := UpdateMachineValidationID(ctx, q, machineID, id, runContext); err != nil {
		return nil, err
	}
	// Reset machine validation health report into initial state
	if err := MachineValidationUpdateHealthReport(ctx, q, machineID, MachineValidationEmptyHealthReport()); err != nil {
		return nil, err
	}
	return run, nil
}

// mvCurrentRunIDs are the machine's cleanup, discovery and on-demand
// validation ids, each `unwrap_or_default()`: the nil UUID when unset.
func mvCurrentRunIDs(ctx context.Context, q Querier, machineID machinemodel.MachineID) ([]string, error) {
	machine, err := FindOne(ctx, q, machineID, MachineSearchConfig{})
	if err != nil {
		return nil, err
	}
	if machine == nil {
		return nil, &NotFoundError{Kind: "machine", ID: machineID.String()}
	}
	orNil := func(id *machinemodel.MachineValidationID) string {
		if id == nil {
			return "00000000-0000-0000-0000-000000000000"
		}
		return id.String()
	}
	return []string{orNil(machine.Row.CleanupMachineValidationID), orNil(machine.Row.DiscoveryMachineValidationID), orNil(machine.Row.OnDemandMachineValidationID)}, nil
}

// MachineValidationFind is machine_validation::find (:304): the runs the
// machine's validation id columns name, or all its runs with includeHistory.
func MachineValidationFind(ctx context.Context, q Querier, machineID machinemodel.MachineID, includeHistory bool) ([]*MachineValidationRun, error) {
	if includeHistory {
		return MachineValidationFindByMachineID(ctx, q, machineID)
	}
	ids, err := mvCurrentRunIDs(ctx, q, machineID)
	if err != nil {
		return nil, err
	}
	return mvFindRunsBy(ctx, q, "id", ids)
}

// MachineValidationFindByMachineID is machine_validation::find_by_machine_id (:351).
func MachineValidationFindByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID) ([]*MachineValidationRun, error) {
	return mvFindRunsBy(ctx, q, "machine_id", []string{machineID.String()})
}

// MachineValidationFindByID is machine_validation::find_by_id (:411).
func MachineValidationFindByID(ctx context.Context, q Querier, id machinemodel.MachineValidationID) (*MachineValidationRun, error) {
	runs, err := mvFindRunsBy(ctx, q, "id", id.String())
	if err != nil {
		return nil, err
	}
	if len(runs) > 0 {
		return runs[0], nil
	}
	// Core formats the id with {:?}: MachineValidationId's Debug is the UUID text.
	return nil, &MachineValidationInvalidArgumentError{Message: fmt.Sprintf("Validaion Id not found  %s ", id)}
}

const mvLockByIDNoKeyUpdateSQL = `SELECT
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at
        FROM machine_validation WHERE id=$1 FOR NO KEY UPDATE`

// MachineValidationLockByIDNoKeyUpdate is
// machine_validation::lock_by_id_no_key_update (:425).
func MachineValidationLockByIDNoKeyUpdate(ctx context.Context, q Querier, id machinemodel.MachineValidationID) (*MachineValidationRun, error) {
	return mvRunOptional(ctx, q, mvLockByIDNoKeyUpdateSQL, id.String())
}

// MachineValidationFindAll is machine_validation::find_all (:440).
func MachineValidationFindAll(ctx context.Context, q Querier) ([]*MachineValidationRun, error) {
	return mvFindRunsBy(ctx, q, "", nil)
}

// MachineValidationMarkComplete is
// machine_validation::mark_machine_validation_complete (:448): complete an
// active run, clear the machine's validation request and set its validation
// time. applied is false for NotApplied(ValidationNotActive), which leaves
// the machine untouched.
func MachineValidationMarkComplete(ctx context.Context, q Querier, machineID machinemodel.MachineID, id machinemodel.MachineValidationID, state MachineValidationState) (applied bool, err error) {
	run, err := MachineValidationUpdateEndTimeIfActive(ctx, q, id, state)
	if err != nil || run == nil {
		return false, err
	}
	//Mark machine validation request to false
	if err := SetMachineValidationRequest(ctx, q, machineID, false); err != nil {
		return false, err
	}
	if err := UpdateMachineValidationTime(ctx, q, machineID); err != nil {
		return false, err
	}
	return true, nil
}

// --- health report (health_report.rs, machine.rs:1968) ----------------------------

// MachineValidationHealthSource is HealthReport::MACHINE_VALIDATION_SOURCE.
const MachineValidationHealthSource = "machine-validation"

// MachineValidationEmptyHealthReport is
// HealthReport::empty(MACHINE_VALIDATION_SOURCE).
func MachineValidationEmptyHealthReport() machinemodel.HealthReport {
	now := time.Now().UTC()
	return machinemodel.HealthReport{
		Source:     MachineValidationHealthSource,
		ObservedAt: &now,
		Successes:  []machinemodel.HealthProbeSuccess{},
		Alerts:     []machinemodel.HealthProbeAlert{},
	}
}

// MachineValidationHealthReport is Machine::machine_validation_health_report
// (model/machine/mod.rs:1411): the stored merge report of the
// machine-validation source, or an empty one.
func MachineValidationHealthReport(machine *machinemodel.Machine) machinemodel.HealthReport {
	if report, ok := machine.HealthReports.Merges[MachineValidationHealthSource]; ok {
		report.Successes = append([]machinemodel.HealthProbeSuccess{}, report.Successes...)
		report.Alerts = append([]machinemodel.HealthProbeAlert{}, report.Alerts...)
		return report
	}
	return MachineValidationEmptyHealthReport()
}

// The two statements health_report::insert_health_report and
// remove_health_report build for table `machines`.
const (
	mvInsertHealthReportSQL = `UPDATE machines SET health_reports = jsonb_set(
            coalesce(health_reports, '{"merges": {}}'::jsonb),
            $1, $2) WHERE id = $3 RETURNING id`
	mvRemoveHealthReportSQL = `UPDATE machines SET health_reports = (health_reports #- $1) WHERE id = $2 RETURNING id`
)

// MachineValidationUpdateHealthReport is
// machine::update_machine_validation_health_report (machine.rs:1968): a
// report without alerts removes the machine-validation merge source, any
// other report is stored under it.
func MachineValidationUpdateHealthReport(ctx context.Context, q Querier, machineID machinemodel.MachineID, report machinemodel.HealthReport) error {
	path := []string{"merges", MachineValidationHealthSource}
	if len(report.Alerts) == 0 {
		var id string
		if err := q.QueryRowContext(ctx, mvRemoveHealthReportSQL, path, machineID.String()).Scan(&id); err != nil {
			return queryErr("remove machines health report", err)
		}
		return nil
	}
	report.Source = MachineValidationHealthSource
	if report.Successes == nil {
		report.Successes = []machinemodel.HealthProbeSuccess{}
	}
	reportJSON, err := jsonArg(report)
	if err != nil {
		return err
	}
	var id string
	if err := q.QueryRowContext(ctx, mvInsertHealthReportSQL, path, reportJSON, machineID.String()).Scan(&id); err != nil {
		return queryErr("insert machines health report", err)
	}
	return nil
}

// --- machine_validation_result.rs ---------------------------------------------------

const mvFindResultsSQL = `SELECT
            machine_validation_id, name, description, command, args, context, stdout, stderr,
            exit_code, start_time, end_time, test_id
        FROM machine_validation_results`

// mvFindResults is machine_validation_result::find_by with
// ObjectColumnFilter::List(MachineValidationIdColumn, ids).
func mvFindResults(ctx context.Context, q Querier, ids []string) ([]MachineValidationResult, error) {
	const op = "machine_validation_results find_by"
	rows, err := q.QueryContext(ctx, mvFindResultsSQL+" WHERE machine_validation_id=ANY($1) ORDER BY start_time", mvStrings(ids))
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	out := []MachineValidationResult{}
	for rows.Next() {
		var (
			r      MachineValidationResult
			id     string
			testID sql.NullString
		)
		if err := rows.Scan(&id, &r.Name, &r.Description, &r.Command, &r.Args, &r.Context, &r.Stdout, &r.Stderr, &r.ExitCode, &r.StartTime, &r.EndTime, &testID); err != nil {
			return nil, queryErr(op, err)
		}
		r.ValidationID = machinemodel.MachineValidationID(id)
		r.StartTime, r.EndTime = r.StartTime.UTC(), r.EndTime.UTC()
		r.TestID = mvString(testID)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// MachineValidationFindResultsByMachineID is
// machine_validation_result::find_by_machine_id (:44).
func MachineValidationFindResultsByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID, includeHistory bool) ([]MachineValidationResult, error) {
	if includeHistory {
		// Fetch all validation_id from machine_validation table
		runs, err := MachineValidationFindByMachineID(ctx, q, machineID)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(runs))
		for _, run := range runs {
			ids = append(ids, run.ID.String())
		}
		return mvFindResults(ctx, q, ids)
	}
	ids, err := mvCurrentRunIDs(ctx, q, machineID)
	if err != nil {
		return nil, err
	}
	return mvFindResults(ctx, q, ids)
}

// MachineValidationFindResultsByValidationID is
// machine_validation_result::find_by_validation_id (:191).
func MachineValidationFindResultsByValidationID(ctx context.Context, q Querier, id machinemodel.MachineValidationID) ([]MachineValidationResult, error) {
	return mvFindResults(ctx, q, []string{id.String()})
}

const mvCreateResultSQL = `
        INSERT INTO machine_validation_results (
            name,
            description,
            command,
            args,
            stdout,
            stderr,
            context,
            exit_code,
            machine_validation_id,
            start_time,
            end_time,
            test_id
        )
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
        ON CONFLICT DO NOTHING`

// MachineValidationGenerateTestID is machine_validation_suites::generate_test_id.
func MachineValidationGenerateTestID(name string) string {
	return "forge_" + mvASCIILower(name)
}

// mvASCIILower is str::to_ascii_lowercase.
func mvASCIILower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func mvResultTestID(r *MachineValidationResult) string {
	if r.TestID != nil {
		return *r.TestID
	}
	return MachineValidationGenerateTestID(r.Name)
}

// MachineValidationCreateResult is machine_validation_result::create (:131).
func MachineValidationCreateResult(ctx context.Context, q Querier, r MachineValidationResult) error {
	return execute(ctx, q, mvCreateResultSQL, r.Name, r.Description, r.Command, r.Args, r.Stdout, r.Stderr, r.Context, r.ExitCode,
		r.ValidationID.String(), r.StartTime, r.EndTime, mvResultTestID(&r))
}

// MachineValidationValidateCurrentContext is
// machine_validation_result::validate_current_context (:173): the failure
// text of the run's first result with a non-zero exit code, or nil.
func MachineValidationValidateCurrentContext(ctx context.Context, q Querier, id machinemodel.MachineValidationID) (*string, error) {
	results, err := mvFindResults(ctx, q, []string{id.String()})
	if err != nil {
		return nil, err
	}
	for _, r := range results {
		if r.ExitCode != 0 {
			msg := r.Name + " is failed"
			return &msg, nil
		}
	}
	return nil, nil
}
