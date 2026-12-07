package machinemodel

import (
	"strconv"
	"strings"
	"unicode"
)

// readyVersionPart is version_compare::Part: a number or a text part.
type readyVersionPart struct {
	isNumber bool
	number   int32
	text     string
}

// readySplitVersion is version_compare's split_version_str without a
// manifest (version-compare 0.2.1, version.rs): the text is split on every
// non-alphanumeric character, empty parts are dropped, a part that parses as
// an i32 is a number, a part of digits followed by a letter is split into a
// number and a text, anything else is a text. ok is false when there are
// parts and none is a number.
func readySplitVersion(version string) (parts []readyVersionPart, ok bool) {
	for _, part := range strings.FieldsFunc(version, func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsNumber(c)
	}) {
		if n, err := strconv.ParseInt(part, 10, 32); err == nil {
			parts = append(parts, readyVersionPart{isNumber: true, number: int32(n)})
			continue
		}
		// The first position, among the leading ASCII digits and short of
		// the last byte, whose next character is alphabetic.
		runes := []rune(part)
		splitAt := -1
		for i := 0; i < len(runes)-1 && i < len(part)-1; i++ {
			if runes[i] < '0' || runes[i] > '9' {
				break
			}
			if unicode.IsLetter(runes[i+1]) {
				splitAt = i
				break
			}
		}
		if splitAt >= 0 {
			if n, err := strconv.ParseInt(string(runes[:splitAt+1]), 10, 32); err == nil {
				parts = append(parts,
					readyVersionPart{isNumber: true, number: int32(n)},
					readyVersionPart{text: string(runes[splitAt+1:])})
			} else {
				parts = append(parts, readyVersionPart{text: part})
			}
			continue
		}
		parts = append(parts, readyVersionPart{text: part})
	}
	if len(parts) > 0 {
		anyNumber := false
		for _, p := range parts {
			anyNumber = anyNumber || p.isNumber
		}
		if !anyNumber {
			return nil, false
		}
	}
	return parts, true
}

// readyCompareVersionParts is version_compare's compare_iter without a
// manifest: -1, 0 or 1.
func readyCompareVersionParts(a, b []readyVersionPart) int {
	i := 0
	for ; i < len(a); i++ {
		if i >= len(b) {
			switch {
			case a[i].isNumber && a[i].number == 0:
				continue
			case !a[i].isNumber:
				return -1
			}
			return 1
		}
		switch {
		case a[i].isNumber && b[i].isNumber:
			if a[i].number != b[i].number {
				if a[i].number < b[i].number {
					return -1
				}
				return 1
			}
		case !a[i].isNumber && !b[i].isNumber:
			if c := strings.Compare(strings.ToLower(a[i].text), strings.ToLower(b[i].text)); c != 0 {
				return c
			}
		}
		// A number against a text is not compared.
	}
	if i < len(b) {
		return -readyCompareVersionParts(b[i:], nil)
	}
	return 0
}

// ReadySupportsBfbInstall is BmcInfo::supports_bfb_install (bmc_info.rs:41):
// the firmware version, lowercased and without the "bf4-"/"bf-" generation
// prefix, is >= 24.10 by version_compare::compare_to; a missing or
// unparseable version does not support it.
func (b BmcInfo) ReadySupportsBfbInstall() bool {
	if b.FirmwareVersion == nil {
		return false
	}
	v := strings.ToLower(*b.FirmwareVersion)
	v = strings.ReplaceAll(v, "bf4-", "")
	v = strings.ReplaceAll(v, "bf-", "")
	have, ok := readySplitVersion(v)
	if !ok {
		return false
	}
	want, _ := readySplitVersion("24.10")
	return readyCompareVersionParts(have, want) >= 0
}
