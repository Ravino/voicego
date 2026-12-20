package enginehost

import (
	"bytes"
	"context"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestWarmup_EagerEngineLogsWarmedAtBoot proves the warmup runs on eager-load
// engines and emits the "engine warmed" line during Boot — i.e. the cold-load
// path moves from first-SPEAK to boot. The stub engine has no expensive cold
// load, so this checks the wiring + log line, not a timing delta.
func TestWarmup_EagerEngineLogsWarmedAtBoot(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
sample_rate = 24000
duration_per_char = "1ms"
min_duration = "5ms"`)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{buf: &logBuf, mu: &logMu},
		&slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := Config{
		Logger:             logger,
		RuntimeBase:        shortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 1 * time.Second,
		KillTimeout:        2 * time.Second,
		Backoff:            fastBackoff(),
	}
	s, err := New(cfg, dir, []EngineSpec{{Name: "stub", Load: LoadEager, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("want READY after Boot (warmup must NOT block READY), got %s", st)
	}

	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(out, "engine warmed") {
		t.Fatalf("expected an 'engine warmed' log line for the eager stub; got:\n%s", out)
	}
	if !strings.Contains(out, "engine=stub") {
		t.Errorf("expected warmup line tagged engine=stub (slog .With attached); got:\n%s", out)
	}
}

// TestWarmup_LazyEngineNotWarmed proves a lazy engine is NOT warmed at boot:
// it stays REGISTERED and no warmup line appears for it. The cold-load is
// intentional on lazy (the engine spawns at first SPEAK).
func TestWarmup_LazyEngineNotWarmed(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{buf: &logBuf, mu: &logMu},
		&slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := Config{
		Logger:             logger,
		RuntimeBase:        shortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 1 * time.Second,
		KillTimeout:        2 * time.Second,
		Backoff:            fastBackoff(),
	}
	s, err := New(cfg, dir, []EngineSpec{{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if st, _ := s.State("stub"); st != StateRegistered {
		t.Fatalf("lazy engine state = %s, want REGISTERED (not spawned, not warmed)", st)
	}

	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()
	if strings.Contains(out, "engine warmed") {
		t.Fatalf("lazy engine MUST NOT be warmed at boot; saw warmup line:\n%s", out)
	}
}

// TestWarmup_FailureKeepsEngineReady proves warmup is an OPTIMISATION: when the
// warmup Synthesize fails, the engine STAYS READY (the next real SPEAK will
// pay the cold-load instead). The stub's error_synth mode returns a gRPC
// error mid-stream; the warmup should observe it, WARN-log, and leave the
// engine READY.
func TestWarmup_FailureKeepsEngineReady(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "error_synth"
error_code = "INTERNAL"`)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{buf: &logBuf, mu: &logMu},
		&slog.HandlerOptions{Level: slog.LevelWarn}))

	cfg := Config{
		Logger:             logger,
		RuntimeBase:        shortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 1 * time.Second,
		KillTimeout:        2 * time.Second,
		Backoff:            fastBackoff(),
	}
	s, err := New(cfg, dir, []EngineSpec{{Name: "stub", Load: LoadEager, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot must succeed even when warmup fails: %v", err)
	}
	// The engine MUST stay READY — warmup failure is recoverable.
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("engine state after warmup failure = %s, want READY (warmup is an optimisation, not correctness)", st)
	}
	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(out, "warmup") {
		t.Errorf("expected a WARN log about warmup failure; got:\n%s", out)
	}
}

// TestWarmup_NoGoroutineLeak proves the warmup path does not leak goroutines:
// before and after a Boot+Shutdown cycle on an eager engine, the goroutine
// count returns to its baseline (within a small slack for runtime-owned
// goroutines).
func TestWarmup_NoGoroutineLeak(t *testing.T) {
	// Deliberately NOT t.Parallel: runtime.NumGoroutine is process-wide and
	// parallel plugin tests spawn supervisors/watchdogs, which made this
	// comparison flaky under -race. Non-parallel tests never overlap with
	// t.Parallel tests in the same package.
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
duration_per_char = "1ms"
min_duration = "5ms"`)

	// Warm-up the runtime caches so the baseline is stable.
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()

	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := s.Shutdown(sctx); err != nil {
		scancel()
		t.Fatalf("Shutdown: %v", err)
	}
	scancel()

	// Give the runtime a beat to reap the per-plugin manager + health goroutines.
	deadline := time.Now().Add(3 * time.Second)
	var after int
	for time.Now().Before(deadline) {
		runtime.GC()
		after = runtime.NumGoroutine()
		if after <= before+2 { // 2 slack for transient gRPC/runtime
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("goroutine leak suspected: before=%d after=%d (allow before+2 slack)", before, after)
}

// syncWriter is a goroutine-safe writer wrapper for capturing slog output
// from tests. slog handlers are not guaranteed to serialise concurrent writes
// to their io.Writer; we provide our own mutex to keep -race quiet.
type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
