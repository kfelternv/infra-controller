package machinecontroller

import (
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// e2eDpuWalk runs controller iterations on a new host until it enters
// HostInit, satisfying each wait the way the real RPC does (the loop of
// TestDpuWalkTwoDpuHost). It returns the states passed through.
func e2eDpuWalk(t *testing.T, f *fixture, h *testHost, mh mockHost) []string {
	t.Helper()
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
			return passed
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
	return nil
}

// TestEndToEndTwoDpuHostToReady takes one simulated GB200 host with two
// BlueField-3 DPUs from the state machine creation leaves it in
// (ConfigureAstra/EnableNics) to Ready without DPF, one controller iteration
// at a time through the real framework, against the bmc-mock. Nothing is
// placed in a later state by the test: every state is reached by a handler
// transition. Waits are satisfied with the machinedb setters the RPC
// handlers use; configured durations are passed by making the state or the
// request old, never by shortening the configuration.
//
// The site is at Core's defaults except the expected DPU firmware versions,
// which are set to what the simulated DPUs report (they report none, and
// with Core's defaults the host waits in DPUInit/WaitingForPlatformConfiguration
// for a firmware update the simulation never performs).
func TestEndToEndTwoDpuHostToReady(t *testing.T) {
	f, site := newMockFixture(t)
	mh := dpuMockHost(t, site)
	dpuSeedSiteUefi(f)
	if err := site.store.SetCredentials(bg, secrets.HostUefiSiteDefault(0), secrets.NewCredentials("", "site-uefi-password")); err != nil {
		t.Fatal(err)
	}
	dpuSiteFirmwareFromMock(f, mh)
	dpuEnsurePower(f, mh.host, true)
	for _, d := range mh.dpus {
		dpuEnsurePower(f, d, true)
	}
	h := f.newMockHost(site, mh, machinemodel.ManagedHostStateConfigureAstra{ConfigureAstraState: machinemodel.ConfigureAstraStateEnableNics{}})
	bmc := f.bmcClient(mh.host)
	hostinitUseMockBootNic(t, f, h, bmc)

	passed := e2eDpuWalk(t, f, h, mh)
	t.Logf("DPU states passed through:\n  %s", strings.Join(passed, "\n  "))

	seq := hostinitWalk(t, f, h, bmc, func(s machinemodel.ManagedHostState) bool {
		_, ok := s.(machinemodel.ManagedHostStateReady)
		return ok
	})
	t.Logf("host states passed through:\n  %s", strings.Join(seq, "\n  "))
	h.wantState(machinemodel.ManagedHostStateReady{})
	h.wantLastHistory(machinemodel.ManagedHostStateReady{})

	// Ready is steady: further iterations keep it there.
	_, version := h.state()
	for i := 0; i < 2; i++ {
		f.run(h)
		h.wantState(machinemodel.ManagedHostStateReady{})
		o := h.outcome()
		t.Logf("Ready iteration %d: %s %q", i, o.Outcome, outcomeText(o))
		if o.Outcome == statecontroller.OutcomeError {
			t.Fatalf("Ready iteration %d: %s", i, o.Err)
		}
	}
	if _, after := h.state(); after != version {
		t.Fatalf("Ready state version changed: %s -> %s", version, after)
	}
}
