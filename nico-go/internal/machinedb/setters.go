package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// The setters below that Core runs with fetch_one fail with a QueryError
// wrapping sql.ErrNoRows (IsNotFound) when the machine does not exist.

// UpdateRebootTime is machine::update_reboot_time (machine.rs:967).
func UpdateRebootTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlUpdateRebootTime, id.String())
}

// UpdateRebootRequestedExplicitTime is
// machine::update_reboot_requested_explicit_time (machine.rs:983): record a
// request with zero verification attempts; a Reboot also starts unverified.
func UpdateRebootRequestedExplicitTime(ctx context.Context, q Querier, id machinemodel.MachineID, mode machinemodel.MachineLastRebootRequestedMode, at time.Time) error {
	request := machinemodel.MachineLastRebootRequested{Time: at, Mode: mode, VerificationAttempts: new(int32)}
	if mode == machinemodel.MachineLastRebootRequestedModeReboot {
		request.RestartVerified = new(bool)
	}
	return RecordRebootRequest(ctx, q, id, request)
}

// RecordRebootRequest is machine::record_reboot_request (machine.rs:1006).
func RecordRebootRequest(ctx context.Context, q Querier, id machinemodel.MachineID, request machinemodel.MachineLastRebootRequested) error {
	requestJSON, err := jsonArg(request)
	if err != nil {
		return err
	}
	return fetchOneID(ctx, q, sqlRecordRebootRequest, requestJSON, id.String())
}

// UpdateRebootRequestedTime is machine::update_reboot_requested_time
// (machine.rs:1021).
func UpdateRebootRequestedTime(ctx context.Context, q Querier, id machinemodel.MachineID, mode machinemodel.MachineLastRebootRequestedMode) error {
	return UpdateRebootRequestedExplicitTime(ctx, q, id, mode, time.Now().UTC())
}

// UpdateRestartVerificationStatus is
// machine::update_restart_verification_status (machine.rs:1039): set
// restart_verified and verification_attempts on the stored reboot request,
// if it still is currentReboot. q must be inside a transaction; the row is
// locked FOR NO KEY UPDATE. applied false is RebootVerificationNotCurrent.
func UpdateRestartVerificationStatus(ctx context.Context, q Querier, id machinemodel.MachineID, currentReboot machinemodel.MachineLastRebootRequested, verified *bool, attempts int32) (applied bool, err error) {
	var stored []byte
	switch err := q.QueryRowContext(ctx, sqlSelectLastRebootRequested, id.String()).Scan(&stored); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, queryErr(sqlSelectLastRebootRequested, err)
	}
	if stored == nil {
		return false, nil
	}
	var storedReboot machinemodel.MachineLastRebootRequested
	if err := machinemodel.Unmarshal(stored, &storedReboot); err != nil {
		return false, queryErr(sqlSelectLastRebootRequested, err)
	}
	// Typed comparison: legacy JSON can spell UTC as `+00:00` and omit
	// optional fields.
	if !machinemodel.Equal(storedReboot, currentReboot) {
		return false, nil
	}
	var verifiedArg any
	if verified != nil {
		verifiedArg = *verified
	}
	if err := fetchOneID(ctx, q, sqlUpdateRestartVerification, verifiedArg, attempts, id.String()); err != nil {
		return false, err
	}
	return true, nil
}

// UpdateCleanupTime is machine::update_cleanup_time (machine.rs:1081).
func UpdateCleanupTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlUpdateCleanupTime, id.String())
}

// SetCleanupTime is machine::set_cleanup_time (machine.rs:1097).
func SetCleanupTime(ctx context.Context, q Querier, id machinemodel.MachineID, cleanupTime time.Time) error {
	return fetchOneID(ctx, q, sqlSetCleanupTime, cleanupTime, id.String())
}

// ClearCleanupTime is machine::clear_cleanup_time (machine.rs:1113).
func ClearCleanupTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlClearCleanupTime, id.String())
}

// UpdateBiosPasswordSetTime is machine::update_bios_password_set_time
// (machine.rs:1127).
func UpdateBiosPasswordSetTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlUpdateBiosPasswordSetTime, id.String())
}

// ClearBiosPasswordSetTime is machine::clear_bios_password_set_time
// (machine.rs:1141).
func ClearBiosPasswordSetTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlClearBiosPasswordSetTime, id.String())
}

// UpdateDiscoveryTime is machine::update_discovery_time (machine.rs:1158).
func UpdateDiscoveryTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlUpdateDiscoveryTime, id.String())
}

// UpdateScoutContactTime is machine::update_scout_contact_time
// (machine.rs:1173).
func UpdateScoutContactTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlUpdateScoutContactTime, id.String())
}

// UpdateLastScoutObservedVersion is
// machine::update_last_scout_observed_version (machine.rs:1186).
func UpdateLastScoutObservedVersion(ctx context.Context, q Querier, id machinemodel.MachineID, scoutVersion string) error {
	return fetchOneID(ctx, q, sqlUpdateLastScoutObservedVer, id.String(), scoutVersion)
}

// UpdateMetadata is machine::update_metadata (machine.rs:1451): replace the
// metadata and increment the machine version, if it still is
// expectedVersion; otherwise a ConcurrentModificationError.
func UpdateMetadata(ctx context.Context, q Querier, id machinemodel.MachineID, expectedVersion configversion.ConfigVersion, metadata machinemodel.Metadata) error {
	labels, err := labelsArg(metadata.Labels)
	if err != nil {
		return err
	}
	var updated string
	err = q.QueryRowContext(ctx, sqlUpdateMetadata,
		expectedVersion.Increment(), metadata.Name, metadata.Description, labels, id.String(), expectedVersion).Scan(&updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return &ConcurrentModificationError{Kind: "machine", Version: expectedVersion.String()}
	case err != nil:
		return queryErr(sqlUpdateMetadata, err)
	}
	return nil
}

// UpdateNetworkStatusObservation is
// machine::update_network_status_observation (machine.rs:1507): store the
// DPU's observation unless the stored one is newer, keeping the stored
// accepted_lldp_snapshot_fingerprint. applied false is
// MachineObservationNotCurrent. Core's debug logging of a refused update
// (debug_failed_machine_status_update) is not ported.
func UpdateNetworkStatusObservation(ctx context.Context, q Querier, id machinemodel.DpuMachineID, observation machinemodel.MachineNetworkStatusObservation) (applied bool, err error) {
	observationJSON, err := jsonArg(observation)
	if err != nil {
		return false, err
	}
	return fetchOptionalID(ctx, q, sqlUpdateNetworkStatusObservation, observationJSON, id.String())
}

// LockRowsForStableIDSync is machine::lock_rows_for_stable_id_sync
// (machine.rs:2526): the predicted host's interface rows, then its machine
// row. q must be inside a transaction.
func LockRowsForStableIDSync(ctx context.Context, q Querier, predictedHostID machinemodel.HostMachineID) error {
	if err := execute(ctx, q, sqlLockInterfacesForStableSync, predictedHostID.String()); err != nil {
		return err
	}
	return execute(ctx, q, sqlLockByIDForUpdate, predictedHostID.String())
}

// TrySyncStableIDWithCurrentMachineIDForHost is
// machine::try_sync_stable_id_with_current_machine_id_for_host
// (machine.rs:2553): rename the predicted host currentMachineID to
// stableMachineID, with its state and health history; the foreign keys
// that reference machines(id) follow by ON UPDATE CASCADE. currentMachineID
// nil is Core's None. Callers hold the locks of LockRowsForStableIDSync.
func TrySyncStableIDWithCurrentMachineIDForHost(ctx context.Context, q Querier, currentMachineID *machinemodel.HostMachineID, stableMachineID machinemodel.HostMachineID) (machinemodel.HostMachineID, error) {
	var none machinemodel.HostMachineID
	if currentMachineID == nil {
		return none, &NotFoundError{Kind: "machine_id", ID: stableMachineID.String()}
	}
	current := *currentMachineID

	// A repeated call: the machine already has its stable id.
	if current.IsStable() {
		machine, err := FindOne(ctx, q, current.MachineID, MachineSearchConfig{})
		if err != nil {
			return none, err
		}
		if machine == nil {
			return none, &NotFoundError{Kind: "machine", ID: current.String()}
		}
		return machinemodel.HostMachineID{MachineID: machine.ID}, nil
	}

	if err := statecontroller.UpdateStateHistoryObjectIDs(ctx, q, statecontroller.MachineStateHistory, current.String(), stableMachineID.String()); err != nil {
		return none, err
	}
	if err := execute(ctx, q, sqlUpdateHealthHistoryObjectIDs, stableMachineID.String(), current.String()); err != nil {
		return none, err
	}
	if err := execute(ctx, q, sqlDeleteDpaInterfacesForSync, stableMachineID.String(), current.String()); err != nil {
		return none, err
	}
	var renamed machinemodel.HostMachineID
	if err := q.QueryRowContext(ctx, sqlUpdateMachineID, stableMachineID.String(), current.String()).Scan(&renamed); err != nil {
		return none, queryErr(sqlUpdateMachineID, err)
	}
	// The name follows only if it still was the predicted id.
	if err := execute(ctx, q, sqlUpdateMachineNameForSync, stableMachineID.String(), stableMachineID.String(), current.String()); err != nil {
		return none, err
	}
	return renamed, nil
}

// UpdateFailureDetails is machine::update_failure_details and
// machine::update_failure_details_by_machine_id (machine.rs:2636, 3802).
func UpdateFailureDetails(ctx context.Context, q Querier, id machinemodel.MachineID, failure machinemodel.FailureDetails) error {
	failureJSON, err := jsonArg(failure)
	if err != nil {
		return err
	}
	return fetchOneID(ctx, q, sqlUpdateFailureDetails, failureJSON, id.String())
}

// ClearFailureDetails is machine::clear_failure_details (machine.rs:2644).
func ClearFailureDetails(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return UpdateFailureDetails(ctx, q, id, machinemodel.FailureDetails{
		Cause:    machinemodel.FailureCauseNoError{},
		FailedAt: time.Now().UTC(),
		Source:   machinemodel.FailureSourceNoError{},
	})
}

// UpdateMachineValidationTime is machine::update_machine_validation_time
// (machine.rs:3758).
func UpdateMachineValidationTime(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return fetchOneID(ctx, q, sqlUpdateMachineValidationTime, id.String())
}

// MachineValidationContext is model's MachineValidationContext: which
// validation id column a run belongs to.
type MachineValidationContext int

const (
	MachineValidationDiscovery MachineValidationContext = iota
	MachineValidationCleanup
	MachineValidationOnDemand
)

// UpdateMachineValidationID is machine::update_machine_validation_id
// (machine.rs:3772). Core also binds both values a second time after
// building the query; the two extra parameters are unused there and are
// not sent here.
func UpdateMachineValidationID(ctx context.Context, q Querier, id machinemodel.MachineID, validationID machinemodel.MachineValidationID, context MachineValidationContext) error {
	b := newQueryBuilder("UPDATE machines SET ")
	switch context {
	case MachineValidationDiscovery:
		b.push("discovery_machine_validation_id")
	case MachineValidationCleanup:
		b.push("cleanup_machine_validation_id")
	case MachineValidationOnDemand:
		b.push("on_demand_machine_validation_id")
	default:
		return &InternalError{Message: "unknown machine validation context"}
	}
	b.push("=").pushBind(validationID.String()).push(" WHERE id=").pushBind(id.String()).push(" RETURNING id")
	return fetchOneID(ctx, q, b.sql.String(), b.args...)
}

// SetFirmwareAutoupdate is machine::set_firmware_autoupdate
// (machine.rs:4008); nil clears the override.
func SetFirmwareAutoupdate(ctx context.Context, q Querier, id machinemodel.MachineID, state *bool) error {
	var arg any
	if state != nil {
		arg = *state
	}
	return execute(ctx, q, sqlSetFirmwareAutoupdate, arg, id.String())
}

// UpdateRackFwDetails is machine::update_rack_fw_details (machine.rs:4023).
// details is the JSON of a model::rack::RackFirmwareUpgradeStatus, which is
// not modelled here; nil stores NULL. A missing machine is not an error.
func UpdateRackFwDetails(ctx context.Context, q Querier, id machinemodel.HostMachineID, details json.RawMessage) error {
	var arg any
	if details != nil {
		arg = string(details)
	}
	_, err := fetchOptionalID(ctx, q, sqlUpdateRackFwDetails, arg, id.String())
	return err
}

// SetMachineValidationRequest is machine::set_machine_validation_request
// (machine.rs:4039).
func SetMachineValidationRequest(ctx context.Context, q Querier, id machinemodel.MachineID, request bool) error {
	return fetchOneID(ctx, q, sqlSetMachineValidationRequest, id.String(), request)
}

// ModifyDpfState is machine::modify_dpf_state (machine.rs:4763). The one
// statement here that is not Core's text: see sqlModifyDpfState.
func ModifyDpfState(ctx context.Context, q Querier, id machinemodel.MachineID, enabled bool) error {
	return execute(ctx, q, sqlModifyDpfState, enabled, id.String())
}

// MarkMachineIngestionDoneWithDpf is
// machine::mark_machine_ingestion_done_with_dpf (machine.rs:4779).
func MarkMachineIngestionDoneWithDpf(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return execute(ctx, q, sqlMarkIngestionDoneWithDpf, id.String())
}
