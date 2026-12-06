package siteexplorer

import (
	"log/slog"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// ExploredEndpointIndex is Rust's `ExploredEndpointIndex`
// (explored_endpoint_index.rs): the endpoints explored before this
// iteration, the scannable machine interfaces, and the expected machines,
// switches and power shelves matched to those interfaces by BMC MAC.
type ExploredEndpointIndex struct {
	exploredUnderlayInterfaces map[nettype.MAC]*MachineInterface
	exploredEndpoints          map[netip.Addr]*explorermodel.ExploredEndpoint
	expected                   map[nettype.MAC]*ExpectedEntity

	underlayInterfacesAddrIndex   map[netip.Addr]nettype.MAC
	exploredMachinesAddrIndex     map[netip.Addr]nettype.MAC
	exploredPowerShelvesAddrIndex map[netip.Addr]nettype.MAC
	exploredSwitchesAddrIndex     map[netip.Addr]nettype.MAC
}

// NewExploredEndpointIndex is `ExploredEndpointIndex::builder(...)` followed
// by `with_expected_machines`, `with_expected_switches`,
// `with_expected_power_shelves` and `build`, in the order the site explorer
// calls them.
func NewExploredEndpointIndex(
	exploredEndpoints []explorermodel.ExploredEndpoint,
	exploredUnderlayInterfaces []MachineInterface,
	machines []ExpectedMachine,
	switches []ExpectedSwitch,
	powerShelves []ExpectedPowerShelf,
) *ExploredEndpointIndex {
	x := &ExploredEndpointIndex{
		exploredUnderlayInterfaces:    make(map[nettype.MAC]*MachineInterface, len(exploredUnderlayInterfaces)),
		exploredEndpoints:             make(map[netip.Addr]*explorermodel.ExploredEndpoint, len(exploredEndpoints)),
		expected:                      map[nettype.MAC]*ExpectedEntity{},
		underlayInterfacesAddrIndex:   map[netip.Addr]nettype.MAC{},
		exploredMachinesAddrIndex:     map[netip.Addr]nettype.MAC{},
		exploredPowerShelvesAddrIndex: map[netip.Addr]nettype.MAC{},
		exploredSwitchesAddrIndex:     map[netip.Addr]nettype.MAC{},
	}
	for i := range exploredUnderlayInterfaces {
		iface := &exploredUnderlayInterfaces[i]
		x.exploredUnderlayInterfaces[iface.MacAddress] = iface
	}
	for _, iface := range x.exploredUnderlayInterfaces {
		for _, addr := range iface.Addresses {
			x.underlayInterfacesAddrIndex[addr] = iface.MacAddress
		}
	}
	for i := range exploredEndpoints {
		e := &exploredEndpoints[i]
		x.exploredEndpoints[e.Address] = e
	}

	for i := range machines {
		machine := &machines[i]
		if iface, ok := x.exploredUnderlayInterfaces[machine.BmcMacAddress]; ok {
			for _, addr := range iface.Addresses {
				x.exploredMachinesAddrIndex[addr] = machine.BmcMacAddress
			}
		}
		x.expected[machine.BmcMacAddress] = &ExpectedEntity{Machine: machine}
	}
	for i := range switches {
		sw := &switches[i]
		slog.Info("loaded expected switch from database",
			"bmc_mac_address", sw.BmcMacAddress.String(), "switch_name", sw.MetadataName)
		if iface, ok := x.exploredUnderlayInterfaces[sw.BmcMacAddress]; ok {
			slog.Info("matched interface to expected switch",
				"interface_mac_address", iface.MacAddress.String(),
				"expected_switch_mac_address", sw.BmcMacAddress.String())
			for _, addr := range iface.Addresses {
				x.exploredSwitchesAddrIndex[addr] = sw.BmcMacAddress
			}
		}
		x.expected[sw.BmcMacAddress] = &ExpectedEntity{Switch: sw}
	}
	for i := range powerShelves {
		shelf := &powerShelves[i]
		slog.Info("loaded expected power shelf from database",
			"bmc_mac_address", shelf.BmcMacAddress.String(), "power_shelf_name", shelf.MetadataName)
		if iface, ok := x.exploredUnderlayInterfaces[shelf.BmcMacAddress]; ok {
			slog.Info("matched interface to expected power shelf",
				"interface_mac_address", iface.MacAddress.String(),
				"expected_power_shelf_mac_address", shelf.BmcMacAddress.String())
			for _, addr := range iface.Addresses {
				x.exploredPowerShelvesAddrIndex[addr] = shelf.BmcMacAddress
			}
		}
		x.expected[shelf.BmcMacAddress] = &ExpectedEntity{PowerShelf: shelf}
	}
	return x
}

// ExploredEndpoints is `explored_endpoints`: the endpoints loaded at the
// start of the iteration, by address.
func (x *ExploredEndpointIndex) ExploredEndpoints() map[netip.Addr]*explorermodel.ExploredEndpoint {
	return x.exploredEndpoints
}

// Expected is `expected`: every expected entity by BMC MAC.
func (x *ExploredEndpointIndex) Expected() map[nettype.MAC]*ExpectedEntity { return x.expected }

// UnderlayInterface is `underlay_interface`: the scannable interface holding
// addr, or nil.
func (x *ExploredEndpointIndex) UnderlayInterface(addr netip.Addr) *MachineInterface {
	mac, ok := x.underlayInterfacesAddrIndex[addr]
	if !ok {
		return nil
	}
	return x.exploredUnderlayInterfaces[mac]
}

// MatchedExpected is `matched_expected`: the expected entity whose BMC
// interface holds addr; machines win over power shelves, which win over
// switches.
func (x *ExploredEndpointIndex) MatchedExpected(addr netip.Addr) *ExpectedEntity {
	mac, ok := x.exploredMachinesAddrIndex[addr]
	if !ok {
		mac, ok = x.exploredPowerShelvesAddrIndex[addr]
	}
	if !ok {
		mac, ok = x.exploredSwitchesAddrIndex[addr]
	}
	if !ok {
		return nil
	}
	return x.expected[mac]
}

// MatchedExpectedMachine is `matched_expected_machine`.
func (x *ExploredEndpointIndex) MatchedExpectedMachine(addr netip.Addr) *ExpectedMachine {
	mac, ok := x.exploredMachinesAddrIndex[addr]
	if !ok {
		return nil
	}
	if e := x.expected[mac]; e != nil {
		return e.Machine
	}
	return nil
}

// MatchedExpectedPowerShelf is `matched_expected_power_shelf`.
func (x *ExploredEndpointIndex) MatchedExpectedPowerShelf(addr netip.Addr) *ExpectedPowerShelf {
	mac, ok := x.exploredPowerShelvesAddrIndex[addr]
	if !ok {
		return nil
	}
	if e := x.expected[mac]; e != nil {
		return e.PowerShelf
	}
	return nil
}

// MatchedExpectedSwitch is `matched_expected_switch`.
func (x *ExploredEndpointIndex) MatchedExpectedSwitch(addr netip.Addr) *ExpectedSwitch {
	mac, ok := x.exploredSwitchesAddrIndex[addr]
	if !ok {
		return nil
	}
	if e := x.expected[mac]; e != nil {
		return e.Switch
	}
	return nil
}

// UnexploredEndpoint is one `(IpAddr, &MachineInterfaceSnapshot)` pair of
// `get_unexplored_endpoints`.
type UnexploredEndpoint struct {
	Address   netip.Addr
	Interface *MachineInterface
}

// UnexploredEndpoints is `get_unexplored_endpoints`: the scannable addresses
// without an explored endpoint, in no particular order.
func (x *ExploredEndpointIndex) UnexploredEndpoints() []UnexploredEndpoint {
	var out []UnexploredEndpoint
	for address, mac := range x.underlayInterfacesAddrIndex {
		if _, explored := x.exploredEndpoints[address]; explored {
			continue
		}
		iface, ok := x.exploredUnderlayInterfaces[mac]
		if !ok {
			panic("BUG: index is inconsistent, explored_underlay_interfaces and underlay_interfaces_addr_index do not match")
		}
		out = append(out, UnexploredEndpoint{Address: address, Interface: iface})
	}
	return out
}

// ExpectedHostsPerRack is `expected_hosts_per_rack`.
func (x *ExploredEndpointIndex) ExpectedHostsPerRack() map[string]int {
	counts := map[string]int{}
	for _, expected := range x.expected {
		if expected.Machine != nil && expected.Machine.RackID != nil {
			counts[*expected.Machine.RackID]++
		}
	}
	return counts
}

// AllMatchedExpectedMachines is `all_matched_expected_machines`: the
// expected machines whose BMC MAC has a scannable interface.
func (x *ExploredEndpointIndex) AllMatchedExpectedMachines() map[nettype.MAC]*ExpectedMachine {
	out := map[nettype.MAC]*ExpectedMachine{}
	for mac, expected := range x.expected {
		if expected.Machine == nil {
			continue
		}
		if _, ok := x.exploredUnderlayInterfaces[mac]; ok {
			out[mac] = expected.Machine
		}
	}
	return out
}
