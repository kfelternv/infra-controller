package bmcexplorer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// jmap is one decoded JSON object. Redfish payloads are read through these
// accessors instead of typed schema structs; see the package deviations note
// in explorer.go.
type jmap = map[string]any

func decodeJSON(data []byte) (any, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing characters")
	}
	return v, nil
}

func asMap(v any) jmap {
	m, _ := v.(map[string]any)
	return m
}

// jObj returns the object at key, nil when absent, null or not an object.
func jObj(m jmap, key string) jmap {
	if m == nil {
		return nil
	}
	return asMap(m[key])
}

// jPath walks nested objects.
func jPath(m jmap, keys ...string) jmap {
	for _, k := range keys {
		m = jObj(m, k)
		if m == nil {
			return nil
		}
	}
	return m
}

// jStr returns the string at key; ok is false when absent, null or not a
// string (Rust's Option<Option<String>> flattened).
func jStr(m jmap, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok
}

func jStrPtr(m jmap, key string) *string {
	if s, ok := jStr(m, key); ok {
		return &s
	}
	return nil
}

func jBool(m jmap, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	b, ok := m[key].(bool)
	return b, ok
}

func jBoolPtr(m jmap, key string) *bool {
	if b, ok := jBool(m, key); ok {
		return &b
	}
	return nil
}

// jInt returns the integer at key; ok is false unless it is a whole number.
func jInt(m jmap, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	f, ok := m[key].(float64)
	if !ok || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

func jArr(m jmap, key string) ([]any, bool) {
	if m == nil {
		return nil, false
	}
	a, ok := m[key].([]any)
	return a, ok
}

func jHas(m jmap, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	return ok && v != nil
}

// odataID is the "@odata.id" of an object.
func odataID(m jmap) string {
	s, _ := jStr(m, "@odata.id")
	return s
}

// lastSegment is the last non-empty path segment of an odata id.
func lastSegment(id string) string {
	id = strings.TrimRight(id, "/")
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		return id[i+1:]
	}
	return id
}

// httpStatusDisplay is http::StatusCode's Display: "403 Forbidden".
func httpStatusDisplay(code int) string {
	reason := http.StatusText(code)
	if reason == "" {
		reason = "<unknown status code>"
	}
	return fmt.Sprintf("%d %s", code, reason)
}

// rustDebugStr is Rust's `{:?}` of a str, for messages Core formats that way.
func rustDebugStr(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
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
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// rustDebugOptStr is `{:?}` of Option<&str>.
func rustDebugOptStr(s *string) string {
	if s == nil {
		return "None"
	}
	return "Some(" + rustDebugStr(*s) + ")"
}

// rustDebugOptBool is `{:?}` of Option<bool>.
func rustDebugOptBool(b *bool) string {
	if b == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%t)", *b)
}

func ptr[T any](v T) *T { return &v }
