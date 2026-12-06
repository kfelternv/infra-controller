package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindInterfaces is handlers::machine_interface::find_interfaces
// (crates/api-core/src/handlers/machine_interface.rs:32). The simulated
// machines of machine-a-tron call it with an interface id after DHCP.

// findifScan reads rows of machine_interface_snapshot_query!() into
// rpc::MachineInterface (`From<MachineInterfaceSnapshot>`,
// crates/rpc/src/model/machine/mod.rs:550).
func findifScan(rows *sql.Rows, err error) ([]*pb.MachineInterface, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.MachineInterface
	for rows.Next() {
		var (
			id, segmentID, hostname, macText, addresses, vendors string
			dpu, machine, domain, boot, shelf, sw                sql.NullString
			association, interfaceType, segmentType              sql.NullString
			primary                                              bool
			created                                              time.Time
			lastDhcp                                             sql.NullTime
		)
		if err := rows.Scan(&id, &dpu, &machine, &segmentID, &domain, &hostname, &interfaceType, &macText,
			&boot, &primary, &created, &lastDhcp, &shelf, &sw, &association, &addresses, &vendors, &segmentType); err != nil {
			return nil, err
		}
		m, err := mustMAC(macText)
		if err != nil {
			return nil, err
		}
		isBmc := interfaceType.String == "Bmc"
		kind := pb.InterfaceType_INTERFACE_TYPE_DATA
		if isBmc {
			kind = pb.InterfaceType_INTERFACE_TYPE_BMC
		}
		iface := &pb.MachineInterface{
			Id:               &pb.MachineInterfaceId{Value: id},
			SegmentId:        &pb.NetworkSegmentId{Value: segmentID},
			Hostname:         hostname,
			MacAddress:       m.String(),
			PrimaryInterface: primary,
			Created:          timestamppb.New(created),
			IsBmc:            &isBmc,
			InterfaceType:    &kind,
		}
		if dpu.Valid {
			iface.AttachedDpuMachineId = &pb.MachineId{Id: dpu.String}
		}
		if machine.Valid {
			iface.MachineId = &pb.MachineId{Id: machine.String}
		}
		if domain.Valid {
			iface.DomainId = &pb.DomainId{Value: domain.String}
		}
		if shelf.Valid {
			iface.PowerShelfId = &pb.PowerShelfId{Id: shelf.String}
		}
		if sw.Valid {
			iface.SwitchId = &pb.SwitchId{Id: sw.String}
		}
		if lastDhcp.Valid {
			iface.LastDhcp = timestamppb.New(lastDhcp.Time)
		}
		if association.Valid {
			var a pb.InterfaceAssociationType
			switch association.String {
			case "None":
				a = pb.InterfaceAssociationType_NONE
			case "Machine":
				a = pb.InterfaceAssociationType_MACHINE
			case "Switch":
				a = pb.InterfaceAssociationType_SWITCH
			case "PowerShelf":
				a = pb.InterfaceAssociationType_POWERSHELF
			default:
				return nil, errors.New("unknown association_type " + association.String)
			}
			iface.AssociationType = &a
		}
		var addressList []string
		if err := json.Unmarshal([]byte(addresses), &addressList); err != nil {
			return nil, err
		}
		for _, text := range addressList {
			a, err := dbIP(text)
			if err != nil {
				return nil, err
			}
			iface.Address = append(iface.Address, a.String())
		}
		var vendorList []*string
		if err := json.Unmarshal([]byte(vendors), &vendorList); err != nil {
			return nil, err
		}
		// `vendors.last()`; a NULL vendor string does not decode in Core.
		if n := len(vendorList); n > 0 {
			if vendorList[n-1] == nil {
				return nil, errors.New("NULL dhcp_entries.vendor_string")
			}
			iface.Vendor = vendorList[n-1]
		}
		out = append(out, iface)
	}
	return out, rows.Err()
}

func (s *Server) FindInterfaces(ctx context.Context, req *pb.InterfaceSearchQuery) (*pb.InterfaceList, error) {
	switch {
	case req.GetId() != nil:
		// In Core a malformed id is rejected while the request is decoded.
		id, ok := parseUUID(req.GetId().GetValue())
		if !ok {
			return nil, invalidArg("invalid machine interface id: %s", req.GetId().GetValue())
		}
		// machine_interface::find_one (:899)
		list, err := findifScan(s.db.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.id=$1", id))
		if err != nil {
			return nil, coreStatus(err)
		}
		switch len(list) {
		case 0:
			return nil, notFound("Machine Interface", id)
		case 1:
			return &pb.InterfaceList{Interfaces: list}, nil
		}
		return nil, coreStatus(&findOneManyResultsError{id})
	case req.Ip != nil:
		ip, ok := parseIP(req.GetIp())
		if !ok {
			return nil, internalf("could not marshall an IP from the request")
		}
		// machine_interface::find_by_ip (:740): the first row.
		list, err := findifScan(s.db.QueryContext(ctx, interfaceByIPSQL, ip))
		if err != nil {
			return nil, coreStatus(err)
		}
		if len(list) == 0 {
			return nil, internalf("no machine interface with IP %s was found", ip)
		}
		return &pb.InterfaceList{Interfaces: list[:1]}, nil
	}
	// machine_interface::find_all (:787)
	list, err := findifScan(s.db.QueryContext(ctx, interfaceSnapshotSQL))
	if err != nil {
		return nil, coreStatus(err)
	}
	return &pb.InterfaceList{Interfaces: list}, nil
}
