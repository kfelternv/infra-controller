package machinecontroller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// Releasing the DPF maintenance hold that parks a host's DPUs while a
// changed DPUService revision waits to roll out:
// crates/machine-controller/src/dpu_service_sync.rs and
// handler/dpu_action_handler.rs.

// dpfCompletePendingSync is dpu_action_handler::complete_pending_sync
// (dpu_action_handler.rs:162): it marks the host's pending DPU service sync
// as done by NICo itself.
func dpfCompletePendingSync(ctx context.Context, hctx *HandlerContext, host *machinemodel.Machine) (bool, error) {
	completed, err := machinedb.DpfCompleteMachinePendingAction(ctx, hctx.Services.DB, host.ID,
		machinedb.MachinePendingActionKindDpuServiceSync, machinedb.MachinePendingActionActorAutomatic)
	if err != nil {
		return false, dbErr(err)
	}
	return completed, nil
}

// dpfReleaseOutcomeKind is the variant of a ReleaseOutcome
// (dpu_service_sync.rs:60).
type dpfReleaseOutcomeKind int

const (
	// dpfReleased: the hold was lifted and the pending action completed.
	dpfReleased dpfReleaseOutcomeKind = iota
	// dpfDeferredDpuOutdated: a DPU still differs from its DPUDeployment.
	dpfDeferredDpuOutdated
	// dpfDeferredUnknown: a DPU could not be evaluated at all.
	dpfDeferredUnknown
	// dpfDeferredHostAssigned: the host is assigned and the policy did not
	// permit disrupting it.
	dpfDeferredHostAssigned
	// dpfReleaseFailed: the attempt failed part-way.
	dpfReleaseFailed
)

// dpfReleaseOutcome is ReleaseOutcome (dpu_service_sync.rs:60).
type dpfReleaseOutcome struct {
	kind     dpfReleaseOutcomeKind
	dpu      machinemodel.MachineID
	instance string
	reason   string
}

// dpfReleaseHoldIfDpusAreCurrent is
// dpu_service_sync::release_hold_if_dpus_are_current (dpu_service_sync.rs:91)
// with TenantPolicy::RefuseIfAssigned and MachinePendingActionActor::Automatic,
// the values the Ready handler passes: it lifts the host's DPF maintenance
// hold once every DPU is confirmed to match its owning DPUDeployment, and
// completes the pending action.
//
// Not ported: TenantPolicy::AllowNamedInstance and the AdminCli actor, which
// only the admin API uses.
func dpfReleaseHoldIfDpusAreCurrent(ctx context.Context, sdk DpfOperations, hctx *HandlerContext, host *machinemodel.Machine, dpus []*machinemodel.Machine) dpfReleaseOutcome {
	nodeID, ok := host.DpfID()
	if !ok {
		return dpfReleaseOutcome{kind: dpfReleaseFailed,
			reason: "host has no BMC MAC, so its DPF node cannot be identified"}
	}
	nodeName := dpf.DpuNodeCRName(nodeID)

	// "Every DPU is current" is only a reason to release when there was at
	// least one DPU to check.
	if len(dpus) == 0 {
		return dpfReleaseOutcome{kind: dpfReleaseFailed,
			reason: "host has no DPU snapshots, so its DPUs cannot be checked for currency"}
	}

	// The hold is per node, so every DPU on the host must be current before
	// it is safe to lift.
	for _, dpu := range dpus {
		deviceID, ok := dpu.DpfID()
		if !ok {
			return dpfReleaseOutcome{kind: dpfDeferredUnknown, dpu: dpu.ID,
				reason: "DPU has no BMC MAC, so its DPU CR cannot be identified"}
		}
		outdated, err := sdk.IsDpuOutdated(ctx, dpf.DpuCRName(deviceID, nodeID))
		switch {
		case err != nil:
			return dpfReleaseOutcome{kind: dpfDeferredUnknown, dpu: dpu.ID, reason: err.Error()}
		case outdated:
			return dpfReleaseOutcome{kind: dpfDeferredDpuOutdated, dpu: dpu.ID}
		}
	}

	// The caller's tenant check ran against a snapshot, and the DPU checks
	// since have cost a Kubernetes round trip each, so an instance can
	// appear in that window. Releasing a hold cannot be taken back, so
	// re-read.
	instance, err := machinedb.DpfInstanceIDByMachineID(ctx, hctx.Services.DB, host.ID)
	if err != nil {
		return dpfReleaseOutcome{kind: dpfReleaseFailed,
			reason: fmt.Sprintf("could not confirm whether the host is assigned: %s", err)}
	}
	if instance != nil {
		// TenantPolicy::RefuseIfAssigned
		return dpfReleaseOutcome{kind: dpfDeferredHostAssigned, instance: *instance}
	}

	if err := sdk.ReleaseMaintenanceHold(ctx, nodeName); err != nil {
		return dpfReleaseOutcome{kind: dpfReleaseFailed,
			reason: fmt.Sprintf("failed to release the DPF maintenance hold: %s", err)}
	}

	// Only now, after a release that actually succeeded. Failing to record
	// the completion is the safe direction: the action stays outstanding and
	// a later pass releases an already-released hold, which is a no-op.
	if _, err := machinedb.DpfCompleteMachinePendingAction(ctx, hctx.Services.DB, host.ID,
		machinedb.MachinePendingActionKindDpuServiceSync, machinedb.MachinePendingActionActorAutomatic); err != nil {
		return dpfReleaseOutcome{kind: dpfReleaseFailed,
			reason: fmt.Sprintf("released the hold but could not record it as completed: %s", err)}
	}
	return dpfReleaseOutcome{kind: dpfReleased}
}

// dpfReleaseHoldForPendingSync is the release and the logging of
// dpu_action_handler::handle_pending_dpu_actions (dpu_action_handler.rs:102),
// after its gates. Every outcome is logged and none is an error.
func dpfReleaseHoldForPendingSync(ctx context.Context, sdk DpfOperations, hctx *HandlerContext, snap *Snapshot) {
	host := snap.HostSnapshot
	outcome := dpfReleaseHoldIfDpusAreCurrent(ctx, sdk, hctx, host, snap.DpuSnapshots)
	switch outcome.kind {
	case dpfReleased:
		slog.Info("Released the DPF maintenance hold so DPU services can roll out",
			"machine_id", host.ID.String(), "dpu_count", len(snap.DpuSnapshots))
	case dpfDeferredDpuOutdated:
		slog.Info("Holding the DPF maintenance hold: DPU still awaits reprovisioning",
			"machine_id", host.ID.String(), "dpu_machine_id", outcome.dpu.String())
	case dpfDeferredUnknown:
		slog.Warn("Could not determine whether the DPU is up to date; keeping the hold",
			"machine_id", host.ID.String(), "dpu_machine_id", outcome.dpu.String(), "reason", outcome.reason)
	case dpfDeferredHostAssigned:
		slog.Info("Host was assigned while its DPUs were being checked; keeping the hold",
			"machine_id", host.ID.String(), "instance_id", outcome.instance)
	case dpfReleaseFailed:
		slog.Warn("Could not release the DPF maintenance hold for DPU service sync",
			"machine_id", host.ID.String(), "reason", outcome.reason)
	}
}
