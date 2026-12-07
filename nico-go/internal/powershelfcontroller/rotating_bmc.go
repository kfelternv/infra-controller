package powershelfcontroller

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file ports rotating_bmc.rs: the power-shelf-controller adapter of
// the shared credential rotation engine (crates/credential-rotation), and
// the state-machine-neutral pieces of that crate the adapter calls
// (BmcEndpoint, the retry seam `advance`, site_explorer_pause).
//
// Not ported: the engine itself, carbide_credential_rotation::rotate_bmc
// (the password change on the PMC and its bookkeeping).

// bmcEndpoint is carbide_credential_rotation::BmcEndpoint (lib.rs:363): a
// reachable, keyable BMC endpoint.
type bmcEndpoint struct {
	// deviceMac keys the rotation row and the per-device secret.
	deviceMac nettype.MAC
	host      string
	port      *uint16
}

// bmcEndpointFromPowerShelf is BmcEndpoint::from_power_shelf (lib.rs:398)
// over from_bmc_info (lib.rs:376): nil when the shelf has no BMC info or
// the BMC lacks a MAC or IP.
func bmcEndpointFromPowerShelf(shelf *PowerShelf) *bmcEndpoint {
	info := shelf.BmcInfo
	if info == nil || info.Mac == nil || info.IP == nil {
		return nil
	}
	return &bmcEndpoint{deviceMac: nettype.MAC(*info.Mac), host: info.IP.Addr.String(), port: info.Port}
}

// shouldEnterBmcRotation is should_enter_bmc_rotation (rotating_bmc.rs:64):
// whether a Ready power shelf should enter RotatingBmc now. An operator
// force-converge request always wins, even when the site-wide flag is off.
// Otherwise the passive gate fires only when BMC rotation is enabled
// site-wide and the PMC lags the staged target.
func shouldEnterBmcRotation(ctx context.Context, services *Services, shelf *PowerShelf) (bool, error) {
	if shelf.BmcCredentialRotationRequested {
		return true, nil
	}
	if !services.BmcRotationEnabled {
		return false, nil
	}
	endpoint := bmcEndpointFromPowerShelf(shelf)
	if endpoint == nil {
		return false, nil
	}
	needed, err := services.BmcRotationGate.RotationNeeded(ctx, services.DB, endpoint.deviceMac)
	if err != nil {
		// RotationEngineError::Database displays as "rotation bookkeeping
		// error: {0}".
		return false, statecontroller.GenericError(fmt.Errorf("bmc rotation gate query: rotation bookkeeping error: %s", err))
	}
	return needed, nil
}

// bmcRotationTick is carbide_credential_rotation::BmcRotationTick
// (lib.rs:483).
type bmcRotationTick int

const (
	tickSettled bmcRotationTick = iota
	tickRetry
	tickWaitForCredentialStoreReconcile
)

// rotationStep is carbide_credential_rotation::RotationStep (lib.rs:527).
type rotationStep int

const (
	stepSettled rotationStep = iota
	stepGaveUp
	stepRetry
	stepWaitForCredentialStoreReconcile
)

// maxBmcRotationRetries is MAX_BMC_ROTATION_RETRIES (lib.rs:475).
const maxBmcRotationRetries = 3

// advance is carbide_credential_rotation::advance (lib.rs:559): fold one
// tick outcome and the current retry count into the next step. retryCount
// is the count to carry for stepRetry.
func advance(tick bmcRotationTick, retryCount uint32, objectID fmt.Stringer) (rotationStep, uint32) {
	switch tick {
	case tickSettled:
		return stepSettled, 0
	case tickWaitForCredentialStoreReconcile:
		return stepWaitForCredentialStoreReconcile, 0
	default:
		next := retryCount + 1
		if next >= maxBmcRotationRetries {
			slog.Warn("BMC rotation exhausted its transient-retry budget; returning to steady state (a pending force request stays set so the entry guard re-attempts on a later sweep; a passively-lagging device is re-selected by the gate)",
				"object_id", objectID.String())
			return stepGaveUp, 0
		}
		return stepRetry, next
	}
}

// siteExplorerPauseBudget is SITE_EXPLORER_PAUSE_BUDGET
// (site_explorer_pause.rs): how long a controller waits for site-explorer
// to acknowledge the suppression before proceeding anyway.
const siteExplorerPauseBudget = 300 * time.Second

// gateBeforeCredentialChange is
// site_explorer_pause::gate_before_credential_change: make sure every
// in-scope BMC MAC is suppressed for site-explorer under source, and report
// whether credentials may be changed in this pass (proceed) or the caller
// must wait. Empty macs always proceeds.
func gateBeforeCredentialChange(ctx context.Context, pool *sql.DB, macs []nettype.MAC, source exploredb.BmcSuppressionSource) (proceed bool, err error) {
	if len(macs) == 0 {
		return true, nil
	}

	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	for _, mac := range macs {
		if _, err := exploredb.SuppressionUpsert(ctx, tx, &exploredb.NewBmcSuppression{
			BmcMacAddress: mac,
			Subsystem:     exploredb.SubsystemSiteExplorer,
			Source:        source,
			Reason:        "site explorer pause",
		}); err != nil {
			rollback(tx)
			return false, err
		}
	}
	rows, err := exploredb.SuppressionFindMany(ctx, tx, macs, exploredb.SubsystemSiteExplorer, source)
	if err != nil {
		rollback(tx)
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	allAcknowledged := true
	for _, mac := range macs {
		acknowledged := false
		for _, row := range rows {
			if row.BmcMacAddress == mac && row.AcknowledgedAt != nil {
				acknowledged = true
				break
			}
		}
		if !acknowledged {
			allAcknowledged = false
			break
		}
	}
	if allAcknowledged {
		return true, nil
	}

	// Escape hatch for a disabled or unavailable site-explorer that will
	// never acknowledge: proceed once the newest unacknowledged suppression
	// has outlived the pause budget.
	var newestUnacknowledged *time.Time
	for i := range rows {
		if rows[i].AcknowledgedAt != nil {
			continue
		}
		if newestUnacknowledged == nil || rows[i].RequestedAt.After(*newestUnacknowledged) {
			newestUnacknowledged = &rows[i].RequestedAt
		}
	}
	if newestUnacknowledged != nil {
		waited := time.Since(*newestUnacknowledged)
		if waited > siteExplorerPauseBudget {
			slog.Warn("proceeding with BMC credential change without site-explorer acknowledgement: pause budget exceeded (site-explorer disabled or unavailable?)",
				"waited_secs", int64(waited/time.Second), "source", string(source))
			return true, nil
		}
	}

	return false, nil
}

// resumeAfterCredentialChange is
// site_explorer_pause::resume_after_credential_change: delete the
// suppressions source created for macs, on the caller's transaction.
func resumeAfterCredentialChange(ctx context.Context, tx *sql.Tx, macs []nettype.MAC, source exploredb.BmcSuppressionSource) error {
	if len(macs) == 0 {
		return nil
	}
	_, err := exploredb.SuppressionDeleteManyForSource(ctx, tx, macs, exploredb.SubsystemSiteExplorer, source)
	return err
}

// handleRotatingBmc is handle_rotating_bmc (rotating_bmc.rs:92): one
// rotation tick over the shelf's PMC and the decision of the next state.
//
// Only the branch of a shelf with no addressable BMC is ported (a forced
// request is cleared without action and the shelf returns to Ready). For a
// shelf with an addressable BMC Core suppresses site-explorer, waits for
// its acknowledgement and then calls the rotation engine, which is not
// ported; this port returns the not-ported error before recording the
// suppression, so that no site-explorer suppression is left behind that
// nothing would lift.
func handleRotatingBmc(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, retryCount uint32, hctx *HandlerContext) (Outcome, error) {
	force := shelf.BmcCredentialRotationRequested
	endpoint := bmcEndpointFromPowerShelf(shelf)

	if endpoint != nil {
		return Outcome{}, notPorted("rotating_bmc.rs::rotate_power_shelf_bmc (carbide_credential_rotation::rotate_bmc, the BMC credential rotation engine, is not ported; the power shelf has an addressable BMC)")
	}

	// Hold site-explorer off the PMC and wait until it has acknowledged,
	// before changing the credential. An unaddressable power shelf has
	// nothing to suppress (empty scope).
	var bmcMacs []nettype.MAC
	proceed, err := gateBeforeCredentialChange(ctx, hctx.Services.DB, bmcMacs, exploredb.SourceBmcCredentialRotation)
	if err != nil {
		return Outcome{}, dbErr(err)
	}
	if !proceed {
		return statecontroller.Wait[ControllerState]("waiting for site-explorer to acknowledge the BMC rotation suppression"), nil
	}

	// A forced request announces a missing PMC so its one-shot flag still
	// clears; a passive sweep silently settles an unaddressable power shelf
	// (the entry guard never selects it).
	if force {
		slog.Warn("force-converge request on a power shelf with no addressable BMC; clearing the request without action",
			"power_shelf_id", id.String())
	}
	tick := tickSettled

	step, nextRetryCount := advance(tick, retryCount, id)
	switch step {
	case stepWaitForCredentialStoreReconcile:
		// The PMC changed its hardware password but the per-device secret
		// persist has not yet succeeded: hold in RotatingBmc and re-tick.
		return statecontroller.Wait[ControllerState]("PMC's credential changed but persisting the new credential to the credential store " +
			"has not yet succeeded; holding rotation (site-explorer suppressed) until the " +
			"credential store reconciles"), nil
	case stepSettled, stepGaveUp:
		// Only a settled tick clears a one-shot force request. GaveUp
		// leaves the flag set so the entry guard re-attempts on a later
		// sweep.
		tx, err := hctx.Services.begin(ctx)
		if err != nil {
			return Outcome{}, err
		}
		if force && step == stepSettled {
			if err := ClearBmcCredentialRotationRequested(ctx, tx, id); err != nil {
				rollback(tx)
				return Outcome{}, dbErr(err)
			}
		}
		// Resume site-explorer atomically with the return to Ready.
		if err := resumeAfterCredentialChange(ctx, tx, bmcMacs, exploredb.SourceBmcCredentialRotation); err != nil {
			rollback(tx)
			return Outcome{}, dbErr(err)
		}
		return statecontroller.Transition(Ready()).WithTxn(tx), nil
	default:
		return statecontroller.Transition(RotatingBmc(nextRetryCount)), nil
	}
}
