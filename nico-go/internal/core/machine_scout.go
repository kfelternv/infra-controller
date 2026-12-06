package core

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The handlers scout and the DPU agent call to ask what to do next and to
// report a finished reboot, cleanup or discovery:
// crates/api-core/src/handlers/machine_scout.rs and
// machine_discovery.rs:1072.

// scoutFirmwareUpgradeDeliveryTimeout is
// carbide_machine_controller::handler::FIRMWARE_UPGRADE_SCOUT_DELIVERY_TIMEOUT.
const scoutFirmwareUpgradeDeliveryTimeout = 30 * time.Minute

// --- transactions ---------------------------------------------------------------

// scoutBegin is `api.txn_begin()`. The handlers below commit in the middle
// of their work (and enqueue after it), so they cannot use inTx.
func (s *Server) scoutBegin(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, internalf("Database error: %v", err)
	}
	return tx, nil
}

func scoutCommit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return internalf("Failed to commit transaction: %v", err)
	}
	return nil
}

// scoutAuthenticatedMachineID is auth::authenticated_machine_id
// (crates/api-core/src/auth.rs:95): the machine id of the client
// certificate, nil when the caller has no machine identity, PermissionDenied
// when the identity does not parse.
func scoutAuthenticatedMachineID(ctx context.Context) (*machinemodel.MachineID, error) {
	caller := callerFrom(ctx)
	if caller.SpiffeMachineID == "" {
		return nil, nil
	}
	id, err := machinemodel.ParseMachineID(caller.SpiffeMachineID)
	if err != nil {
		return nil, permissionDenied("invalid authenticated machine identity: %s", err)
	}
	return &id, nil
}

// scoutWakeStateHandler is the `machine_state_handler_enqueuer.enqueue_object`
// call after RebootCompleted and CleanupMachineCompleted commit. A failure is
// reported (Core's StateHandlerWakeupFailed event) and does not fail the RPC.
func (s *Server) scoutWakeStateHandler(ctx context.Context, trigger string, id machinemodel.MachineID) {
	if _, err := s.enqueueMachine(ctx, id); err != nil {
		slog.Warn("state handler wakeup failed", "trigger", trigger, "machine_id", id.String(), "err", err.Error())
	}
}

// --- CleanupMachineCompleted ------------------------------------------------------

// scoutCleanupError is the first failed storage step of a cleanup report:
// NVMe, then HDD/SAS.
func scoutCleanupError(info *pb.MachineCleanupInfo) (string, bool) {
	for _, step := range []struct {
		label  string
		result *pb.MachineCleanupInfo_CleanupStepResult
	}{{"NVMe", info.GetNvme()}, {"HDD/SAS", info.GetHdd()}} {
		if step.result != nil && step.result.GetResult() == pb.MachineCleanupInfo_ERROR {
			return fmt.Sprintf("%s cleanup failed: %s", step.label, step.result.GetMessage()), true
		}
	}
	return "", false
}

// scoutCleanupFailureSource is the failure source a failed cleanup is
// recorded with: the HostInit area while the host is in its initial
// discovery cleanup (or retrying a failure recorded there), Scout otherwise.
func scoutCleanupFailureSource(state machinemodel.ManagedHostState) machinemodel.FailureSource {
	hostInit := machinemodel.FailureSourceStateMachineArea{Area: machinemodel.StateMachineAreaHostInit}
	switch st := state.(type) {
	case machinemodel.ManagedHostStateWaitingForCleanup:
		if st.CleanupContext == machinemodel.CleanupContextInitialDiscovery {
			return hostInit
		}
	case machinemodel.ManagedHostStateFailed:
		if _, ok := st.Details.Cause.(machinemodel.FailureCauseNVMECleanFailed); ok {
			if area, ok := st.Details.Source.(machinemodel.FailureSourceStateMachineArea); ok && area.Area == machinemodel.StateMachineAreaHostInit {
				return hostInit
			}
		}
	}
	return machinemodel.FailureSourceScout{}
}

// CleanupMachineCompleted is cleanup_machine_completed (machine_scout.rs:39):
// record a failed storage cleanup in failure_details, or the cleanup time on
// success, then wake the state controller for a stable host.
func (s *Server) CleanupMachineCompleted(ctx context.Context, req *pb.MachineCleanupInfo) (*pb.MachineCleanupResult, error) {
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	tx, err := s.scoutBegin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	machine, err := loadMachine(ctx, tx, machineID, machinedb.MachineSearchConfig{})
	if err != nil {
		return nil, err
	}
	if cleanupErr, failed := scoutCleanupError(req); failed {
		err = machinedb.UpdateFailureDetails(ctx, tx, machine.ID, machinemodel.FailureDetails{
			Cause:    machinemodel.FailureCauseNVMECleanFailed{Err: cleanupErr},
			FailedAt: time.Now().UTC(),
			Source:   scoutCleanupFailureSource(machine.State.Value),
		})
	} else {
		err = machinedb.UpdateCleanupTime(ctx, tx, machine.ID)
	}
	if err != nil {
		return nil, machineStatus(err)
	}
	if err := scoutCommit(tx); err != nil {
		return nil, err
	}

	// Only MachineIdSubtype::StableHost: neither a DPU nor a predicted host.
	if machineID.MachineType().IsHost() {
		s.scoutWakeStateHandler(ctx, "cleanup_completed", machineID)
	}
	return &pb.MachineCleanupResult{}, nil
}

// --- RebootCompleted --------------------------------------------------------------

// RebootCompleted is reboot_completed (machine_scout.rs:693): set
// last_reboot_time under the machine's row lock, then wake the state
// controller for a host (stable or predicted).
func (s *Server) RebootCompleted(ctx context.Context, req *pb.MachineRebootCompletedRequest) (*pb.MachineRebootCompletedResponse, error) {
	authenticated, authErr := scoutAuthenticatedMachineID(ctx)
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	tx, err := s.scoutBegin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	machine, err := loadMachine(ctx, tx, machineID, machinedb.MachineSearchConfig{ForUpdate: true})
	if err != nil {
		return nil, err
	}
	// Firmware activation leaves Rebooting on this timestamp, so only the
	// host itself may report it while NIC firmware is updating.
	if _, ok := machine.State.Value.(machinemodel.ManagedHostStateNicFirmwareUpdating); ok {
		if authErr != nil {
			return nil, authErr
		}
		if authenticated == nil || *authenticated != machineID {
			return nil, permissionDenied("NIC firmware activation reports require the authenticated host identity")
		}
	}
	// record_reboot_duration_metric only feeds a metric; it has no effect
	// on the database or the response.
	if err := machinedb.UpdateRebootTime(ctx, tx, machine.ID); err != nil {
		return nil, machineStatus(err)
	}
	if err := scoutCommit(tx); err != nil {
		return nil, err
	}

	// HostOrDpuId::Host: state handlers only run on hosts.
	if !machineID.IsDpu() {
		s.scoutWakeStateHandler(ctx, "reboot_completed", machineID)
	}
	return &pb.MachineRebootCompletedResponse{}, nil
}

// --- DiscoveryCompleted -----------------------------------------------------------

// DiscoveryCompleted is discovery_completed (machine_discovery.rs:1072): set
// last_discovery_time.
func (s *Server) DiscoveryCompleted(ctx context.Context, req *pb.MachineDiscoveryCompletedRequest) (*pb.MachineDiscoveryCompletedResponse, error) {
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	tx, err := s.scoutBegin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	machine, err := loadMachine(ctx, tx, machineID, machinedb.MachineSearchConfig{})
	if err != nil {
		return nil, err
	}
	if err := machinedb.UpdateDiscoveryTime(ctx, tx, machine.ID); err != nil {
		return nil, machineStatus(err)
	}
	if err := scoutCommit(tx); err != nil {
		return nil, err
	}
	return &pb.MachineDiscoveryCompletedResponse{}, nil
}

// --- ForgeAgentControl ------------------------------------------------------------

// scoutAction is forge_agent_control_response::Action for the variants this
// handler produces. kind is the matching legacy action.
type scoutAction struct {
	kind       pb.ForgeAgentControlResponse_LegacyAction
	validation *pb.ForgeAgentControlResponse_MachineValidation
	firmware   *scoutFirmwareUpgradeTask
}

var (
	scoutNoop      = scoutAction{kind: pb.ForgeAgentControlResponse_NOOP}
	scoutReset     = scoutAction{kind: pb.ForgeAgentControlResponse_RESET}
	scoutDiscovery = scoutAction{kind: pb.ForgeAgentControlResponse_DISCOVERY}
	scoutRetry     = scoutAction{kind: pb.ForgeAgentControlResponse_RETRY}
	scoutMeasure   = scoutAction{kind: pb.ForgeAgentControlResponse_MEASURE}
)

// scoutFirmwareUpgradeTask and scoutFileArtifact are
// scout_firmware_upgrade.ScoutFirmwareUpgradeTask and FileArtifact as their
// derived serde reads and writes them (crates/rpc/proto/scout_firmware_upgrade.proto):
// every field but the optional `script` must be present.
type scoutFirmwareUpgradeTask struct {
	UpgradeTaskID                  string              `serde:"upgrade_task_id"`
	ComponentType                  string              `serde:"component_type"`
	TargetVersion                  string              `serde:"target_version"`
	Script                         *scoutFileArtifact  `serde:"script"`
	ExecutionTimeoutSeconds        uint32              `serde:"execution_timeout_seconds"`
	ArtifactDownloadTimeoutSeconds uint32              `serde:"artifact_download_timeout_seconds"`
	FileArtifacts                  []scoutFileArtifact `serde:"file_artifacts"`
}

type scoutFileArtifact struct {
	URL    string `serde:"url"`
	Sha256 string `serde:"sha256"`
}

func (a scoutFileArtifact) proto() *pb.FileArtifact {
	return &pb.FileArtifact{Url: a.URL, Sha256: a.Sha256}
}

func (t *scoutFirmwareUpgradeTask) proto() *pb.ScoutFirmwareUpgradeTask {
	out := &pb.ScoutFirmwareUpgradeTask{
		UpgradeTaskId:                  t.UpgradeTaskID,
		ComponentType:                  t.ComponentType,
		TargetVersion:                  t.TargetVersion,
		ExecutionTimeoutSeconds:        t.ExecutionTimeoutSeconds,
		ArtifactDownloadTimeoutSeconds: t.ArtifactDownloadTimeoutSeconds,
	}
	if t.Script != nil {
		out.Script = t.Script.proto()
	}
	for _, a := range t.FileArtifacts {
		out.FileArtifacts = append(out.FileArtifacts, a.proto())
	}
	return out
}

func scoutPair(key, value string) *pb.ForgeAgentControlResponse_ForgeAgentControlExtraInfo_KeyValuePair {
	return &pb.ForgeAgentControlResponse_ForgeAgentControlExtraInfo_KeyValuePair{Key: key, Value: value}
}

// scoutResponse is ForgeAgentControlResponse::build_and_fill_legacy_fields
// (crates/api-core/src/compat.rs): the typed action plus the legacy action
// and key/value data older scouts read.
func scoutResponse(action scoutAction) (*pb.ForgeAgentControlResponse, error) {
	resp := &pb.ForgeAgentControlResponse{LegacyAction: action.kind}
	switch action.kind {
	case pb.ForgeAgentControlResponse_NOOP:
		resp.Action = &pb.ForgeAgentControlResponse_Noop_{Noop: &pb.ForgeAgentControlResponse_Noop{}}
	case pb.ForgeAgentControlResponse_RESET:
		resp.Action = &pb.ForgeAgentControlResponse_Reset_{Reset_: &pb.ForgeAgentControlResponse_Reset{}}
	case pb.ForgeAgentControlResponse_DISCOVERY:
		resp.Action = &pb.ForgeAgentControlResponse_Discovery_{Discovery: &pb.ForgeAgentControlResponse_Discovery{}}
	case pb.ForgeAgentControlResponse_RETRY:
		resp.Action = &pb.ForgeAgentControlResponse_Retry_{Retry: &pb.ForgeAgentControlResponse_Retry{}}
	case pb.ForgeAgentControlResponse_MEASURE:
		resp.Action = &pb.ForgeAgentControlResponse_Measure_{Measure: &pb.ForgeAgentControlResponse_Measure{}}
	case pb.ForgeAgentControlResponse_MACHINE_VALIDATION:
		v := action.validation
		if v.GetValidationId() == nil {
			return nil, internalf("MachineValidation action is missing validation_id")
		}
		resp.Action = &pb.ForgeAgentControlResponse_MachineValidation_{MachineValidation: v}
		pairs := []*pb.ForgeAgentControlResponse_ForgeAgentControlExtraInfo_KeyValuePair{
			scoutPair("Context", v.GetContext()),
			scoutPair("ValidationId", v.GetValidationId().GetValue()),
			scoutPair("IsEnabled", strconv.FormatBool(v.GetIsEnabled())),
		}
		if f := v.GetFilter(); f != nil {
			// MachineValidationFilter::from(filter), then serde_json.
			model := machinedb.ScoutMachineValidationFilter{
				Tags:              append([]string{}, f.GetTags()...),
				AllowedTests:      append([]string{}, f.GetAllowedTests()...),
				RunUnverfiedTests: f.RunUnverfiedTests,
			}
			if f.Contexts != nil {
				items := append([]string{}, f.Contexts.GetItems()...)
				model.Contexts = &items
			}
			raw, err := machinemodel.Marshal(model)
			if err != nil {
				return nil, internalf("%v", err)
			}
			pairs = append(pairs, scoutPair("MachineValidationFilter", string(raw)))
		}
		resp.Data = &pb.ForgeAgentControlResponse_ForgeAgentControlExtraInfo{Pair: pairs}
	case pb.ForgeAgentControlResponse_FIRMWARE_UPGRADE:
		resp.Action = &pb.ForgeAgentControlResponse_FirmwareUpgrade_{
			FirmwareUpgrade: &pb.ForgeAgentControlResponse_FirmwareUpgrade{Task: action.firmware.proto()},
		}
		raw, err := machinemodel.Marshal(*action.firmware)
		if err != nil {
			return nil, internalf("%v", err)
		}
		resp.Data = &pb.ForgeAgentControlResponse_ForgeAgentControlExtraInfo{
			Pair: []*pb.ForgeAgentControlResponse_ForgeAgentControlExtraInfo_KeyValuePair{scoutPair("firmware_upgrade_task", string(raw))},
		}
	default:
		return nil, internalf("unsupported agent control action %s", action.kind)
	}
	return resp, nil
}

// scoutActionForDpuState is get_action_for_dpu_state
// (crates/rpc/src/model/machine/mod.rs:486).
func scoutActionForDpuState(state machinemodel.ManagedHostState, dpuID machinemodel.DpuMachineID) (scoutAction, error) {
	// ModelError::MissingDpu becomes CarbideError::MissingDpu, an Internal
	// status carrying its Display text.
	missingDpu := func() error {
		return status.Errorf(codes.Internal, "DPU %s is missing from host snapshot", dpuID)
	}
	if _, reprovisioning := machinemodel.DpuReprovisionStatesOf(state); reprovisioning {
		dpuState, ok := machinemodel.AsReprovisionState(state, dpuID)
		if !ok {
			return scoutAction{}, missingDpu()
		}
		switch st := dpuState.(type) {
		case machinemodel.ReprovisionStateBufferTime:
			return scoutRetry, nil
		case machinemodel.ReprovisionStateWaitingForNetworkInstall:
			return scoutDiscovery, nil
		case machinemodel.ReprovisionStateDpfStates:
			if _, ok := st.Substate.(machinemodel.DpfStateWaitingForReady); ok {
				return scoutDiscovery, nil
			}
		}
		return scoutNoop, nil
	}
	if init, ok := state.(machinemodel.ManagedHostStateDPUInit); ok {
		dpuState, ok := init.DpuStates.States[dpuID]
		if !ok {
			return scoutAction{}, missingDpu()
		}
		switch st := dpuState.(type) {
		case machinemodel.DpuInitStateInit:
			return scoutDiscovery, nil
		case machinemodel.DpuInitStateDpfStates:
			if _, ok := st.State.(machinemodel.DpfStateWaitingForReady); ok {
				return scoutDiscovery, nil
			}
		}
		return scoutNoop, nil
	}
	return scoutNoop, nil
}

// scoutPendingFirmwareTask returns the scout firmware upgrade a host is
// waiting on while its result is still outstanding: HostReprovision or
// Assigned/HostReprovision in WaitingForScoutUpgrade with `result: None`.
func scoutPendingFirmwareTask(state machinemodel.ManagedHostState) (machinemodel.HostReprovisionStateWaitingForScoutUpgrade, bool) {
	var reprovision machinemodel.HostReprovisionState
	switch st := state.(type) {
	case machinemodel.ManagedHostStateHostReprovision:
		reprovision = st.ReprovisionState
	case machinemodel.ManagedHostStateAssigned:
		if hr, ok := st.InstanceState.(machinemodel.InstanceStateHostReprovision); ok {
			reprovision = hr.ReprovisionState
		}
	}
	waiting, ok := reprovision.(machinemodel.HostReprovisionStateWaitingForScoutUpgrade)
	if !ok || waiting.Result != nil {
		return machinemodel.HostReprovisionStateWaitingForScoutUpgrade{}, false
	}
	return waiting, true
}

// scoutWithFirmwareDelivery returns state with its WaitingForScoutUpgrade
// replaced by waiting.
func scoutWithFirmwareDelivery(state machinemodel.ManagedHostState, waiting machinemodel.HostReprovisionStateWaitingForScoutUpgrade) machinemodel.ManagedHostState {
	switch st := state.(type) {
	case machinemodel.ManagedHostStateHostReprovision:
		st.ReprovisionState = waiting
		return st
	case machinemodel.ManagedHostStateAssigned:
		return machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateHostReprovision{ReprovisionState: waiting}}
	}
	return state
}

// scoutUsesDpaCommands reports the states whose action Core builds with
// svpc::process_scout_req.
func scoutUsesDpaCommands(state machinemodel.ManagedHostState) bool {
	switch st := state.(type) {
	case machinemodel.ManagedHostStateAssigned:
		_, ok := st.InstanceState.(machinemodel.InstanceStateWaitingForDpaToBeReady)
		return ok
	case machinemodel.ManagedHostStateRotatingNicLockdown:
		return true
	case machinemodel.ManagedHostStateDecommissioning:
		if d, ok := st.DecommissioningState.(machinemodel.DecommissioningStateDeconfiguringHost); ok {
			_, ok := d.DeconfiguringState.(machinemodel.DeconfiguringHostStateWaitForSuperNicLockdown)
			return ok
		}
	}
	return false
}

func scoutTimeOrEpoch(t *time.Time) time.Time {
	if t == nil {
		return time.Unix(0, 0).UTC() // chrono's DateTime::<Utc>::default()
	}
	return *t
}

// ForgeAgentControl is forge_agent_control (machine_scout.rs:167): tell the
// calling scout or DPU agent what to do, from the managed host's state.
func (s *Server) ForgeAgentControl(ctx context.Context, req *pb.ForgeAgentControlRequest) (*pb.ForgeAgentControlResponse, error) {
	authenticated, authErr := scoutAuthenticatedMachineID(ctx)
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	tx, err := s.scoutBegin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		action    scoutAction
		committed bool
	)
	if dpuID, err := machineID.AsDpu(); err == nil {
		action, err = s.scoutDpuAction(ctx, tx, machineID, dpuID)
		if err != nil {
			return nil, err
		}
	} else {
		action, committed, err = s.scoutHostAction(ctx, tx, machineID, authenticated, authErr)
		if err != nil {
			return nil, err
		}
	}
	if !committed {
		if err := scoutCommit(tx); err != nil {
			return nil, err
		}
	}
	return scoutResponse(action)
}

// scoutDpuAction is the DPU arm of forge_agent_control.
func (s *Server) scoutDpuAction(ctx context.Context, tx *sql.Tx, machineID machinemodel.MachineID, dpuID machinemodel.DpuMachineID) (scoutAction, error) {
	found, err := machinedb.FindDpuID(ctx, tx, dpuID)
	if err != nil {
		return scoutAction{}, machineStatus(err)
	}
	if !found {
		return scoutAction{}, notFound("machine", machineID.String())
	}
	state, err := machinedb.LookupHostStateByDpuMachineID(ctx, tx, dpuID)
	if err != nil {
		return scoutAction{}, machineStatus(err)
	}
	if state == nil {
		return scoutAction{}, notFound("machine", machineID.String())
	}
	return scoutActionForDpuState(state, dpuID)
}

// scoutHostAction is the host arm of forge_agent_control. committed reports
// that the transaction was already committed, as Core does before it builds
// SuperNIC commands.
func (s *Server) scoutHostAction(ctx context.Context, tx *sql.Tx, machineID machinemodel.MachineID, authenticated *machinemodel.MachineID, authErr error) (action scoutAction, committed bool, err error) {
	machine, err := loadMachine(ctx, tx, machineID, machinedb.MachineSearchConfig{})
	if err != nil {
		return scoutAction{}, false, err
	}
	hostID, err := machine.ID.AsHost()
	if err != nil {
		return scoutAction{}, false, internalf("invalid host machine: %s", err)
	}
	state := machine.State.Value
	firmware, pendingFirmware := scoutPendingFirmwareTask(state)
	// Firmware delivery writes history before the machine row; every other
	// poll only updates the contact column.
	if !pendingFirmware {
		if err := machinedb.UpdateScoutContactTime(ctx, tx, machineID); err != nil {
			return scoutAction{}, false, machineStatus(err)
		}
	}

	if pendingFirmware {
		action, err := s.scoutFirmwareAction(ctx, tx, machine, hostID, state, firmware)
		return action, false, err
	}
	if scoutUsesDpaCommands(state) {
		// Core commits here, then calls svpc::process_scout_req.
		if err := scoutCommit(tx); err != nil {
			return scoutAction{}, false, err
		}
		if !s.cfg.EwethersEnabled || !s.cfg.Scout.SvpcEnabled {
			return scoutNoop, true, nil
		}
		return scoutAction{}, true, unimplemented("ForgeAgentControl: SuperNIC (DPA) commands for a host in state %s (svpc::process_scout_req) are not ported", machinemodel.Display(state))
	}

	switch st := state.(type) {
	case machinemodel.ManagedHostStateNicFirmwareUpdating:
		if authErr != nil {
			return scoutAction{}, false, authErr
		}
		if authenticated == nil || *authenticated != machineID {
			return scoutAction{}, false, permissionDenied("NIC firmware actions require the authenticated host identity")
		}
		return scoutAction{}, false, unimplemented("ForgeAgentControl: NIC firmware operation delivery for a host in NicFirmwareUpdating (nic_firmware_operation::control_action) is not ported")

	case machinemodel.ManagedHostStateHostInit:
		switch st.MachineState.(type) {
		case machinemodel.MachineStateInit:
			return scoutRetry, false, nil
		case machinemodel.MachineStateWaitingForDiscovery:
			// A predicted host is not the real machine yet: it goes to
			// discovery, which promotes it. A stable host first waits
			// for its initial storage cleanup.
			if machine.Row.LastCleanupTime != nil || !hostID.MachineType().IsHost() {
				return scoutDiscovery, false, nil
			}
			return scoutRetry, false, nil
		}

	case machinemodel.ManagedHostStateValidation:
		validation, ok := st.ValidationState.(machinemodel.ValidationStateMachineValidation)
		if !ok {
			break
		}
		validating, ok := validation.MachineValidation.(machinemodel.MachineValidatingStateMachineValidating)
		if !ok {
			break
		}
		if !validating.IsEnabled {
			return scoutNoop, false, nil
		}
		run, err := machinedb.ScoutMarkValidationInProgressIfActive(ctx, tx, validating.ID)
		if err != nil {
			return scoutAction{}, false, machineStatus(err)
		}
		if run == nil {
			// The run is no longer active.
			return scoutNoop, false, nil
		}
		// `machine_validation.filter.unwrap_or_default().into()`
		filter := &pb.ForgeAgentControlResponse_MachineValidationFilter{}
		if f := run.Filter; f != nil {
			filter.Tags = f.Tags
			filter.AllowedTests = f.AllowedTests
			filter.RunUnverfiedTests = f.RunUnverfiedTests
			if f.Contexts != nil {
				filter.Contexts = &pb.StringList{Items: *f.Contexts}
			}
		}
		return scoutAction{
			kind: pb.ForgeAgentControlResponse_MACHINE_VALIDATION,
			validation: &pb.ForgeAgentControlResponse_MachineValidation{
				IsEnabled:    true,
				Context:      validating.Context,
				ValidationId: &pb.MachineValidationId{Value: validating.ID.String()},
				Filter:       filter,
			},
		}, false, nil

	case machinemodel.ManagedHostStateFailed:
		switch st.Details.Cause.(type) {
		case machinemodel.FailureCauseDiscovery:
			return scoutDiscovery, false, nil
		case machinemodel.FailureCauseNVMECleanFailed:
			return scoutCleanupAction(machine), false, nil
		}

	case machinemodel.ManagedHostStateMeasuring:
		if st.MeasuringState == machinemodel.MeasuringStateWaitingForMeasurements {
			return scoutMeasure, false, nil
		}

	case machinemodel.ManagedHostStateWaitingForCleanup:
		if _, ok := st.CleanupState.(machinemodel.CleanupStateHostCleanup); ok {
			return scoutCleanupAction(machine), false, nil
		}

	case machinemodel.ManagedHostStateBomValidating:
		if _, ok := st.BomValidatingState.(machinemodel.BomValidatingUpdatingInventory); ok {
			// Discovery is stale when it predates the current state.
			if scoutTimeOrEpoch(machine.Row.LastDiscoveryTime).Before(machine.CurrentVersion().Timestamp()) {
				return scoutDiscovery, false, nil
			}
			return scoutNoop, false, nil
		}
	}
	return scoutNoop, false, nil
}

// scoutCleanupAction is the WaitingForCleanup/HostCleanup and
// Failed/NVMECleanFailed arm: Noop when scout already cleaned the machine up
// after it entered the state, Reset otherwise.
func scoutCleanupAction(machine *machinemodel.Machine) scoutAction {
	if scoutTimeOrEpoch(machine.Row.LastCleanupTime).After(machine.State.Version.Timestamp()) {
		return scoutNoop
	}
	return scoutReset
}

// scoutFirmwareAction is the WaitingForScoutUpgrade arm with no result yet:
// hand scout the firmware upgrade task while its delivery or completion
// deadline has not passed, record the first delivery in the controller
// state, then update the contact time.
func (s *Server) scoutFirmwareAction(ctx context.Context, tx *sql.Tx, machine *machinemodel.Machine, hostID machinemodel.HostMachineID, state machinemodel.ManagedHostState, waiting machinemodel.HostReprovisionStateWaitingForScoutUpgrade) (scoutAction, error) {
	const pollQuery = "SELECT NOW()"
	var pollTime time.Time
	if err := tx.QueryRowContext(ctx, pollQuery).Scan(&pollTime); err != nil {
		return scoutAction{}, dbErr(err)
	}
	pollTime = pollTime.UTC()
	now := time.Now().UTC()
	startedAt := waiting.StartedAt
	deliveryDeadline := startedAt.Add(scoutFirmwareUpgradeDeliveryTimeout)
	inDeliveryWindow := func(t time.Time) bool { return t.After(startedAt) && !t.After(deliveryDeadline) }

	// The controller may not have observed the preceding poll yet.
	var contact *time.Time
	if last := machine.Row.LastScoutContactTime; last != nil && inDeliveryWindow(*last) {
		contact = last
	} else if inDeliveryWindow(pollTime) {
		contact = &pollTime
	}

	var activeDeadline time.Time
	switch {
	case waiting.DeliveredAt != nil:
		activeDeadline = waiting.Deadline
	case contact != nil:
		activeDeadline = waiting.Deadline.Add(contact.Sub(startedAt))
	default:
		activeDeadline = deliveryDeadline
	}

	action := scoutNoop
	var task scoutFirmwareUpgradeTask
	if err := machinemodel.Unmarshal([]byte(waiting.TaskJSON), &task); err == nil && !now.After(activeDeadline) {
		action = scoutAction{kind: pb.ForgeAgentControlResponse_FIRMWARE_UPGRADE, firmware: &task}
	}

	if waiting.DeliveredAt == nil && contact != nil {
		// Save delivery before a later retry overwrites the contact column.
		delivered := waiting
		delivered.DeliveredAt = contact
		delivered.Deadline = activeDeadline
		version := machine.State.Version
		applied, err := machinedb.TryUpdateControllerState(ctx, tx, hostID, version, version.Increment(), scoutWithFirmwareDelivery(state, delivered))
		if err != nil {
			return scoutAction{}, machineStatus(err)
		}
		if !applied {
			return scoutAction{}, status.Error(codes.Aborted, "scout firmware task state changed; retry poll")
		}
	}
	if err := machinedb.UpdateScoutContactTime(ctx, tx, machine.ID); err != nil {
		return scoutAction{}, machineStatus(err)
	}
	return action, nil
}
