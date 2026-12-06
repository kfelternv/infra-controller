package resourcepool

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
)

// These tests run Core's resource pool SQL against Core's migrated schema on
// a real Postgres server (NICO_GO_TEST_DATABASE_URL).

func newPool(t *testing.T) *sql.DB {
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
	name := "nico_go_resourcepool_" + hex.EncodeToString(suffix[:])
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
	return pool
}

func TestAllocateReleaseFindOwned(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	if err := DefineIPv4Prefix(ctx, pool, PoolLoopbackIP, "10.9.0.0/30"); err != nil {
		t.Fatal(err)
	}
	// define_by_prefix: network address up to, not including, broadcast.
	var values string
	if err := pool.QueryRowContext(ctx, "SELECT string_agg(value, ',' ORDER BY value) FROM resource_pool WHERE name = 'lo-ip' AND auto_assign AND value_type::text = 'ipv4'").Scan(&values); err != nil || values != "10.9.0.0,10.9.0.1,10.9.0.2" {
		t.Fatalf("pool values %q, %v", values, err)
	}
	if err := Populate(ctx, pool, PoolLoopbackIP, ValueTypeIPv4, []string{"10.9.1.1"}, false); err != nil {
		t.Fatal(err)
	}
	stats, err := Stats(ctx, pool, PoolLoopbackIP)
	if err != nil || stats != (PoolStats{AutoAssignFree: 3, NonAutoAssignFree: 1, Free: 4}) {
		t.Fatalf("stats %+v, %v", stats, err)
	}

	// Three automatic allocations to three owners, then the pool is empty.
	got := map[string]string{}
	for _, owner := range []string{"m1", "m2", "m3"} {
		value, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, owner, nil)
		if err != nil {
			t.Fatalf("allocate for %s: %v", owner, err)
		}
		if _, dup := got[value]; dup || !strings.HasPrefix(value, "10.9.0.") {
			t.Fatalf("allocate for %s returned %s (have %v)", owner, value, got)
		}
		got[value] = owner
		owned, err := FindOwnedAllocation(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, owner)
		if err != nil || owned == nil || *owned != value {
			t.Errorf("find_owned %s = %v, %v; want %s", owner, owned, err, value)
		}
		var state string
		if err := pool.QueryRowContext(ctx, "SELECT state::text FROM resource_pool WHERE name = 'lo-ip' AND value = $1", value).Scan(&state); err != nil ||
			state != `{"owner": "`+owner+`", "state": "allocated", "owner_type": "machine"}` {
			t.Errorf("state of %s = %s, %v", value, state, err)
		}
	}
	var empty EmptyError
	if _, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m4", nil); !errors.As(err, &empty) {
		t.Errorf("allocate from an exhausted pool: %v", err)
	}
	// A requested value comes from the explicit range only.
	var precondition *FailedPreconditionError
	if _, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m4", ptr("10.9.0.9")); !errors.As(err, &precondition) {
		t.Errorf("request outside the explicit range: %v", err)
	}
	if value, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m4", ptr("10.9.1.1")); err != nil || value != "10.9.1.1" {
		t.Errorf("explicit request = %q, %v", value, err)
	}
	// The explicit range is now fully allocated: Empty, as for automatic.
	if _, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m5", ptr("10.9.1.1")); !errors.As(err, &empty) {
		t.Errorf("request for a taken value: %v", err)
	}
	// With a free explicit value left, a taken or unknown one is not available.
	if err := Populate(ctx, pool, PoolLoopbackIP, ValueTypeIPv4, []string{"10.9.1.2"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m5", ptr("10.9.1.1")); !errors.As(err, &precondition) ||
		err.Error() != "`10.9.1.1` not an available value for resource-pool `lo-ip`" {
		t.Errorf("request for a taken value with free ones left: %v", err)
	}
	if value, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m5", ptr("10.9.1.2")); err != nil || value != "10.9.1.2" {
		t.Errorf("second explicit request = %q, %v", value, err)
	}
	if stats, err = Stats(ctx, pool, PoolLoopbackIP); err != nil || stats != (PoolStats{AutoAssignUsed: 3, NonAutoAssignUsed: 2, Used: 5}) {
		t.Errorf("stats after allocation %+v, %v", stats, err)
	}
	if owned, err := FindOwnedAllocation(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "nobody"); err != nil || owned != nil {
		t.Errorf("find_owned for an owner with nothing = %v, %v", owned, err)
	}

	// Release: only by the owner; the value can be allocated again.
	release := func(value, owner string) bool {
		t.Helper()
		tx, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		applied, err := Release(ctx, tx, PoolLoopbackIP, value, OwnerTypeMachine, owner)
		if err != nil {
			t.Fatalf("release %s by %s: %v", value, owner, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return applied
	}
	var m1Value string
	for value, owner := range got {
		if owner == "m1" {
			m1Value = value
		}
	}
	if release(m1Value, "m2") {
		t.Error("release by another owner applied")
	}
	if !release(m1Value, "m1") {
		t.Error("release by the owner did not apply")
	}
	if release(m1Value, "m1") {
		t.Error("second release applied")
	}
	if owned, err := FindOwnedAllocation(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m1"); err != nil || owned != nil {
		t.Errorf("find_owned after release = %v, %v", owned, err)
	}
	if value, err := Allocate(ctx, pool, PoolLoopbackIP, OwnerTypeMachine, "m6", nil); err != nil || value != m1Value {
		t.Errorf("allocate after release = %q, %v; want %s", value, err, m1Value)
	}
}

func TestRegistryAndDpuPools(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	registry, err := LoadRegistry(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing stored: no backend, not configured.
	if found, err := registry.GetOrLoadBackend(ctx, pool, PoolFnnAsn); err != nil || found {
		t.Errorf("backend of an undefined pool = %v, %v", found, err)
	}
	if configured, err := registry.IsConfigured(ctx, pool, PoolLoopbackIPv6); err != nil || configured {
		t.Errorf("undefined pool configured = %v, %v", configured, err)
	}
	if err := Populate(ctx, pool, PoolFnnAsn, "integer", []string{"4200000001"}, true); err != nil {
		t.Fatal(err)
	}
	if found, err := registry.GetOrLoadBackend(ctx, pool, PoolFnnAsn); err != nil || !found {
		t.Errorf("backend of a pool with values = %v, %v", found, err)
	}

	// machine::create's pool use for a DPU.
	var failures []string
	pools := &DpuPools{OnAsnAllocationFailure: func(owner string, err error) { failures = append(failures, owner+": "+err.Error()) }}
	if v6, err := pools.AllocateLoopbackIPv6(ctx, pool, "dpu1"); err != nil || v6 != nil {
		t.Errorf("loopback IPv6 without a pool = %v, %v", v6, err)
	}
	if asn, err := pools.AllocateFnnAsn(ctx, pool, "dpu1"); err != nil || asn != 4200000001 {
		t.Errorf("asn = %d, %v", asn, err)
	}
	if _, err := pools.AllocateFnnAsn(ctx, pool, "dpu2"); err == nil || len(failures) != 1 || !strings.HasPrefix(failures[0], "dpu2: ") {
		t.Errorf("asn from an exhausted pool: %v, failures %v", err, failures)
	}
	if owned, err := registry.FindOwned(ctx, pool, PoolFnnAsn, OwnerTypeMachine, "dpu1", SlotAsn); err != nil || owned == nil || *owned != "4200000001" {
		t.Errorf("registry find_owned = %v, %v", owned, err)
	}

	if err := Populate(ctx, pool, PoolLoopbackIPv6, "ipv6", []string{"fd00::1"}, true); err != nil {
		t.Fatal(err)
	}
	if configured, err := registry.IsConfigured(ctx, pool, PoolLoopbackIPv6); err != nil || !configured {
		t.Errorf("pool with values configured = %v, %v", configured, err)
	}
	first, err := pools.AllocateLoopbackIPv6(ctx, pool, "dpu1")
	if err != nil || first == nil || first.Addr.String() != "fd00::1" {
		t.Fatalf("loopback IPv6 = %v, %v", first, err)
	}
	// The owner's existing allocation is returned, not a second one.
	again, err := pools.AllocateLoopbackIPv6(ctx, pool, "dpu1")
	if err != nil || again == nil || again.Addr != first.Addr {
		t.Errorf("second loopback IPv6 = %v, %v", again, err)
	}
	var empty EmptyError
	if _, err := pools.AllocateLoopbackIPv6(ctx, pool, "dpu2"); !errors.As(err, &empty) {
		t.Errorf("loopback IPv6 from an exhausted pool: %v", err)
	}

	// A remote binding is refused, naming the unported path.
	remote := NewRegistry([]Binding{{PoolName: PoolFnnAsn, BackendKind: "remote", AuthorityID: "a", RemotePool: "p"}})
	var unported *RemoteUnportedError
	if !remote.IsRemote(PoolFnnAsn) {
		t.Error("remote binding is not remote")
	}
	if _, err := remote.GetOrLoadBackend(ctx, pool, PoolFnnAsn); !errors.As(err, &unported) {
		t.Errorf("remote backend: %v", err)
	}
}

func TestExpandIPv4Prefix(t *testing.T) {
	got, err := ExpandIPv4Prefix("192.168.1.4/30")
	if err != nil || strings.Join(got, ",") != "192.168.1.4,192.168.1.5,192.168.1.6" {
		t.Errorf("expand /30 = %v, %v", got, err)
	}
	if got, err = ExpandIPv4Prefix("10.0.0.7/32"); err != nil || len(got) != 0 {
		t.Errorf("expand /32 = %v, %v", got, err)
	}
	if _, err = ExpandIPv4Prefix("fd00::/64"); err == nil {
		t.Error("expand of an IPv6 prefix succeeded")
	}
}

func ptr[T any](v T) *T { return &v }
