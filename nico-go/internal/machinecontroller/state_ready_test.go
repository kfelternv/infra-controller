package machinecontroller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Tests of the Ready arm (state_ready*.go; handler.rs:1384).

var readyState = machinemodel.ManagedHostStateReady{}

// readyHealthyDpus gives every DPU of the host an alert-free agent health
// report and a network observation made now, with the setters the DPU agent
// RPC uses.
func readyHealthyDpus(f *fixture, h *testHost) {
	f.t.Helper()
	for _, dpu := range h.dpus {
		if err := machinedb.UpdateDpuAgentHealthReport(bg, f.pool, dpu, machinemodel.EmptyHealthReport(machinemodel.HealthReportDpuAgentSource, time.Now())); err != nil {
			f.t.Fatal(err)
		}
		applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, dpu, machinemodel.MachineNetworkStatusObservation{MachineID: dpu, ObservedAt: time.Now().UTC()})
		if err != nil || !applied {
			f.t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
		}
	}
}

func readyHost(f *fixture, nDpus int) *testHost {
	f.t.Helper()
	h := f.newFakeHost(nDpus, readyState)
	readyHealthyDpus(f, h)
	return h
}

// readyMerges returns the sources of the host's merge health reports.
func readyMerge(h *testHost, source string) (machinemodel.HealthReport, bool) {
	r, ok := h.snapshot().HostSnapshot.HealthReports.Merges[source]
	return r, ok
}

func readySetHostColumn(f *fixture, h *testHost, assignment string, args ...any) {
	f.t.Helper()
	f.exec("UPDATE machines SET "+assignment+" WHERE id = $1", append([]any{h.host.String()}, args...)...)
}

func readyJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := machinemodel.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// readySetDesiredBootInterface stores a desired boot interface for the
// host; verifiedAt nil leaves it pending.
func readySetDesiredBootInterface(f *fixture, h *testHost, mac string, version configversion.ConfigVersion, verifiedAt *time.Time) {
	f.t.Helper()
	if verifiedAt == nil {
		f.exec("INSERT INTO machine_boot_interfaces (machine_id, desired_mac_address, desired_version) VALUES ($1, $2::macaddr, $3)",
			h.host.String(), mac, version.String())
		return
	}
	f.exec("INSERT INTO machine_boot_interfaces (machine_id, desired_mac_address, desired_version, verified_version, observed_at) VALUES ($1, $2::macaddr, $3, $3, $4)",
		h.host.String(), mac, version.String(), *verifiedAt)
}

// An idle Ready host with healthy DPUs and Core's default configuration
// stays Ready: every pass ends in do_nothing (the outcome of
// observe_verified_boot_interface for a host without a verified target),
// writes no state, no history and no health report.
func TestReadyIdleStaysReady(t *testing.T) {
	for _, nDpus := range []int{0, 2} {
		f := newFixture(t)
		h := readyHost(f, nDpus)
		_, before := h.state()
		history := len(h.historyStates())
		for i := 0; i < 3; i++ {
			f.run(h)
			h.wantState(readyState)
			h.wantOutcome(statecontroller.OutcomeDoNothing)
			if _, after := h.state(); after != before {
				t.Fatalf("dpus=%d pass %d: state version changed: %s -> %s", nDpus, i, before, after)
			}
		}
		if got := len(h.historyStates()); got != history {
			t.Fatalf("dpus=%d: history rows %d -> %d", nDpus, history, got)
		}
		if merges := h.snapshot().HostSnapshot.HealthReports.Merges; len(merges) != 0 {
			t.Fatalf("dpus=%d: host merge health reports = %v", nDpus, merges)
		}
		if o := h.outcome(); o.SourceRef == nil || !strings.Contains(o.SourceRef.File, "state_ready_boot_observation.go") {
			t.Fatalf("dpus=%d: outcome source = %+v, want the boot interface observation", nDpus, o.SourceRef)
		}
	}
}

// handle_scout_heartbeat_timeout: the alert appears only once the last scout
// contact is older than scout_reporting_timeout, is not rewritten while it
// exists, and is removed when scout reports again.
func TestReadyScoutHeartbeatTimeout(t *testing.T) {
	f := newFixture(t)
	// DefaultSiteConfig leaves [host_health] at Go's zero value; Core's
	// default suppresses external alerting for this alert.
	f.site.HostHealth = machinemodel.DefaultHostHealthConfig()
	timeout := f.site.MachineStateController.ScoutReportingTimeout
	h := readyHost(f, 0)

	// No scout contact recorded: nothing to time out.
	f.run(h)
	if _, ok := readyMerge(h, "scout"); ok {
		t.Fatal("scout alert without a recorded scout contact")
	}

	// Contact inside the timeout.
	readySetHostColumn(f, h, "last_scout_contact_time = $2", time.Now().Add(-timeout+time.Minute))
	f.run(h)
	if _, ok := readyMerge(h, "scout"); ok {
		t.Fatal("scout alert before the timeout")
	}
	h.wantOutcome(statecontroller.OutcomeDoNothing)

	// Contact older than the timeout: the alert is written and the pass ends.
	readySetHostColumn(f, h, "last_scout_contact_time = $2", time.Now().Add(-timeout-time.Minute))
	f.run(h)
	report, ok := readyMerge(h, "scout")
	if !ok || len(report.Alerts) != 1 {
		t.Fatalf("scout report after the timeout = %+v, %v", report, ok)
	}
	alert := report.Alerts[0]
	if alert.ID != "HeartbeatTimeout" || alert.Message != "Last scout heartbeat over PT300S ago" || alert.Target == nil || *alert.Target != "scout" {
		t.Fatalf("alert = %+v", alert)
	}
	// HostHealthConfig default: no PreventAllocations, SuppressExternalAlerting.
	if got := strings.Join(alert.Classifications, ","); got != "PreventHostStateChanges,SuppressExternalAlerting" {
		t.Fatalf("classifications = %s", got)
	}
	h.wantState(readyState)
	h.wantOutcome(statecontroller.OutcomeDoNothing)
	if o := h.outcome(); !strings.Contains(o.SourceRef.File, "state_ready.go") {
		t.Fatalf("outcome source = %+v, want the scout heartbeat branch", o.SourceRef)
	}

	// The alert exists and scout is still silent: the report is left alone
	// and the pass continues to the end of Ready.
	observedAt := report.ObservedAt
	f.run(h)
	again, ok := readyMerge(h, "scout")
	if !ok || again.ObservedAt == nil || !again.ObservedAt.Equal(*observedAt) {
		t.Fatalf("scout report rewritten: %+v", again)
	}
	if o := h.outcome(); !strings.Contains(o.SourceRef.File, "state_ready_boot_observation.go") {
		t.Fatalf("outcome source = %+v, want the pass to reach the end of Ready", o.SourceRef)
	}

	// Scout reports again (the setter the scout RPC uses): the alert is
	// removed.
	if err := machinedb.UpdateScoutContactTime(bg, f.pool, h.host.MachineID); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	if _, ok := readyMerge(h, "scout"); ok {
		t.Fatal("scout alert not cleared after scout reported")
	}
	h.wantState(readyState)
	h.wantOutcome(statecontroller.OutcomeDoNothing)
}

// A transition out of Ready clears the scout timeout alert in the
// transition's transaction (handler.rs wrapper, exercised from Ready).
func TestReadyTransitionClearsScoutAlert(t *testing.T) {
	f := newFixture(t)
	h := readyHost(f, 0)
	readySetHostColumn(f, h, "last_scout_contact_time = $2", time.Now().Add(-time.Hour))
	f.run(h)
	if _, ok := readyMerge(h, "scout"); !ok {
		t.Fatal("no scout alert")
	}
	readySetHostColumn(f, h, "lockdown_ikm_credential_rotation_requested = TRUE")
	f.run(h)
	h.wantState(machinemodel.ManagedHostStateRotatingNicLockdown{})
	if _, ok := readyMerge(h, "scout"); ok {
		t.Fatal("scout alert survived the transition out of Ready")
	}
}

// readyWantError asserts the last pass ended in an error containing want.
// Core records no source location for an error outcome.
func readyWantError(t *testing.T, h *testHost, want string) {
	t.Helper()
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError || !strings.Contains(o.Err, want) {
		t.Fatalf("outcome = %s (%q), want an error containing %q", o.Outcome, o.Err, want)
	}
}

type readyCase struct {
	name string
	dpus int
	// site changes the site configuration before the controller is built.
	site func(*SiteConfig)
	// dpf gives the services a DPF SDK.
	dpf   bool
	setup func(f *fixture, h *testHost)
	// want is the state the host moves to; nil means it stays Ready.
	want func(h *testHost) machinemodel.ManagedHostState
	// wantErr is a substring of the error the pass ends with.
	wantErr string
	// wantSource is a substring of the outcome's source file for a host
	// that stays Ready without an error.
	wantSource string
	check      func(t *testing.T, f *fixture, h *testHost)
}

func readyRunCases(t *testing.T, cases []readyCase) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			// No aggregate caching between cases that share the database.
			f.site.Ready.RotationGateTTL = 0
			if c.site != nil {
				c.site(&f.site)
			}
			if c.dpf {
				// The real DpfSdkOps over a fake Kubernetes API server
				// (state_dpf_test.go); the site setting stays the case's.
				enabled := f.site.DpfEnabled
				newDpfEnv(f, false)
				f.site.DpfEnabled = enabled
			}
			h := readyHost(f, c.dpus)
			if c.setup != nil {
				c.setup(f, h)
			}
			_, before := h.state()
			history := len(h.historyStates())
			f.run(h)
			_, after := h.state()
			switch {
			case c.wantErr != "":
				h.wantState(readyState)
				readyWantError(t, h, c.wantErr)
				if after != before {
					t.Fatalf("state version changed on an error: %s -> %s", before, after)
				}
			case c.want != nil:
				want := c.want(h)
				h.wantState(want)
				h.wantOutcome(statecontroller.OutcomeTransition)
				h.wantLastHistory(want)
				if after.VersionNr() != before.VersionNr()+1 {
					t.Fatalf("state version %s -> %s, want one increment", before, after)
				}
				if got := len(h.historyStates()); got != history+1 {
					t.Fatalf("history rows %d -> %d, want one more", history, got)
				}
			default:
				h.wantState(readyState)
				h.wantOutcome(statecontroller.OutcomeDoNothing)
				if after != before {
					t.Fatalf("state version changed: %s -> %s", before, after)
				}
				source := c.wantSource
				if source == "" {
					source = "state_ready_boot_observation.go"
				}
				if o := h.outcome(); !strings.Contains(o.SourceRef.File, source) {
					t.Fatalf("outcome source = %+v, want %s", o.SourceRef, source)
				}
			}
			if c.check != nil {
				c.check(t, f, h)
			}
		})
	}
}

// readyWantLastMatchAttempt checks that update_sku_status_last_match_attempt
// recorded an attempt later than `after`.
func readyWantLastMatchAttempt(t *testing.T, f *fixture, h *testHost, after time.Time) {
	t.Helper()
	got := scalar[*time.Time](f, "SELECT (hw_sku_status->>'last_match_attempt')::timestamptz FROM machines WHERE id = $1", h.host.String())
	if got == nil || !got.After(after) || time.Since(*got) > time.Minute {
		t.Fatalf("last_match_attempt = %v, want an attempt recorded now", got)
	}
}

func readyMaintenanceRequest() machinemodel.MachineMaintenanceRequest {
	return machinemodel.MachineMaintenanceRequest{
		RequestedAt: time.Now().UTC().Truncate(time.Microsecond),
		Initiator:   "tester",
		Operation:   machinemodel.MachineMaintenanceOperationReboot{},
	}
}

func readyRequestMaintenance(f *fixture, h *testHost) machinemodel.MachineMaintenanceRequest {
	request := readyMaintenanceRequest()
	readySetHostColumn(f, h, "machine_maintenance_requested = $2::jsonb", readyJSON(f.t, request))
	return request
}

func readyRequestHostReprovision(f *fixture, h *testHost, initiator string) {
	readySetHostColumn(f, h, "host_reprovisioning_requested = $2::jsonb", readyJSON(f.t, machinemodel.HostReprovisionRequest{
		RequestedAt: time.Now().UTC().Truncate(time.Microsecond),
		Initiator:   initiator,
	}))
}

func readyRequestValidation(f *fixture, h *testHost) *machinedb.MachineValidationRun {
	f.t.Helper()
	run, err := machinedb.MachineValidationCreateNewRun(bg, f.pool, h.host.MachineID, machinedb.MachineValidationOnDemand, machinedb.MachineValidationFilter{})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := machinedb.SetMachineValidationRequest(bg, f.pool, h.host.MachineID, true); err != nil {
		f.t.Fatal(err)
	}
	return run
}

func readySetDell(f *fixture, h *testHost) {
	f.exec(`UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info,dmi_data}', $2::jsonb) WHERE machine_id = $1`,
		h.host.String(), `{"board_name":"b","board_version":"1","bios_version":"1","bios_date":"1","product_serial":"s","board_serial":"s","chassis_serial":"s","product_name":"PowerEdge R750","sys_vendor":"Dell Inc."}`)
}

var readyUefiUnlock = machinemodel.UefiSetupInfo{UefiSetupState: machinemodel.UefiSetupStateUnlockHost{}}

// Each check of the Ready arm whose trigger holds moves the host to Core's
// destination state (state JSON, history row, version) and performs the
// branch's own writes.
func TestReadyTriggers(t *testing.T) {
	var maintenance machinemodel.MachineMaintenanceRequest
	var run *machinedb.MachineValidationRun
	bootMAC := "02:00:00:00:00:01"
	bootVersion := configversion.Initial()
	parsedBootMAC, err := nettype.ParseMAC(bootMAC)
	if err != nil {
		t.Fatal(err)
	}
	readyRunCases(t, []readyCase{
		{
			name:  "maintenance requested",
			setup: func(f *fixture, h *testHost) { maintenance = readyRequestMaintenance(f, h) },
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.MaintenanceForRequest(maintenance)
			},
		},
		{
			name: "decommission requested",
			setup: func(f *fixture, h *testHost) {
				if err := machinedb.SetDecommissionRequested(bg, f.pool, h.host.MachineID); err != nil {
					f.t.Fatal(err)
				}
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateDecommissioning{DecommissioningState: machinemodel.DecommissioningStateSuppressingSiteExplorer{}}
			},
			check: func(t *testing.T, f *fixture, h *testHost) {
				if scalar[bool](f, "SELECT decommission_requested FROM machines WHERE id = $1", h.host.String()) {
					t.Fatal("decommission_requested not cleared with the transition")
				}
			},
		},
		{
			name: "pending desired boot interface",
			setup: func(f *fixture, h *testHost) {
				readySetDesiredBootInterface(f, h, bootMAC, bootVersion, nil)
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateBootConfiguring{
					DesiredVersion:       bootVersion,
					DesiredBootInterface: machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: machinemodel.MAC(parsedBootMAC)},
					BootConfigState:      machinemodel.ReadyBootConfigStatePrepare{},
				}
			},
		},
		{
			name:  "rack-level host reprovision",
			setup: func(f *fixture, h *testHost) { readyRequestHostReprovision(f, h, "rack-firmware-upgrade") },
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateHostReprovision{
					RetryCount:       1,
					ReprovisionState: machinemodel.HostReprovisionStateWaitingForRackFirmwareUpgrade{},
				}
			},
			check: func(t *testing.T, f *fixture, h *testHost) {
				// The rack path does not write the host firmware update report.
				if _, ok := readyMerge(h, machinemodel.HostFwUpdateHealthReportSource); ok {
					t.Fatal("host-fw-update report written on the rack path")
				}
			},
		},
		{
			name:  "on-demand machine validation",
			setup: func(f *fixture, h *testHost) { run = readyRequestValidation(f, h) },
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateValidation{ValidationState: machinemodel.ValidationStateMachineValidation{
					MachineValidation: machinemodel.MachineValidatingStateRebootHost{ValidationID: run.ID},
				}}
			},
		},
		{
			name: "dell without bios password",
			setup: func(f *fixture, h *testHost) {
				readySetDell(f, h)
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateUefiSetup{UefiSetupInfo: readyUefiUnlock}}
			},
		},
		{
			name: "bmc rotation forced on the host",
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "bmc_credential_rotation_requested = TRUE")
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingBmc{RetryCount: 0}
			},
		},
		{
			name: "bmc rotation forced on a dpu",
			dpus: 2,
			setup: func(f *fixture, h *testHost) {
				f.exec("UPDATE machines SET bmc_credential_rotation_requested = TRUE WHERE id = $1", h.dpus[1].String())
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingBmc{RetryCount: 0}
			},
		},
		{
			name: "host uefi rotation forced",
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "uefi_credential_rotation_requested = TRUE")
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingHostUefi{UefiSetupInfo: readyUefiUnlock}
			},
		},
		{
			name: "dpu uefi rotation forced",
			dpus: 2,
			setup: func(f *fixture, h *testHost) {
				// The first force-requested DPU in snapshot order is selected.
				for _, dpu := range h.dpus {
					f.exec("UPDATE machines SET uefi_credential_rotation_requested = TRUE WHERE id = $1", dpu.String())
				}
			},
			want: func(h *testHost) machinemodel.ManagedHostState {
				first, err := h.snapshot().DpuSnapshots[0].ID.AsDpu()
				if err != nil {
					t.Fatal(err)
				}
				return machinemodel.ManagedHostStateRotatingDpuUefi{DpuMachineID: first}
			},
		},
		{
			name: "nic lockdown rotation forced",
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "lockdown_ikm_credential_rotation_requested = TRUE")
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingNicLockdown{}
			},
		},
	})
}

// A trigger that does not hold, or a request the branch retains, leaves the
// host in Ready.
func TestReadyStays(t *testing.T) {
	readyRunCases(t, []readyCase{
		{
			name: "dell with bios password set",
			setup: func(f *fixture, h *testHost) {
				readySetDell(f, h)
				if err := machinedb.UpdateBiosPasswordSetTime(bg, f.pool, h.host.MachineID); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			// handle_machine_validation_requested: without a current run id
			// the request is retained and the pass ends in the branch.
			name: "validation requested without a run",
			setup: func(f *fixture, h *testHost) {
				if err := machinedb.SetMachineValidationRequest(bg, f.pool, h.host.MachineID, true); err != nil {
					f.t.Fatal(err)
				}
			},
			wantSource: "state_ready.go",
			check: func(t *testing.T, f *fixture, h *testHost) {
				if !scalar[bool](f, "SELECT on_demand_machine_validation_request FROM machines WHERE id = $1", h.host.String()) {
					t.Fatal("validation request not retained")
				}
			},
		},
		{
			name: "validation requested with a finished run",
			setup: func(f *fixture, h *testHost) {
				run := readyRequestValidation(f, h)
				f.exec("UPDATE machine_validation SET end_time = now(), state = 'Success' WHERE id = $1::uuid", run.ID.String())
			},
			wantSource: "state_ready.go",
		},
		{
			name: "validation request cleared",
			setup: func(f *fixture, h *testHost) {
				readyRequestValidation(f, h)
				if err := machinedb.SetMachineValidationRequest(bg, f.pool, h.host.MachineID, false); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			// should_enter_bmc_rotation: a DPF-ingested host on a site
			// without DPF never enters, even when forced.
			name: "bmc rotation forced on a dpf host without site dpf",
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, `dpf = '{"enabled": true, "used_for_ingestion": true}'::jsonb, bmc_credential_rotation_requested = TRUE`)
			},
		},
		{
			// handle_pending_dpu_actions: no SDK, nothing to do.
			name: "dpu service sync outstanding without a dpf sdk",
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, `dpf = '{"enabled": true, "used_for_ingestion": true}'::jsonb`)
				f.exec("INSERT INTO machine_pending_actions (machine_id, kind) VALUES ($1, 'dpu_service_sync')", h.host.String())
			},
		},
		{
			name: "dpf sdk without an outstanding dpu service sync",
			dpf:  true,
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, `dpf = '{"enabled": true, "used_for_ingestion": true}'::jsonb`)
				f.exec("INSERT INTO machine_pending_actions (machine_id, kind, completed_at) VALUES ($1, 'dpu_service_sync', now())", h.host.String())
			},
		},
		{
			name: "dpu service sync disabled at the site",
			dpf:  true,
			site: func(s *SiteConfig) { s.Ready.DpuServiceSyncEnabled = false },
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, `dpf = '{"enabled": true, "used_for_ingestion": true}'::jsonb`)
				f.exec("INSERT INTO machine_pending_actions (machine_id, kind) VALUES ($1, 'dpu_service_sync')", h.host.String())
			},
		},
		{
			// BOM validation is off by default: a verification request is
			// not looked at.
			name: "sku verification requested with bom validation disabled",
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku = 'sku-x', hw_sku_status = $2::jsonb",
					`{"verify_request_time":"`+time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)+`","last_match_attempt":null,"last_generate_attempt":null}`)
			},
		},
	})
}

// A branch that is not ported stops the host with an error, and only when
// its trigger holds.
func TestReadyNotPorted(t *testing.T) {
	dpfHost := `dpf = '{"enabled": true, "used_for_ingestion": true}'::jsonb`
	readyRunCases(t, []readyCase{
		{
			name:    "host reprovision requested",
			setup:   func(f *fixture, h *testHost) { readyRequestHostReprovision(f, h, "tester") },
			wantErr: "not ported to nico-go: Ready: host reprovision requested",
			check: func(t *testing.T, f *fixture, h *testHost) {
				if _, ok := readyMerge(h, machinemodel.HostFwUpdateHealthReportSource); ok {
					t.Fatal("host-fw-update report written")
				}
			},
		},
		{
			name:    "attestation enabled",
			site:    func(s *SiteConfig) { s.AttestationEnabled = true },
			wantErr: "not ported to nico-go: Ready: measurement state check",
		},
		{
			name: "dpf dpu reprovision",
			dpus: 1,
			site: func(s *SiteConfig) { s.DpfEnabled = true },
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, dpfHost)
				if err := machinedb.TriggerDpuReprovisioningRequest(bg, f.pool, h.dpus[0], "tester", true); err != nil {
					f.t.Fatal(err)
				}
			},
			wantErr: "not ported to nico-go: Ready: DPU reprovision of a DPF-ingested host through DPF",
			check: func(t *testing.T, f *fixture, h *testHost) {
				if r := h.machine(h.dpus[0].MachineID).Row.ReprovisioningRequested; r == nil || r.StartedAt != nil {
					t.Fatalf("reprovision request = %+v, want it pending and not started", r)
				}
			},
		},
		{
			name: "forced bmc rotation of a dpf host with a dpf sdk",
			dpf:  true,
			site: func(s *SiteConfig) { s.DpfEnabled = true },
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, dpfHost+", bmc_credential_rotation_requested = TRUE")
			},
			wantErr: "not ported to nico-go: Ready: BMC rotation of a DPF-ingested host whose DPF operator supports per-DPU BMC credentials (dpf_bmc_rotation::start)",
		},
	})
}

// The checks run in Core's order: with two triggers set, the earlier one
// decides.
func TestReadyPrecedence(t *testing.T) {
	var maintenance machinemodel.MachineMaintenanceRequest
	var run *machinedb.MachineValidationRun
	decommission := func(f *fixture, h *testHost) {
		if err := machinedb.SetDecommissionRequested(bg, f.pool, h.host.MachineID); err != nil {
			f.t.Fatal(err)
		}
	}
	force := func(column string) func(f *fixture, h *testHost) {
		return func(f *fixture, h *testHost) { readySetHostColumn(f, h, column+" = TRUE") }
	}
	both := func(a, b func(f *fixture, h *testHost)) func(f *fixture, h *testHost) {
		return func(f *fixture, h *testHost) { a(f, h); b(f, h) }
	}
	decommissioning := func(*testHost) machinemodel.ManagedHostState {
		return machinemodel.ManagedHostStateDecommissioning{DecommissioningState: machinemodel.DecommissioningStateSuppressingSiteExplorer{}}
	}
	readyRunCases(t, []readyCase{
		{
			name: "maintenance before decommission",
			setup: both(decommission, func(f *fixture, h *testHost) {
				maintenance = readyRequestMaintenance(f, h)
			}),
			want: func(*testHost) machinemodel.ManagedHostState { return machinemodel.MaintenanceForRequest(maintenance) },
			check: func(t *testing.T, f *fixture, h *testHost) {
				if !scalar[bool](f, "SELECT decommission_requested FROM machines WHERE id = $1", h.host.String()) {
					t.Fatal("decommission request cleared by the maintenance transition")
				}
			},
		},
		{
			name: "decommission before pending boot interface",
			setup: both(decommission, func(f *fixture, h *testHost) {
				readySetDesiredBootInterface(f, h, "02:00:00:00:00:02", configversion.Initial(), nil)
			}),
			want: decommissioning,
		},
		{
			name: "pending boot interface before host reprovision",
			setup: both(func(f *fixture, h *testHost) { readyRequestHostReprovision(f, h, "tester") }, func(f *fixture, h *testHost) {
				readySetDesiredBootInterface(f, h, "02:00:00:00:00:03", configversion.Initial(), nil)
			}),
			want: func(h *testHost) machinemodel.ManagedHostState {
				desired := h.snapshot().HostSnapshot.DesiredBootInterface
				return machinemodel.ManagedHostStateBootConfiguring{
					DesiredVersion: desired.Version, DesiredBootInterface: desired.Value,
					BootConfigState: machinemodel.ReadyBootConfigStatePrepare{},
				}
			},
		},
		{
			name: "host reprovision before machine validation",
			setup: both(func(f *fixture, h *testHost) { readyRequestHostReprovision(f, h, "rack-1") }, func(f *fixture, h *testHost) {
				readyRequestValidation(f, h)
			}),
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateHostReprovision{RetryCount: 1, ReprovisionState: machinemodel.HostReprovisionStateWaitingForRackFirmwareUpgrade{}}
			},
		},
		{
			name: "machine validation before dpu reprovision",
			dpus: 1,
			setup: func(f *fixture, h *testHost) {
				run = readyRequestValidation(f, h)
				if err := machinedb.TriggerDpuReprovisioningRequest(bg, f.pool, h.dpus[0], "tester", true); err != nil {
					f.t.Fatal(err)
				}
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateValidation{ValidationState: machinemodel.ValidationStateMachineValidation{
					MachineValidation: machinemodel.MachineValidatingStateRebootHost{ValidationID: run.ID},
				}}
			},
		},
		{
			name:  "bios password setup before forced bmc rotation",
			setup: both(readySetDell, force("bmc_credential_rotation_requested")),
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateUefiSetup{UefiSetupInfo: readyUefiUnlock}}
			},
		},
		{
			name:  "bmc rotation before host uefi rotation",
			setup: both(force("bmc_credential_rotation_requested"), force("uefi_credential_rotation_requested")),
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingBmc{}
			},
		},
		{
			name: "host uefi rotation before dpu uefi rotation",
			dpus: 1,
			setup: both(force("uefi_credential_rotation_requested"), func(f *fixture, h *testHost) {
				f.exec("UPDATE machines SET uefi_credential_rotation_requested = TRUE WHERE id = $1", h.dpus[0].String())
			}),
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingHostUefi{UefiSetupInfo: readyUefiUnlock}
			},
		},
		{
			name: "dpu uefi rotation before nic lockdown rotation",
			dpus: 1,
			setup: both(force("lockdown_ikm_credential_rotation_requested"), func(f *fixture, h *testHost) {
				f.exec("UPDATE machines SET uefi_credential_rotation_requested = TRUE WHERE id = $1", h.dpus[0].String())
			}),
			want: func(h *testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingDpuUefi{DpuMachineID: h.dpus[0]}
			},
		},
	})
}

// An instance on a Ready host moves it to PreAssignedMeasuring; a pending
// decommission request is deferred and stays pending.
func TestReadyInstance(t *testing.T) {
	readyRunCases(t, []readyCase{{
		name: "instance with decommission requested",
		setup: func(f *fixture, h *testHost) {
			f.exec("INSERT INTO instances (machine_id) VALUES ($1)", h.host.String())
			if err := machinedb.SetDecommissionRequested(bg, f.pool, h.host.MachineID); err != nil {
				f.t.Fatal(err)
			}
			readySetDesiredBootInterface(f, h, "02:00:00:00:00:04", configversion.Initial(), nil)
		},
		want: func(*testHost) machinemodel.ManagedHostState {
			return machinemodel.ManagedHostStatePreAssignedMeasuring{SpdmMeasuringState: machinemodel.SpdmMeasuringStateTriggerMeasurements{}}
		},
		check: func(t *testing.T, f *fixture, h *testHost) {
			if !scalar[bool](f, "SELECT decommission_requested FROM machines WHERE id = $1", h.host.String()) {
				t.Fatal("decommission request cleared while an instance exists")
			}
		},
	}})
}

// handle_bom_validation_requested for a Ready host.
func TestReadyBomValidation(t *testing.T) {
	enabled := func(s *SiteConfig) { s.Ready.BomValidation.Enabled = true }
	status := func(verify, match *time.Time) string {
		return readyJSONStatus(verify, match)
	}
	recent := time.Now().Add(-time.Minute)
	old := time.Now().Add(-6 * time.Minute)
	later := time.Now().Add(time.Minute)
	bom := func(state machinemodel.BomValidating) func(*testHost) machinemodel.ManagedHostState {
		return func(*testHost) machinemodel.ManagedHostState {
			return machinemodel.ManagedHostStateBomValidating{BomValidatingState: state}
		}
	}
	readyRunCases(t, []readyCase{
		{
			// match_sku_for_machine: no stored SKU matches the generated one,
			// so the attempt is recorded and the host waits for an assignment.
			name: "no sku, never matched",
			site: enabled,
			want: bom(machinemodel.BomValidatingWaitingForSkuAssignment{}),
			check: func(t *testing.T, f *fixture, h *testHost) {
				readyWantLastMatchAttempt(t, f, h, time.Time{})
			},
		},
		{
			name: "no sku, match attempt older than the interval",
			site: enabled,
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku_status = $2::jsonb", status(nil, &old))
			},
			want: bom(machinemodel.BomValidatingWaitingForSkuAssignment{}),
			check: func(t *testing.T, f *fixture, h *testHost) {
				readyWantLastMatchAttempt(t, f, h, old)
			},
		},
		{
			// ignore_unassigned_machines: the attempt is still made and
			// recorded, and the host stays Ready.
			name: "no sku, never matched, unassigned machines ignored",
			site: func(s *SiteConfig) { enabled(s); s.Ready.BomValidation.IgnoreUnassignedMachines = true },
			check: func(t *testing.T, f *fixture, h *testHost) {
				readyWantLastMatchAttempt(t, f, h, time.Time{})
			},
		},
		{
			name: "no sku, recent match attempt",
			site: enabled,
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku_status = $2::jsonb", status(nil, &recent))
			},
			want: bom(machinemodel.BomValidatingWaitingForSkuAssignment{}),
		},
		{
			name: "no sku, recent match attempt, unassigned machines ignored",
			site: func(s *SiteConfig) { enabled(s); s.Ready.BomValidation.IgnoreUnassignedMachines = true },
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku_status = $2::jsonb", status(nil, &recent))
			},
		},
		{
			name: "sku verification requested",
			site: enabled,
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku = 'ready-sku-missing', hw_sku_status = $2::jsonb", status(&later, nil))
				f.exec("UPDATE machine_topologies SET topology_update_needed = FALSE WHERE machine_id = $1", h.host.String())
			},
			want: bom(machinemodel.BomValidatingUpdatingInventory{}),
			check: func(t *testing.T, f *fixture, h *testHost) {
				if !scalar[bool](f, "SELECT topology_update_needed FROM machine_topologies WHERE machine_id = $1", h.host.String()) {
					t.Fatal("topology_update_needed not set")
				}
			},
		},
		{
			name: "sku verification requested before the state was entered",
			site: enabled,
			setup: func(f *fixture, h *testHost) {
				f.exec("INSERT INTO machine_skus (id, description, components) VALUES ($1, 'd', '{}'::jsonb) ON CONFLICT DO NOTHING", "ready-sku-present")
				readySetHostColumn(f, h, "hw_sku = 'ready-sku-present', hw_sku_status = $2::jsonb", status(&old, nil))
			},
		},
		{
			name: "assigned sku missing",
			site: enabled,
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku = 'ready-sku-missing'")
			},
			want: bom(machinemodel.BomValidatingSkuMissing{}),
			check: func(t *testing.T, f *fixture, h *testHost) {
				report, ok := readyMerge(h, machinemodel.HealthReportSkuValidationSource)
				if !ok || len(report.Alerts) != 1 {
					t.Fatalf("sku-validation report = %+v, %v", report, ok)
				}
				alert := report.Alerts[0]
				if alert.ID != "SkuValidation" || alert.Message != "The assigned sku ready-sku-missing does not exist" ||
					strings.Join(alert.Classifications, ",") != "PreventAllocations" {
					t.Fatalf("alert = %+v", alert)
				}
			},
		},
		{
			name: "assigned sku missing, allocation allowed on validation failure",
			site: func(s *SiteConfig) { enabled(s); s.Ready.BomValidation.AllowAllocationOnValidationFailure = true },
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, "hw_sku = 'ready-sku-missing'")
			},
			check: func(t *testing.T, f *fixture, h *testHost) {
				if _, ok := readyMerge(h, machinemodel.HealthReportSkuValidationSource); ok {
					t.Fatal("sku-validation report written")
				}
			},
		},
		{
			// Last, because the stored SKU would match the other cases' hosts.
			// Case 1.1: a stored SKU matches the host's hardware: the host
			// goes to UpdatingInventory with a topology update requested,
			// and no failed attempt is recorded.
			name: "no sku, a stored sku matches",
			site: func(s *SiteConfig) { enabled(s); s.Ready.BomValidation.IgnoreUnassignedMachines = true },
			setup: func(f *fixture, h *testHost) {
				sku, err := machinedb.SkuGenerateFromMachine(bg, f.pool, h.host.MachineID)
				if err != nil {
					f.t.Fatalf("generate sku: %v", err)
				}
				sku.ID = "ready-sku-match-" + h.host.MachineID.String()
				// sku::create takes a savepoint: it needs a transaction.
				tx, err := f.pool.BeginTx(bg, nil)
				if err != nil {
					f.t.Fatal(err)
				}
				if err := machinedb.SkuCreate(bg, tx, sku); err != nil {
					f.t.Fatalf("create sku: %v", err)
				}
				if err := tx.Commit(); err != nil {
					f.t.Fatal(err)
				}
			},
			want: bom(machinemodel.BomValidatingUpdatingInventory{}),
			check: func(t *testing.T, f *fixture, h *testHost) {
				status := scalar[*string](f, "SELECT hw_sku_status->>'last_match_attempt' FROM machines WHERE id = $1", h.host.String())
				if status != nil {
					t.Fatalf("last_match_attempt = %s, want none recorded", *status)
				}
				needed := scalar[bool](f, "SELECT topology_update_needed FROM machine_topologies WHERE machine_id = $1", h.host.String())
				if !needed {
					t.Fatal("topology_update_needed = false, want true")
				}
			},
		},
	})
}

func readyJSONStatus(verify, match *time.Time) string {
	field := func(t *time.Time) string {
		if t == nil {
			return "null"
		}
		return `"` + t.UTC().Format(time.RFC3339Nano) + `"`
	}
	return `{"verify_request_time":` + field(verify) + `,"last_match_attempt":` + field(match) + `,"last_generate_attempt":null}`
}

// The passive credential rotation guards: with the site flag on, a host
// enters rotation only when a device of the family lags the staged
// site-wide target and is not quarantined.
func TestReadyRotationGates(t *testing.T) {
	pool, _ := testDatabase(t)
	// Stage a target for every family. Devices of other tests have no
	// rotation rows, so only the hosts below are affected.
	if _, err := pool.ExecContext(bg, "UPDATE sitewide_credential_rotation SET target_version = 2"); err != nil {
		t.Fatal(err)
	}
	device := func(f *fixture, mac, family string, current any, quarantinedUntil any) {
		f.exec("INSERT INTO device_credential_rotation (device_mac, credential_type, current_version, rotate_quarantined_until) VALUES ($1::macaddr, $2::credential_rotation_type, $3, $4)",
			mac, family, current, quarantinedUntil)
	}
	bmcOn := func(s *SiteConfig) { s.Ready.BmcRotationEnabled = true }
	uefiOn := func(s *SiteConfig) { s.Ready.UefiRotationEnabled = true }
	nicOn := func(s *SiteConfig) { s.Ready.NicLockdownIkmRotationEnabled = true }
	biosSet := func(f *fixture, h *testHost) {
		if err := machinedb.UpdateBiosPasswordSetTime(bg, f.pool, h.host.MachineID); err != nil {
			f.t.Fatal(err)
		}
	}
	svpc := func(f *fixture, h *testHost, kind string) string {
		mac := randomMAC()
		f.exec("INSERT INTO dpa_interfaces (machine_id, mac_address, device_type, pci_name, interface_type) VALUES ($1, $2::macaddr, 'BlueField3', '0000:01:00.0', $3::dpa_interface_type)",
			h.host.String(), mac, kind)
		return mac
	}
	rotatingBmc := func(*testHost) machinemodel.ManagedHostState { return machinemodel.ManagedHostStateRotatingBmc{} }
	readyRunCases(t, []readyCase{
		{
			name:  "bmc: host lags",
			site:  bmcOn,
			setup: func(f *fixture, h *testHost) { device(f, h.hostBMC.mac.String(), "bmc", 1, nil) },
			want:  rotatingBmc,
		},
		{
			name:  "bmc: host lags, site flag off",
			setup: func(f *fixture, h *testHost) { device(f, h.hostBMC.mac.String(), "bmc", 1, nil) },
		},
		{
			name:  "bmc: host converged",
			site:  bmcOn,
			setup: func(f *fixture, h *testHost) { device(f, h.hostBMC.mac.String(), "bmc", 2, nil) },
		},
		{
			name: "bmc: host quarantined",
			site: bmcOn,
			setup: func(f *fixture, h *testHost) {
				device(f, h.hostBMC.mac.String(), "bmc", 1, time.Now().Add(time.Hour))
			},
		},
		{
			name: "bmc: no rotation rows",
			site: bmcOn,
			dpus: 1,
		},
		{
			name: "bmc: dpu version not established",
			site: bmcOn,
			dpus: 1,
			setup: func(f *fixture, h *testHost) {
				device(f, h.hostBMC.mac.String(), "bmc", 2, nil)
				device(f, h.dpuBMCs[0].mac.String(), "bmc", nil, nil)
			},
			want: rotatingBmc,
		},
		{
			name: "bmc: dpu service account lags",
			site: bmcOn,
			dpus: 1,
			setup: func(f *fixture, h *testHost) {
				device(f, h.dpuBMCs[0].mac.String(), "dpu_bmc_service", 0, nil)
			},
			want: rotatingBmc,
		},
		{
			name: "bmc: dpf host with a dpf sdk",
			site: func(s *SiteConfig) { bmcOn(s); s.DpfEnabled = true },
			dpf:  true,
			setup: func(f *fixture, h *testHost) {
				readySetHostColumn(f, h, `dpf = '{"enabled": true, "used_for_ingestion": true}'::jsonb`)
			},
			// uses_dpf: the DPF rotation owns this host's BMC credentials,
			// so the passive check does not start a rotation.
		},
		{
			name: "host uefi: host lags",
			site: uefiOn,
			setup: func(f *fixture, h *testHost) {
				biosSet(f, h)
				device(f, h.hostBMC.mac.String(), "host_uefi", 0, nil)
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingHostUefi{UefiSetupInfo: readyUefiUnlock}
			},
		},
		{
			name: "host uefi: host lags but its bios password was never set",
			site: uefiOn,
			setup: func(f *fixture, h *testHost) {
				device(f, h.hostBMC.mac.String(), "host_uefi", 0, nil)
			},
		},
		{
			name: "host uefi: host lags, site flag off",
			setup: func(f *fixture, h *testHost) {
				biosSet(f, h)
				device(f, h.hostBMC.mac.String(), "host_uefi", 0, nil)
			},
		},
		{
			name: "dpu uefi: second dpu lags",
			site: uefiOn,
			dpus: 2,
			setup: func(f *fixture, h *testHost) {
				device(f, h.dpuBMCs[0].mac.String(), "dpu_uefi", 2, nil)
				device(f, h.dpuBMCs[1].mac.String(), "dpu_uefi", 1, nil)
			},
			want: func(h *testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingDpuUefi{DpuMachineID: h.dpus[1]}
			},
		},
		{
			name: "nic lockdown: svpc card lags",
			site: nicOn,
			setup: func(f *fixture, h *testHost) {
				device(f, svpc(f, h, "Svpc"), "lockdown_ikm", 1, nil)
			},
			want: func(*testHost) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingNicLockdown{}
			},
		},
		{
			name: "nic lockdown: only an astra card lags",
			site: nicOn,
			setup: func(f *fixture, h *testHost) {
				device(f, svpc(f, h, "Astra"), "lockdown_ikm", 1, nil)
			},
		},
		{
			name: "nic lockdown: svpc card lags, site flag off",
			setup: func(f *fixture, h *testHost) {
				device(f, svpc(f, h, "Svpc"), "lockdown_ikm", 1, nil)
			},
		},
	})
}

// RotationGate caches the site-wide aggregate for its TTL: a device that
// starts lagging inside the window is not seen until the window ends.
func TestReadyRotationGateCache(t *testing.T) {
	f := newFixture(t)
	mac, err := nettype.ParseMAC(randomMAC())
	if err != nil {
		t.Fatal(err)
	}
	family := machinedb.CredentialRotationType("host_uefi")
	f.exec("UPDATE sitewide_credential_rotation SET target_version = 2 WHERE credential_type = 'host_uefi'")
	f.exec("UPDATE device_credential_rotation SET current_version = 2 WHERE credential_type = 'host_uefi' AND (current_version IS NULL OR current_version < 2)")
	if pending, err := readyRotationPending(bg, f.pool, family, 0); err != nil || pending {
		t.Fatalf("pending before any device lags = %v, %v", pending, err)
	}
	// Cache the "nothing pending" answer, then make a device lag.
	if pending, err := readyRotationPending(bg, f.pool, family, time.Hour); err != nil || pending {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	f.exec("INSERT INTO device_credential_rotation (device_mac, credential_type, current_version) VALUES ($1::macaddr, 'host_uefi', 1)", mac.String())
	if pending, err := readyRotationPending(bg, f.pool, family, time.Hour); err != nil || pending {
		t.Fatalf("pending inside the TTL window = %v, %v; want the cached false", pending, err)
	}
	if pending, err := readyRotationPending(bg, f.pool, family, 0); err != nil || !pending {
		t.Fatalf("pending with the cache disabled = %v, %v; want true", pending, err)
	}
	f.exec("UPDATE device_credential_rotation SET current_version = 2 WHERE device_mac = $1::macaddr", mac.String())
}

// A DPU reprovision request on a host whose DPU BMC cannot be reached: the
// restart fails, the pass ends in an error, nothing is written, and the
// next pass tries again.
func TestReadyDpuReprovisionRestartFailureRetries(t *testing.T) {
	f := newFixture(t)
	h := readyHost(f, 1)
	if err := machinedb.TriggerDpuReprovisioningRequest(bg, f.pool, h.dpus[0], "tester", true); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		f.run(h)
		h.wantState(readyState)
		readyWantError(t, h, "")
		if strings.Contains(h.outcome().Err, "not ported") {
			t.Fatalf("pass %d: outcome = %q, want the Redfish failure", pass, h.outcome().Err)
		}
		if r := h.machine(h.dpus[0].MachineID).Row.ReprovisioningRequested; r == nil || r.StartedAt != nil {
			t.Fatalf("pass %d: reprovision request = %+v, want it pending and not started", pass, r)
		}
		if _, ok := readyMerge(h, machinemodel.HostUpdateHealthReportSource); ok {
			t.Fatalf("pass %d: host-update report written although the restart failed", pass)
		}
	}
}

// A DPU reprovision request on a simulated host: the DPU is restarted over
// Redfish, the request is stamped as started, the topologies are marked for
// update, the host gets the host-update health report, and the host moves
// to DPUReprovision with only the requested DPU under reprovision.
func TestReadyMockDpuReprovision(t *testing.T) {
	f, site := newMockFixture(t)
	mh := site.mockHostWithDpus(t, "PowerEdge R750", 1, 0)
	h := f.newMockHost(site, mh, readyState)
	readyHealthyDpus(f, h)
	dpuBMC := f.bmcClient(h.dpuBMCs[0])
	// Precondition: the DPU is powered on.
	if state, err := dpuBMC.GetPowerState(bg); err != nil {
		t.Fatal(err)
	} else if state != bmcexplorer.PowerStateOn {
		if err := dpuBMC.Power(bg, bmcexplorer.PowerOn); err != nil {
			t.Fatal(err)
		}
	}
	f.exec("UPDATE machine_topologies SET topology_update_needed = FALSE WHERE machine_id = ANY($1)", []string{h.host.String(), h.dpus[0].String()})

	// Without a request the simulated host idles in Ready.
	f.run(h)
	h.wantState(readyState)
	h.wantOutcome(statecontroller.OutcomeDoNothing)

	if err := machinedb.TriggerDpuReprovisioningRequest(bg, f.pool, h.dpus[0], "tester", true); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	f.run(h)
	want := machinemodel.ManagedHostStateDPUReprovision{DpuStates: machinemodel.DpuReprovisionStates{
		States: map[machinemodel.DpuMachineID]machinemodel.ReprovisionState{h.dpus[0]: machinemodel.ReprovisionStateWaitingForNetworkInstall{}},
	}}
	if o := h.outcome(); o.Outcome != statecontroller.OutcomeTransition {
		t.Fatalf("outcome = %+v", o)
	}
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)

	dpu := h.machine(h.dpus[0].MachineID)
	if r := dpu.Row.ReprovisioningRequested; r == nil || r.StartedAt == nil || r.StartedAt.Before(before) {
		t.Fatalf("reprovision request = %+v, want started_at stamped by this pass", r)
	}
	if r := dpu.Row.LastRebootRequested; r == nil || r.Time.Before(before) || r.Mode != machinemodel.MachineLastRebootRequestedModeReboot {
		t.Fatalf("DPU last_reboot_requested = %+v, want a reboot recorded by this pass", r)
	}
	for _, id := range []string{h.host.String(), h.dpus[0].String()} {
		if !scalar[bool](f, "SELECT topology_update_needed FROM machine_topologies WHERE machine_id = $1", id) {
			t.Fatalf("topology_update_needed of %s not set", id)
		}
	}
	report, ok := readyMerge(h, machinemodel.HostUpdateHealthReportSource)
	if !ok || len(report.Alerts) != 1 {
		t.Fatalf("host-update report = %+v, %v", report, ok)
	}
	alert := report.Alerts[0]
	if alert.ID != "HostUpdateInProgress" || alert.Target == nil || *alert.Target != "DpuFirmware" ||
		alert.Message != "AutomaticDpuFirmwareUpdate//" ||
		strings.Join(alert.Classifications, ",") != "PreventAllocations,SuppressExternalAlerting" {
		t.Fatalf("alert = %+v", alert)
	}
}

// With two DPUs and one request, only the requested DPU is put under
// reprovision (ReprovisionStateHelper::next_state_with_all_dpus_updated).
// The DPU BMCs of this host are not reachable, so only the state
// construction is checked.
func TestReadyReprovisionSubstate(t *testing.T) {
	f := newFixture(t)
	h := readyHost(f, 2)
	if err := machinedb.TriggerDpuReprovisioningRequest(bg, f.pool, h.dpus[1], "tester", true); err != nil {
		t.Fatal(err)
	}
	snap := h.snapshot()
	for _, c := range []struct {
		secureBoot, dpfSite, dpfHost bool
		firmware                     string
		want                         machinemodel.ReprovisionState
	}{
		{false, false, false, "BF-24.10-17", machinemodel.ReprovisionStateWaitingForNetworkInstall{}},
		{true, false, false, "BF-24.07-14", machinemodel.ReprovisionStateWaitingForNetworkInstall{}},
		{true, false, false, "BF-24.10-17", machinemodel.ReprovisionStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateInstallingBFB{}}},
		{true, false, false, "24.10", machinemodel.ReprovisionStateInstallDpuOs{Substate: machinemodel.InstallDpuOsStateInstallingBFB{}}},
		{true, false, false, "not-a-version", machinemodel.ReprovisionStateWaitingForNetworkInstall{}},
		// DPF at the site and for the host, but not every DPU is being
		// reprovisioned and the host was not ingested with DPF.
		{false, true, true, "24.10", machinemodel.ReprovisionStateWaitingForNetworkInstall{}},
	} {
		for _, dpu := range snap.DpuSnapshots {
			fw := c.firmware
			dpu.Row.BmcInfo.FirmwareVersion = &fw
		}
		snap.HostSnapshot.Row.Dpf.Enabled = c.dpfHost
		if got := readyNextReprovisionSubstate(c.secureBoot, snap, c.dpfSite); !machinemodel.Equal(got, c.want) {
			t.Errorf("%+v: got %v", c, got)
		}
	}
	// Ingested with DPF: reprovisioning goes through DPF.
	snap.HostSnapshot.Row.Dpf = machinemodel.Dpf{Enabled: true, UsedForIngestion: true}
	if got := readyNextReprovisionSubstate(false, snap, true); !machinemodel.Equal(got, machinemodel.ReprovisionStateDpfStates{Substate: machinemodel.DpfStateReprovisioning{}}) {
		t.Errorf("dpf ingested: got %v", got)
	}
}

// observe_verified_boot_interface on a host whose BMC cannot be reached:
// the observation is due, the BMC failure is swallowed, and observed_at is
// left unchanged so the next pass retries.
func TestReadyBootObservationBmcFailure(t *testing.T) {
	f := newFixture(t)
	interval := f.site.MachineStateController.BootInterfaceObservationInterval
	h := readyHost(f, 1)
	observedAt := time.Now().Add(-interval - time.Minute).UTC().Truncate(time.Microsecond)
	version := configversion.Initial()
	readySetDesiredBootInterface(f, h, "02:00:00:00:00:05", version, &observedAt)
	for pass := 0; pass < 2; pass++ {
		f.run(h)
		h.wantState(readyState)
		h.wantOutcome(statecontroller.OutcomeDoNothing)
		observation := h.snapshot().HostSnapshot.BootInterfaceStatusObservation
		if observation == nil || !observation.ObservedAt.Equal(observedAt) || observation.ConfigVersion != version {
			t.Fatalf("pass %d: observation = %+v, want it unchanged", pass, observation)
		}
	}
}

// The conditional writes of the periodic observation
// (machine_desired_boot_interface::mark_verified and
// try_reopen_after_observed_drift).
func TestReadyBootObservationWrites(t *testing.T) {
	f := newFixture(t)
	h := readyHost(f, 0)
	hostID := h.host

	// No target.
	if reason, err := machinedb.ReadyMarkBootInterfaceVerified(bg, f.pool, hostID, configversion.Initial(), time.Now()); err != nil || reason != machinedb.BootInterfaceObservationTargetUnset {
		t.Fatalf("mark_verified without a target = %q, %v", reason, err)
	}

	observedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	version := configversion.Initial()
	readySetDesiredBootInterface(f, h, "02:00:00:00:00:06", version, &observedAt)
	desired := *h.snapshot().HostSnapshot.DesiredBootInterface

	// A different desired version.
	if reason, err := machinedb.ReadyMarkBootInterfaceVerified(bg, f.pool, hostID, version.Increment(), time.Now()); err != nil || reason != machinedb.BootInterfaceObservationTargetMismatch {
		t.Fatalf("mark_verified of another version = %q, %v", reason, err)
	}
	// The observed version: observed_at moves.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if reason, err := machinedb.ReadyMarkBootInterfaceVerified(bg, f.pool, hostID, version, now); err != nil || reason != machinedb.BootInterfaceObservationApplied {
		t.Fatalf("mark_verified = %q, %v", reason, err)
	}
	if o := h.snapshot().HostSnapshot.BootInterfaceStatusObservation; o == nil || !o.ObservedAt.Equal(now) || o.Assumed {
		t.Fatalf("observation after mark_verified = %+v", o)
	}

	// Drift of another generation is discarded.
	stale := desired
	stale.Version = version.Increment()
	if _, reason, err := machinedb.ReadyTryReopenBootInterfaceAfterObservedDrift(bg, f.pool, hostID, stale); err != nil || reason != machinedb.BootInterfaceObservationTargetMismatch {
		t.Fatalf("reopen of a stale generation = %q, %v", reason, err)
	}
	// Drift of the verified generation opens a pending generation of the
	// same target, which the Ready arm then picks up.
	machineVersion := scalar[string](f, "SELECT version FROM machines WHERE id = $1", hostID.String())
	reopened, reason, err := machinedb.ReadyTryReopenBootInterfaceAfterObservedDrift(bg, f.pool, hostID, desired)
	if err != nil || reason != machinedb.BootInterfaceObservationApplied || reopened == nil {
		t.Fatalf("reopen = %+v, %q, %v", reopened, reason, err)
	}
	if reopened.Version.VersionNr() != version.VersionNr()+1 || reopened.Value != desired.Value {
		t.Fatalf("reopened = %+v, want the next generation of %+v", reopened, desired)
	}
	if after := scalar[string](f, "SELECT version FROM machines WHERE id = $1", hostID.String()); after == machineVersion {
		t.Fatal("machine version not bumped by the reopened generation")
	}
	// Already pending.
	if _, reason, err := machinedb.ReadyTryReopenBootInterfaceAfterObservedDrift(bg, f.pool, hostID, *reopened); err != nil || reason != machinedb.BootInterfaceObservationAlreadyPending {
		t.Fatalf("second reopen = %q, %v", reason, err)
	}
	f.run(h)
	want := machinemodel.ManagedHostStateBootConfiguring{
		DesiredVersion: reopened.Version, DesiredBootInterface: reopened.Value,
		BootConfigState: machinemodel.ReadyBootConfigStatePrepare{},
	}
	h.wantState(want)
	h.wantLastHistory(want)
}

// The periodic observation against a simulated Dell: before the interval
// nothing is read; once it elapses the BMC is inspected and the result is
// recorded, either as a fresh verification or as a reopened (pending)
// generation that the next pass turns into BootConfiguring.
func TestReadyMockBootObservation(t *testing.T) {
	f, site := newMockFixture(t)
	mh := site.mockHostWithDpus(t, "PowerEdge R750", 1, 0)
	h := f.newMockHost(site, mh, readyState)
	readyHealthyDpus(f, h)
	interval := f.site.MachineStateController.BootInterfaceObservationInterval
	// The harness gives the host random interface MACs. The boot target
	// must be a NIC the simulated BMC has, so take the first MAC of the
	// host's exploration report whose boot configuration can be read.
	bmc := f.bmcClient(h.hostBMC)
	var bootMAC machinemodel.MAC
	found := false
	var tried []string
	if report := site.reports[h.hostBMC.ip]; report != nil {
		for _, mac := range report.AllMacAddresses() {
			candidate := readyBootInterfaceTarget(machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: machinemodel.MAC(mac)})
			_, err := bmc.InEffect(bg, &candidate)
			tried = append(tried, fmt.Sprintf("%s: %v", mac, err))
			if err == nil {
				bootMAC, found = machinemodel.MAC(mac), true
				break
			}
		}
	}
	if !found {
		t.Skipf("no NIC of the simulated host has a readable boot configuration (%s); the observation write paths are not exercised against the mock", strings.Join(tried, "; "))
	}
	version := configversion.Initial()

	// Verified one minute short of the interval: no observation.
	recent := time.Now().Add(-interval + time.Minute).UTC().Truncate(time.Microsecond)
	readySetDesiredBootInterface(f, h, nettype.MAC(bootMAC).String(), version, &recent)
	f.run(h)
	h.wantState(readyState)
	h.wantOutcome(statecontroller.OutcomeDoNothing)
	if o := h.snapshot().HostSnapshot.BootInterfaceStatusObservation; o == nil || !o.ObservedAt.Equal(recent) {
		t.Fatalf("observation before the interval = %+v, want it unchanged", o)
	}

	// The interval has passed.
	due := time.Now().Add(-interval - time.Minute).UTC().Truncate(time.Microsecond)
	f.exec("UPDATE machine_boot_interfaces SET observed_at = $2 WHERE machine_id = $1", h.host.String(), due)
	target := readyBootInterfaceTarget(h.snapshot().HostSnapshot.DesiredBootInterface.Value)
	biosSetup, biosErr := bmc.InEffect(bg, &target)
	var orderSetup bool
	var orderErr error
	if biosErr == nil && biosSetup {
		orderSetup, orderErr = bmc.BootOrderInEffect(bg, target)
	}
	t.Logf("simulated host: InEffect = %v, %v; BootOrderInEffect = %v, %v", biosSetup, biosErr, orderSetup, orderErr)

	f.run(h)
	h.wantState(readyState)
	h.wantOutcome(statecontroller.OutcomeDoNothing)
	host := h.snapshot().HostSnapshot
	observation := host.BootInterfaceStatusObservation
	switch {
	case biosErr != nil || orderErr != nil:
		// A Redfish failure leaves the observation as it was.
		if observation == nil || !observation.ObservedAt.Equal(due) {
			t.Fatalf("observation after a Redfish failure = %+v, want it unchanged", observation)
		}
		t.Skipf("the boot configuration of the simulated host could not be inspected (InEffect: %v, BootOrderInEffect: %v); the write paths are not exercised against the mock", biosErr, orderErr)
	case biosSetup && orderSetup:
		if observation == nil || !observation.ObservedAt.After(due) || observation.ConfigVersion != version {
			t.Fatalf("observation after a matching inspection = %+v, want a fresh observed_at", observation)
		}
		if _, pending := host.PendingBootInterfaceConfigVersion(); pending {
			t.Fatal("a matching inspection left the target pending")
		}
	default:
		pendingVersion, pending := host.PendingBootInterfaceConfigVersion()
		if !pending || pendingVersion.VersionNr() != version.VersionNr()+1 {
			t.Fatalf("after observed drift: pending = %v %s, want the next generation", pending, pendingVersion)
		}
		// The next pass enters BootConfiguring for the reopened generation.
		f.run(h)
		want := machinemodel.ManagedHostStateBootConfiguring{
			DesiredVersion: pendingVersion, DesiredBootInterface: host.DesiredBootInterface.Value,
			BootConfigState: machinemodel.ReadyBootConfigStatePrepare{},
		}
		h.wantState(want)
		h.wantLastHistory(want)
	}
}

// BmcInfo::supports_bfb_install with Core's own test matrix
// (bmc_info.rs supports_bfb_install_firmware_matrix) and version_compare
// edge cases.
func TestReadySupportsBfbInstall(t *testing.T) {
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		version *string
		want    bool
	}{
		{str("26.04-8"), true},
		{str("BF4-26.04-8"), true},
		{str("BF-25.10-9"), true},
		{str("BF-24.10-0"), true},
		{str("BF-24.07-14"), false},
		{str("24.10"), true},
		{str("24.9"), false},
		{str("24.10.0"), true},
		{str("24.10a"), false},
		{str("24"), false},
		{str("25"), true},
		{str("garbage"), false},
		{str(""), false},
		{nil, false},
	} {
		if got := (machinemodel.BmcInfo{FirmwareVersion: c.version}).ReadySupportsBfbInstall(); got != c.want {
			v := "<nil>"
			if c.version != nil {
				v = *c.version
			}
			t.Errorf("%q: got %v, want %v", v, got, c.want)
		}
	}
}
