package componentmanager

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/rms"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// The free functions of crates/component-manager/src/rms.rs that submit a
// switch operation to RMS and read its job.

// rmsEnsureSwitchPasswordRotation is rms_ensure_switch_password_rotation
// (rms.rs:5087): one resumable password-convergence attempt. A response
// without a job ID is not accepted as convergence evidence.
func rmsEnsureSwitchPasswordRotation(ctx context.Context, client rms.API, device rms.NodeInfo, currentCredentials secrets.Credentials, nextPassword string) (string, error) {
	username, currentPassword := currentCredentials.Username, currentCredentials.Password
	if username == "" || currentPassword == "" || nextPassword == "" {
		return "", NewError(ErrRejectedBeforeDispatch,
			"switch password rotation requires non-empty username, current password, and next password")
	}

	response, err := client.UpdateSwitchSystemPassword(ctx, &rms.UpdateSwitchSystemPasswordRequest{
		Nodes:    &rms.NodeSet{Nodes: []rms.NodeInfo{device}},
		Username: username,
		Password: nextPassword,
	})
	if err != nil {
		if code, ok := rms.CodeOf(err); ok {
			switch code {
			case codes.InvalidArgument:
				return "", NewError(ErrRejectedBeforeDispatch, "RMS rejected the switch password rotation request")
			case codes.Unimplemented:
				return "", NewError(ErrUnsupported, "RMS does not support switch password rotation")
			}
		}
		return "", NewError(ErrOperationOutcomeUnknown, "RMS switch password request returned no durable job ID")
	}

	batch := response.Response
	if batch == nil {
		return "", NewError(ErrOperationOutcomeUnknown, "RMS switch password rotation returned no operation response or job ID")
	}
	if batch.JobID != "" {
		return batch.JobID, nil
	}
	return "", NewError(ErrOperationOutcomeUnknown,
		"RMS switch password rotation returned no job ID (status %d); the operation outcome is unknown", batch.Status)
}

// mapRmsPasswordRotationState is map_rms_password_rotation_state
// (rms.rs:5161).
func mapRmsPasswordRotationState(job *rms.JobStatus) SwitchPasswordRotationState {
	switch job.ExecutionState {
	case rms.JobExecutionStateQueued, rms.JobExecutionStateRunning:
		return PasswordRotationPending
	case rms.JobExecutionStateCompleted:
		return PasswordRotationCompleted
	case rms.JobExecutionStateFailed:
		return PasswordRotationFailed
	}
	return PasswordRotationUnknown
}

func isChildOf(job *rms.JobStatus, jobID string) bool {
	return job.ParentJobID != nil && *job.ParentJobID == jobID
}

// summarizePasswordRotationJobs is summarize_password_rotation_jobs
// (rms.rs:5770).
func summarizePasswordRotationJobs(jobID string, jobs []rms.JobStatus) SwitchPasswordRotationState {
	var related []*rms.JobStatus
	for i := range jobs {
		if jobs[i].JobID == jobID || isChildOf(&jobs[i], jobID) {
			related = append(related, &jobs[i])
		}
	}
	if len(related) == 0 {
		return PasswordRotationNotFound
	}

	// A child carries the device-specific failure. Prefer it over the
	// parent, whose error may only summarize the batch.
	for _, job := range related {
		if isChildOf(job, jobID) && mapRmsPasswordRotationState(job) == PasswordRotationFailed {
			return PasswordRotationFailed
		}
	}
	for _, job := range related {
		if job.JobID == jobID && mapRmsPasswordRotationState(job) == PasswordRotationFailed {
			return PasswordRotationFailed
		}
	}

	allCompleted, anyPending := true, false
	for _, job := range related {
		switch mapRmsPasswordRotationState(job) {
		case PasswordRotationCompleted:
		case PasswordRotationPending:
			allCompleted, anyPending = false, true
		default:
			allCompleted = false
		}
	}
	switch {
	case allCompleted:
		return PasswordRotationCompleted
	case anyPending:
		return PasswordRotationPending
	}
	return PasswordRotationUnknown
}

// rmsGetSwitchPasswordRotationJobStatus is
// rms_get_switch_password_rotation_job_status (rms.rs:5823).
func rmsGetSwitchPasswordRotationJobStatus(ctx context.Context, client rms.API, jobID string) (SwitchPasswordRotationState, error) {
	if jobID == "" {
		return 0, NewError(ErrInvalidArgument, "switch password rotation job ID must be non-empty")
	}
	response, err := client.GetJobStatus(ctx, &rms.GetJobStatusRequest{JobID: jobID, IncludeChildJobStates: true})
	if err == nil {
		return summarizePasswordRotationJobs(jobID, response.JobStates), nil
	}
	if code, ok := rms.CodeOf(err); ok {
		switch code {
		case codes.NotFound:
			return PasswordRotationNotFound, nil
		case codes.InvalidArgument:
			return 0, NewError(ErrInvalidArgument, "RMS rejected the switch password-rotation job status request")
		case codes.Unimplemented:
			return 0, NewError(ErrUnsupported, "RMS does not support switch password-rotation job status")
		case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.ResourceExhausted:
			return 0, NewError(ErrUnavailable, "RMS switch password-rotation job status is temporarily unavailable")
		}
	}
	if rms.IsTLSError(err) {
		return 0, NewError(ErrUnavailable, "RMS switch password-rotation job status is temporarily unavailable")
	}
	return 0, NewError(ErrInternal, "RMS switch password-rotation job status could not be read")
}

// rmsSwitchJobLabels is RmsSwitchJobLabels (rms.rs:5388).
type rmsSwitchJobLabels struct {
	operation string
	outcome   string
}

// mtlsDisableJobLabels is MTLS_DISABLE_JOB_LABELS (rms.rs:5423).
var mtlsDisableJobLabels = rmsSwitchJobLabels{operation: "switch mTLS-disable", outcome: "disable"}

// rmsSwitchJobTreeState is RmsSwitchJobTreeState (rms.rs:5429); the values
// are in the order of SwitchMtlsDisableState.
type rmsSwitchJobTreeState int

const (
	jobTreePending rmsSwitchJobTreeState = iota
	jobTreeCompleted
	jobTreeFailed
)

// rmsSwitchJobFailure is rms_switch_job_failure (rms.rs:5455).
func rmsSwitchJobFailure(labels rmsSwitchJobLabels, job *rms.JobStatus) string {
	errorCode, ok := rms.JobErrorName(job.ErrorCode)
	if !ok {
		errorCode = fmt.Sprintf("unknown(%d)", job.ErrorCode)
	}
	node := ""
	if job.NodeID != nil {
		node = " for node " + *job.NodeID
	}
	message := job.ErrorMessage
	if strings.TrimSpace(message) == "" {
		message = "no error message"
	}
	return fmt.Sprintf("%s job %s%s failed with %s: %s", labels.operation, job.JobID, node, errorCode, message)
}

// summarizeRmsSwitchJobTree is summarize_rms_switch_job_tree (rms.rs:5486).
func summarizeRmsSwitchJobTree(labels rmsSwitchJobLabels, jobID string, jobs []rms.JobStatus) (rmsSwitchJobTreeState, *string, *Error) {
	var parent *rms.JobStatus
	for i := range jobs {
		if jobs[i].JobID == jobID {
			parent = &jobs[i]
			break
		}
	}
	if parent == nil {
		return 0, nil, NewError(ErrOperationOutcomeUnknown,
			"RMS returned no state for %s job %s; the %s outcome is unknown", labels.operation, jobID, labels.outcome)
	}

	var children []*rms.JobStatus
	for i := range jobs {
		job := &jobs[i]
		if job.JobID != jobID && (isChildOf(job, jobID) || slices.Contains(parent.ChildJobIDs, job.JobID)) {
			children = append(children, job)
		}
	}

	failed := func(job *rms.JobStatus) (rmsSwitchJobTreeState, *string, *Error) {
		text := rmsSwitchJobFailure(labels, job)
		return jobTreeFailed, &text, nil
	}

	// Child failures identify the affected switch and therefore provide
	// more useful diagnostics than the aggregate parent failure.
	for _, job := range children {
		if job.ExecutionState == rms.JobExecutionStateFailed {
			return failed(job)
		}
	}
	if parent.ExecutionState == rms.JobExecutionStateFailed {
		return failed(parent)
	}

	// A successful reset must include per-switch evidence. Keep polling
	// when RMS has not exposed any children yet or omits a child declared
	// by the parent.
	pending := len(children) == 0
	for _, childJobID := range parent.ChildJobIDs {
		if !slices.ContainsFunc(children, func(job *rms.JobStatus) bool { return job.JobID == childJobID }) {
			pending = true
		}
	}

	for _, job := range append([]*rms.JobStatus{parent}, children...) {
		switch job.ExecutionState {
		case rms.JobExecutionStateQueued, rms.JobExecutionStateRunning:
			pending = true
		case rms.JobExecutionStateCompleted:
		case rms.JobExecutionStateFailed:
			return failed(job)
		default:
			return 0, nil, NewError(ErrOperationOutcomeUnknown,
				"RMS %s job %s returned unknown execution state %d; the %s outcome is unknown",
				labels.operation, job.JobID, job.ExecutionState, labels.outcome)
		}
	}

	if pending {
		return jobTreePending, nil, nil
	}
	return jobTreeCompleted, nil, nil
}

// rmsGetSwitchJobTree is rms_get_switch_job_tree (rms.rs:5605).
func rmsGetSwitchJobTree(ctx context.Context, client rms.API, labels rmsSwitchJobLabels, jobID string) ([]rms.JobStatus, *Error) {
	if strings.TrimSpace(jobID) == "" {
		return nil, NewError(ErrInvalidArgument, "%s job ID must be non-empty", labels.operation)
	}
	response, err := client.GetJobStatus(ctx, &rms.GetJobStatusRequest{JobID: jobID, IncludeChildJobStates: true})
	if err == nil {
		return response.JobStates, nil
	}
	code, ok := rms.CodeOf(err)
	if !ok {
		// RackManagerError::TlsError
		return nil, NewError(ErrUnavailable, "RMS %s job status is temporarily unavailable", labels.operation)
	}
	switch code {
	case codes.NotFound:
		return nil, NewError(ErrOperationOutcomeUnknown,
			"RMS has no state for %s job %s; the %s outcome is unknown", labels.operation, jobID, labels.outcome)
	case codes.InvalidArgument:
		return nil, NewError(ErrOperationOutcomeUnknown,
			"RMS rejected observation of %s job %s; the %s outcome is unknown", labels.operation, jobID, labels.outcome)
	case codes.Unimplemented:
		return nil, NewError(ErrUnsupported, "RMS does not support %s job status", labels.operation)
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.ResourceExhausted:
		return nil, NewError(ErrUnavailable, "RMS %s job status is temporarily unavailable", labels.operation)
	}
	return nil, NewError(ErrRms, "RMS could not read %s job %s: %s", labels.operation, jobID,
		strings.TrimPrefix(err.Error(), "The connection or API call to the Rack Manager server returned "))
}

// summarizeFirmwareBatch is summarize_firmware_batch (rms.rs:3736) with a
// batch that is present.
func summarizeFirmwareBatch(batch *rms.NodeBatchResponse, nodeJobID *string, nodeID, defaultError string) (success bool, errText *string, jobID *string) {
	var nodeFailure *rms.NodeOperationResult
	for i := range batch.NodeResults {
		if r := &batch.NodeResults[i]; r.NodeID == nodeID && r.Status != rms.ReturnCodeSuccess {
			nodeFailure = r
			break
		}
	}
	if nodeFailure == nil {
		for i := range batch.NodeResults {
			if r := &batch.NodeResults[i]; r.Status != rms.ReturnCodeSuccess {
				nodeFailure = r
				break
			}
		}
	}
	var failedNodes uint32
	if batch.Stats != nil {
		failedNodes = batch.Stats.FailedNodes
	}
	success = batch.Status == rms.ReturnCodeSuccess && failedNodes == 0 && nodeFailure == nil
	jobID = nodeJobID
	if jobID == nil && batch.JobID != "" {
		id := batch.JobID
		jobID = &id
	}
	if success {
		return true, nil, jobID
	}
	text := defaultError
	switch {
	case nodeFailure != nil && nodeFailure.ErrorMessage != "":
		text = nodeFailure.ErrorMessage
	case batch.Message != "":
		text = batch.Message
	}
	return false, &text, jobID
}

// rmsBatchDisableSwitchMtls is rms_batch_disable_switch_mtls (rms.rs:5691).
func rmsBatchDisableSwitchMtls(ctx context.Context, client rms.API, nodes []rms.NodeInfo, services []int32) (string, error) {
	response, err := client.BatchDisableSwitchMtls(ctx, &rms.BatchDisableSwitchMtlsRequest{
		Nodes:    &rms.NodeSet{Nodes: nodes},
		Services: slices.Clone(services),
	})
	if err != nil {
		// The contract guarantees that an unimplemented RPC accepted no
		// work. Other status or transport failures can arrive after
		// dispatch, so they must not invite an automatic retry.
		if code, ok := rms.CodeOf(err); ok && code == codes.Unimplemented {
			return "", NewError(ErrUnsupported, "RMS does not support switch mTLS disable")
		}
		return "", NewError(ErrOperationOutcomeUnknown,
			"RMS switch mTLS-disable submission failed and returned no durable job ID: %s", err)
	}

	batch := response.Response
	if batch == nil {
		return "", NewError(ErrOperationOutcomeUnknown,
			"RMS switch mTLS-disable submission returned no operation response or job ID")
	}

	status := batch.Status
	success, errText, jobID := summarizeFirmwareBatch(batch, nil, "", "RMS switch mTLS-disable batch failed")
	if jobID != nil && strings.TrimSpace(*jobID) == "" {
		jobID = nil
	}

	if !success {
		// A failed batch can still have accepted work. Retain the ID for
		// operator reconciliation without letting certificate installation
		// proceed.
		text := "RMS switch mTLS-disable batch failed"
		if errText != nil {
			text = *errText
		}
		if jobID != nil {
			text = fmt.Sprintf("%s; RMS job ID: %s", text, *jobID)
		}
		return "", NewError(ErrOperationOutcomeUnknown, "%s", text)
	}
	if jobID == nil {
		return "", NewError(ErrOperationOutcomeUnknown,
			"RMS switch mTLS-disable submission returned no job ID (status %d); the operation outcome is unknown", status)
	}
	return *jobID, nil
}

// mapRmsConfigureSwitchCertificateJobState is
// map_rms_configure_switch_certificate_job_state (rms.rs:5906).
func mapRmsConfigureSwitchCertificateJobState(state string) (ConfigureSwitchCertificateState, bool) {
	switch strings.ToLower(state) {
	case "queued", "pending":
		return CertificateStarted, true
	case "running", "in_progress", "active":
		return CertificateInProgress, true
	case "completed", "success", "done":
		return CertificateCompleted, true
	case "failed", "error":
		return CertificateFailed, true
	}
	return 0, false
}

func compareOptional[T cmp.Ordered](a, b *T) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return cmp.Compare(*a, *b)
}

// sortNodeFailures orders by (node_id, job_id, error_code, message), as the
// tuple comparison of rms.rs:5988 and 6079 does.
func sortNodeFailures(failures []SwitchCertificateNodeFailure) {
	slices.SortStableFunc(failures, func(a, b SwitchCertificateNodeFailure) int {
		return cmp.Or(
			cmp.Compare(a.NodeID, b.NodeID),
			compareOptional(a.JobID, b.JobID),
			compareOptional(a.ErrorCode, b.ErrorCode),
			cmp.Compare(a.Message, b.Message),
		)
	})
}

// rmsConfigureSwitchCertificate is rms_configure_switch_certificate
// (rms.rs:5918). A nil services is Core's None.
func rmsConfigureSwitchCertificate(ctx context.Context, client rms.API, nodes []rms.NodeInfo, nodeID *string, domainName *string, services []int32) (string, error) {
	// RMS has no Hello probe for a telemetry-only certificate binding.
	testHello := !(len(services) == 1 && services[0] == rms.SwitchServiceScaleUpFabricTelemetry)

	response, err := client.ConfigureSwitchCertificate(ctx, &rms.ConfigureSwitchCertificateRequest{
		Nodes:     &rms.NodeSet{Nodes: nodes},
		Services:  slices.Clone(services),
		TestHello: testHello,
		Domain:    domainName,
	})
	if err != nil {
		return "", NewError(ErrOperationOutcomeUnknown, "failed to start RMS switch certificate configuration: %s", err)
	}

	jobFor := func(id string) *string {
		for _, job := range response.Jobs {
			if job.NodeID == id && job.JobID != "" {
				jobID := job.JobID
				return &jobID
			}
		}
		return nil
	}
	var nodeJobID *string
	if nodeID != nil {
		nodeJobID = jobFor(*nodeID)
	}

	batch := response.Response
	if batch == nil {
		message := "RMS switch certificate submission returned no batch result"
		index := 0
		for _, job := range response.Jobs {
			if strings.TrimSpace(job.JobID) == "" {
				continue
			}
			if index == 0 {
				message += "; returned node jobs: "
			} else {
				message += ", "
			}
			message += fmt.Sprintf("node %s: job %s", job.NodeID, job.JobID)
			index++
		}
		return "", NewError(ErrOperationOutcomeUnknown, "%s", message)
	}

	jobID := nodeJobID
	if jobID == nil && strings.TrimSpace(batch.JobID) != "" {
		id := batch.JobID
		jobID = &id
	}
	if jobID != nil && strings.TrimSpace(*jobID) == "" {
		jobID = nil
	}

	var nodeFailures []SwitchCertificateNodeFailure
	for _, result := range batch.NodeResults {
		if result.Status == rms.ReturnCodeSuccess {
			continue
		}
		nodeFailures = append(nodeFailures, SwitchCertificateNodeFailure{
			JobID: jobFor(result.NodeID), NodeID: result.NodeID, Message: result.ErrorMessage,
		})
	}
	sortNodeFailures(nodeFailures)

	if batch.Status == rms.ReturnCodeSuccess && (batch.Stats == nil || batch.Stats.FailedNodes == 0) && len(nodeFailures) == 0 {
		if jobID == nil {
			return "", NewError(ErrOperationOutcomeUnknown, "RMS switch certificate configuration succeeded but returned no job id")
		}
		return *jobID, nil
	}
	// The parent may cover accepted children only. Retain its handle for
	// reconciliation without treating partial acceptance as a successful
	// batch.
	failure := &SwitchCertificateFailure{JobID: jobID, NodeFailures: nodeFailures}
	return "", &Error{
		Kind:    ErrSwitchCertificateSubmission,
		Message: batch.Message + "; " + failure.String(),
		Summary: batch.Message,
		Failure: failure,
	}
}

// certificateNodeFailures is certificate_node_failures (rms.rs:6026).
func certificateNodeFailures(jobID string, jobs []rms.JobStatus) ([]SwitchCertificateNodeFailure, *Error) {
	pending := []string{jobID}
	visited := map[string]bool{}
	var failures []SwitchCertificateNodeFailure
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[id] {
			continue
		}
		visited[id] = true

		var job *rms.JobStatus
		for i := range jobs {
			if jobs[i].JobID == id {
				job = &jobs[i]
				break
			}
		}
		if job == nil {
			if id == jobID {
				return nil, NewError(ErrUnavailable, "RMS certificate job %s results are not yet available", id)
			}
			childID := id
			failures = append(failures, SwitchCertificateNodeFailure{
				JobID: &childID, Message: "RMS returned no status for this child job",
			})
			continue
		}
		if job.ExecutionState != rms.JobExecutionStateCompleted && job.ExecutionState != rms.JobExecutionStateFailed {
			stateName, ok := rms.JobExecutionStateName(job.ExecutionState)
			if !ok {
				stateName = "unknown"
			}
			return nil, NewError(ErrUnavailable,
				"RMS certificate job %s has execution state %s (%d); waiting for a known terminal state", id, stateName, job.ExecutionState)
		}
		pending = append(pending, job.ChildJobIDs...)
		for i := range jobs {
			if isChildOf(&jobs[i], id) {
				pending = append(pending, jobs[i].JobID)
			}
		}
		if job.ExecutionState == rms.JobExecutionStateFailed &&
			((job.NodeID != nil && *job.NodeID != "") || (id != jobID && len(job.ChildJobIDs) == 0)) {
			failure := SwitchCertificateNodeFailure{Message: job.ErrorMessage}
			if job.NodeID != nil {
				failure.NodeID = *job.NodeID
			}
			failedJobID, errorCode := job.JobID, job.ErrorCode
			failure.JobID, failure.ErrorCode = &failedJobID, &errorCode
			failures = append(failures, failure)
		}
	}
	sortNodeFailures(failures)
	return failures, nil
}

// rmsGetConfigureSwitchCertificateJobStatus is
// rms_get_configure_switch_certificate_job_status (rms.rs:6090).
func rmsGetConfigureSwitchCertificateJobStatus(ctx context.Context, client rms.API, jobID string) (ConfigureSwitchCertificateJobStatus, error) {
	response, err := client.GetConfigureSwitchCertificateJobStatus(ctx, &rms.GetConfigureSwitchCertificateJobStatusRequest{JobID: jobID})
	if err != nil {
		return ConfigureSwitchCertificateJobStatus{}, NewError(ErrInternal, "failed to get RMS switch certificate job status: %s", err)
	}

	if response.Status != rms.ReturnCodeSuccess {
		detail := response.ErrorMessage
		if detail == "" {
			detail = response.Message
			if detail == "" {
				detail = "job was not found"
			}
		}
		return ConfigureSwitchCertificateJobStatus{}, NewError(ErrNotFound,
			"RMS could not report status for switch certificate job %s: %s", jobID, detail)
	}

	state, known := mapRmsConfigureSwitchCertificateJobState(response.State)
	if !known {
		// Core counts the unrecognized state (a metric only) and keeps
		// polling.
		state = CertificateInProgress
	}
	if state != CertificateFailed {
		return ConfigureSwitchCertificateJobStatus{State: state}, nil
	}

	jobs, err := client.GetJobStatus(ctx, &rms.GetJobStatusRequest{JobID: jobID, IncludeChildJobStates: true})
	if err != nil {
		return ConfigureSwitchCertificateJobStatus{}, NewError(ErrUnavailable,
			"failed to read RMS certificate node failures; retrying observation: %s", err)
	}
	nodeFailures, cmErr := certificateNodeFailures(jobID, jobs.JobStates)
	if cmErr != nil {
		return ConfigureSwitchCertificateJobStatus{}, cmErr
	}
	var errText *string
	switch {
	case response.ErrorMessage != "":
		errText = &response.ErrorMessage
	case response.Message != "":
		errText = &response.Message
	}
	id := jobID
	return ConfigureSwitchCertificateJobStatus{
		State:   state,
		Error:   errText,
		Failure: &SwitchCertificateFailure{JobID: &id, NodeFailures: nodeFailures},
	}, nil
}
