// Package componentmanager holds the part of Core's component manager
// (crates/component-manager) that the switch state controller and the
// preingestion manager call for switches: the error type, the switch
// endpoint, endpoint and credential resolution, and the interface of the NV
// switch operations.
//
// The backends themselves (RMS over gRPC with the nv-rms-client proto, NSM,
// the Core Redfish backend) are not ported. A server without an
// implementation of Manager is in the position of a Core without a
// `[component_manager]` section: the callers hold nil and follow Core's
// `None` branches.
package componentmanager

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// ErrorKind is the variant of ComponentManagerError (error.rs).
type ErrorKind int

const (
	ErrUnavailable ErrorKind = iota
	ErrNotFound
	ErrInvalidArgument
	ErrUnsupported
	ErrRejectedBeforeDispatch
	ErrOperationOutcomeUnknown
	ErrSwitchCertificateSubmission
	ErrInternal
	ErrTransport
	ErrStatus
	ErrRms
)

// Error is ComponentManagerError. Error() is its thiserror Display text.
type Error struct {
	Kind    ErrorKind
	Message string
	// Summary and Failure are SwitchCertificateSubmission's fields (Message
	// is "{summary}; {failure}"); unset for the other kinds.
	Summary string
	Failure *SwitchCertificateFailure
}

func (e *Error) Error() string {
	switch e.Kind {
	case ErrUnavailable:
		return "backend unavailable: " + e.Message
	case ErrNotFound:
		return "not found: " + e.Message
	case ErrInvalidArgument:
		return "invalid argument: " + e.Message
	case ErrUnsupported:
		return "unsupported operation: " + e.Message
	case ErrRejectedBeforeDispatch:
		return "operation rejected before dispatch: " + e.Message
	case ErrOperationOutcomeUnknown:
		return "operation outcome unknown: " + e.Message
	case ErrSwitchCertificateSubmission:
		// Message is "{summary}; {failure}".
		return "switch certificate submission failed: " + e.Message
	case ErrInternal:
		return "internal error: " + e.Message
	case ErrTransport:
		return "gRPC transport error: " + e.Message
	case ErrStatus:
		return "gRPC status error: " + e.Message
	default:
		return "RMS error: " + e.Message
	}
}

// NewError builds an Error of the kind.
func NewError(kind ErrorKind, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// KindOf returns the kind of err when it is an *Error.
func KindOf(err error) (ErrorKind, bool) {
	e, ok := err.(*Error)
	if !ok {
		return 0, false
	}
	return e.Kind, true
}

// SwitchEndpoint is nv_switch_manager::SwitchEndpoint.
type SwitchEndpoint struct {
	BmcIP           netip.Addr
	BmcMac          nettype.MAC
	NvosIP          netip.Addr
	NvosMac         nettype.MAC
	BmcCredentials  secrets.Credentials
	NvosCredentials secrets.Credentials
	// NvosHostName is the fully qualified NVOS hostname (TLS SNI).
	NvosHostName *string
}

// SwitchPasswordRotationState is nv_switch_manager::SwitchPasswordRotationState.
type SwitchPasswordRotationState int

const (
	PasswordRotationNotFound SwitchPasswordRotationState = iota
	PasswordRotationUnknown
	PasswordRotationPending
	PasswordRotationCompleted
	PasswordRotationFailed
)

// String is the variant's Debug name.
func (s SwitchPasswordRotationState) String() string {
	switch s {
	case PasswordRotationNotFound:
		return "NotFound"
	case PasswordRotationUnknown:
		return "Unknown"
	case PasswordRotationPending:
		return "Pending"
	case PasswordRotationCompleted:
		return "Completed"
	default:
		return "Failed"
	}
}

// SwitchSlotAndTrayResult is nv_switch_manager::SwitchSlotAndTrayResult.
type SwitchSlotAndTrayResult struct {
	BmcMac     nettype.MAC
	SlotNumber *int32
	TrayIndex  *int32
	Error      *string
}

// ConfigureSwitchCertificateState is
// model::component_manager::ConfigureSwitchCertificateState.
type ConfigureSwitchCertificateState int

const (
	CertificateStarted ConfigureSwitchCertificateState = iota
	CertificateInProgress
	CertificateCompleted
	CertificateFailed
)

// ConfigureSwitchCertificateJobStatus is the type of the same name. Failure
// is set for a failed job.
type ConfigureSwitchCertificateJobStatus struct {
	State   ConfigureSwitchCertificateState
	Error   *string
	Failure *SwitchCertificateFailure
}

// SwitchMtlsDisableState is nv_switch_manager::SwitchMtlsDisableState.
type SwitchMtlsDisableState int

const (
	MtlsDisablePending SwitchMtlsDisableState = iota
	MtlsDisableCompleted
	MtlsDisableFailed
)

// SwitchMtlsDisableJobStatus is the type of the same name.
type SwitchMtlsDisableJobStatus struct {
	State SwitchMtlsDisableState
	Error *string
}

// Manager is the switch part of component_manager::ComponentManager that
// the switch state controller and the preingestion manager use: the
// `nv_switch` backend (NvSwitchManager) and ComponentManager's switch
// methods. Errors are *Error.
type Manager interface {
	// NvSwitchName is `nv_switch.name()` ("rms", "nsm", ...).
	NvSwitchName() string
	// SupportsPasswordRotation is `nv_switch.supports_password_rotation()`.
	SupportsPasswordRotation() bool
	// GetSlotAndTray is `nv_switch.get_slot_and_tray`.
	GetSlotAndTray(ctx context.Context, endpoints []SwitchEndpoint) ([]SwitchSlotAndTrayResult, error)
	// ConfigureSwitchCertificate is `configure_switch_certificate`; it
	// returns the job id.
	ConfigureSwitchCertificate(ctx context.Context, endpoint SwitchEndpoint, domainName *string, services []int32) (string, error)
	// GetConfigureSwitchCertificateJobStatus is
	// `get_configure_switch_certificate_job_status`.
	GetConfigureSwitchCertificateJobStatus(ctx context.Context, jobID string) (ConfigureSwitchCertificateJobStatus, error)
	// BatchDisableSwitchMtls is `batch_disable_switch_mtls`; it returns the
	// job id.
	BatchDisableSwitchMtls(ctx context.Context, endpoints []SwitchEndpoint, services []int32) (string, error)
	// GetDisableSwitchMtlsJobStatus is `get_disable_switch_mtls_job_status`.
	GetDisableSwitchMtlsJobStatus(ctx context.Context, jobID string) (SwitchMtlsDisableJobStatus, error)
	// EnsureSwitchPasswordRotation is `ensure_switch_password_rotation`; it
	// returns the job id.
	EnsureSwitchPasswordRotation(ctx context.Context, endpoint SwitchEndpoint, targetPassword string) (string, error)
	// GetSwitchPasswordRotationJobStatus is
	// `get_switch_password_rotation_job_status`.
	GetSwitchPasswordRotationJobStatus(ctx context.Context, jobID string) (SwitchPasswordRotationState, error)
}

// SwitchMtlsService is config::SwitchMtlsService; the value is RMS's
// `SwitchService` number (rack_manager.proto).
type SwitchMtlsService int32

const (
	SwitchMtlsNvueAPI                         SwitchMtlsService = 1
	SwitchMtlsScaleUpFabricTelemetry          SwitchMtlsService = 2
	SwitchMtlsScaleUpFabricManager            SwitchMtlsService = 3
	SwitchMtlsScaleUpFabricTelemetryInterface SwitchMtlsService = 4
)

// ParseSwitchMtlsService reads the snake_case TOML name.
func ParseSwitchMtlsService(name string) (SwitchMtlsService, error) {
	switch name {
	case "nvue_api":
		return SwitchMtlsNvueAPI, nil
	case "scale_up_fabric_telemetry":
		return SwitchMtlsScaleUpFabricTelemetry, nil
	case "scale_up_fabric_manager":
		return SwitchMtlsScaleUpFabricManager, nil
	case "scale_up_fabric_telemetry_interface":
		return SwitchMtlsScaleUpFabricTelemetryInterface, nil
	}
	return 0, fmt.Errorf("unknown variant `%s`, expected one of `nvue_api`, `scale_up_fabric_telemetry`, `scale_up_fabric_manager`, `scale_up_fabric_telemetry_interface`", name)
}

// EffectiveSwitchMtlsServices is config::effective_switch_mtls_services
// followed by switch_mtls_services_as_i32: the configured services, or all
// supported services when the list is empty.
func EffectiveSwitchMtlsServices(services []SwitchMtlsService) []int32 {
	if len(services) == 0 {
		// SwitchMtlsService::default_services
		services = []SwitchMtlsService{SwitchMtlsNvueAPI, SwitchMtlsScaleUpFabricTelemetry,
			SwitchMtlsScaleUpFabricManager, SwitchMtlsScaleUpFabricTelemetryInterface}
	}
	out := make([]int32, len(services))
	for i, s := range services {
		out[i] = int32(s)
	}
	return out
}
