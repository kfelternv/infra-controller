package statecontroller

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// StateHistoryTable identifies a table that stores state history (Core:
// db::state_history::StateHistoryTableId::sql_table).
type StateHistoryTable string

const (
	MachineStateHistory          StateHistoryTable = "machine_state_history"
	NetworkSegmentStateHistory   StateHistoryTable = "network_segment_state_history"
	VpcPrefixStateHistory        StateHistoryTable = "vpc_prefix_state_history"
	DpaInterfaceStateHistory     StateHistoryTable = "dpa_interface_state_history"
	IbPartitionStateHistory      StateHistoryTable = "ib_partition_state_history"
	PowerShelfStateHistory       StateHistoryTable = "power_shelf_state_history"
	RackStateHistory             StateHistoryTable = "rack_state_history"
	NvLinkDomainStateHistory     StateHistoryTable = "nvlink_domain_state_history"
	SitePrefixStateHistory       StateHistoryTable = "site_prefix_state_history"
	SwitchStateHistory           StateHistoryTable = "switch_state_history"
	ExtensionServiceStateHistory StateHistoryTable = "extension_service_state_history"
)

// StateHistoryRecord is one state an object entered.
type StateHistoryRecord struct {
	// State is the stored state as JSON text.
	State        string
	StateVersion configversion.ConfigVersion
	Time         time.Time
}

// Querier is what *sql.DB, *sql.Tx and *sql.Conn have in common.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// PersistStateHistoryRecord stores a state history record for an object
// (Core: db::state_history::persist). state is stored as its JSON encoding.
func PersistStateHistoryRecord(ctx context.Context, q Querier, table StateHistoryTable, objectID string, state any, stateVersion configversion.ConfigVersion) (StateHistoryRecord, error) {
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return StateHistoryRecord{}, err
	}
	query := "INSERT INTO " + string(table) + " (object_id, state, state_version) VALUES ($1, $2, $3)\n        RETURNING state::TEXT, state_version, timestamp"
	var rec StateHistoryRecord
	err = q.QueryRowContext(ctx, query, objectID, string(stateJSON), stateVersion.String()).
		Scan(&rec.State, &rec.StateVersion, &rec.Time)
	return rec, err
}

// StateHistoryForObject returns the history of one object, oldest first
// (Core: db::state_history::for_object).
func StateHistoryForObject(ctx context.Context, q Querier, table StateHistoryTable, objectID string) ([]StateHistoryRecord, error) {
	query := "SELECT state::TEXT, state_version, timestamp FROM " + string(table) + " WHERE object_id = $1 ORDER BY id ASC"
	rows, err := q.QueryContext(ctx, query, objectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StateHistoryRecord
	for rows.Next() {
		var rec StateHistoryRecord
		if err := rows.Scan(&rec.State, &rec.StateVersion, &rec.Time); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// StateHistoryByObjectIDs returns the history of several objects keyed by
// object id, each oldest first (Core: db::state_history::find_by_object_ids).
func StateHistoryByObjectIDs(ctx context.Context, q Querier, table StateHistoryTable, objectIDs []string) (map[string][]StateHistoryRecord, error) {
	out := map[string][]StateHistoryRecord{}
	if len(objectIDs) == 0 {
		return out, nil
	}
	var b strings.Builder
	b.WriteString("SELECT object_id, state::TEXT, state_version, timestamp FROM ")
	b.WriteString(string(table))
	b.WriteString(" WHERE object_id IN (")
	args := make([]any, len(objectIDs))
	for i, id := range objectIDs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("$" + strconv.Itoa(i+1))
		args[i] = id
	}
	b.WriteString(") ORDER BY id ASC")
	rows, err := q.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var rec StateHistoryRecord
		if err := rows.Scan(&id, &rec.State, &rec.StateVersion, &rec.Time); err != nil {
			return nil, err
		}
		out[id] = append(out[id], rec)
	}
	return out, rows.Err()
}

// UpdateStateHistoryObjectIDs renames all history entries of one object id
// to another (Core: db::state_history::update_object_ids).
func UpdateStateHistoryObjectIDs(ctx context.Context, q Querier, table StateHistoryTable, oldObjectID, newObjectID string) error {
	_, err := q.ExecContext(ctx, "UPDATE "+string(table)+" SET object_id = $1 WHERE object_id = $2", newObjectID, oldObjectID)
	return err
}
