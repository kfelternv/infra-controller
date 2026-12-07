package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecreator"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/siteexplorer"
)

// creatorHook implements siteexplorer.MachineCreator: steps 5-10 of
// `explore_site` (crates/site-explorer/src/lib.rs:1210-1368), each step a
// call into package machinecreator, in Core's order.
type creatorHook struct {
	pool *sql.DB
	// config is the site explorer's config; its create flags can change at
	// run time, so they are read at every iteration.
	config        *siteexplorer.Config
	siteDpuPolicy *machinecreator.HostDpuPolicy
	rules         machinecreator.HostBlueFieldRules
	configurator  *machinecreator.Configurator
	inventory     *machinecreator.InventoryCreator
	reconciler    *machinecreator.HostReconciler
}

var _ siteexplorer.MachineCreator = (*creatorHook)(nil)

// endpoint is the machinecreator view of an explored endpoint. The report is
// shared with the site explorer's endpoint, not copied: machine creation
// writes the predicted host id into a host's report.
func endpoint(ep *explorermodel.ExploredEndpoint, dpu bool) *machinecreator.Endpoint {
	out := &machinecreator.Endpoint{
		Address:               ep.Address,
		Report:                &ep.Report,
		LastRedfishPowercycle: ep.LastRedfishPowercycle,
	}
	if dpu {
		out.HostPfMacAddress = siteexplorer.GetHostPfMacAddress(ep)
	}
	return out
}

func sortedAddrs[V any](m map[netip.Addr]V) []netip.Addr {
	out := make([]netip.Addr, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b netip.Addr) int { return a.Compare(b) })
	return out
}

// IdentifyAndCreate implements siteexplorer.MachineCreator.
func (h *creatorHook) IdentifyAndCreate(ctx context.Context, in *siteexplorer.MachineCreatorInput) ([]siteexplorer.IdentifiedHost, error) {
	metrics := machinecreator.NewMetrics()
	defer mergeMetrics(in.Metrics, metrics)
	index := newExpectedIndex(in.Index)

	identifyStart := time.Now()
	exploredHosts := make(map[netip.Addr]*machinecreator.Endpoint, len(in.ExploredHosts))
	for addr, ep := range in.ExploredHosts {
		exploredHosts[addr] = endpoint(ep, false)
	}
	exploredDpus := make(map[netip.Addr]*machinecreator.Endpoint, len(in.ExploredDpus))
	for addr, ep := range in.ExploredDpus {
		exploredDpus[addr] = endpoint(ep, true)
	}

	nicBootInterfaces := machinecreator.NewNicBootInterfaces(exploredHosts)
	// Match HOST and DPU using the serial Redfish reports for the same
	// physical card.
	dpuSnToEndpoint := machinecreator.DpuSerialIndex(exploredDpus)

	type ingestionCandidate struct {
		endpoint        *machinecreator.Endpoint
		dpuMatches      *machinecreator.HostDpuMatches
		hostDpuPolicy   machinecreator.HostDpuPolicy
		declaredPrimary *nettype.MAC
	}
	candidates := make([]ingestionCandidate, 0, len(exploredHosts))
	// Rust walks the hosts in hash order; here they are walked by address.
	for _, addr := range sortedAddrs(exploredHosts) {
		ep := exploredHosts[addr]
		expected := index.MatchedExpectedMachine(ep.Address)

		// Per-host DPU policy: the expected machine's `Nic` / `Ignore` wins
		// over the site-wide setting, which wins over `Manage`.
		var perHost *machinecreator.HostDpuPolicy
		var declaredPrimary *nettype.MAC
		if expected != nil {
			perHost = &expected.DpuPolicy
			declaredPrimary = expected.DeclaredPrimaryMac()
		}
		policy := machinecreator.ResolveHostDpuPolicy(perHost, h.siteDpuPolicy)

		candidate := ingestionCandidate{endpoint: ep, hostDpuPolicy: policy, declaredPrimary: declaredPrimary}
		if policy != machinecreator.PolicyIgnore {
			matches := machinecreator.NewHostDpuMatches(ep, dpuSnToEndpoint, expected, policy, h.rules)
			candidate.dpuMatches = &matches
		}
		candidates = append(candidates, candidate)
	}

	configured := make([]machinecreator.ConfiguredIngestionCandidate, 0, len(candidates))
	// Fresh observations are retained even when creation policy rejects
	// their matching, so existing-host reconciliation can select its own work.
	var unmatchedHostReports []*machinecreator.Endpoint
	for _, candidate := range candidates {
		// Ignore permits hosts whose installed DPUs cannot be discovered.
		dpus := []explorermodel.ExploredDpu{}
		if candidate.dpuMatches != nil {
			var ok bool
			dpus, ok = h.configurator.ConfigureHostDpus(ctx, candidate.endpoint, *candidate.dpuMatches, candidate.hostDpuPolicy, metrics)
			if !ok {
				unmatchedHostReports = append(unmatchedHostReports, candidate.endpoint)
				continue
			}
		}
		configured = append(configured, machinecreator.ConfiguredIngestionCandidate{
			Endpoint:        candidate.endpoint,
			Dpus:            dpus,
			HostDpuPolicy:   candidate.hostDpuPolicy,
			DeclaredPrimary: candidate.declaredPrimary,
		})
	}

	identifiedHosts, bootInterfaces, unmatchedReports := machinecreator.IdentifyManagedHosts(configured, metrics, func(e machinecreator.BootInterfaceSelected) {
		slog.Info("Selected the boot interface of a managed host with several DPUs", "source", e.Source,
			"host_bmc_ip_address", e.HostBmcIP, "dpu_count", e.DpuCount, "mac_address", e.MacAddress.String())
	})
	unmatchedHostReports = append(unmatchedHostReports, unmatchedReports...)

	if err := h.persistIdentified(ctx, identifiedHosts, bootInterfaces, nicBootInterfaces); err != nil {
		return nil, err
	}
	metrics.PhaseLatency = append(metrics.PhaseLatency,
		machinecreator.NamedDuration{Name: "identify_managed_hosts", Duration: time.Since(identifyStart)})

	h.inventory.Config.CreateMachines = h.config.CreateMachines.Load()
	h.inventory.CreateHosts(ctx, metrics, identifiedHosts, index, in.AlreadyIngestedBmcIPs, in.SuppressedBmcMacs)

	reconcileStart := time.Now()
	hosts := make([]*explorermodel.ExploredManagedHost, len(identifiedHosts))
	hostReports := make([]machinecreator.HostReport, 0, len(identifiedHosts)+len(unmatchedHostReports))
	for i := range identifiedHosts {
		hosts[i] = &identifiedHosts[i].ExploredHost
		hostReports = append(hostReports, machinecreator.HostReport{
			Address: identifiedHosts[i].ExploredHost.HostBmcIP, Report: identifiedHosts[i].Report})
	}
	for _, ep := range unmatchedHostReports {
		hostReports = append(hostReports, machinecreator.HostReport{Address: ep.Address, Report: ep.Report})
	}
	err := h.reconciler.RunSingleIteration(ctx, hosts, hostReports, index, in.AlreadyIngestedBmcIPs, in.ExploredThisRun)
	metrics.PhaseLatency = append(metrics.PhaseLatency,
		machinecreator.NamedDuration{Name: "reconcile_hosts", Duration: time.Since(reconcileStart)})
	if err != nil {
		slog.Warn("Desired boot-interface reconciliation pass failed; a later Site Explorer run will retry", "error", err)
	}

	if err := h.inventory.CreateSwitchesAndPowerShelves(ctx, metrics, index, in.SuppressedBmcMacs); err != nil {
		return nil, err
	}

	out := make([]siteexplorer.IdentifiedHost, len(identifiedHosts))
	for i := range identifiedHosts {
		out[i] = siteexplorer.IdentifiedHost{ExploredHost: identifiedHosts[i].ExploredHost, Report: *identifiedHosts[i].Report}
	}
	return out, nil
}

// persistIdentified is the transaction of `explore_site` that stores the
// identified managed hosts (`persist_identified_managed_hosts`), the selected
// host boot interfaces and the host NIC boot interfaces.
func (h *creatorHook) persistIdentified(ctx context.Context, identified []machinecreator.IdentifiedManagedHost,
	bootInterfaces *machinecreator.HostBootInterfaces, nicBootInterfaces *machinecreator.NicBootInterfaces) error {
	tx, err := h.pool.BeginTx(ctx, nil)
	if err != nil {
		return siteexplorer.DatabaseError(err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	hosts := make([]*explorermodel.ExploredManagedHost, len(identified))
	for i := range identified {
		hosts[i] = &identified[i].ExploredHost
	}
	if err := machinecreator.UpdateExploredManagedHosts(ctx, tx, hosts); err != nil {
		return err
	}
	if err := bootInterfaces.Persist(ctx, tx); err != nil {
		return err
	}
	if err := nicBootInterfaces.Persist(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return siteexplorer.DatabaseError(err)
	}
	return nil
}

// mergeMetrics copies what steps 5-10 recorded into the iteration's
// `SiteExplorationMetrics`.
func mergeMetrics(dst *siteexplorer.Metrics, src *machinecreator.Metrics) {
	if dst == nil {
		return
	}
	for reason, n := range src.HostDpuPairingBlockers {
		dst.HostDpuPairingBlockers[reason] += n
	}
	for signal, n := range src.DpuMigrationSignals {
		dst.DpuMigrationSignals[signal] += n
	}
	for _, phase := range src.PhaseLatency {
		dst.RecordPhaseLatency(phase.Name, phase.Duration)
	}
	dst.ExplorationIdentifiedManagedHosts = src.ExplorationIdentifiedManagedHosts
	dst.CreatedMachines = src.CreatedMachines
	dst.CreateMachinesLatency = src.CreateMachinesLatency
	if src.RackHostFill != nil {
		dst.RackHostFill = &siteexplorer.RackHostFill{Expected: src.RackHostFill.Expected,
			AllHostsIngested: src.RackHostFill.AllHostsIngested, CompletableThisRun: src.RackHostFill.CompletableThisRun}
	}
	dst.CreatedPowerShelvesCount = src.CreatedPowerShelvesCount
	dst.CreatedSwitchesCount = src.CreatedSwitchesCount
	dst.CreatePowerShelvesLatency = src.CreatePowerShelvesLatency
	dst.CreateSwitchesLatency = src.CreateSwitchesLatency
}

// expectedIndex implements machinecreator.ExpectedIndex on the site
// explorer's `ExploredEndpointIndex`. The converted expected records are
// cached, so one expected machine is one value for the whole iteration.
type expectedIndex struct {
	index *siteexplorer.ExploredEndpointIndex

	mu           sync.Mutex
	machines     map[*siteexplorer.ExpectedMachine]*machinecreator.ExpectedMachine
	switches     map[*siteexplorer.ExpectedSwitch]*machinecreator.ExpectedSwitch
	powerShelves map[*siteexplorer.ExpectedPowerShelf]*machinecreator.ExpectedPowerShelf
}

var _ machinecreator.ExpectedIndex = (*expectedIndex)(nil)

func newExpectedIndex(index *siteexplorer.ExploredEndpointIndex) *expectedIndex {
	return &expectedIndex{
		index:        index,
		machines:     map[*siteexplorer.ExpectedMachine]*machinecreator.ExpectedMachine{},
		switches:     map[*siteexplorer.ExpectedSwitch]*machinecreator.ExpectedSwitch{},
		powerShelves: map[*siteexplorer.ExpectedPowerShelf]*machinecreator.ExpectedPowerShelf{},
	}
}

// hostLifecycleProfile is the part of `HostLifecycleProfile` machine
// creation reads.
type hostLifecycleProfile struct {
	DisableLockdown       *bool `json:"disable_lockdown"`
	RetainHbnConfigOnBoot *bool `json:"retain_hbn_config_on_boot"`
}

func expectedMachine(m *siteexplorer.ExpectedMachine) *machinecreator.ExpectedMachine {
	policy, ok := machinecreator.HostDpuPolicyFromDB(m.DpuMode)
	if !ok {
		slog.Warn("expected machine has an unknown dpu_mode; treating it as dpu_mode",
			"bmc_mac_address", m.BmcMacAddress.String(), "dpu_mode", m.DpuMode)
	}
	out := &machinecreator.ExpectedMachine{
		BmcMacAddress:            m.BmcMacAddress,
		DpuPolicy:                policy,
		FallbackDpuSerialNumbers: m.FallbackDpuSerialNumbers,
		Data: machinedb.ExpectedMachineData{
			Metadata:   machinemodel.Metadata{Name: m.MetadataName, Description: m.MetadataDescription, Labels: m.MetadataLabels},
			RackID:     m.RackID,
			SkuID:      m.SkuID,
			DpfEnabled: m.DpfEnabled,
		},
	}
	if len(m.HostLifecycleProfile) > 0 {
		var profile hostLifecycleProfile
		if err := json.Unmarshal(m.HostLifecycleProfile, &profile); err != nil {
			slog.Warn("expected machine has an unreadable host_lifecycle_profile",
				"bmc_mac_address", m.BmcMacAddress.String(), "error", err)
		}
		out.Data.DisableLockdown, out.Data.RetainHbnConfigOnBoot = profile.DisableLockdown, profile.RetainHbnConfigOnBoot
	}
	for i := range m.Interfaces {
		iface := &m.Interfaces[i]
		out.Interfaces = append(out.Interfaces, machinecreator.ExpectedInterface{
			MacAddress: iface.MacAddress,
			IsHost:     iface.Role == siteexplorer.RoleHost,
			Primary:    iface.Primary,
		})
		out.Data.Interfaces = append(out.Data.Interfaces, machinedb.ExpectedInterface{
			NicType: iface.NicType, LogicalIfname: iface.LogicalIfname})
	}
	return out
}

func metadata(name, description string, labels map[string]string) machinecreator.Metadata {
	return machinecreator.Metadata{Name: name, Description: description, Labels: labels}
}

// MatchedExpectedMachine implements machinecreator.ExpectedIndex.
func (x *expectedIndex) MatchedExpectedMachine(bmcIP netip.Addr) *machinecreator.ExpectedMachine {
	m := x.index.MatchedExpectedMachine(bmcIP)
	if m == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if out, ok := x.machines[m]; ok {
		return out
	}
	out := expectedMachine(m)
	x.machines[m] = out
	return out
}

// MatchedExpectedSwitch implements machinecreator.ExpectedIndex.
func (x *expectedIndex) MatchedExpectedSwitch(bmcIP netip.Addr) *machinecreator.ExpectedSwitch {
	s := x.index.MatchedExpectedSwitch(bmcIP)
	if s == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if out, ok := x.switches[s]; ok {
		return out
	}
	out := &machinecreator.ExpectedSwitch{
		ExpectedSwitchID:     s.ExpectedSwitchID,
		BmcMacAddress:        s.BmcMacAddress,
		SerialNumber:         s.SerialNumber,
		Metadata:             metadata(s.MetadataName, s.MetadataDescription, s.MetadataLabels),
		RackID:               s.RackID,
		NvosMacAddresses:     s.NvosMacAddresses(),
		BmcRetainCredentials: s.BmcRetainCredentials,
	}
	x.switches[s] = out
	return out
}

// MatchedExpectedPowerShelf implements machinecreator.ExpectedIndex.
func (x *expectedIndex) MatchedExpectedPowerShelf(bmcIP netip.Addr) *machinecreator.ExpectedPowerShelf {
	p := x.index.MatchedExpectedPowerShelf(bmcIP)
	if p == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if out, ok := x.powerShelves[p]; ok {
		return out
	}
	out := &machinecreator.ExpectedPowerShelf{
		ExpectedPowerShelfID: p.ExpectedPowerShelfID,
		BmcMacAddress:        p.BmcMacAddress,
		SerialNumber:         p.SerialNumber,
		Metadata:             metadata(p.MetadataName, p.MetadataDescription, p.MetadataLabels),
		RackID:               p.RackID,
	}
	x.powerShelves[p] = out
	return out
}

// UnderlayInterfaceMac implements machinecreator.ExpectedIndex.
func (x *expectedIndex) UnderlayInterfaceMac(bmcIP netip.Addr) (nettype.MAC, bool) {
	iface := x.index.UnderlayInterface(bmcIP)
	if iface == nil {
		return nettype.MAC{}, false
	}
	return iface.MacAddress, true
}

// UnderlayInterfaceHasMachine implements machinecreator.ExpectedIndex.
func (x *expectedIndex) UnderlayInterfaceHasMachine(bmcIP netip.Addr) bool {
	iface := x.index.UnderlayInterface(bmcIP)
	return iface != nil && iface.MachineID != nil
}

// ExpectedHostsPerRack implements machinecreator.ExpectedIndex.
func (x *expectedIndex) ExpectedHostsPerRack() map[string]int { return x.index.ExpectedHostsPerRack() }
