// Phase 4.12 multi-engine concurrent stress — N SSIP clients, each speaking
// on a different engine, with mid-session SET OUTPUT_MODULE cycling. The
// invariants under test:
//
//   - Every SPEAK completes with 225 (ACK) + 701 (BEGIN) + 702 (END).
//   - Per-(client,engine,voice) triple worker isolates streams — no cross-
//     client interleaving in the sink (the dispatcher's one-writer-per-sink
//     guarantee; the §sink doc spec for stream-configurable sinks).
//   - No deadlocks: every SPEAK terminates within a generous deadline.
//   - No goroutine leaks: runtime.NumGoroutine before/after is sane.
//   - No PCM-format mismatch when rates differ across engines (Variant C).
//   - First-chunk latency PER-RUN distribution (NEVER best-of-N; the 4.9
//     lesson).
//
// Uses stub backends (CI-deterministic, no TTS lib). The test asserts
// plumbing under concurrency, not audio quality.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sort"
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
	apitypes "voicego/pkg/api/types"
)

// multiEngineHarness boots a supervisor over N stub engines (each at a chosen
// sample rate), a dispatcher wired to ONE shared StreamConfigurable sink, and
// a server. We use the harness-local concurrentRateSinkPlugin so each Write is
// race-checked and per-rate utterance counts are observable.
type multiEngineHarness struct {
	t          *testing.T
	socketPath string
	supervisor *enginehost.Supervisor
	dispatcher *dispatch.Dispatcher
	server     *server.Server
	sink       *concurrentRateSinkPlugin
	serveErr   chan error
}

// startMultiEngineHarness wires up the spine. defaultEngine is the
// [defaults].engine; specs is the set of stub engines (each at its own rate).
func startMultiEngineHarness(t *testing.T, defaultEngine string, specs ...stubEngineSpec) *multiEngineHarness {
	t.Helper()
	dir := pluginDirFor(t, specs...)
	hostSpecs := make([]enginehost.EngineSpec, 0, len(specs))
	for _, s := range specs {
		hostSpecs = append(hostSpecs, enginehost.EngineSpec{
			Name:       s.name,
			Load:       s.load,
			ConfigPath: writeStubTOML(t, s.tomlBody),
		})
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn}))

	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   50 * time.Millisecond,
		HandshakeTimeout: 15 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, hostSpecs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	// Defensive teardown: register BEFORE Boot so a mid-setup t.Fatalf in
	// Boot/dispatch.New/server.New still kills every spawned plugin
	// subprocess. See harness_cleanup_test.go for rationale (PART 0 leak).
	registerSupervisorCleanup(t, sup)
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	sink := &concurrentRateSinkPlugin{NameVal: "rec"}
	disp, err := dispatch.New(routerAdapter{sup: sup},
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: defaultEngine, OutputModule: "rec"},
		dispatch.Config{QueueSize: 16, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	// Short socket path: TestMultiEngine_ConcurrentSpeakNClients_NoCrossInterleave
	// is the longest test name in the repo; the default t.TempDir() + the
	// "voicego.sock" suffix overruns the 108-char AF_UNIX limit on the
	// owner's TMPDIR=/tmp/user/1000/claude-1000/. shortSocketPath stays at
	// ~56 chars.
	socketPath := shortSocketPath(t, "ssip")
	defaults := configDefaults(defaultEngine)
	defaults.OutputModule = "rec"
	srv, err := server.New(t.Context(),
		[]server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger, defaults, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	h := &multiEngineHarness{
		t: t, socketPath: socketPath, supervisor: sup, dispatcher: disp,
		server: srv, sink: sink, serveErr: serveErr,
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

// TestMultiEngine_ConcurrentSpeakNClients_NoCrossInterleave
//
// N SSIP clients each pinned to a different engine, all SPEAK concurrently.
// Each client expects a clean 225/701/702. Per-(client,engine,voice) triple
// workers MUST isolate streams; no cross-client deadlock.
//
// All engines use the same sample FORMAT (s16le); the per-rate variety
// exercises Variant C (StreamConfigurable resample). Mixing s16le + f32le on
// one shared sink is a separate, legitimately-rejected case (sample encoding
// is pinned per Open; only the rate is per-stream — see the output arbiter's
// formatCompatible).
func TestMultiEngine_ConcurrentSpeakNClients_NoCrossInterleave(t *testing.T) {
	engines := []stubEngineSpec{
		{name: "a", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 22050
min_duration = "30ms"
duration_per_char = "1ms"`},
		{name: "b", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 24000
min_duration = "30ms"
duration_per_char = "1ms"`},
		{name: "c", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 16000
min_duration = "30ms"
duration_per_char = "1ms"`},
		// Fourth engine: same rate as "a" but distinct name — tests engine
		// selection isolation when rates DO match.
		{name: "d", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 22050
min_duration = "30ms"
duration_per_char = "1ms"`},
	}
	h := startMultiEngineHarness(t, "a", engines...)

	gBefore := runtime.NumGoroutine()
	const clientsPerEngine = 4
	type result struct {
		engine string
		err    error
	}
	results := make(chan result, len(engines)*clientsPerEngine)
	var wg sync.WaitGroup
	for _, eng := range engines {
		for ci := 0; ci < clientsPerEngine; ci++ {
			wg.Add(1)
			go func(engine string, clientIdx int) {
				defer wg.Done()
				client := h.dialClientForEngine(t, engine, clientIdx)
				err := client.runSpeakCycle("concurrent SPEAK on " + engine)
				results <- result{engine: engine, err: err}
			}(eng.name, ci)
		}
	}
	wg.Wait()
	close(results)

	failed := 0
	perEngine := map[string]int{}
	for r := range results {
		if r.err != nil {
			t.Errorf("engine %s: %v", r.engine, r.err)
			failed++
		} else {
			perEngine[r.engine]++
		}
	}
	if failed > 0 {
		t.Fatalf("%d/%d concurrent SPEAKs failed", failed, len(engines)*clientsPerEngine)
	}

	// Each engine completed clientsPerEngine utterances.
	for _, eng := range engines {
		if got := perEngine[eng.name]; got != clientsPerEngine {
			t.Errorf("engine %s: %d completions, want %d", eng.name, got, clientsPerEngine)
		}
	}

	// The per-module Output Arbiter serialises device operations across all
	// triple workers/engines sharing this output module: max concurrent sink
	// Writes must be exactly 1.
	if got := h.sink.MaxConcurrentWrites(); got > 1 {
		t.Errorf("max concurrent sink Writes = %d, want <= 1 (arbiter must serialise per module)", got)
	}
	t.Logf("multi-engine concurrent: max concurrent sink Writes seen = %d (want <=1)", h.sink.MaxConcurrentWrites())

	// Goroutine sanity. After all triples have processed and idle-TTL'd or are
	// idle, NumGoroutine should be close to baseline. Allow generous slack (the
	// dispatcher keeps workers alive for IdleTTL=2s).
	after := waitForGoroutineDrain(t, gBefore, 50, 5*time.Second)
	t.Logf("goroutines before=%d after=%d", gBefore, after)
}

// TestMultiEngine_SetOutputModuleCycling
//
// One client rapidly cycles SET OUTPUT_MODULE between engines, interleaving
// SPEAKs after each switch. Every SPEAK completes; the SET is instant (216).
func TestMultiEngine_SetOutputModuleCycling(t *testing.T) {
	engines := []stubEngineSpec{
		{name: "a", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 22050
min_duration = "30ms"`},
		{name: "b", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 24000
min_duration = "30ms"`},
		{name: "c", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 16000
min_duration = "30ms"`},
	}
	h := startMultiEngineHarness(t, "a", engines...)

	client := dialUnixClient(t, h.socketPath)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}

	cycles := []string{"a", "b", "c", "a", "b", "c"}
	stats := &latencyStats{}
	for i, engine := range cycles {
		setStart := time.Now()
		client.send(t, fmt.Sprintf("SET self OUTPUT_MODULE %s", engine))
		if _, err := client.expectCode(t, 1*time.Second, 216); err != nil {
			t.Fatalf("cycle %d SET %s: %v", i, engine, err)
		}
		setElapsed := time.Since(setStart)
		if setElapsed > 200*time.Millisecond {
			t.Errorf("STOP D1: SET OUTPUT_MODULE %s not instant: %s", engine, setElapsed)
		}
		speakStart := time.Now()
		client.sendSpeak(t, fmt.Sprintf("text-on-%s", engine))
		if _, err := client.expectCode(t, 3*time.Second, 225); err != nil {
			t.Fatalf("cycle %d SPEAK ack on %s: %v", i, engine, err)
		}
		if _, err := client.expectCode(t, 3*time.Second, 701); err != nil {
			t.Fatalf("cycle %d BEGIN on %s: %v", i, engine, err)
		}
		stats.Add(time.Since(speakStart))
		if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
			t.Fatalf("cycle %d END on %s: %v", i, engine, err)
		}
	}
	stats.LogTo(t, "SET-then-SPEAK first-chunk latency (per-cycle, NOT best-of-N)")
	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestMultiEngine_RampedConcurrency_FirstChunkPerRun
//
// Ramped client concurrency: 1, 4, 16, 64. Each client SPEAKs once and we
// record the first-chunk (225 → 701) latency PER-RUN. The owner-explicit
// directive: NEVER best-of-N. We log every run + min/median/max.
func TestMultiEngine_RampedConcurrency_FirstChunkPerRun(t *testing.T) {
	if testing.Short() {
		t.Skip("ramped concurrency exercises 1+4+16+64 = 85 SPEAKs")
	}
	engines := []stubEngineSpec{
		{name: "a", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 22050
min_duration = "20ms"
duration_per_char = "1ms"`},
		{name: "b", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 24000
min_duration = "20ms"
duration_per_char = "1ms"`},
		{name: "c", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 16000
min_duration = "20ms"
duration_per_char = "1ms"`},
	}
	h := startMultiEngineHarness(t, "a", engines...)

	for _, n := range []int{1, 4, 16, 64} {
		t.Run(fmt.Sprintf("clients=%d", n), func(t *testing.T) {
			var wg sync.WaitGroup
			type res struct {
				engine  string
				latency time.Duration
				err     error
			}
			out := make(chan res, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					engineName := engines[idx%len(engines)].name
					c := h.dialClientForEngine(t, engineName, idx)
					t0 := time.Now()
					if err := c.runSpeakBegin("ramp"); err != nil {
						out <- res{engine: engineName, err: err}
						return
					}
					out <- res{engine: engineName, latency: time.Since(t0)}
					_, _ = c.client.expectCode(t, 3*time.Second, 702)
				}(i)
			}
			wg.Wait()
			close(out)
			perEng := map[string]*latencyStats{}
			for _, e := range engines {
				perEng[e.name] = &latencyStats{}
			}
			fails := 0
			for r := range out {
				if r.err != nil {
					fails++
					t.Errorf("ramp n=%d %s: %v", n, r.engine, r.err)
				} else {
					perEng[r.engine].Add(r.latency)
				}
			}
			if fails > 0 {
				t.Fatalf("ramp n=%d: %d failures", n, fails)
			}
			for _, e := range engines {
				perEng[e.name].LogTo(t, fmt.Sprintf("ramp n=%d engine=%s first-chunk", n, e.name))
			}
		})
	}
}

// ---- per-engine test client helpers ----

// engineBoundClient is an ssipClient already greeted + pinned to an engine via
// SET OUTPUT_MODULE. It wraps the common HELLO + SET handshake + offers
// run* helpers.
type engineBoundClient struct {
	t      *testing.T
	client *ssipClient
}

// dialClientForEngine opens a fresh SSIP client, HELLOs, and SETs the engine.
func (h *multiEngineHarness) dialClientForEngine(t *testing.T, engineName string, idx int) *engineBoundClient {
	t.Helper()
	_ = idx // reserved for logging; clients are otherwise indistinguishable
	c := dialUnixClient(t, h.socketPath)
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 3*time.Second, 200); err != nil {
		t.Fatalf("HELLO on %s: %v", engineName, err)
	}
	c.send(t, "SET self OUTPUT_MODULE "+engineName)
	if _, err := c.expectCode(t, 2*time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE %s: %v", engineName, err)
	}
	return &engineBoundClient{t: t, client: c}
}

// runSpeakCycle issues one full SPEAK and asserts 225/701/702.
func (b *engineBoundClient) runSpeakCycle(text string) error {
	b.client.sendSpeak(b.t, text)
	if _, err := b.client.expectCode(b.t, 5*time.Second, 225); err != nil {
		return fmt.Errorf("225 ack: %w", err)
	}
	if _, err := b.client.expectCode(b.t, 5*time.Second, 701); err != nil {
		return fmt.Errorf("701 BEGIN: %w", err)
	}
	if _, err := b.client.expectCode(b.t, 5*time.Second, 702); err != nil {
		return fmt.Errorf("702 END: %w", err)
	}
	return nil
}

// runSpeakBegin sends SPEAK + waits for the 701 (BEGIN — first-chunk landed).
// 702 is not consumed by this helper.
func (b *engineBoundClient) runSpeakBegin(text string) error {
	b.client.sendSpeak(b.t, text)
	if _, err := b.client.expectCode(b.t, 5*time.Second, 225); err != nil {
		return fmt.Errorf("225 ack: %w", err)
	}
	if _, err := b.client.expectCode(b.t, 5*time.Second, 701); err != nil {
		return fmt.Errorf("701 BEGIN: %w", err)
	}
	return nil
}

// TestMultiEngine_RatesObservedAtSink confirms that under concurrent
// load across distinct-rate engines, the SINK actually saw the per-utterance
// rates we expect — no rate-stamp leakage, no PCM-format-mismatch errors.
func TestMultiEngine_RatesObservedAtSink(t *testing.T) {
	engines := []stubEngineSpec{
		{name: "r22", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 22050
min_duration = "30ms"`},
		{name: "r24", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 24000
min_duration = "30ms"`},
		{name: "r16", load: enginehost.LoadEager, tomlBody: `mode = "silence"
sample_rate = 16000
min_duration = "30ms"`},
	}
	h := startMultiEngineHarness(t, "r22", engines...)
	var wg sync.WaitGroup
	for _, e := range engines {
		wg.Add(1)
		go func(eng string) {
			defer wg.Done()
			c := h.dialClientForEngine(t, eng, 0)
			if err := c.runSpeakCycle("rate observation " + eng); err != nil {
				t.Errorf("engine %s: %v", eng, err)
			}
		}(e.name)
	}
	wg.Wait()
	// Verify per-rate writes reached the sink.
	for _, want := range []int{22050, 24000, 16000} {
		if n := h.sink.WritesForRate(want); n < 1 {
			t.Errorf("STOP §2.1: sink saw no writes at rate %d (Variant C per-stream rate metadata lost?)", want)
		}
	}
	// The sink was opened ONCE (Variant C reuse).
	if got := h.sink.Opens(); got != 1 {
		t.Errorf("STOP §2.1: sink Opens = %d, want 1 (one StreamConfigurable handle reused across rates)", got)
	}
	// Sort + dedup the rates we observed.
	seen := map[int]bool{}
	rates := h.sink.Rates()
	for _, r := range rates {
		seen[r] = true
	}
	got := make([]int, 0, len(seen))
	for r := range seen {
		got = append(got, r)
	}
	sort.Ints(got)
	t.Logf("multi-engine concurrent: unique sink-observed rates = %v (each utterance starts a new rate stamp)", got)
	// Each engine produced at least one utterance — so we should see all three
	// rates in the unique set.
	want3 := map[int]bool{16000: true, 22050: true, 24000: true}
	for r := range want3 {
		if !seen[r] {
			t.Errorf("rate %d never reached the sink", r)
		}
	}
	// All-S16LE under this test (default format).
	if cnt := h.sink.FormatCount(apitypes.FormatF32LE); cnt > 0 {
		t.Errorf("unexpected f32le format count = %d (this test uses s16le-only engines)", cnt)
	}
}

// (placeholder) — strings import is used by other paths in the file.
var _ = strings.Builder{}
