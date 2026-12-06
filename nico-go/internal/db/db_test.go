package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
)

// These tests need a Postgres server. Start one in memory with
// dev/ram-postgres.sh and set NICO_GO_TEST_DATABASE_URL to its URL.

// NewTestDatabase creates an empty database on the test server and returns
// its URL. The database is left in place; on the RAM-disk server it is gone
// when the server stops.
func NewTestDatabase(t *testing.T) string {
	t.Helper()
	server := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if server == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	ctx := context.Background()
	admin, err := Open(ctx, server, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_test_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

func migrationsDir(t *testing.T) string {
	t.Helper()
	if dir := os.Getenv("NICO_GO_MIGRATIONS_DIR"); dir != "" {
		return dir
	}
	return "../../../crates/api-db/migrations"
}

func count(t *testing.T, pool *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMigrateAppliesCoreSchema(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, NewTestDatabase(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dir := migrationsDir(t)
	files, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}

	applied, err := Migrate(ctx, pool, dir)
	if err != nil {
		t.Fatal(err)
	}
	if applied != len(files) {
		t.Fatalf("applied %d migrations, want all %d", applied, len(files))
	}
	if got := count(t, pool, "SELECT count(*) FROM _sqlx_migrations WHERE success AND execution_time >= 0"); got != len(files) {
		t.Fatalf("recorded %d migrations, want %d", got, len(files))
	}
	// Tables Core's handlers for the scale test read and write.
	for _, table := range []string{"machines", "machine_interfaces", "network_segments", "expected_machines", "instances"} {
		if count(t, pool, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = '"+table+"'") != 1 {
			t.Errorf("table %s is missing after migrating", table)
		}
	}
	if got := count(t, pool, "SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal"); got == 0 {
		t.Error("no triggers after migrating; Core's schema has them")
	}

	// A second run finds nothing to do.
	again, err := Migrate(ctx, pool, dir)
	if err != nil || again != 0 {
		t.Fatalf("second migrate applied %d (%v), want 0", again, err)
	}
}

func TestMigrateRejectsChangedMigration(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, NewTestDatabase(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dir := t.TempDir()
	path := dir + "/20260101000000_first.sql"
	if err := os.WriteFile(path, []byte("CREATE TABLE first_table (id int);"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := Migrate(ctx, pool, dir); err != nil || n != 1 {
		t.Fatalf("migrate = %d %v", n, err)
	}
	if err := os.WriteFile(path, []byte("CREATE TABLE first_table (id bigint);"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, pool, dir); err == nil || !strings.Contains(err.Error(), "different contents") {
		t.Fatalf("migrate after editing an applied file = %v, want a checksum error", err)
	}
}

func TestMigrateRollsBackFailedMigration(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, NewTestDatabase(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/20260101000000_broken.sql", []byte("CREATE TABLE half (id int); SELECT no_such_function();"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, pool, dir); err == nil {
		t.Fatal("a failing migration reported success")
	}
	if count(t, pool, "SELECT count(*) FROM information_schema.tables WHERE table_name = 'half'") != 0 {
		t.Error("a failed migration left its table behind")
	}
	if count(t, pool, "SELECT count(*) FROM _sqlx_migrations") != 0 {
		t.Error("a failed migration was recorded as applied")
	}
}
