package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"sort"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/protobuf/proto"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The `[fnn]` section of Core's config and what GetManagedHostNetworkConfig
// does with it for a host on the admin network.
//
// Ported: the admin VPC (`fnn.admin_vpc`) on a host without an instance, with
// `fnn.use_vpc_vrf_loopback` off. Not ported, answered with Unimplemented:
// the VPC/VRF loopback of the admin VPC (`use_vpc_vrf_loopback = true`:
// crates/api-core/src/vpc_dpu_loopback.rs RenderLoopbacks::address) and the
// FNN null routes of a site with `site_fabric_null_routes`
// (handlers::site_prefix::validate_explicit_null_route_coverage).

// RouteTargetConfig is model::vpc::routing_profile::RouteTargetConfig
// (crates/api-model/src/vpc/routing_profile.rs:29).
type RouteTargetConfig struct {
	Asn     uint32
	Vni     *uint32
	VniSelf bool
}

// Validate is RouteTargetConfig::validate (routing_profile.rs:70).
func (t RouteTargetConfig) Validate() error {
	// Each route target must have exactly one local-administrator source.
	if t.VniSelf && t.Vni != nil {
		return errors.New("route target cannot specify both vni and vni_self")
	}
	var local uint32
	if t.Vni != nil {
		local = *t.Vni
	}
	// A four-byte ASN leaves only two bytes for the local administrator.
	if !t.VniSelf && t.Asn > 0xffff && local > 0xffff {
		return fmt.Errorf("route target ASN %d and local administrator %d cannot both exceed 65535", t.Asn, local)
	}
	return nil
}

// Resolve is RouteTargetConfig::resolve (routing_profile.rs:91): the
// concrete target, with a present `vni` and `vni_self` false.
func (t RouteTargetConfig) Resolve(vpcVni *uint32) (RouteTargetConfig, error) {
	if err := t.Validate(); err != nil {
		return RouteTargetConfig{}, err
	}
	var vni uint32
	switch {
	case t.VniSelf:
		if vpcVni == nil {
			return RouteTargetConfig{}, errors.New("route target with vni_self requires a VPC VNI")
		}
		vni = *vpcVni
	case t.Vni != nil:
		vni = *t.Vni
	}
	resolved := RouteTargetConfig{Asn: t.Asn, Vni: &vni}
	if err := resolved.Validate(); err != nil {
		return RouteTargetConfig{}, err
	}
	return resolved, nil
}

// fnnRouteTargetProto is `From<RouteTargetConfig> for rpc::common::RouteTarget`
// (crates/rpc/src/model/vpc.rs:121).
func fnnRouteTargetProto(t RouteTargetConfig) *pb.RouteTarget {
	out := &pb.RouteTarget{Asn: t.Asn, VniSelf: t.VniSelf}
	if t.Vni != nil {
		out.Vni = ptrTo(*t.Vni)
	}
	return out
}

// The values of ExportPrefixMatchType
// (crates/network/src/virtualization/route_targets.rs:27).
const (
	ExportPrefixMatchGe    = "ge"
	ExportPrefixMatchLe    = "le"
	ExportPrefixMatchExact = "exact"
)

// fnnPrefixRouteTargetPairsMax is PREFIX_ROUTE_TARGET_PAIRS_MAX.
const fnnPrefixRouteTargetPairsMax = 256

// PrefixRouteTargetConfig is PrefixRouteTargetConfig<RouteTargetConfig>
// (route_targets.rs:43).
type PrefixRouteTargetConfig struct {
	// Prefix may carry host bits; conversion clears them.
	Prefix netip.Prefix
	// MatchType is ExportPrefixMatchGe (the default), Le or Exact.
	MatchType       string
	MaxPrefixLength *uint32
	RouteTargets    []RouteTargetConfig
}

// validate is PrefixRouteTargetConfig::validate (route_targets.rs:83).
func (e PrefixRouteTargetConfig) validate() error {
	if len(e.RouteTargets) == 0 {
		return errors.New("route_targets must contain at least one route target")
	}
	// Reject ignored maxima so a typo cannot silently widen an export policy.
	if e.MatchType != ExportPrefixMatchLe && e.MaxPrefixLength != nil {
		return errors.New("max_prefix_length is only accepted with match_type = le")
	}
	prefixLength := uint32(e.Prefix.Bits())
	addressWidth := uint32(e.Prefix.Addr().BitLen())
	maximum := addressWidth
	switch e.MatchType {
	case ExportPrefixMatchExact:
		maximum = prefixLength
	case ExportPrefixMatchLe:
		if e.MaxPrefixLength != nil {
			maximum = *e.MaxPrefixLength
		}
	}
	if maximum < prefixLength || maximum > addressWidth {
		return fmt.Errorf("max_prefix_length %d must be between %d and %d", maximum, prefixLength, addressWidth)
	}
	return nil
}

// fnnValidatePrefixRouteTargets is PrefixRouteTargetConfig::validate_entries
// (route_targets.rs:118).
func fnnValidatePrefixRouteTargets(entries []PrefixRouteTargetConfig) error {
	pairs := 0
	for _, entry := range entries {
		if err := entry.validate(); err != nil {
			return err
		}
		// Count repeated configured pairs so grouping cannot bypass the limit.
		pairs += len(entry.RouteTargets)
		if pairs > fnnPrefixRouteTargetPairsMax {
			return fmt.Errorf("route_targets_on_exports_by_prefix exceeds %d prefix/route-target pairs", fnnPrefixRouteTargetPairsMax)
		}
	}
	return nil
}

// PrefixFilterPolicyEntry is model::vpc::routing_profile::PrefixFilterPolicyEntry
// (routing_profile.rs:118). The prefix is kept as written, host bits included.
type PrefixFilterPolicyEntry struct {
	Prefix netip.Prefix
}

// FnnRoutingProfileConfig is FnnRoutingProfileConfig
// (crates/api-core/src/cfg/file.rs:3392). A nil slice or pointer is Core's
// `None`.
type FnnRoutingProfileConfig struct {
	RouteTargetImports             []RouteTargetConfig
	RouteTargetsOnExports          []RouteTargetConfig
	RouteTargetsOnExportsByPrefix  []PrefixRouteTargetConfig
	Internal                       *bool
	TenantPrefixOverlapEligible    bool
	LeakDefaultRouteFromUnderlay   *bool
	LeakTenantHostRoutesToUnderlay *bool
	TenantLeakCommunitiesAccepted  *bool
	AcceptedLeaksFromUnderlay      []PrefixFilterPolicyEntry
	AllowedAnycastPrefixes         []PrefixFilterPolicyEntry
	AccessTier                     *uint32
}

// ToRPC is FnnRoutingProfileConfig::to_rpc (cfg/file.rs:3644): the concrete
// routing profile of one VPC, its route targets resolved against the VPC's
// VNI.
func (p *FnnRoutingProfileConfig) ToRPC(vpcVni *uint32) (*pb.RoutingProfile, error) {
	if err := fnnValidatePrefixRouteTargets(p.RouteTargetsOnExportsByPrefix); err != nil {
		return nil, err
	}
	resolve := func(targets []RouteTargetConfig) ([]*pb.RouteTarget, error) {
		out := make([]*pb.RouteTarget, 0, len(targets))
		for _, target := range targets {
			resolved, err := target.Resolve(vpcVni)
			if err != nil {
				return nil, err
			}
			out = append(out, fnnRouteTargetProto(resolved))
		}
		return out, nil
	}
	out := &pb.RoutingProfile{
		RouteTargetsOnExportsByPrefix:  make([]*pb.PrefixRouteTarget, 0, len(p.RouteTargetsOnExportsByPrefix)),
		TenantLeakCommunitiesAccepted:  p.TenantLeakCommunitiesAccepted != nil && *p.TenantLeakCommunitiesAccepted,
		LeakDefaultRouteFromUnderlay:   p.LeakDefaultRouteFromUnderlay != nil && *p.LeakDefaultRouteFromUnderlay,
		LeakTenantHostRoutesToUnderlay: p.LeakTenantHostRoutesToUnderlay != nil && *p.LeakTenantHostRoutesToUnderlay,
		AcceptedLeaksFromUnderlay:      make([]*pb.PrefixFilterPolicyEntry, 0, len(p.AcceptedLeaksFromUnderlay)),
		AllowedAnycastPrefixes:         make([]*pb.PrefixFilterPolicyEntry, 0, len(p.AllowedAnycastPrefixes)),
	}
	for _, entry := range p.RouteTargetsOnExportsByPrefix {
		// Nested targets resolve with the same VPC context.
		targets, err := resolve(entry.RouteTargets)
		if err != nil {
			return nil, err
		}
		matchType := pb.ExportPrefixMatchType_EXPORT_PREFIX_MATCH_TYPE_GE
		switch entry.MatchType {
		case ExportPrefixMatchLe:
			matchType = pb.ExportPrefixMatchType_EXPORT_PREFIX_MATCH_TYPE_LE
		case ExportPrefixMatchExact:
			matchType = pb.ExportPrefixMatchType_EXPORT_PREFIX_MATCH_TYPE_EXACT
		}
		rpcEntry := &pb.PrefixRouteTarget{
			Prefix:       entry.Prefix.Masked().String(),
			MatchType:    matchType,
			RouteTargets: targets,
		}
		if entry.MaxPrefixLength != nil {
			rpcEntry.MaxPrefixLength = ptrTo(*entry.MaxPrefixLength)
		}
		out.RouteTargetsOnExportsByPrefix = append(out.RouteTargetsOnExportsByPrefix, rpcEntry)
	}
	for _, entry := range p.AcceptedLeaksFromUnderlay {
		out.AcceptedLeaksFromUnderlay = append(out.AcceptedLeaksFromUnderlay, &pb.PrefixFilterPolicyEntry{Prefix: entry.Prefix.String()})
	}
	for _, entry := range p.AllowedAnycastPrefixes {
		out.AllowedAnycastPrefixes = append(out.AllowedAnycastPrefixes, &pb.PrefixFilterPolicyEntry{Prefix: entry.Prefix.String()})
	}
	var err error
	if out.RouteTargetImports, err = resolve(p.RouteTargetImports); err != nil {
		return nil, err
	}
	if out.RouteTargetsOnExports, err = resolve(p.RouteTargetsOnExports); err != nil {
		return nil, err
	}
	return out, nil
}

// dpunetCloneRoutingProfile is the `clone()` of the admin interface's routing
// profile into the deprecated response field.
func dpunetCloneRoutingProfile(p *pb.RoutingProfile) *pb.RoutingProfile {
	if p == nil {
		return nil
	}
	return proto.Clone(p).(*pb.RoutingProfile)
}

// AdminFnnConfig is AdminFnnConfig (cfg/file.rs:3736).
type AdminFnnConfig struct {
	Enabled        bool
	L3Only         bool
	VpcVni         *uint32
	RoutingProfile FnnRoutingProfileConfig
}

// FnnConfig is FnnConfig (cfg/file.rs:3363).
type FnnConfig struct {
	AdminVpc                     *AdminFnnConfig
	CommonInternalRouteTarget    *RouteTargetConfig
	AdditionalRouteTargetImports []RouteTargetConfig
	// RoutingProfiles are the named profiles tenant VPCs select. Nothing
	// ported reads them: VPC creation and the routing-profile RPCs are not
	// ported.
	RoutingProfiles   map[string]FnnRoutingProfileConfig
	UseVpcVrfLoopback bool
}

// ValidateRouteTargets is FnnConfig::validate_route_targets
// (cfg/file.rs:3526), which Core runs while loading its config
// (cfg/load.rs:470). Rust walks `routing_profiles` in HashMap order; this
// port walks the names sorted.
func (c *FnnConfig) ValidateRouteTargets() error {
	validateProfile := func(path string, profile *FnnRoutingProfileConfig) error {
		for _, list := range []struct {
			field   string
			targets []RouteTargetConfig
		}{
			{"route_target_imports", profile.RouteTargetImports},
			{"route_targets_on_exports", profile.RouteTargetsOnExports},
		} {
			for i, target := range list.targets {
				if err := target.Validate(); err != nil {
					return fmt.Errorf("%s.%s[%d] is invalid: %w", path, list.field, i, err)
				}
			}
		}
		entries := profile.RouteTargetsOnExportsByPrefix
		if err := fnnValidatePrefixRouteTargets(entries); err != nil {
			return fmt.Errorf("%s.route_targets_on_exports_by_prefix is invalid: %w", path, err)
		}
		for i, entry := range entries {
			for j, target := range entry.RouteTargets {
				if err := target.Validate(); err != nil {
					return fmt.Errorf("%s.route_targets_on_exports_by_prefix[%d].route_targets[%d] is invalid: %w", path, i, j, err)
				}
			}
		}
		return nil
	}

	// Global targets have no VPC context and therefore accept literals only.
	if target := c.CommonInternalRouteTarget; target != nil {
		if _, err := target.Resolve(nil); err != nil {
			return fmt.Errorf("fnn.common_internal_route_target is invalid: %w", err)
		}
	}
	for i, target := range c.AdditionalRouteTargetImports {
		if _, err := target.Resolve(nil); err != nil {
			return fmt.Errorf("fnn.additional_route_target_imports[%d] is invalid: %w", i, err)
		}
	}
	if admin := c.AdminVpc; admin != nil {
		if err := validateProfile("fnn.admin_vpc.routing_profile", &admin.RoutingProfile); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(c.RoutingProfiles))
	for name := range c.RoutingProfiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		profile := c.RoutingProfiles[name]
		if err := validateProfile("fnn.routing_profiles."+name, &profile); err != nil {
			return err
		}
	}
	return nil
}

// enabledAdminFnn is db_init::enabled_admin_fnn (db_init.rs:1017): the admin
// VPC config when `fnn.admin_vpc.enabled` is set.
func (s *Server) enabledAdminFnn() *AdminFnnConfig {
	if fnn := s.cfg.DpuNetwork.Fnn; fnn != nil && fnn.AdminVpc != nil && fnn.AdminVpc.Enabled {
		return fnn.AdminVpc
	}
	return nil
}

// dpunetAdminNetworkOptions is ethernet_virtualization::AdminNetworkOptions
// (ethernet_virtualization.rs:54).
type dpunetAdminNetworkOptions struct {
	FnnEnabled     bool
	L3Only         bool
	Booturl        *string
	RoutingProfile *FnnRoutingProfileConfig
}

// dpunetResolveSviIP is ethernet_virtualization::resolve_svi_ip
// (ethernet_virtualization.rs:201) with carbide_network get_svi_ip
// (crates/network/src/virtualization.rs:305) for an L2 segment of an FNN
// VPC: the prefix's SVI address with the prefix's length.
func dpunetResolveSviIP(prefix *netPrefix, fieldName string) (*string, error) {
	if prefix == nil {
		return nil, nil
	}
	if prefix.SviIP == nil {
		return nil, internalf("failed to configure FlatInterfaceConfig.%s: SVI IP is not allocated", fieldName)
	}
	return ptrTo(netip.PrefixFrom(*prefix.SviIP, prefix.Prefix.Bits()).String()), nil
}

// dpunetVpcVniSQL is vpc::find_by(IdColumn) (crates/api-db/src/vpc.rs:237).
const dpunetVpcVniSQL = "SELECT " + admvpcColumns + " FROM vpcs WHERE id=$1 AND deleted IS NULL"

// dpunetAdminVpcVni is the FNN branch of admin_network
// (ethernet_virtualization.rs:591): the VNI of the VPC the admin segment is
// attached to.
func dpunetAdminVpcVni(ctx context.Context, tx *sql.Tx, segment *dpunetSegment) (uint32, error) {
	if segment.VpcID == nil {
		// if FNN is enabled, VPC must be created and updated in admin_segment.
		return 0, internalf("admin VPC is not attached to admin segment")
	}
	vpcs, err := admvpcScan(tx.QueryContext(ctx, dpunetVpcVniSQL, *segment.VpcID))
	if err != nil {
		return 0, dbErr(err)
	}
	if len(vpcs) == 0 {
		return 0, coreStatus(&findOneNoResultsError{id: *segment.VpcID})
	}
	vni := vpcs[0].StatusVni
	if vni == nil {
		return 0, internalf("admin VPC is not found with id: %s", *segment.VpcID)
	}
	if *vni < 0 {
		return 0, internalf("admin VPC %s has a negative allocated VNI", *segment.VpcID)
	}
	return uint32(*vni), nil
}

// dpunetAdminIPv6 is the IPv6 part of admin_network with FNN on
// (ethernet_virtualization.rs:546): the interface config and the segment
// prefix, present only when the host address, the SVI address and the prefix
// form a complete, distinct role set.
func dpunetAdminIPv6(segment *dpunetSegment, active *machinemodel.MachineInterfaceSnapshot) (*pb.FlatInterfaceIpv6Config, *string, error) {
	var prefix *netPrefix
	for i := range segment.Prefixes {
		if segment.Prefixes[i].Prefix.Addr().Is6() {
			prefix = &segment.Prefixes[i]
			break
		}
	}
	var address *netip.Addr
	for i := range active.Addresses {
		if a := active.Addresses[i].Addr; a.Is6() {
			address = &a
			break
		}
	}
	if prefix == nil || address == nil || prefix.SviIP == nil {
		return nil, nil, nil
	}
	network := prefix.Prefix.Masked().Addr()
	svi := *prefix.SviIP
	if !prefix.Prefix.Contains(*address) || !prefix.Prefix.Contains(svi) || *address == svi || *address == network || svi == network {
		return nil, nil, nil
	}
	sviIP, err := dpunetResolveSviIP(prefix, "svi_ip_v6")
	if err != nil {
		return nil, nil, err
	}
	return &pb.FlatInterfaceIpv6Config{
		Ip:              address.String(),
		InterfacePrefix: netip.PrefixFrom(*address, 128).String(),
		SviIp:           sviIP,
	}, ptrTo(prefix.Prefix.String()), nil
}

// dpunetInterfaceAddressConfigs is
// ethernet_virtualization::interface_address_configs
// (ethernet_virtualization.rs:321) without a tenant VRF loopback: the
// family-neutral mirror of the deprecated family-specific fields, IPv4 first.
func dpunetInterfaceAddressConfigs(cfg *pb.FlatInterfaceConfig, ipv6SegmentPrefix *string) []*pb.InterfaceAddressConfig {
	addresses := make([]*pb.InterfaceAddressConfig, 0, 2)
	if cfg.Gateway != nil || cfg.Ip != nil || cfg.InterfacePrefix != nil || cfg.Prefix != nil || cfg.SviIp != nil {
		addresses = append(addresses, &pb.InterfaceAddressConfig{
			AddressFamily:   pb.AddressFamily_ADDRESS_FAMILY_V4,
			Ip:              cfg.GetIp(),
			InterfacePrefix: cfg.GetInterfacePrefix(),
			Prefix:          cfg.GetPrefix(),
			Gateway:         cfg.Gateway,
			SviIp:           cfg.SviIp,
		})
	}
	if v6 := cfg.Ipv6InterfaceConfig; v6 != nil {
		entry := &pb.InterfaceAddressConfig{
			AddressFamily:   pb.AddressFamily_ADDRESS_FAMILY_V6,
			Ip:              v6.Ip,
			InterfacePrefix: v6.InterfacePrefix,
			SviIp:           v6.SviIp,
		}
		if ipv6SegmentPrefix != nil {
			entry.Prefix = *ipv6SegmentPrefix
		}
		addresses = append(addresses, entry)
	}
	return addresses
}

// dpunetOperatorRootsSQL is
// site_prefix::find_operator_managed_prefixes_with_retained_vpc_prefixes
// (crates/api-db/src/site_prefix.rs:707, find_retained_operator_prefixes
// without a site prefix id). $1 is SitePrefixAuthority::OperatorManaged, $2
// and $4, $5 SitePrefixLifecycleState::Ready, $3 Deleting.
const dpunetOperatorRootsSQL = `
        -- Keep routing coverage through soft deletion; either kind of child can
        -- still supply tenant routes until its owning row is physically deleted.
        SELECT site_prefix.prefix
        FROM site_prefixes AS site_prefix
        WHERE site_prefix.authority = $1 AND site_prefix.lifecycle_state IN ($2, $3)
        AND (
              EXISTS (
                  SELECT 1
                  FROM network_vpc_prefixes AS vpc_prefix
                  -- Exact lineage takes precedence over geometric containment.
                  WHERE vpc_prefix.site_prefix_id = site_prefix.id
                     OR (
                         -- Legacy rows lack lineage, so retain every containing
                         -- operator root without guessing between nested roots.
                         vpc_prefix.site_prefix_id IS NULL
                         AND site_prefix.prefix >>= vpc_prefix.prefix
                     )
              )
              OR EXISTS (
                  -- Direct tenant segments have no VpcPrefix parent. Keep their
                  -- coverage while draining, but exclude infrastructure segments.
                  SELECT 1
                  FROM network_prefixes AS network_prefix
                  JOIN network_segments AS network_segment
                    ON network_segment.id = network_prefix.segment_id
                  WHERE network_prefix.vpc_prefix_id IS NULL
                    AND network_segment.vpc_id IS NOT NULL
                    AND site_prefix.prefix >>= network_prefix.prefix
                    -- Ready operator coverage can replace a retired root for a
                    -- direct prefix, which has no exact parent to preserve.
                    AND (site_prefix.lifecycle_state = $4
                        OR NOT EXISTS (
                            SELECT 1 FROM site_prefixes AS ready_root
                            WHERE ready_root.authority = site_prefix.authority
                              AND ready_root.lifecycle_state = $5
                              AND ready_root.prefix >>= network_prefix.prefix
                        )
                    )
              )
          )
        ORDER BY site_prefix.prefix
        `

// dpunetRetainedNullRoutes is handlers::site_prefix::retained_null_routes
// (crates/api-core/src/handlers/site_prefix.rs:129) on a site without
// `site_fabric_null_routes`, with
// CarbideConfig::resolved_site_fabric_null_routes (cfg/file.rs:1536): the
// minimal union of the site fabric prefixes, the retained operator roots and
// the tenant roots, ordered by their text.
func (s *Server) dpunetRetainedNullRoutes(ctx context.Context, q querier, tenantRoots []netip.Prefix) ([]string, error) {
	if s.cfg.DpuNetwork.SiteFabricNullRoutesSet {
		return nil, unimplemented("GetManagedHostNetworkConfig: FNN null routes with site_fabric_null_routes configured are not ported")
	}
	rows, err := q.QueryContext(ctx, dpunetOperatorRootsSQL, "operator_managed", "ready", "deleting", "ready", "ready")
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	prefixes := append([]netip.Prefix{}, s.cfg.DpuNetwork.SiteFabricPrefixes...)
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, dbErr(err)
		}
		p, err := netip.ParsePrefix(text)
		if err != nil {
			return nil, dbErr(fmt.Errorf("site prefix %q from database: %w", text, err))
		}
		prefixes = append(prefixes, p)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	prefixes = append(prefixes, tenantRoots...)
	items := dpunetStrings(dpunetCompactPrefixes(prefixes))
	sort.Strings(items)
	return items, nil
}
