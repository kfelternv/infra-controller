package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Core puts `serde_json::to_string(&controller_state.value)` into
// LifecycleStatus.state of a switch, power shelf and rack. That is not the
// stored jsonb text: Postgres orders jsonb keys by length and then bytes,
// serde writes them in the order the Rust type declares them, drops
// `skip_serializing_if` fields, fills `#[serde(default)]` ones, drops unknown
// keys and renames aliases. A swfShape describes one Rust type the way its
// serde derive does, and reshape turns the stored JSON into the text serde
// writes, or fails where serde's Deserialize fails.
//
// The failure texts are this port's, not serde's.
type swfShape interface {
	reshape(raw json.RawMessage) ([]byte, error)
}

func swfIsNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null"
}

// swfJSONString is serde_json's string writer: only '"', '\\' and the
// control characters below 0x20 are escaped.
func swfJSONString(s string) []byte {
	const hex = "0123456789abcdef"
	buf := make([]byte, 0, len(s)+2)
	buf = append(buf, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			buf = append(buf, '\\', '"')
		case c == '\\':
			buf = append(buf, '\\', '\\')
		case c == '\b':
			buf = append(buf, '\\', 'b')
		case c == '\f':
			buf = append(buf, '\\', 'f')
		case c == '\n':
			buf = append(buf, '\\', 'n')
		case c == '\r':
			buf = append(buf, '\\', 'r')
		case c == '\t':
			buf = append(buf, '\\', 't')
		case c < 0x20:
			buf = append(buf, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		default:
			buf = append(buf, c)
		}
	}
	return append(buf, '"')
}

func swfString(raw json.RawMessage) (string, error) {
	var s *string
	if err := json.Unmarshal(raw, &s); err != nil || s == nil {
		return "", fmt.Errorf("expected a string, got %s", raw)
	}
	return *s, nil
}

// swfStr is `String`.
type swfStr struct{}

func (swfStr) reshape(raw json.RawMessage) ([]byte, error) {
	s, err := swfString(raw)
	if err != nil {
		return nil, err
	}
	return swfJSONString(s), nil
}

// swfInt is an integer type with the given bounds (u16, u32, i32).
type swfInt struct{ min, max int64 }

var (
	swfU16 = swfInt{0, 1<<16 - 1}
	swfU32 = swfInt{0, 1<<32 - 1}
	swfI32 = swfInt{-1 << 31, 1<<31 - 1}
)

func (t swfInt) reshape(raw json.RawMessage) ([]byte, error) {
	v, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || v < t.min || v > t.max {
		return nil, fmt.Errorf("expected an integer in [%d, %d], got %s", t.min, t.max, raw)
	}
	return []byte(strconv.FormatInt(v, 10)), nil
}

// swfBool is `bool`.
type swfBool struct{}

func (swfBool) reshape(raw json.RawMessage) ([]byte, error) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return []byte("true"), nil
	case "false":
		return []byte("false"), nil
	}
	return nil, fmt.Errorf("expected a boolean, got %s", raw)
}

// swfChronoRFC3339 is chrono's serde text for DateTime<Utc>:
// `to_rfc3339_opts(SecondsFormat::AutoSi, true)`, that is no fraction or 3, 6
// or 9 fractional digits, and "Z".
func swfChronoRFC3339(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02T15:04:05")
	switch ns := t.Nanosecond(); {
	case ns == 0:
	case ns%1e6 == 0:
		out += fmt.Sprintf(".%03d", ns/1e6)
	case ns%1e3 == 0:
		out += fmt.Sprintf(".%06d", ns/1e3)
	default:
		out += fmt.Sprintf(".%09d", ns)
	}
	return out + "Z"
}

// swfTime is `DateTime<Utc>`.
type swfTime struct{}

func (swfTime) reshape(raw json.RawMessage) ([]byte, error) {
	s, err := swfString(raw)
	if err != nil {
		return nil, err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, fmt.Errorf("expected an RFC 3339 timestamp, got %q", s)
	}
	return swfJSONString(swfChronoRFC3339(t)), nil
}

// swfUUID is `uuid::Uuid`, written hyphenated in lower case.
type swfUUID struct{}

func (swfUUID) reshape(raw json.RawMessage) ([]byte, error) {
	s, err := swfString(raw)
	if err != nil {
		return nil, err
	}
	id, ok := parseUUID(s)
	if !ok {
		return nil, fmt.Errorf("expected a UUID, got %q", s)
	}
	return swfJSONString(id), nil
}

// swfOpt is `Option<T>`: JSON null stays null.
type swfOpt struct{ inner swfShape }

func (t swfOpt) reshape(raw json.RawMessage) ([]byte, error) {
	if swfIsNull(raw) {
		return []byte("null"), nil
	}
	return t.inner.reshape(raw)
}

// swfVec is `Vec<T>`.
type swfVec struct{ inner swfShape }

func (t swfVec) reshape(raw json.RawMessage) ([]byte, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, fmt.Errorf("expected an array, got %s", raw)
	}
	out := []byte{'['}
	for i, item := range items {
		b, err := t.inner.reshape(item)
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, b...)
	}
	return append(out, ']'), nil
}

// swfStrMap is `HashMap<String, String>`. serde writes it in hash order; this
// port writes the keys sorted.
type swfStrMap struct{}

func (swfStrMap) reshape(raw json.RawMessage) ([]byte, error) {
	var m map[string]*string
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("expected an object of strings, got %s", raw)
	}
	keys := make(map[string]struct{}, len(m))
	for k, v := range m {
		if v == nil {
			return nil, fmt.Errorf("%s: expected a string, got null", k)
		}
		keys[k] = struct{}{}
	}
	out := []byte{'{'}
	for i, k := range sortedKeys(keys) {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, swfJSONString(k)...)
		out = append(out, ':')
		out = append(out, swfJSONString(*m[k])...)
	}
	return append(out, '}'), nil
}

// swfField is one named field of a struct or struct variant.
type swfField struct {
	name    string
	aliases []string // #[serde(alias = "...")]
	shape   swfShape
	// def is the JSON serde writes for a field missing from the input: the
	// `#[serde(default)]` value, or "null" for an Option (serde fills a
	// missing Option with None). Empty makes the field required.
	def string
	// skipNull is `skip_serializing_if = "Option::is_none"`; skipFalse is
	// `skip_serializing_if = "std::ops::Not::not"`.
	skipNull, skipFalse bool
}

func swfReq(name string, shape swfShape) swfField { return swfField{name: name, shape: shape} }

// swfOptField is an `Option<T>` field without serde attributes.
func swfOptField(name string, inner swfShape) swfField {
	return swfField{name: name, shape: swfOpt{inner}, def: "null"}
}

// swfSkipNone is `#[serde(default, skip_serializing_if = "Option::is_none")]`.
func swfSkipNone(name string, inner swfShape) swfField {
	return swfField{name: name, shape: swfOpt{inner}, def: "null", skipNull: true}
}

// swfDefault is `#[serde(default)]` with the default's JSON.
func swfDefault(name string, shape swfShape, def string) swfField {
	return swfField{name: name, shape: shape, def: def}
}

// swfWriteFields appends `"name":value` for each field to out, reading the
// values from obj. first says whether a comma is needed before the first one.
func swfWriteFields(out []byte, first bool, fields []swfField, obj map[string]json.RawMessage) ([]byte, error) {
	for _, f := range fields {
		raw, ok := obj[f.name]
		for _, a := range f.aliases {
			if !ok {
				raw, ok = obj[a]
			}
		}
		var value []byte
		if ok {
			v, err := f.shape.reshape(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.name, err)
			}
			value = v
		} else if f.def == "" {
			return nil, fmt.Errorf("missing field `%s`", f.name)
		} else {
			value = []byte(f.def)
		}
		if f.skipNull && string(value) == "null" || f.skipFalse && string(value) == "false" {
			continue
		}
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, swfJSONString(f.name)...)
		out = append(out, ':')
		out = append(out, value...)
	}
	return out, nil
}

func swfObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("expected an object, got %s", raw)
	}
	return obj, nil
}

// swfStruct is a struct with named fields.
type swfStruct []swfField

func (t swfStruct) reshape(raw json.RawMessage) ([]byte, error) {
	obj, err := swfObject(raw)
	if err != nil {
		return nil, err
	}
	out, err := swfWriteFields([]byte{'{'}, true, t, obj)
	if err != nil {
		return nil, err
	}
	return append(out, '}'), nil
}

// swfVariant is one enum variant. unit is a variant without braces; a struct
// variant may still have no fields (`Name {}`).
type swfVariant struct {
	name    string
	aliases []string
	unit    bool
	fields  []swfField
}

func swfUnit(name string, aliases ...string) swfVariant {
	return swfVariant{name: name, aliases: aliases, unit: true}
}

func swfStructVariant(name string, fields ...swfField) swfVariant {
	return swfVariant{name: name, fields: fields}
}

func swfFindVariant(variants []swfVariant, name string) (swfVariant, error) {
	for _, v := range variants {
		if v.name == name {
			return v, nil
		}
		for _, a := range v.aliases {
			if a == name {
				return v, nil
			}
		}
	}
	names := make([]string, len(variants))
	for i, v := range variants {
		names[i] = "`" + v.name + "`"
	}
	return swfVariant{}, fmt.Errorf("unknown variant `%s`, expected one of %s", name, strings.Join(names, ", "))
}

// swfTagged is an internally tagged enum (`#[serde(tag = "...")]`): the tag
// first, then the variant's fields.
type swfTagged struct {
	tag      string
	variants []swfVariant
}

func (t swfTagged) reshape(raw json.RawMessage) ([]byte, error) {
	obj, err := swfObject(raw)
	if err != nil {
		return nil, err
	}
	tagRaw, ok := obj[t.tag]
	if !ok {
		return nil, fmt.Errorf("missing field `%s`", t.tag)
	}
	name, err := swfString(tagRaw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t.tag, err)
	}
	v, err := swfFindVariant(t.variants, name)
	if err != nil {
		return nil, err
	}
	out := append([]byte{'{'}, swfJSONString(t.tag)...)
	out = append(out, ':')
	out = append(out, swfJSONString(v.name)...)
	if out, err = swfWriteFields(out, false, v.fields, obj); err != nil {
		return nil, fmt.Errorf("%s: %w", v.name, err)
	}
	return append(out, '}'), nil
}

// swfExt is an externally tagged enum (serde's default): a unit variant is
// its name as a string, a struct variant is `{"Name":{fields}}`.
type swfExt []swfVariant

func (t swfExt) reshape(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		name, err := swfString(raw)
		if err != nil {
			return nil, err
		}
		v, err := swfFindVariant(t, name)
		if err != nil {
			return nil, err
		}
		if !v.unit {
			return nil, fmt.Errorf("variant `%s` needs its fields", v.name)
		}
		return swfJSONString(v.name), nil
	}
	obj, err := swfObject(raw)
	if err != nil {
		return nil, err
	}
	if len(obj) != 1 {
		return nil, fmt.Errorf("expected an object with a single variant key, got %s", raw)
	}
	for name, inner := range obj {
		v, err := swfFindVariant(t, name)
		if err != nil {
			return nil, err
		}
		if v.unit {
			// serde accepts `{"Name": null}` for a unit variant.
			if !swfIsNull(inner) {
				return nil, fmt.Errorf("variant `%s` takes no fields", v.name)
			}
			return swfJSONString(v.name), nil
		}
		fields, err := swfObject(inner)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", v.name, err)
		}
		out := append([]byte{'{'}, swfJSONString(v.name)...)
		out = append(out, ':', '{')
		if out, err = swfWriteFields(out, true, v.fields, fields); err != nil {
			return nil, fmt.Errorf("%s: %w", v.name, err)
		}
		return append(out, '}', '}'), nil
	}
	panic("unreachable")
}

// swfExtVariant splits the serde text of an externally tagged enum value
// into the variant name and its fields (nil for a unit variant).
func swfExtVariant(raw json.RawMessage) (string, map[string]json.RawMessage) {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		return name, nil
	}
	var obj map[string]map[string]json.RawMessage
	_ = json.Unmarshal(raw, &obj)
	for name, fields := range obj {
		return name, fields
	}
	return "", nil
}
