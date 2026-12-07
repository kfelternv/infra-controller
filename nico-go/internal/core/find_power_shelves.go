package core

import (
	"context"
	"encoding/json"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindPowerShelvesByIds: crates/api-core/src/handlers/power_shelf.rs:find_by_ids,
// with db::power_shelf::find_by (crates/api-db/src/power_shelf.rs:299), the
// row decoding of `FromRow for PowerShelf`
// (crates/api-model/src/power_shelf/mod.rs:135) and `TryFrom<PowerShelf> for
// rpc::PowerShelf` (crates/rpc/src/model/power_shelf.rs:65).

// psfMaintenanceOperationShape is PowerShelfMaintenanceOperation
// (api-model power_shelf/mod.rs:217).
var psfMaintenanceOperationShape = swfTagged{tag: "operation", variants: []swfVariant{
	swfUnit("poweron"),
	swfStructVariant("poweroff", swfDefault("graceful", swfBool{}, "false")),
}}

// psfStateShape is PowerShelfControllerState (:273) with
// PowerShelfMaintenanceRequest (:228), ReProvisioningState (:264) and
// PowerShelfDecommissioningState (:317).
var psfStateShape = swfTagged{tag: "state", variants: []swfVariant{
	swfUnit("initializing"),
	swfUnit("fetchingdata"),
	swfUnit("configuring"),
	swfUnit("ready"),
	swfStructVariant("rotatingbmc", swfDefault("retry_count", swfU32, "0")),
	swfStructVariant("maintenance",
		swfReq("operation", psfMaintenanceOperationShape),
		swfSkipNone("request", swfStruct{
			swfSkipNone("action_id", swfUUID{}),
			swfReq("requested_at", swfTime{}),
			swfReq("initiator", swfStr{}),
			swfReq("operation", psfMaintenanceOperationShape),
		}),
	),
	swfStructVariant("reprovisioning", swfReq("reprovisioning_state", swfExt{swfUnit("WaitingForRackFirmwareUpgrade")})),
	swfStructVariant("decommissioning", swfReq("decommissioning_state", swfTagged{tag: "state", variants: []swfVariant{
		swfUnit("suppressingsiteexplorer"),
		swfUnit("suppressingbmcdhcp"),
		swfUnit("factoryresetbmc"),
		swfUnit("waitingforbmcdhcpacknowledgement"),
		swfUnit("deletingmanagedcredentials"),
		swfUnit("decommissioned"),
	}})),
	swfStructVariant("error", swfReq("cause", swfStr{})),
	swfUnit("deleting"),
}}

// psfConfigShape is PowerShelfConfig (:51) and psfStatusShape is
// PowerShelfStatus (:58).
var (
	psfConfigShape = swfStruct{
		swfReq("name", swfStr{}),
		swfOptField("capacity", swfU32),
		swfOptField("voltage", swfU32),
	}
	psfStatusShape = swfStruct{
		swfReq("shelf_name", swfStr{}),
		swfReq("power_state", swfStr{}),
		swfReq("health_status", swfStr{}),
	}
)

// psfFromRow is `FromRow for PowerShelf` followed by `TryFrom<PowerShelf> for
// rpc::PowerShelf`.
//
// Of the columns FromRow decodes, power_shelf_maintenance_requested,
// power_shelf_reprovisioning_requested and firmware_upgrade_status do not
// reach rpc::PowerShelf; they are fetched and not decoded here, so a row
// whose value in one of them does not fit Core's model is returned where
// Core fails the query.
func psfFromRow(row map[string]any, now time.Time) (*pb.PowerShelf, error) {
	id, err := swfTextColumn(row, "id")
	if err != nil {
		return nil, err
	}
	if _, err := explorermodel.ParsePowerShelfID(id); err != nil {
		return nil, swfColumnErr("id", err)
	}
	state, err := swfReshapeColumn(row, "controller_state", psfStateShape)
	if err != nil {
		return nil, err
	}
	stateVersion, err := swfVersionColumn(row, "controller_state_version")
	if err != nil {
		return nil, err
	}
	configJSON, err := swfReshapeColumn(row, "config", psfConfigShape)
	if err != nil {
		return nil, err
	}
	var config struct {
		Name     string  `json:"name"`
		Capacity *uint32 `json:"capacity"`
		Voltage  *uint32 `json:"voltage"`
	}
	if err := json.Unmarshal(configJSON, &config); err != nil {
		return nil, swfColumnErr("config", err)
	}
	stateReason, err := swfOutcomeColumn(row, false)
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
	bmcInfo, _, err := swfBmcInfoColumn(row)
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

	// `sla: None, // TODO: Calculate SLA properly`
	lifecycle := &pb.LifecycleStatus{
		State:       string(state),
		Version:     stateVersion.VersionString(),
		StateReason: stateReason,
		Sla:         &pb.StateSla{},
	}
	// The status carries no state_reason (`None, // TODO: implement
	// state_reason`); the lifecycle does.
	status := &pb.PowerShelfStatus{
		StateSla:        &pb.StateSla{},
		ControllerState: swfPtr(lifecycle.State),
		Health:          healthReportToProto(swfAggregateHealth(health, "power-shelf-aggregate-health", now, nil)),
		HealthSources:   swfHealthSourceOrigins(health),
		Lifecycle:       lifecycle,
	}
	// `Option<Json<Option<PowerShelfStatus>>>`: SQL NULL and JSON null are None.
	if raw, ok := swfJSONColumn(row, "status"); ok && !swfIsNull(raw) {
		shaped, err := psfStatusShape.reshape(raw)
		if err != nil {
			return nil, swfColumnErr("status", err)
		}
		var s struct {
			ShelfName    string `json:"shelf_name"`
			PowerState   string `json:"power_state"`
			HealthStatus string `json:"health_status"`
		}
		if err := json.Unmarshal(shaped, &s); err != nil {
			return nil, swfColumnErr("status", err)
		}
		status.ShelfName, status.PowerState, status.HealthStatus = &s.ShelfName, &s.PowerState, &s.HealthStatus
	}

	out := &pb.PowerShelf{
		Id:              &pb.PowerShelfId{Id: id},
		Config:          &pb.PowerShelfConfig{Name: config.Name},
		Status:          status,
		ControllerState: lifecycle.State,
		Metadata:        metadata,
		Version:         version.VersionString(),
		BmcInfo:         bmcInfo,
		StateVersion:    stateVersion.String(),
	}
	// `capacity.map(|c| c as i32)`: a wrapping cast.
	if config.Capacity != nil {
		out.Config.Capacity = swfPtr(int32(*config.Capacity))
	}
	if config.Voltage != nil {
		out.Config.Voltage = swfPtr(int32(*config.Voltage))
	}
	if deleted != nil {
		out.Deleted = timestamppb.New(*deleted)
	}
	if text, ok := columnText(row["rack_id"]); ok {
		out.RackId = &pb.RackId{Id: text}
	}
	if text, ok := columnText(row["nvlink_domain_uuid"]); ok {
		out.NvlinkDomainUuid = &pb.NVLinkDomainId{Value: text}
	}
	return out, nil
}

// FindPowerShelvesByIds is handlers::power_shelf::find_by_ids
// (power_shelf.rs:164).
//
// Core rejects an unparsable power shelf id while it decodes the request;
// here it is InvalidArgument with the parse error, as for machine ids.
func (s *Server) FindPowerShelvesByIds(ctx context.Context, req *pb.PowerShelvesByIdsRequest) (*pb.PowerShelfList, error) {
	ids := make([]string, 0, len(req.GetPowerShelfIds()))
	for _, id := range req.GetPowerShelfIds() {
		parsed, err := explorermodel.ParsePowerShelfID(id.GetId())
		if err != nil {
			return nil, invalidArg("%s", err)
		}
		ids = append(ids, parsed.String())
	}
	if err := s.checkFindByIDs(len(ids)); err != nil {
		return nil, err
	}

	// db_power_shelf::find_by(ObjectColumnFilter::List(IdColumn, &power_shelf_ids))
	rows, err := queryNamedRows(ctx, s.db, powerShelvesWithBmcInfoSQL+" WHERE id=ANY($1)", ids)
	if err != nil {
		return nil, dbErr(err)
	}
	now := time.Now().UTC()
	out := &pb.PowerShelfList{}
	for _, row := range rows {
		shelf, err := psfFromRow(row, now)
		if err != nil {
			return nil, dbErr(err)
		}
		out.PowerShelves = append(out.PowerShelves, shelf)
	}
	return out, nil
}
