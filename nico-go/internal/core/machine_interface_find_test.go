package core

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// TestFindIfInterfaces: the interface DiscoverDhcp created is returned by id
// (machine-a-tron's request, api_client.rs:276), by address and in the full
// list, with the fields Core fills.
func TestFindIfInterfaces(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	seg := newDhcpTestSegment(t, s, "findif-underlay", "underlay", "10.99.1.0/24", "10.99.1.1", "dynamic")
	const macAddr = "02:62:00:00:01:01"
	record, err := dhcpDiscover(s, macAddr, "10.99.1.1")
	if err != nil {
		t.Fatal(err)
	}
	interfaceID := record.GetMachineInterfaceId().GetValue()

	list, err := s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{Id: &pb.MachineInterfaceId{Value: interfaceID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Interfaces) != 1 {
		t.Fatalf("interfaces = %d", len(list.Interfaces))
	}
	got := list.Interfaces[0]
	if got.GetId().GetValue() != interfaceID || got.GetSegmentId().GetValue() != seg.ID || got.GetDomainId().GetValue() != seg.DomainID ||
		got.MacAddress != "02:62:00:00:01:01" || !got.PrimaryInterface || got.MachineId != nil || got.AttachedDpuMachineId != nil ||
		len(got.Address) != 1 || got.Address[0] != record.GetAddress() || got.Hostname == "" || got.Created == nil || got.LastDhcp == nil ||
		got.IsBmc == nil || *got.IsBmc || got.GetInterfaceType() != pb.InterfaceType_INTERFACE_TYPE_DATA ||
		got.AssociationType == nil || *got.AssociationType != pb.InterfaceAssociationType_NONE ||
		got.PowerShelfId != nil || got.SwitchId != nil || got.Vendor != nil {
		t.Fatalf("interface = %v (dhcp record %v)", got, record)
	}

	byIP, err := s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{Ip: ptr(record.GetAddress())})
	if err != nil {
		t.Fatal(err)
	}
	if len(byIP.Interfaces) != 1 || byIP.Interfaces[0].GetId().GetValue() != interfaceID {
		t.Fatalf("by ip = %v", byIP)
	}
	// The id wins when both are given.
	both, err := s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{Id: &pb.MachineInterfaceId{Value: interfaceID}, Ip: ptr("10.99.1.250")})
	if err != nil || len(both.Interfaces) != 1 {
		t.Fatalf("id and ip = %v, %v", both, err)
	}

	all, err := s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if want := dhcpTestCount(t, s, `SELECT count(*) FROM machine_interfaces`); len(all.Interfaces) != want {
		t.Fatalf("all interfaces = %d, table has %d", len(all.Interfaces), want)
	}
	found := false
	for _, i := range all.Interfaces {
		found = found || i.GetId().GetValue() == interfaceID
	}
	if !found {
		t.Fatal("the interface is missing from the full list")
	}

	const missing = "6a3ccd2c-1d0e-4f6b-8f65-000000000062"
	_, err = s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{Id: &pb.MachineInterfaceId{Value: missing}})
	wantStatus(t, err, codes.NotFound, "Machine Interface not found: "+missing)
	_, err = s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{Ip: ptr("10.99.1.250")})
	wantStatus(t, err, codes.Internal, "internal error: no machine interface with IP 10.99.1.250 was found")
	_, err = s.FindInterfaces(ctx, &pb.InterfaceSearchQuery{Ip: ptr("not an ip")})
	wantStatus(t, err, codes.Internal, "internal error: could not marshall an IP from the request")
}
