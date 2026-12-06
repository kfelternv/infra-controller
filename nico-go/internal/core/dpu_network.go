package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// RecordDpuNetworkStatus: crates/api-core/src/handlers/dpu.rs:1460
// (record_dpu_network_status) and :1576 (process_dpu_network_status).
//
// Not ported, answered with Unimplemented when the request carries the data:
// the instance network observation (instance_network_config_version), the
// service VPC observation, the extension service observation
// (dpu_extension_service_version), the LLDP report and, when ewethers and
// Astra are enabled, the Astra config status.

// dpunetConvertDpuMachineID is utils::convert_and_log_machine_id for a
// DpuMachineId target. In Core an id that is not a DPU id is rejected while
// the request is decoded; here it is InvalidArgument with the conversion
// error.
func dpunetConvertDpuMachineID(id *pb.MachineId) (machinemodel.DpuMachineID, error) {
	machineID, err := convertMachineID(id)
	if err != nil {
		return machinemodel.DpuMachineID{}, err
	}
	dpuID, err := machineID.AsDpu()
	if err != nil {
		return machinemodel.DpuMachineID{}, invalidArg("%s", err)
	}
	return dpuID, nil
}

// dpunetConversionError is CarbideError::RpcDataConversionError: invalid
// argument with the conversion error's own text.
func dpunetConversionError(format string, a ...any) error {
	return invalidArg(format, a...)
}

// dpunetLinkObservation is DpuLinkStatusObservation
// (crates/api-model/src/machine/network.rs:57).
type dpunetLinkObservation struct {
	LinkType         *string `json:"link_type"`
	State            *string `json:"state"`
	CarrierUp        *bool   `json:"carrier_up"`
	Mtu              *uint32 `json:"mtu"`
	CarrierUpCount   *uint32 `json:"carrier_up_count"`
	CarrierDownCount *uint32 `json:"carrier_down_count"`
}

// dpunetFabricInterfaceObservation is DpuFabricInterfaceStatusObservation
// (crates/api-model/src/machine/network.rs:51).
type dpunetFabricInterfaceObservation struct {
	InterfaceName string                 `json:"interface_name"`
	LinkData      *dpunetLinkObservation `json:"link_data"`
}

// dpunetObservation is `TryFrom<rpc::DpuNetworkStatus> for
// MachineNetworkStatusObservation` (crates/rpc/src/model/machine/network.rs:138).
func dpunetObservation(req *pb.DpuNetworkStatus, dpuID machinemodel.DpuMachineID) (machinemodel.MachineNetworkStatusObservation, error) {
	var obs machinemodel.MachineNetworkStatusObservation

	observedAt := time.Now().UTC()
	if ts := req.GetObservedAt(); ts != nil {
		if err := ts.CheckValid(); err != nil {
			return obs, dpunetConversionError("timestamp %s is not valid", ts.AsTime().Format(time.RFC3339Nano))
		}
		observedAt = ts.AsTime()
	}

	if req.InstanceConfigVersion != nil {
		if _, err := configversion.Parse(*req.InstanceConfigVersion); err != nil {
			return obs, dpunetConversionError("version string applied_config.instance_config_version: %s is not valid", *req.InstanceConfigVersion)
		}
	}
	if req.InstanceNetworkConfigVersion != nil {
		if _, err := configversion.Parse(*req.InstanceNetworkConfigVersion); err != nil {
			return obs, dpunetConversionError("version string applied_config.instance_network_config_version: %s is not valid", *req.InstanceNetworkConfigVersion)
		}
		return obs, unimplemented("RecordDpuNetworkStatus: instance network observation (instance_network_config_version) is not ported")
	}
	if req.GetServiceVpcNetworkObservation() != nil {
		return obs, unimplemented("RecordDpuNetworkStatus: service VPC network observation is not ported")
	}

	obs.ObservedAt = observedAt
	obs.MachineID = dpuID
	obs.AgentVersion = req.DpuAgentVersion
	if req.NetworkConfigVersion != nil {
		// `.and_then(|n| n.parse().ok())`: an unparsable version is dropped.
		if v, err := configversion.Parse(*req.NetworkConfigVersion); err == nil {
			obs.NetworkConfigVersion = &v
		}
	}
	obs.ClientCertificateExpiry = req.ClientCertificateExpiryUnixEpochSecs
	obs.FabricInterfaces = []json.RawMessage{}
	for _, iface := range req.GetFabricInterfaces() {
		fabric := dpunetFabricInterfaceObservation{InterfaceName: iface.GetInterfaceName()}
		if link := iface.GetLinkData(); link != nil {
			fabric.LinkData = &dpunetLinkObservation{
				LinkType: link.LinkType, State: link.State, CarrierUp: link.CarrierUp,
				Mtu: link.Mtu, CarrierUpCount: link.CarrierUpCount, CarrierDownCount: link.CarrierDownCount,
			}
		}
		raw, err := json.Marshal(fabric)
		if err != nil {
			return obs, internalf("%s", err)
		}
		obs.FabricInterfaces = append(obs.FabricInterfaces, raw)
	}
	return obs, nil
}

// dpunetHealthReport is `TryFrom<health::HealthReport> for
// health_report::HealthReport` (crates/rpc/src/lib.rs:535). The handler maps
// a conversion error to CarbideError::internal.
func dpunetHealthReport(report *pb.HealthReport) (machinemodel.HealthReport, error) {
	var out machinemodel.HealthReport
	if report.GetSource() == "" {
		return out, internalf("missing source field")
	}
	timestamp := func(ts *timestamppb.Timestamp) (*time.Time, error) {
		if ts == nil {
			return nil, nil
		}
		if err := ts.CheckValid(); err != nil {
			return nil, internalf("could not parse timestamp")
		}
		t := ts.AsTime()
		return &t, nil
	}
	out.Successes = []machinemodel.HealthProbeSuccess{}
	for _, success := range report.GetSuccesses() {
		if success.GetId() == "" {
			return out, internalf("missing alert or success id field")
		}
		out.Successes = append(out.Successes, machinemodel.HealthProbeSuccess{ID: success.GetId(), Target: success.Target})
	}
	out.Alerts = []machinemodel.HealthProbeAlert{}
	for _, alert := range report.GetAlerts() {
		classifications := []string{}
		for _, c := range alert.GetClassifications() {
			if c == "" {
				return out, internalf("empty classification")
			}
			classifications = append(classifications, c)
		}
		if alert.GetId() == "" {
			return out, internalf("missing alert or success id field")
		}
		converted := machinemodel.HealthProbeAlert{
			ID: alert.GetId(), Message: alert.GetMessage(), TenantMessage: alert.TenantMessage, Classifications: classifications,
		}
		if alert.Target != nil && *alert.Target != "" {
			converted.Target = alert.Target
		}
		since, err := timestamp(alert.GetInAlertSince())
		if err != nil {
			return out, err
		}
		converted.InAlertSince = since
		out.Alerts = append(out.Alerts, converted)
	}
	out.Source = report.GetSource()
	observedAt, err := timestamp(report.GetObservedAt())
	if err != nil {
		return out, err
	}
	out.ObservedAt = observedAt
	out.TriggeredBy = report.TriggeredBy
	return out, nil
}

// dpunetParseDhcpTimestamp is `timestamp.parse::<DateTime<Utc>>()`: RFC 3339
// with any offset. The text of the parse error is Go's, not chrono's.
func dpunetParseDhcpTimestamp(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		var err2 error
		if t, err2 = time.Parse("2006-01-02 15:04:05.999999999Z07:00", s); err2 != nil {
			return time.Time{}, err
		}
	}
	return t.UTC(), nil
}

func (s *Server) dpunetAstraEnabled() bool {
	return s.cfg.EwethersEnabled && s.cfg.DpuNetwork.AstraEnabled
}

// RecordDpuNetworkStatus stores what the DPU agent reports: the applied
// network config versions and the DPU's health.
func (s *Server) RecordDpuNetworkStatus(ctx context.Context, req *pb.DpuNetworkStatus) (*emptypb.Empty, error) {
	dpuID, err := dpunetConvertDpuMachineID(req.GetDpuMachineId())
	if err != nil {
		return nil, err
	}

	var anyObservedVersionChanged bool
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		inputs, err := machinedb.FindDpuNetworkStatusInputs(ctx, tx, dpuID)
		if err != nil {
			return machineStatus(err)
		}
		if inputs == nil {
			return notFound("machine", dpuID.String())
		}

		// Reject what is not ported before anything is written. Core
		// processes the Astra status after both transactions.
		if req.GetAstraConfigStatus() != nil && s.dpunetAstraEnabled() {
			return unimplemented("RecordDpuNetworkStatus: Astra config status is not ported")
		}

		obs, err := dpunetObservation(req, dpuID)
		if err != nil {
			return err
		}
		if obs.AgentVersion != nil {
			if obs.AgentVersionSupersededAt, err = machinedb.ForgeVersionDateSuperseded(ctx, tx, *obs.AgentVersion); err != nil {
				return machineStatus(err)
			}
		}

		anyObservedVersionChanged = true
		if old := inputs.NetworkStatusObservation; old != nil {
			if anyObservedVersionChanged, err = old.AnyObservedVersionChanged(obs); err != nil {
				return internalf("%s", err)
			}
		}

		applied, err := machinedb.UpdateNetworkStatusObservation(ctx, tx, dpuID, obs)
		if err != nil {
			return machineStatus(err)
		}
		if !applied {
			// `DatabaseError::from(MachineObservationNotCurrent)`: "update
			// machine status observation" with sqlx RowNotFound.
			return status.Error(codes.Internal, "internal database error")
		}
		if changed := inputs.NetworkConfig.Value.UseAdminNetworkChanged; changed != nil && *changed &&
			obs.NetworkConfigVersion != nil && *obs.NetworkConfigVersion == inputs.NetworkConfig.Version {
			// NotApplied is another writer having cleared the flag or
			// changed the configuration; the report is processed anyway.
			cleared, err := machinedb.ClearUseAdminNetworkChangedIfVersionMatches(ctx, tx, dpuID, inputs.NetworkConfig.Version)
			if err != nil {
				return machineStatus(err)
			}
			if cleared {
				slog.Info("Cleared use_admin_network_changed after matching-version ACK; OVS restart may have been skipped by agents that do not support the flag",
					"dpu_machine_id", dpuID.String(), "network_config_version", inputs.NetworkConfig.Version.String())
			}
		}

		if req.DpuExtensionServiceVersion != nil {
			return unimplemented("RecordDpuNetworkStatus: extension service status observation is not ported")
		}

		// Store the DPU submitted health report.
		if req.GetDpuHealth() == nil {
			return missingArgument("dpu_health")
		}
		report, err := dpunetHealthReport(req.GetDpuHealth())
		if err != nil {
			return err
		}
		// What the agent sends as source and time is replaced.
		now := time.Now().UTC()
		report.Source = machinemodel.HealthReportDpuAgentSource
		report.ObservedAt = &now
		report.UpdateInAlertSince(inputs.DpuAgentHealthReport, time.Now().UTC())
		if err := machinedb.UpdateDpuAgentHealthReport(ctx, tx, dpuID, report); err != nil {
			return machineStatus(err)
		}

		for _, last := range req.GetLastDhcpRequests() {
			if last.GetHostInterfaceId() == nil {
				return missingArgument("applied_config.last_dhcp_request.host_interface_id")
			}
			timestamp, err := dpunetParseDhcpTimestamp(last.GetTimestamp())
			if err != nil {
				return invalidArg("failed parsing dhcp timestamp: %s", err)
			}
			if err := machinedb.UpdateReportedLastDhcp(ctx, tx, last.GetHostInterfaceId().GetValue(), timestamp); err != nil {
				return machineStatus(err)
			}
		}

		if req.GetLldp() != nil {
			return unimplemented("RecordDpuNetworkStatus: LLDP report is not ported")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Upgrade inputs are read after the report is committed.
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		policy, found, err := machinedb.GetDpuAgentUpgradePolicy(ctx, tx)
		if err != nil {
			return machineStatus(err)
		}
		if !found {
			return nil
		}
		upgrade, err := machinedb.FindDpuAgentUpgradeStatus(ctx, tx, dpuID)
		if err != nil {
			return machineStatus(err)
		}
		if upgrade == nil {
			return notFound("machine", dpuID.String())
		}
		if upgrade.HostDpfUsedForIngestion {
			// DPF-managed DPUs do not use this upgrade path; a stale
			// request is cleared.
			if upgrade.UpgradeRequested {
				return machineStatus(machinedb.SetDpuAgentUpgradeRequested(ctx, tx, dpuID, false, s.cfg.DpuNetwork.BuildVersion))
			}
			return nil
		}
		return machineStatus(machinedb.ApplyAgentUpgradePolicy(ctx, tx, policy, upgrade, s.cfg.DpuNetwork.BuildVersion))
	})
	if err != nil {
		return nil, err
	}

	// process_astra_config_status returns early unless ewethers and Astra
	// are enabled; with both enabled the request was rejected above.

	// Wake the host state handler up, only if something it reacts to
	// changed. A failed wake-up does not fail the request.
	if anyObservedVersionChanged {
		if err := s.dpunetWakeupHostStateHandler(ctx, dpuID); err != nil {
			slog.Warn("state handler wakeup failed", "trigger", "dpu_network_status", "machine_id", dpuID.String(), "err", err)
		}
	}
	return &emptypb.Empty{}, nil
}

// dpunetWakeupHostStateHandler is wakeup_host_state_handler_by_dpu_id
// (dpu.rs:1806): enqueue the host the DPU is attached to. Only the host
// lookup can fail it; a failed enqueue is logged.
func (s *Server) dpunetWakeupHostStateHandler(ctx context.Context, dpuID machinemodel.DpuMachineID) error {
	hosts, err := machinedb.LoadDpuHostAssociations(ctx, s.db, []machinemodel.DpuMachineID{dpuID})
	if err != nil {
		return err
	}
	if hostID, ok := hosts.HostMachineID(dpuID); ok {
		if _, err := s.enqueueMachine(ctx, hostID.MachineID); err != nil {
			slog.Warn("state handler wakeup failed", "trigger", "dpu_network_status", "machine_id", hostID.String(), "err", err)
		}
	}
	return nil
}
