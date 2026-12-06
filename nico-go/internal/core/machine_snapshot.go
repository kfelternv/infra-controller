package core

import (
	"context"
	_ "embed"
	"strings"
	"sync"
)

// Core's JSON machine snapshot query (crates/api-db/src/queries.rs and
// crates/api-db/src/machine.rs:103). The template is a verbatim copy of
// crates/api-db/src/sql/machine_snapshots.sql.template; a test compares the
// two when the crates tree is present.

//go:embed machine_snapshots.sql.template
var machineSnapshotsTemplate string

// machineSnapshotsNoHistory is queries::MACHINE_SNAPSHOTS_NO_HISTORY:
// replace_sql over the template with both history placeholders dropped.
var machineSnapshotsNoHistory = sync.OnceValue(func() string {
	var kept []string
	for _, line := range strings.Split(machineSnapshotsTemplate, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") ||
			trimmed == "__HISTORY_SELECT__" || trimmed == "__HISTORY_JOIN__" {
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, " ")
})

// jsonMachineSnapshotQuery is machine::JSON_MACHINE_SNAPSHOT_QUERY.
func jsonMachineSnapshotQuery() string {
	return "SELECT row_to_json(m.*) FROM (" + machineSnapshotsNoHistory() + ") m INNER JOIN machines ON machines.id = m.id"
}

// findDpusByHostMachineID is machine::find_dpus_by_host_machine_id (:1437).
// It returns each attached DPU's snapshot as the JSON text Core decodes.
func findDpusByHostMachineID(ctx context.Context, q querier, hostMachineID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, jsonMachineSnapshotQuery()+`
                WHERE m.id = ANY(ARRAY(
                    SELECT mi.attached_dpu_machine_id FROM machine_interfaces mi
                    WHERE mi.machine_id = $1
                    AND mi.interface_type != 'Bmc'
                    AND mi.attached_dpu_machine_id IS NOT NULL))`, hostMachineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var snapshot string
		if err := rows.Scan(&snapshot); err != nil {
			return nil, err
		}
		out = append(out, snapshot)
	}
	return out, rows.Err()
}
