package machinedb

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Reprovisioning, reset and decommission requests (machine.rs:2816-3200,
// 4179-4205). Core's text, byte for byte (TestSQLMatchesCore).
const (
	sqlUpdateSlotAndTray                  = "UPDATE machines SET slot_number = COALESCE($1, slot_number), tray_index = COALESCE($2, tray_index) WHERE id = $3"
	sqlTriggerDpuReprovisioningRequest    = "UPDATE machines SET reprovisioning_requested=$2 WHERE id=$1 RETURNING id"
	sqlUpdateDpuReprovisionStartTime      = "UPDATE machines\n                        SET reprovisioning_requested=\n                                    jsonb_set(reprovisioning_requested,\n                                                '{started_at}', $2, true)\n                       WHERE id=$1 RETURNING id"
	sqlUpdateHostReprovisionStartTime     = "UPDATE machines\n                        SET host_reprovisioning_requested=\n                                    jsonb_set(host_reprovisioning_requested,\n                                                '{started_at}', $2, true)\n                       WHERE id=$1 RETURNING id"
	sqlHostReprovisioningMachinesTail     = "\n                WHERE m.host_reprovisioning_requested IS NOT NULL"
	sqlUpdateFirmwareUpdateTimeWindow     = "UPDATE machines\n                        SET firmware_update_time_window_start = $2, firmware_update_time_window_end = $3, update_complete = false\n                       WHERE id = ANY($1) RETURNING id"
	sqlUpdateUpdateComplete               = "UPDATE machines\n                        SET update_complete = $2\n                       WHERE id=$1 RETURNING id"
	sqlApproveDpuReprovisionRequest       = "UPDATE machines\n                        SET reprovisioning_requested=\n                                    jsonb_set(reprovisioning_requested,\n                                                '{user_approval_received}', $2, true)\n                       WHERE id=$1 RETURNING id"
	sqlApproveHostReprovisionRequest      = "UPDATE machines\n                        SET host_reprovisioning_requested=\n                                    jsonb_set(host_reprovisioning_requested,\n                                                '{user_approval_received}', $2, true)\n                       WHERE id=$1 RETURNING id"
	sqlRestartDpuReprovisioning           = "UPDATE machines\n                                SET reprovisioning_requested=reprovisioning_requested || $1\n                        WHERE id=ANY($2) RETURNING id"
	sqlClearDpuReprovisioningRequest1     = "UPDATE machines SET reprovisioning_requested=NULL\n            WHERE id=$1 AND reprovisioning_requested->'started_at' = 'null'::jsonb RETURNING id"
	sqlClearDpuReprovisioningRequest2     = "UPDATE machines SET reprovisioning_requested=NULL\n            WHERE id=$1 RETURNING id"
	sqlRequestedForReprovisioningTail     = " WHERE m.reprovisioning_requested IS NOT NULL"
	sqlRequestedForHostReprovisioningTail = " WHERE m.host_reprovisioning_requested IS NOT NULL"
	sqlTriggerManagedHostResetRequest     = "UPDATE machines SET reset_requested=$2\n                     WHERE id=$1\n                       AND force_delete_requires_admin_ack IS NULL\n                       AND (reset_requested IS NULL\n                            OR reset_requested->'started_at' = 'null'::jsonb) RETURNING id"
	sqlUpdateManagedHostResetStartTime    = "UPDATE machines\n                        SET reset_requested=\n                                    jsonb_set(reset_requested, '{started_at}', $2, true)\n                       WHERE id=$1 AND reset_requested IS NOT NULL\n                         AND force_delete_requires_admin_ack IS NULL RETURNING id"
	sqlClearManagedHostResetRequest1      = "UPDATE machines SET reset_requested=NULL\n            WHERE id=$1 AND reset_requested->'started_at' = 'null'::jsonb RETURNING id"
	sqlClearManagedHostResetRequest2      = "UPDATE machines SET reset_requested=NULL WHERE id=$1 RETURNING id"
	sqlRequestedForResetTail              = " WHERE m.reset_requested IS NOT NULL\n                ORDER BY (m.reset_requested->>'requested_at')::timestamptz, m.id"
	sqlSetDecommissionRequested           = "UPDATE machines SET decommission_requested = TRUE WHERE id = $1 RETURNING id"
	sqlClearDecommissionRequested         = "UPDATE machines SET decommission_requested = FALSE WHERE id = $1 RETURNING id"
)

var (
	hostReprovisioningMachinesQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlHostReprovisioningMachinesTail
	})
	requestedForReprovisioningQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlRequestedForReprovisioningTail
	})
	requestedForHostReprovisioningQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlRequestedForHostReprovisioningTail
	})
	requestedForResetQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlRequestedForResetTail
	})
)

// timeJSON is sqlx::types::Json(DateTime<Utc>).
func timeJSON(t time.Time) string {
	b, _ := json.Marshal(machinemodel.FormatTime(t))
	return string(b)
}

func optionalInt32(v *int32) any {
	if v == nil {
		return nil
	}
	return *v
}

// UpdateSlotAndTray is machine::update_slot_and_tray (machine.rs:2816): nil
// keeps the stored value.
func UpdateSlotAndTray(ctx context.Context, q Querier, id machinemodel.MachineID, slotNumber, trayIndex *int32) error {
	if _, err := q.ExecContext(ctx, sqlUpdateSlotAndTray, optionalInt32(slotNumber), optionalInt32(trayIndex), id.String()); err != nil {
		return queryErr("update_slot_and_tray", err)
	}
	return nil
}

// TriggerDpuReprovisioningRequest is
// machine::trigger_dpu_reprovisioning_request (machine.rs:2837).
func TriggerDpuReprovisioningRequest(ctx context.Context, q Querier, id machinemodel.DpuMachineID, initiator string, updateFirmware bool) error {
	now := time.Now().UTC()
	request, err := jsonArg(machinemodel.ReprovisionRequest{
		RequestedAt:                   now,
		Initiator:                     initiator,
		UpdateFirmware:                updateFirmware,
		RestartReprovisionRequestedAt: now,
	})
	if err != nil {
		return err
	}
	return fetchOneID(ctx, q, sqlTriggerDpuReprovisioningRequest, id.String(), request)
}

// UpdateDpuReprovisionStartTime is machine::update_dpu_reprovision_start_time
// (machine.rs:2865).
func UpdateDpuReprovisionStartTime(ctx context.Context, q Querier, id machinemodel.DpuMachineID) error {
	return UpdateDpuReprovisionExplicitStartTime(ctx, q, id, time.Now().UTC())
}

// UpdateDpuReprovisionExplicitStartTime is
// machine::update_dpu_reprovision_explicit_start_time (machine.rs:2873).
func UpdateDpuReprovisionExplicitStartTime(ctx context.Context, q Querier, id machinemodel.DpuMachineID, at time.Time) error {
	return fetchOneID(ctx, q, sqlUpdateDpuReprovisionStartTime, id.String(), timeJSON(at))
}

// UpdateHostReprovisionStartTime is
// machine::update_host_reprovision_start_time (machine.rs:2894).
func UpdateHostReprovisionStartTime(ctx context.Context, q Querier, id machinemodel.HostMachineID) error {
	return UpdateHostReprovisionExplicitStartTime(ctx, q, id, time.Now().UTC())
}

// UpdateHostReprovisionExplicitStartTime is
// machine::update_host_reprovision_explicit_start_time (machine.rs:2901).
func UpdateHostReprovisionExplicitStartTime(ctx context.Context, q Querier, id machinemodel.HostMachineID, at time.Time) error {
	return fetchOneID(ctx, q, sqlUpdateHostReprovisionStartTime, id.String(), timeJSON(at))
}

// GetHostReprovisioningMachines is machine::get_host_reprovisioning_machines
// (machine.rs:2921).
func GetHostReprovisioningMachines(ctx context.Context, q Querier) ([]*machinemodel.Machine, error) {
	return queryHostMachines(ctx, q, hostReprovisioningMachinesQuery())
}

// queryHostMachines runs a snapshot query whose rows Core converts to
// HostMachine: a DPU row is an error.
func queryHostMachines(ctx context.Context, q Querier, query string) ([]*machinemodel.Machine, error) {
	machines, err := queryMachines(ctx, q, query)
	if err != nil {
		return nil, err
	}
	for _, m := range machines {
		if m.IsDpu() {
			return nil, queryErr(query, &machinemodel.InvalidMachineTypeError{Expected: "host", Actual: m.ID})
		}
	}
	return machines, nil
}

// UpdateFirmwareUpdateTimeWindowStartEnd is
// machine::update_firmware_update_time_window_start_end (machine.rs:2937).
// As in Core, updating no machine at all is a row-not-found error.
func UpdateFirmwareUpdateTimeWindowStartEnd(ctx context.Context, q Querier, ids []machinemodel.MachineID, start, end time.Time) error {
	return fetchOneID(ctx, q, sqlUpdateFirmwareUpdateTimeWindow, idStrings(ids), start, end)
}

// UpdateUpdateComplete is machine::update_update_complete (machine.rs:2957).
func UpdateUpdateComplete(ctx context.Context, q Querier, id machinemodel.HostMachineID, complete bool) error {
	return fetchOneID(ctx, q, sqlUpdateUpdateComplete, id.String(), complete)
}

// ApproveDpuReprovisionRequest is machine::approve_dpu_reprovision_request
// (machine.rs:2991).
func ApproveDpuReprovisionRequest(ctx context.Context, q Querier, id machinemodel.DpuMachineID) error {
	return fetchOneID(ctx, q, sqlApproveDpuReprovisionRequest, id.String(), "true")
}

// ApproveHostReprovisionRequest is machine::approve_host_reprovision_request
// (machine.rs:3010).
func ApproveHostReprovisionRequest(ctx context.Context, q Querier, id machinemodel.HostMachineID) error {
	return fetchOneID(ctx, q, sqlApproveHostReprovisionRequest, id.String(), "true")
}

// RestartDpuReprovisioning is machine::restart_dpu_reprovisioning
// (machine.rs:3030): merge update_firmware and a new
// restart_reprovision_requested_at into the DPUs' pending requests. As in
// Core, updating no machine at all is a row-not-found error.
func RestartDpuReprovisioning(ctx context.Context, q Querier, ids []machinemodel.DpuMachineID, updateFirmware bool) error {
	restart, err := json.Marshal(struct {
		UpdateFirmware                bool   `json:"update_firmware"`
		RestartReprovisionRequestedAt string `json:"restart_reprovision_requested_at"`
	}{updateFirmware, machinemodel.FormatTime(time.Now().UTC())})
	if err != nil {
		return err
	}
	return fetchOneID(ctx, q, sqlRestartDpuReprovisioning, string(restart), idStrings(ids))
}

// ClearDpuReprovisioningRequest is machine::clear_dpu_reprovisioning_request
// (machine.rs:3054). With validateStartedTime a request that has started is
// not cleared, which is a row-not-found error as in Core.
func ClearDpuReprovisioningRequest(ctx context.Context, q Querier, id machinemodel.DpuMachineID, validateStartedTime bool) error {
	if validateStartedTime {
		return fetchOneID(ctx, q, sqlClearDpuReprovisioningRequest1, id.String())
	}
	return fetchOneID(ctx, q, sqlClearDpuReprovisioningRequest2, id.String())
}

// ListMachinesRequestedForReprovisioning is
// machine::list_machines_requested_for_reprovisioning (machine.rs:3076).
func ListMachinesRequestedForReprovisioning(ctx context.Context, q Querier) ([]*machinemodel.Machine, error) {
	query := requestedForReprovisioningQuery()
	machines, err := queryMachines(ctx, q, query)
	if err != nil {
		return nil, err
	}
	for _, m := range machines {
		if !m.IsDpu() {
			return nil, queryErr(query, &machinemodel.InvalidMachineTypeError{Expected: "dpu", Actual: m.ID})
		}
	}
	return machines, nil
}

// ListMachinesRequestedForHostReprovisioning is
// machine::list_machines_requested_for_host_reprovisioning (machine.rs:3091).
func ListMachinesRequestedForHostReprovisioning(ctx context.Context, q Querier) ([]*machinemodel.Machine, error) {
	return queryHostMachines(ctx, q, requestedForHostReprovisioningQuery())
}

// TriggerManagedHostResetRequest is
// machine::trigger_managed_host_reset_request (machine.rs:3109): request a
// reset unless one has started or a force delete awaits admin ack.
func TriggerManagedHostResetRequest(ctx context.Context, q Querier, initiator string, id machinemodel.MachineID, ignoreCleanup bool) (requested bool, err error) {
	request, err := jsonArg(machinemodel.ResetRequest{RequestedAt: time.Now().UTC(), Initiator: initiator, IgnoreCleanup: ignoreCleanup})
	if err != nil {
		return false, err
	}
	return fetchOptionalID(ctx, q, sqlTriggerManagedHostResetRequest, id.String(), request)
}

// UpdateManagedHostResetStartTime is
// machine::update_managed_host_reset_start_time (machine.rs:3141). applied
// false is ControllerStateNotCurrent.
func UpdateManagedHostResetStartTime(ctx context.Context, q Querier, id machinemodel.MachineID) (applied bool, err error) {
	return fetchOptionalID(ctx, q, sqlUpdateManagedHostResetStartTime, id.String(), timeJSON(time.Now().UTC()))
}

// ClearManagedHostResetRequest is machine::clear_managed_host_reset_request
// (machine.rs:3164).
func ClearManagedHostResetRequest(ctx context.Context, q Querier, id machinemodel.MachineID, onlyIfNotStarted bool) (cleared bool, err error) {
	if onlyIfNotStarted {
		return fetchOptionalID(ctx, q, sqlClearManagedHostResetRequest1, id.String())
	}
	return fetchOptionalID(ctx, q, sqlClearManagedHostResetRequest2, id.String())
}

// ListMachinesRequestedForReset is machine::list_machines_requested_for_reset
// (machine.rs:3185): oldest request first.
func ListMachinesRequestedForReset(ctx context.Context, q Querier) ([]*machinemodel.Machine, error) {
	return queryHostMachines(ctx, q, requestedForResetQuery())
}

// SetDecommissionRequested is machine::set_decommission_requested
// (machine.rs:4179).
func SetDecommissionRequested(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlSetDecommissionRequested, id.String())
}

// ClearDecommissionRequested is machine::clear_decommission_requested
// (machine.rs:4192).
func ClearDecommissionRequested(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlClearDecommissionRequested, id.String())
}
