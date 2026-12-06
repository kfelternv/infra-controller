package bmcexplorer

import (
	"strconv"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// This file ports crates/bmc-explorer/src/hw.

// hwType is hw::HwType. hwNone stands for Rust's Option::None.
type hwType int

const (
	hwNone hwType = iota
	hwAmi
	hwBluefield
	hwDell
	hwGb200
	hwDgxGb300
	hwHpe
	hwLenovo
	hwLenovoAmi
	hwGigaComputingAmi
	hwLenovoGb300
	hwSupermicroGb300
	hwSupermicro
	hwViking
	hwLiteonPowerShelf
	hwDeltaPowerShelf
	hwNvSwitch
	hwSushy
	hwVeraRubin
)

// bmcVendor is HwType::bmc_vendor.
func (h hwType) bmcVendor() *explorermodel.BMCVendor {
	var v explorermodel.BMCVendor
	switch h {
	case hwBluefield, hwGb200, hwDgxGb300, hwNvSwitch, hwViking, hwVeraRubin:
		v = explorermodel.BMCVendorNvidia
	case hwDell:
		v = explorermodel.BMCVendorDell
	case hwHpe:
		v = explorermodel.BMCVendorHpe
	case hwLenovo:
		v = explorermodel.BMCVendorLenovo
	case hwLenovoAmi, hwLenovoGb300:
		v = explorermodel.BMCVendorLenovoAMI
	case hwGigaComputingAmi:
		v = explorermodel.BMCVendorGigaComputing
	case hwSupermicroGb300, hwSupermicro:
		v = explorermodel.BMCVendorSupermicro
	case hwLiteonPowerShelf:
		v = explorermodel.BMCVendorLiteon
	case hwDeltaPowerShelf:
		v = explorermodel.BMCVendorDelta
	case hwSushy:
		v = explorermodel.BMCVendorSushy
	default:
		// Ami and "not detected" report no vendor.
		return nil
	}
	return &v
}

type biosAttrKind int

const (
	attrStr biosAttrKind = iota
	attrAnyStr
	attrBool
	attrInt
)

// biosAttr is hw::BiosAttr: a BIOS attribute and the value Core expects.
type biosAttr struct {
	key  string
	kind biosAttrKind
	str  string
	any  []string
	b    bool
	i    int64
}

func attrS(key, value string) biosAttr         { return biosAttr{key: key, kind: attrStr, str: value} }
func attrAny(key string, v ...string) biosAttr { return biosAttr{key: key, kind: attrAnyStr, any: v} }
func attrB(key string, value bool) biosAttr    { return biosAttr{key: key, kind: attrBool, b: value} }
func attrI(key string, value int64) biosAttr   { return biosAttr{key: key, kind: attrInt, i: value} }

// display is BiosAttrValue's Display.
func (a biosAttr) display() string {
	switch a.kind {
	case attrStr:
		return a.str
	case attrBool:
		return strconv.FormatBool(a.b)
	case attrInt:
		return strconv.FormatInt(a.i, 10)
	}
	return "any(" + strings.Join(a.any, ",") + ")"
}

// infiniteBootEnabledAttr is HwType::infinite_boot_enabled_attr.
func (h hwType) infiniteBootEnabledAttr() (biosAttr, bool) {
	switch h {
	case hwAmi, hwLenovoAmi:
		return attrS("EndlessBoot", "Enabled"), true
	case hwDell:
		return attrS("BootSeqRetry", "Enabled"), true
	case hwGb200, hwVeraRubin:
		return attrS("EmbeddedUefiShell", "Disabled"), true
	case hwLenovo:
		return attrS("BootModes_InfiniteBootRetry", "Enabled"), true
	case hwGigaComputingAmi:
		return attrS("GBT0183", "Enabled"), true
	case hwLenovoGb300:
		return attrI("LEM0003", 50), true
	case hwViking:
		return attrS("NvidiaInfiniteboot", "Enable"), true
	}
	return biosAttr{}, false
}

var (
	bluefieldExpectedBiosAttrs = []biosAttr{
		attrS("HostPrivilegeLevel", "Restricted"),
		attrS("Host Privilege Level", "Restricted"), // Older version of this option.
		attrS("InternalCPUModel", "Embedded"),
		attrS("Internal CPU Model", "Embedded"), // Older version of this option.
	}
	dellExpectedBiosAttrs = []biosAttr{
		attrS("InBandManageabilityInterface", "Disabled"),
		attrS("UefiVariableAccess", "Standard"),
		attrAny("SerialComm", "OnConRedirAuto", "OnConRedir"),          // Second is legacy
		attrAny("SerialPortAddress", "Serial1Com2Serial2Com1", "Com1"), // Second is legacy
		attrS("FailSafeBaud", "115200"),
		attrS("ConTermType", "Vt100Vt220"),
		attrS("RedirAfterBoot", "Enabled"),
		attrS("SriovGlobalEnable", "Enabled"),
		attrS("TpmSecurity", "On"),
		attrS("Tpm2Hierarchy", "Enabled"), // Setup puts "Clear" here.
		attrS("Tpm2Algorithm", "SHA256"),
		attrS("HttpDev1EnDis", "Enabled"),
		attrS("HttpDev1TlsMode", "None"),
		attrS("PxeDev1EnDis", "Disabled"),
		attrS("BootSeqRetry", "Enabled"),
	}
	gb200ExpectedBiosAttrs = []biosAttr{
		attrS("TPM", "Enabled"),
		attrS("EmbeddedUefiShell", "Disabled"),
		attrB("Socket0Pcie6DisableOptionROM", false),
		attrB("Socket1Pcie6DisableOptionROM", false),
	}
	gigaComputingAmiExpectedBiosAttrs = []biosAttr{
		attrS("TER001", "Enabled"),   // Console Redirection
		attrS("TER010", "Enabled"),   // Console Redirection EMS
		attrS("TER06B", "COM1/SOL"),  // Out-of-Band Mgmt Port
		attrS("TER021", "115200"),    // Bits per second
		attrS("TER020", "115200"),    // Bits per second EMS
		attrS("TER012", "VT100Plus"), // Terminal Type
		attrS("TER011", "VT-UTF8"),   // Terminal Type EMS
		attrS("TER05D", "None"),      // Flow Control
		attrS("CPU005", "Enabled"),   // CPU Virtualization
		attrS("PCIS007", "Enabled"),  // SR-IOV Support
		attrS("NWSK000", "Enabled"),  // Network Stack
		attrS("NWSK001", "Disabled"), // IPv4 PXE Support
		attrS("NWSK006", "Enabled"),  // IPv4 HTTP Support
		attrS("NWSK002", "Disabled"), // IPv6 PXE Support
		attrS("NWSK007", "Disabled"), // IPv6 HTTP Support
		attrS("GBT0183", "Enabled"),
	}
	hpeExpectedBiosAttrs = []biosAttr{
		attrS("IntelProcVtd", "Enabled"),       // Intel
		attrS("ProcAmdIoVt", "Enabled"),        // AMD
		attrS("ProcVirtualization", "Enabled"), // iLO 7 Intel fallback
		attrS("Dhcpv4", "Enabled"),
		attrS("HttpSupport", "Auto"),
	}
	lenovoAmiExpectedBiosAttrs = []biosAttr{
		attrS("VMXEN", "Enable"),        // VMX (Intel Virtualization)
		attrS("PCIS007", "Enabled"),     // SR-IOV Support
		attrI("LEM0001", 3),             // PXE retry count (remove on future FW update)
		attrS("NWSK000", "Enabled"),     // Network Stack
		attrS("NWSK001", "Disabled"),    // IPv4 PXE Support
		attrS("NWSK006", "Enabled"),     // IPv4 HTTP Support
		attrS("NWSK002", "Disabled"),    // IPv6 PXE Support
		attrS("NWSK007", "Disabled"),    // IPv6 HTTP Support
		attrS("FBO001", "UEFI"),         // Boot Mode Select
		attrS("EndlessBoot", "Enabled"), // Infinite Boot
	}
	lenovoGb300ExpectedBiosAttrs = []biosAttr{
		attrS("PCIS007", "PCIS007Enabled"),  // SR-IOV Support
		attrI("LEM0001", 0),                 // PXE retry count
		attrS("NWSK000", "NWSK000Enabled"),  // Network Stack
		attrS("NWSK001", "NWSK001Disabled"), // IPv4 PXE Support
		attrS("NWSK006", "NWSK006Enabled"),  // IPv4 HTTP Support
		attrS("NWSK002", "NWSK002Disabled"), // IPv6 PXE Support
		attrS("NWSK007", "NWSK007Disabled"), // IPv6 HTTP Support
		attrI("LEM0003", 50),                // Infinite Boot
	}
	lenovoExpectedBiosAttrs = []biosAttr{
		attrS("DevicesandIOPorts_COMPort1", "Enabled"),
		attrS("DevicesandIOPorts_ConsoleRedirection", "Enabled"),
		attrS("DevicesandIOPorts_SerialPortSharing", "Enabled"),
		attrS("DevicesandIOPorts_SPRedirection", "Enabled"),
		attrS("DevicesandIOPorts_COMPortActiveAfterBoot", "Enabled"),
		attrS("DevicesandIOPorts_SerialPortAccessMode", "Shared"),
		attrS("Processors_IntelVirtualizationTechnology", "Enabled"), // Intel
		attrS("Processors_SVMMode", "Enabled"),                       // AMD
		attrS("BootModes_SystemBootMode", "UEFIMode"),
		attrS("NetworkStackSettings_IPv4HTTPSupport", "Enabled"),
		attrS("NetworkStackSettings_IPv4PXESupport", "Disabled"),
		attrS("NetworkStackSettings_IPv6PXESupport", "Disabled"),
		attrS("BootModes_InfiniteBootRetry", "Enabled"),
		attrS("BootModes_PreventOSChangesToBootOrder", "Enabled"),
	}
	supermicroGb300ExpectedBiosAttrs = []biosAttr{
		attrS("SecurityDeviceSupport", "Enabled"),
		attrB("Socket0Pcie6DisableOptionROM", false),
		attrB("Socket1Pcie6DisableOptionROM", false),
	}
	// Supermicro attribute names carry a per-firmware `_XXXX` suffix; these
	// are the prefixes.
	supermicroExpectedBiosAttrPrefixes = []biosAttr{
		attrB("QuietBoot", false),
		attrS("Re_tryBoot", "EFI Boot"),
		attrS("CSMSupport", "Disabled"),
		attrB("SecureBootEnable", false),
		attrS("TXTSupport", "Enabled"),
		attrS("DeviceSelect", "TPM 2.0"),
		attrS("IntelVTforDirectedI_O_VT_d", "Enable"),
		attrAny("IntelVirtualizationTechnology", "Enable", "Enabled"),
		attrS("SR-IOVSupport", "Enabled"),
		attrS("SR_IOVSupport", "Enabled"),
		attrS("IPv4HTTPSupport", "Enabled"),
		attrS("IPv4PXESupport", "Disabled"),
		attrS("IPv6HTTPSupport", "Disabled"),
		attrS("IPv6PXESupport", "Disabled"),
		attrAny("SecurityDeviceSupport", "Enabled", "Enable"),
	}
	veraRubinExpectedBiosAttrs = []biosAttr{
		attrS("TPM", "Enabled"),
		attrS("EmbeddedUefiShell", "Disabled"),
		attrB("GpuExposeAsPcie", true),
	}
	vikingExpectedBiosAttrs = []biosAttr{
		attrB("AcpiSpcrConsoleRedirectionEnable", true),
		attrB("ConsoleRedirectionEnable0", true),
		attrS("AcpiSpcrPort", "COM0"),
		attrS("AcpiSpcrFlowControl", "None"),
		attrS("AcpiSpcrBaudRate", "115200"),
		attrS("BaudRate0", "115200"),
		attrS("SriovSupport", "Enabled"), // sic! Enabled
		attrS("VTdSupport", "Enable"),    // sic! Enable
		attrS("Ipv4Http", "Enabled"),
		attrS("Ipv4Pxe", "Disabled"),
		attrS("Ipv6Http", "Enabled"),
		attrS("Ipv6Pxe", "Disabled"),
		attrS("NvidiaInfiniteboot", "Enable"), // sic! Enable
	}
)

// supermicroFirmwareVersion is hw::supermicro::firmware_version: keep only
// the version of "BIOS Date: <date> Ver <version>".
func supermicroFirmwareVersion(version string) string {
	rest, ok := strings.CutPrefix(version, "BIOS Date: ")
	if !ok {
		return version
	}
	if _, v, ok := strings.Cut(rest, " Ver "); ok {
		return v
	}
	return version
}
