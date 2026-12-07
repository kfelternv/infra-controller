package powershelfcontroller

import (
	"context"
	"errors"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleDecommissioning is handle_decommissioning (decommissioning.rs:31).
func handleDecommissioning(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, decommissioningState DecommissioningState, hctx *HandlerContext) (Outcome, error) {
	switch decommissioningState {
	case DecommissioningSuppressingSiteExplorer:
		return handleSuppressingSiteExplorer(ctx, id, shelf, hctx)
	case DecommissioningSuppressingBmcDhcp:
		return handleSuppressingBmcDhcp(ctx, id, shelf, hctx)
	case DecommissioningFactoryResetBmc:
		return handleFactoryResetBmc(ctx, id, shelf, hctx)
	case DecommissioningWaitingForBmcDhcpAcknowledgement:
		return handleWaitingForBmcDhcpAcknowledgement(ctx, id, shelf, hctx)
	case DecommissioningDeletingManagedCredentials:
		return handleDeletingManagedCredentials(ctx, id, shelf, hctx)
	default:
		// Decommissioned
		return statecontroller.DoNothing[ControllerState](), nil
	}
}

// decommissioningBmcMac is the BMC MAC every decommissioning step resolves
// first: bmc_info.mac, else bmc_mac_address, else MissingData "bmc_mac".
func decommissioningBmcMac(id explorermodel.PowerShelfID, shelf *PowerShelf) (nettype.MAC, error) {
	if shelf.BmcInfo != nil && shelf.BmcInfo.Mac != nil {
		return nettype.MAC(*shelf.BmcInfo.Mac), nil
	}
	if shelf.BmcMacAddress != nil {
		return *shelf.BmcMacAddress, nil
	}
	return nettype.MAC{}, statecontroller.MissingData(id.String(), "bmc_mac")
}

// handleSuppressingSiteExplorer is handle_suppressing_site_explorer
// (decommissioning.rs:57): record the Site Explorer suppression and wait
// for its acknowledgement.
func handleSuppressingSiteExplorer(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	bmcMac, err := decommissioningBmcMac(id, shelf)
	if err != nil {
		return Outcome{}, err
	}
	tx, err := hctx.Services.begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	suppression, err := exploredb.SuppressionUpsert(ctx, tx, &exploredb.NewBmcSuppression{
		BmcMacAddress: bmcMac,
		Subsystem:     exploredb.SubsystemSiteExplorer,
		Source:        exploredb.SourceDecommissioning,
		Reason:        fmt.Sprintf("power shelf %s is being decommissioned", id),
	})
	if err != nil {
		rollback(tx)
		return Outcome{}, dbErr(err)
	}

	var outcome Outcome
	if suppression.AcknowledgedAt != nil {
		outcome = statecontroller.Transition(Decommissioning(DecommissioningSuppressingBmcDhcp))
	} else {
		outcome = statecontroller.Wait[ControllerState]("waiting for Site Explorer suppression acknowledgement")
	}
	return outcome.WithTxn(tx), nil
}

// handleSuppressingBmcDhcp is handle_suppressing_bmc_dhcp
// (decommissioning.rs:100): record the DHCP suppression and signal the DHCP
// server to reload its configuration.
func handleSuppressingBmcDhcp(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	bmcMac, err := decommissioningBmcMac(id, shelf)
	if err != nil {
		return Outcome{}, err
	}
	tx, err := hctx.Services.begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	suppression, err := exploredb.SuppressionUpsert(ctx, tx, &exploredb.NewBmcSuppression{
		BmcMacAddress: bmcMac,
		Subsystem:     exploredb.SubsystemDhcp,
		Source:        exploredb.SourceDecommissioning,
		Reason:        fmt.Sprintf("power shelf %s is being decommissioned; suppressing BMC DHCP", id),
	})
	if err != nil {
		rollback(tx)
		return Outcome{}, dbErr(err)
	}

	// This does not delete an interface; it is the signal for the DHCP
	// server to reload its configuration.
	lastInvalidationTime, err := LastInvalidationTime(ctx, tx)
	if err != nil {
		rollback(tx)
		return Outcome{}, dbErr(err)
	}
	if lastInvalidationTime.Before(suppression.RequestedAt) {
		if err := RecordDeletion(ctx, tx); err != nil {
			rollback(tx)
			return Outcome{}, dbErr(err)
		}
	}

	return statecontroller.Transition(Decommissioning(DecommissioningFactoryResetBmc)).WithTxn(tx), nil
}

// handleFactoryResetBmc is handle_factory_reset_bmc (decommissioning.rs:148):
// reset the BMC to factory defaults over Redfish.
func handleFactoryResetBmc(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	bmc, err := hctx.Services.ConnectBMC(ctx, shelf)
	if err != nil {
		return Outcome{}, err
	}
	if err := bmc.ResetToFactoryDefaults(ctx); err != nil {
		// The detail is the backend error's Display.
		detail := err.Error()
		var actionErr *bmcexplorer.ActionError
		if errors.As(err, &actionErr) {
			detail = actionErr.ControllerPlatformError()
		}
		return Outcome{}, statecontroller.GenericError(fmt.Errorf("failed to factory reset BMC for power shelf %s: %s", id, detail))
	}

	return statecontroller.Transition(Decommissioning(DecommissioningWaitingForBmcDhcpAcknowledgement)), nil
}

// handleWaitingForBmcDhcpAcknowledgement is
// handle_waiting_for_bmc_dhcp_acknowledgement (decommissioning.rs:169).
func handleWaitingForBmcDhcpAcknowledgement(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	bmcMac, err := decommissioningBmcMac(id, shelf)
	if err != nil {
		return Outcome{}, err
	}
	pending, err := exploredb.SuppressionIsDhcpAcknowledgementPending(ctx, hctx.Services.DB, bmcMac)
	if err != nil {
		return Outcome{}, dbErr(err)
	}
	if pending {
		return statecontroller.Wait[ControllerState]("waiting for BMC DHCP suppression acknowledgement"), nil
	}

	return statecontroller.Transition(Decommissioning(DecommissioningDeletingManagedCredentials)), nil
}

// handleDeletingManagedCredentials is handle_deleting_managed_credentials
// (decommissioning.rs:196): delete the per-device BMC root credentials and
// the device's BMC rotation convergence row.
func handleDeletingManagedCredentials(ctx context.Context, id explorermodel.PowerShelfID, shelf *PowerShelf, hctx *HandlerContext) (Outcome, error) {
	bmcMac, err := decommissioningBmcMac(id, shelf)
	if err != nil {
		return Outcome{}, err
	}
	credentialKey := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: bmcMac}}

	if err := hctx.Services.Credentials.DeleteCredentials(ctx, credentialKey); err != nil {
		return Outcome{}, statecontroller.GenericError(fmt.Errorf("failed to delete managed BMC credentials for power shelf %s: %s", id, err))
	}

	tx, err := hctx.Services.begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if err := DeleteDeviceConverged(ctx, tx, bmcMac, machinedb.CredentialRotationTypeBmc); err != nil {
		rollback(tx)
		return Outcome{}, dbErr(err)
	}

	return statecontroller.Transition(Decommissioning(DecommissioningDecommissioned)).WithTxn(tx), nil
}
