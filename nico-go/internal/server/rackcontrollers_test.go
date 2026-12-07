package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

func loadConfigText(t *testing.T, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestRackScaleControllerConfig(t *testing.T) {
	// Absent sections: Core's defaults.
	cfg, err := loadConfigText(t, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	sw, err := cfg.switchControllerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if sw.Controller != statecontroller.DefaultIterationConfig() || len(sw.SwitchMtlsServices) != 0 {
		t.Errorf("default switch config = %+v", sw)
	}
	if ps := cfg.powerShelfControllerConfig(); ps.Controller != statecontroller.DefaultIterationConfig() || ps.RackFirmwareReprovisioningEnabled {
		t.Errorf("default power shelf config = %+v", ps)
	}
	rack, site, err := cfg.rackControllerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if rack.Controller != statecontroller.DefaultIterationConfig() || site.RackValidationConfig.Enabled ||
		site.RackValidationConfig.RunInterval != 60*time.Second || len(site.RackProfiles) == 0 {
		t.Errorf("default rack config = %+v, validation %+v, %d profiles", rack, site.RackValidationConfig, len(site.RackProfiles))
	}

	cfg, err = loadConfigText(t, `{
		"switch_state_controller": {"controller": {"iteration_time": "7s", "max_concurrency": 3}, "switch_mtls_services": ["nvue_api"]},
		"power_shelf_state_controller": {"controller": {"iteration_time": "8s"}, "rack_firmware_reprovisioning_enabled": true},
		"rack_state_controller": {"controller": {"iteration_time": "9s"}, "nmx_cluster_switch_mtls_services": []},
		"rack_validation_config": {"enabled": true, "run_interval": "5s"},
		"rack_profiles": {}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	sw, err = cfg.switchControllerConfig()
	if err != nil || sw.Controller.IterationTime != 7*time.Second || sw.Controller.MaxConcurrency != 3 || len(sw.SwitchMtlsServices) != 1 {
		t.Errorf("switch config = %+v, %v", sw, err)
	}
	if ps := cfg.powerShelfControllerConfig(); ps.Controller.IterationTime != 8*time.Second || !ps.RackFirmwareReprovisioningEnabled {
		t.Errorf("power shelf config = %+v", ps)
	}
	rack, site, err = cfg.rackControllerConfig()
	if err != nil || rack.Controller.IterationTime != 9*time.Second || !site.RackValidationConfig.Enabled ||
		site.RackValidationConfig.RunInterval != 5*time.Second || len(site.RackProfiles) != 0 {
		t.Errorf("rack config = %+v, site %+v, %v", rack, site, err)
	}

	for text, want := range map[string]string{
		`{"switch_state_controller": {"bogus": 1}}`:                      `unknown field "bogus"`,
		`{"power_shelf_state_controller": {"controller": {"bogus": 1}}}`: `unknown field "bogus"`,
		`{"rack_state_controller": {"bogus": 1}}`:                        `unknown field "bogus"`,
	} {
		if _, err := loadConfigText(t, text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %s", text, err, want)
		}
	}
	cfg, err = loadConfigText(t, `{"switch_state_controller": {"switch_mtls_services": ["nope"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.switchControllerConfig(); err == nil || !strings.Contains(err.Error(), "unknown variant `nope`") {
		t.Errorf("error = %v", err)
	}
}
