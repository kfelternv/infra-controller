package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The queries of the DPF path (crates/machine-controller/src/dpf.rs,
// dpf/deployment.rs, handler/dpf.rs, dpu_service_sync.rs).

// --- machine_pending_action.rs ---------------------------------------------------

// MachinePendingActionActorAutomatic is MachinePendingActionActor::Automatic
// as the machine_pending_action_actor Postgres enum spells it.
const MachinePendingActionActorAutomatic = "automatic"

// sqlDpfPendingActionRequest is machine_pending_action::request (:40). The
// RETURNING list is MachinePendingAction::db_table_columns().
const sqlDpfPendingActionRequest = `INSERT INTO machine_pending_actions (
            machine_id,
            kind
        ) VALUES ($1, $2)
        ON CONFLICT (machine_id, kind) WHERE completed_at IS NULL DO UPDATE SET
            kind = EXCLUDED.kind
        RETURNING machine_id, kind, requested_at, completed_at, completed_by`

// DpfRequestMachinePendingAction is machine_pending_action::request (:40):
// it records that the host owes kind and returns when that was first
// requested.
func DpfRequestMachinePendingAction(ctx context.Context, q Querier, hostID machinemodel.MachineID, kind string) (requestedAt time.Time, err error) {
	var (
		machineID, storedKind string
		completedAt           sql.NullTime
		completedBy           sql.NullString
	)
	if err := q.QueryRowContext(ctx, sqlDpfPendingActionRequest, hostID.String(), kind).
		Scan(&machineID, &storedKind, &requestedAt, &completedAt, &completedBy); err != nil {
		return time.Time{}, queryErr(sqlDpfPendingActionRequest, err)
	}
	return requestedAt, nil
}

// sqlDpfPendingActionComplete is machine_pending_action::complete (:94).
const sqlDpfPendingActionComplete = `UPDATE machine_pending_actions
        SET completed_at = statement_timestamp(), completed_by = $3
        WHERE machine_id = $1 AND kind = $2 AND completed_at IS NULL`

// DpfCompleteMachinePendingAction is machine_pending_action::complete (:94):
// whether an outstanding action was completed.
func DpfCompleteMachinePendingAction(ctx context.Context, q Querier, machineID machinemodel.MachineID, kind, actor string) (bool, error) {
	result, err := q.ExecContext(ctx, sqlDpfPendingActionComplete, machineID.String(), kind, actor)
	if err != nil {
		return false, queryErr(sqlDpfPendingActionComplete, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, queryErr(sqlDpfPendingActionComplete, err)
	}
	return n > 0, nil
}

// --- machine_topology.rs ---------------------------------------------------------

// sqlDpfFindMachineIDByBmcMac is machine_topology::find_machine_id_by_bmc_mac
// (:295).
const sqlDpfFindMachineIDByBmcMac = `
        SELECT machine_id
        FROM machine_interfaces
        WHERE interface_type = 'Bmc'
            AND machine_id IS NOT NULL
            AND mac_address = $1::macaddr
    `

// DpfFindHostMachineIDByBmcMac is
// machine_topology::find_machine_id_by_bmc_mac::<HostMachineId> (:295). nil
// means no machine has that BMC MAC. A machine that is not a host is an
// error, as the HostMachineId conversion is in Core.
func DpfFindHostMachineIDByBmcMac(ctx context.Context, q Querier, mac nettype.MAC) (*machinemodel.HostMachineID, error) {
	var raw string
	switch err := q.QueryRowContext(ctx, sqlDpfFindMachineIDByBmcMac, mac.String()).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlDpfFindMachineIDByBmcMac, err)
	}
	id, err := machinemodel.ParseMachineID(raw)
	if err != nil {
		return nil, queryErr(sqlDpfFindMachineIDByBmcMac, err)
	}
	host, err := id.AsHost()
	if err != nil {
		return nil, err
	}
	return &host, nil
}

// --- expected_machine.rs ---------------------------------------------------------

// DpfExpectedMachine is the part of ExpectedMachine the DPF path reads.
type DpfExpectedMachine struct {
	// NicTypes is the nic_type of every declared host interface
	// (ExpectedMachineData.interfaces), in order; nil for an interface
	// without one.
	NicTypes []*string
	// ServerName is ExpectedMachineData.server_name.
	ServerName *string
}

// DpfExpectedMachineByBmcMac is expected_machine::find_by_bmc_mac_address
// (expected_machine.rs:53) reduced to the fields the DPF path reads. nil
// means there is no declaration for that BMC MAC.
//
// Core decodes the whole row; this reads host_nics and server_name only, so
// a row Core could not decode for another column is not rejected here.
func DpfExpectedMachineByBmcMac(ctx context.Context, q Querier, bmcMac machinemodel.MAC) (*DpfExpectedMachine, error) {
	dest := make([]any, 21)
	raw := make([]any, 21)
	for i := range dest {
		dest[i] = &raw[i]
	}
	var (
		hostNics   []byte
		serverName sql.NullString
	)
	dest[10] = &hostNics
	dest[19] = &serverName
	switch err := q.QueryRowContext(ctx, sqlExpectedMachineByBmcMac, nettype.MAC(bmcMac).HW()).Scan(dest...); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlExpectedMachineByBmcMac, err)
	}
	var nics []struct {
		NicType *string `json:"nic_type"`
	}
	if len(hostNics) != 0 {
		if err := json.Unmarshal(hostNics, &nics); err != nil {
			return nil, queryErr(sqlExpectedMachineByBmcMac, err)
		}
	}
	out := &DpfExpectedMachine{}
	for _, nic := range nics {
		out.NicTypes = append(out.NicTypes, nic.NicType)
	}
	if serverName.Valid {
		out.ServerName = &serverName.String
	}
	return out, nil
}

// --- dpf/deployment.rs: DeploymentReadConnection ---------------------------------

// sqlDpfDeploymentReadTimeout is the statement of
// DeploymentReadConnection::begin_with_timeout (dpf/deployment.rs:65).
const sqlDpfDeploymentReadTimeout = "SELECT set_config('statement_timeout', " +
	"LEAST(NULLIF((EXTRACT(EPOCH FROM pg_catalog.current_setting('statement_timeout')::interval) " +
	"* 1000)::bigint, 0), $1::text::bigint)::text, true)"

// DpfSetDeploymentReadTimeout is the transaction-local statement cap of
// DeploymentReadConnection::begin_with_timeout (dpf/deployment.rs:65): at
// most statementTimeout, keeping a shorter operator limit.
func DpfSetDeploymentReadTimeout(ctx context.Context, tx *sql.Tx, statementTimeout time.Duration) error {
	var applied sql.NullString
	if err := tx.QueryRowContext(ctx, sqlDpfDeploymentReadTimeout,
		strconv.FormatInt(statementTimeout.Milliseconds(), 10)).Scan(&applied); err != nil {
		return queryErr(sqlDpfDeploymentReadTimeout, err)
	}
	return nil
}

// --- rack.rs ---------------------------------------------------------------------

// sqlDpfFindRackByID is rack::find_by (rack.rs:50) with
// ObjectColumnFilter::One(IdColumn, rack_id).
const sqlDpfFindRackByID = `SELECT id, rack_profile_id, rack_group_id, config, controller_state,
                controller_state_version, controller_state_outcome, health_reports,
                firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                name, description, labels, version FROM racks WHERE id=$1`

// DpfRackProfileID runs rack::find_by for one rack and returns its
// rack_profile_id. found is false when there is no such rack.
//
// Core decodes the whole Rack row; this reads rack_profile_id only.
func DpfRackProfileID(ctx context.Context, q Querier, rackID string) (profileID *string, found bool, err error) {
	rows, err := q.QueryContext(ctx, sqlDpfFindRackByID, rackID)
	if err != nil {
		return nil, false, queryErr(sqlDpfFindRackByID, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, false, queryErr(sqlDpfFindRackByID, err)
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, false, queryErr(sqlDpfFindRackByID, err)
		}
		return nil, false, nil
	}
	var profile sql.NullString
	dest := make([]any, len(columns))
	raw := make([]any, len(columns))
	for i := range dest {
		dest[i] = &raw[i]
	}
	dest[1] = &profile
	if err := rows.Scan(dest...); err != nil {
		return nil, false, queryErr(sqlDpfFindRackByID, err)
	}
	if profile.Valid {
		return &profile.String, true, nil
	}
	return nil, true, nil
}

// --- dpf_bmc_rotation.rs, credential_rotation.rs ---------------------------------

// sqlDpfBmcRotationGet is dpf_bmc_rotation::get (:31).
const sqlDpfBmcRotationGet = "SELECT device_mac, operation_id, host_machine_id, host_dpf_id, previous_version, " +
	"target_version, patch_pending, detached " +
	"FROM dpf_bmc_rotation_recovery WHERE device_mac = $1"

// DpfBmcRotationRecoveryExists is `dpf_bmc_rotation::get(..).is_some()`
// (:31): whether a DPF BMC rotation recovery row exists for the device.
func DpfBmcRotationRecoveryExists(ctx context.Context, q Querier, deviceMac nettype.MAC) (bool, error) {
	rows, err := q.QueryContext(ctx, sqlDpfBmcRotationGet, deviceMac.HW())
	if err != nil {
		return false, queryErr(sqlDpfBmcRotationGet, err)
	}
	defer rows.Close()
	exists := rows.Next()
	if err := rows.Err(); err != nil {
		return false, queryErr(sqlDpfBmcRotationGet, err)
	}
	return exists, nil
}

// sqlDpfDeviceRotationOperationState is
// credential_rotation::device_rotation_operation_state (:1032).
const sqlDpfDeviceRotationOperationState = "SELECT current_version, " +
	"rotating_to_version, " +
	"rotate_job_id, " +
	"rotate_attempts, " +
	"rotate_last_attempt_at, " +
	"rotate_last_error_redacted " +
	"FROM device_credential_rotation " +
	"WHERE credential_type = $1 AND device_mac = $2"

// DpfDeviceRotationOperationState is the part of
// DeviceRotationOperationState the DPF registration reads.
type DpfDeviceRotationOperationState struct {
	CurrentVersion    *int32
	RotatingToVersion *int32
}

// DpfGetDeviceRotationOperationState is
// credential_rotation::device_rotation_operation_state (:1032). nil means
// the device has no rotation row.
func DpfGetDeviceRotationOperationState(ctx context.Context, q Querier, credentialType CredentialRotationType, deviceMac nettype.MAC) (*DpfDeviceRotationOperationState, error) {
	var (
		current, rotating sql.NullInt32
		jobID, lastErr    sql.NullString
		attempts          sql.NullInt32
		lastAttempt       sql.NullTime
	)
	switch err := q.QueryRowContext(ctx, sqlDpfDeviceRotationOperationState, string(credentialType), deviceMac.HW()).
		Scan(&current, &rotating, &jobID, &attempts, &lastAttempt, &lastErr); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlDpfDeviceRotationOperationState, err)
	}
	state := &DpfDeviceRotationOperationState{}
	if current.Valid {
		state.CurrentVersion = &current.Int32
	}
	if rotating.Valid {
		state.RotatingToVersion = &rotating.Int32
	}
	return state, nil
}

// --- instance.rs -----------------------------------------------------------------

// sqlDpfInstanceIDByMachineID is instance::find_id_by_machine_id (:558).
const sqlDpfInstanceIDByMachineID = "SELECT id from instances WHERE machine_id = $1"

// DpfInstanceIDByMachineID is instance::find_id_by_machine_id (:558): the
// id of the instance on the machine, or nil.
func DpfInstanceIDByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID) (*string, error) {
	var id string
	switch err := q.QueryRowContext(ctx, sqlDpfInstanceIDByMachineID, machineID.String()).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlDpfInstanceIDByMachineID, err)
	}
	return &id, nil
}
