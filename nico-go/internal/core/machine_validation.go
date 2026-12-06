package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The machine-validation RPCs scout calls during a validation run:
// crates/api-core/src/handlers/machine_validation.rs. The operator-facing
// ones are in machine_validation_admin.go.

// --- shared helpers -------------------------------------------------------------

// mvStatus maps an error of the machinedb machine-validation functions to
// the status Core returns for it: DatabaseError::InvalidArgument is
// InvalidArgument with the bare message, the rest goes through machineStatus.
func mvStatus(err error) error {
	if err == nil {
		return nil
	}
	var invalid *machinedb.MachineValidationInvalidArgumentError
	if errors.As(err, &invalid) {
		return invalidArg("%s", invalid.Message)
	}
	return machineStatus(err)
}

// mvAuthenticatedMachineID is auth::authenticated_machine_id
// (crates/api-core/src/auth.rs:95): the machine identity of the client
// certificate, nil when the caller has none.
func mvAuthenticatedMachineID(ctx context.Context) (*machinemodel.MachineID, error) {
	spiffe := callerFrom(ctx).SpiffeMachineID
	if spiffe == "" {
		return nil, nil
	}
	id, err := machinemodel.ParseMachineID(spiffe)
	if err != nil {
		return nil, permissionDenied("invalid authenticated machine identity: %s", err)
	}
	return &id, nil
}

// mvValidationID reads an optional MachineValidationId. In Core the id is
// parsed while the request is decoded, before the handler runs; here an
// unparsable id is InvalidArgument with the parse error.
func mvValidationID(id *pb.MachineValidationId) (*machinemodel.MachineValidationID, error) {
	if id == nil {
		return nil, nil
	}
	parsed, err := machinemodel.ParseMachineValidationID(id.GetValue())
	if err != nil {
		return nil, invalidArg("%s", err)
	}
	return &parsed, nil
}

// mvUUID is `uuid::Uuid::try_from(&rpc::common::Uuid)` followed by
// `CarbideError::from`: CarbideError::UuidConversionError. The uuid crate's
// own error text after the prefix is not reproduced.
func mvUUID(id *pb.UUID) (string, error) {
	parsed, ok := parseUUID(id.GetValue())
	if !ok {
		return "", invalidArg("uuid type conversion error: invalid UUID %q", id.GetValue())
	}
	return parsed, nil
}

func mvTimestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

// mvU32 is `i32::try_into::<u32>().unwrap_or(0)`.
func mvU32(v int32) uint32 {
	if v < 0 {
		return 0
	}
	return uint32(v)
}

// mvSeconds is `rpc::Duration::from(Duration::from_secs(v.try_into().unwrap_or(0)))`.
func mvSeconds(v int64) *durationpb.Duration {
	if v < 0 {
		v = 0
	}
	return &durationpb.Duration{Seconds: v}
}

// mvDenyOtherMachinesRuns is deny_other_machines_runs
// (machine_validation.rs:537): a machine caller may not touch a run owned
// by another machine. Callers without a machine identity are unrestricted;
// unknown ids are ignored.
func (s *Server) mvDenyOtherMachinesRuns(ctx context.Context, caller *machinemodel.MachineID, runIDs []machinemodel.MachineValidationID) error {
	if caller == nil {
		return nil
	}
	runs, err := machinedb.MachineValidationFindByIDs(ctx, s.db, runIDs)
	if err != nil {
		return mvStatus(err)
	}
	for _, run := range runs {
		if run.MachineID != *caller {
			return permissionDenied("machine identity does not own this machine validation run")
		}
	}
	return nil
}

// --- model to rpc (crates/rpc/src/model/machine_validation.rs) -----------------------

func mvRunToProto(run *machinedb.MachineValidationRun) *pb.MachineValidationRun {
	st := &pb.MachineValidationStatus{Total: mvU32(run.Total), CompletedTests: mvU32(run.Completed)}
	switch run.State {
	case machinedb.MachineValidationStateStarted:
		st.MachineValidationState = &pb.MachineValidationStatus_Started{Started: pb.MachineValidationStarted_Started}
	case machinedb.MachineValidationStateInProgress:
		st.MachineValidationState = &pb.MachineValidationStatus_InProgress{InProgress: pb.MachineValidationInProgress_InProgress}
	case machinedb.MachineValidationStateSuccess:
		st.MachineValidationState = &pb.MachineValidationStatus_Completed{Completed: pb.MachineValidationCompleted_Success}
	case machinedb.MachineValidationStateSkipped:
		st.MachineValidationState = &pb.MachineValidationStatus_Completed{Completed: pb.MachineValidationCompleted_Skipped}
	case machinedb.MachineValidationStateFailed:
		st.MachineValidationState = &pb.MachineValidationStatus_Completed{Completed: pb.MachineValidationCompleted_Failed}
	}
	// start_time is `unwrap_or_default()`: the Unix epoch when unset.
	start := timestamppb.New(time.Unix(0, 0))
	if run.StartTime != nil {
		start = timestamppb.New(*run.StartTime)
	}
	return &pb.MachineValidationRun{
		ValidationId:       &pb.MachineValidationId{Value: run.ID.String()},
		Name:               run.Name,
		StartTime:          start,
		EndTime:            mvTimestamp(run.EndTime),
		Context:            run.Context,
		MachineId:          &pb.MachineId{Id: run.MachineID.String()},
		Status:             st,
		DurationToComplete: mvSeconds(run.DurationToComplete),
		LastHeartbeatAt:    mvTimestamp(run.LastHeartbeatAt),
	}
}

func mvPluginToProto(p *machinedb.MachineValidationPlugin) *pb.MachineValidationPlugin {
	if p == nil {
		return nil
	}
	return &pb.MachineValidationPlugin{
		Type:                   p.PluginType,
		ContainerPluginAdapter: p.ContainerPluginAdapter,
		Image:                  p.Image,
		Entrypoint:             p.Entrypoint,
		ParametersJson:         p.ParametersJSON,
		Privileged:             p.Privileged,
		HostAccessFull:         p.HostAccessFull,
	}
}

func mvPluginFromProto(p *pb.MachineValidationPlugin) *machinedb.MachineValidationPlugin {
	if p == nil {
		return nil
	}
	pluginType := p.GetType()
	if pluginType == "" {
		pluginType = machinedb.MachineValidationPluginContainerType
	}
	return &machinedb.MachineValidationPlugin{
		PluginType:             pluginType,
		ContainerPluginAdapter: p.ContainerPluginAdapter,
		Image:                  p.GetImage(),
		Entrypoint:             p.GetEntrypoint(),
		ParametersJSON:         p.GetParametersJson(),
		Privileged:             p.GetPrivileged(),
		HostAccessFull:         p.GetHostAccessFull(),
	}
}

func mvRunItemToProto(item *machinedb.MachineValidationRunItem) *pb.MachineValidationRunItem {
	out := &pb.MachineValidationRunItem{
		RunItemId:              &pb.UUID{Value: item.ID},
		ValidationId:           &pb.MachineValidationId{Value: item.RunID.String()},
		TestId:                 item.TestID,
		TestVersion:            item.TestVersion,
		DisplayName:            item.DisplayName,
		Context:                item.Context,
		Component:              item.Component,
		State:                  item.State,
		OrderIndex:             mvU32(item.OrderIndex),
		Attempt:                mvU32(item.Attempt),
		MaxAttempts:            mvU32(item.MaxAttempts),
		Timeout:                mvSeconds(item.TimeoutSeconds),
		StartedAt:              mvTimestamp(item.StartedAt),
		EndedAt:                mvTimestamp(item.EndedAt),
		LastHeartbeatAt:        mvTimestamp(item.LastHeartbeatAt),
		SkipReason:             item.SkipReason,
		FailureReason:          item.FailureReason,
		Plugin:                 mvPluginToProto(item.Plugin),
		PluginFullHostApproved: item.PluginFullHostApproved,
	}
	if item.CurrentAttemptID != nil {
		out.CurrentAttemptId = &pb.UUID{Value: *item.CurrentAttemptID}
	}
	return out
}

// mvDisplayTime is chrono's `DateTime<Utc>::to_string()`:
// `2026-01-02 03:04:05.123456 UTC` with 0, 3, 6 or 9 fractional digits.
func mvDisplayTime(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02 15:04:05")
	switch ns := t.Nanosecond(); {
	case ns == 0:
	case ns%1_000_000 == 0:
		out += fmt.Sprintf(".%03d", ns/1_000_000)
	case ns%1_000 == 0:
		out += fmt.Sprintf(".%06d", ns/1_000)
	default:
		out += fmt.Sprintf(".%09d", ns)
	}
	return out + " UTC"
}

func mvTestToProto(t *machinedb.MachineValidationTest) *pb.MachineValidationTest {
	out := &pb.MachineValidationTest{
		TestId:             t.TestID,
		Name:               t.Name,
		Description:        t.Description,
		Contexts:           t.Contexts,
		ImgName:            t.ImgName,
		ExecuteInHost:      t.ExecuteInHost,
		ContainerArg:       t.ContainerArg,
		Command:            t.Command,
		Args:               t.Args,
		ExtraOutputFile:    t.ExtraOutputFile,
		ExtraErrFile:       t.ExtraErrFile,
		ExternalConfigFile: t.ExternalConfigFile,
		PreCondition:       t.PreCondition,
		Timeout:            t.Timeout,
		Version:            t.Version.VersionString(),
		SupportedPlatforms: t.SupportedPlatforms,
		ModifiedBy:         t.ModifiedBy,
		Verified:           t.Verified,
		ReadOnly:           t.ReadOnly,
		Components:         t.Components,
		LastModifiedAt:     mvDisplayTime(t.LastModifiedAt),
		IsEnabled:          t.IsEnabled,
		Plugin:             mvPluginToProto(t.Plugin),
		FullHostApproved:   t.FullHostApproved,
	}
	if t.CustomTags != nil {
		out.CustomTags = *t.CustomTags
	}
	return out
}

// mvTestFromProto is `TryFrom<rpc::MachineValidationTest> for
// MachineValidationTest`.
func mvTestFromProto(t *pb.MachineValidationTest) (machinedb.MachineValidationTest, error) {
	version, err := configversion.Parse(t.GetVersion())
	if err != nil {
		return machinedb.MachineValidationTest{}, invalidArg("version string %s is not valid", t.GetVersion())
	}
	out := machinedb.MachineValidationTest{
		TestID:             t.GetTestId(),
		Name:               t.GetName(),
		Description:        t.Description,
		Contexts:           t.GetContexts(),
		ImgName:            t.ImgName,
		ExecuteInHost:      t.ExecuteInHost,
		ContainerArg:       t.ContainerArg,
		Command:            t.GetCommand(),
		Args:               t.GetArgs(),
		ExtraOutputFile:    t.ExtraOutputFile,
		ExtraErrFile:       t.ExtraErrFile,
		ExternalConfigFile: t.ExternalConfigFile,
		PreCondition:       t.PreCondition,
		Timeout:            t.Timeout,
		Version:            version,
		SupportedPlatforms: t.GetSupportedPlatforms(),
		ModifiedBy:         t.GetModifiedBy(),
		Verified:           t.GetVerified(),
		ReadOnly:           t.GetReadOnly(),
		Components:         t.GetComponents(),
		LastModifiedAt:     time.Now().UTC(),
		IsEnabled:          t.GetIsEnabled(),
		Plugin:             mvPluginFromProto(t.GetPlugin()),
		FullHostApproved:   t.GetFullHostApproved(),
	}
	if len(t.GetCustomTags()) > 0 {
		tags := t.GetCustomTags()
		out.CustomTags = &tags
	}
	return out, nil
}

// --- MachineValidationCompleted ---------------------------------------------------

// mvFailedCompletionAlertID is
// MachineValidationFailureCause::FailedValidationTestCompletion.health_alert_id()
// (crates/api-core/src/machine_validation/mod.rs:66).
const mvFailedCompletionAlertID = "FailedValidationTestCompletion"

// mvPreventAllocations is HealthAlertClassification::prevent_allocations().
const mvPreventAllocations = "PreventAllocations"

// MachineValidationCompleted is mark_machine_validation_complete
// (machine_validation.rs:71): scout reports that a validation run finished.
// Core also emits a completion metric event after the commit; that
// instrumentation is not ported.
func (s *Server) MachineValidationCompleted(ctx context.Context, req *pb.MachineValidationCompletedRequest) (*pb.MachineValidationCompletedResponse, error) {
	caller, err := mvAuthenticatedMachineID(ctx)
	if err != nil {
		return nil, err
	}

	// Extract and check
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if caller != nil && *caller != machineID {
		return nil, permissionDenied("machine identity does not match the requested machine")
	}

	// Extract and check UUID
	validationIDPtr, err := mvValidationID(req.GetValidationId())
	if err != nil {
		return nil, err
	}
	if validationIDPtr == nil {
		return nil, missingArgument("validation id")
	}
	validationID := *validationIDPtr

	err = s.inTx(ctx, func(tx *sql.Tx) error {
		machine, err := machinedb.FindByValidationID(ctx, tx, validationID)
		if err != nil {
			return mvStatus(err)
		}
		if machine == nil {
			return invalidArg("wrong validation ID")
		}
		if machine.ID != machineID {
			return invalidArg("validation ID does not belong to provided machine ID")
		}

		state := machinedb.MachineValidationStateSuccess
		machineValidationError := req.MachineValidationError
		if machineValidationError != nil {
			state = machinedb.MachineValidationStateFailed
		}

		validationResultError, err := machinedb.MachineValidationValidateCurrentContext(ctx, tx, validationID)
		if err != nil {
			return mvStatus(err)
		}
		if validationResultError != nil {
			state = machinedb.MachineValidationStateFailed
		}

		applied, err := machinedb.MachineValidationMarkComplete(ctx, tx, machineID, validationID, state)
		if err != nil {
			return mvStatus(err)
		}
		if !applied {
			// machine validation completion ignored because run is no longer active
			return nil
		}

		if machineValidationError != nil {
			if err := machinedb.UpdateFailureDetails(ctx, tx, machineID, machinemodel.FailureDetails{
				Cause:    machinemodel.FailureCauseMachineValidation{Err: *machineValidationError},
				FailedAt: time.Now().UTC(),
				Source:   machinemodel.FailureSourceScout{},
			}); err != nil {
				return mvStatus(err)
			}

			// Update the Machine validation health report to include that the
			// validation failed
			report := machinedb.MachineValidationHealthReport(machine)
			now := time.Now().UTC()
			report.ObservedAt = &now
			since := time.Now().UTC()
			report.Alerts = append(report.Alerts, machinemodel.HealthProbeAlert{
				ID:              mvFailedCompletionAlertID,
				InAlertSince:    &since,
				Message:         "Validation test failed to run to completion:\n" + *machineValidationError,
				Classifications: []string{mvPreventAllocations},
			})
			if err := machinedb.MachineValidationUpdateHealthReport(ctx, tx, machine.ID, report); err != nil {
				return mvStatus(err)
			}
		}

		if validationResultError != nil {
			if err := machinedb.UpdateFailureDetails(ctx, tx, machineID, machinemodel.FailureDetails{
				Cause:    machinemodel.FailureCauseMachineValidation{Err: *validationResultError},
				FailedAt: time.Now().UTC(),
				Source:   machinemodel.FailureSourceScout{},
			}); err != nil {
				return mvStatus(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.MachineValidationCompletedResponse{}, nil
}

// --- PersistValidationResult ------------------------------------------------------

// mvResultFromProto is `TryFrom<rpc::MachineValidationResult> for
// MachineValidationResult`.
func mvResultFromProto(r *pb.MachineValidationResult) (*machinedb.MachineValidationResult, error) {
	validationID, err := mvValidationID(r.GetValidationId())
	if err != nil {
		return nil, err
	}
	if validationID == nil {
		return nil, invalidArg("argument validation_id is missing")
	}
	at := func(ts *timestamppb.Timestamp) time.Time {
		if ts == nil {
			return time.Now().UTC()
		}
		return ts.AsTime()
	}
	return &machinedb.MachineValidationResult{
		ValidationID: *validationID,
		Command:      r.GetCommand(),
		Name:         r.GetName(),
		Description:  r.GetDescription(),
		Args:         r.GetArgs(),
		Context:      r.GetContext(),
		Stdout:       r.GetStdOut(),
		Stderr:       r.GetStdErr(),
		ExitCode:     r.GetExitCode(),
		StartTime:    at(r.GetStartTime()),
		EndTime:      at(r.GetEndTime()),
		TestID:       r.TestId,
	}, nil
}

// PersistValidationResult is persist_validation_result
// (machine_validation.rs:259): scout reports the result of one test.
func (s *Server) PersistValidationResult(ctx context.Context, req *pb.MachineValidationResultPostRequest) (*emptypb.Empty, error) {
	caller, err := mvAuthenticatedMachineID(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetResult() == nil {
		return nil, invalidArg("validation result")
	}
	result, err := mvResultFromProto(req.GetResult())
	if err != nil {
		return nil, err
	}

	err = s.inTx(ctx, func(tx *sql.Tx) error {
		machine, err := machinedb.FindByValidationID(ctx, tx, result.ValidationID)
		if err != nil {
			return mvStatus(err)
		}
		if machine == nil {
			return invalidArg("wrong validation ID")
		}
		if caller != nil && *caller != machine.ID {
			return permissionDenied("machine identity does not own this machine validation run")
		}
		// Acquire the parent-run lock before record_result() touches run-item rows.
		// Heartbeats and stale-attempt reconciliation use the same parent-run ->
		// run-item order. Successful results also serialize with the trigger that
		// increments the parent run's completed count.
		run, err := machinedb.MachineValidationLockByIDNoKeyUpdate(ctx, tx, result.ValidationID)
		if err != nil {
			return mvStatus(err)
		}
		if run == nil {
			return internalf("validation id %s was found via machine lookup but not by primary key", result.ValidationID)
		}
		if !machinedb.MachineValidationIsActive(run) {
			// machine validation result ignored because run is no longer active
			return nil
		}

		// Check state
		validation, ok := machine.State.Value.(machinemodel.ManagedHostStateValidation)
		if !ok {
			return invalidArg("wrong host machine state")
		}
		if _, ok := validation.ValidationState.(machinemodel.ValidationStateMachineValidation); !ok {
			return invalidArg("wrong host machine state")
		}

		// Keep the durable run-item/attempt write ahead of the legacy projections.
		// A false return means this report is a replay of an already-terminal attempt.
		firstTerminalReport, err := machinedb.MachineValidationRecordResult(ctx, tx, result)
		if err != nil {
			return mvStatus(err)
		}
		if !firstTerminalReport {
			// machine validation result ignored because attempt was already terminal
			return nil
		}

		// Update the Machine validation health report based on the result
		report := machinedb.MachineValidationHealthReport(machine)
		now := time.Now().UTC()
		report.ObservedAt = &now
		if result.ExitCode != 0 {
			since := time.Now().UTC()
			target := result.Name
			report.Alerts = append(report.Alerts, machinemodel.HealthProbeAlert{
				ID:              "FailedValidationTest",
				Target:          &target,
				InAlertSince:    &since,
				Message:         fmt.Sprintf("Failed validation test:\nName:%s\nCommand:%s\nArgs:%s", result.Name, result.Command, result.Args),
				Classifications: []string{mvPreventAllocations},
			})
		}
		if err := machinedb.MachineValidationUpdateHealthReport(ctx, tx, machine.ID, report); err != nil {
			return mvStatus(err)
		}

		return mvStatus(machinedb.MachineValidationCreateResult(ctx, tx, *result))
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// --- GetMachineValidationExternalConfig -------------------------------------------

func mvExternalConfigToProto(c *machinedb.MachineValidationExternalConfig) *pb.MachineValidationExternalConfig {
	return &pb.MachineValidationExternalConfig{
		Name:        c.Name,
		Config:      c.Config,
		Description: &c.Description,
		Version:     fmt.Sprintf("%d", c.Version.VersionNr()),
		Timestamp:   timestamppb.New(c.Version.Timestamp()),
	}
}

// GetMachineValidationExternalConfig is get_machine_validation_external_config
// (machine_validation.rs:449).
func (s *Server) GetMachineValidationExternalConfig(ctx context.Context, req *pb.GetMachineValidationExternalConfigRequest) (*pb.GetMachineValidationExternalConfigResponse, error) {
	config, err := machinedb.MachineValidationFindConfigByName(ctx, s.db, req.GetName())
	if err != nil {
		return nil, mvStatus(err)
	}
	return &pb.GetMachineValidationExternalConfigResponse{Config: mvExternalConfigToProto(config)}, nil
}

// --- run items ----------------------------------------------------------------------

// FindMachineValidationRunItemIds is find_machine_validation_run_item_ids
// (machine_validation.rs:560).
func (s *Server) FindMachineValidationRunItemIds(ctx context.Context, req *pb.MachineValidationRunItemSearchFilter) (*pb.MachineValidationRunItemIdList, error) {
	caller, err := mvAuthenticatedMachineID(ctx)
	if err != nil {
		return nil, err
	}
	validationID, err := mvValidationID(req.GetValidationId())
	if err != nil {
		return nil, err
	}
	if validationID == nil {
		return nil, missingArgument("validation id")
	}
	if err := s.mvDenyOtherMachinesRuns(ctx, caller, []machinemodel.MachineValidationID{*validationID}); err != nil {
		return nil, err
	}
	ids, err := machinedb.MachineValidationFindRunItemIDsByRunID(ctx, s.db, *validationID)
	if err != nil {
		return nil, mvStatus(err)
	}
	out := &pb.MachineValidationRunItemIdList{}
	for _, id := range ids {
		out.RunItemIds = append(out.RunItemIds, &pb.UUID{Value: id})
	}
	return out, nil
}

// FindMachineValidationRunItemsByIds is
// find_machine_validation_run_items_by_ids (machine_validation.rs:590).
func (s *Server) FindMachineValidationRunItemsByIds(ctx context.Context, req *pb.MachineValidationRunItemsByIdsRequest) (*pb.MachineValidationRunItemList, error) {
	caller, err := mvAuthenticatedMachineID(ctx)
	if err != nil {
		return nil, err
	}
	maxFindByIDs := s.cfg.MachineValidation.mvMaxFindByIDs()
	if len(req.GetRunItemIds()) > maxFindByIDs {
		return nil, invalidArg("no more than %d run_item_ids can be accepted", maxFindByIDs)
	} else if len(req.GetRunItemIds()) == 0 {
		return nil, invalidArg("at least one run_item_id must be provided")
	}
	ids := make([]string, 0, len(req.GetRunItemIds()))
	for _, id := range req.GetRunItemIds() {
		parsed, err := mvUUID(id)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}

	items, err := machinedb.MachineValidationFindRunItemsByIDs(ctx, s.db, ids)
	if err != nil {
		return nil, mvStatus(err)
	}
	runIDs := make([]machinemodel.MachineValidationID, 0, len(items))
	for i := range items {
		runIDs = append(runIDs, items[i].RunID)
	}
	if err := s.mvDenyOtherMachinesRuns(ctx, caller, runIDs); err != nil {
		return nil, err
	}
	out := &pb.MachineValidationRunItemList{}
	for i := range items {
		out.RunItems = append(out.RunItems, mvRunItemToProto(&items[i]))
	}
	return out, nil
}

// --- AppendMachineValidationAttemptLog --------------------------------------------

// AppendMachineValidationAttemptLog is append_machine_validation_attempt_log
// (machine_validation.rs:683).
func (s *Server) AppendMachineValidationAttemptLog(ctx context.Context, req *pb.MachineValidationAttemptLogAppendRequest) (*pb.MachineValidationAttemptLogAppendResponse, error) {
	callerMachineID := callerFrom(ctx).SpiffeMachineID
	if callerMachineID == "" {
		return nil, status.Error(codes.Unauthenticated, "machine identity is required to append attempt logs")
	}
	if req.GetAttemptId() == nil {
		return nil, missingArgument("attempt id")
	}
	attemptID, err := mvUUID(req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	if req.GetSequence() > math.MaxInt32 {
		return nil, invalidArg("machine validation attempt log sequence is too large")
	}
	sequence := int32(req.GetSequence())
	var stream string
	switch req.GetStream() {
	case pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_STDOUT:
		stream = "stdout"
	case pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_STDERR:
		stream = "stderr"
	case pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_UNSPECIFIED:
		return nil, invalidArg("machine validation attempt log stream must be stdout or stderr")
	default:
		return nil, invalidArg("machine validation attempt log stream is invalid")
	}

	logConfig := s.cfg.MachineValidation.mvAttemptLogs()
	if !logConfig.Enabled {
		return &pb.MachineValidationAttemptLogAppendResponse{Accepted: false, Truncated: false}, nil
	}
	if msg := logConfig.mvValidate(); msg != "" {
		return nil, failedPrecondition("%s", msg)
	}

	attemptMachineID, found, err := machinedb.MachineValidationFindAttemptMachineID(ctx, s.db, attemptID)
	if err != nil {
		return nil, mvStatus(err)
	}
	if !found {
		return nil, status.Error(codes.NotFound, "machine validation attempt not found")
	}
	if callerMachineID != attemptMachineID {
		return nil, permissionDenied("machine identity does not own this machine validation attempt")
	}

	var result machinedb.MachineValidationAppendLogResult
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = machinedb.MachineValidationAppendAttemptLogChunk(ctx, tx, attemptID, sequence, stream, req.GetContent(),
			logConfig.MaxChunkBytes, logConfig.MaxAttemptBytes)
		return mvStatus(err)
	})
	if err != nil {
		return nil, err
	}
	switch result {
	case machinedb.MachineValidationAppendLogAccepted:
		return &pb.MachineValidationAttemptLogAppendResponse{Accepted: true, Truncated: false}, nil
	case machinedb.MachineValidationAppendLogTruncated:
		return &pb.MachineValidationAttemptLogAppendResponse{Accepted: false, Truncated: true}, nil
	}
	return &pb.MachineValidationAttemptLogAppendResponse{Accepted: false, Truncated: false}, nil
}

// --- HeartbeatMachineValidationRun ------------------------------------------------

// mvPluginValidationUnported answers for validate_machine_validation_plugin
// (machine_validation.rs:1185), which checks a plugin against the site
// policy and its container adapter (crates/machine-validation-adapters).
// Neither is ported.
func mvPluginValidationUnported(rpc string) error {
	return unimplemented("%s: machine validation plugin policy validation (validate_machine_validation_plugin, machine-validation-adapters) is not ported", rpc)
}

// HeartbeatMachineValidationRun is heartbeat_machine_validation_run
// (machine_validation.rs:882).
func (s *Server) HeartbeatMachineValidationRun(ctx context.Context, req *pb.MachineValidationHeartbeatRequest) (*pb.MachineValidationHeartbeatResponse, error) {
	caller, err := mvAuthenticatedMachineID(ctx)
	if err != nil {
		return nil, err
	}
	validationIDPtr, err := mvValidationID(req.GetValidationId())
	if err != nil {
		return nil, err
	}
	if validationIDPtr == nil {
		return nil, missingArgument("validation id")
	}
	validationID := *validationIDPtr
	if err := s.mvDenyOtherMachinesRuns(ctx, caller, []machinemodel.MachineValidationID{validationID}); err != nil {
		return nil, err
	}

	var testID, runItemID, attemptID *string
	switch target := req.GetTarget().(type) {
	case *pb.MachineValidationHeartbeatRequest_RunItemId:
		id, err := mvUUID(target.RunItemId)
		if err != nil {
			return nil, err
		}
		runItemID = &id
	case *pb.MachineValidationHeartbeatRequest_AttemptId:
		id, err := mvUUID(target.AttemptId)
		if err != nil {
			return nil, err
		}
		attemptID = &id
	case *pb.MachineValidationHeartbeatRequest_TestId:
		testID = &target.TestId
	case *pb.MachineValidationHeartbeatRequest_PluginLaunchTestId:
		snapshot, err := machinedb.MachineValidationFindActivePluginLaunchSnapshot(ctx, s.db, validationID, target.PluginLaunchTestId)
		if err != nil {
			return nil, mvStatus(err)
		}
		if snapshot == nil {
			return &pb.MachineValidationHeartbeatResponse{Accepted: false, PluginLaunchAuthorized: false}, nil
		}
		if snapshot.Plugin.HostAccessFull && !snapshot.FullHostApproved {
			return nil, failedPrecondition("plugin full-host access is not approved for this revision")
		}
		return nil, mvPluginValidationUnported("HeartbeatMachineValidationRun with plugin_launch_test_id")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, internalf("Database error: %v", err)
	}
	accepted, err := machinedb.MachineValidationRecordHeartbeat(ctx, tx, validationID, runItemID, attemptID, testID, time.Now().UTC())
	if err != nil {
		_ = tx.Rollback()
		return nil, mvStatus(err)
	}
	if accepted {
		if err := tx.Commit(); err != nil {
			return nil, internalf("Failed to commit transaction: %v", err)
		}
	} else if err := tx.Rollback(); err != nil {
		return nil, internalf("Failed to rollback transaction: %v", err)
	}
	return &pb.MachineValidationHeartbeatResponse{Accepted: accepted, PluginLaunchAuthorized: false}, nil
}

// --- GetMachineValidationTests ----------------------------------------------------

// GetMachineValidationTests is get_machine_validation_tests
// (machine_validation.rs:1471).
func (s *Server) GetMachineValidationTests(ctx context.Context, req *pb.MachineValidationTestsGetRequest) (*pb.MachineValidationTestsGetResponse, error) {
	tests, err := machinedb.MachineValidationFindTests(ctx, s.db, machinedb.MachineValidationTestsGetRequest{
		SupportedPlatforms: req.GetSupportedPlatforms(),
		Contexts:           req.GetContexts(),
		TestID:             req.TestId,
		ReadOnly:           req.ReadOnly,
		CustomTags:         req.GetCustomTags(),
		Version:            req.Version,
		IsEnabled:          req.IsEnabled,
		Verified:           req.Verified,
	})
	if err != nil {
		return nil, mvStatus(err)
	}
	out := &pb.MachineValidationTestsGetResponse{}
	for i := range tests {
		out.Tests = append(out.Tests, mvTestToProto(&tests[i]))
	}
	return out, nil
}

// --- UpdateMachineValidationRun ---------------------------------------------------

// UpdateMachineValidationRun is update_machine_validation_run
// (machine_validation.rs:1657): scout reports the tests it selected.
func (s *Server) UpdateMachineValidationRun(ctx context.Context, req *pb.MachineValidationRunRequest) (*pb.MachineValidationRunResponse, error) {
	caller, err := mvAuthenticatedMachineID(ctx)
	if err != nil {
		return nil, err
	}
	validationIDPtr, err := mvValidationID(req.GetValidationId())
	if err != nil {
		return nil, err
	}
	if validationIDPtr == nil {
		return nil, missingArgument("validation id")
	}
	validationID := *validationIDPtr
	if err := s.mvDenyOtherMachinesRuns(ctx, caller, []machinemodel.MachineValidationID{validationID}); err != nil {
		return nil, err
	}

	err = s.inTx(ctx, func(tx *sql.Tx) error {
		selectedTests := make([]machinedb.MachineValidationTest, 0, len(req.GetSelectedTests()))
		for _, t := range req.GetSelectedTests() {
			test, err := mvTestFromProto(t)
			if err != nil {
				return err
			}
			selectedTests = append(selectedTests, test)
		}
		if req.GetTotal() > math.MaxInt32 {
			return invalidArg("total")
		}
		total := int32(req.GetTotal())
		if len(selectedTests) > 0 && int(total) != len(selectedTests) {
			return invalidArg("total must match selected_tests length")
		}

		if err := machinedb.MachineValidationUpdateRun(ctx, tx, validationID, total, req.GetDurationToComplete().GetSeconds()); err != nil {
			return mvStatus(err)
		}

		if len(selectedTests) > 0 {
			run, err := machinedb.MachineValidationFindByID(ctx, tx, validationID)
			if err != nil {
				return mvStatus(err)
			}
			runContext := ""
			if run.Context != nil {
				runContext = *run.Context
			}
			if err := machinedb.MachineValidationMaterializeRunPlan(ctx, tx, validationID, runContext, selectedTests); err != nil {
				return mvStatus(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.MachineValidationRunResponse{Message: "Success"}, nil
}
