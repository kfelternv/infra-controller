package machinecreator

import (
	"context"
	"encoding/json"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/api-db/src/explored_managed_host.rs, and the two
// `explored_endpoints` statements steps 5-7 write.

// UpdateExploredManagedHosts is `explored_managed_host::update`: replace the
// table with the given hosts.
func UpdateExploredManagedHosts(ctx context.Context, q Querier, hosts []*explorermodel.ExploredManagedHost) error {
	query := `DELETE FROM explored_managed_hosts;`
	if _, err := q.ExecContext(ctx, query); err != nil {
		return queryErr(query, err)
	}
	for _, host := range hosts {
		query := `
            INSERT INTO explored_managed_hosts (host_bmc_ip, explored_dpus)
            VALUES ($1, $2)`
		dpus := host.Dpus
		if dpus == nil {
			dpus = []explorermodel.ExploredDpu{}
		}
		explored, err := json.Marshal(dpus)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, query, host.HostBmcIP, string(explored)); err != nil {
			return queryErr(query, err)
		}
	}
	return nil
}

func scanExploredManagedHosts(ctx context.Context, q Querier, op, query string, args ...any) ([]explorermodel.ExploredManagedHost, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	var out []explorermodel.ExploredManagedHost
	for rows.Next() {
		var ip, dpus string
		if err := rows.Scan(&ip, &dpus); err != nil {
			return nil, queryErr(op, err)
		}
		var host explorermodel.ExploredManagedHost
		if host.HostBmcIP, err = nettype.DBIP(ip); err != nil {
			return nil, queryErr(op, err)
		}
		if err := json.Unmarshal([]byte(dpus), &host.Dpus); err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, host)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// FindAllExploredManagedHosts is `explored_managed_host::find_all`.
func FindAllExploredManagedHosts(ctx context.Context, q Querier) ([]explorermodel.ExploredManagedHost, error) {
	return scanExploredManagedHosts(ctx, q, "explored_managed_hosts find_all",
		"SELECT host_bmc_ip, explored_dpus FROM explored_managed_hosts ORDER by host_bmc_ip ASC")
}

// FindExploredManagedHostsByIPs is `explored_managed_host::find_by_ips`.
func FindExploredManagedHostsByIPs(ctx context.Context, q Querier, ips []netip.Addr) ([]explorermodel.ExploredManagedHost, error) {
	return scanExploredManagedHosts(ctx, q, "explored_managed_hosts::find_by_ips",
		"SELECT host_bmc_ip, explored_dpus FROM explored_managed_hosts WHERE host_bmc_ip=ANY($1)", ips)
}

// FindExploredManagedHostIPs is `explored_managed_host::find_ips`.
func FindExploredManagedHostIPs(ctx context.Context, q Querier) ([]netip.Addr, error) {
	op := "explored_managed_hosts::find_ips"
	rows, err := q.QueryContext(ctx, "SELECT host_bmc_ip FROM explored_managed_hosts")
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	var out []netip.Addr
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, queryErr(op, err)
		}
		addr, err := nettype.DBIP(ip)
		if err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, addr)
	}
	return out, rows.Err()
}

// LockExploredManagedHostByBmcAddr is
// `explored_managed_host::lock_by_host_bmc_addr`.
func LockExploredManagedHostByBmcAddr(ctx context.Context, q Querier, addr netip.Addr) (bool, error) {
	query := "SELECT host_bmc_ip FROM explored_managed_hosts WHERE host_bmc_ip = $1 FOR UPDATE"
	rows, err := q.QueryContext(ctx, query, addr)
	if err != nil {
		return false, queryErr(query, err)
	}
	defer rows.Close()
	locked := false
	for rows.Next() {
		locked = true
	}
	if err := rows.Err(); err != nil {
		return false, queryErr(query, err)
	}
	return locked, nil
}

// DeleteExploredManagedHostByBmcAddr is
// `explored_managed_host::delete_by_host_bmc_addr`.
func DeleteExploredManagedHostByBmcAddr(ctx context.Context, q Querier, addr netip.Addr) error {
	query := "DELETE FROM explored_managed_hosts WHERE host_bmc_ip = $1"
	if _, err := q.ExecContext(ctx, query, addr); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// setLastRedfishPowercycle is `explored_endpoints::set_last_redfish_powercycle`.
func setLastRedfishPowercycle(ctx context.Context, q Querier, address netip.Addr) error {
	query := "UPDATE explored_endpoints SET last_redfish_powercycle=NOW() WHERE address = $1;"
	if _, err := q.ExecContext(ctx, query, address); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// setExploredEndpointBootInterface is `explored_endpoints::set_boot_interface`.
func setExploredEndpointBootInterface(ctx context.Context, q Querier, address netip.Addr, bootInterface *explorermodel.MachineBootInterface) error {
	query := "UPDATE explored_endpoints SET boot_interface_mac = $1, boot_interface_id = $2 WHERE address = $3"
	if _, err := q.ExecContext(ctx, query, bootInterface.MacAddress.HW(), bootInterface.InterfaceID, address); err != nil {
		return queryErr(query, err)
	}
	return nil
}
