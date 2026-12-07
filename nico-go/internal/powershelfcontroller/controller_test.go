package powershelfcontroller

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// These tests drive real controller iterations (the framework's processor,
// this package's IO and handler) against Postgres and reload the persisted
// row after each one. They mirror the scenarios of
// crates/power-shelf-controller/tests/integration.

// TestCreationToReadyWithoutComponentManager walks a shelf created the way
// machinecreator creates it to Ready on a site without a component manager
// (power_shelf_deletion.rs runs the same walk before deleting).
func TestCreationToReadyWithoutComponentManager(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{rack: "rack-" + randomHex(4), bmc: true})

	created := s.load()
	if created.ControllerState.Value != Initializing() {
		t.Fatalf("created in %+v", created.ControllerState.Value)
	}
	if created.BmcInfo == nil || created.BmcInfo.IP == nil || created.BmcInfo.IP.Addr != s.bmcIP ||
		created.BmcInfo.Mac == nil || nettype.MAC(*created.BmcInfo.Mac) != s.bmcMac {
		t.Fatalf("bmc_info of the loaded shelf: %+v", created.BmcInfo)
	}
	if created.BmcMacAddress == nil || *created.BmcMacAddress != s.bmcMac || created.Status != nil ||
		*created.Config.Capacity != 100 || created.RackID == nil {
		t.Fatalf("loaded shelf: %+v", created)
	}

	version := created.ControllerState.Version
	for _, want := range []ControllerState{FetchingData(), Configuring(), Ready()} {
		shelf := s.expectState(want)
		s.expectOutcome(statecontroller.OutcomeTransition)
		if got := shelf.ControllerState.Version.VersionNr(); got != version.VersionNr()+1 {
			t.Fatalf("state version after entering %s is %d, want %d", want.State, got, version.VersionNr()+1)
		}
		version = shelf.ControllerState.Version
	}
	want := []string{`{"state":"fetchingdata"}`, `{"state":"configuring"}`, `{"state":"ready"}`}
	if got := s.history(); !reflect.DeepEqual(got, want) {
		t.Fatalf("state history %v, want %v", got, want)
	}

	// Ready without a component manager: the power state poll is skipped,
	// the shelf idles and its status is untouched.
	shelf := s.expectState(Ready())
	s.expectOutcome(statecontroller.OutcomeDoNothing)
	if shelf.ControllerState.Version != version || shelf.Status != nil {
		t.Fatalf("idle Ready changed the shelf: version %v, status %+v", shelf.ControllerState.Version, shelf.Status)
	}
	if n := scalar[int](f, "SELECT count(*) FROM power_shelves WHERE id = $1 AND status IS NULL", s.id.String()); n != 1 {
		t.Fatal("idle Ready wrote power_shelves.status")
	}
	if got := s.history(); len(got) != 3 {
		t.Fatalf("idle Ready added state history: %v", got)
	}
}

// TestListObjectsIncludesDeletedShelves: list_objects passes
// DeletedFilter::Include.
func TestListObjectsIncludesDeletedShelves(t *testing.T) {
	f := newFixture(t)
	live, deleted := f.newShelf(shelfSpec{}), f.newShelf(shelfSpec{})
	deleted.markDeleted()
	ids, err := (&IO{}).ListObjects(bg, f.pool)
	if err != nil {
		t.Fatal(err)
	}
	found := map[explorermodel.PowerShelfID]bool{}
	for _, id := range ids {
		found[id] = true
	}
	if !found[live.id] || !found[deleted.id] {
		t.Fatalf("ListObjects misses a shelf: live %v, deleted %v", found[live.id], found[deleted.id])
	}
}

// TestDeletion is test_power_shelf_deletion_with_state_controller
// (power_shelf_deletion.rs): a Ready shelf marked as deleted goes to
// Deleting and its row is removed.
func TestDeletion(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready(), bmc: true})
	s.requestMaintenance("operator", PowerOn(), "2026-05-13T12:00:00Z")
	s.markDeleted()

	// Deletion takes precedence over the pending maintenance request.
	s.expectState(Deleting())
	s.run()
	if shelf := s.load(); shelf != nil {
		t.Fatalf("the shelf still exists in %+v", shelf.ControllerState.Value)
	}
	// The shelf's cm_actions cascade with the row.
	if n := scalar[int](f, "SELECT count(*) FROM cm_actions WHERE power_shelf_id = $1", s.id.String()); n != 0 {
		t.Fatalf("%d cm_actions left", n)
	}
}

// TestErrorState is error_state.rs.
func TestErrorState(t *testing.T) {
	f := newFixture(t)
	const cause = "test error cause"

	t.Run("without a request the shelf holds in Error", func(t *testing.T) {
		s := f.newShelf(shelfSpec{state: ErrorState(cause)})
		before := s.load().ControllerState.Version
		shelf := s.expectState(ErrorState(cause))
		s.expectOutcome(statecontroller.OutcomeDoNothing)
		if shelf.ControllerState.Version != before {
			t.Fatal("the state version changed")
		}
	})

	for _, operation := range []MaintenanceOperation{PowerOn(), PowerOff(true)} {
		t.Run("a "+operation.Operation+" request transitions to Maintenance", func(t *testing.T) {
			s := f.newShelf(shelfSpec{state: ErrorState(cause)})
			actionID := s.requestMaintenance("operator (TICKET-1)", operation, "2026-05-13T12:00:00.123456789Z")
			s.run()
			state := s.load().ControllerState.Value
			if state.State != StateMaintenance || state.Operation != operation || state.Request == nil {
				t.Fatalf("state %+v", state)
			}
			request := state.Request
			if request.Initiator != "operator (TICKET-1)" || request.Operation != operation || request.ActionID == nil || *request.ActionID != actionID ||
				formatChronoTime(request.RequestedAt) != "2026-05-13T12:00:00.123456789Z" {
				t.Fatalf("admitted request %+v", request)
			}
			// The request stays pending until the operation finishes.
			if s.load().MaintenanceRequested == nil {
				t.Fatal("the pending request was cleared on admission")
			}
		})
	}

	t.Run("deletion takes precedence over maintenance", func(t *testing.T) {
		s := f.newShelf(shelfSpec{state: ErrorState(cause)})
		s.requestMaintenance("operator", PowerOn(), "2026-05-13T12:00:00Z")
		s.markDeleted()
		s.expectState(Deleting())
	})
}

// TestMaintenanceWithoutComponentManager: with component_manager None,
// invoke_power_operation finishes the request with an Error.
func TestMaintenanceWithoutComponentManager(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		operation MaintenanceOperation
		label     string
	}{{PowerOn(), "PowerOn"}, {PowerOff(false), "PowerOff"}} {
		s := f.newShelf(shelfSpec{state: Ready(), rack: "rack-1", bmc: true})
		// requested_at as chrono writes it: the admission compares the
		// stored request JSON with the re-serialized one.
		actionID := s.requestMaintenance("operator", c.operation, "2026-05-13T12:00:00.500Z")

		s.run()
		if state := s.load().ControllerState.Value; state.State != StateMaintenance || state.Operation != c.operation {
			t.Fatalf("%s: state after admission %+v", c.label, state)
		}

		cause := fmt.Sprintf("PowerShelf %s maintenance (%s): component manager not configured", s.id, c.label)
		shelf := s.expectState(ErrorState(cause))
		if shelf.MaintenanceRequested != nil {
			t.Fatalf("%s: the completed request is still pending: %+v", c.label, shelf.MaintenanceRequested)
		}
		if n := scalar[int](f, "SELECT count(*) FROM cm_actions WHERE id = $1::uuid AND completed_at IS NOT NULL", actionID); n != 1 {
			t.Fatalf("%s: the action was not completed", c.label)
		}

		// Error holds until a new request arrives.
		s.expectState(ErrorState(cause))
		s.expectOutcome(statecontroller.OutcomeDoNothing)
	}
}

// TestMaintenanceKeepsReplacementRequest: only the completed request is
// cleared; a replacement published while the operation ran stays pending
// and is admitted from Error.
func TestMaintenanceKeepsReplacementRequest(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready(), rack: "rack-1", bmc: true})
	first := s.requestMaintenance("operator", PowerOn(), "2026-05-13T12:00:00Z")
	s.run() // Ready -> Maintenance
	second := s.requestMaintenance("operator", PowerOff(true), "2026-05-13T12:05:00Z")

	s.run() // Maintenance -> Error
	shelf := s.load()
	if shelf.ControllerState.Value.State != StateError {
		t.Fatalf("state %+v, outcome %v", shelf.ControllerState.Value, shelf.ControllerStateOutcome)
	}
	if shelf.MaintenanceRequested == nil || shelf.MaintenanceRequested.Operation != PowerOff(true) ||
		shelf.MaintenanceRequested.ActionID == nil || *shelf.MaintenanceRequested.ActionID != second {
		t.Fatalf("the replacement request is not pending: %+v", shelf.MaintenanceRequested)
	}
	if n := scalar[int](f, "SELECT count(*) FROM cm_actions WHERE id = $1::uuid AND completed_at IS NOT NULL", first); n != 1 {
		t.Fatal("the first action was not completed")
	}
	if n := scalar[int](f, "SELECT count(*) FROM cm_actions WHERE id = $1::uuid AND completed_at IS NULL", second); n != 1 {
		t.Fatal("the replacement action is not open")
	}

	s.run() // Error -> Maintenance with the replacement
	state := s.load().ControllerState.Value
	if state.State != StateMaintenance || state.Operation != PowerOff(true) || state.Request == nil || *state.Request.ActionID != second {
		t.Fatalf("state %+v", state)
	}
}

// TestMaintenanceWithoutOriginalRequest: a Maintenance state saved without
// its request (older saved states) finishes without touching the pending
// request.
func TestMaintenanceWithoutOriginalRequest(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Maintenance(PowerOn(), nil)})
	s.requestMaintenance("operator", PowerOn(), "2026-05-13T12:00:00Z")
	shelf := s.expectState(ErrorState(fmt.Sprintf("PowerShelf %s maintenance (PowerOn): component manager not configured", s.id)))
	if shelf.MaintenanceRequested == nil {
		t.Fatal("the pending request was cleared")
	}
}

// TestMaintenanceWithComponentManager covers the branches behind a
// configured component manager, through the package's interface
// (maintenance.rs scenarios).
func TestMaintenanceWithComponentManager(t *testing.T) {
	newManagedFixture := func(t *testing.T) (*fixture, *fakePowerShelfManager) {
		f := newFixture(t)
		manager := &fakePowerShelfManager{}
		f.services.ComponentManager = fakeComponentManager{shelf: manager}
		return f, manager
	}
	setCredentials := func(f *fixture, s *testShelf) {
		key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: s.bmcMac}}
		if err := f.store.SetCredentials(bg, key, secrets.NewCredentials("root", "pmc-password")); err != nil {
			t.Fatal(err)
		}
	}
	admitted := func(s *testShelf, operation MaintenanceOperation) {
		s.requestMaintenance("operator", operation, "2026-05-13T12:00:00Z")
		s.run()
		if state := s.load().ControllerState.Value; state.State != StateMaintenance {
			t.Fatalf("state after admission %+v", state)
		}
	}

	t.Run("success returns to Ready and clears the request", func(t *testing.T) {
		f, manager := newManagedFixture(t)
		s := f.newShelf(shelfSpec{state: Ready(), rack: "rack-1", bmc: true})
		setCredentials(f, s)
		manager.controlResult = []PowerShelfComponentResult{{PmcMac: s.bmcMac, Success: true}}
		admitted(s, PowerOff(true))
		shelf := s.expectState(Ready())
		if shelf.MaintenanceRequested != nil {
			t.Fatalf("the request is still pending: %+v", shelf.MaintenanceRequested)
		}
		if !reflect.DeepEqual(manager.controlCalls, []PowerAction{PowerActionGracefulShutdown}) {
			t.Fatalf("power control calls %v", manager.controlCalls)
		}
		endpoint := manager.endpoints[0]
		if endpoint.PmcIP != s.bmcIP || endpoint.PmcMac != s.bmcMac || endpoint.PmcVendor != PowerShelfVendorLiteon ||
			endpoint.PmcCredentials.Username != "root" || endpoint.PmcCredentials.Password != "pmc-password" {
			t.Fatalf("endpoint %+v", endpoint)
		}
	})

	for _, c := range []struct {
		name    string
		spec    shelfSpec
		creds   bool
		prepare func(*fakePowerShelfManager)
		cause   func(*testShelf) string
		calls   int
	}{
		{
			name:  "no rack association",
			spec:  shelfSpec{bmc: true},
			creds: true,
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): power shelf has no rack association", s.id)
			},
		},
		{
			name:  "no BMC MAC",
			spec:  shelfSpec{rack: "rack-1", noBmcMac: true},
			creds: true,
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): power shelf %s has no BMC MAC address recorded", s.id, s.id)
			},
		},
		{
			name:  "no BMC IP",
			spec:  shelfSpec{rack: "rack-1"},
			creds: true,
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): no BMC IP found for power shelf %s (bmc_mac %s)", s.id, s.id, s.bmcMac)
			},
		},
		{
			name: "no per-device credentials",
			spec: shelfSpec{rack: "rack-1", bmc: true},
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): no per-device BMC credentials configured for %s; the device must be (re)ingested", s.id, s.bmcMac)
			},
		},
		{
			name:  "backend reports failure",
			spec:  shelfSpec{rack: "rack-1", bmc: true},
			creds: true,
			prepare: func(m *fakePowerShelfManager) {
				m.controlResult = []PowerShelfComponentResult{{Error: ptr("pmc said no")}}
			},
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): power control failed: pmc said no", s.id)
			},
			calls: 1,
		},
		{
			name:    "backend reports failure without a message",
			spec:    shelfSpec{rack: "rack-1", bmc: true},
			creds:   true,
			prepare: func(m *fakePowerShelfManager) { m.controlResult = []PowerShelfComponentResult{{}} },
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): power control failed: power control failed", s.id)
			},
			calls: 1,
		},
		{
			name:  "backend returns no result",
			spec:  shelfSpec{rack: "rack-1", bmc: true},
			creds: true,
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): power control failed: component manager returned no result", s.id)
			},
			calls: 1,
		},
		{
			name:    "transport error",
			spec:    shelfSpec{rack: "rack-1", bmc: true},
			creds:   true,
			prepare: func(m *fakePowerShelfManager) { m.controlErr = errors.New("rms unavailable") },
			cause: func(s *testShelf) string {
				return fmt.Sprintf("PowerShelf %s maintenance (PowerOn): power control failed: rms unavailable", s.id)
			},
			calls: 1,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, manager := newManagedFixture(t)
			if c.prepare != nil {
				c.prepare(manager)
			}
			spec := c.spec
			spec.state = Ready()
			s := f.newShelf(spec)
			if c.creds {
				setCredentials(f, s)
			}
			admitted(s, PowerOn())
			shelf := s.expectState(ErrorState(c.cause(s)))
			if shelf.MaintenanceRequested != nil {
				t.Fatal("the failed request is still pending")
			}
			if len(manager.controlCalls) != c.calls {
				t.Fatalf("%d power control calls, want %d", len(manager.controlCalls), c.calls)
			}
		})
	}
}

// TestReadyPollsPowerState is
// ready_persists_observations_and_preserves_them_after_failed_polls
// (ready.rs), through the package's component manager interface.
func TestReadyPollsPowerState(t *testing.T) {
	f := newFixture(t)
	manager := &fakePowerShelfManager{}
	f.services.ComponentManager = fakeComponentManager{shelf: manager}
	s := f.newShelf(shelfSpec{state: Ready(), rack: "rack-1", bmc: true})
	key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: s.bmcMac}}
	if err := f.store.SetCredentials(bg, key, secrets.NewCredentials("root", "pmc-password")); err != nil {
		t.Fatal(err)
	}

	// A first observation creates the status from the shelf's config name.
	on := PowerStateOn
	manager.stateResult = []ComponentPowerStateResult{{MacAddress: s.bmcMac, PowerState: &on}}
	shelf := s.expectState(Ready())
	s.expectOutcome(statecontroller.OutcomeDoNothing)
	if shelf.Status == nil || shelf.Status.PowerState != "on" || shelf.Status.ShelfName != shelf.Config.Name || shelf.Status.HealthStatus != "" {
		t.Fatalf("status after the first observation: %+v", shelf.Status)
	}

	// An existing status keeps its name and health.
	f.exec("UPDATE power_shelves SET status = $1 WHERE id = $2",
		`{"shelf_name":"retained shelf name","power_state":"on","health_status":"retained health"}`, s.id.String())
	for _, c := range []struct {
		scenario string
		result   []ComponentPowerStateResult
		err      error
		want     string
	}{
		{"observed off", []ComponentPowerStateResult{{PowerState: ptr(PowerStateOff)}}, nil, "off"},
		{"unchanged", []ComponentPowerStateResult{{PowerState: ptr(PowerStateOff)}}, nil, "off"},
		{"explicit unknown", []ComponentPowerStateResult{{PowerState: ptr(PowerStateUnknown)}}, nil, "unknown"},
		{"powering on", []ComponentPowerStateResult{{PowerState: ptr(PowerStatePoweringOn)}}, nil, "poweringon"},
		{"backend error result keeps the last observation", []ComponentPowerStateResult{{Err: ptr("rms failed")}}, nil, "poweringon"},
		{"no power state keeps the last observation", []ComponentPowerStateResult{{}}, nil, "poweringon"},
		{"no result keeps the last observation", nil, nil, "poweringon"},
		{"transport error keeps the last observation", nil, errors.New("unavailable"), "poweringon"},
	} {
		manager.stateResult, manager.stateErr = c.result, c.err
		calls := manager.stateCalls
		shelf := s.expectState(Ready())
		s.expectOutcome(statecontroller.OutcomeDoNothing)
		if manager.stateCalls != calls+1 {
			t.Fatalf("%s: the backend was not polled", c.scenario)
		}
		if shelf.Status == nil || shelf.Status.PowerState != c.want || shelf.Status.ShelfName != "retained shelf name" || shelf.Status.HealthStatus != "retained health" {
			t.Fatalf("%s: status %+v, want power_state %s", c.scenario, shelf.Status, c.want)
		}
	}

	// Without a rack or credentials the backend is not called.
	for name, spec := range map[string]shelfSpec{
		"no rack":        {state: Ready(), bmc: true},
		"no credentials": {state: Ready(), rack: "rack-1", bmc: true},
	} {
		calls := manager.stateCalls
		other := f.newShelf(spec)
		shelf := other.expectState(Ready())
		other.expectOutcome(statecontroller.OutcomeDoNothing)
		if manager.stateCalls != calls || shelf.Status != nil {
			t.Fatalf("%s: polled %d times, status %+v", name, manager.stateCalls-calls, shelf.Status)
		}
	}
}

// TestReprovisioning is reprovisioning.rs plus the remaining branches of
// the Ready reprovisioning admission and of handle_reprovisioning.
func TestReprovisioning(t *testing.T) {
	const requestedAt = "2026-05-13T12:00:00Z"
	firmwareStatus := func(s *testShelf, status string) {
		s.f.exec("UPDATE power_shelves SET firmware_upgrade_status = $1 WHERE id = $2", status, s.id.String())
	}
	waiting := ReProvisioning(ReProvisioningWaitingForRackFirmwareUpgrade)

	t.Run("flag disabled: Ready clears the request", func(t *testing.T) {
		f := newFixture(t)
		s := f.newShelf(shelfSpec{state: Ready()})
		s.requestReprovisioning("rack-controller", requestedAt, "[]")
		shelf := s.expectState(Ready())
		s.expectOutcome(statecontroller.OutcomeDoNothing)
		if shelf.ReprovisioningRequested != nil {
			t.Fatal("the request was not cleared")
		}
	})

	enabled := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.config.RackFirmwareReprovisioningEnabled = true
		return f
	}

	t.Run("flag enabled: unknown initiator goes to Error", func(t *testing.T) {
		f := enabled(t)
		s := f.newShelf(shelfSpec{state: Ready()})
		s.requestReprovisioning("operator", requestedAt, "[]")
		shelf := s.expectState(ErrorState("unknown initiator for power shelf reprovisioning request: operator"))
		if shelf.ReprovisioningRequested != nil {
			t.Fatal("the request was not cleared")
		}
	})

	t.Run("flag enabled: no power-shelf-relevant activity clears the request", func(t *testing.T) {
		f := enabled(t)
		s := f.newShelf(shelfSpec{state: Ready()})
		s.requestReprovisioning("rack-controller", requestedAt, `["ConfigureNmxCluster"]`)
		shelf := s.expectState(Ready())
		s.expectOutcome(statecontroller.OutcomeDoNothing)
		if shelf.ReprovisioningRequested != nil {
			t.Fatal("the request was not cleared")
		}
	})

	t.Run("flag enabled: waits for the rack firmware upgrade and completes to Ready", func(t *testing.T) {
		f := enabled(t)
		s := f.newShelf(shelfSpec{state: Ready()})
		s.requestReprovisioning("rack-controller", requestedAt, `[{"FirmwareUpgrade":{"firmware_version":"v1","components":[],"force_update":false}}]`)
		shelf := s.expectState(waiting)
		if shelf.ReprovisioningRequested == nil {
			t.Fatal("entering ReProvisioning cleared the request")
		}

		s.expectState(waiting)
		s.expectWait("waiting for power shelf firmware upgrade status")

		// A status of an earlier cycle.
		firmwareStatus(s, `{"task_id":"t0","status":"completed","started_at":"2026-05-13T11:00:00Z","ended_at":"2026-05-13T11:30:00Z"}`)
		s.expectState(waiting)
		s.expectWait("waiting for current rack firmware cycle")

		firmwareStatus(s, `{"task_id":"t1","status":"inprogress","started_at":"2026-05-13T12:01:00Z","ended_at":null}`)
		s.expectState(waiting)
		s.expectWait("waiting for power shelf firmware completion")

		firmwareStatus(s, `{"task_id":"t1","status":"completed","started_at":"2026-05-13T12:01:00Z","ended_at":"2026-05-13T12:10:00Z"}`)
		shelf = s.expectState(Ready())
		if shelf.ReprovisioningRequested != nil {
			t.Fatal("completion did not clear the request")
		}
	})

	t.Run("a failed upgrade goes to Error with its cause", func(t *testing.T) {
		f := enabled(t)
		s := f.newShelf(shelfSpec{state: waiting})
		s.requestReprovisioning("rack-controller", requestedAt, "[]")
		firmwareStatus(s, `{"task_id":"t1","status":{"failed":{"cause":"pmc flash failed"}},"started_at":"2026-05-13T12:01:00Z","ended_at":"2026-05-13T12:10:00Z"}`)
		shelf := s.expectState(ErrorState("pmc flash failed"))
		if shelf.ReprovisioningRequested != nil {
			t.Fatal("failure did not clear the request")
		}
	})

	t.Run("a rack in Error aborts to Ready", func(t *testing.T) {
		f := enabled(t)
		rack := "rack-" + randomHex(6)
		f.exec("INSERT INTO racks (id, controller_state) VALUES ($1, $2)", rack, `{"state":"error","cause":"rack failed"}`)
		s := f.newShelf(shelfSpec{state: waiting, rack: rack})
		s.requestReprovisioning("rack-controller", requestedAt, "[]")
		shelf := s.expectState(Ready())
		if shelf.ReprovisioningRequested != nil {
			t.Fatal("the abort did not clear the request")
		}
	})

	t.Run("a rack that is not in Error does not abort", func(t *testing.T) {
		f := enabled(t)
		rack := "rack-" + randomHex(6)
		f.exec("INSERT INTO racks (id, controller_state) VALUES ($1, $2)", rack, `{"state":"ready"}`)
		s := f.newShelf(shelfSpec{state: waiting, rack: rack})
		s.requestReprovisioning("rack-controller", requestedAt, "[]")
		s.expectState(waiting)
		s.expectWait("waiting for power shelf firmware upgrade status")
	})
}

// TestBmcRotationForceWithoutBmc: an operator force-converge request on a
// shelf with no addressable BMC enters RotatingBmc, is cleared without
// action, and the shelf returns to Ready (bmc_rotation.rs: the forced
// request on an unaddressable power shelf).
func TestBmcRotationForceWithoutBmc(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready()})
	// power_shelf::set_bmc_credential_rotation_requested
	f.exec("UPDATE power_shelves SET bmc_credential_rotation_requested = true WHERE id = $1", s.id.String())

	// The force request wins although bmc_rotation_enabled is false.
	s.expectState(RotatingBmc(0))
	shelf := s.expectState(Ready())
	if shelf.BmcCredentialRotationRequested {
		t.Fatal("the force request was not cleared")
	}
	// Nothing re-enters rotation afterwards.
	s.expectState(Ready())
	s.expectOutcome(statecontroller.OutcomeDoNothing)
}

// TestBmcRotationWithBmcIsNotPorted: with an addressable BMC the rotation
// engine would run; the port stops with the explicit error and records no
// site-explorer suppression.
func TestBmcRotationWithBmcIsNotPorted(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready(), bmc: true})
	f.exec("UPDATE power_shelves SET bmc_credential_rotation_requested = true WHERE id = $1", s.id.String())

	s.expectState(RotatingBmc(0))
	shelf := s.expectState(RotatingBmc(0))
	s.expectError("failed to advance state: not ported to nico-go: rotating_bmc.rs::rotate_power_shelf_bmc (carbide_credential_rotation::rotate_bmc, the BMC credential rotation engine, is not ported; the power shelf has an addressable BMC)")
	if !shelf.BmcCredentialRotationRequested {
		t.Fatal("the force request was cleared although nothing rotated")
	}
	if n := scalar[int](f, "SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr", s.bmcMac.String()); n != 0 {
		t.Fatalf("%d suppressions were recorded", n)
	}
}

// TestPassiveBmcRotationGate: should_enter_bmc_rotation's passive gate
// (bmc_rotation.rs: the site flag and the lagging-device gate).
func TestPassiveBmcRotationGate(t *testing.T) {
	// The site-wide BMC target and each shelf's device row, as the
	// rotation bookkeeping keeps them.
	stage := func(f *fixture, target int) {
		f.exec(`INSERT INTO sitewide_credential_rotation (credential_type, target_version) VALUES ('bmc', $1)
			ON CONFLICT (credential_type) DO UPDATE SET target_version = EXCLUDED.target_version`, target)
	}
	device := func(f *fixture, s *testShelf, current int, quarantined bool) {
		var until any
		if quarantined {
			until = time.Now().Add(time.Hour)
		}
		f.exec(`INSERT INTO device_credential_rotation (device_mac, credential_type, current_version, rotate_quarantined_until)
			VALUES ($1::macaddr, 'bmc', $2, $3)`, s.bmcMac.String(), current, until)
	}
	newGateFixture := func(t *testing.T, enabled bool) *fixture {
		f := newFixture(t)
		f.services.BmcRotationEnabled = enabled
		f.services.BmcRotationGate = NewRotationGate(0, machinedb.CredentialRotationTypeBmc)
		return f
	}

	t.Run("site flag off: a lagging PMC stays in Ready", func(t *testing.T) {
		f := newGateFixture(t, false)
		stage(f, 3)
		s := f.newShelf(shelfSpec{state: Ready(), bmc: true})
		device(f, s, 1, false)
		s.expectState(Ready())
		s.expectOutcome(statecontroller.OutcomeDoNothing)
	})

	t.Run("site flag on", func(t *testing.T) {
		f := newGateFixture(t, true)
		stage(f, 3)

		lagging := f.newShelf(shelfSpec{state: Ready(), bmc: true})
		device(f, lagging, 1, false)
		lagging.expectState(RotatingBmc(0))

		converged := f.newShelf(shelfSpec{state: Ready(), bmc: true})
		device(f, converged, 3, false)
		converged.expectState(Ready())
		converged.expectOutcome(statecontroller.OutcomeDoNothing)

		quarantined := f.newShelf(shelfSpec{state: Ready(), bmc: true})
		device(f, quarantined, 1, true)
		quarantined.expectState(Ready())

		// No rotation row: not under management.
		unmanaged := f.newShelf(shelfSpec{state: Ready(), bmc: true})
		unmanaged.expectState(Ready())

		// No addressable BMC: never selected by the passive gate.
		unaddressable := f.newShelf(shelfSpec{state: Ready()})
		unaddressable.expectState(Ready())
		unaddressable.expectOutcome(statecontroller.OutcomeDoNothing)
	})
}

// TestSiteExplorerPauseGate: gate_before_credential_change and
// resume_after_credential_change (credential-rotation
// site_explorer_pause.rs).
func TestSiteExplorerPauseGate(t *testing.T) {
	f := newFixture(t)
	source := exploredb.SourceBmcCredentialRotation
	if proceed, err := gateBeforeCredentialChange(bg, f.pool, nil, source); err != nil || !proceed {
		t.Fatalf("empty scope: %v, %v", proceed, err)
	}

	macs := []nettype.MAC{randomMAC(), randomMAC()}
	if proceed, err := gateBeforeCredentialChange(bg, f.pool, macs, source); err != nil || proceed {
		t.Fatalf("unacknowledged: %v, %v", proceed, err)
	}
	if n := scalar[int](f, "SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = ANY($1::macaddr[]) AND subsystem = 'site_explorer' AND source = 'bmc_credential_rotation' AND reason = 'site explorer pause'",
		"{"+macs[0].String()+","+macs[1].String()+"}"); n != 2 {
		t.Fatalf("%d suppressions recorded, want 2", n)
	}

	// One of two acknowledged: still waiting.
	if _, err := exploredb.SuppressionAcknowledge(bg, f.pool, macs[0], exploredb.SubsystemSiteExplorer); err != nil {
		t.Fatal(err)
	}
	if proceed, err := gateBeforeCredentialChange(bg, f.pool, macs, source); err != nil || proceed {
		t.Fatalf("partly acknowledged: %v, %v", proceed, err)
	}
	// The unacknowledged one outlives the pause budget: proceed anyway.
	f.exec("UPDATE bmc_suppressions SET requested_at = now() - interval '301 seconds' WHERE bmc_mac_address = $1::macaddr", macs[1].String())
	if proceed, err := gateBeforeCredentialChange(bg, f.pool, macs, source); err != nil || !proceed {
		t.Fatalf("budget exceeded: %v, %v", proceed, err)
	}
	f.exec("UPDATE bmc_suppressions SET requested_at = now() WHERE bmc_mac_address = $1::macaddr", macs[1].String())
	if _, err := exploredb.SuppressionAcknowledge(bg, f.pool, macs[1], exploredb.SubsystemSiteExplorer); err != nil {
		t.Fatal(err)
	}
	if proceed, err := gateBeforeCredentialChange(bg, f.pool, macs, source); err != nil || !proceed {
		t.Fatalf("all acknowledged: %v, %v", proceed, err)
	}

	tx, err := f.pool.BeginTx(bg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resumeAfterCredentialChange(bg, tx, macs, source); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](f, "SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = ANY($1::macaddr[])",
		"{"+macs[0].String()+","+macs[1].String()+"}"); n != 0 {
		t.Fatalf("%d suppressions left after resume", n)
	}
}

// TestDecommissioning walks decommissioning from the Ready request to
// Decommissioned, with the factory reset step stopping at what it needs.
func TestDecommissioning(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready(), bmc: true})
	key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: s.bmcMac}}
	if err := f.store.SetCredentials(bg, key, secrets.NewCredentials("root", "pmc-password")); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO sitewide_credential_rotation (credential_type, target_version) VALUES ('bmc', 0)
		ON CONFLICT (credential_type) DO NOTHING`)
	f.exec(`INSERT INTO device_credential_rotation (device_mac, credential_type, current_version) VALUES ($1::macaddr, 'bmc', 0)`, s.bmcMac.String())
	// power_shelf::set_decommission_requested
	f.exec("UPDATE power_shelves SET decommission_requested = TRUE WHERE id = $1", s.id.String())

	shelf := s.expectState(Decommissioning(DecommissioningSuppressingSiteExplorer))
	if shelf.DecommissionRequested {
		t.Fatal("the decommission request was not cleared")
	}

	// The Site Explorer suppression is recorded and awaited.
	s.expectState(Decommissioning(DecommissioningSuppressingSiteExplorer))
	s.expectWait("waiting for Site Explorer suppression acknowledgement")
	reason := scalar[string](f, "SELECT reason FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr AND subsystem = 'site_explorer' AND source = 'decommissioning'", s.bmcMac.String())
	if reason != fmt.Sprintf("power shelf %s is being decommissioned", s.id) {
		t.Fatalf("suppression reason %q", reason)
	}
	if _, err := exploredb.SuppressionAcknowledge(bg, f.pool, s.bmcMac, exploredb.SubsystemSiteExplorer); err != nil {
		t.Fatal(err)
	}
	s.expectState(Decommissioning(DecommissioningSuppressingBmcDhcp))

	// The DHCP suppression is recorded and the DHCP server is signalled.
	f.exec("UPDATE machine_interfaces_deletion SET last_deletion = now() - interval '1 hour' WHERE id = 1")
	s.expectState(Decommissioning(DecommissioningFactoryResetBmc))
	reason = scalar[string](f, "SELECT reason FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr AND subsystem = 'dhcp' AND source = 'decommissioning'", s.bmcMac.String())
	if reason != fmt.Sprintf("power shelf %s is being decommissioned; suppressing BMC DHCP", s.id) {
		t.Fatalf("dhcp suppression reason %q", reason)
	}
	if fresh := scalar[bool](f, "SELECT last_deletion > now() - interval '1 minute' FROM machine_interfaces_deletion WHERE id = 1"); !fresh {
		t.Fatal("the DHCP invalidation was not recorded")
	}

	// The factory reset needs the BMC's explored endpoint ...
	s.expectState(Decommissioning(DecommissioningFactoryResetBmc))
	s.expectError(fmt.Sprintf("state for object %s can not be advanced. missing data: explored endpoint of the BMC", s.id))
	// ... and then a reachable BMC: the test's Redfish pool points at a
	// closed port, so the step fails and the shelf stays.
	if err := exploredb.Insert(bg, f.pool, s.bmcIP, &explorermodel.EndpointExplorationReport{EndpointType: explorermodel.EndpointTypeBmc}, false); err != nil {
		t.Fatal(err)
	}
	s.expectState(Decommissioning(DecommissioningFactoryResetBmc))
	if o := s.expectOutcome(statecontroller.OutcomeError); strings.Contains(o.Err, "missing data") || strings.Contains(o.Err, "not ported") {
		t.Fatalf("factory reset against a closed port failed with %q", o.Err)
	}

	// After the reset: wait for the DHCP suppression acknowledgement.
	s.park(Decommissioning(DecommissioningWaitingForBmcDhcpAcknowledgement))
	s.expectState(Decommissioning(DecommissioningWaitingForBmcDhcpAcknowledgement))
	s.expectWait("waiting for BMC DHCP suppression acknowledgement")
	if _, err := exploredb.SuppressionAcknowledge(bg, f.pool, s.bmcMac, exploredb.SubsystemDhcp); err != nil {
		t.Fatal(err)
	}
	s.expectState(Decommissioning(DecommissioningDeletingManagedCredentials))

	// The per-device credentials and the rotation row are deleted.
	s.expectState(Decommissioning(DecommissioningDecommissioned))
	if creds, err := f.store.GetCredentials(bg, key); err != nil || creds != nil {
		t.Fatalf("the per-device credentials remain: %v, %v", creds, err)
	}
	if n := scalar[int](f, "SELECT count(*) FROM device_credential_rotation WHERE device_mac = $1::macaddr", s.bmcMac.String()); n != 0 {
		t.Fatal("the device rotation row remains")
	}

	// Decommissioned is terminal.
	s.expectState(Decommissioning(DecommissioningDecommissioned))
	s.expectOutcome(statecontroller.OutcomeDoNothing)
}

// TestDecommissioningMissingData: the steps' MissingData errors.
func TestDecommissioningMissingData(t *testing.T) {
	f := newFixture(t)

	noMac := f.newShelf(shelfSpec{state: Decommissioning(DecommissioningSuppressingSiteExplorer), noBmcMac: true})
	noMac.expectState(Decommissioning(DecommissioningSuppressingSiteExplorer))
	noMac.expectError(fmt.Sprintf("state for object %s can not be advanced. missing data: bmc_mac", noMac.id))

	// bmc_mac_address stands in when there is no Bmc interface.
	macOnly := f.newShelf(shelfSpec{state: Decommissioning(DecommissioningSuppressingSiteExplorer)})
	macOnly.expectState(Decommissioning(DecommissioningSuppressingSiteExplorer))
	macOnly.expectWait("waiting for Site Explorer suppression acknowledgement")

	noBmc := f.newShelf(shelfSpec{state: Decommissioning(DecommissioningFactoryResetBmc)})
	noBmc.expectState(Decommissioning(DecommissioningFactoryResetBmc))
	noBmc.expectError(fmt.Sprintf("state for object %s can not be advanced. missing data: addressable_bmc", noBmc.id))
}

// TestFactoryResetWithoutBmcPoolIsNotPorted: a controller built without a
// Redfish pool reports the explicit error.
func TestFactoryResetWithoutBmcPoolIsNotPorted(t *testing.T) {
	f := newFixture(t)
	f.services.BMC = nil
	s := f.newShelf(shelfSpec{state: Decommissioning(DecommissioningFactoryResetBmc), bmc: true})
	s.expectState(Decommissioning(DecommissioningFactoryResetBmc))
	s.expectError("failed to advance state: not ported to nico-go: context.rs::connect_bmc (Services.BMC is nil: no Redfish client pool was given to the power shelf controller)")
}

// TestHealthHistory is test_power_shelf_health_history_records_and_deduplicates
// (health.rs): every iteration queues the aggregate health; unchanged
// observations are deduplicated, a changed one adds a record.
func TestHealthHistory(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready()})
	count := func() int {
		return scalar[int](f, "SELECT count(*) FROM power_shelf_health_history WHERE object_id = $1", s.id.String())
	}
	setHealth := func(report string) {
		f.exec("UPDATE power_shelves SET health_reports = $1 WHERE id = $2", `{"replace":null,"merges":{"external-monitor":`+report+`}}`, s.id.String())
	}

	setHealth(`{"source":"external-monitor","observed_at":"2026-05-13T12:00:00Z","successes":[],"alerts":[{"id":"PsuFault","message":"psu 2 failed","classifications":["PreventAllocations"]}]}`)
	s.run()
	if got := count(); got != 1 {
		t.Fatalf("%d records after the first iteration, want 1", got)
	}
	health := scalar[string](f, "SELECT health::text FROM power_shelf_health_history WHERE object_id = $1 ORDER BY id DESC LIMIT 1", s.id.String())
	if !strings.Contains(health, `"power-shelf-aggregate-health"`) || !strings.Contains(health, `"PsuFault"`) {
		t.Fatalf("recorded health %s", health)
	}

	s.run()
	if got := count(); got != 1 {
		t.Fatalf("%d records after an unchanged iteration, want 1", got)
	}

	setHealth(`{"source":"external-monitor","observed_at":"2026-05-13T12:05:00Z","successes":[],"alerts":[]}`)
	s.run()
	if got := count(); got != 2 {
		t.Fatalf("%d records after the health changed, want 2", got)
	}

	// A replace source is recorded as it is.
	f.exec("UPDATE power_shelves SET health_reports = $1 WHERE id = $2",
		`{"replace":{"source":"override.sre","observed_at":"2026-05-13T12:06:00Z","successes":[],"alerts":[{"id":"Maintenance","message":"sre","classifications":[]}]},"merges":{}}`, s.id.String())
	s.run()
	health = scalar[string](f, "SELECT health::text FROM power_shelf_health_history WHERE object_id = $1 ORDER BY id DESC LIMIT 1", s.id.String())
	if count() != 3 || !strings.Contains(health, `"override.sre"`) {
		t.Fatalf("%d records, newest %s", count(), health)
	}

	// The record is also written on an iteration that transitions.
	other := f.newShelf(shelfSpec{})
	other.expectState(FetchingData())
	if n := scalar[int](f, "SELECT count(*) FROM power_shelf_health_history WHERE object_id = $1", other.id.String()); n != 1 {
		t.Fatalf("%d records for a transitioning shelf, want 1", n)
	}
}

// TestTryUpdateControllerState: try_update_controller_state's optimistic
// version check and maintenance admission condition.
func TestTryUpdateControllerState(t *testing.T) {
	f := newFixture(t)
	s := f.newShelf(shelfSpec{state: Ready()})
	update := func(expected configversion.ConfigVersion, state ControllerState) bool {
		tx, err := f.pool.BeginTx(bg, nil)
		if err != nil {
			t.Fatal(err)
		}
		applied, err := TryUpdateControllerState(bg, tx, s.id, expected, expected.Increment(), state)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return applied
	}
	current := s.load().ControllerState.Version

	if update(current.Increment(), Configuring()) {
		t.Fatal("a stale expected version was applied")
	}
	if got := s.load().ControllerState; got.Value != Ready() || got.Version != current {
		t.Fatalf("the stale update changed the shelf: %+v", got)
	}

	// Admitting a maintenance request that is no longer the pending one is
	// not applied.
	s.requestMaintenance("operator", PowerOn(), "2026-05-13T12:00:00Z")
	pending := s.load().MaintenanceRequested
	stale := *pending
	stale.Initiator = "someone else"
	if update(current, Maintenance(PowerOn(), &stale)) {
		t.Fatal("a replaced maintenance request was admitted")
	}
	if !update(current, Maintenance(PowerOn(), pending)) {
		t.Fatal("the pending maintenance request was not admitted")
	}
	got := s.load().ControllerState
	if got.Value.State != StateMaintenance || got.Version.VersionNr() != current.VersionNr()+1 {
		t.Fatalf("after admission: %+v", got)
	}
}
