package bmcexplorer

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file ports nv_generate_exploration_report and its helpers from
// crates/bmc-explorer/src/lib.rs.

// crawlConfig is bmc_explorer::Config.
type crawlConfig struct {
	bootInterfaceMAC *nettype.MAC
	retryTimeout     time.Duration
	// collectChassisAssembly: follow the Assembly link of a chassis this
	// accepts.
	collectChassisAssembly func(chassis jmap) bool
	// exploreDriveFirmware: read drive firmware versions from the primary
	// system's Storage subsystems.
	exploreDriveFirmware bool
}

func (r *nvServiceRoot) vendorIs(v string) bool  { s, ok := r.vendor(); return ok && s == v }
func (r *nvServiceRoot) productIs(p string) bool { s, ok := r.product(); return ok && s == p }

// isBf4Product is is_bf4_product.
func (r *nvServiceRoot) isBf4Product() bool {
	return r.productIs("B4240V") || r.productIs("BlueField-4")
}

// buildChassisExploreConfig is build_chassis_explore_config.
func buildChassisExploreConfig(root *nvServiceRoot, collectChassisAssembly func(jmap) bool) *chassisConfig {
	isNvidiaVendor := root.vendorIs("Nvidia") || root.vendorIs("NVIDIA")
	needBf4Fns := isNvidiaVendor && root.isBf4Product()
	skip := func(segment string) func(string) bool {
		return func(id string) bool { return rustLastSegment(id) != segment }
	}
	cfg := &chassisConfig{
		collectChassisAssembly: collectChassisAssembly,
		// Dell exploration needs NDF data for host-DPU pairing. BF4 needs
		// NDF0 PermanentMACAddress to derive the PF0 base MAC.
		needNetworkDeviceFns: root.vendorIs("Dell") || needBf4Fns,
		// Supermicro lists the RAID storage enclosure while the host is
		// rebooting but answers 404 for it until the controller is up.
		skipNotFoundMembers: root.vendorIs("Supermicro"),
	}
	switch {
	case needBf4Fns:
		// BlueField-4: the IRoT NIC chassis reports an invalid STATIC UUID.
		cfg.lazyFetch = skip("BlueField_IRoT_NIC_0")
	case root.vendorIs("NVIDIA") && root.productIs("GB BMC"):
		// GB200/GB300 host BMCs: the ERoT chassis intermittently times out.
		cfg.lazyFetch = skip("ERoT_BMC_0")
	case root.vendorIs("Nvidia") && root.productIs("BlueField-3 DPU"):
		// BlueField-3: the ERoT chassis sometimes hangs.
		cfg.lazyFetch = skip("Bluefield_ERoT")
	}
	return cfg
}

// rustLastSegment is ODataId::last_segment: the text after the last '/'.
func rustLastSegment(id string) string {
	return id[strings.LastIndexByte(id, '/')+1:]
}

// primarySystemIndex is primary_system_index: BMCs that list a host beside
// baseboards report a BIOS only on the host, so the first system after the
// first that reports one wins, otherwise the first.
func primarySystemIndex(systems []jmap) (int, bool) {
	if len(systems) == 0 {
		return 0, false
	}
	for i := 1; i < len(systems); i++ {
		if jObj(systems[i], "Bios") != nil {
			return i, true
		}
	}
	return 0, true
}

// primaryManagerIndex is primary_manager_index: the manager whose
// ManagerForServers links system, otherwise the first.
func primaryManagerIndex(managers []jmap, system jmap) (int, bool) {
	if len(managers) == 0 {
		return 0, false
	}
	if system != nil {
		systemID := odataID(system)
		for i, m := range managers {
			servers, _ := jArr(jObj(m, "Links"), "ManagerForServers")
			if slices.ContainsFunc(servers, func(s any) bool { return odataID(asMap(s)) == systemID }) {
				return i, true
			}
		}
	}
	return 0, true
}

// rootMembers fetches a service-root collection (Systems, Managers) and its
// members.
func rootMembers(ctx context.Context, root *nvServiceRoot, name, what string, suffixes []string) ([]jmap, *crawlErr) {
	nav := root.rootNav(name)
	if nav == nil {
		return nil, notProvided(what)
	}
	collection, err := root.bmc.expandProperty(ctx, nav)
	if err != nil {
		return nil, nvCtx(what, err)
	}
	members, err := root.bmc.resolveMembers(ctx, collection, suffixes)
	if err != nil {
		return nil, nvCtx(what+" members", err)
	}
	return members, nil
}

// applyCompositeBootOrderQuirk is nv-redfish-quirks' CompositeBootOrderEntries
// repair for NVIDIA "VR NVL72": a BootOrder entry "Boot0003: name" is the
// reference "Boot0003".
func applyCompositeBootOrderQuirk(root *nvServiceRoot, system jmap) {
	if !root.vendorIs("NVIDIA") || !root.productIs("VR NVL72") {
		return
	}
	order, ok := jArr(jObj(system, "Boot"), "BootOrder")
	if !ok {
		return
	}
	for i, entry := range order {
		if s, ok := entry.(string); ok {
			if ref, _, found := strings.Cut(s, ": "); found {
				order[i] = ref
			}
		}
	}
}

func modelServiceRoot(root *nvServiceRoot) *explorermodel.ServiceRoot {
	return &explorermodel.ServiceRoot{
		Vendor:  jStrPtr(root.root, "Vendor"),
		Product: jStrPtr(root.root, "Product"),
		OemKeys: root.oemKeys,
	}
}

func hardwareClass(root *nvServiceRoot, system *explorermodel.ComputerSystem) string {
	return explorermodel.DeriveHardwareClass(system, jStrPtr(root.root, "Vendor"), jStrPtr(root.root, "Product"))
}

// detectHwType is hw_type.
func detectHwType(root *nvServiceRoot, sys *exploredSystem, chassis *exploredChassisCollection) hwType {
	oemID := ""
	if len(root.oemKeys) > 0 {
		oemID = root.oemKeys[0]
	}
	// GB300 is an NVIDIA HGX platform identity, recognized by the GB300 GPU
	// chassis independent of the host BMC vendor; the ODM only selects the
	// variant.
	if chassis.isGb300() {
		switch {
		case chassis.isLenovo():
			return hwLenovoGb300
		case root.vendorIs("NVIDIA") && root.productIs("GB BMC"):
			return hwDgxGb300
		case root.vendorIs("Supermicro"):
			return hwSupermicroGb300
		}
	}
	if root.productIs("VR NVL72") {
		return hwVeraRubin
	}

	vendor, hasVendor := root.vendor()
	if !hasVendor && oemID == "Supermicro" {
		vendor, hasVendor = "Supermicro", true
	}
	if hasVendor {
		systemID := sys.id()
		switch vendor {
		case "AMI":
			if systemID == "DGX" {
				return hwViking
			}
			if mfg, ok := jStr(sys.system, "Manufacturer"); ok && strings.EqualFold(mfg, "Giga Computing") {
				return hwGigaComputingAmi
			}
			return hwAmi
		case "Dell":
			return hwDell
		case "Lenovo":
			if oemID == "Ami" {
				return hwLenovoAmi
			}
			return hwLenovo
		case "Supermicro":
			return hwSupermicro
		case "HPE":
			return hwHpe
		case "Contoso", "Sushy", "RedVirt":
			return hwSushy
		}
		switch {
		case vendor == "Nvidia" && explorermodel.IsBluefieldSystemID(systemID):
			return hwBluefield
		case (vendor == "WIWYNN" || vendor == "NVIDIA") && (root.productIs("GB200 NVL") || root.productIs("GB BMC")):
			return hwGb200
		case vendor == "NVIDIA" && root.productIs("P3809"):
			return hwNvSwitch
		}
	}
	if chassis.isLiteonPowershelf() {
		return hwLiteonPowerShelf
	}
	if chassis.isDeltaPowershelf() {
		return hwDeltaPowerShelf
	}
	return hwNone
}

// managerConfigFor is the per-platform manager::Config of
// nv_generate_exploration_report.
func managerConfigFor(hw hwType, isMgxC2 bool) managerConfig {
	switch hw {
	case hwAmi, hwLenovoGb300, hwGigaComputingAmi:
		return managerConfig{needHostInterfaces: true}
	case hwDell:
		return managerConfig{needOemDellAttributes: true}
	case hwLenovo:
		return managerConfig{needOemLenovoSecurityService: true}
	case hwLenovoAmi:
		return managerConfig{needOemAmiConfigBmc: true, needHostInterfaces: true}
	case hwSupermicro:
		return managerConfig{
			needHostInterfaces:            true,
			needOemSupermicroKcsInterface: !isMgxC2,
			needOemSupermicroSysLockdown:  true,
		}
	}
	return managerConfig{}
}

// pcieChassisFilter selects the chassis whose PCIeDevices are meaningful.
func pcieChassisFilter(hw hwType, systemID string) func(*exploredChassis) bool {
	return func(c *exploredChassis) bool {
		id := c.id()
		switch hw {
		case hwViking:
			return strings.HasPrefix(id, "HGX_GPU_SXM") || strings.HasPrefix(id, "HGX_NVSwitch")
		case hwAmi, hwGigaComputingAmi, hwDell, hwHpe, hwLenovo, hwSupermicro:
			// The needed Chassis Id equals the System Id.
			return id == systemID
		case hwLenovoAmi:
			// Provides only one Chassis.
			return true
		case hwLenovoGb300, hwDgxGb300, hwSupermicroGb300, hwVeraRubin:
			return strings.HasPrefix(id, "HGX_GPU_")
		}
		return false
	}
}

// generateExplorationReport is nv_generate_exploration_report: collect the
// required resources, then convert them into a report.
func generateExplorationReport(ctx context.Context, root *nvServiceRoot, cfg *crawlConfig) (*explorermodel.EndpointExplorationReport, *crawlErr) {
	bmc := root.bmc
	chassis, err := exploreChassisCollection(ctx, root, buildChassisExploreConfig(root, cfg.collectChassisAssembly))
	if err != nil {
		return nil, err
	}
	inventories, err := exploreInventories(ctx, root)
	if err != nil {
		return nil, err
	}
	integrity := exploreComponentIntegrity(ctx, root)

	// Power shelves keep a temporary ComputerSystem for compatibility. The
	// advertised link is checked, not the synthesized one.
	switch {
	case chassis.isDeltaPowershelf():
		return buildPowershelfReport(ctx, root, hwDeltaPowerShelf, chassis, inventories, integrity)
	case jObj(root.root, "Systems") == nil && chassis.isLiteonPowershelf():
		return buildPowershelfReport(ctx, root, hwLiteonPowerShelf, chassis, inventories, integrity)
	}

	if chassis.isBluefield2() {
		// The crawl owns this client for the rest of the exploration.
		bmc.restrictExpand()
	}

	systems, err := rootMembers(ctx, root, "Systems", "systems", bmc.quirks.systemMemberSuffixes)
	if err != nil {
		return nil, err
	}
	primary, ok := primarySystemIndex(systems)
	if !ok {
		return nil, notProvided("at least one computer system")
	}
	sysID := func(m jmap) string { s, _ := jStr(m, "Id"); return s }
	// Vec::swap_remove: the last element takes the primary's place.
	primarySystem := systems[primary]
	systems[primary] = systems[len(systems)-1]
	others := slices.DeleteFunc(systems[:len(systems)-1], func(m jmap) bool { return sysID(m) == sysID(primarySystem) })
	slices.SortStableFunc(others, func(a, b jmap) int { return cmp.Compare(sysID(a), sysID(b)) })
	others = slices.CompactFunc(others, func(a, b jmap) bool { return sysID(a) == sysID(b) })

	var explored []*exploredSystem
	for index, system := range append([]jmap{primarySystem}, others...) {
		applyCompositeBootOrderQuirk(root, system)
		needInventory := index == 0
		isBluefieldSystem := needInventory && explorermodel.IsBluefieldSystemID(sysID(system))
		es, err := exploreSystem(ctx, bmc, system, &systemConfig{
			needBios:                needInventory,
			needBootOptions:         needInventory,
			needEthernetInterfaces:  needInventory,
			needSecureBoot:          needInventory,
			needProcessors:          root.productIs("VR NVL72") && sysID(system) == "HGX_Baseboard_0",
			needOemNvidiaBluefield:  isBluefieldSystem,
			ignore500OnBiosFetch:    isBluefieldSystem,
			retry404OnEthInterfaces: isBluefieldSystem,
			retryTimeout:            cfg.retryTimeout,
		})
		if err != nil {
			return nil, err
		}
		explored = append(explored, es)
	}
	sys := explored[0]

	managers, err := rootMembers(ctx, root, "Managers", "managers", bmc.quirks.managerMemberSuffixes)
	if err != nil {
		return nil, err
	}
	managerIndex, ok := primaryManagerIndex(managers, sys.system)
	if !ok {
		return nil, notProvided("at least one manager")
	}

	hw := detectHwType(root, sys, chassis)
	var drives []exploredDrive
	if cfg.exploreDriveFirmware {
		drives = exploreDrives(ctx, bmc, sys.system)
	}
	// Lenovo XCC can omit usable EthernetInterfaces while exposing host MACs
	// through adapter Ports on the linked chassis; with usable interfaces the
	// Ports still supplement the inventory. Both cases fetch them.
	if linked := sys.linkedChassisIDs(); hw == hwLenovo && len(linked) > 0 {
		chassis.fetchNetworkAdapterPorts(ctx, bmc, linked)
	}

	manager, err := exploreManager(ctx, bmc, managers[managerIndex], managerConfigFor(hw, chassis.isMgxC2()))
	if err != nil {
		return nil, err
	}
	pcieDevices, err := chassis.pcieDevices(ctx, bmc, pcieChassisFilter(hw, sys.id()))
	if err != nil {
		return nil, err
	}

	var lockdownSt *explorermodel.LockdownStatus
	if hw != hwNone {
		if lockdownSt, err = lockdownStatus(hw, sys, manager, chassis); err != nil {
			return nil, err
		}
	}

	var secureBoot *explorermodel.SecureBootStatus
	switch hw {
	case hwLiteonPowerShelf, hwDeltaPowerShelf, hwNvSwitch:
	default:
		// A failure only leaves the status out.
		secureBoot, _ = sys.secureBootStatus()
	}

	setup := explorermodel.MachineSetupStatus{
		Diffs: []explorermodel.MachineSetupDiff{{Key: "platform type", Expected: "can detect", Actual: "cannot detect"}},
	}
	if hw != hwNone {
		setup = machineSetupStatus(hw, manager, chassis, sys, lockdownSt, cfg.bootInterfaceMAC)
	}

	systemModels := make([]explorermodel.ComputerSystem, 0, len(explored))
	for index, es := range explored {
		var model explorermodel.ComputerSystem
		if index == 0 {
			model, err = es.toModel(hw, chassis, pcieDevices)
		} else {
			model, err = es.toModel(hwNone, nil, nil)
		}
		if err != nil {
			return nil, err
		}
		systemModels = append(systemModels, model)
	}
	managerModel, err := manager.toModel()
	if err != nil {
		return nil, err
	}
	entries, unavailable := integrity.toModel()
	return &explorermodel.EndpointExplorationReport{
		EndpointType:                  explorermodel.EndpointTypeBmc,
		Managers:                      []explorermodel.Manager{managerModel},
		Systems:                       systemModels,
		Chassis:                       chassis.toModel(),
		Service:                       inventoriesToModel(inventories, hw, drives),
		ComponentIntegrities:          entries,
		ComponentIntegrityUnavailable: unavailable,
		Vendor:                        hw.bmcVendor(),
		ServiceRoot:                   modelServiceRoot(root),
		HardwareClass:                 ptr(hardwareClass(root, &systemModels[0])),
		MachineSetupStatus:            &setup,
		SecureBootStatus:              secureBoot,
		LockdownStatus:                lockdownSt,
	}, nil
}

// buildPowershelfReport is build_powershelf_report: a compatibility report
// for a power shelf, with a synthesized system.
func buildPowershelfReport(ctx context.Context, root *nvServiceRoot, hw hwType, chassis *exploredChassisCollection,
	inventories []jmap, integrity componentIntegrity) (*explorermodel.EndpointExplorationReport, *crawlErr) {
	managers, err := rootMembers(ctx, root, "Managers", "managers", root.bmc.quirks.managerMemberSuffixes)
	if err != nil {
		return nil, err
	}
	if len(managers) == 0 {
		return nil, notProvided("at least one manager")
	}
	manager, err := exploreManager(ctx, root.bmc, managers[0], managerConfig{})
	if err != nil {
		return nil, err
	}
	system := chassis.synthesizedPowershelfSystem()
	managerModel, err := manager.toModel()
	if err != nil {
		return nil, err
	}
	entries, unavailable := integrity.toModel()
	return &explorermodel.EndpointExplorationReport{
		EndpointType:                  explorermodel.EndpointTypeBmc,
		Managers:                      []explorermodel.Manager{managerModel},
		Systems:                       []explorermodel.ComputerSystem{system},
		Chassis:                       chassis.toModel(),
		Service:                       inventoriesToModel(inventories, hw, nil),
		ComponentIntegrities:          entries,
		ComponentIntegrityUnavailable: unavailable,
		Vendor:                        hw.bmcVendor(),
		ServiceRoot:                   modelServiceRoot(root),
		HardwareClass:                 ptr(hardwareClass(root, &system)),
		MachineSetupStatus:            &explorermodel.MachineSetupStatus{IsDone: true, Diffs: []explorermodel.MachineSetupDiff{}},
	}, nil
}
