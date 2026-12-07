package switchcontroller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// nvosAdminCredentialStatus is configuring.rs::NvosAdminCredentialStatus.
type nvosAdminCredentialStatus struct {
	// kind is "available", "skip" or "error".
	kind  string
	cause string
}

var (
	credentialAvailable = nvosAdminCredentialStatus{kind: "available"}
	credentialSkip      = nvosAdminCredentialStatus{kind: "skip"}
)

func credentialError(cause string) nvosAdminCredentialStatus {
	return nvosAdminCredentialStatus{kind: "error", cause: cause}
}

// handleConfiguring is configuring.rs::handle_configuring.
func handleConfiguring(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	config := state.ControllerState.Value.Config
	switch config.Kind {
	case ConfiguringDisableMtls:
		// handle_disable_mtls
		if !config.Job.WaitForComplete {
			return handleDisableMtlsStart(ctx, id, state, hctx)
		}
		return handleDisableMtlsWaitForComplete(ctx, id, hctx, config.Job.JobID)
	case ConfiguringConfigureCertificate:
		// handle_configure_certificate
		if !config.Job.WaitForComplete {
			return handleConfigureCertificateStart(ctx, id, state, hctx)
		}
		return handleConfigureCertificateWaitForComplete(ctx, id, hctx, config.Job.JobID)
	case ConfiguringRotateOsPassword:
		return handleRotateOsPassword(ctx, id, state, hctx)
	}
	return Outcome{}, generic("unknown ConfiguringState %q", config.Kind)
}

// handleRotateOsPassword is configuring.rs::handle_rotate_os_password.
func handleRotateOsPassword(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	outcome, err := reconcileNvosPasswordRotation(ctx, id, state, hctx)
	if err != nil {
		return Outcome{}, err
	}
	switch outcome.kind {
	case rotationUpToDate:
		return statecontroller.Transition(State{Kind: StateFetchInfo}), nil
	case rotationWaiting:
		return statecontroller.Wait[State](outcome.text), nil
	}
	return statecontroller.Transition(errorState(outcome.text)), nil
}

// persistNvosAdminCredentials is configuring.rs::persist_nvos_admin_credentials:
// store the per-switch NVOS credential and verify both the writer and the
// effective read chain return it.
func persistNvosAdminCredentials(ctx context.Context, id ID, bmcMac nettype.MAC, credentials secrets.Credentials, hctx *HandlerContext) error {
	key := secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac}
	manager := hctx.Services.Credentials

	if err := manager.SetCredentials(ctx, key, credentials); err != nil {
		return generic("switch %s: failed to persist NVOS credentials: %s", id, err)
	}
	persisted, err := manager.GetCredentialsFromWriter(ctx, key)
	if err != nil {
		return generic("switch %s: failed to read back NVOS credentials: %s", id, err)
	}
	if persisted == nil || *persisted != credentials {
		return generic("switch %s: NVOS credential writer readback did not match", id)
	}
	effective, err := manager.GetCredentials(ctx, key)
	if err != nil {
		return generic("switch %s: failed to read effective NVOS credentials: %s", id, err)
	}
	if effective == nil || *effective != credentials {
		return generic("switch %s: NVOS credential is shadowed in the effective read chain", id)
	}
	return nil
}

// ensureNvosAdminCredentials is configuring.rs::ensure_nvos_admin_credentials.
func ensureNvosAdminCredentials(ctx context.Context, id ID, bmcMac nettype.MAC, hctx *HandlerContext) (nvosAdminCredentialStatus, error) {
	key := secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac}
	manager := hctx.Services.Credentials
	db := hctx.Services.DB

	existing, err := manager.GetCredentials(ctx, key)
	if err != nil {
		return nvosAdminCredentialStatus{}, generic("switch %s: failed to read NVOS credentials from credential store: %s", id, err)
	}
	expected, err := componentmanager.FindExpectedSwitchByBmcMac(ctx, db, bmcMac)
	if err != nil {
		return nvosAdminCredentialStatus{}, dbErr(err)
	}
	operation, err := findDeviceRotationOperationState(ctx, db, rotationTypeNvos, bmcMac)
	if err != nil {
		return nvosAdminCredentialStatus{}, dbErr(err)
	}

	if operation != nil && operation.RotatingToVersion != nil {
		stagedVersion := *operation.RotatingToVersion
		var existingPassword *string
		if existing != nil && existing.Username != "" && existing.Password != "" {
			existingPassword = &existing.Password
		}

		if operation.CurrentVersion == nil {
			if existingPassword != nil {
				return credentialAvailable, nil
			}
			return credentialError("Staged NVOS rotation has no valid current per-switch credential"), nil
		}

		if existingPassword != nil {
			staged, err := readNvosSiteCredentials(ctx, id, stagedVersion, manager)
			if err != nil {
				return nvosAdminCredentialStatus{}, err
			}
			if staged != nil && *existingPassword == staged.Password {
				return credentialAvailable, nil
			}
		}
	}

	if expected == nil {
		return credentialError(fmt.Sprintf("No expected switch found for BMC MAC %s", bmcMac)), nil
	}

	expectedCredentials, err := expectedNvosCredentialPair(expected.NvosUsername, expected.NvosPassword)
	if err != nil {
		return credentialError(err.Error()), nil
	}

	var (
		credentials secrets.Credentials
		source      string
	)
	if operation != nil && operation.CurrentVersion != nil {
		currentVersion := *operation.CurrentVersion
		versioned, err := readNvosSiteCredentials(ctx, id, currentVersion, manager)
		if err != nil {
			return nvosAdminCredentialStatus{}, err
		}
		if versioned == nil {
			return nvosAdminCredentialStatus{}, generic("switch %s: confirmed NVOS credential version %d is missing", id, currentVersion)
		}
		if versioned.Password == "" {
			return credentialError(fmt.Sprintf("Confirmed NVOS credential version %d has an empty password", currentVersion)), nil
		}
		var username string
		if existing != nil && existing.Username != "" {
			username = existing.Username
		} else {
			if expectedCredentials == nil {
				return credentialError(fmt.Sprintf(
					"Cannot restore confirmed NVOS credential version %d without an expected-switch username", currentVersion)), nil
			}
			username = expectedCredentials.Username
		}
		credentials = secrets.Credentials{Username: username, Password: versioned.Password}
		source = "confirmed rotation version"
	} else {
		if expectedCredentials == nil {
			if existing == nil {
				slog.Info("Switch: no NVOS credentials in credential store or expected switch; skipping",
					"switch_id", id.String(), "bmc_mac_address", bmcMac.String())
				return credentialSkip, nil
			}
			if err := persistNvosAdminCredentials(ctx, id, bmcMac, *existing, hctx); err != nil {
				return nvosAdminCredentialStatus{}, err
			}
			return credentialAvailable, nil
		}
		credentials = *expectedCredentials
		source = "expected switch"
	}

	if err := persistNvosAdminCredentials(ctx, id, bmcMac, credentials, hctx); err != nil {
		return nvosAdminCredentialStatus{}, err
	}
	slog.Info("Switch: restored NVOS admin credentials", "switch_id", id.String(), "bmc_mac_address", bmcMac.String(), "source", source)
	return credentialAvailable, nil
}

// configureCertificateStart is configuring.rs::configure_certificate_start.
func configureCertificateStart() State {
	return configuringState(ConfiguringConfigureCertificate, JobState{})
}

// handleDisableMtlsStart is configuring.rs::handle_disable_mtls_start.
func handleDisableMtlsStart(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	if outcome, err := ensureCertificateOperationCredentials(ctx, id, state, hctx); err != nil || outcome != nil {
		if err != nil {
			return Outcome{}, err
		}
		return *outcome, nil
	}
	skipped, early, jobID, err := startDisableSwitchMtls(ctx, id, state, hctx)
	switch {
	case err != nil:
		return Outcome{}, err
	case skipped:
		return statecontroller.Transition(configureCertificateStart()), nil
	case early != nil:
		return *early, nil
	}
	return statecontroller.Transition(configuringState(ConfiguringDisableMtls, JobState{WaitForComplete: true, JobID: jobID})), nil
}

// handleDisableMtlsWaitForComplete is
// configuring.rs::handle_disable_mtls_wait_for_complete.
func handleDisableMtlsWaitForComplete(ctx context.Context, id ID, hctx *HandlerContext, jobID string) (Outcome, error) {
	poll, err := pollDisableSwitchMtlsJob(ctx, id, hctx, jobID)
	switch {
	case err != nil:
		return Outcome{}, err
	case poll.completed:
		slog.Info("Switch: existing mTLS bindings disabled", "job_id", jobID, "switch_id", id.String())
		return statecontroller.Transition(configureCertificateStart()), nil
	case poll.failed:
		return statecontroller.Transition(errorState(fmt.Sprintf(
			"Switch %s: disabling existing mTLS bindings failed; certificate configuration was not attempted: %s", id, poll.cause))), nil
	}
	return statecontroller.Wait[State](fmt.Sprintf("switch mTLS-disable job %s in progress", jobID)), nil
}

// ensureCertificateOperationCredentials is
// configuring.rs::ensure_certificate_operation_credentials. A non-nil
// outcome is the wait the operation must return.
func ensureCertificateOperationCredentials(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (*Outcome, error) {
	if state.RackID != nil && hctx.Services.ComponentManager != nil && state.BmcMacAddress != nil {
		bmcMac := *state.BmcMacAddress
		existing, err := hctx.Services.Credentials.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac})
		if err != nil {
			return nil, generic("switch %s: failed to read NVOS credentials from credential store: %s", id, err)
		}
		if existing == nil {
			status, err := ensureNvosAdminCredentials(ctx, id, bmcMac, hctx)
			if err != nil {
				return nil, err
			}
			switch status.kind {
			case "skip":
				o := statecontroller.Wait[State](fmt.Sprintf("switch %s: waiting for NVOS admin credentials", id))
				return &o, nil
			case "error":
				o := statecontroller.Wait[State](fmt.Sprintf("switch %s: waiting for valid NVOS admin credentials: %s", id, status.cause))
				return &o, nil
			}
		}
	}
	return nil, nil
}

// handleConfigureCertificateStart is
// configuring.rs::handle_configure_certificate_start.
func handleConfigureCertificateStart(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (Outcome, error) {
	if outcome, err := ensureCertificateOperationCredentials(ctx, id, state, hctx); err != nil || outcome != nil {
		if err != nil {
			return Outcome{}, err
		}
		return *outcome, nil
	}
	early, jobID, err := startConfigureSwitchCertificate(ctx, id, state, hctx)
	switch {
	case err != nil:
		return Outcome{}, err
	case early != nil:
		return *early, nil
	}
	return statecontroller.Transition(configuringState(ConfiguringConfigureCertificate, JobState{WaitForComplete: true, JobID: jobID})), nil
}

// handleConfigureCertificateWaitForComplete is
// configuring.rs::handle_configure_certificate_wait_for_complete.
func handleConfigureCertificateWaitForComplete(ctx context.Context, id ID, hctx *HandlerContext, jobID string) (Outcome, error) {
	poll, err := pollConfigureSwitchCertificateJob(ctx, id, hctx, jobID)
	switch {
	case err != nil:
		return Outcome{}, err
	case poll.completed:
		slog.Info("Switch: switch certificate configuration completed", "job_id", jobID, "switch_id", id.String())
		return statecontroller.Transition(configuringState(ConfiguringRotateOsPassword, JobState{})), nil
	case poll.failed:
		return statecontroller.Transition(errorState(fmt.Sprintf(
			"Switch %s: certificate configuration failed; mTLS restoration is incomplete: %s", id, poll.cause))), nil
	}
	return statecontroller.Wait[State](fmt.Sprintf("switch certificate job %s in progress", jobID)), nil
}

// expectedNvosCredentialPair is
// nvos_password_rotation.rs::expected_nvos_credential_pair: nil, nil when
// neither field is set; an error for a partial or empty pair.
func expectedNvosCredentialPair(username, password *string) (*secrets.Credentials, error) {
	switch {
	case username == nil && password == nil:
		return nil, nil
	case username != nil && password != nil && *username == "":
		return nil, errors.New("Expected switch nvos_username must not be empty")
	case username != nil && password != nil && *password == "":
		return nil, errors.New("Expected switch nvos_password must not be empty")
	case username != nil && password != nil:
		return &secrets.Credentials{Username: *username, Password: *password}, nil
	}
	return nil, errors.New("Expected switch nvos_username and nvos_password must be set together")
}
