package core

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// DiscoverDhcp tests. They share the migrated database of core_test.go, so
// every test owns a /24 (or smaller) inside 10.80.0.0/16, its own segment
// name and its own MAC addresses.

const dhcpTestDomain = seedTestDomain

// dhcpTestDomainID returns the id of the shared test domain, creating the
// row on first use.
func dhcpTestDomainID(t *testing.T, s *Server) string {
	t.Helper()
	return seedTestSharedDomain(t, s)
}

type dhcpTestSegment struct {
	ID, Name, DomainID string
}

// newDhcpTestSegment inserts a segment with one IPv4 prefix. gateway may be "".
func newDhcpTestSegment(t *testing.T, s *Server, name, segmentType, prefix, gateway, strategy string) dhcpTestSegment {
	t.Helper()
	ctx := context.Background()
	seg := dhcpTestSegment{Name: name, DomainID: dhcpTestDomainID(t, s)}
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO network_segments (name, subdomain_id, version, network_segment_type, allocation_strategy, mtu)
		 VALUES ($1, $2, 'V1-T1666644937952268', $3::network_segment_type_t, $4, 1500) RETURNING id`,
		name, seg.DomainID, segmentType, strategy).Scan(&seg.ID); err != nil {
		t.Fatal(err)
	}
	var gw any
	if gateway != "" {
		gw = gateway
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO network_prefixes (segment_id, prefix, gateway) VALUES ($1, $2::cidr, $3::inet)`, seg.ID, prefix, gw); err != nil {
		t.Fatal(err)
	}
	return seg
}

type dhcpTestInterface struct {
	ID, SegmentID, Hostname, InterfaceType, AssociationType string
	DomainID, MachineID, AttachedDpu, BootInterfaceID       sql.NullString
	Primary                                                 bool
	LastDhcpSet                                             bool
}

func dhcpTestInterfaces(t *testing.T, s *Server, macAddr string) []dhcpTestInterface {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT id, segment_id, hostname, interface_type, association_type, domain_id, machine_id, attached_dpu_machine_id,
		        boot_interface_id, primary_interface, last_dhcp IS NOT NULL
		 FROM machine_interfaces WHERE mac_address = $1::macaddr`, macAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []dhcpTestInterface
	for rows.Next() {
		var i dhcpTestInterface
		if err := rows.Scan(&i.ID, &i.SegmentID, &i.Hostname, &i.InterfaceType, &i.AssociationType, &i.DomainID, &i.MachineID,
			&i.AttachedDpu, &i.BootInterfaceID, &i.Primary, &i.LastDhcpSet); err != nil {
			t.Fatal(err)
		}
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// dhcpTestAddresses returns "address allocation_type" for each address row.
func dhcpTestAddresses(t *testing.T, s *Server, interfaceID string) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT host(address) || ' ' || allocation_type FROM machine_interface_addresses WHERE interface_id = $1 ORDER BY address`, interfaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func dhcpTestCount(t *testing.T, s *Server, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func dhcpDiscover(s *Server, macAddr, relay string) (*pb.DhcpRecord, error) {
	return s.DiscoverDhcp(context.Background(), &pb.DhcpDiscovery{MacAddress: macAddr, RelayAddress: relay})
}

// dhcpTestMachineID builds a well-formed machine id of the given type letter.
func dhcpTestMachineID(typeLetter byte, tag string) string {
	body := strings.Repeat("0", 52-len(tag)) + tag
	return "fm100" + string(typeLetter) + "t" + body
}

func dhcpTestInsertMachine(t *testing.T, s *Server, id string) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), `INSERT INTO machines (id, dpf) VALUES ($1, '{}'::jsonb)`, id); err != nil {
		t.Fatal(err)
	}
}

func TestDhcpFirstDiscoverCreatesInterface(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "dhcptest-first", "underlay", "10.80.1.0/24", "10.80.1.1", "dynamic")
	const macAddr = "0A:80:01:00:00:01"

	rec, err := s.DiscoverDhcp(context.Background(), &pb.DhcpDiscovery{
		MacAddress: "0a:80:01:00:00:01", RelayAddress: "10.80.1.1", VendorString: ptr("PXEClient:Arch:00007"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ifaces := dhcpTestInterfaces(t, s, macAddr)
	if len(ifaces) != 1 {
		t.Fatalf("machine_interfaces rows = %d, want 1", len(ifaces))
	}
	i := ifaces[0]
	if i.SegmentID != seg.ID || i.InterfaceType != "Data" || !i.Primary || i.Hostname != "10-80-1-2" ||
		i.DomainID.String != seg.DomainID || i.MachineID.Valid || i.AssociationType != "None" || !i.LastDhcpSet {
		t.Errorf("interface row = %+v", i)
	}
	if got := dhcpTestAddresses(t, s, i.ID); len(got) != 1 || got[0] != "10.80.1.2 dhcp" {
		t.Errorf("address rows = %v, want [10.80.1.2 dhcp]", got)
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM dhcp_entries WHERE machine_interface_id = $1 AND vendor_string = 'PXEClient:Arch:00007'`, i.ID); n != 1 {
		t.Errorf("dhcp_entries rows = %d, want 1", n)
	}

	if rec.MachineId != nil || rec.MachineInterfaceId.GetValue() != i.ID || rec.SegmentId.GetValue() != seg.ID ||
		rec.SubdomainId.GetValue() != seg.DomainID || rec.Fqdn != "10-80-1-2."+dhcpTestDomain || rec.MacAddress != macAddr ||
		rec.Address != "10.80.1.2" || rec.Mtu != 1500 || rec.Prefix != "10.80.1.0/24" || rec.GetGateway() != "10.80.1.1" ||
		rec.Booturl != nil || rec.LastInvalidationTime == nil || len(rec.NtpServers) != 0 || len(rec.DnsServers) != 0 {
		t.Errorf("record = %v", rec)
	}

	// A repeat returns the same lease and writes no new rows.
	again, err := dhcpDiscover(s, macAddr, "10.80.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if again.Address != "10.80.1.2" || again.MachineInterfaceId.GetValue() != i.ID {
		t.Errorf("repeat record = %v", again)
	}
	if ifaces := dhcpTestInterfaces(t, s, macAddr); len(ifaces) != 1 {
		t.Errorf("machine_interfaces rows after repeat = %d, want 1", len(ifaces))
	}
	if got := dhcpTestAddresses(t, s, i.ID); len(got) != 1 {
		t.Errorf("address rows after repeat = %v", got)
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM machine_interface_addresses WHERE address <<= '10.80.1.0/24'`); n != 1 {
		t.Errorf("addresses in prefix = %d, want 1", n)
	}

	// A second client gets the next address.
	other, err := dhcpDiscover(s, "0A:80:01:00:00:02", "10.80.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if other.Address != "10.80.1.3" || other.Fqdn != "10-80-1-3."+dhcpTestDomain {
		t.Errorf("second client record = %v", other)
	}
}

func TestDhcpNtpServersAndExplicitV4(t *testing.T) {
	base := newTestServer(t)
	newDhcpTestSegment(t, base, "dhcptest-ntp", "underlay", "10.80.2.0/24", "", "dynamic")
	cfg := DefaultConfig()
	cfg.NtpServers = append(cfg.NtpServers, mustAddr(t, "192.0.2.123"), mustAddr(t, "192.0.2.124"))
	s := New(base.db, cfg)
	rec, err := s.DiscoverDhcp(context.Background(), &pb.DhcpDiscovery{
		MacAddress: "0A:80:02:00:00:01", RelayAddress: "10.80.2.1",
		AddressFamily: ptr(pb.AddressFamily_ADDRESS_FAMILY_V4), MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_V4_DISCOVER),
	})
	if err != nil {
		t.Fatal(err)
	}
	// No gateway: the first two addresses are reserved.
	if rec.Address != "10.80.2.2" || rec.Gateway != nil || strings.Join(rec.NtpServers, ",") != "192.0.2.123,192.0.2.124" {
		t.Errorf("record = %v", rec)
	}
}

func TestDhcpValidation(t *testing.T) {
	s := newTestServer(t)
	v4, v6 := ptr(pb.AddressFamily_ADDRESS_FAMILY_V4), ptr(pb.AddressFamily_ADDRESS_FAMILY_V6)
	for _, c := range []struct {
		name string
		req  *pb.DhcpDiscovery
		code codes.Code
		msg  string
	}{
		{"bad relay", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "nope"},
			codes.Internal, "unable to parse string into IP address: invalid IP address syntax"},
		{"bad mac", &pb.DhcpDiscovery{MacAddress: "nope", RelayAddress: "10.80.3.1"},
			codes.Internal, "unable to parse string into mac address: invalid length"},
		{"legacy v6", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "2001:db8::1"},
			codes.InvalidArgument, "address_family and message_kind are required for DHCPv6"},
		{"legacy duid", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", Duid: []byte{1}},
			codes.InvalidArgument, "duid is invalid for DHCPv4 requests"},
		{"family only", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", AddressFamily: v4},
			codes.InvalidArgument, "address_family and message_kind must be provided together"},
		{"unknown enum", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", AddressFamily: v4, MessageKind: ptr(pb.MessageKind(99))},
			codes.InvalidArgument, "unknown address_family or message_kind"},
		{"unspecified", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", AddressFamily: v4, MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_UNSPECIFIED)},
			codes.InvalidArgument, "address_family and message_kind must be specified"},
		{"family mismatch", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", AddressFamily: v6, MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_V6_SOLICIT), Duid: []byte{1}},
			codes.InvalidArgument, "address_family must match relay/link-address family"},
		{"v4 with v6 kind", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", AddressFamily: v4, MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_V6_SOLICIT)},
			codes.InvalidArgument, "ADDRESS_FAMILY_V4 requires MESSAGE_KIND_V4_DISCOVER"},
		{"v6 with v4 kind", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "2001:db8::1", AddressFamily: v6, MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_V4_DISCOVER)},
			codes.InvalidArgument, "ADDRESS_FAMILY_V6 requires a DHCPv6 message_kind"},
		{"v6 without duid", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "2001:db8::1", AddressFamily: v6, MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_V6_SOLICIT)},
			codes.InvalidArgument, "duid"},
		{"v6 link address", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.80.3.1", LinkAddress: ptr("2001:db8::1"), AddressFamily: v6, MessageKind: ptr(pb.MessageKind_MESSAGE_KIND_V6_REQUEST), Duid: []byte{1}},
			codes.Unimplemented, "DiscoverDhcp for DHCPv6 (address family V6) is not ported"},
		{"unknown relay", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.81.0.1"},
			codes.FailedPrecondition, "No network segment defined for relay addresses: [10.81.0.1]"},
		{"bad desired address", &pb.DhcpDiscovery{MacAddress: "0A:80:03:00:00:01", RelayAddress: "10.81.0.1", DesiredAddress: ptr("x")},
			codes.Internal, "unable to parse string into IP address: invalid IP address syntax"},
	} {
		_, err := s.DiscoverDhcp(context.Background(), c.req)
		t.Run(c.name, func(t *testing.T) { wantStatus(t, err, c.code, c.msg) })
	}
	if ifaces := dhcpTestInterfaces(t, s, "0A:80:03:00:00:01"); len(ifaces) != 0 {
		t.Errorf("rejected requests left %d interface rows", len(ifaces))
	}
}

func TestDhcpSuppressedBmc(t *testing.T) {
	s := newTestServer(t)
	newDhcpTestSegment(t, s, "dhcptest-suppressed", "underlay", "10.80.4.0/24", "10.80.4.1", "dynamic")
	const macAddr = "0A:80:04:00:00:01"
	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, 'dhcp', 'test', 'decommissioning')`, macAddr); err != nil {
		t.Fatal(err)
	}
	_, err := dhcpDiscover(s, macAddr, "10.80.4.1")
	wantStatus(t, err, codes.FailedPrecondition, "dhcp suppressed for bmc mac "+macAddr)
	// The acknowledgement is committed even though the call fails.
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr AND acknowledged_at IS NOT NULL`, macAddr); n != 1 {
		t.Errorf("acknowledged suppressions = %d, want 1", n)
	}
	if ifaces := dhcpTestInterfaces(t, s, macAddr); len(ifaces) != 0 {
		t.Errorf("suppressed request created %d interface rows", len(ifaces))
	}
	// A site_explorer suppression does not stop DHCP.
	const other = "0A:80:04:00:00:02"
	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, 'site_explorer', 'test', 'decommissioning')`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := dhcpDiscover(s, other, "10.80.4.1"); err != nil {
		t.Errorf("site_explorer suppression blocked DHCP: %v", err)
	}
}

func TestDhcpExpectedMachineBmc(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "dhcptest-bmc", "underlay", "10.80.5.0/24", "10.80.5.1", "dynamic")
	ctx := context.Background()

	// Auto allocation: the BMC keeps a pool address as a static assignment.
	const autoMAC = "0A:80:05:00:00:01"
	if _, err := s.AddExpectedMachine(ctx, &pb.ExpectedMachine{BmcMacAddress: autoMAC, ChassisSerialNumber: "DHCP-BMC-1"}); err != nil {
		t.Fatal(err)
	}
	rec, err := dhcpDiscover(s, autoMAC, "10.80.5.1")
	if err != nil {
		t.Fatal(err)
	}
	ifaces := dhcpTestInterfaces(t, s, autoMAC)
	if len(ifaces) != 1 || ifaces[0].InterfaceType != "Bmc" || ifaces[0].Primary || ifaces[0].SegmentID != seg.ID {
		t.Fatalf("auto BMC interface rows = %+v", ifaces)
	}
	if got := dhcpTestAddresses(t, s, ifaces[0].ID); len(got) != 1 || got[0] != rec.Address+" static" || rec.Address != "10.80.5.2" {
		t.Errorf("auto BMC address rows = %v, record address %s", got, rec.Address)
	}

	// Fixed allocation: the declared address is preallocated and returned.
	const fixedMAC = "0A:80:05:00:00:02"
	if _, err := s.AddExpectedMachine(ctx, &pb.ExpectedMachine{
		BmcMacAddress: fixedMAC, ChassisSerialNumber: "DHCP-BMC-2", BmcIpAddress: ptr("10.80.5.77"),
		BmcIpAllocation: ptr(pb.BmcIpAllocationType_BMC_IP_ALLOCATION_TYPE_FIXED),
	}); err != nil {
		t.Fatal(err)
	}
	rec, err = dhcpDiscover(s, fixedMAC, "10.80.5.1")
	if err != nil {
		t.Fatal(err)
	}
	ifaces = dhcpTestInterfaces(t, s, fixedMAC)
	if len(ifaces) != 1 || ifaces[0].InterfaceType != "Bmc" || ifaces[0].Primary || ifaces[0].Hostname != "10-80-5-77" {
		t.Fatalf("fixed BMC interface rows = %+v", ifaces)
	}
	if got := dhcpTestAddresses(t, s, ifaces[0].ID); len(got) != 1 || got[0] != "10.80.5.77 static" || rec.Address != "10.80.5.77" {
		t.Errorf("fixed BMC address rows = %v, record address %s", got, rec.Address)
	}
	// Repeating is idempotent.
	if rec, err = dhcpDiscover(s, fixedMAC, "10.80.5.1"); err != nil || rec.Address != "10.80.5.77" {
		t.Errorf("fixed BMC repeat = %v, %v", rec, err)
	}
	if got := dhcpTestAddresses(t, s, ifaces[0].ID); len(got) != 1 {
		t.Errorf("fixed BMC address rows after repeat = %v", got)
	}

	// A declared host NIC: Data, and primary as declared.
	const bmc3, nicA, nicB = "0A:80:05:00:00:03", "0A:80:05:00:01:0A", "0A:80:05:00:01:0B"
	if _, err := s.AddExpectedMachine(ctx, &pb.ExpectedMachine{
		BmcMacAddress: bmc3, ChassisSerialNumber: "DHCP-BMC-3",
		HostNics: []*pb.ExpectedHostNic{{MacAddress: ptr(nicA), Primary: ptr(true)}, {MacAddress: ptr(nicB)}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mac     string
		primary bool
	}{{nicA, true}, {nicB, false}} {
		if _, err := dhcpDiscover(s, c.mac, "10.80.5.1"); err != nil {
			t.Fatal(err)
		}
		ifaces := dhcpTestInterfaces(t, s, c.mac)
		if len(ifaces) != 1 || ifaces[0].InterfaceType != "Data" || ifaces[0].Primary != c.primary {
			t.Errorf("host nic %s rows = %+v, want Data primary=%v", c.mac, ifaces, c.primary)
		}
		if got := dhcpTestAddresses(t, s, ifaces[0].ID); len(got) != 1 || !strings.HasSuffix(got[0], " dhcp") {
			t.Errorf("host nic %s addresses = %v", c.mac, got)
		}
	}
}

func TestDhcpConcurrentClients(t *testing.T) {
	s := newTestServer(t)
	newDhcpTestSegment(t, s, "dhcptest-concurrent", "underlay", "10.80.6.0/24", "10.80.6.1", "dynamic")
	const clients = 50
	var (
		wg        sync.WaitGroup
		addresses [clients]string
		errs      [clients]error
	)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec, err := dhcpDiscover(s, fmt.Sprintf("0A:80:06:00:00:%02X", i), "10.80.6.1")
			if err != nil {
				errs[i] = err
				return
			}
			addresses[i] = rec.Address
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i := 0; i < clients; i++ {
		if errs[i] != nil {
			t.Errorf("client %d: %v", i, errs[i])
			continue
		}
		if seen[addresses[i]] {
			t.Errorf("address %s handed out twice", addresses[i])
		}
		seen[addresses[i]] = true
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM machine_interface_addresses WHERE address <<= '10.80.6.0/24'`); n != clients {
		t.Errorf("address rows = %d, want %d", n, clients)
	}
	if n := dhcpTestCount(t, s, `SELECT count(DISTINCT mi.id) FROM machine_interfaces mi JOIN network_segments ns ON ns.id = mi.segment_id WHERE ns.name = 'dhcptest-concurrent'`); n != clients {
		t.Errorf("interface rows = %d, want %d", n, clients)
	}
}

func TestDhcpPrefixExhaustionAndGapReuse(t *testing.T) {
	s := newTestServer(t)
	// A /29 with a gateway: .1 is the gateway, .2-.6 are usable, .7 is broadcast.
	newDhcpTestSegment(t, s, "dhcptest-small", "underlay", "10.80.7.0/29", "10.80.7.1", "dynamic")
	for i := 0; i < 5; i++ {
		rec, err := dhcpDiscover(s, fmt.Sprintf("0A:80:07:00:00:%02X", i), "10.80.7.1")
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("10.80.7.%d", i+2); rec.Address != want {
			t.Errorf("client %d address = %s, want %s", i, rec.Address, want)
		}
	}
	_, err := dhcpDiscover(s, "0A:80:07:00:00:10", "10.80.7.1")
	wantStatus(t, err, codes.ResourceExhausted, "No IP addresses left in prefix 10.80.7.0/29")
	if ifaces := dhcpTestInterfaces(t, s, "0A:80:07:00:00:10"); len(ifaces) != 0 {
		t.Errorf("exhausted request left %d interface rows", len(ifaces))
	}

	// Free .4 (test setup, as an expired lease would) and the gap is reused.
	ifaces := dhcpTestInterfaces(t, s, "0A:80:07:00:00:02")
	if len(ifaces) != 1 {
		t.Fatalf("interface rows = %d", len(ifaces))
	}
	if _, err := s.db.ExecContext(context.Background(), `DELETE FROM machine_interface_addresses WHERE interface_id = $1`, ifaces[0].ID); err != nil {
		t.Fatal(err)
	}
	// Core's address removal also parks the hostname and clears the domain.
	if _, err := s.db.ExecContext(context.Background(),
		`UPDATE machine_interfaces SET hostname = 'noip-0A-80-07-00-00-02', domain_id = NULL WHERE id = $1`, ifaces[0].ID); err != nil {
		t.Fatal(err)
	}
	rec, err := dhcpDiscover(s, "0A:80:07:00:00:10", "10.80.7.1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Address != "10.80.7.4" {
		t.Errorf("gap address = %s, want 10.80.7.4", rec.Address)
	}
	// The interface that lost its address has none to hand out and the pool
	// is full again.
	_, err = dhcpDiscover(s, "0A:80:07:00:00:02", "10.80.7.1")
	wantStatus(t, err, codes.ResourceExhausted, "No IP addresses left in prefix 10.80.7.0/29")
}

func TestDhcpExistingInterfaceGetsAddressAgain(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "dhcptest-realloc", "underlay", "10.80.8.0/24", "10.80.8.1", "dynamic")
	const macAddr = "0A:80:08:00:00:01"
	if _, err := dhcpDiscover(s, macAddr, "10.80.8.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := dhcpDiscover(s, "0A:80:08:00:00:02", "10.80.8.1"); err != nil {
		t.Fatal(err)
	}
	ifaces := dhcpTestInterfaces(t, s, macAddr)
	if _, err := s.db.ExecContext(context.Background(), `DELETE FROM machine_interface_addresses WHERE interface_id = $1`, ifaces[0].ID); err != nil {
		t.Fatal(err)
	}
	// The same interface row is kept and allocate_address_for_family gives it
	// the first free address, with hostname and domain synced.
	rec, err := dhcpDiscover(s, macAddr, "10.80.8.1")
	if err != nil {
		t.Fatal(err)
	}
	after := dhcpTestInterfaces(t, s, macAddr)
	if len(after) != 1 || after[0].ID != ifaces[0].ID || after[0].Hostname != "10-80-8-2" || after[0].DomainID.String != seg.DomainID {
		t.Errorf("interface rows = %+v", after)
	}
	if got := dhcpTestAddresses(t, s, ifaces[0].ID); rec.Address != "10.80.8.2" || len(got) != 1 || got[0] != "10.80.8.2 dhcp" {
		t.Errorf("record address %s, rows %v", rec.Address, got)
	}

	// The same MAC arriving through another segment's relay is a mismatch.
	other := newDhcpTestSegment(t, s, "dhcptest-realloc-other", "underlay", "10.80.9.0/24", "10.80.9.1", "dynamic")
	_, err = dhcpDiscover(s, macAddr, "10.80.9.1")
	wantStatus(t, err, codes.Internal, fmt.Sprintf(
		"internal error: Network segment mismatch for existing MAC address: %s stored segment: %s discovery candidates: %s", macAddr, seg.ID, other.ID))
}

func TestDhcpReservedSegment(t *testing.T) {
	s := newTestServer(t)
	newDhcpTestSegment(t, s, "dhcptest-reserved", "underlay", "10.80.10.0/24", "10.80.10.1", "reserved")
	_, err := dhcpDiscover(s, "0A:80:0A:00:00:01", "10.80.10.1")
	wantStatus(t, err, codes.Internal,
		"internal error: segment dhcptest-reserved configured for static DHCP leases only; no static reservation for MAC 0A:80:0A:00:00:01")
	if ifaces := dhcpTestInterfaces(t, s, "0A:80:0A:00:00:01"); len(ifaces) != 0 {
		t.Errorf("reserved segment created %d interface rows", len(ifaces))
	}
}

func TestDhcpPredictedInterfacePromotion(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "dhcptest-predicted", "admin", "10.80.11.0/24", "10.80.11.1", "dynamic")
	ctx := context.Background()
	const macAddr = "0A:80:0B:00:00:01"
	machineID := dhcpTestMachineID('h', "dhcppredicted")
	dhcpTestInsertMachine(t, s, machineID)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO predicted_machine_interfaces (machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface)
		 VALUES ($1, $2::macaddr, 'admin', 'NIC.Slot.1-1', true)`, machineID, macAddr); err != nil {
		t.Fatal(err)
	}

	rec, err := dhcpDiscover(s, macAddr, "10.80.11.1")
	if err != nil {
		t.Fatal(err)
	}
	ifaces := dhcpTestInterfaces(t, s, macAddr)
	if len(ifaces) != 1 {
		t.Fatalf("interface rows = %d, want 1", len(ifaces))
	}
	i := ifaces[0]
	if i.MachineID.String != machineID || i.AssociationType != "Machine" || !i.Primary || i.InterfaceType != "Data" ||
		i.SegmentID != seg.ID || i.BootInterfaceID.String != "NIC.Slot.1-1" || i.AttachedDpu.Valid ||
		i.Hostname != "10-80-11-2" || i.DomainID.String != seg.DomainID {
		t.Errorf("promoted interface = %+v", i)
	}
	if got := dhcpTestAddresses(t, s, i.ID); len(got) != 1 || got[0] != "10.80.11.2 dhcp" {
		t.Errorf("promoted address rows = %v", got)
	}
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM predicted_machine_interfaces WHERE mac_address = $1::macaddr`, macAddr); n != 0 {
		t.Errorf("prediction rows left = %d", n)
	}
	if rec.MachineId.GetId() != machineID || rec.Address != "10.80.11.2" {
		t.Errorf("record = %v", rec)
	}
	// The machine is now known: a repeat finds it and changes nothing.
	again, err := dhcpDiscover(s, macAddr, "10.80.11.1")
	if err != nil || again.Address != "10.80.11.2" || again.MachineId.GetId() != machineID {
		t.Errorf("repeat = %v, %v", again, err)
	}

	// A prediction arriving on a segment of another type is refused.
	under := newDhcpTestSegment(t, s, "dhcptest-predicted-underlay", "underlay", "10.80.12.0/24", "10.80.12.1", "dynamic")
	const wrongMAC = "0A:80:0B:00:00:02"
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO predicted_machine_interfaces (machine_id, mac_address, expected_network_segment_type) VALUES ($1, $2::macaddr, 'admin')`,
		machineID, wrongMAC); err != nil {
		t.Fatal(err)
	}
	_, err = dhcpDiscover(s, wrongMAC, "10.80.12.1")
	wantStatus(t, err, codes.Internal, fmt.Sprintf(
		"internal error: Got DHCP for predicted interface with MAC address %s on network segment %s, which is not of the expected type admin", wrongMAC, under.ID))
	if n := dhcpTestCount(t, s, `SELECT count(*) FROM predicted_machine_interfaces WHERE mac_address = $1::macaddr`, wrongMAC); n != 1 {
		t.Errorf("refused prediction rows = %d, want 1", n)
	}
}

func TestDhcpHostWithInstanceAndDpu(t *testing.T) {
	s := newTestServer(t)
	seg := newDhcpTestSegment(t, s, "dhcptest-instance", "admin", "10.80.13.0/24", "10.80.13.1", "dynamic")
	ctx := context.Background()
	const macAddr = "0A:80:0D:00:00:01"
	host, dpu := dhcpTestMachineID('h', "dhcpinstancehost"), dhcpTestMachineID('d', "dhcpinstancedpu")
	dhcpTestInsertMachine(t, s, host)
	dhcpTestInsertMachine(t, s, dpu)
	var interfaceID, instanceID string
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO machine_interfaces (segment_id, mac_address, hostname, domain_id, primary_interface, machine_id, attached_dpu_machine_id, association_type)
		 VALUES ($1, $2::macaddr, '10-80-13-9', $3, true, $4, $5, 'Machine') RETURNING id`,
		seg.ID, macAddr, seg.DomainID, host, dpu).Scan(&interfaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, '10.80.13.9')`, interfaceID); err != nil {
		t.Fatal(err)
	}

	// Without an instance the host gets its lease.
	rec, err := dhcpDiscover(s, macAddr, "10.80.13.1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Address != "10.80.13.9" || rec.MachineId.GetId() != host {
		t.Errorf("record = %v", rec)
	}

	// With an instance, the DPU proxies DHCP and the direct request is refused.
	if err := s.db.QueryRowContext(ctx, `INSERT INTO instances (machine_id) VALUES ($1) RETURNING id`, host).Scan(&instanceID); err != nil {
		t.Fatal(err)
	}
	_, err = dhcpDiscover(s, macAddr, "10.80.13.1")
	wantStatus(t, err, codes.Internal, "internal error: DHCP request received for instance: "+instanceID+". ignoring")

	// A non-primary DPU-backed admin link is dormant.
	if _, err := s.db.ExecContext(ctx, `UPDATE machine_interfaces SET primary_interface = false WHERE id = $1`, interfaceID); err != nil {
		t.Fatal(err)
	}
	_, err = dhcpDiscover(s, macAddr, "10.80.13.1")
	wantStatus(t, err, codes.FailedPrecondition, "DHCP request received on dormant non-primary admin interface "+interfaceID+". ignoring")
}

func TestAdminLockAdmissionPermitCount(t *testing.T) {
	for _, c := range []struct {
		configured *int
		env        string
		envSet     bool
		want       int
	}{
		{nil, "", false, 16},
		{ptr(4), "9", true, 4},
		{ptr(0), "", false, 1},
		{ptr(1000), "", false, 256},
		{nil, "8", true, 8},
		{nil, "0", true, 1},
		{nil, "9999", true, 256},
		{nil, "abc", true, 16},
		{nil, "", true, 16},
		{nil, "-3", true, 16},
	} {
		if got := adminLockAdmissionPermitCount(c.configured, c.env, c.envSet); got != c.want {
			t.Errorf("permits(%v, %q, %v) = %d, want %d", c.configured, c.env, c.envSet, got, c.want)
		}
	}
}

// TestMachineSnapshotTemplateMatchesCore pins the embedded copy to Core's file.
func TestMachineSnapshotTemplateMatchesCore(t *testing.T) {
	core, err := os.ReadFile("../../../crates/api-db/src/sql/machine_snapshots.sql.template")
	if err != nil {
		t.Skip("crates tree not present: ", err)
	}
	if string(core) != machineSnapshotsTemplate {
		t.Error("machine_snapshots.sql.template differs from crates/api-db/src/sql/machine_snapshots.sql.template")
	}
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestDhcpOnSeededUnderlay runs the first DHCP of an unknown MAC against a
// segment created by the startup seeding (CreateInitialNetworks).
func TestDhcpOnSeededUnderlay(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	domainID := dhcpTestDomainID(t, s)
	ok, err := s.CreateInitialNetworks(ctx, InitialNetworkConfig{
		InitialDomainName: ptr(dhcpTestDomain),
		Networks: map[string]NetworkDefinition{
			"dhcptest-seeded": {Type: "underlay", Prefix: netip.MustParsePrefix("10.80.20.0/24"), Gateway: ptr(mustAddr(t, "10.80.20.1")),
				MTU: 1500, ReserveFirst: 5},
		},
	})
	if err != nil || !ok {
		t.Fatalf("CreateInitialNetworks = %v, %v", ok, err)
	}
	var (
		segmentID string
		reserved  int
	)
	if err := s.db.QueryRowContext(ctx, `SELECT ns.id, np.num_reserved FROM network_segments ns JOIN network_prefixes np ON np.segment_id = ns.id
		WHERE ns.name = 'dhcptest-seeded'`).Scan(&segmentID, &reserved); err != nil {
		t.Fatal(err)
	}
	if reserved != 5 {
		t.Fatalf("seeded num_reserved = %d, want 5", reserved)
	}

	const macAddr = "0A:80:14:00:00:01"
	rec, err := dhcpDiscover(s, macAddr, "10.80.20.1")
	if err != nil {
		t.Fatal(err)
	}
	ifaces := dhcpTestInterfaces(t, s, macAddr)
	if len(ifaces) != 1 {
		t.Fatalf("interface rows = %d, want 1", len(ifaces))
	}
	i := ifaces[0]
	if i.SegmentID != segmentID || i.InterfaceType != "Data" || !i.Primary || i.Hostname != "10-80-20-5" || i.DomainID.String != domainID {
		t.Errorf("interface row = %+v", i)
	}
	if got := dhcpTestAddresses(t, s, i.ID); len(got) != 1 || got[0] != "10.80.20.5 dhcp" {
		t.Errorf("address rows = %v, want [10.80.20.5 dhcp]", got)
	}
	if rec.Address != "10.80.20.5" || rec.Fqdn != "10-80-20-5."+dhcpTestDomain || rec.Prefix != "10.80.20.0/24" ||
		rec.GetGateway() != "10.80.20.1" || rec.Mtu != 1500 || rec.SegmentId.GetValue() != segmentID || rec.SubdomainId.GetValue() != domainID {
		t.Errorf("record = %v", rec)
	}
	again, err := dhcpDiscover(s, macAddr, "10.80.20.1")
	if err != nil || again.Address != "10.80.20.5" || len(dhcpTestInterfaces(t, s, macAddr)) != 1 {
		t.Errorf("repeat = %v, %v", again, err)
	}
}
