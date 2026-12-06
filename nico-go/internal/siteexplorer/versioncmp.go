package siteexplorer

import (
	"strconv"
	"strings"
	"unicode"
)

// versionPart is a `version_compare::Part`: a number or a text.
type versionPart struct {
	isNumber bool
	number   int32
	text     string
}

// isAlphanumeric approximates Rust's `char::is_alphanumeric` (Alphabetic or
// Numeric). The two agree on ASCII, which is what firmware versions use.
func isAlphanumeric(c rune) bool {
	return unicode.IsLetter(c) || unicode.IsNumber(c)
}

// parseI32 is Rust's `str::parse::<i32>` for a part made of alphanumeric
// characters: ASCII digits only, within range.
func parseI32(s string) (int32, bool) {
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(n), true
}

// splitVersion is version-compare 0.2.1's `split_version_str` without a
// manifest. ok is false when parts were parsed but none is a number.
func splitVersion(version string) (parts []versionPart, ok bool) {
	for _, part := range strings.FieldsFunc(version, func(c rune) bool { return !isAlphanumeric(c) }) {
		if n, isNumber := parseI32(part); isNumber {
			parts = append(parts, versionPart{isNumber: true, number: n})
			continue
		}
		// A number suffixed by text is split into a number and a text; if
		// the number overflows, the whole part is text.
		chars := []rune(part)
		splitAt := -1
		for i := 0; i < len(chars)-1 && i < len(part)-1; i++ {
			if chars[i] < '0' || chars[i] > '9' {
				break
			}
			if unicode.IsLetter(chars[i+1]) {
				splitAt = i
				break
			}
		}
		if splitAt >= 0 {
			if n, isNumber := parseI32(string(chars[:splitAt+1])); isNumber {
				parts = append(parts,
					versionPart{isNumber: true, number: n},
					versionPart{text: string(chars[splitAt+1:])})
			} else {
				parts = append(parts, versionPart{text: part})
			}
			continue
		}
		parts = append(parts, versionPart{text: part})
	}
	if len(parts) == 0 {
		return parts, true
	}
	for _, p := range parts {
		if p.isNumber {
			return parts, true
		}
	}
	return nil, false
}

// compareVersionParts is `compare_iter` without a manifest: -1, 0 or 1.
func compareVersionParts(a, b []versionPart) int {
	for i, part := range a {
		if i >= len(b) {
			switch {
			case part.isNumber && part.number == 0:
				// Only a zero left on the lhs: keep going.
				continue
			case !part.isNumber:
				// Only text left on the lhs: it is less.
				return -1
			}
			return 1
		}
		other := b[i]
		switch {
		case part.isNumber && other.isNumber:
			if part.number != other.number {
				if part.number < other.number {
					return -1
				}
				return 1
			}
		case !part.isNumber && !other.isNumber:
			if c := strings.Compare(strings.ToLower(part.text), strings.ToLower(other.text)); c != 0 {
				return c
			}
		}
		// A number against a text is not ordered without GNU ordering.
	}
	if len(b) > len(a) {
		return -compareVersionParts(b[len(a):], nil)
	}
	return 0
}

// versionsEqual is `version_compare::compare_to(a, b, Cmp::Eq)`. ok is false
// when either string is not a version (Rust `Err(())`).
func versionsEqual(a, b string) (equal bool, ok bool) {
	pa, okA := splitVersion(a)
	pb, okB := splitVersion(b)
	if !okA || !okB {
		return false, false
	}
	return compareVersionParts(pa, pb) == 0, true
}
