package machinecontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Handler is MachineStateHandler (handler.rs:297): the state handler for
// managed hosts.
type Handler struct {
	site *SiteConfig
}

var _ statecontroller.StateHandler[machinemodel.HostMachineID, Snapshot, State, Services, ObjectMetrics] = (*Handler)(nil)

// NewHandler is MachineStateHandlerBuilder::build with the values Core
// takes from the site config.
func NewHandler(site *SiteConfig) *Handler { return &Handler{site: site} }

func (h *Handler) reachability() ReachabilityParams {
	return h.site.MachineStateController.Reachability()
}

// handlerErr turns an error into the *StateHandlerError the processor
// records; a plain error is a GenericError, as in the framework.
func handlerErr(err error) error {
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.GenericError(err)
}

// HandleObjectState is `impl StateHandler for MachineStateHandler`
// (handler.rs:3777), the wrapper that runs on every pass before the
// state-specific handling.
func (h *Handler) HandleObjectState(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, _ State, hctx *HandlerContext) (Outcome, error) {
	wasDpfProvisioning := machinemodel.SuppressesExplorationForDpf(snap.ManagedState)
	_, isForceDeletion := snap.ManagedState.(machinemodel.ManagedHostStateForceDeletion)

	// handler.rs:3805 refreshes the per-object info metric series. The
	// machine metrics are not ported.

	// handler.rs:3811: extension_services::service_vpc::reconcile. Not
	// ported; it must be a no-op for the pass to continue.
	if !isForceDeletion && !serviceVpcReconcileIsNoop(snap) {
		return Outcome{}, notPorted("service VPC reconciliation (extension_services::service_vpc::reconcile) for a host that has service VPC state")
	}

	forceDeletePending := !isForceDeletion && snap.HostSnapshot.Row.ForceDeleteRequiresAdminAck != nil

	// handler.rs:3833-4006. With a force delete pending, Core continues only
	// saved power or reprovision recovery of an Assigned host and otherwise
	// waits for the administrative poll. The Assigned recoveries are not
	// ported.
	var earlyOutcome *Outcome
	if forceDeletePending {
		if _, assigned := snap.ManagedState.(machinemodel.ManagedHostStateAssigned); assigned {
			return Outcome{}, notPorted("force-delete handling of a host in Assigned (handler.rs:3833-4006)")
		}
		o := statecontroller.Wait[State]("Waiting for force-delete polling before releasing the Instance.")
		earlyOutcome = &o
	}

	if len(snap.HostSnapshot.AssociatedDpuMachineIDs()) > 0 && len(snap.DpuSnapshots) == 0 {
		// Retain cleanup outcomes without recording incomplete DPU snapshots.
		if earlyOutcome != nil {
			return *earlyOutcome, nil
		}
		switch snap.ManagedState.(type) {
		case machinemodel.ManagedHostStateBootConfiguring, machinemodel.ManagedHostStateNicFirmwareUpdating:
			// ready_boot_config_handles_missing_dpu_snapshots and NIC
			// firmware recovery continue without DPU snapshots.
			return Outcome{}, notPorted(fmt.Sprintf("hardware recovery with missing DPU snapshots in state %s", machinemodel.Display(snap.ManagedState)))
		}
		return Outcome{}, statecontroller.GenericError(errors.New("no DPU snapshot found"))
	}

	// record_metrics (handler.rs:564) is not ported.
	h.recordHealthHistory(hostMachineID, snap, hctx)

	if earlyOutcome != nil {
		return *earlyOutcome, nil
	}

	// handler.rs:4049: power manager handling, only in Ready, only when
	// `[power_manager_options] enabled` and no maintenance request is
	// pending.
	_, wasReady := snap.HostSnapshot.State.Value.(machinemodel.ManagedHostStateReady)
	if wasReady && h.site.PowerOptions.Enabled && snap.HostSnapshot.MachineMaintenanceRequested == nil {
		return Outcome{}, notPorted("power manager handling of a Ready host (power::handle_power); the site enables power_manager_options")
	}

	outcome, err := h.attemptStateTransition(ctx, hostMachineID, snap, hctx)
	if err != nil {
		return Outcome{}, handlerErr(err)
	}

	if wasReady && outcome.Kind == statecontroller.KindTransition {
		var fErr, txErr error
		outcome, fErr, txErr = outcome.InTransaction(ctx, hctx.Services.DB, func(tx *sql.Tx) error {
			return clearScoutTimeoutAlert(ctx, tx, hostMachineID)
		})
		if txErr != nil {
			return Outcome{}, handlerErr(txErr)
		}
		if fErr != nil {
			rollback(&outcome)
			return Outcome{}, handlerErr(fErr)
		}
	}

	// handler.rs:4191: keep the DPF exploration suppression in step with
	// the state.
	nextState := snap.ManagedState
	if outcome.Kind == statecontroller.KindTransition {
		nextState = outcome.NextState
	}
	if suppress := machinemodel.SuppressesExplorationForDpf(nextState); wasDpfProvisioning != suppress {
		outcome, err = h.dpfUpdateExplorationSuppression(ctx, outcome, snap, suppress, hctx)
		if err != nil {
			rollback(&outcome)
			return Outcome{}, handlerErr(err)
		}
	}
	return outcome, nil
}

// rollback ends a transaction an outcome carries when the handler fails
// after opening it. (Core drops the transaction, which rolls it back.)
func rollback(o *Outcome) {
	if tx := o.TakeTransaction(); tx != nil {
		_ = tx.Rollback()
	}
}

// recordHealthHistory is record_health_history (handler.rs:676).
func (h *Handler) recordHealthHistory(hostID machinemodel.HostMachineID, snap *Snapshot, hctx *HandlerContext) {
	if snap.AggregateHealth == nil {
		return
	}
	report := snap.AggregateHealth.Clone()
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		return persistMachineHealthHistory(ctx, tx, hostID, report)
	})
}

// dbErr wraps a database error as StateHandlerError::DBError.
func dbErr(err error) error {
	if err == nil {
		return nil
	}
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.DBError(err)
}

// beginTxn is `db_pool.txn_begin().map_err(StateHandlerError::from_transaction)`.
func beginTxn(ctx context.Context, hctx *HandlerContext) (*sql.Tx, error) {
	tx, err := hctx.Services.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, statecontroller.TransactionError(err)
	}
	return tx, nil
}

// attemptStateTransition is attempt_state_transition (handler.rs:922).
func (h *Handler) attemptStateTransition(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	mhState := snap.ManagedState
	dpuUpThreshold := h.site.MachineStateController.DpuUpThreshold

	// If it's been more than dpu_up_threshold since a DPU reported status,
	// consider it unhealthy.
	for _, dpu := range snap.DpuSnapshots {
		dpuHealth, ok := dpu.DpuAgentHealthReport()
		if !ok {
			continue
		}
		if len(dpuHealth.Alerts) != 0 {
			continue
		}
		observation := dpu.Row.NetworkStatusObservation
		if observation == nil {
			continue
		}
		if time.Since(observation.ObservedAt) > dpuUpThreshold {
			message := fmt.Sprintf("Last seen over %s ago", chronoDurationString(dpuUpThreshold))
			dpuID, err := dpu.ID.AsDpu()
			if err != nil {
				return Outcome{}, statecontroller.GenericError(err)
			}
			report := dpuAgentHeartbeatTimeoutReport(message)
			tx, err := beginTxn(ctx, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if err := machinedb.UpdateDpuAgentHealthReport(ctx, tx, dpuID, report); err != nil {
				_ = tx.Rollback()
				return Outcome{}, dbErr(err)
			}
			// The next iteration will run with the now unhealthy network.
			return statecontroller.DoNothing[State]().WithTxn(tx), nil
		}
	}

	// handler.rs:977: active NIC firmware recovery owns the pass unless it
	// has failed and a reset is requested.
	if nic, ok := mhState.(machinemodel.ManagedHostStateNicFirmwareUpdating); ok {
		_, failed := nic.Operation.Phase.(machinemodel.NicFirmwarePhaseFailed)
		if !(failed && managedHostResetNeeded(snap)) {
			return Outcome{}, notPorted("state NicFirmwareUpdating (nic_firmware::handle)")
		}
	}

	if rotating, ok := mhState.(machinemodel.ManagedHostStateRotatingBmc); ok {
		if rotating.DpfRotation != nil {
			return Outcome{}, notPorted("state RotatingBmc with a DPF rotation (dpf_bmc_rotation::handle)")
		}
		if snap.HostSnapshot.Row.Dpf.UsedForIngestion && !h.site.DpfEnabled {
			return statecontroller.Wait[State]("waiting for DPF to be enabled before rotating BMC credentials"), nil
		}
	}

	// handler.rs:1013: instance_reboot::cancel_unsent_request. It acts only
	// on a pending hardware dispatch request; the instance reboot queue is
	// not ported.
	pending, err := instanceRebootPendingRequest(snap)
	if err != nil {
		return Outcome{}, statecontroller.GenericError(err)
	}
	if pending {
		return Outcome{}, notPorted("a pending hardware dispatch request (instance_reboot::pending_request); the instance reboot queue is not ported")
	}

	// handler.rs:1022: an active BootConfiguring state can defer restart
	// verification. BootConfiguring is not ported, so the host stops before
	// any of the shared checks can act on it.
	if _, ok := mhState.(machinemodel.ManagedHostStateBootConfiguring); ok {
		return Outcome{}, notPorted("state BootConfiguring (handle_ready_boot_config)")
	}

	if outcome, err := h.handleRestartVerification(ctx, snap, hctx); err != nil {
		return Outcome{}, err
	} else if outcome != nil {
		return *outcome, nil
	}

	// A reset preempts the reprovision hinge below and the failure parking
	// after it.
	if managedHostResetNeeded(snap) {
		// Stamping `started_at` closes the reset to `clear` and stops the
		// hinge re-firing.
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		applied, err := machinedb.UpdateManagedHostResetStartTime(ctx, tx, snap.HostSnapshot.ID)
		if err == nil {
			err = statecontroller.CheckApplied(applied)
		}
		if err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition[State](machinemodel.ManagedHostStateReset{
			ResetState: machinemodel.ResetStateDeletingInstance,
		}).WithTxn(tx), nil
	}

	if dpuReprovisioningNeeded(snap.DpuSnapshots) {
		// Reprovision is started and user requested for restart of
		// reprovision.
		if canRestartReprovision(snap.DpuSnapshots, snap.HostSnapshot.State.Version) {
			return Outcome{}, notPorted("restart of a started DPU reprovision (start_dpu_reprovision)")
		}
	}

	// Don't update failed state failure cause everytime. Record first
	// failure cause only, otherwise first failure cause will be overwritten.
	// Reset and force deletion already own teardown.
	switch mhState.(type) {
	case machinemodel.ManagedHostStateFailed, machinemodel.ManagedHostStateReset, machinemodel.ManagedHostStateForceDeletion:
	default:
		if machineID, details, failed := getFailedState(snap); failed {
			var next State
			if _, assigned := mhState.(machinemodel.ManagedHostStateAssigned); assigned {
				next = machinemodel.ManagedHostStateAssigned{
					InstanceState: machinemodel.InstanceStateFailed{Details: details, MachineID: machineID},
				}
			} else {
				next = machinemodel.ManagedHostStateFailed{Details: details, MachineID: machineID, RetryCount: 0}
			}
			return statecontroller.Transition[State](next), nil
		}
	}

	switch state := mhState.(type) {
	case machinemodel.ManagedHostStateNicFirmwareUpdating:
		return Outcome{}, notPorted("state NicFirmwareUpdating (nic_firmware::handle)")

	case machinemodel.ManagedHostStateConfigureAstra:
		return h.handleConfigureAstra(ctx, snap, state, hctx)

	case machinemodel.ManagedHostStateDpuDiscoveringState:
		if len(snap.HostSnapshot.AssociatedDpuMachineIDs()) == 0 {
			// GB200/300 dpu info not populated in expected machines and dpu
			// not cabled up will go through here.
			return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
				MachineState: machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0},
			}), nil
		}
		outcome := statecontroller.DoNothing[State]()
		for _, dpu := range snap.DpuSnapshots {
			var err error
			outcome, err = h.handleDpuDiscoveringState(ctx, snap, dpu, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if outcome.Kind == statecontroller.KindTransition {
				return outcome, nil
			}
		}
		return outcome, nil

	case machinemodel.ManagedHostStateDPUInit:
		return h.handleDpuInit(ctx, snap, state, hctx)

	case machinemodel.ManagedHostStateReset:
		return Outcome{}, notPorted("state Reset (reset::handle_reset)")

	case machinemodel.ManagedHostStateHostInit:
		return h.handleHostInit(ctx, hostMachineID, snap, state, hctx)

	case machinemodel.ManagedHostStateReady:
		return h.handleReady(ctx, hostMachineID, snap, hctx)

	case machinemodel.ManagedHostStateDecommissioning:
		return Outcome{}, notPorted("state Decommissioning (decommissioning::handle)")
	case machinemodel.ManagedHostStateRotatingBmc:
		return Outcome{}, notPorted("state RotatingBmc (rotation)")
	case machinemodel.ManagedHostStateRotatingHostUefi:
		return Outcome{}, notPorted("state RotatingHostUefi (host_uefi_rotation)")
	case machinemodel.ManagedHostStateRotatingDpuUefi:
		return Outcome{}, notPorted("state RotatingDpuUefi (dpu_uefi_rotation)")
	case machinemodel.ManagedHostStateRotatingNicLockdown:
		return Outcome{}, notPorted("state RotatingNicLockdown (nic_lockdown_rotation)")
	case machinemodel.ManagedHostStateAssigned:
		return Outcome{}, notPorted("state Assigned (InstanceStateHandler)")

	case machinemodel.ManagedHostStateWaitingForCleanup:
		return h.handleWaitingForCleanup(ctx, hostMachineID, snap, state, hctx)

	case machinemodel.ManagedHostStateCreated:
		// Created is the insert-default state, and its exits are external
		// to this handler: machine-creation flows promote the row in the
		// same transaction that creates it, and a predicted host is
		// promoted when scout's discovery callout reports the real host.
		return statecontroller.Wait[State]("Waiting for the machine creation flow or the scout discovery callout"), nil

	case machinemodel.ManagedHostStateForceDeletion:
		// Just ignore. Delete is done directly in
		// api.rs::admin_force_delete_machine.
		return statecontroller.Deleted[State](), nil

	case machinemodel.ManagedHostStateFailed:
		return h.handleFailed(ctx, hostMachineID, snap, state, hctx)

	case machinemodel.ManagedHostStateDPUReprovision:
		return Outcome{}, notPorted("state DPUReprovision (handle_dpu_reprovision)")
	case machinemodel.ManagedHostStateHostReprovision:
		return Outcome{}, notPorted("state HostReprovision (handle_host_reprovision)")
	case machinemodel.ManagedHostStateMaintenance:
		return Outcome{}, notPorted("state Maintenance (maintenance::handle)")
	case machinemodel.ManagedHostStateMeasuring:
		return Outcome{}, notPorted("state Measuring (handle_measuring_state)")
	case machinemodel.ManagedHostStatePostAssignedMeasuring:
		return Outcome{}, notPorted("state PostAssignedMeasuring")
	case machinemodel.ManagedHostStatePreAssignedMeasuring:
		return Outcome{}, notPorted("state PreAssignedMeasuring")
	case machinemodel.ManagedHostStateStartAssignmentCycle:
		return Outcome{}, notPorted("state StartAssignmentCycle")

	case machinemodel.ManagedHostStateBomValidating:
		return h.handleBomValidating(ctx, hostMachineID, snap, state, hctx)

	case machinemodel.ManagedHostStateValidation:
		return h.handleValidation(ctx, hostMachineID, snap, state, hctx)
	}
	return Outcome{}, notPorted(fmt.Sprintf("state %T", mhState))
}

// handleDpuInit is `impl StateHandler for DpuMachineStateHandler`
// (handler.rs:6665).
func (h *Handler) handleDpuInit(ctx context.Context, snap *Snapshot, state machinemodel.ManagedHostStateDPUInit, hctx *HandlerContext) (Outcome, error) {
	if len(snap.HostSnapshot.AssociatedDpuMachineIDs()) == 0 {
		return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
			MachineState: machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0},
		}), nil
	}
	if len(state.DpuStates.States) > 0 {
		all := true
		for _, s := range state.DpuStates.States {
			if _, ok := s.(machinemodel.DpuInitStateWaitingForPlatformPowerOff); !ok {
				all = false
				break
			}
		}
		if all {
			return h.handleWaitingForPlatformPowerOff(ctx, snap, hctx)
		}
	}
	outcome := statecontroller.DoNothing[State]()
	for _, dpu := range snap.DpuSnapshots {
		var err error
		outcome, err = h.handleDpuInitState(ctx, snap, dpu, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if outcome.Kind == statecontroller.KindTransition {
			return outcome, nil
		}
	}
	return outcome, nil
}
