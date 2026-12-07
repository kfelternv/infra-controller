package machinedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Database functions the Ready arm of the machine state handler calls
// (crates/machine-controller/src/handler.rs:1384), with Core's SQL text. The
// exported names carry a Ready prefix so they cannot collide with the ports
// of the same Core functions other state areas make.

// --- machine_desired_boot_interface.rs ---------------------------------------

// BootInterfaceObservationAlreadyPending completes the
// BootInterfaceObservationNotApplicable enum declared in
// controller_hostinit.go.
const BootInterfaceObservationAlreadyPending BootInterfaceObservationNotApplicable = "AlreadyPending"

const (
	// mark_verified (:1039)
	sqlReadyMarkVerified = `
        UPDATE machine_boot_interfaces
        SET verified_version = desired_version,
            observed_at = $1,
            assumed = false
        WHERE machine_id = $2
          AND desired_version = $3
        RETURNING machine_id
    `
	// mark_verified (:1063)
	sqlReadyBootTargetExists = "SELECT EXISTS (SELECT 1 FROM machine_boot_interfaces WHERE machine_id = $1)"

	// try_reopen_after_observed_drift (:979)
	sqlReadyVerifiedVersionForUpdate = `
        SELECT verified_version
        FROM machine_boot_interfaces
        WHERE machine_id = $1
        FOR UPDATE
    `
)

// ReadyMarkBootInterfaceVerified is machine_desired_boot_interface::mark_verified
// (:1027): it records a Redfish observation only if the desired
// boot-interface version still matches the version the caller observed. The
// returned reason is empty when the write was applied.
func ReadyMarkBootInterfaceVerified(ctx context.Context, q Querier, machineID machinemodel.HostMachineID, expectedDesiredVersion configversion.ConfigVersion, observedAt time.Time) (BootInterfaceObservationNotApplicable, error) {
	if _, err := primifLoadDesiredForUpdate(ctx, q, machineID); err != nil {
		return "", err
	}
	updated, err := fetchOptionalID(ctx, q, sqlReadyMarkVerified, observedAt, machineID.String(), expectedDesiredVersion)
	if err != nil {
		return "", err
	}
	if updated {
		return BootInterfaceObservationApplied, nil
	}
	var exists bool
	if err := q.QueryRowContext(ctx, sqlReadyBootTargetExists, machineID.String()).Scan(&exists); err != nil {
		return "", queryErr(sqlReadyBootTargetExists, err)
	}
	if exists {
		return BootInterfaceObservationTargetMismatch, nil
	}
	return BootInterfaceObservationTargetUnset, nil
}

// ReadyTryReopenBootInterfaceAfterObservedDrift is
// machine_desired_boot_interface::try_reopen_after_observed_drift (:949): it
// opens a new pending generation of the same desired target when the
// inspected generation is still the current, verified one. A nil result with
// a non-empty reason is ConditionalWrite::NotApplied.
func ReadyTryReopenBootInterfaceAfterObservedDrift(ctx context.Context, q Querier, machineID machinemodel.HostMachineID, inspected configversion.Versioned[machinemodel.MachineBootInterfaceTarget]) (*configversion.Versioned[machinemodel.MachineBootInterfaceTarget], BootInterfaceObservationNotApplicable, error) {
	if err := primifValidateTarget(inspected.Value); err != nil {
		return nil, "", err
	}
	row, err := primifLoadDesiredForUpdate(ctx, q, machineID)
	if err != nil {
		return nil, "", err
	}
	currentMachineVersion := row.machineVersion
	// The joined child columns can predate a wait for the parent lock. Read
	// the target again under that lock.
	current, err := GetDesiredBootInterface(ctx, q, machineID)
	if err != nil {
		return nil, "", err
	}
	if current == nil {
		return nil, BootInterfaceObservationTargetUnset, nil
	}
	if current.Version != inspected.Version || current.Value != inspected.Value {
		return nil, BootInterfaceObservationTargetMismatch, nil
	}

	var verified sql.NullString
	if err := q.QueryRowContext(ctx, sqlReadyVerifiedVersionForUpdate, machineID.String()).Scan(&verified); err != nil {
		return nil, "", queryErr(sqlReadyVerifiedVersionForUpdate, err)
	}
	if !verified.Valid {
		return nil, BootInterfaceObservationAlreadyPending, nil
	}
	verifiedVersion, err := configversion.Parse(verified.String)
	if err != nil {
		return nil, "", queryErr(sqlReadyVerifiedVersionForUpdate, fmt.Errorf("verified_version: %w", err))
	}
	if verifiedVersion != current.Version {
		return nil, BootInterfaceObservationAlreadyPending, nil
	}

	// VerificationPolicy::Pending, SelectionSourceUpdate::Preserve.
	reopened, err := primifWriteDesiredGeneration(ctx, q, machineID, currentMachineVersion, &current.Version, current.Value, primifSelectionUpdate{})
	if err != nil {
		return nil, "", err
	}
	if reopened == nil {
		return nil, "", &InternalError{Message: fmt.Sprintf("failed to reopen desired boot interface for locked machine %s", machineID)}
	}
	return &configversion.Versioned[machinemodel.MachineBootInterfaceTarget]{Value: current.Value, Version: *reopened}, BootInterfaceObservationApplied, nil
}

// --- machine_validation.rs ----------------------------------------------------

// find_active_on_demand_machine_validation_by_id_and_machine_id (:388)
const sqlReadyFindActiveOnDemandValidation = `
        SELECT
            id, machine_id, name, start_time, end_time, filter, context, state, total,
            completed, duration_to_complete, last_heartbeat_at
        FROM machine_validation
        WHERE id = $1
        AND machine_id = $2
        AND context = 'OnDemand'
        AND end_time IS NULL
        AND state IN ('Started', 'InProgress')`

// ReadyFindActiveOnDemandMachineValidation is
// machine_validation::find_active_on_demand_machine_validation_by_id_and_machine_id
// (:383). A run that is not active is a MachineValidationInvalidArgumentError.
func ReadyFindActiveOnDemandMachineValidation(ctx context.Context, q Querier, id machinemodel.MachineValidationID, machineID machinemodel.MachineID) (*MachineValidationRun, error) {
	run, err := mvRunOptional(ctx, q, sqlReadyFindActiveOnDemandValidation, id.String(), machineID.String())
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, &MachineValidationInvalidArgumentError{Message: fmt.Sprintf("Machine validation run %s is not active for machine %s", id, machineID)}
	}
	return run, nil
}

// --- sku.rs -------------------------------------------------------------------

// sku::find (:258) with Sku::db_table_columns().
const sqlReadySkuFind = "SELECT schema_version, id, description, created, updated, components, device_type FROM machine_skus WHERE id=ANY($1)"

// ReadySkuFindIDs is sku::find (:250), reduced to the ids of the SKUs it
// returns: the Ready arm only asks whether the assigned SKU still exists.
func ReadySkuFindIDs(ctx context.Context, q Querier, skuIDs []string) ([]string, error) {
	if len(skuIDs) == 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, sqlReadySkuFind, skuIDs)
	if err != nil {
		return nil, queryErr("find skus", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var (
			schemaVersion       int64
			id                  string
			description, device sql.NullString
			created             time.Time
			updated             sql.NullTime
			components          []byte
		)
		if err := rows.Scan(&schemaVersion, &id, &description, &created, &updated, &components, &device); err != nil {
			return nil, queryErr("find skus", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr("find skus", err)
	}
	return out, nil
}

// ReadyUpdateSkuValidationHealthReport is
// machine::update_sku_validation_health_report (machine.rs:2024): a report
// without alerts removes the sku-validation merge report, any other report
// is stored under that source.
func ReadyUpdateSkuValidationHealthReport(ctx context.Context, q Querier, id machinemodel.MachineID, report machinemodel.HealthReport) error {
	if len(report.Alerts) == 0 {
		return RemoveHealthReport(ctx, q, id, machinemodel.HealthReportApplyModeMerge, machinemodel.HealthReportSkuValidationSource)
	}
	report = report.Clone()
	report.Source = machinemodel.HealthReportSkuValidationSource
	return InsertHealthReport(ctx, q, id, machinemodel.HealthReportApplyModeMerge, report, false)
}

// --- machine_pending_action.rs --------------------------------------------------

// MachinePendingActionKindDpuServiceSync is
// MachinePendingActionKind::DpuServiceSync as the machine_pending_action_kind
// Postgres enum spells it.
const MachinePendingActionKindDpuServiceSync = "dpu_service_sync"

// is_outstanding (:74)
const sqlReadyPendingActionIsOutstanding = `SELECT EXISTS(
        SELECT 1
        FROM machine_pending_actions
        WHERE machine_id = $1 AND kind = $2 AND completed_at IS NULL
    )`

// ReadyMachinePendingActionIsOutstanding is
// machine_pending_action::is_outstanding (:69).
func ReadyMachinePendingActionIsOutstanding(ctx context.Context, q Querier, machineID machinemodel.MachineID, kind string) (bool, error) {
	var outstanding bool
	if err := q.QueryRowContext(ctx, sqlReadyPendingActionIsOutstanding, machineID.String(), kind).Scan(&outstanding); err != nil {
		return false, queryErr(sqlReadyPendingActionIsOutstanding, err)
	}
	return outstanding, nil
}

// --- credential_rotation.rs -----------------------------------------------------

// CredentialRotationType is the credential_rotation_type Postgres enum
// (credential_rotation.rs:113), without Nvos: the machine controller does
// not gate on it.
type CredentialRotationType string

const (
	CredentialRotationTypeBmc           CredentialRotationType = "bmc"
	CredentialRotationTypeHostUefi      CredentialRotationType = "host_uefi"
	CredentialRotationTypeDpuUefi       CredentialRotationType = "dpu_uefi"
	CredentialRotationTypeLockdownIkm   CredentialRotationType = "lockdown_ikm"
	CredentialRotationTypeDpuBmcService CredentialRotationType = "dpu_bmc_service"
)

const (
	// rotation_status (:826)
	sqlReadyRotationCounts = "SELECT s.target_version, " +
		"count(d.device_mac) FILTER ( " +
		"WHERE d.current_version >= s.target_version) AS converged, " +
		"count(d.device_mac) FILTER ( " +
		"WHERE (d.current_version IS NULL " +
		"OR d.current_version < s.target_version) " +
		"AND (d.rotate_quarantined_until IS NULL " +
		"OR d.rotate_quarantined_until <= now())) AS pending, " +
		"count(d.device_mac) FILTER ( " +
		"WHERE d.rotate_quarantined_until > now()) AS quarantined, " +
		"s.started_at " +
		"FROM sitewide_credential_rotation s " +
		"LEFT JOIN device_credential_rotation d " +
		"ON d.credential_type = s.credential_type " +
		"WHERE s.credential_type = $1 " +
		"GROUP BY s.target_version, s.started_at"

	// rotation_status (:852)
	sqlReadyRotationQuarantinedMacs = "SELECT device_mac::text FROM device_credential_rotation " +
		"WHERE credential_type = $1 AND rotate_quarantined_until > now() " +
		"ORDER BY device_mac"

	// device_rotation_status (:1073)
	sqlReadyDeviceRotationStatus = "SELECT s.target_version, " +
		"s.started_at, " +
		"d.device_mac::text AS device_mac, " +
		"d.current_version, " +
		"d.rotating_to_version, " +
		"COALESCE(d.current_version >= s.target_version, false) AS converged, " +
		"COALESCE(d.rotate_quarantined_until > now(), false) AS quarantined, " +
		"d.rotate_quarantined_until AS quarantined_until, " +
		"d.rotate_attempts, " +
		"d.rotate_last_attempt_at, " +
		"d.rotate_last_error_redacted " +
		"FROM sitewide_credential_rotation s " +
		"JOIN device_credential_rotation d " +
		"ON d.credential_type = s.credential_type " +
		"WHERE s.credential_type = $1 AND d.device_mac = $2"
)

// CredentialRotationStatus is RotationStatus (credential_rotation.rs).
type CredentialRotationStatus struct {
	TargetVersion         int32
	Converged             int64
	Pending               int64
	Quarantined           int64
	QuarantinedDeviceMacs []string
	StartedAt             time.Time
}

// MissingSitewideRotationTargetError is
// DatabaseError::MissingSitewideRotationTarget.
type MissingSitewideRotationTargetError struct{ CredentialType CredentialRotationType }

func (e *MissingSitewideRotationTargetError) Error() string {
	return fmt.Sprintf("no sitewide_credential_rotation row for credential type %s", e.CredentialType)
}

// ReadyCredentialRotationStatus is credential_rotation::rotation_status
// (:812) for the non-NVOS families.
func ReadyCredentialRotationStatus(ctx context.Context, q Querier, credentialType CredentialRotationType) (*CredentialRotationStatus, error) {
	var status CredentialRotationStatus
	err := q.QueryRowContext(ctx, sqlReadyRotationCounts, string(credentialType)).Scan(
		&status.TargetVersion, &status.Converged, &status.Pending, &status.Quarantined, &status.StartedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, &MissingSitewideRotationTargetError{CredentialType: credentialType}
	case err != nil:
		return nil, queryErr(sqlReadyRotationCounts, err)
	}
	rows, err := q.QueryContext(ctx, sqlReadyRotationQuarantinedMacs, string(credentialType))
	if err != nil {
		return nil, queryErr(sqlReadyRotationQuarantinedMacs, err)
	}
	defer rows.Close()
	for rows.Next() {
		var mac string
		if err := rows.Scan(&mac); err != nil {
			return nil, queryErr(sqlReadyRotationQuarantinedMacs, err)
		}
		status.QuarantinedDeviceMacs = append(status.QuarantinedDeviceMacs, mac)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(sqlReadyRotationQuarantinedMacs, err)
	}
	return &status, nil
}

// DeviceCredentialRotationStatus is DeviceRotationStatus.
type DeviceCredentialRotationStatus struct {
	TargetVersion           int32
	StartedAt               time.Time
	DeviceMac               string
	CurrentVersion          *int32
	RotatingToVersion       *int32
	Converged               bool
	Quarantined             bool
	QuarantinedUntil        *time.Time
	RotateAttempts          int32
	RotateLastAttemptAt     *time.Time
	RotateLastErrorRedacted *string
}

// ReadyDeviceCredentialRotationStatus is
// credential_rotation::device_rotation_status (:1061) for the non-NVOS
// families. nil is "no rotation row for the device".
func ReadyDeviceCredentialRotationStatus(ctx context.Context, q Querier, credentialType CredentialRotationType, deviceMac nettype.MAC) (*DeviceCredentialRotationStatus, error) {
	var (
		status           DeviceCredentialRotationStatus
		current, target  sql.NullInt32
		until, lastTried sql.NullTime
		lastErr          sql.NullString
	)
	err := q.QueryRowContext(ctx, sqlReadyDeviceRotationStatus, string(credentialType), deviceMac.HW()).Scan(
		&status.TargetVersion, &status.StartedAt, &status.DeviceMac, &current, &target,
		&status.Converged, &status.Quarantined, &until, &status.RotateAttempts, &lastTried, &lastErr)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlReadyDeviceRotationStatus, err)
	}
	if current.Valid {
		status.CurrentVersion = &current.Int32
	}
	if target.Valid {
		status.RotatingToVersion = &target.Int32
	}
	if until.Valid {
		status.QuarantinedUntil = &until.Time
	}
	if lastTried.Valid {
		status.RotateLastAttemptAt = &lastTried.Time
	}
	if lastErr.Valid {
		status.RotateLastErrorRedacted = &lastErr.String
	}
	return &status, nil
}
