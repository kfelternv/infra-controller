package explorermodel

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// MAC addresses in the report are nettype.MAC values. They encode as the Rust
// mac_address crate does: an uppercase, colon separated string.

const (
	// Mellanox SFs and VFs report this value as their MAC address.
	mellanoxSfVfMacIn  = "ch:64"
	mellanoxSfVfMacOut = "00:00:00:00:00:64"
)

// SanitizedMAC is Rust's `carbide_network::sanitized_mac`: it drops every
// character that is not a hex digit and requires 12 to remain.
func SanitizedMAC(input string) (nettype.MAC, error) {
	var stripped strings.Builder
	for _, c := range input {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			stripped.WriteRune(c)
		}
	}
	s := stripped.String()
	if len(s) != 12 {
		return nettype.MAC{}, fmt.Errorf("invalid stripped MAC length: %d (input: %s, output: %s)", len(s), input, s)
	}
	return nettype.ParseMAC(s)
}

// ParseInputMAC is Rust's `deserialize_input_mac_to_address`: the Mellanox
// SF/VF placeholder and the empty string map to fixed addresses.
func ParseInputMAC(input string) (nettype.MAC, error) {
	switch input {
	case mellanoxSfVfMacIn:
		input = mellanoxSfVfMacOut
	case "":
		input = "00:00:00:00:00:00"
	}
	return nettype.ParseMAC(input)
}

// BaseMac is the base MAC a DPU reports. It renders without separators
// (`A088C208804C`) and parses from any form SanitizedMAC accepts.
type BaseMac nettype.MAC

// ParseBaseMac is Rust's `BaseMac::from_str`.
func ParseBaseMac(s string) (BaseMac, error) {
	m, err := SanitizedMAC(s)
	return BaseMac(m), err
}

// MAC returns the address (Rust `to_mac`).
func (b BaseMac) MAC() nettype.MAC { return nettype.MAC(b) }

func (b BaseMac) String() string {
	return fmt.Sprintf("%02X%02X%02X%02X%02X%02X", b[0], b[1], b[2], b[3], b[4], b[5])
}

func (b BaseMac) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

func (b *BaseMac) UnmarshalText(text []byte) error {
	m, err := ParseBaseMac(string(text))
	if err != nil {
		return err
	}
	*b = m
	return nil
}

// jsonMAC is a nettype.MAC with the mac_address crate's serde encoding.
type jsonMAC nettype.MAC

func (m jsonMAC) MarshalText() ([]byte, error) { return []byte(nettype.MAC(m).String()), nil }

func (m *jsonMAC) UnmarshalText(text []byte) error {
	v, err := nettype.ParseMAC(string(text))
	if err != nil {
		return err
	}
	*m = jsonMAC(v)
	return nil
}

func macString(m *nettype.MAC) *string {
	if m == nil {
		return nil
	}
	return Ptr(m.String())
}

// jsonIP is an IP address with Rust's `IpAddr` serde encoding.
type jsonIP netip.Addr

func (a jsonIP) MarshalText() ([]byte, error) {
	if !netip.Addr(a).IsValid() {
		return nil, fmt.Errorf("invalid IP address")
	}
	return []byte(netip.Addr(a).String()), nil
}

func (a *jsonIP) UnmarshalText(text []byte) error {
	v, ok := nettype.ParseIP(string(text))
	if !ok {
		return fmt.Errorf("invalid IP address syntax")
	}
	*a = jsonIP(v)
	return nil
}

// lossyIPs is `Vec<IpAddr>` with `deserialize_ip_addr_vec_lossy`: null reads
// as empty and entries that do not parse are dropped.
type lossyIPs []netip.Addr

func (l lossyIPs) MarshalJSON() ([]byte, error) {
	out := make([]jsonIP, len(l))
	for i, a := range l {
		out[i] = jsonIP(a)
	}
	return marshalNoEscape(out)
}

func (l *lossyIPs) UnmarshalJSON(data []byte) error {
	var raw []string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := lossyIPs{}
	for _, s := range raw {
		if a, ok := nettype.ParseIP(s); ok {
			out = append(out, a)
		}
	}
	*l = out
	return nil
}
