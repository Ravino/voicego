package metrics

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func TestEngineHealthResilienceMetrics(t *testing.T) {
	reg := New()
	reg.EngineHealthStarved("zeta")
	reg.EngineHealthStarved("alpha")
	reg.EngineHealthStarved("alpha")
	reg.EngineHealthUnresponsive("alpha")
	reg.EngineTimeoutFailure("alpha", "spawn")
	reg.EngineTimeoutFailure("alpha", "spawn")
	reg.EngineTimeoutFailure("zeta", "probe")

	snap := reg.Snapshot()
	if len(snap.EngineHealthStarved) != 2 ||
		snap.EngineHealthStarved[0].Engine != "alpha" || snap.EngineHealthStarved[0].Count != 2 ||
		snap.EngineHealthStarved[1].Engine != "zeta" || snap.EngineHealthStarved[1].Count != 1 {
		t.Fatalf("EngineHealthStarved = %+v, want sorted alpha=2,zeta=1", snap.EngineHealthStarved)
	}
	if len(snap.EngineHealthUnresponsive) != 1 ||
		snap.EngineHealthUnresponsive[0].Engine != "alpha" || snap.EngineHealthUnresponsive[0].Count != 1 {
		t.Fatalf("EngineHealthUnresponsive = %+v, want alpha=1", snap.EngineHealthUnresponsive)
	}
	if len(snap.EngineTimeoutFailures) != 2 ||
		snap.EngineTimeoutFailures[0].Engine != "alpha" || snap.EngineTimeoutFailures[0].Kind != "spawn" ||
		snap.EngineTimeoutFailures[0].Count != 2 ||
		snap.EngineTimeoutFailures[1].Engine != "zeta" || snap.EngineTimeoutFailures[1].Kind != "probe" ||
		snap.EngineTimeoutFailures[1].Count != 1 {
		t.Fatalf("EngineTimeoutFailures = %+v, want alpha/spawn=2,zeta/probe=1", snap.EngineTimeoutFailures)
	}

	var b bytes.Buffer
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	text := b.String()
	for _, want := range []string{
		`# TYPE voicegod_engine_health_starved_total counter`,
		`voicegod_engine_health_starved_total{engine="alpha"} 2`,
		`voicegod_engine_health_starved_total{engine="zeta"} 1`,
		`# TYPE voicegod_engine_health_unresponsive_total counter`,
		`voicegod_engine_health_unresponsive_total{engine="alpha"} 1`,
		`# TYPE voicegod_engine_timeout_failures_total counter`,
		`voicegod_engine_timeout_failures_total{engine="alpha",kind="spawn"} 2`,
		`voicegod_engine_timeout_failures_total{engine="zeta",kind="probe"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Prometheus output missing %q:\n%s", want, text)
		}
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	reg.LogSnapshot(logger)
	out := logBuf.String()
	for _, want := range []string{
		"engine_health_starved_total=3",
		"engine_health_unresponsive_total=1",
		"engine_timeout_failures_total=3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("reporter output missing %q:\n%s", want, out)
		}
	}
}

func TestEngineHealthResilienceMetricsNilAndConcurrent(t *testing.T) {
	var nilReg *Registry
	nilReg.EngineHealthStarved("x")
	nilReg.EngineHealthUnresponsive("x")
	nilReg.EngineTimeoutFailure("x", "spawn")

	reg := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := string(rune('a' + i))
			for j := 0; j < 25; j++ {
				reg.EngineHealthStarved(name)
				reg.EngineHealthUnresponsive(name)
				reg.EngineTimeoutFailure(name, "probe")
			}
		}(i)
	}
	wg.Wait()
	snap := reg.Snapshot()
	if len(snap.EngineHealthStarved) != 8 || len(snap.EngineHealthUnresponsive) != 8 || len(snap.EngineTimeoutFailures) != 8 {
		t.Fatalf("series counts = %d/%d/%d, want 8/8/8",
			len(snap.EngineHealthStarved), len(snap.EngineHealthUnresponsive), len(snap.EngineTimeoutFailures))
	}
	for _, c := range snap.EngineTimeoutFailures {
		if c.Count != 25 || c.Kind != "probe" {
			t.Errorf("timeout failure series = %+v, want 25/probe", c)
		}
	}
}
