package statecontroller

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// KeyValue is one metric attribute.
type KeyValue struct {
	Key   string
	Value string
}

// KV builds an attribute.
func KV(key, value string) KeyValue { return KeyValue{Key: key, Value: value} }

// Meter is a small standard-library metric registry that stands in for the
// OpenTelemetry meter Core's framework records into. Instruments are
// created with the names Core passes to OpenTelemetry. WritePrometheus
// renders them the way Core's Prometheus exporter exposes them: counters
// get the suffix "_total", and instruments with a unit get the unit's name
// as a suffix ("ms" becomes "_milliseconds", "s" becomes "_seconds").
type Meter struct {
	mu          sync.Mutex
	instruments map[string]instrument
}

type instrument interface {
	write(w io.Writer)
}

// NewMeter returns an empty registry.
func NewMeter() *Meter { return &Meter{instruments: map[string]instrument{}} }

func seriesKey(attrs []KeyValue) (string, []KeyValue) {
	sorted := append([]KeyValue(nil), attrs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
	var b strings.Builder
	for _, kv := range sorted {
		b.WriteString(kv.Key)
		b.WriteByte(0)
		b.WriteString(kv.Value)
		b.WriteByte(0)
	}
	return b.String(), sorted
}

func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return strings.ReplaceAll(v, `"`, `\"`)
}

func formatLabels(attrs []KeyValue, extra ...KeyValue) string {
	all := append(append([]KeyValue(nil), attrs...), extra...)
	if len(all) == 0 {
		return ""
	}
	parts := make([]string, len(all))
	for i, kv := range all {
		parts[i] = kv.Key + `="` + escapeLabel(kv.Value) + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func unitSuffix(unit string) string {
	switch unit {
	case "":
		return ""
	case "ms":
		return "_milliseconds"
	case "s":
		return "_seconds"
	default:
		return "_" + unit
	}
}

func writeHeader(w io.Writer, name, description, kind string) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, strings.ReplaceAll(description, "\n", `\n`))
	fmt.Fprintf(w, "# TYPE %s %s\n", name, kind)
}

// Counter is a monotonically increasing count.
type Counter struct {
	name, description string
	mu                sync.Mutex
	series            map[string]*counterSeries
}

type counterSeries struct {
	attrs []KeyValue
	value uint64
}

// Counter returns the counter called name, creating it on first use.
func (m *Meter) Counter(name, description string) *Counter {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.instruments[name].(*Counter); ok {
		return c
	}
	c := &Counter{name: name, description: description, series: map[string]*counterSeries{}}
	m.instruments[name] = c
	return c
}

// Add adds n to the series with the given attributes.
func (c *Counter) Add(n uint64, attrs ...KeyValue) {
	key, sorted := seriesKey(attrs)
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.series[key]
	if s == nil {
		s = &counterSeries{attrs: sorted}
		c.series[key] = s
	}
	s.value += n
}

// Value returns the current count of the series with the given attributes.
func (c *Counter) Value(attrs ...KeyValue) uint64 {
	key, _ := seriesKey(attrs)
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.series[key]; s != nil {
		return s.value
	}
	return 0
}

func (c *Counter) write(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.series) == 0 {
		return
	}
	name := c.name
	if !strings.HasSuffix(name, "_total") {
		name += "_total"
	}
	writeHeader(w, name, c.description, "counter")
	for _, key := range sortedKeys(c.series) {
		s := c.series[key]
		fmt.Fprintf(w, "%s%s %d\n", name, formatLabels(s.attrs), s.value)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Gauge holds the last recorded value.
type Gauge struct {
	name, description string
	mu                sync.Mutex
	series            map[string]*counterSeries
}

// Gauge returns the gauge called name, creating it on first use.
func (m *Meter) Gauge(name, description string) *Gauge {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g, ok := m.instruments[name].(*Gauge); ok {
		return g
	}
	g := &Gauge{name: name, description: description, series: map[string]*counterSeries{}}
	m.instruments[name] = g
	return g
}

// Record sets the series with the given attributes to v.
func (g *Gauge) Record(v uint64, attrs ...KeyValue) {
	key, sorted := seriesKey(attrs)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.series[key] = &counterSeries{attrs: sorted, value: v}
}

// Value returns the last value recorded for the given attributes.
func (g *Gauge) Value(attrs ...KeyValue) (uint64, bool) {
	key, _ := seriesKey(attrs)
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.series[key]; s != nil {
		return s.value, true
	}
	return 0, false
}

func (g *Gauge) write(w io.Writer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.series) == 0 {
		return
	}
	writeHeader(w, g.name, g.description, "gauge")
	for _, key := range sortedKeys(g.series) {
		s := g.series[key]
		fmt.Fprintf(w, "%s%s %d\n", g.name, formatLabels(s.attrs), s.value)
	}
}

// defaultHistogramBoundaries are the OpenTelemetry SDK's default explicit
// bucket boundaries, which Core's exporter uses for these histograms.
var defaultHistogramBoundaries = []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000}

// Histogram counts observations in buckets.
type Histogram struct {
	name, description, unit string
	mu                      sync.Mutex
	series                  map[string]*histogramSeries
}

type histogramSeries struct {
	attrs   []KeyValue
	buckets []uint64 // one per boundary, plus the overflow bucket
	count   uint64
	sum     float64
}

// Histogram returns the histogram called name, creating it on first use.
// unit is the OpenTelemetry unit ("ms", "s").
func (m *Meter) Histogram(name, description, unit string) *Histogram {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.instruments[name].(*Histogram); ok {
		return h
	}
	h := &Histogram{name: name, description: description, unit: unit, series: map[string]*histogramSeries{}}
	m.instruments[name] = h
	return h
}

// Record adds one observation to the series with the given attributes.
func (h *Histogram) Record(v float64, attrs ...KeyValue) {
	key, sorted := seriesKey(attrs)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.series[key]
	if s == nil {
		s = &histogramSeries{attrs: sorted, buckets: make([]uint64, len(defaultHistogramBoundaries)+1)}
		h.series[key] = s
	}
	i := sort.SearchFloat64s(defaultHistogramBoundaries, v) // first boundary >= v
	s.buckets[i]++
	s.count++
	s.sum += v
}

// Count returns how many observations the series with the given attributes
// has.
func (h *Histogram) Count(attrs ...KeyValue) uint64 {
	key, _ := seriesKey(attrs)
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.series[key]; s != nil {
		return s.count
	}
	return 0
}

func (h *Histogram) write(w io.Writer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.series) == 0 {
		return
	}
	// The exporter adds the unit suffix only to a name that does not end
	// in it already: Core names some histograms with the unit
	// ("carbide_site_explorer_iteration_latency_milliseconds").
	name := h.name
	if suffix := unitSuffix(h.unit); !strings.HasSuffix(name, suffix) {
		name += suffix
	}
	writeHeader(w, name, h.description, "histogram")
	for _, key := range sortedKeys(h.series) {
		s := h.series[key]
		var cumulative uint64
		for i, boundary := range defaultHistogramBoundaries {
			cumulative += s.buckets[i]
			fmt.Fprintf(w, "%s_bucket%s %d\n", name, formatLabels(s.attrs, KV("le", strconv.FormatFloat(boundary, 'f', -1, 64))), cumulative)
		}
		fmt.Fprintf(w, "%s_bucket%s %d\n", name, formatLabels(s.attrs, KV("le", "+Inf")), s.count)
		fmt.Fprintf(w, "%s_sum%s %s\n", name, formatLabels(s.attrs), strconv.FormatFloat(s.sum, 'f', -1, 64))
		fmt.Fprintf(w, "%s_count%s %d\n", name, formatLabels(s.attrs), s.count)
	}
}

// Observer is what an observable gauge's callback reports values to.
type Observer func(value uint64, attrs ...KeyValue)

type observableGauge struct {
	name, description string
	callback          func(observe Observer)
}

// ObservableGauge registers a gauge whose values are produced by callback
// each time the registry is rendered.
func (m *Meter) ObservableGauge(name, description string, callback func(observe Observer)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instruments[name] = &observableGauge{name: name, description: description, callback: callback}
}

func (g *observableGauge) collect() map[string]*counterSeries {
	series := map[string]*counterSeries{}
	g.callback(func(value uint64, attrs ...KeyValue) {
		key, sorted := seriesKey(attrs)
		series[key] = &counterSeries{attrs: sorted, value: value}
	})
	return series
}

func (g *observableGauge) write(w io.Writer) {
	series := g.collect()
	if len(series) == 0 {
		return
	}
	writeHeader(w, g.name, g.description, "gauge")
	for _, key := range sortedKeys(series) {
		s := series[key]
		fmt.Fprintf(w, "%s%s %d\n", g.name, formatLabels(s.attrs), s.value)
	}
}

// ObservedValue runs the observable gauge called name and returns the value
// it reports for the given attributes.
func (m *Meter) ObservedValue(name string, attrs ...KeyValue) (uint64, bool) {
	m.mu.Lock()
	g, ok := m.instruments[name].(*observableGauge)
	m.mu.Unlock()
	if !ok {
		return 0, false
	}
	key, _ := seriesKey(attrs)
	s := g.collect()[key]
	if s == nil {
		return 0, false
	}
	return s.value, true
}

// WritePrometheus renders every instrument in Prometheus text format,
// ordered by name.
func (m *Meter) WritePrometheus(w io.Writer) {
	m.mu.Lock()
	names := sortedKeys(m.instruments)
	instruments := make([]instrument, len(names))
	for i, name := range names {
		instruments[i] = m.instruments[name]
	}
	m.mu.Unlock()
	for _, in := range instruments {
		in.write(w)
	}
}
