package statecontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// Enqueuer requests state handling for single objects of one controller,
// outside the periodic scan (Core: controller::Enqueuer).
type Enqueuer[ID ObjectID] struct {
	pool  *sql.DB
	table string
}

// NewEnqueuer returns an Enqueuer for the controller whose queued objects
// table is queuedObjectsTable (IO.QueuedObjectsTableName).
func NewEnqueuer[ID ObjectID](pool *sql.DB, queuedObjectsTable string) *Enqueuer[ID] {
	return &Enqueuer[ID]{pool: pool, table: queuedObjectsTable}
}

// EnqueueObject requests state handling for objectID. It returns false if
// the object was already queued.
func (e *Enqueuer[ID]) EnqueueObject(ctx context.Context, objectID ID) (bool, error) {
	conn, err := e.pool.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	n, err := queueObjects(ctx, conn, e.table, []string{objectID.String()})
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// errLock is Core's IterationError::LockError.
var errLock = errors.New("unable to acquire lock and start iteration")

// objectIDSet is the latest complete set of object ids read from the
// database by this controller replica.
type objectIDSet[ID ObjectID] = atomic.Pointer[map[ID]struct{}]

// periodicEnqueuer periodically enqueues state handling tasks for all
// objects the controller manages. Queue insertion runs on only one
// controller instance at a time: the instance that holds the iteration
// work lock.
type periodicEnqueuer[ID ObjectID, S, CS any] struct {
	pool    *sql.DB
	locks   *worklock.Handle
	io      IO[ID, S, CS]
	emitter *enqueuerMetricsEmitter
	config  IterationConfig
	// perObjectState, when set, has the series of objects that disappear
	// from the live set cleared: they were deleted outside the controller,
	// so no handler iteration will ever observe the deletion.
	perObjectState *PerObjectStateRecorder
	// knownObjectIDs are the live object ids seen by the previous
	// iteration.
	knownObjectIDs map[string]struct{}
	// pendingClears are removed ids that are re-cleared each iteration
	// until the deadline, so a handler task that was already running when
	// its object was deleted cannot resurrect the series.
	pendingClears map[string]time.Time
	// objectIDsFromDatabase, when set, receives the complete object id
	// list for aggregate metric filtering.
	objectIDsFromDatabase *objectIDSet[ID]
}

type enqueuerIterationResult struct {
	// skippedIteration is true if the iteration lock could not be obtained.
	skippedIteration bool
	// iteration is the iteration that was started, if one was.
	iteration *ControllerIteration
}

// sleepOrDone waits for d or until ctx is done.
func sleepOrDone(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func randomJitter(maxJitterMillis uint64) time.Duration {
	if maxJitterMillis == 0 {
		return 0
	}
	return time.Duration(rand.Uint64()%maxJitterMillis) * time.Millisecond
}

// run performs iterations, one per IterationTime plus jitter, until ctx is
// done. An iteration that is under way is not interrupted.
func (e *periodicEnqueuer[ID, S, CS]) run(ctx context.Context) {
	maxJitter := uint64(e.config.IterationTime.Milliseconds() / 3)
	errJitter := uint64(e.config.IterationTime.Milliseconds() / 5)
	for ctx.Err() == nil {
		tickStarted := time.Now()
		result := e.runSingleIteration()

		// Jitter gives other controller instances a chance to pick up the
		// lock. An instance that got the lock waits longer at most than
		// one that failed to get it, which biases the next iteration
		// towards a different instance.
		iterationMaxJitter := maxJitter
		if result.skippedIteration {
			iterationMaxJitter = errJitter
		}
		remaining := max(e.config.IterationTime-time.Since(tickStarted), 0)
		sleepOrDone(ctx, remaining+randomJitter(iterationMaxJitter))
	}
	slog.Info("PeriodicEnqueuer stop was requested", "controller", e.io.LogSpanControllerName())
}

// runSingleIteration lists all objects, takes the iteration lock and queues
// the objects, then records the iteration's metrics.
func (e *periodicEnqueuer[ID, S, CS]) runSingleIteration() enqueuerIterationResult {
	ctx := context.Background()
	metrics := periodicEnqueuerMetrics{recordingStartedAt: time.Now()}
	var result enqueuerIterationResult

	iteration, err := e.refreshObjectIDsAndHandleIteration(ctx, &metrics)
	switch {
	case err == nil:
		result.iteration = &iteration
	case errors.Is(err, errLock):
		result.skippedIteration = true
	default:
		slog.Error("PeriodicEnqueuer iteration failed", "controller", e.io.LogSpanControllerName(), "error", err)
	}
	if e.emitter != nil {
		e.emitter.emitIterationCountersAndHistograms(&metrics)
	}
	return result
}

// refreshObjectIDsAndHandleIteration refreshes the optional replica-local
// object id list before competing for the queue lock, so replicas that do
// not win the lock also filter their metrics.
func (e *periodicEnqueuer[ID, S, CS]) refreshObjectIDsAndHandleIteration(ctx context.Context, metrics *periodicEnqueuerMetrics) (ControllerIteration, error) {
	var objectIDs []ID
	haveObjectIDs := false
	if e.objectIDsFromDatabase != nil {
		ids, err := e.io.ListObjects(ctx, e.pool)
		if err != nil {
			return ControllerIteration{}, fmt.Errorf("unable to perform database transaction: %w", err)
		}
		set := make(map[ID]struct{}, len(ids))
		for _, id := range ids {
			set[id] = struct{}{}
		}
		e.objectIDsFromDatabase.Store(&set)
		objectIDs, haveObjectIDs = ids, true
	}
	// The lock winner reuses the published list instead of reading it
	// again.
	return e.lockAndHandleIteration(ctx, metrics, objectIDs, haveObjectIDs)
}

func (e *periodicEnqueuer[ID, S, CS]) lockAndHandleIteration(ctx context.Context, metrics *periodicEnqueuerMetrics, objectIDs []ID, haveObjectIDs bool) (ControllerIteration, error) {
	table := e.io.IterationIDTableName()
	locked, err := lockAndStartIteration(ctx, e.pool, e.locks, table)
	if err != nil {
		slog.Error("PeriodicEnqueuer was not able to start run", "iteration_table_id", table, "error", err)
		return ControllerIteration{}, errLock
	}
	// The lock covers the work done in this iteration.
	defer locked.WorkLock.Drop()

	id := locked.Iteration.ID
	metrics.iterationID = &id
	if err := e.enqueueObjects(ctx, metrics, objectIDs, haveObjectIDs); err != nil {
		return ControllerIteration{}, err
	}
	return locked.Iteration, nil
}

// enqueueObjects identifies all active objects the controller manages and
// enqueues them for state handler execution.
func (e *periodicEnqueuer[ID, S, CS]) enqueueObjects(ctx context.Context, metrics *periodicEnqueuerMetrics, objectIDs []ID, haveObjectIDs bool) error {
	// The list might change while more data is fetched. That is fine: the
	// next iteration also finds objects that were added after this read.
	if !haveObjectIDs {
		ids, err := e.io.ListObjects(ctx, e.pool)
		if err != nil {
			return fmt.Errorf("unable to perform database transaction: %w", err)
		}
		objectIDs = ids
	}
	queuedObjects := make([]string, len(objectIDs))
	for i, id := range objectIDs {
		queuedObjects[i] = id.String()
	}

	if e.perObjectState != nil {
		now := time.Now()
		previous := e.knownObjectIDs
		e.knownObjectIDs = make(map[string]struct{}, len(queuedObjects))
		for _, id := range queuedObjects {
			if _, known := previous[id]; known {
				delete(previous, id)
			} else {
				// Re-created while a deletion re-clear was pending: it is
				// live again, stop clearing it.
				delete(e.pendingClears, id)
			}
			e.knownObjectIDs[id] = struct{}{}
		}
		// A handler task dispatched before the deletion may still be
		// running and record again after a clear, so removed ids stay on
		// the re-clear list until no in-flight handler can outlive them.
		clearUntil := now.Add(e.config.MaxObjectHandlingTime)
		for gone := range previous {
			e.pendingClears[gone] = clearUntil
		}
		for id, deadline := range e.pendingClears {
			e.perObjectState.Clear(id)
			if !deadline.After(now) {
				delete(e.pendingClears, id)
			}
		}
	}

	tx, err := e.pool.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("unable to perform database transaction: %w", err)
	}
	n, err := queueObjects(ctx, tx, e.io.QueuedObjectsTableName(), queuedObjects)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("unable to perform database transaction: %w", err)
	}
	metrics.numEnqueuedObjects = n
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("unable to perform database transaction: %w", err)
	}
	return nil
}

// periodicEnqueuerMetrics are the metrics of one enqueuer iteration.
type periodicEnqueuerMetrics struct {
	recordingStartedAt time.Time
	iterationID        *int64
	// numEnqueuedObjects is how many objects were freshly enqueued.
	numEnqueuedObjects int
}

type enqueuerMetricsEmitter struct {
	enqueuerIterationLatency  *Histogram
	numEnqueuedObjectsCounter *Counter
}

func newEnqueuerMetricsEmitter(objectType string, meter *Meter) *enqueuerMetricsEmitter {
	return &enqueuerMetricsEmitter{
		enqueuerIterationLatency: meter.Histogram(objectType+"_enqueuer_iteration_latency",
			fmt.Sprintf("The overall time it took to enqueue state handling tasks for all %s in the system", objectType), "ms"),
		numEnqueuedObjectsCounter: meter.Counter(objectType+"_object_tasks_enqueued",
			fmt.Sprintf("Number of object handling tasks freshly enqueued for objects of type %s", objectType)),
	}
}

func (e *enqueuerMetricsEmitter) emitIterationCountersAndHistograms(metrics *periodicEnqueuerMetrics) {
	e.enqueuerIterationLatency.Record(1000 * time.Since(metrics.recordingStartedAt).Seconds())
	e.numEnqueuedObjectsCounter.Add(uint64(metrics.numEnqueuedObjects))
}
