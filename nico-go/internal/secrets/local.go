package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Port of crates/secrets/src/local_credentials: the credential snapshot
// schema shared by the environment and file sources, the environment reader
// (figment `Env::prefixed(..).split("__")`), and the watched credential
// file.

// UsernamePassword is the flat username/password form used in env vars and
// credential files.
type UsernamePassword struct {
	Username string
	Password string
}

func (u UsernamePassword) credentials() *Credentials {
	return &Credentials{Username: u.Username, Password: u.Password}
}

// String redacts the password.
func (u UsernamePassword) String() string {
	return fmt.Sprintf("UsernamePassword { username: %s, password: \"REDACTED\" }", strconv.Quote(u.Username))
}

// GoString keeps %#v from printing the password.
func (u UsernamePassword) GoString() string { return u.String() }

// MachineIdentityConfig holds machine identity encryption keys: key id to
// base64-encoded 32-byte AES key material.
type MachineIdentityConfig struct {
	EncryptionKeys map[string]string
}

// CredentialSnapshot is one complete set of locally supplied credentials.
type CredentialSnapshot struct {
	// DpuRedfishFactoryDefault is the legacy single DPU BMC factory default,
	// the catch-all when no per-model entry exists.
	DpuRedfishFactoryDefault *UsernamePassword
	// DpuRedfishFactoryDefaultByModel takes precedence over
	// DpuRedfishFactoryDefault.
	DpuRedfishFactoryDefaultByModel   map[DpuModel]UsernamePassword
	DpuRedfishSiteDefault             *UsernamePassword
	HostRedfishFactoryDefaultByVendor map[BMCVendor]UsernamePassword
	HostRedfishSiteDefault            *UsernamePassword
	UfmAuthByFabric                   map[string]UsernamePassword
	DpuUefiFactoryDefault             *UsernamePassword
	DpuUefiSiteDefault                *UsernamePassword
	HostUefiSiteDefault               *UsernamePassword
	NmxmAuthByID                      map[string]UsernamePassword
	MqttAuthByCredentialType          map[MqttCredentialType]UsernamePassword
	MachineIdentity                   *MachineIdentityConfig
	BmcSiteWideRoot                   *UsernamePassword
}

func optCreds(u *UsernamePassword) *Credentials {
	if u == nil {
		return nil
	}
	return u.credentials()
}

// Lookup mirrors `CredentialSnapshot::get_credentials`.
func (s *CredentialSnapshot) Lookup(key CredentialKey) *Credentials {
	switch k := key.(type) {
	case DpuRedfish:
		switch k.CredentialType.Kind {
		case CredentialTypeDpuHardwareDefault:
			if u, ok := s.DpuRedfishFactoryDefaultByModel[k.CredentialType.Model]; ok {
				return u.credentials()
			}
			return optCreds(s.DpuRedfishFactoryDefault)
		case CredentialTypeSiteDefault:
			return optCreds(s.DpuRedfishSiteDefault)
		}
		return nil
	case HostRedfish:
		switch k.CredentialType.Kind {
		case CredentialTypeHostHardwareDefault:
			if u, ok := s.HostRedfishFactoryDefaultByVendor[k.CredentialType.Vendor]; ok {
				return u.credentials()
			}
			return nil
		case CredentialTypeSiteDefault:
			return optCreds(s.HostRedfishSiteDefault)
		}
		return nil
	case UfmAuth:
		if u, ok := s.UfmAuthByFabric[k.Fabric]; ok {
			return u.credentials()
		}
		return nil
	case DpuUefi:
		switch k.CredentialType.Kind {
		case CredentialTypeDpuHardwareDefault:
			return optCreds(s.DpuUefiFactoryDefault)
		case CredentialTypeSiteDefault:
			return optCreds(s.DpuUefiSiteDefault)
		}
		return nil
	case HostUefi:
		if k.CredentialType.Kind == CredentialTypeSiteDefault {
			return optCreds(s.HostUefiSiteDefault)
		}
		return nil
	case NmxM:
		if u, ok := s.NmxmAuthByID[k.NmxmID]; ok {
			return u.credentials()
		}
		return nil
	case MqttAuth:
		if u, ok := s.MqttAuthByCredentialType[k.CredentialType]; ok {
			return u.credentials()
		}
		return nil
	case MachineIdentityEncryptionKey:
		if s.MachineIdentity == nil {
			return nil
		}
		if secret, ok := s.MachineIdentity.EncryptionKeys[k.KeyID]; ok {
			return &Credentials{Username: k.KeyID, Password: secret}
		}
		return nil
	case BmcCredentials:
		if _, ok := k.CredentialType.(SiteWideRoot); ok {
			return optCreds(s.BmcSiteWideRoot)
		}
		return nil
	}
	return nil
}

// GetCredentials makes a snapshot a CredentialReader.
func (s *CredentialSnapshot) GetCredentials(_ context.Context, key CredentialKey) (*Credentials, error) {
	return s.Lookup(key), nil
}

// ---- JSON form (serde derive with #[serde(default)]) ----

type orderedField struct {
	key   string
	value json.RawMessage
}

// decodeOrderedObject decodes a JSON object keeping the document order of
// its members, so that map entries whose keys collapse to the same enum
// value resolve last-wins like serde's HashMap insertion.
func decodeOrderedObject(raw json.RawMessage, what string) ([]orderedField, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("invalid type, expected %s", what)
	}
	var fields []orderedField
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("invalid key in %s", what)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		fields = append(fields, orderedField{key: key, value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing characters")
	}
	return fields, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeUsernamePasswordJSON(raw json.RawMessage) (UsernamePassword, error) {
	var up UsernamePassword
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && t[0] == '[' {
		var seq []json.RawMessage
		if err := json.Unmarshal(t, &seq); err != nil {
			return up, err
		}
		if len(seq) != 2 {
			return up, fmt.Errorf("invalid length %d, expected struct UsernamePassword with 2 elements", len(seq))
		}
		u, err := jsonString(seq[0])
		if err != nil {
			return up, err
		}
		p, err := jsonString(seq[1])
		if err != nil {
			return up, err
		}
		return UsernamePassword{Username: u, Password: p}, nil
	}
	fields, err := decodeOrderedObject(t, "struct UsernamePassword")
	if err != nil {
		return up, err
	}
	var haveUser, havePass bool
	for _, f := range fields {
		switch f.key {
		case "username":
			if haveUser {
				return up, errors.New("duplicate field `username`")
			}
			if up.Username, err = jsonString(f.value); err != nil {
				return up, err
			}
			haveUser = true
		case "password":
			if havePass {
				return up, errors.New("duplicate field `password`")
			}
			if up.Password, err = jsonString(f.value); err != nil {
				return up, err
			}
			havePass = true
		}
	}
	if !haveUser {
		return up, errors.New("missing field `username`")
	}
	if !havePass {
		return up, errors.New("missing field `password`")
	}
	return up, nil
}

func decodeOptUsernamePasswordJSON(raw json.RawMessage) (*UsernamePassword, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	up, err := decodeUsernamePasswordJSON(raw)
	if err != nil {
		return nil, err
	}
	return &up, nil
}

func decodeUsernamePasswordMapJSON[K comparable](raw json.RawMessage, parseKey func(string) (K, error)) (map[K]UsernamePassword, error) {
	fields, err := decodeOrderedObject(raw, "a map")
	if err != nil {
		return nil, err
	}
	out := make(map[K]UsernamePassword, len(fields))
	for _, f := range fields {
		k, err := parseKey(f.key)
		if err != nil {
			return nil, err
		}
		up, err := decodeUsernamePasswordJSON(f.value)
		if err != nil {
			return nil, err
		}
		out[k] = up
	}
	return out, nil
}

func parseStringKey(s string) (string, error) { return s, nil }

func parseDpuModelKey(s string) (DpuModel, error) { return ParseDpuModelSerde(s), nil }

func parseBMCVendorKey(s string) (BMCVendor, error) { return ParseBMCVendorSerde(s), nil }

// UnmarshalJSON decodes the snapshot the way serde does for the Rust struct:
// every field is optional, unknown fields are ignored, and a repeated field
// is an error.
func (s *CredentialSnapshot) UnmarshalJSON(data []byte) error {
	fields, err := decodeOrderedObject(data, "struct CredentialSnapshot")
	if err != nil {
		return err
	}
	var out CredentialSnapshot
	seen := map[string]bool{}
	for _, f := range fields {
		var ferr error
		known := true
		switch f.key {
		case "dpu_redfish_factory_default":
			out.DpuRedfishFactoryDefault, ferr = decodeOptUsernamePasswordJSON(f.value)
		case "dpu_redfish_factory_default_by_model":
			out.DpuRedfishFactoryDefaultByModel, ferr = decodeUsernamePasswordMapJSON(f.value, parseDpuModelKey)
		case "dpu_redfish_site_default":
			out.DpuRedfishSiteDefault, ferr = decodeOptUsernamePasswordJSON(f.value)
		case "host_redfish_factory_default_by_vendor":
			out.HostRedfishFactoryDefaultByVendor, ferr = decodeUsernamePasswordMapJSON(f.value, parseBMCVendorKey)
		case "host_redfish_site_default":
			out.HostRedfishSiteDefault, ferr = decodeOptUsernamePasswordJSON(f.value)
		case "ufm_auth_by_fabric":
			out.UfmAuthByFabric, ferr = decodeUsernamePasswordMapJSON(f.value, parseStringKey)
		case "dpu_uefi_factory_default":
			out.DpuUefiFactoryDefault, ferr = decodeOptUsernamePasswordJSON(f.value)
		case "dpu_uefi_site_default":
			out.DpuUefiSiteDefault, ferr = decodeOptUsernamePasswordJSON(f.value)
		case "host_uefi_site_default":
			out.HostUefiSiteDefault, ferr = decodeOptUsernamePasswordJSON(f.value)
		case "nmxm_auth_by_id":
			out.NmxmAuthByID, ferr = decodeUsernamePasswordMapJSON(f.value, parseStringKey)
		case "mqtt_auth_by_credential_type":
			out.MqttAuthByCredentialType, ferr = decodeUsernamePasswordMapJSON(f.value, ParseMqttCredentialType)
		case "machine_identity":
			out.MachineIdentity, ferr = decodeMachineIdentityJSON(f.value)
		case "bmc_site_wide_root":
			out.BmcSiteWideRoot, ferr = decodeOptUsernamePasswordJSON(f.value)
		default:
			known = false
		}
		if ferr != nil {
			return fmt.Errorf("%s: %w", f.key, ferr)
		}
		if known {
			if seen[f.key] {
				return fmt.Errorf("duplicate field `%s`", f.key)
			}
			seen[f.key] = true
		}
	}
	*s = out
	return nil
}

func decodeMachineIdentityJSON(raw json.RawMessage) (*MachineIdentityConfig, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	fields, err := decodeOrderedObject(raw, "struct MachineIdentityConfig")
	if err != nil {
		return nil, err
	}
	cfg := &MachineIdentityConfig{EncryptionKeys: map[string]string{}}
	seen := false
	for _, f := range fields {
		if f.key != "encryption_keys" {
			continue
		}
		if seen {
			return nil, errors.New("duplicate field `encryption_keys`")
		}
		seen = true
		entries, err := decodeOrderedObject(f.value, "a map")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			v, err := jsonString(e.value)
			if err != nil {
				return nil, err
			}
			cfg.EncryptionKeys[e.key] = v
		}
	}
	return cfg, nil
}

// ---- Environment source ----

const defaultEnvPrefix = "CARBIDE_STATIC_CREDENTIAL_"

// EnvCredentialsConfig mirrors the Rust struct. A nil field falls back to
// the process environment and then to the default.
type EnvCredentialsConfig struct {
	Enabled *bool
	Prefix  *string
}

// rustParseBool mirrors `str::parse::<bool>()`: exactly "true" or "false".
func rustParseBool(s string) (bool, bool) {
	switch s {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// IsEnabled mirrors `EnvCredentialsConfig::enabled`: the config value, else
// CARBIDE_CREDENTIALS_ENV_ENABLED, else false.
func (c EnvCredentialsConfig) IsEnabled() bool {
	if c.Enabled != nil {
		return *c.Enabled
	}
	if v, ok := os.LookupEnv("CARBIDE_CREDENTIALS_ENV_ENABLED"); ok {
		if b, ok := rustParseBool(v); ok {
			return b
		}
	}
	return false
}

// EnvPrefix mirrors `EnvCredentialsConfig::prefix`: the config value, else
// CARBIDE_CREDENTIALS_ENV_PREFIX, else "CARBIDE_STATIC_CREDENTIAL_".
func (c EnvCredentialsConfig) EnvPrefix() string {
	if c.Prefix != nil {
		return *c.Prefix
	}
	if v, ok := os.LookupEnv("CARBIDE_CREDENTIALS_ENV_PREFIX"); ok {
		return v
	}
	return defaultEnvPrefix
}

// EnvCredentials is a snapshot of the static credentials in the process
// environment, taken when it is constructed.
type EnvCredentials struct {
	snapshot CredentialSnapshot
}

// NewEnvCredentials mirrors `EnvCredentials::new`. Variables are named
// <prefix>__<FIELD>[__<KEY>]__USERNAME / __PASSWORD, for example
// CARBIDE_STATIC_CREDENTIAL__BMC_SITE_WIDE_ROOT__PASSWORD.
func NewEnvCredentials(config EnvCredentialsConfig) (*EnvCredentials, error) {
	envPrefix := strings.TrimRight(config.EnvPrefix(), "_") + "__"
	snapshot, err := snapshotFromEnviron(envPrefix, os.Environ())
	if err != nil {
		return nil, generic(fmt.Errorf("invalid static credentials from env prefix %s: %w", envPrefix, err))
	}
	return &EnvCredentials{snapshot: snapshot}, nil
}

func (e *EnvCredentials) GetCredentials(_ context.Context, key CredentialKey) (*Credentials, error) {
	return e.snapshot.Lookup(key), nil
}

type envValueKind int

const (
	envString envValueKind = iota
	envBool
	envNum
	envStructured
)

// envValue is the outcome of figment's `Value::from_str` on one variable.
type envValue struct {
	kind envValueKind
	str  string
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\x0c' || c == '\r'
}

func trimASCIIWhitespaceLeft(s string) string {
	for len(s) > 0 && isASCIIWhitespace(s[0]) {
		s = s[1:]
	}
	return s
}

func onlyASCIIWhitespace(s string) bool { return trimASCIIWhitespaceLeft(s) == "" }

var (
	rustFloatRe = regexp.MustCompile(`^[+-]?(?:(?i:inf|infinity|nan)|(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)$`)
	rustUintRe  = regexp.MustCompile(`^\+?[0-9]+$`)
	rustIntRe   = regexp.MustCompile(`^[+-]?[0-9]+$`)
)

// figmentUnescape mirrors figment's `value::escape::escape`.
func figmentUnescape(s string) (string, bool) {
	var out strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if ch != '\\' {
			if ch == '\t' || (ch >= 0x20 && ch != 0x7f) {
				out.WriteRune(ch)
				continue
			}
			return "", false
		}
		i++
		if i >= len(runes) {
			return "", false
		}
		switch runes[i] {
		case '"':
			out.WriteByte('"')
		case '\\':
			out.WriteByte('\\')
		case 'b':
			out.WriteByte(0x08)
		case 'f':
			out.WriteByte(0x0c)
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'u', 'U':
			n := 4
			if runes[i] == 'U' {
				n = 8
			}
			if i+n >= len(runes) {
				return "", false
			}
			digits := string(runes[i+1 : i+1+n])
			for _, d := range digits {
				if !strings.ContainsRune("0123456789abcdefABCDEF", d) {
					return "", false
				}
			}
			v, err := strconv.ParseUint(digits, 16, 32)
			if err != nil || v > 0x10ffff || (v >= 0xd800 && v <= 0xdfff) {
				return "", false
			}
			out.WriteRune(rune(v))
			i += n
		default:
			return "", false
		}
	}
	return out.String(), true
}

// parseFigmentValue mirrors figment's environment value parser
// (`figment::value::parse`): booleans, numbers, quoted strings and quoted
// characters are typed; anything that does not parse completely is the raw
// string. Arrays and dicts are reported as envStructured without being
// parsed.
func parseFigmentValue(raw string) envValue {
	fallback := envValue{kind: envString, str: raw}
	s := trimASCIIWhitespaceLeft(raw)
	switch {
	case strings.HasPrefix(s, "true"):
		if onlyASCIIWhitespace(s[len("true"):]) {
			return envValue{kind: envBool, str: "true"}
		}
		return fallback
	case strings.HasPrefix(s, "false"):
		if onlyASCIIWhitespace(s[len("false"):]) {
			return envValue{kind: envBool, str: "false"}
		}
		return fallback
	case strings.HasPrefix(s, "{"), strings.HasPrefix(s, "["):
		return envValue{kind: envStructured, str: raw}
	case strings.HasPrefix(s, `"`):
		// `"` then characters up to the first unescaped `"`, then `"`.
		body := s[1:]
		end := -1
		escaped := false
		for i := 0; i < len(body); i++ {
			if escaped {
				escaped = false
				continue
			}
			if body[i] == '\\' {
				escaped = true
				continue
			}
			if body[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 || !onlyASCIIWhitespace(body[end+1:]) {
			return fallback
		}
		unescaped, ok := figmentUnescape(body[:end])
		if !ok {
			return fallback
		}
		return envValue{kind: envString, str: unescaped}
	case strings.HasPrefix(s, "'"):
		// `'`, any one character, `'`.
		rest := s[1:]
		if rest == "" {
			return fallback
		}
		r, size := utf8.DecodeRuneInString(rest)
		if r == utf8.RuneError && size <= 1 {
			return fallback
		}
		rest = rest[size:]
		if !strings.HasPrefix(rest, "'") || !onlyASCIIWhitespace(rest[1:]) {
			return fallback
		}
		return envValue{kind: envString, str: string(r)}
	}
	if strings.ContainsAny(s, ",{}[]") {
		// A separator stops the scalar and leaves input unparsed.
		return fallback
	}
	value := strings.TrimSpace(s)
	if strings.Contains(value, ".") && rustFloatRe.MatchString(value) {
		return envValue{kind: envNum, str: value}
	}
	if rustUintRe.MatchString(value) {
		if _, err := strconv.ParseUint(strings.TrimPrefix(value, "+"), 10, 64); err == nil {
			return envValue{kind: envNum, str: value}
		}
	}
	if rustIntRe.MatchString(value) {
		if _, err := strconv.ParseInt(value, 10, 64); err == nil {
			return envValue{kind: envNum, str: value}
		}
	}
	return envValue{kind: envString, str: value}
}

// envNode is one node of the nested dictionary figment builds from the
// variable names.
type envNode struct {
	leaf     *envValue
	children map[string]*envNode
}

func (n *envNode) sortedKeys() []string {
	keys := make([]string, 0, len(n.children))
	for k := range n.children {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// buildEnvTree mirrors `Env::prefixed(prefix).split("__")` followed by
// figment's nesting: the prefix matches case-insensitively, "__" separates
// path segments, names with an empty segment are skipped, and names are
// lowercased. Variables are applied in sorted name order (the Rust order is
// the unspecified process environment order); a later one replaces an
// earlier one at the same path.
func buildEnvTree(envPrefix string, environ []string) *envNode {
	type entry struct {
		key   string
		value string
	}
	var entries []entry
	for _, kv := range environ {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(kv[:eq])
		if len(name) < len(envPrefix) || !asciiEqualFold(name[:len(envPrefix)], envPrefix) {
			continue
		}
		key := strings.TrimSpace(strings.ReplaceAll(name[len(envPrefix):], "__", "."))
		skip := false
		for _, seg := range strings.Split(key, ".") {
			if seg == "" {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		entries = append(entries, entry{key: asciiLower(key), value: kv[eq+1:]})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].key < entries[j].key })

	root := &envNode{children: map[string]*envNode{}}
	for _, e := range entries {
		node := root
		segments := strings.Split(e.key, ".")
		for i, seg := range segments {
			if node.children == nil {
				// A value at this path is replaced by the dict.
				node.leaf = nil
				node.children = map[string]*envNode{}
			}
			child, ok := node.children[seg]
			if !ok {
				child = &envNode{}
				node.children[seg] = child
			}
			if i == len(segments)-1 {
				v := parseFigmentValue(e.value)
				child.leaf = &v
				child.children = nil
			}
			node = child
		}
	}
	return root
}

func envStringValue(node *envNode, field string) (string, error) {
	if node.leaf == nil {
		return "", fmt.Errorf("invalid type: found map, expected a string for key %q", field)
	}
	switch node.leaf.kind {
	case envString:
		return node.leaf.str, nil
	case envBool:
		return "", fmt.Errorf("invalid type: found bool %s, expected a string for key %q", node.leaf.str, field)
	case envNum:
		return "", fmt.Errorf("invalid type: found number %s, expected a string for key %q", node.leaf.str, field)
	}
	return "", unported(fmt.Sprintf("figment array/dict environment value for key %q", field))
}

func envDict(node *envNode, field string) error {
	if node.leaf == nil {
		return nil
	}
	if node.leaf.kind == envStructured {
		return unported(fmt.Sprintf("figment array/dict environment value for key %q", field))
	}
	return fmt.Errorf("invalid type: found a scalar, expected a map for key %q", field)
}

func envUsernamePassword(node *envNode, field string) (UsernamePassword, error) {
	var up UsernamePassword
	if err := envDict(node, field); err != nil {
		return up, err
	}
	userNode, ok := node.children["username"]
	if !ok {
		return up, fmt.Errorf("missing field `username` for key %q", field)
	}
	passNode, ok := node.children["password"]
	if !ok {
		return up, fmt.Errorf("missing field `password` for key %q", field)
	}
	var err error
	if up.Username, err = envStringValue(userNode, field+".username"); err != nil {
		return up, err
	}
	if up.Password, err = envStringValue(passNode, field+".password"); err != nil {
		return up, err
	}
	return up, nil
}

func envOptUsernamePassword(root *envNode, field string) (*UsernamePassword, error) {
	node, ok := root.children[field]
	if !ok {
		return nil, nil
	}
	up, err := envUsernamePassword(node, field)
	if err != nil {
		return nil, err
	}
	return &up, nil
}

func envUsernamePasswordMap[K comparable](root *envNode, field string, parseKey func(string) (K, error)) (map[K]UsernamePassword, error) {
	node, ok := root.children[field]
	if !ok {
		return nil, nil
	}
	if err := envDict(node, field); err != nil {
		return nil, err
	}
	out := make(map[K]UsernamePassword, len(node.children))
	for _, name := range node.sortedKeys() {
		k, err := parseKey(name)
		if err != nil {
			return nil, fmt.Errorf("%v for key %q", err, field)
		}
		up, err := envUsernamePassword(node.children[name], field+"."+name)
		if err != nil {
			return nil, err
		}
		out[k] = up
	}
	return out, nil
}

func snapshotFromEnviron(envPrefix string, environ []string) (CredentialSnapshot, error) {
	root := buildEnvTree(envPrefix, environ)
	var s CredentialSnapshot
	var err error
	if s.DpuRedfishFactoryDefault, err = envOptUsernamePassword(root, "dpu_redfish_factory_default"); err != nil {
		return s, err
	}
	if s.DpuRedfishFactoryDefaultByModel, err = envUsernamePasswordMap(root, "dpu_redfish_factory_default_by_model", parseDpuModelKey); err != nil {
		return s, err
	}
	if s.DpuRedfishSiteDefault, err = envOptUsernamePassword(root, "dpu_redfish_site_default"); err != nil {
		return s, err
	}
	if s.HostRedfishFactoryDefaultByVendor, err = envUsernamePasswordMap(root, "host_redfish_factory_default_by_vendor", parseBMCVendorKey); err != nil {
		return s, err
	}
	if s.HostRedfishSiteDefault, err = envOptUsernamePassword(root, "host_redfish_site_default"); err != nil {
		return s, err
	}
	if s.UfmAuthByFabric, err = envUsernamePasswordMap(root, "ufm_auth_by_fabric", parseStringKey); err != nil {
		return s, err
	}
	if s.DpuUefiFactoryDefault, err = envOptUsernamePassword(root, "dpu_uefi_factory_default"); err != nil {
		return s, err
	}
	if s.DpuUefiSiteDefault, err = envOptUsernamePassword(root, "dpu_uefi_site_default"); err != nil {
		return s, err
	}
	if s.HostUefiSiteDefault, err = envOptUsernamePassword(root, "host_uefi_site_default"); err != nil {
		return s, err
	}
	if s.NmxmAuthByID, err = envUsernamePasswordMap(root, "nmxm_auth_by_id", parseStringKey); err != nil {
		return s, err
	}
	if s.MqttAuthByCredentialType, err = envUsernamePasswordMap(root, "mqtt_auth_by_credential_type", ParseMqttCredentialType); err != nil {
		return s, err
	}
	if node, ok := root.children["machine_identity"]; ok {
		if err := envDict(node, "machine_identity"); err != nil {
			return s, err
		}
		cfg := &MachineIdentityConfig{EncryptionKeys: map[string]string{}}
		if keys, ok := node.children["encryption_keys"]; ok {
			if err := envDict(keys, "machine_identity.encryption_keys"); err != nil {
				return s, err
			}
			for _, name := range keys.sortedKeys() {
				v, err := envStringValue(keys.children[name], "machine_identity.encryption_keys."+name)
				if err != nil {
					return s, err
				}
				cfg.EncryptionKeys[name] = v
			}
		}
		s.MachineIdentity = cfg
	}
	if s.BmcSiteWideRoot, err = envOptUsernamePassword(root, "bmc_site_wide_root"); err != nil {
		return s, err
	}
	return s, nil
}

// ---- File source ----

const (
	defaultFilePollInterval    = 60 * time.Second
	defaultCredentialsFilePath = "secrets.yaml"
)

// FileCredentialsConfig mirrors the Rust struct. A nil field falls back to
// the process environment and then to the default.
type FileCredentialsConfig struct {
	Enabled      *bool
	Path         *string
	PollInterval *time.Duration
}

// IsEnabled mirrors `FileCredentialsConfig::enabled`: the config value, else
// CARBIDE_CREDENTIALS_FILE_ENABLED, else false.
func (c FileCredentialsConfig) IsEnabled() bool {
	if c.Enabled != nil {
		return *c.Enabled
	}
	if v, ok := os.LookupEnv("CARBIDE_CREDENTIALS_FILE_ENABLED"); ok {
		if b, ok := rustParseBool(v); ok {
			return b
		}
	}
	return false
}

// FilePath mirrors `FileCredentialsConfig::path`: the config value, else
// CARBIDE_CREDENTIALS_FILE_PATH, else "secrets.yaml".
func (c FileCredentialsConfig) FilePath() string {
	if c.Path != nil {
		return *c.Path
	}
	if v, ok := os.LookupEnv("CARBIDE_CREDENTIALS_FILE_PATH"); ok {
		return v
	}
	return defaultCredentialsFilePath
}

// Interval mirrors `FileCredentialsConfig::poll_interval` (default 60s).
func (c FileCredentialsConfig) Interval() time.Duration {
	if c.PollInterval != nil {
		return *c.PollInterval
	}
	return defaultFilePollInterval
}

// FileCredentialsWatcher reads one credential file and publishes complete
// snapshots. An initial load failure prevents construction; a failed reload
// keeps the last valid snapshot.
//
// Only Rust's poll watcher is ported: the file is re-read every poll
// interval and reloaded when its contents change. The kernel-backed watcher
// Rust arms in addition is not, so a change is seen within one poll interval
// instead of immediately; Rust itself runs in this mode when it cannot arm
// the kernel watcher.
type FileCredentialsWatcher struct {
	credentials atomic.Pointer[CredentialSnapshot]
	stop        chan struct{}
	stopOnce    sync.Once
	done        chan struct{}
	// reloadErr holds the most recent failed reload, for diagnostics.
	reloadErr atomic.Pointer[error]
}

// loadCredentialFile mirrors `StructuredCredentialReader::load_file` for the
// JSON form. Rust falls back to YAML when the content is not valid JSON for
// the schema; YAML is not ported.
func loadCredentialFile(content []byte) (*CredentialSnapshot, error) {
	var snapshot CredentialSnapshot
	if err := json.Unmarshal(content, &snapshot); err == nil {
		return &snapshot, nil
	}
	return nil, generic(unported("YAML static credential file (the content did not parse as JSON for the credential schema; parse details redacted)"))
}

// NewFileCredentialsWatcher mirrors `FileCredentialsWatcher::new`.
func NewFileCredentialsWatcher(config FileCredentialsConfig) (*FileCredentialsWatcher, error) {
	path := config.FilePath()
	pollInterval := config.Interval()
	if pollInterval <= 0 {
		return nil, genericf("credentials.file.poll_interval must be greater than zero")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, generic(fmt.Errorf("credentials file %s is not accessible: %w", path, err))
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, generic(err)
	}
	initial, err := loadCredentialFile(content)
	if err != nil {
		return nil, err
	}
	w := &FileCredentialsWatcher{stop: make(chan struct{}), done: make(chan struct{})}
	w.credentials.Store(initial)
	go w.poll(path, pollInterval, content)
	return w, nil
}

func (w *FileCredentialsWatcher) poll(path string, interval time.Duration, last []byte) {
	defer close(w.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
		}
		content, err := os.ReadFile(path)
		if err != nil {
			// The poll watcher reports an unreadable path as a watch
			// error and keeps the last snapshot.
			w.reloadErr.Store(&err)
			continue
		}
		if bytes.Equal(content, last) {
			continue
		}
		last = content
		updated, err := loadCredentialFile(content)
		if err != nil {
			w.reloadErr.Store(&err)
			continue
		}
		w.reloadErr.Store(nil)
		w.credentials.Store(updated)
	}
}

// Snapshot returns the latest published snapshot.
func (w *FileCredentialsWatcher) Snapshot() *CredentialSnapshot { return w.credentials.Load() }

// LastReloadError returns the error of the most recent reload attempt, or
// nil when it succeeded. Rust reports it as a metric and a warning.
func (w *FileCredentialsWatcher) LastReloadError() error {
	if p := w.reloadErr.Load(); p != nil {
		return *p
	}
	return nil
}

// Close stops the polling goroutine.
func (w *FileCredentialsWatcher) Close() {
	w.stopOnce.Do(func() { close(w.stop) })
	<-w.done
}

func (w *FileCredentialsWatcher) GetCredentials(_ context.Context, key CredentialKey) (*Credentials, error) {
	return w.credentials.Load().Lookup(key), nil
}
