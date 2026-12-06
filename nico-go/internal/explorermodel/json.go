// Package explorermodel is the Go port of NICo Core's site explorer report
// model (crates/api-model/src/site_explorer/mod.rs and the types it embeds).
//
// The JSON produced here is stored in explored_endpoints.exploration_report
// and read back by SQL and by other components, so every type encodes exactly
// what Rust's serde derives produce: the same keys, the same enum spellings,
// `null` where Rust writes `None` without `skip_serializing_if`, an omitted key
// where Rust skips, and `[]` (never `null`) for a `Vec`. Struct fields are
// declared in the Rust declaration order so the encoded bytes match
// serde_json's output too.
//
// Zero values of the enum types are the Rust `Default` variants, so a
// zero-valued Go struct encodes as the Rust `Default::default()` value.
package explorermodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Ptr returns a pointer to v. Rust `Option<T>` fields are pointers here.
func Ptr[T any](v T) *T { return &v }

// decodeObject decodes a JSON object into dst after applying serde's
// requiredness rules, which encoding/json does not have:
//   - required: the key must be present and not null (a non-Option field
//     without `#[serde(default)]`),
//   - present: the key must be present, null allowed (an Option field with
//     `deserialize_with` and no `default`).
//
// dst must be a pointer to a type without an UnmarshalJSON method.
func decodeObject(data []byte, typeName string, dst any, required []string, present ...string) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("%s: %w", typeName, err)
	}
	if keys == nil {
		return fmt.Errorf("%s: invalid type: null, expected struct %s", typeName, typeName)
	}
	for _, k := range required {
		v, ok := keys[k]
		if !ok {
			return fmt.Errorf("%s: missing field `%s`", typeName, k)
		}
		if isNull(v) {
			return fmt.Errorf("%s: field `%s` must not be null", typeName, k)
		}
	}
	for _, k := range present {
		if _, ok := keys[k]; !ok {
			return fmt.Errorf("%s: missing field `%s`", typeName, k)
		}
	}
	// serde matches keys exactly and ignores unknown ones; encoding/json
	// would also accept a key that differs only in case. Drop every key that
	// is not an exact field name before decoding.
	names := jsonFieldNames(reflect.TypeOf(dst).Elem())
	for k := range keys {
		if !names[k] {
			delete(keys, k)
		}
	}
	exact, err := json.Marshal(keys)
	if err != nil {
		return fmt.Errorf("%s: %w", typeName, err)
	}
	if err := json.Unmarshal(exact, dst); err != nil {
		return fmt.Errorf("%s: %w", typeName, err)
	}
	return nil
}

var fieldNameCache sync.Map // reflect.Type -> map[string]bool

// jsonFieldNames returns the JSON keys of a struct type, following embedded
// structs.
func jsonFieldNames(t reflect.Type) map[string]bool {
	if cached, ok := fieldNameCache.Load(t); ok {
		return cached.(map[string]bool)
	}
	names := map[string]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag, hasTag := f.Tag.Lookup("json")
			name, _, _ := strings.Cut(tag, ",")
			if f.Anonymous && name == "" {
				walk(f.Type)
				continue
			}
			if !f.IsExported() || tag == "-" {
				continue
			}
			if !hasTag || name == "" {
				name = f.Name
			}
			names[name] = true
		}
	}
	walk(t)
	fieldNameCache.Store(t, names)
	return names
}

// decodeFresh is decodeObject after resetting *dst to its zero value, so a
// decode never keeps fields from a previous value (serde builds a new value).
func decodeFresh(data []byte, typeName string, dst any, required []string, present ...string) error {
	reflect.ValueOf(dst).Elem().SetZero()
	return decodeObject(data, typeName, dst, required, present...)
}

func trimSpace(s string) string { return strings.TrimSpace(s) }

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// objectWriter writes a JSON object key by key, in call order.
type objectWriter struct {
	buf bytes.Buffer
	n   int
	err error
}

func (w *objectWriter) field(key string, v any) {
	if w.err != nil {
		return
	}
	b, err := marshalNoEscape(v)
	if err != nil {
		w.err = err
		return
	}
	if w.n == 0 {
		w.buf.WriteByte('{')
	} else {
		w.buf.WriteByte(',')
	}
	w.n++
	kb, _ := marshalNoEscape(key)
	w.buf.Write(kb)
	w.buf.WriteByte(':')
	w.buf.Write(b)
}

func (w *objectWriter) bytes() ([]byte, error) {
	if w.err != nil {
		return nil, w.err
	}
	if w.n == 0 {
		return []byte("{}"), nil
	}
	w.buf.WriteByte('}')
	return w.buf.Bytes(), nil
}

// marshalNoEscape encodes without HTML escaping, as serde_json does.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Marshal encodes v the way serde_json::to_string does: compact, without
// HTML escaping. Use it (not json.Marshal) when the exact bytes matter;
// json.Marshal differs only in escaping `<`, `>` and `&` inside strings.
func Marshal(v any) ([]byte, error) { return marshalNoEscape(v) }

// enumText and enumParse implement serde's unit-variant enum encoding for the
// int-backed enums of this package.
func enumText(names []string, v int, typeName string) ([]byte, error) {
	if v < 0 || v >= len(names) {
		return nil, fmt.Errorf("%s: invalid value %d", typeName, v)
	}
	return []byte(names[v]), nil
}

func enumParse(names []string, text []byte, typeName string) (int, error) {
	s := string(text)
	for i, n := range names {
		if n == s {
			return i, nil
		}
	}
	return 0, fmt.Errorf("unknown variant `%s`, expected one of %s for %s", s, "`"+strings.Join(names, "`, `")+"`", typeName)
}

// rustDebugStr renders s as Rust's `{:?}` does for a `str`.
func rustDebugStr(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	first := true
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			// Rust escapes characters that are not printable, and a
			// grapheme-extending character only at the start of the string.
			if !unicode.IsPrint(r) || (first && unicode.Is(unicode.Mn, r)) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
		first = false
	}
	b.WriteByte('"')
	return b.String()
}

// rustDebugOptStr renders an `Option<String>` as `{:?}` does.
func rustDebugOptStr(s *string) string {
	if s == nil {
		return "None"
	}
	return "Some(" + rustDebugStr(*s) + ")"
}

func trimmedNonEmpty(s *string) (string, bool) {
	if s == nil {
		return "", false
	}
	t := strings.TrimSpace(*s)
	return t, t != ""
}
