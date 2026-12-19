package enginehost

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"voicego/internal/metrics"
)

// TestWedgeCrashReasonAndSingleRestartCount drives RestartOnWedge through a
// real manager and verifies the crash is classified reason="wedge", the
// dispatcher-facing log carries cause=wedge, and the unlabeled restarts total
// equals the sum of per-engine restarts (no double counting).
func TestWedgeCrashReasonAndSingleRestartCount(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if _, err := s.EnsureReady(ctx, "stub"); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	if err := s.RestartOnWedge("stub"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	if err := s.RestartOnWedge("no-such-engine"); err == nil {
		t.Error("RestartOnWedge on unknown engine = nil, want error")
	}

	deadline := time.Now().Add(8 * time.Second)
	var text string
	for {
		text = scrapeMetrics(t, reg)
		if strings.Contains(text, `voicegod_engine_crashes_total{engine="stub",reason="wedge"} 1`) &&
			strings.Contains(text, `voicegod_engine_restarts_total{engine="stub"} 1`) &&
			strings.Contains(text, `voicegod_engine_restarts_total 1`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wedge crash/restart metrics not observed:\n%s", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitState(t, s, "stub", StateReady, 5*time.Second)

	snap := reg.Snapshot()
	var perEngine uint64
	for _, c := range snap.EngineRestartsOK {
		perEngine += c.Count
	}
	if snap.EngineRestarts != perEngine || snap.EngineRestarts != 1 {
		t.Errorf("EngineRestarts=%d perEngineSum=%d, want both 1", snap.EngineRestarts, perEngine)
	}
	if snap.EngineRestartTriggers != 0 {
		t.Errorf("EngineRestartTriggers = %d, want 0 (RestartOnWedge is supervisor-side)", snap.EngineRestartTriggers)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "restart-on-wedge requested") || !strings.Contains(logs, "cause=wedge") {
		t.Errorf("restart-on-wedge log missing engine/cause=wedge:\n%s", logs)
	}
}
