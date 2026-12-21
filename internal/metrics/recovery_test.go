package metrics

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEngineRecoveryMetricsSnapshotAndPrometheus(t *testing.T) {
	reg := New()
	reg.EngineRecoveryAttempt("zeta")
	reg.EngineRecoveryAttempt("alpha")
	reg.EngineRecoveryAttempt("alpha")
	reg.EngineRecoveryFailure("alpha")
	reg.EngineRecoveryOK("zeta")
	reg.EngineRecoveryPending("alpha", true)
	reg.EngineRecoveryPending("zeta", false)
	reg.ObserveEngineRecoveryCooldown(10 * time.Second)
	reg.ObserveEngineRecoveryCooldown(5 * time.Minute)

	snap := reg.Snapshot()
	if len(snap.EngineRecoveryAttempts) != 2 ||
		snap.EngineRecoveryAttempts[0].Engine != "alpha" || snap.EngineRecoveryAttempts[0].Count != 2 ||
		snap.EngineRecoveryAttempts[1].Engine != "zeta" || snap.EngineRecoveryAttempts[1].Count != 1 {
		t.Fatalf("EngineRecoveryAttempts = %+v, want sorted alpha=2,zeta=1", snap.EngineRecoveryAttempts)
	}
	if len(snap.EngineRecoveryFailures) != 1 ||
		snap.EngineRecoveryFailures[0].Engine != "alpha" || snap.EngineRecoveryFailures[0].Count != 1 {
		t.Fatalf("EngineRecoveryFailures = %+v, want alpha=1", snap.EngineRecoveryFailures)
	}
	if len(snap.EngineRecoveries) != 1 ||
		snap.EngineRecoveries[0].Engine != "zeta" || snap.EngineRecoveries[0].Count != 1 {
		t.Fatalf("EngineRecoveries = %+v, want zeta=1", snap.EngineRecoveries)
	}
	if len(snap.EngineRecoveryPending) != 2 ||
		snap.EngineRecoveryPending[0].Engine != "alpha" || !snap.EngineRecoveryPending[0].Pending ||
		snap.EngineRecoveryPending[1].Engine != "zeta" || snap.EngineRecoveryPending[1].Pending {
		t.Fatalf("EngineRecoveryPending = %+v, want sorted alpha=true,zeta=false", snap.EngineRecoveryPending)
	}
	cd := snap.EngineRecoveryCooldown
	if cd.Count != 2 || cd.Sum != 5*time.Minute+10*time.Second {
		t.Fatalf("EngineRecoveryCooldown count=%d sum=%v, want 2 / 5m10s", cd.Count, cd.Sum)
	}
	// Bucket bounds are 1,5,15,30,60,120,300,600,1800,3600 seconds (+Inf).
	wantBounds := []time.Duration{
		time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second,
		time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute,
		30 * time.Minute, time.Hour,
	}
	if len(cd.Buckets) != len(wantBounds)+1 {
		t.Fatalf("cooldown buckets = %d, want %d (+Inf)", len(cd.Buckets), len(wantBounds)+1)
	}
	for i, want := range wantBounds {
		if cd.Buckets[i].UpperBound != want {
			t.Errorf("bucket %d upper = %v, want %v", i, cd.Buckets[i].UpperBound, want)
		}
	}
	// 10s is <= 15s (third finite bucket) and 5m is <= 5m (seventh).
	if got := cd.Buckets[2].Cumulative; got != 1 {
		t.Errorf("bucket <=15s cumulative = %d, want 1", got)
	}
	if got := cd.Buckets[6].Cumulative; got != 2 {
		t.Errorf("bucket <=5m cumulative = %d, want 2", got)
	}
	if cd.Overflow != 0 {
		t.Errorf("overflow = %d, want 0", cd.Overflow)
	}

	var b bytes.Buffer
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	text := b.String()
	for _, want := range []string{
		`# HELP voicegod_engine_dead 1 when an engine is DEAD (recoverable or terminal); see voicegod_engine_recovery_pending. 0 otherwise.`,
		`# TYPE voicegod_engine_recovery_attempts_total counter`,
		`voicegod_engine_recovery_attempts_total{engine="alpha"} 2`,
		`voicegod_engine_recovery_attempts_total{engine="zeta"} 1`,
		`# TYPE voicegod_engine_recovery_failures_total counter`,
		`voicegod_engine_recovery_failures_total{engine="alpha"} 1`,
		`# TYPE voicegod_engine_recoveries_total counter`,
		`voicegod_engine_recoveries_total{engine="zeta"} 1`,
		`# TYPE voicegod_engine_recovery_pending gauge`,
		`voicegod_engine_recovery_pending{engine="alpha"} 1`,
		`voicegod_engine_recovery_pending{engine="zeta"} 0`,
		`# TYPE voicegod_engine_recovery_cooldown_seconds histogram`,
		`voicegod_engine_recovery_cooldown_seconds_bucket{le="1"} 0`,
		`voicegod_engine_recovery_cooldown_seconds_bucket{le="15"} 1`,
		`voicegod_engine_recovery_cooldown_seconds_bucket{le="300"} 2`,
		`voicegod_engine_recovery_cooldown_seconds_bucket{le="+Inf"} 2`,
		`voicegod_engine_recovery_cooldown_seconds_count 2`,
		`voicegod_engine_recovery_cooldown_seconds_sum 310`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Prometheus output missing %q:\n%s", want, text)
		}
	}
	// Per-engine series sorted by engine name for deterministic output.
	if ai, zi := strings.Index(text, `voicegod_engine_recovery_attempts_total{engine="alpha"}`),
		strings.Index(text, `voicegod_engine_recovery_attempts_total{engine="zeta"}`); ai < 0 || zi < 0 || ai > zi {
		t.Errorf("recovery attempt series not sorted: alpha=%d zeta=%d", ai, zi)
	}
}

func TestEngineRecoveryMetricsReporterAttrs(t *testing.T) {
	reg := New()
	reg.EngineRecoveryAttempt("a")
	reg.EngineRecoveryAttempt("b")
	reg.EngineRecoveryFailure("a")
	reg.EngineRecoveryOK("a")
	reg.EngineRecoveryPending("a", true)
	reg.ObserveEngineRecoveryCooldown(30 * time.Second)

	var b bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelInfo}))
	reg.LogSnapshot(logger)
	out := b.String()
	for _, want := range []string{
		"engine_recovery_attempts=2",
		"engine_recovery_failures=1",
		"engine_recoveries=1",
		"engine_recovery_pending=1",
		"engine_recovery_cooldown_count=1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("reporter output missing %q:\n%s", want, out)
		}
	}
}

func TestEngineRecoveryMetricsConcurrent(t *testing.T) {
	reg := New()
	var wg sync.WaitGroup
	const workers = 8
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := string(rune('a' + i))
			for j := 0; j < 50; j++ {
				reg.EngineRecoveryAttempt(name)
				reg.EngineRecoveryFailure(name)
				reg.EngineRecoveryOK(name)
				reg.EngineRecoveryPending(name, j%2 == 0)
				reg.ObserveEngineRecoveryCooldown(time.Duration(j+1) * time.Second)
			}
		}(i)
	}
	wg.Wait()
	snap := reg.Snapshot()
	if len(snap.EngineRecoveryAttempts) != workers {
		t.Errorf("attempts engines = %d, want %d", len(snap.EngineRecoveryAttempts), workers)
	}
	for _, c := range snap.EngineRecoveryAttempts {
		if c.Count != 50 {
			t.Errorf("engine %s attempts = %d, want 50", c.Engine, c.Count)
		}
	}
	if snap.EngineRecoveryCooldown.Count != workers*50 {
		t.Errorf("cooldown count = %d, want %d", snap.EngineRecoveryCooldown.Count, workers*50)
	}
}

func TestEngineRecoveryMetricsNilRegistrySafe(t *testing.T) {
	var reg *Registry
	reg.EngineRecoveryAttempt("x")
	reg.EngineRecoveryFailure("x")
	reg.EngineRecoveryOK("x")
	reg.EngineRecoveryPending("x", true)
	reg.ObserveEngineRecoveryCooldown(time.Second)
	reg.LogSnapshot(slog.New(slog.DiscardHandler))
}
