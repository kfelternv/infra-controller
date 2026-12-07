package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// TestSimConfigLoads loads dev/site-config.sim.json through the strict loader
// and builds every component config from it.
func TestSimConfigLoads(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("..", "..", "dev", "site-config.sim.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if _, err := cfg.coreConfig("test"); err != nil {
		t.Fatalf("coreConfig: %v", err)
	}
	networks, err := cfg.initialNetworkConfig()
	if err != nil {
		t.Fatalf("initialNetworkConfig: %v", err)
	}
	if got := len(networks.Networks); got != 3 {
		t.Errorf("networks = %d, want 3", got)
	}
	explorer, _, err := cfg.siteExplorerConfig()
	if err != nil {
		t.Fatalf("siteExplorerConfig: %v", err)
	}
	if !explorer.Enabled.Load() || !explorer.CreateMachines.Load() {
		t.Errorf("site explorer enabled=%v create_machines=%v, want both true", explorer.Enabled.Load(), explorer.CreateMachines.Load())
	}
	if explorer.RunInterval != 10*time.Second {
		t.Errorf("run_interval = %v, want 10s", explorer.RunInterval)
	}
	secretsConfig, err := cfg.secretsConfig()
	if err != nil {
		t.Fatalf("secretsConfig: %v", err)
	}
	if secretsConfig.CredentialsFile == nil || secretsConfig.CredentialsFile.Path != "credentials.sim.json" {
		t.Errorf("credentials file = %+v", secretsConfig.CredentialsFile)
	}
}

// TestLoadConfigRejectsUnknownKey: a misspelt key is an error, not a setting
// silently left at its default.
func TestLoadConfigRejectsUnknownKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(`{"site_explorer":{"enabledd":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "enabledd") {
		t.Fatalf("LoadConfig error = %v, want unknown field", err)
	}
}

// TestEmptyConfigDefaults: no config file is Core's defaults.
func TestEmptyConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.listen(); got != "[::]:1079" {
		t.Errorf("listen = %q", got)
	}
	if got := cfg.maxDatabaseConnections(); got != 1000 {
		t.Errorf("max_database_connections = %d", got)
	}
}

// TestMachineControllerSiteConfig: the machine state controller keys map
// onto the handler's site config, a key left out keeps Core's default, and
// an unknown key under the section is rejected.
func TestMachineControllerSiteConfig(t *testing.T) {
	empty, err := (&Config{}).machineControllerSiteConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := empty.MachineStateController; got.DpuWaitTime != 5*time.Minute || got.PowerDownWait != 2*time.Minute ||
		got.FailureRetryTime != 90*time.Minute || got.Controller.MaxConcurrency != 10 || got.Controller.IterationTime != 30*time.Second {
		t.Errorf("defaults = %+v", got)
	}
	if empty.Validation.BomValidation.FindMatchInterval != 0 || empty.PowerOptions.NextTryDurationOnSuccess != 5*time.Minute {
		t.Errorf("defaults: bom find_match_interval = %v, power = %+v", empty.Validation.BomValidation.FindMatchInterval, empty.PowerOptions)
	}
	// get_firmware_config: Core's default DPU models are part of the
	// firmware config GetDesiredFirmwareVersions reports.
	if got := len(empty.Dpu.HardwareModels.CreateSnapshotWithOverrides(nil).Values()); got != 2 {
		t.Errorf("default firmware models = %d, want the two BlueField models", got)
	}

	path := filepath.Join(t.TempDir(), "c.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"machine_state_controller":{"dpu_wait_time":"1s","failure_retry_time":"10m","controller":{"max_concurrency":100}},
		"host_health":{"hardware_health_reports":"MonitorOnly"},"bom_validation":{"enabled":true},
		"dpf":{"enabled":false,"dpu_service_sync_enabled":false},"ewethers_config":{"enabled":true,"astra_enabled":true}}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	site, err := cfg.machineControllerSiteConfig()
	if err != nil {
		t.Fatal(err)
	}
	mc := site.MachineStateController
	if mc.DpuWaitTime != time.Second || mc.FailureRetryTime != 10*time.Minute || mc.Controller.MaxConcurrency != 100 ||
		mc.PowerDownWait != 2*time.Minute || mc.Controller.IterationTime != 30*time.Second {
		t.Errorf("machine_state_controller = %+v", mc)
	}
	if site.SLA != machinemodel.NewMachineSlaConfig(10*time.Minute) {
		t.Errorf("SLA = %+v", site.SLA)
	}
	if site.HostHealth.HardwareHealthReports != machinemodel.HardwareHealthReportsMonitorOnly {
		t.Errorf("hardware_health_reports = %v", site.HostHealth.HardwareHealthReports)
	}
	if b := site.Validation.BomValidation; !b.Enabled || b.FindMatchInterval != 300*time.Second || !site.Ready.BomValidation.Enabled {
		t.Errorf("bom_validation = %+v / %+v", b, site.Ready.BomValidation)
	}
	if site.Ready.DpuServiceSyncEnabled || !site.Dpu.EwethersEnabled || !site.AstraEnabled {
		t.Errorf("dpu_service_sync=%v ewethers=%v astra=%v", site.Ready.DpuServiceSyncEnabled, site.Dpu.EwethersEnabled, site.AstraEnabled)
	}

	write(`{"host_health":{"hardware_health_reports":"monitoronly"}}`)
	if cfg, err = LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.machineControllerSiteConfig(); err == nil {
		t.Error("hardware_health_reports \"monitoronly\" was accepted")
	}
	write(`{"machine_state_controller":{"skip_polling_checks":true}}`)
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "skip_polling_checks") {
		t.Errorf("LoadConfig error = %v, want unknown field skip_polling_checks", err)
	}
}
