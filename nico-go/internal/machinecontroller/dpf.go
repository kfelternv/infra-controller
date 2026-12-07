package machinecontroller

import "context"

// DpfOperations is the Kubernetes side of the DPF path (Core:
// crate::dpf::DpfOperations over the crates/dpf SDK). The DPF path is not
// ported; the interface has no methods yet.
type DpfOperations interface{}

// dpfUpdateExplorationSuppression is dpf::update_exploration_suppression
// (handler/dpf.rs:57), called when a transition changes whether the state
// suppresses site exploration for DPF provisioning. Only DPF states
// (DpfStates WaitingForReady / HandleReboot) suppress exploration.
func (h *Handler) dpfUpdateExplorationSuppression(ctx context.Context, outcome Outcome, snap *Snapshot, suppress bool, hctx *HandlerContext) (Outcome, error) {
	return outcome, notPorted("DPF exploration suppression (dpf::update_exploration_suppression)")
}
