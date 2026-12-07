package machinecontroller

import (
	"context"
	"database/sql"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// Controller is the machine state controller as the generic framework
// instantiates it.
type Controller = statecontroller.StateController[machinemodel.HostMachineID, Snapshot, State, Services, ObjectMetrics, IterationMetrics]

// Builder is the framework builder for the machine state controller.
type Builder = statecontroller.Builder[machinemodel.HostMachineID, Snapshot, State, Services, ObjectMetrics, IterationMetrics]

// ObjectTypeForMetrics is the object type Core registers the machine
// controller's metrics under.
const ObjectTypeForMetrics = "carbide_machines"

// metricsEmitter is the emitter for the machine metrics (metrics.rs), which
// are not ported: it merges and emits nothing. The framework's own state
// metrics are unaffected.
type metricsEmitter = statecontroller.NoopMetricsEmitter[ObjectMetrics, IterationMetrics]

// Options is what a machine state controller needs injected.
type Options struct {
	// Pool is Core's database pool.
	Pool *sql.DB
	// Locks is the work lock manager handle (one enqueuer at a time).
	Locks *worklock.Handle
	// ProcessorID identifies this controller instance in the queue table.
	ProcessorID string
	// Services are the handler's services. Services.DB and Services.Site
	// default to Pool and a copy of Site.
	Services Services
	// Site is the site configuration.
	Site SiteConfig
	// Meter receives the framework's controller metrics. Optional.
	Meter *statecontroller.Meter
}

// NewBuilder returns a framework builder with the machine IO, the machine
// state handler and the iteration config of the site config set. Call
// BuildForManualIterations for a controller that is stepped by the caller,
// or BuildAndSpawn for one that runs until its context ends.
func NewBuilder(opts Options) *Builder {
	site := opts.Site
	services := opts.Services
	if services.DB == nil {
		services.DB = opts.Pool
	}
	if services.Site == nil {
		services.Site = &site
	}
	b := statecontroller.NewBuilder[machinemodel.HostMachineID, Snapshot, State, Services, ObjectMetrics, IterationMetrics]().
		Database(opts.Pool, opts.Locks).
		ProcessorID(opts.ProcessorID).
		Services(services).
		IO(&IO{HostHealth: site.HostHealth, SLAConfig: site.SLA}).
		StateHandler(NewHandler(services.Site)).
		MetricsEmitter(metricsEmitter{}).
		IterationConfig(site.MachineStateController.Controller)
	if opts.Meter != nil {
		b = b.Meter(ObjectTypeForMetrics, opts.Meter)
	}
	return b
}

// Start builds the controller and runs it until ctx ends.
func Start(ctx context.Context, opts Options) (*statecontroller.Running, error) {
	return NewBuilder(opts).BuildAndSpawn(ctx)
}
