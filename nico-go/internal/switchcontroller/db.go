package switchcontroller

// Core SQL the switch state controller runs. Each query is Core's text
// (crates/api-db/src/switch.rs, machine_interface.rs, credential_rotation.rs).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Querier is what *sql.DB, *sql.Tx and *sql.Conn have in common.
type Querier = statecontroller.Querier

// QueryError is DatabaseError::query / DatabaseError::new: the failing
// query (or Core's label for it) and the driver error.
type QueryError struct {
	Query string
	Err   error
}

func (e *QueryError) Error() string {
	return fmt.Sprintf("Database Error: %v query=%q", e.Err, e.Query)
}

func (e *QueryError) Unwrap() error { return e.Err }

func queryErr(query string, err error) error { return &QueryError{Query: query, Err: err} }

// switchesWithBmcInfo is switch::SWITCHES_WITH_BMC_INFO (switch.rs).
const switchesWithBmcInfo = `SELECT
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

// findIDs is db::switch::find_ids with the filter list_objects passes
// (io.rs:56): deleted switches included, no other condition.
func findIDs(ctx context.Context, q Querier) ([]ID, error) {
	const query = "SELECT DISTINCT s.id FROM switches s WHERE TRUE"
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr("switch::find_ids", err)
	}
	defer rows.Close()
	var ids []ID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, queryErr("switch::find_ids", err)
		}
		ids = append(ids, ID(id))
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr("switch::find_ids", err)
	}
	return ids, nil
}

func nullText(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, true
	case []byte:
		return string(t), true
	}
	return fmt.Sprint(v), true
}

// findByID is db::switch::find_by(ObjectColumnFilter::One(IdColumn, id))
// (switch.rs:360), decoding the columns the handlers read.
func findByID(ctx context.Context, q Querier, id ID) ([]*Switch, error) {
	query := switchesWithBmcInfo + " WHERE id=$1"
	rows, err := q.QueryContext(ctx, query, string(id))
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryErr(query, err)
	}
	var out []*Switch
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, queryErr(query, err)
		}
		row := make(map[string]any, len(columns))
		for i, name := range columns {
			row[name] = values[i]
		}
		sw, err := decodeSwitch(row)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, sw)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// decodeSwitch is `impl FromRow for Switch` for the fields of Switch.
func decodeSwitch(row map[string]any) (*Switch, error) {
	sw := &Switch{}
	id, ok := nullText(row["id"])
	if !ok {
		return nil, errors.New("id is NULL")
	}
	sw.ID = ID(id)
	if t, ok := row["deleted"].(time.Time); ok {
		sw.Deleted = &t
	}
	if text, ok := nullText(row["bmc_mac_address"]); ok {
		mac, err := nettype.ParseMAC(text)
		if err != nil {
			return nil, fmt.Errorf("bmc_mac_address: %w", err)
		}
		sw.BmcMacAddress = &mac
	}
	if text, ok := nullText(row["bmc_info"]); ok {
		var info BmcInfo
		if err := json.Unmarshal([]byte(text), &info); err != nil {
			return nil, fmt.Errorf("bmc_info: %w", err)
		}
		sw.BmcInfo = &info
	}
	sw.BmcCredentialRotationRequested, _ = row["bmc_credential_rotation_requested"].(bool)
	sw.DecommissionRequested, _ = row["decommission_requested"].(bool)

	stateText, ok := nullText(row["controller_state"])
	if !ok {
		return nil, errors.New("controller_state is NULL")
	}
	var state State
	if err := state.UnmarshalJSON([]byte(stateText)); err != nil {
		return nil, fmt.Errorf("controller_state: %w", err)
	}
	versionText, ok := nullText(row["controller_state_version"])
	if !ok {
		return nil, errors.New("controller_state_version is NULL")
	}
	version, err := configversion.Parse(versionText)
	if err != nil {
		return nil, fmt.Errorf("controller_state_version: %w", err)
	}
	sw.ControllerState = configversion.NewVersioned(state, version)

	if text, ok := nullText(row["switch_maintenance_requested"]); ok && strings.TrimSpace(text) != "null" {
		req, err := ParseMaintenanceRequest(json.RawMessage(text))
		if err != nil {
			return nil, fmt.Errorf("switch_maintenance_requested: %w", err)
		}
		sw.MaintenanceRequested = &req
	}
	if text, ok := nullText(row["switch_reprovisioning_requested"]); ok && strings.TrimSpace(text) != "null" {
		req, err := ParseReprovisionRequest(json.RawMessage(text))
		if err != nil {
			return nil, fmt.Errorf("switch_reprovisioning_requested: %w", err)
		}
		sw.ReprovisioningRequested = &req
	}
	if text, ok := nullText(row["rack_id"]); ok {
		sw.RackID = &text
	}
	sw.IsPrimary, _ = row["is_primary"].(bool)
	if n, ok := row["slot_number"].(int64); ok {
		v := int32(n)
		sw.SlotNumber = &v
	}
	if n, ok := row["tray_index"].(int64); ok {
		v := int32(n)
		sw.TrayIndex = &v
	}
	if text, ok := nullText(row["health_reports"]); ok {
		if err := machinemodel.Unmarshal([]byte(text), &sw.HealthReports); err != nil {
			return nil, fmt.Errorf("health_reports: %w", err)
		}
	}
	return sw, nil
}

// tryUpdateControllerState is db::switch::try_update_controller_state
// (switch.rs:381).
func tryUpdateControllerState(ctx context.Context, q Querier, id ID, expectedVersion, newVersion configversion.ConfigVersion, newState State) (bool, error) {
	const query = "UPDATE switches SET controller_state = $1, controller_state_version = $2 WHERE id = $3 AND controller_state_version = $4 AND ($5::jsonb IS NULL OR switch_maintenance_requested = $5::jsonb - 'action_id' OR (controller_state->>'state' = 'maintenance' AND controller_state->'request' = $5::jsonb)) RETURNING id"
	stateJSON, err := newState.MarshalJSON()
	if err != nil {
		return false, err
	}
	var maintenanceRequest any
	if newState.Kind == StateMaintenance && newState.Request != nil {
		b, err := newState.Request.MarshalJSON()
		if err != nil {
			return false, err
		}
		maintenanceRequest = string(b)
	}
	var returned string
	err = q.QueryRowContext(ctx, query, string(stateJSON), newVersion.String(), string(id), expectedVersion.String(), maintenanceRequest).Scan(&returned)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, queryErr("try_update_controller_state", err)
	}
	return true, nil
}

// updateControllerStateOutcome is db::switch::update_controller_state_outcome
// (switch.rs:410).
func updateControllerStateOutcome(ctx context.Context, q Querier, id ID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	const query = "UPDATE switches SET controller_state_outcome = $1 WHERE id = $2"
	b, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, query, string(b), string(id)); err != nil {
		return queryErr("update_controller_state_outcome", err)
	}
	return nil
}

// clearSwitchReprovisioningRequested is
// db::switch::clear_switch_reprovisioning_requested (switch.rs:455).
func clearSwitchReprovisioningRequested(ctx context.Context, q Querier, id ID) error {
	const query = "UPDATE switches SET switch_reprovisioning_requested = NULL WHERE id = $1 RETURNING id"
	var returned string
	err := q.QueryRowContext(ctx, query, string(id)).Scan(&returned)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return queryErr("clear_switch_reprovisioning_requested", err)
	}
	return nil
}

// clearDecommissionRequested is db::switch::clear_decommission_requested
// (switch.rs:485): fetch_one, so a missing row is an error.
func clearDecommissionRequested(ctx context.Context, q Querier, id ID) error {
	const query = "UPDATE switches SET decommission_requested = FALSE WHERE id = $1 RETURNING id"
	var returned string
	if err := q.QueryRowContext(ctx, query, string(id)).Scan(&returned); err != nil {
		return queryErr("switch::clear_decommission_requested", err)
	}
	return nil
}

// updateSlotAndTray is db::switch::update_slot_and_tray (switch.rs:678).
func updateSlotAndTray(ctx context.Context, q Querier, id ID, slotNumber, trayIndex *int32) error {
	const query = "UPDATE switches SET slot_number = $1, tray_index = $2 WHERE id = $3"
	if _, err := q.ExecContext(ctx, query, slotNumber, trayIndex, string(id)); err != nil {
		return queryErr("update_slot_and_tray", err)
	}
	return nil
}

// finalDelete is db::switch::final_delete (switch.rs:725).
func finalDelete(ctx context.Context, q Querier, id ID) error {
	const query = "DELETE FROM switches WHERE id = $1 RETURNING id"
	var returned string
	if err := q.QueryRowContext(ctx, query, string(id)).Scan(&returned); err != nil {
		return queryErr("final_delete", err)
	}
	return nil
}

// machineInterfaceSnapshotQuery is `machine_interface_snapshot_query!()`
// (machine_interface.rs).
const machineInterfaceSnapshotQuery = `
    SELECT
        mi.id, mi.attached_dpu_machine_id, mi.machine_id, mi.segment_id,
        mi.domain_id, mi.hostname, mi.interface_type, mi.mac_address, mi.boot_interface_id,
        mi.primary_interface, mi.created, mi.last_dhcp, mi.power_shelf_id, mi.switch_id,
        mi.association_type,
        COALESCE(addresses_agg.json, '[]'::json) AS addresses,
        COALESCE(vendors_agg.json, '[]'::json) AS vendors,
        ns.network_segment_type
    FROM machine_interfaces mi
    JOIN network_segments ns ON ns.id = mi.segment_id
    LEFT JOIN LATERAL (
        SELECT a.interface_id,
            json_agg(a.address) AS json
        FROM machine_interface_addresses a
        WHERE a.interface_id = mi.id
        GROUP BY a.interface_id
    ) AS addresses_agg ON true
    LEFT JOIN LATERAL (
        SELECT d.machine_interface_id,
            json_agg(d.vendor_string) AS json
        FROM dhcp_entries d
        WHERE d.machine_interface_id = mi.id
        GROUP BY d.machine_interface_id
    ) AS vendors_agg ON true`

// interfaceRef is the part of MachineInterfaceSnapshot
// handle_wait_for_os_machine_interface reads.
type interfaceRef struct {
	ID       string
	SwitchID *string
}

// findInterfacesByMac is db::machine_interface::find_by_mac_address
// (machine_interface.rs:526): find_by with
// ObjectColumnFilter::One(MacAddressColumn) on relation `mi`. The query
// returns whole interface snapshots; only id and switch_id are read here.
func findInterfacesByMac(ctx context.Context, q Querier, mac nettype.MAC) ([]interfaceRef, error) {
	query := machineInterfaceSnapshotQuery + " WHERE mi.mac_address=$1"
	rows, err := q.QueryContext(ctx, query, mac.HW())
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryErr(query, err)
	}
	var out []interfaceRef
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, queryErr(query, err)
		}
		var ref interfaceRef
		for i, name := range columns {
			switch name {
			case "id":
				ref.ID = uuidText(values[i])
			case "switch_id":
				if text, ok := nullText(values[i]); ok {
					ref.SwitchID = &text
				}
			}
		}
		if ref.ID == "" {
			return nil, queryErr(query, errors.New("no id column"))
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// uuidText renders a uuid column, which the driver returns as text or as
// its 16 bytes.
func uuidText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		if len(t) == 16 {
			return fmt.Sprintf("%x-%x-%x-%x-%x", t[0:4], t[4:6], t[6:8], t[8:10], t[10:16])
		}
		return string(t)
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", t[0:4], t[4:6], t[6:8], t[8:10], t[10:16])
	}
	return ""
}

// associateInterfaceWithSwitch is
// db::machine_interface::associate_interface_with_machine with
// MachineInterfaceAssociation::Switch (machine_interface.rs:498).
func associateInterfaceWithSwitch(ctx context.Context, q Querier, interfaceID string, switchID ID) error {
	const query = "UPDATE machine_interfaces SET switch_id=$1, association_type=$2::association_type where id=$3::uuid RETURNING id"
	var returned any
	if err := q.QueryRowContext(ctx, query, string(switchID), "Switch", interfaceID).Scan(&returned); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// rotationTypeNvos and rotationTypeBmc are CredentialRotationType::Nvos and
// ::Bmc, labels of the `credential_rotation_type` enum.
const (
	rotationTypeNvos = "nvos"
	rotationTypeBmc  = "bmc"
)

// currentTargetVersion is db::credential_rotation::current_target_version
// (credential_rotation.rs:649); found is false when no target row exists.
func currentTargetVersion(ctx context.Context, q Querier, credentialType string) (version int32, found bool, err error) {
	const query = "SELECT target_version FROM sitewide_credential_rotation " +
		"WHERE credential_type = $1"
	err = q.QueryRowContext(ctx, query, credentialType).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, queryErr(query, err)
	}
	return version, true, nil
}

// deviceRotationOperationState is
// credential_rotation::DeviceRotationOperationState.
type deviceRotationOperationState struct {
	CurrentVersion          *int32
	RotatingToVersion       *int32
	RotateJobID             *string
	RotateAttempts          int32
	RotateLastErrorRedacted *string
}

// findDeviceRotationOperationState is
// db::credential_rotation::device_rotation_operation_state
// (credential_rotation.rs:1032). nil is no row.
func findDeviceRotationOperationState(ctx context.Context, q Querier, credentialType string, deviceMac nettype.MAC) (*deviceRotationOperationState, error) {
	const query = "SELECT current_version, " +
		"rotating_to_version, " +
		"rotate_job_id, " +
		"rotate_attempts, " +
		"rotate_last_attempt_at, " +
		"rotate_last_error_redacted " +
		"FROM device_credential_rotation " +
		"WHERE credential_type = $1 AND device_mac = $2"
	var (
		current, rotating sql.NullInt32
		jobID, lastError  sql.NullString
		lastAttempt       sql.NullTime
		state             deviceRotationOperationState
	)
	err := q.QueryRowContext(ctx, query, credentialType, deviceMac.HW()).Scan(
		&current, &rotating, &jobID, &state.RotateAttempts, &lastAttempt, &lastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, queryErr(query, err)
	}
	if current.Valid {
		state.CurrentVersion = &current.Int32
	}
	if rotating.Valid {
		state.RotatingToVersion = &rotating.Int32
	}
	if jobID.Valid {
		state.RotateJobID = &jobID.String
	}
	if lastError.Valid {
		state.RotateLastErrorRedacted = &lastError.String
	}
	return &state, nil
}

// invalidArgument is DatabaseError::InvalidArgument.
type invalidArgument string

func (e invalidArgument) Error() string { return "Invalid argument: " + string(e) }

// recordDeviceRotationStarted is
// db::credential_rotation::record_device_rotation_started
// (credential_rotation.rs:374). applied false is RotationStartNotEligible.
func recordDeviceRotationStarted(ctx context.Context, q Querier, deviceMac nettype.MAC, credentialType string, rotatingToVersion int32) (attempt int32, applied bool, err error) {
	if rotatingToVersion < 0 {
		return 0, false, invalidArgument(fmt.Sprintf("rotating_to_version must be non-negative, got %d", rotatingToVersion))
	}
	const query = "WITH target AS ( " +
		"SELECT target_version " +
		"FROM sitewide_credential_rotation " +
		"WHERE credential_type = $2 " +
		"FOR UPDATE " +
		") " +
		"INSERT INTO device_credential_rotation " +
		"(device_mac, credential_type, rotating_to_version, " +
		"rotate_attempts, rotate_last_attempt_at) " +
		"SELECT $1, $2, $3, 1, now() " +
		"FROM target " +
		"WHERE target_version = $3 " +
		"ON CONFLICT (device_mac, credential_type) DO UPDATE SET " +
		"rotating_to_version = EXCLUDED.rotating_to_version, " +
		"rotate_job_id = NULL, " +
		"rotate_attempts = device_credential_rotation.rotate_attempts + 1, " +
		"rotate_last_attempt_at = now(), " +
		"rotate_last_error_redacted = NULL, " +
		"rotate_quarantined_until = NULL " +
		"WHERE (device_credential_rotation.rotating_to_version IS NULL " +
		"AND device_credential_rotation.rotate_last_error_redacted IS NULL " +
		"OR device_credential_rotation.rotating_to_version " +
		"< EXCLUDED.rotating_to_version " +
		"AND device_credential_rotation.rotate_last_error_redacted IS NOT NULL " +
		"AND device_credential_rotation.rotate_job_id IS NULL) " +
		"AND (device_credential_rotation.current_version IS NULL " +
		"OR device_credential_rotation.current_version " +
		"< EXCLUDED.rotating_to_version) " +
		"AND (device_credential_rotation.rotate_quarantined_until IS NULL " +
		"OR device_credential_rotation.rotate_quarantined_until <= now()) " +
		"RETURNING rotate_attempts"
	err = q.QueryRowContext(ctx, query, deviceMac.HW(), credentialType, rotatingToVersion).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, queryErr(query, err)
	}
	return attempt, true, nil
}

func affected(ctx context.Context, q Querier, query string, args ...any) (bool, error) {
	result, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return false, queryErr(query, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, queryErr(query, err)
	}
	return n > 0, nil
}

// recordDeviceRotationSubmitted is
// db::credential_rotation::record_device_rotation_submitted
// (credential_rotation.rs:443). applied false is RotationAttemptNotEligible.
func recordDeviceRotationSubmitted(ctx context.Context, q Querier, deviceMac nettype.MAC, credentialType string, rotatingToVersion, expectedAttempt int32, jobID string) (bool, error) {
	if jobID == "" {
		return false, invalidArgument("rotation job ID must not be empty")
	}
	const query = "UPDATE device_credential_rotation " +
		"SET rotate_job_id = $5 " +
		"WHERE device_mac = $1 AND credential_type = $2 " +
		"AND rotating_to_version = $3 " +
		"AND rotate_attempts = $4 " +
		"AND (rotate_job_id IS NULL OR rotate_job_id = $5) " +
		"AND rotate_last_error_redacted IS NULL"
	return affected(ctx, q, query, deviceMac.HW(), credentialType, rotatingToVersion, expectedAttempt, jobID)
}

// recordDeviceRotationRetryStarted is
// db::credential_rotation::record_device_rotation_retry_started
// (credential_rotation.rs:489). applied false is RotationAttemptNotEligible.
func recordDeviceRotationRetryStarted(ctx context.Context, q Querier, deviceMac nettype.MAC, credentialType string, rotatingToVersion, expectedAttempt int32, expectedJobID *string) (attempt int32, applied bool, err error) {
	const query = "UPDATE device_credential_rotation " +
		"SET rotate_job_id = NULL, " +
		"rotate_attempts = rotate_attempts + 1, " +
		"rotate_last_attempt_at = now(), " +
		"rotate_last_error_redacted = NULL, " +
		"rotate_quarantined_until = NULL " +
		"WHERE device_mac = $1 AND credential_type = $2 " +
		"AND rotating_to_version = $3 " +
		"AND rotate_attempts = $4 " +
		"AND rotate_job_id IS NOT DISTINCT FROM $5 " +
		"AND rotate_last_error_redacted IS NULL " +
		"AND (rotate_quarantined_until IS NULL " +
		"OR rotate_quarantined_until <= now()) " +
		"RETURNING rotate_attempts"
	err = q.QueryRowContext(ctx, query, deviceMac.HW(), credentialType, rotatingToVersion, expectedAttempt, expectedJobID).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, queryErr(query, err)
	}
	return attempt, true, nil
}

// recordDeviceRotationFailed is
// db::credential_rotation::record_device_rotation_failed
// (credential_rotation.rs:535). applied false is RotationAttemptNotEligible.
func recordDeviceRotationFailed(ctx context.Context, q Querier, deviceMac nettype.MAC, credentialType string, rotatingToVersion, expectedAttempt int32, errorRedacted string) (bool, error) {
	const query = "UPDATE device_credential_rotation " +
		"SET rotate_last_error_redacted = $5 " +
		"WHERE device_mac = $1 AND credential_type = $2 " +
		"AND rotating_to_version = $3 " +
		"AND rotate_attempts = $4 " +
		"AND rotate_job_id IS NULL " +
		"AND rotate_last_error_redacted IS NULL"
	return affected(ctx, q, query, deviceMac.HW(), credentialType, rotatingToVersion, expectedAttempt, errorRedacted)
}

// recordDeviceRotationSucceeded is
// db::credential_rotation::record_device_rotation_succeeded
// (credential_rotation.rs:575). applied false is RotationAttemptNotEligible.
func recordDeviceRotationSucceeded(ctx context.Context, q Querier, deviceMac nettype.MAC, credentialType string, rotatingToVersion, expectedAttempt int32, expectedJobID string) (bool, error) {
	if expectedJobID == "" {
		return false, invalidArgument("rotation job ID must not be empty")
	}
	const query = "UPDATE device_credential_rotation " +
		"SET current_version = rotating_to_version, " +
		"rotating_to_version = NULL, " +
		"rotate_job_id = NULL, " +
		"rotate_last_error_redacted = NULL, " +
		"rotate_quarantined_until = NULL " +
		"WHERE device_mac = $1 AND credential_type = $2 " +
		"AND rotating_to_version = $3 " +
		"AND rotate_attempts = $4 " +
		"AND rotate_job_id = $5 " +
		"AND rotate_last_error_redacted IS NULL"
	return affected(ctx, q, query, deviceMac.HW(), credentialType, rotatingToVersion, expectedAttempt, expectedJobID)
}
