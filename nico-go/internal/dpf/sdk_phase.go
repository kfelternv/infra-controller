package dpf

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

type jsonRaw = json.RawMessage

func mustJSON(v any) jsonRaw {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

// PhaseKind is the variant of DpuPhase (types.rs:1329).
type PhaseKind int

// The DpuPhase variants.
const (
	PhaseProvisioning PhaseKind = iota
	PhaseNodeEffect
	PhaseRebooting
	PhaseReady
	PhaseError
	PhaseDeleting
)

// Phase is DpuPhase: the DPF operator's phase, reduced to the states NICo
// acts on. Detail is the payload of Provisioning.
type Phase struct {
	Kind   PhaseKind
	Detail string
}

// The CRD's status.phase values (crates/dpf/crds, dpus) and the
// DpuStatusPhase variant each one deserializes to.
var statusPhaseVariants = map[string]string{
	"Initializing":                  "Initializing",
	"Node Effect":                   "NodeEffect",
	"Pending":                       "Pending",
	"Update Firmware":               "UpdateFirmware",
	"Config FW Parameters":          "ConfigFwParameters",
	"Prepare BFB":                   "PrepareBfb",
	"OS Installing":                 "OsInstalling",
	"DPU Config":                    "DpuConfig",
	"DPU Cluster Config":            "DpuClusterConfig",
	"Host Network Configuration":    "HostNetworkConfiguration",
	"Service Readiness":             "ServiceReadiness",
	"Ready":                         "Ready",
	"Error":                         "Error",
	"Deleting":                      "Deleting",
	"Rebooting":                     "Rebooting",
	"Perform ARM Force Restart":     "PerformArmForceRestart",
	"BMC Force Restart":             "BmcForceRestart",
	"Initialize Interface":          "InitializeInterface",
	"Node Effect Removal":           "NodeEffectRemoval",
	"Checking Host Reboot Required": "CheckingHostRebootRequired",
}

// PhaseFromStatus is `impl From<DpuStatusPhase> for DpuPhase`
// (types.rs:1363) applied to a CRD status.phase string. ok is false for a
// string the CRD does not list, which Core cannot deserialize.
func PhaseFromStatus(statusPhase string) (Phase, bool) {
	variant, ok := statusPhaseVariants[statusPhase]
	if !ok {
		return Phase{}, false
	}
	switch variant {
	case "NodeEffect", "NodeEffectRemoval":
		return Phase{Kind: PhaseNodeEffect}, true
	case "Ready":
		return Phase{Kind: PhaseReady}, true
	case "Error":
		return Phase{Kind: PhaseError}, true
	case "Deleting":
		return Phase{Kind: PhaseDeleting}, true
	case "Rebooting", "CheckingHostRebootRequired":
		return Phase{Kind: PhaseRebooting}, true
	}
	return Phase{Kind: PhaseProvisioning, Detail: variant}, true
}

// FailureObservation is DpuFailureObservation (types.rs:1294). Its JSON is
// what Core stores in the DpfProvisioning failure cause.
//
// Difference from Core: `status` is the DPU's status as the API server sent
// it. Core re-serializes its typed DpuStatus, so key order and the handling
// of fields the generated type does not know can differ.
type FailureObservation struct {
	Name              *string         `json:"name"`
	Namespace         *string         `json:"namespace"`
	UID               *string         `json:"uid"`
	ResourceVersion   *string         `json:"resourceVersion"`
	Generation        *int64          `json:"generation"`
	Deployment        *string         `json:"deployment"`
	DpuNodeName       string          `json:"dpuNodeName"`
	DpuDeviceName     string          `json:"dpuDeviceName"`
	DpuFlavor         string          `json:"dpuFlavor"`
	Bfb               *string         `json:"bfb"`
	BlueFieldSoftware *string         `json:"blueFieldSoftware"`
	Status            json.RawMessage `json:"status"`
}

// PhaseObservation is DpuPhaseObservation (types.rs:1284).
type PhaseObservation struct {
	Phase Phase
	// Failure is set only for a DPU in the Error phase that is not being
	// deleted.
	Failure *FailureObservation
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// phaseObservationFromDpu is DpuPhaseObservation::from_dpu (sdk.rs:3892).
func phaseObservationFromDpu(dpu *DPU, crName string) (PhaseObservation, error) {
	// Kubernetes keeps the CR while DPF's finalizer cleans up, so
	// `status.phase` can still be `Ready` or `Error` after deletion starts.
	// Report `Deleting` so callers wait for removal instead of acting on that
	// stale status.
	if dpu.Metadata.DeletionTimestamp != nil {
		return PhaseObservation{Phase: Phase{Kind: PhaseDeleting}}, nil
	}
	status, ok := dpu.status()
	if !ok {
		return PhaseObservation{}, InvalidState(fmt.Sprintf("DPU %s has no status", crName))
	}
	if status.Phase == nil {
		return PhaseObservation{}, InvalidState(fmt.Sprintf("DPU %s has no status phase", crName))
	}
	phase, ok := PhaseFromStatus(*status.Phase)
	if !ok {
		return PhaseObservation{}, KubeError(fmt.Errorf("DPU %s: unknown status.phase %q", crName, *status.Phase))
	}
	observation := PhaseObservation{Phase: phase}
	if phase.Kind == PhaseError {
		failure := &FailureObservation{
			Name:              optString(dpu.Metadata.Name),
			Namespace:         optString(dpu.Metadata.Namespace),
			UID:               optString(dpu.Metadata.UID),
			ResourceVersion:   optString(dpu.Metadata.ResourceVersion),
			Generation:        dpu.Metadata.Generation,
			DpuNodeName:       dpu.Spec.DpuNodeName,
			DpuDeviceName:     dpu.Spec.DpuDeviceName,
			DpuFlavor:         dpu.Spec.DpuFlavor,
			Bfb:               dpu.Spec.Bfb,
			BlueFieldSoftware: dpu.Spec.BlueFieldSoftware,
			Status:            dpu.Status,
		}
		if owner, ok := dpu.Metadata.Labels[DpuOwnedByDeploymentLabel]; ok {
			failure.Deployment = &owner
		}
		observation.Failure = failure
	}
	return observation, nil
}

// GetDpuPhaseObservation is DpfSdk::get_dpu_phase_observation (sdk.rs:3960).
func (s *SDK) GetDpuPhaseObservation(ctx context.Context, deviceID, nodeName string) (PhaseObservation, error) {
	crName := DpuCRName(deviceID, NodeIDFromDpuNodeCRName(nodeName))
	dpu, err := s.getDpu(ctx, crName)
	if err != nil {
		return PhaseObservation{}, err
	}
	if dpu == nil {
		return PhaseObservation{}, NotFound("DPU", crName)
	}
	return phaseObservationFromDpu(dpu, crName)
}

// dpuDeploymentOwnerLabelValue is dpu_deployment_owner_label_value
// (sdk.rs:150).
func dpuDeploymentOwnerLabelValue(namespace, deploymentName string) string {
	return namespace + "_" + deploymentName
}

// dpuDeploymentIsReady is dpu_deployment_is_ready (sdk.rs:4466).
func dpuDeploymentIsReady(d *DPUDeployment) bool {
	if d.Metadata.Generation == nil || d.Status == nil || d.Status.Conditions == nil {
		return false
	}
	for _, cond := range d.Status.Conditions {
		if cond.Type == "DPUSetsReconciled" {
			return cond.Status == "True" && cond.ObservedGeneration != nil &&
				*cond.ObservedGeneration == *d.Metadata.Generation
		}
	}
	return false
}

// dpuDeploymentSelectsLabels is dpu_deployment_selects_labels (sdk.rs:4484).
func dpuDeploymentSelectsLabels(d *DPUDeployment, required map[string]string) bool {
	for _, set := range d.Spec.Dpus.DpuSets {
		if set.DpuNodeSelector == nil || set.DpuNodeSelector.MatchLabels == nil {
			continue
		}
		all := true
		for key, value := range required {
			if actual, ok := set.DpuNodeSelector.MatchLabels[key]; !ok || actual != value {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// deploymentForType is DpfSdk::deployment_for_type (sdk.rs:4176).
func (s *SDK) deploymentForType(ctx context.Context, deploymentType DeploymentType) (string, *DPUDeployment, error) {
	required, err := s.labeler.NodeLabelsForDeploymentType(deploymentType)
	if err != nil {
		return "", nil, err
	}
	if len(required) == 0 {
		return "", nil, ConfigError(fmt.Sprintf("DPUDeployment selector for %s is empty", deploymentType))
	}
	var list struct {
		Items []DPUDeployment `json:"items"`
	}
	if err := s.client.List(ctx, ResourceDPUDeployment, s.namespace, "", &list); err != nil {
		return "", nil, KubeError(err)
	}
	var match *DPUDeployment
	for i := range list.Items {
		d := &list.Items[i]
		if d.Metadata.DeletionTimestamp != nil || !dpuDeploymentSelectsLabels(d, required) {
			continue
		}
		if match != nil {
			return "", nil, InvalidState(fmt.Sprintf("multiple DPUDeployments select %s DPU nodes", deploymentType))
		}
		match = d
	}
	if match == nil {
		return "", nil, InvalidState(fmt.Sprintf("no DPUDeployment selects %s DPU nodes", deploymentType))
	}
	if match.Metadata.Name == "" {
		return "", nil, InvalidState(fmt.Sprintf("DPUDeployment selecting %s DPU nodes has no name", deploymentType))
	}
	return match.Metadata.Name, match, nil
}

// dpuMismatch is DpuMismatch, as its Display renders it.
type dpuMismatch struct {
	dpuCRName     string
	targetSource  string
	currentSource *string
	targetFlavor  *string
	currentFlavor string
}

// String is `impl Display for DpuMismatch` (types.rs:348).
func (m dpuMismatch) String() string {
	var b strings.Builder
	sourceMismatch := m.currentSource == nil || *m.currentSource != m.targetSource
	if sourceMismatch {
		current := "<missing>"
		if m.currentSource != nil {
			current = *m.currentSource
		}
		fmt.Fprintf(&b, "expected provisioning source %s, found %s", m.targetSource, current)
	}
	if m.targetFlavor != nil && *m.targetFlavor != m.currentFlavor {
		if sourceMismatch {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "expected dpuFlavor %s, found %s", *m.targetFlavor, m.currentFlavor)
	}
	return b.String()
}

type dpuComparisonResult int

const (
	comparisonMatch dpuComparisonResult = iota
	comparisonMismatch
	comparisonInconclusive
)

// bfbFileBasename is bfb_file_basename (sdk.rs:4460).
func bfbFileBasename(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

// dpuComparison is dpu_comparison (sdk.rs:4395).
func dpuComparison(namespace string, dpu *DPU, deployment *DPUDeployment) (dpuComparisonResult, dpuMismatch) {
	if dpu.Metadata.Name == "" {
		return comparisonInconclusive, dpuMismatch{}
	}
	// DPUFlavorTemplate is rendered into a per-DPU DPUFlavor by DPF, so the
	// template name cannot be compared with DPU.spec.dpuFlavor.
	flavorMatches := deployment.Spec.Dpus.Flavor == nil || dpu.Spec.DpuFlavor == *deployment.Spec.Dpus.Flavor

	var targetSource string
	var currentSource *string
	bfb, software := deployment.Spec.Dpus.Bfb, deployment.Spec.Dpus.BlueFieldSoftware
	switch {
	case bfb != nil && software == nil:
		targetSource = fmt.Sprintf("%s-%s.bfb", namespace, *bfb)
		if status, ok := dpu.status(); ok && status.BfbFile != nil {
			base := bfbFileBasename(*status.BfbFile)
			currentSource = &base
		}
	case bfb == nil && software != nil:
		targetSource = *software
		currentSource = dpu.Spec.BlueFieldSoftware
	default:
		// Neither or both set violates the DPU CRD's
		// `has(self.bfb) != has(self.blueFieldSoftware)` rule.
		slog.Warn("Owning DPUDeployment sets neither or both of bfb and blueFieldSoftware; skipping",
			"dpu_name", dpu.Metadata.Name)
		return comparisonInconclusive, dpuMismatch{}
	}
	if currentSource != nil && *currentSource == targetSource && flavorMatches {
		return comparisonMatch, dpuMismatch{}
	}
	return comparisonMismatch, dpuMismatch{
		dpuCRName:     dpu.Metadata.Name,
		targetSource:  targetSource,
		currentSource: currentSource,
		targetFlavor:  deployment.Spec.Dpus.Flavor,
		currentFlavor: dpu.Spec.DpuFlavor,
	}
}

// GetDpuPhaseObservationsForDeploymentType is
// DpfSdk::get_dpu_phase_observations_for_deployment_type (sdk.rs:4047). A
// nil map with a nil error is Core's `Ok(None)`.
func (s *SDK) GetDpuPhaseObservationsForDeploymentType(ctx context.Context, deviceIDs []string, nodeName string, deploymentType DeploymentType) (map[string]PhaseObservation, error) {
	deploymentName, deployment, err := s.deploymentForType(ctx, deploymentType)
	if err != nil {
		return nil, err
	}
	if !dpuDeploymentIsReady(deployment) {
		return nil, nil
	}
	if deployment.Spec.Dpus.Flavor == nil {
		return nil, InvalidState(fmt.Sprintf(
			"DPUDeployment %s uses a DPUFlavorTemplate, which cannot be compared with DPU.spec.dpuFlavor", deploymentName))
	}
	expectedOwner := dpuDeploymentOwnerLabelValue(s.namespace, deploymentName)
	dpfID := NodeIDFromDpuNodeCRName(nodeName)
	observations := make(map[string]PhaseObservation, len(deviceIDs))
	for _, deviceID := range deviceIDs {
		if _, dup := observations[deviceID]; dup {
			return nil, nil
		}
		crName := DpuCRName(deviceID, dpfID)
		dpu, err := s.getDpu(ctx, crName)
		if err != nil {
			return nil, err
		}
		if dpu == nil {
			return nil, nil
		}
		owner, hasOwner := dpu.Metadata.Labels[DpuOwnedByDeploymentLabel]
		if !hasOwner || owner != expectedOwner || dpu.Metadata.DeletionTimestamp != nil {
			return nil, nil
		}
		status, ok := dpu.status()
		if !ok || status.Phase == nil {
			return nil, nil
		}
		phase, ok := PhaseFromStatus(*status.Phase)
		if !ok {
			return nil, KubeError(fmt.Errorf("DPU %s: unknown status.phase %q", crName, *status.Phase))
		}
		if phase.Kind == PhaseReady {
			switch result, mismatch := dpuComparison(s.namespace, dpu, deployment); result {
			case comparisonMismatch:
				return nil, InvalidState(fmt.Sprintf("Ready DPU %s does not match DPUDeployment %s; %s",
					mismatch.dpuCRName, deploymentName, mismatch))
			case comparisonInconclusive:
				return nil, InvalidState(fmt.Sprintf("DPU %s cannot be compared with DPUDeployment %s", crName, deploymentName))
			}
		}
		observation, err := phaseObservationFromDpu(dpu, crName)
		if err != nil {
			return nil, err
		}
		observations[deviceID] = observation
	}
	return observations, nil
}
