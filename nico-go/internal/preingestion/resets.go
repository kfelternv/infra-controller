package preingestion

// The power-off / BMC-reset / power-on sequences: InitialReset (before a
// firmware update that asks for it) and TimeSyncReset.

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

func isBlueField3(endpoint *explorermodel.ExploredEndpoint) bool {
	model, ok := endpoint.Report.IdentifyDpu()
	return ok && model == explorermodel.DpuModelBlueField3
}

// executePowerOffAndBmcReset is execute_power_off_and_bmc_reset: true when
// the host is off and the BMC reset was accepted.
func (m *Manager) executePowerOffAndBmcReset(ctx context.Context, bmc BMC, endpoint *explorermodel.ExploredEndpoint) bool {
	err := m.metrics.instrumentPowerOp(opForceOff, func() error { return bmc.Power(ctx, bmcexplorer.PowerForceOff) }, recoveryLog(endpoint.Address))
	if err != nil && !isBmcStatus(err, 409) {
		return false
	}
	status, err := powerState(ctx, bmc)
	if err != nil {
		slog.Warn("Could not get power state", "bmc_ip_address", endpoint.Address, "error", platformErrorText(err))
		return false
	}
	// BlueField-3 may report Paused after ForceOff; the resume helper handles it.
	isOff := powerStateIs(status, bmcexplorer.PowerStateOff) ||
		(powerStateIs(status, bmcexplorer.PowerStatePaused) && isBlueField3(endpoint))
	if !isOff {
		slog.Warn("Host did not turn off when requested", "bmc_ip_address", endpoint.Address, "power_state", powerStateText(status))
		return false
	}
	return m.metrics.instrumentPowerOp(opBmcReset, func() error { return bmc.BmcReset(ctx) }, recoveryLog(endpoint.Address)) == nil
}

// executeWaitBmcAndPowerOn is execute_wait_bmc_and_power_on: true when the
// BMC is back and the host was powered on (or a paused BlueField-3 restarted).
func (m *Manager) executeWaitBmcAndPowerOn(ctx context.Context, bmc BMC, endpoint *explorermodel.ExploredEndpoint) bool {
	if _, err := bmc.GetTasks(ctx); err != nil {
		slog.Info("Waiting for BMC reset to complete", "bmc_ip_address", endpoint.Address, "error", err)
		return false
	}

	// A BlueField-3 left Paused by the earlier ForceOff ignores On, so restart
	// it directly, as the machine controller does.
	if isBlueField3(endpoint) {
		status, err := powerState(ctx, bmc)
		if err != nil {
			slog.Warn("Could not get power state", "bmc_ip_address", endpoint.Address, "error", platformErrorText(err))
			return false
		}
		if powerStateIs(status, bmcexplorer.PowerStatePaused) {
			slog.Warn("BlueField-3 is Paused after BMC reset; force-restarting it", "bmc_ip_address", endpoint.Address)
			// Returning true advances to the boot wait, which decides whether the restart worked.
			return m.metrics.instrumentPowerOp(opForceRestart, func() error { return bmc.Power(ctx, bmcexplorer.PowerForceRestart) },
				recoveryLog(endpoint.Address)) == nil
		}
	}

	err := m.metrics.instrumentPowerOp(opOn, func() error { return bmc.Power(ctx, bmcexplorer.PowerOn) }, recoveryLog(endpoint.Address))
	if err != nil && !isBmcStatus(err, 409) {
		return false
	}
	status, err := powerState(ctx, bmc)
	if err != nil {
		slog.Warn("Could not get power state", "bmc_ip_address", endpoint.Address, "error", platformErrorText(err))
		return false
	}
	if !powerStateIs(status, bmcexplorer.PowerStateOn) {
		slog.Warn("Host did not turn on when requested", "bmc_ip_address", endpoint.Address, "power_state", powerStateText(status))
		return false
	}
	return true
}

// since is `Utc::now().signed_duration_since(last_time.unwrap_or(&Utc::now()))`.
func (m *Manager) since(lastTime *time.Time) time.Duration {
	if lastTime == nil {
		return 0
	}
	return m.now().Sub(*lastTime)
}

// shouldProceedAfterBootWait is should_proceed_after_boot_wait: true once 20
// minutes have passed since lastTime.
func (m *Manager) shouldProceedAfterBootWait(lastTime *time.Time, endpoint *explorermodel.ExploredEndpoint) bool {
	if m.since(lastTime) < hostBootWait {
		slog.Debug("Waiting for host to complete boot sequence", "bmc_ip_address", endpoint.Address)
		return false
	}
	return true
}

// preUpdateResets is pre_update_resets. A nil phase is Start.
func (m *Manager) preUpdateResets(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, phase *explorermodel.InitialResetPhase, lastTime *time.Time) error {
	// Core builds a raw libredfish client and a BackendBmc here; both are the
	// same client in this port.
	bmc, err := m.connectBmc(ctx, endpoint.Address)
	if err != nil {
		slog.Warn("Redfish connection failed", "bmc_ip_address", endpoint.Address, "error", err)
		return nil
	}

	current := explorermodel.InitialResetStart
	if phase != nil {
		current = *phase
	}
	switch current {
	case explorermodel.InitialResetStart:
		if !m.executePowerOffAndBmcReset(ctx, bmc, endpoint) {
			return nil
		}
		slog.Info("Initial reset BMC reset initiated", "bmc_ip_address", endpoint.Address)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionInitialReset(ctx, tx, endpoint.Address, explorermodel.InitialResetBMCWasReset)
		})

	case explorermodel.InitialResetBMCWasReset:
		if !m.executeWaitBmcAndPowerOn(ctx, bmc, endpoint) {
			if m.since(lastTime) > bmcResetPowerOnTimeout {
				slog.Warn("Host did not power on within the BMC reset timeout; failing preingestion", "bmc_ip_address", endpoint.Address)
				return m.withTxn(ctx, func(tx *sql.Tx) error {
					return exploredb.SetPreingestionFailed(ctx, tx, endpoint.Address, "Host did not power on within 30 minutes of the BMC reset")
				})
			}
			return nil
		}
		slog.Info("Initial reset BMC reset complete; started host reset", "bmc_ip_address", endpoint.Address)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionInitialReset(ctx, tx, endpoint.Address, explorermodel.InitialResetWaitHostBoot)
		})

	default: // WaitHostBoot
		if !m.shouldProceedAfterBootWait(lastTime, endpoint) {
			return nil
		}
		status, err := powerState(ctx, bmc)
		if err != nil {
			slog.Warn("Could not verify host power state after restart", "bmc_ip_address", endpoint.Address, "error", platformErrorText(err))
			return nil
		}
		if powerStateIs(status, bmcexplorer.PowerStatePoweringOn) {
			slog.Debug("Host still powering on after restart; rechecking next iteration", "bmc_ip_address", endpoint.Address)
			return nil
		}
		if !powerStateIs(status, bmcexplorer.PowerStateOn) {
			const reason = "Host never reached On after restart during firmware pre-update reset"
			slog.Error("Host did not reach On after restart during pre-update reset", "bmc_ip_address", endpoint.Address,
				"power_state", powerStateText(status), "reason", reason)
			return m.withTxn(ctx, func(tx *sql.Tx) error {
				return exploredb.SetPreingestionFailed(ctx, tx, endpoint.Address, reason)
			})
		}
		// Go back to checking firmware, so the upgrade details need not be stored.
		slog.Info("Initial reset complete", "bmc_ip_address", endpoint.Address)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionRecheckVersions(ctx, tx, endpoint.Address)
		})
	}
}

// timeSyncResets is time_sync_resets.
func (m *Manager) timeSyncResets(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, phase explorermodel.TimeSyncResetPhase, lastTime *time.Time, attempt uint32) (bool, error) {
	bmc, err := m.connectBmc(ctx, endpoint.Address)
	if err != nil {
		slog.Warn("Redfish connection failed", "bmc_ip_address", endpoint.Address, "error", err)
		return false, nil
	}

	setPhase := func(phase explorermodel.TimeSyncResetPhase, attempt uint32) error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionTimeSyncReset(ctx, tx, endpoint.Address, phase, attempt)
		})
	}
	fail := func(reason string) error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionFailed(ctx, tx, endpoint.Address, reason)
		})
	}

	switch phase {
	case explorermodel.TimeSyncResetStart:
		if err := bmc.SetUtcTimezone(ctx); err != nil {
			slog.Error("Could not set UTC timezone", "bmc_ip_address", endpoint.Address, "error", platformErrorText(err))
			return false, platformError(err)
		}
		if !m.executePowerOffAndBmcReset(ctx, bmc, endpoint) {
			return false, nil
		}
		slog.Info("Time-sync reset BMC reset initiated", "bmc_ip_address", endpoint.Address)
		return false, setPhase(explorermodel.TimeSyncResetBMCWasReset, attempt)

	case explorermodel.TimeSyncResetBMCWasReset:
		if !m.executeWaitBmcAndPowerOn(ctx, bmc, endpoint) {
			if m.since(lastTime) > bmcResetPowerOnTimeout {
				attemptsDone := attempt + 1
				slog.Warn("Host did not power on within the BMC reset timeout", "bmc_ip_address", endpoint.Address,
					"attempt", attemptsDone, "max_attempts", maxTimeSyncResetAttempts)
				if attemptsDone < maxTimeSyncResetAttempts {
					return false, setPhase(explorermodel.TimeSyncResetStart, attemptsDone)
				}
				return false, fail(fmt.Sprintf("Host did not power on after BMC reset in %d attempts", attemptsDone))
			}
			return false, nil
		}
		slog.Info("Time-sync reset BMC reset complete; started host reset", "bmc_ip_address", endpoint.Address)
		return false, setPhase(explorermodel.TimeSyncResetWaitHostBoot, attempt)

	default: // WaitHostBoot
		if !m.shouldProceedAfterBootWait(lastTime, endpoint) {
			return false, nil
		}
		status, err := powerState(ctx, bmc)
		if err != nil {
			slog.Warn("Could not verify host power state after restart", "bmc_ip_address", endpoint.Address, "error", platformErrorText(err))
			return false, nil
		}
		if !powerStateIs(status, bmcexplorer.PowerStateOn) {
			attemptsDone := attempt + 1
			if attemptsDone < maxTimeSyncResetAttempts {
				slog.Warn("Host did not reach On after restart; retrying time-sync reset", "bmc_ip_address", endpoint.Address,
					"power_state", powerStateText(status), "attempt", attemptsDone, "max_attempts", maxTimeSyncResetAttempts)
				return false, setPhase(explorermodel.TimeSyncResetStart, attemptsDone)
			}
			slog.Error("Host did not reach On after restart; failing preingestion", "bmc_ip_address", endpoint.Address,
				"power_state", powerStateText(status), "attempt", attemptsDone, "max_attempts", maxTimeSyncResetAttempts)
			return false, fail(fmt.Sprintf("Host never reached On after restart in %d time-sync reset attempts", attemptsDone))
		}

		slog.Info("Time-sync reset complete; checking time sync", "bmc_ip_address", endpoint.Address)
		inSync, err := m.checkBmcTimeSync(ctx, endpoint)
		if err != nil {
			if internal, ok := isKind(err, ErrInternal); ok {
				slog.Error("Internal error checking BMC time sync after reset; failing preingestion", "bmc_ip_address", endpoint.Address, "error", internal.Message)
				return false, fail("Failed to check BMC time sync after reset: " + internal.Message)
			}
			slog.Warn("Retryable error checking BMC time sync after reset; will retry later", "bmc_ip_address", endpoint.Address, "error", err)
			return false, nil
		}
		if inSync {
			slog.Info("BMC time is now in sync after reset", "bmc_ip_address", endpoint.Address)
			return m.handleTransitionFromBmcTimeSync(ctx, endpoint, true)
		}
		attemptsDone := attempt + 1
		if attemptsDone < maxTimeSyncResetAttempts {
			slog.Warn("BMC time still out of sync after reset; retrying reset", "bmc_ip_address", endpoint.Address,
				"attempt", attemptsDone, "max_attempts", maxTimeSyncResetAttempts)
			return false, setPhase(explorermodel.TimeSyncResetStart, attemptsDone)
		}
		slog.Error("BMC time is still out of sync after reset attempts; failing preingestion", "bmc_ip_address", endpoint.Address,
			"attempt", attemptsDone, "max_attempts", maxTimeSyncResetAttempts)
		return false, fail(fmt.Sprintf("BMC time synchronization failed after %d reset attempts. Time difference exceeds 5 minutes threshold.", attemptsDone))
	}
}
