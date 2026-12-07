package server

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/powershelfcontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/rackcontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/switchcontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/worklock"
)

// The switch, power shelf and rack state controllers (setup.rs:2564-2688).
// Core starts all three unconditionally; so does this server.
//
// Core's component manager and RMS client (`[component_manager]`, `[rms]`)
// are built in componentmanager.go, which says who gets them: the switch
// and rack controllers do, the power shelf controller runs in the position
// of a Core without them (None).

// SwitchStateControllerConfig is `[switch_state_controller]`:
// SwitchStateControllerConfig (crates/api-core/src/cfg/file.rs:4359).
type SwitchStateControllerConfig struct {
	Controller *StateControllerConfig `json:"controller"`
	// SwitchMtlsServices is `switch_mtls_services`; empty means all.
	SwitchMtlsServices []string `json:"switch_mtls_services"`
}

// PowerShelfStateControllerConfig is `[power_shelf_state_controller]`:
// PowerShelfStateControllerConfig (cfg/file.rs:4309).
type PowerShelfStateControllerConfig struct {
	Controller                        *StateControllerConfig `json:"controller"`
	RackFirmwareReprovisioningEnabled bool                   `json:"rack_firmware_reprovisioning_enabled"`
}

// RackStateControllerConfig is `[rack_state_controller]`:
// RackStateControllerConfig (cfg/file.rs:4343).
type RackStateControllerConfig struct {
	Controller *StateControllerConfig `json:"controller"`
	// NmxClusterSwitchMtlsServices is deprecated and ignored by Core.
	NmxClusterSwitchMtlsServices []string `json:"nmx_cluster_switch_mtls_services"`
}

// RackValidationConfig is `[rack_validation_config]`
// (crates/rack-controller/src/config.rs:41).
type RackValidationConfig struct {
	Enabled     bool      `json:"enabled"`
	RunInterval *Duration `json:"run_interval"`
}

// iterationConfig applies a `[<name>_state_controller.controller]` table to
// Core's defaults (StateControllerConfig::default).
func (c *StateControllerConfig) iterationConfig() statecontroller.IterationConfig {
	out := statecontroller.DefaultIterationConfig()
	if c == nil {
		return out
	}
	set := func(dst *time.Duration, src *Duration) {
		if src != nil {
			*dst = time.Duration(*src)
		}
	}
	set(&out.IterationTime, c.IterationTime)
	set(&out.MaxObjectHandlingTime, c.MaxObjectHandlingTime)
	out.MaxConcurrency = deref(c.MaxConcurrency, out.MaxConcurrency)
	set(&out.ProcessorDispatchInterval, c.ProcessorDispatchInterval)
	set(&out.ProcessorLogInterval, c.ProcessorLogInterval)
	set(&out.MetricEmissionInterval, c.MetricEmissionInterval)
	set(&out.MetricHoldTime, c.MetricHoldTime)
	return out
}

func (c *Config) switchControllerConfig() (switchcontroller.Config, error) {
	out := switchcontroller.DefaultConfig()
	if s := c.SwitchStateController; s != nil {
		out.Controller = s.Controller.iterationConfig()
		for _, name := range s.SwitchMtlsServices {
			service, err := componentmanager.ParseSwitchMtlsService(name)
			if err != nil {
				return out, fmt.Errorf("switch_state_controller.switch_mtls_services: %w", err)
			}
			out.SwitchMtlsServices = append(out.SwitchMtlsServices, service)
		}
	}
	return out, nil
}

func (c *Config) powerShelfControllerConfig() powershelfcontroller.Config {
	out := powershelfcontroller.DefaultConfig()
	if s := c.PowerShelfStateController; s != nil {
		out.Controller = s.Controller.iterationConfig()
		out.RackFirmwareReprovisioningEnabled = s.RackFirmwareReprovisioningEnabled
	}
	return out
}

func (c *Config) rackControllerConfig() (rackcontroller.Config, rackcontroller.SiteConfig, error) {
	config := rackcontroller.DefaultConfig()
	if s := c.RackStateController; s != nil {
		config.Controller = s.Controller.iterationConfig()
		config.NmxClusterSwitchMtlsServices = s.NmxClusterSwitchMtlsServices
	}
	site := rackcontroller.DefaultSiteConfig()
	if v := c.RackValidationConfig; v != nil {
		site.RackValidationConfig.Enabled = v.Enabled
		if v.RunInterval != nil {
			site.RackValidationConfig.RunInterval = time.Duration(*v.RunInterval)
		}
	}
	// `[rms]` (crates/rack-controller/src/config.rs:62).
	apiVersion, err := c.scaleUpFabricManagerAPIVersion()
	if err != nil {
		return config, site, err
	}
	site.Rms.ScaleUpFabricManagerAPIVersion = apiVersion
	if r := c.Rms; r != nil {
		site.Rms.APIURL = r.APIURL
		site.Rms.RootCAPath = r.RootCaPath
		site.Rms.ClientCert = r.ClientCert
		site.Rms.ClientKey = r.ClientKey
		site.Rms.EnforceTLS = deref(r.EnforceTLS, true)
	}
	// `[rack_profiles]`: absent means the profiles of the shipped helm
	// config, as for the rest of this server (Config.rackProfiles).
	if c.RackProfiles == nil {
		site.RackProfiles = rackcontroller.DefaultRackProfiles()
	} else {
		profiles, err := rackcontroller.ParseRackProfiles(c.RackProfiles)
		if err != nil {
			return config, site, fmt.Errorf("rack_profiles: %w", err)
		}
		site.RackProfiles = profiles
	}
	return config, site, nil
}

// rackScaleControllers are the running switch, power shelf and rack state
// controllers.
type rackScaleControllers []*statecontroller.Running

// Wait waits for the controllers to stop.
func (r rackScaleControllers) Wait() {
	for _, running := range r {
		running.Wait()
	}
}

// startRackScaleControllers starts the power shelf, rack and switch state
// controllers in Core's order (setup.rs:2564, 2600, 2654).
func startRackScaleControllers(ctx context.Context, cfg *Config, pool *sql.DB, locks *worklock.Handle,
	credentials secrets.CredentialManager, bmc *bmcexplorer.ActionsPool, meter *statecontroller.Meter,
	componentManager componentManagerResources) (rackScaleControllers, error) {
	switchConfig, err := cfg.switchControllerConfig()
	if err != nil {
		return nil, err
	}
	rackConfig, rackSite, err := cfg.rackControllerConfig()
	if err != nil {
		return nil, err
	}
	var out rackScaleControllers

	powerShelves, err := powershelfcontroller.Start(ctx, powershelfcontroller.Options{
		Pool:        pool,
		Locks:       locks,
		ProcessorID: newProcessorID(),
		Services: powershelfcontroller.Services{
			// ComponentManager nil: Core's None.
			Credentials:        credentials,
			BMC:                bmc,
			BmcRotationEnabled: cfg.BmcRotationEnabled,
		},
		Config: cfg.powerShelfControllerConfig(),
		Meter:  meter,
	})
	if err != nil {
		return out, fmt.Errorf("power shelf state controller: %w", err)
	}
	out = append(out, powerShelves)

	racks, err := rackcontroller.Start(ctx, rackcontroller.Options{
		Pool:        pool,
		Locks:       locks,
		ProcessorID: newProcessorID(),
		Services:    componentManager.rackServices(credentials, switchConfig.SwitchMtlsServices),
		Config:      rackConfig,
		Site:        rackSite,
		Meter:       meter,
	})
	if err != nil {
		return out, fmt.Errorf("rack state controller: %w", err)
	}
	out = append(out, racks)

	switches, err := switchcontroller.Start(ctx, switchcontroller.Options{
		Pool:        pool,
		Locks:       locks,
		ProcessorID: newProcessorID(),
		Services: switchcontroller.Services{
			// nil is Core's None (componentmanager.go).
			ComponentManager:   componentManager.switchManager(),
			Credentials:        credentials,
			BmcRotationEnabled: cfg.BmcRotationEnabled,
		},
		Config: switchConfig,
		Meter:  meter,
	})
	if err != nil {
		return out, fmt.Errorf("switch state controller: %w", err)
	}
	out = append(out, switches)
	return out, nil
}
