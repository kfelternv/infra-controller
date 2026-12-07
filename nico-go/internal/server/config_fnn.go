package server

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
)

// The `[fnn]` section of Core's config file
// (crates/api-core/src/cfg/file.rs:3363-3760). Every struct is
// `deny_unknown_fields` in Core; LoadConfig's DisallowUnknownFields gives the
// same rejection here.
//
// Ported and acted on: `fnn.admin_vpc` (startup seeding of the admin VPC and
// the admin interface of GetManagedHostNetworkConfig),
// `fnn.common_internal_route_target` and
// `fnn.additional_route_target_imports` (GetManagedHostNetworkConfig).
// Accepted, validated and recorded only: `fnn.routing_profiles`, which Core
// reads for tenant VPCs. Failing fast: see fnnUnported.

// FnnConfig is cfg::file::FnnConfig.
type FnnConfig struct {
	AdminVpc                     *AdminFnnConfig                    `json:"admin_vpc"`
	CommonInternalRouteTarget    *RouteTargetConfig                 `json:"common_internal_route_target"`
	AdditionalRouteTargetImports []RouteTargetConfig                `json:"additional_route_target_imports"`
	RoutingProfiles              map[string]FnnRoutingProfileConfig `json:"routing_profiles"`
	UseVpcVrfLoopback            bool                               `json:"use_vpc_vrf_loopback"`
}

// AdminFnnConfig is cfg::file::AdminFnnConfig. `enabled` has no serde
// default: a section without it does not parse.
type AdminFnnConfig struct {
	Enabled        *bool                   `json:"enabled"`
	L3Only         bool                    `json:"l3_only"`
	VpcVni         *uint32                 `json:"vpc_vni"`
	RoutingProfile FnnRoutingProfileConfig `json:"routing_profile"`
}

// FnnRoutingProfileConfig is cfg::file::FnnRoutingProfileConfig. A nil
// pointer is Core's None.
type FnnRoutingProfileConfig struct {
	RouteTargetImports             *[]RouteTargetConfig       `json:"route_target_imports"`
	RouteTargetsOnExports          *[]RouteTargetConfig       `json:"route_targets_on_exports"`
	RouteTargetsOnExportsByPrefix  *[]PrefixRouteTargetConfig `json:"route_targets_on_exports_by_prefix"`
	Internal                       *bool                      `json:"internal"`
	TenantPrefixOverlapEligible    bool                       `json:"tenant_prefix_overlap_eligible"`
	LeakDefaultRouteFromUnderlay   *bool                      `json:"leak_default_route_from_underlay"`
	LeakTenantHostRoutesToUnderlay *bool                      `json:"leak_tenant_host_routes_to_underlay"`
	TenantLeakCommunitiesAccepted  *bool                      `json:"tenant_leak_communities_accepted"`
	AcceptedLeaksFromUnderlay      *[]PrefixFilterPolicyEntry `json:"accepted_leaks_from_underlay"`
	AllowedAnycastPrefixes         *[]PrefixFilterPolicyEntry `json:"allowed_anycast_prefixes"`
	AccessTier                     *uint32                    `json:"access_tier"`
}

// RouteTargetConfig is cfg::file::RouteTargetConfig.
type RouteTargetConfig struct {
	Asn     uint32  `json:"asn"`
	Vni     *uint32 `json:"vni"`
	VniSelf bool    `json:"vni_self"`
}

// PrefixRouteTargetConfig is cfg::file::PrefixRouteTargetConfig. `prefix` and
// `route_targets` have no serde default.
type PrefixRouteTargetConfig struct {
	Prefix          *string              `json:"prefix"`
	MatchType       *string              `json:"match_type"`
	MaxPrefixLength *uint32              `json:"max_prefix_length"`
	RouteTargets    *[]RouteTargetConfig `json:"route_targets"`
}

// PrefixFilterPolicyEntry is cfg::file::PrefixFilterPolicyEntry.
type PrefixFilterPolicyEntry struct {
	Prefix *string `json:"prefix"`
}

func (t RouteTargetConfig) core() core.RouteTargetConfig {
	return core.RouteTargetConfig{Asn: t.Asn, Vni: t.Vni, VniSelf: t.VniSelf}
}

func fnnRouteTargets(in *[]RouteTargetConfig) []core.RouteTargetConfig {
	if in == nil {
		return nil
	}
	out := make([]core.RouteTargetConfig, 0, len(*in))
	for _, t := range *in {
		out = append(out, t.core())
	}
	return out
}

// fnnParseIPNetwork reads an `ipnetwork::IpNetwork`: "address/length", or a
// bare address taken as a host prefix. Host bits are kept.
func fnnParseIPNetwork(key string, value *string) (netip.Prefix, error) {
	if value == nil {
		return netip.Prefix{}, fmt.Errorf("%s: missing field `prefix`", key)
	}
	if !strings.Contains(*value, "/") {
		addr, err := netip.ParseAddr(*value)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%s.prefix: %w", key, err)
		}
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	prefix, err := netip.ParsePrefix(*value)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%s.prefix: %w", key, err)
	}
	return prefix, nil
}

func fnnPrefixFilters(key string, in *[]PrefixFilterPolicyEntry) ([]core.PrefixFilterPolicyEntry, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]core.PrefixFilterPolicyEntry, 0, len(*in))
	for i, e := range *in {
		prefix, err := fnnParseIPNetwork(fmt.Sprintf("%s[%d]", key, i), e.Prefix)
		if err != nil {
			return nil, err
		}
		out = append(out, core.PrefixFilterPolicyEntry{Prefix: prefix})
	}
	return out, nil
}

func (p FnnRoutingProfileConfig) core(path string) (core.FnnRoutingProfileConfig, error) {
	out := core.FnnRoutingProfileConfig{
		RouteTargetImports:             fnnRouteTargets(p.RouteTargetImports),
		RouteTargetsOnExports:          fnnRouteTargets(p.RouteTargetsOnExports),
		Internal:                       p.Internal,
		TenantPrefixOverlapEligible:    p.TenantPrefixOverlapEligible,
		LeakDefaultRouteFromUnderlay:   p.LeakDefaultRouteFromUnderlay,
		LeakTenantHostRoutesToUnderlay: p.LeakTenantHostRoutesToUnderlay,
		TenantLeakCommunitiesAccepted:  p.TenantLeakCommunitiesAccepted,
		AccessTier:                     p.AccessTier,
	}
	var err error
	if out.AcceptedLeaksFromUnderlay, err = fnnPrefixFilters(path+".accepted_leaks_from_underlay", p.AcceptedLeaksFromUnderlay); err != nil {
		return out, err
	}
	if out.AllowedAnycastPrefixes, err = fnnPrefixFilters(path+".allowed_anycast_prefixes", p.AllowedAnycastPrefixes); err != nil {
		return out, err
	}
	if p.RouteTargetsOnExportsByPrefix != nil {
		out.RouteTargetsOnExportsByPrefix = make([]core.PrefixRouteTargetConfig, 0, len(*p.RouteTargetsOnExportsByPrefix))
		for i, e := range *p.RouteTargetsOnExportsByPrefix {
			key := fmt.Sprintf("%s.route_targets_on_exports_by_prefix[%d]", path, i)
			// `prefix` is an ipnet::IpNet: the length is required.
			if e.Prefix == nil {
				return out, fmt.Errorf("%s: missing field `prefix`", key)
			}
			prefix, err := netip.ParsePrefix(*e.Prefix)
			if err != nil {
				return out, fmt.Errorf("%s.prefix: %w", key, err)
			}
			if e.RouteTargets == nil {
				return out, fmt.Errorf("%s: missing field `route_targets`", key)
			}
			// ExportPrefixMatchType: `ge` (the default), `le`, `exact`.
			match := core.ExportPrefixMatchGe
			if e.MatchType != nil {
				switch *e.MatchType {
				case core.ExportPrefixMatchGe, core.ExportPrefixMatchLe, core.ExportPrefixMatchExact:
					match = *e.MatchType
				default:
					return out, fmt.Errorf("%s.match_type: unknown variant `%s`, expected one of `ge`, `le`, `exact`", key, *e.MatchType)
				}
			}
			out.RouteTargetsOnExportsByPrefix = append(out.RouteTargetsOnExportsByPrefix, core.PrefixRouteTargetConfig{
				Prefix:          prefix,
				MatchType:       match,
				MaxPrefixLength: e.MaxPrefixLength,
				RouteTargets:    fnnRouteTargets(e.RouteTargets),
			})
		}
	}
	return out, nil
}

// fnnCoreConfig is the `[fnn]` section in the Forge server's form, after
// FnnConfig::validate_route_targets (cfg/load.rs:470). nil without the
// section.
func (c *Config) fnnCoreConfig() (*core.FnnConfig, error) {
	if c.Fnn == nil {
		return nil, nil
	}
	out := &core.FnnConfig{
		UseVpcVrfLoopback: c.Fnn.UseVpcVrfLoopback,
		RoutingProfiles:   map[string]core.FnnRoutingProfileConfig{},
	}
	if admin := c.Fnn.AdminVpc; admin != nil {
		if admin.Enabled == nil {
			return nil, errors.New("fnn.admin_vpc: missing field `enabled`")
		}
		profile, err := admin.RoutingProfile.core("fnn.admin_vpc.routing_profile")
		if err != nil {
			return nil, err
		}
		out.AdminVpc = &core.AdminFnnConfig{
			Enabled:        *admin.Enabled,
			L3Only:         admin.L3Only,
			VpcVni:         admin.VpcVni,
			RoutingProfile: profile,
		}
	}
	if t := c.Fnn.CommonInternalRouteTarget; t != nil {
		target := t.core()
		out.CommonInternalRouteTarget = &target
	}
	for _, t := range c.Fnn.AdditionalRouteTargetImports {
		out.AdditionalRouteTargetImports = append(out.AdditionalRouteTargetImports, t.core())
	}
	names := make([]string, 0, len(c.Fnn.RoutingProfiles))
	for name := range c.Fnn.RoutingProfiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		profile, err := c.Fnn.RoutingProfiles[name].core("fnn.routing_profiles." + name)
		if err != nil {
			return nil, err
		}
		out.RoutingProfiles[name] = profile
	}
	if err := out.ValidateRouteTargets(); err != nil {
		return nil, err
	}
	return out, nil
}

// fnnUnported names the `[fnn]` settings Core would act on while taking a
// machine from discovery to Ready without tenants, and that this port does
// not carry. Settings only tenant VPCs read (`fnn.routing_profiles`) are
// accepted and recorded.
func (c *Config) fnnUnported() error {
	if !c.adminFnnEnabled() {
		return nil
	}
	if c.Fnn.UseVpcVrfLoopback {
		return errors.New("config key fnn.use_vpc_vrf_loopback enables VPC VRF loopback allocation for the admin VPC, " +
			"which is not ported (Rust: crates/api-core/src/vpc_dpu_loopback.rs:RenderLoopbacks::address)")
	}
	if c.SiteFabricNullRoutes != nil {
		return errors.New("config key site_fabric_null_routes with fnn.admin_vpc.enabled enables retained null routes on FNN DPUs, " +
			"which is not ported (Rust: crates/api-core/src/handlers/site_prefix.rs:retained_null_routes)")
	}
	return nil
}
