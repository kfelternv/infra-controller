package rackcontroller

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// fakeRackManager is a componentmanager.RackManager that records what the
// rack handler sends and answers with what the test set.
type fakeRackManager struct {
	certEndpoints [][]componentmanager.SwitchCertificateEndpoint
	certServices  [][]int32
	certJobID     string
	certErr       error

	certStatus    componentmanager.ConfigureSwitchCertificateJobStatus
	certStatusErr error

	fabricEndpoints [][]componentmanager.SwitchEndpoint
	fabricTopology  []string
	fabricJobID     string
	fabricErr       error

	fabricJob    *componentmanager.ScaleUpFabricManagerJobStatus
	fabricJobErr error

	fabricStatus    componentmanager.ScaleUpFabricStatus
	fabricStatusErr error

	serviceStatuses componentmanager.ScaleUpFabricServiceStatuses
	serviceErr      error
}

var _ componentmanager.RackManager = (*fakeRackManager)(nil)

func (m *fakeRackManager) BatchConfigureSwitchCertificate(_ context.Context, endpoints []componentmanager.SwitchCertificateEndpoint, _ *string, services []int32) (string, error) {
	m.certEndpoints = append(m.certEndpoints, endpoints)
	m.certServices = append(m.certServices, services)
	return m.certJobID, m.certErr
}

func (m *fakeRackManager) GetConfigureSwitchCertificateJobStatus(context.Context, string) (componentmanager.ConfigureSwitchCertificateJobStatus, error) {
	return m.certStatus, m.certStatusErr
}

func (m *fakeRackManager) ConfigureScaleUpFabricManager(_ context.Context, endpoints []componentmanager.SwitchEndpoint, topology string) (string, error) {
	m.fabricEndpoints = append(m.fabricEndpoints, endpoints)
	m.fabricTopology = append(m.fabricTopology, topology)
	return m.fabricJobID, m.fabricErr
}

func (m *fakeRackManager) GetScaleUpFabricManagerJobStatus(context.Context, string) (*componentmanager.ScaleUpFabricManagerJobStatus, error) {
	return m.fabricJob, m.fabricJobErr
}

func (m *fakeRackManager) GetScaleUpFabricStatus(context.Context, []componentmanager.SwitchEndpoint) (componentmanager.ScaleUpFabricStatus, error) {
	return m.fabricStatus, m.fabricStatusErr
}

func (m *fakeRackManager) BatchGetScaleUpFabricServiceStatus(context.Context, []componentmanager.SwitchEndpoint) (componentmanager.ScaleUpFabricServiceStatuses, error) {
	return m.serviceStatuses, m.serviceErr
}

const testTopology = "gb200_nvl72r1_c2g4_topology"

// nmxFixture is a fixture whose services have a fake component manager and
// an in-memory credential store, and whose test profile names a rack
// hardware topology.
type nmxFixture struct {
	*fixture
	manager *fakeRackManager
	store   *secrets.MemoryCredentialStore
}

func newNmxFixture(t *testing.T) *nmxFixture {
	t.Helper()
	f := newFixture(t)
	topology := testTopology
	profile := f.site.RackProfiles[testProfile]
	profile.RackHardwareTopology = &topology
	f.site.RackProfiles[testProfile] = profile
	manager := &fakeRackManager{certJobID: "cert-1", fabricJobID: "fm-1"}
	store := secrets.NewMemoryStore()
	f.services.ComponentManager = manager
	f.services.Credentials = store
	return &nmxFixture{fixture: f, manager: manager, store: store}
}

// nmxSwitch is a rack switch with its expected switch, interfaces and
// credentials.
type nmxSwitch struct {
	id      string
	bmcMac  nettype.MAC
	nvosMac nettype.MAC
	nvosIP  string
}

type nmxSwitchOptions struct {
	// noNvosInterface leaves out the NVOS port of the expected switch.
	noNvosInterface bool
	// noNvosCredentials leaves out the SwitchNvosAdmin secret.
	noNvosCredentials bool
}

// addNmxSwitch inserts a ready switch of the rack the way ingestion leaves
// it: an expected switch with one primary NVOS port, the BMC and NVOS
// machine interfaces with addresses, and the per-device secrets.
func (f *nmxFixture) addNmxSwitch(r *testRack, o nmxSwitchOptions) nmxSwitch {
	f.t.Helper()
	switchID, err := explorermodel.SwitchIDFromHardwareInfo("SN"+tag(), "nvidia", "nmx")
	if err != nil {
		f.t.Fatal(err)
	}
	mustMAC := func() nettype.MAC {
		mac, err := nettype.ParseMAC(randomMAC())
		if err != nil {
			f.t.Fatal(err)
		}
		return mac
	}
	s := nmxSwitch{id: switchID.String(), bmcMac: mustMAC(), nvosMac: mustMAC(), nvosIP: randomIP().String()}
	f.exec(`INSERT INTO expected_switches (serial_number, bmc_mac_address, bmc_username, bmc_password, rack_id)
		VALUES ($1, $2::macaddr, 'admin', 'pw', $3)`, "SN"+tag(), s.bmcMac.String(), r.id.String())
	if !o.noNvosInterface {
		f.exec(`INSERT INTO expected_switch_nvos_interfaces (mac_address, bmc_mac_address, is_primary) VALUES ($1::macaddr, $2::macaddr, true)`,
			s.nvosMac.String(), s.bmcMac.String())
	}
	f.exec(`INSERT INTO switches (id, name, config, controller_state, bmc_mac_address, rack_id)
		VALUES ($1, $1, $2::jsonb, $3::jsonb, $4::macaddr, $5)`,
		s.id, `{"name":"`+s.id+`","enable_nmxc":false,"fabric_manager_config":null}`, switchReady, s.bmcMac.String(), r.id.String())

	segment := scalar[string](f.fixture,
		"INSERT INTO network_segments (name, version, network_segment_type) VALUES ($1, $2, 'underlay') RETURNING id::text",
		"rk-seg-"+tag(), configversion.Initial())
	add := func(mac, ip, kind string) {
		id := scalar[string](f.fixture, `INSERT INTO machine_interfaces
			(segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
			VALUES ($1::uuid, $2::macaddr, true, $3, 'None'::association_type, $4::interface_type) RETURNING id::text`,
			segment, mac, "rk-"+tag(), kind)
		f.exec("INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1::uuid, $2::inet)", id, ip)
	}
	add(s.bmcMac.String(), randomIP().String(), "Bmc")
	add(s.nvosMac.String(), s.nvosIP, "Data")

	if err := f.store.SetCredentials(bg, secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: s.bmcMac}},
		secrets.NewCredentials("root", "bmc-pw")); err != nil {
		f.t.Fatal(err)
	}
	if !o.noNvosCredentials {
		if err := f.store.SetCredentials(bg, secrets.SwitchNvosAdmin{BmcMacAddress: s.bmcMac},
			secrets.NewCredentials("nvos", "nvos-pw")); err != nil {
			f.t.Fatal(err)
		}
	}
	return s
}

func nmxState(kind NmxKind, job string) State {
	return maintenanceState(MaintenanceState{Kind: MaintenanceConfigureNmxCluster, ConfigureNmxCluster: ConfigureNmxClusterState{Kind: kind, JobID: job}})
}

func maintenanceErrorState(cause string) State {
	return StateError{Cause: cause, RecoveryPolicy: RecoveryMaintenanceRequestRequired}
}

func strptr(s string) *string { return &s }

// fabricStatusFor reports primary as the only enabled switch.
func fabricStatusFor(primary string, switches ...nmxSwitch) componentmanager.ScaleUpFabricStatus {
	statuses := []componentmanager.ScaleUpFabricSwitchStatus{}
	for _, s := range switches {
		statuses = append(statuses, componentmanager.ScaleUpFabricSwitchStatus{NodeID: s.id, Enabled: s.id == primary})
	}
	return componentmanager.ScaleUpFabricStatus{Switches: &statuses}
}

func serviceStatusesFor(switches ...nmxSwitch) componentmanager.ScaleUpFabricServiceStatuses {
	out := componentmanager.ScaleUpFabricServiceStatuses{ServiceStatuses: map[string]componentmanager.FabricManagerStatus{}}
	for _, s := range switches {
		out.ServiceStatuses[s.id] = componentmanager.FabricManagerStatus{
			FabricManagerState: componentmanager.FabricManagerOk,
			AdditionInfo:       strptr(componentmanager.ControlPlaneStateConfigured),
		}
	}
	return out
}

func (f *nmxFixture) isPrimary(s nmxSwitch) bool {
	return scalar[bool](f.fixture, "SELECT is_primary FROM switches WHERE id = $1", s.id)
}

// A rack without a firmware object goes from Created to Ready through the
// switch certificate job, the RMS v2 fabric manager job, the verification of
// the primary RMS selected and the primary's telemetry certificate.
func TestIngestionWithComponentManagerReachesReady(t *testing.T) {
	f := newNmxFixture(t)
	r := f.newRack(testProfile, StateCreated{}, "")
	a := f.addNmxSwitch(r, nmxSwitchOptions{})
	b := f.addNmxSwitch(r, nmxSwitchOptions{})

	r.wantState(r.run(), StateDiscovering{})
	r.wantState(r.run(), firmwareStartState)
	r.wantState(r.run(), nvosStartState)
	r.wantState(r.run(), nmxStartState)

	// Start: both switches' NVOS endpoints, the NVUE API service only.
	r.wantState(r.run(), nmxState(NmxWaitForSwitchCertificateJob, "cert-1"))
	if len(f.manager.certEndpoints) != 1 || len(f.manager.certEndpoints[0]) != 2 {
		t.Fatalf("certificate submissions %+v, want one with two endpoints", f.manager.certEndpoints)
	}
	if !reflect.DeepEqual(f.manager.certServices[0], []int32{1}) {
		t.Errorf("certificate services %v, want [1]", f.manager.certServices[0])
	}
	byBmcMac := map[nettype.MAC]componentmanager.SwitchCertificateEndpoint{}
	for _, endpoint := range f.manager.certEndpoints[0] {
		byBmcMac[endpoint.BmcMac] = endpoint
	}
	for _, s := range []nmxSwitch{a, b} {
		endpoint, ok := byBmcMac[s.bmcMac]
		if !ok {
			t.Fatalf("no certificate endpoint for switch %s", s.id)
		}
		if endpoint.NvosMac != s.nvosMac || endpoint.NvosIP.String() != s.nvosIP ||
			endpoint.NvosCredentials != secrets.NewCredentials("nvos", "nvos-pw") {
			t.Errorf("certificate endpoint of %s: %+v", s.id, endpoint)
		}
	}

	f.manager.certStatus.State = componentmanager.CertificateInProgress
	r.wantWait(r.run(), "Switch certificate job cert-1 is InProgress")

	// Certificates done: the full inventory is submitted to RMS.
	f.manager.certStatus.State = componentmanager.CertificateCompleted
	r.wantState(r.run(), nmxState(NmxWaitForScaleUpFabricManagerJob, "fm-1"))
	if !reflect.DeepEqual(f.manager.fabricTopology, []string{testTopology}) {
		t.Errorf("fabric manager topology %v", f.manager.fabricTopology)
	}
	if len(f.manager.fabricEndpoints) != 1 || len(f.manager.fabricEndpoints[0]) != 2 {
		t.Fatalf("fabric manager submissions %+v", f.manager.fabricEndpoints)
	}
	for _, endpoint := range f.manager.fabricEndpoints[0] {
		if endpoint.BmcCredentials != secrets.NewCredentials("root", "bmc-pw") ||
			endpoint.NvosCredentials != secrets.NewCredentials("nvos", "nvos-pw") {
			t.Errorf("fabric manager endpoint credentials: %+v", endpoint)
		}
	}

	f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobPending, Description: "running"}
	r.wantWait(r.run(), "ConfigureScaleUpFabricManager job fm-1 is running")

	// Job done: RMS reports switch b as the primary.
	f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobCompleted}
	f.manager.fabricStatus = fabricStatusFor(b.id, a, b)
	f.manager.serviceStatuses = serviceStatusesFor(a, b)
	f.manager.certJobID = "cert-2"
	r.wantState(r.run(), nmxState(NmxWaitForPrimarySwitchCertificateJob, "cert-2"))
	if f.isPrimary(a) || !f.isPrimary(b) {
		t.Errorf("is_primary a=%v b=%v, want b only", f.isPrimary(a), f.isPrimary(b))
	}
	status := scalar[string](f.fixture, "SELECT fabric_manager_status::text FROM switches WHERE id = $1", a.id)
	if want := `{"reason": null, "addition_info": "CONTROL_PLANE_STATE_CONFIGURED", "error_message": null, "fabric_manager_state": "ok"}`; status != want {
		t.Errorf("fabric_manager_status %s, want %s", status, want)
	}
	if len(f.manager.certEndpoints) != 2 || len(f.manager.certEndpoints[1]) != 1 || f.manager.certEndpoints[1][0].BmcMac != b.bmcMac {
		t.Fatalf("primary certificate submission %+v, want switch b alone", f.manager.certEndpoints)
	}
	if !reflect.DeepEqual(f.manager.certServices[1], []int32{2}) {
		t.Errorf("primary certificate services %v, want [2]", f.manager.certServices[1])
	}

	f.manager.certStatus.State = componentmanager.CertificateStarted
	r.wantWait(r.run(), "Switch certificate job cert-2 is Started")
	f.manager.certStatus.State = componentmanager.CertificateCompleted
	r.wantState(r.run(), completedState)

	r.wantState(r.run(), pendingState)
	got := r.run()
	r.wantState(got, StateReady{})
	if got.Config.IngestionInProgress {
		t.Error("ingestion_in_progress is still set in Ready")
	}
}

// With switch_mtls_services configured without scale_up_fabric_telemetry the
// primary's telemetry certificate is not bound; the interface service is
// added to the first certificate submission when it is configured.
func TestNmxClusterConfiguredMtlsServices(t *testing.T) {
	f := newNmxFixture(t)
	f.services.SwitchMtlsServices = []componentmanager.SwitchMtlsService{
		componentmanager.SwitchMtlsNvueAPI, componentmanager.SwitchMtlsScaleUpFabricTelemetryInterface,
	}
	r := f.newRack(testProfile, nmxStartState, "")
	a := f.addNmxSwitch(r, nmxSwitchOptions{})

	r.wantState(r.run(), nmxState(NmxWaitForSwitchCertificateJob, "cert-1"))
	if !reflect.DeepEqual(f.manager.certServices, [][]int32{{1, 4}}) {
		t.Errorf("certificate services %v, want [[1 4]]", f.manager.certServices)
	}

	f.manager.certStatus.State = componentmanager.CertificateCompleted
	r.wantState(r.run(), nmxState(NmxWaitForScaleUpFabricManagerJob, "fm-1"))

	f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobCompleted}
	f.manager.fabricStatus = fabricStatusFor(a.id, a)
	f.manager.serviceStatuses = serviceStatusesFor(a)
	r.wantState(r.run(), completedState)
	if !f.isPrimary(a) {
		t.Error("the primary was not persisted with the transition")
	}
	if len(f.manager.certEndpoints) != 1 {
		t.Errorf("%d certificate submissions, want the first only", len(f.manager.certEndpoints))
	}
}

// The checks start_configure_nmx_cluster makes before and at submission.
func TestNmxClusterStartFailures(t *testing.T) {
	cmError := func(kind componentmanager.ErrorKind, message string) error {
		return componentmanager.NewError(kind, "%s", message)
	}
	jobID := "rms-7"
	failure := &componentmanager.SwitchCertificateFailure{JobID: &jobID, NodeFailures: []componentmanager.SwitchCertificateNodeFailure{
		{NodeID: "node-1", Message: "refused"},
	}}

	t.Run("no switches", func(t *testing.T) {
		f := newNmxFixture(t)
		r := f.newRack(testProfile, nmxStartState, "")
		r.wantState(r.run(), completedState)
		if len(f.manager.certEndpoints) != 0 {
			t.Error("a certificate job was submitted for a rack without switches")
		}
	})
	t.Run("switch without NVOS endpoint", func(t *testing.T) {
		f := newNmxFixture(t)
		r := f.newRack(testProfile, nmxStartState, "")
		s := f.addNmxSwitch(r, nmxSwitchOptions{noNvosInterface: true})
		r.wantState(r.run(), maintenanceErrorState("switch "+s.id+" has no usable NVOS endpoint for ConfigureSwitchCertificate"))
	})
	t.Run("switch without NVOS credentials", func(t *testing.T) {
		f := newNmxFixture(t)
		r := f.newRack(testProfile, nmxStartState, "")
		s := f.addNmxSwitch(r, nmxSwitchOptions{noNvosCredentials: true})
		r.wantState(r.run(), maintenanceErrorState("switch "+s.id+" is missing NVOS credentials for ConfigureSwitchCertificate"))
	})
	t.Run("unknown profile", func(t *testing.T) {
		f := newNmxFixture(t)
		r := f.newRack("", nmxStartState, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		r.wantState(r.run(), maintenanceErrorState("rack profile is missing or unknown; cannot configure switch certificates"))
	})
	t.Run("profile without topology", func(t *testing.T) {
		f := newNmxFixture(t)
		profile := f.site.RackProfiles[testProfile]
		profile.RackHardwareTopology = nil
		f.site.RackProfiles[testProfile] = profile
		r := f.newRack(testProfile, nmxStartState, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		r.wantState(r.run(), maintenanceErrorState("rack profile '"+testProfile+"' does not define rack_hardware_topology"))
	})
	t.Run("rejected before dispatch", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certErr = cmError(componentmanager.ErrRejectedBeforeDispatch, "no RMS identity")
		r := f.newRack(testProfile, nmxStartState, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		got := r.run()
		r.wantState(got, nmxStartState)
		r.wantError(got, "failed to advance state: unable to prepare rack switch certificate configuration: no RMS identity")
	})
	t.Run("submission failed", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certErr = &componentmanager.Error{
			Kind: componentmanager.ErrSwitchCertificateSubmission, Summary: "1 of 1 nodes failed", Failure: failure,
			Message: "1 of 1 nodes failed; " + failure.String(),
		}
		r := f.newRack(testProfile, nmxStartState, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		r.wantState(r.run(), StateError{
			Cause: "switch certificate submission failed: 1 of 1 nodes failed; RMS job ID: rms-7",
			CertificateFailure: &SwitchCertificateFailure{JobID: &jobID, NodeFailures: []SwitchCertificateNodeFailure{
				{NodeID: "node-1", Message: "refused"},
			}},
			RecoveryPolicy: RecoveryMaintenanceRequestRequired,
		})
	})
	t.Run("submission error", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certErr = cmError(componentmanager.ErrUnavailable, "rms down")
		r := f.newRack(testProfile, nmxStartState, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		r.wantState(r.run(), maintenanceErrorState("Unable to submit rack switch certificate configuration: backend unavailable: rms down"))
	})
}

// The outcomes of polling the two RMS jobs.
func TestNmxClusterJobPolling(t *testing.T) {
	cmError := func(kind componentmanager.ErrorKind, message string) error {
		return componentmanager.NewError(kind, "%s", message)
	}
	certJob := nmxState(NmxWaitForSwitchCertificateJob, "cert-1")
	fabricJob := nmxState(NmxWaitForScaleUpFabricManagerJob, "fm-1")

	t.Run("certificate job not found", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certStatusErr = cmError(componentmanager.ErrNotFound, "job cert-1")
		r := f.newRack(testProfile, certJob, "")
		r.wantState(r.run(), maintenanceErrorState("not found: job cert-1"))
	})
	t.Run("certificate job poll error", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certStatusErr = cmError(componentmanager.ErrUnavailable, "rms down")
		r := f.newRack(testProfile, certJob, "")
		got := r.run()
		r.wantState(got, certJob)
		r.wantWait(got, "Unable to poll switch certificate job cert-1: backend unavailable: rms down")
	})
	t.Run("certificate job failed", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certStatus = componentmanager.ConfigureSwitchCertificateJobStatus{
			State: componentmanager.CertificateFailed, Error: strptr("node refused"),
			Failure: &componentmanager.SwitchCertificateFailure{},
		}
		r := f.newRack(testProfile, certJob, "")
		r.wantState(r.run(), StateError{
			Cause:              "Switch certificate job cert-1 failed: node refused",
			CertificateFailure: &SwitchCertificateFailure{NodeFailures: []SwitchCertificateNodeFailure{}},
			RecoveryPolicy:     RecoveryMaintenanceRequestRequired,
		})
	})
	t.Run("primary certificate job completes maintenance", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certStatus.State = componentmanager.CertificateCompleted
		r := f.newRack(testProfile, nmxState(NmxWaitForPrimarySwitchCertificateJob, "cert-2"), "")
		r.wantState(r.run(), completedState)
		if len(f.manager.fabricEndpoints) != 0 {
			t.Error("the primary certificate job submitted the fabric manager again")
		}
	})
	t.Run("fabric job unknown to RMS is resubmitted", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.fabricJobID = "fm-2"
		r := f.newRack(testProfile, fabricJob, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		r.wantState(r.run(), nmxState(NmxWaitForScaleUpFabricManagerJob, "fm-2"))
	})
	t.Run("fabric job poll error", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.fabricJobErr = cmError(componentmanager.ErrUnavailable, "rms down")
		r := f.newRack(testProfile, fabricJob, "")
		got := r.run()
		r.wantState(got, fabricJob)
		r.wantWait(got, "Unable to poll ConfigureScaleUpFabricManager job fm-1: backend unavailable: rms down")
	})
	t.Run("fabric job unsupported", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.fabricJobErr = cmError(componentmanager.ErrUnsupported, "nsm backend")
		r := f.newRack(testProfile, fabricJob, "")
		r.wantState(r.run(), maintenanceErrorState("unsupported operation: nsm backend"))
	})
	t.Run("fabric job failed", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobFailed, Error: strptr("no quorum")}
		r := f.newRack(testProfile, fabricJob, "")
		r.wantState(r.run(), maintenanceErrorState("ConfigureScaleUpFabricManager job fm-1 failed: no quorum"))
	})
	t.Run("fabric job invalid execution state", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobUnknown, ExecutionState: 42}
		r := f.newRack(testProfile, fabricJob, "")
		r.wantState(r.run(), maintenanceErrorState("ConfigureScaleUpFabricManager job fm-1 returned invalid execution state 42"))
	})
	t.Run("fabric submission error is retried", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.certStatus.State = componentmanager.CertificateCompleted
		f.manager.fabricErr = cmError(componentmanager.ErrUnavailable, "rms down")
		r := f.newRack(testProfile, certJob, "")
		f.addNmxSwitch(r, nmxSwitchOptions{})
		got := r.run()
		r.wantState(got, certJob)
		r.wantWait(got, "Unable to submit RMS v2 NMX cluster configuration: backend unavailable: rms down")
	})
}

// The verification after the fabric manager job: what RMS observed decides
// between waiting, Error and persisting the primary.
func TestNmxClusterVerification(t *testing.T) {
	fabricJob := nmxState(NmxWaitForScaleUpFabricManagerJob, "fm-1")
	setup := func(t *testing.T) (*nmxFixture, *testRack, nmxSwitch, nmxSwitch) {
		f := newNmxFixture(t)
		f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobCompleted}
		r := f.newRack(testProfile, fabricJob, "")
		a := f.addNmxSwitch(r, nmxSwitchOptions{})
		b := f.addNmxSwitch(r, nmxSwitchOptions{})
		f.manager.fabricStatus = fabricStatusFor(a.id, a, b)
		f.manager.serviceStatuses = serviceStatusesFor(a, b)
		return f, r, a, b
	}

	t.Run("status failure waits", func(t *testing.T) {
		f, r, _, _ := setup(t)
		f.manager.fabricStatus = componentmanager.ScaleUpFabricStatus{
			Status: componentmanager.ScaleUpFabricResponseStatus{Kind: componentmanager.FabricResponseFailure},
		}
		got := r.run()
		r.wantState(got, fabricJob)
		r.wantWait(got, "RMS GetScaleUpFabricStatus failed: no error details provided")
	})
	t.Run("no primary waits", func(t *testing.T) {
		f, r, a, b := setup(t)
		f.manager.fabricStatus = fabricStatusFor("", a, b)
		r.wantWait(r.run(), "RMS GetScaleUpFabricStatus reported no primary switch")
	})
	t.Run("two primaries wait", func(t *testing.T) {
		f, r, a, b := setup(t)
		statuses := []componentmanager.ScaleUpFabricSwitchStatus{{NodeID: a.id, Enabled: true}, {NodeID: b.id, Enabled: true}}
		f.manager.fabricStatus = componentmanager.ScaleUpFabricStatus{Switches: &statuses}
		r.wantWait(r.run(), "RMS GetScaleUpFabricStatus reported multiple primary switches")
	})
	t.Run("primary outside the rack waits", func(t *testing.T) {
		f, r, _, _ := setup(t)
		other, err := explorermodel.SwitchIDFromHardwareInfo("SN"+tag(), "nvidia", "nmx")
		if err != nil {
			t.Fatal(err)
		}
		statuses := []componentmanager.ScaleUpFabricSwitchStatus{{NodeID: other.String(), Enabled: true}}
		f.manager.fabricStatus = componentmanager.ScaleUpFabricStatus{Switches: &statuses}
		r.wantWait(r.run(), "RMS returned primary switch "+other.String()+" outside the submitted rack")
	})
	t.Run("status read error waits", func(t *testing.T) {
		f, r, _, _ := setup(t)
		f.manager.fabricStatusErr = componentmanager.NewError(componentmanager.ErrUnavailable, "rms down")
		r.wantWait(r.run(), "Unable to verify RMS v2 primary switch: backend unavailable: rms down")
	})
	t.Run("service status error waits", func(t *testing.T) {
		f, r, _, _ := setup(t)
		f.manager.serviceErr = componentmanager.NewError(componentmanager.ErrUnavailable, "rms down")
		r.wantWait(r.run(), "backend unavailable: rms down")
	})
	t.Run("missing service status is an error and writes nothing", func(t *testing.T) {
		f, r, a, b := setup(t)
		f.manager.serviceStatuses = serviceStatusesFor(a)
		r.wantState(r.run(), maintenanceErrorState("RMS did not return fabric-manager status for switch "+b.id))
		if f.isPrimary(a) {
			t.Error("the primary was persisted although the transaction was dropped")
		}
		if n := scalar[int](f.fixture, "SELECT count(*) FROM switches WHERE rack_id = $1 AND fabric_manager_status IS NOT NULL", r.id.String()); n != 0 {
			t.Errorf("%d switches kept a fabric_manager_status", n)
		}
	})
	t.Run("switch without NVOS credentials is an error", func(t *testing.T) {
		f := newNmxFixture(t)
		f.manager.fabricJob = &componentmanager.ScaleUpFabricManagerJobStatus{Kind: componentmanager.FabricJobCompleted}
		r := f.newRack(testProfile, fabricJob, "")
		s := f.addNmxSwitch(r, nmxSwitchOptions{noNvosCredentials: true})
		r.wantState(r.run(), maintenanceErrorState("switch "+s.id+" is missing NVOS credentials for ConfigureNmxCluster"))
	})
}

func restartIDs(t *testing.T, state State) []string {
	t.Helper()
	m, ok := state.(StateMaintenance)
	if !ok || m.MaintenanceState.Kind != MaintenancePowerSequence || m.MaintenanceState.RackPower != RackPowerPowerReset {
		t.Fatalf("state %s, want PowerSequence(PowerReset)", state)
	}
	if m.MaintenanceState.RestartMachineIDs == nil {
		return nil
	}
	out := []string{}
	for _, id := range *m.MaintenanceState.RestartMachineIDs {
		out = append(out, id.String())
	}
	return out
}

func sortedIDs(ids ...machinemodel.MachineID) []string {
	out := []string{}
	for _, id := range ids {
		out = append(out, id.String())
	}
	sort.Strings(out)
	return out
}

var powerResetState = maintenanceState(MaintenanceState{Kind: MaintenancePowerSequence, RackPower: RackPowerPowerReset})

const powerSequenceRequest = `{"maintenance_requested":{"activities":["PowerSequence"]}}`

// An operator PowerSequence request asks every compute host of the rack for
// a Reboot, then waits until each request is gone and Scout reported a
// reboot after the requests were made.
func TestPowerResetRequestsAndWaitsForRestarts(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, powerResetState, powerSequenceRequest)
	m1, m2 := r.addMachine(), r.addMachine()
	want := sortedIDs(m1, m2)

	got := r.run()
	if ids := restartIDs(t, got.ControllerState.Value); !reflect.DeepEqual(ids, want) {
		t.Fatalf("restart machine ids %v, want %v", ids, want)
	}
	initiator := "rack-" + r.id.String()
	for _, id := range want {
		request := scalar[string](f, "SELECT machine_maintenance_requested->>'initiator' || '/' || (machine_maintenance_requested->'operation'->>'operation') FROM machines WHERE id = $1", id)
		if request != initiator+"/reboot" {
			t.Errorf("machine %s request %q, want %q", id, request, initiator+"/reboot")
		}
		if n := scalar[int](f, "SELECT count(*) FROM cm_actions WHERE machine_id = $1 AND completed_at IS NULL AND request_key = (SELECT machine_maintenance_requested->>'requested_at' FROM machines WHERE id = $1)", id); n != 1 {
			t.Errorf("machine %s has %d open cm_actions for its request, want 1", id, n)
		}
	}

	wantRestartWait(t, r.run(), want[0], want[1])

	// The machine controller clears the request; without a reboot report
	// the host is still incomplete.
	f.exec("UPDATE machines SET machine_maintenance_requested = NULL WHERE rack_id = $1", r.id.String())
	wantRestartWait(t, r.run(), want[0], want[1])

	f.exec("UPDATE machines SET last_reboot_time = clock_timestamp() WHERE id = $1", want[0])
	r.wantWait(r.run(), "waiting for compute host restarts to complete: "+want[1])

	f.exec("UPDATE machines SET last_reboot_time = clock_timestamp() WHERE id = $1", want[1])
	r.wantState(r.run(), completedState)
}

func TestPowerResetFailures(t *testing.T) {
	t.Run("desired power state off", func(t *testing.T) {
		f := newFixture(t)
		r := f.newRack(testProfile, powerResetState, powerSequenceRequest)
		m := r.addMachine()
		f.exec("UPDATE power_options SET desired_power_state = 'off' WHERE host_id = $1", m.String())
		got := r.run()
		r.wantState(got, maintenanceErrorState("rack power sequence cannot target machines whose desired power state is Off: "+m.String()))
		if n := scalar[int](f, "SELECT count(*) FROM machines WHERE id = $1 AND machine_maintenance_requested IS NOT NULL", m.String()); n != 0 {
			t.Error("a machine whose desired power state is Off was asked to reboot")
		}
	})
	t.Run("machine with a pending request", func(t *testing.T) {
		f := newFixture(t)
		r := f.newRack(testProfile, powerResetState, powerSequenceRequest)
		m := r.addMachine()
		f.exec(`UPDATE machines SET machine_maintenance_requested = '{"requested_at":"2026-12-06T13:41:13Z","initiator":"operator","operation":{"operation":"reboot"}}'::jsonb WHERE id = $1`, m.String())
		got := r.run()
		r.wantState(got, powerResetState)
		r.wantWait(got, "waiting to request compute host restarts; unavailable machines: "+m.String())
	})
	t.Run("request replaced while waiting", func(t *testing.T) {
		f := newFixture(t)
		r := f.newRack(testProfile, powerResetState, powerSequenceRequest)
		m := r.addMachine()
		restartIDs(t, r.run().ControllerState.Value)
		f.exec(`UPDATE machines SET machine_maintenance_requested = jsonb_set(machine_maintenance_requested, '{initiator}', '"operator"') WHERE id = $1`, m.String())
		r.wantState(r.run(), maintenanceErrorState("compute host "+m.String()+" rack restart request was replaced by another maintenance request"))
	})
	t.Run("membership change restarts the request", func(t *testing.T) {
		f := newFixture(t)
		r := f.newRack(testProfile, powerResetState, powerSequenceRequest)
		m1 := r.addMachine()
		if ids := restartIDs(t, r.run().ControllerState.Value); !reflect.DeepEqual(ids, sortedIDs(m1)) {
			t.Fatalf("restart machine ids %v", ids)
		}
		// A new host joins: the first host still has its request, so the
		// new request waits for it.
		m2 := r.addMachine()
		r.wantWait(r.run(), "waiting to request compute host restarts; unavailable machines: "+m1.String())
		f.exec("UPDATE machines SET machine_maintenance_requested = NULL WHERE id = $1", m1.String())
		if ids := restartIDs(t, r.run().ControllerState.Value); !reflect.DeepEqual(ids, sortedIDs(m1, m2)) {
			t.Errorf("restart machine ids %v, want both hosts", ids)
		}
	})
}

// During automatic ingestion only hosts that are Ready, have no pending
// request and are not desired Off are restarted, and hosts that join later
// do not restart the batch.
func TestPowerResetDuringAutomaticIngestion(t *testing.T) {
	f := newFixture(t)
	r := f.newRack(testProfile, powerResetState, `{"ingestion_in_progress":true}`)
	ready, off, busy := r.addMachine(), r.addMachine(), r.addMachine()
	f.exec("UPDATE power_options SET desired_power_state = 'off' WHERE host_id = $1", off.String())
	f.exec(`UPDATE machines SET machine_maintenance_requested = '{"requested_at":"2026-12-06T13:41:13Z","initiator":"operator","operation":{"operation":"reboot"}}'::jsonb WHERE id = $1`, busy.String())

	if ids := restartIDs(t, r.run().ControllerState.Value); !reflect.DeepEqual(ids, sortedIDs(ready)) {
		t.Fatalf("restart machine ids %v, want the ready host only", ids)
	}
	if n := scalar[int](f, "SELECT count(*) FROM machines WHERE id = $1 AND machine_maintenance_requested IS NOT NULL", off.String()); n != 0 {
		t.Error("the host whose desired power state is Off was asked to reboot")
	}

	r.addMachine()
	r.wantWait(r.run(), "waiting for compute host restarts to complete: "+ready.String())

	f.exec("UPDATE machines SET machine_maintenance_requested = NULL, last_reboot_time = clock_timestamp() WHERE id = $1", ready.String())
	// The default scope of ingestion runs ConfigureNmxCluster next.
	r.wantState(r.run(), nmxStartState)
}

// wantRestartWait checks the wait for the given machines. Core lists them in
// the order the machine query returns them, which has no ORDER BY, so the
// order is not part of the contract.
func wantRestartWait(t *testing.T, got *Rack, ids ...string) {
	t.Helper()
	const prefix = "waiting for compute host restarts to complete: "
	o := got.ControllerStateOutcome
	if o == nil || o.Outcome != statecontroller.OutcomeWait || !strings.HasPrefix(o.Reason, prefix) {
		t.Fatalf("outcome %+v, want wait for %v", o, ids)
	}
	listed := strings.Split(strings.TrimPrefix(o.Reason, prefix), ", ")
	sort.Strings(listed)
	want := append([]string(nil), ids...)
	sort.Strings(want)
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("waiting for %v, want %v", listed, want)
	}
}
