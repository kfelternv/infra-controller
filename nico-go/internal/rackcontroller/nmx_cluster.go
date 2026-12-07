package rackcontroller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// This file ports the ConfigureNmxCluster states of maintenance.rs
// (maintenance.rs:1791-2598): the switch certificate job, the RMS v2
// ConfigureScaleUpFabricManager job, the verification of the primary switch
// RMS selected, and the primary switch's telemetry certificate.

// componentManagerErrorKind is the variant of a ComponentManagerError; ok is
// false for any other error.
func componentManagerErrorKind(err error) (*componentmanager.Error, bool) {
	var cmErr *componentmanager.Error
	if errors.As(err, &cmErr) {
		return cmErr, true
	}
	return nil, false
}

func isComponentManagerError(err error, kind componentmanager.ErrorKind) bool {
	cmErr, ok := componentManagerErrorKind(err)
	return ok && cmErr.Kind == kind
}

// credentialManager is `ctx.services.credential_manager`. Core always has
// one; a Services without it cannot run ConfigureNmxCluster.
func credentialManager(hctx *HandlerContext) (secrets.CredentialManager, error) {
	if hctx.Services.Credentials == nil {
		return nil, statecontroller.GenericError(errors.New(
			"rack controller Services.Credentials is not set; ConfigureNmxCluster needs the credential manager"))
	}
	return hctx.Services.Credentials, nil
}

// rackProfileLabel is the `rack_profile_label` of the NMX functions: the
// profile id, or "<none>".
func rackProfileLabel(rackProfileID *string) string {
	if rackProfileID == nil {
		return "<none>"
	}
	return *rackProfileID
}

// switchMtlsServicesAsI32 is config::switch_mtls_services_as_i32.
func switchMtlsServicesAsI32(services ...componentmanager.SwitchMtlsService) []int32 {
	out := make([]int32, len(services))
	for i, s := range services {
		out[i] = int32(s)
	}
	return out
}

func containsInt32(values []int32, v int32) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

// certificateFailureForState converts the component manager's
// SwitchCertificateFailure to the one RackState::Error stores (the same
// model type in Core).
func certificateFailureForState(failure *componentmanager.SwitchCertificateFailure) *SwitchCertificateFailure {
	if failure == nil {
		return nil
	}
	out := &SwitchCertificateFailure{JobID: failure.JobID, NodeFailures: []SwitchCertificateNodeFailure{}}
	for _, node := range failure.NodeFailures {
		out.NodeFailures = append(out.NodeFailures, SwitchCertificateNodeFailure{
			NodeID: node.NodeID, JobID: node.JobID, ErrorCode: node.ErrorCode, Message: node.Message,
		})
	}
	return out
}

// transitionRackToSwitchCertificateError is
// transition_rack_to_switch_certificate_error (maintenance.rs:1364).
func transitionRackToSwitchCertificateError(ctx context.Context, rackID ID, state *Rack, cause string, failure *componentmanager.SwitchCertificateFailure, hctx *HandlerContext) (Outcome, error) {
	slog.Warn("Rack certificate configuration failed", "rack_id", rackID, "cause", cause)
	outcome := statecontroller.Transition[State](StateError{
		Cause:              cause,
		CertificateFailure: certificateFailureForState(failure),
		RecoveryPolicy:     RecoveryMaintenanceRequestRequired,
	})
	return clearMaintenanceRequestedOnError(ctx, rackID, state, outcome, hctx)
}

// validateCompleteNmxFabricInventory is validate_complete_nmx_fabric_inventory
// (maintenance.rs:1791). ok false carries the cause.
func validateCompleteNmxFabricInventory(inventory rackSwitchFirmwareInventory) (cause string, ok bool) {
	resolved := map[string]struct{}{}
	for _, s := range inventory.Switches {
		resolved[s.NodeID] = struct{}{}
	}
	var missing []string
	for _, id := range inventory.SwitchIDs {
		if _, found := resolved[id]; !found {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return "", true
	}
	return fmt.Sprintf("missing endpoint info for switches: %s", strings.Join(missing, ", ")), false
}

// loadNmxFabricInventory is load_nmx_fabric_inventory (maintenance.rs:1823):
// the complete rack switch set the RMS v2 fabric contract needs.
func loadNmxFabricInventory(ctx context.Context, rackID ID, operation string, hctx *HandlerContext) (rackSwitchFirmwareInventory, error) {
	credentials, err := credentialManager(hctx)
	if err != nil {
		return rackSwitchFirmwareInventory{}, err
	}
	inventory, err := loadRackSwitchFirmwareInventory(ctx, hctx.Services.DB, credentials, rackID)
	if err != nil {
		return rackSwitchFirmwareInventory{}, statecontroller.GenericError(fmt.Errorf(
			"failed to load rack switch firmware inventory for %s: %s", operation, err))
	}
	if cause, ok := validateCompleteNmxFabricInventory(inventory); !ok {
		return rackSwitchFirmwareInventory{}, statecontroller.GenericError(fmt.Errorf(
			"failed to load complete rack switch inventory for %s: %s", operation, cause))
	}
	return inventory, nil
}

// loadNmxCertificateEndpoints is load_nmx_certificate_endpoints
// (maintenance.rs:1864): the NVOS-only endpoint of each rack switch, or of
// targetSwitchID alone when it is set.
//
// A non-nil error is Core's CertificateEndpointLoadError::Retry; a non-empty
// invalid is CertificateEndpointLoadError::Invalid.
func loadNmxCertificateEndpoints(ctx context.Context, hctx *HandlerContext, rackID ID, targetSwitchID *string) (endpoints []componentmanager.SwitchCertificateEndpoint, invalid string, err error) {
	credentials, err := credentialManager(hctx)
	if err != nil {
		return nil, "", err
	}
	rows, err := findSwitchCertificateEndpointCandidatesByRackID(ctx, hctx.Services.DB, rackID)
	if err != nil {
		return nil, "", dbErr(err)
	}

	// rows.chunk_by(switch_id): consecutive rows of one switch.
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && rows[end].SwitchID == rows[start].SwitchID {
			end++
		}
		switchRows := rows[start:end]
		start = end
		firstRow := switchRows[0]

		if targetSwitchID != nil && firstRow.SwitchID != *targetSwitchID {
			continue
		}

		if firstRow.BmcMac == nil {
			return nil, fmt.Sprintf(
				"switch %s is missing its persisted BMC MAC identity for ConfigureSwitchCertificate", firstRow.SwitchID), nil
		}
		bmcMac := *firstRow.BmcMac

		var candidate *switchCertificateEndpointCandidateRow
		for i := range switchRows {
			if switchRows[i].NvosMac != nil && switchRows[i].NvosIP != nil {
				candidate = &switchRows[i]
				break
			}
		}
		if candidate == nil {
			return nil, fmt.Sprintf(
				"switch %s has no usable NVOS endpoint for ConfigureSwitchCertificate", firstRow.SwitchID), nil
		}

		nvosCredentials, err := credentials.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac})
		if err != nil {
			return nil, "", statecontroller.GenericError(fmt.Errorf(
				"failed to load NVOS credentials for switch %s: %s", firstRow.SwitchID, err))
		}
		if nvosCredentials == nil {
			return nil, fmt.Sprintf(
				"switch %s is missing NVOS credentials for ConfigureSwitchCertificate", firstRow.SwitchID), nil
		}

		endpoints = append(endpoints, componentmanager.SwitchCertificateEndpoint{
			BmcMac:          bmcMac,
			NvosIP:          *candidate.NvosIP,
			NvosMac:         *candidate.NvosMac,
			NvosCredentials: *nvosCredentials,
			NvosHostName:    candidate.NvosHostname,
		})
	}

	return endpoints, "", nil
}

// startConfigureNmxCluster is start_configure_nmx_cluster
// (maintenance.rs:1938): validate the NMX-C prerequisites and submit the
// switch certificates.
func startConfigureNmxCluster(ctx context.Context, id ID, state *Rack, hctx *HandlerContext, rackProfileID *string, scope *MaintenanceScope) (Outcome, error) {
	if !scope.isFullRack() && len(scope.SwitchIDs) == 0 {
		return skipConfigureNmxClusterOutcome(id, "maintenance scope contains no switches"), nil
	}

	componentManager := hctx.Services.ComponentManager
	if componentManager == nil {
		return transitionToRackError(ctx, id, state, "component manager not configured", hctx)
	}

	endpoints, invalid, err := loadNmxCertificateEndpoints(ctx, hctx, id, nil)
	if err != nil {
		return Outcome{}, err
	}
	if invalid != "" {
		return transitionToRackError(ctx, id, state, invalid, hctx)
	}

	if len(endpoints) == 0 {
		return skipConfigureNmxClusterOutcome(id, "rack has no switches in inventory"), nil
	}

	profileLabel := rackProfileLabel(rackProfileID)
	profile := resolveProfile(id, rackProfileID, hctx)
	if profile == nil {
		return transitionToRackError(ctx, id, state,
			"rack profile is missing or unknown; cannot configure switch certificates", hctx)
	}
	if profile.RackHardwareTopology == nil {
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"rack profile '%s' does not define rack_hardware_topology", profileLabel), hctx)
	}

	services := switchMtlsServicesAsI32(componentmanager.SwitchMtlsNvueAPI)
	for _, configured := range hctx.Services.SwitchMtlsServices {
		if configured == componentmanager.SwitchMtlsScaleUpFabricTelemetryInterface {
			services = append(services, switchMtlsServicesAsI32(componentmanager.SwitchMtlsScaleUpFabricTelemetryInterface)...)
			break
		}
	}

	jobID, err := componentManager.BatchConfigureSwitchCertificate(ctx, endpoints, nil, services)
	if err != nil {
		cmErr, _ := componentManagerErrorKind(err)
		switch {
		case cmErr != nil && cmErr.Kind == componentmanager.ErrRejectedBeforeDispatch:
			return Outcome{}, statecontroller.GenericError(fmt.Errorf(
				"unable to prepare rack switch certificate configuration: %s", cmErr.Message))
		case cmErr != nil && cmErr.Kind == componentmanager.ErrSwitchCertificateSubmission:
			return transitionRackToSwitchCertificateError(ctx, id, state,
				switchCertificateSubmissionCause(cmErr), cmErr.Failure, hctx)
		}
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"Unable to submit rack switch certificate configuration: %s", err), hctx)
	}

	return statecontroller.Transition(maintenance(MaintenanceState{
		Kind:                MaintenanceConfigureNmxCluster,
		ConfigureNmxCluster: ConfigureNmxClusterState{Kind: NmxWaitForSwitchCertificateJob, JobID: jobID},
	})), nil
}

// switchCertificateSubmissionCause is the cause text both certificate
// submissions give a ComponentManagerError::SwitchCertificateSubmission
// (maintenance.rs:2020, maintenance.rs:2176).
func switchCertificateSubmissionCause(cmErr *componentmanager.Error) string {
	jobID := "unavailable"
	if cmErr.Failure != nil && cmErr.Failure.JobID != nil {
		jobID = *cmErr.Failure.JobID
	}
	return fmt.Sprintf("switch certificate submission failed: %s; RMS job ID: %s", cmErr.Summary, jobID)
}

// switchCertificateJobCompletion is SwitchCertificateJobCompletion
// (maintenance.rs:2054).
type switchCertificateJobCompletion int

const (
	completionSubmitScaleUpFabricManager switchCertificateJobCompletion = iota
	completionCompleteMaintenanceActivity
)

// waitForSwitchCertificateJob is wait_for_switch_certificate_job
// (maintenance.rs:2065).
func waitForSwitchCertificateJob(ctx context.Context, id ID, state *Rack, hctx *HandlerContext, rackProfileID *string, scope *MaintenanceScope, jobID string, completion switchCertificateJobCompletion) (Outcome, error) {
	componentManager := hctx.Services.ComponentManager
	if componentManager == nil {
		return statecontroller.Wait[State](fmt.Sprintf(
			"Unable to poll switch certificate job %s: component manager not configured", jobID)), nil
	}

	status, err := componentManager.GetConfigureSwitchCertificateJobStatus(ctx, jobID)
	if err != nil {
		if isComponentManagerError(err, componentmanager.ErrNotFound) {
			return transitionToRackError(ctx, id, state, err.Error(), hctx)
		}
		slog.Warn("Unable to poll rack switch certificate configuration; retrying",
			"rack_id", id, "job_id", jobID, "error", err)
		return statecontroller.Wait[State](fmt.Sprintf(
			"Unable to poll switch certificate job %s: %s", jobID, err)), nil
	}

	switch status.State {
	case componentmanager.CertificateStarted, componentmanager.CertificateInProgress:
		return statecontroller.Wait[State](fmt.Sprintf(
			"Switch certificate job %s is %s", jobID, status.State)), nil
	case componentmanager.CertificateCompleted:
		if completion == completionSubmitScaleUpFabricManager {
			return configureScaleUpFabricManagerV2(ctx, id, state, hctx, rackProfileID, scope)
		}
		return statecontroller.Transition(maintenance(MaintenanceState{Kind: MaintenanceCompleted})), nil
	}
	// ConfigureSwitchCertificateState::Failed
	cause := fmt.Sprintf("Switch certificate job %s failed", jobID)
	if status.Error != nil {
		cause = fmt.Sprintf("Switch certificate job %s failed: %s", jobID, *status.Error)
	}
	return transitionRackToSwitchCertificateError(ctx, id, state, cause, status.Failure, hctx)
}

// startPrimarySwitchCertificateConfiguration is
// start_primary_switch_certificate_configuration (maintenance.rs:2131): bind
// the telemetry certificate of the primary switch RMS selected.
func startPrimarySwitchCertificateConfiguration(ctx context.Context, id ID, state *Rack, hctx *HandlerContext, componentManager componentmanager.RackManager, primarySwitchID string) (Outcome, error) {
	endpoints, invalid, err := loadNmxCertificateEndpoints(ctx, hctx, id, &primarySwitchID)
	if err != nil {
		return Outcome{}, err
	}
	if invalid != "" {
		return transitionToRackError(ctx, id, state, invalid, hctx)
	}

	if len(endpoints) == 0 {
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"RMS-selected primary switch %s has no certificate endpoint", primarySwitchID), hctx)
	}
	primaryEndpoint := endpoints[0]

	services := switchMtlsServicesAsI32(componentmanager.SwitchMtlsScaleUpFabricTelemetry)
	jobID, err := componentManager.BatchConfigureSwitchCertificate(ctx,
		[]componentmanager.SwitchCertificateEndpoint{primaryEndpoint}, nil, services)
	if err != nil {
		cmErr, _ := componentManagerErrorKind(err)
		switch {
		case cmErr != nil && cmErr.Kind == componentmanager.ErrRejectedBeforeDispatch:
			return Outcome{}, statecontroller.GenericError(fmt.Errorf(
				"unable to prepare primary switch certificate configuration: %s", cmErr.Message))
		case cmErr != nil && cmErr.Kind == componentmanager.ErrSwitchCertificateSubmission:
			return transitionRackToSwitchCertificateError(ctx, id, state,
				switchCertificateSubmissionCause(cmErr), cmErr.Failure, hctx)
		}
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"Unable to submit primary switch certificate configuration: %s", err), hctx)
	}

	slog.Info("Submitted primary switch telemetry certificate binding",
		"rack_id", id, "primary_switch_id", primarySwitchID, "job_id", jobID)

	return statecontroller.Transition(maintenance(MaintenanceState{
		Kind:                MaintenanceConfigureNmxCluster,
		ConfigureNmxCluster: ConfigureNmxClusterState{Kind: NmxWaitForPrimarySwitchCertificateJob, JobID: jobID},
	})), nil
}

// switchEndpointsFromInventory is the
// `switches.iter().map(switch_endpoint_from_firmware_device).collect()` of
// the v2 functions. ok false carries the first cause.
func switchEndpointsFromInventory(switches []firmwareUpgradeDeviceInfo) (endpoints []componentmanager.SwitchEndpoint, cause string, ok bool) {
	for _, device := range switches {
		endpoint, cause, ok := switchEndpointFromFirmwareDevice(device)
		if !ok {
			return nil, cause, false
		}
		endpoints = append(endpoints, endpoint)
	}
	return endpoints, "", true
}

// configureScaleUpFabricManagerV2 is configure_scale_up_fabric_manager_v2
// (maintenance.rs:2208): submit the rack's full switch inventory to RMS,
// which selects the primary.
func configureScaleUpFabricManagerV2(ctx context.Context, id ID, state *Rack, hctx *HandlerContext, rackProfileID *string, scope *MaintenanceScope) (Outcome, error) {
	if !scope.isFullRack() && len(scope.SwitchIDs) == 0 {
		return skipConfigureNmxClusterOutcome(id, "maintenance scope contains no switches"), nil
	}

	componentManager := hctx.Services.ComponentManager
	if componentManager == nil {
		return transitionToRackError(ctx, id, state, "component manager not configured", hctx)
	}

	inventory, err := loadNmxFabricInventory(ctx, id, "ConfigureScaleUpFabricManager", hctx)
	if err != nil {
		return Outcome{}, err
	}

	if len(inventory.Switches) == 0 {
		return skipConfigureNmxClusterOutcome(id, "rack has no switches in inventory"), nil
	}

	if cause, ok := validateSwitchInventoryForNmxCluster(inventory.Switches); !ok {
		return transitionToRackError(ctx, id, state, cause, hctx)
	}

	profileLabel := rackProfileLabel(rackProfileID)
	profile := resolveProfile(id, rackProfileID, hctx)
	if profile == nil {
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"rack profile '%s' is missing or unknown; cannot resolve rack_hardware_topology", profileLabel), hctx)
	}
	if profile.RackHardwareTopology == nil {
		return transitionToRackError(ctx, id, state, fmt.Sprintf(
			"rack profile '%s' does not define rack_hardware_topology", profileLabel), hctx)
	}
	topology := *profile.RackHardwareTopology

	endpoints, cause, ok := switchEndpointsFromInventory(inventory.Switches)
	if !ok {
		return transitionToRackError(ctx, id, state, cause, hctx)
	}

	slog.Info("Submitting RMS v2 NMX cluster configuration",
		"rack_id", id, "topology_type", topology, "switch_count", len(inventory.Switches))

	jobID, err := componentManager.ConfigureScaleUpFabricManager(ctx, endpoints, topology)
	if err != nil {
		if isComponentManagerError(err, componentmanager.ErrUnsupported) {
			return transitionToRackError(ctx, id, state, err.Error(), hctx)
		}
		// The desired-state RPC is idempotent, so any submission error keeps
		// this state retryable, including a lost response after RMS accepted
		// it.
		slog.Warn("Unable to submit RMS v2 NMX cluster configuration; retrying", "rack_id", id, "error", err)
		return statecontroller.Wait[State](fmt.Sprintf(
			"Unable to submit RMS v2 NMX cluster configuration: %s", err)), nil
	}

	slog.Info("V2 ConfigureScaleUpFabricManager submitted; waiting for RMS job",
		"rack_id", id, "topology_type", topology, "switch_count", len(inventory.Switches), "job_id", jobID)

	// The job id is persisted in the controller state before polling, so a
	// restart resumes the accepted RMS operation instead of submitting a new
	// one.
	return statecontroller.Transition(maintenance(MaintenanceState{
		Kind:                MaintenanceConfigureNmxCluster,
		ConfigureNmxCluster: ConfigureNmxClusterState{Kind: NmxWaitForScaleUpFabricManagerJob, JobID: jobID},
	})), nil
}

// waitForScaleUpFabricManagerJob is wait_for_scale_up_fabric_manager_job
// (maintenance.rs:2351).
func waitForScaleUpFabricManagerJob(ctx context.Context, id ID, state *Rack, hctx *HandlerContext, rackProfileID *string, scope *MaintenanceScope, jobID string) (Outcome, error) {
	componentManager := hctx.Services.ComponentManager
	if componentManager == nil {
		return transitionToRackError(ctx, id, state, "component manager not configured", hctx)
	}

	job, err := componentManager.GetScaleUpFabricManagerJobStatus(ctx, jobID)
	if err != nil {
		if isComponentManagerError(err, componentmanager.ErrUnsupported) {
			return transitionToRackError(ctx, id, state, err.Error(), hctx)
		}
		slog.Warn("Unable to poll RMS configuration job; retrying", "rack_id", id, "job_id", jobID, "error", err)
		return statecontroller.Wait[State](fmt.Sprintf(
			"Unable to poll ConfigureScaleUpFabricManager job %s: %s", jobID, err)), nil
	}

	if job == nil {
		slog.Warn("RMS has no state for the configuration job; resubmitting desired state",
			"rack_id", id, "job_id", jobID)
		return configureScaleUpFabricManagerV2(ctx, id, state, hctx, rackProfileID, scope)
	}

	// Job completion proves RMS reconciliation finished, but the observed
	// state is still read to find and persist the primary RMS selected.
	switch job.Kind {
	case componentmanager.FabricJobPending:
		return statecontroller.Wait[State](fmt.Sprintf(
			"ConfigureScaleUpFabricManager job %s is %s", jobID, job.Description)), nil
	case componentmanager.FabricJobCompleted:
		slog.Info("ConfigureScaleUpFabricManager job completed; verifying observed primary switch",
			"rack_id", id, "job_id", jobID)
		return verifyScaleUpFabricManagerV2(ctx, id, state, hctx, componentManager, rackProfileID)
	case componentmanager.FabricJobFailed:
		cause := fmt.Sprintf("ConfigureScaleUpFabricManager job %s failed", jobID)
		if job.Error != nil {
			cause = fmt.Sprintf("ConfigureScaleUpFabricManager job %s failed: %s", jobID, *job.Error)
		}
		return transitionToRackError(ctx, id, state, cause, hctx)
	}
	// ScaleUpFabricManagerJobStatus::Unknown
	return transitionToRackError(ctx, id, state, fmt.Sprintf(
		"ConfigureScaleUpFabricManager job %s returned invalid execution state %d", jobID, job.ExecutionState), hctx)
}

// verifyScaleUpFabricManagerV2 is verify_scale_up_fabric_manager_v2
// (maintenance.rs:2440): read the primary RMS selected and the per-switch
// Fabric Manager status, persist both, and bind the primary's telemetry
// certificate when that service is enabled.
func verifyScaleUpFabricManagerV2(ctx context.Context, id ID, state *Rack, hctx *HandlerContext, componentManager componentmanager.RackManager, rackProfileID *string) (Outcome, error) {
	inventory, err := loadNmxFabricInventory(ctx, id, "GetScaleUpFabricStatusV2", hctx)
	if err != nil {
		return Outcome{}, err
	}

	if len(inventory.Switches) == 0 {
		return skipConfigureNmxClusterOutcome(id, "rack has no switches in inventory"), nil
	}

	if cause, ok := validateSwitchInventoryForNmxCluster(inventory.Switches); !ok {
		return transitionToRackError(ctx, id, state, cause, hctx)
	}

	if resolveProfile(id, rackProfileID, hctx) == nil {
		return transitionToRackError(ctx, id, state,
			"rack profile is missing or unknown; cannot verify RMS ScaleUp Fabric status", hctx)
	}

	endpoints, cause, ok := switchEndpointsFromInventory(inventory.Switches)
	if !ok {
		return transitionToRackError(ctx, id, state, cause, hctx)
	}

	// RMS owns primary selection in V2: read the observed switch state.
	response, err := componentManager.GetScaleUpFabricStatus(ctx, endpoints)
	if err != nil {
		if isComponentManagerError(err, componentmanager.ErrUnsupported) {
			return transitionToRackError(ctx, id, state, err.Error(), hctx)
		}
		slog.Warn("Unable to verify RMS v2 primary switch; retrying", "rack_id", id, "error", err)
		return statecontroller.Wait[State](fmt.Sprintf("Unable to verify RMS v2 primary switch: %s", err)), nil
	}

	observedPrimary, cause, ok := observedPrimarySwitch(inventory.Switches, response)
	if !ok {
		slog.Warn("RMS v2 primary switch is not yet verifiable; retrying", "rack_id", id, "cause", cause)
		return statecontroller.Wait[State](cause), nil
	}

	// GetScaleUpFabricStatus identifies the primary; the per-switch Fabric
	// Manager status payload comes from the service status call.
	fabricManagerStatusResponse, err := componentManager.BatchGetScaleUpFabricServiceStatus(ctx, endpoints)
	if err != nil {
		if isComponentManagerError(err, componentmanager.ErrUnsupported) {
			return transitionToRackError(ctx, id, state, err.Error(), hctx)
		}
		cause := err.Error()
		slog.Warn("Unable to read RMS Fabric Manager status; retrying", "rack_id", id, "cause", cause)
		return statecontroller.Wait[State](cause), nil
	}

	tx, err := beginTxn(ctx, hctx)
	if err != nil {
		return Outcome{}, err
	}

	// The primary and the per-switch status are written in one transaction,
	// so no reader sees a new primary with stale Fabric Manager state.
	if cause, ok := persistFabricManagerStatuses(ctx, tx, id, inventory.Switches, fabricManagerStatusResponse); !ok {
		_ = tx.Rollback()
		return transitionToRackError(ctx, id, state, cause, hctx)
	}

	if cause, ok := persistPrimarySwitch(ctx, tx, id, observedPrimary); !ok {
		_ = tx.Rollback()
		return transitionToRackError(ctx, id, state, cause, hctx)
	}

	if !containsInt32(componentmanager.EffectiveSwitchMtlsServices(hctx.Services.SwitchMtlsServices),
		int32(componentmanager.SwitchMtlsScaleUpFabricTelemetry)) {
		return statecontroller.Transition(maintenance(MaintenanceState{Kind: MaintenanceCompleted})).WithTxn(tx), nil
	}

	if err := tx.Commit(); err != nil {
		return Outcome{}, statecontroller.TransactionError(err)
	}

	return startPrimarySwitchCertificateConfiguration(ctx, id, state, hctx, componentManager, observedPrimary)
}
