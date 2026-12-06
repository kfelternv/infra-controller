package statecontroller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// missingObjectState is the `missing` token used when an object's state row
// is gone from the database; the per-object metrics clear path matches on
// it.
const missingObjectState = "object_state"

// noWaitLimit stands for Core's Duration::MAX.
const noWaitLimit = time.Duration(math.MaxInt64)

// errQueueClaimTimeout is Core's IterationError::QueueClaimTimeout.
var errQueueClaimTimeout = errors.New("queue claim exceeded the object handling deadline")

// stateProcessor executes the state handler for all objects where state
// handling is requested (Core: StateProcessor).
type stateProcessor[ID ObjectID, S, CS, SV, OM, IM any] struct {
	pool            *sql.DB
	handlerServices SV
	io              IO[ID, S, CS]
	stateHandler    StateHandler[ID, S, CS, SV, OM]
	metricEmitter   *processorMetricsEmitter
	metricHolder    *metricHolder[CS, OM, IM]
	// perObjectState, when set, gets every processed object's state, SLA
	// and manual-intervention status.
	perObjectState *PerObjectStateRecorder

	objectMetrics map[ID]collectedMetrics[CS, OM]
	// objectIDsFromDatabase is the latest complete object id list. It only
	// decides which retained measurements contribute to aggregate metrics.
	objectIDsFromDatabase *objectIDSet[ID]
	config                IterationConfig
	// results receives the result of every object handling task. Its
	// capacity is MaxConcurrency, so a task never blocks on it.
	results chan objectHandlingTaskResult[ID, CS, OM]
	// inFlight is how many object handling tasks are executing or have a
	// result waiting in results.
	inFlight int
	// completedObjects are objects whose task finished but whose queue
	// entry has not been deleted yet.
	completedObjects map[ID]struct{}
	// requeueObjects are objects for which another task should be queued.
	requeueObjects         map[ID]struct{}
	lastLogTime            time.Time
	lastMetricEmissionTime time.Time
	statsSinceLastLog      statsSinceLastLog
	// processorID identifies this processor in the queued objects table.
	processorID        string
	stateChangeEmitter *StateChangeEmitter[ID, CS]
}

type objectHandlingTaskResult[ID ObjectID, CS, OM any] struct {
	objectID ID
	metrics  ObjectHandlerMetrics[CS, OM]
}

type collectedMetrics[CS, OM any] struct {
	metrics     ObjectHandlerMetrics[CS, OM]
	collectedAt time.Time
}

type processorIterationResult struct {
	// numDispatchedTasks is how many tasks were dequeued and dispatched.
	numDispatchedTasks int
	// numCompletedTasks is how many tasks completed.
	numCompletedTasks int
}

type statsSinceLastLog struct {
	numDispatchedTasks      int
	numCompletedTasks       int
	numErroredTasks         int
	numDeletedQueuedObjects int
	numRequeuedObjects      int
}

// run performs iterations until ctx is done, then waits for the work this
// processor already claimed and finalizes its queue entries.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) run(ctx context.Context) {
	dispatchInterval := p.config.ProcessorDispatchInterval
	maxJitter := uint64(dispatchInterval.Milliseconds() / 3)

	for ctx.Err() == nil {
		start := time.Now()
		iterationTime := dispatchInterval + randomJitter(maxJitter)
		nextDispatchAt := start.Add(iterationTime)

		result, err := p.runSingleIteration(iterationTime, true)
		if err != nil {
			slog.Error("State processor iteration error", "controller", p.io.LogSpanControllerName(), "error", err)
		} else if result.numCompletedTasks > 1 {
			// Tasks completed, so there is a chance more can be dispatched:
			// run another iteration without backoff.
			nextDispatchAt = start
		}

		// The iteration might not have used up the dispatch interval if
		// all dispatched tasks finished earlier.
		sleepOrDone(ctx, time.Until(nextDispatchAt))
	}

	slog.Info("State processor stop was requested", "controller", p.io.LogSpanControllerName())
	p.drain()
}

// remainingCapacity is how many more object handling tasks can be spawned.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) remainingCapacity() int {
	return max(p.config.MaxConcurrency-p.inFlight, 0)
}

// runSingleIteration dispatches as many object handling tasks as possible,
// waits up to maxCompletionWaitTime for completions and finalizes the
// completed objects.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) runSingleIteration(maxCompletionWaitTime time.Duration, allowRequeue bool) (processorIterationResult, error) {
	iterationStartedAt := time.Now()
	result, err := func() (processorIterationResult, error) {
		numDispatched, err := p.dequeueAndDispatchObjectHandlingTasks()
		if err != nil {
			return processorIterationResult{}, err
		}
		numCompleted := p.waitAndProcessObjectHandlingTaskCompletions(maxCompletionWaitTime, allowRequeue)

		// Delete the queue entries of the tasks that finished.
		if err := p.finalizeCompletedObjects(); err != nil {
			return processorIterationResult{}, err
		}
		p.emitMetricsIfNecessary()
		if p.metricEmitter != nil {
			p.metricEmitter.iterationLatency.Record(1000 * time.Since(iterationStartedAt).Seconds())
		}
		return processorIterationResult{numDispatchedTasks: numDispatched, numCompletedTasks: numCompleted}, nil
	}()
	p.emitPeriodicLogIfNecessary()
	return result, err
}

// emitMetricsIfNecessary recalculates the aggregate metrics once per
// MetricEmissionInterval.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) emitMetricsIfNecessary() {
	if time.Now().Before(p.lastMetricEmissionTime.Add(p.config.MetricEmissionInterval)) {
		return
	}
	p.emitMetrics()
}

// emitMetrics calculates aggregate metrics over all objects that have been
// processed, publishes them, and evicts the metrics of objects that were
// not refreshed within MetricHoldTime.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) emitMetrics() {
	now := time.Now()
	p.lastMetricEmissionTime = now

	// Totals are filtered by the latest id list without removing cache
	// entries: a newly processed id may appear in the next listing.
	var fromDatabase *map[ID]struct{}
	if p.objectIDsFromDatabase != nil {
		fromDatabase = p.objectIDsFromDatabase.Load()
	}
	var common CommonIterationMetrics
	var specific IM
	for objectID, collected := range p.objectMetrics {
		if fromDatabase != nil {
			if _, exists := (*fromDatabase)[objectID]; !exists {
				continue
			}
		}
		mergeCommonObjectHandlingMetrics(&common, &collected.metrics.Common, p.io.MetricStateNames)
		p.metricHolder.specificEmitter.MergeObjectHandlingMetrics(&specific, &collected.metrics.Specific)
	}

	minAge := now.Add(-p.config.MetricHoldTime)
	for objectID, collected := range p.objectMetrics {
		if collected.collectedAt.Before(minAge) {
			delete(p.objectMetrics, objectID)
		}
	}

	emitObjectMetricsAsLog(p.io.LogSpanControllerName(), &common)

	p.metricHolder.lastIterationSpecificMetrics.Update(specific)
	p.metricHolder.lastIterationCommonMetrics.Update(common)
}

func (p *stateProcessor[ID, S, CS, SV, OM, IM]) emitPeriodicLogIfNecessary() {
	now := time.Now()
	if now.Before(p.lastLogTime.Add(p.config.ProcessorLogInterval)) {
		return
	}
	p.lastLogTime = now
	stats := p.statsSinceLastLog
	p.statsSinceLastLog = statsSinceLastLog{}
	slog.Info("state_processor",
		"controller", p.io.LogSpanControllerName(),
		"in_flight_task_count", p.inFlight,
		"completed_task_count", stats.numCompletedTasks,
		"dispatched_task_count", stats.numDispatchedTasks,
		"requeued_object_count", stats.numRequeuedObjects,
		"errored_task_count", stats.numErroredTasks)
}

// waitAndProcessObjectHandlingTaskCompletions processes all finished object
// handling tasks and returns how many there were. If tasks are running and
// none has finished, it waits up to maxDuration for the first one. It waits
// for a single task rather than for all of them, so in the common case it
// just reports what completed since the last iteration.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) waitAndProcessObjectHandlingTaskCompletions(maxDuration time.Duration, allowRequeue bool) int {
	var results []objectHandlingTaskResult[ID, CS, OM]
	if p.inFlight > 0 {
		var timeout <-chan time.Time
		if maxDuration != noWaitLimit {
			timer := time.NewTimer(maxDuration)
			defer timer.Stop()
			timeout = timer.C
		}
		// A result that is already there wins over an expired timeout.
		select {
		case r := <-p.results:
			results = append(results, r)
		default:
			select {
			case r := <-p.results:
				results = append(results, r)
			case <-timeout:
				// Tasks are still running. That is not an error unless
				// they exceed the object handling time, which is recorded
				// elsewhere.
				slog.Info(fmt.Sprintf("%d tasks still running after iteration", p.inFlight), "in_flight_task_count", p.inFlight)
			}
		}
		for len(results) > 0 {
			select {
			case r := <-p.results:
				results = append(results, r)
				continue
			default:
			}
			break
		}
	}

	now := time.Now()
	for _, r := range results {
		p.inFlight--
		p.processObjectHandlingTaskResult(r, allowRequeue, now)
	}
	if p.metricEmitter != nil {
		if len(results) > 0 {
			p.metricEmitter.completedTasksCounter.Add(uint64(len(results)))
		}
		p.metricEmitter.runningTasksGauge.Record(uint64(p.inFlight))
	}
	return len(results)
}

// dequeueAndDispatchObjectHandlingTasks claims as many queued objects as
// there is capacity for and starts a handling task for each.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) dequeueAndDispatchObjectHandlingTasks() (int, error) {
	capacity := p.remainingCapacity()
	if capacity == 0 {
		return 0, nil
	}

	// Postgres starts the reservation clock at transaction start. Claiming,
	// dispatching and handling share a deadline that starts earlier, so a
	// delayed claim cannot outlive the reservation and start new work.
	deadline := time.Now().Add(p.config.MaxObjectHandlingTime)
	count := uint32(min(capacity, math.MaxUint32))
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	claimed, err := func() ([]QueuedObject, error) {
		tx, err := p.pool.BeginTx(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("unable to perform database transaction: %w", err)
		}
		queued, err := acquireQueuedObjects(ctx, tx, p.io.QueuedObjectsTableName(), count, p.processorID, p.config.MaxObjectHandlingTime*3)
		if err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("unable to perform database transaction: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("unable to perform database transaction: %w", err)
		}
		return queued, nil
	}()
	// A committed reservation that came back at or after the deadline is
	// left to expire rather than dispatched or deleted: its ownership may
	// already have changed.
	if !time.Now().Before(deadline) {
		return 0, errQueueClaimTimeout
	}
	if err != nil {
		return 0, err
	}

	objects := make([]ID, 0, len(claimed))
	for _, object := range claimed {
		id, err := p.io.ParseObjectID(object.ObjectID)
		if err != nil {
			slog.Error("Can not convert queued object ID to IO::ObjectID format",
				"controller", p.io.LogSpanControllerName(), "object_id", object.ObjectID)
			continue
		}
		objects = append(objects, id)
	}

	numDispatched := len(objects)
	p.statsSinceLastLog.numDispatchedTasks += numDispatched
	for _, objectID := range objects {
		p.dispatchObjectHandlingTask(objectID, deadline)
	}
	if p.metricEmitter != nil && numDispatched > 0 {
		p.metricEmitter.dispatchedTasksCounter.Add(uint64(numDispatched))
	}
	return numDispatched, nil
}

// dispatchObjectHandlingTask runs the state handling for one queued object
// in its own goroutine.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) dispatchObjectHandlingTask(objectID ID, deadline time.Time) {
	p.inFlight++
	env := processEnv[ID, S, CS, SV, OM, IM]{
		pool:               p.pool,
		services:           p.handlerServices, // each task gets its own copy
		io:                 p.io,
		handler:            p.stateHandler,
		metricsEmitter:     p.metricHolder.emitter,
		stateChangeEmitter: p.stateChangeEmitter,
		perObjectState:     p.perObjectState,
	}
	results := p.results
	go func() {
		metrics := processObject(objectID, env, deadline)
		results <- objectHandlingTaskResult[ID, CS, OM]{objectID: objectID, metrics: metrics}
	}()
}

// finalizeCompletedObjects replaces the completed claims with the requested
// follow-up entries in one transaction, so a failed commit cannot lose
// queued work.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) finalizeCompletedObjects() error {
	if len(p.completedObjects) == 0 {
		return nil
	}
	objectIDs := make([]string, 0, len(p.completedObjects))
	for id := range p.completedObjects {
		objectIDs = append(objectIDs, id.String())
	}
	queue := make([]string, 0, len(p.requeueObjects))
	for id := range p.requeueObjects {
		queue = append(queue, id.String())
	}

	ctx := context.Background()
	table := p.io.QueuedObjectsTableName()
	tx, err := p.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	numDeleted, err := deleteQueuedObjects(ctx, tx, table, objectIDs, p.processorID)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	numRequeued, err := queueObjects(ctx, tx, table, queue)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	if len(objectIDs) != numDeleted {
		slog.Error("BUG: Not all objects have been deleted from the database after cleanup")
	}
	p.statsSinceLastLog.numDeletedQueuedObjects += numDeleted
	p.statsSinceLastLog.numRequeuedObjects += numRequeued
	if p.metricEmitter != nil {
		p.metricEmitter.requeuedTasksCounter.Add(uint64(numRequeued))
	}
	clear(p.completedObjects)
	clear(p.requeueObjects)
	return nil
}

func (p *stateProcessor[ID, S, CS, SV, OM, IM]) processObjectHandlingTaskResult(result objectHandlingTaskResult[ID, CS, OM], allowRequeue bool, collectedAt time.Time) {
	// The queue entry is not removed here. It is remembered and removed
	// later, so it is not forgotten if there is a transient database error.
	p.completedObjects[result.objectID] = struct{}{}
	// Transitions, invalidated snapshots and committed Wait requests are
	// requeued immediately, so follow-up work does not depend on the
	// periodic scan.
	common := &result.metrics.Common
	if allowRequeue && (common.NextState != nil || common.IterationInvalidated || common.RequeueImmediately) {
		p.requeueObjects[result.objectID] = struct{}{}
	}

	p.statsSinceLastLog.numCompletedTasks++
	if common.Error != nil {
		p.statsSinceLastLog.numErroredTasks++
		if p.metricEmitter != nil {
			p.metricEmitter.erroredTasksCounter.Add(1)
		}
	}
	p.objectMetrics[result.objectID] = collectedMetrics[CS, OM]{metrics: result.metrics, collectedAt: collectedAt}
}

// drain waits for all work already claimed by this processor and finalizes
// its queue entries. No new queue rows are acquired.
func (p *stateProcessor[ID, S, CS, SV, OM, IM]) drain() {
	slog.Info("State processor draining", "controller", p.io.LogSpanControllerName(), "in_flight_task_count", p.inFlight)
	for p.inFlight > 0 {
		p.waitAndProcessObjectHandlingTaskCompletions(noWaitLimit, true)
	}
	if err := p.finalizeCompletedObjects(); err != nil {
		slog.Error("Failed to finalize completed objects while draining",
			"controller", p.io.LogSpanControllerName(), "error", err, "completed_task_count", len(p.completedObjects))
	}
	p.emitMetrics()
	slog.Info("State processor drained", "controller", p.io.LogSpanControllerName())
}

// processEnv is what one object handling task needs.
type processEnv[ID ObjectID, S, CS, SV, OM, IM any] struct {
	pool               *sql.DB
	services           SV
	io                 IO[ID, S, CS]
	handler            StateHandler[ID, S, CS, SV, OM]
	metricsEmitter     *stateProcessorMetricEmitter[CS, OM, IM]
	stateChangeEmitter *StateChangeEmitter[ID, CS]
	perObjectState     *PerObjectStateRecorder
}

// commonRecorder guards the common metrics of one task. The handling body
// writes through it; once the task timed out and its result was taken,
// later writes by the abandoned body are dropped.
type commonRecorder[CS any] struct {
	mu        sync.Mutex
	abandoned bool
	common    CommonObjectHandlerMetrics[CS]
}

func (r *commonRecorder[CS]) set(f func(c *CommonObjectHandlerMetrics[CS])) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.abandoned {
		f(&r.common)
	}
}

type bodyResult[CS, OM any] struct {
	outcome  StateHandlerOutcome[CS]
	err      *StateHandlerError
	specific OM
}

// processObject handles one claimed object: it loads the snapshot, runs the
// handler, persists the result, and returns the metrics of the run (Core:
// process_object). Everything shares the claim's deadline.
func processObject[ID ObjectID, S, CS, SV, OM, IM any](objectID ID, env processEnv[ID, S, CS, SV, OM, IM], deadline time.Time) ObjectHandlerMetrics[CS, OM] {
	start := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	recorder := &commonRecorder[CS]{}
	done := make(chan bodyResult[CS, OM], 1)
	go func() {
		var r bodyResult[CS, OM]
		r.outcome, r.err = handleObject(ctx, objectID, env, deadline, recorder, &r.specific)
		done <- r
	}()

	var metrics ObjectHandlerMetrics[CS, OM]
	var result bodyResult[CS, OM]
	timedOut := false
	timer := time.NewTimer(time.Until(deadline))
	select {
	case result = <-done:
	case <-timer.C:
		// A body that finished at the deadline still wins.
		select {
		case result = <-done:
		default:
			timedOut = true
		}
	}
	timer.Stop()
	// Past the deadline every database call of the body fails on its
	// context. Core aborts the body at the deadline instead, so such a
	// failure is the timeout.
	if !timedOut && result.err != nil && !time.Now().Before(deadline) {
		timedOut = true
	}

	recorder.mu.Lock()
	recorder.abandoned = timedOut
	metrics.Common = recorder.common
	recorder.mu.Unlock()
	if !timedOut {
		metrics.Specific = result.specific
	}
	metrics.Common.HandlerLatency = time.Since(start)

	// Emit the state changed event to registered hooks.
	if metrics.Common.NextState != nil {
		env.stateChangeEmitter.Emit(StateChangeEvent[ID, CS]{
			ObjectID:      objectID,
			PreviousState: metrics.Common.InitialState,
			NewState:      *metrics.Common.NextState,
			Timestamp:     time.Now().UTC(),
		})
	}

	// Emit the object handling metrics for this state handler invocation.
	if env.metricsEmitter != nil {
		env.metricsEmitter.emitObjectCountersAndHistograms(&metrics)
	}

	deleted := !timedOut && result.err == nil && result.outcome.Kind == KindDeleted
	var handlingErr *StateHandlerError
	switch {
	case timedOut:
		state := ""
		if metrics.Common.InitialState != nil {
			state = fmt.Sprintf("%+v", *metrics.Common.InitialState)
		}
		handlingErr = Timeout(objectID.String(), state)
	case result.err != nil && result.err.Kind == ErrIterationInvalidated:
		slog.Info("Controller iteration invalidated", "object_id", objectID.String(), "source_ref", result.err.SourceRef.String())
		metrics.Common.IterationInvalidated = true
	case result.err != nil:
		handlingErr = result.err
	}
	if handlingErr != nil {
		slog.Warn("State handler error", "object_id", objectID.String(), "error", handlingErr)
		metrics.Common.Error = handlingErr
	}

	// Record the object's state as per-object gauges: the committed
	// post-transition state when this iteration transitioned, the observed
	// state otherwise. Objects that are deleted, or whose state vanished
	// from the database, have their series removed.
	if recorder := env.perObjectState; recorder != nil {
		finalState := metrics.Common.NextState
		if finalState == nil {
			finalState = metrics.Common.InitialState
		}
		objectGone := deleted ||
			(finalState != nil && env.io.IsTerminalDeleted(*finalState)) ||
			(metrics.Common.Error != nil && metrics.Common.Error.Kind == ErrMissingData && metrics.Common.Error.Missing == missingObjectState)
		switch {
		case objectGone:
			recorder.Clear(objectID.String())
		case !metrics.Common.IterationInvalidated && finalState != nil && metrics.Common.StateEnteredAt != nil:
			state, substate := env.io.MetricStateNames(*finalState)
			var manualIntervention ManualIntervention
			reason, required := env.io.ManualInterventionReason(*finalState)
			e := metrics.Common.Error
			switch {
			case required:
				manualIntervention = ManualInterventionRequiredFor(reason)
			case e != nil && e.Kind == ErrManualInterventionRequired:
				manualIntervention = ManualInterventionRequiredFor(e.MetricLabel())
			case e == nil || e.Kind == ErrTimeInStateAboveSLA:
				// An SLA breach is a symptom, not an intervention trigger.
				manualIntervention = ManualInterventionNotRequired()
			default:
				// Any other error leaves the status undetermined this
				// iteration.
				manualIntervention = ManualInterventionUnknown()
			}
			recorder.Record(objectID.String(), state, substate, *metrics.Common.StateEnteredAt, metrics.Common.SLA, manualIntervention)
		default:
			// The state could not be loaded, or a conditional write
			// rejected this iteration. Keep existing series alive until
			// the next pass can record a fresh observation.
			recorder.Touch(objectID.String())
		}
	}

	return metrics
}

// handleObject is the part of processObject that Core runs under the
// deadline timeout. It returns the handler's outcome, or the error of the
// iteration.
func handleObject[ID ObjectID, S, CS, SV, OM, IM any](ctx context.Context, objectID ID, env processEnv[ID, S, CS, SV, OM, IM], deadline time.Time, recorder *commonRecorder[CS], specific *OM) (StateHandlerOutcome[CS], *StateHandlerError) {
	var none StateHandlerOutcome[CS]

	// Task scheduling consumes the same budget as the claim. Do not even
	// load a snapshot if the task first runs after that budget is gone.
	if !time.Now().Before(deadline) {
		return none, Timeout(objectID.String(), "")
	}
	snapshot, err := env.io.LoadObjectState(ctx, env.pool, objectID)
	if err != nil {
		return none, asHandlerError(err, DBError)
	}
	if snapshot == nil {
		return none, MissingData(objectID.String(), missingObjectState)
	}
	controllerState, err := env.io.LoadControllerState(ctx, objectID, snapshot)
	if err != nil {
		return none, asHandlerError(err, DBError)
	}
	stateSLA := env.io.StateSLA(controllerState, snapshot)
	recorder.set(func(c *CommonObjectHandlerMetrics[CS]) {
		initial := controllerState.Value
		enteredAt := controllerState.Version.Timestamp()
		c.InitialState = &initial
		c.StateEnteredAt = &enteredAt
		c.TimeInState = time.Since(enteredAt)
		if c.TimeInState < 0 {
			// A very large duration shows something is wrong.
			c.TimeInState = 24 * time.Hour
		}
		c.TimeInStateAboveSLA = stateSLA.TimeInStateAboveSLA
		c.SLA = stateSLA.SLA
	})

	services := env.services
	pendingDBWrites := &DBWriteBatch{}
	hctx := &StateHandlerContext[SV, OM]{
		Deadline:        deadline,
		Services:        &services,
		Metrics:         specific,
		PendingDBWrites: pendingDBWrites,
	}
	outcome, handlerRawErr := env.handler.HandleObjectState(ctx, objectID, snapshot, controllerState.Value, hctx)

	// Which transaction persists the outcome? If the handler succeeded and
	// gave back a transaction, that one; otherwise a new one.
	var handlerErr *StateHandlerError
	var tx *sql.Tx
	// Whatever path returns early, an open transaction is rolled back, as
	// dropping it does in Core.
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	if handlerRawErr == nil {
		tx = outcome.TakeTransaction()
		if tx == nil {
			if tx, err = env.pool.BeginTx(ctx, nil); err != nil {
				return none, TransactionError(err)
			}
		}
		if err := pendingDBWrites.ApplyAll(ctx, tx); err != nil {
			writeErr := asHandlerError(err, DBError)
			if writeErr.Kind == ErrIterationInvalidated {
				rollbackErr := tx.Rollback()
				tx = nil
				if rollbackErr != nil {
					return none, TransactionError(rollbackErr)
				}
				return none, writeErr
			}
			// An error running the writes counts as the handler outcome.
			handlerErr = writeErr
		}
	} else {
		// Core's handler returns either an outcome or an error. A Go
		// handler that returned both gets its transaction rolled back.
		if stray := outcome.TakeTransaction(); stray != nil {
			_ = stray.Rollback()
		}
		handlerErr = asHandlerError(handlerRawErr, GenericError)
		if handlerErr.Kind == ErrIterationInvalidated {
			return none, handlerErr
		}
		if tx, err = env.pool.BeginTx(ctx, nil); err != nil {
			return none, TransactionError(err)
		}
	}

	var nextState *CS
	var nextStateEnteredAt *time.Time
	var nextStateSLA *time.Duration
	if handlerErr == nil && outcome.Kind == KindTransition {
		next := outcome.NextState
		nextState = &next
		if reflect.DeepEqual(next, controllerState.Value) {
			slog.Warn("Transition to current state", "next_state", fmt.Sprintf("%+v", next), "object_id", objectID.String())
		}
		newVersion := controllerState.Version.Increment()
		enteredAt := newVersion.Timestamp()
		nextStateEnteredAt = &enteredAt
		// Resolve the SLA of the state being entered, so the committing
		// iteration publishes it without a one-iteration gap.
		nextStateSLA = env.io.StateSLA(configversion.NewVersioned(next, newVersion), snapshot).SLA
		applied, err := env.io.PersistControllerState(ctx, tx, objectID, controllerState.Version, newVersion, next)
		if err != nil {
			return none, asHandlerError(err, DBError)
		}
		if !applied {
			// The state transition did not apply, so roll back the
			// handler's other writes too, including queued observations.
			rollbackErr := tx.Rollback()
			tx = nil
			if rollbackErr != nil {
				return none, TransactionError(rollbackErr)
			}
			return none, &StateHandlerError{Kind: ErrIterationInvalidated, SourceRef: callerRef(0)}
		}
		if err := env.io.PersistStateHistory(ctx, tx, objectID, newVersion, next); err != nil {
			return none, asHandlerError(err, DBError)
		}
	}

	isSuccess := handlerErr == nil

	// If the handler neither transitioned nor failed, but the object is in
	// the state for longer than the SLA allows, the outcome becomes an
	// error.
	if isSuccess && stateSLA.TimeInStateAboveSLA {
		switch outcome.Kind {
		case KindWait:
			handlerErr = TimeInStateAboveSLA(`Wait("` + outcome.Reason + `")`)
		case KindDoNothing:
			handlerErr = TimeInStateAboveSLA("DoNothing")
		}
	}
	deleted := handlerErr == nil && outcome.Kind == KindDeleted

	if isSuccess {
		// Commit handler state and outcome before exporting any follow-up
		// scheduling request, so the next pass cannot read uncommitted
		// results.
		if !deleted {
			if err := env.io.PersistOutcome(ctx, tx, objectID, persistentOutcome(&outcome, handlerErr)); err != nil {
				return none, asHandlerError(err, DBError)
			}
		}
		commitErr := tx.Commit()
		tx = nil
		if commitErr != nil {
			return none, TransactionError(commitErr)
		}
	} else {
		// Whatever the reason, the outcome must be stored: the handler's
		// writes are rolled back and the error is recorded on its own.
		_ = tx.Rollback()
		if tx, err = env.pool.BeginTx(ctx, nil); err != nil {
			tx = nil
			return none, TransactionError(err)
		}
		if err := env.io.PersistOutcome(ctx, tx, objectID, persistentOutcome(&outcome, handlerErr)); err != nil {
			return none, asHandlerError(err, DBError)
		}
		commitErr := tx.Commit()
		tx = nil
		if commitErr != nil {
			return none, TransactionError(commitErr)
		}
	}

	// The next state is only reported once the transaction is committed
	// and the next state is certainly reached.
	recorder.set(func(c *CommonObjectHandlerMetrics[CS]) {
		c.NextState = nextState
		c.RequeueImmediately = handlerErr == nil && outcome.Kind == KindWait && outcome.RequeueImmediately
		if nextState != nil {
			c.StateEnteredAt = nextStateEnteredAt
			c.SLA = nextStateSLA
		}
	})

	return outcome, handlerErr
}

// processorMetricsEmitter holds the processor's own instruments.
type processorMetricsEmitter struct {
	iterationLatency       *Histogram
	dispatchedTasksCounter *Counter
	completedTasksCounter  *Counter
	requeuedTasksCounter   *Counter
	erroredTasksCounter    *Counter
	// runningTasksGauge is how many tasks are currently running.
	runningTasksGauge *Gauge
}

func newProcessorMetricsEmitter(objectType string, meter *Meter) *processorMetricsEmitter {
	return &processorMetricsEmitter{
		iterationLatency: meter.Histogram(objectType+"_iteration_latency",
			fmt.Sprintf("Elapsed time of each completed state processor iteration for objects of type %s", objectType), "ms"),
		dispatchedTasksCounter: meter.Counter(objectType+"_object_tasks_dispatched",
			fmt.Sprintf("Number of object handling tasks dequeued and dispatched for processing for objects of type %s", objectType)),
		completedTasksCounter: meter.Counter(objectType+"_object_tasks_completed",
			fmt.Sprintf("Number of object handling tasks completed for objects of type %s", objectType)),
		requeuedTasksCounter: meter.Counter(objectType+"_object_tasks_requeued",
			fmt.Sprintf("Number of object handling tasks requeued for objects of type %s", objectType)),
		erroredTasksCounter: meter.Counter(objectType+"_object_tasks_errored",
			fmt.Sprintf("Number of object handling tasks completed with an error for objects of type %s", objectType)),
		runningTasksGauge: meter.Gauge(objectType+"_object_tasks_running",
			fmt.Sprintf("Number of object handling tasks currently running of type %s", objectType)),
	}
}

// stateProcessorMetricEmitter records the per-invocation counters and
// histograms: the common ones and the object type's own.
type stateProcessorMetricEmitter[CS, OM, IM any] struct {
	common   *commonMetricsEmitter[CS]
	specific MetricsEmitter[OM, IM]
}

func (e *stateProcessorMetricEmitter[CS, OM, IM]) emitObjectCountersAndHistograms(metrics *ObjectHandlerMetrics[CS, OM]) {
	e.common.emitObjectCountersAndHistograms(&metrics.Common)
	e.specific.EmitObjectCountersAndHistograms(&metrics.Specific)
}

// metricHolder stores the metric data shared between the processor and the
// metrics registry (Core: MetricHolder).
type metricHolder[CS, OM, IM any] struct {
	// emitter is nil when the controller has no Meter.
	emitter                      *stateProcessorMetricEmitter[CS, OM, IM]
	specificEmitter              MetricsEmitter[OM, IM]
	lastIterationCommonMetrics   *SharedMetricsHolder[CommonIterationMetrics]
	lastIterationSpecificMetrics *SharedMetricsHolder[IM]
}

func newMetricHolder[CS, OM, IM any](meter *Meter, objectType string, metricHoldTime time.Duration, specific MetricsEmitter[OM, IM], names func(CS) (string, string)) *metricHolder[CS, OM, IM] {
	// The metrics need to show up for longer than the configured refresh
	// time.
	freshPeriod := metricHoldTime + 60*time.Second
	h := &metricHolder[CS, OM, IM]{
		specificEmitter:              specific,
		lastIterationCommonMetrics:   NewSharedMetricsHolder[CommonIterationMetrics](freshPeriod),
		lastIterationSpecificMetrics: NewSharedMetricsHolder[IM](freshPeriod),
	}
	if meter != nil {
		common := newCommonMetricsEmitter(objectType, meter, h.lastIterationCommonMetrics, names)
		specific.Register(objectType, meter, h.lastIterationSpecificMetrics)
		h.emitter = &stateProcessorMetricEmitter[CS, OM, IM]{common: common, specific: specific}
	}
	return h
}

// emitObjectMetricsAsLog writes the aggregate metrics as a single log line.
func emitObjectMetricsAsLog(controller string, metrics *CommonIterationMetrics) {
	totalObjects := 0
	states := map[string]int{}
	statesAboveSLA := map[string]int{}
	errorTypes := map[string]map[string]int{}
	for fullState, stateMetrics := range metrics.StateMetrics {
		totalObjects += stateMetrics.NumObjects
		name := fullState.State
		if fullState.Substate != "" {
			name = fullState.State + "." + fullState.Substate
		}
		for errLabel, count := range stateMetrics.HandlingErrorsPerType {
			if errorTypes[name] == nil {
				errorTypes[name] = map[string]int{}
			}
			errorTypes[name][errLabel] += count
		}
		states[name] = stateMetrics.NumObjects
		if stateMetrics.NumObjectsAboveSLA > 0 {
			statesAboveSLA[name] = stateMetrics.NumObjectsAboveSLA
		}
	}
	toJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			return "{}"
		}
		return string(b)
	}
	slog.Info("State controller object metrics",
		"controller", controller,
		"total_object_count", totalObjects,
		"states", toJSON(states),
		"states_above_sla", toJSON(statesAboveSLA),
		"error_types", toJSON(errorTypes))
}
