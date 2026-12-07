package rackcontroller

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file holds the database functions the rack controller calls, with
// Core's SQL text: crates/api-db/src/rack.rs, the switch and power shelf
// reads (switch.rs, power_shelf.rs), health_report.rs and the parts of
// cm_action.rs that rack::update runs.

// Querier is what *sql.DB, *sql.Tx and *sql.Conn have in common.
type Querier = statecontroller.Querier

func queryErr(op string, err error) error { return &machinedb.QueryError{Op: op, Err: err} }

// rackColumns is the column list every rack query of rack.rs selects or
// returns, in Core's order.
const (
	sqlFindRacks = `SELECT id, rack_profile_id, rack_group_id, config, controller_state,
                controller_state_version, controller_state_outcome, health_reports,
                firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                name, description, labels, version FROM racks`

	// rack::find_ids (rack.rs:79) with RackSearchFilter::default(): no label
	// filter, DeletedFilter::Exclude.
	sqlFindRackIDs = "SELECT id FROM racks WHERE TRUE " + " AND deleted IS NULL"

	// cm_action::lock (cm_action.rs:153) for Target::Rack.
	sqlLockRack = "SELECT id FROM racks WHERE id = $1 FOR UPDATE"

	// rack::update (rack.rs:215)
	sqlFindRackMaintenanceAction = "SELECT id FROM cm_actions WHERE rack_id = $1 AND request_key = $2"

	// cm_action::create (cm_action.rs:131) for Target::Rack.
	sqlCreateRackAction = "INSERT INTO cm_actions (id, rack_id, request_key, metadata) VALUES ($1, $2, $3, $4)"

	// rack::update (rack.rs:255)
	sqlUpdateRackConfig = `UPDATE racks
        SET config = CASE
            WHEN COALESCE((config->>'maintenance_termination_requested')::boolean, false)
                AND controller_state->>'state' = 'maintenance'
                THEN config
            WHEN COALESCE((config->>'maintenance_termination_requested')::boolean, false)
                THEN jsonb_set($1::jsonb, '{maintenance_termination_requested}', 'false'::jsonb)
            ELSE $1::jsonb
        END,
        updated = NOW()
        WHERE id = $2
        RETURNING id, rack_profile_id, rack_group_id, config, controller_state,
                  controller_state_version, controller_state_outcome, health_reports,
                  firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                  name, description, labels, version`

	// rack::try_update_controller_state (rack.rs:331)
	sqlTryUpdateRackControllerState = `UPDATE racks SET controller_state = $1, controller_state_version = $2 WHERE id = $3 AND controller_state_version = $4 AND NOT (COALESCE((config->>'maintenance_termination_requested')::boolean, false) AND controller_state->>'state' = 'maintenance')
             RETURNING id, rack_profile_id, rack_group_id, config, controller_state,
                       controller_state_version, controller_state_outcome, health_reports,
                       firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                       name, description, labels, version`

	// rack::update_controller_state_outcome (rack.rs:356)
	sqlUpdateRackControllerStateOutcome = "UPDATE racks SET controller_state_outcome = $1 WHERE id = $2"

	// rack::mark_as_deleted (rack.rs:371)
	sqlMarkRackAsDeleted = `UPDATE racks SET updated=NOW(), deleted=NOW() WHERE id=$1
                 RETURNING id, rack_profile_id, rack_group_id, config, controller_state,
                           controller_state_version, controller_state_outcome, health_reports,
                           firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                           name, description, labels, version`

	// rack::update_firmware_upgrade_job (rack.rs:386)
	sqlUpdateRackFirmwareUpgradeJob = "UPDATE racks SET firmware_upgrade_job = $1, updated = NOW() WHERE id = $2 RETURNING id"

	// health_report::insert_health_report (health_report.rs:28) for table
	// "racks": the text sqlx's QueryBuilder produces.
	sqlInsertRackHealthReport = `UPDATE racks SET health_reports = jsonb_set(
            coalesce(health_reports, '{"merges": {}}'::jsonb),
            $1, $2) WHERE id = $3 RETURNING id`

	// health_report::remove_health_report (health_report.rs:73) for table
	// "racks".
	sqlRemoveRackHealthReport = "UPDATE racks SET health_reports = (health_reports #- $1) WHERE id = $2 RETURNING id"
)

// scanner is *sql.Row and *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

// columnDecode is sqlx::Error::ColumnDecode.
func columnDecode(column string, err error) error {
	return fmt.Errorf("error occurred while decoding column %q: %w", column, err)
}

// scanRack is `impl FromRow for Rack` (rack.rs:434): SQL NULL is None for
// controller_state_outcome, firmware_upgrade_job and nvos_update_job and the
// empty default for health_reports; `{}` is also None for
// controller_state_outcome; any other value the model rejects is an error.
func scanRack(row scanner) (*Rack, error) {
	var (
		id                                           string
		profileID, groupID                           sql.NullString
		config, controllerState                      []byte
		outcome, healthReports, firmwareJob, nvosJob []byte
		stateVersion, version                        configversion.ConfigVersion
		created, updated                             sql.NullTime
		deleted                                      sql.NullTime
		name, description                            string
		labels                                       []byte
		rack                                         Rack
	)
	if err := row.Scan(&id, &profileID, &groupID, &config, &controllerState, &stateVersion, &outcome,
		&healthReports, &firmwareJob, &nvosJob, &created, &updated, &deleted, &name, &description, &labels, &version); err != nil {
		return nil, err
	}
	rack.ID = ID(id)
	if profileID.Valid {
		rack.RackProfileID = &profileID.String
	}
	if groupID.Valid {
		rack.RackGroupID = &groupID.String
	}
	if err := rack.Config.UnmarshalJSON(config); err != nil {
		return nil, columnDecode("config", err)
	}
	state, err := UnmarshalState(controllerState)
	if err != nil {
		return nil, columnDecode("controller_state", err)
	}
	rack.ControllerState = configversion.NewVersioned(state, stateVersion)
	if outcome != nil {
		// Older writers store `{}` without an `outcome` tag.
		if fields, err := asObject(outcome, "an outcome"); err != nil || len(fields) > 0 {
			var o statecontroller.PersistentStateHandlerOutcome
			if err := o.UnmarshalJSON(outcome); err != nil {
				return nil, columnDecode("controller_state_outcome", err)
			}
			rack.ControllerStateOutcome = &o
		}
	}
	rack.HealthReports = machinemodel.HealthReportSources{Merges: map[string]machinemodel.HealthReport{}}
	if healthReports != nil {
		if err := machinemodel.Unmarshal(healthReports, &rack.HealthReports); err != nil {
			return nil, columnDecode("health_reports", err)
		}
		if rack.HealthReports.Merges == nil {
			rack.HealthReports.Merges = map[string]machinemodel.HealthReport{}
		}
	}
	if firmwareJob != nil {
		if rack.FirmwareUpgradeJob, err = decodeFirmwareUpgradeJob(firmwareJob); err != nil {
			return nil, columnDecode("firmware_upgrade_job", err)
		}
	}
	if nvosJob != nil {
		if rack.NvosUpdateJob, err = decodeNvosUpdateJob(nvosJob); err != nil {
			return nil, columnDecode("nvos_update_job", err)
		}
	}
	rack.Created, rack.Updated = created.Time, updated.Time
	if deleted.Valid {
		rack.Deleted = &deleted.Time
	}
	rack.Metadata = machinemodel.Metadata{Name: name, Description: description, Labels: map[string]string{}}
	if err := machinemodel.Unmarshal(labels, &rack.Metadata.Labels); err != nil {
		return nil, columnDecode("labels", err)
	}
	rack.Version = version
	return &rack, nil
}

// FindByID is rack::find_by (rack.rs:50) with ObjectColumnFilter::One on
// the id column.
func FindByID(ctx context.Context, q Querier, id ID) ([]*Rack, error) {
	query := sqlFindRacks + " WHERE id=" + "$1"
	rows, err := q.QueryContext(ctx, query, id.String())
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []*Rack
	for rows.Next() {
		rack, err := scanRack(rows)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, rack)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// queryIDs runs a query that returns one text id per row.
func queryIDs(ctx context.Context, q Querier, op, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// FindIDs is rack::find_ids (rack.rs:79) with RackSearchFilter::default().
func FindIDs(ctx context.Context, q Querier) ([]ID, error) {
	ids, err := queryIDs(ctx, q, "rack::find_ids", sqlFindRackIDs)
	if err != nil {
		return nil, err
	}
	out := make([]ID, len(ids))
	for i, id := range ids {
		out[i] = ID(id)
	}
	return out, nil
}

// newUUIDv4 is uuid::Uuid::new_v4, as text.
func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// reconcileRackActions is cm_action::reconcile (cm_action.rs:169) for
// Target::Rack: retire the rack's actions whose request was replaced or
// cleared and keep the latest 20 completed ones.
func reconcileRackActions(ctx context.Context, q Querier, id ID) error {
	const (
		table    = "racks"
		column   = "rack_id"
		pending  = "config->'maintenance_requested'"
		admitted = "config->'maintenance_requested'->>'action_id'"
	)
	live := "EXISTS (SELECT 1 FROM " + table + " WHERE id = $1 AND (" + pending + "->>'requested_at' = a.request_key OR " + admitted + " = a.id::text OR controller_state->'request'->>'requested_at' = a.request_key))"
	retire := "UPDATE cm_actions a SET completed_at = statement_timestamp() WHERE " + column + " = $1 AND completed_at IS NULL AND NOT (" + live + ")"
	if _, err := q.ExecContext(ctx, retire, id.String()); err != nil {
		return queryErr(retire, err)
	}
	trim := "DELETE FROM cm_actions a WHERE " + column + " = $1 AND completed_at IS NOT NULL AND NOT (" + live + ") AND id NOT IN (SELECT id FROM cm_actions WHERE " + column + " = $1 AND completed_at IS NOT NULL ORDER BY completed_at DESC, created_at DESC, id DESC LIMIT 20)"
	if _, err := q.ExecContext(ctx, trim, id.String()); err != nil {
		return queryErr(trim, err)
	}
	return nil
}

// Update is rack::update (rack.rs:196): write the rack's config.
//
// Core runs it in a nested transaction on the caller's connection
// (Transaction::begin_inner, a savepoint): it locks the rack row, gives a
// pending maintenance request without an action id its cm_actions record,
// writes the config unless a maintenance termination is latched, and
// reconciles the rack's actions.
//
// The trace id stored with a new action is Core's
// `correlation::current_id().unwrap_or_else(TraceId::generate)`; there is no
// tracing span here, so it is always generated.
func Update(ctx context.Context, tx *sql.Tx, id ID, config RackConfig) (*Rack, error) {
	const savepoint = "_sqlx_savepoint_rack_update"
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+savepoint); err != nil {
		return nil, statecontroller.TransactionError(err)
	}
	rack, err := updateInner(ctx, tx, id, config)
	if err != nil {
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+savepoint)
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint); err != nil {
		return nil, statecontroller.TransactionError(err)
	}
	return rack, nil
}

func updateInner(ctx context.Context, tx *sql.Tx, id ID, config RackConfig) (*Rack, error) {
	var locked string
	switch err := tx.QueryRowContext(ctx, sqlLockRack, id.String()).Scan(&locked); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, &machinedb.NotFoundError{Kind: "rack", ID: id.String()}
	case err != nil:
		return nil, queryErr(sqlLockRack, err)
	}
	config = config.clone()
	if scope := config.MaintenanceRequested; scope != nil && scope.ActionID == nil && scope.RequestedAt != nil {
		requestedAt := machinemodel.FormatTime(scope.RequestedAt.Time)
		var actionID string
		switch err := tx.QueryRowContext(ctx, sqlFindRackMaintenanceAction, id.String(), requestedAt).Scan(&actionID); {
		case errors.Is(err, sql.ErrNoRows):
			actionID = newUUIDv4()
			var trace [16]byte
			_, _ = rand.Read(trace[:])
			metadata := `{"trace_id":"` + hex.EncodeToString(trace[:]) + `"}`
			if _, err := tx.ExecContext(ctx, sqlCreateRackAction, actionID, id.String(), requestedAt, metadata); err != nil {
				return nil, queryErr(sqlCreateRackAction, err)
			}
		case err != nil:
			return nil, queryErr("rack::maintenance action", err)
		}
		scope.ActionID = &actionID
	}
	configJSON, err := config.MarshalJSON()
	if err != nil {
		return nil, err
	}
	rack, err := scanRack(tx.QueryRowContext(ctx, sqlUpdateRackConfig, string(configJSON), id.String()))
	if err != nil {
		return nil, queryErr(sqlUpdateRackConfig, err)
	}
	if err := reconcileRackActions(ctx, tx, id); err != nil {
		return nil, err
	}
	return rack, nil
}

// TryUpdateControllerState is rack::try_update_controller_state
// (rack.rs:322). applied is false when the rack is gone, its version
// changed, or a maintenance termination is latched while the stored state is
// Maintenance.
func TryUpdateControllerState(ctx context.Context, q Querier, id ID, expectedVersion, newVersion configversion.ConfigVersion, newState State) (applied bool, err error) {
	stateJSON, err := MarshalState(newState)
	if err != nil {
		return false, err
	}
	rows, err := q.QueryContext(ctx, sqlTryUpdateRackControllerState, string(stateJSON), newVersion, id.String(), expectedVersion)
	if err != nil {
		return false, queryErr("try_update_controller_state", err)
	}
	defer rows.Close()
	if rows.Next() {
		if _, err := scanRack(rows); err != nil {
			return false, queryErr("try_update_controller_state", err)
		}
		applied = true
	}
	if err := rows.Err(); err != nil {
		return false, queryErr("try_update_controller_state", err)
	}
	return applied, nil
}

// UpdateControllerStateOutcome is rack::update_controller_state_outcome
// (rack.rs:356).
func UpdateControllerStateOutcome(ctx context.Context, q Querier, id ID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	if _, err := q.ExecContext(ctx, sqlUpdateRackControllerStateOutcome, outcome, id.String()); err != nil {
		return queryErr("update_controller_state_outcome", err)
	}
	return nil
}

// MarkAsDeleted is rack::mark_as_deleted (rack.rs:371).
func MarkAsDeleted(ctx context.Context, q Querier, id ID) (*Rack, error) {
	rack, err := scanRack(q.QueryRowContext(ctx, sqlMarkRackAsDeleted, id.String()))
	if err != nil {
		return nil, queryErr(sqlMarkRackAsDeleted, err)
	}
	return rack, nil
}

// clearFirmwareUpgradeJob is rack::update_firmware_upgrade_job (rack.rs:386)
// with job = None, the only value the ported states write.
func clearFirmwareUpgradeJob(ctx context.Context, q Querier, id ID) error {
	var updated string
	if err := q.QueryRowContext(ctx, sqlUpdateRackFirmwareUpgradeJob, nil, id.String()).Scan(&updated); err != nil {
		return queryErr("update_firmware_upgrade_job", err)
	}
	return nil
}

// insertHealthReport is rack::insert_health_report (rack.rs:427) in Merge
// mode: store the report under merges.<report.Source>.
func insertHealthReport(ctx context.Context, q Querier, id ID, report machinemodel.HealthReport) error {
	reportJSON, err := machinemodel.Marshal(report.NormalizedForSerde())
	if err != nil {
		return err
	}
	var updated string
	if err := q.QueryRowContext(ctx, sqlInsertRackHealthReport, []string{"merges", report.Source}, string(reportJSON), id.String()).Scan(&updated); err != nil {
		return queryErr("insert racks health report", err)
	}
	return nil
}

// removeHealthReport is rack::remove_health_report (rack.rs:436) in Merge
// mode: remove merges.<source>.
func removeHealthReport(ctx context.Context, q Querier, id ID, source string) error {
	var updated string
	if err := q.QueryRowContext(ctx, sqlRemoveRackHealthReport, []string{"merges", source}, id.String()).Scan(&updated); err != nil {
		return queryErr("remove racks health report", err)
	}
	return nil
}

// ---------------------------------------------------------------------
// Switches and power shelves

// deletedFilter is model::DeletedFilter.
type deletedFilter int

const (
	// deletedExclude is the default.
	deletedExclude deletedFilter = iota
	deletedOnly
	deletedInclude
)

// componentSearchFilter is the part of SwitchSearchFilter and
// PowerShelfSearchFilter the rack controller sets.
type componentSearchFilter struct {
	rackID          *ID
	deleted         deletedFilter
	controllerState *string
}

// findComponentIDs builds the text of switch::find_ids (switch.rs:231) and
// power_shelf::find_ids (power_shelf.rs:224) for the filter fields the rack
// controller sets; the two differ in table and alias only.
func findComponentIDs(ctx context.Context, q Querier, op, table, alias string, filter componentSearchFilter) ([]string, error) {
	query := "SELECT DISTINCT " + alias + ".id FROM " + table + " " + alias
	query += " WHERE TRUE"
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if filter.rackID != nil {
		query += " AND " + alias + ".rack_id = " + bind(filter.rackID.String())
	}
	switch filter.deleted {
	case deletedExclude:
		query += " AND " + alias + ".deleted IS NULL"
	case deletedOnly:
		query += " AND " + alias + ".deleted IS NOT NULL"
	}
	if filter.controllerState != nil {
		query += " AND " + alias + ".controller_state->>'state' = " + bind(*filter.controllerState)
	}
	return queryIDs(ctx, q, op, query, args...)
}

// findSwitchIDs is switch::find_ids (switch.rs:231).
func findSwitchIDs(ctx context.Context, q Querier, filter componentSearchFilter) ([]string, error) {
	return findComponentIDs(ctx, q, "switch::find_ids", "switches", "s", filter)
}

// findPowerShelfIDs is power_shelf::find_ids (power_shelf.rs:224).
func findPowerShelfIDs(ctx context.Context, q Querier, filter componentSearchFilter) ([]string, error) {
	return findComponentIDs(ctx, q, "power_shelf::find_ids", "power_shelves", "ps", filter)
}

// sqlSwitchesWithBmcInfo is SWITCHES_WITH_BMC_INFO (switch.rs:328).
const sqlSwitchesWithBmcInfo = `SELECT
    id, config, status, deleted, bmc_mac_address, bmc_info,
    bmc_credential_rotation_requested, decommission_requested,
    controller_state, controller_state_version, controller_state_outcome,
    switch_maintenance_requested || jsonb_build_object('action_id', (SELECT id FROM cm_actions WHERE switch_id = switches.id AND request_key = switches.switch_maintenance_requested->>'requested_at')) AS switch_maintenance_requested, switch_reprovisioning_requested,
    firmware_upgrade_status, nvos_update_status, fabric_manager_status,
    nvlink_domain_uuid, name, description, labels, version, is_primary,
    rack_id, slot_number, tray_index, health_reports
FROM (
    SELECT s.*, bmc.json AS bmc_info
    FROM switches s
    LEFT JOIN LATERAL (
        SELECT jsonb_strip_nulls(jsonb_build_object(
            'machine_interface_id', bmc_i.id,
            'ip', host(bmc_addr.address),
            'mac', bmc_i.mac_address::text
        )) AS json
        FROM machine_interfaces bmc_i
        LEFT JOIN LATERAL (
            SELECT a.address
            FROM machine_interface_addresses a
            WHERE a.interface_id = bmc_i.id
            ORDER BY family(a.address), a.address
            LIMIT 1
        ) AS bmc_addr ON true
        WHERE bmc_i.switch_id = s.id
          AND bmc_i.interface_type = 'Bmc'
        ORDER BY bmc_i.created ASC
        LIMIT 1
    ) AS bmc ON true
) AS switches`

// sqlPowerShelvesWithBmcInfo is POWER_SHELVES_WITH_BMC_INFO
// (power_shelf.rs:268).
const sqlPowerShelvesWithBmcInfo = `SELECT
    id, config, status, deleted, bmc_mac_address, bmc_info,
    bmc_credential_rotation_requested, decommission_requested,
    controller_state, controller_state_version, controller_state_outcome,
    power_shelf_maintenance_requested || jsonb_build_object('action_id', (SELECT id FROM cm_actions WHERE power_shelf_id = power_shelves.id AND request_key = power_shelves.power_shelf_maintenance_requested->>'requested_at')) AS power_shelf_maintenance_requested, power_shelf_reprovisioning_requested,
    firmware_upgrade_status, nvlink_domain_uuid, name, description, labels,
    version, rack_id, health_reports
FROM (
    SELECT ps.*, bmc.json AS bmc_info
    FROM power_shelves ps
    LEFT JOIN LATERAL (
        SELECT jsonb_strip_nulls(jsonb_build_object(
            'machine_interface_id', bmc_i.id,
            'ip', host(bmc_addr.address),
            'mac', bmc_i.mac_address::text
        )) AS json
        FROM machine_interfaces bmc_i
        LEFT JOIN LATERAL (
            SELECT a.address
            FROM machine_interface_addresses a
            WHERE a.interface_id = bmc_i.id
            ORDER BY family(a.address), a.address
            LIMIT 1
        ) AS bmc_addr ON true
        WHERE bmc_i.power_shelf_id = ps.id
          AND bmc_i.interface_type = 'Bmc'
        ORDER BY bmc_i.created ASC
        LIMIT 1
    ) AS bmc ON true
) AS power_shelves`

// rackComponent is what the rack controller reads of a model::switch::Switch
// or model::power_shelf::PowerShelf row. Core decodes the whole row; here
// only these columns are decoded, so a row with another column Core's model
// rejects loads here and fails there.
type rackComponent struct {
	id string
	// bmcIP is bmc_info.ip.
	bmcIP *netip.Addr
	// controllerState is the controller_state column as stored.
	controllerState []byte
	// reprovisioningRequested is switch_reprovisioning_requested /
	// power_shelf_reprovisioning_requested as stored, nil for SQL NULL.
	reprovisioningRequested []byte
}

// findComponentsByIDs runs switch::find_by (switch.rs:360) or
// power_shelf::find_by (power_shelf.rs:299) with ObjectColumnFilter::List on
// the id column.
func findComponentsByIDs(ctx context.Context, q Querier, base, reprovisioningColumn string, ids []string) ([]rackComponent, error) {
	query := base + " WHERE id=ANY(" + "$1" + ")"
	rows, err := q.QueryContext(ctx, query, ids)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryErr(query, err)
	}
	var out []rackComponent
	for rows.Next() {
		var (
			c       rackComponent
			bmcInfo []byte
		)
		dest := make([]any, len(columns))
		for i, name := range columns {
			switch name {
			case "id":
				dest[i] = &c.id
			case "bmc_info":
				dest[i] = &bmcInfo
			case "controller_state":
				dest[i] = &c.controllerState
			case reprovisioningColumn:
				dest[i] = &c.reprovisioningRequested
			default:
				dest[i] = new(any)
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, queryErr(query, err)
		}
		if bmcInfo != nil {
			var info machinemodel.BmcInfo
			if err := machinemodel.Unmarshal(bmcInfo, &info); err != nil {
				return nil, queryErr(query, columnDecode("bmc_info", err))
			}
			if info.IP != nil {
				ip := info.IP.Addr
				c.bmcIP = &ip
			}
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findSwitchesByIDs is switch::find_by with a list of ids.
func findSwitchesByIDs(ctx context.Context, q Querier, ids []string) ([]rackComponent, error) {
	return findComponentsByIDs(ctx, q, sqlSwitchesWithBmcInfo, "switch_reprovisioning_requested", ids)
}

// findPowerShelvesByIDs is power_shelf::find_by with a list of ids.
func findPowerShelvesByIDs(ctx context.Context, q Querier, ids []string) ([]rackComponent, error) {
	return findComponentsByIDs(ctx, q, sqlPowerShelvesWithBmcInfo, "power_shelf_reprovisioning_requested", ids)
}
