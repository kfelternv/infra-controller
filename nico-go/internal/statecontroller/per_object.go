package statecontroller

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"
)

// ManualIntervention is an object's manual-intervention status as
// determined by one iteration.
type ManualIntervention struct {
	kind   int
	reason string
}

// ManualInterventionRequiredFor: manual operator action is required. reason
// must come from a closed set, never free text.
func ManualInterventionRequiredFor(reason string) ManualIntervention {
	return ManualIntervention{kind: 1, reason: reason}
}

// ManualInterventionNotRequired: no manual action is required.
func ManualInterventionNotRequired() ManualIntervention { return ManualIntervention{kind: 0} }

// ManualInterventionUnknown: this iteration could not determine the status
// (e.g. a transient handler error). An existing series is kept alive, not
// cleared, so a stuck object does not flap out of alerts on one bad
// iteration.
func ManualInterventionUnknown() ManualIntervention { return ManualIntervention{kind: 2} }

type perObjectKey struct {
	objectType string
	objectID   string
}

type perObjectEntry struct {
	value       float64
	labelValues []string
	refreshedAt time.Time
}

// perObjectGauge holds one series per object, evicted when it was not
// refreshed within the hold period.
type perObjectGauge struct {
	name, description string
	labelNames        []string
	holdPeriod        time.Duration
	mu                sync.Mutex
	entries           map[perObjectKey]*perObjectEntry
}

func newPerObjectGauge(name, description string, labelNames []string, holdPeriod time.Duration) *perObjectGauge {
	return &perObjectGauge{name: name, description: description, labelNames: labelNames, holdPeriod: holdPeriod, entries: map[perObjectKey]*perObjectEntry{}}
}

func (g *perObjectGauge) set(objectType, objectID string, value float64, labelValues []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.entries[perObjectKey{objectType, objectID}] = &perObjectEntry{value: value, labelValues: labelValues, refreshedAt: time.Now()}
}

func (g *perObjectGauge) clear(objectType, objectID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.entries, perObjectKey{objectType, objectID})
}

func (g *perObjectGauge) touch(objectType, objectID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.entries[perObjectKey{objectType, objectID}]; e != nil {
		e.refreshedAt = time.Now()
	}
}

// touchIfValues refreshes the series only while its label values still
// start with prefix.
func (g *perObjectGauge) touchIfValues(objectType, objectID string, prefix []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.entries[perObjectKey{objectType, objectID}]
	if e == nil || len(e.labelValues) < len(prefix) {
		return
	}
	for i, v := range prefix {
		if e.labelValues[i] != v {
			return
		}
	}
	e.refreshedAt = time.Now()
}

// fresh returns the entries within the hold period, dropping the others.
func (g *perObjectGauge) fresh() []perObjectEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	var out []perObjectEntry
	for key, e := range g.entries {
		if now.Sub(e.refreshedAt) > g.holdPeriod {
			delete(g.entries, key)
			continue
		}
		out = append(out, *e)
	}
	return out
}

func (g *perObjectGauge) write(w io.Writer) {
	entries := g.fresh()
	if len(entries) == 0 {
		return
	}
	lines := make([]string, len(entries))
	for i, e := range entries {
		attrs := make([]KeyValue, len(g.labelNames))
		for j, name := range g.labelNames {
			attrs[j] = KV(name, e.labelValues[j])
		}
		lines[i] = fmt.Sprintf("%s%s %s\n", g.name, formatLabels(attrs), strconv.FormatFloat(e.value, 'f', -1, 64))
	}
	sort.Strings(lines)
	writeHeader(w, g.name, g.description, "gauge")
	for _, line := range lines {
		io.WriteString(w, line)
	}
}

// PerObjectStateMetrics are the per-object state gauges shared by all state
// controllers (Core: per_object.rs). Core serves them from a dedicated,
// opt-in metrics endpoint. All series carry object_type, object_id, state
// and substate labels.
type PerObjectStateMetrics struct {
	entered            *perObjectGauge
	sla                *perObjectGauge
	manualIntervention *perObjectGauge
}

// NewPerObjectStateMetrics creates the gauges. holdPeriod must cover the
// refresh interval of the slowest feeding controller.
func NewPerObjectStateMetrics(holdPeriod time.Duration) *PerObjectStateMetrics {
	stateLabels := []string{"object_type", "object_id", "state", "substate"}
	return &PerObjectStateMetrics{
		entered: newPerObjectGauge("carbide_object_state_entered_timestamp_seconds",
			"Unix time at which the object entered its current state, taken from the state's version timestamp. The labels expose the current state as a join key; state age is time() minus this value.",
			stateLabels, holdPeriod),
		sla: newPerObjectGauge("carbide_object_state_sla_seconds",
			"The object's resolved SLA for its current state. Emitted only for states that have an SLA; 0 means the object should never be in this state.",
			stateLabels, holdPeriod),
		manualIntervention: newPerObjectGauge("carbide_object_manual_intervention_required",
			"1 while the object requires manual operator action, labeled with a stable reason token. The series exists only while this is true.",
			[]string{"object_type", "object_id", "state", "substate", "reason"}, holdPeriod),
	}
}

// WritePrometheus renders the per-object gauges in Prometheus text format.
func (m *PerObjectStateMetrics) WritePrometheus(w io.Writer) {
	m.manualIntervention.write(w)
	m.entered.write(w)
	m.sla.write(w)
}

// PerObjectStateRecorder is PerObjectStateMetrics bound to one controller's
// object type ("machine", "switch", ...).
type PerObjectStateRecorder struct {
	objectType string
	metrics    *PerObjectStateMetrics
}

// NewPerObjectStateRecorder binds metrics to objectType.
func NewPerObjectStateRecorder(objectType string, metrics *PerObjectStateMetrics) *PerObjectStateRecorder {
	return &PerObjectStateRecorder{objectType: objectType, metrics: metrics}
}

// Record records the object's state as of this iteration, replacing all of
// its series. A nil sla (a state without an SLA) clears the SLA series.
func (r *PerObjectStateRecorder) Record(objectID, state, substate string, entered time.Time, sla *time.Duration, manualIntervention ManualIntervention) {
	labelValues := func() []string { return []string{r.objectType, objectID, state, substate} }
	r.metrics.entered.set(r.objectType, objectID, float64(entered.Unix()), labelValues())
	if sla != nil {
		r.metrics.sla.set(r.objectType, objectID, sla.Seconds(), labelValues())
	} else {
		r.metrics.sla.clear(r.objectType, objectID)
	}
	switch manualIntervention.kind {
	case 1:
		r.metrics.manualIntervention.set(r.objectType, objectID, 1, append(labelValues(), manualIntervention.reason))
	case 0:
		r.metrics.manualIntervention.clear(r.objectType, objectID)
	default:
		// Keep the series alive only while it still describes the state
		// the object is in.
		r.metrics.manualIntervention.touchIfValues(r.objectType, objectID, labelValues())
	}
}

// Touch refreshes the eviction deadline of the object's series without
// changing them, for iterations that could not determine the object's
// state at all.
func (r *PerObjectStateRecorder) Touch(objectID string) {
	r.metrics.entered.touch(r.objectType, objectID)
	r.metrics.sla.touch(r.objectType, objectID)
	r.metrics.manualIntervention.touch(r.objectType, objectID)
}

// Clear removes all of the object's series, e.g. when the object was
// deleted.
func (r *PerObjectStateRecorder) Clear(objectID string) {
	r.metrics.entered.clear(r.objectType, objectID)
	r.metrics.sla.clear(r.objectType, objectID)
	r.metrics.manualIntervention.clear(r.objectType, objectID)
}
