package enginehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Integration gate for the piper-streaming plugin: builds
// cmd/voicego-engine-piper-streaming with the STUB backend, spawns it through
// the real supervisor + go-plugin, and drives the RPC set end-to-end against a
// synthetic split streaming bundle.

var (
	psBuildOnce sync.Once
	psBuildPath string
	psBuildErr  error
)

func buildPiperStreaming(t testing.TB) string {
	t.Helper()
	psBuildOnce.Do(func() {
		dir, err := newTestBuildDir("voicego-engine-piper-streaming-bin-")
		if err != nil {
			psBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-piper-streaming")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-piper-streaming")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			psBuildErr = &buildError{out: string(b), err: berr}
			return
		}
		psBuildPath = out
	})
	if psBuildErr != nil {
		t.Fatalf("building piper-streaming engine: %v", psBuildErr)
	}
	return psBuildPath
}

func piperStreamingDir(t *testing.T) string {
	t.Helper()
	src := buildPiperStreaming(t)
	dir := t.TempDir()
	linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-piper-streaming"))
	return dir
}

// psQualificationChecks mirrors the six ADR-0020 check objects emitted by
// scripts/piper_streaming_models.py evaluate_qualification, all passing.
func psQualificationChecks() map[string]any {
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

func psWriteJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// piperStreamingBundleHere materialises a valid split streaming bundle under
// root/vits-piper-<voice> (the layout the asset installer uses) matching the
// fixture in cmd/voicego-engine-piper-streaming/testbundle_test.go.
func piperStreamingBundleHere(t *testing.T, voice string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "vits-piper-"+voice)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	encoderBytes := []byte("fake encoder onnx bytes")
	decoderBytes := []byte("fake decoder onnx bytes")
	if err := os.WriteFile(filepath.Join(dir, "encoder.onnx"), encoderBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "decoder.onnx"), decoderBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	phonemes := map[string][]int64{
		"_": {0}, "^": {1}, "$": {2}, " ": {3}, "h": {4},
		"ə": {5}, "l": {6}, "o": {7}, ",": {8}, ".": {9}, "c": {10},
	}
	sc := map[string]any{
		"audio":       map[string]any{"sample_rate": 22050, "quality": "medium"},
		"espeak":      map[string]any{"voice": "en-us"},
		"inference":   map[string]any{"noise_scale": 0.667, "length_scale": 1.0, "noise_w": 0.8},
		"num_symbols": len(phonemes),
		"language": map[string]any{
			"code": "en_US", "family": "en", "region": "US",
		},
		"phoneme_id_map": phonemes,
	}
	psWriteJSONFile(t, filepath.Join(dir, voice+".onnx.json"), sc)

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
				"file": voice + ".onnx", "sha256": sha256Hex([]byte("source")), "size": 6,
			},
		},
		"assets": map[string]any{
			"encoder": map[string]any{
				"file": "encoder.onnx", "sha256": sha256Hex(encoderBytes), "size": len(encoderBytes),
			},
			"decoder": map[string]any{
				"file": "decoder.onnx", "sha256": sha256Hex(decoderBytes), "size": len(decoderBytes),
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
			"checks": psQualificationChecks(),
			"failed": []any{},
		},
	}
	psWriteJSONFile(t, filepath.Join(dir, "split.json"), split)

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

func writePiperStreamingConfig(t *testing.T, modelsPath, defaultVoice, load string) string {
	t.Helper()
	body := fmt.Sprintf(`models_path = %q
default_voice = %q
default_language = "en-US"
num_threads = 4
load = %q
`, modelsPath, defaultVoice, load)
	path := filepath.Join(t.TempDir(), "piper-streaming.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write piper-streaming config: %v", err)
	}
	return path
}

func TestPiperStreaming_SpawnCatalogAndControlPlane(t *testing.T) {
	t.Parallel()
	dir := piperStreamingDir(t)
	models := piperStreamingBundleHere(t, "en_US-amy-low")
	cfgPath := writePiperStreamingConfig(t, models, "en_US-amy-low", "lazy")
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "piper-streaming", Load: LoadLazy, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	client, err := s.EnsureReady(ctx, "piper-streaming")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	info, err := client.GetInfo(ctx)
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.GetName() != "piper-streaming" {
		t.Errorf("EngineInfo.name = %q, want piper-streaming", info.GetName())
	}
	if info.GetCaps().GetReentrantSynthesis() {
		t.Error("piper-streaming must be Reentrant=false")
	}
	if info.GetCaps().GetSupportsIndexMarks() {
		t.Error("piper-streaming must advertise SupportsIndexMarks=false")
	}
	if info.GetProtocolVersion() != enginev1.ProtocolVersion {
		t.Errorf("protocol_version = %d, want %d", info.GetProtocolVersion(), enginev1.ProtocolVersion)
	}

	langs, err := client.ListLanguages(ctx)
	if err != nil || len(langs) == 0 {
		t.Fatalf("ListLanguages: langs=%d err=%v", len(langs), err)
	}
	voices, err := client.ListVoices(ctx, "en-US")
	if err != nil || len(voices) == 0 {
		t.Fatalf("ListVoices(en-US): voices=%d err=%v", len(voices), err)
	}
	var found bool
	for _, v := range voices {
		if v.GetName() == "en_US-amy-low" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected voice en_US-amy-low, got %v", voiceNames(voices))
	}

	if r, err := client.Validate(ctx, "en_US-amy-low", "en-US"); err != nil || !r.GetValid() {
		t.Fatalf("Validate(en_US-amy-low,en-US) = %v err=%v", r, err)
	}
	if r, err := client.Validate(ctx, "nonesuch", "en-US"); err != nil || r.GetValid() {
		t.Fatalf("Validate(nonesuch,en-US) should be invalid, got %v err=%v", r, err)
	}
}

func TestPiperStreaming_SynthesizeStream(t *testing.T) {
	t.Parallel()
	dir := piperStreamingDir(t)
	models := piperStreamingBundleHere(t, "en_US-amy-low")
	cfgPath := writePiperStreamingConfig(t, models, "en_US-amy-low", "eager")
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "piper-streaming", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	client, err := s.EnsureReady(ctx, "piper-streaming")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	st, err := client.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "hello from piper streaming",
		Voice:       "en_US-amy-low",
		UtteranceId: "piper-streaming-1",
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
			if c.GetChannels() != 1 {
				t.Errorf("chunk channels = %d, want 1", c.GetChannels())
			}
		}
	}
	if chunks == 0 || pcm == 0 {
		t.Fatalf("expected PCM chunks, got chunks=%d pcm=%d", chunks, pcm)
	}
	if firstRate != 22050 {
		t.Errorf("chunk sample_rate = %d, want 22050", firstRate)
	}
}
