package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestScaleKindConfigLoads loads dev/scale-test/config/site-config.kind.json,
// the config the scale-test plan (dev/scale-test/README.md) puts in nico-go's
// ConfigMap, through the strict loader, and builds every component config
// from it as Run does.
//
// It is dev/site-config.scale.json with the site identity filled in and the
// two nico-go-only sections the plan mounts files for: `machine_certificates`
// and `credentials.file`. Any other difference fails this test.
func TestScaleKindConfigLoads(t *testing.T) {
	kindPath := filepath.Join("..", "..", "dev", "scale-test", "config", "site-config.kind.json")
	read := func(path string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return out
	}
	kind := read(kindPath)
	want := read(filepath.Join("..", "..", "dev", "site-config.scale.json"))
	want["sitename"] = "nico-go-kind"
	want["initial_domain_name"] = "nico.local"
	want["machine_certificates"] = map[string]any{
		"ca_cert_path": "/var/run/secrets/nico-go/machine-ca/tls.crt",
		"ca_key_path":  "/var/run/secrets/nico-go/machine-ca/tls.key",
	}
	want["credentials"].(map[string]any)["file"] = map[string]any{
		"path":          "/var/run/secrets/nico/credentials/credentials.yaml",
		"poll_interval": "60s",
	}
	if !reflect.DeepEqual(kind, want) {
		t.Errorf("site-config.kind.json is not site-config.scale.json plus the documented keys")
	}

	cfg, err := LoadConfig(kindPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if _, err := cfg.coreConfig("nico-go-scale"); err != nil {
		t.Errorf("coreConfig: %v", err)
	}
	if _, err := cfg.initialNetworkConfig(); err != nil {
		t.Errorf("initialNetworkConfig: %v", err)
	}
	if _, _, err := cfg.siteExplorerConfig(); err != nil {
		t.Errorf("siteExplorerConfig: %v", err)
	}
	site, err := cfg.machineControllerSiteConfig()
	if err != nil {
		t.Fatalf("machineControllerSiteConfig: %v", err)
	}
	if !site.DpfEnabled {
		t.Errorf("DPF is not enabled")
	}
	if err := cfg.dpfInitSiteConfig().Validate(); err != nil {
		t.Errorf("[dpf] does not validate: %v", err)
	}
	if _, err := cfg.switchControllerConfig(); err != nil {
		t.Errorf("switchControllerConfig: %v", err)
	}
	if _, _, err := cfg.rackControllerConfig(); err != nil {
		t.Errorf("rackControllerConfig: %v", err)
	}
	secretsConfig, err := cfg.secretsConfig()
	if err != nil {
		t.Fatalf("secretsConfig: %v", err)
	}
	if secretsConfig.CredentialsFile == nil || secretsConfig.CredentialsFile.Path != "/var/run/secrets/nico/credentials/credentials.yaml" {
		t.Errorf("credentials file = %+v", secretsConfig.CredentialsFile)
	}
	if _, err := cfg.runtimeConfigSource("postgres://x"); err != nil {
		t.Errorf("runtimeConfigSource: %v", err)
	}
	if cfg.MachineCertificates == nil || cfg.TLS == nil || cfg.TLS.IdentityPemfilePath != "/var/run/secrets/spiffe.io/tls.crt" {
		t.Errorf("machine_certificates = %+v, tls = %+v", cfg.MachineCertificates, cfg.TLS)
	}

	// scaleValidate reads the casbin policy file, which the Deployment mounts
	// from the nico-api chart at the configured path; here it is read from
	// the chart.
	if cfg.Auth == nil || cfg.Auth.CasbinPolicyFile == nil || *cfg.Auth.CasbinPolicyFile != "/etc/forge/carbide-api/casbin-policy.csv" {
		t.Fatalf("auth.casbin_policy_file = %+v", cfg.Auth)
	}
	policy := filepath.Join("..", "..", "..", "helm", "charts", "nico-api", "files", "casbin-policy.csv")
	cfg.Auth.CasbinPolicyFile = &policy
	if err := cfg.scaleValidate(); err != nil {
		t.Errorf("scaleValidate: %v", err)
	}
	if err := cfg.scaleUnported(); err != nil {
		t.Errorf("scaleUnported: %v", err)
	}
}
