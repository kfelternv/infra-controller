package configversion

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
)

// The cases below are the ones in Core's crates/config-version/src/lib.rs
// tests.

func TestCanonicalFormat(t *testing.T) {
	for _, c := range []struct {
		nr     uint64
		micros int64
		want   string
	}{
		{0, 0, "V0-T0"},
		{18446744073709551615, -1, "V18446744073709551615-T-1"},
		{5, 1700000000123456, "V5-T1700000000123456"},
	} {
		v := FromParts(c.nr, c.micros)
		if v.String() != c.want || v.VersionString() != c.want {
			t.Errorf("String() = %q, want %q", v.String(), c.want)
		}
		b, err := json.Marshal(v)
		if err != nil || string(b) != `"`+c.want+`"` {
			t.Errorf("json = %s, %v; want %q", b, err, c.want)
		}
		val, err := v.Value()
		if err != nil || val != c.want {
			t.Errorf("Value() = %v, %v; want %q", val, err, c.want)
		}
	}
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		in     string
		nr     uint64
		micros int64
		str    string
	}{
		{"V5-T0", 5, 0, "V5-T0"},
		{" V7-T1000000 ", 7, 1000000, "V7-T1000000"},
		{"V+3-T+4", 3, 4, "V3-T4"}, // Rust's u64 parse accepts a leading '+'
	} {
		v, err := Parse(c.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if v.VersionNr() != c.nr || v.TimestampMicros() != c.micros || v.String() != c.str {
			t.Errorf("Parse(%q) = %s", c.in, v)
		}
		if !v.Timestamp().Equal(time.UnixMicro(c.micros)) {
			t.Errorf("Parse(%q).Timestamp() = %s", c.in, v.Timestamp())
		}
	}
	for _, in := range []string{"", "V1", "1-T0", "Vx-T0", "V1-Tx", "V1-T0-extra", "V-T0", "V1-T", "V1-T-1", "V 1-T0", "v1-T0"} {
		_, err := Parse(in)
		var pe *ParseError
		if !errors.As(err, &pe) || pe.DateTime {
			t.Errorf("Parse(%q) = %v, want a format error", in, err)
		} else if err.Error() != "invalid version format: "+in {
			t.Errorf("Parse(%q) error = %q", in, err)
		}
	}
	_, err := Parse("V1-T18446744073709551615")
	var pe *ParseError
	if !errors.As(err, &pe) || !pe.DateTime {
		t.Errorf("out of range timestamp: got %v, want a date time error", err)
	} else if err.Error() != "invalid date time: 18446744073709, 551615000" {
		t.Errorf("date time error = %q", err)
	}
}

func TestJSON(t *testing.T) {
	var v ConfigVersion
	if err := json.Unmarshal([]byte(`"V5-T0"`), &v); err != nil || v != FromParts(5, 0) {
		t.Errorf("unmarshal = %s, %v", v, err)
	}
	for _, in := range []string{`"bad"`, `42`, `null`} {
		if err := json.Unmarshal([]byte(in), &v); err == nil {
			t.Errorf("unmarshal %s: want an error", in)
		}
	}
}

func TestOperations(t *testing.T) {
	before := time.Now().UnixMicro()
	if v := Initial(); v.VersionNr() != 1 || v.TimestampMicros() < before {
		t.Errorf("Initial() = %s", v)
	}
	if v := New(7); v.VersionNr() != 7 || v.TimestampMicros() < before {
		t.Errorf("New(7) = %s", v)
	}
	if v := Invalid(); v.VersionNr() != 0 || v.TimestampMicros() != 0 {
		t.Errorf("Invalid() = %s", v)
	}
	old := FromParts(41, 1000)
	next := old.Increment()
	if next.VersionNr() != 42 || next.TimestampMicros() < before {
		t.Errorf("Increment() = %s", next)
	}
	// The timestamp carries no sub-microsecond part, so it survives the
	// string format unchanged.
	if parsed, err := Parse(next.String()); err != nil || parsed != next {
		t.Errorf("round trip of %s = %s, %v", next, parsed, err)
	}
	if v := FromParts(18446744073709551615, 0).Increment(); v.VersionNr() != 1 {
		t.Errorf("overflow Increment() = %s, want number 1", v)
	}
	ch := old.IncrementalChange()
	if ch.Current != old || ch.New.VersionNr() != 42 || ch.New.TimestampMicros() < before {
		t.Errorf("IncrementalChange() = %+v", ch)
	}
}

func TestMinByTimestamp(t *testing.T) {
	v1 := FromParts(1, 1000)
	v2 := FromParts(2, 2000)
	v3 := FromParts(3, 1000)
	if v1.MinByTimestamp(v1) != v1 || v1.MinByTimestamp(v2) != v1 || v2.MinByTimestamp(v1) != v1 {
		t.Error("MinByTimestamp by timestamp is wrong")
	}
	if v1.MinByTimestamp(v3) != v1 || v3.MinByTimestamp(v1) != v1 {
		t.Error("MinByTimestamp tie break by number is wrong")
	}
}

func TestFormatDuration(t *testing.T) {
	for secs, want := range map[int64]string{
		0:                     "0 seconds",
		1:                     "1 second",
		44:                    "44 seconds",
		-44:                   "-44 seconds",
		60:                    "1 minute",
		61:                    "1 minute",
		3600 * 2:              "2 hours",
		86400:                 "1 day",
		3600 + 60:             "1 hour and 1 minute",
		86400 + 3600 + 60 + 1: "1 day, 1 hour and 1 minute",
	} {
		if got := FormatDuration(time.Duration(secs) * time.Second); got != want {
			t.Errorf("FormatDuration(%ds) = %q, want %q", secs, got, want)
		}
	}
	if got := SinceStateChangeHumanized("nope"); got != "state version parse error" {
		t.Errorf("SinceStateChangeHumanized(bad) = %q", got)
	}
	v := FromParts(1, time.Now().Add(-2*time.Hour-14*time.Minute-5*time.Second).UnixMicro())
	if got := SinceStateChangeHumanized(v.String()); got != "2 hours and 14 minutes" {
		t.Errorf("SinceStateChangeHumanized = %q", got)
	}
}

// TestDatabaseRoundTrip stores a version in Core's machine_state_history
// table, in the column Core stores versions in, and reads it back.
func TestDatabaseRoundTrip(t *testing.T) {
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_configversion_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}

	want := FromParts(3, 1700000000123456).Increment()
	if _, err := pool.ExecContext(ctx,
		"INSERT INTO machine_state_history (object_id, state, state_version) VALUES ($1, $2, $3)",
		"obj", `{"state":"ready"}`, want); err != nil {
		t.Fatal(err)
	}
	var raw string
	var got ConfigVersion
	if err := pool.QueryRowContext(ctx,
		"SELECT state_version, state_version FROM machine_state_history WHERE object_id = $1", "obj").Scan(&raw, &got); err != nil {
		t.Fatal(err)
	}
	if raw != want.String() || got != want {
		t.Errorf("stored %q, scanned %s; want %s", raw, got, want)
	}
	if got.VersionNr() != 4 {
		t.Errorf("version number = %d, want 4", got.VersionNr())
	}
	var nullable sql.NullString
	if err := pool.QueryRowContext(ctx, "SELECT $1::varchar", want).Scan(&nullable); err != nil || nullable.String != want.String() {
		t.Errorf("bind as text = %q, %v", nullable.String, err)
	}
}
