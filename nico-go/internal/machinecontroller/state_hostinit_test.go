package machinecontroller

import (
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Tests of the HostInit and WaitingForCleanup branches that make no Redfish
// call, on hosts whose BMCs are not reachable. The Redfish branches are in
// state_hostinit_mock_test.go.

func hostinitState(ms machinemodel.MachineState) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateHostInit{MachineState: ms}
}

func hostinitLockdown(state machinemodel.LockdownState, mode machinemodel.LockdownMode) machinemodel.ManagedHostState {
	return hostinitState(machinemodel.MachineStateWaitingForLockdown{LockdownInfo: machinemodel.LockdownInfo{State: state, Mode: mode}})
}

func hostinitUefi(jid *string, version *uint32, state machinemodel.UefiSetupState) machinemodel.ManagedHostState {
	return hostinitState(machinemodel.MachineStateUefiSetup{UefiSetupInfo: machinemodel.UefiSetupInfo{
		UefiPasswordJid: jid, CredentialVersion: version, UefiSetupState: state,
	}})
}

func hostinitMatchingSku() machinemodel.ManagedHostState {
	discovery := machinemodel.MachineValidationContextDiscovery
	return machinemodel.ManagedHostStateBomValidating{BomValidatingState: machinemodel.BomValidatingMatchingSku{
		Context: machinemodel.BomValidatingContext{MachineValidationContext: &discovery},
	}}
}

// hostinitWantNoMove asserts the state and its version did not change.
func hostinitWantNoMove(t *testing.T, h *testHost, state machinemodel.ManagedHostState, before interface{ String() string }) {
	t.Helper()
	h.wantState(state)
	if _, after := h.state(); after.String() != before.String() {
		t.Fatalf("state version changed: %s -> %s", before, after)
	}
}

// One iteration of each branch that only reads the snapshot: the transition
// (or its absence), the outcome and the history row.
func TestHostinitSnapshotOnlyBranches(t *testing.T) {
	f := newFixture(t)
	old := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	for _, c := range []struct {
		name    string
		dpus    int
		state   machinemodel.ManagedHostState
		entered time.Time
		prepare func(h *testHost)
		// want nil: no transition; kind and text describe the outcome.
		want machinemodel.ManagedHostState
		kind string
		text []string
	}{
		{name: "Init is an invalid host state", dpus: 2,
			state: hostinitState(machinemodel.MachineStateInit{}),
			kind:  statecontroller.OutcomeError, text: []string{"invalid host state"}},
		{name: "SetBootOrder without info gets the initial info", dpus: 2,
			state: hostinitState(machinemodel.MachineStateSetBootOrder{}),
			want: hostinitState(machinemodel.MachineStateSetBootOrder{SetBootOrderInfo: &machinemodel.SetBootOrderInfo{
				SetBootOrderState: machinemodel.SetBootOrderStateSetBootOrder{},
			}})},
		{name: "Measuring without attestation goes to SpdmMeasuring", dpus: 2,
			state: hostinitState(machinemodel.MachineStateMeasuring{MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements}),
			want:  hostinitState(machinemodel.MachineStateSpdmMeasuring{SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{}})},
		{name: "SpdmMeasuring without spdm goes to WaitingForDiscovery", dpus: 2,
			state: hostinitState(machinemodel.MachineStateSpdmMeasuring{SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{}}),
			want:  hostinitState(machinemodel.MachineStateWaitingForDiscovery{})},

		{name: "onboard NICs: config not yet applied for 10s", dpus: 2,
			state: hostinitState(machinemodel.MachineStateDisableOnboardNics{DisableOnboardNicsState: machinemodel.DisableOnboardNicsStateWaitForConfigToBeApplied{}}),
			kind:  statecontroller.OutcomeWait, text: []string{"Waiting for onboard NIC configuration to be applied"}},
		{name: "onboard NICs: enabled for 10s, now disable", dpus: 2, entered: old(11 * time.Second),
			state: hostinitState(machinemodel.MachineStateDisableOnboardNics{DisableOnboardNicsState: machinemodel.DisableOnboardNicsStateWaitForConfigToBeApplied{}}),
			want:  hostinitState(machinemodel.MachineStateDisableOnboardNics{DisableOnboardNicsState: machinemodel.DisableOnboardNicsStateConfigureOnboardNics{Enable: false}})},
		{name: "onboard NICs: disabled for 10s, complete", dpus: 2, entered: old(11 * time.Second),
			state: hostinitState(machinemodel.MachineStateDisableOnboardNics{DisableOnboardNicsState: machinemodel.DisableOnboardNicsStateWaitForConfigToBeApplied{OnboardNicsDisabled: true}}),
			want:  hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0})},

		{name: "UefiSetup/LockdownHost (deprecated) goes to lockdown", dpus: 2,
			state: hostinitUefi(nil, nil, machinemodel.UefiSetupStateLockdownHost{}),
			want:  hostinitLockdown(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable)},
		{name: "UefiSetup/UnlockHost on a vendor that needs no unlock", dpus: 2,
			state: hostinitUefi(nil, nil, machinemodel.UefiSetupStateUnlockHost{}),
			want:  hostinitUefi(nil, nil, machinemodel.UefiSetupStateSetUefiPassword{})},
		{name: "UefiSetup/WaitForPasswordJobScheduled without a job keeps the version", dpus: 2,
			state: hostinitUefi(nil, ptr(uint32(3)), machinemodel.UefiSetupStateWaitForPasswordJobScheduled{}),
			want:  hostinitUefi(nil, ptr(uint32(3)), machinemodel.UefiSetupStatePowercycleHost{})},
		{name: "UefiSetup/SetUefiPassword without the site credential", dpus: 2,
			state: hostinitUefi(nil, nil, machinemodel.UefiSetupStateSetUefiPassword{}),
			kind:  statecontroller.OutcomeError, text: []string{"site UEFI credential ", " is not set"}},

		{name: "lockdown: SetLockdown Enable with disable_lockdown skips to BomValidating", dpus: 2,
			state: hostinitLockdown(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable),
			prepare: func(h *testHost) {
				h.f.exec(`UPDATE machines SET host_profile = '{"disable_lockdown":true}'::jsonb WHERE id = $1`, h.host.String())
			},
			want: hostinitMatchingSku()},
		{name: "lockdown: forced wait for the DPUs to go down", dpus: 2, entered: old(4 * time.Minute),
			state: hostinitLockdown(machinemodel.LockdownStateTimeWaitForDPUDown, machinemodel.LockdownModeEnable),
			kind:  statecontroller.OutcomeWait, text: []string{"Forced wait of PT300S for DPU to power down"}},
		{name: "lockdown: dpu_wait_time passed", dpus: 2, entered: old(5*time.Minute + time.Second),
			state: hostinitLockdown(machinemodel.LockdownStateTimeWaitForDPUDown, machinemodel.LockdownModeDisable),
			want:  hostinitLockdown(machinemodel.LockdownStateWaitForDPUUp, machinemodel.LockdownModeDisable)},
		{name: "lockdown: zero-DPU host, Enable, completes without waiting", dpus: 0,
			state: hostinitLockdown(machinemodel.LockdownStateTimeWaitForDPUDown, machinemodel.LockdownModeEnable),
			want:  hostinitMatchingSku()},
		{name: "lockdown: zero-DPU host, Disable, polls the status", dpus: 0,
			state: hostinitLockdown(machinemodel.LockdownStateTimeWaitForDPUDown, machinemodel.LockdownModeDisable),
			want:  hostinitLockdown(machinemodel.LockdownStatePollingLockdownStatus, machinemodel.LockdownModeDisable)},

		{name: "Discovered with skip_reboot_wait goes to Ready", dpus: 2,
			state: hostinitState(machinemodel.MachineStateDiscovered{SkipRebootWait: true}),
			want:  machinemodel.ManagedHostStateReady{}},
		{name: "WaitingForDiscovery of a never cleaned host detours to cleanup", dpus: 2,
			state: hostinitState(machinemodel.MachineStateWaitingForDiscovery{}),
			want: machinemodel.ManagedHostStateWaitingForCleanup{
				CleanupState: machinemodel.CleanupStateInit{}, CleanupContext: machinemodel.CleanupContextInitialDiscovery,
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			orig := f.t
			f.t = t
			defer func() { f.t = orig }()
			h := f.newFakeHost(c.dpus, c.state)
			entered := c.entered
			if entered.IsZero() {
				entered = time.Now()
			}
			before := h.setState(c.state, entered)
			if c.prepare != nil {
				c.prepare(h)
			}
			f.run(h)
			if c.want == nil {
				hostinitWantNoMove(t, h, c.state, before)
				if c.kind == statecontroller.OutcomeError {
					hostinitWantError(t, h, c.text...)
				} else {
					h.wantOutcome(c.kind, c.text...)
				}
				return
			}
			h.wantState(c.want)
			h.wantOutcome(statecontroller.OutcomeTransition)
			h.wantLastHistory(c.want)
		})
	}
}

// The not-ported branches stop the host with an error naming the branch.
func TestHostinitNotPortedBranches(t *testing.T) {
	for _, c := range []struct {
		name  string
		site  func(s *SiteConfig)
		state machinemodel.ManagedHostState
		text  string
	}{
		{"Measuring with attestation", func(s *SiteConfig) { s.AttestationEnabled = true },
			hostinitState(machinemodel.MachineStateMeasuring{MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements}),
			"HostInit/Measuring with attestation_enabled"},
		{"SpdmMeasuring with spdm", func(s *SiteConfig) { s.SpdmEnabled = true },
			hostinitState(machinemodel.MachineStateSpdmMeasuring{SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{}}),
			"HostInit/SpdmMeasuring with spdm_enabled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.site(&f.site)
			h := f.newFakeHost(1, c.state)
			f.run(h)
			h.wantState(c.state)
			hostinitWantError(t, h, "not ported to nico-go", c.text)
		})
	}
}

// WaitForPasswordJobCompletion without a job: the transition to lockdown
// commits bios_password_set_time and the host_uefi enrollment row in the
// same transaction.
func TestHostinitUefiPasswordCompletionRecordsEnrollment(t *testing.T) {
	f := newFixture(t)
	for _, version := range []*uint32{ptr(uint32(0)), nil} {
		state := hostinitUefi(nil, version, machinemodel.UefiSetupStateWaitForPasswordJobCompletion{})
		h := f.newFakeHost(2, state)
		if set := scalar[bool](f, "SELECT bios_password_set_time IS NOT NULL FROM machines WHERE id = $1", h.host.String()); set {
			t.Fatal("bios_password_set_time is set before the state ran")
		}
		f.run(h)
		want := hostinitLockdown(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable)
		h.wantState(want)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantLastHistory(want)
		if set := scalar[bool](f, "SELECT bios_password_set_time > now() - interval '1 minute' FROM machines WHERE id = $1", h.host.String()); !set {
			t.Fatal("bios_password_set_time was not set")
		}
		got := scalar[*int32](f, "SELECT current_version FROM device_credential_rotation WHERE device_mac = $1::macaddr AND credential_type = 'host_uefi'", h.hostBMC.mac.String())
		switch {
		case version == nil && got != nil:
			t.Fatalf("current_version = %d, want NULL for an unknown version", *got)
		case version != nil && (got == nil || uint32(*got) != *version):
			t.Fatalf("current_version = %v, want %d", got, *version)
		}
	}
}

// WaitingForDiscovery after the cleanup detour: no transition until scout's
// discovery is newer than the state, then UefiSetup.
func TestHostinitWaitingForDiscoveryWaitsForScout(t *testing.T) {
	f := newFixture(t)
	state := hostinitState(machinemodel.MachineStateWaitingForDiscovery{})
	h := f.newFakeHost(2, state)
	// Cleaned and discovered before the state was entered.
	for _, set := range []func() error{
		func() error { return machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID) },
		func() error { return machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID) },
	} {
		if err := set(); err != nil {
			t.Fatal(err)
		}
	}
	before := h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "Will attempt next reboot at ")
	if got := hostinitRebootRequested(h); got != "" {
		t.Fatalf("last_reboot_requested = %s while waiting for discovery", got)
	}

	if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	want := hostinitUefi(nil, nil, machinemodel.UefiSetupStateSetUefiPassword{})
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)
}

// Discovered: no transition until scout's RebootCompleted is newer than the
// state; then Ready, or BootConfiguring while the desired boot interface is
// not verified.
func TestHostinitDiscoveredWaitsForReboot(t *testing.T) {
	f := newFixture(t)
	state := hostinitState(machinemodel.MachineStateDiscovered{})

	h := f.newFakeHost(2, state)
	before := h.setState(state, time.Now().Add(-time.Second))
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for scout to call RebootCompleted grpc. ")
	if err := machinedb.UpdateRebootTime(bg, f.pool, h.host.MachineID); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	h.wantState(machinemodel.ManagedHostStateReady{})
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(machinemodel.ManagedHostStateReady{})

	// A pending desired boot interface sends the host to convergence.
	h = f.newFakeHost(2, state)
	target := machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: machinemodel.MAC{2, 0, 0, 0, 0, 1}}
	if _, err := machinedb.SetDesiredBootInterface(bg, f.pool, h.host, target, machinemodel.BootInterfaceSelectionSourceOperator); err != nil {
		t.Fatal(err)
	}
	desired := h.snapshot().HostSnapshot.DesiredBootInterface
	if desired == nil {
		t.Fatal("no desired boot interface after SetDesiredBootInterface")
	}
	h.setState(state, time.Now().Add(-time.Second))
	if err := machinedb.UpdateRebootTime(bg, f.pool, h.host.MachineID); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	want := machinemodel.ManagedHostStateBootConfiguring{
		DesiredVersion:       desired.Version,
		DesiredBootInterface: desired.Value,
		BootConfigState:      machinemodel.ReadyBootConfigStatePrepare{},
	}
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)
}
