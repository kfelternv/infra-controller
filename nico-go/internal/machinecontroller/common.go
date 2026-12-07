package machinecontroller

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// chronoDurationString is chrono's `Display for TimeDelta`, the ISO 8601
// form Core prints durations in ("PT300S", "P0D").
func chronoDurationString(d time.Duration) string {
	sign := ""
	if d < 0 {
		sign, d = "-", -d
	}
	secs, nanos := int64(d/time.Second), int64(d%time.Second)
	if secs == 0 && nanos == 0 {
		return sign + "P0D"
	}
	out := fmt.Sprintf("%sPT%d", sign, secs)
	if nanos > 0 {
		figures, digits := 9, nanos
		for digits%10 == 0 {
			digits /= 10
			figures--
		}
		out += fmt.Sprintf(".%0*d", figures, digits)
	}
	return out + "S"
}

// chronoDateTimeString is chrono's `Display for DateTime<Utc>`:
// "2026-12-06 13:41:13.123456 UTC" with 0, 3, 6 or 9 fraction digits.
func chronoDateTimeString(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02 15:04:05")
	switch nanos := t.Nanosecond(); {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		out += fmt.Sprintf(".%03d", nanos/1_000_000)
	case nanos%1_000 == 0:
		out += fmt.Sprintf(".%06d", nanos/1_000)
	default:
		out += fmt.Sprintf(".%09d", nanos)
	}
	return out + " UTC"
}

// chronoMinutes is TimeDelta::num_minutes: whole minutes, truncated toward
// zero.
func chronoMinutes(d time.Duration) int64 { return int64(d / time.Minute) }

// wait is handler.rs:3690: whether waitTime has not yet passed since
// basetime.
func wait(basetime time.Time, waitTime time.Duration) bool {
	return time.Now().Before(basetime.Add(waitTime))
}

// timeOrDefault is `Option<DateTime<Utc>>::unwrap_or_default()`: the Unix
// epoch for None.
func timeOrDefault(t *time.Time) time.Time {
	if t == nil {
		return time.Unix(0, 0).UTC()
	}
	return *t
}

// rebooted is handler.rs:7160: the host's last_reboot_time (set by the
// RebootCompleted RPC) is after the state was entered.
func rebooted(target *machinemodel.Machine) bool {
	return timeOrDefault(target.Row.LastRebootTime).After(target.State.Version.Timestamp())
}

// machineValidationCompleted is handler.rs:7164.
func machineValidationCompleted(target *machinemodel.Machine) bool {
	return timeOrDefault(target.Row.LastMachineValidationTime).After(target.State.Version.Timestamp())
}

// discoveredAfterStateTransition is handler.rs:7168.
func discoveredAfterStateTransition(version configversion.ConfigVersion, lastDiscoveryTime *time.Time) bool {
	return timeOrDefault(lastDiscoveryTime).After(version.Timestamp())
}

// dpuReprovisionRestartRequestedAfterStateTransition is handler.rs:7176.
func dpuReprovisionRestartRequestedAfterStateTransition(version configversion.ConfigVersion, requestedAt time.Time) bool {
	return requestedAt.After(version.Timestamp())
}

// cleanedupAfterStateTransition is handler.rs:7183.
func cleanedupAfterStateTransition(version configversion.ConfigVersion, lastCleanupTime *time.Time) bool {
	return timeOrDefault(lastCleanupTime).After(version.Timestamp())
}

// dpuReprovisioningNeeded is handler.rs:3337.
func dpuReprovisioningNeeded(dpus []*machinemodel.Machine) bool {
	for _, dpu := range dpus {
		if dpu.Row.ReprovisioningRequested != nil {
			return true
		}
	}
	return false
}

// managedHostResetNeeded is handler.rs:3344.
func managedHostResetNeeded(snap *Snapshot) bool {
	if _, ok := snap.ManagedState.(machinemodel.ManagedHostStateForceDeletion); ok {
		return false
	}
	request := snap.HostSnapshot.Row.ResetRequested
	return request != nil && request.StartedAt == nil
}

// canRestartReprovision is handler.rs:15165.
func canRestartReprovision(dpus []*machinemodel.Machine, version configversion.ConfigVersion) bool {
	started := false
	var requestedAt []time.Time
	for _, dpu := range dpus {
		if req := dpu.Row.ReprovisioningRequested; req != nil {
			if req.StartedAt != nil {
				started = true
			}
			requestedAt = append(requestedAt, req.RestartReprovisionRequestedAt)
		}
	}
	if !started || len(requestedAt) == 0 {
		return false
	}
	// Get the latest time of restart requested.
	sort.Slice(requestedAt, func(i, j int) bool { return requestedAt[i].Before(requestedAt[j]) })
	return dpuReprovisionRestartRequestedAfterStateTransition(version, requestedAt[len(requestedAt)-1])
}

func isNoError(cause machinemodel.FailureCause) bool {
	_, ok := cause.(machinemodel.FailureCauseNoError)
	return ok
}

// getFailedState is get_failed_state (handler.rs:5584): the first machine
// of the managed host, host first, that carries failure details.
func getFailedState(snap *Snapshot) (machinemodel.MachineID, machinemodel.FailureDetails, bool) {
	if d := snap.HostSnapshot.Row.FailureDetails; !isNoError(d.Cause) {
		return snap.HostSnapshot.ID, d, true
	}
	for _, dpu := range snap.DpuSnapshots {
		if d := dpu.Row.FailureDetails; !isNoError(d.Cause) {
			return dpu.ID, d, true
		}
	}
	return machinemodel.MachineID{}, machinemodel.FailureDetails{}, false
}

// isDpuUp is is_dpu_up (handler.rs:3697).
func isDpuUp(snap *Snapshot, dpu *machinemodel.Machine) bool {
	return isDpuObservedSince(dpu, snap.HostSnapshot.State.Version.Timestamp())
}

// isDpuObservedSince is is_dpu_observed_since (handler.rs:3708).
func isDpuObservedSince(dpu *machinemodel.Machine, minimumObservedAt time.Time) bool {
	observation := dpu.Row.NetworkStatusObservation
	if observation == nil {
		// DateTime::<Utc>::MIN_UTC
		return false
	}
	return !observation.ObservedAt.Before(minimumObservedAt)
}

// areDpusUpTriggerRebootIfNeeded is are_dpus_up_trigger_reboot_if_needed
// (handler.rs:3720).
func (h *Handler) areDpusUpTriggerRebootIfNeeded(ctx context.Context, snap *Snapshot, hctx *HandlerContext) bool {
	for _, dpu := range snap.DpuSnapshots {
		if !isDpuUp(snap, dpu) {
			// A reboot failure is logged and ignored by Core.
			_, _ = h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx)
			return false
		}
	}
	return true
}

// areDpusObservedSinceTriggerRebootIfNeeded is
// are_dpus_observed_since_trigger_reboot_if_needed (handler.rs:3742).
func (h *Handler) areDpusObservedSinceTriggerRebootIfNeeded(ctx context.Context, snap *Snapshot, minimumObservedAt time.Time, hctx *HandlerContext) bool {
	for _, dpu := range snap.DpuSnapshots {
		if !isDpuObservedSince(dpu, minimumObservedAt) {
			_, _ = h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx)
			return false
		}
	}
	return true
}

// tryWaitForDpuDiscovery is try_wait_for_dpu_discovery (handler.rs:5363).
// It returns the first DPU that has not completed discovery since its state
// was entered, or nil.
func (h *Handler) tryWaitForDpuDiscovery(ctx context.Context, snap *Snapshot, hctx *HandlerContext, isReprovisionCase bool, currentDpuMachineID machinemodel.MachineID) (*machinemodel.MachineID, error) {
	for _, dpu := range snap.DpuSnapshots {
		if isReprovisionCase && dpu.Row.ReprovisioningRequested == nil {
			continue
		}
		if !discoveredAfterStateTransition(dpu.State.Version, dpu.Row.LastDiscoveryTime) {
			if currentDpuMachineID == dpu.ID {
				if _, err := h.triggerRebootIfNeeded(ctx, dpu, snap, nil, hctx); err != nil {
					return nil, err
				}
			}
			id := dpu.ID
			return &id, nil
		}
	}
	return nil, nil
}

// setManagedHostTopologyUpdateNeeded is
// set_managed_host_topology_update_needed (handler.rs:5564).
func setManagedHostTopologyUpdateNeeded(hctx *HandlerContext, host *machinemodel.Machine, dpus []*machinemodel.Machine) {
	push := func(id machinemodel.MachineID) {
		hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
			return machinedb.SetTopologyUpdateNeeded(ctx, tx, id, true)
		})
	}
	for _, dpu := range dpus {
		push(dpu.ID)
	}
	push(host.ID)
}

// RebootStatus is handler.rs:6725.
type RebootStatus struct {
	// IncreaseRetryCount: a reboot was triggered on this pass.
	IncreaseRetryCount bool
	// Status says what was done or what is being waited for.
	Status string
}

// getRebootCycle is get_reboot_cycle (handler.rs:6702).
func getRebootCycle(nextPotentialRebootTime, enteredStateAt time.Time, waitPeriod time.Duration) (int64, error) {
	if !nextPotentialRebootTime.After(enteredStateAt) {
		return 0, statecontroller.GenericError(fmt.Errorf(
			"poorly configured paramters: next_potential_reboot_time: %s, entered_state_at: %s, wait_period: %d",
			chronoDateTimeString(nextPotentialRebootTime), chronoDateTimeString(enteredStateAt), chronoMinutes(waitPeriod)))
	}
	cycle := nextPotentialRebootTime.Sub(enteredStateAt)
	return chronoMinutes(cycle) / max(chronoMinutes(waitPeriod), 1), nil
}

// rebootRetryPeriod is reboot_retry_period (handler.rs:6909).
func rebootRetryPeriod(params ReachabilityParams) time.Duration {
	return max(params.FailureRetryTime, time.Minute)
}

// isPowerCycleAttempt is is_power_cycle_attempt (handler.rs:7153).
func isPowerCycleAttempt(cycle int64) bool { return cycle != 0 && cycle%4 == 0 }

// triggerRebootIfNeeded is trigger_reboot_if_needed (handler.rs:6844).
func (h *Handler) triggerRebootIfNeeded(ctx context.Context, target *machinemodel.Machine, snap *Snapshot, retryCount *int64, hctx *HandlerContext) (RebootStatus, error) {
	return h.triggerRebootIfNeededWithPolicy(ctx, target, snap, retryCount, hctx, true)
}

// triggerRebootIfNeededWithoutPowerCycle is
// trigger_reboot_if_needed_without_power_cycle (handler.rs:6864).
func (h *Handler) triggerRebootIfNeededWithoutPowerCycle(ctx context.Context, target *machinemodel.Machine, snap *Snapshot, retryCount *int64, hctx *HandlerContext) (RebootStatus, error) {
	return h.triggerRebootIfNeededWithPolicy(ctx, target, snap, retryCount, hctx, false)
}

// triggerRebootIfNeededWithPolicy is trigger_reboot_if_needed_with_policy
// (handler.rs:6933).
func (h *Handler) triggerRebootIfNeededWithPolicy(ctx context.Context, target *machinemodel.Machine, snap *Snapshot, retryCount *int64, hctx *HandlerContext, allowPowerCycle bool) (RebootStatus, error) {
	params := h.reachability()
	host := snap.HostSnapshot
	lastRebootRequested := target.Row.LastRebootRequested
	if lastRebootRequested == nil {
		lastRebootRequested = &machinemodel.MachineLastRebootRequested{
			Time: host.State.Version.Timestamp(),
			Mode: machinemodel.MachineLastRebootRequestedModeReboot,
		}
	}

	if lastRebootRequested.Mode == machinemodel.MachineLastRebootRequestedModePowerOff {
		// Machine is in power-off state. Turning on for host.
		if wait(lastRebootRequested.Time, params.PowerDownWait) {
			return RebootStatus{Status: fmt.Sprintf("Waiting for host to power off. Next check at %s",
				chronoDateTimeString(lastRebootRequested.Time.Add(params.PowerDownWait)))}, nil
		}
		bmc, err := hctx.Services.ConnectBMC(ctx, host)
		if err != nil {
			return RebootStatus{}, err
		}
		state, err := powerState(ctx, bmc)
		if err != nil {
			return RebootStatus{}, platformError("get_power_state", err)
		}
		action := ResetForceOff
		if powerIs(state, bmcexplorer.PowerStateOff) {
			action = ResetOn
		}
		if err := handlerHostPowerControl(ctx, snap, hctx, action); err != nil {
			return RebootStatus{}, err
		}
		return RebootStatus{Status: fmt.Sprintf("Set power state to %s using Redfish API", action)}, nil
	}

	// reboot_blocked_status (handler.rs:6917)
	if snap.AggregateHealth.IsRebootBlockedInStateMachine() {
		return RebootStatus{Status: fmt.Sprintf("Not trying to reboot %s since health override is set to prevent reboot.", target.ID)}, nil
	}

	waitPeriod := rebootRetryPeriod(params)
	currentTime := time.Now().UTC()
	enteredStateAt := target.State.Version.Timestamp()
	var nextPotentialRebootTime time.Time
	if lastRebootRequested.Time.Add(waitPeriod).After(enteredStateAt) {
		nextPotentialRebootTime = lastRebootRequested.Time.Add(waitPeriod)
	} else {
		nextPotentialRebootTime = enteredStateAt.Add(5 * time.Minute)
	}

	timeElapsedSinceStateChange := chronoMinutes(currentTime.Sub(enteredStateAt))
	maxRetryDuration := time.Duration(chronoMinutes(waitPeriod)*15) * time.Minute

	var shouldTry bool
	if retryCount != nil {
		shouldTry = *retryCount < 15
	} else {
		shouldTry = enteredStateAt.Add(maxRetryDuration).After(currentTime)
	}

	if !shouldTry {
		var message string
		if retryCount != nil {
			message = fmt.Sprintf("machine has not responded after %d reboot attempts", *retryCount)
		} else {
			message = fmt.Sprintf("machine has not responded after %d minutes", timeElapsedSinceStateChange)
		}
		return RebootStatus{}, statecontroller.ManualInterventionRequired(message)
	}

	if !nextPotentialRebootTime.Before(currentTime) {
		return RebootStatus{Status: fmt.Sprintf("Will attempt next reboot at %s", chronoDateTimeString(nextPotentialRebootTime))}, nil
	}

	var cycle int64
	if retryCount != nil {
		cycle = *retryCount
	} else {
		var err error
		if cycle, err = getRebootCycle(nextPotentialRebootTime, enteredStateAt, waitPeriod); err != nil {
			return RebootStatus{}, err
		}
	}

	var status string
	if allowPowerCycle && isPowerCycleAttempt(cycle) {
		vendor, err := snap.HostSnapshot.BmcVendor()
		if err != nil {
			return RebootStatus{}, statecontroller.GenericError(err)
		}
		action := ResetForceOff
		if vendor.IsLenovo() {
			action = ResetFullPowerCycle
		}
		if err := handlerHostPowerControl(ctx, snap, hctx, action); err != nil {
			return RebootStatus{}, err
		}
		status = fmt.Sprintf("%s has not come up after %d minutes, trying %s, cycle: %d", vendor, timeElapsedSinceStateChange, action, cycle)
	} else {
		if target.ID.IsDpu() {
			if err := handlerRestartDpu(ctx, target, hctx, snap.HostSnapshot.Row.Dpf.UsedForIngestion); err != nil {
				return RebootStatus{}, err
			}
		} else {
			// log_host_config (handler.rs:15205) only logs the host's BIOS
			// and boot configuration; it has no effect on the outcome and
			// is not ported.
			if err := handlerHostPowerControl(ctx, snap, hctx, ResetForceRestart); err != nil {
				return RebootStatus{}, err
			}
		}
		status = fmt.Sprintf("Has not come up after %d minutes. Rebooting again, cycle: %d.", timeElapsedSinceStateChange, cycle)
	}
	return RebootStatus{IncreaseRetryCount: true, Status: status}, nil
}

// recordProvisioningRetryAttempt is record_provisioning_retry_attempt
// (handler.rs:6886).
func recordProvisioningRetryAttempt(target *machinemodel.Machine, hctx *HandlerContext) {
	machineID := target.ID
	zero := int32(0)
	request := machinemodel.MachineLastRebootRequested{
		Time:                 time.Now().UTC(),
		VerificationAttempts: &zero,
	}
	if last := target.Row.LastRebootRequested; last != nil {
		request.Mode = last.Mode
	} else {
		request.Mode = machinemodel.MachineLastRebootRequestedModeReboot // MachineLastRebootRequested::default()
	}
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		return machinedb.RecordRebootRequest(ctx, tx, machineID, request)
	})
}

// --- restart verification -------------------------------------------------

const maxVerificationAttempts = 2

func pushUpdateRestartVerificationStatus(hctx *HandlerContext, machineID machinemodel.MachineID, currentReboot machinemodel.MachineLastRebootRequested, verified *bool, attempts int32) {
	hctx.PendingDBWrites.Push(func(ctx context.Context, tx *sql.Tx) error {
		_, err := machinedb.UpdateRestartVerificationStatus(ctx, tx, machineID, currentReboot, verified, attempts)
		return err
	})
}

func boolPtr(b bool) *bool { return &b }

// handleRestartVerification is handle_restart_verification
// (handler.rs:3358). A nil outcome means the pass continues.
//
// The instance reboot queue is not ported: the caller stops with a
// "not ported" error when a hardware dispatch request is pending, so
// Core's queued_reboot_is_active and sender_may_still_run are both false
// here.
func (h *Handler) handleRestartVerification(ctx context.Context, snap *Snapshot, hctx *HandlerContext) (*Outcome, error) {
	if lastReboot := snap.HostSnapshot.Row.LastRebootRequested; lastReboot != nil && lastReboot.RestartVerified != nil && !*lastReboot.RestartVerified {
		attempts := int32(0)
		if lastReboot.VerificationAttempts != nil {
			attempts = *lastReboot.VerificationAttempts
		}
		hostID := snap.HostSnapshot.ID

		client, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
		if err != nil {
			// Skip verification, continue with state transition.
			pushUpdateRestartVerificationStatus(hctx, hostID, *lastReboot, nil, 0)
			return nil, nil
		}
		found, err := checkRestartInLogs(ctx, client, lastReboot.Time)
		if err != nil {
			pushUpdateRestartVerificationStatus(hctx, hostID, *lastReboot, nil, 0)
			return nil, nil
		}
		if found {
			pushUpdateRestartVerificationStatus(hctx, hostID, *lastReboot, boolPtr(true), 0)
			return nil, nil
		}
		if attempts >= maxVerificationAttempts {
			bmc, err := hctx.Services.ConnectBMC(ctx, snap.HostSnapshot)
			if err != nil {
				return nil, err
			}
			if err := setPower(ctx, bmc, ResetForceRestart); err != nil {
				return nil, platformError("restart host", err)
			}
			pushUpdateRestartVerificationStatus(hctx, hostID, *lastReboot, nil, 0)
			return nil, nil
		}
		pushUpdateRestartVerificationStatus(hctx, hostID, *lastReboot, boolPtr(false), attempts+1)
		o := statecontroller.Wait[State](fmt.Sprintf("Waiting for %s force-restart verification - attempt %d/%d",
			hostID, attempts+1, maxVerificationAttempts))
		return &o, nil
	}

	var pendingMessage []string
	for _, dpu := range snap.DpuSnapshots {
		lastReboot := dpu.Row.LastRebootRequested
		if lastReboot == nil || lastReboot.RestartVerified == nil || *lastReboot.RestartVerified {
			continue
		}
		attempts := int32(0)
		if lastReboot.VerificationAttempts != nil {
			attempts = *lastReboot.VerificationAttempts
		}
		client, err := hctx.Services.ConnectBMC(ctx, dpu)
		if err != nil {
			pushUpdateRestartVerificationStatus(hctx, dpu.ID, *lastReboot, nil, 0)
			continue
		}
		found, err := checkRestartInLogs(ctx, client, lastReboot.Time)
		if err != nil {
			pushUpdateRestartVerificationStatus(hctx, dpu.ID, *lastReboot, nil, 0)
			continue
		}
		switch {
		case found:
			pushUpdateRestartVerificationStatus(hctx, dpu.ID, *lastReboot, boolPtr(true), 0)
		case attempts >= maxVerificationAttempts:
			bmc, err := hctx.Services.ConnectBMC(ctx, dpu)
			if err != nil {
				return nil, err
			}
			if err := setPower(ctx, bmc, ResetForceRestart); err != nil {
				return nil, platformError("reboot dpu", err)
			}
			pushUpdateRestartVerificationStatus(hctx, dpu.ID, *lastReboot, nil, 0)
		default:
			pushUpdateRestartVerificationStatus(hctx, dpu.ID, *lastReboot, boolPtr(false), attempts+1)
			pendingMessage = append(pendingMessage, fmt.Sprintf("DPU %s force-restart verification - attempt %d/%d",
				dpu.ID, attempts+1, maxVerificationAttempts))
		}
	}
	if len(pendingMessage) > 0 {
		o := statecontroller.Wait[State](strings.Join(pendingMessage, ", "))
		return &o, nil
	}
	return nil, nil
}

var specificResetKeywords = map[string]struct{}{
	"Server reset.":          {}, // HPE
	"Server power restored.": {}, // HPE
	"The server is restarted by chassis control command.": {}, // Lenovo
	"DPU Warm Reset":         {}, // Bluefield
	"BMC IP Address Deleted": {}, // Bluefield
	"The property ResetType was assigned the value 'ForceWarmReboot' due to modification by the service.": {}, // GB200
}

var genericResetKeywords = []string{"reset", "reboot", "restart", "power", "start"}

// checkRestartInLogs is check_restart_in_logs (handler.rs:3648).
func checkRestartInLogs(ctx context.Context, client *bmcexplorer.Actions, restartTime time.Time) (bool, error) {
	messages, err := bmcEventLogMessages(ctx, client, restartTime)
	if err != nil {
		return false, err
	}
	for _, message := range messages {
		if _, ok := specificResetKeywords[message]; ok {
			return true, nil
		}
		lower := strings.ToLower(message)
		for _, keyword := range genericResetKeywords {
			if strings.Contains(lower, keyword) {
				return true, nil
			}
		}
	}
	return false, nil
}
