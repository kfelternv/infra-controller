package explorermodel

import (
	"fmt"
	"strings"
)

// EndpointType is the type of an explored endpoint. Zero value: Unknown
// (Rust `#[default]`).
type EndpointType int

const (
	EndpointTypeUnknown EndpointType = iota
	EndpointTypeBmc
)

var endpointTypeNames = []string{"Unknown", "Bmc"}

func (t EndpointType) String() string {
	b, err := t.MarshalText()
	if err != nil {
		return fmt.Sprintf("EndpointType(%d)", int(t))
	}
	return string(b)
}
func (t EndpointType) MarshalText() ([]byte, error) {
	return enumText(endpointTypeNames, int(t), "EndpointType")
}
func (t *EndpointType) UnmarshalText(b []byte) error {
	v, err := enumParse(endpointTypeNames, b, "EndpointType")
	if err != nil {
		return err
	}
	*t = EndpointType(v)
	return nil
}

// PowerState of a computer system. Zero value: On (Rust `#[default]`).
type PowerState int

const (
	PowerStateOn PowerState = iota
	PowerStateOff
	PowerStatePoweringOff
	PowerStatePoweringOn
	PowerStatePaused
	PowerStateHibernating
	PowerStateSleeping
	PowerStateUnknown
)

var powerStateNames = []string{"On", "Off", "PoweringOff", "PoweringOn", "Paused", "Hibernating", "Sleeping", "Unknown"}

// String is the Rust variant name, which is also its `{:?}` rendering.
func (s PowerState) String() string {
	b, err := s.MarshalText()
	if err != nil {
		return fmt.Sprintf("PowerState(%d)", int(s))
	}
	return string(b)
}
func (s PowerState) MarshalText() ([]byte, error) {
	return enumText(powerStateNames, int(s), "PowerState")
}
func (s *PowerState) UnmarshalText(b []byte) error {
	v, err := enumParse(powerStateNames, b, "PowerState")
	if err != nil {
		return err
	}
	*s = PowerState(v)
	return nil
}

// BMCVendor is the BMC manufacturer (crates/bmc-vendor). Zero value: Unknown.
type BMCVendor int

const (
	BMCVendorUnknown BMCVendor = iota
	BMCVendorLenovo
	BMCVendorLenovoAMI
	BMCVendorGigaComputing
	BMCVendorDell
	BMCVendorSupermicro
	BMCVendorHpe
	BMCVendorNvidia
	BMCVendorLiteon
	BMCVendorDelta
	BMCVendorSushy
)

// The serde names, which `to_pascalcase` also returns.
var bmcVendorNames = []string{"Unknown", "Lenovo", "LenovoAMI", "GigaComputing", "Dell", "Supermicro", "Hpe", "Nvidia", "Liteon", "Delta", "Sushy"}

// String is Rust's Display: the lowercase name.
func (v BMCVendor) String() string { return strings.ToLower(v.PascalCase()) }

// PascalCase is Rust's `to_pascalcase`, equal to the serialized form.
func (v BMCVendor) PascalCase() string {
	if int(v) < 0 || int(v) >= len(bmcVendorNames) {
		return "Unknown"
	}
	return bmcVendorNames[v]
}

func (v BMCVendor) MarshalText() ([]byte, error) {
	return enumText(bmcVendorNames, int(v), "BMCVendor")
}

// UnmarshalText maps an unrecognized name to Unknown (`#[serde(other)]`).
func (v *BMCVendor) UnmarshalText(b []byte) error {
	i, err := enumParse(bmcVendorNames, b, "BMCVendor")
	if err != nil {
		i = int(BMCVendorUnknown)
	}
	*v = BMCVendor(i)
	return nil
}

// BMCVendorFromStr is Rust's `From<&str>`: case-insensitive Display names.
func BMCVendorFromStr(s string) BMCVendor {
	l := strings.ToLower(s)
	for i, n := range bmcVendorNames {
		if i != 0 && strings.ToLower(n) == l {
			return BMCVendor(i)
		}
	}
	return BMCVendorUnknown
}

// BMCVendorFromUdevDMI is Rust's `from_udev_dmi`.
func BMCVendorFromUdevDMI(s string) BMCVendor {
	switch s {
	case "Lenovo":
		return BMCVendorLenovo
	case "Dell Inc.":
		return BMCVendorDell
	case "https://www.mellanox.com", "NVIDIA":
		return BMCVendorNvidia
	case "Supermicro":
		return BMCVendorSupermicro
	case "Giga Computing":
		return BMCVendorGigaComputing
	case "HPE":
		return BMCVendorHpe
	}
	return BMCVendorUnknown
}

// InternalLockdownStatus. Zero value: Disabled (Rust `#[default]`).
type InternalLockdownStatus int

const (
	LockdownDisabled InternalLockdownStatus = iota
	LockdownEnabled
	LockdownPartial
)

var lockdownNames = []string{"Disabled", "Enabled", "Partial"}

func (s InternalLockdownStatus) String() string {
	b, err := s.MarshalText()
	if err != nil {
		return fmt.Sprintf("InternalLockdownStatus(%d)", int(s))
	}
	return string(b)
}
func (s InternalLockdownStatus) MarshalText() ([]byte, error) {
	return enumText(lockdownNames, int(s), "InternalLockdownStatus")
}
func (s *InternalLockdownStatus) UnmarshalText(b []byte) error {
	v, err := enumParse(lockdownNames, b, "InternalLockdownStatus")
	if err != nil {
		return err
	}
	*s = InternalLockdownStatus(v)
	return nil
}

// BlueFieldOperatingMode is the operating mode a BlueField reports. It has no
// Rust default; it only appears behind an Option.
type BlueFieldOperatingMode int

const (
	BlueFieldModeDpu BlueFieldOperatingMode = iota
	BlueFieldModeNic
)

// String is Rust's Display (the Debug variant name): "Dpu" or "Nic".
func (m BlueFieldOperatingMode) String() string {
	if m == BlueFieldModeNic {
		return "Nic"
	}
	return "Dpu"
}

func (m BlueFieldOperatingMode) MarshalText() ([]byte, error) {
	switch m {
	case BlueFieldModeDpu:
		return []byte("DpuMode"), nil
	case BlueFieldModeNic:
		return []byte("NicMode"), nil
	}
	return nil, fmt.Errorf("BlueFieldOperatingMode: invalid value %d", int(m))
}

// UnmarshalText accepts the canonical names and the legacy aliases.
func (m *BlueFieldOperatingMode) UnmarshalText(b []byte) error {
	switch string(b) {
	case "DpuMode", "Dpu":
		*m = BlueFieldModeDpu
	case "NicMode", "Nic":
		*m = BlueFieldModeNic
	default:
		return fmt.Errorf("unknown variant `%s`, expected `DpuMode` or `NicMode`", b)
	}
	return nil
}

// MachineExpectation: whether an explored machine is in the expected set.
// Zero value: NotApplicable.
type MachineExpectation int

const (
	MachineExpectationNotApplicable MachineExpectation = iota
	MachineExpectationUnexpected
	MachineExpectationExpected
)

var machineExpectationNames = []string{"NotApplicable", "Unexpected", "Expected"}

// String is Rust's Display.
func (e MachineExpectation) String() string {
	switch e {
	case MachineExpectationUnexpected:
		return "unexpected"
	case MachineExpectationExpected:
		return "expected"
	}
	return "na"
}
func (e MachineExpectation) MarshalText() ([]byte, error) {
	return enumText(machineExpectationNames, int(e), "MachineExpectation")
}
func (e *MachineExpectation) UnmarshalText(b []byte) error {
	v, err := enumParse(machineExpectationNames, b, "MachineExpectation")
	if err != nil {
		return err
	}
	*e = MachineExpectation(v)
	return nil
}

// MachineExpectationFromBool is Rust's `From<bool>`.
func MachineExpectationFromBool(b bool) MachineExpectation {
	if b {
		return MachineExpectationExpected
	}
	return MachineExpectationUnexpected
}

// MachineExpectationFromOptBool is Rust's `From<Option<bool>>`.
func MachineExpectationFromOptBool(b *bool) MachineExpectation {
	if b == nil {
		return MachineExpectationNotApplicable
	}
	return MachineExpectationFromBool(*b)
}

// MlxDeviceKind classifies a BlueField/Mellanox device by part number.
type MlxDeviceKind int

const (
	MlxBf3NicMode MlxDeviceKind = iota
	MlxBf3DpuMode
	MlxBf3SuperNic
	MlxBf2Dpu
	MlxUnknown
)

var mlxDeviceKindNames = []string{"Bf3NicMode", "Bf3DpuMode", "Bf3SuperNic", "Bf2Dpu", "Unknown"}

// String is Rust's Display.
func (k MlxDeviceKind) String() string {
	switch k {
	case MlxBf3NicMode, MlxBf3SuperNic:
		return "BlueField-3 SuperNIC"
	case MlxBf3DpuMode:
		return "BlueField-3 DPU"
	case MlxBf2Dpu:
		return "BlueField-2 DPU"
	}
	return "Unknown"
}
func (k MlxDeviceKind) MarshalText() ([]byte, error) {
	return enumText(mlxDeviceKindNames, int(k), "MlxDeviceKind")
}
func (k *MlxDeviceKind) UnmarshalText(b []byte) error {
	v, err := enumParse(mlxDeviceKindNames, b, "MlxDeviceKind")
	if err != nil {
		return err
	}
	*k = MlxDeviceKind(v)
	return nil
}

// MlxDeviceKindFromPartNumber is Rust's `MlxDeviceKind::from_part_number`.
func MlxDeviceKindFromPartNumber(partNumber *string) MlxDeviceKind {
	if partNumber == nil {
		return MlxUnknown
	}
	p := strings.ToLower(strings.TrimSpace(*partNumber))
	switch {
	case IsBf3DpuPartNumber(p):
		return MlxBf3DpuMode
	case strings.HasPrefix(p, "900-9d3b4"):
		return MlxBf3NicMode
	case strings.HasPrefix(p, "900-9d3d4"):
		return MlxBf3SuperNic
	case strings.HasPrefix(p, "mbf2"):
		return MlxBf2Dpu
	}
	return MlxUnknown
}

// CpuArchitecture (crates/utils/src/arch.rs). Zero value: Unknown, which
// serializes as the empty string.
type CpuArchitecture int

const (
	CpuArchUnknown CpuArchitecture = iota
	CpuArchAarch64
	CpuArchX86_64
)

var cpuArchNames = []string{"", "aarch64", "x86_64"}

func (a CpuArchitecture) String() string {
	if int(a) < 0 || int(a) >= len(cpuArchNames) {
		return ""
	}
	return cpuArchNames[a]
}
func (a CpuArchitecture) MarshalText() ([]byte, error) {
	return enumText(cpuArchNames, int(a), "CpuArchitecture")
}
func (a *CpuArchitecture) UnmarshalText(b []byte) error {
	v, err := enumParse(cpuArchNames, b, "CpuArchitecture")
	if err != nil {
		return err
	}
	*a = CpuArchitecture(v)
	return nil
}

// BootInterfaceSelectionSource mirrors the `boot_interface_selection_source`
// Postgres enum; its text is the snake_case name used by both serde and SQL.
type BootInterfaceSelectionSource int

const (
	BootSourceExpectedMachine BootInterfaceSelectionSource = iota
	BootSourceOperator
	BootSourceRedfishUefiPci
	BootSourceRedfishChassisID
	BootSourceRedfishSerialNumber
	BootSourceScoutReportPci
	BootSourceLegacyUnknown
)

var bootSourceNames = []string{"expected_machine", "operator", "redfish_uefi_pci", "redfish_chassis_id", "redfish_serial_number", "scout_report_pci", "legacy_unknown"}

func (s BootInterfaceSelectionSource) String() string {
	b, err := s.MarshalText()
	if err != nil {
		return fmt.Sprintf("BootInterfaceSelectionSource(%d)", int(s))
	}
	return string(b)
}
func (s BootInterfaceSelectionSource) MarshalText() ([]byte, error) {
	return enumText(bootSourceNames, int(s), "BootInterfaceSelectionSource")
}
func (s *BootInterfaceSelectionSource) UnmarshalText(b []byte) error {
	v, err := enumParse(bootSourceNames, b, "BootInterfaceSelectionSource")
	if err != nil {
		return err
	}
	*s = BootInterfaceSelectionSource(v)
	return nil
}

// DpuModel is the model of a DPU endpoint (crates/api-model/src/lib.rs
// `DpuModel`, not the credential-path `bmc_vendor::DpuModel`).
type DpuModel int

const (
	DpuModelUnknown DpuModel = iota
	DpuModelBlueField2
	DpuModelBlueField3
	DpuModelBlueField4
)

// String is Rust's Display.
func (m DpuModel) String() string {
	switch m {
	case DpuModelBlueField2:
		return "bluefield2"
	case DpuModelBlueField3:
		return "bluefield3"
	case DpuModelBlueField4:
		return "bluefield4"
	}
	return "unknown"
}

// DpuModelFromString is Rust's `impl<T: AsRef<str>> From<T> for DpuModel`.
func DpuModelFromString(model string) DpuModel {
	v := strings.ReplaceAll(strings.ToLower(model), "-", " ")
	switch {
	case strings.Contains(v, "bluefield 2"):
		return DpuModelBlueField2
	case strings.Contains(v, "bluefield 3"):
		return DpuModelBlueField3
	}
	return DpuModelUnknown
}

// FirmwareComponentType is a host firmware component, held as its stored
// configuration name: the lowercase slug (`bmc`, `cx7`, `combinedbmcuefi`, ...)
// or `drive-<model>` for a drive model. The zero value is Unknown.
type FirmwareComponentType string

const (
	FirmwareBmc             FirmwareComponentType = "bmc"
	FirmwareCec             FirmwareComponentType = "cec"
	FirmwareUefi            FirmwareComponentType = "uefi"
	FirmwareNic             FirmwareComponentType = "nic"
	FirmwareCpldMb          FirmwareComponentType = "cpldmb"
	FirmwareCpldPdb         FirmwareComponentType = "cpldpdb"
	FirmwareHGXBmc          FirmwareComponentType = "hgxbmc"
	FirmwareCombinedBmcUefi FirmwareComponentType = "combinedbmcuefi"
	FirmwareGpu             FirmwareComponentType = "gpu"
	FirmwareCx7             FirmwareComponentType = "cx7"
	FirmwareCx8             FirmwareComponentType = "cx8"
	FirmwareUnknown         FirmwareComponentType = "unknown"
)

const (
	drivePrefix = "drive-"
	// MaxDriveModelLen is the longest drive model, in bytes.
	MaxDriveModelLen = 96
)

// FirmwareDrive returns the component for one drive model, or an error when
// the model is empty, padded with whitespace, or longer than MaxDriveModelLen.
func FirmwareDrive(model string) (FirmwareComponentType, error) {
	if model == "" || model != strings.TrimSpace(model) {
		return FirmwareUnknown, fmt.Errorf("must be non-empty without leading or trailing whitespace")
	}
	if len(model) > MaxDriveModelLen {
		return FirmwareUnknown, fmt.Errorf("must be at most %d bytes", MaxDriveModelLen)
	}
	return FirmwareComponentType(drivePrefix + model), nil
}

// FirmwareComponentTypeFromName is Rust's `from_name`: an unrecognized name,
// including a malformed drive name, is Unknown.
func FirmwareComponentTypeFromName(name string) FirmwareComponentType {
	switch FirmwareComponentType(name) {
	case FirmwareBmc, FirmwareCec, FirmwareUefi, FirmwareNic, FirmwareCpldMb, FirmwareCpldPdb,
		FirmwareHGXBmc, FirmwareCombinedBmcUefi, FirmwareGpu, FirmwareCx7, FirmwareCx8:
		return FirmwareComponentType(name)
	}
	if model, ok := strings.CutPrefix(name, drivePrefix); ok {
		if t, err := FirmwareDrive(model); err == nil {
			return t
		}
	}
	return FirmwareUnknown
}

func (t FirmwareComponentType) normalized() FirmwareComponentType {
	return FirmwareComponentTypeFromName(string(t))
}

// ConfigName is the stored name, including a drive's model selector.
func (t FirmwareComponentType) ConfigName() string { return string(t.normalized()) }

// DriveModel returns the drive model of a drive component.
func (t FirmwareComponentType) DriveModel() (string, bool) {
	n := t.normalized()
	if model, ok := strings.CutPrefix(string(n), drivePrefix); ok {
		return model, true
	}
	return "", false
}

// Slug is the lowercase name of the component type; every drive shares `drive`.
func (t FirmwareComponentType) Slug() string {
	n := t.normalized()
	if strings.HasPrefix(string(n), drivePrefix) {
		return "drive"
	}
	return string(n)
}

// String is Rust's Display.
func (t FirmwareComponentType) String() string {
	switch n := t.normalized(); n {
	case FirmwareBmc:
		return "BMC"
	case FirmwareUefi:
		return "UEFI"
	case FirmwareCombinedBmcUefi:
		return "BMC+UEFI"
	case FirmwareNic:
		return "NIC"
	case FirmwareCpldMb:
		return "CPLD MB"
	case FirmwareCpldPdb:
		return "CPLD PDB"
	case FirmwareCec:
		return "CEC"
	case FirmwareGpu:
		return "GPU"
	case FirmwareHGXBmc:
		return "HGX BMC"
	case FirmwareCx7:
		return "CX7"
	case FirmwareCx8:
		return "CX8"
	case FirmwareUnknown:
		return "Unknown"
	default:
		return string(n)
	}
}

func (t FirmwareComponentType) IsBmc() bool {
	n := t.normalized()
	return n == FirmwareBmc || n == FirmwareCombinedBmcUefi
}

func (t FirmwareComponentType) IsUefi() bool {
	n := t.normalized()
	return n == FirmwareUefi || n == FirmwareCombinedBmcUefi
}

func (t FirmwareComponentType) MarshalText() ([]byte, error) {
	return []byte(t.ConfigName()), nil
}

func (t *FirmwareComponentType) UnmarshalText(b []byte) error {
	*t = FirmwareComponentTypeFromName(string(b))
	return nil
}
