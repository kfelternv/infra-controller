// Package grpcapi serves the part of NICo Core's Forge gRPC API that
// machine-a-tron, the site health probe and the scale-test runner call. Every
// other RPC answers Unimplemented.
package grpcapi

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/site"
	"github.com/NVIDIA/infra-controller/nico-go/internal/store"
)

// Server implements pb.ForgeServer on top of a site.
type Server struct {
	pb.UnimplementedForgeServer
	site     *site.Site
	firmware *store.Table[*pb.HostFirmwareConfigResponse]
}

// New returns a Forge server for s.
func New(s *site.Site) *Server {
	return &Server{site: s, firmware: store.NewTable[*pb.HostFirmwareConfigResponse]()}
}

func rpcError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, site.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, site.ErrAlreadyExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, site.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, site.ErrPrecondition):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, site.ErrExhausted):
		return status.Error(codes.ResourceExhausted, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

func empty(err error) (*emptypb.Empty, error) {
	if err != nil {
		return nil, rpcError(err)
	}
	return &emptypb.Empty{}, nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func machineID(id string) *pb.MachineId {
	if id == "" {
		return nil
	}
	return &pb.MachineId{Id: id}
}

func rackID(id string) *pb.RackId {
	if id == "" {
		return nil
	}
	return &pb.RackId{Id: id}
}

func stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// Version reports the build version.
func (s *Server) Version(_ context.Context, req *pb.VersionRequest) (*pb.BuildInfo, error) {
	info := &pb.BuildInfo{BuildVersion: s.site.Version()}
	if req.GetDisplayConfig() {
		info.RuntimeConfig = &pb.RuntimeConfig{}
	}
	return info, nil
}

// ---- expected inventory ----

// AddExpectedRackGroup stores a rack group.
func (s *Server) AddExpectedRackGroup(_ context.Context, req *pb.ExpectedRackGroup) (*emptypb.Empty, error) {
	g := site.ExpectedRackGroup{ID: req.GetRackGroupId().GetId(), Topology: req.GetTopology(), Protocol: req.GetProtocol()}
	for _, r := range req.GetRacks() {
		rack := site.RackGroupRack{RackID: r.GetRackId().GetId()}
		for _, m := range r.GetMembers() {
			rack.Members = append(rack.Members, site.RackMember{Type: m.GetType(), Manufacturer: m.GetManufacturer(), ID: m.GetId(), Position: m.Position})
		}
		g.Racks = append(g.Racks, rack)
	}
	return empty(s.site.AddExpectedRackGroup(g))
}

func rackGroupProto(g site.ExpectedRackGroup) *pb.ExpectedRackGroup {
	out := &pb.ExpectedRackGroup{RackGroupId: &pb.RackGroupId{Id: g.ID}, Topology: g.Topology, Protocol: g.Protocol}
	for _, r := range g.Racks {
		rack := &pb.ExpectedRackGroupRack{RackId: rackID(r.RackID)}
		for _, m := range r.Members {
			rack.Members = append(rack.Members, &pb.ExpectedRackGroupMember{Type: m.Type, Manufacturer: m.Manufacturer, Id: m.ID, Position: m.Position})
		}
		out.Racks = append(out.Racks, rack)
	}
	return out
}

// GetExpectedRackGroup returns one rack group.
func (s *Server) GetExpectedRackGroup(_ context.Context, req *pb.ExpectedRackGroupRequest) (*pb.ExpectedRackGroup, error) {
	g, ok := s.site.ExpectedRackGroup(req.GetRackGroupId())
	if !ok {
		return nil, status.Errorf(codes.NotFound, "rack group %s not found", req.GetRackGroupId())
	}
	return rackGroupProto(g), nil
}

// GetAllExpectedRackGroups returns every rack group.
func (s *Server) GetAllExpectedRackGroups(context.Context, *emptypb.Empty) (*pb.ExpectedRackGroupList, error) {
	out := &pb.ExpectedRackGroupList{}
	for _, g := range s.site.ExpectedRackGroups() {
		out.ExpectedRackGroups = append(out.ExpectedRackGroups, rackGroupProto(g))
	}
	return out, nil
}

// AddExpectedRack stores a rack.
func (s *Server) AddExpectedRack(_ context.Context, req *pb.ExpectedRack) (*emptypb.Empty, error) {
	return empty(s.site.AddExpectedRack(site.ExpectedRack{
		RackID: req.GetRackId().GetId(), ProfileID: req.GetRackProfileId().GetId(), GroupID: req.GetRackGroupId().GetId(),
	}))
}

func rackProto(r site.ExpectedRack) *pb.ExpectedRack {
	out := &pb.ExpectedRack{RackId: rackID(r.RackID)}
	if r.ProfileID != "" {
		out.RackProfileId = &pb.RackProfileId{Id: r.ProfileID}
	}
	if r.GroupID != "" {
		out.RackGroupId = &pb.RackGroupId{Id: r.GroupID}
	}
	return out
}

// GetExpectedRack returns one rack.
func (s *Server) GetExpectedRack(_ context.Context, req *pb.ExpectedRackRequest) (*pb.ExpectedRack, error) {
	r, ok := s.site.ExpectedRack(req.GetRackId())
	if !ok {
		return nil, status.Errorf(codes.NotFound, "rack %s not found", req.GetRackId())
	}
	return rackProto(r), nil
}

// GetAllExpectedRacks returns every rack.
func (s *Server) GetAllExpectedRacks(context.Context, *emptypb.Empty) (*pb.ExpectedRackList, error) {
	out := &pb.ExpectedRackList{}
	for _, r := range s.site.ExpectedRacks() {
		out.ExpectedRacks = append(out.ExpectedRacks, rackProto(r))
	}
	return out, nil
}

// AddExpectedMachine stores an expected host.
func (s *Server) AddExpectedMachine(_ context.Context, req *pb.ExpectedMachine) (*emptypb.Empty, error) {
	m := site.ExpectedMachine{
		ID: req.GetId().GetValue(), BMCMac: req.GetBmcMacAddress(), BMCUser: req.GetBmcUsername(),
		BMCPassword: req.GetBmcPassword(), Serial: req.GetChassisSerialNumber(), RackID: req.GetRackId().GetId(),
		DPFEnabled: req.GetDpfEnabled() || req.GetIsDpfEnabled(),
	}
	for _, nic := range req.GetHostNics() {
		m.NICMacs = append(m.NICMacs, nic.GetMacAddress())
	}
	return empty(s.site.AddExpectedMachine(m))
}

// GetAllExpectedMachines returns every expected host.
func (s *Server) GetAllExpectedMachines(context.Context, *emptypb.Empty) (*pb.ExpectedMachineList, error) {
	out := &pb.ExpectedMachineList{}
	for _, m := range s.site.ExpectedMachines() {
		out.ExpectedMachines = append(out.ExpectedMachines, &pb.ExpectedMachine{
			Id: &pb.UUID{Value: m.ID}, BmcMacAddress: m.BMCMac, BmcUsername: m.BMCUser,
			ChassisSerialNumber: m.Serial, RackId: rackID(m.RackID), DpfEnabled: m.DPFEnabled,
		})
	}
	return out, nil
}

// GetAllExpectedMachinesLinked returns every expected host with the endpoint
// and machine it is linked to.
func (s *Server) GetAllExpectedMachinesLinked(context.Context, *emptypb.Empty) (*pb.LinkedExpectedMachineList, error) {
	out := &pb.LinkedExpectedMachineList{}
	for _, m := range s.site.ExpectedMachines() {
		out.ExpectedMachines = append(out.ExpectedMachines, &pb.LinkedExpectedMachine{
			ChassisSerialNumber: m.Serial, BmcMacAddress: m.BMCMac, ExpectedMachineId: &pb.UUID{Value: m.ID},
			ExploredEndpointAddress: optional(m.ExploredAddress), MachineId: machineID(m.MachineID),
		})
	}
	return out, nil
}

func expectedDevice(mac, user, password, serial, rack string, id *pb.UUID, nvos []string) site.ExpectedDevice {
	return site.ExpectedDevice{ID: id.GetValue(), BMCMac: mac, BMCUser: user, BMCPassword: password, Serial: serial, RackID: rack, NVOSMacs: nvos}
}

// AddExpectedSwitch stores an expected switch.
func (s *Server) AddExpectedSwitch(_ context.Context, req *pb.ExpectedSwitch) (*emptypb.Empty, error) {
	var nvos []string
	for _, i := range req.GetNvosInterfaces() {
		nvos = append(nvos, i.GetMacAddress())
	}
	return empty(s.site.AddExpectedSwitch(expectedDevice(req.GetBmcMacAddress(), req.GetBmcUsername(), req.GetBmcPassword(),
		req.GetSwitchSerialNumber(), req.GetRackId().GetId(), req.GetExpectedSwitchId(), nvos)))
}

// GetAllExpectedSwitches returns every expected switch.
func (s *Server) GetAllExpectedSwitches(context.Context, *emptypb.Empty) (*pb.ExpectedSwitchList, error) {
	out := &pb.ExpectedSwitchList{}
	for _, d := range s.site.ExpectedSwitches() {
		out.ExpectedSwitches = append(out.ExpectedSwitches, &pb.ExpectedSwitch{
			ExpectedSwitchId: &pb.UUID{Value: d.ID}, BmcMacAddress: d.BMCMac, BmcUsername: d.BMCUser,
			SwitchSerialNumber: d.Serial, RackId: rackID(d.RackID),
		})
	}
	return out, nil
}

// GetAllExpectedSwitchesLinked returns every expected switch with its links.
func (s *Server) GetAllExpectedSwitchesLinked(context.Context, *emptypb.Empty) (*pb.LinkedExpectedSwitchList, error) {
	out := &pb.LinkedExpectedSwitchList{}
	for _, d := range s.site.ExpectedSwitches() {
		linked := &pb.LinkedExpectedSwitch{
			SwitchSerialNumber: d.Serial, BmcMacAddress: d.BMCMac, ExpectedSwitchId: &pb.UUID{Value: d.ID},
			ExploredEndpointAddress: optional(d.ExploredAddress), RackId: rackID(d.RackID),
		}
		if d.DeviceID != "" {
			linked.SwitchId = &pb.SwitchId{Id: d.DeviceID}
		}
		out.ExpectedSwitches = append(out.ExpectedSwitches, linked)
	}
	return out, nil
}

// AddExpectedPowerShelf stores an expected power shelf.
func (s *Server) AddExpectedPowerShelf(_ context.Context, req *pb.ExpectedPowerShelf) (*emptypb.Empty, error) {
	return empty(s.site.AddExpectedPowerShelf(expectedDevice(req.GetBmcMacAddress(), req.GetBmcUsername(), req.GetBmcPassword(),
		req.GetShelfSerialNumber(), req.GetRackId().GetId(), req.GetExpectedPowerShelfId(), nil)))
}

// GetAllExpectedPowerShelves returns every expected power shelf.
func (s *Server) GetAllExpectedPowerShelves(context.Context, *emptypb.Empty) (*pb.ExpectedPowerShelfList, error) {
	out := &pb.ExpectedPowerShelfList{}
	for _, d := range s.site.ExpectedPowerShelves() {
		out.ExpectedPowerShelves = append(out.ExpectedPowerShelves, &pb.ExpectedPowerShelf{
			ExpectedPowerShelfId: &pb.UUID{Value: d.ID}, BmcMacAddress: d.BMCMac, BmcUsername: d.BMCUser,
			ShelfSerialNumber: d.Serial, RackId: rackID(d.RackID),
		})
	}
	return out, nil
}

// GetAllExpectedPowerShelvesLinked returns every expected power shelf with
// its links.
func (s *Server) GetAllExpectedPowerShelvesLinked(context.Context, *emptypb.Empty) (*pb.LinkedExpectedPowerShelfList, error) {
	out := &pb.LinkedExpectedPowerShelfList{}
	for _, d := range s.site.ExpectedPowerShelves() {
		linked := &pb.LinkedExpectedPowerShelf{
			ShelfSerialNumber: d.Serial, BmcMacAddress: d.BMCMac, ExpectedPowerShelfId: &pb.UUID{Value: d.ID},
			ExploredEndpointAddress: optional(d.ExploredAddress), RackId: rackID(d.RackID),
		}
		if d.DeviceID != "" {
			linked.PowerShelfId = &pb.PowerShelfId{Id: d.DeviceID}
		}
		out.ExpectedPowerShelves = append(out.ExpectedPowerShelves, linked)
	}
	return out, nil
}

// ---- machine bring-up ----

// DiscoverDhcp answers a DHCP discovery with a stable lease.
func (s *Server) DiscoverDhcp(_ context.Context, req *pb.DhcpDiscovery) (*pb.DhcpRecord, error) {
	lease, err := s.site.DiscoverDHCP(req.GetMacAddress(), req.GetVendorString())
	if err != nil {
		return nil, rpcError(err)
	}
	return &pb.DhcpRecord{
		MachineId:          machineID(lease.MachineID),
		MachineInterfaceId: &pb.MachineInterfaceId{Value: lease.InterfaceID},
		MacAddress:         lease.MAC,
		Address:            lease.IP,
		Prefix:             lease.Prefix,
		Gateway:            &lease.Gateway,
		Mtu:                1500,
	}, nil
}

// GetPxeInstructions returns the iPXE script for a booting machine.
func (s *Server) GetPxeInstructions(_ context.Context, req *pb.PxeInstructionRequest) (*pb.PxeInstructions, error) {
	clientIP := req.GetClientIp()
	if clientIP == "" {
		if iface, ok := s.site.Interface(req.GetInterfaceId().GetValue()); ok {
			clientIP = iface.IP
		}
	}
	script, err := s.site.PXEScript(clientIP, req.GetArch() == pb.MachineArchitecture_ARM)
	if err != nil {
		return nil, rpcError(err)
	}
	return &pb.PxeInstructions{PxeScript: script}, nil
}

// DiscoverMachine registers the machine an agent runs on.
func (s *Server) DiscoverMachine(_ context.Context, req *pb.MachineDiscoveryInfo) (*pb.MachineDiscoveryResult, error) {
	info := req.GetInfo()
	if info == nil {
		return nil, status.Error(codes.InvalidArgument, "discovery data is required")
	}
	dmi := info.GetDmiData()
	d := site.Discovery{
		InterfaceID: req.GetMachineInterfaceId().GetValue(),
		DPU:         req.GetDiscoveryReporter() == pb.MachineDiscoveryReporter_MACHINE_DISCOVERY_REPORTER_DPU_AGENT || info.GetDpuInfo() != nil,
		Vendor:      dmi.GetSysVendor(),
		Model:       dmi.GetProductName(),
		BIOSVersion: dmi.GetBiosVersion(),
		FactoryMac:  info.GetDpuInfo().GetFactoryMacAddress(),
		TPMEKCert:   info.GetTpmEkCertificate(),
	}
	if d.DPU {
		d.Serial = dmi.GetProductSerial()
	} else {
		d.Serial = dmi.GetChassisSerial()
	}
	for _, nic := range info.GetNetworkInterfaces() {
		d.NICMacs = append(d.NICMacs, nic.GetMacAddress())
	}
	id, err := s.site.DiscoverMachine(d)
	if err != nil {
		return nil, rpcError(err)
	}
	return &pb.MachineDiscoveryResult{MachineId: machineID(id), MachineInterfaceId: req.GetMachineInterfaceId()}, nil
}

// RebootCompleted records that a host booted.
func (s *Server) RebootCompleted(_ context.Context, req *pb.MachineRebootCompletedRequest) (*pb.MachineRebootCompletedResponse, error) {
	if err := s.site.RebootCompleted(req.GetMachineId().GetId()); err != nil {
		return nil, rpcError(err)
	}
	return &pb.MachineRebootCompletedResponse{}, nil
}

// ForgeAgentControl tells an agent what to do next.
func (s *Server) ForgeAgentControl(_ context.Context, req *pb.ForgeAgentControlRequest) (*pb.ForgeAgentControlResponse, error) {
	action, validationID, err := s.site.AgentControl(req.GetMachineId().GetId())
	if err != nil {
		return nil, rpcError(err)
	}
	resp := &pb.ForgeAgentControlResponse{}
	switch action {
	case site.ActionDiscovery:
		resp.Action = &pb.ForgeAgentControlResponse_Discovery_{Discovery: &pb.ForgeAgentControlResponse_Discovery{}}
	case site.ActionValidation:
		resp.Action = &pb.ForgeAgentControlResponse_MachineValidation_{MachineValidation: &pb.ForgeAgentControlResponse_MachineValidation{
			IsEnabled: true, Context: "Discovery", ValidationId: &pb.MachineValidationId{Value: validationID},
		}}
	case site.ActionReset:
		resp.Action = &pb.ForgeAgentControlResponse_Reset_{Reset_: &pb.ForgeAgentControlResponse_Reset{}}
	default:
		resp.Action = &pb.ForgeAgentControlResponse_Noop_{Noop: &pb.ForgeAgentControlResponse_Noop{}}
	}
	return resp, nil
}

// DiscoveryCompleted moves a machine past discovery.
func (s *Server) DiscoveryCompleted(_ context.Context, req *pb.MachineDiscoveryCompletedRequest) (*pb.MachineDiscoveryCompletedResponse, error) {
	if err := s.site.DiscoveryCompleted(req.GetMachineId().GetId()); err != nil {
		return nil, rpcError(err)
	}
	return &pb.MachineDiscoveryCompletedResponse{}, nil
}

// MachineValidationCompleted finishes a host's validation.
func (s *Server) MachineValidationCompleted(_ context.Context, req *pb.MachineValidationCompletedRequest) (*pb.MachineValidationCompletedResponse, error) {
	if err := s.site.ValidationCompleted(req.GetMachineId().GetId(), req.GetMachineValidationError()); err != nil {
		return nil, rpcError(err)
	}
	return &pb.MachineValidationCompletedResponse{}, nil
}

// CleanupMachineCompleted returns a released host to Ready.
func (s *Server) CleanupMachineCompleted(_ context.Context, req *pb.MachineCleanupInfo) (*pb.MachineCleanupResult, error) {
	if err := s.site.CleanupCompleted(req.GetMachineId().GetId()); err != nil {
		return nil, rpcError(err)
	}
	return &pb.MachineCleanupResult{}, nil
}

// GetManagedHostNetworkConfig returns a DPU's network configuration.
func (s *Server) GetManagedHostNetworkConfig(_ context.Context, req *pb.ManagedHostNetworkConfigRequest) (*pb.ManagedHostNetworkConfigResponse, error) {
	cfg, err := s.site.NetworkConfig(req.GetDpuMachineId().GetId())
	if err != nil {
		return nil, rpcError(err)
	}
	resp := &pb.ManagedHostNetworkConfigResponse{
		ManagedHostConfigVersion:     cfg.Version,
		InstanceNetworkConfigVersion: cfg.Version,
		UseAdminNetwork:              true,
		AdminInterface: &pb.FlatInterfaceConfig{
			FunctionType:    pb.InterfaceFunctionType_PHYSICAL_FUNCTION,
			Ip:              &cfg.AdminIP,
			InterfacePrefix: &cfg.Prefix,
			Prefix:          &cfg.Prefix,
			Gateway:         &cfg.Gateway,
		},
		HostInterfaceId: &cfg.HostInterfaceID,
		IsPrimaryDpu:    cfg.Primary,
		EnableDhcp:      true,
	}
	if cfg.InstanceID != "" {
		resp.InstanceId = &pb.InstanceId{Value: cfg.InstanceID}
	}
	return resp, nil
}

// RecordDpuNetworkStatus stores a DPU agent's observation.
func (s *Server) RecordDpuNetworkStatus(_ context.Context, req *pb.DpuNetworkStatus) (*emptypb.Empty, error) {
	return empty(s.site.RecordNetworkStatus(req.GetDpuMachineId().GetId(), req.GetDpuAgentVersion()))
}

// ScoutStream holds Scout's stream open. nico-go sends Scout no requests on
// it; accepting it keeps every simulated host from reconnecting each ten
// seconds.
func (s *Server) ScoutStream(stream grpc.BidiStreamingServer[pb.ScoutStreamApiBoundMessage, pb.ScoutStreamScoutBoundMessage]) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// ---- machine reads ----

// FindMachineIds lists machine ids.
func (s *Server) FindMachineIds(_ context.Context, req *pb.MachineSearchConfig) (*pb.MachineIdList, error) {
	ids := s.site.MachineIDs(req.GetIncludeDpus(), req.GetExcludeHosts())
	out := &pb.MachineIdList{MachineIds: make([]*pb.MachineId, len(ids))}
	for i, id := range ids {
		out.MachineIds[i] = &pb.MachineId{Id: id}
	}
	return out, nil
}

func ids(in []*pb.MachineId) []string {
	out := make([]string, len(in))
	for i, id := range in {
		out[i] = id.GetId()
	}
	return out
}

func machineIDs(in []string) []*pb.MachineId {
	out := make([]*pb.MachineId, len(in))
	for i, id := range in {
		out[i] = &pb.MachineId{Id: id}
	}
	return out
}

func labelsProto(labels map[string]string) []*pb.Label {
	out := make([]*pb.Label, 0, len(labels))
	for k, v := range labels {
		out = append(out, &pb.Label{Key: k, Value: proto.String(v)})
	}
	return out
}

func (s *Server) machineProto(m site.Machine) *pb.Machine {
	out := &pb.Machine{
		Id:           &pb.MachineId{Id: m.ID},
		State:        s.site.MachineState(m),
		StateVersion: versionString(m.StateVersion, m.Updated),
		MachineType:  pb.MachineType_HOST,
		RackId:       rackID(m.RackID),
		Metadata:     &pb.Metadata{Name: m.ID, Labels: labelsProto(m.Labels)},
		Config:       &pb.MachineConfig{InstanceTypeId: optional(m.InstanceTypeID)},
		Status: &pb.MachineStatus{
			LastRebootTime:      stamp(m.LastReboot),
			LastObservationTime: stamp(m.LastObservation),
			DpuAgentVersion:     optional(m.AgentVersion),
			DiscoveryInfo: &pb.DiscoveryInfo{DmiData: &pb.DmiData{
				SysVendor: m.Vendor, ProductName: m.Model, BiosVersion: m.BIOSVersion,
				ProductSerial: m.Serial, ChassisSerial: m.Serial,
			}},
		},
	}
	if m.Reason != "" {
		out.StateReason = &pb.ControllerStateReason{OutcomeMsg: &m.Reason}
	}
	if m.Kind == site.DPU {
		out.MachineType = pb.MachineType_DPU
		out.Status.AssociatedHostMachineId = machineID(m.HostID)
	} else {
		out.Status.AssociatedDpuMachineIds = machineIDs(m.DPUIDs)
		out.BmcInfo = &pb.BmcInfo{Ip: optional(m.BMCIP), Mac: optional(m.BMCMac)}
	}
	return out
}

func versionString(n uint64, t time.Time) string {
	return "V" + itoa(n) + "-T" + itoa(uint64(t.UnixMicro()))
}

func itoa(n uint64) string {
	var buf [20]byte
	i := len(buf)
	for {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
		if n == 0 {
			return string(buf[i:])
		}
	}
}

// FindMachinesByIds returns full machine records.
func (s *Server) FindMachinesByIds(_ context.Context, req *pb.MachinesByIdsRequest) (*pb.MachineList, error) {
	machines := s.site.Machines(ids(req.GetMachineIds()))
	out := &pb.MachineList{Machines: make([]*pb.Machine, len(machines))}
	for i, m := range machines {
		out.Machines[i] = s.machineProto(m)
	}
	return out, nil
}

// FindHostStatesByIds returns the compact host read the site health probe
// prefers.
func (s *Server) FindHostStatesByIds(_ context.Context, req *pb.HostStatesByIdsRequest) (*pb.HostStateList, error) {
	if len(req.GetHostIds()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "host_ids must not be empty")
	}
	out := &pb.HostStateList{ReadAt: timestamppb.Now()}
	for _, m := range s.site.Machines(ids(req.GetHostIds())) {
		if m.Kind != site.Host {
			continue
		}
		allocatable, reason := s.site.Allocatable(m)
		host := &pb.HostState{
			Id:             &pb.MachineId{Id: m.ID},
			State:          m.State,
			StateVersion:   versionString(m.StateVersion, m.Updated),
			RackId:         rackID(m.RackID),
			InstanceTypeId: optional(m.InstanceTypeID),
			BmcIp:          optional(m.BMCIP),
			BmcMac:         optional(m.BMCMac),
			DpuIds:         machineIDs(m.DPUIDs),
			UpdateComplete: true,
			Allocation:     &pb.HostAllocation{Allocatable: allocatable, BlockingReason: optional(reason)},
			Update:         &pb.HostUpdateEligibility{Eligible: allocatable, BlockingReason: optional(reason)},
			Explored: &pb.HostExploredFirmware{
				Address: m.BMCIP, Vendor: optional(m.Vendor), Model: optional(m.Model),
				UefiVersion: optional(m.BIOSVersion), ReportAt: stamp(m.Created),
			},
			FirmwareUpdateWindowStart: stamp(m.FirmwareStart),
			FirmwareUpdateWindowEnd:   stamp(m.FirmwareEnd),
			FirmwareUpdateWindowKnown: true,
		}
		if m.Reason != "" {
			host.StateReason = &pb.ControllerStateReason{OutcomeMsg: &m.Reason}
		}
		out.Hosts = append(out.Hosts, host)
	}
	return out, nil
}

// ListHostsWaitingForReprovisioning reports none: nico-go does not
// reprovision hosts.
func (s *Server) ListHostsWaitingForReprovisioning(context.Context, *pb.HostReprovisioningListRequest) (*pb.HostReprovisioningListResponse, error) {
	return &pb.HostReprovisioningListResponse{}, nil
}

// ---- switches, power shelves, racks ----

func lifecycle(tag string) *pb.LifecycleStatus {
	return &pb.LifecycleStatus{State: `{"state":"` + tag + `"}`, Version: "V1-T0"}
}

// FindSwitchIds lists switch ids.
func (s *Server) FindSwitchIds(context.Context, *pb.SwitchSearchFilter) (*pb.SwitchIdList, error) {
	out := &pb.SwitchIdList{}
	for _, d := range s.site.Switches(nil) {
		out.Ids = append(out.Ids, &pb.SwitchId{Id: d.ID})
	}
	return out, nil
}

// FindSwitchesByIds returns switches.
func (s *Server) FindSwitchesByIds(_ context.Context, req *pb.SwitchesByIdsRequest) (*pb.SwitchList, error) {
	want := make([]string, len(req.GetSwitchIds()))
	for i, id := range req.GetSwitchIds() {
		want[i] = id.GetId()
	}
	out := &pb.SwitchList{}
	for _, d := range s.site.Switches(want) {
		out.Switches = append(out.Switches, &pb.Switch{
			Id: &pb.SwitchId{Id: d.ID}, ControllerState: d.State, RackId: rackID(d.RackID),
			BmcInfo: &pb.BmcInfo{Ip: optional(d.BMCIP), Mac: optional(d.BMCMac)},
			Status:  &pb.SwitchStatus{Lifecycle: lifecycle(d.State), SerialNumber: optional(d.Serial)},
		})
	}
	return out, nil
}

// FindPowerShelfIds lists power shelf ids.
func (s *Server) FindPowerShelfIds(context.Context, *pb.PowerShelfSearchFilter) (*pb.PowerShelfIdList, error) {
	out := &pb.PowerShelfIdList{}
	for _, d := range s.site.PowerShelves(nil) {
		out.Ids = append(out.Ids, &pb.PowerShelfId{Id: d.ID})
	}
	return out, nil
}

// FindPowerShelvesByIds returns power shelves.
func (s *Server) FindPowerShelvesByIds(_ context.Context, req *pb.PowerShelvesByIdsRequest) (*pb.PowerShelfList, error) {
	want := make([]string, len(req.GetPowerShelfIds()))
	for i, id := range req.GetPowerShelfIds() {
		want[i] = id.GetId()
	}
	out := &pb.PowerShelfList{}
	for _, d := range s.site.PowerShelves(want) {
		out.PowerShelves = append(out.PowerShelves, &pb.PowerShelf{
			Id: &pb.PowerShelfId{Id: d.ID}, ControllerState: d.State, RackId: rackID(d.RackID),
			BmcInfo: &pb.BmcInfo{Ip: optional(d.BMCIP), Mac: optional(d.BMCMac)},
			Status:  &pb.PowerShelfStatus{Lifecycle: lifecycle(d.State)},
		})
	}
	return out, nil
}

// FindRackIds lists rack ids.
func (s *Server) FindRackIds(context.Context, *pb.RackSearchFilter) (*pb.RackIdList, error) {
	out := &pb.RackIdList{}
	for _, r := range s.site.ExpectedRacks() {
		out.RackIds = append(out.RackIds, &pb.RackId{Id: r.RackID})
	}
	return out, nil
}

// FindRacksByIds returns racks with their lifecycle state.
func (s *Server) FindRacksByIds(_ context.Context, req *pb.RacksByIdsRequest) (*pb.RackList, error) {
	out := &pb.RackList{}
	for _, id := range req.GetRackIds() {
		r, ok := s.site.ExpectedRack(id.GetId())
		if !ok {
			continue
		}
		tag := s.site.RackState(r.RackID)
		rack := &pb.Rack{
			Id: &pb.RackId{Id: r.RackID}, RackState: tag, Created: stamp(r.Created),
			Status: &pb.RackStatus{Lifecycle: lifecycle(tag)},
		}
		if r.GroupID != "" {
			rack.RackGroupId = &pb.RackGroupId{Id: r.GroupID}
		}
		out.Racks = append(out.Racks, rack)
	}
	return out, nil
}

// FindExploredEndpointsByIds returns the BMC endpoints with the given
// addresses. nico-go only records that an endpoint answered DHCP.
func (s *Server) FindExploredEndpointsByIds(_ context.Context, req *pb.ExploredEndpointsByIdsRequest) (*pb.ExploredEndpointList, error) {
	out := &pb.ExploredEndpointList{}
	for _, address := range req.GetEndpointIds() {
		out.Endpoints = append(out.Endpoints, &pb.ExploredEndpoint{Address: address, Report: &pb.EndpointExplorationReport{}})
	}
	return out, nil
}

// ---- instances ----

func instanceProto(i site.Instance) *pb.Instance {
	state := pb.TenantState_READY
	if i.Terminating {
		state = pb.TenantState_TERMINATING
	}
	return &pb.Instance{
		Id:             &pb.InstanceId{Value: i.ID},
		MachineId:      machineID(i.MachineID),
		InstanceTypeId: optional(i.InstanceTypeID),
		Metadata:       &pb.Metadata{Name: i.Name, Labels: labelsProto(i.Labels)},
		Config:         &pb.InstanceConfig{Tenant: &pb.TenantConfig{TenantOrganizationId: i.TenantOrg}},
		Status: &pb.InstanceStatus{
			Tenant:        &pb.InstanceTenantStatus{State: state},
			ConfigsSynced: pb.SyncState_SYNCED,
		},
	}
}

// AllocateInstance puts an instance on a Ready host.
func (s *Server) AllocateInstance(_ context.Context, req *pb.InstanceAllocationRequest) (*pb.Instance, error) {
	labels := map[string]string{}
	for _, l := range req.GetMetadata().GetLabels() {
		labels[l.GetKey()] = l.GetValue()
	}
	created, err := s.site.Allocate(site.AllocateRequest{
		NamePrefix: req.GetMetadata().GetName(), Count: 1, TenantOrg: req.GetConfig().GetTenant().GetTenantOrganizationId(),
		InstanceTypeID: req.GetInstanceTypeId(), MachineID: req.GetMachineId().GetId(), Labels: labels,
	})
	if err != nil {
		return nil, rpcError(err)
	}
	return instanceProto(created[0]), nil
}

// ReleaseInstance deletes an instance.
func (s *Server) ReleaseInstance(_ context.Context, req *pb.InstanceReleaseRequest) (*pb.InstanceReleaseResult, error) {
	if err := s.site.Release(req.GetId().GetValue()); err != nil {
		return nil, rpcError(err)
	}
	return &pb.InstanceReleaseResult{}, nil
}

// FindInstanceIds lists instance ids.
func (s *Server) FindInstanceIds(_ context.Context, req *pb.InstanceSearchFilter) (*pb.InstanceIdList, error) {
	out := &pb.InstanceIdList{}
	for _, i := range s.site.Instances(nil) {
		if org := req.GetTenantOrgId(); org != "" && i.TenantOrg != org {
			continue
		}
		out.InstanceIds = append(out.InstanceIds, &pb.InstanceId{Value: i.ID})
	}
	return out, nil
}

// FindInstancesByIds returns instances.
func (s *Server) FindInstancesByIds(_ context.Context, req *pb.InstancesByIdsRequest) (*pb.InstanceList, error) {
	want := make([]string, len(req.GetInstanceIds()))
	for i, id := range req.GetInstanceIds() {
		want[i] = id.GetValue()
	}
	out := &pb.InstanceList{}
	for _, i := range s.site.Instances(want) {
		out.Instances = append(out.Instances, instanceProto(i))
	}
	return out, nil
}

// ---- firmware configuration ----

func firmwareKey(vendor, model string) string {
	return strings.ToLower(vendor) + "/" + strings.ToLower(model)
}

// UpsertHostFirmwareConfig stores the firmware catalog of a vendor and model.
// nico-go keeps the catalog and the update windows; it does not run updates.
func (s *Server) UpsertHostFirmwareConfig(_ context.Context, req *pb.UpsertHostFirmwareConfigRequest) (*pb.HostFirmwareConfigResponse, error) {
	if req.GetVendor() == "" || req.GetModel() == "" {
		return nil, status.Error(codes.InvalidArgument, "vendor and model are required")
	}
	now := timestamppb.Now()
	cfg := &pb.HostFirmwareConfigResponse{
		Vendor: req.GetVendor(), Model: req.GetModel(), ExplicitStartNeeded: req.GetExplicitStartNeeded(),
		Ordering: req.GetOrdering(), ComponentOrdering: req.GetComponentOrdering(), CreatedAt: now, UpdatedAt: now,
	}
	for _, c := range req.GetComponents() {
		cfg.Components = append(cfg.Components, &pb.HostFirmwareComponentConfigResponse{
			Type: c.GetType(), Firmware: c.GetFirmware(), PreingestUpgradeWhenBelow: c.PreingestUpgradeWhenBelow, DriveModel: c.DriveModel,
		})
	}
	key := firmwareKey(req.GetVendor(), req.GetModel())
	if old, ok := s.firmware.Get(key); ok {
		cfg.CreatedAt = old.GetCreatedAt()
	}
	s.firmware.Put(key, cfg)
	return cfg, nil
}

// GetDesiredFirmwareVersions returns the default version of each component
// in the catalog.
func (s *Server) GetDesiredFirmwareVersions(context.Context, *pb.GetDesiredFirmwareVersionsRequest) (*pb.GetDesiredFirmwareVersionsResponse, error) {
	out := &pb.GetDesiredFirmwareVersionsResponse{}
	for _, cfg := range s.firmware.All() {
		entry := &pb.DesiredFirmwareVersionEntry{Vendor: cfg.GetVendor(), Model: cfg.GetModel(), ComponentVersions: map[string]string{}}
		for _, c := range cfg.GetComponents() {
			name := strings.ToLower(strings.TrimPrefix(c.GetType().String(), "HOST_FIRMWARE_COMPONENT_TYPE_"))
			name = strings.ReplaceAll(name, "_", "")
			for _, fw := range c.GetFirmware() {
				if fw.GetDefault() {
					entry.ComponentVersions[name] = fw.GetVersion()
				}
			}
		}
		out.Entries = append(out.Entries, entry)
	}
	return out, nil
}

// SetFirmwareUpdateTimeWindow opens or closes the firmware window of hosts.
func (s *Server) SetFirmwareUpdateTimeWindow(_ context.Context, req *pb.SetFirmwareUpdateTimeWindowRequest) (*pb.SetFirmwareUpdateTimeWindowResponse, error) {
	var start, end time.Time
	if ts := req.GetStartTimestamp(); ts.GetSeconds() != 0 {
		start = ts.AsTime()
	}
	if ts := req.GetEndTimestamp(); ts.GetSeconds() != 0 {
		end = ts.AsTime()
	}
	if err := s.site.SetFirmwareWindow(ids(req.GetMachineIds()), start, end); err != nil {
		return nil, rpcError(err)
	}
	return &pb.SetFirmwareUpdateTimeWindowResponse{}, nil
}
