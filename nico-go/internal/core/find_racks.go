package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindRackIds and FindRacksByIds: crates/api-core/src/handlers/rack.rs
// find_ids and find_by_ids, with db::rack::find_ids and find_by
// (crates/api-db/src/rack.rs), the row decoding of `FromRow for Rack`
// (crates/api-model/src/rack.rs:438) and `From<Rack> for rpc::forge::Rack`
// (crates/rpc/src/model/rack.rs:24).

// rkfFindBySQL is the select of db::rack::find_by (api-db rack.rs:50).
const rkfFindBySQL = `SELECT id, rack_profile_id, rack_group_id, config, controller_state,
                controller_state_version, controller_state_outcome, health_reports,
                firmware_upgrade_job, nvos_update_job, created, updated, deleted,
                name, description, labels, version FROM racks`

// FindRackIds is handlers::rack::find_ids (rack.rs:113) with
// db::rack::find_ids (api-db rack.rs:80).
func (s *Server) FindRackIds(ctx context.Context, req *pb.RackSearchFilter) (*pb.RackIdList, error) {
	qb := &findQuery{}
	qb.push("SELECT id FROM racks WHERE TRUE ")
	// `filter.label.map(LabelFilter::from)`
	if label := req.GetLabel(); label != nil {
		switch {
		case label.Key == "" && label.Value != nil:
			qb.push(` AND EXISTS (
                        SELECT 1
                        FROM jsonb_each_text(labels) AS kv
                        WHERE kv.value = `).pushBind(*label.Value).push(")")
		case label.Key == "":
			// DatabaseError::InvalidArgument
			return nil, invalidArg("finding racks based on label needs either key or a value.")
		case label.Value == nil:
			qb.push(" AND labels ->> ").pushBind(label.Key).push(" IS NOT NULL")
		default:
			qb.push(" AND labels ->> ").pushBind(label.Key).push(" = ").pushBind(*label.Value)
		}
	}
	// model::DeletedFilter::from(i32): 1 is Only, 2 is Include, else Exclude.
	switch int32(req.GetDeleted()) {
	case 1:
		qb.push(" AND deleted IS NOT NULL")
	case 2:
	default:
		qb.push(" AND deleted IS NULL")
	}

	ids, err := scanStrings(s.db.QueryContext(ctx, qb.sql.String(), qb.args...))
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.RackIdList{}
	for _, id := range ids {
		out.RackIds = append(out.RackIds, &pb.RackId{Id: id})
	}
	return out, nil
}

// --- rack model -------------------------------------------------------------------

// The shapes below are the serde derives of api-model rack.rs.

// rkfStartWaitShape is FirmwareUpgradeState (:737) and NvosUpdateState (:752).
var rkfStartWaitShape = swfExt{swfUnit("Start"), swfUnit("WaitForComplete")}

// rkfValidationShape is RackValidationState (:795).
var rkfValidationShape = swfExt{
	swfUnit("Pending"),
	swfStructVariant("InProgress", swfReq("run_id", swfStr{})),
	swfStructVariant("Partial", swfReq("run_id", swfStr{})),
	swfStructVariant("FailedPartial", swfReq("run_id", swfStr{})),
	swfStructVariant("Validated", swfReq("run_id", swfStr{})),
	swfStructVariant("Failed", swfReq("run_id", swfStr{})),
}

// rkfMaintenanceShape is RackMaintenanceState (:615) with
// ConfigureNmxClusterState (:674) and RackPowerState (:767).
// restart_machine_ids is a list of HostMachineId; the ids are copied as the
// strings they are stored as and not parsed.
var rkfMaintenanceShape = swfExt{
	swfStructVariant("FirmwareUpgrade", swfReq("rack_firmware_upgrade", rkfStartWaitShape)),
	swfStructVariant("NVOSUpdate", swfReq("nvos_update", rkfStartWaitShape)),
	swfStructVariant("ConfigureNmxCluster", swfReq("configure_nmx_cluster", swfExt{
		swfUnit("Start"),
		swfStructVariant("WaitForSwitchCertificateJob", swfReq("job_id", swfStr{})),
		swfStructVariant("WaitForScaleUpFabricManagerJob", swfReq("job_id", swfStr{})),
		swfStructVariant("WaitForPrimarySwitchCertificateJob", swfReq("job_id", swfStr{})),
		swfStructVariant("ConfigureCertificates"),
		swfUnit("DisableScaleUpFabricState"),
		swfUnit("ConfigureScaleUpFabricManager"),
		swfUnit("WaitForFabricStatus"),
	})),
	swfStructVariant("PowerSequence",
		swfReq("rack_power", swfExt{swfUnit("PoweringOn"), swfUnit("PoweringOff"), swfUnit("PowerReset")}),
		swfSkipNone("restart_machine_ids", swfVec{swfStr{}}),
	),
	swfUnit("Completed"),
}

// rkfStateShape is RackState (:546) with
// component_manager::SwitchCertificateFailure (component_manager.rs:55) and
// RackErrorRecoveryPolicy (:502).
var rkfStateShape = swfTagged{tag: "state", variants: []swfVariant{
	swfUnit("created", "expected", "unknown"),
	swfUnit("discovering"),
	{name: "validating", aliases: []string{"validation"}, fields: []swfField{
		{name: "validating_state", aliases: []string{"rack_validation"}, shape: rkfValidationShape},
	}},
	swfUnit("ready"),
	swfStructVariant("maintenance",
		swfField{name: "maintenance_state", aliases: []string{"rack_maintenance"}, shape: rkfMaintenanceShape},
	),
	swfStructVariant("error",
		swfReq("cause", swfStr{}),
		swfSkipNone("certificate_failure", swfStruct{
			swfOptField("job_id", swfStr{}),
			swfReq("node_failures", swfVec{swfStruct{
				swfReq("node_id", swfStr{}),
				swfOptField("job_id", swfStr{}),
				swfOptField("error_code", swfI32),
				swfReq("message", swfStr{}),
			}}),
		}),
		swfDefault("recovery_policy", swfExt{swfUnit("components_ready"), swfUnit("maintenance_request_required")}, `"components_ready"`),
	),
	swfUnit("deleting"),
}}

// rkfStateDisplay is `Display for RackState` (:858) and the Display impls of
// its sub-states. state is the serde text of the rack state.
func rkfStateDisplay(state []byte) string {
	var s struct {
		State       string          `json:"state"`
		Validating  json.RawMessage `json:"validating_state"`
		Maintenance json.RawMessage `json:"maintenance_state"`
		Cause       string          `json:"cause"`
	}
	_ = json.Unmarshal(state, &s)
	switch s.State {
	case "created":
		return "Created"
	case "discovering":
		return "Discovering"
	case "validating":
		// RackValidationState's Display is the variant name without the run id.
		name, _ := swfExtVariant(s.Validating)
		return "Validating(" + name + ")"
	case "ready":
		return "Ready"
	case "maintenance":
		name, fields := swfExtVariant(s.Maintenance)
		switch name {
		case "FirmwareUpgrade":
			inner, _ := swfExtVariant(fields["rack_firmware_upgrade"])
			name += "(" + inner + ")"
		case "NVOSUpdate":
			inner, _ := swfExtVariant(fields["nvos_update"])
			name += "(" + inner + ")"
		case "ConfigureNmxCluster":
			inner, job := swfExtVariant(fields["configure_nmx_cluster"])
			if raw, ok := job["job_id"]; ok {
				var jobID string
				_ = json.Unmarshal(raw, &jobID)
				inner += "(" + jobID + ")"
			}
			name += "(" + inner + ")"
		case "PowerSequence":
			inner, _ := swfExtVariant(fields["rack_power"])
			name += "(" + inner + ")"
		}
		return "Maintenance(" + name + ")"
	case "error":
		return "Error(" + s.Cause + ")"
	case "deleting":
		return "Deleting"
	}
	return ""
}

// rkfSummarizeFirmwareMismatches is summarize_firmware_mismatches
// (api-model rack.rs:391): the rack-firmware report's per-component mismatch
// alerts become one alert on the rack.
func rkfSummarizeFirmwareMismatches(report machinemodel.HealthReport) machinemodel.HealthReport {
	const probeID = machinemodel.HealthProbeIDRackFirmwareMismatch
	var mismatches []machinemodel.HealthProbeAlert
	for _, alert := range report.Alerts {
		if alert.ID == probeID {
			mismatches = append(mismatches, alert)
		}
	}
	if len(mismatches) == 0 {
		return report.Clone()
	}
	// `sort_by(|a, b| a.target.cmp(&b.target))`: stable, None first.
	sort.SliceStable(mismatches, func(a, b int) bool {
		ta, tb := mismatches[a].Target, mismatches[b].Target
		switch {
		case ta == nil:
			return tb != nil
		case tb == nil:
			return false
		}
		return *ta < *tb
	})
	summary := machinemodel.HealthProbeAlert{ID: probeID, Classifications: []string{}}
	messages := make([]string, 0, len(mismatches))
	classes := map[string]struct{}{}
	for _, alert := range mismatches {
		if alert.InAlertSince != nil && (summary.InAlertSince == nil || alert.InAlertSince.Before(*summary.InAlertSince)) {
			since := *alert.InAlertSince
			summary.InAlertSince = &since
		}
		messages = append(messages, alert.Message)
		for _, c := range alert.Classifications {
			classes[c] = struct{}{}
		}
	}
	summary.Message = fmt.Sprintf("Firmware version mismatch in %d rack component(s):\n%s", len(mismatches), strings.Join(messages, "\n"))
	// A BTreeSet of classifications: sorted and distinct.
	summary.Classifications = append(summary.Classifications, sortedKeys(classes)...)

	out := report.Clone()
	kept := out.Alerts[:0]
	for _, alert := range out.Alerts {
		if alert.ID != probeID {
			kept = append(kept, alert)
		}
	}
	out.Alerts = append(kept, summary)
	return out
}

// rkfAggregateHealth is derive_rack_aggregate_health (api-model rack.rs:373).
func rkfAggregateHealth(sources machinemodel.HealthReportSources, now time.Time) machinemodel.HealthReport {
	return swfAggregateHealth(sources, "rack-aggregate-health", now, func(report machinemodel.HealthReport) machinemodel.HealthReport {
		if report.Source == machinemodel.HealthReportRackFirmwareSource {
			return rkfSummarizeFirmwareMismatches(report)
		}
		return report
	})
}

// rkfFromRow is `FromRow for Rack` followed by `From<Rack> for
// rpc::forge::Rack`.
//
// Of the columns FromRow decodes, rack_profile_id, firmware_upgrade_job and
// nvos_update_job do not reach rpc::Rack, and config reaches it as the empty
// RackConfig message. config is only checked to be a JSON object and the
// other three are not decoded, so a row whose value in one of them does not
// fit Core's model is returned where Core fails the query.
func rkfFromRow(row map[string]any, now time.Time) (*pb.Rack, error) {
	id, err := swfTextColumn(row, "id")
	if err != nil {
		return nil, err
	}
	config, ok := swfJSONColumn(row, "config")
	if !ok {
		return nil, swfColumnErr("config", fmt.Errorf("unexpected null"))
	}
	if _, err := swfObject(config); err != nil {
		return nil, swfColumnErr("config", err)
	}
	state, err := swfReshapeColumn(row, "controller_state", rkfStateShape)
	if err != nil {
		return nil, err
	}
	stateVersion, err := swfVersionColumn(row, "controller_state_version")
	if err != nil {
		return nil, err
	}
	stateReason, err := swfOutcomeColumn(row, true)
	if err != nil {
		return nil, err
	}
	health, err := swfHealthColumn(row)
	if err != nil {
		return nil, err
	}
	metadata, err := swfMetadataColumns(row)
	if err != nil {
		return nil, err
	}
	created, err := swfTimeColumn(row, "created")
	if err == nil && created == nil {
		err = swfColumnErr("created", fmt.Errorf("unexpected null"))
	}
	if err != nil {
		return nil, err
	}
	updated, err := swfTimeColumn(row, "updated")
	if err == nil && updated == nil {
		err = swfColumnErr("updated", fmt.Errorf("unexpected null"))
	}
	if err != nil {
		return nil, err
	}
	deleted, err := swfTimeColumn(row, "deleted")
	if err != nil {
		return nil, err
	}
	version, err := swfVersionColumn(row, "version")
	if err != nil {
		return nil, err
	}

	out := &pb.Rack{
		Id:        &pb.RackId{Id: id},
		RackState: rkfStateDisplay(state),
		Created:   timestamppb.New(*created),
		Updated:   timestamppb.New(*updated),
		Metadata:  metadata,
		Version:   version.VersionString(),
		Config:    &pb.RackConfig{},
		Status: &pb.RackStatus{
			Health:        healthReportToProto(rkfAggregateHealth(health, now)),
			HealthSources: swfHealthSourceOrigins(health),
			// `sla: None, // TODO: Calculate SLA properly`
			Lifecycle: &pb.LifecycleStatus{
				State:       string(state),
				Version:     stateVersion.VersionString(),
				StateReason: stateReason,
				Sla:         &pb.StateSla{},
			},
		},
	}
	if text, ok := columnText(row["rack_group_id"]); ok {
		out.RackGroupId = &pb.RackGroupId{Id: text}
	}
	if deleted != nil {
		out.Deleted = timestamppb.New(*deleted)
	}
	return out, nil
}

// FindRacksByIds is handlers::rack::find_by_ids (rack.rs:127).
func (s *Server) FindRacksByIds(ctx context.Context, req *pb.RacksByIdsRequest) (*pb.RackList, error) {
	ids := make([]string, 0, len(req.GetRackIds()))
	for _, id := range req.GetRackIds() {
		ids = append(ids, id.GetId())
	}
	if err := s.checkFindByIDs(len(ids)); err != nil {
		return nil, err
	}

	// db::rack::find_by(ObjectColumnFilter::List(IdColumn, &rack_ids))
	rows, err := queryNamedRows(ctx, s.db, rkfFindBySQL+" WHERE id=ANY($1)", ids)
	if err != nil {
		return nil, dbErr(err)
	}
	now := time.Now().UTC()
	out := &pb.RackList{}
	for _, row := range rows {
		rack, err := rkfFromRow(row, now)
		if err != nil {
			return nil, dbErr(err)
		}
		out.Racks = append(out.Racks, rack)
	}
	return out, nil
}
