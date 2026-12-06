package machinedb

import (
	"reflect"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

func containsMachine(machines []*machinemodel.Machine, id machinemodel.MachineID) bool {
	for _, m := range machines {
		if m.ID == id {
			return true
		}
	}
	return false
}

// step runs one write and checks that exactly `column` changed (or nothing,
// for column "").
func step(t *testing.T, q Querier, id machinemodel.MachineID, name, column string, run func() error) map[string]any {
	t.Helper()
	before := machineRow(t, q, id)
	if err := run(); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	after := machineRow(t, q, id)
	want := []string{column}
	if column == "" {
		want = nil
	}
	if got := changedColumns(before, after); !reflect.DeepEqual(got, want) {
		t.Errorf("%s changed %v, want %v", name, got, want)
	}
	if _, err := FindOne(ctx, q, id, MachineSearchConfig{}); err != nil {
		t.Errorf("%s: row no longer decodes: %v", name, err)
	}
	return after
}

func TestDpuReprovisioningRequest(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 1, 0, ready)
	dpu := mh.dpus[0]
	const column = "reprovisioning_requested"
	at := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)

	row := step(t, pool, dpu.MachineID, "trigger", column, func() error {
		return TriggerDpuReprovisioningRequest(ctx, pool, dpu, "operator", true)
	})
	request := row[column].(map[string]any)
	if request["initiator"] != "operator" || request["update_firmware"] != true || request["started_at"] != nil || request["user_approval_received"] != false ||
		request["requested_at"] != request["restart_reprovision_requested_at"] || time.Since(rowTime(t, request["requested_at"])).Abs() > time.Hour || len(request) != 6 {
		t.Errorf("request = %v", request)
	}
	requestedAt := request["requested_at"]
	listed, err := ListMachinesRequestedForReprovisioning(ctx, pool)
	if err != nil || !containsMachine(listed, dpu.MachineID) || containsMachine(listed, mh.host.MachineID) {
		t.Errorf("ListMachinesRequestedForReprovisioning: %v", err)
	}

	row = step(t, pool, dpu.MachineID, "approve", column, func() error { return ApproveDpuReprovisionRequest(ctx, pool, dpu) })
	if row[column].(map[string]any)["user_approval_received"] != true {
		t.Errorf("after approve: %v", row[column])
	}
	// Not started yet, so a validated clear would apply; restart first.
	time.Sleep(2 * time.Millisecond)
	row = step(t, pool, dpu.MachineID, "restart", column, func() error {
		return RestartDpuReprovisioning(ctx, pool, []machinemodel.DpuMachineID{dpu}, false)
	})
	request = row[column].(map[string]any)
	if request["update_firmware"] != false || request["requested_at"] != requestedAt || request["restart_reprovision_requested_at"] == requestedAt || request["user_approval_received"] != true {
		t.Errorf("after restart: %v", request)
	}
	row = step(t, pool, dpu.MachineID, "start", column, func() error { return UpdateDpuReprovisionExplicitStartTime(ctx, pool, dpu, at) })
	if row[column].(map[string]any)["started_at"] != "2026-07-08T09:10:11Z" {
		t.Errorf("after start: %v", row[column])
	}
	m, err := FindOne(ctx, pool, dpu.MachineID, MachineSearchConfig{})
	if err != nil || m.Row.ReprovisioningRequested == nil || m.Row.ReprovisioningRequested.StartedAt == nil || !m.Row.ReprovisioningRequested.StartedAt.Equal(at) {
		t.Errorf("request read back: %+v, %v", m.Row.ReprovisioningRequested, err)
	}

	// A started request is not cleared by the validated clear.
	step(t, pool, dpu.MachineID, "validated clear of a started request", "", func() error {
		if err := ClearDpuReprovisioningRequest(ctx, pool, dpu, true); !IsNotFound(err) {
			t.Errorf("validated clear: %v", err)
		}
		return nil
	})
	row = step(t, pool, dpu.MachineID, "clear", column, func() error { return ClearDpuReprovisioningRequest(ctx, pool, dpu, false) })
	if row[column] != nil {
		t.Errorf("after clear: %v", row[column])
	}
	// A request that has not started is cleared by the validated clear.
	if err := TriggerDpuReprovisioningRequest(ctx, pool, dpu, "operator", false); err != nil {
		t.Fatal(err)
	}
	if err := UpdateDpuReprovisionStartTime(ctx, pool, dpu); err != nil {
		t.Fatal(err)
	}
	if err := TriggerDpuReprovisioningRequest(ctx, pool, dpu, "operator", false); err != nil {
		t.Fatal(err)
	}
	if err := ClearDpuReprovisioningRequest(ctx, pool, dpu, true); err != nil {
		t.Errorf("validated clear of an unstarted request: %v", err)
	}

	missing := machinemodel.DpuMachineID{MachineID: newID(t, machinemodel.MachineTypeDpu)}
	for name, err := range map[string]error{
		"trigger": TriggerDpuReprovisioningRequest(ctx, pool, missing, "x", false),
		"approve": ApproveDpuReprovisionRequest(ctx, pool, missing),
		"restart": RestartDpuReprovisioning(ctx, pool, nil, false),
		"start":   UpdateDpuReprovisionStartTime(ctx, pool, missing),
	} {
		if !IsNotFound(err) {
			t.Errorf("%s of a missing DPU: %v", name, err)
		}
	}
}

func TestHostReprovisioningRequest(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	const column = "host_reprovisioning_requested"
	at := time.Date(2026, 7, 8, 9, 10, 11, 250000000, time.UTC)
	request, err := jsonArg(machinemodel.HostReprovisionRequest{RequestedAt: at, Initiator: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, "UPDATE machines SET host_reprovisioning_requested = $2 WHERE id = $1", mh.host.String(), request)

	row := step(t, pool, mh.host.MachineID, "approve", column, func() error { return ApproveHostReprovisionRequest(ctx, pool, mh.host) })
	if row[column].(map[string]any)["user_approval_received"] != true {
		t.Errorf("after approve: %v", row[column])
	}
	row = step(t, pool, mh.host.MachineID, "start", column, func() error {
		return UpdateHostReprovisionExplicitStartTime(ctx, pool, mh.host, at)
	})
	if row[column].(map[string]any)["started_at"] != "2026-07-08T09:10:11.250Z" {
		t.Errorf("after start: %v", row[column])
	}
	row = step(t, pool, mh.host.MachineID, "start now", column, func() error { return UpdateHostReprovisionStartTime(ctx, pool, mh.host) })
	if time.Since(rowTime(t, row[column].(map[string]any)["started_at"])).Abs() > time.Hour {
		t.Errorf("after start now: %v", row[column])
	}
	for name, list := range map[string]func() ([]*machinemodel.Machine, error){
		"GetHostReprovisioningMachines": func() ([]*machinemodel.Machine, error) { return GetHostReprovisioningMachines(ctx, pool) },
		"ListMachinesRequestedForHostReprovisioning": func() ([]*machinemodel.Machine, error) {
			return ListMachinesRequestedForHostReprovisioning(ctx, pool)
		},
	} {
		machines, err := list()
		if err != nil || !containsMachine(machines, mh.host.MachineID) {
			t.Errorf("%s: %v, host listed %v", name, err, containsMachine(machines, mh.host.MachineID))
		}
		for _, m := range machines {
			if m.Row.HostReprovisioningRequested == nil {
				t.Errorf("%s listed %s without a request", name, m.ID)
			}
		}
	}

	step(t, pool, mh.host.MachineID, "update_complete", "update_complete", func() error { return UpdateUpdateComplete(ctx, pool, mh.host, true) })
	other := newManagedHost(t, pool, 0, 0, ready)
	start, end := at, at.Add(2*time.Hour)
	if err := UpdateFirmwareUpdateTimeWindowStartEnd(ctx, pool, []machinemodel.MachineID{mh.host.MachineID, other.host.MachineID}, start, end); err != nil {
		t.Fatal(err)
	}
	for _, id := range []machinemodel.MachineID{mh.host.MachineID, other.host.MachineID} {
		row := machineRow(t, pool, id)
		if !rowTime(t, row["firmware_update_time_window_start"]).Equal(start) || !rowTime(t, row["firmware_update_time_window_end"]).Equal(end) || row["update_complete"] != false {
			t.Errorf("%s window = %v..%v complete %v", id, row["firmware_update_time_window_start"], row["firmware_update_time_window_end"], row["update_complete"])
		}
	}
	if err := UpdateFirmwareUpdateTimeWindowStartEnd(ctx, pool, nil, start, end); !IsNotFound(err) {
		t.Errorf("window for no machines: %v", err)
	}

	row = step(t, pool, mh.host.MachineID, "decommission", "decommission_requested", func() error { return SetDecommissionRequested(ctx, pool, mh.host.MachineID) })
	if row["decommission_requested"] != true {
		t.Errorf("decommission_requested = %v", row["decommission_requested"])
	}
	step(t, pool, mh.host.MachineID, "clear decommission", "decommission_requested", func() error { return ClearDecommissionRequested(ctx, pool, mh.host.MachineID) })
	if err := SetDecommissionRequested(ctx, pool, newID(t, machinemodel.MachineTypeHost)); !IsNotFound(err) {
		t.Errorf("decommission of a missing machine: %v", err)
	}

	row = step(t, pool, mh.host.MachineID, "slot", "slot_number", func() error { return UpdateSlotAndTray(ctx, pool, mh.host.MachineID, ptr(int32(7)), nil) })
	row = step(t, pool, mh.host.MachineID, "tray", "tray_index", func() error { return UpdateSlotAndTray(ctx, pool, mh.host.MachineID, nil, ptr(int32(2))) })
	if row["slot_number"] != float64(7) || row["tray_index"] != float64(2) {
		t.Errorf("slot %v tray %v", row["slot_number"], row["tray_index"])
	}
}

func TestManagedHostResetRequest(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	id := mh.host.MachineID
	const column = "reset_requested"
	must := func(name string, want bool, f func() (bool, error)) func() error {
		return func() error {
			got, err := f()
			if err == nil && got != want {
				t.Errorf("%s = %v, want %v", name, got, want)
			}
			return err
		}
	}
	trigger := func(ignoreCleanup bool) func() (bool, error) {
		return func() (bool, error) { return TriggerManagedHostResetRequest(ctx, pool, "operator", id, ignoreCleanup) }
	}
	start := func() (bool, error) { return UpdateManagedHostResetStartTime(ctx, pool, id) }

	step(t, pool, id, "start without a request", "", must("start", false, start))
	row := step(t, pool, id, "trigger", column, must("trigger", true, trigger(false)))
	request := row[column].(map[string]any)
	if request["initiator"] != "operator" || request["started_at"] != nil || request["ignore_cleanup"] != false || time.Since(rowTime(t, request["requested_at"])).Abs() > time.Hour {
		t.Errorf("request = %v", request)
	}
	// A request that has not started can be replaced.
	row = step(t, pool, id, "trigger again", column, must("trigger", true, trigger(true)))
	if row[column].(map[string]any)["ignore_cleanup"] != true {
		t.Errorf("replaced request = %v", row[column])
	}
	row = step(t, pool, id, "start", column, must("start", true, start))
	if time.Since(rowTime(t, row[column].(map[string]any)["started_at"])).Abs() > time.Hour {
		t.Errorf("started request = %v", row[column])
	}
	// Once started it can be neither replaced nor cleared conditionally.
	step(t, pool, id, "trigger after start", "", must("trigger", false, trigger(false)))
	step(t, pool, id, "conditional clear after start", "", must("clear", false, func() (bool, error) { return ClearManagedHostResetRequest(ctx, pool, id, true) }))
	listed, err := ListMachinesRequestedForReset(ctx, pool)
	if err != nil || !containsMachine(listed, id) {
		t.Errorf("ListMachinesRequestedForReset: %v", err)
	}
	row = step(t, pool, id, "clear", column, must("clear", true, func() (bool, error) { return ClearManagedHostResetRequest(ctx, pool, id, false) }))
	if row[column] != nil {
		t.Errorf("after clear: %v", row[column])
	}
	step(t, pool, id, "clear without a request", "", must("clear", false, func() (bool, error) { return ClearManagedHostResetRequest(ctx, pool, id, true) }))

	// A force delete awaiting admin ack refuses new requests and starts.
	if _, err := TriggerManagedHostResetRequest(ctx, pool, "operator", id, false); err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, "UPDATE machines SET force_delete_requires_admin_ack = true WHERE id = $1", id.String())
	step(t, pool, id, "start during force delete", "", must("start", false, start))
	step(t, pool, id, "trigger during force delete", "", must("trigger", false, trigger(false)))
	mustExec(t, pool, "UPDATE machines SET force_delete_requires_admin_ack = NULL WHERE id = $1", id.String())

	// Listed oldest request first.
	older := newManagedHost(t, pool, 0, 0, ready)
	mustExec(t, pool, `UPDATE machines SET reset_requested = '{"requested_at":"2001-01-01T00:00:00Z","initiator":"old","started_at":null}' WHERE id = $1`, older.host.String())
	listed, err = ListMachinesRequestedForReset(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	position := map[machinemodel.MachineID]int{}
	for i, m := range listed {
		position[m.ID] = i + 1
	}
	if position[older.host.MachineID] == 0 || position[id] == 0 || position[older.host.MachineID] > position[id] {
		t.Errorf("reset order: older at %d, newer at %d", position[older.host.MachineID], position[id])
	}
	if cleared, err := ClearManagedHostResetRequest(ctx, pool, newID(t, machinemodel.MachineTypeHost), false); err != nil || cleared {
		t.Errorf("clear of a missing machine: %v, %v", cleared, err)
	}
}
