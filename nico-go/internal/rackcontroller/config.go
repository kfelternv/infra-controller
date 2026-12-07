// Package rackcontroller ports NICo Core's rack state controller
// (crates/rack-controller): the state handler that drives a rack from
// Created through Discovering, Maintenance and Validating to Ready.
//
// The backends Core reaches through RMS and the component manager are not
// ported. They are optional in Core (None when the site has no `[rms]`
// api_url and no `[component_manager]` section); the None branches are
// ported as Core has them. A branch that needs a backend, or anything else
// that is not ported, returns a state handler error that names the Rust
// function (see notPorted), so the rack visibly stops there. Nothing is
// skipped silently.
package rackcontroller

import (
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Config is RackStateControllerConfig (crates/api-core/src/cfg/file.rs:4343),
// the `[rack_state_controller]` section of Core's site config.
type Config struct {
	// Controller is `[rack_state_controller.controller]`
	// (StateControllerConfig, crates/state-controller-common/src/config.rs:26).
	Controller statecontroller.IterationConfig
	// NmxClusterSwitchMtlsServices is `nmx_cluster_switch_mtls_services`:
	// deprecated and ignored by Core; kept so the key is accepted.
	NmxClusterSwitchMtlsServices []string
}

// DefaultConfig is `impl Default for RackStateControllerConfig`: the default
// StateControllerConfig and no services.
func DefaultConfig() Config {
	return Config{Controller: statecontroller.DefaultIterationConfig()}
}

// RackValidationConfig is crates/rack-controller/src/config.rs:41, the
// `[rack_validation_config]` section.
type RackValidationConfig struct {
	// Enabled defaults to false: a rack skips Validating and goes to Ready.
	Enabled bool
	// RunInterval defaults to 60 seconds. The state handler does not read it.
	RunInterval time.Duration
}

// DefaultRackValidationConfig is serde's default for an absent section.
func DefaultRackValidationConfig() RackValidationConfig {
	return RackValidationConfig{Enabled: false, RunInterval: 60 * time.Second}
}

// RmsConfig is crates/rack-controller/src/config.rs:62, the `[rms]`
// section. Core builds an RMS client only when APIURL is set and not empty
// (crates/api-core/src/setup.rs:397).
type RmsConfig struct {
	APIURL     *string
	RootCAPath *string
	ClientCert *string
	ClientKey  *string
	// EnforceTLS defaults to true.
	EnforceTLS bool
	// ScaleUpFabricManagerAPIVersion is "v1" or "v2"; the default is "v2".
	ScaleUpFabricManagerAPIVersion string
}

// DefaultRmsConfig is serde's default for an absent `[rms]` section.
func DefaultRmsConfig() RmsConfig {
	return RmsConfig{EnforceTLS: true, ScaleUpFabricManagerAPIVersion: "v2"}
}

// SiteConfig is RackConfig (crates/rack-controller/src/config.rs:34): the
// parts of the site config the rack state handler reads.
type SiteConfig struct {
	Rms                  RmsConfig
	RackValidationConfig RackValidationConfig
	// RackProfiles is `[rack_profiles]`, keyed by profile id.
	RackProfiles RackProfileConfig
}

// DefaultSiteConfig is a site without `[rms]`, with rack validation disabled
// and with no rack profiles (Core's defaults for the three sections).
func DefaultSiteConfig() SiteConfig {
	return SiteConfig{
		Rms:                  DefaultRmsConfig(),
		RackValidationConfig: DefaultRackValidationConfig(),
		RackProfiles:         RackProfileConfig{},
	}
}
