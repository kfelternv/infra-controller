package explorermodel

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Port of crates/api-model/src/pci.rs (the UEFI half) and `UefiDevicePath`.

var (
	// Not anchored at start: GB300/Grace UEFI device paths can prefix PciRoot
	// with vendor and memory-mapped nodes.
	pciRootRegex = regexp.MustCompile(`PciRoot\(([^)]*)\)`)
	pciNodeRegex = regexp.MustCompile(`/Pci\(([^)]*)\)`)
)

// UefiDevicePath is a UEFI PCI device path in its stored, normalized
// dotted-decimal form (`17.1.0.0.10`). It encodes as a plain JSON string.
type UefiDevicePath string

// ParseUefiDevicePath is Rust's `UefiDevicePath::from_str`: it normalizes a
// raw path such as `PciRoot(0x11)/Pci(0x1,0x0)/Pci(0x0,0xa)/MAC(...)`.
func ParseUefiDevicePath(s string) (UefiDevicePath, error) {
	components, err := parseUefiComponents(s)
	if err != nil {
		return "", fmt.Errorf("could not parse PCI device path %s: %w", s, err)
	}
	parts := make([]string, len(components))
	for i, c := range components {
		parts[i] = strconv.FormatUint(uint64(c), 10)
	}
	return UefiDevicePath(strings.Join(parts, ".")), nil
}

// parseRustU32 follows `u32::from_str_radix`, which accepts one leading `+`.
func parseRustU32(s string, base int) (uint32, error) {
	digits := strings.TrimPrefix(s, "+")
	if digits == "" || strings.ContainsAny(digits, "+-_") {
		return 0, fmt.Errorf("invalid digit found in string")
	}
	v, err := strconv.ParseUint(digits, base, 32)
	if err != nil {
		return 0, err
	}
	return uint32(v), nil
}

func parseUefiGroup(group string) ([]uint32, error) {
	var out []uint32
	for _, component := range strings.Split(group, ",") {
		hexadecimal := component
		if h, ok := strings.CutPrefix(component, "0x"); ok {
			hexadecimal = h
		} else if h, ok := strings.CutPrefix(component, "0X"); ok {
			hexadecimal = h
		}
		v, err := parseRustU32(hexadecimal, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid hexadecimal PCI component `%s`", component)
		}
		out = append(out, v)
	}
	return out, nil
}

func parseUefiComponents(path string) ([]uint32, error) {
	// A trailing MAC node is not part of the PCI topology.
	withoutMac := path
	if i := strings.LastIndex(path, "/MAC"); i >= 0 {
		withoutMac = path[:i]
	}
	root := pciRootRegex.FindStringSubmatch(withoutMac)
	if root == nil {
		return nil, fmt.Errorf("missing UEFI PciRoot node")
	}
	components, err := parseUefiGroup(root[1])
	if err != nil {
		return nil, err
	}
	hops := pciNodeRegex.FindAllStringSubmatch(withoutMac, -1)
	if len(hops) == 0 {
		return nil, fmt.Errorf("missing pci node after UEFI PciRoot")
	}
	for _, hop := range hops {
		group, err := parseUefiGroup(hop[1])
		if err != nil {
			return nil, err
		}
		components = append(components, group...)
	}
	return components, nil
}

// orderingKey is Rust's `UefiPciOrderingKey::from_normalized_uefi_path`: the
// numeric components with trailing zeros removed, compared lexicographically.
func (p UefiDevicePath) orderingKey() ([]uint32, error) {
	if p == "" {
		return nil, fmt.Errorf("missing UEFI PciRoot node")
	}
	var components []uint32
	for _, component := range strings.Split(string(p), ".") {
		v, err := parseRustU32(component, 10)
		if err != nil {
			return nil, fmt.Errorf("invalid decimal PCI component `%s`", component)
		}
		if v > math.MaxInt32 {
			return nil, fmt.Errorf("normalized UEFI PCI component `%s` exceeds the supported ordering range", component)
		}
		components = append(components, v)
	}
	if len(components) == 1 {
		return nil, fmt.Errorf("missing pci node after UEFI PciRoot")
	}
	for len(components) > 1 && components[len(components)-1] == 0 {
		components = components[:len(components)-1]
	}
	return components, nil
}

func compareOrderingKeys(a, b []uint32) int { return slices.Compare(a, b) }
