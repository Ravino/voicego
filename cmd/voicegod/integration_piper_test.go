package main

import (
	"context"
	"fmt"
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

// This file is the Phase-4.10 E2E gate: voicegod boots with the piper plugin
// (STUB backend so CI works) in plugin_dir, an SSIP client SPEAKs, and we
// assert the 225/701/702 sequence with PCM flowing to the null sink. With this
// the FOURTH engine routes end-to-end through v2 — the engine fleet is
// complete.

var (
	piperE2EBuildOnce sync.Once
	piperE2EBuildPath string
	piperE2EBuildErr  error
)

func buildPiperBinary(t testing.TB) string {
	t.Helper()
	piperE2EBuildOnce.Do(func() {
		dir, err := newTestBuildDir("voicegod-piper-bin-")
		if err != nil {
			piperE2EBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-piper")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-piper")
		cmd.Dir = moduleRootDir(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			piperE2EBuildErr = &stubBuildError{out: string(b), err: berr}
			return
		}
		piperE2EBuildPath = out
	})
	if piperE2EBuildErr != nil {
		t.Fatalf("build piper engine: %v", piperE2EBuildErr)
	}
	return piperE2EBuildPath
}

// piperE2EBundleHere materialises a single fake bundle the stub backend can
// scan. Stub only needs files to EXIST.
func piperE2EBundleHere(t *testing.T, voice string) string {
	t.Helper()
	root := t.TempDir()
	bundleDir := filepath.Join(root, "vits-piper-"+voice)
	if err := os.MkdirAll(filepath.Join(bundleDir, "espeak-ng-data"), 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	for _, f := range []string{voice + ".onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(bundleDir, f), nil, 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	sidecar := `{"audio":{"sample_rate":16000},"language":{"code":"en_US","family":"en","region":"US"}}`
	if err := os.WriteFile(filepath.Join(bundleDir, voice+".onnx.json"), []byte(sidecar), 0o600); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	return root
}

// startPiperHarness boots a full voicegod stack (supervisor over the piper
// plugin + dispatcher + server on a tmp UNIX socket) with the null sink.
func startPiperHarness(t *testing.T) *integrationHarness {
	t.Helper()
	src := buildPiperBinary(t)
	dir := t.TempDir()
	dst := filepath.Join(dir, "voicego-engine-piper")
	if err := os.Link(src, dst); err != nil {
		copyFile(t, src, dst)
	}
	models := piperE2EBundleHere(t, "en_US-amy-low")
	cfgBody := fmt.Sprintf(`models_path = %q
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 4
voice_lru_cap = 1
`, models)
	cfgPath := writeStubTOML(t, cfgBody)

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 15 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff: []time.Duration{
			5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond,
		},
	}, dir, []enginehost.EngineSpec{
		{Name: "piper", Load: enginehost.LoadEager, ConfigPath: cfgPath},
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
		dispatch.Defaults{Engine: "piper", OutputModule: "null"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	defaults := configDefaults("piper")
	defaults.Voice = "en_US-amy-low"
	defaults.Language = "en-US"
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

// TestE2E_Piper_Speak — the fourth and last real engine routes end-to-end
// through v2 in CI (stub backend): SSIP SPEAK → dispatcher → piper plugin
// (gRPC) → null sink, asserting 225/701/702. With this passing the engine
// fleet is complete.
func TestE2E_Piper_Speak(t *testing.T) {
	h := startPiperHarness(t)

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 5*time.Second, 200); err != nil {
		t.Fatalf("HELLO reply: %v", err)
	}

	speakStart := time.Now()
	client.sendSpeak(t, "hello from piper")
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
