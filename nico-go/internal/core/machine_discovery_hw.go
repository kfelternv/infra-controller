package core

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// The conversion of the DiscoveryInfo scout and the DPU agent send into
// Core's HardwareInfo model: `TryFrom<rpc::machine_discovery::DiscoveryInfo>
// for HardwareInfo` (crates/rpc/src/model/hardware_info.rs:500). The typed
// part lives in explorermodel.HardwareInfo; the device lists are encoded here
// in the serde shape of crates/api-model/src/hardware_info.rs, which is what
// Core stores in machine_topologies.

// discHardware is the converted HardwareInfo with the parts of the device
// lists DiscoverMachine itself reads.
type discHardware struct {
	Info *explorermodel.HardwareInfo
	// GpuPlatformInfos is every `gpus[].platform_info` that is present.
	GpuPlatformInfos []*pb.GpuPlatformInfo
	// mnnvlCapable is HardwareInfo::is_mnnvl_capable.
	mnnvlCapable bool
}

const (
	// carbide_network::MELLANOX_SF_VF_MAC_ADDRESS_IN / _OUT
	discMellanoxSfVfMacIn  = "ch:64"
	discMellanoxSfVfMacOut = "00:00:00:00:00:64"
	// carbide_utils::MAX_MEMORY_DEVICE_COUNT
	discMaxMemoryDeviceCount = 8192
)

// discConversionError is RpcDataConversionError, which CarbideError maps to
// invalid_argument with its Display text.
func discConversionError(format string, a ...any) error {
	return invalidArg(format, a...)
}

type discPciPropertiesJSON struct {
	Vendor      string  `json:"vendor"`
	Device      string  `json:"device"`
	Path        string  `json:"path"`
	NumaNode    int32   `json:"numa_node"`
	Description *string `json:"description"`
	Slot        *string `json:"slot"`
	DeviceID    *string `json:"device_id,omitempty"`
}

func discPciProperties(p *pb.PciDeviceProperties) *discPciPropertiesJSON {
	if p == nil {
		return nil
	}
	return &discPciPropertiesJSON{
		Vendor: p.GetVendor(), Device: p.GetDevice(), Path: p.GetPath(), NumaNode: p.GetNumaNode(),
		Description: p.Description, Slot: p.Slot, DeviceID: p.DeviceId,
	}
}

type discNetworkInterfaceJSON struct {
	MacAddress    string                 `json:"mac_address"`
	PciProperties *discPciPropertiesJSON `json:"pci_properties,omitempty"`
}

type discInfinibandInterfaceJSON struct {
	Guid          string                 `json:"guid"`
	PciProperties *discPciPropertiesJSON `json:"pci_properties,omitempty"`
}

type discCpuInfoJSON struct {
	Model   string `json:"model"`
	Vendor  string `json:"vendor"`
	Sockets uint32 `json:"sockets"`
	Cores   uint32 `json:"cores"`
	Threads uint32 `json:"threads"`
}

type discBlockDeviceJSON struct {
	Model      string `json:"model"`
	Revision   string `json:"revision"`
	Serial     string `json:"serial"`
	DeviceType string `json:"device_type"`
}

type discNvmeDeviceJSON struct {
	Model       string  `json:"model"`
	FirmwareRev string  `json:"firmware_rev"`
	Serial      string  `json:"serial"`
	SizeMb      *uint32 `json:"size_mb"`
	PciPath     *string `json:"pci_path"`
}

type discGpuPlatformInfoJSON struct {
	ChassisSerial string `json:"chassis_serial"`
	SlotNumber    uint32 `json:"slot_number"`
	TrayIndex     uint32 `json:"tray_index"`
	HostID        uint32 `json:"host_id"`
	ModuleID      uint32 `json:"module_id"`
	FabricGuid    string `json:"fabric_guid"`
}

type discGpuJSON struct {
	Name           string                   `json:"name"`
	Serial         string                   `json:"serial"`
	DriverVersion  string                   `json:"driver_version"`
	VbiosVersion   string                   `json:"vbios_version"`
	InforomVersion string                   `json:"inforom_version"`
	TotalMemory    string                   `json:"total_memory"`
	Frequency      string                   `json:"frequency"`
	PciBusID       string                   `json:"pci_bus_id"`
	PciDeviceID    string                   `json:"pci_device_id,omitempty"`
	PlatformInfo   *discGpuPlatformInfoJSON `json:"platform_info,omitempty"`
}

// discMemoryDeviceGroup is model::hardware_info::MemoryDeviceGroup.
type discMemoryDeviceGroup struct {
	SizeMb  *uint32 `json:"size_mb"`
	MemType *string `json:"mem_type"`
	Count   uint32  `json:"count"`
}

func discSameOpt[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// discCondenseGroups is model::hardware_info::condense_groups
// (carbide_utils::memory_device_group::condense_memory_device_groups): drop
// zero-count groups, merge consecutive groups of the same (size_mb,
// mem_type), fail when the total exceeds MAX_MEMORY_DEVICE_COUNT. The error
// is HardwareInfoError::MemoryDeviceCountExceeded's Display.
func discCondenseGroups(groups []discMemoryDeviceGroup) ([]discMemoryDeviceGroup, error) {
	var (
		merged []discMemoryDeviceGroup
		total  uint64
	)
	for _, group := range groups {
		if group.Count == 0 {
			continue
		}
		total += uint64(group.Count)
		if total > discMaxMemoryDeviceCount {
			return nil, fmt.Errorf("total memory device count %d exceeds maximum of %d", total, discMaxMemoryDeviceCount)
		}
		if n := len(merged); n > 0 && discSameOpt(merged[n-1].SizeMb, group.SizeMb) && discSameOpt(merged[n-1].MemType, group.MemType) {
			// add_count saturates.
			sum := uint64(merged[n-1].Count) + uint64(group.Count)
			if sum > 0xFFFFFFFF {
				sum = 0xFFFFFFFF
			}
			merged[n-1].Count = uint32(sum)
			continue
		}
		merged = append(merged, group)
	}
	return merged, nil
}

func discRawList[T any](items []T) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(items))
	for i := range items {
		b, err := json.Marshal(items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// MNNVL_KNOWN_GPU_NAMES
var discMnnvlKnownGpuNames = []string{"GB200", "GB300", "VR NVL"}

func discGpuNameIndicatesMnnvl(name string) bool {
	for _, marker := range discMnnvlKnownGpuNames {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// discHardwareFromProto is HardwareInfo::try_from(DiscoveryInfo). Fields are
// converted in the order Rust evaluates them, so the first invalid one is the
// one reported.
func discHardwareFromProto(info *pb.DiscoveryInfo) (*discHardware, error) {
	// memory_groups_are_authoritative (crates/rpc/src/protos/mod.rs:144)
	groupsAuthoritative := false
	for _, group := range info.GetMemoryDeviceGroups() {
		if group.GetCount() > 0 {
			groupsAuthoritative = true
			break
		}
	}

	hw := &explorermodel.HardwareInfo{}
	out := &discHardware{Info: hw}

	if info.TpmEkCertificate != nil {
		// BASE64_STANDARD.decode: canonical padding, no whitespace.
		text := *info.TpmEkCertificate
		decoded, err := base64.StdEncoding.Strict().DecodeString(text)
		if err != nil || strings.ContainsAny(text, "\r\n") {
			return nil, discConversionError("field tpm_ek_certificate is not valid base64")
		}
		if decoded == nil {
			decoded = []byte{}
		}
		hw.TpmEkCertificate = decoded
	}

	if info.MachineArch != nil {
		// rpc::utils::cpu_architecture_from_rpc
		switch *info.MachineArch {
		case pb.CpuArchitecture_AARCH64:
			hw.MachineType = explorermodel.CpuArchAarch64
		case pb.CpuArchitecture_X86_64:
			hw.MachineType = explorermodel.CpuArchX86_64
		default:
			hw.MachineType = explorermodel.CpuArchUnknown
		}
	} else {
		// `CpuArchitecture::from_str` on the legacy machine_type string.
		switch info.GetMachineType() {
		case "aarch64":
			hw.MachineType = explorermodel.CpuArchAarch64
		case "x86_64":
			hw.MachineType = explorermodel.CpuArchX86_64
		default:
			hw.MachineType = explorermodel.CpuArchUnknown
		}
	}

	cpus := make([]discCpuInfoJSON, 0, len(info.GetCpuInfo()))
	for _, c := range info.GetCpuInfo() {
		cpus = append(cpus, discCpuInfoJSON{Model: c.GetModel(), Vendor: c.GetVendor(), Sockets: c.GetSockets(), Cores: c.GetCores(), Threads: c.GetThreads()})
	}

	networkInterfaces := make([]discNetworkInterfaceJSON, 0, len(info.GetNetworkInterfaces()))
	for _, iface := range info.GetNetworkInterfaces() {
		macString := iface.GetMacAddress()
		if macString == discMellanoxSfVfMacIn {
			macString = discMellanoxSfVfMacOut
		}
		m, err := parseMAC(macString)
		if err != nil {
			return nil, discConversionError("MAC address %s is not valid", macString)
		}
		networkInterfaces = append(networkInterfaces, discNetworkInterfaceJSON{MacAddress: m.String(), PciProperties: discPciProperties(iface.GetPciProperties())})
	}

	infinibandInterfaces := make([]discInfinibandInterfaceJSON, 0, len(info.GetInfinibandInterfaces()))
	for _, ib := range info.GetInfinibandInterfaces() {
		infinibandInterfaces = append(infinibandInterfaces, discInfinibandInterfaceJSON{Guid: ib.GetGuid(), PciProperties: discPciProperties(ib.GetPciProperties())})
	}

	blockDevices := make([]discBlockDeviceJSON, 0, len(info.GetBlockDevices()))
	for _, d := range info.GetBlockDevices() {
		blockDevices = append(blockDevices, discBlockDeviceJSON{Model: d.GetModel(), Revision: d.GetRevision(), Serial: d.GetSerial(), DeviceType: d.GetDeviceType()})
	}

	nvmeDevices := make([]discNvmeDeviceJSON, 0, len(info.GetNvmeDevices()))
	for _, d := range info.GetNvmeDevices() {
		nvmeDevices = append(nvmeDevices, discNvmeDeviceJSON{Model: d.GetModel(), FirmwareRev: d.GetFirmwareRev(), Serial: d.GetSerial(), SizeMb: d.SizeMb, PciPath: d.PciPath})
	}

	if d := info.GetDmiData(); d != nil {
		hw.DmiData = &explorermodel.DmiData{
			BoardName: d.GetBoardName(), BoardVersion: d.GetBoardVersion(), BiosVersion: d.GetBiosVersion(),
			BiosDate: d.GetBiosDate(), ProductSerial: d.GetProductSerial(), BoardSerial: d.GetBoardSerial(),
			ChassisSerial: d.GetChassisSerial(), ProductName: d.GetProductName(), SysVendor: d.GetSysVendor(),
		}
	}

	if d := info.GetDpuInfo(); d != nil {
		dpu := &explorermodel.DpuData{
			PartNumber: d.GetPartNumber(), PartDescription: d.GetPartDescription(), ProductVersion: d.GetProductVersion(),
			FactoryMacAddress: d.GetFactoryMacAddress(), FirmwareVersion: d.GetFirmwareVersion(), FirmwareDate: d.GetFirmwareDate(),
		}
		for _, sw := range d.GetSwitches() {
			// The legacy combined `id` / `remote_port` proto fields.
			entry := explorermodel.LldpSwitchData{
				Name: sw.GetName(), ID: sw.GetId(), Description: sw.GetDescription(),
				LocalPort: sw.GetLocalPort(), RemotePort: sw.GetRemotePort(),
				IPAddress: []netip.Addr{},
			}
			for _, ipText := range sw.GetIpAddress() {
				ip, ok := parseIP(ipText)
				if !ok {
					return nil, discConversionError("IP address %s is not valid", ipText)
				}
				entry.IPAddress = append(entry.IPAddress, ip)
			}
			dpu.Switches = append(dpu.Switches, entry)
		}
		hw.DpuInfo = dpu
	}

	gpus := make([]discGpuJSON, 0, len(info.GetGpus()))
	var dmiProductName *string
	if hw.DmiData != nil {
		dmiProductName = &hw.DmiData.ProductName
	}
	for _, g := range info.GetGpus() {
		gpu := discGpuJSON{
			Name: g.GetName(), Serial: g.GetSerial(), DriverVersion: g.GetDriverVersion(), VbiosVersion: g.GetVbiosVersion(),
			InforomVersion: g.GetInforomVersion(), TotalMemory: g.GetTotalMemory(), Frequency: g.GetFrequency(),
			PciBusID: g.GetPciBusId(), PciDeviceID: g.GetPciDeviceId(),
		}
		if p := g.GetPlatformInfo(); p != nil {
			gpu.PlatformInfo = &discGpuPlatformInfoJSON{
				ChassisSerial: p.GetChassisSerial(), SlotNumber: p.GetSlotNumber(), TrayIndex: p.GetTrayIndex(),
				HostID: p.GetHostId(), ModuleID: p.GetModuleId(), FabricGuid: p.GetFabricGuid(),
			}
			out.GpuPlatformInfos = append(out.GpuPlatformInfos, p)
			// is_mnnvl_capable_gpu (hardware_info.rs:516)
			if discGpuNameIndicatesMnnvl(gpu.Name) || (dmiProductName != nil && discGpuNameIndicatesMnnvl(*dmiProductName)) {
				out.mnnvlCapable = true
			}
		}
		gpus = append(gpus, gpu)
	}

	var memoryGroups []discMemoryDeviceGroup
	if groupsAuthoritative {
		groups := make([]discMemoryDeviceGroup, 0, len(info.GetMemoryDeviceGroups()))
		for _, g := range info.GetMemoryDeviceGroups() {
			if g.GetCount() > discMaxMemoryDeviceCount {
				return nil, discConversionError("invalid value %s for memory_device_groups[].count", strconv.FormatUint(uint64(g.GetCount()), 10))
			}
			groups = append(groups, discMemoryDeviceGroup{SizeMb: g.SizeMb, MemType: g.MemType, Count: g.GetCount()})
		}
		condensed, err := discCondenseGroups(groups)
		if err != nil {
			return nil, discConversionError("invalid value %s for memory_device_groups", err)
		}
		memoryGroups = condensed
	} else {
		// condense_memory_devices over the deprecated flat list.
		groups := make([]discMemoryDeviceGroup, 0, len(info.GetMemoryDevices()))
		for _, d := range info.GetMemoryDevices() {
			groups = append(groups, discMemoryDeviceGroup{SizeMb: d.SizeMb, MemType: d.MemType, Count: 1})
		}
		condensed, err := discCondenseGroups(groups)
		if err != nil {
			return nil, discConversionError("invalid value %s for memory_devices", err)
		}
		memoryGroups = condensed
	}

	if t := info.GetTpmDescription(); t != nil {
		hw.TpmDescription = &explorermodel.TpmDescription{
			Vendor:          strings.Trim(t.GetVendor(), "\x00"),
			FirmwareVersion: strings.Trim(t.GetFirmwareVersion(), "\x00"),
			TpmSpec:         strings.Trim(t.GetTpmSpec(), "\x00"),
		}
	}

	var err error
	if hw.NetworkInterfaces, err = discRawList(networkInterfaces); err != nil {
		return nil, internalf("%v", err)
	}
	if hw.InfinibandInterfaces, err = discRawList(infinibandInterfaces); err != nil {
		return nil, internalf("%v", err)
	}
	if hw.CPUInfo, err = discRawList(cpus); err != nil {
		return nil, internalf("%v", err)
	}
	if hw.BlockDevices, err = discRawList(blockDevices); err != nil {
		return nil, internalf("%v", err)
	}
	if hw.NvmeDevices, err = discRawList(nvmeDevices); err != nil {
		return nil, internalf("%v", err)
	}
	if hw.Gpus, err = discRawList(gpus); err != nil {
		return nil, internalf("%v", err)
	}
	if hw.MemoryDevices, err = discRawList(memoryGroups); err != nil {
		return nil, internalf("%v", err)
	}
	return out, nil
}

// --- NVLink info (machine_discovery.rs:1097) ---------------------------------------

type discNvLinkGpuJSON struct {
	TrayIndex int32  `json:"tray_index"`
	SlotID    int32  `json:"slot_id"`
	DeviceID  int32  `json:"device_id"`
	Guid      uint64 `json:"guid"`
}

type discNvLinkInfoJSON struct {
	DomainUUID    string              `json:"domain_uuid"`
	ChassisSerial string              `json:"chassis_serial"`
	Gpus          []discNvLinkGpuJSON `json:"gpus"`
}

// discRustTrim is str::trim: Unicode White_Space at both ends.
func discRustTrim(s string) string { return strings.TrimSpace(s) }

// discNvlinkInfoFromGpuPlatformInfos is nvlink_info_from_gpu_platform_infos:
// the serde JSON of MachineNvLinkInfo, or "" when the first GPU reports no
// chassis serial.
func discNvlinkInfoFromGpuPlatformInfos(platformInfos []*pb.GpuPlatformInfo) (string, error) {
	if len(platformInfos) == 0 || discRustTrim(platformInfos[0].GetChassisSerial()) == "" {
		return "", nil
	}
	info := discNvLinkInfoJSON{
		// NvLinkDomainId::nil()
		DomainUUID:    "00000000-0000-0000-0000-000000000000",
		ChassisSerial: platformInfos[0].GetChassisSerial(),
		Gpus:          make([]discNvLinkGpuJSON, 0, len(platformInfos)),
	}
	for _, p := range platformInfos {
		s := discRustTrim(p.GetFabricGuid())
		var guid uint64
		if hex, ok := strings.CutPrefix(s, "0x"); ok {
			guid = discParseU64(hex, 16)
		} else if hex, ok := strings.CutPrefix(s, "0X"); ok {
			guid = discParseU64(hex, 16)
		} else {
			guid = discParseU64(s, 10)
		}
		info.Gpus = append(info.Gpus, discNvLinkGpuJSON{
			TrayIndex: int32(p.GetTrayIndex()), SlotID: int32(p.GetSlotNumber()), DeviceID: int32(p.GetModuleId()), Guid: guid,
		})
	}
	b, err := json.Marshal(info)
	return string(b), err
}

// discParseU64 is u64::from_str_radix(..).unwrap_or(0): an optional leading
// '+', then digits only.
func discParseU64(s string, radix int) uint64 {
	s = strings.TrimPrefix(s, "+")
	if s == "" || strings.ContainsAny(s, "+-_") {
		return 0
	}
	v, err := strconv.ParseUint(s, radix, 64)
	if err != nil {
		return 0
	}
	return v
}
