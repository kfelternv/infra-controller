package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindExploredEndpointsByIds is
// handlers::site_explorer::find_explored_endpoints_by_ids
// (crates/api-core/src/handlers/site_explorer.rs:119) with
// db::explored_endpoints::find_by_ips (api-db explored_endpoints.rs:162),
// populate_dpf_suppression (site_explorer.rs:153) and
// db::bmc_suppression::dpf_suppressed_ips (api-db bmc_suppression.rs:105).
//
// Core parses every id before it checks the count, so an unparsable id wins
// over "no more than"; the parse error is CarbideError::AddressParseError.
func (s *Server) FindExploredEndpointsByIds(ctx context.Context, req *pb.ExploredEndpointsByIdsRequest) (*pb.ExploredEndpointList, error) {
	ips := make([]netip.Addr, 0, len(req.GetEndpointIds()))
	for _, id := range req.GetEndpointIds() {
		ip, ok := parseIP(id)
		if !ok {
			return nil, addressParseError()
		}
		ips = append(ips, ip)
	}
	if err := s.checkFindByIDs(len(ips)); err != nil {
		return nil, err
	}

	endpoints, err := exploredb.FindByIPs(ctx, s.db, ips)
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.ExploredEndpointList{}
	for i := range endpoints {
		out.Endpoints = append(out.Endpoints, eefEndpointToProto(&endpoints[i]))
	}

	// populate_dpf_suppression
	suppressedIPs, err := exploredb.SuppressionDpfSuppressedIPs(ctx, s.db)
	if err != nil {
		return nil, dbErr(err)
	}
	suppressed := make(map[string]struct{}, len(suppressedIPs))
	for _, ip := range suppressedIPs {
		suppressed[ip.String()] = struct{}{}
	}
	for _, e := range out.Endpoints {
		_, e.ExplorationPausedForDpf = suppressed[e.Address]
	}
	return out, nil
}

// --- model -> rpc (crates/rpc/src/model/site_explorer.rs) ---------------------

// eefChronoDisplay is `DateTime<Utc>::to_string()`: chrono's Display, the
// date, a space, the time with 0, 3, 6 or 9 fractional digits, and " UTC".
func eefChronoDisplay(t time.Time) string {
	// FormatChronoTime is chrono's Debug: the same with 'T' and a "Z" suffix.
	d := explorermodel.FormatChronoTime(t)
	d = strings.TrimSuffix(d, "Z")
	return strings.Replace(d, "T", " ", 1) + " UTC"
}

func eefTimestampText(t *time.Time) string {
	if t == nil {
		return "no timestamp available"
	}
	return eefChronoDisplay(*t)
}

// eefEndpointToProto is `impl From<ExploredEndpoint> for
// rpc::site_explorer::ExploredEndpoint` (site_explorer.rs:82).
func eefEndpointToProto(e *explorermodel.ExploredEndpoint) *pb.ExploredEndpoint {
	return &pb.ExploredEndpoint{
		Address:                 e.Address.String(),
		Report:                  eefReportToProto(&e.Report),
		ReportVersion:           e.ReportVersion.String(),
		ExplorationRequested:    e.ExplorationRequested,
		ExplorationPausedForDpf: false,
		PreingestionState:       eefPreingestionStateDebug(&e.PreingestionState),
		LastRedfishBmcReset:     eefTimestampText(e.LastRedfishBmcReset),
		LastIpmitoolBmcReset:    eefTimestampText(e.LastIpmitoolBmcReset),
		LastRedfishReboot:       eefTimestampText(e.LastRedfishReboot),
		LastRedfishPowercycle:   eefTimestampText(e.LastRedfishPowercycle),
		PauseRemediation:        e.PauseRemediation,
	}
}

// eefReportToProto is `impl From<EndpointExplorationReport> for
// rpc::site_explorer::EndpointExplorationReport` (site_explorer.rs:434).
func eefReportToProto(r *explorermodel.EndpointExplorationReport) *pb.EndpointExplorationReport {
	out := &pb.EndpointExplorationReport{
		// format!("{:?}", report.endpoint_type): the variant name.
		EndpointType: r.EndpointType.String(),
	}
	if e := r.LastExplorationError; e != nil {
		schema := &pb.OperatorErrorSchema{
			ErrorCode: e.OperatorErrorCode(),
			Text:      e.Error(),
		}
		if m, ok := e.OperatorMitigation(); ok {
			schema.Mitigation = &m
		}
		out.LastExplorationErrorSchema = schema

		// serde_json::to_string(&error).unwrap_or("Unserializable error")
		text := "Unserializable error"
		if b, err := explorermodel.Marshal(e); err == nil {
			text = string(b)
		}
		out.LastExplorationError = &text
	}
	if d := r.LastExplorationLatency; d != nil {
		out.LastExplorationLatency = &durationpb.Duration{Seconds: int64(d.Secs), Nanos: int32(d.Nanos)}
	}
	if r.MachineID != nil {
		id := r.MachineID.String()
		out.MachineId = &id
	}
	if r.Vendor != nil {
		v := r.Vendor.String()
		out.Vendor = &v
	}
	for i := range r.Managers {
		m := &r.Managers[i]
		out.Managers = append(out.Managers, &pb.Manager{
			Id:                 m.ID,
			EthernetInterfaces: eefEthernetInterfaces(m.EthernetInterfaces),
		})
	}
	for i := range r.Systems {
		out.Systems = append(out.Systems, eefSystemToProto(&r.Systems[i]))
	}
	for i := range r.Chassis {
		c := &r.Chassis[i]
		pc := &pb.Chassis{
			Id:           c.ID,
			Manufacturer: c.Manufacturer,
			Model:        c.Model,
			PartNumber:   c.PartNumber,
			Sku:          c.SKU,
		}
		if serial, ok := c.InventorySerialNumber(); ok {
			pc.SerialNumber = &serial
		}
		for j := range c.NetworkAdapters {
			a := &c.NetworkAdapters[j]
			pa := &pb.NetworkAdapter{
				Id:           a.ID,
				Manufacturer: a.Manufacturer,
				Model:        a.Model,
				PartNumber:   a.PartNumber,
				SerialNumber: a.SerialNumber,
			}
			for _, m := range a.PortMacAddresses {
				pa.PortMacAddresses = append(pa.PortMacAddresses, m.String())
			}
			pc.NetworkAdapters = append(pc.NetworkAdapters, pa)
		}
		out.Chassis = append(out.Chassis, pc)
	}
	for i := range r.Service {
		sv := &r.Service[i]
		ps := &pb.Service{Id: sv.ID}
		for j := range sv.Inventories {
			inv := &sv.Inventories[j]
			ps.Inventories = append(ps.Inventories, &pb.Inventory{
				Id:          inv.ID,
				Description: inv.Description,
				Version:     inv.Version,
				ReleaseDate: inv.ReleaseDate,
			})
		}
		out.Service = append(out.Service, ps)
	}
	if st := r.MachineSetupStatus; st != nil {
		ps := &pb.MachineSetupStatus{IsDone: st.IsDone}
		for _, d := range st.Diffs {
			ps.Diffs = append(ps.Diffs, &pb.MachineSetupDiff{Key: d.Key, Expected: d.Expected, Actual: d.Actual})
		}
		if t := st.EvaluatedBootInterface; t != nil {
			ps.EvaluatedBootInterface = eefBootInterfaceTargetToProto(t)
		}
		out.MachineSetupStatus = ps
	}
	if r.SecureBootStatus != nil {
		out.SecureBootStatus = &pb.SecureBootStatus{IsEnabled: r.SecureBootStatus.IsEnabled}
	}
	if l := r.LockdownStatus; l != nil {
		out.LockdownStatus = &pb.LockdownStatus{Status: eefLockdownStatus(l.Status), Message: l.Message}
	}
	// serde_json::to_value(&report.versions).and_then(serde_json::from_value)
	//     .unwrap_or_default()
	if b, err := explorermodel.Marshal(r.Versions); err == nil {
		versions := map[string]string{}
		if json.Unmarshal(b, &versions) == nil && len(versions) > 0 {
			out.FirmwareVersions = versions
		}
	}
	return out
}

func eefEthernetInterfaces(in []explorermodel.EthernetInterface) []*pb.EthernetInterface {
	var out []*pb.EthernetInterface
	for i := range in {
		e := &in[i]
		p := &pb.EthernetInterface{
			Id:               e.ID,
			Description:      e.Description,
			InterfaceEnabled: e.InterfaceEnabled,
			LinkStatus:       e.LinkStatus,
		}
		if e.MACAddress != nil {
			m := e.MACAddress.String()
			p.MacAddress = &m
		}
		out = append(out, p)
	}
	return out
}

// eefSystemToProto is `impl From<ComputerSystem> for
// rpc::site_explorer::ComputerSystem` (site_explorer.rs:221).
func eefSystemToProto(c *explorermodel.ComputerSystem) *pb.ComputerSystem {
	out := &pb.ComputerSystem{
		Id:                 c.ID,
		Manufacturer:       c.Manufacturer,
		Model:              c.Model,
		SerialNumber:       c.SerialNumber,
		EthernetInterfaces: eefEthernetInterfaces(c.EthernetInterfaces),
		Attributes:         &pb.ComputerSystemAttributes{},
		PowerState:         eefPowerState(c.PowerState),
	}
	if m := c.Attributes.NicMode; m != nil {
		mode := pb.NicMode_DPU
		if *m == explorermodel.BlueFieldModeNic {
			mode = pb.NicMode_NIC
		}
		out.Attributes.NicMode = &mode
	}
	for i := range c.PCIeDevices {
		d := &c.PCIeDevices[i]
		pd := &pb.PCIeDevice{
			Description:     d.Description,
			FirmwareVersion: d.FirmwareVersion,
			GpuVendor:       d.GpuVendor,
			Id:              d.ID,
			Manufacturer:    d.Manufacturer,
			Name:            d.Name,
			PartNumber:      d.PartNumber,
			SerialNumber:    d.SerialNumber,
		}
		if st := d.Status; st != nil {
			pd.Status = &pb.SystemStatus{Health: st.Health, HealthRollup: st.HealthRollup, State: st.State}
		}
		out.PcieDevices = append(out.PcieDevices, pd)
	}
	if c.BootOrder != nil {
		order := &pb.BootOrder{}
		for _, o := range c.BootOrder.BootOrder {
			order.BootOrder = append(order.BootOrder, &pb.BootOption{
				DisplayName:       o.DisplayName,
				Id:                o.ID,
				BootOptionEnabled: o.BootOptionEnabled,
				UefiDevicePath:    o.UefiDevicePath,
			})
		}
		out.BootOrder = order
	}
	return out
}

// eefPowerState is `impl From<PowerState> for rpc::site_explorer::PowerState`
// (site_explorer.rs:243).
func eefPowerState(s explorermodel.PowerState) pb.ComputerSystemPowerState {
	switch s {
	case explorermodel.PowerStateOff:
		return pb.ComputerSystemPowerState_Off
	case explorermodel.PowerStateOn:
		return pb.ComputerSystemPowerState_On
	case explorermodel.PowerStatePoweringOff:
		return pb.ComputerSystemPowerState_PoweringOff
	case explorermodel.PowerStatePoweringOn:
		return pb.ComputerSystemPowerState_PoweringOn
	case explorermodel.PowerStatePaused:
		return pb.ComputerSystemPowerState_Paused
	case explorermodel.PowerStateHibernating:
		return pb.ComputerSystemPowerState_Hibernating
	case explorermodel.PowerStateSleeping:
		return pb.ComputerSystemPowerState_Sleeping
	}
	return pb.ComputerSystemPowerState_Unknown
}

// eefLockdownStatus is `impl From<InternalLockdownStatus> for
// rpc::site_explorer::InternalLockdownStatus` (site_explorer.rs:336).
func eefLockdownStatus(s explorermodel.InternalLockdownStatus) pb.InternalLockdownStatus {
	switch s {
	case explorermodel.LockdownEnabled:
		return pb.InternalLockdownStatus_ENABLED
	case explorermodel.LockdownPartial:
		return pb.InternalLockdownStatus_PARTIAL
	}
	return pb.InternalLockdownStatus_DISABLED
}

// eefBootInterfaceTargetToProto is `impl From<MachineBootInterfaceTarget> for
// rpc::site_explorer::MachineBootInterfaceTarget` (site_explorer.rs:368).
func eefBootInterfaceTargetToProto(t *explorermodel.MachineBootInterfaceTarget) *pb.MachineBootInterfaceTarget {
	if t.HasInterfaceID {
		return &pb.MachineBootInterfaceTarget{Target: &pb.MachineBootInterfaceTarget_Pair{Pair: &pb.MachineBootInterfacePair{
			MacAddress:  t.MacAddress.String(),
			InterfaceId: t.InterfaceID,
		}}}
	}
	return &pb.MachineBootInterfaceTarget{Target: &pb.MachineBootInterfaceTarget_MacOnly{MacOnly: t.MacAddress.String()}}
}

// --- format!("{:?}", PreingestionState) ---------------------------------------

func eefDebugOptU32(v *uint32) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", *v)
}

func eefDebugOptI64(v *int64) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", *v)
}

func eefDebugOptString(v *string) string {
	if v == nil {
		return "None"
	}
	return "Some(" + rustDebugString(*v) + ")"
}

// eefDebugOptMAC is `{:?}` of `Option<MacAddress>`; mac_address 1.1.8 derives
// Debug on `struct MacAddress { bytes: [u8; 6] }`.
func eefDebugOptMAC(m *nettype.MAC) string {
	if m == nil {
		return "None"
	}
	return fmt.Sprintf("Some(MacAddress { bytes: [%d, %d, %d, %d, %d, %d] })", m[0], m[1], m[2], m[3], m[4], m[5])
}

// eefDebugFirmwareType is the derived Debug of model::firmware::
// FirmwareComponentType (api-model firmware.rs:203); DriveModel's Debug is
// its string's.
func eefDebugFirmwareType(t explorermodel.FirmwareComponentType) string {
	if model, ok := t.DriveModel(); ok {
		return "Drive { model: " + rustDebugString(model) + " }"
	}
	switch explorermodel.FirmwareComponentTypeFromName(string(t)) {
	case explorermodel.FirmwareBmc:
		return "Bmc"
	case explorermodel.FirmwareCec:
		return "Cec"
	case explorermodel.FirmwareUefi:
		return "Uefi"
	case explorermodel.FirmwareNic:
		return "Nic"
	case explorermodel.FirmwareCpldMb:
		return "CpldMb"
	case explorermodel.FirmwareCpldPdb:
		return "CpldPdb"
	case explorermodel.FirmwareHGXBmc:
		return "HGXBmc"
	case explorermodel.FirmwareCombinedBmcUefi:
		return "CombinedBmcUefi"
	case explorermodel.FirmwareGpu:
		return "Gpu"
	case explorermodel.FirmwareCx7:
		return "Cx7"
	case explorermodel.FirmwareCx8:
		return "Cx8"
	}
	return "Unknown"
}

// eefPreingestionStateDebug is the derived Debug of
// model::site_explorer::PreingestionState (api-model site_explorer/mod.rs:644)
// as `format!("{:?}", ..)` prints it, with the Debug of each field type:
// IpAddr as its Display, DateTime<Utc> as RFC 3339 with "Z", MacAddress as
// its derived struct form.
func eefPreingestionStateDebug(s *explorermodel.PreingestionState) string {
	ts := explorermodel.FormatChronoTime
	bfb := func(p explorermodel.BfbPlatformPowercyclePhase) string {
		switch p {
		case explorermodel.BfbPhasePowerOff:
			return "PowerOff"
		case explorermodel.BfbPhasePowerOn:
			return "PowerOn"
		}
		return "WaitingForDpuBmc"
	}
	// InitialResetPhase and TimeSyncResetPhase share their variant names.
	reset := func(p string) string {
		switch p {
		case string(explorermodel.InitialResetStart):
			return "Start"
		case string(explorermodel.InitialResetBMCWasReset):
			return "BMCWasReset"
		}
		return "WaitHostBoot"
	}
	switch s.State {
	case explorermodel.PreingestionInitial:
		return "Initial"
	case explorermodel.PreingestionCheckFirmware:
		return "CheckFirmware"
	case explorermodel.PreingestionRecheckVersions:
		return "RecheckVersions"
	case explorermodel.PreingestionScriptRunning:
		return "ScriptRunning"
	case explorermodel.PreingestionBfbRecoveryNeeded:
		return fmt.Sprintf("BfbRecoveryNeeded { reason: %s, host_bmc_ip: %s, dpu_bmc_mac: %s, pre_copy_powercycle: %t }",
			rustDebugString(s.Reason), s.HostBmcIP, eefDebugOptMAC(s.DpuBmcMac), s.PreCopyPowercycle)
	case explorermodel.PreingestionBfbPlatformPowercycle:
		return fmt.Sprintf("BfbPlatformPowercycle { host_bmc_ip: %s, dpu_bmc_mac: %s, phase: %s, post_install: %t }",
			s.HostBmcIP, eefDebugOptMAC(s.DpuBmcMac), bfb(s.BfbPhase), s.PostInstall)
	case explorermodel.PreingestionBfbCopyInProgress:
		return fmt.Sprintf("BfbCopyInProgress { started_at: %s, host_bmc_ip: %s, dpu_bmc_mac: %s }",
			ts(s.StartedAt), s.HostBmcIP, eefDebugOptMAC(s.DpuBmcMac))
	case explorermodel.PreingestionBfbInstallationWait:
		return fmt.Sprintf("BfbInstallationWait { started_at: %s, host_bmc_ip: %s, dpu_bmc_mac: %s }",
			ts(s.StartedAt), s.HostBmcIP, eefDebugOptMAC(s.DpuBmcMac))
	case explorermodel.PreingestionInitialReset:
		return fmt.Sprintf("InitialReset { phase: %s, last_time: %s }", reset(string(s.InitialResetPhase)), ts(s.LastTime))
	case explorermodel.PreingestionInitialBMCReset:
		var phase string
		switch s.InitialBmcResetPhase.Kind {
		case explorermodel.InitialBmcResetStart:
			phase = fmt.Sprintf("Start { attempts: %d }", s.InitialBmcResetPhase.Attempts)
		case explorermodel.InitialBmcResetWaitForBmc:
			phase = "WaitForBmc"
		default:
			phase = "WaitForExplorerRefresh"
		}
		return "InitialBMCReset { phase: " + phase + " }"
	case explorermodel.PreingestionSetNtpServers:
		setAt := "None"
		if s.SetAt != nil {
			setAt = "Some(" + ts(*s.SetAt) + ")"
		}
		return fmt.Sprintf("SetNtpServers { set_at: %s, attempts: %d }", setAt, s.Attempts)
	case explorermodel.PreingestionFirmwareCheckRefreshWait:
		return "FirmwareCheckRefreshWait"
	case explorermodel.PreingestionTimeSyncReset:
		return fmt.Sprintf("TimeSyncReset { phase: %s, last_time: %s, attempt: %d }",
			reset(string(s.TimeSyncResetPhase)), ts(s.LastTime), s.Attempt)
	case explorermodel.PreingestionRackFirmwareUpdateWait:
		return "RackFirmwareUpdateWait { backend_job_id: " + eefDebugOptString(s.BackendJobID) + " }"
	case explorermodel.PreingestionNvosPasswordRotation:
		rotation := "Check"
		if s.RotationState.Kind == explorermodel.NvosRotationRotate {
			rotation = fmt.Sprintf("Rotate { target_version: %d, job_id: %s }",
				s.RotationState.TargetVersion, eefDebugOptString(s.RotationState.JobID))
		}
		return "NvosPasswordRotation { rotation_state: " + rotation + " }"
	case explorermodel.PreingestionUpgradeFirmwareWait:
		return fmt.Sprintf("UpgradeFirmwareWait { task_id: %s, final_version: %s, upgrade_type: %s, power_drains_needed: %s, firmware_number: %s }",
			rustDebugString(s.TaskID), rustDebugString(s.FinalVersion), eefDebugFirmwareType(s.UpgradeType),
			eefDebugOptU32(s.PowerDrainsNeeded), eefDebugOptU32(s.FirmwareNumber))
	case explorermodel.PreingestionResetForNewFirmware:
		drain := "None"
		if s.LastPowerDrainOperation != nil {
			switch *s.LastPowerDrainOperation {
			case explorermodel.PowerDrainOff:
				drain = "Some(Off)"
			case explorermodel.PowerDrainOn:
				drain = "Some(On)"
			default:
				drain = "Some(Powercycle)"
			}
		}
		return fmt.Sprintf("ResetForNewFirmware { final_version: %s, upgrade_type: %s, power_drains_needed: %s, delay_until: %s, last_power_drain_operation: %s }",
			rustDebugString(s.FinalVersion), eefDebugFirmwareType(s.UpgradeType),
			eefDebugOptU32(s.PowerDrainsNeeded), eefDebugOptI64(s.DelayUntil), drain)
	case explorermodel.PreingestionNewFirmwareReportedWait:
		return fmt.Sprintf("NewFirmwareReportedWait { final_version: %s, upgrade_type: %s, previous_reset_time: %s }",
			rustDebugString(s.FinalVersion), eefDebugFirmwareType(s.UpgradeType), eefDebugOptI64(s.PreviousResetTime))
	case explorermodel.PreingestionRecheckVersionsAfterFailure:
		return "RecheckVersionsAfterFailure { reason: " + rustDebugString(s.Reason) + " }"
	case explorermodel.PreingestionFailed:
		return "Failed { reason: " + rustDebugString(s.Reason) + " }"
	}
	return "Complete"
}
