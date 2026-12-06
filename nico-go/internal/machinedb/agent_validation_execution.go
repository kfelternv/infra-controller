package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Machine validation run items, attempts and attempt logs:
// crates/api-db/src/machine_validation_execution.rs.

const (
	mvDefaultTimeoutSeconds int64 = 7200
	// M1 persists Scout's existing sequential result stream as a single attempt per test.
	mvInitialAttemptNumber int32 = 1
	mvSummaryLimit               = 4096
)

// --- model ----------------------------------------------------------------------

// MachineValidationPluginContainerType is MachineValidationPlugin::CONTAINER_TYPE.
const MachineValidationPluginContainerType = "container"

// MachineValidationPlugin is model's MachineValidationPlugin, stored as the
// `plugin` JSON of a test revision and of a run item.
type MachineValidationPlugin struct {
	PluginType             string
	ContainerPluginAdapter *string
	Image                  string
	Entrypoint             []string
	ParametersJSON         string
	Privileged             bool
	HostAccessFull         bool
}

func (p MachineValidationPlugin) MarshalJSON() ([]byte, error) {
	// serde writes the fields in declaration order and leaves out an unset adapter.
	var b strings.Builder
	field := func(name string, v any) {
		raw, _ := json.Marshal(v)
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%q:%s", name, raw)
	}
	b.WriteByte('{')
	field("type", p.PluginType)
	if p.ContainerPluginAdapter != nil {
		field("container_plugin_adapter", *p.ContainerPluginAdapter)
	}
	field("image", p.Image)
	field("entrypoint", mvStrings(p.Entrypoint))
	field("parameters_json", p.ParametersJSON)
	field("privileged", p.Privileged)
	field("host_access_full", p.HostAccessFull)
	b.WriteByte('}')
	return []byte(b.String()), nil
}

func (p *MachineValidationPlugin) UnmarshalJSON(b []byte) error {
	var in struct {
		Type                   *string  `json:"type"`
		PluginTypeAlias        *string  `json:"plugin_type"`
		ContainerPluginAdapter *string  `json:"container_plugin_adapter"`
		Image                  *string  `json:"image"`
		Entrypoint             []string `json:"entrypoint"`
		ParametersJSON         *string  `json:"parameters_json"`
		Privileged             *bool    `json:"privileged"`
		HostAccessFull         *bool    `json:"host_access_full"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	switch {
	case in.Image == nil:
		return errors.New("missing field `image`")
	case in.Entrypoint == nil:
		return errors.New("missing field `entrypoint`")
	case in.ParametersJSON == nil:
		return errors.New("missing field `parameters_json`")
	case in.Privileged == nil:
		return errors.New("missing field `privileged`")
	case in.HostAccessFull == nil:
		return errors.New("missing field `host_access_full`")
	case in.Type != nil && in.PluginTypeAlias != nil:
		return errors.New("duplicate field `type`")
	}
	*p = MachineValidationPlugin{
		PluginType:             MachineValidationPluginContainerType,
		ContainerPluginAdapter: in.ContainerPluginAdapter,
		Image:                  *in.Image,
		Entrypoint:             in.Entrypoint,
		ParametersJSON:         *in.ParametersJSON,
		Privileged:             *in.Privileged,
		HostAccessFull:         *in.HostAccessFull,
	}
	if in.Type != nil {
		p.PluginType = *in.Type
	} else if in.PluginTypeAlias != nil {
		p.PluginType = *in.PluginTypeAlias
	}
	return nil
}

// mvPluginArg is `plugin.map(sqlx::types::Json)`.
func mvPluginArg(p *MachineValidationPlugin) (any, error) {
	if p == nil {
		return nil, nil
	}
	raw, err := json.Marshal(*p)
	return string(raw), err
}

func mvDecodePlugin(raw []byte) (*MachineValidationPlugin, error) {
	if raw == nil {
		return nil, nil
	}
	var p MachineValidationPlugin
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// mvDecodeItemState is `from_str` of MachineValidationRunItemState and
// MachineValidationAttemptState, which hold the same variants.
func mvDecodeItemState(column, raw string) (string, error) {
	switch raw {
	case "Pending", "Running", "Success", "Skipped", "Failed":
		return raw, nil
	}
	return "", mvDecodeErr(column, raw)
}

// MachineValidationRunItem is model's MachineValidationRunItem: one row of
// machine_validation_run_items with the id of its latest attempt.
type MachineValidationRunItem struct {
	ID                     string
	RunID                  machinemodel.MachineValidationID
	CurrentAttemptID       *string
	TestID                 string
	TestVersion            *string
	DisplayName            string
	Context                string
	Component              *string
	State                  string
	OrderIndex             int32
	Attempt                int32
	MaxAttempts            int32
	TimeoutSeconds         int64
	Plugin                 *MachineValidationPlugin
	PluginFullHostApproved bool
	StartedAt              *time.Time
	EndedAt                *time.Time
	LastHeartbeatAt        *time.Time
	SkipReason             *string
	FailureReason          *string
}

// MachineValidationAttempt is model's MachineValidationAttempt: one row of
// machine_validation_attempts.
type MachineValidationAttempt struct {
	ID                    string
	RunItemID             string
	AttemptNumber         int32
	State                 string
	Command               *string
	Args                  *string
	ContainerImage        *string
	ExecuteInHost         *bool
	ExitCode              *int32
	FailureClassification *string
	StartedAt             *time.Time
	EndedAt               *time.Time
	LastHeartbeatAt       *time.Time
	StdoutSummary         *string
	StderrSummary         *string
}

// MachineValidationAttemptLogChunk is model's
// MachineValidationAttemptLogChunk: one row of
// machine_validation_attempt_logs. Stream is "stdout" or "stderr".
type MachineValidationAttemptLogChunk struct {
	AttemptID string
	Sequence  int32
	Stream    string
	CreatedAt time.Time
	Content   string
}

// MachineValidationPluginLaunchSnapshot is PluginLaunchSnapshot.
type MachineValidationPluginLaunchSnapshot struct {
	Plugin           MachineValidationPlugin
	FullHostApproved bool
}

// --- reads ------------------------------------------------------------------------

const mvFindActivePluginLaunchSnapshotSQL = `
        SELECT item.plugin, item.plugin_full_host_approved
        FROM machine_validation_run_items item
        JOIN machine_validation run ON run.id = item.run_id
        JOIN LATERAL (
            SELECT state FROM machine_validation_attempts
            WHERE run_item_id = item.id
            ORDER BY attempt_number DESC LIMIT 1
        ) attempt ON attempt.state IN ('Pending', 'Running')
        WHERE item.run_id = $1 AND item.test_id = $2
          AND item.plugin IS NOT NULL AND item.state IN ('Pending', 'Running')
          AND run.end_time IS NULL AND run.state IN ('Started', 'InProgress')`

// MachineValidationFindActivePluginLaunchSnapshot is
// machine_validation_execution::find_active_plugin_launch_snapshot (:98).
func MachineValidationFindActivePluginLaunchSnapshot(ctx context.Context, q Querier, runID machinemodel.MachineValidationID, testID string) (*MachineValidationPluginLaunchSnapshot, error) {
	var (
		raw      []byte
		approved bool
	)
	switch err := q.QueryRowContext(ctx, mvFindActivePluginLaunchSnapshotSQL, runID.String(), testID).Scan(&raw, &approved); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(mvFindActivePluginLaunchSnapshotSQL, err)
	}
	plugin, err := mvDecodePlugin(raw)
	if err != nil || plugin == nil {
		if err == nil {
			err = errors.New("unexpected null; try decoding as an `Option`")
		}
		return nil, queryErr(mvFindActivePluginLaunchSnapshotSQL, err)
	}
	return &MachineValidationPluginLaunchSnapshot{Plugin: *plugin, FullHostApproved: approved}, nil
}

const mvFindRunItemIDsByRunIDSQL = `
        SELECT id
        FROM machine_validation_run_items
        WHERE run_id=$1
        ORDER BY order_index, display_name`

// MachineValidationFindRunItemIDsByRunID is
// machine_validation_execution::find_run_item_ids_by_run_id (:207).
func MachineValidationFindRunItemIDsByRunID(ctx context.Context, q Querier, runID machinemodel.MachineValidationID) ([]string, error) {
	rows, err := q.QueryContext(ctx, mvFindRunItemIDsByRunIDSQL, runID.String())
	if err != nil {
		return nil, queryErr(mvFindRunItemIDsByRunIDSQL, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, queryErr(mvFindRunItemIDsByRunIDSQL, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(mvFindRunItemIDsByRunIDSQL, err)
	}
	return out, nil
}

const mvFindRunItemsByIDsSQL = `
        SELECT
            run_item.id, run_item.run_id, run_item.test_id, run_item.test_version,
            run_item.display_name, run_item.context, run_item.component, run_item.state,
            run_item.order_index, run_item.attempt, run_item.max_attempts,
            run_item.timeout_seconds, run_item.plugin, run_item.plugin_full_host_approved,
            run_item.started_at, run_item.ended_at, run_item.last_heartbeat_at,
            run_item.skip_reason, run_item.failure_reason,
            current_attempt.id AS current_attempt_id
        FROM machine_validation_run_items run_item
        LEFT JOIN LATERAL (
            SELECT id
            FROM machine_validation_attempts attempt
            WHERE attempt.run_item_id=run_item.id
            ORDER BY attempt.attempt_number DESC
            LIMIT 1
        ) current_attempt ON true
        WHERE run_item.id=ANY($1)
        ORDER BY run_item.order_index, run_item.display_name`

// MachineValidationFindRunItemsByIDs is
// machine_validation_execution::find_run_items_by_ids (:224).
func MachineValidationFindRunItemsByIDs(ctx context.Context, q Querier, ids []string) ([]MachineValidationRunItem, error) {
	if len(ids) == 0 {
		return []MachineValidationRunItem{}, nil
	}
	rows, err := q.QueryContext(ctx, mvFindRunItemsByIDsSQL, ids)
	if err != nil {
		return nil, queryErr(mvFindRunItemsByIDsSQL, err)
	}
	defer rows.Close()
	out := []MachineValidationRunItem{}
	for rows.Next() {
		var (
			item                                              MachineValidationRunItem
			runID, state                                      string
			testVersion, component, skip, failure, currentAtt sql.NullString
			plugin                                            []byte
			started, ended, heartbeat                         sql.NullTime
		)
		if err := rows.Scan(&item.ID, &runID, &item.TestID, &testVersion, &item.DisplayName, &item.Context, &component, &state,
			&item.OrderIndex, &item.Attempt, &item.MaxAttempts, &item.TimeoutSeconds, &plugin, &item.PluginFullHostApproved,
			&started, &ended, &heartbeat, &skip, &failure, &currentAtt); err != nil {
			return nil, queryErr(mvFindRunItemsByIDsSQL, err)
		}
		if item.State, err = mvDecodeItemState("machine_validation_run_items.state", state); err != nil {
			return nil, queryErr(mvFindRunItemsByIDsSQL, err)
		}
		if item.Plugin, err = mvDecodePlugin(plugin); err != nil {
			return nil, queryErr(mvFindRunItemsByIDsSQL, err)
		}
		item.RunID = machinemodel.MachineValidationID(runID)
		item.TestVersion, item.Component, item.SkipReason, item.FailureReason = mvString(testVersion), mvString(component), mvString(skip), mvString(failure)
		item.CurrentAttemptID = mvString(currentAtt)
		item.StartedAt, item.EndedAt, item.LastHeartbeatAt = mvTime(started), mvTime(ended), mvTime(heartbeat)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(mvFindRunItemsByIDsSQL, err)
	}
	return out, nil
}

// mvAttemptColumns is MachineValidationAttempt::db_table_columns().
const mvAttemptColumns = "id, run_item_id, attempt_number, state, command, args, container_image, execute_in_host, exit_code, failure_classification, started_at, ended_at, last_heartbeat_at, stdout_summary, stderr_summary"

func mvScanAttempt(row mvScanner) (*MachineValidationAttempt, error) {
	var (
		a                                               MachineValidationAttempt
		state                                           string
		command, args, image, classification, out, errs sql.NullString
		inHost                                          sql.NullBool
		exitCode                                        sql.NullInt32
		started, ended, heartbeat                       sql.NullTime
	)
	if err := row.Scan(&a.ID, &a.RunItemID, &a.AttemptNumber, &state, &command, &args, &image, &inHost, &exitCode, &classification,
		&started, &ended, &heartbeat, &out, &errs); err != nil {
		return nil, err
	}
	var err error
	if a.State, err = mvDecodeItemState("machine_validation_attempts.state", state); err != nil {
		return nil, err
	}
	a.Command, a.Args, a.ContainerImage, a.FailureClassification = mvString(command), mvString(args), mvString(image), mvString(classification)
	a.StdoutSummary, a.StderrSummary = mvString(out), mvString(errs)
	if inHost.Valid {
		a.ExecuteInHost = &inHost.Bool
	}
	if exitCode.Valid {
		a.ExitCode = &exitCode.Int32
	}
	a.StartedAt, a.EndedAt, a.LastHeartbeatAt = mvTime(started), mvTime(ended), mvTime(heartbeat)
	return &a, nil
}

// MachineValidationFindAttemptByID is
// machine_validation_execution::find_attempt_by_id (:259).
func MachineValidationFindAttemptByID(ctx context.Context, q Querier, id string) (*MachineValidationAttempt, error) {
	query := "SELECT " + mvAttemptColumns + " FROM machine_validation_attempts WHERE id=$1"
	attempt, err := mvScanAttempt(q.QueryRowContext(ctx, query, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, &NotFoundError{Kind: "machine_validation_attempt", ID: id}
	case err != nil:
		return nil, queryErr(query, err)
	}
	return attempt, nil
}

const mvFindAttemptMachineIDSQL = `
        SELECT validation.machine_id
        FROM machine_validation_attempts attempt
        JOIN machine_validation_run_items run_item ON run_item.id=attempt.run_item_id
        JOIN machine_validation validation ON validation.id=run_item.run_id
        WHERE attempt.id=$1`

// MachineValidationFindAttemptMachineID is
// machine_validation_execution::find_attempt_machine_id (:283): the machine
// owning the attempt, found false when the attempt does not exist.
func MachineValidationFindAttemptMachineID(ctx context.Context, q Querier, attemptID string) (machineID string, found bool, err error) {
	switch err := q.QueryRowContext(ctx, mvFindAttemptMachineIDSQL, attemptID).Scan(&machineID); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, queryErr(mvFindAttemptMachineIDSQL, err)
	}
	parsed, err := machinemodel.ParseMachineID(machineID)
	if err != nil {
		return "", false, queryErr(mvFindAttemptMachineIDSQL, err)
	}
	return parsed.String(), true, nil
}

// MachineValidationFindAttemptsByRunItemID is
// machine_validation_execution::find_attempts_by_run_item_id (:300).
func MachineValidationFindAttemptsByRunItemID(ctx context.Context, q Querier, runItemID string) ([]MachineValidationAttempt, error) {
	query := "SELECT " + mvAttemptColumns + `
        FROM machine_validation_attempts
        WHERE run_item_id=$1
        ORDER BY attempt_number`
	rows, err := q.QueryContext(ctx, query, runItemID)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := []MachineValidationAttempt{}
	for rows.Next() {
		attempt, err := mvScanAttempt(rows)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, *attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// --- attempt logs -------------------------------------------------------------------

// MachineValidationAppendLogResult is AppendMachineValidationAttemptLogResult.
type MachineValidationAppendLogResult int

const (
	// The chunk was inserted, or was an idempotent retry of the same chunk.
	MachineValidationAppendLogAccepted MachineValidationAppendLogResult = iota
	// The attempt does not exist or is no longer pending or running.
	MachineValidationAppendLogInactive
	// The chunk would exceed the configured per-attempt byte limit.
	MachineValidationAppendLogTruncated
)

const (
	mvLogLockAttemptSQL = `
        SELECT state
        FROM machine_validation_attempts
        WHERE id=$1
        FOR UPDATE`
	mvLogFindExistingSQL = `
        SELECT stream, content
        FROM machine_validation_attempt_logs
        WHERE attempt_id=$1 AND sequence=$2`
	mvLogLastSequenceSQL = `
        SELECT MAX(sequence)
        FROM machine_validation_attempt_logs
        WHERE attempt_id=$1`
	mvLogCurrentBytesSQL = `
        SELECT COALESCE(SUM(octet_length(content)), 0)
        FROM machine_validation_attempt_logs
        WHERE attempt_id=$1`
	mvLogInsertSQL = `
        INSERT INTO machine_validation_attempt_logs (attempt_id, sequence, stream, content)
        VALUES ($1, $2, $3, $4)`
)

// MachineValidationAppendAttemptLogChunk is
// machine_validation_execution::append_attempt_log_chunk (:330).
func MachineValidationAppendAttemptLogChunk(ctx context.Context, q Querier, attemptID string, sequence int32, stream, content string, maxChunkBytes, maxAttemptBytes uint64) (MachineValidationAppendLogResult, error) {
	invalid := func(format string, a ...any) (MachineValidationAppendLogResult, error) {
		return MachineValidationAppendLogInactive, &MachineValidationInvalidArgumentError{Message: fmt.Sprintf(format, a...)}
	}
	if sequence <= 0 {
		return invalid("machine validation attempt log sequence must be greater than zero")
	}
	if content == "" {
		return invalid("machine validation attempt log content must not be empty")
	}
	if uint64(len(content)) > maxChunkBytes {
		return invalid("machine validation attempt log chunk exceeds %d bytes", maxChunkBytes)
	}

	var attemptState string
	switch err := q.QueryRowContext(ctx, mvLogLockAttemptSQL, attemptID).Scan(&attemptState); {
	case errors.Is(err, sql.ErrNoRows):
		return MachineValidationAppendLogInactive, nil
	case err != nil:
		return MachineValidationAppendLogInactive, queryErr(mvLogLockAttemptSQL, err)
	}

	var existingStream, existingContent string
	switch err := q.QueryRowContext(ctx, mvLogFindExistingSQL, attemptID, sequence).Scan(&existingStream, &existingContent); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return MachineValidationAppendLogInactive, queryErr(mvLogFindExistingSQL, err)
	default:
		if existingStream == stream && existingContent == content {
			return MachineValidationAppendLogAccepted, nil
		}
		return invalid("machine validation attempt log sequence was already used by a different chunk")
	}

	if attemptState != "Pending" && attemptState != "Running" {
		return MachineValidationAppendLogInactive, nil
	}

	var last sql.NullInt32
	if err := q.QueryRowContext(ctx, mvLogLastSequenceSQL, attemptID).Scan(&last); err != nil {
		return MachineValidationAppendLogInactive, queryErr(mvLogLastSequenceSQL, err)
	}
	if sequence != last.Int32+1 {
		return invalid("machine validation attempt log sequence must follow %d", last.Int32)
	}

	var currentBytes int64
	if err := q.QueryRowContext(ctx, mvLogCurrentBytesSQL, attemptID).Scan(&currentBytes); err != nil {
		return MachineValidationAppendLogInactive, queryErr(mvLogCurrentBytesSQL, err)
	}
	if uint64(currentBytes)+uint64(len(content)) > maxAttemptBytes {
		return MachineValidationAppendLogTruncated, nil
	}

	if err := execute(ctx, q, mvLogInsertSQL, attemptID, sequence, stream, content); err != nil {
		return MachineValidationAppendLogInactive, err
	}
	return MachineValidationAppendLogAccepted, nil
}

// MachineValidationFindAttemptLogChunks is
// machine_validation_execution::find_attempt_log_chunks (:447).
func MachineValidationFindAttemptLogChunks(ctx context.Context, q Querier, attemptID string, afterSequence, limit int32) ([]MachineValidationAttemptLogChunk, error) {
	const query = `SELECT attempt_id, sequence, stream, created_at, content
        FROM machine_validation_attempt_logs
        WHERE attempt_id=$1 AND sequence > $2
        ORDER BY sequence
        LIMIT $3`
	rows, err := q.QueryContext(ctx, query, attemptID, afterSequence, limit)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := []MachineValidationAttemptLogChunk{}
	for rows.Next() {
		var c MachineValidationAttemptLogChunk
		if err := rows.Scan(&c.AttemptID, &c.Sequence, &c.Stream, &c.CreatedAt, &c.Content); err != nil {
			return nil, queryErr(query, err)
		}
		if c.Stream != "stdout" && c.Stream != "stderr" {
			return nil, queryErr(query, mvDecodeErr("machine_validation_attempt_logs.stream", c.Stream))
		}
		c.CreatedAt = c.CreatedAt.UTC()
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// --- run plan -----------------------------------------------------------------------

// MachineValidationMaterializeRunPlan is
// machine_validation_execution::materialize_run_plan (:156).
func MachineValidationMaterializeRunPlan(ctx context.Context, q Querier, runID machinemodel.MachineValidationID, runContext string, selectedTests []MachineValidationTest) error {
	for orderIndex := range selectedTests {
		test := &selectedTests[orderIndex]
		runItemID, err := mvUpsertRunItemFromTest(ctx, q, runID, runContext, test, int32(orderIndex))
		if err != nil {
			return err
		}
		if err := mvUpsertPendingAttempt(ctx, q, runItemID, test); err != nil {
			return err
		}
	}
	return nil
}

const mvUpsertRunItemFromTestSQL = `
        WITH upserted AS (
            INSERT INTO machine_validation_run_items (
                id,
                run_id,
                test_id,
                test_version,
                display_name,
                context,
                component,
                state,
                order_index,
                attempt,
                max_attempts,
                timeout_seconds,
                plugin,
                plugin_full_host_approved
            )
            VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 0, 1, $10, $11, $12)
            ON CONFLICT (run_id, test_id) DO UPDATE
            SET
                test_version=EXCLUDED.test_version,
                display_name=EXCLUDED.display_name,
                context=EXCLUDED.context,
                component=EXCLUDED.component,
                order_index=EXCLUDED.order_index,
                max_attempts=EXCLUDED.max_attempts,
                timeout_seconds=EXCLUDED.timeout_seconds
            WHERE machine_validation_run_items.state IN ('Pending', 'Running')
            RETURNING id
        )
        SELECT id FROM upserted
        UNION ALL
        SELECT id
        FROM machine_validation_run_items
        WHERE run_id=$2 AND test_id=$3
        LIMIT 1`

func mvUpsertRunItemFromTest(ctx context.Context, q Querier, runID machinemodel.MachineValidationID, runContext string, test *MachineValidationTest, orderIndex int32) (string, error) {
	var component any
	if len(test.Components) > 0 {
		component = test.Components[0]
	}
	timeout := mvDefaultTimeoutSeconds
	if test.Timeout != nil {
		timeout = *test.Timeout
	}
	plugin, err := mvPluginArg(test.Plugin)
	if err != nil {
		return "", err
	}
	var id string
	if err := q.QueryRowContext(ctx, mvUpsertRunItemFromTestSQL, mvNewUUID(), runID.String(), test.TestID, test.Version.VersionString(),
		test.Name, runContext, component, "Pending", orderIndex, timeout, plugin, test.FullHostApproved).Scan(&id); err != nil {
		return "", queryErr(mvUpsertRunItemFromTestSQL, err)
	}
	return id, nil
}

const mvUpsertPendingAttemptSQL = `
        INSERT INTO machine_validation_attempts (
            id,
            run_item_id,
            attempt_number,
            state,
            command,
            args,
            container_image,
            execute_in_host
        )
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
        ON CONFLICT (run_item_id, attempt_number) DO UPDATE
        SET
            command=EXCLUDED.command,
            args=EXCLUDED.args,
            container_image=EXCLUDED.container_image,
            execute_in_host=EXCLUDED.execute_in_host
        WHERE machine_validation_attempts.state IN ('Pending', 'Running')`

func mvUpsertPendingAttempt(ctx context.Context, q Querier, runItemID string, test *MachineValidationTest) error {
	return execute(ctx, q, mvUpsertPendingAttemptSQL, mvNewUUID(), runItemID, mvInitialAttemptNumber, "Pending",
		test.Command, test.Args, mvNullable(test.ImgName), mvNullable(test.ExecuteInHost))
}

// --- results ------------------------------------------------------------------------

// mvTruncateSummary is truncate_summary: nil for an empty value, else its
// first 4096 characters.
func mvTruncateSummary(value string) *string {
	if value == "" {
		return nil
	}
	n := 0
	for i := range value {
		if n == mvSummaryLimit {
			value = value[:i]
			break
		}
		n++
	}
	return &value
}

func mvStateFromResult(r *MachineValidationResult) string {
	switch {
	case r.ExitCode == 0 && strings.HasPrefix(strings.TrimLeftFunc(r.Stdout, unicode.IsSpace), "Skipped"):
		return "Skipped"
	case r.ExitCode == 0:
		return "Success"
	}
	return "Failed"
}

// MachineValidationRecordResult is machine_validation_execution::record_result
// (:502). It reports whether this is the attempt's first terminal report.
func MachineValidationRecordResult(ctx context.Context, q Querier, result *MachineValidationResult) (bool, error) {
	runItemID, err := mvUpsertRunItemFromResult(ctx, q, result)
	if err != nil {
		return false, err
	}
	state := mvStateFromResult(result)
	stdoutSummary := mvTruncateSummary(result.Stdout)
	stderrSummary := mvTruncateSummary(result.Stderr)
	var classification *string
	if state == "Failed" {
		c := "CommandFailed"
		switch result.ExitCode {
		case -1:
			c = "FrameworkError"
		case -2:
			c = "PluginReportedError"
		}
		classification = &c
	}

	firstTerminal, err := mvUpdatePendingAttemptFromResult(ctx, q, runItemID, result, state, stdoutSummary, stderrSummary, classification)
	if err != nil {
		return false, err
	}
	if !firstTerminal {
		if firstTerminal, err = mvInsertTerminalAttemptFromResult(ctx, q, runItemID, result, state, stdoutSummary, stderrSummary, classification); err != nil {
			return false, err
		}
	}
	if firstTerminal {
		if err := mvUpdateRunItemFromResult(ctx, q, runItemID, result, state, stdoutSummary, stderrSummary); err != nil {
			return false, err
		}
	}
	return firstTerminal, nil
}

const mvUpsertRunItemFromResultSQL = `
        WITH upserted AS (
            INSERT INTO machine_validation_run_items (
                id,
                run_id,
                test_id,
                display_name,
                context,
                state,
                order_index,
                attempt,
                max_attempts,
                timeout_seconds
            )
            VALUES (
                $1,
                $2,
                $3,
                $4,
                $5,
                $6,
                COALESCE((SELECT MAX(order_index) + 1 FROM machine_validation_run_items WHERE run_id=$2), 0),
                0,
                1,
                $7
            )
            ON CONFLICT (run_id, test_id) DO UPDATE
            SET
                display_name=EXCLUDED.display_name,
                context=EXCLUDED.context
            WHERE machine_validation_run_items.state IN ('Pending', 'Running')
            RETURNING id
        )
        SELECT id FROM upserted
        UNION ALL
        SELECT id
        FROM machine_validation_run_items
        WHERE run_id=$2 AND test_id=$3
        LIMIT 1`

func mvUpsertRunItemFromResult(ctx context.Context, q Querier, r *MachineValidationResult) (string, error) {
	var id string
	if err := q.QueryRowContext(ctx, mvUpsertRunItemFromResultSQL, mvNewUUID(), r.ValidationID.String(), mvResultTestID(r), r.Name, r.Context,
		"Pending", mvDefaultTimeoutSeconds).Scan(&id); err != nil {
		return "", queryErr(mvUpsertRunItemFromResultSQL, err)
	}
	return id, nil
}

const mvUpdatePendingAttemptFromResultSQL = `
        UPDATE machine_validation_attempts
        SET
            state=$3,
            command=$4,
            args=$5,
            exit_code=$6,
            failure_classification=$7,
            started_at=$8,
            ended_at=$9,
            last_heartbeat_at=$9,
            stdout_summary=$10,
            stderr_summary=$11
        WHERE run_item_id=$1
        AND attempt_number=$2
        AND state IN ('Pending', 'Running')
        RETURNING id`

func mvUpdatePendingAttemptFromResult(ctx context.Context, q Querier, runItemID string, r *MachineValidationResult, state string, stdoutSummary, stderrSummary, classification *string) (bool, error) {
	return fetchOptionalID(ctx, q, mvUpdatePendingAttemptFromResultSQL, runItemID, mvInitialAttemptNumber, state, r.Command, r.Args, r.ExitCode,
		mvNullable(classification), r.StartTime, r.EndTime, mvNullable(stdoutSummary), mvNullable(stderrSummary))
}

const mvInsertTerminalAttemptFromResultSQL = `
        INSERT INTO machine_validation_attempts (
            id,
            run_item_id,
            attempt_number,
            state,
            command,
            args,
            exit_code,
            failure_classification,
            started_at,
            ended_at,
            last_heartbeat_at,
            stdout_summary,
            stderr_summary
        )
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10, $11, $12)
        ON CONFLICT (run_item_id, attempt_number) DO NOTHING
        RETURNING id`

func mvInsertTerminalAttemptFromResult(ctx context.Context, q Querier, runItemID string, r *MachineValidationResult, state string, stdoutSummary, stderrSummary, classification *string) (bool, error) {
	return fetchOptionalID(ctx, q, mvInsertTerminalAttemptFromResultSQL, mvNewUUID(), runItemID, mvInitialAttemptNumber, state, r.Command, r.Args,
		r.ExitCode, mvNullable(classification), r.StartTime, r.EndTime, mvNullable(stdoutSummary), mvNullable(stderrSummary))
}

const mvUpdateRunItemFromResultSQL = `
        UPDATE machine_validation_run_items
        SET
            state=$2,
            attempt=$3,
            started_at=$4,
            ended_at=$5,
            last_heartbeat_at=$5,
            skip_reason=$6,
            failure_reason=$7
        WHERE id=$1`

func mvUpdateRunItemFromResult(ctx context.Context, q Querier, runItemID string, r *MachineValidationResult, state string, stdoutSummary, stderrSummary *string) error {
	// `a.or(b).unwrap_or_default()`
	first := func(a, b *string) string {
		if a != nil {
			return *a
		}
		if b != nil {
			return *b
		}
		return ""
	}
	var skipReason, failureReason any
	if state == "Skipped" {
		skipReason = first(stdoutSummary, stderrSummary)
	}
	if state == "Failed" {
		failureReason = first(stderrSummary, stdoutSummary)
	}
	// run_item_state maps an attempt state to the run item state of the same name.
	return execute(ctx, q, mvUpdateRunItemFromResultSQL, runItemID, state, mvInitialAttemptNumber, r.StartTime, r.EndTime, skipReason, failureReason)
}

// --- heartbeats ---------------------------------------------------------------------

// MachineValidationRecordHeartbeat is
// machine_validation_execution::record_heartbeat (:571). accepted false is
// NotApplied(HeartbeatNotAccepted); it can follow earlier writes in the
// transaction, so the caller must roll back.
func MachineValidationRecordHeartbeat(ctx context.Context, q Querier, validationID machinemodel.MachineValidationID, runItemID, attemptID, testID *string, observedAt time.Time) (accepted bool, err error) {
	targetsRunItem := runItemID != nil || attemptID != nil || testID != nil
	resolved, err := mvResolveRunItemForHeartbeat(ctx, q, validationID, runItemID, attemptID, testID)
	if err != nil {
		return false, err
	}
	if targetsRunItem && resolved == nil {
		return false, nil
	}

	if ok, err := fetchOptionalID(ctx, q, mvUpdateRunHeartbeatSQL, validationID.String(), observedAt); err != nil || !ok {
		return false, err
	}
	if resolved == nil {
		return true, nil
	}

	if ok, err := fetchOptionalID(ctx, q, mvUpdateRunItemHeartbeatSQL, *resolved, validationID.String(), mvInitialAttemptNumber, observedAt); err != nil || !ok {
		return false, err
	}

	if attemptID != nil {
		return fetchOptionalID(ctx, q, mvUpdateAttemptHeartbeatByIDSQL, *resolved, *attemptID, observedAt)
	}
	return fetchOptionalID(ctx, q, mvUpdateLatestAttemptHeartbeatSQL, *resolved, observedAt)
}

const (
	mvUpdateRunHeartbeatSQL = `
        UPDATE machine_validation
        SET
            last_heartbeat_at=$2,
            state='InProgress'
        WHERE id=$1
            AND end_time IS NULL
            AND state IN ('Started', 'InProgress')
        RETURNING id`

	mvResolveRunItemByAttemptSQL = `
            SELECT run_item.id
            FROM machine_validation_run_items run_item
            JOIN machine_validation_attempts attempt
                ON attempt.run_item_id=run_item.id
            WHERE run_item.run_id=$1
                AND attempt.id=$2`
	mvResolveRunItemByIDSQL = `
            SELECT id
            FROM machine_validation_run_items
            WHERE run_id=$1
                AND id=$2`
	mvResolveRunItemByTestSQL = `
            SELECT id
            FROM machine_validation_run_items
            WHERE run_id=$1
                AND test_id=$2`

	mvUpdateRunItemHeartbeatSQL = `
        UPDATE machine_validation_run_items
        SET
            state='Running',
            attempt=GREATEST(attempt, $3),
            started_at=COALESCE(started_at, $4),
            last_heartbeat_at=$4
        WHERE id=$1
            AND run_id=$2
            AND state IN ('Pending', 'Running')
        RETURNING id`

	mvUpdateAttemptHeartbeatByIDSQL = `
                UPDATE machine_validation_attempts
                SET
                    state='Running',
                    started_at=COALESCE(started_at, $3),
                    last_heartbeat_at=$3
                WHERE run_item_id=$1
                    AND id=$2
                    AND state IN ('Pending', 'Running')
                RETURNING id`
	mvUpdateLatestAttemptHeartbeatSQL = `
                WITH selected_attempt AS (
                    SELECT id
                    FROM machine_validation_attempts
                    WHERE run_item_id=$1
                    ORDER BY attempt_number DESC
                    LIMIT 1
                )
                UPDATE machine_validation_attempts
                SET
                    state='Running',
                    started_at=COALESCE(started_at, $2),
                    last_heartbeat_at=$2
                WHERE id=(SELECT id FROM selected_attempt)
                    AND state IN ('Pending', 'Running')
                RETURNING id`
)

func mvResolveRunItemForHeartbeat(ctx context.Context, q Querier, validationID machinemodel.MachineValidationID, runItemID, attemptID, testID *string) (*string, error) {
	var query, arg string
	switch {
	case attemptID != nil:
		query, arg = mvResolveRunItemByAttemptSQL, *attemptID
	case runItemID != nil:
		query, arg = mvResolveRunItemByIDSQL, *runItemID
	case testID != nil:
		query, arg = mvResolveRunItemByTestSQL, *testID
	default:
		return nil, nil
	}
	var id string
	switch err := q.QueryRowContext(ctx, query, validationID.String(), arg).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(query, err)
	}
	return &id, nil
}
