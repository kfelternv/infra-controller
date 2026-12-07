package machinemodel

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Health report helpers the machine state handler uses
// (crates/health-report/src/lib.rs) and the aggregate health derivation Core
// runs on every loaded managed host snapshot
// (crates/api-model/src/machine/mod.rs:697).
//
// Where Core reads the clock (chrono::Utc::now()), these functions take the
// time as `now`.

// HealthReport source names (lib.rs:64-70). HealthReportDpuAgentSource is in
// agent_dpu.go.
const (
	HealthReportMachineValidationSource = "machine-validation"
	HealthReportSiteExplorerSource      = "site-explorer"
	HealthReportRackFirmwareSource      = "rack-firmware"
	HealthReportSkuValidationSource     = "sku-validation"
	HealthReportQuarantineSource        = "quarantine"
	HealthReportAttestationSource       = "attestation"

	// RepairRequestMergeSource is REPAIR_REQUEST_MERGE_SOURCE (lib.rs:25).
	RepairRequestMergeSource = "repair-request"
	// RequestOnlineRepairMergeSource is REQUEST_ONLINE_REPAIR_MERGE_SOURCE
	// (lib.rs:27).
	RequestOnlineRepairMergeSource = "request-online-repair"

	// HardwareHealthOverridePrefix is HARDWARE_HEALTH_OVERRIDE_PREFIX
	// (machine/health_override.rs:20).
	HardwareHealthOverridePrefix = "hardware-health."

	// AggregateHostHealthSource is the source derive_aggregate_health gives
	// the aggregate report (mod.rs:698).
	AggregateHostHealthSource = "aggregate-host-health"

	// ScoutHealthReportSource is the merge source
	// MachineStateHandler::clear_scout_timeout_alert removes
	// (handler.rs:891).
	ScoutHealthReportSource = "scout"
)

// HealthAlertClassification values (lib.rs:887-951).
// HealthAlertClassificationExcludeFromStateMachineSLA is in sla.go.
const (
	HealthAlertClassificationPreventHostStateChanges                        = "PreventHostStateChanges"
	HealthAlertClassificationPreventAllocations                             = "PreventAllocations"
	HealthAlertClassificationPreventInstanceDeletion                        = "PreventInstanceDeletion"
	HealthAlertClassificationSuppressExternalAlerting                       = "SuppressExternalAlerting"
	HealthAlertClassificationStopRebootForAutomaticRecoveryFromStateMachine = "StopRebootForAutomaticRecoveryFromStateMachine"
	HealthAlertClassificationHardware                                       = "Hardware"
	HealthAlertClassificationSensorCritical                                 = "SensorCritical"
	HealthAlertClassificationRackLeak                                       = "RackLeak"
	HealthAlertClassificationIsolateFromNvLinkPartitions                    = "IsolateFromNvLinkPartitions"
)

// HealthProbeId values the handler and the aggregation use (lib.rs:698-828).
const (
	HealthProbeIDHeartbeatTimeout     = "HeartbeatTimeout"
	HealthProbeIDStaleAgentVersion    = "StaleAgentVersion"
	HealthProbeIDMissingRackComponent = "MissingRackComponent"
	HealthProbeIDRackFirmwareMismatch = "RackFirmwareMismatch"
)

// rackOnlyProbes is RACK_ONLY_PROBES (mod.rs:73): rack-scoped probes left
// out of host health aggregation.
var rackOnlyProbes = [...]string{HealthProbeIDMissingRackComponent, HealthProbeIDRackFirmwareMismatch}

// HealthReportApplyMode (lib.rs:334).
type HealthReportApplyMode int

const (
	// HealthReportApplyModeMerge stores the report under merges.<source>.
	HealthReportApplyModeMerge HealthReportApplyMode = iota
	// HealthReportApplyModeReplace stores the report as `replace`.
	HealthReportApplyModeReplace
)

// EmptyHealthReport is HealthReport::empty (lib.rs:73).
func EmptyHealthReport(source string, now time.Time) HealthReport {
	now = now.UTC()
	return HealthReport{
		Source:     source,
		ObservedAt: &now,
		Successes:  []HealthProbeSuccess{},
		Alerts:     []HealthProbeAlert{},
	}
}

// HeartbeatTimeoutAlert is HealthProbeAlert::heartbeat_timeout (lib.rs:396).
func HeartbeatTimeoutAlert(target, message string, preventAllocations, suppressExternalAlerting bool, now time.Time) HealthProbeAlert {
	now = now.UTC()
	classifications := []string{}
	if preventAllocations {
		classifications = append(classifications, HealthAlertClassificationPreventAllocations)
	}
	classifications = append(classifications, HealthAlertClassificationPreventHostStateChanges)
	if suppressExternalAlerting {
		classifications = append(classifications, HealthAlertClassificationSuppressExternalAlerting)
	}
	return HealthProbeAlert{
		ID:              HealthProbeIDHeartbeatTimeout,
		Target:          &target,
		InAlertSince:    &now,
		Message:         message,
		Classifications: classifications,
	}
}

// HeartbeatTimeoutHealthReport is HealthReport::heartbeat_timeout
// (lib.rs:155).
func HeartbeatTimeoutHealthReport(source, target, message string, preventAllocations, suppressExternalAlerting bool, now time.Time) HealthReport {
	r := EmptyHealthReport(source, now)
	r.Alerts = []HealthProbeAlert{HeartbeatTimeoutAlert(target, message, preventAllocations, suppressExternalAlerting, now)}
	return r
}

// StaleAgentVersionHealthReport is HealthReport::stale_agent_version
// (lib.rs:178).
func StaleAgentVersionHealthReport(source, dpuID, message string, preventAllocations bool, now time.Time) HealthReport {
	r := EmptyHealthReport(source, now)
	classifications := []string{}
	if preventAllocations {
		classifications = append(classifications, HealthAlertClassificationPreventAllocations)
	}
	r.Alerts = []HealthProbeAlert{{
		ID:              HealthProbeIDStaleAgentVersion,
		Target:          &dpuID,
		InAlertSince:    r.ObservedAt,
		Message:         message,
		Classifications: classifications,
	}}
	return r
}

// FindAlertByClassification is HealthReport::find_alert_by_classification
// (lib.rs:122): the first alert carrying the classification.
func (r *HealthReport) FindAlertByClassification(classification string) (HealthProbeAlert, bool) {
	if r == nil {
		return HealthProbeAlert{}, false
	}
	for _, a := range r.Alerts {
		for _, c := range a.Classifications {
			if c == classification {
				return a, true
			}
		}
	}
	return HealthProbeAlert{}, false
}

// HasClassification is HealthReport::has_classification (lib.rs:117).
func (r *HealthReport) HasClassification(classification string) bool {
	_, ok := r.FindAlertByClassification(classification)
	return ok
}

// IsRebootBlockedInStateMachine is
// HealthReport::is_reboot_blocked_in_state_machine (lib.rs:314).
func (r *HealthReport) IsRebootBlockedInStateMachine() bool {
	return r.HasClassification(HealthAlertClassificationStopRebootForAutomaticRecoveryFromStateMachine)
}

// Clone copies the report so that changing the copy's alerts or
// classifications leaves r alone (Rust's HealthReport::clone).
func (r HealthReport) Clone() HealthReport {
	out := r
	if r.TriggeredBy != nil {
		v := *r.TriggeredBy
		out.TriggeredBy = &v
	}
	if r.ObservedAt != nil {
		v := *r.ObservedAt
		out.ObservedAt = &v
	}
	out.Successes = append([]HealthProbeSuccess{}, r.Successes...)
	out.Alerts = make([]HealthProbeAlert, len(r.Alerts))
	for i, a := range r.Alerts {
		out.Alerts[i] = cloneAlert(a)
	}
	return out
}

func cloneAlert(a HealthProbeAlert) HealthProbeAlert {
	a.Classifications = append([]string{}, a.Classifications...)
	return a
}

// probeKey is the (HealthProbeId, Option<String>) key the Rust code orders
// successes and alerts by.
type probeKey struct {
	id        string
	hasTarget bool
	target    string
}

func newProbeKey(id string, target *string) probeKey {
	k := probeKey{id: id}
	if target != nil {
		k.hasTarget, k.target = true, *target
	}
	return k
}

// compare is the derived Ord of (HealthProbeId, Option<String>): the id's
// bytes, then None before Some, then the target's bytes.
func (k probeKey) compare(o probeKey) int {
	if c := strings.Compare(k.id, o.id); c != 0 {
		return c
	}
	if k.hasTarget != o.hasTarget {
		if o.hasTarget {
			return -1
		}
		return 1
	}
	return strings.Compare(k.target, o.target)
}

func (k probeKey) targetPtr() *string {
	if !k.hasTarget {
		return nil
	}
	t := k.target
	return &t
}

func sortedProbeKeys[V any](m map[probeKey]V) []probeKey {
	keys := make([]probeKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].compare(keys[j]) < 0 })
	return keys
}

func minTime(a, b *time.Time) *time.Time {
	switch {
	case a == nil && b == nil:
		return nil
	case a == nil:
		v := *b
		return &v
	case b == nil:
		v := *a
		return &v
	}
	v := *a
	if b.Before(v) {
		v = *b
	}
	return &v
}

// mergeClassifications is merge_classifications (lib.rs:323): the sorted
// union without duplicates.
func mergeClassifications(c1, c2 []string) []string {
	set := map[string]struct{}{}
	for _, c := range c1 {
		set[c] = struct{}{}
	}
	for _, c := range c2 {
		set[c] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// mergeAlert is HealthProbeAlert::merge (lib.rs:640).
func mergeAlert(a *HealthProbeAlert, other HealthProbeAlert) {
	a.Classifications = mergeClassifications(a.Classifications, other.Classifications)
	if a.Message == "" {
		a.Message = other.Message
	} else if other.Message != "" {
		a.Message += "\n" + other.Message
	}
	switch {
	case a.TenantMessage != nil && other.TenantMessage != nil:
		m := *a.TenantMessage + "\n" + *other.TenantMessage
		a.TenantMessage = &m
	case a.TenantMessage == nil && other.TenantMessage != nil:
		m := *other.TenantMessage
		a.TenantMessage = &m
	}
	a.InAlertSince = minTime(other.InAlertSince, a.InAlertSince)
}

// Merge is HealthReport::merge (lib.rs:253): other's probes are added to r.
// Successes and alerts end up ordered by (id, target); an alert removes the
// success of the same probe; alerts of the same probe are merged
// (classifications united, messages joined with a newline, the earlier
// in_alert_since kept). observed_at becomes the earlier of the two.
func (r *HealthReport) Merge(other HealthReport) {
	r.ObservedAt = minTime(r.ObservedAt, other.ObservedAt)

	successes := map[probeKey]struct{}{}
	for _, s := range r.Successes {
		successes[newProbeKey(s.ID, s.Target)] = struct{}{}
	}
	for _, s := range other.Successes {
		successes[newProbeKey(s.ID, s.Target)] = struct{}{}
	}

	alerts := map[probeKey]HealthProbeAlert{}
	for _, a := range r.Alerts {
		k := newProbeKey(a.ID, a.Target)
		// If an alert and a success are reported for the same probe, the
		// alert takes precedence.
		delete(successes, k)
		alerts[k] = cloneAlert(a)
	}
	for _, a := range other.Alerts {
		k := newProbeKey(a.ID, a.Target)
		delete(successes, k)
		if existing, ok := alerts[k]; ok {
			mergeAlert(&existing, a)
			alerts[k] = existing
		} else {
			alerts[k] = cloneAlert(a)
		}
	}

	r.Successes = make([]HealthProbeSuccess, 0, len(successes))
	for _, k := range sortedProbeKeys(successes) {
		r.Successes = append(r.Successes, HealthProbeSuccess{ID: k.id, Target: k.targetPtr()})
	}
	r.Alerts = make([]HealthProbeAlert, 0, len(alerts))
	for _, k := range sortedProbeKeys(alerts) {
		r.Alerts = append(r.Alerts, alerts[k])
	}
}

// HashWithoutTimestamps is HealthReport::hash_without_timestamps
// (lib.rs:87): successes and alerts in (id, target) order, a later entry of
// the same probe replacing an earlier one, timestamps left out.
func (r HealthReport) HashWithoutTimestamps(h *FxHasher) {
	successes := map[probeKey]struct{}{}
	for _, s := range r.Successes {
		successes[newProbeKey(s.ID, s.Target)] = struct{}{}
	}
	h.WriteUsize(uint64(len(successes)))
	for _, k := range sortedProbeKeys(successes) {
		// HealthProbeSuccess::hash_without_timestamps (lib.rs:688)
		h.WriteStr(k.id)
		h.WriteOptionStr(k.targetPtr())
	}

	alerts := map[probeKey]HealthProbeAlert{}
	for _, a := range r.Alerts {
		alerts[newProbeKey(a.ID, a.Target)] = a
	}
	h.WriteUsize(uint64(len(alerts)))
	for _, k := range sortedProbeKeys(alerts) {
		// HealthProbeAlert::hash_without_timestamps (lib.rs:386)
		a := alerts[k]
		h.WriteStr(a.ID)
		h.WriteOptionStr(a.Target)
		h.WriteStr(a.Message)
		h.WriteOptionStr(a.TenantMessage)
		// BTreeSet<&HealthAlertClassification>: the length, then each
		// classification in order.
		sorted := mergeClassifications(a.Classifications, nil)
		h.WriteUsize(uint64(len(sorted)))
		for _, c := range sorted {
			h.WriteStr(c)
		}
	}
}

// HealthHistoryHash is the health_hash db::health_history::persist stores
// (crates/api-db/src/health_history.rs:167): `{:#x}` of the FxHasher result.
func (r HealthReport) HealthHistoryHash() string {
	var h FxHasher
	r.HashWithoutTimestamps(&h)
	return fmt.Sprintf("%#x", h.Finish())
}

// NormalizedForSerde returns the report with nil slices replaced by empty
// ones: Rust's Vec fields are never null in the JSON Core writes.
func (r HealthReport) NormalizedForSerde() HealthReport {
	out := r
	out.Successes = append([]HealthProbeSuccess{}, r.Successes...)
	out.Alerts = make([]HealthProbeAlert, len(r.Alerts))
	for i, a := range r.Alerts {
		out.Alerts[i] = cloneAlert(a)
	}
	return out
}

// IsHardwareHealthOverrideSource is
// HealthReportSources::is_hardware_health_override_source
// (machine/health_override.rs:45).
func IsHardwareHealthOverrideSource(source string) bool {
	return strings.HasPrefix(source, HardwareHealthOverridePrefix)
}

// RepairMergeActive is HealthReportSources::repair_merge_active
// (health.rs:50).
func (s HealthReportSources) RepairMergeActive() bool {
	_, repair := s.Merges[RepairRequestMergeSource]
	_, online := s.Merges[RequestOnlineRepairMergeSource]
	return repair || online
}

// BySource is HealthReportSources::by_source (health.rs:60).
func (s HealthReportSources) BySource(source string) (HealthReport, bool) {
	if s.Replace != nil && s.Replace.Source == source {
		return *s.Replace, true
	}
	r, ok := s.Merges[source]
	return r, ok
}

// ---------------------------------------------------------------------------
// Host health configuration (mod.rs:4066-4134)

// HardwareHealthReportsConfig (mod.rs:4127).
type HardwareHealthReportsConfig int

const (
	// HardwareHealthReportsDisabled leaves hardware health reports out of
	// the aggregate. It is the default.
	HardwareHealthReportsDisabled HardwareHealthReportsConfig = iota
	// HardwareHealthReportsMonitorOnly includes successes and alerts but
	// removes the alerts' classifications.
	HardwareHealthReportsMonitorOnly
	// HardwareHealthReportsEnabled includes successes, alerts and
	// classifications.
	HardwareHealthReportsEnabled
)

// HostHealthConfig (mod.rs:4068). Its serde (TOML/JSON config) form is not
// ported; build it from DefaultHostHealthConfig.
type HostHealthConfig struct {
	HardwareHealthReports                           HardwareHealthReportsConfig
	DpuAgentVersionStalenessThreshold               time.Duration
	PreventAllocationsOnStaleDpuAgentVersion        bool
	PreventAllocationsOnScoutHeartbeatTimeout       bool
	SuppressExternalAlertingOnScoutHeartbeatTimeout bool
}

// DefaultHostHealthConfig is HostHealthConfig::default() (mod.rs:4102).
func DefaultHostHealthConfig() HostHealthConfig {
	return HostHealthConfig{
		HardwareHealthReports:                           HardwareHealthReportsDisabled,
		DpuAgentVersionStalenessThreshold:               24 * time.Hour,
		SuppressExternalAlertingOnScoutHeartbeatTimeout: true,
	}
}

// ---------------------------------------------------------------------------
// Aggregate health

// ExpiredVersionHealthReport is
// MachineNetworkStatusObservation::expired_version_health_report
// (machine/network.rs:122). buildVersion is Core's
// carbide_version::v!(build_version). ok is false when the agent version is
// current, or stale for no longer than the threshold, or stale since an
// unknown time.
func (o MachineNetworkStatusObservation) ExpiredVersionHealthReport(stalenessThreshold time.Duration, preventAllocations bool, buildVersion string, now time.Time) (report HealthReport, ok bool) {
	if o.AgentVersion == nil {
		return StaleAgentVersionHealthReport(HealthReportDpuAgentSource, o.MachineID.String(),
			"Agent version is not known", preventAllocations, now), true
	}
	if *o.AgentVersion == buildVersion {
		return HealthReport{}, false
	}
	if o.AgentVersionSupersededAt == nil {
		return HealthReport{}, false
	}
	if now.Sub(*o.AgentVersionSupersededAt) <= stalenessThreshold {
		return HealthReport{}, false
	}
	message := fmt.Sprintf("Agent version is %s, which is out of date since %s", *o.AgentVersion,
		// to_rfc3339_opts(SecondsFormat::Secs, true)
		o.AgentVersionSupersededAt.UTC().Format("2006-01-02T15:04:05Z"))
	return StaleAgentVersionHealthReport(HealthReportDpuAgentSource, o.MachineID.String(), message, preventAllocations, now), true
}

// mergeOverrideReportWithHwHealth is
// ManagedHostStateSnapshot::merge_override_report_with_hw_health
// (mod.rs:580). In MonitorOnly mode it clears the classifications of the
// report itself, as Core does; the caller stores the report back.
func mergeOverrideReportWithHwHealth(output *HealthReport, source string, report *HealthReport, cfg HardwareHealthReportsConfig) (isHardwareHealth bool) {
	if !IsHardwareHealthOverrideSource(source) {
		output.Merge(*report)
		return false
	}
	switch cfg {
	case HardwareHealthReportsDisabled:
	case HardwareHealthReportsMonitorOnly:
		for i := range report.Alerts {
			report.Alerts[i].Classifications = []string{}
		}
		output.Merge(*report)
	case HardwareHealthReportsEnabled:
		output.Merge(*report)
	}
	return true
}

func sortedSources(m map[string]HealthReport) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// DeriveAggregateHealth is ManagedHostStateSnapshot::derive_aggregate_health
// (mod.rs:697): it sets AggregateHealth from the host's and DPUs' health
// report sources and the rack's overrides.
//
// buildVersion is Core's own build version (carbide_version::v!(build_version)),
// which the DPU agent version staleness check compares against. now is the
// time Core reads from the clock; it becomes the aggregate's observed_at and
// the in_alert_since of the alerts the derivation creates.
//
// Like Core, with hardware health reports in MonitorOnly mode this clears
// the classifications of the hardware health reports stored in the host and
// DPU snapshots themselves.
func (s *ManagedHostStateSnapshot) DeriveAggregateHealth(cfg HostHealthConfig, buildVersion string, now time.Time) {
	now = now.UTC()
	observedAt := now

	// A host-level Replace takes full precedence, including over rack-level
	// overrides.
	if s.HostSnapshot.HealthReports.Replace != nil {
		over := s.HostSnapshot.HealthReports.Replace.Clone()
		over.Source = AggregateHostHealthSource
		over.ObservedAt = &observedAt
		s.AggregateHealth = &over
		return
	}

	output := EmptyHealthReport("", now)

	mergeOrTimeout := func(input *HealthReport, target string) {
		if input != nil {
			output.Merge(*input)
		} else {
			output.Merge(HeartbeatTimeoutHealthReport("", target, "", true, false, now))
		}
	}

	suppressDpuAlerts := SuppressDpuAlerts(s.ManagedState)
	for _, dpu := range s.DpuSnapshots {
		if over := dpu.HealthReports.Replace; over != nil {
			mergeOverrideReportWithHwHealth(&output, over.Source, over, cfg.HardwareHealthReports)
			continue
		}

		var agentReport *HealthReport
		if r, ok := dpu.DpuAgentHealthReport(); ok {
			clone := r.Clone()
			if suppressDpuAlerts {
				for i := range clone.Alerts {
					clone.Alerts[i].Classifications = []string{}
				}
			}
			agentReport = &clone
		}

		if obs := dpu.Row.NetworkStatusObservation; obs != nil {
			if stale, ok := obs.ExpiredVersionHealthReport(cfg.DpuAgentVersionStalenessThreshold,
				cfg.PreventAllocationsOnStaleDpuAgentVersion, buildVersion, now); ok {
				output.Merge(stale)
			}
		}

		mergeOrTimeout(agentReport, HealthReportDpuAgentSource)

		for _, source := range sortedSources(dpu.HealthReports.Merges) {
			if source == HealthReportDpuAgentSource {
				continue
			}
			over := dpu.HealthReports.Merges[source]
			mergeOverrideReportWithHwHealth(&output, source, &over, cfg.HardwareHealthReports)
			dpu.HealthReports.Merges[source] = over
		}
	}

	hasHostHardwareHealth := false
	for _, source := range sortedSources(s.HostSnapshot.HealthReports.Merges) {
		over := s.HostSnapshot.HealthReports.Merges[source]
		if mergeOverrideReportWithHwHealth(&output, source, &over, cfg.HardwareHealthReports) {
			hasHostHardwareHealth = true
		}
		s.HostSnapshot.HealthReports.Merges[source] = over
	}

	if cfg.HardwareHealthReports == HardwareHealthReportsEnabled && !hasHostHardwareHealth {
		mergeOrTimeout(nil, "hardware-health")
	}

	if rack := s.RackHealthOverrides; rack != nil {
		var reports []HealthReport
		if rack.Replace != nil {
			reports = append(reports, *rack.Replace)
		}
		for _, source := range sortedSources(rack.Merges) {
			reports = append(reports, rack.Merges[source])
		}
		for _, report := range reports {
			// Rack-only alerts are actionable at the rack, not on each
			// host.
			report = report.Clone()
			kept := report.Alerts[:0]
			for _, a := range report.Alerts {
				if a.ID != rackOnlyProbes[0] && a.ID != rackOnlyProbes[1] {
					kept = append(kept, a)
				}
			}
			report.Alerts = kept
			output.Merge(report)
		}
	}

	output.Source = AggregateHostHealthSource
	output.ObservedAt = &observedAt
	s.AggregateHealth = &output
}
