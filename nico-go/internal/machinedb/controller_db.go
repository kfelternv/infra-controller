package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Database functions the machine state handler's shared code and deferred
// write operations (crates/machine-controller/src/write_ops.rs) call, with
// Core's SQL text.
//
// Already ported elsewhere and not repeated here:
//
//	machine::update_dpu_agent_health_report         UpdateDpuAgentHealthReport (agent_dpu.go)
//	machine_topology::set_topology_update_needed    SetTopologyUpdateNeeded (agent_discovery.go)
//	explored_endpoints::re_explore_if_version_matches  exploredb.ReExploreIfVersionMatches
//	machine::update_reboot_requested_explicit_time, clear_failure_details,
//	update_restart_verification_status, record_reboot_request, database_now,
//	update_dpu/host_reprovision_explicit_start_time (setters.go, requests.go, machine.go)

const (
	// health_report::insert_health_report (health_report.rs:28) for table
	// "machines": the text sqlx's QueryBuilder produces.
	sqlControllerInsertHealthReport = `UPDATE machines SET health_reports = jsonb_set(
            coalesce(health_reports, '{"merges": {}}'::jsonb),
            $1, $2) WHERE id = $3 RETURNING id`

	// machine::insert_health_report with no_overwrite (machine.rs:2150).
	sqlControllerInsertHealthReportNoOverwrite = `UPDATE machines SET health_reports = jsonb_set(
                coalesce(health_reports, '{"merges": {}}'::jsonb),
                $1, $2) WHERE id = $3 AND coalesce(health_reports, '{"merges": {}}'::jsonb)->'merges' ? $4 = FALSE RETURNING id`

	// health_report::remove_health_report (health_report.rs:73) for table
	// "machines".
	sqlControllerRemoveHealthReport = `UPDATE machines SET health_reports = (health_reports #- $1) WHERE id = $2 RETURNING id`

	// machine_topology::update_firmware_version_by_machine_id
	// (machine_topology.rs:162)
	sqlControllerUpdateFirmwareVersion = `UPDATE machine_topologies mt SET topology =
                        jsonb_set(jsonb_set(topology, '{bmc_info}',
                            jsonb_set(topology->'bmc_info', '{firmware_version}', $2)),
                            '{discovery_data}',
                                 jsonb_set(topology->'discovery_data', '{Info}',
                                            jsonb_set(topology->'discovery_data'->'Info', '{dmi_data}',
                                                         jsonb_set(topology->'discovery_data'->'Info'->'dmi_data', '{bios_version}', $3))
                        ))
                    WHERE mt.machine_id = $1
                        AND topology->'discovery_data'->'Info'->'dmi_data'->'bios_version' IS NOT NULL;`

	// machine_interface_snapshot_query!() (machine_interface.rs:187)
	sqlControllerMachineInterfaceSnapshot = `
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

	// machine_interface::find_by_ip (machine_interface.rs:744)
	sqlControllerFindInterfaceByIP = sqlControllerMachineInterfaceSnapshot + ` INNER JOIN machine_interface_addresses mia on mia.interface_id=mi.id
        WHERE mia.address = $1::inet`

	// dpa_interface::find_by_machine_id (dpa_interface.rs:317) with
	// DpaSearchConfig { only_svpc: false, only_astra: false }.
	sqlControllerFindDpaInterfaces = "SELECT row_to_json(m.*) from (select * from dpa_interfaces WHERE deleted is NULL AND machine_id = $1" + ") m"
)

// healthReportPath is the JSONB path health_report::insert_health_report
// and remove_health_report bind.
func healthReportPath(mode machinemodel.HealthReportApplyMode, source string) []string {
	if mode == machinemodel.HealthReportApplyModeReplace {
		return []string{"replace"}
	}
	return []string{"merges", source}
}

// InsertHealthReport is machine::insert_health_report (machine.rs:2131):
// store report in the machine's health_reports column, under
// merges.<report.Source> in Merge mode or as `replace` in Replace mode. The
// report is written as given (its source and timestamps are not changed).
//
// With noOverwrite the write happens only if no merge report of the same
// source exists. A machine that does not exist, or with noOverwrite an
// existing report, is sqlx's RowNotFound (sql.ErrNoRows in the QueryError).
func InsertHealthReport(ctx context.Context, q Querier, id machinemodel.MachineID, mode machinemodel.HealthReportApplyMode, report machinemodel.HealthReport, noOverwrite bool) error {
	reportJSON, err := jsonArg(report.NormalizedForSerde())
	if err != nil {
		return err
	}
	path := healthReportPath(mode, report.Source)
	var updated string
	if noOverwrite {
		if err := q.QueryRowContext(ctx, sqlControllerInsertHealthReportNoOverwrite, path, reportJSON, id.String(), report.Source).Scan(&updated); err != nil {
			return queryErr("insert health report override", err)
		}
		return nil
	}
	if err := q.QueryRowContext(ctx, sqlControllerInsertHealthReport, path, reportJSON, id.String()).Scan(&updated); err != nil {
		return queryErr("insert machines health report", err)
	}
	return nil
}

// RemoveHealthReport is machine::remove_health_report (machine.rs:2177):
// remove merges.<source> (Merge mode) or `replace` (Replace mode) from the
// machine's health_reports. Removing a report that is not there succeeds; a
// machine that does not exist is sqlx's RowNotFound.
func RemoveHealthReport(ctx context.Context, q Querier, id machinemodel.MachineID, mode machinemodel.HealthReportApplyMode, source string) error {
	var updated string
	if err := q.QueryRowContext(ctx, sqlControllerRemoveHealthReport, healthReportPath(mode, source), id.String()).Scan(&updated); err != nil {
		return queryErr("remove machines health report", err)
	}
	return nil
}

// ClearScoutTimeoutAlert is MachineStateHandler::clear_scout_timeout_alert
// (crates/machine-controller/src/handler.rs:883): remove the "scout" merge
// report of the host.
func ClearScoutTimeoutAlert(ctx context.Context, q Querier, hostID machinemodel.HostMachineID) error {
	return RemoveHealthReport(ctx, q, hostID.MachineID, machinemodel.HealthReportApplyModeMerge, machinemodel.ScoutHealthReportSource)
}

// HealthHistoryTableID is health_history::HealthHistoryTableId
// (health_history.rs:63).
type HealthHistoryTableID int

const (
	HealthHistoryTableMachine HealthHistoryTableID = iota
	HealthHistoryTableSwitch
	HealthHistoryTablePowerShelf
	HealthHistoryTableRack
)

// SQLTable is HealthHistoryTableId::sql_table.
func (t HealthHistoryTableID) SQLTable() string {
	switch t {
	case HealthHistoryTableSwitch:
		return "switch_health_history"
	case HealthHistoryTablePowerShelf:
		return "power_shelf_health_history"
	case HealthHistoryTableRack:
		return "rack_health_history"
	}
	return "machine_health_history"
}

// healthHistoryPersistQuery is persist_query!(table) (health_history.rs:133).
//
// The two marked casts are not in Core's text. sqlx sends the bind types
// (text for $3, timestamptz for $4) with the statement; pgx through
// database/sql does not, and Postgres then types the bare `$3` and `$4`
// select items as text, which the INSERT cannot assign to the timestamptz
// column `time`.
func healthHistoryPersistQuery(table string) string {
	return `WITH new_history_record as(
            SELECT $1 as object_id,
            $2::jsonb as health,
            $3 as health_hash,
            $4` + healthHistoryTimeCast + ` as time
        ),
        last_history_record as(
            SELECT health_hash FROM ` + table + `
            WHERE object_id = $1
            ORDER BY id DESC
            LIMIT 1
        )
        INSERT INTO ` + table + ` (object_id, health, health_hash, time)
        SELECT * FROM new_history_record
        WHERE NOT EXISTS (SELECT health_hash FROM last_history_record WHERE last_history_record.health_hash = new_history_record.health_hash);`
}

// healthHistoryTimeCast is the explicit type of persist's $4; see
// healthHistoryPersistQuery.
const healthHistoryTimeCast = "::timestamptz"

// PersistHealthHistory is health_history::persist (health_history.rs:153):
// append a health history record for the object unless its newest record has
// the same hash (HealthReport::hash_without_timestamps through FxHasher).
// now is the record's time; Core uses chrono::Utc::now().
func PersistHealthHistory(ctx context.Context, q Querier, table HealthHistoryTableID, objectID string, health machinemodel.HealthReport, now time.Time) error {
	healthJSON, err := jsonArg(health.NormalizedForSerde())
	if err != nil {
		return err
	}
	query := healthHistoryPersistQuery(table.SQLTable())
	if _, err := q.ExecContext(ctx, query, objectID, healthJSON, health.HealthHistoryHash(), now.UTC()); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// PersistMachineHealthHistory is the target of
// MachineWriteOp::PersistMachineHealthHistory (write_ops.rs:135):
// health_history::persist on machine_health_history for the host.
func PersistMachineHealthHistory(ctx context.Context, q Querier, hostID machinemodel.HostMachineID, health machinemodel.HealthReport, now time.Time) error {
	return PersistHealthHistory(ctx, q, HealthHistoryTableMachine, hostID.String(), health, now)
}

// UpdateFirmwareVersionByMachineID is
// machine_topology::update_firmware_version_by_machine_id
// (machine_topology.rs:155), the target of
// MachineWriteOp::UpdateFirmwareVersionByMachineId: set
// topology.bmc_info.firmware_version and
// topology.discovery_data.Info.dmi_data.bios_version of the machine's
// topology rows that already have a bios_version. No matching row is not an
// error.
func UpdateFirmwareVersionByMachineID(ctx context.Context, q Querier, id machinemodel.MachineID, bmcVersion, biosVersion string) error {
	bmcJSON, err := json.Marshal(bmcVersion)
	if err != nil {
		return err
	}
	biosJSON, err := json.Marshal(biosVersion)
	if err != nil {
		return err
	}
	return execute(ctx, q, sqlControllerUpdateFirmwareVersion, id.String(), string(bmcJSON), string(biosJSON))
}

// BmcAccessInfo is carbide_utils::redfish::BmcAccessInfo
// (crates/utils/src/redfish.rs:491): host and port of a BMC and the MAC that
// keys its credentials.
type BmcAccessInfo struct {
	Host       string
	Port       *uint16
	MacAddress net.HardwareAddr
}

// LookupBmcAccessInfo is machine_interface::lookup_bmc_access_info
// (machine_interface.rs:721): the access info of the BMC at ip, whose MAC is
// that of the machine interface holding the address
// (machine_interface::find_by_ip). No such interface is
// NotFoundError{Kind: "Machine Interface"}.
//
// Core decodes the whole interface row; this reads only mac_address.
func LookupBmcAccessInfo(ctx context.Context, q Querier, ip netip.Addr, port *uint16) (*BmcAccessInfo, error) {
	rows, err := q.QueryContext(ctx, sqlControllerFindInterfaceByIP, ip)
	if err != nil {
		return nil, queryErr(sqlControllerFindInterfaceByIP, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryErr(sqlControllerFindInterfaceByIP, err)
	}
	var (
		macText sql.NullString
		discard sql.RawBytes
		dest    = make([]any, len(columns))
		hasMac  bool
	)
	for i, name := range columns {
		if name == "mac_address" {
			dest[i], hasMac = &macText, true
		} else {
			dest[i] = &discard
		}
	}
	if !hasMac {
		return nil, queryErr(sqlControllerFindInterfaceByIP, &machinemodel.ColumnDecodeError{Index: "mac_address", Err: errors.New("no column found for name")})
	}
	// fetch_optional: the first row.
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, queryErr(sqlControllerFindInterfaceByIP, err)
		}
		return nil, &NotFoundError{Kind: "Machine Interface", ID: ip.String()}
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, queryErr(sqlControllerFindInterfaceByIP, err)
	}
	mac, err := nettype.ParseMAC(macText.String)
	if err != nil {
		return nil, queryErr(sqlControllerFindInterfaceByIP, &machinemodel.ColumnDecodeError{Index: "mac_address", Err: err})
	}
	return &BmcAccessInfo{Host: ip.String(), Port: port, MacAddress: mac.HW()}, nil
}

// FindDpaInterfaceRowsByMachineID runs dpa_interface::find_by_machine_id
// (dpa_interface.rs:309) with DpaSearchConfig{only_svpc: false, only_astra:
// false}, the call MachineStateControllerIO::load_object_state makes
// (crates/machine-controller/src/io.rs:92), and returns each row's
// row_to_json text.
//
// Core decodes the rows to model::dpa_interface::DpaInterface; that model is
// not ported, so the rows are returned undecoded and unvalidated.
func FindDpaInterfaceRowsByMachineID(ctx context.Context, q Querier, hostID machinemodel.HostMachineID) ([]json.RawMessage, error) {
	rows, err := q.QueryContext(ctx, sqlControllerFindDpaInterfaces, hostID.String())
	if err != nil {
		return nil, queryErr(sqlControllerFindDpaInterfaces, err)
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, queryErr(sqlControllerFindDpaInterfaces, err)
		}
		out = append(out, json.RawMessage(raw))
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(sqlControllerFindDpaInterfaces, err)
	}
	return out, nil
}

// SnapshotHealthOptions is what derive_aggregate_health needs beyond the
// snapshot: LoadSnapshotOptions.host_health_config and the two process
// inputs Core reads itself.
type SnapshotHealthOptions struct {
	HostHealthConfig machinemodel.HostHealthConfig
	// BuildVersion is Core's carbide_version::v!(build_version), compared
	// with each DPU agent's reported version.
	BuildVersion string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// LoadSnapshotWithHealth is managed_host::load_snapshot (managed_host.rs:42)
// with LoadSnapshotOptions{include_instance_data: true, host_health_config}:
// LoadSnapshot with instance data, followed by derive_aggregate_health
// (managed_host.rs:239). includeHistory is LoadSnapshotOptions.include_history
// (false in the machine state controller, io.rs:79).
//
// The result is nil if the machine has no managed host. dpa_interface_snapshots
// are not part of the Go snapshot; see FindDpaInterfaceRowsByMachineID.
func LoadSnapshotWithHealth(ctx context.Context, q Querier, machineID machinemodel.MachineID, includeHistory bool, health SnapshotHealthOptions) (*machinemodel.ManagedHostStateSnapshot, error) {
	snapshot, err := LoadSnapshot(ctx, q, machineID, LoadSnapshotOptions{IncludeHistory: includeHistory, IncludeInstanceData: true})
	if err != nil || snapshot == nil {
		return nil, err
	}
	now := time.Now
	if health.Now != nil {
		now = health.Now
	}
	snapshot.DeriveAggregateHealth(health.HostHealthConfig, health.BuildVersion, now())
	return snapshot, nil
}
