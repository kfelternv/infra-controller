package rackcontroller

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Handler is RackStateHandler (handler.rs:47).
type Handler struct{}

var _ statecontroller.StateHandler[ID, Rack, State, Services, ObjectMetrics] = (*Handler)(nil)

// resolveProfile is resolve_profile (lib.rs:72): the rack's profile from the
// site config, nil with a log line when the rack has no rack_profile_id or
// the profile is unknown.
func resolveProfile(id ID, rackProfileID *string, hctx *HandlerContext) *RackProfile {
	if rackProfileID == nil {
		slog.Info("Rack has no rack_profile_id configured", "rack_id", id)
		return nil
	}
	profile, ok := hctx.Services.Site.RackProfiles[*rackProfileID]
	if !ok {
		slog.Warn("Rack has unknown rack_profile_id", "rack_id", id, "rack_profile_id", *rackProfileID)
		return nil
	}
	return &profile
}

// resolveCapabilities is resolve_capabilities (lib.rs:110).
func resolveCapabilities(id ID, rackProfileID *string, hctx *HandlerContext) *RackCapabilitiesSet {
	profile := resolveProfile(id, rackProfileID, hctx)
	if profile == nil {
		return nil
	}
	return &profile.RackCapabilities
}

// getMachinesFromRack is get_machines_from_rack (lib.rs:49): the machines
// whose rack_id is the rack's.
func getMachinesFromRack(ctx context.Context, q Querier, rack *Rack) ([]*machinemodel.Machine, error) {
	rackID := rack.ID.String()
	ids, err := machinedb.FindMachineIDs(ctx, q, machinedb.MachineSearchConfig{RackID: &rackID})
	if err != nil {
		return nil, dbErr(err)
	}
	machines, err := machinedb.Find(ctx, q, machinedb.FilterList(ids), machinedb.MachineSearchConfig{})
	if err != nil {
		return nil, dbErr(err)
	}
	return machines, nil
}

// alertsEqual is `Vec<HealthProbeAlert> == Vec<HealthProbeAlert>` (derived
// PartialEq).
func alertsEqual(a, b []machinemodel.HealthProbeAlert) bool {
	if len(a) != len(b) {
		return false
	}
	strPtrEq := func(x, y *string) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	for i := range a {
		x, y := a[i], b[i]
		if x.ID != y.ID || !strPtrEq(x.Target, y.Target) || x.Message != y.Message || !strPtrEq(x.TenantMessage, y.TenantMessage) {
			return false
		}
		if (x.InAlertSince == nil) != (y.InAlertSince == nil) || (x.InAlertSince != nil && !x.InAlertSince.Equal(*y.InAlertSince)) {
			return false
		}
		if len(x.Classifications) != len(y.Classifications) {
			return false
		}
		for j := range x.Classifications {
			if x.Classifications[j] != y.Classifications[j] {
				return false
			}
		}
	}
	return true
}

// reconcileHealthReport is RackStateHandler::reconcile_health_report
// (handler.rs:80): make the rack's stored report of source match desired,
// keeping in_alert_since of alerts that are still raised. The write is
// queued; the in-memory rack is changed right away.
func (h *Handler) reconcileHealthReport(state *Rack, source string, desired *machinemodel.HealthReport, pending *statecontroller.DBWriteBatch) {
	var previous *machinemodel.HealthReport
	if p, ok := state.HealthReports.Merges[source]; ok {
		previous = &p
	}
	if desired != nil {
		desired.UpdateInAlertSince(previous, time.Now())
	}
	rackID := state.ID
	switch {
	case previous != nil && desired == nil:
		delete(state.HealthReports.Merges, source)
		// write_ops.rs: RemoveRackComponentHealth
		pending.Push(func(ctx context.Context, tx *sql.Tx) error {
			return removeHealthReport(ctx, tx, rackID, source)
		})
	case previous != nil && desired != nil && alertsEqual(previous.Alerts, desired.Alerts):
	case desired != nil:
		report := desired.Clone()
		state.HealthReports.Merges[source] = desired.Clone()
		// write_ops.rs: PersistRackComponentHealth
		pending.Push(func(ctx context.Context, tx *sql.Tx) error {
			return insertHealthReport(ctx, tx, rackID, report)
		})
	}
}

// reconcileComponentHealth is RackStateHandler::reconcile_component_health
// (handler.rs:61).
func (h *Handler) reconcileComponentHealth(state *Rack, capabilities *RackCapabilitiesSet, counts rackComponentCounts, pending *statecontroller.DBWriteBatch) {
	// An unresolved profile is not evidence that missing components recovered.
	if capabilities == nil {
		return
	}
	h.reconcileHealthReport(state, componentInventoryHealthSource, counts.missingComponentReport(capabilities), pending)
}

// recordHealth is RackStateHandler::record_health (handler.rs:51).
// record_metrics (handler.rs:116) is not ported: the rack health metrics and
// the per-object metrics registry are not carried over.
func (h *Handler) recordHealth(state *Rack, hctx *HandlerContext) {
	aggregate := deriveRackAggregateHealth(state.HealthReports)
	// record_health_history (handler.rs:137), write_ops.rs:
	// PersistRackHealthHistory.
	rackID := state.ID
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		return machinedb.PersistHealthHistory(ctx, tx, machinedb.HealthHistoryTableRack, rackID.String(), aggregate, time.Now())
	})
}

// attemptStateTransition is RackStateHandler::attempt_state_transition
// (handler.rs:149).
func (h *Handler) attemptStateTransition(ctx context.Context, id ID, state *Rack, controllerState State, capabilities *RackCapabilitiesSet, counts rackComponentCounts, hctx *HandlerContext) (Outcome, error) {
	rackProfileID := state.RackProfileID
	config := state.Config.clone()

	switch s := controllerState.(type) {
	case StateCreated:
		return handleCreated(id, capabilities, counts)
	case StateDiscovering:
		return handleDiscovering(ctx, id, state, rackProfileID, hctx)
	case StateMaintenance:
		return handleMaintenance(ctx, id, state, rackProfileID, s.MaintenanceState, hctx)
	case StateValidating:
		return handleValidating(ctx, id, state, s.ValidatingState, hctx)
	case StateReady:
		return handleReady(ctx, id, state, &config, hctx)
	case StateError:
		return handleError(ctx, id, state, &config, s.Cause, s.RecoveryPolicy, hctx)
	case StateDeleting:
		return handleDeleting()
	}
	return Outcome{}, statecontroller.InvalidState("unknown rack state " + controllerState.String())
}

// HandleObjectState is `impl StateHandler for RackStateHandler`
// (handler.rs:191).
func (h *Handler) HandleObjectState(ctx context.Context, id ID, state *Rack, controllerState State, hctx *HandlerContext) (Outcome, error) {
	slog.Info("Rack is in state", "rack_id", id, "rack_state", controllerState.String())

	if state.Deleted != nil {
		h.recordHealth(state, hctx)
		if _, deleting := controllerState.(StateDeleting); deleting {
			return handleDeleting()
		}
		slog.Info("Rack is marked as deleted, transitioning to Deleting", "rack_id", id, "rack_state", controllerState.String())
		return statecontroller.Transition[State](StateDeleting{}), nil
	}

	capabilities := resolveCapabilities(id, state.RackProfileID, hctx)
	counts, err := loadRackComponentCounts(ctx, hctx.Services.DB, id)
	if err != nil {
		return Outcome{}, handlerErr(err)
	}
	firmwareHealth, err := loadFirmwareHealthReport(ctx, hctx.Services.DB, state)
	if err != nil {
		return Outcome{}, handlerErr(err)
	}
	h.reconcileHealthReport(state, firmwareHealthSource, firmwareHealth, hctx.PendingDBWrites)
	h.reconcileComponentHealth(state, capabilities, counts, hctx.PendingDBWrites)
	h.recordHealth(state, hctx)

	outcome, err := h.attemptStateTransition(ctx, id, state, controllerState, capabilities, counts, hctx)
	if err != nil {
		return Outcome{}, handlerErr(err)
	}
	return outcome, nil
}
