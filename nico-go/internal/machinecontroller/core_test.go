package machinecontroller

import (
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Tests of the shared handler code (handler.go, common.go, io.go,
// controller.go): the wrapper and preamble of attempt_state_transition and
// the top-level dispatch.

func TestChronoFormats(t *testing.T) {
	for d, want := range map[time.Duration]string{
		5 * time.Minute:         "PT300S",
		0:                       "P0D",
		1500 * time.Millisecond: "PT1.5S",
	} {
		if got := chronoDurationString(d); got != want {
			t.Errorf("chronoDurationString(%v) = %q, want %q", d, got, want)
		}
	}
	at := time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)
	if got := chronoDateTimeString(at); got != "2026-12-06 01:02:03 UTC" {
		t.Errorf("chronoDateTimeString = %q", got)
	}
	if got := chronoDateTimeString(at.Add(250 * time.Millisecond)); got != "2026-12-06 01:02:03.250 UTC" {
		t.Errorf("chronoDateTimeString with millis = %q", got)
	}
}

func TestGetRebootCycle(t *testing.T) {
	entered := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	period := 30 * time.Minute
	for _, c := range []struct {
		after time.Duration
		want  int64
	}{{time.Minute, 0}, {29 * time.Minute, 0}, {30 * time.Minute, 1}, {95 * time.Minute, 3}} {
		got, err := getRebootCycle(entered.Add(c.after), entered, period)
		if err != nil || got != c.want {
			t.Errorf("getRebootCycle(+%v) = %d, %v; want %d", c.after, got, err, c.want)
		}
	}
	if _, err := getRebootCycle(entered, entered, period); err == nil {
		t.Error("getRebootCycle with next == entered: no error")
	}
}

func TestDefaultConfigMatchesCore(t *testing.T) {
	c := DefaultConfig()
	for name, got := range map[string]time.Duration{
		"dpu_wait_time":                    c.DpuWaitTime,
		"dpu_up_threshold":                 c.DpuUpThreshold,
		"scout_reporting_timeout":          c.ScoutReportingTimeout,
		"uefi_boot_wait":                   c.UefiBootWait,
		"power_down_wait/2m":               c.PowerDownWait,
		"failure_retry_time/90m":           c.FailureRetryTime,
		"waiting_for_measurements/4h":      c.WaitingForMeasurementsTimeout,
		"polling_bios_setup_stuck/15m":     c.PollingBiosSetupStuckThreshold,
		"boot_interface_observation/10m":   c.BootInterfaceObservationInterval,
		"spdm_attester_selection_timeout/": c.SpdmAttesterSelectionTimeout,
	} {
		want := 5 * time.Minute
		switch {
		case strings.HasSuffix(name, "/2m"):
			want = 2 * time.Minute
		case strings.HasSuffix(name, "/90m"):
			want = 90 * time.Minute
		case strings.HasSuffix(name, "/4h"):
			want = 4 * time.Hour
		case strings.HasSuffix(name, "/15m"):
			want = 15 * time.Minute
		case strings.HasSuffix(name, "/10m"):
			want = 10 * time.Minute
		case strings.HasSuffix(name, "/"):
			want = 30 * time.Second
		}
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if c.MaxBiosConfigRetries != 3 {
		t.Errorf("max_bios_config_retries = %d", c.MaxBiosConfigRetries)
	}
}

// Created is left by the machine creation flow, not the controller: the
// handler waits and does not move the host.
func TestCreatedWaits(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, machinemodel.ManagedHostStateCreated{})
	_, before := h.state()
	f.run(h)
	h.wantState(machinemodel.ManagedHostStateCreated{})
	h.wantOutcome(statecontroller.OutcomeWait)
	if _, after := h.state(); after != before {
		t.Fatalf("state version changed: %s -> %s", before, after)
	}
	// record_health_history: the iteration's pending write stored the
	// aggregate health.
	if n := scalar[int](f, "SELECT count(*) FROM machine_health_history WHERE object_id = $1", h.host.String()); n != 1 {
		t.Fatalf("machine_health_history rows = %d, want 1", n)
	}
}

// A state that is not ported stops the host with an error that names it.
func TestUnportedStateIsAnError(t *testing.T) {
	f := newFixture(t)
	state := machinemodel.ManagedHostStateStartAssignmentCycle{}
	h := f.newFakeHost(1, state)
	f.run(h)
	h.wantState(state)
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError || !strings.Contains(o.Err, "not ported to nico-go") {
		t.Fatalf("outcome = %+v, want a not-ported error", o)
	}
}

// handler.rs:1075: failure details on any machine of the host move a host
// that is not Assigned to Failed, with the machine that failed.
func TestFailureDetailsMoveToFailed(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(2, machinemodel.ManagedHostStateCreated{})
	details := machinemodel.FailureDetails{
		Cause:    machinemodel.FailureCauseDiscovery{Err: "scout said no"},
		FailedAt: time.Now().UTC().Truncate(time.Microsecond),
		Source:   machinemodel.FailureSourceScout{},
	}
	raw, err := machinemodel.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE machines SET failure_details = $1::jsonb WHERE id = $2", string(raw), h.dpus[1].String())
	f.run(h)
	want := machinemodel.ManagedHostStateFailed{Details: details, MachineID: h.dpus[1].MachineID, RetryCount: 0}
	h.wantState(want)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantLastHistory(want)
	// The DPUs carry the host's state.
	for _, d := range h.dpus {
		got := h.machine(d.MachineID).State.Value
		if !sameJSON(stateJSON(t, got), stateJSON(t, want)) {
			t.Fatalf("DPU %s state = %s", d, stateJSON(t, got))
		}
	}
}

// handler.rs:932: a DPU whose agent has not reported for dpu_up_threshold
// gets a heartbeat-timeout health report; the state does not move.
func TestDpuHeartbeatTimeout(t *testing.T) {
	f := newFixture(t)
	setup := func(observedAt time.Time) (*testHost, machinemodel.DpuMachineID) {
		h := f.newFakeHost(1, machinemodel.ManagedHostStateCreated{})
		dpu := h.dpus[0]
		if err := machinedb.UpdateDpuAgentHealthReport(bg, f.pool, dpu, machinemodel.EmptyHealthReport(machinemodel.HealthReportDpuAgentSource, time.Now())); err != nil {
			t.Fatal(err)
		}
		applied, err := machinedb.UpdateNetworkStatusObservation(bg, f.pool, dpu, machinemodel.MachineNetworkStatusObservation{MachineID: dpu, ObservedAt: observedAt})
		if err != nil || !applied {
			t.Fatalf("UpdateNetworkStatusObservation = %v, %v", applied, err)
		}
		return h, dpu
	}
	threshold := f.site.MachineStateController.DpuUpThreshold

	// Seen within the threshold: nothing happens to the report.
	h, dpu := setup(time.Now().Add(-threshold + time.Minute))
	f.run(h)
	if r, ok := h.machine(dpu.MachineID).DpuAgentHealthReport(); !ok || len(r.Alerts) != 0 {
		t.Fatalf("DPU health after a fresh observation = %+v, %v", r, ok)
	}
	h.wantOutcome(statecontroller.OutcomeWait)

	// Seen longer ago than the threshold.
	h, dpu = setup(time.Now().Add(-threshold - time.Minute))
	f.run(h)
	r, ok := h.machine(dpu.MachineID).DpuAgentHealthReport()
	if !ok || len(r.Alerts) != 1 {
		t.Fatalf("DPU health after a stale observation = %+v, %v", r, ok)
	}
	alert := r.Alerts[0]
	if alert.ID != "HeartbeatTimeout" || alert.Message != "Last seen over PT300S ago" {
		t.Fatalf("alert = %+v", alert)
	}
	h.wantState(machinemodel.ManagedHostStateCreated{})
	h.wantOutcome(statecontroller.OutcomeDoNothing)
}

// A host in ForceDeletion is reported deleted by the handler; Core's IO
// does not treat it as terminal, so the row stays as it is.
func TestForceDeletionIsDeletedOutcome(t *testing.T) {
	f := newFixture(t)
	state := machinemodel.ManagedHostStateForceDeletion{}
	h := f.newFakeHost(0, state)
	f.run(h)
	h.wantState(state)
}

func TestIOTablesAndMetricNames(t *testing.T) {
	io := &IO{}
	if io.IterationIDTableName() != "machine_state_controller_iteration_ids" ||
		io.QueuedObjectsTableName() != "machine_state_controller_queued_objects" ||
		io.LogSpanControllerName() != "machine_state_controller" {
		t.Fatalf("names = %s %s %s", io.IterationIDTableName(), io.QueuedObjectsTableName(), io.LogSpanControllerName())
	}
	if ObjectTypeForMetrics != "carbide_machines" {
		t.Fatalf("object type = %s", ObjectTypeForMetrics)
	}
}
