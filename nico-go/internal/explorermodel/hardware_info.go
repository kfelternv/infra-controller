package explorermodel

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// MissingHardwareInfoKind says what a MachineID derivation was missing.
type MissingHardwareInfoKind int

const (
	MissingTPMCertEmpty MissingHardwareInfoKind = iota
	MissingSerial
	MissingAll
)

// MissingHardwareInfoError is Rust's `MissingHardwareInfo`. Error renders the
// inner message; ModelError renders it the way the report methods' Rust
// `ModelError::HardwareInfo(HardwareInfoError::MissingHardwareInfo(_))` does.
type MissingHardwareInfoError struct{ Kind MissingHardwareInfoKind }

func (e *MissingHardwareInfoError) Error() string {
	switch e.Kind {
	case MissingTPMCertEmpty:
		return "the TPM certificate has no bytes"
	case MissingSerial:
		return "serial number missing (product, board and chassis)"
	default:
		return "TPM and DMI data are both missing"
	}
}

// ModelError is the Display of the Rust ModelError wrapping this error.
func (e *MissingHardwareInfoError) ModelError() string {
	return "hardware info error: missing hardware info: " + e.Error()
}

// Is makes errors.Is match on Kind.
func (e *MissingHardwareInfoError) Is(target error) bool {
	var t *MissingHardwareInfoError
	return errors.As(target, &t) && t.Kind == e.Kind
}

// MissingArgumentError is Rust's `ModelError::MissingArgument`.
type MissingArgumentError struct{ What string }

func (e *MissingArgumentError) Error() string { return "argument is missing in input: " + e.What }

// rawList is a `Vec<_>` field with `#[serde(default)]` whose element type is
// not ported: the elements are kept verbatim, and an empty list encodes as
// `[]` as Rust's does.
type rawList []json.RawMessage

func (l rawList) MarshalJSON() ([]byte, error) {
	if len(l) == 0 {
		return []byte("[]"), nil
	}
	return marshalNoEscape([]json.RawMessage(l))
}

// DmiData is the DMI data of a machine. Empty strings are not written.
type DmiData struct {
	BoardName     string `json:"board_name,omitempty"`
	BoardVersion  string `json:"board_version,omitempty"`
	BiosVersion   string `json:"bios_version,omitempty"`
	BiosDate      string `json:"bios_date,omitempty"`
	ProductSerial string `json:"product_serial,omitempty"`
	BoardSerial   string `json:"board_serial,omitempty"`
	ChassisSerial string `json:"chassis_serial,omitempty"`
	ProductName   string `json:"product_name,omitempty"`
	SysVendor     string `json:"sys_vendor,omitempty"`
}

// LldpSwitchData is one LLDP neighbour of a DPU.
type LldpSwitchData struct {
	Name        string
	ID          string
	Description string
	LocalPort   string
	IPAddress   []netip.Addr
	RemotePort  string
}

type lldpSwitchDataJSON struct {
	Name        string   `json:"name,omitempty"`
	ID          string   `json:"id,omitempty"`
	Description string   `json:"description,omitempty"`
	LocalPort   string   `json:"local_port,omitempty"`
	IPAddress   lossyIPs `json:"ip_address,omitempty"`
	RemotePort  string   `json:"remote_port,omitempty"`
}

func (l LldpSwitchData) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(lldpSwitchDataJSON{l.Name, l.ID, l.Description, l.LocalPort, lossyIPs(l.IPAddress), l.RemotePort})
}

func (l *LldpSwitchData) UnmarshalJSON(data []byte) error {
	var in lldpSwitchDataJSON
	if err := decodeObject(data, "LldpSwitchData", &in, nil); err != nil {
		return err
	}
	*l = LldpSwitchData{in.Name, in.ID, in.Description, in.LocalPort, []netip.Addr(in.IPAddress), in.RemotePort}
	return nil
}

// DpuData is the DPU-specific part of HardwareInfo.
type DpuData struct {
	PartNumber        string           `json:"part_number,omitempty"`
	PartDescription   string           `json:"part_description,omitempty"`
	ProductVersion    string           `json:"product_version,omitempty"`
	FactoryMacAddress string           `json:"factory_mac_address,omitempty"`
	FirmwareVersion   string           `json:"firmware_version,omitempty"`
	FirmwareDate      string           `json:"firmware_date,omitempty"`
	Switches          []LldpSwitchData `json:"switches,omitempty"`
}

func (d *DmiData) UnmarshalJSON(data []byte) error {
	type plain DmiData
	return decodeFresh(data, "DmiData", (*plain)(d), nil)
}

func (d *DpuData) UnmarshalJSON(data []byte) error {
	type plain DpuData
	return decodeFresh(data, "DpuData", (*plain)(d), nil)
}

// TpmDescription describes a machine's TPM.
type TpmDescription struct {
	Vendor          string `json:"vendor"`
	FirmwareVersion string `json:"firmware_version"`
	TpmSpec         string `json:"tpm_spec"`
}

func (t *TpmDescription) UnmarshalJSON(data []byte) error {
	type plain TpmDescription
	return decodeFresh(data, "TpmDescription", (*plain)(t), []string{"vendor", "firmware_version", "tpm_spec"})
}

// HardwareInfo is the hardware fingerprint of a machine
// (crates/api-model/src/hardware_info.rs).
//
// Only the parts the MachineID derivation and site explorer's DPU helpers use
// are typed: MachineType, DmiData, TpmEkCertificate, DpuInfo and
// TpmDescription. The interface, CPU, block device, NVMe, GPU and memory
// device lists are carried as raw JSON elements, so a value read from Rust
// round-trips unchanged and an empty one encodes as `[]`; the Rust
// memory-device condensing on read is not applied.
//
// TpmEkCertificate is `Option<TpmEkCertificate>`: nil is None, a non-nil
// empty slice is a present but empty certificate. It encodes as standard
// base64.
type HardwareInfo struct {
	NetworkInterfaces    rawList         `json:"network_interfaces"`
	InfinibandInterfaces rawList         `json:"infiniband_interfaces"`
	CPUInfo              rawList         `json:"cpu_info"`
	BlockDevices         rawList         `json:"block_devices"`
	MachineType          CpuArchitecture `json:"machine_type"`
	NvmeDevices          rawList         `json:"nvme_devices"`
	DmiData              *DmiData        `json:"dmi_data"`
	TpmEkCertificate     []byte          `json:"tpm_ek_certificate"`
	DpuInfo              *DpuData        `json:"dpu_info"`
	Gpus                 rawList         `json:"gpus"`
	MemoryDevices        rawList         `json:"memory_devices"`
	TpmDescription       *TpmDescription `json:"tpm_description"`
}

func (h *HardwareInfo) UnmarshalJSON(data []byte) error {
	type plain HardwareInfo
	return decodeFresh(data, "HardwareInfo", (*plain)(h), []string{"machine_type"})
}

// IsDpu reports whether the machine is deemed to be a DPU: an aarch64
// machine whose DMI board name contains "bluefield".
func (h *HardwareInfo) IsDpu() bool {
	if h.MachineType != CpuArchAarch64 {
		return false
	}
	return h.DmiData != nil && strings.Contains(strings.ToLower(h.DmiData.BoardName), "bluefield")
}

// FactoryMacAddress returns `dpu_info.factory_mac_address`.
func (h *HardwareInfo) FactoryMacAddress() (nettype.MAC, error) {
	if h.DpuInfo == nil {
		return nettype.MAC{}, errors.New("DPU info is missing")
	}
	m, err := nettype.ParseMAC(h.DpuInfo.FactoryMacAddress)
	if err != nil {
		return nettype.MAC{}, fmt.Errorf("mac address conversion error: %w", err)
	}
	return m, nil
}

// MachineIDFromHardwareInfoWithType is Rust's
// `machine_id::from_hardware_info_with_type`. The hash input is the TPM EK
// certificate when one is present, otherwise
// "p{product_serial}-b{board_serial}-c{chassis_serial}".
func MachineIDFromHardwareInfoWithType(info *HardwareInfo, machineType MachineType) (MachineID, error) {
	var bytes []byte
	var source MachineIDSource
	switch {
	case info.TpmEkCertificate != nil:
		if len(info.TpmEkCertificate) == 0 {
			return MachineID{}, &MissingHardwareInfoError{Kind: MissingTPMCertEmpty}
		}
		bytes, source = info.TpmEkCertificate, MachineIDSourceTpm
	case info.DmiData != nil:
		dmi := info.DmiData
		// At least one valid serial number is needed.
		if dmi.ProductSerial == "" && dmi.BoardSerial == "" && dmi.ChassisSerial == "" {
			return MachineID{}, &MissingHardwareInfoError{Kind: MissingSerial}
		}
		bytes = []byte(fmt.Sprintf("p%s-b%s-c%s", dmi.ProductSerial, dmi.BoardSerial, dmi.ChassisSerial))
		source = MachineIDSourceProductBoardChassisSerial
	default:
		return MachineID{}, &MissingHardwareInfoError{Kind: MissingAll}
	}
	return NewMachineID(source, sha256.Sum256(bytes), machineType), nil
}

// MachineIDFromHardwareInfo is Rust's `machine_id::from_hardware_info`: a
// DPU ID for a DPU fingerprint, a host ID otherwise.
func MachineIDFromHardwareInfo(info *HardwareInfo) (MachineID, error) {
	machineType := MachineTypeHost
	if info.IsDpu() {
		machineType = MachineTypeDpu
	}
	return MachineIDFromHardwareInfoWithType(info, machineType)
}

// HostIDFromDpuHardwareInfo generates the temporary (predicted) MachineID of
// a host from the hardware fingerprint of its attached DPU. Rust panics when
// the fingerprint is not a DPU's; this returns an error.
func HostIDFromDpuHardwareInfo(info *HardwareInfo) (MachineID, error) {
	if !info.IsDpu() {
		return MachineID{}, errors.New("Method can only be called on a DPU")
	}
	return MachineIDFromHardwareInfoWithType(info, MachineTypePredictedHost)
}

// BmcInfo is crates/api-model/src/bmc_info.rs `BmcInfo`.
type BmcInfo struct {
	// MachineInterfaceID is a UUID in lowercase hyphenated form.
	MachineInterfaceID *string
	IP                 *netip.Addr
	Port               *uint16
	Mac                *nettype.MAC
	Version            *string
	FirmwareVersion    *string
}

type bmcInfoJSON struct {
	MachineInterfaceID *string  `json:"machine_interface_id"`
	IP                 *jsonIP  `json:"ip"`
	Port               *uint16  `json:"port"`
	Mac                *jsonMAC `json:"mac"`
	Version            *string  `json:"version"`
	FirmwareVersion    *string  `json:"firmware_version"`
}

func (b BmcInfo) MarshalJSON() ([]byte, error) {
	out := bmcInfoJSON{MachineInterfaceID: b.MachineInterfaceID, Port: b.Port, Version: b.Version, FirmwareVersion: b.FirmwareVersion}
	if b.IP != nil {
		out.IP = Ptr(jsonIP(*b.IP))
	}
	if b.Mac != nil {
		out.Mac = Ptr(jsonMAC(*b.Mac))
	}
	return marshalNoEscape(out)
}

func (b *BmcInfo) UnmarshalJSON(data []byte) error {
	var in bmcInfoJSON
	if err := decodeObject(data, "BmcInfo", &in, nil); err != nil {
		return err
	}
	out := BmcInfo{Port: in.Port, Version: in.Version, FirmwareVersion: in.FirmwareVersion}
	if in.MachineInterfaceID != nil {
		id, ok := nettype.ParseUUID(*in.MachineInterfaceID)
		if !ok {
			return fmt.Errorf("BmcInfo: invalid machine_interface_id %q", *in.MachineInterfaceID)
		}
		out.MachineInterfaceID = &id
	}
	if in.IP != nil {
		out.IP = Ptr(netip.Addr(*in.IP))
	}
	if in.Mac != nil {
		out.Mac = Ptr(nettype.MAC(*in.Mac))
	}
	*b = out
	return nil
}

// ExploredDpu is a DPU found by site exploration. Report is not part of the
// JSON form (`#[serde(skip)]`); a decoded value gets an empty report.
type ExploredDpu struct {
	// The DPU's BMC IP.
	BmcIP netip.Addr
	// The MAC address that is visible to the host (provided by the DPU).
	HostPfMacAddress *nettype.MAC
	// The trimmed, nonblank host BMC `Chassis.id` associated with this DPU's
	// serial number.
	HostChassisID *string
	Report        *EndpointExplorationReport
}

type exploredDpuJSON struct {
	BmcIP            jsonIP  `json:"BmcIp"`
	HostPfMacAddress *string `json:"HostPfMacAddress"`
	HostChassisID    *string `json:"HostChassisId,omitempty"`
}

func (d ExploredDpu) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(exploredDpuJSON{jsonIP(d.BmcIP), macString(d.HostPfMacAddress), d.HostChassisID})
}

func (d *ExploredDpu) UnmarshalJSON(data []byte) error {
	var in exploredDpuJSON
	if err := decodeObject(data, "ExploredDpu", &in, []string{"BmcIp"}); err != nil {
		return err
	}
	out := ExploredDpu{BmcIP: netip.Addr(in.BmcIP), HostChassisID: in.HostChassisID, Report: &EndpointExplorationReport{}}
	if in.HostPfMacAddress != nil {
		mac, err := nettype.ParseMAC(*in.HostPfMacAddress)
		if err != nil {
			return fmt.Errorf("ExploredDpu: field `HostPfMacAddress`: %w", err)
		}
		out.HostPfMacAddress = &mac
	}
	*d = out
	return nil
}

// MachineIDIfValidReport returns the report's DPU MachineID when the report
// carries a machine ID, systems, chassis and service info.
func (d *ExploredDpu) MachineIDIfValidReport() (MachineID, error) {
	r := d.Report
	if r == nil || r.MachineID == nil {
		return MachineID{}, &MissingArgumentError{"Missing Machine ID"}
	}
	if len(r.Systems) == 0 {
		return MachineID{}, &MissingArgumentError{"Missing Systems Info"}
	}
	if len(r.Chassis) == 0 {
		return MachineID{}, &MissingArgumentError{"Missing Chassis Info"}
	}
	if len(r.Service) == 0 {
		return MachineID{}, &MissingArgumentError{"Missing Service Info"}
	}
	if r.MachineID.MachineType() != MachineTypeDpu {
		return MachineID{}, fmt.Errorf("expected DPU machine ID, got %s", r.MachineID)
	}
	return *r.MachineID, nil
}

// BmcFirmwareVersion is the DPU's BMC firmware version.
func (d *ExploredDpu) BmcFirmwareVersion() string { return d.Report.DpuBMCVersion() }

// BmcInfo builds the DPU's BmcInfo from its report.
func (d *ExploredDpu) BmcInfo() BmcInfo {
	info := BmcInfo{IP: Ptr(d.BmcIP), FirmwareVersion: Ptr(d.BmcFirmwareVersion())}
	if len(d.Report.Managers) > 0 && len(d.Report.Managers[0].EthernetInterfaces) > 0 {
		info.Mac = d.Report.Managers[0].EthernetInterfaces[0].MACAddress
	}
	return info
}

// HardwareInfo builds the DPU's HardwareInfo from its report, as machine
// creation stores it.
func (d *ExploredDpu) HardwareInfo() (*HardwareInfo, error) {
	r := d.Report
	serial, ok := r.DpuPairingSerialNumber()
	if !ok {
		return nil, &MissingArgumentError{"Missing DPU serial number"}
	}
	var vendor, model *string
	if len(r.Systems) > 0 {
		vendor, model = r.Systems[0].Manufacturer, r.Systems[0].Model
	}
	dmi := r.CreateTemporaryDmiData(serial, vendor, model)

	if d.HostPfMacAddress == nil {
		return nil, &MissingArgumentError{"Missing base mac"}
	}
	dpu := DpuData{FactoryMacAddress: d.HostPfMacAddress.String()}
	for i := range r.Chassis {
		if IsDpuProductChassisID(r.Chassis[i].ID) {
			if p, ok := chassisPartNumber(&r.Chassis[i]); ok {
				dpu.PartNumber = p
				break
			}
		}
	}
	for i := range r.Chassis {
		if IsDpuProductChassisID(r.Chassis[i].ID) {
			if m, ok := chassisModel(&r.Chassis[i]); ok {
				dpu.PartDescription = m
				break
			}
		}
	}
	if nic, ok := r.InventoryMap()["DPU_NIC"]; ok {
		if nic.Version != nil {
			dpu.FirmwareVersion = *nic.Version
		}
		if nic.ReleaseDate != nil {
			dpu.FirmwareDate = *nic.ReleaseDate
		}
	}
	return &HardwareInfo{DmiData: &dmi, DpuInfo: &dpu, MachineType: CpuArchAarch64}, nil
}

// ExploredManagedHost is a combination of DPU and host that was discovered
// via site exploration.
type ExploredManagedHost struct {
	// The host's BMC IP.
	HostBmcIP netip.Addr
	// Attached DPUs.
	Dpus []ExploredDpu
}

type exploredManagedHostJSON struct {
	HostBmcIP jsonIP        `json:"HostBmcIp"`
	Dpus      []ExploredDpu `json:"Dpus"`
}

func (h ExploredManagedHost) MarshalJSON() ([]byte, error) {
	out := exploredManagedHostJSON{jsonIP(h.HostBmcIP), h.Dpus}
	if out.Dpus == nil {
		out.Dpus = []ExploredDpu{}
	}
	return marshalNoEscape(out)
}

func (h *ExploredManagedHost) UnmarshalJSON(data []byte) error {
	var in exploredManagedHostJSON
	if err := decodeObject(data, "ExploredManagedHost", &in, []string{"HostBmcIp", "Dpus"}); err != nil {
		return err
	}
	*h = ExploredManagedHost{netip.Addr(in.HostBmcIP), in.Dpus}
	return nil
}

// BmcInfo builds the host's BmcInfo.
func (h *ExploredManagedHost) BmcInfo() BmcInfo { return BmcInfo{IP: Ptr(h.HostBmcIP)} }
