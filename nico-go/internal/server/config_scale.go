package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// This file holds the keys the scale-test Core config sets
// (helm-prereqs/values/nico-core-simulation.yaml over the chart's
// helm/charts/nico-api/files/carbide-api-config.toml) that the rest of the
// package did not read, and the startup check that refuses a value which
// turns on behaviour this port does not have (scaleUnported).
//
// Each key is one of:
//   - ported: the value reaches ported code;
//   - accepted: Core does nothing with this value on the way from discovery
//     to Ready (a disabled feature, or a value only an unported RPC reads);
//   - failing fast: the value turns on behaviour that is not ported.

// ScaleKeys is embedded in Config: top-level keys of CarbideConfig
// (crates/api-core/src/cfg/file.rs).
type ScaleKeys struct {
	// AltMetricPrefix is `alt_metric_prefix`: every `carbide_` metric family
	// is served a second time under this prefix. Ported (altMetricPrefix).
	AltMetricPrefix *string `json:"alt_metric_prefix"`
	// SSHConsoleURL is `ssh_console_url`: the ssh-console service the web UI
	// and the BMC-proxy console path dial. Accepted: no ported path dials it.
	SSHConsoleURL *string `json:"ssh_console_url"`
	// Sitename is `sitename`: read by the DPF and web handlers. Accepted.
	Sitename *string `json:"sitename"`
	// InitialDpuAgentUpgradePolicy is `initial_dpu_agent_upgrade_policy`.
	// Ported (core.StoreInitialDpuAgentUpgradePolicy).
	InitialDpuAgentUpgradePolicy *string `json:"initial_dpu_agent_upgrade_policy"`
	// MaxConcurrentMachineUpdates is `max_concurrent_machine_updates`, read by
	// the MachineUpdateManager, which is not ported (see scaleNotStarted).
	MaxConcurrentMachineUpdates *int32 `json:"max_concurrent_machine_updates"`
	// RouteServers is `route_servers`. Ported
	// (core.ReplaceConfigRouteServers).
	RouteServers []string `json:"route_servers"`

	Certificates             *CertificatesConfig             `json:"certificates"`
	NodeAuth                 *NodeAuthConfig                 `json:"node_auth"`
	MachineIdentity          *MachineIdentityConfig          `json:"machine_identity"`
	Auth                     *AuthConfig                     `json:"auth"`
	APIAdmissionControl      *APIAdmissionControlConfig      `json:"api_admission_control"`
	VpcPrefixStateController *VpcPrefixStateControllerConfig `json:"vpc_prefix_state_controller"`
	NetworkSecurityGroup     *NetworkSecurityGroupConfig     `json:"network_security_group"`
	// OemManagerProfiles is `[oem_manager_profiles.<vendor>.<model>.<profile>]`
	// (attribute name to value).
	OemManagerProfiles map[string]map[string]map[string]map[string]json.RawMessage `json:"oem_manager_profiles"`
	Tracing            *EnabledConfig                                              `json:"tracing"`
	Observability      *ObservabilityConfig                                        `json:"observability"`
	ComponentManager   *ComponentManagerConfig                                     `json:"component_manager"`
	Rms                *RmsConfig                                                  `json:"rms"`
	IbConfig           *EnabledConfig                                              `json:"ib_config"`
}

// CertificatesConfig is `[certificates]` (CertificatesConfig, cfg/file.rs).
type CertificatesConfig struct {
	UseCertManager    bool            `json:"use_cert_manager"`
	UseCertManagerUfm bool            `json:"use_cert_manager_ufm"`
	CertManager       json.RawMessage `json:"cert_manager"`
}

// NodeAuthConfig is `[node_auth]`.
type NodeAuthConfig struct {
	Enabled           bool    `json:"enabled"`
	MaxTokenTTLSec    *uint32 `json:"max_token_ttl_sec"`
	MtlsEnabled       *bool   `json:"mtls_enabled"`
	FmdsUseNodeTokens *bool   `json:"fmds_use_node_tokens"`
}

// MachineIdentityConfig is `[machine_identity]`.
type MachineIdentityConfig struct {
	Enabled                bool    `json:"enabled"`
	CurrentEncryptionKeyID *string `json:"current_encryption_key_id"`
	Algorithm              *string `json:"algorithm"`
}

// AuthConfig is `[auth]` (AuthConfig, cfg/file.rs).
type AuthConfig struct {
	PermissiveMode   *bool            `json:"permissive_mode"`
	CasbinPolicyFile *string          `json:"casbin_policy_file"`
	Trust            *AuthTrustConfig `json:"trust"`
}

// AuthTrustConfig is `[auth.trust]` (TrustConfig).
type AuthTrustConfig struct {
	SpiffeTrustDomain      *string   `json:"spiffe_trust_domain"`
	SpiffeServiceBasePaths *[]string `json:"spiffe_service_base_paths"`
	SpiffeMachineBasePath  *string   `json:"spiffe_machine_base_path"`
	AdditionalIssuerCns    *[]string `json:"additional_issuer_cns"`
}

// APIAdmissionControlConfig is `[api_admission_control]`.
type APIAdmissionControlConfig struct {
	Enabled          *bool     `json:"enabled"`
	MaxExecutionTime *Duration `json:"max_execution_time"`
}

// VpcPrefixStateControllerConfig is `[vpc_prefix_state_controller]`.
type VpcPrefixStateControllerConfig struct {
	VpcPrefixDrainTime *Duration              `json:"vpc_prefix_drain_time"`
	Controller         *StateControllerConfig `json:"controller"`
}

// NetworkSecurityGroupConfig is `[network_security_group]`.
type NetworkSecurityGroupConfig struct {
	// StatefulAclsEnabled goes into every GetManagedHostNetworkConfig
	// response. Ported.
	StatefulAclsEnabled *bool `json:"stateful_acls_enabled"`
	// MaxNetworkSecurityGroupSize is read when a network security group is
	// created or updated; those RPCs are not ported. Accepted.
	MaxNetworkSecurityGroupSize *uint32           `json:"max_network_security_group_size"`
	PolicyOverrides             []json.RawMessage `json:"policy_overrides"`
}

// ObservabilityConfig is `[observability]`.
type ObservabilityConfig struct {
	PerObjectStateMetrics *PerObjectStateMetricsConfig `json:"per_object_state_metrics"`
}

// PerObjectStateMetricsConfig is `[observability.per_object_state_metrics]`.
type PerObjectStateMetricsConfig struct {
	Enabled       bool     `json:"enabled"`
	ListenAddress *string  `json:"listen_address"`
	ObjectTypes   []string `json:"object_types"`
}

// ComponentManagerConfig is `[component_manager]`
// (crates/component-manager/src/config.rs).
type ComponentManagerConfig struct {
	ComputeTrayBackend            *string         `json:"compute_tray_backend"`
	NvSwitchBackend               *string         `json:"nv_switch_backend"`
	PowerShelfBackend             *string         `json:"power_shelf_backend"`
	NvSwitchUseStateController    *bool           `json:"nv_switch_use_state_controller"`
	PowerShelfUseStateController  *bool           `json:"power_shelf_use_state_controller"`
	ComputeTrayUseStateController *bool           `json:"compute_tray_use_state_controller"`
	NvosPasswordRotationEnabled   *bool           `json:"nvos_password_rotation_enabled"`
	Nsm                           json.RawMessage `json:"nsm"`
	Psm                           json.RawMessage `json:"psm"`
}

// RmsConfig is `[rms]`.
type RmsConfig struct {
	APIURL     *string `json:"api_url"`
	EnforceTLS *bool   `json:"enforce_tls"`
	RootCaPath *string `json:"root_ca_path"`
	ClientCert *string `json:"client_cert"`
	ClientKey  *string `json:"client_key"`
	// ScaleUpFabricManagerAPIVersion is `scale_up_fabric_manager_api_version`
	// (ScaleUpFabricManagerApiVersion, crates/rack-controller/src/config.rs:26):
	// "v1" or "v2", default "v2". Core parses it and reads it nowhere else
	// ("v1" has no effect), so both values run the same ported workflow.
	ScaleUpFabricManagerAPIVersion *string `json:"scale_up_fabric_manager_api_version"`
}

// scaleUpFabricManagerAPIVersion is `rms.scale_up_fabric_manager_api_version`
// as serde reads ScaleUpFabricManagerApiVersion: "v1" or "v2", "v2" when the
// key or the section is left out.
func (c *Config) scaleUpFabricManagerAPIVersion() (string, error) {
	if c.Rms == nil || c.Rms.ScaleUpFabricManagerAPIVersion == nil {
		return "v2", nil
	}
	switch v := *c.Rms.ScaleUpFabricManagerAPIVersion; v {
	case "v1", "v2":
		return v, nil
	default:
		return "", fmt.Errorf("rms.scale_up_fabric_manager_api_version: unknown variant `%s`, expected `v1` or `v2`", v)
	}
}

// NvlinkConfig is `[nvlink_config]` (NvLinkConfig, cfg/file.rs).
type NvlinkConfig struct {
	Enabled            bool      `json:"enabled"`
	AllowInsecure      *bool     `json:"allow_insecure"`
	NmxCTLSCaCertPath  *string   `json:"nmx_c_tls_ca_cert_path"`
	NmxCTLSAuthority   *string   `json:"nmx_c_tls_authority"`
	MonitorRunInterval *Duration `json:"monitor_run_interval"`
}

// MachineValidationTestConfig is one entry of
// `machine_validation_config.tests`.
type MachineValidationTestConfig struct {
	ID     string `json:"id"`
	Enable bool   `json:"enable"`
}

// machineValidationStartupConfig is what apply_config_on_startup reads from
// `[machine_validation_config]`.
func (c *Config) machineValidationStartupConfig() (core.MachineValidationStartupConfig, error) {
	out := core.MachineValidationStartupConfig{TestSelectionMode: core.MachineValidationTestSelectionDefault}
	mv := c.MachineValidation
	if mv == nil {
		return out, nil
	}
	if mv.TestSelectionMode != nil {
		mode, err := core.ParseMachineValidationTestSelectionMode(*mv.TestSelectionMode)
		if err != nil {
			return out, fmt.Errorf("machine_validation_config.test_selection_mode: %w", err)
		}
		out.TestSelectionMode = mode
	}
	for _, t := range mv.Tests {
		out.Tests = append(out.Tests, core.MachineValidationTestConfig{ID: t.ID, Enable: t.Enable})
	}
	return out, nil
}

// initialDpuAgentUpgradePolicy parses `initial_dpu_agent_upgrade_policy`.
func (c *Config) initialDpuAgentUpgradePolicy() (*machinemodel.AgentUpgradePolicy, error) {
	if c.InitialDpuAgentUpgradePolicy == nil {
		return nil, nil
	}
	policy, err := core.ParseAgentUpgradePolicyChoice(*c.InitialDpuAgentUpgradePolicy)
	if err != nil {
		return nil, fmt.Errorf("initial_dpu_agent_upgrade_policy: %w", err)
	}
	return &policy, nil
}

// routeServers parses `route_servers`.
func (c *Config) routeServers() ([]netip.Addr, error) {
	return parseAddrs("route_servers", c.RouteServers)
}

// scaleValidate is the part of Core's config validation that covers the keys
// of this file: values Core itself refuses at startup.
func (c *Config) scaleValidate() error {
	// console_logs::build_source (crates/api-core/src/console_logs.rs:162),
	// which setup.rs:867 runs at startup. It connects lazily, so an
	// unreachable console service does not fail startup.
	if c.SSHConsoleURL != nil {
		u, err := url.Parse(*c.SSHConsoleURL)
		if err != nil {
			return fmt.Errorf("ssh_console_url: %w", err)
		}
		if c.TLS == nil {
			return errors.New("ssh_console_url requires TLS configuration")
		}
		if u.Scheme != "https" {
			return errors.New("ssh_console_url must use https")
		}
		if u.Hostname() == "" {
			return errors.New("ssh_console_url has no DNS host")
		}
	}
	// NodeAuthConfig::validate (cfg/file.rs:3246).
	if n := c.NodeAuth; n != nil {
		if !n.Enabled && !deref(n.MtlsEnabled, true) {
			return errors.New("[node_auth] enabled = false and mtls_enabled = false would leave nodes with no way to authenticate; enable at least one of bearer tokens or machine mTLS")
		}
		if !n.Enabled && deref(n.FmdsUseNodeTokens, false) {
			return errors.New("[node_auth] fmds_use_node_tokens = true requires enabled = true; fmds would present bearer tokens to an API that does not accept them")
		}
	}
	if _, err := c.initialDpuAgentUpgradePolicy(); err != nil {
		return err
	}
	if _, err := c.routeServers(); err != nil {
		return err
	}
	if _, err := c.machineValidationStartupConfig(); err != nil {
		return err
	}
	if _, err := c.scaleUpFabricManagerAPIVersion(); err != nil {
		return err
	}
	if c.DpuConfig != nil && c.DpuConfig.NumOfVfs != nil && *c.DpuConfig.NumOfVfs > 126 {
		return errors.New("dpu_config.num_of_vfs must be <= 126")
	}
	if mi := c.MachineIdentity; mi != nil && mi.Enabled {
		// cfg/load.rs:546. The key itself is only fetched by the machine
		// identity RPCs, which are not ported.
		if mi.CurrentEncryptionKeyID == nil || *mi.CurrentEncryptionKeyID == "" {
			return errors.New("invalid configuration: current_encryption_key_id must be set in [machine_identity] when machine identity is enabled")
		}
	}
	if a := c.Auth; a != nil {
		// AuthConfig: permissive_mode and trust have no serde default.
		if a.PermissiveMode == nil {
			return errors.New("auth: missing field `permissive_mode`")
		}
		if a.Trust == nil {
			return errors.New("auth: missing field `trust`")
		}
		t := a.Trust
		switch {
		case t.SpiffeTrustDomain == nil:
			return errors.New("auth.trust: missing field `spiffe_trust_domain`")
		case t.SpiffeServiceBasePaths == nil:
			return errors.New("auth.trust: missing field `spiffe_service_base_paths`")
		case t.SpiffeMachineBasePath == nil:
			return errors.New("auth.trust: missing field `spiffe_machine_base_path`")
		case t.AdditionalIssuerCns == nil:
			return errors.New("auth.trust: missing field `additional_issuer_cns`")
		}
		// The casbin enforcer is built from the policy file at startup
		// (crates/api-core/src/auth.rs:214); a file that cannot be read is
		// CasbinAuthorizerError::InitializationError. The policy itself is
		// not parsed here: authorization is not ported (scaleNotStarted).
		if a.CasbinPolicyFile != nil {
			if _, err := os.ReadFile(*a.CasbinPolicyFile); err != nil {
				return fmt.Errorf("initialization error: %w", err)
			}
		}
	}
	return c.validateRmsBackendRackProfiles()
}

// rackProfileShape is the part of a `[rack_profiles.<id>]` table
// validate_rms_backend_rack_profiles reads.
type rackProfileShape struct {
	ProductFamily    *string `json:"product_family"`
	RackCapabilities struct {
		Compute *struct {
			Vendor *string `json:"vendor"`
		} `json:"compute"`
		Switch *struct {
			Vendor *string `json:"vendor"`
		} `json:"switch"`
		PowerShelf *struct {
			Vendor *string `json:"vendor"`
		} `json:"power_shelf"`
	} `json:"rack_capabilities"`
}

// validateRmsBackendRackProfiles is validate_rms_backend_rack_profiles
// (crates/component-manager/src/rms.rs:206), which cfg/load.rs:525 runs when
// `[component_manager]` is present: a backend left out is `rms`, and an RMS
// backend needs every rack profile to name a product family and the role's
// vendor. Backends other than `rms` are not checked here. `rack_profiles`
// left out is this port's built-in profile set (Config.RackProfiles), which
// is the chart's and passes.
func (c *Config) validateRmsBackendRackProfiles() error {
	cm := c.ComponentManager
	if cm == nil || c.RackProfiles == nil {
		return nil
	}
	usesRms := func(backend *string) bool { return deref(backend, "rms") == "rms" }
	roles := []struct {
		uses   bool
		role   string
		vendor func(rackProfileShape) *string
	}{
		{usesRms(cm.ComputeTrayBackend), "compute", func(p rackProfileShape) *string {
			if p.RackCapabilities.Compute == nil {
				return nil
			}
			return p.RackCapabilities.Compute.Vendor
		}},
		{usesRms(cm.NvSwitchBackend), "switch", func(p rackProfileShape) *string {
			if p.RackCapabilities.Switch == nil {
				return nil
			}
			return p.RackCapabilities.Switch.Vendor
		}},
		{usesRms(cm.PowerShelfBackend), "power shelf", func(p rackProfileShape) *string {
			if p.RackCapabilities.PowerShelf == nil {
				return nil
			}
			return p.RackCapabilities.PowerShelf.Vendor
		}},
	}
	if !(roles[0].uses || roles[1].uses || roles[2].uses) {
		return nil
	}
	if len(c.RackProfiles) == 0 {
		return errors.New("invalid configuration: rack_profiles must contain at least one profile when component_manager uses an RMS backend")
	}
	ids := make([]string, 0, len(c.RackProfiles))
	for id := range c.RackProfiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var profile rackProfileShape
		if err := json.Unmarshal(c.RackProfiles[id], &profile); err != nil {
			return fmt.Errorf("rack_profiles.%s: %w", id, err)
		}
		for _, r := range roles {
			if !r.uses {
				continue
			}
			var problem string
			if profile.ProductFamily == nil || strings.TrimSpace(*profile.ProductFamily) == "" {
				problem = "rack profile does not identify an RMS product family"
			} else if v := r.vendor(profile); v == nil || strings.TrimSpace(*v) == "" {
				problem = "rack profile does not identify an RMS " + r.role + " vendor"
			}
			if problem != "" {
				return fmt.Errorf("invalid configuration: rack profile %s cannot build RMS %s node descriptor: %s", id, r.role, problem)
			}
		}
	}
	return nil
}

// scaleUnported refuses a config value that turns on behaviour this port
// does not have and that a run from discovery to Ready would reach. Each
// error names the Rust code that is missing.
func (c *Config) scaleUnported() error {
	unported := func(key, what, rust string) error {
		return fmt.Errorf("config key %s enables %s, which is not ported (Rust: %s)", key, what, rust)
	}
	if cert := c.Certificates; cert != nil {
		if cert.UseCertManager {
			return unported("certificates.use_cert_manager", "machine certificates issued by cert-manager",
				"crates/api/src/resources.rs:160 cert_manager::CertManagerCertificateProvider::from_config")
		}
		if cert.UseCertManagerUfm {
			return unported("certificates.use_cert_manager_ufm", "UFM client certificates issued by cert-manager",
				"crates/api/src/resources.rs:160 cert_manager::CertManagerCertificateProvider::from_config")
		}
	}
	if c.NodeAuth != nil && c.NodeAuth.Enabled {
		return unported("node_auth.enabled", "node (machine) authentication tokens on the API listener",
			"crates/api-core/src/setup.rs:753 NodeJwtValidator, crates/api-core/src/listener.rs:471")
	}
	// A section written without `enabled` is enabled in Core. A config with
	// no section at all is also enabled in Core; that case is logged by
	// scaleNotStarted instead of refused, since every config written for this
	// port before the key existed leaves it out.
	if a := c.APIAdmissionControl; a != nil && deref(a.Enabled, true) {
		return unported("api_admission_control.enabled", "admission control (in-flight and pending limits, execution deadline) on every request",
			"crates/api-core/src/admission/mod.rs:312 ApiAdmissionControl::from_config")
	}
	if c.Tracing != nil && c.Tracing.Enabled {
		return unported("tracing.enabled", "OpenTelemetry trace export",
			"crates/api/src/logging.rs:58 setup_logging")
	}
	if o := c.Observability; o != nil && o.PerObjectStateMetrics != nil && o.PerObjectStateMetrics.Enabled {
		return unported("observability.per_object_state_metrics.enabled", "the per-object state metrics endpoint",
			"crates/api/src/run.rs:377 start_per_object_metrics_endpoint")
	}
	if c.IbConfig != nil && c.IbConfig.Enabled {
		return unported("ib_config.enabled", "the InfiniBand fabric manager and fabric monitor",
			"crates/api-core/src/setup.rs:444 ib::create_ib_fabric_manager, crates/ib-fabric/src/lib.rs:120 IbFabricMonitor::start")
	}
	if len(c.SiteFabricPrefixes) > 0 {
		return unported("site_fabric_prefixes", "operator-managed site prefix reconciliation and the VpcPrefix lineage preflight at startup",
			"crates/api-db/src/site_prefix.rs:338 reconcile_configured")
	}
	return c.fnnUnported()
}

// scaleNotStarted logs, once at startup, the background services Core starts
// for this config that this port does not have. None of them changes a
// machine on its way from discovery to Ready in a site with no tenants, no
// racks and DPU NIC firmware already at a configured version, which is why
// the server starts; each is still work Core does and this port does not.
func (c *Config) scaleNotStarted() {
	warn := func(key, what, rust string) {
		slog.Warn("Core service not ported: not started", "config_key", key, "service", what, "rust", rust)
	}
	if c.APIAdmissionControl == nil {
		warn("api_admission_control", "API admission control, which Core enables when the section is left out",
			"crates/api-core/src/admission/mod.rs:312 ApiAdmissionControl::from_config")
	}
	if c.SSHConsoleURL != nil {
		warn("ssh_console_url", "ssh-console client for StreamConsoleLogs",
			"crates/api-core/src/console_logs.rs:162 build_source")
	}
	if c.ComponentManager != nil {
		warn("component_manager", "power shelf and compute tray backends of the component manager, and its RPCs (the NV switch backend over RMS is started: internal/server/componentmanager.go)",
			"crates/component-manager/src/rms.rs:2529 PowerShelfManager, :6320 ComputeTrayManager; crates/api-core/src/handlers/component_manager.rs")
	}
	if c.Auth != nil {
		warn("auth", "request authorization (casbin policy, SPIFFE trust, internal RBAC rules): every caller is allowed",
			"crates/authn/src/middleware.rs, crates/api-core/src/auth/middleware.rs, crates/api-core/src/auth/internal_rbac_rules.rs")
	}
	warn("max_concurrent_machine_updates", "MachineUpdateManager (DPU NIC firmware and host update scheduling)",
		"crates/api-core/src/machine_update_manager/mod.rs:MachineUpdateManager::run")
	if c.MachineValidation != nil && c.MachineValidation.Enabled {
		warn("machine_validation_config.enabled", "MachineValidationManager (validation run metrics and stale run expiry)",
			"crates/api-core/src/machine_validation/mod.rs:MachineValidationManager::run")
	}
	if c.NvlinkConfig != nil && c.NvlinkConfig.Enabled {
		warn("nvlink_config.enabled", "NvLink partition, logical partition inventory and NMX-C monitors",
			"crates/nvlink-manager/src/nvlink.rs NvLinkManager (crates/api-core/src/setup.rs:2705)")
	}
	if c.VpcPrefixStateController != nil {
		warn("vpc_prefix_state_controller", "VPC prefix, VPC, network segment and instance state controllers",
			"crates/api-core/src/setup.rs:2452 (VpcPrefixStateControllerIO and the controllers spawned beside it)")
	}
	if len(c.OemManagerProfiles) > 0 {
		keys := []string{}
		for vendor, models := range c.OemManagerProfiles {
			for model := range models {
				keys = append(keys, vendor+"."+model)
			}
		}
		warn("oem_manager_profiles", "OEM manager profile attributes in machine_setup for "+strings.Join(keys, ", "),
			"crates/machine-controller/src/config/mod.rs:oem_manager_profiles, libredfish machine_setup")
	}
}

// altMetricPrefix is the `alt_metric_prefix` rewrite of
// carbide_metrics_endpoint::encode_metrics
// (crates/metrics-endpoint/src/lib.rs): after the metrics as they are, every
// family whose name starts with `carbide_` is written again with that prefix
// replaced by the alternative one.
func altMetricPrefix(text []byte, prefix string) []byte {
	const original = "carbide_"
	var out []byte
	out = append(out, text...)
	for _, line := range strings.SplitAfter(string(text), "\n") {
		switch {
		case strings.HasPrefix(line, original):
			out = append(out, prefix+line[len(original):]...)
		case strings.HasPrefix(line, "# HELP "+original):
			out = append(out, "# HELP "+prefix+line[len("# HELP "+original):]...)
		case strings.HasPrefix(line, "# TYPE "+original):
			out = append(out, "# TYPE "+prefix+line[len("# TYPE "+original):]...)
		}
	}
	return out
}
