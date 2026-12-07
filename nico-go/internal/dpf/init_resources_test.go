package dpf

// These tests run InitializeResources against a fake Kubernetes API server
// (net/http/httptest) that records every request. It is not a cluster: it
// stores what is sent and answers create, apply, get, list and delete the
// way the API server's HTTP contract does, and it validates nothing against
// the DPF CRDs.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// initRecordedRequest is one request the fake API server received.
type initRecordedRequest struct {
	Method      string
	Path        string
	Query       string
	ContentType string
	Body        []byte
}

// initFakeAPIServer is an in-memory stand-in for the Kubernetes API server.
type initFakeAPIServer struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	requests []initRecordedRequest
	// objects maps "<plural>/<name>" to the stored JSON.
	objects map[string][]byte
	// failApply names a plural whose server-side applies answer 500.
	failApply string
}

func newInitFakeAPIServer(t *testing.T) *initFakeAPIServer {
	t.Helper()
	fake := &initFakeAPIServer{t: t, objects: map[string][]byte{}}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *initFakeAPIServer) status(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"code": code, "reason": reason, "message": message,
	})
}

func (f *initFakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, initRecordedRequest{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		ContentType: r.Header.Get("Content-Type"), Body: body,
	})

	// /apis/<group>/<version>/namespaces/<namespace>/<plural>[/<name>]
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 6 || parts[0] != "apis" || parts[3] != "namespaces" || parts[4] != Namespace {
		f.status(w, http.StatusNotFound, "NotFound", "unexpected path "+r.URL.Path)
		return
	}
	plural, name := parts[5], ""
	if len(parts) > 6 {
		name = parts[6]
	}
	key := plural + "/" + name

	switch {
	case r.Method == http.MethodPost && name == "":
		var object struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(body, &object); err != nil || object.Metadata.Name == "" {
			f.status(w, http.StatusBadRequest, "BadRequest", "object has no metadata.name")
			return
		}
		key = plural + "/" + object.Metadata.Name
		if _, exists := f.objects[key]; exists {
			f.status(w, http.StatusConflict, "AlreadyExists", plural+" \""+object.Metadata.Name+"\" already exists")
			return
		}
		f.objects[key] = body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	case r.Method == http.MethodPatch && name != "":
		if plural == f.failApply {
			f.status(w, http.StatusInternalServerError, "InternalError", "apply refused")
			return
		}
		f.objects[key] = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	case r.Method == http.MethodGet && name != "":
		object, exists := f.objects[key]
		if !exists {
			f.status(w, http.StatusNotFound, "NotFound", plural+" \""+name+"\" not found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(object)
	case r.Method == http.MethodGet:
		items := []json.RawMessage{}
		for objectKey, object := range f.objects {
			if strings.HasPrefix(objectKey, plural+"/") {
				items = append(items, object)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case r.Method == http.MethodDelete && name != "":
		if _, exists := f.objects[key]; !exists {
			f.status(w, http.StatusNotFound, "NotFound", plural+" \""+name+"\" not found")
			return
		}
		delete(f.objects, key)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
	default:
		f.status(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method+" "+r.URL.Path)
	}
}

// seed stores an object as if it had been created earlier.
func (f *initFakeAPIServer) seed(plural, name, object string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[plural+"/"+name] = []byte(object)
}

// take returns the requests recorded so far and forgets them.
func (f *initFakeAPIServer) take() []initRecordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

// stored returns the stored object, failing the test when there is none.
func (f *initFakeAPIServer) stored(plural, name string) []byte {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	object, exists := f.objects[plural+"/"+name]
	if !exists {
		f.t.Fatalf("the fake API server holds no %s/%s", plural, name)
	}
	return object
}

// sdk builds an SDK on the fake server the way Core builds its own: the
// labeler comes from the same configuration (setup.rs:1411). It skips
// Build, which reads the operator version and writes the BMC Secret; those
// are not part of resource initialization.
func (f *initFakeAPIServer) sdk(cfg *InitSiteConfig) *SDK {
	f.t.Helper()
	client, err := NewClient(ClientConfig{BaseURL: f.server.URL})
	if err != nil {
		f.t.Fatalf("NewClient: %v", err)
	}
	return &SDK{
		client:    client,
		namespace: Namespace,
		labeler: &Labeler{
			NodeLabelKey:         cfg.Bf3NodeLabelKey(),
			DeploymentTypeLabels: BuildDeploymentTypeLabels(cfg),
		},
	}
}

// initSimulationSiteConfig decodes the `[dpf]` table of
// helm-prereqs/values/nico-core-simulation.yaml, written as JSON with
// Core's key names, over the defaults of every other table.
func initSimulationSiteConfig(t *testing.T) *InitSiteConfig {
	t.Helper()
	return initSiteConfigFromJSON(t, `{"enabled": true, "docker_image_pull_secret": "nico-pull-secret"}`)
}

func initSiteConfigFromJSON(t *testing.T, dpfJSON string) *InitSiteConfig {
	t.Helper()
	cfg := DefaultInitSiteConfig()
	decoder := json.NewDecoder(strings.NewReader(dpfJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg.Dpf); err != nil {
		t.Fatalf("decode [dpf] %s: %v", dpfJSON, err)
	}
	return cfg
}

const (
	initTestGroupSvc  = "/apis/svc.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/"
	initTestGroupProv = "/apis/provisioning.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/"
	// initTestBfbName is "bf-bundle-" and the SHA-256 of Core's default
	// bfb_url (cfg/file.rs default_dpf_bfb_url), computed with shasum.
	initTestBfbName = "bf-bundle-63b64df808d6fd270db2fc1882e2c2e2f59831202ce72c918791b99fe6ffed51"
)

// initTestInterfaceNames is the BF3 inventory at the default num_of_vfs of
// 16: build_dpu_interfaces_vec without pf1hpf.
var initTestInterfaceNames = []string{
	"p0", "pf0hpf",
	"pf0vf0", "pf0vf1", "pf0vf2", "pf0vf3", "pf0vf4", "pf0vf5", "pf0vf6",
	"pf0vf7", "pf0vf8", "pf0vf9", "pf0vf10", "pf0vf11", "pf0vf12", "pf0vf13",
	"p1",
}

// initExpectedDeploymentRequests is the request sequence of one
// deployment's create_initialization_objects. suffix is the deployment's
// service CR suffix, "" for BF3.
func initExpectedDeploymentRequests(deploymentName, suffix string) []string {
	crName := func(name string) string {
		if suffix == "" {
			return name
		}
		return name + "-" + suffix
	}
	requests := []string{
		"POST " + initTestGroupProv + "bfbs",
		"POST " + initTestGroupProv + "dpuflavors",
	}
	for _, name := range initTestInterfaceNames {
		// DPUServiceInterfaces are unscoped: both deployments apply the
		// same names.
		requests = append(requests, "PATCH "+initTestGroupSvc+"dpuserviceinterfaces/"+name)
	}
	for _, service := range []struct {
		name string
		nad  string
	}{
		{"dts", ""},
		{"doca-hbn", ""},
		{"carbide-dhcp-server", "mybrsfc-dhcp"},
		{"carbide-dpu-agent", ""},
		{"carbide-fmds", "mybrsfc-fmds"},
		{"carbide-otelcol", ""},
	} {
		requests = append(requests,
			"PATCH "+initTestGroupSvc+"dpuservicetemplates/"+crName(service.name),
			"PATCH "+initTestGroupSvc+"dpuserviceconfigurations/"+crName(service.name))
		if service.nad != "" {
			requests = append(requests, "PATCH "+initTestGroupSvc+"dpuservicenads/"+crName(service.nad))
		}
	}
	return append(requests, "PATCH "+initTestGroupSvc+"dpudeployments/"+deploymentName)
}

func initRequestLines(requests []initRecordedRequest) []string {
	lines := make([]string, len(requests))
	for i, request := range requests {
		lines[i] = request.Method + " " + request.Path
	}
	return lines
}

func initAssertLines(t *testing.T, got, want []string) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for i := 0; i < len(got) || i < len(want); i++ {
		var g, w string
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Fatalf("request %d: got %q, want %q (got %d requests, want %d)", i, g, w, len(got), len(want))
		}
	}
}

// initPostedName is metadata.name of a request body.
func initPostedName(t *testing.T, body []byte) string {
	t.Helper()
	var object struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &object); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	if object.Metadata.Namespace != Namespace {
		t.Fatalf("metadata.namespace = %q, want %q", object.Metadata.Namespace, Namespace)
	}
	return object.Metadata.Name
}

// initDecode decodes JSON into a generic value.
func initDecode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, data)
	}
	return value
}

// initDig walks nested JSON objects.
func initDig(t *testing.T, value any, path ...string) any {
	t.Helper()
	for i, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("%s is not an object", strings.Join(path[:i], "."))
		}
		value, ok = object[key]
		if !ok {
			t.Fatalf("%s is absent", strings.Join(path[:i+1], "."))
		}
	}
	return value
}

func initAssertJSON(t *testing.T, what string, got any, wantJSON string) {
	t.Helper()
	var want any
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("bad expectation for %s: %v", what, err)
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		t.Fatalf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

var initFlavorNamePattern = regexp.MustCompile(`^(.*)-([0-9a-f]{16})$`)

// TestInitializeResourcesDefaultConfigCreatesBothBf3Deployments runs the
// simulation site's configuration and checks the exact set and order of
// requests, and the objects the DPF simulator and the DPF operator read.
func TestInitializeResourcesDefaultConfigCreatesBothBf3Deployments(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	cfg := initSimulationSiteConfig(t)
	if err := fake.sdk(cfg).InitializeResources(context.Background(), cfg); err != nil {
		t.Fatalf("InitializeResources: %v", err)
	}
	requests := fake.take()

	// The order of initialize_dpf_resources: the scoped-interface check,
	// "bf3", "bf3 GB200", then the PF1 cleanup's lookup.
	want := []string{"GET " + initTestGroupSvc + "dpuserviceinterfaces"}
	want = append(want, initExpectedDeploymentRequests("nico-deployment-v2", "")...)
	want = append(want, initExpectedDeploymentRequests("nico-deployment-v2-g", "bf3gb200")...)
	// cleanup_stale_pf1_interfaces looks pf1hpf up, finds none to delete,
	// and wait_for_service_interface_deletions looks once more.
	want = append(want,
		"GET "+initTestGroupSvc+"dpuserviceinterfaces/pf1hpf",
		"GET "+initTestGroupSvc+"dpuserviceinterfaces/pf1hpf")
	initAssertLines(t, initRequestLines(requests), want)

	// Creates are plain JSON posts; everything else is a forced
	// server-side apply by Core's field manager.
	var flavorNames []string
	for _, request := range requests {
		switch request.Method {
		case http.MethodPost:
			if request.ContentType != "application/json" || request.Query != "" {
				t.Errorf("POST %s: content type %q, query %q", request.Path, request.ContentType, request.Query)
			}
			name := initPostedName(t, request.Body)
			if strings.HasSuffix(request.Path, "/bfbs") {
				if name != initTestBfbName {
					t.Errorf("BFB name = %q, want %q", name, initTestBfbName)
				}
				initAssertJSON(t, "BFB", initDecode(t, request.Body), `{
					"apiVersion": "provisioning.dpu.nvidia.com/v1alpha1", "kind": "BFB",
					"metadata": {"name": "`+initTestBfbName+`", "namespace": "dpf-operator-system"},
					"spec": {"url": "https://content.mellanox.com/BlueField/BFBs/Ubuntu24.04/bf-bundle-3.6.0-86_26.10_ubuntu-24.04_64k_prod.bfb"}}`)
			} else {
				flavorNames = append(flavorNames, name)
			}
		case http.MethodPatch:
			if request.ContentType != "application/apply-patch+yaml" || request.Query != "fieldManager=carbide-dpf-sdk&force=true" {
				t.Errorf("PATCH %s: content type %q, query %q", request.Path, request.ContentType, request.Query)
			}
			if name := initPostedName(t, request.Body); !strings.HasSuffix(request.Path, "/"+name) {
				t.Errorf("PATCH %s carries metadata.name %q", request.Path, name)
			}
		}
	}

	// Flavor names are "<flavor_name>-<16 hex digits>"; GB200's flavor_name
	// is the BF3 one with "-gb200".
	if len(flavorNames) != 2 {
		t.Fatalf("created %d flavors, want 2", len(flavorNames))
	}
	for i, prefix := range []string{"carbide-dpu-flavor", "carbide-dpu-flavor-gb200"} {
		match := initFlavorNamePattern.FindStringSubmatch(flavorNames[i])
		if match == nil || match[1] != prefix {
			t.Errorf("flavor %d is named %q, want %s-<16 hex digits>", i, flavorNames[i], prefix)
		}
	}
	if flavorNames[0] == "carbide-dpu-flavor-"+strings.TrimPrefix(flavorNames[1], "carbide-dpu-flavor-gb200-") {
		t.Errorf("BF3 and GB200 flavors hash to the same value %q although their nvconfig differs", flavorNames[0])
	}

	for _, deployment := range []struct {
		name       string
		flavorName string
		labelKey   string
		suffix     string
		pfTotalSf  string
	}{
		{"nico-deployment-v2", flavorNames[0], "carbide.nvidia.com/controlled.node.v2", "", "PF_TOTAL_SF=30"},
		{"nico-deployment-v2-g", flavorNames[1], "carbide.nvidia.com/controlled.node.v2-gb200", "-bf3gb200", "PF_TOTAL_SF=128"},
	} {
		t.Run(deployment.name, func(t *testing.T) {
			// The typed read the SDK and the simulator share.
			var typed DPUDeployment
			if err := json.Unmarshal(fake.stored("dpudeployments", deployment.name), &typed); err != nil {
				t.Fatalf("decode DPUDeployment: %v", err)
			}
			if typed.Spec.Dpus.Bfb == nil || *typed.Spec.Dpus.Bfb != initTestBfbName {
				t.Errorf("spec.dpus.bfb = %v, want %q", typed.Spec.Dpus.Bfb, initTestBfbName)
			}
			if typed.Spec.Dpus.Flavor == nil || *typed.Spec.Dpus.Flavor != deployment.flavorName {
				t.Errorf("spec.dpus.flavor = %v, want %q", typed.Spec.Dpus.Flavor, deployment.flavorName)
			}
			if typed.Spec.Dpus.BlueFieldSoftware != nil || typed.Spec.Dpus.FlavorTemplate != nil {
				t.Errorf("a BF3 deployment carries blueFieldSoftware or flavorTemplate")
			}

			object := initDecode(t, fake.stored("dpudeployments", deployment.name))
			initAssertJSON(t, "metadata", initDig(t, object, "metadata"), `{
				"name": "`+deployment.name+`", "namespace": "dpf-operator-system",
				"annotations": {"svc.dpu.nvidia.com/dpudeployment-skip-chain-requestor": ""}}`)
			initAssertJSON(t, "spec.dpus", initDig(t, object, "spec", "dpus"), `{
				"bfb": "`+initTestBfbName+`",
				"dpuSetStrategy": {"type": "OnDelete"},
				"dpuSets": [{
					"dpuNodeSelector": {"matchLabels": {
						"feature.node.kubernetes.io/dpu-enabled": "true",
						"`+deployment.labelKey+`": "true"}},
					"nameSuffix": "default"}],
				"flavor": "`+deployment.flavorName+`",
				"nodeEffect": {"force": false, "hold": true},
				"secureBoot": false}`)
			initAssertJSON(t, "spec.revisionHistoryLimit", initDig(t, object, "spec", "revisionHistoryLimit"), `1000`)
			initAssertJSON(t, "spec.services", initDig(t, object, "spec", "services"), `{
				"dts": {"serviceConfiguration": "dts`+deployment.suffix+`", "serviceTemplate": "dts`+deployment.suffix+`"},
				"doca-hbn": {"serviceConfiguration": "doca-hbn`+deployment.suffix+`", "serviceTemplate": "doca-hbn`+deployment.suffix+`"},
				"carbide-dhcp-server": {"serviceConfiguration": "carbide-dhcp-server`+deployment.suffix+`", "serviceTemplate": "carbide-dhcp-server`+deployment.suffix+`"},
				"carbide-dpu-agent": {
					"dependsOn": [{"name": "carbide-dhcp-server"}, {"name": "carbide-fmds"}, {"name": "doca-hbn"}],
					"serviceConfiguration": "carbide-dpu-agent`+deployment.suffix+`", "serviceTemplate": "carbide-dpu-agent`+deployment.suffix+`"},
				"carbide-fmds": {"serviceConfiguration": "carbide-fmds`+deployment.suffix+`", "serviceTemplate": "carbide-fmds`+deployment.suffix+`"},
				"carbide-otelcol": {
					"dependsOn": [{"name": "carbide-dpu-agent"}, {"name": "carbide-fmds"}, {"name": "dts"}],
					"serviceConfiguration": "carbide-otelcol`+deployment.suffix+`", "serviceTemplate": "carbide-otelcol`+deployment.suffix+`"}}`)

			// One switch per interface, in inventory order. The host PF is
			// chained to HBN, DHCP and FMDS; pf1hpf has no switch.
			initAssertJSON(t, "spec.serviceChains.upgradePolicy",
				initDig(t, object, "spec", "serviceChains", "upgradePolicy"), `{"applyNodeEffect": true}`)
			switches := initDig(t, object, "spec", "serviceChains", "switches").([]any)
			if len(switches) != len(initTestInterfaceNames) {
				t.Fatalf("%d service-chain switches, want %d", len(switches), len(initTestInterfaceNames))
			}
			for i, name := range initTestInterfaceNames {
				initAssertJSON(t, "switch "+name+" first port", switches[i].(map[string]any)["ports"].([]any)[0],
					`{"serviceInterface": {"matchLabels": {"interface": "`+name+`"}}}`)
			}
			initAssertJSON(t, "pf0hpf switch", switches[1], `{"ports": [
				{"serviceInterface": {"matchLabels": {"interface": "pf0hpf"}}},
				{"service": {"interface": "pf0hpf_if", "name": "doca-hbn"}},
				{"service": {"interface": "d_pf0hpf_if", "name": "carbide-dhcp-server"}},
				{"service": {"interface": "f_pf0hpf_if", "name": "carbide-fmds"}}]}`)
			initAssertJSON(t, "pf0vf8 switch", switches[10], `{"ports": [
				{"serviceInterface": {"matchLabels": {"interface": "pf0vf8"}}},
				{"service": {"interface": "pf0vf8_if", "name": "doca-hbn"}}]}`)

			// The flavor the deployment names exists and carries the
			// platform's PF_TOTAL_SF: the reserve of 30 on BF3, the fixed 128
			// on GB200.
			flavor := initDecode(t, fake.stored("dpuflavors", deployment.flavorName))
			parameters := initDig(t, flavor, "spec", "nvconfig").([]any)[0].(map[string]any)["parameters"].([]any)
			if parameters[2] != deployment.pfTotalSf || parameters[11] != "NUM_OF_VFS=16" {
				t.Errorf("nvconfig parameters %v: want %s third and NUM_OF_VFS=16 twelfth", parameters, deployment.pfTotalSf)
			}

			// The DHCP server's endpoints sit on this deployment's own NAD,
			// and the site's pull secret reaches its Helm values.
			dhcp := initDecode(t, fake.stored("dpuserviceconfigurations", "carbide-dhcp-server"+deployment.suffix))
			interfaces := initDig(t, dhcp, "spec", "interfaces").([]any)
			if len(interfaces) != 9 {
				t.Fatalf("DHCP server has %d interfaces, want 9 (the host PF and VF0 through VF7)", len(interfaces))
			}
			initAssertJSON(t, "DHCP first interface", interfaces[0],
				`{"name": "d_pf0hpf_if", "network": "mybrsfc-dhcp`+deployment.suffix+`"}`)
			initAssertJSON(t, "DHCP NAD", initDig(t,
				initDecode(t, fake.stored("dpuservicenads", "mybrsfc-dhcp"+deployment.suffix)), "spec"),
				`{"bridge": "br-sfc", "ipam": false, "resourceType": "sf", "serviceMTU": 1500}`)
			template := initDecode(t, fake.stored("dpuservicetemplates", "carbide-dhcp-server"+deployment.suffix))
			initAssertJSON(t, "DHCP template deploymentServiceName",
				initDig(t, template, "spec", "deploymentServiceName"), `"carbide-dhcp-server"`)
			initAssertJSON(t, "DHCP imagePullSecrets",
				initDig(t, template, "spec", "helmChart", "values", "imagePullSecrets"), `[{"name": "nico-pull-secret"}]`)

			// HBN is attached to every interface, and asks for one SF each.
			hbn := initDecode(t, fake.stored("dpuserviceconfigurations", "doca-hbn"+deployment.suffix))
			if got := len(initDig(t, hbn, "spec", "interfaces").([]any)); got != 17 {
				t.Errorf("HBN has %d interfaces, want 17", got)
			}
			initAssertJSON(t, "HBN upgradePolicy", initDig(t, hbn, "spec", "upgradePolicy"), `{"applyNodeEffect": true}`)
			initAssertJSON(t, "HBN serviceDaemonSet.updateStrategy",
				initDig(t, hbn, "spec", "serviceConfiguration", "serviceDaemonSet", "updateStrategy"),
				`{"rollingUpdate": {"maxUnavailable": "100%"}, "type": "RollingUpdate"}`)
			hbnTemplate := initDecode(t, fake.stored("dpuservicetemplates", "doca-hbn"+deployment.suffix))
			initAssertJSON(t, "HBN SF count",
				initDig(t, hbnTemplate, "spec", "helmChart", "values", "resources", "nvidia.com/bf_sf"), `17`)
		})
	}

	// The unscoped interfaces: no node selector, no NIC selector.
	initAssertJSON(t, "p1", initDecode(t, fake.stored("dpuserviceinterfaces", "p1")), `{
		"apiVersion": "svc.dpu.nvidia.com/v1alpha1", "kind": "DPUServiceInterface",
		"metadata": {"name": "p1", "namespace": "dpf-operator-system"},
		"spec": {"template": {"spec": {"template": {
			"metadata": {"labels": {"interface": "p1"}},
			"spec": {"interfaceType": "physical", "physical": {"interfaceName": "p1"}}}}}}}`)
	initAssertJSON(t, "pf0hpf spec", initDig(t, initDecode(t, fake.stored("dpuserviceinterfaces", "pf0hpf")),
		"spec", "template", "spec", "template", "spec"), `{"interfaceType": "pf", "pf": {"pfID": 0}}`)
	initAssertJSON(t, "pf0vf13 spec", initDig(t, initDecode(t, fake.stored("dpuserviceinterfaces", "pf0vf13")),
		"spec", "template", "spec", "template", "spec"),
		`{"interfaceType": "vf", "vf": {"parentInterfaceRef": "p0", "pfID": 0, "vfID": 13}}`)
}

// TestInitFlavorNameIsHashOfThePostedSpec checks DPUFlavor::unique_name on
// the wire: the name's suffix is the first eight bytes of the SHA-256 of
// the posted spec written the way serde_json writes it (compact, fields in
// the CRD struct's order, no HTML escaping).
func TestInitFlavorNameIsHashOfThePostedSpec(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	cfg := initSimulationSiteConfig(t)
	if err := fake.sdk(cfg).InitializeResources(context.Background(), cfg); err != nil {
		t.Fatalf("InitializeResources: %v", err)
	}
	flavors := 0
	for _, request := range fake.take() {
		if request.Method != http.MethodPost || !strings.HasSuffix(request.Path, "/dpuflavors") {
			continue
		}
		flavors++
		var posted struct {
			Spec json.RawMessage `json:"spec"`
		}
		if err := json.Unmarshal(request.Body, &posted); err != nil {
			t.Fatalf("decode flavor: %v", err)
		}
		// The request body is written by encoding/json's default encoder,
		// which escapes three characters serde_json does not.
		spec := posted.Spec
		for escaped, plain := range map[string]string{`\u003c`: "<", `\u003e`: ">", `\u0026`: "&"} {
			spec = bytes.ReplaceAll(spec, []byte(escaped), []byte(plain))
		}
		for _, b := range spec {
			if b >= 0x80 {
				t.Fatalf("the flavor spec is not ASCII; Go and serde_json escape non-ASCII text differently")
			}
		}
		digest := sha256.Sum256(spec)
		name := initPostedName(t, request.Body)
		if want := hex.EncodeToString(digest[:8]); !strings.HasSuffix(name, "-"+want) {
			t.Errorf("flavor %q does not end in the hash %s of its posted spec", name, want)
		}

		// kopium writes the struct's fields in the alphabetical order of
		// their JSON names.
		var order []string
		decoder := json.NewDecoder(bytes.NewReader(posted.Spec))
		if _, err := decoder.Token(); err != nil {
			t.Fatal(err)
		}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				t.Fatal(err)
			}
			order = append(order, key.(string))
			var skipped json.RawMessage
			if err := decoder.Decode(&skipped); err != nil {
				t.Fatal(err)
			}
		}
		wantOrder := []string{"bfcfgParameters", "configFiles", "dpuMode", "grub", "nvconfig", "ovs", "systemdServices"}
		if !reflect.DeepEqual(order, wantOrder) {
			t.Errorf("flavor spec keys %v, want %v", order, wantOrder)
		}
	}
	if flavors != 2 {
		t.Fatalf("saw %d flavor creates, want 2", flavors)
	}
}

// TestInitializeResourcesSecondRunReusesBfbAndFlavor checks idempotence:
// the BFB's AlreadyExists is taken as success, the flavor's leads to one
// read of the existing flavor, and everything else is applied again with
// the same content.
func TestInitializeResourcesSecondRunReusesBfbAndFlavor(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	cfg := initSimulationSiteConfig(t)
	sdk := fake.sdk(cfg)
	if err := sdk.InitializeResources(context.Background(), cfg); err != nil {
		t.Fatalf("first InitializeResources: %v", err)
	}
	first := fake.take()
	if err := sdk.InitializeResources(context.Background(), cfg); err != nil {
		t.Fatalf("second InitializeResources: %v", err)
	}
	second := fake.take()

	// The second run is the first with a GET after each refused flavor
	// create.
	var want []string
	firstBodies := map[string][]byte{}
	for _, request := range first {
		want = append(want, request.Method+" "+request.Path)
		if request.Method == http.MethodPost && strings.HasSuffix(request.Path, "/dpuflavors") {
			want = append(want, "GET "+request.Path+"/"+initPostedName(t, request.Body))
		}
		if request.Method != http.MethodGet {
			firstBodies[request.Method+" "+request.Path+" "+initPostedName(t, request.Body)] = request.Body
		}
	}
	initAssertLines(t, initRequestLines(second), want)

	compared := 0
	for _, request := range second {
		if request.Method == http.MethodGet {
			continue
		}
		key := request.Method + " " + request.Path + " " + initPostedName(t, request.Body)
		if !bytes.Equal(firstBodies[key], request.Body) {
			t.Errorf("%s: the second run sent a different body", key)
		}
		compared++
	}
	if compared != 2*(2+17+14+1) {
		t.Errorf("compared %d write requests, want %d", compared, 2*(2+17+14+1))
	}
}

// TestInitializeResourcesRefusesFlavorBeingDeleted is the deletionTimestamp
// guard of create_dpu_flavor.
func TestInitializeResourcesRefusesFlavorBeingDeleted(t *testing.T) {
	cfg := initSimulationSiteConfig(t)

	// Learn the BF3 flavor's name from a run on another server.
	scout := newInitFakeAPIServer(t)
	if err := scout.sdk(cfg).InitializeResources(context.Background(), cfg); err != nil {
		t.Fatalf("InitializeResources: %v", err)
	}
	flavorName := ""
	for _, request := range scout.take() {
		if request.Method == http.MethodPost && strings.HasSuffix(request.Path, "/dpuflavors") {
			flavorName = initPostedName(t, request.Body)
			break
		}
	}

	fake := newInitFakeAPIServer(t)
	fake.seed("dpuflavors", flavorName,
		`{"metadata": {"name": "`+flavorName+`", "namespace": "dpf-operator-system", "deletionTimestamp": "2026-12-06T00:00:00Z"}}`)
	err := fake.sdk(cfg).InitializeResources(context.Background(), cfg)
	want := "failed to initialize bf3 DPF deployment: invalid state: DPUFlavor " + flavorName +
		" is being deleted (has deletionTimestamp); cannot re-create until the old resource is fully removed"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v\nwant %s", err, want)
	}
	// Nothing after the flavor was written.
	for _, request := range fake.take() {
		if request.Method == http.MethodPatch {
			t.Fatalf("applied %s after the flavor was refused", request.Path)
		}
	}
}

// TestInitializeResourcesWrapsInterfaceApplyFailure checks the error Core
// reports when a DPUServiceInterface apply fails, and that the deployment
// is not published after it.
func TestInitializeResourcesWrapsInterfaceApplyFailure(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	fake.failApply = "dpuserviceinterfaces"
	cfg := initSimulationSiteConfig(t)
	err := fake.sdk(cfg).InitializeResources(context.Background(), cfg)
	want := "failed to initialize bf3 DPF deployment: invalid state: failed to apply DPUServiceInterfaces " +
		"(kubernetes client error: ApiError: apply refused: InternalError); resolve the apply failure, then retry initialization. " +
		"If a scoped migration was in progress, legacy interfaces may have been removed and replacements may be only partially created"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v\nwant %s", err, want)
	}
	if _, ok := IsInvalidState(err); !ok {
		t.Errorf("the error is not an InvalidState")
	}
	lines := initRequestLines(fake.take())
	if last := lines[len(lines)-1]; last != "PATCH "+initTestGroupSvc+"dpuserviceinterfaces/p0" {
		t.Errorf("last request %q, want the failed apply of p0", last)
	}
}

// TestInitializeResourcesRejectsUnscopedOverScopedInterfaces is
// reject_unscoped_initialization_with_scoped_interfaces: a scoped interface
// has a node selector and a deployment suffix; one without either does not
// count.
func TestInitializeResourcesRejectsUnscopedOverScopedInterfaces(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	selector := `"spec": {"template": {"spec": {"nodeSelector": {"matchLabels": {"a": "b"}}}}}`
	fake.seed("dpuserviceinterfaces", "p0-bf3", `{"metadata": {"name": "p0-bf3"}, `+selector+`}`)
	// A suffix without a selector, and a selector without a suffix.
	fake.seed("dpuserviceinterfaces", "p1-astra", `{"metadata": {"name": "p1-astra"}, "spec": {"template": {"spec": {}}}}`)
	fake.seed("dpuserviceinterfaces", "pf0hpf", `{"metadata": {"name": "pf0hpf"}, `+selector+`}`)

	cfg := initSimulationSiteConfig(t)
	err := fake.sdk(cfg).InitializeResources(context.Background(), cfg)
	want := "dpf.deployment_scoped_service_interfaces cannot be disabled while scoped DPUServiceInterfaces exist: p0-bf3"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v\nwant %s", err, want)
	}
	initAssertLines(t, initRequestLines(fake.take()), []string{"GET " + initTestGroupSvc + "dpuserviceinterfaces"})
}

// TestInitializeResourcesDeletesStalePf1Interface is
// cleanup_stale_pf1_interfaces: an existing unscoped pf1hpf is deleted
// after both deployments are applied, then polled until gone.
func TestInitializeResourcesDeletesStalePf1Interface(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	fake.seed("dpuserviceinterfaces", "pf1hpf", `{"metadata": {"name": "pf1hpf"}, "spec": {"template": {"spec": {}}}}`)
	cfg := initSimulationSiteConfig(t)
	if err := fake.sdk(cfg).InitializeResources(context.Background(), cfg); err != nil {
		t.Fatalf("InitializeResources: %v", err)
	}
	lines := initRequestLines(fake.take())
	pf1 := initTestGroupSvc + "dpuserviceinterfaces/pf1hpf"
	initAssertLines(t, lines[len(lines)-4:], []string{
		"PATCH " + initTestGroupSvc + "dpudeployments/nico-deployment-v2-g",
		"GET " + pf1, "DELETE " + pf1, "GET " + pf1,
	})
}

// TestInitializeResourcesNotPortedSettings checks that every setting Core
// acts on and this port does not build is refused by name, before any
// request.
func TestInitializeResourcesNotPortedSettings(t *testing.T) {
	bf4 := `{"flavor_name": "f4", "deployment_name": "d4", "node_label_key": "carbide.nvidia.com/bf4",
		"bluefield_software": {"os_iso": "https://example.com/os.iso", "pldm_fw_bundle": {"MT_0000000001": "https://example.com/fw.pldm"}}}`
	for _, scenario := range []struct {
		name    string
		dpfJSON string
		mutate  func(*InitSiteConfig)
		want    string
	}{
		{"BF4 generic deployment", `{"deployments": {"bf4_generic": ` + bf4 + `}}`, nil, "bf4_generic"},
		{"BF4 Astra deployment", `{"deployments": {"bf4_astra": ` + bf4 + `}}`, nil, "bf4_astra"},
		{"deployment-scoped service interfaces", `{"deployment_scoped_service_interfaces": true}`, nil, "deployment_scoped_service_interfaces"},
		{"registry mirrors", `{"registry_mirrors": [{"upstream": "nvcr.io", "mirror": "https://mirror.example.com"}]}`, nil, "registry_mirrors"},
		{"bootstrap CA download URL", `{"dpu_agent_bootstrap_ca": {"source": "legacy_download", "url": "https://ca.example.com/ca.crt"}}`, nil, "dpu_agent_bootstrap_ca.url"},
		{"IPv4 service-VPC platform release",
			`{"services": {"dhcp_server": {"extra_helm_values": {"serviceVpcNetworks": {"ipv4": {"enabled": true}}}}}}`,
			func(cfg *InitSiteConfig) { cfg.BuildHelmVersion = "1.2.3" }, "serviceVpcNetworks.ipv4.enabled"},
		{"VMaaS intercept bridging", `{}`, func(cfg *InitSiteConfig) { cfg.VmaasConfigPresent = true }, "vmaas_config"},
		{"service-VPC slots", `{}`, func(cfg *InitSiteConfig) { cfg.ServiceVpcSlotCount = 1 }, "service_vpc_slot_count"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fake := newInitFakeAPIServer(t)
			cfg := initSiteConfigFromJSON(t, scenario.dpfJSON)
			if scenario.mutate != nil {
				scenario.mutate(cfg)
			}
			err := fake.sdk(cfg).InitializeResources(context.Background(), cfg)
			if err == nil {
				t.Fatalf("InitializeResources accepted a setting it does not build")
			}
			if !IsInitNotPorted(err) || !strings.HasPrefix(err.Error(), "not ported to nico-go: ") {
				t.Fatalf("error %q is not a not-ported error", err)
			}
			if !strings.Contains(err.Error(), scenario.want) {
				t.Errorf("error %q does not name %s", err, scenario.want)
			}
			if !regexp.MustCompile(`\([a-z_/]+\.rs [^()]+\)$`).MatchString(err.Error()) {
				t.Errorf("error %q does not end with the Rust function it stands for", err)
			}
			if requests := fake.take(); len(requests) != 0 {
				t.Errorf("sent %d requests before refusing: %v", len(requests), initRequestLines(requests))
			}
			if validateErr := cfg.Validate(); validateErr == nil || validateErr.Error() != err.Error() {
				t.Errorf("Validate() = %v, want the same refusal %q", validateErr, err)
			}
		})
	}
}

// TestInitializeResourcesConfigKeysReachTheObjects changes one setting at a
// time and checks the object Core derives from it.
func TestInitializeResourcesConfigKeysReachTheObjects(t *testing.T) {
	run := func(t *testing.T, dpfJSON string, mutate func(*InitSiteConfig)) (*initFakeAPIServer, []initRecordedRequest) {
		t.Helper()
		fake := newInitFakeAPIServer(t)
		cfg := initSiteConfigFromJSON(t, dpfJSON)
		if mutate != nil {
			mutate(cfg)
		}
		if err := fake.sdk(cfg).InitializeResources(context.Background(), cfg); err != nil {
			t.Fatalf("InitializeResources: %v", err)
		}
		return fake, fake.take()
	}
	flavorSpecs := func(t *testing.T, requests []initRecordedRequest) []map[string]any {
		t.Helper()
		var specs []map[string]any
		for _, request := range requests {
			if request.Method == http.MethodPost && strings.HasSuffix(request.Path, "/dpuflavors") {
				specs = append(specs, initDig(t, initDecode(t, request.Body), "spec").(map[string]any))
			}
		}
		if len(specs) != 2 {
			t.Fatalf("saw %d flavors, want 2", len(specs))
		}
		return specs
	}

	t.Run("deployments.bf3 names both deployments", func(t *testing.T) {
		// The identifiers of the Rust test
		// gb200_bf3_deployment_derives_distinct_identifiers
		// (cfg/file.rs:10596).
		fake, requests := run(t, `{"deployments": {"bf3": {
			"bfb_url": "https://example.com/site.bfb",
			"flavor_name": "site-bf3-flavor",
			"deployment_name": "site-bf3-deploy",
			"node_label_key": "carbide.nvidia.com/site-bf3"}}}`, nil)
		// sha256("https://example.com/site.bfb"), computed in the test
		// from the configured URL.
		digest := sha256.Sum256([]byte("https://example.com/site.bfb"))
		bfbName := "bf-bundle-" + hex.EncodeToString(digest[:])
		for _, deployment := range []struct{ name, flavorPrefix, labelKey string }{
			{"site-bf3-deploy", "site-bf3-flavor-", "carbide.nvidia.com/site-bf3"},
			{"site-bf3-deploy-g", "site-bf3-flavor-gb200-", "carbide.nvidia.com/site-bf3-gb200"},
		} {
			dpus := initDig(t, initDecode(t, fake.stored("dpudeployments", deployment.name)), "spec", "dpus").(map[string]any)
			if dpus["bfb"] != bfbName {
				t.Errorf("%s: bfb %v, want %s", deployment.name, dpus["bfb"], bfbName)
			}
			if flavor, _ := dpus["flavor"].(string); !strings.HasPrefix(flavor, deployment.flavorPrefix) {
				t.Errorf("%s: flavor %q, want prefix %s", deployment.name, flavor, deployment.flavorPrefix)
			}
			initAssertJSON(t, deployment.name+" matchLabels",
				initDig(t, dpus["dpuSets"].([]any)[0], "dpuNodeSelector", "matchLabels"),
				`{"feature.node.kubernetes.io/dpu-enabled": "true", "`+deployment.labelKey+`": "true"}`)
		}
		if got := initRequestLines(requests)[1]; got != "POST "+initTestGroupProv+"bfbs" {
			t.Errorf("second request %q", got)
		}
	})

	t.Run("num_of_vfs bounds the VF inventory", func(t *testing.T) {
		fake, requests := run(t, `{}`, func(cfg *InitSiteConfig) { cfg.NumOfVfs = 2 })
		var applied []string
		for _, request := range requests[:1+2+5] {
			if request.Method == http.MethodPatch {
				applied = append(applied, strings.TrimPrefix(request.Path, initTestGroupSvc+"dpuserviceinterfaces/"))
			}
		}
		if want := []string{"p0", "pf0hpf", "pf0vf0", "pf0vf1", "p1"}; !reflect.DeepEqual(applied, want) {
			t.Errorf("applied interfaces %v, want %v", applied, want)
		}
		if strings.Contains(requests[1+2+5].Path, "dpuserviceinterfaces") {
			t.Errorf("a sixth interface was applied: %s", requests[1+2+5].Path)
		}
		parameters := flavorSpecs(t, requests)[0]["nvconfig"].([]any)[0].(map[string]any)["parameters"].([]any)
		if parameters[11] != "NUM_OF_VFS=2" {
			t.Errorf("nvconfig %v, want NUM_OF_VFS=2", parameters)
		}
		template := initDecode(t, fake.stored("dpuservicetemplates", "doca-hbn"))
		initAssertJSON(t, "HBN SF count",
			initDig(t, template, "spec", "helmChart", "values", "resources", "nvidia.com/bf_sf"), `5`)
	})

	t.Run("pf_total_sf_reserved is BF3's PF_TOTAL_SF and not GB200's", func(t *testing.T) {
		_, requests := run(t, `{"pf_total_sf_reserved": 40}`, nil)
		specs := flavorSpecs(t, requests)
		for i, want := range []string{"PF_TOTAL_SF=40", "PF_TOTAL_SF=128"} {
			parameters := specs[i]["nvconfig"].([]any)[0].(map[string]any)["parameters"].([]any)
			if parameters[2] != want {
				t.Errorf("flavor %d: %v, want %s", i, parameters[2], want)
			}
		}
	})

	t.Run("proxy adds the containerd drop-in", func(t *testing.T) {
		_, requests := run(t, `{"proxy": {"https_proxy": "http://proxy:3128", "no_proxy": ["localhost", " 10.0.0.0/8 ", "10.0.0.0/8", ""]}}`, nil)
		files := flavorSpecs(t, requests)[0]["configFiles"].([]any)
		if len(files) != 12 {
			t.Fatalf("%d config files, want 12", len(files))
		}
		initAssertJSON(t, "proxy file", files[11], `{
			"operation": "override", "permissions": "0644",
			"path": "/etc/systemd/system/containerd.service.d/socks-proxy.conf",
			"raw": "[Service]\nEnvironment=\"HTTPS_PROXY=http://proxy:3128\"\nEnvironment=\"https_proxy=http://proxy:3128\"\nEnvironment=\"NO_PROXY=10.0.0.0/8,localhost\"\nEnvironment=\"no_proxy=10.0.0.0/8,localhost\"\n"}`)
	})

	t.Run("extra_bfcfg_parameters append site then deployment", func(t *testing.T) {
		_, requests := run(t, `{"extra_bfcfg_parameters": ["SITE=1"], "deployments": {"bf3": {
			"bfb_url": "https://example.com/site.bfb", "flavor_name": "f", "deployment_name": "d",
			"node_label_key": "carbide.nvidia.com/k", "extra_bfcfg_parameters": ["ubuntu_PASSWORD='$6$rounds=5000$sa.lt$h/a.sh'"],
			"enable_delay_host_init": true}}}`, nil)
		for _, spec := range flavorSpecs(t, requests) {
			initAssertJSON(t, "bfcfgParameters", spec["bfcfgParameters"], `[
				"UPDATE_ATF_UEFI=yes", "UPDATE_DPU_OS=yes", "WITH_NIC_FW_UPDATE=yes",
				"SITE=1", "ubuntu_PASSWORD='$6$rounds=5000$sa.lt$h/a.sh'"]`)
			// enable_delay_host_init: the host-boot hold and its gate.
			initAssertJSON(t, "serviceReadiness", spec["serviceReadiness"], `{"gate": "DPUServiceCriticalPodsReady"}`)
			parameters := spec["nvconfig"].([]any)[0].(map[string]any)["parameters"].([]any)
			if parameters[16] != "DELAY_HOST_OS_INIT=0x3" {
				t.Errorf("nvconfig %v, want DELAY_HOST_OS_INIT=0x3 seventeenth", parameters)
			}
		}
	})

	t.Run("multiClusterSupport and enable_pci_switch_emulation", func(t *testing.T) {
		fake, requests := run(t, `{"multiClusterSupport": true, "enable_pci_switch_emulation": true}`, nil)
		parameters := flavorSpecs(t, requests)[0]["nvconfig"].([]any)[0].(map[string]any)["parameters"].([]any)
		if parameters[len(parameters)-1] != "PCI_SWITCH_EMULATION_ENABLE=1" {
			t.Errorf("nvconfig %v, want PCI_SWITCH_EMULATION_ENABLE=1 last", parameters)
		}
		initAssertJSON(t, "dts nameSource", initDig(t, initDecode(t, fake.stored("dpuservicetemplates", "dts")),
			"spec", "helmChart", "values", "service", "nameSource"), `"dpuService"`)
		initAssertJSON(t, "fmds multiClusterSupport", initDig(t, initDecode(t, fake.stored("dpuservicetemplates", "carbide-fmds")),
			"spec", "helmChart", "values", "multiClusterSupport"), `true`)
	})

	t.Run("a deployment's services replace the site's", func(t *testing.T) {
		fake, _ := run(t, `{
			"services": {"dts": {"helm_version": "9.9.9"}},
			"deployments": {"bf3": {
				"bfb_url": "https://example.com/site.bfb", "flavor_name": "f", "deployment_name": "d",
				"node_label_key": "carbide.nvidia.com/k",
				"services": {"doca_hbn": {"helm_version": "7.7.7", "extra_helm_values": {"resources": {"memory": "8Gi"}}}}}}}`, nil)
		hbn := initDecode(t, fake.stored("dpuservicetemplates", "doca-hbn-bf3gb200"))
		initAssertJSON(t, "HBN chart version", initDig(t, hbn, "spec", "helmChart", "source", "version"), `"7.7.7"`)
		// The overlay merges into the built-in values; the SF count Core
		// owns stays.
		initAssertJSON(t, "HBN resources", initDig(t, hbn, "spec", "helmChart", "values", "resources"),
			`{"memory": "8Gi", "nvidia.com/bf_sf": 17}`)
		// The site-wide dts override does not reach a deployment that has
		// its own services table.
		dts := initDecode(t, fake.stored("dpuservicetemplates", "dts"))
		if version := initDig(t, dts, "spec", "helmChart", "source", "version"); version == "9.9.9" {
			t.Errorf("the site's dts override reached a deployment with its own services table")
		}
	})
}

// TestInitializeResourcesValidationErrors checks Core's startup error
// texts, and that nothing is written when one fires.
func TestInitializeResourcesValidationErrors(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		dpfJSON string
		mutate  func(*InitSiteConfig)
		want    string
		// listed says the scoped-interface list ran first, as in Core.
		listed bool
	}{
		{
			name: "managed SFs exceed the reserve", dpfJSON: `{"pf_total_sf_reserved": 26}`,
			want: "invalid nico-deployment-v2 DPF initialization configuration: configuration error: " +
				"configured DPF managed SFs (27) exceed the legacy dpf.pf_total_sf_reserved pool (26)",
			listed: true,
		},
		{
			name: "additional_managed_sf overcommits the reserve", dpfJSON: `{}`,
			mutate: func(cfg *InitSiteConfig) { cfg.AdditionalManagedSf = 4 },
			want: "invalid nico-deployment-v2 DPF initialization configuration: configuration error: " +
				"configured DPF managed SFs (31) exceed the legacy dpf.pf_total_sf_reserved pool (30)",
			listed: true,
		},
		{
			name: "GB200 ceiling", dpfJSON: `{"pf_total_sf_reserved": 200}`,
			mutate: func(cfg *InitSiteConfig) { cfg.AdditionalManagedSf = 102 },
			want: "invalid nico-deployment-v2-g DPF initialization configuration: configuration error: " +
				"Bf3Gb200 requires PF_TOTAL_SF=129 (132096 KiB SF BAR per PF), exceeding the SF ceiling 128 (131072 KiB per PF)" +
				"; GB200 fixed profile (configured dpf.pf_total_sf_reserved=200)",
			listed: true,
		},
		{
			name: "num_of_vfs above the platform limit", dpfJSON: `{}`,
			mutate: func(cfg *InitSiteConfig) { cfg.NumOfVfs = 127 },
			want: "invalid nico-deployment-v2 DPF initialization configuration: configuration error: " +
				"DPF num_of_vfs must be <= 126",
			listed: true,
		},
		{
			name:    "bf.cfg parameter with a Go template delimiter",
			dpfJSON: `{"extra_bfcfg_parameters": ["OK=1", "BAD={{ x }}"]}`,
			want: "failed to initialize bf3 DPF deployment: configuration error: resolved bf.cfg parameter 1 contains the Go template delimiter `{{`, " +
				"which cannot reach bf.cfg verbatim: BF4 Astra renders its DPUFlavorTemplate body as a Go template, so the value would be interpreted instead",
			listed: true,
		},
		{
			name: "max_active_service_vpc_interfaces_per_dpu without slots", dpfJSON: `{}`,
			mutate: func(cfg *InitSiteConfig) { cfg.MaxActiveServiceVpcInterfacesPerDpu = 1 },
			want:   "dpu_config.max_active_service_vpc_interfaces_per_dpu requires service_vpc_slot_count > 0",
		},
		{
			name: "DPF disabled", dpfJSON: `{"enabled": false}`,
			want: "DPF is disabled (dpf.enabled = false): there are no DPF resources to initialize",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fake := newInitFakeAPIServer(t)
			cfg := initSiteConfigFromJSON(t, scenario.dpfJSON)
			if scenario.mutate != nil {
				scenario.mutate(cfg)
			}
			err := fake.sdk(cfg).InitializeResources(context.Background(), cfg)
			if err == nil || err.Error() != scenario.want {
				t.Fatalf("error = %v\nwant %s", err, scenario.want)
			}
			for _, request := range fake.take() {
				if request.Method == http.MethodPatch || request.Method == http.MethodDelete {
					t.Errorf("wrote %s %s although initialization failed", request.Method, request.Path)
				}
				if !scenario.listed {
					t.Errorf("sent %s %s before a validation Core runs without Kubernetes", request.Method, request.Path)
				}
			}
		})
	}
}

// TestInitializeResourcesRefusesLabelerOfAnotherConfiguration checks the
// guard this port adds because its SDK is built before initialization: a
// labeler built from other node label keys would make the deployments
// select other nodes than the configuration names.
func TestInitializeResourcesRefusesLabelerOfAnotherConfiguration(t *testing.T) {
	fake := newInitFakeAPIServer(t)
	sdk := fake.sdk(initSimulationSiteConfig(t))
	other := initSiteConfigFromJSON(t, `{"deployments": {"bf3": {
		"bfb_url": "https://example.com/site.bfb", "flavor_name": "f", "deployment_name": "d",
		"node_label_key": "carbide.nvidia.com/other"}}}`)
	err := sdk.InitializeResources(context.Background(), other)
	if err == nil || !strings.Contains(err.Error(), "the DPF SDK's labeler selects Bf3 nodes with") {
		t.Fatalf("error = %v, want the labeler mismatch", err)
	}
	for _, request := range fake.take() {
		if request.Method != http.MethodGet {
			t.Errorf("wrote %s %s with a mismatched labeler", request.Method, request.Path)
		}
	}
}
