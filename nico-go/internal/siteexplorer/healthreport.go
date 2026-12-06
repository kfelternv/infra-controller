package siteexplorer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// siteExplorerSource is `HealthReport::SITE_EXPLORER_SOURCE`.
const siteExplorerSource = "site-explorer"

// classificationPreventAllocations is
// `HealthAlertClassification::prevent_allocations()`.
const classificationPreventAllocations = "PreventAllocations"

// HealthReport is crates/health-report `HealthReport`, with the operations
// the site explorer audit uses.
type HealthReport struct {
	Source      string
	TriggeredBy *string
	ObservedAt  *time.Time
	Successes   []HealthProbeSuccess
	Alerts      []HealthProbeAlert
}

// HealthProbeSuccess is `HealthProbeSuccess`.
type HealthProbeSuccess struct {
	ID     string
	Target *string
}

// HealthProbeAlert is `HealthProbeAlert`.
type HealthProbeAlert struct {
	ID              string
	Target          *string
	InAlertSince    *time.Time
	Message         string
	TenantMessage   *string
	Classifications []string
}

// emptyHealthReport is `HealthReport::empty`: no probes, observed now.
func emptyHealthReport(source string) HealthReport {
	now := time.Now().UTC()
	return HealthReport{Source: source, ObservedAt: &now, Successes: []HealthProbeSuccess{}, Alerts: []HealthProbeAlert{}}
}

type probeKey struct {
	id        string
	hasTarget bool
	target    string
}

func keyOf(id string, target *string) probeKey {
	if target == nil {
		return probeKey{id: id}
	}
	return probeKey{id: id, hasTarget: true, target: *target}
}

// less is the order of Rust's `(HealthProbeId, Option<String>)`.
func (k probeKey) less(o probeKey) bool {
	if k.id != o.id {
		return k.id < o.id
	}
	if k.hasTarget != o.hasTarget {
		return !k.hasTarget
	}
	return k.target < o.target
}

func (k probeKey) targetPtr() *string {
	if !k.hasTarget {
		return nil
	}
	t := k.target
	return &t
}

func sortedKeys[V any](m map[probeKey]V) []probeKey {
	keys := make([]probeKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].less(keys[j]) })
	return keys
}

func minTime(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case b.Before(*a):
		return b
	}
	return a
}

// updateInAlertSince is `HealthReport::update_in_alert_since`: an alert the
// previous report already carried keeps its timestamp, a new one gets now.
func (r *HealthReport) updateInAlertSince(previous *HealthReport) {
	previousTimes := map[probeKey]time.Time{}
	if previous != nil {
		for i := range previous.Alerts {
			a := &previous.Alerts[i]
			if a.InAlertSince != nil {
				previousTimes[keyOf(a.ID, a.Target)] = *a.InAlertSince
			}
		}
	}
	for i := range r.Alerts {
		a := &r.Alerts[i]
		t, ok := previousTimes[keyOf(a.ID, a.Target)]
		if !ok {
			t = time.Now().UTC()
		}
		a.InAlertSince = &t
	}
}

// merge is `HealthReport::merge`: probes are keyed by (id, target); an alert
// wins over a success, and two alerts for one probe are combined.
func (r *HealthReport) merge(other *HealthReport) {
	r.ObservedAt = minTime(r.ObservedAt, other.ObservedAt)

	successes := map[probeKey]struct{}{}
	for _, s := range r.Successes {
		successes[keyOf(s.ID, s.Target)] = struct{}{}
	}
	for _, s := range other.Successes {
		successes[keyOf(s.ID, s.Target)] = struct{}{}
	}

	alerts := map[probeKey]HealthProbeAlert{}
	for _, a := range r.Alerts {
		k := keyOf(a.ID, a.Target)
		delete(successes, k)
		alerts[k] = a.clone()
	}
	for i := range other.Alerts {
		a := &other.Alerts[i]
		k := keyOf(a.ID, a.Target)
		delete(successes, k)
		existing, ok := alerts[k]
		if !ok {
			alerts[k] = a.clone()
			continue
		}
		existing.merge(a)
		alerts[k] = existing
	}

	r.Successes = make([]HealthProbeSuccess, 0, len(successes))
	for _, k := range sortedKeys(successes) {
		r.Successes = append(r.Successes, HealthProbeSuccess{ID: k.id, Target: k.targetPtr()})
	}
	r.Alerts = make([]HealthProbeAlert, 0, len(alerts))
	for _, k := range sortedKeys(alerts) {
		r.Alerts = append(r.Alerts, alerts[k])
	}
}

func (a *HealthProbeAlert) clone() HealthProbeAlert {
	c := *a
	c.Classifications = slices.Clone(a.Classifications)
	return c
}

// merge is `HealthProbeAlert::merge`.
func (a *HealthProbeAlert) merge(other *HealthProbeAlert) {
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

// mergeClassifications is `merge_classifications`: the sorted union.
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

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func timePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// healthReportsEqualIgnoringObservedAt is
// `health_reports_equal_ignoring_observed_at`.
func healthReportsEqualIgnoringObservedAt(l, r *HealthReport) bool {
	if l.Source != r.Source || !strPtrEqual(l.TriggeredBy, r.TriggeredBy) ||
		len(l.Successes) != len(r.Successes) || len(l.Alerts) != len(r.Alerts) {
		return false
	}
	for i := range l.Successes {
		if l.Successes[i].ID != r.Successes[i].ID || !strPtrEqual(l.Successes[i].Target, r.Successes[i].Target) {
			return false
		}
	}
	for i := range l.Alerts {
		a, b := &l.Alerts[i], &r.Alerts[i]
		if a.ID != b.ID || !strPtrEqual(a.Target, b.Target) || !timePtrEqual(a.InAlertSince, b.InAlertSince) ||
			a.Message != b.Message || !strPtrEqual(a.TenantMessage, b.TenantMessage) ||
			!slices.Equal(a.Classifications, b.Classifications) {
			return false
		}
	}
	return true
}

// siteExplorerHealthReportNeedsUpdate is
// `site_explorer_health_report_needs_update`.
func siteExplorerHealthReportNeedsUpdate(previous *HealthReport, next *HealthReport) bool {
	if previous == nil {
		return len(next.Alerts) != 0
	}
	if len(next.Alerts) == 0 {
		return true
	}
	return !healthReportsEqualIgnoringObservedAt(previous, next)
}

// mergeHostExpectations is `merge_host_expectations`: a match on any host
// endpoint suffices, and a DPU observation is not evidence of membership.
func mergeHostExpectations(previous, observed explorermodel.MachineExpectation) explorermodel.MachineExpectation {
	switch {
	case previous == explorermodel.MachineExpectationExpected || observed == explorermodel.MachineExpectationExpected:
		return explorermodel.MachineExpectationExpected
	case previous == explorermodel.MachineExpectationUnexpected || observed == explorermodel.MachineExpectationUnexpected:
		return explorermodel.MachineExpectationUnexpected
	}
	return explorermodel.MachineExpectationNotApplicable
}

// MarshalJSON writes the serde layout of `HealthReport`.
func (r HealthReport) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"source":`)
	writeJSON(&b, r.Source)
	if r.TriggeredBy != nil {
		b.WriteString(`,"triggered_by":`)
		writeJSON(&b, *r.TriggeredBy)
	}
	b.WriteString(`,"observed_at":`)
	writeJSONTime(&b, r.ObservedAt)
	b.WriteString(`,"successes":[`)
	for i, s := range r.Successes {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"id":`)
		writeJSON(&b, s.ID)
		if s.Target != nil {
			b.WriteString(`,"target":`)
			writeJSON(&b, *s.Target)
		}
		b.WriteByte('}')
	}
	b.WriteString(`],"alerts":[`)
	for i, a := range r.Alerts {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"id":`)
		writeJSON(&b, a.ID)
		if a.Target != nil {
			b.WriteString(`,"target":`)
			writeJSON(&b, *a.Target)
		}
		if a.InAlertSince != nil {
			b.WriteString(`,"in_alert_since":`)
			writeJSONTime(&b, a.InAlertSince)
		}
		b.WriteString(`,"message":`)
		writeJSON(&b, a.Message)
		if a.TenantMessage != nil {
			b.WriteString(`,"tenant_message":`)
			writeJSON(&b, *a.TenantMessage)
		}
		b.WriteString(`,"classifications":`)
		classifications := a.Classifications
		if classifications == nil {
			classifications = []string{}
		}
		writeJSON(&b, classifications)
		b.WriteByte('}')
	}
	b.WriteString(`]}`)
	return b.Bytes(), nil
}

func writeJSON(b *bytes.Buffer, v any) {
	// explorermodel.Marshal is serde_json's encoding: compact, no HTML
	// escaping. Strings and string slices cannot fail to encode.
	out, err := explorermodel.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("siteexplorer: encoding %T: %v", v, err))
	}
	b.Write(out)
}

func writeJSONTime(b *bytes.Buffer, t *time.Time) {
	if t == nil {
		b.WriteString("null")
		return
	}
	writeJSON(b, explorermodel.FormatChronoTime(*t))
}

// UnmarshalJSON reads the serde layout of `HealthReport`. Unknown fields are
// ignored, as serde does.
func (r *HealthReport) UnmarshalJSON(data []byte) error {
	var raw struct {
		Source      *string `json:"source"`
		TriggeredBy *string `json:"triggered_by"`
		ObservedAt  *string `json:"observed_at"`
		Successes   *[]struct {
			ID     *string `json:"id"`
			Target *string `json:"target"`
		} `json:"successes"`
		Alerts *[]struct {
			ID              *string   `json:"id"`
			Target          *string   `json:"target"`
			InAlertSince    *string   `json:"in_alert_since"`
			Message         *string   `json:"message"`
			TenantMessage   *string   `json:"tenant_message"`
			Classifications *[]string `json:"classifications"`
		} `json:"alerts"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	missing := func(field string) error { return fmt.Errorf("missing field `%s`", field) }
	if raw.Source == nil {
		return missing("source")
	}
	if raw.Successes == nil {
		return missing("successes")
	}
	if raw.Alerts == nil {
		return missing("alerts")
	}
	out := HealthReport{Source: *raw.Source, TriggeredBy: raw.TriggeredBy,
		Successes: make([]HealthProbeSuccess, 0, len(*raw.Successes)),
		Alerts:    make([]HealthProbeAlert, 0, len(*raw.Alerts))}
	var err error
	if out.ObservedAt, err = parseChronoTime(raw.ObservedAt); err != nil {
		return fmt.Errorf("observed_at: %w", err)
	}
	for _, s := range *raw.Successes {
		if s.ID == nil {
			return missing("id")
		}
		out.Successes = append(out.Successes, HealthProbeSuccess{ID: *s.ID, Target: s.Target})
	}
	for _, a := range *raw.Alerts {
		switch {
		case a.ID == nil:
			return missing("id")
		case a.Message == nil:
			return missing("message")
		case a.Classifications == nil:
			return missing("classifications")
		}
		alert := HealthProbeAlert{ID: *a.ID, Target: a.Target, Message: *a.Message,
			TenantMessage: a.TenantMessage, Classifications: *a.Classifications}
		if alert.InAlertSince, err = parseChronoTime(a.InAlertSince); err != nil {
			return fmt.Errorf("in_alert_since: %w", err)
		}
		out.Alerts = append(out.Alerts, alert)
	}
	*r = out
	return nil
}

func parseChronoTime(s *string) (*time.Time, error) {
	if s == nil {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*s))
	if err != nil {
		return nil, err
	}
	t = t.UTC()
	return &t, nil
}
