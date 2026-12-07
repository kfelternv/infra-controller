package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// mustLoadConfigText is loadConfigText for a config that loads.
func mustLoadConfigText(t *testing.T, body string) *Config {
	t.Helper()
	cfg, err := loadConfigText(t, body)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

// TestVersionRuntimeConfigSource checks what the Version RPC is handed for
// display_config: Core's defaults for an empty config, and the configured
// values otherwise.
func TestVersionRuntimeConfigSource(t *testing.T) {
	t.Setenv("CARBIDE_BUILD_HELM_VERSION", "")
	t.Setenv("CARBIDE_BUILD_GIT_TAG", "")
	empty, err := (&Config{}).runtimeConfigSource("postgres://u:p@db/nico")
	if err != nil {
		t.Fatal(err)
	}
	want := core.DefaultRuntimeConfigSource()
	want.DatabaseURL = "postgres://u:p@db/nico"
	want.RouteServers = []netip.Addr{}
	// `bom_validation` absent is BomValidationConfig::default(): zero.
	want.BomValidationAutoGenerateMissingSkuInterval = 0
	// `[dpf]` absent does not start DPF in this port (Config.dpfEnabled).
	want.DpfEnabled = false
	if !reflect.DeepEqual(*empty, want) {
		t.Errorf("empty config:\n got %+v\nwant %+v", *empty, want)
	}

	t.Setenv("CARBIDE_BUILD_HELM_VERSION", "1.2.3")
	t.Setenv("CARBIDE_BUILD_GIT_TAG", "v1.2.3")
	cfg := mustLoadConfigText(t, `{
		"listen": "0.0.0.0:1079", "metrics_endpoint": "[::]:1080", "max_database_connections": 50,
		"ib_config": {"enabled": true}, "route_servers": ["10.0.0.1"], "site_fabric_null_routes": ["10.1.0.0/16"],
		"networks": {"b": {"type": "admin", "prefix": "10.2.0.0/24"}, "a": {"type": "admin", "prefix": "10.3.0.0/24"}},
		"initial_domain_name": "example.test", "sitename": "site1", "initial_dpu_agent_upgrade_policy": "up_only",
		"firmware_global": {"autoupdate": true},
		"machine_validation_config": {"enabled": true}, "rack_validation_config": {"enabled": true},
		"bom_validation": {"enabled": true, "ignore_unassigned_machines": true, "auto_generate_missing_sku": true},
		"dpu_config": {"dpu_enable_secure_boot": true, "dpu_nic_firmware_update_versions": ["24.47.3576"]},
		"dpf": {}
	}`)
	got, err := cfg.runtimeConfigSource("postgres://x")
	if err != nil {
		t.Fatal(err)
	}
	if got.Listen != "0.0.0.0:1079" || got.MetricsEndpoint == nil || *got.MetricsEndpoint != "[::]:1080" || got.MaxDatabaseConnections != 50 {
		t.Errorf("listen = %q, metrics = %v, max connections = %d", got.Listen, got.MetricsEndpoint, got.MaxDatabaseConnections)
	}
	if !got.IBEnabled || !reflect.DeepEqual(got.RouteServers, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) ||
		got.SiteFabricNullRoutes == nil || !reflect.DeepEqual(*got.SiteFabricNullRoutes, []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")}) {
		t.Errorf("ib = %v, route servers = %v, null routes = %v", got.IBEnabled, got.RouteServers, got.SiteFabricNullRoutes)
	}
	if !reflect.DeepEqual(got.Networks, []string{"a", "b"}) {
		t.Errorf("networks = %v", got.Networks)
	}
	if got.InitialDomainName == nil || *got.InitialDomainName != "example.test" || got.Sitename == nil || *got.Sitename != "site1" ||
		got.InitialDpuAgentUpgradePolicy != "UpOnly" {
		t.Errorf("domain = %v, sitename = %v, policy = %q", got.InitialDomainName, got.Sitename, got.InitialDpuAgentUpgradePolicy)
	}
	if !got.FirmwareAutoupdate || !got.MachineValidationEnabled || !got.RackValidationEnabled ||
		!got.BomValidationIgnoreUnassignedMachines || !got.BomValidationAutoGenerateMissingSku ||
		got.BomValidationAutoGenerateMissingSkuInterval != 300*time.Second {
		t.Errorf("firmware/validation settings = %+v", got)
	}
	if !got.DpuSecureBootEnabled || !reflect.DeepEqual(got.DpuNicFirmwareUpdateVersions, []string{"24.47.3576"}) {
		t.Errorf("dpu_config = %v %v", got.DpuSecureBootEnabled, got.DpuNicFirmwareUpdateVersions)
	}
	if !got.DpfEnabled || got.CompileTimeHelmVersion != "1.2.3" || got.CompileTimeDockerVersion != "v1.2.3" {
		t.Errorf("dpf = %v, helm = %q, docker = %q", got.DpfEnabled, got.CompileTimeHelmVersion, got.CompileTimeDockerVersion)
	}

	for _, body := range []string{`{"route_servers": ["nope"]}`, `{"site_fabric_null_routes": ["nope"]}`, `{"initial_dpu_agent_upgrade_policy": "sideways"}`} {
		if _, err := mustLoadConfigText(t, body).runtimeConfigSource(""); err == nil {
			t.Errorf("%s was accepted", body)
		}
	}
}

// TestMachineReadConfig checks the site settings FindMachinesByIds and
// FindHostStatesByIds are handed.
func TestMachineReadConfig(t *testing.T) {
	read := func(body string) core.MachineReadConfig {
		t.Helper()
		cfg := mustLoadConfigText(t, body)
		site, err := cfg.machineControllerSiteConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.machineReadConfig(site)
	}

	got := read(`{}`)
	if got.HostHealth == nil || *got.HostHealth != machinemodel.DefaultHostHealthConfig() {
		t.Errorf("default host_health = %+v", got.HostHealth)
	}
	if got.FailureRetryTime == nil || *got.FailureRetryTime != 90*time.Minute {
		t.Errorf("default failure_retry_time = %v", got.FailureRetryTime)
	}
	// `impl Default for FirmwareGlobal`: no autoupdate, no manual tagging.
	if !reflect.DeepEqual(got.FirmwareGlobal, core.FirmwareGlobalConfig{}) {
		t.Errorf("default firmware_global = %+v", got.FirmwareGlobal)
	}

	got = read(`{"host_health": {"hardware_health_reports": "Enabled", "prevent_allocations_on_scout_heartbeat_timeout": true},
		"machine_state_controller": {"failure_retry_time": "10m"}, "firmware_global": {"autoupdate": true}}`)
	if got.HostHealth.HardwareHealthReports != machinemodel.HardwareHealthReportsEnabled || !got.HostHealth.PreventAllocationsOnScoutHeartbeatTimeout {
		t.Errorf("host_health = %+v", got.HostHealth)
	}
	if *got.FailureRetryTime != 10*time.Minute {
		t.Errorf("failure_retry_time = %v", *got.FailureRetryTime)
	}
	if !got.FirmwareGlobal.Autoupdate || !got.FirmwareGlobal.InstanceUpdatesManualTagging {
		t.Errorf("firmware_global = %+v", got.FirmwareGlobal)
	}
	// A written table without `autoupdate` still turns manual tagging on.
	if got = read(`{"firmware_global": {}}`); got.FirmwareGlobal.Autoupdate || !got.FirmwareGlobal.InstanceUpdatesManualTagging {
		t.Errorf("firmware_global = %+v", got.FirmwareGlobal)
	}
}

// TestScaleConfigRuntimeAndMachineRead builds both from the scale-test
// config.
func TestScaleConfigRuntimeAndMachineRead(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("..", "..", "dev", "site-config.scale.json"))
	if err != nil {
		t.Fatal(err)
	}
	site, err := cfg.machineControllerSiteConfig()
	if err != nil {
		t.Fatal(err)
	}
	read := cfg.machineReadConfig(site)
	if read.HostHealth.HardwareHealthReports != machinemodel.HardwareHealthReportsMonitorOnly || *read.FailureRetryTime != 90*time.Minute ||
		read.FirmwareGlobal.Autoupdate || !read.FirmwareGlobal.InstanceUpdatesManualTagging {
		t.Errorf("machine read config = %+v / %+v", read.HostHealth, read.FirmwareGlobal)
	}
	rt, err := cfg.runtimeConfigSource("postgres://nico:secret@db/nico")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Listen != "[::]:1079" || rt.MetricsEndpoint == nil || *rt.MetricsEndpoint != "[::]:1080" || rt.InitialDpuAgentUpgradePolicy != "UpOnly" ||
		!rt.MachineValidationEnabled || rt.RackValidationEnabled || !rt.DpfEnabled || rt.IBEnabled ||
		!reflect.DeepEqual(rt.DpuNicFirmwareUpdateVersions, []string{"24.47.3576", "32.47.3576"}) {
		t.Errorf("runtime config source = %+v", rt)
	}
}

// TestScaleUpFabricManagerAPIVersionConfig: Core accepts `v1` and `v2`,
// defaults to `v2` and refuses anything else at config load.
func TestScaleUpFabricManagerAPIVersionConfig(t *testing.T) {
	for body, want := range map[string]string{
		`{}`:         "v2",
		`{"rms":{}}`: "v2",
		`{"rms":{"scale_up_fabric_manager_api_version":"v1"}}`: "v1",
		`{"rms":{"scale_up_fabric_manager_api_version":"v2"}}`: "v2",
	} {
		cfg := mustLoadConfigText(t, body)
		if err := cfg.scaleValidate(); err != nil {
			t.Errorf("%s: scaleValidate: %v", body, err)
		}
		_, site, err := cfg.rackControllerConfig()
		if err != nil {
			t.Errorf("%s: rackControllerConfig: %v", body, err)
			continue
		}
		if got := site.Rms.ScaleUpFabricManagerAPIVersion; got != want {
			t.Errorf("%s: api version = %q, want %q", body, got, want)
		}
	}
	cfg := mustLoadConfigText(t, `{"rms":{"scale_up_fabric_manager_api_version":"automatic"}}`)
	const want = "rms.scale_up_fabric_manager_api_version: unknown variant `automatic`, expected `v1` or `v2`"
	if err := cfg.scaleValidate(); err == nil || err.Error() != want {
		t.Errorf("scaleValidate error = %v, want %q", err, want)
	}
	if _, _, err := cfg.rackControllerConfig(); err == nil || !strings.Contains(err.Error(), "automatic") {
		t.Errorf("rackControllerConfig error = %v", err)
	}
}

// TestVersionDisplayConfigFromScaleConfig calls Version with display_config
// on a Forge server built the way Run builds it from the scale-test config:
// the answer is the runtime config rather than Unimplemented, and reports the
// configured values. It needs a Postgres with Core's schema
// (NICO_GO_TEST_DATABASE_URL).
func TestVersionDisplayConfigFromScaleConfig(t *testing.T) {
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_server_version_" + hex.EncodeToString(suffix[:])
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

	cfg, err := LoadConfig(filepath.Join("..", "..", "dev", "site-config.scale.json"))
	if err != nil {
		t.Fatal(err)
	}
	coreConfig, err := cfg.coreConfig("nico-go-scale")
	if err != nil {
		t.Fatal(err)
	}
	coreConfig.Build = core.BuildInfo{BuildVersion: "nico-go-scale"}
	site, err := cfg.machineControllerSiteConfig()
	if err != nil {
		t.Fatal(err)
	}
	coreConfig.MachineRead = cfg.machineReadConfig(site)
	if coreConfig.Runtime, err = cfg.runtimeConfigSource("postgres://nico:secret@db.example/nico"); err != nil {
		t.Fatal(err)
	}
	forge := core.New(pool, coreConfig)

	plain, err := forge.Version(ctx, &pb.VersionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if plain.BuildVersion != "nico-go-scale" || plain.RuntimeConfig != nil {
		t.Errorf("Version = %q with runtime config %v", plain.BuildVersion, plain.RuntimeConfig)
	}
	got, err := forge.Version(ctx, &pb.VersionRequest{DisplayConfig: true})
	if err != nil {
		t.Fatalf("Version(display_config): %v", err)
	}
	rc := got.RuntimeConfig
	if rc == nil {
		t.Fatal("Version(display_config) has no runtime config")
	}
	if rc.Listen != "[::]:1079" || rc.MetricsEndpoint != "[::]:1080" || rc.DatabaseUrl != "postgres://redacted@db.example/nico" ||
		rc.MaxDatabaseConnections != 900 {
		t.Errorf("listen = %q, metrics = %q, database_url = %q, max connections = %d", rc.Listen, rc.MetricsEndpoint, rc.DatabaseUrl, rc.MaxDatabaseConnections)
	}
	if rc.InitialDpuAgentUpgradePolicy != "UpOnly" || !rc.DpfEnabled || !rc.MachineValidationEnabled || rc.RackValidationEnabled ||
		!rc.BomValidationEnabled || !rc.BomValidationIgnoreUnassignedMachines || rc.AutoHostFirmwareUpdate || rc.EnableIpFabric {
		t.Errorf("runtime config = %+v", rc)
	}
	if !reflect.DeepEqual(rc.Networks, []string{"simulated-admin", "simulated-oob", "simulated-underlay"}) {
		t.Errorf("networks = %v", rc.Networks)
	}
	if !reflect.DeepEqual(rc.DpuNicFirmwareUpdateVersions, []string{"24.47.3576", "32.47.3576"}) {
		t.Errorf("dpu_nic_firmware_update_versions = %v", rc.DpuNicFirmwareUpdateVersions)
	}
	// site_fabric_prefixes is empty and no null routes are configured.
	if rc.SiteFabricNullRoutes == nil || len(rc.SiteFabricNullRoutes.Items) != 0 {
		t.Errorf("site_fabric_null_routes = %v", rc.SiteFabricNullRoutes)
	}
}
