package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// GetManagedHostNetworkConfig: crates/api-core/src/handlers/dpu.rs:1296
// (get_managed_host_network_config), :509 (render_network_config) and
// crates/api-core/src/ethernet_virtualization.rs:404 (admin_network).
//
// Ported: a managed host without an instance, which is always on the admin
// network, without FNN or with FNN on the admin network (`fnn.admin_vpc`,
// see dpu_network_fnn.go). Not ported, answered with Unimplemented:
// a host with an instance (tenant interfaces, VPC, NSG, extension services,
// service interfaces, the nested Instance), the service-VPC slot inventory
// of a DPF-ingested host when `service_vpc_slot_count` is not zero, and the
// Astra config when ewethers and Astra are enabled.

// dpunetLockConfigSQL is tenant_prefix_overlap::lock_config
// (crates/api-db/src/tenant_prefix_overlap.rs:164).
const dpunetLockConfigSQL = "SELECT pg_advisory_xact_lock_shared(" +
	"hashtextextended('tenant_prefix_overlap:checks', 0))"

// dpunetAdminSegmentsSQL is network_segment::admin
// (crates/api-db/src/network_segment.rs:1293).
const dpunetAdminSegmentsSQL = segmentSnapshotSQL + " WHERE network_segment_type = 'admin' ORDER BY ns.id"

// dpunetTenantPrefixesSQL is site_prefix::find_tenant_prefixes
// (crates/api-db/src/site_prefix.rs:830). $1 is SitePrefixAuthority::TenantManaged.
const dpunetTenantPrefixesSQL = "SELECT DISTINCT prefix FROM site_prefixes WHERE authority = $1"

// dpunetRouteServersSQL is route_servers::get
// (crates/api-db/src/route_servers.rs:71).
const dpunetRouteServersSQL = "SELECT address, source_type FROM route_servers;"

// dpunetSegment is the part of model::network_segment::NetworkSegment the
// admin network config reads.
type dpunetSegment struct {
	ID          string
	SubdomainID *string
	VpcID       *string
	MTU         int32
	VlanID      *int16
	Vni         *int32
	Prefixes    []netPrefix
}

// dpunetAdminSegments is network_segment::admin: every admin segment; none
// at all is sqlx RowNotFound, a database error.
func dpunetAdminSegments(ctx context.Context, q querier) ([]dpunetSegment, error) {
	rows, err := q.QueryContext(ctx, dpunetAdminSegmentsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dpunetSegment
	for rows.Next() {
		var (
			seg                                   dpunetSegment
			name, segType, strategy, prefixes     string
			subdomain, vpc                        sql.NullString
			vlan                                  sql.NullInt16
			vni                                   sql.NullInt32
			version, state, stateVersion, outcome any
			stretch, slaac, created, updated, del any
		)
		if err := rows.Scan(&seg.ID, &name, &subdomain, &vpc, &seg.MTU, &version, &state, &stateVersion, &outcome,
			&vlan, &vni, &segType, &stretch, &strategy, &slaac, &created, &updated, &del, &prefixes); err != nil {
			return nil, err
		}
		seg.SubdomainID, seg.VpcID = strPtr(subdomain), strPtr(vpc)
		if vlan.Valid {
			seg.VlanID = &vlan.Int16
		}
		if vni.Valid {
			seg.Vni = &vni.Int32
		}
		var list []*prefixJSON
		if err := json.Unmarshal([]byte(prefixes), &list); err != nil {
			return nil, err
		}
		for _, j := range list {
			if j == nil {
				continue
			}
			p := netPrefix{ID: j.ID, SegmentID: j.SegmentID, NumReserved: j.NumReserved}
			if p.Prefix, err = netip.ParsePrefix(j.Prefix); err != nil {
				return nil, fmt.Errorf("network prefix %q from database: %w", j.Prefix, err)
			}
			if p.Gateway, err = optIP(j.Gateway); err != nil {
				return nil, err
			}
			if p.SviIP, err = optIP(j.SviIP); err != nil {
				return nil, err
			}
			seg.Prefixes = append(seg.Prefixes, p)
		}
		out = append(out, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, sql.ErrNoRows
	}
	return out, nil
}

// dpunetDomainName is dns::domain::find_by_uuid (deleted domains included):
// the domain's name, found false when there is no such row.
func dpunetDomainName(ctx context.Context, q seedQuerier, id string) (name string, found bool, err error) {
	domains, err := seedCollectDomains(q.QueryContext(ctx, `SELECT `+seedDomainColumns+` FROM domains WHERE id=$1`, id))
	if err != nil || len(domains) == 0 {
		return "", false, err
	}
	return domains[0].Name, true, nil
}

// dpunetAdminNetwork is ethernet_virtualization::admin_network
// (ethernet_virtualization.rs:404) without a VPC/VRF loopback: the admin
// interface config of the host and the id of the host interface attached to
// the DPU.
func dpunetAdminNetwork(ctx context.Context, tx *sql.Tx, snapshot *machinemodel.ManagedHostStateSnapshot, dpuID machinemodel.DpuMachineID, options dpunetAdminNetworkOptions) (*pb.FlatInterfaceConfig, string, error) {
	fnnEnabled := options.FnnEnabled
	adminSegments, err := dpunetAdminSegments(ctx, tx)
	if err != nil {
		return nil, "", dbErr(err)
	}
	isAdminSegment := func(id machinemodel.UUID) *dpunetSegment {
		for i := range adminSegments {
			if adminSegments[i].ID == string(id) {
				return &adminSegments[i]
			}
		}
		return nil
	}
	host := snapshot.HostSnapshot
	hostInterfaces := host.Row.Interfaces

	// The host interface attached to the requesting DPU, on an admin segment.
	var iface *machinemodel.MachineInterfaceSnapshot
	for i := range hostInterfaces {
		if attached := hostInterfaces[i].AttachedDpuMachineID; attached != nil && *attached == dpuID && isAdminSegment(hostInterfaces[i].SegmentID) != nil {
			iface = &hostInterfaces[i]
			break
		}
	}
	if iface == nil {
		return nil, "", invalidArg("no admin interface found attached on host: %s with dpu: %s", host.ID, dpuID)
	}

	// Address-bearing config comes from the host's primary admin interface.
	var active *machinemodel.MachineInterfaceSnapshot
	for i := range hostInterfaces {
		if hostInterfaces[i].PrimaryInterface && isAdminSegment(hostInterfaces[i].SegmentID) != nil {
			active = &hostInterfaces[i]
			break
		}
	}
	if active == nil {
		return nil, "", invalidArg("no primary admin interface found on host: %s", host.ID)
	}
	adminSegment := isAdminSegment(active.SegmentID)
	if adminSegment == nil {
		return nil, "", internalf("unknown primary admin segment `%s` attached on host: %s", active.SegmentID, host.ID)
	}

	// PrefixPair::from_segment_prefixes: the first IPv4 prefix.
	var prefix *netPrefix
	for i := range adminSegment.Prefixes {
		if adminSegment.Prefixes[i].Prefix.Addr().Is4() {
			prefix = &adminSegment.Prefixes[i]
			break
		}
	}
	if prefix == nil && !fnnEnabled {
		return nil, "", internalf("admin network segment '%s' has no IPv4 network prefix", adminSegment.ID)
	}

	domain := "unknowndomain"
	if adminSegment.SubdomainID != nil {
		name, found, err := dpunetDomainName(ctx, tx, *adminSegment.SubdomainID)
		if err != nil {
			return nil, "", err
		}
		if !found {
			return nil, "", notFound("domain", *adminSegment.SubdomainID)
		}
		domain = name
	}

	var address *netip.Addr
	if prefix != nil {
		for i := range active.Addresses {
			if a := active.Addresses[i].Addr; a.Is4() {
				address = &a
				break
			}
		}
		if address == nil {
			return nil, "", invalidArg("no IPv4 address found on primary host admin interface %s", active.ID)
		}
	}

	var sviIP *string
	if fnnEnabled {
		var err error
		if sviIP, err = dpunetResolveSviIP(prefix, "svi_ip"); err != nil {
			return nil, "", err
		}
	}

	// The agent installs the segment network address as the IPv6 VRR. Host,
	// SVI and VRR therefore have distinct in-prefix roles. Incomplete IPv6 is
	// left out only when a valid IPv4 admin response remains usable.
	var (
		ipv6Config        *pb.FlatInterfaceIpv6Config
		ipv6SegmentPrefix *string
	)
	if fnnEnabled {
		var err error
		if ipv6Config, ipv6SegmentPrefix, err = dpunetAdminIPv6(adminSegment, active); err != nil {
			return nil, "", err
		}
	}
	if address == nil && ipv6Config == nil {
		return nil, "", internalf("no complete IPv6 configuration found on primary host admin interface %s in segment %s",
			active.ID, adminSegment.ID)
	}

	var vpcVni uint32
	if fnnEnabled {
		var err error
		if vpcVni, err = dpunetAdminVpcVni(ctx, tx, adminSegment); err != nil {
			return nil, "", err
		}
		// RenderLoopbacks::address (vpc_dpu_loopback.rs:106) returns None
		// with `fnn.use_vpc_vrf_loopback` off: no tenant VRF loopback.
	}

	cfg := &pb.FlatInterfaceConfig{
		FunctionType:        pb.InterfaceFunctionType_PHYSICAL_FUNCTION,
		VpcVni:              vpcVni,
		VpcPrefixes:         []string{},
		Fqdn:                active.Hostname + "." + domain,
		Booturl:             options.Booturl,
		SviIp:               sviIP,
		IsL2Segment:         !(fnnEnabled && options.L3Only),
		Ipv6InterfaceConfig: ipv6Config,
	}
	if address != nil {
		// Admin host routes advertise one machine, not the containing segment.
		addressPrefix := netip.PrefixFrom(*address, 32).String()
		cfg.Ip = ptrTo(address.String())
		cfg.InterfacePrefix = &addressPrefix
		if fnnEnabled {
			cfg.VpcPrefixes = []string{addressPrefix}
		}
	}
	if adminSegment.VlanID != nil {
		// `vlan_id.unwrap_or_default() as u32`
		cfg.VlanId = uint32(int32(*adminSegment.VlanID))
	}
	if fnnEnabled && adminSegment.Vni != nil {
		// `vni.unwrap_or_default() as u32`
		cfg.Vni = uint32(*adminSegment.Vni)
	}
	if prefix != nil {
		cfg.Prefix = ptrTo(prefix.Prefix.String())
		if prefix.Gateway != nil {
			// NetworkPrefix::gateway_cidr: the gateway with the segment's
			// prefix length.
			cfg.Gateway = ptrTo(fmt.Sprintf("%s/%d", *prefix.Gateway, prefix.Prefix.Bits()))
		}
	}
	if adminSegment.MTU >= 0 {
		cfg.Mtu = ptrTo(uint32(adminSegment.MTU))
	}
	if options.RoutingProfile != nil {
		profile, err := options.RoutingProfile.ToRPC(&vpcVni)
		if err != nil {
			return nil, "", failedPrecondition("%s", err)
		}
		cfg.VpcRoutingProfile = profile
	}
	// interface_address_configs: the family-neutral mirror of the legacy
	// fields.
	cfg.Addresses = dpunetInterfaceAddressConfigs(cfg, ipv6SegmentPrefix)
	return cfg, string(iface.ID), nil
}

// dpunetCompactPrefixes is handlers::site_prefix::compact_prefixes: the
// prefixes with host bits cleared, deduplicated, with prefixes covered by
// another removed and sibling halves merged (carbide_network IpSet), in
// IpPrefix order: IPv4 before IPv6, then by address and prefix length.
func dpunetCompactPrefixes(prefixes []netip.Prefix) []netip.Prefix {
	set := map[netip.Prefix]struct{}{}
	for _, p := range prefixes {
		set[p.Masked()] = struct{}{}
	}
	for changed := true; changed; {
		changed = false
		for p := range set {
			// Covered by a shorter prefix in the set.
			covered := false
			for bits := p.Bits() - 1; bits >= 0 && !covered; bits-- {
				parent, _ := p.Addr().Prefix(bits)
				_, covered = set[parent]
			}
			if covered {
				delete(set, p)
				changed = true
				continue
			}
			if p.Bits() == 0 {
				continue
			}
			// Merge with the sibling half.
			parent, _ := p.Addr().Prefix(p.Bits() - 1)
			sibling := dpunetSiblingPrefix(p)
			if _, ok := set[sibling]; ok {
				delete(set, p)
				delete(set, sibling)
				set[parent] = struct{}{}
				changed = true
			}
		}
	}
	out := make([]netip.Prefix, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Addr().Is4() != b.Addr().Is4() {
			return a.Addr().Is4()
		}
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c < 0
		}
		return a.Bits() < b.Bits()
	})
	return out
}

// dpunetSiblingPrefix returns the other half of p's parent prefix.
func dpunetSiblingPrefix(p netip.Prefix) netip.Prefix {
	bytes := p.Addr().AsSlice()
	bit := p.Bits() - 1
	bytes[bit/8] ^= 1 << (7 - bit%8)
	addr, _ := netip.AddrFromSlice(bytes)
	return netip.PrefixFrom(addr, p.Bits())
}

// dpunetTenantPrefixes is site_prefix::find_tenant_prefixes.
func dpunetTenantPrefixes(ctx context.Context, q querier) ([]netip.Prefix, error) {
	rows, err := q.QueryContext(ctx, dpunetTenantPrefixesSQL, "tenant_managed")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []netip.Prefix
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		p, err := netip.ParsePrefix(text)
		if err != nil {
			return nil, fmt.Errorf("site prefix %q from database: %w", text, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// dpunetRouteServers is route_servers::get: the addresses, in row order.
func dpunetRouteServers(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, dpunetRouteServersSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var address, sourceType string
		if err := rows.Scan(&address, &sourceType); err != nil {
			return nil, err
		}
		a, err := dbIP(address)
		if err != nil {
			return nil, err
		}
		out = append(out, a.String())
	}
	return out, rows.Err()
}

// dpunetBase32DNSSEC is data-encoding's BASE32_DNSSEC: base32hex, lower
// case, no padding.
var dpunetBase32DNSSEC = base32.NewEncoding("0123456789abcdefghijklmnopqrstuv").WithPadding(base32.NoPadding)

// dpunetRemoteID is DpuMachineId::remote_id (crates/uuid/src/machine/dpu.rs:57).
func dpunetRemoteID(id machinemodel.DpuMachineID) string {
	hash := sha256.Sum256([]byte(id.String()))
	return dpunetBase32DNSSEC.EncodeToString(hash[:])
}

// dpunetIPv4Strings is deny_prefixes_for_agent (dpu.rs:106) outside FNN:
// only the IPv4 prefixes.
func dpunetIPv4Strings(prefixes []netip.Prefix) []string {
	out := []string{}
	for _, p := range prefixes {
		if p.Addr().Is4() {
			out = append(out, p.String())
		}
	}
	return out
}

func dpunetStrings[T fmt.Stringer](values []T) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, v.String())
	}
	return out
}

func dpunetDefault[T any](value *T, def T) T {
	if value == nil {
		return def
	}
	return *value
}

// GetManagedHostNetworkConfig returns the network configuration the DPU
// agent of the given DPU applies.
func (s *Server) GetManagedHostNetworkConfig(ctx context.Context, req *pb.ManagedHostNetworkConfigRequest) (*pb.ManagedHostNetworkConfigResponse, error) {
	// auth::authenticated_machine_id: the machine id of the client
	// certificate, if it is a machine certificate.
	var authenticated *machinemodel.MachineID
	if spiffe := callerFrom(ctx).SpiffeMachineID; spiffe != "" {
		id, err := machinemodel.ParseMachineID(spiffe)
		if err != nil {
			return nil, permissionDenied("invalid authenticated machine identity: %s", err)
		}
		authenticated = &id
	}

	dpuID, err := dpunetConvertDpuMachineID(req.GetDpuMachineId())
	if err != nil {
		return nil, err
	}

	// Machine credentials are bound to their DPU; administrative and
	// service callers pass.
	if authenticated != nil && *authenticated != dpuID.MachineID {
		return nil, permissionDenied("machine identity does not match the requested DPU")
	}

	cfg := s.cfg.DpuNetwork
	var resp *pb.ManagedHostNetworkConfigResponse
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, dpunetLockConfigSQL); err != nil {
			return dbErr(err)
		}
		// Without FNN's VPC loopbacks RenderLoopbacks::lock_for_reload
		// locks nothing and the snapshot is loaded by the DPU id.
		loaded, err := machinedb.LoadSnapshotWithHardwareInfoScope(ctx, tx, dpuID.MachineID,
			machinedb.LoadSnapshotOptions{IncludeInstanceData: true}, machinedb.HardwareInfoWithoutComponents)
		if err != nil {
			return machineStatus(err)
		}
		if loaded == nil {
			return notFound("machine", dpuID.String())
		}
		snapshot := loaded.ManagedHostStateSnapshot

		var dpu *machinemodel.Machine
		for _, d := range snapshot.DpuSnapshots {
			if d.ID == dpuID.MachineID {
				dpu = d
				break
			}
		}
		if dpu == nil {
			return failedPrecondition("DPU %s needs discovery.  DPU snapshot not found for managed host", dpuID)
		}

		if snapshot.Instance != nil {
			return unimplemented("GetManagedHostNetworkConfig: network config of a host with an instance is not ported")
		}

		host := snapshot.HostSnapshot
		var primary *machinemodel.MachineInterfaceSnapshot
		for i := range host.Row.Interfaces {
			if host.Row.Interfaces[i].PrimaryInterface {
				primary = &host.Row.Interfaces[i]
				break
			}
		}
		if primary == nil {
			return internalf("primary interface is missing")
		}
		primaryInterface, err := interfaceFindOne(ctx, tx, string(primary.ID))
		if err != nil {
			return coreStatus(err)
		}
		isPrimaryDpu := primaryInterface.AttachedDpuID != nil && *primaryInterface.AttachedDpuID == dpuID.String()

		loopback := dpu.NetworkConfig.Value.LoopbackIP
		if loopback == nil {
			return failedPrecondition("DPU %s needs discovery. does not have a loopback IP yet", dpuID)
		}

		// Without an instance no DPU has a tenant interface config, so the
		// DPU stays on the admin network whatever the stored mode is.
		const useAdminNetwork = true
		useAdminNetworkChanged := dpu.NetworkConfig.Value.UseAdminNetworkChanged

		// service_vpc_slot_inventory (dpu.rs:172): no slots at zero
		// capacity or on a host not ingested through DPF.
		if cfg.ServiceVpcSlotCount != 0 && host.Row.Dpf.UsedForIngestion {
			return unimplemented("GetManagedHostNetworkConfig: service-VPC slot inventory of a DPF-ingested host is not ported")
		}
		slotInventory := &pb.ServiceVpcSlotInventory{Slots: []*pb.ServiceVpcSlot{}}

		booturl := cfg.ArmPxeBootURLOverride
		if len(host.HardwareInfo) > 0 {
			var hardware struct {
				MachineType string `json:"machine_type"`
			}
			if err := json.Unmarshal(host.HardwareInfo, &hardware); err == nil && hardware.MachineType == "x86_64" {
				booturl = cfg.X86PxeBootURLOverride
			}
		}

		// If FNN config is enabled, it is used on the admin network
		// (dpu.rs:633).
		virtualization := pb.VpcVirtualizationType_ETHERNET_VIRTUALIZER
		adminOptions := dpunetAdminNetworkOptions{Booturl: booturl}
		if admin := s.enabledAdminFnn(); admin != nil {
			if cfg.Fnn.UseVpcVrfLoopback {
				return unimplemented("GetManagedHostNetworkConfig: VPC/VRF loopback of the admin VPC (fnn.use_vpc_vrf_loopback) is not ported")
			}
			virtualization = pb.VpcVirtualizationType_FNN
			adminOptions.FnnEnabled, adminOptions.L3Only, adminOptions.RoutingProfile = true, admin.L3Only, &admin.RoutingProfile
		}
		isFnn := virtualization == pb.VpcVirtualizationType_FNN

		adminInterface, hostInterfaceID, err := dpunetAdminNetwork(ctx, tx, snapshot, dpuID, adminOptions)
		if err != nil {
			return err
		}

		// If admin network is in use and is fnn, use admin network's
		// vpc_vni (dpu.rs:680).
		var vpcVni *uint32
		if adminInterface.VpcVni != 0 {
			vpcVni = ptrTo(adminInterface.VpcVni)
		}

		// build_consolidated_network_config (dpu.rs:89): shared fields
		// from the host, the loopback from the DPU. The IPv6 loopback is
		// sent to FNN agents only.
		networkConfig := &pb.ManagedHostNetworkConfig{LoopbackIp: loopback.Addr.String()}
		if v6, ok := dpu.LoopbackIPv6(); ok && isFnn {
			networkConfig.LoopbackIpV6 = ptrTo(v6.String())
		}
		if q := host.NetworkConfig.Value.QuarantineState; q != nil {
			// The only mode is BlockAllTraffic.
			networkConfig.QuarantineState = &pb.ManagedHostQuarantineState{
				Mode: pb.ManagedHostQuarantineMode_BLOCK_ALL_TRAFFIC, Reason: q.Reason,
			}
		}

		// dpu.rs:942: an FNN DPU announces its own ASN.
		asn := cfg.Asn
		if isFnn {
			if dpu.Row.Asn == nil {
				slog.Error("FNN-configured DPU has no ASN", "dpu_machine_id", dpu.ID.String())
				return internalf("FNN configured but DPU %s has not been assigned an ASN", dpu.ID)
			}
			asn = *dpu.Row.Asn
		}

		// deny_prefixes_for_agent (dpu.rs:106): FNN renders family-specific
		// deny policies, the other agents get IPv4 only.
		forAgent := dpunetIPv4Strings
		if isFnn {
			forAgent = dpunetStrings[netip.Prefix]
		}
		denyPrefixes := forAgent(cfg.DenyPrefixes)

		tenantRoots, err := dpunetTenantPrefixes(ctx, tx)
		if err != nil {
			return dbErr(err)
		}
		// site_prefix::protected_prefixes
		siteFabricNetworks := dpunetCompactPrefixes(append(append([]netip.Prefix{}, cfg.SiteFabricPrefixes...), tenantRoots...))

		// deprecated_deny_prefixes_for_agent (dpu.rs:124)
		deprecatedDenyPrefixes := denyPrefixes
		isolation := pb.VpcIsolationBehaviorType_VPC_ISOLATION_OPEN
		if !cfg.VpcIsolationOpen {
			isolation = pb.VpcIsolationBehaviorType_VPC_ISOLATION_MUTUAL
			deprecatedDenyPrefixes = append(forAgent(siteFabricNetworks), denyPrefixes...)
		}

		// dpu.rs:970: the FNN null routes.
		var siteFabricNullRoutes *pb.StringList
		if isFnn {
			items, err := s.dpunetRetainedNullRoutes(ctx, tx, tenantRoots)
			if err != nil {
				return err
			}
			siteFabricNullRoutes = &pb.StringList{Items: items}
		}

		routeServers := []string{}
		if cfg.EnableRouteServers {
			if routeServers, err = dpunetRouteServers(ctx, tx); err != nil {
				return dbErr(err)
			}
		}

		resp = &pb.ManagedHostNetworkConfigResponse{
			ServiceInterfaces:              []*pb.ManagedHostServiceInterfaceConfig{},
			ServiceVpcSlotInventory:        slotInventory,
			Asn:                            asn,
			DhcpServers:                    dpunetStrings(cfg.DhcpServers),
			RouteServers:                   routeServers,
			NtpServers:                     dpunetStrings(s.cfg.NtpServers),
			NicoPxeServiceUrl:              cfg.NicoPxeServiceURL,
			DeprecatedDenyPrefixes:         deprecatedDenyPrefixes,
			DenyPrefixes:                   denyPrefixes,
			SiteFabricPrefixes:             dpunetStrings(siteFabricNetworks),
			SiteFabricNullRoutes:           siteFabricNullRoutes,
			VpcPeerVnisAuthoritative:       true,
			AnycastSitePrefixes:            dpunetStrings(cfg.AnycastSitePrefixes),
			TenantHostAsn:                  cfg.CommonTenantHostAsn,
			DatacenterAsn:                  dpunetDefault(cfg.DatacenterAsn, 11414),
			VpcIsolationBehavior:           isolation,
			VniDevice:                      "",
			SiteGlobalVpcVni:               cfg.SiteGlobalVpcVni,
			ManagedHostConfig:              networkConfig,
			ManagedHostConfigVersion:       host.NetworkConfig.Version.VersionString(),
			UseAdminNetwork:                useAdminNetwork,
			AdminInterface:                 adminInterface,
			TenantInterfaces:               []*pb.FlatInterfaceConfig{},
			NetworkSecurityPolicyOverrides: []*pb.ResolvedNetworkSecurityGroupRule{},
			StatefulAclsEnabled:            dpunetDefault(cfg.StatefulAclsEnabled, true),
			InstanceNetworkConfigVersion:   "",
			RemoteId:                       dpunetRemoteID(dpuID),
			NetworkVirtualizationType:      ptrTo(virtualization),
			VpcVni:                         vpcVni,
			// Deprecated: always true.
			EnableDhcp:                   true,
			HostInterfaceId:              &hostInterfaceID,
			IsPrimaryDpu:                 isPrimaryDpu,
			MinDpuFunctioningLinks:       cfg.MinDpuFunctioningLinks,
			DpuNetworkPingerType:         cfg.DpuNetworkMonitorPingerType,
			InternetL3Vni:                ptrTo(dpunetDefault(cfg.InternetL3Vni, 100001)),
			AdditionalRouteTargetImports: []*pb.RouteTarget{},
			// Deprecated compatibility field for DPU agents that do not yet
			// read FlatInterfaceConfig.vpc_routing_profile (dpu.rs:927).
			RoutingProfile:         dpunetCloneRoutingProfile(adminInterface.VpcRoutingProfile),
			DpuExtensionServices:   []*pb.ManagedHostDpuExtensionServiceConfig{},
			UseAdminNetworkChanged: useAdminNetworkChanged,
		}
		if obs := dpu.Row.NetworkStatusObservation; obs != nil && obs.AcceptedLldpSnapshotFingerprint != nil {
			resp.AcceptedLldpSnapshotFingerprint = append([]byte{}, *obs.AcceptedLldpSnapshotFingerprint...)
		}
		if cfg.Dhcpv6ServerPreference != nil {
			resp.Dhcpv6ServerPreference = ptrTo(uint32(*cfg.Dhcpv6ServerPreference))
		}
		// dpu.rs:1145: global route targets have no VPC context; symbolic
		// settings are rejected before serving DPU configuration.
		if fnn := cfg.Fnn; fnn != nil {
			if target := fnn.CommonInternalRouteTarget; target != nil {
				resolved, err := target.Resolve(nil)
				if err != nil {
					return invalidArg("%s", err)
				}
				resp.CommonInternalRouteTarget = fnnRouteTargetProto(resolved)
			}
			for _, target := range fnn.AdditionalRouteTargetImports {
				resolved, err := target.Resolve(nil)
				if err != nil {
					return invalidArg("%s", err)
				}
				resp.AdditionalRouteTargetImports = append(resp.AdditionalRouteTargetImports, fnnRouteTargetProto(resolved))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// get_astra_config (handlers/astra.rs:60) returns None unless ewethers
	// and Astra are enabled.
	if s.dpunetAstraEnabled() {
		return nil, unimplemented("GetManagedHostNetworkConfig: Astra config is not ported")
	}
	return resp, nil
}
