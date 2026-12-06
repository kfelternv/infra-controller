package statecontroller

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// StateController evaluates the current state of all objects of one type
// and decides which actions to take to bring the state in line with what
// was requested (Core: StateController).
//
// Every API server instance runs one StateController per object type. The
// instances run in parallel; the iteration work lock and the queued objects
// table make sure only one of them decides the next step for an object at
// a time.
//
// A StateController obtained from BuildForManualIterations is driven by
// calling its Run* methods from one goroutine.
type StateController[ID ObjectID, S, CS, SV, OM, IM any] struct {
	enqueuer  *periodicEnqueuer[ID, S, CS]
	processor *stateProcessor[ID, S, CS, SV, OM, IM]
}

// RunSingleIteration enqueues state handling tasks for all objects and
// processes them. As in Core, it runs processor iterations until no task is
// in flight; entries that were queued again by a transition, an
// invalidation or a requeueing Wait stay queued for the next call.
func (c *StateController[ID, S, CS, SV, OM, IM]) RunSingleIteration() {
	c.RunSingleIterationExt(true)
}

// RunSingleIterationExt is RunSingleIteration with control over whether
// handled objects may be queued again.
func (c *StateController[ID, S, CS, SV, OM, IM]) RunSingleIterationExt(allowRequeue bool) {
	// Stale object metrics make assertions on current metrics harder.
	clear(c.processor.objectMetrics)
	c.enqueuer.runSingleIteration()
	c.runProcessorUntilIdle(allowRequeue)
}

// RunQueuedIterations processes already-queued work without running the
// periodic enqueuer. Entries queued again during the call stay queued.
func (c *StateController[ID, S, CS, SV, OM, IM]) RunQueuedIterations() {
	clear(c.processor.objectMetrics)
	c.runProcessorUntilIdle(true)
}

func (c *StateController[ID, S, CS, SV, OM, IM]) runProcessorUntilIdle(allowRequeue bool) {
	for {
		// Metrics are emitted a single time, after the loop.
		c.processor.lastMetricEmissionTime = time.Now()
		if _, err := c.processor.runSingleIteration(noWaitLimit, allowRequeue); err != nil {
			slog.Error("State processor iteration error", "error", err)
		}
		if c.processor.inFlight == 0 {
			break
		}
	}
	c.processor.emitMetrics()
}

// RunEnqueuerIteration runs one periodic enqueuer iteration. It reports
// whether the iteration was skipped because another instance holds the
// iteration lock, and the iteration that was started otherwise.
func (c *StateController[ID, S, CS, SV, OM, IM]) RunEnqueuerIteration() (skipped bool, iteration *ControllerIteration) {
	r := c.enqueuer.runSingleIteration()
	return r.skippedIteration, r.iteration
}

// RunProcessorIteration runs one processor iteration: it claims and
// dispatches queued objects, waits up to maxCompletionWait for the first
// completion and finalizes what completed. It returns how many tasks were
// dispatched and how many completed.
func (c *StateController[ID, S, CS, SV, OM, IM]) RunProcessorIteration(maxCompletionWait time.Duration, allowRequeue bool) (dispatched, completed int, err error) {
	r, err := c.processor.runSingleIteration(maxCompletionWait, allowRequeue)
	return r.numDispatchedTasks, r.numCompletedTasks, err
}

// InFlightTasks returns how many object handling tasks have not been
// collected yet.
func (c *StateController[ID, S, CS, SV, OM, IM]) InFlightTasks() int { return c.processor.inFlight }

// Drain waits for all work this controller's processor claimed and
// finalizes its queue entries.
func (c *StateController[ID, S, CS, SV, OM, IM]) Drain() { c.processor.drain() }

// ObjectIDsFromDatabaseContains reports whether the latest successfully
// read database id list contains objectID. known is false when filtering is
// not enabled or no list was read yet.
func (c *StateController[ID, S, CS, SV, OM, IM]) ObjectIDsFromDatabaseContains(objectID ID) (contains, known bool) {
	if c.processor.objectIDsFromDatabase == nil {
		return false, false
	}
	set := c.processor.objectIDsFromDatabase.Load()
	if set == nil {
		return false, false
	}
	_, contains = (*set)[objectID]
	return contains, true
}

// MissingArgumentError is returned by a Builder that lacks a required
// setting.
type MissingArgumentError struct{ Argument string }

func (e *MissingArgumentError) Error() string { return "missing parameter " + e.Argument }

// Builder configures a StateController (Core: controller::Builder).
type Builder[ID ObjectID, S, CS, SV, OM, IM any] struct {
	pool                   *sql.DB
	locks                  *worklock.Handle
	iterationConfig        IterationConfig
	objectTypeForMetrics   string
	meter                  *Meter
	io                     IO[ID, S, CS]
	stateHandler           StateHandler[ID, S, CS, SV, OM]
	metricsEmitter         MetricsEmitter[OM, IM]
	services               *SV
	stateChangeEmitter     *StateChangeEmitter[ID, CS]
	processorID            string
	perObjectStateMetrics  *PerObjectStateRecorder
	filterByExistingObject bool
}

// NewBuilder returns a Builder with Core's defaults: the default iteration
// configuration, a handler that does nothing, no custom metrics and no
// state change hooks.
func NewBuilder[ID ObjectID, S, CS, SV, OM, IM any]() *Builder[ID, S, CS, SV, OM, IM] {
	return &Builder[ID, S, CS, SV, OM, IM]{
		iterationConfig:    DefaultIterationConfig(),
		stateHandler:       NoopStateHandler[ID, S, CS, SV, OM]{},
		metricsEmitter:     NoopMetricsEmitter[OM, IM]{},
		stateChangeEmitter: NewStateChangeEmitter[ID, CS](),
	}
}

// Database sets the database pool and the process's work lock manager.
func (b *Builder[ID, S, CS, SV, OM, IM]) Database(pool *sql.DB, locks *worklock.Handle) *Builder[ID, S, CS, SV, OM, IM] {
	b.pool, b.locks = pool, locks
	return b
}

// ProcessorID sets the id of this state controller. It must be unique
// within a deployment: a pod name qualifies, a hostname only if the host
// never runs more than one processor.
func (b *Builder[ID, S, CS, SV, OM, IM]) ProcessorID(processorID string) *Builder[ID, S, CS, SV, OM, IM] {
	b.processorID = processorID
	return b
}

// Services sets the services available to the state handler. Each handler
// invocation gets its own copy of the value.
func (b *Builder[ID, S, CS, SV, OM, IM]) Services(services SV) *Builder[ID, S, CS, SV, OM, IM] {
	b.services = &services
	return b
}

// Meter sets the registry metrics are recorded in and the object type that
// prefixes the metric names, e.g. "carbide_machines".
func (b *Builder[ID, S, CS, SV, OM, IM]) Meter(objectTypeForMetrics string, meter *Meter) *Builder[ID, S, CS, SV, OM, IM] {
	b.objectTypeForMetrics, b.meter = objectTypeForMetrics, meter
	return b
}

// IterationConfig sets how the state controller performs iterations.
func (b *Builder[ID, S, CS, SV, OM, IM]) IterationConfig(config IterationConfig) *Builder[ID, S, CS, SV, OM, IM] {
	b.iterationConfig = config
	return b
}

// IO sets the IO implementation. It is required: Go has no counterpart of
// the Default value Core falls back to.
func (b *Builder[ID, S, CS, SV, OM, IM]) IO(io IO[ID, S, CS]) *Builder[ID, S, CS, SV, OM, IM] {
	b.io = io
	return b
}

// StateHandler sets the function that advances the state of one object.
func (b *Builder[ID, S, CS, SV, OM, IM]) StateHandler(handler StateHandler[ID, S, CS, SV, OM]) *Builder[ID, S, CS, SV, OM, IM] {
	b.stateHandler = handler
	return b
}

// MetricsEmitter sets how the object type's own metrics are merged and
// emitted (Core: IO::MetricsEmitter).
func (b *Builder[ID, S, CS, SV, OM, IM]) MetricsEmitter(emitter MetricsEmitter[OM, IM]) *Builder[ID, S, CS, SV, OM, IM] {
	b.metricsEmitter = emitter
	return b
}

// PerObjectStateMetrics enables per-object state progress metrics.
func (b *Builder[ID, S, CS, SV, OM, IM]) PerObjectStateMetrics(recorder *PerObjectStateRecorder) *Builder[ID, S, CS, SV, OM, IM] {
	b.perObjectStateMetrics = recorder
	return b
}

// FilterMetricsByExistingObjectIDs filters retained aggregate measurements
// to the object ids of the last successful database read, so an identity
// change cannot count both ids. It is opt-in because every enabled replica
// then reads the complete id list, including replicas that do not acquire
// the iteration lock.
func (b *Builder[ID, S, CS, SV, OM, IM]) FilterMetricsByExistingObjectIDs() *Builder[ID, S, CS, SV, OM, IM] {
	b.filterByExistingObject = true
	return b
}

// StateChangeEmitter sets the emitter that broadcasts state transitions to
// hooks.
func (b *Builder[ID, S, CS, SV, OM, IM]) StateChangeEmitter(emitter *StateChangeEmitter[ID, CS]) *Builder[ID, S, CS, SV, OM, IM] {
	b.stateChangeEmitter = emitter
	return b
}

// BuildForManualIterations builds a StateController whose iterations are
// run by calling its Run* methods.
func (b *Builder[ID, S, CS, SV, OM, IM]) BuildForManualIterations() (*StateController[ID, S, CS, SV, OM, IM], error) {
	return b.build()
}

// Running is a state controller that runs in the background.
type Running struct {
	wg sync.WaitGroup
}

// Wait blocks until the controller has stopped: after the context passed
// to BuildAndSpawn is done, the periodic enqueuer finishes its iteration
// and the processor finishes and finalizes the work it claimed.
func (r *Running) Wait() { r.wg.Wait() }

// BuildAndSpawn builds a StateController and runs its periodic enqueuer
// and its processor in the background until ctx is done.
func (b *Builder[ID, S, CS, SV, OM, IM]) BuildAndSpawn(ctx context.Context) (*Running, error) {
	controller, err := b.build()
	if err != nil {
		return nil, err
	}
	running := &Running{}
	running.wg.Add(2)
	go func() {
		defer running.wg.Done()
		controller.enqueuer.run(ctx)
	}()
	go func() {
		defer running.wg.Done()
		controller.processor.run(ctx)
	}()
	return running, nil
}

func (b *Builder[ID, S, CS, SV, OM, IM]) build() (*StateController[ID, S, CS, SV, OM, IM], error) {
	if b.pool == nil {
		return nil, &MissingArgumentError{Argument: "database"}
	}
	if b.processorID == "" {
		return nil, &MissingArgumentError{Argument: "processor_id"}
	}
	if b.iterationConfig.MaxConcurrency <= 0 {
		return nil, &MissingArgumentError{Argument: "max_concurrency"}
	}
	if b.services == nil {
		return nil, &MissingArgumentError{Argument: "services"}
	}
	if b.locks == nil {
		return nil, &MissingArgumentError{Argument: "work_lock_manager_handle"}
	}
	if b.io == nil {
		return nil, &MissingArgumentError{Argument: "io"}
	}
	controllerName := b.objectTypeForMetrics
	if controllerName == "" {
		controllerName = "undefined"
	}

	// The shared storage location for metrics between the state handler
	// and the metrics registry.
	holder := newMetricHolder[CS, OM, IM](b.meter, controllerName, b.iterationConfig.MetricHoldTime, b.metricsEmitter, b.io.MetricStateNames)

	var enqueuerEmitter *enqueuerMetricsEmitter
	var processorEmitter *processorMetricsEmitter
	if b.meter != nil {
		enqueuerEmitter = newEnqueuerMetricsEmitter(controllerName, b.meter)
		processorEmitter = newProcessorMetricsEmitter(controllerName, b.meter)
	}

	var objectIDs *objectIDSet[ID]
	if b.filterByExistingObject {
		objectIDs = &objectIDSet[ID]{}
	}

	now := time.Now()
	return &StateController[ID, S, CS, SV, OM, IM]{
		enqueuer: &periodicEnqueuer[ID, S, CS]{
			pool:                  b.pool,
			locks:                 b.locks,
			io:                    b.io,
			emitter:               enqueuerEmitter,
			config:                b.iterationConfig,
			perObjectState:        b.perObjectStateMetrics,
			knownObjectIDs:        map[string]struct{}{},
			pendingClears:         map[string]time.Time{},
			objectIDsFromDatabase: objectIDs,
		},
		processor: &stateProcessor[ID, S, CS, SV, OM, IM]{
			pool:                   b.pool,
			handlerServices:        *b.services,
			io:                     b.io,
			stateHandler:           b.stateHandler,
			metricEmitter:          processorEmitter,
			metricHolder:           holder,
			perObjectState:         b.perObjectStateMetrics,
			objectMetrics:          map[ID]collectedMetrics[CS, OM]{},
			objectIDsFromDatabase:  objectIDs,
			config:                 b.iterationConfig,
			results:                make(chan objectHandlingTaskResult[ID, CS, OM], b.iterationConfig.MaxConcurrency),
			completedObjects:       map[ID]struct{}{},
			requeueObjects:         map[ID]struct{}{},
			lastLogTime:            now,
			lastMetricEmissionTime: now,
			processorID:            b.processorID,
			stateChangeEmitter:     b.stateChangeEmitter,
		},
	}, nil
}
