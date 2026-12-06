package core

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// --- gRPC status mapping (crates/api-core/src/errors.rs:848-938) -------------

func invalidArg(format string, a ...any) error {
	return status.Error(codes.InvalidArgument, fmt.Sprintf(format, a...))
}

func notFound(kind, id string) error {
	return status.Errorf(codes.NotFound, "%s not found: %s", kind, id)
}

func alreadyExists(kind, id string) error {
	return status.Errorf(codes.AlreadyExists, "%s already exists: %s", kind, id)
}

func failedPrecondition(format string, a ...any) error {
	return status.Error(codes.FailedPrecondition, fmt.Sprintf(format, a...))
}

func internalf(format string, a ...any) error {
	return status.Error(codes.Internal, "internal error: "+fmt.Sprintf(format, a...))
}

const pgUniqueViolation = "23505"

// uniqueViolation returns the violated constraint name when err is a Postgres
// unique violation.
func uniqueViolation(err error) (string, bool) {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == pgUniqueViolation {
		return pg.ConstraintName, true
	}
	return "", false
}

// dbErr maps any SQL error the way Core's DatabaseError does.
func dbErr(err error) error {
	if s, ok := status.FromError(err); ok && s.Code() != codes.Unknown {
		return err
	}
	if _, ok := uniqueViolation(err); ok {
		return status.Error(codes.Internal, "internal database error: duplicate key value violates unique constraint")
	}
	return status.Error(codes.Internal, "internal database error")
}

// --- MAC addresses (Rust mac_address 1.1.8) --------------------------------

type mac [6]byte

var (
	errMACLength = errors.New("invalid length")
	errMACDigit  = errors.New("invalid digit")
)

// String is the crate's Display: uppercase, colon separated.
func (m mac) String() string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", m[0], m[1], m[2], m[3], m[4], m[5])
}

func (m mac) hw() net.HardwareAddr { return net.HardwareAddr(m[:]) }

func parseHexByte(s string) (byte, error) {
	// u8::from_str_radix(s, 16): optional '+', at least one hex digit.
	s = strings.TrimPrefix(s, "+")
	if s == "" {
		return 0, errMACDigit
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return 0, errMACDigit
		}
	}
	v, err := strconv.ParseUint(s, 16, 8)
	if err != nil {
		return 0, errMACDigit
	}
	return byte(v), nil
}

func parseMAC(s string) (mac, error) {
	var m mac
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return m, errMACLength
		}
	}
	switch len(s) {
	case 17:
		segs := splitAny(s, ":-")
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
		return m, errMACLength
	}
	return m, nil
}

func splitAny(s, seps string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(seps, s[i]) >= 0 {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// mustMAC decodes a macaddr value read back from Postgres.
func mustMAC(s string) (mac, error) {
	m, err := parseMAC(s)
	if err != nil {
		return m, fmt.Errorf("macaddr %q from database: %w", s, err)
	}
	return m, nil
}

func hwList(ms []mac) []net.HardwareAddr {
	out := make([]net.HardwareAddr, len(ms))
	for i, m := range ms {
		out[i] = m.hw()
	}
	return out
}

// --- UUIDs -------------------------------------------------------------------

// parseUUID accepts what Rust `Uuid::parse_str` accepts (hyphenated, simple,
// braced, urn) and returns the lowercase hyphenated form.
func parseUUID(s string) (string, bool) {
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

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}

// --- IP addresses ------------------------------------------------------------

// parseIP follows Rust `IpAddr::from_str`: no zones, no IPv4 leading zeros.
func parseIP(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, false
	}
	return a, true
}

// identifiesSingleInterface is Core's check that an address is not
// unspecified, multicast or the IPv4 limited broadcast, after unmapping
// IPv4-mapped IPv6.
func identifiesSingleInterface(a netip.Addr) bool {
	a = a.Unmap()
	if a.IsUnspecified() || a.IsMulticast() {
		return false
	}
	return a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// dbIP decodes an inet value read back as text ("10.0.0.1" or "10.0.0.1/32").
func dbIP(s string) (netip.Addr, error) {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	return netip.ParseAddr(s)
}

func ipArg(a *netip.Addr) any {
	if a == nil {
		return nil
	}
	return *a
}

// --- Metadata (crates/rpc/src/model/metadata.rs, crates/api-model/src/metadata.rs)

type metadata struct {
	Name        string
	Description string
	Labels      map[string]string
	order       []string // request order, for validation messages
}

func metadataFromProto(m *pb.Metadata) (metadata, error) {
	out := metadata{Labels: map[string]string{}}
	if m == nil {
		return out, nil
	}
	out.Name, out.Description = m.GetName(), m.GetDescription()
	for _, l := range m.GetLabels() {
		if _, dup := out.Labels[l.GetKey()]; dup {
			return out, invalidArg("label is not valid: Duplicate key found: %s", l.GetKey())
		}
		out.Labels[l.GetKey()] = l.GetValue()
		out.order = append(out.order, l.GetKey())
	}
	return out, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// validate is `Metadata::validate(false)`. It returns the bare message.
func (m metadata) validate() error {
	if len(m.Name) > 256 {
		return fmt.Errorf("Name must be between 0 and 256 characters long, got %d characters", len(m.Name))
	}
	if !isASCII(m.Name) {
		return fmt.Errorf("Name '%s' must contain ASCII characters only", m.Name)
	}
	if len(m.Description) > 1024 {
		return fmt.Errorf("Description must be between 0 and 1024 characters long, got %d characters", len(m.Description))
	}
	for _, k := range m.order {
		v := m.Labels[k]
		switch {
		case !isASCII(k):
			return fmt.Errorf("Label key '%s' must contain ASCII characters only", k)
		case len(k) > 255:
			return fmt.Errorf("Label key '%s' is too long (max 255 characters)", k)
		case k == "":
			return errors.New("Label key cannot be empty.")
		case len(v) > 255:
			return fmt.Errorf("Label value '%s' for key '%s' is too long (max 255 characters)", v, k)
		}
	}
	if len(m.Labels) > 16 {
		return fmt.Errorf("Cannot have more than 16 labels, got %d", len(m.Labels))
	}
	return nil
}

func (m metadata) labelsJSON() string {
	b, _ := json.Marshal(m.Labels)
	return string(b)
}

// metadataToProto maps stored metadata back. Core emits labels in hash order;
// this port sorts them by key.
func metadataToProto(name, description, labelsJSON string) (*pb.Metadata, error) {
	labels := map[string]string{}
	if labelsJSON != "" {
		if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := &pb.Metadata{Name: name, Description: description}
	for _, k := range keys {
		l := &pb.Label{Key: k}
		if v := labels[k]; v != "" {
			l.Value = &v
		}
		out.Labels = append(out.Labels, l)
	}
	return out, nil
}

func strPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

func rackIDPtr(s sql.NullString) *pb.RackId {
	if !s.Valid {
		return nil
	}
	return &pb.RackId{Id: s.String}
}

func nullable(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
