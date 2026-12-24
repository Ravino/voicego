package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// Full-stack E2E gate for the piper-streaming plugin (STUB backend): discovery,
// LIST OUTPUT_MODULES, SET OUTPUT_MODULE, X-ENGINES/X-VOICES and SPEAK through
// the dispatcher to the null sink. Mirrors integration_piper_test.go.

var (
	psE2EBuildOnce sync.Once
	psE2EBuildPath string
	psE2EBuildErr  error
)

func buildPiperStreamingBinary(t testing.TB) string {
	t.Helper()
	psE2EBuildOnce.Do(func() {
		dir, err := newTestBuildDir("voicegod-piper-streaming-bin-")
		if err != nil {
			psE2EBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-piper-streaming")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-piper-streaming")
		cmd.Dir = moduleRootDir(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			psE2EBuildErr = &stubBuildError{out: string(b), err: berr}
			return
		}
		psE2EBuildPath = out
	})
	if psE2EBuildErr != nil {
		t.Fatalf("build piper-streaming engine: %v", psE2EBuildErr)
	}
	return psE2EBuildPath
}

func psE2ESHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// psE2EQualificationChecks mirrors the six ADR-0020 check objects emitted by
// scripts/piper_streaming_models.py evaluate_qualification, all passing.
func psE2EQualificationChecks() map[string]any {
	return map[string]any{
		"receptive_field": map[string]any{
			"pass":                    true,
			"required_context_frames": 12,
			"context_budget_frames":   12,
			"max_abs_diff_at_context": 9e-7,
			"criterion":               "required <= 12 and diff_at_budget <= 1e-05",
		},
		"roundtrip": map[string]any{
			"pass":                  true,
			"max_abs_diff":          0.0,
			"max_abs_drift_samples": 0,
			"seam_d2_max_ratio":     1.0,
			"seam_step_max_ratio":   1.0,
			"criterion":             "max_abs_diff <= 1e-05 and |drift| <= 0 samples; seam ratios informational",
		},
		"long_first_pcm": map[string]any{
			"pass":            true,
			"reduction_ratio": 0.50,
			"criterion":       ">= 0.4",
		},
		"medium_first_pcm": map[string]any{
			"pass":            true,
			"reduction_ratio": 0.35,
			"criterion":       ">= 0.25",
		},
		"short_first_pcm": map[string]any{
			"pass":          true,
			"regression_ms": 1.0,
			"criterion":     "<= 5.0 ms",
		},
		"long_total_rtf": map[string]any{
			"pass":      true,
			"ratio_p95": 1.10,
			"ratio_p50": 1.05,
			"criterion": "p95 ratio <= 1.25 (spike target 1.15); p50 recorded as diagnostic on shared host",
		},
	}
}

func psE2EWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// piperStreamingE2EBundleHere materialises a valid split bundle under
// root/vits-piper-<voice>, mirroring cmd/voicego-engine-piper-streaming's
// testbundle fixture.
func piperStreamingE2EBundleHere(t *testing.T, voice string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "vits-piper-"+voice)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	encoderBytes := []byte("fake encoder onnx bytes")
	decoderBytes := []byte("fake decoder onnx bytes")
	for name, data := range map[string][]byte{
		"encoder.onnx": encoderBytes,
		"decoder.onnx": decoderBytes,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	phonemes := map[string][]int64{
		"_": {0}, "^": {1}, "$": {2}, " ": {3}, "h": {4},
		"ə": {5}, "l": {6}, "o": {7}, ",": {8}, ".": {9}, "c": {10},
	}
	sc := map[string]any{
		"audio":          map[string]any{"sample_rate": 22050, "quality": "medium"},
		"espeak":         map[string]any{"voice": "en-us"},
		"inference":      map[string]any{"noise_scale": 0.667, "length_scale": 1.0, "noise_w": 0.8},
		"num_symbols":    len(phonemes),
		"language":       map[string]any{"code": "en_US", "family": "en", "region": "US"},
		"phoneme_id_map": phonemes,
	}
	psE2EWriteJSON(t, filepath.Join(dir, voice+".onnx.json"), sc)

	tokens := "_ 0\n^ 1\n$ 2\n  3\nh 4\nə 5\nl 6\no 7\n, 8\n. 9\nc 10\n"
	if err := os.WriteFile(filepath.Join(dir, "tokens.txt"), []byte(tokens), 0o644); err != nil {
		t.Fatal(err)
	}

	const hop = 256
	split := map[string]any{
		"schema_version": 1,
		"splitter": map[string]any{
			"name": "piper-streaming-splitter", "version": "1.0.0", "method": "test",
		},
		"source": map[string]any{
			"voice": voice,
			"onnx": map[string]any{
				"file": voice + ".onnx", "sha256": psE2ESHA256([]byte("source")), "size": 6,
			},
		},
		"assets": map[string]any{
			"encoder": map[string]any{
				"file": "encoder.onnx", "sha256": psE2ESHA256(encoderBytes), "size": len(encoderBytes),
			},
			"decoder": map[string]any{
				"file": "decoder.onnx", "sha256": psE2ESHA256(decoderBytes), "size": len(decoderBytes),
			},
		},
		"model": map[string]any{
			"latent_name": "z", "latent_channels": 4, "hop_length": hop,
			"sample_rate": 22050, "frame_rate_hz": float64(22050) / float64(hop),
		},
		"streaming": map[string]any{
			"context_frames": 12, "context_frames_required": 12,
			"context_frames_probe": nil,
			"context_probe": []map[string]any{{
				"context_frames": 12,
				"max_abs_diff":   0.0,
				"rms_diff":       0.0,
				"drift_samples":  0,
			}},
		},
		"qualification": map[string]any{
			"status": "pass",
			"checks": psE2EQualificationChecks(),
			"failed": []any{},
		},
	}
	psE2EWriteJSON(t, filepath.Join(dir, "split.json"), split)

	dataDir := filepath.Join(dir, "espeak-ng-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"phondata", "phonindex", "phontab", "intonations"} {
		if err := os.WriteFile(filepath.Join(dataDir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func startPiperStreamingHarness(t *testing.T) *integrationHarness {
	t.Helper()
	src := buildPiperStreamingBinary(t)
	dir := t.TempDir()
	installPluginBinary(t, dir, src, "voicego-engine-piper-streaming")

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Discovery: the binary is found under its engine name.
	report, err := enginehost.DiscoverWithReport(dir, logger)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	found, ok := report.Engines["piper-streaming"]
	if !ok {
		t.Fatalf("discovery did not find piper-streaming: %+v", report.Engines)
	}
	if filepath.Dir(found.Path) != dir {
		t.Errorf("discovered piper-streaming path = %q, want under %q", found.Path, dir)
	}

	models := piperStreamingE2EBundleHere(t, "en_US-amy-low")
	cfgBody := fmt.Sprintf(`models_path = %q
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 4
load = "eager"
`, models)
	cfgPath := writeStubTOML(t, cfgBody)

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
		{Name: "piper-streaming", Load: enginehost.LoadEager, ConfigPath: cfgPath},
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
		dispatch.Defaults{Engine: "piper-streaming", OutputModule: "null"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	defaults := configDefaults("piper-streaming")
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

func TestE2E_PiperStreaming_SpeakAndModules(t *testing.T) {
	h := startPiperStreamingHarness(t)

	if st, _ := h.supervisor.State("piper-streaming"); st != enginehost.StateReady {
		t.Fatalf("piper-streaming state = %s, want READY", st)
	}

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 5*time.Second, 200); err != nil {
		t.Fatalf("HELLO reply: %v", err)
	}

	client.send(t, "LIST OUTPUT_MODULES")
	fr, err := client.expectCode(t, 2*time.Second, 250)
	if err != nil {
		t.Fatalf("LIST OUTPUT_MODULES: %v", err)
	}
	if !strings.Contains(strings.Join(fr.body, "\n"), "piper-streaming") {
		t.Fatalf("LIST OUTPUT_MODULES missing piper-streaming: %v", fr.body)
	}

	client.send(t, "X-ENGINES")
	fr, err = client.expectCode(t, 2*time.Second, 282)
	if err != nil {
		t.Fatalf("X-ENGINES: %v", err)
	}
	if !strings.Contains(strings.Join(fr.body, "\n"), "piper-streaming enabled") {
		t.Fatalf("X-ENGINES missing piper-streaming enabled: %v", fr.body)
	}

	client.send(t, "GET OUTPUT_MODULE")
	fr, err = client.expectCode(t, 2*time.Second, 251)
	if err != nil {
		t.Fatalf("GET OUTPUT_MODULE: %v", err)
	}
	if len(fr.body) == 0 || fr.body[0] != "piper-streaming" {
		t.Fatalf("GET OUTPUT_MODULE = %v, want [piper-streaming]", fr.body)
	}

	client.send(t, "SET self OUTPUT_MODULE piper-streaming")
	if _, err := client.expectCode(t, 2*time.Second, 216); err != nil {
		t.Fatalf("SET OUTPUT_MODULE piper-streaming: %v", err)
	}

	client.send(t, "X-VOICES piper-streaming")
	fr, err = client.expectCode(t, 2*time.Second, 284)
	if err != nil {
		t.Fatalf("X-VOICES piper-streaming: %v", err)
	}
	voicesBody := strings.Join(fr.body, "\n")
	if !strings.Contains(voicesBody, "en_US-amy-low") || !strings.Contains(voicesBody, "lazy") {
		t.Fatalf("X-VOICES piper-streaming missing en_US-amy-low lazy: %v", fr.body)
	}

	speakStart := time.Now()
	client.sendSpeak(t, "hello from piper streaming")
	if _, err := client.expectCode(t, 5*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack: %v", err)
	}
	if _, err := client.expectCode(t, 5*time.Second, 701); err != nil {
		t.Fatalf("BEGIN (701): %v", err)
	}
	t.Logf("E2E first-chunk (701) latency, piper-streaming stub: %s", time.Since(speakStart))
	if _, err := client.expectCode(t, 5*time.Second, 702); err != nil {
		t.Fatalf("END (702): %v", err)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}
