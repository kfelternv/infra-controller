package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
)

// The seeding tests run against Core's migrated schema. Tests on the shared
// database use the shared domain, `seedtest-` network names and prefixes in
// 10.90.0.0/16. Paths that need an empty `domains` table or a tiny pool run on
// a second database of their own.

const seedTestDomain = "nico-go-test.example"

func seedTestPrefix(s string) netip.Prefix { return netip.MustParsePrefix(s) }
func seedTestAddr(s string) *netip.Addr    { a := netip.MustParseAddr(s); return &a }

func seedTestPools() map[string]SeedResourcePoolDef {
	return map[string]SeedResourcePoolDef{
		"vlan-id": {Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "100", End: "200"}}},
		"vni":     {Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "20100", End: "20200"}}},
	}
}

// seedTestIsolatedServer returns a Server on a freshly migrated database that
// no other test uses.
func seedTestIsolatedServer(t *testing.T) *Server {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_core_seed_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	return New(pool, DefaultConfig())
}

// seedTestSharedDomain makes sure the shared forward domain exists and returns
// its id. Another test may have created it, or another forward domain, first.
func seedTestSharedDomain(t *testing.T, s *Server) string {
	t.Helper()
	ctx := context.Background()
	created, err := s.CreateInitialDomain(ctx, seedTestDomain)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM domains WHERE name = $1 AND deleted IS NULL`, seedTestDomain).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if created {
			t.Fatal("CreateInitialDomain reported a created domain that is not there")
		}
		err = s.db.QueryRowContext(ctx, `INSERT INTO domains (name, soa) VALUES ($1, $2) RETURNING id`,
			seedTestDomain, seedNewSoaJSON(seedTestDomain)).Scan(&id)
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func seedTestCount(t *testing.T, s *Server, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// seedTestTableCounts counts every table seeding writes.
func seedTestTableCounts(t *testing.T, s *Server) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{
		"network_segments", "network_prefixes", "network_def", "network_segment_state_history",
		"domains", "domain_metadata", "resource_pool", "resource_pool_allocations",
		"resource_pool_binding", "resource_pool_def",
	} {
		out[table] = seedTestCount(t, s, "SELECT count(*) FROM "+table)
	}
	out["resource_pool allocated"] = seedTestCount(t, s, `SELECT count(*) FROM resource_pool WHERE state->>'state' = 'allocated'`)
	return out
}

func seedTestSameCounts(t *testing.T, what string, before, after map[string]int) {
	t.Helper()
	for k, v := range before {
		if after[k] != v {
			t.Errorf("%s: %s went from %d to %d rows", what, k, v, after[k])
		}
	}
}

type seedTestSegment struct {
	ID, Name, Type, Strategy, State, Version, StateVersion string
	Subdomain, VpcID                                       sql.NullString
	MTU                                                    int
	Vlan, Vni                                              sql.NullInt64
	CanStretch                                             sql.NullBool
	Infer, Deleted                                         bool
}

func seedTestLoadSegment(t *testing.T, s *Server, name string) seedTestSegment {
	t.Helper()
	var g seedTestSegment
	err := s.db.QueryRowContext(context.Background(), `SELECT id, name, network_segment_type, allocation_strategy,
            controller_state, version, controller_state_version, subdomain_id, vpc_id, mtu, vlan_id, vni_id,
            can_stretch, infer_slaac_eui64_addresses, deleted IS NOT NULL
        FROM network_segments WHERE name = $1`, name).
		Scan(&g.ID, &g.Name, &g.Type, &g.Strategy, &g.State, &g.Version, &g.StateVersion, &g.Subdomain, &g.VpcID,
			&g.MTU, &g.Vlan, &g.Vni, &g.CanStretch, &g.Infer, &g.Deleted)
	if err != nil {
		t.Fatalf("segment %s: %v", name, err)
	}
	return g
}

var seedTestVersionRE = regexp.MustCompile(`^V1-T[0-9]{16}$`)

func (g seedTestSegment) check(t *testing.T, typ, strategy string, mtu int, subdomain string, canStretch bool) {
	t.Helper()
	var state map[string]any
	if err := json.Unmarshal([]byte(g.State), &state); err != nil || len(state) != 1 || state["state"] != "ready" {
		t.Errorf("%s: controller_state = %s, want {\"state\":\"ready\"}", g.Name, g.State)
	}
	if g.Type != typ || g.Strategy != strategy || g.MTU != mtu {
		t.Errorf("%s: type/strategy/mtu = %s/%s/%d, want %s/%s/%d", g.Name, g.Type, g.Strategy, g.MTU, typ, strategy, mtu)
	}
	if subdomain != "" && g.Subdomain.String != subdomain {
		t.Errorf("%s: subdomain_id = %v, want %s", g.Name, g.Subdomain, subdomain)
	}
	if !g.CanStretch.Valid || g.CanStretch.Bool != canStretch {
		t.Errorf("%s: can_stretch = %v, want %v", g.Name, g.CanStretch, canStretch)
	}
	if g.VpcID.Valid || g.Infer || g.Deleted {
		t.Errorf("%s: vpc_id/infer/deleted = %v/%v/%v, want NULL/false/false", g.Name, g.VpcID, g.Infer, g.Deleted)
	}
	if !seedTestVersionRE.MatchString(g.Version) || g.StateVersion != g.Version {
		t.Errorf("%s: version = %q, controller_state_version = %q", g.Name, g.Version, g.StateVersion)
	}
}

type seedTestPrefixRow struct {
	Prefix               string
	Gateway, Link        sql.NullString
	Reserved             int
	VpcPrefixID, Overlap sql.NullString
}

func seedTestLoadPrefixes(t *testing.T, s *Server, segmentID string) []seedTestPrefixRow {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT prefix::text, host(gateway), host(dhcpv6_link_address),
            num_reserved, vpc_prefix_id, overlap_vpc_id
        FROM network_prefixes WHERE segment_id = $1 ORDER BY family(prefix), prefix`, segmentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []seedTestPrefixRow
	for rows.Next() {
		var p seedTestPrefixRow
		if err := rows.Scan(&p.Prefix, &p.Gateway, &p.Link, &p.Reserved, &p.VpcPrefixID, &p.Overlap); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func seedTestHistory(t *testing.T, s *Server, g seedTestSegment) {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT state::text, state_version FROM network_segment_state_history WHERE object_id = $1`, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var raw, version string
		if err := rows.Scan(&raw, &version); err != nil {
			t.Fatal(err)
		}
		var state map[string]any
		if err := json.Unmarshal([]byte(raw), &state); err != nil || len(state) != 1 || state["state"] != "ready" || version != g.Version {
			t.Errorf("%s: history row %s %s, want ready at %s", g.Name, raw, version, g.Version)
		}
		n++
	}
	if n != 1 {
		t.Errorf("%s: %d state history rows, want 1", g.Name, n)
	}
}

func seedTestReverseZone(t *testing.T, s *Server, zone string) {
	t.Helper()
	var (
		soa      string
		metadata sql.NullInt64
		ttl      sql.NullInt64
	)
	err := s.db.QueryRowContext(context.Background(),
		`SELECT soa::text, domain_metadata_id, default_ttl FROM domains WHERE name = $1 AND deleted IS NULL`, zone).
		Scan(&soa, &metadata, &ttl)
	if err != nil {
		t.Errorf("reverse zone %s: %v", zone, err)
		return
	}
	var rec seedSoaRecord
	if err := json.Unmarshal([]byte(soa), &rec); err != nil {
		t.Fatal(err)
	}
	want := seedSoaRecord{"ns1." + zone, "hostmaster." + zone, rec.Serial, 3600, 3600, 604800, 120, 3600}
	if rec != want || rec.Serial == 0 || !metadata.Valid || ttl.Valid {
		t.Errorf("reverse zone %s: soa %+v metadata %v ttl %v", zone, rec, metadata, ttl)
	}
}

func seedTestCode(t *testing.T, err error, code codes.Code, contains string) {
	t.Helper()
	st, _ := status.FromError(err)
	if err == nil || st.Code() != code || !strings.Contains(st.Message(), contains) {
		t.Fatalf("got %v, want %s containing %q", err, code, contains)
	}
}

func TestSeedBuildFrom(t *testing.T) {
	base := NetworkDefinition{Type: "admin", Prefix: seedTestPrefix("10.90.0.0/24"), Gateway: seedTestAddr("10.90.0.1"), MTU: 1500}
	v6 := seedTestPrefix("fd00:90::/64")
	v4 := seedTestPrefix("10.90.5.0/24")
	for _, c := range []struct {
		name string
		edit func(*NetworkDefinition)
		want string
	}{
		{"mtu low", func(d *NetworkDefinition) { d.MTU = 575 }, `invalid value: network "n1": mtu 575 is out of range (576-9000)`},
		{"mtu high", func(d *NetworkDefinition) { d.MTU = 9001 }, `invalid value: network "n1": mtu 9001 is out of range (576-9000)`},
		{"no gateway", func(d *NetworkDefinition) { d.Gateway = nil }, `invalid value: network "n1": gateway is required for an IPv4 prefix`},
		{"negative reserve", func(d *NetworkDefinition) { d.ReserveFirst = -1 }, `invalid value: network "n1": reserve_first must be non-negative, got -1`},
		{"prefix_v6 is v4", func(d *NetworkDefinition) { d.PrefixV6 = &v4 }, `NetworkDefinition.prefix_v6 must be an IPv6 prefix.`},
		{"link is v4", func(d *NetworkDefinition) { d.PrefixV6 = &v6; d.DHCPv6LinkAddress = seedTestAddr("10.90.0.9") }, `NetworkDefinition.dhcpv6_link_address must be an IPv6 address.`},
		{"two v6", func(d *NetworkDefinition) {
			d.Prefix = seedTestPrefix("fd00:91::/64")
			d.Gateway = nil
			d.PrefixV6 = &v6
		}, `NetworkDefinition cannot contain more than one prefix from the same address family.`},
		{"link without v6", func(d *NetworkDefinition) { d.DHCPv6LinkAddress = seedTestAddr("fd00:90::1") }, `NetworkDefinition.dhcpv6_link_address requires an IPv6 prefix.`},
	} {
		def := base
		c.edit(&def)
		_, err := seedBuildFrom("n1", "d", def)
		st, _ := status.FromError(err)
		if err == nil || st.Code() != codes.InvalidArgument || st.Message() != c.want {
			t.Errorf("%s: got %v, want InvalidArgument %q", c.name, err, c.want)
		}
	}

	// Dual stack: the gateway stays on the IPv4 row, the link address on the IPv6 row.
	def := base
	def.Type, def.PrefixV6, def.DHCPv6LinkAddress, def.ReserveFirst = "hostinband", &v6, seedTestAddr("fd00:99::1"), 4
	def.AllocationStrategy = "reserved"
	ns, err := seedBuildFrom("n1", "dom", def)
	if err != nil {
		t.Fatal(err)
	}
	if ns.Name != "n1" || *ns.SubdomainID != "dom" || ns.VpcID != nil || ns.CanStretch != nil || ns.VlanID != nil || ns.Vni != nil ||
		ns.SegmentType != "host_inband" || ns.AllocationStrategy != "reserved" || ns.MTU != 1500 || len(ns.Prefixes) != 2 {
		t.Fatalf("segment %+v", ns)
	}
	if _, ok := parseUUID(ns.ID); !ok {
		t.Errorf("id %q is not a UUID", ns.ID)
	}
	p4, p6 := ns.Prefixes[0], ns.Prefixes[1]
	if p4.Prefix != def.Prefix || *p4.Gateway != *def.Gateway || p4.DHCPv6LinkAddress != nil || p4.NumReserved != 4 {
		t.Errorf("v4 prefix %+v", p4)
	}
	if p6.Prefix != v6 || p6.Gateway != nil || *p6.DHCPv6LinkAddress != *def.DHCPv6LinkAddress || p6.NumReserved != 4 {
		t.Errorf("v6 prefix %+v", p6)
	}

	// An IPv6-only definition ignores a supplied gateway.
	only6 := NetworkDefinition{Type: "underlay", Prefix: v6, Gateway: seedTestAddr("fd00:90::1"), MTU: 1500}
	ns, err = seedBuildFrom("n6", "dom", only6)
	if err != nil || len(ns.Prefixes) != 1 || ns.Prefixes[0].Gateway != nil {
		t.Errorf("v6 only: %+v, %v", ns, err)
	}
}

func TestSeedDefinitionJSON(t *testing.T) {
	v6 := seedTestPrefix("fd00:90::/64")
	for _, c := range []struct {
		def  NetworkDefinition
		want string
	}{
		{NetworkDefinition{Type: "admin", Prefix: seedTestPrefix("10.90.2.0/24"), Gateway: seedTestAddr("10.90.2.1"), MTU: 9000, ReserveFirst: 3},
			`{"type":"admin","prefix":"10.90.2.0/24","prefix_v6":null,"gateway":"10.90.2.1","dhcpv6_link_address":null,"mtu":9000,"reserve_first":3,"allocation_strategy":"dynamic","infer_slaac_eui64_addresses":false,"vpc_name":null}`},
		{NetworkDefinition{Type: "hostinband", Prefix: seedTestPrefix("10.90.3.7/24"), PrefixV6: &v6, Gateway: seedTestAddr("10.90.3.1"),
			DHCPv6LinkAddress: seedTestAddr("fd00:90::5"), MTU: 1500, AllocationStrategy: "reserved", InferSlaacEui64Addresses: true, VpcName: seedPtr("v")},
			`{"type":"hostinband","prefix":"10.90.3.7/24","prefix_v6":"fd00:90::/64","gateway":"10.90.3.1","dhcpv6_link_address":"fd00:90::5","mtu":1500,"reserve_first":0,"allocation_strategy":"reserved","infer_slaac_eui64_addresses":true,"vpc_name":"v"}`},
	} {
		got := seedDefinitionJSON(c.def)
		if got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
		back, err := seedDecodeStoredDef(got)
		if err != nil || !seedDefJSONEqual(back, seedDefJSONForm(c.def)) {
			t.Errorf("round trip: %+v, %v", back, err)
		}
	}
	// serde: unknown fields and missing required fields fail; omitted options default.
	if _, err := seedDecodeStoredDef(`{"type":"admin","prefix":"10.0.0.0/24","mtu":1500,"reserve_first":0,"extra":1}`); err == nil {
		t.Error("unknown field accepted")
	}
	if _, err := seedDecodeStoredDef(`{"type":"admin","prefix":"10.0.0.0/24","mtu":1500}`); err == nil {
		t.Error("missing reserve_first accepted")
	}
	if d, err := seedDecodeStoredDef(`{"type":"underlay","prefix":"10.0.0.0/24","mtu":1500,"reserve_first":0}`); err != nil || d.AllocationStrategy != "dynamic" {
		t.Errorf("defaults: %+v, %v", d, err)
	}
}

func TestSeedDNSNames(t *testing.T) {
	for _, c := range []struct{ prefix, want string }{
		{"10.90.1.0/24", "1.90.10.in-addr.arpa"},
		{"10.90.1.77/24", "1.90.10.in-addr.arpa"},
		{"10.0.0.0/8", "10.in-addr.arpa"},
		{"169.254.254.254/32", "254.254.254.169.in-addr.arpa"},
		{"10.90.0.0/22", ""},
		{"0.0.0.0/0", ""},
		{"2001:db8::/32", "8.b.d.0.1.0.0.2.ip6.arpa"},
		{"100::/128", strings.Repeat("0.", 30) + "1.0.ip6.arpa"},
		{"2001:db8::/33", ""},
	} {
		got, ok := seedCidrToReverseZone(seedTestPrefix(c.prefix))
		if got != c.want || ok != (c.want != "") {
			t.Errorf("reverse zone of %s = %q, %v; want %q", c.prefix, got, ok, c.want)
		}
	}
	zones := seedReverseZonesForPrefixes([]netip.Prefix{seedTestPrefix("10.90.2.0/24"), seedTestPrefix("10.90.0.0/22"),
		seedTestPrefix("10.90.1.0/24"), seedTestPrefix("10.90.2.0/24")})
	if len(zones) != 2 || zones[0].Zone != "1.90.10.in-addr.arpa" || zones[1].Zone != "2.90.10.in-addr.arpa" {
		t.Errorf("zones %+v", zones)
	}

	for _, c := range []struct {
		name string
		code codes.Code
		msg  string
	}{
		{"example.com", codes.OK, ""},
		{"example.com.", codes.OK, ""},
		{"_srv.a-b.example", codes.OK, ""},
		{"1.90.10.in-addr.arpa", codes.OK, ""},
		{"Example.com", codes.InvalidArgument, "domain name must be lowercase"},
		{"a..b", codes.InvalidArgument, "invalid domain name: a..b"},
		{".a", codes.InvalidArgument, "invalid domain name: .a"},
		{"-a.b", codes.InvalidArgument, "invalid domain name: -a.b"},
		{"a b", codes.InvalidArgument, "invalid domain name: a b"},
		{"a!b", codes.InvalidArgument, "invalid domain name: a!b"},
		{strings.Repeat("a", 64) + ".b", codes.InvalidArgument, "invalid domain name: " + strings.Repeat("a", 64) + ".b"},
		{strings.Repeat("a", 63) + ".b", codes.OK, ""},
		{strings.Repeat(strings.Repeat("a", 62)+".", 4) + "bbbb", codes.InvalidArgument, "invalid domain name: " + strings.Repeat(strings.Repeat("a", 62)+".", 4) + "bbbb"},
		{"bücher.example", codes.Unimplemented, ""},
	} {
		err := seedValidateDomainName(c.name)
		st, _ := status.FromError(err)
		if st.Code() != c.code || (c.msg != "" && st.Message() != c.msg) {
			t.Errorf("validate %q: got %v, want %s %q", c.name, err, c.code, c.msg)
		}
	}

	live := []seedDomainRow{{"a", "site.example"}, {"b", "1.90.10.in-addr.arpa"}, {"c", "ip6.arpa."}}
	if id, ok, _ := seedSelectInitialNetworkDomain(live, nil); !ok || id != "a" {
		t.Errorf("sole forward domain: %q %v", id, ok)
	}
	two := append(live, seedDomainRow{"d", "other.example"})
	if _, ok, amb := seedSelectInitialNetworkDomain(two, nil); ok || len(amb) != 2 || amb[0] != "other.example" {
		t.Errorf("ambiguous: %v %v", ok, amb)
	}
	if id, ok, _ := seedSelectInitialNetworkDomain(two, seedPtr("other.example")); !ok || id != "d" {
		t.Errorf("configured: %q %v", id, ok)
	}
	if _, ok, amb := seedSelectInitialNetworkDomain(live[1:], seedPtr("x")); ok || amb != nil {
		t.Errorf("no forward domain: %v %v", ok, amb)
	}
}

func TestSeedIntegerRangeBound(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
		err  string
	}{
		{"100", 100, ""},
		{"0x10", 16, ""},
		{"0X0xff", 255, ""},
		{"-5", -5, ""},
		{"+7", 7, ""},
		{"", 0, "cannot parse integer from empty string"},
		{"0x", 0, "cannot parse integer from empty string"},
		{" 1", 0, "invalid digit found in string"},
		{"1_0", 0, "invalid digit found in string"},
		{"9223372036854775808", 0, "number too large to fit in target type"},
		{"-9223372036854775809", 0, "number too small to fit in target type"},
	} {
		got, err := seedParseIntegerRangeBound(c.in)
		if got != c.want || (err == nil) != (c.err == "") || (err != nil && err.Error() != c.err) {
			t.Errorf("bound %q = %d, %v; want %d, %q", c.in, got, err, c.want, c.err)
		}
	}
}

// TestSeedIsolatedStartup covers the paths that need a database of their own:
// the first domain, seeding without a forward domain, pool definition from
// nothing, pool exhaustion, a missing pool and snapshot backfill.
func TestSeedIsolatedStartup(t *testing.T) {
	s := seedTestIsolatedServer(t)
	ctx := context.Background()
	admin := func(third string) NetworkDefinition {
		return NetworkDefinition{Type: "admin", Prefix: seedTestPrefix("10.90." + third + ".0/24"),
			Gateway: seedTestAddr("10.90." + third + ".1"), MTU: 9000}
	}
	cfg := InitialNetworkConfig{InitialDomainName: seedPtr(seedTestDomain),
		Networks: map[string]NetworkDefinition{"seedtest-a": admin("10")}}

	// No forward domain: Core skips seeding and reports false.
	empty := seedTestTableCounts(t, s)
	if ok, err := s.CreateInitialNetworks(ctx, cfg); err != nil || ok {
		t.Fatalf("without a domain: %v, %v", ok, err)
	}
	seedTestSameCounts(t, "seeding without a domain", empty, seedTestTableCounts(t, s))

	// Invalid names fail before anything is written.
	_, err := s.CreateInitialDomain(ctx, "Bad.Example")
	wantStatus(t, err, codes.InvalidArgument, "domain name must be lowercase")
	_, err = s.CreateInitialDomain(ctx, "bad..example")
	wantStatus(t, err, codes.InvalidArgument, "invalid domain name: bad..example")
	seedTestSameCounts(t, "rejected domain names", empty, seedTestTableCounts(t, s))

	// The first domain: default SOA, no TTL, a default metadata row.
	created, err := s.CreateInitialDomain(ctx, seedTestDomain)
	if err != nil || !created {
		t.Fatalf("CreateInitialDomain = %v, %v", created, err)
	}
	var (
		domainID, soa string
		ttl           sql.NullInt64
		axfr          string
		deleted       bool
	)
	err = s.db.QueryRowContext(ctx, `SELECT d.id, d.soa::text, d.default_ttl, m.allow_axfr_from::text, d.deleted IS NOT NULL
        FROM domains d JOIN domain_metadata m ON m.id = d.domain_metadata_id WHERE d.name = $1`, seedTestDomain).
		Scan(&domainID, &soa, &ttl, &axfr, &deleted)
	if err != nil {
		t.Fatal(err)
	}
	var rec seedSoaRecord
	var keys map[string]any
	if err := json.Unmarshal([]byte(soa), &rec); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(soa), &keys)
	want := seedSoaRecord{"ns1." + seedTestDomain, "hostmaster." + seedTestDomain, rec.Serial, 3600, 3600, 604800, 120, 3600}
	if rec != want || rec.Serial < 1700000000 || len(keys) != 8 || ttl.Valid || axfr != "{}" || deleted {
		t.Errorf("domain row: soa %s ttl %v allow_axfr_from %s deleted %v", soa, ttl, axfr, deleted)
	}
	if n := seedTestCount(t, s, `SELECT count(*) FROM domains`); n != 1 {
		t.Errorf("%d domains, want 1", n)
	}
	// A second call, even for another name, creates nothing.
	withDomain := seedTestTableCounts(t, s)
	for _, name := range []string{seedTestDomain, "other.example"} {
		if created, err := s.CreateInitialDomain(ctx, name); err != nil || created {
			t.Errorf("second CreateInitialDomain(%s) = %v, %v", name, created, err)
		}
	}
	seedTestSameCounts(t, "second CreateInitialDomain", withDomain, seedTestTableCounts(t, s))

	// An admin segment needs the vlan-id pool; without it the batch rolls back.
	_, err = s.CreateInitialNetworks(ctx, cfg)
	wantStatus(t, err, codes.FailedPrecondition, "resource-pool `vlan-id` has no automatic allocation range")
	seedTestSameCounts(t, "seeding without pools", withDomain, seedTestTableCounts(t, s))

	// Pools with one VLAN and two VNIs; a manual range is stored as such.
	cfg.Pools = map[string]SeedResourcePoolDef{
		"vlan-id": {Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "100", End: "101"}, {Start: "0x1f4", End: "502", AutoAssign: seedPtr(false)}}},
		"vni":     {Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "20100", End: "20102"}}},
	}
	if err := s.DefineResourcePools(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, value, value_type::text, state::text, state_version, auto_assign FROM resource_pool ORDER BY name, value`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var name, value, typ, state, version string
		var auto bool
		if err := rows.Scan(&name, &value, &typ, &state, &version, &auto); err != nil {
			t.Fatal(err)
		}
		if typ != "integer" || state != `{"state": "free"}` || !seedTestVersionRE.MatchString(version) {
			t.Errorf("pool row %s %s: %s %s %s", name, value, typ, state, version)
		}
		got = append(got, name+"="+value+map[bool]string{true: "", false: " manual"}[auto])
	}
	rows.Close()
	if strings.Join(got, ",") != "vlan-id=100,vlan-id=500 manual,vlan-id=501 manual,vni=20100,vni=20101" {
		t.Errorf("pool rows %v", got)
	}
	var def string
	if err := s.db.QueryRowContext(ctx, `SELECT definition::text FROM resource_pool_def WHERE name = 'vlan-id'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	var defGot, defWant any
	_ = json.Unmarshal([]byte(def), &defGot)
	_ = json.Unmarshal([]byte(`{"ranges":[{"start":"100","end":"101","auto_assign":true},{"start":"0x1f4","end":"502","auto_assign":false}],"prefix":null,"type":"integer","delegate_prefix_len":null}`), &defWant)
	if a, b := seedTestJSON(defGot), seedTestJSON(defWant); a != b {
		t.Errorf("resource_pool_def = %s, want %s", a, b)
	}
	var binding string
	err = s.db.QueryRowContext(ctx, `SELECT string_agg(concat_ws('|', pool_name, value_domain, coalesce(backend_name, 'NULL'), backend_kind, authority_id, remote_pool), ',' ORDER BY pool_name)
        FROM resource_pool_binding`).Scan(&binding)
	if err != nil || binding != "vlan-id|integer|NULL|integrated|local-db|vlan-id,vni|integer|NULL|integrated|local-db|vni" {
		t.Errorf("bindings %q, %v", binding, err)
	}
	// Defining again, even with wider ranges, changes nothing: the snapshot wins.
	defined := seedTestTableCounts(t, s)
	wider := cfg
	wider.Pools = map[string]SeedResourcePoolDef{
		"vlan-id": {Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "100", End: "150"}}},
		"vni":     cfg.Pools["vni"],
	}
	for _, c := range []InitialNetworkConfig{cfg, wider} {
		if err := s.DefineResourcePools(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	seedTestSameCounts(t, "repeated DefineResourcePools", defined, seedTestTableCounts(t, s))

	// A legacy segment without a snapshot is adopted, not recreated.
	var legacyID string
	err = s.db.QueryRowContext(ctx, `INSERT INTO network_segments (name, version, network_segment_type) VALUES ('seedtest-legacy', 'V1-T1', 'underlay') RETURNING id`).Scan(&legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO network_prefixes (segment_id, prefix, gateway, num_reserved) VALUES ($1, '10.90.200.0/24', '10.90.200.1', 0)`, legacyID); err != nil {
		t.Fatal(err)
	}
	cfg.Networks["seedtest-legacy"] = NetworkDefinition{Type: "underlay", Prefix: seedTestPrefix("10.90.200.0/24"), Gateway: seedTestAddr("10.90.200.1"), MTU: 1500}

	if ok, err := s.CreateInitialNetworks(ctx, cfg); err != nil || !ok {
		t.Fatalf("CreateInitialNetworks = %v, %v", ok, err)
	}
	a := seedTestLoadSegment(t, s, "seedtest-a")
	a.check(t, "admin", "dynamic", 9000, domainID, true)
	if a.Vlan.Int64 != 100 || !a.Vni.Valid || a.Vni.Int64 < 20100 || a.Vni.Int64 > 20101 {
		t.Errorf("seedtest-a vlan/vni = %v/%v", a.Vlan, a.Vni)
	}
	if n := seedTestCount(t, s, `SELECT count(*) FROM network_segments WHERE name = 'seedtest-legacy'`); n != 1 {
		t.Errorf("%d seedtest-legacy segments, want 1", n)
	}
	var snapshotOwner string
	if err := s.db.QueryRowContext(ctx, `SELECT segment_id FROM network_def WHERE name = 'seedtest-legacy'`).Scan(&snapshotOwner); err != nil || snapshotOwner != legacyID {
		t.Errorf("legacy snapshot owner %q, %v; want %s", snapshotOwner, err, legacyID)
	}
	seedTestReverseZone(t, s, "200.90.10.in-addr.arpa")
	seedTestReverseZone(t, s, "10.90.10.in-addr.arpa")

	// The only VLAN is taken: a second admin segment exhausts the pool and
	// nothing of that batch is kept.
	seeded := seedTestTableCounts(t, s)
	cfg.Networks["seedtest-b"] = admin("11")
	_, err = s.CreateInitialNetworks(ctx, cfg)
	wantStatus(t, err, codes.ResourceExhausted, "pool vlan_id")
	seedTestSameCounts(t, "exhausted vlan pool", seeded, seedTestTableCounts(t, s))
}

func seedTestJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestNetworksSeedSharedDatabase seeds an underlay and an admin network on the
// shared database and reads every row back.
func TestNetworksSeedSharedDatabase(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	domainID := seedTestSharedDomain(t, s)

	cfg := InitialNetworkConfig{
		InitialDomainName: seedPtr(seedTestDomain),
		Pools:             seedTestPools(),
		Networks: map[string]NetworkDefinition{
			"seedtest-underlay": {Type: "underlay", Prefix: seedTestPrefix("10.90.1.0/24"), Gateway: seedTestAddr("10.90.1.1"),
				MTU: 1500, ReserveFirst: 5, AllocationStrategy: "reserved"},
			"seedtest-admin": {Type: "admin", Prefix: seedTestPrefix("10.90.2.0/24"), Gateway: seedTestAddr("10.90.2.1"),
				MTU: 9000, ReserveFirst: 3},
		},
	}

	// Pool definition is idempotent, also when another test defined the pools.
	if err := s.DefineResourcePools(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	pools := seedTestTableCounts(t, s)
	if err := s.DefineResourcePools(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	seedTestSameCounts(t, "second DefineResourcePools", pools, seedTestTableCounts(t, s))
	for name, bounds := range map[string][2]int{"vlan-id": {100, 199}, "vni": {20100, 20199}} {
		n := seedTestCount(t, s, `SELECT count(*) FROM resource_pool WHERE name = $1 AND value_type = 'integer' AND auto_assign
            AND value::int BETWEEN $2 AND $3`, name, bounds[0], bounds[1])
		total := seedTestCount(t, s, `SELECT count(*) FROM resource_pool WHERE name = $1`, name)
		if n != 100 || total != 100 {
			t.Errorf("pool %s: %d values in range, %d in all; want 100", name, n, total)
		}
		if seedTestCount(t, s, `SELECT count(*) FROM resource_pool_binding WHERE pool_name = $1 AND value_domain = 'integer'
            AND backend_kind = 'integrated' AND authority_id = 'local-db' AND remote_pool = $1 AND backend_name IS NULL`, name) != 1 {
			t.Errorf("pool %s: no integrated binding", name)
		}
		if seedTestCount(t, s, `SELECT count(*) FROM resource_pool_def WHERE name = $1 AND definition->>'type' = 'integer'`, name) != 1 {
			t.Errorf("pool %s: no definition snapshot", name)
		}
	}

	ok, err := s.CreateInitialNetworks(ctx, cfg)
	if err != nil || !ok {
		t.Fatalf("CreateInitialNetworks = %v, %v", ok, err)
	}

	// Underlay: no VLAN or VNI.
	u := seedTestLoadSegment(t, s, "seedtest-underlay")
	u.check(t, "underlay", "reserved", 1500, domainID, true)
	if u.Vlan.Valid || u.Vni.Valid {
		t.Errorf("underlay vlan/vni = %v/%v, want NULL", u.Vlan, u.Vni)
	}
	up := seedTestLoadPrefixes(t, s, u.ID)
	if len(up) != 1 || up[0].Prefix != "10.90.1.0/24" || up[0].Gateway.String != "10.90.1.1" || up[0].Link.Valid ||
		up[0].Reserved != 5 || up[0].VpcPrefixID.Valid || up[0].Overlap.Valid {
		t.Errorf("underlay prefixes %+v", up)
	}
	seedTestHistory(t, s, u)

	// Admin: VLAN and VNI from the pools, recorded against the segment name.
	a := seedTestLoadSegment(t, s, "seedtest-admin")
	a.check(t, "admin", "dynamic", 9000, domainID, true)
	if !a.Vlan.Valid || a.Vlan.Int64 < 100 || a.Vlan.Int64 > 199 || !a.Vni.Valid || a.Vni.Int64 < 20100 || a.Vni.Int64 > 20199 {
		t.Errorf("admin vlan/vni = %v/%v, want values from 100-199 and 20100-20199", a.Vlan, a.Vni)
	}
	ap := seedTestLoadPrefixes(t, s, a.ID)
	if len(ap) != 1 || ap[0].Prefix != "10.90.2.0/24" || ap[0].Gateway.String != "10.90.2.1" || ap[0].Reserved != 3 {
		t.Errorf("admin prefixes %+v", ap)
	}
	seedTestHistory(t, s, a)
	for pool, value := range map[string]int64{"vlan-id": a.Vlan.Int64, "vni": a.Vni.Int64} {
		n := seedTestCount(t, s, `SELECT count(*) FROM resource_pool rp
            JOIN resource_pool_allocations al ON al.integrated_resource_id = rp.id
            WHERE rp.name = $1 AND rp.value = $2 AND rp.allocated IS NOT NULL
              AND rp.state = jsonb_build_object('state', 'allocated', 'owner', 'seedtest-admin', 'owner_type', 'network_segment')
              AND al.pool_name = $1 AND al.owner_type = 'network_segment' AND al.owner_id = 'seedtest-admin'
              AND al.state = 'attached' AND al.value = rp.value AND al.value_type = 'integer' AND al.auto_assign
              AND al.allocated_at = rp.allocated AND al.binding_id IS NULL`, pool, strconv.FormatInt(value, 10))
		if n != 1 {
			t.Errorf("pool %s value %d: %d matching allocation rows, want 1", pool, value, n)
		}
	}
	if n := seedTestCount(t, s, `SELECT count(*) FROM resource_pool WHERE state->>'owner' = 'seedtest-underlay'`); n != 0 {
		t.Errorf("underlay holds %d pool values", n)
	}

	// network_def snapshots hold the serde JSON and point at the segments.
	for name, seg := range map[string]seedTestSegment{"seedtest-underlay": u, "seedtest-admin": a} {
		var segmentID, definition string
		var seeded bool
		err := s.db.QueryRowContext(ctx, `SELECT segment_id, definition::text, seeded_at IS NOT NULL FROM network_def WHERE name = $1`, name).
			Scan(&segmentID, &definition, &seeded)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		_ = json.Unmarshal([]byte(definition), &got)
		_ = json.Unmarshal([]byte(seedDefinitionJSON(cfg.Networks[name])), &want)
		if segmentID != seg.ID || !seeded || seedTestJSON(got) != seedTestJSON(want) {
			t.Errorf("network_def %s: segment %s definition %s", name, segmentID, definition)
		}
	}
	var adminDef string
	_ = s.db.QueryRowContext(ctx, `SELECT definition::text FROM network_def WHERE name = 'seedtest-admin'`).Scan(&adminDef)
	var adminGot, adminWant any
	_ = json.Unmarshal([]byte(adminDef), &adminGot)
	_ = json.Unmarshal([]byte(`{"type":"admin","prefix":"10.90.2.0/24","prefix_v6":null,"gateway":"10.90.2.1","dhcpv6_link_address":null,"mtu":9000,"reserve_first":3,"allocation_strategy":"dynamic","infer_slaac_eui64_addresses":false,"vpc_name":null}`), &adminWant)
	if seedTestJSON(adminGot) != seedTestJSON(adminWant) {
		t.Errorf("admin definition %s", adminDef)
	}

	// The static-assignments anchor and its two placeholder prefixes. Another
	// test's seeding may have created it first, with the same shape.
	if n := seedTestCount(t, s, `SELECT count(*) FROM network_segments WHERE name = 'static-assignments'`); n != 1 {
		t.Fatalf("%d static-assignments segments, want 1", n)
	}
	anchor := seedTestLoadSegment(t, s, "static-assignments")
	anchor.check(t, "underlay", "reserved", 1500, "", false)
	if !anchor.Subdomain.Valid || anchor.Vlan.Valid || anchor.Vni.Valid {
		t.Errorf("anchor subdomain/vlan/vni = %v/%v/%v", anchor.Subdomain, anchor.Vlan, anchor.Vni)
	}
	sp := seedTestLoadPrefixes(t, s, anchor.ID)
	if len(sp) != 2 || sp[0].Prefix != "169.254.254.254/32" || sp[1].Prefix != "100::/128" ||
		sp[0].Reserved != 1 || sp[1].Reserved != 1 || sp[0].Gateway.Valid || sp[1].Gateway.Valid || sp[0].Link.Valid || sp[1].Link.Valid {
		t.Errorf("anchor prefixes %+v", sp)
	}
	seedTestHistory(t, s, anchor)
	if n := seedTestCount(t, s, `SELECT count(*) FROM network_def WHERE name = 'static-assignments'`); n != 0 {
		t.Errorf("static-assignments has %d network_def rows, want 0", n)
	}

	// Reverse zones for both segments and for the anchor.
	for _, zone := range []string{"1.90.10.in-addr.arpa", "2.90.10.in-addr.arpa", "254.254.254.169.in-addr.arpa",
		strings.Repeat("0.", 30) + "1.0.ip6.arpa"} {
		seedTestReverseZone(t, s, zone)
	}

	// A second call is a no-op, also when the declaration has drifted.
	before := seedTestTableCounts(t, s)
	if ok, err := s.CreateInitialNetworks(ctx, cfg); err != nil || !ok {
		t.Fatalf("second CreateInitialNetworks = %v, %v", ok, err)
	}
	seedTestSameCounts(t, "second CreateInitialNetworks", before, seedTestTableCounts(t, s))
	drifted := cfg
	drifted.Networks = map[string]NetworkDefinition{}
	for k, v := range cfg.Networks {
		drifted.Networks[k] = v
	}
	d := drifted.Networks["seedtest-admin"]
	d.MTU, d.Prefix, d.Gateway = 1500, seedTestPrefix("10.90.99.0/24"), seedTestAddr("10.90.99.1")
	drifted.Networks["seedtest-admin"] = d
	if ok, err := s.CreateInitialNetworks(ctx, drifted); err != nil || !ok {
		t.Fatalf("drifted CreateInitialNetworks = %v, %v", ok, err)
	}
	seedTestSameCounts(t, "drifted CreateInitialNetworks", before, seedTestTableCounts(t, s))
	if again := seedTestLoadSegment(t, s, "seedtest-admin"); again != a {
		t.Errorf("admin segment changed: %+v, was %+v", again, a)
	}
	if n := seedTestCount(t, s, `SELECT count(*) FROM network_def WHERE name = 'seedtest-admin' AND definition->>'mtu' = '9000'`); n != 1 {
		t.Error("drifted declaration replaced the stored definition")
	}
}

// TestNetworksSeedRejections covers errors raised while seeding on the shared
// database. Each failed batch must leave no rows behind.
func TestNetworksSeedRejections(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	seedTestSharedDomain(t, s)
	base := InitialNetworkConfig{InitialDomainName: seedPtr(seedTestDomain), Pools: seedTestPools()}
	if err := s.DefineResourcePools(ctx, base); err != nil {
		t.Fatal(err)
	}
	// An occupied prefix for the overlap case; tolerate an earlier run of this test.
	base.Networks = map[string]NetworkDefinition{
		"seedtest-occupied": {Type: "underlay", Prefix: seedTestPrefix("10.90.20.0/24"), Gateway: seedTestAddr("10.90.20.1"), MTU: 1500},
	}
	if ok, err := s.CreateInitialNetworks(ctx, base); err != nil || !ok {
		t.Fatalf("CreateInitialNetworks = %v, %v", ok, err)
	}
	before := seedTestTableCounts(t, s)

	with := func(name string, def NetworkDefinition) InitialNetworkConfig {
		c := base
		c.Networks = map[string]NetworkDefinition{"seedtest-occupied": base.Networks["seedtest-occupied"], name: def}
		return c
	}
	good := NetworkDefinition{Type: "admin", Prefix: seedTestPrefix("10.90.21.0/24"), Gateway: seedTestAddr("10.90.21.1"), MTU: 9000}

	for _, c := range []struct {
		name string
		edit func(*NetworkDefinition)
		code codes.Code
		msg  string
	}{
		{"seedtest-badmtu", func(d *NetworkDefinition) { d.MTU = 100 }, codes.InvalidArgument,
			`invalid value: network "seedtest-badmtu": mtu 100 is out of range (576-9000)`},
		{"seedtest-nogw", func(d *NetworkDefinition) { d.Gateway = nil }, codes.InvalidArgument,
			`invalid value: network "seedtest-nogw": gateway is required for an IPv4 prefix`},
		{"seedtest-linkv4", func(d *NetworkDefinition) { d.DHCPv6LinkAddress = seedTestAddr("10.90.21.9") }, codes.InvalidArgument,
			`NetworkDefinition.dhcpv6_link_address must be an IPv6 address.`},
		{"seedtest-overlap", func(d *NetworkDefinition) {
			d.Prefix, d.Gateway = seedTestPrefix("10.90.20.128/25"), seedTestAddr("10.90.20.129")
		}, codes.InvalidArgument, "prefix overlaps with an existing one"},
		{"seedtest-gwout", func(d *NetworkDefinition) { d.Gateway = seedTestAddr("10.90.22.1") }, codes.InvalidArgument,
			"an IPv4 prefix requires an IPv4 gateway within the prefix"},
		{"seedtest-type", func(d *NetworkDefinition) { d.Type = "tenant" }, codes.InvalidArgument,
			"network \"seedtest-type\": unknown type `tenant`, expected one of `admin`, `underlay`, `hostinband`"},
	} {
		def := good
		c.edit(&def)
		_, err := s.CreateInitialNetworks(ctx, with(c.name, def))
		wantStatus(t, err, c.code, c.msg)
		seedTestSameCounts(t, c.name, before, seedTestTableCounts(t, s))
	}

	// Paths Core would take that this port does not carry.
	vpc := good
	vpc.VpcName = seedPtr("seedtest-vpc")
	_, err := s.CreateInitialNetworks(ctx, with("seedtest-vpcattached", vpc))
	seedTestCode(t, err, codes.Unimplemented, "VPC-attached initial networks")

	fnn := with("seedtest-fnn", good)
	fnn.AdminFnnEnabled = true
	_, err = s.CreateInitialNetworks(ctx, fnn)
	seedTestCode(t, err, codes.Unimplemented, "admin FNN")

	overlap := base
	overlap.TenantPrefixOverlapEnabled = true
	_, err = s.CreateInitialNetworks(ctx, overlap)
	seedTestCode(t, err, codes.Unimplemented, "retained tenant prefix overlap validation")

	nullRoutes := base
	nullRoutes.SiteFabricNullRoutes = true
	_, err = s.CreateInitialNetworks(ctx, nullRoutes)
	seedTestCode(t, err, codes.Unimplemented, "site_fabric_null_routes")

	backend := base
	backend.Pools = map[string]SeedResourcePoolDef{"seedtest-named": {Type: "integer", Backend: seedPtr("local"),
		Ranges: []SeedResourcePoolRange{{Start: "1", End: "2"}}}}
	seedTestCode(t, s.DefineResourcePools(ctx, backend), codes.Unimplemented, "named resource pool backends")

	ip6Pool := base
	ip6Pool.Pools = map[string]SeedResourcePoolDef{"seedtest-ip6": {Type: "ipv6", Prefix: seedPtr("fd00:90::/126")}}
	seedTestCode(t, s.DefineResourcePools(ctx, ip6Pool), codes.Unimplemented, "resource pool type `ipv6`")

	// Core's own pool definition errors.
	for _, c := range []struct {
		name string
		def  SeedResourcePoolDef
		msg  string
	}{
		{"seedtest-none", SeedResourcePoolDef{Type: "integer"}, "Please provide one of 'prefix' or 'ranges'"},
		{"seedtest-both", SeedResourcePoolDef{Type: "integer", Prefix: seedPtr("x"), Ranges: []SeedResourcePoolRange{{Start: "1", End: "2"}}},
			"Please provide only one of 'prefix' or 'ranges'"},
		{"seedtest-intprefix", SeedResourcePoolDef{Type: "integer", Prefix: seedPtr("10.90.30.0/30")}, "Pool type 'integer' cannot take a prefix"},
		{"seedtest-big", SeedResourcePoolDef{Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "0", End: "250001"}}},
			"max pool size exceeded. 250001 > 250000"},
		{"seedtest-nan", SeedResourcePoolDef{Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "one", End: "2"}}},
			"invalid digit found in string"},
		{"seedtest-alias", SeedResourcePoolDef{Type: "integer", RemotePool: seedPtr("other"), Ranges: []SeedResourcePoolRange{{Start: "1", End: "2"}}},
			"integrated resource pool `seedtest-alias` requires remote_pool to equal its logical name"},
	} {
		bad := base
		bad.Pools = map[string]SeedResourcePoolDef{c.name: c.def}
		wantStatus(t, s.DefineResourcePools(ctx, bad), codes.InvalidArgument, c.msg)
	}

	// Every rejected call rolled back: no segment, snapshot, pool value or binding remains.
	seedTestSameCounts(t, "rejected calls", before, seedTestTableCounts(t, s))
	if n := seedTestCount(t, s, `SELECT count(*) FROM resource_pool_binding WHERE pool_name LIKE 'seedtest-%'`); n != 0 {
		t.Errorf("%d bindings left by rejected pools", n)
	}
}
