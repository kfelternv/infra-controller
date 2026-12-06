// Package db connects nico-go to Postgres and applies NICo Core's own
// migrations, so nico-go runs on exactly the schema Core runs on.
//
// "In memory" is a deployment choice, not a different engine: point the
// database URL at a Postgres whose data directory is a RAM disk (see
// dev/ram-postgres.sh). Point it at any other Postgres and nothing else
// changes.
package db

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver
)

// Open connects to the Postgres at url and checks that it answers.
func Open(ctx context.Context, url string, maxConns int) (*sql.DB, error) {
	pool, err := sql.Open("pgx", url)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		pool.SetMaxOpenConns(maxConns)
		pool.SetMaxIdleConns(maxConns)
	}
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}

// migration is one file of Core's crates/api-db/migrations.
type migration struct {
	version     int64
	description string
	sql         string
	checksum    []byte
	noTx        bool
}

// load reads the migrations in dir the way sqlx does: files are named
// <version>_<description>.sql, the checksum is SHA-384 of the file, and a
// file that starts with "-- no-transaction" runs outside a transaction.
func load(dir string) ([]migration, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, name := range names {
		base := strings.TrimSuffix(filepath.Base(name), ".sql")
		prefix, description, ok := strings.Cut(base, "_")
		if !ok {
			continue
		}
		version, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		sum := sha512.Sum384(raw)
		out = append(out, migration{
			version:     version,
			description: strings.ReplaceAll(description, "_", " "),
			sql:         string(raw),
			checksum:    sum[:],
			noTx:        strings.HasPrefix(string(raw), "-- no-transaction"),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no migrations in %s", dir)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// Migrate applies every migration in dir that the database does not have yet
// and returns how many it applied. It keeps sqlx's bookkeeping table and
// takes sqlx's advisory lock, so Core and nico-go can migrate the same
// database without stepping on each other. A migration that is already
// applied with a different checksum is an error.
func Migrate(ctx context.Context, pool *sql.DB, dir string) (int, error) {
	migrations, err := load(dir)
	if err != nil {
		return 0, err
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	var database string
	if err := conn.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil {
		return 0, err
	}
	lockID := int64(0x3d32ad9e) * int64(crc32.ChecksumIEEE([]byte(database)))
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		return 0, err
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", lockID)
	}()

	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS _sqlx_migrations (
    version BIGINT PRIMARY KEY,
    description TEXT NOT NULL,
    installed_on TIMESTAMPTZ NOT NULL DEFAULT now(),
    success BOOLEAN NOT NULL,
    checksum BYTEA NOT NULL,
    execution_time BIGINT NOT NULL
);`); err != nil {
		return 0, err
	}
	applied := map[int64][]byte{}
	rows, err := conn.QueryContext(ctx, "SELECT version, checksum, success FROM _sqlx_migrations")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var version int64
		var checksum []byte
		var success bool
		if err := rows.Scan(&version, &checksum, &success); err != nil {
			rows.Close()
			return 0, err
		}
		if !success {
			rows.Close()
			return 0, fmt.Errorf("migration %d was left half applied; the database needs repair", version)
		}
		applied[version] = checksum
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	count := 0
	for _, m := range migrations {
		if have, ok := applied[m.version]; ok {
			if string(have) != string(m.checksum) {
				return count, fmt.Errorf("migration %d (%s) was applied with different contents", m.version, m.description)
			}
			continue
		}
		start := time.Now()
		if err := apply(ctx, conn, m); err != nil {
			return count, fmt.Errorf("migration %d (%s): %w", m.version, m.description, err)
		}
		if _, err := conn.ExecContext(ctx, "UPDATE _sqlx_migrations SET execution_time = $1 WHERE version = $2",
			time.Since(start).Nanoseconds(), m.version); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

const record = `INSERT INTO _sqlx_migrations ( version, description, success, checksum, execution_time ) VALUES ( $1, $2, TRUE, $3, -1 )`

func apply(ctx context.Context, conn *sql.Conn, m migration) error {
	if m.noTx {
		if _, err := conn.ExecContext(ctx, m.sql); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, record, m.version, m.description, m.checksum)
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if _, err := tx.ExecContext(ctx, record, m.version, m.description, m.checksum); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}
