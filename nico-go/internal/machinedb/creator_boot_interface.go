package machinedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// creatorRolloutBaselineEligible is the `rollout_baseline_eligible` column of
// load_for_update (machine_desired_boot_interface.rs:149), which
// primifLoadDesiredForUpdate reads and drops.
const sqlCreatorRolloutBaselineEligible = `
        SELECT COALESCE(
                machine.controller_state->>'state' IN ('ready', 'assigned'),
                false
            ) AS rollout_baseline_eligible
        FROM machines machine
        WHERE machine.id = $1
    `

// InitializeDesiredBootInterfaceIfUnset is
// machine_desired_boot_interface::initialize_if_unset (:810): store Site
// Explorer's initial target without replacing a target that is present.
//
// Not ported: the compatibility branch for a stable host already in `Ready`
// or `Assigned` with no row (VerificationPolicy::AssumeVerified). It returns
// an InternalError naming the path. A predicted host, the only kind managed
// host creation initializes, never takes that branch.
func InitializeDesiredBootInterfaceIfUnset(ctx context.Context, q Querier, machineID machinemodel.HostMachineID,
	target machinemodel.MachineBootInterfaceTarget, source machinemodel.BootInterfaceSelectionSource) (configversion.Versioned[machinemodel.MachineBootInterfaceTarget], error) {
	var none configversion.Versioned[machinemodel.MachineBootInterfaceTarget]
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
	if current != nil {
		return current.desired, nil
	}

	if machineID.IsStable() {
		// The machine row is locked by load_for_update above.
		var eligible bool
		if err := q.QueryRowContext(ctx, sqlCreatorRolloutBaselineEligible, machineID.String()).Scan(&eligible); err != nil {
			return none, queryErr(sqlCreatorRolloutBaselineEligible, err)
		}
		if eligible {
			return none, &InternalError{Message: fmt.Sprintf(
				"nico-go has not ported machine_desired_boot_interface::initialize_if_unset with VerificationPolicy::AssumeVerified (stable host %s in Ready or Assigned without a desired boot interface)", machineID)}
		}
	}

	version, err := primifWriteDesiredGeneration(ctx, q, machineID, currentMachineVersion, nil, target,
		primifSelectionUpdate{source: &source, updateTimestamp: true})
	if err != nil {
		return none, err
	}
	if version == nil {
		return none, &InternalError{Message: fmt.Sprintf(
			"failed to initialize desired boot interface for locked machine %s", machineID)}
	}
	return configversion.Versioned[machinemodel.MachineBootInterfaceTarget]{Value: target, Version: *version}, nil
}

// sqlCreatorLoadDesired is `load` (machine_desired_boot_interface.rs:116):
// load_for_update without the row lock.
const sqlCreatorLoadDesired = `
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
    `

// GetDesiredBootInterface is machine_desired_boot_interface::get (:185): the
// host's desired boot interface, or nil before Site Explorer has initialized
// it. A missing machine is NotFoundError{Kind: "machine"}. The row decoding
// is the one primifLoadDesiredForUpdate does for the locking read.
func GetDesiredBootInterface(ctx context.Context, q Querier, machineID machinemodel.HostMachineID) (*configversion.Versioned[machinemodel.MachineBootInterfaceTarget], error) {
	const query = sqlCreatorLoadDesired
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
		return nil, &NotFoundError{Kind: "machine", ID: machineID.String()}
	case err != nil:
		return nil, queryErr(query, err)
	}
	if macText.Valid {
		parsed, err := nettype.ParseMAC(macText.String)
		if err != nil {
			return nil, queryErr(query, fmt.Errorf("desired_mac_address: %w", err))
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
			return nil, queryErr(query, fmt.Errorf("desired_version: %w", err))
		}
		row.desiredVersion = &parsed
	}
	if source.Valid {
		parsed, ok := primifSourceFromDB(source.String)
		if !ok {
			return nil, queryErr(query, fmt.Errorf("selection_source: unknown value %q", source.String))
		}
		row.selectionSource = &parsed
	}
	if updatedAt.Valid {
		row.selectionUpdatedAt = &updatedAt.Time
	}
	decoded, err := row.decode(machineID)
	if err != nil || decoded == nil {
		return nil, err
	}
	return &decoded.desired, nil
}

// FindIncompleteDesiredBootInterfaceMachineIDs is
// machine_desired_boot_interface::find_incomplete_machine_ids (:211): one
// keyset page of hosts whose desired target is unset, or is MAC-only while an
// owned or predicted interface carries a Redfish id for that MAC.
func FindIncompleteDesiredBootInterfaceMachineIDs(ctx context.Context, q Querier, afterID *machinemodel.HostMachineID, limit int64) ([]machinemodel.HostMachineID, error) {
	const query = `
        SELECT machine.id
        FROM machines machine
        LEFT JOIN machine_boot_interfaces boot_interface
            ON boot_interface.machine_id = machine.id
        WHERE (
                starts_with(machine.id, $1)
                OR starts_with(machine.id, $2)
            )
          AND boot_interface.desired_interface_id IS NULL
          AND (
                boot_interface.machine_id IS NULL
                OR EXISTS (
                    SELECT 1
                    FROM machine_interfaces mi
                    WHERE mi.machine_id = machine.id
                      AND mi.mac_address = boot_interface.desired_mac_address
                      AND mi.boot_interface_id IS NOT NULL
                )
                OR EXISTS (
                    SELECT 1
                    FROM predicted_machine_interfaces pmi
                    WHERE pmi.machine_id = machine.id
                      AND pmi.mac_address = boot_interface.desired_mac_address
                      AND pmi.boot_interface_id IS NOT NULL
                )
            )
          AND ($3::text IS NULL OR machine.id::text > $3)
        ORDER BY machine.id
        LIMIT $4
    `
	var after any
	if afterID != nil {
		after = afterID.String()
	}
	rows, err := q.QueryContext(ctx, query, machinemodel.MachineTypeHost.IDPrefix(), machinemodel.MachineTypePredictedHost.IDPrefix(), after, limit)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []machinemodel.HostMachineID
	for rows.Next() {
		var idText string
		if err := rows.Scan(&idText); err != nil {
			return nil, queryErr(query, err)
		}
		id, err := machinemodel.ParseMachineID(idText)
		if err != nil {
			return nil, queryErr(query, err)
		}
		host, err := id.AsHost()
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, host)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// EnrichDesiredBootInterfaceID is
// machine_desired_boot_interface::enrich_interface_id (:871): add a Redfish
// id to a matching MAC-only target. nil is "no target"; a pair, or a MAC-only
// target for another MAC, is returned unchanged. The write is
// write_desired_generation with VerificationPolicy::CarryCurrentForward and
// SelectionSourceUpdate::Preserve.
func EnrichDesiredBootInterfaceID(ctx context.Context, q Querier, machineID machinemodel.HostMachineID, mac machinemodel.MAC, interfaceID string) (*configversion.Versioned[machinemodel.MachineBootInterfaceTarget], error) {
	canonical, ok := machinemodel.CanonicalRedfishBootInterfaceID(interfaceID)
	if !ok {
		return nil, &DesiredBootInterfaceInvalidArgumentError{Message: "desired boot interface id must not be blank"}
	}
	row, err := primifLoadDesiredForUpdate(ctx, q, machineID)
	if err != nil {
		return nil, err
	}
	current, err := row.decode(machineID)
	if err != nil || current == nil {
		return nil, err
	}
	macOnly, isMacOnly := current.desired.Value.(machinemodel.MachineBootInterfaceTargetMacOnly)
	if !isMacOnly || macOnly.MacAddress != mac {
		return &current.desired, nil
	}

	target := machinemodel.MachineBootInterfaceTargetFromParts(mac, &canonical)
	expected := current.desired.Version
	desiredVersion := primifNextVersion(&expected)
	const carryCurrentForward, updateTimestamp = true, false
	updated, err := fetchOptionalID(ctx, q, sqlPrimifUpdateDesiredGeneration,
		nettype.MAC(mac).HW(), canonical, desiredVersion, machineID.String(), expected,
		carryCurrentForward, nil, updateTimestamp)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, &InternalError{Message: fmt.Sprintf("failed to enrich desired boot interface for locked machine %s", machineID)}
	}
	if err := primifBumpMachineVersion(ctx, q, machineID, row.machineVersion); err != nil {
		return nil, err
	}
	return &configversion.Versioned[machinemodel.MachineBootInterfaceTarget]{Value: target, Version: desiredVersion}, nil
}
