package bmcexplorer

import (
	"context"
	"encoding/binary"
	"slices"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file ports crates/bmc-explorer/src/chassis.rs and network_adapter.rs.

const liteonChassisManufacturer = "LITE-ON TECHNOLOGY CORP."

// chassisConfig is chassis::Config.
type chassisConfig struct {
	collectChassisAssembly func(chassis jmap) bool
	needNetworkDeviceFns   bool
	// lazyFetch, when set, fetches members one link at a time and keeps only
	// those whose odata id it accepts.
	lazyFetch           func(odataID string) bool
	skipNotFoundMembers bool
}

type exploredAdapter struct {
	adapter   jmap
	functions []jmap
	// hasFunctions distinguishes "not fetched / none" from an empty list.
	hasFunctions bool
	ports        []jmap
}

type liteonPowerSupply struct {
	id         string
	serial     *string
	powerState *bool
}

type deltaPowerSupply struct {
	id         string
	powerState *bool
}

type exploredChassis struct {
	chassis  jmap
	adapters []*exploredAdapter
	// assemblies are the Assembly resource's inline `Assemblies` entries.
	assemblies    []jmap
	liteonPSUs    []liteonPowerSupply
	hasLiteonPSUs bool
	deltaPSUs     []deltaPowerSupply
	hasDeltaPSUs  bool
}

func (c *exploredChassis) id() string { s, _ := jStr(c.chassis, "Id"); return s }

func (c *exploredChassis) manufacturer() (string, bool) { return jStr(c.chassis, "Manufacturer") }
func (c *exploredChassis) model() (string, bool)        { return jStr(c.chassis, "Model") }

type exploredChassisCollection struct {
	members []*exploredChassis
}

// exploreChassisCollection is ExploredChassisCollection::explore.
func exploreChassisCollection(ctx context.Context, root *nvServiceRoot, cfg *chassisConfig) (*exploredChassisCollection, *crawlErr) {
	members, err := fetchChassisMembers(ctx, root, cfg)
	if err != nil {
		return nil, err
	}
	out := &exploredChassisCollection{}
	for _, m := range members {
		c, err := exploreChassis(ctx, root.bmc, m, cfg)
		if err != nil {
			return nil, err
		}
		out.members = append(out.members, c)
	}
	return out, nil
}

func fetchChassisMembers(ctx context.Context, root *nvServiceRoot, cfg *chassisConfig) ([]jmap, *crawlErr) {
	if cfg.lazyFetch != nil {
		return fetchChassisMemberLinks(ctx, root, cfg)
	}
	bmc := root.bmc
	nav := root.rootNav("Chassis")
	if nav == nil {
		return nil, notProvided("chassis collection")
	}
	collection, err := bmc.expandProperty(ctx, nav)
	if err != nil {
		return nil, nvCtx("chassis collection", err)
	}
	members, err := bmc.resolveMembers(ctx, collection, nil)
	if err == nil {
		return members, nil
	}
	if cfg.skipNotFoundMembers && nvErrorClass(err) == classNotFound {
		return fetchChassisMemberLinks(ctx, root, cfg)
	}
	return nil, nvCtx("chassis collection members", err)
}

// fetchChassisMemberLinks is fetch_member_links over ServiceRoot::
// chassis_links: the collection is read without `$expand` and only when the
// root itself names it.
func fetchChassisMemberLinks(ctx context.Context, root *nvServiceRoot, cfg *chassisConfig) ([]jmap, *crawlErr) {
	bmc := root.bmc
	nav := jObj(root.root, "Chassis")
	if nav == nil {
		return nil, notProvided("chassis collection")
	}
	collection, err := bmc.navGet(ctx, nav)
	if err != nil {
		return nil, nvCtx("chassis collection", err)
	}
	var out []jmap
	for _, link := range bmc.memberNavs(collection, nil) {
		id := odataID(link)
		if cfg.lazyFetch != nil && !cfg.lazyFetch(id) {
			continue
		}
		chassis, err := bmc.get(ctx, id)
		if err != nil {
			if cfg.skipNotFoundMembers && nvErrorClass(err) == classNotFound {
				continue
			}
			return nil, nvCtx("chassis collection member", err)
		}
		out = append(out, chassis)
	}
	return out, nil
}

// exploreChassis is ExploredChassis::explore.
func exploreChassis(ctx context.Context, bmc *nvBmc, chassis jmap, cfg *chassisConfig) (*exploredChassis, *crawlErr) {
	out := &exploredChassis{chassis: chassis}

	// ExploredNetworkAdapterCollection::explore.
	if nav := jObj(chassis, "NetworkAdapters"); nav != nil {
		adapters, err := bmc.collectionMembers(ctx, nav)
		if err != nil {
			return nil, nvCtx("chassis network adapters", err)
		}
		for _, a := range adapters {
			ea := &exploredAdapter{adapter: a}
			if cfg.needNetworkDeviceFns {
				if fnNav := jObj(a, "NetworkDeviceFunctions"); fnNav != nil {
					collection, err := bmc.expandProperty(ctx, fnNav)
					if err != nil {
						return nil, nvCtx("network device function collection", err)
					}
					fns, err := bmc.resolveMembers(ctx, collection, nil)
					if err != nil {
						return nil, nvCtx("network device function collection members", err)
					}
					ea.functions, ea.hasFunctions = fns, true
				}
			}
			out.adapters = append(out.adapters, ea)
		}
	}

	if cfg.collectChassisAssembly != nil && cfg.collectChassisAssembly(chassis) {
		if nav := jObj(chassis, "Assembly"); nav != nil {
			assembly, err := bmc.expandProperty(ctx, nav)
			if err != nil {
				return nil, nvCtx("chassis assembly", err)
			}
			if entries, ok := jArr(assembly, "Assemblies"); ok {
				for _, e := range entries {
					m := asMap(e)
					if m == nil {
						continue
					}
					data, err := bmc.navGet(ctx, m)
					if err != nil {
						return nil, nvCtx("chassis assemblies", err)
					}
					out.assemblies = append(out.assemblies, data)
				}
			}
		}
	}

	// oem_liteon_power_supply_links: only LiteOn chassis with a power
	// subsystem that names its supplies.
	if mfg, ok := out.manufacturer(); ok && mfg == liteonChassisManufacturer {
		if psNav := jObj(chassis, "PowerSubsystem"); psNav != nil {
			subsystem, err := bmc.navGet(ctx, psNav)
			if err != nil {
				return nil, nvCtx("LiteOn power supply links", err)
			}
			if supplies := jObj(subsystem, "PowerSupplies"); supplies != nil {
				collection, err := bmc.get(ctx, odataID(supplies))
				if err != nil {
					return nil, nvCtx("LiteOn power supply links", err)
				}
				out.hasLiteonPSUs = true
				for _, link := range bmc.memberNavs(collection, nil) {
					ps, err := bmc.get(ctx, odataID(link))
					if err != nil {
						return nil, nvCtx("LiteOn power supply", err)
					}
					id, _ := jStr(ps, "Id")
					out.liteonPSUs = append(out.liteonPSUs, liteonPowerSupply{
						id: id, serial: jStrPtr(ps, "SerialNumber"), powerState: jBoolPtr(ps, "PowerState"),
					})
				}
			}
		}
	}

	if mfg, ok := out.manufacturer(); ok && strings.Contains(strings.ToLower(mfg), "delta") {
		out.hasDeltaPSUs = true
		// Chassis::power_supplies.
		if psNav := jObj(chassis, "PowerSubsystem"); psNav != nil {
			subsystem, err := bmc.navGet(ctx, psNav)
			if err != nil {
				return nil, nvCtx("Delta power supplies", err)
			}
			if supplies := jObj(subsystem, "PowerSupplies"); supplies != nil {
				members, err := bmc.collectionMembers(ctx, supplies)
				if err != nil {
					return nil, nvCtx("Delta power supplies", err)
				}
				for _, ps := range members {
					id, _ := jStr(ps, "Id")
					out.deltaPSUs = append(out.deltaPSUs, deltaPowerSupply{
						id:         id,
						powerState: jBoolPtr(jPath(ps, "Oem", "deltaenergysystems"), "Power"),
					})
				}
			}
		}
	}
	return out, nil
}

// fetchPorts is ExploredNetworkAdapter::fetch_ports: every Port the adapter
// can read; a failure is not fatal because Port inventory is supplemental.
func (a *exploredAdapter) fetchPorts(ctx context.Context, bmc *nvBmc) {
	nav := jObj(a.adapter, "Ports")
	if nav == nil {
		return
	}
	collection, err := bmc.expandProperty(ctx, nav)
	if err != nil {
		return
	}
	for _, link := range bmc.memberNavs(collection, nil) {
		port, err := bmc.get(ctx, odataID(link))
		if err != nil {
			continue
		}
		a.ports = append(a.ports, port)
	}
}

func (a *exploredAdapter) findByMAC(mac nettype.MAC) jmap {
	for _, f := range a.functions {
		if s, ok := jStr(jObj(f, "Ethernet"), "PermanentMACAddress"); ok {
			if parsed, err := nettype.ParseMAC(s); err == nil && parsed == mac {
				return f
			}
		}
	}
	return nil
}

// portMACAddresses is ExploredNetworkAdapter::port_mac_addresses: the
// standard AssociatedMACAddresses, else Lenovo's OEM PhysicalPortMacAddress;
// malformed values are skipped, duplicates keep first-seen order.
func (a *exploredAdapter) portMACAddresses() []nettype.MAC {
	var result []nettype.MAC
	for _, port := range a.ports {
		var macs []nettype.MAC
		if addrs, ok := jArr(jObj(port, "Ethernet"), "AssociatedMACAddresses"); ok {
			for _, v := range addrs {
				if s, ok := v.(string); ok {
					if mac, err := nettype.ParseMAC(s); err == nil {
						macs = append(macs, mac)
					}
				}
			}
		}
		if len(macs) == 0 {
			oem := jObj(port, "Oem")
			if raw, present := oem["Lenovo"]; present {
				lenovo, isObj := raw.(map[string]any)
				if !isObj {
					// Rust fails to parse the Lenovo data and skips the port.
					continue
				}
				if s, ok := jStr(lenovo, "PhysicalPortMacAddress"); ok {
					if mac, err := nettype.ParseMAC(s); err == nil {
						macs = append(macs, mac)
					}
				}
			}
		}
		for _, mac := range macs {
			if !slices.Contains(result, mac) {
				result = append(result, mac)
			}
		}
	}
	return result
}

func (a *exploredAdapter) toModel() explorermodel.NetworkAdapter {
	id, _ := jStr(a.adapter, "Id")
	serial := ""
	if s, ok := jStr(a.adapter, "SerialNumber"); ok {
		serial = strings.TrimSpace(s)
	}
	return explorermodel.NetworkAdapter{
		ID:               id,
		Manufacturer:     jStrPtr(a.adapter, "Manufacturer"),
		Model:            jStrPtr(a.adapter, "Model"),
		PartNumber:       jStrPtr(a.adapter, "PartNumber"),
		SerialNumber:     &serial,
		PortMacAddresses: a.portMACAddresses(),
	}
}

// odataTypeDeclares is nv-redfish's oem::declares: "@odata.type" is
// "#<namespace>.<version>.<type>".
func odataTypeDeclares(m jmap, namespace, typeName string) bool {
	t, ok := jStr(m, "@odata.type")
	if !ok {
		return false
	}
	t = strings.TrimPrefix(t, "#")
	parts := strings.Split(t, ".")
	if len(parts) < 2 {
		return false
	}
	return parts[0] == namespace && parts[len(parts)-1] == typeName
}

func (c *exploredChassis) toModel() explorermodel.Chassis {
	out := explorermodel.Chassis{
		ID:           c.id(),
		Manufacturer: jStrPtr(c.chassis, "Manufacturer"),
		Model:        jStrPtr(c.chassis, "Model"),
		PartNumber:   jStrPtr(c.chassis, "PartNumber"),
		SerialNumber: jStrPtr(c.chassis, "SerialNumber"),
		SKU:          jStrPtr(c.chassis, "SKU"),
	}
	for _, a := range c.assemblies {
		memberID, _ := jStr(a, "MemberId")
		out.Assemblies = append(out.Assemblies, explorermodel.ChassisAssembly{
			MemberID: memberID, Name: jStrPtr(a, "Name"), Model: jStrPtr(a, "Model"), SerialNumber: jStrPtr(a, "SerialNumber"),
		})
	}
	for _, a := range c.adapters {
		out.NetworkAdapters = append(out.NetworkAdapters, a.toModel())
	}
	// oem_nvidia_cbc: the Nvidia OEM object when it declares itself a
	// NvidiaChassis NvidiaCBCChassis.
	if nvidia := jPath(c.chassis, "Oem", "Nvidia"); nvidia != nil && odataTypeDeclares(nvidia, "NvidiaChassis", "NvidiaCBCChassis") {
		i32 := func(key string) *int32 {
			if v, ok := jInt(nvidia, key); ok {
				return ptr(int32(v))
			}
			return nil
		}
		out.PhysicalSlotNumber = i32("ChassisPhysicalSlotNumber")
		out.ComputeTrayIndex = i32("ComputeTrayIndex")
		out.TopologyID = i32("TopologyId")
		out.RevisionID = i32("RevisionId")
	}
	return out
}

func (cc *exploredChassisCollection) toModel() []explorermodel.Chassis {
	out := make([]explorermodel.Chassis, 0, len(cc.members))
	for _, m := range cc.members {
		out = append(out, m.toModel())
	}
	return out
}

// fetchNetworkAdapterPorts fetches Port resources for the adapters of the
// chassis the primary system links to.
func (cc *exploredChassisCollection) fetchNetworkAdapterPorts(ctx context.Context, bmc *nvBmc, linkedChassisIDs []string) {
	for _, c := range cc.members {
		if slices.Contains(linkedChassisIDs, odataID(c.chassis)) {
			for _, a := range c.adapters {
				a.fetchPorts(ctx, bmc)
			}
		}
	}
}

func isDeltaPowershelfChassis(chassisID string, manufacturer *string) bool {
	id := strings.ToLower(chassisID)
	isShelf := id == "chassis"
	if !isShelf {
		if _, suffix, ok := strings.Cut(id, "power"); ok && strings.Contains(suffix, "shelf") {
			isShelf = true
		}
	}
	return isShelf && manufacturer != nil && strings.Contains(strings.ToLower(*manufacturer), "delta")
}

func isLiteonPowershelfChassis(chassisID string, manufacturer *string) bool {
	if manufacturer == nil {
		return chassisID == "powershelf"
	}
	return *manufacturer == liteonChassisManufacturer &&
		(chassisID == "powershelf" || chassisID == "chassis" || chassisID == "PowerShelf_0")
}

func (cc *exploredChassisCollection) liteonPowershelfChassis() *exploredChassis {
	for _, m := range cc.members {
		if isLiteonPowershelfChassis(m.id(), jStrPtr(m.chassis, "Manufacturer")) {
			return m
		}
	}
	return nil
}

func (cc *exploredChassisCollection) deltaPowershelfChassis() *exploredChassis {
	for _, m := range cc.members {
		if isDeltaPowershelfChassis(m.id(), jStrPtr(m.chassis, "Manufacturer")) {
			return m
		}
	}
	return nil
}

func (cc *exploredChassisCollection) isLiteonPowershelf() bool {
	return cc.liteonPowershelfChassis() != nil
}
func (cc *exploredChassisCollection) isDeltaPowershelf() bool {
	return cc.deltaPowershelfChassis() != nil
}

// powershelfPowerState is powershelf_power_state / LiteOnSuppliesState::
// to_model: all on, all off, otherwise unknown.
func powershelfPowerState(states []*bool) explorermodel.PowerState {
	if len(states) == 0 {
		return explorermodel.PowerStateUnknown
	}
	on, off := true, true
	for _, s := range states {
		on = on && s != nil && *s
		off = off && s != nil && !*s
	}
	switch {
	case on:
		return explorermodel.PowerStateOn
	case off:
		return explorermodel.PowerStateOff
	}
	return explorermodel.PowerStateUnknown
}

// liteonPowerState is liteon_power_state().map(to_model): the first chassis
// that has LiteOn supplies decides; ok is false when none has.
func (cc *exploredChassisCollection) liteonPowerState() (explorermodel.PowerState, bool) {
	for _, m := range cc.members {
		if !m.hasLiteonPSUs {
			continue
		}
		states := make([]*bool, 0, len(m.liteonPSUs))
		for _, ps := range m.liteonPSUs {
			states = append(states, ps.powerState)
		}
		return powershelfPowerState(states), true
	}
	return explorermodel.PowerStateUnknown, false
}

func (cc *exploredChassisCollection) deltaPowerState() explorermodel.PowerState {
	var states []*bool
	for _, m := range cc.members {
		if m.hasDeltaPSUs {
			for _, ps := range m.deltaPSUs {
				states = append(states, ps.powerState)
			}
		}
	}
	return powershelfPowerState(states)
}

// synthesizedPowershelfSystem is the computer system reported for a power
// shelf, which has none.
func (cc *exploredChassisCollection) synthesizedPowershelfSystem() explorermodel.ComputerSystem {
	member := cc.deltaPowershelfChassis()
	if member == nil {
		member = cc.liteonPowershelfChassis()
	}
	var out explorermodel.ComputerSystem
	if member != nil {
		out.ID = member.id()
		out.Manufacturer = jStrPtr(member.chassis, "Manufacturer")
		out.Model = jStrPtr(member.chassis, "Model")
		if s, ok := jStr(member.chassis, "SerialNumber"); ok {
			out.SerialNumber = ptr(strings.TrimSpace(s))
		}
	}
	if cc.isDeltaPowershelf() {
		out.PowerState = cc.deltaPowerState()
	} else {
		out.PowerState, _ = cc.liteonPowerState()
	}
	return out
}

func (cc *exploredChassisCollection) isGb300() bool {
	return slices.ContainsFunc(cc.members, func(m *exploredChassis) bool {
		mfg, _ := m.manufacturer()
		model, _ := m.model()
		return mfg == "NVIDIA" && model == "NVIDIA GB300"
	})
}

func (cc *exploredChassisCollection) isMgxC2() bool {
	return slices.ContainsFunc(cc.members, func(m *exploredChassis) bool {
		mfg, hasMfg := m.manufacturer()
		model, _ := m.model()
		part, _ := jStr(m.chassis, "PartNumber")
		return hasMfg && strings.EqualFold(mfg, "NVIDIA") &&
			(strings.HasPrefix(model, "PG535") || strings.Contains(part, "2G535"))
	})
}

func (cc *exploredChassisCollection) isLenovo() bool {
	return slices.ContainsFunc(cc.members, func(m *exploredChassis) bool {
		mfg, _ := m.manufacturer()
		return mfg == "Lenovo"
	})
}

func (cc *exploredChassisCollection) byID(id string) *exploredChassis {
	for _, m := range cc.members {
		if m.id() == id {
			return m
		}
	}
	return nil
}

func (cc *exploredChassisCollection) isBluefield2() bool {
	c := cc.byID("Card1")
	if c == nil {
		return false
	}
	mfg, _ := c.manufacturer()
	model, _ := c.model()
	return mfg == "Nvidia" && model == "Bluefield 2 SmartNIC Main Card"
}

func (cc *exploredChassisCollection) isBluefield4() bool {
	return slices.ContainsFunc(cc.members, func(m *exploredChassis) bool {
		model, _ := m.model()
		return model == "B4240" || model == "B4240V"
	})
}

// dpuCard1SerialNumber is dpu_card1_serial_number.
func (cc *exploredChassisCollection) dpuCard1SerialNumber() (*string, *crawlErr) {
	c := cc.byID("Card1")
	if c == nil {
		return nil, notProvided("chassis with id Card1")
	}
	return jStrPtr(c.chassis, "SerialNumber"), nil
}

const bf4Ndf0ToBaseMacOffset = 0x10

// dpuBf4Ndf0PermanentMAC derives a BF4's base MAC from the permanent MAC of
// its first network device function, which sits 0x10 above it.
func (cc *exploredChassisCollection) dpuBf4Ndf0PermanentMAC() *explorermodel.BaseMac {
	for _, path := range [][3]string{{"BlueField_0", "BlueField_NIC_0", "0"}, {"Card1", "Bluefield_NIC", "0"}} {
		c := cc.byID(path[0])
		if c == nil {
			continue
		}
		var adapter *exploredAdapter
		for _, a := range c.adapters {
			if id, _ := jStr(a.adapter, "Id"); id == path[1] {
				adapter = a
				break
			}
		}
		if adapter == nil || !adapter.hasFunctions {
			continue
		}
		for _, f := range adapter.functions {
			if id, _ := jStr(f, "Id"); id != path[2] {
				continue
			}
			s, ok := jStr(jObj(f, "Ethernet"), "PermanentMACAddress")
			if !ok {
				break
			}
			mac, err := nettype.ParseMAC(s)
			if err != nil {
				break
			}
			var buf [8]byte
			copy(buf[2:], mac[:])
			value := binary.BigEndian.Uint64(buf[:])
			if value < bf4Ndf0ToBaseMacOffset {
				return nil
			}
			binary.BigEndian.PutUint64(buf[:], value-bf4Ndf0ToBaseMacOffset)
			var derived nettype.MAC
			copy(derived[:], buf[2:])
			return ptr(explorermodel.BaseMac(derived))
		}
	}
	return nil
}

// pcieDevices collects the PCIe devices of the chassis the filter accepts.
func (cc *exploredChassisCollection) pcieDevices(ctx context.Context, bmc *nvBmc, filter func(*exploredChassis) bool) ([]jmap, *crawlErr) {
	var out []jmap
	for _, c := range cc.members {
		if !filter(c) {
			continue
		}
		nav := jObj(c.chassis, "PCIeDevices")
		if nav == nil {
			continue
		}
		collection, err := bmc.expandProperty(ctx, nav)
		if err != nil {
			return nil, nvCtx("chassis pcie devices", err)
		}
		devices, err := bmc.resolveMembers(ctx, collection, nil)
		if err != nil {
			return nil, nvCtx("chassis pcie devices members", err)
		}
		out = append(out, devices...)
	}
	return out, nil
}

// findAdapterByMAC is the chassis-wide ExploredNetworkAdapterCollection::
// find_by_mac: the network device function with that permanent MAC.
func (cc *exploredChassisCollection) findFunctionByMAC(mac nettype.MAC) jmap {
	for _, c := range cc.members {
		for _, a := range c.adapters {
			if f := a.findByMAC(mac); f != nil {
				return f
			}
		}
	}
	return nil
}
