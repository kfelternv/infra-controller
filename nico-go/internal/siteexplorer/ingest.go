package siteexplorer

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// expectedVikingCpldmb0Version is the CPLDMB_0 version a Viking must report
// before it is ingested.
const expectedVikingCpldmb0Version = "0.2.1.9"

// hostIngestDecision is Rust's `HostIngestDecision`: ingest the host, or
// skip it, optionally with the pairing blocker to count.
type hostIngestDecision struct {
	ingest  bool
	blocker PairingBlockerReason
}

func skipHost(blocker PairingBlockerReason) hostIngestDecision {
	return hostIngestDecision{blocker: blocker}
}

// identifyMachinesToIngest is `SiteExplorer::identify_machines_to_ingest`.
// It returns the DPU endpoints and the host endpoints the site explorer will
// try to ingest, both by BMC address, and the BMC addresses that already
// belong to an ingested machine.
func (s *SiteExplorer) identifyMachinesToIngest(
	ctx context.Context,
	metrics *Metrics,
	index *ExploredEndpointIndex,
	runCtx *runContext,
	refreshedThisRun map[netip.Addr]struct{},
) (exploredDpus, exploredHosts map[netip.Addr]*explorermodel.ExploredEndpoint, alreadyIngestedBmcIPs map[netip.Addr]struct{}, err error) {
	// The endpoint list is reloaded even though it was just regenerated: the
	// manipulations in the previous step are complicated enough.
	exploredEndpoints, err := exploredb.FindAllPreingestionComplete(ctx, s.db)
	if err != nil {
		return nil, nil, nil, DatabaseError(err)
	}

	// Ingested BMC IPs are read once for the whole loop and for
	// `create_machines` rather than per endpoint. The iteration work lock
	// makes site-explorer the only writer that ingests machines, so the
	// snapshot stays exact until `create_machines` starts creating.
	alreadyIngestedBmcIPs, err = exploredb.FindAllIngestedBmcIPs(ctx, s.db)
	if err != nil {
		return nil, nil, nil, DatabaseError(err)
	}

	exploredDpus = map[netip.Addr]*explorermodel.ExploredEndpoint{}
	exploredHosts = map[netip.Addr]*explorermodel.ExploredEndpoint{}
	var hostEndpoints []*explorermodel.ExploredEndpoint
	for i := range exploredEndpoints {
		ep := &exploredEndpoints[i]
		if bmcInterface := index.UnderlayInterface(ep.Address); bmcInterface != nil {
			if _, suppressed := runCtx.suppressedBmcMacs[bmcInterface.MacAddress]; suppressed {
				slog.Info("Skipping ingestion of acknowledged suppressed BMC",
					"bmc_ip_address", ep.Address.String(), "bmc_mac_address", bmcInterface.MacAddress.String())
				continue
			}
		}

		if ep.Report.EndpointType != explorermodel.EndpointTypeBmc {
			continue
		}
		if ep.Report.IsPowerShelf() {
			continue
		}
		if ep.Report.IsSwitch() {
			continue
		}

		if ep.Report.IsDpu() {
			if s.canIngestDpuEndpoint(metrics, ep, alreadyIngestedBmcIPs) {
				exploredDpus[ep.Address] = ep
			}
		} else {
			hostEndpoints = append(hostEndpoints, ep)
		}
	}

	// One lookup serves every uningested host, and the live checks run
	// `concurrent_explorations` wide, as the probes do. Each task owns its
	// endpoint and returns a decision; the metrics are applied after the
	// join, so nothing is shared across tasks.
	uningestedHostIPs := []netip.Addr{}
	for _, ep := range hostEndpoints {
		if _, ingested := alreadyIngestedBmcIPs[ep.Address]; !ingested {
			uningestedHostIPs = append(uningestedHostIPs, ep.Address)
		}
	}
	// A failed lookup leaves every interface unknown: the checks below then
	// skip the live reads.
	hostInterfaces, err := findMachineInterfacesByIPs(ctx, s.db, uningestedHostIPs)
	if err != nil {
		slog.Warn("Site Explorer could not look up the machine interfaces of the uningested hosts",
			"error", err, "uningested_host_count", len(uningestedHostIPs))
		hostInterfaces = map[netip.Addr]*MachineInterface{}
	}

	concurrencyLimiter := make(chan struct{}, explorationConcurrency(s.config.ConcurrentExplorations))
	decisions := make([]hostIngestDecision, len(hostEndpoints))
	decisionErrs := make([]error, len(hostEndpoints))
	var wg sync.WaitGroup
	for i, ep := range hostEndpoints {
		wg.Add(1)
		go func(i int, ep *explorermodel.ExploredEndpoint) {
			defer wg.Done()
			concurrencyLimiter <- struct{}{}
			defer func() { <-concurrencyLimiter }()
			decisions[i], decisionErrs[i] = s.canIngestHostEndpoint(ctx, ep, alreadyIngestedBmcIPs, hostInterfaces[ep.Address], refreshedThisRun)
		}(i, ep)
	}
	// Drain every task before reporting an error, so no check keeps running
	// once the phase has returned.
	wg.Wait()
	for i, ep := range hostEndpoints {
		if decisionErrs[i] != nil {
			return nil, nil, nil, decisionErrs[i]
		}
		switch {
		case decisions[i].ingest:
			exploredHosts[ep.Address] = ep
		case decisions[i].blocker != "":
			metrics.IncrementHostDpuPairingBlocker(decisions[i].blocker)
		}
	}

	return exploredDpus, exploredHosts, alreadyIngestedBmcIPs, nil
}

// canIngestDpuEndpoint is `SiteExplorer::can_ingest_dpu_endpoint`: whether
// the site explorer should continue ingesting a DPU endpoint. It is always
// true for a DPU that has already been ingested.
func (s *SiteExplorer) canIngestDpuEndpoint(metrics *Metrics, dpuEndpoint *explorermodel.ExploredEndpoint, alreadyIngestedBmcIPs map[netip.Addr]struct{}) bool {
	if _, ingested := alreadyIngestedBmcIPs[dpuEndpoint.Address]; ingested {
		return true
	}

	mode := dpuEndpoint.Report.BluefieldOperatingMode()
	switch {
	case mode != nil && *mode == explorermodel.BlueFieldModeNic:
		// DPUs in NIC mode do not have full redfish functionality: the base
		// GUID cannot be retrieved, and they expose no pf0 interface to the
		// host, so the next check is skipped.
		slog.Info("Site explorer found an uningested DPU in NIC mode", "bmc_ip_address", dpuEndpoint.Address.String())
		return true
	case mode != nil:
	default:
		if _, hasSerial := dpuEndpoint.Report.DpuPairingSerialNumber(); hasSerial {
			slog.Warn("Site explorer found an uningested DPU without a Redfish DPU/NIC mode; continuing because it has a host-pairing serial",
				"bmc_ip_address", dpuEndpoint.Address.String())
		} else {
			slog.Error("Site explorer found an uningested DPU without being able to determine if it is in NIC mode",
				"bmc_ip_address", dpuEndpoint.Address.String())
			metrics.IncrementHostDpuPairingBlocker(BlockerDpuNicModeUnknown)
			return false
		}
	}

	// This is a BlueField that should be pairable as a managed DPU. BF4 may
	// not report mode, so host pairing and the PF MAC check decide whether
	// it can continue.
	if _, err := FindHostPfMacAddress(dpuEndpoint); err != nil {
		slog.Error("Site explorer found an uningested DPU: failed to find the MAC address of the pf0 interface that the DPU exposes to the host",
			"error", err, "bmc_ip_address", dpuEndpoint.Address.String())
		metrics.IncrementHostDpuPairingBlocker(BlockerDpuPf0MacMissing)
		return false
	}
	return true
}

// canIngestHostEndpoint is `SiteExplorer::can_ingest_host_endpoint`: whether
// the site explorer should proceed with ingesting a host endpoint. It always
// decides to ingest a host that has already been ingested.
//
// A host that is not on is powered on and skipped. A Lenovo without infinite
// boot gets machine setup and a restart and is skipped. iface is the BMC's
// machine interface, nil when it could not be found; refreshedThisRun holds
// the endpoints whose stored report is from this iteration.
func (s *SiteExplorer) canIngestHostEndpoint(
	ctx context.Context,
	hostEndpoint *explorermodel.ExploredEndpoint,
	alreadyIngestedBmcIPs map[netip.Addr]struct{},
	iface *MachineInterface,
	refreshedThisRun map[netip.Addr]struct{},
) (hostIngestDecision, error) {
	if _, ingested := alreadyIngestedBmcIPs[hostEndpoint.Address]; ingested {
		return hostIngestDecision{ingest: true}, nil
	}

	address := hostEndpoint.Address.String()
	bmcTargetAddr := netip.AddrPortFrom(hostEndpoint.Address, s.config.targetPort())
	if len(hostEndpoint.Report.Systems) == 0 {
		slog.Warn("Site Explorer could not find the system report for a host", "bmc_ip_address", address)
		return skipHost(BlockerHostSystemReportMissing), nil
	}
	system := &hostEndpoint.Report.Systems[0]

	// If we are explicitly forbidden from powering on in the
	// expected_machines, then don't do it.
	if hostEndpoint.PauseIngestionAndPoweron {
		slog.Warn("Host is configured to pause on ingestion", "bmc_ip_address", address)
		return skipHost(""), nil
	}

	ingestHost := true
	if iface == nil {
		slog.Warn("Site Explorer could not find machine interface for host endpoint", "bmc_ip_address", address)
	}

	// The stored `systems[].power_state` is current when this endpoint's
	// probe produced a report in this iteration. Otherwise it may be stale,
	// so prefer a live Redfish power state check for uningested hosts. The
	// exceptions are auth/lockout and unreachable failures, where another
	// live read is either unsafe or very unlikely to help. No fresh state
	// means there is no trustworthy reading: the stored state is used for
	// remediation decisions only and ingestion is deferred to a later run.
	var freshPowerState *explorermodel.PowerState
	if _, refreshed := refreshedThisRun[hostEndpoint.Address]; refreshed {
		state := system.PowerState
		freshPowerState = &state
	} else if lastErr := hostEndpoint.Report.LastExplorationError; lastErr != nil && (lastErr.IsUnauthorized() || lastErr.IsUnreachable()) {
		// No live read.
	} else if iface != nil {
		if live, err := s.bmcClient.RedfishGetPowerState(ctx, bmcTargetAddr, iface, &hostEndpoint.Report); err == nil {
			state := sitePowerState(live)
			freshPowerState = &state
		}
	}

	effectivePowerState := system.PowerState
	if freshPowerState != nil {
		effectivePowerState = *freshPowerState
	} else {
		ingestHost = false
	}

	if effectivePowerState != explorermodel.PowerStateOn {
		ingestHost = false

		if hostEndpoint.PauseRemediation {
			slog.Info("Site Explorer found an uningested host that is off, but remediation is paused — skipping power-on",
				"bmc_ip_address", address)
		} else if freshPowerState != nil {
			slog.Warn("Site Explorer found an uningested host that isn't on",
				"bmc_ip_address", address, "power_state", effectivePowerState.String())
			if iface != nil {
				if err := s.bmcClient.RedfishPowerControl(ctx, bmcTargetAddr, iface, &hostEndpoint.Report, ResetOn); err != nil {
					slog.Error("Site Explorer failed to turn on host through redfish",
						"bmc_ip_address", address, "error", err.Error())
				}
			}
		}
	}

	vendor := explorermodel.BMCVendorUnknown
	if hostEndpoint.Report.Vendor != nil {
		vendor = *hostEndpoint.Report.Vendor
	}

	if vendor == explorermodel.BMCVendorNvidia {
		if len(hostEndpoint.Report.Managers) == 0 {
			slog.Warn("Site Explorer could not find the manager report for an NVIDIA host", "bmc_ip_address", address)
			return skipHost(""), nil
		}
		manager := &hostEndpoint.Report.Managers[0]

		// Viking
		if system.ID == "DGX" && manager.ID == "BMC" {
			for i := range hostEndpoint.Report.Service {
				service := &hostEndpoint.Report.Service[i]
				var cpldmb0 *explorermodel.Inventory
				for j := range service.Inventories {
					if service.Inventories[j].ID == "CPLDMB_0" {
						cpldmb0 = &service.Inventories[j]
						break
					}
				}
				if cpldmb0 == nil {
					slog.Warn("Site Explorer could not find the CPLDMB_0 inventory for a Viking", "bmc_ip_address", address)
					return skipHost(BlockerVikingCpldVersionIssue), nil
				}
				currentVersion := ""
				if cpldmb0.Version != nil {
					currentVersion = *cpldmb0.Version
				}
				equal, comparable := versionsEqual(currentVersion, expectedVikingCpldmb0Version)
				if !comparable {
					slog.Warn("Site Explorer found a Viking with a CPLDMB_0 version and could not compare it to the current CPLDMB_0 version",
						"bmc_ip_address", address,
						"current_cpldmb_0_version", currentVersion,
						"expected_cpldmb_0_version", expectedVikingCpldmb0Version)
					return skipHost(BlockerVikingCpldVersionIssue), nil
				}
				if !equal {
					slog.Warn("Site Explorer found a Viking whose CPLDMB_0 version does not match the expected version. A DC power cycle may be needed",
						"bmc_ip_address", address,
						"current_cpldmb_0_version", currentVersion,
						"expected_cpldmb_0_version", expectedVikingCpldmb0Version)
					return skipHost(BlockerVikingCpldVersionIssue), nil
				}
			}
		}
	}

	if vendor == explorermodel.BMCVendorLenovo &&
		system.Attributes.IsInfiniteBootEnabled != nil && !*system.Attributes.IsInfiniteBootEnabled {
		slog.Warn("Site Explorer found an uningested Lenovo without infinite boot enabled",
			"bmc_ip_address", address, "system_report", fmt.Sprintf("%+v", system.Attributes))

		if iface == nil {
			return hostIngestDecision{}, NotFoundError("machine_interface", fmt.Sprintf("remote_ip=%s", hostEndpoint.Address))
		}

		if err := s.bmcClient.MachineSetup(ctx, bmcTargetAddr, iface, &hostEndpoint.Report); err != nil {
			slog.Error("Site explorer failed to run machine setup against Lenovo",
				"bmc_ip_address", address, "error", err.Error())
		}
		if err := s.bmcClient.RedfishPowerControl(ctx, bmcTargetAddr, iface, &hostEndpoint.Report, ResetForceRestart); err != nil {
			slog.Error("Site explorer failed to restart Lenovo after running machine setup",
				"bmc_ip_address", address, "error", err.Error())
		}

		ingestHost = false
	}

	if ingestHost {
		return hostIngestDecision{ingest: true}, nil
	}
	return skipHost(""), nil
}
