package rackcontroller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Aliases for the generic state controller types as the rack controller
// instantiates them.
type (
	// Outcome is a state handler outcome for a rack.
	Outcome = statecontroller.StateHandlerOutcome[State]
	// HandlerContext is the context one handler invocation gets.
	HandlerContext = statecontroller.StateHandlerContext[Services, ObjectMetrics]
)

// ObjectMetrics is RackMetrics (metrics.rs). The rack health metrics are not
// ported; the type exists because the framework carries one per object.
type ObjectMetrics struct{}

// IterationMetrics is the iteration-wide aggregate of ObjectMetrics. Not
// ported.
type IterationMetrics struct{}

// NvosUpdateManager is component_manager::NvosUpdateManager, the rack NVOS
// update backend Core builds from the RMS client. No operation is ported:
// the interface only says whether the backend is configured.
type NvosUpdateManager interface{}

// RackFirmwareUpdateManager is component_manager::RackFirmwareUpdateManager,
// the rack firmware-object backend Core builds from the RMS client. No
// operation is ported.
type RackFirmwareUpdateManager interface{}

// Services is RackStateHandlerServices (context.rs:36): what a handler
// invocation may use besides the rack.
//
// The backends are Core's `Option<Arc<..>>` fields: leave a field nil for
// Core's None. (Assign nil itself, not a nil pointer of some type: the
// handler compares the interface with nil.) A set NvosUpdateManager or
// RackFirmwareUpdateManager leads to a not-ported error wherever Core would
// call it; ComponentManager is called.
//
// Not carried over: instrumentation, firmware_object_fetcher and
// per_object_metrics_registry. The branches that use them are not ported.
type Services struct {
	// DB is Core's db_pool.
	DB *sql.DB
	// Site is Core's site_config.
	Site *SiteConfig
	// NvosUpdateManager is Core's nvos_update_manager: nil without RMS.
	NvosUpdateManager NvosUpdateManager
	// RackFirmwareUpdateManager is Core's rack_firmware_update_manager: nil
	// without RMS.
	RackFirmwareUpdateManager RackFirmwareUpdateManager
	// ComponentManager is Core's component_manager: nil without a
	// `[component_manager]` section.
	ComponentManager componentmanager.RackManager
	// Credentials is Core's credential_manager. Core always has one; it is
	// read only on the ConfigureNmxCluster path, which needs a
	// ComponentManager.
	Credentials secrets.CredentialManager
	// SwitchMtlsServices is Core's switch_mtls_services
	// (`[switch_state_controller] switch_mtls_services`), as configured:
	// empty when the list is omitted.
	SwitchMtlsServices []componentmanager.SwitchMtlsService
}

// notPorted is the error a state or branch returns when this port does not
// implement it. what names the Rust file and function and says why. The rack
// stops there with the error in its controller_state_outcome.
func notPorted(what string) *statecontroller.StateHandlerError {
	return statecontroller.GenericError(fmt.Errorf("not ported to nico-go: %s", what))
}

// handlerErr keeps a state handler error as it is and wraps anything else as
// a generic error.
func handlerErr(err error) error {
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.GenericError(err)
}

// dbErr is `From<DatabaseError> for StateHandlerError`.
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

// beginTxn is `db_pool.txn_begin().map_err(StateHandlerError::from_transaction)`.
func beginTxn(ctx context.Context, hctx *HandlerContext) (*sql.Tx, error) {
	tx, err := hctx.Services.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, statecontroller.TransactionError(err)
	}
	return tx, nil
}

// rollback drops the transaction of an outcome that is not returned, as
// dropping the outcome does in Core.
func rollback(o *Outcome) {
	if tx := o.TakeTransaction(); tx != nil {
		_ = tx.Rollback()
	}
}
