package machinecontroller

import (
	"context"
	"database/sql"
	"sort"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// DpfOperations is the Kubernetes side of the DPF path: the part of Core's
// crate::dpf::DpfOperations trait (crates/machine-controller/src/dpf.rs:75)
// the ported states call. DpfSdkOps is the implementation over the DPF SDK.
//
// Not carried over, because their callers are not ported: the BMC rotation
// operations (observe_bmc_credential, ensure_bmc_rotation_secret,
// set_bmc_credential_reference, delete_old_bmc_credential_secret,
// bmc_rotation_secret_exists), the deletion operations (force_delete_host,
// delete_host_bmc_credential_secrets, bmc_credential_resources_gone), the
// reprovision and deployment migration operations (reprovision_dpu,
// snapshot_host, transfer_dpu_node_deployment_labels,
// delete_source_dpus_for_deployment_migration), the service inventory
// (list_service_template_versions, get_service_versions_for_dpu,
// find_outdated_dpus_dpf) and the service VPC operations (DPUService,
// detached interfaces and chains, device placement and node labels).
type DpfOperations interface {
	// SupportsPerDpuBmcCredentials is supports_per_dpu_bmc_credentials.
	SupportsPerDpuBmcCredentials() bool
	// RegisterDpuDevice is register_dpu_device. expected is the host's
	// expected machine, nil when it has none.
	RegisterDpuDevice(ctx context.Context, info dpf.DpuDeviceInfo, expected *machinedb.DpfExpectedMachine, deploymentType dpf.DeploymentType) error
	// RegisterDpuNode is register_dpu_node.
	RegisterDpuNode(ctx context.Context, info dpf.DpuNodeInfo) error
	// ReleaseMaintenanceHold is release_maintenance_hold.
	ReleaseMaintenanceHold(ctx context.Context, nodeName string) error
	// GetDpuPhaseObservation is get_dpu_phase_observation.
	GetDpuPhaseObservation(ctx context.Context, dpuDeviceName, nodeName string) (dpf.PhaseObservation, error)
	// GetDpuPhaseObservationsForDeploymentType is
	// get_dpu_phase_observations_for_deployment_type. A nil map with a nil
	// error is Core's Ok(None).
	GetDpuPhaseObservationsForDeploymentType(ctx context.Context, dpuDeviceNames []string, nodeName string, deploymentType dpf.DeploymentType) (map[string]dpf.PhaseObservation, error)
	// IsRebootRequired is is_reboot_required.
	IsRebootRequired(ctx context.Context, nodeName string) (bool, error)
	// RebootComplete is reboot_complete.
	RebootComplete(ctx context.Context, nodeName string) error
	// DeploymentTypeForDpu is deployment_type_for_dpu.
	DeploymentTypeForDpu(dpu *machinemodel.Machine, astraNics bool) (dpf.DeploymentType, error)
	// VerifyNodeLabels is verify_node_labels.
	VerifyNodeLabels(ctx context.Context, nodeName string, deploymentType dpf.DeploymentType) (bool, error)
	// IsDpuOutdated is is_dpu_outdated.
	IsDpuOutdated(ctx context.Context, dpuName string) (bool, error)
}

// dpfExplorationSuppressionReason is the reason of the suppression rows
// update_exploration_suppression writes (handler/dpf.rs:86).
const dpfExplorationSuppressionReason = "DPU provisioning in progress; exploration resumes automatically when all Site Explorer suppressions are cleared"

// dpfUpdateExplorationSuppression is dpf::update_exploration_suppression
// (handler/dpf.rs:57), called when a transition changes whether the state
// suppresses site exploration for DPF provisioning. The suppression and the
// controller transition share the outcome's transaction.
func (h *Handler) dpfUpdateExplorationSuppression(ctx context.Context, outcome Outcome, snap *Snapshot, suppress bool, hctx *HandlerContext) (Outcome, error) {
	// Provisioning does not wait for acknowledgement or cancel in-flight
	// Redfish exploration requests. Site Explorer skips these BMCs from its
	// next cycle.
	var macs []nettype.MAC
	for _, dpu := range snap.DpuSnapshots {
		if mac := dpu.Row.BmcInfo.Mac; mac != nil {
			macs = append(macs, nettype.MAC(*mac))
		}
	}
	if mac := snap.HostSnapshot.Row.BmcInfo.Mac; mac != nil {
		macs = append(macs, nettype.MAC(*mac))
	}
	// sort_unstable + dedup
	sort.Slice(macs, func(i, j int) bool { return string(macs[i][:]) < string(macs[j][:]) })
	deduped := macs[:0]
	for i, mac := range macs {
		if i == 0 || mac != macs[i-1] {
			deduped = append(deduped, mac)
		}
	}
	macs = deduped

	outcome, fErr, txErr := outcome.InTransaction(ctx, hctx.Services.DB, func(tx *sql.Tx) error {
		for _, mac := range macs {
			if suppress {
				if _, err := exploredb.SuppressionUpsert(ctx, tx, &exploredb.NewBmcSuppression{
					BmcMacAddress: mac,
					Subsystem:     exploredb.SubsystemSiteExplorer,
					Source:        exploredb.SourceDpfProvisioning,
					Reason:        dpfExplorationSuppressionReason,
				}); err != nil {
					return dbErr(err)
				}
			} else if _, err := exploredb.SuppressionDelete(ctx, tx, mac,
				exploredb.SubsystemSiteExplorer, exploredb.SourceDpfProvisioning); err != nil {
				return dbErr(err)
			}
		}
		return nil
	})
	if txErr != nil {
		return outcome, txErr
	}
	if fErr != nil {
		return outcome, fErr
	}
	return outcome, nil
}
