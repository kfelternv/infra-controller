package machinecreator

import (
	"log/slog"
	"net/netip"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/site-explorer/src/host_dpu_matches.rs and the inventory
// helpers of endpoint_exploration_report_ext.rs it uses.

// deviceIdentifiers is `DeviceIdentifiers`: part and serial numbers read
// from a host inventory device.
type deviceIdentifiers struct {
	partNumber       *string
	bluefieldProduct *DpuProduct
	serialNumber     *string
}

// serial is `DeviceIdentifiers::serial_number`: the trimmed serial, or false
// when it is missing or blank.
func (d *deviceIdentifiers) serial() (string, bool) {
	if d.serialNumber == nil {
		return "", false
	}
	s := strings.TrimSpace(*d.serialNumber)
	return s, s != ""
}

func (d *deviceIdentifiers) isBluefield() bool { return d.bluefieldProduct != nil }

func classify(rules HostBlueFieldRules, source InventorySource, partNumber *string) *DpuProduct {
	if partNumber == nil {
		return nil
	}
	if p, ok := rules.ClassifyPartNumber(source, *partNumber); ok {
		return &p
	}
	return nil
}

// chassisRecordsWithRules is `chassis_records_with_rules`: the chassis
// identity when it is a BlueField with a usable serial, otherwise its
// network adapters.
func chassisRecordsWithRules(chassis *explorermodel.Chassis, rules HostBlueFieldRules) []deviceIdentifiers {
	device := deviceIdentifiers{
		partNumber:       chassis.PartNumber,
		serialNumber:     chassis.SerialNumber,
		bluefieldProduct: classify(rules, SourceChassis, chassis.PartNumber),
	}
	if _, ok := device.serial(); ok && device.isBluefield() {
		return []deviceIdentifiers{device}
	}
	out := make([]deviceIdentifiers, 0, len(chassis.NetworkAdapters))
	for i := range chassis.NetworkAdapters {
		a := &chassis.NetworkAdapters[i]
		out = append(out, deviceIdentifiers{
			partNumber:       a.PartNumber,
			serialNumber:     a.SerialNumber,
			bluefieldProduct: classify(rules, SourceChassisNetworkAdapter, a.PartNumber),
		})
	}
	return out
}

// hostDpuInventoryRecords is `host_dpu_inventory_records`: boot ordering
// uses the built-in chassis identities independently of pairing overrides.
func hostDpuInventoryRecords(chassis *explorermodel.Chassis) []deviceIdentifiers {
	return chassisRecordsWithRules(chassis, HostBlueFieldRules{})
}

// devicesWithUniqueSerials is `devices_with_unique_serials`: PCIe then
// chassis inventory, deduplicated by trimmed nonempty serial. When copies of
// a serial disagree the first record with a BlueField part number wins,
// otherwise the first record.
func devicesWithUniqueSerials(r *explorermodel.EndpointExplorationReport, rules HostBlueFieldRules) []deviceIdentifiers {
	var inventory []deviceIdentifiers
	for i := range r.Systems {
		for j := range r.Systems[i].PCIeDevices {
			d := &r.Systems[i].PCIeDevices[j]
			inventory = append(inventory, deviceIdentifiers{
				partNumber:       d.PartNumber,
				serialNumber:     d.SerialNumber,
				bluefieldProduct: classify(rules, SourceSystemPcieDevice, d.PartNumber),
			})
		}
	}
	for i := range r.Chassis {
		inventory = append(inventory, chassisRecordsWithRules(&r.Chassis[i], rules)...)
	}

	positions := map[string]int{}
	var devices []deviceIdentifiers
	for _, device := range inventory {
		serial, ok := device.serial()
		if !ok {
			continue
		}
		if index, seen := positions[serial]; seen {
			if !devices[index].isBluefield() && device.isBluefield() {
				devices[index] = device
			}
		} else {
			positions[serial] = len(devices)
			devices = append(devices, device)
		}
	}
	return devices
}

// dpuOobMacAddress is `dpu_oob_mac_address`: the first reported system
// interface MAC whose ID contains `oob`, ignoring ASCII case.
func dpuOobMacAddress(r *explorermodel.EndpointExplorationReport) *nettype.MAC {
	for i := range r.Systems {
		for j := range r.Systems[i].EthernetInterfaces {
			e := &r.Systems[i].EthernetInterfaces[j]
			if e.ID != nil && containsASCIIFold(*e.ID, "oob") {
				// Rust's inner find_map yields the MAC of the first matching
				// interface that has one.
				if e.MACAddress != nil {
					return e.MACAddress
				}
			}
		}
	}
	return nil
}

func containsASCIIFold(s, lowerNeedle string) bool {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return strings.Contains(string(b), lowerNeedle)
}

// hostMacAddressesForPredictedMachine is
// `host_mac_addresses_for_predicted_machine`.
func hostMacAddressesForPredictedMachine(r *explorermodel.EndpointExplorationReport, expected *ExpectedMachine) []nettype.MAC {
	unique := func(in []nettype.MAC) []nettype.MAC {
		seen := map[nettype.MAC]struct{}{}
		var out []nettype.MAC
		for _, m := range in {
			if _, ok := seen[m]; !ok {
				seen[m] = struct{}{}
				out = append(out, m)
			}
		}
		return out
	}
	var systemMacs []nettype.MAC
	hasUsableSystemMac := false
	for i := range r.Systems {
		for j := range r.Systems[i].EthernetInterfaces {
			e := &r.Systems[i].EthernetInterfaces[j]
			if e.MACAddress == nil {
				continue
			}
			systemMacs = append(systemMacs, *e.MACAddress)
			if e.InterfaceEnabled == nil || *e.InterfaceEnabled {
				hasUsableSystemMac = true
			}
		}
	}
	systemMacs = unique(systemMacs)
	var portMacs []nettype.MAC
	for i := range r.Chassis {
		for j := range r.Chassis[i].NetworkAdapters {
			portMacs = append(portMacs, r.Chassis[i].NetworkAdapters[j].PortMacAddresses...)
		}
	}
	portMacs = unique(portMacs)
	isHostReport := !(r.IsDpu() || r.IsSwitch() || r.IsPowerShelf())

	var declaredHostMacs []nettype.MAC
	if expected != nil {
		for i := range expected.Interfaces {
			if expected.Interfaces[i].IsHost && expected.Interfaces[i].MacAddress != nil {
				declaredHostMacs = append(declaredHostMacs, *expected.Interfaces[i].MacAddress)
			}
		}
	}
	contains := func(list []nettype.MAC, m nettype.MAC) bool {
		for _, x := range list {
			if x == m {
				return true
			}
		}
		return false
	}

	if hasUsableSystemMac {
		out := systemMacs
		for _, m := range portMacs {
			if isHostReport && contains(declaredHostMacs, m) {
				out = append(out, m)
			}
		}
		return unique(out)
	}
	if len(portMacs) > 0 && isHostReport {
		return unique(append(systemMacs, portMacs...))
	}
	if len(systemMacs) > 0 {
		return systemMacs
	}
	if expected != nil && isHostReport {
		if macs := unique(declaredHostMacs); len(macs) > 0 {
			slog.Info("Redfish host MAC inventory missing; using ExpectedMachine.interfaces for predicted machine interfaces",
				"host_nic_count", len(macs))
			return macs
		}
	}
	return nil
}

// matchSource is `DpuMatchSource`.
type matchSource struct {
	// expectedSerial is set for `ExpectedSerial(serial)`; empty is `Inventory`.
	expectedSerial string
}

// MatchedDpu is `MatchedDpu`: a host/DPU association established by serial,
// independent of mode readiness.
type MatchedDpu struct {
	// Endpoint is the already discovered DPU BMC endpoint.
	Endpoint *Endpoint
	// TargetOperatingMode is the target resolved from the host policy and
	// this match's source part number; nil when there is none.
	TargetOperatingMode *explorermodel.BlueFieldOperatingMode
	source              matchSource
}

// warnModeCheckFailed is `warn_mode_check_failed`.
func (m *MatchedDpu) warnModeCheckFailed(err error) {
	if m.source.expectedSerial == "" {
		slog.Warn("failed to check DPU mode; skipping this device",
			"bmc_ip_address", m.Endpoint.Address, "error", err)
		return
	}
	slog.Warn("failed to check expected-serial DPU mode; skipping this device this pass",
		"bmc_ip_address", m.Endpoint.Address, "dpu_serial_number", m.source.expectedSerial, "error", err)
}

// HostDpuMatches is `HostDpuMatches`: the expected DPU count and the unique
// host/BMC matches collected before configuration.
type HostDpuMatches struct {
	// ExpectedTotal is the DPU count from usable inventory serials or
	// matched/configured serials, whichever is larger.
	ExpectedTotal int
	MatchedDpus   []MatchedDpu
}

// bmcProduct is `bmc_product`: the product the DPU's own BMC report names.
func bmcProduct(endpoint *Endpoint, rules HostBlueFieldRules) *DpuProduct {
	partNumber, ok := endpoint.Report.DpuPartNumber()
	if !ok {
		return nil
	}
	if p, ok := rules.ClassifyPartNumber(SourceDpuProductChassis, partNumber); ok {
		return &p
	}
	return nil
}

// targetMode is `target_mode`.
func targetMode(policy HostDpuPolicy, product *DpuProduct) *explorermodel.BlueFieldOperatingMode {
	switch policy {
	case PolicyNic:
		return explorermodel.Ptr(explorermodel.BlueFieldModeNic)
	case PolicyIgnore:
		return nil
	}
	if product == nil {
		return nil
	}
	switch *product {
	case ProductBlueField3Dpu:
		return explorermodel.Ptr(explorermodel.BlueFieldModeDpu)
	case ProductBlueField3SuperNic, ProductBlueField3SuperNic9D3B4:
		return explorermodel.Ptr(explorermodel.BlueFieldModeNic)
	}
	return nil
}

// DpuSerialIndex is the `dpu_sn_to_endpoint` map `explore_site` builds: each
// explored DPU by its `dpu_pairing_serial_number`. Rust collects a HashMap
// from hash-ordered endpoints, so for a duplicated serial the surviving
// endpoint is unspecified there; here the highest BMC address wins.
func DpuSerialIndex(exploredDpus map[netip.Addr]*Endpoint) map[string]*Endpoint {
	index := map[string]*Endpoint{}
	for _, addr := range sortedAddrs(exploredDpus) {
		ep := exploredDpus[addr]
		if sn, ok := ep.Report.DpuPairingSerialNumber(); ok {
			index[sn] = ep
		}
	}
	return index
}

// NewHostDpuMatches is `HostDpuMatches::new`: match inventory devices and
// configured DPU serials against explored DPU BMCs.
func NewHostDpuMatches(ep *Endpoint, dpuSnToEndpoint map[string]*Endpoint, expected *ExpectedMachine, policy HostDpuPolicy, rules HostBlueFieldRules) HostDpuMatches {
	inventoryDevices := devicesWithUniqueSerials(ep.Report, rules)

	// All unique device serial numbers reported by the host.
	inventorySerials := map[string]struct{}{}
	for i := range inventoryDevices {
		if s, ok := inventoryDevices[i].serial(); ok {
			inventorySerials[s] = struct{}{}
		}
	}

	// All unique DPU serial numbers from the expected host configuration:
	// trimmed, blank entries ignored, first occurrence kept.
	var configuredSerials []string
	if expected != nil {
		seen := map[string]struct{}{}
		for _, serial := range expected.FallbackDpuSerialNumbers {
			serial = strings.TrimSpace(serial)
			if serial == "" {
				continue
			}
			if _, dup := seen[serial]; dup {
				continue
			}
			seen[serial] = struct{}{}
			configuredSerials = append(configuredSerials, serial)
		}
	}
	isConfigured := func(serial string) bool {
		for _, c := range configuredSerials {
			if c == serial {
				return true
			}
		}
		return false
	}

	// Count reported devices identified as DPUs by part number or serial.
	reportedTotal := 0
	for i := range inventoryDevices {
		device := &inventoryDevices[i]
		if device.isBluefield() {
			reportedTotal++
			continue
		}
		if serial, ok := device.serial(); ok {
			if _, explored := dpuSnToEndpoint[serial]; explored || isConfigured(serial) {
				reportedTotal++
			}
		}
	}

	var matched []MatchedDpu
	// Resolve inventory devices using their host-reported part numbers.
	for i := range inventoryDevices {
		device := &inventoryDevices[i]
		serial, ok := device.serial()
		if !ok {
			continue
		}
		endpoint, ok := dpuSnToEndpoint[serial]
		if !ok {
			continue
		}
		// A present but unknown host part number suppresses the BMC mode
		// heuristic.
		var product *DpuProduct
		if device.partNumber != nil {
			product = device.bluefieldProduct
		} else {
			product = bmcProduct(endpoint, rules)
		}
		matched = append(matched, MatchedDpu{Endpoint: endpoint, TargetOperatingMode: targetMode(policy, product)})
	}
	// Configured serials already reported by the host use the inventory
	// path; resolve only the remaining ones through the fallback path.
	for _, serial := range configuredSerials {
		if _, reported := inventorySerials[serial]; reported {
			continue
		}
		endpoint, ok := dpuSnToEndpoint[serial]
		if !ok {
			continue
		}
		matched = append(matched, MatchedDpu{
			Endpoint:            endpoint,
			TargetOperatingMode: targetMode(policy, bmcProduct(endpoint, rules)),
			source:              matchSource{expectedSerial: serial},
		})
	}

	// Every configured serial must be explored, including ones also in
	// inventory.
	unexploredConfiguredTotal := 0
	for _, serial := range configuredSerials {
		if _, ok := dpuSnToEndpoint[serial]; !ok {
			unexploredConfiguredTotal++
		}
	}

	return HostDpuMatches{
		ExpectedTotal: max(reportedTotal, len(matched)+unexploredConfiguredTotal),
		MatchedDpus:   matched,
	}
}
