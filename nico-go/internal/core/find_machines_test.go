package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// fmTestHost is newFdelTestHost (a host and a DPU, each with a BMC interface
// and an explored endpoint) with a discovery topology and an exploration
// report on the host BMC.
func fmTestHost(t *testing.T, s *Server, subnet int) fdelTestHost {
	t.Helper()
	h := newFdelTestHost(t, s, subnet)
	swpsTestExec(t, s, `INSERT INTO machine_topologies (machine_id, topology) VALUES ($1, $2::jsonb)`, h.host.String(), `{
		"bmc_info": {"version": "1", "firmware_version": "7.10.30"},
		"discovery_data": {"Info": {
			"machine_type": "x86_64",
			"network_interfaces": [{"mac_address": "ch:64"}, {"mac_address": "02:aa:00:00:00:01", "pci_properties": {"vendor": "v", "device": "d", "path": "p", "numa_node": 1, "slot": "0000:01:00.0"}}],
			"cpu_info": [{"model": "Xeon", "vendor": "Intel", "sockets": 2, "cores": 32, "threads": 64}],
			"block_devices": [{"model": "disk", "revision": "r", "serial": "s", "device_type": "disk"}],
			"nvme_devices": [{"model": "nvme", "firmware_rev": "f", "serial": "n", "size_mb": 1024}],
			"dmi_data": {"sys_vendor": "Dell Inc.", "product_name": "PowerEdge R750", "bios_version": "1.13.2", "product_serial": "PS1"},
			"tpm_ek_certificate": "AQID",
			"gpus": [{"name": "GPU0", "serial": "GS1", "driver_version": "d", "vbios_version": "v", "inforom_version": "i", "total_memory": "1", "frequency": "2", "pci_bus_id": "b"},
			         {"name": "GPU1", "serial": "GS2", "driver_version": "d", "vbios_version": "v", "inforom_version": "i", "total_memory": "1", "frequency": "2", "pci_bus_id": "c"}],
			"memory_devices": [{"size_mb": 32768, "mem_type": "DDR5", "count": 2}, {"size_mb": 32768, "mem_type": "DDR5"}, {"size_mb": 16384, "mem_type": "DDR5", "count": 0}]
		}}}`)
	swpsTestExec(t, s, `UPDATE explored_endpoints SET exploration_report = $2::jsonb WHERE address = $1::inet`, h.hostBmcIP, `{
		"Vendor": "Dell", "Model": "PowerEdge R750", "Versions": {"bmc": "7.10.30", "uefi": "1.13.2"},
		"Chassis": [{"Id": "HGX_GPU_0", "SerialNumber": "GS1", "SKU": "sku-a"}, {"Id": "HGX_GPU_1", "SerialNumber": "GS2"}, {"Id": "Other", "SerialNumber": "GS2", "SKU": "no"}],
		"Service": [{"Id": "FirmwareInventory", "Inventories": [{"Id": "iDRAC", "Version": "7.10.30"}]}]}`)
	return h
}

func fmTestIDs(ids ...machinemodel.MachineID) []*pb.MachineId {
	out := make([]*pb.MachineId, len(ids))
	for i, id := range ids {
		out[i] = &pb.MachineId{Id: id.String()}
	}
	return out
}

func fmTestContains(list []*pb.MachineId, id machinemodel.MachineID) bool {
	for _, m := range list {
		if m.GetId() == id.String() {
			return true
		}
	}
	return false
}

// fmIsolatedServer is newTestServer on a database of its own. FindMachineIds
// lists every machine row, and other tests in this package leave machine ids
// in the shared database that do not parse (Core's MachineId decode rejects
// them the same way), so the listing test cannot run there.
func fmIsolatedServer(t *testing.T) *Server {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_core_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	return New(pool, DefaultConfig())
}

func TestFindMachineIds(t *testing.T) {
	s := fmIsolatedServer(t)
	ctx := context.Background()
	h := fmTestHost(t, s, 110)

	find := func(req *pb.MachineSearchConfig) []*pb.MachineId {
		t.Helper()
		resp, err := s.FindMachineIds(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.MachineIds
	}
	// The default search config returns hosts only.
	ids := find(&pb.MachineSearchConfig{})
	if !fmTestContains(ids, h.host) || fmTestContains(ids, h.dpu) {
		t.Errorf("default search: host %v, dpu %v", fmTestContains(ids, h.host), fmTestContains(ids, h.dpu))
	}
	// The probe's search: include_dpus.
	ids = find(&pb.MachineSearchConfig{IncludeDpus: true})
	if !fmTestContains(ids, h.host) || !fmTestContains(ids, h.dpu) {
		t.Errorf("include_dpus: host %v, dpu %v", fmTestContains(ids, h.host), fmTestContains(ids, h.dpu))
	}
	ids = find(&pb.MachineSearchConfig{IncludeDpus: true, ExcludeHosts: true})
	if fmTestContains(ids, h.host) || !fmTestContains(ids, h.dpu) {
		t.Errorf("exclude_hosts: host %v, dpu %v", fmTestContains(ids, h.host), fmTestContains(ids, h.dpu))
	}

	// only_with_health_alert: a merge source with an alert.
	swpsTestExec(t, s, `UPDATE machines SET health_reports = $2::jsonb WHERE id = $1`, h.host.String(),
		`{"merges": {"fm-test-source": {"source": "fm-test-source", "observed_at": null, "successes": [], "alerts": [{"id": "Leak", "message": "m", "classifications": []}]}}}`)
	ids = find(&pb.MachineSearchConfig{OnlyWithHealthAlert: ptr("fm-test-source")})
	if len(ids) != 1 || ids[0].GetId() != h.host.String() {
		t.Errorf("only_with_health_alert: got %v", ids)
	}
	if ids = find(&pb.MachineSearchConfig{OnlyWithHealthAlert: ptr("fm-test-absent")}); len(ids) != 0 {
		t.Errorf("only_with_health_alert of an absent source: got %v", ids)
	}

	// rack_id and instance_type_id filter on the machine columns.
	if ids = find(&pb.MachineSearchConfig{RackId: &pb.RackId{Id: "fm-test-no-such-rack"}}); len(ids) != 0 {
		t.Errorf("rack_id: got %v", ids)
	}
	if ids = find(&pb.MachineSearchConfig{InstanceTypeId: ptr("fm-test-no-such-type")}); len(ids) != 0 {
		t.Errorf("instance_type_id: got %v", ids)
	}
	// only_with_power_state joins power_options; the state is lowercased.
	swpsTestExec(t, s, `UPDATE power_options SET last_fetched_power_state = 'off' WHERE host_id = $1`, h.host.String())
	if ids = find(&pb.MachineSearchConfig{OnlyWithPowerState: ptr("On")}); fmTestContains(ids, h.host) {
		t.Error("only_with_power_state On: a host that is off is listed")
	}
	if ids = find(&pb.MachineSearchConfig{OnlyWithPowerState: ptr("OFF")}); !fmTestContains(ids, h.host) {
		t.Error("only_with_power_state OFF: a host that is off is not listed")
	}

	_, err := s.FindMachineIds(ctx, &pb.MachineSearchConfig{InstanceTypeId: ptr("")})
	wantStatus(t, err, codes.InvalidArgument, "instance type ID  is not valid")
}

func TestFindMachinesByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	_, err := s.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{})
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	tooMany := make([]*pb.MachineId, 101)
	for i := range tooMany {
		tooMany[i] = &pb.MachineId{Id: "x"}
	}
	_, err = s.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{MachineIds: tooMany})
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")
	if _, err = s.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{MachineIds: []*pb.MachineId{{Id: "not-a-machine-id"}}}); dpunetTestCode(err) != codes.InvalidArgument {
		t.Errorf("unparsable id: got %v", err)
	}

	h := fmTestHost(t, s, 112)
	swpsTestExec(t, s, `UPDATE machines SET firmware_autoupdate = true, update_complete = true, slot_number = 7, tray_index = 3,
		nvlink_info = '{"domain_uuid": "4d3c2b1a-0000-4000-8000-000000000001", "chassis_serial": "CH1", "gpus": [{"tray_index": 1, "slot_id": 2, "device_id": 3, "guid": 18446744073709551615}]}'::jsonb,
		labels = '{"b": "", "a": "1"}'::jsonb,
		controller_state_outcome = '{"outcome": "wait", "reason": "waiting for discovery", "source_ref": {"file": "handler.rs", "line": 12}}'::jsonb
		WHERE id = $1`, h.host.String())
	swpsTestExec(t, s, `INSERT INTO machine_lldp_neighbors (machine_id, local_mac_address, local_port, chassis_id_type, chassis_id_value,
		remote_port_type, remote_port_value, system_name, system_description, management_addresses, med_serial)
		VALUES ($1, '02:aa:00:00:00:01'::macaddr, 'p0', 'mac', 'aa:bb', 'ifname', 'swp1', 'tor-1', 'Cumulus', ARRAY['10.0.0.1', 'fe80::1'], 'MED1')`, h.host.String())
	// A DPU without a host association, and a host id that does not exist.
	standalone := scoutTestID(t, machinemodel.MachineTypeDpu)
	if _, err := machinedb.Create(ctx, s.db, nil, standalone, machinemodel.ManagedHostStateCreated{}, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	missing := scoutTestID(t, machinemodel.MachineTypeHost)

	resp, err := s.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{
		MachineIds: fmTestIDs(h.host, h.dpu, missing, standalone, h.host), IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Machines) != 3 {
		t.Fatalf("got %d machines, want host, DPU and standalone DPU", len(resp.Machines))
	}
	host, dpu, alone := resp.Machines[0], resp.Machines[1], resp.Machines[2]

	// Host: the fields the probe's full_host_detail reads, and the rest of
	// the conversion.
	if host.GetId().GetId() != h.host.String() || host.MachineType != pb.MachineType_HOST {
		t.Errorf("host id %q type %v", host.GetId().GetId(), host.MachineType)
	}
	wantState := machinemodel.Display(machinemodel.ManagedHostStateCreated{})
	if host.State != wantState || host.Status.Lifecycle.State != wantState {
		t.Errorf("host state %q, lifecycle %q, want %q", host.State, host.Status.Lifecycle.State, wantState)
	}
	if host.StateVersion == "" || host.StateVersion != host.Status.Lifecycle.Version || host.Version == "" {
		t.Errorf("state version %q, lifecycle version %q, version %q", host.StateVersion, host.Status.Lifecycle.Version, host.Version)
	}
	reason := host.StateReason
	if reason.GetOutcome() != pb.ControllerStateOutcome_WAIT || reason.GetOutcomeMsg() != "waiting for discovery" ||
		reason.GetSourceRef().GetFile() != "handler.rs" || reason.GetSourceRef().GetLine() != 12 ||
		host.Status.Lifecycle.StateReason.GetOutcomeMsg() != "waiting for discovery" {
		t.Errorf("state reason %v", reason)
	}
	if host.StateSla == nil || host.Status.Lifecycle.Sla == nil || host.StateSla.TimeInStateAboveSla != host.Status.Lifecycle.Sla.TimeInStateAboveSla {
		t.Errorf("state sla %v, lifecycle sla %v", host.StateSla, host.Status.Lifecycle.Sla)
	}
	if host.Bmc.GetIp() != h.hostBmcIP || host.BmcInfo.GetIp() != h.hostBmcIP || !strings.EqualFold(host.Bmc.GetMac(), h.hostBmc) ||
		host.Bmc.GetMachineInterfaceId().GetValue() != h.hostBmcIfc {
		t.Errorf("bmc %v, bmc_info %v", host.Bmc, host.BmcInfo)
	}
	if host.Status.BmcStatus.GetFirmwareVersion() != "7.10.30" || host.BmcInfo.GetFirmwareVersion() != "7.10.30" || host.BmcInfo.GetVersion() != "1" {
		t.Errorf("bmc_status %v, bmc_info %v", host.Status.BmcStatus, host.BmcInfo)
	}
	if host.Config.FirmwareAutoupdate == nil || !*host.Config.FirmwareAutoupdate || host.Config.InstanceTypeId != nil || host.Config.Dpf == nil {
		t.Errorf("config %v", host.Config)
	}
	if !host.Status.UpdateComplete || host.RackId != nil {
		t.Errorf("update_complete %v, rack %v", host.Status.UpdateComplete, host.RackId)
	}
	if host.PlacementInRack.GetSlotNumber() != 7 || host.PlacementInRack.GetTrayIndex() != 3 {
		t.Errorf("placement %v", host.PlacementInRack)
	}
	nv := host.Status.NvlinkInfo
	if nv.GetDomainUuid().GetValue() != "4d3c2b1a-0000-4000-8000-000000000001" || nv.GetChassisSerial() != "CH1" ||
		len(nv.GetGpus()) != 1 || nv.Gpus[0].Guid != 18446744073709551615 || nv.Gpus[0].DeviceId != 3 {
		t.Errorf("nvlink_info %v", nv)
	}
	if len(host.Status.AssociatedDpuMachineIds) != 1 || host.Status.AssociatedDpuMachineIds[0].GetId() != h.dpu.String() || host.Status.AssociatedHostMachineId != nil {
		t.Errorf("associated dpus %v, host %v", host.Status.AssociatedDpuMachineIds, host.Status.AssociatedHostMachineId)
	}
	if got := host.Metadata.GetLabels(); len(got) != 2 || got[0].Key != "a" || got[0].GetValue() != "1" || got[1].Key != "b" || got[1].Value != nil {
		t.Errorf("labels %v", got)
	}
	if len(host.Events) == 0 || host.Events[len(host.Events)-1].Version != host.StateVersion || host.Events[0].Time == nil {
		t.Errorf("events %v", host.Events)
	}
	if host.Inventory == nil || len(host.Inventory.Components) != 0 {
		t.Errorf("inventory %v", host.Inventory)
	}
	// The aggregate host health replaces the placeholder report.
	if host.Status.Health.GetSource() != machinemodel.AggregateHostHealthSource {
		t.Errorf("host health source %q", host.Status.Health.GetSource())
	}
	if r := host.Status.InstanceNetworkRestrictions; r.GetNetworkSegmentMembershipType() != pb.InstanceNetworkSegmentMembershipType_TENANT_CONFIGURABLE || len(r.GetNetworkSegmentIds()) != 0 {
		t.Errorf("instance network restrictions %v", r)
	}

	// Interfaces: the host's own interface. The snapshot query leaves the
	// BMC interface out of `interfaces`; it is the BMC endpoint above.
	if len(host.Status.Interfaces) != 1 {
		t.Fatalf("interfaces %v", host.Status.Interfaces)
	}
	data := host.Status.Interfaces[0]
	if data.GetId().GetValue() != h.hostIfc || !strings.EqualFold(data.MacAddress, h.hostMAC) || data.Hostname != h.hostname ||
		data.GetMachineId().GetId() != h.host.String() || data.GetAttachedDpuMachineId().GetId() != h.dpu.String() ||
		len(data.Address) != 1 || data.Address[0] != h.hostIP || data.GetInterfaceType() != pb.InterfaceType_INTERFACE_TYPE_DATA ||
		data.GetIsBmc() || data.GetAssociationType() != pb.InterfaceAssociationType_MACHINE || !data.PrimaryInterface ||
		data.SegmentId == nil || data.Created == nil {
		t.Errorf("data interface %v", data)
	}

	// Discovery info, with the GPU SKUs of the BMC's explored GPU chassis.
	di := host.Status.DiscoveryInfo
	if di == nil {
		t.Fatal("no discovery info")
	}
	if di.MachineType != "x86_64" || di.GetMachineArch() != pb.CpuArchitecture_X86_64 {
		t.Errorf("machine type %q arch %v", di.MachineType, di.GetMachineArch())
	}
	if d := di.DmiData; d.GetSysVendor() != "Dell Inc." || d.GetProductName() != "PowerEdge R750" || d.GetBiosVersion() != "1.13.2" || d.GetProductSerial() != "PS1" {
		t.Errorf("dmi %v", d)
	}
	if n := di.NetworkInterfaces; len(n) != 2 || n[0].MacAddress != "00:00:00:00:00:64" || n[0].PciProperties != nil ||
		n[1].MacAddress != "02:AA:00:00:00:01" || n[1].PciProperties.GetSlot() != "0000:01:00.0" || n[1].PciProperties.GetNumaNode() != 1 {
		t.Errorf("network interfaces %v", n)
	}
	if c := di.CpuInfo; len(c) != 1 || c[0].Model != "Xeon" || c[0].Threads != 64 {
		t.Errorf("cpu info %v", c)
	}
	if len(di.BlockDevices) != 1 || len(di.NvmeDevices) != 1 || di.NvmeDevices[0].GetSizeMb() != 1024 || di.NvmeDevices[0].PciPath != nil {
		t.Errorf("block %v nvme %v", di.BlockDevices, di.NvmeDevices)
	}
	if di.GetTpmEkCertificate() != "AQID" {
		t.Errorf("tpm ek certificate %q", di.GetTpmEkCertificate())
	}
	// Consecutive equal groups merge, zero-count groups drop, count defaults to 1.
	if g := di.MemoryDeviceGroups; len(g) != 1 || g[0].Count != 3 || g[0].GetSizeMb() != 32768 || g[0].GetMemType() != "DDR5" || len(di.MemoryDevices) != 0 {
		t.Errorf("memory device groups %v", g)
	}
	if g := di.Gpus; len(g) != 2 || g[0].GetSku() != "sku-a" || g[1].Sku != nil || g[0].Serial != "GS1" {
		t.Errorf("gpus %v", g)
	}

	// LLDP neighbors.
	if l := host.Status.LldpNeighbors; len(l) != 1 || l[0].MacAddress != "02:AA:00:00:00:01" || l[0].Lldp.Name != "tor-1" ||
		l[0].Lldp.LocalPort != "p0" || l[0].Lldp.IdType != "mac" || l[0].Lldp.IdValue != "aa:bb" || l[0].Lldp.RemotePortValue != "swp1" ||
		len(l[0].Lldp.IpAddress) != 2 || l[0].Lldp.IpAddress[1] != "fe80::1" || l[0].Lldp.MedInventory.GetSerial() != "MED1" ||
		l[0].Lldp.MedInventory.Model != nil || l[0].Lldp.Id != "" {
		t.Errorf("lldp %v", l)
	}

	// The DPU of the managed host.
	if dpu.GetId().GetId() != h.dpu.String() || dpu.MachineType != pb.MachineType_DPU {
		t.Errorf("dpu id %q type %v", dpu.GetId().GetId(), dpu.MachineType)
	}
	if dpu.Status.AssociatedHostMachineId.GetId() != h.host.String() || len(dpu.Status.AssociatedDpuMachineIds) != 0 || dpu.Config.Dpf != nil {
		t.Errorf("dpu associated host %v dpus %v dpf %v", dpu.Status.AssociatedHostMachineId, dpu.Status.AssociatedDpuMachineIds, dpu.Config.Dpf)
	}
	wantDpuState := machinemodel.DpuStateString(machinemodel.ManagedHostStateCreated{}, machinemodel.DpuMachineID{MachineID: h.dpu})
	if dpu.State != wantDpuState || dpu.Status.Lifecycle.State != wantDpuState || dpu.Status.Lifecycle.Sla == nil {
		t.Errorf("dpu state %q lifecycle %v, want %q", dpu.State, dpu.Status.Lifecycle, wantDpuState)
	}
	// Without a forge-dpu-agent report a DPU's health is the heartbeat timeout.
	for _, m := range []*pb.Machine{dpu, alone} {
		hl := m.Status.Health
		if hl.GetSource() != "forge-dpu-agent" || len(hl.GetAlerts()) != 1 || hl.Alerts[0].Id != "HeartbeatTimeout" ||
			hl.Alerts[0].GetTarget() != "forge-dpu-agent" || hl.Alerts[0].Message != "No health data was received from DPU" {
			t.Errorf("%s health %v", m.GetId().GetId(), hl)
		}
	}
	if dpu.Bmc.GetIp() != h.dpuBmcIP {
		t.Errorf("dpu bmc %v", dpu.Bmc)
	}

	// The standalone DPU: no host, its own SLA.
	if alone.GetId().GetId() != standalone.String() || alone.Status.AssociatedHostMachineId != nil || alone.StateSla == nil || alone.Status.Lifecycle.Sla == nil {
		t.Errorf("standalone dpu %v", alone)
	}
	if alone.Status.DiscoveryInfo != nil || len(alone.Status.LldpNeighbors) != 0 {
		t.Errorf("standalone dpu discovery %v lldp %v", alone.Status.DiscoveryInfo, alone.Status.LldpNeighbors)
	}

	// Without include_history there are no events.
	resp, err = s.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{MachineIds: fmTestIDs(h.host)})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Machines) != 1 || len(resp.Machines[0].Events) != 0 {
		t.Errorf("without history: %d machines, events %v", len(resp.Machines), resp.Machines[0].GetEvents())
	}
	// A host with a Replace health override: the DPU health sources.
	swpsTestExec(t, s, `UPDATE machines SET health_reports = $2::jsonb WHERE id = $1`, h.dpu.String(),
		`{"replace": {"source": "fm-replace", "observed_at": null, "successes": [], "alerts": []},
		  "merges": {"forge-dpu-agent": {"source": "forge-dpu-agent", "observed_at": null, "successes": [{"id": "ok"}], "alerts": []}}}`)
	resp, err = s.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{MachineIds: fmTestIDs(h.dpu)})
	if err != nil {
		t.Fatal(err)
	}
	d := resp.Machines[0]
	if d.Status.Health.GetSource() != "fm-replace" || len(d.Status.HealthSources) != 2 ||
		d.Status.HealthSources[0].Mode != pb.HealthReportApplyMode_Merge || d.Status.HealthSources[0].Source != "forge-dpu-agent" ||
		d.Status.HealthSources[1].Mode != pb.HealthReportApplyMode_Replace || d.Status.HealthSources[1].Source != "fm-replace" {
		t.Errorf("dpu health %v sources %v", d.Status.Health, d.Status.HealthSources)
	}
}

func TestFindHostStatesByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	_, err := s.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{})
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	tooMany := make([]*pb.MachineId, 101)
	for i := range tooMany {
		tooMany[i] = &pb.MachineId{Id: "x"}
	}
	_, err = s.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: tooMany})
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")

	h := fmTestHost(t, s, 114)
	// DPU ids are rejected.
	_, err = s.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: fmTestIDs(h.host, h.dpu)})
	_, wantErr := h.dpu.AsHost()
	wantStatus(t, err, codes.InvalidArgument, wantErr.Error())

	swpsTestExec(t, s, `UPDATE machines SET update_complete = true,
		nvlink_info = '{"domain_uuid": "4d3c2b1a-0000-4000-8000-000000000002", "gpus": []}'::jsonb,
		controller_state_outcome = '{"outcome": "error", "err": "boom"}'::jsonb
		WHERE id = $1`, h.host.String())
	missing := scoutTestID(t, machinemodel.MachineTypeHost)

	before := time.Now().Add(-time.Second)
	resp, err := s.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: fmTestIDs(h.host, missing, h.host)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReadAt == nil || resp.ReadAt.AsTime().Before(before) {
		t.Errorf("read_at %v", resp.ReadAt)
	}
	if len(resp.Hosts) != 1 {
		t.Fatalf("got %d hosts, want 1", len(resp.Hosts))
	}
	host := resp.Hosts[0]
	if host.GetId().GetId() != h.host.String() || host.State != machinemodel.Display(machinemodel.ManagedHostStateCreated{}) || host.StateVersion == "" {
		t.Errorf("id %q state %q version %q", host.GetId().GetId(), host.State, host.StateVersion)
	}
	if host.StateReason.GetOutcome() != pb.ControllerStateOutcome_ERROR || host.StateReason.GetOutcomeMsg() != "boom" || host.StateReason.SourceRef != nil {
		t.Errorf("state reason %v", host.StateReason)
	}
	if host.GetBmcIp() != h.hostBmcIP || !strings.EqualFold(host.GetBmcMac(), h.hostBmc) || host.RackId != nil || host.InstanceTypeId != nil {
		t.Errorf("bmc ip %q mac %q rack %v instance type %v", host.GetBmcIp(), host.GetBmcMac(), host.RackId, host.InstanceTypeId)
	}
	if host.NvlinkDomainId.GetValue() != "4d3c2b1a-0000-4000-8000-000000000002" || !host.UpdateComplete || host.FirmwareAutoupdate != nil {
		t.Errorf("nvlink %v update_complete %v autoupdate %v", host.NvlinkDomainId, host.UpdateComplete, host.FirmwareAutoupdate)
	}
	if len(host.DpuIds) != 1 || host.DpuIds[0].GetId() != h.dpu.String() {
		t.Errorf("dpu ids %v", host.DpuIds)
	}
	// A host in Created is not allocatable: the state is not `ready`.
	a := host.Allocation
	if a == nil || a.Allocatable || a.GetBlockingReason() != machinemodel.NotAllocatableInvalidState ||
		!strings.HasPrefix(a.GetBlockingDetail(), "the machine is in a state other than `ready`: ") {
		t.Errorf("allocation %v", a)
	}
	// The DPU never reported, so the aggregate health has its heartbeat alert.
	if len(host.HealthAlerts) == 0 {
		t.Error("no health alerts on a host whose DPU never reported")
	}
	// The explored report of the BMC address. Without a catalog entry there
	// is no firmware inventory.
	e := host.Explored
	if e == nil || e.Address != h.hostBmcIP || e.GetVendor() != "dell" || e.GetModel() != "PowerEdge R750" ||
		e.GetBmcVersion() != "7.10.30" || e.GetUefiVersion() != "1.13.2" || e.ReportVersion != "V1-T1666644937952268" ||
		e.ReportAt.AsTime().UnixMicro() != 1666644937952268 || e.LastExplorationError != nil || e.FirmwareInventory != nil ||
		e.WaitingForExplorerRefresh == nil || *e.WaitingForExplorerRefresh {
		t.Errorf("explored %v", e)
	}
	// No catalog: the first closed gate is the missing firmware target. The
	// policy gate is the global autoupdate default, which is off.
	u := host.Update
	if u == nil || u.Eligible || u.GetBlockingReason() != "no_firmware_target" ||
		u.FirmwarePolicyEligible == nil || *u.FirmwarePolicyEligible || u.GetFirmwarePolicyBlockingReason() != "autoupdate_off_global" {
		t.Errorf("update %v", u)
	}
	if !host.FirmwareUpdateWindowKnown || host.FirmwareUpdateWindowStart != nil || host.FirmwareUpdateWindowEnd != nil {
		t.Errorf("window known %v start %v end %v", host.FirmwareUpdateWindowKnown, host.FirmwareUpdateWindowStart, host.FirmwareUpdateWindowEnd)
	}

	// With a catalog entry for the explored vendor and model, and autoupdate
	// on globally, every gate is open: the report's versions differ from the
	// catalog's default, and the installed inventory is matched.
	cfg := DefaultConfig()
	cfg.MachineRead.FirmwareGlobal.Autoupdate = true
	cfg.Firmware = preingestion.NewFirmwareConfig("", []*preingestion.Firmware{{
		Vendor: explorermodel.BMCVendorDell, Model: "PowerEdge R750",
		Components: map[explorermodel.FirmwareComponentType]*preingestion.FirmwareComponent{
			explorermodel.FirmwareBmc: {
				CurrentVersionReportedAs: regexp.MustCompile("^iDRAC$"),
				KnownFirmware:            []preingestion.FirmwareEntry{{Version: "7.20.10", Default: true}},
			},
			explorermodel.FirmwareUefi: {CurrentVersionReportedAs: regexp.MustCompile("^BIOS$")},
		},
	}}, nil)
	withCatalog := New(s.db, cfg)
	resp, err = withCatalog.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: fmTestIDs(h.host)})
	if err != nil {
		t.Fatal(err)
	}
	host = resp.Hosts[0]
	if u := host.Update; !u.Eligible || u.BlockingReason != nil || u.FirmwarePolicyEligible == nil || !*u.FirmwarePolicyEligible || u.FirmwarePolicyBlockingReason != nil {
		t.Errorf("update with a catalog %v", u)
	}
	inv := host.Explored.GetFirmwareInventory().GetComponents()
	if len(inv) != 2 || inv[0].Component != "bmc" || len(inv[0].Entries) != 1 || inv[0].Entries[0].ServiceId != "FirmwareInventory" ||
		inv[0].Entries[0].InventoryId != "iDRAC" || inv[0].Entries[0].GetVersion() != "7.10.30" ||
		inv[1].Component != "uefi" || len(inv[1].Entries) != 0 {
		t.Errorf("firmware inventory %v", inv)
	}
	// On the disable list the host is not eligible.
	cfg.MachineRead.FirmwareGlobal.HostDisableAutoupdate = []string{h.host.String()}
	resp, err = New(s.db, cfg).FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: fmTestIDs(h.host)})
	if err != nil {
		t.Fatal(err)
	}
	if u := resp.Hosts[0].Update; u.Eligible || u.GetBlockingReason() != "disable_list" || u.GetFirmwarePolicyBlockingReason() != "disable_list" {
		t.Errorf("update on the disable list %v", u)
	}
	// The catalog's version installed: the firmware is current.
	swpsTestExec(t, s, `UPDATE explored_endpoints SET exploration_report = jsonb_set(exploration_report, '{Versions}', '{"bmc": "7.20.10"}') WHERE address = $1::inet`, h.hostBmcIP)
	resp, err = withCatalog.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: fmTestIDs(h.host)})
	if err != nil {
		t.Fatal(err)
	}
	if u := resp.Hosts[0].Update; u.Eligible || u.GetBlockingReason() != "firmware_current" {
		t.Errorf("update with current firmware %v", u)
	}

	// The host's own autoupdate flag, an update window and a stored
	// exploration error.
	swpsTestExec(t, s, `UPDATE machines SET firmware_autoupdate = false,
		firmware_update_time_window_start = '2026-01-02T03:04:05Z', firmware_update_time_window_end = '2026-01-03T03:04:05Z' WHERE id = $1`, h.host.String())
	swpsTestExec(t, s, `UPDATE explored_endpoints SET exploration_report = exploration_report || '{"LastExplorationError": {"Type": "Unreachable", "Details": "no route"}}'::jsonb WHERE address = $1::inet`, h.hostBmcIP)
	resp, err = s.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: fmTestIDs(h.host)})
	if err != nil {
		t.Fatal(err)
	}
	host = resp.Hosts[0]
	if host.FirmwareAutoupdate == nil || *host.FirmwareAutoupdate || host.Update.GetFirmwarePolicyBlockingReason() != "autoupdate_off_host" {
		t.Errorf("autoupdate %v update %v", host.FirmwareAutoupdate, host.Update)
	}
	if host.FirmwareUpdateWindowStart.AsTime().UTC().Format(time.RFC3339) != "2026-01-02T03:04:05Z" ||
		host.FirmwareUpdateWindowEnd.AsTime().UTC().Format(time.RFC3339) != "2026-01-03T03:04:05Z" {
		t.Errorf("window %v - %v", host.FirmwareUpdateWindowStart, host.FirmwareUpdateWindowEnd)
	}
	if got := host.Explored.GetLastExplorationError(); !strings.Contains(got, `"Unreachable"`) || !strings.Contains(got, "no route") {
		t.Errorf("last exploration error %q", got)
	}
}

func TestHostUpdateGateRules(t *testing.T) {
	yes, no := true, false
	open := func() *hsUpdateGateRow {
		v, _ := configversion.Parse("V1-T1666644937952268")
		return &hsUpdateGateRow{reportVersion: &v, hasTarget: true, stableHost: true, versionsDiffer: &yes,
			noOpenRequest: true, stateOK: true, autoupdateOn: true, windowOK: true}
	}
	closers := []struct {
		close  func(*hsUpdateGateRow)
		reason string
	}{
		{func(r *hsUpdateGateRow) { r.stableHost = false }, "not_stable_host"},
		{func(r *hsUpdateGateRow) { r.reportVersion = nil }, "no_explored_report"},
		{func(r *hsUpdateGateRow) { r.hasTarget = false }, "no_firmware_target"},
		{func(r *hsUpdateGateRow) { r.versionsDiffer = nil }, "firmware_versions_unavailable"},
		{func(r *hsUpdateGateRow) { r.versionsDiffer = &no }, "firmware_current"},
		{func(r *hsUpdateGateRow) { r.noOpenRequest = false }, "request_open"},
		{func(r *hsUpdateGateRow) { r.stateOK = false }, "not_ready"},
		{func(r *hsUpdateGateRow) { r.autoupdateOn = false }, "autoupdate_off_global"},
		{func(r *hsUpdateGateRow) { r.windowOK = false }, "outside_update_window"},
	}
	// Each gate alone, and the first of all later gates closed together.
	for i, c := range closers {
		row := open()
		c.close(row)
		if got := hsHostUpdateEligibility([]*hsUpdateGateRow{row}, nil, nil, false); got != c.reason {
			t.Errorf("gate %d alone: got %q, want %q", i, got, c.reason)
		}
		row = open()
		for _, later := range closers[i:] {
			if i == 3 && later.reason == "firmware_current" {
				continue // versions_differ is already None
			}
			later.close(row)
		}
		if got := hsHostUpdateEligibility([]*hsUpdateGateRow{row}, nil, nil, false); got != c.reason {
			t.Errorf("gates from %d closed: got %q, want %q", i, got, c.reason)
		}
	}
	if got := hsHostUpdateEligibility([]*hsUpdateGateRow{open()}, nil, nil, false); got != "" {
		t.Errorf("open row: got %q", got)
	}
	if got := hsHostUpdateEligibility([]*hsUpdateGateRow{open()}, nil, nil, true); got != "disable_list" {
		t.Errorf("open row on the disable list: got %q", got)
	}
	if got := hsHostUpdateEligibility(nil, nil, nil, false); got != "no_explored_report" {
		t.Errorf("no rows: got %q", got)
	}
	// The host's own flag names the autoupdate gate.
	row := open()
	row.autoupdateOn = false
	if got := hsHostUpdateEligibility([]*hsUpdateGateRow{row}, nil, &no, false); got != "autoupdate_off_host" {
		t.Errorf("host flag off: got %q", got)
	}
	// Without a passing row the reason is the row of the BMC address, else
	// of the lowest address.
	a, b := netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("10.0.0.1")
	rowA, rowB := open(), open()
	rowA.bmcAddress, rowA.stateOK = &a, false
	rowB.bmcAddress, rowB.noOpenRequest = &b, false
	if got := hsHostUpdateEligibility([]*hsUpdateGateRow{rowA, rowB}, &a, nil, false); got != "not_ready" {
		t.Errorf("row of the bmc address: got %q", got)
	}
	if got := hsHostUpdateEligibility([]*hsUpdateGateRow{rowA, rowB}, nil, nil, false); got != "request_open" {
		t.Errorf("row of the lowest address: got %q", got)
	}

	if _, known := hsFirmwarePolicy(nil, nil, false); known {
		t.Error("policy without rows is known")
	}
	if reason, known := hsFirmwarePolicy([]*hsUpdateGateRow{open()}, nil, false); !known || reason != "" {
		t.Errorf("policy of an open row: %q %v", reason, known)
	}
	if reason, _ := hsFirmwarePolicy([]*hsUpdateGateRow{open()}, nil, true); reason != "disable_list" {
		t.Errorf("policy on the disable list: %q", reason)
	}
	if reason, _ := hsFirmwarePolicy([]*hsUpdateGateRow{row}, &yes, false); reason != "autoupdate_off_global" {
		t.Errorf("policy with the gate closed: %q", reason)
	}
}

func TestListHostsWaitingForReprovisioning(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	h := newFdelTestHost(t, s, 116)
	other := newFdelTestHost(t, s, 118)

	find := func() *pb.HostReprovisioningListResponse_HostReprovisioningListItem {
		t.Helper()
		resp, err := s.ListHostsWaitingForReprovisioning(ctx, &pb.HostReprovisioningListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var found *pb.HostReprovisioningListResponse_HostReprovisioningListItem
		for _, item := range resp.Hosts {
			if item.GetId().GetId() == other.host.String() {
				t.Error("a host without a request is listed")
			}
			if item.GetId().GetId() == h.host.String() {
				found = item
			}
		}
		return found
	}
	if find() != nil {
		t.Fatal("a host without a request is listed")
	}
	swpsTestExec(t, s, `UPDATE machines SET host_reprovisioning_requested = $2::jsonb WHERE id = $1`, h.host.String(),
		`{"requested_at": "2026-02-03T04:05:06Z", "initiator": "fm-test", "started_at": null, "user_approval_received": true}`)
	item := find()
	if item == nil {
		t.Fatal("the host with a request is not listed")
	}
	if item.State != machinemodel.Display(machinemodel.ManagedHostStateCreated{}) || item.Initiator != "fm-test" ||
		item.RequestedAt.AsTime().UTC().Format(time.RFC3339) != "2026-02-03T04:05:06Z" || item.InitiatedAt != nil || !item.UserApprovalReceived {
		t.Errorf("item %v", item)
	}
	swpsTestExec(t, s, `UPDATE machines SET host_reprovisioning_requested = $2::jsonb WHERE id = $1`, h.host.String(),
		`{"requested_at": "2026-02-03T04:05:06Z", "initiator": "fm-test", "started_at": "2026-02-03T05:05:06Z", "user_approval_received": false}`)
	if item = find(); item == nil || item.InitiatedAt.AsTime().UTC().Format(time.RFC3339) != "2026-02-03T05:05:06Z" || item.UserApprovalReceived {
		t.Errorf("started item %v", item)
	}
}

// fmTestRustSource reads a Rust source file of the Core tree with string
// line continuations (`\` at the end of a line) joined, as rustc reads them.
func fmTestRustSource(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile("../../../crates/" + path)
	if err != nil {
		t.Skip("crates tree not present: ", err)
	}
	return regexp.MustCompile(`\\\n\s*`).ReplaceAllString(string(raw), "")
}

// TestMachineReadSQLMatchesCore pins the SQL text of the machine read
// handlers to Core's source.
func TestMachineReadSQLMatchesCore(t *testing.T) {
	for _, c := range []struct{ name, path, sql string }{
		{"lldp neighbors", "api-db/src/machine_lldp_neighbor.rs", fmLldpNeighborsSQL},
		{"gpu chassis skus", "api-db/src/explored_endpoints.rs", fmGpuChassisSkusSQL},
		{"host reprovisioning list", "api-db/src/machine.rs", `"{}` + hrlListSQLTail + `"`},
		{"read only snapshot", "api-db/src/lib.rs", `"SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"`},
	} {
		if !strings.Contains(fmTestRustSource(t, c.path), c.sql) {
			t.Errorf("%s: the SQL is not in crates/%s:\n%s", c.name, c.path, c.sql)
		}
	}

	// find_update_gates is a concatcp! of literals and the predicate
	// constants: rebuild it from the Rust source and compare.
	source := fmTestRustSource(t, "api-db/src/host_machine_update.rs")
	consts := map[string]string{}
	for _, m := range regexp.MustCompile(`(?s)const (PRED_[A-Z_]+|JOIN_DESIRED): &str =\s*"(.*?)";`).FindAllStringSubmatch(source, -1) {
		consts[m[1]] = m[2]
	}
	for name, want := range map[string]string{
		"PRED_HOST": hsPredHost, "PRED_STATE": hsPredState, "PRED_NO_REQ": hsPredNoReq, "PRED_VERSIONS": hsPredVersions,
		"PRED_AUTO": hsPredAuto, "PRED_WINDOW": hsPredWindow, "JOIN_DESIRED": hsJoinDesired,
	} {
		if consts[name] != want {
			t.Errorf("%s: Core has %q, the port %q", name, consts[name], want)
		}
	}
	start := strings.Index(source, "pub async fn find_update_gates")
	if start < 0 {
		t.Fatal("find_update_gates is not in host_machine_update.rs")
	}
	body := source[start:]
	open := strings.Index(body, "concatcp!(")
	end := strings.Index(body, "\n    );")
	if open < 0 || end < open {
		t.Fatal("find_update_gates has no concatcp! query")
	}
	var rebuilt strings.Builder
	for _, m := range regexp.MustCompile(`(?s)"((?:[^"\\]|\\.)*)"|([A-Z_]{4,})`).FindAllStringSubmatch(body[open+len("concatcp!("):end], -1) {
		if m[2] != "" {
			value, ok := consts[m[2]]
			if !ok {
				t.Fatalf("find_update_gates uses an unknown constant %s", m[2])
			}
			rebuilt.WriteString(value)
			continue
		}
		rebuilt.WriteString(m[1])
	}
	if rebuilt.String() != hsFindUpdateGatesSQL {
		t.Errorf("find_update_gates differs from Core's:\n--- core\n%s\n--- port\n%s", rebuilt.String(), hsFindUpdateGatesSQL)
	}

	// The compact managed host template is Core's file.
	core, err := os.ReadFile("../../../crates/api-db/src/sql/managed_hosts_compact.sql.template")
	if err != nil {
		t.Skip("crates tree not present: ", err)
	}
	port, err := os.ReadFile("../machinedb/sql/managed_hosts_compact.sql.template")
	if err != nil {
		t.Fatal(err)
	}
	if string(core) != string(port) {
		t.Error("machinedb/sql/managed_hosts_compact.sql.template differs from Core's")
	}
}
