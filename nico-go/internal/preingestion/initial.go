package preingestion

// The states before the firmware checks: InitialBMCReset, SetNtpServers and
// the initial checks (BMC clock, ingested-host guard).

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// initialBmcReset is initial_bmc_reset.
func (m *Manager) initialBmcReset(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, phase explorermodel.InitialBmcResetPhase) (bool, error) {
	switch phase.Kind {
	case explorermodel.InitialBmcResetStart:
		bmc, err := m.connectBmc(ctx, endpoint.Address)
		if err != nil {
			slog.Warn("Redfish connection failed; will retry initial BMC reset", "bmc_ip_address", endpoint.Address, "error", err)
			return false, nil
		}
		next := phase.Attempts + 1
		err = m.metrics.instrumentPowerOp(opBmcReset, func() error { return bmc.BmcReset(ctx) }, powerControlLog{
			kind: logInitialBmcReset, bmcIPAddress: endpoint.Address, attempt: next, maxAttempts: initialBmcResetMaxAttempts,
		})
		if err != nil {
			if next >= initialBmcResetMaxAttempts {
				return false, m.withTxn(ctx, func(tx *sql.Tx) error {
					return exploredb.SetPreingestionSetNtpServers(ctx, tx, endpoint.Address, nil, 0)
				})
			}
			return false, m.withTxn(ctx, func(tx *sql.Tx) error {
				return exploredb.SetPreingestionInitialBmcReset(ctx, tx, endpoint.Address,
					explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetStart, Attempts: next})
			})
		}
		slog.Info("Initial BMC reset initiated; polling for BMC return", "bmc_ip_address", endpoint.Address)
		return false, m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionInitialBmcReset(ctx, tx, endpoint.Address,
				explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetWaitForBmc})
		})

	case explorermodel.InitialBmcResetWaitForBmc:
		client, err := m.connectBmc(ctx, endpoint.Address)
		if err != nil {
			slog.Warn("Redfish connection failed; will retry waiting for BMC", "bmc_ip_address", endpoint.Address, "error", err)
			return false, nil
		}
		if err := client.GetServiceRoot(ctx); err != nil {
			// An unreachable BMC is never a reason to move on: keep waiting.
			slog.Info("Waiting for BMC to return after initial reset", "bmc_ip_address", endpoint.Address, "error", err)
			return false, nil
		}
		// The BMC is back. Wait for a fresh exploration before running checks,
		// so pairing and ingestion read the post-reset inventory.
		err = m.withTxn(ctx, func(tx *sql.Tx) error {
			if err := exploredb.SetPreingestionInitialBmcReset(ctx, tx, endpoint.Address,
				explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetWaitForExplorerRefresh}); err != nil {
				return err
			}
			return exploredb.SetWaitingForExplorerRefresh(ctx, tx, endpoint.Address)
		})
		if err != nil {
			return false, err
		}
		slog.Info("BMC came back after initial reset; awaiting fresh exploration report before continuing", "bmc_ip_address", endpoint.Address)
		return false, nil

	default: // WaitForExplorerRefresh
		// Reached only once the refresh flag is cleared, i.e. site explorer
		// re-read the BMC after the reset.
		slog.Info("Fresh exploration report received after initial BMC reset; running NTP, time-sync, and firmware checks",
			"bmc_ip_address", endpoint.Address)
		return false, m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionSetNtpServers(ctx, tx, endpoint.Address, nil, 0)
		})
	}
}

// setNtpServers is set_ntp_servers: the SetNtpServers state.
func (m *Manager) setNtpServers(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, setAt *time.Time, attempts uint32) (bool, error) {
	if len(m.ntpServers) == 0 || attempts >= setNtpServersMaxAttempts {
		slog.Info("No NTP servers configured or maximum attempts reached; running initial checks",
			"bmc_ip_address", endpoint.Address, "ntp_server_count", len(m.ntpServers), "attempts", attempts,
			"max_attempts", setNtpServersMaxAttempts)
		return m.runInitialChecks(ctx, endpoint)
	}

	if setAt != nil {
		if m.now().Sub(*setAt) < setNtpServersConvergenceWait {
			slog.Info("Waiting for BMC NTP servers to converge before checking time sync", "bmc_ip_address", endpoint.Address)
			return false, nil
		}
		slog.Info("BMC NTP convergence wait complete; running initial checks", "bmc_ip_address", endpoint.Address)
		return m.runInitialChecks(ctx, endpoint)
	}

	bmc, err := m.connectBmc(ctx, endpoint.Address)
	if err != nil {
		return m.setNtpServersRetryOrFail(ctx, endpoint, attempts, err)
	}
	servers := make([]string, len(m.ntpServers))
	for i, addr := range m.ntpServers {
		servers[i] = addr.String()
	}
	if err := bmc.SetNtpServers(ctx, servers); err != nil {
		return m.setNtpServersRetryOrFail(ctx, endpoint, attempts, platformError(err))
	}

	slog.Info("Set NTP servers; waiting for BMC time to converge", "bmc_ip_address", endpoint.Address)
	now := m.now().UTC()
	return false, m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionSetNtpServers(ctx, tx, endpoint.Address, &now, attempts)
	})
}

// setNtpServersRetryOrFail is set_ntp_servers_retry_or_fail.
func (m *Manager) setNtpServersRetryOrFail(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, attempts uint32, cause error) (bool, error) {
	if _, ok := isKind(cause, ErrDatabase); ok {
		return false, cause
	}
	next := attempts + 1
	if next >= setNtpServersMaxAttempts {
		slog.Warn("Failed to set NTP servers; proceeding with initial checks", "bmc_ip_address", endpoint.Address,
			"attempt", next, "max_attempts", setNtpServersMaxAttempts, "error", cause)
		if err := m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionSetNtpServers(ctx, tx, endpoint.Address, nil, setNtpServersMaxAttempts)
		}); err != nil {
			return false, err
		}
		return m.runInitialChecks(ctx, endpoint)
	}
	slog.Warn("Failed to set NTP servers; will retry", "bmc_ip_address", endpoint.Address,
		"attempt", next, "max_attempts", setNtpServersMaxAttempts, "error", cause)
	return false, m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionSetNtpServers(ctx, tx, endpoint.Address, nil, next)
	})
}

// runInitialChecks is run_initial_checks.
func (m *Manager) runInitialChecks(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) (bool, error) {
	inSync, err := m.checkBmcTimeSync(ctx, endpoint)
	if err != nil {
		if internal, ok := isKind(err, ErrInternal); ok {
			slog.Error("Internal error checking BMC time sync; failing preingestion", "bmc_ip_address", endpoint.Address, "error", internal.Message)
			return false, m.withTxn(ctx, func(tx *sql.Tx) error {
				return exploredb.SetPreingestionFailed(ctx, tx, endpoint.Address, "Failed to check BMC time sync: "+internal.Message)
			})
		}
		slog.Warn("Retryable error checking BMC time sync; will retry later", "bmc_ip_address", endpoint.Address, "error", err)
		return false, nil
	}
	if inSync {
		// Time is in sync; handle NVOS credentials before firmware work.
		return m.handleTransitionFromBmcTimeSync(ctx, endpoint, true)
	}

	// Time is not in sync. The reset sequence powers off the host and resets
	// the BMC, which must never happen on an ingested (potentially
	// tenant-assigned) machine.
	if m.isIngestedHost(ctx, endpoint) {
		slog.Info("BMC time is out of sync but the host is already ingested; skipping time-sync remediation", "bmc_ip_address", endpoint.Address)
		return m.checkFirmwareVersionsBelowPreingestion(ctx, endpoint, false)
	}
	// A power shelf cannot be power-cycled (its PSUs cannot be turned off).
	if endpoint.Report.IsPowerShelf() {
		if len(m.ntpServers) == 0 {
			slog.Warn("Power shelf BMC clock is out of sync and no site NTP servers are configured; it cannot be power-cycled to reset its clock. Holding preingestion until site NTP servers are configured.",
				"bmc_ip_address", endpoint.Address)
		} else {
			slog.Warn("Power shelf BMC clock is out of sync; holding preingestion (no power-cycle) until site NTP converges the clock",
				"bmc_ip_address", endpoint.Address)
		}
		return false, nil
	}
	slog.Warn("BMC time is out of sync; initiating reset to fix time synchronization", "bmc_ip_address", endpoint.Address)
	return m.timeSyncResets(ctx, endpoint, explorermodel.TimeSyncResetStart, nil, 0)
}

// checkBmcTimeSync is check_bmc_time_sync: whether the BMC clock is within
// five minutes of ours.
func (m *Manager) checkBmcTimeSync(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) (bool, error) {
	slog.Debug("Checking BMC time sync", "bmc_ip_address", endpoint.Address)
	bmc, err := m.connectBmc(ctx, endpoint.Address)
	if err != nil {
		return false, err
	}
	bmcTime, err := bmc.ManagerDateTime(ctx)
	if err != nil {
		return false, platformError(err)
	}
	if bmcTime == nil {
		return false, internalError("Failed to get BMC time")
	}
	systemTime := m.now().UTC()
	// chrono's num_seconds truncates toward zero.
	diff := int64(systemTime.Sub(*bmcTime) / time.Second)
	if diff < 0 {
		diff = -diff
	}
	if diff > ntpDriftThreshold {
		slog.Warn("BMC time is out of sync", "bmc_ip_address", endpoint.Address, "bmc_time", *bmcTime,
			"system_time", systemTime, "difference_seconds", diff)
		return false, nil
	}
	slog.Debug("BMC time is in sync", "bmc_ip_address", endpoint.Address, "difference_seconds", diff)
	return true, nil
}

// isIngestedHost is is_ingested_host: whether this BMC address already
// belongs to an ingested machine. It fails closed: a lookup error counts as
// ingested, so the destructive time-sync remediation is skipped.
func (m *Manager) isIngestedHost(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) bool {
	_, found, err := findMachineIDByBmcIP(ctx, m.db, endpoint.Address)
	if err != nil {
		slog.Warn("Could not determine whether endpoint is an ingested host; treating as ingested to skip time-sync remediation",
			"bmc_ip_address", endpoint.Address, "error", err)
		return true
	}
	return found
}
