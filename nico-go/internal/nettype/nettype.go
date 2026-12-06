// Package nettype holds the value types shared by the nico-go packages: MAC
// addresses with Core's formatting, UUIDs, and IP parsing with Rust's rules.
package nettype

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// MAC is a 6-byte hardware address. Its String form matches the Rust
// mac_address crate's Display: uppercase, colon separated.
type MAC [6]byte

var (
	ErrMACLength = errors.New("invalid length")
	ErrMACDigit  = errors.New("invalid digit")
)

func (m MAC) String() string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", m[0], m[1], m[2], m[3], m[4], m[5])
}

// HW returns the value pgx binds to a macaddr parameter.
func (m MAC) HW() net.HardwareAddr { return net.HardwareAddr(m[:]) }

func parseHexByte(s string) (byte, error) {
	s = strings.TrimPrefix(s, "+")
	if s == "" {
		return 0, ErrMACDigit
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return 0, ErrMACDigit
		}
	}
	v, err := strconv.ParseUint(s, 16, 8)
	if err != nil {
		return 0, ErrMACDigit
	}
	return byte(v), nil
}

// ParseMAC follows mac_address 1.1.8 `from_str`: 17 characters split on ':'
// or '-', or 12 hex digits.
func ParseMAC(s string) (MAC, error) {
	var m MAC
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return m, ErrMACLength
		}
	}
	switch len(s) {
	case 17:
		var segs []string
		start := 0
		for i := 0; i < len(s); i++ {
			if s[i] == ':' || s[i] == '-' {
				segs = append(segs, s[start:i])
				start = i + 1
			}
		}
		segs = append(segs, s[start:])
		for i := 0; i < 6 && i < len(segs); i++ {
			b, err := parseHexByte(segs[i])
			if err != nil {
				return m, err
			}
			m[i] = b
		}
	case 12:
		for i := 0; i < 6; i++ {
			b, err := parseHexByte(s[2*i : 2*i+2])
			if err != nil {
				return m, err
			}
			m[i] = b
		}
	default:
		return m, ErrMACLength
	}
	return m, nil
}

// ParseUUID accepts what Rust `Uuid::parse_str` accepts (hyphenated, simple,
// braced, urn) and returns the lowercase hyphenated form.
func ParseUUID(s string) (string, bool) {
	t := s
	if strings.HasPrefix(t, "urn:uuid:") {
		t = t[len("urn:uuid:"):]
	} else if len(t) >= 2 && t[0] == '{' && t[len(t)-1] == '}' {
		t = t[1 : len(t)-1]
	}
	switch len(t) {
	case 36:
		if t[8] != '-' || t[13] != '-' || t[18] != '-' || t[23] != '-' {
			return "", false
		}
		t = t[0:8] + t[9:13] + t[14:18] + t[19:23] + t[24:]
	case 32:
	default:
		return "", false
	}
	b, err := hex.DecodeString(t)
	if err != nil || len(b) != 16 {
		return "", false
	}
	return formatUUID(b), true
}

func formatUUID(b []byte) string {
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// NewUUID returns a random version 4 UUID.
func NewUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}

// ParseIP follows Rust `IpAddr::from_str`: no zones, no IPv4 leading zeros.
func ParseIP(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, false
	}
	return a, true
}

// DBIP decodes an inet value read from Postgres as text, with or without a
// prefix length.
func DBIP(s string) (netip.Addr, error) {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	return netip.ParseAddr(s)
}
