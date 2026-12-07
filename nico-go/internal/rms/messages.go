package rms

// The messages of rack_manager.proto and rack_manager_v2.proto that the
// ported component manager sends and reads. Field names follow prost's (the
// Rust field in snake case is the `pb` tag). A message field the port does
// not read (timestamps, for one) is left out: decode ignores it and encode
// does not send it.

// ReturnCode values (rack_manager.ReturnCode).
const (
	ReturnCodeUnspecified int32 = 0
	ReturnCodeSuccess     int32 = 1
	ReturnCodeFailure     int32 = 2
)

// JobExecutionState values (rack_manager.JobExecutionState).
const (
	JobExecutionStateUnspecified int32 = 0
	JobExecutionStateQueued      int32 = 1
	JobExecutionStateRunning     int32 = 2
	JobExecutionStateCompleted   int32 = 3
	JobExecutionStateFailed      int32 = 4
)

// SwitchService values (rack_manager.SwitchService).
const (
	SwitchServiceNvueAPI                         int32 = 1
	SwitchServiceScaleUpFabricTelemetry          int32 = 2
	SwitchServiceScaleUpFabricManager            int32 = 3
	SwitchServiceScaleUpFabricTelemetryInterface int32 = 4
)

// NodeType values (rack_manager.NodeType).
const (
	NodeTypeComputeGb200Nvidia    int32 = 1
	NodeTypePowershelfGb200Liteon int32 = 2
	NodeTypeSwitchGb200Nvidia     int32 = 3
	NodeTypePowershelfGb200Delta  int32 = 4
	NodeTypeComputeGb300Nvidia    int32 = 5
	NodeTypeSwitchGb300Nvidia     int32 = 6
	NodeTypePowershelfGb300Liteon int32 = 7
	NodeTypePowershelfGb300Delta  int32 = 8
	NodeTypeComputeGb300Lenovo    int32 = 9
	NodeTypeComputeVrnvl72Nvidia  int32 = 10
	NodeTypeSwitchVrnvl72Nvidia   int32 = 11
)

// JobExecutionStateName is JobExecutionState::as_str_name, false for a number
// that is not a value of the enum.
func JobExecutionStateName(state int32) (string, bool) {
	return enumName("rack_manager.JobExecutionState", state)
}

// JobErrorName is JobError::as_str_name, false for a number that is not a
// value of the enum.
func JobErrorName(code int32) (string, bool) {
	return enumName("rack_manager.JobError", code)
}

// UsernamePassword is rack_manager.UsernamePassword.
type UsernamePassword struct {
	Username string `pb:"username"`
	Password string `pb:"password"`
}

// Credentials is rack_manager.Credentials; the oneof `auth` has at most one
// member set.
type Credentials struct {
	UserPass     *UsernamePassword `pb:"user_pass"`
	SessionToken *string           `pb:"session_token"`
}

// NetworkInterface is rack_manager.NetworkInterface.
type NetworkInterface struct {
	IPAddress  string  `pb:"ip_address"`
	MacAddress string  `pb:"mac_address"`
	HostName   *string `pb:"host_name"`
}

// Endpoint is rack_manager.Endpoint.
type Endpoint struct {
	Interface   *NetworkInterface `pb:"interface"`
	Port        uint32            `pb:"port"`
	Credentials *Credentials      `pb:"credentials"`
}

// NodeDescriptor is rack_manager.NodeDescriptor.
type NodeDescriptor struct {
	Attributes map[string]string `pb:"attributes"`
}

// NodeInfo is rack_manager.NodeInfo.
type NodeInfo struct {
	NodeID                  string          `pb:"node_id"`
	RackID                  string          `pb:"rack_id"`
	Type                    *int32          `pb:"type"`
	BmcEndpoint             *Endpoint       `pb:"bmc_endpoint"`
	HostEndpoint            *Endpoint       `pb:"host_endpoint"`
	NodeDescriptor          *NodeDescriptor `pb:"node_descriptor"`
	AdditionalHostEndpoints []Endpoint      `pb:"additional_host_endpoints"`
}

// NodeSet is rack_manager.NodeSet.
type NodeSet struct {
	Nodes []NodeInfo `pb:"nodes"`
}

// NodeOperationResult is rack_manager.NodeOperationResult.
type NodeOperationResult struct {
	NodeID       string `pb:"node_id"`
	Status       int32  `pb:"status"`
	ErrorMessage string `pb:"error_message"`
}

// NodeOperationStats is rack_manager.NodeOperationStats.
type NodeOperationStats struct {
	TotalNodes      uint32 `pb:"total_nodes"`
	SuccessfulNodes uint32 `pb:"successful_nodes"`
	FailedNodes     uint32 `pb:"failed_nodes"`
}

// NodeBatchResponse is rack_manager.NodeBatchResponse.
type NodeBatchResponse struct {
	Status      int32                 `pb:"status"`
	Message     string                `pb:"message"`
	NodeResults []NodeOperationResult `pb:"node_results"`
	JobID       string                `pb:"job_id"`
	Stats       *NodeOperationStats   `pb:"stats"`
}

// JobStatus is rack_manager.JobStatus (without its timestamps).
type JobStatus struct {
	JobID            string   `pb:"job_id"`
	ParentJobID      *string  `pb:"parent_job_id"`
	ChildJobIDs      []string `pb:"child_job_ids"`
	ExecutionState   int32    `pb:"execution_state"`
	ErrorMessage     string   `pb:"error_message"`
	ErrorCode        int32    `pb:"error_code"`
	ResultJSON       string   `pb:"result_json"`
	StateDescription string   `pb:"state_description"`
	RackID           *string  `pb:"rack_id"`
	NodeID           *string  `pb:"node_id"`
}

// GetVersionRequest is rack_manager.GetVersionRequest.
type GetVersionRequest struct{}

// GetVersionResponse is rack_manager.GetVersionResponse.
type GetVersionResponse struct {
	Version string `pb:"version"`
}

// GetJobStatusRequest is rack_manager.GetJobStatusRequest.
type GetJobStatusRequest struct {
	JobID                 string `pb:"job_id"`
	IncludeChildJobStates bool   `pb:"include_child_job_states"`
}

// GetJobStatusResponse is rack_manager.GetJobStatusResponse.
type GetJobStatusResponse struct {
	JobStates []JobStatus `pb:"job_states"`
}

// UpdateSwitchSystemPasswordRequest is
// rack_manager.UpdateSwitchSystemPasswordRequest.
type UpdateSwitchSystemPasswordRequest struct {
	Nodes    *NodeSet `pb:"nodes"`
	Username string   `pb:"username"`
	Password string   `pb:"password"`
}

// UpdateSwitchSystemPasswordResponse is
// rack_manager.UpdateSwitchSystemPasswordResponse.
type UpdateSwitchSystemPasswordResponse struct {
	Response *NodeBatchResponse `pb:"response"`
}

// BatchGetNodeDeviceInfoRequest is rack_manager.BatchGetNodeDeviceInfoRequest.
type BatchGetNodeDeviceInfoRequest struct {
	Nodes *NodeSet `pb:"nodes"`
}

// NodeDeviceInfo is rack_manager.NodeDeviceInfo.
type NodeDeviceInfo struct {
	NodeID     string  `pb:"node_id"`
	ChassisSN  *int64  `pb:"chassis_sn"`
	SlotNumber *uint32 `pb:"slot_number"`
	TrayIndex  *uint32 `pb:"tray_index"`
}

// BatchGetNodeDeviceInfoResponse is
// rack_manager.BatchGetNodeDeviceInfoResponse.
type BatchGetNodeDeviceInfoResponse struct {
	Status            int32               `pb:"status"`
	Message           string              `pb:"message"`
	NodeDeviceDetails []NodeDeviceInfo    `pb:"node_device_details"`
	Stats             *NodeOperationStats `pb:"stats"`
}

// ConfigureSwitchCertificateRequest is
// rack_manager.ConfigureSwitchCertificateRequest.
type ConfigureSwitchCertificateRequest struct {
	Nodes     *NodeSet `pb:"nodes"`
	Services  []int32  `pb:"services"`
	TestHello bool     `pb:"test_hello"`
	Domain    *string  `pb:"domain"`
}

// ConfigureSwitchCertificateJobInfo is
// rack_manager.ConfigureSwitchCertificateJobInfo.
type ConfigureSwitchCertificateJobInfo struct {
	NodeID string `pb:"node_id"`
	JobID  string `pb:"job_id"`
}

// ConfigureSwitchCertificateResponse is
// rack_manager.ConfigureSwitchCertificateResponse.
type ConfigureSwitchCertificateResponse struct {
	Response *NodeBatchResponse                  `pb:"response"`
	Jobs     []ConfigureSwitchCertificateJobInfo `pb:"jobs"`
}

// GetConfigureSwitchCertificateJobStatusRequest is
// rack_manager.GetConfigureSwitchCertificateJobStatusRequest.
type GetConfigureSwitchCertificateJobStatusRequest struct {
	JobID string `pb:"job_id"`
}

// GetConfigureSwitchCertificateJobStatusResponse is
// rack_manager.GetConfigureSwitchCertificateJobStatusResponse (without its
// timestamps).
type GetConfigureSwitchCertificateJobStatusResponse struct {
	Status       int32  `pb:"status"`
	JobID        string `pb:"job_id"`
	State        string `pb:"state"`
	Message      string `pb:"message"`
	RackID       string `pb:"rack_id"`
	NodeID       string `pb:"node_id"`
	ErrorMessage string `pb:"error_message"`
	ResultJSON   string `pb:"result_json"`
}

// BatchDisableSwitchMtlsRequest is rack_manager.BatchDisableSwitchMtlsRequest.
type BatchDisableSwitchMtlsRequest struct {
	Nodes    *NodeSet `pb:"nodes"`
	Services []int32  `pb:"services"`
}

// BatchDisableSwitchMtlsResponse is
// rack_manager.BatchDisableSwitchMtlsResponse.
type BatchDisableSwitchMtlsResponse struct {
	Response *NodeBatchResponse `pb:"response"`
}

// ScaleUpFabricStaticConfig is rack_manager.ScaleUpFabricStaticConfig.
type ScaleUpFabricStaticConfig struct {
	ConfigFileName string `pb:"config_file_name"`
	Key            string `pb:"key"`
	Value          string `pb:"value"`
}

// ScaleUpFabricSwitchStatus is rack_manager.ScaleUpFabricSwitchStatus.
type ScaleUpFabricSwitchStatus struct {
	NodeID              string `pb:"node_id"`
	Enabled             bool   `pb:"enabled"`
	FabricManagerStatus string `pb:"fabric_manager_status"`
	ErrorMessage        string `pb:"error_message"`
}

// ScaleUpFabricStatus is rack_manager.ScaleUpFabricStatus.
type ScaleUpFabricStatus struct {
	TopologyType       string                      `pb:"topology_type"`
	ExtraStaticConfigs []ScaleUpFabricStaticConfig `pb:"extra_static_configs"`
	Switches           []ScaleUpFabricSwitchStatus `pb:"switches"`
}

// GetScaleUpFabricStatusRequest is rack_manager.GetScaleUpFabricStatusRequest.
type GetScaleUpFabricStatusRequest struct {
	Nodes  *NodeSet `pb:"nodes"`
	Domain *string  `pb:"domain"`
}

// GetScaleUpFabricStatusResponse is
// rack_manager.GetScaleUpFabricStatusResponse.
type GetScaleUpFabricStatusResponse struct {
	Status       int32                `pb:"status"`
	FabricStatus *ScaleUpFabricStatus `pb:"fabric_status"`
	ErrorMessage string               `pb:"error_message"`
}

// BatchGetScaleUpFabricServiceStatusRequest is
// rack_manager.BatchGetScaleUpFabricServiceStatusRequest.
type BatchGetScaleUpFabricServiceStatusRequest struct {
	Nodes *NodeSet `pb:"nodes"`
}

// ScaleUpFabricServiceStatusEntry is
// rack_manager.ScaleUpFabricServiceStatusEntry.
type ScaleUpFabricServiceStatusEntry struct {
	StatusJSON   string `pb:"status_json"`
	ErrorMessage string `pb:"error_message"`
}

// BatchGetScaleUpFabricServiceStatusResponse is
// rack_manager.BatchGetScaleUpFabricServiceStatusResponse.
type BatchGetScaleUpFabricServiceStatusResponse struct {
	Status          int32                                      `pb:"status"`
	ServiceStatuses map[string]ScaleUpFabricServiceStatusEntry `pb:"service_statuses"`
	Stats           *NodeOperationStats                        `pb:"stats"`
}

// ScaleUpFabricConfig is rack_manager_v2.ScaleUpFabricConfig.
type ScaleUpFabricConfig struct {
	TopologyType       string                      `pb:"topology_type"`
	ExtraStaticConfigs []ScaleUpFabricStaticConfig `pb:"extra_static_configs"`
}

// ConfigureScaleUpFabricManagerRequest is
// rack_manager_v2.ConfigureScaleUpFabricManagerRequest (without `layout`,
// which Core never sets).
type ConfigureScaleUpFabricManagerRequest struct {
	Nodes               *NodeSet             `pb:"nodes"`
	PrimarySwitchNodeID *string              `pb:"primary_switch_node_id"`
	Domain              *string              `pb:"domain"`
	Config              *ScaleUpFabricConfig `pb:"config"`
}

// ConfigureScaleUpFabricManagerResponse is
// rack_manager_v2.ConfigureScaleUpFabricManagerResponse (without
// `selected_fabrics`, which Core does not read).
type ConfigureScaleUpFabricManagerResponse struct {
	JobID string `pb:"job_id"`
}
