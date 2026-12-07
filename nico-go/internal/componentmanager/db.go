package componentmanager

// Core SQL the switch paths of the component manager, the switch state
// controller and the preingestion manager share. Each query is Core's text.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Querier is what *sql.DB, *sql.Tx and *sql.Conn have in common.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// QueryError is DatabaseError::query: the failing query (or Core's label for
// it) and the driver error.
type QueryError struct {
	Query string
	Err   error
}

func (e *QueryError) Error() string {
	return fmt.Sprintf("Database Error: %v query=%q", e.Err, e.Query)
}

func (e *QueryError) Unwrap() error { return e.Err }

// namedRows runs query and returns each row as column name -> value.
func namedRows(ctx context.Context, q Querier, label, query string, args ...any) ([]map[string]any, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, &QueryError{Query: label, Err: err}
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, &QueryError{Query: label, Err: err}
	}
	var out []map[string]any
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, &QueryError{Query: label, Err: err}
		}
		row := make(map[string]any, len(columns))
		for i, name := range columns {
			row[name] = values[i]
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, &QueryError{Query: label, Err: err}
	}
	return out, nil
}

// text is a text, macaddr, inet or json column as text; ok false is NULL.
func text(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, true
	case []byte:
		return string(t), true
	}
	return fmt.Sprint(v), true
}

func optText(v any) *string {
	s, ok := text(v)
	if !ok {
		return nil
	}
	return &s
}

func optMAC(v any) (*nettype.MAC, error) {
	s, ok := text(v)
	if !ok {
		return nil, nil
	}
	m, err := nettype.ParseMAC(s)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// optInet reads an inet column; the driver returns it as text, with a
// prefix length when it is not a host address.
func optInet(v any) (*netip.Addr, error) {
	s, ok := text(v)
	if !ok {
		return nil, nil
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	a, err := netip.ParseAddr(s)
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

// expectedSwitchColumns is expected_switch::EXPECTED_SWITCH_COLUMNS
// (crates/api-db/src/expected_switch.rs:44).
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

// ExpectedNvosInterface is model::expected_switch::ExpectedNvosInterface.
type ExpectedNvosInterface struct {
	MacAddress nettype.MAC
	IsPrimary  bool
}

// ExpectedSwitch is model::expected_switch::ExpectedSwitch, reduced to the
// fields the switch paths read.
type ExpectedSwitch struct {
	BmcMacAddress  nettype.MAC
	BmcUsername    string
	BmcPassword    string
	NvosUsername   *string
	NvosPassword   *string
	NvosInterfaces []ExpectedNvosInterface
}

// NvosMacAddresses is ExpectedSwitch::nvos_mac_addresses: every NVOS port,
// primary first, then by MAC.
func (e *ExpectedSwitch) NvosMacAddresses() []nettype.MAC {
	interfaces := append([]ExpectedNvosInterface(nil), e.NvosInterfaces...)
	sort.SliceStable(interfaces, func(i, j int) bool {
		a, b := interfaces[i], interfaces[j]
		if a.IsPrimary != b.IsPrimary {
			return a.IsPrimary
		}
		return string(a.MacAddress[:]) < string(b.MacAddress[:])
	})
	out := make([]nettype.MAC, len(interfaces))
	for i, iface := range interfaces {
		out[i] = iface.MacAddress
	}
	return out
}

// PrimaryNvosMacAddress is ExpectedSwitch::primary_nvos_mac_address: the
// flagged port, or the only port.
func (e *ExpectedSwitch) PrimaryNvosMacAddress() (nettype.MAC, bool) {
	for _, iface := range e.NvosInterfaces {
		if iface.IsPrimary {
			return iface.MacAddress, true
		}
	}
	if len(e.NvosInterfaces) == 1 {
		return e.NvosInterfaces[0].MacAddress, true
	}
	return nettype.MAC{}, false
}

// FindExpectedSwitchByBmcMac is db::expected_switch::find_by_bmc_mac_address
// (expected_switch.rs:55). nil is no row.
func FindExpectedSwitchByBmcMac(ctx context.Context, q Querier, bmcMac nettype.MAC) (*ExpectedSwitch, error) {
	query := "SELECT " + expectedSwitchColumns + " FROM expected_switches WHERE bmc_mac_address=$1"
	rows, err := namedRows(ctx, q, query, query, bmcMac.HW())
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	out := &ExpectedSwitch{NvosUsername: optText(row["nvos_username"]), NvosPassword: optText(row["nvos_password"])}
	mac, err := optMAC(row["bmc_mac_address"])
	if err != nil || mac == nil {
		return nil, &QueryError{Query: query, Err: fmt.Errorf("bmc_mac_address: %v", err)}
	}
	out.BmcMacAddress = *mac
	out.BmcUsername, _ = text(row["bmc_username"])
	out.BmcPassword, _ = text(row["bmc_password"])
	if raw, ok := text(row["nvos_interfaces"]); ok {
		var interfaces []struct {
			MacAddress string `json:"mac_address"`
			IsPrimary  bool   `json:"is_primary"`
		}
		if err := json.Unmarshal([]byte(raw), &interfaces); err != nil {
			return nil, &QueryError{Query: query, Err: fmt.Errorf("nvos_interfaces: %w", err)}
		}
		for _, iface := range interfaces {
			m, err := nettype.ParseMAC(iface.MacAddress)
			if err != nil {
				return nil, &QueryError{Query: query, Err: fmt.Errorf("nvos_interfaces: %w", err)}
			}
			out.NvosInterfaces = append(out.NvosInterfaces, ExpectedNvosInterface{MacAddress: m, IsPrimary: iface.IsPrimary})
		}
	}
	return out, nil
}

// nvosEndpointOrder is switch::NVOS_ENDPOINT_ORDER (switch.rs:53).
const nvosEndpointOrder = `
    (NOT nvos_esi.is_primary),
    (nvos_mia.address IS NULL),
    family(nvos_mia.address) NULLS LAST,
    nvos_mi.segment_id,
    nvos_mia.address NULLS LAST,
    nvos_mi.mac_address NULLS LAST
`

// SwitchEndpointRow is db::switch::SwitchEndpointRow and
// PreIngestionSwitchEndpointRow (SwitchID is empty for the latter).
type SwitchEndpointRow struct {
	SwitchID     string
	BmcMac       nettype.MAC
	BmcIP        netip.Addr
	NvosMac      *nettype.MAC
	NvosIP       *netip.Addr
	NvosHostname *string
}

func endpointRows(rows []map[string]any, label string) ([]SwitchEndpointRow, error) {
	out := make([]SwitchEndpointRow, 0, len(rows))
	for _, row := range rows {
		var r SwitchEndpointRow
		r.SwitchID, _ = text(row["switch_id"])
		bmcMac, err := optMAC(row["bmc_mac"])
		if err != nil || bmcMac == nil {
			return nil, &QueryError{Query: label, Err: fmt.Errorf("bmc_mac: %v", err)}
		}
		r.BmcMac = *bmcMac
		bmcIP, err := optInet(row["bmc_ip"])
		if err != nil || bmcIP == nil {
			return nil, &QueryError{Query: label, Err: fmt.Errorf("bmc_ip: %v", err)}
		}
		r.BmcIP = *bmcIP
		if r.NvosMac, err = optMAC(row["nvos_mac"]); err != nil {
			return nil, &QueryError{Query: label, Err: fmt.Errorf("nvos_mac: %w", err)}
		}
		if r.NvosIP, err = optInet(row["nvos_ip"]); err != nil {
			return nil, &QueryError{Query: label, Err: fmt.Errorf("nvos_ip: %w", err)}
		}
		r.NvosHostname = optText(row["nvos_hostname"])
		out = append(out, r)
	}
	return out, nil
}

// FindSwitchEndpointsByIDs is db::switch::find_switch_endpoints_by_ids
// (switch.rs:932).
func FindSwitchEndpointsByIDs(ctx context.Context, q Querier, switchIDs []string) ([]SwitchEndpointRow, error) {
	query := `
        SELECT DISTINCT ON (s.id)
            s.id                 AS switch_id,
            es.bmc_mac_address   AS bmc_mac,
            bmc_mia.address      AS bmc_ip,
            nvos_mi.mac_address  AS nvos_mac,
            nvos_mia.address     AS nvos_ip,
            CASE
                WHEN nvos_d.name IS NOT NULL AND nvos_d.name <> '' THEN
                    nvos_mi.hostname || '.' || nvos_d.name
                ELSE nvos_mi.hostname
            END                  AS nvos_hostname
        FROM switches s
        JOIN expected_switches es
            ON es.bmc_mac_address = s.bmc_mac_address
        JOIN machine_interfaces bmc_mi
            ON bmc_mi.mac_address = es.bmc_mac_address
        JOIN machine_interface_addresses bmc_mia
            ON bmc_mia.interface_id = bmc_mi.id
        JOIN network_segments bmc_ns
            ON bmc_ns.id = bmc_mi.segment_id
        LEFT JOIN expected_switch_nvos_interfaces nvos_esi
            ON nvos_esi.bmc_mac_address = es.bmc_mac_address
        LEFT JOIN machine_interfaces nvos_mi
            ON nvos_mi.mac_address = nvos_esi.mac_address
        LEFT JOIN machine_interface_addresses nvos_mia
            ON nvos_mia.interface_id = nvos_mi.id
        LEFT JOIN domains nvos_d
            ON nvos_d.id = nvos_mi.domain_id
        WHERE s.id = ANY($1)
          AND bmc_ns.network_segment_type = 'underlay'
        ORDER BY s.id, ` + nvosEndpointOrder + `
    `
	const label = "switch::find_switch_endpoints_by_ids"
	rows, err := namedRows(ctx, q, label, query, switchIDs)
	if err != nil {
		return nil, err
	}
	return endpointRows(rows, label)
}

// FindSwitchEndpointsByBmcMacs is db::switch::find_switch_endpoints_by_bmc_macs
// (switch.rs:1102).
func FindSwitchEndpointsByBmcMacs(ctx context.Context, q Querier, bmcMacs []nettype.MAC) ([]SwitchEndpointRow, error) {
	query := `
        SELECT DISTINCT ON (es.bmc_mac_address)
            es.bmc_mac_address   AS bmc_mac,
            bmc_mia.address      AS bmc_ip,
            nvos_mi.mac_address  AS nvos_mac,
            nvos_mia.address     AS nvos_ip,
            CASE
                WHEN nvos_d.name IS NOT NULL AND nvos_d.name <> '' THEN
                    nvos_mi.hostname || '.' || nvos_d.name
                ELSE nvos_mi.hostname
            END                  AS nvos_hostname
        FROM expected_switches es
        JOIN machine_interfaces bmc_mi
            ON bmc_mi.mac_address = es.bmc_mac_address
        JOIN machine_interface_addresses bmc_mia
            ON bmc_mia.interface_id = bmc_mi.id
        JOIN network_segments bmc_ns
            ON bmc_ns.id = bmc_mi.segment_id
        LEFT JOIN expected_switch_nvos_interfaces nvos_esi
            ON nvos_esi.bmc_mac_address = es.bmc_mac_address
        LEFT JOIN machine_interfaces nvos_mi
            ON nvos_mi.mac_address = nvos_esi.mac_address
        LEFT JOIN machine_interface_addresses nvos_mia
            ON nvos_mia.interface_id = nvos_mi.id
        LEFT JOIN domains nvos_d
            ON nvos_d.id = nvos_mi.domain_id
        WHERE es.bmc_mac_address = ANY($1)
          AND bmc_ns.network_segment_type = 'underlay'
        ORDER BY es.bmc_mac_address, ` + nvosEndpointOrder + `
    `
	const label = "switch::find_switch_endpoints_by_bmc_macs"
	rows, err := namedRows(ctx, q, label, query, hwList(bmcMacs))
	if err != nil {
		return nil, err
	}
	return endpointRows(rows, label)
}
