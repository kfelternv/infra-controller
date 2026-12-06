// Package machinedb is the Go port of NICo Core's machine database layer
// (crates/api-db/src/machine.rs and crates/api-db/src/managed_host.rs).
//
// Every function runs Core's own SQL text against Core's own schema, binds
// the same parameters in the same order and keeps Core's transaction and
// savepoint boundaries. Functions take a Querier, which *sql.DB, *sql.Conn
// and *sql.Tx satisfy; a function documented as needing a transaction must
// be given a *sql.Tx (or a *sql.Conn inside one).
//
// The SQL templates under sql/ are verbatim copies of
// crates/api-db/src/sql; a test compares them when the crates tree is
// present, and another checks each query string below against machine.rs.
package machinedb

import (
	"embed"
	"strings"
	"sync"

	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Querier is the database handle the functions run on.
type Querier = statecontroller.Querier

//go:embed sql/*.template sql/*.snippet
var sqlFiles embed.FS

func mustSQL(name string) string {
	b, err := sqlFiles.ReadFile("sql/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// replaceSQL is queries::replace_sql (queries.rs:41): drop blank and comment
// lines, trim, map each line through f (ok false drops it) and join with a
// space. Rust's str::lines also strips a trailing "\r".
func replaceSQL(input string, f func(line string) (string, bool)) string {
	var kept []string
	for _, line := range strings.Split(strings.TrimSuffix(input, "\n"), "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		if out, ok := f(trimmed); ok {
			kept = append(kept, out)
		}
	}
	return strings.Join(kept, " ")
}

// HardwareInfoScope is model::machine::HardwareInfoScope.
type HardwareInfoScope int

const (
	HardwareInfoFull HardwareInfoScope = iota
	HardwareInfoWithoutComponents
)

// managedHosts is queries::managed_hosts (queries.rs:54).
func managedHosts(includeHistory bool, scope HardwareInfoScope) string {
	return replaceSQL(mustSQL("managed_hosts.sql.template"), func(line string) (string, bool) {
		switch line {
		case "__HISTORY_SELECT__":
			return mustSQL("history_select.snippet"), includeHistory
		case "__HISTORY_JOIN__":
			return mustSQL("managed_host_history_join.snippet"), includeHistory
		case "__TOPOLOGY__":
			if scope == HardwareInfoWithoutComponents {
				return mustSQL("topology_without_components.snippet"), true
			}
			return mustSQL("topology.snippet"), true
		}
		return line, true
	})
}

// machineSnapshots is queries::MACHINE_SNAPSHOTS_{WITH,NO}_HISTORY.
func machineSnapshots(includeHistory bool) string {
	return replaceSQL(mustSQL("machine_snapshots.sql.template"), func(line string) (string, bool) {
		switch line {
		case "__HISTORY_SELECT__":
			return mustSQL("history_select.snippet"), includeHistory
		case "__HISTORY_JOIN__":
			return mustSQL("machine_snapshot_history_join.snippet"), includeHistory
		}
		return line, true
	})
}

var (
	// JSONMachineSnapshotQuery is machine::JSON_MACHINE_SNAPSHOT_QUERY
	// (machine.rs:103). Filters appended to it must constrain m.id.
	JSONMachineSnapshotQuery = sync.OnceValue(func() string {
		return "SELECT row_to_json(m.*) FROM (" + machineSnapshots(false) + ") m INNER JOIN machines ON machines.id = m.id"
	})
	// JSONMachineSnapshotWithHistoryQuery is
	// machine::JSON_MACHINE_SNAPSHOT_WITH_HISTORY_QUERY (machine.rs:95).
	JSONMachineSnapshotWithHistoryQuery = sync.OnceValue(func() string {
		return "SELECT row_to_json(m.*) FROM (" + machineSnapshots(true) + ") m INNER JOIN machines ON machines.id = m.id"
	})

	findDpusByHostMachineIDQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlFindDpusByHostMachineIDTail
	})
	findHostByDpuMachineIDQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlFindHostByDpuMachineIDTail
	})
	findByValidationIDQuery = sync.OnceValue(func() string {
		return JSONMachineSnapshotQuery() + sqlFindByValidationIDTail
	})
)

// withInstances is managed_host::with_instances (managed_host.rs:354).
func withInstances(managedHosts string) string {
	return strings.Replace(sqlWithInstances, "{managed_hosts}", managedHosts, 1)
}

type snapshotQueryKey struct {
	scope              HardwareInfoScope
	instances, history bool
}

var (
	snapshotQueryMu    sync.Mutex
	snapshotQueryCache = map[snapshotQueryKey]string{}
)

// managedHostSnapshotsQuery is managed_host::managed_host_snapshots_query
// (managed_host.rs:377).
func managedHostSnapshotsQuery(options LoadSnapshotOptions, scope HardwareInfoScope) string {
	key := snapshotQueryKey{scope, options.IncludeInstanceData, options.IncludeHistory}
	snapshotQueryMu.Lock()
	defer snapshotQueryMu.Unlock()
	if q, ok := snapshotQueryCache[key]; ok {
		return q
	}
	q := managedHosts(key.history, key.scope)
	if key.instances {
		q = withInstances(q)
	}
	snapshotQueryCache[key] = q
	return q
}

// The SQL below is Core's text, byte for byte (TestSQLMatchesCore).

const (
	sqlFindDpuID = "SELECT id FROM machines WHERE id = $1"

	sqlDatabaseNow = "SELECT clock_timestamp()"

	sqlLockByIDForUpdate            = "SELECT id FROM machines WHERE id = $1 FOR UPDATE"
	sqlMachineGroupMemberIDs        = "SELECT id FROM machine_group_member_ids($1)"
	sqlTryLockByIDForUpdate         = "SELECT id FROM machines WHERE id = $1 FOR UPDATE SKIP LOCKED"
	sqlTryLockByIDForNoKeyUpdate    = "SELECT id FROM machines WHERE id = $1 FOR NO KEY UPDATE SKIP LOCKED"
	sqlTryLockMachineStateHistory   = "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 'machine_state_history'::regclass::bigint))"
	sqlLockMachineStateHistory      = "SELECT pg_advisory_xact_lock(hashtextextended($1, 'machine_state_history'::regclass::bigint))"
	sqlLockControllerStateSelectRow = "SELECT id FROM machines\n                 WHERE id = $1 AND controller_state_version = $2 FOR UPDATE"

	sqlFindExistingMachine = `
    -- Start from machines already associated with the observed MAC.
    SELECT m.id FROM
    machines m
    INNER JOIN machine_interfaces mi
        ON m.id = mi.machine_id
    INNER JOIN network_segments ns
        ON mi.segment_id = ns.id
    WHERE
        mi.mac_address = $1::macaddr
        AND
        -- BMC interfaces are not host identity for DHCP discovery.
        mi.interface_type != 'Bmc'
        AND
        -- Keep segments that own the relay address.
        EXISTS (
            SELECT 1
            FROM network_prefixes np
            WHERE np.segment_id = ns.id
            AND (
                -- Accept this candidate segment when one of its own prefixes
                -- has the exact DHCPv6 relay link-address.
                np.dhcpv6_link_address = $2::inet
                OR (
                    -- This check is intentionally global, not redundant:
                    -- prefix fallback is allowed only when no segment anywhere
                    -- has an exact DHCPv6 link-address claim for this relay.
                    NOT EXISTS (
                        SELECT 1
                        FROM network_prefixes exact_np
                        WHERE exact_np.dhcpv6_link_address = $2::inet
                    )
                    -- With no exact claim, IPv4/v6 prefix containment can match
                    -- the segment that owns the relay address.
                    AND $2::inet <<= np.prefix
                )
            )
        )`

	sqlAdvance = "UPDATE machines SET controller_state_version=$1, controller_state=$2 WHERE id=$3 RETURNING id"

	sqlCreate = `INSERT INTO machines(
                            id, controller_state_version, controller_state, network_config_version, network_config, machine_state_model_version, asn, version, name, description, labels, rack_id, hw_sku, dpf, host_profile, spx_multiplane)
                            VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::json, $12, $13, $14, $15, $16) RETURNING id`

	sqlTryUpdateControllerState = `
        UPDATE machines
        SET controller_state_version = $1, controller_state = $2
        WHERE id = $3 AND controller_state_version = $4
          AND ($5::jsonb IS NULL OR machine_maintenance_requested = $5::jsonb - 'action_id'
               OR (controller_state->>'state' = 'maintenance' AND controller_state->'request' = $5::jsonb))
          AND ($6::jsonb IS NULL OR force_delete_requires_admin_ack IS NULL OR controller_state != $6::jsonb)
        RETURNING id
    `

	sqlUpdateControllerStateOutcome = "UPDATE machines SET controller_state_outcome=$1 WHERE id=$2"

	sqlFindDpusByHostMachineIDTail = `
                WHERE m.id = ANY(ARRAY(
                    SELECT mi.attached_dpu_machine_id FROM machine_interfaces mi
                    WHERE mi.machine_id = $1
                    AND mi.interface_type != 'Bmc'
                    AND mi.attached_dpu_machine_id IS NOT NULL))`

	sqlFindHostByDpuMachineIDTail = ` WHERE m.id = ANY(ARRAY(
                    SELECT mi.machine_id FROM machine_interfaces mi
                    WHERE mi.attached_dpu_machine_id = $1
                    AND mi.interface_type != 'Bmc'
                    AND mi.attached_dpu_machine_id != mi.machine_id))`

	sqlFindByValidationIDTail = `
                WHERE m.discovery_machine_validation_id = $1
                OR m.cleanup_machine_validation_id = $1
                OR m.on_demand_machine_validation_id = $1`

	sqlLookupHostStateByDpuMachineID = `SELECT m.id, m.controller_state
        FROM machines m
        INNER JOIN machine_interfaces mi ON m.id = mi.machine_id
        WHERE mi.attached_dpu_machine_id = $1
          AND mi.interface_type != 'Bmc'
          AND mi.attached_dpu_machine_id != mi.machine_id
        LIMIT 1`

	sqlFindStatesByIDs        = "SELECT id, controller_state FROM machines WHERE id = ANY($1) ORDER BY id"
	sqlLookupManagedHostState = "SELECT controller_state FROM machines WHERE id = $1"

	sqlDpuHostAssociations = `SELECT mi.attached_dpu_machine_id, mi.machine_id
            FROM machine_interfaces mi
            WHERE mi.attached_dpu_machine_id != mi.machine_id
            AND mi.interface_type != 'Bmc'
            AND mi.attached_dpu_machine_id = ANY($1)`

	sqlLoadHostIDs = "SELECT id FROM machines WHERE NOT starts_with(id, $1)"

	sqlWithInstances = `
        SELECT m.*, COALESCE(row_to_json(i.*), 'null') AS instance,
            COALESCE((
                SELECT jsonb_agg(to_jsonb(selector))
                FROM extension_service_chain_selectors selector
                WHERE i.network_config->'service_interfaces' <> '[]'::jsonb
                  AND selector.service_id IN (
                      SELECT (attachment->>'service_id')::uuid
                      FROM jsonb_array_elements(
                          COALESCE(i.extension_services_config->'service_configs', '[]'::jsonb)
                      ) attachment
                  )
            ), '[]'::jsonb) AS service_vpc_chain_selectors
        FROM ({managed_hosts}) m
        LEFT JOIN instances i ON i.machine_id = m.id
        `

	// Setters.
	sqlUpdateRebootTime            = "UPDATE machines SET last_reboot_time=clock_timestamp() WHERE id=$1 RETURNING id"
	sqlRecordRebootRequest         = "UPDATE machines SET last_reboot_requested=$1 WHERE id=$2 RETURNING id"
	sqlSelectLastRebootRequested   = "SELECT last_reboot_requested FROM machines WHERE id=$1 FOR NO KEY UPDATE"
	sqlUpdateRestartVerification   = "UPDATE machines\n                 SET last_reboot_requested = last_reboot_requested || jsonb_build_object(\n                     'restart_verified', $1::boolean, 'verification_attempts', $2::integer)\n                 WHERE id=$3 RETURNING id"
	sqlUpdateCleanupTime           = "UPDATE machines SET last_cleanup_time=clock_timestamp() WHERE id=$1 RETURNING id"
	sqlSetCleanupTime              = "UPDATE machines SET last_cleanup_time=$1 WHERE id=$2 RETURNING id"
	sqlClearCleanupTime            = "UPDATE machines SET last_cleanup_time=NULL WHERE id=$1 RETURNING id"
	sqlUpdateBiosPasswordSetTime   = "UPDATE machines SET bios_password_set_time=NOW() WHERE id=$1 RETURNING id"
	sqlClearBiosPasswordSetTime    = "UPDATE machines SET bios_password_set_time=NULL WHERE id=$1 RETURNING id"
	sqlUpdateDiscoveryTime         = "UPDATE machines SET last_discovery_time=clock_timestamp() WHERE id=$1 RETURNING id"
	sqlUpdateScoutContactTime      = "UPDATE machines SET last_scout_contact_time=NOW() WHERE id=$1 RETURNING id"
	sqlUpdateLastScoutObservedVer  = "UPDATE machines SET last_scout_observed_version=$2 WHERE id=$1 RETURNING id"
	sqlUpdateFailureDetails        = "UPDATE machines SET failure_details = $1::json WHERE id = $2 RETURNING id"
	sqlUpdateMachineValidationTime = "UPDATE machines SET last_machine_validation_time=clock_timestamp() WHERE id=$1 RETURNING id"
	sqlSetFirmwareAutoupdate       = "UPDATE machines SET firmware_autoupdate = $1 WHERE id = $2"
	sqlUpdateRackFwDetails         = "UPDATE machines SET rack_fw_details = $1, updated = NOW() WHERE id = $2 RETURNING id"
	sqlSetMachineValidationRequest = "UPDATE machines SET on_demand_machine_validation_request=$2 WHERE id=$1 RETURNING id"
	// Core's text is to_jsonb($1). to_jsonb is polymorphic, so the server
	// must know the parameter's type when it parses the statement: sqlx
	// sends the type of every bind (bool here), pgx through database/sql
	// sends none and the statement fails with "could not determine
	// polymorphic type". The cast states the type sqlx sends.
	sqlModifyDpfState               = "UPDATE machines set dpf = jsonb_set(dpf, '{enabled}', to_jsonb($1::boolean)) WHERE id=$2"
	sqlMarkIngestionDoneWithDpf     = "UPDATE machines set dpf = jsonb_set(dpf, '{used_for_ingestion}', to_jsonb(true)) WHERE id=$1"
	sqlLockInterfacesForStableSync  = "SELECT id FROM machine_interfaces WHERE machine_id = $1 ORDER BY id FOR UPDATE"
	sqlDeleteDpaInterfacesForSync   = "DELETE FROM dpa_interfaces WHERE machine_id=$1 AND mac_address IN (SELECT mac_address FROM dpa_interfaces WHERE machine_id=$2)"
	sqlUpdateMachineID              = "UPDATE machines SET id=$1 WHERE id=$2 RETURNING id"
	sqlUpdateMachineNameForSync     = "UPDATE machines SET name=$1 WHERE id=$2 AND name=$3"
	sqlUpdateHealthHistoryObjectIDs = "UPDATE machine_health_history SET object_id=$1 WHERE object_id=$2"

	sqlUpdateMetadata = `UPDATE machines SET
            version=$1,
            name=$2, description=$3, labels=$4::jsonb
            WHERE id=$5 AND version=$6
            RETURNING id`

	sqlUpdateNetworkStatusObservation = `UPDATE machines SET network_status_observation =
                    ($1::jsonb - 'accepted_lldp_snapshot_fingerprint')
                    || CASE
                        WHEN network_status_observation ? 'accepted_lldp_snapshot_fingerprint'
                        THEN jsonb_build_object(
                            'accepted_lldp_snapshot_fingerprint',
                            network_status_observation->'accepted_lldp_snapshot_fingerprint'
                        )
                        ELSE '{}'::jsonb
                    END
                WHERE id = $2 AND
                (
                    (network_status_observation->>'observed_at' IS NULL)
                    OR ((network_status_observation->>'observed_at')::timestamp
                        <= ($1::jsonb->>'observed_at')::timestamp)
                ) RETURNING id`

	// power_options::create (power_options.rs:30) with
	// PowerOptions::db_table_columns() expanded.
	sqlCreatePowerOptions = "INSERT INTO power_options ( host_id ) VALUES ($1) RETURNING host_id, last_fetched_updated_at, last_fetched_next_try_at, last_fetched_power_state, last_fetched_off_counter, desired_power_state_version, desired_power_state, wait_until_time_before_performing_next_power_action, tried_triggering_on_at, tried_triggering_on_counter"

	// sqlx's nested transaction statements at depth 1.
	sqlSavepoint         = "SAVEPOINT _sqlx_savepoint_1"
	sqlReleaseSavepoint  = "RELEASE SAVEPOINT _sqlx_savepoint_1"
	sqlRollbackSavepoint = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_1"
)
