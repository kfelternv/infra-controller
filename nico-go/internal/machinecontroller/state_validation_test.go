package machinecontroller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Tests of the BomValidating, Validation and Failed states
// (state_validation*.go).

// --- helpers ------------------------------------------------------------------

func vBom(sub machinemodel.BomValidating) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateBomValidating{BomValidatingState: sub}
}

func vCtx(c machinemodel.MachineValidationContext) machinemodel.BomValidatingContext {
	return machinemodel.BomValidatingContext{MachineValidationContext: &c}
}

var vDiscovery = vCtx(machinemodel.MachineValidationContextDiscovery)

func vVal(s machinemodel.MachineValidatingState) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateValidation{
		ValidationState: machinemodel.ValidationStateMachineValidation{MachineValidation: s},
	}
}

func vDiscovered(skipRebootWait bool) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateDiscovered{SkipRebootWait: skipRebootWait}}
}

// vSetHardware gives the host the hardware inventory SKU generation reads.
// The DMI product name carries the host id, so a SKU made for one test's
// host never matches another test's host in the shared database.
func vSetHardware(h *testHost, gpus int) {
	h.f.t.Helper()
	gpuList := make([]string, gpus)
	for i := range gpuList {
		gpuList[i] = `{"name":"NVIDIA H100","total_memory":"81559 MiB"}`
	}
	patch := fmt.Sprintf(`{
		"cpu_info":[{"model":"Xeon 8480","vendor":"GenuineIntel","sockets":2,"cores":56,"threads":112}],
		"dmi_data":{"board_name":"b","board_version":"1","bios_version":"1","bios_date":"1","product_serial":"s","board_serial":"s","chassis_serial":"s","product_name":"P-%s","sys_vendor":"TestVendor"},
		"gpus":[%s],
		"memory_devices":[{"size_mb":32768,"mem_type":"DDR5","count":8}],
		"block_devices":[],"nvme_devices":[],"infiniband_interfaces":[]}`, h.host.String(), strings.Join(gpuList, ","))
	h.f.exec("UPDATE machine_topologies SET topology = jsonb_set(topology, '{discovery_data,Info}', (topology#>'{discovery_data,Info}') || $1::jsonb) WHERE machine_id = $2",
		patch, h.host.String())
}

// vCreateSku stores the SKU of the host's current hardware under id, the
// way the CreateSku RPC does (sku::create in a transaction).
func vCreateSku(h *testHost, id string) {
	h.f.t.Helper()
	sku, err := machinedb.SkuGenerateFromMachine(bg, h.f.pool, h.host.MachineID)
	if err != nil {
		h.f.t.Fatalf("generate sku: %v", err)
	}
	sku.ID = id
	tx, err := h.f.pool.BeginTx(bg, nil)
	if err != nil {
		h.f.t.Fatal(err)
	}
	if err := machinedb.SkuCreate(bg, tx, sku); err != nil {
		_ = tx.Rollback()
		h.f.t.Fatalf("create sku: %v", err)
	}
	if err := tx.Commit(); err != nil {
		h.f.t.Fatal(err)
	}
}

func vAssignSku(h *testHost, id string) {
	h.f.t.Helper()
	if err := machinedb.AssignSku(bg, h.f.pool, h.host.MachineID, id); err != nil {
		h.f.t.Fatal(err)
	}
}

// vSkuAlert returns the message of the host's sku-validation health alert,
// "" when the host has no such report.
func vSkuAlert(h *testHost) string {
	h.f.t.Helper()
	return scalar[string](h.f, "SELECT coalesce(health_reports->'merges'->'sku-validation'->'alerts'->0->>'message', '') FROM machines WHERE id = $1", h.host.String())
}

func vHasSkuReport(h *testHost) bool {
	h.f.t.Helper()
	return scalar[bool](h.f, "SELECT coalesce(health_reports->'merges' ? 'sku-validation', false) FROM machines WHERE id = $1", h.host.String())
}

func vHwSku(h *testHost) string {
	h.f.t.Helper()
	return scalar[string](h.f, "SELECT coalesce(hw_sku, '') FROM machines WHERE id = $1", h.host.String())
}

func vTopologyUpdateNeeded(h *testHost) bool {
	h.f.t.Helper()
	return scalar[bool](h.f, "SELECT topology_update_needed FROM machine_topologies WHERE machine_id = $1", h.host.String())
}

// vRebootHostID asserts the host is in Validation/RebootHost and returns the
// validation run id of the state.
func vRebootHostID(h *testHost) machinemodel.MachineValidationID {
	h.f.t.Helper()
	state, _ := h.state()
	v, ok := state.(machinemodel.ManagedHostStateValidation)
	if ok {
		if mv, ok := v.ValidationState.(machinemodel.ValidationStateMachineValidation); ok {
			if rh, ok := mv.MachineValidation.(machinemodel.MachineValidatingStateRebootHost); ok {
				h.wantState(vVal(rh))
				return rh.ValidationID
			}
		}
	}
	h.f.t.Fatalf("state = %s (outcome %+v), want Validation/RebootHost", stateJSON(h.f.t, state), h.outcome())
	return ""
}

type vRun struct {
	state, context string
	ended          bool
}

func vLoadRun(h *testHost, id machinemodel.MachineValidationID) vRun {
	h.f.t.Helper()
	var r vRun
	if err := h.f.pool.QueryRowContext(bg, "SELECT state, coalesce(context, ''), end_time IS NOT NULL FROM machine_validation WHERE id = $1 AND machine_id = $2",
		string(id), h.host.String()).Scan(&r.state, &r.context, &r.ended); err != nil {
		h.f.t.Fatalf("machine_validation %s: %v", id, err)
	}
	return r
}

// vNewRun creates a validation run the way the controller and the
// OnDemand RPC do (machine_validation::create_new_run).
func vNewRun(h *testHost, c machinedb.MachineValidationContext) machinemodel.MachineValidationID {
	h.f.t.Helper()
	run, err := machinedb.MachineValidationCreateNewRun(bg, h.f.pool, h.host.MachineID, c, machinedb.MachineValidationFilter{})
	if err != nil {
		h.f.t.Fatal(err)
	}
	return run.ID
}

func vSetFailure(h *testHost, id machinemodel.MachineID, details machinemodel.FailureDetails) {
	h.f.t.Helper()
	if err := machinedb.UpdateFailureDetails(bg, h.f.pool, id, details); err != nil {
		h.f.t.Fatal(err)
	}
}

func vFailureCleared(h *testHost) bool {
	return isNoError(h.snapshot().HostSnapshot.Row.FailureDetails.Cause)
}

func vVersionUnchanged(t *testing.T, h *testHost, run func()) {
	t.Helper()
	_, before := h.state()
	run()
	if _, after := h.state(); after != before {
		t.Fatalf("state version changed: %s -> %s (outcome %+v)", before, after, h.outcome())
	}
}

func vWantNotPorted(t *testing.T, h *testHost, contains string) {
	t.Helper()
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError || !strings.Contains(o.Err, "not ported to nico-go") || !strings.Contains(o.Err, contains) {
		t.Fatalf("outcome = %+v, want a not-ported error naming %q", o, contains)
	}
}

// vWantError asserts the pass ended with a handler error containing each of
// contains. (Error outcomes carry no source_ref.)
func vWantError(h *testHost, contains ...string) {
	h.f.t.Helper()
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError {
		h.f.t.Fatalf("outcome = %+v, want an error", o)
	}
	for _, c := range contains {
		if !strings.Contains(o.Err, c) {
			h.f.t.Fatalf("error = %q, want it to contain %q", o.Err, c)
		}
	}
}

// vWantHeld asserts the handler's outcome was kind (wait or donothing). A
// host that is in its state for longer than the state's SLA (Failed has
// none to spare; a state entered long ago is over it) has that outcome
// reported by the framework as an error that quotes it.
func vWantHeld(h *testHost, kind string, contains ...string) {
	h.f.t.Helper()
	o := h.outcome()
	if o.Outcome != statecontroller.OutcomeError {
		h.wantOutcome(kind, contains...)
		return
	}
	quoted := "handler outcome: DoNothing"
	if kind == statecontroller.OutcomeWait {
		quoted = "handler outcome: Wait("
	}
	if !strings.Contains(o.Err, "longer than defined by the SLA") || !strings.Contains(o.Err, quoted) {
		h.f.t.Fatalf("outcome = %+v, want %s", o, kind)
	}
	for _, c := range contains {
		if !strings.Contains(o.Err, c) {
			h.f.t.Fatalf("error = %q, want it to contain %q", o.Err, c)
		}
	}
}

// --- config ---------------------------------------------------------------------

func TestValidationDefaultConfigMatchesCore(t *testing.T) {
	c := defaultValidationConfig()
	// bom_validation.rs:23 derives Default; cfg/file.rs:790 is #[serde(default)].
	if c.BomValidation != (BomValidationConfig{}) {
		t.Errorf("bom_validation default = %+v, want all zero", c.BomValidation)
	}
	// machine_validation.rs Default impl.
	if c.MachineValidation.Enabled || c.MachineValidation.RunInterval != 60*time.Second || c.MachineValidation.StaleRunTimeout != 24*time.Hour {
		t.Errorf("machine_validation_config default = %+v", c.MachineValidation)
	}
	if DefaultSiteConfig().Validation != c {
		t.Error("DefaultSiteConfig().Validation is not defaultValidationConfig()")
	}
}

// --- the default-config path --------------------------------------------------------

// With Core's default site config a host that completes
// HostInit/WaitingForLockdown enters BomValidating/MatchingSku with the
// Discovery validation context (handler.rs:9615-9621). This walks from there
// one iteration at a time. Nothing on this path waits for an RPC.
func TestValidationDefaultPathWalk(t *testing.T) {
	f := newFixture(t)
	start := vBom(machinemodel.BomValidatingMatchingSku{Context: vDiscovery})
	h := f.newFakeHost(1, start)
	// A stale sku-validation report must be gone after leaving BomValidating.
	if err := machinedb.UpdateSkuValidationHealthReport(bg, f.pool, h.host.MachineID, machinemodel.SkuMissingHealthReport("stale", time.Now())); err != nil {
		t.Fatal(err)
	}
	t.Logf("state 0: %s", stateJSON(t, start))

	// 1: BOM validation disabled -> a Discovery validation run is created
	// and the host moves to Validation/RebootHost.
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	id := vRebootHostID(h)
	s1, _ := h.state()
	t.Logf("state 1: %s", stateJSON(t, s1))
	h.wantLastHistory(s1)
	if run := vLoadRun(h, id); run.state != "Started" || run.context != "Discovery" || run.ended {
		t.Fatalf("validation run after create = %+v", run)
	}
	if got := scalar[string](f, "SELECT coalesce(discovery_machine_validation_id::text, '') FROM machines WHERE id = $1", h.host.String()); got != string(id) {
		t.Fatalf("discovery_machine_validation_id = %q, want %s", got, id)
	}
	if vHasSkuReport(h) {
		t.Fatal("sku-validation health report was not cleared when leaving BomValidating")
	}

	// 2: machine validation disabled -> the run is marked Skipped and the
	// host moves to HostInit/Discovered{skip_reboot_wait: true}.
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(vDiscovered(true))
	h.wantLastHistory(vDiscovered(true))
	t.Logf("state 2: %s", stateJSON(t, vDiscovered(true)))
	if run := vLoadRun(h, id); run.state != "Skipped" || !run.ended {
		t.Fatalf("validation run after skip = %+v", run)
	}
	host := h.snapshot().HostSnapshot
	if host.Row.LastMachineValidationTime == nil {
		t.Fatal("last_machine_validation_time was not set")
	}
	if r := host.Row.OnDemandMachineValidationRequest; r == nil || *r {
		t.Fatalf("on_demand_machine_validation_request = %v, want false", r)
	}

	// 3: HostInit/Discovered belongs to the host-init area
	// (handler.rs:9850: pending_ready_boot_config_state(..).unwrap_or(Ready)).
	f.run(h)
	o := h.outcome()
	if o.Outcome == statecontroller.OutcomeError && strings.Contains(o.Err, "not ported to nico-go") {
		t.Logf("state 3: HostInit/Discovered is not ported in this copy (%s); the walk stops here", o.Err)
		return
	}
	s3, _ := h.state()
	t.Logf("state 3: %s", stateJSON(t, s3))
	h.wantState(machinemodel.ManagedHostStateReady{})
}

// advance_to_machine_validating with no validation context goes straight to
// Discovered (sku.rs:402).
func TestValidationBomNoValidationContext(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(1, vBom(machinemodel.BomValidatingMatchingSku{}))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(vDiscovered(true))
	if n := scalar[int](f, "SELECT count(*) FROM machine_validation WHERE machine_id = $1", h.host.String()); n != 0 {
		t.Fatalf("validation runs = %d, want 0", n)
	}
}

// --- BomValidating with bom_validation.enabled --------------------------------------

func vBomFixture(t *testing.T, edit func(*BomValidationConfig)) *fixture {
	f := newFixture(t)
	f.site.Validation.BomValidation.Enabled = true
	if edit != nil {
		edit(&f.site.Validation.BomValidation)
	}
	return f
}

func TestValidationBomMatchingSku(t *testing.T) {
	start := vBom(machinemodel.BomValidatingMatchingSku{Context: vDiscovery})

	t.Run("assigned sku goes to VerifyingSku", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		vAssignSku(h, "sku-"+h.host.String())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		want := vBom(machinemodel.BomValidatingVerifyingSku{Context: vDiscovery})
		h.wantState(want)
		h.wantLastHistory(want)
	})

	t.Run("no match waits for assignment and records the attempt", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingWaitingForSkuAssignment{Context: vDiscovery}))
		status, err := h.snapshot().HostSnapshot.SkuStatus()
		if err != nil || status == nil || status.LastMatchAttempt == nil {
			t.Fatalf("hw_sku_status = %+v, %v; want last_match_attempt set", status, err)
		}
		if vHwSku(h) != "" {
			t.Fatalf("hw_sku = %q, want none", vHwSku(h))
		}
	})

	t.Run("no match with ignore_unassigned_machines goes to machine validation", func(t *testing.T) {
		f := vBomFixture(t, func(c *BomValidationConfig) { c.IgnoreUnassignedMachines = true })
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		id := vRebootHostID(h)
		if run := vLoadRun(h, id); run.state != "Started" || run.context != "Discovery" {
			t.Fatalf("run = %+v", run)
		}
	})

	t.Run("match assigns the sku and goes to machine validation", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		skuID := "sku-" + h.host.String()
		vCreateSku(h, skuID)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		vRebootHostID(h)
		if got := vHwSku(h); got != skuID {
			t.Fatalf("hw_sku = %q, want %q", got, skuID)
		}
		// A match does not record a match attempt.
		if status, _ := h.snapshot().HostSnapshot.SkuStatus(); status != nil && status.LastMatchAttempt != nil {
			t.Fatalf("last_match_attempt = %v, want unset", status.LastMatchAttempt)
		}
	})

	// find_match_interval: no new match is attempted until the interval
	// has passed since last_match_attempt.
	t.Run("find_match_interval paces match attempts", func(t *testing.T) {
		f := vBomFixture(t, func(c *BomValidationConfig) { c.FindMatchInterval = time.Hour })
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		skuID := "sku-" + h.host.String()
		vCreateSku(h, skuID)
		// The last attempt (recorded by the controller's own setter) is
		// recent: the matching SKU is not looked for.
		if err := machinedb.UpdateSkuStatusLastMatchAttempt(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantState(vBom(machinemodel.BomValidatingWaitingForSkuAssignment{Context: vDiscovery}))
		if vHwSku(h) != "" {
			t.Fatal("sku was assigned inside find_match_interval")
		}
		// WaitingForSkuAssignment, still inside the interval: nothing.
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeDoNothing)
		// The attempt is now older than the interval: the match is found.
		f.exec(`UPDATE machines SET hw_sku_status = jsonb_set(hw_sku_status, '{last_match_attempt}', to_jsonb($1::text)) WHERE id = $2`,
			machinemodel.FormatTime(time.Now().Add(-61*time.Minute)), h.host.String())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery}))
		if !vTopologyUpdateNeeded(h) {
			t.Fatal("topology_update_needed was not set")
		}
	})
}

func TestValidationBomUpdatingInventory(t *testing.T) {
	start := vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery})

	t.Run("waits for discovery after the state was entered", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		// A discovery from before the state was entered does not count.
		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		h.setState(start, time.Now())
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeDoNothing)

		// The DiscoveryCompleted RPC's setter.
		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingMatchingSku{Context: vDiscovery}))
	})

	t.Run("discovered with a sku goes to VerifyingSku", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vAssignSku(h, "sku-"+h.host.String())
		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingVerifyingSku{Context: vDiscovery}))
	})

	// The reboot is due failure_retry_time after the state was entered; the
	// unreachable BMC makes it fail, which Core reports as a wait.
	t.Run("a failed reboot is a wait", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		h.setState(start, time.Now().Add(-f.site.MachineStateController.FailureRetryTime-10*time.Minute))
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeWait, "Failed to reboot host: ", "create_client")
	})
}

func TestValidationBomVerifyingSku(t *testing.T) {
	start := vBom(machinemodel.BomValidatingVerifyingSku{Context: vDiscovery})

	t.Run("sku removed starts over", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingMatchingSku{Context: vDiscovery}))
	})

	t.Run("assigned sku does not exist", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		skuID := "sku-" + h.host.String()
		vAssignSku(h, skuID)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingSkuMissing{Context: vDiscovery}))
		if got, want := vSkuAlert(h), "The assigned sku "+skuID+" does not exist"; got != want {
			t.Fatalf("sku-validation alert = %q, want %q", got, want)
		}
	})

	t.Run("matching hardware goes to machine validation", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		skuID := "sku-" + h.host.String()
		vCreateSku(h, skuID)
		vAssignSku(h, skuID)
		if err := machinedb.UpdateSkuValidationHealthReport(bg, f.pool, h.host.MachineID, machinemodel.SkuMismatchHealthReport([]string{"old"}, time.Now())); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		id := vRebootHostID(h)
		if run := vLoadRun(h, id); run.context != "Discovery" {
			t.Fatalf("run = %+v", run)
		}
		if vHasSkuReport(h) {
			t.Fatal("sku-validation report was not cleared")
		}
	})

	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("mismatch, allow_allocation_on_validation_failure=%v", allow), func(t *testing.T) {
			f := vBomFixture(t, func(c *BomValidationConfig) { c.AllowAllocationOnValidationFailure = allow })
			h := f.newFakeHost(1, start)
			vSetHardware(h, 2)
			skuID := "sku-" + h.host.String()
			vCreateSku(h, skuID)
			vAssignSku(h, skuID)
			// The host now reports one GPU instead of two.
			vSetHardware(h, 1)
			f.run(h)
			h.wantOutcome(statecontroller.OutcomeTransition)
			if allow {
				vRebootHostID(h)
				if vHasSkuReport(h) {
					t.Fatal("sku-validation report present after leaving BomValidating")
				}
				return
			}
			h.wantState(vBom(machinemodel.BomValidatingSkuVerificationFailed{Context: vDiscovery}))
			alert := vSkuAlert(h)
			t.Logf("mismatch alert: %q", alert)
			if !strings.Contains(alert, "NVIDIA H100") {
				t.Fatalf("sku-validation alert = %q, want the GPU difference", alert)
			}
			if got := scalar[string](f, "SELECT health_reports->'merges'->'sku-validation'->'alerts'->0->'classifications'->>0 FROM machines WHERE id = $1", h.host.String()); got != "PreventAllocations" {
				t.Fatalf("alert classification = %q", got)
			}
		})
	}
}

func TestValidationBomSkuVerificationFailed(t *testing.T) {
	start := vBom(machinemodel.BomValidatingSkuVerificationFailed{Context: vDiscovery})

	t.Run("sku unassigned waits for assignment", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingWaitingForSkuAssignment{Context: vDiscovery}))
	})

	t.Run("stays until a verification is requested after the state was entered", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vAssignSku(h, "sku-"+h.host.String())
		setVerifyRequest := func(at time.Time) {
			// machine::update_sku_status_verify_request_time (machine.rs:4529)
			f.exec(`UPDATE machines SET hw_sku_status = jsonb_set(coalesce(hw_sku_status, '{}'), '{verify_request_time}', to_jsonb($1::text)) WHERE id = $2`,
				machinemodel.FormatTime(at), h.host.String())
		}
		// A request from before the state was entered does not count.
		_, version := h.state()
		setVerifyRequest(version.Timestamp().Add(-time.Minute))
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeDoNothing)

		setVerifyRequest(time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery}))
		if !vTopologyUpdateNeeded(h) {
			t.Fatal("topology_update_needed was not set")
		}
	})

	t.Run("allow_allocation_on_validation_failure proceeds", func(t *testing.T) {
		f := vBomFixture(t, func(c *BomValidationConfig) { c.AllowAllocationOnValidationFailure = true })
		h := f.newFakeHost(1, start)
		vAssignSku(h, "sku-"+h.host.String())
		if err := machinedb.UpdateSkuValidationHealthReport(bg, f.pool, h.host.MachineID, machinemodel.SkuMismatchHealthReport([]string{"old"}, time.Now())); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		vRebootHostID(h)
		if vHasSkuReport(h) {
			t.Fatal("sku-validation report was not cleared")
		}
	})
}

func TestValidationBomWaitingForSkuAssignment(t *testing.T) {
	start := vBom(machinemodel.BomValidatingWaitingForSkuAssignment{Context: vDiscovery})

	t.Run("stays until a sku is assigned", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeDoNothing)

		vAssignSku(h, "sku-"+h.host.String())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery}))
		if !vTopologyUpdateNeeded(h) {
			t.Fatal("topology_update_needed was not set")
		}
	})

	t.Run("ignore_unassigned_machines proceeds", func(t *testing.T) {
		f := vBomFixture(t, func(c *BomValidationConfig) { c.IgnoreUnassignedMachines = true })
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		vRebootHostID(h)
	})
}

func TestValidationBomSkuMissing(t *testing.T) {
	start := vBom(machinemodel.BomValidatingSkuMissing{Context: vDiscovery})
	missing := func(h *testHost, skuID string) {
		vAssignSku(h, skuID)
		if err := machinedb.UpdateSkuValidationHealthReport(bg, h.f.pool, h.host.MachineID, machinemodel.SkuMissingHealthReport(skuID, time.Now())); err != nil {
			h.f.t.Fatal(err)
		}
	}

	t.Run("waits until the sku exists", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		skuID := "sku-" + h.host.String()
		missing(h, skuID)
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeWait, "Assigned SKU does not exist. Create the SKU or assign a different one")
		if !vHasSkuReport(h) {
			t.Fatal("sku-validation report was cleared while waiting")
		}

		vCreateSku(h, skuID)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery}))
		if vHasSkuReport(h) {
			t.Fatal("sku-validation report was not cleared on the internal transition")
		}
		if !vTopologyUpdateNeeded(h) {
			t.Fatal("topology_update_needed was not set")
		}
	})

	t.Run("sku unassigned waits for assignment", func(t *testing.T) {
		f := vBomFixture(t, nil)
		h := f.newFakeHost(1, start)
		if err := machinedb.UpdateSkuValidationHealthReport(bg, f.pool, h.host.MachineID, machinemodel.SkuMissingHealthReport("gone", time.Now())); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingWaitingForSkuAssignment{Context: vDiscovery}))
		if vHasSkuReport(h) {
			t.Fatal("sku-validation report was not cleared")
		}
	})

	t.Run("allow_allocation_on_validation_failure proceeds", func(t *testing.T) {
		f := vBomFixture(t, func(c *BomValidationConfig) { c.AllowAllocationOnValidationFailure = true })
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		missing(h, "sku-"+h.host.String())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		vRebootHostID(h)
		if vHasSkuReport(h) {
			t.Fatal("sku-validation report was not cleared")
		}
	})

	// auto_generate_missing_sku: the SKU named by the host's expected
	// machine is generated from the host's hardware, at most once per
	// auto_generate_missing_sku_interval.
	t.Run("auto_generate_missing_sku", func(t *testing.T) {
		f := vBomFixture(t, func(c *BomValidationConfig) {
			c.AutoGenerateMissingSku = true
			c.AutoGenerateMissingSkuInterval = time.Hour
		})
		h := f.newFakeHost(1, start)
		vSetHardware(h, 2)
		skuID := "sku-" + h.host.String()
		missing(h, skuID)

		// No expected machine names the SKU: nothing is generated.
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeWait, "Assigned SKU does not exist")
		if n := scalar[int](f, "SELECT count(*) FROM machine_skus WHERE id = $1", skuID); n != 0 {
			t.Fatal("a SKU was generated without an expected machine")
		}

		f.exec("INSERT INTO expected_machines (id, serial_number, bmc_mac_address, bmc_username, bmc_password, sku_id) VALUES (gen_random_uuid(), $1, $2::macaddr, 'root', 'pw', $3)",
			h.host.String()[:32], h.hostBMC.mac.String(), skuID)

		// A generation attempt inside the interval blocks a new one.
		if err := machinedb.UpdateSkuStatusLastGenerateAttempt(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantHeld(h, statecontroller.OutcomeWait, "Assigned SKU does not exist")

		// The attempt is older than the interval: the SKU is generated.
		f.exec(`UPDATE machines SET hw_sku_status = jsonb_set(hw_sku_status, '{last_generate_attempt}', to_jsonb($1::text)) WHERE id = $2`,
			machinemodel.FormatTime(time.Now().Add(-61*time.Minute)), h.host.String())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vBom(machinemodel.BomValidatingUpdatingInventory{Context: vDiscovery}))
		if got := scalar[string](f, "SELECT components->'chassis'->>'model' FROM machine_skus WHERE id = $1", skuID); got != "P-"+h.host.String() {
			t.Fatalf("generated SKU chassis model = %q", got)
		}
		status, err := h.snapshot().HostSnapshot.SkuStatus()
		if err != nil || status == nil || status.LastGenerateAttempt == nil || time.Since(*status.LastGenerateAttempt) > time.Minute {
			t.Fatalf("last_generate_attempt = %+v, %v; want now", status, err)
		}
	})
}

// --- Validation/MachineValidation ------------------------------------------------------

// skip_machine_validation with a run that is no longer active leaves the
// host where it is (ConditionalWrite::NotApplied).
func TestValidationRebootHostSkipOfEndedRun(t *testing.T) {
	f := newFixture(t)
	h := f.newFakeHost(1, machinemodel.ManagedHostStateCreated{})
	id := vNewRun(h, machinedb.MachineValidationDiscovery)
	if applied, err := machinedb.MachineValidationMarkComplete(bg, f.pool, h.host.MachineID, id, machinedb.MachineValidationStateFailed); err != nil || !applied {
		t.Fatalf("mark complete: %v, %v", applied, err)
	}
	h.setState(vVal(machinemodel.MachineValidatingStateRebootHost{ValidationID: id}), time.Now())
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantHeld(h, statecontroller.OutcomeDoNothing)
	if run := vLoadRun(h, id); run.state != "Failed" {
		t.Fatalf("run = %+v, want it left Failed", run)
	}
}

// RebootHost with machine validation enabled loads the run before it
// reboots; a missing run is an error and the host stays.
func TestValidationRebootHostEnabledMissingRun(t *testing.T) {
	f := newFixture(t)
	f.site.Validation.MachineValidation.Enabled = true
	id := machinemodel.MachineValidationID("7a0f4a7e-1111-4222-8333-444455556666")
	state := vVal(machinemodel.MachineValidatingStateRebootHost{ValidationID: id})
	h := f.newFakeHost(1, state)
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(state)
	vWantError(h, "Validaion Id not found  "+string(id))
	t.Logf("error: %s", h.outcome().Err)
}

func TestValidationMachineValidatingAfterReboot(t *testing.T) {
	setup := func(t *testing.T, enabled bool) (*fixture, *testHost, machinemodel.MachineValidationID, machinemodel.ManagedHostState) {
		f := newFixture(t)
		f.site.Validation.MachineValidation.Enabled = enabled
		h := f.newFakeHost(1, machinemodel.ManagedHostStateCreated{})
		id := vNewRun(h, machinedb.MachineValidationDiscovery)
		state := vVal(machinemodel.MachineValidatingStateMachineValidating{Context: "Discovery", ID: id, Completed: 1, Total: 1, IsEnabled: enabled})
		h.setState(state, time.Now())
		// The RebootCompleted RPC's setter.
		if err := machinedb.UpdateRebootTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		return f, h, id, state
	}

	t.Run("disabled: the run is skipped", func(t *testing.T) {
		f, h, id, _ := setup(t, false)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(vDiscovered(true))
		if run := vLoadRun(h, id); run.state != "Skipped" || !run.ended {
			t.Fatalf("run = %+v", run)
		}
	})

	t.Run("enabled: waits for the validation to complete", func(t *testing.T) {
		f, h, _, state := setup(t, true)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantHeld(h, statecontroller.OutcomeDoNothing)
	})

	// A failed validation leaves failure details on the host. The shared
	// preamble (handler.rs:1075) moves the host to Failed before the
	// MachineValidating arm runs, with the same target state as the arm's
	// own `machine validation failed` branch.
	t.Run("enabled: a failed validation moves to Failed", func(t *testing.T) {
		f, h, _, _ := setup(t, true)
		details := machinemodel.FailureDetails{
			Cause:    machinemodel.FailureCauseMachineValidation{Err: "gpu test failed"},
			FailedAt: time.Now().UTC().Truncate(time.Microsecond),
			Source:   machinemodel.FailureSourceScout{},
		}
		vSetFailure(h, h.host.MachineID, details)
		if err := machinedb.UpdateMachineValidationTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(machinemodel.ManagedHostStateFailed{Details: details, MachineID: h.host.MachineID, RetryCount: 0})
	})
}

// UnlockForBootRepair/WaitForUefiBoot waits uefi_boot_wait from the time the
// state was entered.
func TestValidationUnlockWaitForUefiBoot(t *testing.T) {
	f := newFixture(t)
	id := machinemodel.MachineValidationID("7a0f4a7e-1111-4222-8333-444455556667")
	state := vVal(machinemodel.MachineValidatingStateUnlockForBootRepair{ValidationID: id, UnlockHostState: machinemodel.UnlockHostStateWaitForUefiBoot{}})
	h := f.newFakeHost(1, state)
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantHeld(h, statecontroller.OutcomeWait, fmt.Sprintf("Waiting for UEFI boot to complete on %s after post-unlock reboot", h.host))

	h.setState(state, time.Now().Add(-f.site.MachineStateController.UefiBootWait+30*time.Second))
	vVersionUnchanged(t, h, func() { f.run(h) })
	vWantHeld(h, statecontroller.OutcomeWait, "Waiting for UEFI boot")

	h.setState(state, time.Now().Add(-f.site.MachineStateController.UefiBootWait-time.Second))
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	want := vVal(machinemodel.MachineValidatingStateCheckBootConfigForRepair{ValidationID: id})
	h.wantState(want)
	h.wantLastHistory(want)
}

// LockAfterBootRepair skips the lockdown call for a host whose expected
// machine disables lockdown, and resumes validation at RebootHost.
func TestValidationLockAfterBootRepairLockdownDisabled(t *testing.T) {
	f := newFixture(t)
	id := machinemodel.MachineValidationID("7a0f4a7e-1111-4222-8333-444455556668")
	h := f.newFakeHost(1, vVal(machinemodel.MachineValidatingStateLockAfterBootRepair{ValidationID: id}))
	f.exec(`UPDATE machines SET host_profile = jsonb_set(coalesce(host_profile, '{}'), '{disable_lockdown}', 'true') WHERE id = $1`, h.host.String())
	if !h.snapshot().HostSnapshot.Row.HostProfile.DisableLockdown {
		t.Fatal("host_profile.disable_lockdown did not load")
	}
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(vVal(machinemodel.MachineValidatingStateRebootHost{ValidationID: id}))
}

// The states that run the shared host boot-configuration stage are not
// ported: the host stops with an error naming the state.
func TestValidationBootConfigStagesNotPorted(t *testing.T) {
	f := newFixture(t)
	id := machinemodel.MachineValidationID("7a0f4a7e-1111-4222-8333-444455556669")
	for name, sub := range map[string]machinemodel.MachineValidatingState{
		"ConfigureBootBios":    machinemodel.MachineValidatingStateConfigureBootBios{ValidationID: id},
		"PollingBootBiosSetup": machinemodel.MachineValidatingStatePollingBootBiosSetup{ValidationID: id},
		"RepairBootConfig":     machinemodel.MachineValidatingStateRepairBootConfig{ValidationID: id, SetBootOrderInfo: validationInitialSetBootOrderInfo()},
	} {
		h := f.newFakeHost(1, vVal(sub))
		vVersionUnchanged(t, h, func() { f.run(h) })
		vWantNotPorted(t, h, name)
	}
}

// --- Failed ------------------------------------------------------------------------------

func vFailed(cause machinemodel.FailureCause, source machinemodel.FailureSource, machineID machinemodel.MachineID, retry uint32) (machinemodel.ManagedHostStateFailed, machinemodel.FailureDetails) {
	details := machinemodel.FailureDetails{Cause: cause, FailedAt: time.Now().UTC().Truncate(time.Microsecond), Source: source}
	return machinemodel.ManagedHostStateFailed{Details: details, MachineID: machineID, RetryCount: retry}, details
}

// vFailedHost creates a host parked in Failed for cause, with the failure
// details on the host row as the RPC that reported the failure leaves them.
func vFailedHost(f *fixture, cause machinemodel.FailureCause, source machinemodel.FailureSource, retry uint32) (*testHost, machinemodel.ManagedHostStateFailed) {
	h := f.newFakeHost(1, machinemodel.ManagedHostStateCreated{})
	state, details := vFailed(cause, source, h.host.MachineID, retry)
	vSetFailure(h, h.host.MachineID, details)
	h.setState(state, time.Now())
	return h, state
}

func vArea(a machinemodel.StateMachineArea) machinemodel.FailureSource {
	return machinemodel.FailureSourceStateMachineArea{Area: a}
}

func TestValidationFailedMaintenanceRequest(t *testing.T) {
	f := newFixture(t)
	h, _ := vFailedHost(f, machinemodel.FailureCauseUnhandledState{Err: "x"}, machinemodel.FailureSourceStateMachine{}, 0)
	req := machinemodel.MachineMaintenanceRequest{
		RequestedAt: time.Now().UTC().Truncate(time.Microsecond),
		Initiator:   "test",
		Operation:   machinemodel.MachineMaintenanceOperationPowerOff{},
	}
	raw, err := machinemodel.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE machines SET machine_maintenance_requested = $1::jsonb WHERE id = $2", string(raw), h.host.String())
	pending := h.snapshot().HostSnapshot.MachineMaintenanceRequested
	if pending == nil {
		t.Fatal("machine_maintenance_requested did not load")
	}
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(machinemodel.MaintenanceForRequest(*pending))
	if !vFailureCleared(h) {
		t.Fatal("failure details were not cleared")
	}
}

func TestValidationFailedDiscovery(t *testing.T) {
	cause := machinemodel.FailureCauseDiscovery{Err: "scout failed"}

	t.Run("a discovery after the failure recovers", func(t *testing.T) {
		f := newFixture(t)
		h, state := vFailedHost(f, cause, machinemodel.FailureSourceScout{}, 3)
		// Not discovered since Failed was entered, and the next reboot is
		// not due (failure_retry_time): nothing happens.
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantHeld(h, statecontroller.OutcomeDoNothing)

		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		want := machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForLockdown{
			LockdownInfo: machinemodel.LockdownInfo{State: machinemodel.LockdownStateSetLockdown, Mode: machinemodel.LockdownModeEnable},
		}}
		h.wantState(want)
		h.wantLastHistory(want)
		if !vFailureCleared(h) {
			t.Fatal("failure details were not cleared")
		}
	})

	t.Run("gives up after 15 reboot attempts", func(t *testing.T) {
		f := newFixture(t)
		h, state := vFailedHost(f, cause, machinemodel.FailureSourceScout{}, 15)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantError(h, "machine has not responded after 15 reboot attempts")
	})

	t.Run("a DPU's discovery failure is ignored", func(t *testing.T) {
		f := newFixture(t)
		h := f.newFakeHost(1, machinemodel.ManagedHostStateCreated{})
		state, details := vFailed(cause, machinemodel.FailureSourceScout{}, h.dpus[0].MachineID, 0)
		vSetFailure(h, h.dpus[0].MachineID, details)
		h.setState(state, time.Now())
		if err := machinedb.UpdateDiscoveryTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantHeld(h, statecontroller.OutcomeDoNothing)
	})
}

func TestValidationFailedNVMECleanFailed(t *testing.T) {
	cause := machinemodel.FailureCauseNVMECleanFailed{Err: "nvme"}
	cleanup := machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: machinemodel.CleanupStateInit{}}

	for _, c := range []struct {
		name   string
		source machinemodel.FailureSource
		reset  bool
		want   machinemodel.ManagedHostState
	}{
		{"host-init failure returns to WaitingForDiscovery", vArea(machinemodel.StateMachineAreaHostInit), false,
			machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForDiscovery{}}},
		{"a started reset resumes the reset cleanup", machinemodel.FailureSourceScout{}, true,
			machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: cleanup.CleanupState, CleanupContext: machinemodel.CleanupContextReset}},
		{"otherwise the deprovision cleanup", machinemodel.FailureSourceScout{}, false,
			machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: cleanup.CleanupState, CleanupContext: machinemodel.CleanupContextDeprovision}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			h, state := vFailedHost(f, cause, c.source, 2)
			if c.reset {
				raw, err := machinemodel.Marshal(machinemodel.ResetRequest{RequestedAt: time.Now().UTC(), Initiator: "test", StartedAt: ptr(time.Now().UTC())})
				if err != nil {
					t.Fatal(err)
				}
				f.exec("UPDATE machines SET reset_requested = $1::jsonb WHERE id = $2", string(raw), h.host.String())
				if r := h.snapshot().HostSnapshot.Row.ResetRequested; r == nil || r.StartedAt == nil {
					t.Fatal("reset_requested did not load")
				}
			}
			// No cleanup since the failure: nothing (the reboot is not due).
			vVersionUnchanged(t, h, func() { f.run(h) })
			h.wantState(state)
			vWantHeld(h, statecontroller.OutcomeDoNothing)

			// The CleanupMachineCompleted RPC's setter.
			if err := machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID); err != nil {
				t.Fatal(err)
			}
			f.run(h)
			h.wantOutcome(statecontroller.OutcomeTransition)
			h.wantState(c.want)
			h.wantLastHistory(c.want)
			if !vFailureCleared(h) {
				t.Fatal("failure details were not cleared")
			}
		})
	}

	// A cleanup after the state was entered but before the recorded failure
	// time does not recover.
	t.Run("a cleanup older than the failure does not recover", func(t *testing.T) {
		f := newFixture(t)
		h, state := vFailedHost(f, cause, machinemodel.FailureSourceScout{}, 2)
		if err := machinedb.UpdateCleanupTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		later := state.Details
		later.FailedAt = time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
		vSetFailure(h, h.host.MachineID, later)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantHeld(h, statecontroller.OutcomeDoNothing)
	})
}

func TestValidationFailedMeasurements(t *testing.T) {
	waiting := machinemodel.MeasuringStateWaitingForMeasurements
	for _, c := range []struct {
		name    string
		cause   machinemodel.FailureCause
		source  machinemodel.FailureSource
		want    machinemodel.ManagedHostState
		wantErr string
	}{
		{"retired, main flow", machinemodel.FailureCauseMeasurementsRetired{Err: "e"}, vArea(machinemodel.StateMachineAreaMainFlow),
			machinemodel.ManagedHostStateMeasuring{MeasuringState: waiting}, ""},
		{"revoked, host init", machinemodel.FailureCauseMeasurementsRevoked{Err: "e"}, vArea(machinemodel.StateMachineAreaHostInit),
			machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateMeasuring{MeasuringState: waiting}}, ""},
		{"ca validation, assigned instance", machinemodel.FailureCauseMeasurementsCAValidationFailed{Err: "e"}, vArea(machinemodel.StateMachineAreaAssignedInstance),
			machinemodel.ManagedHostStatePostAssignedMeasuring{AttestationMode: machinemodel.AttestationModeMeasuredBoot{MeasuringState: waiting}}, ""},
		{"default area", machinemodel.FailureCauseMeasurementsRetired{Err: "e"}, vArea(machinemodel.StateMachineAreaDefault), nil,
			"Unimplemented StateMachineArea for FailureSource of  MeasurementsRetired, MeasurementsRevoked, MeasurementsCAValidationFailed"},
		{"scout source", machinemodel.FailureCauseMeasurementsRetired{Err: "e"}, machinemodel.FailureSourceScout{}, nil,
			"The source of MeasurementsRetired, MeasurementsRevoked, MeasurementsCAValidationFailed can only be StateMachine"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			h, state := vFailedHost(f, c.cause, c.source, 0)
			if c.wantErr != "" {
				vVersionUnchanged(t, h, func() { f.run(h) })
				h.wantState(state)
				vWantError(h, c.wantErr)
				return
			}
			f.run(h)
			h.wantOutcome(statecontroller.OutcomeTransition)
			h.wantState(c.want)
			h.wantLastHistory(c.want)
		})
	}

	t.Run("attestation_enabled is not ported", func(t *testing.T) {
		f := newFixture(t)
		f.site.AttestationEnabled = true
		h, state := vFailedHost(f, machinemodel.FailureCauseMeasurementsRetired{Err: "e"}, vArea(machinemodel.StateMachineAreaMainFlow), 0)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantNotPorted(t, h, "attestation_enabled")
	})
}

func TestValidationFailedSpdmAttestation(t *testing.T) {
	cause := machinemodel.FailureCauseSpdmAttestationFailed{Err: "e"}
	for _, c := range []struct {
		name   string
		source machinemodel.FailureSource
		want   machinemodel.ManagedHostState
	}{
		{"host init", vArea(machinemodel.StateMachineAreaHostInit),
			machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForDiscovery{}}},
		{"assigned instance", vArea(machinemodel.StateMachineAreaAssignedInstance),
			machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: machinemodel.CleanupStateInit{}, CleanupContext: machinemodel.CleanupContextDeprovision}},
		{"main flow", vArea(machinemodel.StateMachineAreaMainFlow), machinemodel.ManagedHostStateStartAssignmentCycle{}},
		{"scout source stays", machinemodel.FailureSourceScout{}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			h, state := vFailedHost(f, cause, c.source, 0)
			if c.want == nil {
				vVersionUnchanged(t, h, func() { f.run(h) })
				h.wantState(state)
				vWantHeld(h, statecontroller.OutcomeDoNothing)
				return
			}
			f.run(h)
			h.wantOutcome(statecontroller.OutcomeTransition)
			h.wantState(c.want)
			h.wantLastHistory(c.want)
		})
	}

	t.Run("spdm_enabled is not ported", func(t *testing.T) {
		f := newFixture(t)
		f.site.SpdmEnabled = true
		h, state := vFailedHost(f, cause, vArea(machinemodel.StateMachineAreaMainFlow), 0)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantNotPorted(t, h, "spdm_enabled")
	})
}

func TestValidationFailedMachineValidation(t *testing.T) {
	cause := machinemodel.FailureCauseMachineValidation{Err: "gpu test failed"}

	t.Run("stays until an on-demand validation is requested", func(t *testing.T) {
		f := newFixture(t)
		h, state := vFailedHost(f, cause, machinemodel.FailureSourceScout{}, 0)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantHeld(h, statecontroller.OutcomeDoNothing)
		if vFailureCleared(h) {
			t.Fatal("failure details were cleared without a request")
		}

		// The OnDemandMachineValidation RPC creates the run and sets the
		// request flag.
		id := vNewRun(h, machinedb.MachineValidationOnDemand)
		if err := machinedb.SetMachineValidationRequest(bg, f.pool, h.host.MachineID, true); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		want := vVal(machinemodel.MachineValidatingStateRebootHost{ValidationID: id})
		h.wantState(want)
		h.wantLastHistory(want)
		if !vFailureCleared(h) {
			t.Fatal("failure details were not cleared")
		}
	})

	// A request whose run is not an active OnDemand run keeps the request
	// for a retry and stays; the failure details are cleared in the same
	// transaction.
	t.Run("a request without an active on-demand run is retained", func(t *testing.T) {
		f := newFixture(t)
		h, state := vFailedHost(f, cause, machinemodel.FailureSourceScout{}, 0)
		id := vNewRun(h, machinedb.MachineValidationOnDemand)
		if applied, err := machinedb.MachineValidationMarkComplete(bg, f.pool, h.host.MachineID, id, machinedb.MachineValidationStateFailed); err != nil || !applied {
			t.Fatalf("mark complete: %v, %v", applied, err)
		}
		if err := machinedb.SetMachineValidationRequest(bg, f.pool, h.host.MachineID, true); err != nil {
			t.Fatal(err)
		}
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		vWantHeld(h, statecontroller.OutcomeDoNothing)
		if r := h.snapshot().HostSnapshot.Row.OnDemandMachineValidationRequest; r == nil || !*r {
			t.Fatalf("on_demand_machine_validation_request = %v, want true", r)
		}
		if !vFailureCleared(h) {
			t.Fatal("failure details were not cleared")
		}
	})
}

// A cause Core has no recovery for stays in Failed.
func TestValidationFailedOtherCauseStays(t *testing.T) {
	f := newFixture(t)
	h, state := vFailedHost(f, machinemodel.FailureCauseUnhandledState{Err: "x"}, machinemodel.FailureSourceStateMachine{}, 0)
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(state)
	vWantHeld(h, statecontroller.OutcomeDoNothing)
	if vFailureCleared(h) {
		t.Fatal("failure details were cleared")
	}
}

// The branches below call Redfish. With the unreachable BMC of a fake host
// the call fails; these record what the host does then.
func TestValidationRedfishBranchesWithUnreachableBMC(t *testing.T) {
	f := newFixture(t)
	f.site.Validation.MachineValidation.Enabled = true

	// BiosSetupFailed recovery: a failed BIOS check is "will retry".
	h, state := vFailedHost(f, machinemodel.FailureCauseBiosSetupFailed{Err: "bios"}, vArea(machinemodel.StateMachineAreaHostInit), 0)
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(state)
	t.Logf("Failed/BiosSetupFailed: %+v", h.outcome())

	// Discovery with retry_count 0 reboots at once; the reboot fails.
	h, state = vFailedHost(f, machinemodel.FailureCauseDiscovery{Err: "scout"}, machinemodel.FailureSourceScout{}, 0)
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(state)
	vWantError(h)
	t.Logf("Failed/Discovery retry 0: %+v", h.outcome())

	// MachineValidating before the reboot completed.
	h = f.newFakeHost(1, machinemodel.ManagedHostStateCreated{})
	id := vNewRun(h, machinedb.MachineValidationDiscovery)
	mv := vVal(machinemodel.MachineValidatingStateMachineValidating{Context: "Discovery", ID: id, Completed: 1, Total: 1, IsEnabled: true})
	h.setState(mv, time.Now())
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(mv)
	t.Logf("MachineValidating, not rebooted: %+v", h.outcome())

	// PrepareBootRepair: a failed lockdown status read is a wait.
	pr := vVal(machinemodel.MachineValidatingStatePrepareBootRepair{ValidationID: id})
	h.setState(pr, time.Now())
	vVersionUnchanged(t, h, func() { f.run(h) })
	h.wantState(pr)
	t.Logf("PrepareBootRepair: %+v", h.outcome())
}

// MachineValidating before the RebootCompleted RPC: the boot interface is
// resolved first. A zero-DPU host that has no boot NIC yet skips the boot
// config inspection and paces the reboot.
func TestValidationMachineValidatingBeforeReboot(t *testing.T) {
	setup := func(t *testing.T, nDpus int) (*fixture, *testHost, machinemodel.ManagedHostState) {
		f := newFixture(t)
		f.site.Validation.MachineValidation.Enabled = true
		h := f.newFakeHost(nDpus, machinemodel.ManagedHostStateCreated{})
		// Leave the host without a boot interface candidate: no primary
		// interface, and its interfaces on an underlay segment.
		f.exec("UPDATE machine_interfaces SET primary_interface = false WHERE machine_id = $1", h.host.String())
		f.exec("UPDATE network_segments SET network_segment_type = 'underlay' WHERE id IN (SELECT segment_id FROM machine_interfaces WHERE machine_id = $1)", h.host.String())
		snap := h.snapshot()
		if _, ok := snap.BootInterfaceMac(); ok {
			t.Fatal("the host still has a boot interface")
		}
		id := vNewRun(h, machinedb.MachineValidationDiscovery)
		state := vVal(machinemodel.MachineValidatingStateMachineValidating{Context: "Discovery", ID: id, Completed: 1, Total: 1, IsEnabled: true})
		h.setState(state, time.Now())
		return f, h, state
	}

	t.Run("zero-DPU host without a boot NIC paces the reboot", func(t *testing.T) {
		f, h, state := setup(t, 0)
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantState(state)
		h.wantOutcome(statecontroller.OutcomeWait, "Will attempt next reboot at ")
		t.Logf("wait reason: %s", h.outcome().Reason)

		// RebootCompleted RPC: the wait is over.
		if err := machinedb.UpdateRebootTime(bg, f.pool, h.host.MachineID); err != nil {
			t.Fatal(err)
		}
		vVersionUnchanged(t, h, func() { f.run(h) })
		h.wantOutcome(statecontroller.OutcomeDoNothing)
	})
}

// The pure decisions of boot interface resolution and boot config
// inspection (boot_interface.rs, handler.rs:6758, host_boot_config.rs:130).
// A host with DPUs and no boot interface cannot be loaded as a snapshot
// (managed_host::load_by_machine_ids rejects it), so the Missing arm is
// covered here.
func TestValidationBootInterfaceDecisions(t *testing.T) {
	hostID := newMachineID(t, machinemodel.MachineTypeHost)
	if _, _, err := validationRequireBootInterface(hostID, validationBootMissing, nil, "configuring boot"); err == nil ||
		!strings.Contains(err.Error(), "missing boot interface for host: "+hostID.String()) {
		t.Errorf("Missing: err = %v", err)
	}
	target, msg, err := validationRequireBootInterface(hostID, validationBootAwaitingNic, nil, "configuring boot")
	if err != nil || target != nil || msg != "Waiting for zero-DPU host "+hostID.String()+" to discover its boot NIC before configuring boot." {
		t.Errorf("AwaitingNic: %v, %q, %v", target, msg, err)
	}

	mac := func(b byte) machinemodel.MAC { return machinemodel.MAC{0x20, 0, 0, 0, 0, b} }
	pred := func(b byte, segment machinemodel.NetworkSegmentType, primary bool) machinedb.PredictedBootInterface {
		return machinedb.PredictedBootInterface{MacAddress: mac(b), ExpectedNetworkSegmentType: segment, PrimaryInterface: primary}
	}
	inband, underlay := machinemodel.NetworkSegmentTypeHostInband, machinemodel.NetworkSegmentTypeUnderlay
	for _, c := range []struct {
		name  string
		preds []machinedb.PredictedBootInterface
		want  byte
		ok    bool
	}{
		{"none", nil, 0, false},
		{"declared primary wins", []machinedb.PredictedBootInterface{pred(1, inband, false), pred(2, underlay, true)}, 2, true},
		{"sole non-underlay", []machinedb.PredictedBootInterface{pred(1, underlay, false), pred(2, inband, false)}, 2, true},
		{"two non-underlay are ambiguous", []machinedb.PredictedBootInterface{pred(1, inband, false), pred(2, inband, false)}, 0, false},
		{"only underlay", []machinedb.PredictedBootInterface{pred(1, underlay, false)}, 0, false},
	} {
		got, ok := validationPickBootPrediction(c.preds)
		if ok != c.ok || (ok && got.MacAddress != mac(c.want)) {
			t.Errorf("pick_boot_prediction %s = %v, %v", c.name, got.MacAddress, ok)
		}
	}

	yes, no := true, false
	for _, c := range []struct {
		in   validationBootConfigInspection
		want validationBootConfigDecision
	}{
		{validationBootConfigInspection{isBiosSetup: false, isBootOrderSetup: &yes}, validationDecisionConfigureBios},
		{validationBootConfigInspection{isBiosSetup: true, isBootOrderSetup: &no}, validationDecisionSetBootOrder},
		{validationBootConfigInspection{isBiosSetup: true, isBootOrderSetup: &yes}, validationDecisionComplete},
		{validationBootConfigInspection{isBiosSetup: true}, validationDecisionComplete},
	} {
		if got := validationDecideHostBootConfig(c.in); got != c.want {
			t.Errorf("decide_host_boot_config(%+v) = %v, want %v", c.in, got, c.want)
		}
	}
}
