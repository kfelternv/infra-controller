package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Resource pools for startup seeding: the pool part of setup.rs (:454-518),
// crates/resource-pool/src/registry.rs `resolve`, crates/api-db/src/
// resource_pool.rs `reconcile_pool_defs` / `define` / `populate` / `allocate`
// and resource_pool/binding.rs. Only the Integrated (SQL) allocator and
// integer pools are ported.

// SeedResourcePoolRange is model::resource_pool::define::Range.
type SeedResourcePoolRange struct {
	Start string
	End   string // exclusive
	// AutoAssign is serde's `auto_assign`; nil is the default, true.
	AutoAssign *bool
}

func (r SeedResourcePoolRange) seedAutoAssign() bool { return r.AutoAssign == nil || *r.AutoAssign }

// SeedResourcePoolDef is Core's `[pools.<name>]` table: ResourcePoolConfig,
// which is ResourcePoolDef (ranges, prefix, type, delegate_prefix_len) plus
// the allocator selection (backend, remote_pool).
type SeedResourcePoolDef struct {
	Ranges            []SeedResourcePoolRange
	Prefix            *string
	Type              string // "ipv4" | "ipv6" | "ipv6prefix" | "integer"
	DelegatePrefixLen *uint8
	Backend           *string
	RemotePool        *string
}

const (
	seedPoolVlanID = "vlan-id" // model::resource_pool::common::VLANID
	seedPoolVni    = "vni"     // model::resource_pool::common::VNI

	seedVlanAllocationSlot = "vlan_id" // VLAN_ALLOCATION_SLOT
	seedVniAllocationSlot  = "vni"     // VNI_ALLOCATION_SLOT

	seedIntegratedAuthorityID = "local-db" // INTEGRATED_AUTHORITY_ID
	seedBackendIntegrated     = "integrated"
	seedBackendGrpc           = "grpc"

	seedMaxPoolSize = 250_000 // MAX_POOL_SIZE
	seedBindLimit   = 32768   // db::BIND_LIMIT
)

// seedStartupError is a failure Core reports as an eyre error that aborts
// startup; there is no gRPC mapping in Core, so the code is this port's choice
// and the message is Core's text.
func seedStartupError(code codes.Code, format string, a ...any) error {
	return status.Error(code, fmt.Sprintf(format, a...))
}

// seedValueDomain is `ResourcePoolValueDomain::from(ValueType)` on the
// pool/value type label, returning the stored `value_domain` text.
func seedValueDomain(poolType string) (string, bool) {
	switch poolType {
	case "integer":
		return "integer", true
	case "ipv4", "ipv6":
		return "ip_address", true
	case "ipv6prefix":
		return "ipv6_prefix", true
	}
	return "", false
}

// seedPoolBinding is model ResourcePoolBinding, a `resource_pool_binding` row.
type seedPoolBinding struct {
	BindingID   string
	PoolName    string
	ValueDomain string
	BackendName *string
	BackendKind string
	AuthorityID string
	RemotePool  string
}

// seedPoolSelection is model ResourcePoolSelection.
type seedPoolSelection struct {
	PoolName    string
	ValueDomain string
	BackendName *string
	BackendKind string
	AuthorityID string
	RemotePool  string
}

// matches is `ResourcePoolBinding::matches`.
func (b seedPoolBinding) matches(r seedPoolSelection) bool {
	return b.PoolName == r.PoolName && b.ValueDomain == r.ValueDomain && b.BackendKind == r.BackendKind &&
		b.AuthorityID == r.AuthorityID && b.RemotePool == r.RemotePool
}

// The helpers below print the Rust `Debug` form used in BindingError::Conflict.

func seedDebugDomain(v string) string {
	switch v {
	case "integer":
		return "Integer"
	case "ip_address":
		return "IpAddress"
	case "ipv6_prefix":
		return "Ipv6Prefix"
	}
	return v
}

func seedDebugKind(v string) string {
	if v == seedBackendGrpc {
		return "Grpc"
	}
	return "Integrated"
}

func seedDebugOption(v *string) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%q)", *v)
}

func (b seedPoolBinding) debug() string {
	return fmt.Sprintf("ResourcePoolBinding { binding_id: %s, pool_name: %q, value_domain: %s, backend_name: %s, backend_kind: %s, authority_id: %q, remote_pool: %q }",
		b.BindingID, b.PoolName, seedDebugDomain(b.ValueDomain), seedDebugOption(b.BackendName), seedDebugKind(b.BackendKind), b.AuthorityID, b.RemotePool)
}

func (r seedPoolSelection) debug() string {
	return fmt.Sprintf("ResourcePoolSelection { pool_name: %q, value_domain: %s, backend_name: %s, backend_kind: %s, authority_id: %q, remote_pool: %q }",
		r.PoolName, seedDebugDomain(r.ValueDomain), seedDebugOption(r.BackendName), seedDebugKind(r.BackendKind), r.AuthorityID, r.RemotePool)
}

func seedBindingConflict(stored seedPoolBinding, requested seedPoolSelection) error {
	return seedStartupError(codes.FailedPrecondition, "resource pool %q binding cannot change: stored %s, requested %s",
		requested.PoolName, stored.debug(), requested.debug())
}

// seedValidateIntegrated is registry.rs `validate_integrated`; the error is
// ResourcePoolRegistryError, which Core maps to FailedPrecondition.
func seedValidateIntegrated(name, backendKind, authorityID, remotePool string) error {
	if backendKind != seedBackendIntegrated || authorityID != seedIntegratedAuthorityID {
		return failedPrecondition("pool %q selects an unsupported allocation authority", name)
	}
	if remotePool != name {
		return failedPrecondition("integrated pool %q cannot use a different remote_pool", name)
	}
	return nil
}

// seedRegistries holds each Server's ResourcePoolRegistry: the bindings
// DefineResourcePools resolved, keyed by pool name. Core keeps the registry on
// its Api object; Server has no field for it.
var seedRegistries sync.Map // *Server -> map[string]seedPoolBinding

func seedRegistry(s *Server) map[string]seedPoolBinding {
	if v, ok := seedRegistries.Load(s); ok {
		return v.(map[string]seedPoolBinding)
	}
	return nil
}

// seedRequiresExternalPreparation is
// `SegmentAllocations::requires_external_preparation`: an overlay segment
// whose VLAN or VNI pool is registered with a remote backend.
func seedRequiresExternalPreparation(s *Server, segmentType string) bool {
	if segmentType == seedSegmentUnderlay {
		return false
	}
	reg := seedRegistry(s)
	for _, name := range []string{seedPoolVlanID, seedPoolVni} {
		if b, ok := reg[name]; ok && b.BackendKind != seedBackendIntegrated {
			return true
		}
	}
	return false
}

// --- db::resource_pool::binding ----------------------------------------------

func seedScanBindings(rows *sql.Rows, err error) ([]seedPoolBinding, error) {
	if err != nil {
		return nil, dbErr(err)
	}
	cols, err := rows.Columns()
	if err != nil {
		rows.Close()
		return nil, dbErr(err)
	}
	var out []seedPoolBinding
	for rows.Next() {
		var (
			b       seedPoolBinding
			backend sql.NullString
		)
		dest := make([]any, len(cols))
		for i, c := range cols {
			switch c {
			case "binding_id":
				dest[i] = &b.BindingID
			case "pool_name":
				dest[i] = &b.PoolName
			case "value_domain":
				dest[i] = &b.ValueDomain
			case "backend_name":
				dest[i] = &backend
			case "backend_kind":
				dest[i] = &b.BackendKind
			case "authority_id":
				dest[i] = &b.AuthorityID
			case "remote_pool":
				dest[i] = &b.RemotePool
			default:
				dest[i] = new(any)
			}
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		b.BackendName = strPtr(backend)
		out = append(out, b)
	}
	return out, seedCloseRows(rows)
}

// seedAllBindings is `binding::all`.
func seedAllBindings(ctx context.Context, q seedQuerier) ([]seedPoolBinding, error) {
	return seedScanBindings(q.QueryContext(ctx, `SELECT * FROM resource_pool_binding ORDER BY pool_name`))
}

// seedLoadBinding is `binding::load`.
func seedLoadBinding(ctx context.Context, q seedQuerier, name string) (*seedPoolBinding, error) {
	bs, err := seedScanBindings(q.QueryContext(ctx, `SELECT * FROM resource_pool_binding WHERE pool_name = $1`, name))
	if err != nil || len(bs) == 0 {
		return nil, err
	}
	return &bs[0], nil
}

// seedBindOrVerify is `binding::bind_or_verify`.
func seedBindOrVerify(ctx context.Context, tx *sql.Tx, requested seedPoolSelection) (seedPoolBinding, error) {
	_, err := tx.ExecContext(ctx, `INSERT INTO resource_pool_binding
        (binding_id, pool_name, value_domain, backend_name, backend_kind, authority_id, remote_pool)
        VALUES ($1, $2, $3, $4, $5, $6, $7)
        ON CONFLICT (pool_name) DO NOTHING`,
		newUUID(), requested.PoolName, requested.ValueDomain, nullable(requested.BackendName),
		requested.BackendKind, requested.AuthorityID, requested.RemotePool)
	if err != nil {
		return seedPoolBinding{}, dbErr(err)
	}
	stored, err := seedLoadBinding(ctx, tx, requested.PoolName)
	if err != nil {
		return seedPoolBinding{}, err
	}
	if stored == nil {
		return seedPoolBinding{}, notFound("resource pool binding after insert", requested.PoolName)
	}
	if !stored.matches(requested) {
		return seedPoolBinding{}, seedBindingConflict(*stored, requested)
	}
	return *stored, nil
}

// seedPoolDefJSON is the serde form of ResourcePoolDef, the
// `resource_pool_def.definition` column.
type seedPoolDefJSON struct {
	Ranges            []seedPoolRangeJSON `json:"ranges"`
	Prefix            *string             `json:"prefix"`
	Type              string              `json:"type"`
	DelegatePrefixLen *uint8              `json:"delegate_prefix_len"`
}

type seedPoolRangeJSON struct {
	Start      string `json:"start"`
	End        string `json:"end"`
	AutoAssign bool   `json:"auto_assign"`
}

func seedPoolDefJSONForm(def SeedResourcePoolDef) seedPoolDefJSON {
	out := seedPoolDefJSON{Ranges: []seedPoolRangeJSON{}, Prefix: def.Prefix, Type: def.Type, DelegatePrefixLen: def.DelegatePrefixLen}
	for _, r := range def.Ranges {
		out.Ranges = append(out.Ranges, seedPoolRangeJSON{r.Start, r.End, r.seedAutoAssign()})
	}
	return out
}

// seedDecodeStoredPoolDef is serde's `Deserialize for ResourcePoolDef`
// (deny_unknown_fields at both levels; `type`, `start` and `end` required).
func seedDecodeStoredPoolDef(raw string) (seedPoolDefJSON, error) {
	var in struct {
		Ranges []struct {
			Start      *string `json:"start"`
			End        *string `json:"end"`
			AutoAssign *bool   `json:"auto_assign"`
		} `json:"ranges"`
		Prefix            *string `json:"prefix"`
		Type              *string `json:"type"`
		DelegatePrefixLen *uint8  `json:"delegate_prefix_len"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return seedPoolDefJSON{}, err
	}
	if in.Type == nil {
		return seedPoolDefJSON{}, errors.New("missing field `type`")
	}
	if _, ok := seedValueDomain(*in.Type); !ok {
		return seedPoolDefJSON{}, fmt.Errorf("unknown variant `%s`", *in.Type)
	}
	out := seedPoolDefJSON{Ranges: []seedPoolRangeJSON{}, Prefix: in.Prefix, Type: *in.Type, DelegatePrefixLen: in.DelegatePrefixLen}
	for _, r := range in.Ranges {
		if r.Start == nil || r.End == nil {
			return seedPoolDefJSON{}, errors.New("missing field in range")
		}
		out.Ranges = append(out.Ranges, seedPoolRangeJSON{*r.Start, *r.End, r.AutoAssign == nil || *r.AutoAssign})
	}
	return out, nil
}

func seedPoolDefEqual(a, b seedPoolDefJSON) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// seedExistingPoolDomains is `binding::existing_pool_domains`.
func seedExistingPoolDomains(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, value_type, NULL::jsonb AS definition
        FROM resource_pool GROUP BY name, value_type
        UNION ALL
        SELECT name, NULL::resource_pool_type, definition FROM resource_pool_def
        WHERE NOT EXISTS (SELECT 1 FROM resource_pool
            WHERE resource_pool.name = resource_pool_def.name)`)
	if err != nil {
		return nil, dbErr(err)
	}
	pools := map[string]string{}
	for rows.Next() {
		var (
			name                  string
			valueType, definition sql.NullString
		)
		if err := rows.Scan(&name, &valueType, &definition); err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		var poolType string
		switch {
		case valueType.Valid:
			poolType = valueType.String
		case definition.Valid:
			def, err := seedDecodeStoredPoolDef(definition.String)
			if err != nil {
				rows.Close()
				return nil, dbErr(err)
			}
			poolType = def.Type
		default:
			rows.Close()
			return nil, internalf("resource pool %q has neither a type nor a definition", name)
		}
		domain, ok := seedValueDomain(poolType)
		if !ok {
			rows.Close()
			return nil, dbErr(fmt.Errorf("unknown resource_pool_type %q", poolType))
		}
		if first, seen := pools[name]; seen && first != domain {
			rows.Close()
			return nil, seedStartupError(codes.FailedPrecondition,
				"resource pool %q has conflicting stored value domains %s and %s", name, first, domain)
		}
		pools[name] = domain
	}
	return pools, seedCloseRows(rows)
}

// --- startup pool definition -------------------------------------------------

// seedResolvePoolSelection is setup.rs `resolve_pool_selection` (:1630).
func seedResolvePoolSelection(name string, def SeedResourcePoolDef) (seedPoolSelection, error) {
	domain, ok := seedValueDomain(def.Type)
	if !ok {
		// The Rust ResourcePoolType cannot hold this; the config loader rejects it.
		return seedPoolSelection{}, invalidArg("resource pool `%s`: unknown type `%s`, expected one of `ipv4`, `ipv6`, `ipv6prefix`, `integer`", name, def.Type)
	}
	if strings.TrimSpace(name) == "" {
		return seedPoolSelection{}, seedStartupError(codes.InvalidArgument, "resource pool name must not be empty")
	}
	if def.Backend != nil {
		return seedPoolSelection{}, seedUnimplemented("named resource pool backends (`backend` in [pools.*], resolved through resource_pool_backends)")
	}
	remotePool := name
	if def.RemotePool != nil {
		remotePool = *def.RemotePool
	}
	if remotePool != name {
		return seedPoolSelection{}, seedStartupError(codes.InvalidArgument,
			"integrated resource pool `%s` requires remote_pool to equal its logical name", name)
	}
	return seedPoolSelection{
		PoolName:    name,
		ValueDomain: domain,
		BackendKind: seedBackendIntegrated,
		AuthorityID: seedIntegratedAuthorityID,
		RemotePool:  remotePool,
	}, nil
}

// DefineResourcePools ports the resource pool step of Core's startup
// (crates/api-core/src/setup.rs:454-518) for a seeding, non-listen-only
// instance: it rejects saved gRPC bindings, resolves and saves each pool's
// backend binding (ResourcePoolRegistry::resolve, SeedConfiguration), then
// runs db::resource_pool::reconcile_pool_defs, all in one transaction. A pool
// that already has inventory or a snapshot is left unchanged.
//
// Not ported: IPv6 address and IPv6 prefix pool types and named backends
// (Unimplemented), IB
// fabric PKey pools, the route-server and site-prefix writes Core makes in the
// same transaction, and create_common_pools' mandatory-pool readiness check.
func (s *Server) DefineResourcePools(ctx context.Context, cfg InitialNetworkConfig) error {
	names := seedSortedKeys(cfg.Pools)
	configured := map[string]seedPoolSelection{}
	for _, name := range names {
		sel, err := seedResolvePoolSelection(name, cfg.Pools[name])
		if err != nil {
			return err
		}
		configured[name] = sel
	}

	var registry map[string]seedPoolBinding
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		bindings, err := seedAllBindings(ctx, tx)
		if err != nil {
			return err
		}
		for _, b := range bindings {
			if b.BackendKind != seedBackendIntegrated {
				return seedStartupError(codes.FailedPrecondition,
					"resource pool `%s` has a saved gRPC binding; v2.4 requires integrated allocation", b.PoolName)
			}
		}
		// ResourcePoolMonitor::resolve_registry reads the bindings again to
		// pick provider clients; with Integrated bindings it selects none.
		if _, err := seedAllBindings(ctx, tx); err != nil {
			return err
		}
		if registry, err = seedResolveRegistry(ctx, tx, configured); err != nil {
			return err
		}
		return seedReconcilePoolDefs(ctx, tx, cfg.Pools)
	})
	if err != nil {
		return err
	}
	seedRegistries.Store(s, registry)
	return nil
}

// seedResolveRegistry is `ResourcePoolRegistry::resolve_with_remotes`
// (registry.rs:258) with PoolDefinitionSource::SeedConfiguration and no
// remote providers.
func seedResolveRegistry(ctx context.Context, tx *sql.Tx, configured map[string]seedPoolSelection) (map[string]seedPoolBinding, error) {
	for _, name := range seedSortedKeys(configured) {
		sel := configured[name]
		if err := seedValidateIntegrated(name, sel.BackendKind, sel.AuthorityID, sel.RemotePool); err != nil {
			return nil, err
		}
	}
	stored, err := seedAllBindings(ctx, tx)
	if err != nil {
		return nil, err
	}
	bindings := map[string]seedPoolBinding{}
	for _, b := range stored {
		if err := seedValidateIntegrated(b.PoolName, b.BackendKind, b.AuthorityID, b.RemotePool); err != nil {
			return nil, err
		}
		bindings[b.PoolName] = b
	}

	existing, err := seedExistingPoolDomains(ctx, tx)
	if err != nil {
		return nil, err
	}
	selections := map[string]seedPoolSelection{}
	for name, sel := range configured {
		selections[name] = sel
	}
	for name, domain := range existing {
		if sel, ok := selections[name]; ok {
			// Seed configuration takes the stored value family.
			sel.ValueDomain = domain
			selections[name] = sel
		} else if b, bound := bindings[name]; !bound || b.BackendKind == seedBackendIntegrated {
			selections[name] = seedPoolSelection{
				PoolName:    name,
				ValueDomain: domain,
				BackendKind: seedBackendIntegrated,
				AuthorityID: seedIntegratedAuthorityID,
				RemotePool:  name,
			}
		}
	}

	pools := map[string]seedPoolBinding{}
	for _, b := range stored { // name order
		if sel, ok := selections[b.PoolName]; ok {
			delete(selections, b.PoolName)
			if !b.matches(sel) {
				return nil, seedBindingConflict(b, sel)
			}
		}
		pools[b.PoolName] = b
	}
	// Insert pools in name order so instances registering the same pools do
	// not deadlock by locking them in opposite orders.
	for _, name := range seedSortedKeys(selections) {
		b, err := seedBindOrVerify(ctx, tx, selections[name])
		if err != nil {
			return nil, err
		}
		if err := seedValidateIntegrated(b.PoolName, b.BackendKind, b.AuthorityID, b.RemotePool); err != nil {
			return nil, err
		}
		pools[b.PoolName] = b
	}
	return pools, nil
}

// seedPoolHasRows is `pool_has_rows`.
func seedPoolHasRows(ctx context.Context, q seedQuerier, name string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resource_pool WHERE name = $1)`, name).Scan(&exists)
	if err != nil {
		return false, dbErr(err)
	}
	return exists, nil
}

// seedReconcilePoolDefs is `reconcile_pool_defs` (resource_pool.rs:1206).
// Rust walks its HashMap in unspecified order; this port walks names sorted.
func seedReconcilePoolDefs(ctx context.Context, tx *sql.Tx, declared map[string]SeedResourcePoolDef) error {
	// all_stored_defs
	rows, err := tx.QueryContext(ctx, `SELECT name, definition FROM resource_pool_def`)
	if err != nil {
		return dbErr(err)
	}
	stored := map[string]seedPoolDefJSON{}
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			rows.Close()
			return dbErr(err)
		}
		def, err := seedDecodeStoredPoolDef(raw)
		if err != nil {
			rows.Close()
			return dbErr(err)
		}
		stored[name] = def
	}
	if err := seedCloseRows(rows); err != nil {
		return err
	}
	bindings, err := seedAllBindings(ctx, tx)
	if err != nil {
		return err
	}
	remote := map[string]bool{}
	for _, b := range bindings {
		if b.BackendKind == seedBackendGrpc {
			remote[b.PoolName] = true
		}
	}

	for _, name := range seedSortedKeys(declared) {
		def := declared[name]
		present := remote[name]
		if !present {
			if present, err = seedPoolHasRows(ctx, tx, name); err != nil {
				return err
			}
		}
		storedDef, snapshot := stored[name]
		switch {
		case snapshot && !present:
			slog.Error("Resource Pool snapshot exists but resource_pool has no rows for it; manual recovery required",
				"pool_name", name, "stored", storedDef)
		case snapshot && seedPoolDefEqual(storedDef, seedPoolDefJSONForm(def)):
		case snapshot:
			slog.Warn("config definition drifted", "resource_kind", "resource_pool", "drift_kind", "changed",
				"name", name, "stored", storedDef, "declared", seedPoolDefJSONForm(def))
		case present:
			if err := seedInsertPoolDef(ctx, tx, name, def); err != nil {
				return err
			}
			slog.Info("Recorded Resource Pool seed definition", "pool_name", name)
		default:
			if err := seedDefinePool(ctx, tx, name, def); err != nil {
				return err
			}
			if err := seedInsertPoolDef(ctx, tx, name, def); err != nil {
				return err
			}
			slog.Info("Seeded Resource Pool definition snapshot for pool", "pool_name", name)
		}
	}
	for _, name := range seedSortedKeys(stored) {
		if _, ok := declared[name]; !ok {
			slog.Warn("config definition drifted", "resource_kind", "resource_pool", "drift_kind", "dropped", "name", name)
		}
	}
	return nil
}

// seedInsertPoolDef is `insert_pool_def`.
func seedInsertPoolDef(ctx context.Context, tx *sql.Tx, name string, def SeedResourcePoolDef) error {
	b, _ := json.Marshal(seedPoolDefJSONForm(def))
	_, err := tx.ExecContext(ctx, `
        INSERT INTO resource_pool_def (name, definition, seeded_at)
        VALUES ($1, $2, NOW())
    `, name, string(b))
	if err != nil {
		return dbErr(err)
	}
	return nil
}

// seedDefinePool is `define` (resource_pool.rs:1279) for integer pools. Its
// DefineResourcePoolError aborts Core's startup; the message is its Display.
func seedDefinePool(ctx context.Context, tx *sql.Tx, name string, def SeedResourcePoolDef) error {
	if name == "pkey" {
		return seedStartupError(codes.InvalidArgument, "pkey pool is deprecated. Use ib_fabrics.default.pkeys as replacement")
	}
	switch {
	case def.Prefix == nil && len(def.Ranges) == 0:
		return seedStartupError(codes.InvalidArgument, "Please provide one of 'prefix' or 'ranges'")
	case def.Prefix != nil && len(def.Ranges) != 0:
		return seedStartupError(codes.InvalidArgument, "Please provide only one of 'prefix' or 'ranges'")
	case def.Prefix != nil:
		if def.Type == "integer" {
			return seedStartupError(codes.InvalidArgument, "Pool type 'integer' cannot take a prefix")
		}
		if def.Type == "ipv4" {
			// define_by_prefix, ResourcePoolType::Ipv4: expand_ip_prefix,
			// network address up to, not including, the broadcast address.
			prefix, err := netip.ParsePrefix(*def.Prefix)
			if err != nil {
				return seedStartupError(codes.InvalidArgument, "invalid IP address syntax")
			}
			if !prefix.Addr().Is4() {
				return seedStartupError(codes.InvalidArgument, "invalid IPv4 network: %s", *def.Prefix)
			}
			start := seedIPv4ToU32(prefix.Masked().Addr())
			end := start | uint32(uint64(1)<<(32-prefix.Bits())-1)
			return seedDefineIPv4Values(ctx, tx, name, start, end, true)
		}
		return seedUnimplemented("resource pool type `" + def.Type + "` (define_by_prefix for IPv6 address and IPv6 prefix pools)")
	}
	for _, r := range def.Ranges {
		if def.Type == "ipv4" {
			// define_by_range, ResourcePoolType::Ipv4: expand_ip_range,
			// start inclusive, end exclusive.
			start, err := netip.ParseAddr(r.Start)
			if err != nil || !start.Is4() {
				return seedStartupError(codes.InvalidArgument, "invalid IPv4 address syntax")
			}
			end, err := netip.ParseAddr(r.End)
			if err != nil || !end.Is4() {
				return seedStartupError(codes.InvalidArgument, "invalid IPv4 address syntax")
			}
			if err := seedDefineIPv4Values(ctx, tx, name, seedIPv4ToU32(start), seedIPv4ToU32(end), r.seedAutoAssign()); err != nil {
				return err
			}
			continue
		}
		if def.Type != "integer" {
			return seedUnimplemented("resource pool type `" + def.Type + "` (define_by_range for IPv6 address and IPv6 prefix pools)")
		}
		// expand_int_range: start inclusive, end exclusive.
		start, err := seedParseIntegerRangeBound(r.Start)
		if err != nil {
			return seedStartupError(codes.InvalidArgument, "%s", err)
		}
		end, err := seedParseIntegerRangeBound(r.End)
		if err != nil {
			return seedStartupError(codes.InvalidArgument, "%s", err)
		}
		var count uint64
		if end > start {
			count = uint64(end) - uint64(start)
		}
		if count > seedMaxPoolSize {
			return seedStartupError(codes.InvalidArgument, "max pool size exceeded. %d > %d", count, seedMaxPoolSize)
		}
		values := make([]string, 0, count)
		for v := start; v < end; v++ {
			values = append(values, strconv.FormatInt(v, 10))
		}
		if err := seedPopulatePool(ctx, tx, name, "integer", values, r.seedAutoAssign()); err != nil {
			return err
		}
	}
	return nil
}

func seedIPv4ToU32(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// seedDefineIPv4Values populates an IPv4 pool with the addresses start..end
// (end exclusive), as the Ipv4 arms of define_by_prefix and define_by_range
// (resource_pool.rs:1325, :1398) do after expanding their input.
func seedDefineIPv4Values(ctx context.Context, tx *sql.Tx, name string, start, end uint32, autoAssign bool) error {
	var count uint64
	if end > start {
		count = uint64(end) - uint64(start)
	}
	if count > seedMaxPoolSize {
		return seedStartupError(codes.InvalidArgument, "max pool size exceeded. %d > %d", count, seedMaxPoolSize)
	}
	values := make([]string, 0, count)
	for v := start; v < end; v++ {
		values = append(values, netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String())
	}
	return seedPopulatePool(ctx, tx, name, "ipv4", values, autoAssign)
}

// seedRustParseInt is Rust's `i64::from_str_radix` narrowed to bits, with
// ParseIntError's Display text.
func seedRustParseInt(s string, radix, bits int) (int64, error) {
	if s == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	v, err := strconv.ParseInt(s, radix, bits)
	if err == nil {
		return v, nil
	}
	if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(s, "-") {
			return 0, errors.New("number too small to fit in target type")
		}
		return 0, errors.New("number too large to fit in target type")
	}
	return 0, errors.New("invalid digit found in string")
}

// seedParseIntegerRangeBound is `parse_integer_range_bound` (define.rs:114).
func seedParseIntegerRangeBound(value string) (int64, error) {
	value = strings.ToLower(value)
	radix := 10
	if strings.HasPrefix(value, "0x") {
		radix = 16
	}
	for strings.HasPrefix(value, "0x") {
		value = value[2:]
	}
	return seedRustParseInt(value, radix, 64)
}

// seedPopulatePool is `populate` (resource_pool.rs:241).
func seedPopulatePool(ctx context.Context, tx *sql.Tx, name, valueType string, values []string, autoAssign bool) error {
	version := seedConfigVersionInitial()
	const perRow = 6
	for len(values) > 0 {
		chunk := values
		if len(chunk) > seedBindLimit/perRow {
			chunk = chunk[:seedBindLimit/perRow]
		}
		values = values[len(chunk):]
		var q strings.Builder
		q.WriteString(`INSERT INTO resource_pool(name, value, value_type, state, state_version, auto_assign) VALUES `)
		args := make([]any, 0, len(chunk)*perRow)
		for i, v := range chunk {
			if i > 0 {
				q.WriteString(", ")
			}
			n := i * perRow
			fmt.Fprintf(&q, "($%d, $%d, $%d, $%d, $%d, $%d)", n+1, n+2, n+3, n+4, n+5, n+6)
			args = append(args, name, v, valueType, `{"state":"free"}`, version, autoAssign)
		}
		q.WriteString(`ON CONFLICT (name, value) DO NOTHING`)
		if _, err := tx.ExecContext(ctx, q.String(), args...); err != nil {
			return dbErr(err)
		}
	}
	return nil
}

// --- allocation --------------------------------------------------------------

// seedSelectForAllocation is `ResourcePoolRegistry::select_for_allocation`
// (registry.rs:165): a registered pool uses its resolved backend; otherwise
// the binding and inventory are read in the entity transaction. Every outcome
// that does not fail selects the Integrated allocator.
func (s *Server) seedSelectForAllocation(ctx context.Context, tx *sql.Tx, pool string) error {
	if b, ok := seedRegistry(s)[pool]; ok {
		if b.BackendKind != seedBackendIntegrated {
			// ResourcePoolBackend::require_integrated
			return failedPrecondition("operation requires an integrated resource pool")
		}
		return nil
	}
	stored, err := seedLoadBinding(ctx, tx, pool)
	if err != nil {
		return err
	}
	if stored != nil {
		return seedValidateIntegrated(stored.PoolName, stored.BackendKind, stored.AuthorityID, stored.RemotePool)
	}
	_, err = seedPoolHasRows(ctx, tx, pool)
	return err
}

// seedAllocateSegmentValue is handlers/network_segment.rs
// `allocate_segment_value` with no prepared allocation: select the backend,
// then db::resource_pool::allocate (resource_pool.rs:287) for owner type
// network_segment with the segment name as owner. bits is the Rust value
// type's width (i16 for the VLAN, i32 for the VNI). Errors follow
// `allocation_error`.
func (s *Server) seedAllocateSegmentValue(ctx context.Context, tx *sql.Tx, owner, pool, slot string, bits int) (int64, error) {
	if err := s.seedSelectForAllocation(ctx, tx, pool); err != nil {
		return 0, err
	}
	const ownerType = "network_segment"
	allocated, _ := json.Marshal(struct {
		State     string `json:"state"`
		Owner     string `json:"owner"`
		OwnerType string `json:"owner_type"`
	}{"allocated", owner, ownerType})
	const freeState = `{"state":"free"}`

	var value string
	err := tx.QueryRowContext(ctx, `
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
`, pool, freeState, string(allocated), true, nil).Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// `stats`: read at failure time to tell an empty pool from a missing range.
		var autoUsed, autoFree, manualUsed, manualFree, used, free int64
		serr := tx.QueryRowContext(ctx, `SELECT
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
                        ) split_stats`, freeState, pool).
			Scan(&autoUsed, &autoFree, &manualUsed, &manualFree, &used, &free)
		if serr != nil {
			return 0, dbErr(serr)
		}
		if autoFree == 0 {
			if autoUsed != 0 {
				// ResourcePoolError::Empty
				return 0, status.Error(codes.ResourceExhausted, "pool "+slot)
			}
			// ResourcePoolError::MissingAllocationRange
			return 0, failedPrecondition("resource-pool `%s` has no automatic allocation range", pool)
		}
		// Free rows existed but none was selected (all locked and skipped).
		return 0, dbErr(err)
	case err != nil:
		return 0, dbErr(err)
	}
	out, perr := seedRustParseInt(value, 10, bits)
	if perr != nil {
		// ResourcePoolError::Parse inside CarbideError::ResourcePoolDatabaseError.
		return 0, status.Errorf(codes.Internal,
			"resource pool database error: cannot convert '%s' to %s's pool type for %s %s: %s",
			value, pool, ownerType, owner, perr)
	}
	return out, nil
}
