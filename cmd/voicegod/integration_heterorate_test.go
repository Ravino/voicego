package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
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

// This file is the Phase-4.8 HEADLINE E2E gate: voicegod boots with BOTH real
// engine plugin BINARIES (espeak-ng @ 22050 + rhvoice @ 24000, both STUB
// backends so CI works without libespeak-ng/librhvoice) in ONE plugin_dir, an
// SSIP client SPEAKs through espeak-ng then through rhvoice, and BOTH streams
// flow through ONE StreamConfigurable sink — proving Variant C heterogeneous
// sample rates (22050 + 24000) into a single sink with NO PCM-format mismatch
// and distinct per-stream rate metadata.
//
// CI-vs-4.14 BOUNDARY: this proves the DISPATCHER/SINK PLUMBING accepts
// heterogeneous rates into one StreamConfigurable sink (one open, per-chunk rate
// off each AudioChunk.Format, no ErrFormatMismatch). It does NOT validate audio
// quality through the real ALSA libsamplerate front-stage — there is no audio
// device in CI. The real-data 24000→48000 (and 22050→48000) libsamplerate
// AUDIO-QUALITY listening validation is the 4.14 listening item on the owner's
// box. Here the sink is a format-agnostic rate-recording sink (the null-sink
// equivalent for assertions), which is exactly the right tool to prove the
// plumbing without a device.

var (
	espeakNGHetBuildOnce sync.Once
	espeakNGHetBuildPath string
	espeakNGHetBuildErr  error

	rhvoiceHetBuildOnce sync.Once
	rhvoiceHetBuildPath string
	rhvoiceHetBuildErr  error
)

func buildPluginBinary(t testing.TB, pkg, bin string, once *sync.Once, path *string, errp *error) string {
	t.Helper()
	once.Do(func() {
		dir, err := newTestBuildDir("voicegod-het-bin-")
		if err != nil {
			*errp = err
			return
		}
		out := filepath.Join(dir, bin)
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = moduleRootDir(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			*errp = &stubBuildError{out: string(b), err: berr}
			return
		}
		*path = out
	})
	if *errp != nil {
		t.Fatalf("build %s: %v", pkg, *errp)
	}
	return *path
}

// heteroRateHarness boots a supervisor over BOTH plugin binaries + a dispatcher
// wired to a SINGLE RateRecordingPlugin sink + a server on a tmp UNIX socket.
// The recording sink is the assertion point: it proves both rates reached ONE
// reused, format-agnostic sink.
type heteroRateHarness struct {
	socketPath string
	sink       *dispatchtest.RateRecordingPlugin
}

func startHeteroRateHarness(t *testing.T) *heteroRateHarness {
	t.Helper()
	ngSrc := buildPluginBinary(t, "./cmd/voicego-engine-espeak-ng", "voicego-engine-espeak-ng",
		&espeakNGHetBuildOnce, &espeakNGHetBuildPath, &espeakNGHetBuildErr)
	rhSrc := buildPluginBinary(t, "./cmd/voicego-engine-rhvoice", "voicego-engine-rhvoice",
		&rhvoiceHetBuildOnce, &rhvoiceHetBuildPath, &rhvoiceHetBuildErr)

	// One plugin_dir holding BOTH engine binaries (Discover finds each by name).
	dir := t.TempDir()
	for _, p := range []struct{ src, name string }{
		{ngSrc, "voicego-engine-espeak-ng"},
		{rhSrc, "voicego-engine-rhvoice"},
	} {
		dst := filepath.Join(dir, p.name)
		if err := os.Link(p.src, dst); err != nil {
			copyFile(t, p.src, dst)
		}
	}

	ngCfg := writeStubTOML(t, `default_voice = "default"
default_language = "en"`)
	rhCfg := writeStubTOML(t, `default_voice = "Irina"
default_language = "ru"`)

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 15 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, []enginehost.EngineSpec{
		{Name: "espeak-ng", Load: enginehost.LoadEager, ConfigPath: ngCfg},
		{Name: "rhvoice", Load: enginehost.LoadEager, ConfigPath: rhCfg},
	})
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	// ONE sink, shared by both engines. RateRecordingPlugin is StreamConfigurable
	// + format-agnostic (the null-sink equivalent that records per-stream rates),
	// so it accepts any per-chunk rate — exactly the plumbing under test.
	sink := &dispatchtest.RateRecordingPlugin{NameVal: "rec"}
	disp, err := dispatch.New(routerAdapter{sup: sup},
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		dispatch.Defaults{Engine: "espeak-ng", OutputModule: "rec"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	defaults := configDefaults("espeak-ng")
	defaults.Voice = "default"
	defaults.Language = "en"
	defaults.OutputModule = "rec" // the single shared StreamConfigurable sink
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
	return &heteroRateHarness{socketPath: socketPath, sink: sink}
}

// TestE2E_HeterogeneousRate_BothEnginesOneSink is the Phase-4.8 headline: SPEAK
// through espeak-ng (22050) and through rhvoice (24000), both routed to ONE
// StreamConfigurable sink, asserting (1) both utterances complete begin→end with
// no format-mismatch error; (2) the sink was opened exactly once (reuse, not
// reopen per rate); (3) the sink saw BOTH distinct input rates off the chunk
// Format. This is Variant C proven end-to-end at the SSIP→dispatch→plugin(gRPC)
// →sink level with TWO real plugin binaries.
func TestE2E_HeterogeneousRate_BothEnginesOneSink(t *testing.T) {
	h := startHeteroRateHarness(t)

	c := dialUnixClient(t, h.socketPath)
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 5*time.Second, 200); err != nil {
		t.Fatalf("HELLO reply: %v", err)
	}

	// 1) SPEAK through the default engine (espeak-ng @ 22050).
	c.sendSpeak(t, "the quick brown fox")
	if _, err := c.expectCode(t, 5*time.Second, 225); err != nil {
		t.Fatalf("espeak-ng SPEAK ack: %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("espeak-ng BEGIN (701): %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("espeak-ng END (702): %v", err)
	}

	// 2) Switch the engine to rhvoice (@ 24000) and SPEAK again — through the
	// SAME sink. SET OUTPUT_MODULE selects the engine (D1) and replies 216.
	c.send(t, "SET self OUTPUT_MODULE rhvoice")
	if _, err := c.expectCode(t, 5*time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE rhvoice: %v", err)
	}
	// The session's default voice ("default") is an espeak-ng id; rhvoice has its
	// own profile names, so select a valid one for the new engine.
	c.send(t, "SET self SYNTHESIS_VOICE Irina")
	if _, err := c.expectCode(t, 5*time.Second, 209); err != nil {
		t.Fatalf("SET SYNTHESIS_VOICE Irina: %v", err)
	}
	c.sendSpeak(t, "привет мир")
	if _, err := c.expectCode(t, 5*time.Second, 225); err != nil {
		t.Fatalf("rhvoice SPEAK ack: %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("rhvoice BEGIN (701): %v", err)
	}
	if _, err := c.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("rhvoice END (702): %v", err)
	}

	c.send(t, "QUIT")
	_, _ = c.expectCode(t, 2*time.Second, 231)

	// (2) ONE open handle served BOTH rates — reuse across heterogeneous rates,
	// not a reopen-per-rate (the pre-Variant-C behaviour would have mismatched).
	if got := h.sink.Opens(); got != 1 {
		t.Fatalf("sink Opens = %d, want 1 (one StreamConfigurable handle reused across both rates)", got)
	}

	// (3) The sink saw BOTH distinct input rates off the per-chunk Format: 22050
	// (espeak-ng) then 24000 (rhvoice). This is the heterogeneous-rate proof.
	rates := h.sink.Rates()
	t.Logf("per-utterance input rates seen by the ONE sink: %v", rates)
	if len(rates) != 2 {
		t.Fatalf("sink saw %d utterance rates %v, want 2 (one per SPEAK)", len(rates), rates)
	}
	if rates[0] != 22050 {
		t.Errorf("first utterance rate = %d, want 22050 (espeak-ng native)", rates[0])
	}
	if rates[1] != 24000 {
		t.Errorf("second utterance rate = %d, want 24000 (rhvoice native)", rates[1])
	}
	// Both rates produced output through the one sink.
	if n := h.sink.WritesForRate(22050); n < 1 {
		t.Errorf("no audio reached the sink at 22050 (espeak-ng)")
	}
	if n := h.sink.WritesForRate(24000); n < 1 {
		t.Errorf("no audio reached the sink at 24000 (rhvoice)")
	}
}
