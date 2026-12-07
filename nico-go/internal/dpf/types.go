package dpf

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
)

// Namespace is carbide_dpf::NAMESPACE (crates/dpf/src/lib.rs:111).
const Namespace = "dpf-operator-system"

// Labels and annotations of the NICo <-> DPF contract.
const (
	// DpuMachineIDLabel is DPU_MACHINE_ID_LABEL (types.rs:36).
	DpuMachineIDLabel = "carbide.nvidia.com/dpu-machine-id"
	// DpuEnabledNodeLabel is DPU_ENABLED_NODE_LABEL (types.rs:79).
	DpuEnabledNodeLabel = "feature.node.kubernetes.io/dpu-enabled"
	// ControlledDeviceLabel is CONTROLLED_DEVICE_LABEL
	// (machine-controller/src/dpf.rs:61).
	ControlledDeviceLabel = "carbide.nvidia.com/controlled.device"
	// HostBmcIPLabel is HOST_BMC_IP_LABEL (machine-controller/src/dpf.rs:65).
	HostBmcIPLabel = "carbide.nvidia.com/host-bmc-ip"
	// IsPrimaryDpuLabel is the literal of CarbideDPFLabeler::device_labels
	// (machine-controller/src/dpf.rs:513).
	IsPrimaryDpuLabel = "carbide.nvidia.com/is-primary-dpu"
	// DpuOwnedByDeploymentLabel is DPU_OWNED_BY_DEPLOYMENT_LABEL (sdk.rs:141).
	DpuOwnedByDeploymentLabel = "svc.dpu.nvidia.com/owned-by-dpudeployment"
	// RestartAnnotation is RESTART_ANNOTATION (sdk.rs:162).
	RestartAnnotation = "provisioning.dpu.nvidia.com/dpunode-external-reboot-required"
	// HoldAnnotation is HOLD_ANNOTATION (sdk.rs:164).
	HoldAnnotation = "provisioning.dpu.nvidia.com/wait-for-external-nodeeffect"
	// SharedBmcSecretName is SECRET_NAME (sdk.rs:136).
	SharedBmcSecretName = "bmc-shared-password"
	// OperatorConfigName is DPF_OPERATOR_CONFIG_NAME (sdk.rs:4216).
	OperatorConfigName = "dpfoperatorconfig"
	// bmcCredentialDeviceLabel and bmcCredentialVersionLabel are DEVICE_LABEL
	// and VERSION_LABEL (sdk/bmc_credentials.rs:27).
	bmcCredentialDeviceLabel  = "carbide.nvidia.com/bmc-credential-device"
	bmcCredentialVersionLabel = "carbide.nvidia.com/bmc-credential-version"
	// FieldManager is the server-side apply field manager of
	// repository/kube.rs.
	FieldManager = "carbide-dpf-sdk"
)

// DeploymentType is DpuDeploymentType (types.rs:1241).
type DeploymentType int

// The deployment types, in Core's declaration order.
const (
	DeploymentBf3 DeploymentType = iota
	DeploymentBf3Gb200
	DeploymentBf4Generic
	DeploymentBf4Astra
)

// String is the Debug rendering of DpuDeploymentType, which Core's messages
// use.
func (t DeploymentType) String() string {
	switch t {
	case DeploymentBf3:
		return "Bf3"
	case DeploymentBf3Gb200:
		return "Bf3Gb200"
	case DeploymentBf4Generic:
		return "Bf4Generic"
	case DeploymentBf4Astra:
		return "Bf4Astra"
	}
	return fmt.Sprintf("DeploymentType(%d)", int(t))
}

// DpuNodeCRName is dpu_node_cr_name (sdk.rs:474).
func DpuNodeCRName(nodeID string) string { return "node-" + nodeID }

// DpuDeviceCRName is dpu_device_cr_name (sdk.rs:482).
func DpuDeviceCRName(deviceID string) string { return "device-" + deviceID }

// DpuCRName is dpu_cr_name (sdk.rs:489).
func DpuCRName(deviceID, nodeID string) string {
	return DpuNodeCRName(nodeID) + "-" + DpuDeviceCRName(deviceID)
}

// NodeIDFromDpuNodeCRName is node_id_from_dpu_node_cr_name (sdk.rs:498).
func NodeIDFromDpuNodeCRName(nodeCRName string) string {
	return strings.TrimPrefix(nodeCRName, "node-")
}

// ObjectMeta is the part of Kubernetes object metadata the SDK reads and
// writes.
type ObjectMeta struct {
	Name              string            `json:"name,omitempty"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Generation        *int64            `json:"generation,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	DeletionTimestamp *string           `json:"deletionTimestamp,omitempty"`
}

// Condition is metav1.Condition.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`
}

// DPUDevice is the DPUDevice CR (provisioning.dpu.nvidia.com/v1alpha1).
type DPUDevice struct {
	APIVersion string           `json:"apiVersion,omitempty"`
	Kind       string           `json:"kind,omitempty"`
	Metadata   ObjectMeta       `json:"metadata"`
	Spec       DPUDeviceSpec    `json:"spec"`
	Status     *DPUDeviceStatus `json:"status,omitempty"`
}

// DPUDeviceSpec is DpuDeviceSpec.
type DPUDeviceSpec struct {
	BmcCredentialSecretName *string                    `json:"bmcCredentialSecretName,omitempty"`
	BmcFactoryResetPolicy   *string                    `json:"bmcFactoryResetPolicy,omitempty"`
	BmcIP                   *string                    `json:"bmcIp,omitempty"`
	BmcPort                 *int32                     `json:"bmcPort,omitempty"`
	Cluster                 *DPUDeviceCluster          `json:"cluster,omitempty"`
	NicDeviceCount          *int32                     `json:"nicDeviceCount,omitempty"`
	NumberOfPFs             *int32                     `json:"numberOfPFs,omitempty"`
	Opn                     *string                    `json:"opn,omitempty"`
	Pf0Name                 *string                    `json:"pf0Name,omitempty"`
	Psid                    *string                    `json:"psid,omitempty"`
	SerialNumber            string                     `json:"serialNumber"`
	Values                  map[string]json.RawMessage `json:"values,omitempty"`
}

// DPUDeviceCluster is DpuDeviceCluster.
type DPUDeviceCluster struct {
	NodeAnnotations map[string]string `json:"nodeAnnotations,omitempty"`
	NodeLabels      map[string]string `json:"nodeLabels,omitempty"`
}

// DPUDeviceStatus is the part of DpuDeviceStatus the SDK reads.
type DPUDeviceStatus struct {
	BmcCredentialSecretName *string     `json:"bmcCredentialSecretName,omitempty"`
	Conditions              []Condition `json:"conditions,omitempty"`
}

// DPUNode is the DPUNode CR.
type DPUNode struct {
	APIVersion string      `json:"apiVersion,omitempty"`
	Kind       string      `json:"kind,omitempty"`
	Metadata   ObjectMeta  `json:"metadata"`
	Spec       DPUNodeSpec `json:"spec"`
}

// DPUNodeSpec is DpuNodeSpec.
type DPUNodeSpec struct {
	Dpus             []DPUNodeDpu             `json:"dpus,omitempty"`
	NodeRebootMethod *DPUNodeNodeRebootMethod `json:"nodeRebootMethod,omitempty"`
}

// DPUNodeDpu is DpuNodeDpus.
type DPUNodeDpu struct {
	Name string `json:"name"`
}

// DPUNodeNodeRebootMethod is DpuNodeNodeRebootMethod. Only `external` is
// ever set.
type DPUNodeNodeRebootMethod struct {
	External *struct{} `json:"external,omitempty"`
}

// DPU is the DPU CR, which the DPF operator creates.
type DPU struct {
	APIVersion string     `json:"apiVersion,omitempty"`
	Kind       string     `json:"kind,omitempty"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       DPUSpec    `json:"spec"`
	// Status is kept as the server sent it, because a failure observation
	// carries the whole of it.
	Status json.RawMessage `json:"status,omitempty"`
}

// DPUSpec is the part of DpuSpec the SDK reads.
type DPUSpec struct {
	Bfb               *string `json:"bfb,omitempty"`
	BlueFieldSoftware *string `json:"blueFieldSoftware,omitempty"`
	BmcIP             *string `json:"bmcIP,omitempty"`
	DpuDeviceName     string  `json:"dpuDeviceName"`
	DpuFlavor         string  `json:"dpuFlavor"`
	DpuNodeName       string  `json:"dpuNodeName"`
	SerialNumber      string  `json:"serialNumber,omitempty"`
}

// dpuStatusFields is the part of DpuStatus the SDK reads.
type dpuStatusFields struct {
	Phase      *string     `json:"phase,omitempty"`
	BfbFile    *string     `json:"bfbFile,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

// status decodes the fields of the DPU's status the SDK reads. ok is false
// when the DPU has no status.
func (d *DPU) status() (fields dpuStatusFields, ok bool) {
	if len(d.Status) == 0 || string(d.Status) == "null" {
		return fields, false
	}
	if err := json.Unmarshal(d.Status, &fields); err != nil {
		return fields, false
	}
	return fields, true
}

// DPUDeployment is the part of the DPUDeployment CR
// (svc.dpu.nvidia.com/v1alpha1) the SDK reads.
type DPUDeployment struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     struct {
		Dpus struct {
			Bfb               *string `json:"bfb,omitempty"`
			BlueFieldSoftware *string `json:"blueFieldSoftware,omitempty"`
			Flavor            *string `json:"flavor,omitempty"`
			FlavorTemplate    *string `json:"flavorTemplate,omitempty"`
			DpuSets           []struct {
				DpuNodeSelector *struct {
					MatchLabels map[string]string `json:"matchLabels,omitempty"`
				} `json:"dpuNodeSelector,omitempty"`
			} `json:"dpuSets,omitempty"`
		} `json:"dpus"`
	} `json:"spec"`
	Status *struct {
		Conditions []Condition `json:"conditions,omitempty"`
	} `json:"status,omitempty"`
}

// Secret is a core/v1 Secret. Data values are base64 in JSON, which
// encoding/json does for []byte.
type Secret struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   ObjectMeta        `json:"metadata"`
	Type       string            `json:"type,omitempty"`
	Immutable  *bool             `json:"immutable,omitempty"`
	Data       map[string][]byte `json:"data,omitempty"`
}

// DpuDeviceInfo is DpuDeviceInfo (types.rs:1251).
type DpuDeviceInfo struct {
	// DeviceID is the DPU's BMC MAC with hyphens, e.g. 01-02-03-04-05-06.
	DeviceID     string
	DpuBmcIP     netip.Addr
	HostBmcIP    netip.Addr
	SerialNumber string
	DpuMachineID string
	IsPrimary    bool
}

// DpuNodeInfo is DpuNodeInfo.
type DpuNodeInfo struct {
	NodeID         string
	HostBmcIP      netip.Addr
	DeviceIDs      []string
	DeploymentType DeploymentType
}

// Labeler is CarbideDPFLabeler (machine-controller/src/dpf.rs:477), the
// only ResourceLabeler Core builds the SDK with.
type Labeler struct {
	// NodeLabelKey is the BF3 deployment's node_label_key.
	NodeLabelKey string
	// DeploymentTypeLabels are the DPUNode selector labels of each
	// configured deployment (setup.rs build_deployment_type_labels).
	DeploymentTypeLabels map[DeploymentType]map[string]string
}

// DeviceLabels is CarbideDPFLabeler::device_labels.
func (l *Labeler) DeviceLabels(info DpuDeviceInfo) map[string]string {
	return map[string]string{
		ControlledDeviceLabel: "true",
		HostBmcIPLabel:        HostBmcIPLabelValue(info.HostBmcIP),
		IsPrimaryDpuLabel:     fmt.Sprintf("%t", info.IsPrimary),
		DpuMachineIDLabel:     info.DpuMachineID,
	}
}

// NodeLabels is CarbideDPFLabeler::node_labels.
func (l *Labeler) NodeLabels() map[string]string {
	return map[string]string{l.NodeLabelKey: "true", DpuEnabledNodeLabel: "true"}
}

// NodeLabelsForDeploymentType is
// CarbideDPFLabeler::node_labels_for_deployment_type. The result is a copy.
func (l *Labeler) NodeLabelsForDeploymentType(deploymentType DeploymentType) (map[string]string, error) {
	labels, ok := l.DeploymentTypeLabels[deploymentType]
	if !ok {
		return nil, ConfigError(fmt.Sprintf("no DPUDeployment configured for %s", deploymentType))
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		out[k] = v
	}
	return out, nil
}

// NodeContextLabels is CarbideDPFLabeler::node_context_labels.
func (l *Labeler) NodeContextLabels(info DpuNodeInfo) map[string]string {
	return map[string]string{HostBmcIPLabel: HostBmcIPLabelValue(info.HostBmcIP)}
}

// DpuLabelSelector is CarbideDPFLabeler::dpu_label_selector.
func (l *Labeler) DpuLabelSelector() string { return ControlledDeviceLabel + "=true" }

// HostBmcIPLabelValue is host_bmc_ip_label_value
// (machine-controller/src/dpf.rs:556): IPv4 as dotted decimal; IPv6 as eight
// four-digit hexadecimal groups separated by hyphens, because a label value
// cannot hold a colon.
func HostBmcIPLabelValue(ip netip.Addr) string {
	if ip.Is4() || ip.Is4In6() {
		// Rust's IpAddr keeps an IPv4-mapped IPv6 address as V6; netip
		// parses a dotted address as Is4, which is the V4 case.
		if ip.Is4() {
			return ip.String()
		}
	}
	raw := ip.As16()
	groups := make([]string, 8)
	for i := range groups {
		groups[i] = fmt.Sprintf("%02x%02x", raw[2*i], raw[2*i+1])
	}
	return strings.Join(groups, "-")
}
