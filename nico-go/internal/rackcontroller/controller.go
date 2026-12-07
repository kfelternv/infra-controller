package rackcontroller

import (
	"context"
	"database/sql"

	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// Controller is the rack state controller as the generic framework
// instantiates it.
type Controller = statecontroller.StateController[ID, Rack, State, Services, ObjectMetrics, IterationMetrics]

// Builder is the framework builder for the rack state controller.
type Builder = statecontroller.Builder[ID, Rack, State, Services, ObjectMetrics, IterationMetrics]

// ObjectTypeForMetrics is the object type Core registers the rack
// controller's metrics under (crates/api-core/src/setup.rs:2602).
const ObjectTypeForMetrics = "carbide_racks"

// metricsEmitter is the emitter for the rack metrics (metrics.rs), which are
// not ported: it merges and emits nothing. The framework's own state metrics
// are unaffected.
type metricsEmitter = statecontroller.NoopMetricsEmitter[ObjectMetrics, IterationMetrics]

// Options is what a rack state controller needs injected.
type Options struct {
	// Pool is Core's database pool.
	Pool *sql.DB
	// Locks is the work lock manager handle (one enqueuer at a time).
	Locks *worklock.Handle
	// ProcessorID identifies this controller instance in the queue table.
	ProcessorID string
	// Services are the handler's services. Services.DB and Services.Site
	// default to Pool and a copy of Site. Leave the backends nil for a site
	// without RMS and without a component manager.
	Services Services
	// Config is `[rack_state_controller]`.
	Config Config
	// Site is the rest of the site config the handler reads: `[rms]`,
	// `[rack_validation_config]` and `[rack_profiles]`.
	Site SiteConfig
	// Meter receives the framework's controller metrics. Optional.
	Meter *statecontroller.Meter
}

// NewBuilder returns a framework builder set up as Core does in
// crates/api-core/src/setup.rs:2600-2635: the rack IO, the rack state
// handler, the handler services and the iteration config of
// `[rack_state_controller.controller]`. Call BuildForManualIterations for a
// controller that is stepped by the caller, or BuildAndSpawn for one that
// runs until its context ends.
//
// Not carried over from Core's builder: per_object_state_metrics
// (per_object_state_recorder("rack")).
func NewBuilder(opts Options) *Builder {
	site := opts.Site
	services := opts.Services
	if services.DB == nil {
		services.DB = opts.Pool
	}
	if services.Site == nil {
		services.Site = &site
	}
	b := statecontroller.NewBuilder[ID, Rack, State, Services, ObjectMetrics, IterationMetrics]().
		Database(opts.Pool, opts.Locks).
		ProcessorID(opts.ProcessorID).
		Services(services).
		IO(&IO{}).
		StateHandler(&Handler{}).
		MetricsEmitter(metricsEmitter{}).
		IterationConfig(opts.Config.Controller)
	if opts.Meter != nil {
		b = b.Meter(ObjectTypeForMetrics, opts.Meter)
	}
	return b
}

// Start builds the controller and runs it until ctx ends.
func Start(ctx context.Context, opts Options) (*statecontroller.Running, error) {
	return NewBuilder(opts).BuildAndSpawn(ctx)
}
