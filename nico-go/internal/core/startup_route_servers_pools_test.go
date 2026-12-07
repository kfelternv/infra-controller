package core

import (
	"context"
	"net/netip"
	"sort"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// TestReplaceConfigRouteServers: the configured route servers replace the
// stored config-file ones and leave the ones an admin added.
func TestReplaceConfigRouteServers(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	stored := func() []string {
		t.Helper()
		// Only this test's addresses: the package's tests share a database.
		rows, err := s.db.QueryContext(ctx, "SELECT host(address) || ' ' || source_type::text FROM route_servers"+
			" WHERE address << '192.0.2.0/24' OR address << '2001:db8::/32'")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(out)
		return out
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO route_servers (address, source_type) VALUES ('192.0.2.99', 'admin_api')"); err != nil {
		t.Fatal(err)
	}

	type want struct{ rows []string }
	tests := []struct {
		name      string
		addresses []string
		want      want
	}{
		{name: "two servers", addresses: []string{"192.0.2.1", "2001:db8::1"},
			want: want{rows: []string{"192.0.2.1 config_file", "192.0.2.99 admin_api", "2001:db8::1 config_file"}}},
		{name: "a different server replaces them", addresses: []string{"192.0.2.2"},
			want: want{rows: []string{"192.0.2.2 config_file", "192.0.2.99 admin_api"}}},
		{name: "no servers removes the configured ones", addresses: nil,
			want: want{rows: []string{"192.0.2.99 admin_api"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var addresses []netip.Addr
			for _, a := range tt.addresses {
				addresses = append(addresses, netip.MustParseAddr(a))
			}
			if err := s.ReplaceConfigRouteServers(ctx, addresses); err != nil {
				t.Fatalf("ReplaceConfigRouteServers: %v", err)
			}
			if got := stored(); strings.Join(got, ",") != strings.Join(tt.want.rows, ",") {
				t.Errorf("route_servers = %v, want %v", got, tt.want.rows)
			}
		})
	}
}

// TestCheckPoolsHaveFreeValues: a mandatory pool with no free value stops
// startup with Core's message; a pool with free values passes.
func TestCheckPoolsHaveFreeValues(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	pools := map[string]SeedResourcePoolDef{
		"cfg-test-pool": {Type: "integer", Ranges: []SeedResourcePoolRange{{Start: "10", End: "12"}}},
	}
	if err := s.DefineResourcePools(ctx, InitialNetworkConfig{Pools: pools}); err != nil {
		t.Fatalf("DefineResourcePools: %v", err)
	}
	if err := s.checkPoolsHaveFreeValues(ctx, []string{"cfg-test-pool"}); err != nil {
		t.Errorf("a pool with free values: %v", err)
	}
	err := s.checkPoolsHaveFreeValues(ctx, []string{"cfg-test-pool", "cfg-test-never-defined"})
	if want := "resource pool 'cfg-test-never-defined' missing or full. edit config file and restart"; err == nil || err.Error() != want {
		t.Errorf("a pool that was never defined: %v, want %q", err, want)
	}
	if got := strings.Join(commonMandatoryPools, ","); got != "lo-ip,vlan-id,vni,vpc-vni" {
		t.Errorf("mandatory pools = %s", got)
	}
}

// TestStoreInitialDpuAgentUpgradePolicy: the configured policy is stored
// only when no policy was ever stored.
func TestStoreInitialDpuAgentUpgradePolicy(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	before, found, err := machinedb.GetDpuAgentUpgradePolicy(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	first := machinemodel.AgentUpgradePolicyUpOnly
	if err := s.StoreInitialDpuAgentUpgradePolicy(ctx, &first); err != nil {
		t.Fatalf("StoreInitialDpuAgentUpgradePolicy: %v", err)
	}
	want := first
	if found {
		// Another test of this package stored one first.
		want = before
	}
	got, found, err := machinedb.GetDpuAgentUpgradePolicy(ctx, s.db)
	if err != nil || !found || got != want {
		t.Fatalf("stored policy = %q, %v, %v; want %q", got, found, err, want)
	}
	// A later start with another policy, or with none (Core's UpDown),
	// changes nothing.
	second := machinemodel.AgentUpgradePolicyOff
	for _, initial := range []*machinemodel.AgentUpgradePolicy{&second, nil} {
		if err := s.StoreInitialDpuAgentUpgradePolicy(ctx, initial); err != nil {
			t.Fatalf("StoreInitialDpuAgentUpgradePolicy: %v", err)
		}
		if got, _, err := machinedb.GetDpuAgentUpgradePolicy(ctx, s.db); err != nil || got != want {
			t.Errorf("stored policy after a later start = %q, %v; want %q", got, err, want)
		}
	}

	for value, wantPolicy := range map[string]machinemodel.AgentUpgradePolicy{
		"off": machinemodel.AgentUpgradePolicyOff, "up_only": machinemodel.AgentUpgradePolicyUpOnly, "up_down": machinemodel.AgentUpgradePolicyUpDown,
	} {
		if got, err := ParseAgentUpgradePolicyChoice(value); err != nil || got != wantPolicy {
			t.Errorf("ParseAgentUpgradePolicyChoice(%q) = %q, %v", value, got, err)
		}
	}
	if _, err := ParseAgentUpgradePolicyChoice("UpOnly"); err == nil {
		t.Errorf("ParseAgentUpgradePolicyChoice accepted a variant Core does not")
	}
}
