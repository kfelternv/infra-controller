package machinecontroller

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Tests of the HostInit and WaitingForCleanup branches that talk to the BMC,
// against the simulated GB200 with two DPUs. BMC state is shared between
// tests and runs, so each test sets what it needs first.

// hostinitMock is the simulated host this area's Redfish tests use.
func hostinitMock(t *testing.T) (*fixture, *mockSite, mockHost, *bmcexplorer.Actions) {
	t.Helper()
	f, site := newMockFixture(t)
	mh := site.mockHostWithDpus(t, "GB200", 2, 1)
	// The site-wide host UEFI password SetUefiPassword reads.
	if err := site.store.SetCredentials(bg, secrets.HostUefiSiteDefault(0), secrets.NewCredentials("", "site-uefi-password")); err != nil {
		t.Fatal(err)
	}
	return f, site, mh, f.bmcClient(mh.host)
}

// hostinitZeroDpuHost is a managed host without DPUs on the simulated BMC.
func hostinitZeroDpuHost(f *fixture, site *mockSite, mh mockHost, state machinemodel.ManagedHostState) *testHost {
	return f.newHost(hostSpec{state: state, hostBMC: mh.host, reports: site.reports})
}

var hostinitMacNode = regexp.MustCompile(`MAC\(([0-9A-Fa-f]{12})`)

// hostinitMockBootMacs returns the MACs of the simulated host's HTTP IPv4
// boot options, in the order the BMC lists them.
func hostinitMockBootMacs(t *testing.T, bmc *bmcexplorer.Actions) []string {
	t.Helper()
	options, err := bmc.GetBootOptions(bg)
	if err != nil {
		t.Fatalf("GetBootOptions: %v", err)
	}
	var macs []string
	for _, id := range options {
		opt, err := bmc.GetBootOption(bg, path.Base(id))
		if err != nil {
			t.Fatalf("GetBootOption(%s): %v", id, err)
		}
		devicePath := ""
		if opt.UefiDevicePath != nil {
			devicePath = *opt.UefiDevicePath
		}
		if m := hostinitMacNode.FindStringSubmatch(devicePath); m != nil && strings.Contains(devicePath, "IPv4(") {
			hex := strings.ToUpper(m[1])
			macs = append(macs, fmt.Sprintf("%s:%s:%s:%s:%s:%s", hex[0:2], hex[2:4], hex[4:6], hex[6:8], hex[8:10], hex[10:12]))
		}
	}
	if len(macs) == 0 {
		t.Fatal("the simulated host has no HTTP IPv4 boot option with a MAC node")
	}
	return macs
}

// hostinitBootTarget is the Redfish boot target of a MAC.
func hostinitBootTarget(t *testing.T, mac string) explorermodel.MachineBootInterfaceTarget {
	t.Helper()
	parsed, err := nettype.ParseMAC(mac)
	if err != nil {
		t.Fatal(err)
	}
	return explorermodel.MachineBootInterfaceTarget{MacAddress: parsed}
}

// hostinitBootFirst makes the HTTP boot option of mac the first of the
// simulated host's boot order.
func hostinitBootFirst(t *testing.T, bmc *bmcexplorer.Actions, mac string) {
	t.Helper()
	if _, err := bmc.ConfigureBootOrder(bg, hostinitBootTarget(t, mac), 2); err != nil {
		t.Fatalf("ConfigureBootOrder(%s): %v", mac, err)
	}
	if first, err := bmc.BootOrderInEffect(bg, hostinitBootTarget(t, mac)); err != nil || !first {
		t.Fatalf("BootOrderInEffect(%s) after ConfigureBootOrder = %v, %v", mac, first, err)
	}
}

// hostinitUseMockBootNic gives the host's boot interface the MAC the
// simulated BMC lists an HTTP boot option for. The harness creates host
// interfaces with random MACs, which no boot option of the BMC matches.
func hostinitUseMockBootNic(t *testing.T, f *fixture, h *testHost, bmc *bmcexplorer.Actions) string {
	t.Helper()
	mac := hostinitMockBootMacs(t, bmc)[0]
	f.exec("UPDATE machine_interfaces SET mac_address = $1::macaddr WHERE machine_id = $2 AND primary_interface AND interface_type = 'Data'", mac, h.host.String())
	if got, ok := h.snapshot().BootInterfaceMac(); !ok || !strings.EqualFold(got.String(), mac) {
		t.Fatalf("boot interface MAC = %s, %v; want %s", got, ok, mac)
	}
	return mac
}

// hostinitPower puts the simulated host in a power state.
func hostinitPower(t *testing.T, bmc *bmcexplorer.Actions, want bmcexplorer.PowerState) {
	t.Helper()
	action := ResetOn
	if want == bmcexplorer.PowerStateOff {
		action = ResetForceOff
	}
	last := ""
	for i := 0; i < 60; i++ {
		state, err := bmc.PowerState(bg)
		if err != nil {
			t.Fatalf("PowerState: %v", err)
		}
		if state != nil && *state == want {
			return
		}
		if state != nil {
			last = string(*state)
		}
		// A restarted host reports Off, then PoweringOn, then On: power-on
		// is only sent to a host that is off.
		if i%10 == 0 && (want == bmcexplorer.PowerStateOff || last == string(bmcexplorer.PowerStateOff)) {
			if err := setPower(bg, bmc, action); err != nil {
				t.Logf("setPower(%s) while the host is %s: %v", action, last, err)
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the simulated host did not reach power state %s (last %s)", want, last)
}

func hostinitPowerIs(t *testing.T, bmc *bmcexplorer.Actions) bmcexplorer.PowerState {
	t.Helper()
	state, err := bmc.PowerState(bg)
	if err != nil || state == nil {
		t.Fatalf("PowerState = %v, %v", state, err)
	}
	return *state
}

// hostinitWantError asserts the persisted outcome is an error containing
// each of contains.
func hostinitWantError(t *testing.T, h *testHost, contains ...string) {
	t.Helper()
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError {
		t.Fatalf("outcome = %s (%q), want error", o.Outcome, o.Reason)
	}
	for _, c := range contains {
		if !strings.Contains(o.Err, c) {
			t.Fatalf("error = %q, want it to contain %q", o.Err, c)
		}
	}
}

func hostinitRebootRequestedTime(h *testHost) string {
	return scalar[string](h.f, "SELECT coalesce(last_reboot_requested->>'time', '') FROM machines WHERE id = $1", h.host.String())
}

func hostinitRebootRequested(h *testHost) string {
	return scalar[string](h.f, "SELECT coalesce(last_reboot_requested::text, '') FROM machines WHERE id = $1", h.host.String())
}

// hostinitSettle waits for a restarted simulated host to report On again
// (it reports Off, then PoweringOn); it sends nothing.
func hostinitSettle(t *testing.T, bmc *bmcexplorer.Actions) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if state, err := bmc.PowerState(bg); err == nil && state != nil && *state == bmcexplorer.PowerStateOn {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("the simulated host did not report On within 20s")
}

// hostinitWalk runs the host one iteration at a time until it reaches a
// state stop accepts, satisfying each wait the way the RPC handlers do, and
// returns the states it went through.
func hostinitWalk(t *testing.T, f *fixture, h *testHost, bmc *bmcexplorer.Actions, stop func(machinemodel.ManagedHostState) bool) []string {
	t.Helper()
	state, _ := h.state()
	seq := []string{stateJSON(t, state)}
	satisfied := ""
	for i := 0; i < 60; i++ {
		hostinitSettle(t, bmc)
		f.run(h)
		next, _ := h.state()
		nextJSON := stateJSON(t, next)
		o := h.outcome()
		t.Logf("iteration %2d: %s  ->  %s (%s%s)", i+1, seq[len(seq)-1], o.Outcome, o.Reason, o.Err)
		if nextJSON != seq[len(seq)-1] {
			seq = append(seq, nextJSON)
			satisfied = ""
			if stop(next) {
				return seq
			}
			continue
		}
		if o.Outcome != statecontroller.OutcomeWait {
			t.Fatalf("host stopped in %s with %s: %s%s", nextJSON, o.Outcome, o.Reason, o.Err)
		}
		if satisfied == nextJSON {
			t.Fatalf("host still waits in %s after its wait was satisfied: %s", nextJSON, o.Reason)
		}
		satisfied = nextJSON
		switch s := next.(type) {
		case machinemodel.ManagedHostStateWaitingForCleanup:
			if _, ok := s.CleanupState.(machinemodel.CleanupStateHostCleanup); !ok {
				t.Fatalf("unexpected wait in %s: %s", nextJSON, o.Reason)
			}
			// scout's CleanupMachineCompleted
			if err := machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID); err != nil {
				t.Fatal(err)
			}
		case machinemodel.ManagedHostStateHostInit:
			switch ms := s.MachineState.(type) {
			case machinemodel.MachineStateWaitingForDiscovery:
				// scout's DiscoveryCompleted
				if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
					t.Fatal(err)
				}
			case machinemodel.MachineStateDiscovered:
				// scout's RebootCompleted
				if err := machinedb.UpdateRebootTime(bg, f.pool, h.host.MachineID); err != nil {
					t.Fatal(err)
				}
			case machinemodel.MachineStateWaitingForLockdown:
				switch ms.LockdownInfo.State {
				case machinemodel.LockdownStateTimeWaitForDPUDown:
					// dpu_wait_time is not shortened: the state is made old.
					h.setState(next, time.Now().Add(-f.site.MachineStateController.DpuWaitTime-time.Second))
				case machinemodel.LockdownStateWaitForDPUUp:
					// forge-dpu-agent's RecordDpuNetworkStatus
					for _, dpu := range h.dpus {
						applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, dpu, machinemodel.MachineNetworkStatusObservation{MachineID: dpu, ObservedAt: time.Now().UTC()})
						if err != nil || !applied {
							t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
						}
					}
				default:
					t.Fatalf("unexpected wait in %s: %s", nextJSON, o.Reason)
				}
			default:
				t.Fatalf("unexpected wait in %s: %s", nextJSON, o.Reason)
			}
		default:
			t.Fatalf("unexpected wait in %s: %s", nextJSON, o.Reason)
		}
	}
	t.Fatalf("host did not finish in 60 iterations; states: %v", seq)
	return nil
}

func hostinitWantSequence(t *testing.T, got []string, want []machinemodel.ManagedHostState) {
	t.Helper()
	for i, s := range want {
		if i >= len(got) || !sameJSON(got[i], stateJSON(t, s)) {
			gotAt := "(nothing)"
			if i < len(got) {
				gotAt = got[i]
			}
			t.Fatalf("state %d = %s, want %s\nwalked: %s", i, gotAt, stateJSON(t, s), strings.Join(got, "\n        "))
		}
	}
	if len(got) != len(want) {
		t.Fatalf("walked %d states, want %d\nwalked: %s", len(got), len(want), strings.Join(got, "\n        "))
	}
}

func hostinitSetBootOrder(state machinemodel.SetBootOrderState, retry uint32) machinemodel.ManagedHostState {
	return hostinitState(machinemodel.MachineStateSetBootOrder{SetBootOrderInfo: &machinemodel.SetBootOrderInfo{
		SetBootOrderState: state, RetryCount: retry,
	}})
}

func hostinitBiosJob(state machinemodel.BiosConfigState, jid *string, retry uint32) machinemodel.ManagedHostState {
	return hostinitState(machinemodel.MachineStateWaitingForBiosJob{BiosConfigInfo: machinemodel.BiosConfigInfo{
		BiosJobID: jid, BiosConfigState: state, RetryCount: retry,
	}})
}

func hostinitCleanup(state machinemodel.CleanupState, context machinemodel.CleanupContext) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: state, CleanupContext: context}
}

// hostinitIsBomValidating stops a walk at the state HostInit hands over to.
func hostinitIsBomValidating(s machinemodel.ManagedHostState) bool {
	_, ok := s.(machinemodel.ManagedHostStateBomValidating)
	return ok
}

// The walk: a GB200 with two DPUs from the first HostInit state DPUInit
// produces (HostInit/EnableIpmiOverLan, handler.rs:6306) with Core's default
// site config, one iteration at a time, to the state HostInit hands over to
// (BomValidating/MatchingSku). HostInit/Discovered is entered from the
// validation states, which other files own; the walk continues from it to
// Ready.
func TestHostinitMockWalk(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	h := f.newMockHost(site, mh, hostinitState(machinemodel.MachineStateEnableIpmiOverLan{}))
	mac := hostinitUseMockBootNic(t, f, h, bmc)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	// The host's boot option is not the first one, so SetBootOrder has to
	// write the boot order.
	macs := hostinitMockBootMacs(t, bmc)
	if len(macs) < 2 {
		t.Fatalf("the simulated host has one HTTP boot option (%v); cannot put another one first", macs)
	}
	hostinitBootFirst(t, bmc, macs[1])
	if err := bmc.SetIpmiOverLan(bg, false); err != nil {
		t.Fatalf("SetIpmiOverLan(false): %v", err)
	}

	seq := hostinitWalk(t, f, h, bmc, hostinitIsBomValidating)
	if enabled, err := bmc.IpmiOverLanEnabled(bg); err != nil || !enabled {
		t.Fatalf("IpmiOverLanEnabled after the walk = %v, %v", enabled, err)
	}
	if inEffect, err := bmc.InEffect(bg, nil); err != nil || !inEffect {
		t.Fatalf("platform settings in effect after the walk = %v, %v", inEffect, err)
	}
	if first, err := bmc.BootOrderInEffect(bg, hostinitBootTarget(t, mac)); err != nil || !first {
		t.Fatalf("the host's HTTP boot option is first after the walk = %v, %v", first, err)
	}
	if got := scalar[int](f, "SELECT count(*) FROM device_credential_rotation WHERE device_mac = $1::macaddr AND credential_type = 'host_uefi' AND current_version = 0", mh.host.mac.String()); got != 1 {
		t.Fatalf("host_uefi enrollment rows of the BMC = %d, want 1", got)
	}
	if set := scalar[bool](f, "SELECT bios_password_set_time IS NOT NULL FROM machines WHERE id = $1", h.host.String()); !set {
		t.Fatal("bios_password_set_time is not set after the walk")
	}
	hostinitWantSequence(t, seq, hostinitWalkWant(true))

	// Discovered: scout's RebootCompleted, then Ready.
	discovered := hostinitState(machinemodel.MachineStateDiscovered{})
	h.setState(discovered, time.Now())
	seq = hostinitWalk(t, f, h, bmc, func(s machinemodel.ManagedHostState) bool {
		_, ok := s.(machinemodel.ManagedHostStateReady)
		return ok
	})
	hostinitWantSequence(t, seq, []machinemodel.ManagedHostState{discovered, machinemodel.ManagedHostStateReady{}})
}

// The same walk for a host without DPUs, which enters HostInit at
// WaitingForPlatformConfiguration.
func TestHostinitMockZeroDpuWalk(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	h := hostinitZeroDpuHost(f, site, mh, hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0}))
	mac := hostinitUseMockBootNic(t, f, h, bmc)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	// The host's boot option is already first: SetBootOrder verifies
	// instead of writing.
	hostinitBootFirst(t, bmc, mac)
	seq := hostinitWalk(t, f, h, bmc, hostinitIsBomValidating)
	hostinitWantSequence(t, seq, hostinitWalkWant(false))
}

// hostinitWalkWant is the state sequence of the walk on the simulated GB200.
func hostinitWalkWant(twoDpus bool) []machinemodel.ManagedHostState {
	version := uint32(0)
	want := []machinemodel.ManagedHostState{}
	if twoDpus {
		want = append(want, hostinitState(machinemodel.MachineStateEnableIpmiOverLan{}))
	}
	want = append(want,
		hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0}),
		hostinitBiosJob(machinemodel.BiosConfigStateRebootHost{}, nil, 0),
		hostinitState(machinemodel.MachineStatePollingBiosSetup{RetryCount: 0}),
		hostinitSetBootOrder(machinemodel.SetBootOrderStateSetBootOrder{}, 0),
	)
	if twoDpus {
		// The boot order had to be written (the zero-DPU walk starts with
		// it in place).
		want = append(want,
			hostinitSetBootOrder(machinemodel.SetBootOrderStateWaitForSetBootOrderJobScheduled{}, 0),
			hostinitSetBootOrder(machinemodel.SetBootOrderStateRebootHost{}, 0),
			hostinitSetBootOrder(machinemodel.SetBootOrderStateWaitForSetBootOrderJobCompletion{}, 0),
		)
	}
	want = append(want,
		hostinitSetBootOrder(machinemodel.SetBootOrderStateCheckBootOrder{}, 0),
		hostinitState(machinemodel.MachineStateMeasuring{MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements}),
		hostinitState(machinemodel.MachineStateSpdmMeasuring{SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{}}),
		hostinitState(machinemodel.MachineStateWaitingForDiscovery{}),
		hostinitCleanup(machinemodel.CleanupStateInit{}, machinemodel.CleanupContextInitialDiscovery),
		hostinitCleanup(machinemodel.CleanupStateHostCleanup{}, machinemodel.CleanupContextInitialDiscovery),
		hostinitState(machinemodel.MachineStateWaitingForDiscovery{}),
		hostinitUefi(nil, nil, machinemodel.UefiSetupStateSetUefiPassword{}),
		hostinitUefi(nil, &version, machinemodel.UefiSetupStateWaitForPasswordJobScheduled{}),
		hostinitUefi(nil, &version, machinemodel.UefiSetupStatePowercycleHost{}),
		hostinitUefi(nil, &version, machinemodel.UefiSetupStateWaitForPasswordJobCompletion{}),
		hostinitLockdown(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeEnable),
		hostinitLockdown(machinemodel.LockdownStateTimeWaitForDPUDown, machinemodel.LockdownModeEnable),
	)
	if twoDpus {
		want = append(want,
			hostinitLockdown(machinemodel.LockdownStateWaitForDPUUp, machinemodel.LockdownModeEnable),
			hostinitLockdown(machinemodel.LockdownStatePollingLockdownStatus, machinemodel.LockdownModeEnable),
		)
	}
	return append(want, hostinitMatchingSku())
}

// WaitingForCleanup: Init keeps the context; HostCleanup does not move until
// scout's cleanup is newer than the state, then restarts the host and goes
// to the state the context names.
func TestHostinitMockWaitingForCleanup(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	cleanupContext := machinemodel.MachineValidationContextCleanup
	for _, c := range []struct {
		context machinemodel.CleanupContext
		want    machinemodel.ManagedHostState
	}{
		{machinemodel.CleanupContextInitialDiscovery, hostinitState(machinemodel.MachineStateWaitingForDiscovery{})},
		{machinemodel.CleanupContextDeprovision, machinemodel.ManagedHostStateBomValidating{BomValidatingState: machinemodel.BomValidatingUpdatingInventory{
			Context: machinemodel.BomValidatingContext{MachineValidationContext: &cleanupContext},
		}}},
		{machinemodel.CleanupContextReset, machinemodel.ManagedHostStateReset{ResetState: machinemodel.ResetStateDeletingCrs}},
	} {
		hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
		init := hostinitCleanup(machinemodel.CleanupStateInit{}, c.context)
		h := f.newMockHost(site, mh, init)
		f.run(h)
		hostCleanup := hostinitCleanup(machinemodel.CleanupStateHostCleanup{}, c.context)
		h.wantState(hostCleanup)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantLastHistory(hostCleanup)

		// Cleaned before the state was entered: still waiting, no reboot.
		if err := machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		before := h.setState(hostCleanup, time.Now())
		f.run(h)
		hostinitWantNoMove(t, h, hostCleanup, before)
		h.wantOutcome(statecontroller.OutcomeWait)
		t.Logf("%s HostCleanup wait reason: %s", c.context, h.outcome().Reason)
		if got := hostinitRebootRequested(h); got != "" {
			t.Fatalf("last_reboot_requested = %s while waiting for cleanup", got)
		}

		if err := machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		// A host that is still off from an earlier restart would be
		// powered on instead of restarted.
		hostinitSettle(t, bmc)
		f.run(h)
		h.wantState(c.want)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantLastHistory(c.want)
		if got := hostinitRebootRequested(h); !strings.Contains(got, "Reboot") {
			t.Fatalf("last_reboot_requested = %q after cleanup, want the restart", got)
		}
	}

	// A saved BOSS controller goes on to recreate its volume.
	boss := "AHCI.SL.6-1"
	state := hostinitCleanup(machinemodel.CleanupStateHostCleanup{BossControllerID: &boss}, machinemodel.CleanupContextDeprovision)
	h := f.newMockHost(site, mh, state)
	h.setState(state, time.Now().Add(-time.Second))
	if err := machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	createVolume := hostinitCleanup(machinemodel.CleanupStateCreateBossVolume{CreateBossVolumeContext: machinemodel.CreateBossVolumeContext{
		BossControllerID: boss, CreateBossVolumeState: machinemodel.CreateBossVolumeStateCreateBossVolume{}, Iteration: ptr(uint32(0)),
	}}, machinemodel.CleanupContextDeprovision)
	h.wantState(createVolume)
	h.wantOutcome(statecontroller.OutcomeTransition)

	// The BOSS states are not ported; DisableBIOSBMCLockdown is invalid in
	// Core too.
	f.run(h)
	h.wantState(createVolume)
	hostinitWantError(t, h, "not ported to nico-go", "WaitingForCleanup/CreateBossVolume")
	for state, text := range map[machinemodel.ManagedHostState][]string{
		hostinitCleanup(machinemodel.CleanupStateSecureEraseBoss{SecureEraseBossContext: machinemodel.SecureEraseBossContext{
			BossControllerID: boss, SecureEraseBossState: machinemodel.SecureEraseBossStateSecureEraseBoss{},
		}}, machinemodel.CleanupContextDeprovision): {"not ported to nico-go", "WaitingForCleanup/SecureEraseBoss"},
		hostinitCleanup(machinemodel.CleanupStateDisableBIOSBMCLockdown{}, machinemodel.CleanupContextDeprovision): {"invalid host state"},
	} {
		h.setState(state, time.Now())
		f.run(h)
		h.wantState(state)
		hostinitWantError(t, h, text...)
	}
}

// Boot order on a host whose boot NIC the BMC lists no boot option for: the
// write fails, the host is restarted once and the state waits; the next
// iteration retries without another restart. CheckBootOrder fails for 30
// minutes, then retries SetBootOrder until max_bios_config_retries.
func TestHostinitMockBootOrderFailures(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	if inEffect, err := bmc.InEffect(bg, nil); err != nil || !inEffect {
		t.Skipf("the simulated host's platform settings are not in effect (%v, %v); run TestHostinitMockWalk first", inEffect, err)
	}

	setBootOrder := hostinitSetBootOrder(machinemodel.SetBootOrderStateSetBootOrder{}, 0)
	h := f.newMockHost(site, mh, setBootOrder)
	before := h.setState(setBootOrder, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, setBootOrder, before)
	h.wantOutcome(statecontroller.OutcomeWait, "configuring the boot order failed: ", "; triggered host reboot: RebootStatus {\n    increase_retry_count: true,\n    status: \"Restarted host\",\n}")
	requested := hostinitRebootRequestedTime(h)
	if requested == "" || !strings.Contains(hostinitRebootRequested(h), "Reboot") {
		t.Fatalf("last_reboot_requested = %q, want the restart", hostinitRebootRequested(h))
	}
	f.run(h)
	hostinitWantNoMove(t, h, setBootOrder, before)
	h.wantOutcome(statecontroller.OutcomeWait, "configuring the boot order failed: ", "increase_retry_count: false")
	if got := hostinitRebootRequestedTime(h); got != requested {
		t.Fatalf("last_reboot_requested changed on the retry: %s -> %s", requested, got)
	}

	// CheckBootOrder.
	check := func(retry uint32) machinemodel.ManagedHostState {
		return hostinitSetBootOrder(machinemodel.SetBootOrderStateCheckBootOrder{}, retry)
	}
	before = h.setState(check(0), time.Now().Add(-29*time.Minute))
	f.run(h)
	hostinitWantNoMove(t, h, check(0), before)
	hostinitWantError(t, h, "boot order is not configured properly for host "+h.host.String()+" after SetBootOrder completed (retry_count: 0, max_retries: 3, time_in_state: 29 minutes)")

	h.setState(check(2), time.Now().Add(-31*time.Minute))
	f.run(h)
	retry := hostinitSetBootOrder(machinemodel.SetBootOrderStateSetBootOrder{}, 3)
	h.wantState(retry)
	h.wantLastHistory(retry)

	before = h.setState(check(3), time.Now().Add(-31*time.Minute))
	f.run(h)
	hostinitWantNoMove(t, h, check(3), before)
	hostinitWantError(t, h, "manual intervention required", "Boot order is not configured properly for host "+h.host.String()+" after SetBootOrder completed; automated boot-config convergence exhausted (retry_count: 3, max_retries: 3, time_in_state: 31 minutes)")

	// The job-less waits pass through; RebootHost restarts the host.
	for _, c := range []struct {
		from, to machinemodel.SetBootOrderState
	}{
		{machinemodel.SetBootOrderStateWaitForSetBootOrderJobScheduled{}, machinemodel.SetBootOrderStateRebootHost{}},
		{machinemodel.SetBootOrderStateWaitForSetBootOrderJobCompletion{}, machinemodel.SetBootOrderStateCheckBootOrder{}},
	} {
		h.setState(hostinitSetBootOrder(c.from, 1), time.Now())
		f.run(h)
		h.wantState(hostinitSetBootOrder(c.to, 1))
		h.wantOutcome(statecontroller.OutcomeTransition)
	}

	// A job id the BMC cannot report on.
	jid := "JID_0000000001"
	withJob := func(state machinemodel.SetBootOrderState) machinemodel.ManagedHostState {
		return hostinitState(machinemodel.MachineStateSetBootOrder{SetBootOrderInfo: &machinemodel.SetBootOrderInfo{
			SetBootOrderJid: &jid, SetBootOrderState: state,
		}})
	}
	state := withJob(machinemodel.SetBootOrderStateWaitForSetBootOrderJobCompletion{})
	before = h.setState(state, time.Now().Add(-4*time.Minute))
	f.run(h)
	o := h.outcome()
	t.Logf("WaitForSetBootOrderJobCompletion with a job, 4 minutes: %s %s%s", o.Outcome, o.Reason, o.Err)
	if o.Outcome == statecontroller.OutcomeError {
		hostinitWantNoMove(t, h, state, before)
		h.setState(state, time.Now().Add(-6*time.Minute))
		f.run(h)
		got, _ := h.state()
		t.Logf("WaitForSetBootOrderJobCompletion with a job, 6 minutes: %s", stateJSON(t, got))
		info := got.(machinemodel.ManagedHostStateHostInit).MachineState.(machinemodel.MachineStateSetBootOrder).SetBootOrderInfo
		failure, ok := info.SetBootOrderState.(machinemodel.SetBootOrderStateHandleJobFailure)
		if !ok || !strings.HasPrefix(failure.Failure, "Job "+jid+" lookup failed: ") || failure.PowerState != machinemodel.PowerStateOff || info.SetBootOrderJid != nil {
			t.Fatalf("state after a lost job = %s", stateJSON(t, got))
		}
	}
}

// The BIOS job states without a vendor job, and their failure handling up
// to the BMC reset (which is not sent to the shared simulated BMC).
func TestHostinitMockBiosJob(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)

	// A job-polling state without a job id is an error.
	state := hostinitBiosJob(machinemodel.BiosConfigStateWaitForBiosJobScheduled{}, nil, 0)
	h := f.newMockHost(site, mh, state)
	hostinitUseMockBootNic(t, f, h, bmc)
	f.run(h)
	h.wantState(state)
	hostinitWantError(t, h, "WaitForBiosJobScheduled requires bios_job_id for host "+h.host.String())

	// A job the BMC cannot report on: an error for five minutes, then the
	// recovery state with one more retry.
	jid := "JID_0000000002"
	state = hostinitBiosJob(machinemodel.BiosConfigStateWaitForBiosJobCompletion{}, &jid, 1)
	before := h.setState(state, time.Now().Add(-4*time.Minute))
	f.run(h)
	o := h.outcome()
	t.Logf("WaitForBiosJobCompletion with a job, 4 minutes: %s %s%s", o.Outcome, o.Reason, o.Err)
	if o.Outcome == statecontroller.OutcomeError {
		hostinitWantNoMove(t, h, state, before)
		h.setState(state, time.Now().Add(-6*time.Minute))
		f.run(h)
		got, _ := h.state()
		t.Logf("WaitForBiosJobCompletion with a job, 6 minutes: %s", stateJSON(t, got))
		info := got.(machinemodel.ManagedHostStateHostInit).MachineState.(machinemodel.MachineStateWaitingForBiosJob).BiosConfigInfo
		failure, ok := info.BiosConfigState.(machinemodel.BiosConfigStateHandleBiosJobFailure)
		if !ok || !strings.HasPrefix(failure.Failure, "BIOS config job "+jid+" lookup failed after 6 min: ") || failure.PowerState != machinemodel.PowerStateOff || info.RetryCount != 2 {
			t.Fatalf("state after a lost BIOS job = %s", stateJSON(t, got))
		}
		// The recovery budget is max_bios_config_retries.
		h.setState(hostinitBiosJob(machinemodel.BiosConfigStateWaitForBiosJobCompletion{}, &jid, 3), time.Now().Add(-6*time.Minute))
		f.run(h)
		got, _ = h.state()
		failed, ok := got.(machinemodel.ManagedHostStateFailed)
		if !ok {
			t.Fatalf("state after the last BIOS recovery = %s, want Failed", stateJSON(t, got))
		}
		cause, ok := failed.Details.Cause.(machinemodel.FailureCauseBiosSetupFailed)
		if !ok || !strings.HasSuffix(cause.Err, " (automated BIOS recovery exhausted after 3 retries)") || failed.MachineID != h.host.MachineID || failed.RetryCount != 0 {
			t.Fatalf("Failed state = %s", stateJSON(t, got))
		}
		if _, ok := failed.Details.Source.(machinemodel.FailureSourceStateMachineArea); !ok {
			t.Fatalf("Failed source = %s", stateJSON(t, got))
		}
		h.wantLastHistory(got)
	}

	// The UEFI password job states poll the same way; the simulated GB200
	// has no vendor jobs.
	for _, uefiState := range []machinemodel.UefiSetupState{
		machinemodel.UefiSetupStateWaitForPasswordJobScheduled{},
		machinemodel.UefiSetupStateWaitForPasswordJobCompletion{},
	} {
		state := hostinitUefi(&jid, ptr(uint32(0)), uefiState)
		before := h.setState(state, time.Now())
		f.run(h)
		hostinitWantNoMove(t, h, state, before)
		hostinitWantError(t, h, "operation_status")
	}
	blank := " "
	state = hostinitUefi(&blank, nil, machinemodel.UefiSetupStateWaitForPasswordJobScheduled{})
	before = h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	hostinitWantError(t, h, "invalid job id: ")
	if set := scalar[bool](f, "SELECT bios_password_set_time IS NOT NULL FROM machines WHERE id = $1", h.host.String()); set {
		t.Fatal("bios_password_set_time was set although no password job completed")
	}

	// HandleBiosJobFailure, expecting Off: a powered-on host is powered off
	// and the state waits.
	failure := machinemodel.BiosConfigStateHandleBiosJobFailure{Failure: "the job failed", PowerState: machinemodel.PowerStateOff}
	state = hostinitBiosJob(failure, nil, 1)
	before = h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "HandleBiosJobFailure: waiting for power down; current power state: On; failure: the job failed")
	if got := hostinitRebootRequested(h); !strings.Contains(got, "PowerOff") {
		t.Fatalf("last_reboot_requested = %q, want the power-off", got)
	}
	hostinitPower(t, bmc, bmcexplorer.PowerStateOff)

	// Expecting On while the host is off: wait power_down_wait from the
	// power-off request, then power on, then re-run platform configuration.
	failure.PowerState = machinemodel.PowerStateOn
	state = hostinitBiosJob(failure, nil, 1)
	before = h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "HandleBiosJobFailure: waiting for BMC to come back online; failure: the job failed")
	if got := hostinitPowerIs(t, bmc); got != bmcexplorer.PowerStateOff {
		t.Fatalf("power state = %s while waiting for the BMC", got)
	}
	// The power-off request becomes older than power_down_wait.
	f.exec(`UPDATE machines SET last_reboot_requested = jsonb_set(last_reboot_requested::jsonb, '{time}', to_jsonb($1::text)) WHERE id = $2`,
		time.Now().UTC().Add(-f.site.MachineStateController.PowerDownWait-time.Second).Format(time.RFC3339Nano), h.host.String())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "HandleBiosJobFailure: powering on after BMC reset; failure: the job failed")
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	f.run(h)
	want := hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 1})
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)

	// The same recovery of a boot order job ends in CheckBootOrder.
	jobFailure := machinemodel.SetBootOrderStateHandleJobFailure{Failure: "the job failed", PowerState: machinemodel.PowerStateOff}
	state = hostinitSetBootOrder(jobFailure, 1)
	before = h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "HandleJobFailure: waiting for "+h.host.String()+" to power down; current power state: On; failure: the job failed")
	hostinitPower(t, bmc, bmcexplorer.PowerStateOff)
	jobFailure.PowerState = machinemodel.PowerStateOn
	state = hostinitSetBootOrder(jobFailure, 1)
	before = h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "HandleJobFailure: waiting for BMC to come back online for "+h.host.String()+"; job failure: the job failed")
	f.exec(`UPDATE machines SET last_reboot_requested = jsonb_set(last_reboot_requested::jsonb, '{time}', to_jsonb($1::text)) WHERE id = $2`,
		time.Now().UTC().Add(-f.site.MachineStateController.PowerDownWait-time.Second).Format(time.RFC3339Nano), h.host.String())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "HandleJobFailure: powering on "+h.host.String()+" after BMC reset; job failure: the job failed")
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	f.run(h)
	want = hostinitSetBootOrder(machinemodel.SetBootOrderStateCheckBootOrder{}, 1)
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
}

// BIOS drift, made by enabling secure boot on the simulated host (the
// GB200 platform settings require it disabled): polling waits, then enters
// recovery after polling_bios_setup_stuck_threshold, then fails the host
// when the recovery budget is spent; boot order states go back to platform
// configuration.
func TestHostinitMockBiosDrift(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	if inEffect, err := bmc.InEffect(bg, nil); err != nil || !inEffect {
		t.Skipf("the simulated host's platform settings are not in effect (%v, %v); run TestHostinitMockWalk first", inEffect, err)
	}
	if err := bmc.SetSecureBoot(bg, true); err != nil {
		t.Skipf("cannot make the BIOS drift on the simulated host: SetSecureBoot(true): %v", err)
	}
	t.Cleanup(func() {
		if err := bmc.SetSecureBoot(bg, false); err != nil {
			t.Errorf("SetSecureBoot(false): %v", err)
		}
		inEffect, err := bmc.InEffect(bg, nil)
		t.Logf("platform settings in effect after restoring secure boot: %v, %v", inEffect, err)
	})
	if inEffect, err := bmc.InEffect(bg, nil); err != nil || inEffect {
		t.Skipf("enabling secure boot did not make the simulated host's platform settings drift (%v, %v)", inEffect, err)
	}
	h := f.newMockHost(site, mh, hostinitState(machinemodel.MachineStatePollingBiosSetup{RetryCount: 1}))
	hostinitUseMockBootNic(t, f, h, bmc)

	polling := func(retry uint32) machinemodel.ManagedHostState {
		return hostinitState(machinemodel.MachineStatePollingBiosSetup{RetryCount: retry})
	}
	before := h.setState(polling(1), time.Now().Add(-14*time.Minute))
	f.run(h)
	hostinitWantNoMove(t, h, polling(1), before)
	h.wantOutcome(statecontroller.OutcomeWait, "Polling BIOS setup status, waiting for settings to be applied (retry_count=1)")

	h.setState(polling(1), time.Now().Add(-16*time.Minute))
	f.run(h)
	want := hostinitBiosJob(machinemodel.BiosConfigStateHandleBiosJobFailure{
		Failure: "PollingBiosSetup stuck for 16 minutes (is_bios_setup returned false)", PowerState: machinemodel.PowerStateOff,
	}, nil, 2)
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)

	h.setState(polling(3), time.Now().Add(-16*time.Minute))
	f.run(h)
	got, _ := h.state()
	failed, ok := got.(machinemodel.ManagedHostStateFailed)
	if !ok {
		t.Fatalf("state after the last polling recovery = %s, want Failed", stateJSON(t, got))
	}
	cause, ok := failed.Details.Cause.(machinemodel.FailureCauseBiosSetupFailed)
	if !ok || cause.Err != "PollingBiosSetup stuck for 16 minutes (is_bios_setup returned false) (automated BIOS recovery exhausted after 3 retries)" || failed.MachineID != h.host.MachineID {
		t.Fatalf("Failed state = %s", stateJSON(t, got))
	}
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(got)

	// Boot order states notice the drift and go back to platform
	// configuration with one more retry, until the budget is spent.
	for _, from := range []machinemodel.SetBootOrderState{
		machinemodel.SetBootOrderStateSetBootOrder{},
		machinemodel.SetBootOrderStateCheckBootOrder{},
	} {
		h.setState(hostinitSetBootOrder(from, 1), time.Now())
		f.run(h)
		want := hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 2})
		h.wantState(want)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantLastHistory(want)
	}
	h.setState(hostinitSetBootOrder(machinemodel.SetBootOrderStateCheckBootOrder{}, 3), time.Now())
	f.run(h)
	got, _ = h.state()
	failed, ok = got.(machinemodel.ManagedHostStateFailed)
	if !ok {
		t.Fatalf("state after the last drift = %s, want Failed", stateJSON(t, got))
	}
	if cause, ok := failed.Details.Cause.(machinemodel.FailureCauseBiosSetupFailed); !ok || cause.Err != "BIOS settings repeatedly drifted during boot-order repair; automated boot-config convergence exhausted after 3 retries" {
		t.Fatalf("Failed state = %s", stateJSON(t, got))
	}

	// The legacy WaitForHttpBootDeviceApplied state: waits ten minutes,
	// then migrates to platform configuration; an exhausted legacy budget
	// needs an operator.
	legacy := func(retry uint32) machinemodel.ManagedHostState {
		return hostinitSetBootOrder(machinemodel.SetBootOrderStateWaitForHttpBootDeviceApplied{}, retry)
	}
	before = h.setState(legacy(0), time.Now().Add(-9*time.Minute))
	f.run(h)
	hostinitWantNoMove(t, h, legacy(0), before)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for the re-asserted HTTP boot device to apply on host "+h.host.String()+" (9m of 10m)")
	h.setState(legacy(0), time.Now().Add(-11*time.Minute))
	f.run(h)
	h.wantState(hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 1}))
	before = h.setState(legacy(3), time.Now().Add(-11*time.Minute))
	f.run(h)
	hostinitWantNoMove(t, h, legacy(3), before)
	hostinitWantError(t, h, "manual intervention required", "HTTP boot device on host "+h.host.String()+" still not applied after 3 re-asserts; manual intervention required")
}

// Lockdown on the simulated host, which has no lockdown control.
func TestHostinitMockLockdown(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	lockdown := hostinitLockdown

	// SetLockdown restarts the host and keeps the mode.
	h := f.newMockHost(site, mh, lockdown(machinemodel.LockdownStateSetLockdown, machinemodel.LockdownModeDisable))
	mac := hostinitUseMockBootNic(t, f, h, bmc)
	f.run(h)
	want := lockdown(machinemodel.LockdownStateTimeWaitForDPUDown, machinemodel.LockdownModeDisable)
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)
	if got := hostinitRebootRequested(h); !strings.Contains(got, "Reboot") {
		t.Fatalf("last_reboot_requested = %q after SetLockdown, want the restart", got)
	}
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)

	// WaitForDPUUp: no transition until every DPU's agent reported after
	// the state was entered.
	state := lockdown(machinemodel.LockdownStateWaitForDPUUp, machinemodel.LockdownModeDisable)
	before := h.setState(state, time.Now())
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for DPU to report UP. This requires forge-dpu-agent to call the RecordDpuNetworkStatus API")
	observe := func(dpu machinemodel.DpuMachineID) {
		applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, dpu, machinemodel.MachineNetworkStatusObservation{MachineID: dpu, ObservedAt: time.Now().UTC()})
		if err != nil || !applied {
			t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
		}
	}
	observe(h.dpus[0])
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for DPU to report UP.")

	// A powered-off host cannot bring its DPUs up.
	hostinitPower(t, bmc, bmcexplorer.PowerStateOff)
	f.run(h)
	hostinitWantNoMove(t, h, state, before)
	hostinitWantError(t, h, "host "+h.host.String()+" is powered off while waiting for DPU to report UP")
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)

	observe(h.dpus[1])
	f.run(h)
	want = lockdown(machinemodel.LockdownStatePollingLockdownStatus, machinemodel.LockdownModeDisable)
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)

	// PollingLockdownStatus on a BMC that cannot report lockdown: Disable
	// goes back to platform configuration.
	f.run(h)
	want = hostinitState(machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0})
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)

	// Enable completes HostInit. A desired boot interface the BMC confirms
	// is recorded verified in the transition's transaction; one it does not
	// confirm stays pending.
	if inEffect, err := bmc.InEffect(bg, nil); err != nil || !inEffect {
		t.Skipf("the simulated host's platform settings are not in effect (%v, %v); run TestHostinitMockWalk first", inEffect, err)
	}
	for _, c := range []struct {
		mac      string
		verified bool
	}{{mac, true}, {"02:00:00:00:00:01", false}} {
		state := lockdown(machinemodel.LockdownStatePollingLockdownStatus, machinemodel.LockdownModeEnable)
		h := f.newMockHost(site, mh, state)
		parsed, err := nettype.ParseMAC(c.mac)
		if err != nil {
			t.Fatal(err)
		}
		target := machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: machinemodel.MAC(parsed)}
		if _, err := machinedb.SetDesiredBootInterface(bg, f.pool, h.host, target, machinemodel.BootInterfaceSelectionSourceOperator); err != nil {
			t.Fatal(err)
		}
		if _, pending := h.snapshot().HostSnapshot.PendingBootInterfaceConfigVersion(); !pending {
			t.Fatal("the desired boot interface is not pending before the state ran")
		}
		f.run(h)
		h.wantState(hostinitMatchingSku())
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantLastHistory(hostinitMatchingSku())
		if _, pending := h.snapshot().HostSnapshot.PendingBootInterfaceConfigVersion(); pending == c.verified {
			t.Fatalf("desired boot interface %s pending = %v after lockdown completed", c.mac, pending)
		}
	}
}

// A zero-DPU host that owns no interface yet waits for its boot NIC; its
// predicted boot interface (Core's predicted_machine_interfaces row) is
// enough to go on.
func TestHostinitMockBootInterfaceResolution(t *testing.T) {
	f, site, mh, bmc := hostinitMock(t)
	hostinitPower(t, bmc, bmcexplorer.PowerStateOn)
	if inEffect, err := bmc.InEffect(bg, nil); err != nil || !inEffect {
		t.Skipf("the simulated host's platform settings are not in effect (%v, %v); run TestHostinitMockWalk first", inEffect, err)
	}
	mac := hostinitMockBootMacs(t, bmc)[0]
	hostinitBootFirst(t, bmc, mac)

	setBootOrder := hostinitSetBootOrder(machinemodel.SetBootOrderStateSetBootOrder{}, 0)
	h := hostinitZeroDpuHost(f, site, mh, setBootOrder)
	f.exec("UPDATE machine_interfaces SET machine_id = NULL, association_type = 'None' WHERE machine_id = $1 AND interface_type = 'Data'", h.host.String())
	if got, ok := h.snapshot().BootInterfaceMac(); ok {
		t.Fatalf("the host still has boot interface %s", got)
	}
	for state, activity := range map[machinemodel.ManagedHostState]string{
		setBootOrder: "setting boot order",
		hostinitSetBootOrder(machinemodel.SetBootOrderStateCheckBootOrder{}, 0):               "verifying boot order",
		hostinitSetBootOrder(machinemodel.SetBootOrderStateWaitForHttpBootDeviceApplied{}, 0): "verifying the re-asserted HTTP boot device",
	} {
		before := h.setState(state, time.Now())
		f.run(h)
		hostinitWantNoMove(t, h, state, before)
		h.wantOutcome(statecontroller.OutcomeWait, "Waiting for zero-DPU host "+h.host.String()+" to discover its boot NIC before "+activity+".")
	}

	f.exec("INSERT INTO predicted_machine_interfaces (machine_id, mac_address, expected_network_segment_type, primary_interface) VALUES ($1, $2::macaddr, 'host_inband', true)", h.host.String(), mac)
	h.setState(setBootOrder, time.Now())
	f.run(h)
	want := hostinitSetBootOrder(machinemodel.SetBootOrderStateCheckBootOrder{}, 0)
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)
}
