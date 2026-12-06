package machinecreator

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of `configure_host_dpus`, `configure_matched_dpus`, `update_dpu_mode`,
// `redfish_powercycle`, `DpuConfigStatus` and `classify_matched_dpu`
// (crates/site-explorer/src/lib.rs).

func sortedAddrs[V any](m map[netip.Addr]V) []netip.Addr {
	addrs := make([]netip.Addr, 0, len(m))
	for a := range m {
		addrs = append(addrs, a)
	}
	sort.Slice(addrs, func(i, j int) bool { return addrs[i].Less(addrs[j]) })
	return addrs
}

// dpuConfigStatus is `DpuConfigStatus`.
type dpuConfigStatus struct {
	// runningAsNicTotal counts matched DPUs confirmed running as a plain NIC.
	runningAsNicTotal int
	// configurationRequests counts successful mode-change requests that need
	// a host power cycle.
	configurationRequests int
	// runningAsDpu are the DPUs in DPU mode, attached to the host.
	runningAsDpu []explorermodel.ExploredDpu
}

// modeCheck is the `Option<SiteExplorerResult<bool>>` `classify_matched_dpu`
// takes: ok is the `Ok` value, err the `Err`.
type modeCheck struct {
	ok  bool
	err error
}

// isDpuInNicMode is `is_dpu_in_nic_mode`.
func isDpuInNicMode(dpuEp, hostEp *Endpoint) bool {
	mode := dpuEp.Report.BluefieldOperatingMode()
	nicMode := mode != nil && *mode == explorermodel.BlueFieldModeNic
	if nicMode {
		slog.Info("discovered bluefield in NIC mode attached to host",
			"dpu_bmc_ip_address", dpuEp.Address, "host_bmc_ip_address", hostEp.Address)
	}
	return nicMode
}

// recordMatchedDpu is `DpuConfigStatus::record_matched_dpu` with
// `classify_matched_dpu` inlined.
func (s *dpuConfigStatus) recordMatchedDpu(matched *MatchedDpu, hostEp *Endpoint, check modeCheck) {
	switch {
	case check.err != nil:
		// ModeCheckFailed: skip the DPU this cycle.
		matched.warnModeCheckFailed(check.err)
		return
	case !check.ok:
		// NeedsReconfig: `set_nic_mode` was issued.
		s.configurationRequests++
		return
	}
	dpuEp := matched.Endpoint
	// DPUs running as NICs are not attached as managed DPUs.
	if isDpuInNicMode(dpuEp, hostEp) {
		s.runningAsNicTotal++
		return
	}
	s.runningAsDpu = append(s.runningAsDpu, explorermodel.ExploredDpu{
		BmcIP:            dpuEp.Address,
		HostPfMacAddress: dpuEp.HostPfMacAddress,
		HostChassisID:    nil,
		Report:           dpuEp.Report,
	})
}

// Configurator applies the DPU policy to matched hosts (Rust
// `SiteExplorer::configure_host_dpus`).
type Configurator struct {
	// Pool is the database pool.
	Pool *sql.DB
	// Bmc issues the Redfish actions.
	Bmc BmcActions
	// ResetRateLimit is `config.reset_rate_limit`.
	ResetRateLimit time.Duration
	// OverrideTargetPort is `config.override_target_port`; nil means 443.
	OverrideTargetPort *uint16
}

func (c *Configurator) targetPort() uint16 {
	if c.OverrideTargetPort != nil {
		return *c.OverrideTargetPort
	}
	return 443
}

// findMachineInterfaceMacForIP is `find_machine_interface_for_ip` reduced to
// the interface's MAC, which is what the BMC client reads of it.
func (c *Configurator) findMachineInterfaceMacForIP(ctx context.Context, ip netip.Addr) (nettype.MAC, error) {
	iface, err := findInterfaceByIP(ctx, c.Pool, ip)
	if err != nil {
		return nettype.MAC{}, err
	}
	if iface == nil {
		return nettype.MAC{}, &NotFoundError{Kind: "machine_interface", ID: fmt.Sprintf("remote_ip=%s", ip)}
	}
	return iface.MAC, nil
}

// updateDpuMode is `update_dpu_mode`: send a mode-setting request when the
// DPU reports a different current mode. It returns false after a successful
// request, true when no request is sent (including an unknown current mode).
func (c *Configurator) updateDpuMode(ctx context.Context, matched *MatchedDpu, target explorermodel.BlueFieldOperatingMode, metrics *Metrics) (bool, error) {
	dpuEp := matched.Endpoint
	observed := dpuEp.Report.BluefieldOperatingMode()
	if observed == nil || *observed == target {
		if observed == nil {
			slog.Warn("Site explorer cannot determine this DPU's mode", "bmc_ip_address", dpuEp.Address)
		}
		return true, nil
	}

	slog.Warn("site explorer found a DPU with a mode that does not match the target; will try to reconfigure",
		"bmc_ip_address", dpuEp.Address, "observed", observed.String(), "target_operating_mode", target.String())
	metrics.signal(SignalModeMismatchFound)
	targetAddr := netip.AddrPortFrom(dpuEp.Address, c.targetPort())

	mac, err := c.findMachineInterfaceMacForIP(ctx, dpuEp.Address)
	if err != nil {
		return false, err
	}
	if err := c.Bmc.SetNicMode(ctx, targetAddr, mac, dpuEp.Report, target); err != nil {
		return false, &EndpointExplorationError{Action: "set_nic_mode", Err: err}
	}
	metrics.signal(SignalSetNicModeIssued)
	return false, nil
}

// configureMatchedDpus is `configure_matched_dpus`.
func (c *Configurator) configureMatchedDpus(ctx context.Context, hostEp *Endpoint, matchedDpus []MatchedDpu, metrics *Metrics) dpuConfigStatus {
	var status dpuConfigStatus
	for i := range matchedDpus {
		matched := &matchedDpus[i]
		// Only a successful mode-change request marks the host for reset.
		check := modeCheck{ok: true}
		if matched.TargetOperatingMode != nil {
			check.ok, check.err = c.updateDpuMode(ctx, matched, *matched.TargetOperatingMode, metrics)
		}
		status.recordMatchedDpu(matched, hostEp, check)
	}
	return status
}

// redfishPowercycle is `redfish_powercycle`: `PowerCycle`, falling back to
// the cold `ACPowercycle`, then stamp `last_redfish_powercycle`.
func (c *Configurator) redfishPowercycle(ctx context.Context, endpoint *Endpoint) error {
	control := func(action func(context.Context, netip.AddrPort, nettype.MAC, *explorermodel.EndpointExplorationReport) error) error {
		targetAddr := netip.AddrPortFrom(endpoint.Address, c.targetPort())
		mac, err := c.findMachineInterfaceMacForIP(ctx, endpoint.Address)
		if err != nil {
			return err
		}
		if err := action(ctx, targetAddr, mac, endpoint.Report); err != nil {
			return &EndpointExplorationError{Action: "redfish_power_control", Err: err}
		}
		return nil
	}
	if err := control(c.Bmc.PowerCycle); err != nil {
		slog.Warn("PowerCycle failed; falling back to ACPowercycle to apply the queued NIC mode change",
			"bmc_ip_address", endpoint.Address, "error", err)
		if err := control(c.Bmc.FullPowerCycle); err != nil {
			return err
		}
	}

	tx, err := c.Pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	if err := setLastRedfishPowercycle(ctx, tx, endpoint.Address); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfigureHostDpus is `configure_host_dpus`: apply the DPU policy and check
// whether host ingestion can proceed. ok is false on the reset and wait
// paths (Rust `None`); a host ready for ingestion may have no DPUs.
func (c *Configurator) ConfigureHostDpus(ctx context.Context, ep *Endpoint, matches HostDpuMatches, policy HostDpuPolicy, metrics *Metrics) (dpus []explorermodel.ExploredDpu, ok bool) {
	status := c.configureMatchedDpus(ctx, ep, matches.MatchedDpus, metrics)

	if status.configurationRequests > 0 {
		// A queued `set_nic_mode` only takes effect after a host power
		// cycle, throttled by `reset_rate_limit`.
		var last time.Time // `unwrap_or_default()`: the Unix epoch
		if ep.LastRedfishPowercycle != nil {
			last = *ep.LastRedfishPowercycle
		} else {
			last = time.Unix(0, 0)
		}
		sincePowercycle := time.Since(last)
		if sincePowercycle > c.ResetRateLimit {
			slog.Warn("power cycling host to apply nic mode change for its incorrectly configured DPUs",
				"bmc_ip_address", ep.Address, "time_since_redfish_powercycle", sincePowercycle)
			metrics.signal(SignalResetRequested)
			if err := c.redfishPowercycle(ctx, ep); err != nil {
				slog.Warn("site explorer failed to power cycle host to apply DPU mode changes; a manual power cycle may be required",
					"bmc_ip_address", ep.Address, "error", err)
				metrics.blocker(BlockerManualPowerCycleRequired)
			}
		} else {
			// Power-cycled within the rate limit and the DPUs still are not
			// in the target mode: keep the pairing blocker standing.
			metrics.blocker(BlockerManualPowerCycleRequired)
		}
		return nil, false
	}

	// All matched DPUs must be ready, and their count must cover the host's
	// reported slots and all configured serials, including NIC-mode devices.
	if len(status.runningAsDpu)+status.runningAsNicTotal != matches.ExpectedTotal {
		slog.Warn("cannot identify managed host because the site explorer has not discovered all attached DPUs",
			"bmc_ip_address", ep.Address,
			"discovered_dpu_count", len(status.runningAsDpu),
			"expected_managed_dpu_count", max(matches.ExpectedTotal-status.runningAsNicTotal, 0),
			"all_dpus_configured_properly_in_host", status.configurationRequests == 0)
		return nil, false
	}

	if len(status.runningAsDpu) == 0 && policy.ExpectsManagedDpus() {
		// No DPUs remain available for management while the effective
		// policy is Manage: skip ingestion this cycle.
		slog.Warn("cannot identify managed host: site explorer found no DPUs available for management while the effective DPU policy is `Manage`; use `dpu_policy = \"nic\"` for installed BlueFields that should run as NICs, or `dpu_policy = \"ignore\"` for a host with no usable DPU hardware",
			"bmc_ip_address", ep.Address, "host_dpu_policy", policy.String())
		metrics.blocker(BlockerNoDpuReportedByHost)
		return nil, false
	}

	if status.runningAsDpu == nil {
		status.runningAsDpu = []explorermodel.ExploredDpu{}
	}
	return status.runningAsDpu, true
}
