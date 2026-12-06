package siteexplorer

import (
	"sync"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
)

// PairingBlockerReason is Rust's `PairingBlockerReason`; the value is the
// metric label.
type PairingBlockerReason string

const (
	BlockerManualPowerCycleRequired PairingBlockerReason = "manual_power_cycle_required"
	BlockerVikingCpldVersionIssue   PairingBlockerReason = "viking_cpld_version_issue"
	BlockerDpuNicModeUnknown        PairingBlockerReason = "dpu_nic_mode_unknown"
	BlockerDpuPf0MacMissing         PairingBlockerReason = "dpu_pf0_mac_missing"
	BlockerHostSystemReportMissing  PairingBlockerReason = "host_system_report_missing"
	BlockerBootInterfaceMacMismatch PairingBlockerReason = "boot_interface_mac_mismatch"
	BlockerNoDpuReportedByHost      PairingBlockerReason = "no_dpu_reported_by_host"
)

// DpuMigrationSignal is Rust's `DpuMigrationSignal`; the value is the metric
// label.
type DpuMigrationSignal string

const (
	SignalModeMismatchFound       DpuMigrationSignal = "mode_mismatch_found"
	SignalSetNicModeIssued        DpuMigrationSignal = "set_nic_mode_issued"
	SignalResetRequested          DpuMigrationSignal = "reset_requested"
	SignalRegisteredZeroDpuForNic DpuMigrationSignal = "registered_zero_dpu_for_nic_mode"
)

// ExpectationAndType is the `(MachineExpectation, MachineType)` map key.
type ExpectationAndType struct {
	Expectation explorermodel.MachineExpectation
	MachineType explorermodel.MachineType
}

// SkuAndDeviceType is the `(sku_id, device_type)` map key.
type SkuAndDeviceType struct {
	SkuID      string
	DeviceType string
}

// NamedDuration is one `(&'static str, Duration)` latency sample.
type NamedDuration struct {
	Name     string
	Duration time.Duration
}

// RackHostFill is Rust's `RackHostFill`: racks with expected hosts before
// the last create_machines phase.
type RackHostFill struct {
	Expected           int
	AllHostsIngested   int
	CompletableThisRun int
}

// Metrics is Rust's `SiteExplorationMetrics`: what one iteration recorded.
// The MachineCreator hook fills the fields of the steps it implements.
type Metrics struct {
	RecordingStartedAt                                             time.Time
	EndpointExplorations                                           int
	EndpointExplorationsSuccess                                    int
	EndpointExplorationsFailuresByType                             map[string]int
	EndpointExplorationsFailuresOverallCount                       map[string]int
	EndpointExplorationsPreingestionsIncompleteOverallCount        map[ExpectationAndType]int
	EndpointExplorationsExpectedSerialNumberMismatchesOverallCount map[explorermodel.MachineType]int
	EndpointExplorationsMachinesExploredOverallCount               map[ExpectationAndType]int
	EndpointExplorationsIdentifiedManagedHostsOverallCount         map[explorermodel.MachineExpectation]int
	EndpointExplorationsExpectedMachinesMissingOverallCount        int
	EndpointExplorationDuration                                    []time.Duration
	EndpointExplorationStepLatency                                 []NamedDuration
	SiteExplorerPhaseLatency                                       []NamedDuration
	UpdateExploredEndpointsCounts                                  map[string]int
	RackHostFill                                                   *RackHostFill
	ExplorationIdentifiedManagedHosts                              int
	CreatedMachines                                                int
	CreateMachinesLatency                                          *time.Duration
	CreatedPowerShelvesCount                                       int
	CreatedSwitchesCount                                           int
	CreatePowerShelvesLatency                                      *time.Duration
	CreateSwitchesLatency                                          *time.Duration
	BmcResetCount                                                  int
	BmcRebootCount                                                 int
	EndpointExplorationsExpectedPowerShelvesMissingOverallCount    int
	ExpectedMachinesSkuCount                                       map[SkuAndDeviceType]int
	HostDpuPairingBlockers                                         map[string]int
	RunFailureCategory                                             *string
	DpuMigrationSignals                                            map[string]int
}

// NewMetrics is `SiteExplorationMetrics::new`.
func NewMetrics() *Metrics {
	return &Metrics{
		RecordingStartedAt:                                             time.Now(),
		EndpointExplorationsFailuresByType:                             map[string]int{},
		EndpointExplorationsFailuresOverallCount:                       map[string]int{},
		EndpointExplorationsPreingestionsIncompleteOverallCount:        map[ExpectationAndType]int{},
		EndpointExplorationsExpectedSerialNumberMismatchesOverallCount: map[explorermodel.MachineType]int{},
		EndpointExplorationsMachinesExploredOverallCount:               map[ExpectationAndType]int{},
		EndpointExplorationsIdentifiedManagedHostsOverallCount:         map[explorermodel.MachineExpectation]int{},
		UpdateExploredEndpointsCounts:                                  map[string]int{},
		ExpectedMachinesSkuCount:                                       map[SkuAndDeviceType]int{},
		HostDpuPairingBlockers:                                         map[string]int{},
		DpuMigrationSignals:                                            map[string]int{},
	}
}

// IncrementExpectedMachinesSkuCount is `increment_expected_machines_sku_count`.
func (m *Metrics) IncrementExpectedMachinesSkuCount(skuID, deviceType *string) {
	key := SkuAndDeviceType{SkuID: "unknown", DeviceType: "unknown"}
	if skuID != nil {
		key.SkuID = *skuID
	}
	if deviceType != nil {
		key.DeviceType = *deviceType
	}
	m.ExpectedMachinesSkuCount[key]++
}

// IncrementHostDpuPairingBlocker is `increment_host_dpu_pairing_blocker`.
func (m *Metrics) IncrementHostDpuPairingBlocker(reason PairingBlockerReason) {
	m.HostDpuPairingBlockers[string(reason)]++
}

// IncrementDpuMigrationSignal is `increment_dpu_migration_signal`.
func (m *Metrics) IncrementDpuMigrationSignal(signal DpuMigrationSignal) {
	m.DpuMigrationSignals[string(signal)]++
}

// RecordPhaseLatency is `record_phase_latency`.
func (m *Metrics) RecordPhaseLatency(phase string, d time.Duration) {
	m.SiteExplorerPhaseLatency = append(m.SiteExplorerPhaseLatency, NamedDuration{Name: phase, Duration: d})
}

// RecordEndpointExplorationStepLatency is
// `record_endpoint_exploration_step_latency`.
func (m *Metrics) RecordEndpointExplorationStepLatency(step string, d time.Duration) {
	m.EndpointExplorationStepLatency = append(m.EndpointExplorationStepLatency, NamedDuration{Name: step, Duration: d})
}

// RecordUpdateExploredEndpointsCount is
// `record_update_explored_endpoints_count`.
func (m *Metrics) RecordUpdateExploredEndpointsCount(kind string, count int) {
	m.UpdateExploredEndpointsCounts[kind] = count
}

func (m *Metrics) failedExplorations() int {
	total := 0
	for _, n := range m.EndpointExplorationsFailuresByType {
		total += n
	}
	return total
}

// metricsHoldMargin is METRICS_HOLD_MARGIN.
const metricsHoldMargin = 60 * time.Second

// metricsHoldPeriod is `metrics_hold_period`: how long the gauges keep
// showing an iteration that took iterationDuration.
func metricsHoldPeriod(runInterval, iterationDuration time.Duration) time.Duration {
	return max(runInterval, iterationDuration+iterationDuration/4) + metricsHoldMargin
}

// metricHolder is Rust's `MetricHolder`: the instruments, and the last
// iteration's metrics for the gauges that are read on demand. The metrics
// stop being reported once their hold period has passed
// (`SharedMetricsHolder::with_hold_period` and `update_held_for`).
type metricHolder struct {
	runInterval time.Duration

	mu         sync.Mutex
	last       *Metrics
	finishedAt time.Time
	holdPeriod time.Duration

	endpointExplorationDuration    *statecontroller.Histogram
	endpointExplorationStepLatency *statecontroller.Histogram
	phaseLatency                   *statecontroller.Histogram
	createMachinesLatency          *statecontroller.Histogram
	createPowerShelvesLatency      *statecontroller.Histogram
	createSwitchesLatency          *statecontroller.Histogram
	iterationLatency               *statecontroller.Histogram
	bmcResetAttempts               *statecontroller.Counter
	bmcResetPersistenceFailures    *statecontroller.Counter
	dpfExplorationsDeferred        *statecontroller.Counter
	attesterSets                   *statecontroller.Counter
}

// ifAvailable is `SharedMetricsHolder::if_available`.
func (h *metricHolder) ifAvailable(f func(m *Metrics)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last == nil || time.Since(h.finishedAt) > h.holdPeriod {
		return
	}
	f(h.last)
}

// updateMetrics is `MetricHolder::update_metrics`: emits the latency samples
// and keeps the rest until the next iteration replaces it.
func (h *metricHolder) updateMetrics(m *Metrics) {
	ms := func(d time.Duration) float64 { return d.Seconds() * 1000.0 }
	if m.CreateMachinesLatency != nil {
		h.createMachinesLatency.Record(ms(*m.CreateMachinesLatency))
	}
	if m.CreatePowerShelvesLatency != nil {
		h.createPowerShelvesLatency.Record(m.CreatePowerShelvesLatency.Seconds())
	}
	if m.CreateSwitchesLatency != nil {
		h.createSwitchesLatency.Record(m.CreateSwitchesLatency.Seconds())
	}
	for _, d := range m.EndpointExplorationDuration {
		h.endpointExplorationDuration.Record(ms(d))
	}
	for _, s := range m.EndpointExplorationStepLatency {
		h.endpointExplorationStepLatency.Record(ms(s.Duration), statecontroller.KV("step", s.Name))
	}
	for _, p := range m.SiteExplorerPhaseLatency {
		h.phaseLatency.Record(ms(p.Duration), statecontroller.KV("phase", p.Name))
	}
	m.EndpointExplorationDuration = nil
	m.EndpointExplorationStepLatency = nil
	m.SiteExplorerPhaseLatency = nil

	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = m
	h.finishedAt = time.Now()
	h.holdPeriod = metricsHoldPeriod(h.runInterval, time.Since(m.RecordingStartedAt))
}

// newMetricHolder is `MetricHolder::new` with `SiteExplorerInstruments::new`.
// The histogram bucket boundaries Rust configures are not set: the Meter
// has no boundary option.
func newMetricHolder(meter *statecontroller.Meter, config *Config) *metricHolder {
	h := &metricHolder{
		runInterval: config.RunInterval,
		holdPeriod:  metricsHoldPeriod(config.RunInterval, 0),
	}
	kv := statecontroller.KV
	gauge := func(name, description string, observe func(m *Metrics, o statecontroller.Observer)) {
		meter.ObservableGauge(name, description, func(o statecontroller.Observer) {
			h.ifAvailable(func(m *Metrics) { observe(m, o) })
		})
	}

	gauge("carbide_endpoint_explorations_count", "Number of attempted endpoint explorations",
		func(m *Metrics, o statecontroller.Observer) { o(uint64(m.EndpointExplorations)) })
	gauge("carbide_site_explorer_last_run_status", "The status of the latest Site Explorer run",
		func(m *Metrics, o statecontroller.Observer) {
			status, category := "success", "none"
			if m.RunFailureCategory != nil {
				status, category = "failed", *m.RunFailureCategory
			}
			o(1, kv("status", status), kv("failure_category", category))
		})
	gauge("carbide_endpoint_exploration_success_count", "Number of successful endpoint explorations",
		func(m *Metrics, o statecontroller.Observer) { o(uint64(m.EndpointExplorationsSuccess)) })
	gauge("carbide_endpoint_exploration_failures_count", "Number of failed endpoint explorations, by error",
		func(m *Metrics, o statecontroller.Observer) {
			for failure, count := range m.EndpointExplorationsFailuresByType {
				o(uint64(count), kv("failure", failure))
			}
		})
	gauge("carbide_endpoint_exploration_failures_overall_count", "Number of failed endpoint explorations, by error",
		func(m *Metrics, o statecontroller.Observer) {
			for failure, count := range m.EndpointExplorationsFailuresOverallCount {
				o(uint64(count), kv("failure", failure))
			}
		})
	gauge("carbide_endpoint_exploration_preingestions_incomplete_overall_count",
		"Number of machines in a preingestion state by expectation and machine type",
		func(m *Metrics, o statecontroller.Observer) {
			for key, count := range m.EndpointExplorationsPreingestionsIncompleteOverallCount {
				o(uint64(count), kv("expectation", key.Expectation.String()), kv("machine_type", key.MachineType.MetricsValue()))
			}
		})
	gauge("carbide_endpoint_exploration_expected_serial_number_mismatches_overall_count",
		"Number of found expected machines by machine type where the observed and expected serial numbers do not match",
		func(m *Metrics, o statecontroller.Observer) {
			for machineType, count := range m.EndpointExplorationsExpectedSerialNumberMismatchesOverallCount {
				o(uint64(count), kv("machine_type", machineType.MetricsValue()))
			}
		})
	gauge("carbide_endpoint_exploration_machines_explored_overall_count",
		"Number of BMC endpoint records, by expectation and machine type",
		func(m *Metrics, o statecontroller.Observer) {
			for key, count := range m.EndpointExplorationsMachinesExploredOverallCount {
				o(uint64(count), kv("expectation", key.Expectation.String()), kv("machine_type", key.MachineType.MetricsValue()))
			}
		})
	gauge("carbide_endpoint_exploration_identified_managed_hosts_overall_count",
		"Number of managed hosts identified by expectation",
		func(m *Metrics, o statecontroller.Observer) {
			for expectation, count := range m.EndpointExplorationsIdentifiedManagedHostsOverallCount {
				o(uint64(count), kv("expectation", expectation.String()))
			}
		})
	gauge("carbide_endpoint_exploration_expected_machines_missing_overall_count",
		"Number of machines expected but not identified",
		func(m *Metrics, o statecontroller.Observer) {
			o(uint64(m.EndpointExplorationsExpectedMachinesMissingOverallCount))
		})
	gauge("carbide_site_exploration_identified_managed_hosts_count",
		"Number of Host+DPU pairs identified in the last SiteExplorer run",
		func(m *Metrics, o statecontroller.Observer) { o(uint64(m.ExplorationIdentifiedManagedHosts)) })
	gauge("carbide_site_explorer_update_explored_endpoints_count",
		"Counts from the last update_explored_endpoints phase by kind",
		func(m *Metrics, o statecontroller.Observer) {
			for kind, count := range m.UpdateExploredEndpointsCounts {
				o(uint64(count), kv("kind", kind))
			}
		})
	gauge("carbide_site_explorer_rack_host_fill_count",
		"Racks with expected hosts before the last create_machines phase, by kind: "+
			"expected, all_hosts_ingested (every expected host has a machine), and "+
			"completable_this_run (every expected host still without a machine was "+
			"identified for creation in that run)",
		func(m *Metrics, o statecontroller.Observer) {
			if m.RackHostFill == nil {
				return
			}
			o(uint64(m.RackHostFill.Expected), kv("kind", "expected"))
			o(uint64(m.RackHostFill.AllHostsIngested), kv("kind", "all_hosts_ingested"))
			o(uint64(m.RackHostFill.CompletableThisRun), kv("kind", "completable_this_run"))
		})
	gauge("carbide_site_explorer_created_machines_count",
		"Number of machine pairs created by Site Explorer after identification in the last SiteExplorer run",
		func(m *Metrics, o statecontroller.Observer) { o(uint64(m.CreatedMachines)) })
	gauge("carbide_site_explorer_bmc_reset_count", "Number of successful BMC resets in the last SiteExplorer run",
		func(m *Metrics, o statecontroller.Observer) { o(uint64(m.BmcResetCount)) })
	gauge("carbide_endpoint_exploration_expected_power_shelves_missing_overall_count",
		"Number of power shelves expected but not identified",
		func(m *Metrics, o statecontroller.Observer) {
			o(uint64(m.EndpointExplorationsExpectedPowerShelvesMissingOverallCount))
		})
	gauge("carbide_site_exploration_expected_machines_sku_count",
		"Number of expected machines by SKU ID and device type",
		func(m *Metrics, o statecontroller.Observer) {
			for key, count := range m.ExpectedMachinesSkuCount {
				o(uint64(count), kv("sku_id", key.SkuID), kv("device_type", key.DeviceType))
			}
		})
	gauge("carbide_host_dpu_pairing_blockers_count",
		"Number of host+DPU pairing blockers by reason. These are issues that prevent "+
			"a host from being paired with its DPU(s) and require manual intervention.",
		func(m *Metrics, o statecontroller.Observer) {
			for reason, count := range m.HostDpuPairingBlockers {
				o(uint64(count), kv("reason", reason))
			}
		})
	gauge("carbide_site_explorer_dpu_migration_signals_count",
		"Number of DPU NIC-mode migration signals by signal type -- mode-mismatch found, "+
			"set_nic_mode issued, reset requested, and zero-DPU registered for a host "+
			"whose DPU policy is nic.",
		func(m *Metrics, o statecontroller.Observer) {
			for signal, count := range m.DpuMigrationSignals {
				o(uint64(count), kv("signal", signal))
			}
		})
	gauge("carbide_site_explorer_created_power_shelves_count",
		"Number of power shelves created by Site Explorer after identification in the last SiteExplorer run",
		func(m *Metrics, o statecontroller.Observer) { o(uint64(m.CreatedPowerShelvesCount)) })

	meter.ObservableGauge("carbide_site_explorer_enabled", "Whether site-explorer is enabled (1) or paused (0)",
		func(o statecontroller.Observer) { o(boolGauge(config.Enabled.Load())) })
	meter.ObservableGauge("carbide_site_explorer_create_machines",
		"Whether site-explorer machine creation is enabled (1) or disabled (0)",
		func(o statecontroller.Observer) { o(boolGauge(config.CreateMachines.Load())) })

	h.endpointExplorationDuration = meter.Histogram("carbide_endpoint_exploration_duration",
		"The time it took to explore an endpoint", "ms")
	h.endpointExplorationStepLatency = meter.Histogram("carbide_endpoint_exploration_step_latency",
		"The time it took to perform one endpoint exploration step", "ms")
	h.phaseLatency = meter.Histogram("carbide_site_explorer_phase_latency",
		"The time it took to perform one site explorer iteration phase", "ms")
	h.createMachinesLatency = meter.Histogram("carbide_site_explorer_create_machines_latency",
		"The time it took to perform create_machines inside site-explorer", "ms")
	h.createPowerShelvesLatency = meter.Histogram("site_explorer_create_power_shelves_latency",
		"Duration of power shelf creation", "s")
	h.createSwitchesLatency = meter.Histogram("site_explorer_create_switches_latency",
		"Duration of switch creation", "s")
	h.iterationLatency = meter.Histogram("carbide_site_explorer_iteration_latency_milliseconds",
		"The time it took to perform one site explorer iteration", "ms")
	h.bmcResetAttempts = meter.Counter("carbide_site_explorer_bmc_reset_attempts_total",
		"Number of Site Explorer BMC reset attempts, by method and status.")
	h.bmcResetPersistenceFailures = meter.Counter("carbide_site_explorer_bmc_reset_timestamp_persistence_failures_total",
		"Number of Site Explorer BMC reset timestamp persistence failures, by method.")
	h.dpfExplorationsDeferred = meter.Counter("carbide_site_explorer_dpf_explorations_deferred_total",
		"Number of periodic endpoint candidates skipped, re-exploration requests rejected, or refresh requests deferred during DPF provisioning, by request type.")
	h.attesterSets = meter.Counter("carbide_attestation_attester_sets_total",
		"Number of previously unseen SPDM-capable attester sets recorded for a hardware class")
	return h
}

func boolGauge(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}
