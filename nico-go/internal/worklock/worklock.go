// Package worklock is NICo Core's work lock manager
// (crates/api-db/src/work_lock_manager.rs).
//
// A work lock is a row in the work_locks table that names a logical unit of
// work and the worker holding it. It is a lease, not a fencing token: it is
// exclusive while keepalives retain it, and after the timeout another worker
// can take it over while the old holder is still running.
//
// As in Core, one manager loop per process owns a dedicated single
// connection and runs every lock statement in the order the commands were
// queued, so a release is always processed before the caller's next
// acquire.
package worklock

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver
)

// commandBufferSize is how many acquisition and keepalive commands the
// manager buffers. It is only exceeded if something goes very wrong with
// the database.
const commandBufferSize = 100

// The statements Core runs, verbatim.
const (
	acquireQuery = `
WITH upsert AS (
    INSERT INTO work_locks (work_key)
    VALUES ($1)
    ON CONFLICT (work_key)
    DO UPDATE
        SET worker_id          = EXCLUDED.worker_id,
            started            = now(),
            last_keepalive     = now()
        WHERE work_locks.last_keepalive + $2::interval < now()
    RETURNING work_locks.worker_id AS worker_id
)
SELECT worker_id FROM upsert;
    `
	releaseQuery = `
DELETE FROM work_locks WHERE work_key = $1 AND worker_id = $2 RETURNING work_key
    `
	keepaliveQuery = `
UPDATE work_locks SET last_keepalive = now() WHERE work_key = $1 AND worker_id = $2 RETURNING work_key
    `
	fenceQuery = `
SELECT true
FROM work_locks
WHERE work_key = $1 AND worker_id = $2
FOR KEY SHARE
        `
	writableQuery = "SELECT current_setting('transaction_read_only')::bool"
)

// KeepaliveConfig is how often a held lock sends a keepalive and how long a
// lock survives without one.
type KeepaliveConfig struct {
	Interval time.Duration
	Timeout  time.Duration
}

// DefaultKeepaliveConfig is Core's default: keepalive every 10 seconds,
// expiry after 60.
func DefaultKeepaliveConfig() KeepaliveConfig {
	return KeepaliveConfig{Interval: 10 * time.Second, Timeout: 60 * time.Second}
}

// PoolOptions are the connection settings of the manager's dedicated
// single-connection pool. Core copies them from the application pool; a zero
// value leaves the database/sql default.
type PoolOptions struct {
	// AcquireTimeout bounds waiting for and checking the connection before
	// each statement. Zero means no bound.
	AcquireTimeout time.Duration
	IdleTimeout    time.Duration
	MaxLifetime    time.Duration
}

// Labels of carbide_work_lock_failures_total.
const (
	OperationRelease   = "release"
	OperationKeepAlive = "keep_alive"

	FailureDatabase        = "database"
	FailureCommandDispatch = "command_dispatch"
	FailureCommandReply    = "command_reply"
	FailureLockLost        = "lock_lost"
)

// FailureMetricName is the counter Core emits for work-lock lifecycle
// failures, labelled by operation and failure.
const FailureMetricName = "carbide_work_lock_failures_total"

// Failures counts work-lock lifecycle failures by (operation, failure). It
// is Core's WorkLockFailed event: each failure is counted and logged at
// error level.
type Failures struct {
	mu     sync.Mutex
	counts map[[2]string]uint64
}

func (f *Failures) emit(operation, failure, message, workKey, workerID, errText string) {
	f.mu.Lock()
	if f.counts == nil {
		f.counts = map[[2]string]uint64{}
	}
	f.counts[[2]string{operation, failure}]++
	f.mu.Unlock()
	slog.Error(message,
		"event_name", "work_lock_failed", "metric_name", FailureMetricName,
		"operation", operation, "failure", failure,
		"work_key", workKey, "worker_id", workerID, "error", errText)
}

// Count returns how many failures were recorded for the label pair.
func (f *Failures) Count(operation, failure string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[[2]string{operation, failure}]
}

// WritePrometheus writes the counter in Prometheus text format.
func (f *Failures) WritePrometheus(w io.Writer) {
	f.mu.Lock()
	keys := make([][2]string, 0, len(f.counts))
	for k := range f.counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	values := make([]uint64, len(keys))
	for i, k := range keys {
		values[i] = f.counts[k]
	}
	f.mu.Unlock()
	if len(keys) == 0 {
		return
	}
	fmt.Fprintf(w, "# HELP %s Number of work-lock lifecycle failures, by operation and failure kind.\n", FailureMetricName)
	fmt.Fprintf(w, "# TYPE %s counter\n", FailureMetricName)
	for i, k := range keys {
		fmt.Fprintf(w, "%s{failure=%q,operation=%q} %d\n", FailureMetricName, k[1], k[0], values[i])
	}
}

// FailedPreconditionError is Core's DatabaseError::FailedPrecondition: the
// statement ran, and the lock it names is not held by this worker.
type FailedPreconditionError struct{ Message string }

func (e *FailedPreconditionError) Error() string { return e.Message }

// Errors a caller can match with errors.Is / errors.As.
var (
	// ErrNoCapacity: commandBufferSize acquisition and keepalive commands
	// are already waiting for the manager.
	ErrNoCapacity = errors.New("no available capacity; database is likely overloaded")
	// ErrManagerShutdown: the manager has stopped.
	ErrManagerShutdown = errors.New("the WorkLockManager has shut down")
	// errReplyDropped: the manager stopped before answering.
	errReplyDropped = errors.New("channel closed")
)

// WorkAlreadyLockedError is returned by TryAcquireLock when another worker
// holds an unexpired lock for the key.
type WorkAlreadyLockedError struct{ WorkKey string }

func (e *WorkAlreadyLockedError) Error() string { return "work is already locked for " + e.WorkKey }

// SendError is a command that could not be queued. It wraps ErrNoCapacity
// or ErrManagerShutdown.
type SendError struct {
	Command string
	Err     error
}

func (e *SendError) Error() string {
	return fmt.Sprintf("error sending %s command to WorkLockManager: %s", e.Command, e.Err)
}
func (e *SendError) Unwrap() error { return e.Err }

// ReplyError is a command whose answer never arrived.
type ReplyError struct {
	Command string
	Err     error
}

func (e *ReplyError) Error() string {
	switch e.Command {
	case "ReleaseLock":
		return fmt.Sprintf("error receiving ReleaseLock reply from WorkLockManager, database connections are likely failing; the lease will expire instead: %s", e.Err)
	default:
		return fmt.Sprintf("BUG: error receiving %s reply from WorkLockManager, database connections are likely failing: %s", e.Command, e.Err)
	}
}
func (e *ReplyError) Unwrap() error { return e.Err }

// LockLostError is a keepalive that found the lock no longer held by this
// worker.
type LockLostError struct{ Message string }

func (e *LockLostError) Error() string { return e.Message }

type commandKind int

const (
	cmdAcquire commandKind = iota
	cmdKeepAlive
	cmdRelease
)

type reply struct {
	workerID string
	err      error
}

type command struct {
	kind     commandKind
	workKey  string
	workerID string
	// reply is buffered with capacity 1, so the manager never blocks on a
	// caller that went away. It is nil for a release nobody waits for.
	reply chan reply
	// abandoned is set when the caller of an acquire stopped waiting.
	abandoned *atomic.Bool
	// slot is true when the command holds one of the bounded slots.
	slot bool
}

// Handle is a handle to the process's work lock manager loop. It is safe
// for concurrent use.
type Handle struct {
	keepaliveInterval time.Duration
	keepaliveTimeout  time.Duration
	pool              *sql.DB
	opts              PoolOptions
	failures          *Failures

	mu       sync.Mutex
	queue    []*command
	shutdown bool
	wake     chan struct{}
	slots    chan struct{}
	done     chan struct{}
}

// Start opens the manager's dedicated single-connection pool on databaseURL
// and starts the manager loop. Call it once per process. The loop runs until
// Shutdown.
func Start(ctx context.Context, databaseURL string, keepalive KeepaliveConfig, opts PoolOptions) (*Handle, error) {
	pool, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	if opts.IdleTimeout > 0 {
		pool.SetConnMaxIdleTime(opts.IdleTimeout)
	}
	if opts.MaxLifetime > 0 {
		pool.SetConnMaxLifetime(opts.MaxLifetime)
	}
	h := &Handle{
		keepaliveInterval: keepalive.Interval,
		keepaliveTimeout:  keepalive.Timeout,
		pool:              pool,
		opts:              opts,
		failures:          &Failures{},
		wake:              make(chan struct{}, 1),
		slots:             make(chan struct{}, commandBufferSize),
		done:              make(chan struct{}),
	}
	// Core opens the connection eagerly and refuses a read-only server.
	conn, err := h.writableConn(ctx)
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("acquire work lock connection: %w", err)
	}
	_ = conn.Close()
	go h.runLoop()
	return h, nil
}

// Failures returns the manager's failure counter.
func (h *Handle) Failures() *Failures { return h.failures }

// Shutdown stops the manager loop after the commands already queued and
// closes its connection. Commands sent afterwards fail with
// ErrManagerShutdown. Locks still held are left to expire.
func (h *Handle) Shutdown() {
	h.mu.Lock()
	already := h.shutdown
	h.shutdown = true
	h.mu.Unlock()
	if !already {
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	<-h.done
}

// errReadOnly is Core's ReadOnlyConnection.
var errReadOnly = errors.New("database connection is read-only")

// writableConn checks a connection out of the dedicated pool and verifies
// the server accepts writes, as Core's writable pool does on every
// checkout. A connection that turned read-only is discarded and replaced
// once.
func (h *Handle) writableConn(ctx context.Context) (*sql.Conn, error) {
	if h.opts.AcquireTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.opts.AcquireTimeout)
		defer cancel()
	}
	for attempt := 0; ; attempt++ {
		conn, err := h.pool.Conn(ctx)
		if err != nil {
			return nil, err
		}
		var readOnly bool
		err = conn.QueryRowContext(ctx, writableQuery).Scan(&readOnly)
		if err == nil && !readOnly {
			return conn, nil
		}
		// Discard the connection instead of returning it to the pool.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		if err == nil {
			err = errReadOnly
		}
		if attempt >= 1 {
			return nil, err
		}
	}
}

func (h *Handle) send(c *command) error {
	if c.slot {
		select {
		case h.slots <- struct{}{}:
		default:
			return ErrNoCapacity
		}
	}
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		if c.slot {
			<-h.slots
		}
		return ErrManagerShutdown
	}
	h.queue = append(h.queue, c)
	h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return nil
}

func (h *Handle) next() (*command, bool) {
	for {
		h.mu.Lock()
		if len(h.queue) > 0 {
			c := h.queue[0]
			h.queue[0] = nil
			h.queue = h.queue[1:]
			h.mu.Unlock()
			return c, true
		}
		stopped := h.shutdown
		h.mu.Unlock()
		if stopped {
			return nil, false
		}
		<-h.wake
	}
}

func (h *Handle) runLoop() {
	defer close(h.done)
	defer h.pool.Close()
	ctx := context.Background()
	for {
		c, ok := h.next()
		if !ok {
			slog.Info("WorkLockManager: all handles dropped, shutting down")
			return
		}
		// Return capacity as soon as a command is dequeued.
		if c.slot {
			<-h.slots
		}
		switch c.kind {
		case cmdAcquire:
			if c.abandoned.Load() {
				slog.Info("Skipping AcquireLock command: caller already timed out")
				continue
			}
			workerID, acquired, err := h.tryAcquireLock(ctx, c.workKey)
			switch {
			case err != nil:
				c.reply <- reply{err: err}
			case !acquired:
				c.reply <- reply{err: &WorkAlreadyLockedError{WorkKey: c.workKey}}
			default:
				c.reply <- reply{workerID: workerID}
				slog.Debug("Acquired work lock", "work_key", c.workKey)
			}
		case cmdRelease:
			err := h.releaseLock(ctx, c.workKey, c.workerID)
			if err != nil {
				failure := FailureDatabase
				var fp *FailedPreconditionError
				if errors.As(err, &fp) {
					failure = FailureLockLost
				}
				h.failures.emit(OperationRelease, failure, "Could not release work lock", c.workKey, c.workerID, err.Error())
			} else {
				slog.Debug("Released work lock", "work_key", c.workKey)
			}
			if c.reply != nil {
				c.reply <- reply{err: err}
			}
		case cmdKeepAlive:
			err := h.keepLockAlive(ctx, c.workKey, c.workerID)
			var fp *FailedPreconditionError
			if errors.As(err, &fp) {
				err = &LockLostError{Message: fp.Message}
			}
			c.reply <- reply{err: err}
		}
	}
}

// interval binds a duration the way sqlx binds std::time::Duration: as a
// Postgres interval in microseconds. sqlx refuses a duration with a
// sub-microsecond part, and so does this.
func interval(d time.Duration) (pgtype.Interval, error) {
	if d%time.Microsecond != 0 {
		return pgtype.Interval{}, fmt.Errorf("interval %s has sub-microsecond precision", d)
	}
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}, nil
}

// tryAcquireLock takes the lock if it does not exist or has expired.
func (h *Handle) tryAcquireLock(ctx context.Context, workKey string) (workerID string, acquired bool, err error) {
	timeout, err := interval(h.keepaliveTimeout)
	if err != nil {
		return "", false, err
	}
	conn, err := h.writableConn(ctx)
	if err != nil {
		return "", false, err
	}
	defer conn.Close()
	err = conn.QueryRowContext(ctx, acquireQuery, workKey, timeout).Scan(&workerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return workerID, true, nil
}

func (h *Handle) returningRows(ctx context.Context, query, workKey, workerID string) (int, error) {
	conn, err := h.writableConn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, query, workKey, workerID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

func (h *Handle) releaseLock(ctx context.Context, workKey, workerID string) error {
	n, err := h.returningRows(ctx, releaseQuery, workKey, workerID)
	if err != nil {
		return err
	}
	if n == 0 {
		return &FailedPreconditionError{Message: fmt.Sprintf(
			"Tried to release nonexistent lock for work_key=%s, worker_id=%s", workKey, workerID)}
	}
	return nil
}

func (h *Handle) keepLockAlive(ctx context.Context, workKey, workerID string) error {
	n, err := h.returningRows(ctx, keepaliveQuery, workKey, workerID)
	if err != nil {
		return err
	}
	if n == 0 {
		// The worker was alive but did not send keepalives within the
		// timeout, so the lock expired and was taken or released.
		return &FailedPreconditionError{Message: fmt.Sprintf(
			"BUG: Tried to keep alive nonexistent lock for work_key=%s, worker_id=%s worker likely was not sending keep-alives frequently enough.", workKey, workerID)}
	}
	return nil
}

// TryAcquireLock takes the lock for workKey if no other worker holds an
// unexpired one. It does not wait for a held lock: it returns
// *WorkAlreadyLockedError. The returned lock sends keepalives until it is
// dropped or released.
//
// If ctx ends while the command is queued, the command is skipped. If it
// ends while the statement is running, the row may have been written; it
// then expires after the keepalive timeout, as in Core.
func (h *Handle) TryAcquireLock(ctx context.Context, workKey string) (*WorkLock, error) {
	c := &command{kind: cmdAcquire, workKey: workKey, reply: make(chan reply, 1), abandoned: &atomic.Bool{}, slot: true}
	if err := h.send(c); err != nil {
		return nil, &SendError{Command: "AcquireLock", Err: err}
	}
	select {
	case r := <-c.reply:
		if r.err != nil {
			return nil, r.err
		}
		return newWorkLock(h, workKey, r.workerID), nil
	case <-h.done:
		// The loop may have answered just before it stopped.
		select {
		case r := <-c.reply:
			if r.err != nil {
				return nil, r.err
			}
			return newWorkLock(h, workKey, r.workerID), nil
		default:
		}
		return nil, &ReplyError{Command: "AcquireLock", Err: errReplyDropped}
	case <-ctx.Done():
		c.abandoned.Store(true)
		return nil, ctx.Err()
	}
}

func (h *Handle) keepAlive(workKey, workerID string) error {
	c := &command{kind: cmdKeepAlive, workKey: workKey, workerID: workerID, reply: make(chan reply, 1), slot: true}
	if err := h.send(c); err != nil {
		return &SendError{Command: "KeepAlive", Err: err}
	}
	select {
	case r := <-c.reply:
		return r.err
	case <-h.done:
		select {
		case r := <-c.reply:
			return r.err
		default:
		}
		return &ReplyError{Command: "KeepAlive", Err: errReplyDropped}
	}
}

// keepAliveFailure names the failure label of a keepalive error.
func keepAliveFailure(err error) string {
	var lost *LockLostError
	var send *SendError
	var rep *ReplyError
	switch {
	case errors.As(err, &lost):
		return FailureLockLost
	case errors.As(err, &send):
		return FailureCommandDispatch
	case errors.As(err, &rep):
		return FailureCommandReply
	default:
		return FailureDatabase
	}
}

// WorkLock is exclusive ownership of a named unit of work. Go has no
// destructors: the holder must call Drop or Release when the work is done,
// where Core drops the value.
type WorkLock struct {
	manager  *Handle
	workKey  string
	workerID string

	once          sync.Once
	stop          chan struct{}
	keepaliveDone chan struct{}
}

func newWorkLock(h *Handle, workKey, workerID string) *WorkLock {
	l := &WorkLock{
		manager:       h,
		workKey:       workKey,
		workerID:      workerID,
		stop:          make(chan struct{}),
		keepaliveDone: make(chan struct{}),
	}
	go l.keepaliveLoop()
	return l
}

// keepaliveLoop sends a keepalive immediately and then every interval until
// the lock is dropped. When a keepalive finds the lock lost, the loop
// records it and stops; the holder is not interrupted. Other failures leave
// the lock held, so the loop retries at the next interval.
func (l *WorkLock) keepaliveLoop() {
	defer close(l.keepaliveDone)
	stopped := func() bool {
		select {
		case <-l.stop:
			return true
		default:
			return false
		}
	}
	beat := func() (lost bool) {
		err := l.manager.keepAlive(l.workKey, l.workerID)
		if err == nil {
			return false
		}
		var lostErr *LockLostError
		if errors.As(err, &lostErr) {
			// A late lock-loss response is no longer actionable once the
			// owner is dropping the lock.
			if !stopped() {
				l.manager.failures.emit(OperationKeepAlive, FailureLockLost, "worker lost lock", l.workKey, l.workerID, lostErr.Message)
			}
			return true
		}
		l.manager.failures.emit(OperationKeepAlive, keepAliveFailure(err), "Failed to send work-lock keepalive; retrying", l.workKey, l.workerID, err.Error())
		return false
	}
	if stopped() || beat() {
		return
	}
	ticker := time.NewTicker(l.manager.keepaliveInterval)
	defer ticker.Stop()
	for {
		// Stopping takes priority over a due keepalive.
		if stopped() {
			return
		}
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			if stopped() || beat() {
				return
			}
		}
	}
}

// WorkKey returns the key this lock holds.
func (l *WorkLock) WorkKey() string { return l.workKey }

// WorkerID returns the worker id the database assigned to this holder.
func (l *WorkLock) WorkerID() string { return l.workerID }

// KeepaliveStopped reports whether the keepalive loop has ended, which
// happens when the lock is dropped or was lost.
func (l *WorkLock) KeepaliveStopped() bool {
	select {
	case <-l.keepaliveDone:
		return true
	default:
		return false
	}
}

// Drop stops the keepalives and queues the release without waiting for it.
// The release is ordered before any acquire sent afterwards on the same
// manager. Calling Drop or Release more than once does nothing.
func (l *WorkLock) Drop() {
	l.once.Do(func() {
		close(l.stop)
		slog.Debug("Releasing work lock", "work_key", l.workKey, "worker_id", l.workerID)
		if err := l.manager.send(&command{kind: cmdRelease, workKey: l.workKey, workerID: l.workerID}); err != nil {
			l.manager.failures.emit(OperationRelease, FailureCommandDispatch,
				"Could not release work lock: the WorkLockManager has shut down", l.workKey, l.workerID, err.Error())
		}
	})
}

// Release stops the keepalives, queues the release and waits until the
// manager has run the delete. Use it when the manager may be shut down
// right afterwards.
func (l *WorkLock) Release() error {
	var result error
	l.once.Do(func() {
		close(l.stop)
		c := &command{kind: cmdRelease, workKey: l.workKey, workerID: l.workerID, reply: make(chan reply, 1)}
		if err := l.manager.send(c); err != nil {
			l.manager.failures.emit(OperationRelease, FailureCommandDispatch,
				"Could not release work lock: the WorkLockManager has shut down", l.workKey, l.workerID, err.Error())
			result = &SendError{Command: "ReleaseLock", Err: err}
			return
		}
		select {
		case r := <-c.reply:
			result = r.err
		case <-l.manager.done:
			select {
			case r := <-c.reply:
				result = r.err
			default:
				result = &ReplyError{Command: "ReleaseLock", Err: errReplyDropped}
			}
		}
	})
	return result
}

// FenceTransaction fences database writes performed under this lock: it
// takes a key-share lock on the work_locks row until tx ends and verifies
// the row still names this worker. A takeover or release of the key then
// waits for tx. Keep tx short and free of external I/O.
func (l *WorkLock) FenceTransaction(ctx context.Context, tx *sql.Tx) error {
	var held bool
	err := tx.QueryRowContext(ctx, fenceQuery, l.workKey, l.workerID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return &FailedPreconditionError{Message: fmt.Sprintf(
			"work lock is no longer held for work_key=%s, worker_id=%s", l.workKey, l.workerID)}
	}
	return err
}
