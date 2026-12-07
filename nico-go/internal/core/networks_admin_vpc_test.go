package core

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"reflect"
	"sort"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The admin VPC tests run startup the way server.go does, against Core's
// migrated schema on a database of their own, with the three networks and
// the `[fnn.admin_vpc]` section of the scale site config
// (helm-prereqs/values/nico-core-10k-hosts.yaml).

func admvpcTestFnn(vni *uint32) *FnnConfig {
	target := func(v uint32) RouteTargetConfig { return RouteTargetConfig{Asn: 4266030000, Vni: &v} }
	return &FnnConfig{AdminVpc: &AdminFnnConfig{
		Enabled: true,
		VpcVni:  vni,
		RoutingProfile: FnnRoutingProfileConfig{
			Internal:              seedPtr(true),
			RouteTargetImports:    []RouteTargetConfig{target(10), target(101), target(50100)},
			RouteTargetsOnExports: []RouteTargetConfig{target(50400)},
		},
	}}
}

func admvpcTestServer(base *Server, fnn *FnnConfig) *Server {
	conf := DefaultConfig()
	conf.DpuNetwork.Fnn = fnn
	return New(base.db, conf)
}

func admvpcTestSeedConfig() InitialNetworkConfig {
	network := func(typ, prefix, gateway string) NetworkDefinition {
		return NetworkDefinition{Type: typ, Prefix: seedTestPrefix(prefix), Gateway: seedTestAddr(gateway), MTU: 9000, ReserveFirst: 1}
	}
	return InitialNetworkConfig{
		InitialDomainName: seedPtr(seedTestDomain),
		AdminFnnEnabled:   true,
		Pools:             seedTestPools(),
		Networks: map[string]NetworkDefinition{
			"simulated-oob":      network("underlay", "10.200.0.0/16", "10.200.0.1"),
			"simulated-admin":    network("admin", "10.102.0.0/17", "10.102.0.1"),
			"simulated-underlay": network("underlay", "10.201.0.0/17", "10.201.0.1"),
		},
	}
}

// admvpcTestStartup is the seeding part of server.go Run (setup.rs:2015-2040).
func admvpcTestStartup(s *Server, cfg InitialNetworkConfig) error {
	ctx := context.Background()
	if _, err := s.CreateInitialDomain(ctx, *cfg.InitialDomainName); err != nil {
		return err
	}
	if err := s.DefineResourcePools(ctx, cfg); err != nil {
		return err
	}
	seeded, err := s.CreateInitialNetworks(ctx, cfg)
	if err != nil {
		return err
	}
	if cfg.AdminFnnEnabled {
		if err := s.CreateConfiguredAdminVpc(ctx, cfg, seeded); err != nil {
			return err
		}
	} else if err := s.ValidateRetainedState(ctx, cfg); err != nil {
		return err
	}
	return s.UpdateNetworkSegmentsSviIP(ctx)
}

// admvpcTestState is everything admin VPC seeding writes, as text.
func admvpcTestState(t *testing.T, s *Server) []string {
	t.Helper()
	var out []string
	for _, query := range []string{
		`SELECT concat_ws('|', 'vpc', id, name, organization_id, network_virtualization_type, vni, status::text, labels::text,
                quote_literal(description), coalesce(routing_profile_type::text, 'NULL'), coalesce(routing_profile_overrides::text, 'NULL'),
                coalesce(network_security_group_id::text, 'NULL'), coalesce(power_resource_group::text, 'NULL'), slaac_enabled, version,
                updated, coalesce(deleted::text, 'NULL')) FROM vpcs ORDER BY name, id`,
		`SELECT concat_ws('|', 'segment', name, network_segment_type, coalesce(vpc_id::text, 'NULL'), coalesce(can_stretch::text, 'NULL'))
            FROM network_segments ORDER BY name`,
		`SELECT concat_ws('|', 'prefix', ns.name, np.prefix::text, coalesce(host(np.svi_ip), 'NULL'))
            FROM network_prefixes np JOIN network_segments ns ON ns.id = np.segment_id ORDER BY ns.name, np.prefix`,
	} {
		rows, err := s.db.QueryContext(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestAdminVpcStartupSeeding(t *testing.T) {
	base := seedTestIsolatedServer(t)
	ctx := context.Background()
	cfg := admvpcTestSeedConfig()
	vni := func(v uint32) *uint32 { return &v }
	s := admvpcTestServer(base, admvpcTestFnn(vni(61325)))

	if err := admvpcTestStartup(s, cfg); err != nil {
		t.Fatal(err)
	}
	var (
		id, name, org, virtualization, status, labels, description, version string
		vpcVni                                                              sql.NullInt32
		profile, overrides, nsg, power                                      sql.NullString
		slaac, deleted                                                      bool
	)
	err := s.db.QueryRowContext(ctx, `SELECT id, name, organization_id, network_virtualization_type, vni, status::text, labels::text,
            description, version, routing_profile_type::text, routing_profile_overrides::text, network_security_group_id::text,
            power_resource_group::text, slaac_enabled, deleted IS NOT NULL FROM vpcs`).
		Scan(&id, &name, &org, &virtualization, &vpcVni, &status, &labels, &description, &version, &profile, &overrides, &nsg, &power, &slaac, &deleted)
	if err != nil {
		t.Fatalf("the one admin VPC: %v", err)
	}
	if name != "admin" || org != "carbide_internal" || virtualization != "fnn" || vpcVni.Int32 != 61325 ||
		status != `{"vni": 61325}` || labels != `{"kind": "admin"}` || description != "" || !seedTestVersionRE.MatchString(version) ||
		profile.Valid || overrides.Valid || nsg.Valid || power.Valid || slaac || deleted {
		t.Errorf("admin VPC row: name %q org %q type %q vni %v status %s labels %s description %q version %q profile %v overrides %v nsg %v power %v slaac %v deleted %v",
			name, org, virtualization, vpcVni, status, labels, description, version, profile, overrides, nsg, power, slaac, deleted)
	}
	// The Admin segment joined the VPC; the underlay segments have none. The
	// SVI address is the first free one after the gateway and the single
	// reserved (network) address; only the segment of the FNN VPC has one.
	state := admvpcTestState(t, s)
	want := []string{
		"segment|simulated-admin|admin|" + id + "|true",
		"segment|simulated-oob|underlay|NULL|true",
		"segment|simulated-underlay|underlay|NULL|true",
		"prefix|simulated-admin|10.102.0.0/17|10.102.0.2",
		"prefix|simulated-oob|10.200.0.0/16|NULL",
		"prefix|simulated-underlay|10.201.0.0/17|NULL",
	}
	var got []string
	for _, line := range state {
		// The static-assignments anchor segment is not part of this contract.
		if !strings.HasPrefix(line, "vpc|") && strings.Contains(line, "|simulated-") {
			got = append(got, line)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("segments and prefixes:\n got %q\nwant %q", got, want)
	}

	// A second startup with the same config, on a new server, changes nothing.
	if err := admvpcTestStartup(admvpcTestServer(base, admvpcTestFnn(vni(61325))), cfg); err != nil {
		t.Fatal(err)
	}
	if again := admvpcTestState(t, s); !reflect.DeepEqual(again, state) {
		t.Errorf("second startup changed state:\n got %q\nwant %q", again, state)
	}

	// The VNI another VPC holds: the attached VPC keeps its own and startup fails.
	var other string
	err = s.db.QueryRowContext(ctx, `INSERT INTO vpcs (name, organization_id, version, vni, status)
        VALUES ('admvpctest-tenant', 'admvpctest', 'V1-T1', 70000, '{"vni": 70000}') RETURNING id`).Scan(&other)
	if err != nil {
		t.Fatal(err)
	}
	state = admvpcTestState(t, s)
	err = admvpcTestStartup(admvpcTestServer(base, admvpcTestFnn(vni(70000))), cfg)
	wantStatus(t, err, codes.Internal, fmt.Sprintf("internal error: configured admin VPC VNI 70000 is already used by VPC %s, but admin network segments are attached to VPC %s", other, id))
	// No VNI in the config, and a routing profile that cannot resolve.
	err = admvpcTestStartup(admvpcTestServer(base, admvpcTestFnn(nil)), cfg)
	wantStatus(t, err, codes.Internal, "internal error: no VNI is configured for admin VPC")
	bad := admvpcTestFnn(vni(70001))
	bad.AdminVpc.RoutingProfile.RouteTargetImports = []RouteTargetConfig{{Asn: 4266030000, VniSelf: true}}
	err = admvpcTestStartup(admvpcTestServer(base, bad), cfg)
	wantStatus(t, err, codes.FailedPrecondition, "route target ASN 4266030000 and local administrator 70001 cannot both exceed 65535")
	if after := admvpcTestState(t, s); !reflect.DeepEqual(after, state) {
		t.Errorf("failed startups changed state:\n got %q\nwant %q", after, state)
	}

	// A changed VNI on restart is saved on the same VPC, config and status.
	if err := admvpcTestStartup(admvpcTestServer(base, admvpcTestFnn(vni(61326))), cfg); err != nil {
		t.Fatal(err)
	}
	var updatedID, updatedStatus string
	var updatedVni int32
	err = s.db.QueryRowContext(ctx, `SELECT id, vni, status::text FROM vpcs WHERE name = 'admin'`).Scan(&updatedID, &updatedVni, &updatedStatus)
	if err != nil || updatedID != id || updatedVni != 61326 || updatedStatus != `{"vni": 61326}` {
		t.Errorf("after the VNI change: id %s (want %s) vni %d status %s, %v", updatedID, id, updatedVni, updatedStatus, err)
	}
	if n := seedTestCount(t, s, `SELECT count(*) FROM vpcs`); n != 2 {
		t.Errorf("%d VPCs, want the admin VPC and the tenant", n)
	}

	// An Admin segment awaiting deletion while another is to be created is
	// the path this port does not carry.
	if _, err := s.db.ExecContext(ctx, `UPDATE network_segments SET deleted = now() WHERE name = 'simulated-admin'`); err != nil {
		t.Fatal(err)
	}
	draining := admvpcTestSeedConfig()
	draining.Networks["simulated-admin-2"] = NetworkDefinition{Type: "admin", Prefix: seedTestPrefix("10.103.0.0/24"),
		Gateway: seedTestAddr("10.103.0.1"), MTU: 9000, ReserveFirst: 1}
	_, err = admvpcTestServer(base, admvpcTestFnn(vni(61326))).CreateInitialNetworks(ctx, draining)
	seedTestCode(t, err, codes.Unimplemented, "while another Admin segment awaits deletion")
}

func TestAdminVpcStartupFirstSeedingAndSviAllocation(t *testing.T) {
	base := seedTestIsolatedServer(t)
	ctx := context.Background()
	cfg := admvpcTestSeedConfig()
	vni := func(v uint32) *uint32 { return &v }

	// Without admin FNN: no VPC, no SVI address, and the retained-state audit passes.
	plain := cfg
	plain.AdminFnnEnabled = false
	if err := admvpcTestStartup(admvpcTestServer(base, nil), plain); err != nil {
		t.Fatal(err)
	}
	if n := seedTestCount(t, base, `SELECT count(*) FROM vpcs`) + seedTestCount(t, base, `SELECT count(*) FROM network_prefixes WHERE svi_ip IS NOT NULL`); n != 0 {
		t.Errorf("%d VPCs and SVI addresses without admin FNN, want 0", n)
	}

	// First-time seeding must not adopt a VPC that occupies the VNI.
	var other string
	err := base.db.QueryRowContext(ctx, `INSERT INTO vpcs (name, organization_id, version, vni, status)
        VALUES ('admvpctest-tenant', 'admvpctest', 'V1-T1', 61325, '{"vni": 61325}') RETURNING id`).Scan(&other)
	if err != nil {
		t.Fatal(err)
	}
	err = admvpcTestStartup(admvpcTestServer(base, admvpcTestFnn(vni(61325))), cfg)
	wantStatus(t, err, codes.Internal, fmt.Sprintf("internal error: configured admin VPC VNI 61325 is already used by VPC %s, but no admin VPC is attached to admin network segments", other))
	if n := seedTestCount(t, base, `SELECT count(*) FROM network_segments WHERE vpc_id IS NOT NULL`); n != 0 {
		t.Errorf("%d segments attached after the conflict, want 0", n)
	}

	// Machine interface addresses on the segment are not handed out as SVI:
	// .2 is taken, so the SVI address is .3.
	admin := seedTestLoadSegment(t, base, "simulated-admin")
	var iface string
	err = base.db.QueryRowContext(ctx, `INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface)
        VALUES ($1, '02:5E:00:00:AD:01'::macaddr, 'admvpctest-host', $2, true) RETURNING id`, admin.ID, admin.Subdomain.String).Scan(&iface)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.db.ExecContext(ctx, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, '10.102.0.2'::inet)`, iface); err != nil {
		t.Fatal(err)
	}
	if err := admvpcTestStartup(admvpcTestServer(base, admvpcTestFnn(vni(61400))), cfg); err != nil {
		t.Fatal(err)
	}
	var svi string
	var vpcVni int32
	err = base.db.QueryRowContext(ctx, `SELECT host(np.svi_ip), v.vni FROM network_prefixes np
        JOIN network_segments ns ON ns.id = np.segment_id JOIN vpcs v ON v.id = ns.vpc_id
        WHERE ns.name = 'simulated-admin' AND v.name = 'admin'`).Scan(&svi, &vpcVni)
	if err != nil || svi != "10.102.0.3" || vpcVni != 61400 {
		t.Errorf("SVI %q on admin VPC with VNI %d, %v; want 10.102.0.3 and 61400", svi, vpcVni, err)
	}
}

func TestAdminVpcTargetSelection(t *testing.T) {
	a, b := "8e9d0000-0000-4000-8000-00000000000a", "8e9d0000-0000-4000-8000-00000000000b"
	seg := func(vpc *string, deleted bool) admvpcSegment { return admvpcSegment{VpcID: vpc, Deleted: deleted} }
	for _, c := range []struct {
		name     string
		segments []admvpcSegment
		target   *string
		ready    bool
		err      string
	}{
		{"no attachment", []admvpcSegment{seg(nil, false)}, nil, true, ""},
		{"one live attachment", []admvpcSegment{seg(&a, false), seg(nil, false), seg(&a, false)}, &a, true, ""},
		{"two live attachments", []admvpcSegment{seg(&a, false), seg(&b, false)}, nil, false,
			"internal error: admin network segments are attached to multiple VPCs: " + a + ", " + b},
		{"retiring attachment is the last", []admvpcSegment{seg(&a, true), seg(nil, false)}, &a, true, ""},
		{"retiring attachment to another VPC", []admvpcSegment{seg(&a, true), seg(&b, false)}, nil, false, ""},
	} {
		target, ready, err := admvpcConfiguredAdminVpcID(c.segments)
		if c.err != "" {
			wantStatus(t, err, codes.Internal, c.err)
			continue
		}
		if err != nil || ready != c.ready || !reflect.DeepEqual(target, c.target) {
			t.Errorf("%s: target %v ready %v err %v", c.name, target, ready, err)
		}
	}
}

// The admin interface and the response fields Core fills in for an FNN site
// (dpu.rs render_network_config, ethernet_virtualization.rs admin_network).
func TestDpuNetManagedHostNetworkConfigAdminFnn(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newDpunetTestHost(t, s, 31)
	request := &pb.ManagedHostNetworkConfigRequest{DpuMachineId: h.dpuProto()}

	fnn := admvpcTestFnn(ptr(uint32(61325)))
	fnn.AdminVpc.L3Only = true
	fnn.CommonInternalRouteTarget = &RouteTargetConfig{Asn: 65000, Vni: ptr(uint32(50200))}
	fnn.AdditionalRouteTargetImports = []RouteTargetConfig{{Asn: 65001, Vni: ptr(uint32(7))}, {Asn: 65002}}
	conf := s.cfg
	conf.DpuNetwork.Fnn = fnn
	conf.DpuNetwork.DenyPrefixes = []netip.Prefix{netip.MustParsePrefix("192.168.7.9/24"), netip.MustParsePrefix("2001:db8:7::/48")}
	conf.DpuNetwork.SiteFabricPrefixes = []netip.Prefix{netip.MustParsePrefix("10.200.1.0/24"), netip.MustParsePrefix("10.200.0.7/24")}
	fnnServer := New(s.db, conf)

	// What an FNN site needs before the config can be rendered, in Core's order.
	_, err := fnnServer.GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.Internal, "internal error: failed to configure FlatInterfaceConfig.svi_ip: SVI IP is not allocated")
	dpunetTestExec(t, s, `UPDATE network_prefixes SET svi_ip = $2::inet WHERE segment_id = $1`, h.segmentID, fmt.Sprintf("10.94.%d.2", h.n))
	_, err = fnnServer.GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.Internal, "internal error: admin VPC is not attached to admin segment")
	vpcID := dpunetTestScalar[string](t, s, `INSERT INTO vpcs (name, organization_id, version, network_virtualization_type, vni, status)
        VALUES ('dpunettest-admin-vpc-31', 'carbide_internal', 'V1-T1', 'fnn', 61325, '{}') RETURNING id`)
	dpunetTestExec(t, s, `UPDATE network_segments SET vpc_id = $2, can_stretch = true, vni_id = 20931 WHERE id = $1`, h.segmentID, vpcID)
	_, err = fnnServer.GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.Internal, "internal error: admin VPC is not found with id: "+vpcID)
	dpunetTestExec(t, s, `UPDATE vpcs SET status = '{"vni": 61331}' WHERE id = $1`, vpcID)
	_, err = fnnServer.GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.Internal, fmt.Sprintf("internal error: FNN configured but DPU %s has not been assigned an ASN", h.dpu))
	dpunetTestExec(t, s, `UPDATE machines SET asn = 4200000131 WHERE id = $1`, h.dpu.String())
	dpunetTestExec(t, s, `UPDATE machines SET network_config = jsonb_set(network_config, '{loopback_ip_v6}', '"2001:db8:95::31"'::jsonb) WHERE id = $1`, h.dpu.String())

	cfg, err := fnnServer.GetManagedHostNetworkConfig(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	hostVersion := dpunetTestScalar[string](t, s, `SELECT network_config_version FROM machines WHERE id = $1`, h.host.String())
	gateway := fmt.Sprintf("10.94.%d.1/24", h.n)
	prefix := fmt.Sprintf("10.94.%d.0/24", h.n)
	svi := fmt.Sprintf("10.94.%d.2/24", h.n)
	target := func(asn, vni uint32) *pb.RouteTarget { return &pb.RouteTarget{Asn: asn, Vni: ptr(vni)} }
	profile := func() *pb.RoutingProfile {
		return &pb.RoutingProfile{
			RouteTargetImports:            []*pb.RouteTarget{target(4266030000, 10), target(4266030000, 101), target(4266030000, 50100)},
			RouteTargetsOnExports:         []*pb.RouteTarget{target(4266030000, 50400)},
			RouteTargetsOnExportsByPrefix: []*pb.PrefixRouteTarget{},
			AcceptedLeaksFromUnderlay:     []*pb.PrefixFilterPolicyEntry{},
			AllowedAnycastPrefixes:        []*pb.PrefixFilterPolicyEntry{},
		}
	}
	want := &pb.ManagedHostNetworkConfigResponse{
		Asn:                      4200000131, // the DPU's own ASN
		DhcpServers:              []string{},
		ManagedHostConfig:        &pb.ManagedHostNetworkConfig{LoopbackIp: h.loopback, LoopbackIpV6: ptr("2001:db8:95::31")},
		ManagedHostConfigVersion: hostVersion,
		UseAdminNetwork:          true,
		AdminInterface: &pb.FlatInterfaceConfig{
			FunctionType:      pb.InterfaceFunctionType_PHYSICAL_FUNCTION,
			VlanId:            uint32(h.vlan),
			Vni:               20931,
			Gateway:           ptr(gateway),
			Ip:                ptr(h.hostIP),
			InterfacePrefix:   ptr(h.hostIP + "/32"),
			VpcPrefixes:       []string{h.hostIP + "/32"},
			Prefix:            ptr(prefix),
			Fqdn:              h.hostname + "." + dhcpTestDomain,
			VpcVni:            61331, // the VPC's allocated VNI, not the config's
			SviIp:             ptr(svi),
			IsL2Segment:       false, // l3_only
			Mtu:               ptr(uint32(1500)),
			VpcRoutingProfile: profile(),
			Addresses: []*pb.InterfaceAddressConfig{{
				AddressFamily:   pb.AddressFamily_ADDRESS_FAMILY_V4,
				Gateway:         ptr(gateway),
				Ip:              h.hostIP,
				InterfacePrefix: h.hostIP + "/32",
				Prefix:          prefix,
				SviIp:           ptr(svi),
			}},
		},
		TenantInterfaces:               []*pb.FlatInterfaceConfig{},
		NetworkVirtualizationType:      ptr(pb.VpcVirtualizationType_FNN),
		VpcVni:                         ptr(uint32(61331)),
		RouteServers:                   []string{},
		RemoteId:                       dpunetRemoteID(h.dpu),
		DeprecatedDenyPrefixes:         []string{"10.200.0.0/23", "192.168.7.9/24", "2001:db8:7::/48"},
		DenyPrefixes:                   []string{"192.168.7.9/24", "2001:db8:7::/48"},
		SiteFabricPrefixes:             []string{"10.200.0.0/23"},
		SiteFabricNullRoutes:           cfg.SiteFabricNullRoutes, // checked below: other tests' site prefixes share the database
		VpcIsolationBehavior:           pb.VpcIsolationBehaviorType_VPC_ISOLATION_MUTUAL,
		StatefulAclsEnabled:            true,
		NtpServers:                     []string{},
		VpcPeerVnisAuthoritative:       true,
		EnableDhcp:                     true,
		HostInterfaceId:                ptr(h.hostIfaceID),
		IsPrimaryDpu:                   true,
		InternetL3Vni:                  ptr(uint32(100001)),
		DatacenterAsn:                  11414,
		CommonInternalRouteTarget:      target(65000, 50200),
		AdditionalRouteTargetImports:   []*pb.RouteTarget{target(65001, 7), target(65002, 0)},
		RoutingProfile:                 profile(),
		NetworkSecurityPolicyOverrides: []*pb.ResolvedNetworkSecurityGroupRule{},
		DpuExtensionServices:           []*pb.ManagedHostDpuExtensionServiceConfig{},
		AnycastSitePrefixes:            []string{},
		ServiceInterfaces:              []*pb.ManagedHostServiceInterfaceConfig{},
		ServiceVpcSlotInventory:        &pb.ServiceVpcSlotInventory{Slots: []*pb.ServiceVpcSlot{}},
	}
	dpunetTestSameProto(t, cfg, want)
	nullRoutes := cfg.GetSiteFabricNullRoutes()
	// Other tests' retained site prefixes share the database; the compacted
	// site fabric prefixes are always part of the sorted list.
	found := false
	for _, item := range nullRoutes.GetItems() {
		found = found || item == "10.200.0.0/23"
	}
	if nullRoutes == nil || !found || !sort.StringsAreSorted(nullRoutes.Items) {
		t.Errorf("site_fabric_null_routes = %v, want a sorted list with the compacted site fabric prefixes", nullRoutes)
	}

	// Without l3_only the segment is L2.
	fnn.AdminVpc.L3Only = false
	cfg, err = New(s.db, conf).GetManagedHostNetworkConfig(ctx, request)
	if err != nil || !cfg.GetAdminInterface().GetIsL2Segment() {
		t.Errorf("without l3_only: is_l2_segment %v, %v", cfg.GetAdminInterface().GetIsL2Segment(), err)
	}

	// Settings the config cannot be rendered with.
	fnn.AdditionalRouteTargetImports = []RouteTargetConfig{{Asn: 65001, VniSelf: true}}
	_, err = New(s.db, conf).GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.InvalidArgument, "route target with vni_self requires a VPC VNI")
	fnn.AdditionalRouteTargetImports = nil
	fnn.UseVpcVrfLoopback = true
	_, err = New(s.db, conf).GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.Unimplemented, "GetManagedHostNetworkConfig: VPC/VRF loopback of the admin VPC (fnn.use_vpc_vrf_loopback) is not ported")
	fnn.UseVpcVrfLoopback = false
	conf.DpuNetwork.SiteFabricNullRoutesSet = true
	_, err = New(s.db, conf).GetManagedHostNetworkConfig(ctx, request)
	wantStatus(t, err, codes.Unimplemented, "GetManagedHostNetworkConfig: FNN null routes with site_fabric_null_routes configured are not ported")
}

func TestFnnValidateRouteTargets(t *testing.T) {
	u := func(v uint32) *uint32 { return &v }
	both := RouteTargetConfig{Asn: 65000, Vni: u(1), VniSelf: true}
	wide := RouteTargetConfig{Asn: 4266030000, Vni: u(70000)}
	good := RouteTargetConfig{Asn: 4266030000, Vni: u(10)}
	prefix := netip.MustParsePrefix("10.0.0.0/8")
	byPrefix := func(e PrefixRouteTargetConfig) *FnnConfig {
		return &FnnConfig{RoutingProfiles: map[string]FnnRoutingProfileConfig{"P": {RouteTargetsOnExportsByPrefix: []PrefixRouteTargetConfig{e}}}}
	}
	for _, c := range []struct {
		name string
		cfg  *FnnConfig
		want string
	}{
		{"valid", &FnnConfig{CommonInternalRouteTarget: &good, AdditionalRouteTargetImports: []RouteTargetConfig{good},
			RoutingProfiles: map[string]FnnRoutingProfileConfig{"P": {RouteTargetImports: []RouteTargetConfig{good},
				RouteTargetsOnExportsByPrefix: []PrefixRouteTargetConfig{{Prefix: prefix, MatchType: ExportPrefixMatchLe, MaxPrefixLength: u(24), RouteTargets: []RouteTargetConfig{good}}}}}}, ""},
		{"common target", &FnnConfig{CommonInternalRouteTarget: &both},
			"fnn.common_internal_route_target is invalid: route target cannot specify both vni and vni_self"},
		{"additional import", &FnnConfig{AdditionalRouteTargetImports: []RouteTargetConfig{good, wide}},
			"fnn.additional_route_target_imports[1] is invalid: route target ASN 4266030000 and local administrator 70000 cannot both exceed 65535"},
		{"additional import of the VPC's own VNI", &FnnConfig{AdditionalRouteTargetImports: []RouteTargetConfig{{Asn: 1, VniSelf: true}}},
			"fnn.additional_route_target_imports[0] is invalid: route target with vni_self requires a VPC VNI"},
		{"profile import of the VPC's own VNI", &FnnConfig{AdminVpc: &AdminFnnConfig{RoutingProfile: FnnRoutingProfileConfig{RouteTargetImports: []RouteTargetConfig{{Asn: 1, VniSelf: true}}}}}, ""},
		{"admin profile import", &FnnConfig{AdminVpc: &AdminFnnConfig{RoutingProfile: FnnRoutingProfileConfig{RouteTargetImports: []RouteTargetConfig{both}}}},
			"fnn.admin_vpc.routing_profile.route_target_imports[0] is invalid: route target cannot specify both vni and vni_self"},
		{"named profile export", &FnnConfig{RoutingProfiles: map[string]FnnRoutingProfileConfig{"P": {RouteTargetsOnExports: []RouteTargetConfig{good, both}}}},
			"fnn.routing_profiles.P.route_targets_on_exports[1] is invalid: route target cannot specify both vni and vni_self"},
		{"no targets by prefix", byPrefix(PrefixRouteTargetConfig{Prefix: prefix, MatchType: ExportPrefixMatchGe}),
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix is invalid: route_targets must contain at least one route target"},
		{"max length without le", byPrefix(PrefixRouteTargetConfig{Prefix: prefix, MatchType: ExportPrefixMatchGe, MaxPrefixLength: u(24), RouteTargets: []RouteTargetConfig{good}}),
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix is invalid: max_prefix_length is only accepted with match_type = le"},
		{"max length out of range", byPrefix(PrefixRouteTargetConfig{Prefix: prefix, MatchType: ExportPrefixMatchLe, MaxPrefixLength: u(33), RouteTargets: []RouteTargetConfig{good}}),
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix is invalid: max_prefix_length 33 must be between 8 and 32"},
		{"nested target", byPrefix(PrefixRouteTargetConfig{Prefix: prefix, MatchType: ExportPrefixMatchExact, RouteTargets: []RouteTargetConfig{both}}),
			"fnn.routing_profiles.P.route_targets_on_exports_by_prefix[0].route_targets[0] is invalid: route target cannot specify both vni and vni_self"},
	} {
		err := c.cfg.ValidateRouteTargets()
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %s", c.name, err, c.want)
		}
	}
}
