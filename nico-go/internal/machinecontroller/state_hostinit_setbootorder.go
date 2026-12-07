package machinecontroller

import (
	"context"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// setBootOrderKind tells the SetBootOrderOutcome variants apart
// (handler.rs:6731).
type setBootOrderKind int

const (
	setBootOrderContinue setBootOrderKind = iota
	// setBootOrderConfigureBios: BIOS drifted after the caller's
	// inspection; return to the shared BIOS configuration stages.
	setBootOrderConfigureBios
	setBootOrderDone
	setBootOrderWaitingForReboot
	// setBootOrderWait: no boot interface to act on yet.
	setBootOrderWait
)

type setBootOrder struct {
	kind setBootOrderKind
	info machinemodel.SetBootOrderInfo
	text string
}

func setBootOrderContinueWith(jid *string, state machinemodel.SetBootOrderState, retryCount uint32) setBootOrder {
	return setBootOrder{kind: setBootOrderContinue, info: machinemodel.SetBootOrderInfo{
		SetBootOrderJid: jid, SetBootOrderState: state, RetryCount: retryCount,
	}}
}

// setHostBootOrder is set_host_boot_order (handler.rs:15722).
func (h *Handler) setHostBootOrder(ctx context.Context, snap *Snapshot, bmc *bmcexplorer.Actions, explicitTarget *hostBootInterfaceTarget, info machinemodel.SetBootOrderInfo, hctx *HandlerContext) (setBootOrder, error) {
	hostID := snap.HostSnapshot.ID
	resolution, err := resolveHostBootInterfaceForStep(ctx, snap, explicitTarget, hctx)
	if err != nil {
		return setBootOrder{}, err
	}
	switch state := info.SetBootOrderState.(type) {
	case machinemodel.SetBootOrderStateSetBootOrder:
		bootInterface, waitReason, err := requireHostBootInterface(hostID, resolution, "setting boot order")
		if err != nil {
			return setBootOrder{}, err
		}
		if waitReason != "" {
			return setBootOrder{kind: setBootOrderWait, text: waitReason}, nil
		}
		// Don't re-apply a boot config that's already in place. If the
		// HTTP device drifted since the owning lifecycle's inspection,
		// return to the shared BIOS/job stages before the order write.
		isBiosSetup, err := platformSettingsInEffect(ctx, bmc, &bootInterface)
		if err != nil {
			return setBootOrder{}, err
		}
		if !isBiosSetup {
			return setBootOrder{kind: setBootOrderConfigureBios}, nil
		}
		skip, err := shouldSkipBootOrderRemediation(snap)
		if err != nil {
			return setBootOrder{}, err
		}
		if skip {
			return setBootOrder{kind: setBootOrderDone}, nil
		}
		isBootOrderSetup, err := bmc.BootOrderInEffect(ctx, bootInterface)
		if err != nil {
			return setBootOrder{}, platformError("is_boot_order_setup", err)
		}
		if isBootOrderSetup {
			// Boot config already in place; skip re-apply and verify.
			return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateCheckBootOrder{}, info.RetryCount), nil
		}
		outcome, err := bmc.ConfigureBootOrder(ctx, bootInterface, len(snap.HostSnapshot.AssociatedDpuMachineIDs()))
		if err != nil {
			rebootStatus, rebootErr := h.hostRebootAfterFailedBmcWrite(ctx, snap, hctx)
			if rebootErr != nil {
				return setBootOrder{}, rebootErr
			}
			// Core also logs the boot options and PCIe devices here
			// (log_host_config); that is diagnostics only.
			//
			// WaitingForReboot instead of an error so the transaction is
			// committed and last_reboot_requested is persisted.
			return setBootOrder{kind: setBootOrderWaitingForReboot, text: fmt.Sprintf(
				"configuring the boot order failed: %s; triggered host reboot: %s",
				hostInitPlatformErrorText(err), hostInitRebootStatusDebug(rebootStatus))}, nil
		}
		return setBootOrderContinueWith(outcome.VendorJobID(), machinemodel.SetBootOrderStateWaitForSetBootOrderJobScheduled{}, info.RetryCount), nil

	case machinemodel.SetBootOrderStateWaitForHttpBootDeviceApplied:
		// Backward compatibility for hosts persisted in the former inline
		// machine_setup flow.
		const (
			httpBootDeviceApplyWaitMinutes = 10
			maxHTTPBootDeviceApplyRetries  = 3
		)
		bootInterface, waitReason, err := requireHostBootInterface(hostID, resolution, "verifying the re-asserted HTTP boot device")
		if err != nil {
			return setBootOrder{}, err
		}
		if waitReason != "" {
			return setBootOrder{kind: setBootOrderWait, text: waitReason}, nil
		}
		isBiosSetup, err := platformSettingsInEffect(ctx, bmc, &bootInterface)
		if err != nil {
			return setBootOrder{}, err
		}
		if isBiosSetup {
			return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateSetBootOrder{}, info.RetryCount), nil
		}
		minutesWaiting := chronoMinutes(snap.HostSnapshot.State.Version.SinceStateChange())
		if minutesWaiting >= httpBootDeviceApplyWaitMinutes {
			if info.RetryCount >= maxHTTPBootDeviceApplyRetries {
				return setBootOrder{}, statecontroller.ManualInterventionRequired(fmt.Sprintf(
					"HTTP boot device on host %s still not applied after %d re-asserts; manual intervention required",
					hostID, maxHTTPBootDeviceApplyRetries))
			}
			return setBootOrder{kind: setBootOrderConfigureBios}, nil
		}
		return setBootOrder{kind: setBootOrderWaitingForReboot, text: fmt.Sprintf(
			"Waiting for the re-asserted HTTP boot device to apply on host %s (%dm of %dm)",
			hostID, minutesWaiting, httpBootDeviceApplyWaitMinutes)}, nil

	case machinemodel.SetBootOrderStateWaitForSetBootOrderJobScheduled:
		// boot_order_job (handler.rs:15716)
		if jobID, ok := hostVendorJobID(info.SetBootOrderJid); ok {
			status, err := bmc.OperationStatus(ctx, bmcexplorer.IdracJob(jobID))
			if err != nil {
				return setBootOrder{}, platformError("get_job_state", err)
			}
			switch status.Kind {
			case bmcexplorer.OperationFailed:
				return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateHandleJobFailure{
					Failure: fmt.Sprintf("Job %s failed while waiting to be scheduled: %s",
						jobID, hostInitOperationStatusDebug(status, true)),
					PowerState: machinemodel.PowerStateOff,
				}, info.RetryCount), nil
			case bmcexplorer.OperationCompleted:
				// Completed before scheduling was observed; skip reboot.
				return setBootOrderContinueWith(info.SetBootOrderJid, machinemodel.SetBootOrderStateCheckBootOrder{}, info.RetryCount), nil
			case bmcexplorer.OperationRunning:
				return setBootOrder{}, statecontroller.GenericError(fmt.Errorf(
					"waiting for job %s to be scheduled; current state: %s", jobID, hostInitOperationStatusDebug(status, true)))
			}
		}
		return setBootOrderContinueWith(info.SetBootOrderJid, machinemodel.SetBootOrderStateRebootHost{}, info.RetryCount), nil

	case machinemodel.SetBootOrderStateRebootHost:
		// Reboot before final verification so any accepted boot-order
		// change or vendor job can apply.
		if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
			return setBootOrder{}, err
		}
		return setBootOrderContinueWith(info.SetBootOrderJid, machinemodel.SetBootOrderStateWaitForSetBootOrderJobCompletion{}, info.RetryCount), nil

	case machinemodel.SetBootOrderStateWaitForSetBootOrderJobCompletion:
		const jobQueryWaitMinutes = 5
		if jobID, ok := hostVendorJobID(info.SetBootOrderJid); ok {
			status, err := bmc.OperationStatus(ctx, bmcexplorer.IdracJob(jobID))
			if err != nil {
				// Wait 5 minutes before declaring the job lost or failed.
				if chronoMinutes(snap.HostSnapshot.State.Version.SinceStateChange()) < jobQueryWaitMinutes {
					return setBootOrder{}, platformError("get_job_state", err)
				}
				return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateHandleJobFailure{
					Failure:    fmt.Sprintf("Job %s lookup failed: %s", jobID, hostInitPlatformErrorText(err)),
					PowerState: machinemodel.PowerStateOff,
				}, info.RetryCount), nil
			}
			switch status.Kind {
			case bmcexplorer.OperationCompleted:
			case bmcexplorer.OperationFailed:
				return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateHandleJobFailure{
					Failure:    fmt.Sprintf("Job %s failed: %s", jobID, hostInitOperationStatusDebug(status, true)),
					PowerState: machinemodel.PowerStateOff,
				}, info.RetryCount), nil
			default:
				return setBootOrder{}, statecontroller.GenericError(fmt.Errorf(
					"waiting for job %s to complete; current state: %s", jobID, hostInitOperationStatusDebug(status, true)))
			}
		}
		return setBootOrderContinueWith(info.SetBootOrderJid, machinemodel.SetBootOrderStateCheckBootOrder{}, info.RetryCount), nil

	case machinemodel.SetBootOrderStateHandleJobFailure:
		// Recovery when a SetBootOrder BIOS job fails or is lost: power
		// off the host, reset the BMC, then verify in CheckBootOrder.
		current, err := powerState(ctx, bmc)
		if err != nil {
			return setBootOrder{}, platformError("get_power_state", err)
		}
		switch state.PowerState {
		case machinemodel.PowerStateOff:
			if !powerIs(current, bmcexplorer.PowerStateOff) {
				if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceOff); err != nil {
					return setBootOrder{}, err
				}
				return setBootOrder{kind: setBootOrderWaitingForReboot, text: fmt.Sprintf(
					"HandleJobFailure: waiting for %s to power down; current power state: %s; failure: %s",
					hostID, powerStateName(current), state.Failure)}, nil
			}
			if err := bmc.BmcReset(ctx); err != nil {
				return setBootOrder{}, platformError("bmc_reset", err)
			}
			return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateHandleJobFailure{
				Failure: state.Failure, PowerState: machinemodel.PowerStateOn,
			}, info.RetryCount), nil
		case machinemodel.PowerStateOn:
			if !powerIs(current, bmcexplorer.PowerStateOn) {
				// Wait for the BMC to come back after reset before powering on.
				if time.Since(hostLastRebootRequestedOrStateTime(snap)) < hctx.Services.Site.MachineStateController.PowerDownWait {
					return setBootOrder{kind: setBootOrderWaitingForReboot, text: fmt.Sprintf(
						"HandleJobFailure: waiting for BMC to come back online for %s; job failure: %s", hostID, state.Failure)}, nil
				}
				if err := handlerHostPowerControl(ctx, snap, hctx, ResetOn); err != nil {
					return setBootOrder{}, err
				}
				return setBootOrder{kind: setBootOrderWaitingForReboot, text: fmt.Sprintf(
					"HandleJobFailure: powering on %s after BMC reset; job failure: %s", hostID, state.Failure)}, nil
			}
			return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateCheckBootOrder{}, info.RetryCount), nil
		}
		return setBootOrder{}, statecontroller.GenericError(fmt.Errorf(
			"HandleJobFailure: unexpected power state %s for %s", state.PowerState, hostID))

	case machinemodel.SetBootOrderStateCheckBootOrder:
		const checkBootOrderTimeoutMinutes = 30
		retryCount := info.RetryCount
		maxRetries := hctx.Services.Site.MachineStateController.MaxBiosConfigRetries

		bootInterface, waitReason, err := requireHostBootInterface(hostID, resolution, "verifying boot order")
		if err != nil {
			return setBootOrder{}, err
		}
		if waitReason != "" {
			return setBootOrder{kind: setBootOrderWait, text: waitReason}, nil
		}
		// The boot-order job/recovery reboot can itself revert the HTTP
		// device or another managed BIOS attribute. Verify BIOS first.
		isBiosSetup, err := platformSettingsInEffect(ctx, bmc, &bootInterface)
		if err != nil {
			return setBootOrder{}, err
		}
		if !isBiosSetup {
			return setBootOrder{kind: setBootOrderConfigureBios}, nil
		}
		skip, err := shouldSkipBootOrderRemediation(snap)
		if err != nil {
			return setBootOrder{}, err
		}
		if skip {
			return setBootOrder{kind: setBootOrderDone}, nil
		}
		configured, err := bmc.BootOrderInEffect(ctx, bootInterface)
		if err != nil {
			return setBootOrder{}, platformError("is_boot_order_setup", err)
		}
		if configured {
			return setBootOrder{kind: setBootOrderDone}, nil
		}
		// Boot order is not configured properly: check if we should retry.
		minutes := chronoMinutes(snap.HostSnapshot.State.Version.SinceStateChange())
		if minutes < checkBootOrderTimeoutMinutes {
			return setBootOrder{}, statecontroller.GenericError(fmt.Errorf(
				"boot order is not configured properly for host %s after SetBootOrder completed (retry_count: %d, max_retries: %d, time_in_state: %d minutes)",
				hostID, retryCount, maxRetries, minutes))
		}
		if retryCount < maxRetries {
			return setBootOrderContinueWith(nil, machinemodel.SetBootOrderStateSetBootOrder{}, retryCount+1), nil
		}
		// Keep the state parked so an operator can repair the BMC.
		return setBootOrder{}, statecontroller.ManualInterventionRequired(fmt.Sprintf(
			"Boot order is not configured properly for host %s after SetBootOrder completed; automated boot-config convergence exhausted (retry_count: %d, max_retries: %d, time_in_state: %d minutes)",
			hostID, retryCount, maxRetries, minutes))
	}
	return setBootOrder{}, statecontroller.GenericError(fmt.Errorf("unknown SetBootOrderState %T", info.SetBootOrderState))
}
