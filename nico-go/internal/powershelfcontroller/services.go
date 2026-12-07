package powershelfcontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Aliases for the generic state controller types as the power shelf
// controller instantiates them.
type (
	// Outcome is a state handler outcome for a power shelf.
	Outcome = statecontroller.StateHandlerOutcome[ControllerState]
	// HandlerContext is the context one handler invocation gets.
	HandlerContext = statecontroller.StateHandlerContext[Services, ObjectMetrics]
)

// ObjectMetrics is PowerShelfMetrics (metrics.rs:24). The power shelf health
// metrics are not ported; the type exists because the framework carries one
// per object.
type ObjectMetrics struct{}

// IterationMetrics is PowerShelfStateControllerIterationMetrics
// (metrics.rs:29). Not ported.
type IterationMetrics struct{}

// ---------------------------------------------------------------------------
// The component manager, as far as the power shelf controller calls it
// (crates/component-manager: power_shelf_manager.rs, component_common.rs).
// The PSM, RMS and mock backends are not ported; a site that has one
// supplies an implementation of these interfaces.

// PowerAction is model::component_manager::PowerAction as the power shelf
// controller uses it.
type PowerAction string

const (
	PowerActionOn               PowerAction = "On"
	PowerActionGracefulShutdown PowerAction = "GracefulShutdown"
	PowerActionForceOff         PowerAction = "ForceOff"
)

// PowerShelfVendor is power_shelf_manager::PowerShelfVendor.
type PowerShelfVendor string

const (
	PowerShelfVendorUnknown PowerShelfVendor = "Unknown"
	PowerShelfVendorLiteon  PowerShelfVendor = "Liteon"
	// PowerShelfVendorDefault is PowerShelfVendor::DEFAULT.
	PowerShelfVendorDefault = PowerShelfVendorLiteon
)

// PowerShelfEndpoint is power_shelf_manager::PowerShelfEndpoint: the
// physical network identifiers of a power shelf.
type PowerShelfEndpoint struct {
	PmcIP          netip.Addr
	PmcMac         nettype.MAC
	PmcVendor      PowerShelfVendor
	PmcCredentials secrets.Credentials
}

// PowerShelfComponentResult is power_shelf_manager::PowerShelfComponentResult.
type PowerShelfComponentResult struct {
	PmcMac  nettype.MAC
	Success bool
	// Error is nil for Rust's None.
	Error *string
}

// PowerState is model::machine::PowerState.
type PowerState string

const (
	PowerStateOff         PowerState = "Off"
	PowerStateOn          PowerState = "On"
	PowerStatePoweringOff PowerState = "PoweringOff"
	PowerStatePoweringOn  PowerState = "PoweringOn"
	PowerStatePaused      PowerState = "Paused"
	PowerStateReset       PowerState = "Reset"
	PowerStateUnknown     PowerState = "Unknown"
)

// ComponentPowerStateResult is component_common::ComponentPowerStateResult.
// Its power_state is `Result<Option<PowerState>, String>`: Err set is Err,
// otherwise PowerState nil is Ok(None).
type ComponentPowerStateResult struct {
	MacAddress nettype.MAC
	PowerState *PowerState
	Err        *string
}

// PowerShelfManager is the part of the power_shelf_manager::PowerShelfManager
// trait the controller calls.
type PowerShelfManager interface {
	// Name names the backend in logs.
	Name() string
	PowerControl(ctx context.Context, endpoints []PowerShelfEndpoint, action PowerAction) ([]PowerShelfComponentResult, error)
	GetPowerState(ctx context.Context, endpoints []PowerShelfEndpoint) ([]ComponentPowerStateResult, error)
}

// ComponentManager is component_manager::ComponentManager as the power
// shelf controller uses it: its `power_shelf` backend.
type ComponentManager interface {
	PowerShelf() PowerShelfManager
}

// ---------------------------------------------------------------------------
// Services

// Services is PowerShelfStateHandlerServices (context.rs:37): what a handler
// invocation may use besides the snapshot.
//
// Not carried over: instrumentation and the per-object metrics registry
// (metrics are not ported).
type Services struct {
	// DB is Core's db_pool.
	DB *sql.DB
	// ComponentManager is Core's `component_manager`. nil is Core's None:
	// the site has no [component_manager] config (or it failed to build).
	ComponentManager ComponentManager
	// Credentials is Core's credential_manager.
	Credentials secrets.CredentialManager
	// RackFirmwareReprovisioningEnabled: when true, Ready accepts rack-level
	// power_shelf_reprovisioning_requested and enters
	// ReProvisioning::WaitingForRackFirmwareUpgrade. NewBuilder sets it from
	// Config.
	RackFirmwareReprovisioningEnabled bool
	// BMC builds Redfish clients (Core: bmc_connector with the default
	// `bmc_backend = "libredfish"`). Only decommissioning's factory reset
	// uses it.
	BMC *bmcexplorer.ActionsPool
	// BmcRotationGate is the short-TTL cache of the site-wide BMC rotation
	// aggregate, shared by the controller's per-object passes. NewBuilder
	// creates it when nil.
	BmcRotationGate *RotationGate
	// BmcRotationEnabled is the site's `bmc_rotation_enabled`: the
	// kill-switch for passive BMC credential rotation.
	BmcRotationEnabled bool
}

// notPorted is the error a state or branch returns when this port does not
// implement it. The power shelf stops there with the error in its
// controller_state_outcome.
func notPorted(what string) *statecontroller.StateHandlerError {
	return statecontroller.GenericError(fmt.Errorf("not ported to nico-go: %s", what))
}

// dbErr is the conversion Rust's `?` applies to a DatabaseError in a state
// handler: StateHandlerError::DBError.
func dbErr(err error) error {
	if err == nil {
		return nil
	}
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.DBError(err)
}

// begin is `db_pool.txn_begin().await.map_err(StateHandlerError::from_transaction)`.
func (s *Services) begin(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, statecontroller.TransactionError(err)
	}
	return tx, nil
}

// redfishClientCreationError is the error Core reports when a Redfish
// client cannot be built (`BmcConnectError::Libredfish(error) =>
// error.into()`, redfish crate: `From<RedfishClientCreationError> for
// StateHandlerError`). Copied from machinecontroller, where it is not
// exported.
func redfishClientCreationError(err error) *statecontroller.StateHandlerError {
	return statecontroller.ExternalService(statecontroller.NewExternalServiceErrorWithSource(
		"redfish", "create_client", err.Error(), "redfish_client_creation_error", err))
}

// ConnectBMC is PowerShelfStateHandlerServices::connect_bmc (context.rs:64)
// with Core's default `bmc_backend = "libredfish"`: it requires the shelf's
// BMC IP and MAC and the BMC's explored endpoint, and returns a Redfish
// client authenticated with the BMC's stored root credentials.
func (s *Services) ConnectBMC(ctx context.Context, shelf *PowerShelf) (*bmcexplorer.Actions, error) {
	missing := func(what string) error { return statecontroller.MissingData(shelf.ID.String(), what) }
	info := shelf.BmcInfo
	if info == nil {
		return nil, missing("addressable_bmc")
	}
	if info.IP == nil || info.Mac == nil {
		return nil, missing("addressable_bmc")
	}
	if s.BMC == nil {
		return nil, notPorted("context.rs::connect_bmc (Services.BMC is nil: no Redfish client pool was given to the power shelf controller)")
	}
	ip := info.IP.Addr
	// The report closure.
	endpoints, err := exploredb.FindByIPs(ctx, s.DB, []netip.Addr{ip})
	if err != nil {
		return nil, statecontroller.DBError(err)
	}
	if len(endpoints) == 0 {
		return nil, missing("explored endpoint of the BMC")
	}
	port := uint16(443)
	if info.Port != nil {
		port = *info.Port
	}
	client, err := s.BMC.ClientByMAC(ctx, netip.AddrPortFrom(ip, port), nettype.MAC(*info.Mac))
	if err != nil {
		return nil, redfishClientCreationError(err)
	}
	return client, nil
}

// ---------------------------------------------------------------------------
// carbide_credential_rotation::RotationGate (credential-rotation lib.rs:743)

// DefaultRotationGateTTL is DEFAULT_AGGREGATE_TTL (lib.rs:326).
const DefaultRotationGateTTL = 15 * time.Second

// RotationGate is a short-TTL cache of the site-wide rotation aggregate for
// one credential family. The cache is per process.
type RotationGate struct {
	mu          sync.Mutex
	checked     bool
	checkedAt   time.Time
	workPending bool

	ttl    time.Duration
	family machinedb.CredentialRotationType
}

// NewBmcRotationGate is RotationGate::new_for_family(CredentialRotationType::Bmc).
func NewBmcRotationGate() *RotationGate {
	return NewRotationGate(DefaultRotationGateTTL, machinedb.CredentialRotationTypeBmc)
}

// NewRotationGate is RotationGate::with_ttl_and_family. A zero TTL disables
// caching.
func NewRotationGate(ttl time.Duration, family machinedb.CredentialRotationType) *RotationGate {
	return &RotationGate{ttl: ttl, family: family}
}

// RotationPending is RotationGate::rotation_pending (lib.rs:785): whether
// any device of the family lags the site-wide target, from the cached
// aggregate (refreshed at most once per TTL window).
func (g *RotationGate) RotationPending(ctx context.Context, db *sql.DB) (bool, error) {
	g.mu.Lock()
	if g.checked && time.Since(g.checkedAt) < g.ttl {
		pending := g.workPending
		g.mu.Unlock()
		return pending, nil
	}
	g.mu.Unlock()

	status, err := machinedb.ReadyCredentialRotationStatus(ctx, db, g.family)
	if err != nil {
		return false, err
	}
	workPending := status.TargetVersion > 0 && (status.Pending+status.Quarantined) > 0

	g.mu.Lock()
	g.checked, g.checkedAt, g.workPending = true, time.Now(), workPending
	g.mu.Unlock()
	return workPending, nil
}

// RotationNeeded is RotationGate::rotation_needed (lib.rs:817): the device's
// credential is behind the site-wide target and not quarantined. A device
// with no rotation row returns false.
func (g *RotationGate) RotationNeeded(ctx context.Context, db *sql.DB, deviceMac nettype.MAC) (bool, error) {
	pending, err := g.RotationPending(ctx, db)
	if err != nil || !pending {
		return false, err
	}
	status, err := machinedb.ReadyDeviceCredentialRotationStatus(ctx, db, g.family, deviceMac)
	if err != nil {
		return false, err
	}
	// needs_rotation (lib.rs:719)
	return status != nil && !status.Converged && !status.Quarantined, nil
}
