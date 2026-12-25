package metrics

import (
	"strings"
	"testing"
)

func TestSinkUnderrunPerModuleMetric(t *testing.T) {
	var nilReg *Registry
	nilReg.SinkUnderrunsAddFor("pipewire", "pipewire", 3) // nil-safe
	nilReg.SinkUnderrunsAddFor("", "", 2)

	r := New()
	r.SinkUnderrunsAddFor("pipewire", "pipewire", 2)
	r.SinkUnderrunsAddFor("pipewire", "pipewire", 3)
	r.SinkUnderrunsAddFor("ep-alsa", "alsa", 4)
	r.SinkUnderrunsAddFor("ep-fallback", "", 5) // empty kind falls back to module
	r.SinkUnderrunsAddFor("", "pipewire", 1)    // aggregate only, no invented label
	r.SinkUnderrunsAddFor("pipewire", "pipewire", 0)
	r.SinkUnderrunsAdd(7) // legacy aggregate-only path

	s := r.Snapshot()
	if s.SinkUnderruns != 22 {
		t.Fatalf("SinkUnderruns = %d, want 22", s.SinkUnderruns)
	}
	want := []SinkUnderrunCount{
		{Module: "ep-alsa", Kind: "alsa", Count: 4},
		{Module: "ep-fallback", Kind: "ep-fallback", Count: 5},
		{Module: "pipewire", Kind: "pipewire", Count: 5},
	}
	if len(s.SinkUnderrunCounts) != len(want) {
		t.Fatalf("SinkUnderrunCounts = %+v, want %+v", s.SinkUnderrunCounts, want)
	}
	for i := range want {
		if s.SinkUnderrunCounts[i] != want[i] {
			t.Errorf("SinkUnderrunCounts[%d] = %+v, want %+v", i, s.SinkUnderrunCounts[i], want[i])
		}
	}

	var b strings.Builder
	if err := r.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := b.String()
	for _, line := range []string{
		"voicegod_sink_underruns_total 22\n",
		`voicegod_sink_underruns_total{module="ep-alsa",kind="alsa"} 4`,
		`voicegod_sink_underruns_total{module="ep-fallback",kind="ep-fallback"} 5`,
		`voicegod_sink_underruns_total{module="pipewire",kind="pipewire"} 5`,
	} {
		if !strings.Contains(out, line) {
			t.Errorf("prometheus output missing %q\n%s", line, out)
		}
	}
	first := strings.Index(out, `voicegod_sink_underruns_total{module="ep-alsa"`)
	second := strings.Index(out, `voicegod_sink_underruns_total{module="ep-fallback"`)
	third := strings.Index(out, `voicegod_sink_underruns_total{module="pipewire"`)
	if first < 0 || second < first || third < second {
		t.Errorf("labeled underrun series not sorted by module/kind\n%s", out)
	}
}

func TestSinkUnderrunsAddLegacyStaysAggregateOnly(t *testing.T) {
	r := New()
	r.SinkUnderrunsAdd(7)
	s := r.Snapshot()
	if s.SinkUnderruns != 7 {
		t.Fatalf("SinkUnderruns = %d, want 7", s.SinkUnderruns)
	}
	if len(s.SinkUnderrunCounts) != 0 {
		t.Fatalf("SinkUnderrunCounts = %+v, want none for aggregate-only callers", s.SinkUnderrunCounts)
	}
}
