package core

import (
	"context"
	"strings"
	"testing"
)

// TestSeedIPv4Pools covers the Ipv4 arms of define_by_range and
// define_by_prefix (crates/api-db/src/resource_pool.rs:1325, :1398): a range
// is start inclusive, end exclusive; a prefix runs from the network address
// up to, not including, the broadcast address.
func TestSeedIPv4Pools(t *testing.T) {
	s := seedTestIsolatedServer(t)
	ctx := context.Background()
	manual := false
	cfg := InitialNetworkConfig{Pools: map[string]SeedResourcePoolDef{
		"lo-ip": {Type: "ipv4", Ranges: []SeedResourcePoolRange{
			{Start: "10.180.64.1", End: "10.180.64.4"},
			{Start: "10.180.65.255", End: "10.180.66.1", AutoAssign: &manual},
		}},
		"vpc-dpu-lo": {Type: "ipv4", Prefix: seedPtr("10.255.247.4/30")},
	}}
	if err := s.DefineResourcePools(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, value, value_type::text, state::text, auto_assign FROM resource_pool ORDER BY name, value::inet`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name, value, typ, state string
		var auto bool
		if err := rows.Scan(&name, &value, &typ, &state, &auto); err != nil {
			t.Fatal(err)
		}
		if typ != "ipv4" || state != `{"state": "free"}` {
			t.Errorf("pool row %s %s: %s %s", name, value, typ, state)
		}
		got = append(got, name+"="+value+map[bool]string{true: "", false: " manual"}[auto])
	}
	want := "lo-ip=10.180.64.1,lo-ip=10.180.64.2,lo-ip=10.180.64.3,lo-ip=10.180.65.255 manual,lo-ip=10.180.66.0 manual," +
		"vpc-dpu-lo=10.255.247.4,vpc-dpu-lo=10.255.247.5,vpc-dpu-lo=10.255.247.6"
	if strings.Join(got, ",") != want {
		t.Errorf("pool rows\n got %v\nwant %s", got, want)
	}
	var bindings string
	err = s.db.QueryRowContext(ctx, `SELECT string_agg(concat_ws('|', pool_name, value_domain, backend_kind), ',' ORDER BY pool_name) FROM resource_pool_binding`).Scan(&bindings)
	if err != nil || bindings != "lo-ip|ip_address|integrated,vpc-dpu-lo|ip_address|integrated" {
		t.Errorf("bindings %q, %v", bindings, err)
	}
}
