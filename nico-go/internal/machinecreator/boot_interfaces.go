package machinecreator

import (
	"context"
	"log/slog"
	"net/netip"
	"sort"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/site-explorer/src/boot_interfaces.rs.

type hostBootInterface struct {
	address       netip.Addr
	bootInterface explorermodel.MachineBootInterface
}

// HostBootInterfaces is `HostBootInterfaces`: the selected boot interfaces
// for host endpoints.
type HostBootInterfaces struct{ interfaces []hostBootInterface }

// Add is `HostBootInterfaces::add`. A MAC without a Redfish interface id in
// the report must not replace the stored pair, so it is dropped.
func (b *HostBootInterfaces) Add(endpoint *Endpoint, mac nettype.MAC) {
	if id, ok := endpoint.Report.FindInterfaceIDForMac(mac); ok {
		b.interfaces = append(b.interfaces, hostBootInterface{endpoint.Address, explorermodel.MachineBootInterface{MacAddress: mac, InterfaceID: id}})
		return
	}
	slog.Debug("boot interface MAC has no matching Redfish interface id in the report; keeping last-known-good stored boot interface",
		"bmc_ip_address", endpoint.Address, "mac_address", mac)
}

// Persist is `HostBootInterfaces::persist`: write each selection to its
// `explored_endpoints` row, in address order to avoid deadlocks.
func (b *HostBootInterfaces) Persist(ctx context.Context, q Querier) error {
	sort.SliceStable(b.interfaces, func(i, j int) bool { return b.interfaces[i].address.Less(b.interfaces[j].address) })
	for _, iface := range b.interfaces {
		if err := setExploredEndpointBootInterface(ctx, q, iface.address, &iface.bootInterface); err != nil {
			return err
		}
	}
	return nil
}

// NicBootInterfaces is `NicBootInterfaces`: complete MAC/Redfish id pairs
// from all explored host NICs.
type NicBootInterfaces struct {
	interfaces []explorermodel.MachineBootInterface
}

// NewNicBootInterfaces is `NicBootInterfaces::new`. Rust walks the hosts in
// hash order; here they are walked in address order.
func NewNicBootInterfaces(exploredHosts map[netip.Addr]*Endpoint) *NicBootInterfaces {
	out := &NicBootInterfaces{}
	for _, addr := range sortedAddrs(exploredHosts) {
		ep := exploredHosts[addr]
		for i := range ep.Report.Systems {
			for j := range ep.Report.Systems[i].EthernetInterfaces {
				iface := &ep.Report.Systems[i].EthernetInterfaces[j]
				// `MachineBootInterface::from_parts`: both parts present
				// and the interface id non-empty.
				hasID := iface.ID != nil && *iface.ID != ""
				if iface.MACAddress != nil && hasID {
					out.interfaces = append(out.interfaces, explorermodel.MachineBootInterface{MacAddress: *iface.MACAddress, InterfaceID: *iface.ID})
				} else if iface.MACAddress != nil || hasID {
					slog.Info("site-explorer: cannot build host NIC boot interface from MAC and interface id; skipping",
						"bmc_ip_address", ep.Address)
				}
			}
		}
	}
	return out
}

// Persist is `NicBootInterfaces::persist`: record each host NIC's Redfish id
// on its machine_interfaces row and on a pending predicted interface.
func (b *NicBootInterfaces) Persist(ctx context.Context, q Querier) error {
	for i := range b.interfaces {
		bi := &b.interfaces[i]
		if err := setInterfaceBootInterfaceID(ctx, q, bi.MacAddress, bi.InterfaceID); err != nil {
			return err
		}
		if err := setPredictedBootInterfaceID(ctx, q, bi.MacAddress, bi.InterfaceID); err != nil {
			return err
		}
	}
	return nil
}

// initialSelectionSource is `initial_selection_source`: ExpectedMachine when
// the declared MAC became durable, otherwise the report source only when its
// MAC matches the durable target, otherwise LegacyUnknown.
func initialSelectionSource(targetMac nettype.MAC, reportSelection *explorermodel.HostPrimaryInterfaceSelection, declaredPrimary *nettype.MAC) explorermodel.BootInterfaceSelectionSource {
	if declaredPrimary != nil && *declaredPrimary == targetMac {
		return explorermodel.BootSourceExpectedMachine
	}
	if reportSelection != nil && reportSelection.MacAddress == targetMac {
		return reportSelection.Source
	}
	return explorermodel.BootSourceLegacyUnknown
}
