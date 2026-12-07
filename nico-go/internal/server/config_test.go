package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
