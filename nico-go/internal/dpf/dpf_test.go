package dpf_test

// These tests run the DPF client and SDK against kubefake, a fake Kubernetes
// API server in this process. No Kubernetes cluster is involved.

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf/dpfsim"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf/kubefake"
)

const (
	provisioning = "/apis/provisioning.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/"
	svc          = "/apis/svc.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/"
	core         = "/api/v1/namespaces/dpf-operator-system/"
	bf3Key       = "carbide.nvidia.com/controlled.node.v2"
	gb200Key     = "carbide.nvidia.com/controlled.node.v2-gb200"
)

var bg = context.Background()

func testLabeler() *dpf.Labeler {
	return &dpf.Labeler{
		NodeLabelKey: bf3Key,
		DeploymentTypeLabels: map[dpf.DeploymentType]map[string]string{
			dpf.DeploymentBf3:      {dpf.DpuEnabledNodeLabel: "true", bf3Key: "true"},
			dpf.DeploymentBf3Gb200: {dpf.DpuEnabledNodeLabel: "true", gb200Key: "true"},
		},
	}
}

func newClient(t *testing.T, server *kubefake.Server) *dpf.Client {
	t.Helper()
	client, err := dpf.NewClient(dpf.ClientConfig{BaseURL: server.URL, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func seedOperatorConfig(server *kubefake.Server, version string) {
	server.Put("/apis/operator.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/dpfoperatorconfigs", map[string]any{
		"apiVersion": "operator.dpu.nvidia.com/v1alpha1", "kind": "DPFOperatorConfig",
		"metadata": map[string]any{"name": "dpfoperatorconfig", "namespace": "dpf-operator-system"},
		"status":   map[string]any{"version": version},
	})
}

func seedDeployment(server *kubefake.Server, name, bfb, flavor string, matchLabels map[string]string) {
	labels := map[string]any{}
	for k, v := range matchLabels {
		labels[k] = v
	}
	server.Put(svc+"dpudeployments", map[string]any{
		"apiVersion": "svc.dpu.nvidia.com/v1alpha1", "kind": "DPUDeployment",
		"metadata": map[string]any{"name": name, "namespace": "dpf-operator-system"},
		"spec": map[string]any{"dpus": map[string]any{
			"bfb": bfb, "flavor": flavor,
			"dpuSets": []any{map[string]any{"nameSuffix": "set", "dpuNodeSelector": map[string]any{"matchLabels": labels}}},
		}},
	})
}

func newSDK(t *testing.T, server *kubefake.Server) *dpf.SDK {
	t.Helper()
	seedOperatorConfig(server, "v30.0.0")
	sdk, err := dpf.Build(bg, dpf.BuildOptions{
		Client: newClient(t, server), Labeler: testLabeler(),
		PasswordProvider: dpf.StaticBmcPassword("site-bmc-password"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return sdk
}

func at(obj map[string]any, path ...string) any {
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

// TestRequiredOperatorVersionMatchesManifest compares the embedded minimum
// operator version with helm-prereqs/dpf-versions.toml, which Core embeds.
func TestRequiredOperatorVersionMatchesManifest(t *testing.T) {
	path := filepath.Join("..", "..", "..", "helm-prereqs", "dpf-versions.toml")
	if dir := os.Getenv("NICO_GO_REPO_ROOT"); dir != "" {
		path = filepath.Join(dir, "helm-prereqs", "dpf-versions.toml")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("the version manifest is not readable from here (%v); set NICO_GO_REPO_ROOT", err)
	}
	match := regexp.MustCompile(`(?m)^version\s*=\s*"([^"]+)"`).FindSubmatch(data)
	if match == nil {
		t.Fatalf("no version in %s", path)
	}
	if string(match[1]) != dpf.RequiredOperatorVersion {
		t.Fatalf("RequiredOperatorVersion = %q, manifest says %q", dpf.RequiredOperatorVersion, match[1])
	}
}

func TestClientAgainstFakeAPIServer(t *testing.T) {
	server := kubefake.New()
	defer server.Close()
	client := newClient(t, server)
	ns := dpf.Namespace
	newNode := func(name string, labels map[string]string) *dpf.DPUNode {
		return &dpf.DPUNode{APIVersion: "provisioning.dpu.nvidia.com/v1alpha1", Kind: "DPUNode",
			Metadata: dpf.ObjectMeta{Name: name, Namespace: ns, Labels: labels}}
	}

	// get of a missing object: found is false, no error.
	var got dpf.DPUNode
	if found, err := client.Get(bg, dpf.ResourceDPUNode, ns, "node-a", &got); err != nil || found {
		t.Fatalf("get missing: found=%v err=%v", found, err)
	}

	// create, then get.
	var created dpf.DPUNode
	if err := client.Create(bg, dpf.ResourceDPUNode, ns, newNode("node-a", map[string]string{"k": "a"}), &created); err != nil {
		t.Fatal(err)
	}
	if created.Metadata.UID == "" || created.Metadata.ResourceVersion == "" {
		t.Fatalf("created object has no uid or resourceVersion: %+v", created.Metadata)
	}
	if found, err := client.Get(bg, dpf.ResourceDPUNode, ns, "node-a", &got); err != nil || !found || got.Metadata.Labels["k"] != "a" {
		t.Fatalf("get: found=%v err=%v obj=%+v", found, err, got)
	}

	// create of an existing object: 409 AlreadyExists.
	err := client.Create(bg, dpf.ResourceDPUNode, ns, newNode("node-a", nil), nil)
	var apiErr *dpf.APIError
	if !errors.As(err, &apiErr) || !apiErr.IsAlreadyExists() || apiErr.Code != 409 {
		t.Fatalf("duplicate create: %v", err)
	}
	if !dpf.IsAlreadyExistsOrConflict(err) {
		t.Fatalf("IsAlreadyExistsOrConflict(%v) = false", err)
	}

	// merge patch of a missing object: 404.
	err = client.MergePatch(bg, dpf.ResourceDPUNode, ns, "node-missing", map[string]any{"metadata": map[string]any{"labels": map[string]any{"x": "y"}}})
	if !dpf.IsNotFound(err) {
		t.Fatalf("patch missing: %v", err)
	}

	// merge patch sets and, with null, removes.
	patch := map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "1", "b": "2"}}}
	if err := client.MergePatch(bg, dpf.ResourceDPUNode, ns, "node-a", patch); err != nil {
		t.Fatal(err)
	}
	patch = map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": nil}}}
	if err := client.MergePatch(bg, dpf.ResourceDPUNode, ns, "node-a", patch); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(bg, dpf.ResourceDPUNode, ns, "node-a", &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Metadata.Annotations["a"]; ok || got.Metadata.Annotations["b"] != "2" {
		t.Fatalf("annotations after patches: %v", got.Metadata.Annotations)
	}

	// a patch conditional on a stale resourceVersion: 409 Conflict.
	err = client.MergePatch(bg, dpf.ResourceDPUNode, ns, "node-a", map[string]any{
		"metadata": map[string]any{"resourceVersion": created.Metadata.ResourceVersion, "labels": map[string]any{"k": "stale"}}})
	if !errors.As(err, &apiErr) || !apiErr.IsConflict() {
		t.Fatalf("stale patch: %v", err)
	}

	// the status subresource changes only the status; the main resource
	// does not change it.
	if err := client.MergePatchStatus(bg, dpf.ResourceDPUNode, ns, "node-a", map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"k": "from-status"}}, "status": map[string]any{"phase": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := client.MergePatch(bg, dpf.ResourceDPUNode, ns, "node-a", map[string]any{"status": map[string]any{"phase": "y"}}); err != nil {
		t.Fatal(err)
	}
	stored := server.Object(provisioning+"dpunodes", "node-a")
	if at(stored, "status", "phase") != "x" || at(stored, "metadata", "labels", "k") != "a" {
		t.Fatalf("status subresource: %v", stored)
	}

	// server-side apply creates and then merges.
	applied := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "cm", "namespace": ns}, "data": map[string]any{"k": "1"}}
	for _, value := range []string{"1", "2"} {
		applied["data"] = map[string]any{"k": value}
		if err := client.Apply(bg, dpf.ResourceConfigMap, ns, "cm", applied, dpf.FieldManager, true); err != nil {
			t.Fatal(err)
		}
	}
	if at(server.Object(core+"configmaps", "cm"), "data", "k") != "2" {
		t.Fatalf("applied config map: %v", server.Object(core+"configmaps", "cm"))
	}
	var applyRequest *kubefake.Request
	for _, r := range server.Requests() {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.Path, "/configmaps/cm") {
			applyRequest = &r
			break
		}
	}
	if applyRequest == nil || applyRequest.ContentType != "application/apply-patch+yaml" ||
		!strings.Contains(applyRequest.Query, "fieldManager=carbide-dpf-sdk") || !strings.Contains(applyRequest.Query, "force=true") {
		t.Fatalf("apply request: %+v", applyRequest)
	}

	// list with a label selector.
	if err := client.Create(bg, dpf.ResourceDPUNode, ns, newNode("node-b", map[string]string{"k": "b"}), nil); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []dpf.DPUNode `json:"items"`
	}
	if err := client.List(bg, dpf.ResourceDPUNode, ns, "k=b", &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Metadata.Name != "node-b" {
		t.Fatalf("list k=b: %+v", list.Items)
	}

	// watch from the start delivers the history and then new changes.
	events := make(chan dpf.WatchEvent, 16)
	watchCtx, cancel := context.WithCancel(bg)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = client.Watch(watchCtx, dpf.ResourceDPUNode, ns, "k=b", "", func(e dpf.WatchEvent) error {
			events <- e
			return nil
		})
	}()
	expect := func(kind string) {
		t.Helper()
		select {
		case e := <-events:
			if e.Type != kind || !strings.Contains(string(e.Object), `"node-b"`) {
				t.Fatalf("watch event %s %s, want %s of node-b", e.Type, e.Object, kind)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s watch event", kind)
		}
	}
	expect("ADDED")
	if err := client.MergePatch(bg, dpf.ResourceDPUNode, ns, "node-b", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"x": "1"}}}); err != nil {
		t.Fatal(err)
	}
	expect("MODIFIED")

	// delete with a wrong UID precondition: 409; with the right one: gone.
	err = client.Delete(bg, dpf.ResourceDPUNode, ns, "node-b", &dpf.Preconditions{UID: "not-the-uid"})
	if !errors.As(err, &apiErr) || !apiErr.IsConflict() {
		t.Fatalf("delete with a wrong uid: %v", err)
	}
	var nodeB dpf.DPUNode
	if _, err := client.Get(bg, dpf.ResourceDPUNode, ns, "node-b", &nodeB); err != nil {
		t.Fatal(err)
	}
	if err := client.Delete(bg, dpf.ResourceDPUNode, ns, "node-b", &dpf.Preconditions{UID: nodeB.Metadata.UID}); err != nil {
		t.Fatal(err)
	}
	expect("DELETED")
	cancel()
	wg.Wait()
	if err := client.Delete(bg, dpf.ResourceDPUNode, ns, "node-b", nil); !dpf.IsNotFound(err) {
		t.Fatalf("delete missing: %v", err)
	}

	// every request carried the bearer token is checked by the hook below.
	server.FailWith(func(r *http.Request) int {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			return http.StatusUnauthorized
		}
		return 0
	})
	if _, err := client.Get(bg, dpf.ResourceDPUNode, ns, "node-a", &got); err != nil {
		t.Fatalf("request without the bearer token: %v", err)
	}
	server.FailWith(func(*http.Request) int { return http.StatusInternalServerError })
	if _, err := client.Get(bg, dpf.ResourceDPUNode, ns, "node-a", &got); !errors.As(err, &apiErr) || apiErr.Code != 500 {
		t.Fatalf("server error: %v", err)
	}
}

func TestBuildChecksOperatorVersionAndPublishesSharedSecret(t *testing.T) {
	build := func(server *kubefake.Server, provider dpf.BmcPasswordProvider) (*dpf.SDK, error) {
		return dpf.Build(bg, dpf.BuildOptions{Client: newClient(t, server), Labeler: testLabeler(), PasswordProvider: provider})
	}
	t.Run("no DPFOperatorConfig", func(t *testing.T) {
		server := kubefake.New()
		defer server.Close()
		if _, err := build(server, dpf.StaticBmcPassword("pw")); err == nil || !strings.HasPrefix(err.Error(), "kubernetes client error: ") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no status.version", func(t *testing.T) {
		server := kubefake.New()
		defer server.Close()
		server.Put("/apis/operator.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/dpfoperatorconfigs",
			map[string]any{"metadata": map[string]any{"name": "dpfoperatorconfig"}})
		_, err := build(server, dpf.StaticBmcPassword("pw"))
		if err == nil || err.Error() != "invalid state: DPFOperatorConfig dpfoperatorconfig has no status.version" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("operator below the minimum", func(t *testing.T) {
		server := kubefake.New()
		defer server.Close()
		seedOperatorConfig(server, "v29.9.9")
		_, err := build(server, dpf.StaticBmcPassword("pw"))
		want := "configuration error: installed DPF operator version 29.9.9 is below the minimum 30.0.0 required by NICo"
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %s", err, want)
		}
		if names := server.Names(core + "secrets"); len(names) != 0 {
			t.Fatalf("secrets written before the version check passed: %v", names)
		}
	})
	t.Run("simulated operator version", func(t *testing.T) {
		server := kubefake.New()
		defer server.Close()
		seedOperatorConfig(server, dpfsim.OperatorVersion)
		sdk, err := build(server, dpf.StaticBmcPassword("site-bmc-password"))
		if err != nil {
			t.Fatal(err)
		}
		if got := sdk.OperatorVersion().String(); got != "30.0.0" {
			t.Fatalf("operator version = %s", got)
		}
		if !sdk.SupportsPerDpuBmcCredentials() {
			t.Fatal("30.0.0 must support per-DPU BMC credentials (>= 26.8.0)")
		}
		secret := server.Object(core+"secrets", "bmc-shared-password")
		want := base64.StdEncoding.EncodeToString([]byte("site-bmc-password"))
		if at(secret, "data", "password") != want {
			t.Fatalf("shared secret = %v", secret)
		}
		// An existing shared Secret is left as it is.
		if _, err := build(server, dpf.StaticBmcPassword("another-password")); err != nil {
			t.Fatal(err)
		}
		if at(server.Object(core+"secrets", "bmc-shared-password"), "data", "password") != want {
			t.Fatal("an existing shared Secret was overwritten")
		}
	})
}

func deviceInfo(id string, primary bool) dpf.DpuDeviceInfo {
	return dpf.DpuDeviceInfo{
		DeviceID: id, DpuBmcIP: netip.MustParseAddr("10.1.2.3"), HostBmcIP: netip.MustParseAddr("10.1.2.4"),
		SerialNumber: "SN-" + id, DpuMachineID: "fm100d-" + id, IsPrimary: primary,
	}
}

func TestRegistrationObjects(t *testing.T) {
	server := kubefake.New()
	defer server.Close()
	sdk := newSDK(t, server)

	secretName, err := sdk.EnsureBmcCredentialSecret(bg, "aa-bb-cc-00-00-01", nil, "dpu-bmc-password")
	if err != nil {
		t.Fatal(err)
	}
	if secretName != "aa-bb-cc-00-00-01-initial" {
		t.Fatalf("secret name = %s", secretName)
	}
	secret := server.Object(core+"secrets", secretName)
	if at(secret, "immutable") != true || at(secret, "type") != "Opaque" ||
		at(secret, "metadata", "labels", "carbide.nvidia.com/bmc-credential-device") != "aa-bb-cc-00-00-01" ||
		at(secret, "data", "password") != base64.StdEncoding.EncodeToString([]byte("dpu-bmc-password")) {
		t.Fatalf("per-DPU secret = %v", secret)
	}
	// The same call again verifies the stored Secret; another password does
	// not match it.
	if _, err := sdk.EnsureBmcCredentialSecret(bg, "aa-bb-cc-00-00-01", nil, "dpu-bmc-password"); err != nil {
		t.Fatal(err)
	}
	_, err = sdk.EnsureBmcCredentialSecret(bg, "aa-bb-cc-00-00-01", nil, "other")
	if err == nil || err.Error() != "invalid state: BMC credential Secret aa-bb-cc-00-00-01-initial does not match the requested immutable credential" {
		t.Fatalf("err = %v", err)
	}
	version := uint32(3)
	if name, err := sdk.EnsureBmcCredentialSecret(bg, "aa-bb-cc-00-00-01", &version, "v3"); err != nil || name != "aa-bb-cc-00-00-01-v3" {
		t.Fatalf("versioned secret %q: %v", name, err)
	}

	if err := sdk.RegisterDpuDevice(bg, deviceInfo("aa-bb-cc-00-00-01", true), nil, &secretName); err != nil {
		t.Fatal(err)
	}
	device := server.Object(provisioning+"dpudevices", "device-aa-bb-cc-00-00-01")
	for path, want := range map[string]any{
		"metadata.labels.carbide.nvidia.com/dpu-machine-id":    "fm100d-aa-bb-cc-00-00-01",
		"metadata.labels.carbide.nvidia.com/controlled.device": "true",
		"metadata.labels.carbide.nvidia.com/host-bmc-ip":       "10.1.2.4",
		"metadata.labels.carbide.nvidia.com/is-primary-dpu":    "true",
		"spec.bmcIp":                   "10.1.2.3",
		"spec.serialNumber":            "SN-aa-bb-cc-00-00-01",
		"spec.bmcCredentialSecretName": "aa-bb-cc-00-00-01-initial",
		"spec.bmcFactoryResetPolicy":   "Never",
	} {
		var got any
		if rest, ok := strings.CutPrefix(path, "metadata.labels."); ok {
			got = at(device, "metadata", "labels", rest)
		} else {
			got = at(device, strings.Split(path, ".")...)
		}
		if got != want {
			t.Errorf("DPUDevice %s = %v, want %v (object %v)", path, got, want, device)
		}
	}
	if at(device, "spec", "cluster", "nodeLabels", "carbide.nvidia.com/dpu-machine-id") != "fm100d-aa-bb-cc-00-00-01" {
		t.Errorf("DPUDevice spec.cluster.nodeLabels = %v", at(device, "spec", "cluster"))
	}
	// Registering again is a no-op; with another credential it is refused.
	before := at(device, "metadata", "resourceVersion")
	if err := sdk.RegisterDpuDevice(bg, deviceInfo("aa-bb-cc-00-00-01", true), nil, &secretName); err != nil {
		t.Fatal(err)
	}
	if after := at(server.Object(provisioning+"dpudevices", "device-aa-bb-cc-00-00-01"), "metadata", "resourceVersion"); after != before {
		t.Fatalf("a repeated registration changed the DPUDevice: %v -> %v", before, after)
	}

	nodeInfo := dpf.DpuNodeInfo{NodeID: "aa-bb-cc-00-00-09", HostBmcIP: netip.MustParseAddr("fd00::1"),
		DeviceIDs: []string{"aa-bb-cc-00-00-01"}, DeploymentType: dpf.DeploymentBf3Gb200}
	if err := sdk.RegisterDpuNode(bg, nodeInfo); err != nil {
		t.Fatal(err)
	}
	node := server.Object(provisioning+"dpunodes", "node-aa-bb-cc-00-00-09")
	if at(node, "metadata", "labels", gb200Key) != "true" ||
		at(node, "metadata", "labels", "feature.node.kubernetes.io/dpu-enabled") != "true" ||
		at(node, "metadata", "labels", "carbide.nvidia.com/host-bmc-ip") != "fd00-0000-0000-0000-0000-0000-0000-0001" {
		t.Fatalf("DPUNode labels = %v", at(node, "metadata", "labels"))
	}
	dpus, _ := at(node, "spec", "dpus").([]any)
	if len(dpus) != 1 || at(dpus[0].(map[string]any), "name") != "device-aa-bb-cc-00-00-01" {
		t.Fatalf("DPUNode spec.dpus = %v", dpus)
	}
	if _, ok := at(node, "spec", "nodeRebootMethod", "external").(map[string]any); !ok {
		t.Fatalf("DPUNode spec.nodeRebootMethod = %v", at(node, "spec", "nodeRebootMethod"))
	}
	if err := sdk.RegisterDpuNode(bg, nodeInfo); err != nil {
		t.Fatalf("repeated node registration: %v", err)
	}

	// The node carries the GB200 labels, not the generic BF3 ones.
	if ok, err := sdk.VerifyNodeLabels(bg, "node-aa-bb-cc-00-00-09", dpf.DeploymentBf3Gb200); err != nil || !ok {
		t.Fatalf("verify GB200 labels: %v %v", ok, err)
	}
	if ok, err := sdk.VerifyNodeLabels(bg, "node-aa-bb-cc-00-00-09", dpf.DeploymentBf3); err != nil || ok {
		t.Fatalf("verify BF3 labels: %v %v", ok, err)
	}
	if ok, err := sdk.VerifyNodeLabels(bg, "node-missing", dpf.DeploymentBf3); err != nil || !ok {
		t.Fatalf("a missing node must verify: %v %v", ok, err)
	}
	if _, err := sdk.VerifyNodeLabels(bg, "node-aa-bb-cc-00-00-09", dpf.DeploymentBf4Generic); err == nil ||
		err.Error() != "configuration error: no DPUDeployment configured for Bf4Generic" {
		t.Fatalf("verify an unconfigured deployment: %v", err)
	}
}

func TestRebootHoldAndPhaseObservation(t *testing.T) {
	server := kubefake.New()
	defer server.Close()
	sdk := newSDK(t, server)
	const nodeName, deviceID = "node-aa-bb-cc-00-00-09", "aa-bb-cc-00-00-01"
	const dpuName = "node-aa-bb-cc-00-00-09-device-aa-bb-cc-00-00-01"

	if _, err := sdk.IsRebootRequired(bg, nodeName); err == nil || err.Error() != "resource not found: DPUNode 'node-aa-bb-cc-00-00-09'" {
		t.Fatalf("reboot required of a missing node: %v", err)
	}
	if err := sdk.RegisterDpuNode(bg, dpf.DpuNodeInfo{NodeID: "aa-bb-cc-00-00-09", HostBmcIP: netip.MustParseAddr("10.1.2.4"),
		DeviceIDs: []string{deviceID}, DeploymentType: dpf.DeploymentBf3}); err != nil {
		t.Fatal(err)
	}
	if required, err := sdk.IsRebootRequired(bg, nodeName); err != nil || required {
		t.Fatalf("reboot required without the annotation: %v %v", required, err)
	}
	client := sdk.Client()
	if err := client.MergePatch(bg, dpf.ResourceDPUNode, dpf.Namespace, nodeName, map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{dpf.RestartAnnotation: "", "other": "kept"}}}); err != nil {
		t.Fatal(err)
	}
	// Presence, not value, means a reboot is required.
	if required, err := sdk.IsRebootRequired(bg, nodeName); err != nil || !required {
		t.Fatalf("reboot required with the annotation: %v %v", required, err)
	}
	if err := sdk.RebootComplete(bg, nodeName); err != nil {
		t.Fatal(err)
	}
	annotations, _ := at(server.Object(provisioning+"dpunodes", nodeName), "metadata", "annotations").(map[string]any)
	if _, ok := annotations[dpf.RestartAnnotation]; ok || annotations["other"] != "kept" {
		t.Fatalf("annotations after reboot_complete: %v", annotations)
	}

	// Releasing a hold that does not exist is not an error.
	if err := sdk.ReleaseMaintenanceHold(bg, nodeName); err != nil {
		t.Fatalf("release without a DPUNodeMaintenance: %v", err)
	}
	server.Put(provisioning+"dpunodemaintenances", map[string]any{
		"metadata": map[string]any{"name": nodeName + "-hold", "annotations": map[string]any{dpf.HoldAnnotation: "true"}}})
	if err := sdk.ReleaseMaintenanceHold(bg, nodeName); err != nil {
		t.Fatal(err)
	}
	if got := at(server.Object(provisioning+"dpunodemaintenances", nodeName+"-hold"), "metadata", "annotations", dpf.HoldAnnotation); got != "false" {
		t.Fatalf("hold annotation = %v, want false", got)
	}

	// Phase observations.
	_, err := sdk.GetDpuPhaseObservation(bg, deviceID, nodeName)
	if err == nil || err.Error() != "resource not found: DPU '"+dpuName+"'" {
		t.Fatalf("observation of a missing DPU: %v", err)
	}
	putDpu := func(phase string, extra map[string]any) {
		obj := map[string]any{
			"metadata": map[string]any{"name": dpuName, "namespace": dpf.Namespace},
			"spec":     map[string]any{"dpuNodeName": nodeName, "dpuDeviceName": "device-" + deviceID, "dpuFlavor": "f", "bfb": "b"},
			"status":   map[string]any{"phase": phase},
		}
		for k, v := range extra {
			obj["metadata"].(map[string]any)[k] = v
		}
		server.Put(provisioning+"dpus", obj)
	}
	for phase, want := range map[string]dpf.Phase{
		"OS Installing": {Kind: dpf.PhaseProvisioning, Detail: "OsInstalling"},
		"Node Effect":   {Kind: dpf.PhaseNodeEffect},
		"Rebooting":     {Kind: dpf.PhaseRebooting},
		"Ready":         {Kind: dpf.PhaseReady},
	} {
		putDpu(phase, nil)
		observation, err := sdk.GetDpuPhaseObservation(bg, deviceID, nodeName)
		if err != nil || observation.Phase.Kind != want.Kind || (want.Detail != "" && observation.Phase.Detail != want.Detail) || observation.Failure != nil {
			t.Errorf("phase %q: observation %+v err %v, want %+v", phase, observation, err, want)
		}
	}
	putDpu("Error", nil)
	observation, err := sdk.GetDpuPhaseObservation(bg, deviceID, nodeName)
	if err != nil || observation.Phase.Kind != dpf.PhaseError || observation.Failure == nil ||
		observation.Failure.DpuNodeName != nodeName || observation.Failure.Name == nil || *observation.Failure.Name != dpuName {
		t.Fatalf("error observation: %+v %v", observation, err)
	}
	// A DPU being deleted reports Deleting whatever its stale status says.
	putDpu("Error", map[string]any{"deletionTimestamp": "2026-01-01T00:00:00Z", "finalizers": []any{"x"}})
	observation, err = sdk.GetDpuPhaseObservation(bg, deviceID, nodeName)
	if err != nil || observation.Phase.Kind != dpf.PhaseDeleting || observation.Failure != nil {
		t.Fatalf("deleting observation: %+v %v", observation, err)
	}
}

// TestWatcherCallsBackPerPhase runs the DPU watcher against the fake API
// server and checks the callback each phase fires.
func TestWatcherCallsBackPerPhase(t *testing.T) {
	server := kubefake.New()
	defer server.Close()
	sdk := newSDK(t, server)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()

	calls := make(chan string, 64)
	go sdk.RunWatcher(ctx, sdk.Labeler().DpuLabelSelector(), dpf.WatcherCallbacks{
		OnRebootRequired: func(_ context.Context, _, node string, hostBmcIP netip.Addr) error {
			calls <- "reboot " + node + " " + hostBmcIP.String()
			return nil
		},
		OnDpuReady:          func(_ context.Context, _, _, node string) error { calls <- "ready " + node; return nil },
		OnMaintenanceNeeded: func(_ context.Context, _, node string) error { calls <- "maintenance " + node; return nil },
		OnError:             func(_ context.Context, _, _, node string) error { calls <- "error " + node; return nil },
	})
	put := func(name, phase string, controlled bool) {
		labels := map[string]any{}
		if controlled {
			labels[dpf.ControlledDeviceLabel] = "true"
		}
		server.Put(provisioning+"dpus", map[string]any{
			"metadata": map[string]any{"name": name, "labels": labels},
			"spec":     map[string]any{"dpuNodeName": "node-n", "dpuDeviceName": "device-d", "bmcIP": "10.9.9.9"},
			"status":   map[string]any{"phase": phase},
		})
	}
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("callback %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q callback", want)
		}
	}
	// A DPU that exists before the watcher lists is handled from the list.
	put("dpu-1", "Node Effect", true)
	expect("maintenance node-n")
	// A DPU without the controlled-device label is outside the selector.
	put("dpu-uncontrolled", "Ready", false)
	put("dpu-1", "OS Installing", true)
	put("dpu-1", "Rebooting", true)
	expect("reboot node-n 10.9.9.9")
	put("dpu-1", "Ready", true)
	expect("ready node-n")
	put("dpu-1", "Error", true)
	expect("error node-n")
	select {
	case extra := <-calls:
		t.Fatalf("unexpected callback %q", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestFakeOperatorWalksDpuToReady registers a host's DPUs the way the
// machine controller does and lets dpfsim, the port of dpf-sim-controller,
// play the DPF operator against the fake API server. The test plays NICo's
// side of the two handshakes (release the hold, complete the reboot) with
// the SDK operations the state handler uses.
func TestFakeOperatorWalksDpuToReady(t *testing.T) {
	server := kubefake.New()
	defer server.Close()
	client := newClient(t, server)
	operator := &dpfsim.Operator{Client: client, PhaseDwell: 20 * time.Millisecond, Tick: 5 * time.Millisecond}
	if err := operator.EnsureOperatorConfig(bg); err != nil {
		t.Fatal(err)
	}
	sdk, err := dpf.Build(bg, dpf.BuildOptions{Client: client, Labeler: testLabeler(), PasswordProvider: dpf.StaticBmcPassword("pw")})
	if err != nil {
		t.Fatal(err)
	}
	seedDeployment(server, "carbide-deployment-gb200", "bf-bundle-gb200", "carbide-flavor-gb200",
		testLabeler().DeploymentTypeLabels[dpf.DeploymentBf3Gb200])

	const nodeName = "node-aa-bb-cc-00-00-09"
	devices := []string{"aa-bb-cc-00-00-01", "aa-bb-cc-00-00-02"}
	for i, id := range devices {
		if err := sdk.RegisterDpuDevice(bg, deviceInfo(id, i == 0), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := sdk.RegisterDpuNode(bg, dpf.DpuNodeInfo{NodeID: "aa-bb-cc-00-00-09", HostBmcIP: netip.MustParseAddr("10.1.2.4"),
		DeviceIDs: devices, DeploymentType: dpf.DeploymentBf3Gb200}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	go operator.Run(ctx)

	seen := map[string]bool{}
	reboots := 0
	deadline := time.Now().Add(30 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("DPUs did not reach Ready; phases seen: %v", seen)
		}
		observations, err := sdk.GetDpuPhaseObservationsForDeploymentType(bg, devices, nodeName, dpf.DeploymentBf3Gb200)
		if err != nil {
			t.Fatal(err)
		}
		if observations == nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		ready := 0
		for _, id := range devices {
			observation := observations[id]
			switch observation.Phase.Kind {
			case dpf.PhaseProvisioning:
				seen[observation.Phase.Detail] = true
			case dpf.PhaseNodeEffect:
				seen["NodeEffect"] = true
			case dpf.PhaseRebooting:
				seen["Rebooting"] = true
			case dpf.PhaseReady:
				ready++
			case dpf.PhaseError:
				t.Fatalf("DPU %s in Error: %+v", id, observation.Failure)
			}
		}
		if ready == len(devices) {
			break
		}
		if err := sdk.ReleaseMaintenanceHold(bg, nodeName); err != nil {
			t.Fatal(err)
		}
		required, err := sdk.IsRebootRequired(bg, nodeName)
		if err != nil {
			t.Fatal(err)
		}
		if required {
			reboots++
			if err := sdk.RebootComplete(bg, nodeName); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, phase := range []string{"NodeEffect", "Rebooting", "OsInstalling", "DpuClusterConfig", "HostNetworkConfiguration"} {
		if !seen[phase] {
			t.Errorf("phase %s was never observed (seen %v)", phase, seen)
		}
	}
	if reboots == 0 {
		t.Error("the operator never asked for a host reboot")
	}
	for _, id := range devices {
		dpuName := dpf.DpuCRName(id, "aa-bb-cc-00-00-09")
		dpu := server.Object(provisioning+"dpus", dpuName)
		if at(dpu, "metadata", "labels", dpf.DpuOwnedByDeploymentLabel) != "dpf-operator-system_carbide-deployment-gb200" ||
			at(dpu, "metadata", "labels", dpf.DpuMachineIDLabel) != "fm100d-"+id ||
			at(dpu, "spec", "bmcIP") != "10.1.2.4" ||
			at(dpu, "status", "bfbFile") != "dpf-operator-system-bf-bundle-gb200.bfb" {
			t.Errorf("DPU %s = %v", dpuName, dpu)
		}
		if outdated, err := sdk.IsDpuOutdated(bg, dpuName); err != nil || outdated {
			t.Errorf("IsDpuOutdated(%s) = %v, %v; want false", dpuName, outdated, err)
		}
	}
}
