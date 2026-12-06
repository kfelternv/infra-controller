package preingestion

// The BFB recovery states: BfbRecoveryNeeded, BfbPlatformPowercycle,
// BfbCopyInProgress and BfbInstallationWait.

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// bfbCopyResult is BfbCopyResult: success, or the failure text.
type bfbCopyResult struct {
	success bool
	failure string
}

type bfbResolution int

const (
	// bfbReady: a recorded result was taken; the entry is gone.
	bfbReady bfbResolution = iota
	// bfbTimedOut: no result inside the deadline; the entry (if any) was removed.
	bfbTimedOut
	// bfbPending: tracked with no result yet, inside the deadline.
	bfbPending
	// bfbUntracked: not tracked at all (inside the deadline): an orphaned copy state.
	bfbUntracked
)

// bfbCopyManager is BfbCopyManager: a nil entry is a copy without a result.
type bfbCopyManager struct {
	mu     sync.Mutex
	active map[netip.Addr]*bfbCopyResult
}

func (b *bfbCopyManager) started(address netip.Addr) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active[address] = nil
}

// completed records the copy's result while the address is still tracked. It
// returns false when the poll loop already gave up on the copy.
func (b *bfbCopyManager) completed(address netip.Addr, result bfbCopyResult) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.active[address]; !ok {
		return false
	}
	b.active[address] = &result
	return true
}

func (b *bfbCopyManager) clear(address netip.Addr) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.active, address)
}

// resolveOrTimeout resolves one poll pass under a single lock: a present
// result always wins; otherwise past the deadline the entry is removed.
func (b *bfbCopyManager) resolveOrTimeout(address netip.Addr, timedOut bool) (bfbResolution, bfbCopyResult) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry, ok := b.active[address]
	if !ok {
		if timedOut {
			return bfbTimedOut, bfbCopyResult{}
		}
		return bfbUntracked, bfbCopyResult{}
	}
	if entry != nil {
		delete(b.active, address)
		return bfbReady, *entry
	}
	if timedOut {
		delete(b.active, address)
		return bfbTimedOut, bfbCopyResult{}
	}
	return bfbPending, bfbCopyResult{}
}

// inBfbRecoveryNeeded is in_bfb_recovery_needed.
func (m *Manager) inBfbRecoveryNeeded(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, hostBmcIP netip.Addr, preCopyPowercycle bool) error {
	m.bfbCopyState.clear(endpoint.Address)
	if preCopyPowercycle {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionBfbPlatformPowercycle(ctx, tx, endpoint.Address, hostBmcIP,
				explorermodel.BfbPhasePowerOff, false, endpoint.PreingestionState.BfbTargetMac())
		})
	}
	return m.startBfbCopy(ctx, endpoint, hostBmcIP)
}

// inBfbPlatformPowercycle is in_bfb_platform_powercycle.
func (m *Manager) inBfbPlatformPowercycle(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, hostBmcIP netip.Addr, phase explorermodel.BfbPlatformPowercyclePhase, postInstall bool) error {
	address := endpoint.Address
	log := powerControlLog{kind: logBfbPlatformPowercycle, dpuBmcIPAddress: address, hostBmcIPAddress: hostBmcIP, postInstall: postInstall}
	connectHost := func() BMC {
		bmc, err := m.connectBmc(ctx, hostBmcIP)
		if err != nil {
			slog.Error("Failed to create Redfish client for host during BFB power cycle; will retry",
				"dpu_bmc_ip_address", address, "host_bmc_ip_address", hostBmcIP, "post_install", postInstall, "error", err)
			return nil
		}
		return bmc
	}
	setPhase := func(next explorermodel.BfbPlatformPowercyclePhase) error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionBfbPlatformPowercycle(ctx, tx, address, hostBmcIP, next, postInstall,
				endpoint.PreingestionState.BfbTargetMac())
		})
	}

	switch phase {
	case explorermodel.BfbPhasePowerOff:
		mac, err := m.validateBfbTarget(ctx, endpoint, hostBmcIP)
		if err != nil || mac == nil {
			return err
		}
		bmc := connectHost()
		if bmc == nil {
			return nil
		}
		slog.Info("Powering off host during BFB power cycle", "dpu_bmc_ip_address", address, "host_bmc_ip_address", hostBmcIP, "post_install", postInstall)
		if m.metrics.instrumentPowerOp(opForceOff, func() error { return bmc.Power(ctx, bmcexplorer.PowerForceOff) }, log) != nil {
			return nil
		}
		return setPhase(explorermodel.BfbPhasePowerOn)

	case explorermodel.BfbPhasePowerOn:
		bmc := connectHost()
		if bmc == nil {
			return nil
		}
		slog.Info("Powering on host during BFB power cycle", "dpu_bmc_ip_address", address, "host_bmc_ip_address", hostBmcIP, "post_install", postInstall)
		if m.metrics.instrumentPowerOp(opOn, func() error { return bmc.Power(ctx, bmcexplorer.PowerOn) }, log) != nil {
			return nil
		}
		return setPhase(explorermodel.BfbPhaseWaitingForDpuBmc)

	default: // WaitingForDpuBmc
		if err := m.connector.ProbeRedfishEndpoint(ctx, address); err != nil {
			slog.Debug("DPU BMC not yet reachable after power cycle", "bmc_ip_address", address, "post_install", postInstall)
			return nil
		}
		if !postInstall {
			slog.Info("DPU BMC online after host power-cycle, starting BFB copy", "bmc_ip_address", address)
			return m.startBfbCopy(ctx, endpoint, hostBmcIP)
		}
		mac, err := m.validateBfbTarget(ctx, endpoint, hostBmcIP)
		if err != nil || mac == nil {
			return err
		}
		slog.Info("DPU BMC online after post-install power-cycle, completing preingestion", "bmc_ip_address", address)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			if err := exploredb.SetPreingestionComplete(ctx, tx, address); err != nil {
				return err
			}
			if err := exploredb.SetWaitingForExplorerRefresh(ctx, tx, address); err != nil {
				return err
			}
			return exploredb.SetPauseRemediation(ctx, tx, hostBmcIP, false)
		})
	}
}

// rustDebugOptMac is Rust's `{:?}` of an Option<MacAddress>.
func rustDebugOptMac(mac *nettype.MAC) string {
	if mac == nil {
		return "None"
	}
	return fmt.Sprintf("Some(MacAddress { bytes: [%d, %d, %d, %d, %d, %d] })", mac[0], mac[1], mac[2], mac[3], mac[4], mac[5])
}

// validateBfbTarget is validate_bfb_target: the DPU BMC MAC the recovery was
// started for must still own the endpoint's address. A mismatch fails the
// endpoint and returns nil.
func (m *Manager) validateBfbTarget(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, hostBmcIP netip.Addr) (*nettype.MAC, error) {
	expected := endpoint.PreingestionState.BfbTargetMac()
	var current *nettype.MAC
	mac, found, err := findInterfaceMacByIP(ctx, m.db, endpoint.Address)
	if err != nil {
		return nil, databaseError(err)
	}
	if found {
		current = &mac
	}
	if expected != nil && current != nil && *current == *expected {
		return expected, nil
	}

	reason := fmt.Sprintf("BFB recovery target identity is missing or changed: expected %s, found %s. "+
		"Re-run `site-explorer copy-bfb-to-dpu-rshim` to validate the target and retry.",
		rustDebugOptMac(expected), rustDebugOptMac(current))
	slog.Error("BFB recovery target validation failed", "bmc_ip_address", endpoint.Address, "reason", reason)
	return nil, m.withTxn(ctx, func(tx *sql.Tx) error {
		if err := exploredb.SetPreingestionFailed(ctx, tx, endpoint.Address, reason); err != nil {
			return err
		}
		return exploredb.SetPauseRemediation(ctx, tx, hostBmcIP, false)
	})
}

// startBfbCopy is start_bfb_copy: move to BfbCopyInProgress and copy the BFB
// to the DPU's rshim in the background.
func (m *Manager) startBfbCopy(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, hostBmcIP netip.Addr) error {
	address := endpoint.Address
	select {
	case m.bfbCopyLimiter <- struct{}{}:
	default:
		slog.Warn("deferring BFB copy, too many copies already active", "bmc_ip_address", address)
		return nil
	}
	release := func() { <-m.bfbCopyLimiter }

	dpuBmcMac, err := m.validateBfbTarget(ctx, endpoint, hostBmcIP)
	if err != nil || dpuBmcMac == nil {
		release()
		return err
	}
	if err := m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionBfbCopyInProgress(ctx, tx, address, hostBmcIP, dpuBmcMac)
	}); err != nil {
		release()
		return err
	}

	m.bfbCopyState.started(address)
	mac := *dpuBmcMac
	go func() {
		defer release()
		slog.Info("starting BFB copy to DPU rshim", "bmc_ip_address", address)
		started := time.Now()
		// The copy outlives the iteration that started it, as in Core.
		err := m.bfbCopier.CopyBfbToDpuRshim(context.Background(), netip.AddrPortFrom(address, 22), mac)
		if err == nil {
			if m.bfbCopyState.completed(address, bfbCopyResult{success: true}) {
				m.metrics.bfbCopyFinished(bfbOutcomeOK, time.Since(started), address, "")
			}
			return
		}
		if m.bfbCopyState.completed(address, bfbCopyResult{failure: err.Error()}) {
			m.metrics.bfbCopyFinished(bfbOutcomeError, time.Since(started), address, err.Error())
		}
	}()
	return nil
}

// inBfbCopyInProgress is in_bfb_copy_in_progress.
func (m *Manager) inBfbCopyInProgress(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, startedAt time.Time, hostBmcIP netip.Addr) error {
	address := endpoint.Address
	timeoutMins := int64(bfbCopyTimeout / time.Minute)
	elapsed := m.now().Sub(startedAt)
	elapsedMins := int64(elapsed / time.Minute)
	fail := func(reason string) error {
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionFailed(ctx, tx, address, reason)
		})
	}

	switch resolution, result := m.bfbCopyState.resolveOrTimeout(address, elapsedMins > timeoutMins); resolution {
	case bfbReady:
		if result.success {
			slog.Info("BFB copy completed, waiting for installation", "bmc_ip_address", address)
			return m.withTxn(ctx, func(tx *sql.Tx) error {
				return exploredb.SetPreingestionBfbInstallationWait(ctx, tx, address, hostBmcIP, endpoint.PreingestionState.BfbTargetMac())
			})
		}
		slog.Error("BFB copy failed", "bmc_ip_address", address, "error", result.failure)
		return fail(fmt.Sprintf("BFB copy failed: %s. Re-run `site-explorer copy-bfb-to-dpu-rshim` to retry.", result.failure))
	case bfbTimedOut:
		m.metrics.bfbCopyFinished(bfbOutcomeTimeout, max(elapsed, 0), address,
			fmt.Sprintf("BFB copy timed out after %d minutes (limit %d minutes)", elapsedMins, timeoutMins))
		return fail(fmt.Sprintf("BFB copy timed out after %d minutes. Re-run `site-explorer copy-bfb-to-dpu-rshim` to retry.", elapsedMins))
	case bfbUntracked:
		slog.Warn("detected orphaned BFB copy state, restarting copy", "bmc_ip_address", address)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionBfbRecoveryNeeded(ctx, tx, address, "Restarting after orphaned copy state detected",
				hostBmcIP, false, endpoint.PreingestionState.BfbTargetMac())
		})
	default:
		slog.Debug("BFB copy still in progress", "bmc_ip_address", address)
		return nil
	}
}

// inBfbInstallationWait is in_bfb_installation_wait.
func (m *Manager) inBfbInstallationWait(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, startedAt time.Time, hostBmcIP netip.Addr) error {
	address := endpoint.Address
	elapsedMins := int64(m.now().Sub(startedAt) / time.Minute)
	if elapsedMins > int64(bfbInstallationTimeout/time.Minute) {
		slog.Error("BFB installation timed out", "bmc_ip_address", address, "elapsed_minutes", elapsedMins)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionFailed(ctx, tx, address, fmt.Sprintf(
				"BFB installation timed out after %d minutes. Re-run `site-explorer copy-bfb-to-dpu-rshim` to retry.", elapsedMins))
		})
	}
	if elapsedMins < int64(bfbInstallationMinWait/time.Minute) {
		slog.Debug("BFB installation in progress, waiting before checking", "bmc_ip_address", address,
			"elapsed_minutes", elapsedMins, "minimum_wait_minutes", int64(bfbInstallationMinWait/time.Minute))
		return nil
	}

	dpuBmcMac, err := m.validateBfbTarget(ctx, endpoint, hostBmcIP)
	if err != nil || dpuBmcMac == nil {
		return err
	}
	if m.checkDpuConsoleInstallComplete(ctx, endpoint, *dpuBmcMac) {
		slog.Info("DPU installation complete, powercycling host", "bmc_ip_address", address)
		return m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionBfbPlatformPowercycle(ctx, tx, address, hostBmcIP,
				explorermodel.BfbPhasePowerOff, true, endpoint.PreingestionState.BfbTargetMac())
		})
	}
	slog.Debug("DPU console login not yet detected, waiting", "bmc_ip_address", address, "elapsed_minutes", elapsedMins)
	return nil
}

// checkDpuConsoleInstallComplete is check_dpu_console_install_complete.
func (m *Manager) checkDpuConsoleInstallComplete(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, dpuBmcMac nettype.MAC) bool {
	markers := []string{"login:", "Running bfb_post_install from bf.cfg", "total 100% complete"}
	address := endpoint.Address
	if m.credentials == nil {
		slog.Debug("no credential reader, skipping console check", "bmc_ip_address", address)
		return false
	}
	creds, err := m.credentials.GetCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: dpuBmcMac}})
	if err != nil {
		slog.Warn("failed to retrieve credentials for console check", "bmc_ip_address", address, "error", err)
		return false
	}
	if creds == nil {
		slog.Debug("no credentials found for console check", "bmc_ip_address", address)
		return false
	}
	found, err := m.bfbCopier.CheckConsoleForMarkers(ctx, netip.AddrPortFrom(address, 22), creds.Username, creds.Password, markers)
	if err != nil {
		slog.Debug("SSH console check failed", "bmc_ip_address", address, "error", err)
		return false
	}
	return found
}
