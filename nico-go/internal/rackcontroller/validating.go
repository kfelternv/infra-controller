package rackcontroller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// MachineRvLabels (crates/api-model/src/rack.rs): the machine metadata
// labels the rack validation service writes.
const (
	rvLabelPartitionID = "rv.part-id"
	rvLabelRunID       = "rv.run-id"
	rvLabelState       = "rv.st"
	rvLabelFailDesc    = "rv.fail-desc"
)

// stripRvLabels is strip_rv_labels (validating.rs:41): remove all `rv.*`
// labels in place and say whether any was removed.
func stripRvLabels(metadata *machinemodel.Metadata) bool {
	before := len(metadata.Labels)
	for key := range metadata.Labels {
		if strings.HasPrefix(key, "rv.") {
			delete(metadata.Labels, key)
		}
	}
	return len(metadata.Labels) != before
}

// rackPartitionSummary is RackPartitionSummary (validating.rs:52).
type rackPartitionSummary struct {
	totalPartitions int
	pending         int
	inProgress      int
	validated       int
	failed          int
}

// machineRvState is MachineRvState (validating.rs:67).
type machineRvState struct {
	// kind is "idle", "inp", "pass" or "fail".
	kind string
	// failDesc is the description of a "fail".
	failDesc string
}

// machineRvStateFromLabels is `TryFrom<Metadata> for MachineRvState`
// (validating.rs:74).
func machineRvStateFromLabels(labels map[string]string) (machineRvState, error) {
	st, ok := labels[rvLabelState]
	if !ok {
		return machineRvState{}, statecontroller.InvalidState(fmt.Sprintf("missing required label '%s'", rvLabelState))
	}
	switch st {
	case "idle", "inp", "pass":
		return machineRvState{kind: st}, nil
	case "fail":
		return machineRvState{kind: st, failDesc: labels[rvLabelFailDesc]}, nil
	}
	return machineRvState{}, statecontroller.InvalidState(fmt.Sprintf("unknown '%s' value: '%s'", rvLabelState, st))
}

// rvPartitions is RvPartitions (validating.rs:112): partition id to the
// validation states of its nodes.
type rvPartitions map[string][]machineRvState

// rvPartitionsFromLabels is RvPartitions::from_meta_iter (validating.rs:128).
// Machines without `rv.part-id` are not validation participants; machines
// whose `rv.run-id` is missing or is not runID carry labels of another run.
// Both are skipped.
func rvPartitionsFromLabels(machineLabels []map[string]string, runID string) (rvPartitions, error) {
	inner := rvPartitions{}
	for _, labels := range machineLabels {
		partID, ok := labels[rvLabelPartitionID]
		if !ok {
			continue
		}
		fetched, ok := labels[rvLabelRunID]
		if !ok {
			continue
		}
		if runID != fetched {
			continue
		}
		rvState, err := machineRvStateFromLabels(labels)
		if err != nil {
			return nil, err
		}
		inner[partID] = append(inner[partID], rvState)
	}
	return inner, nil
}

// summarize is RvPartitions::summarize (validating.rs:164). A partition is
// validated if all nodes passed, else failed if any node failed, else in
// progress if any node is in progress, else pending.
func (p rvPartitions) summarize() rackPartitionSummary {
	summary := rackPartitionSummary{totalPartitions: len(p)}
	for _, states := range p {
		allPass, anyFail, anyInp := true, false, false
		for _, s := range states {
			allPass = allPass && s.kind == "pass"
			anyFail = anyFail || s.kind == "fail"
			anyInp = anyInp || s.kind == "inp"
		}
		switch {
		case allPass:
			summary.validated++
		case anyFail:
			summary.failed++
		case anyInp:
			summary.inProgress++
		default:
			summary.pending++
		}
	}
	return summary
}

// loadPartitionSummary is load_partition_summary (validating.rs:194).
func loadPartitionSummary(ctx context.Context, rackID ID, rack *Rack, runID string, hctx *HandlerContext) (rackPartitionSummary, error) {
	machines, err := getMachinesFromRack(ctx, hctx.Services.DB, rack)
	if err != nil {
		return rackPartitionSummary{}, err
	}
	slog.Debug("Rack has machines", "rack_id", rackID, "machine_count", len(machines))
	labels := make([]map[string]string, len(machines))
	for i, machine := range machines {
		labels[i] = machine.Metadata.Labels
	}
	partitions, err := rvPartitionsFromLabels(labels, runID)
	if err != nil {
		return rackPartitionSummary{}, err
	}
	return partitions.summarize(), nil
}

// findRvRunID is find_rv_run_id (validating.rs:216): the `rv.run-id` of the
// first machine of the rack that has one.
func findRvRunID(ctx context.Context, rackID ID, rack *Rack, hctx *HandlerContext) (*string, error) {
	machines, err := getMachinesFromRack(ctx, hctx.Services.DB, rack)
	if err != nil {
		return nil, err
	}
	var found *string
	for _, machine := range machines {
		if runID, ok := machine.Metadata.Labels[rvLabelRunID]; ok {
			found = &runID
			break
		}
	}
	slog.Debug("Rack rv.run-id scan", "rack_id", rackID, "found_run_id", found)
	return found, nil
}

// computeValidationTransition is compute_validation_transition
// (validating.rs:245): the next validation sub-state for the current one and
// the partition summary, nil when there is no transition.
func computeValidationTransition(current ValidationState, summary rackPartitionSummary) *ValidationState {
	next := func(kind ValidationKind) *ValidationState {
		if kind == ValidationPending {
			return &ValidationState{Kind: ValidationPending}
		}
		return &ValidationState{Kind: kind, RunID: current.RunID}
	}
	switch current.Kind {
	case ValidationInProgress:
		// Check for failures first (higher priority)
		if summary.failed > 0 {
			return next(ValidationFailedPartial)
		} else if summary.validated > 0 {
			return next(ValidationPartial)
		}
		return nil
	case ValidationPartial:
		if summary.validated == summary.totalPartitions {
			return next(ValidationValidated)
		} else if summary.failed > 0 {
			return next(ValidationFailedPartial)
		}
		return nil
	case ValidationFailedPartial:
		if summary.totalPartitions == 0 {
			// No partitions currently observed: reset to Pending.
			return next(ValidationPending)
		} else if summary.failed == summary.totalPartitions {
			return next(ValidationFailed)
		} else if summary.failed == 0 {
			// All failures resolved.
			if summary.validated > 0 {
				return next(ValidationPartial)
			} else if summary.inProgress > 0 {
				return next(ValidationInProgress)
			}
			return next(ValidationPending)
		}
		return nil
	case ValidationFailed:
		// Can recover if at least one partition is no longer failed.
		if summary.failed != summary.totalPartitions {
			return next(ValidationFailedPartial)
		}
		return nil
	}
	// Validated is promoted to Ready by the handler; Pending has no summary.
	return nil
}

// handleValidating is handle_validating (validating.rs:328).
func handleValidating(ctx context.Context, id ID, state *Rack, validatingState ValidationState, hctx *HandlerContext) (Outcome, error) {
	if !hctx.Services.Site.RackValidationConfig.Enabled {
		slog.Info("Rack validation disabled, skipping to Ready", "rack_id", id)
		return statecontroller.Transition[State](StateReady{}), nil
	}

	if validatingState.Kind == ValidationPending {
		// Stay in Pending until RVS sets rv.run-id on at least one rack machine.
		found, err := findRvRunID(ctx, id, state, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if found != nil {
			slog.Info("Rack validation run started, entering InProgress", "rack_id", id, "found_run_id", *found)
			return statecontroller.Transition[State](StateValidating{ValidatingState: ValidationState{Kind: ValidationInProgress, RunID: *found}}), nil
		}
		slog.Debug("Rack in Validating(Pending), waiting for RVS to set rv.run-id", "rack_id", id)
		return statecontroller.DoNothing[State](), nil
	}

	runID, ok := validatingState.runID()
	if !ok {
		return Outcome{}, statecontroller.GenericError(errors.New("validating substates must carry the active run_id"))
	}

	summary, err := loadPartitionSummary(ctx, id, state, runID, hctx)
	if err != nil {
		return Outcome{}, err
	}

	slog.Debug("Rack partition validation summary",
		"rack_id", id,
		"total_partition_count", summary.totalPartitions,
		"pending_partition_count", summary.pending,
		"in_progress_partition_count", summary.inProgress,
		"validated_partition_count", summary.validated,
		"failed_partition_count", summary.failed)

	if next := computeValidationTransition(validatingState, summary); next != nil {
		slog.Info("Rack validation state transition",
			"rack_id", id, "previous_state", validatingState.String(), "next_state", next.String())
		return statecontroller.Transition[State](StateValidating{ValidatingState: *next}), nil
	} else if validatingState.Kind == ValidationValidated {
		slog.Info("Rack fully validated, transitioning to Ready", "rack_id", id)
		return statecontroller.Transition[State](StateReady{}), nil
	} else if validatingState.Kind == ValidationFailed {
		slog.Warn("Rack is in Validating(Failed) state, requires intervention", "rack_id", id)
		return statecontroller.DoNothing[State](), nil
	}
	return statecontroller.DoNothing[State](), nil
}
