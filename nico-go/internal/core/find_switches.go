package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindSwitchesByIds: crates/api-core/src/handlers/switch.rs:find_by_ids, with
// db::switch::find_by and find_switch_nvos_endpoints_by_ids
// (crates/api-db/src/switch.rs), the row decoding of `FromRow for Switch`
// (crates/api-model/src/switch/mod.rs) and `TryFrom<Switch> for rpc::Switch`
// (crates/rpc/src/model/switch.rs).
//
// This file also holds what the switch, power shelf and rack conversions
// share (find_power_shelves.go, find_racks.go).

// --- shared row and proto helpers ---------------------------------------------

// swfColumnErr is sqlx::Error::ColumnDecode for a named column.
func swfColumnErr(column string, err error) error {
	return fmt.Errorf("error occurred while decoding column %q: %w", column, err)
}

// swfJSONColumn is an `Option<sqlx::types::Json<T>>` column: its text, or ok
// false for SQL NULL.
func swfJSONColumn(row map[string]any, column string) (json.RawMessage, bool) {
	text, ok := columnText(row[column])
	if !ok {
		return nil, false
	}
	return json.RawMessage(text), true
}

// swfReshapeColumn decodes a NOT NULL jsonb column as shape.
func swfReshapeColumn(row map[string]any, column string, shape swfShape) ([]byte, error) {
	raw, ok := swfJSONColumn(row, column)
	if !ok {
		return nil, swfColumnErr(column, fmt.Errorf("unexpected null"))
	}
	out, err := shape.reshape(raw)
	if err != nil {
		return nil, swfColumnErr(column, err)
	}
	return out, nil
}

func swfTextColumn(row map[string]any, column string) (string, error) {
	text, ok := columnText(row[column])
	if !ok {
		return "", swfColumnErr(column, fmt.Errorf("unexpected null"))
	}
	return text, nil
}

// swfTimeColumn is an `Option<DateTime<Utc>>` column.
func swfTimeColumn(row map[string]any, column string) (*time.Time, error) {
	switch v := row[column].(type) {
	case nil:
		return nil, nil
	case time.Time:
		return &v, nil
	default:
		return nil, swfColumnErr(column, fmt.Errorf("expected a timestamp, got %T", v))
	}
}

// swfInt32Column is an `Option<i32>` column.
func swfInt32Column(row map[string]any, column string) (*int32, error) {
	switch v := row[column].(type) {
	case nil:
		return nil, nil
	case int64:
		return swfPtr(int32(v)), nil
	case int32:
		return &v, nil
	default:
		return nil, swfColumnErr(column, fmt.Errorf("expected an integer, got %T", v))
	}
}

func swfPtr[T any](v T) *T { return &v }

// swfVersionColumn is a ConfigVersion column.
func swfVersionColumn(row map[string]any, column string) (configversion.ConfigVersion, error) {
	text, err := swfTextColumn(row, column)
	if err != nil {
		return configversion.ConfigVersion{}, err
	}
	v, err := configversion.Parse(text)
	if err != nil {
		return configversion.ConfigVersion{}, swfColumnErr(column, err)
	}
	return v, nil
}

// swfMetadataColumns is the `name`, `description`, `labels` columns as
// `From<Metadata> for rpc::Metadata` (crates/rpc/src/model/metadata.rs:24).
func swfMetadataColumns(row map[string]any) (*pb.Metadata, error) {
	name, err := swfTextColumn(row, "name")
	if err != nil {
		return nil, err
	}
	description, err := swfTextColumn(row, "description")
	if err != nil {
		return nil, err
	}
	labels, err := swfTextColumn(row, "labels")
	if err != nil {
		return nil, err
	}
	md, err := metadataToProto(name, description, labels)
	if err != nil {
		return nil, swfColumnErr("labels", err)
	}
	return md, nil
}

// swfHealthColumn is the `health_reports` column: SQL NULL is the default
// (empty) HealthReportSources.
func swfHealthColumn(row map[string]any) (machinemodel.HealthReportSources, error) {
	raw, ok := swfJSONColumn(row, "health_reports")
	if !ok {
		return machinemodel.HealthReportSources{}, nil
	}
	var sources machinemodel.HealthReportSources
	if err := machinemodel.Unmarshal(raw, &sources); err != nil {
		return sources, swfColumnErr("health_reports", err)
	}
	return sources, nil
}

// swfMergedSources is `sources.merges.values()`: a BTreeMap, so by source.
func swfMergedSources(sources machinemodel.HealthReportSources) []machinemodel.HealthReport {
	keys := make([]string, 0, len(sources.Merges))
	for k := range sources.Merges {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]machinemodel.HealthReport, 0, len(keys))
	for _, k := range keys {
		out = append(out, sources.Merges[k])
	}
	return out
}

// swfAggregateHealth is derive_switch_aggregate_health
// (api-model switch/mod.rs:307), derive_power_shelf_aggregate_health
// (power_shelf/mod.rs:194) and derive_rack_aggregate_health (rack.rs:373):
// the replace report if there is one, else the merge reports merged into an
// empty report named source and observed now. each maps a merge report before
// it is merged (the rack's firmware mismatch summary); nil merges it as is.
func swfAggregateHealth(sources machinemodel.HealthReportSources, source string, now time.Time, each func(machinemodel.HealthReport) machinemodel.HealthReport) machinemodel.HealthReport {
	if sources.Replace != nil {
		return sources.Replace.Clone()
	}
	output := machinemodel.EmptyHealthReport(source, now)
	for _, report := range swfMergedSources(sources) {
		if each != nil {
			report = each(report)
		}
		output.Merge(report)
	}
	observed := now.UTC()
	output.ObservedAt = &observed
	return output
}

// swfHealthSourceOrigins is
//
//	health_reports.iter().map(|(hr, m)| rpc::HealthSourceOrigin { mode: m as i32, source: hr.source.clone() })
//
// HealthReportSources::iter (api-model health.rs:70) yields the merges by
// source and then the replace report.
func swfHealthSourceOrigins(sources machinemodel.HealthReportSources) []*pb.HealthSourceOrigin {
	var out []*pb.HealthSourceOrigin
	for _, r := range swfMergedSources(sources) {
		out = append(out, &pb.HealthSourceOrigin{Mode: pb.HealthReportApplyMode_Merge, Source: r.Source})
	}
	if sources.Replace != nil {
		out = append(out, &pb.HealthSourceOrigin{Mode: pb.HealthReportApplyMode_Replace, Source: sources.Replace.Source})
	}
	return out
}

// swfStateReason is `From<PersistentStateHandlerOutcome> for
// rpc::forge::ControllerStateReason`
// (crates/rpc/src/model/controller_outcome.rs:31).
func swfStateReason(o statecontroller.PersistentStateHandlerOutcome) *pb.ControllerStateReason {
	out := &pb.ControllerStateReason{}
	switch o.Outcome {
	case statecontroller.OutcomeWait:
		out.Outcome, out.OutcomeMsg = pb.ControllerStateOutcome_WAIT, swfPtr(o.Reason)
	case statecontroller.OutcomeError:
		out.Outcome, out.OutcomeMsg = pb.ControllerStateOutcome_ERROR, swfPtr(o.Err)
	case statecontroller.OutcomeTransition:
		out.Outcome = pb.ControllerStateOutcome_TRANSITION
	default: // DoNothing, DoNothingWithDetails
		out.Outcome = pb.ControllerStateOutcome_DO_NOTHING
	}
	if o.SourceRef != nil && o.Outcome != statecontroller.OutcomeDoNothingWithDetails {
		ref := &pb.ControllerStateSourceReference{File: o.SourceRef.File}
		// `source_ref.line.try_into().unwrap_or_default()`: u32 to i32.
		if o.SourceRef.Line <= 1<<31-1 {
			ref.Line = int32(o.SourceRef.Line)
		}
		out.SourceRef = ref
	}
	return out
}

// swfOutcomeColumn is the `controller_state_outcome` column as
// `Option<Json<PersistentStateHandlerOutcome>>`. emptyIsNone is the rack's
// rule that a stored `{}` is None (api-model rack.rs:438).
func swfOutcomeColumn(row map[string]any, emptyIsNone bool) (*pb.ControllerStateReason, error) {
	raw, ok := swfJSONColumn(row, "controller_state_outcome")
	if !ok {
		return nil, nil
	}
	if emptyIsNone {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil && obj != nil && len(obj) == 0 {
			return nil, nil
		}
	}
	var outcome statecontroller.PersistentStateHandlerOutcome
	if err := json.Unmarshal(raw, &outcome); err != nil {
		return nil, swfColumnErr("controller_state_outcome", err)
	}
	return swfStateReason(outcome), nil
}

// swfStateSLA is `From<StateSla> for rpc::forge::StateSla`
// (crates/rpc/src/model/mod.rs:126).
func swfStateSLA(sla statecontroller.StateSLA) *pb.StateSla {
	out := &pb.StateSla{TimeInStateAboveSla: sla.TimeInStateAboveSLA}
	if sla.SLA != nil {
		out.Sla = durationpb.New(*sla.SLA)
	}
	return out
}

// swfBmcInfoShape is model::bmc_info::BmcInfo (api-model bmc_info.rs:31).
var swfBmcInfoShape = swfStruct{
	swfOptField("machine_interface_id", swfUUID{}),
	swfOptField("ip", swfStr{}),
	swfOptField("port", swfU16),
	swfOptField("mac", swfStr{}),
	swfOptField("version", swfStr{}),
	swfOptField("firmware_version", swfStr{}),
}

// swfBmcInfoColumn is the `bmc_info` column through `From<BmcInfo> for
// rpc::BmcInfo` (crates/rpc/src/model/bmc_info.rs:55). ip is the BMC address
// the inventory lookup uses.
func swfBmcInfoColumn(row map[string]any) (info *pb.BmcInfo, ip *netip.Addr, err error) {
	raw, ok := swfJSONColumn(row, "bmc_info")
	if !ok {
		return nil, nil, nil
	}
	fail := func(err error) (*pb.BmcInfo, *netip.Addr, error) {
		return nil, nil, swfColumnErr("bmc_info", err)
	}
	shaped, err := swfBmcInfoShape.reshape(raw)
	if err != nil {
		return fail(err)
	}
	var v struct {
		MachineInterfaceID *string `json:"machine_interface_id"`
		IP                 *string `json:"ip"`
		Port               *uint32 `json:"port"`
		Mac                *string `json:"mac"`
		Version            *string `json:"version"`
		FirmwareVersion    *string `json:"firmware_version"`
	}
	if err := json.Unmarshal(shaped, &v); err != nil {
		return fail(err)
	}
	info = &pb.BmcInfo{Port: v.Port, Version: v.Version, FirmwareVersion: v.FirmwareVersion}
	if v.MachineInterfaceID != nil {
		info.MachineInterfaceId = &pb.MachineInterfaceId{Value: *v.MachineInterfaceID}
	}
	if v.IP != nil {
		// `IpAddr`'s Deserialize and Display.
		addr, err := netip.ParseAddr(*v.IP)
		if err != nil || addr.Zone() != "" {
			return fail(fmt.Errorf("ip: invalid IP address syntax: %q", *v.IP))
		}
		info.Ip, ip = swfPtr(addr.String()), &addr
	}
	if v.Mac != nil {
		m, err := mustMAC(*v.Mac)
		if err != nil {
			return fail(fmt.Errorf("mac: %w", err))
		}
		info.Mac = swfPtr(m.String())
	}
	return info, ip, nil
}

// swfOptString is an `Option<String>` text column as a proto optional.
func swfOptString(v any) *string {
	text, ok := columnText(v)
	if !ok {
		return nil
	}
	return &text
}

// --- switch model ---------------------------------------------------------------

// The shapes below are the serde derives of api-model switch/mod.rs.

// swfJobStateShape is DisableMtlsState and ConfigureCertificateState.
var swfJobStateShape = swfExt{swfUnit("Start"), swfStructVariant("WaitForComplete", swfReq("job_id", swfStr{}))}

// swfSwitchMaintenanceOperationShape is SwitchMaintenanceOperation (:74).
var swfSwitchMaintenanceOperationShape = swfTagged{tag: "operation", variants: []swfVariant{
	swfUnit("poweron"),
	swfStructVariant("poweroff", swfDefault("graceful", swfBool{}, "false")),
	swfStructVariant("reset", swfField{name: "graceful", shape: swfBool{}, def: "false", skipFalse: true}),
	swfUnit("reconfigurecertificate"),
}}

// swfSwitchMaintenanceRequestShape is SwitchMaintenanceRequest (:92).
var swfSwitchMaintenanceRequestShape = swfStruct{
	swfSkipNone("action_id", swfUUID{}),
	swfReq("requested_at", swfTime{}),
	swfReq("initiator", swfStr{}),
	swfReq("operation", swfSwitchMaintenanceOperationShape),
}

// swfSwitchStateShape is SwitchControllerState (:470).
var swfSwitchStateShape = swfTagged{tag: "state", variants: []swfVariant{
	swfUnit("created"),
	swfStructVariant("initializing", swfReq("initializing_state", swfExt{swfUnit("WaitForOsMachineInterface")})),
	swfStructVariant("configuring", swfReq("config_state", swfExt{
		swfStructVariant("DisableMtls", swfReq("disable_mtls", swfJobStateShape)),
		swfStructVariant("ConfigureCertificate", swfReq("configure_certificate", swfJobStateShape)),
		swfUnit("RotateOsPassword"),
	})),
	swfUnit("fetchinfo"),
	swfStructVariant("validating", swfReq("validating_state", swfExt{swfUnit("ValidationComplete")})),
	swfStructVariant("bomvalidating", swfReq("bom_validating_state", swfExt{swfUnit("BomValidationComplete")})),
	swfUnit("ready"),
	swfStructVariant("decommissioning", swfReq("decommissioning_state", swfTagged{tag: "state", variants: []swfVariant{
		swfUnit("suppressingsiteexplorer"),
		swfUnit("factoryresetnvos"),
		swfStructVariant("nvosfactoryresetoutcomeunknown", swfReq("error", swfStr{})),
		swfStructVariant("waitingfornvosfactoryreset", swfReq("job_id", swfStr{})),
		swfUnit("suppressingnvosdhcp"),
		swfUnit("rebootingswitch"),
		swfUnit("waitingfornvosdhcpacknowledgement"),
		swfUnit("suppressingbmcdhcp"),
		swfUnit("factoryresetbmc"),
		swfUnit("waitingforbmcdhcpacknowledgement"),
		swfUnit("deletingmanagedcredentials"),
		swfUnit("decommissioned"),
	}})),
	swfStructVariant("rotatingbmc", swfDefault("retry_count", swfU32, "0")),
	swfStructVariant("maintenance",
		swfReq("operation", swfSwitchMaintenanceOperationShape),
		swfSkipNone("request", swfSwitchMaintenanceRequestShape),
		swfSkipNone("configure_certificate", swfJobStateShape),
	),
	swfStructVariant("reprovisioning", swfReq("reprovisioning_state", swfExt{
		swfUnit("WaitingForRackFirmwareUpgrade"), swfUnit("WaitingForNVOSUpgrade"), swfUnit("WaitingForNMXCConfigure"),
	})),
	swfStructVariant("error", swfReq("cause", swfStr{})),
	swfUnit("deleting"),
}}

// swfSwitchConfigShape is SwitchConfig (:53), swfSwitchStatusShape is
// SwitchStatus (:65) and swfFabricManagerStatusShape is FabricManagerStatus
// (:154).
var (
	swfSwitchConfigShape = swfStruct{
		swfReq("name", swfStr{}),
		swfReq("enable_nmxc", swfBool{}),
		swfOptField("fabric_manager_config", swfStruct{swfReq("config_map", swfStrMap{})}),
	}
	swfSwitchStatusShape = swfStruct{
		swfReq("switch_name", swfStr{}),
		swfReq("power_state", swfStr{}),
		swfReq("health_status", swfStr{}),
	}
	swfFabricManagerStatusShape = swfStruct{
		swfReq("fabric_manager_state", swfExt{swfUnit("ok"), swfUnit("not_ok"), swfUnit("unknown")}),
		swfOptField("addition_info", swfStr{}),
		swfOptField("reason", swfStr{}),
		swfOptField("error_message", swfStr{}),
	}
)

// swfSwitchStateSLA is model::switch::state_sla (:547) with the durations of
// switch/slas.rs. state is the serde text of the controller state.
func swfSwitchStateSLA(state []byte, version configversion.ConfigVersion, now time.Time) statecontroller.StateSLA {
	const fiveMinutes, fifteenMinutes = 5 * time.Minute, 15 * time.Minute
	// `.to_std().unwrap_or(24h)`: a version from the future has no std Duration.
	timeInState := now.Sub(version.Timestamp())
	if timeInState < 0 {
		timeInState = 24 * time.Hour
	}
	var s struct {
		State           string `json:"state"`
		Decommissioning struct {
			State string `json:"state"`
		} `json:"decommissioning_state"`
	}
	_ = json.Unmarshal(state, &s)
	switch s.State {
	case "ready", "error":
		return statecontroller.NoSLA()
	case "rotatingbmc":
		return statecontroller.WithSLA(fifteenMinutes, timeInState)
	case "decommissioning":
		switch s.Decommissioning.State {
		case "decommissioned":
			return statecontroller.NoSLA()
		case "waitingfornvosfactoryreset", "waitingfornvosdhcpacknowledgement", "waitingforbmcdhcpacknowledgement":
			return statecontroller.WithSLA(fifteenMinutes, timeInState)
		}
	}
	// created, initializing, configuring, fetchinfo, validating,
	// bomvalidating, maintenance, reprovisioning, deleting and the other
	// decommissioning steps: 300 seconds.
	return statecontroller.WithSLA(fiveMinutes, timeInState)
}

// swfSwitchFromRow is `FromRow for Switch` followed by `TryFrom<Switch> for
// rpc::Switch`. bmcIP is `switch.bmc_info.ip`.
//
// Of the columns FromRow decodes, switch_maintenance_requested,
// switch_reprovisioning_requested, firmware_upgrade_status and
// nvos_update_status do not reach rpc::Switch; they are fetched and not
// decoded here, so a row whose value in one of them does not fit Core's model
// is returned where Core fails the query.
func swfSwitchFromRow(row map[string]any, now time.Time) (sw *pb.Switch, bmcIP *netip.Addr, err error) {
	id, err := swfTextColumn(row, "id")
	if err != nil {
		return nil, nil, err
	}
	if _, err := explorermodel.ParseSwitchID(id); err != nil {
		return nil, nil, swfColumnErr("id", err)
	}
	state, err := swfReshapeColumn(row, "controller_state", swfSwitchStateShape)
	if err != nil {
		return nil, nil, err
	}
	stateVersion, err := swfVersionColumn(row, "controller_state_version")
	if err != nil {
		return nil, nil, err
	}
	configJSON, err := swfReshapeColumn(row, "config", swfSwitchConfigShape)
	if err != nil {
		return nil, nil, err
	}
	var config struct {
		Name                string `json:"name"`
		EnableNmxc          bool   `json:"enable_nmxc"`
		FabricManagerConfig *struct {
			ConfigMap map[string]string `json:"config_map"`
		} `json:"fabric_manager_config"`
	}
	if err := json.Unmarshal(configJSON, &config); err != nil {
		return nil, nil, swfColumnErr("config", err)
	}
	stateReason, err := swfOutcomeColumn(row, false)
	if err != nil {
		return nil, nil, err
	}
	health, err := swfHealthColumn(row)
	if err != nil {
		return nil, nil, err
	}
	metadata, err := swfMetadataColumns(row)
	if err != nil {
		return nil, nil, err
	}
	bmcInfo, bmcIP, err := swfBmcInfoColumn(row)
	if err != nil {
		return nil, nil, err
	}
	deleted, err := swfTimeColumn(row, "deleted")
	if err != nil {
		return nil, nil, err
	}
	version, err := swfVersionColumn(row, "version")
	if err != nil {
		return nil, nil, err
	}
	isPrimary, ok := row["is_primary"].(bool)
	if !ok {
		return nil, nil, swfColumnErr("is_primary", fmt.Errorf("expected a boolean, got %T", row["is_primary"]))
	}
	slotNumber, err := swfInt32Column(row, "slot_number")
	if err != nil {
		return nil, nil, err
	}
	trayIndex, err := swfInt32Column(row, "tray_index")
	if err != nil {
		return nil, nil, err
	}

	sla := swfSwitchStateSLA(state, stateVersion, now)
	lifecycle := &pb.LifecycleStatus{
		State:       string(state),
		Version:     stateVersion.VersionString(),
		StateReason: stateReason,
		Sla:         swfStateSLA(sla),
	}
	status := &pb.SwitchStatus{
		StateReason:     stateReason,
		StateSla:        swfStateSLA(sla),
		ControllerState: swfPtr(lifecycle.State),
		Health:          healthReportToProto(swfAggregateHealth(health, "switch-aggregate-health", now, nil)),
		HealthSources:   swfHealthSourceOrigins(health),
		Lifecycle:       lifecycle,
	}
	// `Option<Json<Option<SwitchStatus>>>`: SQL NULL and JSON null are None.
	if raw, ok := swfJSONColumn(row, "status"); ok && !swfIsNull(raw) {
		shaped, err := swfSwitchStatusShape.reshape(raw)
		if err != nil {
			return nil, nil, swfColumnErr("status", err)
		}
		var s struct {
			SwitchName   string `json:"switch_name"`
			PowerState   string `json:"power_state"`
			HealthStatus string `json:"health_status"`
		}
		if err := json.Unmarshal(shaped, &s); err != nil {
			return nil, nil, swfColumnErr("status", err)
		}
		status.SwitchName, status.PowerState, status.HealthStatus = &s.SwitchName, &s.PowerState, &s.HealthStatus
	}
	if raw, ok := swfJSONColumn(row, "fabric_manager_status"); ok {
		shaped, err := swfFabricManagerStatusShape.reshape(raw)
		if err != nil {
			return nil, nil, swfColumnErr("fabric_manager_status", err)
		}
		var f struct {
			State        string  `json:"fabric_manager_state"`
			AdditionInfo *string `json:"addition_info"`
			Reason       *string `json:"reason"`
			ErrorMessage *string `json:"error_message"`
		}
		if err := json.Unmarshal(shaped, &f); err != nil {
			return nil, nil, swfColumnErr("fabric_manager_status", err)
		}
		// FabricManagerStatus::display_status (:169).
		display := "not_running"
		if f.State == "ok" && f.AdditionInfo != nil && *f.AdditionInfo == "CONTROL_PLANE_STATE_CONFIGURED" {
			display = "running"
		}
		status.FabricManagerStatus = &display
		// to_rpc_fabric_manager_state (rpc model/switch.rs:68).
		details := &pb.FabricManagerStatus{AdditionInfo: f.AdditionInfo, Reason: f.Reason, ErrorMessage: f.ErrorMessage}
		switch f.State {
		case "ok":
			details.FabricManagerState = pb.FabricManagerState_FABRIC_MANAGER_STATE_OK
		case "not_ok":
			details.FabricManagerState = pb.FabricManagerState_FABRIC_MANAGER_STATE_NOT_OK
		default:
			details.FabricManagerState = pb.FabricManagerState_FABRIC_MANAGER_STATE_UNKNOWN
		}
		status.FabricManagerStatusDetails = details
	}

	configMap := map[string]string{}
	if config.FabricManagerConfig != nil && config.FabricManagerConfig.ConfigMap != nil {
		configMap = config.FabricManagerConfig.ConfigMap
	}
	sw = &pb.Switch{
		Id: &pb.SwitchId{Id: id},
		Config: &pb.SwitchConfig{
			Name:                config.Name,
			EnableNmxc:          config.EnableNmxc,
			FabricManagerConfig: &pb.FabricManagerConfig{ConfigMap: configMap},
		},
		Status:          status,
		ControllerState: lifecycle.State,
		BmcInfo:         bmcInfo,
		StateVersion:    stateVersion.String(),
		Metadata:        metadata,
		Version:         version.VersionString(),
		PlacementInRack: &pb.PlacementInRack{SlotNumber: slotNumber, TrayIndex: trayIndex},
		IsPrimary:       isPrimary,
	}
	if deleted != nil {
		sw.Deleted = timestamppb.New(*deleted)
	}
	if text, ok := columnText(row["nvlink_domain_uuid"]); ok {
		sw.NvlinkDomainUuid = &pb.NVLinkDomainId{Value: text}
	}
	if text, ok := columnText(row["rack_id"]); ok {
		sw.RackId = &pb.RackId{Id: text}
	}
	return sw, bmcIP, nil
}

// --- NVOS ports -------------------------------------------------------------------

// swfNvosEndpointsSQL is the query of db::switch::find_switch_nvos_endpoints_by_ids
// (api-db switch.rs:985).
const swfNvosEndpointsSQL = `
        SELECT DISTINCT ON (
            s.id,
            nvos_esi.mac_address,
            family(nvos_mia.address)
        )
            s.id                 AS switch_id,
            nvos_esi.mac_address AS nvos_mac,
            nvos_mia.address     AS nvos_ip,
            nvos_esi.is_primary  AS is_primary
        FROM switches s
        JOIN expected_switches es
            ON es.bmc_mac_address = s.bmc_mac_address
        JOIN expected_switch_nvos_interfaces nvos_esi
            ON nvos_esi.bmc_mac_address = es.bmc_mac_address
        JOIN machine_interfaces nvos_mi
            ON nvos_mi.mac_address = nvos_esi.mac_address
        LEFT JOIN machine_interface_addresses nvos_mia
            ON nvos_mia.interface_id = nvos_mi.id
        WHERE s.id = ANY($1)
        ORDER BY
            s.id,
            nvos_esi.mac_address NULLS LAST,
            family(nvos_mia.address) NULLS LAST,
            nvos_mi.segment_id,
            nvos_mia.address NULLS LAST
    `

// swfLoadNvosInfo is load_switch_nvos_info (handlers/switch.rs:76): one port
// entry per NVOS MAC, its addresses IPv4 first.
func swfLoadNvosInfo(ctx context.Context, q querier, switchIDs []string) (map[string][]*pb.SwitchNvosPortInfo, error) {
	rows, err := queryNamedRows(ctx, q, swfNvosEndpointsSQL, switchIDs)
	if err != nil {
		return nil, err
	}
	bySwitch := map[string][]*pb.SwitchNvosPortInfo{}
	for _, row := range rows {
		switchID, err := swfTextColumn(row, "switch_id")
		if err != nil {
			return nil, err
		}
		macText, err := swfTextColumn(row, "nvos_mac")
		if err != nil {
			return nil, err
		}
		m, err := mustMAC(macText)
		if err != nil {
			return nil, swfColumnErr("nvos_mac", err)
		}
		isPrimary, ok := row["is_primary"].(bool)
		if !ok {
			return nil, swfColumnErr("is_primary", fmt.Errorf("expected a boolean, got %T", row["is_primary"]))
		}
		var address *pb.IpAddress
		if text, ok := columnText(row["nvos_ip"]); ok {
			ip, err := dbIP(text)
			if err != nil {
				return nil, swfColumnErr("nvos_ip", err)
			}
			// switch_nvos_address (:59)
			address = &pb.IpAddress{AddressFamily: pb.AddressFamily_ADDRESS_FAMILY_V4, Address: ip.String()}
			if !ip.Is4() {
				address.AddressFamily = pb.AddressFamily_ADDRESS_FAMILY_V6
			}
		}
		mac := m.String()
		ports := bySwitch[switchID]
		if n := len(ports); n == 0 || ports[n-1].GetMac() != mac {
			ports = append(ports, &pb.SwitchNvosPortInfo{Mac: &mac, IsPrimary: isPrimary})
			bySwitch[switchID] = ports
		}
		if address != nil {
			last := ports[len(ports)-1]
			last.Addresses = append(last.Addresses, address)
		}
	}
	for _, ports := range bySwitch {
		for _, port := range ports {
			sort.SliceStable(port.Addresses, func(a, b int) bool {
				return port.Addresses[a].AddressFamily < port.Addresses[b].AddressFamily
			})
		}
	}
	return bySwitch, nil
}

// swfLegacyNvosInfo is legacy_switch_nvos_info (handlers/switch.rs:113): the
// primary port with its IPv4 address, or its first address.
func swfLegacyNvosInfo(ports []*pb.SwitchNvosPortInfo) *pb.SwitchNvosInfo {
	for _, port := range ports {
		if !port.IsPrimary {
			continue
		}
		out := &pb.SwitchNvosInfo{Mac: port.Mac, Port: port.ServicePort}
		for _, a := range port.Addresses {
			if a.AddressFamily == pb.AddressFamily_ADDRESS_FAMILY_V4 {
				out.Ip = swfPtr(a.Address)
				return out
			}
		}
		if len(port.Addresses) > 0 {
			out.Ip = swfPtr(port.Addresses[0].Address)
		}
		return out
	}
	return nil
}

// swfPopulateInventory is populate_switch_inventory (handlers/switch.rs:141).
// It replaces the stored status power_state: a switch without a cached
// exploration report has none.
func swfPopulateInventory(status *pb.SwitchStatus, report *explorermodel.EndpointExplorationReport) {
	status.SerialNumber, status.PowerState = nil, nil
	if report == nil {
		return
	}
	if chassis := report.SwitchChassis(); chassis != nil {
		if serial, ok := chassis.InventorySerialNumber(); ok {
			status.SerialNumber = &serial
		}
	}
	if len(report.Systems) > 0 {
		// `rpc::site_explorer::PowerState::from(..).as_str_name().to_lowercase()`
		status.PowerState = swfPtr(strings.ToLower(report.Systems[0].PowerState.String()))
	}
}

// FindSwitchesByIds is handlers::switch::find_by_ids (switch.rs:316).
//
// Core rejects an unparsable switch id while it decodes the request; here it
// is InvalidArgument with the parse error, as for machine ids.
func (s *Server) FindSwitchesByIds(ctx context.Context, req *pb.SwitchesByIdsRequest) (*pb.SwitchList, error) {
	switchIDs := make([]string, 0, len(req.GetSwitchIds()))
	for _, id := range req.GetSwitchIds() {
		parsed, err := explorermodel.ParseSwitchID(id.GetId())
		if err != nil {
			return nil, invalidArg("%s", err)
		}
		switchIDs = append(switchIDs, parsed.String())
	}
	if err := s.checkFindByIDs(len(switchIDs)); err != nil {
		return nil, err
	}

	// db_switch::find_by(ObjectColumnFilter::List(IdColumn, &switch_ids))
	rows, err := queryNamedRows(ctx, s.db, switchesWithBmcInfoSQL+" WHERE id=ANY($1)", switchIDs)
	if err != nil {
		return nil, dbErr(err)
	}
	now := time.Now().UTC()
	type converted struct {
		sw    *pb.Switch
		bmcIP *netip.Addr
	}
	// FromRow runs while the query is fetched, so a row that does not decode
	// is a database error.
	switches := make([]converted, 0, len(rows))
	for _, row := range rows {
		sw, bmcIP, err := swfSwitchFromRow(row, now)
		if err != nil {
			return nil, dbErr(err)
		}
		switches = append(switches, converted{sw, bmcIP})
	}

	nvosBySwitch, err := swfLoadNvosInfo(ctx, s.db, switchIDs)
	if err != nil {
		return nil, internalf("Failed to get switch NVOS endpoint info: %v", dbErr(err))
	}

	// load_switch_inventory (switch.rs:161)
	inventory := map[netip.Addr]*explorermodel.EndpointExplorationReport{}
	var addresses []netip.Addr
	for _, c := range switches {
		if c.bmcIP != nil {
			addresses = append(addresses, *c.bmcIP)
		}
	}
	if len(addresses) > 0 {
		endpoints, err := exploredb.FindByIPs(ctx, s.db, addresses)
		if err != nil {
			slog.Warn("Failed to load cached switch inventory", "error", err)
		}
		for i := range endpoints {
			inventory[endpoints[i].Address] = &endpoints[i].Report
		}
	}

	out := &pb.SwitchList{}
	for _, c := range switches {
		var report *explorermodel.EndpointExplorationReport
		if c.bmcIP != nil {
			report = inventory[*c.bmcIP]
		}
		swfPopulateInventory(c.sw.Status, report)
		// populate_switch_nvos_info (switch.rs:131)
		ports := nvosBySwitch[c.sw.Id.Id]
		c.sw.NvosInfo = swfLegacyNvosInfo(ports)
		c.sw.Status.NvosPorts = ports
		out.Switches = append(out.Switches, c.sw)
	}
	return out, nil
}
