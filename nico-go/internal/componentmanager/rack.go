package componentmanager

import (
	"context"
	"net/netip"
	"strconv"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// SwitchCertificateEndpoint is nv_switch_manager::SwitchCertificateEndpoint:
// the host-only endpoint certificate installation needs.
type SwitchCertificateEndpoint struct {
	// BmcMac only resolves the switch's persisted RMS identity.
	BmcMac          nettype.MAC
	NvosIP          netip.Addr
	NvosMac         nettype.MAC
	NvosCredentials secrets.Credentials
	NvosHostName    *string
}

// SwitchCertificateNodeFailure is
// model::component_manager::SwitchCertificateNodeFailure.
type SwitchCertificateNodeFailure struct {
	NodeID    string
	JobID     *string
	ErrorCode *int32
	Message   string
}

// SwitchCertificateFailure is model::component_manager::SwitchCertificateFailure.
type SwitchCertificateFailure struct {
	JobID        *string
	NodeFailures []SwitchCertificateNodeFailure
}

// String is SwitchCertificateFailure's Display (component_manager.rs:72).
func (f SwitchCertificateFailure) String() string {
	var b strings.Builder
	b.WriteString("switch certificate failure: job ")
	if f.JobID != nil {
		b.WriteString(*f.JobID)
	} else {
		b.WriteString("unavailable")
	}
	if len(f.NodeFailures) == 0 {
		b.WriteString("; node failure details unavailable")
	}
	for _, failure := range f.NodeFailures {
		b.WriteString("; node " + failure.NodeID)
		if failure.JobID != nil {
			b.WriteString(" (job " + *failure.JobID + ")")
		}
		if failure.ErrorCode != nil {
			b.WriteString(" [RMS error " + strconv.Itoa(int(*failure.ErrorCode)) + "]")
		}
		b.WriteString(": " + failure.Message)
	}
	return b.String()
}

// String is ConfigureSwitchCertificateState's Display (the variant name).
func (s ConfigureSwitchCertificateState) String() string {
	switch s {
	case CertificateStarted:
		return "Started"
	case CertificateInProgress:
		return "InProgress"
	case CertificateCompleted:
		return "Completed"
	default:
		return "Failed"
	}
}

// ScaleUpFabricManagerJobKind is the variant of
// nv_switch_manager::ScaleUpFabricManagerJobStatus.
type ScaleUpFabricManagerJobKind int

const (
	FabricJobPending ScaleUpFabricManagerJobKind = iota
	FabricJobCompleted
	FabricJobFailed
	FabricJobUnknown
)

// ScaleUpFabricManagerJobStatus is
// nv_switch_manager::ScaleUpFabricManagerJobStatus: Description belongs to
// Pending, Error to Failed and ExecutionState to Unknown.
type ScaleUpFabricManagerJobStatus struct {
	Kind           ScaleUpFabricManagerJobKind
	Description    string
	Error          *string
	ExecutionState int32
}

// ScaleUpFabricResponseKind is the variant of
// nv_switch_manager::ScaleUpFabricResponseStatus.
type ScaleUpFabricResponseKind int

const (
	FabricResponseSuccess ScaleUpFabricResponseKind = iota
	FabricResponseFailure
	FabricResponseUnknown
)

// ScaleUpFabricResponseStatus is
// nv_switch_manager::ScaleUpFabricResponseStatus; Raw is Unknown's value.
type ScaleUpFabricResponseStatus struct {
	Kind ScaleUpFabricResponseKind
	Raw  int32
}

// ScaleUpFabricSwitchStatus is nv_switch_manager::ScaleUpFabricSwitchStatus.
type ScaleUpFabricSwitchStatus struct {
	NodeID       string
	Enabled      bool
	ErrorMessage string
}

// ScaleUpFabricStatus is nv_switch_manager::ScaleUpFabricStatus. Switches is
// nil for Core's None (RMS returned no fabric status).
type ScaleUpFabricStatus struct {
	Status       ScaleUpFabricResponseStatus
	Switches     *[]ScaleUpFabricSwitchStatus
	ErrorMessage string
}

// FabricManagerState is model::switch::FabricManagerState; the value is its
// serde (snake_case) name.
type FabricManagerState string

const (
	FabricManagerOk      FabricManagerState = "ok"
	FabricManagerNotOk   FabricManagerState = "not_ok"
	FabricManagerUnknown FabricManagerState = "unknown"
)

// ControlPlaneStateConfigured is model::switch::CONTROL_PLANE_STATE_CONFIGURED.
const ControlPlaneStateConfigured = "CONTROL_PLANE_STATE_CONFIGURED"

// FabricManagerStatus is model::switch::FabricManagerStatus.
type FabricManagerStatus struct {
	FabricManagerState FabricManagerState
	AdditionInfo       *string
	Reason             *string
	ErrorMessage       *string
}

// IsControlPlaneConfigured is FabricManagerStatus::is_control_plane_configured.
func (s FabricManagerStatus) IsControlPlaneConfigured() bool {
	return s.FabricManagerState == FabricManagerOk && s.AdditionInfo != nil && *s.AdditionInfo == ControlPlaneStateConfigured
}

// ScaleUpFabricServiceStatuses is
// nv_switch_manager::ScaleUpFabricServiceStatuses, keyed by node id.
type ScaleUpFabricServiceStatuses struct {
	Status          ScaleUpFabricResponseStatus
	ServiceStatuses map[string]FabricManagerStatus
}

// RackManager is the part of component_manager::ComponentManager the rack
// state handler uses for switch certificates and the scale-up fabric
// manager (component_manager.rs:493-720). Errors are *Error.
type RackManager interface {
	// BatchConfigureSwitchCertificate is
	// `batch_configure_switch_certificate`; it returns the job id. A nil
	// services is Core's None.
	BatchConfigureSwitchCertificate(ctx context.Context, endpoints []SwitchCertificateEndpoint, domainName *string, services []int32) (string, error)
	// GetConfigureSwitchCertificateJobStatus is
	// `get_configure_switch_certificate_job_status`.
	GetConfigureSwitchCertificateJobStatus(ctx context.Context, jobID string) (ConfigureSwitchCertificateJobStatus, error)
	// ConfigureScaleUpFabricManager is `configure_scale_up_fabric_manager`;
	// topology is RackHardwareTopology's Display text. It returns the job id.
	ConfigureScaleUpFabricManager(ctx context.Context, endpoints []SwitchEndpoint, topology string) (string, error)
	// GetScaleUpFabricManagerJobStatus is
	// `get_scale_up_fabric_manager_job_status`: nil when the backend cannot
	// find the job.
	GetScaleUpFabricManagerJobStatus(ctx context.Context, jobID string) (*ScaleUpFabricManagerJobStatus, error)
	// GetScaleUpFabricStatus is `get_scale_up_fabric_status`.
	GetScaleUpFabricStatus(ctx context.Context, endpoints []SwitchEndpoint) (ScaleUpFabricStatus, error)
	// BatchGetScaleUpFabricServiceStatus is
	// `batch_get_scale_up_fabric_service_status`.
	BatchGetScaleUpFabricServiceStatus(ctx context.Context, endpoints []SwitchEndpoint) (ScaleUpFabricServiceStatuses, error)
}
