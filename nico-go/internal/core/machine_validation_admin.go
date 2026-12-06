package core

import (
	"context"
	"database/sql"
	"math"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The operator-facing machine-validation RPCs of
// crates/api-core/src/handlers/machine_validation.rs.

// mvMutationDisabled is machine_validation_mutation_disabled_status. Core's
// MACHINE_VALIDATION_MUTATION_NOOP is true: the definition mutations below
// reject before they write.
func mvMutationDisabled() error {
	return failedPrecondition("machine validation definition mutations are disabled until add/update paths are hardened")
}

const mvMaxPluginTimeoutSeconds int64 = 24 * 60 * 60

// GetMachineValidationResults is get_machine_validation_results
// (machine_validation.rs:393).
func (s *Server) GetMachineValidationResults(ctx context.Context, req *pb.MachineValidationGetRequest) (*pb.MachineValidationResultList, error) {
	var machineID *machinemodel.MachineID
	if req.GetMachineId() != nil {
		id, err := convertMachineID(req.GetMachineId())
		if err != nil {
			return nil, err
		}
		machineID = &id
	}
	validationID, err := mvValidationID(req.GetValidationId())
	if err != nil {
		return nil, err
	}
	if validationID == nil && machineID == nil {
		return nil, missingArgument("validation id or machine id is required")
	}

	var results []machinedb.MachineValidationResult
	if machineID != nil {
		all, err := machinedb.MachineValidationFindResultsByMachineID(ctx, s.db, *machineID, req.GetIncludeHistory())
		if err != nil {
			return nil, mvStatus(err)
		}
		for _, r := range all {
			if validationID == nil || r.ValidationID == *validationID {
				results = append(results, r)
			}
		}
	} else {
		if results, err = machinedb.MachineValidationFindResultsByValidationID(ctx, s.db, *validationID); err != nil {
			return nil, mvStatus(err)
		}
	}

	out := &pb.MachineValidationResultList{}
	for _, r := range results {
		out.Results = append(out.Results, &pb.MachineValidationResult{
			ValidationId: &pb.MachineValidationId{Value: r.ValidationID.String()},
			Command:      r.Command,
			Args:         r.Args,
			StdOut:       r.Stdout,
			StdErr:       r.Stderr,
			Name:         r.Name,
			Description:  r.Description,
			Context:      r.Context,
			ExitCode:     r.ExitCode,
			StartTime:    timestamppb.New(r.StartTime),
			EndTime:      timestamppb.New(r.EndTime),
			TestId:       r.TestID,
		})
	}
	return out, nil
}

// AddUpdateMachineValidationExternalConfig is
// add_update_machine_validation_external_config (machine_validation.rs:470),
// which Core rejects while its mutation no-op guard is set.
func (s *Server) AddUpdateMachineValidationExternalConfig(ctx context.Context, req *pb.AddUpdateMachineValidationExternalConfigRequest) (*emptypb.Empty, error) {
	return nil, mvMutationDisabled()
}

// GetMachineValidationRuns is get_machine_validation_runs
// (machine_validation.rs:497).
func (s *Server) GetMachineValidationRuns(ctx context.Context, req *pb.MachineValidationRunListGetRequest) (*pb.MachineValidationRunList, error) {
	var (
		runs []*machinedb.MachineValidationRun
		err  error
	)
	if req.GetMachineId() != nil {
		machineID, err := convertMachineID(req.GetMachineId())
		if err != nil {
			return nil, err
		}
		if runs, err = machinedb.MachineValidationFind(ctx, s.db, machineID, req.GetIncludeHistory()); err != nil {
			return nil, mvStatus(err)
		}
	} else if runs, err = machinedb.MachineValidationFindAll(ctx, s.db); err != nil {
		return nil, mvStatus(err)
	}
	out := &pb.MachineValidationRunList{}
	for _, run := range runs {
		out.Runs = append(out.Runs, mvRunToProto(run))
	}
	return out, nil
}

func mvAttemptToProto(a *machinedb.MachineValidationAttempt) *pb.MachineValidationAttempt {
	return &pb.MachineValidationAttempt{
		AttemptId:             &pb.UUID{Value: a.ID},
		RunItemId:             &pb.UUID{Value: a.RunItemID},
		AttemptNumber:         mvU32(a.AttemptNumber),
		State:                 a.State,
		Command:               a.Command,
		Args:                  a.Args,
		ContainerImage:        a.ContainerImage,
		ExecuteInHost:         a.ExecuteInHost,
		ExitCode:              a.ExitCode,
		FailureClassification: a.FailureClassification,
		StartedAt:             mvTimestamp(a.StartedAt),
		EndedAt:               mvTimestamp(a.EndedAt),
		LastHeartbeatAt:       mvTimestamp(a.LastHeartbeatAt),
		StdoutSummary:         a.StdoutSummary,
		StderrSummary:         a.StderrSummary,
	}
}

// GetMachineValidationAttempt is get_machine_validation_attempt
// (machine_validation.rs:637).
func (s *Server) GetMachineValidationAttempt(ctx context.Context, req *pb.MachineValidationAttemptGetRequest) (*pb.MachineValidationAttempt, error) {
	if req.GetAttemptId() == nil {
		return nil, missingArgument("attempt id")
	}
	attemptID, err := mvUUID(req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	attempt, err := machinedb.MachineValidationFindAttemptByID(ctx, s.db, attemptID)
	if err != nil {
		return nil, mvStatus(err)
	}
	return mvAttemptToProto(attempt), nil
}

// FindMachineValidationAttempts is find_machine_validation_attempts
// (machine_validation.rs:660).
func (s *Server) FindMachineValidationAttempts(ctx context.Context, req *pb.MachineValidationAttemptSearchFilter) (*pb.MachineValidationAttemptList, error) {
	if req.GetRunItemId() == nil {
		return nil, missingArgument("run item id")
	}
	runItemID, err := mvUUID(req.GetRunItemId())
	if err != nil {
		return nil, err
	}
	attempts, err := machinedb.MachineValidationFindAttemptsByRunItemID(ctx, s.db, runItemID)
	if err != nil {
		return nil, mvStatus(err)
	}
	out := &pb.MachineValidationAttemptList{}
	for i := range attempts {
		out.Attempts = append(out.Attempts, mvAttemptToProto(&attempts[i]))
	}
	return out, nil
}

// GetMachineValidationAttemptLogs is get_machine_validation_attempt_logs
// (machine_validation.rs:790).
func (s *Server) GetMachineValidationAttemptLogs(ctx context.Context, req *pb.MachineValidationAttemptLogGetRequest) (*pb.MachineValidationAttemptLogList, error) {
	const (
		defaultLogPageSize uint32 = 100
		maxLogPageSize     uint32 = 100
	)
	caller := callerFrom(ctx)
	if !caller.HasAuthContext {
		return nil, status.Error(codes.Unauthenticated, "authentication is required to read attempt logs")
	}
	if caller.SpiffeMachineID == "" && !caller.ExternalUser {
		return nil, permissionDenied("only a site admin or machine identity may read attempt logs")
	}

	limit := req.GetLimit()
	if limit == 0 {
		limit = defaultLogPageSize
	}
	if limit > maxLogPageSize {
		return nil, invalidArg("machine validation attempt log limit must not exceed %d", maxLogPageSize)
	}
	if !s.cfg.MachineValidation.mvAttemptLogs().Enabled {
		return &pb.MachineValidationAttemptLogList{HasMore: false}, nil
	}
	if req.GetAttemptId() == nil {
		return nil, missingArgument("attempt id")
	}
	attemptID, err := mvUUID(req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	if req.GetAfterSequence() > math.MaxInt32 {
		return nil, invalidArg("machine validation attempt log after_sequence is too large")
	}

	attemptMachineID, found, err := machinedb.MachineValidationFindAttemptMachineID(ctx, s.db, attemptID)
	if err != nil {
		return nil, mvStatus(err)
	}
	if !found {
		return nil, status.Error(codes.NotFound, "machine validation attempt not found")
	}
	if caller.SpiffeMachineID != "" && caller.SpiffeMachineID != attemptMachineID {
		return nil, permissionDenied("machine identity does not own this machine validation attempt")
	}

	chunks, err := machinedb.MachineValidationFindAttemptLogChunks(ctx, s.db, attemptID, int32(req.GetAfterSequence()), int32(limit+1))
	if err != nil {
		return nil, mvStatus(err)
	}
	out := &pb.MachineValidationAttemptLogList{HasMore: len(chunks) > int(limit)}
	if out.HasMore {
		chunks = chunks[:limit]
	}
	for _, c := range chunks {
		stream := pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_STDOUT
		if c.Stream == "stderr" {
			stream = pb.MachineValidationAttemptLogStream_MACHINE_VALIDATION_ATTEMPT_LOG_STREAM_STDERR
		}
		out.Chunks = append(out.Chunks, &pb.MachineValidationAttemptLogChunk{
			AttemptId: &pb.UUID{Value: c.AttemptID},
			Sequence:  mvU32(c.Sequence),
			Stream:    stream,
			CreatedAt: timestamppb.New(c.CreatedAt),
			Content:   c.Content,
		})
	}
	return out, nil
}

// OnDemandMachineValidation is on_demand_machine_validation
// (machine_validation.rs:978).
func (s *Server) OnDemandMachineValidation(ctx context.Context, req *pb.MachineValidationOnDemandRequest) (*pb.MachineValidationOnDemandResponse, error) {
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if req.GetAction() == pb.MachineValidationOnDemandRequest_Stop {
		return nil, invalidArg("cannot stop an on-demand validation request")
	}

	var out *pb.MachineValidationOnDemandResponse
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// Lock first, then read in a new statement. find_one's joined
		// FOR UPDATE query can return an inner row read before the lock
		// became available, including a stale scheduled-request flag.
		if err := machinedb.LockByIDForUpdate(ctx, tx, machineID); err != nil {
			return mvStatus(err)
		}
		machine, err := machinedb.FindOne(ctx, tx, machineID, machinedb.MachineSearchConfig{})
		if err != nil {
			return mvStatus(err)
		}
		if machine == nil {
			return invalidArg("machine id %s not found", machineID)
		}
		if machine.Row.OnDemandMachineValidationRequest != nil && *machine.Row.OnDemandMachineValidationRequest {
			return invalidArg("On demand machine validation for %s is already scheduled.", machineID)
		}
		// Check state
		switch machine.State.Value.(type) {
		case machinemodel.ManagedHostStateReady, machinemodel.ManagedHostStateFailed:
		default:
			return invalidArg("On demand machine validation requires the machine to be in the %s state.  It is currently in state: %s",
				machinemodel.Display(machinemodel.ManagedHostStateReady{}), machinemodel.Display(machine.State.Value))
		}

		allowedTests := make([]string, 0, len(req.GetAllowedTests()))
		for _, t := range req.GetAllowedTests() {
			allowedTests = append(allowedTests, mvASCIILower(t))
		}
		runUnverified := req.GetRunUnverfiedTests()
		contexts := req.GetContexts()
		if contexts == nil {
			contexts = []string{}
		}
		run, err := machinedb.MachineValidationCreateNewRun(ctx, tx, machineID, machinedb.MachineValidationOnDemand, machinedb.MachineValidationFilter{
			Tags:              req.GetTags(),
			AllowedTests:      allowedTests,
			RunUnverfiedTests: &runUnverified,
			Contexts:          &contexts,
		})
		if err != nil {
			return mvStatus(err)
		}

		// Update machine_validation_request.
		if err := machinedb.SetMachineValidationRequest(ctx, tx, machineID, true); err != nil {
			return mvStatus(err)
		}
		out = &pb.MachineValidationOnDemandResponse{
			ValidationId: &pb.MachineValidationId{Value: run.ID.String()},
			Run:          mvRunToProto(run),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// mvASCIILower is str::to_ascii_lowercase.
func mvASCIILower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// GetMachineValidationExternalConfigs is
// get_machine_validation_external_configs (machine_validation.rs:1098).
func (s *Server) GetMachineValidationExternalConfigs(ctx context.Context, req *pb.GetMachineValidationExternalConfigsRequest) (*pb.GetMachineValidationExternalConfigsResponse, error) {
	configs, err := machinedb.MachineValidationFindConfigs(ctx, s.db, req.GetNames())
	if err != nil {
		return nil, mvStatus(err)
	}
	out := &pb.GetMachineValidationExternalConfigsResponse{}
	for i := range configs {
		out.Configs = append(out.Configs, mvExternalConfigToProto(&configs[i]))
	}
	return out, nil
}

// RemoveMachineValidationExternalConfig is
// remove_machine_validation_external_config (machine_validation.rs:1117).
func (s *Server) RemoveMachineValidationExternalConfig(ctx context.Context, req *pb.RemoveMachineValidationExternalConfigRequest) (*emptypb.Empty, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := machinedb.MachineValidationRemoveConfig(ctx, tx, req.GetName())
		return mvStatus(err)
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// UpdateMachineValidationTest is update_machine_validation_test
// (machine_validation.rs:1324). With Core's mutation no-op guard set, a
// request without a plugin is rejected as disabled and a request with one
// as immutable, so Core's update statement is never reached.
func (s *Server) UpdateMachineValidationTest(ctx context.Context, req *pb.MachineValidationTestUpdateRequest) (*pb.MachineValidationTestAddUpdateResponse, error) {
	if req.GetPayload().GetPlugin() == nil {
		return nil, mvMutationDisabled()
	}
	return nil, invalidArg("plugin revisions are immutable; create the next revision before changing a plugin")
}

// AddMachineValidationTest is add_machine_validation_test
// (machine_validation.rs:1388). A legacy test (no plugin) is rejected by
// Core's mutation no-op guard. A plugin test goes on to
// validate_machine_validation_plugin, which is not ported.
func (s *Server) AddMachineValidationTest(ctx context.Context, req *pb.MachineValidationTestAddRequest) (*pb.MachineValidationTestAddUpdateResponse, error) {
	if req.GetPlugin() == nil {
		return nil, mvMutationDisabled()
	}
	// validate_plugin_timeout
	timeout := int64(7200)
	if req.Timeout != nil {
		timeout = *req.Timeout
	}
	if timeout < 1 || timeout > mvMaxPluginTimeoutSeconds {
		return nil, invalidArg("plugin timeout must be between 1 and %d seconds", mvMaxPluginTimeoutSeconds)
	}
	return nil, mvPluginValidationUnported("AddMachineValidationTest with a plugin")
}

func mvTestNotFound(testID, version string) error {
	return status.Errorf(codes.NotFound, "machine validation test %s revision %s was not found", testID, version)
}

// mvFindTestRevision is the lookup the test-revision handlers share:
// machine_validation_suites::find by test id and version, first row.
func mvFindTestRevision(ctx context.Context, tx *sql.Tx, testID, version string) (*machinedb.MachineValidationTest, error) {
	existing, err := machinedb.MachineValidationFindTests(ctx, tx, machinedb.MachineValidationTestsGetRequest{TestID: &testID, Version: &version})
	if err != nil {
		return nil, mvStatus(err)
	}
	if len(existing) == 0 {
		return nil, mvTestNotFound(testID, version)
	}
	return &existing[0], nil
}

// MachineValidationTestVerfied is machine_validation_test_verfied
// (machine_validation.rs:1490).
func (s *Server) MachineValidationTestVerfied(ctx context.Context, req *pb.MachineValidationTestVerfiedRequest) (*pb.MachineValidationTestVerfiedResponse, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		test, err := mvFindTestRevision(ctx, tx, req.GetTestId(), req.GetVersion())
		if err != nil {
			return err
		}
		_, err = machinedb.MachineValidationMarkTestVerified(ctx, tx, req.GetTestId(), test.Version)
		return mvStatus(err)
	})
	if err != nil {
		return nil, err
	}
	return &pb.MachineValidationTestVerfiedResponse{Message: "Success"}, nil
}

// MachineValidationTestNextVersion is machine_validation_test_next_version
// (machine_validation.rs:1522).
func (s *Server) MachineValidationTestNextVersion(ctx context.Context, req *pb.MachineValidationTestNextVersionRequest) (*pb.MachineValidationTestNextVersionResponse, error) {
	var out *pb.MachineValidationTestNextVersionResponse
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		testID := req.GetTestId()
		existing, err := machinedb.MachineValidationFindTests(ctx, tx, machinedb.MachineValidationTestsGetRequest{TestID: &testID})
		if err != nil {
			return mvStatus(err)
		}
		if len(existing) == 0 {
			return status.Errorf(codes.NotFound, "machine validation test %s was not found", req.GetTestId())
		}
		// max_by_key returns the last of equal maxima.
		latest := &existing[0]
		for i := range existing {
			if existing[i].Version.VersionNr() >= latest.Version.VersionNr() {
				latest = &existing[i]
			}
		}
		newID, next, err := machinedb.MachineValidationCloneTest(ctx, tx, latest)
		if err != nil {
			return mvStatus(err)
		}
		out = &pb.MachineValidationTestNextVersionResponse{TestId: newID, Version: next.VersionString()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MachineValidationTestEnableDisableTest is
// machine_validation_test_enable_disable_test (machine_validation.rs:1555).
// Enabling a plugin revision needs validate_machine_validation_plugin, which
// is not ported.
func (s *Server) MachineValidationTestEnableDisableTest(ctx context.Context, req *pb.MachineValidationTestEnableDisableTestRequest) (*pb.MachineValidationTestEnableDisableTestResponse, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		test, err := mvFindTestRevision(ctx, tx, req.GetTestId(), req.GetVersion())
		if err != nil {
			return err
		}
		if req.GetIsEnabled() && test.Plugin != nil {
			return mvPluginValidationUnported("MachineValidationTestEnableDisableTest enabling a plugin revision")
		}
		_, err = machinedb.MachineValidationEnableDisableTest(ctx, tx, req.GetTestId(), test.Version, req.GetIsEnabled(), test.Verified, test.Plugin != nil)
		return mvStatus(err)
	})
	if err != nil {
		return nil, err
	}
	return &pb.MachineValidationTestEnableDisableTestResponse{Message: "Success"}, nil
}

// MachineValidationTestApproveFullHost is
// machine_validation_test_approve_full_host (machine_validation.rs:1608).
// The approval itself follows validate_machine_validation_plugin, which is
// not ported, so an eligible revision answers Unimplemented.
func (s *Server) MachineValidationTestApproveFullHost(ctx context.Context, req *pb.MachineValidationTestFullHostApprovalRequest) (*pb.MachineValidationTestFullHostApprovalResponse, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		test, err := mvFindTestRevision(ctx, tx, req.GetTestId(), req.GetVersion())
		if err != nil {
			return err
		}
		if test.Plugin == nil {
			return invalidArg("full host approval is only valid for plugin revisions")
		}
		if !test.Plugin.HostAccessFull {
			return invalidArg("only full host plugin revisions can receive full host approval")
		}
		return mvPluginValidationUnported("MachineValidationTestApproveFullHost")
	})
	if err != nil {
		return nil, err
	}
	return &pb.MachineValidationTestFullHostApprovalResponse{Message: "Success"}, nil
}
