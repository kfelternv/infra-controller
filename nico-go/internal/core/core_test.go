package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// These tests run the handlers against Core's real schema on a Postgres
// server. Start one in memory with dev/ram-postgres.sh and set
// NICO_GO_TEST_DATABASE_URL. All tests share one migrated database, so each
// uses its own MAC addresses and ids.

var (
	serverOnce sync.Once
	testServer *Server
	serverErr  error
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	serverOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			serverErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_core_" + hex.EncodeToString(suffix[:])
		if _, serverErr = admin.ExecContext(ctx, "CREATE DATABASE "+name); serverErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			serverErr = err
			return
		}
		u.Path = "/" + name
		pool, err := db.Open(ctx, u.String(), 8)
		if err != nil {
			serverErr = err
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		if _, serverErr = db.Migrate(ctx, pool, dir); serverErr != nil {
			return
		}
		testServer = New(pool, DefaultConfig())
	})
	if serverErr != nil {
		t.Fatal(serverErr)
	}
	return testServer
}

func wantStatus(t *testing.T, err error, code codes.Code, msg string) {
	t.Helper()
	s, _ := status.FromError(err)
	if err == nil || s.Code() != code || s.Message() != msg {
		t.Fatalf("got %v, want %s %q", err, code, msg)
	}
}

func ptr[T any](v T) *T { return &v }

func TestParseMAC(t *testing.T) {
	for _, c := range []struct {
		in, want string
		err      error
	}{
		{"aa:bb:cc:dd:ee:ff", "AA:BB:CC:DD:EE:FF", nil},
		{"AA-BB-CC-DD-EE-0f", "AA:BB:CC:DD:EE:0F", nil},
		{"aabbccddeeff", "AA:BB:CC:DD:EE:FF", nil},
		{"aa:bb:cc", "", errMACLength},
		{"aa:bb:cc:dd:ee:zz", "", errMACDigit},
		{"", "", errMACLength},
	} {
		m, err := parseMAC(c.in)
		if err != c.err || err == nil && m.String() != c.want {
			t.Errorf("parseMAC(%q) = %s, %v; want %s, %v", c.in, m, err, c.want, c.err)
		}
	}
}

func TestDeriveRackProfileID(t *testing.T) {
	members := func(vendor string, shelf bool) []rackGroupMember {
		m := []rackGroupMember{{Type: "Compute", Manufacturer: vendor, ID: "c"}, {Type: "Switch", Manufacturer: "NVIDIA", ID: "s"}}
		if shelf {
			m = append(m, rackGroupMember{Type: "PowerShelf", Manufacturer: "LiteOn", ID: "p"})
		}
		return m
	}
	for _, c := range []struct {
		name, topology string
		protocol       *string
		members        []rackGroupMember
		want, wantErr  string
	}{
		{"wiwynn with shelf", "gb200_nvl72r1_c2g4", nil, members("WiWynn", true), "GB200_NVL72R1_C2G4_WIWYNN", ""},
		{"no shelf", "gb300_nvl72r1_c2g4", nil, members("Lenovo", false), "GB300_NVL72R1_C2G4_LENOVO_NO_POWERSHELF", ""},
		{"supermicro is SMC", "gb300_nvl72r1_c2g4", nil, members("supermicro", true), "GB300_NVL72R1_C2G4_SMC", ""},
		{"unknown vendor is NVIDIA", "gb200_nvl72r1_c2g4", nil, members("Dell", true), "GB200_NVL72R1_C2G4_NVIDIA", ""},
		{"nvlink v6 becomes vr", "gb200_nvl72r1_c2g4", ptr("NVLINK_V6"), members("NVIDIA", true), "VR_NVL72R1_C2G4_NVIDIA", ""},
		{"no switch", "gb200_x", nil, []rackGroupMember{{Type: "Compute", Manufacturer: "a", ID: "c"}}, "", "rack r1 has no Switch members"},
		{"blank manufacturer", "gb200_x", nil, []rackGroupMember{{Type: "Compute", Manufacturer: " ", ID: "c"}}, "", "rack r1 has a blank Compute manufacturer"},
	} {
		g := &rackGroup{ID: "g1", Topology: c.topology, Protocol: c.protocol, Racks: []rackGroupRack{{RackID: "r1", Members: c.members}}}
		got, err := deriveRackProfileID(g, "r1")
		if c.wantErr != "" {
			if s, _ := status.FromError(err); err == nil || s.Message() != c.wantErr {
				t.Errorf("%s: got error %v, want %q", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

func findMachine(t *testing.T, s *Server, bmcMAC string) *pb.ExpectedMachine {
	t.Helper()
	all, err := s.GetAllExpectedMachines(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all.ExpectedMachines {
		if m.BmcMacAddress == bmcMAC {
			return m
		}
	}
	t.Fatalf("expected machine %s not returned", bmcMAC)
	return nil
}

func TestExpectedMachineAddAndGet(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	req := &pb.ExpectedMachine{
		BmcMacAddress: "0a:00:00:00:00:01", BmcUsername: "root", BmcPassword: "pw",
		ChassisSerialNumber: "SN-0001", RackId: &pb.RackId{Id: "rack-a"},
		FallbackDpuSerialNumbers: []string{"dpu1", "dpu2"},
		Metadata:                 &pb.Metadata{Name: "host", Labels: []*pb.Label{{Key: "k", Value: ptr("v")}, {Key: "empty"}}},
		HostNics: []*pb.ExpectedHostNic{
			{MacAddress: ptr("0a:00:00:00:01:01"), Primary: ptr(true), NetworkSegmentType: ptr(pb.NetworkSegmentType_HOST_INBAND)},
			{MacAddress: ptr("0a:00:00:00:01:02"), Role: ptr(pb.ExpectedInterfaceRole_EXPECTED_INTERFACE_ROLE_DPU_BMC)},
		},
	}
	if _, err := s.AddExpectedMachine(ctx, req); err != nil {
		t.Fatal(err)
	}
	got := findMachine(t, s, "0A:00:00:00:00:01")
	if got.Id == nil || len(got.Id.Value) != 36 {
		t.Errorf("id = %v, want a generated uuid", got.Id)
	}
	if got.ChassisSerialNumber != "SN-0001" || got.RackId.GetId() != "rack-a" || got.BmcPassword != "pw" {
		t.Errorf("stored fields wrong: %v", got)
	}
	if len(got.FallbackDpuSerialNumbers) != 2 || got.FallbackDpuSerialNumbers[1] != "dpu2" {
		t.Errorf("fallback serials = %v", got.FallbackDpuSerialNumbers)
	}
	if !got.DpfEnabled || got.IsDpfEnabled == nil || !*got.IsDpfEnabled {
		t.Errorf("dpf_enabled should default to true: %v %v", got.DpfEnabled, got.IsDpfEnabled)
	}
	if got.BmcRetainCredentials != nil || got.DpuMode != nil || got.BmcIpAllocation != nil || got.BmcIpAddress != nil {
		t.Errorf("defaults should be omitted: %v", got)
	}
	if l := got.Metadata.Labels; len(l) != 2 || l[0].Key != "empty" || l[0].Value != nil || l[1].GetValue() != "v" {
		t.Errorf("labels = %v", l)
	}
	if n := got.HostNics; len(n) != 2 || n[0].GetMacAddress() != "0A:00:00:00:01:01" || !n[0].GetPrimary() ||
		n[0].GetNetworkSegmentType() != pb.NetworkSegmentType_HOST_INBAND || n[0].Role != nil ||
		n[1].GetRole() != pb.ExpectedInterfaceRole_EXPECTED_INTERFACE_ROLE_DPU_BMC {
		t.Errorf("host nics = %v", n)
	}

	_, err := s.AddExpectedMachine(ctx, req)
	wantStatus(t, err, codes.AlreadyExists, "duplicate MAC address for expected host BMC interface: 0A:00:00:00:00:01")

	linked, err := s.GetAllExpectedMachinesLinked(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range linked.ExpectedMachines {
		if l.BmcMacAddress == "0A:00:00:00:00:01" {
			found = true
			if l.InterfaceId != nil || l.MachineId != nil || l.ExpectedMachineId.GetValue() != got.Id.Value {
				t.Errorf("linked row = %v", l)
			}
		}
	}
	if !found {
		t.Error("linked list is missing the machine")
	}
}

func TestExpectedMachineRejects(t *testing.T) {
	s := newTestServer(t)
	base := func() *pb.ExpectedMachine {
		return &pb.ExpectedMachine{BmcMacAddress: "0a:00:00:00:00:02", ChassisSerialNumber: "SN-0002"}
	}
	for _, c := range []struct {
		name string
		edit func(*pb.ExpectedMachine)
		code codes.Code
		msg  string
	}{
		{"serial", func(m *pb.ExpectedMachine) { m.ChassisSerialNumber = "x" }, codes.InvalidArgument, "chassis serial is not formatted properly x"},
		{"mac", func(m *pb.ExpectedMachine) { m.BmcMacAddress = "nope" }, codes.Internal, "unable to parse string into mac address: invalid length"},
		{"id", func(m *pb.ExpectedMachine) { m.Id = &pb.UUID{Value: "abc"} }, codes.InvalidArgument, "invalid expected_machine id"},
		{"dup serial", func(m *pb.ExpectedMachine) { m.FallbackDpuSerialNumbers = []string{"a", "a"} }, codes.InvalidArgument, "duplicate dpu serial number found"},
		{"fixed without ip", func(m *pb.ExpectedMachine) {
			m.BmcIpAllocation = ptr(pb.BmcIpAllocationType_BMC_IP_ALLOCATION_TYPE_FIXED)
		}, codes.InvalidArgument, "host BMC: bmc_ip_allocation=fixed requires bmc_ip_address"},
		{"bmc mac as host nic", func(m *pb.ExpectedMachine) {
			m.HostNics = []*pb.ExpectedHostNic{{MacAddress: ptr("0a:00:00:00:00:02")}}
		}, codes.InvalidArgument, "expected machine BMC MAC 0A:00:00:00:00:02 may only be configured with role=host_bmc, got role=host"},
		{"nic without identity", func(m *pb.ExpectedMachine) {
			m.HostNics = []*pb.ExpectedHostNic{{}}
		}, codes.InvalidArgument, "argument is invalid: mac_address or physical_ifname is required"},
		{"loopback outside pool", func(m *pb.ExpectedMachine) {
			m.HostNics = []*pb.ExpectedHostNic{{MacAddress: ptr("0a:00:00:00:02:01"),
				Role: ptr(pb.ExpectedInterfaceRole_EXPECTED_INTERFACE_ROLE_DPU_LOOPBACK), FixedIp: ptr("10.255.0.1")}}
		}, codes.InvalidArgument, "loopback address 10.255.0.1 is not a member of the lo-ip pool"},
		{"fixed ip outside segments", func(m *pb.ExpectedMachine) {
			m.HostNics = []*pb.ExpectedHostNic{{MacAddress: ptr("0a:00:00:00:02:02"),
				Role: ptr(pb.ExpectedInterfaceRole_EXPECTED_INTERFACE_ROLE_DPU_OS), FixedIp: ptr("10.254.0.1")}}
		}, codes.InvalidArgument, "fixed IP 10.254.0.1 is not within a configured network segment"},
	} {
		m := base()
		c.edit(m)
		_, err := s.AddExpectedMachine(context.Background(), m)
		t.Run(c.name, func(t *testing.T) { wantStatus(t, err, c.code, c.msg) })
	}
	// None of the rejected requests may have left a row behind.
	all, err := s.GetAllExpectedMachines(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all.ExpectedMachines {
		if m.BmcMacAddress == "0A:00:00:00:00:02" {
			t.Error("a rejected request stored a row")
		}
	}
}

func TestExpectedMachineBmcIP(t *testing.T) {
	s := newTestServer(t)
	_, err := s.AddExpectedMachine(context.Background(), &pb.ExpectedMachine{
		BmcMacAddress: "0a:00:00:00:00:03", ChassisSerialNumber: "SN-0003", BmcIpAddress: ptr("192.0.2.7"),
		DpuMode: ptr(pb.DpuMode_NO_DPU), BmcRetainCredentials: ptr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := findMachine(t, s, "0A:00:00:00:00:03")
	if got.GetBmcIpAddress() != "192.0.2.7" || got.BmcIpAllocation != nil ||
		got.GetDpuMode() != pb.DpuMode_NO_DPU || !got.GetBmcRetainCredentials() || len(got.HostNics) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestExpectedSwitch(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	req := &pb.ExpectedSwitch{
		BmcMacAddress: "0a:00:00:00:10:01", BmcUsername: "admin", BmcPassword: "pw", SwitchSerialNumber: "SW-1",
		RackId:         &pb.RackId{Id: "rack-a"},
		NvosInterfaces: []*pb.ExpectedNvosInterface{{MacAddress: "0a:00:00:00:11:01"}},
	}
	if _, err := s.AddExpectedSwitch(ctx, req); err != nil {
		t.Fatal(err)
	}
	all, err := s.GetAllExpectedSwitches(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	var got *pb.ExpectedSwitch
	for _, sw := range all.ExpectedSwitches {
		if sw.BmcMacAddress == "0A:00:00:00:10:01" {
			got = sw
		}
	}
	if got == nil || got.SwitchSerialNumber != "SW-1" || got.RackId.GetId() != "rack-a" || got.BmcIpAddress != "" ||
		len(got.NvosInterfaces) != 1 || got.NvosInterfaces[0].MacAddress != "0A:00:00:00:11:01" || !got.NvosInterfaces[0].IsPrimary {
		t.Fatalf("got %v", got)
	}

	_, err = s.AddExpectedSwitch(ctx, req)
	wantStatus(t, err, codes.AlreadyExists, "duplicate MAC address for expected host BMC interface: 0A:00:00:00:10:01")

	other := &pb.ExpectedSwitch{BmcMacAddress: "0a:00:00:00:10:02", SwitchSerialNumber: "SW-2",
		NvosInterfaces: []*pb.ExpectedNvosInterface{{MacAddress: "0a:00:00:00:11:01"}}}
	_, err = s.AddExpectedSwitch(ctx, other)
	wantStatus(t, err, codes.FailedPrecondition, "NVOS MAC address is already claimed by another expected switch: 0A:00:00:00:11:01")

	other.NvosInterfaces = nil
	_, err = s.AddExpectedSwitch(ctx, other)
	wantStatus(t, err, codes.InvalidArgument, "a switch must declare at least one NVOS ethernet port")

	other.NvosInterfaces = []*pb.ExpectedNvosInterface{{MacAddress: "0a:00:00:00:11:02"}, {MacAddress: "0a:00:00:00:11:03"}}
	_, err = s.AddExpectedSwitch(ctx, other)
	wantStatus(t, err, codes.InvalidArgument, "exactly one NVOS ethernet port must be marked primary when more than one port is defined")

	linked, err := s.GetAllExpectedSwitchesLinked(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range linked.ExpectedSwitches {
		if l.BmcMacAddress == "0A:00:00:00:10:01" {
			n++
			if l.SwitchId != nil || l.ExploredEndpointAddress != nil || l.ExpectedSwitchId.GetValue() != got.ExpectedSwitchId.Value {
				t.Errorf("linked row = %v", l)
			}
		}
	}
	if n != 1 {
		t.Errorf("linked rows for the switch = %d, want 1", n)
	}
}

func TestExpectedPowerShelf(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	req := &pb.ExpectedPowerShelf{BmcMacAddress: "0a:00:00:00:20:01", BmcUsername: "admin", BmcPassword: "pw",
		ShelfSerialNumber: "PS-1", BmcIpAddress: "192.0.2.9", RackId: &pb.RackId{Id: "rack-a"}}
	if _, err := s.AddExpectedPowerShelf(ctx, req); err != nil {
		t.Fatal(err)
	}
	all, err := s.GetAllExpectedPowerShelves(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	var got *pb.ExpectedPowerShelf
	for _, ps := range all.ExpectedPowerShelves {
		if ps.BmcMacAddress == "0A:00:00:00:20:01" {
			got = ps
		}
	}
	if got == nil || got.ShelfSerialNumber != "PS-1" || got.BmcIpAddress != "192.0.2.9" || got.RackId.GetId() != "rack-a" || got.BmcRetainCredentials != nil {
		t.Fatalf("got %v", got)
	}
	_, err = s.AddExpectedPowerShelf(ctx, req)
	wantStatus(t, err, codes.AlreadyExists, "duplicate MAC address for expected host BMC interface: 0A:00:00:00:20:01")

	req.BmcMacAddress, req.BmcIpAddress = "0a:00:00:00:20:02", "224.0.0.1"
	_, err = s.AddExpectedPowerShelf(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "bmc_ip_address 224.0.0.1 must not be an unspecified, multicast or IPv4 limited-broadcast address")

	linked, err := s.GetAllExpectedPowerShelvesLinked(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range linked.ExpectedPowerShelves {
		if l.BmcMacAddress == "0A:00:00:00:20:01" && l.PowerShelfId == nil {
			n++
		}
	}
	if n != 1 {
		t.Errorf("linked rows for the shelf = %d, want 1", n)
	}
}

func TestExpectedRackGroupAndRack(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	group := &pb.ExpectedRackGroup{
		RackGroupId: &pb.RackGroupId{Id: "group-1"}, Topology: "gb200_nvl72r1_c2g4",
		Racks: []*pb.ExpectedRackGroupRack{{RackId: &pb.RackId{Id: "rack-1"}, Members: []*pb.ExpectedRackGroupMember{
			{Type: "Compute", Manufacturer: "WiWynn", Id: "c1", Position: ptr(uint32(0))},
			{Type: "Switch", Manufacturer: "NVIDIA", Id: "s1", Position: ptr(uint32(20))},
			{Type: "PowerShelf", Manufacturer: "LiteOn", Id: "p1", Position: ptr(uint32(40))},
		}}},
	}
	if _, err := s.AddExpectedRackGroup(ctx, group); err != nil {
		t.Fatal(err)
	}
	_, err := s.AddExpectedRackGroup(ctx, group)
	wantStatus(t, err, codes.AlreadyExists, "expected_rack_group already exists: group-1")

	got, err := s.GetExpectedRackGroup(ctx, &pb.ExpectedRackGroupRequest{RackGroupId: "group-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Topology != "gb200_nvl72r1_c2g4" || got.Protocol != "" || len(got.Racks) != 1 || len(got.Racks[0].Members) != 3 ||
		got.Racks[0].Members[1].GetPosition() != 20 || got.Racks[0].Members[2].Type != "PowerShelf" {
		t.Errorf("group = %v", got)
	}
	_, err = s.GetExpectedRackGroup(ctx, &pb.ExpectedRackGroupRequest{RackGroupId: "missing"})
	wantStatus(t, err, codes.NotFound, "expected_rack_group not found: missing")
	groups, err := s.GetAllExpectedRackGroups(ctx, &emptypb.Empty{})
	if err != nil || len(groups.ExpectedRackGroups) != 1 {
		t.Errorf("all groups = %v, %v", groups, err)
	}

	bad := &pb.ExpectedRackGroup{RackGroupId: &pb.RackGroupId{Id: "group-2"}, Topology: "t",
		Racks: []*pb.ExpectedRackGroupRack{{RackId: &pb.RackId{Id: "rack-2"}, Members: []*pb.ExpectedRackGroupMember{{Type: "Compute", Manufacturer: "x", Id: "y"}}}}}
	_, err = s.AddExpectedRackGroup(ctx, bad)
	wantStatus(t, err, codes.InvalidArgument, "argument is invalid: member position is required")

	// The client's profile and group are ignored; both are derived.
	_, err = s.AddExpectedRack(ctx, &pb.ExpectedRack{RackId: &pb.RackId{Id: "rack-1"},
		RackProfileId: &pb.RackProfileId{Id: "ignored"}, Metadata: &pb.Metadata{Name: "r1"}})
	if err != nil {
		t.Fatal(err)
	}
	rack, err := s.GetExpectedRack(ctx, &pb.ExpectedRackRequest{RackId: "rack-1"})
	if err != nil {
		t.Fatal(err)
	}
	if rack.RackProfileId.GetId() != "GB200_NVL72R1_C2G4_WIWYNN" || rack.RackGroupId.GetId() != "group-1" || rack.Metadata.Name != "r1" {
		t.Errorf("rack = %v", rack)
	}
	_, err = s.AddExpectedRack(ctx, &pb.ExpectedRack{RackId: &pb.RackId{Id: "rack-1"}})
	wantStatus(t, err, codes.AlreadyExists, "expected_rack already exists: rack-1")
	_, err = s.AddExpectedRack(ctx, &pb.ExpectedRack{RackId: &pb.RackId{Id: "rack-9"}})
	wantStatus(t, err, codes.InvalidArgument, "no expected rack group contains rack rack-9")
	_, err = s.AddExpectedRack(ctx, &pb.ExpectedRack{})
	wantStatus(t, err, codes.InvalidArgument, "rack_id is required")
	_, err = s.GetExpectedRack(ctx, &pb.ExpectedRackRequest{RackId: "rack-9"})
	wantStatus(t, err, codes.NotFound, "expected_rack not found: rack-9")
	racks, err := s.GetAllExpectedRacks(ctx, &emptypb.Empty{})
	if err != nil || len(racks.ExpectedRacks) != 1 {
		t.Errorf("all racks = %v, %v", racks, err)
	}
}
