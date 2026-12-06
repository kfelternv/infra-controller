package siteexplorer

import (
	"math"
	"net/netip"
	"sort"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// shouldScanHostInbandInterfaceForRedfish is
// `should_scan_host_inband_interface_for_redfish`: host data interfaces also
// DHCP on HostInband, so only BMC rows and an anonymous row at an expected
// machine's BMC identity are Redfish targets there.
func shouldScanHostInbandInterfaceForRedfish(iface *MachineInterface, expectedHostBmcMacs map[nettype.MAC]struct{}) bool {
	if iface.InterfaceType == InterfaceTypeBmc {
		return true
	}
	_, expected := expectedHostBmcMacs[iface.MacAddress]
	return iface.MachineID == nil && expected
}

// shouldScanUnderlayInterfaceForRedfish is
// `should_scan_underlay_interface_for_redfish`: every BMC row and every
// anonymous row, except MACs declared as DPU OS or NVOS ports.
func shouldScanUnderlayInterfaceForRedfish(iface *MachineInterface, expectedNonRedfishInterfaceMacs map[nettype.MAC]struct{}) bool {
	if _, nonRedfish := expectedNonRedfishInterfaceMacs[iface.MacAddress]; nonRedfish {
		return false
	}
	return iface.InterfaceType == InterfaceTypeBmc || iface.MachineID == nil
}

// Endpoint is Rust's `Endpoint`: one probe target of an iteration.
type Endpoint struct {
	// Target is the BMC's Redfish address.
	Target netip.AddrPort
	// Interface is the machine interface holding the address.
	Interface *MachineInterface
	// LastExplored is the endpoint row loaded at the start of the
	// iteration; nil for an address that has no row yet.
	LastExplored *explorermodel.ExploredEndpoint
	// Expected is the expected entity matched to the address, or nil.
	Expected *ExpectedEntity
	// PauseIngestionAndPoweron forbids powering the host on.
	PauseIngestionAndPoweron bool
}

// String is Rust's Display: the target's IP address.
func (e *Endpoint) String() string { return e.Target.Addr().String() }

// preingestionState is `Endpoint::preingestion_state`: the stored state, or
// Initial for an endpoint that has no row yet.
func (e *Endpoint) preingestionState() explorermodel.PreingestionState {
	if e.LastExplored != nil {
		return e.LastExplored.PreingestionState
	}
	return explorermodel.PreingestionState{State: explorermodel.PreingestionInitial}
}

func (e *Endpoint) lastReport() *explorermodel.EndpointExplorationReport {
	if e.LastExplored == nil {
		return nil
	}
	return &e.LastExplored.Report
}

// candidate is Rust's `Candidate`: an explored endpoint that may be probed
// again.
type candidate struct {
	address  netip.Addr
	iface    *MachineInterface
	endpoint *explorermodel.ExploredEndpoint
}

// explorationPlan is Rust's `ExplorationPlan`.
type explorationPlan struct {
	priority     []candidate
	unexplored   []UnexploredEndpoint
	refreshWaits []candidate
	routine      []candidate

	unexploredCandidates  int
	refreshWaitCandidates int
	routineCandidates     int
}

func (p *explorationPlan) selectedTotal() int {
	return len(p.priority) + len(p.unexplored) + len(p.refreshWaits) + len(p.routine)
}

type planCount struct {
	kind  string
	count int
}

// counts is `ExplorationPlan::counts`.
func (p *explorationPlan) counts() []planCount {
	return []planCount{
		{"priority_update_candidates", len(p.priority)},
		{"unexplored_candidates", p.unexploredCandidates},
		{"refresh_wait_candidates", p.refreshWaitCandidates},
		{"routine_update_candidates", p.routineCandidates},
		{"selected_priority_updates", len(p.priority)},
		{"selected_unexplored", len(p.unexplored)},
		{"selected_refresh_waits", len(p.refreshWaits)},
		{"selected_routine_updates", len(p.routine)},
		{"selected_total", p.selectedTotal()},
	}
}

// The shares of the per-run budget. Priority updates are not budgeted.
const (
	unexploredSharePercent  = 70
	refreshWaitSharePercent = 20
	routineSharePercent     = 10
)

// tierCounts is Rust's `TierCounts`.
type tierCounts struct {
	unexplored   int
	refreshWaits int
	routine      int
}

func (c tierCounts) total() int { return c.unexplored + c.refreshWaits + c.routine }

// planExplorations is `plan_explorations`: sorts every tier and cuts the
// budgeted ones down to their share of budget.
func planExplorations(
	candidates []candidate,
	unexplored []UnexploredEndpoint,
	budget int,
	expectedBmcMacs map[nettype.MAC]struct{},
	timeoutsBeforePreventAllocations uint32,
) explorationPlan {
	var priority, refreshWaits, routine []candidate
	for _, c := range candidates {
		_, expected := expectedBmcMacs[c.iface.MacAddress]
		switch c.endpoint.ExplorationTier(expected, timeoutsBeforePreventAllocations) {
		case explorermodel.TierPriority:
			priority = append(priority, c)
		case explorermodel.TierRefreshWait:
			refreshWaits = append(refreshWaits, c)
		default:
			routine = append(routine, c)
		}
	}
	oldestReportFirst := func(list []candidate) {
		sort.SliceStable(list, func(i, j int) bool {
			ti, tj := list[i].endpoint.ReportVersion.TimestampMicros(), list[j].endpoint.ReportVersion.TimestampMicros()
			if ti != tj {
				return ti < tj
			}
			return list[i].address.Compare(list[j].address) < 0
		})
	}
	sort.SliceStable(priority, func(i, j int) bool { return priority[i].address.Compare(priority[j].address) < 0 })
	sort.SliceStable(unexplored, func(i, j int) bool {
		ci, cj := unexplored[i].Interface.Created, unexplored[j].Interface.Created
		if !ci.Equal(cj) {
			return ci.Before(cj)
		}
		return unexplored[i].Address.Compare(unexplored[j].Address) < 0
	})
	oldestReportFirst(refreshWaits)
	oldestReportFirst(routine)

	plan := explorationPlan{
		priority:              priority,
		unexploredCandidates:  len(unexplored),
		refreshWaitCandidates: len(refreshWaits),
		routineCandidates:     len(routine),
	}
	take := allocate(budget, tierCounts{
		unexplored:   plan.unexploredCandidates,
		refreshWaits: plan.refreshWaitCandidates,
		routine:      plan.routineCandidates,
	})
	plan.unexplored = unexplored[:take.unexplored]
	plan.refreshWaits = refreshWaits[:take.refreshWaits]
	plan.routine = routine[:take.routine]
	return plan
}

// explorationConcurrency is `exploration_concurrency`: at least one.
func explorationConcurrency(configured uint64) int {
	if configured > math.MaxInt {
		return math.MaxInt
	}
	return max(int(configured), 1)
}

// allocate is `allocate`: each tier gets its share of the budget, the
// rounding remainder goes to the unexplored tier, and slots a tier cannot
// use pass on to unexplored, refresh waits and routine, in that order.
func allocate(budget int, candidates tierCounts) tierCounts {
	budget = min(budget, candidates.total())
	quotas := tierCounts{
		unexplored:   budget * unexploredSharePercent / 100,
		refreshWaits: budget * refreshWaitSharePercent / 100,
		routine:      budget * routineSharePercent / 100,
	}
	quotas.unexplored += budget - quotas.total()
	take := tierCounts{
		unexplored:   min(quotas.unexplored, candidates.unexplored),
		refreshWaits: min(quotas.refreshWaits, candidates.refreshWaits),
		routine:      min(quotas.routine, candidates.routine),
	}
	spare := budget - take.total()
	for _, tier := range []struct {
		taken  *int
		wanted int
	}{
		{&take.unexplored, candidates.unexplored},
		{&take.refreshWaits, candidates.refreshWaits},
		{&take.routine, candidates.routine},
	} {
		more := min(tier.wanted-*tier.taken, spare)
		*tier.taken += more
		spare -= more
	}
	return take
}

// pauseIngestionAndPoweron is `pause_ingestion_and_poweron`: the expected
// machine's `default_pause_ingestion_and_poweron`, false without one.
func pauseIngestionAndPoweron(expectedByMac map[nettype.MAC]*ExpectedEntity, mac nettype.MAC) bool {
	if e := expectedByMac[mac]; e != nil && e.Machine != nil {
		return optBool(e.Machine.DefaultPauseIngestionAndPoweron)
	}
	return false
}
