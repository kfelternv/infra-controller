// Package configversion is NICo Core's ConfigVersion
// (crates/config-version/src/lib.rs): a version number plus the time the
// version was set, stored everywhere as the string "V{n}-T{micros}".
package configversion

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ConfigVersion is the version of any configuration that is applied in the
// system. It is comparable with ==, like the Rust type's derived Eq.
type ConfigVersion struct {
	// versionNr alone identifies the version. Version number 0 is never
	// used for a valid version.
	versionNr uint64
	// timestampMicros is the time of the last increment, in microseconds
	// since the Unix epoch. Core only stores microsecond precision.
	timestampMicros int64
}

// Change is Core's ConfigVersionChange: change to New only if the stored
// version is Current.
type Change struct {
	Current ConfigVersion
	New     ConfigVersion
}

// Versioned is a value that is accompanied by a version.
type Versioned[T any] struct {
	Value   T
	Version ConfigVersion
}

// NewVersioned wraps a value and its version.
func NewVersioned[T any](value T, version ConfigVersion) Versioned[T] {
	return Versioned[T]{Value: value, Version: version}
}

// Take splits the value and the version.
func (v Versioned[T]) Take() (T, ConfigVersion) { return v.Value, v.Version }

// now is the current time truncated to the microsecond, as Core's now().
func now() int64 { return time.Now().UnixMicro() }

// FromParts builds a version from a number and a timestamp in microseconds
// since the Unix epoch.
func FromParts(versionNr uint64, timestampMicros int64) ConfigVersion {
	return ConfigVersion{versionNr: versionNr, timestampMicros: timestampMicros}
}

// Initial is the first version of any entity: number 1, timestamp now.
func Initial() ConfigVersion { return ConfigVersion{versionNr: 1, timestampMicros: now()} }

// New is a version with the given number and timestamp now.
func New(versionNr uint64) ConfigVersion {
	return ConfigVersion{versionNr: versionNr, timestampMicros: now()}
}

// Invalid is a version that should not match any valid version: number 0 at
// the Unix epoch.
func Invalid() ConfigVersion { return ConfigVersion{} }

// VersionNr returns the version number.
func (v ConfigVersion) VersionNr() uint64 { return v.versionNr }

// Timestamp returns when the version was changed, in UTC.
func (v ConfigVersion) Timestamp() time.Time { return time.UnixMicro(v.timestampMicros).UTC() }

// TimestampMicros returns the timestamp as stored: microseconds since the
// Unix epoch.
func (v ConfigVersion) TimestampMicros() int64 { return v.timestampMicros }

// Increment returns the next version: number plus one (wrapping, and never
// 0), timestamp now.
func (v ConfigVersion) Increment() ConfigVersion {
	nr := v.versionNr + 1
	if nr == 0 {
		nr = 1
	}
	return ConfigVersion{versionNr: nr, timestampMicros: now()}
}

// IncrementalChange is the compare-and-swap form of Increment. Unlike
// Increment it does not skip 0 on overflow; Core's version adds 1 without
// wrapping handling.
func (v ConfigVersion) IncrementalChange() Change {
	return Change{Current: v, New: ConfigVersion{versionNr: v.versionNr + 1, timestampMicros: now()}}
}

// String is the database format. Do not modify.
func (v ConfigVersion) String() string {
	return "V" + strconv.FormatUint(v.versionNr, 10) + "-T" + strconv.FormatInt(v.timestampMicros, 10)
}

// VersionString is the same as String.
func (v ConfigVersion) VersionString() string { return v.String() }

// SinceStateChange is the time since this version was entered. It is
// negative if the version's timestamp is in the future.
func (v ConfigVersion) SinceStateChange() time.Duration {
	return time.Since(v.Timestamp())
}

// SinceStateChangeHumanized is SinceStateChange as "2 hours and 14 minutes".
func (v ConfigVersion) SinceStateChangeHumanized() string {
	return FormatDuration(v.SinceStateChange())
}

// MinByTimestamp returns the smaller of two versions by timestamp, then by
// number.
func (v ConfigVersion) MinByTimestamp(other ConfigVersion) ConfigVersion {
	switch {
	case v.timestampMicros < other.timestampMicros:
		return v
	case v.timestampMicros > other.timestampMicros:
		return other
	case v.versionNr > other.versionNr:
		return other
	default:
		return v
	}
}

// ParseError is returned when parsing a version fails.
type ParseError struct {
	// Input is set for a format error.
	Input string
	// DateTime is true when the format was right but the timestamp is
	// outside the range Core's DateTime can hold.
	DateTime bool
	Secs     int64
	Nanos    uint32
}

func (e *ParseError) Error() string {
	if e.DateTime {
		return fmt.Sprintf("invalid date time: %d, %d", e.Secs, e.Nanos)
	}
	return "invalid version format: " + e.Input
}

// maxSecs is the last second chrono's DateTime<Utc> can represent
// (262142-12-31T23:59:59Z). Core rejects versions whose timestamp is later.
var maxSecs = time.Date(262142, 12, 31, 23, 59, 59, 0, time.UTC).Unix()

// parseU64 follows Rust's u64::from_str: decimal digits with an optional
// leading '+'.
func parseU64(s string) (uint64, bool) {
	if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// Parse reads the database format "V{n}-T{micros}". Surrounding whitespace
// is ignored. A negative timestamp is not accepted.
func Parse(s string) (ConfigVersion, error) {
	formatErr := &ParseError{Input: s}
	parts := strings.Split(strings.TrimSpace(s), "-")
	if len(parts) != 2 {
		return ConfigVersion{}, formatErr
	}
	nrStr, tsStr := parts[0], parts[1]
	if nrStr == "" || nrStr[0] != 'V' || tsStr == "" || tsStr[0] != 'T' {
		return ConfigVersion{}, formatErr
	}
	nr, ok := parseU64(nrStr[1:])
	if !ok {
		return ConfigVersion{}, formatErr
	}
	ts, ok := parseU64(tsStr[1:])
	if !ok {
		return ConfigVersion{}, formatErr
	}
	secs := int64(ts / 1_000_000)
	usecs := ts % 1_000_000
	if secs > maxSecs {
		return ConfigVersion{}, &ParseError{DateTime: true, Secs: secs, Nanos: uint32(usecs * 1000)}
	}
	return ConfigVersion{versionNr: nr, timestampMicros: int64(ts)}, nil
}

// MarshalJSON writes the database format as a JSON string, as Core's serde
// implementation does.
func (v ConfigVersion) MarshalJSON() ([]byte, error) {
	return []byte(`"` + v.String() + `"`), nil
}

// UnmarshalJSON reads the database format from a JSON string.
func (v *ConfigVersion) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if len(b) == 0 || b[0] != '"' {
		return fmt.Errorf("invalid type: expected a string")
	}
	parsed, err := Parse(s)
	if err != nil {
		return err
	}
	*v = parsed
	return nil
}

// Value binds the version as text, as Core's sqlx Encode does.
func (v ConfigVersion) Value() (driver.Value, error) { return v.String(), nil }

// Scan reads the version from a text column.
func (v *ConfigVersion) Scan(src any) error {
	var s string
	switch t := src.(type) {
	case string:
		s = t
	case []byte:
		s = string(t)
	default:
		return fmt.Errorf("configversion: cannot scan %T", src)
	}
	parsed, err := Parse(s)
	if err != nil {
		return err
	}
	*v = parsed
	return nil
}

const stateVersionParseError = "state version parse error"

// SinceStateChangeHumanized parses ver and returns the humanized time since
// that version was entered.
func SinceStateChangeHumanized(ver string) string {
	v, err := Parse(ver)
	if err != nil {
		return stateVersionParseError
	}
	return v.SinceStateChangeHumanized()
}

// FormatDuration renders a duration as Core's format_duration does: days,
// hours and minutes, or seconds when it is under a minute.
func FormatDuration(d time.Duration) string {
	seconds := int64(d / time.Second)
	const (
		minute = 60
		hour   = 60 * minute
		day    = 24 * hour
	)
	days := seconds / day
	hours := (seconds % day) / hour
	minutes := (seconds % hour) / minute
	seconds = seconds % minute

	var parts []string
	if days > 0 {
		parts = append(parts, plural(days, "day"))
	}
	if hours > 0 {
		parts = append(parts, plural(hours, "hour"))
	}
	if minutes > 0 {
		parts = append(parts, plural(minutes, "minute"))
	}
	if len(parts) == 0 {
		parts = append(parts, plural(seconds, "second"))
	}
	if len(parts) == 1 {
		return parts[0]
	}
	last := parts[len(parts)-1]
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + last
}

func plural(val int64, period string) string {
	if val == 1 {
		return fmt.Sprintf("%d %s", val, period)
	}
	return fmt.Sprintf("%d %ss", val, period)
}
