package worklock

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
)

var (
	dbOnce  sync.Once
	testURL string
	testDB  *sql.DB
	dbErr   error
)

// testDatabase creates one database for this package on the test server and
// applies Core's migrations to it.
func testDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set")
	}
	dbOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			dbErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_worklock_" + hex.EncodeToString(suffix[:])
		if _, dbErr = admin.ExecContext(ctx, "CREATE DATABASE "+name); dbErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			dbErr = err
			return
		}
		u.Path = "/" + name
		testURL = u.String()
		if testDB, dbErr = db.Open(ctx, testURL, 4); dbErr != nil {
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		_, dbErr = db.Migrate(ctx, testDB, dir)
	})
	if dbErr != nil {
		t.Fatal(dbErr)
	}
	return testDB, testURL
}

func startManager(t *testing.T, dbURL string, cfg KeepaliveConfig) *Handle {
	t.Helper()
	h, err := Start(context.Background(), dbURL, cfg, PoolOptions{AcquireTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Shutdown)
	return h
}

type lockRow struct {
	workerID      string
	started       time.Time
	lastKeepalive time.Time
}

// readLock returns the work_locks row for key, or nil if there is none.
func readLock(t *testing.T, pool *sql.DB, key string) *lockRow {
	t.Helper()
	var r lockRow
	err := pool.QueryRow("SELECT worker_id, started, last_keepalive FROM work_locks WHERE work_key = $1", key).
		Scan(&r.workerID, &r.started, &r.lastKeepalive)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &r
}

func wantAlreadyLocked(t *testing.T, err error, key string) {
	t.Helper()
	var locked *WorkAlreadyLockedError
	if !errors.As(err, &locked) || locked.WorkKey != key {
		t.Fatalf("got %v, want work already locked for %s", err, key)
	}
	if err.Error() != "work is already locked for "+key {
		t.Fatalf("message = %q", err)
	}
}

func TestDefaults(t *testing.T) {
	if c := DefaultKeepaliveConfig(); c.Interval != 10*time.Second || c.Timeout != 60*time.Second {
		t.Fatalf("defaults = %+v", c)
	}
}

func TestLockIsExclusiveAndReleaseFreesIt(t *testing.T) {
	pool, dbURL := testDatabase(t)
	ctx := context.Background()
	a := startManager(t, dbURL, DefaultKeepaliveConfig())
	b := startManager(t, dbURL, DefaultKeepaliveConfig())
	const key = "test::exclusive"

	lock, err := a.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	row := readLock(t, pool, key)
	if row == nil || row.workerID != lock.WorkerID() || lock.WorkKey() != key {
		t.Fatalf("row = %+v, lock worker %s", row, lock.WorkerID())
	}

	// Neither the same manager nor another one can take the held lock.
	_, err = a.TryAcquireLock(ctx, key)
	wantAlreadyLocked(t, err, key)
	_, err = b.TryAcquireLock(ctx, key)
	wantAlreadyLocked(t, err, key)
	if got := readLock(t, pool, key); got == nil || got.workerID != lock.WorkerID() {
		t.Fatalf("row changed by a refused acquire: %+v", got)
	}

	// A different key is independent.
	other, err := b.TryAcquireLock(ctx, key+"::other")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Drop()

	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if got := readLock(t, pool, key); got != nil {
		t.Fatalf("row still present after Release: %+v", got)
	}
	if !lock.KeepaliveStopped() {
		// The loop stops on its own once it observes the stop signal.
		time.Sleep(200 * time.Millisecond)
		if !lock.KeepaliveStopped() {
			t.Fatal("keepalive loop still running after Release")
		}
	}

	again, err := b.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if again.WorkerID() == lock.WorkerID() {
		t.Fatal("a new acquisition got the old worker id")
	}
	if got := readLock(t, pool, key); got == nil || got.workerID != again.WorkerID() {
		t.Fatalf("row = %+v, want worker %s", got, again.WorkerID())
	}

	// Drop queues the release ahead of the next acquire on the same manager.
	again.Drop()
	third, err := b.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatalf("acquire right after Drop: %v", err)
	}
	if err := third.Release(); err != nil {
		t.Fatal(err)
	}
	if n := a.Failures().Count(OperationRelease, FailureLockLost) + b.Failures().Count(OperationRelease, FailureLockLost); n != 0 {
		t.Fatalf("unexpected release failures: %d", n)
	}
}

func TestLockIsTakenOverAfterTimeoutWithoutKeepalive(t *testing.T) {
	pool, dbURL := testDatabase(t)
	ctx := context.Background()
	// The first holder sends its one immediate keepalive and then none for
	// an hour, like a worker that stopped.
	stalled := startManager(t, dbURL, KeepaliveConfig{Interval: time.Hour, Timeout: 1500 * time.Millisecond})
	taker := startManager(t, dbURL, KeepaliveConfig{Interval: time.Hour, Timeout: 1500 * time.Millisecond})
	const key = "test::takeover"

	lock, err := stalled.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	before := readLock(t, pool, key)

	// Before the timeout the lock is still exclusive.
	_, err = taker.TryAcquireLock(ctx, key)
	wantAlreadyLocked(t, err, key)

	time.Sleep(1800 * time.Millisecond)
	taken, err := taker.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatalf("acquire after the timeout: %v", err)
	}
	after := readLock(t, pool, key)
	if after == nil || after.workerID != taken.WorkerID() || after.workerID == lock.WorkerID() {
		t.Fatalf("row after takeover = %+v; old worker %s, new worker %s", after, lock.WorkerID(), taken.WorkerID())
	}
	if !after.started.After(before.started) || !after.lastKeepalive.After(before.lastKeepalive) {
		t.Fatalf("takeover did not reset started/last_keepalive: before %+v after %+v", before, after)
	}

	// The old holder's fence and release now fail, and the release failure
	// is counted as a lost lock. The new holder's row is untouched.
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var fp *FailedPreconditionError
	if err := lock.FenceTransaction(ctx, tx); !errors.As(err, &fp) {
		t.Fatalf("fence by the old holder = %v, want failed precondition", err)
	}
	if err := taken.FenceTransaction(ctx, tx); err != nil {
		t.Fatalf("fence by the new holder: %v", err)
	}
	_ = tx.Rollback()

	err = lock.Release()
	if !errors.As(err, &fp) || !strings.HasPrefix(fp.Message, "Tried to release nonexistent lock for work_key="+key) {
		t.Fatalf("release by the old holder = %v", err)
	}
	if n := stalled.Failures().Count(OperationRelease, FailureLockLost); n != 1 {
		t.Fatalf("release/lock_lost count = %d, want 1", n)
	}
	if got := readLock(t, pool, key); got == nil || got.workerID != taken.WorkerID() {
		t.Fatalf("new holder's row disturbed: %+v", got)
	}
	var out bytes.Buffer
	stalled.Failures().WritePrometheus(&out)
	if !strings.Contains(out.String(), `carbide_work_lock_failures_total{failure="lock_lost",operation="release"} 1`) {
		t.Fatalf("metric output:\n%s", out.String())
	}
	if err := taken.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestKeepaliveRetainsLockPastTimeout(t *testing.T) {
	pool, dbURL := testDatabase(t)
	ctx := context.Background()
	holder := startManager(t, dbURL, KeepaliveConfig{Interval: 200 * time.Millisecond, Timeout: 1 * time.Second})
	other := startManager(t, dbURL, KeepaliveConfig{Interval: 200 * time.Millisecond, Timeout: 1 * time.Second})
	const key = "test::keepalive"

	lock, err := holder.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	_, err = other.TryAcquireLock(ctx, key)
	wantAlreadyLocked(t, err, key)
	row := readLock(t, pool, key)
	if row == nil || row.workerID != lock.WorkerID() {
		t.Fatalf("row = %+v", row)
	}
	if row.lastKeepalive.Sub(row.started) < 1500*time.Millisecond {
		t.Fatalf("last_keepalive was not advanced: started %s last_keepalive %s", row.started, row.lastKeepalive)
	}
	if lock.KeepaliveStopped() {
		t.Fatal("keepalive loop stopped while the lock is held")
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestKeepaliveLoopStopsWhenLockIsLost(t *testing.T) {
	pool, dbURL := testDatabase(t)
	ctx := context.Background()
	holder := startManager(t, dbURL, KeepaliveConfig{Interval: 200 * time.Millisecond, Timeout: time.Minute})
	const key = "test::lost"

	lock, err := holder.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	// Another worker takes the row over, as it would after an expiry.
	if _, err := pool.ExecContext(ctx, "UPDATE work_locks SET worker_id = gen_random_uuid() WHERE work_key = $1", key); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !lock.KeepaliveStopped() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !lock.KeepaliveStopped() {
		t.Fatal("keepalive loop still running after the lock was lost")
	}
	if n := holder.Failures().Count(OperationKeepAlive, FailureLockLost); n != 1 {
		t.Fatalf("keep_alive/lock_lost count = %d, want 1", n)
	}
	// The loser does not delete the new owner's row.
	var fp *FailedPreconditionError
	if err := lock.Release(); !errors.As(err, &fp) {
		t.Fatalf("release = %v, want failed precondition", err)
	}
	if got := readLock(t, pool, key); got == nil || got.workerID == lock.WorkerID() {
		t.Fatalf("row = %+v", got)
	}
}

func TestFenceBlocksTakeoverUntilTransactionEnds(t *testing.T) {
	pool, dbURL := testDatabase(t)
	ctx := context.Background()
	holder := startManager(t, dbURL, KeepaliveConfig{Interval: time.Hour, Timeout: 500 * time.Millisecond})
	taker := startManager(t, dbURL, KeepaliveConfig{Interval: time.Hour, Timeout: 500 * time.Millisecond})
	const key = "test::fence"

	lock, err := holder.TryAcquireLock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.FenceTransaction(ctx, tx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond) // the lease has nominally expired

	type result struct {
		lock *WorkLock
		err  error
	}
	done := make(chan result, 1)
	go func() {
		l, err := taker.TryAcquireLock(ctx, key)
		done <- result{l, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("takeover finished while the fence was held: %+v", r)
	case <-time.After(700 * time.Millisecond):
	}
	if got := readLock(t, pool, key); got == nil || got.workerID != lock.WorkerID() {
		t.Fatalf("row changed under the fence: %+v", got)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("takeover after the fence: %v", r.err)
		}
		if got := readLock(t, pool, key); got == nil || got.workerID != r.lock.WorkerID() {
			t.Fatalf("row = %+v", got)
		}
		_ = r.lock.Release()
	case <-time.After(5 * time.Second):
		t.Fatal("takeover did not finish after the fence was released")
	}
	lock.Drop()
}

func TestShutdownAndReadOnly(t *testing.T) {
	_, dbURL := testDatabase(t)
	ctx := context.Background()
	h, err := Start(ctx, dbURL, DefaultKeepaliveConfig(), PoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := h.TryAcquireLock(ctx, "test::shutdown")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	h.Shutdown()
	_, err = h.TryAcquireLock(ctx, "test::shutdown")
	var send *SendError
	if !errors.As(err, &send) || !errors.Is(err, ErrManagerShutdown) {
		t.Fatalf("acquire after shutdown = %v", err)
	}
	if err.Error() != "error sending AcquireLock command to WorkLockManager: the WorkLockManager has shut down" {
		t.Fatalf("message = %q", err)
	}

	// A server session that only allows reads is refused, as Core's
	// writable pool refuses it.
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("options", "-c default_transaction_read_only=on")
	u.RawQuery = q.Encode()
	if ro, err := Start(ctx, u.String(), DefaultKeepaliveConfig(), PoolOptions{}); err == nil {
		ro.Shutdown()
		t.Fatal("Start on a read-only session succeeded")
	} else if !errors.Is(err, errReadOnly) {
		t.Fatalf("Start on a read-only session = %v", err)
	}
}

func TestIntervalRefusesSubMicrosecond(t *testing.T) {
	if _, err := interval(1500 * time.Nanosecond); err == nil {
		t.Fatal("want an error")
	}
	iv, err := interval(90 * time.Second)
	if err != nil || iv.Microseconds != 90_000_000 || !iv.Valid {
		t.Fatalf("interval = %+v, %v", iv, err)
	}
}
