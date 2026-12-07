// Package powershelfcontroller ports NICo Core's power shelf state
// controller (crates/power-shelf-controller): the state handler that drives
// a power shelf from creation (Initializing) to Ready, and from Ready into
// deletion, maintenance, rack reprovisioning, BMC rotation and
// decommissioning.
//
// The component manager backends (PSM, RMS) are not ported: Services takes
// an interface that is nil on a site without a component manager, and the
// handler follows Core's own `None` branches. A state or branch that is not
// ported returns a state handler error that names it (see notPorted), so
// the shelf visibly stops there. Nothing is skipped silently.
package powershelfcontroller

import (
	"context"
	"database/sql"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// Config is PowerShelfStateControllerConfig (crates/api-core/src/cfg/file.rs:4309),
// the `[power_shelf_state_controller]` section of Core's site config.
type Config struct {
	// Controller is `[power_shelf_state_controller.controller]`
	// (StateControllerConfig).
	Controller statecontroller.IterationConfig
	// RackFirmwareReprovisioningEnabled is
	// `rack_firmware_reprovisioning_enabled`: when true, the Ready handler
	// accepts rack-level power_shelf_reprovisioning_requested and enters
	// ReProvisioning::WaitingForRackFirmwareUpgrade. Default false.
	RackFirmwareReprovisioningEnabled bool
}

// DefaultConfig is `impl Default for PowerShelfStateControllerConfig`
// (derived): the default StateControllerConfig and
// rack_firmware_reprovisioning_enabled = false.
func DefaultConfig() Config {
	return Config{Controller: statecontroller.DefaultIterationConfig()}
}

// Controller is the power shelf state controller as the generic framework
// instantiates it.
type Controller = statecontroller.StateController[explorermodel.PowerShelfID, PowerShelf, ControllerState, Services, ObjectMetrics, IterationMetrics]

// Builder is the framework builder for the power shelf state controller.
type Builder = statecontroller.Builder[explorermodel.PowerShelfID, PowerShelf, ControllerState, Services, ObjectMetrics, IterationMetrics]

// ObjectTypeForMetrics is the object type Core registers the power shelf
// controller's metrics under (setup.rs:2570: `.meter("carbide_power_shelves", ...)`).
const ObjectTypeForMetrics = "carbide_power_shelves"

// metricsEmitter stands in for PowerShelfMetricsEmitter (metrics.rs), which
// is not ported: it merges and emits nothing. The framework's own state
// metrics are unaffected.
type metricsEmitter = statecontroller.NoopMetricsEmitter[ObjectMetrics, IterationMetrics]

// Options is what a power shelf state controller needs injected.
type Options struct {
	// Pool is Core's database pool.
	Pool *sql.DB
	// Locks is the work lock manager handle (one enqueuer at a time).
	Locks *worklock.Handle
	// ProcessorID identifies this controller instance in the queue table.
	ProcessorID string
	// Services are the handler's services. Services.DB defaults to Pool,
	// Services.BmcRotationGate to a new BMC gate, and
	// Services.RackFirmwareReprovisioningEnabled is set from Config.
	Services Services
	// Config is `[power_shelf_state_controller]`.
	Config Config
	// Meter receives the framework's controller metrics. Optional.
	Meter *statecontroller.Meter
}

// NewBuilder returns a framework builder with the power shelf IO, the power
// shelf state handler and the iteration config set, as setup.rs:2564 builds
// it. Call BuildForManualIterations for a controller that is stepped by the
// caller, or BuildAndSpawn for one that runs until its context ends.
//
// Not carried over from setup.rs: `.per_object_state_metrics(
// per_object_state_recorder("power_shelf"))`.
func NewBuilder(opts Options) *Builder {
	services := opts.Services
	if services.DB == nil {
		services.DB = opts.Pool
	}
	if services.BmcRotationGate == nil {
		services.BmcRotationGate = NewBmcRotationGate()
	}
	services.RackFirmwareReprovisioningEnabled = opts.Config.RackFirmwareReprovisioningEnabled
	b := statecontroller.NewBuilder[explorermodel.PowerShelfID, PowerShelf, ControllerState, Services, ObjectMetrics, IterationMetrics]().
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
