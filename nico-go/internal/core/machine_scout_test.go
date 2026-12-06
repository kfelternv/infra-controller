package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// ForgeAgentControl, RebootCompleted, CleanupMachineCompleted and
// DiscoveryCompleted tests. Machines are created with machinedb.Create and
// random ids; interfaces use MACs 02:5C:xx and the segment
// "scout-test-underlay".

func scoutTestID(t *testing.T, ty machinemodel.MachineType) machinemodel.MachineID {
	t.Helper()
	var hash [32]byte
	_, _ = rand.Read(hash[:])
	return machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, hash, ty)
}

func scoutTestMAC() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("02:5C:%02X:%02X:%02X:%02X", b[0], b[1], b[2], b[3])
}

func scoutTestExec(t *testing.T, s *Server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func scoutTestScalar[T any](t *testing.T, s *Server, query string, args ...any) T {
	t.Helper()
	var v T
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

// scoutTestSegment returns the underlay segment these tests hang their
// interfaces on, creating it on first use.
func scoutTestSegment(t *testing.T, s *Server) string {
	t.Helper()
	const name = "scout-test-underlay"
	if n := scoutTestScalar[int](t, s, "SELECT count(*) FROM network_segments WHERE name = $1", name); n == 0 {
		scoutTestExec(t, s, "INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'underlay')",
			name, configversion.Initial())
	}
	return scoutTestScalar[string](t, s, "SELECT id::text FROM network_segments WHERE name = $1", name)
}

func scoutTestInterface(t *testing.T, s *Server, machine machinemodel.MachineID, attachedDpu any) {
	t.Helper()
	mac := scoutTestMAC()
	scoutTestExec(t, s, `INSERT INTO machine_interfaces
		(machine_id, attached_dpu_machine_id, segment_id, mac_address, primary_interface, hostname, association_type)
		VALUES ($1, $2, $3::uuid, $4::macaddr, true, $5, 'Machine')`,
		machine.String(), attachedDpu, scoutTestSegment(t, s), mac, "scout-"+strings.ToLower(strings.ReplaceAll(mac, ":", "")))
}

// scoutTestMachine creates a machine of the given kind in state, the way
// Core's machine creator does, with one interface.
func scoutTestMachine(t *testing.T, s *Server, ty machinemodel.MachineType, state machinemodel.ManagedHostState) machinemodel.MachineID {
	t.Helper()
	id := scoutTestID(t, ty)
	if _, err := machinedb.Create(context.Background(), s.db, nil, id, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	if ty != machinemodel.MachineTypeDpu {
		scoutTestInterface(t, s, id, nil)
	}
	return id
}

// scoutTestManagedHost creates a host and one DPU in state, wired as site
// explorer does: the host's interface is attached to the DPU.
func scoutTestManagedHost(t *testing.T, s *Server, state machinemodel.ManagedHostState) (host machinemodel.MachineID, dpu machinemodel.DpuMachineID) {
	t.Helper()
	ctx := context.Background()
	host = scoutTestID(t, machinemodel.MachineTypeHost)
	dpuID := scoutTestID(t, machinemodel.MachineTypeDpu)
	for _, id := range []machinemodel.MachineID{host, dpuID} {
		if _, err := machinedb.Create(ctx, s.db, nil, id, state, nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatal(err)
		}
	}
	scoutTestInterface(t, s, host, dpuID.String())
	scoutTestInterface(t, s, dpuID, dpuID.String())
	return host, machinemodel.DpuMachineID{MachineID: dpuID}
}

func scoutTestSetState(t *testing.T, s *Server, id machinemodel.MachineID, state machinemodel.ManagedHostState) {
	t.Helper()
	raw, err := machinemodel.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestExec(t, s, "UPDATE machines SET controller_state = $2::jsonb WHERE id = $1", id.String(), string(raw))
}

// scoutTestRow reads a machines row back as its JSON object.
func scoutTestRow(t *testing.T, s *Server, id machinemodel.MachineID) map[string]any {
	t.Helper()
	raw := scoutTestScalar[[]byte](t, s, "SELECT to_jsonb(m) FROM machines m WHERE id = $1", id.String())
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	return row
}

// scoutTestChanged names the columns that differ between two reads of a
// row, leaving out `updated`, which a trigger sets on every update.
func scoutTestChanged(before, after map[string]any) []string {
	out := []string{}
	for k, v := range after {
		if k != "updated" && !reflect.DeepEqual(before[k], v) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func scoutTestWantChanged(t *testing.T, what string, before, after map[string]any, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := scoutTestChanged(before, after); !reflect.DeepEqual(got, want) {
		t.Errorf("%s: changed columns = %v, want %v", what, got, want)
	}
}

func scoutTestQueued(t *testing.T, s *Server, id machinemodel.MachineID) int {
	t.Helper()
	return scoutTestScalar[int](t, s, "SELECT count(*) FROM machine_state_controller_queued_objects WHERE object_id = $1", id.String())
}

func scoutTestPbID(id machinemodel.MachineID) *pb.MachineId { return &pb.MachineId{Id: id.String()} }

func scoutTestActionName(resp *pb.ForgeAgentControlResponse) string {
	switch resp.GetAction().(type) {
	case *pb.ForgeAgentControlResponse_Noop_:
		return "NOOP"
	case *pb.ForgeAgentControlResponse_Reset_:
		return "RESET"
	case *pb.ForgeAgentControlResponse_Discovery_:
		return "DISCOVERY"
	case *pb.ForgeAgentControlResponse_Retry_:
		return "RETRY"
	case *pb.ForgeAgentControlResponse_Measure_:
		return "MEASURE"
	case *pb.ForgeAgentControlResponse_MachineValidation_:
		return "MACHINE_VALIDATION"
	case *pb.ForgeAgentControlResponse_FirmwareUpgrade_:
		return "FIRMWARE_UPGRADE"
	}
	return fmt.Sprintf("%T", resp.GetAction())
}

// scoutTestWantAction checks that the typed action and the legacy action
// both are want.
func scoutTestWantAction(t *testing.T, what string, resp *pb.ForgeAgentControlResponse, want string) {
	t.Helper()
	if got, legacy := scoutTestActionName(resp), resp.GetLegacyAction().String(); got != want || legacy != want {
		t.Errorf("%s: action = %s, legacy action = %s, want %s", what, got, legacy, want)
	}
}

func scoutTestControl(s *Server, id machinemodel.MachineID) (*pb.ForgeAgentControlResponse, error) {
	// The request machine-a-tron sends (machine_utils.rs).
	return s.ForgeAgentControl(context.Background(), &pb.ForgeAgentControlRequest{MachineId: scoutTestPbID(id)})
}

func scoutTestFailed(id machinemodel.MachineID, cause machinemodel.FailureCause, source machinemodel.FailureSource) machinemodel.ManagedHostState {
	return machinemodel.ManagedHostStateFailed{
		Details:   machinemodel.FailureDetails{Cause: cause, FailedAt: time.Now().UTC().Truncate(time.Microsecond), Source: source},
		MachineID: id,
	}
}

var (
	scoutTestHostInit            = machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateInit{}}
	scoutTestWaitingForDiscovery = machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateWaitingForDiscovery{}}
	scoutTestHostCleanup         = machinemodel.ManagedHostStateWaitingForCleanup{
		CleanupState: machinemodel.CleanupStateHostCleanup{}, CleanupContext: machinemodel.CleanupContextDeprovision,
	}
	scoutTestUpdatingInventory = machinemodel.ManagedHostStateBomValidating{BomValidatingState: machinemodel.BomValidatingUpdatingInventory{}}
)

const scoutTestNicFirmwareUpdating = `{"state":"nicfirmwareupdating","operation":{"phase":{"UpdatingFirmware":{"target_index":0}}}}`

func TestScoutForgeAgentControlHostActions(t *testing.T) {
	s := newTestServer(t)
	host, predicted := machinemodel.MachineTypeHost, machinemodel.MachineTypePredictedHost
	for _, c := range []struct {
		name  string
		ty    machinemodel.MachineType
		state func(id machinemodel.MachineID) machinemodel.ManagedHostState
		// setup is SQL run on the machine row ($1 is its id) after creation.
		setup string
		want  string
	}{
		{name: "host init", ty: host, state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostInit }, want: "RETRY"},
		{name: "waiting for discovery before initial cleanup", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestWaitingForDiscovery }, want: "RETRY"},
		{name: "waiting for discovery after initial cleanup", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestWaitingForDiscovery },
			setup: "UPDATE machines SET last_cleanup_time = '2020-01-01T00:00:00Z' WHERE id = $1", want: "DISCOVERY"},
		{name: "predicted host waiting for discovery", ty: predicted,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestWaitingForDiscovery }, want: "DISCOVERY"},
		{name: "host init in another substate", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateHostInit{MachineState: machinemodel.MachineStateDiscovered{}}
			}, want: "NOOP"},
		{name: "failed discovery", ty: host,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseDiscovery{Err: "x"}, machinemodel.FailureSourceScout{})
			}, want: "DISCOVERY"},
		{name: "failed for another cause", ty: host,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseReprovisioning{Err: "x"}, machinemodel.FailureSourceStateMachine{})
			}, want: "NOOP"},
		{name: "waiting for measurements", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateMeasuring{MeasuringState: machinemodel.MeasuringStateWaitingForMeasurements}
			}, want: "MEASURE"},
		{name: "measurements pending bundle", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateMeasuring{MeasuringState: machinemodel.MeasuringStatePendingBundle}
			}, want: "NOOP"},
		{name: "host cleanup never cleaned", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup }, want: "RESET"},
		{name: "host cleanup cleaned before entering the state", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			setup: "UPDATE machines SET last_cleanup_time = '2020-01-01T00:00:00Z' WHERE id = $1", want: "RESET"},
		{name: "host cleanup cleaned after entering the state", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			setup: "UPDATE machines SET last_cleanup_time = now() + interval '1 hour' WHERE id = $1", want: "NOOP"},
		{name: "cleanup in another substate", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: machinemodel.CleanupStateInit{}, CleanupContext: machinemodel.CleanupContextDeprovision}
			}, want: "NOOP"},
		{name: "failed nvme clean never cleaned", ty: host,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseNVMECleanFailed{Err: "x"}, machinemodel.FailureSourceScout{})
			}, want: "RESET"},
		{name: "failed nvme clean cleaned since", ty: host,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseNVMECleanFailed{Err: "x"}, machinemodel.FailureSourceScout{})
			},
			setup: "UPDATE machines SET last_cleanup_time = now() + interval '1 hour' WHERE id = $1", want: "NOOP"},
		{name: "updating inventory never discovered", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestUpdatingInventory }, want: "DISCOVERY"},
		{name: "updating inventory discovered before the state", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestUpdatingInventory },
			setup: "UPDATE machines SET last_discovery_time = '2020-01-01T00:00:00Z' WHERE id = $1", want: "DISCOVERY"},
		{name: "updating inventory discovered since", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestUpdatingInventory },
			setup: "UPDATE machines SET last_discovery_time = now() + interval '1 hour' WHERE id = $1", want: "NOOP"},
		{name: "bom validating in another substate", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateBomValidating{BomValidatingState: machinemodel.BomValidatingMatchingSku{}}
			}, want: "NOOP"},
		{name: "ready", ty: host, state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
			return machinemodel.ManagedHostStateReady{}
		}, want: "NOOP"},
		{name: "validation disabled", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateValidation{ValidationState: machinemodel.ValidationStateMachineValidation{
					MachineValidation: machinemodel.MachineValidatingStateMachineValidating{
						Context: "Discovery", ID: machinemodel.MachineValidationID(newUUID()), Total: 1, IsEnabled: false,
					},
				}}
			}, want: "NOOP"},
		// SuperNIC states: Noop while ewethers/SVPC is off, as in Core.
		{name: "waiting for dpa with svpc off", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateWaitingForDpaToBeReady{}}
			}, want: "NOOP"},
		{name: "rotating nic lockdown with svpc off", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateRotatingNicLockdown{}
			}, want: "NOOP"},
		{name: "wait for supernic lockdown with svpc off", ty: host,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateDecommissioning{DecommissioningState: machinemodel.DecommissioningStateDeconfiguringHost{
					DeconfiguringState: machinemodel.DeconfiguringHostStateWaitForSuperNicLockdown{},
				}}
			}, want: "NOOP"},
	} {
		id := scoutTestID(t, c.ty)
		if _, err := machinedb.Create(context.Background(), s.db, nil, id, c.state(id), nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.setup != "" {
			scoutTestExec(t, s, c.setup, id.String())
		}
		before := scoutTestRow(t, s, id)
		resp, err := scoutTestControl(s, id)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		scoutTestWantAction(t, c.name, resp, c.want)
		if resp.Data != nil {
			t.Errorf("%s: data = %v, want none", c.name, resp.Data)
		}
		after := scoutTestRow(t, s, id)
		scoutTestWantChanged(t, c.name, before, after, "last_scout_contact_time")
		if after["last_scout_contact_time"] == nil {
			t.Errorf("%s: last_scout_contact_time was not set", c.name)
		}
		if n := scoutTestQueued(t, s, id); n != 0 {
			t.Errorf("%s: machine was enqueued", c.name)
		}
	}
}

func TestScoutForgeAgentControlSuperNicUnported(t *testing.T) {
	base := newTestServer(t)
	cfg := base.cfg
	cfg.EwethersEnabled, cfg.Scout.SvpcEnabled = true, true
	s := New(base.db, cfg)

	id := scoutTestMachine(t, s, machinemodel.MachineTypeHost,
		machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateWaitingForDpaToBeReady{}})
	before := scoutTestRow(t, s, id)
	_, err := scoutTestControl(s, id)
	wantStatus(t, err, codes.Unimplemented,
		"ForgeAgentControl: SuperNIC (DPA) commands for a host in state Assigned/WaitingForDpaToBeReady (svpc::process_scout_req) are not ported")
	// Core commits the contact time before it builds the commands.
	scoutTestWantChanged(t, "svpc on", before, scoutTestRow(t, s, id), "last_scout_contact_time")

	// One of the two switches alone keeps Core's Noop.
	cfg.Scout.SvpcEnabled = false
	resp, err := scoutTestControl(New(base.db, cfg), id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "ewethers only", resp, "NOOP")
}

func TestScoutForgeAgentControlNicFirmware(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	id := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})
	other := scoutTestID(t, machinemodel.MachineTypeHost)
	scoutTestExec(t, s, "UPDATE machines SET controller_state = $2::jsonb WHERE id = $1", id.String(), scoutTestNicFirmwareUpdating)
	before := scoutTestRow(t, s, id)
	req := &pb.ForgeAgentControlRequest{MachineId: scoutTestPbID(id)}

	const denied = "NIC firmware actions require the authenticated host identity"
	_, err := s.ForgeAgentControl(ctx, req)
	wantStatus(t, err, codes.PermissionDenied, denied)
	_, err = s.ForgeAgentControl(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: other.String()}), req)
	wantStatus(t, err, codes.PermissionDenied, denied)
	_, err = s.ForgeAgentControl(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: "fm100"}), req)
	wantStatus(t, err, codes.PermissionDenied, "invalid authenticated machine identity: the machine ID has an invalid length of 5")
	_, err = s.ForgeAgentControl(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: id.String()}), req)
	wantStatus(t, err, codes.Unimplemented,
		"ForgeAgentControl: NIC firmware operation delivery for a host in NicFirmwareUpdating (nic_firmware_operation::control_action) is not ported")
	// Every one of these rolled the contact write back.
	scoutTestWantChanged(t, "nic firmware", before, scoutTestRow(t, s, id))
}

func TestScoutForgeAgentControlMachineValidation(t *testing.T) {
	s := newTestServer(t)
	validating := func(runID string) machinemodel.ManagedHostState {
		return machinemodel.ManagedHostStateValidation{ValidationState: machinemodel.ValidationStateMachineValidation{
			MachineValidation: machinemodel.MachineValidatingStateMachineValidating{
				Context: "Discovery", ID: machinemodel.MachineValidationID(runID), Completed: 1, Total: 3, IsEnabled: true,
			},
		}}
	}
	runRow := func(runID string) map[string]any {
		raw := scoutTestScalar[[]byte](t, s, "SELECT to_jsonb(v) FROM machine_validation v WHERE id = $1::uuid", runID)
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	pairs := func(resp *pb.ForgeAgentControlResponse) [][2]string {
		var out [][2]string
		for _, p := range resp.GetData().GetPair() {
			out = append(out, [2]string{p.Key, p.Value})
		}
		return out
	}

	// A started run with a filter is dispatched and moved to InProgress.
	runID := newUUID()
	id := scoutTestMachine(t, s, machinemodel.MachineTypeHost, validating(runID))
	scoutTestExec(t, s, `INSERT INTO machine_validation (id, machine_id, name, filter, context, state)
		VALUES ($1::uuid, $2, 'run', $3::jsonb, 'Discovery', 'Started')`, runID, id.String(),
		`{"tags":["smoke"],"allowed_tests":["a","b"],"run_unverfied_tests":true,"contexts":["Discovery"]}`)
	beforeRun, before := runRow(runID), scoutTestRow(t, s, id)
	resp, err := scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "started run", resp, "MACHINE_VALIDATION")
	mv := resp.GetMachineValidation()
	if !mv.GetIsEnabled() || mv.GetContext() != "Discovery" || mv.GetValidationId().GetValue() != runID {
		t.Errorf("machine validation = %v", mv)
	}
	f := mv.GetFilter()
	if !reflect.DeepEqual(f.GetTags(), []string{"smoke"}) || !reflect.DeepEqual(f.GetAllowedTests(), []string{"a", "b"}) ||
		f.RunUnverfiedTests == nil || !*f.RunUnverfiedTests || !reflect.DeepEqual(f.GetContexts().GetItems(), []string{"Discovery"}) {
		t.Errorf("filter = %v", f)
	}
	if got, want := pairs(resp), [][2]string{
		{"Context", "Discovery"}, {"ValidationId", runID}, {"IsEnabled", "true"},
		{"MachineValidationFilter", `{"tags":["smoke"],"allowed_tests":["a","b"],"run_unverfied_tests":true,"contexts":["Discovery"]}`},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("legacy pairs = %v, want %v", got, want)
	}
	afterRun := runRow(runID)
	if afterRun["state"] != "InProgress" {
		t.Errorf("run state = %v, want InProgress", afterRun["state"])
	}
	afterRun["state"] = beforeRun["state"]
	if !reflect.DeepEqual(beforeRun, afterRun) {
		t.Errorf("run row changed beyond its state: %v -> %v", beforeRun, afterRun)
	}
	scoutTestWantChanged(t, "started run", before, scoutTestRow(t, s, id), "last_scout_contact_time")

	// A second poll finds it InProgress and dispatches it again.
	resp, err = scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "in progress run", resp, "MACHINE_VALIDATION")

	// A run without a filter gets the default one.
	runID = newUUID()
	id = scoutTestMachine(t, s, machinemodel.MachineTypeHost, validating(runID))
	scoutTestExec(t, s, `INSERT INTO machine_validation (id, machine_id, name, state) VALUES ($1::uuid, $2, 'run', 'InProgress')`, runID, id.String())
	resp, err = scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "run without filter", resp, "MACHINE_VALIDATION")
	f = resp.GetMachineValidation().GetFilter()
	if f == nil || len(f.Tags) != 0 || len(f.AllowedTests) != 0 || f.RunUnverfiedTests != nil || f.Contexts != nil {
		t.Errorf("default filter = %v", f)
	}
	if got := pairs(resp); len(got) != 4 || got[3] != [2]string{"MachineValidationFilter", `{"tags":[],"allowed_tests":[],"run_unverfied_tests":null,"contexts":null}`} {
		t.Errorf("legacy pairs = %v", got)
	}

	// A finished run, an ended run and a missing run are not dispatched and
	// stay as they are.
	for name, insert := range map[string]string{
		"finished run": `INSERT INTO machine_validation (id, machine_id, name, state, end_time) VALUES ($1::uuid, $2, 'run', 'Success', now())`,
		"ended run":    `INSERT INTO machine_validation (id, machine_id, name, state, end_time) VALUES ($1::uuid, $2, 'run', 'InProgress', now())`,
		"failed run":   `INSERT INTO machine_validation (id, machine_id, name, state) VALUES ($1::uuid, $2, 'run', 'Failed')`,
		"missing run":  "",
	} {
		runID = newUUID()
		id = scoutTestMachine(t, s, machinemodel.MachineTypeHost, validating(runID))
		if insert != "" {
			scoutTestExec(t, s, insert, runID, id.String())
			beforeRun = runRow(runID)
		}
		before = scoutTestRow(t, s, id)
		resp, err = scoutTestControl(s, id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		scoutTestWantAction(t, name, resp, "NOOP")
		if resp.Data != nil {
			t.Errorf("%s: data = %v", name, resp.Data)
		}
		if insert != "" && !reflect.DeepEqual(beforeRun, runRow(runID)) {
			t.Errorf("%s: run row changed", name)
		}
		scoutTestWantChanged(t, name, before, scoutTestRow(t, s, id), "last_scout_contact_time")
	}
}

func TestScoutForgeAgentControlDpuActions(t *testing.T) {
	s := newTestServer(t)
	host, dpu := scoutTestManagedHost(t, s, machinemodel.ManagedHostStateReady{})
	stranger := machinemodel.DpuMachineID{MachineID: scoutTestID(t, machinemodel.MachineTypeDpu)}

	dpuInit := func(id machinemodel.DpuMachineID, st machinemodel.DpuInitState) machinemodel.ManagedHostState {
		return machinemodel.ManagedHostStateDPUInit{DpuStates: machinemodel.DpuInitStates{States: map[machinemodel.DpuMachineID]machinemodel.DpuInitState{id: st}}}
	}
	reprovision := func(id machinemodel.DpuMachineID, st machinemodel.ReprovisionState) machinemodel.DpuReprovisionStates {
		return machinemodel.DpuReprovisionStates{States: map[machinemodel.DpuMachineID]machinemodel.ReprovisionState{id: st}}
	}
	missing := "DPU " + dpu.String() + " is missing from host snapshot"

	for _, c := range []struct {
		name    string
		state   machinemodel.ManagedHostState
		want    string
		wantErr string
	}{
		{name: "dpu init", state: dpuInit(dpu, machinemodel.DpuInitStateInit{}), want: "DISCOVERY"},
		{name: "dpu init dpf waiting for ready", state: dpuInit(dpu, machinemodel.DpuInitStateDpfStates{State: machinemodel.DpfStateWaitingForReady{}}), want: "DISCOVERY"},
		{name: "dpu init dpf provisioning", state: dpuInit(dpu, machinemodel.DpuInitStateDpfStates{State: machinemodel.DpfStateProvisioning{}}), want: "NOOP"},
		{name: "dpu init waiting for network config", state: dpuInit(dpu, machinemodel.DpuInitStateWaitingForNetworkConfig{}), want: "NOOP"},
		{name: "dpu init without this dpu", state: dpuInit(stranger, machinemodel.DpuInitStateInit{}), wantErr: missing},
		{name: "reprovision buffer time", state: machinemodel.ManagedHostStateDPUReprovision{DpuStates: reprovision(dpu, machinemodel.ReprovisionStateBufferTime{})}, want: "RETRY"},
		{name: "reprovision waiting for network install",
			state: machinemodel.ManagedHostStateDPUReprovision{DpuStates: reprovision(dpu, machinemodel.ReprovisionStateWaitingForNetworkInstall{})}, want: "DISCOVERY"},
		{name: "reprovision dpf waiting for ready",
			state: machinemodel.ManagedHostStateDPUReprovision{DpuStates: reprovision(dpu, machinemodel.ReprovisionStateDpfStates{Substate: machinemodel.DpfStateWaitingForReady{}})},
			want:  "DISCOVERY"},
		{name: "reprovision power down", state: machinemodel.ManagedHostStateDPUReprovision{DpuStates: reprovision(dpu, machinemodel.ReprovisionStatePowerDown{})}, want: "NOOP"},
		{name: "reprovision without this dpu",
			state: machinemodel.ManagedHostStateDPUReprovision{DpuStates: reprovision(stranger, machinemodel.ReprovisionStateBufferTime{})}, wantErr: missing},
		{name: "assigned reprovision buffer time",
			state: machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateDPUReprovision{DpuStates: reprovision(dpu, machinemodel.ReprovisionStateBufferTime{})}},
			want:  "RETRY"},
		{name: "assigned reprovision waiting for network install",
			state: machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateDPUReprovision{
				DpuStates: reprovision(dpu, machinemodel.ReprovisionStateWaitingForNetworkInstall{}),
			}},
			want: "DISCOVERY"},
		{name: "assigned reprovision without this dpu",
			state: machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateDPUReprovision{
				DpuStates: reprovision(stranger, machinemodel.ReprovisionStateBufferTime{}),
			}},
			wantErr: missing},
		{name: "ready", state: machinemodel.ManagedHostStateReady{}, want: "NOOP"},
		// States that mean something for a host caller are Noop for a DPU.
		{name: "host init", state: scoutTestHostInit, want: "NOOP"},
		{name: "host waiting for discovery", state: scoutTestWaitingForDiscovery, want: "NOOP"},
	} {
		// The DPU's action comes from its host's state.
		scoutTestSetState(t, s, host, c.state)
		beforeHost, beforeDpu := scoutTestRow(t, s, host), scoutTestRow(t, s, dpu.MachineID)
		resp, err := scoutTestControl(s, dpu.MachineID)
		if c.wantErr != "" {
			wantStatus(t, err, codes.Internal, c.wantErr)
		} else if err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else {
			scoutTestWantAction(t, c.name, resp, c.want)
			if resp.Data != nil {
				t.Errorf("%s: data = %v, want none", c.name, resp.Data)
			}
		}
		// A DPU poll writes nothing: no scout contact time on either row.
		scoutTestWantChanged(t, c.name+" (host row)", beforeHost, scoutTestRow(t, s, host))
		scoutTestWantChanged(t, c.name+" (dpu row)", beforeDpu, scoutTestRow(t, s, dpu.MachineID))
	}

	// The DPU's own state is not what decides: only the host row was changed
	// above, and the DPU row still says Ready.
	scoutTestSetState(t, s, host, dpuInit(dpu, machinemodel.DpuInitStateInit{}))
	resp, err := scoutTestControl(s, dpu.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "host state decides", resp, "DISCOVERY")

	// A DPU no host interface is attached to has no host state.
	orphan := scoutTestMachine(t, s, machinemodel.MachineTypeDpu, dpuInit(dpu, machinemodel.DpuInitStateInit{}))
	_, err = scoutTestControl(s, orphan)
	wantStatus(t, err, codes.NotFound, "machine not found: "+orphan.String())
	// An unknown DPU.
	_, err = scoutTestControl(s, stranger.MachineID)
	wantStatus(t, err, codes.NotFound, "machine not found: "+stranger.String())
}

func TestScoutForgeAgentControlErrors(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	_, err := s.ForgeAgentControl(ctx, &pb.ForgeAgentControlRequest{})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	for _, ty := range []machinemodel.MachineType{machinemodel.MachineTypeHost, machinemodel.MachineTypePredictedHost} {
		unknown := scoutTestID(t, ty)
		_, err = scoutTestControl(s, unknown)
		wantStatus(t, err, codes.NotFound, "machine not found: "+unknown.String())
	}
}

// scoutTestFirmwareState is HostReprovision/WaitingForScoutUpgrade, or the
// same under Assigned.
func scoutTestFirmwareState(assigned bool, waiting machinemodel.HostReprovisionStateWaitingForScoutUpgrade) machinemodel.ManagedHostState {
	if assigned {
		return machinemodel.ManagedHostStateAssigned{InstanceState: machinemodel.InstanceStateHostReprovision{ReprovisionState: waiting}}
	}
	return machinemodel.ManagedHostStateHostReprovision{ReprovisionState: waiting, RetryCount: 2}
}

func scoutTestWaiting(t *testing.T, s *Server, id machinemodel.MachineID) (machinemodel.HostReprovisionStateWaitingForScoutUpgrade, *machinemodel.Machine) {
	t.Helper()
	machine, err := machinedb.FindOne(context.Background(), s.db, id, machinedb.MachineSearchConfig{})
	if err != nil || machine == nil {
		t.Fatalf("machine %s: %v", id, err)
	}
	var reprovision machinemodel.HostReprovisionState
	switch st := machine.State.Value.(type) {
	case machinemodel.ManagedHostStateHostReprovision:
		if st.RetryCount != 2 {
			t.Errorf("retry count = %d, want 2", st.RetryCount)
		}
		reprovision = st.ReprovisionState
	case machinemodel.ManagedHostStateAssigned:
		reprovision = st.InstanceState.(machinemodel.InstanceStateHostReprovision).ReprovisionState
	}
	waiting, ok := reprovision.(machinemodel.HostReprovisionStateWaitingForScoutUpgrade)
	if !ok {
		t.Fatalf("state = %#v", machine.State.Value)
	}
	return waiting, machine
}

func TestScoutForgeAgentControlFirmwareUpgrade(t *testing.T) {
	s := newTestServer(t)
	const taskJSON = `{"upgrade_task_id":"task-1","component_type":"bmc","target_version":"2.0","script":{"url":"http://x/s.sh","sha256":"aa"},"execution_timeout_seconds":600,"artifact_download_timeout_seconds":60,"file_artifacts":[{"url":"http://x/fw.bin","sha256":"bb"}],"ignored":1}`
	// What serde writes back for the legacy field: declared fields only.
	const legacyJSON = `{"upgrade_task_id":"task-1","component_type":"bmc","target_version":"2.0","script":{"url":"http://x/s.sh","sha256":"aa"},"execution_timeout_seconds":600,"artifact_download_timeout_seconds":60,"file_artifacts":[{"url":"http://x/fw.bin","sha256":"bb"}]}`
	now := time.Now().UTC().Truncate(time.Microsecond)
	waitingAt := func(startedAt time.Time, task string) machinemodel.HostReprovisionStateWaitingForScoutUpgrade {
		return machinemodel.HostReprovisionStateWaitingForScoutUpgrade{
			UpgradeTaskID: "task-1", FirmwareType: machinemodel.FirmwareComponentTypeFromName("bmc"), FinalVersion: "2.0",
			StartedAt: startedAt, Deadline: startedAt.Add(time.Hour), TaskJSON: task,
		}
	}
	history := func(id machinemodel.MachineID) int {
		return scoutTestScalar[int](t, s, "SELECT count(*) FROM machine_state_history WHERE object_id = $1", id.String())
	}

	for _, assigned := range []bool{false, true} {
		name := fmt.Sprintf("assigned=%v", assigned)
		startedAt := now.Add(-time.Minute)
		id := scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(assigned, waitingAt(startedAt, taskJSON)))
		_, created := scoutTestWaiting(t, s, id)
		historyBefore := history(id)

		// First poll: the task is delivered and the delivery is recorded
		// in the controller state.
		resp, err := scoutTestControl(s, id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		scoutTestWantAction(t, name, resp, "FIRMWARE_UPGRADE")
		task := resp.GetFirmwareUpgrade().GetTask()
		if task.GetUpgradeTaskId() != "task-1" || task.GetComponentType() != "bmc" || task.GetTargetVersion() != "2.0" ||
			task.GetScript().GetUrl() != "http://x/s.sh" || task.GetScript().GetSha256() != "aa" ||
			task.GetExecutionTimeoutSeconds() != 600 || task.GetArtifactDownloadTimeoutSeconds() != 60 ||
			len(task.GetFileArtifacts()) != 1 || task.GetFileArtifacts()[0].GetUrl() != "http://x/fw.bin" || task.GetFileArtifacts()[0].GetSha256() != "bb" {
			t.Errorf("%s: task = %v", name, task)
		}
		if p := resp.GetData().GetPair(); len(p) != 1 || p[0].Key != "firmware_upgrade_task" || p[0].Value != legacyJSON {
			t.Errorf("%s: legacy data = %v", name, p)
		}
		waiting, delivered := scoutTestWaiting(t, s, id)
		contact := delivered.Row.LastScoutContactTime
		if contact == nil || waiting.DeliveredAt == nil || !waiting.DeliveredAt.Equal(*contact) {
			t.Fatalf("%s: delivered_at = %v, last_scout_contact_time = %v", name, waiting.DeliveredAt, contact)
		}
		if want := startedAt.Add(time.Hour).Add(contact.Sub(startedAt)); !waiting.Deadline.Equal(want) {
			t.Errorf("%s: deadline = %v, want %v", name, waiting.Deadline, want)
		}
		if !waiting.StartedAt.Equal(startedAt) || waiting.TaskJSON != taskJSON || waiting.Result != nil || waiting.UpgradeTaskID != "task-1" {
			t.Errorf("%s: waiting state = %+v", name, waiting)
		}
		if got, want := delivered.State.Version.VersionNr(), created.State.Version.VersionNr()+1; got != want {
			t.Errorf("%s: state version = %d, want %d", name, got, want)
		}
		if got := history(id); got != historyBefore+1 {
			t.Errorf("%s: history records = %d, want %d", name, got, historyBefore+1)
		}

		// Second poll: the task again, no further state change.
		before := scoutTestRow(t, s, id)
		resp, err = scoutTestControl(s, id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		scoutTestWantAction(t, name+" second poll", resp, "FIRMWARE_UPGRADE")
		scoutTestWantChanged(t, name+" second poll", before, scoutTestRow(t, s, id), "last_scout_contact_time")
		if got := history(id); got != historyBefore+1 {
			t.Errorf("%s second poll: history records = %d, want %d", name, got, historyBefore+1)
		}
	}

	// A task that does not decode is not handed out, but the contact is
	// still recorded as the delivery.
	for name, task := range map[string]string{
		"not json":         "nope",
		"missing field":    `{"upgrade_task_id":"task-1","component_type":"bmc","target_version":"2.0","execution_timeout_seconds":600,"artifact_download_timeout_seconds":60}`,
		"wrong field type": `{"upgrade_task_id":"task-1","component_type":"bmc","target_version":"2.0","execution_timeout_seconds":"600","artifact_download_timeout_seconds":60,"file_artifacts":[]}`,
	} {
		id := scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(false, waitingAt(now.Add(-time.Minute), task)))
		_, created := scoutTestWaiting(t, s, id)
		resp, err := scoutTestControl(s, id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		scoutTestWantAction(t, name, resp, "NOOP")
		if resp.Data != nil {
			t.Errorf("%s: data = %v", name, resp.Data)
		}
		waiting, delivered := scoutTestWaiting(t, s, id)
		if waiting.DeliveredAt == nil || delivered.State.Version.VersionNr() != created.State.Version.VersionNr()+1 {
			t.Errorf("%s: delivery was not recorded: %+v", name, waiting)
		}
	}

	// A task without a script decodes: `script` is optional.
	id := scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(false, waitingAt(now.Add(-time.Minute),
		`{"upgrade_task_id":"task-1","component_type":"bmc","target_version":"2.0","execution_timeout_seconds":600,"artifact_download_timeout_seconds":60,"file_artifacts":[]}`)))
	resp, err := scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "no script", resp, "FIRMWARE_UPGRADE")
	if task := resp.GetFirmwareUpgrade().GetTask(); task.GetScript() != nil || len(task.GetFileArtifacts()) != 0 {
		t.Errorf("no script: task = %v", task)
	}
	if p := resp.GetData().GetPair(); len(p) != 1 || p[0].Value !=
		`{"upgrade_task_id":"task-1","component_type":"bmc","target_version":"2.0","script":null,"execution_timeout_seconds":600,"artifact_download_timeout_seconds":60,"file_artifacts":[]}` {
		t.Errorf("no script: legacy data = %v", p)
	}

	// The delivery window (30 minutes from started_at) has passed without a
	// contact: Noop, no delivery recorded, contact time still written.
	id = scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(false, waitingAt(now.Add(-2*time.Hour), taskJSON)))
	before := scoutTestRow(t, s, id)
	resp, err = scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "delivery expired", resp, "NOOP")
	scoutTestWantChanged(t, "delivery expired", before, scoutTestRow(t, s, id), "last_scout_contact_time")

	// Delivered earlier and the completion deadline has passed: Noop, and
	// the state is left alone.
	expired := waitingAt(now.Add(-3*time.Hour), taskJSON)
	expired.DeliveredAt = ptr(now.Add(-3*time.Hour + time.Minute))
	expired.Deadline = now.Add(-time.Hour)
	id = scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(false, expired))
	before = scoutTestRow(t, s, id)
	resp, err = scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "completion expired", resp, "NOOP")
	scoutTestWantChanged(t, "completion expired", before, scoutTestRow(t, s, id), "last_scout_contact_time")

	// Delivered earlier and still within the completion deadline: the task.
	live := waitingAt(now.Add(-3*time.Hour), taskJSON)
	live.DeliveredAt = ptr(now.Add(-3*time.Hour + time.Minute))
	live.Deadline = now.Add(time.Hour)
	id = scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(false, live))
	before = scoutTestRow(t, s, id)
	resp, err = scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "delivered and live", resp, "FIRMWARE_UPGRADE")
	scoutTestWantChanged(t, "delivered and live", before, scoutTestRow(t, s, id), "last_scout_contact_time")

	// Scout already reported a result: not a pending task any more.
	done := waitingAt(now.Add(-time.Minute), taskJSON)
	done.Result = &machinemodel.ScoutUpgradeResult{Success: true}
	id = scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestFirmwareState(false, done))
	before = scoutTestRow(t, s, id)
	resp, err = scoutTestControl(s, id)
	if err != nil {
		t.Fatal(err)
	}
	scoutTestWantAction(t, "result reported", resp, "NOOP")
	scoutTestWantChanged(t, "result reported", before, scoutTestRow(t, s, id), "last_scout_contact_time")
}

func TestScoutRebootCompleted(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	reboot := func(ctx context.Context, id machinemodel.MachineID) error {
		resp, err := s.RebootCompleted(ctx, &pb.MachineRebootCompletedRequest{MachineId: scoutTestPbID(id)})
		if err == nil && resp == nil {
			t.Errorf("RebootCompleted(%s) returned no response", id)
		}
		return err
	}

	host, dpu := scoutTestManagedHost(t, s, machinemodel.ManagedHostStateReady{})
	predicted := scoutTestMachine(t, s, machinemodel.MachineTypePredictedHost, scoutTestWaitingForDiscovery)
	for _, c := range []struct {
		name       string
		id         machinemodel.MachineID
		wantQueued int
	}{
		{"host", host, 1},
		{"predicted host", predicted, 1},
		// State handlers only run on hosts: a DPU is not enqueued.
		{"dpu", dpu.MachineID, 0},
	} {
		before := scoutTestRow(t, s, c.id)
		if err := reboot(ctx, c.id); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		after := scoutTestRow(t, s, c.id)
		scoutTestWantChanged(t, c.name, before, after, "last_reboot_time")
		if after["last_reboot_time"] == nil {
			t.Errorf("%s: last_reboot_time was not set", c.name)
		}
		if n := scoutTestQueued(t, s, c.id); n != c.wantQueued {
			t.Errorf("%s: queued = %d, want %d", c.name, n, c.wantQueued)
		}
	}
	// The DPU's report did not enqueue its host a second time either, and
	// did not touch the host row.
	if n := scoutTestQueued(t, s, host); n != 1 {
		t.Errorf("host queued = %d after the DPU's report, want 1", n)
	}

	// A machine that is already queued: the report still succeeds.
	before := scoutTestRow(t, s, host)
	if err := reboot(ctx, host); err != nil {
		t.Fatal(err)
	}
	scoutTestWantChanged(t, "host again", before, scoutTestRow(t, s, host), "last_reboot_time")
	if n := scoutTestQueued(t, s, host); n != 1 {
		t.Errorf("host queued = %d, want 1", n)
	}

	// NIC firmware activation: only the host itself may report the reboot.
	nic := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})
	scoutTestExec(t, s, "UPDATE machines SET controller_state = $2::jsonb WHERE id = $1", nic.String(), scoutTestNicFirmwareUpdating)
	before = scoutTestRow(t, s, nic)
	const denied = "NIC firmware activation reports require the authenticated host identity"
	wantStatus(t, reboot(ctx, nic), codes.PermissionDenied, denied)
	wantStatus(t, reboot(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: host.String()}), nic), codes.PermissionDenied, denied)
	wantStatus(t, reboot(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: "fm100"}), nic), codes.PermissionDenied,
		"invalid authenticated machine identity: the machine ID has an invalid length of 5")
	scoutTestWantChanged(t, "nic firmware denied", before, scoutTestRow(t, s, nic))
	if n := scoutTestQueued(t, s, nic); n != 0 {
		t.Errorf("denied report enqueued the machine")
	}
	if err := reboot(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: nic.String()}), nic); err != nil {
		t.Fatal(err)
	}
	scoutTestWantChanged(t, "nic firmware own identity", before, scoutTestRow(t, s, nic), "last_reboot_time")
	if n := scoutTestQueued(t, s, nic); n != 1 {
		t.Errorf("nic firmware host queued = %d, want 1", n)
	}
	// Outside that state a malformed identity does not matter.
	if err := reboot(WithCaller(ctx, Caller{HasAuthContext: true, SpiffeMachineID: "fm100"}), host); err != nil {
		t.Errorf("malformed identity outside NIC firmware: %v", err)
	}

	_, err := s.RebootCompleted(ctx, &pb.MachineRebootCompletedRequest{})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	for _, ty := range []machinemodel.MachineType{machinemodel.MachineTypeHost, machinemodel.MachineTypeDpu, machinemodel.MachineTypePredictedHost} {
		unknown := scoutTestID(t, ty)
		wantStatus(t, reboot(ctx, unknown), codes.NotFound, "machine not found: "+unknown.String())
		if n := scoutTestQueued(t, s, unknown); n != 0 {
			t.Errorf("unknown %s was enqueued", ty)
		}
	}
}

func TestScoutCleanupMachineCompleted(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	ok := &pb.MachineCleanupInfo_CleanupStepResult{Result: pb.MachineCleanupInfo_OK}
	failed := func(msg string) *pb.MachineCleanupInfo_CleanupStepResult {
		return &pb.MachineCleanupInfo_CleanupStepResult{Result: pb.MachineCleanupInfo_ERROR, Message: msg}
	}
	// The report machine-a-tron sends (api_client.rs cleanup_complete).
	success := func(id machinemodel.MachineID) *pb.MachineCleanupInfo {
		return &pb.MachineCleanupInfo{MachineId: scoutTestPbID(id), Nvme: ok, Ram: ok, MemOverwrite: ok, Ib: ok}
	}

	host, dpu := scoutTestManagedHost(t, s, scoutTestHostCleanup)
	predicted := scoutTestMachine(t, s, machinemodel.MachineTypePredictedHost, scoutTestWaitingForDiscovery)
	for _, c := range []struct {
		name       string
		id         machinemodel.MachineID
		wantQueued int
	}{
		{"host", host, 1},
		// Only a stable host is enqueued.
		{"predicted host", predicted, 0},
		{"dpu", dpu.MachineID, 0},
	} {
		before := scoutTestRow(t, s, c.id)
		if _, err := s.CleanupMachineCompleted(ctx, success(c.id)); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		after := scoutTestRow(t, s, c.id)
		scoutTestWantChanged(t, c.name, before, after, "last_cleanup_time")
		if after["last_cleanup_time"] == nil {
			t.Errorf("%s: last_cleanup_time was not set", c.name)
		}
		if n := scoutTestQueued(t, s, c.id); n != c.wantQueued {
			t.Errorf("%s: queued = %d, want %d", c.name, n, c.wantQueued)
		}
	}
	if n := scoutTestQueued(t, s, host); n != 1 {
		t.Errorf("host queued = %d after the DPU's report, want 1", n)
	}

	// Skipped steps (absent fields) and a failure of a step that is not
	// storage still count as success.
	skipped := scoutTestMachine(t, s, machinemodel.MachineTypeHost, scoutTestHostCleanup)
	before := scoutTestRow(t, s, skipped)
	if _, err := s.CleanupMachineCompleted(ctx, &pb.MachineCleanupInfo{
		MachineId: scoutTestPbID(skipped), Ram: failed("ram"), Ib: failed("ib"), MemOverwrite: failed("mem"), Result: pb.MachineCleanupInfo_ERROR,
	}); err != nil {
		t.Fatal(err)
	}
	scoutTestWantChanged(t, "skipped storage steps", before, scoutTestRow(t, s, skipped), "last_cleanup_time")

	hostInitArea := map[string]any{"statemachinearea": "hostinit"}
	for _, c := range []struct {
		name       string
		ty         machinemodel.MachineType
		state      func(id machinemodel.MachineID) machinemodel.ManagedHostState
		nvme, hdd  *pb.MachineCleanupInfo_CleanupStepResult
		wantErr    string
		wantSource any
		wantQueued int
	}{
		{name: "nvme failed", ty: machinemodel.MachineTypeHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			nvme:  failed("boom"), hdd: ok, wantErr: "NVMe cleanup failed: boom", wantSource: "scout", wantQueued: 1},
		{name: "hdd failed", ty: machinemodel.MachineTypeHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			nvme:  ok, hdd: failed("sas down"), wantErr: "HDD/SAS cleanup failed: sas down", wantSource: "scout", wantQueued: 1},
		{name: "hdd failed, nvme skipped", ty: machinemodel.MachineTypeHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			hdd:   failed(""), wantErr: "HDD/SAS cleanup failed: ", wantSource: "scout", wantQueued: 1},
		{name: "both failed: nvme is reported", ty: machinemodel.MachineTypeHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			nvme:  failed("first"), hdd: failed("second"), wantErr: "NVMe cleanup failed: first", wantSource: "scout", wantQueued: 1},
		{name: "initial discovery cleanup", ty: machinemodel.MachineTypeHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: machinemodel.CleanupStateHostCleanup{}, CleanupContext: machinemodel.CleanupContextInitialDiscovery}
			},
			nvme: failed("boom"), wantErr: "NVMe cleanup failed: boom", wantSource: hostInitArea, wantQueued: 1},
		{name: "reset cleanup", ty: machinemodel.MachineTypeHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState {
				return machinemodel.ManagedHostStateWaitingForCleanup{CleanupState: machinemodel.CleanupStateHostCleanup{}, CleanupContext: machinemodel.CleanupContextReset}
			},
			nvme: failed("boom"), wantErr: "NVMe cleanup failed: boom", wantSource: "scout", wantQueued: 1},
		{name: "retry of a host init cleanup failure", ty: machinemodel.MachineTypeHost,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseNVMECleanFailed{Err: "earlier"},
					machinemodel.FailureSourceStateMachineArea{Area: machinemodel.StateMachineAreaHostInit})
			},
			nvme: failed("again"), wantErr: "NVMe cleanup failed: again", wantSource: hostInitArea, wantQueued: 1},
		{name: "retry of a scout cleanup failure", ty: machinemodel.MachineTypeHost,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseNVMECleanFailed{Err: "earlier"}, machinemodel.FailureSourceScout{})
			},
			nvme: failed("again"), wantErr: "NVMe cleanup failed: again", wantSource: "scout", wantQueued: 1},
		{name: "retry of a main flow cleanup failure", ty: machinemodel.MachineTypeHost,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseNVMECleanFailed{Err: "earlier"},
					machinemodel.FailureSourceStateMachineArea{Area: machinemodel.StateMachineAreaMainFlow})
			},
			nvme: failed("again"), wantErr: "NVMe cleanup failed: again", wantSource: "scout", wantQueued: 1},
		{name: "host init failure of another cause", ty: machinemodel.MachineTypeHost,
			state: func(id machinemodel.MachineID) machinemodel.ManagedHostState {
				return scoutTestFailed(id, machinemodel.FailureCauseDiscovery{Err: "earlier"},
					machinemodel.FailureSourceStateMachineArea{Area: machinemodel.StateMachineAreaHostInit})
			},
			nvme: failed("again"), wantErr: "NVMe cleanup failed: again", wantSource: "scout", wantQueued: 1},
		{name: "predicted host failure", ty: machinemodel.MachineTypePredictedHost,
			state: func(machinemodel.MachineID) machinemodel.ManagedHostState { return scoutTestHostCleanup },
			nvme:  failed("boom"), wantErr: "NVMe cleanup failed: boom", wantSource: "scout", wantQueued: 0},
	} {
		id := scoutTestID(t, c.ty)
		if _, err := machinedb.Create(ctx, s.db, nil, id, c.state(id), nil, machinemodel.CurrentStateModelVersion); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		before := scoutTestRow(t, s, id)
		start := time.Now().Add(-time.Second)
		if _, err := s.CleanupMachineCompleted(ctx, &pb.MachineCleanupInfo{MachineId: scoutTestPbID(id), Nvme: c.nvme, Hdd: c.hdd, Ram: ok}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		after := scoutTestRow(t, s, id)
		// The failure is recorded; the cleanup time and the state are not
		// touched.
		scoutTestWantChanged(t, c.name, before, after, "failure_details")
		details, _ := after["failure_details"].(map[string]any)
		if want := map[string]any{"nvmecleanfailed": map[string]any{"err": c.wantErr}}; !reflect.DeepEqual(details["cause"], want) {
			t.Errorf("%s: cause = %v, want %v", c.name, details["cause"], want)
		}
		if !reflect.DeepEqual(details["source"], c.wantSource) {
			t.Errorf("%s: source = %v, want %v", c.name, details["source"], c.wantSource)
		}
		failedAt, err := time.Parse(time.RFC3339Nano, fmt.Sprint(details["failed_at"]))
		if err != nil || failedAt.Before(start) || failedAt.After(time.Now().Add(time.Second)) {
			t.Errorf("%s: failed_at = %v (%v)", c.name, details["failed_at"], err)
		}
		if len(details) != 3 {
			t.Errorf("%s: failure_details = %v", c.name, details)
		}
		if n := scoutTestQueued(t, s, id); n != c.wantQueued {
			t.Errorf("%s: queued = %d, want %d", c.name, n, c.wantQueued)
		}
	}

	_, err := s.CleanupMachineCompleted(ctx, &pb.MachineCleanupInfo{Nvme: ok})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	for _, ty := range []machinemodel.MachineType{machinemodel.MachineTypeHost, machinemodel.MachineTypeDpu} {
		unknown := scoutTestID(t, ty)
		for _, info := range []*pb.MachineCleanupInfo{success(unknown), {MachineId: scoutTestPbID(unknown), Nvme: failed("x")}} {
			_, err = s.CleanupMachineCompleted(ctx, info)
			wantStatus(t, err, codes.NotFound, "machine not found: "+unknown.String())
		}
		if n := scoutTestQueued(t, s, unknown); n != 0 {
			t.Errorf("unknown %s was enqueued", ty)
		}
	}
}

func TestScoutDiscoveryCompleted(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	host, dpu := scoutTestManagedHost(t, s, scoutTestWaitingForDiscovery)
	predicted := scoutTestMachine(t, s, machinemodel.MachineTypePredictedHost, scoutTestWaitingForDiscovery)
	for name, id := range map[string]machinemodel.MachineID{"host": host, "dpu": dpu.MachineID, "predicted host": predicted} {
		before := scoutTestRow(t, s, id)
		resp, err := s.DiscoveryCompleted(ctx, &pb.MachineDiscoveryCompletedRequest{MachineId: scoutTestPbID(id)})
		if err != nil || resp == nil {
			t.Fatalf("%s: %v, %v", name, resp, err)
		}
		after := scoutTestRow(t, s, id)
		scoutTestWantChanged(t, name, before, after, "last_discovery_time")
		if after["last_discovery_time"] == nil {
			t.Errorf("%s: last_discovery_time was not set", name)
		}
		// Core does not wake the state controller here.
		if n := scoutTestQueued(t, s, id); n != 0 {
			t.Errorf("%s: machine was enqueued", name)
		}
	}

	_, err := s.DiscoveryCompleted(ctx, &pb.MachineDiscoveryCompletedRequest{})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")
	for _, ty := range []machinemodel.MachineType{machinemodel.MachineTypeHost, machinemodel.MachineTypeDpu, machinemodel.MachineTypePredictedHost} {
		unknown := scoutTestID(t, ty)
		_, err = s.DiscoveryCompleted(ctx, &pb.MachineDiscoveryCompletedRequest{MachineId: scoutTestPbID(unknown)})
		wantStatus(t, err, codes.NotFound, "machine not found: "+unknown.String())
	}
}
