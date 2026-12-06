// Package resourcepool is the part of Core's resource pool layer machine
// creation uses: the allocation, ownership lookup and release statements of
// crates/api-db/src/resource_pool.rs and the Integrated-backend paths of the
// registry in crates/resource-pool, with Core's SQL.
//
// Only the Integrated backend (values held in the `resource_pool` table) is
// ported. A pool bound to a remote (gRPC) provider is refused with
// RemoteUnportedError: its preparation, attachment and cancellation protocol
// is not ported.
//
// The statements and the registry logic are the ones internal/core runs for
// DiscoverMachine (machine_discovery_pools.go, networks_pools.go), copied
// here because they are unexported there.
package resourcepool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Querier is the part of *sql.DB, *sql.Conn and *sql.Tx the statements use.
type Querier = machinedb.Querier

const (
	PoolLoopbackIP   = "lo-ip"    // model::resource_pool::common::LOOPBACK_IP
	PoolLoopbackIPv6 = "lo-ip-v6" // model::resource_pool::common::LOOPBACK_IP_V6
	PoolFnnAsn       = "fnn-asn"  // model::resource_pool::common::FNN_ASN

	SlotLoopbackIPv4 = "loopback-ipv4" // DPU_IPV4_LOOPBACK_SLOT
	SlotLoopbackIPv6 = "loopback-ipv6" // DPU_IPV6_LOOPBACK_SLOT
	SlotAsn          = "fnn-asn"       // DPU_ASN_SLOT

	OwnerTypeMachine = "machine" // Display for OwnerType::Machine

	BackendIntegrated     = "integrated"
	integratedAuthorityID = "local-db" // INTEGRATED_AUTHORITY_ID

	ValueTypeIPv4 = "ipv4"

	maxPoolSize = 250_000 // MAX_POOL_SIZE
	bindLimit   = 32768   // db::BIND_LIMIT

	freeState = `{"state":"free"}`

	savepointBegin    = "SAVEPOINT _sqlx_savepoint_1"
	savepointRelease  = "RELEASE SAVEPOINT _sqlx_savepoint_1"
	savepointRollback = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_1"
)

// EmptyError is ResourcePoolError::Empty.
type EmptyError struct{}

func (EmptyError) Error() string { return "resource pool is empty, cannot allocate" }

// FailedPreconditionError is a FailedPrecondition from the pool layer:
// ResourcePoolError::{MissingAllocationRange, ValueNotAvailable} and the
// registry's binding checks.
type FailedPreconditionError struct{ Message string }

func (e *FailedPreconditionError) Error() string { return e.Message }

func failedPrecondition(format string, a ...any) error {
	return &FailedPreconditionError{Message: fmt.Sprintf(format, a...)}
}

// InvalidArgumentError is DefineResourcePoolError::InvalidArgument.
type InvalidArgumentError struct{ Message string }

func (e *InvalidArgumentError) Error() string { return e.Message }

// RemoteUnportedError is returned for a pool bound to a remote provider.
type RemoteUnportedError struct{ Pool string }

func (e *RemoteUnportedError) Error() string {
	return fmt.Sprintf("resource pool `%s` is bound to a remote provider; remote resource pool backends are not ported to nico-go", e.Pool)
}

// ParseError is ResourcePoolError::Parse.
type ParseError struct {
	Value, Pool, OwnerType, OwnerID string
	Cause                           error
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("cannot convert '%s' to %s's pool type for %s %s: %s", e.Value, e.Pool, e.OwnerType, e.OwnerID, e.Cause)
}

func queryErr(query string, err error) error { return &machinedb.QueryError{Op: query, Err: err} }

// Binding is a row of `resource_pool_binding`: the allocation authority a
// pool is bound to.
type Binding struct {
	PoolName    string
	BackendKind string
	AuthorityID string
	RemotePool  string
}

// Registry is Core's ResourcePoolRegistry reduced to what the Integrated
// backend needs: the bindings resolved at startup, by pool name.
type Registry struct {
	resolved map[string]Binding
}

// NewRegistry is a registry with these resolved bindings. With none, every
// pool takes the path Core uses for a pool added after startup: its saved
// binding and stored values are read in the caller's transaction.
func NewRegistry(resolved []Binding) *Registry {
	r := &Registry{resolved: map[string]Binding{}}
	for _, b := range resolved {
		r.resolved[b.PoolName] = b
	}
	return r
}

func scanBindings(rows *sql.Rows, err error, op string) ([]Binding, error) {
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	var out []Binding
	for rows.Next() {
		var b Binding
		if err := rows.Scan(&b.PoolName, &b.BackendKind, &b.AuthorityID, &b.RemotePool); err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// LoadRegistry resolves the registry from the saved bindings. Core resolves
// its registry at startup from the configured pools, saving each binding in
// `resource_pool_binding` (define_all_from); this reads those rows back.
func LoadRegistry(ctx context.Context, q Querier) (*Registry, error) {
	query := `SELECT pool_name, backend_kind, authority_id, remote_pool FROM resource_pool_binding`
	rows, err := q.QueryContext(ctx, query)
	bindings, err := scanBindings(rows, err, query)
	if err != nil {
		return nil, err
	}
	return NewRegistry(bindings), nil
}

// loadBinding is `binding::find` by pool name.
func loadBinding(ctx context.Context, q Querier, name string) (*Binding, error) {
	query := `SELECT pool_name, backend_kind, authority_id, remote_pool FROM resource_pool_binding WHERE pool_name = $1`
	rows, err := q.QueryContext(ctx, query, name)
	bindings, err := scanBindings(rows, err, query)
	if err != nil || len(bindings) == 0 {
		return nil, err
	}
	return &bindings[0], nil
}

// validateIntegrated is the saved-binding check of `accepted_definition`.
func validateIntegrated(b *Binding) error {
	if b.BackendKind != BackendIntegrated || b.AuthorityID != integratedAuthorityID {
		return failedPrecondition("pool %q selects an unsupported allocation authority", b.PoolName)
	}
	if b.RemotePool != b.PoolName {
		return failedPrecondition("integrated pool %q cannot use a different remote_pool", b.PoolName)
	}
	return nil
}

// HasRows is `pool_has_rows` (resource_pool.rs:1177).
func HasRows(ctx context.Context, q Querier, name string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM resource_pool WHERE name = $1)`
	var exists bool
	if err := q.QueryRowContext(ctx, query, name).Scan(&exists); err != nil {
		return false, queryErr(query, err)
	}
	return exists, nil
}

// IsRemote is whether the resolved registry binds the pool to a remote
// backend.
func (r *Registry) IsRemote(pool string) bool {
	b, ok := r.resolved[pool]
	return ok && b.BackendKind != BackendIntegrated
}

// GetOrLoadBackend is ResourcePoolRegistry::get_or_load_backend
// (registry.rs:196): the resolved backend, or for a pool added after startup
// the Integrated backend when it has a valid saved binding or stored values.
// found false is `None`: neither a binding nor values.
func (r *Registry) GetOrLoadBackend(ctx context.Context, q Querier, pool string) (found bool, err error) {
	if b, ok := r.resolved[pool]; ok {
		if b.BackendKind != BackendIntegrated {
			return false, &RemoteUnportedError{Pool: pool}
		}
		return true, nil
	}
	stored, err := loadBinding(ctx, q, pool)
	if err != nil {
		return false, err
	}
	if stored != nil {
		if err := validateIntegrated(stored); err != nil {
			return false, err
		}
		return true, nil
	}
	return HasRows(ctx, q, pool)
}

// IsConfigured is ResourcePoolRegistry::is_configured (membership.rs:23) for
// an Integrated pool: it has stored inventory.
func (r *Registry) IsConfigured(ctx context.Context, q Querier, pool string) (bool, error) {
	if b, ok := r.resolved[pool]; ok {
		if b.BackendKind != BackendIntegrated {
			return false, &RemoteUnportedError{Pool: pool}
		}
	} else if _, err := r.GetOrLoadBackend(ctx, q, pool); err != nil {
		// accepted_definition validates the saved binding of an unresolved pool.
		return false, err
	}
	return HasRows(ctx, q, pool)
}

func allocatedStateJSON(ownerType, ownerID string) string {
	b, _ := json.Marshal(struct {
		State     string `json:"state"`
		Owner     string `json:"owner"`
		OwnerType string `json:"owner_type"`
	}{"allocated", ownerID, ownerType})
	return string(b)
}

// FindOwnedAllocation is db::resource_pool::find_owned_allocation
// (resource_pool.rs:468): the value the owner holds in the pool, locked. nil
// is no ownership.
func FindOwnedAllocation(ctx context.Context, q Querier, pool, ownerType, ownerID string) (*string, error) {
	query := `SELECT value FROM resource_pool
        WHERE name = $1 AND state = $2
        ORDER BY value
        LIMIT 2
        FOR UPDATE`
	rows, err := q.QueryContext(ctx, query, pool, allocatedStateJSON(ownerType, ownerID))
	if err != nil {
		return nil, queryErr(query, err)
	}
	var values []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, queryErr(query, err)
		}
		values = append(values, v)
	}
	if err := rows.Close(); err != nil {
		return nil, queryErr(query, err)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	if len(values) > 1 {
		return nil, failedPrecondition("resource pool `%s` has multiple values allocated to %s `%s`", pool, ownerType, ownerID)
	}
	if len(values) == 0 {
		return nil, nil
	}
	return &values[0], nil
}

// FindOwned is ResourcePoolRegistry::find_owned (owned.rs:413) for an
// Integrated pool: lock the owner slot's unfinished remote generations, then
// the value the owner holds in the pool. nil is no ownership.
func (r *Registry) FindOwned(ctx context.Context, q Querier, pool, ownerType, ownerID, slot string) (*string, error) {
	// db::resource_pool::remote::active_for_owner_slot (remote.rs:221)
	query := `SELECT allocation_id, pool_name, owner_type, owner_id, state,
        created_at, updated_at, integrated_resource_id, value, value_type,
        auto_assign, allocated_at, binding_id, remote_request, result
        FROM resource_pool_allocations
        WHERE binding_id IS NOT NULL AND owner_type = $1
          AND public.digest(owner_id, 'sha256') = public.digest($2::text, 'sha256')
          AND public.digest(remote_request->>'slot', 'sha256') = public.digest($3::text, 'sha256')
          AND owner_id = $2 AND remote_request->>'slot' = $3
          AND state IN ('pending', 'attached', 'cancel_requested', 'release_requested')
        ORDER BY remote_request->'generation' FOR UPDATE`
	rows, err := q.QueryContext(ctx, query, ownerType, ownerID, slot)
	if err != nil {
		return nil, queryErr(query, err)
	}
	// The rows are only locked: an Integrated lookup does not read them.
	for rows.Next() {
	}
	if err := rows.Close(); err != nil {
		return nil, queryErr(query, err)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	_, selected := r.resolved[pool]
	if r.IsRemote(pool) {
		return nil, &RemoteUnportedError{Pool: pool}
	}

	value, err := FindOwnedAllocation(ctx, q, pool, ownerType, ownerID)
	if err != nil {
		return nil, err
	}
	if value == nil && !selected {
		if _, err := r.GetOrLoadBackend(ctx, q, pool); err != nil {
			return nil, err
		}
	}
	return value, nil
}

// PoolStats is `ResourcePoolStats` with the partition counts `stats` reads.
type PoolStats struct {
	AutoAssignUsed, AutoAssignFree       int64
	NonAutoAssignUsed, NonAutoAssignFree int64
	Used, Free                           int64
}

// Stats is `stats` (resource_pool.rs:778).
func Stats(ctx context.Context, q Querier, pool string) (PoolStats, error) {
	query := `SELECT
                            auto_assign_used,
                            auto_assign_free,
                            non_auto_assign_used,
                            non_auto_assign_free,
                            (auto_assign_used + non_auto_assign_used) AS used,
                            (auto_assign_free + non_auto_assign_free) AS free
                        FROM
                            (
                                SELECT
                                COUNT(*) FILTER (WHERE state != $1 AND auto_assign) AS auto_assign_used,
                                COUNT(*) FILTER (WHERE state = $1 AND auto_assign) AS auto_assign_free,
                                COUNT(*) FILTER (WHERE state != $1 AND NOT auto_assign) AS non_auto_assign_used,
                                COUNT(*) FILTER (WHERE state = $1 AND NOT auto_assign) AS non_auto_assign_free
                                FROM resource_pool WHERE NAME = $2
                        ) split_stats`
	var s PoolStats
	err := q.QueryRowContext(ctx, query, freeState, pool).
		Scan(&s.AutoAssignUsed, &s.AutoAssignFree, &s.NonAutoAssignUsed, &s.NonAutoAssignFree, &s.Used, &s.Free)
	if err != nil {
		return PoolStats{}, queryErr(query, err)
	}
	return s, nil
}

func nullable(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// Allocate is db::resource_pool::allocate (resource_pool.rs:287): an
// automatic value when requested is nil, otherwise that value from the
// non-auto-assign partition. The inventory row and its
// `resource_pool_allocations` record change in the one statement.
//
// Errors: EmptyError when every value of the partition is allocated, a
// FailedPreconditionError for ResourcePoolError::MissingAllocationRange and
// ::ValueNotAvailable, otherwise the query error.
func Allocate(ctx context.Context, q Querier, pool, ownerType, ownerID string, requested *string) (string, error) {
	autoAssign := requested == nil
	query := `
WITH allocate AS (
 SELECT id FROM resource_pool
    WHERE
        name = $1
        AND state = $2
        AND auto_assign=$4
        -- Either auto_assign is true or we only want
        -- the requested value.
        AND (auto_assign='t' OR value=$5)
    ORDER BY random()
    LIMIT 1
    FOR UPDATE SKIP LOCKED
), allocated AS (
    UPDATE resource_pool SET
        state=$3,
        allocated=NOW()
    FROM allocate
    WHERE resource_pool.id = allocate.id
    RETURNING resource_pool.id, resource_pool.name, resource_pool.value,
        resource_pool.value_type, resource_pool.state, resource_pool.auto_assign,
        resource_pool.allocated
)
INSERT INTO resource_pool_allocations (
    pool_name, owner_type, owner_id, state, integrated_resource_id,
    value, value_type, auto_assign, allocated_at
)
SELECT name, state->>'owner_type', state->>'owner', 'attached', id,
    value, value_type, auto_assign, allocated
FROM allocated
RETURNING value
`
	var value string
	err := q.QueryRowContext(ctx, query, pool, freeState, allocatedStateJSON(ownerType, ownerID), autoAssign, nullable(requested)).Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// `stats`, read at failure time.
		stats, serr := Stats(ctx, q, pool)
		if serr != nil {
			return "", serr
		}
		poolFree, poolUsed := stats.AutoAssignFree, stats.AutoAssignUsed
		if !autoAssign {
			poolFree, poolUsed = stats.NonAutoAssignFree, stats.NonAutoAssignUsed
		}
		if poolFree == 0 {
			if poolUsed != 0 {
				return "", EmptyError{}
			}
			kind := "automatic"
			if !autoAssign {
				kind = "explicit"
			}
			// ResourcePoolError::MissingAllocationRange
			return "", failedPrecondition("resource-pool `%s` has no %s allocation range", pool, kind)
		}
		if !autoAssign {
			// ResourcePoolError::ValueNotAvailable
			return "", failedPrecondition("`%s` not an available value for resource-pool `%s`", *requested, pool)
		}
		// Free rows existed but none was selected (all locked and skipped).
		return "", queryErr(query, err)
	case err != nil:
		return "", queryErr(query, err)
	}
	return value, nil
}

// Release is `release` (resource_pool.rs:603) with `release_inner`: free the
// value if this owner holds it and drop its allocation record, under a
// savepoint. applied false is ConditionalWrite::NotApplied: the value is not
// allocated to this owner. q must be a transaction (or a connection inside
// one): Core's nested transaction is a savepoint here.
func Release(ctx context.Context, q Querier, pool, value, ownerType, ownerID string) (applied bool, err error) {
	if _, err := q.ExecContext(ctx, savepointBegin); err != nil {
		return false, queryErr(savepointBegin, err)
	}
	query := `
UPDATE resource_pool SET
  allocated = NULL,
  state = $1
WHERE name = $2 AND value = $3 AND state = $4
RETURNING id
`
	var resourceID int64
	err = q.QueryRowContext(ctx, query, freeState, pool, value, allocatedStateJSON(ownerType, ownerID)).Scan(&resourceID)
	found := true
	if errors.Is(err, sql.ErrNoRows) {
		found, err = false, nil
	}
	if err != nil {
		// Dropping Core's inner transaction rolls the savepoint back.
		_, _ = q.ExecContext(ctx, savepointRollback)
		return false, queryErr(query, err)
	}
	if found {
		// Take a fresh snapshot after the inventory lock: a same-owner
		// reallocation may have inserted a new record while UPDATE waited.
		query := `DELETE FROM resource_pool_allocations
                WHERE integrated_resource_id = $1`
		if _, err := q.ExecContext(ctx, query, resourceID); err != nil {
			_, _ = q.ExecContext(ctx, savepointRollback)
			return false, queryErr(query, err)
		}
	}
	if _, err := q.ExecContext(ctx, savepointRelease); err != nil {
		return false, queryErr(savepointRelease, err)
	}
	return found, nil
}

// Populate is `populate` (resource_pool.rs:241): put values into the pool so
// they can be allocated later.
func Populate(ctx context.Context, q Querier, name, valueType string, values []string, autoAssign bool) error {
	version := configversion.Initial()
	const perRow = 6
	for len(values) > 0 {
		chunk := values
		if len(chunk) > bindLimit/perRow {
			chunk = chunk[:bindLimit/perRow]
		}
		values = values[len(chunk):]
		var b strings.Builder
		b.WriteString(`INSERT INTO resource_pool(name, value, value_type, state, state_version, auto_assign) VALUES `)
		args := make([]any, 0, len(chunk)*perRow)
		for i, v := range chunk {
			if i > 0 {
				b.WriteString(", ")
			}
			n := i * perRow
			fmt.Fprintf(&b, "($%d, $%d, $%d, $%d, $%d, $%d)", n+1, n+2, n+3, n+4, n+5, n+6)
			args = append(args, name, v, valueType, freeState, version, autoAssign)
		}
		b.WriteString(`ON CONFLICT (name, value) DO NOTHING`)
		if _, err := q.ExecContext(ctx, b.String(), args...); err != nil {
			return queryErr("INSERT INTO resource_pool(name, value, value_type, state, state_version, auto_assign) ", err)
		}
	}
	return nil
}

// ExpandIPv4Prefix is `expand_ip_prefix`: every address from the network
// address up to, not including, the broadcast address.
func ExpandIPv4Prefix(network string) ([]string, error) {
	prefix, err := netip.ParsePrefix(network)
	if err != nil {
		return nil, err
	}
	if !prefix.Addr().Is4() {
		return nil, fmt.Errorf("invalid IPv4 network: %s", network)
	}
	base := prefix.Masked().Addr().As4()
	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	end := start | (uint32(1)<<(32-prefix.Bits()) - 1)
	if prefix.Bits() == 0 {
		end = ^uint32(0)
	}
	out := make([]string, 0, end-start)
	for v := start; v < end; v++ {
		out = append(out, netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String())
	}
	return out, nil
}

// DefineIPv4Prefix is the `ResourcePoolType::Ipv4` arm of `define_by_prefix`
// (resource_pool.rs:1325): populate an IPv4 pool with every value of the
// prefix, auto-assignable. It writes inventory only; the binding and the
// stored definition `define_all_from` saves at startup are not written here.
func DefineIPv4Prefix(ctx context.Context, q Querier, name, prefix string) error {
	values, err := ExpandIPv4Prefix(prefix)
	if err != nil {
		return &InvalidArgumentError{Message: err.Error()}
	}
	if len(values) > maxPoolSize {
		// DefineResourcePoolError::TooBig
		return &InvalidArgumentError{Message: fmt.Sprintf("Resource pool size is too big (%d). Maximum allowed size is %d", len(values), maxPoolSize)}
	}
	return Populate(ctx, q, name, ValueTypeIPv4, values, true)
}

// DpuPools implements machinedb.DpuPools on the Integrated pools: what
// `machine::create` does with `common_pools` for a DPU.
type DpuPools struct {
	// OnAsnAllocationFailure, when set, receives the failure Core reports
	// with `emit_best_effort_dpu_asn_allocation_failure`.
	OnAsnAllocationFailure func(ownerID string, err error)
	// OnLoopbackIPv6Exhausted, when set, receives the pool exhaustion Core
	// reports with `emit_allocation_failure` before returning the error.
	OnLoopbackIPv6Exhausted func(ownerID string, err error)
}

var _ machinedb.DpuPools = (*DpuPools)(nil)

// AllocateLoopbackIPv6 is `machine::allocate_loopback_ip_v6` with no
// requested value.
func (p *DpuPools) AllocateLoopbackIPv6(ctx context.Context, q Querier, ownerID string) (*machinemodel.IPv6Addr, error) {
	hasRows, err := HasRows(ctx, q, PoolLoopbackIPv6)
	if err != nil {
		return nil, err
	}
	if !hasRows {
		return nil, nil
	}
	parse := func(value string) (*machinemodel.IPv6Addr, error) {
		addr, err := netip.ParseAddr(value)
		if err != nil || !addr.Is6() {
			return nil, &ParseError{Value: value, Pool: PoolLoopbackIPv6, OwnerType: OwnerTypeMachine, OwnerID: ownerID, Cause: errors.New("invalid IPv6 address syntax")}
		}
		return &machinemodel.IPv6Addr{Addr: addr}, nil
	}
	owned, err := FindOwnedAllocation(ctx, q, PoolLoopbackIPv6, OwnerTypeMachine, ownerID)
	if err != nil {
		return nil, err
	}
	if owned != nil {
		return parse(*owned)
	}
	value, err := Allocate(ctx, q, PoolLoopbackIPv6, OwnerTypeMachine, ownerID, nil)
	if err != nil {
		if errors.As(err, &EmptyError{}) && p.OnLoopbackIPv6Exhausted != nil {
			p.OnLoopbackIPv6Exhausted(ownerID, err)
		}
		return nil, err
	}
	return parse(value)
}

// AllocateFnnAsn is `resource_pool::allocate` on the fnn-asn pool for
// OwnerType::Machine.
func (p *DpuPools) AllocateFnnAsn(ctx context.Context, q Querier, ownerID string) (int64, error) {
	value, err := Allocate(ctx, q, PoolFnnAsn, OwnerTypeMachine, ownerID, nil)
	if err == nil {
		var asn uint64
		if asn, err = strconv.ParseUint(value, 10, 32); err == nil {
			return int64(asn), nil
		}
		err = &ParseError{Value: value, Pool: PoolFnnAsn, OwnerType: OwnerTypeMachine, OwnerID: ownerID, Cause: err}
	}
	if p.OnAsnAllocationFailure != nil {
		p.OnAsnAllocationFailure(ownerID, err)
	}
	return 0, err
}
