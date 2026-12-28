package enginehost

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/testutil/fakeengine"
)

func engineActiveState(snap metrics.Snapshot, engine string) []string {
	var states []string
	for _, e := range snap.EngineStates {
		if e.Engine == engine && e.Active {
			states = append(states, e.State)
		}
	}
	return states
}

func assertEngineReadyMetrics(t *testing.T, reg *metrics.Registry, engine string) {
	t.Helper()
	snap := reg.Snapshot()
	states := engineActiveState(snap, engine)
	if len(states) != 1 || states[0] != "ready" {
		t.Fatalf("active engine states for %q = %v, want [ready] (all: %s)",
			engine, states, snap.EngineStatesString())
	}
	if dead, ok := engineBoolMetric(snap.EngineDead, engine); !ok || dead {
		t.Fatalf("engine_dead for %q = %v (present=%v), want false", engine, dead, ok)
	}
	if pending, ok := enginePendingMetric(snap.EngineRecoveryPending, engine); !ok || pending {
		t.Fatalf("engine_recovery_pending for %q = %v (present=%v), want false", engine, pending, ok)
	}
}

// TestReconcileReplaceKeepsReadyMetricsAfterRetire reproduces the reload
// stale-shutdown bug: an eager engine is warmed and made READY, then replaced
// twice (including restoring the original config value). The superseded
// generation's manager teardown must not publish a READY→DEAD shutdown
// transition or overwrite the current generation's per-engine state gauges.
func TestReconcileReplaceKeepsReadyMetricsAfterRetire(t *testing.T) {
	logBuf := &recLogBuffer{}
	reg := metrics.New()
	dir := fakeEngineDir(t, "anchor", "alpha")
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := anchorSupervisor(t, dir, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base := t.TempDir()

	desiredFor := func(version, suffix string) (DesiredEngine, string) {
		echoPath := filepath.Join(base, version+"-echo-"+suffix+".json")
		marker := filepath.Join(base, version+"-spawn-"+suffix)
		cfg := quickFakeConfig(echoPath, marker, func(c *fakeengine.Config) {
			c.Voices = []fakeengine.VoiceConfig{{Name: "voice-" + version, Language: "en-US"}}
		})
		return fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict, cfg), echoPath
	}

	// Initial add of the eager engine: Prepare warms it before Commit.
	v1, echo1 := desiredFor("v1", "0")
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), v1})
	if err != nil {
		t.Fatalf("PlanReconcile add: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare add: %v", err)
	}
	s.Commit(prep)
	rep1 := waitEcho(t, echo1)
	assertEngineReadyMetrics(t, reg, "alpha")

	// Two replacements: v1→v2, then restore v2→v1 (the reload path where a
	// config value was restored and the generation-6 symptom appeared).
	seq := []struct {
		version string
		suffix  string
		want    string
	}{
		{"v2", "1", "voice-v2"},
		{"v1", "2", "voice-v1"},
	}
	prevPID := rep1.PID
	for _, step := range seq {
		desired, echoPath := desiredFor(step.version, step.suffix)
		plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), desired})
		if err != nil {
			t.Fatalf("PlanReconcile replace %s: %v", step.version, err)
		}
		if len(plan.Replace) != 1 || plan.Replace[0].Name != "alpha" {
			t.Fatalf("Plan.Replace = %v, want [alpha]", desiredNames(plan.Replace))
		}
		oldP := pluginByName(t, s, "alpha")
		oldPID := prevPID
		prep, err = s.Prepare(ctx, plan)
		if err != nil {
			t.Fatalf("Prepare replace %s: %v", step.version, err)
		}
		// The staged replacement is READY/warmed before Commit, while the old
		// generation is still current: metrics must still report ready (not
		// clobbered by the uncommitted generation either).
		assertEngineReadyMetrics(t, reg, "alpha")
		retired := s.Commit(prep)
		if retired.Len() != 1 || retired.Names()[0] != "alpha" {
			t.Fatalf("Retired = %v, want [alpha]", retired.Names())
		}
		rep := waitEcho(t, echoPath)
		if rep.PID == prevPID {
			t.Fatalf("replacement %s reused old pid %d", step.version, prevPID)
		}
		prevPID = rep.PID
		newP := pluginByName(t, s, "alpha")
		if newP == oldP {
			t.Fatalf("Commit did not swap generation for %s", step.version)
		}

		// Retire the superseded generation and wait for its manager teardown.
		s.Retire(ctx, retired)
		waitGenerationReleased(t, s, oldP, 10*time.Second)
		waitProcessGone(t, oldPID, 5*time.Second)
		// Old generation is stopped; current state/metrics must remain READY.
		snap := s.DirectorySnapshot()
		st := findStatusInSnapshot(t, snap, "alpha")
		if st.State != StateReady.String() || st.PID != rep.PID {
			t.Fatalf("status after replace %s = %+v, want READY pid %d", step.version, st, rep.PID)
		}
		if cat, ok := snap.Catalog("alpha"); !ok || cat == nil || len(cat.Voices) != 1 || cat.Voices[0].Name != step.want {
			t.Fatalf("catalog after replace %s = %+v ok=%v, want %s", step.version, cat, ok, step.want)
		}
		assertEngineReadyMetrics(t, reg, "alpha")
	}

	for _, line := range strings.Split(logBuf.String(), "\n") {
		if strings.Contains(line, "state transition") &&
			strings.Contains(line, "engine=alpha") &&
			strings.Contains(line, "to=DEAD") {
			t.Fatalf("superseded generation emitted a misleading DEAD transition: %s", line)
		}
	}
}

// TestReconcileDiscardPreparedKeepsCurrentMetrics covers the aborted-reload
// variant: a staged replacement reaches READY (after warmup) during Prepare
// but never commits. Discarding it must not publish a READY→DEAD shutdown
// transition or overwrite the still-current generation's state metrics.
func TestReconcileDiscardPreparedKeepsCurrentMetrics(t *testing.T) {
	logBuf := &recLogBuffer{}
	reg := metrics.New()
	dir := fakeEngineDir(t, "anchor", "alpha")
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := anchorSupervisor(t, dir, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base := t.TempDir()

	v1Echo := filepath.Join(base, "v1-echo.json")
	v1 := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(v1Echo, filepath.Join(base, "v1-spawn"), func(c *fakeengine.Config) {
			c.Voices = []fakeengine.VoiceConfig{{Name: "voice-v1", Language: "en-US"}}
		}))
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), v1})
	if err != nil {
		t.Fatalf("PlanReconcile add: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare add: %v", err)
	}
	s.Commit(prep)
	waitEcho(t, v1Echo)
	oldP := pluginByName(t, s, "alpha")

	v2 := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(filepath.Join(base, "v2-echo.json"), filepath.Join(base, "v2-spawn"), func(c *fakeengine.Config) {
			c.Voices = []fakeengine.VoiceConfig{{Name: "voice-v2", Language: "en-US"}}
		}))
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), v2})
	if err != nil {
		t.Fatalf("PlanReconcile replace: %v", err)
	}
	if len(plan.Replace) != 1 || plan.Replace[0].Name != "alpha" {
		t.Fatalf("Plan.Replace = %v, want [alpha]", desiredNames(plan.Replace))
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare replace: %v", err)
	}
	// Staged replacement is READY; aborting the reload discards it.
	assertEngineReadyMetrics(t, reg, "alpha")
	prep.Discard()

	if got := pluginByName(t, s, "alpha"); got != oldP {
		t.Fatalf("discard changed the current generation")
	}
	if st := findStatus(t, s, "alpha"); st.State != StateReady.String() {
		t.Fatalf("current status after discard = %+v, want READY", st)
	}
	assertEngineReadyMetrics(t, reg, "alpha")
	for _, line := range strings.Split(logBuf.String(), "\n") {
		if strings.Contains(line, "state transition") &&
			strings.Contains(line, "engine=alpha") &&
			strings.Contains(line, "to=DEAD") {
			t.Fatalf("discarded staged generation emitted a misleading DEAD transition: %s", line)
		}
	}
}
