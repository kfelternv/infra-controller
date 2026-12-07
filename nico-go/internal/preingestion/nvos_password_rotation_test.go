package preingestion

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// fakeSwitchManager is a scripted componentmanager.Manager: only the
// password rotation calls are used by preingestion.
type fakeSwitchManager struct {
	componentmanager.Manager
	supports bool
	state    componentmanager.SwitchPasswordRotationState
	jobs     int
	password string
	endpoint componentmanager.SwitchEndpoint
}

func (m *fakeSwitchManager) SupportsPasswordRotation() bool { return m.supports }
func (m *fakeSwitchManager) EnsureSwitchPasswordRotation(_ context.Context, e componentmanager.SwitchEndpoint, password string) (string, error) {
	m.jobs++
	m.endpoint, m.password = e, password
	return fmt.Sprintf("job-%d", m.jobs), nil
}
func (m *fakeSwitchManager) GetSwitchPasswordRotationJobStatus(context.Context, string) (componentmanager.SwitchPasswordRotationState, error) {
	return m.state, nil
}

func switchReport() *explorermodel.EndpointExplorationReport {
	report := hostReport()
	report.Chassis = []explorermodel.Chassis{{ID: "MGX_NVSwitch_0"}}
	return report
}

func TestNvosPasswordRotation(t *testing.T) {
	const (
		bmcIP   = "10.77.31.10"
		bmcMac  = "02:77:31:00:00:10"
		nvosIP  = "10.77.31.11"
		nvosMac = "02:77:31:00:00:11"
	)
	f := newFixture(t, bmcIP, bmcMac, fixtureOptions{report: switchReport()})
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.pool.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	check := explorermodel.PreingestionState{
		State:         explorermodel.PreingestionNvosPasswordRotation,
		RotationState: explorermodel.NvosPasswordRotationState{Kind: explorermodel.NvosRotationCheck},
	}
	f.setState(check)
	stateJSON := func() string {
		raw, err := json.Marshal(f.reload().PreingestionState)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	rotate := func() error {
		endpoint := f.reload()
		return f.m.rotateSwitchNvosPassword(ctx, &endpoint, endpoint.PreingestionState.RotationState)
	}
	wantErr := func(want string) {
		t.Helper()
		if err := rotate(); err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
	wantState := func(want string) {
		t.Helper()
		if got := stateJSON(); got != want {
			t.Fatalf("preingestion state = %s, want %s", got, want)
		}
	}
	checkJSON := stateJSON()

	// Core without a component manager: the endpoint stays in Check.
	wantErr("internal error: NVOS password rotation dependencies are unavailable")
	f.iterate()
	wantState(checkJSON)

	store := secrets.NewMemoryStore()
	manager := &fakeSwitchManager{}
	f.m.componentManager = &ComponentManager{Manager: manager, Credentials: store}
	wantErr("internal error: NVOS password rotation is not supported by the configured backend")
	manager.supports = true

	// No site target published.
	wantErr("internal error: NVOS site password target is missing during preingestion for BMC " + f.mac.String())
	wantState(checkJSON)

	exec("INSERT INTO sitewide_credential_rotation (credential_type, target_version) VALUES ('nvos', 1)")
	t.Cleanup(func() {
		_, _ = f.pool.ExecContext(context.Background(), "DELETE FROM device_credential_rotation WHERE device_mac = $1::macaddr", bmcMac)
		_, _ = f.pool.ExecContext(context.Background(), "DELETE FROM sitewide_credential_rotation WHERE credential_type = 'nvos'")
	})

	// Check claims the rotation and captures the target version.
	f.iterate()
	const rotateNoJob = `{"state":"nvospasswordrotation","rotation_state":{"rotate":{"target_version":1,"job_id":null}}}`
	wantState(rotateNoJob)

	// Rotate needs the expected switch and its NVOS endpoint.
	wantErr("component manager operation failed: not found: switch BMC MAC " + f.mac.String() + " not found in expected inventory")
	exec(`INSERT INTO expected_switches (serial_number, bmc_mac_address, bmc_username, bmc_password, nvos_username, nvos_password)
		VALUES ('SN-PREINGEST-1', $1::macaddr, 'admin', 'pw', 'cumulus', 'factory-pw')`, bmcMac)
	exec(`INSERT INTO expected_switch_nvos_interfaces (mac_address, bmc_mac_address, is_primary) VALUES ($1::macaddr, $2::macaddr, true)`, nvosMac, bmcMac)
	t.Cleanup(func() {
		_, _ = f.pool.ExecContext(context.Background(), "DELETE FROM expected_switch_nvos_interfaces WHERE bmc_mac_address = $1::macaddr", bmcMac)
		_, _ = f.pool.ExecContext(context.Background(), "DELETE FROM expected_switches WHERE bmc_mac_address = $1::macaddr", bmcMac)
	})
	wantErr("component manager operation failed: not found: NVOS MAC or IP not available for BMC " + f.mac.String())
	var segment string
	if err := f.pool.QueryRowContext(ctx, "SELECT segment_id::text FROM machine_interfaces WHERE mac_address = $1::macaddr", bmcMac).Scan(&segment); err != nil {
		t.Fatal(err)
	}
	var iface string
	if err := f.pool.QueryRowContext(ctx, `INSERT INTO machine_interfaces
		(segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
		VALUES ($1::uuid, $2::macaddr, true, 'nvos-preingest-1', 'None', 'Data') RETURNING id::text`, segment, nvosMac).Scan(&iface); err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1::uuid, $2::inet)", iface, nvosIP)

	// The captured target version has no stored credential yet.
	wantErr("internal error: NVOS target credential version 1 is missing")
	if err := store.SetCredentials(ctx, secrets.SwitchNvosSiteAdminForVersion(1), secrets.NewCredentials("site", "Site-Nvos-Passw0rd!")); err != nil {
		t.Fatal(err)
	}

	f.iterate()
	wantState(`{"state":"nvospasswordrotation","rotation_state":{"rotate":{"target_version":1,"job_id":"job-1"}}}`)
	if manager.password != "Site-Nvos-Passw0rd!" || manager.endpoint.NvosIP.String() != nvosIP ||
		manager.endpoint.NvosCredentials != secrets.NewCredentials("cumulus", "factory-pw") {
		t.Fatalf("submitted password %q endpoint %+v", manager.password, manager.endpoint)
	}

	manager.state = componentmanager.PasswordRotationPending
	f.iterate()
	wantState(`{"state":"nvospasswordrotation","rotation_state":{"rotate":{"target_version":1,"job_id":"job-1"}}}`)

	// A failed job drops the job id; the same target is submitted again.
	manager.state = componentmanager.PasswordRotationFailed
	f.iterate()
	wantState(rotateNoJob)
	f.iterate()
	wantState(`{"state":"nvospasswordrotation","rotation_state":{"rotate":{"target_version":1,"job_id":"job-2"}}}`)

	// Completion stores the per-switch credential, records the version and
	// moves on to the firmware checks.
	manager.state = componentmanager.PasswordRotationCompleted
	if err := rotate(); err != nil {
		t.Fatal(err)
	}
	wantState(`{"state":"checkfirmware"}`)
	got, err := store.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: f.mac})
	if err != nil || got == nil || *got != secrets.NewCredentials("cumulus", "Site-Nvos-Passw0rd!") {
		t.Fatalf("per-switch NVOS credential = %v, %v", got, err)
	}
	var current sql.NullInt32
	if err := f.pool.QueryRowContext(ctx, "SELECT current_version FROM device_credential_rotation WHERE credential_type = 'nvos' AND device_mac = $1::macaddr", bmcMac).Scan(&current); err != nil || current.Int32 != 1 {
		t.Fatalf("device current_version = %v, %v", current, err)
	}

	// A later Check for the same BMC sees the confirmed version and skips.
	f.setState(check)
	if err := rotate(); err != nil {
		t.Fatal(err)
	}
	wantState(`{"state":"checkfirmware"}`)
	if manager.jobs != 2 {
		t.Errorf("submissions = %d, want 2", manager.jobs)
	}
}
