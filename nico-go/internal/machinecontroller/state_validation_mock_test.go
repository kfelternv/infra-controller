package machinecontroller

import (
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Tests of the Redfish branches of the BomValidating, Validation and Failed
// states against the bmc-mock's DGXH100 host.

func vMockHost(t *testing.T, edit func(*SiteConfig)) (*fixture, *testHost, *bmcexplorer.Actions) {
	t.Helper()
	f, site := newMockFixture(t)
	if edit != nil {
		edit(&f.site)
	}
	mh := site.mockHostWithDpus(t, "DGXH100", 1, 0)
	h := f.newMockHost(site, mh, machinemodel.ManagedHostStateCreated{})
	bmc := f.bmcClient(mh.host)
	vMockPowerOn(t, bmc)
	return f, h, bmc
}

func vMockPower(t *testing.T, bmc *bmcexplorer.Actions) string {
	t.Helper()
	state, err := powerState(bg, bmc)
	if err != nil {
		t.Fatalf("power state: %v", err)
	}
	return powerStateName(state)
}

// vMockPowerOn is the precondition of every test here: the host is On.
func vMockPowerOn(t *testing.T, bmc *bmcexplorer.Actions) {
	t.Helper()
	if vMockPower(t, bmc) == "On" {
		return
	}
	if err := setPower(bg, bmc, ResetOn); err != nil {
		t.Fatalf("power on: %v", err)
	}
	vMockWaitPower(t, bmc, "On")
}

func vMockWaitPower(t *testing.T, bmc *bmcexplorer.Actions, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := vMockPower(t, bmc)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("power state = %s, want %s", got, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func vMockPowerOff(t *testing.T, bmc *bmcexplorer.Actions) {
	t.Helper()
	if vMockPower(t, bmc) == "Off" {
		return
	}
	if err := setPower(bg, bmc, ResetForceOff); err != nil {
		t.Fatalf("power off: %v", err)
	}
	vMockWaitPower(t, bmc, "Off")
}

// The DGXH100 host is one Core restarts over IPMI (needs_ipmi_restart: an
// Nvidia BMC with a "DGX" system and a "BMC" manager). The shared power
// code does not port the IPMI restart, so a ForceRestart of the host while
// it is On stops with this error. The tests below exercise the reboot
// branches from a powered-off host, where handler_host_power_control turns
// the restart into a Redfish power-on.
const vIpmiNotPorted = "not ported to nico-go: IPMI chassis restart"

// vRunPastVerification runs iterations until the pass is not consumed by
// the shared restart verification (handle_restart_verification), which
// waits a bounded number of passes after every ForceRestart.
func vRunPastVerification(t *testing.T, f *fixture, h *testHost) {
	t.Helper()
	for i := 0; i < 12; i++ {
		f.run(h)
		o := h.outcome()
		if o.Outcome != statecontroller.OutcomeWait || !strings.Contains(o.Reason, "force-restart verification") {
			return
		}
		t.Logf("restart verification pass: %s", o.Reason)
	}
	t.Fatalf("restart verification did not finish: %+v", h.outcome())
}

func vLastReboot(h *testHost) *machinemodel.MachineLastRebootRequested {
	return h.snapshot().HostSnapshot.Row.LastRebootRequested
}

// Machine validation enabled: RebootHost restarts the host, MachineValidating
// waits for the RebootCompleted and MachineValidationCompleted RPCs, then
// restarts the host again and moves to Discovered.
func TestValidationMockMachineValidationEnabled(t *testing.T) {
	f, h, bmc := vMockHost(t, func(s *SiteConfig) { s.Validation.MachineValidation.Enabled = true })
	id := vNewRun(h, machinedb.MachineValidationDiscovery)
	reboot := vVal(machinemodel.MachineValidatingStateRebootHost{ValidationID: id})
	mv := vVal(machinemodel.MachineValidatingStateMachineValidating{Context: "Discovery", ID: id, Completed: 1, Total: 1, IsEnabled: true})

	// Host On: the restart would go over IPMI.
	h.setState(reboot, time.Now())
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantError(h, vIpmiNotPorted)

	// Host Off: the restart is a power-on.
	vMockPowerOff(t, bmc)
	before := time.Now().Add(-time.Second)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(mv)
	h.wantLastHistory(mv)
	first := vLastReboot(h)
	if first == nil || first.Mode != machinemodel.MachineLastRebootRequestedModePowerOn || first.Time.Before(before) {
		t.Fatalf("last_reboot_requested = %+v, want a PowerOn recorded by this pass", first)
	}
	vMockWaitPower(t, bmc, "On")

	// Not rebooted yet: the boot config is inspected before the reboot is
	// paced (the pacing itself is tested on a host without a boot NIC).
	_, version := h.state()
	vRunPastVerification(t, f, h)
	h.wantState(mv)
	if _, after := h.state(); after != version {
		t.Fatal("state version changed while waiting for the reboot")
	}
	// bmcexplorer does not port is_bios_setup for the Viking BMC, so the
	// inspection stops the host here instead of being tolerated.
	vWantError(h, "is_bios_setup", "not ported to nico-go")

	// RebootCompleted RPC.
	if err := machinedb.UpdateRebootTime(bg, f.pool, h.host.MachineID); err != nil {
		t.Fatal(err)
	}
	vRunPastVerification(t, f, h)
	h.wantState(mv)
	vWantHeld(h, statecontroller.OutcomeDoNothing)

	// MachineValidationCompleted RPC (mark_machine_validation_complete).
	if applied, err := machinedb.MachineValidationMarkComplete(bg, f.pool, h.host.MachineID, id, machinedb.MachineValidationStateSuccess); err != nil || !applied {
		t.Fatalf("mark complete: %v, %v", applied, err)
	}
	// Host On: IPMI again.
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantError(h, vIpmiNotPorted)

	vMockPowerOff(t, bmc)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(vDiscovered(false))
	h.wantLastHistory(vDiscovered(false))
	second := vLastReboot(h)
	if second == nil || !second.Time.After(first.Time) {
		t.Fatalf("last_reboot_requested = %+v, want a newer request than %+v", second, first)
	}
	vMockWaitPower(t, bmc, "On")
}

// BomValidating/UpdatingInventory reboots the host failure_retry_time after
// the state was entered and counts the attempt in the state.
func TestValidationMockUpdatingInventoryReboot(t *testing.T) {
	f, h, bmc := vMockHost(t, func(s *SiteConfig) { s.Validation.BomValidation.Enabled = true })
	start := vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery})
	vMockPowerOff(t, bmc)

	// Entered just under failure_retry_time ago: not yet.
	h.setState(start, time.Now().Add(-f.site.MachineStateController.FailureRetryTime+time.Minute))
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantHeld(h, statecontroller.OutcomeDoNothing)
	if vLastReboot(h) != nil {
		t.Fatal("a reboot was requested before failure_retry_time")
	}
	if got := vMockPower(t, bmc); got != "Off" {
		t.Fatalf("power = %s before failure_retry_time, want Off", got)
	}

	h.setState(start, time.Now().Add(-f.site.MachineStateController.FailureRetryTime-time.Minute))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	one := int64(1)
	want := vBom(machinemodel.BomValidatingUpdatingInventory{Context: machinemodel.BomValidatingContext{
		MachineValidationContext: vDiscovery.MachineValidationContext,
		RebootRetryCount:         &one,
	}})
	h.wantState(want)
	h.wantLastHistory(want)
	if r := vLastReboot(h); r == nil || r.Mode != machinemodel.MachineLastRebootRequestedModePowerOn {
		t.Fatalf("last_reboot_requested = %+v", r)
	}
	vMockWaitPower(t, bmc, "On")

	// The next attempt is paced from the request just made.
	_, version := h.state()
	vRunPastVerification(t, f, h)
	h.wantState(want)
	if _, after := h.state(); after != version {
		t.Fatal("state version changed")
	}
	vWantHeld(h, statecontroller.OutcomeDoNothing)
}

// Failed/Discovery: the first pass reboots at once, later reboots wait
// failure_retry_time after the last request, every fourth attempt powers
// the host off, and a powered-off host is powered on after power_down_wait.
func TestValidationMockFailedDiscoveryRetries(t *testing.T) {
	f, h, bmc := vMockHost(t, nil)
	cfg := f.site.MachineStateController
	state, details := vFailed(machinemodel.FailureCauseDiscovery{Err: "scout failed"}, machinemodel.FailureSourceScout{}, h.host.MachineID, 0)
	vSetFailure(h, h.host.MachineID, details)
	failed := func(retry uint32) machinemodel.ManagedHostState {
		s := state
		s.RetryCount = retry
		return s
	}
	age := func(mode machinemodel.MachineLastRebootRequestedMode, by time.Duration) {
		if err := machinedb.UpdateRebootRequestedExplicitTime(bg, f.pool, h.host.MachineID, mode, time.Now().UTC().Add(-by)); err != nil {
			t.Fatal(err)
		}
	}

	// retry_count 0: reboot immediately (the host is Off: power-on).
	vMockPowerOff(t, bmc)
	h.setState(failed(0), time.Now())
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(failed(1))
	h.wantLastHistory(failed(1))
	if r := vLastReboot(h); r == nil || r.Mode != machinemodel.MachineLastRebootRequestedModePowerOn {
		t.Fatalf("last_reboot_requested = %+v", r)
	}
	vMockWaitPower(t, bmc, "On")

	// retry_count 1: not before failure_retry_time after that request.
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(failed(1))
	vWantHeld(h, statecontroller.OutcomeDoNothing)

	// The last request is failure_retry_time old (recorded with the setter
	// the power control uses): the host is rebooted again. It is Off, so
	// the reboot is a power-on.
	vMockPowerOff(t, bmc)
	h.setState(failed(1), time.Now().Add(-cfg.FailureRetryTime-10*time.Minute))
	age(machinemodel.MachineLastRebootRequestedModePowerOn, cfg.FailureRetryTime+time.Minute)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(failed(2))
	if r := vLastReboot(h); r == nil || time.Since(r.Time) > time.Minute {
		t.Fatalf("last_reboot_requested = %+v, want a new request", r)
	}
	vMockWaitPower(t, bmc, "On")

	// The same pass with the host On would restart it over IPMI.
	h.setState(failed(2), time.Now().Add(-cfg.FailureRetryTime-10*time.Minute))
	age(machinemodel.MachineLastRebootRequestedModePowerOn, cfg.FailureRetryTime+time.Minute)
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantError(h, vIpmiNotPorted)

	// retry_count 4 is a power-cycle attempt: the host is forced off.
	h.setState(failed(4), time.Now().Add(-cfg.FailureRetryTime-10*time.Minute))
	age(machinemodel.MachineLastRebootRequestedModePowerOn, cfg.FailureRetryTime+time.Minute)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(failed(5))
	if r := vLastReboot(h); r == nil || r.Mode != machinemodel.MachineLastRebootRequestedModePowerOff {
		t.Fatalf("last_reboot_requested = %+v, want PowerOff", r)
	}
	vMockWaitPower(t, bmc, "Off")

	// Powered off: nothing until power_down_wait has passed.
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantHeld(h, statecontroller.OutcomeDoNothing)
	if got := vMockPower(t, bmc); got != "Off" {
		t.Fatalf("power = %s before power_down_wait, want Off", got)
	}

	age(machinemodel.MachineLastRebootRequestedModePowerOff, cfg.PowerDownWait+time.Second)
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(failed(5))
	vWantHeld(h, statecontroller.OutcomeDoNothing)
	vMockWaitPower(t, bmc, "On")
	if r := vLastReboot(h); r == nil || r.Mode != machinemodel.MachineLastRebootRequestedModePowerOn {
		t.Fatalf("last_reboot_requested = %+v, want PowerOn", r)
	}
}

// The boot-repair states and the BIOS recovery of Failed against the
// DGXH100 BMC.
func TestValidationMockBootRepairStates(t *testing.T) {
	f, h, bmc := vMockHost(t, func(s *SiteConfig) { s.Validation.MachineValidation.Enabled = true })
	id := vNewRun(h, machinedb.MachineValidationDiscovery)

	step := func(name string, state machinemodel.ManagedHostState) statecontroller.PersistentStateHandlerOutcome {
		h.setState(state, time.Now())
		f.run(h)
		o := h.outcome()
		after, _ := h.state()
		t.Logf("%s: outcome=%s reason=%q err=%q -> %s", name, o.Outcome, o.Reason, o.Err, stateJSON(t, after))
		return o
	}

	// PrepareBootRepair reads the lockdown status, which bmcexplorer does
	// not port for the Viking BMC.
	prepare := vVal(machinemodel.MachineValidatingStatePrepareBootRepair{ValidationID: id})
	step("PrepareBootRepair", prepare)
	h.wantState(prepare)
	vWantError(h, "not ported to nico-go", "lockdown_status")

	// UnlockForBootRepair/DisableLockdown: set_lockdown(Bmc, Disabled); not
	// a Supermicro, so straight to the boot config check.
	step("UnlockForBootRepair/DisableLockdown", vVal(machinemodel.MachineValidatingStateUnlockForBootRepair{
		ValidationID: id, UnlockHostState: machinemodel.UnlockHostStateDisableLockdown{}}))
	h.wantOutcome(statecontroller.OutcomeTransition)
	check := vVal(machinemodel.MachineValidatingStateCheckBootConfigForRepair{ValidationID: id})
	h.wantState(check)

	// CheckBootConfigForRepair: the DPU has not reported since the state
	// was entered.
	step("CheckBootConfigForRepair", check)
	h.wantState(check)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for DPUs to come up.")

	// LockAfterBootRepair: set_lockdown(Bmc, Enabled), back to RebootHost.
	step("LockAfterBootRepair", vVal(machinemodel.MachineValidatingStateLockAfterBootRepair{ValidationID: id}))
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(vVal(machinemodel.MachineValidatingStateRebootHost{ValidationID: id}))

	// UnlockForBootRepair/RebootHost: host_power_control(ForceRestart)
	// directly over Redfish.
	vMockPowerOn(t, bmc)
	step("UnlockForBootRepair/RebootHost", vVal(machinemodel.MachineValidatingStateUnlockForBootRepair{
		ValidationID: id, UnlockHostState: machinemodel.UnlockHostStateRebootHost{}}))
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(vVal(machinemodel.MachineValidatingStateUnlockForBootRepair{
		ValidationID: id, UnlockHostState: machinemodel.UnlockHostStateWaitForUefiBoot{}}))
	if r := vLastReboot(h); r == nil || r.Mode != machinemodel.MachineLastRebootRequestedModeReboot || time.Since(r.Time) > time.Minute {
		t.Fatalf("last_reboot_requested = %+v", r)
	}

	// Failed/BiosSetupFailed recovery reads the BIOS setup.
	f.exec("UPDATE machines SET last_reboot_requested = NULL WHERE id = $1", h.host.String())
	state, details := vFailed(machinemodel.FailureCauseBiosSetupFailed{Err: "bios"}, vArea(machinemodel.StateMachineAreaHostInit), h.host.MachineID, 0)
	vSetFailure(h, h.host.MachineID, details)
	step("Failed/BiosSetupFailed", state)
	h.wantState(state)
	vWantError(h, "is_bios_setup", "not ported to nico-go")
	vMockWaitPower(t, bmc, "On")
}
