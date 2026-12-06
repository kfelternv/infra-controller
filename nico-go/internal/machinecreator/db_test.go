package machinecreator

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// These tests run against Core's migrated schema on a real Postgres server
// (NICO_GO_TEST_DATABASE_URL). The package shares one database; tests that
// need a clean one call newIsolatedEnv.

type testEnv struct {
	pool *sql.DB
	core *core.Server
}

var (
	envOnce   sync.Once
	sharedEnv *testEnv
	envErr    error
)

const (
	testDomain     = "mc.test"
	testBmcGateway = "10.0.0.1"
)

func ptr[T any](v T) *T { return &v }

func openEnv() (*testEnv, error) {
	ctx := context.Background()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		return nil, err
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_machinecreator_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 16)
	if err != nil {
		return nil, err
	}
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		return nil, err
	}
	env := &testEnv{pool: pool, core: core.New(pool, core.DefaultConfig())}
	// Core's startup seeding: domain, the underlay (BMC) and admin segments,
	// and the DPU resource pools.
	cfg := core.InitialNetworkConfig{
		InitialDomainName: ptr(testDomain),
		Networks: map[string]core.NetworkDefinition{
			"bmc":   {Type: "underlay", Prefix: netip.MustParsePrefix("10.0.0.0/24"), Gateway: ptr(netip.MustParseAddr(testBmcGateway)), MTU: 1500, ReserveFirst: 5},
			"admin": {Type: "admin", Prefix: netip.MustParsePrefix("10.1.0.0/24"), Gateway: ptr(netip.MustParseAddr("10.1.0.1")), MTU: 9000, ReserveFirst: 5},
		},
		Pools: map[string]core.SeedResourcePoolDef{
			"fnn-asn": {Type: "integer", Ranges: []core.SeedResourcePoolRange{{Start: "4200000000", End: "4200000064"}}},
			"vlan-id": {Type: "integer", Ranges: []core.SeedResourcePoolRange{{Start: "100", End: "200"}}},
			"vni":     {Type: "integer", Ranges: []core.SeedResourcePoolRange{{Start: "20100", End: "20200"}}},
		},
	}
	if _, err := env.core.CreateInitialDomain(ctx, testDomain); err != nil {
		return nil, err
	}
	if err := env.core.DefineResourcePools(ctx, cfg); err != nil {
		return nil, err
	}
	if _, err := env.core.CreateInitialNetworks(ctx, cfg); err != nil {
		return nil, err
	}
	return env, nil
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	if os.Getenv("NICO_GO_TEST_DATABASE_URL") == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	envOnce.Do(func() { sharedEnv, envErr = openEnv() })
	if envErr != nil {
		t.Fatal(envErr)
	}
	return sharedEnv
}

// newIsolatedEnv is a freshly migrated and seeded database of its own.
func newIsolatedEnv(t *testing.T) *testEnv {
	t.Helper()
	if os.Getenv("NICO_GO_TEST_DATABASE_URL") == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	env, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.pool.Close() })
	return env
}

// moveInterface gives the interface with this MAC the address (and the
// hostname Core derives from it).
func (e *testEnv) moveInterface(t *testing.T, mac nettype.MAC, address netip.Addr) {
	t.Helper()
	ctx := context.Background()
	res, err := e.pool.ExecContext(ctx, `UPDATE machine_interface_addresses SET address = $1
		WHERE interface_id = (SELECT id FROM machine_interfaces WHERE mac_address = $2)`, address, mac.HW())
	if err != nil {
		t.Fatalf("move %s to %s: %v", mac, address, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("move %s to %s: %d rows", mac, address, n)
	}
	if _, err := e.pool.ExecContext(ctx, `UPDATE machine_interfaces SET hostname = $1 WHERE mac_address = $2`,
		strings.ReplaceAll(address.String(), ".", "-"), mac.HW()); err != nil {
		t.Fatalf("rename %s: %v", mac, err)
	}
}

// seedBmcInterface creates the BMC's underlay machine interface through
// Core's DHCP handler, then moves its address to the BMC address the report
// was explored at (the handler picks the next free address itself).
func (e *testEnv) seedBmcInterface(t *testing.T, mac nettype.MAC, address netip.Addr) {
	t.Helper()
	if _, err := e.core.DiscoverDhcp(context.Background(), &pb.DhcpDiscovery{MacAddress: mac.String(), RelayAddress: testBmcGateway}); err != nil {
		t.Fatalf("DiscoverDhcp %s: %v", mac, err)
	}
	e.moveInterface(t, mac, address)
}

// seedSite gives every BMC of the site a machine interface and an
// explored_endpoints row holding its report.
func (e *testEnv) seedSite(t *testing.T, site *testSite) {
	t.Helper()
	ctx := context.Background()
	// Park the DHCP-chosen addresses out of the way first: allocate all,
	// then move each to a temporary address, then to its target.
	addrs := sortedAddrs(site.bmcMacs)
	for i, a := range addrs {
		e.seedBmcInterface(t, site.bmcMacs[a], netip.AddrFrom4([4]byte{10, 0, 0, byte(200 + i)}))
	}
	for _, a := range addrs {
		e.moveInterface(t, site.bmcMacs[a], a)
	}
	for _, group := range []map[netip.Addr]*Endpoint{site.dpus, site.hosts, site.others} {
		for _, a := range sortedAddrs(group) {
			report, err := json.Marshal(group[a].Report)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.pool.ExecContext(ctx, `INSERT INTO explored_endpoints (address, exploration_report, version, exploration_requested, preingestion_state, pause_ingestion_and_poweron)
				VALUES ($1, $2::json, 'V1-T1700000000000000', false, '{"state":"complete"}', false)`, a, string(report)); err != nil {
				t.Fatalf("insert explored endpoint %s: %v", a, err)
			}
		}
	}
}

func (e *testEnv) queryString(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out sql.NullString
	if err := e.pool.QueryRowContext(context.Background(), query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out.String
}

func (e *testEnv) queryInt(t *testing.T, query string, args ...any) int {
	t.Helper()
	var out int
	if err := e.pool.QueryRowContext(context.Background(), query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

func dhcpDiscovery(mac nettype.MAC, relay string) *pb.DhcpDiscovery {
	return &pb.DhcpDiscovery{MacAddress: mac.String(), RelayAddress: relay}
}
