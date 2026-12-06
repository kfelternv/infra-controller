package siteexplorer

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// ActionsBmcClient implements BmcClient on bmcexplorer's exported Redfish
// actions (the libredfish-equivalent client with stored BMC root
// credentials).
//
// Deviation from Core: `BmcEndpointExplorer` runs these actions through the
// carbide-bmc-backend platform layer selected from the exploration report
// (`connect_established(..).bmc_control()/.power()`); here the BMC reset,
// power state read and power control go through the libredfish port in
// bmcexplorer/actions.go, with the failure converted the way Core converts
// the platform error (`map_platform_error`). The report argument is
// therefore not used to pick a backend.
//
// Not ported, each returning an explicit error naming the Rust path: the
// ipmitool cold reset, `is_viking`, `clear_nvram` and `machine_setup`.
type ActionsBmcClient struct {
	Pool *bmcexplorer.ActionsPool
}

var _ BmcClient = (*ActionsBmcClient)(nil)

func unportedBmcAction(path string) *explorermodel.EndpointExplorationError {
	return explorermodel.ErrOther("not ported to nico-go: " + path)
}

// HaveCredentials implements BmcClient.
func (c *ActionsBmcClient) HaveCredentials(ctx context.Context, iface *MachineInterface) bool {
	_, err := c.Pool.RootCredentials(ctx, iface.MacAddress)
	return err == nil
}

// connect loads the BMC root credentials and builds a client, as
// `get_bmc_root_credentials` followed by the client creation does.
func (c *ActionsBmcClient) connect(ctx context.Context, target netip.AddrPort, iface *MachineInterface, purpose string) (*bmcexplorer.Actions, *explorermodel.EndpointExplorationError) {
	creds, credErr := c.Pool.RootCredentials(ctx, iface.MacAddress)
	if credErr != nil {
		slog.Info("Failed to load BMC root credentials for "+purpose,
			"bmc_ip_address", target.String(), "bmc_mac_address", iface.MacAddress.String(), "error", credErr.Error())
		return nil, credErr
	}
	client, err := c.Pool.ClientWithCredentials(ctx, target, creds)
	if err != nil {
		return nil, actionExplorationError(err)
	}
	return client, nil
}

func actionExplorationError(err error) *explorermodel.EndpointExplorationError {
	var actionErr *bmcexplorer.ActionError
	if errors.As(err, &actionErr) {
		return actionErr.ExplorationError()
	}
	return explorermodel.ErrRedfish(err.Error(), nil, nil)
}

// RedfishResetBmc implements BmcClient.
func (c *ActionsBmcClient) RedfishResetBmc(ctx context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError {
	client, connErr := c.connect(ctx, target, iface, "BMC reset")
	if connErr != nil {
		return connErr
	}
	if err := client.BmcReset(ctx); err != nil {
		return actionExplorationError(err)
	}
	return nil
}

// IpmitoolResetBmc implements BmcClient. The ipmitool client is not ported.
func (c *ActionsBmcClient) IpmitoolResetBmc(_ context.Context, target netip.AddrPort, _ *MachineInterface) *explorermodel.EndpointExplorationError {
	return unportedBmcAction("carbide_ipmi::IPMITool::bmc_cold_reset (ipmitool BMC reset of " + target.String() + ")")
}

// RedfishGetPowerState implements BmcClient.
func (c *ActionsBmcClient) RedfishGetPowerState(ctx context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport) (*explorermodel.PowerState, *explorermodel.EndpointExplorationError) {
	client, connErr := c.connect(ctx, target, iface, "fetching live power state")
	if connErr != nil {
		return nil, connErr
	}
	state, err := client.GetPowerState(ctx)
	if err != nil {
		return nil, actionExplorationError(err)
	}
	var out explorermodel.PowerState
	switch state {
	case bmcexplorer.PowerStateOn:
		out = explorermodel.PowerStateOn
	case bmcexplorer.PowerStateOff:
		out = explorermodel.PowerStateOff
	case bmcexplorer.PowerStatePoweringOn:
		out = explorermodel.PowerStatePoweringOn
	case bmcexplorer.PowerStatePoweringOff:
		out = explorermodel.PowerStatePoweringOff
	case bmcexplorer.PowerStatePaused:
		out = explorermodel.PowerStatePaused
	default:
		return nil, nil
	}
	return &out, nil
}

// RedfishPowerControl implements BmcClient.
func (c *ActionsBmcClient) RedfishPowerControl(ctx context.Context, target netip.AddrPort, iface *MachineInterface, _ *explorermodel.EndpointExplorationReport, action ResetType) *explorermodel.EndpointExplorationError {
	var control bmcexplorer.SystemPowerControl
	switch action {
	case ResetOn:
		control = bmcexplorer.PowerOn
	case ResetForceRestart:
		control = bmcexplorer.PowerForceRestart
	case ResetPowerCycle:
		control = bmcexplorer.PowerPowerCycle
	case ResetFullPowerCycle:
		control = bmcexplorer.PowerACPowercycle
	default:
		return explorermodel.ErrOther("unsupported reset type " + string(action))
	}
	client, connErr := c.connect(ctx, target, iface, "power control")
	if connErr != nil {
		return connErr
	}
	if err := client.Power(ctx, control); err != nil {
		return actionExplorationError(err)
	}
	return nil
}

// IsViking implements BmcClient. Not ported.
func (c *ActionsBmcClient) IsViking(context.Context, netip.AddrPort, *MachineInterface) (bool, *explorermodel.EndpointExplorationError) {
	return false, unportedBmcAction("site-explorer RedfishClient::is_viking")
}

// ClearNvram implements BmcClient. Not ported.
func (c *ActionsBmcClient) ClearNvram(context.Context, netip.AddrPort, *MachineInterface, *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError {
	return unportedBmcAction("site-explorer RedfishClient::clear_nvram")
}

// MachineSetup implements BmcClient. Not ported.
func (c *ActionsBmcClient) MachineSetup(context.Context, netip.AddrPort, *MachineInterface, *explorermodel.EndpointExplorationReport) *explorermodel.EndpointExplorationError {
	return unportedBmcAction("site-explorer RedfishClient::machine_setup")
}
