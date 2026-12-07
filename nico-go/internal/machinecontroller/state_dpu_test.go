package machinecontroller

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// These tests run the DPU states on hosts whose BMCs do not answer: the
// branches that decide from the database, and the branches a failed BMC
// connection takes. The Redfish branches are in state_dpu_mock_test.go.

var (
	dpuAstraEnableNics   = machinemodel.ManagedHostStateConfigureAstra{ConfigureAstraState: machinemodel.ConfigureAstraStateEnableNics{}}
	dpuAstraWaitingCycle = machinemodel.ManagedHostStateConfigureAstra{ConfigureAstraState: machinemodel.ConfigureAstraStateWaitingForPowercycle{}}
	dpuCheckSecureBoot   = machinemodel.SetSecureBootStateCheckSecureBootStatus{}
	dpuPowercycleOff     = machinemodel.DpuInitStateWaitingForPlatformPowercycle{Substate: machinemodel.PerformPowerOperationOff{}}
	dpuPowercycleOn      = machinemodel.DpuInitStateWaitingForPlatformPowercycle{Substate: machinemodel.PerformPowerOperationOn{}}
	dpuHostInitIpmi      = machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateEnableIpmiOverLan{}}
)

// dpuDiscOrdered builds DpuDiscoveringState with states[i] for the i-th
// DPU the handler walks.
func dpuDiscOrdered(h *testHost, states ...machinemodel.DpuDiscoveringState) State {
	m := map[machinemodel.DpuMachineID]machinemodel.DpuDiscoveringState{}
	for i, idx := range dpuOrder(h) {
		m[h.dpus[idx]] = states[i%len(states)]
	}
	return machinemodel.ManagedHostStateDpuDiscoveringState{DpuStates: machinemodel.DpuDiscoveringStates{States: m}}
}

// dpuInitOrdered builds DPUInit with states[i] for the i-th DPU the
// handler walks.
func dpuInitOrdered(h *testHost, states ...machinemodel.DpuInitState) State {
	m := map[machinemodel.DpuMachineID]machinemodel.DpuInitState{}
	for i, idx := range dpuOrder(h) {
		m[h.dpus[idx]] = states[i%len(states)]
	}
	return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: m}}
}

// dpuNth is the i-th DPU the handler walks.
func dpuNth(h *testHost, i int) machinemodel.DpuMachineID { return h.dpus[dpuOrder(h)[i]] }

// dpuWantNoTransition asserts the host is still in state at version.
func dpuWantNoTransition(h *testHost, state State, version string) {
	h.f.t.Helper()
	h.wantState(state)
	if _, v := h.state(); v.String() != version {
		h.f.t.Fatalf("state version = %s, want it unchanged at %s", v, version)
	}
}

func dpuSetDpfIngested(h *testHost) {
	h.f.t.Helper()
	if err := machinedb.MarkMachineIngestionDoneWithDpf(bg, h.f.pool, h.host.MachineID); err != nil {
		h.f.t.Fatal(err)
	}
	if !h.snapshot().HostSnapshot.Row.Dpf.UsedForIngestion {
		h.f.t.Fatal("host is not marked as ingested with DPF")
	}
}

// dpuWantError asserts the persisted outcome is an error whose text
// contains each of contains. (Error outcomes carry no source_ref.)
func dpuWantError(h *testHost, contains ...string) {
	h.f.t.Helper()
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError {
		h.f.t.Fatalf("outcome = %s (%q), want error", o.Outcome, outcomeText(o))
	}
	for _, c := range contains {
		if !strings.Contains(o.Err, c) {
			h.f.t.Fatalf("error = %q, want it to contain %q", o.Err, c)
		}
	}
}

// dpuWantWait asserts the handler waited with a reason containing each of
// contains. For a state the test entered longer ago than the state's SLA
// the framework reports the handler's wait as a TimeInStateAboveSla error
// that quotes it; that is accepted too.
func dpuWantWait(h *testHost, contains ...string) {
	h.f.t.Helper()
	o := h.outcome()
	switch {
	case o.Outcome == statecontroller.OutcomeWait:
		for _, c := range contains {
			if !strings.Contains(o.Reason, c) {
				h.f.t.Fatalf("wait reason = %q, want it to contain %q", o.Reason, c)
			}
		}
	case o.Outcome == statecontroller.OutcomeError && strings.HasPrefix(o.Err, "the object is in the state for longer than defined by the SLA. handler outcome: Wait("):
		for _, c := range contains {
			quoted := strconv.Quote(c)
			if !strings.Contains(o.Err, c) && !strings.Contains(o.Err, quoted[1:len(quoted)-1]) {
				h.f.t.Fatalf("wait reported above SLA = %q, want it to contain %q", o.Err, c)
			}
		}
	default:
		h.f.t.Fatalf("outcome = %s (%q), want wait", o.Outcome, outcomeText(o))
	}
}

func dpuLogOutcome(h *testHost) {
	o := h.outcome()
	h.f.t.Logf("outcome: %s %q", o.Outcome, outcomeText(o))
}

func TestDpuConfigureAstraEnableNics(t *testing.T) {
	cases := []struct {
		name            string
		astra, ewethers bool
		notPorted       bool
	}{
		{name: "Core defaults: astra and ewethers disabled"},
		{name: "astra enabled, ewethers disabled", astra: true},
		{name: "ewethers enabled, astra disabled", ewethers: true},
		{name: "astra and ewethers enabled", astra: true, ewethers: true, notPorted: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if f.site.AstraEnabled || f.site.Dpu.EwethersEnabled {
				t.Fatalf("site defaults: astra %t, ewethers %t; Core's are false", f.site.AstraEnabled, f.site.Dpu.EwethersEnabled)
			}
			f.site.AstraEnabled, f.site.Dpu.EwethersEnabled = c.astra, c.ewethers
			h := f.newFakeHost(2, dpuAstraEnableNics)
			_, before := h.state()
			f.run(h)
			if c.notPorted {
				dpuWantError(h, "not ported to nico-go", "ConfigureAstra/EnableNics", "enable_astra_all_nics")
				dpuWantNoTransition(h, dpuAstraEnableNics, before.String())
				return
			}
			want := dpuDisc(h, machinemodel.DpuDiscoveringStateInitializing{})
			h.wantState(want)
			h.wantOutcome(statecontroller.OutcomeTransition)
			h.wantLastHistory(want)
			if last := h.machine(h.host.MachineID).Row.LastRebootRequested; last != nil {
				t.Fatalf("host last_reboot_requested = %+v, want none (no power cycle without Astra)", last)
			}
		})
	}
}

func TestDpuConfigureAstraWaitingForPowercycleGracePeriod(t *testing.T) {
	f := newFixture(t)
	if f.site.MachineStateController.PowerDownWait != 2*time.Minute {
		t.Fatalf("power_down_wait = %s, Core's default is 2m", f.site.MachineStateController.PowerDownWait)
	}
	h := f.newFakeHost(2, dpuAstraWaitingCycle)
	reason := "Waiting for host " + h.host.String() + " AC power cycle grace period"

	// Without a reboot request the grace period counts from the state's version.
	v := h.setState(dpuAstraWaitingCycle, time.Now().Add(-119*time.Second))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, reason)
	dpuWantNoTransition(h, dpuAstraWaitingCycle, v.String())

	// With one it counts from the request, however old the state is.
	v = h.setState(dpuAstraWaitingCycle, time.Now().Add(-time.Hour))
	if err := machinedb.UpdateRebootRequestedExplicitTime(bg, f.pool, h.host.MachineID, machinemodel.MachineLastRebootRequestedModeReboot, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	dpuWantWait(h, reason)
	dpuWantNoTransition(h, dpuAstraWaitingCycle, v.String())

	// After the grace period the host BMC is asked for the power state;
	// this host's BMC does not answer.
	dpuBackdateRebootRequest(h, h.host.MachineID, 2*time.Minute)
	f.run(h)
	dpuWantError(h)
	dpuLogOutcome(h)
	dpuWantNoTransition(h, dpuAstraWaitingCycle, v.String())
}

func TestDpuDiscoveringInitializingAndConfiguring(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	initializing, configuring, rshim := machinemodel.DpuDiscoveringStateInitializing{}, machinemodel.DpuDiscoveringStateConfiguring{}, machinemodel.DpuDiscoveringStateEnableRshim{}
	h.setState(dpuDiscOrdered(h, initializing, initializing), time.Now())

	// One DPU moves per iteration: the first the handler walks that transitions.
	steps := []State{
		dpuDiscOrdered(h, configuring, initializing),
		dpuDiscOrdered(h, rshim, initializing),
	}
	for i, want := range steps {
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(want)
		h.wantLastHistory(want)
		t.Logf("step %d: %s", i, dpuStateText(h, want))
	}
	// The first DPU now waits for its BMC, so the second one moves.
	for i, want := range []State{dpuDiscOrdered(h, rshim, configuring), dpuDiscOrdered(h, rshim, rshim)} {
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(want)
		h.wantLastHistory(want)
		t.Logf("step %d: %s", i+2, dpuStateText(h, want))
	}
}

// A DPU whose BMC cannot be reached waits in every Redfish substate of
// DpuDiscoveringState ("Waiting for RedFish to become available").
func TestDpuDiscoveringWaitsForUnreachableBmc(t *testing.T) {
	cases := []struct {
		name  string
		state machinemodel.DpuDiscoveringState
	}{
		{"EnableRshim", machinemodel.DpuDiscoveringStateEnableRshim{}},
		{"DisableSecureBoot", machinemodel.DpuDiscoveringStateDisableSecureBoot{DisableSecureBootState: dpuCheckSecureBoot, Count: 0}},
		{"DisableSecureBoot without substate", machinemodel.DpuDiscoveringStateDisableSecureBoot{}},
		{"EnableSecureBoot", machinemodel.DpuDiscoveringStateEnableSecureBoot{EnableSecureBootState: machinemodel.SetSecureBootStateSetSecureBoot{}, Count: 1}},
		{"SetUefiHttpBoot", machinemodel.DpuDiscoveringStateSetUefiHttpBoot{}},
	}
	f := newFixture(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := f.newFakeHost(2, dpuAstraEnableNics)
			state := dpuDisc(h, c.state)
			v := h.setState(state, time.Now())
			f.run(h)
			h.wantOutcome(statecontroller.OutcomeWait, "Waiting for RedFish to become available: ExternalServiceError(ExternalServiceError { service: \"redfish\", operation: \"create_client\"")
			dpuLogOutcome(h)
			dpuWantNoTransition(h, state, v.String())
		})
	}
}

func TestDpuDiscoveringRebootAllDpus(t *testing.T) {
	f := newFixture(t)
	reboot := machinemodel.DpuDiscoveringStateRebootAllDPUS{}

	t.Run("waits until every DPU is in RebootAllDPUS", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		// The first DPU waits for its BMC; the second is ready to reboot.
		state := dpuDiscOrdered(h, machinemodel.DpuDiscoveringStateEnableRshim{}, reboot)
		v := h.setState(state, time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeWait, "Waiting for all dpus to finish configuring.")
		dpuWantNoTransition(h, state, v.String())
		for _, d := range h.dpus {
			if last := h.machine(d.MachineID).Row.LastRebootRequested; last != nil {
				t.Fatalf("DPU %s last_reboot_requested = %+v, want none", d, last)
			}
		}
	})

	t.Run("host ingested with DPF is not ported", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		dpuSetDpfIngested(h)
		state := dpuDisc(h, reboot)
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "not ported to nico-go", "DpuDiscoveringState/RebootAllDPUS of a host ingested with DPF")
		dpuWantNoTransition(h, state, v.String())
	})

	t.Run("restart fails while the DPU BMC is unreachable", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		state := dpuDisc(h, reboot)
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "create_client")
		dpuWantNoTransition(h, state, v.String())
		for _, d := range h.dpus {
			if last := h.machine(d.MachineID).Row.LastRebootRequested; last != nil {
				t.Fatalf("DPU %s last_reboot_requested = %+v, want none after a failed restart", d, last)
			}
		}
	})
}

// DPUInit/Init waits for scout's discovery of every DPU after the state was
// entered.
func TestDpuInitWaitsForDiscovery(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	first, second := dpuNth(h, 0), dpuNth(h, 1)

	state := dpuInit(h, machinemodel.DpuInitStateInit{})
	v := h.setState(state, time.Now().Add(-time.Second))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for DPU "+first.String()+" discovery and reboot")
	dpuWantNoTransition(h, state, v.String())

	// One DPU discovered: the wait names the other.
	if err := machinedb.UpdateDiscoveryTime(bg, f.pool, first.MachineID); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for DPU "+second.String()+" discovery and reboot")
	dpuWantNoTransition(h, state, v.String())

	// A discovery from before the state was entered does not count.
	if err := machinedb.UpdateDiscoveryTime(bg, f.pool, second.MachineID); err != nil {
		t.Fatal(err)
	}
	v = h.setState(state, time.Now().Add(time.Second))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for DPU "+first.String()+" discovery and reboot")
	dpuWantNoTransition(h, state, v.String())

	// Both discovered after it: the handler goes on to restart the DPUs,
	// which fails on these unreachable BMCs (the restart itself is in
	// TestDpuMockInitRestartsDpus).
	time.Sleep(1100 * time.Millisecond)
	for _, d := range h.dpus {
		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, d.MachineID); err != nil {
			t.Fatal(err)
		}
	}
	f.run(h)
	dpuWantError(h, "create_client")
	dpuWantNoTransition(h, state, v.String())
}

// A DPU that is not discovered failure_retry_time after the state was
// entered is restarted by trigger_reboot_if_needed; on an unreachable BMC
// that is an error.
func TestDpuInitUndiscoveredDpuRebootRetry(t *testing.T) {
	f := newFixture(t)
	if f.site.MachineStateController.FailureRetryTime != 90*time.Minute {
		t.Fatalf("failure_retry_time = %s, Core's default is 90m", f.site.MachineStateController.FailureRetryTime)
	}
	h := f.newFakeHost(2, dpuAstraEnableNics)
	state := dpuInit(h, machinemodel.DpuInitStateInit{})

	v := h.setState(state, time.Now().Add(-89*time.Minute))
	f.run(h)
	dpuWantWait(h, "discovery and reboot")
	dpuWantNoTransition(h, state, v.String())

	v = h.setState(state, time.Now().Add(-91*time.Minute))
	f.run(h)
	dpuWantError(h, "create_client")
	dpuWantNoTransition(h, state, v.String())

	// After 15 retry periods the handler gives up.
	v = h.setState(state, time.Now().Add(-(15*90+1)*time.Minute))
	f.run(h)
	dpuWantError(h, "machine has not responded after 1351 minutes")
	dpuWantNoTransition(h, state, v.String())
}

func TestDpuInitPowercycleSyncWaits(t *testing.T) {
	f := newFixture(t)
	network := machinemodel.DpuInitStateWaitingForNetworkConfig{}

	t.Run("Off waits for every DPU", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		state := dpuInitOrdered(h, network, dpuPowercycleOff)
		v := h.setState(state, time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeWait, "Waiting for all dpus to move to off state.")
		dpuWantNoTransition(h, state, v.String())
	})

	t.Run("WaitingForNetworkConfig waits for every DPU", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		state := dpuInitOrdered(h, dpuPowercycleOff, network)
		v := h.setState(state, time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeWait, "Waiting for all DPUs to finish platform configuration and UEFI restart")
		dpuWantNoTransition(h, state, v.String())
	})
}

func TestDpuInitPowercycleOnWaitsPowerDownWait(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	state := dpuInit(h, dpuPowercycleOn)
	reason := "Waiting for power_down_wait (2m) to elapse before powering on host"

	v := h.setState(state, time.Now().Add(-119*time.Second))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, reason)
	dpuWantNoTransition(h, state, v.String())

	// The wait counts from the host's power-off request when there is one.
	v = h.setState(state, time.Now().Add(-time.Hour))
	if err := machinedb.UpdateRebootRequestedExplicitTime(bg, f.pool, h.host.MachineID, machinemodel.MachineLastRebootRequestedModePowerOff, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	dpuWantWait(h, reason)
	dpuWantNoTransition(h, state, v.String())

	dpuBackdateRebootRequest(h, h.host.MachineID, 2*time.Minute)
	f.run(h)
	dpuWantError(h, "create_client")
	dpuWantNoTransition(h, state, v.String())
}

func TestDpuInitUnreachableBmc(t *testing.T) {
	f := newFixture(t)

	t.Run("WaitingForPlatformPowerOff fails on the host BMC", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		state := dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformPowerOff{})
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "create_client")
		dpuWantNoTransition(h, state, v.String())
	})

	t.Run("WaitingForPlatformConfiguration waits with the reboot status", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		state := dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformConfiguration{})
		v := h.setState(state, time.Now())
		f.run(h)
		last := dpuNth(h, 1)
		h.wantOutcome(statecontroller.OutcomeWait,
			"failed to connect to the BMC of DPU "+last.String()+", potentially because we turned the host off as part of error handling in this state. err: ",
			";\nDPU reboot status: RebootStatus {\n    increase_retry_count: false,\n    status: \"Will attempt next reboot at ",
			"\",\n}")
		dpuLogOutcome(h)
		dpuWantNoTransition(h, state, v.String())
	})

	t.Run("PollingBiosSetup fails on the DPU BMC", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		state := dpuInit(h, machinemodel.DpuInitStatePollingBiosSetup{})
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "create_client")
		dpuWantNoTransition(h, state, v.String())
	})

	t.Run("InstallDpuOs waits for the DPU BMC", func(t *testing.T) {
		for _, sub := range []machinemodel.InstallDpuOsState{
			machinemodel.InstallDpuOsStateInstallingBFB{},
			machinemodel.InstallDpuOsStateWaitForInstallComplete{TaskID: "1", Progress: "0"},
		} {
			h := f.newFakeHost(2, dpuAstraEnableNics)
			state := dpuInit(h, machinemodel.DpuInitStateInstallDpuOs{Substate: sub})
			v := h.setState(state, time.Now())
			f.run(h)
			h.wantOutcome(statecontroller.OutcomeWait, "Waiting for RedFish to become available: ExternalServiceError(")
			dpuWantNoTransition(h, state, v.String())
		}
	})
}

// PollingBiosSetup of a DPF-ingested host: a BlueField-4 skips the BIOS
// query; the product name must be known to tell.
func TestDpuInitPollingBiosSetupDpf(t *testing.T) {
	f := newFixture(t)
	polling, network := machinemodel.DpuInitStatePollingBiosSetup{}, machinemodel.DpuInitStateWaitingForNetworkConfig{}

	t.Run("product name missing", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		dpuSetDpfIngested(h)
		state := dpuInit(h, polling)
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "product_name in topology")
		dpuLogOutcome(h)
		dpuWantNoTransition(h, state, v.String())
	})

	t.Run("BlueField-4 skips the BIOS query", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		dpuSetDpfIngested(h)
		for _, d := range h.dpus {
			f.exec(`UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info,dmi_data}',
				'{"board_name":"","board_version":"","bios_version":"1","bios_date":"","product_serial":"","board_serial":"","chassis_serial":"","product_name":" BlueField-4 DPU ","sys_vendor":"Nvidia"}'::jsonb)
				WHERE machine_id = $1`, d.String())
		}
		h.setState(dpuInit(h, polling), time.Now())
		// These BMCs do not answer, so a transition proves no BIOS query was made.
		f.run(h)
		want := dpuInitOrdered(h, network, polling)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(want)
		h.wantLastHistory(want)
		f.run(h)
		want = dpuInit(h, network)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(want)
	})

	t.Run("BlueField-3 is queried", func(t *testing.T) {
		h := f.newFakeHost(2, dpuAstraEnableNics)
		dpuSetDpfIngested(h)
		for _, d := range h.dpus {
			f.exec(`UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info,dmi_data}',
				'{"board_name":"","board_version":"","bios_version":"1","bios_date":"","product_serial":"","board_serial":"","chassis_serial":"","product_name":"BlueField-3 SmartNIC Main Card","sys_vendor":"Nvidia"}'::jsonb)
				WHERE machine_id = $1`, d.String())
		}
		state := dpuInit(h, polling)
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "create_client")
		dpuWantNoTransition(h, state, v.String())
	})
}

// WaitingForUefiRestart waits for a network observation and a DPU agent
// health report that are newer than the restart request.
func TestDpuInitWaitingForUefiRestart(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	uefi, network := machinemodel.DpuInitStateWaitingForUefiRestart{}, machinemodel.DpuInitStateWaitingForNetworkConfig{}
	// The DPU under test is the last the handler walks, so its outcome is
	// the one the iteration reports; the other DPU waits in the same state.
	first := dpuNth(h, 1)
	state := dpuInit(h, uefi)
	v := h.setState(state, time.Now())

	f.run(h)
	dpuWantError(h, "last_reboot_requested")
	dpuLogOutcome(h)
	dpuWantNoTransition(h, state, v.String())

	requested := time.Now().UTC().Add(-time.Minute)
	for _, d := range h.dpus {
		if err := machinedb.UpdateRebootRequestedExplicitTime(bg, f.pool, d.MachineID, machinemodel.MachineLastRebootRequestedModeReboot, requested); err != nil {
			t.Fatal(err)
		}
	}
	waitReason := "Waiting for DPU " + first.String() + " network and health reports after the UEFI restart request"
	version := h.snapshot().HostSnapshot.NetworkConfig.Version

	observe := func(at time.Time) {
		t.Helper()
		if applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, first, machinemodel.MachineNetworkStatusObservation{
			MachineID: first, ObservedAt: at, NetworkConfigVersion: &version}); err != nil || !applied {
			t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
		}
	}
	health := func(at time.Time) {
		t.Helper()
		if err := machinedb.UpdateDpuAgentHealthReport(bg, f.pool, first, machinemodel.EmptyHealthReport(machinemodel.HealthReportDpuAgentSource, at)); err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct {
		name string
		do   func()
	}{
		{"no reports", func() {}},
		{"reports older than the request", func() { observe(requested.Add(-time.Second)); health(requested.Add(-time.Second)) }},
		{"only the network observation is fresh", func() { observe(requested.Add(time.Second)) }},
	}
	for _, s := range steps {
		s.do()
		f.run(h)
		o := h.outcome()
		if o.Outcome != statecontroller.OutcomeWait || !strings.Contains(o.Reason, waitReason) {
			t.Fatalf("%s: outcome = %s %q, want wait %q", s.name, o.Outcome, outcomeText(o), waitReason)
		}
		dpuWantNoTransition(h, state, v.String())
	}

	health(requested.Add(time.Second))
	f.run(h)
	want := dpuInitOrdered(h, uefi, network)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)
}

// WaitingForNetworkConfig waits until every DPU's agent has acknowledged
// the host's network config version and reported a health report without
// an alert that prevents host state changes; then the host enters HostInit.
func TestDpuInitWaitingForNetworkConfig(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	first, second := dpuNth(h, 0), dpuNth(h, 1)
	state := dpuInit(h, machinemodel.DpuInitStateWaitingForNetworkConfig{})
	v := h.setState(state, time.Now())
	version := h.snapshot().HostSnapshot.NetworkConfig.Version
	prefix := func(d machinemodel.DpuMachineID, reason string) string {
		return "Waiting for DPU agent to apply network config and report healthy network for DPU " + d.String() + ": " + reason + "\nreboot status: "
	}
	willRetry := "Some(\n    RebootStatus {\n        increase_retry_count: false,\n        status: \"Will attempt next reboot at "
	wantWait := func(name string, contains ...string) {
		t.Helper()
		f.run(h)
		o := h.outcome()
		if o.Outcome != statecontroller.OutcomeWait {
			t.Fatalf("%s: outcome = %s %q, want wait", name, o.Outcome, outcomeText(o))
		}
		for _, c := range contains {
			if !strings.Contains(o.Reason, c) {
				t.Fatalf("%s: wait reason = %q, want it to contain %q", name, o.Reason, c)
			}
		}
		dpuWantNoTransition(h, state, v.String())
	}

	// Nothing reported. The first DPU is the one not ready; the iteration
	// reports the pass for the last DPU, which is not the one waited for
	// and so carries no reboot status.
	wantWait("nothing reported", prefix(first, "DPU agent has not reported the current network config version")+"None")

	// An observation of another config version is not an acknowledgement.
	stale := version.Increment()
	if applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, first, machinemodel.MachineNetworkStatusObservation{
		MachineID: first, ObservedAt: time.Now().UTC(), NetworkConfigVersion: &stale}); err != nil || !applied {
		t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
	}
	wantWait("other config version", prefix(first, "DPU agent has not reported the current network config version")+"None")

	// The first DPU acknowledges the version but has no health report.
	if applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, first, machinemodel.MachineNetworkStatusObservation{
		MachineID: first, ObservedAt: time.Now().UTC(), NetworkConfigVersion: &version}); err != nil || !applied {
		t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
	}
	wantWait("no health report", prefix(first, "DPU agent has not reported a health report")+"None")

	// A health report with an alert that prevents host state changes.
	now := time.Now().UTC()
	alerting := machinemodel.EmptyHealthReport(machinemodel.HealthReportDpuAgentSource, now)
	alerting.Alerts = []machinemodel.HealthProbeAlert{{ID: "BgpPeeringTor", Message: "no peering", InAlertSince: &now,
		Classifications: []string{machinemodel.HealthAlertClassificationPreventHostStateChanges}}}
	if err := machinedb.UpdateDpuAgentHealthReport(bg, f.pool, first, alerting); err != nil {
		t.Fatal(err)
	}
	wantWait("alerting health report", prefix(first, "check the DPU health alerts")+"None")

	// The first DPU is ready; the second is the one waited for, and it is
	// the DPU of the reported pass, so trigger_reboot_if_needed ran for it.
	dpuReportNetworkReady(h, first)
	wantWait("second DPU not ready", prefix(second, "DPU agent has not reported the current network config version")+willRetry, "\",\n    },\n)")
	dpuLogOutcome(h)

	dpuReportNetworkReady(h, second)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(dpuHostInitIpmi)
	h.wantLastHistory(dpuHostInitIpmi)
}

// A DPU that stays not network ready for 15 retry periods needs manual
// intervention; the error names the DPU and why it is not ready.
func TestDpuInitWaitingForNetworkConfigTimeout(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	first, second := dpuNth(h, 0), dpuNth(h, 1)
	dpuReportNetworkReady(h, first)
	state := dpuInit(h, machinemodel.DpuInitStateWaitingForNetworkConfig{})
	v := h.setState(state, time.Now().Add(-(15*90+1)*time.Minute))
	f.run(h)
	dpuWantError(h,
		"DPU "+second.String()+" is not network ready: DPU agent has not reported the current network config version; machine has not responded after 1351 minutes")
	dpuLogOutcome(h)
	dpuWantNoTransition(h, state, v.String())
}

func TestDpuInitWaitingForNetworkInstallIsInvalid(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	state := dpuInit(h, machinemodel.DpuInitStateWaitingForNetworkInstall{})
	v := h.setState(state, time.Now())
	f.run(h)
	dpuWantError(h, dpuNth(h, 0).String())
	dpuLogOutcome(h)
	dpuWantNoTransition(h, state, v.String())
}

func TestDpuInitDpfStates(t *testing.T) {
	state := func(h *testHost) State {
		return dpuInit(h, machinemodel.DpuInitStateDpfStates{State: machinemodel.DpfStateProvisioning{}})
	}
	t.Run("DPF not configured", func(t *testing.T) {
		f := newFixture(t)
		h := f.newFakeHost(2, dpuAstraEnableNics)
		v := h.setState(state(h), time.Now())
		f.run(h)
		dpuWantError(h, "DPF state reached but DPF is not configured")
		dpuWantNoTransition(h, state(h), v.String())
	})
	t.Run("DPF configured is not ported", func(t *testing.T) {
		f := newFixture(t)
		f.dpf = struct{}{}
		h := f.newFakeHost(2, dpuAstraEnableNics)
		v := h.setState(state(h), time.Now())
		f.run(h)
		dpuWantError(h, "not ported to nico-go", "DPUInit/DpfStates", "dpf::handle_dpf_state")
		dpuWantNoTransition(h, state(h), v.String())
	})
}

func TestDpuInitInstallDpuOsCompletedAndError(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, dpuAstraEnableNics)
	completed := machinemodel.DpuInitStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateCompleted{}}
	failed := machinemodel.DpuInitStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateInstallationError{Msg: "BFB install task 7 failed"}}

	// An installation error stays until an operator acts.
	state := dpuInit(h, failed)
	v := h.setState(state, time.Now())
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeDoNothing)
	dpuWantNoTransition(h, state, v.String())

	// A completed install moves that DPU to Init.
	h.setState(dpuInitOrdered(h, failed, completed), time.Now())
	f.run(h)
	want := dpuInitOrdered(h, failed, machinemodel.DpuInitStateInit{})
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)
}

// --- helpers without a database ------------------------------------------------

func TestDpuSupportsBfbInstall(t *testing.T) {
	// The matrix of supports_bfb_install_firmware_matrix
	// (crates/api-model/src/bmc_info.rs:123) and the versions the harness
	// and the simulator use.
	cases := []struct {
		version *string
		want    bool
	}{
		{ptr("26.04-8"), true},
		{ptr("BF4-26.04-8"), true},
		{ptr("BF-25.10-9"), true},
		{ptr("BF-24.10-0"), true},
		{ptr("BF-24.10"), true},
		{ptr("24.10"), true},
		{ptr("BF-24.07-14"), false},
		{ptr("BF-23.10-4"), false},
		{ptr("bf-24.9"), false},
		{ptr(""), false},
		{nil, false},
	}
	for _, c := range cases {
		got := dpuSupportsBfbInstall(machinemodel.BmcInfo{FirmwareVersion: c.version})
		name := "none"
		if c.version != nil {
			name = *c.version
		}
		if got != c.want {
			t.Errorf("dpuSupportsBfbInstall(%q) = %t, want %t", name, got, c.want)
		}
	}
}

func TestDpuRustFormatting(t *testing.T) {
	status := RebootStatus{IncreaseRetryCount: true, Status: "Has not come up after 91 minutes. Rebooting again, cycle: 1."}
	if got, want := dpuRebootStatusPretty(status), "RebootStatus {\n    increase_retry_count: true,\n    status: \"Has not come up after 91 minutes. Rebooting again, cycle: 1.\",\n}"; got != want {
		t.Errorf("dpuRebootStatusPretty = %q, want %q", got, want)
	}
	if got, want := dpuOptRebootStatusPretty(nil), "None"; got != want {
		t.Errorf("dpuOptRebootStatusPretty(nil) = %q, want %q", got, want)
	}
	if got, want := dpuOptRebootStatusPretty(&status), "Some(\n    RebootStatus {\n        increase_retry_count: true,\n        status: \"Has not come up after 91 minutes. Rebooting again, cycle: 1.\",\n    },\n)"; got != want {
		t.Errorf("dpuOptRebootStatusPretty = %q, want %q", got, want)
	}
	if got, want := dpuRustStr("a\"b\\c\n"), `"a\"b\\c\n"`; got != want {
		t.Errorf("dpuRustStr = %s, want %s", got, want)
	}
	if got, want := dpuStringsPretty([]string{"BMC_Firmware", "DPU_NIC"}), "[\n    \"BMC_Firmware\",\n    \"DPU_NIC\",\n]"; got != want {
		t.Errorf("dpuStringsPretty = %q, want %q", got, want)
	}
	if got, want := dpuStringsPretty(nil), "[]"; got != want {
		t.Errorf("dpuStringsPretty(nil) = %q, want %q", got, want)
	}
	missing := statecontroller.MissingData("fm100d", "bmc_mac")
	if got, want := dpuStateHandlerErrorDebug(missing), `MissingData { object_id: "fm100d", missing: "bmc_mac" }`; got != want {
		t.Errorf("dpuStateHandlerErrorDebug = %q, want %q", got, want)
	}
}

// The defaults of `impl Default for DpuConfig` (api-core cfg/file.rs:4826)
// and firmware/src/defaults.rs.
func TestDpuDefaultConfig(t *testing.T) {
	cfg := defaultDpuConfig()
	if cfg.EwethersEnabled {
		t.Error("ewethers enabled by default")
	}
	snapshot := cfg.HardwareModels.CreateSnapshot()
	want := map[string]map[string]string{
		"Bluefield 3 SmartNIC Main Card": {"bmc": "BF-25.10-24", "cec": "00.02.0195.0000_n02", "nic": "32.47.3576", "uefi": "4.13.2-12-g943a91640d"},
		"Bluefield 2 SmartNIC Main Card": {"bmc": "BF-25.10-24", "cec": "4-15", "nic": "24.47.3576"},
	}
	for model, components := range want {
		var found bool
		for _, m := range dpuDefaultModels() {
			if m.Model != model {
				continue
			}
			found = true
			for component, version := range components {
				c := m.Components[explorermodel.FirmwareComponentType(component)]
				if c == nil || len(c.KnownFirmware) != 1 || c.KnownFirmware[0].Version != version {
					t.Errorf("%s %s default = %+v, want version %s", model, component, c, version)
				}
			}
		}
		if !found {
			t.Errorf("no default model %q", model)
		}
	}
	// identify_dpu's model string for a BlueField-3 finds the BF3 entry.
	for _, m := range dpuDefaultModels() {
		if snapshot.Find(m.Vendor, m.Model) == nil {
			t.Errorf("snapshot does not find default model %q", m.Model)
		}
	}
}
