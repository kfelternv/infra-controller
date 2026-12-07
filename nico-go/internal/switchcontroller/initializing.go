package switchcontroller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleInitializing is initializing.rs::handle_initializing. The only
// InitializingState is WaitForOsMachineInterface.
func handleInitializing(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	return handleWaitForOsMachineInterface(ctx, id, state, hctx)
}

// handleWaitForOsMachineInterface is
// initializing.rs::handle_wait_for_os_machine_interface: associate the
// expected switch's NVOS interfaces with the switch and move on once the
// primary one is associated.
func handleWaitForOsMachineInterface(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	if state.BmcMacAddress == nil {
		return statecontroller.Transition(errorState("No BMC MAC address on switch")), nil
	}
	bmcMac := *state.BmcMacAddress

	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}
	// Core drops the transaction (a rollback) on every early return.
	defer func() { _ = tx.Rollback() }()

	expected, err := componentmanager.FindExpectedSwitchByBmcMac(ctx, tx, bmcMac)
	if err != nil {
		return Outcome{}, dbErr(err)
	}
	if expected == nil {
		slog.Info("No expected switch found; transitioning to error", "switch_id", id.String(), "bmc_mac_address", bmcMac.String())
		return statecontroller.Transition(errorState(fmt.Sprintf("No expected switch found for BMC MAC %s", bmcMac))), nil
	}

	nvosMacs := expected.NvosMacAddresses()
	if len(nvosMacs) == 0 {
		slog.Warn("Switch has no NVOS MAC addresses on expected switch", "switch_id", id.String(),
			"bmc_mac_address", bmcMac.String(), "expected_bmc_mac_address", expected.BmcMacAddress.String())
		return statecontroller.Transition(errorState(fmt.Sprintf(
			"No NVOS MAC addresses on expected switch for serial %s, BMC MAC %s", bmcMac, expected.BmcMacAddress))), nil
	}

	primaryMac, ok := expected.PrimaryNvosMacAddress()
	if !ok {
		slog.Warn("Switch has NVOS ports but none resolves as primary", "switch_id", id.String(),
			"bmc_mac_address", bmcMac.String(), "expected_bmc_mac_address", expected.BmcMacAddress.String())
		return statecontroller.Transition(errorState(fmt.Sprintf(
			"No primary NVOS port on expected switch for BMC MAC %s", expected.BmcMacAddress))), nil
	}

	associatedCount := 0
	primaryAssociated := false
	total := len(nvosMacs)

	for _, mac := range nvosMacs {
		interfaces, err := findInterfacesByMac(ctx, tx, mac)
		if err != nil {
			return Outcome{}, dbErr(err)
		}
		if len(interfaces) == 0 {
			continue
		}
		iface := interfaces[0]

		if iface.SwitchID != nil {
			if *iface.SwitchID != id.String() {
				slog.Warn("Switch: NVOS MAC already associated with switch", "switch_id", id.String(),
					"nvos_mac_address", mac.String(), "existing_switch_id", *iface.SwitchID)
				return statecontroller.Transition(errorState(fmt.Sprintf(
					"NVOS MAC %s already associated with switch %s", mac, *iface.SwitchID))), nil
			}
			associatedCount++
			if mac == primaryMac {
				primaryAssociated = true
			}
			continue
		}

		if err := associateInterfaceWithSwitch(ctx, tx, iface.ID, id); err != nil {
			return Outcome{}, dbErr(err)
		}
		slog.Info("Switch associated NVOS interface", "switch_id", id.String(),
			"machine_interface_id", iface.ID, "nvos_mac_address", mac.String())
		associatedCount++
		if mac == primaryMac {
			primaryAssociated = true
		}
	}

	if err := tx.Commit(); err != nil {
		return Outcome{}, statecontroller.TransactionError(err)
	}

	slog.Info("Switch associated NVOS interfaces", "switch_id", id.String(),
		"associated_nvos_interface_count", associatedCount, "bmc_mac_address", bmcMac.String())
	if primaryAssociated {
		slog.Info("Switch primary NVOS interface associated, transitioning to Configuring", "switch_id", id.String(),
			"associated_nvos_interface_count", associatedCount, "total_nvos_interface_count", total,
			"primary_nvos_mac_address", primaryMac.String())
		return statecontroller.Transition(configuringState(ConfiguringDisableMtls, JobState{})), nil
	}
	slog.Info("Switch primary NVOS interface not yet associated, waiting", "switch_id", id.String(),
		"associated_nvos_interface_count", associatedCount, "total_nvos_interface_count", total,
		"primary_nvos_mac_address", primaryMac.String())
	return statecontroller.Wait[State](fmt.Sprintf(
		"primary NVOS interface not yet associated (%d/%d ports associated), waiting", associatedCount, total)), nil
}
