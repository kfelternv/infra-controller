package machinecreator

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Port of the part of the version-compare crate (0.2.1, default manifest)
// that `BmcInfo::supports_bfb_install` uses. machinemodel's
// BmcInfo.SupportsBfbInstall compares dotted decimal versions only and
// refuses real BlueField firmware versions such as "24.10-17".

// versionPart is version_compare::Part: a number or a text.
type versionPart struct {
	number   int32
	text     string
	isNumber bool
}

// splitVersion is `split_version_str(version, None)`; ok is false where the
// crate returns None (parts without any number).
func splitVersion(version string) (parts []versionPart, ok bool) {
	for _, part := range strings.FieldsFunc(version, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) }) {
		if n, err := strconv.ParseInt(part, 10, 32); err == nil {
			parts = append(parts, versionPart{number: int32(n), isNumber: true})
			continue
		}
		// Split a leading number from the text that follows it ("1a").
		digits := 0
		for digits < len(part)-1 && part[digits] >= '0' && part[digits] <= '9' {
			digits++
		}
		// Only the last digit of the run can be followed by a letter.
		if digits > 0 {
			if next, _ := utf8.DecodeRuneInString(part[digits:]); unicode.IsLetter(next) {
				if n, err := strconv.ParseInt(part[:digits], 10, 32); err == nil {
					parts = append(parts, versionPart{number: int32(n), isNumber: true}, versionPart{text: part[digits:]})
				} else {
					parts = append(parts, versionPart{text: part})
				}
				continue
			}
		}
		parts = append(parts, versionPart{text: part})
	}
	hasNumber := false
	for _, p := range parts {
		hasNumber = hasNumber || p.isNumber
	}
	return parts, len(parts) == 0 || hasNumber
}

// compareVersionParts is `compare_iter` with no manifest: -1, 0 or 1.
func compareVersionParts(lhs, rhs []versionPart) int {
	for i, part := range lhs {
		if i >= len(rhs) {
			switch {
			case part.isNumber && part.number == 0:
				continue
			case !part.isNumber:
				return -1
			default:
				return 1
			}
		}
		other := rhs[i]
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
	}
	if len(rhs) > len(lhs) {
		return -compareVersionParts(rhs[len(lhs):], nil)
	}
	return 0
}

// supportsBfbInstall is `BmcInfo::supports_bfb_install`: BMC firmware at
// least 24.10 after dropping the "bf4-"/"bf-" generation prefix.
func supportsBfbInstall(firmwareVersion *string) bool {
	if firmwareVersion == nil {
		return false
	}
	v := strings.ToLower(*firmwareVersion)
	v = strings.ReplaceAll(v, "bf4-", "")
	v = strings.ReplaceAll(v, "bf-", "")
	have, ok := splitVersion(v)
	if !ok {
		return false
	}
	want, _ := splitVersion("24.10")
	return compareVersionParts(have, want) >= 0
}
