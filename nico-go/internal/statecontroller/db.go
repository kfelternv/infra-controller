package statecontroller

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The statements in this file are the ones in Core's
// crates/state-controller/src/controller/db.rs, built the same way: the
// table name is spliced into the text and everything else is bound.

// bindLimit is Core's db::BIND_LIMIT.
const bindLimit = 32768

// objectsPerQuery is how many object ids one insert or delete carries.
const objectsPerQuery = bindLimit / 32

// numRetainedIterations is how many iteration id rows are kept.
const numRetainedIterations = 10

// ControllerIteration is the metadata of one periodic enqueuer iteration.
type ControllerIteration struct {
	ID        int64
	StartedAt time.Time
}

// QueuedObject is one row of a queued objects table.
type QueuedObject struct {
	// ObjectID is the object that should get scheduled.
	ObjectID string
	// ProcessedBy is the processor executing the state handler, or nil if
	// the object is not being processed yet.
	ProcessedBy *string
}

// createIteration inserts a new entry into the iteration table.
func createIteration(ctx context.Context, q Querier, table string) (ControllerIteration, error) {
	var it ControllerIteration
	var startedAt sql.NullTime
	err := q.QueryRowContext(ctx, "INSERT INTO "+table+" DEFAULT VALUES RETURNING id, started_at").Scan(&it.ID, &startedAt)
	if err != nil {
		return it, fmt.Errorf("ControllerIteration::insert: %w", err)
	}
	it.StartedAt = startedAt.Time
	return it, nil
}

// FetchIterations loads iterations, newest first. limit <= 0 loads all.
func FetchIterations(ctx context.Context, q Querier, table string, limit int) ([]ControllerIteration, error) {
	query := "SELECT id, started_at FROM " + table + " ORDER BY id DESC"
	var args []any
	if limit > 0 {
		query += " LIMIT $1"
		args = append(args, int64(limit))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ControllerIteration::fetch_iterations: %w", err)
	}
	defer rows.Close()
	var out []ControllerIteration
	for rows.Next() {
		var it ControllerIteration
		var startedAt sql.NullTime
		if err := rows.Scan(&it.ID, &startedAt); err != nil {
			return nil, err
		}
		it.StartedAt = startedAt.Time
		out = append(out, it)
	}
	return out, rows.Err()
}

// deleteOldIterations caps the length of the iteration table: the newest
// numRetainedIterations entries are kept.
func deleteOldIterations(ctx context.Context, q Querier, table string, currentIterationID int64) error {
	current := uint64(currentIterationID)
	var lastRetained uint64 = 1
	if current > numRetainedIterations {
		lastRetained = current - numRetainedIterations + 1
	}
	if _, err := q.ExecContext(ctx, "DELETE FROM "+table+" WHERE id < $1", int64(lastRetained)); err != nil {
		return fmt.Errorf("ControllerIteration::delete_old_iterations: %w", err)
	}
	return nil
}

// LockedControllerIteration is a started iteration and the work lock that
// covers the work done in it. The holder must drop the lock.
type LockedControllerIteration struct {
	Iteration ControllerIteration
	WorkLock  *worklock.WorkLock
}

// lockAndStartIteration acquires the work lock "lock_iteration::{table}"
// and creates a new entry in the iteration table, in one transaction with
// the cleanup of old entries.
func lockAndStartIteration(ctx context.Context, pool *sql.DB, locks *worklock.Handle, table string) (LockedControllerIteration, error) {
	lock, err := locks.TryAcquireLock(ctx, "lock_iteration::"+table)
	if err != nil {
		return LockedControllerIteration{}, err
	}
	fail := func(err error) (LockedControllerIteration, error) {
		lock.Drop()
		return LockedControllerIteration{}, err
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	iteration, err := createIteration(ctx, tx, table)
	if err != nil {
		_ = tx.Rollback()
		return fail(err)
	}
	if err := deleteOldIterations(ctx, tx, table, iteration.ID); err != nil {
		_ = tx.Rollback()
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return LockedControllerIteration{Iteration: iteration, WorkLock: lock}, nil
}

// queueObjects enqueues object ids for processing. An object that is
// already queued keeps its current entry, so it is processed as early as
// possible and its processed_by is not lost. It returns how many rows were
// inserted.
//
// The ids are sorted first: concurrent inserts of the same ids in different
// orders could otherwise deadlock on each other's row locks.
func queueObjects(ctx context.Context, q Querier, table string, objectIDs []string) (int, error) {
	sorted := append([]string(nil), objectIDs...)
	sort.Strings(sorted)

	numEnqueued := 0
	for start := 0; start < len(sorted); start += objectsPerQuery {
		chunk := sorted[start:min(start+objectsPerQuery, len(sorted))]
		var b strings.Builder
		b.WriteString("INSERT INTO ")
		b.WriteString(table)
		b.WriteString("(object_id)")
		b.WriteString("VALUES ")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("($" + strconv.Itoa(i+1) + ")")
			args[i] = id
		}
		b.WriteString("ON CONFLICT (object_id) DO NOTHING")
		result, err := q.ExecContext(ctx, b.String(), args...)
		if err != nil {
			return numEnqueued, fmt.Errorf("StateController::queue_object: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return numEnqueued, err
		}
		numEnqueued += int(n)
	}
	return numEnqueued, nil
}

// FetchQueuedObjects returns all objects queued in table.
func FetchQueuedObjects(ctx context.Context, q Querier, table string) ([]QueuedObject, error) {
	rows, err := q.QueryContext(ctx, "SELECT object_id, processed_by FROM "+table)
	if err != nil {
		return nil, fmt.Errorf("StateController::fetch_queued_objects: %w", err)
	}
	defer rows.Close()
	return scanQueuedObjects(rows)
}

func scanQueuedObjects(rows *sql.Rows) ([]QueuedObject, error) {
	var out []QueuedObject
	for rows.Next() {
		var o QueuedObject
		var processedBy sql.NullString
		if err := rows.Scan(&o.ObjectID, &processedBy); err != nil {
			return nil, err
		}
		if processedBy.Valid {
			o.ProcessedBy = &processedBy.String
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// pgInterval binds a duration as sqlx binds std::time::Duration: a Postgres
// interval in microseconds. Like sqlx it refuses a sub-microsecond part.
func pgInterval(d time.Duration) (pgtype.Interval, error) {
	if d%time.Microsecond != 0 {
		return pgtype.Interval{}, fmt.Errorf("interval %s has sub-microsecond precision", d)
	}
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}, nil
}

// acquireQueuedObjects claims up to count queued objects for processorID,
// oldest first. An object is claimable when nobody is processing it, or
// when its claim is older than maxOutdated. Rows locked by a concurrent
// claim are skipped.
func acquireQueuedObjects(ctx context.Context, q Querier, table string, count uint32, processorID string, maxOutdated time.Duration) ([]QueuedObject, error) {
	outdated, err := pgInterval(maxOutdated)
	if err != nil {
		return nil, fmt.Errorf("StateController::acquire_queued_objects: %w", err)
	}
	query := "WITH dequeued_ids AS (\n            SELECT object_id FROM " + table +
		" WHERE (processed_by IS NULL OR processing_started_at + $1" +
		"::interval < now())\n            ORDER BY processing_started_at ASC\n            FOR UPDATE SKIP LOCKED\n            LIMIT $2" +
		") UPDATE " + table +
		" SET processed_by=$3" +
		", processing_started_at=now() WHERE object_id in (SELECT object_id FROM dequeued_ids) RETURNING object_id, processed_by"
	rows, err := q.QueryContext(ctx, query, outdated, int64(count), processorID)
	if err != nil {
		return nil, fmt.Errorf("StateController::acquire_queued_objects: %w", err)
	}
	defer rows.Close()
	return scanQueuedObjects(rows)
}

// deleteQueuedObjects removes the queue entries of objectIDs that are
// claimed by processorID and returns how many were removed.
func deleteQueuedObjects(ctx context.Context, q Querier, table string, objectIDs []string, processorID string) (int, error) {
	numDeleted := 0
	for start := 0; start < len(objectIDs); start += objectsPerQuery {
		chunk := objectIDs[start:min(start+objectsPerQuery, len(objectIDs))]
		var b strings.Builder
		b.WriteString("DELETE FROM ")
		b.WriteString(table)
		b.WriteString(" WHERE object_id IN(")
		args := make([]any, 0, len(chunk)+1)
		for i, id := range chunk {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("$" + strconv.Itoa(i+1))
			args = append(args, id)
		}
		b.WriteString(") AND processed_by = $" + strconv.Itoa(len(chunk)+1))
		args = append(args, processorID)
		result, err := q.ExecContext(ctx, b.String(), args...)
		if err != nil {
			return numDeleted, fmt.Errorf("StateController::delete_queued_objects: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return numDeleted, err
		}
		numDeleted += int(n)
	}
	return numDeleted, nil
}
