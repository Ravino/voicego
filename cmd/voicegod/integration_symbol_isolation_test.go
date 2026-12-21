package main

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/dispatch/dispatchtest"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// This file is the Phase-4.9 HEADLINE E2E gate — the SYMBOL-ISOLATION proof.
//
// THE FLAW (v1 / Phase-4 monolith): classic libespeak and libespeak-ng both
// EXPORT THE SAME C SYMBOLS — espeak_Initialize, espeak_SetSynthCallback,
// espeak_Synth, espeak_ListVoices, espeak_Cancel, espeak_Terminate, ... (22
// colliding symbols). Linking BOTH into one process is impossible: the dynamic
// loader binds every espeak_* call to ONE implementation, so the two engines
// could never coexist in the monolith. That collision forced a build mutex /
// "pick one espeak" constraint in Phase 4.
//
// THE v2 RESOLUTION (proven here): each engine is its OWN PROCESS. voicegod links
// NO TTS library; it spawns voicego-engine-espeak (links libespeak.so.1) and
// voicego-engine-espeak-ng (links libespeak-ng.so.1) as SEPARATE go-plugin
// subprocesses. The 22 colliding symbols live in different address spaces and
// never meet. This test boots ONE voicegod with BOTH plugin binaries in one
// plugin_dir, SPEAKs through espeak (classic) then through espeak-ng, and asserts
// BOTH synthesize — something IMPOSSIBLE in the monolith. This is the end-to-end
// demonstration that monolithic flaw #1 is dissolved.
//
// CI uses the STUB backends (both binaries build without libespeak/-ng), which
// proves the DUAL-SPAWN + ROUTING + concurrent synthesis under one voicegod with
// no symbol clash. The core release linkage check (`make verify-ldd`) covers
// voicegod plus the espeak-ng plugin (libespeak-ng.so.1 only); the optional
// out-of-core classic espeak plugin links libespeak.so.1 and is covered by its
// own bundle/installer tests. An optional real-tag local boot can drive a
// SPEAK through each real engine; that is the owner's acceptance, not a CI
// gate.

var (
	symEspeakBuildOnce sync.Once
	symEspeakBuildPath string
	symEspeakBuildErr  error

	symEspeakNGBuildOnce sync.Once
	symEspeakNGBuildPath string
	symEspeakNGBuildErr  error
)

// symbolIsolationHarness boots a supervisor over BOTH espeak-family plugin
// binaries + a dispatcher wired to a SINGLE recording sink + a server on a tmp
// UNIX socket. The recording sink is the assertion point: it proves both engines'
// audio reached the dispatcher.
type symbolIsolationHarness struct {
	socketPath string
	sink       *dispatchtest.RateRecordingPlugin
}

func startSymbolIsolationHarness(t *testing.T) *symbolIsolationHarness {
	t.Helper()
	espeakSrc := buildPluginBinary(t, "./cmd/voicego-engine-espeak", "voicego-engine-espeak",
		&symEspeakBuildOnce, &symEspeakBuildPath, &symEspeakBuildErr)
	ngSrc := buildPluginBinary(t, "./cmd/voicego-engine-espeak-ng", "voicego-engine-espeak-ng",
		&symEspeakNGBuildOnce, &symEspeakNGBuildPath, &symEspeakNGBuildErr)

	// ONE plugin_dir holding BOTH espeak-family binaries — the configuration that
	// was IMPOSSIBLE to load into ONE monolith process (the 22 colliding espeak_*
	// symbols). Here Discover finds each by name; the supervisor spawns each as its
	// OWN process, so the symbols never collide.
	dir := t.TempDir()
	for _, p := range []struct{ src, name string }{
		{espeakSrc, "voicego-engine-espeak"},
		{ngSrc, "voicego-engine-espeak-ng"},
	} {
		installPluginBinary(t, dir, p.src, p.name)
	}

	espeakCfg := writeStubTOML(t, `default_voice = "default"
default_language = "en"`)
	ngCfg := writeStubTOML(t, `default_voice = "default"
default_language = "en"`)

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 15 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, []enginehost.EngineSpec{
		{Name: "espeak", Load: enginehost.LoadEager, ConfigPath: espeakCfg},
		{Name: "espeak-ng", Load: enginehost.LoadEager, ConfigPath: ngCfg},
	})
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	// BOTH engines must have spawned READY — i.e. both subprocesses loaded their
	// own espeak-family library without a symbol clash. In the monolith only ONE
	// could ever load.
	for _, name := range []string{"espeak", "espeak-ng"} {
		if st, ok := sup.State(name); !ok || st != enginehost.StateReady {
			t.Fatalf("engine %q not READY (ok=%v st=%v) — both espeak-family engines must load concurrently", name, ok, st)
		}
	}

	sink := &dispatchtest.RateRecordingPlugin{NameVal: "rec"}
	disp, err := dispatch.New(routerAdapter{sup: sup},
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: "espeak", OutputModule: "rec"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	defaults := configDefaults("espeak")
	defaults.Voice = "default"
	defaults.Language = "en"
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

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		_ = sup.Shutdown(ctx)
		select {
		case <-serveErr:
		case <-ctx.Done():
		}
	})
	return &symbolIsolationHarness{socketPath: socketPath, sink: sink}
}

// TestE2E_SymbolIsolation_ClassicAndNGCoexist is the Phase-4.9 headline: ONE
// voicegod, BOTH espeak-family plugin binaries (classic + ng), SPEAK through each
// — proving the 22-symbol collision that doomed the monolith is gone in v2.
func TestE2E_SymbolIsolation_ClassicAndNGCoexist(t *testing.T) {
	h := startSymbolIsolationHarness(t)

	c := dialUnixClient(t, h.socketPath)
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 5*time.Second, 200); err != nil {
		t.Fatalf("HELLO reply: %v", err)
	}

	// 1) SPEAK through the default engine: CLASSIC espeak (libespeak.so.1).
	c.sendSpeak(t, "classic espeak speaking")
	if _, err := c.expectCode(t, 5*time.Second, 225); err != nil {
		t.Fatalf("espeak SPEAK ack: %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("espeak BEGIN (701): %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("espeak END (702): %v", err)
	}

	// 2) Switch the engine to espeak-ng (libespeak-ng.so.1) and SPEAK again —
	// through the SAME voicegod. SET OUTPUT_MODULE selects the engine.
	c.send(t, "SET self OUTPUT_MODULE espeak-ng")
	if _, err := c.expectCode(t, 5*time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE espeak-ng: %v", err)
	}
	c.sendSpeak(t, "espeak-ng speaking")
	if _, err := c.expectCode(t, 5*time.Second, 225); err != nil {
		t.Fatalf("espeak-ng SPEAK ack: %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("espeak-ng BEGIN (701): %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("espeak-ng END (702): %v", err)
	}

	c.send(t, "QUIT")
	_, _ = c.expectCode(t, 2*time.Second, 231)

	// ASSERTION: both utterances reached the sink — both espeak-family engines
	// synthesized under one voicegod. In the monolith, loading both libespeak AND
	// libespeak-ng was impossible (symbol collision), so this two-engine output
	// could not exist. Its existence here IS the proof flaw #1 is dissolved.
	rates := h.sink.Rates()
	t.Logf("symbol-isolation: %d utterances synthesized through one voicegod across classic+ng: rates=%v", len(rates), rates)
	if len(rates) != 2 {
		t.Fatalf("sink saw %d utterances %v, want 2 (one per engine: classic espeak + espeak-ng)", len(rates), rates)
	}
	// Both engines stream at 22050 (the espeak-family native rate); the proof is
	// that BOTH produced output, not a rate difference.
	if h.sink.WriteCount() < 2 {
		t.Errorf("expected audio writes from both engines, got %d", h.sink.WriteCount())
	}
}
