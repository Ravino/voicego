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
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// This file is the Phase-4.7 E2E gate: voicegod boots with the espeak-ng plugin
// (STUB backend so CI works) in plugin_dir, an SSIP client SPEAKs, and we assert
// the 225/701/702 sequence with PCM flowing to the null sink. This is the FIRST
// real synthesis PATH through the v2 architecture exercised end-to-end in CI.

var (
	ngE2EBuildOnce sync.Once
	ngE2EBuildPath string
	ngE2EBuildErr  error
)

func buildEspeakNGBinary(t testing.TB) string {
	t.Helper()
	ngE2EBuildOnce.Do(func() {
		dir, err := newTestBuildDir("voicegod-ng-bin-")
		if err != nil {
			ngE2EBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-espeak-ng")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-espeak-ng")
		cmd.Dir = moduleRootDir(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			ngE2EBuildErr = &stubBuildError{out: string(b), err: berr}
			return
		}
		ngE2EBuildPath = out
	})
	if ngE2EBuildErr != nil {
		t.Fatalf("build espeak-ng engine: %v", ngE2EBuildErr)
	}
	return ngE2EBuildPath
}

// startEspeakNGHarness boots a full voicegod stack (supervisor over the espeak-ng
// plugin + dispatcher + server on a tmp UNIX socket) with the null sink.
func startEspeakNGHarness(t *testing.T, cfgBody string) *integrationHarness {
	t.Helper()
	src := buildEspeakNGBinary(t)
	dir := t.TempDir()
	dst := filepath.Join(dir, "voicego-engine-espeak-ng")
	if err := os.Link(src, dst); err != nil {
		copyFile(t, src, dst)
	}
	cfgPath := writeStubTOML(t, cfgBody)

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 15 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, []enginehost.EngineSpec{
		{Name: "espeak-ng", Load: enginehost.LoadEager, ConfigPath: cfgPath},
	})
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	nullPlugin, err := sinkfactory.New("null", logger)
	if err != nil {
		t.Fatalf("build null sink: %v", err)
	}
	disp, err := dispatch.New(routerAdapter{sup: sup},
		map[string]apisink.Plugin{"null": nullPlugin},
		map[string]apisink.Config{"null": {Name: "null"}},
		dispatch.Defaults{Engine: "espeak-ng", OutputModule: "null"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	defaults := configDefaults("espeak-ng")
	defaults.Voice = "default" // espeak-ng internal voice name
	defaults.Language = "en"
	srv, err := server.New(t.Context(),
		[]server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger, defaults, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	h := &integrationHarness{t: t, socketPath: socketPath, supervisor: sup, dispatcher: disp, server: srv, serveErr: serveErr}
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
	return h
}

// TestE2E_EspeakNG_Speak is the first real synthesis path through v2 exercised
// end-to-end in CI (stub backend): SSIP SPEAK → dispatcher → espeak-ng plugin
// (gRPC) → null sink, asserting 225/701/702.
func TestE2E_EspeakNG_Speak(t *testing.T) {
	h := startEspeakNGHarness(t, "default_voice = \"default\"\ndefault_language = \"en\"")

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 5*time.Second, 200); err != nil {
		t.Fatalf("HELLO reply: %v", err)
	}

	speakStart := time.Now()
	client.sendSpeak(t, "the quick brown fox")
	if _, err := client.expectCode(t, 5*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("BEGIN (701): %v", err)
	}
	beginLatency := time.Since(speakStart)
	t.Logf("E2E first-chunk (701) latency, stub backend: %s", beginLatency)
	if _, err := client.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("END (702): %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}
