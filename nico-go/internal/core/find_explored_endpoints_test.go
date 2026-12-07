package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindExploredEndpointsByIds tests. Endpoints live in 10.214.0.0/16 and MACs
// under 02:6C.

func eefTestAddress() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("10.214.%d.%d", b[0], b[1])
}

func eefTestInsert(t *testing.T, s *Server, address string, report explorermodel.EndpointExplorationReport, extraColumns, extraValues string, args ...any) {
	t.Helper()
	body, err := explorermodel.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	args = append([]any{address, string(body)}, args...)
	swpsTestExec(t, s, `INSERT INTO explored_endpoints (address, exploration_report, version`+extraColumns+`)
		VALUES ($1::inet, $2::jsonb, 'V3-T1666644937952268'`+extraValues+`)`, args...)
}

func TestFindExploredEndpointsByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	find := func(ids ...string) (*pb.ExploredEndpointList, error) {
		return s.FindExploredEndpointsByIds(ctx, &pb.ExploredEndpointsByIdsRequest{EndpointIds: ids})
	}

	// Validation order: every id parses before the count is checked.
	_, err := find()
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	many := make([]string, 101)
	for i := range many {
		many[i] = "10.214.0.1"
	}
	_, err = find(many...)
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")
	many[100] = "not-an-ip"
	_, err = find(many...)
	wantStatus(t, err, codes.Internal, "unable to parse string into IP address: invalid IP address syntax")

	// An endpoint that failed exploration, mid-preingestion.
	failed, healthy, absent := eefTestAddress(), eefTestAddress(), eefTestAddress()
	explorationErr := explorermodel.ErrUnauthorized("bad credentials", nil, ptr(uint16(401)))
	eefTestInsert(t, s, failed, explorermodel.EndpointExplorationReport{
		EndpointType:           explorermodel.EndpointTypeBmc,
		LastExplorationError:   explorationErr,
		LastExplorationLatency: &explorermodel.Duration{Secs: 2, Nanos: 500},
	}, `, preingestion_state, exploration_requested, pause_remediation, last_redfish_bmc_reset, last_redfish_reboot`,
		`, $3::jsonb, true, true, $4::timestamptz, $5::timestamptz`,
		`{"state":"initialreset","phase":"bmcwasreset","last_time":"2026-07-23T12:00:05.250Z"}`,
		"2026-07-23T12:00:00Z", "2026-07-23T12:00:01.5Z")

	// A fully explored host BMC whose exploration DPF provisioning paused.
	bmcMAC, err := nettype.ParseMAC(swpsTestMAC("02:6C"))
	if err != nil {
		t.Fatal(err)
	}
	nicMAC, err := nettype.ParseMAC(swpsTestMAC("02:6C"))
	if err != nil {
		t.Fatal(err)
	}
	vendor := explorermodel.BMCVendorDell
	nicMode := explorermodel.BlueFieldModeNic
	eefTestInsert(t, s, healthy, explorermodel.EndpointExplorationReport{
		EndpointType: explorermodel.EndpointTypeBmc,
		Vendor:       &vendor,
		Managers: []explorermodel.Manager{{ID: "iDRAC.Embedded.1", EthernetInterfaces: []explorermodel.EthernetInterface{
			{ID: ptr("NIC.1"), InterfaceEnabled: ptr(true), MACAddress: &bmcMAC, LinkStatus: ptr("LinkUp")},
		}}},
		Systems: []explorermodel.ComputerSystem{{
			ID: "System.Embedded.1", Manufacturer: ptr("Dell Inc."), Model: ptr("PowerEdge R750"), SerialNumber: ptr("SN123"),
			Attributes: explorermodel.ComputerSystemAttributes{NicMode: &nicMode},
			PCIeDevices: []explorermodel.PCIeDevice{{ID: ptr("pcie-1"), PartNumber: ptr("900-9D3B6"),
				Status: &explorermodel.SystemStatus{Health: ptr("OK"), State: "Enabled"}}},
			PowerState: explorermodel.PowerStateOff,
			BootOrder:  &explorermodel.BootOrder{BootOrder: []explorermodel.BootOption{{DisplayName: "PXE", ID: "Boot0001", BootOptionEnabled: ptr(true)}}},
		}},
		Chassis: []explorermodel.Chassis{{
			ID: "System.Embedded.1", Manufacturer: ptr("Dell Inc."), SerialNumber: ptr(" CH1 "), SKU: ptr("sku-1"),
			NetworkAdapters: []explorermodel.NetworkAdapter{{ID: "NIC.Slot.1", PartNumber: ptr("pn"), PortMacAddresses: []nettype.MAC{nicMAC}}},
		}},
		Service:  []explorermodel.Service{{ID: "FirmwareInventory", Inventories: []explorermodel.Inventory{{ID: "bmc", Version: ptr("7.10")}}}},
		Versions: map[explorermodel.FirmwareComponentType]string{explorermodel.FirmwareBmc: "7.10"},
		MachineSetupStatus: &explorermodel.MachineSetupStatus{
			IsDone: false, Diffs: []explorermodel.MachineSetupDiff{{Key: "boot", Expected: "pxe", Actual: "disk"}},
			EvaluatedBootInterface: &explorermodel.MachineBootInterfaceTarget{MacAddress: nicMAC, InterfaceID: "NIC.Slot.1-1", HasInterfaceID: true},
		},
		SecureBootStatus: &explorermodel.SecureBootStatus{IsEnabled: true},
		LockdownStatus:   &explorermodel.LockdownStatus{Status: explorermodel.LockdownPartial, Message: "partial"},
	}, "", "")
	seg := newDhcpTestSegment(t, s, "eef-"+swpsTestTag(), "underlay", "10.214.0.0/16", "", "dynamic")
	swpsTestInterface(t, s, seg, "", "", bmcMAC.String(), healthy, "Bmc")
	swpsTestExec(t, s, `INSERT INTO bmc_suppressions (bmc_mac_address, subsystem, reason, source) VALUES ($1::macaddr, 'site_explorer', 'test', 'dpf_provisioning')`, bmcMAC.String())

	resp, err := find(failed, healthy, absent)
	if err != nil {
		t.Fatal(err)
	}
	byAddress := map[string]*pb.ExploredEndpoint{}
	for _, e := range resp.Endpoints {
		byAddress[e.Address] = e
	}
	if len(resp.Endpoints) != 2 || byAddress[failed] == nil || byAddress[healthy] == nil {
		t.Fatalf("endpoints = %v", resp.Endpoints)
	}

	f := byAddress[failed]
	wantErrJSON, _ := explorermodel.Marshal(explorationErr)
	if f.ReportVersion != "V3-T1666644937952268" || !f.ExplorationRequested || !f.PauseRemediation || f.ExplorationPausedForDpf ||
		f.PreingestionState != "InitialReset { phase: BMCWasReset, last_time: 2026-07-23T12:00:05.250Z }" ||
		f.LastRedfishBmcReset != "2026-07-23 12:00:00 UTC" || f.LastRedfishReboot != "2026-07-23 12:00:01.500 UTC" ||
		f.LastIpmitoolBmcReset != "no timestamp available" || f.LastRedfishPowercycle != "no timestamp available" {
		t.Fatalf("failed endpoint = %v", f)
	}
	r := f.Report
	if r.EndpointType != "Bmc" || r.GetLastExplorationError() != string(wantErrJSON) ||
		r.LastExplorationLatency.GetSeconds() != 2 || r.LastExplorationLatency.GetNanos() != 500 ||
		r.Vendor != nil || r.MachineId != nil || r.MachineSetupStatus != nil || len(r.FirmwareVersions) != 0 {
		t.Fatalf("failed report = %v", r)
	}
	schema := r.LastExplorationErrorSchema
	if schema.GetErrorCode() != "NICO-SITEEXPLORER-140" || schema.GetText() != explorationErr.Error() || schema.GetMitigation() == "" {
		t.Fatalf("error schema = %v", schema)
	}

	h := byAddress[healthy]
	if !h.ExplorationPausedForDpf || h.ExplorationRequested || h.PauseRemediation || h.LastRedfishBmcReset != "no timestamp available" {
		t.Fatalf("healthy endpoint = %v", h)
	}
	r = h.Report
	if r.LastExplorationError != nil || r.LastExplorationErrorSchema != nil || r.LastExplorationLatency != nil || r.GetVendor() != "dell" ||
		r.FirmwareVersions["bmc"] != "7.10" || len(r.FirmwareVersions) != 1 ||
		!r.SecureBootStatus.GetIsEnabled() || r.LockdownStatus.GetStatus() != pb.InternalLockdownStatus_PARTIAL || r.LockdownStatus.GetMessage() != "partial" {
		t.Fatalf("healthy report = %v", r)
	}
	if len(r.Managers) != 1 || r.Managers[0].Id != "iDRAC.Embedded.1" || len(r.Managers[0].EthernetInterfaces) != 1 ||
		r.Managers[0].EthernetInterfaces[0].GetMacAddress() != bmcMAC.String() || r.Managers[0].EthernetInterfaces[0].GetLinkStatus() != "LinkUp" ||
		!r.Managers[0].EthernetInterfaces[0].GetInterfaceEnabled() {
		t.Fatalf("managers = %v", r.Managers)
	}
	if len(r.Systems) != 1 {
		t.Fatalf("systems = %v", r.Systems)
	}
	sys := r.Systems[0]
	if sys.Id != "System.Embedded.1" || sys.GetManufacturer() != "Dell Inc." || sys.GetModel() != "PowerEdge R750" || sys.GetSerialNumber() != "SN123" ||
		sys.Attributes.GetNicMode() != pb.NicMode_NIC || sys.Attributes.NicMode == nil || sys.PowerState != pb.ComputerSystemPowerState_Off ||
		len(sys.PcieDevices) != 1 || sys.PcieDevices[0].GetPartNumber() != "900-9D3B6" || sys.PcieDevices[0].Status.GetState() != "Enabled" ||
		len(sys.BootOrder.GetBootOrder()) != 1 || sys.BootOrder.BootOrder[0].Id != "Boot0001" || !sys.BootOrder.BootOrder[0].GetBootOptionEnabled() {
		t.Fatalf("system = %v", sys)
	}
	if len(r.Chassis) != 1 || r.Chassis[0].GetSerialNumber() != "CH1" || r.Chassis[0].GetSku() != "sku-1" ||
		len(r.Chassis[0].NetworkAdapters) != 1 || len(r.Chassis[0].NetworkAdapters[0].PortMacAddresses) != 1 ||
		r.Chassis[0].NetworkAdapters[0].PortMacAddresses[0] != nicMAC.String() {
		t.Fatalf("chassis = %v", r.Chassis)
	}
	if len(r.Service) != 1 || len(r.Service[0].Inventories) != 1 || r.Service[0].Inventories[0].GetVersion() != "7.10" {
		t.Fatalf("service = %v", r.Service)
	}
	setup := r.MachineSetupStatus
	if setup.GetIsDone() || len(setup.GetDiffs()) != 1 || setup.Diffs[0].Key != "boot" || setup.Diffs[0].Expected != "pxe" || setup.Diffs[0].Actual != "disk" ||
		setup.EvaluatedBootInterface.GetPair().GetMacAddress() != nicMAC.String() || setup.EvaluatedBootInterface.GetPair().GetInterfaceId() != "NIC.Slot.1-1" {
		t.Fatalf("machine setup status = %v", setup)
	}
}

// TestEefPreingestionStateDebug pins the Rust `{:?}` rendering of
// PreingestionState.
func TestEefPreingestionStateDebug(t *testing.T) {
	at := time.Date(2026, 7, 23, 12, 0, 5, 0, time.UTC)
	mac := nettype.MAC{0xaa, 0xbb, 0xcc, 0x01, 0x02, 0x03}
	ip := netip.MustParseAddr("10.0.0.7")
	drain := explorermodel.PowerDrainPowercycle
	drive, err := explorermodel.FirmwareDrive("Micron 7450")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		state explorermodel.PreingestionState
		want  string
	}{
		{explorermodel.PreingestionState{State: explorermodel.PreingestionInitial}, "Initial"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionComplete}, "Complete"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionFirmwareCheckRefreshWait}, "FirmwareCheckRefreshWait"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionBfbRecoveryNeeded, Reason: `no "bfb"`, HostBmcIP: ip, DpuBmcMac: &mac, PreCopyPowercycle: true},
			`BfbRecoveryNeeded { reason: "no \"bfb\"", host_bmc_ip: 10.0.0.7, dpu_bmc_mac: Some(MacAddress { bytes: [170, 187, 204, 1, 2, 3] }), pre_copy_powercycle: true }`},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionBfbPlatformPowercycle, HostBmcIP: ip, BfbPhase: explorermodel.BfbPhaseWaitingForDpuBmc},
			"BfbPlatformPowercycle { host_bmc_ip: 10.0.0.7, dpu_bmc_mac: None, phase: WaitingForDpuBmc, post_install: false }"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionBfbCopyInProgress, StartedAt: at.Add(1500 * time.Microsecond), HostBmcIP: ip},
			"BfbCopyInProgress { started_at: 2026-07-23T12:00:05.001500Z, host_bmc_ip: 10.0.0.7, dpu_bmc_mac: None }"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionInitialBMCReset, InitialBmcResetPhase: explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetStart, Attempts: 2}},
			"InitialBMCReset { phase: Start { attempts: 2 } }"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionSetNtpServers, SetAt: &at, Attempts: 3},
			"SetNtpServers { set_at: Some(2026-07-23T12:00:05Z), attempts: 3 }"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionTimeSyncReset, TimeSyncResetPhase: explorermodel.TimeSyncResetWaitHostBoot, LastTime: at, Attempt: 1},
			"TimeSyncReset { phase: WaitHostBoot, last_time: 2026-07-23T12:00:05Z, attempt: 1 }"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionRackFirmwareUpdateWait, BackendJobID: ptr("job-1")},
			`RackFirmwareUpdateWait { backend_job_id: Some("job-1") }`},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionNvosPasswordRotation, RotationState: explorermodel.NvosPasswordRotationState{Kind: explorermodel.NvosRotationRotate, TargetVersion: 4}},
			"NvosPasswordRotation { rotation_state: Rotate { target_version: 4, job_id: None } }"},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionUpgradeFirmwareWait, TaskID: "t1", FinalVersion: "7.10", UpgradeType: explorermodel.FirmwareHGXBmc, FirmwareNumber: ptr(uint32(1))},
			`UpgradeFirmwareWait { task_id: "t1", final_version: "7.10", upgrade_type: HGXBmc, power_drains_needed: None, firmware_number: Some(1) }`},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionResetForNewFirmware, FinalVersion: "1.0", UpgradeType: drive, DelayUntil: ptr(int64(-5)), LastPowerDrainOperation: &drain},
			`ResetForNewFirmware { final_version: "1.0", upgrade_type: Drive { model: "Micron 7450" }, power_drains_needed: None, delay_until: Some(-5), last_power_drain_operation: Some(Powercycle) }`},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionNewFirmwareReportedWait, FinalVersion: "1.0", UpgradeType: explorermodel.FirmwareCombinedBmcUefi, PreviousResetTime: ptr(int64(9))},
			`NewFirmwareReportedWait { final_version: "1.0", upgrade_type: CombinedBmcUefi, previous_reset_time: Some(9) }`},
		{explorermodel.PreingestionState{State: explorermodel.PreingestionFailed, Reason: "boom"}, `Failed { reason: "boom" }`},
	} {
		if got := eefPreingestionStateDebug(&c.state); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}
