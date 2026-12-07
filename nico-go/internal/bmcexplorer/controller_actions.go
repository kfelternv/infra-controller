package bmcexplorer

// BMC operations of the machine controller (crates/machine-controller) on the
// path a managed host takes from creation to Ready.
//
// The Rust handler reaches a BMC through carbide-bmc-backend's BackendBmc
// capability objects and through a libredfish `Redfish` client. The site
// default is `bmc_backend = "libredfish"`, so every method here is the
// `BackendBmc::Libredfish` arm followed into libredfish at the commit
// Cargo.lock pins (tag v0.48.2, 7369ae18).
//
// Ported libredfish implementations: nvidia_gbx00 (the WIWYNN GB200 NVL host),
// nvidia_dpu (BlueField), dell, and the RedfishStandard defaults every vendor
// inherits for a method it does not override. A vendor implementation that
// overrides a method and is not ported answers ActionErrUnported naming the
// libredfish function; nothing falls back to another vendor's behavior.
//
// libredfish deserializes responses into typed structs. This port reads the
// fields each path uses and checks the required fields named in the comments;
// a response libredfish would reject for an unrelated missing field is
// accepted here.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

// RedfishError variants the existing lrfError does not carry. They exist only
// inside this file and are converted by ctlAction.
const (
	lrfxNotSupported lrfErrKind = iota + 100
	lrfxLockdown
	lrfxNoDpu
	lrfxMissingBootOption
	lrfxNoHeader
	// lrfxInvalidValue: url, text = field, body = the InvalidValueError text.
	lrfxInvalidValue
	// lrfxUnported: text names the libredfish function that is not ported.
	lrfxUnported
	// The remaining kinds are PlatformErrors carbide-bmc-backend raises itself.
	lrfxPlatUnsupported
	lrfxPlatNotReady
	lrfxPlatManualIntervention
)

// ActionError kinds for the errors above.
const (
	// ActionErrLockdown is RedfishError::Lockdown.
	ActionErrLockdown ActionErrorKind = iota + 100
	// ActionErrNoDpu is RedfishError::NoDpu.
	ActionErrNoDpu
	// ActionErrMissingBootOption is RedfishError::MissingBootOption.
	ActionErrMissingBootOption
	// ActionErrNotReady is PlatformError::NotReady.
	ActionErrNotReady
	// ActionErrManualIntervention is PlatformError::ManualInterventionRequired.
	ActionErrManualIntervention
)

const (
	platLockedDown platformErrKind = iota + 100
	platNoDpu
	platMissingBootOption
	platNotReady
	platManualIntervention
)

func lrfNotSupported(msg string) *lrfError { return &lrfError{kind: lrfxNotSupported, text: msg} }

func lrfMissing(key, url string) *lrfError {
	return &lrfError{kind: lrfMissingKey, text: key, url: url}
}

func lrfBadType(key, expected, url string) *lrfError {
	return &lrfError{kind: lrfInvalidKeyType, text: key, expectedType: expected, url: url}
}

func lrfPlatUnsupported() *lrfError { return &lrfError{kind: lrfxPlatUnsupported} }

// unported is the explicit error of a vendor implementation that is not
// ported.
func (a *Actions) unported(fn string) *lrfError {
	return &lrfError{kind: lrfxUnported, text: implNames[a.impl] + "::Bmc::" + fn}
}

func (a *Actions) implIn(impls ...actionImpl) bool {
	for _, impl := range impls {
		if a.impl == impl {
			return true
		}
	}
	return false
}

// ctlAction is carbide_bmc_backend::convert::platform_error for the errors of
// this file, falling back to actionFromLrf.
func ctlAction(err *lrfError) *ActionError {
	if err == nil {
		return nil
	}
	switch err.kind {
	case lrfxNotSupported:
		return actionNotSupported(err.text)
	case lrfxLockdown:
		return &ActionError{Kind: ActionErrLockdown,
			text:     "BMC is locked down, operation cannot be applied. Disable lockdown and retry.",
			platform: &platformError{kind: platLockedDown}}
	case lrfxNoDpu:
		return &ActionError{Kind: ActionErrNoDpu, text: "DPU not found", platform: &platformError{kind: platNoDpu}}
	case lrfxMissingBootOption:
		return &ActionError{Kind: ActionErrMissingBootOption, text: "No such boot option " + err.text,
			platform: &platformError{kind: platMissingBootOption, message: err.text}}
	case lrfxNoHeader:
		text := "Remote returned empty header"
		return &ActionError{Kind: ActionErrRedfish, text: text, platform: &platformError{kind: platInvalidResponse, message: text}}
	case lrfxInvalidValue:
		text := fmt.Sprintf("Field %s parse error at %s: %s", err.text, err.url, err.body)
		return &ActionError{Kind: ActionErrRedfish, text: text, platform: &platformError{kind: platInvalidResponse, message: text}}
	case lrfxUnported:
		return actionUnported(err.text)
	case lrfxPlatUnsupported:
		return &ActionError{Kind: ActionErrNotSupported, text: "operation is unsupported", platform: &platformError{kind: platUnsupported}}
	case lrfxPlatNotReady:
		return &ActionError{Kind: ActionErrNotReady, text: "BMC is not ready: " + err.text,
			platform: &platformError{kind: platNotReady, message: err.text}}
	case lrfxPlatManualIntervention:
		return &ActionError{Kind: ActionErrManualIntervention, text: "operation requires manual intervention: " + err.text,
			platform: &platformError{kind: platManualIntervention, message: err.text}}
	}
	return actionFromLrf(err)
}

// ctlErr is ctlAction as an `error` that is nil when err is nil.
func ctlErr(err *lrfError) error {
	if err == nil {
		return nil
	}
	return ctlAction(err)
}

// IsLockedDown is `matches!(err, PlatformError::LockedDown)`.
func (e *ActionError) IsLockedDown() bool { return e.Kind == ActionErrLockdown }

// IsNoDpu is `matches!(err, PlatformError::NoDpu)`.
func (e *ActionError) IsNoDpu() bool { return e.Kind == ActionErrNoDpu }

// IsMissingBootOption is `matches!(err, PlatformError::MissingBootOption { .. })`.
func (e *ActionError) IsMissingBootOption() bool { return e.Kind == ActionErrMissingBootOption }

// IsNotReady is `matches!(err, PlatformError::NotReady { .. })`.
func (e *ActionError) IsNotReady() bool { return e.Kind == ActionErrNotReady }

// IsManualInterventionRequired is
// `matches!(err, PlatformError::ManualInterventionRequired { .. })`.
func (e *ActionError) IsManualInterventionRequired() bool {
	return e.Kind == ActionErrManualIntervention
}

// ControllerPlatformError is the PlatformError Display, including the
// variants this file adds. (*ActionError).PlatformError cannot format those:
// its platformError.Error lives in accounts.go and has no arm for them.
func (e *ActionError) ControllerPlatformError() string {
	switch e.Kind {
	case ActionErrLockdown:
		return "BMC operation is blocked by lockdown"
	case ActionErrNoDpu:
		return "DPU is not present"
	case ActionErrMissingBootOption:
		return "boot option not found: " + e.platform.message
	case ActionErrNotReady, ActionErrManualIntervention:
		return e.text
	}
	return e.PlatformError()
}

// ---------------------------------------------------------------------------
// Transport helpers
// ---------------------------------------------------------------------------

// reqH is RedfishHttpClient::req where the caller needs the response headers
// or sends extra request headers. It is lrfClient.req with those two
// additions: one retry of a network error that is not a timeout, 409 as
// UnnecessaryOperation, a 403 inspected for PasswordChangeRequired.
func (a *Actions) reqH(ctx context.Context, method, api string, body any, extra map[string]string) (int, []byte, http.Header, *lrfError) {
	status, text, hdr, err := a.rawReqH(ctx, method, api, body, extra)
	if err != nil && err.kind == lrfNetworkError && !isTimeoutErr(err.source) {
		return a.rawReqH(ctx, method, api, body, extra)
	}
	return status, text, hdr, err
}

func (a *Actions) rawReqH(ctx context.Context, method, api string, body any, extra map[string]string) (int, []byte, http.Header, *lrfError) {
	c := a.c
	url := c.url(api)
	var reader io.Reader
	if body != nil {
		enc, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, lrfGeneric(fmt.Sprintf("Could not serialize request body for %s. %s", url, err))
		}
		reader = bytes.NewReader(enc)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, nil, nil, &lrfError{kind: lrfNetworkError, url: url, source: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if c.ep.forwarded != "" {
		req.Header.Set("Forwarded", c.ep.forwarded)
	}
	if c.creds != nil {
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, &lrfError{kind: lrfNetworkError, url: url, source: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return 0, nil, nil, &lrfError{kind: lrfUnnecessaryOperation}
	}
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, nil, &lrfError{kind: lrfNetworkError, url: url, source: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.StatusCode == http.StatusForbidden && len(text) > 0 {
			if uri, ok := libredfishPasswordChangeRequired(text); ok {
				return 0, nil, nil, &lrfError{kind: lrfPasswordChangeRequired, accountURI: uri}
			}
		}
		return 0, nil, nil, &lrfError{kind: lrfHTTPErrorCode, url: url, status: resp.StatusCode, body: string(text)}
	}
	return resp.StatusCode, text, resp.Header, nil
}

// writeH is RedfishHttpClient::patch / post keeping the status and headers:
// a non-empty response body must be a JSON object.
func (a *Actions) writeH(ctx context.Context, method, api string, body any) (int, http.Header, *lrfError) {
	status, text, hdr, err := a.reqH(ctx, method, api, body, nil)
	if err != nil {
		return 0, nil, err
	}
	if len(text) > 0 {
		if _, err := a.c.decodeObject(api, text); err != nil {
			return 0, nil, err
		}
	}
	return status, hdr, nil
}

// rustURLEncode is urlencoding::encode: everything but ASCII alphanumerics
// and `-_.~` is percent-encoded.
func rustURLEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// jsonText is serde_json::Value::to_string for a decoded value.
func jsonText(v any) string {
	enc, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(enc)
}

func stripRedfishPrefix(odataID string) string {
	return strings.ReplaceAll(odataID, "/redfish/v1/", "")
}

// getCollection is RedfishStandard::get_collection: the collection with its
// first level expanded.
func (a *Actions) getCollection(ctx context.Context, odataID string) (jmap, string, *lrfError) {
	url := stripRedfishPrefix(odataID) + "?$expand=.($levels=1)"
	body, err := a.c.get(ctx, url)
	return body, url, err
}

// collectionMembers is Collection::try_get::<T>: the collection's mandatory
// properties, the member type derived from "@odata.type", then the members
// that deserialize as T. valid reports whether a member has T's required
// fields; nil accepts every object.
func collectionMembers(body jmap, url, typeName string, valid func(jmap) bool) ([]jmap, *lrfError) {
	const rustString = "alloc::string::String"
	str := func(key string) (string, *lrfError) {
		raw, ok := body[key]
		if !ok {
			return "", lrfMissing(key, url)
		}
		s, ok := raw.(string)
		if !ok {
			return "", lrfBadType(key, rustString, url)
		}
		return s, nil
	}
	otype, err := str("@odata.type")
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(otype, "Collection") {
		return nil, &lrfError{kind: lrfTypeMismatch, text: fmt.Sprintf(
			"Expected type: Collection, actual: %s. Resource type: , resource uri: %s", otype, url)}
	}
	rawMembers, ok := body["Members"]
	if !ok {
		return nil, lrfMissing("Members", url)
	}
	if _, err := str("Name"); err != nil {
		return nil, err
	}
	rawCount, ok := body["Members@odata.count"]
	if !ok {
		return nil, lrfMissing("Members@odata.count", url)
	}
	count, ok := wholeNumber(rawCount)
	if !ok {
		return nil, lrfBadType("Members@odata.count", "i32", url)
	}
	id, err := str("@odata.id")
	if err != nil {
		return nil, err
	}
	actual := otype[strings.LastIndexByte(otype, '.')+1:]
	actual = strings.ReplaceAll(actual, "Collection", "")
	if actual != typeName {
		return nil, &lrfError{kind: lrfTypeMismatch, text: fmt.Sprintf(
			"Expected type: %s, actual: %s. Resource type: %s, resource uri: %s", typeName, actual, otype, id)}
	}
	arr, ok := rawMembers.([]any)
	if !ok {
		return nil, lrfGeneric("json value is not an Array. " + jsonText(rawMembers))
	}
	members := make([]jmap, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok || (valid != nil && !valid(m)) {
			continue
		}
		members = append(members, m)
	}
	if len(members) == 0 && count != 0 {
		return nil, &lrfError{kind: lrfJSONDeserialize, url: id, body: jsonText(rawMembers),
			source: fmt.Errorf("no member deserializes as %s", typeName)}
	}
	return members, nil
}

func hasStrings(m jmap, keys ...string) bool {
	for _, key := range keys {
		if _, ok := jStr(m, key); !ok {
			return false
		}
	}
	return true
}

func enabledDisabled(enabled bool) string {
	if enabled {
		return "Enabled"
	}
	return "Disabled"
}

// ---------------------------------------------------------------------------
// Operation references and outcomes (bmc_platform::operation)
// ---------------------------------------------------------------------------

// OperationReferenceKind tells the two bmc_platform::OperationReference
// variants apart.
type OperationReferenceKind int

const (
	// OperationVendorJob is OperationReference::VendorJob.
	OperationVendorJob OperationReferenceKind = iota
	// OperationRedfishTask is OperationReference::RedfishTask.
	OperationRedfishTask
)

// OperationReference is bmc_platform::OperationReference as the libredfish
// backend builds it.
type OperationReference struct {
	Kind OperationReferenceKind
	// URI of the job or task resource.
	URI string
	// JobID is the vendor job id of a VendorJob.
	JobID string
	// Task is RedfishTask's `task` id, empty when absent.
	Task string
}

// IdracJob is carbide_bmc_backend::idrac_job.
func IdracJob(jobID string) OperationReference {
	return OperationReference{Kind: OperationVendorJob, JobID: jobID,
		URI: "/redfish/v1/Managers/iDRAC.Embedded.1/Oem/Dell/Jobs/" + jobID}
}

// RedfishTask is carbide_bmc_backend::redfish_task.
func RedfishTask(taskID string) OperationReference {
	return OperationReference{Kind: OperationRedfishTask, URI: "/redfish/v1/TaskService/Tasks/" + taskID}
}

// RedfishTaskID is carbide_bmc_backend::redfish_task_id: the segment after
// `Tasks` in the task id, else in the URI.
func RedfishTaskID(ref OperationReference) (string, bool) {
	if ref.Kind != OperationRedfishTask {
		return "", false
	}
	for _, id := range []string{ref.Task, ref.URI} {
		if id == "" && id == ref.Task {
			continue
		}
		segments := strings.Split(id, "/")
		for i, segment := range segments {
			if segment != "Tasks" {
				continue
			}
			if i+1 < len(segments) && segments[i+1] != "" {
				return segments[i+1], true
			}
			break
		}
	}
	return "", false
}

// DriverOutcome is bmc_platform::DriverOutcome: complete when References is
// empty, otherwise accepted with the work it started.
type DriverOutcome struct {
	References []OperationReference
}

// IsComplete is `matches!(outcome, DriverOutcome::Complete)`.
func (o DriverOutcome) IsComplete() bool { return len(o.References) == 0 }

// VendorJobID is machine-controller's platform_config::vendor_job_id.
func (o DriverOutcome) VendorJobID() *string {
	for _, ref := range o.References {
		if ref.Kind == OperationVendorJob {
			id := ref.JobID
			return &id
		}
	}
	return nil
}

// idracOutcome is carbide_bmc_backend::idrac_outcome. VendorJobId::new
// rejects an id that is empty after trimming.
func idracOutcome(jobID *string) DriverOutcome {
	if jobID == nil || strings.TrimSpace(*jobID) == "" {
		return DriverOutcome{}
	}
	return DriverOutcome{References: []OperationReference{IdracJob(*jobID)}}
}

// OperationStatusKind is the variant of a bmc_platform::OperationStatus.
type OperationStatusKind int

const (
	OperationRunning OperationStatusKind = iota
	OperationAwaitingReset
	OperationCompleted
	OperationFailed
)

// OperationStatus is bmc_platform::OperationStatus.
type OperationStatus struct {
	Kind OperationStatusKind
	// PercentComplete belongs to OperationRunning.
	PercentComplete *uint32
	// State and Message belong to OperationFailed.
	State   string
	Message *string
}

// Cancellation is bmc_platform::Cancellation.
type Cancellation int

const (
	CancellationStopped Cancellation = iota
	CancellationRequested
)

// JobState is libredfish::JobState.
type JobState string

const (
	JobScheduled           JobState = "Scheduled"
	JobScheduledWithErrors JobState = "ScheduledWithErrors"
	JobRunning             JobState = "Running"
	JobCompleted           JobState = "Completed"
	JobCompletedWithErrors JobState = "CompletedWithErrors"
	JobFailed              JobState = "Failed"
	JobUnknown             JobState = "Unknown"
)

// GetJobState is Redfish::get_job_state.
func (a *Actions) GetJobState(ctx context.Context, jobID string) (JobState, error) {
	state, err := a.getJobState(ctx, jobID)
	return state, ctlErr(err)
}

func (a *Actions) getJobState(ctx context.Context, jobID string) (JobState, *lrfError) {
	switch a.impl {
	case implGiga:
		return "", a.unported("get_job_state")
	case implDell:
	default:
		return "", lrfNotSupported("get_job_state")
	}
	url := "Managers/iDRAC.Embedded.1/Oem/Dell/Jobs/" + jobID
	body, err := a.c.get(ctx, url)
	if err != nil {
		return "", err
	}
	value, err := mapStr(body, "JobState", url)
	if err != nil {
		return "", err
	}
	// JobState::from_str: "ScheduledWithErrors" is not a state a BMC reports.
	switch JobState(value) {
	case JobScheduled:
		message, err := mapStr(body, "Message", url)
		if err != nil {
			return "", err
		}
		if message == "Job processing initialization failure." {
			return JobScheduledWithErrors, nil
		}
		return JobScheduled, nil
	case JobRunning, JobCompleted, JobCompletedWithErrors, JobFailed:
		return JobState(value), nil
	}
	return JobUnknown, nil
}

// mapStr is jsonmap::get_str.
func mapStr(m jmap, key, url string) (string, *lrfError) {
	raw, ok := m[key]
	if !ok {
		return "", lrfMissing(key, url)
	}
	s, ok := raw.(string)
	if !ok {
		return "", lrfBadType(key, "string", url)
	}
	return s, nil
}

// OperationStatus is BackendBmc::operation_status
// (libredfish_operation_status).
func (a *Actions) OperationStatus(ctx context.Context, ref OperationReference) (OperationStatus, error) {
	if ref.Kind == OperationVendorJob {
		state, err := a.getJobState(ctx, ref.JobID)
		if err != nil {
			return OperationStatus{}, ctlAction(err)
		}
		switch state {
		case JobScheduled:
			return OperationStatus{Kind: OperationAwaitingReset}, nil
		case JobCompleted:
			return OperationStatus{Kind: OperationCompleted}, nil
		case JobScheduledWithErrors, JobCompletedWithErrors, JobFailed:
			return OperationStatus{Kind: OperationFailed, State: string(state)}, nil
		}
		return OperationStatus{Kind: OperationRunning}, nil
	}
	taskID, ok := RedfishTaskID(ref)
	if !ok {
		return OperationStatus{}, ctlAction(lrfPlatUnsupported())
	}
	task, err := a.GetTask(ctx, taskID)
	if err != nil {
		return OperationStatus{}, err
	}
	if task.TaskState != nil {
		switch *task.TaskState {
		case TaskCompleted:
			return OperationStatus{Kind: OperationCompleted}, nil
		case TaskKilled, TaskException, TaskCancelled:
			status := OperationStatus{Kind: OperationFailed, State: string(*task.TaskState)}
			if len(task.Messages) > 0 {
				status.Message = ptr(task.Messages[0].Message)
			}
			return status, nil
		}
	}
	return OperationStatus{Kind: OperationRunning, PercentComplete: task.PercentComplete}, nil
}

// PollIdracJob is machine-controller's redfish::poll_idrac_job.
func (a *Actions) PollIdracJob(ctx context.Context, jobID string) (OperationStatus, error) {
	if strings.TrimSpace(jobID) == "" {
		return OperationStatus{}, actionGeneric("invalid job id: vendor job id is empty")
	}
	return a.OperationStatus(ctx, IdracJob(jobID))
}

// CancelOperation is BackendBmc::cancel_operation
// (libredfish_cancel_operation over RedfishStandard::cancel_task, which no
// vendor overrides).
func (a *Actions) CancelOperation(ctx context.Context, ref OperationReference) (Cancellation, error) {
	taskID, ok := RedfishTaskID(ref)
	if !ok {
		return 0, ctlAction(lrfPlatUnsupported())
	}
	control := strings.IndexFunc(taskID, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }) >= 0
	if taskID == "" || taskID == "." || taskID == ".." || strings.ContainsAny(taskID, `/\`) || control {
		return 0, ctlAction(&lrfError{kind: lrfxInvalidValue, url: "TaskService/Tasks", text: "id", body: "Expected a single task identifier"})
	}
	status, _, _, err := a.reqH(ctx, http.MethodDelete, "TaskService/Tasks/"+rustURLEncode(taskID), nil, nil)
	if err != nil {
		if err.kind == lrfHTTPErrorCode {
			switch err.status {
			case http.StatusNotFound, http.StatusGone:
				return CancellationStopped, nil
			case http.StatusMethodNotAllowed, http.StatusNotImplemented:
				return 0, ctlAction(lrfNotSupported("task cancellation"))
			}
		}
		return 0, ctlAction(err)
	}
	if status != http.StatusAccepted {
		return CancellationStopped, nil
	}
	return CancellationRequested, nil
}

// ---------------------------------------------------------------------------
// Power (BackendPower)
// ---------------------------------------------------------------------------

// ResetType is nv_redfish::resource::ResetType.
type ResetType string

const (
	ResetOn               ResetType = "On"
	ResetForceOff         ResetType = "ForceOff"
	ResetGracefulShutdown ResetType = "GracefulShutdown"
	ResetGracefulRestart  ResetType = "GracefulRestart"
	ResetForceRestart     ResetType = "ForceRestart"
	ResetNmi              ResetType = "Nmi"
	ResetForceOn          ResetType = "ForceOn"
	ResetPushPowerButton  ResetType = "PushPowerButton"
	ResetPowerCycle       ResetType = "PowerCycle"
	ResetSuspend          ResetType = "Suspend"
	ResetPause            ResetType = "Pause"
	ResetResume           ResetType = "Resume"
	ResetFullPowerCycle   ResetType = "FullPowerCycle"
)

// systemPowerControl is carbide_bmc_backend::power::system_power_control.
func systemPowerControl(reset ResetType) (SystemPowerControl, bool) {
	switch reset {
	case ResetOn:
		return PowerOn, true
	case ResetForceOff:
		return PowerForceOff, true
	case ResetGracefulShutdown:
		return PowerGracefulShutdown, true
	case ResetGracefulRestart:
		return PowerGracefulRestart, true
	case ResetForceRestart:
		return PowerForceRestart, true
	case ResetPowerCycle:
		return PowerPowerCycle, true
	case ResetFullPowerCycle:
		return PowerACPowercycle, true
	}
	return "", false
}

// PowerState is BackendPower::state (machine-controller's
// redfish::power_state): libredfish's `Reset` reads as PoweringOn and
// `Unknown` as nil.
func (a *Actions) PowerState(ctx context.Context) (*PowerState, error) {
	state, err := a.GetPowerState(ctx)
	if err != nil {
		return nil, err
	}
	switch state {
	case PowerStateReset:
		return ptr(PowerStatePoweringOn), nil
	case PowerStateUnknown:
		return nil, nil
	}
	return &state, nil
}

// SetPower is BackendPower::set (machine-controller's redfish::set_power). A
// reset type libredfish has no action for is PlatformError::Unsupported.
func (a *Actions) SetPower(ctx context.Context, reset ResetType) error {
	action, ok := systemPowerControl(reset)
	if !ok {
		return ctlAction(lrfPlatUnsupported())
	}
	if a.impl == implDell && action == PowerACPowercycle {
		return a.dellACPowercycle(ctx)
	}
	return a.Power(ctx, action)
}

// AcPowerCycleSupported is BackendPower::ac_power_cycle_supported. It makes
// no request.
func (a *Actions) AcPowerCycleSupported(_ context.Context) (bool, error) {
	return a.ACPowercycleSupportedByPower(), nil
}

// BootProgressType is bmc_platform::BootProgressTypes.
type BootProgressType string

const (
	BootProgressNone                                    BootProgressType = "None"
	BootProgressPrimaryProcessorInitializationStarted   BootProgressType = "PrimaryProcessorInitializationStarted"
	BootProgressBusInitializationStarted                BootProgressType = "BusInitializationStarted"
	BootProgressMemoryInitializationStarted             BootProgressType = "MemoryInitializationStarted"
	BootProgressSecondaryProcessorInitializationStarted BootProgressType = "SecondaryProcessorInitializationStarted"
	BootProgressPciResourceConfigStarted                BootProgressType = "PciResourceConfigStarted"
	BootProgressSystemHardwareInitializationComplete    BootProgressType = "SystemHardwareInitializationComplete"
	BootProgressSetupEntered                            BootProgressType = "SetupEntered"
	BootProgressOsBootStarted                           BootProgressType = "OsBootStarted"
	BootProgressOsRunning                               BootProgressType = "OsRunning"
	BootProgressOem                                     BootProgressType = "Oem"
)

// libredfishBootProgress maps the Redfish LastState values libredfish's
// BootProgressTypes accepts to the platform names.
var libredfishBootProgress = map[string]BootProgressType{
	"None":                                    BootProgressNone,
	"PrimaryProcessorInitializationStarted":   BootProgressPrimaryProcessorInitializationStarted,
	"BusInitializationStarted":                BootProgressBusInitializationStarted,
	"MemoryInitializationStarted":             BootProgressMemoryInitializationStarted,
	"SecondaryProcessorInitializationStarted": BootProgressSecondaryProcessorInitializationStarted,
	"PCIResourceConfigStarted":                BootProgressPciResourceConfigStarted,
	"SystemHardwareInitializationComplete":    BootProgressSystemHardwareInitializationComplete,
	"SetupEntered":                            BootProgressSetupEntered,
	"OSBootStarted":                           BootProgressOsBootStarted,
	"OSRunning":                               BootProgressOsRunning,
	"OEM":                                     BootProgressOem,
}

// BootProgress is bmc_platform::BootProgress.
type BootProgress struct {
	LastState    *BootProgressType
	OemLastState *string
}

// getSystem is Redfish::get_system.
func (a *Actions) getSystem(ctx context.Context) (jmap, string, *lrfError) {
	if a.implIn(implGiga, implLiteOn, implDelta) {
		return nil, "", a.unported("get_system")
	}
	api := "Systems/" + a.c.systemID + "/"
	system, err := a.c.get(ctx, api)
	return system, api, err
}

// BootProgress is BackendPower::boot_progress: the system's BootProgress,
// nil when it reports none. A BlueField's OEM state "OsIsRunning" reads as
// OsRunning.
func (a *Actions) BootProgress(ctx context.Context) (*BootProgress, error) {
	system, api, err := a.getSystem(ctx)
	if err != nil {
		return nil, ctlAction(err)
	}
	raw, ok := system["BootProgress"]
	if !ok || raw == nil {
		return nil, nil
	}
	fail := func(cause string) (*BootProgress, error) {
		return nil, ctlAction(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(raw), source: fmt.Errorf("%s", cause)})
	}
	progress, ok := raw.(map[string]any)
	if !ok {
		return fail("invalid type: expected struct BootProgress")
	}
	out := &BootProgress{}
	if v, ok := progress["OemLastState"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return fail("invalid type for OemLastState: expected a string")
		}
		out.OemLastState = &s
	}
	if v, ok := progress["LastState"]; ok && v != nil {
		s, _ := v.(string)
		state, known := libredfishBootProgress[s]
		if !known {
			return fail(fmt.Sprintf("unknown variant `%v` for BootProgressTypes", v))
		}
		out.LastState = &state
	}
	if out.OemLastState != nil && *out.OemLastState == "OsIsRunning" {
		out.LastState = ptr(BootProgressOsRunning)
	}
	return out, nil
}

// DidDpuFinishBooting is machine-controller's redfish::did_dpu_finish_booting.
func (a *Actions) DidDpuFinishBooting(ctx context.Context) (bool, *BootProgress, error) {
	progress, err := a.BootProgress(ctx)
	if err != nil {
		return false, nil, err
	}
	running := progress != nil && progress.LastState != nil && *progress.LastState == BootProgressOsRunning
	return running, progress, nil
}

// ---------------------------------------------------------------------------
// BMC event log, boot options, PCIe devices, firmware inventory
// ---------------------------------------------------------------------------

// BmcLogEntry is libredfish's model::sel::LogEntry.
type BmcLogEntry struct {
	ID           string
	Created      string
	EntryType    string
	Message      string
	Name         string
	Severity     string
	Description  *string
	EntryCode    *string
	SensorType   *string
	SensorNumber *int64
}

// GetBmcEventLog is Redfish::get_bmc_event_log: the system EventLog entries,
// filtered to `Created ge since` when since is given.
func (a *Actions) GetBmcEventLog(ctx context.Context, since *time.Time) ([]BmcLogEntry, error) {
	switch a.impl {
	case implNvidiaGBx00, implNvidiaDpu:
	case implGiga, implHpe, implLenovo:
		return nil, ctlAction(a.unported("get_bmc_event_log"))
	default:
		// Dell's override calls the standard implementation too.
		return nil, ctlAction(lrfNotSupported("BMC Event Log"))
	}
	api := "Systems/" + a.c.systemID + "/LogServices/EventLog/Entries"
	if since != nil {
		filter := "Created ge '" + since.UTC().Format("2006-01-02T15:04:05Z") + "'"
		api += "?$filter=" + rustURLEncode(filter)
	}
	body, err := a.c.get(ctx, api)
	if err != nil {
		return nil, ctlAction(err)
	}
	fail := func(cause string) ([]BmcLogEntry, error) {
		return nil, ctlAction(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(body), source: fmt.Errorf("%s", cause)})
	}
	// LogEntryCollection: Name, Description and Members are required.
	for _, key := range []string{"Name", "Description"} {
		if _, ok := jStr(body, key); !ok {
			return fail("missing field `" + key + "`")
		}
	}
	members, ok := jArr(body, "Members")
	if !ok {
		return fail("missing field `Members`")
	}
	entries := make([]BmcLogEntry, 0, len(members))
	for _, raw := range members {
		m := asMap(raw)
		entry := BmcLogEntry{
			Description: optString(m, "Description"), EntryCode: optString(m, "EntryCode"), SensorType: optString(m, "SensorType"),
		}
		for key, dst := range map[string]*string{
			"Created": &entry.Created, "EntryType": &entry.EntryType, "Id": &entry.ID,
			"Message": &entry.Message, "Name": &entry.Name, "Severity": &entry.Severity,
		} {
			s, ok := jStr(m, key)
			if !ok {
				return fail("missing field `" + key + "`")
			}
			*dst = s
		}
		if n, ok := jInt(m, "SensorNumber"); ok {
			entry.SensorNumber = &n
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// BootOption is libredfish's model::BootOption.
type BootOption struct {
	ID                  string
	Name                string
	DisplayName         string
	BootOptionReference string
	BootOptionEnabled   *bool
	UefiDevicePath      *string
	Alias               *string
	Description         *string
}

func validBootOption(m jmap) bool {
	return hasStrings(m, "BootOptionReference", "DisplayName", "Id", "Name")
}

func bootOptionFromMap(m jmap) BootOption {
	opt := BootOption{
		BootOptionEnabled: jBoolPtr(m, "BootOptionEnabled"), UefiDevicePath: optString(m, "UefiDevicePath"),
		Alias: optString(m, "Alias"), Description: optString(m, "Description"),
	}
	opt.ID, _ = jStr(m, "Id")
	opt.Name, _ = jStr(m, "Name")
	opt.DisplayName, _ = jStr(m, "DisplayName")
	opt.BootOptionReference, _ = jStr(m, "BootOptionReference")
	return opt
}

// GetBootOptions is Redfish::get_boot_options: the "@odata.id" of every
// member of the system's BootOptions collection.
func (a *Actions) GetBootOptions(ctx context.Context) ([]string, error) {
	if a.implIn(implGiga, implLiteOn, implDelta) {
		return nil, ctlAction(a.unported("get_boot_options"))
	}
	api := "Systems/" + a.c.systemID + "/BootOptions"
	body, err := a.c.get(ctx, api)
	if err != nil {
		return nil, ctlAction(err)
	}
	members, ok := jArr(body, "Members")
	if !ok {
		return nil, ctlAction(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(body),
			source: fmt.Errorf("missing field `Members`")})
	}
	ids := make([]string, 0, len(members))
	for _, raw := range members {
		id, ok := jStr(asMap(raw), "@odata.id")
		if !ok {
			return nil, ctlAction(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(body),
				source: fmt.Errorf("missing field `@odata.id`")})
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// GetBootOption is Redfish::get_boot_option.
func (a *Actions) GetBootOption(ctx context.Context, optionID string) (*BootOption, error) {
	opt, err := a.getBootOption(ctx, optionID)
	if err != nil {
		return nil, ctlAction(err)
	}
	return opt, nil
}

func (a *Actions) getBootOption(ctx context.Context, optionID string) (*BootOption, *lrfError) {
	if a.implIn(implGiga, implLiteOn, implDelta) {
		return nil, a.unported("get_boot_option")
	}
	api := "Systems/" + a.c.systemID + "/BootOptions/" + optionID
	body, err := a.c.get(ctx, api)
	if err != nil {
		return nil, err
	}
	if !validBootOption(body) {
		return nil, &lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(body),
			source: fmt.Errorf("missing a required BootOption field (BootOptionReference, DisplayName, Id, Name)")}
	}
	opt := bootOptionFromMap(body)
	return &opt, nil
}

// PCIeDevice is the part of libredfish's model::PCIeDevice the machine
// controller logs.
type PCIeDevice struct {
	ID              string
	Manufacturer    string
	Name            *string
	Description     *string
	FirmwareVersion *string
	PartNumber      *string
	SerialNumber    *string
	GPUVendor       *string
	State           string
}

// PcieDevices is Redfish::pcie_devices (RedfishStandard): the enabled PCIe
// devices with an id and a manufacturer of every chassis the system links
// to, sorted by manufacturer. A chassis whose collection cannot be read
// contributes nothing.
func (a *Actions) PcieDevices(ctx context.Context) ([]PCIeDevice, error) {
	if a.implIn(implViking, implGiga, implHpe, implNvidiaGBSwitch, implNvidiaGH200, implSupermicro, implLiteOn, implDelta) {
		return nil, ctlAction(a.unported("pcie_devices"))
	}
	system, _, err := a.getSystem(ctx)
	if err != nil {
		return nil, ctlAction(err)
	}
	chassisIDs := []string{a.c.systemID}
	if links, ok := jArr(jObj(system, "Links"), "Chassis"); ok {
		chassisIDs = chassisIDs[:0]
		for _, raw := range links {
			if id, ok := jStr(asMap(raw), "@odata.id"); ok {
				chassisIDs = append(chassisIDs, lastSegment(strings.Trim(id, "/")))
			}
		}
	}
	devices := []PCIeDevice{}
	for _, chassis := range chassisIDs {
		body, url, err := a.getCollection(ctx, "/redfish/v1/Chassis/"+chassis+"/PCIeDevices/")
		if err != nil {
			continue
		}
		members, err := collectionMembers(body, url, "PCIeDevice", nil)
		if err != nil {
			continue
		}
		for _, m := range members {
			id, hasID := jStr(m, "Id")
			manufacturer, hasManufacturer := jStr(m, "Manufacturer")
			state, _ := jStr(jObj(m, "Status"), "State")
			if !hasID || !hasManufacturer || !strings.Contains(strings.ToLower(state), "enabled") {
				continue
			}
			devices = append(devices, PCIeDevice{
				ID: id, Manufacturer: manufacturer, State: state, Name: optString(m, "Name"), Description: optString(m, "Description"),
				FirmwareVersion: optString(m, "FirmwareVersion"), PartNumber: optString(m, "PartNumber"),
				SerialNumber: optString(m, "SerialNumber"), GPUVendor: optString(m, "GPUVendor"),
			})
		}
	}
	sort.SliceStable(devices, func(i, j int) bool { return devices[i].Manufacturer < devices[j].Manufacturer })
	return devices, nil
}

// SoftwareInventory is libredfish's model::software_inventory::SoftwareInventory.
type SoftwareInventory struct {
	ID          string
	Version     *string
	Description *string
	ReleaseDate *string
}

// GetSoftwareInventories is Redfish::get_software_inventories: the firmware
// inventory ids.
func (a *Actions) GetSoftwareInventories(ctx context.Context) ([]string, error) {
	ids, err := a.getSoftwareInventories(ctx)
	return ids, ctlErr(err)
}

func (a *Actions) getSoftwareInventories(ctx context.Context) ([]string, *lrfError) {
	if a.implIn(implViking, implGiga, implSushy) {
		return nil, a.unported("get_software_inventories")
	}
	return a.c.getMembers(ctx, "UpdateService/FirmwareInventory")
}

// GetFirmware is Redfish::get_firmware. A GB200 BMC prefixes versions with
// "GB200Nvl-", which is trimmed.
func (a *Actions) GetFirmware(ctx context.Context, id string) (*SoftwareInventory, error) {
	inv, err := a.getFirmware(ctx, id)
	if err != nil {
		return nil, ctlAction(err)
	}
	return inv, nil
}

func (a *Actions) getFirmware(ctx context.Context, id string) (*SoftwareInventory, *lrfError) {
	if a.implIn(implGiga, implLenovo, implVeraRubin) {
		return nil, a.unported("get_firmware")
	}
	api := "UpdateService/FirmwareInventory/" + id
	body, err := a.c.get(ctx, api)
	if err != nil {
		return nil, err
	}
	invID, ok := jStr(body, "Id")
	if !ok {
		return nil, &lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(body), source: fmt.Errorf("missing field `Id`")}
	}
	inv := &SoftwareInventory{ID: invID, Version: optString(body, "Version"), Description: optString(body, "Description"),
		ReleaseDate: optString(body, "ReleaseDate")}
	if a.impl == implNvidiaGBx00 && inv.Version != nil {
		inv.Version = ptr(strings.TrimPrefix(*inv.Version, "GB200Nvl-"))
	}
	return inv, nil
}

// ---------------------------------------------------------------------------
// BIOS attributes shared by the vendor paths
// ---------------------------------------------------------------------------

// bios is Redfish::bios: the Bios resource.
func (a *Actions) bios(ctx context.Context) (jmap, *lrfError) {
	if a.implIn(implGiga, implNvidiaGBSwitch) {
		return nil, a.unported("bios")
	}
	return a.c.get(ctx, "Systems/"+a.c.systemID+"/Bios")
}

// biosAttributes is RedfishStandard::bios_attributes: the value of
// "Attributes" (any JSON value), through the standard `bios`.
func (a *Actions) biosAttributes(ctx context.Context) (any, *lrfError) {
	url := "Systems/" + a.c.systemID + "/Bios"
	body, err := a.c.get(ctx, url)
	if err != nil {
		return nil, err
	}
	attrs, ok := body["Attributes"]
	if !ok {
		return nil, lrfMissing("Attributes", url)
	}
	return attrs, nil
}

// changeBiosPassword is RedfishStandard::change_bios_password (the vendors
// ported here are not HPE, whose action path differs).
func (a *Actions) changeBiosPassword(ctx context.Context, name, current, replacement string) *lrfError {
	api := "Systems/" + a.c.systemID + "/Bios/Actions/Bios.ChangePassword"
	return a.post(ctx, api, map[string]string{"PasswordName": name, "OldPassword": current, "NewPassword": replacement}, false)
}

// changeUefiPassword is Redfish::change_uefi_password: the vendor job id, if
// the change started one.
func (a *Actions) changeUefiPassword(ctx context.Context, current, replacement string) (*string, *lrfError) {
	switch a.impl {
	case implStandard, implSupermicro:
		return nil, a.changeBiosPassword(ctx, "AdministratorPassword", current, replacement)
	case implNvidiaGBx00:
		return nil, a.changeBiosPassword(ctx, "AdminPassword", current, replacement)
	case implNvidiaDpu:
		body := map[string]any{"Attributes": map[string]string{"CurrentUefiPassword": current, "UefiPassword": replacement}}
		return nil, a.c.patch(ctx, "Systems/"+a.c.systemID+"/Bios/Settings", body)
	case implDell:
		locked, err := a.dellIsLockdown(ctx)
		if err != nil {
			return nil, err
		}
		if locked {
			return nil, &lrfError{kind: lrfxLockdown}
		}
		if err := a.dellDeleteJobQueue(ctx); err != nil {
			return nil, err
		}
		if err := a.changeBiosPassword(ctx, "SetupPassword", current, replacement); err != nil {
			return nil, err
		}
		job, err := a.dellCreateBiosConfigJob(ctx)
		if err != nil {
			return nil, err
		}
		return &job, nil
	}
	return nil, a.unported("change_uefi_password")
}

// ChangeUefiPassword is BackendBios::change_uefi_password. Both passwords are
// redacted from a returned error.
func (a *Actions) ChangeUefiPassword(ctx context.Context, currentPassword, newPassword string) (DriverOutcome, error) {
	job, err := a.changeUefiPassword(ctx, currentPassword, newPassword)
	if err != nil {
		return DriverOutcome{}, ctlAction(redactPasswords(err, currentPassword, newPassword))
	}
	return idracOutcome(job), nil
}

// ClearUefiPassword is BackendBios::clear_uefi_password.
func (a *Actions) ClearUefiPassword(ctx context.Context, currentPassword string) (DriverOutcome, error) {
	var job *string
	var err *lrfError
	switch a.impl {
	case implStandard, implNvidiaGBx00, implNvidiaDpu:
		job, err = a.changeUefiPassword(ctx, currentPassword, "")
	case implDell:
		if job, err = a.changeUefiPassword(ctx, currentPassword, ""); err != nil {
			// libredfish falls back to ImportSystemConfiguration here.
			err = &lrfError{kind: lrfxUnported, text: "dell::Bmc::clear_uefi_password_via_import (after change_uefi_password failed: " +
				redactPasswords(err, currentPassword).Error() + ")"}
		}
	default:
		err = a.unported("clear_uefi_password")
	}
	if err != nil {
		return DriverOutcome{}, ctlAction(redactPasswords(err, currentPassword))
	}
	return idracOutcome(job), nil
}

// DpuExposesUefiPassword is BackendBios::dpu_exposes_uefi_password: whether
// the Bios resource has an Attributes object with a CurrentUefiPassword key.
func (a *Actions) DpuExposesUefiPassword(ctx context.Context) (bool, error) {
	body, err := a.bios(ctx)
	if err != nil {
		return false, ctlAction(err)
	}
	attrs, ok := body["Attributes"].(map[string]any)
	if !ok {
		return false, nil
	}
	_, ok = attrs["CurrentUefiPassword"]
	return ok, nil
}

// BiosReset is BackendBios::reset (Redfish::reset_bios).
func (a *Actions) BiosReset(ctx context.Context) error {
	switch a.impl {
	case implNvidiaGBx00, implDell:
		// RedfishStandard::factory_reset_bios.
		return ctlErr(a.post(ctx, "Systems/"+a.c.systemID+"/Bios/Actions/Bios.ResetBios", map[string]string{}, false))
	case implNvidiaDpu:
		body := map[string]any{"Attributes": map[string]bool{"ResetEfiVars": true}}
		return ctlErr(a.c.patch(ctx, "Systems/"+a.c.systemID+"/Bios/Settings", body))
	case implStandard, implVeraRubin, implLiteOn, implDelta:
		return ctlErr(lrfNotSupported("reset_bios is vendor specific and not available on this platform"))
	}
	return ctlErr(a.unported("reset_bios"))
}

// RotateUefiPasswordCandidates is machine-controller's
// uefi_password::rotate_uefi_password_candidates: the first current-password
// candidate the BMC accepts wins; the last error is returned when none does.
func (a *Actions) RotateUefiPasswordCandidates(ctx context.Context, candidates []string, newPassword string) (DriverOutcome, error) {
	if len(candidates) == 0 {
		panic("RotateUefiPasswordCandidates requires at least one candidate")
	}
	var last error
	for _, candidate := range candidates {
		outcome, err := a.ChangeUefiPassword(ctx, candidate, newPassword)
		if err == nil {
			return outcome, nil
		}
		last = err
	}
	return DriverOutcome{}, last
}

// SetHostUefiPassword is machine-controller's
// uefi_password::set_host_uefi_password: the vendor job id, nil when the
// change needs none.
func (a *Actions) SetHostUefiPassword(ctx context.Context, sitePassword string) (*string, error) {
	outcome, err := a.RotateUefiPasswordCandidates(ctx, []string{"", sitePassword}, sitePassword)
	if err != nil {
		return nil, err
	}
	return outcome.VendorJobID(), nil
}

// SetDpuUefiPassword is machine-controller's
// uefi_password::set_dpu_uefi_password with the factory password already
// read (read_dpu_factory_default: the stored DpuUefi hardware default, else
// "bluefield"). It reports whether a password was staged.
func (a *Actions) SetDpuUefiPassword(ctx context.Context, factoryPassword, sitePassword string) (bool, error) {
	exposed, err := a.DpuExposesUefiPassword(ctx)
	if err != nil || !exposed {
		return false, err
	}
	if _, err := a.ChangeUefiPassword(ctx, factoryPassword, sitePassword); err != nil {
		if actionErr, ok := err.(*ActionError); ok && actionErr.IsUnsupported() {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// Secure boot (BackendSecureBoot)
// ---------------------------------------------------------------------------

// SecureBootStatus is bmc_platform::SecureBootStatus.
type SecureBootStatus string

const (
	SecureBootEnabled  SecureBootStatus = "Enabled"
	SecureBootDisabled SecureBootStatus = "Disabled"
	SecureBootPending  SecureBootStatus = "Pending"
)

// getSecureBoot is Redfish::get_secure_boot reduced to SecureBootEnable and
// SecureBootCurrentBoot ("Enabled" is true).
func (a *Actions) getSecureBoot(ctx context.Context) (enable, current *bool, err *lrfError) {
	if a.implIn(implGiga, implNvidiaGBSwitch) {
		return nil, nil, a.unported("get_secure_boot")
	}
	api := "Systems/" + a.c.systemID + "/SecureBoot"
	body, err := a.c.get(ctx, api)
	if err != nil {
		return nil, nil, err
	}
	fail := func(cause string) (*bool, *bool, *lrfError) {
		return nil, nil, &lrfError{kind: lrfJSONDeserialize, url: a.c.url(api), body: jsonText(body), source: fmt.Errorf("%s", cause)}
	}
	if raw, ok := body["SecureBootEnable"]; ok && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return fail("invalid type for SecureBootEnable: expected a boolean")
		}
		enable = &b
	}
	if raw, ok := body["SecureBootCurrentBoot"]; ok && raw != nil {
		switch raw {
		case "Enabled":
			current = ptr(true)
		case "Disabled":
			current = ptr(false)
		default:
			return fail(fmt.Sprintf("unknown variant `%v`, expected `Enabled` or `Disabled`", raw))
		}
	}
	return enable, current, nil
}

// SecureBootStatus is BackendSecureBoot::status: Pending while the configured
// and the active state differ, NotReady when the BMC reports neither.
func (a *Actions) SecureBootStatus(ctx context.Context) (SecureBootStatus, error) {
	configured, active, err := a.getSecureBoot(ctx)
	if err != nil {
		return "", ctlAction(err)
	}
	if configured == nil || active == nil {
		return "", ctlAction(&lrfError{kind: lrfxPlatNotReady, text: "SecureBootEnable or SecureBootCurrentBoot is absent"})
	}
	switch {
	case *configured != *active:
		return SecureBootPending, nil
	case *configured:
		return SecureBootEnabled, nil
	}
	return SecureBootDisabled, nil
}

// setSecureBoot is Redfish::enable_secure_boot / disable_secure_boot.
func (a *Actions) setSecureBoot(ctx context.Context, enable bool) *lrfError {
	switch a.impl {
	case implAmi, implViking, implGiga, implNvidiaGBSwitch:
		if enable {
			return a.unported("enable_secure_boot")
		}
		return a.unported("disable_secure_boot")
	case implNvidiaGBx00:
		gb300, err := a.gbx00IsSupermicroGb300(ctx)
		if err != nil {
			return err
		}
		if gb300 {
			return lrfNotSupported("Supermicro GB300 does not expose SecureBootEnable")
		}
	}
	return a.c.patch(ctx, "Systems/"+a.c.systemID+"/SecureBoot", map[string]bool{"SecureBootEnable": enable})
}

// SetSecureBoot is BackendSecureBoot::set with
// `SecureBootUpdate { secure_boot_enable: Some(enable) }`.
func (a *Actions) SetSecureBoot(ctx context.Context, enable bool) error {
	return ctlErr(a.setSecureBoot(ctx, enable))
}

// HasPlatformKey is BackendSecureBoot::has_platform_key: whether the PK
// database lists a certificate.
func (a *Actions) HasPlatformKey(ctx context.Context) (bool, error) {
	if a.implIn(implGiga, implNvidiaGBSwitch, implNvidiaGH200, implLiteOn, implDelta) {
		return false, ctlAction(a.unported("get_secure_boot_certificates"))
	}
	ids, err := a.c.getMembers(ctx, "Systems/"+a.c.systemID+"/SecureBoot/SecureBootDatabases/PK/Certificates")
	if err != nil {
		return false, ctlAction(err)
	}
	return len(ids) > 0, nil
}

// AddPlatformKey is BackendSecureBoot::add_platform_key: the upload answers
// a Task, returned as the accepted work.
func (a *Actions) AddPlatformKey(ctx context.Context, pem string) (DriverOutcome, error) {
	if a.implIn(implGiga, implNvidiaGBSwitch, implLiteOn, implDelta, implSushy) {
		return DriverOutcome{}, ctlAction(a.unported("add_secure_boot_certificate"))
	}
	api := "Systems/" + a.c.systemID + "/SecureBoot/SecureBootDatabases/PK/Certificates"
	_, text, _, err := a.reqH(ctx, http.MethodPost, api, map[string]string{"CertificateString": pem, "CertificateType": "PEM"}, nil)
	if err != nil {
		return DriverOutcome{}, ctlAction(err)
	}
	if len(text) == 0 {
		return DriverOutcome{}, ctlAction(&lrfError{kind: lrfNoContent})
	}
	body, err := a.c.decodeObject(api, text)
	if err != nil {
		return DriverOutcome{}, ctlAction(err)
	}
	task, err := a.decodeTask(api, body)
	if err != nil {
		return DriverOutcome{}, ctlAction(err)
	}
	return DriverOutcome{References: []OperationReference{RedfishTask(task.ID)}}, nil
}

// ---------------------------------------------------------------------------
// Lockdown (BackendLockdown)
// ---------------------------------------------------------------------------

// LockdownState is bmc_platform::LockdownState.
type LockdownState string

const (
	LockdownStateEnabled  LockdownState = "Enabled"
	LockdownStateDisabled LockdownState = "Disabled"
	LockdownStatePartial  LockdownState = "Partial"
	LockdownStateUnknown  LockdownState = "Unknown"
)

// LockdownStatus is bmc_platform::LockdownStatus. The libredfish backend
// reports only the aggregate; Host and Bmc are always Unknown.
type LockdownStatus struct {
	Aggregate LockdownState
	Message   string
	Host      LockdownState
	Bmc       LockdownState
}

// LockdownScope is bmc_platform::LockdownScope.
type LockdownScope int

const (
	LockdownScopeAll LockdownScope = iota
	LockdownScopeBmc
	LockdownScopeBmcSystemLockdown
	LockdownScopeHost
)

// LockdownDesiredState is bmc_platform::LockdownDesiredState.
type LockdownDesiredState int

const (
	LockdownDesiredEnabled LockdownDesiredState = iota
	LockdownDesiredDisabled
)

// libStatus is libredfish::Status.
type libStatus struct {
	state   LockdownState
	message string
}

func (a *Actions) lockdownStatus(ctx context.Context) (libStatus, *lrfError) {
	switch a.impl {
	case implDell:
		return a.dellLockdownStatus(ctx)
	case implAmi, implViking, implGiga, implHpe, implLenovo, implSupermicro, implSushy:
		return libStatus{}, a.unported("lockdown_status")
	}
	return libStatus{}, lrfNotSupported("lockdown_status")
}

// LockdownStatus is BackendBmc::lockdown_status: nil on a platform without
// lockdown (libredfish answers NotSupported).
func (a *Actions) LockdownStatus(ctx context.Context) (*LockdownStatus, error) {
	status, err := a.lockdownStatus(ctx)
	if err != nil {
		if err.kind == lrfxNotSupported {
			return nil, nil
		}
		return nil, ctlAction(err)
	}
	return &LockdownStatus{Aggregate: status.state, Message: status.message, Host: LockdownStateUnknown, Bmc: LockdownStateUnknown}, nil
}

func (a *Actions) setLockdown(ctx context.Context, scope LockdownScope, enable bool) *lrfError {
	switch scope {
	case LockdownScopeAll:
		// Redfish::lockdown.
		switch a.impl {
		case implNvidiaGBx00:
			// OpenBMC does not provide a lockdown.
			return nil
		case implDell:
			return a.dellLockdown(ctx, enable)
		case implStandard, implNvidiaDpu:
			return lrfNotSupported("lockdown")
		}
		return a.unported("lockdown")
	case LockdownScopeBmc:
		// Redfish::lockdown_bmc.
		switch a.impl {
		case implDell:
			return a.dellLockdownBmc(ctx, enable)
		case implAmi, implGiga, implLenovo, implSupermicro:
			return a.unported("lockdown_bmc")
		}
		return nil
	case LockdownScopeBmcSystemLockdown:
		// Redfish::set_idrac_lockdown.
		switch a.impl {
		case implDell:
			return a.dellSetIdracLockdown(ctx, enable)
		case implGiga:
			return a.unported("set_idrac_lockdown")
		}
		return lrfNotSupported("set_idrac_lockdown")
	}
	return lrfPlatUnsupported()
}

// SetLockdown is BackendBmc::set_lockdown: whether the platform has that
// control. Without it (libredfish NotSupported, or the Host scope) nothing
// changes and the answer is false.
func (a *Actions) SetLockdown(ctx context.Context, scope LockdownScope, desired LockdownDesiredState) (bool, error) {
	err := a.setLockdown(ctx, scope, desired == LockdownDesiredEnabled)
	if err != nil {
		if err.kind == lrfxNotSupported || err.kind == lrfxPlatUnsupported {
			return false, nil
		}
		return false, ctlAction(err)
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// DPU (BackendDpu)
// ---------------------------------------------------------------------------

// NicMode is bmc_platform::NicMode.
type NicMode string

const (
	NicModeDpu NicMode = "Dpu"
	NicModeNic NicMode = "Nic"
)

// HostPrivilegeLevel is bmc_platform::HostPrivilegeLevel.
type HostPrivilegeLevel string

const (
	HostPrivilegePrivileged HostPrivilegeLevel = "Privileged"
	HostPrivilegeRestricted HostPrivilegeLevel = "Restricted"
)

// dpuIsBf2 is nvidia_dpu::Bmc::is_bf2: chassis Card1 has no Model or one
// naming a BlueField 2.
func (a *Actions) dpuIsBf2(ctx context.Context) (bool, *lrfError) {
	chassis, err := a.c.getChassis(ctx, "Card1")
	if err != nil {
		return false, err
	}
	model, ok := jStr(chassis, "Model")
	return !ok || strings.Contains(strings.ToLower(model), "bluefield 2"), nil
}

// dpuBmcFirmwareVersion is nvidia_dpu::Bmc::get_bmc_firmware_version.
func (a *Actions) dpuBmcFirmwareVersion(ctx context.Context) (string, *lrfError) {
	ids, err := a.getSoftwareInventories(ctx)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		if !strings.Contains(id, "BMC_Firmware") {
			continue
		}
		inv, err := a.getFirmware(ctx, id)
		if err != nil {
			return "", err
		}
		if inv.Version == nil {
			return "", lrfMissing("BMC_Firmware", "UpdateService/FirmwareInventory/"+id)
		}
		return *inv.Version, nil
	}
	return "", lrfMissing("BMC_Firmware", "UpdateService/FirmwareInventory")
}

// SetNicMode is BackendDpu::set_nic_mode.
func (a *Actions) SetNicMode(ctx context.Context, mode NicMode) error {
	switch a.impl {
	case implNvidiaDpu:
	case implGiga:
		return ctlErr(a.unported("set_nic_mode"))
	default:
		return ctlErr(lrfNotSupported("set_nic_mode"))
	}
	version, err := a.dpuBmcFirmwareVersion(ctx)
	if err != nil {
		return ctlErr(err)
	}
	if cmp, ok := CompareVersions(version, "BF-23.10-5"); ok && cmp < 0 {
		return ctlErr(lrfNotSupported(fmt.Sprintf("cannot set nic mode on this DPU (bmc fw: %s)", version)))
	}
	value := "DpuMode"
	if mode == NicModeNic {
		value = "NicMode"
	}
	bf2, err := a.dpuIsBf2(ctx)
	if err != nil {
		return ctlErr(err)
	}
	if bf2 {
		body := map[string]any{"Attributes": map[string]string{"NicMode": value}}
		return ctlErr(a.c.patch(ctx, "Systems/"+a.c.systemID+"/Bios/Settings", body))
	}
	return ctlErr(a.post(ctx, "Systems/"+a.c.systemID+"/Oem/Nvidia/Actions/Mode.Set", map[string]string{"Mode": value}, false))
}

func (a *Actions) setHostRshim(ctx context.Context, enabled bool) *lrfError {
	switch a.impl {
	case implNvidiaDpu:
	case implGiga:
		return a.unported("set_host_rshim")
	default:
		return lrfNotSupported("set_host_rshim")
	}
	bf2, err := a.dpuIsBf2(ctx)
	if err != nil || bf2 {
		return err
	}
	return a.post(ctx, "Systems/"+a.c.systemID+"/Oem/Nvidia/Actions/HostRshim.Set",
		map[string]string{"HostRshim": enabledDisabled(enabled)}, false)
}

// SetHostRshim is BackendDpu::set_host_rshim. A BlueField-2 has no such
// control and reports success without a request.
func (a *Actions) SetHostRshim(ctx context.Context, enabled bool) error {
	return ctlErr(a.setHostRshim(ctx, enabled))
}

// EnableBmcRshim is BackendDpu::enable_bmc_rshim (Redfish::enable_rshim_bmc).
func (a *Actions) EnableBmcRshim(ctx context.Context) error { return a.EnableRshimBmc(ctx) }

// dpuPatchBiosAttribute is the two-name PATCH nvidia_dpu uses for
// HostPrivilegeLevel and InternalCPUModel: DPU BMC 24.10 dropped the spaces
// from attribute names. A first answer that is an HTTP error naming the key
// is followed by the spaced name; any other error ends the call.
func (a *Actions) dpuPatchBiosAttribute(ctx context.Context, key, spacedKey, value string) *lrfError {
	api := "Systems/" + a.c.systemID + "/Bios/Settings"
	err := a.c.patch(ctx, api, map[string]any{"Attributes": map[string]string{key: value}})
	if err == nil {
		return nil
	}
	if err.kind != lrfHTTPErrorCode || !strings.Contains(err.body, key) {
		return err
	}
	return a.c.patch(ctx, api, map[string]any{"Attributes": map[string]string{spacedKey: value}})
}

func (a *Actions) setHostPrivilegeLevel(ctx context.Context, level HostPrivilegeLevel) *lrfError {
	switch a.impl {
	case implNvidiaDpu:
		return a.dpuPatchBiosAttribute(ctx, "HostPrivilegeLevel", "Host Privilege Level", string(level))
	case implGiga:
		return a.unported("set_host_privilege_level")
	}
	return lrfNotSupported("set_host_privilege_level")
}

// SetHostPrivilegeLevel is BackendDpu::set_host_privilege_level.
func (a *Actions) SetHostPrivilegeLevel(ctx context.Context, level HostPrivilegeLevel) error {
	return ctlErr(a.setHostPrivilegeLevel(ctx, level))
}

// ---------------------------------------------------------------------------
// Storage (BackendStorage)
// ---------------------------------------------------------------------------

// BootController is bmc_platform::BootController.
type BootController struct {
	ID         string
	DriveCount *int
}

// BootController is BackendStorage::boot_controller
// (crates/bmc-backend/src/storage.rs:47). Only Dell has a boot controller
// (BOSS); every other libredfish vendor answers None, except GigaComputing,
// whose implementation is not ported.
func (a *Actions) BootController(ctx context.Context) (*BootController, error) {
	switch a.impl {
	case implGiga:
		return nil, ctlAction(a.unported("get_boss_controller"))
	case implDell:
		controller, err := a.dellGetBossController(ctx)
		if err != nil {
			return nil, ctlAction(err)
		}
		return controller, nil
	}
	return nil, nil
}

// dellGetBossController is dell::Bmc::get_boss_controller (libredfish
// src/dell.rs:2130): the first member of the system's Storage collection
// whose @odata.id contains "BOSS", with the number of drives its own resource
// reports. A controller whose resource cannot be read keeps its id and has an
// unknown drive count.
func (a *Actions) dellGetBossController(ctx context.Context) (*BootController, *lrfError) {
	url := "Systems/System.Embedded.1/Storage"
	collection, err := a.c.get(ctx, url)
	if err != nil {
		return nil, err
	}
	members, ok := jArr(collection, "Members")
	if !ok {
		return nil, &lrfError{kind: lrfMissingKey, text: "Members", url: url}
	}
	for _, member := range members {
		odataID, ok := jStr(asMap(member), "@odata.id")
		if !ok {
			return nil, &lrfError{kind: lrfInvalidKeyType, text: "Members", expectedType: "alloc::vec::Vec<libredfish::model::ODataId>", url: url}
		}
		if !strings.Contains(odataID, "BOSS") {
			continue
		}
		id := odataID[strings.LastIndexByte(odataID, '/')+1:]
		controller := &BootController{ID: id}
		storage, err := a.c.get(ctx, "Systems/System.Embedded.1/Storage/"+id)
		if err != nil {
			slog.Warn("Could not read Dell BOSS controller details; returning unknown drives",
				"bmc_ip", a.c.ep.urlHost, "boss_controller_id", id, "error", bossControllerReadErrorText(err))
			return controller, nil
		}
		// BossControllerStorage.drives: a missing or null Drives is None.
		if drives, ok := jArr(storage, "Drives"); ok {
			count := len(drives)
			controller.DriveCount = &count
		}
		return controller, nil
	}
	return nil, nil
}

// bossControllerReadErrorText is boss_controller_read_error_text (libredfish
// src/dell.rs:100).
func bossControllerReadErrorText(err *lrfError) string {
	switch err.kind {
	case lrfNetworkError:
		if isTimeoutErr(err.source) {
			return "network timeout"
		}
		return "network error"
	case lrfHTTPErrorCode:
		return fmt.Sprintf("HTTP %d", err.status)
	case lrfJSONDeserialize:
		return "response deserialization failed"
	case lrfNoContent:
		return "empty response body"
	case lrfUnnecessaryOperation:
		return "HTTP 409"
	case lrfPasswordChangeRequired:
		return "password change required"
	}
	return "unexpected Redfish error"
}

// DecommissionController is BackendStorage::decommission_controller.
func (a *Actions) DecommissionController(ctx context.Context, controllerID string) (DriverOutcome, error) {
	if a.implIn(implDell, implGiga) {
		return DriverOutcome{}, ctlAction(a.unported("decommission_storage_controller"))
	}
	return DriverOutcome{}, ctlAction(lrfNotSupported("decommission_storage_controller"))
}

// CreateVolume is BackendStorage::create_volume.
func (a *Actions) CreateVolume(ctx context.Context, controllerID, volumeName string) (DriverOutcome, error) {
	if a.implIn(implDell, implGiga) {
		return DriverOutcome{}, ctlAction(a.unported("create_storage_volume"))
	}
	return DriverOutcome{}, ctlAction(lrfNotSupported("create_storage_volume"))
}

// ---------------------------------------------------------------------------
// BMC control (BackendBmcControl)
// ---------------------------------------------------------------------------

// ResetToFactoryDefaults is BackendBmcControl::reset_to_factory_defaults
// (Redfish::bmc_reset_to_defaults).
func (a *Actions) ResetToFactoryDefaults(ctx context.Context) error {
	if a.implIn(implGiga, implHpe, implSupermicro, implLiteOn) {
		return ctlErr(a.unported("bmc_reset_to_defaults"))
	}
	key := "ResetType"
	if a.impl == implNvidiaDpu {
		key = "ResetToDefaultsType"
	}
	return ctlErr(a.post(ctx, "Managers/"+a.c.managerID+"/Actions/Manager.ResetToDefaults", map[string]string{key: "ResetAll"}, false))
}

// IpmiOverLanEnabled is BackendBmcControl::ipmi_over_lan_enabled.
func (a *Actions) IpmiOverLanEnabled(ctx context.Context) (bool, error) {
	if a.impl == implGiga {
		return false, ctlAction(a.unported("is_ipmi_over_lan_enabled"))
	}
	protocol, err := a.c.get(ctx, "Managers/"+a.c.managerID+"/NetworkProtocol")
	if err != nil {
		return false, ctlAction(err)
	}
	ipmi := jObj(protocol, "IPMI")
	if ipmi == nil {
		// libredfish appends the Debug of the whole ManagerNetworkProtocol.
		return false, actionGeneric("ipmi is None in the server's network service settings: " + jsonText(protocol))
	}
	enabled, ok := jBool(ipmi, "ProtocolEnabled")
	if !ok {
		return false, actionGeneric("protocol_enabled is None in the server's ipmi status: " + jsonText(ipmi))
	}
	return enabled, nil
}

// SetIpmiOverLan is BackendBmcControl::set_ipmi_over_lan.
func (a *Actions) SetIpmiOverLan(ctx context.Context, enabled bool) error {
	if a.implIn(implAmi, implGiga) {
		return ctlErr(a.unported("enable_ipmi_over_lan"))
	}
	body := map[string]any{"IPMI": map[string]bool{"ProtocolEnabled": enabled}}
	return ctlErr(a.c.patch(ctx, "Managers/"+a.c.managerID+"/NetworkProtocol", body))
}

// ControlsHostManagementNetworkAccess is
// BackendBmcControl::controls_host_management_network_access: whether the
// service root is a Vera Rubin's.
func (a *Actions) ControlsHostManagementNetworkAccess(ctx context.Context) (bool, error) {
	if a.impl == implGiga {
		return false, ctlAction(a.unported("get_service_root"))
	}
	root, err := a.c.getServiceRoot(ctx)
	if err != nil {
		return false, ctlAction(err)
	}
	return root.vendor() == VendorVeraRubin, nil
}

// SetHostManagementNetworkAccess is
// BackendBmcControl::set_host_management_network_access
// (Redfish::set_enable_onboard_nics): libredfish answers Ok without a request
// on every vendor but Vera Rubin, whose implementation is not ported.
func (a *Actions) SetHostManagementNetworkAccess(_ context.Context, enabled bool) error {
	if a.impl == implVeraRubin {
		return ctlErr(a.unported("set_enable_onboard_nics(" + enabledDisabled(enabled) + ")"))
	}
	return nil
}

const (
	gb200HostInterfaceID         = "hostusb0"
	gb200HostInterfaceAddress    = "10.0.1.1"
	gb200HostInterfaceSubnetMask = "255.255.255.0"
	gb200HostInterfaceGateway    = "0.0.0.0"
)

type staticIPv4Status int

const (
	staticIPv4Present staticIPv4Status = iota
	staticIPv4Missing
	staticIPv4Conflicting
)

func (a *Actions) gb200HostInterfaceURL() string {
	return "Managers/" + a.c.managerID + "/EthernetInterfaces/" + gb200HostInterfaceID
}

// gb200HostInterfaceForRepair is carbide_redfish's
// get_gb200_host_interface_for_repair: the static IPv4 state and the
// response headers.
func (a *Actions) gb200HostInterfaceForRepair(ctx context.Context) (staticIPv4Status, http.Header, *lrfError) {
	url := a.gb200HostInterfaceURL()
	_, text, hdr, err := a.reqH(ctx, http.MethodGet, url, nil, nil)
	if err != nil {
		return 0, nil, err
	}
	if len(text) == 0 {
		return 0, nil, &lrfError{kind: lrfNoContent}
	}
	body, err := a.c.decodeObject(url, text)
	if err != nil {
		return 0, nil, err
	}
	raw, ok := body["IPv4StaticAddresses"]
	if !ok || raw == nil {
		return 0, nil, lrfGeneric(fmt.Sprintf("manager interface %s did not report IPv4StaticAddresses; refusing to change it", url))
	}
	addresses, ok := raw.([]any)
	if !ok {
		return 0, nil, &lrfError{kind: lrfJSONDeserialize, url: a.c.url(url), body: string(text),
			source: fmt.Errorf("invalid type for IPv4StaticAddresses: expected a sequence")}
	}
	switch len(addresses) {
	case 0:
		return staticIPv4Missing, hdr, nil
	case 1:
		address := asMap(addresses[0])
		ip, _ := jStr(address, "Address")
		mask, _ := jStr(address, "SubnetMask")
		gateway, hasGateway := jStr(address, "Gateway")
		if ip == gb200HostInterfaceAddress && mask == gb200HostInterfaceSubnetMask && (!hasGateway || gateway == gb200HostInterfaceGateway) {
			return staticIPv4Present, hdr, nil
		}
	}
	return staticIPv4Conflicting, hdr, nil
}

// ApplySettings is BackendBmcControl::apply_settings: with an empty profile
// (the only one the libredfish backend accepts) it gives the GB200 manager
// interface hostusb0 its static IPv4 address when it has none. A different
// address already there is ManualInterventionRequired.
func (a *Actions) ApplySettings(ctx context.Context, attributes map[string]any) error {
	if len(attributes) != 0 {
		return ctlErr(lrfPlatUnsupported())
	}
	if a.impl == implGiga {
		return ctlErr(a.unported("std_redfish().client.req (manager host interface)"))
	}
	status, hdr, err := a.gb200HostInterfaceForRepair(ctx)
	if err != nil {
		return ctlErr(err)
	}
	switch status {
	case staticIPv4Present:
		return nil
	case staticIPv4Conflicting:
		return ctlErr(&lrfError{kind: lrfxPlatManualIntervention, text: "gb200-host-interface-ipv4-conflict"})
	}
	url := a.gb200HostInterfaceURL()
	etag := hdr.Get("ETag")
	if etag == "" || etag == "*" {
		return ctlErr(lrfGeneric(fmt.Sprintf("manager interface %s response is missing a usable ETag", url)))
	}
	body := map[string]any{"IPv4StaticAddresses": []map[string]string{{
		"Address": gb200HostInterfaceAddress, "SubnetMask": gb200HostInterfaceSubnetMask, "Gateway": gb200HostInterfaceGateway,
	}}}
	code, text, _, err := a.reqH(ctx, http.MethodPatch, url, body, map[string]string{"If-Match": etag})
	if err != nil {
		return ctlErr(err)
	}
	if len(text) > 0 {
		if _, jerr := decodeJSON(text); jerr != nil {
			return ctlErr(&lrfError{kind: lrfJSONDeserialize, url: a.c.url(url), body: string(text), source: jerr})
		}
	}
	if code != http.StatusOK && code != http.StatusNoContent {
		return ctlErr(&lrfError{kind: lrfHTTPErrorCode, url: url, status: code,
			body: "expected HTTP 200 or 204 while patching the manager host interface"})
	}
	status, _, err = a.gb200HostInterfaceForRepair(ctx)
	if err != nil {
		return ctlErr(err)
	}
	switch status {
	case staticIPv4Missing:
		return ctlErr(lrfGeneric(fmt.Sprintf("manager interface %s accepted the static IPv4 PATCH but the address is still missing", gb200HostInterfaceID)))
	case staticIPv4Conflicting:
		return ctlErr(lrfGeneric(fmt.Sprintf("manager interface %s accepted the static IPv4 PATCH but returned a conflicting configuration", gb200HostInterfaceID)))
	}
	return nil
}

// ManagerSettingsDiff is bmc_platform::ManagerSettingsDiff. Actual is nil
// when the BMC's value was not judged missing.
type ManagerSettingsDiff struct {
	Key      string
	Expected any
	Actual   any
	// HasActual is `actual.is_some()`.
	HasActual bool
}

// ManagerSettingsStatus is bmc_platform::ManagerSettingsStatus.
type ManagerSettingsStatus struct {
	IsApplied   bool
	Differences []ManagerSettingsDiff
}

// SettingsStatus is BackendBmcControl::settings_status. The libredfish
// backend always answers `is_applied: false` with the one hostusb0
// difference; its `actual` is an empty list exactly when the interface has no
// static IPv4 address.
func (a *Actions) SettingsStatus(ctx context.Context) (ManagerSettingsStatus, error) {
	if a.impl == implGiga {
		return ManagerSettingsStatus{}, ctlAction(a.unported("get_manager_ethernet_interface"))
	}
	iface, err := a.c.get(ctx, a.gb200HostInterfaceURL())
	if err != nil {
		return ManagerSettingsStatus{}, ctlAction(err)
	}
	// EthernetInterface.ipv4_static_addresses defaults to empty.
	addresses, _ := jArr(iface, "IPv4StaticAddresses")
	diff := ManagerSettingsDiff{
		Key: "hostusb0.IPv4StaticAddresses",
		Expected: []any{map[string]any{
			"Address": gb200HostInterfaceAddress, "SubnetMask": gb200HostInterfaceSubnetMask, "Gateway": gb200HostInterfaceGateway,
		}},
	}
	if len(addresses) == 0 {
		diff.Actual, diff.HasActual = []any{}, true
	}
	return ManagerSettingsStatus{IsApplied: false, Differences: []ManagerSettingsDiff{diff}}, nil
}

// ---------------------------------------------------------------------------
// SuperNIC (BackendSuperNic)
// ---------------------------------------------------------------------------

// SetEastWestControl is BackendSuperNic::set_east_west_control: a no-op on
// every vendor but Vera Rubin, whose implementation is not ported.
func (a *Actions) SetEastWestControl(_ context.Context, index uint8, enabled bool) error {
	if a.impl == implVeraRubin {
		return ctlErr(a.unported(fmt.Sprintf("set_spx_nic_east_west_control_enabled(%d, %t)", index, enabled)))
	}
	return nil
}

// SuperNicMacAddress is BackendSuperNic::mac_address: nil on every vendor
// but Vera Rubin, whose implementation is not ported.
func (a *Actions) SuperNicMacAddress(_ context.Context, index uint8) (*string, error) {
	if a.impl == implVeraRubin {
		return nil, ctlAction(a.unported(fmt.Sprintf("get_spx_nic_mac_address(%d)", index)))
	}
	return nil, nil
}

// ---------------------------------------------------------------------------
// Platform configuration (machine-controller platform_config, legacy arm)
// ---------------------------------------------------------------------------

// BiosProfileType is libredfish::BiosProfileType.
type BiosProfileType string

const (
	BiosProfilePerformance     BiosProfileType = "performance"
	BiosProfilePowerEfficiency BiosProfileType = "powerefficiency"
)

// BiosProfileVendor is libredfish::BiosProfileVendor: vendor, then coerced
// model name, then profile, then attribute values.
type BiosProfileVendor map[RedfishVendor]map[string]map[BiosProfileType]map[string]any

// PlatformSiteConfig is the part of MachineStateHandlerSiteConfig the legacy
// platform configuration reads.
type PlatformSiteConfig struct {
	SelectedProfile    BiosProfileType
	BiosProfiles       BiosProfileVendor
	OemManagerProfiles BiosProfileVendor
}

// DpuSettings is machine-controller's platform_config::DpuSettings.
type DpuSettings int

const (
	DpuSettingsInEffect DpuSettings = iota
	DpuSettingsPending
	DpuSettingsUnreported
)

// bootRef is libredfish::BootInterfaceRef as carbide_redfish's
// BootInterfaceTarget::run builds it: Pair or Mac, never InterfaceId.
type bootRef = explorermodel.MachineBootInterfaceTarget

func bootRefDebug(ref bootRef) string {
	if ref.HasInterfaceID {
		return fmt.Sprintf("Pair { mac_address: MacAddress(%q), interface_id: %q }", ref.MacAddress.String(), ref.InterfaceID)
	}
	return fmt.Sprintf("Mac(MacAddress(%q))", ref.MacAddress.String())
}

// machineSetup is Redfish::machine_setup: the vendor job id, if any.
func (a *Actions) machineSetup(ctx context.Context, boot *bootRef, cfg PlatformSiteConfig) (*string, *lrfError) {
	switch a.impl {
	case implStandard:
		return nil, lrfNotSupported("machine_setup")
	case implNvidiaGBx00:
		return nil, a.gbx00MachineSetup(ctx)
	case implNvidiaDpu:
		return nil, a.dpuMachineSetup(ctx)
	case implDell:
		return a.dellMachineSetup(ctx, boot, cfg)
	}
	return nil, a.unported("machine_setup")
}

// handleNoDpu is legacy::handle_no_dpu_error.
func handleNoDpu(job *string, err *lrfError, expectedDpuCount int) (*string, *lrfError) {
	if err != nil && err.kind == lrfxNoDpu && expectedDpuCount == 0 {
		return nil, nil
	}
	return job, err
}

// Apply is machine-controller's platform_config::apply: libredfish's
// machine_setup with the site's BIOS profiles. A NoDpu answer on a host
// expected to have no DPU is success.
func (a *Actions) Apply(ctx context.Context, cfg PlatformSiteConfig, bootInterface *explorermodel.MachineBootInterfaceTarget, expectedDpuCount int) (DriverOutcome, error) {
	job, err := a.machineSetup(ctx, bootInterface, cfg)
	job, err = handleNoDpu(job, err, expectedDpuCount)
	if err != nil {
		return DriverOutcome{}, ctlAction(err)
	}
	return idracOutcome(job), nil
}

// ApplyDpu is machine-controller's platform_config::apply_dpu: machine_setup
// with no boot interface and one expected DPU.
func (a *Actions) ApplyDpu(ctx context.Context, cfg PlatformSiteConfig) error {
	_, err := a.Apply(ctx, cfg, nil, 1)
	return err
}

// isBiosSetup is Redfish::is_bios_setup.
func (a *Actions) isBiosSetup(ctx context.Context, boot *bootRef) (bool, *lrfError) {
	switch a.impl {
	case implStandard:
		return false, lrfNotSupported("is_bios_setup")
	case implNvidiaGBx00:
		return a.gbx00IsBiosSetup(ctx)
	case implNvidiaDpu:
		return a.dpuIsBiosSetup(ctx)
	case implDell:
		diffs, err := a.dellDiffBiosBmcAttr(ctx, boot)
		return err == nil && len(diffs) == 0, err
	}
	return false, a.unported("is_bios_setup")
}

// InEffect is machine-controller's platform_config::in_effect.
func (a *Actions) InEffect(ctx context.Context, bootInterface *explorermodel.MachineBootInterfaceTarget) (bool, error) {
	ok, err := a.isBiosSetup(ctx, bootInterface)
	if err != nil {
		return false, ctlAction(err)
	}
	return ok, nil
}

// DpuSettings is machine-controller's platform_config::dpu_settings:
// Unreported while the DPU BIOS does not list the attributes yet.
func (a *Actions) DpuSettings(ctx context.Context) (DpuSettings, error) {
	ok, err := a.isBiosSetup(ctx, nil)
	switch {
	case err == nil && ok:
		return DpuSettingsInEffect, nil
	case err == nil:
		return DpuSettingsPending, nil
	case isDpuBiosAttributesNotReady(err):
		return DpuSettingsUnreported, nil
	}
	return 0, ctlAction(err)
}

// isDpuBiosAttributesNotReady is carbide_redfish's
// is_dpu_bios_attributes_not_ready.
func isDpuBiosAttributesNotReady(err *lrfError) bool {
	if err.kind != lrfMissingKey || !strings.Contains(err.url, "Bios") {
		return false
	}
	switch err.text {
	case "HostPrivilegeLevel", "Host Privilege Level", "InternalCPUModel", "Internal CPU Model":
		return true
	}
	return false
}

// ConfigureBootOrder is machine-controller's
// platform_config::configure_boot_order (Redfish::set_boot_order_dpu_first).
func (a *Actions) ConfigureBootOrder(ctx context.Context, bootInterface explorermodel.MachineBootInterfaceTarget, expectedDpuCount int) (DriverOutcome, error) {
	var job *string
	var err *lrfError
	switch a.impl {
	case implStandard:
		err = lrfNotSupported("set_boot_order_dpu_first")
	case implNvidiaDpu:
		err = lrfNotSupported("set_dpu_first_boot_order")
	case implNvidiaGBx00:
		err = a.gbx00SetBootOrderDpuFirst(ctx, bootInterface)
	case implDell:
		job, err = a.dellSetBootOrderDpuFirst(ctx, bootInterface)
	default:
		err = a.unported("set_boot_order_dpu_first")
	}
	job, err = handleNoDpu(job, err, expectedDpuCount)
	if err != nil {
		return DriverOutcome{}, ctlAction(err)
	}
	return idracOutcome(job), nil
}

// BootOrderInEffect is machine-controller's
// platform_config::boot_order_in_effect (Redfish::is_boot_order_setup).
func (a *Actions) BootOrderInEffect(ctx context.Context, bootInterface explorermodel.MachineBootInterfaceTarget) (bool, error) {
	switch a.impl {
	case implStandard, implNvidiaDpu:
		return false, ctlAction(lrfNotSupported("is_boot_order_setup"))
	case implNvidiaGBx00:
		expected, actual, err := a.gbx00ExpectedAndActualFirstBootOption(ctx, bootInterface.MacAddress.String())
		if err != nil {
			return false, ctlAction(err)
		}
		return expected != nil && actual != nil && expected.BootOptionReference == actual.BootOptionReference, nil
	case implDell:
		expected, actual, err := a.dellExpectedAndActualFirstBootOption(ctx, bootInterface)
		if err != nil {
			return false, ctlAction(err)
		}
		return actual != nil && dellBootOptionNameMatches(expected, *actual), nil
	}
	return false, ctlAction(a.unported("is_boot_order_setup"))
}

// bootOnceUefiHTTP is Redfish::boot_once(Boot::UefiHttp).
func (a *Actions) bootOnceUefiHTTP(ctx context.Context) *lrfError {
	boot := map[string]string{"BootSourceOverrideTarget": "UefiHttp", "BootSourceOverrideEnabled": "Once"}
	switch a.impl {
	case implStandard, implSushy:
		// RedfishStandard::set_boot_override.
		return a.c.patch(ctx, "Systems/"+a.c.systemID, map[string]any{"Boot": boot})
	case implNvidiaDpu:
		// BlueField DPU BMCs default to UEFI mode when none is given.
		boot["BootSourceOverrideMode"] = "UEFI"
		return a.c.patch(ctx, "Systems/"+a.c.systemID+"/Settings", map[string]any{"Boot": boot})
	case implNvidiaGBx00:
		return a.c.patch(ctx, "Systems/"+a.c.systemID+"/Settings", map[string]any{"Boot": boot})
	case implDell:
		return lrfNotSupported("No Dell UefiHttp implementation")
	}
	return a.unported("boot_once(UefiHttp)")
}

// BootHTTPOnce is machine-controller's platform_config::boot_http_once.
func (a *Actions) BootHTTPOnce(ctx context.Context) error {
	return ctlErr(a.bootOnceUefiHTTP(ctx))
}

// ---------------------------------------------------------------------------
// nvidia_gbx00
// ---------------------------------------------------------------------------

// gbx00IsSupermicroGb300 is nvidia_gbx00::Bmc::is_supermicro_gb300.
func (a *Actions) gbx00IsSupermicroGb300(ctx context.Context) (bool, *lrfError) {
	body, url, err := a.getCollection(ctx, "/redfish/v1/Systems")
	if err != nil {
		return false, err
	}
	systems, err := collectionMembers(body, url, "ComputerSystem", nil)
	if err != nil {
		return false, err
	}
	supermicro, gb300 := false, false
	for _, system := range systems {
		if manufacturer, ok := jStr(system, "Manufacturer"); ok && strings.EqualFold(manufacturer, "supermicro") {
			supermicro = true
		}
		if model, ok := jStr(system, "Model"); ok && strings.Contains(model, "GB300") {
			gb300 = true
		}
	}
	return supermicro && gb300, nil
}

type gbx00Attr struct {
	key   string
	value any
}

// gbx00MachineSetupAttrs is nvidia_gbx00::Bmc::machine_setup_attrs: the fixed
// attributes plus `false` for every current attribute whose name contains
// Pcie6DisableOptionROM (so the DPU shows in the host's network devices).
func (a *Actions) gbx00MachineSetupAttrs(ctx context.Context, supermicroGb300 bool) ([]gbx00Attr, *lrfError) {
	attrs := []gbx00Attr{{"TPM", "Enabled"}, {"EmbeddedUefiShell", "Disabled"}}
	if supermicroGb300 {
		attrs = []gbx00Attr{{"SecurityDeviceSupport", "Enabled"}}
	}
	current, err := a.biosAttributes(ctx)
	if err != nil {
		return nil, err
	}
	if m, ok := current.(map[string]any); ok {
		keys := make([]string, 0, len(m))
		for key := range m {
			if strings.Contains(key, "Pcie6DisableOptionROM") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			attrs = append(attrs, gbx00Attr{key, false})
		}
	}
	return attrs, nil
}

// gbx00MachineSetup is nvidia_gbx00's machine_setup: secure boot off (unless
// a Supermicro GB300), then the BIOS attributes.
func (a *Actions) gbx00MachineSetup(ctx context.Context) *lrfError {
	gb300, err := a.gbx00IsSupermicroGb300(ctx)
	if err != nil {
		return err
	}
	if !gb300 {
		if err := a.setSecureBoot(ctx, false); err != nil {
			return err
		}
	}
	attrs, err := a.gbx00MachineSetupAttrs(ctx, gb300)
	if err != nil {
		return err
	}
	values := map[string]any{}
	for _, attr := range attrs {
		values[attr.key] = attr.value
	}
	return a.c.patch(ctx, "Systems/"+a.c.systemID+"/Bios/Settings", map[string]any{"Attributes": values})
}

// gbx00IsBiosSetup is nvidia_gbx00's is_bios_setup: diff_bios_bmc_attr finds
// no difference.
func (a *Actions) gbx00IsBiosSetup(ctx context.Context) (bool, *lrfError) {
	done := true
	enable, _, err := a.getSecureBoot(ctx)
	if err != nil {
		return false, err
	}
	if enable != nil && *enable {
		done = false
	}
	bios, err := a.biosAttributes(ctx)
	if err != nil {
		return false, err
	}
	gb300, err := a.gbx00IsSupermicroGb300(ctx)
	if err != nil {
		return false, err
	}
	expected, err := a.gbx00MachineSetupAttrs(ctx, gb300)
	if err != nil {
		return false, err
	}
	current, _ := bios.(map[string]any)
	for _, attr := range expected {
		actual, ok := current[attr.key]
		if !ok || jsonText(actual) != jsonText(attr.value) {
			done = false
		}
	}
	return done, nil
}

// httpBootDevicePathMatches is libredfish's
// HttpBootFamily::matches_device_path.
func httpBootDevicePathMatches(ipNode, path, compactMAC string) bool {
	network, uri, ok := strings.Cut(path, "/Uri(")
	if !ok {
		return false
	}
	nodes := strings.Split(network, "/")
	// UEFI HTTP Boot can insert a DNS node between the IP node and a hostname
	// URI. Only that node is skipped.
	last := len(nodes) - 1
	address, hasAddress := nodes[last], true
	if strings.HasPrefix(address, "Dns(") && strings.HasSuffix(address, ")") {
		if last == 0 {
			hasAddress = false
		} else {
			address = nodes[last-1]
		}
	}
	if !strings.HasSuffix(uri, ")") || !hasAddress || !strings.HasPrefix(address, ipNode) || !strings.HasSuffix(address, ")") {
		return false
	}
	for _, node := range nodes {
		inner, ok := strings.CutPrefix(node, "MAC(")
		if !ok {
			continue
		}
		if inner, ok = strings.CutSuffix(inner, ")"); !ok {
			continue
		}
		if mac, _, ok := strings.Cut(inner, ","); ok && strings.EqualFold(mac, compactMAC) {
			return true
		}
	}
	return false
}

func isHexMAC(mac string) bool {
	if len(mac) != 12 {
		return false
	}
	for i := 0; i < len(mac); i++ {
		c := mac[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// gbx00MatchesHTTPIPv4BootOption is nvidia_gbx00's
// matches_http_ipv4_boot_option.
func gbx00MatchesHTTPIPv4BootOption(opt *BootOption, bootInterfaceMAC string) bool {
	mac := strings.NewReplacer(":", "", "-", "").Replace(bootInterfaceMAC)
	if !isHexMAC(mac) {
		return false
	}
	if opt.UefiDevicePath != nil && *opt.UefiDevicePath != "" {
		return httpBootDevicePathMatches("IPv4(", *opt.UefiDevicePath, mac)
	}
	// Older firmware may omit the device path; its exact name format is kept.
	return strings.HasPrefix(opt.DisplayName, "UEFI HTTPv4 (MAC:"+strings.ToUpper(mac)+")")
}

func systemBootOrder(system jmap) []string {
	raw, _ := jArr(jObj(system, "Boot"), "BootOrder")
	order := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			order = append(order, s)
		}
	}
	return order
}

// gbx00ExpectedAndActualFirstBootOption is nvidia_gbx00's
// get_expected_and_actual_first_boot_option: the boot order's HTTP IPv4
// option for the MAC, and the option the order starts with.
func (a *Actions) gbx00ExpectedAndActualFirstBootOption(ctx context.Context, mac string) (expected, actual *BootOption, err *lrfError) {
	system, _, err := a.getSystem(ctx)
	if err != nil {
		return nil, nil, err
	}
	order := systemBootOrder(system)
	if len(order) > 0 {
		if actual, err = a.getBootOption(ctx, order[0]); err != nil {
			return nil, nil, err
		}
	}
	for _, member := range order {
		opt, err := a.getBootOption(ctx, member)
		if err != nil {
			return nil, nil, err
		}
		if gbx00MatchesHTTPIPv4BootOption(opt, mac) {
			expected = opt
			break
		}
	}
	return expected, actual, nil
}

// redactBootURI is nvidia_gbx00's redact_boot_uri.
func redactBootURI(path string) string {
	if start := strings.Index(strings.ToLower(path), "uri("); start >= 0 {
		return path[:start] + "Uri(<redacted>)"
	}
	return path
}

// gbx00SetBootOrderDpuFirst is nvidia_gbx00's set_boot_order_dpu_first: the
// HTTP IPv4 boot option of the boot interface's MAC moves to the front of
// the boot order.
func (a *Actions) gbx00SetBootOrderDpuFirst(ctx context.Context, boot bootRef) *lrfError {
	mac := boot.MacAddress.String()
	system, _, err := a.getSystem(ctx)
	if err != nil {
		return err
	}
	optionsID, ok := jStr(jPath(system, "Boot", "BootOptions"), "@odata.id")
	if !ok {
		systemID, _ := jStr(system, "@odata.id")
		return lrfMissing("boot.boot_options", systemID)
	}
	body, url, err := a.getCollection(ctx, optionsID)
	if err != nil {
		return err
	}
	members, err := collectionMembers(body, url, "BootOption", validBootOption)
	if err != nil {
		return err
	}
	target := ""
	names := make([]string, 0, len(members))
	for _, m := range members {
		opt := bootOptionFromMap(m)
		if target == "" && gbx00MatchesHTTPIPv4BootOption(&opt, mac) {
			target = opt.ID
		}
		path := "None"
		if opt.UefiDevicePath != nil {
			path = "Some(" + rustDebugStr(redactBootURI(*opt.UefiDevicePath)) + ")"
		}
		names = append(names, "    "+rustDebugStr(fmt.Sprintf("%s: %s; UefiDevicePath: %s", opt.ID, opt.DisplayName, path))+",\n")
	}
	if target == "" {
		list := "[]"
		if len(names) > 0 {
			list = "[\n" + strings.Join(names, "") + "]"
		}
		return lrfGeneric(fmt.Sprintf("Could not find boot option matching %s on HttpIpv4Mac; all boot options: %s", mac, list))
	}
	ordered := []string{target}
	for _, id := range systemBootOrder(system) {
		if id != target {
			ordered = append(ordered, id)
		}
	}
	return a.c.patch(ctx, "Systems/"+a.c.systemID+"/Settings", map[string]any{"Boot": map[string]any{"BootOrder": ordered}})
}

// ---------------------------------------------------------------------------
// nvidia_dpu
// ---------------------------------------------------------------------------

// dpuMachineSetup is nvidia_dpu's machine_setup.
func (a *Actions) dpuMachineSetup(ctx context.Context) *lrfError {
	if err := a.setHostPrivilegeLevel(ctx, HostPrivilegeRestricted); err != nil {
		return err
	}
	if err := a.setHostRshim(ctx, false); err != nil {
		return err
	}
	if err := a.dpuPatchBiosAttribute(ctx, "InternalCPUModel", "Internal CPU Model", "Embedded"); err != nil {
		return err
	}
	return a.bootOnceUefiHTTP(ctx)
}

// dpuIsBiosSetup is nvidia_dpu's is_bios_setup (machine_setup_status):
// HostPrivilegeLevel is Restricted and InternalCPUModel is Embedded. Either
// attribute may carry its pre-24.10 name with spaces.
func (a *Actions) dpuIsBiosSetup(ctx context.Context) (bool, *lrfError) {
	raw, err := a.biosAttributes(ctx)
	if err != nil {
		return false, err
	}
	bios, _ := raw.(map[string]any)
	const url = "Systems/{}/Bios"
	check := func(key, spacedKey, expected string, variants ...string) (bool, *lrfError) {
		value, ok := bios[key]
		if !ok {
			value, ok = bios[spacedKey]
		}
		if !ok {
			return false, lrfMissing(key, url)
		}
		s, _ := value.(string)
		for _, variant := range variants {
			if s == variant {
				return s == expected, nil
			}
		}
		return false, &lrfError{kind: lrfJSONDeserialize, url: url, body: jsonText(value),
			source: fmt.Errorf("unknown variant, expected one of %s", strings.Join(variants, ", "))}
	}
	hpl, err := check("HostPrivilegeLevel", "Host Privilege Level", "Restricted", "Privileged", "Restricted", "Unavailable")
	if err != nil {
		return false, err
	}
	icm, err := check("InternalCPUModel", "Internal CPU Model", "Embedded", "Separated", "Embedded", "Unavailable")
	if err != nil {
		return false, err
	}
	return hpl && icm, nil
}

// ---------------------------------------------------------------------------
// dell
// ---------------------------------------------------------------------------

func (a *Actions) dellAttributesURL() string {
	return "Managers/" + a.c.managerID + "/Oem/Dell/DellAttributes/" + a.c.managerID
}

// dellManagerAttributes is dell::Bmc::manager_attributes.
func (a *Actions) dellManagerAttributes(ctx context.Context) (jmap, string, *lrfError) {
	url := a.dellAttributesURL()
	body, err := a.c.get(ctx, url)
	if err != nil {
		return nil, "", err
	}
	raw, ok := body["Attributes"]
	if !ok {
		return nil, "", lrfMissing("Attributes", url)
	}
	attrs, ok := raw.(map[string]any)
	if !ok {
		return nil, "", lrfBadType("Attributes", "object", url)
	}
	return attrs, url, nil
}

// dellIsLockdown is dell::Bmc::is_lockdown.
func (a *Actions) dellIsLockdown(ctx context.Context) (bool, *lrfError) {
	attrs, url, err := a.dellManagerAttributes(ctx)
	if err != nil {
		return false, err
	}
	lockdown, err := mapStr(attrs, "Lockdown.1.SystemLockdown", url)
	return lockdown == "Enabled", err
}

// dellDeleteJobQueue is dell::Bmc::delete_job_queue.
func (a *Actions) dellDeleteJobQueue(ctx context.Context) *lrfError {
	locked, err := a.dellIsLockdown(ctx)
	if err != nil {
		return err
	}
	if locked {
		return &lrfError{kind: lrfxLockdown}
	}
	api := "Managers/" + a.c.managerID + "/Oem/Dell/DellJobService/Actions/DellJobService.DeleteJobQueue"
	return a.post(ctx, api, map[string]string{"JobID": "JID_CLEARALL"}, false)
}

// dellJobIDFromHeaders is dell::Bmc::parse_job_id_from_response_headers.
func dellJobIDFromHeaders(url string, hdr http.Header) (string, *lrfError) {
	values := hdr.Values("Location")
	if len(values) == 0 {
		return "", lrfMissing("location", url)
	}
	location := values[0]
	return location[strings.LastIndexByte(location, '/')+1:], nil
}

// dellCreateBiosConfigJob is dell::Bmc::create_bios_config_job.
func (a *Actions) dellCreateBiosConfigJob(ctx context.Context) (string, *lrfError) {
	const url = "Managers/iDRAC.Embedded.1/Oem/Dell/Jobs"
	body := map[string]string{"TargetSettingsURI": "/redfish/v1/Systems/System.Embedded.1/Bios/Settings"}
	_, hdr, err := a.writeH(ctx, http.MethodPost, url, body)
	if err != nil {
		return "", err
	}
	if len(hdr) == 0 {
		return "", &lrfError{kind: lrfxNoHeader}
	}
	return dellJobIDFromHeaders(url, hdr)
}

// dellPatchSettingsForJobID is dell::Bmc::patch_settings_for_job_id: the job
// the PATCH scheduled (its Location header), nil when a 200 scheduled none.
func (a *Actions) dellPatchSettingsForJobID(ctx context.Context, url string, body any) (*string, *lrfError) {
	status, hdr, err := a.writeH(ctx, http.MethodPatch, url, body)
	if err != nil {
		return nil, err
	}
	if len(hdr.Values("Location")) > 0 {
		job, err := dellJobIDFromHeaders(url, hdr)
		if err != nil {
			return nil, err
		}
		return &job, nil
	}
	if status == http.StatusOK {
		return nil, nil
	}
	return nil, &lrfError{kind: lrfxNoHeader}
}

func dellApplyTime(when string) map[string]string { return map[string]string{"ApplyTime": when} }

// dellLockdownStatus is dell's lockdown_status.
func (a *Actions) dellLockdownStatus(ctx context.Context) (libStatus, *lrfError) {
	attrs, url, err := a.dellManagerAttributes(ctx)
	if err != nil {
		return libStatus{}, err
	}
	lockdown, err := mapStr(attrs, "Lockdown.1.SystemLockdown", url)
	if err != nil {
		return libStatus{}, err
	}
	racadm, err := mapStr(attrs, "Racadm.1.Enable", url)
	if err != nil {
		return libStatus{}, err
	}
	status := libStatus{state: LockdownStatePartial, message: fmt.Sprintf("BMC: system_lockdown=%s, racadm=%s.", lockdown, racadm)}
	switch {
	case lockdown == "Enabled" && racadm == "Disabled":
		status.state = LockdownStateEnabled
	case lockdown == "Disabled" && racadm == "Enabled":
		status.state = LockdownStateDisabled
	}
	return status, nil
}

// dellLockdownBootDevice is the first boot device dell's lockdown paths
// write: UefiHttp on a PowerEdge XE9680, PXE otherwise.
func (a *Actions) dellLockdownBootDevice(ctx context.Context) (string, *lrfError) {
	system, _, err := a.getSystem(ctx)
	if err != nil {
		return "", err
	}
	if model, _ := jStr(system, "Model"); model == "PowerEdge XE9680" {
		return "UefiHttp", nil
	}
	return "PXE", nil
}

// dellEnableBmcLockdown is dell::Bmc::enable_bmc_lockdown: racadm off and the
// boot device first, then the system lockdown switch.
func (a *Actions) dellEnableBmcLockdown(ctx context.Context, entry string) *lrfError {
	url := a.dellAttributesURL()
	first := map[string]any{
		"@Redfish.SettingsApplyTime": dellApplyTime("OnReset"),
		"Attributes": map[string]string{
			"Racadm.1.Enable": "Disabled", "ServerBoot.1.BootOnce": "Disabled", "ServerBoot.1.FirstBootDevice": entry,
		},
	}
	if err := a.c.patch(ctx, url, first); err != nil {
		return err
	}
	second := map[string]any{
		"@Redfish.SettingsApplyTime": dellApplyTime("OnReset"),
		"Attributes":                 map[string]string{"Lockdown.1.SystemLockdown": "Enabled"},
	}
	return a.c.patch(ctx, url, second)
}

// dellDisableBmcLockdown is dell::Bmc::disable_bmc_lockdown.
func (a *Actions) dellDisableBmcLockdown(ctx context.Context, entry string) *lrfError {
	body := map[string]any{
		"@Redfish.SettingsApplyTime": dellApplyTime("Immediate"),
		"Attributes": map[string]string{
			"Lockdown.1.SystemLockdown": "Disabled", "Racadm.1.Enable": "Enabled",
			"ServerBoot.1.BootOnce": "Disabled", "ServerBoot.1.FirstBootDevice": entry,
		},
	}
	return a.c.patch(ctx, a.dellAttributesURL(), body)
}

// dellDisableBiosLockdown is dell::Bmc::disable_bios_lockdown: a 400 naming
// "read-only" is success.
func (a *Actions) dellDisableBiosLockdown(ctx context.Context) *lrfError {
	body := map[string]any{
		"@Redfish.SettingsApplyTime": dellApplyTime("OnReset"),
		"Attributes":                 map[string]string{"InBandManageabilityInterface": "Enabled", "UefiVariableAccess": "Standard"},
	}
	err := a.c.patch(ctx, "Systems/"+a.c.systemID+"/Bios/Settings/", body)
	if err != nil && err.kind == lrfHTTPErrorCode && err.status == http.StatusBadRequest && strings.Contains(err.body, "read-only") {
		return nil
	}
	return err
}

// dellLockdown is dell's lockdown.
func (a *Actions) dellLockdown(ctx context.Context, enable bool) *lrfError {
	entry, err := a.dellLockdownBootDevice(ctx)
	if err != nil {
		return err
	}
	if enable {
		return a.dellEnableBmcLockdown(ctx, entry)
	}
	if err := a.dellDisableBmcLockdown(ctx, entry); err != nil {
		return err
	}
	return a.dellDisableBiosLockdown(ctx)
}

// dellLockdownBmc is dell's lockdown_bmc.
func (a *Actions) dellLockdownBmc(ctx context.Context, enable bool) *lrfError {
	entry, err := a.dellLockdownBootDevice(ctx)
	if err != nil {
		return err
	}
	if enable {
		return a.dellEnableBmcLockdown(ctx, entry)
	}
	return a.dellDisableBmcLockdown(ctx, entry)
}

// dellSetIdracLockdown is dell::Bmc::set_idrac_lockdown.
func (a *Actions) dellSetIdracLockdown(ctx context.Context, enable bool) *lrfError {
	body := map[string]any{"Attributes": map[string]string{"Lockdown.1.SystemLockdown": enabledDisabled(enable)}}
	return a.c.patch(ctx, a.dellAttributesURL(), body)
}

// dellACPowercycle is dell's power(ACPowercycle): refused while locked down
// or while UefiVariableAccess is Controlled, else perform_ac_power_cycle.
func (a *Actions) dellACPowercycle(ctx context.Context) error {
	locked, err := a.dellIsLockdown(ctx)
	if err != nil {
		return ctlErr(err)
	}
	attrs, err := a.biosAttributes(ctx)
	if err != nil {
		return ctlErr(err)
	}
	access, _ := jStr(asMap(attrs), "UefiVariableAccess")
	if locked || access == "Controlled" {
		return actionGeneric("Cannot perform AC power cycle while system is locked down. Disable lockdown, reboot, verify BIOS attribute 'UefiVariableAccess' is 'Standard', and then try again.")
	}
	// perform_ac_power_cycle. Dell's clear_pending is delete_job_queue.
	if err := a.dellDeleteJobQueue(ctx); err != nil {
		return ctlErr(err)
	}
	body := map[string]any{
		"@Redfish.SettingsApplyTime": dellApplyTime("OnReset"),
		"Attributes":                 map[string]string{"PowerCycleRequest": "FullPowerCycle"},
	}
	if err := a.c.patch(ctx, "Systems/"+a.c.systemID+"/Bios/Settings", body); err != nil {
		if err.kind == lrfHTTPErrorCode && err.status == http.StatusBadRequest && strings.Contains(err.body, "read-only") {
			return actionGeneric("Failed to set PowerCycleRequest BIOS attribute due to read-only dependencies. Please reboot the machine and try again.")
		}
		return ctlErr(err)
	}
	state, aerr := a.standardPowerState(ctx)
	if aerr != nil {
		return aerr
	}
	action := PowerGracefulRestart
	if state == PowerStateOff {
		action = PowerOn
	}
	if aerr := a.standardPower(ctx, action); aerr != nil {
		return aerr
	}
	return nil
}

// dellNwDevFuncMatches is dell's nw_dev_func_matches.
func dellNwDevFuncMatches(fn jmap, boot bootRef) bool {
	if !boot.HasInterfaceID {
		mac, ok := jStr(jObj(fn, "Ethernet"), "MACAddress")
		return ok && strings.EqualFold(mac, boot.MacAddress.String())
	}
	id, ok := jStr(fn, "Id")
	return ok && (boot.InterfaceID == id || strings.HasPrefix(boot.InterfaceID, id+"-"))
}

// dellNicInfo is dell::Bmc::get_dell_nic_info: the Oem.Dell.DellNIC object of
// the network device function of the boot interface.
func (a *Actions) dellNicInfo(ctx context.Context, boot bootRef) (jmap, *lrfError) {
	chassis, err := a.c.getChassis(ctx, a.c.systemID)
	if err != nil {
		return nil, err
	}
	adaptersID, ok := jStr(jObj(chassis, "NetworkAdapters"), "@odata.id")
	if !ok {
		url, ok := jStr(chassis, "@odata.id")
		if !ok {
			url = "empty_odata_id_url"
		}
		return nil, lrfMissing("network_adapters", url)
	}
	body, url, err := a.getCollection(ctx, adaptersID)
	if err != nil {
		return nil, err
	}
	adapters, err := collectionMembers(body, url, "NetworkAdapter", nil)
	if err != nil {
		return nil, err
	}
	var found jmap
	for _, adapter := range adapters {
		functionsID, ok := jStr(jObj(adapter, "NetworkDeviceFunctions"), "@odata.id")
		if !ok {
			continue
		}
		body, url, err := a.getCollection(ctx, functionsID)
		if err != nil {
			return nil, err
		}
		functions, err := collectionMembers(body, url, "NetworkDeviceFunction", nil)
		if err != nil {
			return nil, err
		}
		for _, fn := range functions {
			if dellNwDevFuncMatches(fn, boot) {
				found = fn
				break
			}
		}
		if found != nil {
			break
		}
	}
	if found == nil {
		return nil, lrfGeneric("could not find network device function for " + bootRefDebug(boot))
	}
	oem, ok := found["Oem"].(map[string]any)
	if !ok {
		return nil, lrfGeneric("OEM information is missing")
	}
	dell, ok := oem["Dell"]
	if !ok {
		return nil, lrfGeneric("Dell OEM information is missing")
	}
	dellMap, ok := dell.(map[string]any)
	if !ok {
		return nil, lrfGeneric("Dell OEM information is not a valid object")
	}
	nic, ok := dellMap["DellNIC"].(map[string]any)
	if !ok {
		return nil, lrfGeneric("DellNIC information is not a valid object or is missing")
	}
	return nic, nil
}

// dellNicSlotFor is dell::Bmc::nic_slot_for: the interface id of a Pair, the
// DellNIC Id of the NIC with the MAC, empty without a boot interface.
func (a *Actions) dellNicSlotFor(ctx context.Context, boot *bootRef) (string, *lrfError) {
	if boot == nil {
		return "", nil
	}
	if boot.HasInterfaceID {
		return boot.InterfaceID, nil
	}
	nic, err := a.dellNicInfo(ctx, bootRef{MacAddress: boot.MacAddress})
	if err != nil {
		return "", err
	}
	slot, ok := jStr(nic, "Id")
	if !ok {
		return "", lrfGeneric("NIC slot ID is missing or not a valid string")
	}
	return slot, nil
}

// dellExpectedDpuBootOptionName is
// dell::Bmc::get_expected_dpu_boot_option_name.
func (a *Actions) dellExpectedDpuBootOptionName(ctx context.Context, boot bootRef) (string, *lrfError) {
	nic, err := a.dellNicInfo(ctx, boot)
	if err != nil {
		return "", err
	}
	description, ok := jStr(nic, "DeviceDescription")
	if !ok {
		return "", lrfGeneric(fmt.Sprintf("the NIC Device Description for %s is missing or not a valid string", bootRefDebug(boot)))
	}
	return "HTTP Device 1: " + description, nil
}

// dellBootOrder is dell::Bmc::get_boot_order: the boot options the system's
// BootOrder references, in that order.
func (a *Actions) dellBootOrder(ctx context.Context) ([]BootOption, *lrfError) {
	system, _, err := a.getSystem(ctx)
	if err != nil {
		return nil, err
	}
	optionsID, ok := jStr(jPath(system, "Boot", "BootOptions"), "@odata.id")
	if !ok {
		systemID, _ := jStr(system, "@odata.id")
		return nil, lrfMissing("Boot.BootOptions", systemID)
	}
	body, url, err := a.getCollection(ctx, optionsID)
	if err != nil {
		return nil, err
	}
	members, err := collectionMembers(body, url, "BootOption", validBootOption)
	if err != nil {
		return nil, err
	}
	var order []BootOption
	for _, reference := range systemBootOrder(system) {
		for _, m := range members {
			if ref, _ := jStr(m, "BootOptionReference"); ref == reference {
				order = append(order, bootOptionFromMap(m))
				break
			}
		}
	}
	return order, nil
}

// dellBootOptionNameMatches is dell's boot_option_name_matches.
func dellBootOptionNameMatches(expected, actual string) bool {
	if actual == expected {
		return true
	}
	suffix, ok := strings.CutPrefix(actual, expected)
	return ok && strings.HasPrefix(suffix, " - ")
}

// dellExpectedAndActualFirstBootOption is
// dell::Bmc::get_expected_and_actual_first_boot_option.
func (a *Actions) dellExpectedAndActualFirstBootOption(ctx context.Context, boot bootRef) (string, *string, *lrfError) {
	expected, err := a.dellExpectedDpuBootOptionName(ctx, boot)
	if err != nil {
		return "", nil, err
	}
	order, err := a.dellBootOrder(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(order) == 0 {
		return expected, nil, nil
	}
	return expected, &order[0].DisplayName, nil
}

// dellSetBootOrderDpuFirst is dell's set_boot_order_dpu_first: a no-op when
// the DPU's HTTP device already leads the boot order.
func (a *Actions) dellSetBootOrderDpuFirst(ctx context.Context, boot bootRef) (*string, *lrfError) {
	expected, err := a.dellExpectedDpuBootOptionName(ctx, boot)
	if err != nil {
		return nil, err
	}
	order, err := a.dellBootOrder(ctx)
	if err != nil {
		return nil, err
	}
	for i, opt := range order {
		if !dellBootOptionNameMatches(expected, opt.DisplayName) {
			continue
		}
		if i == 0 {
			return nil, nil
		}
		if err := a.dellDeleteJobQueue(ctx); err != nil {
			return nil, err
		}
		body := map[string]any{
			"@Redfish.SettingsApplyTime": dellApplyTime("OnReset"),
			"Boot":                       map[string]any{"BootOrder": []string{opt.ID}},
		}
		return a.dellPatchSettingsForJobID(ctx, "Systems/"+a.c.systemID+"/Settings", body)
	}
	return nil, &lrfError{kind: lrfxMissingBootOption, text: expected}
}

// dellMachineBiosAttrs is dell::Bmc::machine_setup_attrs serialized as
// dell::MachineBiosAttrs (PascalCase keys, None omitted).
func (a *Actions) dellMachineBiosAttrs(ctx context.Context, nicSlot string) (map[string]any, *lrfError) {
	raw, err := a.biosAttributes(ctx)
	if err != nil {
		return nil, err
	}
	current, _ := raw.(map[string]any)
	attrs := map[string]any{
		"InBandManageabilityInterface": "Disabled",
		"UefiVariableAccess":           "Standard",
		"SerialComm":                   "OnConRedir",
		"SerialPortAddress":            "Com1",
		"FailSafeBaud":                 "115200",
		"ConTermType":                  "Vt100Vt220",
		"SriovGlobalEnable":            "Enabled",
		"TpmSecurity":                  "On",
		"Tpm2Hierarchy":                "Clear",
		"Tpm2Algorithm":                "SHA256",
		"HttpDev1EnDis":                "Enabled",
		"PxeDev1EnDis":                 "Disabled",
		"HttpDev1Interface":            nicSlot,
		"SetBootOrderEn":               nicSlot,
		"HttpDev1TlsMode":              "None",
		"SetBootOrderDis":              "",
	}
	if _, ok := current["BootSeqRetry"]; ok {
		attrs["BootSeqRetry"] = "Enabled"
	}
	if _, ok := current["RedirAfterBoot"]; ok {
		attrs["RedirAfterBoot"] = "Enabled"
	}
	// BootMode is set only when present and not already Uefi.
	if mode, ok := current["BootMode"].(string); ok && mode != "Uefi" {
		attrs["BootMode"] = "Uefi"
	}
	// A newer iDRAC names its serial port address "Serial1...".
	if address, ok := current["SerialPortAddress"].(string); ok && strings.HasPrefix(address, "Serial1") {
		attrs["SerialPortAddress"] = "Serial1Com2Serial2Com1"
		attrs["SerialComm"] = "OnConRedirAuto"
	}
	return attrs, nil
}

// dellProfile is the site profile lookup dell's machine_setup does: the Dell
// entry, the system model with spaces as underscores, the selected profile.
// The system is read only when the site has a Dell entry.
func (a *Actions) dellProfile(ctx context.Context, profiles BiosProfileVendor, selected BiosProfileType) (map[string]any, *lrfError) {
	dell, ok := profiles[VendorDell]
	if !ok {
		return nil, nil
	}
	system, _, err := a.getSystem(ctx)
	if err != nil {
		return nil, err
	}
	model, _ := jStr(system, "Model")
	return dell[strings.ReplaceAll(model, " ", "_")][selected], nil
}

// dellOemAttributes is dell::Bmc::manager_dell_oem_attributes.
func (a *Actions) dellOemAttributes(ctx context.Context) (any, *lrfError) {
	url := a.dellAttributesURL()
	body, err := a.c.get(ctx, url)
	if err != nil {
		return nil, err
	}
	attrs, ok := body["Attributes"]
	if !ok {
		return nil, lrfMissing("Attributes", url)
	}
	return attrs, nil
}

// dellMachineSetup is dell's machine_setup: BIOS settings (a job), the iDRAC
// OEM attributes and BMC remote access. Without a boot interface the result
// is NoDpu after all of that was written.
func (a *Actions) dellMachineSetup(ctx context.Context, boot *bootRef, cfg PlatformSiteConfig) (*string, *lrfError) {
	if err := a.dellDeleteJobQueue(ctx); err != nil {
		return nil, err
	}
	nicSlot, err := a.dellNicSlotFor(ctx, boot)
	if err != nil {
		return nil, err
	}
	attrs, err := a.dellMachineBiosAttrs(ctx, nicSlot)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"@Redfish.SettingsApplyTime": dellApplyTime("OnReset"), "Attributes": attrs}
	// libredfish extends the request's top level, not Attributes.
	extra, err := a.dellProfile(ctx, cfg.BiosProfiles, cfg.SelectedProfile)
	if err != nil {
		return nil, err
	}
	for key, value := range extra {
		body[key] = value
	}
	job, err := a.dellPatchSettingsForJobID(ctx, "Systems/"+a.c.systemID+"/Bios/Settings/", body)
	if err != nil {
		return nil, err
	}
	oemExtra, err := a.dellProfile(ctx, cfg.OemManagerProfiles, cfg.SelectedProfile)
	if err != nil {
		return nil, err
	}
	// machine_setup_oem.
	current, err := a.dellOemAttributes(ctx)
	if err != nil {
		return nil, err
	}
	oem := map[string]any{"WebServer.1.HostHeaderCheck": "Disabled", "IPMILan.1.Enable": "Enabled"}
	if _, ok := asMap(current)["OS-BMC.1.AdminState"]; ok {
		oem["OS-BMC.1.AdminState"] = "Disabled"
	}
	for key, value := range oemExtra {
		oem[key] = value
	}
	if err := a.c.patch(ctx, a.dellAttributesURL(), map[string]any{"Attributes": oem}); err != nil {
		return nil, err
	}
	// setup_bmc_remote_access: the standard Attributes resource, the OEM one
	// when that is a 404.
	remote := map[string]any{
		"@Redfish.SettingsApplyTime": dellApplyTime("Immediate"),
		"Attributes": map[string]string{
			"SSH.1.Enable": "Enabled", "SerialRedirection.1.Enable": "Enabled", "IPMILan.1.Enable": "Enabled",
			"IPMISOL.1.BaudRate": "115200", "IPMISOL.1.Enable": "Enabled", "IPMISOL.1.MinPrivilege": "Administrator",
		},
	}
	if err := a.c.patch(ctx, "Managers/"+a.c.managerID+"/Attributes", remote); err != nil {
		if err.kind != lrfHTTPErrorCode || err.status != http.StatusNotFound {
			return nil, err
		}
		oemRemote := map[string]any{"Attributes": map[string]string{
			"SerialRedirection.1.Enable": "Enabled", "IPMISOL.1.Enable": "Enabled", "IPMISOL.1.BaudRate": "115200",
			"IPMISOL.1.MinPrivilege": "Administrator", "SSH.1.Enable": "Enabled", "IPMILan.1.Enable": "Enabled",
		}}
		if err := a.c.patch(ctx, a.dellAttributesURL(), oemRemote); err != nil {
			return nil, err
		}
	}
	if boot == nil {
		return nil, &lrfError{kind: lrfxNoDpu}
	}
	return job, nil
}

// dellBiosEnums are the variants libredfish deserializes each compared BIOS
// attribute into; a value outside them is a deserialize error. nil means any
// string.
var dellBiosEnums = map[string][]string{
	"BootSeqRetry":                 {"Enabled", "Disabled"},
	"InBandManageabilityInterface": {"Enabled", "Disabled"},
	"UefiVariableAccess":           {"Standard", "Controlled"},
	"SerialComm":                   {"OnConRedir", "OnNoConRedir", "OnConRedirAuto", "OnConRedirCom1", "OnConRedirCom2", "Off"},
	"SerialPortAddress":            {"Com1", "Com2", "Serial1Com1Serial2Com2", "Serial1Com2Serial2Com1"},
	"FailSafeBaud":                 nil,
	"ConTermType":                  {"Vt100Vt220", "Ansi"},
	"RedirAfterBoot":               {"Enabled", "Disabled"},
	"SriovGlobalEnable":            {"Enabled", "Disabled"},
	"TpmSecurity":                  {"On", "Off", "Reset"},
	"Tpm2Hierarchy":                {"Enabled", "Disabled", "Clear"},
	"Tpm2Algorithm":                {"SHA1", "SHA128", "SHA256", "SHA384", "SHA512", "SM3"},
	"HttpDev1EnDis":                {"Enabled", "Disabled"},
	"PxeDev1EnDis":                 {"Enabled", "Disabled"},
	"HttpDev1Interface":            nil,
	"HttpDev1TlsMode":              {"None", "OneWay"},
}

// dellDiffOrder is the order dell::Bmc::diff_bios_bmc_attr compares in; the
// first missing key or bad value is the error.
var dellDiffOrder = []string{
	"BootSeqRetry", "InBandManageabilityInterface", "UefiVariableAccess", "SerialComm", "SerialPortAddress", "FailSafeBaud",
	"ConTermType", "RedirAfterBoot", "SriovGlobalEnable", "TpmSecurity", "Tpm2Hierarchy", "Tpm2Algorithm", "HttpDev1EnDis",
	"PxeDev1EnDis", "HttpDev1Interface", "HttpDev1TlsMode",
}

// dellBmcRemoteAccessEnabled is dell::Bmc::bmc_remote_access_status
// .is_fully_enabled().
func (a *Actions) dellBmcRemoteAccessEnabled(ctx context.Context) (bool, *lrfError) {
	attrs, url, err := a.dellManagerAttributes(ctx)
	if err != nil {
		return false, err
	}
	enabled := true
	for _, expected := range [][2]string{
		{"SerialRedirection.1.Enable", "Enabled"}, {"IPMISOL.1.BaudRate", "115200"}, {"IPMISOL.1.Enable", "Enabled"},
		{"IPMISOL.1.MinPrivilege", "Administrator"}, {"SSH.1.Enable", "Enabled"}, {"IPMILan.1.Enable", "Enabled"},
	} {
		value, err := mapStr(attrs, expected[0], url)
		if err != nil {
			return false, err
		}
		if value != expected[1] {
			enabled = false
		}
	}
	return enabled, nil
}

// dellDiffBiosBmcAttr is dell::Bmc::diff_bios_bmc_attr: the keys that differ
// from what machine_setup writes (with Tpm2Hierarchy expected Enabled), the
// three iDRAC attributes and BMC remote access.
func (a *Actions) dellDiffBiosBmcAttr(ctx context.Context, boot *bootRef) ([]string, *lrfError) {
	raw, err := a.biosAttributes(ctx)
	if err != nil {
		return nil, err
	}
	bios, _ := raw.(map[string]any)
	nicSlot, err := a.dellNicSlotFor(ctx, boot)
	if err != nil {
		return nil, err
	}
	expected, err := a.dellMachineBiosAttrs(ctx, nicSlot)
	if err != nil {
		return nil, err
	}
	expected["Tpm2Hierarchy"] = "Enabled"
	var diffs []string
	for _, key := range dellDiffOrder {
		want, ok := expected[key]
		if !ok {
			// BootSeqRetry and RedirAfterBoot are compared only when present.
			continue
		}
		actual, ok := bios[key]
		if !ok {
			return nil, lrfMissing(key, "bios")
		}
		s, isString := actual.(string)
		valid := isString
		if variants := dellBiosEnums[key]; isString && variants != nil {
			valid = false
			for _, variant := range variants {
				if s == variant {
					valid = true
				}
			}
		}
		if !valid {
			return nil, &lrfError{kind: lrfJSONDeserialize, url: "bios", body: jsonText(actual), source: fmt.Errorf("unknown variant for %s", key)}
		}
		if s != want {
			diffs = append(diffs, key)
		}
	}
	oemRaw, err := a.dellOemAttributes(ctx)
	if err != nil {
		return nil, err
	}
	oem := asMap(oemRaw)
	// libredfish iterates a HashMap here, so which missing key it names is
	// not defined; this order is fixed.
	for _, want := range [][2]string{{"WebServer.1.HostHeaderCheck", "Disabled"}, {"IPMILan.1.Enable", "Enabled"}, {"OS-BMC.1.AdminState", "Disabled"}} {
		actual, ok := oem[want[0]]
		if !ok {
			if want[0] == "OS-BMC.1.AdminState" {
				continue
			}
			return nil, lrfMissing(want[0], "Managers/{manager_id}/Oem/Dell/DellAttributes/{manager_id}")
		}
		if actual != want[1] {
			diffs = append(diffs, want[0])
		}
	}
	remote, err := a.dellBmcRemoteAccessEnabled(ctx)
	if err != nil {
		return nil, err
	}
	if !remote {
		diffs = append(diffs, "bmc_remote_access")
	}
	return diffs, nil
}
