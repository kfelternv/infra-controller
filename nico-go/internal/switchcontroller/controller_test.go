package switchcontroller

import (
	"encoding/json"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// The JSON forms are serde's for SwitchControllerState
// (crates/api-model/src/switch/mod.rs).
func TestStateJSONRoundTrip(t *testing.T) {
	for _, text := range []string{
		`{"state":"created"}`,
		`{"state":"initializing","initializing_state":"WaitForOsMachineInterface"}`,
		`{"state":"configuring","config_state":{"DisableMtls":{"disable_mtls":"Start"}}}`,
		`{"state":"configuring","config_state":{"DisableMtls":{"disable_mtls":{"WaitForComplete":{"job_id":"j1"}}}}}`,
		`{"state":"configuring","config_state":{"ConfigureCertificate":{"configure_certificate":"Start"}}}`,
		`{"state":"configuring","config_state":{"ConfigureCertificate":{"configure_certificate":{"WaitForComplete":{"job_id":"j2"}}}}}`,
		`{"state":"configuring","config_state":"RotateOsPassword"}`,
		`{"state":"fetchinfo"}`,
		`{"state":"validating","validating_state":"ValidationComplete"}`,
		`{"state":"bomvalidating","bom_validating_state":"BomValidationComplete"}`,
		`{"state":"ready"}`,
		`{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}`,
		`{"state":"rotatingbmc","retry_count":0}`,
		`{"state":"reprovisioning","reprovisioning_state":"WaitingForNVOSUpgrade"}`,
		`{"state":"error","cause":"boom"}`,
		`{"state":"deleting"}`,
	} {
		var state State
		if err := json.Unmarshal([]byte(text), &state); err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		out, err := json.Marshal(state)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		var a, b any
		_ = json.Unmarshal([]byte(text), &a)
		_ = json.Unmarshal(out, &b)
		if ja, jb := mustJSON(a), mustJSON(b); ja != jb {
			t.Errorf("round trip of %s gave %s", text, out)
		}
	}
	for _, text := range []string{`{"state":"nope"}`, `{"state":"configuring","config_state":"Nope"}`, `{}`} {
		var state State
		if err := json.Unmarshal([]byte(text), &state); err == nil {
			t.Errorf("%s: expected an error", text)
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

const (
	stInitializing  = `{"state":"initializing","initializing_state":"WaitForOsMachineInterface"}`
	stDisableStart  = `{"state":"configuring","config_state":{"DisableMtls":{"disable_mtls":"Start"}}}`
	stCertStart     = `{"state":"configuring","config_state":{"ConfigureCertificate":{"configure_certificate":"Start"}}}`
	stRotate        = `{"state":"configuring","config_state":"RotateOsPassword"}`
	stFetchInfo     = `{"state":"fetchinfo"}`
	stValidating    = `{"state":"validating","validating_state":"ValidationComplete"}`
	stBomValidating = `{"state":"bomvalidating","bom_validating_state":"BomValidationComplete"}`
	stReady         = `{"state":"ready"}`
)

// Core without a component manager: every Configuring step is skipped and a
// switch whose NVOS interface exists walks to Ready.
func TestBringUpWithoutComponentManager(t *testing.T) {
	f := newFixture(t, nil)
	s := f.newSwitch(switchOptions{rackID: ptr("rack-" + tag())})

	s.step(stInitializing)

	// No NVOS machine interface yet: wait, state unchanged.
	s.step(stInitializing)
	s.requireOutcomeContains("primary NVOS interface not yet associated (0/1 ports associated), waiting")

	s.addInterfaces()
	s.step(stDisableStart)
	if got := scalar[string](f, "SELECT switch_id FROM machine_interfaces WHERE id = $1::uuid", s.nvosIface); got != s.id.String() {
		t.Fatalf("NVOS interface switch_id = %q", got)
	}
	s.step(stCertStart)
	s.step(stRotate)
	s.step(stFetchInfo)
	s.step(stValidating)
	s.step(stBomValidating)
	s.step(stReady)
	s.step(stReady)

	if n := scalar[int](f, "SELECT count(*) FROM switch_state_history WHERE object_id = $1", s.id.String()); n != 8 {
		t.Errorf("switch_state_history rows = %d, want 8", n)
	}
	if n := scalar[int](f, "SELECT count(*) FROM switch_health_history WHERE object_id = $1", s.id.String()); n == 0 {
		t.Errorf("no switch_health_history row")
	}
	if got := s.rotation(); got != "none" {
		t.Errorf("rotation row = %s", got)
	}
}

func TestInitializingErrors(t *testing.T) {
	f := newFixture(t, nil)
	s := f.newSwitch(switchOptions{noBmcMac: true})
	s.step(stInitializing)
	s.step(`{"state":"error","cause":"No BMC MAC address on switch"}`)

	// The NVOS MAC already belongs to another switch.
	other := f.newSwitch(switchOptions{})
	s2 := f.newSwitch(switchOptions{state: initializingState()})
	s2.addInterfaces()
	f.exec("UPDATE machine_interfaces SET switch_id = $1, association_type = 'Switch' WHERE id = $2::uuid", other.id.String(), s2.nvosIface)
	mac, _ := nettype.ParseMAC(s2.nvosMac)
	s2.step(`{"state":"error","cause":"NVOS MAC ` + mac.String() + ` already associated with switch ` + other.id.String() + `"}`)
}

// With a component manager that supports rotation (Core's RMS backend) and
// an NVOS site target: mTLS disable, certificate configuration and the NVOS
// password rotation run as jobs.
func TestBringUpWithComponentManager(t *testing.T) {
	m := &fakeManager{supportsRotation: true}
	f := newFixture(t, m)
	if _, err := f.pool.ExecContext(bg, "INSERT INTO sitewide_credential_rotation (credential_type, target_version) VALUES ('nvos', 1)"); err != nil {
		// Tests share the database: the target may exist already.
		if n := scalar[int](f, "SELECT target_version FROM sitewide_credential_rotation WHERE credential_type = 'nvos'"); n != 1 {
			t.Fatal(err)
		}
	}
	site := secrets.Credentials{Username: "ignored", Password: "Site-Nvos-Passw0rd!"}
	if err := f.store.SetCredentials(bg, secrets.SwitchNvosSiteAdminForVersion(1), site); err != nil {
		t.Fatal(err)
	}
	s := f.newSwitch(switchOptions{state: initializingState(), rackID: ptr("rack-" + tag()),
		nvosUsername: ptr("cumulus"), nvosPassword: ptr("factory-pw")})
	s.addInterfaces()
	bmcMac, _ := nettype.ParseMAC(s.bmcMac)
	adminKey := secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac}

	s.step(stDisableStart)

	// DisableMtls Start restores the per-switch credential from the
	// expected switch, then submits the job.
	s.step(`{"state":"configuring","config_state":{"DisableMtls":{"disable_mtls":{"WaitForComplete":{"job_id":"disable-1"}}}}}`)
	if got, _ := f.store.GetCredentials(bg, adminKey); got == nil || got.Username != "cumulus" || got.Password != "factory-pw" {
		t.Fatalf("per-switch NVOS credential = %v", got)
	}
	m.disableStatus.State = componentmanager.MtlsDisablePending
	s.step(`{"state":"configuring","config_state":{"DisableMtls":{"disable_mtls":{"WaitForComplete":{"job_id":"disable-1"}}}}}`)
	s.requireOutcomeContains("switch mTLS-disable job disable-1 in progress")
	m.disableStatus.State = componentmanager.MtlsDisableCompleted
	s.step(stCertStart)

	m.certStatus.State = componentmanager.CertificateInProgress
	s.step(`{"state":"configuring","config_state":{"ConfigureCertificate":{"configure_certificate":{"WaitForComplete":{"job_id":"cert-2"}}}}}`)
	// A non-primary switch does not get the primary-only services.
	if len(m.lastServices) != 2 || m.lastServices[0] != 1 || m.lastServices[1] != 4 {
		t.Errorf("certificate services = %v, want [1 4]", m.lastServices)
	}
	s.step(`{"state":"configuring","config_state":{"ConfigureCertificate":{"configure_certificate":{"WaitForComplete":{"job_id":"cert-2"}}}}}`)
	s.requireOutcomeContains("switch certificate job cert-2 in progress")
	m.certStatus.State = componentmanager.CertificateCompleted
	s.step(stRotate)

	// Stage and submit.
	s.step(stRotate)
	s.requireOutcomeContains("NVOS job rotate-3 was submitted")
	if got := s.rotation(); got != "current= rotating=1 job=rotate-3 attempts=1 error=" {
		t.Fatalf("rotation = %s", got)
	}
	if m.lastPassword != site.Password || m.lastEndpoint.NvosIP.String() != s.nvosIP || m.lastEndpoint.NvosCredentials.Password != "factory-pw" {
		t.Errorf("rotation request password %q endpoint %+v", m.lastPassword, m.lastEndpoint)
	}

	// The job is pending, then fails: the attempt is retried with a new job.
	m.rotationState = componentmanager.PasswordRotationPending
	s.step(stRotate)
	s.requireOutcomeContains("NVOS job rotate-3 is still in progress")
	m.rotationState = componentmanager.PasswordRotationFailed
	s.step(stRotate)
	s.requireOutcomeContains("NVOS job rotate-4 was submitted")
	if got := s.rotation(); got != "current= rotating=1 job=rotate-4 attempts=2 error=" {
		t.Fatalf("rotation = %s", got)
	}

	// The job completes: the per-switch credential becomes the target and
	// the device converges.
	m.rotationState = componentmanager.PasswordRotationCompleted
	s.step(stFetchInfo)
	if got := s.rotation(); got != "current=1 rotating= job= attempts=2 error=" {
		t.Fatalf("rotation = %s", got)
	}
	if got, _ := f.store.GetCredentials(bg, adminKey); got == nil || got.Username != "cumulus" || got.Password != site.Password {
		t.Fatalf("per-switch NVOS credential after rotation = %v", got)
	}

	// FetchInfo stores slot and tray.
	m.slotAndTray = []componentmanager.SwitchSlotAndTrayResult{{BmcMac: bmcMac, SlotNumber: ptr(int32(7)), TrayIndex: ptr(int32(2))}}
	s.step(stValidating)
	if got := scalar[string](f, "SELECT slot_number::text || '/' || tray_index::text FROM switches WHERE id = $1", s.id.String()); got != "7/2" {
		t.Errorf("slot/tray = %s", got)
	}
	s.step(stBomValidating)
	s.step(stReady)
	// Converged: Ready stays Ready.
	s.step(stReady)

	// A newer site target sends Ready back to RotateOsPassword.
	f.exec("UPDATE sitewide_credential_rotation SET target_version = 2 WHERE credential_type = 'nvos'")
	s.step(stRotate)
	f.exec("UPDATE sitewide_credential_rotation SET target_version = 1 WHERE credential_type = 'nvos'")
}

// A submission the backend rejects is recorded and surfaces as a handler
// error; the recorded error then holds the switch in a wait.
func TestRotationRejectedBeforeDispatch(t *testing.T) {
	m := &fakeManager{supportsRotation: true,
		rotationErr: componentmanager.NewError(componentmanager.ErrRejectedBeforeDispatch, "bad node")}
	f := newFixture(t, m)
	_, _ = f.pool.ExecContext(bg, "INSERT INTO sitewide_credential_rotation (credential_type, target_version) VALUES ('nvos', 1)")
	if err := f.store.SetCredentials(bg, secrets.SwitchNvosSiteAdminForVersion(1), secrets.Credentials{Username: "x", Password: "Site-Nvos-Passw0rd!"}); err != nil {
		t.Fatal(err)
	}
	s := f.newSwitch(switchOptions{state: configuringState(ConfiguringRotateOsPassword, JobState{}),
		nvosUsername: ptr("cumulus"), nvosPassword: ptr("factory-pw")})
	s.addInterfaces()
	f.exec("UPDATE machine_interfaces SET switch_id = $1, association_type = 'Switch' WHERE id = $2::uuid", s.id.String(), s.nvosIface)

	s.step(stRotate)
	s.requireOutcomeContains("NVOS submission is not retryable without correction: bad node")
	if got := s.rotation(); got != "current= rotating=1 job= attempts=1 error=component-manager rejected the NVOS password request" {
		t.Fatalf("rotation = %s", got)
	}
	s.step(stRotate)
	s.requireOutcomeContains("component-manager rejected the NVOS password request")
	if len(m.calls) != 1 {
		t.Errorf("manager calls = %v, want one submission", m.calls)
	}
}

func TestReadyBranches(t *testing.T) {
	f := newFixture(t, nil)

	// Deletion: Ready -> Deleting -> row removed.
	s := f.newSwitch(switchOptions{state: State{Kind: StateReady}})
	f.exec("UPDATE switches SET deleted = now() WHERE id = $1", s.id.String())
	s.step(`{"state":"deleting"}`)
	f.run(s.id)
	if n := scalar[int](f, "SELECT count(*) FROM switches WHERE id = $1", s.id.String()); n != 0 {
		t.Errorf("switch row not deleted")
	}

	// Decommission request: cleared with the transition; the state itself
	// is not ported and says so.
	s = f.newSwitch(switchOptions{state: State{Kind: StateReady}})
	f.exec("UPDATE switches SET decommission_requested = true WHERE id = $1", s.id.String())
	s.step(`{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}`)
	if scalar[bool](f, "SELECT decommission_requested FROM switches WHERE id = $1", s.id.String()) {
		t.Errorf("decommission_requested not cleared")
	}
	s.step(`{"state":"decommissioning","decommissioning_state":{"state":"suppressingsiteexplorer"}}`)
	s.requireOutcomeContains("not ported to nico-go: switch-controller decommissioning.rs::handle_decommissioning")

	// Reprovisioning with an unknown initiator: request cleared, Error.
	s = f.newSwitch(switchOptions{state: State{Kind: StateReady}})
	f.exec(`UPDATE switches SET switch_reprovisioning_requested = '{"requested_at":"2026-01-01T00:00:00Z","initiator":"someone"}'::jsonb WHERE id = $1`, s.id.String())
	s.step(`{"state":"error","cause":"unknown initiator for switch reprovisioning request: someone"}`)
	if !scalar[bool](f, "SELECT switch_reprovisioning_requested IS NULL FROM switches WHERE id = $1", s.id.String()) {
		t.Errorf("switch_reprovisioning_requested not cleared")
	}

	// Rack reprovisioning: enters ReProvisioning, which is not ported.
	s = f.newSwitch(switchOptions{state: State{Kind: StateReady}})
	f.exec(`UPDATE switches SET switch_reprovisioning_requested = '{"requested_at":"2026-01-01T00:00:00Z","initiator":"rack-r1"}'::jsonb WHERE id = $1`, s.id.String())
	s.step(`{"state":"reprovisioning","reprovisioning_state":"WaitingForRackFirmwareUpgrade"}`)
	s.step(`{"state":"reprovisioning","reprovisioning_state":"WaitingForRackFirmwareUpgrade"}`)
	s.requireOutcomeContains("not ported to nico-go: switch-controller reprovisioning.rs::handle_reprovisioning")

	// An operator-requested BMC rotation: enters RotatingBmc, not ported.
	s = f.newSwitch(switchOptions{state: State{Kind: StateReady}})
	f.exec("UPDATE switches SET bmc_credential_rotation_requested = true WHERE id = $1", s.id.String())
	s.step(`{"state":"rotatingbmc","retry_count":0}`)
	s.step(`{"state":"rotatingbmc","retry_count":0}`)
	s.requireOutcomeContains("not ported to nico-go: switch-controller rotating_bmc.rs::handle_rotating_bmc")
}
