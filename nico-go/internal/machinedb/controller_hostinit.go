package machinedb

import (
	"context"
	"database/sql"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Additions the HostInit states of the machine controller need.

// The column list is the one machinecreator uses for
// PredictedMachineInterface::db_table_columns().
const sqlPredictedMachineInterfacesByMachineID = "SELECT id, machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface FROM predicted_machine_interfaces WHERE machine_id=$1"

// FindPredictedMachineInterfacesByMachineID is
// predicted_machine_interface::find_by_machine_id
// (predicted_machine_interface.rs:136): the boot-interface candidates a
// host offers while it awaits its first DHCP lease.
func FindPredictedMachineInterfacesByMachineID(ctx context.Context, q Querier, machineID machinemodel.MachineID) ([]machinemodel.PredictedMachineInterface, error) {
	const query = sqlPredictedMachineInterfacesByMachineID
	rows, err := q.QueryContext(ctx, query, machineID.String())
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []machinemodel.PredictedMachineInterface
	for rows.Next() {
		var (
			p                 machinemodel.PredictedMachineInterface
			id, machine, mac  string
			segmentType       string
			bootInterfaceID   sql.NullString
			parsedMAC         nettype.MAC
			parsedSegmentType machinemodel.NetworkSegmentType
		)
		if err := rows.Scan(&id, &machine, &mac, &segmentType, &bootInterfaceID, &p.PrimaryInterface); err != nil {
			return nil, queryErr(query, err)
		}
		if parsedMAC, err = nettype.ParseMAC(mac); err != nil {
			return nil, queryErr(query, err)
		}
		if parsedSegmentType, err = machinemodel.NetworkSegmentTypeFromDB(segmentType); err != nil {
			return nil, queryErr(query, err)
		}
		p.ID, p.MachineID, p.MacAddress, p.ExpectedNetworkSegmentType = id, machine, machinemodel.MAC(parsedMAC), parsedSegmentType
		if bootInterfaceID.Valid {
			p.BootInterfaceID = &bootInterfaceID.String
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// BootInterfaceObservationNotApplicable is why mark_verified did not apply.
type BootInterfaceObservationNotApplicable string

const (
	// BootInterfaceObservationApplied: the verification was recorded.
	BootInterfaceObservationApplied BootInterfaceObservationNotApplicable = ""
	// BootInterfaceObservationTargetUnset: the host has no desired target.
	BootInterfaceObservationTargetUnset BootInterfaceObservationNotApplicable = "TargetUnset"
	// BootInterfaceObservationTargetMismatch: the desired target has another
	// version.
	BootInterfaceObservationTargetMismatch BootInterfaceObservationNotApplicable = "TargetMismatch"
)

// mark_verified (machine_desired_boot_interface.rs:1039).
const sqlMarkDesiredBootInterfaceVerified = `
        UPDATE machine_boot_interfaces
        SET verified_version = desired_version,
            observed_at = $1,
            assumed = false
        WHERE machine_id = $2
          AND desired_version = $3
        RETURNING machine_id
    `

const sqlDesiredBootInterfaceTargetExists = "SELECT EXISTS (SELECT 1 FROM machine_boot_interfaces WHERE machine_id = $1)"

// MarkDesiredBootInterfaceVerified is
// machine_desired_boot_interface::mark_verified
// (machine_desired_boot_interface.rs:1027): it locks the parent machine row,
// then records the desired version as verified when it still is
// expectedDesiredVersion. The result is BootInterfaceObservationApplied or
// the reason nothing was written. A missing machine is a NotFoundError.
func MarkDesiredBootInterfaceVerified(ctx context.Context, tx *sql.Tx, machineID machinemodel.HostMachineID, expectedDesiredVersion configversion.ConfigVersion, observedAt time.Time) (BootInterfaceObservationNotApplicable, error) {
	if _, err := primifLoadDesiredForUpdate(ctx, tx, machineID); err != nil {
		return "", err
	}
	updated, err := fetchOptionalID(ctx, tx, sqlMarkDesiredBootInterfaceVerified, observedAt, machineID.String(), expectedDesiredVersion.String())
	if err != nil {
		return "", err
	}
	if updated {
		return BootInterfaceObservationApplied, nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, sqlDesiredBootInterfaceTargetExists, machineID.String()).Scan(&exists); err != nil {
		return "", queryErr(sqlDesiredBootInterfaceTargetExists, err)
	}
	if exists {
		return BootInterfaceObservationTargetMismatch, nil
	}
	return BootInterfaceObservationTargetUnset, nil
}
