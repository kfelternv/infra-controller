package siteexplorer

import (
	"context"
	"database/sql"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// enrichEndpointExplorationReport is `enrich_endpoint_exploration_report`:
// fills in what the crawl leaves to the site explorer (the machine or power
// shelf ID, the model, the firmware versions and the legacy position
// fields).
func enrichEndpointExplorationReport(report *explorermodel.EndpointExplorationReport, fw FirmwareSnapshot) {
	if report.IsPowerShelf() {
		slog.Info("Generating PowerShelfId for power shelf")
		if _, err := report.GeneratePowerShelfID(); err != nil {
			slog.Error("Can not generate PowerShelfId for explored power shelf endpoint", "error", err)
		}
		report.Versions = map[explorermodel.FirmwareComponentType]string{}
		return
	}
	if !report.IsSwitch() {
		if _, err := report.GenerateMachineID(false); err != nil {
			slog.Error("Can not generate MachineId for explored endpoint", "error", err)
		}
	}
	if model, ok := report.ModelName(); ok {
		report.Model = &model
	} else {
		report.Model = nil
	}
	if found, componentsWithoutVersion := fw.ParseVersions(report); found {
		if len(componentsWithoutVersion) > 0 {
			slog.Debug("Can not find firmware version for component(s)", "components", componentsWithoutVersion)
		}
	} else {
		// It's possible that we knew about this host type before but do not
		// now, so make sure we do not keep stale data.
		report.Versions = map[explorermodel.FirmwareComponentType]string{}
		slog.Debug("Can not find firmware info", "vendor", report.Vendor, "model", report.Model)
	}
	// Persist cached position fields so older versions can read reports
	// after rollback.
	report.ParsePositionInfo()
}

// topologyFirmwareVersions is `topology_firmware_versions`: the BMC and BIOS
// versions to store in the machine topology. Configured versions win over
// the ones observed from Redfish; both are required.
func topologyFirmwareVersions(report *explorermodel.EndpointExplorationReport) (bmcVersion, biosVersion string, ok bool) {
	pick := func(component explorermodel.FirmwareComponentType, observed func() (string, bool)) (string, bool) {
		if v, has := report.Versions[component]; has {
			if v = strings.TrimSpace(v); v != "" {
				return v, true
			}
		}
		return observed()
	}
	if bmcVersion, ok = pick(explorermodel.FirmwareBmc, report.ObservedHostBMCVersion); !ok {
		return "", "", false
	}
	if biosVersion, ok = pick(explorermodel.FirmwareUefi, report.ObservedHostBIOSVersion); !ok {
		return "", "", false
	}
	return bmcVersion, biosVersion, true
}

// probeFailure is Rust's `EndpointProbeFailure`.
type probeFailure struct {
	err     *explorermodel.EndpointExplorationError
	latency time.Duration
}

// report is `From<EndpointProbeFailure> for EndpointExplorationReport`.
func (f *probeFailure) report() explorermodel.EndpointExplorationReport {
	report := explorermodel.NewReportWithError(f.err)
	latency := explorermodel.DurationFrom(f.latency)
	report.LastExplorationLatency = &latency
	return report
}

// probeResult is Rust's `EndpointExplorationTaskResult`: exactly one of
// report and failure is set.
type probeResult struct {
	endpoint           Endpoint
	report             *explorermodel.EndpointExplorationReport
	failure            *probeFailure
	redfishExplore     time.Duration
	failureContextLoad *time.Duration
}

// tryExploreEndpoint is `EndpointExplorationService::try_explore_endpoint`.
// claimed is false when the endpoint is already being explored; otherwise
// release must be called once the result has been handled.
func (s *SiteExplorer) tryExploreEndpoint(
	ctx context.Context,
	address netip.AddrPort,
	iface *MachineInterface,
	expected *ExpectedEntity,
	lastExplorationError *explorermodel.EndpointExplorationError,
	bootInterface *explorermodel.MachineBootInterfaceTarget,
	loadSiteWideBmcPassword bmcexplorer.SiteWideBmcPasswordLoader,
) (report *explorermodel.EndpointExplorationReport, explorationErr *explorermodel.EndpointExplorationError, redfishExplore time.Duration, release func(), claimed bool) {
	release, claimed = s.locks.tryClaim(address.Addr())
	if !claimed {
		return nil, nil, 0, nil, false
	}

	started := time.Now()
	report, explorationErr = s.endpointExplorer.ExploreEndpoint(ctx, bmcexplorer.Request{
		BMCAddress:              address,
		BMCMAC:                  iface.MacAddress,
		Expected:                expected.BmcCredentials(),
		LastExplorationError:    lastExplorationError,
		BootInterface:           bootInterface,
		LoadSiteWideBmcPassword: loadSiteWideBmcPassword,
	})
	redfishExplore = time.Since(started)
	if explorationErr != nil && explorationErr.Type == explorermodel.ErrTypeConnectionTimeout {
		// Do not write through to the explorer's error value.
		counted := *explorationErr
		counted.ConsecutiveCount = 1
		if lastExplorationError != nil && lastExplorationError.Type == explorermodel.ErrTypeConnectionTimeout {
			previous := lastExplorationError.ConsecutiveCount
			if previous == ^uint32(0) {
				counted.ConsecutiveCount = previous
			} else {
				counted.ConsecutiveCount = previous + 1
			}
		}
		explorationErr = &counted
	}
	return report, explorationErr, redfishExplore, release, true
}

// probeEndpoint is `EndpointExplorationService::probe_endpoint`. It returns
// nil when the endpoint is already being explored.
func (s *SiteExplorer) probeEndpoint(
	ctx context.Context,
	endpoint Endpoint,
	concurrencyLimiter chan struct{},
	fw FirmwareSnapshot,
	sitewideBmcPassword bmcexplorer.SiteWideBmcPassword,
) *probeResult {
	start := time.Now()

	concurrencyLimiter <- struct{}{}
	defer func() { <-concurrencyLimiter }()

	var lastExplorationError *explorermodel.EndpointExplorationError
	var bootInterface *explorermodel.MachineBootInterfaceTarget
	if endpoint.LastExplored != nil {
		lastExplorationError = endpoint.LastExplored.Report.LastExplorationError
		bootInterface = endpoint.LastExplored.BootInterfaceTarget()
	}
	report, explorationErr, redfishExplore, release, claimed := s.tryExploreEndpoint(ctx,
		endpoint.Target, endpoint.Interface, endpoint.Expected, lastExplorationError, bootInterface,
		func(context.Context) (bmcexplorer.SiteWideBmcPassword, *explorermodel.EndpointExplorationError) {
			return sitewideBmcPassword, nil
		})
	if !claimed {
		slog.Info("Skipping periodic endpoint exploration; endpoint already in progress",
			"bmc_ip_address", endpoint.Target.Addr().String())
		return nil
	}
	defer release()

	result := &probeResult{endpoint: endpoint, redfishExplore: redfishExplore}
	if explorationErr == nil {
		enrichEndpointExplorationReport(report, fw)
		latency := explorermodel.DurationFrom(time.Since(start))
		report.LastExplorationLatency = &latency
		result.report = report
		return result
	}

	// Rust loads the machine's controller state here for the log line
	// (`get_machine_state_by_bmc_ip`). The managed host state model is not
	// ported, so only the owning machine's ID is looked up and logged.
	failureContextLoadStart := time.Now()
	machineID, _ := findMachineIDByBmcIP(ctx, s.db, endpoint.Target.Addr())
	failureContextLoad := time.Since(failureContextLoadStart)
	result.failureContextLoad = &failureContextLoad
	attrs := []any{
		"endpoint", endpoint.Target.String(),
		"error", explorationErr.Error(),
		"error_code", explorationErr.OperatorErrorCode(),
	}
	if mitigation, ok := explorationErr.OperatorMitigation(); ok {
		attrs = append(attrs, "mitigation", mitigation)
	}
	if machineID != nil {
		attrs = append(attrs, "machine_id", *machineID)
	}
	slog.Info("Failed to explore endpoint", attrs...)
	result.failure = &probeFailure{err: explorationErr, latency: time.Since(start)}
	return result
}

// recordDeferred is `suppression::record_deferred` for a periodic candidate:
// an exploration skipped because DPF provisioning suppresses the BMC.
func (s *SiteExplorer) recordDeferred(bmcIP netip.Addr) {
	s.metricHolder.dpfExplorationsDeferred.Add(1, statecontroller.KV("request", "periodic"))
	slog.Info("Exploration paused during DPU provisioning; resumes automatically when all Site Explorer suppressions are cleared",
		"request", "periodic", "bmc_ip", bmcIP.String())
}

// recordAttesters is `attester_inventory::record`.
func (s *SiteExplorer) recordAttesters(ctx context.Context, q exploredb.Querier, report *explorermodel.EndpointExplorationReport) error {
	if report.HardwareClass == nil {
		return nil
	}
	attesters, ok := report.AttesterSet()
	if !ok {
		return nil
	}
	isNew, err := recordHardwareClassAttesters(ctx, q, *report.HardwareClass, attesters)
	if err != nil {
		return err
	}
	if isNew {
		s.metricHolder.attesterSets.Add(1)
		slog.Warn("new attester set recorded for a hardware class",
			"hardware_class", *report.HardwareClass,
			"attester_digest", attesters.Digest,
			"attester_ids", strings.Join(attesters.IDs, ","))
	}
	return nil
}

// The savepoint statements sqlx issues for a nested transaction
// (`Transaction::begin_inner`), its commit and its rollback.
const (
	savepointBegin    = "SAVEPOINT _sqlx_savepoint_1"
	savepointRelease  = "RELEASE SAVEPOINT _sqlx_savepoint_1"
	savepointRollback = "ROLLBACK TO SAVEPOINT _sqlx_savepoint_1"
)

func execSavepoint(ctx context.Context, tx *sql.Tx, statement string) error {
	if _, err := tx.ExecContext(ctx, statement); err != nil {
		return DatabaseError(err)
	}
	return nil
}

type redfishErrorToRemediate struct {
	err      *explorermodel.EndpointExplorationError
	endpoint Endpoint
}

// preallocate is the reservation pass at the start of
// `update_explored_endpoints`: the Fixed addresses expected machines,
// switches and power shelves declare.
func (s *SiteExplorer) preallocate(ctx context.Context, metrics *Metrics, runCtx *runContext,
	machines []ExpectedMachine, switches []ExpectedSwitch, powerShelves []ExpectedPowerShelf,
	skuDeviceTypes map[string]*string) {
	window := s.config.RetainedBootInterfaceWindow
	unported := 0

	// tryApplyExpectedInterface is the two early returns of
	// `try_apply_expected_interface`; the rest is the Preallocator's.
	tryApplyExpectedInterface := func(machine *ExpectedMachine, iface *ExpectedInterface) {
		if iface.MacAddress == nil {
			return
		}
		if iface.ResolvedIPAllocation() != AllocFixed {
			return
		}
		if s.preallocator == nil {
			unported++
			return
		}
		s.preallocator.TryApplyExpectedInterface(ctx, machine, iface, window)
	}
	tryPreallocateOne := func(mac nettype.MAC, ip netip.Addr, interfaceType, kind string) {
		if s.preallocator == nil {
			unported++
			return
		}
		s.preallocator.TryPreallocateOne(ctx, mac, ip, interfaceType, kind, window)
	}

	// Record Expected Machine metrics and create initial Fixed reservations.
	// DHCP inserts Retained allocations as `Static`; later inventory passes
	// leave existing allocation types unchanged.
	for i := range machines {
		machine := &machines[i]
		var deviceType *string
		if machine.SkuID != nil {
			deviceType = skuDeviceTypes[*machine.SkuID]
		}
		metrics.IncrementExpectedMachinesSkuCount(machine.SkuID, deviceType)

		if _, suppressed := runCtx.suppressedBmcMacs[machine.BmcMacAddress]; suppressed {
			slog.Info("Skipping network reservation preallocation for suppressed expected machine",
				"bmc_mac_address", machine.BmcMacAddress.String())
			continue
		}

		// Compatibility columns may be the only Host BMC configuration on
		// rows created before the nested role existed. Resolve that one
		// declaration in memory, then skip any stored entry at the BMC
		// identity so Site Explorer applies its policy exactly once.
		hostBmc := machine.EffectiveHostBmc()
		tryApplyExpectedInterface(machine, &hostBmc)
		for j := range machine.Interfaces {
			nic := &machine.Interfaces[j]
			if nic.Role == RoleDpuLoopback || (nic.MacAddress != nil && *nic.MacAddress == machine.BmcMacAddress) {
				continue
			}
			tryApplyExpectedInterface(machine, nic)
		}
	}

	for i := range switches {
		sw := &switches[i]
		if _, suppressed := runCtx.suppressedBmcMacs[sw.BmcMacAddress]; suppressed {
			slog.Info("Skipping network reservation preallocation for suppressed expected switch",
				"bmc_mac_address", sw.BmcMacAddress.String())
			continue
		}
		if sw.BmcIPAddress != nil {
			tryPreallocateOne(sw.BmcMacAddress, *sw.BmcIPAddress, InterfaceTypeBmc, "expected_switch BMC")
		}
		// NVOS static IP: handler-side validation pairs `nvos_ip_address`
		// with exactly one `nvos_interfaces` entry. Re-check here, with the
		// failure case being a log and skip for this pass.
		if sw.NvosIPAddress != nil {
			if macs := sw.NvosMacAddresses(); len(macs) == 1 {
				tryPreallocateOne(macs[0], *sw.NvosIPAddress, InterfaceTypeData, "expected_switch NVOS")
			} else {
				slog.Warn("Skipping NVOS preallocation: nvos_ip_address requires exactly one nvos_interfaces entry",
					"bmc_mac_address", sw.BmcMacAddress.String(),
					"nvos_ip_address", sw.NvosIPAddress.String(),
					"nvos_mac_address_count", len(macs))
			}
		}
	}

	for i := range powerShelves {
		shelf := &powerShelves[i]
		if _, suppressed := runCtx.suppressedBmcMacs[shelf.BmcMacAddress]; suppressed {
			slog.Info("Skipping network reservation preallocation for suppressed expected power shelf",
				"bmc_mac_address", shelf.BmcMacAddress.String())
			continue
		}
		if shelf.BmcIPAddress != nil {
			tryPreallocateOne(shelf.BmcMacAddress, *shelf.BmcIPAddress, InterfaceTypeBmc, "expected_power_shelf BMC")
		}
	}

	if unported > 0 {
		slog.Warn("Site Explorer has no Preallocator: Fixed address preallocation is not ported "+
			"(try_apply_expected_interface, try_preallocate_one); the declared reservations were not created",
			"skipped_reservations", unported)
	}
}

// updateExploredEndpoints is `SiteExplorer::update_explored_endpoints`: it
// plans which endpoints to probe, probes them, and persists the outcome. It
// returns the endpoint index and the addresses explored in this run.
func (s *SiteExplorer) updateExploredEndpoints(
	ctx context.Context,
	metrics *Metrics,
	runCtx *runContext,
	sitewideBmcPassword bmcexplorer.SiteWideBmcPassword,
) (*ExploredEndpointIndex, *exploredThisRun, error) {
	loadStart := time.Now()

	underlaySegments, err := listSegmentIDs(ctx, s.db, segmentTypeUnderlay)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	// A BMC that shares the host network is preallocated on a HostInband
	// segment so scan those too, but only for BMC interfaces. The host
	// in-band NIC also DHCPs onto a HostInband segment with no machine_id
	// and must never be treated as a Redfish endpoint.
	hostInbandSegments, err := listSegmentIDs(ctx, s.db, segmentTypeHostInband)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	exploredEndpoints, err := exploredb.FindAll(ctx, s.db)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	expectedSwitches, err := findAllExpectedSwitches(ctx, s.db)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	expectedMachines, err := findAllExpectedMachines(ctx, s.db)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	expectedPowerShelves, err := findAllExpectedPowerShelves(ctx, s.db)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}

	// Load SKU information for expected machines to record metrics.
	var skuIDs []string
	for i := range expectedMachines {
		if id := expectedMachines[i].SkuID; id != nil {
			skuIDs = append(skuIDs, *id)
		}
	}
	skuDeviceTypes, err := findSkuDeviceTypes(ctx, s.db, skuIDs)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}

	metrics.RecordPhaseLatency("update_explored_endpoints_load", time.Since(loadStart))

	metrics.RecordUpdateExploredEndpointsCount("explored_endpoints_loaded", len(exploredEndpoints))
	metrics.RecordUpdateExploredEndpointsCount("expected_switches", len(expectedSwitches))
	metrics.RecordUpdateExploredEndpointsCount("expected_machines", len(expectedMachines))
	metrics.RecordUpdateExploredEndpointsCount("expected_power_shelves", len(expectedPowerShelves))

	preallocateStart := time.Now()
	s.preallocate(ctx, metrics, runCtx, expectedMachines, expectedSwitches, expectedPowerShelves, skuDeviceTypes)
	metrics.RecordPhaseLatency("update_explored_endpoints_preallocate", time.Since(preallocateStart))

	expectedCount := len(expectedMachines)
	expectedHostBmcMacs := map[nettype.MAC]struct{}{}
	expectedBmcMacs := map[nettype.MAC]struct{}{}
	for i := range expectedMachines {
		machine := &expectedMachines[i]
		expectedHostBmcMacs[machine.BmcMacAddress] = struct{}{}
		expectedBmcMacs[machine.BmcMacAddress] = struct{}{}
		// A DpuBmc interface is the Redfish endpoint of a DPU declared on
		// its host.
		for j := range machine.Interfaces {
			if nic := &machine.Interfaces[j]; nic.Role == RoleDpuBmc && nic.MacAddress != nil {
				expectedBmcMacs[*nic.MacAddress] = struct{}{}
			}
		}
	}
	for i := range expectedSwitches {
		expectedBmcMacs[expectedSwitches[i].BmcMacAddress] = struct{}{}
	}
	for i := range expectedPowerShelves {
		expectedBmcMacs[expectedPowerShelves[i].BmcMacAddress] = struct{}{}
	}
	expectedNonRedfishInterfaceMacs := map[nettype.MAC]struct{}{}
	addNonRedfish := func(mac nettype.MAC) {
		// An explicit BMC identity wins if legacy data assigns the same MAC
		// address to both a BMC and an OS interface.
		if _, isBmc := expectedBmcMacs[mac]; !isBmc {
			expectedNonRedfishInterfaceMacs[mac] = struct{}{}
		}
	}
	for i := range expectedMachines {
		for j := range expectedMachines[i].Interfaces {
			nic := &expectedMachines[i].Interfaces[j]
			// Both declarations identify the OS/admin MAC, including when
			// only loopback intent is supplied. Redfish uses DpuBmc.
			if (nic.Role == RoleDpuOs || nic.Role == RoleDpuLoopback) && nic.MacAddress != nil {
				addNonRedfish(*nic.MacAddress)
			}
		}
	}
	for i := range expectedSwitches {
		for _, mac := range expectedSwitches[i].NvosMacAddresses() {
			addNonRedfish(mac)
		}
	}

	// Tenant and Admin segments are never Redfish discovery networks. The
	// Underlay may contain DPU OS and switch NVOS data interfaces, so keep
	// their explicit MACs out of the scan unless a MAC is also an expected
	// BMC identity.
	//
	// Load interfaces after allocation reconciliation so this iteration also
	// sees newly-created fixed reservations.
	interfaceLoadStart := time.Now()
	interfaces, err := findAllMachineInterfaces(ctx, s.db)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	metrics.RecordPhaseLatency("update_explored_endpoints_interface_load", time.Since(interfaceLoadStart))

	buildIndexStart := time.Now()
	var scannableInterfaces []MachineInterface
	for i := range interfaces {
		iface := &interfaces[i]
		_, onUnderlay := underlaySegments[iface.SegmentID]
		underlay := onUnderlay && shouldScanUnderlayInterfaceForRedfish(iface, expectedNonRedfishInterfaceMacs)
		// Host data interfaces also DHCP on HostInband. Only scan BMC rows
		// plus an anonymous row at an ExpectedMachine BMC identity, which
		// covers historical rows that were left typed as Data.
		_, onHostInband := hostInbandSegments[iface.SegmentID]
		hostInband := onHostInband && shouldScanHostInbandInterfaceForRedfish(iface, expectedHostBmcMacs)
		if underlay || hostInband {
			scannableInterfaces = append(scannableInterfaces, *iface)
		}
	}
	metrics.RecordUpdateExploredEndpointsCount("scannable_interfaces", len(scannableInterfaces))

	// Start an index of all scannable interfaces, expected machines,
	// expected power shelves, and expected switches.
	index := NewExploredEndpointIndex(exploredEndpoints, scannableInterfaces, expectedMachines, expectedSwitches, expectedPowerShelves)
	metrics.RecordPhaseLatency("update_explored_endpoints_build_index", time.Since(buildIndexStart))

	suppressed := func(address netip.Addr, iface *MachineInterface) bool {
		if _, ok := runCtx.suppressedBmcMacs[iface.MacAddress]; !ok {
			return false
		}
		if _, dpf := runCtx.dpfProvisioningBmcMacs[iface.MacAddress]; dpf {
			s.recordDeferred(address)
		}
		slog.Info("Skipping exploration of suppressed BMC",
			"bmc_ip_address", address.String(), "bmc_mac_address", iface.MacAddress.String())
		return true
	}

	// If a previously explored endpoint is not part of `MachineInterfaces`
	// anymore, we can delete knowledge about it. Otherwise we might try to
	// refresh the information about the endpoint.
	planStart := time.Now()
	var deleteEndpoints []netip.Addr
	candidates := make([]candidate, 0, len(index.ExploredEndpoints()))
	for address, endpoint := range index.ExploredEndpoints() {
		iface := index.UnderlayInterface(address)
		switch {
		case iface != nil:
			if suppressed(address, iface) {
				continue
			}
			candidates = append(candidates, candidate{address: address, iface: iface, endpoint: endpoint})
		case endpoint.Report.IsPowerShelf():
			slog.Info("Retaining power shelf endpoint with no underlay interface; power shelves are sourced from their expected static IP",
				"bmc_ip_address", address.String())
		default:
			deleteEndpoints = append(deleteEndpoints, address)
		}
	}
	metrics.RecordUpdateExploredEndpointsCount("stale_delete_candidates", len(deleteEndpoints))

	// The unknown endpoints can quickly be cleaned up.
	deleteStaleStart := time.Now()
	if len(deleteEndpoints) > 0 {
		tx, err := s.begin(ctx)
		if err != nil {
			return nil, nil, err
		}
		if err := exploredb.DeleteMany(ctx, tx, deleteEndpoints); err != nil {
			tx.Rollback()
			return nil, nil, DatabaseError(err)
		}
		if err := tx.Commit(); err != nil {
			return nil, nil, DatabaseError(err)
		}
	}
	metrics.RecordPhaseLatency("update_explored_endpoints_delete_stale", time.Since(deleteStaleStart))

	// If there is a MachineInterface and no previously discovered
	// information, we need to detect it. This includes both regular
	// machines, PowerShelves and Switches.
	var unexploredEndpoints []UnexploredEndpoint
	for _, unexplored := range index.UnexploredEndpoints() {
		if !suppressed(unexplored.Address, unexplored.Interface) {
			unexploredEndpoints = append(unexploredEndpoints, unexplored)
		}
	}
	plan := planExplorations(candidates, unexploredEndpoints, int(s.config.ExplorationsPerRun),
		expectedBmcMacs, s.config.ExplorationTimeoutsBeforePreventAllocations)
	for _, c := range plan.counts() {
		metrics.RecordUpdateExploredEndpointsCount(c.kind, c.count)
	}

	exploreEndpointData := make([]Endpoint, 0, plan.selectedTotal())
	port := s.config.targetPort()
	explored := func(c candidate) Endpoint {
		return Endpoint{
			Target:                   netip.AddrPortFrom(c.address, port),
			Interface:                c.iface,
			LastExplored:             c.endpoint,
			PauseIngestionAndPoweron: c.endpoint.PauseIngestionAndPoweron,
			Expected:                 index.MatchedExpected(c.address),
		}
	}
	for _, c := range plan.priority {
		exploreEndpointData = append(exploreEndpointData, explored(c))
	}
	for _, unexplored := range plan.unexplored {
		exploreEndpointData = append(exploreEndpointData, Endpoint{
			Target:                   netip.AddrPortFrom(unexplored.Address, port),
			Interface:                unexplored.Interface,
			PauseIngestionAndPoweron: pauseIngestionAndPoweron(index.Expected(), unexplored.Interface.MacAddress),
			Expected:                 index.MatchedExpected(unexplored.Address),
		})
	}
	for _, c := range plan.refreshWaits {
		exploreEndpointData = append(exploreEndpointData, explored(c))
	}
	for _, c := range plan.routine {
		exploreEndpointData = append(exploreEndpointData, explored(c))
	}
	metrics.RecordPhaseLatency("update_explored_endpoints_plan", time.Since(planStart))

	concurrencyLimiter := make(chan struct{}, explorationConcurrency(s.config.ConcurrentExplorations))

	// Record the difference between the total expected machine count and
	// the number of expected machines we've actually "seen."
	metrics.EndpointExplorationsExpectedMachinesMissingOverallCount = expectedCount - len(index.AllMatchedExpectedMachines())
	fwConfigSnapshot, err := s.firmwareConfig.Snapshot(ctx)
	if err != nil {
		return nil, nil, DatabaseError(err)
	}
	probeStart := time.Now()
	// Drain all probes before persisting the batch.
	probed := make([]*probeResult, len(exploreEndpointData))
	var wg sync.WaitGroup
	for i := range exploreEndpointData {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			probed[i] = s.probeEndpoint(ctx, exploreEndpointData[i], concurrencyLimiter, fwConfigSnapshot, sitewideBmcPassword)
		}(i)
	}
	wg.Wait()
	explorationResults := make([]*probeResult, 0, len(probed))
	for _, result := range probed {
		if result != nil {
			explorationResults = append(explorationResults, result)
		}
	}
	// Any transaction touching multiple explored_endpoints needs to sort
	// them the same way to avoid deadlocks: sort by IP.
	sort.SliceStable(explorationResults, func(i, j int) bool {
		return explorationResults[i].endpoint.Target.Addr().Compare(explorationResults[j].endpoint.Target.Addr()) < 0
	})
	probedEndpoints := make(map[netip.Addr]struct{}, len(explorationResults))
	for _, result := range explorationResults {
		probedEndpoints[result.endpoint.Target.Addr()] = struct{}{}
	}
	// An endpoint counts as refreshed once the database accepts its report,
	// so a report rejected as stale is not trusted later.
	refreshedEndpoints := map[netip.Addr]struct{}{}
	metrics.RecordPhaseLatency("update_explored_endpoints_probe", time.Since(probeStart))
	for _, probe := range explorationResults {
		metrics.RecordEndpointExplorationStepLatency("redfish_explore", probe.redfishExplore)
		if probe.failureContextLoad != nil {
			metrics.RecordEndpointExplorationStepLatency("failure_context_load", *probe.failureContextLoad)
		}
	}

	// All subtasks finished. We now update the database.
	persistStart := time.Now()
	metrics.RecordUpdateExploredEndpointsCount("insert_endpoint_attempts", 0)
	metrics.RecordUpdateExploredEndpointsCount("endpoint_report_update_attempts", 0)
	metrics.RecordUpdateExploredEndpointsCount("endpoint_error_update_attempts", 0)
	metrics.RecordUpdateExploredEndpointsCount("firmware_version_update_attempts", 0)
	metrics.RecordUpdateExploredEndpointsCount("redfish_remediation_candidates", 0)
	// Commit the whole batch before dispatching remediation. A later write
	// failure must roll back earlier reports and request clearing, since it
	// also discards the remediation collected for them.
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var redfishErrors []redfishErrorToRemediate
	insertEndpointAttempts := 0
	endpointReportUpdateAttempts := 0
	endpointErrorUpdateAttempts := 0
	firmwareVersionUpdateAttempts := 0

	for _, result := range explorationResults {
		endpoint := result.endpoint
		address := endpoint.Target.Addr()
		metrics.EndpointExplorations++
		var redfishError *explorermodel.EndpointExplorationError
		if result.report != nil {
			metrics.EndpointExplorationsSuccess++
			if latency := result.report.LastExplorationLatency; latency != nil {
				metrics.EndpointExplorationDuration = append(metrics.EndpointExplorationDuration, latency.Std())
			}
		} else {
			metrics.EndpointExplorationDuration = append(metrics.EndpointExplorationDuration, result.failure.latency)
			metrics.EndpointExplorationsFailuresByType[explorationErrorToMetricLabel(result.failure.err)]++
			if result.failure.err.IsRedfish() {
				redfishError = result.failure.err
			}
		}

		// Keep topology writes ahead of endpoint writes to match machine
		// deletion's lock order. A savepoint lets a rejected report undo
		// only its own topology.
		if err := execSavepoint(ctx, tx, savepointBegin); err != nil {
			return nil, nil, err
		}

		// Update possible stale machine versions. Configured firmware
		// versions remain the preferred source. Hosts without
		// firmware-management configuration can use versions observed
		// directly from Redfish.
		if result.report != nil {
			if bmcVersion, biosVersion, ok := topologyFirmwareVersions(result.report); ok {
				var machineID *string
				if result.report.MachineID != nil {
					id := result.report.MachineID.String()
					machineID = &id
				} else if machineID, err = findMachineIDByBmcIP(ctx, tx, address); err != nil {
					return nil, nil, DatabaseError(err)
				}
				if machineID != nil {
					if err := updateFirmwareVersionByMachineID(ctx, tx, *machineID, bmcVersion, biosVersion); err != nil {
						return nil, nil, DatabaseError(err)
					}
					firmwareVersionUpdateAttempts++
				}
			}
		}

		rejected := false
		switch {
		case endpoint.LastExplored != nil && result.report != nil:
			oldVersion := endpoint.LastExplored.ReportVersion
			if endpoint.LastExplored.Report.EndpointType == explorermodel.EndpointTypeUnknown {
				slog.Info("Initial exploration of endpoint",
					"bmc_ip_address", address.String(), "exploration_report", result.report)
			}
			applied, err := exploredb.TryUpdate(ctx, tx, address, oldVersion, result.report, false)
			if err != nil {
				return nil, nil, DatabaseError(err)
			}
			endpointReportUpdateAttempts++
			if applied {
				if err := s.recordAttesters(ctx, tx, result.report); err != nil {
					return nil, nil, DatabaseError(err)
				}
				refreshedEndpoints[address] = struct{}{}
			} else {
				// Undo topology changes from the rejected report.
				rejected = true
			}
		case endpoint.LastExplored != nil:
			// If an endpoint can not be explored we don't delete the known
			// information, since it's still helpful. The failure might just
			// be intermittent.
			applied, err := exploredb.TryUpdateLastExplorationError(ctx, tx, address,
				endpoint.LastExplored.ReportVersion, result.failure.err, result.failure.latency)
			if err != nil {
				return nil, nil, DatabaseError(err)
			}
			if !applied {
				// The endpoint disappeared or its report changed while we
				// were probing. Don't remediate an error the database
				// didn't accept.
				redfishError = nil
			}
			endpointErrorUpdateAttempts++
		default:
			shouldPauseIngestionAndPoweron := pauseIngestionAndPoweron(index.Expected(), endpoint.Interface.MacAddress)
			hasFreshInventory := result.report != nil
			var report *explorermodel.EndpointExplorationReport
			if hasFreshInventory {
				report = result.report
				slog.Info("Initial exploration of endpoint",
					"bmc_ip_address", address.String(), "exploration_report", report)
			} else {
				failed := result.failure.report()
				report = &failed
			}
			if err := exploredb.Insert(ctx, tx, address, report, shouldPauseIngestionAndPoweron); err != nil {
				return nil, nil, DatabaseError(err)
			}
			insertEndpointAttempts++
			if hasFreshInventory {
				if err := s.recordAttesters(ctx, tx, report); err != nil {
					return nil, nil, DatabaseError(err)
				}
				refreshedEndpoints[address] = struct{}{}
			}

			powerShelfManualIngestion := endpoint.Expected != nil && endpoint.Expected.PowerShelf != nil
			ingested := false
			if !powerShelfManualIngestion {
				if ingested, err = isBmcIngested(ctx, tx, address); err != nil {
					return nil, nil, DatabaseError(err)
				}
			}
			if powerShelfManualIngestion || ingested {
				// Power shelves use manual setup, and ingested devices must
				// not repeat preingestion when an endpoint is rediscovered.
				// Keep this in the insert branch so refreshes preserve
				// explicit preingestion retries.
				if err := exploredb.SetPreingestionComplete(ctx, tx, address); err != nil {
					return nil, nil, DatabaseError(err)
				}
			}
		}

		if rejected {
			if err := execSavepoint(ctx, tx, savepointRollback); err != nil {
				return nil, nil, err
			}
			continue
		}
		if err := execSavepoint(ctx, tx, savepointRelease); err != nil {
			return nil, nil, err
		}

		// We wait until the end to add it to the redfish errors.
		if redfishError != nil {
			redfishErrors = append(redfishErrors, redfishErrorToRemediate{err: redfishError, endpoint: endpoint})
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, DatabaseError(err)
	}
	exploredRun := &exploredThisRun{endpoints: probedEndpoints, refreshed: refreshedEndpoints}
	metrics.RecordPhaseLatency("update_explored_endpoints_persist", time.Since(persistStart))
	metrics.RecordUpdateExploredEndpointsCount("insert_endpoint_attempts", insertEndpointAttempts)
	metrics.RecordUpdateExploredEndpointsCount("endpoint_report_update_attempts", endpointReportUpdateAttempts)
	metrics.RecordUpdateExploredEndpointsCount("endpoint_error_update_attempts", endpointErrorUpdateAttempts)
	metrics.RecordUpdateExploredEndpointsCount("firmware_version_update_attempts", firmwareVersionUpdateAttempts)
	metrics.RecordUpdateExploredEndpointsCount("redfish_remediation_candidates", len(redfishErrors))

	// We handle redfish errors after committing the transaction, to avoid
	// holding the transaction while issuing expensive redfish calls.
	remediateStart := time.Now()
	for i := range redfishErrors {
		s.handleRedfishError(ctx, &redfishErrors[i].endpoint, metrics, redfishErrors[i].err)
	}
	metrics.RecordPhaseLatency("update_explored_endpoints_remediate", time.Since(remediateStart))

	return index, exploredRun, nil
}
