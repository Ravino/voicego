package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// testBundleSpec describes a synthetic split bundle used by catalog/engine
// tests. The .onnx files are arbitrary bytes: the scanner validates checksums
// and size only; ORT is never opened by the stub backend or pure-Go tests.
type testBundleSpec struct {
	voice              string
	sampleRate         int
	espeakVoice        string
	languageCode       string
	region             string
	contextFrames      int
	qualificationState string
	encoderBytes       []byte
	decoderBytes       []byte
}

func defaultTestBundleSpec(voice string) testBundleSpec {
	return testBundleSpec{
		voice:              voice,
		sampleRate:         22050,
		espeakVoice:        "en-us",
		languageCode:       "en_US",
		region:             "US",
		contextFrames:      12,
		qualificationState: "pass",
		encoderBytes:       []byte("fake encoder onnx bytes"),
		decoderBytes:       []byte("fake decoder onnx bytes"),
	}
}

func testPhonemeMapJSON() map[string][]int64 {
	return map[string][]int64{
		"_": {0},
		"^": {1},
		"$": {2},
		" ": {3},
		"h": {4},
		"ə": {5},
		"l": {6},
		"o": {7},
		",": {8},
		".": {9},
		"c": {10},
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// testQualificationChecks returns the six ADR-0020 qualification check
// objects emitted by scripts/piper_streaming_models.py
// evaluate_qualification, all passing. Field names mirror the Python schema so
// fixtures stay verifiable by verify_bundle(require_pass=True).
func testQualificationChecks() map[string]any {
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

// writeTestBundle creates a valid split streaming bundle under dir.
func writeTestBundle(t *testing.T, dir string, spec testBundleSpec) {
	t.Helper()
	if spec.voice == "" {
		spec = defaultTestBundleSpec("en_US-test")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "encoder.onnx"), spec.encoderBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "decoder.onnx"), spec.decoderBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	sc := map[string]any{
		"audio":       map[string]any{"sample_rate": spec.sampleRate, "quality": "medium"},
		"espeak":      map[string]any{"voice": spec.espeakVoice},
		"inference":   map[string]any{"noise_scale": 0.667, "length_scale": 1.0, "noise_w": 0.8},
		"num_symbols": len(testPhonemeMapJSON()),
		"language": map[string]any{
			"code":   spec.languageCode,
			"family": "en",
			"region": spec.region,
		},
		"phoneme_id_map": testPhonemeMapJSON(),
	}
	writeJSONFile(t, filepath.Join(dir, spec.voice+".onnx.json"), sc)

	// tokens.txt: last-space delimiter; the literal space symbol line is "  3".
	tokens := "" +
		"_ 0\n^ 1\n$ 2\n  3\nh 4\nə 5\nl 6\no 7\n, 8\n. 9\nc 10\n"
	if err := os.WriteFile(filepath.Join(dir, "tokens.txt"), []byte(tokens), 0o644); err != nil {
		t.Fatal(err)
	}

	fps := float64(spec.sampleRate) / float64(hopLength)
	split := map[string]any{
		"schema_version": 1,
		"splitter": map[string]any{
			"name": "piper-streaming-splitter", "version": "1.0.0", "method": "test",
		},
		"source": map[string]any{
			"voice": spec.voice,
			"onnx": map[string]any{
				"file": spec.voice + ".onnx", "sha256": sha256Hex([]byte("source")), "size": 6,
			},
		},
		"assets": map[string]any{
			"encoder": map[string]any{
				"file": "encoder.onnx", "sha256": sha256Hex(spec.encoderBytes), "size": len(spec.encoderBytes),
			},
			"decoder": map[string]any{
				"file": "decoder.onnx", "sha256": sha256Hex(spec.decoderBytes), "size": len(spec.decoderBytes),
			},
		},
		"model": map[string]any{
			"latent_name":     "z",
			"latent_channels": 4,
			"hop_length":      hopLength,
			"sample_rate":     spec.sampleRate,
			"frame_rate_hz":   fps,
		},
		"streaming": map[string]any{
			"context_frames":          spec.contextFrames,
			"context_frames_required": spec.contextFrames,
			"context_probe": []map[string]any{{
				"context_frames": spec.contextFrames,
				"max_abs_diff":   0.0,
				"rms_diff":       0.0,
				"drift_samples":  0,
			}},
		},
		"qualification": map[string]any{
			"status": spec.qualificationState,
			"checks": testQualificationChecks(),
			"failed": []any{},
		},
	}
	writeJSONFile(t, filepath.Join(dir, "split.json"), split)

	dataDir := filepath.Join(dir, "espeak-ng-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"phondata", "phonindex", "phontab", "intonations"} {
		if err := os.WriteFile(filepath.Join(dataDir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
