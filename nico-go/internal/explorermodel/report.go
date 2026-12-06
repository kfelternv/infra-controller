package explorermodel

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Duration is `std::time::Duration` with serde's encoding:
// `{"secs":1,"nanos":111000000}`.
type Duration struct {
	Secs  uint64 `json:"secs"`
	Nanos uint32 `json:"nanos"`
}

// DurationFrom converts a non-negative time.Duration.
func DurationFrom(d time.Duration) Duration {
	if d < 0 {
		d = 0
	}
	return Duration{Secs: uint64(d / time.Second), Nanos: uint32(d % time.Second)}
}

// Std converts to a time.Duration, saturating at the maximum.
func (d Duration) Std() time.Duration {
	const maxSecs = uint64((1<<63 - 1) / int64(time.Second))
	if d.Secs > maxSecs {
		return time.Duration(1<<63 - 1)
	}
	return time.Duration(d.Secs)*time.Second + time.Duration(d.Nanos)
}

func (d *Duration) UnmarshalJSON(data []byte) error {
	// serde accepts the struct as a map or as a `[secs, nanos]` sequence.
	var seq []json.RawMessage
	if json.Unmarshal(data, &seq) == nil && seq != nil {
		if len(seq) != 2 {
			return fmt.Errorf("Duration: invalid length %d, expected struct Duration with 2 elements", len(seq))
		}
		var out Duration
		if err := json.Unmarshal(seq[0], &out.Secs); err != nil {
			return fmt.Errorf("Duration: %w", err)
		}
		if err := json.Unmarshal(seq[1], &out.Nanos); err != nil {
			return fmt.Errorf("Duration: %w", err)
		}
		*d = out
		return nil
	}
	type plain Duration
	var out plain
	if err := decodeObject(data, "Duration", &out, []string{"secs", "nanos"}); err != nil {
		return err
	}
	*d = Duration(out)
	return nil
}

// ComponentIntegrityEntry is one member of a BMC's ComponentIntegrity
// collection, before any eligibility filter.
type ComponentIntegrityEntry struct {
	ID                        string `json:"Id"`
	ComponentIntegrityType    string `json:"ComponentIntegrityType"`
	ComponentIntegrityEnabled bool   `json:"ComponentIntegrityEnabled"`
}

func (c *ComponentIntegrityEntry) UnmarshalJSON(data []byte) error {
	type plain ComponentIntegrityEntry
	return decodeFresh(data, "ComponentIntegrityEntry", (*plain)(c),
		[]string{"Id", "ComponentIntegrityType", "ComponentIntegrityEnabled"})
}

// EndpointExplorationReport is the data gathered about one endpoint during
// site exploration. It is stored as JSON in explored_endpoints, so the format
// can only change in a backward compatible way.
//
// Rust `Option<T>` fields are pointers (nil is `None`). ComponentIntegrities
// is `Option<Vec<_>>`: nil means the BMC reported no collection, a non-nil
// empty slice means it reported an empty one.
type EndpointExplorationReport struct {
	// The type of the endpoint.
	EndpointType EndpointType
	// If the endpoint could not be explored, the last error.
	LastExplorationError *EndpointExplorationError
	// The time the last exploration of the endpoint took.
	LastExplorationLatency *Duration
	// Vendor as reported by Redfish.
	Vendor *BMCVendor
	// The Redfish service root as the BMC reported it.
	ServiceRoot *ServiceRoot
	// The class DeriveHardwareClass derived from what the BMC reported.
	HardwareClass *string
	Managers      []Manager
	// ComputerSystems reported by Redfish, with the primary system first.
	Systems                       []ComputerSystem
	Chassis                       []Chassis
	Service                       []Service
	ComponentIntegrities          []ComponentIntegrityEntry
	ComponentIntegrityUnavailable bool
	MachineID                     *MachineID
	// Parsed versions.
	Versions map[FirmwareComponentType]string
	// Model, parsed out of chassis and service.
	Model              *string
	MachineSetupStatus *MachineSetupStatus
	SecureBootStatus   *SecureBootStatus
	LockdownStatus     *LockdownStatus
	PowerShelfID       *PowerShelfID
	SwitchID           *SwitchID
	// Legacy cached position; retained for compatibility with stored reports.
	// Use RackPosition instead.
	PhysicalSlotNumber *int32
	ComputeTrayIndex   *int32
	TopologyID         *int32
	RevisionID         *int32
}

// reportJSON is the wire form of EndpointExplorationReport; field order and
// the omit rules follow the Rust struct.
type reportJSON struct {
	EndpointType                  EndpointType              `json:"EndpointType"`
	LastExplorationError          *EndpointExplorationError `json:"LastExplorationError"`
	LastExplorationLatency        *Duration                 `json:"LastExplorationLatency,omitempty"`
	Vendor                        *BMCVendor                `json:"Vendor,omitempty"`
	ServiceRoot                   *ServiceRoot              `json:"ServiceRoot,omitempty"`
	HardwareClass                 *string                   `json:"HardwareClass,omitempty"`
	Managers                      []Manager                 `json:"Managers,omitempty"`
	Systems                       []ComputerSystem          `json:"Systems,omitempty"`
	Chassis                       []Chassis                 `json:"Chassis,omitempty"`
	Service                       []Service                 `json:"Service,omitempty"`
	ComponentIntegrities          []ComponentIntegrityEntry `json:"ComponentIntegrities,omitzero"`
	ComponentIntegrityUnavailable bool                      `json:"ComponentIntegrityUnavailable,omitempty"`
	MachineID                     *MachineID                `json:"MachineId,omitempty"`
	Versions                      map[string]string         `json:"Versions,omitempty"`
	Model                         *string                   `json:"Model,omitempty"`
	MachineSetupStatus            *MachineSetupStatus       `json:"MachineSetupStatus,omitempty"`
	SecureBootStatus              *SecureBootStatus         `json:"SecureBootStatus,omitempty"`
	LockdownStatus                *LockdownStatus           `json:"LockdownStatus,omitempty"`
	PowerShelfID                  *PowerShelfID             `json:"PowerShelfId,omitempty"`
	SwitchID                      *SwitchID                 `json:"SwitchId,omitempty"`
	PhysicalSlotNumber            *int32                    `json:"PhysicalSlotNumber,omitempty"`
	ComputeTrayIndex              *int32                    `json:"ComputeTrayIndex,omitempty"`
	TopologyID                    *int32                    `json:"TopologyId,omitempty"`
	RevisionID                    *int32                    `json:"RevisionId,omitempty"`
}

func (r EndpointExplorationReport) MarshalJSON() ([]byte, error) {
	out := reportJSON{
		EndpointType:                  r.EndpointType,
		LastExplorationError:          r.LastExplorationError,
		LastExplorationLatency:        r.LastExplorationLatency,
		Vendor:                        r.Vendor,
		ServiceRoot:                   r.ServiceRoot,
		HardwareClass:                 r.HardwareClass,
		Managers:                      r.Managers,
		Systems:                       r.Systems,
		Chassis:                       r.Chassis,
		Service:                       r.Service,
		ComponentIntegrities:          r.ComponentIntegrities,
		ComponentIntegrityUnavailable: r.ComponentIntegrityUnavailable,
		MachineID:                     r.MachineID,
		Model:                         r.Model,
		MachineSetupStatus:            r.MachineSetupStatus,
		SecureBootStatus:              r.SecureBootStatus,
		LockdownStatus:                r.LockdownStatus,
		PowerShelfID:                  r.PowerShelfID,
		SwitchID:                      r.SwitchID,
		PhysicalSlotNumber:            r.PhysicalSlotNumber,
		ComputeTrayIndex:              r.ComputeTrayIndex,
		TopologyID:                    r.TopologyID,
		RevisionID:                    r.RevisionID,
	}
	if len(r.Versions) > 0 {
		out.Versions = make(map[string]string, len(r.Versions))
		for k, v := range r.Versions {
			out.Versions[k.ConfigName()] = v
		}
	}
	return marshalNoEscape(out)
}

func (r *EndpointExplorationReport) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("EndpointExplorationReport: %w", err)
	}
	// `MachineSetupStatus` has the serde alias `ForgeSetupStatus`.
	_, hasAlias := keys["ForgeSetupStatus"]
	_, hasName := keys["MachineSetupStatus"]
	if hasAlias && hasName {
		return fmt.Errorf("EndpointExplorationReport: duplicate field `MachineSetupStatus`")
	}
	var in struct {
		reportJSON
		Versions         map[FirmwareComponentType]string `json:"Versions"`
		ForgeSetupStatus *MachineSetupStatus              `json:"ForgeSetupStatus"`
	}
	if err := decodeObject(data, "EndpointExplorationReport", &in, []string{"EndpointType"}); err != nil {
		return err
	}
	if hasAlias {
		in.MachineSetupStatus = in.ForgeSetupStatus
	}
	*r = EndpointExplorationReport{
		EndpointType:                  in.EndpointType,
		LastExplorationError:          in.LastExplorationError,
		LastExplorationLatency:        in.LastExplorationLatency,
		Vendor:                        in.Vendor,
		ServiceRoot:                   in.ServiceRoot,
		HardwareClass:                 in.HardwareClass,
		Managers:                      in.Managers,
		Systems:                       in.Systems,
		Chassis:                       in.Chassis,
		Service:                       in.Service,
		ComponentIntegrities:          in.ComponentIntegrities,
		ComponentIntegrityUnavailable: in.ComponentIntegrityUnavailable,
		MachineID:                     in.MachineID,
		Versions:                      in.Versions,
		Model:                         in.Model,
		MachineSetupStatus:            in.MachineSetupStatus,
		SecureBootStatus:              in.SecureBootStatus,
		LockdownStatus:                in.LockdownStatus,
		PowerShelfID:                  in.PowerShelfID,
		SwitchID:                      in.SwitchID,
		PhysicalSlotNumber:            in.PhysicalSlotNumber,
		ComputeTrayIndex:              in.ComputeTrayIndex,
		TopologyID:                    in.TopologyID,
		RevisionID:                    in.RevisionID,
	}
	return nil
}

// PCIeDevice is a PCIe device reported for a computer system.
type PCIeDevice struct {
	Description     *string       `json:"Description"`
	FirmwareVersion *string       `json:"FirmwareVersion"`
	GpuVendor       *string       `json:"GpuVendor"`
	ID              *string       `json:"Id"`
	Manufacturer    *string       `json:"Manufacturer"`
	Name            *string       `json:"Name"`
	PartNumber      *string       `json:"PartNumber"`
	SerialNumber    *string       `json:"SerialNumber"`
	Status          *SystemStatus `json:"Status"`
}

func (d *PCIeDevice) UnmarshalJSON(data []byte) error {
	type plain PCIeDevice
	return decodeFresh(data, "PCIeDevice", (*plain)(d), nil)
}

func (a *ComputerSystemAttributes) UnmarshalJSON(data []byte) error {
	type plain ComputerSystemAttributes
	return decodeFresh(data, "ComputerSystemAttributes", (*plain)(a), nil)
}

func (r *ServiceRoot) UnmarshalJSON(data []byte) error {
	type plain ServiceRoot
	return decodeFresh(data, "ServiceRoot", (*plain)(r), nil)
}

// IsBluefield reports whether the device is a BlueField.
func (d *PCIeDevice) IsBluefield() bool {
	return d.PartNumber != nil && IsBluefieldPartNumber(*d.PartNumber)
}

// SystemStatus is the Redfish status of a device.
type SystemStatus struct {
	Health       *string `json:"Health"`
	HealthRollup *string `json:"HealthRollup"`
	State        string  `json:"State"`
}

func (s *SystemStatus) UnmarshalJSON(data []byte) error {
	type plain SystemStatus
	return decodeFresh(data, "SystemStatus", (*plain)(s), []string{"State"})
}

// ComputerSystemAttributes are the BlueField attributes of a system.
type ComputerSystemAttributes struct {
	NicMode               *BlueFieldOperatingMode `json:"NicMode"`
	IsInfiniteBootEnabled *bool                   `json:"IsInfiniteBootEnabled"`
}

// ComputerSystem matches the Redfish definition. Processors is
// `Option<Vec<_>>`: nil when processor discovery was not requested.
type ComputerSystem struct {
	EthernetInterfaces []EthernetInterface      `json:"EthernetInterfaces,omitempty"`
	ID                 string                   `json:"Id"`
	Manufacturer       *string                  `json:"Manufacturer"`
	Model              *string                  `json:"Model"`
	SerialNumber       *string                  `json:"SerialNumber"`
	Attributes         ComputerSystemAttributes `json:"Attributes"`
	PCIeDevices        []PCIeDevice             `json:"PcieDevices,omitempty"`
	Processors         []Processor              `json:"Processors,omitzero"`
	BaseMac            *BaseMac                 `json:"BaseMac"`
	PowerState         PowerState               `json:"PowerState"`
	Sku                *string                  `json:"Sku"`
	BootOrder          *BootOrder               `json:"BootOrder,omitempty"`
	// Version reported by the Redfish `ComputerSystem.BiosVersion` property.
	BiosVersion *string `json:"BiosVersion,omitempty"`
	// SSH port for the system's Redfish serial-console service.
	SerialConsoleSSHPort *uint16 `json:"SerialConsoleSshPort,omitempty"`
	// IPMI SOL port for the managed system, when reported by Redfish.
	SerialConsoleIPMIPort *uint16 `json:"SerialConsoleIpmiPort,omitempty"`
	PartNumber            *string `json:"PartNumber,omitempty"`
}

func (c *ComputerSystem) UnmarshalJSON(data []byte) error {
	type plain ComputerSystem
	// `base_mac_deserialize`: a string that does not parse reads as None.
	in := struct {
		*plain
		BaseMac *string `json:"BaseMac"`
	}{plain: (*plain)(c)}
	*c = ComputerSystem{}
	if err := decodeObject(data, "ComputerSystem", &in, []string{"Id"}); err != nil {
		return err
	}
	if in.BaseMac != nil {
		if m, err := ParseBaseMac(*in.BaseMac); err == nil {
			c.BaseMac = &m
		}
	}
	return nil
}

// CheckSerialNumber reports whether the system serial equals the expected one.
func (c *ComputerSystem) CheckSerialNumber(expected string) bool {
	return c.SerialNumber != nil && *c.SerialNumber == expected
}

// CheckSku reports whether the system SKU equals the expected one.
func (c *ComputerSystem) CheckSku(expected string) bool {
	return c.Sku != nil && *c.Sku == expected
}

// Processor is minimal processor inventory with position normalized by the
// explorer.
type Processor struct {
	ID                 string  `json:"Id"`
	Model              *string `json:"Model,omitempty"`
	PhysicalSlotNumber *int32  `json:"PhysicalSlotNumber,omitempty"`
	ComputeTrayIndex   *int32  `json:"ComputeTrayIndex,omitempty"`
}

func (p *Processor) UnmarshalJSON(data []byte) error {
	type plain Processor
	return decodeFresh(data, "Processor", (*plain)(p), []string{"Id"})
}

// RackPosition is the rack position derived from chassis and processor
// inventory.
type RackPosition struct {
	PhysicalSlotNumber *int32
	ComputeTrayIndex   *int32
	TopologyID         *int32
	RevisionID         *int32
}

// ServiceRoot holds the Redfish ServiceRoot fields that identify a BMC.
type ServiceRoot struct {
	Vendor  *string `json:"Vendor,omitempty"`
	Product *string `json:"Product,omitempty"`
	// Keys of the `Oem` object, for example `Ami` or `Dell`.
	OemKeys []string `json:"OemKeys,omitempty"`
}

// Manager matches the Redfish definition.
type Manager struct {
	EthernetInterfaces []EthernetInterface `json:"EthernetInterfaces,omitempty"`
	ID                 string              `json:"Id"`
	IPMIPort           *uint16             `json:"IpmiPort,omitempty"`
	Model              *string             `json:"Model,omitempty"`
	FirmwareVersion    *string             `json:"FirmwareVersion,omitempty"`
}

func (m *Manager) UnmarshalJSON(data []byte) error {
	type plain Manager
	return decodeFresh(data, "Manager", (*plain)(m), []string{"Id"})
}

// EthernetInterface matches the Redfish definition. The MAC address is
// written as `MACAddress`; `MacAddress` is accepted on input.
type EthernetInterface struct {
	Description      *string
	ID               *string
	InterfaceEnabled *bool
	MACAddress       *nettype.MAC
	// Redfish `LinkStatus` as reported by the BMC (LinkUp, LinkDown, NoLink).
	LinkStatus     *string
	UefiDevicePath *UefiDevicePath
}

type ethernetInterfaceJSON struct {
	Description      *string         `json:"Description"`
	ID               *string         `json:"Id"`
	InterfaceEnabled *bool           `json:"InterfaceEnabled"`
	MACAddress       *string         `json:"MACAddress"`
	LinkStatus       *string         `json:"LinkStatus,omitempty"`
	UefiDevicePath   *UefiDevicePath `json:"UefiDevicePath"`
}

func (e EthernetInterface) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(ethernetInterfaceJSON{
		Description:      e.Description,
		ID:               e.ID,
		InterfaceEnabled: e.InterfaceEnabled,
		MACAddress:       macString(e.MACAddress),
		LinkStatus:       e.LinkStatus,
		UefiDevicePath:   e.UefiDevicePath,
	})
}

func (e *EthernetInterface) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("EthernetInterface: %w", err)
	}
	if keys == nil {
		return fmt.Errorf("EthernetInterface: invalid type: null, expected struct EthernetInterface")
	}
	// The field has `deserialize_with` and no default, so one of the two
	// spellings must be present; both is a duplicate.
	rawMac, hasName := keys["MACAddress"]
	rawAlias, hasAlias := keys["MacAddress"]
	switch {
	case hasName && hasAlias:
		return fmt.Errorf("EthernetInterface: duplicate field `MACAddress`")
	case hasAlias:
		rawMac = rawAlias
	case !hasName:
		return fmt.Errorf("EthernetInterface: missing field `MACAddress`")
	}
	delete(keys, "MACAddress")
	delete(keys, "MacAddress")
	rest, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	var in ethernetInterfaceJSON
	if err := decodeObject(rest, "EthernetInterface", &in, nil); err != nil {
		return err
	}
	var macText *string
	if err := json.Unmarshal(rawMac, &macText); err != nil {
		return fmt.Errorf("EthernetInterface: field `MACAddress`: %w", err)
	}
	out := EthernetInterface{
		Description:      in.Description,
		ID:               in.ID,
		InterfaceEnabled: in.InterfaceEnabled,
		LinkStatus:       in.LinkStatus,
		UefiDevicePath:   in.UefiDevicePath,
	}
	if macText != nil {
		mac, err := ParseInputMAC(*macText)
		if err != nil {
			return fmt.Errorf("EthernetInterface: failed to parse input mac_address(%s): %w", *macText, err)
		}
		out.MACAddress = &mac
	}
	*e = out
	return nil
}

// ChassisAssembly holds inventory fields from one member of a Redfish chassis
// Assembly.
type ChassisAssembly struct {
	MemberID     string  `json:"MemberId"`
	Name         *string `json:"Name,omitempty"`
	Model        *string `json:"Model,omitempty"`
	SerialNumber *string `json:"SerialNumber,omitempty"`
}

func (a *ChassisAssembly) UnmarshalJSON(data []byte) error {
	type plain ChassisAssembly
	return decodeFresh(data, "ChassisAssembly", (*plain)(a), []string{"MemberId"})
}

// Chassis matches the Redfish definition.
type Chassis struct {
	ID           string  `json:"Id"`
	Manufacturer *string `json:"Manufacturer"`
	Model        *string `json:"Model"`
	PartNumber   *string `json:"PartNumber"`
	// SerialNumber on the chassis resource. Older reports may contain the
	// compute-tray serial here.
	SerialNumber *string `json:"SerialNumber"`
	// Redfish `SKU` of the chassis, as reported. Absent in older reports.
	SKU *string `json:"SKU,omitempty"`
	// Assembly members collected for this chassis, in BMC order.
	Assemblies         []ChassisAssembly `json:"Assemblies,omitempty"`
	NetworkAdapters    []NetworkAdapter  `json:"NetworkAdapters,omitempty"`
	PhysicalSlotNumber *int32            `json:"PhysicalSlotNumber,omitempty"`
	ComputeTrayIndex   *int32            `json:"ComputeTrayIndex,omitempty"`
	TopologyID         *int32            `json:"TopologyId,omitempty"`
	RevisionID         *int32            `json:"RevisionId,omitempty"`
}

func (c *Chassis) UnmarshalJSON(data []byte) error {
	type plain Chassis
	return decodeFresh(data, "Chassis", (*plain)(c), []string{"Id"})
}

// InventorySerialNumber is the serial used for inventory matching and the RPC
// view: the compute-tray assembly's serial when one is present and not blank,
// otherwise the trimmed chassis serial.
func (c *Chassis) InventorySerialNumber() (string, bool) {
	for i := range c.Assemblies {
		a := &c.Assemblies[i]
		if IsComputeTrayAssembly(c.ID, a.Model) {
			if s, ok := trimmedNonEmpty(a.SerialNumber); ok {
				return s, true
			}
			break
		}
	}
	if c.SerialNumber == nil {
		return "", false
	}
	return trimSpace(*c.SerialNumber), true
}

// GpuChassisIDPrefix is the chassis ID prefix NVIDIA HMCs use for GPU module
// chassis, such as `HGX_GPU_0`.
const GpuChassisIDPrefix = "HGX_GPU_"

// GpuChassisSku is the serial number and Redfish `SKU` of one GPU chassis.
type GpuChassisSku struct {
	SerialNumber string
	// SKU is nil when the chassis reports no SKU or a blank one.
	SKU *string
}

// SkuForGpuSerial returns the SKU of the host-discovered GPU with gpuSerial,
// only when every GPU chassis carrying that serial reports the same SKU.
func SkuForGpuSerial(gpuChassis []GpuChassisSku, gpuSerial string) (string, bool) {
	gpuSerial = trimSpace(gpuSerial)
	if gpuSerial == "" {
		return "", false
	}
	var sku *string
	found := false
	for i := range gpuChassis {
		c := &gpuChassis[i]
		if trimSpace(c.SerialNumber) != gpuSerial {
			continue
		}
		if c.SKU == nil {
			return "", false
		}
		if !found {
			sku, found = c.SKU, true
		} else if *c.SKU != *sku {
			return "", false
		}
	}
	if !found {
		return "", false
	}
	return *sku, true
}

// NetworkAdapter matches the Redfish definition. PortMacAddresses are the
// MAC addresses reported by the adapter's `Port` resources.
type NetworkAdapter struct {
	ID               string
	Manufacturer     *string
	Model            *string
	PartNumber       *string
	SerialNumber     *string
	PortMacAddresses []nettype.MAC
}

type networkAdapterJSON struct {
	ID               string    `json:"Id"`
	Manufacturer     *string   `json:"Manufacturer"`
	Model            *string   `json:"Model"`
	PartNumber       *string   `json:"PartNumber"`
	SerialNumber     *string   `json:"SerialNumber"`
	PortMacAddresses []jsonMAC `json:"PortMacAddresses,omitempty"`
}

func (n NetworkAdapter) MarshalJSON() ([]byte, error) {
	out := networkAdapterJSON{
		ID:           n.ID,
		Manufacturer: n.Manufacturer,
		Model:        n.Model,
		PartNumber:   n.PartNumber,
		SerialNumber: n.SerialNumber,
	}
	for _, m := range n.PortMacAddresses {
		out.PortMacAddresses = append(out.PortMacAddresses, jsonMAC(m))
	}
	return marshalNoEscape(out)
}

func (n *NetworkAdapter) UnmarshalJSON(data []byte) error {
	var in networkAdapterJSON
	if err := decodeObject(data, "NetworkAdapter", &in, []string{"Id"}); err != nil {
		return err
	}
	out := NetworkAdapter{
		ID:           in.ID,
		Manufacturer: in.Manufacturer,
		Model:        in.Model,
		PartNumber:   in.PartNumber,
		SerialNumber: in.SerialNumber,
	}
	for _, m := range in.PortMacAddresses {
		out.PortMacAddresses = append(out.PortMacAddresses, nettype.MAC(m))
	}
	*n = out
	return nil
}

// SecureBootStatus reports whether secure boot is enabled.
type SecureBootStatus struct {
	IsEnabled bool `json:"IsEnabled"`
}

func (s *SecureBootStatus) UnmarshalJSON(data []byte) error {
	type plain SecureBootStatus
	return decodeFresh(data, "SecureBootStatus", (*plain)(s), []string{"IsEnabled"})
}

// LockdownStatus is the lockdown state of a BMC.
type LockdownStatus struct {
	Status  InternalLockdownStatus `json:"Status"`
	Message string                 `json:"Message"`
}

func (s *LockdownStatus) UnmarshalJSON(data []byte) error {
	type plain LockdownStatus
	return decodeFresh(data, "LockdownStatus", (*plain)(s), []string{"Status", "Message"})
}

// Service matches the Redfish definition.
type Service struct {
	ID          string      `json:"Id"`
	Inventories []Inventory `json:"Inventories,omitempty"`
}

func (s *Service) UnmarshalJSON(data []byte) error {
	type plain Service
	return decodeFresh(data, "Service", (*plain)(s), []string{"Id"})
}

// Inventory matches the Redfish definition. Drive is set only on entries
// that exploration created from a Redfish Storage drive.
type Inventory struct {
	ID          string         `json:"Id"`
	Description *string        `json:"Description"`
	Version     *string        `json:"Version"`
	ReleaseDate *string        `json:"ReleaseDate"`
	Drive       *DriveIdentity `json:"Drive,omitempty"`
}

func (i *Inventory) UnmarshalJSON(data []byte) error {
	type plain Inventory
	return decodeFresh(data, "Inventory", (*plain)(i), []string{"Id"})
}

// DriveIdentity is the drive behind a firmware inventory entry created from
// Redfish Storage.
type DriveIdentity struct {
	// The drive's Redfish `Model`, trimmed.
	Model string `json:"Model"`
	// The drive's Redfish `MediaType` (`SSD`, `HDD` or `SMR`).
	MediaType *string `json:"MediaType,omitempty"`
}

func (d *DriveIdentity) UnmarshalJSON(data []byte) error {
	type plain DriveIdentity
	return decodeFresh(data, "DriveIdentity", (*plain)(d), []string{"Model"})
}

// MachineSetupStatus is the result of one Redfish machine-setup check.
type MachineSetupStatus struct {
	IsDone bool               `json:"IsDone"`
	Diffs  []MachineSetupDiff `json:"Diffs"`
	// The logical boot-interface target NICo asked the backend to assess.
	EvaluatedBootInterface *MachineBootInterfaceTarget `json:"EvaluatedBootInterface,omitempty"`
}

func (s MachineSetupStatus) MarshalJSON() ([]byte, error) {
	type plain MachineSetupStatus
	out := plain(s)
	if out.Diffs == nil {
		out.Diffs = []MachineSetupDiff{}
	}
	return marshalNoEscape(out)
}

func (s *MachineSetupStatus) UnmarshalJSON(data []byte) error {
	type plain MachineSetupStatus
	return decodeFresh(data, "MachineSetupStatus", (*plain)(s), []string{"IsDone", "Diffs"})
}

// BootOrder is the boot order of a system.
type BootOrder struct {
	BootOrder []BootOption `json:"BootOrder"`
}

func (b BootOrder) MarshalJSON() ([]byte, error) {
	type plain BootOrder
	out := plain(b)
	if out.BootOrder == nil {
		out.BootOrder = []BootOption{}
	}
	return marshalNoEscape(out)
}

func (b *BootOrder) UnmarshalJSON(data []byte) error {
	type plain BootOrder
	return decodeFresh(data, "BootOrder", (*plain)(b), []string{"BootOrder"})
}

// MachineSetupDiff is one difference found by a machine-setup check.
type MachineSetupDiff struct {
	Key      string `json:"Key"`
	Expected string `json:"Expected"`
	Actual   string `json:"Actual"`
}

func (d *MachineSetupDiff) UnmarshalJSON(data []byte) error {
	type plain MachineSetupDiff
	return decodeFresh(data, "MachineSetupDiff", (*plain)(d), []string{"Key", "Expected", "Actual"})
}

// BootOption is one UEFI boot option.
type BootOption struct {
	DisplayName       string  `json:"DisplayName"`
	ID                string  `json:"Id"`
	BootOptionEnabled *bool   `json:"BootOptionEnabled"`
	UefiDevicePath    *string `json:"UefiDevicePath"`
}

func (o *BootOption) UnmarshalJSON(data []byte) error {
	type plain BootOption
	return decodeFresh(data, "BootOption", (*plain)(o), []string{"DisplayName", "Id"})
}

// MachineBootInterface is a host's boot interface, identified by both its MAC
// address and its vendor-native Redfish `EthernetInterface.Id`.
type MachineBootInterface struct {
	MacAddress  nettype.MAC
	InterfaceID string
}

type machineBootInterfaceJSON struct {
	MacAddress  jsonMAC `json:"MacAddress"`
	InterfaceID string  `json:"InterfaceId"`
}

func (m MachineBootInterface) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(machineBootInterfaceJSON{jsonMAC(m.MacAddress), m.InterfaceID})
}

func (m *MachineBootInterface) UnmarshalJSON(data []byte) error {
	var in machineBootInterfaceJSON
	if err := decodeObject(data, "MachineBootInterface", &in, []string{"MacAddress", "InterfaceId"}); err != nil {
		return err
	}
	*m = MachineBootInterface{nettype.MAC(in.MacAddress), in.InterfaceID}
	return nil
}

// MachineBootInterfaceTarget is Rust's enum of the same name: `Pair` when
// HasInterfaceID is set (MAC and Redfish interface id), otherwise `MacOnly`.
type MachineBootInterfaceTarget struct {
	MacAddress     nettype.MAC
	InterfaceID    string
	HasInterfaceID bool
}

// MachineBootInterfaceTargetFromParts is Rust's `from_parts`: a MAC plus a
// non-empty interface id is a Pair, a MAC alone is MacOnly, and no MAC yields
// nil.
func MachineBootInterfaceTargetFromParts(mac *nettype.MAC, interfaceID *string) *MachineBootInterfaceTarget {
	if mac == nil {
		return nil
	}
	if interfaceID != nil && *interfaceID != "" {
		return &MachineBootInterfaceTarget{MacAddress: *mac, InterfaceID: *interfaceID, HasInterfaceID: true}
	}
	return &MachineBootInterfaceTarget{MacAddress: *mac}
}

func (t MachineBootInterfaceTarget) MarshalJSON() ([]byte, error) {
	var w objectWriter
	if t.HasInterfaceID {
		w.field("Pair", MachineBootInterface{t.MacAddress, t.InterfaceID})
	} else {
		w.field("MacOnly", jsonMAC(t.MacAddress))
	}
	return w.bytes()
}

func (t *MachineBootInterfaceTarget) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("MachineBootInterfaceTarget: %w", err)
	}
	if len(keys) != 1 {
		return fmt.Errorf("MachineBootInterfaceTarget: expected a map with a single key")
	}
	for variant, raw := range keys {
		switch variant {
		case "Pair":
			var pair MachineBootInterface
			if err := json.Unmarshal(raw, &pair); err != nil {
				return err
			}
			*t = MachineBootInterfaceTarget{MacAddress: pair.MacAddress, InterfaceID: pair.InterfaceID, HasInterfaceID: true}
		case "MacOnly":
			var mac jsonMAC
			if isNull(raw) {
				return fmt.Errorf("MachineBootInterfaceTarget: MacOnly must not be null")
			}
			if err := json.Unmarshal(raw, &mac); err != nil {
				return err
			}
			*t = MachineBootInterfaceTarget{MacAddress: nettype.MAC(mac)}
		default:
			return fmt.Errorf("MachineBootInterfaceTarget: unknown variant `%s`, expected `Pair` or `MacOnly`", variant)
		}
	}
	return nil
}
