package switchcontroller

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleReady is ready.rs::handle_ready.
func handleReady(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	if state.IsMarkedAsDeleted() {
		return statecontroller.Transition(State{Kind: StateDeleting}), nil
	}

	if state.DecommissionRequested {
		tx, err := beginTxn(ctx, hctx)
		if err != nil {
			return Outcome{}, err
		}
		if err := clearDecommissionRequested(ctx, tx, id); err != nil {
			_ = tx.Rollback()
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition(State{
			Kind:            StateDecommissioning,
			Decommissioning: DecommissioningState{State: "suppressingsiteexplorer"},
		}).WithTxn(tx), nil
	}

	if req := state.MaintenanceRequested; req != nil {
		slog.Info("Switch maintenance requested; transitioning to Maintenance",
			"operation", req.Operation.Operation, "initiator", req.Initiator)
		return statecontroller.Transition(maintenanceForRequest(*req)), nil
	}

	if req := state.ReprovisioningRequested; req != nil {
		if !strings.HasPrefix(req.Initiator, "rack-") {
			slog.Warn("Unknown initiator for switch reprovisioning request", "initiator", req.Initiator)
			cause := fmt.Sprintf("unknown initiator for switch reprovisioning request: %s", req.Initiator)
			tx, err := beginTxn(ctx, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if err := clearSwitchReprovisioningRequested(ctx, tx, id); err != nil {
				_ = tx.Rollback()
				return Outcome{}, dbErr(err)
			}
			return statecontroller.Transition(errorState(cause)).WithTxn(tx), nil
		}

		reprovisioningState, ok := firstReprovisioningState(req)
		if !ok {
			slog.Warn("Rack reprovision request has no switch-relevant activities; clearing request",
				"switch_id", id.String(), "initiator", req.Initiator)
			tx, err := beginTxn(ctx, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if err := clearSwitchReprovisioningRequested(ctx, tx, id); err != nil {
				_ = tx.Rollback()
				return Outcome{}, dbErr(err)
			}
			return statecontroller.DoNothing[State]().WithTxn(tx), nil
		}

		slog.Info("Rack-level reprovisioning requested — entering ReProvisioning", "reprovisioning_state", reprovisioningState)
		return statecontroller.Transition(State{Kind: StateReProvisioning, ReProvisioning: reprovisioningState}), nil
	}

	needs, err := needsNvosPasswordReconciliation(ctx, id, state, hctx)
	if err != nil {
		return Outcome{}, err
	}
	if needs {
		slog.Info("Switch: NVOS password reconciliation pending; transitioning to Configuring", "switch_id", id.String())
		return statecontroller.Transition(configuringState(ConfiguringRotateOsPassword, JobState{})), nil
	}

	// Lowest precedence: only converge the BMC credential once the switch
	// is otherwise idle in Ready.
	enter, err := shouldEnterBmcRotation(ctx, hctx.Services, state)
	if err != nil {
		return Outcome{}, err
	}
	if enter {
		return statecontroller.Transition(State{Kind: StateRotatingBmc, RetryCount: 0}), nil
	}

	return statecontroller.DoNothing[State](), nil
}

// shouldRun is reprovisioning.rs::should_run.
func shouldRun(activities []string, kind string) bool {
	if len(activities) == 0 {
		return true
	}
	for _, a := range activities {
		if a == kind {
			return true
		}
	}
	return false
}

// firstReprovisioningState is reprovisioning.rs::first_reprovisioning_state.
func firstReprovisioningState(request *ReprovisionRequest) (string, bool) {
	switch {
	case shouldRun(request.Activities, "FirmwareUpgrade"):
		return ReProvisioningWaitingForRackFirmwareUpgrade, true
	case shouldRun(request.Activities, "NvosUpdate"):
		return ReProvisioningWaitingForNVOSUpgrade, true
	case shouldRun(request.Activities, "ConfigureNmxCluster"):
		return ReProvisioningWaitingForNMXCConfigure, true
	}
	return "", false
}

// rotationGates caches, per database pool, whether any BMC lags the
// site-wide target (carbide_credential_rotation::RotationGate, which Core
// shares across a replica's per-object ticks).
var rotationGates = struct {
	sync.Mutex
	m map[*sql.DB]*cachedAggregate
}{m: map[*sql.DB]*cachedAggregate{}}

type cachedAggregate struct {
	checkedAt   time.Time
	workPending bool
}

// rotationPending is RotationGate::rotation_pending
// (crates/credential-rotation/src/lib.rs:786) for the BMC family.
func rotationPending(ctx context.Context, db *sql.DB, ttl time.Duration) (bool, error) {
	rotationGates.Lock()
	cache := rotationGates.m[db]
	if cache != nil && time.Since(cache.checkedAt) < ttl {
		pending := cache.workPending
		rotationGates.Unlock()
		return pending, nil
	}
	rotationGates.Unlock()

	status, err := machinedb.ReadyCredentialRotationStatus(ctx, db, machinedb.CredentialRotationTypeBmc)
	if err != nil {
		return false, err
	}
	workPending := status.TargetVersion > 0 && (status.Pending+status.Quarantined) > 0

	rotationGates.Lock()
	rotationGates.m[db] = &cachedAggregate{checkedAt: time.Now(), workPending: workPending}
	rotationGates.Unlock()
	return workPending, nil
}

// rotationNeeded is RotationGate::rotation_needed (lib.rs:817): the BMC's
// credential is behind the site-wide target and not quarantined.
func rotationNeeded(ctx context.Context, db *sql.DB, ttl time.Duration, deviceMac nettype.MAC) (bool, error) {
	pending, err := rotationPending(ctx, db, ttl)
	if err != nil || !pending {
		return false, err
	}
	status, err := machinedb.ReadyDeviceCredentialRotationStatus(ctx, db, machinedb.CredentialRotationTypeBmc, deviceMac)
	if err != nil {
		return false, err
	}
	return status != nil && !status.Converged && !status.Quarantined, nil
}

// bmcEndpointMac is BmcEndpoint::from_switch (lib.rs:392) reduced to the
// device MAC: a BMC missing its MAC or IP cannot be keyed or reached.
func bmcEndpointMac(state *Switch) (nettype.MAC, bool) {
	info := state.BmcInfo
	if info == nil || info.Mac == nil || info.IP == nil {
		return nettype.MAC{}, false
	}
	mac, err := nettype.ParseMAC(*info.Mac)
	if err != nil {
		return nettype.MAC{}, false
	}
	return mac, true
}

// shouldEnterBmcRotation is rotating_bmc.rs::should_enter_bmc_rotation.
func shouldEnterBmcRotation(ctx context.Context, services *Services, state *Switch) (bool, error) {
	if state.BmcCredentialRotationRequested {
		return true, nil
	}
	if !services.BmcRotationEnabled {
		return false, nil
	}
	mac, ok := bmcEndpointMac(state)
	if !ok {
		return false, nil
	}
	needed, err := rotationNeeded(ctx, services.DB, services.RotationGateTTL, mac)
	if err != nil {
		return false, generic("bmc rotation gate query: %s", err)
	}
	return needed, nil
}
