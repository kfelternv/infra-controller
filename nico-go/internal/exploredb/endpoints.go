// Package exploredb is the Go port of the database layer Core's site explorer
// and preingestion manager share: `explored_endpoints`
// (crates/api-db/src/explored_endpoints.rs), `bmc_suppressions`
// (bmc_suppression.rs), the ingested-BMC lookup of machine_topology.rs and
// the credential rotation tables (credential_rotation.rs).
//
// Every function runs Core's SQL text with Core's parameters in Core's order
// on the Querier it is given, so the caller decides the transaction boundary
// exactly as the Rust callers do. inet values are bound as netip.Addr and
// macaddr values as net.HardwareAddr; both are read back as text.
//
// A Rust `ConditionalWrite` result is `(applied bool, err error)`.
package exploredb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Querier is what *sql.DB, *sql.Tx and *sql.Conn have in common.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// QueryError is Core's `DatabaseError::query`: the failed operation (a query
// text or a label) and the driver error.
type QueryError struct {
	Query string
	Err   error
}

func (e *QueryError) Error() string {
	return fmt.Sprintf("Database Error: %v query=%q", e.Err, e.Query)
}

func (e *QueryError) Unwrap() error { return e.Err }

func queryErr(query string, err error) error { return &QueryError{Query: query, Err: err} }

// ConcurrentModificationError is `DatabaseError::ConcurrentModificationError`.
type ConcurrentModificationError struct {
	Object  string
	Version string
}

func (e *ConcurrentModificationError) Error() string {
	return fmt.Sprintf("Tried to modify object of type %s with outdated version %s", e.Object, e.Version)
}

// keepSuppressedExplorationRequest is KEEP_SUPPRESSED_EXPLORATION_REQUEST: an
// in-flight exploration must retain requests queued while it was probing a
// BMC that is now suppressed.
const keepSuppressedExplorationRequest = `exploration_requested AND EXISTS (
    SELECT 1 FROM machine_interface_addresses mia
    JOIN machine_interfaces mi ON mi.id = mia.interface_id
    JOIN bmc_suppressions s ON s.bmc_mac_address = mi.mac_address
    WHERE mia.address = explored_endpoints.address AND s.subsystem = 'site_explorer'
)`

const selectEndpointColumns = `SELECT
            address, exploration_report, version, preingestion_state,
            waiting_for_explorer_refresh, exploration_requested, last_redfish_bmc_reset,
            last_ipmitool_bmc_reset, last_redfish_reboot, last_redfish_powercycle,
            pause_ingestion_and_poweron, pause_remediation, boot_interface_mac, boot_interface_id
        FROM explored_endpoints`

// scanEndpoint is DbExploredEndpoint's FromRow.
func scanEndpoint(rows *sql.Rows) (explorermodel.ExploredEndpoint, error) {
	var (
		e                        explorermodel.ExploredEndpoint
		address                  string
		report, preingestion     []byte
		bmcReset, ipmiReset      sql.NullTime
		reboot, powercycle       sql.NullTime
		bootMac, bootInterfaceID sql.NullString
	)
	if err := rows.Scan(&address, &report, &e.ReportVersion, &preingestion,
		&e.WaitingForExplorerRefresh, &e.ExplorationRequested, &bmcReset,
		&ipmiReset, &reboot, &powercycle,
		&e.PauseIngestionAndPoweron, &e.PauseRemediation, &bootMac, &bootInterfaceID); err != nil {
		return e, err
	}
	addr, err := nettype.DBIP(address)
	if err != nil {
		return e, fmt.Errorf("column address: %w", err)
	}
	e.Address = addr
	if err := e.Report.UnmarshalJSON(report); err != nil {
		return e, fmt.Errorf("column exploration_report: %w", err)
	}
	if err := e.PreingestionState.UnmarshalJSON(preingestion); err != nil {
		return e, fmt.Errorf("column preingestion_state: %w", err)
	}
	nt := func(t sql.NullTime) *time.Time {
		if !t.Valid {
			return nil
		}
		v := t.Time.UTC()
		return &v
	}
	e.LastRedfishBmcReset, e.LastIpmitoolBmcReset = nt(bmcReset), nt(ipmiReset)
	e.LastRedfishReboot, e.LastRedfishPowercycle = nt(reboot), nt(powercycle)
	if bootMac.Valid {
		mac, err := nettype.ParseMAC(bootMac.String)
		if err != nil {
			return e, fmt.Errorf("column boot_interface_mac: %w", err)
		}
		e.BootInterfaceMac = &mac
	}
	if bootInterfaceID.Valid {
		e.BootInterfaceID = &bootInterfaceID.String
	}
	return e, nil
}

func queryEndpoints(ctx context.Context, q Querier, label, query string, args ...any) ([]explorermodel.ExploredEndpoint, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(label, err)
	}
	defer rows.Close()
	out := []explorermodel.ExploredEndpoint{}
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return nil, queryErr(label, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(label, err)
	}
	return out, nil
}

func exec(ctx context.Context, q Querier, query string, args ...any) error {
	if _, err := q.ExecContext(ctx, query, args...); err != nil {
		return queryErr(query, err)
	}
	return nil
}

func execAffected(ctx context.Context, q Querier, query string, args ...any) (int64, error) {
	res, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, queryErr(query, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, queryErr(query, err)
	}
	return n, nil
}

func scanIPs(ctx context.Context, q Querier, label, query string, args ...any) ([]netip.Addr, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(label, err)
	}
	defer rows.Close()
	out := []netip.Addr{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, queryErr(label, err)
		}
		addr, err := nettype.DBIP(s)
		if err != nil {
			return nil, queryErr(label, err)
		}
		out = append(out, addr)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(label, err)
	}
	return out, nil
}

func jsonParam(v any) (string, error) {
	b, err := explorermodel.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// FindIPs is `find_ips`: endpoint IPs whose reports match the filter. A nil
// machineID is no filter (ExploredEndpointSearchFilter.machine_id).
func FindIPs(ctx context.Context, q Querier, machineID *string) ([]netip.Addr, error) {
	query := "SELECT address FROM explored_endpoints"
	var args []any
	if machineID != nil {
		query += " WHERE exploration_report->>'MachineId' = $1"
		args = append(args, *machineID)
	}
	return scanIPs(ctx, q, "explored_endpoints::find_ips", query, args...)
}

// FindByIPs is `find_by_ips`.
func FindByIPs(ctx context.Context, q Querier, ips []netip.Addr) ([]explorermodel.ExploredEndpoint, error) {
	query := selectEndpointColumns + `
        WHERE address=ANY($1)`
	return queryEndpoints(ctx, q, "explored_endpoints::find_by_ips", query, ips)
}

// FindReportByIP is `find_report_by_ip`: the report recorded for the BMC at
// ip, or nil before site explorer has explored it.
func FindReportByIP(ctx context.Context, q Querier, ip netip.Addr) (*explorermodel.EndpointExplorationReport, error) {
	endpoints, err := FindByIPs(ctx, q, []netip.Addr{ip})
	if err != nil {
		return nil, err
	}
	if len(endpoints) == 0 {
		return nil, nil
	}
	return &endpoints[0].Report, nil
}

// FindGpuChassisSkusByIPs is `find_gpu_chassis_skus_by_ips`.
func FindGpuChassisSkusByIPs(ctx context.Context, q Querier, ips []netip.Addr) (map[netip.Addr][]explorermodel.GpuChassisSku, error) {
	out := map[netip.Addr][]explorermodel.GpuChassisSku{}
	if len(ips) == 0 {
		return out, nil
	}
	query := `SELECT ee.address, chassis->>'SerialNumber' AS serial_number, chassis->>'SKU' AS sku
        FROM explored_endpoints ee
        CROSS JOIN LATERAL jsonb_array_elements(ee.exploration_report->'Chassis') AS chassis
        WHERE ee.address = ANY($1)
          AND starts_with(chassis->>'Id', $2)
          AND chassis->>'SerialNumber' IS NOT NULL`
	rows, err := q.QueryContext(ctx, query, ips, explorermodel.GpuChassisIDPrefix)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	for rows.Next() {
		var address, serial string
		var sku sql.NullString
		if err := rows.Scan(&address, &serial, &sku); err != nil {
			return nil, queryErr(query, err)
		}
		addr, err := nettype.DBIP(address)
		if err != nil {
			return nil, queryErr(query, err)
		}
		entry := explorermodel.GpuChassisSku{SerialNumber: serial}
		if sku.Valid && strings.TrimSpace(sku.String) != "" {
			entry.SKU = &sku.String
		}
		out[addr] = append(out[addr], entry)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// pairingSerialTrimCharacters is PAIRING_SERIAL_TRIM_CHARACTERS: Rust's
// `str::trim` whitespace set, for Postgres btrim.
const pairingSerialTrimCharacters = "\t\n\u000b\u000c\r \u0085  " +
	"      " +
	"     " +
	"    　"

const findByDpuSerialNumbersQuery = `SELECT
            address, exploration_report, version, preingestion_state,
            waiting_for_explorer_refresh, exploration_requested, last_redfish_bmc_reset,
            last_ipmitool_bmc_reset, last_redfish_reboot, last_redfish_powercycle,
            pause_ingestion_and_poweron, pause_remediation, boot_interface_mac, boot_interface_id
        FROM explored_endpoints
        WHERE exploration_report->'Systems'->0->>'Id' IN ('Bluefield', 'BlueField_0')
          AND EXISTS (
            SELECT 1 FROM (
                SELECT exploration_report->'Systems'->0->>'SerialNumber' AS serial
                UNION ALL
                SELECT chassis->>'SerialNumber'
                FROM jsonb_array_elements(exploration_report->'Chassis') AS chassis
            ) AS reported
            WHERE btrim(reported.serial, $2) = ANY($1)
          )`

// FindByDpuSerialNumbers is `find_by_dpu_serial_numbers`.
func FindByDpuSerialNumbers(ctx context.Context, q Querier, serials []string) ([]explorermodel.ExploredEndpoint, error) {
	if len(serials) == 0 {
		return []explorermodel.ExploredEndpoint{}, nil
	}
	endpoints, err := queryEndpoints(ctx, q, "explored_endpoints::find_by_dpu_serial_numbers",
		findByDpuSerialNumbersQuery, serials, pairingSerialTrimCharacters)
	if err != nil {
		return nil, err
	}
	requested := map[string]bool{}
	for _, s := range serials {
		requested[s] = true
	}
	out := []explorermodel.ExploredEndpoint{}
	for _, e := range endpoints {
		if serial, ok := e.Report.DpuPairingSerialNumber(); ok && requested[serial] {
			out = append(out, e)
		}
	}
	return out, nil
}

// FindAll is `find_all`: all explored endpoints.
func FindAll(ctx context.Context, q Querier) ([]explorermodel.ExploredEndpoint, error) {
	return queryEndpoints(ctx, q, "explored_endpoints find_all", selectEndpointColumns)
}

// preingestNotWaitingNotErrorWhere is PREINGEST_NOT_WAITING_NOT_ERROR_WHERE.
const preingestNotWaitingNotErrorWhere = `(preingestion_state IS NULL OR preingestion_state->'state' != '"complete"')
                            AND waiting_for_explorer_refresh = false
                            AND (exploration_report->'LastExplorationError' IS NULL OR exploration_report->'LastExplorationError' = 'null')`

// FindPreingestNotWaitingNotError is `find_preingest_not_waiting_not_error`:
// everything still in preingestion that is not waiting for site explorer to
// refresh it and is not in an error state.
func FindPreingestNotWaitingNotError(ctx context.Context, q Querier) ([]explorermodel.ExploredEndpoint, error) {
	query := selectEndpointColumns + `
        WHERE ` + preingestNotWaitingNotErrorWhere
	return queryEndpoints(ctx, q, "explored_endpoints find_preingest_not_waiting", query)
}

// CountPreingestNotWaitingNotError is `count_preingest_not_waiting_not_error`.
func CountPreingestNotWaitingNotError(ctx context.Context, q Querier) (int64, error) {
	query := `SELECT count(*) FROM explored_endpoints
                        WHERE ` + preingestNotWaitingNotErrorWhere
	var n int64
	if err := q.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, queryErr("explored_endpoints count_preingest_not_waiting_not_error", err)
	}
	return n, nil
}

// preingestInstallingWhere is PREINGEST_INSTALLING_WHERE.
const preingestInstallingWhere = `preingestion_state->'state' = '"upgradefirmwarewait"'`

// FindPreingestInstalling is `find_preingest_installing`.
func FindPreingestInstalling(ctx context.Context, q Querier) ([]explorermodel.ExploredEndpoint, error) {
	query := selectEndpointColumns + `
        WHERE ` + preingestInstallingWhere
	return queryEndpoints(ctx, q, "explored_endpoints find_preingest_installing", query)
}

// CountPreingestInstalling is `count_preingest_installing`.
func CountPreingestInstalling(ctx context.Context, q Querier) (int64, error) {
	query := "SELECT count(*) FROM explored_endpoints WHERE " + preingestInstallingWhere
	var n int64
	if err := q.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, queryErr("explored_endpoints count_preingest_installing", err)
	}
	return n, nil
}

// FindAllPreingestionComplete is `find_all_preingestion_complete`.
func FindAllPreingestionComplete(ctx context.Context, q Querier) ([]explorermodel.ExploredEndpoint, error) {
	query := selectEndpointColumns + `
        WHERE preingestion_state->'state' = '"complete"'`
	return queryEndpoints(ctx, q, "explored_endpoints find_all_preingestion_complete", query)
}

// FindAllByIP is `find_all_by_ip`: the endpoints matching the address (a
// list of at most one). Rust takes the address before the connection.
func FindAllByIP(ctx context.Context, q Querier, address netip.Addr) ([]explorermodel.ExploredEndpoint, error) {
	query := selectEndpointColumns + `
        WHERE address = $1`
	return queryEndpoints(ctx, q, "explored_endpoints find_all_by_ip", query, address)
}

// ExploredBmcMetadata is Rust's struct of the same name.
type ExploredBmcMetadata struct {
	Vendor                *string
	IpmiPort              *uint16
	SerialConsoleSshPort  *uint16
	SerialConsoleIpmiPort *uint16
}

// LookupBmcMetadataByIP is `lookup_bmc_metadata_by_ip`.
func LookupBmcMetadataByIP(ctx context.Context, q Querier, address netip.Addr) (ExploredBmcMetadata, error) {
	query := "SELECT exploration_report ->> 'Vendor' AS vendor, " +
		"exploration_report #>> '{Managers,0,IpmiPort}' AS ipmi_port, " +
		"exploration_report #>> '{Systems,0,SerialConsoleSshPort}' AS serial_console_ssh_port, " +
		"exploration_report #>> '{Systems,0,SerialConsoleIpmiPort}' AS serial_console_ipmi_port " +
		"FROM explored_endpoints WHERE address = $1"
	var vendor, ipmi, ssh, console sql.NullString
	err := q.QueryRowContext(ctx, query, address).Scan(&vendor, &ipmi, &ssh, &console)
	if errors.Is(err, sql.ErrNoRows) {
		return ExploredBmcMetadata{}, nil
	}
	if err != nil {
		return ExploredBmcMetadata{}, queryErr("explored_endpoints lookup_bmc_metadata_by_ip", err)
	}
	port := func(v sql.NullString, nonZero bool) *uint16 {
		if !v.Valid {
			return nil
		}
		n, err := strconv.ParseUint(v.String, 10, 16)
		if err != nil || (nonZero && n == 0) {
			return nil
		}
		p := uint16(n)
		return &p
	}
	out := ExploredBmcMetadata{
		IpmiPort:              port(ipmi, false),
		SerialConsoleSshPort:  port(ssh, true),
		SerialConsoleIpmiPort: port(console, true),
	}
	if vendor.Valid {
		out.Vendor = &vendor.String
	}
	return out, nil
}

// LookupHardwareClassByIP is `lookup_hardware_class_by_ip`. found is false
// when the endpoint row is absent; class is nil while the column is NULL.
func LookupHardwareClassByIP(ctx context.Context, q Querier, address netip.Addr) (class *string, found bool, err error) {
	query := "SELECT hardware_class FROM explored_endpoints WHERE address = $1"
	var v sql.NullString
	err = q.QueryRowContext(ctx, query, address).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, queryErr("explored_endpoints lookup_hardware_class_by_ip", err)
	}
	if v.Valid {
		class = &v.String
	}
	return class, true, nil
}

// HardwareClassCount is how many explored endpoints carry one hardware
// class, or carry none (HardwareClass nil).
type HardwareClassCount struct {
	HardwareClass *string
	Endpoints     int64
}

// HardwareClassCounts is `hardware_class_counts`.
func HardwareClassCounts(ctx context.Context, q Querier) ([]HardwareClassCount, error) {
	query := `
        SELECT classes.hardware_class, COUNT(endpoints.address) AS endpoints
        FROM (
            SELECT hardware_class FROM explored_endpoints
            UNION
            SELECT hardware_class FROM hardware_class_attesters
        ) classes
        LEFT JOIN explored_endpoints endpoints
            ON endpoints.hardware_class IS NOT DISTINCT FROM classes.hardware_class
        GROUP BY classes.hardware_class
        ORDER BY classes.hardware_class
    `
	const label = "explored_endpoints hardware_class_counts"
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr(label, err)
	}
	defer rows.Close()
	out := []HardwareClassCount{}
	for rows.Next() {
		var class sql.NullString
		var c HardwareClassCount
		if err := rows.Scan(&class, &c.Endpoints); err != nil {
			return nil, queryErr(label, err)
		}
		if class.Valid {
			c.HardwareClass = &class.String
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(label, err)
	}
	return out, nil
}

// HardwareClassRecorded is `hardware_class_recorded`.
func HardwareClassRecorded(ctx context.Context, q Querier, hardwareClass string) (bool, error) {
	query := "SELECT EXISTS (SELECT 1 FROM explored_endpoints WHERE hardware_class = $1)"
	var ok bool
	if err := q.QueryRowContext(ctx, query, hardwareClass).Scan(&ok); err != nil {
		return false, queryErr("explored_endpoints hardware_class_recorded", err)
	}
	return ok, nil
}

// attesterDigest is `attester_digest`: the digest of the attester set a
// report carries, nil when it records no ComponentIntegrity collection.
func attesterDigest(report *explorermodel.EndpointExplorationReport) *string {
	set, ok := report.AttesterSet()
	if !ok {
		return nil
	}
	return &set.Digest
}

// TryUpdate is `try_update`: replaces an endpoint's report if its version
// still matches. An applied write advances the report version, stores
// waitingForExplorerRefresh, and clears `exploration_requested` unless site
// explorer is suppressed for the endpoint. applied is false when the
// endpoint is missing or its report version changed
// (EndpointReportNotCurrent).
func TryUpdate(ctx context.Context, q Querier, address netip.Addr, oldVersion configversion.ConfigVersion, report *explorermodel.EndpointExplorationReport, waitingForExplorerRefresh bool) (applied bool, err error) {
	newVersion := oldVersion.Increment()
	query := `
UPDATE explored_endpoints SET version=$1, exploration_report=$2, waiting_for_explorer_refresh=$3, exploration_requested = ` + keepSuppressedExplorationRequest + `, hardware_class=$4,
    attester_digest = CASE WHEN $5 THEN attester_digest ELSE $6 END
WHERE address=$7 AND version=$8`
	reportJSON, err := jsonParam(report)
	if err != nil {
		return false, queryErr(query, err)
	}
	n, err := execAffected(ctx, q, query,
		newVersion, reportJSON, waitingForExplorerRefresh, report.HardwareClass,
		report.ComponentIntegrityUnavailable, attesterDigest(report), address, oldVersion)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// TryUpdateLastExplorationError is `try_update_last_exploration_error`:
// records a failure and its latency without replacing the last successful
// report. An applied write advances the report version and sets
// `waiting_for_explorer_refresh`.
func TryUpdateLastExplorationError(ctx context.Context, q Querier, address netip.Addr, oldVersion configversion.ConfigVersion, explorationErr *explorermodel.EndpointExplorationError, latency time.Duration) (applied bool, err error) {
	newVersion := oldVersion.Increment()
	query := `UPDATE explored_endpoints
SET version=$1,
    exploration_report=jsonb_set(
        jsonb_set(exploration_report, '{LastExplorationError}', $2::jsonb, true),
        '{LastExplorationLatency}', $3::jsonb, true
    ),
    waiting_for_explorer_refresh=true,
    exploration_requested=` + keepSuppressedExplorationRequest + `
WHERE address=$4 AND version=$5`
	errJSON, err := jsonParam(explorationErr)
	if err != nil {
		return false, queryErr(query, err)
	}
	latencyJSON, err := jsonParam(explorermodel.DurationFrom(latency))
	if err != nil {
		return false, queryErr(query, err)
	}
	n, err := execAffected(ctx, q, query, newVersion, errJSON, latencyJSON, address, oldVersion)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ClearLastKnownError is `clear_last_known_error`. It locks the endpoint
// row while reading its report, so it must run in a transaction.
func ClearLastKnownError(ctx context.Context, q Querier, address netip.Addr) error {
	query := selectEndpointColumns + `
        WHERE address = $1 FOR UPDATE`
	rows, err := queryEndpoints(ctx, q, query, query, address)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	row := rows[0]
	report := row.Report
	report.LastExplorationError = nil
	applied, err := TryUpdate(ctx, q, address, row.ReportVersion, &report, true)
	if err != nil {
		return err
	}
	if !applied {
		return &ConcurrentModificationError{Object: "ExploredEndpoint", Version: row.ReportVersion.VersionString()}
	}
	return nil
}

// ReExploreIfVersionMatches is `re_explore_if_version_matches`: requests
// exploration without advancing the report version.
func ReExploreIfVersionMatches(ctx context.Context, q Querier, address netip.Addr, version configversion.ConfigVersion) (applied bool, err error) {
	query := "UPDATE explored_endpoints SET exploration_requested = true WHERE address = $1 AND version = $2 RETURNING address"
	var returned string
	err = q.QueryRowContext(ctx, query, address, version).Scan(&returned)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, queryErr(query, err)
	}
	return true, nil
}

// SetWaitingForExplorerRefresh is `set_waiting_for_explorer_refresh`: sets a
// flag that is cleared the next time TryUpdate runs.
func SetWaitingForExplorerRefresh(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET waiting_for_explorer_refresh = true WHERE address = $1", address)
}

// RequestExplorationForAddresses is `request_exploration_for_addresses`.
func RequestExplorationForAddresses(ctx context.Context, q Querier, addresses []netip.Addr) error {
	if len(addresses) == 0 {
		return nil
	}
	return exec(ctx, q, "UPDATE explored_endpoints SET exploration_requested = true WHERE address = ANY($1)", addresses)
}

// RequestExplorationForMachine is `request_exploration_for_machine`.
func RequestExplorationForMachine(ctx context.Context, q Querier, machineID string) error {
	query := "UPDATE explored_endpoints SET exploration_requested = true " +
		"WHERE address IN (" +
		"SELECT mia.address FROM machine_interfaces mi " +
		"JOIN machine_interface_addresses mia ON mia.interface_id = mi.id " +
		"WHERE mi.interface_type = 'Bmc' AND mi.machine_id = $1)"
	return exec(ctx, q, query, machineID)
}

// SetPreingestion is the private `set_preingestion` every state setter goes
// through. It is exported for states whose setter Rust builds inline.
func SetPreingestion(ctx context.Context, q Querier, address netip.Addr, state explorermodel.PreingestionState) error {
	query := "UPDATE explored_endpoints SET preingestion_state = $1 WHERE address = $2"
	stateJSON, err := jsonParam(state)
	if err != nil {
		return queryErr(query, err)
	}
	return exec(ctx, q, query, stateJSON, address)
}

// SetPreingestionForAddresses is `set_preingestion_for_addresses`: one state
// on every explored address of a physical BMC.
func SetPreingestionForAddresses(ctx context.Context, q Querier, addresses []netip.Addr, state explorermodel.PreingestionState) error {
	if len(addresses) == 0 {
		return nil
	}
	query := "UPDATE explored_endpoints SET preingestion_state = $1 WHERE address = ANY($2)"
	stateJSON, err := jsonParam(state)
	if err != nil {
		return queryErr(query, err)
	}
	return exec(ctx, q, query, stateJSON, addresses)
}

// SetPreingestionRecheckVersions is `set_preingestion_recheck_versions`.
func SetPreingestionRecheckVersions(ctx context.Context, q Querier, address netip.Addr) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{State: explorermodel.PreingestionRecheckVersions})
}

// SetPreingestionInitialReset is `set_preingestion_initial_reset`;
// last_time is now.
func SetPreingestionInitialReset(ctx context.Context, q Querier, address netip.Addr, phase explorermodel.InitialResetPhase) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionInitialReset, InitialResetPhase: phase, LastTime: time.Now().UTC(),
	})
}

// SetPreingestionInitialBmcReset is `set_preingestion_initial_bmc_reset`.
func SetPreingestionInitialBmcReset(ctx context.Context, q Querier, address netip.Addr, phase explorermodel.InitialBmcResetPhase) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionInitialBMCReset, InitialBmcResetPhase: phase,
	})
}

// SetPreingestionSetNtpServers is `set_preingestion_set_ntp_servers`.
func SetPreingestionSetNtpServers(ctx context.Context, q Querier, address netip.Addr, setAt *time.Time, attempts uint32) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionSetNtpServers, SetAt: setAt, Attempts: attempts,
	})
}

// SetPreingestionTimeSyncReset is `set_preingestion_time_sync_reset`;
// last_time is now.
func SetPreingestionTimeSyncReset(ctx context.Context, q Querier, address netip.Addr, phase explorermodel.TimeSyncResetPhase, attempt uint32) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionTimeSyncReset, TimeSyncResetPhase: phase, LastTime: time.Now().UTC(), Attempt: attempt,
	})
}

// SetPreingestionFirmwareCheckRefreshWait is
// `set_preingestion_firmware_check_refresh_wait`.
func SetPreingestionFirmwareCheckRefreshWait(ctx context.Context, q Querier, address netip.Addr) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{State: explorermodel.PreingestionFirmwareCheckRefreshWait})
}

// SetPreingestionRecheckVersionsReason is
// `set_preingestion_recheck_versions_reason`.
func SetPreingestionRecheckVersionsReason(ctx context.Context, q Querier, address netip.Addr, reason string) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionRecheckVersionsAfterFailure, Reason: reason,
	})
}

// SetPreingestionWaittask is `set_preingestion_waittask`.
func SetPreingestionWaittask(ctx context.Context, q Querier, address netip.Addr, taskID, finalVersion string, upgradeType explorermodel.FirmwareComponentType, powerDrainsNeeded *uint32, firmwareNumber uint32) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionUpgradeFirmwareWait, TaskID: taskID, FinalVersion: finalVersion,
		UpgradeType: upgradeType, PowerDrainsNeeded: powerDrainsNeeded, FirmwareNumber: &firmwareNumber,
	})
}

// SetPreingestionResetForNewFirmware is
// `set_preingestion_reset_for_new_firmware`. delayUntil is a delay from now,
// stored as the Unix second it ends (whole seconds, truncated).
func SetPreingestionResetForNewFirmware(ctx context.Context, q Querier, address netip.Addr, finalVersion string, upgradeType explorermodel.FirmwareComponentType, powerDrainsNeeded *uint32, delayUntil *time.Duration, lastPowerDrainOperation *explorermodel.PowerDrainState) error {
	state := explorermodel.PreingestionState{
		State: explorermodel.PreingestionResetForNewFirmware, FinalVersion: finalVersion, UpgradeType: upgradeType,
		PowerDrainsNeeded: powerDrainsNeeded, LastPowerDrainOperation: lastPowerDrainOperation,
	}
	if delayUntil != nil {
		until := time.Now().Unix() + int64(*delayUntil/time.Second)
		state.DelayUntil = &until
	}
	return SetPreingestion(ctx, q, address, state)
}

// SetPreingestionNewReportedWait is `set_preingestion_new_reported_wait`;
// previous_reset_time is now.
func SetPreingestionNewReportedWait(ctx context.Context, q Querier, address netip.Addr, finalVersion string, upgradeType explorermodel.FirmwareComponentType) error {
	now := time.Now().Unix()
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionNewFirmwareReportedWait, FinalVersion: finalVersion, UpgradeType: upgradeType,
		PreviousResetTime: &now,
	})
}

// SetPreingestionComplete is `set_preingestion_complete`.
func SetPreingestionComplete(ctx context.Context, q Querier, address netip.Addr) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{State: explorermodel.PreingestionComplete})
}

// PregestionHostbootTimeTest is `pregestion_hostboot_time_test` (a test
// hook Core exports): ages the state's last_time.
func PregestionHostbootTimeTest(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, `UPDATE explored_endpoints SET preingestion_state = jsonb_set(preingestion_state, '{last_time}', '"2020-06-13T00:37:52.150893548Z"') WHERE address = $1`, address)
}

// SetPreingestionScriptRunning is `set_preingestion_script_running`.
func SetPreingestionScriptRunning(ctx context.Context, q Querier, address netip.Addr) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{State: explorermodel.PreingestionScriptRunning})
}

// SetPreingestionBfbRecoveryNeeded is `set_preingestion_bfb_recovery_needed`.
func SetPreingestionBfbRecoveryNeeded(ctx context.Context, q Querier, address netip.Addr, reason string, hostBmcIP netip.Addr, preCopyPowercycle bool, dpuBmcMac *nettype.MAC) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionBfbRecoveryNeeded, Reason: reason, HostBmcIP: hostBmcIP,
		DpuBmcMac: dpuBmcMac, PreCopyPowercycle: preCopyPowercycle,
	})
}

// SetPreingestionBfbPlatformPowercycle is
// `set_preingestion_bfb_platform_powercycle`.
func SetPreingestionBfbPlatformPowercycle(ctx context.Context, q Querier, address netip.Addr, hostBmcIP netip.Addr, phase explorermodel.BfbPlatformPowercyclePhase, postInstall bool, dpuBmcMac *nettype.MAC) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionBfbPlatformPowercycle, HostBmcIP: hostBmcIP, DpuBmcMac: dpuBmcMac,
		BfbPhase: phase, PostInstall: postInstall,
	})
}

// SetPreingestionBfbCopyInProgress is `set_preingestion_bfb_copy_in_progress`;
// started_at is now.
func SetPreingestionBfbCopyInProgress(ctx context.Context, q Querier, address netip.Addr, hostBmcIP netip.Addr, dpuBmcMac *nettype.MAC) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionBfbCopyInProgress, StartedAt: time.Now().UTC(), HostBmcIP: hostBmcIP, DpuBmcMac: dpuBmcMac,
	})
}

// SetPreingestionBfbInstallationWait is
// `set_preingestion_bfb_installation_wait`; started_at is now.
func SetPreingestionBfbInstallationWait(ctx context.Context, q Querier, address netip.Addr, hostBmcIP netip.Addr, dpuBmcMac *nettype.MAC) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{
		State: explorermodel.PreingestionBfbInstallationWait, StartedAt: time.Now().UTC(), HostBmcIP: hostBmcIP, DpuBmcMac: dpuBmcMac,
	})
}

// SetPreingestionFailed is `set_preingestion_failed`.
func SetPreingestionFailed(ctx context.Context, q Querier, address netip.Addr, reason string) error {
	return SetPreingestion(ctx, q, address, explorermodel.PreingestionState{State: explorermodel.PreingestionFailed, Reason: reason})
}

// ResetFailedPreingestion is `reset_failed_preingestion`: resets Failed to
// Initial. applied is false when the endpoint is missing or not Failed
// (PreingestionResetNotApplicable).
func ResetFailedPreingestion(ctx context.Context, q Querier, address netip.Addr) (applied bool, err error) {
	query := `
UPDATE explored_endpoints
SET preingestion_state = '{"state":"initial"}'
WHERE address = $1 AND preingestion_state->>'state' = 'failed'`
	n, err := execAffected(ctx, q, query, address)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// Insert is `insert`: a new endpoint row at the initial version and
// preingestion state; an existing row is left alone.
func Insert(ctx context.Context, q Querier, address netip.Addr, report *explorermodel.EndpointExplorationReport, pauseIngestionAndPoweron bool) error {
	query := `
        INSERT INTO explored_endpoints (address, exploration_report, version, exploration_requested, preingestion_state, pause_ingestion_and_poweron, hardware_class, attester_digest)
        VALUES ($1, $2::json, $3, false, '{"state":"initial"}', $4, $5, $6)
        ON CONFLICT DO NOTHING`
	reportJSON, err := jsonParam(report)
	if err != nil {
		return queryErr(query, err)
	}
	return exec(ctx, q, query, address, reportJSON, configversion.Initial(), pauseIngestionAndPoweron,
		report.HardwareClass, attesterDigest(report))
}

// LockByAddress is `lock_by_address`: locks an existing endpoint until the
// caller's transaction completes; false when no row exists.
func LockByAddress(ctx context.Context, q Querier, address netip.Addr) (bool, error) {
	query := "SELECT address FROM explored_endpoints WHERE address = $1 FOR UPDATE"
	var returned string
	err := q.QueryRowContext(ctx, query, address).Scan(&returned)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, queryErr(query, err)
	}
	return true, nil
}

// Delete is `delete`.
func Delete(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, `DELETE FROM explored_endpoints WHERE address=$1`, address)
}

// DeleteMany is `delete_many`: locks the existing endpoints in IP order,
// then deletes them in bulk. The caller must use a transaction.
func DeleteMany(ctx context.Context, q Querier, addresses []netip.Addr) error {
	query := "SELECT address FROM explored_endpoints WHERE address = ANY($1) ORDER BY address FOR UPDATE"
	if addresses == nil {
		addresses = []netip.Addr{}
	}
	locked, err := scanIPs(ctx, q, query, query, addresses)
	if err != nil {
		return err
	}
	return exec(ctx, q, "DELETE FROM explored_endpoints WHERE address = ANY($1)", locked)
}

// FindByMacAddress is `find_by_mac_address`: searches the System, Manager
// and adapter Port MAC inventory of the reports. The query matches the GIN
// index explored_endpoints_mac_addresses_idx.
func FindByMacAddress(ctx context.Context, q Querier, mac nettype.MAC) ([]explorermodel.ExploredEndpoint, error) {
	query := `
        SELECT
            address, exploration_report, version, preingestion_state,
            waiting_for_explorer_refresh, exploration_requested, last_redfish_bmc_reset,
            last_ipmitool_bmc_reset, last_redfish_reboot, last_redfish_powercycle,
            pause_ingestion_and_poweron, pause_remediation, boot_interface_mac, boot_interface_id
        FROM explored_endpoints
        WHERE (
            jsonb_path_query_array(exploration_report, '$.Systems[*].EthernetInterfaces[*].MACAddress')
            ||
            jsonb_path_query_array(exploration_report, '$.Managers[*].EthernetInterfaces[*].MACAddress')
            ||
            jsonb_path_query_array(exploration_report, '$.Chassis[*].NetworkAdapters[*].PortMacAddresses[*]')
        ) @> to_jsonb(ARRAY[$1]);
        `
	// The MAC is bound as its own string form (zero-padded, as the reports
	// store it), not as a macaddr.
	return queryEndpoints(ctx, q, "explored_endpoints find_freetext_in_report", query, mac.String())
}

// SetLastRedfishBmcReset is `set_last_redfish_bmc_reset`.
func SetLastRedfishBmcReset(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET last_redfish_bmc_reset=NOW() WHERE address = $1;", address)
}

// SetLastIpmitoolBmcReset is `set_last_ipmitool_bmc_reset`.
func SetLastIpmitoolBmcReset(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET last_ipmitool_bmc_reset=NOW() WHERE address = $1;", address)
}

// SetLastRedfishReboot is `set_last_redfish_reboot`.
func SetLastRedfishReboot(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET last_redfish_reboot=NOW() WHERE address = $1;", address)
}

// SetLastRedfishPowercycle is `set_last_redfish_powercycle`.
func SetLastRedfishPowercycle(ctx context.Context, q Querier, address netip.Addr) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET last_redfish_powercycle=NOW() WHERE address = $1;", address)
}

// SetPauseRemediation is `set_pause_remediation`.
func SetPauseRemediation(ctx context.Context, q Querier, address netip.Addr, pause bool) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET pause_remediation = $1 WHERE address = $2", pause, address)
}

// SetBootInterface is `set_boot_interface`.
func SetBootInterface(ctx context.Context, q Querier, address netip.Addr, bootInterface *explorermodel.MachineBootInterface) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET boot_interface_mac = $1, boot_interface_id = $2 WHERE address = $3",
		bootInterface.MacAddress.HW(), bootInterface.InterfaceID, address)
}

// SetPauseIngestionAndPoweron is `set_pause_ingestion_and_poweron`.
func SetPauseIngestionAndPoweron(ctx context.Context, q Querier, address netip.Addr, value bool) error {
	return exec(ctx, q, "UPDATE explored_endpoints SET pause_ingestion_and_poweron = $1 WHERE address = $2;", value, address)
}
