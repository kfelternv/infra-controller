package machinecreator

import (
	"context"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// findInterfaceByIP is `machine_interface::find_by_ip` (None when no
// interface holds the address).
func findInterfaceByIP(ctx context.Context, q Querier, ip netip.Addr) (*ifaceSnap, error) {
	return interfaceByIP(ctx, q, ip)
}

// setInterfaceBootInterfaceID is `machine_interface::set_boot_interface_id`.
func setInterfaceBootInterfaceID(ctx context.Context, q Querier, mac nettype.MAC, bootInterfaceID string) error {
	if err := setBootInterfaceID(ctx, q, mac, bootInterfaceID); err != nil {
		return queryErr("UPDATE machine_interfaces SET boot_interface_id=$1 WHERE mac_address=$2 AND boot_interface_id IS DISTINCT FROM $1", err)
	}
	return nil
}

// setPredictedBootInterfaceID is
// `predicted_machine_interface::set_boot_interface_id`.
func setPredictedBootInterfaceID(ctx context.Context, q Querier, mac nettype.MAC, bootInterfaceID string) error {
	query := "UPDATE predicted_machine_interfaces SET boot_interface_id = $1 " +
		"WHERE mac_address = $2 AND boot_interface_id IS DISTINCT FROM $1"
	if _, err := q.ExecContext(ctx, query, bootInterfaceID, mac.HW()); err != nil {
		return queryErr(query, err)
	}
	return nil
}
