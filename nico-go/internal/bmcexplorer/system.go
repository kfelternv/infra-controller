package bmcexplorer

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file ports crates/bmc-explorer/src/computer_system.rs, processors.rs
// and drives.rs.

var uefiMACPattern = regexp.MustCompile(`MAC\(([[:alnum:]]+),`)

// systemConfig is computer_system::Config.
type systemConfig struct {
	needBios               bool
	needBootOptions        bool
	needEthernetInterfaces bool
	needSecureBoot         bool
	needProcessors         bool
	needOemNvidiaBluefield bool
	// ignore500OnBiosFetch: BlueField DPU BMCs intermittently return HTTP 500
	// for the BIOS resource while the DPU is in NIC mode.
	ignore500OnBiosFetch bool
	// retry404OnEthInterfaces: BlueField DPU BMCs intermittently return HTTP
	// 404 for the OOB interface or the whole EthernetInterfaces collection.
	retry404OnEthInterfaces bool
	retryTimeout            time.Duration
}

// exploredSystem is ExploredComputerSystem.
type exploredSystem struct {
	system         jmap
	bios           jmap
	bootOptions    []jmap
	hasBootOptions bool
	ethernet       []jmap
	oemBluefield   jmap
	secureBoot     jmap
	processors     []jmap
	hasProcessors  bool
}

func (s *exploredSystem) id() string { v, _ := jStr(s.system, "Id"); return v }

// sleepCtx waits for d unless ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// exploreSystem is ExploredComputerSystem::explore.
func exploreSystem(ctx context.Context, bmc *nvBmc, system jmap, cfg *systemConfig) (*exploredSystem, *crawlErr) {
	out := &exploredSystem{system: system}
	if cfg.needProcessors {
		out.processors, out.hasProcessors = exploreProcessors(ctx, bmc, system), true
	}
	if cfg.needBootOptions {
		out.hasBootOptions = true
		if nav := jPath(system, "Boot", "BootOptions"); nav != nil {
			collection, err := bmc.expandProperty(ctx, nav)
			if err != nil {
				return nil, nvCtx("boot options", err)
			}
			members, err := bmc.resolveMembers(ctx, collection, nil)
			if err != nil {
				return nil, nvCtx("boot options members", err)
			}
			out.bootOptions = members
		}
	}
	if cfg.needBios {
		if nav := jObj(system, "Bios"); nav != nil {
			bios, err := bmc.navGet(ctx, nav)
			switch {
			case err == nil:
				out.bios = bios
			case cfg.ignore500OnBiosFetch && nvErrorClass(err) == classInternalServerError:
				// BlueField DPU BIOS may fail with HTTP 500 in NIC mode.
			default:
				return nil, nvCtx("bios", err)
			}
		}
	}
	if cfg.needEthernetInterfaces {
		ifaces, err := fetchSystemEthInterfaces(ctx, bmc, system, cfg)
		if err != nil {
			return nil, nvCtx("system ethernet interfaces", err)
		}
		out.ethernet = ifaces
	}
	if cfg.needOemNvidiaBluefield {
		// ComputerSystem::oem_nvidia / NvidiaComputerSystem::new.
		if nvidia := jPath(system, "Oem", "Nvidia"); nvidia != nil {
			if bmc.quirks.dpuOemComputerSystem {
				// The inlined object is only a partially expanded stub; the
				// body at its @odata.id is the reliable source.
				if id, ok := jStr(nvidia, "@odata.id"); ok {
					raw, err := bmc.get(ctx, id)
					if err != nil {
						return nil, nvCtx("NVIDIA system Bluefield OEM", err)
					}
					out.oemBluefield = raw
				}
			} else {
				out.oemBluefield = nvidia
			}
		}
	}
	if cfg.needSecureBoot {
		if nav := jObj(system, "SecureBoot"); nav != nil {
			sb, err := bmc.navGet(ctx, nav)
			if err != nil {
				return nil, nvCtx("secure boot", err)
			}
			out.secureBoot = sb
		}
	}
	return out, nil
}

// fetchSystemEthInterfaces is fetch_eth_interfaces: three tries in total when
// the 404 workaround is on.
func fetchSystemEthInterfaces(ctx context.Context, bmc *nvBmc, system jmap, cfg *systemConfig) ([]jmap, *nvErr) {
	retriesRemaining := 2
	for {
		var (
			members []jmap
			err     *nvErr
		)
		if nav := jObj(system, "EthernetInterfaces"); nav != nil {
			members, err = bmc.collectionMembers(ctx, nav)
		}
		if err == nil {
			return members, nil
		}
		if cfg.retry404OnEthInterfaces && retriesRemaining != 0 && nvErrorClass(err) == classNotFound {
			retriesRemaining--
			sleepCtx(ctx, cfg.retryTimeout)
			continue
		}
		return nil, err
	}
}

// linkedChassisIDs is linked_chassis_ids: the chassis Redfish associates
// with this system.
func (s *exploredSystem) linkedChassisIDs() []string {
	links, _ := jArr(jObj(s.system, "Links"), "Chassis")
	var out []string
	for _, l := range links {
		if m := asMap(l); m != nil {
			out = append(out, odataID(m))
		}
	}
	return out
}

func isUsableEthernetMACAddress(enabled *bool, mac *string) bool {
	if enabled != nil && !*enabled {
		return false
	}
	if mac == nil {
		return false
	}
	_, err := explorermodel.ParseInputMAC(*mac)
	return err == nil
}

// hasUsableEthernetMACAddress is has_usable_ethernet_mac_address.
func (s *exploredSystem) hasUsableEthernetMACAddress() bool {
	for _, iface := range s.ethernet {
		if isUsableEthernetMACAddress(jBoolPtr(iface, "InterfaceEnabled"), jStrPtr(iface, "MACAddress")) {
			return true
		}
	}
	return false
}

// modelPowerState is model_power_state; ok is false for a value Core does
// not classify.
func modelPowerState(state string) (explorermodel.PowerState, bool) {
	switch state {
	case "On":
		return explorermodel.PowerStateOn, true
	case "Off":
		return explorermodel.PowerStateOff, true
	case "PoweringOn":
		return explorermodel.PowerStatePoweringOn, true
	case "PoweringOff":
		return explorermodel.PowerStatePoweringOff, true
	case "Paused":
		return explorermodel.PowerStatePaused, true
	case "Hibernating":
		return explorermodel.PowerStateHibernating, true
	case "Sleeping":
		return explorermodel.PowerStateSleeping, true
	}
	return 0, false
}

// enabledSerialConsolePort is enabled_serial_console_port: the port of an
// enabled protocol, nil when disabled, absent or not a usable port number.
func enabledSerialConsolePort(protocol jmap) *uint16 {
	if protocol == nil {
		return nil
	}
	if enabled, ok := jBool(protocol, "ServiceEnabled"); !ok || !enabled {
		return nil
	}
	port, ok := jInt(protocol, "Port")
	if !ok || port <= 0 || port > 65535 {
		return nil
	}
	return ptr(uint16(port))
}

func trimPtr(s *string) *string {
	if s == nil {
		return nil
	}
	return ptr(strings.TrimSpace(*s))
}

// bootReference is BootOption::boot_reference.
func bootReference(opt jmap) string {
	if ref, ok := jStr(opt, "BootOptionReference"); ok {
		return ref
	}
	id, _ := jStr(opt, "Id")
	return id
}

// bootOrder is ComputerSystem::boot_order, with nv-redfish's
// CompositeBootOrderEntries quirk applied by the caller at fetch time.
func (s *exploredSystem) bootOrder() ([]string, bool) {
	arr, ok := jArr(jObj(s.system, "Boot"), "BootOrder")
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if str, ok := v.(string); ok {
			out = append(out, str)
		}
	}
	return out, true
}

// toModel is ExploredComputerSystem::to_model.
func (s *exploredSystem) toModel(hw hwType, chassis *exploredChassisCollection, pcieDevices []jmap) (explorermodel.ComputerSystem, *crawlErr) {
	sys := s.system
	powerState := explorermodel.PowerStateOn
	if raw, ok := jStr(sys, "PowerState"); ok {
		if ps, ok := modelPowerState(raw); ok {
			powerState = ps
		}
	}
	console := jObj(sys, "SerialConsole")
	model := explorermodel.ComputerSystem{
		ID:                    s.id(),
		Manufacturer:          jStrPtr(sys, "Manufacturer"),
		Model:                 jStrPtr(sys, "Model"),
		SerialNumber:          trimPtr(jStrPtr(sys, "SerialNumber")),
		Sku:                   jStrPtr(sys, "SKU"),
		PowerState:            powerState,
		SerialConsoleSSHPort:  enabledSerialConsolePort(jObj(console, "SSH")),
		SerialConsoleIPMIPort: enabledSerialConsolePort(jObj(console, "IPMI")),
		PartNumber:            jStrPtr(sys, "PartNumber"),
	}
	if v, ok := jStr(sys, "BiosVersion"); ok {
		if v = strings.TrimSpace(v); v != "" {
			model.BiosVersion = &v
		}
	}

	isDpu := hw == hwBluefield
	ifaces, err := s.ethernetInterfaces(hw)
	if err != nil {
		return model, err
	}
	model.EthernetInterfaces = ifaces

	// With chassis data the serial number is taken as reported, untrimmed.
	serial := model.SerialNumber
	if chassis != nil {
		serial = jStrPtr(sys, "SerialNumber")
	}
	if isDpu && chassis != nil {
		if serial == nil && !chassis.isBluefield4() {
			card1, err := chassis.dpuCard1SerialNumber()
			if err != nil {
				return model, err
			}
			serial = card1
		}
		if s.oemBluefield != nil {
			if raw, ok := jStr(s.oemBluefield, "BaseMAC"); ok {
				if mac, err := explorermodel.ParseBaseMac(raw); err == nil {
					model.BaseMac = &mac
				}
			}
			model.Attributes.NicMode = s.bluefieldOperatingMode()
		}
		if model.BaseMac == nil && chassis.byID("BlueField_0") != nil {
			// BF4 temporary patch: some BMC firmware misses ComputerSystem
			// BaseMAC; use the NDF0-derived base MAC when available.
			model.BaseMac = chassis.dpuBf4Ndf0PermanentMAC()
		}
	}
	model.SerialNumber = serial

	if order, ok := s.bootOrder(); ok && s.hasBootOptions {
		bo := &explorermodel.BootOrder{BootOrder: []explorermodel.BootOption{}}
		for _, ref := range order {
			for _, opt := range s.bootOptions {
				if bootReference(opt) != ref {
					continue
				}
				id, _ := jStr(opt, "Id")
				name, _ := jStr(opt, "DisplayName")
				bo.BootOrder = append(bo.BootOrder, explorermodel.BootOption{
					ID:                id,
					DisplayName:       name,
					UefiDevicePath:    jStrPtr(opt, "UefiDevicePath"),
					BootOptionEnabled: jBoolPtr(opt, "BootOptionEnabled"),
				})
				break
			}
		}
		model.BootOrder = bo
	}

	if attr, ok := hw.infiniteBootEnabledAttr(); ok {
		model.Attributes.IsInfiniteBootEnabled = s.biosAttrEq(attr)
	}

	for _, dev := range pcieDevices {
		if d, ok := pcieDeviceToModel(hw, dev); ok {
			model.PCIeDevices = append(model.PCIeDevices, d)
		}
	}

	if chassis != nil {
		if ps, ok := chassis.liteonPowerState(); ok {
			model.PowerState = ps
		}
	}

	if s.hasProcessors {
		model.Processors = make([]explorermodel.Processor, 0, len(s.processors))
		for _, p := range s.processors {
			model.Processors = append(model.Processors, processorToModel(p))
		}
	}
	return model, nil
}

// secureBootStatus is secure_boot_status.
func (s *exploredSystem) secureBootStatus() (*explorermodel.SecureBootStatus, *crawlErr) {
	if s.secureBoot == nil {
		return nil, nil
	}
	enabled, ok := jBool(s.secureBoot, "SecureBootEnable")
	if !ok {
		return nil, notProvided("SecureBootEnable in SecureBoot resource")
	}
	current, ok := jStr(s.secureBoot, "SecureBootCurrentBoot")
	if !ok {
		return nil, notProvided("SecureBootCurrentBootType in SecureBoot resource")
	}
	return &explorermodel.SecureBootStatus{IsEnabled: enabled && current == "Enabled"}, nil
}

// bootOrderFirstOption is boot_order_first_option.
func (s *exploredSystem) bootOrderFirstOption() jmap {
	order, ok := s.bootOrder()
	if !ok || len(order) == 0 {
		return nil
	}
	for _, opt := range s.bootOptions {
		if bootReference(opt) == order[0] {
			return opt
		}
	}
	return nil
}

// checkBootByUefiPrefix is check_boot_by_uefi_prefix.
func (s *exploredSystem) checkBootByUefiPrefix(bootMAC nettype.MAC) *explorermodel.MachineSetupDiff {
	return compareBootOptions(s.bootOptionByUefiPrefix(bootMAC), s.bootOrderFirstOption())
}

// checkBootOptionEnabledByUefiPrefix is check_boot_option_enabled_by_uefi_prefix.
func (s *exploredSystem) checkBootOptionEnabledByUefiPrefix(bootMAC nettype.MAC) *explorermodel.MachineSetupDiff {
	opt := s.bootOptionByUefiPrefix(bootMAC)
	if opt == nil {
		return nil
	}
	enabled, ok := jBool(opt, "BootOptionEnabled")
	if ok && enabled {
		return nil
	}
	actual := "Not provided"
	if ok {
		actual = strconv.FormatBool(enabled)
	}
	return &explorermodel.MachineSetupDiff{Key: "boot_option_enabled", Expected: "true", Actual: actual}
}

// bootOptionByUefiPrefix is boot_option_by_uefi_prefix: the IPv4 boot option
// under the UEFI device path of the interface with the boot MAC.
func (s *exploredSystem) bootOptionByUefiPrefix(bootMAC nettype.MAC) jmap {
	for _, eth := range s.ethernet {
		raw, ok := jStr(eth, "MACAddress")
		if !ok {
			continue
		}
		if mac, err := nettype.ParseMAC(raw); err != nil || mac != bootMAC {
			continue
		}
		parent, ok := jStr(eth, "UefiDevicePath")
		if !ok {
			return nil
		}
		for _, opt := range s.bootOptions {
			if path, ok := jStr(opt, "UefiDevicePath"); ok && isUefiTreeChild(parent, path) && strings.Contains(path, "/IPv4(") {
				return opt
			}
		}
		return nil
	}
	return nil
}

// isUefiTreeChild is is_uefi_tree_child. HPE can report
// Acpi(0x00168E09,0x3)/... where the interface says PciRoot(0x3)/...
func isUefiTreeChild(parent, child string) bool {
	const hpeAcpiPrefix = "Acpi(0x00168E09,"
	const pciRootPrefix = "PciRoot("
	if strings.HasPrefix(child, hpeAcpiPrefix) && strings.HasPrefix(parent, pciRootPrefix) {
		return strings.HasPrefix(child[len(hpeAcpiPrefix):], parent[len(pciRootPrefix):])
	}
	return strings.HasPrefix(child, parent)
}

// linkStatusDebug is the Debug name of nv-redfish's LinkStatus enum.
func linkStatusDebug(iface jmap) *string {
	raw, ok := jStr(iface, "LinkStatus")
	if !ok {
		return nil
	}
	switch raw {
	case "LinkUp", "NoLink", "LinkDown":
		return &raw
	}
	return ptr("UnsupportedValue")
}

// ethernetInterfaceToModel converts one interface; tolerateBadMAC keeps an
// interface whose MAC does not parse and omits the MAC.
func ethernetInterfaceToModel(iface jmap, tolerateBadMAC bool) (explorermodel.EthernetInterface, *crawlErr) {
	out := explorermodel.EthernetInterface{
		Description:      jStrPtr(iface, "Description"),
		ID:               jStrPtr(iface, "Id"),
		InterfaceEnabled: jBoolPtr(iface, "InterfaceEnabled"),
		LinkStatus:       linkStatusDebug(iface),
	}
	if out.ID == nil {
		out.ID = ptr("")
	}
	if addr, ok := jStr(iface, "MACAddress"); ok {
		mac, err := explorermodel.ParseInputMAC(addr)
		switch {
		case err == nil:
			out.MACAddress = &mac
		case tolerateBadMAC || (out.InterfaceEnabled != nil && !*out.InterfaceEnabled):
			// Some BlueField firmware and disabled interfaces populate
			// MACAddress with junk. Keep the interface, omit the MAC.
		default:
			return out, invalidValue(fmt.Sprintf("MAC address not valid: %s (err: %s)", addr, err))
		}
	}
	if path, ok := jStr(iface, "UefiDevicePath"); ok {
		parsed, err := explorermodel.ParseUefiDevicePath(path)
		if err != nil {
			return out, invalidValue(fmt.Sprintf("UefiDevicePath: %s", err))
		}
		out.UefiDevicePath = &parsed
	}
	return out, nil
}

// ethernetInterfaces is ExploredComputerSystem::ethernet_interfaces.
func (s *exploredSystem) ethernetInterfaces(hw hwType) ([]explorermodel.EthernetInterface, *crawlErr) {
	isBluefield := hw == hwBluefield
	out := make([]explorermodel.EthernetInterface, 0, len(s.ethernet))
	for _, iface := range s.ethernet {
		m, err := ethernetInterfaceToModel(iface, isBluefield)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if isBluefield && !slices.ContainsFunc(out, func(i explorermodel.EthernetInterface) bool {
		return i.ID != nil && strings.Contains(strings.ToLower(*i.ID), "oob")
	}) {
		// A BlueField without an OOB interface: craft it from boot options.
		oob, err := s.oobInterfaceFromBootOptions()
		if err != nil {
			return nil, err
		}
		if oob != nil {
			out = append(out, *oob)
		}
	}
	return out, nil
}

// oobInterfaceFromBootOptions is oob_interface_from_boot_options.
func (s *exploredSystem) oobInterfaceFromBootOptions() (*explorermodel.EthernetInterface, *crawlErr) {
	for _, opt := range s.bootOptions {
		// display_name: "NET-OOB-IPV4"
		name, ok := jStr(opt, "DisplayName")
		if !ok || !strings.Contains(name, "OOB") {
			continue
		}
		path, ok := jStr(opt, "UefiDevicePath")
		if !ok {
			continue
		}
		captures := uefiMACPattern.FindStringSubmatch(path)
		if captures == nil {
			continue
		}
		mac, err := explorermodel.SanitizedMAC(captures[1])
		if err != nil {
			return nil, invalidValue(fmt.Sprintf("MAC address not valid: %s (err: %s)", captures[1], err))
		}
		return &explorermodel.EthernetInterface{
			Description: ptr("1G DPU OOB network interface"),
			ID:          ptr("oob_net0"),
			MACAddress:  &mac,
		}, nil
	}
	return nil, nil
}

// bluefieldOperatingMode is bluefield_operating_mode.
func (s *exploredSystem) bluefieldOperatingMode() *explorermodel.BlueFieldOperatingMode {
	if mfg, ok := jStr(s.system, "Manufacturer"); ok && mfg != "Nvidia" && mfg != "https://www.mellanox.com" {
		return nil
	}
	model, hasModel := jStr(s.system, "Model")
	switch {
	case !hasModel, model == "BlueField-3 DPU", model == "Bluefield 3 DPU",
		model == "BlueField-3 SmartNIC Main Card", model == "Bluefield 3 SmartNIC Main Card":
		switch mode, _ := jStr(s.oemBluefield, "Mode"); mode {
		case "DpuMode":
			return ptr(explorermodel.BlueFieldModeDpu)
		case "NicMode":
			return ptr(explorermodel.BlueFieldModeNic)
		}
	case model == "Bluefield 2 SmartNIC Main Card", model == "Bluefield SoC":
		switch mode, _ := jStr(jObj(s.bios, "Attributes"), "NicMode"); mode {
		case "NicMode":
			return ptr(explorermodel.BlueFieldModeNic)
		case "DpuMode":
			return ptr(explorermodel.BlueFieldModeDpu)
		}
	}
	return nil
}

// biosAttribute is Bios::attribute: the raw value and whether the key exists.
func (s *exploredSystem) biosAttribute(key string) (any, bool) {
	attrs := jObj(s.bios, "Attributes")
	if attrs == nil {
		return nil, false
	}
	v, ok := attrs[key]
	return v, ok
}

// wholeNumber reports v as an integer. JSON numbers decode to float64 here,
// so a whole-valued number counts as an integer attribute.
func wholeNumber(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

func biosAttrMatches(expected biosAttr, actual any) bool {
	switch expected.kind {
	case attrStr:
		v, ok := actual.(string)
		return ok && v == expected.str
	case attrBool:
		v, ok := actual.(bool)
		return ok && v == expected.b
	case attrInt:
		v, ok := wholeNumber(actual)
		return ok && v == expected.i
	}
	v, ok := actual.(string)
	return ok && slices.Contains(expected.any, v)
}

// biosAttrEq is bios_attr_eq: nil when the BIOS does not report the key.
func (s *exploredSystem) biosAttrEq(expected biosAttr) *bool {
	actual, ok := s.biosAttribute(expected.key)
	if !ok {
		return nil
	}
	return ptr(biosAttrMatches(expected, actual))
}

// verifyBiosAttr is verify_bios_attr: a diff when the BIOS reports the key
// with another value.
func (s *exploredSystem) verifyBiosAttr(expected biosAttr) *explorermodel.MachineSetupDiff {
	actual, ok := s.biosAttribute(expected.key)
	if !ok || biosAttrMatches(expected, actual) {
		return nil
	}
	text := "unexpected type"
	switch v := actual.(type) {
	case string:
		text = v
	case bool:
		text = strconv.FormatBool(v)
	default:
		if n, ok := wholeNumber(actual); ok {
			text = strconv.FormatInt(n, 10)
		}
	}
	return &explorermodel.MachineSetupDiff{Key: expected.key, Expected: expected.display(), Actual: text}
}

func healthText(status jmap, key string) *string {
	switch v, _ := jStr(status, key); v {
	case "OK", "Warning", "Critical":
		return &v
	}
	return nil
}

// pcieDeviceToModel is pcie_device_to_model.
func pcieDeviceToModel(hw hwType, dev jmap) (explorermodel.PCIeDevice, bool) {
	manufacturer := jStrPtr(dev, "Manufacturer")
	if manufacturer == nil {
		return explorermodel.PCIeDevice{}, false
	}
	status := jObj(dev, "Status")
	state, hasState := jStr(status, "State")
	if hasState && state != "Enabled" {
		return explorermodel.PCIeDevice{}, false
	}
	out := explorermodel.PCIeDevice{
		Description:     jStrPtr(dev, "Description"),
		FirmwareVersion: jStrPtr(dev, "FirmwareVersion"),
		ID:              ptr(""),
		Manufacturer:    manufacturer,
		Name:            ptr(""),
		PartNumber:      jStrPtr(dev, "PartNumber"),
		SerialNumber:    jStrPtr(dev, "SerialNumber"),
	}
	if id, ok := jStr(dev, "Id"); ok {
		out.ID = &id
	}
	if name, ok := jStr(dev, "Name"); ok {
		out.Name = &name
	}
	if hw == hwHpe {
		out.SerialNumber = trimPtr(out.SerialNumber)
	}
	if status != nil {
		st := &explorermodel.SystemStatus{
			Health:       healthText(status, "Health"),
			HealthRollup: healthText(status, "HealthRollup"),
		}
		if hasState {
			st.State = "Enabled"
		}
		out.Status = st
	}
	return out, true
}

// exploreProcessors is ExploredProcessor::explore: best effort, sorted and
// deduplicated by Id.
func exploreProcessors(ctx context.Context, bmc *nvBmc, system jmap) []jmap {
	nav := jObj(system, "Processors")
	if nav == nil {
		return []jmap{}
	}
	members, err := bmc.collectionMembers(ctx, nav)
	if err != nil {
		return []jmap{}
	}
	id := func(m jmap) string { s, _ := jStr(m, "Id"); return s }
	slices.SortStableFunc(members, func(a, b jmap) int { return cmp.Compare(id(a), id(b)) })
	return slices.CompactFunc(members, func(a, b jmap) bool { return id(a) == id(b) })
}

// processorToModel is ExploredProcessor::to_model.
func processorToModel(p jmap) explorermodel.Processor {
	id, _ := jStr(p, "Id")
	out := explorermodel.Processor{ID: id, Model: jStrPtr(p, "Model")}
	nvidia := jPath(p, "Oem", "Nvidia")
	if nvidia != nil && odataTypeDeclares(nvidia, "NvidiaProcessor", "NvidiaGPU") {
		topology := jObj(nvidia, "MNNVLinkTopology")
		value := func(key string) *int32 {
			v, ok := jInt(topology, key)
			if !ok || v < 0 || v > 2147483647 {
				return nil
			}
			return ptr(int32(v))
		}
		out.PhysicalSlotNumber = value("TraySlotNumber")
		out.ComputeTrayIndex = value("TraySlotIndex")
	}
	return out
}

// maxDriveVersionLen: drive firmware revisions are at most 8 characters, the
// width of the ATA and NVMe firmware revision fields.
const maxDriveVersionLen = 8

type exploredDrive struct {
	drive       jmap
	controllers []jmap
}

// exploreDrives is ExploredDrives::explore: the drives of every Storage
// subsystem of system, each once, ordered by odata id. Best effort.
func exploreDrives(ctx context.Context, bmc *nvBmc, system jmap) []exploredDrive {
	var storages []jmap
	if nav := jObj(system, "Storage"); nav != nil {
		if members, err := bmc.collectionMembers(ctx, nav); err == nil {
			storages = members
		}
	}
	byID := map[string]*exploredDrive{}
	for _, storage := range storages {
		var drives []jmap
		failed := false
		if refs, ok := jArr(storage, "Drives"); ok {
			for _, ref := range refs {
				m := asMap(ref)
				if m == nil {
					continue
				}
				d, err := bmc.navGet(ctx, m)
				if err != nil {
					failed = true
					break
				}
				drives = append(drives, d)
			}
		}
		if failed {
			continue
		}
		// Embedded controllers only supply a fallback version. One that is
		// a bare reference makes the whole list unusable.
		var controllers []jmap
		if refs, ok := jArr(storage, "StorageControllers"); ok {
			for _, ref := range refs {
				m := asMap(ref)
				if m == nil {
					continue
				}
				if isReference(m) {
					controllers = nil
					break
				}
				controllers = append(controllers, m)
			}
		}
		for _, d := range drives {
			id := odataID(d)
			entry, ok := byID[id]
			if !ok {
				entry = &exploredDrive{drive: d}
				byID[id] = entry
			}
			entry.controllers = append(entry.controllers, controllers...)
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]exploredDrive, 0, len(ids))
	for _, id := range ids {
		out = append(out, *byID[id])
	}
	return out
}

func trimmedField(m jmap, key string) (string, bool) {
	v, ok := jStr(m, key)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != ""
}

func isDriveVersion(version string) bool {
	return len(version) <= maxDriveVersionLen && !strings.ContainsFunc(version, isRustWhitespace)
}

// isRustWhitespace is char::is_whitespace (Unicode White_Space).
func isRustWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// controllerVersion is controller_version: the version of the controllers
// whose model equals the drive's, when they all agree.
func controllerVersion(controllers []jmap, model string) (string, bool) {
	first := true
	var version string
	for _, c := range controllers {
		if m, ok := trimmedField(c, "Model"); !ok || m != model {
			continue
		}
		v, ok := trimmedField(c, "FirmwareVersion")
		if first {
			if !ok || !isDriveVersion(v) {
				return "", false
			}
			version, first = v, false
			continue
		}
		if !ok || v != version {
			return "", false
		}
	}
	return version, !first
}

// driveToFirmwareInventory is DriveExt::to_firmware_inventory.
func driveToFirmwareInventory(d exploredDrive) (explorermodel.Inventory, bool) {
	if state, _ := jStr(jObj(d.drive, "Status"), "State"); state != "Enabled" {
		return explorermodel.Inventory{}, false
	}
	model, ok := trimmedField(d.drive, "Model")
	if !ok {
		return explorermodel.Inventory{}, false
	}
	version, found := "", false
	for _, key := range []string{"FirmwareVersion", "Revision"} {
		if v, ok := trimmedField(d.drive, key); ok && isDriveVersion(v) {
			version, found = v, true
			break
		}
	}
	if !found {
		if version, found = controllerVersion(d.controllers, model); !found {
			return explorermodel.Inventory{}, false
		}
	}
	var media *string
	switch m, _ := jStr(d.drive, "MediaType"); m {
	case "SSD", "HDD", "SMR":
		media = &m
	}
	id, _ := jStr(d.drive, "Id")
	return explorermodel.Inventory{
		ID:          "Drive_" + model + "_" + id,
		Description: ptr(odataID(d.drive)),
		Version:     &version,
		Drive:       &explorermodel.DriveIdentity{Model: model, MediaType: media},
	}, true
}

func drivesToModel(drives []exploredDrive) []explorermodel.Inventory {
	var out []explorermodel.Inventory
	for _, d := range drives {
		if inv, ok := driveToFirmwareInventory(d); ok {
			out = append(out, inv)
		}
	}
	return out
}
