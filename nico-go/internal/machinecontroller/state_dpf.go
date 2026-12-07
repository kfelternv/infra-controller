package machinecontroller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// The DPF states of a DPU: crates/machine-controller/src/handler/dpf.rs.
//
// Ported for a host in DPUInit (and the DpuDiscoveringState hand-over):
// Provisioning, WaitingForReady, HandleReboot, DeviceReady and Unknown.
//
// Not ported, each an explicit error: the DPF states of a DPU under
// reprovisioning (DPUReprovision and Assigned/DPUReprovision are not ported
// states of this controller), DpfState::Reprovisioning
// (handle_dpf_reprovisioning) and the BF3 to GB200 deployment migration
// (handle_dpf_deployment_migration, park_for_deployment_migration).

// dpfError is dpf_error (handler/dpf.rs:98).
func dpfError(err error) *statecontroller.StateHandlerError {
	var she *statecontroller.StateHandlerError
	if errors.As(err, &she) {
		return she
	}
	return statecontroller.ExternalService(statecontroller.NewExternalServiceErrorWithSource(
		"dpf", "", err.Error(), "dpf_error", err))
}

// dpfBmcIP is bmc_ip (handler/dpf.rs:121).
func dpfBmcIP(machine *machinemodel.Machine) (netip.Addr, error) {
	ip := machine.Row.BmcInfo.IP
	if ip == nil {
		return netip.Addr{}, statecontroller.GenericError(fmt.Errorf("BMC IP is not set for machine %s", machine.ID))
	}
	return ip.Addr, nil
}

// dpfID is dpf_id (handler/dpf.rs:128).
func dpfID(machine *machinemodel.Machine) (string, error) {
	id, ok := machine.DpfID()
	if !ok {
		return "", statecontroller.InvalidState(fmt.Sprintf("BMC MAC is not set for machine %s", machine.ID))
	}
	return id, nil
}

// dpfAnyDpuReprovisionRequestHasStarted is
// any_dpu_reprovision_request_has_started (handler/dpf.rs:135).
func dpfAnyDpuReprovisionRequestHasStarted(snap *Snapshot) bool {
	for _, dpu := range snap.DpuSnapshots {
		if request := dpu.Row.ReprovisioningRequested; request != nil && request.StartedAt != nil {
			return true
		}
	}
	return false
}

// dpfDpuDeviceNames is dpu_device_names (handler/dpf.rs:229).
func dpfDpuDeviceNames(snap *Snapshot) ([]string, error) {
	names := make([]string, 0, len(snap.DpuSnapshots))
	for _, dpu := range snap.DpuSnapshots {
		id, err := dpfID(dpu)
		if err != nil {
			return nil, err
		}
		names = append(names, id)
	}
	return names, nil
}

// dpfStateDebug is the `{other:?}` of the InvalidState errors below.
func dpfStateDebug(state State) string {
	debug, err := machinemodel.DebugString(state)
	if err != nil {
		return machinemodel.Display(state)
	}
	return debug
}

// dpfIsReprovisionState reports the managed-host states whose DPF handling
// (ReprovisionState::DpfStates) is not ported.
func dpfIsReprovisionState(state State) bool {
	switch s := state.(type) {
	case machinemodel.ManagedHostStateDPUReprovision:
		return true
	case machinemodel.ManagedHostStateAssigned:
		_, ok := s.InstanceState.(machinemodel.InstanceStateDPUReprovision)
		return ok
	}
	return false
}

// dpfTransitionAllDpus is transition_all_dpus_to_dpf_state
// (handler/dpf.rs:239): every DPU moves to the DPF state, keeping the outer
// managed-host state.
func dpfTransitionAllDpus(next machinemodel.DpfState, snap *Snapshot) (State, error) {
	switch snap.ManagedState.(type) {
	case machinemodel.ManagedHostStateDPUInit, machinemodel.ManagedHostStateDpuDiscoveringState:
		return dpuInitNextStateAllDpus(machinemodel.DpuInitStateDpfStates{State: next}, snap.ManagedState)
	}
	if dpfIsReprovisionState(snap.ManagedState) {
		return nil, notPorted("DPF sub-state transition of a host in DPUReprovision (transition_all_dpus_to_dpf_state: ReprovisionState::DpfStates)")
	}
	return nil, statecontroller.InvalidState(fmt.Sprintf("Cannot transition DPF sub-states in %s", dpfStateDebug(snap.ManagedState)))
}

// dpfSetOneDpu is set_one_dpu_dpf_state (handler/dpf.rs:271): one DPU's DPF
// sub-state changes, every other DPU is unchanged.
func dpfSetOneDpu(snap *Snapshot, dpuID machinemodel.DpuMachineID, next machinemodel.DpfState) (State, error) {
	if cur, ok := snap.ManagedState.(machinemodel.ManagedHostStateDPUInit); ok {
		states := maps.Clone(cur.DpuStates.States)
		if states == nil {
			states = map[machinemodel.DpuMachineID]machinemodel.DpuInitState{}
		}
		states[dpuID] = machinemodel.DpuInitStateDpfStates{State: next}
		return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: states}}, nil
	}
	if dpfIsReprovisionState(snap.ManagedState) {
		return nil, notPorted("DPF sub-state of one DPU of a host in DPUReprovision (set_one_dpu_dpf_state: ReprovisionState::DpfStates)")
	}
	return nil, statecontroller.InvalidState(fmt.Sprintf("Cannot set DPF state for one DPU in %s", dpfStateDebug(snap.ManagedState)))
}

// dpfUpdatePhaseDetailOrWait is update_phase_detail_or_wait
// (handler/dpf.rs:307): a transition that stores the phase the DPF operator
// reports when it changed, otherwise a wait.
func dpfUpdatePhaseDetailOrWait(snap *Snapshot, dpuID machinemodel.DpuMachineID, storedPhaseDetail *string, currentPhase dpf.Phase, waitReason string) (Outcome, error) {
	// If we're no longer in provisioning, there's no need to update the
	// phase detail. It is dropped when we move from WaitingForReady to
	// another state.
	if currentPhase.Kind == dpf.PhaseProvisioning &&
		(storedPhaseDetail == nil || *storedPhaseDetail != currentPhase.Detail) {
		detail := currentPhase.Detail
		updated, err := dpfSetOneDpu(snap, dpuID, machinemodel.DpfStateWaitingForReady{PhaseDetail: &detail})
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](updated), nil
	}
	return statecontroller.Wait[State](waitReason), nil
}

// dpfWaitingForReadyExitState is waiting_for_ready_exit_state
// (handler/dpf.rs:334): the state after DeviceReady.
func dpfWaitingForReadyExitState(snap *Snapshot) (State, error) {
	switch snap.ManagedState.(type) {
	case machinemodel.ManagedHostStateDPUInit, machinemodel.ManagedHostStateDpuDiscoveringState:
		return dpuInitNextStateAllDpus(machinemodel.DpuInitStateWaitingForPlatformConfiguration{}, snap.ManagedState)
	}
	if dpfIsReprovisionState(snap.ManagedState) {
		return nil, notPorted("DPF DeviceReady of a host in DPUReprovision (waiting_for_ready_exit_state: ReprovisionState::WaitingForNetworkConfig)")
	}
	return nil, statecontroller.InvalidState(fmt.Sprintf("Cannot exit DPF WaitingForReady in %s", dpfStateDebug(snap.ManagedState)))
}

// dpfRegistrationError is DpfResourceRegistrationError (handler/dpf.rs:102).
// credentialUnavailable is the CredentialUnavailable text; otherwise fatal
// is set.
type dpfRegistrationError struct {
	credentialUnavailable *string
	fatal                 error
}

// dpfClassifyRegistrationError is classify_dpf_registration_error
// (handler/dpf.rs:113).
func dpfClassifyRegistrationError(err error) *dpfRegistrationError {
	if dpf.IsBmcPasswordSourceUnavailable(err) {
		text := err.Error()
		return &dpfRegistrationError{credentialUnavailable: &text}
	}
	return &dpfRegistrationError{fatal: dpfError(err)}
}

// dpfDpuProductSerial is the DMI product serial of
// create_and_register_dpudevices_and_dpunode (handler/dpf.rs:403), empty
// when the DPU has none.
func dpfDpuProductSerial(dpu *machinemodel.Machine) (string, error) {
	if len(dpu.HardwareInfo) == 0 || string(dpu.HardwareInfo) == "null" {
		return "", nil
	}
	var info struct {
		DmiData *struct {
			ProductSerial string `json:"product_serial"`
		} `json:"dmi_data"`
	}
	if err := json.Unmarshal(dpu.HardwareInfo, &info); err != nil {
		return "", statecontroller.GenericError(fmt.Errorf("hardware info of %s: %w", dpu.ID, err))
	}
	if info.DmiData == nil {
		return "", nil
	}
	return info.DmiData.ProductSerial, nil
}

// dpfCreateAndRegister is create_and_register_dpudevices_and_dpunode
// (handler/dpf.rs:363): it registers a DPUDevice for every DPU and then the
// DPUNode of the host.
func dpfCreateAndRegister(ctx context.Context, snap *Snapshot, sdk DpfOperations, deploymentType dpf.DeploymentType, expected *machinedb.DpfExpectedMachine) *dpfRegistrationError {
	fatal := func(err error) *dpfRegistrationError { return &dpfRegistrationError{fatal: err} }
	host := snap.HostSnapshot

	var primaryDpuID *machinemodel.DpuMachineID
	for _, iface := range host.Row.Interfaces {
		if iface.PrimaryInterface {
			primaryDpuID = iface.AttachedDpuMachineID
			break
		}
	}
	if primaryDpuID == nil {
		return fatal(statecontroller.MissingData(host.ID.String(), "primary_dpu"))
	}

	// Astra underlay configuration currently supports a single DPU per host.
	if len(snap.DpuSnapshots) > 1 && deploymentType == dpf.DeploymentBf4Astra {
		return fatal(statecontroller.InvalidState(fmt.Sprintf(
			"dual DPU systems with Astra NICs are not supported (host %s)", host.ID)))
	}

	hasPrimary := false
	for _, dpu := range snap.DpuSnapshots {
		if dpu.ID == primaryDpuID.MachineID {
			hasPrimary = true
			break
		}
	}
	if !hasPrimary {
		return fatal(statecontroller.MissingData(host.ID.String(), "primary_dpu_snapshot"))
	}

	for _, dpu := range snap.DpuSnapshots {
		serialNumber, err := dpfDpuProductSerial(dpu)
		if err != nil {
			return fatal(err)
		}
		if serialNumber == "" {
			slog.Warn("DPU product serial is missing; registering DPU device with DPF using an empty serial",
				"dpu_machine_id", dpu.ID.String(), "host_machine_id", host.ID.String())
		}
		deviceID, err := dpfID(dpu)
		if err != nil {
			return fatal(err)
		}
		dpuBmcIP, err := dpfBmcIP(dpu)
		if err != nil {
			return fatal(err)
		}
		hostBmcIP, err := dpfBmcIP(host)
		if err != nil {
			return fatal(err)
		}
		info := dpf.DpuDeviceInfo{
			DeviceID:     deviceID,
			DpuBmcIP:     dpuBmcIP,
			HostBmcIP:    hostBmcIP,
			SerialNumber: serialNumber,
			DpuMachineID: dpu.ID.String(),
			IsPrimary:    dpu.ID == primaryDpuID.MachineID,
		}
		if err := sdk.RegisterDpuDevice(ctx, info, expected, deploymentType); err != nil {
			return dpfClassifyRegistrationError(err)
		}
	}

	deviceIDs, err := dpfDpuDeviceNames(snap)
	if err != nil {
		return fatal(err)
	}
	nodeID, err := dpfID(host)
	if err != nil {
		return fatal(err)
	}
	hostBmcIP, err := dpfBmcIP(host)
	if err != nil {
		return fatal(err)
	}
	if err := sdk.RegisterDpuNode(ctx, dpf.DpuNodeInfo{
		NodeID:         nodeID,
		HostBmcIP:      hostBmcIP,
		DeviceIDs:      deviceIDs,
		DeploymentType: deploymentType,
	}); err != nil {
		return dpfClassifyRegistrationError(err)
	}
	return nil
}

// dpfMakeFailureState is make_failure_state (handler/dpf.rs:454). A host in
// Assigned keeps the outer state and carries the failure as
// InstanceState::Failed.
func dpfMakeFailureState(snap *Snapshot, errText string, machineID machinemodel.MachineID) State {
	details := machinemodel.FailureDetails{
		Cause:    machinemodel.FailureCauseDpfProvisioning{Err: errText},
		FailedAt: time.Now().UTC(),
		Source:   machinemodel.FailureSourceStateMachineArea{Area: machinemodel.StateMachineAreaMainFlow},
	}
	if _, ok := snap.ManagedState.(machinemodel.ManagedHostStateAssigned); ok {
		return machinemodel.ManagedHostStateAssigned{
			InstanceState: machinemodel.InstanceStateFailed{Details: details, MachineID: machineID},
		}
	}
	return machinemodel.ManagedHostStateFailed{Details: details, MachineID: machineID, RetryCount: 0}
}

// dpfFailureJSON is serde_json::to_string of a DpuFailureObservation.
func dpfFailureJSON(failure *dpf.FailureObservation) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(failure); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// dpfProvisioningFailed is dpf_provisioning_failed (handler/dpf.rs:475).
func dpfProvisioningFailed(snap *Snapshot, dpuID machinemodel.MachineID, failure *dpf.FailureObservation) (Outcome, error) {
	slog.Error("DPU entered error phase during DPF provisioning",
		"machine_id", snap.HostSnapshot.ID.String(), "dpu_machine_id", dpuID.String())
	errText := fmt.Sprintf("DPU %s entered error phase during DPF provisioning", dpuID)
	if failure != nil {
		diagnostics, err := dpfFailureJSON(failure)
		if err != nil {
			return Outcome{}, dpfError(&dpf.Error{Kind: dpf.KindSerialization, Cause: err})
		}
		errText += ": " + diagnostics
	}
	return statecontroller.Transition[State](dpfMakeFailureState(snap, errText, dpuID)), nil
}

// dpfFailureFromObservations is dpf_failure_from_observations
// (handler/dpf.rs:505). ok is false when no DPU is in the Error phase.
func dpfFailureFromObservations(snap *Snapshot, observations map[string]dpf.PhaseObservation) (outcome Outcome, ok bool, err error) {
	for _, dpu := range snap.DpuSnapshots {
		id, err := dpfID(dpu)
		if err != nil {
			return Outcome{}, false, err
		}
		if observation, found := observations[id]; found && observation.Phase.Kind == dpf.PhaseError {
			outcome, err := dpfProvisioningFailed(snap, dpu.ID, observation.Failure)
			return outcome, err == nil, err
		}
	}
	return Outcome{}, false, nil
}

// dpfCRCreationFailed is dpf_cr_creation_failed (handler/dpf.rs:519).
func dpfCRCreationFailed(snap *Snapshot, err error) Outcome {
	return statecontroller.Transition[State](dpfMakeFailureState(snap, fmt.Sprintf(
		"DPUDevice/DPUNode creation failed. Force-delete/restart reprovisioning (reprovisioning case) to clean old values. Wait until DPU CR are deleted. %s",
		handlerErr(err)), snap.HostSnapshot.ID))
}

// dpfDeploymentSelectionFailed is dpf_deployment_selection_failed
// (handler/dpf.rs:539).
func dpfDeploymentSelectionFailed(snap *Snapshot, errText string) Outcome {
	return statecontroller.Transition[State](dpfMakeFailureState(snap,
		fmt.Sprintf("DPF deployment selection failed: %s", errText), snap.HostSnapshot.ID))
}

// dpfDeploymentMigrationFailed is dpf_deployment_migration_failed
// (handler/dpf.rs:559).
func dpfDeploymentMigrationFailed(snap *Snapshot, errText string) Outcome {
	return statecontroller.Transition[State](dpfMakeFailureState(snap, fmt.Sprintf(
		"DPF deployment migration failed: %s. Resolve the reported precondition before retrying DPU reprovisioning",
		errText), snap.HostSnapshot.ID))
}

// dpfHandleProvisioning is handle_dpf_provisioning (handler/dpf.rs:582): it
// registers every DPU device and the node, then moves every DPU to
// WaitingForReady.
func dpfHandleProvisioning(ctx context.Context, snap *Snapshot, sdk DpfOperations, deploymentType dpf.DeploymentType, expected *machinedb.DpfExpectedMachine) (Outcome, error) {
	if regErr := dpfCreateAndRegister(ctx, snap, sdk, deploymentType, expected); regErr != nil {
		if regErr.credentialUnavailable != nil {
			return statecontroller.Wait[State](fmt.Sprintf(
				"waiting for the site-wide BMC credential before DPF registration: %s", *regErr.credentialUnavailable)), nil
		}
		return dpfCRCreationFailed(snap, regErr.fatal), nil
	}
	next, err := dpfTransitionAllDpus(machinemodel.DpfStateWaitingForReady{PhaseDetail: nil}, snap)
	if err != nil {
		return Outcome{}, err
	}
	return statecontroller.Transition[State](next), nil
}

// dpfHandleRebootMaxRetries is MAX_RETRIES of handle_dpf_handle_reboot
// (handler/dpf.rs:629).
const dpfHandleRebootMaxRetries uint32 = 3

// dpfHandleReboot is handle_dpf_handle_reboot (handler/dpf.rs:620): a power
// cycle DPF asked for, one persisted step at a time.
//
//   - Off: wait for the host to be off, then persist HandleReboot{On, 0}.
//   - On: wait for the host to be on, then reboot_complete and
//     WaitingForReady.
func dpfHandleReboot(ctx context.Context, snap *Snapshot, op machinemodel.PerformPowerOperation, retryCount uint32, nodeName string, hctx *HandlerContext, sdk DpfOperations, powerDownWait time.Duration) (Outcome, error) {
	host := snap.HostSnapshot

	// Due to enqueue based event handling, On is triggered immediately
	// after Off while the chassis is not able to process Off completely. So
	// this time delay is needed.
	if wait(host.State.Version.Timestamp(), powerDownWait) {
		return statecontroller.Wait[State]("waiting for power transition delay"), nil
	}

	bmc, err := hctx.Services.ConnectBMC(ctx, host)
	if err != nil {
		return Outcome{}, err
	}
	state, err := powerState(ctx, bmc)
	if err != nil {
		return Outcome{}, platformError("get_power_state", err)
	}

	transition := func(next machinemodel.DpfState) (Outcome, error) {
		nextState, err := dpfTransitionAllDpus(next, snap)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](nextState), nil
	}

	switch op.(type) {
	case machinemodel.PerformPowerOperationOff:
		switch {
		case powerIs(state, bmcexplorer.PowerStateOff):
			return transition(machinemodel.DpfStateHandleReboot{Op: machinemodel.PerformPowerOperationOn{}, RetryCount: 0})
		case retryCount < dpfHandleRebootMaxRetries:
			slog.Warn("Host did not power off; retrying ForceOff", "host", host.ID.String(), "retry_count", retryCount)
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceOff); err != nil {
				return Outcome{}, err
			}
			return transition(machinemodel.DpfStateHandleReboot{Op: machinemodel.PerformPowerOperationOff{}, RetryCount: retryCount + 1})
		}
		slog.Error("Host did not power off after max retries; manual intervention required",
			"host", host.ID.String(), "max_retries", dpfHandleRebootMaxRetries)
		return Outcome{}, statecontroller.ManualInterventionRequired("host did not power off; manual intervention required")

	case machinemodel.PerformPowerOperationOn:
		switch {
		case powerIs(state, bmcexplorer.PowerStateOn):
			if err := sdk.RebootComplete(ctx, nodeName); err != nil {
				return Outcome{}, dpfError(err)
			}
			return transition(machinemodel.DpfStateWaitingForReady{PhaseDetail: nil})
		case retryCount <= dpfHandleRebootMaxRetries:
			// Zero means the On intent is durable but its initial command
			// has not yet been issued. Later attempts are retries.
			if retryCount > 0 {
				slog.Warn("Host did not power on; retrying On", "host", host.ID.String(), "retry_count", retryCount)
			}
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetOn); err != nil {
				return Outcome{}, err
			}
			return transition(machinemodel.DpfStateHandleReboot{Op: machinemodel.PerformPowerOperationOn{}, RetryCount: retryCount + 1})
		}
		slog.Error("Host did not power on after max retries; manual intervention required",
			"host", host.ID.String(), "max_retries", dpfHandleRebootMaxRetries)
		return Outcome{}, statecontroller.ManualInterventionRequired("host did not power on; manual intervention required")
	}
	return Outcome{}, statecontroller.GenericError(fmt.Errorf("unknown PerformPowerOperation %T", op))
}

// dpfPeerIsWaitingForReady is the waiting_for_ready match of
// handle_dpf_waiting_for_ready (handler/dpf.rs:811) for a host in DPUInit.
// Core's other arm reads the reprovision state of the peer, which a host in
// DPUInit does not have.
func dpfPeerIsWaitingForReady(snap *Snapshot, peer machinemodel.DpuMachineID) bool {
	init, ok := snap.ManagedState.(machinemodel.ManagedHostStateDPUInit)
	if !ok {
		return false
	}
	dpfStates, ok := init.DpuStates.States[peer].(machinemodel.DpuInitStateDpfStates)
	if !ok {
		return false
	}
	_, ok = dpfStates.State.(machinemodel.DpfStateWaitingForReady)
	return ok
}

// dpfHandleWaitingForReady is handle_dpf_waiting_for_ready
// (handler/dpf.rs:730): it records failures, releases the hold, handles
// reboots and moves a ready DPU to DeviceReady.
func dpfHandleWaitingForReady(ctx context.Context, snap *Snapshot, dpu *machinemodel.Machine, dpuID machinemodel.DpuMachineID, waitingPhaseDetail *string, hctx *HandlerContext, sdk DpfOperations, deploymentType dpf.DeploymentType) (Outcome, error) {
	hostDpfID, err := dpfID(snap.HostSnapshot)
	if err != nil {
		return Outcome{}, err
	}
	nodeName := dpf.DpuNodeCRName(hostDpfID)
	dpuDeviceName, err := dpfID(dpu)
	if err != nil {
		return Outcome{}, err
	}

	// During a deployment migration the source and target DPUSet reuse the
	// deterministic DPU name. Read ownership, phase, and Ready conformance
	// from one observation scoped to the target so an old source DPU cannot
	// release the hold, trigger a reboot, or satisfy target readiness.
	var (
		observation dpf.PhaseObservation
		found       bool
		obsErr      error
	)
	if deploymentType == dpfDeploymentMigrationTarget {
		names, err := dpfDpuDeviceNames(snap)
		if err != nil {
			return Outcome{}, err
		}
		observations, err := sdk.GetDpuPhaseObservationsForDeploymentType(ctx, names, nodeName, deploymentType)
		// The shared hold and reboot affect every DPU. Save an observed
		// peer failure before selecting the DPU whose substate we are
		// advancing.
		if err == nil && observations != nil {
			failure, failed, err := dpfFailureFromObservations(snap, observations)
			if err != nil {
				return Outcome{}, err
			}
			if failed {
				return failure, nil
			}
			observation, found = observations[dpuDeviceName]
		}
		obsErr = err
	} else {
		observation, obsErr = sdk.GetDpuPhaseObservation(ctx, dpuDeviceName, nodeName)
		found = obsErr == nil
	}
	switch {
	case obsErr == nil && found:
	case obsErr == nil:
		return statecontroller.Wait[State]("Waiting for DPF to recreate the DPU from the GB200 deployment"), nil
	case dpfIsNotFoundVariant(obsErr):
		// The operator briefly removes the old DPU CR before recreating a
		// fresh one during reprovision; treat that window as "keep waiting"
		// rather than erroring.
		return statecontroller.Wait[State]("DPU CR not yet recreated after reprovision"), nil
	default:
		if message, ok := dpf.IsInvalidState(obsErr); ok && deploymentType == dpfDeploymentMigrationTarget {
			return dpfDeploymentMigrationFailed(snap, message), nil
		}
		return Outcome{}, dpfError(obsErr)
	}

	currentPhase := observation.Phase

	// `deletionTimestamp` overrides stale `Ready` or `Error` status. Wait
	// for the replacement CR before releasing the hold or triggering a
	// reboot, so an old `Error` cannot fail the new provisioning attempt.
	if currentPhase.Kind == dpf.PhaseDeleting {
		return statecontroller.Wait[State]("DPU CR is being deleted (reprovision in progress); waiting for the new CR"), nil
	}

	// Save terminal diagnostics without DPUNode hold or reboot calls. An
	// error from either operation must not prevent us from recording this
	// failure.
	if currentPhase.Kind == dpf.PhaseError {
		return dpfProvisioningFailed(snap, dpu.ID, observation.Failure)
	}

	if deploymentType != dpfDeploymentMigrationTarget {
		// Check `WaitingForReady` peers before shared hold or reboot calls.
		// An untouched DPU or one still in `Reprovisioning` can retain an
		// old `Error` until its CR is deleted.
		for _, peer := range snap.DpuSnapshots {
			peerID, err := peer.ID.AsDpu()
			if err != nil {
				return Outcome{}, statecontroller.GenericError(err)
			}
			if peer.ID == dpu.ID || !dpfPeerIsWaitingForReady(snap, peerID) {
				continue
			}
			peerDeviceName, err := dpfID(peer)
			if err != nil {
				return Outcome{}, err
			}
			peerObservation, err := sdk.GetDpuPhaseObservation(ctx, peerDeviceName, nodeName)
			switch {
			case err == nil && peerObservation.Phase.Kind == dpf.PhaseError:
				return dpfProvisioningFailed(snap, peer.ID, peerObservation.Failure)
			case err == nil, dpfIsNotFoundVariant(err):
			default:
				return Outcome{}, dpfError(err)
			}
		}
	}

	if err := sdk.ReleaseMaintenanceHold(ctx, nodeName); err != nil {
		return Outcome{}, dpfError(err)
	}

	// The watcher records a pending service sync for any DPU it sees in the
	// NodeEffect phase, because the phase does not say why the DPU is
	// parked -- a provisioning pass produces one just as a DPUService change
	// does. This release satisfies whichever it was, so retire the marker
	// here rather than leave the Ready handler to rediscover it and call
	// Kubernetes for work that has already happened.
	//
	// Bookkeeping only: a failure here costs a redundant check later, so it
	// must not fail provisioning.
	if _, err := dpfCompletePendingSync(ctx, hctx, snap.HostSnapshot); err != nil {
		slog.Warn("Could not retire the host's pending DPU service sync after releasing its hold",
			"machine_id", snap.HostSnapshot.ID.String(), "node", nodeName, "error", err)
	}

	rebootRequired, err := sdk.IsRebootRequired(ctx, nodeName)
	if err != nil {
		return Outcome{}, dpfError(err)
	}
	if rebootRequired {
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceOff); err != nil {
			return Outcome{}, err
		}
		next, err := dpfTransitionAllDpus(machinemodel.DpfStateHandleReboot{
			Op: machinemodel.PerformPowerOperationOff{}, RetryCount: 0,
		}, snap)
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil
	}

	// wait for dpf to report that the dpu is ready
	if currentPhase.Kind != dpf.PhaseReady {
		return dpfUpdatePhaseDetailOrWait(snap, dpuID, waitingPhaseDetail, currentPhase,
			"Waiting for DPU to reach Ready phase")
	}

	next, err := dpfSetOneDpu(snap, dpuID, machinemodel.DpfStateDeviceReady{})
	if err != nil {
		return Outcome{}, err
	}
	return statecontroller.Transition[State](next), nil
}

// dpfIsNotFoundVariant matches `Err(DpfError::NotFound { .. })`: the
// NotFound variant only, not a Kubernetes 404 inside a KubeError.
func dpfIsNotFoundVariant(err error) bool {
	var dpfErr *dpf.Error
	return errors.As(err, &dpfErr) && dpfErr.Kind == dpf.KindNotFound
}

// dpfHandleDeviceReady is handle_dpf_device_ready (handler/dpf.rs:899): it
// waits for every DPU, then leaves the DPF states.
func dpfHandleDeviceReady(snap *Snapshot) (Outcome, error) {
	inSync, err := dpuAllStatesInSync(snap.ManagedState)
	if err != nil {
		return Outcome{}, err
	}
	if !inSync {
		return statecontroller.Wait[State]("Waiting for all DPUs to reach DeviceReady"), nil
	}
	next, err := dpfWaitingForReadyExitState(snap)
	if err != nil {
		return Outcome{}, err
	}
	return statecontroller.Transition[State](next), nil
}

// handleDpfState is handle_dpf_state (handler/dpf.rs:1092).
//
// Provisioning registers all DPUs at once and moves them to WaitingForReady
// together. WaitingForReady and DeviceReady advance the given DPU on its
// own; DeviceReady is a barrier that waits for every DPU.
func (h *Handler) handleDpfState(ctx context.Context, snap *Snapshot, dpu *machinemodel.Machine, dpuID machinemodel.DpuMachineID, dpfState machinemodel.DpfState, hctx *HandlerContext, sdk DpfOperations, powerDownWait time.Duration) (Outcome, error) {
	hostDpfID, err := dpfID(snap.HostSnapshot)
	if err != nil {
		return Outcome{}, err
	}
	nodeName := dpf.DpuNodeCRName(hostDpfID)

	// Use expected inventory before discovered DPA interfaces are
	// populated.
	expected, err := dpfExpectedMachineForHost(ctx, snap, hctx)
	if err != nil {
		return Outcome{}, err
	}
	deploymentTypes, err := h.dpfDeploymentTypesForHost(ctx, snap, hctx, sdk, expected)
	if err != nil {
		return Outcome{}, err
	}
	deploymentType, err := dpfConsistentDeploymentType(deploymentTypes)
	if err != nil {
		selections := make([]string, 0, len(deploymentTypes))
		for i, dpuSnapshot := range snap.DpuSnapshots {
			if i >= len(deploymentTypes) {
				break
			}
			selections = append(selections, fmt.Sprintf("%s=%s", dpuSnapshot.ID, deploymentTypes[i]))
		}
		return dpfDeploymentSelectionFailed(snap, fmt.Sprintf("%s: %s", err, strings.Join(selections, ", "))), nil
	}

	nodeHasDesiredLabels, err := sdk.VerifyNodeLabels(ctx, nodeName, deploymentType)
	if err != nil {
		return Outcome{}, dpfError(err)
	}
	_, isReprovisioning := dpfState.(machinemodel.DpfStateReprovisioning)
	if !nodeHasDesiredLabels {
		nodeHasMigrationSourceLabels := false
		if deploymentType == dpfDeploymentMigrationTarget {
			nodeHasMigrationSourceLabels, err = sdk.VerifyNodeLabels(ctx, nodeName, dpfDeploymentMigrationSource)
			if err != nil {
				return Outcome{}, dpfError(err)
			}
		}
		switch {
		case nodeHasMigrationSourceLabels && isReprovisioning && dpfIsReprovisionState(snap.ManagedState):
			// deployment_migration_can_start is false without DPU
			// reprovision states, which only a host in DPUReprovision has;
			// for such a host the migration is not ported.
			return Outcome{}, notPorted("DPF deployment migration of a DPU under reprovisioning (deployment_migration_can_start, park_for_deployment_migration, handle_dpf_deployment_migration)")
		case nodeHasMigrationSourceLabels && dpfAnyDpuReprovisionRequestHasStarted(snap):
			// A controller from before deployment migration support may
			// have started only part of the DPU set or advanced one DPU
			// before the rollout completed. Finish that work under its
			// current deployment; a later host request can migrate the
			// complete DPU set.
			slog.Warn("deferring DPF deployment migration for work already in progress",
				"machine_id", snap.HostSnapshot.ID.String(), "node", nodeName,
				"from", dpfDeploymentMigrationSource.String(), "to", deploymentType.String())
			deploymentType = dpfDeploymentMigrationSource
		default:
			slog.Error("DPUNode has stale labels, failing for reprovisioning",
				"machine_id", snap.HostSnapshot.ID.String(), "node", nodeName)
			return statecontroller.Transition[State](dpfMakeFailureState(snap, fmt.Sprintf(
				"DPUNode %s has stale labels; must be deleted and reprovisioned", nodeName),
				snap.HostSnapshot.ID)), nil
		}
	}
	if _, ok := dpfState.(machinemodel.DpfStateProvisioning); ok {
		slog.Info("selected DPF deployment type for host",
			"machine_id", snap.HostSnapshot.ID.String(), "deployment_type", deploymentType.String())
	}

	switch state := dpfState.(type) {
	case machinemodel.DpfStateProvisioning:
		return dpfHandleProvisioning(ctx, snap, sdk, deploymentType, expected)
	case machinemodel.DpfStateWaitingForReady:
		return dpfHandleWaitingForReady(ctx, snap, dpu, dpuID, state.PhaseDetail, hctx, sdk, deploymentType)
	case machinemodel.DpfStateHandleReboot:
		return dpfHandleReboot(ctx, snap, state.Op, state.RetryCount, nodeName, hctx, sdk, powerDownWait)
	case machinemodel.DpfStateDeviceReady:
		return dpfHandleDeviceReady(snap)
	case machinemodel.DpfStateReprovisioning:
		return Outcome{}, notPorted("DPF state Reprovisioning (handle_dpf_reprovisioning: dpf_dpudevices_and_dpunode_crs_noexist, DpfOperations::reprovision_dpu)")
	case machinemodel.DpfStateUnknown:
		slog.Warn("unknown DPF state in DB, transitioning to provisioning", "dpu_machine_id", dpu.ID.String())
		next, err := dpfSetOneDpu(snap, dpuID, machinemodel.DpfStateProvisioning{})
		if err != nil {
			return Outcome{}, err
		}
		return statecontroller.Transition[State](next), nil
	}
	return Outcome{}, statecontroller.GenericError(fmt.Errorf("unknown DpfState %T", dpfState))
}
