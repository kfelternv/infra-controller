package server

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
)

func fnnTestLoad(t *testing.T, fnn string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"fnn": `+fnn+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

// The `[fnn]` section of the scale site config
// (helm-prereqs/values/nico-core-10k-hosts.yaml), with every other key Core
// accepts added.
const fnnTestScale = `{
  "admin_vpc": {
    "enabled": true,
    "l3_only": true,
    "vpc_vni": 61325,
    "routing_profile": {
      "internal": true,
      "route_target_imports": [{"asn": 4266030000, "vni": 10}, {"asn": 4266030000, "vni": 101}, {"asn": 4266030000, "vni": 50100}],
      "route_targets_on_exports": [{"asn": 4266030000, "vni": 50400}]
    }
  },
  "common_internal_route_target": {"asn": 65000, "vni": 50200},
  "additional_route_target_imports": [{"asn": 65001, "vni": 7}],
  "use_vpc_vrf_loopback": false,
  "routing_profiles": {
    "EXTERNAL": {
      "internal": false,
      "tenant_prefix_overlap_eligible": true,
      "leak_default_route_from_underlay": true,
      "leak_tenant_host_routes_to_underlay": false,
      "tenant_leak_communities_accepted": true,
      "accepted_leaks_from_underlay": [{"prefix": "10.1.2.3/8"}],
      "allowed_anycast_prefixes": [{"prefix": "192.0.2.1"}],
      "access_tier": 2,
      "route_target_imports": [{"asn": 4266030000, "vni": 50100}],
      "route_targets_on_exports_by_prefix": [
        {"prefix": "10.0.0.0/8", "match_type": "le", "max_prefix_length": 24, "route_targets": [{"asn": 65000, "vni": 9}]},
        {"prefix": "2001:db8::/32", "route_targets": [{"asn": 65000, "vni_self": true}]}
      ]
    }
  }
}`

func TestFnnConfigParity(t *testing.T) {
	cfg, err := fnnTestLoad(t, fnnTestScale)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.adminFnnEnabled() {
		t.Error("adminFnnEnabled = false")
	}
	if err := cfg.fnnUnported(); err != nil {
		t.Errorf("fnnUnported: %v", err)
	}
	coreConfig, err := cfg.coreConfig("test")
	if err != nil {
		t.Fatal(err)
	}
	u := func(v uint32) *uint32 { return &v }
	b := func(v bool) *bool { return &v }
	target := func(asn, vni uint32) core.RouteTargetConfig { return core.RouteTargetConfig{Asn: asn, Vni: u(vni)} }
	want := &core.FnnConfig{
		AdminVpc: &core.AdminFnnConfig{Enabled: true, L3Only: true, VpcVni: u(61325), RoutingProfile: core.FnnRoutingProfileConfig{
			Internal:              b(true),
			RouteTargetImports:    []core.RouteTargetConfig{target(4266030000, 10), target(4266030000, 101), target(4266030000, 50100)},
			RouteTargetsOnExports: []core.RouteTargetConfig{target(4266030000, 50400)},
		}},
		CommonInternalRouteTarget:    &core.RouteTargetConfig{Asn: 65000, Vni: u(50200)},
		AdditionalRouteTargetImports: []core.RouteTargetConfig{target(65001, 7)},
		RoutingProfiles: map[string]core.FnnRoutingProfileConfig{"EXTERNAL": {
			Internal:                       b(false),
			TenantPrefixOverlapEligible:    true,
			LeakDefaultRouteFromUnderlay:   b(true),
			LeakTenantHostRoutesToUnderlay: b(false),
			TenantLeakCommunitiesAccepted:  b(true),
			// Host bits and a bare address are kept as written (ipnetwork::IpNetwork).
			AcceptedLeaksFromUnderlay: []core.PrefixFilterPolicyEntry{{Prefix: mustPrefix(t, "10.1.2.3/8")}},
			AllowedAnycastPrefixes:    []core.PrefixFilterPolicyEntry{{Prefix: mustPrefix(t, "192.0.2.1/32")}},
			AccessTier:                u(2),
			RouteTargetImports:        []core.RouteTargetConfig{target(4266030000, 50100)},
			RouteTargetsOnExportsByPrefix: []core.PrefixRouteTargetConfig{
				{Prefix: mustPrefix(t, "10.0.0.0/8"), MatchType: core.ExportPrefixMatchLe, MaxPrefixLength: u(24), RouteTargets: []core.RouteTargetConfig{target(65000, 9)}},
				{Prefix: mustPrefix(t, "2001:db8::/32"), MatchType: core.ExportPrefixMatchGe, RouteTargets: []core.RouteTargetConfig{{Asn: 65000, VniSelf: true}}},
			},
		}},
	}
	if got := coreConfig.DpuNetwork.Fnn; !reflect.DeepEqual(got, want) {
		t.Errorf("core FNN config:\n got %+v\nwant %+v", got, want)
	}
	if coreConfig.DpuNetwork.SiteFabricNullRoutesSet {
		t.Error("SiteFabricNullRoutesSet without site_fabric_null_routes")
	}
	seed, err := cfg.initialNetworkConfig()
	if err != nil || !seed.AdminFnnEnabled || !coreConfig.Discovery.FnnAdminVpcEnabled {
		t.Errorf("admin FNN gates: seeding %v discovery %v, %v", seed.AdminFnnEnabled, coreConfig.Discovery.FnnAdminVpcEnabled, err)
	}

	// No section, and a disabled admin VPC: nothing is enabled.
	for _, fnn := range []string{`null`, `{}`, `{"admin_vpc": {"enabled": false, "vpc_vni": 61325}}`} {
		cfg, err := fnnTestLoad(t, fnn)
		if err != nil {
			t.Fatalf("%s: %v", fnn, err)
		}
		coreConfig, err := cfg.coreConfig("test")
		if err != nil || cfg.adminFnnEnabled() || cfg.fnnUnported() != nil {
			t.Errorf("%s: enabled %v unported %v, %v", fnn, cfg.adminFnnEnabled(), cfg.fnnUnported(), err)
		}
		if (fnn == `null`) != (coreConfig.DpuNetwork.Fnn == nil) {
			t.Errorf("%s: core FNN config %+v", fnn, coreConfig.DpuNetwork.Fnn)
		}
	}
}

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFnnConfigRejections(t *testing.T) {
	// Unknown keys at every level are rejected when the file is read.
	for _, fnn := range []string{
		`{"admin_vpcs": {}}`,
		`{"admin_vpc": {"enabled": true, "vni": 1}}`,
		`{"admin_vpc": {"enabled": true, "routing_profile": {"route_target_import": []}}}`,
		`{"common_internal_route_target": {"asn": 1, "vni": 2, "self": true}}`,
		`{"routing_profiles": {"P": {"route_targets_on_exports_by_prefix": [{"prefix": "10.0.0.0/8", "route_targets": [], "match": "le"}]}}}`,
		`{"routing_profiles": {"P": {"allowed_anycast_prefixes": [{"prefix": "10.0.0.0/8", "le": 24}]}}}`,
	} {
		if _, err := fnnTestLoad(t, fnn); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: %v, want an unknown field error", fnn, err)
		}
	}
	// Values Core's types do not hold.
	for _, fnn := range []string{
		`{"admin_vpc": {"enabled": true, "vpc_vni": -1}}`,
		`{"admin_vpc": {"enabled": true, "vpc_vni": 4294967296}}`,
		`{"admin_vpc": {"enabled": "yes"}}`,
	} {
		if _, err := fnnTestLoad(t, fnn); err == nil {
			t.Errorf("%s: accepted", fnn)
		}
	}

	// Rejected when the config is built: required keys, value syntax and
	// FnnConfig::validate_route_targets.
	for _, c := range []struct{ fnn, want string }{
		{`{"admin_vpc": {"vpc_vni": 61325}}`, "fnn.admin_vpc: missing field `enabled`"},
		{`{"routing_profiles": {"P": {"route_targets_on_exports_by_prefix": [{"route_targets": [{"asn": 1}]}]}}}`,
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix[0]: missing field `prefix`"},
		{`{"routing_profiles": {"P": {"route_targets_on_exports_by_prefix": [{"prefix": "10.0.0.0/8"}]}}}`,
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix[0]: missing field `route_targets`"},
		{`{"routing_profiles": {"P": {"route_targets_on_exports_by_prefix": [{"prefix": "10.0.0.0", "route_targets": []}]}}}`,
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix[0].prefix: "},
		{`{"routing_profiles": {"P": {"route_targets_on_exports_by_prefix": [{"prefix": "10.0.0.0/8", "match_type": "eq", "route_targets": []}]}}}`,
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix[0].match_type: unknown variant `eq`, expected one of `ge`, `le`, `exact`"},
		{`{"admin_vpc": {"enabled": true, "routing_profile": {"accepted_leaks_from_underlay": [{"prefix": "ten/8"}]}}}`,
			"fnn.admin_vpc.routing_profile.accepted_leaks_from_underlay[0].prefix: "},
		{`{"routing_profiles": {"P": {"allowed_anycast_prefixes": [{}]}}}`,
			"fnn.routing_profiles.P.allowed_anycast_prefixes[0]: missing field `prefix`"},
		{`{"common_internal_route_target": {"asn": 1, "vni": 2, "vni_self": true}}`,
			"fnn.common_internal_route_target is invalid: route target cannot specify both vni and vni_self"},
		{`{"additional_route_target_imports": [{"asn": 65001, "vni_self": true}]}`,
			"fnn.additional_route_target_imports[0] is invalid: route target with vni_self requires a VPC VNI"},
		{`{"admin_vpc": {"enabled": false, "routing_profile": {"route_targets_on_exports": [{"asn": 4266030000, "vni": 70000}]}}}`,
			"fnn.admin_vpc.routing_profile.route_targets_on_exports[0] is invalid: route target ASN 4266030000 and local administrator 70000 cannot both exceed 65535"},
		{`{"routing_profiles": {"P": {"route_targets_on_exports_by_prefix": [{"prefix": "10.0.0.0/8", "max_prefix_length": 24, "route_targets": [{"asn": 1}]}]}}}`,
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix is invalid: max_prefix_length is only accepted with match_type = le"},
	} {
		cfg, err := fnnTestLoad(t, c.fnn)
		if err != nil {
			t.Errorf("%s: %v", c.fnn, err)
			continue
		}
		_, err = cfg.coreConfig("test")
		if err == nil || !strings.HasPrefix(err.Error(), c.want) || (!strings.HasSuffix(c.want, ": ") && err.Error() != c.want) {
			t.Errorf("%s: %v, want %s", c.fnn, err, c.want)
		}
	}
}

func TestFnnUnported(t *testing.T) {
	load := func(doc string) *Config {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for _, c := range []struct{ doc, want string }{
		{`{"fnn": {"admin_vpc": {"enabled": true, "vpc_vni": 61325}, "use_vpc_vrf_loopback": true}}`,
			"config key fnn.use_vpc_vrf_loopback enables VPC VRF loopback allocation for the admin VPC, which is not ported (Rust: crates/api-core/src/vpc_dpu_loopback.rs:RenderLoopbacks::address)"},
		{`{"fnn": {"admin_vpc": {"enabled": true, "vpc_vni": 61325}}, "site_fabric_null_routes": []}`,
			"config key site_fabric_null_routes with fnn.admin_vpc.enabled enables retained null routes on FNN DPUs, which is not ported (Rust: crates/api-core/src/handlers/site_prefix.rs:retained_null_routes)"},
		// Core does not read either setting on the admin network of a site without admin FNN.
		{`{"fnn": {"admin_vpc": {"enabled": false}, "use_vpc_vrf_loopback": true}, "site_fabric_null_routes": []}`, ""},
		{`{"fnn": {"use_vpc_vrf_loopback": true}}`, ""},
	} {
		err := load(c.doc).fnnUnported()
		if (c.want == "") != (err == nil) || (err != nil && err.Error() != c.want) {
			t.Errorf("%s: %v, want %q", c.doc, err, c.want)
		}
	}
}
