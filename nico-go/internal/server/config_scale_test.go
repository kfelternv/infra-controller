package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// TestScaleConfigLoads loads dev/site-config.scale.json, the translation of
// the scale-test Core config (helm-prereqs/values/nico-core-simulation.yaml
// over helm/charts/nico-api/files/carbide-api-config.toml), through the
// strict loader and builds every component config from it.
//
// The file differs from the TOML in one place: the site TOML is a template
// that leaves the vlan-id, vni and vpc-vni ranges empty and marks them
// REQUIRED, and Core refuses to start with an empty range. They hold the
// example values the template gives beside each.
func TestScaleConfigLoads(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("..", "..", "dev", "site-config.scale.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	coreConfig, err := cfg.coreConfig("test")
	if err != nil {
		t.Fatalf("coreConfig: %v", err)
	}
	if got := coreConfig.DpuNetwork.StatefulAclsEnabled; got == nil || *got {
		t.Errorf("stateful_acls_enabled = %v, want false", got)
	}
	if !coreConfig.Discovery.BomValidationEnabled || !coreConfig.Discovery.NvlinkEnabled || !coreConfig.Discovery.FnnAdminVpcEnabled {
		t.Errorf("discovery config = %+v, want bom validation, nvlink and the FNN admin VPC enabled", coreConfig.Discovery)
	}
	if coreConfig.DpuNetwork.Fnn == nil {
		t.Errorf("fnn config is not set")
	}
	if got := coreConfig.DpuNetwork.DatacenterAsn; got == nil || *got != 4266030000 {
		t.Errorf("datacenter_asn = %v", got)
	}

	networks, err := cfg.initialNetworkConfig()
	if err != nil {
		t.Fatalf("initialNetworkConfig: %v", err)
	}
	if len(networks.Networks) != 3 || len(networks.Pools) != 7 || !networks.AdminFnnEnabled {
		t.Errorf("networks = %d, pools = %d, admin FNN = %v; want 3, 7, true", len(networks.Networks), len(networks.Pools), networks.AdminFnnEnabled)
	}
	if networks.InitialDomainName == nil || *networks.InitialDomainName != "" {
		t.Errorf("initial_domain_name = %v, want the empty name", networks.InitialDomainName)
	}

	explorer, _, err := cfg.siteExplorerConfig()
	if err != nil {
		t.Fatalf("siteExplorerConfig: %v", err)
	}
	if explorer.RunInterval != 30*time.Second || explorer.ConcurrentExplorations != 300 || explorer.ExplorationsPerRun != 2000 ||
		explorer.MachinesCreatedPerRun != 1000 || explorer.SwitchesCreatedPerRun != 1000 || explorer.PowerShelvesCreatedPerRun != 1000 {
		t.Errorf("site explorer config = %+v", explorer)
	}

	site, err := cfg.machineControllerSiteConfig()
	if err != nil {
		t.Fatalf("machineControllerSiteConfig: %v", err)
	}
	if got := site.MachineStateController.Controller.MaxConcurrency; got != 80 {
		t.Errorf("machine_state_controller.controller.max_concurrency = %d, want 80", got)
	}
	if got := site.MachineStateController.FailureRetryTime; got != 90*time.Minute {
		t.Errorf("failure_retry_time = %v, want 90m", got)
	}
	if !site.Validation.BomValidation.Enabled || !site.Validation.BomValidation.IgnoreUnassignedMachines {
		t.Errorf("bom_validation = %+v", site.Validation.BomValidation)
	}
	if !site.DpfEnabled {
		t.Errorf("dpf.enabled is not carried")
	}

	preingestion := cfg.preingestionConfig()
	if preingestion.Autoupdate || !preingestion.NoResetRetries {
		t.Errorf("firmware_global autoupdate=%v no_reset_retries=%v, want false, true", preingestion.Autoupdate, preingestion.NoResetRetries)
	}
	if _, err := cfg.secretsConfig(); err != nil {
		t.Fatalf("secretsConfig: %v", err)
	}

	routeServers, err := cfg.routeServers()
	if err != nil || len(routeServers) != 0 {
		t.Errorf("route_servers = %v, %v; want none", routeServers, err)
	}
	policy, err := cfg.initialDpuAgentUpgradePolicy()
	if err != nil || policy == nil || *policy != machinemodel.AgentUpgradePolicyUpOnly {
		t.Errorf("initial_dpu_agent_upgrade_policy = %v, %v; want UpOnly", policy, err)
	}
	validation, err := cfg.machineValidationStartupConfig()
	if err != nil || validation.TestSelectionMode != core.MachineValidationTestSelectionEnableAll || len(validation.Tests) != 0 {
		t.Errorf("machine validation startup config = %+v, %v; want EnableAll", validation, err)
	}
	if cfg.AltMetricPrefix == nil || *cfg.AltMetricPrefix != "nico_" {
		t.Errorf("alt_metric_prefix = %v", cfg.AltMetricPrefix)
	}
	if got := cfg.maxDatabaseConnections(); got != 900 {
		t.Errorf("max_database_connections = %d, want 900", got)
	}
	if got := len(cfg.rackProfiles()); got != 14 {
		t.Errorf("rack profiles = %d, want 14", got)
	}

	// No value of the scale config turns on unported behaviour that stops
	// the server.
	if err := cfg.scaleUnported(); err != nil {
		t.Errorf("scaleUnported: %v", err)
	}
	// Core's validation passes once the casbin policy file the chart mounts
	// exists; without it Core does not start either.
	err = cfg.scaleValidate()
	if err == nil || !strings.Contains(err.Error(), "initialization error") || !strings.Contains(err.Error(), "casbin-policy.csv") {
		t.Errorf("scaleValidate without the policy file = %v, want the casbin initialization error", err)
	}
	policyFile := filepath.Join(t.TempDir(), "casbin-policy.csv")
	if err := os.WriteFile(policyFile, []byte("p, trusted-certificate, forge/*\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Auth.CasbinPolicyFile = &policyFile
	if err := cfg.scaleValidate(); err != nil {
		t.Errorf("scaleValidate: %v", err)
	}
}

func scaleLoad(t *testing.T, text string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(%s): %v", text, err)
	}
	return cfg
}

// TestScaleUnported: a value that turns on behaviour this port does not have
// stops the server with the key and the Rust code that is missing; the same
// key switched off does not.
func TestScaleUnported(t *testing.T) {
	type want struct {
		key string // empty: no error
	}
	tests := []struct {
		name   string
		config string
		want   want
	}{
		{name: "empty config", config: `{}`},
		{name: "cert-manager off", config: `{"certificates":{"use_cert_manager":false,"use_cert_manager_ufm":false}}`},
		{name: "cert-manager for machines", config: `{"certificates":{"use_cert_manager":true}}`, want: want{key: "certificates.use_cert_manager"}},
		{name: "cert-manager for UFM", config: `{"certificates":{"use_cert_manager_ufm":true}}`, want: want{key: "certificates.use_cert_manager_ufm"}},
		{name: "node auth off", config: `{"node_auth":{"enabled":false,"mtls_enabled":true}}`},
		{name: "node auth on", config: `{"node_auth":{"enabled":true}}`, want: want{key: "node_auth.enabled"}},
		{name: "admission control off", config: `{"api_admission_control":{"enabled":false}}`},
		{name: "admission control on", config: `{"api_admission_control":{"enabled":true}}`, want: want{key: "api_admission_control.enabled"}},
		{name: "admission control section without enabled", config: `{"api_admission_control":{}}`, want: want{key: "api_admission_control.enabled"}},
		{name: "tracing off", config: `{"tracing":{"enabled":false}}`},
		{name: "tracing on", config: `{"tracing":{"enabled":true}}`, want: want{key: "tracing.enabled"}},
		{name: "per object metrics off", config: `{"observability":{"per_object_state_metrics":{"enabled":false,"listen_address":"[::]:9091","object_types":["machine"]}}}`},
		{name: "per object metrics on", config: `{"observability":{"per_object_state_metrics":{"enabled":true}}}`, want: want{key: "observability.per_object_state_metrics.enabled"}},
		{name: "infiniband off", config: `{"ib_config":{"enabled":false}}`},
		{name: "infiniband on", config: `{"ib_config":{"enabled":true}}`, want: want{key: "ib_config.enabled"}},
		{name: "no site fabric prefixes", config: `{"site_fabric_prefixes":[]}`},
		{name: "site fabric prefixes", config: `{"site_fabric_prefixes":["10.0.0.0/8"]}`, want: want{key: "site_fabric_prefixes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := scaleLoad(t, tt.config).scaleUnported()
			if tt.want.key == "" {
				if err != nil {
					t.Fatalf("scaleUnported = %v, want no error", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("scaleUnported = nil, want an error naming %s", tt.want.key)
			}
			for _, part := range []string{"config key " + tt.want.key + " enables ", ", which is not ported (Rust: crates/"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("scaleUnported = %q, want it to contain %q", err, part)
				}
			}
		})
	}
}

// TestScaleValidate: the values Core itself refuses at startup.
func TestScaleValidate(t *testing.T) {
	trust := `"trust":{"spiffe_trust_domain":"nico.local","spiffe_service_base_paths":[],"spiffe_machine_base_path":"/m/","additional_issuer_cns":[]}`
	profile := func(family, compute, sw, shelf string) string {
		return `"rack_profiles":{"P":{` + family + `"rack_capabilities":{"compute":{` + compute + `"count":1},"switch":{` + sw + `"count":1},"power_shelf":{` + shelf + `"count":1}}}}`
	}
	type want struct {
		err string // empty: valid
	}
	tests := []struct {
		name   string
		config string
		want   want
	}{
		{name: "empty config", config: `{}`},
		{name: "ssh console url without tls", config: `{"ssh_console_url":"https://console.example:1079"}`,
			want: want{err: "ssh_console_url requires TLS configuration"}},
		{name: "ssh console url not https", config: `{"tls":{},"ssh_console_url":"http://console.example:1079"}`,
			want: want{err: "ssh_console_url must use https"}},
		{name: "ssh console url without host", config: `{"tls":{},"ssh_console_url":"https://"}`,
			want: want{err: "ssh_console_url has no DNS host"}},
		{name: "ssh console url", config: `{"tls":{},"ssh_console_url":"https://console.example:1079"}`},
		{name: "unknown upgrade policy", config: `{"initial_dpu_agent_upgrade_policy":"sideways"}`,
			want: want{err: "initial_dpu_agent_upgrade_policy: unknown variant `sideways`, expected one of `off`, `up_only`, `up_down`"}},
		{name: "route server is not an address", config: `{"route_servers":["frr"]}`, want: want{err: "route_servers: "}},
		{name: "unknown test selection mode", config: `{"machine_validation_config":{"test_selection_mode":"enableall"}}`,
			want: want{err: "machine_validation_config.test_selection_mode: unknown variant `enableall`"}},
		{name: "too many vfs", config: `{"dpu_config":{"num_of_vfs":127}}`, want: want{err: "dpu_config.num_of_vfs must be <= 126"}},
		{name: "most vfs", config: `{"dpu_config":{"num_of_vfs":126}}`},
		{name: "no node authentication at all", config: `{"node_auth":{"enabled":false,"mtls_enabled":false}}`,
			want: want{err: "[node_auth] enabled = false and mtls_enabled = false"}},
		{name: "fmds tokens without node auth", config: `{"node_auth":{"enabled":false,"fmds_use_node_tokens":true}}`,
			want: want{err: "[node_auth] fmds_use_node_tokens = true requires enabled = true"}},
		{name: "machine identity without a key id", config: `{"machine_identity":{"enabled":true}}`,
			want: want{err: "current_encryption_key_id must be set in [machine_identity] when machine identity is enabled"}},
		{name: "machine identity", config: `{"machine_identity":{"enabled":true,"current_encryption_key_id":"kv1","algorithm":"ES256"}}`},
		{name: "auth without permissive_mode", config: `{"auth":{` + trust + `}}`, want: want{err: "auth: missing field `permissive_mode`"}},
		{name: "auth without trust", config: `{"auth":{"permissive_mode":false}}`, want: want{err: "auth: missing field `trust`"}},
		{name: "auth trust without issuer cns", config: `{"auth":{"permissive_mode":false,"trust":{"spiffe_trust_domain":"d","spiffe_service_base_paths":[],"spiffe_machine_base_path":"/m/"}}}`,
			want: want{err: "auth.trust: missing field `additional_issuer_cns`"}},
		{name: "auth with a missing policy file", config: `{"auth":{"permissive_mode":false,"casbin_policy_file":"/nonexistent/policy.csv",` + trust + `}}`,
			want: want{err: "initialization error: "}},
		{name: "auth", config: `{"auth":{"permissive_mode":false,` + trust + `}}`},
		{name: "rms backends with no rack profile", config: `{"component_manager":{},"rack_profiles":{}}`,
			want: want{err: "rack_profiles must contain at least one profile when component_manager uses an RMS backend"}},
		{name: "rms backends, profile without a product family", config: `{"component_manager":{},` + profile(``, `"vendor":"NVIDIA",`, `"vendor":"NVIDIA",`, `"vendor":"LiteOn",`) + `}`,
			want: want{err: "rack profile P cannot build RMS compute node descriptor: rack profile does not identify an RMS product family"}},
		{name: "rms backends, profile without a switch vendor", config: `{"component_manager":{},` + profile(`"product_family":"gb200",`, `"vendor":"NVIDIA",`, ``, `"vendor":"LiteOn",`) + `}`,
			want: want{err: "rack profile P cannot build RMS switch node descriptor: rack profile does not identify an RMS switch vendor"}},
		{name: "rms backends, profile with a blank power shelf vendor", config: `{"component_manager":{},` + profile(`"product_family":"gb200",`, `"vendor":"NVIDIA",`, `"vendor":"NVIDIA",`, `"vendor":" ",`) + `}`,
			want: want{err: "rack profile P cannot build RMS power shelf node descriptor: rack profile does not identify an RMS power shelf vendor"}},
		{name: "rms backends, complete profile", config: `{"component_manager":{},` + profile(`"product_family":"gb200",`, `"vendor":"NVIDIA",`, `"vendor":"NVIDIA",`, `"vendor":"LiteOn",`) + `}`},
		{name: "no rms backend, no rack profile", config: `{"component_manager":{"compute_tray_backend":"mock","nv_switch_backend":"mock","power_shelf_backend":"mock"},"rack_profiles":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := scaleLoad(t, tt.config).scaleValidate()
			switch {
			case tt.want.err == "" && err != nil:
				t.Fatalf("scaleValidate = %v, want no error", err)
			case tt.want.err != "" && (err == nil || !strings.Contains(err.Error(), tt.want.err)):
				t.Fatalf("scaleValidate = %v, want an error containing %q", err, tt.want.err)
			}
		})
	}
}

// TestScaleKeysAreTopLevel: the embedded keys decode as top-level keys, and a
// key inside one of their sections that Core does not have is still refused.
func TestScaleKeysAreTopLevel(t *testing.T) {
	cfg := scaleLoad(t, `{"alt_metric_prefix":"nico_","sitename":"s","max_concurrent_machine_updates":20,"vpc_prefix_state_controller":{"vpc_prefix_drain_time":"5m"}}`)
	if cfg.AltMetricPrefix == nil || cfg.Sitename == nil || cfg.MaxConcurrentMachineUpdates == nil || cfg.VpcPrefixStateController == nil {
		t.Errorf("embedded keys were not decoded: %+v", cfg.ScaleKeys)
	}
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(`{"node_auth":{"enable":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "enable") {
		t.Errorf("LoadConfig = %v, want the unknown field error", err)
	}
	// Every key of the scale config is a key this loader reads, so the scale
	// config and the struct cannot drift apart silently.
	data, err := os.ReadFile(filepath.Join("..", "..", "dev", "site-config.scale.json"))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"alt_metric_prefix", "ssh_console_url", "initial_dpu_agent_upgrade_policy", "max_concurrent_machine_updates",
		"route_servers", "certificates", "node_auth", "machine_identity", "auth", "api_admission_control", "vpc_prefix_state_controller",
		"network_security_group", "oem_manager_profiles", "tracing", "observability", "component_manager", "rms", "sitename", "ib_config",
		"nvlink_config", "fnn", "dpf", "dpu_config", "machine_validation_config", "bom_validation"} {
		if _, ok := keys[key]; !ok {
			t.Errorf("dev/site-config.scale.json does not set %q", key)
		}
	}
}

// TestAltMetricPrefix: every carbide_ family is written a second time under
// the alternative prefix, after the metrics as they are; other families are
// not repeated.
func TestAltMetricPrefix(t *testing.T) {
	in := "# HELP carbide_machines_total machines\n# TYPE carbide_machines_total gauge\ncarbide_machines_total{state=\"ready\"} 4\n" +
		"# TYPE other_total counter\nother_total 1\n"
	want := in +
		"# HELP nico_machines_total machines\n# TYPE nico_machines_total gauge\nnico_machines_total{state=\"ready\"} 4\n"
	if got := string(altMetricPrefix([]byte(in), "nico_")); got != want {
		t.Errorf("altMetricPrefix =\n%s\nwant\n%s", got, want)
	}
}
