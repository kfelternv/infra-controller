package dpf

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// dpuWithOwningDeployment is DpfSdk::dpu_with_owning_deployment
// (sdk.rs:4797): a DPU CR with the DPUDeployment its
// svc.dpu.nvidia.com/owned-by-dpudeployment label names.
func (s *SDK) dpuWithOwningDeployment(ctx context.Context, dpuName string) (*DPU, string, *DPUDeployment, error) {
	dpu, err := s.getDpu(ctx, dpuName)
	if err != nil {
		return nil, "", nil, err
	}
	if dpu == nil {
		return nil, "", nil, InvalidState(fmt.Sprintf("DPU CR not found: %s", dpuName))
	}
	ownerLabel, ok := dpu.Metadata.Labels[DpuOwnedByDeploymentLabel]
	if !ok {
		return nil, "", nil, InvalidState(fmt.Sprintf("DPU %s is missing %s label", dpuName, DpuOwnedByDeploymentLabel))
	}
	deploymentName := strings.TrimPrefix(ownerLabel, s.namespace+"_")

	deployment := &DPUDeployment{}
	found, err := s.client.Get(ctx, ResourceDPUDeployment, s.namespace, deploymentName, deployment)
	if err != nil {
		return nil, "", nil, KubeError(err)
	}
	if !found {
		return nil, "", nil, InvalidState(fmt.Sprintf("DPUDeployment %s not found for DPU %s", deploymentName, dpuName))
	}
	return dpu, deploymentName, deployment, nil
}

// IsDpuOutdated is DpfSdk::is_dpu_outdated (sdk.rs:4845): whether one DPU's
// installed BFB, BlueFieldSoftware or flavor differs from what its owning
// DPUDeployment declares. A DPU that cannot be evaluated reports true.
func (s *SDK) IsDpuOutdated(ctx context.Context, dpuName string) (bool, error) {
	dpu, deploymentName, deployment, err := s.dpuWithOwningDeployment(ctx, dpuName)
	if err != nil {
		return false, err
	}
	if !dpuDeploymentIsReady(deployment) {
		slog.Info("DPU's owning DPUDeployment is not ready; treating the DPU as outdated",
			"dpu_name", dpuName, "deployment", deploymentName)
		return true, nil
	}
	switch result, mismatch := dpuComparison(s.namespace, dpu, deployment); result {
	case comparisonMatch:
		return false, nil
	case comparisonMismatch:
		slog.Info("DPU does not match its owning DPUDeployment",
			"dpu_name", dpuName, "deployment", deploymentName,
			"target_source", mismatch.targetSource, "mismatch", mismatch.String())
		return true, nil
	default:
		slog.Warn("DPU could not be compared against its owning DPUDeployment; treating it as outdated",
			"dpu_name", dpuName, "deployment", deploymentName)
		return true, nil
	}
}
