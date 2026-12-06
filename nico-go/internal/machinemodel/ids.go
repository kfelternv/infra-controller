package machinemodel

import (
	"database/sql/driver"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Machine ids (crates/uuid/src/machine/mod.rs): "fm100" + type char + source
// char + 52 characters of BASE32_DNSSEC over a 32-byte hardware hash.

const (
	machineIDPrefix       = "fm100"
	machineIDPrefixLength = 7
	machineIDHardwareLen  = 52
	// MachineIDLength is MACHINE_ID_LENGTH.
	MachineIDLength = machineIDPrefixLength + machineIDHardwareLen
)

var base32DNSSEC = base32.NewEncoding("0123456789abcdefghijklmnopqrstuv").WithPadding(base32.NoPadding)

// MachineType is carbide_uuid::machine::MachineType.
type MachineType int

const (
	MachineTypeDpu MachineType = iota
	MachineTypeHost
	MachineTypePredictedHost
)

func (t MachineType) IDChar() byte { return "dhp"[t] }

// IDPrefix is `id_prefix`: "fm100d", "fm100h" or "fm100p".
func (t MachineType) IDPrefix() string { return machineIDPrefix + string(t.IDChar()) }

func (t MachineType) IsDpu() bool           { return t == MachineTypeDpu }
func (t MachineType) IsHost() bool          { return t == MachineTypeHost }
func (t MachineType) IsPredictedHost() bool { return t == MachineTypePredictedHost }

// MetricsValue is `metrics_value`.
func (t MachineType) MetricsValue() string {
	return [...]string{"dpu", "host", "predictedhost"}[t]
}

// String is `Display for MachineType`.
func (t MachineType) String() string {
	return [...]string{"DPU", "Host", "Host (Predicted)"}[t]
}

// MachineIDSource is carbide_uuid::machine::MachineIdSource.
type MachineIDSource int

const (
	MachineIDSourceTpm MachineIDSource = iota
	MachineIDSourceProductBoardChassisSerial
)

func (s MachineIDSource) IDChar() byte { return "ts"[s] }

// MachineIDParseError is MachineIdParseError.
type MachineIDParseError struct {
	Kind  string // "length", "prefix" or "encoding"
	Input string
}

func (e *MachineIDParseError) Error() string {
	switch e.Kind {
	case "length":
		return fmt.Sprintf("the machine ID has an invalid length of %d", len(e.Input))
	case "prefix":
		return fmt.Sprintf("the machine ID %s has an invalid prefix", e.Input)
	}
	return fmt.Sprintf("the machine ID %s has an invalid encoding", e.Input)
}

// InvalidMachineTypeError is InvalidMachineType: an id of the wrong kind.
type InvalidMachineTypeError struct {
	Expected string
	Actual   MachineID
}

func (e *InvalidMachineTypeError) Error() string {
	return fmt.Sprintf("expected %s, got %s", e.Expected, e.Actual)
}

// MachineID identifies any machine. It is comparable; the zero value is not
// a valid id. Its canonical text has a lowercase hardware part.
type MachineID struct{ id string }

// ParseMachineID is `MachineId::from_str`.
func ParseMachineID(s string) (MachineID, error) {
	if len(s) != MachineIDLength {
		return MachineID{}, &MachineIDParseError{Kind: "length", Input: s}
	}
	if !strings.HasPrefix(s, machineIDPrefix) {
		return MachineID{}, &MachineIDParseError{Kind: "prefix", Input: s}
	}
	// data-encoding's DNSSEC base32 accepts either case and rejects non-zero
	// trailing bits.
	hw := strings.ToLower(s[machineIDPrefixLength:])
	hash, err := base32DNSSEC.DecodeString(hw)
	if err != nil || len(hash) != 32 || base32DNSSEC.EncodeToString(hash) != hw {
		return MachineID{}, &MachineIDParseError{Kind: "encoding", Input: s}
	}
	if !strings.ContainsRune("dhp", rune(s[5])) || !strings.ContainsRune("ts", rune(s[6])) {
		return MachineID{}, &MachineIDParseError{Kind: "prefix", Input: s}
	}
	return MachineID{id: s[:machineIDPrefixLength] + hw}, nil
}

// NewMachineID is `MachineId::new`.
func NewMachineID(source MachineIDSource, hardwareHash [32]byte, ty MachineType) MachineID {
	return MachineID{id: machineIDPrefix + string(ty.IDChar()) + string(source.IDChar()) + base32DNSSEC.EncodeToString(hardwareHash[:])}
}

func (m MachineID) IsZero() bool   { return m.id == "" }
func (m MachineID) String() string { return m.id }

// MachineType is the kind encoded in the id.
func (m MachineID) MachineType() MachineType {
	switch m.id[5] {
	case 'd':
		return MachineTypeDpu
	case 'h':
		return MachineTypeHost
	}
	return MachineTypePredictedHost
}

func (m MachineID) Source() MachineIDSource {
	if m.id[6] == 't' {
		return MachineIDSourceTpm
	}
	return MachineIDSourceProductBoardChassisSerial
}

func (m MachineID) IsDpu() bool { return m.MachineType().IsDpu() }

// Compare is `Ord for MachineId`: type char, source char, hardware id. That
// is the byte order of the text.
func (m MachineID) Compare(o MachineID) int { return strings.Compare(m.id, o.id) }

// AsDpu is `DpuMachineId::try_from`.
func (m MachineID) AsDpu() (DpuMachineID, error) {
	if m.MachineType() != MachineTypeDpu {
		return DpuMachineID{}, &InvalidMachineTypeError{Expected: "DPU machine ID", Actual: m}
	}
	return DpuMachineID{m}, nil
}

// AsHost is `HostMachineId::try_from`: a stable or a predicted host id.
func (m MachineID) AsHost() (HostMachineID, error) {
	if m.MachineType() == MachineTypeDpu {
		return HostMachineID{}, &InvalidMachineTypeError{Expected: "host machine ID", Actual: m}
	}
	return HostMachineID{m}, nil
}

func (m MachineID) Value() (driver.Value, error) {
	if m.IsZero() {
		return nil, fmt.Errorf("machinemodel: zero MachineID")
	}
	return m.id, nil
}

func scanText(src any) (string, error) {
	switch t := src.(type) {
	case string:
		return t, nil
	case []byte:
		return string(t), nil
	}
	return "", fmt.Errorf("machinemodel: cannot scan %T into an id", src)
}

func (m *MachineID) Scan(src any) error {
	s, err := scanText(src)
	if err != nil {
		return err
	}
	parsed, err := ParseMachineID(s)
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

func (m MachineID) MarshalText() ([]byte, error) {
	if m.IsZero() {
		return nil, fmt.Errorf("machinemodel: zero MachineID")
	}
	return []byte(m.id), nil
}

func (m *MachineID) UnmarshalText(b []byte) error {
	parsed, err := ParseMachineID(string(b))
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

func (m MachineID) serdeEncode() ([]byte, error) {
	if m.IsZero() {
		return nil, fmt.Errorf("machinemodel: zero MachineID")
	}
	return json.Marshal(m.id)
}

func (m *MachineID) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	return m.UnmarshalText([]byte(s))
}

// rustDebug is `Debug for MachineId`, which prints the Display text.
func (m MachineID) rustDebug() (string, error) { return m.id, nil }
func (m MachineID) rustCompare(o any) int      { return m.Compare(o.(MachineID)) }

// DpuMachineID is a machine id known to be a DPU (fm100d).
type DpuMachineID struct{ MachineID }

// ParseDpuMachineID is `DpuMachineId::from_str`.
func ParseDpuMachineID(s string) (DpuMachineID, error) {
	m, err := ParseMachineID(s)
	if err != nil {
		return DpuMachineID{}, fmt.Errorf("not a valid machine ID: %w", err)
	}
	d, err := m.AsDpu()
	if err != nil {
		return DpuMachineID{}, fmt.Errorf("machine ID is of wrong type: %w", err)
	}
	return d, nil
}

func (d DpuMachineID) Compare(o DpuMachineID) int { return d.MachineID.Compare(o.MachineID) }

func (d *DpuMachineID) Scan(src any) error {
	var m MachineID
	if err := m.Scan(src); err != nil {
		return err
	}
	parsed, err := m.AsDpu()
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

func (d *DpuMachineID) UnmarshalText(b []byte) error {
	var m MachineID
	if err := m.UnmarshalText(b); err != nil {
		return err
	}
	parsed, err := m.AsDpu()
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

func (d *DpuMachineID) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	return d.UnmarshalText([]byte(s))
}

func (d DpuMachineID) rustDebug() (string, error) { return "DpuMachineId(" + d.id + ")", nil }
func (d DpuMachineID) rustCompare(o any) int      { return d.Compare(o.(DpuMachineID)) }

// HostMachineID is a machine id known to be a host: stable (fm100h) or
// predicted (fm100p).
type HostMachineID struct{ MachineID }

// ParseHostMachineID is `HostMachineId::from_str`.
func ParseHostMachineID(s string) (HostMachineID, error) {
	m, err := ParseMachineID(s)
	if err != nil {
		return HostMachineID{}, fmt.Errorf("not a valid machine ID: %w", err)
	}
	h, err := m.AsHost()
	if err != nil {
		return HostMachineID{}, fmt.Errorf("machine ID is of wrong type: %w", err)
	}
	return h, nil
}

// IsStable reports a StableHostMachineId (fm100h).
func (h HostMachineID) IsStable() bool { return h.MachineType() == MachineTypeHost }

// IsPredicted reports a PredictedHostMachineId (fm100p).
func (h HostMachineID) IsPredicted() bool { return h.MachineType() == MachineTypePredictedHost }

func (h HostMachineID) Compare(o HostMachineID) int { return h.MachineID.Compare(o.MachineID) }

func (h *HostMachineID) Scan(src any) error {
	var m MachineID
	if err := m.Scan(src); err != nil {
		return err
	}
	parsed, err := m.AsHost()
	if err != nil {
		return err
	}
	*h = parsed
	return nil
}

func (h *HostMachineID) UnmarshalText(b []byte) error {
	var m MachineID
	if err := m.UnmarshalText(b); err != nil {
		return err
	}
	parsed, err := m.AsHost()
	if err != nil {
		return err
	}
	*h = parsed
	return nil
}

func (h *HostMachineID) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	return h.UnmarshalText([]byte(s))
}

func (h HostMachineID) rustDebug() (string, error) { return "HostMachineId(" + h.id + ")", nil }
func (h HostMachineID) rustCompare(o any) int      { return h.Compare(o.(HostMachineID)) }

// UUID is a `uuid::Uuid`: lowercase hyphenated text. Decoding accepts the
// forms `Uuid::parse_str` accepts.
type UUID string

// ParseUUID is `Uuid::parse_str`.
func ParseUUID(s string) (UUID, error) {
	canon, ok := nettype.ParseUUID(s)
	if !ok {
		return "", fmt.Errorf("invalid UUID %q", s)
	}
	return UUID(canon), nil
}

func (u UUID) String() string { return string(u) }

func (u UUID) Value() (driver.Value, error) { return string(u), nil }

func (u *UUID) Scan(src any) error {
	s, err := scanText(src)
	if err != nil {
		return err
	}
	parsed, err := ParseUUID(s)
	if err != nil {
		return err
	}
	*u = parsed
	return nil
}

func (u UUID) serdeEncode() ([]byte, error) {
	if _, err := ParseUUID(string(u)); err != nil {
		return nil, err
	}
	return json.Marshal(string(u))
}

func (u *UUID) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	parsed, err := ParseUUID(s)
	if err != nil {
		return err
	}
	*u = parsed
	return nil
}

func (u UUID) rustDebug() (string, error) { return string(u), nil }
func (u UUID) rustCompare(o any) int      { return strings.Compare(string(u), string(o.(UUID))) }

// MachineValidationID is carbide_uuid's MachineValidationId, a typed UUID.
type MachineValidationID string

// ParseMachineValidationID parses the UUID text.
func ParseMachineValidationID(s string) (MachineValidationID, error) {
	u, err := ParseUUID(s)
	return MachineValidationID(u), err
}

func (u MachineValidationID) String() string { return string(u) }

func (u MachineValidationID) Value() (driver.Value, error) { return string(u), nil }

func (u *MachineValidationID) Scan(src any) error {
	var id UUID
	if err := id.Scan(src); err != nil {
		return err
	}
	*u = MachineValidationID(id)
	return nil
}

func (u MachineValidationID) serdeEncode() ([]byte, error) { return UUID(u).serdeEncode() }

func (u *MachineValidationID) serdeDecode(raw []byte) error {
	var id UUID
	if err := id.serdeDecode(raw); err != nil {
		return err
	}
	*u = MachineValidationID(id)
	return nil
}

// rustDebug is `Debug for TypedUuid<T>`.
func (u MachineValidationID) rustDebug() (string, error) {
	return "MachineValidationId { uuid: " + string(u) + " }", nil
}

func (u MachineValidationID) rustCompare(o any) int {
	return strings.Compare(string(u), string(o.(MachineValidationID)))
}

// MAC is a `mac_address::MacAddress`: serde writes it uppercase and colon
// separated.
type MAC nettype.MAC

func (m MAC) String() string { return nettype.MAC(m).String() }

func (m MAC) serdeEncode() ([]byte, error) { return json.Marshal(m.String()) }

func (m *MAC) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	parsed, err := nettype.ParseMAC(s)
	if err != nil {
		return fmt.Errorf("invalid MAC address %q: %w", s, err)
	}
	*m = MAC(parsed)
	return nil
}

// rustDebug is the derived `Debug for MacAddress`.
func (m MAC) rustDebug() (string, error) {
	return fmt.Sprintf("MacAddress { bytes: [%d, %d, %d, %d, %d, %d] }", m[0], m[1], m[2], m[3], m[4], m[5]), nil
}

func (m MAC) rustCompare(o any) int {
	other := o.(MAC)
	return strings.Compare(string(m[:]), string(other[:]))
}

// FirmwareComponentType is model::firmware::FirmwareComponentType. Its
// value is the stored configuration name ("bmc", "cx7", "drive-<model>",
// ...). A name Core does not recognise reads as Unknown, as in Core.
type FirmwareComponentType struct{ name string }

var firmwareComponentNames = []struct{ slug, rust string }{
	{"bmc", "Bmc"}, {"cec", "Cec"}, {"uefi", "Uefi"}, {"nic", "Nic"}, {"cpldmb", "CpldMb"},
	{"cpldpdb", "CpldPdb"}, {"hgxbmc", "HGXBmc"}, {"combinedbmcuefi", "CombinedBmcUefi"},
	{"gpu", "Gpu"}, {"cx7", "Cx7"}, {"cx8", "Cx8"},
}

const (
	drivePrefix      = "drive-"
	maxDriveModelLen = 96
)

// FirmwareComponentTypeFromName is `FirmwareComponentType::from_name`.
func FirmwareComponentTypeFromName(name string) FirmwareComponentType {
	for _, n := range firmwareComponentNames {
		if n.slug == name {
			return FirmwareComponentType{name}
		}
	}
	if model, ok := strings.CutPrefix(name, drivePrefix); ok &&
		model != "" && model == strings.TrimSpace(model) && len(model) <= maxDriveModelLen {
		return FirmwareComponentType{name}
	}
	return FirmwareComponentType{"unknown"}
}

// ConfigName is `config_name`, the serialized name.
func (f FirmwareComponentType) ConfigName() string {
	if f.name == "" {
		return "unknown" // Default::default()
	}
	return f.name
}

func (f FirmwareComponentType) index() int {
	name := f.ConfigName()
	for i, n := range firmwareComponentNames {
		if n.slug == name {
			return i
		}
	}
	if strings.HasPrefix(name, drivePrefix) {
		return len(firmwareComponentNames)
	}
	return len(firmwareComponentNames) + 1
}

func (f FirmwareComponentType) serdeEncode() ([]byte, error) { return json.Marshal(f.ConfigName()) }

func (f *FirmwareComponentType) serdeDecode(raw []byte) error {
	s, err := decodeString(raw, "")
	if err != nil {
		return err
	}
	*f = FirmwareComponentTypeFromName(s)
	return nil
}

func (f FirmwareComponentType) rustDebug() (string, error) {
	i := f.index()
	switch {
	case i < len(firmwareComponentNames):
		return firmwareComponentNames[i].rust, nil
	case i == len(firmwareComponentNames):
		return "Drive { model: " + rustStringDebug(strings.TrimPrefix(f.name, drivePrefix)) + " }", nil
	}
	return "Unknown", nil
}

func (f FirmwareComponentType) rustCompare(o any) int {
	other := o.(FirmwareComponentType)
	if c := cmpInt(f.index(), other.index()); c != 0 {
		return c
	}
	return strings.Compare(f.ConfigName(), other.ConfigName())
}
