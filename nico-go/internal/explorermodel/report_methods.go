package explorermodel

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

const (
	// Stand-ins for a field the BMC left empty in a hardware class.
	absentManufacturer = "unknown"
	absentModel        = "nomodel"

	// GB200 reports the host BMC version in this firmware inventory entry.
	gb200HostBMCInventoryID = "FW_BMC_0"
	// GB200 leaves `System_0.BiosVersion` blank and reports the host BIOS here.
	gb200HostBIOSInventoryID = "HGX_FW_CPU_0"

	// The `ComponentIntegrityType` of a member that speaks SPDM.
	spdmIntegrityType = "SPDM"

	// DMI placeholders (crates/utils/src/lib.rs). The "Unspecified" serials
	// are what inband discovery delivers for a DPU, so the same values are
	// used here to derive the same MachineID.
	DefaultDpuDmiBoardSerialNumber   = "Unspecified Base Board Serial Number"
	DefaultDpuDmiChassisSerialNumber = "Unspecified Chassis Board Serial Number"
	DefaultDmiSystemManufacturer     = "Unspecified System Manufacturer"
	DefaultDmiSystemModel            = "Unspecified Model"
)

// DeriveHardwareClass derives an endpoint's hardware class from what its BMC
// reports about the host system: manufacturer and model, joined by `_`. The
// service root's vendor and product stand in for a field the system left
// empty. `ComputerSystem.SKU` is deliberately not part of the key.
func DeriveHardwareClass(system *ComputerSystem, rootVendor, rootProduct *string) string {
	var manufacturer, model *string
	if system != nil {
		manufacturer, model = system.Manufacturer, system.Model
	}
	return classField(manufacturer, rootVendor, absentManufacturer) + "_" +
		classField(model, rootProduct, absentModel)
}

func classField(preferred, fallback *string, absent string) string {
	for _, v := range []*string{preferred, fallback} {
		if v == nil {
			continue
		}
		if n := normalizeClassField(*v); n != "" {
			return n
		}
	}
	return absent
}

// normalizeClassField lowercases and joins the ASCII alphanumeric runs
// with `-`.
func normalizeClassField(value string) string {
	runs := strings.FieldsFunc(value, func(r rune) bool {
		return !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
	})
	return asciiLower(strings.Join(runs, "-"))
}

// AttesterSet is the SPDM-capable attesters one endpoint reported, and a
// digest identifying the set.
type AttesterSet struct {
	Digest string
	IDs    []string
}

func attesterSetOf(entries []ComponentIntegrityEntry) AttesterSet {
	ids := []string{}
	for _, e := range entries {
		if e.ComponentIntegrityType == spdmIntegrityType {
			ids = append(ids, e.ID)
		}
	}
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return AttesterSet{Digest: hex.EncodeToString(sum[:]), IDs: ids}
}

// NewReportWithError is Rust's `EndpointExplorationReport::new_with_error`: a
// report for an endpoint that could not be explored.
func NewReportWithError(e *EndpointExplorationError) EndpointExplorationReport {
	return EndpointExplorationReport{EndpointType: EndpointTypeUnknown, LastExplorationError: e}
}

// PrimarySystem returns the system selected for endpoint identity and host
// management: the first entry, or nil for a report without systems.
func (r *EndpointExplorationReport) PrimarySystem() *ComputerSystem {
	if len(r.Systems) == 0 {
		return nil
	}
	return &r.Systems[0]
}

// PowerStateAlert is the health alert `power_state_alert` builds (Rust
// `health_report::HealthProbeAlert` with `in_alert_since` and
// `tenant_message` unset).
type PowerStateAlert struct {
	ID              string
	Target          string
	Message         string
	Classifications []string
}

// PowerStateAlert builds a PoweredOff health alert from the primary system's
// power state. On and the transitional states raise no alert.
func (r *EndpointExplorationReport) PowerStateAlert(address netip.Addr) *PowerStateAlert {
	system := r.PrimarySystem()
	if system == nil {
		return nil
	}
	switch system.PowerState {
	case PowerStateOn, PowerStatePoweringOn, PowerStatePoweringOff:
		return nil
	}
	return &PowerStateAlert{
		ID:              "PoweredOff",
		Target:          address.String(),
		Message:         fmt.Sprintf("System \"%s\" power state is \"%s\"", system.ID, system.PowerState),
		Classifications: []string{"PreventAllocations"},
	}
}

// ModelName is Rust's `EndpointExplorationReport::model()`: the primary
// system model, falling back to DPU identification or the first chassis model.
func (r *EndpointExplorationReport) ModelName() (string, bool) {
	if system := r.PrimarySystem(); system != nil && system.Model != nil {
		return *system.Model, true
	}
	if r.IsDpu() {
		if m, ok := r.IdentifyDpu(); ok {
			return m.String(), true
		}
		return "unknown model", true
	}
	for i := range r.Chassis {
		if r.Chassis[i].Model != nil {
			return *r.Chassis[i].Model, true
		}
	}
	return "", false
}

// AllMacAddresses returns the system ethernet interface MACs followed by the
// chassis network adapter port MACs, without duplicates.
func (r *EndpointExplorationReport) AllMacAddresses() []nettype.MAC {
	seen := map[nettype.MAC]bool{}
	out := []nettype.MAC{}
	add := func(m nettype.MAC) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for i := range r.Systems {
		for _, e := range r.Systems[i].EthernetInterfaces {
			if e.MACAddress != nil {
				add(*e.MACAddress)
			}
		}
	}
	for i := range r.Chassis {
		for _, adapter := range r.Chassis[i].NetworkAdapters {
			for _, m := range adapter.PortMacAddresses {
				add(m)
			}
		}
	}
	return out
}

// FindInterfaceIDForMac finds the Redfish interface id of the host ethernet
// interface whose MAC matches. An interface that reports an empty id is
// treated as having none.
func (r *EndpointExplorationReport) FindInterfaceIDForMac(mac nettype.MAC) (string, bool) {
	for i := range r.Systems {
		for _, e := range r.Systems[i].EthernetInterfaces {
			if e.MACAddress != nil && *e.MACAddress == mac {
				if e.ID != nil && *e.ID != "" {
					return *e.ID, true
				}
				return "", false
			}
		}
	}
	return "", false
}

// HostPrimaryInterfaceSelection is a host primary interface decision made
// from one report.
type HostPrimaryInterfaceSelection struct {
	MacAddress nettype.MAC
	Source     BootInterfaceSelectionSource
}

// SelectHostPrimaryInterface is Rust's `select_host_primary_interface`. A
// declared primary wins when this report has it with a non-empty Redfish
// interface id; otherwise the pick is the lowest-PCI DPU host-PF interface.
func (r *EndpointExplorationReport) SelectHostPrimaryInterface(exploredDpus []ExploredDpu, declaredPrimary *nettype.MAC) *HostPrimaryInterfaceSelection {
	if declaredPrimary != nil {
		if _, ok := r.FindInterfaceIDForMac(*declaredPrimary); ok {
			return &HostPrimaryInterfaceSelection{MacAddress: *declaredPrimary, Source: BootSourceExpectedMachine}
		}
	}
	if len(r.Systems) == 0 {
		return nil
	}
	system := &r.Systems[0]

	var dpuMacs []nettype.MAC
	for i := range exploredDpus {
		if m := exploredDpus[i].HostPfMacAddress; m != nil {
			dpuMacs = append(dpuMacs, *m)
		}
	}

	// Only the interfaces mapped to a DPU count; every one of them must have
	// a usable ordering key.
	var best *EthernetInterface
	var bestKey []uint32
	for i := range system.EthernetInterfaces {
		e := &system.EthernetInterfaces[i]
		if e.MACAddress == nil || !slices.Contains(dpuMacs, *e.MACAddress) {
			continue
		}
		if e.UefiDevicePath == nil {
			return nil
		}
		key, err := e.UefiDevicePath.orderingKey()
		if err != nil {
			return nil
		}
		if best == nil || compareOrderingKeys(key, bestKey) < 0 {
			best, bestKey = e, key
		}
	}
	if best == nil {
		return nil
	}
	return &HostPrimaryInterfaceSelection{MacAddress: *best.MACAddress, Source: BootSourceRedfishUefiPci}
}

// AttesterSet returns the SPDM-capable attesters this report recorded, or
// false when the BMC reported no ComponentIntegrity collection at all.
func (r *EndpointExplorationReport) AttesterSet() (AttesterSet, bool) {
	if r.ComponentIntegrities == nil {
		return AttesterSet{}, false
	}
	return attesterSetOf(r.ComponentIntegrities), true
}

// BluefieldOperatingMode returns the operating mode a DPU's primary system
// reports.
func (r *EndpointExplorationReport) BluefieldOperatingMode() *BlueFieldOperatingMode {
	if r.IsDpu() && len(r.Systems) > 0 {
		return r.Systems[0].Attributes.NicMode
	}
	return nil
}

func chassisPartNumber(c *Chassis) (string, bool) { return trimmedNonEmpty(c.PartNumber) }

func chassisModel(c *Chassis) (string, bool) {
	m, ok := trimmedNonEmpty(c.Model)
	if !ok || asciiLower(m) == "n/a" {
		return "", false
	}
	return m, true
}

// DpuPartNumber returns a DPU's part number: Card1's, or else the first
// product BMC chassis that reports one.
func (r *EndpointExplorationReport) DpuPartNumber() (string, bool) {
	if !r.IsDpu() {
		return "", false
	}
	for i := range r.Chassis {
		if r.Chassis[i].ID == "Card1" {
			if p, ok := chassisPartNumber(&r.Chassis[i]); ok {
				return p, true
			}
			break
		}
	}
	for i := range r.Chassis {
		if IsDpuProductChassisID(r.Chassis[i].ID) {
			if p, ok := chassisPartNumber(&r.Chassis[i]); ok {
				return p, true
			}
		}
	}
	return "", false
}

// IsBluefieldSystem reports whether the ComputerSystem identifies a BlueField
// endpoint.
func IsBluefieldSystem(system *ComputerSystem) bool { return IsBluefieldSystemID(system.ID) }

// IsDpu reports whether the explored endpoint is a DPU.
func (r *EndpointExplorationReport) IsDpu() bool {
	system := r.PrimarySystem()
	return system != nil && IsBluefieldSystem(system)
}

// IsPowerShelf reports whether the explored endpoint is a power shelf: a
// chassis ID containing "powershelf", or a chassis "chassis" whose
// manufacturer contains "lite-on" or "delta".
func (r *EndpointExplorationReport) IsPowerShelf() bool {
	for i := range r.Chassis {
		c := &r.Chassis[i]
		if strings.Contains(strings.ToLower(c.ID), "powershelf") {
			return true
		}
		if c.ID == "chassis" && c.Manufacturer != nil {
			m := strings.ToLower(*c.Manufacturer)
			if strings.Contains(m, "lite-on") || strings.Contains(m, "delta") {
				return true
			}
		}
	}
	return false
}

// IsSwitch reports whether the explored endpoint is a switch.
func (r *EndpointExplorationReport) IsSwitch() bool {
	for i := range r.Chassis {
		if strings.Contains(strings.ToLower(r.Chassis[i].ID), "mgx_nvswitch_0") {
			return true
		}
	}
	return false
}

// IdentifyDpu returns the DPU model when the endpoint is a DPU (false
// otherwise). The model is DpuModelUnknown when no generation is recognized
// or recognized generations conflict.
func (r *EndpointExplorationReport) IdentifyDpu() (DpuModel, bool) {
	if !r.IsDpu() {
		return DpuModelUnknown, false
	}
	var rootProduct *string
	if r.ServiceRoot != nil {
		rootProduct = r.ServiceRoot.Product
	}
	var models []ChassisModel
	for i := range r.Chassis {
		if r.Chassis[i].Model != nil {
			models = append(models, ChassisModel{r.Chassis[i].ID, *r.Chassis[i].Model})
		}
	}
	generation, ok := IdentifyBluefieldGeneration(rootProduct, models)
	if !ok {
		return DpuModelUnknown, true
	}
	return generation, true
}

// CreateTemporaryDmiData builds the DMI data site explorer uses for a DPU it
// discovered out of band.
func (r *EndpointExplorationReport) CreateTemporaryDmiData(serialNumber string, vendor, model *string) DmiData {
	sysVendor := DefaultDmiSystemManufacturer
	if vendor != nil {
		sysVendor = *vendor
	}
	productName := DefaultDmiSystemModel
	if model != nil {
		productName = *model
	}
	return DmiData{
		ProductSerial: trimSpace(serialNumber),
		ChassisSerial: DefaultDpuDmiChassisSerialNumber,
		BoardSerial:   DefaultDpuDmiBoardSerialNumber,
		SysVendor:     sysVendor,
		BoardName:     "BlueField SoC",
		ProductName:   productName,
	}
}

// dpuProductChassisSerial returns the first non-blank, trimmed serial of a
// DPU product chassis.
func (r *EndpointExplorationReport) dpuProductChassisSerial() (string, bool) {
	for i := range r.Chassis {
		if IsDpuProductChassisID(r.Chassis[i].ID) {
			if s, ok := trimmedNonEmpty(r.Chassis[i].SerialNumber); ok {
				return s, true
			}
		}
	}
	return "", false
}

func (r *EndpointExplorationReport) machineIDSerialNumber() (string, bool) {
	if len(r.Systems) > 0 {
		if s, ok := trimmedNonEmpty(r.Systems[0].SerialNumber); ok {
			return s, true
		}
	}
	if r.IsDpu() {
		// BF4 reports no system serial in Redfish; the stable product serial
		// is on the product BMC chassis.
		return r.dpuProductChassisSerial()
	}
	return "", false
}

// GenerateMachineID tries to generate and store a MachineID for the endpoint.
// A DPU gets a DPU ID; any other endpoint gets a predicted-host ID only when
// forcePredictedHost is set, and otherwise (nil, nil). Without a usable
// serial number it returns a MissingHardwareInfoError of kind MissingSerial.
func (r *EndpointExplorationReport) GenerateMachineID(forcePredictedHost bool) (*MachineID, error) {
	serial, ok := r.machineIDSerialNumber()
	if !ok {
		return nil, &MissingHardwareInfoError{Kind: MissingSerial}
	}
	var vendor, model *string
	if len(r.Systems) > 0 {
		vendor, model = r.Systems[0].Manufacturer, r.Systems[0].Model
	}
	dmi := r.CreateTemporaryDmiData(serial, vendor, model)
	// Only the DMI data is read to mint the ID.
	info := HardwareInfo{DmiData: &dmi, MachineType: CpuArchUnknown}

	var machineType MachineType
	switch {
	case r.IsDpu():
		machineType = MachineTypeDpu
	case forcePredictedHost:
		machineType = MachineTypePredictedHost
	default:
		return nil, nil
	}
	id, err := MachineIDFromHardwareInfoWithType(&info, machineType)
	if err != nil {
		return nil, err
	}
	r.MachineID = &id
	return r.MachineID, nil
}

// GeneratePowerShelfID generates and stores a PowerShelfID from the first
// chassis. Rust panics on a report without chassis; this returns an error.
func (r *EndpointExplorationReport) GeneratePowerShelfID() (*PowerShelfID, error) {
	if len(r.Chassis) == 0 {
		return nil, errors.New("power shelf report has no chassis")
	}
	chassis := &r.Chassis[0]
	serial, _ := chassis.InventorySerialNumber()
	var manufacturer, model string
	if chassis.Manufacturer != nil {
		manufacturer = *chassis.Manufacturer
	}
	if chassis.Model != nil {
		model = *chassis.Model
	}
	id := PowerShelfIDFromHardwareInfo(serial, manufacturer, model)
	r.PowerShelfID = &id
	return r.PowerShelfID, nil
}

// isSwitchChassisValid reports whether the chassis has a serial usable for
// switch ID generation: not missing, not blank, not "NA".
func isSwitchChassisValid(c *Chassis) bool {
	serial, ok := c.InventorySerialNumber()
	return ok && serial != "" && serial != "NA"
}

func (r *EndpointExplorationReport) querySwitchChassisSubsystem(id string) *Chassis {
	id = strings.ToLower(id)
	for i := range r.Chassis {
		if strings.ToLower(r.Chassis[i].ID) == id {
			if isSwitchChassisValid(&r.Chassis[i]) {
				return &r.Chassis[i]
			}
			return nil
		}
	}
	return nil
}

// SwitchChassis returns the discovered switch chassis used for hardware
// identity: `MGX_NVSwitch_0`, or `Chassis_0` when the former has no usable
// serial.
func (r *EndpointExplorationReport) SwitchChassis() *Chassis {
	if c := r.querySwitchChassisSubsystem("mgx_nvswitch_0"); c != nil {
		return c
	}
	return r.querySwitchChassisSubsystem("chassis_0")
}

// GenerateSwitchID generates and stores a SwitchID from the discovered
// chassis identity.
func (r *EndpointExplorationReport) GenerateSwitchID() (*SwitchID, error) {
	chassis := r.SwitchChassis()
	if chassis == nil {
		return nil, &MissingHardwareInfoError{Kind: MissingSerial}
	}
	serial, ok := chassis.InventorySerialNumber()
	if !ok {
		return nil, &MissingHardwareInfoError{Kind: MissingSerial}
	}
	manufacturer := "NVIDIA"
	if chassis.Manufacturer != nil {
		manufacturer = *chassis.Manufacturer
	}
	id, err := SwitchIDFromHardwareInfo(serial, manufacturer, "Switch")
	if err != nil {
		return nil, err
	}
	r.SwitchID = &id
	return r.SwitchID, nil
}

// InventoryMap returns the FirmwareInventory service's entries by ID. A later
// entry with a repeated ID replaces an earlier one.
func (r *EndpointExplorationReport) InventoryMap() map[string]*Inventory {
	out := map[string]*Inventory{}
	for i := range r.Service {
		if r.Service[i].ID == "FirmwareInventory" {
			for j := range r.Service[i].Inventories {
				inv := &r.Service[i].Inventories[j]
				out[inv.ID] = inv
			}
			break
		}
	}
	return out
}

// firmwareInventoryVersion returns a non-blank version from one exact
// firmware inventory entry (the first with that ID).
func (r *EndpointExplorationReport) firmwareInventoryVersion(inventoryID string) (string, bool) {
	for i := range r.Service {
		if r.Service[i].ID != "FirmwareInventory" {
			continue
		}
		for j := range r.Service[i].Inventories {
			if r.Service[i].Inventories[j].ID == inventoryID {
				return trimmedNonEmpty(r.Service[i].Inventories[j].Version)
			}
		}
		break
	}
	return "", false
}

// ObservedHostBMCVersion is the BMC firmware observed from the standard entry
// or GB200's host BMC entry.
func (r *EndpointExplorationReport) ObservedHostBMCVersion() (string, bool) {
	if v, ok := r.firmwareInventoryVersion("BMC"); ok {
		return v, true
	}
	return r.firmwareInventoryVersion(gb200HostBMCInventoryID)
}

// SystemBIOSVersion is the host BIOS/UEFI version observed on `System_0`.
func (r *EndpointExplorationReport) SystemBIOSVersion() (string, bool) {
	for i := range r.Systems {
		if r.Systems[i].ID == "System_0" {
			return trimmedNonEmpty(r.Systems[i].BiosVersion)
		}
	}
	return "", false
}

// ObservedHostBIOSVersion is the host BIOS observed from `System_0` or
// GB200's firmware inventory fallback.
func (r *EndpointExplorationReport) ObservedHostBIOSVersion() (string, bool) {
	if v, ok := r.SystemBIOSVersion(); ok {
		return v, true
	}
	return r.firmwareInventoryVersion(gb200HostBIOSInventoryID)
}

// DpuComponentVersion returns the DPU's BMC or UEFI version.
func (r *EndpointExplorationReport) DpuComponentVersion(component FirmwareComponentType) (string, bool) {
	switch component.normalized() {
	case FirmwareBmc:
		return r.DpuBMCVersion(), true
	case FirmwareUefi:
		return r.DpuUEFIVersion()
	}
	return "", false
}

// DpuBMCVersion returns the DPU BMC firmware version, lowercased and without
// the "bf-"/"bf4-" prefix, or "0" when no BMC firmware entry reports one.
// BF3 exposes it as an inventory id containing "BMC_Firmware"; BF4 uses an id
// ending in "BlueField_FW_BMC_0".
func (r *EndpointExplorationReport) DpuBMCVersion() string {
	version := "0"
	inventories := r.InventoryMap()
	// Rust takes the first match in HashMap iteration order; the ids are
	// unique per report. Sorted order makes the choice deterministic here.
	ids := make([]string, 0, len(inventories))
	for id := range inventories {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if strings.Contains(id, "BMC_Firmware") || strings.HasSuffix(id, "BlueField_FW_BMC_0") {
			if v := inventories[id].Version; v != nil {
				version = *v
			}
			break
		}
	}
	version = strings.ToLower(version)
	version = strings.ReplaceAll(version, "bf-", "")
	return strings.ReplaceAll(version, "bf4-", "")
}

// DpuUEFIVersion returns the version of the `DPU_UEFI` inventory entry.
func (r *EndpointExplorationReport) DpuUEFIVersion() (string, bool) {
	if inv, ok := r.InventoryMap()["DPU_UEFI"]; ok && inv.Version != nil {
		return *inv.Version, true
	}
	return "", false
}

// RackPosition computes rack position from normalized inventory. Chassis
// values take precedence over the canonical HGX GPU's position per field;
// the deprecated cached report fields supply values missing from both.
func (r *EndpointExplorationReport) RackPosition() RackPosition {
	var processor *Processor
	for i := range r.Systems {
		if r.Systems[i].ID == "HGX_Baseboard_0" {
			for j := range r.Systems[i].Processors {
				if r.Systems[i].Processors[j].ID == "GPU_0" {
					processor = &r.Systems[i].Processors[j]
					break
				}
			}
			break
		}
	}
	firstChassis := func(field func(*Chassis) *int32) *int32 {
		for i := range r.Chassis {
			if v := field(&r.Chassis[i]); v != nil {
				return v
			}
		}
		return nil
	}
	or := func(values ...*int32) *int32 {
		for _, v := range values {
			if v != nil {
				return v
			}
		}
		return nil
	}
	var processorSlot, processorTray *int32
	if processor != nil {
		processorSlot, processorTray = processor.PhysicalSlotNumber, processor.ComputeTrayIndex
	}
	return RackPosition{
		PhysicalSlotNumber: or(firstChassis(func(c *Chassis) *int32 { return c.PhysicalSlotNumber }), processorSlot, r.PhysicalSlotNumber),
		ComputeTrayIndex:   or(firstChassis(func(c *Chassis) *int32 { return c.ComputeTrayIndex }), processorTray, r.ComputeTrayIndex),
		TopologyID:         or(firstChassis(func(c *Chassis) *int32 { return c.TopologyID }), r.TopologyID),
		RevisionID:         or(firstChassis(func(c *Chassis) *int32 { return c.RevisionID }), r.RevisionID),
	}
}

// ParsePositionInfo fills the report's legacy position fields from collected
// inventory, preserving existing values. Deprecated in Rust; kept for the
// legacy writer contract.
func (r *EndpointExplorationReport) ParsePositionInfo() {
	position := r.RackPosition()
	if r.PhysicalSlotNumber == nil {
		r.PhysicalSlotNumber = position.PhysicalSlotNumber
	}
	if r.ComputeTrayIndex == nil {
		r.ComputeTrayIndex = position.ComputeTrayIndex
	}
	if r.TopologyID == nil {
		r.TopologyID = position.TopologyID
	}
	if r.RevisionID == nil {
		r.RevisionID = position.RevisionID
	}
}

// ExploredMlxDevice is a Mellanox/BlueField device surfaced from a host BMC's
// Redfish PCIe inventory.
type ExploredMlxDevice struct {
	HostBmcIP       netip.Addr
	MachineID       *MachineID
	DeviceKind      MlxDeviceKind
	PCIeID          *string
	PartNumber      *string
	SerialNumber    *string
	FirmwareVersion *string
	Description     *string
	DpuBmcIP        *netip.Addr
	NicMode         *BlueFieldOperatingMode
}

type exploredMlxDeviceJSON struct {
	HostBmcIP       jsonIP                  `json:"HostBmcIp"`
	MachineID       *MachineID              `json:"MachineId,omitempty"`
	DeviceKind      MlxDeviceKind           `json:"DeviceKind"`
	PCIeID          *string                 `json:"PcieId,omitempty"`
	PartNumber      *string                 `json:"PartNumber,omitempty"`
	SerialNumber    *string                 `json:"SerialNumber,omitempty"`
	FirmwareVersion *string                 `json:"FirmwareVersion,omitempty"`
	Description     *string                 `json:"Description,omitempty"`
	DpuBmcIP        *jsonIP                 `json:"DpuBmcIp,omitempty"`
	NicMode         *BlueFieldOperatingMode `json:"NicMode,omitempty"`
}

func (d ExploredMlxDevice) MarshalJSON() ([]byte, error) {
	out := exploredMlxDeviceJSON{
		HostBmcIP:       jsonIP(d.HostBmcIP),
		MachineID:       d.MachineID,
		DeviceKind:      d.DeviceKind,
		PCIeID:          d.PCIeID,
		PartNumber:      d.PartNumber,
		SerialNumber:    d.SerialNumber,
		FirmwareVersion: d.FirmwareVersion,
		Description:     d.Description,
		NicMode:         d.NicMode,
	}
	if d.DpuBmcIP != nil {
		out.DpuBmcIP = Ptr(jsonIP(*d.DpuBmcIP))
	}
	return marshalNoEscape(out)
}

func (d *ExploredMlxDevice) UnmarshalJSON(data []byte) error {
	var in exploredMlxDeviceJSON
	if err := decodeObject(data, "ExploredMlxDevice", &in, []string{"HostBmcIp", "DeviceKind"}); err != nil {
		return err
	}
	*d = ExploredMlxDevice{
		HostBmcIP:       netip.Addr(in.HostBmcIP),
		MachineID:       in.MachineID,
		DeviceKind:      in.DeviceKind,
		PCIeID:          in.PCIeID,
		PartNumber:      in.PartNumber,
		SerialNumber:    in.SerialNumber,
		FirmwareVersion: in.FirmwareVersion,
		Description:     in.Description,
		NicMode:         in.NicMode,
	}
	if in.DpuBmcIP != nil {
		d.DpuBmcIP = Ptr(netip.Addr(*in.DpuBmcIP))
	}
	return nil
}

// ExploredMlxDevices projects this report's Redfish PCIe inventory into one
// ExploredMlxDevice per BlueField device. DpuBmcIP and NicMode are left unset.
func (r *EndpointExplorationReport) ExploredMlxDevices(hostBmcIP netip.Addr) []ExploredMlxDevice {
	out := []ExploredMlxDevice{}
	for i := range r.Systems {
		for j := range r.Systems[i].PCIeDevices {
			d := &r.Systems[i].PCIeDevices[j]
			if !d.IsBluefield() {
				continue
			}
			out = append(out, ExploredMlxDevice{
				HostBmcIP:       hostBmcIP,
				MachineID:       r.MachineID,
				DeviceKind:      MlxDeviceKindFromPartNumber(d.PartNumber),
				PCIeID:          d.ID,
				PartNumber:      d.PartNumber,
				SerialNumber:    d.SerialNumber,
				FirmwareVersion: d.FirmwareVersion,
				Description:     d.Description,
			})
		}
	}
	return out
}

// HasBluefieldDevices reports whether the PCIe inventory holds any BlueField
// device.
func (r *EndpointExplorationReport) HasBluefieldDevices() bool {
	for i := range r.Systems {
		for j := range r.Systems[i].PCIeDevices {
			if r.Systems[i].PCIeDevices[j].IsBluefield() {
				return true
			}
		}
	}
	return false
}

// BluefieldDeviceSerials returns the trimmed, non-empty serial numbers of the
// BlueField devices in the PCIe inventory.
func (r *EndpointExplorationReport) BluefieldDeviceSerials() []string {
	out := []string{}
	for i := range r.Systems {
		for j := range r.Systems[i].PCIeDevices {
			d := &r.Systems[i].PCIeDevices[j]
			if !d.IsBluefield() {
				continue
			}
			if s, ok := trimmedNonEmpty(d.SerialNumber); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// DpuPairingSerialNumber is the serial key used to join a DPU BMC endpoint to
// the same DPU as reported by its host BMC: the system serial, or for BF4 the
// product BMC chassis serial.
func (r *EndpointExplorationReport) DpuPairingSerialNumber() (string, bool) {
	if !r.IsDpu() {
		return "", false
	}
	if s, ok := trimmedNonEmpty(r.Systems[0].SerialNumber); ok {
		return s, true
	}
	return r.dpuProductChassisSerial()
}

func usableSerial(value *string) (string, bool) { return trimmedNonEmpty(value) }

func matchesField(pattern *Pattern, value *string) bool {
	return pattern == nil || (value != nil && pattern.Matches(*value))
}

func (r *EndpointExplorationReport) firstUsableSerial(sources []HostSerialSource) (string, bool) {
	for _, source := range sources {
		switch source.Kind {
		case HostSerialSystemSerial:
			system := r.PrimarySystem()
			if system == nil {
				continue
			}
			if s, ok := usableSerial(system.SerialNumber); ok {
				return s, true
			}
		case HostSerialSystemSku:
			system := r.PrimarySystem()
			if system == nil {
				continue
			}
			if s, ok := usableSerial(system.Sku); ok {
				return s, true
			}
		case HostSerialChassis:
			for i := range r.Chassis {
				if source.ChassisID.Matches(r.Chassis[i].ID) {
					if s, ok := usableSerial(r.Chassis[i].SerialNumber); ok {
						return s, true
					}
				}
			}
		case HostSerialChassisAssembly:
			for i := range r.Chassis {
				if !source.ChassisID.Matches(r.Chassis[i].ID) {
					continue
				}
				for j := range r.Chassis[i].Assemblies {
					a := &r.Chassis[i].Assemblies[j]
					if matchesField(source.Name, a.Name) && matchesField(source.Model, a.Model) && matchesField(source.MemberID, &a.MemberID) {
						if s, ok := usableSerial(a.SerialNumber); ok {
							return s, true
						}
					}
				}
			}
		}
	}
	return "", false
}

// MatchesExpectedSerialNumber is Rust's `matches_expected_serial_number`. A
// usable site override is authoritative for a host. Otherwise the
// primary-system serial and SKU remain valid alongside the built-in tray or
// fallback chassis serial.
func (r *EndpointExplorationReport) MatchesExpectedSerialNumber(expected string, rules HostSerialRules) bool {
	isHost := !(r.IsDpu() || r.IsSwitch() || r.IsPowerShelf())
	class := r.HardwareClass
	if isHost {
		if serial, ok := r.firstUsableSerial(rules.SiteSources(class)); ok {
			return serial == expected
		}
	}
	if system := r.PrimarySystem(); system != nil && (system.CheckSerialNumber(expected) || system.CheckSku(expected)) {
		return true
	}
	if isHost {
		if serial, ok := r.firstUsableSerial(BuiltInHostSerialSources(class)); ok {
			return serial == expected
		}
	}
	for i := range r.Chassis {
		c := &r.Chassis[i]
		var serial string
		var ok bool
		if isHost {
			if c.SerialNumber != nil {
				serial, ok = trimSpace(*c.SerialNumber), true
			}
		} else {
			serial, ok = c.InventorySerialNumber()
		}
		if ok && serial == expected {
			return true
		}
	}
	return false
}
