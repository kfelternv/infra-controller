package statecontroller

import (
	"bytes"
	"strings"
	"testing"
)

// TestHistogramUnitSuffixAppliedOnce: a histogram whose name already carries
// its unit is exposed under that name, as Core's exporter does
// (crates/site-explorer/src/metrics.rs,
// site_explorer_iteration_histogram_exposition_stays_stable).
func TestHistogramUnitSuffixAppliedOnce(t *testing.T) {
	meter := NewMeter()
	meter.Histogram("carbide_site_explorer_iteration_latency_milliseconds", "d", "ms").Record(125)
	meter.Histogram("carbide_site_explorer_phase_latency", "d", "ms").Record(5)
	var out bytes.Buffer
	meter.WritePrometheus(&out)
	text := out.String()
	if strings.Contains(text, "_milliseconds_milliseconds") {
		t.Errorf("unit suffix applied twice:\n%s", text)
	}
	for _, want := range []string{
		"carbide_site_explorer_iteration_latency_milliseconds_count 1",
		"carbide_site_explorer_phase_latency_milliseconds_count 1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}
