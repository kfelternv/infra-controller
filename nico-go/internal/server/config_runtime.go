package server

import (
	"net/netip"
	"sort"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecontroller"
)

// This file hands the loaded config to the two Forge handlers that read the
// runtime config directly: Version with display_config
// (handlers::api::version, crates/api-core/src/handlers/api.rs:34) and the
// machine read handlers (handlers/machine.rs:188, :246 and
// handlers/host_state.rs:87-114).

// machineReadConfig is `host_health`,
// `machine_state_controller.failure_retry_time` and `firmware_global` as
// FindMachinesByIds and FindHostStatesByIds read them. site is
// machineControllerSiteConfig's result, which already applied the first two
// to Core's defaults.
func (c *Config) machineReadConfig(site machinecontroller.SiteConfig) core.MachineReadConfig {
	hostHealth := site.HostHealth
	failureRetryTime := site.MachineStateController.FailureRetryTime
	out := core.MachineReadConfig{HostHealth: &hostHealth, FailureRetryTime: &failureRetryTime}
	if f := c.FirmwareGlobal; f != nil {
		out.FirmwareGlobal = core.FirmwareGlobalConfig{
			Autoupdate: deref(f.Autoupdate, false),
			// FirmwareGlobal::instance_updates_manual_tagging_default
			// (crates/machine-controller/src/config/firmware_global.rs:169):
			// true when the `firmware_global` table is written, false when
			// it is absent (`impl Default for FirmwareGlobal`, :208). This
			// config has no key for the field itself, nor for
			// `host_disable_autoupdate`.
			InstanceUpdatesManualTagging: true,
		}
	}
	return out
}

// socketAddrString is `SocketAddr::to_string` for a configured address; a
// value Go's parser does not take is reported as written.
func socketAddrString(value string) string {
	if ap, err := netip.ParseAddrPort(value); err == nil {
		return ap.String()
	}
	return value
}

// runtimeConfigSource is the part of CarbideConfig that `impl
// From<CarbideConfig> for rpc::forge::RuntimeConfig` (cfg/file.rs:5197) reads
// and core.Config does not hold. databaseURL is the URL the process connects
// with, which Core holds in `database_url`.
//
// A key this config does not have keeps Core's default
// (core.DefaultRuntimeConfigSource): `machine_updater`,
// `machine_update_run_interval`, `dpu_ipmi_tool_impl`,
// `dpu_ipmi_reboot_attempts`, `max_site_prefixes_per_tenant`, the
// `database_pool_*` timeouts, `firmware_global.host_enable_autoupdate`,
// `.host_disable_autoupdate` and `.requires_manual_upgrade`,
// `dpu_config.restart_ovs_on_use_admin_network_change` and the
// `ewethers_config` MQTT and subnet settings.
//
// DpfEnabled is what this process does with `[dpf]` (Config.dpfEnabled), so
// Version reports the DPF state that is in effect.
func (c *Config) runtimeConfigSource(databaseURL string) (*core.RuntimeConfigSource, error) {
	out := core.DefaultRuntimeConfigSource()
	out.Listen = socketAddrString(c.listen())
	if c.MetricsEndpoint != nil {
		endpoint := socketAddrString(*c.MetricsEndpoint)
		out.MetricsEndpoint = &endpoint
	}
	out.DatabaseURL = databaseURL
	out.MaxDatabaseConnections = uint32(c.maxDatabaseConnections())
	out.IBEnabled = c.IbConfig != nil && c.IbConfig.Enabled
	var err error
	if out.RouteServers, err = c.routeServers(); err != nil {
		return nil, err
	}
	if c.SiteFabricNullRoutes != nil {
		routes, err := parsePrefixes("site_fabric_null_routes", *c.SiteFabricNullRoutes)
		if err != nil {
			return nil, err
		}
		out.SiteFabricNullRoutes = &routes
	}
	for name := range c.Networks {
		out.Networks = append(out.Networks, name)
	}
	sort.Strings(out.Networks)
	out.InitialDomainName = c.InitialDomainName
	out.Sitename = c.Sitename
	policy, err := c.initialDpuAgentUpgradePolicy()
	if err != nil {
		return nil, err
	}
	if policy != nil {
		// AgentUpgradePolicyChoice's Display is its variant name
		// (crates/api-model/src/firmware.rs:763), which is the model's text.
		out.InitialDpuAgentUpgradePolicy = string(*policy)
	}
	if f := c.FirmwareGlobal; f != nil {
		out.FirmwareAutoupdate = deref(f.Autoupdate, false)
	}
	out.MachineValidationEnabled = c.MachineValidation != nil && c.MachineValidation.Enabled
	out.RackValidationEnabled = c.RackValidationConfig != nil && c.RackValidationConfig.Enabled
	// `bom_validation` is `#[serde(default)]` on a `#[derive(Default)]`
	// struct: without the section the interval is zero; with it, a key that
	// is left out is default_bom_validation_interval (300 s).
	out.BomValidationAutoGenerateMissingSkuInterval = 0
	if b := c.BomValidation; b != nil {
		out.BomValidationIgnoreUnassignedMachines = b.IgnoreUnassignedMachines
		out.BomValidationAllowAllocationOnValidationFailure = b.AllowAllocationOnValidationFailure
		out.BomValidationAutoGenerateMissingSku = b.AutoGenerateMissingSku
		out.BomValidationAutoGenerateMissingSkuInterval = time.Duration(deref(b.AutoGenerateMissingSkuInterval, Duration(300*time.Second)))
	}
	if d := c.DpuConfig; d != nil {
		out.DpuNicFirmwareUpdateVersions = append([]string(nil), d.DpuNicFirmwareUpdateVersions...)
		out.DpuSecureBootEnabled = d.DpuEnableSecureBoot
	}
	out.DpfEnabled = c.dpfEnabled()
	// COMPILE_TIME_HELM_VERSION and COMPILE_TIME_IMAGE_TAG
	// (crates/api-core/src/dpf_services.rs:142, :148), which this process
	// reads from its environment (dpfInitSiteConfig).
	dpfSite := c.dpfInitSiteConfig()
	out.CompileTimeHelmVersion = dpfSite.BuildHelmVersion
	out.CompileTimeDockerVersion = dpfSite.BuildImageTag
	return &out, nil
}
