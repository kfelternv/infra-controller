package machinedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The parts of Core's machine_validation DB layer
// (crates/api-db/src/machine_validation.rs) ForgeAgentControl needs.

// ScoutMachineValidationFilter is model::machine::MachineValidationFilter
// (crates/api-model/src/machine/mod.rs:3965).
type ScoutMachineValidationFilter struct {
	Tags              []string  `serde:"tags"`
	AllowedTests      []string  `serde:"allowed_tests"`
	RunUnverfiedTests *bool     `serde:"run_unverfied_tests"`
	Contexts          *[]string `serde:"contexts"`
}

// ScoutMachineValidation is model::machine_validation::MachineValidation
// (crates/api-model/src/machine_validation.rs:226) as its FromRow decodes it.
type ScoutMachineValidation struct {
	ID                 machinemodel.MachineValidationID
	MachineID          machinemodel.MachineID
	Name               string
	StartTime          *time.Time
	EndTime            *time.Time
	Filter             *ScoutMachineValidationFilter
	Context            *string
	State              string
	Total              int32
	Completed          int32
	DurationToComplete int64
	LastHeartbeatAt    *time.Time
}

const sqlScoutMarkValidationInProgressIfActive = `
        UPDATE machine_validation
        SET state=$2
        WHERE id=$1
        AND end_time IS NULL
        AND state IN ('Started', 'InProgress')
        RETURNING
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at`

// scoutValidationState is MachineValidationState::from_str (strum
// EnumString): the canonical name of a stored state.
func scoutValidationState(raw string) (string, bool) {
	switch raw {
	case "Started", "InProgress", "Skipped", "Failed":
		return raw, true
	case "Success", "Completed":
		return "Success", true
	}
	return "", false
}

// ScoutMarkValidationInProgressIfActive is
// machine_validation::mark_in_progress_if_active (machine_validation.rs:103):
// move a run that is still Started or InProgress and has no end time to
// InProgress and return it; nil when the run is not active or does not exist.
func ScoutMarkValidationInProgressIfActive(ctx context.Context, q Querier, id machinemodel.MachineValidationID) (*ScoutMachineValidation, error) {
	const query = sqlScoutMarkValidationInProgressIfActive
	var (
		v         ScoutMachineValidation
		name      sql.NullString
		startTime sql.NullTime
		endTime   sql.NullTime
		filter    []byte
		context   sql.NullString
		state     sql.NullString
		total     sql.NullInt32
		completed sql.NullInt32
		duration  sql.NullInt64
		heartbeat sql.NullTime
	)
	switch err := q.QueryRowContext(ctx, query, id.String(), "InProgress").Scan(
		&v.ID, &v.MachineID, &name, &startTime, &endTime, &filter, &context, &state, &total,
		&completed, &duration, &heartbeat); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(query, err)
	}
	// The Rust row type holds these as non-optional values: a NULL does
	// not decode.
	for column, valid := range map[string]bool{
		"name": name.Valid, "state": state.Valid, "total": total.Valid,
		"completed": completed.Valid, "duration_to_complete": duration.Valid,
	} {
		if !valid {
			return nil, queryErr(query, fmt.Errorf("column %s: unexpected null", column))
		}
	}
	canonical, ok := scoutValidationState(state.String)
	if !ok {
		return nil, queryErr(query, fmt.Errorf("invalid machine_validation.state: %s (Matching variant not found)", state.String))
	}
	v.Name, v.State = name.String, canonical
	v.Total, v.Completed, v.DurationToComplete = total.Int32, completed.Int32, duration.Int64
	if startTime.Valid {
		t := startTime.Time.UTC()
		v.StartTime = &t
	}
	if endTime.Valid {
		t := endTime.Time.UTC()
		v.EndTime = &t
	}
	if heartbeat.Valid {
		t := heartbeat.Time.UTC()
		v.LastHeartbeatAt = &t
	}
	if context.Valid {
		v.Context = &context.String
	}
	if filter != nil {
		var f ScoutMachineValidationFilter
		if err := machinemodel.Unmarshal(filter, &f); err != nil {
			return nil, queryErr(query, err)
		}
		v.Filter = &f
	}
	return &v, nil
}
