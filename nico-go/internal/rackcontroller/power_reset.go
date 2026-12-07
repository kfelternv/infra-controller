package rackcontroller

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file ports PowerSequence(PowerReset) of maintenance.rs: the rack asks
// each selected compute host for a Reboot through its
// machine_maintenance_requested column and waits until the machine
// controller has done it and Scout has reported the reboot.

// isAutomaticIngestion is is_automatic_ingestion (maintenance.rs:764).
func isAutomaticIngestion(rack *Rack) bool {
	return rack.Config.IngestionInProgress && rack.Config.MaintenanceRequested == nil
}

// sqlGetPowerOptionsByIDs is the query of db::power_options::get_by_ids
// (power_options.rs:89) with PowerOptions::db_table_columns.
const sqlGetPowerOptionsByIDs = "SELECT host_id, last_fetched_updated_at, last_fetched_next_try_at, last_fetched_power_state, last_fetched_off_counter, desired_power_state_version, desired_power_state, wait_until_time_before_performing_next_power_action, tried_triggering_on_at, tried_triggering_on_counter FROM power_options WHERE host_id = ANY($1)"

// desiredOffMachineIDs is desired_off_machine_ids (maintenance.rs:578): the
// machines among machineIDs whose desired power state is Off, sorted.
//
// Core decodes each row into PowerOptions; only host_id and
// desired_power_state are read here.
func desiredOffMachineIDs(ctx context.Context, q Querier, machineIDs []machinemodel.HostMachineID) ([]machinemodel.HostMachineID, error) {
	if len(machineIDs) == 0 {
		return nil, nil
	}
	ids := make([]string, len(machineIDs))
	for i, id := range machineIDs {
		ids[i] = id.String()
	}
	rows, err := q.QueryContext(ctx, sqlGetPowerOptionsByIDs, ids)
	if err != nil {
		return nil, dbErr(queryErr(sqlGetPowerOptionsByIDs, err))
	}
	defer rows.Close()
	var out []machinemodel.HostMachineID
	for rows.Next() {
		var (
			hostID, desired                    string
			updatedAt, nextTryAt, lastFetched  any
			offCounter, version, waitUntil     any
			triedTriggeringOnAt, triedCounters any
		)
		if err := rows.Scan(&hostID, &updatedAt, &nextTryAt, &lastFetched, &offCounter, &version,
			&desired, &waitUntil, &triedTriggeringOnAt, &triedCounters); err != nil {
			return nil, dbErr(queryErr(sqlGetPowerOptionsByIDs, err))
		}
		state, err := machinemodel.HostPowerStateFromDB(desired)
		if err != nil {
			return nil, dbErr(queryErr(sqlGetPowerOptionsByIDs, columnDecode("desired_power_state", err)))
		}
		if state != machinemodel.HostPowerStateOff {
			continue
		}
		id, err := machinemodel.ParseHostMachineID(hostID)
		if err != nil {
			return nil, dbErr(queryErr(sqlGetPowerOptionsByIDs, columnDecode("host_id", err)))
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(queryErr(sqlGetPowerOptionsByIDs, err))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Compare(out[j]) < 0 })
	return out, nil
}

// formatMachineIDs is format_machine_ids (maintenance.rs:596).
func formatMachineIDs(machineIDs []machinemodel.HostMachineID) string {
	parts := make([]string, len(machineIDs))
	for i, id := range machineIDs {
		parts[i] = id.String()
	}
	return strings.Join(parts, ", ")
}

func containsHostMachineID(ids []machinemodel.HostMachineID, id machinemodel.MachineID) bool {
	for _, x := range ids {
		if x.MachineID == id {
			return true
		}
	}
	return false
}

const (
	// db::machine::try_set_machine_maintenance_requested (machine.rs:4081)
	sqlLockMachineControllerState        = "SELECT controller_state FROM machines WHERE id = $1 FOR UPDATE"
	sqlTrySetMachineMaintenanceRequested = `UPDATE machines SET machine_maintenance_requested = $1
        WHERE id = $2 AND machine_maintenance_requested IS NULL
          AND NOT EXISTS (SELECT 1 FROM instances WHERE machine_id = $2)
        RETURNING id`

	// cm_action::create (cm_action.rs:131) for Target::Machine.
	sqlCreateMachineAction = "INSERT INTO cm_actions (id, machine_id, request_key, metadata) VALUES ($1, $2, $3, $4)"
)

// reconcileMachineActions is cm_action::reconcile (cm_action.rs:169) for
// Target::Machine.
func reconcileMachineActions(ctx context.Context, q Querier, machineID string) error {
	const (
		table    = "machines"
		column   = "machine_id"
		pending  = "machine_maintenance_requested"
		admitted = "controller_state->'request'->>'action_id'"
	)
	live := "EXISTS (SELECT 1 FROM " + table + " WHERE id = $1 AND (" + pending + "->>'requested_at' = a.request_key OR " + admitted + " = a.id::text OR controller_state->'request'->>'requested_at' = a.request_key))"
	retire := "UPDATE cm_actions a SET completed_at = statement_timestamp() WHERE " + column + " = $1 AND completed_at IS NULL AND NOT (" + live + ")"
	if _, err := q.ExecContext(ctx, retire, machineID); err != nil {
		return queryErr(retire, err)
	}
	trim := "DELETE FROM cm_actions a WHERE " + column + " = $1 AND completed_at IS NOT NULL AND NOT (" + live + ") AND id NOT IN (SELECT id FROM cm_actions WHERE " + column + " = $1 AND completed_at IS NOT NULL ORDER BY completed_at DESC, created_at DESC, id DESC LIMIT 20)"
	if _, err := q.ExecContext(ctx, trim, machineID); err != nil {
		return queryErr(trim, err)
	}
	return nil
}

// trySetMachineMaintenanceRequested is
// db::machine::try_set_machine_maintenance_requested (machine.rs:4081): claim
// maintenance on an unallocated machine. The machine row lock serializes
// with instance allocation; eligibility is rechecked under it. false means
// the machine is missing or not eligible; an existing request is not
// replaced.
//
// The trace id stored with the action is Core's
// `correlation::current_id().unwrap_or_else(TraceId::generate)`; there is no
// tracing span here, so it is always generated.
func trySetMachineMaintenanceRequested(ctx context.Context, tx *sql.Tx, machineID machinemodel.MachineID, initiator string, operation machinemodel.MachineMaintenanceOperation) (bool, error) {
	var rawState []byte
	switch err := tx.QueryRowContext(ctx, sqlLockMachineControllerState, machineID.String()).Scan(&rawState); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, queryErr(sqlLockMachineControllerState, err)
	}
	state, err := machinemodel.DecodeManagedHostState(rawState)
	if err != nil {
		return false, queryErr(sqlLockMachineControllerState, err)
	}
	if !machinemodel.AcceptsMaintenanceRequest(state) {
		return false, nil
	}

	request := machinemodel.MachineMaintenanceRequest{
		RequestedAt: time.Now().UTC(),
		Initiator:   initiator,
		Operation:   operation,
	}
	requestJSON, err := machinemodel.Marshal(request)
	if err != nil {
		return false, err
	}
	var claimedID string
	switch err := tx.QueryRowContext(ctx, sqlTrySetMachineMaintenanceRequested, string(requestJSON), machineID.String()).Scan(&claimedID); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, queryErr("try_set_machine_maintenance_requested", err)
	}

	// The request key is the exact JSON timestamp of the request.
	requestedAt := machinemodel.FormatTime(request.RequestedAt)
	var trace [16]byte
	_, _ = rand.Read(trace[:])
	metadata := `{"trace_id":"` + hex.EncodeToString(trace[:]) + `"}`
	if _, err := tx.ExecContext(ctx, sqlCreateMachineAction, newUUIDv4(), machineID.String(), requestedAt, metadata); err != nil {
		return false, queryErr(sqlCreateMachineAction, err)
	}
	if err := reconcileMachineActions(ctx, tx, machineID.String()); err != nil {
		return false, err
	}
	slog.Info("Queueing machine maintenance request",
		"machine_id", machineID, "initiator", initiator, "previous_state", state)
	return true, nil
}

// requestComputeHostRestarts is request_compute_host_restarts
// (maintenance.rs:110): ask the rack's compute hosts for a Reboot and record
// which ones were asked.
func requestComputeHostRestarts(ctx context.Context, rack *Rack, hctx *HandlerContext) (Outcome, error) {
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	machines, err := getMachinesFromRack(ctx, tx, rack)
	if err != nil {
		_ = tx.Rollback()
		return Outcome{}, err
	}
	automatic := isAutomaticIngestion(rack)
	if automatic {
		if rack.FirmwareUpgradeJob != nil {
			_ = tx.Rollback()
			return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::submitted_firmware_machine_ids (request_compute_host_restarts during automatic ingestion with a firmware_upgrade_job: resolving the job's machines is not ported)")
		}
		kept := machines[:0]
		for _, machine := range machines {
			_, ready := machine.State.Value.(machinemodel.ManagedHostStateReady)
			if ready && machine.Row.HostReprovisioningRequested == nil && machine.MachineMaintenanceRequested == nil {
				kept = append(kept, machine)
			}
		}
		machines = kept
	}
	// Match allocation's lock order when claiming multiple hosts.
	sort.SliceStable(machines, func(i, j int) bool { return machines[i].ID.Compare(machines[j].ID) < 0 })

	machineIDs := make([]machinemodel.HostMachineID, len(machines))
	for i, machine := range machines {
		machineIDs[i] = machinemodel.HostMachineID{MachineID: machine.ID}
	}
	desiredOffIDs, err := desiredOffMachineIDs(ctx, tx, machineIDs)
	if err != nil {
		_ = tx.Rollback()
		return Outcome{}, err
	}
	if automatic {
		kept := machines[:0]
		for _, machine := range machines {
			if !containsHostMachineID(desiredOffIDs, machine.ID) {
				kept = append(kept, machine)
			}
		}
		machines = kept
	}
	if !automatic && len(desiredOffIDs) > 0 {
		if err := tx.Rollback(); err != nil {
			return Outcome{}, statecontroller.TransactionError(err)
		}
		return transitionToRackError(ctx, rack.ID, rack, fmt.Sprintf(
			"rack power sequence cannot target machines whose desired power state is Off: %s",
			formatMachineIDs(desiredOffIDs)), hctx)
	}

	var unavailable []string
	for _, machine := range machines {
		if !machinemodel.AcceptsMaintenanceRequest(machine.State.Value) || machine.MachineMaintenanceRequested != nil {
			unavailable = append(unavailable, machine.ID.String())
		}
	}
	if len(unavailable) > 0 {
		if err := tx.Rollback(); err != nil {
			return Outcome{}, statecontroller.TransactionError(err)
		}
		return statecontroller.Wait[State](fmt.Sprintf(
			"waiting to request compute host restarts; unavailable machines: %s", strings.Join(unavailable, ", "))), nil
	}

	initiator := rackMaintenanceInitiator(rack.ID)
	for _, machine := range machines {
		claimed, err := trySetMachineMaintenanceRequested(ctx, tx, machine.ID, initiator, machinemodel.MachineMaintenanceOperationReboot{})
		if err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		if !claimed {
			if err := tx.Rollback(); err != nil {
				return Outcome{}, statecontroller.TransactionError(err)
			}
			return statecontroller.Wait[State](fmt.Sprintf(
				"machine %s is no longer eligible for the rack restart request", machine.ID)), nil
		}
	}

	slog.Info("Requested compute host restarts for rack power sequence",
		"rack_id", rack.ID, "machine_count", len(machines))
	restartIDs := make([]machinemodel.HostMachineID, len(machines))
	for i, machine := range machines {
		restartIDs[i] = machinemodel.HostMachineID{MachineID: machine.ID}
	}

	return statecontroller.Transition(maintenance(MaintenanceState{
		Kind:              MaintenancePowerSequence,
		RackPower:         RackPowerPowerReset,
		RestartMachineIDs: &restartIDs,
	})).WithTxn(tx), nil
}

// waitForComputeHostRestarts is wait_for_compute_host_restarts
// (maintenance.rs:219): wait until every requested host's request is gone
// and Scout reported a reboot after the rack entered this state.
func waitForComputeHostRestarts(ctx context.Context, rack *Rack, requestedMachineIDs []machinemodel.HostMachineID, scope *MaintenanceScope, hctx *HandlerContext) (Outcome, error) {
	machines, err := getMachinesFromRack(ctx, hctx.Services.DB, rack)
	if err != nil {
		return Outcome{}, err
	}
	current := map[machinemodel.MachineID]struct{}{}
	for _, machine := range machines {
		current[machine.ID] = struct{}{}
	}
	requested := map[machinemodel.MachineID]struct{}{}
	for _, id := range requestedMachineIDs {
		requested[id.MachineID] = struct{}{}
	}
	if isAutomaticIngestion(rack) {
		// Deleted or detached targets no longer block this batch. The saved
		// ids and the state version stay as they are, so the remaining
		// targets keep the original reboot-completion boundary and new
		// arrivals cannot restart the batch.
		kept := machines[:0]
		for _, machine := range machines {
			if _, ok := requested[machine.ID]; ok {
				kept = append(kept, machine)
			}
		}
		machines = kept
	} else {
		same := len(current) == len(requested)
		for id := range current {
			if _, ok := requested[id]; !ok {
				same = false
				break
			}
		}
		if !same {
			slog.Info("Compute host membership changed while restarts were in progress; restarting the current set",
				"rack_id", rack.ID)
			return requestComputeHostRestarts(ctx, rack, hctx)
		}
	}

	initiator := rackMaintenanceInitiator(rack.ID)
	for _, machine := range machines {
		request := machine.MachineMaintenanceRequested
		if request == nil {
			continue
		}
		rebootOrReset := false
		switch request.Operation.(type) {
		case machinemodel.MachineMaintenanceOperationReboot, machinemodel.MachineMaintenanceOperationReset:
			rebootOrReset = true
		}
		if request.Initiator != initiator || !rebootOrReset {
			return transitionToRackError(ctx, rack.ID, rack, fmt.Sprintf(
				"compute host %s rack restart request was replaced by another maintenance request", machine.ID), hctx)
		}
	}

	enteredAt := rack.ControllerState.Version.Timestamp()
	var incomplete []string
	for _, machine := range machines {
		// A cleared request only means the power-control call succeeded;
		// Scout's RebootCompleted observation says the host came back.
		if machine.MachineMaintenanceRequested != nil ||
			machine.Row.LastRebootTime == nil || !machine.Row.LastRebootTime.After(enteredAt) {
			incomplete = append(incomplete, machine.ID.String())
		}
	}

	if len(incomplete) > 0 {
		return statecontroller.Wait[State](fmt.Sprintf(
			"waiting for compute host restarts to complete: %s", strings.Join(incomplete, ", "))), nil
	}

	next := nextStateAfterPower(scope)
	slog.Info("Compute host restarts completed, advancing rack maintenance",
		"rack_id", rack.ID, "machine_count", len(machines), "next_state", next.String())
	return statecontroller.Transition(maintenance(next)), nil
}
