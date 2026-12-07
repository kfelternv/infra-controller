package powershelfcontroller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleMaintenance is handle_maintenance (maintenance.rs:41): it dispatches
// on the requested operation (PowerOn / PowerOff).
func handleMaintenance(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	controllerState := state.ControllerState.Value
	if controllerState.State != StateMaintenance {
		panic("handle_maintenance called with non-Maintenance state")
	}
	operation, request := controllerState.Operation, controllerState.Request

	// cm_action::resume (cm_action.rs): look the action's persisted trace id
	// up before the work runs. Core runs the work under that trace id; log
	// correlation is not ported, so only the lookup and its failure log
	// remain. A lookup failure never prevents execution.
	if request != nil && request.ActionID != nil {
		if _, err := CmActionMetadata(ctx, hctx.Services.DB, *request.ActionID); err != nil {
			slog.Warn("Failed to restore CM log correlation", "action_id", *request.ActionID, "error", err)
		}
	}

	switch operation.Operation {
	case OperationPowerOn:
		return handlePowerOn(ctx, id, state, request, hctx)
	default:
		return handlePowerOff(ctx, id, state, request, hctx, operation.Graceful)
	}
}

// handlePowerOn is handle_power_on (maintenance.rs:71).
func handlePowerOn(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, request *MaintenanceRequest, hctx *HandlerContext) (Outcome, error) {
	slog.Info("PowerShelf maintenance: PowerOn", "power_shelf_id", id.String())
	return invokePowerOperation(ctx, id, state, request, hctx, PowerActionOn, "PowerOn")
}

// handlePowerOff is handle_power_off (maintenance.rs:92).
func handlePowerOff(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, request *MaintenanceRequest, hctx *HandlerContext, graceful bool) (Outcome, error) {
	action := PowerActionForceOff
	if graceful {
		action = PowerActionGracefulShutdown
	}
	slog.Info("PowerShelf maintenance: PowerOff", "power_shelf_id", id.String(), "graceful", graceful)
	return invokePowerOperation(ctx, id, state, request, hctx, action, "PowerOff")
}

// invokePowerOperation is invoke_power_operation (maintenance.rs:117): the
// common driver for component-manager-backed power operations. It returns
// to Ready on success and moves to Error on failure; in both cases only the
// completed request is cleared.
func invokePowerOperation(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, request *MaintenanceRequest, hctx *HandlerContext, action PowerAction, operationLabel string) (Outcome, error) {
	componentManager := hctx.Services.ComponentManager
	if componentManager == nil {
		return finishMaintenanceWithError(ctx, id, request, hctx,
			fmt.Sprintf("PowerShelf %s maintenance (%s): component manager not configured", id, operationLabel))
	}

	if state.RackID == nil {
		return finishMaintenanceWithError(ctx, id, request, hctx,
			fmt.Sprintf("PowerShelf %s maintenance (%s): power shelf has no rack association", id, operationLabel))
	}
	rackID := *state.RackID

	endpoint, cause := buildPowerShelfEndpoint(ctx, id, state, hctx.Services.Credentials)
	if cause != "" {
		return finishMaintenanceWithError(ctx, id, request, hctx,
			fmt.Sprintf("PowerShelf %s maintenance (%s): %s", id, operationLabel, cause))
	}

	backend := componentManager.PowerShelf()
	results, err := backend.PowerControl(ctx, []PowerShelfEndpoint{endpoint}, action)
	if err != nil {
		cause := fmt.Sprintf("PowerShelf %s maintenance (%s): power control failed: %s", id, operationLabel, err)
		slog.Warn("Power shelf power control transport error",
			"power_shelf_id", id.String(), "rack_id", rackID, "operation", operationLabel, "backend", backend.Name(), "error", err)
		return finishMaintenanceWithError(ctx, id, request, hctx, cause)
	}

	noResult := "component manager returned no result"
	result := PowerShelfComponentResult{PmcMac: endpoint.PmcMac, Success: false, Error: &noResult}
	if len(results) > 0 {
		result = results[0]
	}

	if result.Success {
		slog.Info("Power shelf power control succeeded; returning PowerShelf to Ready",
			"power_shelf_id", id.String(), "rack_id", rackID, "operation", operationLabel, "backend", backend.Name())
		return finishMaintenance(ctx, id, request, hctx, Ready())
	}

	summary := "power control failed"
	if result.Error != nil {
		summary = *result.Error
	}
	slog.Warn("Power shelf power control returned a non-success result",
		"power_shelf_id", id.String(), "rack_id", rackID, "operation", operationLabel, "backend", backend.Name(), "summary", summary)
	return finishMaintenanceWithError(ctx, id, request, hctx,
		fmt.Sprintf("PowerShelf %s maintenance (%s): power control failed: %s", id, operationLabel, summary))
}

// buildPowerShelfEndpoint is build_power_shelf_endpoint (maintenance.rs:244):
// the endpoint describing the shelf for component manager power operations.
// The BMC MAC and IP come from the loaded shelf; the BMC credentials from
// the credential manager. A non-empty cause is Rust's Err(String).
func buildPowerShelfEndpoint(ctx context.Context, id explorermodel.PowerShelfID, state *PowerShelf, credentials secrets.CredentialManager) (PowerShelfEndpoint, string) {
	if state.BmcMacAddress == nil {
		return PowerShelfEndpoint{}, fmt.Sprintf("power shelf %s has no BMC MAC address recorded", id)
	}
	bmcMac := *state.BmcMacAddress

	if state.BmcInfo == nil || state.BmcInfo.IP == nil {
		return PowerShelfEndpoint{}, fmt.Sprintf("no BMC IP found for power shelf %s (bmc_mac %s)", id, bmcMac)
	}
	pmcIP := state.BmcInfo.IP.Addr

	creds, cause := lookupBmcCredentials(ctx, credentials, bmcMac)
	if cause != "" {
		return PowerShelfEndpoint{}, cause
	}

	return PowerShelfEndpoint{
		PmcIP:          pmcIP,
		PmcMac:         bmcMac,
		PmcVendor:      PowerShelfVendorDefault,
		PmcCredentials: creds,
	}, ""
}

// lookupBmcCredentials is lookup_bmc_credentials (maintenance.rs:284): the
// per-device BMC root credentials of the MAC. There is deliberately no
// site-wide fallback.
func lookupBmcCredentials(ctx context.Context, credentials secrets.CredentialManager, bmcMac nettype.MAC) (secrets.Credentials, string) {
	key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: bmcMac}}
	creds, err := credentials.GetCredentials(ctx, key)
	switch {
	case err != nil:
		return secrets.Credentials{}, fmt.Sprintf("failed to read BMC credentials for %s: %s", bmcMac, err)
	case creds == nil:
		return secrets.Credentials{}, fmt.Sprintf("no per-device BMC credentials configured for %s; the device must be (re)ingested", bmcMac)
	}
	return *creds, ""
}

// finishMaintenanceWithError is finish_maintenance_with_error
// (maintenance.rs:306): acknowledge the failed request so it does not retry
// indefinitely, and move to Error.
func finishMaintenanceWithError(ctx context.Context, id explorermodel.PowerShelfID, request *MaintenanceRequest, hctx *HandlerContext, cause string) (Outcome, error) {
	return finishMaintenance(ctx, id, request, hctx, ErrorState(cause))
}

// finishMaintenance is finish_maintenance (maintenance.rs:321).
func finishMaintenance(ctx context.Context, id explorermodel.PowerShelfID, request *MaintenanceRequest, hctx *HandlerContext, nextState ControllerState) (Outcome, error) {
	if request == nil {
		// Older saved states cannot identify the request that started this
		// operation. Preserve the pending request, even if that repeats work.
		slog.Warn("Maintenance completed without its original request; preserving pending maintenance", "power_shelf_id", id.String())
		return statecontroller.Transition(nextState), nil
	}

	tx, err := hctx.Services.begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	applied, err := ClearMaintenanceRequested(ctx, tx, id, request)
	if err != nil {
		rollback(tx)
		return Outcome{}, dbErr(err)
	}
	if !applied {
		slog.Debug("Completed maintenance request is no longer pending", "power_shelf_id", id.String(), "reason", "MaintenanceRequestNotCurrent")
	}
	return statecontroller.Transition(nextState).WithTxn(tx), nil
}
