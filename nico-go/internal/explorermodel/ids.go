package explorermodel

import (
	"crypto/sha256"
	"encoding/base32"
	"fmt"
)

// Hardware-derived IDs (crates/uuid/src/{machine,switch,power_shelf}/mod.rs).
// All three share one layout: a 5-character prefix, a type character, a
// source character, and the BASE32_DNSSEC encoding of a SHA-256 hash.

const (
	idPrefixLength   = 7
	idHardwareLength = 52
	// MachineIDLength is the length of a rendered MachineID.
	MachineIDLength = idPrefixLength + idHardwareLength

	machineIDPrefix    = "fm100"
	switchIDPrefix     = "sw100"
	powerShelfIDPrefix = "ps100"
)

// base32DNSSEC is data-encoding's BASE32_DNSSEC: the extended-hex alphabet in
// lowercase, without padding.
var base32DNSSEC = base32.NewEncoding("0123456789abcdefghijklmnopqrstuv").WithPadding(base32.NoPadding)

// IDParseErrorKind says which check an ID string failed.
type IDParseErrorKind int

const (
	IDParseLength IDParseErrorKind = iota
	IDParsePrefix
	IDParseEncoding
)

// IDParseError is Rust's MachineIdParseError / SwitchIdParseError /
// PowerShelfIdParseError.
type IDParseError struct {
	Kind IDParseErrorKind
	// What names the ID family: "machine", "switch" or "power shelf".
	What  string
	Input string
}

func (e *IDParseError) Error() string {
	switch e.Kind {
	case IDParseLength:
		return fmt.Sprintf("the %s ID has an invalid length of %d", e.What, len(e.Input))
	case IDParsePrefix:
		return fmt.Sprintf("the %s ID %s has an invalid prefix", e.What, e.Input)
	default:
		return fmt.Sprintf("the %s ID %s has an invalid encoding", e.What, e.Input)
	}
}

// hardwareID is the part common to the three ID families.
type hardwareID struct {
	ty     byte
	source byte
	hw     [idHardwareLength]byte
}

func newHardwareID(ty, source byte, hash [32]byte) hardwareID {
	id := hardwareID{ty: ty, source: source}
	base32DNSSEC.Encode(id.hw[:], hash[:])
	return id
}

func (id hardwareID) render(prefix string) string {
	b := make([]byte, 0, MachineIDLength)
	b = append(b, prefix...)
	b = append(b, id.ty, id.source)
	b = append(b, id.hw[:]...)
	return string(b)
}

func (id hardwareID) isZero() bool { return id == hardwareID{} }

// parseHardwareID follows Rust's `from_str` check order: length, prefix,
// base32 payload, type character, source character.
func parseHardwareID(s, prefix, what, typeChars string) (hardwareID, error) {
	fail := func(kind IDParseErrorKind) (hardwareID, error) {
		return hardwareID{}, &IDParseError{Kind: kind, What: what, Input: s}
	}
	if len(s) != MachineIDLength {
		return fail(IDParseLength)
	}
	if s[:len(prefix)] != prefix {
		return fail(IDParsePrefix)
	}
	// BASE32_DNSSEC decodes uppercase letters as their lowercase symbols and
	// rejects a final symbol with non-zero trailing bits.
	var payload [idHardwareLength]byte
	for i := 0; i < idHardwareLength; i++ {
		c := s[idPrefixLength+i]
		if c >= 'A' && c <= 'V' {
			c += 'a' - 'A'
		}
		payload[i] = c
	}
	var hash [32]byte
	var decoded [33]byte
	n, err := base32DNSSEC.Decode(decoded[:], payload[:])
	if err != nil || n != 32 {
		return fail(IDParseEncoding)
	}
	copy(hash[:], decoded[:32])
	var check [idHardwareLength]byte
	base32DNSSEC.Encode(check[:], hash[:])
	if check != payload {
		return fail(IDParseEncoding)
	}
	ty, source := s[5], s[6]
	valid := false
	for i := 0; i < len(typeChars); i++ {
		if typeChars[i] == ty {
			valid = true
		}
	}
	if !valid || (source != 't' && source != 's') {
		return fail(IDParsePrefix)
	}
	return newHardwareID(ty, source, hash), nil
}

// MachineIDSource says what a MachineID was derived from.
type MachineIDSource int

const (
	MachineIDSourceTpm MachineIDSource = iota
	MachineIDSourceProductBoardChassisSerial
)

// IDChar is the source character of the rendered ID.
func (s MachineIDSource) IDChar() byte {
	if s == MachineIDSourceTpm {
		return 't'
	}
	return 's'
}

func sourceFromChar(c byte) MachineIDSource {
	if c == 't' {
		return MachineIDSourceTpm
	}
	return MachineIDSourceProductBoardChassisSerial
}

// MachineType is the kind of machine a MachineID names.
type MachineType int

const (
	MachineTypeDpu MachineType = iota
	MachineTypeHost
	MachineTypePredictedHost
)

func (t MachineType) IDChar() byte {
	switch t {
	case MachineTypeDpu:
		return 'd'
	case MachineTypeHost:
		return 'h'
	default:
		return 'p'
	}
}

// MachineTypeFromIDChar is Rust's `MachineType::from_id_char`.
func MachineTypeFromIDChar(c byte) (MachineType, bool) {
	switch c {
	case 'd':
		return MachineTypeDpu, true
	case 'h':
		return MachineTypeHost, true
	case 'p':
		return MachineTypePredictedHost, true
	}
	return 0, false
}

func (t MachineType) IsDpu() bool           { return t == MachineTypeDpu }
func (t MachineType) IsHost() bool          { return t == MachineTypeHost }
func (t MachineType) IsPredictedHost() bool { return t == MachineTypePredictedHost }

// IDPrefix is the prefix of every ID of this type: "fm100d", "fm100h", "fm100p".
func (t MachineType) IDPrefix() string { return machineIDPrefix + string(t.IDChar()) }

// MetricsValue is Rust's `metrics_value`.
func (t MachineType) MetricsValue() string {
	switch t {
	case MachineTypeDpu:
		return "dpu"
	case MachineTypeHost:
		return "host"
	default:
		return "predictedhost"
	}
}

// String is Rust's Display.
func (t MachineType) String() string {
	switch t {
	case MachineTypeDpu:
		return "DPU"
	case MachineTypeHost:
		return "Host"
	default:
		return "Host (Predicted)"
	}
}

// MachineID is "fm100" + type char + source char + base32-DNSSEC(sha256).
// It is comparable; the zero value is not a valid ID (IsZero reports it).
type MachineID struct{ id hardwareID }

// NewMachineID is Rust's `MachineId::new`.
func NewMachineID(source MachineIDSource, hardwareHash [32]byte, ty MachineType) MachineID {
	return MachineID{newHardwareID(ty.IDChar(), source.IDChar(), hardwareHash)}
}

// ParseMachineID is Rust's `MachineId::from_str`.
func ParseMachineID(s string) (MachineID, error) {
	id, err := parseHardwareID(s, machineIDPrefix, "machine", "dhp")
	return MachineID{id}, err
}

func (m MachineID) IsZero() bool            { return m.id.isZero() }
func (m MachineID) Source() MachineIDSource { return sourceFromChar(m.id.source) }

func (m MachineID) MachineType() MachineType {
	t, _ := MachineTypeFromIDChar(m.id.ty)
	return t
}

func (m MachineID) String() string {
	if m.IsZero() {
		return ""
	}
	return m.id.render(machineIDPrefix)
}

func (m MachineID) MarshalText() ([]byte, error) {
	if m.IsZero() {
		return nil, fmt.Errorf("MachineID: zero value cannot be encoded")
	}
	return []byte(m.String()), nil
}

func (m *MachineID) UnmarshalText(b []byte) error {
	id, err := ParseMachineID(string(b))
	if err != nil {
		return err
	}
	*m = id
	return nil
}

// Compare orders IDs as Rust's `Ord` does, which equals string order.
func (m MachineID) Compare(o MachineID) int {
	a, b := m.String(), o.String()
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// SwitchID is "sw100" + type char ('n' = NvLink) + source char + hash.
type SwitchID struct{ id hardwareID }

// ParseSwitchID is Rust's `SwitchId::from_str`.
func ParseSwitchID(s string) (SwitchID, error) {
	id, err := parseHardwareID(s, switchIDPrefix, "switch", "n")
	return SwitchID{id}, err
}

func (s SwitchID) IsZero() bool { return s.id.isZero() }
func (s SwitchID) String() string {
	if s.IsZero() {
		return ""
	}
	return s.id.render(switchIDPrefix)
}
func (s SwitchID) MarshalText() ([]byte, error) {
	if s.IsZero() {
		return nil, fmt.Errorf("SwitchID: zero value cannot be encoded")
	}
	return []byte(s.String()), nil
}
func (s *SwitchID) UnmarshalText(b []byte) error {
	id, err := ParseSwitchID(string(b))
	if err != nil {
		return err
	}
	*s = id
	return nil
}

// PowerShelfID is "ps100" + type char ('r' = Rack, 'h' = Host) + source char
// + hash.
type PowerShelfID struct{ id hardwareID }

// ParsePowerShelfID is Rust's `PowerShelfId::from_str`.
func ParsePowerShelfID(s string) (PowerShelfID, error) {
	id, err := parseHardwareID(s, powerShelfIDPrefix, "power shelf", "rh")
	return PowerShelfID{id}, err
}

func (p PowerShelfID) IsZero() bool { return p.id.isZero() }
func (p PowerShelfID) String() string {
	if p.IsZero() {
		return ""
	}
	return p.id.render(powerShelfIDPrefix)
}
func (p PowerShelfID) MarshalText() ([]byte, error) {
	if p.IsZero() {
		return nil, fmt.Errorf("PowerShelfID: zero value cannot be encoded")
	}
	return []byte(p.String()), nil
}
func (p *PowerShelfID) UnmarshalText(b []byte) error {
	id, err := ParsePowerShelfID(string(b))
	if err != nil {
		return err
	}
	*p = id
	return nil
}

// ErrSerialNA is returned for the placeholder switch serial "NA"
// (Rust `MissingHardwareInfo::Serial`).
var ErrSerialNA = &MissingHardwareInfoError{Kind: MissingSerial}

// SwitchIDFromHardwareInfo is Rust's
// `switch_id::from_hardware_info_with_type` for an NvLink switch identified by
// its product/board/chassis serial. The literal serial "NA" is rejected.
func SwitchIDFromHardwareInfo(serial, vendor, model string) (SwitchID, error) {
	if serial == "NA" {
		return SwitchID{}, ErrSerialNA
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("s%s-b%s-c%s", serial, vendor, model)))
	return SwitchID{newHardwareID('n', 's', hash)}, nil
}

// PowerShelfIDFromHardwareInfo is Rust's
// `power_shelf_id::from_hardware_info_with_type` for a rack power shelf
// identified by its product/board/chassis serial.
func PowerShelfIDFromHardwareInfo(serial, vendor, model string) PowerShelfID {
	hash := sha256.Sum256([]byte(fmt.Sprintf("s%s-b%s-c%s", serial, vendor, model)))
	return PowerShelfID{newHardwareID('r', 's', hash)}
}
