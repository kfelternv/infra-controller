package siteexplorer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The queries in this file are the ones the site explorer runs on tables
// other than `explored_endpoints` and `bmc_suppressions` (those are in
// package exploredb). Each is Core's SQL text with Core's parameters.

var pgTypes = pgtype.NewMap()

func queryErr(query string, err error) error {
	return &exploredb.QueryError{Query: query, Err: err}
}

func nullStr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

func nullAddr(s sql.NullString) (*netip.Addr, error) {
	if !s.Valid {
		return nil, nil
	}
	a, err := nettype.DBIP(s.String)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func hwList(macs []nettype.MAC) []net.HardwareAddr {
	out := make([]net.HardwareAddr, len(macs))
	for i, m := range macs {
		out[i] = m.HW()
	}
	return out
}

// listSegmentIDs is `network_segment::list_segment_ids(Some(segment_type))`.
func listSegmentIDs(ctx context.Context, q exploredb.Querier, segmentType string) (map[string]struct{}, error) {
	query := "SELECT id FROM network_segments where network_segment_type=$1"
	rows, err := q.QueryContext(ctx, query, segmentType)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, queryErr(query, err)
		}
		out[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// selectExpectedMachine is `select_expected_machine!("")`.
const selectExpectedMachine = "SELECT id, bmc_mac_address, bmc_username, bmc_password, serial_number, " +
	"fallback_dpu_serial_numbers, metadata_name, metadata_description, metadata_labels, " +
	"sku_id, host_nics, rack_id, default_pause_ingestion_and_poweron, dpf_enabled, " +
	"bmc_ip_address, bmc_retain_credentials, dpu_mode, bmc_ip_allocation, " +
	"host_lifecycle_profile, server_name, " +
	"(SELECT COALESCE(json_agg(json_build_object(" +
	"'dpu_oob_net0_mac_address', r.dpu_oob_net0_mac_address, " +
	"'loopback_ipv4', host(r.loopback_ipv4), " +
	"'loopback_ipv6', host(r.loopback_ipv6)) ORDER BY r.dpu_oob_net0_mac_address), '[]'::json) " +
	"FROM expected_dpu_loopback_reservations r " +
	"WHERE r.host_bmc_mac_address = expected_machines.bmc_mac_address) AS dpu_loopback_reservations " +
	"FROM expected_machines "

func indexOf(names []string, s string) int {
	for i, n := range names {
		if n == s {
			return i
		}
	}
	return -1
}

// expectedInterfaceJSON is the serde layout of `ExpectedInterface` in
// `expected_machines.host_nics`.
type expectedInterfaceJSON struct {
	MacAddress         *string `json:"mac_address"`
	PhysicalIfname     *string `json:"physical_ifname"`
	LogicalIfname      *string `json:"logical_ifname"`
	Role               *string `json:"role"`
	IPAllocation       *string `json:"ip_allocation"`
	NetworkSegmentType *string `json:"network_segment_type"`
	NicType            *string `json:"nic_type"`
	FixedIP            *string `json:"fixed_ip"`
	FixedMask          *string `json:"fixed_mask"`
	FixedGateway       *string `json:"fixed_gateway"`
	Primary            *bool   `json:"primary"`
}

func (j *expectedInterfaceJSON) toModel() (ExpectedInterface, error) {
	i := ExpectedInterface{PhysicalIfname: j.PhysicalIfname, LogicalIfname: j.LogicalIfname,
		NetworkSegmentType: j.NetworkSegmentType, NicType: j.NicType, FixedMask: j.FixedMask, Primary: j.Primary}
	if j.MacAddress != nil {
		m, err := nettype.ParseMAC(*j.MacAddress)
		if err != nil {
			return i, err
		}
		i.MacAddress = &m
	}
	if j.Role != nil {
		k := indexOf(expectedInterfaceRoleNames, *j.Role)
		if k < 0 {
			return i, fmt.Errorf("unknown role %q", *j.Role)
		}
		i.Role = ExpectedInterfaceRole(k)
	}
	if j.IPAllocation != nil {
		k := indexOf(ipAllocationNames, *j.IPAllocation)
		if k < 1 {
			return i, fmt.Errorf("unknown ip_allocation %q", *j.IPAllocation)
		}
		i.IPAllocation = IPAllocation(k)
	}
	for _, f := range []struct {
		src *string
		dst **netip.Addr
	}{{j.FixedIP, &i.FixedIP}, {j.FixedGateway, &i.FixedGateway}} {
		if f.src == nil {
			continue
		}
		a, err := netip.ParseAddr(*f.src)
		if err != nil {
			return i, fmt.Errorf("invalid IP %q", *f.src)
		}
		*f.dst = &a
	}
	return i, nil
}

// findAllExpectedMachines is `expected_machine::find_all`. Each DPU loopback
// reservation is appended as a DpuLoopback interface with a Fixed address, as
// `FromRow for ExpectedMachine` does.
func findAllExpectedMachines(ctx context.Context, q exploredb.Querier) ([]ExpectedMachine, error) {
	query := selectExpectedMachine
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []ExpectedMachine
	for rows.Next() {
		var (
			m                               ExpectedMachine
			id, sku, rack, bmcIP, server    sql.NullString
			bmcMAC, dpuMode, alloc          string
			labels, nics, lifecycle, loopbk []byte
			pause, retain, dpf              sql.NullBool
			serials                         pgtype.FlatArray[string]
		)
		if err := rows.Scan(&id, &bmcMAC, &m.BmcUsername, &m.BmcPassword, &m.SerialNumber, pgTypes.SQLScanner(&serials),
			&m.MetadataName, &m.MetadataDescription, &labels, &sku, &nics, &rack, &pause, &dpf, &bmcIP,
			&retain, &dpuMode, &alloc, &lifecycle, &server, &loopbk); err != nil {
			return nil, queryErr(query, err)
		}
		if m.BmcMacAddress, err = nettype.ParseMAC(bmcMAC); err != nil {
			return nil, queryErr(query, err)
		}
		m.ID, m.SkuID, m.RackID, m.ServerName = nullStr(id), nullStr(sku), nullStr(rack), nullStr(server)
		m.FallbackDpuSerialNumbers = []string(serials)
		if pause.Valid {
			m.DefaultPauseIngestionAndPoweron = &pause.Bool
		}
		if retain.Valid {
			m.BmcRetainCredentials = &retain.Bool
		}
		if dpf.Valid {
			m.DpfEnabled = &dpf.Bool
		}
		if m.BmcIPAddress, err = nullAddr(bmcIP); err != nil {
			return nil, queryErr(query, err)
		}
		if err := json.Unmarshal(labels, &m.MetadataLabels); err != nil {
			return nil, queryErr(query, fmt.Errorf("column metadata_labels: %w", err))
		}
		m.DpuMode = dpuMode
		k := indexOf(bmcIPAllocationNames, alloc)
		if k < 0 {
			return nil, queryErr(query, fmt.Errorf("unknown bmc_ip_allocation %q", alloc))
		}
		m.BmcIPAllocation = BmcIPAllocation(k)
		m.HostLifecycleProfile = json.RawMessage(lifecycle)
		var js []expectedInterfaceJSON
		if err := json.Unmarshal(nics, &js); err != nil {
			return nil, queryErr(query, fmt.Errorf("column host_nics: %w", err))
		}
		for i := range js {
			n, err := js[i].toModel()
			if err != nil {
				return nil, queryErr(query, fmt.Errorf("column host_nics: %w", err))
			}
			m.Interfaces = append(m.Interfaces, n)
		}
		var reservations []struct {
			MAC string  `json:"dpu_oob_net0_mac_address"`
			V4  *string `json:"loopback_ipv4"`
			V6  *string `json:"loopback_ipv6"`
		}
		if err := json.Unmarshal(loopbk, &reservations); err != nil {
			return nil, queryErr(query, fmt.Errorf("column dpu_loopback_reservations: %w", err))
		}
		for _, r := range reservations {
			mac, err := nettype.ParseMAC(r.MAC)
			if err != nil {
				return nil, queryErr(query, err)
			}
			for _, v := range []*string{r.V4, r.V6} {
				if v == nil {
					continue
				}
				a, err := nettype.DBIP(*v)
				if err != nil {
					return nil, queryErr(query, err)
				}
				mm := mac
				m.Interfaces = append(m.Interfaces, ExpectedInterface{MacAddress: &mm, Role: RoleDpuLoopback,
					IPAllocation: AllocFixed, FixedIP: &a})
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// expectedSwitchColumns is EXPECTED_SWITCH_COLUMNS.
const expectedSwitchColumns = `expected_switch_id, bmc_mac_address, bmc_username, bmc_password, serial_number,
        bmc_ip_address, metadata_name, metadata_description, metadata_labels, rack_id,
        nvos_username, nvos_password, bmc_retain_credentials, nvos_ip_address,
        COALESCE((
            SELECT jsonb_agg(
                       jsonb_build_object('mac_address', i.mac_address, 'is_primary', i.is_primary)
                       ORDER BY i.is_primary DESC, i.mac_address)
            FROM expected_switch_nvos_interfaces i
            WHERE i.bmc_mac_address = expected_switches.bmc_mac_address
        ), '[]'::jsonb) AS nvos_interfaces`

// findAllExpectedSwitches is `expected_switch::find_all`.
func findAllExpectedSwitches(ctx context.Context, q exploredb.Querier) ([]ExpectedSwitch, error) {
	query := "SELECT " + expectedSwitchColumns + " FROM expected_switches"
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []ExpectedSwitch
	for rows.Next() {
		var (
			s                                  ExpectedSwitch
			id, bmcIP, rack, nvosUser, nvosPwd sql.NullString
			nvosIP                             sql.NullString
			bmcMAC                             string
			labels, nvos                       []byte
			retain                             sql.NullBool
		)
		if err := rows.Scan(&id, &bmcMAC, &s.BmcUsername, &s.BmcPassword, &s.SerialNumber,
			&bmcIP, &s.MetadataName, &s.MetadataDescription, &labels, &rack,
			&nvosUser, &nvosPwd, &retain, &nvosIP, &nvos); err != nil {
			return nil, queryErr(query, err)
		}
		if s.BmcMacAddress, err = nettype.ParseMAC(bmcMAC); err != nil {
			return nil, queryErr(query, err)
		}
		s.ExpectedSwitchID, s.RackID = nullStr(id), nullStr(rack)
		s.NvosUsername, s.NvosPassword = nullStr(nvosUser), nullStr(nvosPwd)
		if retain.Valid {
			s.BmcRetainCredentials = &retain.Bool
		}
		if s.BmcIPAddress, err = nullAddr(bmcIP); err != nil {
			return nil, queryErr(query, err)
		}
		if s.NvosIPAddress, err = nullAddr(nvosIP); err != nil {
			return nil, queryErr(query, err)
		}
		if err := json.Unmarshal(labels, &s.MetadataLabels); err != nil {
			return nil, queryErr(query, fmt.Errorf("column metadata_labels: %w", err))
		}
		var interfaces []struct {
			MAC       string `json:"mac_address"`
			IsPrimary bool   `json:"is_primary"`
		}
		if err := json.Unmarshal(nvos, &interfaces); err != nil {
			return nil, queryErr(query, fmt.Errorf("column nvos_interfaces: %w", err))
		}
		for _, i := range interfaces {
			mac, err := nettype.ParseMAC(i.MAC)
			if err != nil {
				return nil, queryErr(query, err)
			}
			s.NvosInterfaces = append(s.NvosInterfaces, ExpectedNvosInterface{MacAddress: mac, IsPrimary: i.IsPrimary})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findAllExpectedPowerShelves is `expected_power_shelf::find_all`.
func findAllExpectedPowerShelves(ctx context.Context, q exploredb.Querier) ([]ExpectedPowerShelf, error) {
	query := `SELECT expected_power_shelf_id, bmc_mac_address, bmc_username, bmc_password,
        serial_number, bmc_ip_address, metadata_name, metadata_description,
        metadata_labels, rack_id, bmc_retain_credentials
        FROM expected_power_shelves`
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []ExpectedPowerShelf
	for rows.Next() {
		var (
			s               ExpectedPowerShelf
			id, bmcIP, rack sql.NullString
			bmcMAC          string
			labels          []byte
			retain          sql.NullBool
		)
		if err := rows.Scan(&id, &bmcMAC, &s.BmcUsername, &s.BmcPassword,
			&s.SerialNumber, &bmcIP, &s.MetadataName, &s.MetadataDescription,
			&labels, &rack, &retain); err != nil {
			return nil, queryErr(query, err)
		}
		if s.BmcMacAddress, err = nettype.ParseMAC(bmcMAC); err != nil {
			return nil, queryErr(query, err)
		}
		s.ExpectedPowerShelfID, s.RackID = nullStr(id), nullStr(rack)
		if retain.Valid {
			s.BmcRetainCredentials = &retain.Bool
		}
		if s.BmcIPAddress, err = nullAddr(bmcIP); err != nil {
			return nil, queryErr(query, err)
		}
		if err := json.Unmarshal(labels, &s.MetadataLabels); err != nil {
			return nil, queryErr(query, fmt.Errorf("column metadata_labels: %w", err))
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findSkuDeviceTypes is `sku::find(sku_ids)` reduced to what the site
// explorer reads from the rows: each SKU's device type. The column list is
// `Sku::db_table_columns()`.
func findSkuDeviceTypes(ctx context.Context, q exploredb.Querier, skuIDs []string) (map[string]*string, error) {
	out := map[string]*string{}
	if len(skuIDs) == 0 {
		return out, nil
	}
	query := "SELECT schema_version, id, description, created, updated, components, device_type FROM machine_skus WHERE id=ANY($1)"
	rows, err := q.QueryContext(ctx, query, skuIDs)
	if err != nil {
		return nil, queryErr("find skus", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			schemaVersion           int64
			id                      string
			description, deviceType sql.NullString
			created                 time.Time
			updated                 sql.NullTime
			components              []byte
		)
		if err := rows.Scan(&schemaVersion, &id, &description, &created, &updated, &components, &deviceType); err != nil {
			return nil, queryErr("find skus", err)
		}
		out[id] = nullStr(deviceType)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr("find skus", err)
	}
	return out, nil
}

// machineInterfaceSnapshotQuery is `machine_interface_snapshot_query!()`.
const machineInterfaceSnapshotQuery = `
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
    ) AS vendors_agg ON true`

func scanMachineInterfaces(rows *sql.Rows, query string) ([]MachineInterface, error) {
	defer rows.Close()
	var out []MachineInterface
	for rows.Next() {
		var (
			i                                     MachineInterface
			dpu, machine, domain, boot, shelf, sw sql.NullString
			association, interfaceType, segType   sql.NullString
			macText                               string
			addresses, vendors                    []byte
			lastDhcp                              sql.NullTime
		)
		if err := rows.Scan(&i.ID, &dpu, &machine, &i.SegmentID, &domain, &i.Hostname, &interfaceType, &macText,
			&boot, &i.PrimaryInterface, &i.Created, &lastDhcp, &shelf, &sw, &association, &addresses, &vendors,
			&segType); err != nil {
			return nil, queryErr(query, err)
		}
		i.AttachedDpuMachineID, i.MachineID, i.DomainID = nullStr(dpu), nullStr(machine), nullStr(domain)
		i.BootInterfaceID, i.PowerShelfID, i.SwitchID = nullStr(boot), nullStr(shelf), nullStr(sw)
		i.AssociationType, i.NetworkSegmentType = nullStr(association), nullStr(segType)
		i.InterfaceType = interfaceType.String
		if lastDhcp.Valid {
			t := lastDhcp.Time.UTC()
			i.LastDhcp = &t
		}
		var err error
		if i.MacAddress, err = nettype.ParseMAC(macText); err != nil {
			return nil, queryErr(query, err)
		}
		var list []string
		if err := json.Unmarshal(addresses, &list); err != nil {
			return nil, queryErr(query, fmt.Errorf("column addresses: %w", err))
		}
		for _, s := range list {
			a, err := nettype.DBIP(s)
			if err != nil {
				return nil, queryErr(query, err)
			}
			i.Addresses = append(i.Addresses, a)
		}
		var vendorList []*string
		if err := json.Unmarshal(vendors, &vendorList); err != nil {
			return nil, queryErr(query, fmt.Errorf("column vendors: %w", err))
		}
		for _, v := range vendorList {
			if v != nil {
				i.Vendors = append(i.Vendors, *v)
			}
		}
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findAllMachineInterfaces is `machine_interface::find_all`.
func findAllMachineInterfaces(ctx context.Context, q exploredb.Querier) ([]MachineInterface, error) {
	query := machineInterfaceSnapshotQuery
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr(query, err)
	}
	return scanMachineInterfaces(rows, query)
}

// findMachineInterfacesByIPs is `machine_interface::find_by_ips`: the
// interfaces holding any of ips, keyed by the requested address.
func findMachineInterfacesByIPs(ctx context.Context, q exploredb.Querier, ips []netip.Addr) (map[netip.Addr]*MachineInterface, error) {
	query := machineInterfaceSnapshotQuery + ` INNER JOIN machine_interface_addresses mia on mia.interface_id=mi.id
        WHERE mia.address = ANY($1::inet[])`
	if ips == nil {
		ips = []netip.Addr{}
	}
	rows, err := q.QueryContext(ctx, query, ips)
	if err != nil {
		return nil, queryErr(query, err)
	}
	snapshots, err := scanMachineInterfaces(rows, query)
	if err != nil {
		return nil, err
	}
	requested := make(map[netip.Addr]struct{}, len(ips))
	for _, ip := range ips {
		requested[ip] = struct{}{}
	}
	byIP := make(map[netip.Addr]*MachineInterface, len(snapshots))
	for i := range snapshots {
		for _, address := range snapshots[i].Addresses {
			if _, ok := requested[address]; ok {
				byIP[address] = &snapshots[i]
			}
		}
	}
	return byIP, nil
}

// findMachineInterfaceByIP is `machine_interface::find_by_ip`: the first
// interface holding ip, or nil.
func findMachineInterfaceByIP(ctx context.Context, q exploredb.Querier, ip netip.Addr) (*MachineInterface, error) {
	query := machineInterfaceSnapshotQuery + ` INNER JOIN machine_interface_addresses mia on mia.interface_id=mi.id
        WHERE mia.address = $1::inet`
	rows, err := q.QueryContext(ctx, query, ip)
	if err != nil {
		return nil, queryErr(query, err)
	}
	snapshots, err := scanMachineInterfaces(rows, query)
	if err != nil || len(snapshots) == 0 {
		return nil, err
	}
	return &snapshots[0], nil
}

// isBmcIngested is `machine_interface::is_bmc_ingested`. Core binds the
// address as text.
func isBmcIngested(ctx context.Context, q exploredb.Querier, address netip.Addr) (bool, error) {
	query := `SELECT EXISTS (
        SELECT 1 FROM machine_interfaces mi
        JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
        WHERE mi.interface_type = 'Bmc'
          AND (mi.machine_id IS NOT NULL OR mi.switch_id IS NOT NULL OR mi.power_shelf_id IS NOT NULL)
          AND mia.address = $1::inet
    )`
	var ingested bool
	if err := q.QueryRowContext(ctx, query, address.String()).Scan(&ingested); err != nil {
		return false, queryErr(query, err)
	}
	return ingested, nil
}

// lookupBmcIPByMacAddress is `machine_interface::lookup_bmc_ip_by_mac_address`.
func lookupBmcIPByMacAddress(ctx context.Context, q exploredb.Querier, mac nettype.MAC) ([]netip.Addr, error) {
	query := `SELECT mia.address FROM machine_interfaces mi
        INNER JOIN machine_interface_addresses mia ON (mia.interface_id = mi.id)
        WHERE mi.mac_address = $1`
	rows, err := q.QueryContext(ctx, query, mac.HW())
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []netip.Addr
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, queryErr(query, err)
		}
		a, err := nettype.DBIP(s)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// detachedMacs is `dpf_bmc_rotation::detached_macs`.
func detachedMacs(ctx context.Context, q exploredb.Querier, macs []nettype.MAC) (map[nettype.MAC]struct{}, error) {
	query := "SELECT device_mac FROM dpf_bmc_rotation_recovery " +
		"WHERE device_mac = ANY($1) AND detached"
	rows, err := q.QueryContext(ctx, query, hwList(macs))
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := map[nettype.MAC]struct{}{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, queryErr(query, err)
		}
		mac, err := nettype.ParseMAC(s)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out[mac] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// findMachineIDByBmcIP is `machine_topology::find_machine_id_by_bmc_ip`
// (`machine::find_id_by_bmc_ip`). The ID is nil when no machine owns the BMC.
func findMachineIDByBmcIP(ctx context.Context, q exploredb.Querier, address netip.Addr) (*string, error) {
	query := `
        SELECT mi.machine_id
        FROM machine_interfaces mi
        JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
        WHERE mi.interface_type = 'Bmc'
            AND mi.machine_id IS NOT NULL
            AND mia.address = $1
    `
	var id string
	err := q.QueryRowContext(ctx, query, address).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, queryErr(query, err)
	}
	return &id, nil
}

func jsonString(s string) (string, error) {
	b, err := explorermodel.Marshal(s)
	return string(b), err
}

// updateFirmwareVersionByMachineID is
// `machine_topology::update_firmware_version_by_machine_id`. The versions are
// bound as JSON strings.
func updateFirmwareVersionByMachineID(ctx context.Context, q exploredb.Querier, machineID, bmcVersion, biosVersion string) error {
	// The IS NOT NULL checks that we're not partially creating stuff under an Option when adding a bios_version.
	query := `UPDATE machine_topologies mt SET topology =
                        jsonb_set(jsonb_set(topology, '{bmc_info}',
                            jsonb_set(topology->'bmc_info', '{firmware_version}', $2)),
                            '{discovery_data}',
                                 jsonb_set(topology->'discovery_data', '{Info}',
                                            jsonb_set(topology->'discovery_data'->'Info', '{dmi_data}',
                                                         jsonb_set(topology->'discovery_data'->'Info'->'dmi_data', '{bios_version}', $3))
                        ))
                    WHERE mt.machine_id = $1
                        AND topology->'discovery_data'->'Info'->'dmi_data'->'bios_version' IS NOT NULL;`
	bmc, err := jsonString(bmcVersion)
	if err != nil {
		return queryErr(query, err)
	}
	bios, err := jsonString(biosVersion)
	if err != nil {
		return queryErr(query, err)
	}
	if _, err := q.ExecContext(ctx, query, machineID, bmc, bios); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// recordHardwareClassAttesters is `hardware_class_attesters::record`: true
// when the attester set is new for the hardware class.
func recordHardwareClassAttesters(ctx context.Context, q exploredb.Querier, hardwareClass string, attesters explorermodel.AttesterSet) (bool, error) {
	query := `
        INSERT INTO hardware_class_attesters (hardware_class, attester_digest, attester_ids)
        VALUES ($1, $2, $3::jsonb)
        ON CONFLICT (hardware_class, attester_digest) DO NOTHING
    `
	ids := attesters.IDs
	if ids == nil {
		ids = []string{}
	}
	encoded, err := explorermodel.Marshal(ids)
	if err != nil {
		return false, queryErr(query, err)
	}
	res, err := q.ExecContext(ctx, query, hardwareClass, attesters.Digest, string(encoded))
	if err != nil {
		return false, queryErr(query, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, queryErr(query, err)
	}
	return n > 0, nil
}

// lastRunID is LAST_RUN_ID: the single row of `site_explorer_run_status`.
const lastRunID int16 = 1

// upsertRunStatus is `site_explorer_run_status::upsert` inside the
// transaction `record_last_run_result` opens for it.
//
// Core's sqlx binds carry their types, which is what lets Postgres resolve
// $3 in both the column list and the CASE expressions. database/sql through
// pgx prepares with untyped parameters, and Postgres then rejects this
// statement with "inconsistent types deduced for parameter $3". To keep
// Core's SQL text the statement is prepared on the pgx connection with the
// parameter types sqlx sends: int2, timestamptz, timestamptz, bool, text,
// text, int8, int8, int8, timestamptz, timestamptz.
func upsertRunStatus(ctx context.Context, pool *sql.DB, lastRun *explorermodel.SiteExplorerLastRun) error {
	query := `INSERT INTO site_explorer_run_status (
    id,
    started_at,
    finished_at,
    success,
    error,
    failure_category,
    endpoint_explorations,
    endpoint_explorations_success,
    endpoint_explorations_failed,
    last_successful_finished_at,
    last_failed_finished_at
)
VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9,
    CASE WHEN $4 THEN $3 ELSE $10 END,
    CASE WHEN NOT $4 THEN $3 ELSE $11 END
)
ON CONFLICT (id) DO UPDATE SET
    started_at = EXCLUDED.started_at,
    finished_at = EXCLUDED.finished_at,
    success = EXCLUDED.success,
    error = EXCLUDED.error,
    failure_category = EXCLUDED.failure_category,
    endpoint_explorations = EXCLUDED.endpoint_explorations,
    endpoint_explorations_success = EXCLUDED.endpoint_explorations_success,
    endpoint_explorations_failed = EXCLUDED.endpoint_explorations_failed,
    last_successful_finished_at = CASE
        WHEN EXCLUDED.success THEN EXCLUDED.finished_at
        ELSE COALESCE(
            EXCLUDED.last_successful_finished_at,
            site_explorer_run_status.last_successful_finished_at
        )
    END,
    last_failed_finished_at = CASE
        WHEN NOT EXCLUDED.success THEN EXCLUDED.finished_at
        ELSE COALESCE(
            EXCLUDED.last_failed_finished_at,
            site_explorer_run_status.last_failed_finished_at
        )
    END`
	optTime := func(t *time.Time) any {
		if t == nil {
			return nil
		}
		return *t
	}
	optStr := func(s *string) any {
		if s == nil {
			return nil
		}
		return *s
	}
	params := []struct {
		oid   uint32
		value any
	}{
		{pgtype.Int2OID, lastRunID},
		{pgtype.TimestamptzOID, lastRun.StartedAt},
		{pgtype.TimestamptzOID, lastRun.FinishedAt},
		{pgtype.BoolOID, lastRun.Success},
		{pgtype.TextOID, optStr(lastRun.Error)},
		{pgtype.TextOID, optStr(lastRun.FailureCategory)},
		{pgtype.Int8OID, lastRun.EndpointExplorations},
		{pgtype.Int8OID, lastRun.EndpointExplorationsSuccess},
		{pgtype.Int8OID, lastRun.EndpointExplorationsFailed},
		{pgtype.TimestamptzOID, optTime(lastRun.LastSuccessfulFinishedAt)},
		{pgtype.TimestamptzOID, optTime(lastRun.LastFailedFinishedAt)},
	}
	oids := make([]uint32, len(params))
	values := make([][]byte, len(params))
	formats := make([]int16, len(params))
	for i, p := range params {
		oids[i] = p.oid
		formats[i] = pgtype.TextFormatCode
		if p.value == nil {
			continue
		}
		encoded, err := pgTypes.Encode(p.oid, pgtype.TextFormatCode, p.value, nil)
		if err != nil {
			return queryErr(query, err)
		}
		values[i] = encoded
	}

	conn, err := pool.Conn(ctx)
	if err != nil {
		return queryErr("BEGIN", err)
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		std, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return queryErr(query, fmt.Errorf("unsupported database driver connection %T", driverConn))
		}
		pg := std.Conn().PgConn()
		if _, err := pg.Exec(ctx, "BEGIN").ReadAll(); err != nil {
			return queryErr("BEGIN", err)
		}
		rollback := func() { _, _ = pg.Exec(context.WithoutCancel(ctx), "ROLLBACK").ReadAll() }
		if _, err := pg.Prepare(ctx, "", query, oids); err != nil {
			rollback()
			return queryErr(query, err)
		}
		if _, err := pg.ExecPrepared(ctx, "", values, formats, nil).Close(); err != nil {
			rollback()
			return queryErr(query, err)
		}
		if _, err := pg.Exec(ctx, "COMMIT").ReadAll(); err != nil {
			rollback()
			return queryErr("COMMIT", err)
		}
		return nil
	})
}

// machineAuditState is `SiteExplorerMachineAuditState`.
type machineAuditState struct {
	BmcIP                    netip.Addr
	MachineID                string
	SiteExplorerHealthReport *HealthReport
}

// findSiteExplorerMachineAuditStatesByBmcIPs is
// `machine::find_site_explorer_machine_audit_states_by_bmc_ips`.
func findSiteExplorerMachineAuditStatesByBmcIPs(ctx context.Context, q exploredb.Querier, bmcIPs []netip.Addr) ([]machineAuditState, error) {
	if len(bmcIPs) == 0 {
		return nil, nil
	}
	query := `
        SELECT
            mia.address AS bmc_ip,
            mi.machine_id,
            m.health_reports->'merges'->'site-explorer' AS site_explorer_health_report
        FROM machine_interfaces mi
        JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
        JOIN machines m ON m.id = mi.machine_id
        WHERE mi.interface_type = 'Bmc'
            AND mi.machine_id IS NOT NULL
            AND mia.address = ANY($1::inet[])
    `
	rows, err := q.QueryContext(ctx, query, bmcIPs)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []machineAuditState
	for rows.Next() {
		var (
			state  machineAuditState
			ip     string
			report []byte
		)
		if err := rows.Scan(&ip, &state.MachineID, &report); err != nil {
			return nil, queryErr(query, err)
		}
		if state.BmcIP, err = nettype.DBIP(ip); err != nil {
			return nil, queryErr(query, err)
		}
		if report != nil {
			var r HealthReport
			if err := r.UnmarshalJSON(report); err != nil {
				return nil, queryErr(query, fmt.Errorf("column site_explorer_health_report: %w", err))
			}
			state.SiteExplorerHealthReport = &r
		}
		out = append(out, state)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// updateSiteExplorerHealthReport is `machine::update_site_explorer_health_report`:
// a report without alerts removes the site explorer's merge entry
// (`health_report::remove_health_report`), any other report replaces it
// (`health_report::insert_health_report`). Both fetch exactly one row.
func updateSiteExplorerHealthReport(ctx context.Context, q exploredb.Querier, machineID string, report *HealthReport) error {
	path := []string{"merges", siteExplorerSource}
	var id string
	if len(report.Alerts) == 0 {
		query := "UPDATE machines SET health_reports = (health_reports #- $1) WHERE id = $2 RETURNING id"
		if err := q.QueryRowContext(ctx, query, path, machineID).Scan(&id); err != nil {
			return queryErr("remove machines health report", err)
		}
		return nil
	}
	stored := *report
	stored.Source = siteExplorerSource
	encoded, err := stored.MarshalJSON()
	if err != nil {
		return queryErr("insert machines health report", err)
	}
	query := `UPDATE machines SET health_reports = jsonb_set(
            coalesce(health_reports, '{"merges": {}}'::jsonb),
            $1, $2) WHERE id = $3 RETURNING id`
	if err := q.QueryRowContext(ctx, query, path, string(encoded), machineID).Scan(&id); err != nil {
		return queryErr("insert machines health report", err)
	}
	return nil
}

// deleteExpiredRetainedBootInterfaces is
// `retained_boot_interface::delete_expired` with a window.
func deleteExpiredRetainedBootInterfaces(ctx context.Context, q exploredb.Querier, window time.Duration) (int64, error) {
	query := "DELETE FROM retained_boot_interfaces " +
		"WHERE recorded_at <= NOW() - ($1::bigint * INTERVAL '1 second')"
	res, err := q.ExecContext(ctx, query, int64(window/time.Second))
	if err != nil {
		return 0, queryErr(query, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, queryErr(query, err)
	}
	return n, nil
}
