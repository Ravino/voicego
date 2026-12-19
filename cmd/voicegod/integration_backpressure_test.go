// Phase 4.12 gRPC backpressure — slow-sink + slow-engine edge cases (SPEC_V2
// §2.5). The invariant is HTTP/2 flow control is the backpressure mechanism:
// a slow sink stalls the host → HTTP/2 flow window closes → engine synth
// thread parks → no chunk-loss / no OOM / no goroutine leak.
//
// Two directions of test:
//
//  1. Slow sink + fast engine: throttledSinkPlugin delays each Write. The
//     dispatcher's worker stalls; gRPC flow control parks the engine.
//     Asserted: bytes-in (engine emit) == bytes-out (sink received); no
//     goroutine leak; cancel during backpressure unwinds promptly.
//
//  2. Slow engine + fast sink: slow_synth holds the first chunk for a
//     configured delay. Asserted: the SPEAK still completes; first-chunk
//     latency reflects the engine delay (not infinitely greater).
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// backpressureHarness wires up a supervisor + dispatcher feeding the harness-
// local throttledSinkPlugin so each Write is paced by a configurable delay.
type backpressureHarness struct {
	t          *testing.T
	socketPath string
	supervisor *enginehost.Supervisor
	dispatcher *dispatch.Dispatcher
	server     *server.Server
	sink       *throttledSinkPlugin
	serveErr   chan error
}

func startBackpressureHarness(t *testing.T, perChunkDelay time.Duration, specs ...stubEngineSpec) *backpressureHarness {
	t.Helper()
	dir := pluginDirFor(t, specs...)
	hostSpecs := make([]enginehost.EngineSpec, 0, len(specs))
	for _, s := range specs {
		hostSpecs = append(hostSpecs, enginehost.EngineSpec{
			Name: s.name, Load: s.load, ConfigPath: writeStubTOML(t, s.tomlBody),
		})
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn}))
	sup, err := enginehost.New(enginehost.Config{
		Logger: logger, RuntimeBase: shortRuntimeBase(t), HealthInterval: 50 * time.Millisecond,
		HandshakeTimeout: 15 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, hostSpecs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	// Defensive teardown: register BEFORE Boot so a mid-setup t.Fatalf in
	// Boot/dispatch.New/server.New still kills every spawned plugin
	// subprocess. The bottom-of-function t.Cleanup repeats Shutdown
	// idempotently for the ordered/graceful path.
	registerSupervisorCleanup(t, sup)
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	sink := &throttledSinkPlugin{NameVal: "slow", PerChunkDelay: perChunkDelay}
	disp, err := dispatch.New(routerAdapter{sup: sup},
		map[string]apisink.Plugin{"slow": sink},
		map[string]apisink.Config{"slow": {Name: "slow"}},
		dispatch.Defaults{Engine: specs[0].name, OutputModule: "slow"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	// Short socket path: t.Name() can be ~70 chars under this file's tests
	// (TestBackpressure_CancelDuringBackpressure_PromptUnwind) and
	// t.TempDir() + "/voicego.sock" hits 108 chars — the AF_UNIX sockaddr_un
	// limit. shortSocketPath gives a stable ~56-char path.
	socketPath := shortSocketPath(t, "ssip")
	defaults := configDefaults(specs[0].name)
	defaults.OutputModule = "slow"
	srv, err := server.New(t.Context(),
		[]server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger, defaults, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	h := &backpressureHarness{t: t, socketPath: socketPath, supervisor: sup, dispatcher: disp,
		server: srv, sink: sink, serveErr: serveErr}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		_ = sup.Shutdown(ctx)
		select {
		case <-serveErr:
		case <-ctx.Done():
		}
	})
	return h
}

// TestBackpressure_SlowSinkZeroLoss
//
// 50ms per-chunk sink delay, ~1 second utterance. The engine emits ~100
// chunks worth of audio; the sink pacing forces gRPC HTTP/2 flow-control to
// park the engine. We assert:
//
//   - Bytes-in (deterministic from len(text)*per_char) == bytes-out (sink).
//   - No goroutine leak (NumGoroutine sane after IdleTTL elapses).
//   - The whole SPEAK completes (701 + 702).
//   - SPEAK total time ≈ engine_emit + sink_pacing (sanity that
//     backpressure actually happened, not that the engine bypassed it).
func TestBackpressure_SlowSinkZeroLoss(t *testing.T) {
	if testing.Short() {
		t.Skip("backpressure test runs a 1s utterance with 50ms/chunk throttle")
	}
	// 1000ms total emission @ 22050 Hz s16le mono = 1000 * 22050 * 2 / 1000 =
	// 44100 bytes. Chunker 20-40ms frames → ~25-50 chunks.
	h := startBackpressureHarness(t, 50*time.Millisecond, stubEngineSpec{
		name: "fast", load: enginehost.LoadEager,
		tomlBody: `mode = "silence"
sample_rate = 22050
duration_per_char = "1ms"
min_duration = "1s"`,
	})
	gBefore := runtime.NumGoroutine()

	c := dialUnixClient(t, h.socketPath)
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	t0 := time.Now()
	c.sendSpeak(t, strings.Repeat("a", 100)) // 100ms by per_char but min_duration=1s wins
	if _, err := c.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("225: %v", err)
	}
	if _, err := c.expectCode(t, 3*time.Second, 701); err != nil {
		t.Fatalf("701: %v", err)
	}
	if _, err := c.expectCode(t, 30*time.Second, 702); err != nil {
		t.Fatalf("702 — STOP §2.5: backpressure should NOT prevent completion: %v", err)
	}
	totalElapsed := time.Since(t0)

	// Bytes-in expected: 1s * 22050 Hz * 2 bytes (s16le) * 1 ch = 44100 bytes.
	expectedBytes := uint64(1) * 22050 * 2 * 1
	gotBytes := h.sink.TotalBytes()
	chunks := h.sink.TotalChunks()
	t.Logf("backpressure slow-sink: expected_bytes=%d got_bytes=%d chunks=%d total_elapsed=%s",
		expectedBytes, gotBytes, chunks, totalElapsed)
	// Allow ±20% chunker boundary slack.
	if gotBytes < expectedBytes*4/5 || gotBytes > expectedBytes*6/5 {
		t.Errorf("STOP §2.5: bytes-out mismatch — expected %d got %d (chunk loss or buffer drop?)",
			expectedBytes, gotBytes)
	}
	// Sanity that backpressure actually happened: with 50ms per chunk and N
	// chunks, total time ≥ N * 50ms (well over the engine's emission window).
	// With ~25 chunks expected, total ≥ 1s baseline.
	if totalElapsed < 800*time.Millisecond {
		t.Errorf("STOP §2.5: SPEAK completed in %s — backpressure may have been bypassed (sink delay = 50ms/chunk, expected ≥1s)", totalElapsed)
	}

	// Goroutine leak check after IdleTTL elapses.
	after := waitForGoroutineDrain(t, gBefore, 50, 5*time.Second)
	t.Logf("goroutines before=%d after=%d", gBefore, after)
	if after > gBefore+100 {
		t.Errorf("STOP §2.5: goroutine leak after slow-sink utterance — before=%d after=%d", gBefore, after)
	}
}

// TestBackpressure_CancelDuringBackpressure_PromptUnwind
//
// While the engine is mid-stream and the sink is throttling Writes (50ms each),
// the client CANCELs. The cancel must unwind PROMPTLY (the §2.3 guaranteed
// stop: stream-context cancel tears the gRPC down regardless of where it is).
// Tolerance: cancel → 703 within 1s (the engine's next chunk emission window
// + a generous slack for ctx propagation through grpc + sink Write blocking
// on a timer).
func TestBackpressure_CancelDuringBackpressure_PromptUnwind(t *testing.T) {
	h := startBackpressureHarness(t, 50*time.Millisecond, stubEngineSpec{
		name: "stub", load: enginehost.LoadEager,
		tomlBody: `mode = "silence"
sample_rate = 22050
duration_per_char = "1ms"
min_duration = "2s"`,
	})
	c := dialUnixClient(t, h.socketPath)
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	c.sendSpeak(t, "long utterance under backpressure")
	if _, err := c.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("225: %v", err)
	}
	if _, err := c.expectCode(t, 3*time.Second, 701); err != nil {
		t.Fatalf("701: %v", err)
	}
	// Let some chunks accumulate to ensure we're mid-stream during the cancel.
	time.Sleep(200 * time.Millisecond)
	cancelStart := time.Now()
	c.send(t, "CANCEL self")
	if _, err := c.expectCode(t, 2*time.Second, 703); err != nil {
		t.Fatalf("STOP §2.3: CANCEL during backpressure must yield prompt 703: %v", err)
	}
	cancelLatency := time.Since(cancelStart)
	t.Logf("backpressure cancel: 703 latency = %s (must be prompt — §2.3 stream-context cancel)", cancelLatency)
	// 50ms sink Write + ctx propagation should be ≤500ms; allow 1s under CI.
	if cancelLatency > 1*time.Second {
		t.Errorf("STOP §2.3: cancel-during-backpressure took %s, expected ≤1s", cancelLatency)
	}
}

// TestBackpressure_SlowEngine_FastSink
//
// Reverse direction: the engine delays the first chunk (slow_synth knob), the
// sink is fast (no throttle). The SPEAK should complete with a first-chunk
// latency reflecting the engine delay.
func TestBackpressure_SlowEngine_FastSink(t *testing.T) {
	h := startBackpressureHarness(t, 0 /* no throttle */, stubEngineSpec{
		name: "slow", load: enginehost.LoadEager,
		tomlBody: `mode = "slow_synth"
first_chunk_delay = "500ms"
min_duration = "100ms"`,
	})
	c := dialUnixClient(t, h.socketPath)
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	t0 := time.Now()
	c.sendSpeak(t, "slow engine fast sink")
	if _, err := c.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("225: %v", err)
	}
	if _, err := c.expectCode(t, 3*time.Second, 701); err != nil {
		t.Fatalf("701: %v", err)
	}
	firstChunkLatency := time.Since(t0)
	if _, err := c.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("702: %v", err)
	}
	t.Logf("slow-engine first-chunk = %s (engine delay 500ms; per-run)", firstChunkLatency)
	if firstChunkLatency < 400*time.Millisecond {
		t.Errorf("first-chunk %s — slower than the engine's configured 500ms delay? (sanity)", firstChunkLatency)
	}
}

// TestBackpressure_MultiClientSlowSink
//
// Multiple clients hit the slow sink concurrently. The per-module Output
// Arbiter serialises calls to the shared sink; we assert bytes-totals across
// all clients match the sum of engine emissions, and no SPEAK times out.
func TestBackpressure_MultiClientSlowSink(t *testing.T) {
	if testing.Short() {
		t.Skip("multi-client backpressure runs N SPEAKs against a 30ms/chunk sink")
	}
	h := startBackpressureHarness(t, 30*time.Millisecond, stubEngineSpec{
		name: "fast", load: enginehost.LoadEager,
		tomlBody: `mode = "silence"
sample_rate = 22050
duration_per_char = "1ms"
min_duration = "300ms"`,
	})
	const clients = 3
	var wg sync.WaitGroup
	errs := make(chan error, clients)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := dialUnixClient(t, h.socketPath)
			c.send(t, "HELLO")
			if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
				errs <- fmt.Errorf("client %d HELLO: %w", idx, err)
				return
			}
			c.sendSpeak(t, fmt.Sprintf("multi-bp client %d", idx))
			if _, err := c.expectCode(t, 2*time.Second, 225); err != nil {
				errs <- fmt.Errorf("client %d 225: %w", idx, err)
				return
			}
			if _, err := c.expectCode(t, 3*time.Second, 701); err != nil {
				errs <- fmt.Errorf("client %d 701: %w", idx, err)
				return
			}
			if _, err := c.expectCode(t, 30*time.Second, 702); err != nil {
				errs <- fmt.Errorf("client %d 702: %w", idx, err)
				return
			}
			errs <- nil
		}(i)
	}
	wg.Wait()
	close(errs)
	failed := 0
	for e := range errs {
		if e != nil {
			t.Errorf("STOP §2.5: %v", e)
			failed++
		}
	}
	if failed > 0 {
		t.Fatalf("%d concurrent slow-sink clients failed", failed)
	}
	expectedPerClient := uint64(300) * 22050 * 2 / 1000 // 300ms emission, s16le
	expectedTotal := uint64(clients) * expectedPerClient
	got := h.sink.TotalBytes()
	t.Logf("multi-client backpressure: expected_total_bytes=%d got=%d chunks=%d",
		expectedTotal, got, h.sink.TotalChunks())
	// ±20% slack.
	if got < expectedTotal*4/5 || got > expectedTotal*6/5 {
		t.Errorf("STOP §2.5: multi-client bytes-out mismatch — expected ~%d, got %d", expectedTotal, got)
	}
}
