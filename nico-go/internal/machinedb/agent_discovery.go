package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The DB functions DiscoverMachine needs beyond the machines-table port:
// machine topologies (crates/api-db/src/machine_topology.rs), the machine
// creation identity (crates/api-db/src/machine/creation_identity.rs) and the
// conditional network-config and ASN writes DPU loopback and ASN attachment
// use (crates/api-db/src/machine.rs).

// FailedPreconditionError is DatabaseError::FailedPrecondition.
type FailedPreconditionError struct{ Message string }

func (e *FailedPreconditionError) Error() string { return e.Message }

// --- machine topologies -----------------------------------------------------------

// MachineTopology is model::machine::topology::MachineTopology, with the
// topology column kept as the JSON text Core stores.
type MachineTopology struct {
	MachineID            machinemodel.MachineID
	Topology             json.RawMessage
	Created              time.Time
	Updated              time.Time
	TopologyUpdateNeeded bool
}

// machineTopologyColumns is MachineTopology::db_table_columns().
const machineTopologyColumns = "machine_id, topology, created, updated, topology_update_needed"

const (
	sqlTopologyFindByMachineIDs = "SELECT " + machineTopologyColumns + " FROM machine_topologies WHERE machine_id=ANY($1)"
	sqlTopologyUpdate           = "UPDATE machine_topologies SET topology=jsonb_set(topology, '{discovery_data}', $2::jsonb), topology_update_needed=false, updated=NOW() WHERE machine_id=$1 RETURNING " + machineTopologyColumns
	sqlTopologyInsert           = "INSERT INTO machine_topologies VALUES ($1, $2::json) RETURNING " + machineTopologyColumns
	sqlTopologySetUpdateNeeded  = "UPDATE machine_topologies SET topology_update_needed=$2 WHERE machine_id=$1 RETURNING machine_id"

	topologyMachineIDForeignKey = "machine_topologies_machine_id_fkey"
)

func scanTopology(row interface{ Scan(...any) error }) (*MachineTopology, error) {
	var (
		t        MachineTopology
		topology string
		needed   sql.NullBool
	)
	if err := row.Scan(&t.MachineID, &topology, &t.Created, &t.Updated, &needed); err != nil {
		return nil, err
	}
	t.Topology = json.RawMessage(topology)
	t.TopologyUpdateNeeded = needed.Bool
	return &t, nil
}

// FindLatestTopology is machine_topology::find_latest_by_machine_ids
// (machine_topology.rs:226) for one machine: of the rows of that machine,
// the one created last. nil when there is none.
func FindLatestTopology(ctx context.Context, q Querier, id machinemodel.MachineID) (*MachineTopology, error) {
	rows, err := q.QueryContext(ctx, sqlTopologyFindByMachineIDs, []string{id.String()})
	if err != nil {
		return nil, queryErr(sqlTopologyFindByMachineIDs, err)
	}
	defer rows.Close()
	var latest *MachineTopology
	for rows.Next() {
		t, err := scanTopology(rows)
		if err != nil {
			return nil, queryErr(sqlTopologyFindByMachineIDs, err)
		}
		// reduce(|t1, t2| if t1.created() > t2.created() { t1 } else { t2 })
		if latest == nil || !latest.Created.After(t.Created) {
			latest = t
		}
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(sqlTopologyFindByMachineIDs, err)
	}
	return latest, nil
}

// SetTopologyUpdateNeeded is machine_topology::set_topology_update_needed
// (machine_topology.rs:468).
func SetTopologyUpdateNeeded(ctx context.Context, q Querier, id machinemodel.MachineID, value bool) error {
	return fetchOneID(ctx, q, sqlTopologySetUpdateNeeded, id.String(), value)
}

// topologyDiscoveryData is model::machine::topology::DiscoveryData.
type topologyDiscoveryData struct {
	Info *explorermodel.HardwareInfo `json:"Info"`
}

// topologyData is model::machine::topology::TopologyData.
type topologyData struct {
	DiscoveryData topologyDiscoveryData `json:"discovery_data"`
	BmcInfo       explorermodel.BmcInfo `json:"bmc_info"`
}

// topologyJSON encodes a value bound as sqlx::types::Json. The column is
// jsonb, so encoding/json's escaping of <, > and & stores the same value.
func topologyJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// CreateOrUpdateTopology is machine_topology::create_or_update
// (machine_topology.rs:64): insert the machine's topology with the hardware
// info; when a row exists, replace its discovery data only if the row is
// flagged topology_update_needed.
func CreateOrUpdateTopology(ctx context.Context, q Querier, id machinemodel.MachineID, hardwareInfo *explorermodel.HardwareInfo) (*MachineTopology, error) {
	existing, err := FindLatestTopology(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if !existing.TopologyUpdateNeeded {
			return existing, nil
		}
		// update (machine_topology.rs:37)
		discoveryData, err := topologyJSON(topologyDiscoveryData{Info: hardwareInfo})
		if err != nil {
			return nil, err
		}
		updated, err := scanTopology(q.QueryRowContext(ctx, sqlTopologyUpdate, id.String(), discoveryData))
		if err != nil {
			return nil, queryErr(sqlTopologyUpdate, err)
		}
		return updated, nil
	}

	data, err := topologyJSON(topologyData{DiscoveryData: topologyDiscoveryData{Info: hardwareInfo}})
	if err != nil {
		return nil, err
	}
	created, err := scanTopology(q.QueryRowContext(ctx, sqlTopologyInsert, id.String(), data))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == topologyMachineIDForeignKey {
			return nil, &FailedPreconditionError{Message: fmt.Sprintf("Machine topology machine_id foreign key violation: %s", sqlxDatabaseErrorDisplay(pgErr))}
		}
		return nil, queryErr(sqlTopologyInsert, err)
	}
	return created, nil
}

// sqlxDatabaseErrorDisplay is the Display of sqlx::Error::Database:
// "error returned from database: {message}".
func sqlxDatabaseErrorDisplay(pgErr *pgconn.PgError) string {
	return "error returned from database: " + pgErr.Message
}

// CreateOrUpdateTopologyWithBomValidation is
// machine_topology::create_or_update_with_bom_validation
// (machine_topology.rs:130): with BOM validation enabled, a topology whose
// last accepted update is older than a day is flagged for update first.
func CreateOrUpdateTopologyWithBomValidation(ctx context.Context, q Querier, id machinemodel.MachineID, hardwareInfo *explorermodel.HardwareInfo, bomValidationEnabled bool) (*MachineTopology, error) {
	existing, err := FindLatestTopology(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		age := time.Since(existing.Updated)
		if bomValidationEnabled && age > 24*time.Hour {
			if err := SetTopologyUpdateNeeded(ctx, q, id, true); err != nil {
				return nil, err
			}
		}
	}
	return CreateOrUpdateTopology(ctx, q, id, hardwareInfo)
}

// --- machine creation identity ------------------------------------------------------

// MachineCreationIdentity is db::machine::MachineCreationIdentity
// (machine/creation_identity.rs:20).
type MachineCreationIdentity struct {
	Created       *time.Time
	LastHistoryID *int64
	ForceDeleting bool
}

const sqlCaptureCreationIdentity = `WITH current_machine AS MATERIALIZED (
            SELECT created, controller_state = $2::jsonb AS force_deleting
            FROM machines WHERE id = $1
        ) SELECT
            (SELECT created FROM current_machine),
            CASE WHEN EXISTS (SELECT 1 FROM current_machine) THEN NULL::bigint
                ELSE (
                    SELECT max(id) FROM (
                        SELECT id FROM machine_state_history WHERE object_id = $1 OFFSET 0
                    ) history
                )
            END,
            (SELECT force_deleting FROM current_machine)`

func forceDeletionStateJSON() (string, error) {
	return jsonArg(machinemodel.ManagedHostState(machinemodel.ManagedHostStateForceDeletion{}))
}

// CaptureMachineCreationIdentity is MachineCreationIdentity::capture.
func CaptureMachineCreationIdentity(ctx context.Context, q Querier, id machinemodel.MachineID) (MachineCreationIdentity, error) {
	var out MachineCreationIdentity
	forceDeletion, err := forceDeletionStateJSON()
	if err != nil {
		return out, err
	}
	var (
		created       sql.NullTime
		lastHistoryID sql.NullInt64
		forceDeleting sql.NullBool
	)
	if err := q.QueryRowContext(ctx, sqlCaptureCreationIdentity, id.String(), forceDeletion).Scan(&created, &lastHistoryID, &forceDeleting); err != nil {
		return out, queryErr(sqlCaptureCreationIdentity, err)
	}
	if created.Valid {
		out.Created = &created.Time
	}
	if lastHistoryID.Valid {
		out.LastHistoryID = &lastHistoryID.Int64
	}
	out.ForceDeleting = forceDeleting.Bool
	return out, nil
}

func (i MachineCreationIdentity) equal(o MachineCreationIdentity) bool {
	if (i.Created == nil) != (o.Created == nil) || (i.Created != nil && !i.Created.Equal(*o.Created)) {
		return false
	}
	if (i.LastHistoryID == nil) != (o.LastHistoryID == nil) || (i.LastHistoryID != nil && *i.LastHistoryID != *o.LastHistoryID) {
		return false
	}
	return i.ForceDeleting == o.ForceDeleting
}

// Check is MachineCreationIdentity::check: the machine must not be force
// deleting and must still be the lifetime that was captured.
func (i MachineCreationIdentity) Check(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	current, err := CaptureMachineCreationIdentity(ctx, q, id)
	if err != nil {
		return err
	}
	if current.ForceDeleting {
		return &FailedPreconditionError{Message: fmt.Sprintf("machine %s is being force deleted", id)}
	}
	if !current.equal(i) {
		return &FailedPreconditionError{Message: fmt.Sprintf("machine %s lifetime changed during preparation", id)}
	}
	return nil
}

// --- network config and ASN -----------------------------------------------------------

const sqlGetNetworkConfig = "SELECT network_config, network_config_version FROM machines WHERE id=$1"

// GetNetworkConfig is machine::get_network_config (machine.rs:4684).
func GetNetworkConfig(ctx context.Context, q Querier, id machinemodel.MachineID) (configversion.Versioned[machinemodel.ManagedHostNetworkConfig], error) {
	var (
		out     configversion.Versioned[machinemodel.ManagedHostNetworkConfig]
		config  string
		version configversion.ConfigVersion
	)
	if err := q.QueryRowContext(ctx, sqlGetNetworkConfig, id.String()).Scan(&config, &version); err != nil {
		return out, queryErr(sqlGetNetworkConfig, err)
	}
	if err := machinemodel.Unmarshal([]byte(config), &out.Value); err != nil {
		return out, queryErr(sqlGetNetworkConfig, err)
	}
	out.Version = version
	return out, nil
}

const sqlGetAsn = "SELECT asn FROM machines WHERE id = $1"

// GetAsn is machine::get_asn (machine.rs:4386).
func GetAsn(ctx context.Context, q Querier, id machinemodel.MachineID) (*uint32, error) {
	var asn sql.NullInt64
	if err := q.QueryRowContext(ctx, sqlGetAsn, id.String()).Scan(&asn); err != nil {
		return nil, queryErr(sqlGetAsn, err)
	}
	if !asn.Valid {
		return nil, nil
	}
	if asn.Int64 < 0 || asn.Int64 > 0xFFFFFFFF {
		return nil, &InternalError{Message: "out of range integral type conversion attempted"}
	}
	v := uint32(asn.Int64)
	return &v, nil
}

const sqlTryUpdateAsnForCreated = `UPDATE machines SET asn = $1 WHERE id = $2 AND created = $3
        AND asn IS NULL AND controller_state != $4::jsonb`

// TryUpdateAsnForCreated is machine::try_update_asn_for_created
// (machine.rs:4407). applied false is MachineAsnNotCurrent.
func TryUpdateAsnForCreated(ctx context.Context, q Querier, id machinemodel.MachineID, created time.Time, asn uint32) (applied bool, err error) {
	forceDeletion, err := forceDeletionStateJSON()
	if err != nil {
		return false, err
	}
	res, err := q.ExecContext(ctx, sqlTryUpdateAsnForCreated, int64(asn), id.String(), created, forceDeletion)
	if err != nil {
		return false, queryErr(sqlTryUpdateAsnForCreated, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, queryErr(sqlTryUpdateAsnForCreated, err)
	}
	return n != 0, nil
}

// try_update_network_config_inner (machine.rs:2380). $5 and $8 carry an
// explicit ::boolean cast: sqlx sends the bind type, database/sql does not.
const (
	sqlTryUpdateNetworkConfigTarget = `UPDATE machines SET network_config_version=$1, network_config=$2::json
            WHERE id=$3 AND network_config_version=$4
              AND (NOT $5::boolean OR controller_state != $6::jsonb)
              AND ($7::timestamptz IS NULL OR created = $7)
              AND (NOT $8::boolean OR force_delete_requires_admin_ack IS NULL
                   OR network_config->'use_admin_network' = 'false'::jsonb)
            RETURNING id`
	sqlNetworkConfigLockGroup = `
                WITH locked_group AS MATERIALIZED (
                    SELECT m.id
                    FROM machines AS m
                    WHERE m.id != $2
                      AND m.id IN (SELECT id FROM machine_group_member_ids($2))
                    ORDER BY m.id COLLATE "C"
                    FOR NO KEY UPDATE OF m
            `
	sqlNetworkConfigUpdateGroup = `
                )
                UPDATE machines AS m
                SET network_config_version = $1
                FROM locked_group AS g
                WHERE m.id = g.id
            `
)

// TryUpdateNetworkConfigForCreated is
// machine::try_update_network_config_for_created (machine.rs:2292): write
// the network config and bump its version if the row still is at
// expectedVersion, is the lifetime created at `created` and is not being
// force deleted; then carry the new version to the other members of the
// machine's group. applied false is MachineNetworkConfigNotCurrent.
func TryUpdateNetworkConfigForCreated(ctx context.Context, q Querier, id machinemodel.MachineID, created time.Time, expectedVersion configversion.ConfigVersion, newState machinemodel.ManagedHostNetworkConfig) (applied bool, err error) {
	nextVersion := expectedVersion.Increment()
	stateJSON, err := jsonArg(newState)
	if err != nil {
		return false, err
	}
	forceDeletion, err := forceDeletionStateJSON()
	if err != nil {
		return false, err
	}
	fenceAdminToTenant := id.MachineType() == machinemodel.MachineTypeHost &&
		newState.UseAdminNetwork != nil && !*newState.UseAdminNetwork
	var updated string
	err = q.QueryRowContext(ctx, sqlTryUpdateNetworkConfigTarget,
		nextVersion, stateJSON, id.String(), expectedVersion, true, forceDeletion, created, fenceAdminToTenant,
	).Scan(&updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, queryErr(sqlTryUpdateNetworkConfigTarget, err)
	}
	groupQuery := sqlNetworkConfigLockGroup + sqlNetworkConfigUpdateGroup
	if id.IsDpu() {
		groupQuery = sqlNetworkConfigLockGroup + " NOWAIT" + sqlNetworkConfigUpdateGroup
	}
	if _, err := q.ExecContext(ctx, groupQuery, nextVersion, id.String()); err != nil {
		return false, queryErr(groupQuery, err)
	}
	return true, nil
}

const sqlUpdateNvlinkInfo = "UPDATE machines SET nvlink_info=$1 WHERE id=$2 RETURNING id"

// UpdateNvlinkInfo is machine::update_nvlink_info (machine.rs:4793).
// nvlinkInfoJSON is the serde JSON of model::hardware_info::MachineNvLinkInfo.
func UpdateNvlinkInfo(ctx context.Context, q Querier, id machinemodel.MachineID, nvlinkInfoJSON string) error {
	return fetchOneID(ctx, q, sqlUpdateNvlinkInfo, nvlinkInfoJSON, id.String())
}
