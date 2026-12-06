package machinedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// MachineSearchConfig is model::machine::MachineSearchConfig. Find uses
// IncludeHistory, OnlyMaintenance, OnlyQuarantine, InstanceTypeID, RackID
// and ForUpdate, as Core's find does; FindMachineIDs uses the rest.
type MachineSearchConfig struct {
	IncludeDpus          bool
	IncludeHistory       bool
	IncludePredictedHost bool
	OnlyMaintenance      bool
	OnlyQuarantine       bool
	ExcludeHosts         bool
	InstanceTypeID       *string
	ForUpdate            bool
	MnnvlOnly            bool
	OnlyWithPowerState   *string
	OnlyWithHealthAlert  *string
	RackID               *string
	ControllerState      *string
}

// ObjectFilter is db::ObjectFilter over machine ids.
type ObjectFilter struct {
	kind int
	ids  []machinemodel.MachineID
}

// FilterAll is ObjectFilter::All.
func FilterAll() ObjectFilter { return ObjectFilter{} }

// FilterOne is ObjectFilter::One.
func FilterOne(id machinemodel.MachineID) ObjectFilter {
	return ObjectFilter{kind: 1, ids: []machinemodel.MachineID{id}}
}

// FilterList is ObjectFilter::List.
func FilterList(ids []machinemodel.MachineID) ObjectFilter { return ObjectFilter{kind: 2, ids: ids} }

func idStrings[T fmt.Stringer](ids []T) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// queryBuilder is the part of sqlx::QueryBuilder Core uses: pushed text and
// binds numbered in push order.
type queryBuilder struct {
	sql  strings.Builder
	args []any
}

func newQueryBuilder(init string) *queryBuilder {
	b := &queryBuilder{}
	b.sql.WriteString(init)
	return b
}

func (b *queryBuilder) push(s string) *queryBuilder { b.sql.WriteString(s); return b }

func (b *queryBuilder) pushBind(arg any) *queryBuilder {
	b.args = append(b.args, arg)
	b.sql.WriteString("$" + strconv.Itoa(len(b.args)))
	return b
}

// jsonArg is sqlx::types::Json(v): the serde encoding of v as a JSON
// parameter.
func jsonArg(v any) (string, error) {
	b, err := machinemodel.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// labelsArg is sqlx::types::Json(&metadata.labels); a nil map is serde's
// empty HashMap.
func labelsArg(labels map[string]string) (string, error) {
	if labels == nil {
		return "{}", nil
	}
	b, err := json.Marshal(labels)
	return string(b), err
}

// fetchOneID runs a statement Core runs with fetch_one and a discarded id:
// no row is sqlx::Error::RowNotFound.
func fetchOneID(ctx context.Context, q Querier, query string, args ...any) error {
	var id string
	if err := q.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// fetchOptionalID runs a statement Core runs with fetch_optional.
func fetchOptionalID(ctx context.Context, q Querier, query string, args ...any) (found bool, err error) {
	var id string
	switch err := q.QueryRowContext(ctx, query, args...).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, queryErr(query, err)
	}
	return true, nil
}

func execute(ctx context.Context, q Querier, query string, args ...any) error {
	if _, err := q.ExecContext(ctx, query, args...); err != nil {
		return queryErr(query, err)
	}
	return nil
}

// queryMachines runs a JSON machine snapshot query and decodes every row
// the way `FromRow for Machine` does.
func queryMachines(ctx context.Context, q Querier, query string, args ...any) ([]*machinemodel.Machine, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []*machinemodel.Machine
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, queryErr(query, err)
		}
		m, err := machinemodel.DecodeMachine(raw)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// Find is machine::find (machine.rs:558). Core's generic ID parameter
// narrows the result to DPUs or hosts; here callers get every machine the
// filter selects (AnyMachine).
func Find(ctx context.Context, q Querier, filter ObjectFilter, cfg MachineSearchConfig) ([]*machinemodel.Machine, error) {
	base := JSONMachineSnapshotQuery()
	if cfg.IncludeHistory {
		base = JSONMachineSnapshotWithHistoryQuery()
	}
	b := newQueryBuilder(base + " WHERE TRUE")
	switch filter.kind {
	case 1:
		b.push(" AND m.id= ").pushBind(filter.ids[0].String())
	case 2:
		b.push(" AND m.id=ANY( ").pushBind(idStrings(filter.ids)).push(" ) ")
	}
	if cfg.OnlyMaintenance {
		b.push(" AND m.health_reports->'merges'->'maintenance'->'alerts'->0->>'id' = 'Maintenance' ")
	}
	if cfg.OnlyQuarantine {
		b.push(" AND m.network_config->>'quarantine_state' IS NOT NULL ")
	}
	if cfg.InstanceTypeID != nil {
		b.push(" AND m.instance_type_id = ").pushBind(*cfg.InstanceTypeID)
	}
	if cfg.RackID != nil {
		b.push(" AND m.rack_id = ").pushBind(*cfg.RackID)
	}
	if cfg.ForUpdate {
		b.push(" ORDER BY m.id COLLATE \"C\" ")
		b.push(" FOR UPDATE OF machines ")
	}
	return queryMachines(ctx, q, b.sql.String(), b.args...)
}

// FindOne is machine::find_one (machine.rs:235). It returns nil, nil when
// the machine does not exist.
func FindOne(ctx context.Context, q Querier, id machinemodel.MachineID, cfg MachineSearchConfig) (*machinemodel.Machine, error) {
	machines, err := Find(ctx, q, FilterOne(id), cfg)
	if err != nil || len(machines) == 0 {
		return nil, err
	}
	return machines[len(machines)-1], nil
}

// mnnvlKnownGpuNames is model::hardware_info::MNNVL_KNOWN_GPU_NAMES.
var mnnvlKnownGpuNames = []string{"GB200", "GB300", "VR NVL"}

// mnnvlGpuNameSQLLikeConditions is
// model::hardware_info::mnnvl_gpu_name_sql_like_conditions.
func mnnvlGpuNameSQLLikeConditions() string {
	const sep = "\n                      OR "
	var gpu, dmi []string
	for _, marker := range mnnvlKnownGpuNames {
		gpu = append(gpu, "gpu->>'name' LIKE '%"+marker+"%'")
		dmi = append(dmi, "mt.topology->'discovery_data'->'Info'->'dmi_data'->>'product_name' LIKE '%"+marker+"%'")
	}
	return strings.Join(gpu, sep) + sep + strings.Join(dmi, sep)
}

// FindMachineIDs is machine::find_machine_ids (machine.rs:3290).
func FindMachineIDs(ctx context.Context, q Querier, cfg MachineSearchConfig) ([]machinemodel.MachineID, error) {
	b := newQueryBuilder("SELECT id FROM machines")
	if cfg.MnnvlOnly {
		b.push(" INNER JOIN machine_topologies mt ON machines.id = mt.machine_id")
	}
	if cfg.OnlyWithPowerState != nil {
		b.push(" INNER JOIN power_options po ON po.host_id = machines.id AND po.last_fetched_power_state = ")
		b.pushBind(strings.ToLower(*cfg.OnlyWithPowerState))
		b.push("::host_power_state_t")
	}
	b.push(" WHERE TRUE")
	if cfg.OnlyMaintenance {
		b.push(" AND health_reports->'merges'->'maintenance'->'alerts'->0->>'id' = 'Maintenance'")
	}
	if cfg.OnlyQuarantine {
		b.push(" AND ")
		if cfg.IncludeDpus {
			b.push("(starts_with(id, '" + machinemodel.MachineTypeDpu.IDPrefix() + "') OR network_config->>'quarantine_state' IS NOT NULL) ")
		} else {
			b.push("network_config->>'quarantine_state' IS NOT NULL ")
		}
	}
	if !cfg.IncludeDpus {
		b.push(" AND NOT starts_with(id, '" + machinemodel.MachineTypeDpu.IDPrefix() + "')")
	}
	if cfg.ExcludeHosts {
		b.push(" AND NOT starts_with(id, '" + machinemodel.MachineTypeHost.IDPrefix() + "')")
	}
	if !cfg.IncludePredictedHost {
		b.push(" AND NOT starts_with(id, '" + machinemodel.MachineTypePredictedHost.IDPrefix() + "')")
	}
	if cfg.OnlyWithHealthAlert != nil {
		b.push(" AND jsonb_path_query_array(health_reports, '$.merges.keyvalue().key'::jsonpath) ? ")
		b.pushBind(*cfg.OnlyWithHealthAlert)
		b.push(" AND jsonb_array_length(health_reports->'merges'->")
		b.pushBind(*cfg.OnlyWithHealthAlert)
		b.push("->'alerts') > 0")
	}
	if cfg.MnnvlOnly {
		b.push(`
 AND EXISTS (
                SELECT 1
                FROM jsonb_array_elements(
                    COALESCE(mt.topology->'discovery_data'->'Info'->'gpus', '[]'::jsonb)
                ) AS gpu
                WHERE gpu->'platform_info' IS NOT NULL
                  AND gpu->'platform_info' <> 'null'::jsonb
                  AND (
                      `[1:] + mnnvlGpuNameSQLLikeConditions() + `
                  )
            )`)
	}
	if cfg.InstanceTypeID != nil {
		b.push(" AND instance_type_id = ").pushBind(*cfg.InstanceTypeID)
	}
	if cfg.RackID != nil {
		b.push(" AND rack_id = ").pushBind(*cfg.RackID)
	}
	if cfg.ControllerState != nil {
		b.push(" AND controller_state->>'state' = ").pushBind(*cfg.ControllerState)
	}
	if cfg.ForUpdate {
		b.push(" ORDER BY id ")
		b.push(" FOR UPDATE")
	}
	ids, err := queryMachineIDs(ctx, q, b.sql.String(), b.args...)
	if err != nil {
		var qe *QueryError
		if errors.As(err, &qe) {
			qe.Op = "find_machine_ids"
		}
		return nil, err
	}
	return ids, nil
}

func queryMachineIDs(ctx context.Context, q Querier, query string, args ...any) ([]machinemodel.MachineID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	var out []machinemodel.MachineID
	for rows.Next() {
		var id machinemodel.MachineID
		if err := rows.Scan(&id); err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// FindDpuID is machine::find_dpu_id (machine.rs:252).
func FindDpuID(ctx context.Context, q Querier, id machinemodel.DpuMachineID) (found bool, err error) {
	return fetchOptionalID(ctx, q, sqlFindDpuID, id.String())
}

// DatabaseNow is machine::database_now (machine.rs:335).
func DatabaseNow(ctx context.Context, q Querier) (time.Time, error) {
	var now time.Time
	if err := q.QueryRowContext(ctx, sqlDatabaseNow).Scan(&now); err != nil {
		return time.Time{}, queryErr(sqlDatabaseNow, err)
	}
	return now, nil
}

// LockByIDForUpdate is machine::lock_by_id_for_update (machine.rs:345). A
// missing machine locks nothing and is not an error.
func LockByIDForUpdate(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	_, err := fetchOptionalID(ctx, q, sqlLockByIDForUpdate, id.String())
	return err
}

// TryLockGroupForUpdate is machine::try_lock_group_for_update
// (machine.rs:365): lock every member of the machine's group in machine id
// order, false if the group is empty or a member is locked elsewhere.
func TryLockGroupForUpdate(ctx context.Context, q Querier, id machinemodel.MachineID) (bool, error) {
	members, err := queryMachineIDs(ctx, q, sqlMachineGroupMemberIDs, id.String())
	if err != nil {
		return false, err
	}
	if len(members) == 0 {
		return false, nil
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Compare(members[j]) < 0 })
	for _, member := range members {
		locked, err := TryLockByIDForUpdate(ctx, q, member)
		if err != nil || !locked {
			return false, err
		}
	}
	return true, nil
}

// TryLockByIDForUpdate is machine::try_lock_by_id_for_update (machine.rs:388).
func TryLockByIDForUpdate(ctx context.Context, q Querier, id machinemodel.MachineID) (bool, error) {
	return fetchOptionalID(ctx, q, sqlTryLockByIDForUpdate, id.String())
}

// TryLockByIDForNoKeyUpdate is machine::try_lock_by_id_for_no_key_update
// (machine.rs:405).
func TryLockByIDForNoKeyUpdate(ctx context.Context, q Querier, id machinemodel.MachineID) (bool, error) {
	return fetchOptionalID(ctx, q, sqlTryLockByIDForNoKeyUpdate, id.String())
}

// TryLockMachineStateHistory is machine::try_lock_machine_state_history
// (machine.rs:421).
func TryLockMachineStateHistory(ctx context.Context, q Querier, id machinemodel.MachineID) (bool, error) {
	var locked bool
	if err := q.QueryRowContext(ctx, sqlTryLockMachineStateHistory, id.String()).Scan(&locked); err != nil {
		return false, queryErr(sqlTryLockMachineStateHistory, err)
	}
	return locked, nil
}

// LockMachineStateHistory is machine::lock_machine_state_history
// (machine.rs:439).
func LockMachineStateHistory(ctx context.Context, q Querier, id machinemodel.MachineID) error {
	return execute(ctx, q, sqlLockMachineStateHistory, id.String())
}

// FindExistingMachine is machine::find_existing_machine (machine.rs:454).
// The zero MachineID with found false means no machine matched.
func FindExistingMachine(ctx context.Context, q Querier, mac machinemodel.MAC, relay netip.Addr) (id machinemodel.MachineID, found bool, err error) {
	switch err := q.QueryRowContext(ctx, sqlFindExistingMachine, mac.String(), relay.String()).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return machinemodel.MachineID{}, false, nil
	case err != nil:
		return machinemodel.MachineID{}, false, queryErr(sqlFindExistingMachine, err)
	}
	return id, true, nil
}

// Advance is machine::advance (machine.rs:518): write the state history
// record, then the machine's controller state. version nil means the
// machine's current state version incremented.
func Advance(ctx context.Context, q Querier, machine *machinemodel.Machine, state machinemodel.ManagedHostState, version *configversion.ConfigVersion) error {
	v := machine.State.Version.Increment()
	if version != nil {
		v = *version
	}
	return advance(ctx, q, machine.ID, state, v)
}

func advance(ctx context.Context, q Querier, id machinemodel.MachineID, state machinemodel.ManagedHostState, version configversion.ConfigVersion) error {
	if _, err := statecontroller.PersistStateHistoryRecord(ctx, q, statecontroller.MachineStateHistory, id.String(), state, version); err != nil {
		return err
	}
	stateJSON, err := jsonArg(state)
	if err != nil {
		return err
	}
	var updated string
	if err := q.QueryRowContext(ctx, sqlAdvance, version, stateJSON, id.String()).Scan(&updated); err != nil {
		return queryErr("update machines state", err)
	}
	return nil
}

// ExpectedInterface is the part of model::expected_machine::ExpectedInterface
// machine creation reads.
type ExpectedInterface struct {
	NicType       *string
	LogicalIfname *string
}

// ExpectedMachineData is the part of
// model::expected_machine::ExpectedMachineData machine creation reads.
type ExpectedMachineData struct {
	Metadata   machinemodel.Metadata
	RackID     *string
	SkuID      *string
	DpfEnabled *bool
	// DisableLockdown and RetainHbnConfigOnBoot are
	// host_lifecycle_profile.{disable_lockdown,retain_hbn_config_on_boot}.
	DisableLockdown       *bool
	RetainHbnConfigOnBoot *bool
	Interfaces            []ExpectedInterface
}

// DpuPools is what machine creation needs of Core's CommonPools. Core's
// resource pool layer (crate::resource_pool) is not part of this package.
type DpuPools interface {
	// AllocateLoopbackIPv6 is machine::allocate_loopback_ip_v6 with no
	// requested value: nil when the lo-ip-v6 pool has no rows, the
	// address this owner already holds, or a new allocation; pool
	// exhaustion is an error.
	AllocateLoopbackIPv6(ctx context.Context, q Querier, ownerID string) (*machinemodel.IPv6Addr, error)
	// AllocateFnnAsn is resource_pool::allocate on ethernet.pool_fnn_asn
	// for OwnerType::Machine. Create treats an error as "no ASN" as Core
	// does; emitting Core's best-effort allocation failure event is the
	// implementation's job.
	AllocateFnnAsn(ctx context.Context, q Querier, ownerID string) (int64, error)
}

type spxMultiplaneInterface struct {
	CfgMaintenanceMode *bool   `json:"cfg_maintenance_mode"`
	Reference          *string `json:"reference"`
	Revision           string  `json:"revision"`
}

// spxInterfaceCoordinates is MachineSpxMultiplane::interface_coordinates:
// whether name is a canonical eth_r<0..3>_p<0..7>.
func spxInterfaceCoordinates(name string) bool {
	rest, ok := strings.CutPrefix(name, "eth_r")
	if !ok {
		return false
	}
	railText, planeText, ok := strings.Cut(rest, "_p")
	if !ok {
		return false
	}
	rail, err1 := strconv.ParseUint(strings.TrimPrefix(railText, "+"), 10, 8)
	plane, err2 := strconv.ParseUint(strings.TrimPrefix(planeText, "+"), 10, 8)
	if err1 != nil || err2 != nil {
		return false
	}
	return rail <= 3 && plane <= 7 && name == fmt.Sprintf("eth_r%d_p%d", rail, plane)
}

// spxMultiplaneFromExpectedInterfaces is
// MachineSpxMultiplane::from_expected_interfaces (spx_multiplane.rs:37). It
// returns the JSON of the configuration, or "" for none.
func spxMultiplaneFromExpectedInterfaces(interfaces []ExpectedInterface) (string, error) {
	configured := map[string]spxMultiplaneInterface{}
	for _, iface := range interfaces {
		if iface.NicType == nil || *iface.NicType != "CX9" || iface.LogicalIfname == nil {
			continue
		}
		name := *iface.LogicalIfname
		if !spxInterfaceCoordinates(name) {
			continue
		}
		if _, dup := configured[name]; dup {
			return "", &InternalError{Message: "duplicate declared logical interface " + name}
		}
		configured[name] = spxMultiplaneInterface{Revision: configversion.Initial().String()}
	}
	if len(configured) > 32 {
		return "", &InternalError{Message: "at most 32 multiplane interfaces are supported"}
	}
	if len(configured) == 0 {
		return "", nil
	}
	// encoding/json writes map keys sorted, as serde does for a BTreeMap.
	b, err := json.Marshal(struct {
		Interfaces map[string]spxMultiplaneInterface `json:"interfaces"`
	}{configured})
	return string(b), err
}

// Create is machine::create (machine.rs:2675): insert the machine row, write
// its first state history record and, for a host, its power_options row.
// pools nil is Core's `common_pools: None`: a DPU then gets neither an IPv6
// loopback nor an ASN. expected nil is "no expected machine entry".
func Create(ctx context.Context, q Querier, pools DpuPools, stableMachineID machinemodel.MachineID, state machinemodel.ManagedHostState, expected *ExpectedMachineData, stateModelVersion int16) (*machinemodel.Machine, error) {
	idString := stableMachineID.String()

	var metadata machinemodel.Metadata
	if expected != nil {
		metadata = expected.Metadata
	}
	metadataName := metadata.Name
	if metadataName == "" {
		metadataName = idString
	}
	var rackID, skuID *string
	dpfEnabled := true
	var hostProfile machinemodel.HostProfile
	if expected != nil {
		rackID, skuID = expected.RackID, expected.SkuID
		if expected.DpfEnabled != nil {
			dpfEnabled = *expected.DpfEnabled
		}
		if expected.DisableLockdown != nil {
			hostProfile.DisableLockdown = *expected.DisableLockdown
		}
		if expected.RetainHbnConfigOnBoot != nil {
			hostProfile.RetainHbnConfigOnBoot = *expected.RetainHbnConfigOnBoot
		}
	}
	var spxMultiplane any
	if stableMachineID.MachineType() == machinemodel.MachineTypeHost && expected != nil {
		spx, err := spxMultiplaneFromExpectedInterfaces(expected.Interfaces)
		if err != nil {
			return nil, err
		}
		if spx != "" {
			spxMultiplane = spx
		}
	}

	stateVersion := configversion.Initial()
	version := configversion.Initial()
	networkConfigVersion := configversion.Initial()

	networkConfig := machinemodel.DefaultManagedHostNetworkConfig()
	var asn any
	if stableMachineID.MachineType() == machinemodel.MachineTypeDpu && pools != nil {
		loopback, err := pools.AllocateLoopbackIPv6(ctx, q, idString)
		if err != nil {
			return nil, err
		}
		networkConfig.LoopbackIPv6 = loopback
		if v, err := pools.AllocateFnnAsn(ctx, q, idString); err == nil {
			asn = v
		}
	}

	stateJSON, err := jsonArg(state)
	if err != nil {
		return nil, err
	}
	networkConfigJSON, err := jsonArg(networkConfig)
	if err != nil {
		return nil, err
	}
	labelsJSON, err := labelsArg(metadata.Labels)
	if err != nil {
		return nil, err
	}
	dpfJSON, err := jsonArg(machinemodel.Dpf{Enabled: dpfEnabled, UsedForIngestion: false})
	if err != nil {
		return nil, err
	}
	hostProfileJSON, err := jsonArg(hostProfile)
	if err != nil {
		return nil, err
	}

	var created string
	err = q.QueryRowContext(ctx, sqlCreate,
		idString, stateVersion, stateJSON, networkConfigVersion, networkConfigJSON,
		stateModelVersion, asn, version, metadataName, metadata.Description,
		labelsJSON, rackID, skuID, dpfJSON, hostProfileJSON, spxMultiplane,
	).Scan(&created)
	if err != nil {
		return nil, queryErr(sqlCreate, err)
	}
	if created != idString {
		return nil, &InternalError{Message: fmt.Sprintf("Machine %s was just created, but database failed to return any rows", idString)}
	}

	machine, err := FindOne(ctx, q, stableMachineID, MachineSearchConfig{})
	if err != nil {
		return nil, err
	}
	if machine == nil {
		return nil, &NotFoundError{Kind: "machine", ID: idString}
	}
	if err := Advance(ctx, q, machine, state, nil); err != nil {
		return nil, err
	}
	if !machine.IsDpu() {
		if _, err := CreatePowerOptions(ctx, q, machine.ID); err != nil {
			return nil, err
		}
	}
	return machine, nil
}

// CreatePowerOptions is power_options::create (power_options.rs:30).
func CreatePowerOptions(ctx context.Context, q Querier, hostID machinemodel.MachineID) (*machinemodel.PowerOptions, error) {
	var (
		p                         machinemodel.PowerOptions
		lastFetched, desiredState string
		triedAt                   sql.NullTime
	)
	err := q.QueryRowContext(ctx, sqlCreatePowerOptions, hostID.String()).Scan(
		&p.HostID, &p.LastFetchedUpdatedAt, &p.LastFetchedNextTryAt, &lastFetched,
		&p.LastFetchedOffCounter, &p.DesiredPowerStateVersion, &desiredState,
		&p.WaitUntilTimeBeforePerformingNextPowerAction, &triedAt, &p.TriedTriggeringOnCounter,
	)
	if err != nil {
		return nil, queryErr(sqlCreatePowerOptions, err)
	}
	if p.LastFetchedPowerState, err = machinemodel.HostPowerStateFromDB(lastFetched); err != nil {
		return nil, queryErr(sqlCreatePowerOptions, err)
	}
	if p.DesiredPowerState, err = machinemodel.HostPowerStateFromDB(desiredState); err != nil {
		return nil, queryErr(sqlCreatePowerOptions, err)
	}
	if triedAt.Valid {
		p.TriedTriggeringOnAt = &triedAt.Time
	}
	return &p, nil
}

// UpdateControllerStateOutcome is machine::update_controller_state_outcome
// (machine.rs:2975).
func UpdateControllerStateOutcome(ctx context.Context, q Querier, id machinemodel.MachineID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	b, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	return execute(ctx, q, sqlUpdateControllerStateOutcome, string(b), id.String())
}

// FindDpusByHostMachineID is machine::find_dpus_by_host_machine_id
// (machine.rs:1437). A selected machine that is not a DPU is an error, as
// in Core's conversion to DpuMachine.
func FindDpusByHostMachineID(ctx context.Context, q Querier, hostID machinemodel.HostMachineID) ([]*machinemodel.Machine, error) {
	query := findDpusByHostMachineIDQuery()
	machines, err := queryMachines(ctx, q, query, hostID.String())
	if err != nil {
		return nil, err
	}
	for _, m := range machines {
		if !m.IsDpu() {
			return nil, queryErr(query, &machinemodel.InvalidMachineTypeError{Expected: "dpu", Actual: m.ID})
		}
	}
	return machines, nil
}

// FindHostByDpuMachineID is machine::find_host_by_dpu_machine_id
// (machine.rs:1201). It returns nil, nil when the DPU has no host.
func FindHostByDpuMachineID(ctx context.Context, q Querier, dpuID machinemodel.DpuMachineID) (*machinemodel.Machine, error) {
	query := findHostByDpuMachineIDQuery()
	machines, err := queryMachines(ctx, q, query, dpuID.String())
	if err != nil || len(machines) == 0 {
		return nil, err
	}
	// fetch_optional: the first row.
	if machines[0].IsDpu() {
		return nil, queryErr(query, &machinemodel.InvalidMachineTypeError{Expected: "host", Actual: machines[0].ID})
	}
	return machines[0], nil
}

func decodeState(query string, raw []byte) (machinemodel.ManagedHostState, error) {
	state, err := machinemodel.DecodeManagedHostState(raw)
	if err != nil {
		return nil, queryErr(query, err)
	}
	return state, nil
}

// LookupHostStateByDpuMachineID is
// machine::lookup_host_state_by_dpu_machine_id (machine.rs:1232). The state
// is nil when the DPU has no host.
func LookupHostStateByDpuMachineID(ctx context.Context, q Querier, dpuID machinemodel.DpuMachineID) (machinemodel.ManagedHostState, error) {
	var (
		hostID machinemodel.HostMachineID
		raw    []byte
	)
	switch err := q.QueryRowContext(ctx, sqlLookupHostStateByDpuMachineID, dpuID.String()).Scan(&hostID, &raw); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlLookupHostStateByDpuMachineID, err)
	}
	return decodeState(sqlLookupHostStateByDpuMachineID, raw)
}

// MachineIDState is one row of FindStatesByIDs.
type MachineIDState struct {
	ID    machinemodel.MachineID
	State machinemodel.ManagedHostState
}

// FindStatesByIDs is machine::find_states_by_ids (machine.rs:1343).
func FindStatesByIDs(ctx context.Context, q Querier, ids []machinemodel.MachineID) ([]MachineIDState, error) {
	rows, err := q.QueryContext(ctx, sqlFindStatesByIDs, idStrings(ids))
	if err != nil {
		return nil, queryErr(sqlFindStatesByIDs, err)
	}
	defer rows.Close()
	var out []MachineIDState
	for rows.Next() {
		var (
			row MachineIDState
			raw []byte
		)
		if err := rows.Scan(&row.ID, &raw); err != nil {
			return nil, queryErr(sqlFindStatesByIDs, err)
		}
		if row.State, err = decodeState(sqlFindStatesByIDs, raw); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(sqlFindStatesByIDs, err)
	}
	return out, nil
}

// LookupManagedHostState is machine::lookup_managed_host_state
// (machine.rs:1357). The state is nil when the machine does not exist.
func LookupManagedHostState(ctx context.Context, q Querier, id machinemodel.MachineID) (machinemodel.ManagedHostState, error) {
	var raw []byte
	switch err := q.QueryRowContext(ctx, sqlLookupManagedHostState, id.String()).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, queryErr(sqlLookupManagedHostState, err)
	}
	return decodeState(sqlLookupManagedHostState, raw)
}

// DpuHostAssociations is machine::DpuHostAssociations (machine.rs:1258).
type DpuHostAssociations struct {
	hostIDsByDpuID      map[machinemodel.DpuMachineID]machinemodel.HostMachineID
	missingDpuMachineID *machinemodel.DpuMachineID
}

// DpuHostAssociationError is machine::DpuHostAssociationError: Incomplete
// when DpuMachineID is set, MultipleHosts otherwise.
type DpuHostAssociationError struct{ DpuMachineID *machinemodel.DpuMachineID }

func (e *DpuHostAssociationError) Error() string {
	if e.DpuMachineID != nil {
		return fmt.Sprintf("DPU %s is not attached to a host while other requested DPUs are", e.DpuMachineID)
	}
	return "requested DPUs are attached to different hosts"
}

// LoadDpuHostAssociations is DpuHostAssociations::load.
func LoadDpuHostAssociations(ctx context.Context, q Querier, dpuIDs []machinemodel.DpuMachineID) (*DpuHostAssociations, error) {
	rows, err := q.QueryContext(ctx, sqlDpuHostAssociations, idStrings(dpuIDs))
	if err != nil {
		return nil, queryErr(sqlDpuHostAssociations, err)
	}
	defer rows.Close()
	a := &DpuHostAssociations{hostIDsByDpuID: map[machinemodel.DpuMachineID]machinemodel.HostMachineID{}}
	for rows.Next() {
		var (
			dpu  machinemodel.DpuMachineID
			host machinemodel.HostMachineID
		)
		if err := rows.Scan(&dpu, &host); err != nil {
			return nil, queryErr(sqlDpuHostAssociations, err)
		}
		a.hostIDsByDpuID[dpu] = host
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(sqlDpuHostAssociations, err)
	}
	for i := range dpuIDs {
		if _, ok := a.hostIDsByDpuID[dpuIDs[i]]; !ok {
			a.missingDpuMachineID = &dpuIDs[i]
			break
		}
	}
	return a, nil
}

// HostMachineID is DpuHostAssociations::host_machine_id.
func (a *DpuHostAssociations) HostMachineID(dpuID machinemodel.DpuMachineID) (machinemodel.HostMachineID, bool) {
	host, ok := a.hostIDsByDpuID[dpuID]
	return host, ok
}

// HostMachineIDs is DpuHostAssociations::host_machine_ids: one entry per
// associated DPU, in DPU id order (Core iterates a HashMap).
func (a *DpuHostAssociations) HostMachineIDs() []machinemodel.HostMachineID {
	dpus := make([]machinemodel.DpuMachineID, 0, len(a.hostIDsByDpuID))
	for dpu := range a.hostIDsByDpuID {
		dpus = append(dpus, dpu)
	}
	sort.Slice(dpus, func(i, j int) bool { return dpus[i].Compare(dpus[j]) < 0 })
	out := make([]machinemodel.HostMachineID, len(dpus))
	for i, dpu := range dpus {
		out[i] = a.hostIDsByDpuID[dpu]
	}
	return out
}

// CommonHostMachineID is DpuHostAssociations::common_host_machine_id.
func (a *DpuHostAssociations) CommonHostMachineID() (host machinemodel.HostMachineID, found bool, err error) {
	if a.missingDpuMachineID != nil && len(a.hostIDsByDpuID) > 0 {
		return host, false, &DpuHostAssociationError{DpuMachineID: a.missingDpuMachineID}
	}
	for _, h := range a.HostMachineIDs() {
		if found && h != host {
			return machinemodel.HostMachineID{}, false, &DpuHostAssociationError{}
		}
		host, found = h, true
	}
	return host, found, nil
}

// TryUpdateControllerState is machine::try_update_controller_state
// (machine.rs:3425): the state controller's conditional transition. q must
// be inside a transaction. The host's history record is written first, then
// the host row is updated only if its controller state version is still
// expectedVersion and the maintenance and force-delete admission conditions
// hold; the new state and version are then written to every DPU of the
// host. applied false means nothing was written.
func TryUpdateControllerState(ctx context.Context, q Querier, hostID machinemodel.HostMachineID, expectedVersion, newVersion configversion.ConfigVersion, newState machinemodel.ManagedHostState) (applied bool, err error) {
	if err := execute(ctx, q, sqlSavepoint); err != nil {
		return false, err
	}
	rollback := func() error { return execute(ctx, q, sqlRollbackSavepoint) }
	defer func() {
		if err != nil {
			// sqlx rolls an unfinished inner transaction back when it
			// is dropped.
			_ = rollback()
		}
	}()

	if _, err := statecontroller.PersistStateHistoryRecord(ctx, q, statecontroller.MachineStateHistory, hostID.String(), newState, newVersion); err != nil {
		return false, err
	}

	var maintenanceRequest, readyFence any
	if m, ok := newState.(machinemodel.ManagedHostStateMaintenance); ok && m.Request != nil {
		if maintenanceRequest, err = jsonArg(*m.Request); err != nil {
			return false, err
		}
	}
	if a, ok := newState.(machinemodel.ManagedHostStateAssigned); ok {
		if _, ok := a.InstanceState.(machinemodel.InstanceStateHostPlatformConfiguration); ok {
			if readyFence, err = jsonArg(machinemodel.ManagedHostState(machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateReady{}})); err != nil {
				return false, err
			}
		}
	}
	stateJSON, err := jsonArg(newState)
	if err != nil {
		return false, err
	}
	updated, err := fetchOptionalID(ctx, q, sqlTryUpdateControllerState,
		newVersion, stateJSON, hostID.String(), expectedVersion, maintenanceRequest, readyFence)
	if err != nil {
		return false, err
	}
	if !updated {
		return false, rollback()
	}

	dpus, err := FindDpusByHostMachineID(ctx, q, hostID)
	if err != nil {
		return false, err
	}
	for _, dpu := range dpus {
		if err := advance(ctx, q, dpu.ID, newState, newVersion); err != nil {
			return false, err
		}
	}
	if err := execute(ctx, q, sqlReleaseSavepoint); err != nil {
		return false, err
	}
	return true, nil
}

// LockControllerState is machine::lock_controller_state (machine.rs:3499):
// take the host's state history advisory lock, then its row if the
// controller state version is still expectedVersion. q must be inside a
// transaction. applied false is ControllerStateNotCurrent.
func LockControllerState(ctx context.Context, q Querier, hostID machinemodel.HostMachineID, expectedVersion configversion.ConfigVersion) (applied bool, err error) {
	if err := execute(ctx, q, sqlLockMachineStateHistory, hostID.String()); err != nil {
		return false, err
	}
	return fetchOptionalID(ctx, q, sqlLockControllerStateSelectRow, hostID.String(), expectedVersion)
}

// UpdateState is machine::update_state (machine.rs:3725): move the host and
// its DPUs to newState under one incremented version, unconditionally.
func UpdateState(ctx context.Context, q Querier, hostID machinemodel.HostMachineID, newState machinemodel.ManagedHostState) error {
	host, err := FindOne(ctx, q, hostID.MachineID, MachineSearchConfig{})
	if err != nil {
		return err
	}
	if host == nil {
		return queryErr("crate::machine::find_one", sql.ErrNoRows)
	}
	version := host.CurrentVersion().Increment()
	if err := advance(ctx, q, host.ID, newState, version); err != nil {
		return err
	}
	dpus, err := FindDpusByHostMachineID(ctx, q, hostID)
	if err != nil {
		return err
	}
	for _, dpu := range dpus {
		if err := advance(ctx, q, dpu.ID, newState, version); err != nil {
			return err
		}
	}
	return nil
}

// FindByValidationID is machine::find_by_validation_id (machine.rs:3985).
// It returns nil, nil when no machine has the validation id.
func FindByValidationID(ctx context.Context, q Querier, validationID machinemodel.MachineValidationID) (*machinemodel.Machine, error) {
	machines, err := queryMachines(ctx, q, findByValidationIDQuery(), validationID.String())
	if err != nil || len(machines) == 0 {
		return nil, err
	}
	return machines[0], nil
}
