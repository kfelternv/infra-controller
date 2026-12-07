package switchcontroller

import (
	"context"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// handleFetchInfo is fetch_info.rs::handle_fetch_info: best-effort slot and
// tray enrichment through the component manager, then Validating. Core
// emits the SwitchSlotTrayEnrichmentFailed event (a counter and a warning);
// this port logs the warning only.
func handleFetchInfo(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	if cm := hctx.Services.ComponentManager; state.RackID != nil && cm != nil {
		warn := func(message, stage string, err string) {
			slog.Warn(message, "event_name", "switch_slot_tray_enrichment_failed", "failure_stage", stage,
				"error", err, "switch_id", id.String(), "backend", cm.NvSwitchName())
		}
		endpoint, err := resolveSwitchEndpoint(ctx, id, hctx.Services.DB, hctx.Services.Credentials)
		if err != nil {
			warn("Failed to resolve switch endpoint for slot and tray lookup", "endpoint_resolution", errText(err))
		} else if results, err := cm.GetSlotAndTray(ctx, []componentmanager.SwitchEndpoint{endpoint}); err != nil {
			warn("Failed to reach the component manager for slot and tray", "backend_request", err.Error())
		} else if len(results) > 0 {
			result := results[0]
			if result.Error != nil {
				warn("Could not read slot and tray from the component manager's answer", "backend_response", *result.Error)
			}
			tx, err := beginTxn(ctx, hctx)
			if err != nil {
				return Outcome{}, err
			}
			if err := updateSlotAndTray(ctx, tx, id, result.SlotNumber, result.TrayIndex); err != nil {
				warn("Failed to update slot_number and tray_index for switch", "database_update", err.Error())
				if err := tx.Rollback(); err != nil {
					return Outcome{}, statecontroller.TransactionError(err)
				}
			} else if err := tx.Commit(); err != nil {
				return Outcome{}, statecontroller.TransactionError(err)
			}
		}
	}
	slog.Info("Switch slot and tray fetch complete, transitioning to Validating", "switch_id", id.String())
	return statecontroller.Transition(State{Kind: StateValidating, Validating: ValidatingValidationComplete}), nil
}
