package siteexplorer

import (
	"encoding/json"
	"net/netip"
	"sort"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// The expected-inventory and machine-interface read models below are the
// parts of Core's `ExpectedMachine`, `ExpectedSwitch`, `ExpectedPowerShelf`
// and `MachineInterfaceSnapshot` the site explorer reads. internal/core holds
// the same rows in unexported types (emData, expIface, ifaceSnap); these are
// read-only copies so this package does not need core's internals.

// InterfaceType values of `machine_interfaces.interface_type`.
const (
	InterfaceTypeBmc  = "Bmc"
	InterfaceTypeData = "Data"
)

// Network segment types, as stored in `network_segments.network_segment_type`.
const (
	segmentTypeUnderlay   = "underlay"
	segmentTypeHostInband = "host_inband"
)

// MachineInterface is Core's `MachineInterfaceSnapshot`.
type MachineInterface struct {
	ID                   string
	AttachedDpuMachineID *string
	MachineID            *string
	SegmentID            string
	DomainID             *string
	Hostname             string
	InterfaceType        string
	MacAddress           nettype.MAC
	BootInterfaceID      *string
	PrimaryInterface     bool
	Created              time.Time
	LastDhcp             *time.Time
	PowerShelfID         *string
	SwitchID             *string
	AssociationType      *string
	Addresses            []netip.Addr
	Vendors              []string
	NetworkSegmentType   *string
}

// ExpectedInterfaceRole is `ExpectedInterfaceRole`. Zero value: Host.
type ExpectedInterfaceRole int

const (
	RoleHost ExpectedInterfaceRole = iota
	RoleDpuOs
	RoleDpuBmc
	RoleHostBmc
	RoleDpuLoopback
)

var expectedInterfaceRoleNames = []string{"host", "dpu_os", "dpu_bmc", "host_bmc", "dpu_loopback"}

// String is the serde name.
func (r ExpectedInterfaceRole) String() string { return expectedInterfaceRoleNames[r] }

// IPAllocation is `Option<ExpectedInterfaceIpAllocation>`: AllocUnset is None.
type IPAllocation int

const (
	AllocUnset IPAllocation = iota
	AllocDynamic
	AllocFixed
	AllocRetained
)

var ipAllocationNames = []string{"", "dynamic", "fixed", "retained"}

// BmcIPAllocation is `BmcIpAllocationType`. Its Dynamic, Fixed and Retained
// values equal the IPAllocation of the same name.
type BmcIPAllocation int

const (
	BmcAllocAuto BmcIPAllocation = iota
	BmcAllocDynamic
	BmcAllocFixed
	BmcAllocRetained
)

var bmcIPAllocationNames = []string{"auto", "dynamic", "fixed", "retained"}

// ExpectedInterface is `ExpectedInterface`: one declared NIC of an expected
// machine.
type ExpectedInterface struct {
	MacAddress         *nettype.MAC
	PhysicalIfname     *string
	LogicalIfname      *string
	Role               ExpectedInterfaceRole
	IPAllocation       IPAllocation
	NetworkSegmentType *string
	NicType            *string
	FixedIP            *netip.Addr
	FixedMask          *string
	FixedGateway       *netip.Addr
	Primary            *bool
}

// ResolvedIPAllocation is `resolved_ip_allocation`.
func (i *ExpectedInterface) ResolvedIPAllocation() IPAllocation {
	switch {
	case i.IPAllocation != AllocUnset:
		return i.IPAllocation
	case i.FixedIP != nil:
		return AllocFixed
	case i.Role == RoleHostBmc:
		return AllocRetained
	}
	return AllocDynamic
}

func addrPtrEqual(a, b *netip.Addr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func macPtrEqual(a, b *nettype.MAC) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Equal is the derived `PartialEq` of `ExpectedInterface`.
func (i *ExpectedInterface) Equal(o *ExpectedInterface) bool {
	return macPtrEqual(i.MacAddress, o.MacAddress) &&
		strPtrEqual(i.PhysicalIfname, o.PhysicalIfname) &&
		strPtrEqual(i.LogicalIfname, o.LogicalIfname) &&
		i.Role == o.Role && i.IPAllocation == o.IPAllocation &&
		strPtrEqual(i.NetworkSegmentType, o.NetworkSegmentType) &&
		strPtrEqual(i.NicType, o.NicType) &&
		addrPtrEqual(i.FixedIP, o.FixedIP) &&
		strPtrEqual(i.FixedMask, o.FixedMask) &&
		addrPtrEqual(i.FixedGateway, o.FixedGateway) &&
		boolPtrEqual(i.Primary, o.Primary)
}

// ExpectedMachine is `ExpectedMachine` with its `ExpectedMachineData`
// flattened in.
type ExpectedMachine struct {
	ID                              *string
	BmcMacAddress                   nettype.MAC
	BmcUsername                     string
	BmcPassword                     string
	SerialNumber                    string
	FallbackDpuSerialNumbers        []string
	MetadataName                    string
	MetadataDescription             string
	MetadataLabels                  map[string]string
	SkuID                           *string
	Interfaces                      []ExpectedInterface
	RackID                          *string
	DefaultPauseIngestionAndPoweron *bool
	DpfEnabled                      *bool
	BmcIPAddress                    *netip.Addr
	BmcRetainCredentials            *bool
	// DpuMode is the stored `dpu_mode`: dpu_mode, nic_mode or no_dpu.
	DpuMode              string
	BmcIPAllocation      BmcIPAllocation
	HostLifecycleProfile json.RawMessage
	ServerName           *string
}

// compatibilityHostBmc is `compatibility_host_bmc`: the Host BMC declaration
// the compatibility columns represent.
func (m *ExpectedMachine) compatibilityHostBmc() ExpectedInterface {
	// `BmcIpAllocationType::resolved(has_ip)`.
	resolved := IPAllocation(m.BmcIPAllocation)
	if m.BmcIPAllocation == BmcAllocAuto {
		if m.BmcIPAddress != nil {
			resolved = AllocFixed
		} else {
			resolved = AllocRetained
		}
	}
	mac := m.BmcMacAddress
	hostBmc := ExpectedInterface{MacAddress: &mac, Role: RoleHostBmc}
	if resolved == AllocFixed {
		hostBmc.FixedIP = m.BmcIPAddress
	}
	switch m.BmcIPAllocation {
	case BmcAllocDynamic:
		hostBmc.IPAllocation = AllocDynamic
	case BmcAllocRetained:
		hostBmc.IPAllocation = AllocRetained
	case BmcAllocFixed:
		if hostBmc.FixedIP == nil {
			hostBmc.IPAllocation = AllocFixed
		}
	}
	return hostBmc
}

// EffectiveHostBmc is `effective_host_bmc`: the nested Host BMC declaration,
// overridden by the compatibility columns when the two disagree.
func (m *ExpectedMachine) EffectiveHostBmc() ExpectedInterface {
	compatibility := m.compatibilityHostBmc()
	hostBmc := compatibility
	for i := range m.Interfaces {
		if m.Interfaces[i].Role == RoleHostBmc {
			hostBmc = m.Interfaces[i]
			break
		}
	}
	var allocationAgrees bool
	if hostBmc.IPAllocation != AllocUnset {
		allocationAgrees = m.BmcIPAllocation == BmcIPAllocation(hostBmc.IPAllocation)
	} else {
		allocationAgrees = compatibility.IPAllocation == AllocUnset
	}
	agrees := hostBmc.MacAddress != nil && *hostBmc.MacAddress == m.BmcMacAddress &&
		allocationAgrees &&
		hostBmc.ResolvedIPAllocation() == compatibility.ResolvedIPAllocation() &&
		addrPtrEqual(hostBmc.FixedIP, compatibility.FixedIP)
	if !agrees {
		hostBmc.IPAllocation = compatibility.IPAllocation
		hostBmc.FixedIP = compatibility.FixedIP
	}
	mac := m.BmcMacAddress
	hostBmc.MacAddress, hostBmc.Role, hostBmc.Primary = &mac, RoleHostBmc, nil
	return hostBmc
}

// ExpectedNvosInterface is one NVOS ethernet port of an expected switch.
type ExpectedNvosInterface struct {
	MacAddress nettype.MAC
	IsPrimary  bool
}

// ExpectedSwitch is `ExpectedSwitch`.
type ExpectedSwitch struct {
	ExpectedSwitchID     *string
	BmcMacAddress        nettype.MAC
	NvosInterfaces       []ExpectedNvosInterface
	BmcUsername          string
	SerialNumber         string
	BmcPassword          string
	NvosUsername         *string
	NvosPassword         *string
	BmcIPAddress         *netip.Addr
	NvosIPAddress        *netip.Addr
	MetadataName         string
	MetadataDescription  string
	MetadataLabels       map[string]string
	RackID               *string
	BmcRetainCredentials *bool
}

// NvosMacAddresses is `nvos_mac_addresses`: the primary port first, then by
// MAC.
func (s *ExpectedSwitch) NvosMacAddresses() []nettype.MAC {
	interfaces := append([]ExpectedNvosInterface(nil), s.NvosInterfaces...)
	sort.SliceStable(interfaces, func(a, b int) bool {
		if interfaces[a].IsPrimary != interfaces[b].IsPrimary {
			return interfaces[a].IsPrimary
		}
		return macLess(interfaces[a].MacAddress, interfaces[b].MacAddress)
	})
	out := make([]nettype.MAC, len(interfaces))
	for i := range interfaces {
		out[i] = interfaces[i].MacAddress
	}
	return out
}

func macLess(a, b nettype.MAC) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// ExpectedPowerShelf is `ExpectedPowerShelf`.
type ExpectedPowerShelf struct {
	ExpectedPowerShelfID *string
	BmcMacAddress        nettype.MAC
	BmcUsername          string
	BmcPassword          string
	SerialNumber         string
	BmcIPAddress         *netip.Addr
	MetadataName         string
	MetadataDescription  string
	MetadataLabels       map[string]string
	RackID               *string
	BmcRetainCredentials *bool
}

// ExpectedEntity is Rust's `ExpectedEntity` enum: exactly one field is set.
type ExpectedEntity struct {
	Machine    *ExpectedMachine
	PowerShelf *ExpectedPowerShelf
	Switch     *ExpectedSwitch
}

func optBool(b *bool) bool { return b != nil && *b }

// BmcCredentials is `ExpectedEntity::bmc_credentials_data` in the form the
// BMC explorer takes.
func (e *ExpectedEntity) BmcCredentials() *bmcexplorer.ExpectedEntity {
	switch {
	case e == nil:
		return nil
	case e.Machine != nil:
		return &bmcexplorer.ExpectedEntity{Kind: bmcexplorer.ExpectedMachine,
			BMCUsername: e.Machine.BmcUsername, BMCPassword: e.Machine.BmcPassword,
			RetainCredentials: optBool(e.Machine.BmcRetainCredentials)}
	case e.PowerShelf != nil:
		return &bmcexplorer.ExpectedEntity{Kind: bmcexplorer.ExpectedPowerShelf,
			BMCUsername: e.PowerShelf.BmcUsername, BMCPassword: e.PowerShelf.BmcPassword,
			RetainCredentials: optBool(e.PowerShelf.BmcRetainCredentials)}
	case e.Switch != nil:
		return &bmcexplorer.ExpectedEntity{Kind: bmcexplorer.ExpectedSwitch,
			BMCUsername: e.Switch.BmcUsername, BMCPassword: e.Switch.BmcPassword,
			RetainCredentials: optBool(e.Switch.BmcRetainCredentials)}
	}
	return nil
}
