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

// The DB functions the primary-interface update needs
// (crates/api-core/src/handlers/primary_interface.rs): the desired boot
// interface of a host (crates/api-db/src/machine_desired_boot_interface.rs:
// lock, set, force_set and what they call) and the conditional network-config
// write machine::try_update_network_config (crates/api-db/src/machine.rs:2275).

// DesiredBootInterfaceInvalidArgumentError is DatabaseError::InvalidArgument
// as machine_desired_boot_interface.rs returns it.
type DesiredBootInterfaceInvalidArgumentError struct{ Message string }

func (e *DesiredBootInterfaceInvalidArgumentError) Error() string {
	return "Invalid argument: " + e.Message
}

// primifSourceDBNames is the `boot_interface_selection_source` Postgres enum
// (sqlx rename_all = "snake_case").
var primifSourceDBNames = map[machinemodel.BootInterfaceSelectionSource]string{
	machinemodel.BootInterfaceSelectionSourceExpectedMachine:     "expected_machine",
	machinemodel.BootInterfaceSelectionSourceOperator:            "operator",
	machinemodel.BootInterfaceSelectionSourceRedfishUefiPci:      "redfish_uefi_pci",
	machinemodel.BootInterfaceSelectionSourceRedfishChassisID:    "redfish_chassis_id",
	machinemodel.BootInterfaceSelectionSourceRedfishSerialNumber: "redfish_serial_number",
	machinemodel.BootInterfaceSelectionSourceScoutReportPci:      "scout_report_pci",
	machinemodel.BootInterfaceSelectionSourceLegacyUnknown:       "legacy_unknown",
}

func primifSourceFromDB(name string) (machinemodel.BootInterfaceSelectionSource, bool) {
	for source, dbName := range primifSourceDBNames {
		if dbName == name {
			return source, true
		}
	}
	return "", false
}

// primifDesiredRow is DesiredBootInterfaceRow (:32).
type primifDesiredRow struct {
	machineVersion     configversion.ConfigVersion
	desiredMacAddress  *machinemodel.MAC
	desiredInterfaceID *string
	desiredVersion     *configversion.ConfigVersion
	selectionSource    *machinemodel.BootInterfaceSelectionSource
	selectionUpdatedAt *time.Time
}

// primifDecodedDesired is DecodedDesiredBootInterface (:44).
type primifDecodedDesired struct {
	desired   configversion.Versioned[machinemodel.MachineBootInterfaceTarget]
	selection machinemodel.BootInterfaceSelection
}

// decode is DesiredBootInterfaceRow::decode (:55). nil means the child row
// has not been initialized.
func (r primifDesiredRow) decode(machineID machinemodel.HostMachineID) (*primifDecodedDesired, error) {
	switch {
	case r.desiredMacAddress == nil && r.desiredInterfaceID == nil && r.desiredVersion == nil &&
		r.selectionSource == nil && r.selectionUpdatedAt == nil:
		return nil, nil
	case r.desiredMacAddress != nil && r.desiredVersion != nil && r.selectionSource != nil:
		if *r.selectionSource != machinemodel.BootInterfaceSelectionSourceLegacyUnknown && r.selectionUpdatedAt == nil {
			return nil, &InternalError{Message: fmt.Sprintf(
				"machine %s has an attributed boot interface without a selection timestamp", machineID)}
		}
		if r.desiredInterfaceID != nil {
			if canonical, ok := machinemodel.CanonicalRedfishBootInterfaceID(*r.desiredInterfaceID); !ok || canonical != *r.desiredInterfaceID {
				return nil, &InternalError{Message: fmt.Sprintf(
					"machine %s has an empty or noncanonical desired boot interface id", machineID)}
			}
		}
		// MachineBootInterfaceTarget::from_parts cannot fail here: the MAC is present.
		return &primifDecodedDesired{
			desired: configversion.Versioned[machinemodel.MachineBootInterfaceTarget]{
				Value:   machinemodel.MachineBootInterfaceTargetFromParts(*r.desiredMacAddress, r.desiredInterfaceID),
				Version: *r.desiredVersion,
			},
			selection: machinemodel.BootInterfaceSelection{Source: *r.selectionSource, UpdatedAt: r.selectionUpdatedAt},
		}, nil
	}
	return nil, &InternalError{Message: fmt.Sprintf("machine %s has an inconsistent desired boot interface row", machineID)}
}

// primifValidateTarget is validate_target (:104).
func primifValidateTarget(target machinemodel.MachineBootInterfaceTarget) error {
	if id, ok := machinemodel.BootInterfaceTargetInterfaceID(target); ok {
		if canonical, valid := machinemodel.CanonicalRedfishBootInterfaceID(id); !valid || canonical != id {
			return &DesiredBootInterfaceInvalidArgumentError{Message: "desired boot interface id must be nonempty and canonical"}
		}
	}
	return nil
}

// load_for_update (:149).
const sqlPrimifLoadDesiredForUpdate = `
        SELECT
            machine.version AS machine_version,
            boot_interface.desired_mac_address,
            boot_interface.desired_interface_id,
            boot_interface.desired_version,
            boot_interface.selection_source,
            boot_interface.selection_updated_at,
            COALESCE(
                machine.controller_state->>'state' IN ('ready', 'assigned'),
                false
            ) AS rollout_baseline_eligible
        FROM machines machine
        LEFT JOIN machine_boot_interfaces boot_interface
            ON boot_interface.machine_id = machine.id
        WHERE machine.id = $1
        FOR UPDATE OF machine
    `

func primifLoadDesiredForUpdate(ctx context.Context, q Querier, machineID machinemodel.HostMachineID) (primifDesiredRow, error) {
	const query = sqlPrimifLoadDesiredForUpdate
	var (
		row             primifDesiredRow
		macText, id     sql.NullString
		version, source sql.NullString
		updatedAt       sql.NullTime
		rolloutEligible bool
	)
	err := q.QueryRowContext(ctx, query, machineID.String()).Scan(
		&row.machineVersion, &macText, &id, &version, &source, &updatedAt, &rolloutEligible)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return row, &NotFoundError{Kind: "machine", ID: machineID.String()}
	case err != nil:
		return row, queryErr(query, err)
	}
	if macText.Valid {
		parsed, err := nettype.ParseMAC(macText.String)
		if err != nil {
			return row, queryErr(query, fmt.Errorf("desired_mac_address: %w", err))
		}
		mac := machinemodel.MAC(parsed)
		row.desiredMacAddress = &mac
	}
	if id.Valid {
		row.desiredInterfaceID = &id.String
	}
	if version.Valid {
		parsed, err := configversion.Parse(version.String)
		if err != nil {
			return row, queryErr(query, fmt.Errorf("desired_version: %w", err))
		}
		row.desiredVersion = &parsed
	}
	if source.Valid {
		parsed, ok := primifSourceFromDB(source.String)
		if !ok {
			return row, queryErr(query, fmt.Errorf("selection_source: unknown value %q", source.String))
		}
		row.selectionSource = &parsed
	}
	if updatedAt.Valid {
		row.selectionUpdatedAt = &updatedAt.Time
	}
	return row, nil
}

// LockDesiredBootInterface is machine_desired_boot_interface::lock (:197):
// it reads the desired boot interface while locking the machine row
// (`FOR UPDATE OF machine`) for the rest of the caller's transaction. nil is
// "not initialized". A missing machine is NotFoundError{Kind: "machine"}.
func LockDesiredBootInterface(ctx context.Context, q Querier, machineID machinemodel.HostMachineID) (*configversion.Versioned[machinemodel.MachineBootInterfaceTarget], error) {
	row, err := primifLoadDesiredForUpdate(ctx, q, machineID)
	if err != nil {
		return nil, err
	}
	decoded, err := row.decode(machineID)
	if err != nil || decoded == nil {
		return nil, err
	}
	return &decoded.desired, nil
}

// primifRequestIsSatisfied is request_is_satisfied (:258).
func primifRequestIsSatisfied(current, requested machinemodel.MachineBootInterfaceTarget) bool {
	if current == requested {
		return true
	}
	pair, isPair := current.(machinemodel.MachineBootInterfaceTargetPair)
	macOnly, isMacOnly := requested.(machinemodel.MachineBootInterfaceTargetMacOnly)
	return isPair && isMacOnly && pair.Interface.MacAddress == macOnly.MacAddress
}

// primifNextVersion is next_version (:272).
func primifNextVersion(expected *configversion.ConfigVersion) configversion.ConfigVersion {
	if expected == nil {
		return configversion.Initial()
	}
	return expected.Increment()
}

// SetDesiredBootInterfaceOutcome is the struct of the same name (:322).
type SetDesiredBootInterfaceOutcome struct {
	// Desired is the persisted desired target and generation after the write.
	Desired configversion.Versioned[machinemodel.MachineBootInterfaceTarget]
	// DesiredChanged is whether the write opened a new desired convergence generation.
	DesiredChanged bool
}

// bump_machine_version (:333).
const sqlPrimifBumpMachineVersion = `
        UPDATE machines
        SET version = $1
        WHERE id = $2
          AND version = $3
        RETURNING id
    `

func primifBumpMachineVersion(ctx context.Context, q Querier, machineID machinemodel.HostMachineID, current configversion.ConfigVersion) error {
	bumped, err := fetchOptionalID(ctx, q, sqlPrimifBumpMachineVersion, current.Increment(), machineID.String(), current)
	if err != nil {
		return err
	}
	if !bumped {
		return &InternalError{Message: fmt.Sprintf("failed to bump the aggregate version for locked machine %s", machineID)}
	}
	return nil
}

// write_desired_generation (:368). In the INSERT the second use of $4 carries
// an explicit ::varchar cast: sqlx sends the bind type, database/sql does
// not, and Postgres otherwise deduces varchar (the column) and text (the
// CASE) for the same parameter.
const (
	sqlPrimifUpdateDesiredGeneration = `
            UPDATE machine_boot_interfaces
            SET desired_mac_address = $1,
                desired_interface_id = $2,
                desired_version = $3,
                verified_version = CASE
                    WHEN $6 AND verified_version = $5 THEN $3
                    ELSE verified_version
                END,
                selection_source = COALESCE($7, selection_source),
                selection_updated_at = CASE
                    WHEN $8 THEN GREATEST(
                        statement_timestamp(),
                        selection_updated_at + INTERVAL '1 microsecond'
                    )
                    ELSE selection_updated_at
                END
            WHERE machine_id = $4
              AND desired_version = $5
            RETURNING machine_id
        `
	sqlPrimifInsertDesiredGeneration = `
            INSERT INTO machine_boot_interfaces (
                machine_id,
                desired_mac_address,
                desired_interface_id,
                desired_version,
                verified_version,
                observed_at,
                assumed,
                selection_source,
                selection_updated_at
            )
            VALUES (
                $1,
                $2,
                $3,
                $4,
                CASE WHEN $5 THEN $4::varchar END,
                CASE WHEN $5 THEN CURRENT_TIMESTAMP END,
                $5,
                $6,
                CASE WHEN $7 THEN statement_timestamp() END
            )
            ON CONFLICT (machine_id) DO NOTHING
            RETURNING machine_id
        `
)

// primifSelectionUpdate is SelectionSourceUpdate (:297): nil source is
// Preserve.
type primifSelectionUpdate struct {
	source          *machinemodel.BootInterfaceSelectionSource
	updateTimestamp bool
}

// primifWriteDesiredGeneration is write_desired_generation with
// VerificationPolicy::Pending, the only policy lock/set/force_set use. The
// returned version is nil when the expected child generation no longer
// matches.
func primifWriteDesiredGeneration(ctx context.Context, q Querier, machineID machinemodel.HostMachineID,
	currentMachineVersion configversion.ConfigVersion, expectedVersion *configversion.ConfigVersion,
	target machinemodel.MachineBootInterfaceTarget, selection primifSelectionUpdate) (*configversion.ConfigVersion, error) {
	const assumeVerified, carryCurrentForward = false, false
	var selectionSource any
	if selection.source != nil {
		selectionSource = primifSourceDBNames[*selection.source]
	}
	var interfaceID any
	if id, ok := machinemodel.BootInterfaceTargetInterfaceID(target); ok {
		interfaceID = id
	}
	mac := nettype.MAC(machinemodel.BootInterfaceTargetMacAddress(target)).HW()
	desiredVersion := primifNextVersion(expectedVersion)

	var (
		updated bool
		err     error
	)
	if expectedVersion != nil {
		updated, err = fetchOptionalID(ctx, q, sqlPrimifUpdateDesiredGeneration,
			mac, interfaceID, desiredVersion, machineID.String(), *expectedVersion,
			carryCurrentForward, selectionSource, selection.updateTimestamp)
	} else {
		if selectionSource == nil {
			return nil, &InternalError{Message: fmt.Sprintf(
				"cannot initialize desired boot interface for machine %s without a selection source", machineID)}
		}
		updated, err = fetchOptionalID(ctx, q, sqlPrimifInsertDesiredGeneration,
			machineID.String(), mac, interfaceID, desiredVersion, assumeVerified,
			selectionSource, selection.updateTimestamp)
	}
	if err != nil || !updated {
		return nil, err
	}
	if err := primifBumpMachineVersion(ctx, q, machineID, currentMachineVersion); err != nil {
		return nil, err
	}
	return &desiredVersion, nil
}

// update_selection_source (:483).
const sqlPrimifUpdateSelectionSource = `
        UPDATE machine_boot_interfaces
        SET selection_source = $1,
            selection_updated_at = GREATEST(
                statement_timestamp(),
                selection_updated_at + INTERVAL '1 microsecond'
            )
        WHERE machine_id = $2
          AND desired_version = $3
        RETURNING machine_id
    `

func primifUpdateSelectionSource(ctx context.Context, q Querier, machineID machinemodel.HostMachineID,
	currentMachineVersion, expectedVersion configversion.ConfigVersion, source machinemodel.BootInterfaceSelectionSource) (bool, error) {
	updated, err := fetchOptionalID(ctx, q, sqlPrimifUpdateSelectionSource, primifSourceDBNames[source], machineID.String(), expectedVersion)
	if err != nil || !updated {
		return false, err
	}
	if err := primifBumpMachineVersion(ctx, q, machineID, currentMachineVersion); err != nil {
		return false, err
	}
	return true, nil
}

// SetDesiredBootInterface is machine_desired_boot_interface::set (:576): it
// stores an explicitly sourced target, serializing concurrent writers on the
// machine row. Repeating the current target with the same source changes
// nothing; a new source for the same target updates the selection metadata
// without opening a desired generation; a request with the same MAC but no
// interface id keeps an existing pair.
func SetDesiredBootInterface(ctx context.Context, q Querier, machineID machinemodel.HostMachineID,
	target machinemodel.MachineBootInterfaceTarget, source machinemodel.BootInterfaceSelectionSource) (SetDesiredBootInterfaceOutcome, error) {
	return primifSetWithMode(ctx, q, machineID, target, source, false)
}

// ForceSetDesiredBootInterface is machine_desired_boot_interface::force_set
// (:591): it stores the target as a new pending generation even when the
// value is unchanged, keeping an existing complete pair for the same MAC.
func ForceSetDesiredBootInterface(ctx context.Context, q Querier, machineID machinemodel.HostMachineID,
	target machinemodel.MachineBootInterfaceTarget, source machinemodel.BootInterfaceSelectionSource) (SetDesiredBootInterfaceOutcome, error) {
	return primifSetWithMode(ctx, q, machineID, target, source, true)
}

// primifSetWithMode is set_with_mode (:717); force is SetMode::Force.
func primifSetWithMode(ctx context.Context, q Querier, machineID machinemodel.HostMachineID,
	target machinemodel.MachineBootInterfaceTarget, source machinemodel.BootInterfaceSelectionSource, force bool) (SetDesiredBootInterfaceOutcome, error) {
	var none SetDesiredBootInterfaceOutcome
	if err := primifValidateTarget(target); err != nil {
		return none, err
	}

	row, err := primifLoadDesiredForUpdate(ctx, q, machineID)
	if err != nil {
		return none, err
	}
	currentMachineVersion := row.machineVersion
	current, err := row.decode(machineID)
	if err != nil {
		return none, err
	}
	if !force && current != nil && primifRequestIsSatisfied(current.desired.Value, target) {
		if current.selection.Source == source {
			return SetDesiredBootInterfaceOutcome{Desired: current.desired, DesiredChanged: false}, nil
		}
		updated, err := primifUpdateSelectionSource(ctx, q, machineID, currentMachineVersion, current.desired.Version, source)
		if err != nil {
			return none, err
		}
		if !updated {
			return none, &InternalError{Message: fmt.Sprintf(
				"failed to update boot interface selection source for locked machine %s", machineID)}
		}
		return SetDesiredBootInterfaceOutcome{Desired: current.desired, DesiredChanged: false}, nil
	}

	if current != nil && primifRequestIsSatisfied(current.desired.Value, target) {
		target = current.desired.Value
	}
	selectionChanged := current == nil || current.selection.Source != source ||
		machinemodel.BootInterfaceTargetMacAddress(current.desired.Value) != machinemodel.BootInterfaceTargetMacAddress(target)
	var expectedVersion *configversion.ConfigVersion
	if current != nil {
		expectedVersion = &current.desired.Version
	}
	version, err := primifWriteDesiredGeneration(ctx, q, machineID, currentMachineVersion, expectedVersion, target,
		primifSelectionUpdate{source: &source, updateTimestamp: selectionChanged})
	if err != nil {
		return none, err
	}
	if version == nil {
		return none, &InternalError{Message: fmt.Sprintf("failed to set desired boot interface for locked machine %s", machineID)}
	}
	return SetDesiredBootInterfaceOutcome{
		Desired:        configversion.Versioned[machinemodel.MachineBootInterfaceTarget]{Value: target, Version: *version},
		DesiredChanged: true,
	}, nil
}

// try_update_network_config_inner (machine.rs:2380) with
// reject_force_deletion = false and expected_created = None. $5 and $8 carry
// an explicit ::boolean cast: sqlx sends the bind type, database/sql does not.
const (
	sqlPrimifTryUpdateNetworkConfigTarget = `UPDATE machines SET network_config_version=$1, network_config=$2::json
            WHERE id=$3 AND network_config_version=$4
              AND (NOT $5::boolean OR controller_state != $6::jsonb)
              AND ($7::timestamptz IS NULL OR created = $7)
              AND (NOT $8::boolean OR force_delete_requires_admin_ack IS NULL
                   OR network_config->'use_admin_network' = 'false'::jsonb)
            RETURNING id`
	sqlPrimifNetworkConfigLockGroup = `
                WITH locked_group AS MATERIALIZED (
                    SELECT m.id
                    FROM machines AS m
                    WHERE m.id != $2
                      AND m.id IN (SELECT id FROM machine_group_member_ids($2))
                    ORDER BY m.id COLLATE "C"
                    FOR NO KEY UPDATE OF m
            `
	sqlPrimifNetworkConfigUpdateGroup = `
                )
                UPDATE machines AS m
                SET network_config_version = $1
                FROM locked_group AS g
                WHERE m.id = g.id
            `
)

// PrimaryInterfaceTryUpdateNetworkConfig is machine::try_update_network_config
// (machine.rs:2275): write the network config and bump its version if the
// row still is at expectedVersion, then carry the new version to the other
// members of the machine's group. applied false is
// MachineNetworkConfigNotCurrent.
func PrimaryInterfaceTryUpdateNetworkConfig(ctx context.Context, q Querier, id machinemodel.MachineID,
	expectedVersion configversion.ConfigVersion, newState machinemodel.ManagedHostNetworkConfig) (applied bool, err error) {
	nextVersion := expectedVersion.Increment()
	stateJSON, err := jsonArg(newState)
	if err != nil {
		return false, err
	}
	forceDeletion, err := jsonArg(machinemodel.ManagedHostState(machinemodel.ManagedHostStateForceDeletion{}))
	if err != nil {
		return false, err
	}
	fenceAdminToTenant := id.MachineType().IsHost() && newState.UseAdminNetwork != nil && !*newState.UseAdminNetwork
	var updated string
	err = q.QueryRowContext(ctx, sqlPrimifTryUpdateNetworkConfigTarget,
		nextVersion, stateJSON, id.String(), expectedVersion, false, forceDeletion, nil, fenceAdminToTenant,
	).Scan(&updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, queryErr(sqlPrimifTryUpdateNetworkConfigTarget, err)
	}
	groupQuery := sqlPrimifNetworkConfigLockGroup + sqlPrimifNetworkConfigUpdateGroup
	if id.IsDpu() {
		groupQuery = sqlPrimifNetworkConfigLockGroup + " NOWAIT" + sqlPrimifNetworkConfigUpdateGroup
	}
	if _, err := q.ExecContext(ctx, groupQuery, nextVersion, id.String()); err != nil {
		return false, queryErr(groupQuery, err)
	}
	return true, nil
}
