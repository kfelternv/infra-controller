package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindMachineIds and FindMachinesByIds:
// crates/api-core/src/handlers/machine.rs, with the queries of
// crates/api-db/src/machine.rs, managed_host.rs, machine_lldp_neighbor.rs
// and explored_endpoints.rs (all but the last two already ported in
// internal/machinedb). The model to proto conversion is machine_proto.go.

// MachineReadConfig is the part of Core's runtime config the machine read
// handlers use. A nil field is Core's default.
type MachineReadConfig struct {
	// HostHealth is `host_health` (LoadSnapshotOptions.host_health_config).
	HostHealth *machinemodel.HostHealthConfig
	// FailureRetryTime is `machine_state_controller.failure_retry_time`, the
	// input of MachineSlaConfig::new. Core's default is 90 minutes.
	FailureRetryTime *time.Duration
	// FirmwareGlobal is `firmware_global`, read by FindHostStatesByIds.
	FirmwareGlobal FirmwareGlobalConfig
}

func (c MachineReadConfig) hostHealth() machinemodel.HostHealthConfig {
	if c.HostHealth != nil {
		return *c.HostHealth
	}
	return machinemodel.DefaultHostHealthConfig()
}

func (c MachineReadConfig) slaConfig() machinemodel.MachineSlaConfig {
	if c.FailureRetryTime != nil {
		return machinemodel.NewMachineSlaConfig(*c.FailureRetryTime)
	}
	return machinemodel.DefaultMachineSlaConfig()
}

// fmParseMachineIDs parses the request's machine ids. Core's prost types
// carry a parsed MachineId, so an unparsable id fails while the request is
// decoded; here it is InvalidArgument with the parse error, as in the other
// ported handlers.
func fmParseMachineIDs(ids []*pb.MachineId) ([]machinemodel.MachineID, error) {
	out := make([]machinemodel.MachineID, 0, len(ids))
	for _, id := range ids {
		parsed, err := machinemodel.ParseMachineID(id.GetId())
		if err != nil {
			return nil, invalidArg("%s", err)
		}
		out = append(out, parsed)
	}
	return out, nil
}

// fmMachineIDProto is the MachineId a response carries.
func fmMachineIDProto(id machinemodel.MachineID) *pb.MachineId {
	return &pb.MachineId{Id: id.String()}
}

// FindMachineIds is handlers::machine::find_machine_ids (machine.rs:71) with
// `TryFrom<rpc::forge::MachineSearchConfig> for MachineSearchConfig`
// (crates/rpc/src/model/machine/machine_search_config.rs:23) and
// db::machine::find_machine_ids (api-db machine.rs:3290).
func (s *Server) FindMachineIds(ctx context.Context, req *pb.MachineSearchConfig) (*pb.MachineIdList, error) {
	cfg := machinedb.MachineSearchConfig{
		IncludeDpus:          req.GetIncludeDpus(),
		IncludeHistory:       req.GetIncludeHistory(),
		IncludePredictedHost: req.GetIncludePredictedHost(),
		OnlyMaintenance:      req.GetOnlyMaintenance(),
		OnlyQuarantine:       req.GetOnlyQuarantine(),
		ExcludeHosts:         req.GetExcludeHosts(),
		// for_update is not exposed to API callers; controller_state is None.
		MnnvlOnly:           req.GetMnnvlOnly(),
		OnlyWithPowerState:  req.OnlyWithPowerState,
		OnlyWithHealthAlert: req.OnlyWithHealthAlert,
	}
	if req.InstanceTypeId != nil {
		// `t.parse::<InstanceTypeId>()` fails only on the empty string.
		if *req.InstanceTypeId == "" {
			return nil, invalidArg("instance type ID %s is not valid", *req.InstanceTypeId)
		}
		cfg.InstanceTypeID = req.InstanceTypeId
	}
	if req.RackId != nil {
		cfg.RackID = ptrTo(req.RackId.GetId())
	}

	ids, err := machinedb.FindMachineIDs(ctx, s.db, cfg)
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.MachineIdList{}
	for _, id := range ids {
		out.MachineIds = append(out.MachineIds, fmMachineIDProto(id))
	}
	return out, nil
}

// fmLldpNeighborsSQL is the query of db::machine_lldp_neighbor::find_by_machine_ids
// (crates/api-db/src/machine_lldp_neighbor.rs:42).
const fmLldpNeighborsSQL = "SELECT machine_id, local_mac_address, local_port, chassis_id_type, chassis_id_value, " +
	"remote_port_type, remote_port_value, system_name, system_description, " +
	"management_addresses, med_serial, med_manufacturer, med_model " +
	"FROM machine_lldp_neighbors WHERE machine_id = ANY($1) " +
	"ORDER BY machine_id, local_mac_address, local_port, chassis_id_type, chassis_id_value, " +
	"remote_port_type, remote_port_value"

// fmLldpNeighbors is db::machine_lldp_neighbor::find_by_machine_ids with
// `impl From<LldpNeighbor> for rpc::forge::InterfaceLldp`
// (crates/rpc/src/model/lldp.rs:52).
func fmLldpNeighbors(ctx context.Context, q querier, ids []machinemodel.MachineID) (map[string][]*pb.InterfaceLldp, error) {
	out := map[string][]*pb.InterfaceLldp{}
	if len(ids) == 0 {
		return out, nil
	}
	text := make([]string, len(ids))
	for i, id := range ids {
		text[i] = id.String()
	}
	rows, err := q.QueryContext(ctx, fmLldpNeighborsSQL, text)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			machineID, localMac, localPort, chassisIDType, chassisIDValue  string
			remotePortType, remotePortValue, systemName, systemDescription string
			managementAddresses                                            pgtype.FlatArray[string]
			medSerial, medManufacturer, medModel                           *string
		)
		if err := rows.Scan(&machineID, &localMac, &localPort, &chassisIDType, &chassisIDValue,
			&remotePortType, &remotePortValue, &systemName, &systemDescription,
			pgTypes.SQLScanner(&managementAddresses), &medSerial, &medManufacturer, &medModel); err != nil {
			return nil, err
		}
		m, err := mustMAC(localMac)
		if err != nil {
			return nil, err
		}
		var med *pb.LldpMedInventory
		if medSerial != nil || medManufacturer != nil || medModel != nil {
			med = &pb.LldpMedInventory{Serial: medSerial, Manufacturer: medManufacturer, Model: medModel}
		}
		out[machineID] = append(out[machineID], &pb.InterfaceLldp{
			MacAddress: m.String(),
			// The deprecated combined `id`/`remote_port` fields are left empty.
			Lldp: &pb.LldpSwitchData{
				Name:            systemName,
				Description:     systemDescription,
				LocalPort:       localPort,
				IpAddress:       []string(managementAddresses),
				IdType:          chassisIDType,
				IdValue:         chassisIDValue,
				RemotePortType:  remotePortType,
				RemotePortValue: remotePortValue,
				MedInventory:    med,
			},
		})
	}
	return out, rows.Err()
}

// fmGpuChassisSku is model::site_explorer::GpuChassisSku.
type fmGpuChassisSku struct {
	serialNumber string
	sku          *string
}

// fmGpuChassisIDPrefix is GPU_CHASSIS_ID_PREFIX
// (crates/api-model/src/site_explorer/mod.rs:2153).
const fmGpuChassisIDPrefix = "HGX_GPU_"

// fmGpuChassisSkusSQL is the query of
// db::explored_endpoints::find_gpu_chassis_skus_by_ips
// (crates/api-db/src/explored_endpoints.rs:216).
const fmGpuChassisSkusSQL = `SELECT ee.address, chassis->>'SerialNumber' AS serial_number, chassis->>'SKU' AS sku
        FROM explored_endpoints ee
        CROSS JOIN LATERAL jsonb_array_elements(ee.exploration_report->'Chassis') AS chassis
        WHERE ee.address = ANY($1)
          AND starts_with(chassis->>'Id', $2)
          AND chassis->>'SerialNumber' IS NOT NULL`

// fmGpuChassisSkusByIPs is db::explored_endpoints::find_gpu_chassis_skus_by_ips.
func fmGpuChassisSkusByIPs(ctx context.Context, q querier, ips []netip.Addr) (map[netip.Addr][]fmGpuChassisSku, error) {
	out := map[netip.Addr][]fmGpuChassisSku{}
	if len(ips) == 0 {
		return out, nil
	}
	text := make([]string, len(ips))
	for i, ip := range ips {
		text[i] = ip.String()
	}
	rows, err := q.QueryContext(ctx, fmGpuChassisSkusSQL, text, fmGpuChassisIDPrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			address, serial string
			sku             *string
		)
		if err := rows.Scan(&address, &serial, &sku); err != nil {
			return nil, err
		}
		ip, err := dbIP(address)
		if err != nil {
			return nil, err
		}
		// row.sku.filter(|sku| !sku.trim().is_empty())
		if sku != nil && strings.TrimSpace(*sku) == "" {
			sku = nil
		}
		out[ip] = append(out[ip], fmGpuChassisSku{serialNumber: serial, sku: sku})
	}
	return out, rows.Err()
}

// fmSkuForGpuSerial is GpuChassisSku::sku_for_gpu_serial
// (crates/api-model/src/site_explorer/mod.rs:2170): the SKU of the chassis
// with this serial, nil without a match, when the first match has no SKU, or
// when the matches disagree.
func fmSkuForGpuSerial(chassis []fmGpuChassisSku, gpuSerial string) *string {
	gpuSerial = strings.TrimSpace(gpuSerial)
	if gpuSerial == "" {
		return nil
	}
	var sku *string
	seen := false
	for _, c := range chassis {
		if strings.TrimSpace(c.serialNumber) != gpuSerial {
			continue
		}
		if !seen {
			if c.sku == nil {
				return nil
			}
			sku, seen = c.sku, true
			continue
		}
		if c.sku == nil || *c.sku != *sku {
			return nil
		}
	}
	if !seen {
		return nil
	}
	return ptrTo(*sku)
}

// FindMachinesByIds is handlers::machine::find_machines_by_ids
// (machine.rs:161) with snapshot_map_to_rpc_machines (machine.rs:1714).
//
// Core walks a HashMap of snapshots, so its machines come back in no fixed
// order; here they follow the request order (first occurrence of each id),
// then the standalone DPUs in the order the query returns them.
//
// Not ported, and so left unset in every machine (see machine_proto.go):
// status.capabilities with the SpectrumX capabilities of
// db::dpa_interface::find_spectrum_x_capabilities_by_machine_ids (that query
// is not run), status.infiniband, status.nvlink, status.spx,
// status.nic_firmware_dispatch and config.nic_firmware_card_selections.
func (s *Server) FindMachinesByIds(ctx context.Context, req *pb.MachinesByIdsRequest) (*pb.MachineList, error) {
	if err := s.checkFindByIDs(len(req.GetMachineIds())); err != nil {
		return nil, err
	}
	machineIDs, err := fmParseMachineIDs(req.GetMachineIds())
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	snapshots, err := machinedb.LoadByMachineIDs(ctx, s.db, machineIDs, machinedb.LoadSnapshotOptions{
		IncludeHistory:      req.GetIncludeHistory(),
		IncludeInstanceData: false,
	})
	if err != nil {
		return nil, dbErr(err)
	}
	// managed_host::load_by_machine_ids derives the aggregate health of every
	// snapshot it returns. A host and its DPUs share one snapshot value.
	derived := map[*machinemodel.ManagedHostStateSnapshot]bool{}
	for _, snapshot := range snapshots {
		if !derived[snapshot] {
			derived[snapshot] = true
			snapshot.DeriveAggregateHealth(s.cfg.MachineRead.hostHealth(), s.cfg.Build.BuildVersion, now)
		}
	}

	// A DPU can exist without a host association and therefore have no
	// managed-host snapshot.
	var standaloneDpuIDs []machinemodel.MachineID
	for _, id := range machineIDs {
		if _, ok := snapshots[id]; id.IsDpu() && !ok {
			standaloneDpuIDs = append(standaloneDpuIDs, id)
		}
	}
	var standaloneDpus []*machinemodel.Machine
	if len(standaloneDpuIDs) > 0 {
		standaloneDpus, err = machinedb.Find(ctx, s.db, machinedb.FilterList(standaloneDpuIDs),
			machinedb.MachineSearchConfig{IncludeHistory: req.GetIncludeHistory()})
		if err != nil {
			return nil, dbErr(err)
		}
	}

	// Machine discovery does not report GPU SKUs; the host BMC reports them
	// on its GPU chassis, which site explorer stores in the BMC's
	// exploration report.
	var hostBmcIPs []netip.Addr
	seenSnapshot := map[machinemodel.MachineID]bool{}
	var order []machinemodel.MachineID
	for _, id := range machineIDs {
		snapshot, ok := snapshots[id]
		if !ok || seenSnapshot[id] {
			continue
		}
		seenSnapshot[id] = true
		order = append(order, id)
		if !id.IsDpu() && snapshot.HostSnapshot.Row.BmcInfo.IP != nil {
			hostBmcIPs = append(hostBmcIPs, snapshot.HostSnapshot.Row.BmcInfo.IP.Addr)
		}
	}
	gpuChassisSkus, err := fmGpuChassisSkusByIPs(ctx, s.db, hostBmcIPs)
	if err != nil {
		return nil, dbErr(err)
	}
	lldp, err := fmLldpNeighbors(ctx, s.db, machineIDs)
	if err != nil {
		return nil, dbErr(err)
	}

	slaConfig := s.cfg.MachineRead.slaConfig()
	response := &pb.MachineList{}

	// snapshot_map_to_rpc_machines
	for _, id := range order {
		snapshot := snapshots[id]
		machine, err := fmSnapshotToProto(snapshot, id, slaConfig, now)
		if err != nil {
			return nil, dbErr(err)
		}
		if machine == nil {
			continue
		}
		if !id.IsDpu() && snapshot.HostSnapshot.Row.BmcInfo.IP != nil {
			if chassis, ok := gpuChassisSkus[snapshot.HostSnapshot.Row.BmcInfo.IP.Addr]; ok {
				for _, gpu := range machine.GetStatus().GetDiscoveryInfo().GetGpus() {
					gpu.Sku = fmSkuForGpuSerial(chassis, gpu.Serial)
				}
			}
		}
		response.Machines = append(response.Machines, machine)
	}

	// Standalone DPUs have no aggregate host health, so their SLA uses their
	// own state and health reports. A replacement report overrides all
	// merged reports.
	for _, dpu := range standaloneDpus {
		health := machinemodel.EmptyHealthReport("", now)
		if dpu.HealthReports.Replace != nil {
			health = *dpu.HealthReports.Replace
		} else {
			for _, source := range fmSortedSources(dpu.HealthReports.Merges) {
				health.Merge(dpu.HealthReports.Merges[source])
			}
		}
		sla := fmStateSLAProto(machinemodel.StateSLA(dpu.State.Value, dpu.State.Version, &health, slaConfig, now))
		machine, err := fmMachineToProto(dpu, now)
		if err != nil {
			return nil, dbErr(err)
		}
		machine.StateSla = sla
		machine.Status.Lifecycle.Sla = sla
		response.Machines = append(response.Machines, machine)
	}

	// LLDP is independent of host association and applies to both
	// snapshot-backed machines and standalone DPUs.
	for _, machine := range response.Machines {
		if neighbors, ok := lldp[machine.GetId().GetId()]; ok {
			delete(lldp, machine.GetId().GetId())
			machine.Status.LldpNeighbors = neighbors
		}
	}
	return response, nil
}

func fmSortedSources(m map[string]machinemodel.HealthReport) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// fmSnapshotToProto is ManagedHostStateSnapshotRpc::into_rpc_machine_state
// (crates/rpc/src/model/machine/mod.rs:595) for the host (id is a host id) or
// one of its DPUs. nil is Core's None: the DPU is not in the snapshot.
func fmSnapshotToProto(snapshot *machinemodel.ManagedHostStateSnapshot, id machinemodel.MachineID, slaConfig machinemodel.MachineSlaConfig, now time.Time) (*pb.Machine, error) {
	if snapshot.AggregateHealth == nil {
		return nil, fmt.Errorf("managed host %s has no aggregate health", snapshot.HostSnapshot.ID)
	}
	if !id.IsDpu() {
		host := snapshot.HostSnapshot
		sla := fmStateSLAProto(machinemodel.StateSLA(host.State.Value, host.State.Version, snapshot.AggregateHealth, slaConfig, now))
		machine, err := fmMachineToProto(host, now)
		if err != nil {
			return nil, err
		}
		machine.StateSla = sla
		machine.Status.Health = healthReportToProto(*snapshot.AggregateHealth)
		machine.Status.Lifecycle.Sla = sla
		return machine, nil
	}
	for _, dpu := range snapshot.DpuSnapshots {
		if dpu.ID != id {
			continue
		}
		sla := fmStateSLAProto(machinemodel.StateSLA(dpu.State.Value, dpu.State.Version, snapshot.AggregateHealth, slaConfig, now))
		machine, err := fmMachineToProto(dpu, now)
		if err != nil {
			return nil, err
		}
		// In case the DPU does not know the associated Host - we can
		// backfill the data here
		machine.StateSla = sla
		machine.Status.AssociatedHostMachineId = fmMachineIDProto(snapshot.HostSnapshot.ID)
		machine.Status.Lifecycle.Sla = sla
		return machine, nil
	}
	return nil, nil
}

// fmDecodeOptional decodes an `Option<T>` JSON column kept as raw JSON by
// machinemodel; nil is None.
func fmDecodeOptional[T any](column string, raw json.RawMessage) (*T, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", column, err)
	}
	return &v, nil
}
