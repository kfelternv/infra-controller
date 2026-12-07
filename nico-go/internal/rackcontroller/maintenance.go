package rackcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file ports the parts of maintenance.rs a rack reaches without a
// firmware object source: the scope helpers, the skip and error outcomes,
// the None branches of the firmware and NVOS backends, the dispatch and
// Completed. ConfigureNmxCluster is in nmx_cluster.go and
// PowerSequence(PowerReset) in power_reset.go. Everything else returns a
// notPorted error naming the Rust function.

func maintenance(state MaintenanceState) State { return StateMaintenance{MaintenanceState: state} }

// clearRvLabels is clear_rv_labels (maintenance.rs:81): remove the `rv.*`
// labels of the rack's machines, in a transaction of its own.
func clearRvLabels(ctx context.Context, rack *Rack, hctx *HandlerContext) error {
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return err
	}
	machines, err := getMachinesFromRack(ctx, tx, rack)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, machine := range machines {
		metadata := machine.Metadata
		if stripRvLabels(&metadata) {
			if err := machinedb.UpdateMetadata(ctx, tx, machine.ID, machine.Version, metadata); err != nil {
				_ = tx.Rollback()
				return dbErr(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return statecontroller.TransactionError(err)
	}
	return nil
}

// rackMaintenanceInitiator is rack_maintenance_initiator (maintenance.rs:308).
func rackMaintenanceInitiator(rackID ID) string { return fmt.Sprintf("rack-%s", rackID) }

// loadScopedSwitches is load_scoped_switches (maintenance.rs:1084) with
// filter_switches_by_scope (maintenance.rs:1256): the rack's switches that
// are not marked deleted and that the scope selects.
func loadScopedSwitches(ctx context.Context, q Querier, rackID ID, scope *MaintenanceScope) ([]rackComponent, error) {
	switchIDs, err := findSwitchIDs(ctx, q, componentSearchFilter{rackID: &rackID, deleted: deletedExclude})
	if err != nil {
		return nil, dbErr(err)
	}
	var switches []rackComponent
	if len(switchIDs) > 0 {
		if switches, err = findSwitchesByIDs(ctx, q, switchIDs); err != nil {
			return nil, dbErr(err)
		}
	}
	if scope.isFullRack() {
		return switches, nil
	}
	if len(scope.SwitchIDs) == 0 {
		return nil, nil
	}
	allowed := map[string]struct{}{}
	for _, id := range scope.SwitchIDs {
		allowed[id] = struct{}{}
	}
	var out []rackComponent
	for _, s := range switches {
		if _, ok := allowed[s.id]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// scopedSwitchWaitingForNvos is scoped_switch_waiting_for_nvos
// (maintenance.rs:1114): whether a selected switch is in
// ReProvisioning(WaitingForNVOSUpgrade) on a reprovisioning request this
// rack made.
//
// Core decodes each switch row into model::switch::Switch. Here only the
// two columns the check reads are decoded: `controller_state` (its `state`
// and `reprovisioning_state` fields) and `switch_reprovisioning_requested`
// (its `initiator` field).
func scopedSwitchWaitingForNvos(ctx context.Context, q Querier, rackID ID, scope *MaintenanceScope) (bool, error) {
	initiator := rackMaintenanceInitiator(rackID)
	switches, err := loadScopedSwitches(ctx, q, rackID, scope)
	if err != nil {
		return false, err
	}
	for _, s := range switches {
		var controllerState struct {
			State               string `json:"state"`
			ReprovisioningState string `json:"reprovisioning_state"`
		}
		if err := json.Unmarshal(s.controllerState, &controllerState); err != nil {
			return false, dbErr(queryErr("switch::find_by", columnDecode("controller_state", err)))
		}
		if controllerState.State != "reprovisioning" || controllerState.ReprovisioningState != "WaitingForNVOSUpgrade" {
			continue
		}
		if s.reprovisioningRequested == nil || isJSONNull(s.reprovisioningRequested) {
			continue
		}
		var request struct {
			Initiator string `json:"initiator"`
		}
		if err := json.Unmarshal(s.reprovisioningRequested, &request); err != nil {
			return false, dbErr(queryErr("switch::find_by", columnDecode("switch_reprovisioning_requested", err)))
		}
		if request.Initiator == initiator {
			return true, nil
		}
	}
	return false, nil
}

// skipFirmwareUpgradeOutcome is skip_firmware_upgrade_outcome
// (maintenance.rs:1301).
func skipFirmwareUpgradeOutcome(rackID ID, reason string, scope *MaintenanceScope) Outcome {
	next := nextStateAfterFirmware(scope)
	slog.Info("Skipping rack firmware upgrade", "rack_id", rackID, "reason", reason, "next_state", next.String())
	return statecontroller.Transition(maintenance(next))
}

// skipNvosUpdateOutcome is skip_nvos_update_outcome (maintenance.rs:1318).
func skipNvosUpdateOutcome(rackID ID, reason string, scope *MaintenanceScope) Outcome {
	next := nextStateAfterNvos(scope)
	slog.Info("Skipping rack NVOS update", "rack_id", rackID, "reason", reason, "next_state", next.String())
	return statecontroller.Transition(maintenance(next))
}

// skipConfigureNmxClusterOutcome is skip_configure_nmx_cluster_outcome
// (maintenance.rs:1775).
func skipConfigureNmxClusterOutcome(rackID ID, reason string) Outcome {
	next := MaintenanceState{Kind: MaintenanceCompleted}
	slog.Info("Skipping ConfigureNmxCluster", "rack_id", rackID, "reason", reason, "next_state", next.String())
	return statecontroller.Transition(maintenance(next))
}

// transitionToRackError is transition_to_rack_error (maintenance.rs:1342):
// move the rack to Error from a maintenance failure and clear
// maintenance_requested, so the Error handler does not re-enter Maintenance
// and loop on the same failure.
func transitionToRackError(ctx context.Context, rackID ID, state *Rack, cause string, hctx *HandlerContext) (Outcome, error) {
	outcome := rackMaintenanceErrorOutcome(rackID, cause)
	return clearMaintenanceRequestedOnError(ctx, rackID, state, outcome, hctx)
}

// rackMaintenanceErrorOutcome is rack_maintenance_error_outcome
// (maintenance.rs:1352).
func rackMaintenanceErrorOutcome(rackID ID, cause string) Outcome {
	slog.Warn("Rack maintenance failed, transitioning to Error", "rack_id", rackID, "cause", cause)
	return statecontroller.Transition[State](StateError{Cause: cause, RecoveryPolicy: RecoveryMaintenanceRequestRequired})
}

// clearMaintenanceRequestedOnError is clear_maintenance_requested_on_error
// (maintenance.rs:1421).
func clearMaintenanceRequestedOnError(ctx context.Context, rackID ID, state *Rack, outcome Outcome, hctx *HandlerContext) (Outcome, error) {
	if state.Config.MaintenanceRequested == nil && !state.Config.MaintenanceTerminationRequested {
		return outcome, nil
	}
	state.Config.MaintenanceRequested = nil
	tx := outcome.TakeTransaction()
	if tx == nil {
		var err error
		if tx, err = beginTxn(ctx, hctx); err != nil {
			return Outcome{}, err
		}
	}
	if _, err := Update(ctx, tx, rackID, state.Config); err != nil {
		_ = tx.Rollback()
		return Outcome{}, dbErr(err)
	}
	return outcome.WithTxn(tx), nil
}

// nvosUpdateSelected is nvos_update_selected (maintenance.rs:1484).
func nvosUpdateSelected(scope *MaintenanceScope) bool {
	return scope.shouldRun(MaintenanceActivity{Kind: ActivityNvosUpdate})
}

// explicitNvosConfigJSON is explicit_nvos_config_json (maintenance.rs:1490):
// the config_json of the first NvosUpdate activity.
func explicitNvosConfigJSON(scope *MaintenanceScope) *string {
	for _, activity := range scope.Activities {
		if activity.Kind == ActivityNvosUpdate {
			configJSON := activity.ConfigJSON
			return &configJSON
		}
	}
	return nil
}

// requestedFirmwareObjectJSONUpgrade is
// requested_firmware_object_json_upgrade (maintenance.rs:1504): the first
// FirmwareUpgrade activity.
func requestedFirmwareObjectJSONUpgrade(scope *MaintenanceScope) *MaintenanceActivity {
	for i := range scope.Activities {
		if scope.Activities[i].Kind == ActivityFirmwareUpgrade {
			return &scope.Activities[i]
		}
	}
	return nil
}

// configuredProfileFirmwareObjectJSON is
// configured_profile_firmware_object_json (maintenance.rs:1522) as far as it
// runs without the firmware object fetcher: a missing or unknown profile, or
// a profile without a firmware_object source, has no JSON. Fetching the
// document of a profile that names one is not ported.
func configuredProfileFirmwareObjectJSON(rackID ID, rackProfileID *string, hctx *HandlerContext) (*string, error) {
	profile := resolveProfile(rackID, rackProfileID, hctx)
	if profile == nil {
		return nil, nil
	}
	if profile.FirmwareObject == nil {
		return nil, nil
	}
	return nil, notPorted("crates/rack-controller/src/maintenance.rs::configured_profile_firmware_object_json (the rack profile has a firmware_object; fetching the SOT firmware object needs the firmware object fetcher)")
}

// nextStateAfterFirmware is next_state_after_firmware (maintenance.rs:1612).
func nextStateAfterFirmware(scope *MaintenanceScope) MaintenanceState {
	if nvosUpdateSelected(scope) {
		// nvos_update_start_state (maintenance.rs:1604)
		return MaintenanceState{Kind: MaintenanceNVOSUpdate, NvosUpdate: NvosUpdateStart}
	}
	return nextStateAfterNvos(scope)
}

// nextStateAfterNvos is next_state_after_nvos (maintenance.rs:1622).
func nextStateAfterNvos(scope *MaintenanceScope) MaintenanceState {
	if scope.shouldRun(MaintenanceActivity{Kind: ActivityPowerSequence}) {
		// compute_reset_start (maintenance.rs:1629)
		return MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPowerReset}
	}
	return nextStateAfterPower(scope)
}

// nextStateAfterPower is next_state_after_power (maintenance.rs:1647).
func nextStateAfterPower(scope *MaintenanceScope) MaintenanceState {
	if scope.shouldRun(MaintenanceActivity{Kind: ActivityConfigureNmxCluster}) {
		return MaintenanceState{Kind: MaintenanceConfigureNmxCluster, ConfigureNmxCluster: ConfigureNmxClusterState{Kind: NmxStart}}
	}
	return MaintenanceState{Kind: MaintenanceCompleted}
}

// firstMaintenanceState is first_maintenance_state (maintenance.rs:1659):
// the first maintenance sub-state for the requested activities.
func firstMaintenanceState(scope *MaintenanceScope) MaintenanceState {
	if scope.shouldRun(MaintenanceActivity{Kind: ActivityFirmwareUpgrade}) {
		return MaintenanceState{Kind: MaintenanceFirmwareUpgrade, FirmwareUpgrade: FirmwareUpgradeStart}
	}
	return nextStateAfterFirmware(scope)
}

// nextStateIfActivityNotRequested is next_state_if_activity_not_requested
// (maintenance.rs:1676): the state to advance to when the current
// maintenance state's activity is not requested, nil when it is.
func nextStateIfActivityNotRequested(maintenanceState MaintenanceState, scope *MaintenanceScope) *MaintenanceState {
	completed := MaintenanceState{Kind: MaintenanceCompleted}
	switch maintenanceState.Kind {
	case MaintenanceFirmwareUpgrade:
		if !scope.shouldRun(MaintenanceActivity{Kind: ActivityFirmwareUpgrade}) {
			next := nextStateAfterFirmware(scope)
			return &next
		}
	case MaintenanceNVOSUpdate:
		if !nvosUpdateSelected(scope) {
			next := nextStateAfterNvos(scope)
			return &next
		}
	case MaintenancePowerSequence:
		// Entering PowerReset persists the reset decision; it is not
		// re-derived from the activity list on resume.
		if maintenanceState.RackPower == RackPowerPowerReset {
			return nil
		}
		if !scope.shouldRun(MaintenanceActivity{Kind: ActivityPowerSequence}) {
			return &completed
		}
	case MaintenanceConfigureNmxCluster:
		if !scope.shouldRun(MaintenanceActivity{Kind: ActivityConfigureNmxCluster}) {
			return &completed
		}
	}
	return nil
}

// handleMaintenance is handle_maintenance (maintenance.rs:2618).
//
// Core runs the inner handler inside db::cm_action::resume, which looks up
// the trace id stored with the request's cm_actions row so the log lines of
// the attempt carry it. That lookup changes no state and is not ported.
//
// After an NVOSUpdate state that belongs to an operator request (the scope
// has requested_at), Core records the request's result in the rack's
// nvos_update_job when the state was skipped, finished or failed. That write
// is not ported: where Core would make it, this returns a notPorted error
// and the rack stays in its NVOSUpdate state.
func handleMaintenance(ctx context.Context, id ID, state *Rack, rackProfileID *string, maintenanceState MaintenanceState, hctx *HandlerContext) (Outcome, error) {
	scope := state.Config.clone().MaintenanceRequested
	outcome, err := handleMaintenanceInner(ctx, id, state, rackProfileID, maintenanceState, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if maintenanceState.Kind == MaintenanceNVOSUpdate && scope != nil && scope.RequestedAt != nil &&
		nvosUpdateSelected(scope) && (scope.isFullRack() || len(scope.SwitchIDs) > 0) {
		requestedAt := scope.RequestedAt.Time
		failure := false
		finished := false
		if outcome.Kind == statecontroller.KindTransition {
			switch next := outcome.NextState.(type) {
			case StateError:
				failure = true
			case StateMaintenance:
				finished = next.MaintenanceState.Kind != MaintenanceNVOSUpdate
			}
		}
		skipped := maintenanceState.NvosUpdate == NvosUpdateStart && finished
		requestRecorded := state.NvosUpdateJob != nil && state.NvosUpdateJob.Request != nil &&
			state.NvosUpdateJob.Request.RequestedAt.Equal(requestedAt)
		if skipped || (finished && !requestRecorded) || failure {
			rollback(&outcome)
			return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::handle_maintenance (recording the result of an operator NVOS update request in racks.nvos_update_job: db::rack::update_nvos_update_job and nvos_request_hardware_job are not ported)")
		}
	}
	return outcome, nil
}

// handleMaintenanceInner is handle_maintenance_inner (maintenance.rs:2748).
func handleMaintenanceInner(ctx context.Context, id ID, state *Rack, rackProfileID *string, maintenanceState MaintenanceState, hctx *HandlerContext) (Outcome, error) {
	if state.Config.MaintenanceTerminationRequested {
		return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::terminate_active_rack_maintenance (maintenance_termination_requested is set; unwinding active rack maintenance is not ported)")
	}

	scope := &MaintenanceScope{}
	if state.Config.MaintenanceRequested != nil {
		scope = state.Config.clone().MaintenanceRequested
	}

	if next := nextStateIfActivityNotRequested(maintenanceState, scope); next != nil {
		slog.Info("Skipping rack maintenance state not requested by scope activities",
			"rack_id", id, "current_state", maintenanceState.String(), "next_state", next.String())
		return statecontroller.Transition(maintenance(*next)), nil
	}

	switch maintenanceState.Kind {
	case MaintenanceFirmwareUpgrade:
		switch maintenanceState.FirmwareUpgrade {
		case FirmwareUpgradeStart:
			// A stored access token exists only for explicit maintenance
			// requests.
			requestedSource := requestedFirmwareObjectJSONUpgrade(scope)
			usesStoredToken := requestedSource != nil

			var configJSON *string
			if requestedSource != nil {
				configJSON = requestedSource.FirmwareVersion
			} else {
				var err error
				if configJSON, err = configuredProfileFirmwareObjectJSON(id, rackProfileID, hctx); err != nil {
					return Outcome{}, err
				}
			}

			if configJSON == nil || strings.TrimSpace(*configJSON) == "" {
				if usesStoredToken {
					return transitionToRackError(ctx, id, state,
						"firmware-upgrade rack maintenance requires SOT JSON and access token", hctx)
				}
				return skipFirmwareUpgradeOutcome(id,
					"firmware object JSON source is not configured for rack maintenance; skipping firmware update", scope), nil
			}

			return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::handle_maintenance_inner FirmwareUpgrade(Start) (the maintenance request carries firmware object JSON; the power-state check, access token handling and RackFirmwareUpdateManager::start_firmware_update are not ported)")
		case FirmwareUpgradeWaitForComplete:
			if state.FirmwareUpgradeJob == nil {
				return statecontroller.Wait[State]("firmware upgrade: no job recorded yet"), nil
			}
			return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::handle_maintenance_inner FirmwareUpgrade(WaitForComplete) (the rack has a firmware_upgrade_job; power_blocked_rack_firmware_machine_ids and evaluate_firmware_progress_from_devices are not ported)")
		}
		return Outcome{}, statecontroller.InvalidState("unknown firmware upgrade state " + string(maintenanceState.FirmwareUpgrade))

	case MaintenanceNVOSUpdate:
		switch maintenanceState.NvosUpdate {
		case NvosUpdateStart:
			if explicitNvosConfigJSON(scope) != nil {
				return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::handle_maintenance_inner NVOSUpdate(Start) (the maintenance request has an NvosUpdate activity; delete_rack_maintenance_access_token and the stored access token are not ported)")
			}

			if !scope.isFullRack() && len(scope.SwitchIDs) == 0 {
				return skipNvosUpdateOutcome(id, "no switches selected by the maintenance scope", scope), nil
			}

			configJSON, err := configuredProfileFirmwareObjectJSON(id, rackProfileID, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if configJSON == nil {
				waiting, err := scopedSwitchWaitingForNvos(ctx, hctx.Services.DB, id, scope)
				if err != nil {
					return Outcome{}, err
				}
				if waiting {
					return transitionToRackError(ctx, id, state,
						"rack profile firmware object is unavailable while a selected switch is waiting for NVOS update", hctx)
				}
				return skipNvosUpdateOutcome(id, "firmware object JSON source is not configured for rack maintenance", scope), nil
			}

			// Not reached: configuredProfileFirmwareObjectJSON returns a
			// notPorted error instead of a document.
			if hctx.Services.NvosUpdateManager == nil {
				return transitionToRackError(ctx, id, state, "RMS client not configured", hctx)
			}
			return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::handle_maintenance_inner NVOSUpdate(Start) (an NVOS update manager is configured; NvosUpdateManager::start_nvos_update is not ported)")
		case NvosUpdateWaitForComplete:
			if state.NvosUpdateJob == nil {
				return statecontroller.Wait[State]("nvos update: no job recorded yet"), nil
			}
			if hctx.Services.NvosUpdateManager == nil {
				return transitionToRackError(ctx, id, state, "RMS client not configured", hctx)
			}
			return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::handle_maintenance_inner NVOSUpdate(WaitForComplete) (an NVOS update manager is configured; NvosUpdateManager::get_nvos_update_status is not ported)")
		}
		return Outcome{}, statecontroller.InvalidState("unknown NVOS update state " + string(maintenanceState.NvosUpdate))

	case MaintenanceConfigureNmxCluster:
		nmx := maintenanceState.ConfigureNmxCluster
		switch nmx.Kind {
		case NmxStart:
			return startConfigureNmxCluster(ctx, id, state, hctx, rackProfileID, scope)
		case NmxWaitForSwitchCertificateJob:
			return waitForSwitchCertificateJob(ctx, id, state, hctx, rackProfileID, scope, nmx.JobID,
				completionSubmitScaleUpFabricManager)
		case NmxWaitForScaleUpFabricManagerJob:
			return waitForScaleUpFabricManagerJob(ctx, id, state, hctx, rackProfileID, scope, nmx.JobID)
		case NmxWaitForPrimarySwitchCertificateJob:
			return waitForSwitchCertificateJob(ctx, id, state, hctx, rackProfileID, scope, nmx.JobID,
				completionCompleteMaintenanceActivity)
		}
		// The retired sub-states.
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"rack is persisted in ConfigureNmxCluster(%s), a sub-state this version does not run; maintenance cannot resume and the rack requires manual intervention",
			nmx.String()), hctx)

	case MaintenancePowerSequence:
		switch maintenanceState.RackPower {
		case RackPowerPoweringOn:
			slog.Info("Rack power sequence (on) - stubbed", "rack_id", id)
			return statecontroller.Transition(maintenance(MaintenanceState{Kind: MaintenanceCompleted})), nil
		case RackPowerPoweringOff:
			slog.Info("Rack power sequence (off) - stubbed", "rack_id", id)
			return statecontroller.Wait[State]("power sequence (off) in progress"), nil
		}
		// RackPowerState::PowerReset
		if maintenanceState.RestartMachineIDs != nil {
			return waitForComputeHostRestarts(ctx, state, *maintenanceState.RestartMachineIDs, scope, hctx)
		}
		return requestComputeHostRestarts(ctx, state, hctx)
	}

	// RackMaintenanceState::Completed
	if state.Config.IngestionInProgress && state.Config.MaintenanceRequested == nil && state.FirmwareUpgradeJob != nil {
		return Outcome{}, notPorted("crates/rack-controller/src/maintenance.rs::reconcile_ingestion_firmware_machines (Completed during automatic ingestion with a firmware_upgrade_job)")
	}
	slog.Info("Maintenance completed, clearing rv.* labels and entering Validating(Pending)", "rack_id", id)
	if err := clearRvLabels(ctx, state, hctx); err != nil {
		return Outcome{}, err
	}

	outcome := statecontroller.Transition[State](StateValidating{ValidatingState: ValidationState{Kind: ValidationPending}})

	if state.Config.MaintenanceRequested != nil || state.Config.IngestionInProgress {
		state.Config.MaintenanceRequested = nil
		state.Config.IngestionInProgress = false
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if _, err := Update(ctx, tx, id, state.Config); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		outcome = outcome.WithTxn(tx)
	}

	return outcome, nil
}
