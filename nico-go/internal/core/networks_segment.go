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
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Domains, reverse zones and segment persistence for startup seeding: the
// statements of crates/api-db/src/dns/, network_segment.rs, network_prefix.rs
// and state_history.rs that db_init.rs runs, plus
// handlers/network_segment.rs `save_initial_segment`.

func seedArg[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// --- db::dns::domain ---------------------------------------------------------

// seedDomainColumns is `DbDomain::db_table_columns()`.
const seedDomainColumns = `id, name, default_ttl, created, updated, deleted, soa, domain_metadata_id`

type seedDomainRow struct {
	ID   string
	Name string
}

// seedSoaRecord is dns_record::SoaRecord in serde field order.
type seedSoaRecord struct {
	PrimaryNS string `json:"primary_ns"`
	Contact   string `json:"contact"`
	Serial    uint32 `json:"serial"`
	Refresh   int32  `json:"refresh"`
	Retry     int32  `json:"retry"`
	Expire    int32  `json:"expire"`
	Minimum   int32  `json:"minimum"`
	TTL       int32  `json:"ttl"`
}

// seedNewSoaJSON is `Json(Some(SoaSnapshot::new(name)))`: SoaRecord::new with
// the serial set to the current Unix time.
func seedNewSoaJSON(domainName string) string {
	now := time.Now().Unix()
	if now < 0 {
		now = 0
	}
	if now > int64(^uint32(0)) {
		now = int64(^uint32(0))
	}
	b, _ := json.Marshal(seedSoaRecord{
		PrimaryNS: "ns1." + domainName,
		Contact:   "hostmaster." + domainName,
		Serial:    uint32(now),
		Refresh:   3600,
		Retry:     3600,
		Expire:    604800,
		Minimum:   120,
		TTL:       3600,
	})
	return string(b)
}

// seedScanDomain is `FromRow for DbDomain`. Like sqlx it fails on a `soa`
// that is neither null nor a complete SoaRecord, and on a `default_ttl`
// outside ZoneTtl's 30..=86400.
func seedScanDomain(rows *sql.Rows) (seedDomainRow, error) {
	var (
		d                         seedDomainRow
		ttl                       sql.NullInt64
		created, updated, deleted any
		soa                       string
		metadataID                sql.NullInt64
	)
	if err := rows.Scan(&d.ID, &d.Name, &ttl, &created, &updated, &deleted, &soa, &metadataID); err != nil {
		return d, err
	}
	if ttl.Valid && (ttl.Int64 < 30 || ttl.Int64 > 86400) {
		return d, fmt.Errorf("zone TTL %d is outside 30..=86400 seconds", ttl.Int64)
	}
	if strings.TrimSpace(soa) != "null" {
		var rec struct {
			PrimaryNS *string `json:"primary_ns"`
			Contact   *string `json:"contact"`
			Serial    *uint32 `json:"serial"`
			Refresh   *int32  `json:"refresh"`
			Retry     *int32  `json:"retry"`
			Expire    *int32  `json:"expire"`
			Minimum   *int32  `json:"minimum"`
			TTL       *int32  `json:"ttl"`
		}
		if err := json.Unmarshal([]byte(soa), &rec); err != nil {
			return d, fmt.Errorf("domain %s soa: %w", d.Name, err)
		}
		if rec.PrimaryNS == nil || rec.Contact == nil || rec.Serial == nil || rec.Refresh == nil ||
			rec.Retry == nil || rec.Expire == nil || rec.Minimum == nil || rec.TTL == nil {
			return d, fmt.Errorf("domain %s soa: missing field", d.Name)
		}
	}
	return d, nil
}

func seedCollectDomains(rows *sql.Rows, err error) ([]seedDomainRow, error) {
	if err != nil {
		return nil, dbErr(err)
	}
	var out []seedDomainRow
	for rows.Next() {
		d, err := seedScanDomain(rows)
		if err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		out = append(out, d)
	}
	if err := seedCloseRows(rows); err != nil {
		return nil, err
	}
	return out, nil
}

// seedFindLiveDomains is `domain::find_by(ObjectColumnFilter::All)`.
func seedFindLiveDomains(ctx context.Context, q seedQuerier) ([]seedDomainRow, error) {
	return seedCollectDomains(q.QueryContext(ctx, `SELECT `+seedDomainColumns+` FROM domains WHERE true AND deleted IS NULL`))
}

func seedIsASCIIAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// seedValidASCIILabel is hickory-proto 0.26 `Label::from_ascii`.
func seedValidASCIILabel(l []byte) bool {
	if len(l) > 63 {
		return false
	}
	if len(l) == 1 && l[0] == '*' {
		return true
	}
	if len(l) == 0 {
		return false
	}
	for i, c := range l {
		first := i == 0
		switch {
		case c >= 0x80:
			return false
		case seedIsASCIIAlnum(c), c == '_', c == '.':
		case c == '-' && !first:
		case c == '*' && first:
		default:
			return false
		}
	}
	return true
}

// seedValidASCIIDomainName is hickory-proto 0.26 `Name::from_str` for an ASCII
// input: `from_str_relaxed` tries the IDNA parser and then the ASCII one, and
// for ASCII text the ASCII parser accepts everything the IDNA one does.
// unported is true when an octal escape produces a non-ASCII character, which
// only the IDNA parser can judge.
func seedValidASCIIDomainName(s string) (valid, unported bool) {
	if s == "." {
		return true, false
	}
	const (
		stLabel = iota
		stEscape1
		stEscape2
		stEscape3
	)
	var (
		label      []byte
		state      = stLabel
		d1, d2     int
		encodedLen = 1
		nonASCII   bool
	)
	appendLabel := func() bool {
		if !seedValidASCIILabel(label) {
			return false
		}
		if encodedLen+len(label)+1 > 255 {
			return false
		}
		encodedLen += len(label) + 1
		return true
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch state {
		case stLabel:
			switch {
			case ch == '.':
				if !appendLabel() {
					return false, nonASCII
				}
				label = label[:0]
			case ch == '\\':
				state = stEscape1
			case ch < 0x20 || ch == 0x7f || ch == ' ':
				return false, false
			default:
				label = append(label, ch)
			}
		case stEscape1:
			if isDigit(ch) {
				if ch > '7' {
					return false, false
				}
				d1, state = int(ch-'0'), stEscape2
			} else {
				label = append(label, ch)
				state = stLabel
			}
		case stEscape2:
			if !isDigit(ch) || ch > '7' {
				return false, false
			}
			d2, state = int(ch-'0'), stEscape3
		case stEscape3:
			if !isDigit(ch) || ch > '7' {
				return false, false
			}
			val := d1*64 + d2*8 + int(ch-'0')
			if val >= 0x80 {
				return false, true
			}
			label = append(label, byte(val))
			state = stLabel
		}
	}
	if len(label) != 0 && !appendLabel() {
		return false, nonASCII
	}
	return true, false
}

// seedValidateDomainName is `validate_domain_name` (dns/domain.rs:37).
func seedValidateDomainName(name string) error {
	if name != strings.ToLower(name) {
		return invalidArg("domain name must be lowercase")
	}
	if !isASCII(name) {
		return seedUnimplemented("IDNA validation of non-ASCII domain names (hickory Name::from_utf8)")
	}
	valid, unported := seedValidASCIIDomainName(name)
	if unported {
		return seedUnimplemented("IDNA validation of non-ASCII domain names (hickory Name::from_utf8)")
	}
	if !valid {
		return invalidArg("invalid domain name: %s", name)
	}
	return nil
}

// seedCreateDefaultDomainMetadata is `DbMetadata::create_default`.
func seedCreateDefaultDomainMetadata(ctx context.Context, tx *sql.Tx) (int32, error) {
	var id int32
	err := tx.QueryRowContext(ctx, `INSERT INTO domain_metadata (allow_axfr_from) VALUES ($1) RETURNING id`, []string{}).Scan(&id)
	if err != nil {
		return 0, dbErr(err)
	}
	return id, nil
}

// seedPersistFirstDomain is `domain::persist_first` with `NewDomain::new`:
// default SOA, no default TTL, a fresh `domain_metadata` row. It reports
// whether the domain row was inserted.
func seedPersistFirstDomain(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	if err := seedValidateDomainName(name); err != nil {
		return false, err
	}
	metadataID, err := seedCreateDefaultDomainMetadata(ctx, tx)
	if err != nil {
		return false, err
	}
	domains, err := seedCollectDomains(tx.QueryContext(ctx, `
            INSERT INTO domains (name, soa, domain_metadata_id, default_ttl)
            SELECT $1, $2, $3, $4
            WHERE NOT EXISTS (SELECT name FROM domains)
            RETURNING `+seedDomainColumns, name, seedNewSoaJSON(name), metadataID, nil))
	if err != nil {
		return false, err
	}
	return len(domains) != 0, nil
}

// seedPersistDomain is `domain::persist` with `NewDomain::new`.
func seedPersistDomain(ctx context.Context, tx *sql.Tx, name string) error {
	if err := seedValidateDomainName(name); err != nil {
		return err
	}
	metadataID, err := seedCreateDefaultDomainMetadata(ctx, tx)
	if err != nil {
		return err
	}
	domains, err := seedCollectDomains(tx.QueryContext(ctx, `INSERT INTO domains (name, soa, domain_metadata_id, default_ttl)
                 VALUES ($1, $2, $3, $4)
                 RETURNING `+seedDomainColumns, name, seedNewSoaJSON(name), metadataID, nil))
	if err != nil {
		return err
	}
	if len(domains) == 0 {
		return notFound("domain", name)
	}
	return nil
}

// seedLockLiveDomainForReference is `domain::lock_live_for_reference`.
func seedLockLiveDomainForReference(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(
                          hashtextextended('domains:id:' || $1::text, 0)
                      )`, id); err != nil {
		return dbErr(err)
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM domains WHERE id = $1 AND deleted IS NULL)`, id).Scan(&exists)
	if err != nil {
		return dbErr(err)
	}
	if !exists {
		return notFound("domain", id)
	}
	return nil
}

// --- db::dns reverse zones ---------------------------------------------------

// seedNormalizeDomain is `normalize_domain`.
func seedNormalizeDomain(name string) string {
	name = strings.TrimRight(name, ".")
	b := []byte(name)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// seedNormalizeReverseZoneName is `normalize_reverse_zone_name`.
func seedNormalizeReverseZoneName(name string) (string, bool) {
	name = seedNormalizeDomain(name)
	if strings.HasSuffix(name, ".in-addr.arpa") || strings.HasSuffix(name, ".ip6.arpa") {
		return name, true
	}
	return "", false
}

// seedCidrToReverseZone is `cidr_to_reverse_zone` (dns/mod.rs:57).
func seedCidrToReverseZone(prefix netip.Prefix) (string, bool) {
	bits := prefix.Bits()
	network := prefix.Masked().Addr()
	if network.Is4() {
		if bits == 0 || bits%8 != 0 {
			return "", false
		}
		octets := network.As4()
		var parts []string
		for i := bits/8 - 1; i >= 0; i-- {
			parts = append(parts, strconv.Itoa(int(octets[i])))
		}
		return strings.Join(append(parts, "in-addr.arpa"), "."), true
	}
	if bits == 0 || bits%4 != 0 {
		return "", false
	}
	octets := network.As16()
	var parts []string
	for i := bits/4 - 1; i >= 0; i-- {
		b := octets[i/2]
		nibble := b & 0x0f
		if i%2 == 0 {
			nibble = b >> 4
		}
		parts = append(parts, strconv.FormatUint(uint64(nibble), 16))
	}
	return strings.Join(append(parts, "ip6.arpa"), "."), true
}

type seedReverseZone struct {
	Zone   string
	Prefix netip.Prefix
}

// seedReverseZonesForPrefixes is `reverse_zones_for_prefixes`: sorted by zone
// name, one entry per zone.
func seedReverseZonesForPrefixes(prefixes []netip.Prefix) []seedReverseZone {
	var zones []seedReverseZone
	for _, p := range prefixes {
		if zone, ok := seedCidrToReverseZone(p); ok {
			zones = append(zones, seedReverseZone{zone, p})
		}
	}
	sort.SliceStable(zones, func(i, j int) bool { return zones[i].Zone < zones[j].Zone })
	out := zones[:0]
	for _, z := range zones {
		if len(out) == 0 || out[len(out)-1].Zone != z.Zone {
			out = append(out, z)
		}
	}
	return out
}

// seedEnsureReverseZones is `db::dns::ensure_reverse_zones` (dns/mod.rs:100).
func seedEnsureReverseZones(ctx context.Context, tx *sql.Tx, prefixes []netip.Prefix) error {
	zones := seedReverseZonesForPrefixes(prefixes)
	// lock_normalized_reverse_zone_names: sorted, deduplicated.
	for _, z := range zones {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('dns:reverse-zone:' || $1, 0))`, z.Zone); err != nil {
			return dbErr(err)
		}
	}
	for _, z := range zones {
		if err := seedEnsureReverseZoneLocked(ctx, tx, z); err != nil {
			return err
		}
	}
	return nil
}

// seedEnsureReverseZoneLocked is `ensure_reverse_zone_locked`.
func seedEnsureReverseZoneLocked(ctx context.Context, tx *sql.Tx, z seedReverseZone) error {
	var live bool
	// Core binds an inet parameter, so the cast to cidr drops any host bits.
	err := tx.QueryRowContext(ctx, `
        SELECT EXISTS (
            SELECT 1
            FROM network_prefixes np
            JOIN network_segments ns ON ns.id = np.segment_id
            WHERE np.prefix = $1::cidr
              AND ns.deleted IS NULL
        )
    `, z.Prefix.Masked()).Scan(&live)
	if err != nil {
		return dbErr(err)
	}
	if !live {
		return nil
	}
	// find_reverse_zone_by_normalized_name
	domains, err := seedCollectDomains(tx.QueryContext(ctx, `SELECT `+seedDomainColumns+`
                 FROM domains
                 WHERE lower(rtrim(name, '.')) = $1
                   AND deleted IS NULL
                   AND (
                       lower(rtrim(name, '.')) LIKE '%.in-addr.arpa'
                       OR lower(rtrim(name, '.')) LIKE '%.ip6.arpa'
                   )`, seedNormalizeDomain(z.Zone)))
	if err != nil {
		return err
	}
	switch len(domains) {
	case 0:
		slog.Info("creating reverse-DNS zone for network prefix", "zone", z.Zone, "prefix", z.Prefix)
		return seedPersistDomain(ctx, tx, z.Zone)
	case 1:
		return nil
	}
	return internalf("multiple live domains represent reverse zone %s", z.Zone)
}

// --- db::network_segment / network_prefix ------------------------------------

// seedSegmentSnapshotQuery is `network_segment_snapshot_query!()`.
const seedSegmentSnapshotQuery = `
     SELECT
        ns.id, ns.name, ns.subdomain_id, ns.vpc_id, ns.mtu, ns.version,
        ns.controller_state, ns.controller_state_version, ns.controller_state_outcome,
        ns.vlan_id, ns.vni_id, ns.network_segment_type, ns.can_stretch,
        ns.allocation_strategy, ns.infer_slaac_eui64_addresses,
        ns.created, ns.updated, ns.deleted,
        COALESCE(prefixes_agg.json, '[]'::json) AS prefixes
     FROM network_segments ns
     LEFT JOIN LATERAL (
        SELECT np.segment_id,
            json_agg(np.*) AS json
        FROM network_prefixes np
        WHERE np.segment_id = ns.id
        GROUP BY np.segment_id
     ) AS prefixes_agg ON true
`

// seedNetworkPrefixColumns is `NetworkPrefix::db_table_columns()`.
const seedNetworkPrefixColumns = `id, segment_id, prefix, gateway, dhcpv6_link_address, num_reserved, vpc_prefix_id, vpc_prefix, svi_ip`

// seedSegmentSnapshot is the part of model NetworkSegment that seeding reads.
type seedSegmentSnapshot struct {
	ID       string
	Deleted  bool // is_marked_as_deleted
	Prefixes []netip.Prefix
}

// seedFirstSegment runs a snapshot query and decodes its first row, as
// sqlx `fetch_one` / `fetch_all().pop()` do for a single match.
func seedFirstSegment(ctx context.Context, tx *sql.Tx, query string, arg any) (*seedSegmentSnapshot, error) {
	rows, err := tx.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		return nil, rows.Close()
	}
	var (
		seg      seedSegmentSnapshot
		deleted  sql.NullTime
		prefixes string
		skip     [16]any
	)
	dest := []any{&seg.ID}
	for i := range skip {
		dest = append(dest, &skip[i])
	}
	dest = append(dest, &deleted, &prefixes)
	if err := rows.Scan(dest...); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	seg.Deleted = deleted.Valid
	var agg []*struct {
		Prefix string `json:"prefix"`
	}
	if err := json.Unmarshal([]byte(prefixes), &agg); err != nil {
		return nil, err
	}
	for _, p := range agg {
		if p == nil {
			continue
		}
		prefix, err := seedParseIPNetwork(p.Prefix)
		if err != nil {
			return nil, err
		}
		seg.Prefixes = append(seg.Prefixes, prefix)
	}
	return &seg, nil
}

// seedValidateGateway is handlers/network_segment.rs `validate_gateway`.
func seedValidateGateway(prefix netip.Prefix, gateway netip.Addr) error {
	if !seedIsIPv4Net(prefix) {
		return invalidArg("gateway is not accepted for an IPv6 prefix")
	}
	if prefix.Bits() == 32 || !prefix.Masked().Contains(gateway) {
		return invalidArg("an IPv4 prefix requires an IPv4 gateway within the prefix")
	}
	return nil
}

const seedPrefixOverlapMessage = "prefix overlaps with an existing one"

// seedIneligibleOverlap is handlers/tenant_prefix_overlap.rs INELIGIBLE_OVERLAP.
const seedIneligibleOverlap = "the requested prefix overlaps address space that is not eligible for reuse"

// seedValidateSegmentPersistence is `validate_segment_persistence`
// (handlers/network_segment.rs:895).
func seedValidateSegmentPersistence(ctx context.Context, tx *sql.Tx, ns seedNewSegment) error {
	if ns.SubdomainID != nil {
		if err := seedLockLiveDomainForReference(ctx, tx, *ns.SubdomainID); err != nil {
			return err
		}
	}
	for _, p := range ns.Prefixes {
		if p.Gateway != nil {
			if err := seedValidateGateway(p.Prefix, *p.Gateway); err != nil {
				return err
			}
		}
		// db::network_prefix::containing_prefix
		n, err := seedCountRows(tx.QueryContext(ctx, `SELECT `+seedNetworkPrefixColumns+`
        FROM network_prefixes
        WHERE prefix && $1::inet
        ORDER BY segment_id, prefix`, p.Prefix.String()))
		if err != nil {
			return err
		}
		if n != 0 {
			return invalidArg(seedPrefixOverlapMessage)
		}
	}
	// reject_vpc_prefix_overlaps with no VPC: only scoped VPC prefixes conflict.
	for _, p := range ns.Prefixes {
		// db::vpc_prefix::probe
		rows, err := tx.QueryContext(ctx, `SELECT id, site_prefix_id, prefix, name, vpc_id, last_used_prefix,
            labels, description, controller_state, controller_state_outcome,
            controller_state_version, deleted, overlap_vpc_id
        FROM network_vpc_prefixes WHERE prefix && $1`, p.Prefix)
		if err != nil {
			return dbErr(err)
		}
		scoped := false
		for rows.Next() {
			var (
				skip    [12]any
				overlap sql.NullString
			)
			dest := make([]any, 0, 13)
			for i := range skip {
				dest = append(dest, &skip[i])
			}
			if err := rows.Scan(append(dest, &overlap)...); err != nil {
				rows.Close()
				return dbErr(err)
			}
			scoped = scoped || overlap.Valid
		}
		if err := seedCloseRows(rows); err != nil {
			return err
		}
		if scoped {
			return invalidArg(seedIneligibleOverlap)
		}
	}
	return nil
}

func seedCountRows(rows *sql.Rows, err error) (int, error) {
	if err != nil {
		return 0, dbErr(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	return n, seedCloseRows(rows)
}

// seedIsOverlapConstraint is `network_prefix::is_overlap_constraint` on a
// Postgres error.
func seedIsOverlapConstraint(err error) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return false
	}
	switch pg.ConstraintName {
	case "network_prefixes_prefix_excl", "network_prefixes_global_prefix_excl", "network_prefixes_scoped_prefix_excl":
		return true
	}
	return false
}

// seedPersistSegment is `db::network_segment::persist` (network_segment.rs:122)
// with `network_prefix::create_for` and `state_history::persist`. It returns
// the raw SQL error so the caller can match the overlap constraints.
func seedPersistSegment(ctx context.Context, tx *sql.Tx, ns seedNewSegment, stateJSON string) (*seedSegmentSnapshot, error) {
	version := seedConfigVersionInitial()
	var segmentID string
	err := tx.QueryRowContext(ctx, `INSERT INTO network_segments (
                id,
                name,
                subdomain_id,
                vpc_id,
                mtu,
                version,
                controller_state_version,
                controller_state,
                vlan_id,
                vni_id,
                network_segment_type,
                can_stretch,
                allocation_strategy,
                infer_slaac_eui64_addresses)
            VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
            RETURNING id`,
		ns.ID, ns.Name, seedArg(ns.SubdomainID), seedArg(ns.VpcID), ns.MTU, version, version, stateJSON,
		seedArg(ns.VlanID), seedArg(ns.Vni), ns.SegmentType, seedArg(ns.CanStretch), ns.AllocationStrategy, ns.InferSlaac,
	).Scan(&segmentID)
	if err != nil {
		return nil, err
	}

	// network_prefix::create_for: sqlx's nested transaction is a savepoint.
	if _, err := tx.ExecContext(ctx, `SAVEPOINT _sqlx_savepoint_1`); err != nil {
		return nil, err
	}
	for _, p := range ns.Prefixes {
		// Core binds the prefix as inet; the cast to cidr drops host bits.
		n, err := seedCountRawRows(tx.QueryContext(ctx, `
        INSERT INTO network_prefixes
            (segment_id, prefix, gateway, dhcpv6_link_address, num_reserved,
             vpc_prefix_id, vpc_prefix, overlap_vpc_id)
        SELECT ns.id, $2::cidr, $3::inet, $4::inet, $5::integer, vp.id, vp.prefix,
            CASE WHEN ns.network_segment_type = 'tenant'
                       AND ns.can_stretch = false AND ns.vpc_id = vp.vpc_id
                 THEN vp.overlap_vpc_id ELSE NULL END
        FROM network_segments ns
        LEFT JOIN network_vpc_prefixes vp ON vp.id = $6
        WHERE ns.id = $1 AND ($6::uuid IS NULL OR vp.id IS NOT NULL)
        RETURNING `+seedNetworkPrefixColumns+`
    `, segmentID, p.Prefix.Masked(), ipArg(p.Gateway), ipArg(p.DHCPv6LinkAddress), p.NumReserved, nil))
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, sql.ErrNoRows // sqlx fetch_one: RowNotFound
		}
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT _sqlx_savepoint_1`); err != nil {
		return nil, err
	}

	// state_history::persist
	n, err := seedCountRawRows(tx.QueryContext(ctx, `INSERT INTO network_segment_state_history (object_id, state, state_version) VALUES ($1, $2, $3)
        RETURNING state::TEXT, state_version, timestamp`, segmentID, stateJSON, version))
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, sql.ErrNoRows
	}

	seg, err := seedFirstSegment(ctx, tx, seedSegmentSnapshotQuery+` WHERE id=$1`, segmentID)
	if err != nil {
		return nil, err
	}
	if seg == nil {
		return nil, sql.ErrNoRows // "finding just-created network segment"
	}
	return seg, nil
}

func seedCountRawRows(rows *sql.Rows, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	n := 0
	for rows.Next() {
		n++
	}
	err = rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// seedSaveInitialSegment is handlers/network_segment.rs `save_initial_segment`
// (:789) and `save_validated_segment` with set_to_ready and no SVI allocation.
// overlay is SegmentAllocations' overlay half: the segment takes a VLAN and a
// VNI from the `vlan-id` and `vni` pools in this transaction.
func (s *Server) seedSaveInitialSegment(ctx context.Context, tx *sql.Tx, ns seedNewSegment, overlay bool) (*seedSegmentSnapshot, error) {
	if err := seedValidateSegmentPersistence(ctx, tx, ns); err != nil {
		return nil, err
	}
	switch {
	case ns.SegmentType == seedSegmentUnderlay && !overlay:
	case ns.SegmentType != seedSegmentUnderlay && overlay:
		vlan, err := s.seedAllocateSegmentValue(ctx, tx, ns.Name, seedPoolVlanID, seedVlanAllocationSlot, 16)
		if err != nil {
			return nil, err
		}
		ns.VlanID = seedPtr(int16(vlan))
		vni, err := s.seedAllocateSegmentValue(ctx, tx, ns.Name, seedPoolVni, seedVniAllocationSlot, 32)
		if err != nil {
			return nil, err
		}
		ns.Vni = seedPtr(int32(vni))
	default:
		return nil, internalf("network segment allocations do not match the segment being saved")
	}
	// NetworkSegmentControllerState::Ready
	seg, err := seedPersistSegment(ctx, tx, ns, `{"state":"ready"}`)
	if err != nil {
		if seedIsOverlapConstraint(err) {
			return nil, invalidArg(seedPrefixOverlapMessage)
		}
		return nil, dbErr(err)
	}
	return seg, nil
}

// seedEnsureStaticAssignmentsSegment is `ensure_static_assignments_segment`
// (db_init.rs:1270).
func (s *Server) seedEnsureStaticAssignmentsSegment(ctx context.Context, tx *sql.Tx, subdomainID *string) (*seedSegmentSnapshot, error) {
	// db::network_segment::find_by_name
	seg, err := seedFirstSegment(ctx, tx, seedSegmentSnapshotQuery+` WHERE name = $1`, seedStaticAssignmentsName)
	if err != nil {
		return nil, dbErr(err)
	}
	if seg != nil {
		return seg, nil
	}
	ns := seedNewSegment{
		ID:          newUUID(),
		Name:        seedStaticAssignmentsName,
		SubdomainID: subdomainID,
		MTU:         1500,
		Prefixes: []seedNewPrefix{
			{Prefix: netip.MustParsePrefix(seedStaticAssignmentsV4), NumReserved: 1},
			{Prefix: netip.MustParsePrefix(seedStaticAssignmentsV6), NumReserved: 1},
		},
		SegmentType:        seedSegmentUnderlay,
		CanStretch:         seedPtr(false),
		AllocationStrategy: "reserved",
	}
	seg, err = s.seedSaveInitialSegment(ctx, tx, ns, false)
	if err != nil {
		return nil, err
	}
	slog.Info("Saving internal segment for static assignments", "network_segment_name", seedStaticAssignmentsName)
	return seg, nil
}

// seedFindPersistedForNetworkDefinitions is
// `network_prefix::find_persisted_for_network_definitions`.
func seedFindPersistedForNetworkDefinitions(ctx context.Context, tx *sql.Tx, names []string) ([]netip.Prefix, error) {
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT np.prefix
                 FROM network_prefixes np
                 INNER JOIN network_def nd ON nd.segment_id = np.segment_id
                 INNER JOIN network_segments ns ON ns.id = nd.segment_id
                 WHERE nd.name = ANY($1)
                   AND ns.deleted IS NULL`, names)
	if err != nil {
		return nil, dbErr(err)
	}
	var out []netip.Prefix
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		p, err := seedParseIPNetwork(raw)
		if err != nil {
			rows.Close()
			return nil, dbErr(err)
		}
		out = append(out, p)
	}
	return out, seedCloseRows(rows)
}
