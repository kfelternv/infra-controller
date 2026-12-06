package machinedb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

func rowTime(t *testing.T, v any) time.Time {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("column is %#v, not a timestamp", v)
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// TestSetters runs each setter against one host and checks, on the row read
// back, that it changed its own column and no other.
func TestSetters(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	id := mh.host.MachineID
	at := time.Date(2026, 5, 6, 7, 8, 9, 123456000, time.UTC)
	validationID, err := machinemodel.ParseMachineValidationID("7d3a7d0c-6f0f-4c5e-9a53-0d6a4d7e9b01")
	if err != nil {
		t.Fatal(err)
	}
	failure := machinemodel.FailureDetails{
		Cause:    machinemodel.FailureCauseNoError{},
		FailedAt: at,
		Source:   machinemodel.FailureSourceNoError{},
	}
	now := func(column string) func(*testing.T, map[string]any) {
		return func(t *testing.T, row map[string]any) {
			if d := time.Since(rowTime(t, row[column])).Abs(); d > time.Hour {
				t.Errorf("%s = %v, not the current time", column, row[column])
			}
		}
	}
	is := func(column string, want any) func(*testing.T, map[string]any) {
		return func(t *testing.T, row map[string]any) {
			if !reflect.DeepEqual(row[column], want) {
				t.Errorf("%s = %#v, want %#v", column, row[column], want)
			}
		}
	}
	isJSON := func(column, want string) func(*testing.T, map[string]any) {
		return func(t *testing.T, row map[string]any) { wantJSON(t, column, row[column], want) }
	}
	steps := []struct {
		name    string
		run     func(q Querier, id machinemodel.MachineID) error
		column  string
		check   func(*testing.T, map[string]any)
		lenient bool // a missing machine is not an error in Core
	}{
		{"UpdateRebootTime", func(q Querier, id machinemodel.MachineID) error { return UpdateRebootTime(ctx, q, id) }, "last_reboot_time", now("last_reboot_time"), false},
		{"UpdateRebootRequestedExplicitTime reboot", func(q Querier, id machinemodel.MachineID) error {
			return UpdateRebootRequestedExplicitTime(ctx, q, id, machinemodel.MachineLastRebootRequestedModeReboot, at)
		}, "last_reboot_requested", isJSON("last_reboot_requested", `{"time":"2026-05-06T07:08:09.123456Z","mode":"Reboot","restart_verified":false,"verification_attempts":0}`), false},
		{"UpdateRebootRequestedExplicitTime power off", func(q Querier, id machinemodel.MachineID) error {
			return UpdateRebootRequestedExplicitTime(ctx, q, id, machinemodel.MachineLastRebootRequestedModePowerOff, at)
		}, "last_reboot_requested", isJSON("last_reboot_requested", `{"time":"2026-05-06T07:08:09.123456Z","mode":"PowerOff","restart_verified":null,"verification_attempts":0}`), false},
		{"UpdateRebootRequestedTime", func(q Querier, id machinemodel.MachineID) error {
			return UpdateRebootRequestedTime(ctx, q, id, machinemodel.MachineLastRebootRequestedModePowerOn)
		}, "last_reboot_requested", func(t *testing.T, row map[string]any) {
			r := row["last_reboot_requested"].(map[string]any)
			if r["mode"] != "PowerOn" || time.Since(rowTime(t, r["time"])).Abs() > time.Hour {
				t.Errorf("last_reboot_requested = %v", r)
			}
		}, false},
		{"UpdateCleanupTime", func(q Querier, id machinemodel.MachineID) error { return UpdateCleanupTime(ctx, q, id) }, "last_cleanup_time", now("last_cleanup_time"), false},
		{"SetCleanupTime", func(q Querier, id machinemodel.MachineID) error { return SetCleanupTime(ctx, q, id, at) }, "last_cleanup_time", func(t *testing.T, row map[string]any) {
			if got := rowTime(t, row["last_cleanup_time"]); !got.Equal(at) {
				t.Errorf("last_cleanup_time = %s, want %s", got, at)
			}
		}, false},
		{"ClearCleanupTime", func(q Querier, id machinemodel.MachineID) error { return ClearCleanupTime(ctx, q, id) }, "last_cleanup_time", is("last_cleanup_time", nil), false},
		{"UpdateBiosPasswordSetTime", func(q Querier, id machinemodel.MachineID) error { return UpdateBiosPasswordSetTime(ctx, q, id) }, "bios_password_set_time", now("bios_password_set_time"), false},
		{"ClearBiosPasswordSetTime", func(q Querier, id machinemodel.MachineID) error { return ClearBiosPasswordSetTime(ctx, q, id) }, "bios_password_set_time", is("bios_password_set_time", nil), false},
		{"UpdateDiscoveryTime", func(q Querier, id machinemodel.MachineID) error { return UpdateDiscoveryTime(ctx, q, id) }, "last_discovery_time", now("last_discovery_time"), false},
		{"UpdateScoutContactTime", func(q Querier, id machinemodel.MachineID) error { return UpdateScoutContactTime(ctx, q, id) }, "last_scout_contact_time", now("last_scout_contact_time"), false},
		{"UpdateLastScoutObservedVersion", func(q Querier, id machinemodel.MachineID) error {
			return UpdateLastScoutObservedVersion(ctx, q, id, "v2026.12.1")
		}, "last_scout_observed_version", is("last_scout_observed_version", "v2026.12.1"), false},
		{"UpdateFailureDetails", func(q Querier, id machinemodel.MachineID) error {
			f := failure
			f.Cause = machinemodel.FailureCauseDiscovery{Err: "no scout"}
			f.Source = machinemodel.FailureSourceScout{}
			return UpdateFailureDetails(ctx, q, id, f)
		}, "failure_details", isJSON("failure_details", `{"cause":{"discovery":{"err":"no scout"}},"failed_at":"2026-05-06T07:08:09.123456Z","source":"scout"}`), false},
		{"ClearFailureDetails", func(q Querier, id machinemodel.MachineID) error { return ClearFailureDetails(ctx, q, id) }, "failure_details", func(t *testing.T, row map[string]any) {
			f := row["failure_details"].(map[string]any)
			if f["cause"] != "noerror" || f["source"] != "noerror" || time.Since(rowTime(t, f["failed_at"])).Abs() > time.Hour {
				t.Errorf("failure_details = %v", f)
			}
		}, false},
		{"UpdateMachineValidationTime", func(q Querier, id machinemodel.MachineID) error { return UpdateMachineValidationTime(ctx, q, id) }, "last_machine_validation_time", now("last_machine_validation_time"), false},
		{"UpdateMachineValidationID discovery", func(q Querier, id machinemodel.MachineID) error {
			return UpdateMachineValidationID(ctx, q, id, validationID, MachineValidationDiscovery)
		}, "discovery_machine_validation_id", is("discovery_machine_validation_id", validationID.String()), false},
		{"UpdateMachineValidationID cleanup", func(q Querier, id machinemodel.MachineID) error {
			return UpdateMachineValidationID(ctx, q, id, validationID, MachineValidationCleanup)
		}, "cleanup_machine_validation_id", is("cleanup_machine_validation_id", validationID.String()), false},
		{"UpdateMachineValidationID on demand", func(q Querier, id machinemodel.MachineID) error {
			return UpdateMachineValidationID(ctx, q, id, validationID, MachineValidationOnDemand)
		}, "on_demand_machine_validation_id", is("on_demand_machine_validation_id", validationID.String()), false},
		{"SetMachineValidationRequest", func(q Querier, id machinemodel.MachineID) error { return SetMachineValidationRequest(ctx, q, id, true) }, "on_demand_machine_validation_request", is("on_demand_machine_validation_request", true), false},
		{"SetFirmwareAutoupdate true", func(q Querier, id machinemodel.MachineID) error { return SetFirmwareAutoupdate(ctx, q, id, ptr(true)) }, "firmware_autoupdate", is("firmware_autoupdate", true), true},
		{"SetFirmwareAutoupdate none", func(q Querier, id machinemodel.MachineID) error { return SetFirmwareAutoupdate(ctx, q, id, nil) }, "firmware_autoupdate", is("firmware_autoupdate", nil), true},
		{"UpdateRackFwDetails", func(q Querier, id machinemodel.MachineID) error {
			return UpdateRackFwDetails(ctx, q, machinemodel.HostMachineID{MachineID: id}, json.RawMessage(`{"task_id":"t-1"}`))
		}, "rack_fw_details", isJSON("rack_fw_details", `{"task_id":"t-1"}`), true},
		{"UpdateRackFwDetails none", func(q Querier, id machinemodel.MachineID) error {
			return UpdateRackFwDetails(ctx, q, machinemodel.HostMachineID{MachineID: id}, nil)
		}, "rack_fw_details", is("rack_fw_details", nil), true},
		{"ModifyDpfState", func(q Querier, id machinemodel.MachineID) error { return ModifyDpfState(ctx, q, id, false) }, "dpf", isJSON("dpf", `{"enabled":false,"used_for_ingestion":false}`), true},
		{"MarkMachineIngestionDoneWithDpf", func(q Querier, id machinemodel.MachineID) error { return MarkMachineIngestionDoneWithDpf(ctx, q, id) }, "dpf", isJSON("dpf", `{"enabled":false,"used_for_ingestion":true}`), true},
	}
	ghost := newID(t, machinemodel.MachineTypeHost)
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			before := machineRow(t, pool, id)
			if err := step.run(pool, id); err != nil {
				t.Fatal(err)
			}
			after := machineRow(t, pool, id)
			if got := changedColumns(before, after); !reflect.DeepEqual(got, []string{step.column}) {
				t.Errorf("changed columns %v, want only %s", got, step.column)
			}
			step.check(t, after)
			// The row still decodes the way Core reads it.
			if _, err := FindOne(ctx, pool, id, MachineSearchConfig{}); err != nil {
				t.Errorf("row no longer decodes: %v", err)
			}
			switch err := step.run(pool, ghost); {
			case step.lenient && err != nil:
				t.Errorf("missing machine: %v", err)
			case !step.lenient && !IsNotFound(err):
				t.Errorf("missing machine: %v, want a row-not-found error", err)
			}
		})
	}
	// The validation id is found again through any of its three columns.
	mustExec(t, pool, "UPDATE machines SET discovery_machine_validation_id = NULL, cleanup_machine_validation_id = NULL WHERE id = $1", id.String())
	if m, err := FindByValidationID(ctx, pool, validationID); err != nil || m == nil || m.ID != id {
		t.Errorf("FindByValidationID = %v, %v", m, err)
	}
	other, _ := machinemodel.ParseMachineValidationID("00000000-0000-4000-8000-000000000001")
	if m, err := FindByValidationID(ctx, pool, other); err != nil || m != nil {
		t.Errorf("FindByValidationID of an unknown id = %v, %v", m, err)
	}
}

func TestUpdateRestartVerificationStatus(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	id := mh.host.MachineID
	at := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	update := func(current machinemodel.MachineLastRebootRequested, verified *bool, attempts int32) bool {
		t.Helper()
		var applied bool
		inTx(t, pool, func(tx *sql.Tx) {
			var err error
			if applied, err = UpdateRestartVerificationStatus(ctx, tx, id, current, verified, attempts); err != nil {
				t.Fatal(err)
			}
		})
		return applied
	}
	current := machinemodel.MachineLastRebootRequested{
		Time: at, Mode: machinemodel.MachineLastRebootRequestedModeReboot, RestartVerified: ptr(false), VerificationAttempts: ptr(int32(0)),
	}

	// No stored request, and a missing machine.
	if update(current, ptr(true), 1) {
		t.Error("applied without a stored request")
	}
	if err := UpdateRebootRequestedExplicitTime(ctx, pool, id, machinemodel.MachineLastRebootRequestedModeReboot, at); err != nil {
		t.Fatal(err)
	}
	before := machineRow(t, pool, id)

	// A different request (another time) is refused and nothing changes.
	stale := current
	stale.Time = at.Add(time.Second)
	if update(stale, ptr(true), 1) {
		t.Error("applied for a different reboot request")
	}
	if got := changedColumns(before, machineRow(t, pool, id)); len(got) != 0 {
		t.Errorf("refused update changed %v", got)
	}

	if !update(current, ptr(true), 3) {
		t.Fatal("refused for the stored request")
	}
	after := machineRow(t, pool, id)
	if got := changedColumns(before, after); !reflect.DeepEqual(got, []string{"last_reboot_requested"}) {
		t.Errorf("changed %v", got)
	}
	wantJSON(t, "last_reboot_requested", after["last_reboot_requested"], `{"time":"2026-05-06T07:08:09Z","mode":"Reboot","restart_verified":true,"verification_attempts":3}`)

	// The request as first written is no longer current.
	if update(current, ptr(false), 4) {
		t.Error("applied for the superseded verification status")
	}
	// A legacy row spells UTC as +00:00 and omits the optional fields; it
	// still matches the typed value. verified None stores JSON null.
	mustExec(t, pool, `UPDATE machines SET last_reboot_requested = '{"time":"2026-05-06T07:08:09+00:00","mode":"Reboot"}' WHERE id = $1`, id.String())
	legacy := machinemodel.MachineLastRebootRequested{Time: at, Mode: machinemodel.MachineLastRebootRequestedModeReboot}
	if !update(legacy, nil, 1) {
		t.Fatal("legacy row refused")
	}
	wantJSON(t, "last_reboot_requested", machineRow(t, pool, id)["last_reboot_requested"], `{"time":"2026-05-06T07:08:09+00:00","mode":"Reboot","restart_verified":null,"verification_attempts":1}`)
}

func TestUpdateMetadata(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	id := mh.host.MachineID
	machine, err := FindOne(ctx, pool, id, MachineSearchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	before := machineRow(t, pool, id)
	metadata := machinemodel.Metadata{Name: "renamed", Description: "why", Labels: map[string]string{"a": "1", "b": ""}}
	if err := UpdateMetadata(ctx, pool, id, machine.Version, metadata); err != nil {
		t.Fatal(err)
	}
	after := machineRow(t, pool, id)
	if got := changedColumns(before, after); !reflect.DeepEqual(got, []string{"description", "labels", "name", "version"}) {
		t.Errorf("changed %v", got)
	}
	wantJSON(t, "labels", after["labels"], `{"a":"1","b":""}`)
	next, err := configversion.Parse(after["version"].(string))
	if err != nil || next.VersionNr() != machine.Version.VersionNr()+1 || after["name"] != "renamed" || after["description"] != "why" {
		t.Errorf("version %v name %v description %v", after["version"], after["name"], after["description"])
	}
	read, err := FindOne(ctx, pool, id, MachineSearchConfig{})
	if err != nil || !reflect.DeepEqual(read.Metadata, metadata) || read.Version != next {
		t.Errorf("metadata read back = %+v %s, %v", read.Metadata, read.Version, err)
	}

	// The old version no longer matches.
	var conflict *ConcurrentModificationError
	if err := UpdateMetadata(ctx, pool, id, machine.Version, machinemodel.Metadata{Name: "lost"}); !errors.As(err, &conflict) || conflict.Kind != "machine" || conflict.Version != machine.Version.String() {
		t.Errorf("stale version: %v", err)
	}
	if got := changedColumns(after, machineRow(t, pool, id)); len(got) != 0 {
		t.Errorf("refused update changed %v", got)
	}
	// Empty labels are stored as an object.
	if err := UpdateMetadata(ctx, pool, id, next, machinemodel.Metadata{Name: "bare"}); err != nil {
		t.Fatal(err)
	}
	wantJSON(t, "labels", machineRow(t, pool, id)["labels"], `{}`)
}

func TestUpdateNetworkStatusObservation(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 1, 0, ready)
	dpu := mh.dpus[0]
	at := time.Date(2026, 5, 6, 7, 8, 9, 500000000, time.UTC)
	observation := machinemodel.MachineNetworkStatusObservation{
		MachineID:    dpu,
		AgentVersion: ptr("v1"),
		ObservedAt:   at,
	}
	before := machineRow(t, pool, dpu)
	applied, err := UpdateNetworkStatusObservation(ctx, pool, dpu, observation)
	if err != nil || !applied {
		t.Fatalf("first observation: %v, %v", applied, err)
	}
	after := machineRow(t, pool, dpu)
	if got := changedColumns(before, after); !reflect.DeepEqual(got, []string{"network_status_observation"}) {
		t.Errorf("changed %v", got)
	}
	stored := after["network_status_observation"].(map[string]any)
	if stored["machine_id"] != dpu.String() || stored["agent_version"] != "v1" || stored["observed_at"] != "2026-05-06T07:08:09.500Z" && stored["observed_at"] != "2026-05-06T07:08:09.5Z" && stored["observed_at"] != "2026-05-06T07:08:09.500000Z" {
		t.Errorf("stored observation = %v", stored)
	}
	if _, present := stored["accepted_lldp_snapshot_fingerprint"]; present {
		t.Errorf("fingerprint stored without one accepted: %v", stored)
	}
	read, err := FindOne(ctx, pool, dpu.MachineID, MachineSearchConfig{})
	if err != nil || read.Row.NetworkStatusObservation == nil || !read.Row.NetworkStatusObservation.ObservedAt.Equal(at) {
		t.Fatalf("observation read back: %+v, %v", read, err)
	}

	// The accepted fingerprint belongs to the stored row: a newer
	// observation carrying another one does not replace it.
	mustExec(t, pool, `UPDATE machines SET network_status_observation = network_status_observation || '{"accepted_lldp_snapshot_fingerprint":[1,2]}' WHERE id = $1`, dpu.String())
	newer := observation
	newer.ObservedAt = at.Add(time.Second)
	newer.AgentVersion = ptr("v2")
	newer.AcceptedLldpSnapshotFingerprint = &[]uint8{9}
	if applied, err := UpdateNetworkStatusObservation(ctx, pool, dpu, newer); err != nil || !applied {
		t.Fatalf("newer observation: %v, %v", applied, err)
	}
	stored = machineRow(t, pool, dpu)["network_status_observation"].(map[string]any)
	wantJSON(t, "accepted_lldp_snapshot_fingerprint", stored["accepted_lldp_snapshot_fingerprint"], `[1,2]`)
	if stored["agent_version"] != "v2" {
		t.Errorf("stored observation = %v", stored)
	}

	// An older observation is refused; one at the same time is accepted.
	kept := machineRow(t, pool, dpu)
	if applied, err := UpdateNetworkStatusObservation(ctx, pool, dpu, observation); err != nil || applied {
		t.Errorf("older observation: %v, %v", applied, err)
	}
	if got := changedColumns(kept, machineRow(t, pool, dpu)); len(got) != 0 {
		t.Errorf("refused observation changed %v", got)
	}
	same := newer
	same.AgentVersion = ptr("v3")
	if applied, err := UpdateNetworkStatusObservation(ctx, pool, dpu, same); err != nil || !applied {
		t.Errorf("observation at the same time: %v, %v", applied, err)
	}
	if applied, err := UpdateNetworkStatusObservation(ctx, pool, machinemodel.DpuMachineID{MachineID: newID(t, machinemodel.MachineTypeDpu)}, observation); err != nil || applied {
		t.Errorf("observation of a missing DPU: %v, %v", applied, err)
	}
}

func TestSyncStableID(t *testing.T) {
	pool := newPool(t)
	predicted := machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypePredictedHost)}
	stable := machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}
	if _, err := Create(ctx, pool, nil, predicted.MachineID, hostInit, nil, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	addInterface(t, pool, newSegment(t, pool), predicted, nil, randomMAC(), true, "Data")
	addTopology(t, pool, predicted, `{"machine_type":"x86_64","tpm_ek_certificate":null}`)
	mustExec(t, pool, `INSERT INTO machine_health_history (object_id, health, health_hash) VALUES ($1, '{}', 'h')`, predicted.String())
	mac := randomMAC()
	dpa := `INSERT INTO dpa_interfaces (machine_id, mac_address, device_type, pci_name, interface_type) VALUES ($1, $2::macaddr, 'd', 'p', (SELECT enumlabel FROM pg_enum e JOIN pg_type t ON t.oid = e.enumtypid WHERE t.typname = 'dpa_interface_type' ORDER BY e.enumsortorder LIMIT 1)::dpa_interface_type)`
	mustExec(t, pool, dpa, predicted.String(), mac)

	if _, err := TrySyncStableIDWithCurrentMachineIDForHost(ctx, pool, nil, stable); !IsNotFound(err) {
		t.Errorf("no current id: %v", err)
	}

	var got machinemodel.HostMachineID
	inTx(t, pool, func(tx *sql.Tx) {
		if err := LockRowsForStableIDSync(ctx, tx, predicted); err != nil {
			t.Fatal(err)
		}
		if locked, err := TryLockByIDForUpdate(ctx, pool, predicted.MachineID); err != nil || locked {
			t.Errorf("machine row not locked: %v, %v", locked, err)
		}
		if n := scalar[int](t, pool, "SELECT count(*) FROM (SELECT id FROM machine_interfaces WHERE machine_id = $1 FOR UPDATE SKIP LOCKED) i", predicted.String()); n != 0 {
			t.Errorf("%d interface rows are not locked", n)
		}
		var err error
		if got, err = TrySyncStableIDWithCurrentMachineIDForHost(ctx, tx, &predicted, stable); err != nil {
			t.Fatal(err)
		}
	})
	if got != stable {
		t.Errorf("returned %s, want %s", got, stable)
	}
	for table, column := range map[string]string{
		"machines": "id", "machine_state_history": "object_id", "machine_health_history": "object_id",
		"machine_interfaces": "machine_id", "machine_topologies": "machine_id", "power_options": "host_id", "dpa_interfaces": "machine_id",
	} {
		if n := scalar[int](t, pool, "SELECT count(*) FROM "+table+" WHERE "+column+" = $1", predicted.String()); n != 0 {
			t.Errorf("%s still has %d rows for the predicted id", table, n)
		}
		if n := scalar[int](t, pool, "SELECT count(*) FROM "+table+" WHERE "+column+" = $1", stable.String()); n != 1 {
			t.Errorf("%s has %d rows for the stable id, want 1", table, n)
		}
	}
	// The name was the predicted id, so it follows the rename.
	if name := scalar[string](t, pool, "SELECT name FROM machines WHERE id = $1", stable.String()); name != stable.String() {
		t.Errorf("name = %s", name)
	}
	machine, err := FindOne(ctx, pool, stable.MachineID, MachineSearchConfig{IncludeHistory: true})
	if err != nil || machine == nil || len(machine.History) != 1 || len(machine.Row.Interfaces) != 1 {
		t.Errorf("renamed machine = %+v, %v", machine, err)
	}

	// A repeated call with the stable id returns it and changes nothing.
	before := machineRow(t, pool, stable)
	if again, err := TrySyncStableIDWithCurrentMachineIDForHost(ctx, pool, &stable, stable); err != nil || again != stable {
		t.Errorf("repeated sync = %s, %v", again, err)
	}
	if changed := changedColumns(before, machineRow(t, pool, stable)); len(changed) != 0 {
		t.Errorf("repeated sync changed %v", changed)
	}
	gone := machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}
	if _, err := TrySyncStableIDWithCurrentMachineIDForHost(ctx, pool, &gone, gone); !IsNotFound(err) {
		t.Errorf("repeated sync of a missing machine: %v", err)
	}

	// A name an operator set is kept.
	predicted = machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypePredictedHost)}
	stable = machinemodel.HostMachineID{MachineID: newID(t, machinemodel.MachineTypeHost)}
	if _, err := Create(ctx, pool, nil, predicted.MachineID, ready, &ExpectedMachineData{Metadata: machinemodel.Metadata{Name: "rack3-u12"}}, machinemodel.CurrentStateModelVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := TrySyncStableIDWithCurrentMachineIDForHost(ctx, pool, &predicted, stable); err != nil {
		t.Fatal(err)
	}
	if name := scalar[string](t, pool, "SELECT name FROM machines WHERE id = $1", stable.String()); name != "rack3-u12" {
		t.Errorf("name = %s, want the operator's", name)
	}
}

func TestFindExistingMachine(t *testing.T) {
	pool := newPool(t)
	mh := newManagedHost(t, pool, 0, 0, ready)
	segment := newSegment(t, pool)
	// A prefix no other test uses.
	third := scalar[int](t, pool, "SELECT (random() * 250)::int + 1")
	prefix := "10.213." + itoa(third) + ".0/24"
	relay := mustAddr(t, "10.213."+itoa(third)+".1")
	mustExec(t, pool, "INSERT INTO network_prefixes (segment_id, prefix, gateway, num_reserved) VALUES ($1::uuid, $2::cidr, $3::inet, 1)", segment, prefix, relay.String())
	var mac machinemodel.MAC
	text := randomMAC()
	if err := machinemodel.Unmarshal([]byte(`"`+text+`"`), &mac); err != nil {
		t.Fatal(err)
	}
	addInterface(t, pool, segment, mh.host, nil, text, true, "Data")

	id, found, err := FindExistingMachine(ctx, pool, mac, relay)
	if err != nil || !found || id != mh.host.MachineID {
		t.Errorf("FindExistingMachine = %s, %v, %v", id, found, err)
	}
	// Another relay, outside the segment's prefix.
	if _, found, err := FindExistingMachine(ctx, pool, mac, mustAddr(t, "10.214.0.1")); err != nil || found {
		t.Errorf("other relay: %v, %v", found, err)
	}
	// Another MAC.
	var otherMAC machinemodel.MAC
	_ = machinemodel.Unmarshal([]byte(`"`+randomMAC()+`"`), &otherMAC)
	if _, found, err := FindExistingMachine(ctx, pool, otherMAC, relay); err != nil || found {
		t.Errorf("other MAC: %v, %v", found, err)
	}
	// A BMC interface is not host identity.
	mustExec(t, pool, "UPDATE machine_interfaces SET interface_type = 'Bmc' WHERE mac_address = $1::macaddr", text)
	if _, found, err := FindExistingMachine(ctx, pool, mac, relay); err != nil || found {
		t.Errorf("BMC interface: %v, %v", found, err)
	}
}

func TestGetOrCreate(t *testing.T) {
	pool := newPool(t)
	segment := newSegment(t, pool)
	newInterface := func(primary bool) machinemodel.MachineInterfaceSnapshot {
		t.Helper()
		mac := randomMAC()
		id := scalar[string](t, pool, `INSERT INTO machine_interfaces (segment_id, mac_address, primary_interface, hostname)
			VALUES ($1::uuid, $2::macaddr, $3, $4) RETURNING id::text`, segment, mac, primary, "g-"+mac[9:11]+mac[12:14]+mac[15:])
		uuid, err := machinemodel.ParseUUID(id)
		if err != nil {
			t.Fatal(err)
		}
		return machinemodel.MachineInterfaceSnapshot{ID: uuid}
	}
	association := func(iface machinemodel.MachineInterfaceSnapshot) (machine sql.NullString, kind string) {
		t.Helper()
		if err := pool.QueryRowContext(ctx, "SELECT machine_id, association_type::text FROM machine_interfaces WHERE id = $1::uuid", iface.ID.String()).Scan(&machine, &kind); err != nil {
			t.Fatal(err)
		}
		return machine, kind
	}

	// Old manual discovery path: the machine is created in Created.
	id := newID(t, machinemodel.MachineTypeDpu)
	iface := newInterface(true)
	machine, err := GetOrCreate(ctx, pool, nil, id, iface)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON(t, "controller_state", machineRow(t, pool, id)["controller_state"], `{"state":"created"}`)
	if m, kind := association(iface); machine.ID != id || m.String != id.String() || kind != "Machine" || len(history(t, pool, id)) != 1 {
		t.Errorf("created %s; interface machine %v association %s; history %+v", machine.ID, m, kind, history(t, pool, id))
	}

	// The machine exists: a second interface is associated, nothing is created.
	second := newInterface(false)
	if machine, err := GetOrCreate(ctx, pool, nil, id, second); err != nil || machine.ID != id {
		t.Fatalf("existing machine: %v, %v", machine, err)
	}
	if m, kind := association(second); m.String != id.String() || kind != "Machine" || len(history(t, pool, id)) != 1 {
		t.Errorf("second interface machine %v association %s; history %+v", m, kind, history(t, pool, id))
	}
	// The interface already names this machine: accepted.
	iface.MachineID = &id
	if _, err := GetOrCreate(ctx, pool, nil, id, iface); err != nil {
		t.Errorf("interface already on the machine: %v", err)
	}
	// A second primary interface on the machine is refused by the schema.
	if _, err := GetOrCreate(ctx, pool, nil, id, newInterface(true)); !errors.Is(err, ErrOnePrimaryInterface) {
		t.Errorf("second primary interface: %v", err)
	}

	// The interface names another machine.
	other := newID(t, machinemodel.MachineTypeDpu)
	var internal *InternalError
	if _, err := GetOrCreate(ctx, pool, nil, other, iface); !errors.As(err, &internal) {
		t.Errorf("interface of another machine: %v", err)
	}
	// The interface names a machine that does not exist.
	iface.MachineID = &other
	if _, err := GetOrCreate(ctx, pool, nil, other, iface); !IsNotFound(err) {
		t.Errorf("interface of a missing machine: %v", err)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM machines WHERE id = $1", other.String()); n != 0 {
		t.Errorf("machine created despite the error")
	}
}
