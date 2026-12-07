package switchcontroller

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// Config is SwitchStateControllerConfig (crates/api-core/src/cfg/file.rs:4359),
// the `[switch_state_controller]` section of Core's site config.
type Config struct {
	// Controller is `[switch_state_controller.controller]`.
	Controller statecontroller.IterationConfig
	// SwitchMtlsServices is `switch_mtls_services`; empty means all
	// supported services.
	SwitchMtlsServices []componentmanager.SwitchMtlsService
}

// DefaultConfig is `impl Default for SwitchStateControllerConfig`.
func DefaultConfig() Config {
	return Config{Controller: statecontroller.DefaultIterationConfig()}
}

// DefaultRotationGateTTL is carbide_credential_rotation's
// DEFAULT_AGGREGATE_TTL.
const DefaultRotationGateTTL = 30 * time.Second

// Services is SwitchStateHandlerServices (context.rs:37). Not ported, and
// therefore absent: `instrumentation` (event metrics), the per-object
// metrics registry and `bmc_connector` (only the unported states use it).
type Services struct {
	// DB is `db_pool`.
	DB *sql.DB
	// ComponentManager is `component_manager`; nil is Core's `None`.
	ComponentManager componentmanager.Manager
	// Credentials is `credential_manager`.
	Credentials secrets.CredentialManager
	// SwitchMtlsServices is `switch_mtls_services`: RMS `SwitchService`
	// values (SwitchStateControllerConfig::switch_mtls_services_as_i32).
	SwitchMtlsServices []int32
	// BmcRotationEnabled is `bmc_rotation_enabled`.
	BmcRotationEnabled bool
	// RotationGateTTL is the TTL of `bmc_rotation_gate`'s cached aggregate.
	RotationGateTTL time.Duration
}

// ObjectMetrics and IterationMetrics stand for SwitchMetrics (metrics.rs),
// which is not ported.
type (
	ObjectMetrics    struct{}
	IterationMetrics struct{}
)

// HandlerContext is the context a switch state handler receives.
type HandlerContext = statecontroller.StateHandlerContext[Services, ObjectMetrics]

// Outcome is the outcome of a switch state handler.
type Outcome = statecontroller.StateHandlerOutcome[State]

// Controller is the switch state controller as the generic framework
// instantiates it.
type Controller = statecontroller.StateController[ID, Switch, State, Services, ObjectMetrics, IterationMetrics]

// Builder is the framework builder for the switch state controller.
type Builder = statecontroller.Builder[ID, Switch, State, Services, ObjectMetrics, IterationMetrics]

// ObjectTypeForMetrics is the object type Core registers the switch
// controller's metrics under (setup.rs:2660).
const ObjectTypeForMetrics = "carbide_switches"

// Table and span names of SwitchStateControllerIO (io.rs:51-54).
const (
	IterationIDTableName   = "switch_controller_iteration_ids"
	QueuedObjectsTableName = "switch_controller_queued_objects"
	LogSpanControllerName  = "switch_controller"
)

// IO is SwitchStateControllerIO (io.rs:41).
type IO struct {
	statecontroller.IODefaults[State]
}

var _ statecontroller.IO[ID, Switch, State] = (*IO)(nil)

func (*IO) IterationIDTableName() string   { return IterationIDTableName }
func (*IO) QueuedObjectsTableName() string { return QueuedObjectsTableName }
func (*IO) LogSpanControllerName() string  { return LogSpanControllerName }

// ParseObjectID is SwitchId::from_str. The id's format is not validated
// here: ids come from the queue table, which the enqueuer fills from
// `switches.id`.
func (*IO) ParseObjectID(s string) (ID, error) {
	if s == "" {
		return "", fmt.Errorf("empty switch id")
	}
	return ID(s), nil
}

// ListObjects is list_objects (io.rs:56).
func (*IO) ListObjects(ctx context.Context, pool *sql.DB) ([]ID, error) {
	return findIDs(ctx, pool)
}

// LoadObjectState is load_object_state (io.rs:71).
func (*IO) LoadObjectState(ctx context.Context, pool *sql.DB, id ID) (*Switch, error) {
	switches, err := findByID(ctx, pool, id)
	if err != nil {
		return nil, err
	}
	switch len(switches) {
	case 0:
		return nil, nil
	case 1:
		return switches[0], nil
	}
	return nil, &QueryError{Query: "Switch::find()", Err: fmt.Errorf("searching for switch %s returned multiple results", id)}
}

// LoadControllerState is load_controller_state (io.rs:101).
func (*IO) LoadControllerState(_ context.Context, _ ID, state *Switch) (configversion.Versioned[State], error) {
	return state.ControllerState, nil
}

// PersistControllerState is persist_controller_state (io.rs:109).
func (*IO) PersistControllerState(ctx context.Context, tx *sql.Tx, id ID, oldVersion, newVersion configversion.ConfigVersion, newState State) (bool, error) {
	return tryUpdateControllerState(ctx, tx, id, oldVersion, newVersion, newState)
}

// PersistStateHistory is persist_state_history (io.rs:121).
func (*IO) PersistStateHistory(ctx context.Context, tx *sql.Tx, id ID, newVersion configversion.ConfigVersion, newState State) error {
	_, err := statecontroller.PersistStateHistoryRecord(ctx, tx, statecontroller.SwitchStateHistory, id.String(), newState, newVersion)
	return err
}

// PersistOutcome is persist_outcome (io.rs:139).
func (*IO) PersistOutcome(ctx context.Context, tx *sql.Tx, id ID, outcome statecontroller.PersistentStateHandlerOutcome) error {
	return updateControllerStateOutcome(ctx, tx, id, outcome)
}

// MetricStateNames is metric_state_names (io.rs:148).
func (*IO) MetricStateNames(state State) (string, string) { return MetricStateNames(state) }

// ManualInterventionReason is manual_intervention_reason (io.rs:215).
func (*IO) ManualInterventionReason(state State) (string, bool) {
	if state.Kind == StateError {
		return "error", true
	}
	return "", false
}

// StateSLA is state_sla (io.rs:220).
func (*IO) StateSLA(state configversion.Versioned[State], _ *Switch) statecontroller.StateSLA {
	return StateSLA(state.Value, state.Version, time.Now())
}

// Options is what a switch state controller needs injected.
type Options struct {
	// Pool is Core's database pool.
	Pool *sql.DB
	// Locks is the work lock manager handle.
	Locks *worklock.Handle
	// ProcessorID identifies this controller instance in the queue table.
	ProcessorID string
	// Services are the handler's services. Services.DB defaults to Pool,
	// Services.SwitchMtlsServices to the config's effective services.
	Services Services
	// Config is `[switch_state_controller]`.
	Config Config
	// Meter receives the framework's controller metrics. Optional.
	Meter *statecontroller.Meter
}

// NewBuilder returns a framework builder with the switch IO, the switch
// state handler and the iteration config set (setup.rs:2654-2688).
func NewBuilder(opts Options) *Builder {
	services := opts.Services
	if services.DB == nil {
		services.DB = opts.Pool
	}
	if services.SwitchMtlsServices == nil {
		services.SwitchMtlsServices = componentmanager.EffectiveSwitchMtlsServices(opts.Config.SwitchMtlsServices)
	}
	if services.RotationGateTTL == 0 {
		services.RotationGateTTL = DefaultRotationGateTTL
	}
	b := statecontroller.NewBuilder[ID, Switch, State, Services, ObjectMetrics, IterationMetrics]().
		Database(opts.Pool, opts.Locks).
		ProcessorID(opts.ProcessorID).
		Services(services).
		IO(&IO{}).
		StateHandler(&Handler{}).
		MetricsEmitter(statecontroller.NoopMetricsEmitter[ObjectMetrics, IterationMetrics]{}).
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
