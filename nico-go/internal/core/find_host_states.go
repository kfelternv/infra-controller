package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindHostStatesByIds: crates/api-core/src/handlers/host_state.rs, with
// crates/api-db/src/host_machine_update.rs (find_update_gates),
// crates/api-db/src/desired_firmware.rs (desired_firmware_rows),
// crates/api-model/src/host_machine_update.rs (the gate rules) and
// crates/rpc/src/model/machine/host_state.rs (the projection).

// FirmwareGlobalConfig is the part of Core's `firmware_global` config
// (crates/machine-controller/src/config/firmware_global.rs:31) the host
// state read uses. The zero value is FirmwareGlobal::default(), a config
// without a `firmware_global` table.
type FirmwareGlobalConfig struct {
	// Autoupdate is `autoupdate`.
	Autoupdate bool
	// InstanceUpdatesManualTagging is `instance_updates_manual_tagging`.
	InstanceUpdatesManualTagging bool
	// HostDisableAutoupdate is `host_disable_autoupdate`: host ids.
	HostDisableAutoupdate []string
}

// The predicates of crates/api-db/src/host_machine_update.rs:27.
const (
	hsPredHost     = "starts_with(machines.id, $2)"
	hsPredState    = "($3 OR machines.controller_state->>'state' = 'ready')"
	hsPredNoReq    = "machines.host_reprovisioning_requested IS NULL"
	hsPredVersions = "desired_firmware.versions->>'Versions' != explored_endpoints.exploration_report->>'Versions'"
	hsPredAuto     = "(machines.firmware_autoupdate = TRUE OR ($4 AND machines.firmware_autoupdate IS NULL))"
	hsPredWindow   = "(desired_firmware.explicit_update_start_needed = false OR ($1 > machines.firmware_update_time_window_start AND $1 < machines.firmware_update_time_window_end))"
	hsJoinDesired  = "explored_endpoints.exploration_report->>'Vendor' = desired_firmware.vendor AND explored_endpoints.exploration_report->>'Model' = desired_firmware.model"
)

// hsFindUpdateGatesSQL is the query of db::host_machine_update::find_update_gates
// (crates/api-db/src/host_machine_update.rs:111).
const hsFindUpdateGatesSQL = `WITH desired_firmware AS (
            SELECT * FROM jsonb_to_recordset($6)
            AS d(vendor text, model text, versions jsonb, explicit_update_start_needed boolean)
        )
        SELECT machines.id AS host_id,
            machines.firmware_update_time_window_start AS window_start,
            machines.firmware_update_time_window_end AS window_end,
            machine_interface_addresses.address AS bmc_address,
            explored_endpoints.version AS report_version,
            explored_endpoints.waiting_for_explorer_refresh,
            explored_endpoints.exploration_report->>'Vendor' AS report_vendor,
            explored_endpoints.exploration_report->>'Model' AS report_model,
            NULLIF(explored_endpoints.exploration_report->'Versions', 'null'::jsonb) AS report_versions,
            NULLIF(explored_endpoints.exploration_report->'LastExplorationError', 'null'::jsonb) AS report_error,
            NULLIF(explored_endpoints.exploration_report->'Service', 'null'::jsonb) AS report_service,
            desired_firmware.vendor IS NOT NULL AS has_target,
            ` + hsPredHost + ` AS stable_host,
            ` + hsPredVersions + ` AS versions_differ,
            COALESCE(` + hsPredNoReq + `, false) AS no_open_request,
            COALESCE(` + hsPredState + `, false) AS state_ok,
            COALESCE(` + hsPredAuto + `, false) AS autoupdate_on,
            COALESCE(` + hsPredWindow + `, false) AS window_ok
        FROM machines
        LEFT JOIN machine_interfaces
            ON machine_interfaces.machine_id = machines.id
            AND machine_interfaces.interface_type = 'Bmc'
        LEFT JOIN machine_interface_addresses
            ON machine_interface_addresses.interface_id = machine_interfaces.id
        LEFT JOIN explored_endpoints
            ON explored_endpoints.address = machine_interface_addresses.address
        LEFT JOIN desired_firmware
            ON ` + hsJoinDesired + `
        WHERE machines.id = ANY($5)`

// hsUpdateGateRow is model::host_machine_update::HostUpdateGateRow.
type hsUpdateGateRow struct {
	hostID                    string
	bmcAddress                *netip.Addr
	windowStart, windowEnd    *time.Time
	reportVersion             *configversion.ConfigVersion
	waitingForExplorerRefresh *bool
	reportVendor, reportModel *string
	reportVersions            map[string]string // nil is None
	reportError               []byte            // nil is None
	reportService             []explorermodel.Service
	hasReportService          bool
	hasTarget                 bool
	stableHost                bool
	versionsDiffer            *bool
	noOpenRequest             bool
	stateOK                   bool
	autoupdateOn              bool
	windowOK                  bool
}

// vendor is HostUpdateGateRow::vendor: the explored report's vendor, false
// without a report or when unknown.
func (r *hsUpdateGateRow) vendor() (explorermodel.BMCVendor, bool) {
	if r.reportVendor == nil {
		return explorermodel.BMCVendorUnknown, false
	}
	var v explorermodel.BMCVendor
	if err := v.UnmarshalText([]byte(*r.reportVendor)); err != nil || v == explorermodel.BMCVendorUnknown {
		return explorermodel.BMCVendorUnknown, false
	}
	return v, true
}

// UpdateBlockingReason::code (host_machine_update.rs:104).
const (
	hsNotStableHost               = "not_stable_host"
	hsNoExploredReport            = "no_explored_report"
	hsNoFirmwareTarget            = "no_firmware_target"
	hsFirmwareVersionsUnavailable = "firmware_versions_unavailable"
	hsFirmwareCurrent             = "firmware_current"
	hsRequestOpen                 = "request_open"
	hsNotReady                    = "not_ready"
	hsAutoupdateOffHost           = "autoupdate_off_host"
	hsAutoupdateOffGlobal         = "autoupdate_off_global"
	hsOutsideUpdateWindow         = "outside_update_window"
	hsDisableList                 = "disable_list"
)

// hsAutoupdateOff is autoupdate_off (host_machine_update.rs:122).
func hsAutoupdateOff(firmwareAutoupdate *bool) string {
	if firmwareAutoupdate != nil && !*firmwareAutoupdate {
		return hsAutoupdateOffHost
	}
	return hsAutoupdateOffGlobal
}

// firstClosedGate is HostUpdateGateRow::first_closed_gate: the first gate
// this row fails, in the manager's predicate order; "" when none.
func (r *hsUpdateGateRow) firstClosedGate(firmwareAutoupdate *bool) string {
	for _, gate := range []struct {
		open   bool
		reason string
	}{
		{r.stableHost, hsNotStableHost},
		{r.reportVersion != nil, hsNoExploredReport},
		{r.hasTarget, hsNoFirmwareTarget},
		{r.versionsDiffer != nil, hsFirmwareVersionsUnavailable},
		{r.versionsDiffer != nil && *r.versionsDiffer, hsFirmwareCurrent},
		{r.noOpenRequest, hsRequestOpen},
		{r.stateOK, hsNotReady},
		{r.autoupdateOn, hsAutoupdateOff(firmwareAutoupdate)},
		{r.windowOK, hsOutsideUpdateWindow},
	} {
		if !gate.open {
			return gate.reason
		}
	}
	return ""
}

func hsSameAddr(a *netip.Addr, b *netip.Addr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// hsHostUpdateEligibility is host_update_eligibility
// (host_machine_update.rs:134); "" is Ok.
func hsHostUpdateEligibility(rows []*hsUpdateGateRow, bmcIP *netip.Addr, firmwareAutoupdate *bool, onDisableList bool) string {
	for _, row := range rows {
		if row.firstClosedGate(nil) == "" { // passes_manager_query
			if onDisableList {
				return hsDisableList
			}
			return ""
		}
	}
	var row *hsUpdateGateRow
	for _, candidate := range rows {
		if bmcIP != nil && hsSameAddr(candidate.bmcAddress, bmcIP) {
			row = candidate
			break
		}
	}
	if row == nil {
		// rows.iter().min_by_key(|row| row.bmc_address): None sorts first,
		// the first of equal keys wins.
		for _, candidate := range rows {
			if row == nil {
				row = candidate
				continue
			}
			less := false
			switch {
			case candidate.bmcAddress == nil:
				less = row.bmcAddress != nil
			case row.bmcAddress != nil:
				less = candidate.bmcAddress.Compare(*row.bmcAddress) < 0
			}
			if less {
				row = candidate
			}
		}
	}
	if row != nil {
		if reason := row.firstClosedGate(firmwareAutoupdate); reason != "" {
			return reason
		}
	}
	return hsNoExploredReport
}

// hsFirmwarePolicy is firmware_policy (host_machine_update.rs:161). known
// false is None; "" is Ok.
func hsFirmwarePolicy(rows []*hsUpdateGateRow, firmwareAutoupdate *bool, onDisableList bool) (reason string, known bool) {
	if len(rows) == 0 {
		return "", false
	}
	switch {
	case !rows[0].autoupdateOn:
		return hsAutoupdateOff(firmwareAutoupdate), true
	case onDisableList:
		return hsDisableList, true
	}
	return "", true
}

// hsDesiredFirmwareRows is db::desired_firmware::desired_firmware_rows
// (crates/api-db/src/desired_firmware.rs:36) serialized as the `$6` bind:
// one row per catalog model that has a component with known firmware.
func hsDesiredFirmwareRows(models []*preingestion.Firmware) (string, error) {
	type row struct {
		Vendor   string `json:"vendor"`
		Model    string `json:"model"`
		Versions struct {
			Versions map[string]string `json:"Versions"`
		} `json:"versions"`
		ExplicitUpdateStartNeeded bool `json:"explicit_update_start_needed"`
	}
	rows := []row{}
	for _, model := range models {
		r := row{Vendor: model.Vendor.PascalCase(), Model: model.Model, ExplicitUpdateStartNeeded: model.ExplicitStartNeeded}
		r.Versions.Versions = map[string]string{}
		components := 0
		for componentType, component := range model.Components {
			if component == nil || len(component.KnownFirmware) == 0 {
				continue
			}
			components++
			// DesiredFirmwareVersions::from(Firmware): the first known
			// firmware marked default.
			for _, known := range component.KnownFirmware {
				if known.Default {
					r.Versions.Versions[string(componentType)] = known.Version
					break
				}
			}
		}
		if components == 0 {
			continue
		}
		rows = append(rows, r)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rows); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// hsFindUpdateGates is db::host_machine_update::find_update_gates.
func hsFindUpdateGates(ctx context.Context, q querier, now time.Time, globalEnabled, readyOnly bool, desired string, hostIDs []machinemodel.HostMachineID) ([]*hsUpdateGateRow, error) {
	ids := make([]string, len(hostIDs))
	for i, id := range hostIDs {
		ids[i] = id.String()
	}
	rows, err := q.QueryContext(ctx, hsFindUpdateGatesSQL, now, machinemodel.MachineTypeHost.IDPrefix(), !readyOnly, globalEnabled, ids, desired)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*hsUpdateGateRow
	for rows.Next() {
		var (
			r                                          hsUpdateGateRow
			windowStart, windowEnd                     sql.NullTime
			bmcAddress, reportVersion                  sql.NullString
			waiting, versionsDiffer                    sql.NullBool
			reportVendor, reportModel                  sql.NullString
			reportVersions, reportError, reportService []byte
		)
		if err := rows.Scan(&r.hostID, &windowStart, &windowEnd, &bmcAddress, &reportVersion, &waiting,
			&reportVendor, &reportModel, &reportVersions, &reportError, &reportService,
			&r.hasTarget, &r.stableHost, &versionsDiffer, &r.noOpenRequest, &r.stateOK, &r.autoupdateOn, &r.windowOK); err != nil {
			return nil, err
		}
		if windowStart.Valid {
			r.windowStart = &windowStart.Time
		}
		if windowEnd.Valid {
			r.windowEnd = &windowEnd.Time
		}
		if bmcAddress.Valid {
			ip, err := dbIP(bmcAddress.String)
			if err != nil {
				return nil, err
			}
			r.bmcAddress = &ip
		}
		if reportVersion.Valid {
			v, err := configversion.Parse(reportVersion.String)
			if err != nil {
				return nil, fmt.Errorf("report_version: %w", err)
			}
			r.reportVersion = &v
		}
		if waiting.Valid {
			r.waitingForExplorerRefresh = &waiting.Bool
		}
		if versionsDiffer.Valid {
			r.versionsDiffer = &versionsDiffer.Bool
		}
		r.reportVendor, r.reportModel = strPtr(reportVendor), strPtr(reportModel)
		if reportVersions != nil {
			r.reportVersions = map[string]string{}
			if err := json.Unmarshal(reportVersions, &r.reportVersions); err != nil {
				return nil, fmt.Errorf("report_versions: %w", err)
			}
		}
		if reportError != nil {
			r.reportError = append([]byte(nil), reportError...)
		}
		if reportService != nil {
			r.hasReportService = true
			if err := json.Unmarshal(reportService, &r.reportService); err != nil {
				return nil, fmt.Errorf("report_service: %w", err)
			}
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// hsInstalledEntry is model::firmware::InstalledFirmwareEntry.
type hsInstalledEntry struct {
	serviceID, inventoryID string
	version                *string
}

type hsComponentInventory struct {
	component explorermodel.FirmwareComponentType
	entries   []hsInstalledEntry
}

// hsSlug is FirmwareComponentType::slug: every drive model shares "drive".
func hsSlug(c explorermodel.FirmwareComponentType) string {
	if strings.HasPrefix(string(c), "drive-") {
		return "drive"
	}
	return string(c)
}

// hsInstalledInventory is Firmware::installed_inventory
// (crates/api-model/src/firmware.rs:140): every installed inventory entry
// matching each configured component. ok false is None: a configured
// component is unknown.
func hsInstalledInventory(firmware *preingestion.Firmware, services []explorermodel.Service) (groups []hsComponentInventory, ok bool) {
	groups = []hsComponentInventory{}
	for component := range firmware.Components {
		if component == explorermodel.FirmwareUnknown {
			return nil, false
		}
		entries := []hsInstalledEntry{}
		for _, service := range services {
			for _, inventory := range service.Inventories {
				if firmware.MatchingVersionID(inventory.ID, component) {
					entries = append(entries, hsInstalledEntry{service.ID, inventory.ID, inventory.Version})
				}
			}
		}
		// The derived Ord: service id, inventory id, then version with None
		// first.
		sort.SliceStable(entries, func(a, b int) bool {
			x, y := entries[a], entries[b]
			if x.serviceID != y.serviceID {
				return x.serviceID < y.serviceID
			}
			if x.inventoryID != y.inventoryID {
				return x.inventoryID < y.inventoryID
			}
			if x.version == nil || y.version == nil {
				return x.version == nil && y.version != nil
			}
			return *x.version < *y.version
		})
		groups = append(groups, hsComponentInventory{component, entries})
	}
	// sort_by_key(|group| (group.component.slug(), group.component)): the
	// slugs are distinct but for drives, which then sort by model.
	sort.SliceStable(groups, func(a, b int) bool {
		x, y := groups[a].component, groups[b].component
		if hsSlug(x) != hsSlug(y) {
			return hsSlug(x) < hsSlug(y)
		}
		return x < y
	})
	return groups, true
}

// hsErrorText is error_text (crates/rpc/src/model/machine/host_state.rs:71):
// the text the full explored endpoint read reports for a stored error, or
// the raw JSON when the error no longer decodes.
func hsErrorText(raw []byte) string {
	var e explorermodel.EndpointExplorationError
	if err := json.Unmarshal(raw, &e); err == nil {
		if text, err := e.MarshalJSON(); err == nil {
			return string(text)
		}
	}
	// serde_json::Value::to_string: compact, object keys sorted.
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return string(raw)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// hsExploredFirmware is explored_firmware (host_state.rs:28): the explored
// report of a gate row with its installed inventory matched to the catalog;
// nil when the row has no report.
func hsExploredFirmware(row *hsUpdateGateRow, inventory []hsComponentInventory, hasInventory bool) *pb.HostExploredFirmware {
	if row.reportVersion == nil || row.bmcAddress == nil {
		return nil
	}
	out := &pb.HostExploredFirmware{
		Address:                   row.bmcAddress.String(),
		Model:                     row.reportModel,
		ReportAt:                  timestamppb.New(row.reportVersion.Timestamp()),
		ReportVersion:             row.reportVersion.VersionString(),
		WaitingForExplorerRefresh: row.waitingForExplorerRefresh,
	}
	if vendor, ok := row.vendor(); ok {
		out.Vendor = ptrTo(vendor.String())
	}
	if row.reportVersions != nil {
		if v, ok := row.reportVersions["bmc"]; ok {
			out.BmcVersion = ptrTo(v)
		}
		if v, ok := row.reportVersions["uefi"]; ok {
			out.UefiVersion = ptrTo(v)
		}
	}
	if row.reportError != nil {
		out.LastExplorationError = ptrTo(hsErrorText(row.reportError))
	}
	if hasInventory {
		out.FirmwareInventory = &pb.HostFirmwareInventory{}
		for _, group := range inventory {
			component := &pb.HostFirmwareComponentInventory{
				// A drive keeps its stored `drive-<model>` name; the other
				// components' names are their slugs.
				Component: string(group.component),
			}
			for _, entry := range group.entries {
				component.Entries = append(component.Entries, &pb.HostFirmwareInventoryEntry{
					ServiceId: entry.serviceID, InventoryId: entry.inventoryID, Version: entry.version,
				})
			}
			out.FirmwareInventory.Components = append(out.FirmwareInventory.Components, component)
		}
	}
	return out
}

// hsHostStateFromSnapshot is host_state_from_snapshot (host_state.rs:80).
func hsHostStateFromSnapshot(snapshot *machinemodel.ManagedHostStateSnapshot, explored *pb.HostExploredFirmware, update string, policy string, policyKnown bool) (*pb.HostState, error) {
	allocation := snapshot.IsUsableAsInstance(false)
	host := snapshot.HostSnapshot
	row := host.Row
	out := &pb.HostState{
		Id:                 fmMachineIDProto(host.ID),
		State:              machinemodel.Display(host.State.Value),
		StateVersion:       host.State.Version.VersionString(),
		StateReason:        fmStateReasonProto(host.ControllerStateOutcome),
		InstanceTypeId:     row.InstanceTypeID,
		UpdateComplete:     row.UpdateComplete,
		FirmwareAutoupdate: row.FirmwareAutoupdate,
		Explored:           explored,
	}
	if row.RackID != nil {
		out.RackId = &pb.RackId{Id: *row.RackID}
	}
	nvlinkInfo, err := fmDecodeOptional[fmNvLinkInfoJSON]("nvlink_info", row.NvlinkInfo)
	if err != nil {
		return nil, err
	}
	if nvlinkInfo != nil {
		out.NvlinkDomainId = &pb.NVLinkDomainId{Value: nvlinkInfo.DomainUUID}
	}
	if row.BmcInfo.IP != nil {
		out.BmcIp = ptrTo(row.BmcInfo.IP.Addr.String())
	}
	if row.BmcInfo.Mac != nil {
		out.BmcMac = ptrTo(row.BmcInfo.Mac.String())
	}
	// Machine::associated_dpu_machine_ids
	for _, i := range row.Interfaces {
		if i.AttachedDpuMachineID != nil {
			out.DpuIds = append(out.DpuIds, fmMachineIDProto(i.AttachedDpuMachineID.MachineID))
		}
	}
	if snapshot.AggregateHealth != nil {
		out.HealthAlerts = healthReportToProto(*snapshot.AggregateHealth).Alerts
	}
	if q := host.NetworkConfig.Value.QuarantineState; q != nil {
		out.Quarantine = &pb.ManagedHostQuarantineState{Mode: pb.ManagedHostQuarantineMode_BLOCK_ALL_TRAFFIC, Reason: q.Reason}
	}
	out.Allocation = &pb.HostAllocation{Allocatable: allocation == nil}
	if allocation != nil {
		out.Allocation.BlockingReason = ptrTo(allocation.Code)
		out.Allocation.BlockingDetail = ptrTo(allocation.Error())
	}
	out.Update = &pb.HostUpdateEligibility{Eligible: update == ""}
	if update != "" {
		out.Update.BlockingReason = ptrTo(update)
	}
	if policyKnown {
		out.Update.FirmwarePolicyEligible = ptrTo(policy == "")
		if policy != "" {
			out.Update.FirmwarePolicyBlockingReason = ptrTo(policy)
		}
	}
	return out, nil
}

// FindHostStatesByIds is handlers::host_state::find_host_states_by_ids
// (host_state.rs:45).
func (s *Server) FindHostStatesByIds(ctx context.Context, req *pb.HostStatesByIdsRequest) (*pb.HostStateList, error) {
	if err := s.checkFindByIDs(len(req.GetHostIds())); err != nil {
		return nil, err
	}
	// Sorted and deduplicated. DPU IDs are rejected.
	parsed, err := fmParseMachineIDs(req.GetHostIds())
	if err != nil {
		return nil, err
	}
	seen := map[machinemodel.MachineID]bool{}
	var hostIDs []machinemodel.HostMachineID
	for _, id := range parsed {
		hostID, err := id.AsHost()
		if err != nil {
			return nil, invalidArg("%s", err)
		}
		if !seen[id] {
			seen[id] = true
			hostIDs = append(hostIDs, hostID)
		}
	}
	sort.Slice(hostIDs, func(a, b int) bool { return hostIDs[a].Compare(hostIDs[b]) < 0 })

	firmwareGlobal := s.cfg.MachineRead.FirmwareGlobal
	now := time.Now().UTC()

	var (
		catalog   *preingestion.FirmwareConfigSnapshot
		snapshots map[machinemodel.HostMachineID]*machinemodel.ManagedHostStateSnapshot
		gates     = map[string][]*hsUpdateGateRow{}
	)
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// db::set_read_only_snapshot (api-db lib.rs:1055)
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
			return dbErr(err)
		}
		// The catalog is built per call from config and overrides, as the
		// update manager builds it, so a stale desired_firmware table is
		// never read.
		overrides, err := preingestion.ListHostFirmwareConfigs(ctx, tx)
		if err != nil {
			return dbErr(err)
		}
		config := s.cfg.Firmware
		if config == nil {
			config = preingestion.NewFirmwareConfig("", nil, nil)
		}
		catalog = config.CreateSnapshotWithOverrides(overrides)

		if snapshots, err = machinedb.LoadCompactByHostIDs(ctx, tx, hostIDs); err != nil {
			return dbErr(err)
		}
		for _, snapshot := range snapshots {
			snapshot.DeriveAggregateHealth(s.cfg.MachineRead.hostHealth(), s.cfg.Build.BuildVersion, now)
		}

		desired, err := hsDesiredFirmwareRows(catalog.Values())
		if err != nil {
			return internalf("%v", err)
		}
		rows, err := hsFindUpdateGates(ctx, tx, now, firmwareGlobal.Autoupdate, firmwareGlobal.InstanceUpdatesManualTagging, desired, hostIDs)
		if err != nil {
			return dbErr(err)
		}
		for _, row := range rows {
			gates[row.hostID] = append(gates[row.hostID], row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	readAt := time.Now().UTC()

	out := &pb.HostStateList{ReadAt: timestamppb.New(readAt)}
	for _, hostID := range hostIDs {
		snapshot, ok := snapshots[hostID]
		if !ok {
			continue
		}
		rows := gates[hostID.String()]
		var bmcIP *netip.Addr
		if ip := snapshot.HostSnapshot.Row.BmcInfo.IP; ip != nil {
			bmcIP = &ip.Addr
		}
		firmwareAutoupdate := snapshot.HostSnapshot.Row.FirmwareAutoupdate
		// host_on_disable_list (machine_update_manager/mod.rs:373)
		onDisableList := false
		for _, disabled := range firmwareGlobal.HostDisableAutoupdate {
			if disabled == hostID.String() {
				onDisableList = true
			}
		}

		var explored *pb.HostExploredFirmware
		for _, row := range rows {
			if bmcIP == nil || !hsSameAddr(row.bmcAddress, bmcIP) {
				continue
			}
			// The model entry the updater uses for this report.
			var (
				inventory    []hsComponentInventory
				hasInventory bool
			)
			if vendor, ok := row.vendor(); ok && row.reportModel != nil {
				if firmware := catalog.Find(vendor, *row.reportModel); firmware != nil {
					inventory, hasInventory = hsInstalledInventory(firmware, row.reportService)
				}
			}
			explored = hsExploredFirmware(row, inventory, hasInventory)
			break
		}

		policy, policyKnown := hsFirmwarePolicy(rows, firmwareAutoupdate, onDisableList)
		state, err := hsHostStateFromSnapshot(snapshot, explored,
			hsHostUpdateEligibility(rows, bmcIP, firmwareAutoupdate, onDisableList), policy, policyKnown)
		if err != nil {
			return nil, dbErr(err)
		}
		if len(rows) > 0 {
			state.FirmwareUpdateWindowKnown = true
			state.FirmwareUpdateWindowStart = tsProto(rows[0].windowStart)
			state.FirmwareUpdateWindowEnd = tsProto(rows[0].windowEnd)
		}
		out.Hosts = append(out.Hosts, state)
	}
	return out, nil
}
