package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf/dpfsim"
	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf/kubefake"
	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

func dpfLoadConfig(t *testing.T, body string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

// `[dpf]` takes Core's key names and defaults; an unknown key is an error.
func TestDpfConfigKeys(t *testing.T) {
	// helm-prereqs/values/nico-core-simulation.yaml
	cfg, err := dpfLoadConfig(t, `{"dpf":{"enabled":true,"docker_image_pull_secret":"nico-pull-secret"},"dpu_config":{"num_of_vfs":8},"node_auth":{"enabled":true}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.dpfEnabled() {
		t.Fatal("dpf.enabled = true is not enabled")
	}
	site := cfg.dpfInitSiteConfig()
	if site.NumOfVfs != 8 || !site.FmdsUseNodeTokens || site.Dpf.DockerImagePullSecret == nil || *site.Dpf.DockerImagePullSecret != "nico-pull-secret" {
		t.Fatalf("init site config = %+v", site)
	}
	if err := site.Validate(); err != nil {
		t.Fatalf("the simulation site's [dpf] does not validate: %v", err)
	}
	if got := site.Bf3NodeLabelKey(); got != "carbide.nvidia.com/controlled.node.v2" {
		t.Fatalf("bf3 node label key = %q", got)
	}

	// `enabled` left out of a written table is Core's default, true.
	if cfg, err = dpfLoadConfig(t, `{"dpf":{"deployments":{"bf3":{"node_label_key":"example.com/node","deployment_name":"d","flavor_name":"f","bfb_url":"https://example.com/a.bfb"}}}}`); err != nil {
		t.Fatal(err)
	}
	if !cfg.dpfEnabled() || cfg.dpfInitSiteConfig().Bf3NodeLabelKey() != "example.com/node" {
		t.Fatalf("written [dpf] without enabled: enabled=%v key=%q", cfg.dpfEnabled(), cfg.dpfInitSiteConfig().Bf3NodeLabelKey())
	}
	if cfg, err = dpfLoadConfig(t, `{"dpf":{"enabled":false}}`); err != nil || cfg.dpfEnabled() {
		t.Fatalf("dpf.enabled = false: %v enabled=%v", err, cfg != nil && cfg.dpfEnabled())
	}
	if _, err = dpfLoadConfig(t, `{"dpf":{"enabled":true,"no_such_key":1}}`); err == nil || !strings.Contains(err.Error(), "no_such_key") {
		t.Fatalf("unknown [dpf] key: %v", err)
	}

	families, err := (&Config{}).rackProfileProductFamilies()
	if err != nil || families["NVL72"] != "gb200" {
		t.Fatalf("default rack profile families = %v, %v", families, err)
	}
}

func TestInitializeDpfSdkDisabled(t *testing.T) {
	sdk, err := initializeDpfSdk(context.Background(), &Config{}, nil, nil, false)
	if err != nil || sdk != nil {
		t.Fatalf("sdk = %v, err = %v; want nil, nil", sdk, err)
	}
	if ops := dpfOperations(context.Background(), nil, nil, nil); ops != nil {
		t.Fatalf("operations of a nil SDK = %v, want a nil interface", ops)
	}
}

// TestInitializeDpfSdkAgainstFakeAPIServer runs the server's DPF startup
// against kubefake (a fake API server in this process, not a cluster) with
// the real database: the operator version is read, the shared BMC Secret is
// written with the site-wide password at the rotation target version, and
// both BF3 DPUDeployments exist.
func TestInitializeDpfSdkAgainstFakeAPIServer(t *testing.T) {
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_server_dpf_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	version, found, err := exploredb.CurrentTargetVersion(ctx, pool, exploredb.RotationTypeBmc)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		if _, err := exploredb.SetInitialTargetVersion(ctx, pool, exploredb.RotationTypeBmc, "{}"); err != nil {
			t.Fatal(err)
		}
		if version, _, err = exploredb.CurrentTargetVersion(ctx, pool, exploredb.RotationTypeBmc); err != nil {
			t.Fatal(err)
		}
	}
	store := secrets.NewMemoryStore()
	if err := store.SetCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.SiteWideRootForVersion(uint32(version))},
		secrets.NewCredentials("root", "site-wide-bmc-password")); err != nil {
		t.Fatal(err)
	}

	server := kubefake.New()
	defer server.Close()
	client, err := dpf.NewClient(dpf.ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&dpfsim.Operator{Client: client}).EnsureOperatorConfig(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv(dpfKubeURLEnv, server.URL)

	cfg, err := dpfLoadConfig(t, `{"dpf":{"enabled":true,"docker_image_pull_secret":"nico-pull-secret"}}`)
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := initializeDpfSdk(ctx, cfg, pool, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if sdk == nil || !sdk.SupportsPerDpuBmcCredentials() {
		t.Fatalf("sdk = %v; want one that supports per-DPU BMC credentials (operator %s)", sdk, dpfsim.OperatorVersion)
	}
	secret := server.Object("/api/v1/namespaces/dpf-operator-system/secrets", "bmc-shared-password")
	data, _ := secret["data"].(map[string]any)
	if data["password"] != base64.StdEncoding.EncodeToString([]byte("site-wide-bmc-password")) {
		t.Fatalf("shared BMC Secret = %v", secret)
	}
	deployments := server.Names("/apis/svc.dpu.nvidia.com/v1alpha1/namespaces/dpf-operator-system/dpudeployments")
	if strings.Join(deployments, ",") != "nico-deployment-v2,nico-deployment-v2-g" {
		t.Fatalf("DPUDeployments = %v", deployments)
	}
	if ops := dpfOperations(ctx, sdk, pool, store); ops == nil || !ops.SupportsPerDpuBmcCredentials() {
		t.Fatalf("operations = %v", ops)
	}

	// Without the DPFOperatorConfig the startup fails with Core's text.
	empty := kubefake.New()
	defer empty.Close()
	t.Setenv(dpfKubeURLEnv, empty.URL)
	if _, err := initializeDpfSdk(ctx, cfg, pool, store, false); err == nil || !strings.HasPrefix(err.Error(), "failed to initialize DPF SDK: ") {
		t.Fatalf("startup without an operator: %v", err)
	}
}
