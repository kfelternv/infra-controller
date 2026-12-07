package switchcontroller

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Restart-safe NVOS password rotation through the component manager
// (crates/switch-controller/src/nvos_password_rotation.rs).

type rotationOutcomeKind int

const (
	rotationUpToDate rotationOutcomeKind = iota
	rotationWaiting
	rotationCredentialError
)

// rotationOutcome is NvosPasswordRotationOutcome; text is the wait reason or
// the credential error cause.
type rotationOutcome struct {
	kind rotationOutcomeKind
	text string
}

func waiting(format string, args ...any) rotationOutcome {
	return rotationOutcome{kind: rotationWaiting, text: fmt.Sprintf(format, args...)}
}

// rotationInputsResult is RotationInputs.
type rotationInputsResult struct {
	endpoint          componentmanager.SwitchEndpoint
	targetCredentials secrets.Credentials
}

// readNvosSiteCredentials is read_nvos_site_credentials: the immutable site
// credential of the version, read from the configured writer.
func readNvosSiteCredentials(ctx context.Context, id ID, version int32, manager secrets.CredentialManager) (*secrets.Credentials, error) {
	if version < 0 {
		// u32::try_from's error text.
		return nil, generic("switch %s: invalid NVOS credential version %d: out of range integral type conversion attempted", id, version)
	}
	creds, err := manager.GetCredentialsFromWriter(ctx, secrets.SwitchNvosSiteAdminForVersion(uint32(version)))
	if err != nil {
		return nil, generic("switch %s: failed to read NVOS credential version %d: %s", id, version, err)
	}
	return creds, nil
}

// rotationInputs is rotation_inputs.
func rotationInputs(ctx context.Context, id ID, targetVersion int32, db *sql.DB, manager secrets.CredentialManager) (rotationInputsResult, error) {
	endpoint, err := resolveSwitchEndpoint(ctx, id, db, manager)
	if err != nil {
		return rotationInputsResult{}, generic("switch %s: could not resolve switch endpoint: %s", id, errText(err))
	}
	target, err := readNvosSiteCredentials(ctx, id, targetVersion, manager)
	if err != nil {
		return rotationInputsResult{}, err
	}
	if target == nil {
		return rotationInputsResult{}, generic("switch %s: missing NVOS target version %d", id, targetVersion)
	}
	username := endpoint.NvosCredentials.Username
	if username == "" || target.Password == "" {
		return rotationInputsResult{}, generic("switch %s: NVOS rotation requires a non-empty username and target password", id)
	}
	return rotationInputsResult{
		endpoint:          endpoint,
		targetCredentials: secrets.Credentials{Username: username, Password: target.Password},
	}, nil
}

// inTxn runs f in a transaction and commits it.
func inTxn(ctx context.Context, hctx *HandlerContext, f func(tx *sql.Tx) error) error {
	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		_ = tx.Rollback()
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return statecontroller.TransactionError(err)
	}
	return nil
}

// completeStagedRotation is complete_staged_rotation.
func completeStagedRotation(ctx context.Context, id ID, bmcMac nettype.MAC, targetVersion, expectedAttempt int32, expectedJobID string, hctx *HandlerContext) (rotationOutcome, error) {
	inputs, err := rotationInputs(ctx, id, targetVersion, hctx.Services.DB, hctx.Services.Credentials)
	if err != nil {
		return rotationOutcome{}, err
	}
	if err := persistNvosAdminCredentials(ctx, id, bmcMac, inputs.targetCredentials, hctx); err != nil {
		return rotationOutcome{}, err
	}
	var applied bool
	err = inTxn(ctx, hctx, func(tx *sql.Tx) (err error) {
		applied, err = recordDeviceRotationSucceeded(ctx, tx, bmcMac, rotationTypeNvos, targetVersion, expectedAttempt, expectedJobID)
		return err
	})
	if err != nil {
		return rotationOutcome{}, err
	}
	if applied {
		return rotationOutcome{kind: rotationUpToDate}, nil
	}
	return waiting("NVOS operation changed while recording backend completion"), nil
}

// ensureStagedRotation is ensure_staged_rotation.
func ensureStagedRotation(ctx context.Context, id ID, bmcMac nettype.MAC, targetVersion, expectedAttempt int32, hctx *HandlerContext) (rotationOutcome, error) {
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return rotationOutcome{}, generic("switch %s: component manager is unavailable for NVOS password submission", id)
	}
	inputs, err := rotationInputs(ctx, id, targetVersion, hctx.Services.DB, hctx.Services.Credentials)
	if err != nil {
		return waiting("NVOS password rotation inputs are not ready: %s", errText(err)), nil
	}
	jobID, err := cm.EnsureSwitchPasswordRotation(ctx, inputs.endpoint, inputs.targetCredentials.Password)
	if err == nil {
		var applied bool
		err = inTxn(ctx, hctx, func(tx *sql.Tx) (err error) {
			applied, err = recordDeviceRotationSubmitted(ctx, tx, bmcMac, rotationTypeNvos, targetVersion, expectedAttempt, jobID)
			return err
		})
		if err != nil {
			return rotationOutcome{}, err
		}
		if applied {
			return waiting("NVOS job %s was submitted", jobID), nil
		}
		return rotationOutcome{}, generic("switch %s: NVOS job returned after its staged attempt changed", id)
	}
	cmErr, _ := err.(*componentmanager.Error)
	kind, _ := componentmanager.KindOf(err)
	switch {
	case cmErr != nil && kind == componentmanager.ErrOperationOutcomeUnknown:
		return waiting("NVOS submission outcome is unknown and will be retried: %s", cmErr.Message), nil
	case cmErr != nil && kind == componentmanager.ErrRejectedBeforeDispatch:
		var applied bool
		txErr := inTxn(ctx, hctx, func(tx *sql.Tx) (err error) {
			applied, err = recordDeviceRotationFailed(ctx, tx, bmcMac, rotationTypeNvos, targetVersion, expectedAttempt,
				"component-manager rejected the NVOS password request")
			return err
		})
		if txErr != nil {
			return rotationOutcome{}, txErr
		}
		if applied {
			return rotationOutcome{}, generic("switch %s: NVOS submission is not retryable without correction: %s", id, cmErr.Message)
		}
		return waiting("NVOS operation changed while recording failure"), nil
	}
	return rotationOutcome{}, generic("switch %s: NVOS submission could not be attempted: %s", id, err)
}

// retryStagedRotation is retry_staged_rotation.
func retryStagedRotation(ctx context.Context, id ID, bmcMac nettype.MAC, targetVersion, expectedAttempt int32, expectedJobID *string, hctx *HandlerContext) (rotationOutcome, error) {
	var (
		attempt int32
		applied bool
	)
	err := inTxn(ctx, hctx, func(tx *sql.Tx) (err error) {
		attempt, applied, err = recordDeviceRotationRetryStarted(ctx, tx, bmcMac, rotationTypeNvos, targetVersion, expectedAttempt, expectedJobID)
		return err
	})
	if err != nil {
		return rotationOutcome{}, err
	}
	if applied {
		return ensureStagedRotation(ctx, id, bmcMac, targetVersion, attempt, hctx)
	}
	return waiting("NVOS operation changed while retrying backend observation"), nil
}

// reconcileStagedRotation is reconcile_staged_rotation.
func reconcileStagedRotation(ctx context.Context, id ID, bmcMac nettype.MAC, operation *deviceRotationOperationState, hctx *HandlerContext) (rotationOutcome, error) {
	if operation.RotatingToVersion == nil {
		return rotationOutcome{}, generic("switch %s: staged NVOS operation has no target version", id)
	}
	targetVersion := *operation.RotatingToVersion
	if operation.RotateLastErrorRedacted != nil {
		return waiting("%s", *operation.RotateLastErrorRedacted), nil
	}
	if operation.RotateJobID == nil {
		return retryStagedRotation(ctx, id, bmcMac, targetVersion, operation.RotateAttempts, nil, hctx)
	}
	jobID := *operation.RotateJobID
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return waiting("component manager is unavailable while polling NVOS rotation"), nil
	}
	status, err := cm.GetSwitchPasswordRotationJobStatus(ctx, jobID)
	if err != nil {
		return waiting("NVOS job %s could not be observed and remains attached: %s", jobID, err), nil
	}
	switch status {
	case componentmanager.PasswordRotationPending:
		return waiting("NVOS job %s is still in progress", jobID), nil
	case componentmanager.PasswordRotationCompleted:
		return completeStagedRotation(ctx, id, bmcMac, targetVersion, operation.RotateAttempts, jobID, hctx)
	}
	// Failed, NotFound, Unknown
	return retryStagedRotation(ctx, id, bmcMac, targetVersion, operation.RotateAttempts, &jobID, hctx)
}

// stageRotation is stage_rotation.
func stageRotation(ctx context.Context, id ID, bmcMac nettype.MAC, targetVersion int32, hctx *HandlerContext) (rotationOutcome, error) {
	if _, err := rotationInputs(ctx, id, targetVersion, hctx.Services.DB, hctx.Services.Credentials); err != nil {
		return rotationOutcome{}, err
	}
	var (
		attempt int32
		applied bool
	)
	err := inTxn(ctx, hctx, func(tx *sql.Tx) (err error) {
		attempt, applied, err = recordDeviceRotationStarted(ctx, tx, bmcMac, rotationTypeNvos, targetVersion)
		return err
	})
	if err != nil {
		return rotationOutcome{}, err
	}
	if applied {
		return ensureStagedRotation(ctx, id, bmcMac, targetVersion, attempt, hctx)
	}
	return waiting("NVOS rotation could not be claimed because target or device state changed"), nil
}

// hasNvosAdminCredential is has_nvos_admin_credential.
func hasNvosAdminCredential(ctx context.Context, id ID, bmcMac nettype.MAC, confirmedVersion *int32, hctx *HandlerContext) (bool, error) {
	current, err := hctx.Services.Credentials.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac})
	if err != nil {
		return false, generic("switch %s: failed to read NVOS credentials for BMC MAC %s: %s", id, bmcMac, err)
	}
	if current == nil || current.Username == "" || current.Password == "" {
		return false, nil
	}
	if confirmedVersion == nil {
		return true, nil
	}
	confirmed, err := readNvosSiteCredentials(ctx, id, *confirmedVersion, hctx.Services.Credentials)
	if err != nil {
		return false, err
	}
	if confirmed == nil {
		return false, nil
	}
	return current.Password == confirmed.Password, nil
}

// needsNvosPasswordReconciliation is needs_nvos_password_reconciliation:
// whether Ready should schedule a reconciliation pass.
func needsNvosPasswordReconciliation(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (bool, error) {
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return false, nil
	}
	if !cm.SupportsPasswordRotation() {
		return false, nil
	}
	if state.BmcMacAddress == nil {
		return false, nil
	}
	bmcMac := *state.BmcMacAddress
	db := hctx.Services.DB
	targetVersion, found, err := currentTargetVersion(ctx, db, rotationTypeNvos)
	if err != nil {
		return false, dbErr(err)
	}
	if !found {
		return false, nil
	}
	operation, err := findDeviceRotationOperationState(ctx, db, rotationTypeNvos, bmcMac)
	if err != nil {
		return false, dbErr(err)
	}
	if operation != nil {
		if operation.RotateLastErrorRedacted != nil && operation.RotateJobID == nil {
			if operation.RotatingToVersion != nil && *operation.RotatingToVersion < targetVersion {
				return true, nil
			}
			has, err := hasNvosAdminCredential(ctx, id, bmcMac, nil, hctx)
			return !has, err
		}
		if operation.RotatingToVersion != nil {
			return true, nil
		}
		if operation.CurrentVersion == nil {
			return true, nil
		}
		if *operation.CurrentVersion < targetVersion {
			return true, nil
		}
		has, err := hasNvosAdminCredential(ctx, id, bmcMac, operation.CurrentVersion, hctx)
		return !has, err
	}

	// Avoid cycling switches that have no known credential source.
	has, err := hasNvosAdminCredential(ctx, id, bmcMac, nil, hctx)
	if err != nil {
		return false, err
	}
	if has {
		return true, nil
	}
	expected, err := componentmanager.FindExpectedSwitchByBmcMac(ctx, db, bmcMac)
	if err != nil {
		return false, dbErr(err)
	}
	if expected == nil {
		return false, nil
	}
	pair, err := expectedNvosCredentialPair(expected.NvosUsername, expected.NvosPassword)
	return !(err == nil && pair == nil), nil
}

// reconcileNvosPasswordRotation is reconcile_nvos_password_rotation.
func reconcileNvosPasswordRotation(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (rotationOutcome, error) {
	// Component-manager availability and password-rotation support are
	// rollout gates: disabled rotation is a no-op.
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return rotationOutcome{kind: rotationUpToDate}, nil
	}
	if !cm.SupportsPasswordRotation() {
		return rotationOutcome{kind: rotationUpToDate}, nil
	}
	db := hctx.Services.DB
	targetVersion, found, err := currentTargetVersion(ctx, db, rotationTypeNvos)
	if err != nil {
		return rotationOutcome{}, dbErr(err)
	}
	if !found {
		return rotationOutcome{kind: rotationUpToDate}, nil
	}
	if state.BmcMacAddress == nil {
		return rotationOutcome{kind: rotationCredentialError, text: "No BMC MAC address on switch"}, nil
	}
	bmcMac := *state.BmcMacAddress

	status, err := ensureNvosAdminCredentials(ctx, id, bmcMac, hctx)
	if err != nil {
		return rotationOutcome{}, err
	}
	switch status.kind {
	case "skip":
		return rotationOutcome{kind: rotationUpToDate}, nil
	case "error":
		return rotationOutcome{kind: rotationCredentialError, text: status.cause}, nil
	}

	operation, err := findDeviceRotationOperationState(ctx, db, rotationTypeNvos, bmcMac)
	if err != nil {
		return rotationOutcome{}, dbErr(err)
	}
	if operation != nil && operation.RotatingToVersion != nil {
		if operation.RotateLastErrorRedacted != nil && operation.RotateJobID == nil && *operation.RotatingToVersion < targetVersion {
			return stageRotation(ctx, id, bmcMac, targetVersion, hctx)
		}
		return reconcileStagedRotation(ctx, id, bmcMac, operation, hctx)
	}
	if operation != nil && operation.CurrentVersion != nil && *operation.CurrentVersion >= targetVersion {
		return rotationOutcome{kind: rotationUpToDate}, nil
	}
	return stageRotation(ctx, id, bmcMac, targetVersion, hctx)
}
