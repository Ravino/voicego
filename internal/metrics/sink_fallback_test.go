package metrics

import (
	"strings"
	"testing"
)

func TestSinkFallbackMetric(t *testing.T) {
	var nilReg *Registry
	nilReg.SinkFallback("pipewire", "alsa") // nil-safe

	r := New()
	r.SinkFallback("pipewire", "alsa")
	r.SinkFallback("pipewire", "alsa")
	r.SinkFallback("alsa", "null")

	s := r.Snapshot()
	if len(s.SinkFallbacks) != 2 {
		t.Fatalf("SinkFallbacks = %+v, want 2 entries", s.SinkFallbacks)
	}
	if s.SinkFallbacks[0].From != "alsa" || s.SinkFallbacks[0].To != "null" || s.SinkFallbacks[0].Count != 1 {
		t.Errorf("entry 0 = %+v, want alsa->null=1", s.SinkFallbacks[0])
	}
	if s.SinkFallbacks[1].From != "pipewire" || s.SinkFallbacks[1].To != "alsa" || s.SinkFallbacks[1].Count != 2 {
		t.Errorf("entry 1 = %+v, want pipewire->alsa=2", s.SinkFallbacks[1])
	}

	var b strings.Builder
	if err := r.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := b.String()
	for _, want := range []string{
		"# TYPE voicegod_sink_fallbacks_total counter",
		`voicegod_sink_fallbacks_total{from="pipewire",to="alsa"} 2`,
		`voicegod_sink_fallbacks_total{from="alsa",to="null"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prometheus output missing %q\n%s", want, out)
		}
	}
}
