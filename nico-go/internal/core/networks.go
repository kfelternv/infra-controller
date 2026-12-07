package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Startup seeding of the initial domain and the configured network segments:
// the Go port of crates/api-core/src/db_init.rs `create_initial_domain` and
// `create_initial_networks` on its whole-batch path. The segment, prefix and
// DNS statements live in networks_segment.go, resource pools in
// networks_pools.go.

// NetworkDefinition is Core's `[networks.<name>]` TOML table
// (crates/api-model/src/network_segment/mod.rs:91).
type NetworkDefinition struct {
	Type                     string // "admin" | "underlay" | "hostinband"
	Prefix                   netip.Prefix
	PrefixV6                 *netip.Prefix
	Gateway                  *netip.Addr
	DHCPv6LinkAddress        *netip.Addr
	MTU                      int32
	ReserveFirst             int32
	AllocationStrategy       string // "" or "dynamic" | "reserved"
	InferSlaacEui64Addresses bool
	VpcName                  *string
}

// InitialNetworkConfig holds the startup inputs Core reads from its config file.
type InitialNetworkConfig struct {
	InitialDomainName *string                        // site `initial_domain_name`
	Networks          map[string]NetworkDefinition   // `[networks.*]`
	Pools             map[string]SeedResourcePoolDef // `[pools.*]`

	// The settings below belong on Config; they are read here until server.go
	// carries them.

	// AdminFnnEnabled is `fnn.admin_vpc.enabled`: startup then attaches the
	// Admin segments to the admin VPC (CreateConfiguredAdminVpc).
	AdminFnnEnabled bool
	// TenantPrefixOverlapEnabled is the site `tenant_prefix_overlap_enabled`.
	TenantPrefixOverlapEnabled bool
	// SiteFabricNullRoutes is true when `site_fabric_null_routes` is set.
	SiteFabricNullRoutes bool
}

// seedQuerier is the part of *sql.DB and *sql.Tx the seeding statements use.
type seedQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// seedUnimplemented names a Core path this port does not carry.
func seedUnimplemented(path string) error {
	return status.Error(codes.Unimplemented, "nico-go has not ported "+path)
}

const (
	seedSegmentAdmin      = "admin"
	seedSegmentUnderlay   = "underlay"
	seedSegmentHostInband = "host_inband"

	seedStaticAssignmentsName = "static-assignments" // STATIC_ASSIGNMENTS_SEGMENT_NAME
	seedStaticAssignmentsV4   = "169.254.254.254/32"
	seedStaticAssignmentsV6   = "100::/128"

	seedMTUMin = 576
	seedMTUMax = 9000
)

// seedSegmentType is `From<NetworkDefinitionSegmentType> for NetworkSegmentType`,
// returning the `network_segment_type_t` label.
func seedSegmentType(defType string) (string, bool) {
	switch defType {
	case "admin":
		return seedSegmentAdmin, true
	case "underlay":
		return seedSegmentUnderlay, true
	case "hostinband":
		return seedSegmentHostInband, true
	}
	return "", false
}

func seedAllocationStrategy(v string) (string, bool) {
	switch v {
	case "", "dynamic":
		return "dynamic", true
	case "reserved":
		return "reserved", true
	}
	return "", false
}

// seedCheckDefinitions rejects values the Rust NetworkDefinition cannot hold;
// Core's config loader fails on them before startup reaches seeding.
func seedCheckDefinitions(networks map[string]NetworkDefinition) error {
	for _, name := range seedSortedKeys(networks) {
		def := networks[name]
		if _, ok := seedSegmentType(def.Type); !ok {
			return invalidArg("network \"%s\": unknown type `%s`, expected one of `admin`, `underlay`, `hostinband`", name, def.Type)
		}
		if _, ok := seedAllocationStrategy(def.AllocationStrategy); !ok {
			return invalidArg("network \"%s\": unknown allocation_strategy `%s`, expected one of `dynamic`, `reserved`", name, def.AllocationStrategy)
		}
		if !def.Prefix.IsValid() {
			return invalidArg("network \"%s\": prefix is not a valid CIDR", name)
		}
		if def.PrefixV6 != nil && !def.PrefixV6.IsValid() {
			return invalidArg("network \"%s\": prefix_v6 is not a valid CIDR", name)
		}
		if def.Gateway != nil && !def.Gateway.IsValid() {
			return invalidArg("network \"%s\": gateway is not a valid IP address", name)
		}
		if def.DHCPv6LinkAddress != nil && !def.DHCPv6LinkAddress.IsValid() {
			return invalidArg("network \"%s\": dhcpv6_link_address is not a valid IP address", name)
		}
	}
	return nil
}

func seedSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --- NetworkDefinition JSON (serde) -----------------------------------------

// seedNetworkDefJSON is the serde form of NetworkDefinition: every field is
// written, absent options as null.
type seedNetworkDefJSON struct {
	Type                     string  `json:"type"`
	Prefix                   string  `json:"prefix"`
	PrefixV6                 *string `json:"prefix_v6"`
	Gateway                  *string `json:"gateway"`
	DHCPv6LinkAddress        *string `json:"dhcpv6_link_address"`
	MTU                      int32   `json:"mtu"`
	ReserveFirst             int32   `json:"reserve_first"`
	AllocationStrategy       string  `json:"allocation_strategy"`
	InferSlaacEui64Addresses bool    `json:"infer_slaac_eui64_addresses"`
	VpcName                  *string `json:"vpc_name"`
}

func seedDefJSONForm(def NetworkDefinition) seedNetworkDefJSON {
	strategy, _ := seedAllocationStrategy(def.AllocationStrategy)
	out := seedNetworkDefJSON{
		Type:                     def.Type,
		Prefix:                   def.Prefix.String(),
		MTU:                      def.MTU,
		ReserveFirst:             def.ReserveFirst,
		AllocationStrategy:       strategy,
		InferSlaacEui64Addresses: def.InferSlaacEui64Addresses,
		VpcName:                  def.VpcName,
	}
	if def.PrefixV6 != nil {
		out.PrefixV6 = seedPtr(def.PrefixV6.String())
	}
	if def.Gateway != nil {
		out.Gateway = seedPtr(def.Gateway.String())
	}
	if def.DHCPv6LinkAddress != nil {
		out.DHCPv6LinkAddress = seedPtr(def.DHCPv6LinkAddress.String())
	}
	return out
}

// seedDefinitionJSON is `serde_json::to_value(def)` for the
// `network_def.definition` column.
func seedDefinitionJSON(def NetworkDefinition) string {
	b, _ := json.Marshal(seedDefJSONForm(def))
	return string(b)
}

// seedParseIPNetwork is ipnetwork's `FromStr`: a bare address is a host prefix.
func seedParseIPNetwork(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("invalid address: %s", s)
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// seedDecodeStoredDef is serde's `Deserialize for NetworkDefinition`
// (deny_unknown_fields; type, prefix, mtu and reserve_first are required). It
// returns the canonical serde form for comparison with a declaration.
func seedDecodeStoredDef(raw string) (seedNetworkDefJSON, error) {
	var in struct {
		Type                     *string `json:"type"`
		Prefix                   *string `json:"prefix"`
		PrefixV6                 *string `json:"prefix_v6"`
		Gateway                  *string `json:"gateway"`
		DHCPv6LinkAddress        *string `json:"dhcpv6_link_address"`
		MTU                      *int32  `json:"mtu"`
		ReserveFirst             *int32  `json:"reserve_first"`
		AllocationStrategy       *string `json:"allocation_strategy"`
		InferSlaacEui64Addresses *bool   `json:"infer_slaac_eui64_addresses"`
		VpcName                  *string `json:"vpc_name"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return seedNetworkDefJSON{}, err
	}
	if in.Type == nil || in.Prefix == nil || in.MTU == nil || in.ReserveFirst == nil {
		return seedNetworkDefJSON{}, errors.New("missing field in stored NetworkDefinition")
	}
	if _, ok := seedSegmentType(*in.Type); !ok {
		return seedNetworkDefJSON{}, fmt.Errorf("unknown variant `%s`", *in.Type)
	}
	out := seedNetworkDefJSON{Type: *in.Type, MTU: *in.MTU, ReserveFirst: *in.ReserveFirst, VpcName: in.VpcName, AllocationStrategy: "dynamic"}
	p, err := seedParseIPNetwork(*in.Prefix)
	if err != nil {
		return seedNetworkDefJSON{}, err
	}
	out.Prefix = p.String()
	if in.PrefixV6 != nil {
		p, err := seedParseIPNetwork(*in.PrefixV6)
		if err != nil {
			return seedNetworkDefJSON{}, err
		}
		out.PrefixV6 = seedPtr(p.String())
	}
	for _, f := range []struct {
		in  *string
		out **string
	}{{in.Gateway, &out.Gateway}, {in.DHCPv6LinkAddress, &out.DHCPv6LinkAddress}} {
		if f.in == nil {
			continue
		}
		a, ok := parseIP(*f.in)
		if !ok {
			return seedNetworkDefJSON{}, fmt.Errorf("invalid IP address syntax: %s", *f.in)
		}
		*f.out = seedPtr(a.String())
	}
	if in.AllocationStrategy != nil {
		v, ok := seedAllocationStrategy(*in.AllocationStrategy)
		if !ok || *in.AllocationStrategy == "" {
			return seedNetworkDefJSON{}, fmt.Errorf("unknown variant `%s`", *in.AllocationStrategy)
		}
		out.AllocationStrategy = v
	}
	if in.InferSlaacEui64Addresses != nil {
		out.InferSlaacEui64Addresses = *in.InferSlaacEui64Addresses
	}
	return out, nil
}

func seedDefJSONEqual(a, b seedNetworkDefJSON) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// seedDiagnoseDrift is `diagnose_network_def_drift`. Core emits a
// ConfigDefinitionDrifted event; this port logs it.
func seedDiagnoseDrift(name string, stored seedNetworkDefJSON, declared NetworkDefinition) {
	if !seedDefJSONEqual(stored, seedDefJSONForm(declared)) {
		slog.Warn("config definition drifted", "resource_kind", "network_definition", "drift_kind", "changed",
			"name", name, "stored", stored, "declared", seedDefJSONForm(declared))
	}
}

// --- NewNetworkSegment::build_from -------------------------------------------

type seedNewPrefix struct {
	Prefix            netip.Prefix
	Gateway           *netip.Addr
	DHCPv6LinkAddress *netip.Addr
	NumReserved       int32
}

type seedNewSegment struct {
	ID                 string
	Name               string
	SubdomainID        *string
	VpcID              *string
	MTU                int32
	Prefixes           []seedNewPrefix
	VlanID             *int16
	Vni                *int32
	SegmentType        string // network_segment_type_t label
	CanStretch         *bool
	AllocationStrategy string
	InferSlaac         bool
}

func seedIsIPv4Net(p netip.Prefix) bool { return p.Addr().Is4() }

// seedValidateDefinition is `NetworkDefinition::validate`; the text is
// ConfigValidationError::InvalidValue's Display.
func seedValidateDefinition(name string, def NetworkDefinition) error {
	if def.MTU < seedMTUMin || def.MTU > seedMTUMax {
		return invalidArg("invalid value: network \"%s\": mtu %d is out of range (%d-%d)", name, def.MTU, seedMTUMin, seedMTUMax)
	}
	if seedIsIPv4Net(def.Prefix) && def.Gateway == nil {
		return invalidArg("invalid value: network \"%s\": gateway is required for an IPv4 prefix", name)
	}
	if def.ReserveFirst < 0 {
		return invalidArg("invalid value: network \"%s\": reserve_first must be non-negative, got %d", name, def.ReserveFirst)
	}
	return nil
}

// seedBuildFrom is `NewNetworkSegment::build_from`
// (crates/api-model/src/network_segment/mod.rs:431).
func seedBuildFrom(name, domainID string, def NetworkDefinition) (seedNewSegment, error) {
	if err := seedValidateDefinition(name, def); err != nil {
		return seedNewSegment{}, err
	}
	if def.PrefixV6 != nil && seedIsIPv4Net(*def.PrefixV6) {
		return seedNewSegment{}, invalidArg("NetworkDefinition.prefix_v6 must be an IPv6 prefix.")
	}
	if def.DHCPv6LinkAddress != nil && def.DHCPv6LinkAddress.Is4() {
		return seedNewSegment{}, invalidArg("NetworkDefinition.dhcpv6_link_address must be an IPv6 address.")
	}
	if def.PrefixV6 != nil && !seedIsIPv4Net(def.Prefix) == !seedIsIPv4Net(*def.PrefixV6) {
		return seedNewSegment{}, invalidArg("NetworkDefinition cannot contain more than one prefix from the same address family.")
	}
	if seedIsIPv4Net(def.Prefix) && def.PrefixV6 == nil && def.DHCPv6LinkAddress != nil {
		return seedNewSegment{}, invalidArg("NetworkDefinition.dhcpv6_link_address requires an IPv6 prefix.")
	}

	first := seedNewPrefix{Prefix: def.Prefix, NumReserved: def.ReserveFirst}
	if seedIsIPv4Net(def.Prefix) {
		first.Gateway = def.Gateway
	} else {
		first.DHCPv6LinkAddress = def.DHCPv6LinkAddress
	}
	prefixes := []seedNewPrefix{first}
	if def.PrefixV6 != nil {
		prefixes = append(prefixes, seedNewPrefix{
			Prefix:            *def.PrefixV6,
			DHCPv6LinkAddress: def.DHCPv6LinkAddress,
			NumReserved:       def.ReserveFirst,
		})
	}
	segmentType, _ := seedSegmentType(def.Type)
	strategy, _ := seedAllocationStrategy(def.AllocationStrategy)
	return seedNewSegment{
		ID:                 newUUID(),
		Name:               name,
		SubdomainID:        &domainID,
		MTU:                def.MTU,
		Prefixes:           prefixes,
		SegmentType:        segmentType,
		AllocationStrategy: strategy,
		InferSlaac:         def.InferSlaacEui64Addresses,
	}, nil
}

// --- create_initial_domain ---------------------------------------------------

// CreateInitialDomain is db_init::create_initial_domain
// (crates/api-core/src/db_init.rs:60): it creates the configured domain when
// no live domain exists, and reports whether this call inserted it.
func (s *Server) CreateInitialDomain(ctx context.Context, name string) (bool, error) {
	created := false
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, internalf("Database error: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	domains, err := seedFindLiveDomains(ctx, tx)
	if err != nil {
		return false, err
	}
	if len(domains) != 0 {
		// Core returns without committing; the transaction rolls back on drop.
		found := false
		names := make([]string, 0, len(domains))
		for _, d := range domains {
			names = append(names, d.Name)
			found = found || d.Name == name
		}
		if !found {
			slog.Warn("Initial domain name in config file does not match existing database domains",
				"domain_name", name, "domains", names)
		}
		return false, nil
	}
	if created, err = seedPersistFirstDomain(ctx, tx, name); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, internalf("Failed to commit transaction: %v", err)
	}
	return created, nil
}

// --- create_initial_networks -------------------------------------------------

// seedSelectInitialNetworkDomain is `select_initial_network_domain`
// (db_init.rs:97). ok is false for NoForwardDomain and Ambiguous; ambiguous
// then holds the sorted forward domain names.
func seedSelectInitialNetworkDomain(domains []seedDomainRow, configured *string) (id string, ok bool, ambiguous []string) {
	var forward []seedDomainRow
	for _, d := range domains {
		name := strings.TrimRight(d.Name, ".")
		if name == "in-addr.arpa" || name == "ip6.arpa" {
			continue
		}
		if _, reverse := seedNormalizeReverseZoneName(name); reverse {
			continue
		}
		forward = append(forward, d)
	}
	if configured != nil {
		var match []seedDomainRow
		for _, d := range forward {
			if d.Name == *configured {
				match = append(match, d)
			}
		}
		if len(match) == 1 {
			return match[0].ID, true, nil
		}
	}
	switch len(forward) {
	case 0:
		return "", false, nil
	case 1:
		return forward[0].ID, true, nil
	}
	for _, d := range forward {
		ambiguous = append(ambiguous, d.Name)
	}
	sort.Strings(ambiguous)
	return "", false, ambiguous
}

// CreateInitialNetworks is db_init::create_initial_networks
// (crates/api-core/src/db_init.rs:134) on its whole-batch path
// `create_initial_network_batch`. It returns Core's bool: whether a forward
// domain allowed seeding to run.
//
// Core's caller (setup.rs) skips the call when no network is configured; this
// function, like the Rust one, does not make that check itself.
//
// Not ported, answered with Unimplemented: an admin FNN batch that creates
// an Admin segment while another awaits deletion, definitions naming a VPC
// that still need creating, the externally prepared path
// (`create_initial_network_individually`), and retained-state validation
// beyond the no-duplicate, overlap-disabled case.
func (s *Server) CreateInitialNetworks(ctx context.Context, cfg InitialNetworkConfig) (bool, error) {
	if err := seedCheckDefinitions(cfg.Networks); err != nil {
		return false, err
	}
	domains, err := seedFindLiveDomains(ctx, s.db)
	if err != nil {
		return false, err
	}
	domainID, ok, ambiguous := seedSelectInitialNetworkDomain(domains, cfg.InitialDomainName)
	if !ok {
		if ambiguous == nil {
			slog.Warn("No forward domain configured, skipping initial network creation")
		} else {
			slog.Warn("Multiple forward domains, skipping initial network creation",
				"forward_domains", ambiguous, "configured_domain_name", cfg.InitialDomainName)
		}
		return false, nil
	}
	for _, name := range seedSortedKeys(cfg.Networks) {
		segmentType, _ := seedSegmentType(cfg.Networks[name].Type)
		if seedRequiresExternalPreparation(s, segmentType) {
			return false, seedUnimplemented("externally prepared initial networks (db_init::create_initial_network_individually)")
		}
	}
	if err := s.seedCreateInitialNetworkBatch(ctx, cfg, domainID); err != nil {
		return false, err
	}
	return true, nil
}

// seedCreateInitialNetworkBatch is `create_initial_network_batch`
// (db_init.rs:219). With admin FNN enabled the segments are created without
// a VPC; CreateConfiguredAdminVpc attaches the Admin ones afterwards.
func (s *Server) seedCreateInitialNetworkBatch(ctx context.Context, cfg InitialNetworkConfig, domainID string) error {
	var created []string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		created = nil
		if err := seedLockChecks(ctx, tx); err != nil {
			return err
		}
		toCreate, err := seedReconcileNetworkDefs(ctx, tx, cfg.Networks)
		if err != nil {
			return err
		}
		// Keep assignment order repeatable when the configuration map is rebuilt.
		sort.Strings(toCreate)
		// The batch holds the routing lock throughout. Check for a retiring
		// attachment once before doing per-segment VPC selection.
		if cfg.AdminFnnEnabled {
			adminToCreate := false
			for _, name := range toCreate {
				segmentType, _ := seedSegmentType(cfg.Networks[name].Type)
				adminToCreate = adminToCreate || segmentType == seedSegmentAdmin
			}
			if adminToCreate {
				draining, err := admvpcHasDrainingAdminSegment(ctx, tx)
				if err != nil {
					return err
				}
				if draining {
					return seedUnimplemented("admin FNN seeding of an Admin segment while another Admin segment awaits deletion (db_init: configured_admin_vpc, waits_for_admin_replacement, select_initial_admin_target)")
				}
			}
		}
		for _, name := range toCreate {
			def := cfg.Networks[name]
			ns, err := seedBuildFrom(name, domainID, def)
			if err != nil {
				return err
			}
			// configure_segment_vpc (db_init.rs:1148).
			ns.CanStretch = seedPtr(true)
			if def.VpcName != nil {
				return seedUnimplemented("VPC-attached initial networks (vpc_name: db_init::find_configured_vpc)")
			}
			ns.VpcID = nil
			// SegmentAllocations::entity_transaction: every type but Underlay
			// takes a VLAN and a VNI in this transaction.
			overlay := ns.SegmentType != seedSegmentUnderlay
			// persist_initial_network (db_init.rs:283).
			slog.Info("Creating network segment from config", "network_segment_name", name, "network_segment_id", ns.ID)
			if _, err := s.seedSaveInitialSegment(ctx, tx, ns, overlay); err != nil {
				return err
			}
			if err := seedInsertNetworkDef(ctx, tx, name, ns.ID, def); err != nil {
				return err
			}
			created = append(created, name)
		}
		if err := s.seedRepairInitialNetworkDNS(ctx, tx, cfg.Networks, domainID); err != nil {
			return err
		}
		return seedValidateRetainedState(ctx, tx, cfg)
	})
	if err != nil {
		return err
	}
	for _, name := range created {
		slog.Info("Created network segment", "network_segment_name", name)
	}
	return nil
}

// seedLockChecks is db::tenant_prefix_overlap::lock_checks.
func seedLockChecks(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tenant_prefix_overlap:checks', 0))`)
	if err != nil {
		return dbErr(err)
	}
	return nil
}

// seedReconcileNetworkDefs is db::network_segment::reconcile_network_defs
// (crates/api-db/src/network_segment.rs:687). It returns the names that have
// neither a segment nor a snapshot. Rust walks its HashMap in unspecified
// order; this port walks the names sorted.
func seedReconcileNetworkDefs(ctx context.Context, tx *sql.Tx, declared map[string]NetworkDefinition) ([]string, error) {
	names := seedSortedKeys(declared)
	rows, err := tx.QueryContext(ctx, `SELECT nd.name, nd.definition FROM network_def nd
        JOIN network_segments ns ON ns.id = nd.segment_id
        WHERE nd.name = ANY($1) AND ns.deleted IS NULL
        ORDER BY ns.id FOR KEY SHARE OF ns`, names)
	if err != nil {
		return nil, dbErr(err)
	}
	stored := map[string]seedNetworkDefJSON{}
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		def, err := seedDecodeStoredDef(raw)
		if err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		stored[name] = def
	}
	if err := seedCloseRows(rows); err != nil {
		return nil, err
	}

	var toCreate []string
	for _, name := range names {
		if saved, ok := stored[name]; ok {
			seedDiagnoseDrift(name, saved, declared[name])
			continue
		}
		missing, err := seedReconcileNetworkDef(ctx, tx, name, declared[name])
		if err != nil {
			return nil, err
		}
		if missing {
			toCreate = append(toCreate, name)
		}
	}
	if err := seedDiagnoseDroppedNetworkDefs(ctx, tx, names); err != nil {
		return nil, err
	}
	return toCreate, nil
}

func seedCloseRows(rows *sql.Rows) error {
	err := rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return dbErr(err)
	}
	return nil
}

// seedStoredDefWithSegmentID is `stored_def_with_segment_id`.
func seedStoredDefWithSegmentID(ctx context.Context, tx *sql.Tx, name string) (segmentID string, def seedNetworkDefJSON, found bool, err error) {
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT segment_id, definition FROM network_def WHERE name = $1`, name).Scan(&segmentID, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", def, false, nil
	}
	if err != nil {
		return "", def, false, dbErr(err)
	}
	if def, err = seedDecodeStoredDef(raw); err != nil {
		return "", def, false, dbErr(err)
	}
	return segmentID, def, true, nil
}

// seedReconcileNetworkDef is `reconcile_network_def` with
// `find_reconciliation_candidates` and `reconcile_network_def_with_candidates`.
// It reports whether the configured segment needs creation.
func seedReconcileNetworkDef(ctx context.Context, tx *sql.Tx, name string, def NetworkDefinition) (bool, error) {
	var (
		live     []string
		draining bool
	)
	err := tx.QueryRowContext(ctx, `SELECT ARRAY(SELECT id FROM network_segments WHERE name = $1
            AND deleted IS NULL ORDER BY id LIMIT 2 FOR KEY SHARE),
        EXISTS(SELECT 1 FROM network_segments WHERE name = $1 AND deleted IS NOT NULL)`, name).
		Scan(pgTypes.SQLScanner(&live), &draining)
	if err != nil {
		return false, dbErr(err)
	}

	_, stored, found, err := seedStoredDefWithSegmentID(ctx, tx, name)
	if err != nil {
		return false, err
	}
	if found {
		seedDiagnoseDrift(name, stored, def)
		return false, nil
	}
	if draining {
		slog.Warn("Configured network is still draining; deferring creation until a later startup", "network_name", name)
		return false, nil
	}
	switch len(live) {
	case 0:
		return true, nil
	case 1:
		return false, seedReconcileNetworkDefForSegment(ctx, tx, name, live[0], def)
	}
	slog.Warn("Backfill skipped: multiple network_segments share this name; operator must reconcile by hand",
		"network_name", name, "matching_network_segment_count", len(live))
	return false, nil
}

// seedReconcileNetworkDefForSegment is `reconcile_network_def_for_segment`.
func seedReconcileNetworkDefForSegment(ctx context.Context, tx *sql.Tx, name, segmentID string, def NetworkDefinition) error {
	storedID, stored, found, err := seedStoredDefWithSegmentID(ctx, tx, name)
	if err != nil {
		return err
	}
	switch {
	case found && storedID != segmentID:
		return failedPrecondition("configured network `%s` snapshot still belongs to another segment", name)
	case found:
		seedDiagnoseDrift(name, stored, def)
	default:
		if err := seedInsertNetworkDef(ctx, tx, name, segmentID, def); err != nil {
			return err
		}
		slog.Info("Backfilled NetworkDefinition snapshot for pre-existing network segment", "network_name", name)
	}
	return nil
}

// seedDiagnoseDroppedNetworkDefs is `diagnose_dropped_network_defs`.
func seedDiagnoseDroppedNetworkDefs(ctx context.Context, tx *sql.Tx, names []string) error {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM network_def WHERE NOT (name = ANY($1))`, names)
	if err != nil {
		return dbErr(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return dbErr(err)
		}
		slog.Warn("config definition drifted", "resource_kind", "network_definition", "drift_kind", "dropped", "name", name)
	}
	return seedCloseRows(rows)
}

// seedInsertNetworkDef is `insert_network_def` (network_segment.rs:620).
func seedInsertNetworkDef(ctx context.Context, tx *sql.Tx, name, segmentID string, def NetworkDefinition) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO network_def (name, segment_id, definition, seeded_at) VALUES ($1, $2, $3, NOW())`,
		name, segmentID, seedDefinitionJSON(def))
	if err != nil {
		return dbErr(err)
	}
	return nil
}

// seedRepairInitialNetworkDNS is `repair_initial_network_dns` (db_init.rs:310).
func (s *Server) seedRepairInitialNetworkDNS(ctx context.Context, tx *sql.Tx, networks map[string]NetworkDefinition, domainID string) error {
	anchor, err := s.seedEnsureStaticAssignmentsSegment(ctx, tx, &domainID)
	if err != nil {
		return err
	}
	prefixes, err := seedFindPersistedForNetworkDefinitions(ctx, tx, seedSortedKeys(networks))
	if err != nil {
		return err
	}
	// ensure_segment_and_anchor_zones (db_init.rs:327).
	if !anchor.Deleted {
		prefixes = append(prefixes, anchor.Prefixes...)
	}
	return seedEnsureReverseZones(ctx, tx, prefixes)
}

// seedValidateRetainedState is
// handlers::tenant_prefix_overlap::validate_retained_state_in_transaction
// (startup.rs:60) for a site without tenant prefix overlap: it stops after the
// duplicate-VPC probe finds nothing. Every later step is unported.
func seedValidateRetainedState(ctx context.Context, tx *sql.Tx, cfg InitialNetworkConfig) error {
	// site_prefix::validate_retained_isolation returns early without
	// `site_fabric_null_routes`.
	if cfg.SiteFabricNullRoutes {
		return seedUnimplemented("retained isolation validation with site_fabric_null_routes (handlers::site_prefix::validate_retained_isolation)")
	}
	rows, err := tx.QueryContext(ctx, `WITH prefixes AS NOT MATERIALIZED (
            SELECT vp.vpc_id, vp.prefix,
                COALESCE(sp.authority = 'tenant_managed', false) AS tenant_managed
            FROM network_vpc_prefixes vp
            LEFT JOIN site_prefixes sp ON sp.id = vp.site_prefix_id
            UNION ALL
            SELECT ns.vpc_id, np.prefix, false FROM network_prefixes np
            JOIN network_segments ns ON ns.id = np.segment_id
            WHERE np.vpc_prefix_id IS NULL AND ns.vpc_id IS NOT NULL
        )
        SELECT DISTINCT a.vpc_id FROM prefixes a
        WHERE EXISTS (SELECT 1 FROM prefixes b
            WHERE a.vpc_id <> b.vpc_id AND a.prefix && b.prefix
                AND ($1 OR a.tenant_managed OR b.tenant_managed))
        ORDER BY a.vpc_id`, cfg.TenantPrefixOverlapEnabled)
	if err != nil {
		return dbErr(err)
	}
	duplicates := 0
	for rows.Next() {
		duplicates++
	}
	if err := seedCloseRows(rows); err != nil {
		return err
	}
	if !cfg.TenantPrefixOverlapEnabled && duplicates == 0 {
		return nil
	}
	return seedUnimplemented("retained tenant prefix overlap validation (tenant_prefix_overlap_enabled or VPCs sharing address space: validate_retained_prefixes, receiver imports, validate_retained_host)")
}

// seedConfigVersionInitial is `ConfigVersion::initial()` in its database form
// "V1-T<unix micros>".
func seedConfigVersionInitial() string {
	return fmt.Sprintf("V1-T%d", time.Now().UnixMicro())
}

func seedPtr[T any](v T) *T { return &v }
