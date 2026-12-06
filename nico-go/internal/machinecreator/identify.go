package machinecreator

import (
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/site-explorer/src/inventory_creator/machine_creator/
// host_identification.rs.

// ConfiguredIngestionCandidate is `ConfiguredIngestionCandidate`: a host
// whose DPU checks allow identification, including hosts with Ignore policy.
type ConfiguredIngestionCandidate struct {
	Endpoint        *Endpoint
	Dpus            []explorermodel.ExploredDpu
	HostDpuPolicy   HostDpuPolicy
	DeclaredPrimary *nettype.MAC
}

// IdentifiedManagedHost is `IdentifiedManagedHost`.
type IdentifiedManagedHost struct {
	// ExploredHost is the host/DPU association machine creation persists.
	ExploredHost explorermodel.ExploredManagedHost
	// Report is the host BMC's discovery report.
	Report *explorermodel.EndpointExplorationReport
	// PrimaryInterfaceSelection is the report decision to attribute only if
	// its MAC becomes the durable target.
	PrimaryInterfaceSelection *explorermodel.HostPrimaryInterfaceSelection
}

// BootInterfaceSelected is the `BootInterfaceSelected` event Rust emits for a
// managed host with several DPUs.
type BootInterfaceSelected struct {
	Source        explorermodel.BootInterfaceSelectionSource
	HostBmcIP     string
	DpuCount      int
	MacAddress    nettype.MAC
	PrimarySerial *string
}

// Chassis ordering failures (`ChassisIdOrderingFailure`).
var (
	errMissingChassisID   = errors.New("missing or ambiguous host chassis ID")
	errDuplicateChassisID = errors.New("duplicate normalized host chassis ID")
	errMissingHostPfMac   = errors.New("selected DPU has no host PF MAC address")
)

// chassisIDSortPart is `ChassisIdSortPart`: text, or a decimal run compared
// by normalized length then digits.
type chassisIDSortPart struct {
	number bool
	text   string // lowercase text, or the digits without leading zeros
}

// compareChassisIDSortKeys is the derived `Ord` of `ChassisIdSortKey`. The
// enum orders `Text` before `Number`; keys alternate, so parts at one index
// normally have the same kind.
func compareChassisIDSortKeys(a, b []chassisIDSortPart) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		x, y := a[i], b[i]
		if x.number != y.number {
			if !x.number {
				return -1
			}
			return 1
		}
		if x.number && len(x.text) != len(y.text) {
			if len(x.text) < len(y.text) {
				return -1
			}
			return 1
		}
		if c := strings.Compare(x.text, y.text); c != 0 {
			return c
		}
	}
	return len(a) - len(b)
}

// chassisIDSortKey is `chassis_id_sort_key`: lowercase text stays in place
// and ASCII decimal runs are normalized without a numeric size limit.
func chassisIDSortKey(id string) []chassisIDSortPart {
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	var parts []chassisIDSortPart
	cursor := 0
	for {
		start := -1
		for i := cursor; i < len(id); i++ {
			if isDigit(id[i]) {
				start = i
				break
			}
		}
		if start < 0 {
			break
		}
		parts = append(parts, chassisIDSortPart{text: strings.ToLower(id[cursor:start])})
		end := len(id)
		for i := start; i < len(id); i++ {
			if !isDigit(id[i]) {
				end = i
				break
			}
		}
		digits := strings.TrimLeft(id[start:end], "0")
		if digits == "" {
			digits = "0"
		}
		parts = append(parts, chassisIDSortPart{number: true, text: digits})
		cursor = end
	}
	return append(parts, chassisIDSortPart{text: strings.ToLower(id[cursor:])})
}

func chassisIDSortKeyString(parts []chassisIDSortPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.number {
			b.WriteString("\x00N")
		} else {
			b.WriteString("\x00T")
		}
		b.WriteString(p.text)
	}
	return b.String()
}

// hostChassisIDsByDpuSerial is `host_chassis_ids_by_dpu_serial`: one usable
// parent `Chassis.id` for each host reported DPU serial. A blank identity or
// conflicting IDs for one serial become nil.
func hostChassisIDsByDpuSerial(report *explorermodel.EndpointExplorationReport) map[string]*string {
	chassisIDs := map[string]*string{}
	for i := range report.Chassis {
		chassis := &report.Chassis[i]
		for _, record := range hostDpuInventoryRecords(chassis) {
			serial, ok := record.serial()
			if !ok {
				continue
			}
			var candidate *string
			if id := strings.TrimSpace(chassis.ID); id != "" {
				candidate = &id
			}
			existing, seen := chassisIDs[serial]
			if !seen {
				chassisIDs[serial] = candidate
				continue
			}
			if (existing == nil) != (candidate == nil) || (existing != nil && *existing != *candidate) {
				chassisIDs[serial] = nil
			}
		}
	}
	return chassisIDs
}

// assignHostChassisIDs is `assign_host_chassis_ids`.
func assignHostChassisIDs(hostReport *explorermodel.EndpointExplorationReport, dpus []explorermodel.ExploredDpu) {
	chassisIDs := hostChassisIDsByDpuSerial(hostReport)
	for i := range dpus {
		dpus[i].HostChassisID = nil
		if serial, ok := dpus[i].Report.DpuPairingSerialNumber(); ok {
			dpus[i].HostChassisID = chassisIDs[serial]
		}
	}
}

// sortDpusByRedfishChassisID is `sort_dpus_by_redfish_chassis_id`.
// Validation precedes mutation, so every failure leaves the order intact.
func sortDpusByRedfishChassisID(dpus []explorermodel.ExploredDpu) (*explorermodel.HostPrimaryInterfaceSelection, error) {
	keys := make([][]chassisIDSortPart, len(dpus))
	for i := range dpus {
		if dpus[i].HostChassisID == nil || *dpus[i].HostChassisID == "" {
			return nil, errMissingChassisID
		}
		keys[i] = chassisIDSortKey(*dpus[i].HostChassisID)
	}
	unique := map[string]struct{}{}
	for _, key := range keys {
		s := chassisIDSortKeyString(key)
		if _, dup := unique[s]; dup {
			return nil, errDuplicateChassisID
		}
		unique[s] = struct{}{}
	}

	order := make([]int, len(dpus))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return compareChassisIDSortKeys(keys[order[i]], keys[order[j]]) < 0 })
	first := &dpus[order[0]]
	if first.HostPfMacAddress == nil {
		return nil, errMissingHostPfMac
	}
	mac := *first.HostPfMacAddress
	ordered := make([]explorermodel.ExploredDpu, len(dpus))
	for i, index := range order {
		ordered[i] = dpus[index]
	}
	copy(dpus, ordered)
	return &explorermodel.HostPrimaryInterfaceSelection{MacAddress: mac, Source: explorermodel.BootSourceRedfishChassisID}, nil
}

// sortDpusByRedfishSerial is `sort_dpus_by_redfish_serial`: the stable,
// case-insensitive serial fallback.
func sortDpusByRedfishSerial(dpus []explorermodel.ExploredDpu) *explorermodel.HostPrimaryInterfaceSelection {
	key := func(dpu *explorermodel.ExploredDpu) string {
		// Rust indexes `systems[0]`; a DPU report always has a system.
		if len(dpu.Report.Systems) == 0 || dpu.Report.Systems[0].SerialNumber == nil {
			return ""
		}
		return strings.ToLower(*dpu.Report.Systems[0].SerialNumber)
	}
	sort.SliceStable(dpus, func(i, j int) bool { return key(&dpus[i]) < key(&dpus[j]) })
	if len(dpus) == 0 || dpus[0].HostPfMacAddress == nil {
		return nil
	}
	return &explorermodel.HostPrimaryInterfaceSelection{MacAddress: *dpus[0].HostPfMacAddress, Source: explorermodel.BootSourceRedfishSerialNumber}
}

type reportSelectionOrdering int

const (
	selectionApplied reportSelectionOrdering = iota
	selectionNoDpus
	selectionMismatch
)

// applyReportSelection is `apply_report_selection`: move the selected DPU to
// the primary position.
func applyReportSelection(dpus []explorermodel.ExploredDpu, mac nettype.MAC) reportSelectionOrdering {
	position := slices.IndexFunc(dpus, func(dpu explorermodel.ExploredDpu) bool {
		// `host_pf_mac_address.unwrap_or_default()`: a missing MAC compares
		// as 00:00:00:00:00:00.
		var pf nettype.MAC
		if dpu.HostPfMacAddress != nil {
			pf = *dpu.HostPfMacAddress
		}
		return pf == mac
	})
	if position < 0 {
		if len(dpus) == 0 {
			return selectionNoDpus
		}
		return selectionMismatch
	}
	if position != 0 {
		// `dpus[..=position].rotate_right(1)`.
		selected := dpus[position]
		copy(dpus[1:position+1], dpus[:position])
		dpus[0] = selected
	}
	return selectionApplied
}

// bootInterfaceSelectedEvent is `BootInterfaceSelected::from_selection_source`:
// only the sources site explorer produces yield an event.
func bootInterfaceSelectedEvent(selection *explorermodel.HostPrimaryInterfaceSelection, ep *Endpoint, dpus []explorermodel.ExploredDpu) *BootInterfaceSelected {
	switch selection.Source {
	case explorermodel.BootSourceExpectedMachine, explorermodel.BootSourceRedfishUefiPci,
		explorermodel.BootSourceRedfishChassisID, explorermodel.BootSourceRedfishSerialNumber:
	default:
		return nil
	}
	event := &BootInterfaceSelected{Source: selection.Source, HostBmcIP: ep.Address.String(), DpuCount: len(dpus), MacAddress: selection.MacAddress}
	if len(dpus) > 0 && len(dpus[0].Report.Systems) > 0 {
		event.PrimarySerial = dpus[0].Report.Systems[0].SerialNumber
	}
	return event
}

// buildManagedHost is `build_managed_host`. ok is false when the selected
// boot MAC does not match the discovered DPUs.
func buildManagedHost(ep *Endpoint, dpus []explorermodel.ExploredDpu, policy HostDpuPolicy, declaredPrimary *nettype.MAC,
	bootInterfaces *HostBootInterfaces, metrics *Metrics, emit func(BootInterfaceSelected)) (explorermodel.ExploredManagedHost, *explorermodel.HostPrimaryInterfaceSelection, bool) {
	// Join each DPU to its host `Chassis.id` by pairing serial before any
	// fallback order is chosen.
	assignHostChassisIDs(ep.Report, dpus)

	// ExpectedMachine and complete UEFI PCI evidence resolve the order
	// before either provisional Redfish fallback is considered.
	orderResolved := false
	selection := ep.Report.SelectHostPrimaryInterface(dpus, declaredPrimary)
	if selection != nil {
		bootInterfaces.Add(ep, selection.MacAddress)
		switch applyReportSelection(dpus, selection.MacAddress) {
		case selectionApplied:
			orderResolved = true
		case selectionNoDpus:
		case selectionMismatch:
			macs := make([]string, len(dpus))
			for i := range dpus {
				if dpus[i].HostPfMacAddress != nil {
					macs[i] = dpus[i].HostPfMacAddress.String()
				}
			}
			slog.Error("MAC address not found in discovered DPU list",
				"mac_address", selection.MacAddress, "discovered_dpu_mac_addresses", strings.Join(macs, ","),
				"host_bmc_ip_address", ep.Address)
			metrics.blocker(BlockerBootInterfaceMacMismatch)
			return explorermodel.ExploredManagedHost{}, nil, false
		}
	}

	if !orderResolved && len(dpus) > 1 {
		if chassisSelection, err := sortDpusByRedfishChassisID(dpus); err == nil {
			selection = chassisSelection
			orderResolved = true
		} else {
			slog.Debug("Cannot order DPUs using Redfish chassis IDs; falling back to Redfish serial numbers",
				"host_bmc_ip_address", ep.Address, "error", err)
		}
	}

	if !orderResolved {
		// Serial ordering is the deterministic fallback.
		if serialSelection := sortDpusByRedfishSerial(dpus); serialSelection != nil {
			selection = serialSelection
		}
	}

	// One selection event for a managed host with several DPUs.
	if len(dpus) > 1 && policy == PolicyManage && selection != nil && emit != nil {
		if event := bootInterfaceSelectedEvent(selection, ep, dpus); event != nil {
			emit(*event)
		}
	}

	// A `Nic` host is registered as zero-DPU even if matching found DPUs.
	// `Ignore` hosts never reach this function.
	switch policy {
	case PolicyNic:
		metrics.signal(SignalRegisteredZeroDpuForNic)
		dpus = []explorermodel.ExploredDpu{}
	case PolicyIgnore:
		panic("ignored-DPU hosts should have already returned early")
	}

	return explorermodel.ExploredManagedHost{HostBmcIP: ep.Address, Dpus: dpus}, selection, true
}

// IdentifyManagedHosts is `MachineCreator::identify_managed_hosts`: build
// managed hosts and boot-interface updates from configured candidates.
// Unmatched observations are returned for independent reconciliation. emit
// receives the `BootInterfaceSelected` events and may be nil.
func IdentifyManagedHosts(candidates []ConfiguredIngestionCandidate, metrics *Metrics, emit func(BootInterfaceSelected)) ([]IdentifiedManagedHost, *HostBootInterfaces, []*Endpoint) {
	var managedHosts []IdentifiedManagedHost
	bootInterfaces := &HostBootInterfaces{}
	var unmatched []*Endpoint
	for _, candidate := range candidates {
		ep := candidate.Endpoint
		var (
			host      explorermodel.ExploredManagedHost
			selection *explorermodel.HostPrimaryInterfaceSelection
			ok        bool
		)
		if candidate.HostDpuPolicy == PolicyIgnore {
			// Keep the DPU slice empty so ignored DPU PFs cannot become
			// fallback primaries, while still refreshing a declared host NIC.
			selection = ep.Report.SelectHostPrimaryInterface(nil, candidate.DeclaredPrimary)
			if selection != nil {
				bootInterfaces.Add(ep, selection.MacAddress)
			}
			host, ok = explorermodel.ExploredManagedHost{HostBmcIP: ep.Address, Dpus: []explorermodel.ExploredDpu{}}, true
		} else {
			host, selection, ok = buildManagedHost(ep, candidate.Dpus, candidate.HostDpuPolicy, candidate.DeclaredPrimary, bootInterfaces, metrics, emit)
		}
		if ok {
			managedHosts = append(managedHosts, IdentifiedManagedHost{ExploredHost: host, Report: ep.Report, PrimaryInterfaceSelection: selection})
			metrics.ExplorationIdentifiedManagedHosts++
		} else {
			unmatched = append(unmatched, ep)
		}
	}
	return managedHosts, bootInterfaces, unmatched
}
