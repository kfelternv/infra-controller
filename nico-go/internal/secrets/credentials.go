package secrets

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/secrets/src/credentials.rs.

// PasswordLen is the length of a generated password and the minimum length
// of an operator-supplied one (Rust: PASSWORD_LEN).
const PasswordLen = 16

const (
	upperChars   = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	lowerChars   = "abcdefghijklmnopqrstuvwxyz"
	numChars     = "0123456789"
	specialChars = "^%$@!~_"
)

// Credentials is Rust's `Credentials::UsernamePassword`, the enum's only
// variant.
type Credentials struct {
	Username string
	Password string
}

// NewCredentials mirrors `Credentials::new`.
func NewCredentials(username, password string) Credentials {
	return Credentials{Username: username, Password: password}
}

// String redacts the password, like Rust's Debug and Display impls.
func (c Credentials) String() string {
	return fmt.Sprintf("UsernamePassword { username: %s, password: \"REDACTED\" }", strconv.Quote(c.Username))
}

// GoString keeps %#v from printing the password.
func (c Credentials) GoString() string { return c.String() }

// appendSerdeString writes s as serde_json writes a string: only `"`, `\` and
// the control characters below 0x20 are escaped.
func appendSerdeString(b *bytes.Buffer, s string) {
	const hexDigits = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == 0x08:
			b.WriteString(`\b`)
		case c == 0x09:
			b.WriteString(`\t`)
		case c == 0x0a:
			b.WriteString(`\n`)
		case c == 0x0c:
			b.WriteString(`\f`)
		case c == 0x0d:
			b.WriteString(`\r`)
		case c < 0x20:
			b.WriteString(`\u00`)
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0xf])
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
}

// MarshalJSON produces exactly what serde_json produces for the Rust enum:
// {"UsernamePassword":{"username":"...","password":"..."}}.
//
// Call it directly (or SerdeJSON) when the bytes must be identical to
// Rust's: json.Marshal re-escapes '<', '>', '&', U+2028 and U+2029 in a
// Marshaler's output, which is the same JSON value but not the same bytes.
func (c Credentials) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"UsernamePassword":{"username":`)
	appendSerdeString(&b, c.Username)
	b.WriteString(`,"password":`)
	appendSerdeString(&b, c.Password)
	b.WriteString(`}}`)
	return b.Bytes(), nil
}

// SerdeJSON returns the bytes serde_json writes for the credential.
func (c Credentials) SerdeJSON() []byte {
	b, _ := c.MarshalJSON()
	return b
}

// UnmarshalJSON accepts what serde accepts for the externally tagged enum: a
// single-key object naming the variant, whose content is the struct as a map
// (unknown fields ignored) or as a two-element sequence.
func (c *Credentials) UnmarshalJSON(data []byte) error {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(data, &outer); err != nil {
		return fmt.Errorf("invalid Credentials: %w", err)
	}
	if len(outer) != 1 {
		return errors.New("invalid Credentials: expected a map with a single key")
	}
	inner, ok := outer["UsernamePassword"]
	if !ok {
		for k := range outer {
			return fmt.Errorf("unknown variant `%s`, expected `UsernamePassword`", k)
		}
	}
	trimmed := bytes.TrimSpace(inner)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var seq []json.RawMessage
		if err := json.Unmarshal(trimmed, &seq); err != nil {
			return fmt.Errorf("invalid Credentials: %w", err)
		}
		if len(seq) != 2 {
			return fmt.Errorf("invalid length %d, expected struct variant Credentials::UsernamePassword with 2 elements", len(seq))
		}
		u, err := jsonString(seq[0])
		if err != nil {
			return err
		}
		p, err := jsonString(seq[1])
		if err != nil {
			return err
		}
		c.Username, c.Password = u, p
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return errors.New("invalid Credentials: expected struct variant Credentials::UsernamePassword")
	}
	rawUser, ok := fields["username"]
	if !ok {
		return errors.New("missing field `username`")
	}
	rawPass, ok := fields["password"]
	if !ok {
		return errors.New("missing field `password`")
	}
	u, err := jsonString(rawUser)
	if err != nil {
		return err
	}
	p, err := jsonString(rawPass)
	if err != nil {
		return err
	}
	c.Username, c.Password = u, p
	return nil
}

// jsonString decodes a JSON value that must be a string (not null).
func jsonString(raw json.RawMessage) (string, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '"' {
		return "", fmt.Errorf("invalid type: %s, expected a string", string(t))
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return "", err
	}
	return s, nil
}

func randIndex(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err)
	}
	return int(v.Int64())
}

// generatePasswordWithCharset mirrors `generate_password_with_charset`:
// PasswordLen characters drawn by picking a class and then a character
// uniformly, then one distinct random position per class overwritten with a
// character of that class.
func generatePasswordWithCharset(charset []string) string {
	password := make([]byte, PasswordLen)
	for i := range password {
		class := charset[randIndex(len(charset))]
		password[i] = class[randIndex(len(class))]
	}
	positions := make([]int, PasswordLen)
	for i := range positions {
		positions[i] = i
	}
	for i := len(positions) - 1; i > 0; i-- {
		j := randIndex(i + 1)
		positions[i], positions[j] = positions[j], positions[i]
	}
	for class, pos := range positions[:len(charset)] {
		chars := charset[class]
		password[pos] = chars[randIndex(len(chars))]
	}
	return string(password)
}

// GeneratePassword mirrors `Credentials::generate_password`.
func GeneratePassword() string {
	return generatePasswordWithCharset([]string{upperChars, lowerChars, numChars, specialChars})
}

// GeneratePasswordNoSpecialChar mirrors
// `Credentials::generate_password_no_special_char`.
func GeneratePasswordNoSpecialChar() string {
	return generatePasswordWithCharset([]string{upperChars, lowerChars, numChars})
}

// PasswordPolicyError mirrors Rust's `PasswordPolicyError`.
type PasswordPolicyError struct {
	// TooShort is true for the TooShort variant; otherwise the error is
	// MissingCharacterClasses.
	TooShort bool
	Min      int
	Actual   int
	Missing  string
}

func (e *PasswordPolicyError) Error() string {
	if e.TooShort {
		return fmt.Sprintf("password too short: %d characters, minimum %d", e.Actual, e.Min)
	}
	return "password is missing required character classes: " + e.Missing
}

func isASCIIPunctuation(c rune) bool {
	return (c >= '!' && c <= '/') || (c >= ':' && c <= '@') || (c >= '[' && c <= '`') || (c >= '{' && c <= '~')
}

// ValidatePasswordStrength mirrors `Credentials::validate_password_strength`.
// The length is measured in bytes, as in Rust.
func ValidatePasswordStrength(password string) error {
	if len(password) < PasswordLen {
		return &PasswordPolicyError{TooShort: true, Min: PasswordLen, Actual: len(password)}
	}
	var upper, lower, digit, punct bool
	for _, c := range password {
		switch {
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= '0' && c <= '9':
			digit = true
		case isASCIIPunctuation(c):
			punct = true
		}
	}
	var missing []string
	if !upper {
		missing = append(missing, "uppercase")
	}
	if !lower {
		missing = append(missing, "lowercase")
	}
	if !digit {
		missing = append(missing, "digit")
	}
	if !punct {
		missing = append(missing, "punctuation")
	}
	if len(missing) > 0 {
		return &PasswordPolicyError{Missing: strings.Join(missing, ", ")}
	}
	return nil
}

// CredentialReader mirrors the Rust trait. A nil *Credentials with a nil
// error is Rust's `Ok(None)`.
type CredentialReader interface {
	GetCredentials(ctx context.Context, key CredentialKey) (*Credentials, error)
}

// CredentialWriter mirrors the Rust trait.
type CredentialWriter interface {
	// GetCredentialsFromWriter reads the value persisted by this writer,
	// bypassing any composite reader precedence or local overrides.
	GetCredentialsFromWriter(ctx context.Context, key CredentialKey) (*Credentials, error)
	// SetCredentials writes, replacing any current value.
	SetCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error
	// CreateCredentials writes only when the key has no value, and fails
	// otherwise.
	CreateCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error
	// DeleteCredentials removes the value; deleting a missing key succeeds.
	DeleteCredentials(ctx context.Context, key CredentialKey) error
}

// CredentialManager mirrors the Rust trait: a reader and a writer.
type CredentialManager interface {
	CredentialReader
	CredentialWriter
}

// UfmCredentialMutationBlocker blocks persistent UFM credential mutations
// while local sources own all UFM credentials, and delegates every other
// writer operation.
type UfmCredentialMutationBlocker struct {
	writer CredentialWriter
}

// NewUfmCredentialMutationBlocker wraps writer.
func NewUfmCredentialMutationBlocker(writer CredentialWriter) *UfmCredentialMutationBlocker {
	return &UfmCredentialMutationBlocker{writer: writer}
}

func ufmMutationAllowed(key CredentialKey) error {
	if k, ok := key.(UfmAuth); ok {
		return &Error{Kind: UfmCredentialMutationBlocked, Fabric: k.Fabric}
	}
	return nil
}

func (b *UfmCredentialMutationBlocker) GetCredentialsFromWriter(ctx context.Context, key CredentialKey) (*Credentials, error) {
	return b.writer.GetCredentialsFromWriter(ctx, key)
}

func (b *UfmCredentialMutationBlocker) SetCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	if err := ufmMutationAllowed(key); err != nil {
		return err
	}
	return b.writer.SetCredentials(ctx, key, credentials)
}

func (b *UfmCredentialMutationBlocker) CreateCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	if err := ufmMutationAllowed(key); err != nil {
		return err
	}
	return b.writer.CreateCredentials(ctx, key, credentials)
}

func (b *UfmCredentialMutationBlocker) DeleteCredentials(ctx context.Context, key CredentialKey) error {
	if err := ufmMutationAllowed(key); err != nil {
		return err
	}
	return b.writer.DeleteCredentials(ctx, key)
}

// BmcSiteWideRootV0CredentialMutationBlocker blocks persistent mutations of
// version 0 of the site-wide BMC root while local sources own it, and
// delegates every other writer operation.
type BmcSiteWideRootV0CredentialMutationBlocker struct {
	writer CredentialWriter
}

// NewBmcSiteWideRootV0CredentialMutationBlocker wraps writer.
func NewBmcSiteWideRootV0CredentialMutationBlocker(writer CredentialWriter) *BmcSiteWideRootV0CredentialMutationBlocker {
	return &BmcSiteWideRootV0CredentialMutationBlocker{writer: writer}
}

// isBmcSiteWideRootV0 matches exactly
// CredentialKey::BmcCredentials { credential_type: BmcCredentialType::SiteWideRoot }.
func isBmcSiteWideRootV0(key CredentialKey) bool {
	k, ok := key.(BmcCredentials)
	if !ok {
		return false
	}
	_, ok = k.CredentialType.(SiteWideRoot)
	return ok
}

func bmcRootV0MutationAllowed(key CredentialKey) error {
	if isBmcSiteWideRootV0(key) {
		return &Error{Kind: BmcSiteWideRootV0CredentialMutationBlocked}
	}
	return nil
}

func (b *BmcSiteWideRootV0CredentialMutationBlocker) GetCredentialsFromWriter(ctx context.Context, key CredentialKey) (*Credentials, error) {
	return b.writer.GetCredentialsFromWriter(ctx, key)
}

func (b *BmcSiteWideRootV0CredentialMutationBlocker) SetCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	if err := bmcRootV0MutationAllowed(key); err != nil {
		return err
	}
	return b.writer.SetCredentials(ctx, key, credentials)
}

func (b *BmcSiteWideRootV0CredentialMutationBlocker) CreateCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	if err := bmcRootV0MutationAllowed(key); err != nil {
		return err
	}
	return b.writer.CreateCredentials(ctx, key, credentials)
}

func (b *BmcSiteWideRootV0CredentialMutationBlocker) DeleteCredentials(ctx context.Context, key CredentialKey) error {
	if err := bmcRootV0MutationAllowed(key); err != nil {
		return err
	}
	return b.writer.DeleteCredentials(ctx, key)
}

// CompositeCredentialManager reads through one reader and writes through one
// writer. Reads do not consult the writer.
type CompositeCredentialManager struct {
	reader CredentialReader
	writer CredentialWriter
}

// NewCompositeCredentialManager mirrors `CompositeCredentialManager::new`.
func NewCompositeCredentialManager(reader CredentialReader, writer CredentialWriter) *CompositeCredentialManager {
	return &CompositeCredentialManager{reader: reader, writer: writer}
}

func (m *CompositeCredentialManager) GetCredentials(ctx context.Context, key CredentialKey) (*Credentials, error) {
	return m.reader.GetCredentials(ctx, key)
}

func (m *CompositeCredentialManager) GetCredentialsFromWriter(ctx context.Context, key CredentialKey) (*Credentials, error) {
	return m.writer.GetCredentialsFromWriter(ctx, key)
}

func (m *CompositeCredentialManager) SetCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	return m.writer.SetCredentials(ctx, key, credentials)
}

func (m *CompositeCredentialManager) CreateCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	return m.writer.CreateCredentials(ctx, key, credentials)
}

func (m *CompositeCredentialManager) DeleteCredentials(ctx context.Context, key CredentialKey) error {
	return m.writer.DeleteCredentials(ctx, key)
}

// NewCredentialManagerFrom mirrors `create_credential_manager_from`: a
// manager from a caller-defined reader chain and writer.
func NewCredentialManagerFrom(writer CredentialWriter, readers []CredentialReader) CredentialManager {
	return NewCompositeCredentialManager(NewChainedCredentialReader(readers), writer)
}

// BMCVendor mirrors `bmc_vendor::BMCVendor`. The value is the Rust variant
// name, which is also its serde form.
type BMCVendor string

const (
	BMCVendorLenovo        BMCVendor = "Lenovo"
	BMCVendorLenovoAMI     BMCVendor = "LenovoAMI"
	BMCVendorGigaComputing BMCVendor = "GigaComputing"
	BMCVendorDell          BMCVendor = "Dell"
	BMCVendorSupermicro    BMCVendor = "Supermicro"
	BMCVendorHpe           BMCVendor = "Hpe"
	BMCVendorNvidia        BMCVendor = "Nvidia"
	BMCVendorLiteon        BMCVendor = "Liteon"
	BMCVendorDelta         BMCVendor = "Delta"
	BMCVendorSushy         BMCVendor = "Sushy"
	BMCVendorUnknown       BMCVendor = "Unknown"
)

// ParseBMCVendorSerde maps a serde variant name to a vendor. The Rust enum
// marks Unknown `#[serde(other)]`, so any other string is Unknown.
func ParseBMCVendorSerde(s string) BMCVendor {
	switch v := BMCVendor(s); v {
	case BMCVendorLenovo, BMCVendorLenovoAMI, BMCVendorGigaComputing, BMCVendorDell,
		BMCVendorSupermicro, BMCVendorHpe, BMCVendorNvidia, BMCVendorLiteon, BMCVendorDelta,
		BMCVendorSushy, BMCVendorUnknown:
		return v
	}
	return BMCVendorUnknown
}

// String is the Rust Display form, used in credential paths.
func (v BMCVendor) String() string {
	switch v {
	case BMCVendorLenovo:
		return "lenovo"
	case BMCVendorLenovoAMI:
		return "lenovoami"
	case BMCVendorGigaComputing:
		return "gigacomputing"
	case BMCVendorDell:
		return "dell"
	case BMCVendorSupermicro:
		return "supermicro"
	case BMCVendorHpe:
		return "hpe"
	case BMCVendorNvidia:
		return "nvidia"
	case BMCVendorLiteon:
		return "liteon"
	case BMCVendorDelta:
		return "delta"
	case BMCVendorSushy:
		return "sushy"
	}
	return "unknown"
}

// DpuModel mirrors `bmc_vendor::DpuModel`. The value is the Rust variant
// name, which is also its serde form.
type DpuModel string

const (
	DpuModelBlueField2 DpuModel = "BlueField2"
	DpuModelBlueField3 DpuModel = "BlueField3"
	DpuModelBlueField4 DpuModel = "BlueField4"
	DpuModelUnknown    DpuModel = "Unknown"
)

// ParseDpuModelSerde maps a serde variant name to a model; any other string
// is Unknown (`#[serde(other)]`).
func ParseDpuModelSerde(s string) DpuModel {
	switch m := DpuModel(s); m {
	case DpuModelBlueField2, DpuModelBlueField3, DpuModelBlueField4, DpuModelUnknown:
		return m
	}
	return DpuModelUnknown
}

// String is the Rust Display form.
func (m DpuModel) String() string {
	switch m {
	case DpuModelBlueField2:
		return "bf2"
	case DpuModelBlueField3:
		return "bf3"
	case DpuModelBlueField4:
		return "bf4"
	}
	return "unknown"
}

// dpuModelVaultSegment mirrors `dpu_model_vault_segment`: Unknown maps to
// "root" for compatibility with the pre-per-model entry.
func dpuModelVaultSegment(m DpuModel) string {
	switch m {
	case DpuModelBlueField2:
		return "bf2"
	case DpuModelBlueField3:
		return "bf3"
	case DpuModelBlueField4:
		return "bf4"
	}
	return "root"
}

// CredentialTypeKind selects the variant of CredentialType.
type CredentialTypeKind int

const (
	CredentialTypeDpuHardwareDefault CredentialTypeKind = iota
	CredentialTypeHostHardwareDefault
	CredentialTypeSiteDefault
)

// CredentialType mirrors Rust's `CredentialType` enum. Model is meaningful
// for DpuHardwareDefault and Vendor for HostHardwareDefault.
type CredentialType struct {
	Kind   CredentialTypeKind
	Model  DpuModel
	Vendor BMCVendor
}

// DpuHardwareDefault is CredentialType::DpuHardwareDefault { model }.
func DpuHardwareDefault(model DpuModel) CredentialType {
	return CredentialType{Kind: CredentialTypeDpuHardwareDefault, Model: model}
}

// HostHardwareDefault is CredentialType::HostHardwareDefault { vendor }.
func HostHardwareDefault(vendor BMCVendor) CredentialType {
	return CredentialType{Kind: CredentialTypeHostHardwareDefault, Vendor: vendor}
}

// SiteDefault is CredentialType::SiteDefault.
func SiteDefault() CredentialType { return CredentialType{Kind: CredentialTypeSiteDefault} }

// BmcCredentialType mirrors Rust's `BmcCredentialType` enum. Its variants are
// the value types SiteWideRoot, SiteWideRootVersioned, BmcRoot,
// DpfBmcRotation, BmcForgeAdmin, SiteWideDpuBmcService and
// SiteWideDpuBmcServiceVersioned; use them as values, not pointers.
type BmcCredentialType interface {
	bmcKeyStr() string
}

// SiteWideRoot is the site-wide BMC root, version 0
// (`machines/bmc/site/root`).
type SiteWideRoot struct{}

// SiteWideRootVersioned is the site-wide BMC root at rotation version N >= 1
// (`machines/bmc/site/root/v{N}`).
type SiteWideRootVersioned struct{ Version uint32 }

// BmcRoot is the root credential of one BMC.
type BmcRoot struct{ BmcMacAddress nettype.MAC }

// DpfBmcRotationCandidate mirrors the Rust enum.
type DpfBmcRotationCandidate int

const (
	DpfBmcRotationPrevious DpfBmcRotationCandidate = iota
	DpfBmcRotationTarget
)

// DpfBmcRotation is a DPF BMC rotation candidate credential.
type DpfBmcRotation struct {
	OperationID [16]byte
	Candidate   DpfBmcRotationCandidate
}

// BmcForgeAdmin is the forge-admin account credential of one BMC.
type BmcForgeAdmin struct{ BmcMacAddress nettype.MAC }

// SiteWideDpuBmcService is the site-wide DPU BMC `service` account password,
// version 0 (`machines/bmc/site/dpu_service`).
type SiteWideDpuBmcService struct{}

// SiteWideDpuBmcServiceVersioned is that password at rotation version N >= 1.
type SiteWideDpuBmcServiceVersioned struct{ Version uint32 }

func (SiteWideRoot) bmcKeyStr() string { return "machines/bmc/site/root" }
func (t SiteWideRootVersioned) bmcKeyStr() string {
	return fmt.Sprintf("machines/bmc/site/root/v%d", t.Version)
}
func (t BmcRoot) bmcKeyStr() string {
	return fmt.Sprintf("machines/bmc/%s/root", t.BmcMacAddress)
}
func (t DpfBmcRotation) bmcKeyStr() string {
	suffix := "previous"
	if t.Candidate == DpfBmcRotationTarget {
		suffix = "target"
	}
	return fmt.Sprintf("machines/bmc/dpf-rotation/%s/%s", hex.EncodeToString(t.OperationID[:]), suffix)
}
func (t BmcForgeAdmin) bmcKeyStr() string {
	return fmt.Sprintf("machines/bmc/%s/forge-admin-account", t.BmcMacAddress)
}
func (SiteWideDpuBmcService) bmcKeyStr() string { return "machines/bmc/site/dpu_service" }
func (t SiteWideDpuBmcServiceVersioned) bmcKeyStr() string {
	return fmt.Sprintf("machines/bmc/site/dpu_service/v%d", t.Version)
}

// SiteWideRootForVersion mirrors `BmcCredentialType::site_wide_root`:
// version 0 is the unversioned path, later versions are version-addressed.
func SiteWideRootForVersion(version uint32) BmcCredentialType {
	if version == 0 {
		return SiteWideRoot{}
	}
	return SiteWideRootVersioned{Version: version}
}

// SiteWideDpuBmcServiceForVersion mirrors
// `BmcCredentialType::site_wide_dpu_bmc_service`.
func SiteWideDpuBmcServiceForVersion(version uint32) BmcCredentialType {
	if version == 0 {
		return SiteWideDpuBmcService{}
	}
	return SiteWideDpuBmcServiceVersioned{Version: version}
}

// NicLockdownIkmSiteWide mirrors `NicLockdownIkm::SiteWide { version }`, the
// enum's only variant.
type NicLockdownIkmSiteWide struct{ Version uint32 }

// BgpCredentialType mirrors the Rust enum.
type BgpCredentialType int

// BgpSiteWideLeafPassword is the enum's only variant.
const BgpSiteWideLeafPassword BgpCredentialType = 0

// MqttCredentialType mirrors the Rust enum. The value is the Rust variant
// name, which is also its serialized form.
type MqttCredentialType string

const (
	MqttDpa                 MqttCredentialType = "Dpa"
	MqttDsxExchangeEventBus MqttCredentialType = "DsxExchangeEventBus"
	MqttDsxExchangeConsumer MqttCredentialType = "DsxExchangeConsumer"
)

// ParseMqttCredentialType accepts a variant name in any ASCII letter case,
// like the Rust Deserialize impl, and rejects anything else with serde's
// unknown-variant message.
func ParseMqttCredentialType(s string) (MqttCredentialType, error) {
	for _, v := range []MqttCredentialType{MqttDpa, MqttDsxExchangeEventBus, MqttDsxExchangeConsumer} {
		if asciiEqualFold(s, string(v)) {
			return v, nil
		}
	}
	return "", fmt.Errorf("unknown variant `%s`, expected one of `Dpa`, `DsxExchangeEventBus`, `DsxExchangeConsumer`", s)
}

// asciiEqualFold mirrors Rust's `eq_ignore_ascii_case` (strings.EqualFold
// would also fold non-ASCII letters).
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// MarshalJSON keeps the PascalCase name stored records use.
func (t MqttCredentialType) MarshalJSON() ([]byte, error) { return json.Marshal(string(t)) }

// UnmarshalJSON accepts any letter case.
func (t *MqttCredentialType) UnmarshalJSON(data []byte) error {
	s, err := jsonString(data)
	if err != nil {
		return err
	}
	v, err := ParseMqttCredentialType(s)
	if err != nil {
		return err
	}
	*t = v
	return nil
}

// CredentialKey mirrors Rust's `CredentialKey` enum. Its variants are the
// value types DpuSsh, DpuHbn, DpuRedfish, Bgp, HostRedfish, UfmAuth, DpuUefi,
// HostUefi, BmcCredentials, NicLockdownIkm, HostUefiSiteVersioned,
// DpuUefiSiteVersioned, ExtensionService, NmxM, SwitchNvosAdmin,
// SwitchNvosSiteAdmin, MqttAuth, MachineIdentityEncryptionKey,
// RackMaintenanceAccessToken, FirmwareArtifactAccessToken and
// ContainerRegistry; use them as values, not pointers.
type CredentialKey interface {
	// ToKeyStr is the storage path of the credential, identical to Rust's
	// `to_key_str`. Like Rust, it panics for the credential-type
	// combinations Rust treats as unreachable or unsupported.
	ToKeyStr() string
	// Prefix is the category the key belongs to.
	Prefix() CredentialPrefix
}

// DpuSsh is CredentialKey::DpuSsh. MachineID is the machine id in its
// display form ("fm100d...").
type DpuSsh struct{ MachineID string }

// DpuHbn is CredentialKey::DpuHbn.
type DpuHbn struct{ MachineID string }

// DpuRedfish is CredentialKey::DpuRedfish.
type DpuRedfish struct{ CredentialType CredentialType }

// Bgp is CredentialKey::Bgp.
type Bgp struct{ CredentialType BgpCredentialType }

// HostRedfish is CredentialKey::HostRedfish.
type HostRedfish struct{ CredentialType CredentialType }

// UfmAuth is CredentialKey::UfmAuth.
type UfmAuth struct{ Fabric string }

// DpuUefi is CredentialKey::DpuUefi.
type DpuUefi struct{ CredentialType CredentialType }

// HostUefi is CredentialKey::HostUefi.
type HostUefi struct{ CredentialType CredentialType }

// BmcCredentials is CredentialKey::BmcCredentials.
type BmcCredentials struct{ CredentialType BmcCredentialType }

// NicLockdownIkm is CredentialKey::NicLockdownIkm.
type NicLockdownIkm struct{ CredentialType NicLockdownIkmSiteWide }

// HostUefiSiteVersioned is the site-wide host UEFI credential at rotation
// version N >= 1.
type HostUefiSiteVersioned struct{ Version uint32 }

// DpuUefiSiteVersioned is the site-wide DPU UEFI credential at rotation
// version N >= 1.
type DpuUefiSiteVersioned struct{ Version uint32 }

// ExtensionService is CredentialKey::ExtensionService.
type ExtensionService struct {
	ServiceID string
	Version   string
}

// NmxM is CredentialKey::NmxM.
type NmxM struct{ NmxmID string }

// SwitchNvosAdmin is CredentialKey::SwitchNvosAdmin.
type SwitchNvosAdmin struct{ BmcMacAddress nettype.MAC }

// SwitchNvosSiteAdmin is the versioned site-wide NVOS rotation target.
type SwitchNvosSiteAdmin struct{ Version uint32 }

// MqttAuth is CredentialKey::MqttAuth.
type MqttAuth struct{ CredentialType MqttCredentialType }

// MachineIdentityEncryptionKey is a machine identity encryption key by id.
// It reads as Credentials{Username: key id, Password: secret}.
type MachineIdentityEncryptionKey struct{ KeyID string }

// RackMaintenanceAccessToken is CredentialKey::RackMaintenanceAccessToken.
// RackID is the rack id in its display form.
type RackMaintenanceAccessToken struct{ RackID string }

// FirmwareArtifactAccessToken is a firmware artifact access token addressed
// by an operator-defined name, encoded as one path segment.
type FirmwareArtifactAccessToken struct{ Name string }

// ContainerRegistry is CredentialKey::ContainerRegistry.
type ContainerRegistry struct{ Registry string }

// HostUefiSiteDefault mirrors `CredentialKey::host_uefi_site_default`.
func HostUefiSiteDefault(version uint32) CredentialKey {
	if version == 0 {
		return HostUefi{CredentialType: SiteDefault()}
	}
	return HostUefiSiteVersioned{Version: version}
}

// DpuUefiSiteDefault mirrors `CredentialKey::dpu_uefi_site_default`.
func DpuUefiSiteDefault(version uint32) CredentialKey {
	if version == 0 {
		return DpuUefi{CredentialType: SiteDefault()}
	}
	return DpuUefiSiteVersioned{Version: version}
}

// SwitchNvosSiteAdminForVersion mirrors `CredentialKey::switch_nvos_site_admin`.
func SwitchNvosSiteAdminForVersion(version uint32) CredentialKey {
	return SwitchNvosSiteAdmin{Version: version}
}

// RequiredSiteDefaultCredentialKeys mirrors
// REQUIRED_SITE_DEFAULT_CREDENTIAL_KEYS.
func RequiredSiteDefaultCredentialKeys() []CredentialKey {
	return []CredentialKey{
		BmcCredentials{CredentialType: SiteWideRoot{}},
		DpuUefi{CredentialType: SiteDefault()},
		HostUefi{CredentialType: SiteDefault()},
	}
}

func (k DpuSsh) ToKeyStr() string { return "machines/" + k.MachineID + "/dpu-ssh" }
func (k DpuHbn) ToKeyStr() string { return "machines/" + k.MachineID + "/dpu-hbn" }

func (k DpuRedfish) ToKeyStr() string {
	switch k.CredentialType.Kind {
	case CredentialTypeDpuHardwareDefault:
		return "machines/all_dpus/factory_default/bmc-metadata-items/" + dpuModelVaultSegment(k.CredentialType.Model)
	case CredentialTypeSiteDefault:
		return "machines/all_dpus/site_default/bmc-metadata-items/root"
	}
	panic("internal error: entered unreachable code: DpuRedfish / HostHardwareDefault is an invalid credential combination")
}

func (k HostRedfish) ToKeyStr() string {
	switch k.CredentialType.Kind {
	case CredentialTypeHostHardwareDefault:
		return "machines/all_hosts/factory_default/bmc-metadata-items/" + k.CredentialType.Vendor.String()
	case CredentialTypeSiteDefault:
		return "machines/all_hosts/site_default/bmc-metadata-items/root"
	}
	panic("internal error: entered unreachable code: HostRedfish / DpuHardwareDefault is an invalid credential combination")
}

func (k UfmAuth) ToKeyStr() string { return "ufm/" + k.Fabric + "/auth" }

func (k DpuUefi) ToKeyStr() string {
	switch k.CredentialType.Kind {
	case CredentialTypeDpuHardwareDefault:
		return "machines/all_dpus/factory_default/uefi-metadata-items/auth"
	case CredentialTypeSiteDefault:
		return "machines/all_dpus/site_default/uefi-metadata-items/auth"
	}
	panic("Not supported credential key")
}

func (k HostUefi) ToKeyStr() string {
	if k.CredentialType.Kind == CredentialTypeSiteDefault {
		return "machines/all_hosts/site_default/uefi-metadata-items/auth"
	}
	panic("Not supported credential key")
}

func (k BmcCredentials) ToKeyStr() string { return k.CredentialType.bmcKeyStr() }

func (k NicLockdownIkm) ToKeyStr() string {
	return fmt.Sprintf("machines/nic_lockdown_ikm/site/root/v%d", k.CredentialType.Version)
}

func (k HostUefiSiteVersioned) ToKeyStr() string {
	return fmt.Sprintf("machines/all_hosts/site_default/uefi-metadata-items/auth/v%d", k.Version)
}

func (k DpuUefiSiteVersioned) ToKeyStr() string {
	return fmt.Sprintf("machines/all_dpus/site_default/uefi-metadata-items/auth/v%d", k.Version)
}

func (k ExtensionService) ToKeyStr() string {
	return "machines/extension-services/" + k.ServiceID + "/versions/" + k.Version + "/credential"
}

func (k NmxM) ToKeyStr() string { return "nmxm/" + k.NmxmID + "/auth" }

func (k SwitchNvosAdmin) ToKeyStr() string {
	return fmt.Sprintf("switch_nvos/%s/admin", k.BmcMacAddress)
}

func (k SwitchNvosSiteAdmin) ToKeyStr() string {
	return fmt.Sprintf("switch_nvos/site/admin/v%d", k.Version)
}

func (k MqttAuth) ToKeyStr() string {
	switch k.CredentialType {
	case MqttDpa:
		return "mqtt/dpa/auth"
	case MqttDsxExchangeEventBus:
		return "mqtt/dsx-exchange-event-bus/auth"
	case MqttDsxExchangeConsumer:
		return "mqtt/dsx-exchange-consumer/auth"
	}
	panic(fmt.Sprintf("invalid MqttCredentialType %q", string(k.CredentialType)))
}

func (k MachineIdentityEncryptionKey) ToKeyStr() string {
	return "machine_identity/encryption_keys/" + k.KeyID
}

func (k Bgp) ToKeyStr() string { return "bgp/leaf/site/auth" }

func (k RackMaintenanceAccessToken) ToKeyStr() string {
	return "racks/" + k.RackID + "/maintenance/access-token"
}

func (k FirmwareArtifactAccessToken) ToKeyStr() string {
	return "firmware_artifacts/" + base64.RawURLEncoding.EncodeToString([]byte(k.Name)) + "/access-token"
}

func (k ContainerRegistry) ToKeyStr() string {
	return "container_registries/" + k.Registry + "/auth"
}

// CredentialPrefix identifies a category of credentials by their shared path
// prefix.
type CredentialPrefix int

const (
	PrefixDpuSsh CredentialPrefix = iota
	PrefixDpuHbn
	PrefixDpuRedfish
	PrefixBgp
	PrefixHostRedfish
	PrefixUfmAuth
	PrefixDpuUefi
	PrefixHostUefi
	PrefixBmcCredentials
	PrefixNicLockdownIkm
	PrefixExtensionService
	PrefixNmxM
	PrefixSwitchNvosAdmin
	PrefixMqttAuth
	PrefixMachineIdentityEncryptionKey
	PrefixRackMaintenanceAccessToken
	PrefixFirmwareArtifactAccessToken
	PrefixContainerRegistry
)

// AsStr returns the serialized credential-store key prefix of the category.
func (p CredentialPrefix) AsStr() string {
	switch p {
	case PrefixDpuSsh, PrefixDpuHbn:
		return "machines/"
	case PrefixDpuRedfish, PrefixDpuUefi:
		return "machines/all_dpus/"
	case PrefixBgp:
		return "bgp/"
	case PrefixHostRedfish, PrefixHostUefi:
		return "machines/all_hosts/"
	case PrefixUfmAuth:
		return "ufm/"
	case PrefixBmcCredentials:
		return "machines/bmc/"
	case PrefixNicLockdownIkm:
		return "machines/nic_lockdown_ikm/"
	case PrefixExtensionService:
		return "machines/extension-services/"
	case PrefixNmxM:
		return "nmxm/"
	case PrefixSwitchNvosAdmin:
		return "switch_nvos/"
	case PrefixMqttAuth:
		return "mqtt/"
	case PrefixMachineIdentityEncryptionKey:
		return "machine_identity/"
	case PrefixRackMaintenanceAccessToken:
		return "racks/"
	case PrefixFirmwareArtifactAccessToken:
		return "firmware_artifacts/"
	case PrefixContainerRegistry:
		return "container_registries/"
	}
	panic("invalid CredentialPrefix")
}

// AllCredentialPrefixes returns every prefix variant.
func AllCredentialPrefixes() []CredentialPrefix {
	return []CredentialPrefix{
		PrefixDpuSsh, PrefixDpuHbn, PrefixDpuRedfish, PrefixBgp, PrefixHostRedfish, PrefixUfmAuth,
		PrefixDpuUefi, PrefixHostUefi, PrefixBmcCredentials, PrefixNicLockdownIkm,
		PrefixExtensionService, PrefixNmxM, PrefixSwitchNvosAdmin, PrefixMqttAuth,
		PrefixMachineIdentityEncryptionKey, PrefixRackMaintenanceAccessToken,
		PrefixFirmwareArtifactAccessToken, PrefixContainerRegistry,
	}
}

func (DpuSsh) Prefix() CredentialPrefix                { return PrefixDpuSsh }
func (DpuHbn) Prefix() CredentialPrefix                { return PrefixDpuHbn }
func (DpuRedfish) Prefix() CredentialPrefix            { return PrefixDpuRedfish }
func (Bgp) Prefix() CredentialPrefix                   { return PrefixBgp }
func (HostRedfish) Prefix() CredentialPrefix           { return PrefixHostRedfish }
func (UfmAuth) Prefix() CredentialPrefix               { return PrefixUfmAuth }
func (DpuUefi) Prefix() CredentialPrefix               { return PrefixDpuUefi }
func (HostUefi) Prefix() CredentialPrefix              { return PrefixHostUefi }
func (BmcCredentials) Prefix() CredentialPrefix        { return PrefixBmcCredentials }
func (NicLockdownIkm) Prefix() CredentialPrefix        { return PrefixNicLockdownIkm }
func (HostUefiSiteVersioned) Prefix() CredentialPrefix { return PrefixHostUefi }
func (DpuUefiSiteVersioned) Prefix() CredentialPrefix  { return PrefixDpuUefi }
func (ExtensionService) Prefix() CredentialPrefix      { return PrefixExtensionService }
func (NmxM) Prefix() CredentialPrefix                  { return PrefixNmxM }
func (SwitchNvosAdmin) Prefix() CredentialPrefix       { return PrefixSwitchNvosAdmin }
func (SwitchNvosSiteAdmin) Prefix() CredentialPrefix   { return PrefixSwitchNvosAdmin }
func (MqttAuth) Prefix() CredentialPrefix              { return PrefixMqttAuth }
func (MachineIdentityEncryptionKey) Prefix() CredentialPrefix {
	return PrefixMachineIdentityEncryptionKey
}
func (RackMaintenanceAccessToken) Prefix() CredentialPrefix {
	return PrefixRackMaintenanceAccessToken
}
func (FirmwareArtifactAccessToken) Prefix() CredentialPrefix {
	return PrefixFirmwareArtifactAccessToken
}
func (ContainerRegistry) Prefix() CredentialPrefix { return PrefixContainerRegistry }
