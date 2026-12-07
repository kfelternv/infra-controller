package core

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The machine model to proto conversions of crates/rpc/src/model:
// `impl From<model::machine::Machine<ID>> for rpc::forge::Machine`
// (machine/mod.rs:216) and the conversions of its parts.
//
// Left unset, because the model types behind them are not ported:
//   - status.capabilities (Machine::to_capabilities and the SpectrumX
//     capabilities FindMachinesByIds adds)
//   - status.infiniband (MachineInfinibandStatusObservation)
//   - status.nvlink (MachineNvLinkStatusObservation)
//   - status.spx (MachineSpxStatusObservation)
//   - status.nic_firmware_dispatch (HardwareDispatch)
//   - config.nic_firmware_card_selections
//
// Where Core walks a HashMap or HashSet (metadata labels, the network
// segment ids of instance_network_restrictions) its order is arbitrary; here
// the entries are sorted.

// fmStateSLAProto is `impl From<StateSla> for rpc::forge::StateSla`
// (crates/rpc/src/model/mod.rs:126).
func fmStateSLAProto(sla statecontroller.StateSLA) *pb.StateSla {
	out := &pb.StateSla{TimeInStateAboveSla: sla.TimeInStateAboveSLA}
	if sla.SLA != nil {
		out.Sla = durationpb.New(*sla.SLA)
	}
	return out
}

// fmStateReasonProto is `impl From<PersistentStateHandlerOutcome> for
// rpc::forge::ControllerStateReason` (controller_outcome.rs:31).
func fmStateReasonProto(p *statecontroller.PersistentStateHandlerOutcome) *pb.ControllerStateReason {
	if p == nil {
		return nil
	}
	out := &pb.ControllerStateReason{}
	sourceRef := p.SourceRef
	switch p.Outcome {
	case statecontroller.OutcomeWait:
		out.Outcome, out.OutcomeMsg = pb.ControllerStateOutcome_WAIT, ptrTo(p.Reason)
	case statecontroller.OutcomeError:
		out.Outcome, out.OutcomeMsg = pb.ControllerStateOutcome_ERROR, ptrTo(p.Err)
	case statecontroller.OutcomeTransition:
		out.Outcome = pb.ControllerStateOutcome_TRANSITION
	case statecontroller.OutcomeDoNothing:
		out.Outcome = pb.ControllerStateOutcome_DO_NOTHING
	default: // DoNothingWithDetails
		out.Outcome, sourceRef = pb.ControllerStateOutcome_DO_NOTHING, nil
	}
	if sourceRef != nil {
		// source_ref.line.try_into().unwrap_or_default()
		line := int32(0)
		if sourceRef.Line <= 1<<31-1 {
			line = int32(sourceRef.Line)
		}
		out.SourceRef = &pb.ControllerStateSourceReference{File: sourceRef.File, Line: line}
	}
	return out
}

// fmMetadataProto is `impl From<Metadata> for rpc::Metadata` (metadata.rs:24).
func fmMetadataProto(m machinemodel.Metadata) *pb.Metadata {
	out := &pb.Metadata{Name: m.Name, Description: m.Description}
	keys := make([]string, 0, len(m.Labels))
	for k := range m.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		label := &pb.Label{Key: k}
		// value.none_if_empty()
		if v := m.Labels[k]; v != "" {
			label.Value = ptrTo(v)
		}
		out.Labels = append(out.Labels, label)
	}
	return out
}

// fmBmcInfoProto is `impl From<BmcInfo> for rpc::BmcInfo` (bmc_info.rs:55).
func fmBmcInfoProto(b machinemodel.BmcInfo) *pb.BmcInfo {
	out := &pb.BmcInfo{Version: b.Version, FirmwareVersion: b.FirmwareVersion}
	out.MachineInterfaceId, out.Ip, out.Port, out.Mac = fmBmcEndpointParts(b)
	return out
}

func fmBmcEndpointParts(b machinemodel.BmcInfo) (id *pb.MachineInterfaceId, ip *string, port *uint32, mac *string) {
	if b.MachineInterfaceID != nil {
		id = &pb.MachineInterfaceId{Value: string(*b.MachineInterfaceID)}
	}
	if b.IP != nil {
		ip = ptrTo(b.IP.Addr.String())
	}
	if b.Port != nil {
		port = ptrTo(uint32(*b.Port))
	}
	if b.Mac != nil {
		mac = ptrTo(b.Mac.String())
	}
	return
}

// fmBmcEndpointProto is `impl From<&BmcInfo> for rpc::BmcEndpoint` (:67).
func fmBmcEndpointProto(b machinemodel.BmcInfo) *pb.BmcEndpoint {
	out := &pb.BmcEndpoint{}
	out.MachineInterfaceId, out.Ip, out.Port, out.Mac = fmBmcEndpointParts(b)
	return out
}

// fmInterfaceProto is `impl From<MachineInterfaceSnapshot> for
// rpc::MachineInterface` (machine/mod.rs:550).
func fmInterfaceProto(i machinemodel.MachineInterfaceSnapshot) *pb.MachineInterface {
	out := &pb.MachineInterface{
		Id:               &pb.MachineInterfaceId{Value: string(i.ID)},
		SegmentId:        &pb.NetworkSegmentId{Value: string(i.SegmentID)},
		Hostname:         i.Hostname,
		MacAddress:       i.MacAddress.String(),
		PrimaryInterface: i.PrimaryInterface,
		Created:          timestamppb.New(i.Created),
		LastDhcp:         tsProto(i.LastDhcp),
		IsBmc:            ptrTo(i.InterfaceType == machinemodel.InterfaceTypeBmc),
	}
	if i.AttachedDpuMachineID != nil {
		out.AttachedDpuMachineId = fmMachineIDProto(i.AttachedDpuMachineID.MachineID)
	}
	if i.MachineID != nil {
		out.MachineId = fmMachineIDProto(*i.MachineID)
	}
	if i.DomainID != nil {
		out.DomainId = &pb.DomainId{Value: string(*i.DomainID)}
	}
	for _, a := range i.Addresses {
		out.Address = append(out.Address, a.Addr.String())
	}
	if n := len(i.Vendors); n > 0 {
		out.Vendor = ptrTo(i.Vendors[n-1])
	}
	if i.PowerShelfID != nil {
		out.PowerShelfId = &pb.PowerShelfId{Id: *i.PowerShelfID}
	}
	if i.SwitchID != nil {
		out.SwitchId = &pb.SwitchId{Id: *i.SwitchID}
	}
	// `interface_type as i32`: Data = 0, Bmc = 1.
	interfaceType := pb.InterfaceType_INTERFACE_TYPE_DATA
	if i.InterfaceType == machinemodel.InterfaceTypeBmc {
		interfaceType = pb.InterfaceType_INTERFACE_TYPE_BMC
	}
	out.InterfaceType = &interfaceType
	if i.AssociationType != nil {
		// `t as i32`: None = 0, Machine = 1, Switch = 2, PowerShelf = 3.
		var t pb.InterfaceAssociationType
		switch *i.AssociationType {
		case machinemodel.InterfaceAssociationTypeMachine:
			t = pb.InterfaceAssociationType_MACHINE
		case machinemodel.InterfaceAssociationTypeSwitch:
			t = pb.InterfaceAssociationType_SWITCH
		case machinemodel.InterfaceAssociationTypePowerShelf:
			t = pb.InterfaceAssociationType_POWERSHELF
		default:
			t = pb.InterfaceAssociationType_NONE
		}
		out.AssociationType = &t
	}
	return out
}

// fmInstanceNetworkRestrictions is machine_instance_network_restrictions
// (machine/mod.rs:653).
func fmInstanceNetworkRestrictions(interfaces []machinemodel.MachineInterfaceSnapshot) *pb.InstanceNetworkRestrictions {
	segments := map[string]bool{}
	for _, i := range interfaces {
		if i.NetworkSegmentType != nil && *i.NetworkSegmentType == machinemodel.NetworkSegmentTypeHostInband {
			segments[string(i.SegmentID)] = true
		}
	}
	// If there are no HostInband interfaces, this currently means this
	// machine has DPUs and is not restricted to particular network segments.
	if len(segments) == 0 {
		return &pb.InstanceNetworkRestrictions{
			NetworkSegmentMembershipType: pb.InstanceNetworkSegmentMembershipType_TENANT_CONFIGURABLE,
		}
	}
	out := &pb.InstanceNetworkRestrictions{NetworkSegmentMembershipType: pb.InstanceNetworkSegmentMembershipType_STATIC}
	ids := make([]string, 0, len(segments))
	for id := range segments {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out.NetworkSegmentIds = append(out.NetworkSegmentIds, &pb.NetworkSegmentId{Value: id})
	}
	return out
}

// fmDecodeList decodes one raw-JSON device list of explorermodel.HardwareInfo.
func fmDecodeList[T any](field string, raw []json.RawMessage) ([]T, error) {
	out := make([]T, 0, len(raw))
	for _, item := range raw {
		var v T
		if err := json.Unmarshal(item, &v); err != nil {
			return nil, fmt.Errorf("hardware info %s: %w", field, err)
		}
		out = append(out, v)
	}
	return out, nil
}

func fmPciPropertiesProto(p *discPciPropertiesJSON) *pb.PciDeviceProperties {
	if p == nil {
		return nil
	}
	return &pb.PciDeviceProperties{
		Vendor: p.Vendor, Device: p.Device, Path: p.Path, NumaNode: p.NumaNode,
		Description: p.Description, Slot: p.Slot, DeviceId: p.DeviceID,
	}
}

// fmMlxMAC is carbide_network::deserialize_input_mac_to_address
// (crates/network/src/lib.rs:174), the deserializer of
// NetworkInterface.mac_address.
func fmMlxMAC(s string) (mac, error) {
	switch s {
	case discMellanoxSfVfMacIn:
		s = discMellanoxSfVfMacOut
	case "":
		s = "00:00:00:00:00:00"
	}
	m, err := parseMAC(s)
	if err != nil {
		return mac{}, fmt.Errorf("failed to parse input mac_address(%s): %w", s, err)
	}
	return m, nil
}

// fmDiscoveryInfoProto is `impl TryFrom<HardwareInfo> for
// rpc::machine_discovery::DiscoveryInfo`
// (crates/rpc/src/model/hardware_info.rs:568) with the element conversions
// above it. raw is machine_topologies.topology->discovery_data->Info.
//
// An error is a stored HardwareInfo that Core's serde would not read, which
// in Core fails the snapshot query.
func fmDiscoveryInfoProto(raw json.RawMessage) (*pb.DiscoveryInfo, error) {
	var info explorermodel.HardwareInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("hardware info: %w", err)
	}
	out := &pb.DiscoveryInfo{MachineType: info.MachineType.String()}

	// rpc::utils::cpu_architecture_to_rpc
	arch := pb.CpuArchitecture_UNKNOWN
	switch info.MachineType {
	case explorermodel.CpuArchAarch64:
		arch = pb.CpuArchitecture_AARCH64
	case explorermodel.CpuArchX86_64:
		arch = pb.CpuArchitecture_X86_64
	}
	out.MachineArch = &arch

	nics, err := fmDecodeList[discNetworkInterfaceJSON]("network_interfaces", info.NetworkInterfaces)
	if err != nil {
		return nil, err
	}
	for _, n := range nics {
		m, err := fmMlxMAC(n.MacAddress)
		if err != nil {
			return nil, err
		}
		out.NetworkInterfaces = append(out.NetworkInterfaces, &pb.NetworkInterface{
			MacAddress: m.String(), PciProperties: fmPciPropertiesProto(n.PciProperties),
		})
	}
	ibs, err := fmDecodeList[discInfinibandInterfaceJSON]("infiniband_interfaces", info.InfinibandInterfaces)
	if err != nil {
		return nil, err
	}
	for _, i := range ibs {
		out.InfinibandInterfaces = append(out.InfinibandInterfaces, &pb.InfinibandInterface{
			Guid: i.Guid, PciProperties: fmPciPropertiesProto(i.PciProperties),
		})
	}
	cpus, err := fmDecodeList[discCpuInfoJSON]("cpu_info", info.CPUInfo)
	if err != nil {
		return nil, err
	}
	for _, c := range cpus {
		out.CpuInfo = append(out.CpuInfo, &pb.CpuInfo{Model: c.Model, Vendor: c.Vendor, Sockets: c.Sockets, Cores: c.Cores, Threads: c.Threads})
	}
	blocks, err := fmDecodeList[discBlockDeviceJSON]("block_devices", info.BlockDevices)
	if err != nil {
		return nil, err
	}
	for _, b := range blocks {
		out.BlockDevices = append(out.BlockDevices, &pb.BlockDevice{Model: b.Model, Revision: b.Revision, Serial: b.Serial, DeviceType: b.DeviceType})
	}
	nvmes, err := fmDecodeList[discNvmeDeviceJSON]("nvme_devices", info.NvmeDevices)
	if err != nil {
		return nil, err
	}
	for _, n := range nvmes {
		out.NvmeDevices = append(out.NvmeDevices, &pb.NvmeDevice{Model: n.Model, FirmwareRev: n.FirmwareRev, Serial: n.Serial, SizeMb: n.SizeMb, PciPath: n.PciPath})
	}
	if d := info.DmiData; d != nil {
		out.DmiData = &pb.DmiData{
			BoardName: d.BoardName, BoardVersion: d.BoardVersion, BiosVersion: d.BiosVersion, BiosDate: d.BiosDate,
			ProductSerial: d.ProductSerial, BoardSerial: d.BoardSerial, ChassisSerial: d.ChassisSerial,
			ProductName: d.ProductName, SysVendor: d.SysVendor,
		}
	}
	if info.TpmEkCertificate != nil {
		out.TpmEkCertificate = ptrTo(base64.StdEncoding.EncodeToString(info.TpmEkCertificate))
	}
	if d := info.DpuInfo; d != nil {
		dpu := &pb.DpuData{
			PartNumber: d.PartNumber, PartDescription: d.PartDescription, ProductVersion: d.ProductVersion,
			FactoryMacAddress: d.FactoryMacAddress, FirmwareVersion: d.FirmwareVersion, FirmwareDate: d.FirmwareDate,
		}
		for _, sw := range d.Switches {
			// The api-model type carries only the legacy combined
			// `id`/`remote_port`; the split proto fields stay empty.
			l := &pb.LldpSwitchData{Name: sw.Name, Id: sw.ID, Description: sw.Description, LocalPort: sw.LocalPort, RemotePort: sw.RemotePort}
			for _, ip := range sw.IPAddress {
				l.IpAddress = append(l.IpAddress, ip.String())
			}
			dpu.Switches = append(dpu.Switches, l)
		}
		out.DpuInfo = dpu
	}
	gpus, err := fmDecodeList[discGpuJSON]("gpus", info.Gpus)
	if err != nil {
		return nil, err
	}
	for _, g := range gpus {
		gpu := &pb.Gpu{
			Name: g.Name, Serial: g.Serial, DriverVersion: g.DriverVersion, VbiosVersion: g.VbiosVersion,
			InforomVersion: g.InforomVersion, TotalMemory: g.TotalMemory, Frequency: g.Frequency,
			PciBusId: g.PciBusID, PciDeviceId: g.PciDeviceID,
		}
		if p := g.PlatformInfo; p != nil {
			gpu.PlatformInfo = &pb.GpuPlatformInfo{
				ChassisSerial: p.ChassisSerial, SlotNumber: p.SlotNumber, TrayIndex: p.TrayIndex,
				HostId: p.HostID, ModuleId: p.ModuleID, FabricGuid: p.FabricGuid,
			}
		}
		out.Gpus = append(out.Gpus, gpu)
	}
	// memory_devices: deserialize_and_condense_memory_devices
	// (crates/api-model/src/hardware_info.rs:345); `count` defaults to 1.
	type memoryGroupJSON struct {
		SizeMb  *uint32 `json:"size_mb"`
		MemType *string `json:"mem_type"`
		Count   *uint32 `json:"count"`
	}
	rawGroups, err := fmDecodeList[memoryGroupJSON]("memory_devices", info.MemoryDevices)
	if err != nil {
		return nil, err
	}
	groups := make([]discMemoryDeviceGroup, 0, len(rawGroups))
	for _, g := range rawGroups {
		count := uint32(1)
		if g.Count != nil {
			count = *g.Count
		}
		groups = append(groups, discMemoryDeviceGroup{SizeMb: g.SizeMb, MemType: g.MemType, Count: count})
	}
	if groups, err = discCondenseGroups(groups); err != nil {
		return nil, fmt.Errorf("hardware info memory_devices: %w", err)
	}
	for _, g := range groups {
		out.MemoryDeviceGroups = append(out.MemoryDeviceGroups, &pb.MemoryDeviceGroup{SizeMb: g.SizeMb, MemType: g.MemType, Count: g.Count})
	}
	if t := info.TpmDescription; t != nil {
		out.TpmDescription = &pb.TpmDescription{Vendor: t.Vendor, FirmwareVersion: t.FirmwareVersion, TpmSpec: t.TpmSpec}
	}
	return out, nil
}

// fmSkuStatusJSON is model::sku::SkuStatus (crates/api-model/src/sku.rs:242).
type fmSkuStatusJSON struct {
	VerifyRequestTime   *time.Time `json:"verify_request_time"`
	LastMatchAttempt    *time.Time `json:"last_match_attempt"`
	LastGenerateAttempt *time.Time `json:"last_generate_attempt"`
}

// fmNvLinkInfoJSON is model::hardware_info::MachineNvLinkInfo
// (crates/api-model/src/hardware_info.rs:563).
type fmNvLinkInfoJSON struct {
	DomainUUID    string `json:"domain_uuid"`
	ChassisSerial string `json:"chassis_serial"`
	Gpus          []struct {
		TrayIndex int32  `json:"tray_index"`
		SlotID    int32  `json:"slot_id"`
		DeviceID  int32  `json:"device_id"`
		Guid      uint64 `json:"guid"`
	} `json:"gpus"`
}

// fmInventoryJSON is model::hardware_info::MachineInventory (:545).
type fmInventoryJSON struct {
	Components []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		URL     string `json:"url"`
	} `json:"components"`
}

// fmMachineToProto is `impl From<model::machine::Machine<ID>> for
// rpc::forge::Machine` (crates/rpc/src/model/machine/mod.rs:216). now is the
// `Utc::now()` of the health reports it builds. state_sla, lifecycle.sla,
// associated_host_machine_id and lldp_neighbors are filled by the callers,
// as in Core.
func fmMachineToProto(m *machinemodel.Machine, now time.Time) (*pb.Machine, error) {
	row := m.Row
	isDpu := m.ID.IsDpu()

	// Source origins: merges in key order, then the replace report.
	var healthSources []*pb.HealthSourceOrigin
	for _, source := range fmSortedSources(m.HealthReports.Merges) {
		healthSources = append(healthSources, &pb.HealthSourceOrigin{
			Mode: pb.HealthReportApplyMode_Merge, Source: m.HealthReports.Merges[source].Source,
		})
	}
	if m.HealthReports.Replace != nil {
		healthSources = append(healthSources, &pb.HealthSourceOrigin{
			Mode: pb.HealthReportApplyMode_Replace, Source: m.HealthReports.Replace.Source,
		})
	}

	var health machinemodel.HealthReport
	switch {
	case !isDpu:
		// Health is written by ManagedHostStateSnapshot.
		health = machinemodel.EmptyHealthReport("aggregate-health", now)
	case m.HealthReports.Replace != nil:
		health = *m.HealthReports.Replace
	default:
		const dpuAgentSource = "forge-dpu-agent" // HealthReport::DPU_AGENT_SOURCE
		agent, ok := m.HealthReports.Merges[dpuAgentSource]
		if ok {
			health = agent.Clone()
		} else {
			health = machinemodel.HeartbeatTimeoutHealthReport(dpuAgentSource, dpuAgentSource,
				"No health data was received from DPU", true, false, now)
		}
		for _, source := range fmSortedSources(m.HealthReports.Merges) {
			if source != dpuAgentSource {
				health.Merge(m.HealthReports.Merges[source])
			}
		}
	}

	var dpf *pb.DpfMachineState
	if !isDpu { // DPF state is stored on the host.
		dpf = &pb.DpfMachineState{Enabled: row.Dpf.Enabled, UsedForIngestion: row.Dpf.UsedForIngestion}
	}

	// Machine::associated_dpu_machine_ids
	var associatedDpuIDs []*pb.MachineId
	if !isDpu {
		for _, i := range row.Interfaces {
			if i.AttachedDpuMachineID != nil {
				associatedDpuIDs = append(associatedDpuIDs, fmMachineIDProto(i.AttachedDpuMachineID.MachineID))
			}
		}
	}

	var failureDetails *string
	if _, none := row.FailureDetails.Cause.(machinemodel.FailureCauseNoError); !none && row.FailureDetails.Cause != nil {
		failureDetails = ptrTo(row.FailureDetails.String())
	}

	var rpcState string
	if isDpu {
		rpcState = machinemodel.DpuStateString(m.State.Value, machinemodel.DpuMachineID{MachineID: m.ID})
	} else {
		rpcState = machinemodel.Display(m.State.Value)
	}
	rpcStateVersion := m.State.Version.VersionString()
	rpcStateReason := fmStateReasonProto(m.ControllerStateOutcome)

	var quarantine *pb.ManagedHostQuarantineState
	if q := m.NetworkConfig.Value.QuarantineState; q != nil {
		// The only mode is BlockAllTraffic.
		quarantine = &pb.ManagedHostQuarantineState{Mode: pb.ManagedHostQuarantineMode_BLOCK_ALL_TRAFFIC, Reason: q.Reason}
	}

	var (
		lastObservationTime *timestamppb.Timestamp
		dpuAgentVersion     *string
	)
	if obs := row.NetworkStatusObservation; obs != nil {
		lastObservationTime = timestamppb.New(obs.ObservedAt)
		dpuAgentVersion = obs.AgentVersion
	}

	interfaces := make([]*pb.MachineInterface, 0, len(row.Interfaces))
	for _, i := range row.Interfaces {
		interfaces = append(interfaces, fmInterfaceProto(i))
	}

	var discoveryInfo *pb.DiscoveryInfo
	if len(m.HardwareInfo) > 0 && string(m.HardwareInfo) != "null" {
		var err error
		if discoveryInfo, err = fmDiscoveryInfoProto(m.HardwareInfo); err != nil {
			return nil, fmt.Errorf("machine %s: %w", m.ID, err)
		}
	}

	config := &pb.MachineConfig{
		MaintenanceReference: m.MaintenanceReference,
		MaintenanceStartTime: tsProto(m.MaintenanceStartTime),
		FirmwareAutoupdate:   row.FirmwareAutoupdate,
		InstanceTypeId:       row.InstanceTypeID,
		Dpf:                  dpf,
		HwSku:                row.HwSku,
		NicFirmwareProfileId: row.NicFirmwareProfileID,
	}

	skuStatus, err := fmDecodeOptional[fmSkuStatusJSON]("hw_sku_status", row.HwSkuStatus)
	if err != nil {
		return nil, err
	}
	nvlinkInfo, err := fmDecodeOptional[fmNvLinkInfoJSON]("nvlink_info", row.NvlinkInfo)
	if err != nil {
		return nil, err
	}
	inventory, err := fmDecodeOptional[fmInventoryJSON]("agent_reported_inventory", row.AgentReportedInventory)
	if err != nil {
		return nil, err
	}

	status := &pb.MachineStatus{
		Interfaces:                  interfaces,
		DiscoveryInfo:               discoveryInfo,
		LastRebootTime:              tsProto(row.LastRebootTime),
		LastObservationTime:         lastObservationTime,
		AssociatedDpuMachineIds:     associatedDpuIDs,
		DpuAgentVersion:             dpuAgentVersion,
		Health:                      healthReportToProto(health),
		HealthSources:               healthSources,
		FailureDetails:              failureDetails,
		Quarantine:                  quarantine,
		HwSkuDeviceType:             row.HwSkuDeviceType,
		UpdateComplete:              row.UpdateComplete,
		LastScoutObservedVersion:    row.LastScoutObservedVersion,
		InstanceNetworkRestrictions: fmInstanceNetworkRestrictions(row.Interfaces),
		// `impl From<&BmcInfo> for rpc::BmcStatus` (bmc_info.rs:78)
		BmcStatus: &pb.BmcStatus{Version: row.BmcInfo.Version, FirmwareVersion: row.BmcInfo.FirmwareVersion},
		Lifecycle: &pb.LifecycleStatus{
			State:       rpcState,
			Version:     rpcStateVersion,
			StateReason: rpcStateReason,
		},
	}
	if r := row.LastRebootRequested; r != nil {
		status.LastRebootRequestedTime = timestamppb.New(r.Time)
		status.LastRebootRequestedMode = ptrTo(string(r.Mode))
	}
	if skuStatus != nil {
		status.HwSku = &pb.SkuStatus{
			VerifyRequestTime:   tsProto(skuStatus.VerifyRequestTime),
			LastMatchAttempt:    tsProto(skuStatus.LastMatchAttempt),
			LastGenerateAttempt: tsProto(skuStatus.LastGenerateAttempt),
		}
	}
	if nvlinkInfo != nil {
		info := &pb.MachineNVLinkInfo{
			DomainUuid:    &pb.NVLinkDomainId{Value: nvlinkInfo.DomainUUID},
			ChassisSerial: nvlinkInfo.ChassisSerial,
		}
		for _, g := range nvlinkInfo.Gpus {
			info.Gpus = append(info.Gpus, &pb.NVLinkGpu{TrayIndex: g.TrayIndex, SlotId: g.SlotID, DeviceId: g.DeviceID, Guid: g.Guid})
		}
		status.NvlinkInfo = info
	}

	// RpcMachineTypeWrapper: PredictedHost and Host are Host.
	machineType := pb.MachineType_HOST
	if isDpu {
		machineType = pb.MachineType_DPU
	}

	out := &pb.Machine{
		Id:           fmMachineIDProto(m.ID),
		State:        rpcState,
		StateVersion: rpcStateVersion,
		MachineType:  machineType,
		Metadata:     fmMetadataProto(m.Metadata),
		Version:      m.Version.VersionString(),
		BmcInfo:      fmBmcInfoProto(row.BmcInfo),
		Bmc:          fmBmcEndpointProto(row.BmcInfo),
		// machine.status.inventory.unwrap_or_default()
		Inventory:       &pb.MachineComponentInventory{},
		StateReason:     rpcStateReason,
		PlacementInRack: &pb.PlacementInRack{SlotNumber: row.SlotNumber, TrayIndex: row.TrayIndex},
		Config:          config,
		Status:          status,
	}
	if row.RackID != nil {
		out.RackId = &pb.RackId{Id: *row.RackID}
	}
	// `impl From<StateHistoryRecord> for rpc::forge::MachineEvent`
	// (state_history.rs:35)
	for _, h := range m.History {
		t := h.StateVersion.Timestamp()
		if h.Time != nil {
			t = *h.Time
		}
		out.Events = append(out.Events, &pb.MachineEvent{Event: h.State, Version: h.StateVersion.VersionString(), Time: timestamppb.New(t)})
	}
	if inventory != nil {
		for _, c := range inventory.Components {
			out.Inventory.Components = append(out.Inventory.Components, &pb.MachineInventorySoftwareComponent{Name: c.Name, Version: c.Version, Url: c.URL})
		}
	}
	return out, nil
}
