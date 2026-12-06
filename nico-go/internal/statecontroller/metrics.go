package statecontroller

import (
	"fmt"
	"sync"
	"time"
)

// FullState is the pair of names a controller state has in metrics.
type FullState struct {
	State    string
	Substate string
}

// CommonObjectHandlerMetrics is the result of the state handler processing
// one object. These metrics exist for every kind of state controller.
type CommonObjectHandlerMetrics[CS any] struct {
	// InitialState is the state the object was in when the iteration
	// started. It is nil if the state could not be loaded.
	InitialState *CS
	// NextState is set when a state transition was committed.
	NextState *CS
	// IterationInvalidated: a prerequisite or final state write rejected
	// this iteration. No transition committed, and the object should be
	// reprocessed promptly with fresh state.
	IterationInvalidated bool
	// RequeueImmediately: the handler committed a Wait that requests
	// another iteration without a state transition.
	RequeueImmediately bool
	// TimeInState is how long the object was in InitialState at the start
	// of the iteration.
	TimeInState time.Duration
	// TimeInStateAboveSLA is whether that is longer than the SLA allows.
	TimeInStateAboveSLA bool
	// SLA is the SLA resolved for the state the iteration ends in, if any.
	SLA *time.Duration
	// StateEnteredAt is when the object entered the state it ends the
	// iteration in.
	StateEnteredAt *time.Time
	// HandlerLatency is how long the iteration took.
	HandlerLatency time.Duration
	// Error is set if state handling failed.
	Error *StateHandlerError
}

// ObjectHandlerMetrics is the result of the state handler processing one
// object.
type ObjectHandlerMetrics[CS, OM any] struct {
	Common   CommonObjectHandlerMetrics[CS]
	Specific OM
}

// StateMetrics are the aggregate metrics of one state.
type StateMetrics struct {
	// NumObjects is how many objects are in the state.
	NumObjects int
	// NumObjectsAboveSLA is how many of them have been in it for longer
	// than the SLA allows.
	NumObjectsAboveSLA int
	// HandlingErrorsPerType counts the handler errors in this state by
	// metric label.
	HandlingErrorsPerType map[string]int
}

// CommonIterationMetrics aggregates the common object metrics per state.
type CommonIterationMetrics struct {
	StateMetrics map[FullState]*StateMetrics
}

func (m *CommonIterationMetrics) entry(state FullState) *StateMetrics {
	if m.StateMetrics == nil {
		m.StateMetrics = map[FullState]*StateMetrics{}
	}
	s := m.StateMetrics[state]
	if s == nil {
		s = &StateMetrics{HandlingErrorsPerType: map[string]int{}}
		m.StateMetrics[state] = s
	}
	return s
}

// mergeObjectHandlingMetrics adds one object's result. names is the IO's
// MetricStateNames.
func mergeCommonObjectHandlingMetrics[CS any](m *CommonIterationMetrics, object *CommonObjectHandlerMetrics[CS], names func(CS) (string, string)) {
	// The `unknown` state occurs if loading the current object state fails.
	stateName, substateName := "unknown", ""
	if object.InitialState != nil {
		stateName, substateName = names(*object.InitialState)
	}
	stateMetrics := m.entry(FullState{State: stateName, Substate: substateName})

	// Errors are always related to the initial state.
	if object.Error != nil {
		stateMetrics.HandlingErrorsPerType[object.Error.MetricLabel()]++
	}

	// An object that is still in the current state is counted there; one
	// that moved on is counted in its next state.
	if object.NextState == nil {
		stateMetrics.NumObjects++
		if object.TimeInStateAboveSLA {
			stateMetrics.NumObjectsAboveSLA++
		}
		return
	}
	nextStateName, nextSubstateName := names(*object.NextState)
	// The object is never above SLA in a state it just entered.
	m.entry(FullState{State: nextStateName, Substate: nextSubstateName}).NumObjects++
}

// SharedMetricsHolder stores the latest aggregate metrics for the gauges
// that are computed when metrics are rendered. Readers get an attribute
// fresh="true" while the metrics are newer than the fresh period and
// fresh="false" afterwards.
type SharedMetricsHolder[T any] struct {
	mu          sync.Mutex
	metrics     *T
	recordedAt  time.Time
	freshPeriod time.Duration
}

// NewSharedMetricsHolder returns an empty holder.
func NewSharedMetricsHolder[T any](freshPeriod time.Duration) *SharedMetricsHolder[T] {
	return &SharedMetricsHolder[T]{freshPeriod: freshPeriod}
}

// Update sets the current metrics and notes the time.
func (h *SharedMetricsHolder[T]) Update(metrics T) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.metrics = &metrics
	h.recordedAt = time.Now()
}

// IfAvailable calls f with the current metrics and the fresh attribute, if
// metrics were ever stored. f must not retain or modify the metrics.
func (h *SharedMetricsHolder[T]) IfAvailable(f func(metrics *T, attrs []KeyValue)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.metrics == nil {
		return
	}
	fresh := "false"
	if time.Since(h.recordedAt) < h.freshPeriod {
		fresh = "true"
	}
	f(h.metrics, []KeyValue{KV("fresh", fresh)})
}

// MetricsEmitter defines how metrics that are specific to one kind of
// object are handled (Core: the MetricsEmitter trait).
//
// The metrics are captured in two steps: when the state handler acts on an
// object it fills in an OM; the OMs of all objects are then merged into one
// IM, which is cached in a SharedMetricsHolder for gauges to read.
type MetricsEmitter[OM, IM any] interface {
	// Register creates the instruments this emitter needs. It is called
	// once, and only when the controller has a Meter (Core: new).
	Register(objectType string, meter *Meter, metrics *SharedMetricsHolder[IM])
	// MergeObjectHandlingMetrics merges one object's metrics into the
	// aggregate.
	MergeObjectHandlingMetrics(iteration *IM, object *OM)
	// EmitObjectCountersAndHistograms is called after every handler
	// invocation, when the controller has a Meter.
	EmitObjectCountersAndHistograms(object *OM)
}

// NoopMetricsEmitter is the MetricsEmitter for controllers without custom
// metrics.
type NoopMetricsEmitter[OM, IM any] struct{}

func (NoopMetricsEmitter[OM, IM]) Register(string, *Meter, *SharedMetricsHolder[IM]) {}
func (NoopMetricsEmitter[OM, IM]) MergeObjectHandlingMetrics(*IM, *OM)               {}
func (NoopMetricsEmitter[OM, IM]) EmitObjectCountersAndHistograms(*OM)               {}

// commonMetricsEmitter records the state handling metrics every state
// controller has (Core: CommonMetricsEmitter).
type commonMetricsEmitter[CS any] struct {
	names                          func(CS) (string, string)
	stateEnteredCounter            *Counter
	stateExitedCounter             *Counter
	timeInStateHistogram           *Histogram
	handlerLatencyInStateHistogram *Histogram
}

func newCommonMetricsEmitter[CS any](objectType string, meter *Meter, holder *SharedMetricsHolder[CommonIterationMetrics], names func(CS) (string, string)) *commonMetricsEmitter[CS] {
	// The legacy *_total gauge (for example carbide_machines_total) is kept
	// for existing queries; *_count describes the current object count.
	for _, name := range []string{objectType + "_total", objectType + "_count"} {
		meter.ObservableGauge(name, fmt.Sprintf("Number of %s in the system", objectType), func(observe Observer) {
			holder.IfAvailable(func(metrics *CommonIterationMetrics, attrs []KeyValue) {
				numObjects := 0
				for _, m := range metrics.StateMetrics {
					numObjects += m.NumObjects
				}
				observe(uint64(numObjects), attrs...)
			})
		})
	}
	stateAttrs := func(attrs []KeyValue, state FullState, extra ...KeyValue) []KeyValue {
		out := append([]KeyValue(nil), attrs...)
		out = append(out, KV("state", state.State), KV("substate", state.Substate))
		return append(out, extra...)
	}
	meter.ObservableGauge(objectType+"_per_state",
		fmt.Sprintf("Number of %s in the system with a given state", objectType),
		func(observe Observer) {
			holder.IfAvailable(func(metrics *CommonIterationMetrics, attrs []KeyValue) {
				for state, m := range metrics.StateMetrics {
					observe(uint64(m.NumObjects), stateAttrs(attrs, state)...)
				}
			})
		})
	meter.ObservableGauge(objectType+"_per_state_above_sla",
		fmt.Sprintf("Number of %s currently in a state longer than the SLA allows", objectType),
		func(observe Observer) {
			holder.IfAvailable(func(metrics *CommonIterationMetrics, attrs []KeyValue) {
				for state, m := range metrics.StateMetrics {
					observe(uint64(m.NumObjectsAboveSLA), stateAttrs(attrs, state)...)
				}
			})
		})
	meter.ObservableGauge(objectType+"_with_state_handling_errors_per_state",
		fmt.Sprintf("Number of %s whose most recent state handler run returned an error, by state, substate, and error; the error=any series is the total across all errors for that state and substate, so exclude it when summing over error", objectType),
		func(observe Observer) {
			holder.IfAvailable(func(metrics *CommonIterationMetrics, attrs []KeyValue) {
				for state, m := range metrics.StateMetrics {
					total := 0
					for errLabel, count := range m.HandlingErrorsPerType {
						total += count
						observe(uint64(count), stateAttrs(attrs, state, KV("error", errLabel))...)
					}
					observe(uint64(total), stateAttrs(attrs, state, KV("error", "any"))...)
				}
			})
		})
	return &commonMetricsEmitter[CS]{
		names: names,
		stateEnteredCounter: meter.Counter(objectType+"_state_entered",
			fmt.Sprintf("Number of times objects of type %s have entered a certain state", objectType)),
		stateExitedCounter: meter.Counter(objectType+"_state_exited",
			fmt.Sprintf("Number of times objects of type %s have exited a certain state", objectType)),
		timeInStateHistogram: meter.Histogram(objectType+"_time_in_state",
			fmt.Sprintf("The amount of time objects of type %s have spent in a certain state", objectType), "s"),
		handlerLatencyInStateHistogram: meter.Histogram(objectType+"_handler_latency_in_state",
			fmt.Sprintf("The amount of time it took to invoke the state handler for objects of type %s in a certain state", objectType), "ms"),
	}
}

func (e *commonMetricsEmitter[CS]) emitObjectCountersAndHistograms(object *CommonObjectHandlerMetrics[CS]) {
	initialState, initialSubstate := "unknown", ""
	if object.InitialState != nil {
		initialState, initialSubstate = e.names(*object.InitialState)
	}
	// A follow-up state means the object exited one state and entered
	// another.
	if object.NextState != nil {
		nextState, nextSubstate := e.names(*object.NextState)
		e.stateExitedCounter.Add(1, KV("state", initialState), KV("substate", initialSubstate))
		e.stateEnteredCounter.Add(1, KV("state", nextState), KV("substate", nextSubstate))
		e.timeInStateHistogram.Record(object.TimeInState.Seconds(),
			KV("state", initialState), KV("substate", initialSubstate),
			KV("next_state", nextState), KV("next_substate", nextSubstate))
	}
	e.handlerLatencyInStateHistogram.Record(1000*object.HandlerLatency.Seconds(),
		KV("state", initialState), KV("substate", initialSubstate))
}
