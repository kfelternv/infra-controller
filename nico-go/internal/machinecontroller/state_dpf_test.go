package machinecontroller

// These tests run the DPF states through the real handler and the real
// database against kubefake, a fake Kubernetes API server in this process.
// No Kubernetes cluster and no DPF operator are involved: where a test needs
// an operator, dpfsim (the port of dev/k8s/dpf-sim-controller) plays it
// against the same fake API server.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf/dpfsim"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf/kubefake"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

const (
	dpfProvisioningAPI = "/apis/provisioning.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/"
	dpfSvcAPI          = "/apis/svc.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/"
	dpfCoreAPI         = "/api/v1/namespaces/dpf-operator-system/"
	// A BlueField-3 part number without the GB200 B3240 NVConfig profile,
	// and one with it (GB200_B3240_PART_NUMBERS).
	dpfPartGeneric = "900-9D3B6-00CV-AA0"
	dpfPartGb200   = "900-9D3B6-00CN-AB0"
)

// dpfEnv is the fake Kubernetes API server and the real DPF SDK and
// DpfSdkOps over it.
type dpfEnv struct {
	server *kubefake.Server
	client *dpf.Client
	sdk    *dpf.SDK
	cfg    *dpf.InitSiteConfig
	ops    *DpfSdkOps
}

// newDpfEnv gives the fixture's services the real DpfSdkOps over a fake API
// server whose DPFOperatorConfig reports the simulated operator's version.
// The labeler is the one Core builds for a site with no `[dpf]` overrides.
// With watcher the DPU watcher runs, as it does in the server; without it
// nothing but the test's own f.run wakes the controller.
func newDpfEnv(f *fixture, watcher bool) *dpfEnv {
	f.t.Helper()
	if f.ctrl != nil {
		f.t.Fatal("newDpfEnv after the controller was built")
	}
	server := kubefake.New()
	f.t.Cleanup(server.Close)
	client, err := dpf.NewClient(dpf.ClientConfig{BaseURL: server.URL})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := (&dpfsim.Operator{Client: client}).EnsureOperatorConfig(bg); err != nil {
		f.t.Fatal(err)
	}
	cfg := dpf.DefaultInitSiteConfig()
	sdk, err := dpf.Build(bg, dpf.BuildOptions{
		Client:           client,
		Labeler:          &dpf.Labeler{NodeLabelKey: cfg.Bf3NodeLabelKey(), DeploymentTypeLabels: dpf.BuildDeploymentTypeLabels(cfg)},
		PasswordProvider: dpf.StaticBmcPassword("site-bmc-password"),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	env := &dpfEnv{server: server, client: client, sdk: sdk, cfg: cfg}
	if watcher {
		ctx, cancel := context.WithCancel(bg)
		f.t.Cleanup(cancel)
		env.ops = NewDpfSdkOps(ctx, sdk, f.pool, f.store)
	} else {
		env.ops = &DpfSdkOps{sdk: sdk, credentialReader: f.store, db: f.pool}
	}
	f.dpf = env.ops
	f.site.DpfEnabled = true
	return env
}

func dpfAt(obj map[string]any, path ...string) any {
	var current any = obj
	for _, field := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = m[field]
	}
	return current
}

// dpfSetDpuHardware gives a DPU the DMI data and part number scout reports.
func dpfSetDpuHardware(f *fixture, dpu machinemodel.DpuMachineID, productName, partNumber, serial string) {
	f.t.Helper()
	dmi := fmt.Sprintf(`{"board_name":"","board_version":"","bios_version":"1","bios_date":"","product_serial":%q,"board_serial":"","chassis_serial":"","product_name":%q,"sys_vendor":"Nvidia"}`, serial, productName)
	f.exec(`UPDATE machine_topologies SET topology = jsonb_set(jsonb_set(topology,
		'{discovery_data,Info,dmi_data}', $2::jsonb),
		'{discovery_data,Info,dpu_info,part_number}', to_jsonb($3::text)) WHERE machine_id = $1`, dpu.String(), dmi, partNumber)
}

func dpfDpuPassword(i int) string { return fmt.Sprintf("dpu-%d-bmc-password", i) }

// dpfPrepare makes a host a DPF-ingested host with BlueField-3 DPUs whose
// BMC root passwords are stored, the way site explorer leaves them.
func dpfPrepare(f *fixture, h *testHost) {
	f.t.Helper()
	dpuSetDpfIngested(h)
	for i, d := range h.dpus {
		dpfSetDpuHardware(f, d, "BlueField-3 SmartNIC Main Card", dpfPartGeneric, fmt.Sprintf("MT%04d", i))
		if err := f.store.SetCredentials(bg, rootKey(h.dpuBMCs[i].mac), secrets.NewCredentials("root", dpfDpuPassword(i))); err != nil {
			f.t.Fatal(err)
		}
	}
}

func dpfHost(f *fixture, nDpus int) *testHost {
	f.t.Helper()
	h := f.newFakeHost(nDpus, dpuAstraEnableNics)
	dpfPrepare(f, h)
	return h
}

// dpfStates is DPUInit with the i-th DPU of h.dpus in DpfStates(states[i]).
func dpfStates(h *testHost, states ...machinemodel.DpfState) State {
	init := make([]machinemodel.DpuInitState, len(states))
	for i, s := range states {
		init[i] = machinemodel.DpuInitStateDpfStates{State: s}
	}
	return dpuInit(h, init...)
}

func dpfMacID(ep bmcEndpoint) string {
	return strings.ReplaceAll(strings.ToLower(ep.mac.String()), ":", "-")
}

func dpfNodeName(h *testHost) string        { return dpf.DpuNodeCRName(dpfMacID(h.hostBMC)) }
func dpfDeviceID(h *testHost, i int) string { return dpfMacID(h.dpuBMCs[i]) }
func dpfDpuName(h *testHost, i int) string {
	return dpf.DpuCRName(dpfDeviceID(h, i), dpfMacID(h.hostBMC))
}

// putDpu stores the DPU CR the operator would create for the i-th DPU, in
// phase.
func (e *dpfEnv) putDpu(h *testHost, i int, phase string, metadata map[string]any) {
	meta := map[string]any{"name": dpfDpuName(h, i), "namespace": dpf.Namespace,
		"labels": map[string]any{dpf.ControlledDeviceLabel: "true", dpf.DpuMachineIDLabel: h.dpus[i].String()}}
	for k, v := range metadata {
		meta[k] = v
	}
	e.server.Put(dpfProvisioningAPI+"dpus", map[string]any{
		"apiVersion": "provisioning.dpu.nvidia.com/v1alpha1", "kind": "DPU", "metadata": meta,
		"spec": map[string]any{"dpuNodeName": dpfNodeName(h), "dpuDeviceName": dpf.DpuDeviceCRName(dpfDeviceID(h, i)),
			"dpuFlavor": "flavor", "bfb": "bfb", "bmcIP": h.hostBMC.ip.String()},
		"status": map[string]any{"phase": phase},
	})
}

func (e *dpfEnv) putHold(h *testHost) {
	e.server.Put(dpfProvisioningAPI+"dpunodemaintenances", map[string]any{
		"apiVersion": "provisioning.dpu.nvidia.com/v1alpha1", "kind": "DPUNodeMaintenance",
		"metadata": map[string]any{"name": dpfNodeName(h) + "-hold", "namespace": dpf.Namespace,
			"annotations": map[string]any{dpf.HoldAnnotation: "true"}},
	})
}

func (e *dpfEnv) holdAnnotation(h *testHost) any {
	return dpfAt(e.server.Object(dpfProvisioningAPI+"dpunodemaintenances", dpfNodeName(h)+"-hold"), "metadata", "annotations", dpf.HoldAnnotation)
}

// register runs the Provisioning state so the host's DPUDevices and DPUNode
// exist as the handler writes them, and leaves every DPU in WaitingForReady.
func (e *dpfEnv) register(f *fixture, h *testHost) {
	f.t.Helper()
	h.setState(dpfStates(h, machinemodel.DpfStateProvisioning{}), time.Now())
	f.run(h)
	h.wantState(dpfStates(h, machinemodel.DpfStateWaitingForReady{}))
}

func dpfSuppressions(f *fixture, h *testHost) int {
	macs := []string{h.hostBMC.mac.String()}
	for _, ep := range h.dpuBMCs {
		macs = append(macs, ep.mac.String())
	}
	n := 0
	for _, mac := range macs {
		n += scalar[int](f, "SELECT count(*) FROM bmc_suppressions WHERE bmc_mac_address = $1::macaddr AND subsystem = 'site_explorer' AND source = 'dpf_provisioning'", mac)
	}
	return n
}

func dpfWantFailed(h *testHost, machine machinemodel.MachineID, contains ...string) {
	h.f.t.Helper()
	state, _ := h.state()
	failed, ok := state.(machinemodel.ManagedHostStateFailed)
	if !ok {
		h.f.t.Fatalf("state = %s, want Failed", stateJSON(h.f.t, state))
	}
	cause, ok := failed.Details.Cause.(machinemodel.FailureCauseDpfProvisioning)
	if !ok {
		h.f.t.Fatalf("failure cause = %T, want DpfProvisioning", failed.Details.Cause)
	}
	for _, c := range contains {
		if !strings.Contains(cause.Err, c) {
			h.f.t.Fatalf("failure = %q, want it to contain %q", cause.Err, c)
		}
	}
	if failed.MachineID != machine || failed.RetryCount != 0 {
		h.f.t.Fatalf("failed machine = %s retry %d, want %s retry 0", failed.MachineID, failed.RetryCount, machine)
	}
	if _, ok := failed.Details.Source.(machinemodel.FailureSourceStateMachineArea); !ok {
		h.f.t.Fatalf("failure source = %T", failed.Details.Source)
	}
}

// A DPF-ingested host leaves RebootAllDPUS for DpfStates/Provisioning
// without restarting a DPU (these BMCs do not answer).
func TestDpfRebootAllDpusEntersProvisioning(t *testing.T) {
	f := newFixture(t)
	newDpfEnv(f, false)
	h := dpfHost(f, 2)
	h.setState(dpuDiscOrdered(h, machinemodel.DpuDiscoveringStateRebootAllDPUS{}), time.Now())
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(dpfStates(h, machinemodel.DpfStateProvisioning{}))
}

// Provisioning registers one DPUDevice per DPU (with its own BMC credential
// Secret) and the DPUNode, moves every DPU to WaitingForReady, and
// suppresses site exploration of the host's BMCs in the same transition.
func TestDpfProvisioningRegistersDevicesAndNode(t *testing.T) {
	f := newFixture(t)
	env := newDpfEnv(f, false)
	h := dpfHost(f, 2)
	h.setState(dpfStates(h, machinemodel.DpfStateProvisioning{}), time.Now())
	if n := dpfSuppressions(f, h); n != 0 {
		t.Fatalf("%d suppression rows before provisioning", n)
	}
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	want := dpfStates(h, machinemodel.DpfStateWaitingForReady{})
	h.wantState(want)
	h.wantLastHistory(want)

	for i, d := range h.dpus {
		id := dpfDeviceID(h, i)
		device := env.server.Object(dpfProvisioningAPI+"dpudevices", "device-"+id)
		if device == nil {
			t.Fatalf("no DPUDevice device-%s; have %v", id, env.server.Names(dpfProvisioningAPI+"dpudevices"))
		}
		for key, want := range map[string]string{
			dpf.DpuMachineIDLabel:     d.String(),
			dpf.ControlledDeviceLabel: "true",
			dpf.HostBmcIPLabel:        h.hostBMC.ip.String(),
			dpf.IsPrimaryDpuLabel:     fmt.Sprintf("%t", i == 0),
		} {
			if got := dpfAt(device, "metadata", "labels", key); got != want {
				t.Errorf("DPUDevice %s label %s = %v, want %s", id, key, got, want)
			}
		}
		if got := dpfAt(device, "spec", "bmcIp"); got != h.dpuBMCs[i].ip.String() {
			t.Errorf("DPUDevice %s spec.bmcIp = %v, want %s", id, got, h.dpuBMCs[i].ip)
		}
		if got := dpfAt(device, "spec", "serialNumber"); got != fmt.Sprintf("MT%04d", i) {
			t.Errorf("DPUDevice %s spec.serialNumber = %v", id, got)
		}
		// The simulated operator is 30.0.0, so each DPU gets its own
		// immutable Secret with the DPU's established BMC password.
		if got := dpfAt(device, "spec", "bmcCredentialSecretName"); got != id+"-initial" {
			t.Errorf("DPUDevice %s spec.bmcCredentialSecretName = %v", id, got)
		}
		secret := env.server.Object(dpfCoreAPI+"secrets", id+"-initial")
		if got := dpfAt(secret, "data", "password"); got != base64.StdEncoding.EncodeToString([]byte(dpfDpuPassword(i))) {
			t.Errorf("Secret %s-initial password = %v", id, got)
		}
	}
	node := env.server.Object(dpfProvisioningAPI+"dpunodes", dpfNodeName(h))
	if node == nil {
		t.Fatalf("no DPUNode %s", dpfNodeName(h))
	}
	// A BF3 outside a GB200 rack selects the generic BF3 deployment.
	for key, want := range dpf.BuildDeploymentTypeLabels(env.cfg)[dpf.DeploymentBf3] {
		if got := dpfAt(node, "metadata", "labels", key); got != want {
			t.Errorf("DPUNode label %s = %v, want %s", key, got, want)
		}
	}
	dpus, _ := dpfAt(node, "spec", "dpus").([]any)
	names := map[any]bool{}
	for _, d := range dpus {
		names[dpfAt(d.(map[string]any), "name")] = true
	}
	if len(dpus) != 2 || !names["device-"+dpfDeviceID(h, 0)] || !names["device-"+dpfDeviceID(h, 1)] {
		t.Errorf("DPUNode spec.dpus = %v", dpus)
	}
	if n := dpfSuppressions(f, h); n != 3 {
		t.Fatalf("%d suppression rows after provisioning, want 3 (host and two DPU BMCs)", n)
	}

	// The node carries the selected deployment's labels, so the next pass
	// is not a stale-label failure: it waits for the operator's DPU CR.
	f.run(h)
	h.wantState(want)
	dpuWantWait(h, "DPU CR not yet recreated after reprovision")
}

// Selection, registration and label failures of handle_dpf_state.
func TestDpfProvisioningFailures(t *testing.T) {
	provisioning := func(h *testHost) State { return dpfStates(h, machinemodel.DpfStateProvisioning{}) }

	t.Run("dpu bmc credential missing waits", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := f.newFakeHost(1, dpuAstraEnableNics)
		dpuSetDpfIngested(h)
		dpfSetDpuHardware(f, h.dpus[0], "BlueField-3 SmartNIC Main Card", dpfPartGeneric, "MT1")
		v := h.setState(provisioning(h), time.Now())
		f.run(h)
		dpuWantWait(h, "waiting for the site-wide BMC credential before DPF registration: ", "DPU BMC credential is missing")
		dpuWantNoTransition(h, provisioning(h), v.String())
		if names := env.server.Names(dpfProvisioningAPI + "dpudevices"); len(names) != 0 {
			t.Fatalf("DPUDevices written without a credential: %v", names)
		}
		// Once the credential is stored the same state registers.
		if err := f.store.SetCredentials(bg, rootKey(h.dpuBMCs[0].mac), secrets.NewCredentials("root", "pw")); err != nil {
			t.Fatal(err)
		}
		f.run(h)
		h.wantState(dpfStates(h, machinemodel.DpfStateWaitingForReady{}))
	})

	t.Run("no product name is an error", func(t *testing.T) {
		f := newFixture(t)
		newDpfEnv(f, false)
		h := f.newFakeHost(1, dpuAstraEnableNics)
		dpuSetDpfIngested(h)
		v := h.setState(provisioning(h), time.Now())
		f.run(h)
		dpuWantError(h, "cannot determine DPU deployment type for machine "+h.dpus[0].String()+": product name is absent")
		dpuWantNoTransition(h, provisioning(h), v.String())
	})

	t.Run("mixed deployment types fail the host", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 2)
		dpfSetDpuHardware(f, h.dpus[1], "BlueField-4 DPU", dpfPartGeneric, "MT2")
		h.setState(provisioning(h), time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		dpfWantFailed(h, h.host.MachineID,
			"DPF deployment selection failed: host has mixed DPF deployment types across attached DPUs: ",
			h.dpus[0].String()+"=Bf3", h.dpus[1].String()+"=Bf4Generic")
		if names := env.server.Names(dpfProvisioningAPI + "dpudevices"); len(names) != 0 {
			t.Fatalf("DPUDevices written for a host without a deployment: %v", names)
		}
	})

	t.Run("stale node labels fail the host", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 1)
		env.server.Put(dpfProvisioningAPI+"dpunodes", map[string]any{
			"metadata": map[string]any{"name": dpfNodeName(h), "namespace": dpf.Namespace,
				"labels": map[string]any{dpf.DpuEnabledNodeLabel: "true", "carbide.nvidia.com/some-older-key": "true"}},
		})
		h.setState(provisioning(h), time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		dpfWantFailed(h, h.host.MachineID, "DPUNode "+dpfNodeName(h)+" has stale labels; must be deleted and reprovisioned")
	})

	t.Run("registration refused by the api server fails the host", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 1)
		env.server.FailWith(func(r *http.Request) int {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dpudevices") {
				return http.StatusInternalServerError
			}
			return 0
		})
		h.setState(provisioning(h), time.Now())
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		dpfWantFailed(h, h.host.MachineID, "DPUDevice/DPUNode creation failed. Force-delete/restart reprovisioning (reprovisioning case) to clean old values. Wait until DPU CR are deleted. ")
	})
}

// WaitingForReady on a two-DPU host, one branch per run.
func TestDpfWaitingForReady(t *testing.T) {
	waiting := machinemodel.DpfStateWaitingForReady{}
	detail := func(s string) machinemodel.DpfState { return machinemodel.DpfStateWaitingForReady{PhaseDetail: &s} }

	t.Run("phase detail, hold release, ready barrier", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 2)
		env.register(f, h)
		first, second := dpuOrder(h)[0], dpuOrder(h)[1]

		// No DPU CR yet.
		_, v := h.state()
		f.run(h)
		dpuWantWait(h, "DPU CR not yet recreated after reprovision")
		dpuWantNoTransition(h, dpfStates(h, waiting), v.String())

		// The DPUs park in Node Effect behind the hold; the watcher would
		// have recorded the pending service sync.
		env.putDpu(h, 0, "Node Effect", nil)
		env.putDpu(h, 1, "Node Effect", nil)
		env.putHold(h)
		f.exec("INSERT INTO machine_pending_actions (machine_id, kind) VALUES ($1, 'dpu_service_sync')", h.host.String())
		f.run(h)
		dpuWantWait(h, "Waiting for DPU to reach Ready phase")
		if got := env.holdAnnotation(h); got != "false" {
			t.Fatalf("hold annotation = %v, want false", got)
		}
		if by := scalar[string](f, "SELECT completed_by::text FROM machine_pending_actions WHERE machine_id = $1 AND kind = 'dpu_service_sync' AND completed_at IS NOT NULL", h.host.String()); by != "automatic" {
			t.Fatalf("pending action completed_by = %s", by)
		}

		// A provisioning phase is stored as the phase detail of the DPU
		// that reports it, one DPU per pass.
		env.putDpu(h, first, "OS Installing", nil)
		env.putDpu(h, second, "DPU Cluster Config", nil)
		states := make([]machinemodel.DpfState, 2)
		states[first], states[second] = detail("OsInstalling"), waiting
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		h.wantState(dpfStates(h, states...))
		states[second] = detail("DpuClusterConfig")
		f.run(h)
		h.wantState(dpfStates(h, states...))
		_, v = h.state()
		f.run(h)
		dpuWantWait(h, "Waiting for DPU to reach Ready phase")
		dpuWantNoTransition(h, dpfStates(h, states...), v.String())

		// One DPU Ready: it moves to DeviceReady and waits for the other.
		env.putDpu(h, first, "Ready", nil)
		states[first] = machinemodel.DpfStateDeviceReady{}
		f.run(h)
		h.wantState(dpfStates(h, states...))
		f.run(h)
		dpuWantWait(h, "Waiting for DPU to reach Ready phase")
		if n := dpfSuppressions(f, h); n != 3 {
			t.Fatalf("%d suppression rows while one DPU is still provisioning, want 3", n)
		}

		// The other DPU Ready: both in DeviceReady, exploration resumes.
		env.putDpu(h, second, "Ready", nil)
		states[second] = machinemodel.DpfStateDeviceReady{}
		f.run(h)
		h.wantState(dpfStates(h, states...))
		if n := dpfSuppressions(f, h); n != 0 {
			t.Fatalf("%d suppression rows after every DPU left provisioning, want 0", n)
		}

		// The barrier opens: every DPU leaves the DPF states together.
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		want := dpuInit(h, machinemodel.DpuInitStateWaitingForPlatformConfiguration{})
		h.wantState(want)
		h.wantLastHistory(want)
	})

	t.Run("error phase fails the host with the dpu and its diagnostics", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 2)
		env.register(f, h)
		first, second := dpuOrder(h)[0], dpuOrder(h)[1]
		env.putHold(h)
		env.putDpu(h, first, "OS Installing", nil)
		env.putDpu(h, second, "Error", nil)
		f.run(h)
		h.wantOutcome(statecontroller.OutcomeTransition)
		// The peer's failure is recorded before the first DPU advances and
		// before the shared hold is touched.
		dpfWantFailed(h, h.dpus[second].MachineID,
			"DPU "+h.dpus[second].String()+" entered error phase during DPF provisioning: {",
			`"dpuNodeName":"`+dpfNodeName(h)+`"`)
		if got := env.holdAnnotation(h); got != "true" {
			t.Fatalf("hold annotation = %v, want it untouched", got)
		}
		if n := dpfSuppressions(f, h); n != 0 {
			t.Fatalf("%d suppression rows after the failure, want 0", n)
		}
	})

	t.Run("a dpu being deleted waits", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 1)
		env.register(f, h)
		env.putHold(h)
		env.putDpu(h, 0, "Error", map[string]any{"deletionTimestamp": "2026-01-01T00:00:00Z", "finalizers": []any{"x"}})
		_, v := h.state()
		f.run(h)
		dpuWantWait(h, "DPU CR is being deleted (reprovision in progress); waiting for the new CR")
		dpuWantNoTransition(h, dpfStates(h, waiting), v.String())
		if got := env.holdAnnotation(h); got != "true" {
			t.Fatalf("hold annotation = %v, want it untouched", got)
		}
	})

	t.Run("api server failure is an error, then retried", func(t *testing.T) {
		f := newFixture(t)
		env := newDpfEnv(f, false)
		h := dpfHost(f, 1)
		env.register(f, h)
		env.putDpu(h, 0, "Ready", nil)
		env.server.FailWith(func(r *http.Request) int {
			if strings.Contains(r.URL.Path, "/dpus/") {
				return http.StatusServiceUnavailable
			}
			return 0
		})
		_, v := h.state()
		f.run(h)
		dpuWantError(h, "Failed dpf operation", "Service Unavailable")
		dpuWantNoTransition(h, dpfStates(h, waiting), v.String())
		env.server.FailWith(nil)
		f.run(h)
		h.wantState(dpfStates(h, machinemodel.DpfStateDeviceReady{}))
	})
}

func TestDpfUnknownAndNotPortedStates(t *testing.T) {
	f := newFixture(t)
	newDpfEnv(f, false)
	h := dpfHost(f, 1)

	h.setState(dpfStates(h, machinemodel.DpfStateUnknown{}), time.Now())
	f.run(h)
	h.wantState(dpfStates(h, machinemodel.DpfStateProvisioning{}))

	state := dpfStates(h, machinemodel.DpfStateReprovisioning{})
	v := h.setState(state, time.Now())
	f.run(h)
	dpuWantError(h, "not ported to nico-go", "handle_dpf_reprovisioning")
	dpuWantNoTransition(h, state, v.String())
}

// HandleReboot waits power_down_wait from the state's entry before it reads
// the host's power state.
func TestDpfHandleRebootWaitsForPowerTransitionDelay(t *testing.T) {
	f := newFixture(t)
	env := newDpfEnv(f, false)
	h := dpfHost(f, 1)
	env.register(f, h)
	for _, op := range []machinemodel.PerformPowerOperation{machinemodel.PerformPowerOperationOff{}, machinemodel.PerformPowerOperationOn{}} {
		state := dpfStates(h, machinemodel.DpfStateHandleReboot{Op: op, RetryCount: 0})
		v := h.setState(state, time.Now())
		f.run(h)
		dpuWantWait(h, "waiting for power transition delay")
		dpuWantNoTransition(h, state, v.String())
	}
}

// --- against the simulated BMCs ---------------------------------------------

func dpfReboot(op machinemodel.PerformPowerOperation, retry uint32) machinemodel.DpfState {
	return machinemodel.DpfStateHandleReboot{Op: op, RetryCount: retry}
}

// HandleReboot against a simulated host BMC: the Off and On steps, their
// retries and the limit of three.
func TestDpfHandleRebootMock(t *testing.T) {
	f, site := newMockFixture(t)
	env := newDpfEnv(f, false)
	mh := dpuMockHost(t, site)
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	// The simulated DPUs' BMC passwords are already in the store, left by
	// the exploration.
	dpuSetDpfIngested(h)
	for i, d := range h.dpus {
		dpfSetDpuHardware(f, d, "BlueField-3 SmartNIC Main Card", dpfPartGeneric, fmt.Sprintf("MT%04d", i))
	}
	dpuEnsurePower(f, mh.host, true)
	env.register(f, h)
	old := func() time.Time { return time.Now().Add(-f.site.MachineStateController.PowerDownWait - time.Second) }
	off, on := machinemodel.PerformPowerOperationOff{}, machinemodel.PerformPowerOperationOn{}
	bmc := f.bmcClient(mh.host)
	power := func() *bmcexplorer.PowerState {
		t.Helper()
		state, err := powerState(bg, bmc)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}

	// Off, host still on, retries exhausted: manual intervention, no power
	// command.
	state := dpfStates(h, dpfReboot(off, 3))
	v := h.setState(state, old())
	f.run(h)
	dpuWantError(h, "host did not power off; manual intervention required")
	dpuWantNoTransition(h, state, v.String())
	if !powerIs(power(), bmcexplorer.PowerStateOn) {
		t.Fatal("host is not on after the retry limit; want it left on")
	}

	// Off, host still on, retry 2: ForceOff again and the count goes up.
	h.setState(dpfStates(h, dpfReboot(off, 2)), old())
	f.run(h)
	h.wantOutcome(statecontroller.OutcomeTransition)
	h.wantState(dpfStates(h, dpfReboot(off, 3)))
	dpuWaitPower(f, mh.host, bmcexplorer.PowerStateOff)

	// Off, host off: the On intent is persisted with a zero count.
	h.setState(dpfStates(h, dpfReboot(off, 3)), old())
	f.run(h)
	h.wantState(dpfStates(h, dpfReboot(on, 0)))

	// On, host off, retries exhausted: manual intervention.
	state = dpfStates(h, dpfReboot(on, 4))
	v = h.setState(state, old())
	f.run(h)
	dpuWantError(h, "host did not power on; manual intervention required")
	dpuWantNoTransition(h, state, v.String())
	if !powerIs(power(), bmcexplorer.PowerStateOff) {
		t.Fatal("host is not off after the retry limit; want it left off")
	}

	// On, host off, count 0: the first On command.
	h.setState(dpfStates(h, dpfReboot(on, 0)), old())
	f.run(h)
	h.wantState(dpfStates(h, dpfReboot(on, 1)))
	dpuWaitPower(f, mh.host, bmcexplorer.PowerStateOn)

	// On, host on: reboot_complete removes the operator's annotation and
	// every DPU returns to WaitingForReady.
	if err := env.client.MergePatch(bg, dpf.ResourceDPUNode, dpf.Namespace, dpfNodeName(h), map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{dpf.RestartAnnotation: ""}}}); err != nil {
		t.Fatal(err)
	}
	h.setState(dpfStates(h, dpfReboot(on, 1)), old())
	f.run(h)
	h.wantState(dpfStates(h, machinemodel.DpfStateWaitingForReady{}))
	annotations, _ := dpfAt(env.server.Object(dpfProvisioningAPI+"dpunodes", dpfNodeName(h)), "metadata", "annotations").(map[string]any)
	if _, ok := annotations[dpf.RestartAnnotation]; ok {
		t.Fatalf("reboot annotation still set: %v", annotations)
	}

	// WaitingForReady with the reboot annotation: ForceOff and
	// HandleReboot{Off, 0}, after the hold is released.
	env.putDpu(h, 0, "Rebooting", nil)
	env.putDpu(h, 1, "Rebooting", nil)
	env.putHold(h)
	if err := env.client.MergePatch(bg, dpf.ResourceDPUNode, dpf.Namespace, dpfNodeName(h), map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{dpf.RestartAnnotation: ""}}}); err != nil {
		t.Fatal(err)
	}
	f.run(h)
	h.wantState(dpfStates(h, dpfReboot(off, 0)))
	if got := env.holdAnnotation(h); got != "false" {
		t.Fatalf("hold annotation = %v, want false", got)
	}
	dpuWaitPower(f, mh.host, bmcexplorer.PowerStateOff)
	dpuEnsurePower(f, mh.host, true)
}

// dpfBackdateState makes the host's current state older by d, keeping its
// version number: how a test passes a configured wait.
func dpfBackdateState(h *testHost, d time.Duration) {
	h.f.t.Helper()
	_, v := h.state()
	older := configversion.FromParts(v.VersionNr(), v.Timestamp().Add(-d).UnixMicro())
	for _, id := range h.machineIDs() {
		h.f.exec("UPDATE machines SET controller_state_version = $1 WHERE id = $2", older.String(), id.String())
	}
}

// TestEndToEndDpfHostToReady takes one simulated GB200 host with two
// BlueField-3 DPUs, marked for DPF ingestion the way the machine creator
// marks it, from ConfigureAstra/EnableNics to Ready with DPF on. The
// Kubernetes side is kubefake (a fake API server, not a cluster) holding the
// objects Core's startup initialization writes, and dpfsim, the port of
// dev/k8s/dpf-sim-controller, playing the DPF operator in a goroutine. The
// DPU watcher runs as it does in the server. Every state is reached by a
// handler transition; waits are satisfied the way TestEndToEndTwoDpuHostToReady
// satisfies them, and the DPF power transition delay by making the state old.
func TestEndToEndDpfHostToReady(t *testing.T) {
	f, site := newMockFixture(t)
	env := newDpfEnv(f, true)
	if err := env.sdk.InitializeResources(bg, env.cfg); err != nil {
		t.Fatalf("DPF startup initialization: %v", err)
	}
	t.Logf("DPUDeployments after initialization: %v", env.server.Names(dpfSvcAPI+"dpudeployments"))

	mh := dpuMockHost(t, site)
	dpuSeedSiteUefi(f)
	if err := site.store.SetCredentials(bg, secrets.HostUefiSiteDefault(0), secrets.NewCredentials("", "site-uefi-password")); err != nil {
		t.Fatal(err)
	}
	dpuSiteFirmwareFromMock(f, mh)
	dpuEnsurePower(f, mh.host, true)
	for _, d := range mh.dpus {
		dpuEnsurePower(f, d, true)
	}
	h := f.newMockHost(site, mh, dpuAstraEnableNics)
	dpuSetDpfIngested(h)
	for i, d := range h.dpus {
		// A GB200 rack's BlueField-3 B3240, the part scout reports there.
		dpfSetDpuHardware(f, d, "BlueField-3 SmartNIC Main Card", dpfPartGb200, fmt.Sprintf("MT%04d", i))
	}
	bmc := f.bmcClient(mh.host)
	hostinitUseMockBootNic(t, f, h, bmc)

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	operator := &dpfsim.Operator{Client: env.client, PhaseDwell: 300 * time.Millisecond, Tick: 50 * time.Millisecond}
	go operator.Run(ctx)

	var passed []string
	record := func() string {
		state, _ := h.state()
		name := dpuStateText(h, state)
		if len(passed) == 0 || passed[len(passed)-1] != name {
			passed = append(passed, name)
		}
		return name
	}
	record()
	sameWait, retries, reboots := 0, 0, 0
	lastReason := ""
	reachedHostInit := false
	for i := 0; i < 400 && !reachedHostInit; i++ {
		f.run(h)
		name := record()
		o := h.outcome()
		t.Logf("iteration %03d: %s | %s %q", i, name, o.Outcome, outcomeText(o))
		state, _ := h.state()
		switch s := state.(type) {
		case machinemodel.ManagedHostStateHostInit:
			reachedHostInit = true
			continue
		case machinemodel.ManagedHostStateFailed:
			t.Fatalf("iteration %d: host failed: %s", i, stateJSON(t, s))
		}
		if strings.Contains(strings.ToLower(name), "handlereboot") {
			reboots++
		}
		switch o.Outcome {
		case statecontroller.OutcomeError:
			if !strings.Contains(o.Err, "cannot restart DPU while its power state is") {
				t.Fatalf("iteration %d: error outcome in %s: %s", i, name, o.Err)
			}
			retries++
			if retries > 60 {
				t.Fatalf("iteration %d: still failing in %s: %s", i, name, o.Err)
			}
			time.Sleep(time.Second)
		case statecontroller.OutcomeWait:
			if o.Reason == lastReason {
				sameWait++
			} else {
				sameWait, lastReason = 0, o.Reason
			}
			if sameWait > 40 {
				t.Fatalf("stuck in %s: %s", name, o.Reason)
			}
			switch {
			case strings.Contains(o.Reason, "discovery and reboot"):
				for _, ep := range mh.dpus {
					dpuWaitPower(f, ep, bmcexplorer.PowerStateOn)
				}
				for _, d := range h.dpus {
					if err := machinedb.UpdateDiscoveryTime(bg, f.pool, d.MachineID); err != nil {
						t.Fatal(err)
					}
				}
			case strings.Contains(o.Reason, "power_down_wait"):
				dpuBackdateRebootRequest(h, h.host.MachineID, f.site.MachineStateController.PowerDownWait+time.Second)
			case strings.Contains(o.Reason, "waiting for power transition delay"):
				// The delay exists so the chassis finishes the power command
				// just sent: let the simulated host settle, then make the
				// state as old as the configured delay.
				for n := 0; n < 120; n++ {
					state, err := powerState(bg, bmc)
					if err != nil {
						t.Fatal(err)
					}
					if powerIs(state, bmcexplorer.PowerStateOn) || powerIs(state, bmcexplorer.PowerStateOff) {
						break
					}
					time.Sleep(500 * time.Millisecond)
				}
				dpfBackdateState(h, f.site.MachineStateController.PowerDownWait+time.Second)
			case strings.Contains(o.Reason, "apply network config"),
				strings.Contains(o.Reason, "network and health reports after the UEFI restart request"):
				// The DPU agent's network status report.
				for _, d := range h.dpus {
					dpuReportNetworkReady(h, d)
				}
			case strings.Contains(o.Reason, "Waiting for DPU to reach Ready phase"),
				strings.Contains(o.Reason, "DPU CR not yet recreated"),
				strings.Contains(o.Reason, "Waiting for all DPUs to reach DeviceReady"):
				// Waits on the simulated operator.
				time.Sleep(200 * time.Millisecond)
			default:
				time.Sleep(time.Second)
			}
		}
	}
	t.Logf("DPU states passed through:\n  %s", strings.Join(passed, "\n  "))
	if !reachedHostInit {
		t.Fatalf("no HostInit state; states passed through: %v", passed)
	}

	// What the handler and the simulated operator left in the API server.
	node := env.server.Object(dpfProvisioningAPI+"dpunodes", dpfNodeName(h))
	t.Logf("DPUNode labels: %v", dpfAt(node, "metadata", "labels"))
	for key, want := range dpf.BuildDeploymentTypeLabels(env.cfg)[dpf.DeploymentBf3Gb200] {
		if got := dpfAt(node, "metadata", "labels", key); got != want {
			t.Errorf("DPUNode label %s = %v, want %s (the GB200 BF3 deployment)", key, got, want)
		}
	}
	for i := range h.dpus {
		dpu := env.server.Object(dpfProvisioningAPI+"dpus", dpfDpuName(h, i))
		if got := dpfAt(dpu, "status", "phase"); got != "Ready" {
			t.Errorf("DPU %s phase = %v, want Ready", dpfDpuName(h, i), got)
		}
		t.Logf("DPU %s owned by %v", dpfDpuName(h, i), dpfAt(dpu, "metadata", "labels", dpf.DpuOwnedByDeploymentLabel))
		if outdated, err := env.sdk.IsDpuOutdated(bg, dpfDpuName(h, i)); err != nil || outdated {
			t.Errorf("IsDpuOutdated(%s) = %v, %v; want false", dpfDpuName(h, i), outdated, err)
		}
	}
	if got := env.holdAnnotation(h); got != nil && got != "false" {
		t.Errorf("hold annotation = %v, want it released", got)
	}
	if reboots == 0 {
		t.Error("the host never went through HandleReboot")
	}
	if n := dpfSuppressions(f, h); n != 0 {
		t.Errorf("%d DPF exploration suppression rows left, want 0", n)
	}
	sawDpf := false
	for _, name := range passed {
		if strings.Contains(strings.ToLower(name), "dpfstates") {
			sawDpf = true
		}
	}
	if !sawDpf {
		t.Fatalf("the host never entered the DPF states: %v", passed)
	}

	seq := hostinitWalk(t, f, h, bmc, func(s machinemodel.ManagedHostState) bool {
		_, ok := s.(machinemodel.ManagedHostStateReady)
		return ok
	})
	t.Logf("host states passed through:\n  %s", strings.Join(seq, "\n  "))
	h.wantState(machinemodel.ManagedHostStateReady{})
	h.wantLastHistory(machinemodel.ManagedHostStateReady{})

	// Ready is steady with DPF on, including the pending service sync the
	// watcher recorded while the DPUs were in Node Effect.
	_, version := h.state()
	for i := 0; i < 2; i++ {
		f.run(h)
		h.wantState(machinemodel.ManagedHostStateReady{})
		o := h.outcome()
		t.Logf("Ready iteration %d: %s %q", i, o.Outcome, outcomeText(o))
		if o.Outcome == statecontroller.OutcomeError {
			t.Fatalf("Ready iteration %d: %s", i, o.Err)
		}
	}
	if _, after := h.state(); after != version {
		t.Fatalf("Ready state version changed: %s -> %s", version, after)
	}
	if n := scalar[int](f, "SELECT count(*) FROM machine_pending_actions WHERE machine_id = $1 AND completed_at IS NULL", h.host.String()); n != 0 {
		t.Errorf("%d pending actions outstanding on a Ready host, want 0", n)
	}
}

// The DPU watcher's callbacks reach the database: a DPU in Node Effect
// records the host's pending service sync and queues the host.
func TestDpfWatcherRecordsPendingSyncAndEnqueuesHost(t *testing.T) {
	f := newFixture(t)
	env := newDpfEnv(f, true)
	h := dpfHost(f, 1)
	env.putDpu(h, 0, "Node Effect", nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		pending := scalar[int](f, "SELECT count(*) FROM machine_pending_actions WHERE machine_id = $1 AND kind = 'dpu_service_sync' AND completed_at IS NULL", h.host.String())
		queued := scalar[int](f, "SELECT count(*) FROM "+QueuedObjectsTableName+" WHERE object_id = $1", h.host.String())
		if pending == 1 && queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending actions %d, queue entries %d; want 1 and 1", pending, queued)
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.exec("DELETE FROM "+QueuedObjectsTableName+" WHERE object_id = $1", h.host.String())
}

// operatorToReady lets the simulated operator take the host's registered
// DPUs to Ready, answering its two handshakes with the SDK operations the
// state handler uses.
func (e *dpfEnv) operatorToReady(f *fixture, h *testHost) {
	f.t.Helper()
	operator := &dpfsim.Operator{Client: e.client, PhaseDwell: time.Millisecond}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := operator.ReconcileAll(bg); err != nil {
			f.t.Fatal(err)
		}
		ready := 0
		for i := range h.dpus {
			if dpfAt(e.server.Object(dpfProvisioningAPI+"dpus", dpfDpuName(h, i)), "status", "phase") == "Ready" {
				ready++
			}
		}
		if ready == len(h.dpus) {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatal("the simulated operator did not take the DPUs to Ready")
		}
		if err := e.sdk.ReleaseMaintenanceHold(bg, dpfNodeName(h)); err != nil {
			f.t.Fatal(err)
		}
		if required, err := e.sdk.IsRebootRequired(bg, dpfNodeName(h)); err != nil {
			f.t.Fatal(err)
		} else if required {
			if err := e.sdk.RebootComplete(bg, dpfNodeName(h)); err != nil {
				f.t.Fatal(err)
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// The Ready state's pending DPU service sync: the hold is released and the
// action completed only when every DPU matches its DPUDeployment. The
// DPUDeployments are the ones Core's startup initialization writes and the
// DPU CR is the one the simulated operator creates.
func TestDpfReadyReleasesHoldForPendingSync(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *dpfEnv, *testHost) {
		f := newFixture(t)
		f.site.Ready.RotationGateTTL = 0
		env := newDpfEnv(f, false)
		if err := env.sdk.InitializeResources(bg, env.cfg); err != nil {
			t.Fatalf("DPF startup initialization: %v", err)
		}
		h := readyHost(f, 1)
		dpfPrepare(f, h)
		env.register(f, h)
		env.operatorToReady(f, h)
		h.setState(readyState, time.Now())
		env.putHold(h)
		f.exec("INSERT INTO machine_pending_actions (machine_id, kind) VALUES ($1, 'dpu_service_sync')", h.host.String())
		return f, env, h
	}
	outstanding := func(f *fixture, h *testHost) int {
		return scalar[int](f, "SELECT count(*) FROM machine_pending_actions WHERE machine_id = $1 AND completed_at IS NULL", h.host.String())
	}

	t.Run("dpus current", func(t *testing.T) {
		f, env, h := setup(t)
		f.run(h)
		h.wantState(readyState)
		if o := h.outcome(); o.Outcome == statecontroller.OutcomeError {
			t.Fatalf("outcome: %s", o.Err)
		}
		if got := env.holdAnnotation(h); got != "false" {
			t.Fatalf("hold annotation = %v, want false", got)
		}
		if n := outstanding(f, h); n != 0 {
			t.Fatalf("%d pending actions outstanding, want 0", n)
		}
	})
	t.Run("dpu outdated", func(t *testing.T) {
		f, env, h := setup(t)
		// The site's deployment moves to another BFB; the DPU still runs
		// the one it was provisioned with.
		owner, _ := dpfAt(env.server.Object(dpfProvisioningAPI+"dpus", dpfDpuName(h, 0)), "metadata", "labels", dpf.DpuOwnedByDeploymentLabel).(string)
		name := strings.TrimPrefix(owner, dpf.Namespace+"_")
		if err := env.client.MergePatch(bg, dpf.ResourceDPUDeployment, dpf.Namespace, name, map[string]any{
			"spec": map[string]any{"dpus": map[string]any{"bfb": "a-newer-bfb"}}}); err != nil {
			t.Fatalf("DPUDeployment %q: %v", name, err)
		}
		f.run(h)
		h.wantState(readyState)
		if o := h.outcome(); o.Outcome == statecontroller.OutcomeError {
			t.Fatalf("outcome: %s", o.Err)
		}
		if got := env.holdAnnotation(h); got != "true" {
			t.Fatalf("hold annotation = %v, want it held", got)
		}
		if n := outstanding(f, h); n != 1 {
			t.Fatalf("%d pending actions outstanding, want 1", n)
		}
	})
}
