package switchcontroller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// pollOutcome is ConfigureSwitchCertificatePollOutcome and
// DisableSwitchMtlsPollOutcome.
type pollOutcome struct {
	completed bool
	failed    bool
	cause     string
}

// switchMtlsServicesFor is certificate.rs::switch_mtls_services_for.
func switchMtlsServicesFor(state *Switch, hctx *HandlerContext) []int32 {
	// Rack maintenance binds cluster applications after RMS selects the primary.
	primaryOnly := map[int32]bool{
		int32(componentmanager.SwitchMtlsScaleUpFabricManager):   true,
		int32(componentmanager.SwitchMtlsScaleUpFabricTelemetry): true,
	}
	var out []int32
	for _, service := range hctx.Services.SwitchMtlsServices {
		if state.IsPrimary || !primaryOnly[service] {
			out = append(out, service)
		}
	}
	return out
}

// startConfigureSwitchCertificate is
// certificate.rs::start_configure_switch_certificate in
// ConfigureSwitchCertificateMode::BringUp with no domain name, the form
// Configuring uses. early is set for EarlyTransition, otherwise jobID for
// JobStarted. The Reconfigure mode belongs to Maintenance, which is not
// ported.
func startConfigureSwitchCertificate(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (early *Outcome, jobID string, err error) {
	rotate := func() *Outcome {
		o := statecontroller.Transition(configuringState(ConfiguringRotateOsPassword, JobState{}))
		return &o
	}
	toError := func(cause string) *Outcome {
		o := statecontroller.Transition(errorState(cause))
		return &o
	}
	if state.RackID == nil {
		slog.Info("Switch: no rack association, skipping certificate configuration", "switch_id", id.String())
		return rotate(), "", nil
	}
	services := switchMtlsServicesFor(state, hctx)
	if len(services) == 0 {
		slog.Info("No certificate services to configure", "switch_id", id.String())
		return rotate(), "", nil
	}
	cm := hctx.Services.ComponentManager
	if cm == nil {
		slog.Info("Switch: component manager is not configured, skipping certificate configuration", "switch_id", id.String())
		return rotate(), "", nil
	}
	if state.BmcMacAddress == nil {
		return toError("No BMC MAC address on switch"), "", nil
	}
	endpoint, err := resolveSwitchEndpoint(ctx, id, hctx.Services.DB, hctx.Services.Credentials)
	if err != nil {
		return toError(fmt.Sprintf("Switch %s: cannot resolve switch endpoint for certificate configuration: %s", id, errText(err))), "", nil
	}
	jobID, err = cm.ConfigureSwitchCertificate(ctx, endpoint, nil, services)
	if err != nil {
		return nil, "", generic("switch %s: failed to start switch certificate configuration: %s", id, err)
	}
	slog.Info("Switch: started switch certificate configuration", "job_id", jobID, "mode", "BringUp", "switch_id", id.String())
	return nil, jobID, nil
}

// pollConfigureSwitchCertificateJob is
// certificate.rs::poll_configure_switch_certificate_job.
func pollConfigureSwitchCertificateJob(ctx context.Context, id ID, hctx *HandlerContext, jobID string) (pollOutcome, error) {
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return pollOutcome{failed: true, cause: "component manager is not configured while waiting for switch certificate job"}, nil
	}
	status, err := cm.GetConfigureSwitchCertificateJobStatus(ctx, jobID)
	if err != nil {
		if kind, ok := componentmanager.KindOf(err); ok && kind == componentmanager.ErrNotFound {
			return pollOutcome{failed: true, cause: err.Error()}, nil
		}
		return pollOutcome{}, generic("switch %s: failed to get switch certificate job status for %s: %s", id, jobID, err)
	}
	switch status.State {
	case componentmanager.CertificateCompleted:
		return pollOutcome{completed: true}, nil
	case componentmanager.CertificateFailed:
		cause := "switch certificate configuration failed"
		if status.Error != nil {
			cause = *status.Error
		}
		return pollOutcome{failed: true, cause: cause}, nil
	}
	return pollOutcome{}, nil
}

// startDisableSwitchMtls is certificate.rs::start_disable_switch_mtls.
// skipped is Skipped, early is EarlyTransition, otherwise jobID is
// JobStarted.
func startDisableSwitchMtls(ctx context.Context, id ID, state *Switch, hctx *HandlerContext) (skipped bool, early *Outcome, jobID string, err error) {
	services := switchMtlsServicesFor(state, hctx)
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return true, nil, "", nil
	}
	if state.RackID == nil || len(services) == 0 {
		return true, nil, "", nil
	}
	toError := func(cause string) *Outcome {
		o := statecontroller.Transition(errorState(cause))
		return &o
	}
	if state.BmcMacAddress == nil {
		return false, toError("No BMC MAC address on switch"), "", nil
	}
	endpoint, err := resolveSwitchEndpoint(ctx, id, hctx.Services.DB, hctx.Services.Credentials)
	if err != nil {
		return false, toError(fmt.Sprintf("Switch %s: cannot resolve switch endpoint for disabling mTLS: %s", id, errText(err))), "", nil
	}
	jobID, err = cm.BatchDisableSwitchMtls(ctx, []componentmanager.SwitchEndpoint{endpoint}, services)
	if err == nil {
		slog.Info("Switch: started disabling existing mTLS bindings", "job_id", jobID, "switch_id", id.String())
		return false, nil, jobID, nil
	}
	kind, _ := componentmanager.KindOf(err)
	switch kind {
	case componentmanager.ErrUnsupported:
		slog.Warn("Switch: disabling existing mTLS bindings is unsupported, skipping", "switch_id", id.String(), "reason", err.(*componentmanager.Error).Message)
		return true, nil, "", nil
	case componentmanager.ErrOperationOutcomeUnknown:
		// The request may have reached the backend. Do not resubmit.
		return false, toError(fmt.Sprintf(
			"Switch %s: disabling existing mTLS bindings has an unknown outcome; certificate configuration was not attempted: %s", id, err)), "", nil
	}
	// Remaining errors occur before the backend accepts any work.
	return false, nil, "", generic("switch %s: failed to start disabling mTLS: %s", id, err)
}

// pollDisableSwitchMtlsJob is certificate.rs::poll_disable_switch_mtls_job.
func pollDisableSwitchMtlsJob(ctx context.Context, id ID, hctx *HandlerContext, jobID string) (pollOutcome, error) {
	cm := hctx.Services.ComponentManager
	if cm == nil {
		return pollOutcome{failed: true, cause: "component manager is not configured while waiting for switch mTLS-disable job"}, nil
	}
	status, err := cm.GetDisableSwitchMtlsJobStatus(ctx, jobID)
	if err != nil {
		if kind, ok := componentmanager.KindOf(err); ok {
			switch kind {
			case componentmanager.ErrNotFound, componentmanager.ErrOperationOutcomeUnknown, componentmanager.ErrUnsupported:
				return pollOutcome{failed: true, cause: err.Error()}, nil
			}
		}
		return pollOutcome{}, generic("switch %s: failed to get switch mTLS-disable job status for %s: %s", id, jobID, err)
	}
	switch status.State {
	case componentmanager.MtlsDisableCompleted:
		return pollOutcome{completed: true}, nil
	case componentmanager.MtlsDisableFailed:
		cause := "switch mTLS disable failed"
		if status.Error != nil {
			cause = *status.Error
		}
		return pollOutcome{failed: true, cause: cause}, nil
	}
	return pollOutcome{}, nil
}
