// Package machinemodel is the Go port of NICo Core's machine state model
// (crates/api-model/src/machine): ManagedHostState and its nested enums, the
// machine snapshot Core reads from Postgres, and the helpers built on them
// (Display text, SLAs, metric names, machine id kinds).
//
// The states live in jsonb columns that Core's SQL filters on and that Core's
// serde decodes, so this file implements the parts of serde's data model the
// Rust types use, driven by reflection over the Go types:
//
//   - internally tagged enums (`#[serde(tag = "state")]`),
//   - externally tagged enums (unit variants as strings, struct and newtype
//     variants as single-key objects),
//   - structs with `default`, `skip_serializing_if`, renamed and optional
//     fields, and `deny_unknown_fields`,
//   - derived `Debug` text and derived `Ord`.
//
// A Rust enum with data is a Go interface; each variant is a Go struct type
// registered in an enumSpec. A Rust enum with only unit variants is a Go
// string type whose value is the Rust variant name.
package machinemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

type renameRule int

const (
	renameNone renameRule = iota
	renameLower
	renameSnake
)

func (r renameRule) apply(name string) string {
	switch r {
	case renameLower:
		return strings.ToLower(name)
	case renameSnake:
		// serde's snake_case for variant names: an underscore before every
		// uppercase character except the first.
		var b strings.Builder
		for i, c := range name {
			if unicode.IsUpper(c) {
				if i > 0 {
					b.WriteByte('_')
				}
				b.WriteRune(unicode.ToLower(c))
			} else {
				b.WriteRune(c)
			}
		}
		return b.String()
	}
	return name
}

type variantKind int

const (
	kindUnit variantKind = iota
	kindStruct
	kindNewtype
)

type variantSpec struct {
	rust  string
	json  string
	typ   reflect.Type
	kind  variantKind
	other bool // #[serde(other)]
}

// enumSpec describes one Rust enum that has at least one variant with data.
type enumSpec struct {
	name     string
	iface    reflect.Type
	tag      string // internal tag key; "" means externally tagged
	deny     bool   // deny_unknown_fields
	variants []variantSpec
	byType   map[reflect.Type]int
	byJSON   map[string]int
	otherIdx int
	def      any // Default::default(), nil when the enum has none
}

// unitEnumSpec describes a Rust enum with only unit variants, held in Go as a
// string type whose value is the Rust variant name.
type unitEnumSpec struct {
	name   string
	typ    reflect.Type
	names  []string // declaration order
	json   []string
	byName map[string]int
	byJSON map[string]int
}

var (
	enumsByIface   = map[reflect.Type]*enumSpec{}
	enumsByVariant = map[reflect.Type]*enumSpec{}
	unitEnums      = map[reflect.Type]*unitEnumSpec{}
	denyStructs    = map[reflect.Type]bool{}
)

type variantDecl struct {
	rust  string
	json  string // "" means apply the enum's rename rule
	val   any
	kind  variantKind
	other bool
}

// v declares a variant; a Go struct without fields is a unit variant.
func v(rust string, val any) variantDecl {
	k := kindStruct
	t := reflect.TypeOf(val)
	if t.NumField() == 0 {
		k = kindUnit
	} else if t.NumField() == 1 && parseTag(t.Field(0)).newtype {
		k = kindNewtype
	}
	return variantDecl{rust: rust, val: val, kind: k}
}

// vEmptyStruct declares a Rust struct variant without fields (`Name {}`),
// which serde writes as an object rather than as a unit.
func vEmptyStruct(rust string, val any) variantDecl {
	return variantDecl{rust: rust, val: val, kind: kindStruct}
}

func (d variantDecl) renamed(json string) variantDecl { d.json = json; return d }
func (d variantDecl) asOther() variantDecl            { d.other = true; return d }

func registerEnum[I any](name, tag string, rule renameRule, decls ...variantDecl) *enumSpec {
	spec := &enumSpec{
		name:     name,
		iface:    reflect.TypeOf((*I)(nil)).Elem(),
		tag:      tag,
		byType:   map[reflect.Type]int{},
		byJSON:   map[string]int{},
		otherIdx: -1,
	}
	for i, d := range decls {
		t := reflect.TypeOf(d.val)
		if !t.Implements(spec.iface) {
			panic(fmt.Sprintf("machinemodel: %s does not implement %s", t, spec.iface))
		}
		if _, dup := enumsByVariant[t]; dup {
			panic(fmt.Sprintf("machinemodel: %s registered twice", t))
		}
		js := d.json
		if js == "" {
			js = rule.apply(d.rust)
		}
		spec.variants = append(spec.variants, variantSpec{rust: d.rust, json: js, typ: t, kind: d.kind, other: d.other})
		spec.byType[t] = i
		spec.byJSON[js] = i
		if d.other {
			spec.otherIdx = i
		}
		enumsByVariant[t] = spec
	}
	enumsByIface[spec.iface] = spec
	return spec
}

func (s *enumSpec) withDefault(def any) *enumSpec { s.def = def; return s }
func (s *enumSpec) denyUnknown() *enumSpec        { s.deny = true; return s }

func registerUnitEnum[T ~string](name string, rule renameRule, names ...T) *unitEnumSpec {
	spec := &unitEnumSpec{
		name:   name,
		typ:    reflect.TypeOf(T("")),
		byName: map[string]int{},
		byJSON: map[string]int{},
	}
	for i, n := range names {
		js := rule.apply(string(n))
		spec.names = append(spec.names, string(n))
		spec.json = append(spec.json, js)
		spec.byName[string(n)] = i
		spec.byJSON[js] = i
	}
	unitEnums[spec.typ] = spec
	return spec
}

// fieldTag is the parsed `serde:"name,opt,..."` struct tag.
//
//	default   #[serde(default)]: a missing field takes Default::default()
//	skipnone  skip_serializing_if = "Option::is_none"
//	skipfalse skip_serializing_if = "std::ops::Not::not"
//	option    the field is an Option<enum>; a nil interface is None
//	newtype   the single field of a newtype variant
//	alias=x   #[serde(alias = "x")]
//
// `rust:"name"` gives the Rust field name where it differs from the JSON name
// and `debug:"skip"` marks a `#[debug(skip)]` field.
type fieldTag struct {
	name      string
	rust      string
	alias     string
	def       bool
	defTrue   bool // #[serde(default = "...")] returning true
	skipNone  bool
	skipFalse bool
	option    bool
	newtype   bool
	debugSkip bool
	ignore    bool
}

func parseTag(f reflect.StructField) fieldTag {
	raw, ok := f.Tag.Lookup("serde")
	if !ok {
		panic(fmt.Sprintf("machinemodel: field %s has no serde tag", f.Name))
	}
	parts := strings.Split(raw, ",")
	t := fieldTag{name: parts[0]}
	if t.name == "-" {
		t.ignore = true
	}
	for _, p := range parts[1:] {
		switch {
		case p == "default":
			t.def = true
		case p == "deftrue":
			t.def, t.defTrue = true, true
		case p == "skipnone":
			t.skipNone = true
		case p == "skipfalse":
			t.skipFalse = true
		case p == "option":
			t.option = true
		case p == "newtype":
			t.newtype = true
		case strings.HasPrefix(p, "alias="):
			t.alias = p[len("alias="):]
		default:
			panic(fmt.Sprintf("machinemodel: field %s has unknown serde option %q", f.Name, p))
		}
	}
	t.rust = t.name
	if r, ok := f.Tag.Lookup("rust"); ok {
		t.rust = r
	}
	t.debugSkip = f.Tag.Get("debug") == "skip"
	return t
}

// custom is implemented by leaf types with their own serde and Debug
// behaviour (ids, uuids, firmware component names).
type custom interface {
	serdeEncode() ([]byte, error)
	rustDebug() (string, error)
	rustCompare(other any) int
}

type customDecoder interface {
	serdeDecode(raw []byte) error
}

var (
	timeType          = reflect.TypeOf(time.Time{})
	rawType           = reflect.TypeOf(json.RawMessage(nil))
	configVersionType = reflect.TypeOf(configversion.ConfigVersion{})
	customType        = reflect.TypeOf((*custom)(nil)).Elem()
	customDecoderType = reflect.TypeOf((*customDecoder)(nil)).Elem()
)

// DecodeError is a JSON value Core's serde would reject.
type DecodeError struct {
	Path string
	Msg  string
}

func (e *DecodeError) Error() string {
	if e.Path == "" {
		return e.Msg
	}
	return e.Path + ": " + e.Msg
}

func derr(path, format string, args ...any) error {
	return &DecodeError{Path: path, Msg: fmt.Sprintf(format, args...)}
}

// Unmarshal decodes data into dst (a pointer) the way serde_json decodes the
// corresponding Rust type. dst may point to a registered enum interface.
func Unmarshal(data []byte, dst any) error {
	rv := reflect.ValueOf(dst)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("machinemodel: Unmarshal needs a non-nil pointer, got %T", dst)
	}
	if !json.Valid(data) {
		return derr("", "invalid JSON")
	}
	return decodeValue(bytes.TrimSpace(data), rv.Elem(), "", false)
}

// Marshal encodes v the way serde_json encodes the corresponding Rust type.
// Object keys follow the Rust declaration order; map keys are sorted.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil, fmt.Errorf("machinemodel: cannot marshal nil")
	}
	if err := encodeValue(&buf, rv, false); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func isNull(raw []byte) bool { return len(raw) == 4 && string(raw) == "null" }

func splitObject(raw []byte, path, what string) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, derr(path, "invalid type: expected %s, got %s", what, describe(raw))
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, derr(path, "%v", err)
	}
	return m, nil
}

func describe(raw []byte) string {
	if len(raw) == 0 {
		return "nothing"
	}
	switch raw[0] {
	case '{':
		return "a map"
	case '[':
		return "a sequence"
	case '"':
		return "a string"
	case 't', 'f':
		return "a boolean"
	case 'n':
		return "null"
	}
	return "a number"
}

func decodeString(raw []byte, path string) (string, error) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", derr(path, "invalid type: expected a string, got %s", describe(raw))
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", derr(path, "%v", err)
	}
	return s, nil
}

func isIntegerToken(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	i := 0
	if raw[0] == '-' {
		i = 1
	}
	if i == len(raw) {
		return false
	}
	for ; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}

func decodeValue(raw []byte, dst reflect.Value, path string, option bool) error {
	t := dst.Type()

	// Option<T> held as a pointer.
	if t.Kind() == reflect.Pointer {
		if isNull(raw) {
			dst.SetZero()
			return nil
		}
		nv := reflect.New(t.Elem())
		if err := decodeValue(raw, nv.Elem(), path, false); err != nil {
			return err
		}
		dst.Set(nv)
		return nil
	}

	if spec, ok := enumsByIface[t]; ok {
		if isNull(raw) && option {
			dst.SetZero()
			return nil
		}
		val, err := decodeEnum(spec, raw, path)
		if err != nil {
			return err
		}
		dst.Set(val)
		return nil
	}

	if spec, ok := unitEnums[t]; ok {
		name, err := decodeUnitEnum(spec, raw, path)
		if err != nil {
			return err
		}
		dst.SetString(name)
		return nil
	}

	switch t {
	case timeType:
		s, err := decodeString(raw, path)
		if err != nil {
			return err
		}
		tm, err := parseRFC3339(s)
		if err != nil {
			return derr(path, "%v", err)
		}
		dst.Set(reflect.ValueOf(tm))
		return nil
	case rawType:
		if option && isNull(raw) {
			dst.SetZero()
			return nil
		}
		dst.SetBytes(append([]byte(nil), raw...))
		return nil
	case configVersionType:
		s, err := decodeString(raw, path)
		if err != nil {
			return err
		}
		cv, err := configversion.Parse(s)
		if err != nil {
			return derr(path, "%v", err)
		}
		dst.Set(reflect.ValueOf(cv))
		return nil
	}

	if reflect.PointerTo(t).Implements(customDecoderType) {
		if err := dst.Addr().Interface().(customDecoder).serdeDecode(raw); err != nil {
			return derr(path, "%v", err)
		}
		return nil
	}

	switch t.Kind() {
	case reflect.Struct:
		fields, err := splitObject(raw, path, "struct "+t.Name())
		if err != nil {
			return err
		}
		return decodeFields(fields, dst, path, denyStructs[t], t.Name())
	case reflect.String:
		s, err := decodeString(raw, path)
		if err != nil {
			return err
		}
		dst.SetString(s)
		return nil
	case reflect.Bool:
		switch string(raw) {
		case "true":
			dst.SetBool(true)
		case "false":
			dst.SetBool(false)
		default:
			return derr(path, "invalid type: expected a boolean, got %s", describe(raw))
		}
		return nil
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if !isIntegerToken(raw) {
			return derr(path, "invalid type: expected an unsigned integer, got %s", describe(raw))
		}
		n, err := strconv.ParseUint(string(raw), 10, t.Bits())
		if err != nil {
			return derr(path, "invalid value: integer `%s` out of range for u%d", raw, t.Bits())
		}
		dst.SetUint(n)
		return nil
	case reflect.Int32, reflect.Int64:
		if !isIntegerToken(raw) {
			return derr(path, "invalid type: expected an integer, got %s", describe(raw))
		}
		n, err := strconv.ParseInt(string(raw), 10, t.Bits())
		if err != nil {
			return derr(path, "invalid value: integer `%s` out of range for i%d", raw, t.Bits())
		}
		dst.SetInt(n)
		return nil
	case reflect.Slice:
		if len(raw) == 0 || raw[0] != '[' {
			return derr(path, "invalid type: expected a sequence, got %s", describe(raw))
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return derr(path, "%v", err)
		}
		out := reflect.MakeSlice(t, len(items), len(items))
		for i, item := range items {
			if err := decodeValue(item, out.Index(i), fmt.Sprintf("%s[%d]", path, i), false); err != nil {
				return err
			}
		}
		dst.Set(out)
		return nil
	case reflect.Map:
		fields, err := splitObject(raw, path, "a map")
		if err != nil {
			return err
		}
		out := reflect.MakeMapWithSize(t, len(fields))
		for k, item := range fields {
			kv := reflect.New(t.Key()).Elem()
			keyJSON, _ := json.Marshal(k)
			if err := decodeValue(keyJSON, kv, path+"."+k, false); err != nil {
				return err
			}
			ev := reflect.New(t.Elem()).Elem()
			if err := decodeValue(item, ev, path+"."+k, false); err != nil {
				return err
			}
			out.SetMapIndex(kv, ev)
		}
		dst.Set(out)
		return nil
	}
	return fmt.Errorf("machinemodel: cannot decode into %s", t)
}

func joinPath(path, field string) string {
	if path == "" {
		return field
	}
	return path + "." + field
}

// isOptional reports whether a field is an Option in Rust: serde treats a
// missing Option field as None.
func isOptional(f reflect.StructField, tag fieldTag) bool {
	return f.Type.Kind() == reflect.Pointer || tag.option
}

func decodeFields(fields map[string]json.RawMessage, dst reflect.Value, path string, deny bool, owner string) error {
	t := dst.Type()
	known := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := parseTag(f)
		if tag.ignore {
			continue
		}
		known[tag.name] = true
		raw, present := fields[tag.name]
		if tag.alias != "" {
			known[tag.alias] = true
			if alt, ok := fields[tag.alias]; ok {
				if present {
					return derr(path, "duplicate field `%s`", tag.name)
				}
				raw, present = alt, true
			}
		}
		fv := dst.Field(i)
		fpath := joinPath(path, tag.name)
		if !present {
			switch {
			case isOptional(f, tag):
				fv.SetZero()
			case tag.defTrue:
				fv.SetBool(true)
			case tag.def:
				if err := setDefault(fv); err != nil {
					return err
				}
			default:
				return derr(path, "missing field `%s`", tag.name)
			}
			continue
		}
		if err := decodeValue(raw, fv, fpath, tag.option); err != nil {
			return err
		}
	}
	if deny {
		for k := range fields {
			if !known[k] {
				return derr(path, "unknown field `%s` in %s", k, owner)
			}
		}
	}
	return nil
}

func setDefault(fv reflect.Value) error {
	t := fv.Type()
	if spec, ok := enumsByIface[t]; ok {
		if spec.def == nil {
			return fmt.Errorf("machinemodel: %s has no default", spec.name)
		}
		fv.Set(reflect.ValueOf(spec.def))
		return nil
	}
	if spec, ok := unitEnums[t]; ok {
		def, ok := unitEnumDefaults[t]
		if !ok {
			return fmt.Errorf("machinemodel: %s has no default", spec.name)
		}
		fv.SetString(def)
		return nil
	}
	if t == timeType {
		// DateTime<Utc>::default() is the Unix epoch.
		fv.Set(reflect.ValueOf(time.Unix(0, 0).UTC()))
		return nil
	}
	if t.Kind() == reflect.Slice {
		fv.Set(reflect.MakeSlice(t, 0, 0))
		return nil
	}
	fv.SetZero()
	return nil
}

var unitEnumDefaults = map[reflect.Type]string{}

func decodeUnitEnum(spec *unitEnumSpec, raw []byte, path string) (string, error) {
	var name string
	switch {
	case len(raw) > 0 && raw[0] == '"':
		s, err := decodeString(raw, path)
		if err != nil {
			return "", err
		}
		name = s
	case len(raw) > 0 && raw[0] == '{':
		// serde_json also reads a unit variant from {"variant": null}.
		m, err := splitObject(raw, path, "enum "+spec.name)
		if err != nil {
			return "", err
		}
		if len(m) != 1 {
			return "", derr(path, "invalid value: expected map with a single key for enum %s", spec.name)
		}
		for k, val := range m {
			if !isNull(val) {
				return "", derr(path, "invalid type: expected unit variant, got %s", describe(val))
			}
			name = k
		}
	default:
		return "", derr(path, "invalid type: expected enum %s, got %s", spec.name, describe(raw))
	}
	i, ok := spec.byJSON[name]
	if !ok {
		return "", derr(path, "unknown variant `%s` of %s", name, spec.name)
	}
	return spec.names[i], nil
}

func decodeEnum(spec *enumSpec, raw []byte, path string) (reflect.Value, error) {
	if spec.tag != "" {
		fields, err := splitObject(raw, path, "internally tagged enum "+spec.name)
		if err != nil {
			return reflect.Value{}, err
		}
		tagRaw, ok := fields[spec.tag]
		if !ok {
			return reflect.Value{}, derr(path, "missing field `%s`", spec.tag)
		}
		tag, err := decodeString(tagRaw, joinPath(path, spec.tag))
		if err != nil {
			return reflect.Value{}, err
		}
		i, ok := spec.byJSON[tag]
		if !ok {
			if spec.otherIdx < 0 {
				return reflect.Value{}, derr(path, "unknown variant `%s` of %s", tag, spec.name)
			}
			i = spec.otherIdx
		}
		vs := spec.variants[i]
		out := reflect.New(vs.typ).Elem()
		if vs.kind == kindUnit {
			return out, nil
		}
		delete(fields, spec.tag)
		if err := decodeFields(fields, out, path, spec.deny, spec.name+"::"+vs.rust); err != nil {
			return reflect.Value{}, err
		}
		return out, nil
	}

	// Externally tagged.
	if len(raw) > 0 && raw[0] == '"' {
		name, err := decodeString(raw, path)
		if err != nil {
			return reflect.Value{}, err
		}
		i, ok := spec.byJSON[name]
		if !ok {
			return reflect.Value{}, derr(path, "unknown variant `%s` of %s", name, spec.name)
		}
		vs := spec.variants[i]
		if vs.kind != kindUnit {
			return reflect.Value{}, derr(path, "invalid type: unit variant, expected %s variant %s::%s",
				map[variantKind]string{kindStruct: "struct", kindNewtype: "newtype"}[vs.kind], spec.name, vs.rust)
		}
		return reflect.New(vs.typ).Elem(), nil
	}
	m, err := splitObject(raw, path, "enum "+spec.name)
	if err != nil {
		return reflect.Value{}, err
	}
	if len(m) != 1 {
		return reflect.Value{}, derr(path, "invalid value: expected map with a single key for enum %s", spec.name)
	}
	for name, body := range m {
		i, ok := spec.byJSON[name]
		if !ok {
			return reflect.Value{}, derr(path, "unknown variant `%s` of %s", name, spec.name)
		}
		vs := spec.variants[i]
		out := reflect.New(vs.typ).Elem()
		vpath := joinPath(path, name)
		switch vs.kind {
		case kindUnit:
			if !isNull(body) {
				return reflect.Value{}, derr(vpath, "invalid type: expected unit variant, got %s", describe(body))
			}
		case kindNewtype:
			if err := decodeValue(body, out.Field(0), vpath, parseTag(vs.typ.Field(0)).option); err != nil {
				return reflect.Value{}, err
			}
		case kindStruct:
			fields, err := splitObject(body, vpath, "struct variant "+spec.name+"::"+vs.rust)
			if err != nil {
				return reflect.Value{}, err
			}
			if err := decodeFields(fields, out, vpath, spec.deny, spec.name+"::"+vs.rust); err != nil {
				return reflect.Value{}, err
			}
		}
		return out, nil
	}
	panic("unreachable")
}

// parseRFC3339 follows chrono's `DateTime<Utc>` deserializer: RFC 3339 with
// any offset, converted to UTC. chrono also accepts a space for the `T`.
func parseRFC3339(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		var err2 error
		t, err2 = time.Parse("2006-01-02 15:04:05.999999999Z07:00", s)
		if err2 != nil {
			return time.Time{}, fmt.Errorf("invalid RFC 3339 timestamp %q", s)
		}
	}
	return t.UTC(), nil
}

// FormatTime writes t the way chrono writes a `DateTime<Utc>` in serde and
// in Debug: RFC 3339 with `Z` and 0, 3, 6 or 9 fractional digits.
func FormatTime(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	ns := t.Nanosecond()
	switch {
	case ns == 0:
	case ns%1_000_000 == 0:
		base += fmt.Sprintf(".%03d", ns/1_000_000)
	case ns%1_000 == 0:
		base += fmt.Sprintf(".%06d", ns/1_000)
	default:
		base += fmt.Sprintf(".%09d", ns)
	}
	return base + "Z"
}

func writeString(buf *bytes.Buffer, s string) {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	buf.Truncate(buf.Len() - 1) // the encoder's newline
}

func encodeValue(buf *bytes.Buffer, rv reflect.Value, option bool) error {
	t := rv.Type()

	if t.Kind() == reflect.Pointer {
		if rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		return encodeValue(buf, rv.Elem(), false)
	}

	if t.Kind() == reflect.Interface {
		spec, ok := enumsByIface[t]
		if !ok {
			if rv.IsNil() {
				return fmt.Errorf("machinemodel: cannot encode nil %s", t)
			}
			return encodeValue(buf, rv.Elem(), option)
		}
		if rv.IsNil() {
			if option {
				buf.WriteString("null")
				return nil
			}
			return fmt.Errorf("machinemodel: %s is not set", spec.name)
		}
		return encodeEnum(buf, spec, rv.Elem())
	}
	if spec, ok := enumsByVariant[t]; ok {
		return encodeEnum(buf, spec, rv)
	}
	if spec, ok := unitEnums[t]; ok {
		i, ok := spec.byName[rv.String()]
		if !ok {
			return fmt.Errorf("machinemodel: %q is not a variant of %s", rv.String(), spec.name)
		}
		writeString(buf, spec.json[i])
		return nil
	}

	switch t {
	case timeType:
		writeString(buf, FormatTime(rv.Interface().(time.Time)))
		return nil
	case rawType:
		raw := rv.Bytes()
		if len(raw) == 0 {
			if option {
				buf.WriteString("null")
				return nil
			}
			return fmt.Errorf("machinemodel: empty raw JSON value")
		}
		buf.Write(raw)
		return nil
	case configVersionType:
		writeString(buf, rv.Interface().(configversion.ConfigVersion).String())
		return nil
	}
	if t.Implements(customType) {
		b, err := rv.Interface().(custom).serdeEncode()
		if err != nil {
			return err
		}
		buf.Write(b)
		return nil
	}

	switch t.Kind() {
	case reflect.Struct:
		buf.WriteByte('{')
		if err := encodeFields(buf, rv, true); err != nil {
			return err
		}
		buf.WriteByte('}')
		return nil
	case reflect.String:
		writeString(buf, rv.String())
		return nil
	case reflect.Bool:
		buf.WriteString(strconv.FormatBool(rv.Bool()))
		return nil
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		buf.WriteString(strconv.FormatUint(rv.Uint(), 10))
		return nil
	case reflect.Int32, reflect.Int64:
		buf.WriteString(strconv.FormatInt(rv.Int(), 10))
		return nil
	case reflect.Slice:
		buf.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := encodeValue(buf, rv.Index(i), false); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case reflect.Map:
		type entry struct {
			key string
			val reflect.Value
		}
		entries := make([]entry, 0, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			var kb bytes.Buffer
			if err := encodeValue(&kb, iter.Key(), false); err != nil {
				return err
			}
			if kb.Len() == 0 || kb.Bytes()[0] != '"' {
				return fmt.Errorf("machinemodel: map key %s does not encode as a string", t.Key())
			}
			entries = append(entries, entry{kb.String(), iter.Value()})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
		buf.WriteByte('{')
		for i, e := range entries {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(e.key)
			buf.WriteByte(':')
			if err := encodeValue(buf, e.val, false); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	}
	return fmt.Errorf("machinemodel: cannot encode %s", t)
}

// encodeFields writes the struct's fields; first reports whether no key has
// been written to the enclosing object yet.
func encodeFields(buf *bytes.Buffer, rv reflect.Value, first bool) error {
	t := rv.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := parseTag(f)
		if tag.ignore {
			continue
		}
		fv := rv.Field(i)
		if tag.skipNone && fv.IsNil() {
			continue
		}
		if tag.skipFalse && !fv.Bool() {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		writeString(buf, tag.name)
		buf.WriteByte(':')
		if err := encodeValue(buf, fv, tag.option); err != nil {
			return fmt.Errorf("%s: %w", tag.name, err)
		}
	}
	return nil
}

func encodeEnum(buf *bytes.Buffer, spec *enumSpec, rv reflect.Value) error {
	i, ok := spec.byType[rv.Type()]
	if !ok {
		return fmt.Errorf("machinemodel: %s is not a variant of %s", rv.Type(), spec.name)
	}
	vs := spec.variants[i]
	if spec.tag != "" {
		buf.WriteByte('{')
		writeString(buf, spec.tag)
		buf.WriteByte(':')
		writeString(buf, vs.json)
		if vs.kind != kindUnit {
			if err := encodeFields(buf, rv, false); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	}
	if vs.kind == kindUnit {
		writeString(buf, vs.json)
		return nil
	}
	buf.WriteByte('{')
	writeString(buf, vs.json)
	buf.WriteByte(':')
	if vs.kind == kindNewtype {
		if err := encodeValue(buf, rv.Field(0), parseTag(vs.typ.Field(0)).option); err != nil {
			return err
		}
	} else {
		buf.WriteByte('{')
		if err := encodeFields(buf, rv, true); err != nil {
			return err
		}
		buf.WriteByte('}')
	}
	buf.WriteByte('}')
	return nil
}

// DebugString returns Rust's derived `{:?}` text for a model value. It
// returns an error for a value containing a type whose Debug output is not
// ported (raw JSON fields), instead of guessing.
//
// Rust prints HashMap and HashSet in an unspecified order; this prints them
// sorted by key.
func DebugString(v any) (string, error) {
	var b strings.Builder
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return "", fmt.Errorf("machinemodel: cannot format nil")
	}
	if err := debugValue(&b, rv, false); err != nil {
		return "", err
	}
	return b.String(), nil
}

// mustDebug is DebugString for values whose types are all ported.
func mustDebug(v any) string {
	s, err := DebugString(v)
	if err != nil {
		panic(err)
	}
	return s
}

// rustStringDebug is `<str as Debug>::fmt`: double quoted, with Rust's
// escape_debug escapes.
func rustStringDebug(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case 0:
			b.WriteString(`\0`)
		default:
			if c == utf8.RuneError || !unicode.IsPrint(c) {
				fmt.Fprintf(&b, `\u{%x}`, c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func debugValue(b *strings.Builder, rv reflect.Value, option bool) error {
	t := rv.Type()

	if t.Kind() == reflect.Pointer {
		if rv.IsNil() {
			b.WriteString("None")
			return nil
		}
		b.WriteString("Some(")
		if err := debugValue(b, rv.Elem(), false); err != nil {
			return err
		}
		b.WriteByte(')')
		return nil
	}
	if t.Kind() == reflect.Interface {
		spec, ok := enumsByIface[t]
		if !ok {
			return debugValue(b, rv.Elem(), option)
		}
		if rv.IsNil() {
			if option {
				b.WriteString("None")
				return nil
			}
			return fmt.Errorf("machinemodel: %s is not set", spec.name)
		}
		if option {
			b.WriteString("Some(")
			if err := debugEnum(b, spec, rv.Elem()); err != nil {
				return err
			}
			b.WriteByte(')')
			return nil
		}
		return debugEnum(b, spec, rv.Elem())
	}
	if spec, ok := enumsByVariant[t]; ok {
		return debugEnum(b, spec, rv)
	}
	if _, ok := unitEnums[t]; ok {
		b.WriteString(rv.String())
		return nil
	}
	switch t {
	case timeType:
		b.WriteString(FormatTime(rv.Interface().(time.Time)))
		return nil
	case rawType:
		return fmt.Errorf("machinemodel: Debug text of a raw JSON field is not ported")
	case configVersionType:
		cv := rv.Interface().(configversion.ConfigVersion)
		fmt.Fprintf(b, "ConfigVersion { version_nr: %d, timestamp: %s }", cv.VersionNr(), FormatTime(cv.Timestamp()))
		return nil
	}
	if t.Implements(customType) {
		s, err := rv.Interface().(custom).rustDebug()
		if err != nil {
			return err
		}
		b.WriteString(s)
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		return debugFields(b, t.Name(), rv)
	case reflect.String:
		b.WriteString(rustStringDebug(rv.String()))
		return nil
	case reflect.Bool:
		b.WriteString(strconv.FormatBool(rv.Bool()))
		return nil
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(rv.Uint(), 10))
		return nil
	case reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(rv.Int(), 10))
		return nil
	case reflect.Slice:
		b.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := debugValue(b, rv.Index(i), false); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case reflect.Map:
		type entry struct{ k, v string }
		var entries []entry
		iter := rv.MapRange()
		for iter.Next() {
			var kb, vb strings.Builder
			if err := debugValue(&kb, iter.Key(), false); err != nil {
				return err
			}
			if err := debugValue(&vb, iter.Value(), false); err != nil {
				return err
			}
			entries = append(entries, entry{kb.String(), vb.String()})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].k < entries[j].k })
		b.WriteByte('{')
		for i, e := range entries {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(e.k + ": " + e.v)
		}
		b.WriteByte('}')
		return nil
	}
	return fmt.Errorf("machinemodel: cannot format %s", t)
}

func debugFields(b *strings.Builder, name string, rv reflect.Value) error {
	t := rv.Type()
	b.WriteString(name)
	wrote, skipped := false, false
	for i := 0; i < t.NumField(); i++ {
		tag := parseTag(t.Field(i))
		if tag.debugSkip {
			skipped = true
			continue
		}
		if wrote {
			b.WriteString(", ")
		} else {
			b.WriteString(" { ")
		}
		wrote = true
		b.WriteString(tag.rust + ": ")
		if err := debugValue(b, rv.Field(i), tag.option); err != nil {
			return err
		}
	}
	switch {
	case wrote && skipped:
		b.WriteString(", .. }")
	case wrote:
		b.WriteString(" }")
	case skipped:
		b.WriteString(" { .. }")
	}
	return nil
}

func debugEnum(b *strings.Builder, spec *enumSpec, rv reflect.Value) error {
	i, ok := spec.byType[rv.Type()]
	if !ok {
		return fmt.Errorf("machinemodel: %s is not a variant of %s", rv.Type(), spec.name)
	}
	vs := spec.variants[i]
	switch vs.kind {
	case kindUnit:
		b.WriteString(vs.rust)
		return nil
	case kindNewtype:
		b.WriteString(vs.rust + "(")
		if err := debugValue(b, rv.Field(0), parseTag(vs.typ.Field(0)).option); err != nil {
			return err
		}
		b.WriteByte(')')
		return nil
	}
	return debugFields(b, vs.rust, rv)
}

// Compare is Rust's derived `Ord` for the model types that derive it: the
// variant index first, then the fields in declaration order.
func Compare(a, b any) int {
	return compareValues(reflect.ValueOf(a), reflect.ValueOf(b))
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func compareValues(a, b reflect.Value) int {
	t := a.Type()
	if t != b.Type() {
		// Two variants of one enum.
		sa, oka := enumsByVariant[t]
		sb, okb := enumsByVariant[b.Type()]
		if !oka || !okb || sa != sb {
			panic(fmt.Sprintf("machinemodel: cannot compare %s with %s", t, b.Type()))
		}
		return cmpInt(sa.byType[t], sa.byType[b.Type()])
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Interface:
		// None < Some.
		if a.IsNil() || b.IsNil() {
			return cmpInt(btoi(!a.IsNil()), btoi(!b.IsNil()))
		}
		return compareValues(a.Elem(), b.Elem())
	}
	if spec, ok := unitEnums[t]; ok {
		return cmpInt(spec.byName[a.String()], spec.byName[b.String()])
	}
	if t == timeType {
		return a.Interface().(time.Time).Compare(b.Interface().(time.Time))
	}
	if t.Implements(customType) {
		return a.Interface().(custom).rustCompare(b.Interface())
	}
	switch t.Kind() {
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if c := compareValues(a.Field(i), b.Field(i)); c != 0 {
				return c
			}
		}
		return 0
	case reflect.String:
		return strings.Compare(a.String(), b.String())
	case reflect.Bool:
		return cmpInt(btoi(a.Bool()), btoi(b.Bool()))
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		switch {
		case a.Uint() < b.Uint():
			return -1
		case a.Uint() > b.Uint():
			return 1
		}
		return 0
	case reflect.Int32, reflect.Int64:
		switch {
		case a.Int() < b.Int():
			return -1
		case a.Int() > b.Int():
			return 1
		}
		return 0
	}
	panic(fmt.Sprintf("machinemodel: %s has no ordering", t))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Equal reports whether two model values are the same Rust value, by
// comparing their serde encodings. (MachineMaintenanceRequest has its own
// Equal, because its PartialEq ignores action_id.)
func Equal(a, b any) bool {
	ja, erra := Marshal(a)
	jb, errb := Marshal(b)
	return erra == nil && errb == nil && bytes.Equal(ja, jb)
}

// variantRustName returns the Rust variant name of an enum value.
func variantRustName(val any) string {
	t := reflect.TypeOf(val)
	spec, ok := enumsByVariant[t]
	if !ok {
		panic(fmt.Sprintf("machinemodel: %T is not an enum variant", val))
	}
	return spec.variants[spec.byType[t]].rust
}

// variantJSONName returns the serde tag of an enum value.
func variantJSONName(val any) string {
	t := reflect.TypeOf(val)
	spec, ok := enumsByVariant[t]
	if !ok {
		panic(fmt.Sprintf("machinemodel: %T is not an enum variant", val))
	}
	return spec.variants[spec.byType[t]].json
}
