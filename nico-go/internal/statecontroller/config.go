// Package statecontroller is NICo Core's generic state-controller framework
// (crates/state-controller): a periodic enqueuer that queues every object of
// one type, and a processor that claims queued objects, runs the object's
// state handler and persists the result.
//
// The framework is parameterised by the same things as Core's
// StateControllerIO trait and its associated types:
//
//	ID  the object id (Core: IO::ObjectId)
//	S   the full object state snapshot (Core: IO::State)
//	CS  the controller-owned state the handler acts on (Core: IO::ControllerState)
//	SV  the services handed to the handler (Core: ContextObjects::Services)
//	OM  per-object metrics the handler fills in (Core: MetricsEmitter::ObjectMetrics)
//	IM  the aggregate of OM over all objects (Core: MetricsEmitter::IterationMetrics)
//
// It runs the SQL Core runs, with the table names substituted the same way.
package statecontroller

import "time"

// IterationConfig is Core's IterationConfig / StateControllerConfig.
type IterationConfig struct {
	// IterationTime is the desired duration of one periodic enqueuer
	// iteration.
	IterationTime time.Duration
	// MaxObjectHandlingTime is the shared time budget for claiming queued
	// objects and for evaluating and advancing each object's state. The
	// deadline starts before the claim and does not reset at dispatch.
	// Abandoned reservations become eligible again after three times this
	// duration.
	MaxObjectHandlingTime time.Duration
	// MaxConcurrency is how many objects are handled in parallel.
	MaxConcurrency int
	// ProcessorDispatchInterval is how long the processor waits between
	// dispatching new tasks.
	ProcessorDispatchInterval time.Duration
	// ProcessorLogInterval is how often the processor logs its statistics.
	ProcessorLogInterval time.Duration
	// MetricEmissionInterval is how often the aggregate per-state metrics
	// are recalculated.
	MetricEmissionInterval time.Duration
	// MetricHoldTime is how long an object's metrics are kept after its
	// handler last ran.
	MetricHoldTime time.Duration
}

// DefaultIterationConfig returns Core's defaults.
func DefaultIterationConfig() IterationConfig {
	return IterationConfig{
		IterationTime:             30 * time.Second,
		MaxObjectHandlingTime:     3 * time.Minute,
		MaxConcurrency:            10,
		ProcessorDispatchInterval: 2 * time.Second,
		ProcessorLogInterval:      60 * time.Second,
		MetricEmissionInterval:    60 * time.Second,
		MetricHoldTime:            5 * time.Minute,
	}
}

// StateSLA is Core's model::StateSla.
type StateSLA struct {
	// SLA is the SLA of the current state, or nil if the state has none.
	// Zero means the object should never be in the state.
	SLA *time.Duration
	// TimeInStateAboveSLA is whether the object has been in the state for
	// longer than the SLA allows.
	TimeInStateAboveSLA bool
}

// NoSLA says no SLA applies to the state.
func NoSLA() StateSLA { return StateSLA{} }

// WithSLA evaluates timeInState against sla.
func WithSLA(sla, timeInState time.Duration) StateSLA {
	return StateSLA{SLA: &sla, TimeInStateAboveSLA: timeInState > sla}
}
