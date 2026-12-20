package metrics

import (
	"strings"
	"testing"
)

func TestPrometheusIncludesBuildRuntimeAndPauseMetrics(t *testing.T) {
	reg := New()
	reg.SetBuildInfo("v2.3.0-test")
	reg.PauseTransition(true)
	reg.PauseTransition(true) // counted by caller only on transitions; still monotonic here
	reg.PauseTransition(false)

	var b strings.Builder
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := b.String()

	for _, want := range []string{
		`voicegod_build_info{version="v2.3.0-test"`,
		`go_version="`,
		`goos="`,
		`goarch="`,
		`} 1`,
		"voicegod_go_goroutines ",
		"voicegod_go_memstats_heap_alloc_bytes ",
		"voicegod_go_gc_cycles_total ",
		"voicegod_process_resident_memory_bytes ",
		"voicegod_pause_active 1",
		`voicegod_pause_total{action="pause"} 2`,
		`voicegod_pause_total{action="resume"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("exposition missing %q:\n%s", want, out)
		}
	}
	if s := reg.Snapshot(); s.PauseActive != 1 {
		t.Errorf("PauseActive = %d, want 1", s.PauseActive)
	}
}

func TestPauseTransitionIgnoresUnmatchedResume(t *testing.T) {
	reg := New()
	reg.PauseTransition(false)
	reg.PauseTransition(false)
	s := reg.Snapshot()
	if s.PauseActive != 0 {
		t.Errorf("PauseActive = %d, want 0 (never negative)", s.PauseActive)
	}
	if s.PauseTotal.Resume != 0 || s.PauseTotal.Pause != 0 {
		t.Errorf("PauseTotal = %+v, want zero for unmatched resumes", s.PauseTotal)
	}
	reg.PauseTransition(true)
	reg.PauseTransition(false)
	s = reg.Snapshot()
	if s.PauseActive != 0 || s.PauseTotal.Pause != 1 || s.PauseTotal.Resume != 1 {
		t.Errorf("after paired transitions: active=%d total=%+v", s.PauseActive, s.PauseTotal)
	}
}

func TestBuildInfoDefaultsAndNilRegistry(t *testing.T) {
	reg := New()
	s := reg.Snapshot()
	if s.Build.Version == "" || s.Build.GoVersion == "" || s.Build.GoOS == "" || s.Build.GoArch == "" {
		t.Errorf("default BuildInfo incomplete: %+v", s.Build)
	}
	var nilReg *Registry
	nilReg.SetBuildInfo("x") // nil-safe
	nilReg.PauseTransition(true)
	nilReg.PauseTransition(false)
	var b strings.Builder
	if err := nilReg.WritePrometheus(&b); err != nil {
		t.Fatalf("nil WritePrometheus: %v", err)
	}
	if b.Len() != 0 {
		t.Errorf("nil registry rendered %q, want empty", b.String())
	}
}
