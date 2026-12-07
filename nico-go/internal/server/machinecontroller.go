package server

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// StateControllerConfig is a `[<name>_state_controller.controller]` table:
// StateControllerConfig (crates/state-controller-common/src/config.rs:26).
type StateControllerConfig struct {
	IterationTime             *Duration `json:"iteration_time"`
	MaxObjectHandlingTime     *Duration `json:"max_object_handling_time"`
	MaxConcurrency            *int      `json:"max_concurrency"`
	ProcessorDispatchInterval *Duration `json:"processor_dispatch_interval"`
	ProcessorLogInterval      *Duration `json:"processor_log_interval"`
	MetricEmissionInterval    *Duration `json:"metric_emission_interval"`
	MetricHoldTime            *Duration `json:"metric_hold_time"`
}

// MachineStateControllerConfig is `[machine_state_controller]`:
// MachineStateControllerConfig
// (crates/machine-controller/src/config/controller.rs:42).
type MachineStateControllerConfig struct {
	Controller                       *StateControllerConfig `json:"controller"`
	SpdmAttesterSelectionTimeout     *Duration              `json:"spdm_attester_selection_timeout"`
	DpuWaitTime                      *Duration              `json:"dpu_wait_time"`
	PowerDownWait                    *Duration              `json:"power_down_wait"`
	FailureRetryTime                 *Duration              `json:"failure_retry_time"`
	DpuUpThreshold                   *Duration              `json:"dpu_up_threshold"`
	ScoutReportingTimeout            *Duration              `json:"scout_reporting_timeout"`
	WaitingForMeasurementsTimeout    *Duration              `json:"waiting_for_measurements_timeout"`
	UefiBootWait                     *Duration              `json:"uefi_boot_wait"`
	MaxBiosConfigRetries             *uint32                `json:"max_bios_config_retries"`
	FullLockdownRecoveryEnabled      bool                   `json:"full_lockdown_recovery_enabled"`
	InstanceRebootQueueEnabled       bool                   `json:"instance_reboot_queue_enabled"`
	PollingBiosSetupStuckThreshold   *Duration              `json:"polling_bios_setup_stuck_threshold"`
	BootInterfaceObservationInterval *Duration              `json:"boot_interface_observation_interval"`
}

// HostHealthConfig is `[host_health]`: HostHealthConfig
// (crates/api-model/src/machine/mod.rs:4068).
type HostHealthConfig struct {
	// HardwareHealthReports is "Disabled" (default), "MonitorOnly" or
	// "Enabled".
	HardwareHealthReports                           *string   `json:"hardware_health_reports"`
	DpuAgentVersionStalenessThreshold               *Duration `json:"dpu_agent_version_staleness_threshold"`
	PreventAllocationsOnStaleDpuAgentVersion        bool      `json:"prevent_allocations_on_stale_dpu_agent_version"`
	PreventAllocationsOnScoutHeartbeatTimeout       bool      `json:"prevent_allocations_on_scout_heartbeat_timeout"`
	SuppressExternalAlertingOnScoutHeartbeatTimeout *bool     `json:"suppress_external_alerting_on_scout_heartbeat_timeout"`
}

// PowerManagerOptionsConfig is `[power_manager_options]`: PowerManagerOptions
// (crates/machine-controller/src/config/power_manager.rs:27).
type PowerManagerOptionsConfig struct {
	Enabled                     bool      `json:"enabled"`
	NextTryDurationOnSuccess    *Duration `json:"next_try_duration_on_success"`
	NextTryDurationOnFailure    *Duration `json:"next_try_duration_on_failure"`
	WaitDurationUntilHostReboot *Duration `json:"wait_duration_until_host_reboot"`
}

// BomValidationConfig is `[bom_validation]`: BomValidationConfig
// (crates/machine-controller/src/config/bom_validation.rs:23).
type BomValidationConfig struct {
	Enabled                            bool      `json:"enabled"`
	IgnoreUnassignedMachines           bool      `json:"ignore_unassigned_machines"`
	AllowAllocationOnValidationFailure bool      `json:"allow_allocation_on_validation_failure"`
	FindMatchInterval                  *Duration `json:"find_match_interval"`
	AutoGenerateMissingSku             bool      `json:"auto_generate_missing_sku"`
	AutoGenerateMissingSkuInterval     *Duration `json:"auto_generate_missing_sku_interval"`
}

// DpfConfig is `[dpf]`: Core's DpfConfig (cfg/file.rs:2125) with its key
// names and defaults. The DPF initialization (internal/dpf) reads it.
type DpfConfig = dpf.InitDpfConfig

// EwethersConfig is `[ewethers_config]`; `enabled` and `astra_enabled` are
// read (CarbideConfig::is_ewethers_enabled, is_astra_enabled).
type EwethersConfig struct {
	Enabled      bool `json:"enabled"`
	AstraEnabled bool `json:"astra_enabled"`
}

// DpuConfig is `[dpu_config]`; only `dpu_enable_secure_boot` is read. The
// DPU firmware models are Core's defaults (`impl Default for DpuConfig`).
type DpuConfig struct {
	DpuEnableSecureBoot bool `json:"dpu_enable_secure_boot"`
	// The DPU NIC firmware update settings are read by the
	// MachineUpdateManager and by DPU reprovisioning, neither of which is
	// ported (config_scale.go scaleNotStarted). `num_of_vfs` is read by DPF
	// and by GetCloudInitInstructions.
	DpuNicFirmwareInitialUpdateEnabled     *bool    `json:"dpu_nic_firmware_initial_update_enabled"`
	DpuNicFirmwareReprovisionUpdateEnabled *bool    `json:"dpu_nic_firmware_reprovision_update_enabled"`
	DpuNicFirmwareUpdateVersions           []string `json:"dpu_nic_firmware_update_versions"`
	NumOfVfs                               *uint32  `json:"num_of_vfs"`
}

// machineControllerSiteConfig builds the machine state handler's site config:
// CarbideConfig::machine_state_handler_site_config
// (crates/api-core/src/cfg/file.rs:1572) and the values setup.rs:2345 passes
// to MachineStateHandlerBuilder. A key that is left out keeps Core's default.
//
// Not read: `selected_profile`, `bios_profiles`, `oem_manager_profiles`
// (the default Performance profile with no vendor tables), `[host_models]`
// and `[dpu_config.dpu_models]` (Core's default DPU firmware models, no host
// models).
func (c *Config) machineControllerSiteConfig() (machinecontroller.SiteConfig, error) {
	out := machinecontroller.DefaultSiteConfig()
	set := func(dst *time.Duration, src *Duration) {
		if src != nil {
			*dst = time.Duration(*src)
		}
	}
	if m := c.MachineStateController; m != nil {
		mc := &out.MachineStateController
		if cc := m.Controller; cc != nil {
			set(&mc.Controller.IterationTime, cc.IterationTime)
			set(&mc.Controller.MaxObjectHandlingTime, cc.MaxObjectHandlingTime)
			mc.Controller.MaxConcurrency = deref(cc.MaxConcurrency, mc.Controller.MaxConcurrency)
			set(&mc.Controller.ProcessorDispatchInterval, cc.ProcessorDispatchInterval)
			set(&mc.Controller.ProcessorLogInterval, cc.ProcessorLogInterval)
			set(&mc.Controller.MetricEmissionInterval, cc.MetricEmissionInterval)
			set(&mc.Controller.MetricHoldTime, cc.MetricHoldTime)
		}
		set(&mc.SpdmAttesterSelectionTimeout, m.SpdmAttesterSelectionTimeout)
		// deserialize_spdm_attester_selection_timeout (controller.rs:158)
		if mc.SpdmAttesterSelectionTimeout <= 0 || mc.SpdmAttesterSelectionTimeout > 3*time.Minute {
			return out, fmt.Errorf("machine_state_controller.spdm_attester_selection_timeout must be greater than 0s and at most 3m")
		}
		set(&mc.DpuWaitTime, m.DpuWaitTime)
		set(&mc.PowerDownWait, m.PowerDownWait)
		set(&mc.FailureRetryTime, m.FailureRetryTime)
		set(&mc.DpuUpThreshold, m.DpuUpThreshold)
		set(&mc.ScoutReportingTimeout, m.ScoutReportingTimeout)
		set(&mc.WaitingForMeasurementsTimeout, m.WaitingForMeasurementsTimeout)
		set(&mc.UefiBootWait, m.UefiBootWait)
		mc.MaxBiosConfigRetries = deref(m.MaxBiosConfigRetries, mc.MaxBiosConfigRetries)
		mc.FullLockdownRecoveryEnabled = m.FullLockdownRecoveryEnabled
		mc.InstanceRebootQueueEnabled = m.InstanceRebootQueueEnabled
		set(&mc.PollingBiosSetupStuckThreshold, m.PollingBiosSetupStuckThreshold)
		set(&mc.BootInterfaceObservationInterval, m.BootInterfaceObservationInterval)
		// deserialize_positive_duration_chrono
		if mc.BootInterfaceObservationInterval <= 0 {
			return out, fmt.Errorf("machine_state_controller.boot_interface_observation_interval must be positive")
		}
	}
	out.SLA = machinemodel.NewMachineSlaConfig(out.MachineStateController.FailureRetryTime)

	if h := c.HostHealth; h != nil {
		if h.HardwareHealthReports != nil {
			switch *h.HardwareHealthReports {
			case "Disabled":
				out.HostHealth.HardwareHealthReports = machinemodel.HardwareHealthReportsDisabled
			case "MonitorOnly":
				out.HostHealth.HardwareHealthReports = machinemodel.HardwareHealthReportsMonitorOnly
			case "Enabled":
				out.HostHealth.HardwareHealthReports = machinemodel.HardwareHealthReportsEnabled
			default:
				return out, fmt.Errorf("host_health.hardware_health_reports: unknown variant %q, expected one of `Disabled`, `MonitorOnly`, `Enabled`", *h.HardwareHealthReports)
			}
		}
		set(&out.HostHealth.DpuAgentVersionStalenessThreshold, h.DpuAgentVersionStalenessThreshold)
		out.HostHealth.PreventAllocationsOnStaleDpuAgentVersion = h.PreventAllocationsOnStaleDpuAgentVersion
		out.HostHealth.PreventAllocationsOnScoutHeartbeatTimeout = h.PreventAllocationsOnScoutHeartbeatTimeout
		out.HostHealth.SuppressExternalAlertingOnScoutHeartbeatTimeout = deref(h.SuppressExternalAlertingOnScoutHeartbeatTimeout,
			out.HostHealth.SuppressExternalAlertingOnScoutHeartbeatTimeout)
	}

	out.DpfEnabled = c.dpfEnabled()
	if c.Dpf != nil {
		out.Ready.DpuServiceSyncEnabled = deref(c.Dpf.DpuServiceSyncEnabled, out.Ready.DpuServiceSyncEnabled)
	}
	families, err := c.rackProfileProductFamilies()
	if err != nil {
		return out, err
	}
	out.RackProfileProductFamilies = families
	out.SpdmEnabled = c.Spdm != nil && c.Spdm.Enabled
	if e := c.EwethersConfig; e != nil {
		out.Dpu.EwethersEnabled = e.Enabled
		out.AstraEnabled = e.AstraEnabled
	}
	out.DpuEnableSecureBoot = c.DpuConfig != nil && c.DpuConfig.DpuEnableSecureBoot
	out.AttestationEnabled = c.AttestationEnabled

	// default_power_options (power_manager.rs:60)
	out.PowerOptions = machinecontroller.PowerOptionConfig{
		NextTryDurationOnSuccess:    5 * time.Minute,
		NextTryDurationOnFailure:    2 * time.Minute,
		WaitDurationUntilHostReboot: 15 * time.Minute,
	}
	if p := c.PowerManagerOptions; p != nil {
		out.PowerOptions.Enabled = p.Enabled
		set(&out.PowerOptions.NextTryDurationOnSuccess, p.NextTryDurationOnSuccess)
		set(&out.PowerOptions.NextTryDurationOnFailure, p.NextTryDurationOnFailure)
		set(&out.PowerOptions.WaitDurationUntilHostReboot, p.WaitDurationUntilHostReboot)
	}

	// `bom_validation` is `#[serde(default)]` on a `#[derive(Default)]`
	// struct: without the section both intervals are zero; with it, a key
	// that is left out is default_bom_validation_interval (300 s).
	out.Validation.BomValidation = machinecontroller.BomValidationConfig{}
	if b := c.BomValidation; b != nil {
		out.Validation.BomValidation = machinecontroller.BomValidationConfig{
			Enabled:                            b.Enabled,
			IgnoreUnassignedMachines:           b.IgnoreUnassignedMachines,
			AllowAllocationOnValidationFailure: b.AllowAllocationOnValidationFailure,
			FindMatchInterval:                  time.Duration(deref(b.FindMatchInterval, Duration(300*time.Second))),
			AutoGenerateMissingSku:             b.AutoGenerateMissingSku,
			AutoGenerateMissingSkuInterval:     time.Duration(deref(b.AutoGenerateMissingSkuInterval, Duration(300*time.Second))),
		}
	}
	out.Ready.BomValidation = machinecontroller.ReadyBomValidationConfig{
		Enabled:                            out.Validation.BomValidation.Enabled,
		IgnoreUnassignedMachines:           out.Validation.BomValidation.IgnoreUnassignedMachines,
		AllowAllocationOnValidationFailure: out.Validation.BomValidation.AllowAllocationOnValidationFailure,
		FindMatchInterval:                  out.Validation.BomValidation.FindMatchInterval,
	}
	if m := c.MachineValidation; m != nil {
		v := &out.Validation.MachineValidation
		v.Enabled = m.Enabled
		set(&v.RunInterval, m.RunInterval)
		set(&v.StaleRunTimeout, m.StaleRunTimeout)
	}
	out.Ready.BmcRotationEnabled = c.BmcRotationEnabled
	out.Ready.UefiRotationEnabled = c.UefiRotationEnabled
	out.Ready.NicLockdownIkmRotationEnabled = c.NicLockdownIkmRotation
	return out, nil
}

// newProcessorID is the machine state controller's processor id: unique per
// process, as Core's is per pod.
func newProcessorID() string {
	host, err := os.Hostname()
	if err != nil {
		host = "nico-go"
	}
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(suffix[:]))
}
