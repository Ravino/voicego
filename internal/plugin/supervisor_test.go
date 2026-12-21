package enginehost

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestEagerSpawnAndCatalog: discovery finds the stub; eager spawn → READY;
// GetInfo/ListVoices/ListLanguages catalog is cached (SPEC_V2 §3, §7.1).
func TestEagerSpawnAndCatalog(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
sample_rate = 24000`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	st, ok := s.State("stub")
	if !ok || st != StateReady {
		t.Fatalf("want READY, got %s (ok=%v)", st, ok)
	}

	cat, ok := s.Catalog("stub")
	if !ok || cat == nil {
		t.Fatal("expected cached catalog after eager spawn")
	}
	if cat.Info.GetName() != "stub" {
		t.Errorf("EngineInfo.name = %q, want stub", cat.Info.GetName())
	}
	if len(cat.Voices) == 0 {
		t.Error("expected voices in catalog")
	}
	if len(cat.Languages) == 0 {
		t.Error("expected languages in catalog")
	}
	if !cat.Validation.GetValid() {
		t.Error("expected Validate valid=true")
	}
	if cat.Info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v, want S16LE", cat.Info.GetDefaultFormat())
	}
}

// TestSynthesizeStream: a SPEAK against a READY stub yields a stream of silence
// chunks at the configured rate/format, terminated by EOF (SPEC_V2 §2.1, §11).
func TestSynthesizeStream(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
sample_rate = 24000
duration_per_char = "10ms"
min_duration = "100ms"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	client, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "hello world",
		Voice:       "stub-en-us",
		UtteranceId: "u1",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	var chunks, pcm int
	var firstRate uint32
	for {
		c, e := st.Recv()
		if e != nil {
			if errors.Is(e, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", e)
		}
		chunks++
		if len(c.GetPcm()) > 0 {
			pcm++
			if firstRate == 0 {
				firstRate = c.GetSampleRate()
			}
			if c.GetFormat() != enginev1.PCMFormat_PCM_S16LE {
				t.Errorf("chunk format = %v, want S16LE", c.GetFormat())
			}
		}
	}
	if chunks == 0 || pcm == 0 {
		t.Fatalf("expected PCM chunks, got chunks=%d pcm=%d", chunks, pcm)
	}
	if firstRate != 24000 {
		t.Errorf("chunk sample_rate = %d, want 24000", firstRate)
	}
}

// TestSynthesizeF32LEAndMarks: f32le format end-to-end + interleaved IndexMarks
// in stream order (SPEC_V2 §1.4, §2.4, §11).
func TestSynthesizeF32LEAndMarks(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
sample_rate = 22050
format = "f32le"
duration_per_char = "5ms"
min_duration = "400ms"
emit_marks = true
marks = ["m1@100ms", "m2@300ms"]`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, _ := s.EnsureReady(ctx, "stub")
	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "longer text here", UtteranceId: "u2"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	var marks []string
	var sawF32 bool
	for {
		c, e := st.Recv()
		if e != nil {
			if errors.Is(e, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", e)
		}
		if len(c.GetPcm()) > 0 && c.GetFormat() == enginev1.PCMFormat_PCM_F32LE {
			sawF32 = true
		}
		if m := c.GetMark(); m != nil {
			marks = append(marks, m.GetName())
		}
	}
	if !sawF32 {
		t.Error("expected f32le PCM chunks")
	}
	if len(marks) != 2 || marks[0] != "m1" || marks[1] != "m2" {
		t.Errorf("marks = %v, want [m1 m2] in order", marks)
	}
}

// TestCancelMidStream: cancelling the Synthesize context stops the stream
// promptly (SPEC_V2 §2.3 guaranteed stop). Uses ignore_cancel so ONLY the
// stream-context cancel can stop it.
func TestCancelMidStream(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
ignore_cancel = true
duration_per_char = "50ms"
min_duration = "10s"`) // long utterance so we can cancel mid-stream
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	bctx, bcancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bcancel()
	if err := s.Boot(bctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, _ := s.EnsureReady(bctx, "stub")

	streamCtx, streamCancel := context.WithCancel(context.Background())
	st, err := client.Synthesize(streamCtx, &enginev1.SynthRequest{Text: "x", UtteranceId: "u3"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Read one chunk to confirm the stream started, then cancel.
	if _, e := st.Recv(); e != nil {
		t.Fatalf("first Recv: %v", e)
	}
	streamCancel()

	// Subsequent Recv must terminate (cancelled) rather than hang the test.
	done := make(chan error, 1)
	go func() {
		for {
			_, e := st.Recv()
			if e != nil {
				done <- e
				return
			}
		}
	}()
	select {
	case <-done:
		// The stream terminated (either a CANCELLED error — the typical case —
		// or a clean EOF if the engine closed on ctx cancel). Either is a valid
		// "stopped promptly" outcome; the assertion is simply that it did stop
		// and did not hang past the deadline below.
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not stop within 3s after context cancel")
	}

	// The engine should still be healthy (cancel is not a crash): READY again.
	waitState(t, s, "stub", StateReady, 3*time.Second)
}

// TestCancelRPC: an engine with supports_cancel honours the cooperative Cancel
// RPC (SPEC_V2 §2.3 mechanism 2): Cancel accepts an in-flight utterance ID and
// rejects an unknown/completed ID.
func TestCancelRPC(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	startMarker := filepath.Join(t.TempDir(), "started.marker")
	cfgPath := writeStubConfig(t, `mode = "slow_synth"
first_chunk_delay = "2s"
start_marker = "`+startMarker+`"
min_duration = "10ms"`)
	// Lazy so Boot does not run warmup Synthesize against the slow mode.
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	if accepted, err := client.Cancel(ctx, "u-unknown"); err != nil {
		t.Fatalf("Cancel unknown: %v", err)
	} else if accepted {
		t.Error("Cancel of unknown utterance accepted=true, want false")
	}
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	stream, err := client.Synthesize(sctx, &enginev1.SynthRequest{
		Text:        "cancel me",
		Voice:       "stub-en-us",
		UtteranceId: "u-active",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, statErr := os.Stat(startMarker); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("synthesize never reached start marker")
		}
		time.Sleep(2 * time.Millisecond)
	}
	accepted, err := client.Cancel(ctx, "u-active")
	if err != nil {
		t.Fatalf("Cancel active: %v", err)
	}
	if !accepted {
		t.Error("expected supports_cancel stub to accept Cancel for in-flight utterance")
	}
	scancel()
	for {
		if _, rerr := stream.Recv(); rerr != nil {
			break
		}
	}
}

// TestGracefulShutdown: Shutdown drives the stub to exit cleanly within the
// configured timeouts (SPEC_V2 §3 graceful shutdown).
func TestGracefulShutdown(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	cfg := Config{
		Logger:             testLogger(t),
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	waitState(t, s, "stub", StateReady, 5*time.Second)

	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	start := time.Now()
	if err := s.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("shutdown took %s, want < 5s", elapsed)
	}
	// Idempotent.
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
}

// TestShutdownNeverSpawnedLazy: Shutdown of a REGISTERED, never-spawned lazy
// engine is a no-op for that engine (no process to drain/kill) and completes
// promptly (SPEC_V2 §3 graceful shutdown — "a REGISTERED never-spawned lazy
// engine has no process and is skipped").
func TestShutdownNeverSpawnedLazy(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	cfg := Config{
		Logger:             testLogger(t),
		RuntimeBase:        shortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		ShutdownRPCTimeout: 1 * time.Second,
		KillTimeout:        2 * time.Second,
		Backoff:            fastBackoff(),
	}
	s, err := New(cfg, dir, []EngineSpec{{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if st, _ := s.State("stub"); st != StateRegistered {
		t.Fatalf("lazy engine state = %s, want REGISTERED (never spawned)", st)
	}
	sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer scancel()
	start := time.Now()
	if err := s.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown of never-spawned lazy engine: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Errorf("shutdown of never-spawned engine took %s, want near-instant", elapsed)
	}
}

// TestManagerPanicContainedAtOuterBoundary (R7): a panic escaping the manager
// loop outside protect() (here the manager observe hook) is contained at the
// outer safego.Go boundary instead of taking down the daemon; the deferred
// teardown and WaitGroup Done still run so Shutdown completes.
func TestManagerPanicContainedAtOuterBoundary(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) { c.Logger = logger })
	p := s.plugins["stub"]
	var armed atomic.Bool
	p.managerObserveHook = func() {
		if armed.Load() {
			panic("injected outer manager panic")
		}
	}
	bootSupervisor(t, s)
	armed.Store(true)
	if err := s.KickSpawn("stub"); err != nil {
		t.Fatalf("KickSpawn: %v", err)
	}
	waitForCond(t, "outer manager panic contained", 5*time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, "panic contained") &&
			strings.Contains(logs, `"plugin.manage"`)
	})
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	if err := s.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown after contained manager panic: %v", err)
	}
}

// TestManagerTeardownPanicContainedAtOuterBoundary (R7): a panic during the
// deferred teardownOnExit (here a panicking logger sink on the shutdown state
// transition) is contained at the outer safego.Go boundary, and WaitGroup Done
// still runs before the panic unwinds out of manage.
func TestManagerTeardownPanicContainedAtOuterBoundary(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	var logBuf recLogBuffer
	handler := newPanicLogHandler(
		slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		stateTransitionTo("DEAD"),
	)
	logger := slog.New(handler)
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) { c.Logger = logger })
	p := s.plugins["stub"]
	// Put the never-spawned engine in a state teardownOnExit publishes as DEAD,
	// without starting a child process. Do it from the manager loop itself,
	// gated until after Boot's anyAvailable check (DISCOVERED is not counted as
	// available), and wait for it before Shutdown so the mutation is ordered
	// with the loop and cannot race the cancellation.
	var once sync.Once
	proceed := make(chan struct{})
	discovered := make(chan struct{})
	p.managerObserveHook = func() {
		once.Do(func() {
			<-proceed
			p.setState(StateDiscovered, nil)
			close(discovered)
		})
	}
	bootSupervisor(t, s)
	close(proceed)
	select {
	case <-discovered:
	case <-time.After(5 * time.Second):
		t.Fatal("manager loop did not run observe hook to set DISCOVERED")
	}

	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	if err := s.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown with panicking teardown log: %v", err)
	}
	if !handler.panicked() {
		t.Fatal("teardown state transition did not trigger the injected panic")
	}
	// managerWG.Done is deferred before teardownOnExit in manage(), so it runs
	// during panic unwinding and Shutdown returns before the safego.Recover
	// wrapper logs "panic contained". Wait for that goroutine's log.
	waitForCond(t, "outer containment log for teardown panic", 5*time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, "panic contained") &&
			strings.Contains(logs, `"plugin.manage"`)
	})
}
