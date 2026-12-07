package machinecontroller

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// bomValidating wraps a BomValidating substate in the managed host state.
func bomValidating(sub machinemodel.BomValidating) State {
	return machinemodel.ManagedHostStateBomValidating{BomValidatingState: sub}
}

// bomGetValidationContext is get_bom_validation_context (sku.rs:36).
func bomGetValidationContext(state State) machinemodel.BomValidatingContext {
	if bom, ok := state.(machinemodel.ManagedHostStateBomValidating); ok {
		switch s := bom.BomValidatingState.(type) {
		case machinemodel.BomValidatingMatchingSku:
			return s.Context
		case machinemodel.BomValidatingUpdatingInventory:
			return s.Context
		case machinemodel.BomValidatingVerifyingSku:
			return s.Context
		case machinemodel.BomValidatingSkuVerificationFailed:
			return s.Context
		case machinemodel.BomValidatingWaitingForSkuAssignment:
			return s.Context
		case machinemodel.BomValidatingSkuMissing:
			return s.Context
		}
	}
	return machinemodel.BomValidatingContext{}
}

// bomFail rolls the handler's transaction back and returns err as a
// database error (Core drops the transaction when `?` returns).
func bomFail(tx *sql.Tx, err error) (Outcome, error) {
	_ = tx.Rollback()
	return Outcome{}, dbErr(err)
}

// bomClearSkuValidationReport is clear_sku_validation_report (sku.rs:57).
func bomClearSkuValidationReport(ctx context.Context, tx *sql.Tx, snap *Snapshot) error {
	report := machinemodel.EmptyHealthReport(machinemodel.HealthReportSkuValidationSource, time.Now())
	return machinedb.UpdateSkuValidationHealthReport(ctx, tx, snap.HostSnapshot.ID, report)
}

// bomSkuStatus is `mh_snapshot.host_snapshot.status.hw_sku`.
func bomSkuStatus(snap *Snapshot) (*machinemodel.SkuStatus, error) {
	status, err := snap.HostSnapshot.SkuStatus()
	if err != nil {
		return nil, statecontroller.GenericError(fmt.Errorf("hw_sku_status of %s: %w", snap.HostSnapshot.ID, err))
	}
	return status, nil
}

// bomMatchSkuForMachine is match_sku_for_machine (sku.rs:71).
func (h *Handler) bomMatchSkuForMachine(ctx context.Context, tx *sql.Tx, snap *Snapshot) (*machinemodel.Sku, error) {
	return bomMatchSku(ctx, tx, snap, h.site.Validation.BomValidation.FindMatchInterval)
}

// bomMatchSku is match_sku_for_machine with `bom_validation.find_match_interval`
// passed in: the BomValidating and Ready arms each hold a copy of it.
func bomMatchSku(ctx context.Context, tx *sql.Tx, snap *Snapshot, interval time.Duration) (*machinemodel.Sku, error) {
	status, err := bomSkuStatus(snap)
	if err != nil {
		return nil, err
	}
	if status == nil || status.LastMatchAttempt == nil || status.LastMatchAttempt.Before(time.Now().Add(-interval)) {
		machineSku, err := machinedb.SkuGenerateFromMachine(ctx, tx, snap.HostSnapshot.ID)
		if err != nil {
			return nil, err
		}
		matching, err := machinedb.SkuFindMatching(ctx, tx, machineSku)
		if err != nil {
			return nil, err
		}
		if matching == nil {
			// only update the last attempt if there is no match
			if err := machinedb.UpdateSkuStatusLastMatchAttempt(ctx, tx, snap.HostSnapshot.ID); err != nil {
				return nil, err
			}
		}
		return matching, nil
	}
	return nil, nil
}

// bomGenerateMissingSkuForMachine is generate_missing_sku_for_machine
// (sku.rs:96).
func (h *Handler) bomGenerateMissingSkuForMachine(ctx context.Context, tx *sql.Tx, snap *Snapshot) bool {
	cfg := h.site.Validation.BomValidation
	if !cfg.AutoGenerateMissingSku {
		return false
	}
	skuID := snap.HostSnapshot.Row.HwSku
	if skuID == nil {
		return false
	}
	// its unlikely we got here without a bmc mac
	bmcMac := snap.HostSnapshot.Row.BmcInfo.Mac
	if bmcMac == nil {
		return false
	}
	// if there's no expected machine, no SKU in it, or the SKU doesn't match
	// what's assigned to the machine, don't generate a SKU
	expectedSkuID, found, err := machinedb.ExpectedMachineSkuIDByBmcMac(ctx, tx, *bmcMac)
	if err != nil || !found || expectedSkuID == nil || *expectedSkuID != *skuID {
		return false
	}
	status, err := snap.HostSnapshot.SkuStatus()
	if err != nil {
		// Core cannot hold an undecodable status in its snapshot.
		return false
	}
	if status != nil && status.LastGenerateAttempt != nil &&
		status.LastGenerateAttempt.After(time.Now().Add(-cfg.AutoGenerateMissingSkuInterval)) {
		// Last generation attempt is too recent
		return false
	}
	if err := machinedb.UpdateSkuStatusLastGenerateAttempt(ctx, tx, snap.HostSnapshot.ID); err != nil {
		// Failed to get SKU status for machine
		return true
	}
	generated, err := machinedb.SkuGenerateFromMachine(ctx, tx, snap.HostSnapshot.ID)
	if err != nil {
		// Failed to generate SKU for machine
		return false
	}
	generated.ID = *skuID
	// Create checks for the existance of a duplicate SKU with a different
	// name under a lock. A failure is logged by Core and ignored.
	_ = machinedb.SkuCreate(ctx, tx, generated)
	return true
}

// bomIsSkuVerificationRequested is is_sku_verification_requested (sku.rs:204).
func bomIsSkuVerificationRequested(snap *Snapshot) (bool, error) {
	status, err := bomSkuStatus(snap)
	if err != nil {
		return false, err
	}
	return status != nil && status.VerifyRequestTime != nil &&
		status.VerifyRequestTime.After(snap.HostSnapshot.State.Version.Timestamp()), nil
}

// bomAdvanceToSkuMissing is advance_to_sku_missing (sku.rs:317).
func bomAdvanceToSkuMissing(ctx context.Context, tx *sql.Tx, snap *Snapshot) (Outcome, error) {
	bomContext := bomGetValidationContext(snap.HostSnapshot.State.Value)
	skuID := ""
	if snap.HostSnapshot.Row.HwSku != nil {
		skuID = *snap.HostSnapshot.Row.HwSku
	}
	report := machinemodel.SkuMissingHealthReport(skuID, time.Now())
	if err := machinedb.UpdateSkuValidationHealthReport(ctx, tx, snap.HostSnapshot.ID, report); err != nil {
		return bomFail(tx, err)
	}
	return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingSkuMissing{Context: bomContext})).WithTxn(tx), nil
}

// bomAdvanceToUpdatingInventory is advance_to_updating_inventory (sku.rs:347).
func bomAdvanceToUpdatingInventory(ctx context.Context, tx *sql.Tx, snap *Snapshot) (Outcome, error) {
	bomContext := bomGetValidationContext(snap.HostSnapshot.State.Value)
	if err := machinedb.SetTopologyUpdateNeeded(ctx, tx, snap.HostSnapshot.ID, true); err != nil {
		return bomFail(tx, err)
	}
	return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingUpdatingInventory{Context: bomContext})).WithTxn(tx), nil
}

// bomAdvanceToWaitingForSkuAssignment is
// advance_to_waiting_for_sku_assignment (sku.rs:365).
func (h *Handler) bomAdvanceToWaitingForSkuAssignment(ctx context.Context, tx *sql.Tx, snap *Snapshot) (Outcome, error) {
	if h.site.Validation.BomValidation.IgnoreUnassignedMachines && snap.HostSnapshot.Row.HwSku == nil {
		// skip_bom_validation_and_advance, "ignore_unassigned_machine_before_waiting"
		return bomAdvanceToMachineValidating(ctx, tx, snap)
	}
	bomContext := bomGetValidationContext(snap.HostSnapshot.State.Value)
	return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingWaitingForSkuAssignment{Context: bomContext})).WithTxn(tx), nil
}

// bomMachineValidationContext maps the state's validation context to the
// database function's.
func bomMachineValidationContext(c machinemodel.MachineValidationContext) (machinedb.MachineValidationContext, error) {
	switch c {
	case machinemodel.MachineValidationContextDiscovery:
		return machinedb.MachineValidationDiscovery, nil
	case machinemodel.MachineValidationContextCleanup:
		return machinedb.MachineValidationCleanup, nil
	case machinemodel.MachineValidationContextOnDemand:
		return machinedb.MachineValidationOnDemand, nil
	}
	return 0, statecontroller.GenericError(fmt.Errorf("unknown machine validation context %q", string(c)))
}

// bomAdvanceToMachineValidating is advance_to_machine_validating
// (sku.rs:395). skip_bom_validation_and_advance (sku.rs:431) only logs
// before calling it.
func bomAdvanceToMachineValidating(ctx context.Context, tx *sql.Tx, snap *Snapshot) (Outcome, error) {
	// transitioning to machine validating with a None context is a bug.
	bomContext := bomGetValidationContext(snap.HostSnapshot.State.Value)
	if bomContext.MachineValidationContext == nil {
		// SKU verification complete; Skipping machine validation
		return statecontroller.Transition[State](machinemodel.ManagedHostStateHostInit{
			MachineState: machinemodel.MachineStateDiscovered{SkipRebootWait: true},
		}).WithTxn(tx), nil
	}
	runContext, err := bomMachineValidationContext(*bomContext.MachineValidationContext)
	if err != nil {
		_ = tx.Rollback()
		return Outcome{}, err
	}
	validation, err := machinedb.MachineValidationCreateNewRun(ctx, tx, snap.HostSnapshot.ID, runContext, machinedb.MachineValidationFilter{})
	if err != nil {
		return bomFail(tx, err)
	}
	return statecontroller.Transition[State](machinemodel.ManagedHostStateValidation{
		ValidationState: machinemodel.ValidationStateMachineValidation{
			MachineValidation: machinemodel.MachineValidatingStateRebootHost{ValidationID: validation.ID},
		},
	}).WithTxn(tx), nil
}

// handleBomValidating is the BomValidating arm (handler.rs:2772):
// handle_bom_validation_state (sku.rs:448).
func (h *Handler) handleBomValidating(ctx context.Context, hostMachineID machinemodel.HostMachineID, snap *Snapshot, state machinemodel.ManagedHostStateBomValidating, hctx *HandlerContext) (Outcome, error) {
	var (
		outcome Outcome
		err     error
		// final is false for the arms Core leaves with an early `return`,
		// which skip the transaction handling at the end.
		final = true
	)
	if !h.site.Validation.BomValidation.Enabled {
		tx, txErr := beginTxn(ctx, hctx)
		if txErr != nil {
			return Outcome{}, txErr
		}
		// skip_bom_validation_and_advance, "BOM validation disabled"
		outcome, err = bomAdvanceToMachineValidating(ctx, tx, snap)
	} else {
		switch s := state.BomValidatingState.(type) {
		case machinemodel.BomValidatingMatchingSku:
			outcome, err = h.bomMatchingSku(ctx, snap, s.Context, hctx)
		case machinemodel.BomValidatingUpdatingInventory:
			outcome, err = h.bomUpdatingInventory(ctx, snap, s.Context, hctx)
		case machinemodel.BomValidatingVerifyingSku:
			outcome, final, err = h.bomVerifyingSku(ctx, snap, s.Context, hctx)
		case machinemodel.BomValidatingSkuVerificationFailed:
			outcome, err = h.bomSkuVerificationFailed(ctx, snap, s.Context, hctx)
		case machinemodel.BomValidatingWaitingForSkuAssignment:
			outcome, err = h.bomWaitingForSkuAssignment(ctx, snap, hctx)
		case machinemodel.BomValidatingSkuMissing:
			outcome, err = h.bomSkuMissing(ctx, snap, hctx)
		default:
			return Outcome{}, statecontroller.InvalidState(fmt.Sprintf("unknown BomValidating state %T", state.BomValidatingState))
		}
	}
	if err != nil {
		return Outcome{}, err
	}
	if !final {
		return outcome, nil
	}

	tx := outcome.TakeTransaction()
	if tx == nil {
		tx, err = beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
	}
	// if leaving BOM validation states, clear any health reports
	if outcome.Kind == statecontroller.KindTransition {
		if _, stays := outcome.NextState.(machinemodel.ManagedHostStateBomValidating); !stays {
			if err := bomClearSkuValidationReport(ctx, tx, snap); err != nil {
				return bomFail(tx, err)
			}
		}
	}
	return outcome.WithTxn(tx), nil
}

// bomMatchingSku is the BomValidating::MatchingSku arm (sku.rs:470).
func (h *Handler) bomMatchingSku(ctx context.Context, snap *Snapshot, bomContext machinemodel.BomValidatingContext, hctx *HandlerContext) (Outcome, error) {
	if snap.HostSnapshot.Row.HwSku != nil {
		return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingVerifyingSku{Context: bomContext})), nil
	}
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	sku, err := h.bomMatchSkuForMachine(ctx, tx, snap)
	if err != nil {
		return bomFail(tx, err)
	}
	if sku == nil {
		return h.bomAdvanceToWaitingForSkuAssignment(ctx, tx, snap)
	}
	if err := machinedb.AssignSku(ctx, tx, snap.HostSnapshot.ID, sku.ID); err != nil {
		return bomFail(tx, err)
	}
	// finding a match uses the same check as verifying the sku, so consider
	// it verified.
	return bomAdvanceToMachineValidating(ctx, tx, snap)
}

// bomUpdatingInventory is the BomValidating::UpdatingInventory arm
// (sku.rs:499).
func (h *Handler) bomUpdatingInventory(ctx context.Context, snap *Snapshot, bomContext machinemodel.BomValidatingContext, hctx *HandlerContext) (Outcome, error) {
	if !discoveredAfterStateTransition(snap.HostSnapshot.State.Version, snap.HostSnapshot.Row.LastDiscoveryTime) {
		status, err := h.triggerRebootIfNeeded(ctx, snap.HostSnapshot, snap, bomContext.RebootRetryCount, hctx)
		if err != nil {
			return statecontroller.Wait[State](fmt.Sprintf("Failed to reboot host: %s", err)), nil
		}
		if !status.IncreaseRetryCount {
			return statecontroller.DoNothing[State](), nil
		}
		var retryCount int64
		if bomContext.RebootRetryCount != nil {
			retryCount = *bomContext.RebootRetryCount
		}
		retryCount++
		return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingUpdatingInventory{
			Context: machinemodel.BomValidatingContext{
				MachineValidationContext: bomContext.MachineValidationContext,
				RebootRetryCount:         &retryCount,
			},
		})), nil
	}
	if snap.HostSnapshot.Row.HwSku == nil {
		return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingMatchingSku{Context: bomContext})), nil
	}
	return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingVerifyingSku{Context: bomContext})), nil
}

// bomVerifyingSku is the BomValidating::VerifyingSku arm (sku.rs:558). final
// is false for the two arms Core leaves with an early return.
func (h *Handler) bomVerifyingSku(ctx context.Context, snap *Snapshot, bomContext machinemodel.BomValidatingContext, hctx *HandlerContext) (outcome Outcome, final bool, err error) {
	if snap.HostSnapshot.Row.HwSku == nil {
		// the sku got removed before it could be verified.  start over
		return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingMatchingSku{Context: bomContext})), false, nil
	}
	skuID := *snap.HostSnapshot.Row.HwSku

	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, true, err
	}
	skus, err := machinedb.SkuFind(ctx, tx, []string{skuID})
	if err != nil {
		outcome, err = bomFail(tx, err)
		return outcome, true, err
	}
	if len(skus) == 0 {
		outcome, err = bomAdvanceToSkuMissing(ctx, tx, snap)
		return outcome, false, err
	}
	expected := skus[len(skus)-1]

	actual, err := machinedb.SkuGenerateFromMachineAtVersion(ctx, tx, snap.HostSnapshot.ID, expected.SchemaVersion)
	if err != nil {
		outcome, err = bomFail(tx, err)
		return outcome, true, err
	}
	diffs := machinemodel.DiffSkus(actual, expected)

	switch {
	case len(diffs) == 0:
		if err := bomClearSkuValidationReport(ctx, tx, snap); err != nil {
			outcome, err = bomFail(tx, err)
			return outcome, true, err
		}
		outcome, err = bomAdvanceToMachineValidating(ctx, tx, snap)
		return outcome, true, err
	case h.site.Validation.BomValidation.AllowAllocationOnValidationFailure:
		// SKU mismatch, but allow_allocation_on_validation_failure is true,
		// proceeding to machine validation
		outcome, err = bomAdvanceToMachineValidating(ctx, tx, snap)
		return outcome, true, err
	}
	report := machinemodel.SkuMismatchHealthReport(diffs, time.Now())
	if err := machinedb.UpdateSkuValidationHealthReport(ctx, tx, snap.HostSnapshot.ID, report); err != nil {
		outcome, err = bomFail(tx, err)
		return outcome, true, err
	}
	return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingSkuVerificationFailed{Context: bomContext})).WithTxn(tx), true, nil
}

// bomSkuVerificationFailed is the BomValidating::SkuVerificationFailed arm
// (sku.rs:629).
func (h *Handler) bomSkuVerificationFailed(ctx context.Context, snap *Snapshot, bomContext machinemodel.BomValidatingContext, hctx *HandlerContext) (Outcome, error) {
	// If SKU was unassigned, transition to waiting for SKU assignment
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if snap.HostSnapshot.Row.HwSku == nil {
		return statecontroller.Transition[State](bomValidating(machinemodel.BomValidatingWaitingForSkuAssignment{Context: bomContext})).WithTxn(tx), nil
	}
	requested, err := bomIsSkuVerificationRequested(snap)
	if err != nil {
		_ = tx.Rollback()
		return Outcome{}, err
	}
	if requested {
		// New verification requested, try again
		return bomAdvanceToUpdatingInventory(ctx, tx, snap)
	}
	if h.site.Validation.BomValidation.AllowAllocationOnValidationFailure {
		// Allow machine to proceed despite verification failure
		return bomAdvanceToMachineValidating(ctx, tx, snap)
	}
	// Stay in failed state, waiting for manual intervention
	return statecontroller.DoNothing[State]().WithTxn(tx), nil
}

// bomWaitingForSkuAssignment is the BomValidating::WaitingForSkuAssignment
// arm (sku.rs:662).
func (h *Handler) bomWaitingForSkuAssignment(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	// Check if SKU was assigned or a matching SKU was found
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	assignedOrMatched := snap.HostSnapshot.Row.HwSku != nil
	if !assignedOrMatched {
		sku, err := h.bomMatchSkuForMachine(ctx, tx, snap)
		if err != nil {
			return bomFail(tx, err)
		}
		assignedOrMatched = sku != nil
	}
	if assignedOrMatched {
		return bomAdvanceToUpdatingInventory(ctx, tx, snap)
	}
	if h.site.Validation.BomValidation.IgnoreUnassignedMachines {
		// Allow machine to proceed without SKU assignment
		// (skip_bom_validation_and_advance,
		// "ignore_unassigned_machine_while_waiting")
		return bomAdvanceToMachineValidating(ctx, tx, snap)
	}
	// Stay in waiting state until SKU is assigned
	return statecontroller.DoNothing[State]().WithTxn(tx), nil
}

// bomSkuMissing is the BomValidating::SkuMissing arm (sku.rs:690).
func (h *Handler) bomSkuMissing(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (Outcome, error) {
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	var outcome Outcome
	if snap.HostSnapshot.Row.HwSku != nil {
		// SKU is still assigned, check if it now exists or can be
		// auto-generated
		skus, err := machinedb.SkuFind(ctx, tx, []string{*snap.HostSnapshot.Row.HwSku})
		if err != nil {
			return bomFail(tx, err)
		}
		switch {
		case len(skus) > 0 || h.bomGenerateMissingSkuForMachine(ctx, tx, snap):
			outcome, err = bomAdvanceToUpdatingInventory(ctx, tx, snap)
		case h.site.Validation.BomValidation.AllowAllocationOnValidationFailure:
			// Allow machine to proceed despite missing SKU
			outcome, err = bomAdvanceToMachineValidating(ctx, tx, snap)
		default:
			outcome = statecontroller.Wait[State]("Assigned SKU does not exist. Create the SKU or assign a different one").WithTxn(tx)
		}
		if err != nil {
			return Outcome{}, err
		}
	} else {
		// SKU was unassigned, transition to waiting for SKU assignment
		outcome, err = h.bomAdvanceToWaitingForSkuAssignment(ctx, tx, snap)
		if err != nil {
			return Outcome{}, err
		}
	}

	// Clear health report for internal transitions within BomValidating.
	// External transitions are handled by the generic cleanup of
	// handleBomValidating.
	if outcome.Kind == statecontroller.KindTransition {
		if _, internal := outcome.NextState.(machinemodel.ManagedHostStateBomValidating); internal {
			if err := bomClearSkuValidationReport(ctx, tx, snap); err != nil {
				outcome.TakeTransaction()
				return bomFail(tx, err)
			}
		}
	}
	return outcome, nil
}
