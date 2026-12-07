package machinecontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Aliases for the generic state controller types as the machine controller
// instantiates them.
type (
	// Snapshot is the object state: Core's ManagedHostStateSnapshot.
	Snapshot = machinemodel.ManagedHostStateSnapshot
	// State is the controller state: Core's ManagedHostState.
	State = machinemodel.ManagedHostState
	// Outcome is a state handler outcome for a managed host.
	Outcome = statecontroller.StateHandlerOutcome[State]
	// HandlerContext is the context one handler invocation gets.
	HandlerContext = statecontroller.StateHandlerContext[Services, ObjectMetrics]
)

// ObjectMetrics is MachineMetrics (metrics.rs). The machine metrics are not
// ported; the type exists because the framework carries one per object.
type ObjectMetrics struct{}

// IterationMetrics is the iteration-wide aggregate of ObjectMetrics. Not
// ported.
type IterationMetrics struct{}

// Services is MachineStateHandlerServices (context.rs:44): what a handler
// invocation may use besides the snapshot.
//
// Not carried over: instrumentation, the resource pool registry, the IPMI
// tool, the component manager, the credential rotation gates, and the
// per-object metric registries. The states that need them are not ported.
type Services struct {
	// DB is Core's db_pool. (db_reader is the same pool here.)
	DB *sql.DB
	// BMC builds Redfish clients (Core: redfish_client_pool and the
	// libredfish variant of bmc_connector).
	BMC *bmcexplorer.ActionsPool
	// Credentials is Core's credential_manager.
	Credentials secrets.CredentialManager
	// Site is Core's site_config.
	Site *SiteConfig
	// Dpf is the Kubernetes side of the DPF path (Core: dpf_sdk). nil when
	// the site runs without DPF.
	Dpf DpfOperations
}

// ConnectBMC is MachineStateHandlerServices::connect_bmc (context.rs:118)
// with Core's default `bmc_backend = "libredfish"`: it resolves the
// machine's BMC address to its access info, requires the BMC's explored
// endpoint, and returns a Redfish client authenticated with the BMC's
// stored root credentials.
func (s *Services) ConnectBMC(ctx context.Context, machine *machinemodel.Machine) (*bmcexplorer.Actions, error) {
	// bmc_addr (context.rs:200)
	addr, ok := machine.BmcAddr()
	if !ok {
		return nil, statecontroller.MissingData(machine.ID.String(), "BMC Endpoint Information (bmc_info.ip)")
	}
	// bmc_access_info_for_machine (context.rs:186)
	port := addr.Port()
	access, err := machinedb.LookupBmcAccessInfo(ctx, s.DB, addr.Addr(), &port)
	if err != nil {
		return nil, statecontroller.DBError(err)
	}
	// connect_by_access (context.rs:137): the report closure.
	ip, err := netip.ParseAddr(access.Host)
	if err != nil {
		return nil, statecontroller.GenericError(err)
	}
	endpoints, err := exploredb.FindByIPs(ctx, s.DB, []netip.Addr{ip})
	if err != nil {
		return nil, statecontroller.DBError(err)
	}
	if len(endpoints) == 0 {
		return nil, statecontroller.MissingData(machine.ID.String(), "explored endpoint of the BMC")
	}
	var mac nettype.MAC
	if len(access.MacAddress) != len(mac) {
		return nil, statecontroller.GenericError(fmt.Errorf("BMC interface of %s has MAC address %q", machine.ID, access.MacAddress))
	}
	copy(mac[:], access.MacAddress)
	bmcPort := addr.Port()
	if access.Port != nil {
		bmcPort = *access.Port
	}
	client, err := s.BMC.ClientByMAC(ctx, netip.AddrPortFrom(ip, bmcPort), mac)
	if err != nil {
		return nil, redfishClientCreationError(err)
	}
	return client, nil
}

// redfishClientCreationError is the error Core reports when a Redfish
// client cannot be built (redfish crate: `From<RedfishClientCreationError>
// for StateHandlerError`).
func redfishClientCreationError(err error) *statecontroller.StateHandlerError {
	return statecontroller.ExternalService(statecontroller.NewExternalServiceErrorWithSource(
		"redfish", "create_client", err.Error(), "redfish_client_creation_error", err))
}

// platformError is carbide_redfish::state_handler::state_handler_platform_error
// (crates/redfish/src/state_handler.rs:27).
func platformError(operation string, err error) *statecontroller.StateHandlerError {
	// The detail is the PlatformError Display.
	detail := err.Error()
	var actionErr *bmcexplorer.ActionError
	if errors.As(err, &actionErr) {
		detail = actionErr.ControllerPlatformError()
	}
	return statecontroller.ExternalService(statecontroller.NewExternalServiceErrorWithSource(
		"redfish", operation, detail, redfishOperationMetricLabel(operation), err))
}

// notPorted is the error a state or branch returns when this port does not
// implement it. The host stops there with the error in its
// controller_state_outcome.
func notPorted(what string) *statecontroller.StateHandlerError {
	return statecontroller.GenericError(fmt.Errorf("not ported to nico-go: %s", what))
}

// redfishOperationMetricLabel is redfish_operation_metric_label
// (crates/redfish/src/libredfish/error.rs:74).
func redfishOperationMetricLabel(operation string) string {
	switch operation {
	case "restart":
		return "redfish_restart_error"
	case "lockdown":
		return "redfish_lockdown_error"
	default:
		return "redfish_other_error"
	}
}
