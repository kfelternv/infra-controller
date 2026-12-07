package machinecontroller

import (
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// These tests run the Redfish branches of the DPU states against the
// simulated GB200 host with two BlueField-3 DPUs. Each sets the BMC state
// it needs first: power and secure boot persist between tests and runs.

const dpuRestartRetryError = "cannot restart DPU while its power state is"

// dpuMockSetup returns a fixture and the simulated host with the host and
// its DPUs powered on.
func dpuMockSetup(t *testing.T) (*fixture, *mockSite, mockHost) {
	t.Helper()
	f, site := newMockFixture(t)
	mh := dpuMockHost(t, site)
	dpuEnsurePower(f, mh.host, true)
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
	return f, site, mh
}

// dpuDrive runs controller iterations, logging each, until done reports
// true for the persisted state. A wait sleeps a second (the simulated
// hardware is what is waited for); an error outcome fails the test unless
// it contains one of retriable, which Core retries on the next iteration.
func dpuDrive(h *testHost, max int, done func(State) bool, retriable ...string) []string {
	t := h.f.t
	t.Helper()
	var trail []string
	for i := 0; i < max; i++ {
		h.f.run(h)
		state, _ := h.state()
		name := dpuStateText(h, state)
		o := h.outcome()
		t.Logf("iteration %02d: %s | %s %q", i, name, o.Outcome, outcomeText(o))
		trail = append(trail, name+" | "+o.Outcome+" "+outcomeText(o))
		if done(state) {
			return trail
		}
		switch o.Outcome {
		case statecontroller.OutcomeError:
			ok := false
			for _, r := range retriable {
				ok = ok || strings.Contains(o.Err, r)
			}
			if !ok {
				t.Fatalf("iteration %d: error outcome in %s: %s", i, name, o.Err)
			}
			time.Sleep(time.Second)
		case statecontroller.OutcomeWait:
			time.Sleep(time.Second)
		}
	}
	t.Fatalf("not done after %d iterations", max)
	return nil
}

func dpuTrailHas(trail []string, sub string) bool {
	for _, s := range trail {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// dpuAllInit reports whether the state is DPUInit with every DPU in a
// substate accepted by ok.
func dpuAllInit(ok func(machinemodel.DpuInitState) bool) func(State) bool {
	return func(state State) bool {
		s, isInit := state.(machinemodel.ManagedHostStateDPUInit)
		if !isInit {
			return false
		}
		for _, d := range s.DpuStates.States {
			if !ok(d) {
				return false
			}
		}
		return true
	}
}

func dpuAllDisc(ok func(machinemodel.DpuDiscoveringState) bool) func(State) bool {
	return func(state State) bool {
		s, isDisc := state.(machinemodel.ManagedHostStateDpuDiscoveringState)
		if !isDisc {
			return false
		}
		for _, d := range s.DpuStates.States {
			if !ok(d) {
				return false
			}
		}
		return true
	}
}

func dpuSecureBoot(f *fixture, ep bmcEndpoint) string {
	status, err := f.bmcClient(ep).SecureBootStatus(bg)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(status)
}

// --- WaitingForPlatformConfiguration: site UEFI prerequisites --------------------
//
// This test is first in the file: it needs the credential store before any
// test stores the site DPU UEFI credential (the store is shared by the
// fixtures of one test process).

func TestDpuMockPlatformConfigurationSiteUefiMissing(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	if creds, err := site.store.GetCredentials(bg, secrets.DpuUefiSiteDefault(0)); err != nil || creds != nil {
		t.Skipf("the site DPU UEFI credential is already stored (%v)", err)
	}
	dpuSiteFirmwareFromMock(f, mh)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	state := dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformConfiguration{})

	if n := scalar[int](f, "SELECT count(*) FROM sitewide_credential_rotation WHERE credential_type = 'dpu_uefi'"); n == 0 {
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantError(h, "no site-wide DpuUefi rotation target row exists")
		dpuLogOutcome(h)
		dpuWantNoTransition(h, state, v.String())
		if _, err := exploredb.SetInitialTargetVersion(bg, f.pool, exploredb.RotationTypeDpuUefi, "{}"); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Log("the migrations seed the dpu_uefi rotation target row; the missing-row error is not exercised")
	}

	// With the target row but no site credential in the store.
	if n := scalar[int](f, "SELECT count(*) FROM sitewide_credential_rotation WHERE credential_type = 'dpu_uefi'"); n == 0 {
		t.Fatal("no dpu_uefi rotation target row")
	}
	v := h.setState(state, time.Now())
	f.run(h)
	dpuWantError(h, "site UEFI credential", "is not set")
	dpuLogOutcome(h)
	dpuWantNoTransition(h, state, v.String())
	if n := scalar[int](f, "SELECT count(*) FROM device_credential_rotation WHERE credential_type = 'dpu_uefi' AND device_mac = $1::macaddr", mh.dpus[0].mac.String()); n != 0 {
		t.Fatalf("device_credential_rotation has %d dpu_uefi rows for the DPU, want none before the password is set", n)
	}
}

// --- ConfigureAstra/WaitingForPowercycle -----------------------------------------

func TestDpuMockConfigureAstraWaitingForPowercycle(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	old := time.Now().Add(-3 * time.Minute)

	// The host is off after the grace period (ACPowercycle fell back to
	// ForceOff): it is powered on and the state waits.
	dpuEnsurePower(f, mh.host, false)
	v := h.setState(dpuAstraWaitingCycle, old)
	f.run(h)
	dpuWantWait(h, "Waiting for host "+h.host.String()+" to power on after Astra AC power cycle")
	dpuWantNoTransition(h, dpuAstraWaitingCycle, v.String())
	dpuWaitPower(f, mh.host, bmcexplorer.PowerStateOn)
	last := h.machine(h.host.MachineID).Row.LastRebootRequested
	if last == nil || time.Since(last.Time) > time.Minute {
		t.Fatalf("host last_reboot_requested = %+v, want the power-on request", last)
	}
	t.Logf("host last_reboot_requested after the power-on: mode %s", last.Mode)

	// The power-on request restarts the grace period.
	f.run(h)
	dpuWantWait(h, "AC power cycle grace period")
	dpuWantNoTransition(h, dpuAstraWaitingCycle, v.String())

	// The host is on after the grace period: DPU discovery starts.
	dpuBackdateRebootRequest(h, h.host.MachineID, 2*time.Minute+time.Second)
	f.run(h)
	want := dpuDisc(h, machinemodel.DpuDiscoveringStateInitializing{})
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
}

// --- DpuDiscoveringState -----------------------------------------------------------

func TestDpuMockEnableRshim(t *testing.T) {
	cases := []struct {
		name       string
		secureBoot bool
		firmware   string
		want       machinemodel.DpuDiscoveringState
	}{
		{"Core default: secure boot not enabled by the site", false, "BF-24.10-5",
			machinemodel.DpuDiscoveringStateDisableSecureBoot{DisableSecureBootState: dpuCheckSecureBoot, Count: 0}},
		{"site enables secure boot, DPU BMC firmware older than 24.10", true, "BF-24.07-14",
			machinemodel.DpuDiscoveringStateDisableSecureBoot{DisableSecureBootState: dpuCheckSecureBoot, Count: 0}},
		{"site enables secure boot, DPU BMC firmware 24.10", true, "BF-24.10-5",
			machinemodel.DpuDiscoveringStateEnableSecureBoot{EnableSecureBootState: dpuCheckSecureBoot, Count: 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, site, mh := dpuMockSetup(t)
			if f.site.DpuEnableSecureBoot {
				t.Fatal("dpu_enable_secure_boot is true by default; Core's default is false")
			}
			f.site.DpuEnableSecureBoot = c.secureBoot
			h := f.newHost(hostSpec{state: dpuAstraEnableNics, hostBMC: mh.host, dpuBMCs: mh.dpus, reports: site.reports, dpuFirmware: c.firmware})
			// The handler ignores a failure of this call; record whether
			// the simulator serves it.
			for i, d := range mh.dpus {
				t.Logf("EnableBmcRshim on DPU %d: %v", i, f.bmcClient(d).EnableBmcRshim(bg))
			}
			rshim := machinemodel.DpuDiscoveringStateEnableRshim{}
			h.setState(dpuDisc(h, rshim), time.Now())
			f.run(h)
			want := dpuDiscOrdered(h, c.want, rshim)
			h.wantOutcome(statecontroller.OutcomeTransition)
			h.wantState(want)
			h.wantLastHistory(want)
		})
	}
}

// The secure boot procedure in both directions: SetSecureBoot, two
// restarts with a wait for the DPU to boot before the second, and the
// status check. Enabling ends in DPUInit/InstallDpuOs/InstallingBFB;
// disabling ends in SetUefiHttpBoot.
func TestDpuMockSecureBootCycles(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	t.Cleanup(func() {
		for i, d := range mh.dpus {
			if err := f.bmcClient(d).SetSecureBoot(bg, false); err != nil {
				t.Logf("cleanup: SetSecureBoot(false) on DPU %d: %v", i, err)
			}
			t.Logf("cleanup: DPU %d secure boot status %s", i, dpuSecureBoot(f, d))
		}
	})
	for i, d := range mh.dpus {
		if status := dpuSecureBoot(f, d); status != string(bmcexplorer.SecureBootDisabled) {
			t.Fatalf("DPU %d secure boot status = %s before the test, want Disabled", i, status)
		}
	}
	h := f.newMockHost(site, mh, dpuAstraEnableNics)

	// Enable. Core moves every DPU to DPUInit as soon as one DPU reports
	// secure boot enabled.
	h.setState(dpuDisc(h, machinemodel.DpuDiscoveringStateEnableSecureBoot{
		EnableSecureBootState: machinemodel.SetSecureBootStateSetSecureBoot{}, Count: 0}), time.Now())
	installing := func(s machinemodel.DpuInitState) bool {
		install, ok := s.(machinemodel.DpuInitStateInstallDpuOs)
		if !ok {
			return false
		}
		_, ok = install.Substate.(machinemodel.InstallDpuOsStateInstallingBFB)
		return ok
	}
	trail := dpuDrive(h, 80, dpuAllInit(installing))
	for _, want := range []string{`"reboot_count":0`, `"reboot_count":1`, `"enablesecureboot","count":1,"enable_secure_boot_state":{"disablesecurebootstate":"checksecurebootstatus"}`} {
		if !dpuTrailHas(trail, want) {
			t.Errorf("enable cycle did not pass through a state with %s", want)
		}
	}
	first := mh.dpus[dpuOrder(h)[0]]
	if status := dpuSecureBoot(f, first); status != string(bmcexplorer.SecureBootEnabled) {
		t.Fatalf("secure boot status of the first DPU after the enable cycle = %s, want Enabled", status)
	}
	for i, d := range mh.dpus {
		t.Logf("after the enable cycle: DPU %d secure boot status %s", i, dpuSecureBoot(f, d))
	}

	// Disable, for both DPUs.
	h.setState(dpuDisc(h, machinemodel.DpuDiscoveringStateDisableSecureBoot{DisableSecureBootState: dpuCheckSecureBoot, Count: 0}), time.Now())
	// A DPU that is done goes on to SetUefiHttpBoot and RebootAllDPUS
	// while the other is still in the procedure.
	disabled := func(s machinemodel.DpuDiscoveringState) bool {
		switch s.(type) {
		case machinemodel.DpuDiscoveringStateSetUefiHttpBoot, machinemodel.DpuDiscoveringStateRebootAllDPUS:
			return true
		}
		return false
	}
	trail = dpuDrive(h, 120, dpuAllDisc(disabled))
	for _, want := range []string{`"setsecureboot"`, `"reboot_count":0`, `"reboot_count":1`, `"checksecurebootstatus"},"count":1`,
		"to come back up from last reboot; time since last reboot: "} {
		if !dpuTrailHas(trail, want) {
			t.Errorf("disable cycle did not pass through a state with %s", want)
		}
	}
	// The wait of the second check ("; DisableSecureBoot cycle: 1") is only
	// seen when an iteration runs while the simulated DPU is still booting,
	// which depends on the simulator's timing.
	t.Logf("second-check wait observed: %v", dpuTrailHas(trail, "; DisableSecureBoot cycle: 1"))
	for i, d := range mh.dpus {
		if status := dpuSecureBoot(f, d); status != string(bmcexplorer.SecureBootDisabled) {
			t.Errorf("DPU %d secure boot status after the disable cycle = %s, want Disabled", i, status)
		}
	}
}

// EnableSecureBoot/CheckSecureBootStatus with secure boot disabled asks
// the BMC whether a platform key is enrolled.
func TestDpuMockEnableSecureBootPlatformKey(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	state := dpuDisc(h, machinemodel.DpuDiscoveringStateEnableSecureBoot{EnableSecureBootState: dpuCheckSecureBoot, Count: 0})
	v := h.setState(state, time.Now())
	f.run(h)
	o := h.outcome()
	t.Logf("outcome: %s %q", o.Outcome, outcomeText(o))
	if o.Outcome != statecontroller.OutcomeError || !strings.Contains(o.Err, "has_platform_key") {
		t.Fatalf("outcome = %s %q; the simulator was expected not to serve has_platform_key (HTTP 404)", o.Outcome, outcomeText(o))
	}
	dpuWantNoTransition(h, state, v.String())
}

func TestDpuMockWaitCertificateUploadUnknownTask(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	state := dpuDisc(h, machinemodel.DpuDiscoveringStateEnableSecureBoot{
		EnableSecureBootState: machinemodel.SetSecureBootStateWaitCertificateUpload{TaskID: "no-such-task"}, Count: 0})
	v := h.setState(state, time.Now())
	f.run(h)
	dpuWantError(h, "certificate_upload_status")
	dpuLogOutcome(h)
	dpuWantNoTransition(h, state, v.String())
}

func TestDpuMockSetUefiHttpBootAndRebootAllDpus(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	httpBoot, reboot := machinemodel.DpuDiscoveringStateSetUefiHttpBoot{}, machinemodel.DpuDiscoveringStateRebootAllDPUS{}
	h.setState(dpuDisc(h, httpBoot), time.Now())

	f.run(h)
	want := dpuDiscOrdered(h, reboot, httpBoot)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)

	// The first DPU waits for the second (its wait is not the reported
	// outcome: the second DPU's transition is).
	f.run(h)
	want = dpuDisc(h, reboot)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	for _, d := range h.dpus {
		if last := h.machine(d.MachineID).Row.LastRebootRequested; last != nil {
			t.Fatalf("DPU %s last_reboot_requested = %+v before RebootAllDPUS ran", d, last)
		}
	}

	// Every DPU is restarted and the host enters DPUInit/Init.
	before := time.Now().Add(-time.Second)
	f.run(h)
	want = dpuInit(h, machinemodel.DpuInitStateInit{})
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)
	for i, d := range h.dpus {
		last := h.machine(d.MachineID).Row.LastRebootRequested
		if last == nil || last.Time.Before(before) || last.Mode != machinemodel.MachineLastRebootRequestedModeReboot {
			t.Fatalf("DPU %d last_reboot_requested = %+v, want a Reboot request from this iteration", i, last)
		}
		t.Logf("DPU %d power state right after the restart: %s", i, dpuPower(f, mh.dpus[i]))
	}
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
}

// --- DPUInit -----------------------------------------------------------------------

func TestDpuMockInitRestartsDpus(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	state := dpuInit(h, machinemodel.DpuInitStateInit{})
	v := h.setState(state, time.Now().Add(-time.Second))

	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, "discovery and reboot")
	dpuWantNoTransition(h, state, v.String())

	for _, d := range h.dpus {
		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, d.MachineID); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().Add(-time.Second)
	f.run(h)
	want := dpuInit(h, dpuPowercycleOff)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)
	for i, d := range h.dpus {
		last := h.machine(d.MachineID).Row.LastRebootRequested
		if last == nil || last.Time.Before(before) || last.Mode != machinemodel.MachineLastRebootRequestedModeReboot {
			t.Fatalf("DPU %d last_reboot_requested = %+v, want a Reboot request from this iteration", i, last)
		}
	}
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
}

// The host power cycle between DPU discovery and platform configuration:
// ForceOff, wait until the BMC reports Off, wait power_down_wait, On.
func TestDpuMockPlatformPowercycle(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	powerOff := machinemodel.DpuInitStateWaitingForPlatformPowerOff{}

	// WaitingForPlatformPowerOff while the host is still on: wait.
	state := dpuInit(h, powerOff)
	v := h.setState(state, time.Now())
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for host "+h.host.String()+" to power off before powering it on")
	dpuWantNoTransition(h, state, v.String())

	// WaitingForPlatformPowercycle/Off: the host is forced off.
	h.setState(dpuInit(h, dpuPowercycleOff), time.Now())
	before := time.Now().Add(-time.Second)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(state)
	h.wantLastHistory(state)
	last := h.machine(h.host.MachineID).Row.LastRebootRequested
	if last == nil || last.Time.Before(before) || last.Mode != machinemodel.MachineLastRebootRequestedModePowerOff {
		t.Fatalf("host last_reboot_requested = %+v, want a PowerOff request from this iteration", last)
	}
	dpuWaitPower(f, mh.host, bmcexplorer.PowerStateOff)

	// WaitingForPlatformPowerOff with the host off.
	f.run(h)
	on := dpuInit(h, dpuPowercycleOn)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(on)
	h.wantLastHistory(on)

	// WaitingForPlatformPowercycle/On: power_down_wait from the power-off request.
	_, v = h.state()
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeWait, "Waiting for power_down_wait (2m) to elapse before powering on host")
	dpuWantNoTransition(h, on, v.String())
	if p := dpuPower(f, mh.host); p != "Off" {
		t.Fatalf("host power state during power_down_wait = %s, want Off", p)
	}

	dpuBackdateRebootRequest(h, h.host.MachineID, 2*time.Minute+time.Second)
	f.run(h)
	want := dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformConfiguration{})
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(want)
	h.wantLastHistory(want)
	dpuWaitPower(f, mh.host, bmcexplorer.PowerStateOn)
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
}

// WaitingForPlatformConfiguration waits while a DPU's BMC, CEC or NIC
// firmware is not the version the site expects.
func TestDpuMockPlatformConfigurationFirmwareWait(t *testing.T) {
	_, _, mh := dpuMockSetup(t)
	cases := []struct {
		name string
		// configure sets the site firmware from the versions the DPUs report.
		configure func(f *fixture, bmc, cec, nic string)
		reason    func(bmc, cec, nic string) string
	}{
		{"Core default versions", func(*fixture, string, string, string) {},
			func(bmc, _, _ string) string {
				return "Bmc FW not yet at the expected version. Expected: BF-25.10-24, Current: " + bmc
			}},
		// The simulated DPUs report an empty CEC version, which
		// version_compare orders before CEC_MIN_RESET_VERSION: the check
		// ends without a wait (the host power cycle updates the CEC) and
		// without looking at the NIC.
		{"CEC older than the minimum reset version ends the check", func(f *fixture, bmc, cec, nic string) {
			dpuSeedSiteUefi(f)
			dpuSetSiteFirmware(f, bmc, "00.02.0195.0000_n02", "32.47.3576")
		}, nil},
		{"NIC differs", func(f *fixture, bmc, cec, nic string) { dpuSetSiteFirmware(f, bmc, cec, "32.47.3576") },
			func(_, _, nic string) string {
				return "Nic FW not yet at the expected version. Expected: 32.47.3576, Current: " + nic
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, site := newMockFixture(t)
			bmc, cec, nic := dpuMockFirmware(f, mh.dpus[0])
			if bmc == "BF-25.10-24" || cec == "00.02.0195.0000_n02" || nic == "32.47.3576" {
				t.Skipf("the simulated DPU reports Core's default firmware (%q %q %q)", bmc, cec, nic)
			}
			c.configure(f, bmc, cec, nic)
			h := f.newMockHost(site, mh, dpuAstraEnableNics)
			state := dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformConfiguration{})
			v := h.setState(state, time.Now())
			f.run(h)
			dpuLogOutcome(h)
			if c.reason == nil {
				if cmp, ok := bmcexplorer.CompareVersions(cec, "00.02.0180.0000"); !ok || cmp >= 0 {
					t.Skipf("the simulated DPU reports CEC %q, not older than 00.02.0180.0000", cec)
				}
				o := h.outcome()
				if strings.Contains(outcomeText(o), "FW not yet at the expected version") {
					t.Fatalf("outcome = %s %q, want the firmware check to end without a wait", o.Outcome, outcomeText(o))
				}
				if o.Outcome != statecontroller.OutcomeTransition && !strings.Contains(o.Err, dpuRestartRetryError) {
					t.Fatalf("outcome = %s %q, want the state to go on to the platform settings", o.Outcome, outcomeText(o))
				}
				for _, d := range mh.dpus {
					dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
				}
				return
			}
			h.wantOutcome(statecontroller.OutcomeWait, c.reason(bmc, cec, nic))
			dpuWantNoTransition(h, state, v.String())
			for i, d := range h.dpus {
				if last := h.machine(d.MachineID).Row.LastRebootRequested; last != nil {
					t.Fatalf("DPU %d last_reboot_requested = %+v, want none while waiting for firmware", i, last)
				}
			}
		})
	}
}

// dpuPlatformConfiguration drives both DPUs from
// WaitingForPlatformConfiguration to WaitingForNetworkConfig and checks
// what the state owns: the UEFI password restart and the dpu_uefi
// enrollment row of each DPU, and bmc_info's firmware version.
func dpuPlatformConfiguration(t *testing.T, secureBoot bool) {
	f, site, mh := dpuMockSetup(t)
	f.site.DpuEnableSecureBoot = secureBoot
	dpuSeedSiteUefi(f)
	dpuSiteFirmwareFromMock(f, mh)
	bmcVersion, _, _ := dpuMockFirmware(f, mh.dpus[0])
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	// The DMI data scout's discovery records for a DPU; the firmware
	// version update only touches topologies that have a bios_version.
	for _, d := range h.dpus {
		f.exec(`UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info,dmi_data}',
			'{"board_name":"","board_version":"","bios_version":"4.9.0","bios_date":"","product_serial":"","board_serial":"","chassis_serial":"","product_name":"BlueField-3 SmartNIC Main Card","sys_vendor":"Nvidia"}'::jsonb)
			WHERE machine_id = $1`, d.String())
	}
	if recorded := h.machine(h.dpus[0].MachineID).Row.BmcInfo.FirmwareVersion; recorded == nil || *recorded == bmcVersion {
		t.Fatalf("bmc_info.firmware_version before the test is the reported %q or missing", bmcVersion)
	}
	h.setState(dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformConfiguration{}), time.Now())
	before := time.Now().Add(-time.Second)

	polling := func(s machinemodel.DpuInitState) bool {
		_, ok := s.(machinemodel.DpuInitStateWaitingForPlatformConfiguration)
		return !ok
	}
	trail := dpuDrive(h, 60, dpuAllInit(polling), dpuRestartRetryError)
	if !dpuTrailHas(trail, `"pollingbiossetup"`) {
		t.Errorf("no DPU passed through PollingBiosSetup")
	}
	for i, d := range h.dpus {
		m := h.machine(d.MachineID)
		if last := m.Row.LastRebootRequested; last == nil || last.Time.Before(before) || last.Mode != machinemodel.MachineLastRebootRequestedModeReboot {
			t.Errorf("DPU %d last_reboot_requested = %+v, want the restart after the UEFI password was set", i, last)
		}
		if recorded := m.Row.BmcInfo.FirmwareVersion; recorded == nil {
			t.Errorf("DPU %d has no bmc_info.firmware_version", i)
		} else if *recorded != bmcVersion {
			t.Errorf("DPU %d bmc_info.firmware_version = %q, want the reported %q", i, *recorded, bmcVersion)
		}
		n := scalar[int](f, "SELECT count(*) FROM device_credential_rotation WHERE credential_type = 'dpu_uefi' AND current_version = 0 AND device_mac = $1::macaddr", mh.dpus[i].mac.String())
		if n != 1 {
			t.Errorf("DPU %d has %d dpu_uefi device_credential_rotation rows at version 0, want 1", i, n)
		}
	}

	network := func(s machinemodel.DpuInitState) bool {
		_, ok := s.(machinemodel.DpuInitStateWaitingForNetworkConfig)
		return ok
	}
	dpuDrive(h, 60, dpuAllInit(network), dpuRestartRetryError)
	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
}

func TestDpuMockPlatformConfigurationSecureBootSite(t *testing.T) {
	dpuPlatformConfiguration(t, true)
}

func TestDpuMockPlatformConfiguration(t *testing.T) {
	dpuPlatformConfiguration(t, false)
}

// A DPU that is not network ready failure_retry_time after its last
// restart request is restarted again.
func TestDpuMockNetworkConfigRebootRetry(t *testing.T) {
	f, site, mh := dpuMockSetup(t)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	first, second := dpuNth(h, 0), dpuNth(h, 1)
	dpuReportNetworkReady(h, first)
	state := dpuInit(h, machinemodel.DpuInitStateWaitingForNetworkConfig{})
	entered := time.Now().Add(-91 * time.Minute)
	v := h.setState(state, entered)

	before := time.Now().Add(-time.Second)
	f.run(h)
	dpuWantWait(h,
		"Waiting for DPU agent to apply network config and report healthy network for DPU "+second.String()+
			": DPU agent has not reported the current network config version\nreboot status: Some(\n    RebootStatus {\n        increase_retry_count: true,\n        status: \"Has not come up after 91 minutes. Rebooting again, cycle: 1.\",\n    },\n)")
	dpuWantNoTransition(h, state, v.String())
	last := h.machine(second.MachineID).Row.LastRebootRequested
	if last == nil || last.Time.Before(before) || last.Mode != machinemodel.MachineLastRebootRequestedModeReboot {
		t.Fatalf("DPU last_reboot_requested = %+v, want a Reboot request from this iteration", last)
	}
	if other := h.machine(first.MachineID).Row.LastRebootRequested; other != nil {
		t.Fatalf("the ready DPU's last_reboot_requested = %+v, want none", other)
	}

	// The next retry is failure_retry_time after that request.
	f.run(h)
	dpuWantWait(h, "increase_retry_count: false", "Will attempt next reboot at ")
	dpuLogOutcome(h)
	dpuWantNoTransition(h, state, v.String())

	for _, d := range mh.dpus {
		dpuWaitPower(f, d, bmcexplorer.PowerStateOn)
	}
	dpuReportNetworkReady(h, second)
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(dpuHostInitIpmi)
	h.wantLastHistory(dpuHostInitIpmi)
}
