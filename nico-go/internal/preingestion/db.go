package preingestion

// Core SQL on tables other than explored_endpoints that the preingestion
// manager reads. Each query is Core's text.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// machineInterfaceFindByIPQuery is db::machine_interface::find_by_ip:
// `machine_interface_snapshot_query!()` and the address join.
const machineInterfaceFindByIPQuery = `
    SELECT
        mi.id, mi.attached_dpu_machine_id, mi.machine_id, mi.segment_id,
        mi.domain_id, mi.hostname, mi.interface_type, mi.mac_address, mi.boot_interface_id,
        mi.primary_interface, mi.created, mi.last_dhcp, mi.power_shelf_id, mi.switch_id,
        mi.association_type,
        COALESCE(addresses_agg.json, '[]'::json) AS addresses,
        COALESCE(vendors_agg.json, '[]'::json) AS vendors,
        ns.network_segment_type
    FROM machine_interfaces mi
    JOIN network_segments ns ON ns.id = mi.segment_id
    LEFT JOIN LATERAL (
        SELECT a.interface_id,
            json_agg(a.address) AS json
        FROM machine_interface_addresses a
        WHERE a.interface_id = mi.id
        GROUP BY a.interface_id
    ) AS addresses_agg ON true
    LEFT JOIN LATERAL (
        SELECT d.machine_interface_id,
            json_agg(d.vendor_string) AS json
        FROM dhcp_entries d
        WHERE d.machine_interface_id = mi.id
        GROUP BY d.machine_interface_id
    ) AS vendors_agg ON true INNER JOIN machine_interface_addresses mia on mia.interface_id=mi.id
        WHERE mia.address = $1::inet`

// findInterfaceMacByIP is db::machine_interface::find_by_ip(ip).mac_address:
// the query returns the whole interface snapshot; only its MAC is used here.
func findInterfaceMacByIP(ctx context.Context, q exploredb.Querier, ip netip.Addr) (mac nettype.MAC, found bool, err error) {
	rows, err := q.QueryContext(ctx, machineInterfaceFindByIPQuery, ip)
	if err != nil {
		return mac, false, &exploredb.QueryError{Query: machineInterfaceFindByIPQuery, Err: err}
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return mac, false, &exploredb.QueryError{Query: machineInterfaceFindByIPQuery, Err: err}
		}
		return mac, false, nil
	}
	columns, err := rows.Columns()
	if err != nil {
		return mac, false, &exploredb.QueryError{Query: machineInterfaceFindByIPQuery, Err: err}
	}
	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	macIndex := -1
	for i, name := range columns {
		dest[i] = &values[i]
		if name == "mac_address" {
			macIndex = i
		}
	}
	if macIndex < 0 {
		return mac, false, &exploredb.QueryError{Query: machineInterfaceFindByIPQuery, Err: errors.New("no mac_address column")}
	}
	if err := rows.Scan(dest...); err != nil {
		return mac, false, &exploredb.QueryError{Query: machineInterfaceFindByIPQuery, Err: err}
	}
	mac, err = nettype.ParseMAC(string(values[macIndex]))
	if err != nil {
		return mac, false, &exploredb.QueryError{Query: machineInterfaceFindByIPQuery, Err: err}
	}
	return mac, true, nil
}

// findMachineIDByBmcIP is db::machine_topology::find_machine_id_by_bmc_ip.
func findMachineIDByBmcIP(ctx context.Context, q exploredb.Querier, address netip.Addr) (machineID string, found bool, err error) {
	const query = `
        SELECT mi.machine_id
        FROM machine_interfaces mi
        JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
        WHERE mi.interface_type = 'Bmc'
            AND mi.machine_id IS NOT NULL
            AND mia.address = $1
    `
	err = q.QueryRowContext(ctx, query, address).Scan(&machineID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, &exploredb.QueryError{Query: query, Err: err}
	}
	return machineID, true, nil
}

// listHostFirmwareConfigs is db::host_firmware_config::list_configs.
func listHostFirmwareConfigs(ctx context.Context, q exploredb.Querier) ([]HostFirmwareConfig, error) {
	const query = `
        SELECT vendor, model, config, created_at, updated_at
        FROM host_firmware_config
        ORDER BY vendor, lower(model)
    `
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, &exploredb.QueryError{Query: query, Err: err}
	}
	defer rows.Close()
	var configs []HostFirmwareConfig
	for rows.Next() {
		var vendor, model string
		var config []byte
		var createdAt, updatedAt sql.NullTime
		if err := rows.Scan(&vendor, &model, &config, &createdAt, &updatedAt); err != nil {
			return nil, &exploredb.QueryError{Query: query, Err: err}
		}
		var parsed HostFirmwareConfig
		if err := parsed.UnmarshalJSON(config); err != nil {
			return nil, &exploredb.QueryError{Query: query, Err: fmt.Errorf("host_firmware_config %s/%s: %w", vendor, model, err)}
		}
		configs = append(configs, parsed)
	}
	if err := rows.Err(); err != nil {
		return nil, &exploredb.QueryError{Query: query, Err: err}
	}
	return configs, nil
}

// findSwitchIDByBmcMac is db::switch::find_switch_id_by_bmc_mac.
func findSwitchIDByBmcMac(ctx context.Context, q exploredb.Querier, mac nettype.MAC) (switchID string, found bool, err error) {
	const query = `
        SELECT id
        FROM switches
        WHERE bmc_mac_address = $1::macaddr
            AND deleted IS NULL
    `
	err = q.QueryRowContext(ctx, query, mac.HW()).Scan(&switchID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, &exploredb.QueryError{Query: "switch::find_switch_id_by_bmc_mac", Err: err}
	}
	return switchID, true, nil
}
