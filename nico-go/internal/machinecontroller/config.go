// Package machinecontroller ports NICo Core's machine state controller
// (crates/machine-controller): the state handler that drives a managed host
// from machine creation to Ready.
//
// A state or branch that is not ported returns a state handler error that
// names it (see notPorted), so the host visibly stops there. Nothing is
// skipped silently.
package machinecontroller

import (
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// Config is MachineStateControllerConfig (config/controller.rs:42), the
// `[machine_state_controller]` section of Core's site config.
type Config struct {
	// Controller is `[machine_state_controller.controller]`.
	Controller statecontroller.IterationConfig

	SpdmAttesterSelectionTimeout time.Duration
	// DpuWaitTime: how long to wait for a DPU to go down after a host
	// lockdown change.
	DpuWaitTime time.Duration
	// PowerDownWait: how long a power-off has to settle before power-on.
	PowerDownWait time.Duration
	// FailureRetryTime: the period between reboot retries.
	FailureRetryTime time.Duration
	// DpuUpThreshold: a DPU that has not reported for longer is unhealthy.
	DpuUpThreshold                   time.Duration
	ScoutReportingTimeout            time.Duration
	WaitingForMeasurementsTimeout    time.Duration
	UefiBootWait                     time.Duration
	MaxBiosConfigRetries             uint32
	FullLockdownRecoveryEnabled      bool
	InstanceRebootQueueEnabled       bool
	PollingBiosSetupStuckThreshold   time.Duration
	BootInterfaceObservationInterval time.Duration
}

// DefaultConfig is `impl Default for MachineStateControllerConfig`
// (config/controller.rs:205-270).
func DefaultConfig() Config {
	return Config{
		Controller:                       statecontroller.DefaultIterationConfig(),
		SpdmAttesterSelectionTimeout:     30 * time.Second,
		DpuWaitTime:                      5 * time.Minute,
		PowerDownWait:                    2 * time.Minute,
		FailureRetryTime:                 90 * time.Minute,
		DpuUpThreshold:                   5 * time.Minute,
		ScoutReportingTimeout:            5 * time.Minute,
		WaitingForMeasurementsTimeout:    4 * time.Hour,
		UefiBootWait:                     5 * time.Minute,
		MaxBiosConfigRetries:             3,
		FullLockdownRecoveryEnabled:      false,
		InstanceRebootQueueEnabled:       false,
		PollingBiosSetupStuckThreshold:   15 * time.Minute,
		BootInterfaceObservationInterval: 10 * time.Minute,
	}
}

// ReachabilityParams is handler.rs:257. Core copies these six durations out
// of MachineStateControllerConfig when it builds the handler.
type ReachabilityParams struct {
	DpuWaitTime                   time.Duration
	PowerDownWait                 time.Duration
	FailureRetryTime              time.Duration
	ScoutReportingTimeout         time.Duration
	WaitingForMeasurementsTimeout time.Duration
	UefiBootWait                  time.Duration
}

// Reachability returns the reachability parameters of the config.
func (c Config) Reachability() ReachabilityParams {
	return ReachabilityParams{
		DpuWaitTime:                   c.DpuWaitTime,
		PowerDownWait:                 c.PowerDownWait,
		FailureRetryTime:              c.FailureRetryTime,
		ScoutReportingTimeout:         c.ScoutReportingTimeout,
		WaitingForMeasurementsTimeout: c.WaitingForMeasurementsTimeout,
		UefiBootWait:                  c.UefiBootWait,
	}
}

// PowerOptionConfig is handler.rs:277 (from `[power_manager_options]`,
// config/power_manager.rs; disabled by default).
type PowerOptionConfig struct {
	Enabled                     bool
	NextTryDurationOnSuccess    time.Duration
	NextTryDurationOnFailure    time.Duration
	WaitDurationUntilHostReboot time.Duration
}

// SiteConfig is what the handler reads of Core's site configuration:
// MachineStateHandlerSiteConfig (config/mod.rs:36) plus the values Core
// passes to MachineStateHandlerBuilder (handler.rs:309).
//
// The per-area structs (Dpu, Host, Validation, Ready) are declared next to
// the states that use them.
type SiteConfig struct {
	MachineStateController Config
	// HostHealth is `[host_health]`, used to derive a snapshot's aggregate
	// health.
	HostHealth machinemodel.HostHealthConfig
	// SLA is the machine SLA config Core builds from failure_retry_time.
	SLA machinemodel.MachineSlaConfig

	// DpfEnabled is `[dpf] enabled`.
	DpfEnabled bool
	// RackProfileProductFamilies is the `product_family` of every
	// `[rack_profiles.<ID>]` that sets one, by profile id. The DPF
	// deployment selection reads it (dpf/deployment.rs host_product_family).
	RackProfileProductFamilies map[string]string
	// SpdmEnabled is the site's `spdm_enabled`.
	SpdmEnabled bool
	// AstraEnabled is the site-wide enable for the Astra NIC path.
	AstraEnabled bool
	// DpuEnableSecureBoot is `dpu_enable_secure_boot`.
	DpuEnableSecureBoot bool
	// AttestationEnabled is `attestation_enabled`.
	AttestationEnabled bool
	// PowerOptions is `[power_manager_options]`.
	PowerOptions PowerOptionConfig

	Dpu        DpuConfig
	Host       HostConfig
	Validation ValidationConfig
	Ready      ReadyConfig
}

// DefaultSiteConfig returns the values Core uses when the site config file
// sets none of them.
func DefaultSiteConfig() SiteConfig {
	cfg := DefaultConfig()
	return SiteConfig{
		MachineStateController: cfg,
		HostHealth:             machinemodel.DefaultHostHealthConfig(),
		SLA:                    machinemodel.NewMachineSlaConfig(cfg.FailureRetryTime),
		Dpu:                    defaultDpuConfig(),
		Host:                   defaultHostConfig(),
		Validation:             defaultValidationConfig(),
		Ready:                  defaultReadyConfig(),
	}
}
