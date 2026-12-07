package machinecontroller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// --- helpers shared by the DPU state tests ------------------------------------

const dpuTestSiteUefiPassword = "Dpu-Uefi-Site-Passw0rd!"

// dpuMockHost is the simulated host assigned to the DPU state tests: a
// WIWYNN GB200 NVL host with two BlueField-3 DPUs.
func dpuMockHost(t *testing.T, site *mockSite) mockHost {
	t.Helper()
	return site.mockHostWithDpus(t, "GB200", 2, 0)
}

// dpuDisc builds DpuDiscoveringState with states[i] for the host's i-th DPU.
func dpuDisc(h *testHost, states ...machinemodel.DpuDiscoveringState) State {
	m := map[machinemodel.DpuMachineID]machinemodel.DpuDiscoveringState{}
	for i, d := range h.dpus {
		m[d] = states[i%len(states)]
	}
	return machinemodel.ManagedHostStateDpuDiscoveringState{DpuStates: machinemodel.DpuDiscoveringStates{States: m}}
}

// dpuInit builds DPUInit with states[i] for the host's i-th DPU.
func dpuInit(h *testHost, states ...machinemodel.DpuInitState) State {
	m := map[machinemodel.DpuMachineID]machinemodel.DpuInitState{}
	for i, d := range h.dpus {
		m[d] = states[i%len(states)]
	}
	return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: m}}
}

// dpuOrder returns the indexes into h.dpus in the order the snapshot lists
// the DPUs, which is the order the handler walks them.
func dpuOrder(h *testHost) []int {
	h.f.t.Helper()
	var order []int
	for _, d := range h.snapshot().DpuSnapshots {
		for i, id := range h.dpus {
			if id.MachineID == d.ID {
				order = append(order, i)
			}
		}
	}
	if len(order) != len(h.dpus) {
		h.f.t.Fatalf("snapshot lists %d DPUs, host has %d", len(order), len(h.dpus))
	}
	return order
}

// dpuSeedSiteUefi provides what a Core site has before any host is
// ingested: the site-wide dpu_uefi rotation target row and the site DPU
// UEFI credential in the credential store.
func dpuSeedSiteUefi(f *fixture) {
	f.t.Helper()
	if n := scalar[int](f, "SELECT count(*) FROM sitewide_credential_rotation WHERE credential_type = 'dpu_uefi'"); n == 0 {
		if _, err := exploredb.SetInitialTargetVersion(bg, f.pool, exploredb.RotationTypeDpuUefi, "{}"); err != nil {
			f.t.Fatal(err)
		}
		f.t.Log("seeded sitewide_credential_rotation dpu_uefi target version 0 (the migrations do not)")
	}
	if err := f.store.SetCredentials(bg, secrets.DpuUefiSiteDefault(0), secrets.NewCredentials("", dpuTestSiteUefiPassword)); err != nil {
		f.t.Fatal(err)
	}
}

// dpuMockFirmware reads the BMC, CEC and NIC firmware versions a simulated
// DPU reports, the way check_fw_component_version does.
func dpuMockFirmware(f *fixture, ep bmcEndpoint) (bmc, cec, nic string) {
	f.t.Helper()
	client := f.bmcClient(ep)
	read := func(id string) string {
		inv, err := client.GetFirmware(bg, id)
		if err != nil {
			f.t.Fatalf("GetFirmware(%s) on %s: %v", id, ep.ip, err)
		}
		if inv.Version == nil {
			f.t.Fatalf("GetFirmware(%s) on %s: no version", id, ep.ip)
		}
		return *inv.Version
	}
	return read("BMC_Firmware"), read("Bluefield_FW_ERoT"), read("DPU_NIC")
}

// dpuSetSiteFirmware configures the site's expected BlueField-3 firmware
// (Core's `[dpu_config.dpu_models]`).
func dpuSetSiteFirmware(f *fixture, bmc, cec, nic string) {
	models := dpuDefaultModels()
	for _, m := range models {
		if m.Model == "Bluefield 3 SmartNIC Main Card" {
			m.Components[explorermodel.FirmwareBmc].KnownFirmware = []preingestion.FirmwareEntry{dpuStandardFirmwareEntry(bmc)}
			m.Components[explorermodel.FirmwareCec].KnownFirmware = []preingestion.FirmwareEntry{dpuStandardFirmwareEntry(cec)}
			m.Components[explorermodel.FirmwareNic].KnownFirmware = []preingestion.FirmwareEntry{dpuStandardFirmwareEntry(nic)}
		}
	}
	f.site.Dpu.HardwareModels = preingestion.NewFirmwareConfig("", nil, models)
}

// dpuSiteFirmwareFromMock sets the site's expected BlueField-3 firmware to
// what the simulated DPUs report. The simulator's DPU firmware versions are
// fixed when it starts (machine-a-tron takes them from the Core API it was
// started against) and no Redfish call the DPU states make changes them,
// so with Core's default versions WaitingForPlatformConfiguration waits
// forever on this simulator (TestDpuMockPlatformConfigurationFirmwareWait).
func dpuSiteFirmwareFromMock(f *fixture, mh mockHost) {
	f.t.Helper()
	bmc, cec, nic := dpuMockFirmware(f, mh.dpus[0])
	for _, ep := range mh.dpus[1:] {
		if b, c, n := dpuMockFirmware(f, ep); b != bmc || c != cec || n != nic {
			f.t.Fatalf("simulated DPUs report different firmware: %q %q %q vs %q %q %q", bmc, cec, nic, b, c, n)
		}
	}
	f.t.Logf("simulated DPU firmware: BMC %q, CEC %q, NIC %q; site dpu_models set to match", bmc, cec, nic)
	dpuSetSiteFirmware(f, bmc, cec, nic)
}

// dpuReportNetworkReady does what the DPU agent's network status report
// does (core/dpu_network.go): an observation acknowledging the host's
// network config version and a health report without alerts.
func dpuReportNetworkReady(h *testHost, dpu machinemodel.DpuMachineID) {
	h.f.t.Helper()
	version := h.snapshot().HostSnapshot.NetworkConfig.Version
	now := time.Now().UTC()
	applied, err := machinedb.UpdateNetworkStatusObservation(bg, h.f.pool, dpu, machinemodel.MachineNetworkStatusObservation{
		MachineID: dpu, ObservedAt: now, NetworkConfigVersion: &version,
	})
	if err != nil || !applied {
		h.f.t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
	}
	if err := machinedb.UpdateDpuAgentHealthReport(bg, h.f.pool, dpu, machinemodel.EmptyHealthReport(machinemodel.HealthReportDpuAgentSource, now)); err != nil {
		h.f.t.Fatal(err)
	}
}

// dpuBackdateRebootRequest moves a machine's last reboot request back in
// time, keeping its mode: the test's way to let a wait that is measured
// from the request (power_down_wait, failure_retry_time) elapse without
// shortening it.
func dpuBackdateRebootRequest(h *testHost, id machinemodel.MachineID, by time.Duration) {
	h.f.t.Helper()
	last := h.machine(id).Row.LastRebootRequested
	if last == nil {
		h.f.t.Fatalf("machine %s has no last_reboot_requested", id)
	}
	request := *last
	request.Time = request.Time.Add(-by)
	if err := machinedb.RecordRebootRequest(bg, h.f.pool, id, request); err != nil {
		h.f.t.Fatal(err)
	}
}

// dpuEnsurePower sets a simulated machine's power state and waits for the
// BMC to report it.
func dpuEnsurePower(f *fixture, ep bmcEndpoint, on bool) {
	f.t.Helper()
	client := f.bmcClient(ep)
	want, action := bmcexplorer.PowerStateOff, ResetForceOff
	if on {
		want, action = bmcexplorer.PowerStateOn, ResetOn
	}
	requested := false
	for i := 0; i < 120; i++ {
		state, err := powerState(bg, client)
		if err != nil {
			f.t.Fatalf("power state of %s: %v", ep.ip, err)
		}
		if powerIs(state, want) {
			return
		}
		// A machine in a transitional state (PoweringOn after an earlier
		// test) refuses the action; it is asked again until it takes it.
		if !requested {
			if err := setPower(bg, client, action); err != nil {
				f.t.Logf("set power %s on %s (state %s): %v", action, ep.ip, powerStateName(state), err)
			} else {
				requested = true
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	f.t.Fatalf("%s did not reach power state %s", ep.ip, want)
}

// dpuWaitPower waits for a simulated machine to report a power state
// without requesting one.
func dpuWaitPower(f *fixture, ep bmcEndpoint, want bmcexplorer.PowerState) {
	f.t.Helper()
	client := f.bmcClient(ep)
	for i := 0; i < 240; i++ {
		state, err := powerState(bg, client)
		if err != nil {
			f.t.Fatalf("power state of %s: %v", ep.ip, err)
		}
		if powerIs(state, want) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	f.t.Fatalf("%s did not reach power state %s", ep.ip, want)
}

func dpuPower(f *fixture, ep bmcEndpoint) string {
	f.t.Helper()
	state, err := powerState(bg, f.bmcClient(ep))
	if err != nil {
		f.t.Fatalf("power state of %s: %v", ep.ip, err)
	}
	return powerStateName(state)
}

func outcomeText(o statecontroller.PersistentStateHandlerOutcome) string {
	if o.Outcome == statecontroller.OutcomeError {
		return o.Err
	}
	return o.Reason
}

// dpuStateText renders a state for the walk log: the top-level state and,
// for the per-DPU states, each DPU's substate in h.dpus order.
func dpuStateText(h *testHost, state State) string {
	sub := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			h.f.t.Fatal(err)
		}
		return string(b)
	}
	switch s := state.(type) {
	case machinemodel.ManagedHostStateDpuDiscoveringState:
		var parts []string
		for i, d := range h.dpus {
			parts = append(parts, fmt.Sprintf("dpu%d=%s", i, sub(s.DpuStates.States[d])))
		}
		return "DpuDiscoveringState[" + strings.Join(parts, " ") + "]"
	case machinemodel.ManagedHostStateDPUInit:
		var parts []string
		for i, d := range h.dpus {
			parts = append(parts, fmt.Sprintf("dpu%d=%s", i, sub(s.DpuStates.States[d])))
		}
		return "DPUInit[" + strings.Join(parts, " ") + "]"
	}
	return stateJSON(h.f.t, state)
}

// --- the walks ------------------------------------------------------------------

// TestDpuWalkTwoDpuHost walks a simulated two-DPU host, one controller
// iteration at a time, from the state site explorer's machine creation
// leaves a new host in (ConfigureAstra/EnableNics) to the first HostInit
// state. The site is at Core's defaults except the expected DPU firmware
// versions (see dpuSiteFirmwareFromMock). Each wait is satisfied the way
// the real RPC does it.
func TestDpuWalkTwoDpuHost(t *testing.T) {
	f, site := newMockFixture(t)
	mh := dpuMockHost(t, site)
	dpuSeedSiteUefi(f)
	dpuSiteFirmwareFromMock(f, mh)
	dpuEnsurePower(f, mh.host, true)
	for _, d := range mh.dpus {
		dpuEnsurePower(f, d, true)
	}
	h := f.newMockHost(site, mh, machinemodel.ManagedHostStateConfigureAstra{ConfigureAstraState: machinemodel.ConfigureAstraStateEnableNics{}})

	var passed []string
	record := func() string {
		state, _ := h.state()
		name := dpuStateText(h, state)
		if len(passed) == 0 || passed[len(passed)-1] != name {
			passed = append(passed, name)
		}
		return name
	}
	record()
	sameWait, retries := 0, 0
	lastReason := ""
	for i := 0; i < 200; i++ {
		f.run(h)
		name := record()
		o := h.outcome()
		t.Logf("iteration %02d: %s | %s %q", i, name, o.Outcome, outcomeText(o))
		state, _ := h.state()
		if hostInit, ok := state.(machinemodel.ManagedHostStateHostInit); ok {
			if _, ok := hostInit.MachineState.(machinemodel.MachineStateEnableIpmiOverLan); !ok {
				t.Fatalf("first HostInit state = %s, want HostInit/EnableIpmiOverLan", name)
			}
			t.Logf("states passed through:\n  %s", strings.Join(passed, "\n  "))
			return
		}
		switch o.Outcome {
		case statecontroller.OutcomeError:
			// restart_dpu refuses a DPU whose BMC reports a transitional
			// power state (the simulated DPUs boot when the host powers
			// on) and Core retries on the next iteration.
			if !strings.Contains(o.Err, "cannot restart DPU while its power state is") {
				t.Fatalf("iteration %d: error outcome in %s: %s", i, name, o.Err)
			}
			retries++
			if retries > 60 {
				t.Fatalf("iteration %d: still failing in %s: %s", i, name, o.Err)
			}
			time.Sleep(time.Second)
		case statecontroller.OutcomeWait:
			if o.Reason == lastReason {
				sameWait++
			} else {
				sameWait, lastReason = 0, o.Reason
			}
			if sameWait > 20 {
				t.Fatalf("stuck in %s: %s", name, o.Reason)
			}
			switch {
			case strings.Contains(o.Reason, "discovery and reboot"):
				// Scout's discovery RPC on each DPU (core/machine_scout.go).
				// Scout runs on a booted DPU, so wait for the restart the
				// controller requested to finish first.
				for _, ep := range mh.dpus {
					dpuWaitPower(f, ep, bmcexplorer.PowerStateOn)
				}
				for _, d := range h.dpus {
					if err := machinedb.UpdateDiscoveryTime(bg, f.pool, d.MachineID); err != nil {
						t.Fatal(err)
					}
				}
			case strings.Contains(o.Reason, "power_down_wait"):
				dpuBackdateRebootRequest(h, h.host.MachineID, f.site.MachineStateController.PowerDownWait+time.Second)
			case strings.Contains(o.Reason, "apply network config"):
				for _, d := range h.dpus {
					dpuReportNetworkReady(h, d)
				}
			default:
				// Waits on the simulated hardware itself.
				time.Sleep(time.Second)
			}
		}
	}
	t.Fatalf("no HostInit state after 200 iterations; states passed through: %v", passed)
}

// TestDpuWalkZeroDpuHost walks a host without DPUs from
// ConfigureAstra/EnableNics to its first HostInit state at Core's defaults:
// it needs no BMC.
func TestDpuWalkZeroDpuHost(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(0, machinemodel.ManagedHostStateConfigureAstra{ConfigureAstraState: machinemodel.ConfigureAstraStateEnableNics{}})

	f.run(h)
	empty := machinemodel.ManagedHostStateDpuDiscoveringState{DpuStates: machinemodel.DpuDiscoveringStates{
		States: map[machinemodel.DpuMachineID]machinemodel.DpuDiscoveringState{}}}
	h.wantState(empty)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(empty)
	t.Logf("ConfigureAstra/EnableNics -> %s", machinemodel.Display(empty))

	f.run(h)
	want := machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForPlatformConfiguration{RetryCount: 0}}
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)
	t.Logf("-> %s", machinemodel.Display(want))
}

// TestDpuMockBfbInstall runs the Redfish BFB install of
// DPUInit/InstallDpuOs on one simulated DPU: SimpleUpdate of forge.bfb to
// DPU_OS, polling the task, and the move to Init. The same task is used to
// exercise EnableSecureBoot/WaitCertificateUpload's task polling. It is the
// last DPU test because the install replaces the DPU's OS image and
// restarts the DPU.
func TestDpuMockBfbInstall(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	target := dpuNth(h, 1)
	failed := machinemodel.DpuInitStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateInstallationError{Msg: "left as is"}}
	h.setState(dpuInitOrdered(h, failed, machinemodel.DpuInitStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateInstallingBFB{}}), time.Now())

	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	state, _ := h.state()
	install, ok := state.(machinemodel.ManagedHostStateDPUInit).DpuStates.States[target].(machinemodel.DpuInitStateInstallDpuOs)
	if !ok {
		t.Fatalf("state after InstallingBFB = %s", dpuStateText(h, state))
	}
	waiting, ok := install.Substate.(machinemodel.InstallDpuOsStateWaitForInstallComplete)
	if !ok || waiting.TaskID == "" || waiting.Progress != "0" {
		t.Fatalf("state after InstallingBFB = %s, want WaitForInstallComplete with a task id and progress 0", dpuStateText(h, state))
	}
	t.Logf("BFB install task: %s", waiting.TaskID)
	h.wantLastHistory(state)
	installState := state

	// Poll the install once while it runs.
	f.run(h)
	if o := h.outcome(); o.Outcome == statecontroller.OutcomeWait {
		h.wantOutcome(statecontroller.OutcomeWait, "Waiting for BFB install to complete: ", "%")
		t.Logf("observed the running install: %q", o.Reason)
		h.wantState(installState)
	} else {
		t.Logf("the install had finished before the first poll (%s): the running-install wait was not observed", o.Outcome)
	}

	// The same task polled as a certificate upload task.
	upload := machinemodel.DpuDiscoveringStateEnableSecureBoot{
		EnableSecureBootState: machinemodel.SetSecureBootStateWaitCertificateUpload{TaskID: waiting.TaskID}, Count: 0}
	reboot := machinemodel.DpuDiscoveringStateRebootAllDPUS{}
	h.setState(dpuDiscOrdered(h, reboot, upload), time.Now())
	uploaded := dpuDiscOrdered(h, reboot, machinemodel.DpuDiscoveringStateEnableSecureBoot{
		EnableSecureBootState: machinemodel.SetSecureBootStateSetSecureBoot{}, Count: 0})
	trail := dpuDrive(h, 120, func(s State) bool { return sameJSON(stateJSON(t, s), stateJSON(t, uploaded)) })
	if dpuTrailHas(trail, "Waiting for certificate upload task "+waiting.TaskID+" to complete") {
		t.Log("observed the wait for the running task")
	} else {
		t.Log("the task had completed before the first poll: the running-task wait was not observed")
	}

	// Back to the install: the task is complete, the DPU moves to Init.
	h.setState(installState, time.Now())
	done := func(s State) bool {
		init, ok := s.(machinemodel.ManagedHostStateDPUInit)
		if !ok {
			return false
		}
		_, ok = init.DpuStates.States[target].(machinemodel.DpuInitStateInit)
		return ok
	}
	dpuDrive(h, 120, done)
	h.wantState(dpuInitOrdered(h, failed, machinemodel.DpuInitStateInit{}))
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
}
