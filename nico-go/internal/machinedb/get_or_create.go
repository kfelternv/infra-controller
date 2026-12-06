package machinedb

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Constraint names from machine_interface.rs.
const (
	sqlViolationOnePrimaryInterface = "one_primary_interface_per_machine"
	sqlViolationMaxOneAssociation   = "chk_max_one_association"
)

// ErrOnePrimaryInterface is DatabaseError::OnePrimaryInterface.
var ErrOnePrimaryInterface = errors.New("only one interface per machine can be marked as primary")

// ErrMaxOneInterfaceAssociation is DatabaseError::MaxOneInterfaceAssociation.
var ErrMaxOneInterfaceAssociation = errors.New("maximum one association per interface")

const sqlAssociateInterfaceWithMachine = "UPDATE machine_interfaces SET machine_id=$1, association_type=$2::association_type where id=$3::uuid RETURNING id"

// AssociateInterfaceWithMachine is
// machine_interface::associate_interface_with_machine
// (machine_interface.rs:488) for MachineInterfaceAssociation::Machine. The
// Switch and PowerShelf associations are not ported.
func AssociateInterfaceWithMachine(ctx context.Context, q Querier, interfaceID machinemodel.UUID, machineID machinemodel.MachineID) error {
	var id string
	err := q.QueryRowContext(ctx, sqlAssociateInterfaceWithMachine, machineID.String(), "Machine", interfaceID.String()).Scan(&id)
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.ConstraintName {
		case sqlViolationOnePrimaryInterface:
			return ErrOnePrimaryInterface
		case sqlViolationMaxOneAssociation:
			return ErrMaxOneInterfaceAssociation
		}
	}
	return queryErr(sqlAssociateInterfaceWithMachine, err)
}

// GetOrCreate is machine::get_or_create (machine.rs:172): find the machine
// with the stable id, or create it in the Created state, and associate the
// interface with it. An interface already associated with another machine,
// or with a machine that does not exist, is an error.
func GetOrCreate(ctx context.Context, q Querier, pools DpuPools, stableMachineID machinemodel.MachineID, iface machinemodel.MachineInterfaceSnapshot) (*machinemodel.Machine, error) {
	existing, err := FindOne(ctx, q, stableMachineID, MachineSearchConfig{})
	if err != nil {
		return nil, err
	}
	if iface.MachineID != nil {
		if *iface.MachineID != stableMachineID {
			return nil, &InternalError{Message: fmt.Sprintf(
				"Database inconsistency: MachineId %s on interface %s does not match stable machine ID %s which now uses this interface",
				iface.MachineID, iface.ID, stableMachineID)}
		}
		if existing == nil {
			return nil, &NotFoundError{Kind: "machine", ID: iface.MachineID.String()}
		}
	}

	machine := existing
	if machine == nil {
		machine, err = Create(ctx, q, pools, stableMachineID, machinemodel.ManagedHostStateCreated{}, nil, machinemodel.CurrentStateModelVersion)
		if err != nil {
			return nil, err
		}
	}
	if err := AssociateInterfaceWithMachine(ctx, q, iface.ID, machine.ID); err != nil {
		return nil, err
	}
	return machine, nil
}
