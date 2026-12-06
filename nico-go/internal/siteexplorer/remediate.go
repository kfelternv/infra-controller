package siteexplorer

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// minTimeSinceLastAction is `min_time_since_last_action_mins`: no remediation
// within 20 minutes of the previous reboot or BMC reset.
const minTimeSinceLastAction = 20 * time.Minute

// sitePowerState is `site_power_state`: a state NICo does not classify is
// Unknown, not the report's On default, so remediation never mistakes it for
// a host that is on.
func sitePowerState(state *explorermodel.PowerState) explorermodel.PowerState {
	if state == nil {
		return explorermodel.PowerStateUnknown
	}
	return *state
}

// laterTime is `Option::max` on two optional timestamps.
func laterTime(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case b.After(*a):
		return b
	}
	return a
}

// sinceOrEpoch is `start.signed_duration_since(t.unwrap_or_default())`: a
// missing timestamp counts as the Unix epoch.
func sinceOrEpoch(start time.Time, t *time.Time) time.Duration {
	if t == nil {
		return start.Sub(time.Unix(0, 0))
	}
	return start.Sub(*t)
}

// recordBmcResetOutcome is `record_bmc_reset_outcome`: one terminal BMC reset
// attempt. It returns whether the reset succeeded, so a Redfish success can
// stop the IPMI fallback.
func (s *SiteExplorer) recordBmcResetOutcome(err error, method string, address netip.Addr, metrics *Metrics) bool {
	if err == nil {
		metrics.BmcResetCount++
		s.metricHolder.bmcResetAttempts.Add(1, statecontroller.KV("status", "succeeded"), statecontroller.KV("method", method))
		slog.Info("Site Explorer reset BMC", "method", method, "address", address.String(), "error", "")
		return true
	}
	s.metricHolder.bmcResetAttempts.Add(1, statecontroller.KV("status", "failed"), statecontroller.KV("method", method))
	slog.Error("Site Explorer failed to reset BMC", "method", method, "address", address.String(), "error", err.Error())
	return false
}

// recordResetTimestampPersistenceFailure is the
// `BmcResetTimestampPersistenceFailed` event.
func (s *SiteExplorer) recordResetTimestampPersistenceFailure(method string, address netip.Addr, err error) {
	s.metricHolder.bmcResetPersistenceFailures.Add(1, statecontroller.KV("method", method))
	slog.Warn("BMC reset succeeded but recording its rate-limit timestamp failed",
		"method", method, "bmc_ip_address", address.String(), "error", err.Error())
}

// handleRedfishError is `SiteExplorer::handle_redfish_error`: remediation of
// an endpoint whose exploration failed with a Redfish error. In order it may
// power the host on, clear NVRAM and restart a Viking, reset the BMC through
// Redfish, and reset it through IPMI; each is rate limited.
func (s *SiteExplorer) handleRedfishError(ctx context.Context, endpoint *Endpoint, metrics *Metrics, explorationErr *explorermodel.EndpointExplorationError) {
	// Check if remediation is paused for this endpoint first. New endpoints
	// haven't been explored yet, so pause_remediation defaults to false.
	if endpoint.LastExplored != nil && endpoint.LastExplored.PauseRemediation {
		slog.Info("Site explorer will not remediate error because remediation is paused for this endpoint",
			"endpoint", endpoint.String(), "error", explorationErr.Error())
		return
	}

	// If site explorer can't log in, there's nothing we can do.
	if !s.bmcClient.HaveCredentials(ctx, endpoint.Interface) {
		return
	}

	state := endpoint.preingestionState()
	if state.State != explorermodel.PreingestionInitial && state.State != explorermodel.PreingestionComplete {
		slog.Info("Site explorer will not remediate error because endpoint is in preingestion state",
			"endpoint", endpoint.String(), "preingestion_state", string(state.State), "error", explorationErr.Error())
		return
	}

	isIngested, err := s.isEndpointIngested(ctx, endpoint.Target.Addr())
	if err != nil {
		slog.Error("Failed to determine whether endpoint belongs to an ingested device",
			"endpoint", endpoint.String(), "error", err)
		return
	}
	if isIngested {
		slog.Info("Site explorer will not remediate error because this endpoint belongs to an ingested device",
			"endpoint", endpoint.String(), "error", explorationErr.Error())
		return
	}

	// Power on machine endpoints in the initial preingestion state
	// automatically unless ingestion was explicitly paused.
	if state.State == explorermodel.PreingestionInitial &&
		endpoint.Expected != nil && endpoint.Expected.Machine != nil &&
		!endpoint.PauseIngestionAndPoweron {
		if powerState, err := s.redfishGetPowerState(ctx, endpoint); err == nil && powerState != explorermodel.PowerStateOn {
			slog.Warn("Site Explorer found a host that isn't on. Turning it on now.",
				"bmc_ip_address", endpoint.Target.Addr().String())
			err := s.redfishPower(ctx, endpoint, ResetOn)
			if err == nil {
				return
			}
			slog.Error("Site Explorer failed to power on host through Redfish", "error", err)
		}
	}

	// Dont let site explorer issue either a force-restart or bmc-reset more
	// than the rate limit.
	resetRateLimit := s.config.ResetRateLimit
	start := time.Now().UTC()
	var lastRedfishReboot, lastRedfishBmcReset, lastIpmitoolBmcReset *time.Time
	if endpoint.LastExplored != nil {
		lastRedfishReboot = endpoint.LastExplored.LastRedfishReboot
		lastRedfishBmcReset = endpoint.LastExplored.LastRedfishBmcReset
		lastIpmitoolBmcReset = endpoint.LastExplored.LastIpmitoolBmcReset
	}
	timeSinceRedfishReboot := sinceOrEpoch(start, lastRedfishReboot)
	// Throttle on the more recent of the persisted reset timestamp and any
	// in-memory marker. A physical reset whose timestamp write failed still
	// left an in-memory time, and it must keep the reset throttled rather
	// than letting a stale persisted timestamp trigger a too-soon re-reset.
	recent := s.recentBmcResets.get(endpoint.Target.Addr())
	timeSinceRedfishBmcReset := sinceOrEpoch(start, laterTime(lastRedfishBmcReset, recent.redfish))
	timeSinceIpmitoolBmcReset := sinceOrEpoch(start, laterTime(lastIpmitoolBmcReset, recent.ipmitool))

	if timeSinceRedfishReboot < minTimeSinceLastAction ||
		timeSinceRedfishBmcReset < minTimeSinceLastAction ||
		timeSinceIpmitoolBmcReset < minTimeSinceLastAction {
		slog.Info("waiting to remediate error",
			"endpoint", endpoint.String(), "error", explorationErr.Error(),
			"time_since_redfish_reboot", timeSinceRedfishReboot,
			"time_since_redfish_bmc_reset", timeSinceRedfishBmcReset,
			"time_since_ipmitool_bmc_reset", timeSinceIpmitoolBmcReset)
		return
	}

	slog.Info("Site explorer captured an error",
		"endpoint", endpoint.String(), "error", explorationErr.Error(),
		"time_since_redfish_reboot", timeSinceRedfishReboot,
		"time_since_redfish_bmc_reset", timeSinceRedfishBmcReset,
		"time_since_ipmitool_bmc_reset", timeSinceIpmitoolBmcReset)

	if s.isVikingBmc(ctx, endpoint) && timeSinceRedfishReboot > resetRateLimit {
		err := s.clearNvram(ctx, endpoint)
		if err == nil {
			metrics.BmcRebootCount++
			return
		}
		slog.Error("Site Explorer failed to clear nvram",
			"bmc_ip_address", endpoint.Target.Addr().String(), "error", err)
	}

	if timeSinceRedfishBmcReset > resetRateLimit &&
		s.recordBmcResetOutcome(s.redfishResetBmc(ctx, endpoint), "redfish", endpoint.Target.Addr(), metrics) {
		return
	}

	if timeSinceIpmitoolBmcReset > resetRateLimit {
		s.recordBmcResetOutcome(s.ipmitoolResetBmc(ctx, endpoint), "ipmitool", endpoint.Target.Addr(), metrics)
	}
}

// setTimestamp runs one `explored_endpoints::set_last_*` in its own
// transaction.
func (s *SiteExplorer) setTimestamp(ctx context.Context, address netip.Addr,
	set func(context.Context, exploredb.Querier, netip.Addr) error) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	if err := set(ctx, tx, address); err != nil {
		tx.Rollback()
		return DatabaseError(err)
	}
	return DatabaseError(tx.Commit())
}

// ipmitoolResetBmc is `SiteExplorer::ipmitool_reset_bmc`.
func (s *SiteExplorer) ipmitoolResetBmc(ctx context.Context, endpoint *Endpoint) error {
	address := endpoint.Target.Addr()
	slog.Info("SiteExplorer is initiating a cold BMC reset through IPMI", "bmc_ip_address", address.String())

	if err := s.bmcClient.IpmitoolResetBmc(ctx, endpoint.Target, endpoint.Interface); err != nil {
		return InternalError(fmt.Sprintf("site-explorer failed to cold reset bmc through ipmitool %s: %v", address, err))
	}
	// The BMC was physically reset. Record it in memory first so the reset
	// rate limit honors it even if persisting the timestamp below fails --
	// otherwise the next iteration would read a stale persisted timestamp
	// and re-issue the reset. Persisting is bookkeeping: a failure there
	// must not be reported as a reset failure.
	s.recentBmcResets.recordIpmitool(address, time.Now().UTC())
	if err := s.setTimestamp(ctx, address, exploredb.SetLastIpmitoolBmcReset); err != nil {
		s.recordResetTimestampPersistenceFailure("ipmitool", address, err)
	}
	return nil
}

// redfishResetBmc is `SiteExplorer::redfish_reset_bmc`.
func (s *SiteExplorer) redfishResetBmc(ctx context.Context, endpoint *Endpoint) error {
	address := endpoint.Target.Addr()
	slog.Info("SiteExplorer is initiating a BMC reset through Redfish", "bmc_ip_address", address.String())

	if err := s.bmcClient.RedfishResetBmc(ctx, endpoint.Target, endpoint.Interface, endpoint.lastReport()); err != nil {
		return InternalError(fmt.Sprintf("site-explorer failed to reset bmc through redfish %s: %v", address, err))
	}
	// As for IPMI: the in-memory marker comes first, and a failure to
	// persist the timestamp is not a reset failure (which would also fall
	// through to a redundant second reset via IPMI).
	s.recentBmcResets.recordRedfish(address, time.Now().UTC())
	if err := s.setTimestamp(ctx, address, exploredb.SetLastRedfishBmcReset); err != nil {
		s.recordResetTimestampPersistenceFailure("redfish", address, err)
	}
	return nil
}

// redfishGetPowerState is `SiteExplorer::redfish_get_power_state`.
func (s *SiteExplorer) redfishGetPowerState(ctx context.Context, endpoint *Endpoint) (explorermodel.PowerState, error) {
	state, err := s.bmcClient.RedfishGetPowerState(ctx, endpoint.Target, endpoint.Interface, endpoint.lastReport())
	if err != nil {
		return explorermodel.PowerStateUnknown, ExplorationError("redfish_get_power_state", err)
	}
	return sitePowerState(state), nil
}

// redfishPower is `SiteExplorer::redfish_power`: a forced restart also
// records `last_redfish_reboot`.
func (s *SiteExplorer) redfishPower(ctx context.Context, endpoint *Endpoint, action ResetType) error {
	if err := s.bmcClient.RedfishPowerControl(ctx, endpoint.Target, endpoint.Interface, endpoint.lastReport(), action); err != nil {
		return ExplorationError("redfish_power", err)
	}
	if action == ResetForceRestart {
		return s.setTimestamp(ctx, endpoint.Target.Addr(), exploredb.SetLastRedfishReboot)
	}
	return nil
}

// isVikingBmc is `SiteExplorer::is_viking_bmc`.
func (s *SiteExplorer) isVikingBmc(ctx context.Context, endpoint *Endpoint) bool {
	isViking, err := s.bmcClient.IsViking(ctx, endpoint.Target, endpoint.Interface)
	if err != nil {
		slog.Warn("could not retrieve vendor", "bmc_ip_address", endpoint.Target.Addr().String(), "error", err.Error())
		return false
	}
	return isViking
}

// clearNvram is `SiteExplorer::clear_nvram`: clears NVRAM, then forces a
// restart.
func (s *SiteExplorer) clearNvram(ctx context.Context, endpoint *Endpoint) error {
	address := endpoint.Target.Addr()
	slog.Info("Site explorer is clearing NVRAM through Redfish", "bmc_ip_address", address.String())

	if err := s.bmcClient.ClearNvram(ctx, endpoint.Target, endpoint.Interface, endpoint.lastReport()); err != nil {
		return InternalError(fmt.Sprintf("site-explorer failed to clear nvram %s: %v", address, err))
	}
	return s.redfishPower(ctx, endpoint, ResetForceRestart)
}

// isEndpointIngested is `SiteExplorer::is_endpoint_ingested`.
func (s *SiteExplorer) isEndpointIngested(ctx context.Context, bmcIPAddress netip.Addr) (bool, error) {
	ingested, err := isBmcIngested(ctx, s.db, bmcIPAddress)
	return ingested, DatabaseError(err)
}

// findMachineInterfaceForIP is `SiteExplorer::find_machine_interface_for_ip`.
func (s *SiteExplorer) findMachineInterfaceForIP(ctx context.Context, ipAddress netip.Addr) (*MachineInterface, error) {
	iface, err := findMachineInterfaceByIP(ctx, s.db, ipAddress)
	if err != nil {
		return nil, DatabaseError(err)
	}
	if iface == nil {
		return nil, NotFoundError("machine_interface", fmt.Sprintf("remote_ip=%s", ipAddress))
	}
	return iface, nil
}

// RedfishPowerControl is `SiteExplorer::redfish_power_control`: a power
// action on an explored endpoint, addressed through the machine interface
// that holds its address. The MachineCreator steps use it.
func (s *SiteExplorer) RedfishPowerControl(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, action ResetType) error {
	target := netip.AddrPortFrom(endpoint.Address, s.config.targetPort())
	iface, err := s.findMachineInterfaceForIP(ctx, endpoint.Address)
	if err != nil {
		return err
	}
	if err := s.bmcClient.RedfishPowerControl(ctx, target, iface, &endpoint.Report, action); err != nil {
		return ExplorationError("redfish_power_control", err)
	}
	return nil
}

// RedfishPowercycle is `SiteExplorer::redfish_powercycle`: a power cycle to
// apply a queued BlueField NIC-mode change. PowerCycle is implemented only by
// Dell and the DPU BMCs, so a refusal falls back to the cold AC cycle. The
// MachineCreator steps use it.
func (s *SiteExplorer) RedfishPowercycle(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) error {
	if err := s.RedfishPowerControl(ctx, endpoint, ResetPowerCycle); err != nil {
		slog.Warn("PowerCycle failed; falling back to ACPowercycle to apply the queued NIC mode change",
			"bmc_ip_address", endpoint.Address.String(), "error", err)
		if err := s.RedfishPowerControl(ctx, endpoint, ResetFullPowerCycle); err != nil {
			return err
		}
	}
	return s.setTimestamp(ctx, endpoint.Address, exploredb.SetLastRedfishPowercycle)
}
